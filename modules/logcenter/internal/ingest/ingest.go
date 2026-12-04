// Package ingest 是日志中心的写入（设计 6.2）：
//
//  1. 逐行校验字段上限；时间早于“现在 − 保留期”或晚于“现在 + 10 分钟”的行丢弃并计数。
//  2. 去重：按“流 + 启动号”记住已收下的最大批次序号，批次进缓冲时就登记；不大于它的批次是重发，
//     不再写，等登记它的那次落盘的结果再回复。启动号变了（进程重启）是另一个键，从头接收。
//  3. 放进内存缓冲（存储按流切块，这里不用再分）。
//  4. 每隔 FlushInterval（默认 1 秒）或缓冲满 MaxBufferBytes（默认 8MB）落盘一次，缓冲为空不写。
//  5. 落盘之后才给这一批回成功（成组提交）。落盘失败往标准错误写一行后退出进程，由 systemd 重启：
//     已登记、却没写成的批次不会在重启前被当成重复吞掉。只剩当天仍超磁盘上限时存储拒收，这一批回 ErrRejected，不退出。
//
// 写入与落盘路径不写日志（否则 logcenter 自己的日志会再进来），出错只计数或写标准错误。
package ingest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/prometheus/client_golang/prometheus"
)

// 一条记录的上限（设计 5.2），与上报端 logsink 截断用的上限相同。
const (
	MaxMessageBytes    = 4096
	MaxFields          = 32
	MaxFieldKeyBytes   = 128
	MaxFieldValueBytes = 1024
	MaxCallerBytes     = 1024
	MaxEventBytes      = 128
	MaxTraceIDBytes    = 256
	// MaxNameBytes 是组件、主机、启动号的长度上限。
	MaxNameBytes = 128
	// FutureWindow 是允许的时钟偏快量：晚于“现在 + 10 分钟”的行丢弃。
	FutureWindow = 10 * time.Minute
	// seenIdleTTL 是去重记录的保留时间：一个“流 + 启动号”这么久没有新批次就忘掉它（进程早已重启或退出）。
	seenIdleTTL = 24 * time.Hour
)

// ErrInvalid 表示整批的身份不合法（组件、主机、启动号、批次序号），这一批不写。
var ErrInvalid = errors.New("日志批次不合法")

// ErrClosed 表示写入已停止（进程正在退出）。
var ErrClosed = errors.New("日志中心正在停止，不再接收写入")

// 内置列名不能当其余字段的键（存储按列存放，重名会互相覆盖）。
var reservedKeys = map[string]bool{
	storage.ColTime: true, storage.ColStreamName: true, storage.ColSeq: true, storage.ColMsg: true,
	storage.ColLevel: true, storage.ColCaller: true, storage.ColEvent: true, storage.ColBoot: true, storage.ColTraceID: true,
}

// ReservedKey 报告 key 是否是内置列名，不能当其余字段的键。
func ReservedKey(key string) bool { return reservedKeys[key] }

// Levels 是可以写入的级别。
var Levels = []string{"info", "warn", "error", "fatal"}

var (
	rowsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "moox_logcenter_ingest_rows_total",
		Help: "Log rows written to storage.",
	})
	droppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "moox_logcenter_ingest_dropped_rows_total",
		Help: "Log rows not written: reason=invalid (field limits), time (outside the accepted time window), rejected (storage over the disk limit).",
	}, []string{"reason"})
	duplicateTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "moox_logcenter_ingest_duplicate_batches_total",
		Help: "Resent batches that had already been accepted and were not written again.",
	})
	flushSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "moox_logcenter_flush_duration_seconds",
		Help:    "Time to write one buffer flush to storage (including fsync).",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.5, 1, 2, 5},
	})
)

func init() {
	prometheus.MustRegister(rowsTotal, droppedTotal, duplicateTotal, flushSeconds)
	for _, reason := range []string{"invalid", "time", "rejected"} {
		droppedTotal.WithLabelValues(reason)
	}
}

// Options 是写入的参数。
type Options struct {
	// Write 把一批行落盘，返回 nil 即已持久化（storage.Storage.Write）。
	Write func(rows []storage.Row) error
	// Rejecting 报告存储此刻是否拒收（只剩当天仍超磁盘上限）；为空表示不拒收。
	Rejecting func() bool
	// Retention 是保留期，早于“现在 − 保留期”的行丢弃；默认 7 天。
	Retention time.Duration
	// FlushInterval 是落盘间隔，默认 1 秒。
	FlushInterval time.Duration
	// MaxBufferBytes 是缓冲上限，满了立即落盘，默认 8MB。
	MaxBufferBytes int
	// Now 是时钟，默认 time.Now。
	Now func() time.Time
	// Exit 在落盘失败时调用，默认 os.Exit；测试里替换。
	Exit func(code int)
	// Stderr 是落盘失败那一行的去处，默认 os.Stderr。
	Stderr io.Writer
}

// Result 是一批的写入结果。
type Result struct {
	Accepted  int
	Dropped   int
	Duplicate bool
}

// flushGen 是一次落盘：这一代缓冲落盘后关闭 done，err 是结果。
type flushGen struct {
	done chan struct{}
	err  error
}

func newGen() *flushGen { return &flushGen{done: make(chan struct{})} }

// seen 是一个“流 + 启动号”的去重记录。
type seen struct {
	maxSeq uint64
	gen    *flushGen // 登记 maxSeq 那一批的落盘
	at     time.Time
}

// Ingester 是写入：Submit 可以并发调用，落盘只在一个后台协程里做。
type Ingester struct {
	opts Options

	mu     sync.Mutex
	rows   []storage.Row
	bytes  int
	cur    *flushGen
	seen   map[string]*seen
	closed bool

	full     chan struct{}
	stop     chan struct{}
	done     chan struct{}
	lastTrim time.Time
}

// New 创建写入并启动落盘协程。
func New(opts Options) *Ingester {
	if opts.Retention <= 0 {
		opts.Retention = 7 * 24 * time.Hour
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = time.Second
	}
	if opts.MaxBufferBytes <= 0 {
		opts.MaxBufferBytes = 8 << 20
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Exit == nil {
		opts.Exit = os.Exit
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	i := &Ingester{
		opts: opts, cur: newGen(), seen: map[string]*seen{},
		full: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
		lastTrim: opts.Now(),
	}
	go i.loop()
	return i
}

// Submit 校验并写入一批，落盘后返回。整批身份不合法时返回包着 ErrInvalid 的错误；存储拒收时返回 storage.ErrRejected；
// ctx 结束时返回 ctx 的错误，这一批仍会落盘，上报端重发时按重复处理并拿到落盘结果。
func (i *Ingester) Submit(ctx context.Context, req *logshippb.IngestReq) (Result, error) {
	if err := validateBatch(req); err != nil {
		return Result{}, err
	}
	stream := req.GetComponent() + "@" + req.GetHost()
	rows, dropped := i.convert(stream, req.GetBoot(), req.GetRecords())
	key := stream + "\x00" + req.GetBoot()

	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		return Result{}, ErrClosed
	}
	if s := i.seen[key]; s != nil && req.GetBatchSeq() <= s.maxSeq {
		g := s.gen
		s.at = i.opts.Now()
		i.mu.Unlock()
		duplicateTotal.Inc()
		if err := wait(ctx, g); err != nil {
			return Result{Duplicate: true}, err
		}
		return Result{Duplicate: true}, nil
	}
	if i.opts.Rejecting != nil && i.opts.Rejecting() {
		i.mu.Unlock()
		droppedTotal.WithLabelValues("rejected").Add(float64(len(rows)))
		return Result{Dropped: dropped}, storage.ErrRejected
	}
	g := i.appendLocked(rows)
	i.seen[key] = &seen{maxSeq: req.GetBatchSeq(), gen: g, at: i.opts.Now()}
	i.mu.Unlock()
	if err := wait(ctx, g); err != nil {
		return Result{Dropped: dropped}, err
	}
	return Result{Accepted: len(rows), Dropped: dropped}, nil
}

// Append 写入本进程自己的日志（logcenter 的 logsink 接收方），不去重，落盘后返回。records 的校验与 Submit 相同。
func (i *Ingester) Append(ctx context.Context, component, host, boot string, records []*logshippb.LogRecord) (Result, error) {
	stream := component + "@" + host
	rows, dropped := i.convert(stream, boot, records)
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		return Result{}, ErrClosed
	}
	if i.opts.Rejecting != nil && i.opts.Rejecting() {
		i.mu.Unlock()
		droppedTotal.WithLabelValues("rejected").Add(float64(len(rows)))
		return Result{Dropped: dropped}, storage.ErrRejected
	}
	g := i.appendLocked(rows)
	i.mu.Unlock()
	if err := wait(ctx, g); err != nil {
		return Result{Dropped: dropped}, err
	}
	return Result{Accepted: len(rows), Dropped: dropped}, nil
}

// appendLocked 把行放进当前缓冲，返回这一代的落盘；缓冲满了通知落盘协程立即落盘。
func (i *Ingester) appendLocked(rows []storage.Row) *flushGen {
	i.rows = append(i.rows, rows...)
	for r := range rows {
		i.bytes += rowBytes(&rows[r])
	}
	if i.bytes >= i.opts.MaxBufferBytes {
		select {
		case i.full <- struct{}{}:
		default:
		}
	}
	return i.cur
}

func wait(ctx context.Context, g *flushGen) error {
	select {
	case <-g.done:
		return g.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close 停止接收、把缓冲里剩下的落盘，然后返回。之后 Submit 返回 ErrClosed。
func (i *Ingester) Close() {
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		<-i.done
		return
	}
	i.closed = true
	i.mu.Unlock()
	close(i.stop)
	<-i.done
}

func (i *Ingester) loop() {
	defer close(i.done)
	ticker := time.NewTicker(i.opts.FlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-i.full:
		case <-i.stop:
			i.flush()
			return
		}
		if !i.flush() {
			return
		}
	}
}

// flush 把当前缓冲落盘并通知这一代的等待者。落盘失败时写一行标准错误、调用 Exit 并返回 false。
func (i *Ingester) flush() bool {
	i.mu.Lock()
	rows, g := i.rows, i.cur
	i.rows, i.bytes, i.cur = nil, 0, newGen()
	now := i.opts.Now()
	if now.Sub(i.lastTrim) >= time.Hour {
		i.lastTrim = now
		for key, s := range i.seen {
			if now.Sub(s.at) > seenIdleTTL {
				delete(i.seen, key)
			}
		}
	}
	i.mu.Unlock()
	if len(rows) == 0 {
		close(g.done)
		return true
	}
	start := time.Now()
	err := i.opts.Write(rows)
	flushSeconds.Observe(time.Since(start).Seconds())
	switch {
	case err == nil:
		rowsTotal.Add(float64(len(rows)))
	case errors.Is(err, storage.ErrRejected):
		// 存储在这一批进缓冲之后才开始拒收（每小时检查刚好发生在中间）：这一代都回拒收，上报端丢弃并计数。
		droppedTotal.WithLabelValues("rejected").Add(float64(len(rows)))
	default:
		g.err = fmt.Errorf("日志落盘失败：%w", err)
		close(g.done)
		// 写入路径不写日志：写一行标准错误（进 journald）后退出，由 systemd 重启。
		fmt.Fprintf(i.opts.Stderr, "%s logcenter: 日志落盘失败，退出进程等待重启：%v\n", time.Now().Format(time.RFC3339), err)
		i.opts.Exit(1)
		return false
	}
	g.err = err
	close(g.done)
	return true
}

// validateBatch 校验整批的身份。
func validateBatch(req *logshippb.IngestReq) error {
	switch {
	case req == nil:
		return fmt.Errorf("%w：请求为空", ErrInvalid)
	case !validName(req.GetComponent()) || strings.Contains(req.GetComponent(), "@"):
		return fmt.Errorf("%w：component 不能为空、不能含 @ 与空白，最多 %d 字节", ErrInvalid, MaxNameBytes)
	case !validName(req.GetHost()):
		return fmt.Errorf("%w：host 不能为空、不能含空白，最多 %d 字节", ErrInvalid, MaxNameBytes)
	case !validName(req.GetBoot()):
		return fmt.Errorf("%w：boot 不能为空、不能含空白，最多 %d 字节", ErrInvalid, MaxNameBytes)
	case req.GetBatchSeq() == 0:
		return fmt.Errorf("%w：batch_seq 从 1 起", ErrInvalid)
	}
	return nil
}

func validName(s string) bool {
	if s == "" || len(s) > MaxNameBytes {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}

// convert 逐行校验并转成存储的行，返回丢弃的行数。
func (i *Ingester) convert(stream, boot string, records []*logshippb.LogRecord) ([]storage.Row, int) {
	now := i.opts.Now().UnixMilli()
	oldest, newest := now-i.opts.Retention.Milliseconds(), now+FutureWindow.Milliseconds()
	rows := make([]storage.Row, 0, len(records))
	dropped := 0
	for _, rec := range records {
		if rec.GetLoggedAt() < oldest || rec.GetLoggedAt() > newest {
			droppedTotal.WithLabelValues("time").Inc()
			dropped++
			continue
		}
		row, ok := convertRecord(stream, boot, rec)
		if !ok {
			droppedTotal.WithLabelValues("invalid").Inc()
			dropped++
			continue
		}
		rows = append(rows, row)
	}
	return rows, dropped
}

func convertRecord(stream, boot string, rec *logshippb.LogRecord) (storage.Row, bool) {
	if rec == nil || !slices.Contains(Levels, rec.GetLevel()) || len(rec.GetMessage()) > MaxMessageBytes ||
		len(rec.GetCaller()) > MaxCallerBytes || len(rec.GetEvent()) > MaxEventBytes || len(rec.GetTraceId()) > MaxTraceIDBytes ||
		len(rec.GetFields()) > MaxFields {
		return storage.Row{}, false
	}
	row := storage.Row{
		Stream: stream, Time: rec.GetLoggedAt(), Boot: boot, Seq: rec.GetSeq(), Level: rec.GetLevel(),
		Caller: rec.GetCaller(), Event: rec.GetEvent(), TraceID: rec.GetTraceId(), Msg: rec.GetMessage(),
	}
	if len(rec.GetFields()) > 0 {
		row.Fields = make([]storage.Field, 0, len(rec.GetFields()))
		for key, value := range rec.GetFields() {
			if key == "" || len(key) > MaxFieldKeyBytes || len(value) > MaxFieldValueBytes || reservedKeys[key] {
				return storage.Row{}, false
			}
			row.Fields = append(row.Fields, storage.Field{Key: key, Value: value})
		}
		slices.SortFunc(row.Fields, func(a, b storage.Field) int { return cmp.Compare(a.Key, b.Key) })
	}
	return row, true
}

// rowBytes 估算一行在缓冲里的字节数，用于判断缓冲是否满 8MB。
func rowBytes(r *storage.Row) int {
	n := 64 + len(r.Stream) + len(r.Boot) + len(r.Level) + len(r.Caller) + len(r.Event) + len(r.TraceID) + len(r.Msg)
	for _, f := range r.Fields {
		n += 16 + len(f.Key) + len(f.Value)
	}
	return n
}
