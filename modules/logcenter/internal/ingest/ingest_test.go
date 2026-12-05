package ingest

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
)

var testNow = time.UnixMilli(1_796_256_000_000 + 12*3600_000) // 2026-12-03 12:00 UTC

// fakeStore 记下每次落盘的行。
type fakeStore struct {
	mu      sync.Mutex
	flushes [][]storage.Row
	err     error
}

func (f *fakeStore) write(rows []storage.Row) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.flushes = append(f.flushes, rows)
	return nil
}

func (f *fakeStore) rows() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, rows := range f.flushes {
		n += len(rows)
	}
	return n
}

// newTest 建一个只在测试里手动落盘的写入：落盘间隔一小时，用 flushNow 触发。
func newTest(t *testing.T, store *fakeStore, opts Options) *Ingester {
	t.Helper()
	opts.Write = store.write
	opts.Now = func() time.Time { return testNow }
	opts.FlushInterval = time.Hour
	i := New(opts)
	t.Cleanup(i.Close)
	return i
}

func (i *Ingester) flushNow() { i.full <- struct{}{} }

func record(msg string) *logshippb.LogRecord {
	return &logshippb.LogRecord{LoggedAt: testNow.UnixMilli(), Level: "info", Message: msg, Seq: 1}
}

func batch(boot string, seq uint64, records ...*logshippb.LogRecord) *logshippb.IngestReq {
	return &logshippb.IngestReq{Component: "storage-view", Host: "storage", Boot: boot, BatchSeq: seq, Records: records}
}

type submitted struct {
	res Result
	err error
}

func submitAsync(i *Ingester, req *logshippb.IngestReq) chan submitted {
	ch := make(chan submitted, 1)
	go func() {
		res, err := i.Submit(context.Background(), req)
		ch <- submitted{res, err}
	}()
	return ch
}

// waitBuffered 等到缓冲里有 n 行（异步提交已登记进缓冲）。
func waitBuffered(t *testing.T, i *Ingester, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		i.mu.Lock()
		got := len(i.rows)
		i.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("缓冲里一直不到 %d 行", n)
}

// 字段超限、时间超窗的行丢弃并计数，其余照常写入。
func TestSubmitDropsInvalidRows(t *testing.T) {
	store := &fakeStore{}
	i := newTest(t, store, Options{})
	tooManyFields := map[string]string{}
	for k := range MaxFields + 1 {
		tooManyFields[strings.Repeat("k", k+1)] = "v"
	}
	records := []*logshippb.LogRecord{
		record("正常"),
		{LoggedAt: testNow.UnixMilli(), Level: "debug", Message: "级别不认"},
		{LoggedAt: testNow.UnixMilli(), Level: "info", Message: strings.Repeat("长", MaxMessageBytes)},
		{LoggedAt: testNow.UnixMilli(), Level: "info", Message: "字段太多", Fields: tooManyFields},
		{LoggedAt: testNow.UnixMilli(), Level: "info", Message: "键与内置列重名", Fields: map[string]string{"trace_id": "x"}},
		{LoggedAt: testNow.UnixMilli(), Level: "info", Message: "键与虚拟字段重名", Fields: map[string]string{"component": "x"}},
		{LoggedAt: testNow.UnixMilli(), Level: "info", Message: "键与虚拟字段重名", Fields: map[string]string{"host": "x"}},
		{LoggedAt: testNow.UnixMilli(), Level: "info", Message: "值太长", Fields: map[string]string{"k": strings.Repeat("v", MaxFieldValueBytes+1)}},
		{LoggedAt: testNow.Add(-8 * 24 * time.Hour).UnixMilli(), Level: "info", Message: "早于保留期"},
		{LoggedAt: testNow.Add(11 * time.Minute).UnixMilli(), Level: "info", Message: "晚于现在加 10 分钟"},
		{LoggedAt: testNow.Add(9 * time.Minute).UnixMilli(), Level: "warn", Message: "偏快但在窗口内", Fields: map[string]string{"b": "2", "a": "1"}},
	}
	ch := submitAsync(i, batch("boot1", 1, records...))
	waitBuffered(t, i, 2)
	i.flushNow()
	got := <-ch
	if got.err != nil || got.res.Accepted != 2 || got.res.Dropped != 9 {
		t.Fatalf("结果 %+v，错误 %v", got.res, got.err)
	}
	rows := store.flushes[0]
	if rows[0].Stream != "storage-view@storage" || rows[0].Boot != "boot1" || rows[1].Fields[0].Key != "a" {
		t.Fatalf("行 %+v", rows)
	}
}

// 整批身份不合法时整批拒绝。
func TestSubmitRejectsInvalidBatch(t *testing.T) {
	i := newTest(t, &fakeStore{}, Options{})
	for _, req := range []*logshippb.IngestReq{
		{Host: "h", Boot: "b", BatchSeq: 1},
		{Component: "a@b", Host: "h", Boot: "b", BatchSeq: 1},
		{Component: "c", Boot: "b", BatchSeq: 1},
		{Component: "c", Host: "h", BatchSeq: 1},
		{Component: "c", Host: "h b", Boot: "b", BatchSeq: 1},
		{Component: "c", Host: "h", Boot: "b"},
		{Component: "c", Host: "h", Boot: "b", BatchSeq: 1, Records: make([]*logshippb.LogRecord, MaxBatchRecords+1)},
	} {
		if _, err := i.Submit(context.Background(), req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v：错误 %v", req, err)
		}
	}
}

// 同一批重发只写一次：登记后、落盘前到达的重发等同一次落盘的结果；已落盘的重发直接拿到结果。
func TestSubmitDeduplicates(t *testing.T) {
	store := &fakeStore{}
	i := newTest(t, store, Options{})
	first := submitAsync(i, batch("boot1", 1, record("a"), record("b")))
	waitBuffered(t, i, 2)
	again := submitAsync(i, batch("boot1", 1, record("a"), record("b")))
	select {
	case got := <-again:
		t.Fatalf("落盘之前重发就返回了：%+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	i.flushNow()
	if got := <-first; got.err != nil || got.res.Accepted != 2 {
		t.Fatalf("第一次 %+v %v", got.res, got.err)
	}
	if got := <-again; got.err != nil || !got.res.Duplicate {
		t.Fatalf("重发 %+v %v", got.res, got.err)
	}
	// 已经落盘之后再重发：直接成功，不再写。
	if res, err := i.Submit(context.Background(), batch("boot1", 1, record("a"))); err != nil || !res.Duplicate {
		t.Fatalf("落盘后重发 %+v %v", res, err)
	}
	if store.rows() != 2 {
		t.Fatalf("写了 %d 行，期望 2", store.rows())
	}
	// 启动号变了（进程重启）：序号从 1 重新接收。
	next := submitAsync(i, batch("boot2", 1, record("c")))
	waitBuffered(t, i, 1)
	i.flushNow()
	if got := <-next; got.err != nil || got.res.Duplicate || got.res.Accepted != 1 {
		t.Fatalf("新启动号 %+v %v", got.res, got.err)
	}
	// 同一启动号的下一批照常接收。
	next = submitAsync(i, batch("boot1", 2, record("d")))
	waitBuffered(t, i, 1)
	i.flushNow()
	if got := <-next; got.err != nil || got.res.Accepted != 1 {
		t.Fatalf("下一批 %+v %v", got.res, got.err)
	}
	// 比已收下的最大序号小的批次也是重发。
	if res, err := i.Submit(context.Background(), batch("boot1", 1, record("a"))); err != nil || !res.Duplicate {
		t.Fatalf("旧批次 %+v %v", res, err)
	}
	if store.rows() != 4 {
		t.Fatalf("写了 %d 行，期望 4", store.rows())
	}
}

// 落盘失败：这一代的批次拿到错误，往标准错误写一行，调用退出函数。
func TestFlushFailureExits(t *testing.T) {
	store := &fakeStore{err: errors.New("磁盘坏了")}
	var stderr bytes.Buffer
	exited := make(chan int, 1)
	i := newTest(t, store, Options{Stderr: &stderr, Exit: func(code int) { exited <- code }})
	ch := submitAsync(i, batch("boot1", 1, record("a")))
	waitBuffered(t, i, 1)
	i.flushNow()
	if got := <-ch; got.err == nil || !strings.Contains(got.err.Error(), "磁盘坏了") {
		t.Fatalf("结果 %+v %v", got.res, got.err)
	}
	if code := <-exited; code != 1 {
		t.Fatalf("退出码 %d", code)
	}
	if !strings.Contains(stderr.String(), "日志落盘失败") {
		t.Fatalf("标准错误：%q", stderr.String())
	}
}

// 存储拒收：进缓冲之前就拒收时直接返回；落盘时才拒收的，这一代与它的重发都返回拒收，进程不退出。
func TestRejected(t *testing.T) {
	rejecting := true
	var mu sync.Mutex
	store := &fakeStore{}
	i := newTest(t, store, Options{Rejecting: func() bool { mu.Lock(); defer mu.Unlock(); return rejecting }, Exit: func(int) { t.Error("拒收不应退出") }})
	if _, err := i.Submit(context.Background(), batch("boot1", 1, record("a"))); !errors.Is(err, storage.ErrRejected) {
		t.Fatalf("错误 %v", err)
	}
	mu.Lock()
	rejecting = false
	mu.Unlock()
	store.mu.Lock()
	store.err = storage.ErrRejected
	store.mu.Unlock()
	// 拒收的批次没有登记，同一序号可以再发。
	ch := submitAsync(i, batch("boot1", 1, record("a")))
	waitBuffered(t, i, 1)
	i.flushNow()
	if got := <-ch; !errors.Is(got.err, storage.ErrRejected) {
		t.Fatalf("落盘时拒收 %+v %v", got.res, got.err)
	}
	if _, err := i.Submit(context.Background(), batch("boot1", 1, record("a"))); !errors.Is(err, storage.ErrRejected) {
		t.Fatalf("重发 %v", err)
	}
}

// 缓冲满了立即落盘，不等间隔。
func TestFlushWhenBufferFull(t *testing.T) {
	store := &fakeStore{}
	i := newTest(t, store, Options{MaxBufferBytes: 1000})
	big := &logshippb.LogRecord{LoggedAt: testNow.UnixMilli(), Level: "info", Message: strings.Repeat("x", 2000)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if res, err := i.Submit(ctx, batch("boot1", 1, big)); err != nil || res.Accepted != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

// 等待落盘时 ctx 结束：返回 ctx 的错误，行仍会落盘；之后的重发拿到落盘结果。
func TestSubmitContextCanceled(t *testing.T) {
	store := &fakeStore{}
	i := newTest(t, store, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := i.Submit(ctx, batch("boot1", 1, record("a"))); !errors.Is(err, context.Canceled) {
		t.Fatalf("错误 %v", err)
	}
	again := submitAsync(i, batch("boot1", 1, record("a")))
	i.flushNow()
	if got := <-again; got.err != nil || !got.res.Duplicate {
		t.Fatalf("重发 %+v %v", got.res, got.err)
	}
	if store.rows() != 1 {
		t.Fatalf("写了 %d 行", store.rows())
	}
}

// Close 把缓冲里剩下的落盘，之后不再接收。
func TestCloseFlushesAndStops(t *testing.T) {
	store := &fakeStore{}
	opts := Options{Write: store.write, Now: func() time.Time { return testNow }, FlushInterval: time.Hour}
	i := New(opts)
	ch := make(chan error, 1)
	go func() {
		_, err := i.Submit(context.Background(), batch("boot", 1, record("自己的日志")))
		ch <- err
	}()
	waitBuffered(t, i, 1)
	i.Close()
	if err := <-ch; err != nil {
		t.Fatal(err)
	}
	if store.rows() != 1 {
		t.Fatalf("写了 %d 行", store.rows())
	}
	if _, err := i.Submit(context.Background(), batch("boot1", 1, record("a"))); !errors.Is(err, ErrClosed) {
		t.Fatalf("关闭后 %v", err)
	}
}

// 带 no_wait 的批次（云函数）放进缓冲就回复，不等落盘；落盘之后照常写进存储。重发的批次直接回重复，同样不等落盘。
// 不带 no_wait 的批次照旧等落盘。
func TestSubmitNoWaitRepliesBeforeFlush(t *testing.T) {
	store := &fakeStore{}
	i := newTest(t, store, Options{})
	req := batch("boot1", 1, record("a"), record("b"))
	req.NoWait = true
	res, err := i.Submit(context.Background(), req)
	if err != nil || res.Accepted != 2 || res.Duplicate {
		t.Fatalf("no_wait 第一次 %+v %v", res, err)
	}
	if store.rows() != 0 {
		t.Fatalf("回复时还不该落盘，已写 %d 行", store.rows())
	}
	if res, err := i.Submit(context.Background(), req); err != nil || !res.Duplicate || res.Accepted != 0 {
		t.Fatalf("no_wait 重发 %+v %v", res, err)
	}
	waiting := submitAsync(i, batch("boot1", 2, record("c")))
	select {
	case got := <-waiting:
		t.Fatalf("不带 no_wait 的批次落盘之前就返回了：%+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	i.flushNow()
	if got := <-waiting; got.err != nil || got.res.Accepted != 1 {
		t.Fatalf("不带 no_wait %+v %v", got.res, got.err)
	}
	if store.rows() != 3 {
		t.Fatalf("落盘后写了 %d 行，期望 3", store.rows())
	}
}
