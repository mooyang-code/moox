package logsink

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/mooyang-code/moox/packages/tracecontext/tracetest"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
	"trpc.group/trpc-go/trpc-go/log"
)

var identity = Identity{Component: "storage-primary", Host: "storage"}

// receiver 是测试用的发送方：记下每次调用收到的批次（深拷贝），按 fail 决定返回什么。
type receiver struct {
	mu    sync.Mutex
	reqs  []*logshippb.IngestReq
	fail  func(call int) error
	block chan struct{}
}

func (r *receiver) send(_ context.Context, req *logshippb.IngestReq) error {
	r.mu.Lock()
	r.reqs = append(r.reqs, proto.Clone(req).(*logshippb.IngestReq))
	call, fail, block := len(r.reqs), r.fail, r.block
	r.mu.Unlock()
	if block != nil {
		<-block
	}
	if fail != nil {
		return fail(call)
	}
	return nil
}

func (r *receiver) requests() []*logshippb.IngestReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*logshippb.IngestReq(nil), r.reqs...)
}

// messages 按发送顺序列出全部批次里的消息（重发的批次会重复出现）。
func (r *receiver) messages() []string {
	var out []string
	for _, req := range r.requests() {
		for _, record := range req.GetRecords() {
			out = append(out, record.GetMessage())
		}
	}
	return out
}

func batchSizes(reqs []*logshippb.IngestReq) []int {
	sizes := make([]int, 0, len(reqs))
	for _, req := range reqs {
		sizes = append(sizes, len(req.GetRecords()))
	}
	return sizes
}

// testSink 建一个独立的输出并启动后台协程（协程随测试进程结束）；攒批等待改短，标准错误丢掉。
func testSink(t *testing.T) (*core, *sink) {
	t.Helper()
	t.Setenv("MOOX_BOOT_ID", "boot-1")
	s := newSink()
	s.batchWait = 20 * time.Millisecond
	s.stderr = io.Discard
	return &core{sink: s, level: zap.NewAtomicLevelAt(zap.DebugLevel)}, s
}

func logAt(c zapcore.Core, level zapcore.Level, message string, fields ...zapcore.Field) {
	_ = c.Write(zapcore.Entry{Level: level, Time: time.UnixMilli(1700000000123), Message: message,
		Caller: zapcore.EntryCaller{Defined: true, File: "/src/moox/view/a.go", Line: 12}}, fields)
}

func dropped(reason string) float64 { return testutil.ToFloat64(droppedTotal.WithLabelValues(reason)) }

func equal[T comparable](t *testing.T, name string, got, want []T) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s = %v，应为 %v", name, got, want)
	}
}

// Info 及以上进队列，Debug 不进；级别按设计 5.2 换算（dpanic、panic 记为 fatal）；每条带启动号内递增的序号；
// 批次带组件、主机、启动号与从 1 起的批次序号。
func TestRecordsCarryLevelSequenceAndIdentity(t *testing.T) {
	c, s := testSink(t)
	go s.run()
	// 接上之前写的日志在队列里等着。
	logAt(c, zapcore.DebugLevel, "调试")
	logAt(c, zapcore.InfoLevel, "信息")
	logAt(c, zapcore.WarnLevel, "警告")
	logAt(c, zapcore.ErrorLevel, "错误")
	logAt(c, zapcore.DPanicLevel, "严重")
	target := &receiver{}
	if !s.attach(identity, target.send) {
		t.Fatal("attach 应当生效")
	}
	if s.attach(identity, target.send) {
		t.Fatal("第二次 attach 不应生效")
	}
	_ = c.Sync()

	reqs := target.requests()
	if len(reqs) == 0 {
		t.Fatal("没有发出任何批次")
	}
	req := reqs[0]
	if req.GetComponent() != "storage-primary" || req.GetHost() != "storage" || req.GetBoot() != "boot-1" || req.GetBatchSeq() != 1 {
		t.Fatalf("批次身份 = %+v", req)
	}
	var levels []string
	var seqs []uint64
	for _, r := range reqs {
		for _, record := range r.GetRecords() {
			levels = append(levels, record.GetLevel())
			seqs = append(seqs, record.GetSeq())
			if record.GetLoggedAt() != 1700000000123 || record.GetCaller() != "view/a.go:12" {
				t.Fatalf("记录 = %+v", record)
			}
		}
	}
	// 高优先队列先发：warn、error、fatal 在 info 之前。
	equal(t, "级别", levels, []string{"warn", "error", "fatal", "info"})
	equal(t, "序号", seqs, []uint64{2, 3, 4, 1})
}

// 高于 Error 的级别（DPanic、Panic、Fatal）写完就把队列发出去，不等攒批：进程多半随后就退出了。
func TestFatalLevelsFlushImmediately(t *testing.T) {
	c, s := testSink(t)
	s.batchWait = time.Hour
	go s.run()
	target := &receiver{}
	s.attach(identity, target.send)
	logAt(c, zapcore.InfoLevel, "之前的")
	logAt(c, zapcore.DPanicLevel, "严重")
	got := target.messages()
	sort.Strings(got)
	equal(t, "Write 返回时已发出", got, []string{"严重", "之前的"})
}

// 发送时先取高优先队列（Warn 及以上和关键事件），再取普通队列。
func TestHighPriorityQueueGoesFirst(t *testing.T) {
	c, s := testSink(t)
	s.batchRecords = 3
	go s.run()
	logAt(c, zapcore.InfoLevel, "i1")
	logAt(c, zapcore.InfoLevel, "i2")
	logAt(c, zapcore.InfoLevel, "i3")
	logAt(c, zapcore.WarnLevel, "w1")
	logAt(c, zapcore.InfoLevel, "e1", zap.String(EventField, "process_started"))
	logAt(c, zapcore.ErrorLevel, "x1")
	target := &receiver{}
	s.attach(identity, target.send)
	_ = c.Sync()
	equal(t, "发送顺序", target.messages(), []string{"w1", "e1", "x1", "i1", "i2", "i3"})
	equal(t, "每批条数", batchSizes(target.requests()), []int{3, 3})
}

// 队列满了丢弃新来的、超过限速的丢弃，两种分开计数；还没接上发送方时日志留在队列里。
func TestQueueFullAndRateLimitedAreCountedSeparately(t *testing.T) {
	c, s := testSink(t)
	s.high, s.normal = make(chan *logshippb.LogRecord, 2), make(chan *logshippb.LogRecord, 2)
	full, limited := dropped("queue_full"), dropped("rate_limited")
	for i := range 3 {
		logAt(c, zapcore.WarnLevel, fmt.Sprintf("w%d", i))
		logAt(c, zapcore.InfoLevel, fmt.Sprintf("i%d", i))
	}
	if got := dropped("queue_full") - full; got != 2 {
		t.Fatalf("queue_full 增加 %v，应为 2", got)
	}
	if got := dropped("rate_limited") - limited; got != 0 {
		t.Fatalf("rate_limited 增加 %v，应为 0", got)
	}
	if len(s.high) != 2 || len(s.normal) != 2 {
		t.Fatalf("队列 = %d、%d 条，应各留 2 条", len(s.high), len(s.normal))
	}

	c, s = testSink(t)
	s.limiter = rate.NewLimiter(0, 3) // 只有 3 条的突发额度，不再补充
	full, limited = dropped("queue_full"), dropped("rate_limited")
	for i := range 5 {
		logAt(c, zapcore.InfoLevel, fmt.Sprintf("i%d", i))
	}
	if got := dropped("rate_limited") - limited; got != 2 {
		t.Fatalf("rate_limited 增加 %v，应为 2", got)
	}
	if got := dropped("queue_full") - full; got != 0 {
		t.Fatalf("queue_full 增加 %v，应为 0", got)
	}
	if len(s.normal) != 3 {
		t.Fatalf("普通队列 = %d 条，应为 3", len(s.normal))
	}
	// 默认参数按设计：平均每秒 1000 条、可突发 1 万条，队列 2048 与 8192 条。
	d := newSink()
	if d.limiter.Limit() != 1000 || d.limiter.Burst() != 10000 || cap(d.high) != 2048 || cap(d.normal) != 8192 {
		t.Fatalf("默认参数 = %v/%d、%d、%d", d.limiter.Limit(), d.limiter.Burst(), cap(d.high), cap(d.normal))
	}
}

// 攒满条数就发。
func TestBatchClosesAtRecordLimit(t *testing.T) {
	c, s := testSink(t)
	s.batchRecords = 3
	for i := range 7 {
		logAt(c, zapcore.InfoLevel, fmt.Sprintf("i%d", i))
	}
	go s.run()
	target := &receiver{}
	s.attach(identity, target.send)
	_ = c.Sync()
	equal(t, "每批条数", batchSizes(target.requests()), []int{3, 3, 1})
	if d := newSink(); d.batchRecords != 5000 || d.batchBytes != 1<<20 || d.batchWait != 2*time.Second {
		t.Fatalf("默认攒批参数 = %d、%d、%s", d.batchRecords, d.batchBytes, d.batchWait)
	}
}

// 估算大小攒满就发。
func TestBatchClosesAtByteLimit(t *testing.T) {
	c, s := testSink(t)
	message := strings.Repeat("x", 400)
	logAt(c, zapcore.InfoLevel, message)
	one := recordBytes(<-s.normal)
	s.batchBytes = 2*one + 1 // 两条不到上限，三条超过
	for range 5 {
		logAt(c, zapcore.InfoLevel, message)
	}
	go s.run()
	target := &receiver{}
	s.attach(identity, target.send)
	_ = c.Sync()
	equal(t, "每批条数", batchSizes(target.requests()), []int{3, 2})
}

// 没攒满时，第一条进批之后等 batchWait 就发，不需要刷新。
func TestBatchClosesAfterWait(t *testing.T) {
	c, s := testSink(t)
	s.batchWait = 80 * time.Millisecond
	go s.run()
	target := &receiver{}
	s.attach(identity, target.send)
	start := time.Now()
	logAt(c, zapcore.InfoLevel, "一条")
	for len(target.requests()) == 0 {
		if time.Since(start) > 3*time.Second {
			t.Fatal("等了 3 秒还没发出")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if elapsed := time.Since(start); elapsed < 70*time.Millisecond {
		t.Fatalf("%s 就发出了，应等满 80ms", elapsed)
	}
}

// 批次序号从 1 起严格递增；通道问题原样重发（序号、内容都不变），重发间隔按 1、2、4…最多 30 秒。
func TestTemporaryErrorsResendTheSameBatchWithBackoff(t *testing.T) {
	c, s := testSink(t)
	var waits []time.Duration
	s.after = func(d time.Duration) <-chan time.Time {
		waits = append(waits, d) // 只有后台协程调用
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	go s.run()
	target := &receiver{fail: func(call int) error {
		if call <= 7 {
			return Temporary(errors.New("连不上"))
		}
		return nil
	}}
	s.attach(identity, target.send)
	logAt(c, zapcore.InfoLevel, "a", zap.String("k", "v"))
	logAt(c, zapcore.WarnLevel, "b")
	_ = c.Sync()

	equal(t, "重发间隔", waits, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second})
	reqs := target.requests()
	if len(reqs) != 8 {
		t.Fatalf("调用 %d 次，应为 8 次", len(reqs))
	}
	for i, req := range reqs {
		if !proto.Equal(req, reqs[0]) {
			t.Fatalf("第 %d 次重发的批次与第一次不同：%v / %v", i+1, req, reqs[0])
		}
	}
	if reqs[0].GetBatchSeq() != 1 {
		t.Fatalf("批次序号 = %d，应为 1", reqs[0].GetBatchSeq())
	}

	// 下一批序号加一；成功之后间隔从头算。
	waits = nil
	target.mu.Lock()
	target.fail = func(call int) error {
		if call == 9 {
			return Temporary(errors.New("又断了"))
		}
		return nil
	}
	target.mu.Unlock()
	logAt(c, zapcore.InfoLevel, "c")
	_ = c.Sync()
	logAt(c, zapcore.InfoLevel, "d")
	_ = c.Sync()
	reqs = target.requests()
	var seqs []uint64
	for _, req := range reqs[8:] {
		seqs = append(seqs, req.GetBatchSeq())
	}
	equal(t, "后续批次序号", seqs, []uint64{2, 2, 3})
	equal(t, "重发间隔", waits, []time.Duration{time.Second})
}

// 这一批本身的问题（没有标成通道问题的错误）丢弃并计数、不重发，标准错误每分钟最多一行；后面的批次照常发。
func TestBatchErrorsDropTheBatch(t *testing.T) {
	c, s := testSink(t)
	var stderr bytes.Buffer
	s.stderr = &stderr
	s.batchRecords = 1
	go s.run()
	target := &receiver{fail: func(call int) error {
		if call <= 3 {
			return errors.New("参数不合法")
		}
		return nil
	}}
	s.attach(identity, target.send)
	rejected, sent := dropped("rejected"), testutil.ToFloat64(recordsTotal)
	for i := range 4 {
		logAt(c, zapcore.InfoLevel, fmt.Sprintf("i%d", i))
	}
	_ = c.Sync()
	if got := dropped("rejected") - rejected; got != 3 {
		t.Fatalf("rejected 增加 %v，应为 3", got)
	}
	if got := testutil.ToFloat64(recordsTotal) - sent; got != 1 {
		t.Fatalf("records_total 增加 %v，应为 1", got)
	}
	equal(t, "发送", target.messages(), []string{"i0", "i1", "i2", "i3"})
	if lines := strings.Count(stderr.String(), "\n"); lines != 1 || !strings.Contains(stderr.String(), "丢弃 1 条") {
		t.Fatalf("标准错误 = %q，应只有一行", stderr.String())
	}
}

// 并发写日志时也只有一批在发，批次序号严格递增，一条不少。
func TestOnlyOneBatchInFlight(t *testing.T) {
	c, s := testSink(t)
	s.batchRecords = 50
	var inFlight, maxInFlight atomic.Int32
	var mu sync.Mutex
	var seqs []uint64
	total := 0
	send := func(_ context.Context, req *logshippb.IngestReq) error {
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := maxInFlight.Load()
			if n <= old || maxInFlight.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		mu.Lock()
		seqs = append(seqs, req.GetBatchSeq())
		total += len(req.GetRecords())
		mu.Unlock()
		return nil
	}
	go s.run()
	s.attach(identity, send)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 300 {
				logAt(c, zapcore.InfoLevel, fmt.Sprintf("%d-%d", w, i))
			}
		}()
	}
	wg.Wait()
	_ = c.Sync()
	if maxInFlight.Load() != 1 {
		t.Fatalf("同时在发的批次最多 %d 个，应为 1", maxInFlight.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if total != 2400 {
		t.Fatalf("发出 %d 条，应为 2400", total)
	}
	for i, seq := range seqs {
		if seq != uint64(i+1) {
			t.Fatalf("批次序号 = %v，应从 1 起逐一递增", seqs)
		}
	}
}

// 退出（Sync）最多等 flushTimeout（默认 5 秒）：发送方卡住时按时返回。还没接上发送方时立即返回。
func TestSyncWaitsAtMostFlushTimeout(t *testing.T) {
	if d := newSink(); d.flushTimeout != 5*time.Second {
		t.Fatalf("默认退出等待 = %s，应为 5 秒", d.flushTimeout)
	}
	c, s := testSink(t)
	go s.run()
	logAt(c, zapcore.InfoLevel, "接上之前")
	start := time.Now()
	_ = c.Sync()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("没接上发送方时 Sync 等了 %s", elapsed)
	}

	s.flushTimeout = 200 * time.Millisecond
	target := &receiver{block: make(chan struct{})}
	t.Cleanup(func() { close(target.block) })
	s.attach(identity, target.send)
	for len(target.requests()) == 0 { // 等那一批进到发送方里卡住
		time.Sleep(5 * time.Millisecond)
	}
	logAt(c, zapcore.InfoLevel, "卡住之后")
	start = time.Now()
	_ = c.Sync()
	if elapsed := time.Since(start); elapsed < 190*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("Sync 等了 %s，应约为 200ms", elapsed)
	}
}

// trace_id 单独成列、不占 32 个字段的名额；事件名单独取出；内置列名与空键丢掉；超长的链路号整个不要；
// 消息、调用位置、键与值按上限截断成合法的 UTF-8。
func TestFieldsTraceIDAndLimits(t *testing.T) {
	fields := []zapcore.Field{zap.String(TraceIDField, "abc123"), zap.String(EventField, "lifecycle_paused"),
		zap.String("level", "x"), zap.String("boot", "y"), zap.String("_msg", "z"), zap.String("", "空键")}
	for i := range 40 {
		fields = append(fields, zap.Int(fmt.Sprintf("k%02d", i), i))
	}
	entry := zapcore.Entry{Level: zapcore.InfoLevel, Time: time.UnixMilli(1), Message: strings.Repeat("中", 2000),
		Caller: zapcore.EntryCaller{Defined: true, File: "/a/" + strings.Repeat("b", 2000) + ".go", Line: 1}}
	record := buildRecord(entry, fields)
	if record.GetTraceId() != "abc123" || record.GetEvent() != "lifecycle_paused" {
		t.Fatalf("链路号、事件名 = %q、%q", record.GetTraceId(), record.GetEvent())
	}
	if len(record.GetFields()) != maxFields || record.GetFields()["k00"] != "0" || record.GetFields()["k31"] != "31" {
		t.Fatalf("其余字段 = %v，应为 k00～k31", record.GetFields())
	}
	for _, key := range ReservedFieldKeys {
		if _, ok := record.GetFields()[key]; ok {
			t.Fatalf("内置列名 %s 不应留在其余字段里", key)
		}
	}
	if len(record.GetMessage()) > maxMessageBytes || !utf8.ValidString(record.GetMessage()) || len(record.GetCaller()) > maxCallerBytes {
		t.Fatalf("消息 %d 字节、调用位置 %d 字节", len(record.GetMessage()), len(record.GetCaller()))
	}

	long := buildRecord(entry, []zapcore.Field{zap.String(TraceIDField, strings.Repeat("t", maxTraceIDBytes+1)),
		zap.String(strings.Repeat("键", 100), strings.Repeat("值", 1000)), zap.String(EventField, strings.Repeat("e", 300))})
	if long.GetTraceId() != "" || len(long.GetEvent()) != maxEventBytes {
		t.Fatalf("超长链路号应丢掉、事件名应截断：%q、%d", long.GetTraceId(), len(long.GetEvent()))
	}
	for key, value := range long.GetFields() {
		if len(key) > maxFieldKeyBytes || len(value) > maxFieldValueBytes || !utf8.ValidString(key) || !utf8.ValidString(value) {
			t.Fatalf("字段 %d/%d 字节", len(key), len(value))
		}
	}
}

// With 累积的字段随每条日志一起上报。
func TestWithFieldsAreKept(t *testing.T) {
	c, s := testSink(t)
	go s.run()
	target := &receiver{}
	s.attach(identity, target.send)
	logAt(c.With([]zapcore.Field{zap.String("symbol", "BTC-USDT")}), zapcore.InfoLevel, "带字段", zap.Int("rows", 3))
	_ = c.Sync()
	reqs := target.requests()
	if len(reqs) != 1 {
		t.Fatalf("批次 = %d", len(reqs))
	}
	if got := reqs[0].GetRecords()[0].GetFields(); got["symbol"] != "BTC-USDT" || got["rows"] != "3" {
		t.Fatalf("字段 = %v", got)
	}
}

func TestTemporary(t *testing.T) {
	base := errors.New("连不上")
	if Temporary(nil) != nil {
		t.Fatal("Temporary(nil) 应为 nil")
	}
	wrapped := fmt.Errorf("发送：%w", Temporary(base))
	if !IsTemporary(wrapped) || !errors.Is(wrapped, base) || wrapped.Error() != "发送：连不上" {
		t.Fatalf("包过的错误 = %v", wrapped)
	}
	if IsTemporary(base) {
		t.Fatal("普通错误不是通道问题")
	}
}

// Event 写出的关键事件带事件名、消息和字段，用上下文的 logger（所以带上链路号），并且不改上下文：
// 写完事件之后在同一个上下文上写的日志不带事件名。调用位置指到写事件的那一行。
func TestEventWritesKeyEventWithoutChangingContext(t *testing.T) {
	logs := tracetest.Observe(t)
	ctx := tracecontext.Start(context.Background(), "trace-1")
	_, file, line, _ := runtime.Caller(0)
	Event(ctx, "collector_subject_change", "crypto 新增 2 个标的", log.Field{Key: "space_id", Value: "crypto"})
	log.InfoContext(ctx, "事件之后的日志")

	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("日志 = %v，应为 2 条", entries)
	}
	event := entries[0]
	if event.Message != "crypto 新增 2 个标的" {
		t.Fatalf("消息 = %q", event.Message)
	}
	if got := tracetest.Values(event, EventField); len(got) != 1 || got[0] != "collector_subject_change" {
		t.Fatalf("事件名 = %v", got)
	}
	if got := tracetest.Values(event, "space_id"); len(got) != 1 || got[0] != "crypto" {
		t.Fatalf("space_id = %v", got)
	}
	if got := tracetest.Values(event, TraceIDField); len(got) != 1 || got[0] != "trace-1" {
		t.Fatalf("trace_id = %v", got)
	}
	if want := fmt.Sprintf("%s:%d", file, line+1); event.Caller.String() != want {
		t.Fatalf("调用位置 = %s，应为 %s", event.Caller.String(), want)
	}
	if got := tracetest.Values(entries[1], EventField); len(got) != 0 {
		t.Fatalf("事件之后的日志不应带事件名：%v", got)
	}
}
