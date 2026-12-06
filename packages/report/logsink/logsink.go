// Package logsink 是 tRPC 日志的一个输出（名字是 moox），和文件输出并存：Info 及以上的日志排进内存队列，
// 由一个后台协程攒批发给日志中心（logcenter 的 Ingest，日志中心设计 5.2、5.3）。Debug 只留本地文件。
//
//   - 写日志的调用只做不阻塞的入队：先过每进程限速（平均每秒 1000 条、可突发 1 万条），再按级别进两个有上限的队列之一
//     （Warn 及以上和关键事件进高优先队列，2048 条；Info 进普通队列，8192 条）。超速或队列满了就丢弃并计数。
//     每条记录入队时取一个启动号内递增的序号。
//   - 后台协程先取高优先队列，攒满 5000 条、编码前约 1MB 或第一条进批之后 2 秒就发；同一时间只有一批在发。
//     每批带启动号内递增的批次序号。通道问题（发送方用 Temporary 标出）按 1、2、4…最多 30 秒的间隔原样重发
//     （批次序号与内容都不变，logcenter 据此去重），其他错误丢弃这一批并计数。
//   - 发送方由 Attach 接上：各组件经 packages/logship 接网关客户端，logcenter 自己接本地写入。接上之前的日志在队列里等着。
//
// 本包和发送方都不能再写 tRPC 日志（会重新进队列）；发送失败只计数，并每分钟最多往标准错误写一行。
//
// 用法：组件的 main 空白引入 packages/logship（它调用 InstallDefaultFactory）。之后进程按 trpc_go.yaml 装配默认日志时，
// 本包会在配置的输出之外自动加上 moox 这一项，不需要改配置文件：线上的配置文件不随二进制更新，
// 要是靠配置开启，换二进制不改配置就不生效，改了配置再回滚二进制又会因为不认识这个输出而起不来。
// 没有调用 InstallDefaultFactory 的进程，本包什么都不做。
package logsink

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/mooyang-code/moox/packages/buildinfo"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/time/rate"
	"trpc.group/trpc-go/trpc-go/codec"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/plugin"
)

const (
	// WriterName 是 trpc_go.yaml 里这个输出的名字。
	WriterName = "moox"
	// EventField 是关键事件名所在的日志字段；带这个字段的日志不论级别都进高优先队列。
	EventField = "moox_event"
	// TraceIDField 是链路号所在的日志字段：单独成列，不占其余字段的名额。
	TraceIDField = "trace_id"

	// 一条记录的上限（设计 5.2），与 logcenter 写入校验的上限相同；超出的按这里截断或丢掉。
	maxMessageBytes    = 4096
	maxCallerBytes     = 1024
	maxEventBytes      = 128
	maxTraceIDBytes    = 256
	maxFields          = 32
	maxFieldKeyBytes   = 128
	maxFieldValueBytes = 1024

	highQueueSize   = 2048
	normalQueueSize = 8192
	rateLimit       = 1000
	rateBurst       = 10000

	batchRecords = 5000
	// batchBytes 是一批编码前的估算大小上限；请求体上限 4MB，压缩前 1MB 留足余量。
	batchBytes = 1 << 20
	batchWait  = 2 * time.Second
	retryMin   = time.Second
	retryMax   = 30 * time.Second

	// flushTimeout 是进程退出（Sync）与 Fatal 时等队列发完的最长时间：logcenter 落盘后才回成功，在途一批最长要等约 1 秒。
	flushTimeout = 5 * time.Second
	// failureReportInterval 是把发送失败写到标准错误的最小间隔。
	failureReportInterval = time.Minute
)

// ReservedFieldKeys 是 logcenter 的保留键（内置列名与查询时按流名取值的 component、host），与 logcenter 的写入校验一致
// （logcenter 的测试会核对）。其余字段不能用这些键（logcenter 会把整行丢掉），本包写出前去掉；其中 trace_id 先被提出来单独成列。
var ReservedFieldKeys = []string{"_time", "_stream", "_seq", "_msg", "level", "caller", "event", "boot", TraceIDField, "component", "host"}

var reservedFieldKeys = func() map[string]bool {
	keys := make(map[string]bool, len(ReservedFieldKeys))
	for _, key := range ReservedFieldKeys {
		keys[key] = true
	}
	return keys
}()

// Identity 说明日志来自哪里：组件 + 主机是一条流（实例 <组件>@<主机>）。启动号取 ProcessBootID。
type Identity struct {
	Component string
	Host      string
}

// Send 把一批日志交给日志中心，收下（含被判为重发）时返回 nil。返回的错误经 Temporary 包过的是通道问题，
// 这一批过一会儿原样重发；其他错误说明这一批本身有问题，丢弃并计数。Send 里不能写 tRPC 日志。
type Send func(ctx context.Context, req *logshippb.IngestReq) error

type temporaryError struct{ err error }

func (e temporaryError) Error() string { return e.err.Error() }
func (e temporaryError) Unwrap() error { return e.err }

// Temporary 把 err 标成通道问题（暂时连不上或对方暂时不收），这一批会原样重发。err 为 nil 时返回 nil。
func Temporary(err error) error {
	if err == nil {
		return nil
	}
	return temporaryError{err: err}
}

// IsTemporary 报告 err 是否被 Temporary 标成了通道问题。
func IsTemporary(err error) bool {
	var temporary temporaryError
	return errors.As(err, &temporary)
}

var (
	recordsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "moox_logsink_records_total",
		Help: "Log records accepted by the log center.",
	})
	droppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "moox_logsink_dropped_total",
		Help: "Log records dropped: reason=queue_full (queue full), rate_limited (over the per-process rate), rejected (the log center refused the batch).",
	}, []string{"reason"})
)

func init() {
	prometheus.MustRegister(recordsTotal, droppedTotal)
	for _, reason := range []string{"queue_full", "rate_limited", "rejected"} {
		droppedTotal.WithLabelValues(reason)
	}
	log.RegisterWriter(WriterName, writerFactory{})
}

// InstallDefaultFactory 接管默认日志（plugins.log.default）的装配：照常按配置创建各个输出，另外加上 moox 这一项。
// tRPC 允许替换默认的日志装配器（log.DefaultLogFactory 的注释写明可以换成自己的实现）。要在 trpc.NewServer 之前调用，
// 通常放在 init 里。配置里已经写了 writer: moox 时不重复添加。
func InstallDefaultFactory() {
	plugin.Register(defaultLoggerName, defaultFactory{})
}

const (
	logPluginType     = "log"
	defaultLoggerName = "default"
)

type defaultFactory struct{}

func (defaultFactory) Type() string { return logPluginType }

// Setup 与 tRPC 自带的日志装配器做同样的事（按配置建输出、注册日志对象），只多加一项输出；
// 注册好默认日志之后再执行 OnSetup 登记的函数，它们写的日志才会进本输出。
func (defaultFactory) Setup(name string, decoder plugin.Decoder) error {
	if decoder == nil {
		return errors.New("log config decoder empty")
	}
	cfg := log.Config{}
	if err := decoder.Decode(&cfg); err != nil {
		return err
	}
	if len(cfg) == 0 {
		return errors.New("log config output empty")
	}
	// 没有配置 caller_skip 时用 2，与 tRPC 自带的装配器一致。
	callerSkip := 2
	listed := false
	for _, output := range cfg {
		if output.CallerSkip != 0 {
			callerSkip = output.CallerSkip
		}
		listed = listed || output.Writer == WriterName
	}
	if !listed {
		cfg = append(cfg, log.OutputConfig{Writer: WriterName, Level: "info"})
	}
	logger := log.NewZapLogWithCallerSkip(cfg, callerSkip)
	if logger == nil {
		return errors.New("new zap logger fail")
	}
	log.Register(name, logger)
	if name == defaultLoggerName && current.Load() != nil {
		runSetupHooks()
	}
	return nil
}

// current 是本进程唯一的输出；默认日志装配时（配置里列了 writer: moox，或调用过 InstallDefaultFactory）才创建。
var current atomic.Pointer[sink]

type writerFactory struct{}

func (writerFactory) Type() string { return logPluginType }

func (writerFactory) Setup(_ string, decoder plugin.Decoder) error {
	output, ok := decoder.(*log.Decoder)
	if !ok {
		return fmt.Errorf("logsink: unexpected log decoder %T", decoder)
	}
	level := zap.NewAtomicLevelAt(zap.InfoLevel)
	if output.OutputConfig != nil && strings.TrimSpace(output.OutputConfig.Level) != "" {
		name := strings.ToLower(strings.TrimSpace(output.OutputConfig.Level))
		if name == "trace" { // tRPC 有 trace 级别，zap 没有
			name = "debug"
		}
		if err := level.UnmarshalText([]byte(name)); err != nil {
			return fmt.Errorf("logsink: invalid level %q", output.OutputConfig.Level)
		}
	}
	s := current.Load()
	if s == nil {
		s = newSink()
		if current.CompareAndSwap(nil, s) {
			go s.run()
		} else {
			s = current.Load()
		}
	}
	output.Core, output.ZapLevel = &core{sink: s, level: level}, level
	return nil
}

var (
	setupHooksMu sync.Mutex
	setupHooks   []func()
)

// OnSetup 登记一个在默认日志装配好之后执行的函数（只执行一次，要先调用 InstallDefaultFactory）。
// 日志插件在读配置时才装配，早于它的 init 里写的日志进不了本输出；logship 用它推迟写 process_started 与接发送方。
func OnSetup(hook func()) {
	if hook == nil {
		return
	}
	setupHooksMu.Lock()
	setupHooks = append(setupHooks, hook)
	setupHooksMu.Unlock()
}

func runSetupHooks() {
	setupHooksMu.Lock()
	hooks := setupHooks
	setupHooks = nil
	setupHooksMu.Unlock()
	for _, hook := range hooks {
		hook()
	}
}

// Attach 接上发送方，之后队列里的日志开始发送。一个进程只认第一次；进程没有装配这个输出时什么都不做。返回这次是否生效。
func Attach(identity Identity, send Send) bool {
	s := current.Load()
	if s == nil || send == nil {
		return false
	}
	return s.attach(identity, send)
}

// ProcessStarted 写关键事件 process_started（服务名、版本、启动号；版本取 packages/buildinfo）。
// 每个进程在默认日志装配好之后写一次：各组件由 logship 在 OnSetup 里写，logcenter 在自己的 main 里写。
func ProcessStarted(service string) {
	version, boot := buildinfo.Current(), ProcessBootID()
	log.GetDefaultLogger().With(log.Field{Key: EventField, Value: "process_started"}, log.Field{Key: "version", Value: version}).
		Infof("%s 启动（版本 %s，启动号 %s）", service, version, boot)
}

// Audit 把一条生命周期审计记录（暂停、恢复等，形如 "lifecycle_pause module=monitor ..."）写成关键事件，
// 事件名取第一段。给 lifecycle.Options.Audit 用。
func Audit(record string) {
	name, _, _ := strings.Cut(strings.TrimSpace(record), " ")
	if name == "" {
		name = "lifecycle"
	}
	log.GetDefaultLogger().With(log.Field{Key: EventField, Value: name}).Info(record)
}

// Event 写一条关键事件日志：name 进 EventField（日志中心按 event 精确检索），message 是给人看的一句话，
// fields 是附带的字段，键要用固定的名字（见本包的字段上限与保留键）。
//
// 日志用上下文里这次请求或这一轮的 logger，所以带上链路号和上下文已有的字段；上下文本身不改动，
// 事件名不会粘到调用方后面的日志上（log.WithContextFields 会改原消息的 logger，不能用）。
func Event(ctx context.Context, name, message string, fields ...log.Field) {
	logger, ok := codec.Message(ctx).Logger().(log.Logger)
	if !ok || logger == nil {
		logger = log.GetDefaultLogger()
	}
	// 调用位置指到写事件的那一行：本函数与 log.Info 一样在 logger 之上多一层，默认的栈层数正好对。
	logger.With(append([]log.Field{{Key: EventField, Value: name}}, fields...)...).Info(message)
}

type sink struct {
	high    chan *logshippb.LogRecord
	normal  chan *logshippb.LogRecord
	limiter *rate.Limiter
	// seq 是记录在本次启动内的序号，入队时取。
	seq atomic.Uint64

	attachMu sync.Mutex
	// attached 在接上发送方后关闭；identity、boot、send 在关闭之前写好，之后只读。
	attached chan struct{}
	identity Identity
	boot     string
	send     Send

	// flushReq 收刷新请求：后台协程把队列发空（或放弃）后关闭请求里的通道。
	flushReq chan chan struct{}

	// 以下参数测试里会改小。
	batchRecords int
	batchBytes   int
	batchWait    time.Duration
	retryMin     time.Duration
	retryMax     time.Duration
	flushTimeout time.Duration
	// after 是重发前的等待，测试里替换以记下间隔。
	after func(time.Duration) <-chan time.Time

	// 以下只在后台协程里用。
	stderr     io.Writer
	lastReport time.Time
}

func newSink() *sink {
	return &sink{
		high:         make(chan *logshippb.LogRecord, highQueueSize),
		normal:       make(chan *logshippb.LogRecord, normalQueueSize),
		limiter:      rate.NewLimiter(rateLimit, rateBurst),
		attached:     make(chan struct{}),
		flushReq:     make(chan chan struct{}),
		batchRecords: batchRecords,
		batchBytes:   batchBytes,
		batchWait:    batchWait,
		retryMin:     retryMin,
		retryMax:     retryMax,
		flushTimeout: flushTimeout,
		after:        time.After,
		stderr:       os.Stderr,
	}
}

func (s *sink) attach(identity Identity, send Send) bool {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	if s.send != nil {
		return false
	}
	s.identity, s.boot, s.send = identity, ProcessBootID(), send
	close(s.attached)
	return true
}

// write 处理一条日志。在写日志的调用里执行，只做内存操作，不阻塞。
func (s *sink) write(entry zapcore.Entry, fields []zapcore.Field) {
	if entry.Level < zapcore.InfoLevel {
		return
	}
	if !s.limiter.Allow() {
		droppedTotal.WithLabelValues("rate_limited").Inc()
		return
	}
	record := buildRecord(entry, fields)
	record.Seq = s.seq.Add(1)
	queue := s.normal
	if entry.Level >= zapcore.WarnLevel || record.GetEvent() != "" {
		queue = s.high
	}
	select {
	case queue <- record:
	default:
		droppedTotal.WithLabelValues("queue_full").Inc()
	}
}

// run 是唯一的发送协程：攒一批、发完（或丢掉）再攒下一批，所以同一时间只有一批在发。
func (s *sink) run() {
	// 接上发送方之前不取队列，日志先留在队列里；这期间的刷新请求立即答复（没有发送方，等也发不出去）。
	var waiters []chan struct{}
	for waiting := true; waiting; {
		select {
		case <-s.attached:
			waiting = false
		case done := <-s.flushReq:
			select {
			case <-s.attached: // 刚好已经接上：照常发完再答复
				waiters, waiting = append(waiters, done), false
			default:
				close(done)
			}
		}
	}
	var batchSeq uint64
	for {
		records := s.collect(&waiters)
		if len(records) == 0 {
			// 有人在等刷新而队列已空：答复。
			for _, done := range waiters {
				close(done)
			}
			waiters = nil
			continue
		}
		batchSeq++
		s.deliver(&logshippb.IngestReq{
			Component: s.identity.Component,
			Host:      s.identity.Host,
			Boot:      s.boot,
			BatchSeq:  batchSeq,
			Records:   records,
		}, &waiters)
	}
}

// take 不阻塞地取一条，先取高优先队列。
func (s *sink) take() *logshippb.LogRecord {
	select {
	case record := <-s.high:
		return record
	default:
	}
	select {
	case record := <-s.normal:
		return record
	default:
	}
	return nil
}

// collect 攒一批：满 batchRecords 条、估算满 batchBytes 或第一条进批之后 batchWait 就返回。
// 有刷新请求在等时不再等新日志，队列里有多少取多少（可能一条也没有）。
func (s *sink) collect(waiters *[]chan struct{}) []*logshippb.LogRecord {
	var (
		records []*logshippb.LogRecord
		size    int
		timer   *time.Timer
		timeout <-chan time.Time
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	add := func(record *logshippb.LogRecord) {
		records = append(records, record)
		size += recordBytes(record)
	}
	for len(records) < s.batchRecords && size < s.batchBytes {
		if record := s.take(); record != nil {
			add(record)
			continue
		}
		if len(*waiters) > 0 {
			return records
		}
		if len(records) > 0 && timer == nil {
			timer = time.NewTimer(s.batchWait)
			timeout = timer.C
		}
		select {
		case record := <-s.high:
			add(record)
		case record := <-s.normal:
			add(record)
		case done := <-s.flushReq:
			*waiters = append(*waiters, done)
		case <-timeout: // 还没有记录时为 nil，不会触发
			return records
		}
	}
	return records
}

// deliver 发一批：通道问题按 retryMin 起翻倍、最多 retryMax 的间隔原样重发，直到收下或遇到这一批本身的问题。
// 日常发送不自己设截止时间，按服务目录里 Ingest 的超时。等待重发期间收到的刷新请求记下，队列发空后再答复。
func (s *sink) deliver(req *logshippb.IngestReq, waiters *[]chan struct{}) {
	backoff := s.retryMin
	for {
		err := s.send(context.Background(), req)
		if err == nil {
			recordsTotal.Add(float64(len(req.GetRecords())))
			return
		}
		if !IsTemporary(err) {
			droppedTotal.WithLabelValues("rejected").Add(float64(len(req.GetRecords())))
			s.reportFailure("日志中心不收第 %d 批，丢弃 %d 条：%v", req.GetBatchSeq(), len(req.GetRecords()), err)
			return
		}
		s.reportFailure("发往日志中心失败，%s 后重发第 %d 批（%d 条）：%v", backoff, req.GetBatchSeq(), len(req.GetRecords()), err)
		wait := s.after(backoff)
		for waiting := true; waiting; {
			select {
			case <-wait:
				waiting = false
			case done := <-s.flushReq:
				*waiters = append(*waiters, done)
			}
		}
		backoff = min(backoff*2, s.retryMax)
	}
}

// reportFailure 把发送失败写到标准错误，每分钟最多一行。这里不能用 tRPC 日志（会重新进队列）；
// 标准错误进 journald（journalctl --user -u moox-<组件>），日志中心长时间连不上时至少在那里看得到。
func (s *sink) reportFailure(format string, args ...any) {
	now := time.Now()
	if !s.lastReport.IsZero() && now.Sub(s.lastReport) < failureReportInterval {
		return
	}
	s.lastReport = now
	fmt.Fprintf(s.stderr, "%s logsink: %s\n", now.Format(time.RFC3339), fmt.Sprintf(format, args...))
}

// flush 让后台协程把队列里现有的发完，最多等 flushTimeout。还没接上发送方时立即返回。
func (s *sink) flush() {
	timer := time.NewTimer(s.flushTimeout)
	defer timer.Stop()
	done := make(chan struct{})
	select {
	case s.flushReq <- done:
	case <-timer.C:
		return
	}
	select {
	case <-done:
	case <-timer.C:
	}
}

// recordBytes 估算一条记录编码前的字节数，用于按 1MB 攒批。
func recordBytes(r *logshippb.LogRecord) int {
	n := 32 + len(r.GetLevel()) + len(r.GetMessage()) + len(r.GetCaller()) + len(r.GetEvent()) + len(r.GetTraceId())
	for key, value := range r.GetFields() {
		n += 8 + len(key) + len(value)
	}
	return n
}

// levelName 把 zap 的级别换成上报的级别：dpanic、panic 记为 fatal。
func levelName(level zapcore.Level) string {
	switch {
	case level >= zapcore.DPanicLevel:
		return "fatal"
	case level >= zapcore.ErrorLevel:
		return "error"
	case level >= zapcore.WarnLevel:
		return "warn"
	default:
		return "info"
	}
}

// Record 把一条 zap 日志转成上报记录（字段上限、保留列名、链路号单独成列），不经本包的队列、不取序号。
// 给不装配 tRPC 日志插件、自己攒批的上报端用（云函数）。
func Record(entry zapcore.Entry, fields []zapcore.Field) *logshippb.LogRecord {
	return buildRecord(entry, fields)
}

func buildRecord(entry zapcore.Entry, fields []zapcore.Field) *logshippb.LogRecord {
	at := entry.Time
	if at.IsZero() {
		at = time.Now()
	}
	record := &logshippb.LogRecord{LoggedAt: at.UnixMilli(), Level: levelName(entry.Level), Message: truncate(entry.Message, maxMessageBytes)}
	if entry.Caller.Defined {
		record.Caller = truncate(entry.Caller.TrimmedPath(), maxCallerBytes)
	}
	if len(fields) == 0 {
		return record
	}
	encoder := zapcore.NewMapObjectEncoder()
	for _, field := range fields {
		field.AddTo(encoder)
	}
	keys := make([]string, 0, len(encoder.Fields))
	for key := range encoder.Fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := fmt.Sprint(encoder.Fields[key])
		switch {
		case key == EventField:
			record.Event = truncate(value, maxEventBytes)
		case key == TraceIDField:
			// 截断后的链路号查不到对应的链路，超长的整个不要。
			if len(value) <= maxTraceIDBytes {
				record.TraceId = strings.ToValidUTF8(value, "?")
			}
		case key == "" || reservedFieldKeys[key] || len(record.Fields) == maxFields:
		default:
			if record.Fields == nil {
				record.Fields = make(map[string]string, min(len(keys), maxFields))
			}
			record.Fields[truncate(key, maxFieldKeyBytes)] = truncate(value, maxFieldValueBytes)
		}
	}
	return record
}

// Truncate 把字符串截到不超过 limit 个字节，不切断一个 UTF-8 字符，并保证结果是合法的 UTF-8（protobuf 的 string 要求）。
func Truncate(value string, limit int) string { return truncate(value, limit) }

func truncate(value string, limit int) string {
	value = strings.ToValidUTF8(value, "?")
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// core 是交给 zap 的输出。With 累积的字段随每条日志一起处理。
type core struct {
	sink   *sink
	level  zap.AtomicLevel
	fields []zapcore.Field
}

func (c *core) Enabled(level zapcore.Level) bool { return c.level.Enabled(level) }

func (c *core) With(fields []zapcore.Field) zapcore.Core {
	merged := make([]zapcore.Field, 0, len(c.fields)+len(fields))
	merged = append(append(merged, c.fields...), fields...)
	return &core{sink: c.sink, level: c.level, fields: merged}
}

func (c *core) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(entry.Level) {
		return checked.AddCore(entry, c)
	}
	return checked
}

func (c *core) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	if entry.Level < zapcore.InfoLevel {
		return nil
	}
	all := fields
	if len(c.fields) > 0 {
		all = make([]zapcore.Field, 0, len(c.fields)+len(fields))
		all = append(append(all, c.fields...), fields...)
	}
	c.sink.write(entry, all)
	// 高于 Error 的级别（DPanic、Panic、Fatal）写完之后进程多半就退出了：先把队列发出去，否则最想留下的那一条和它前面攒着的都会丢。
	if entry.Level > zapcore.ErrorLevel {
		c.sink.flush()
	}
	return nil
}

// Sync 在进程退出时由 tRPC 调用：最多等 5 秒，把队列里剩下的发出去。
func (c *core) Sync() error {
	c.sink.flush()
	return nil
}
