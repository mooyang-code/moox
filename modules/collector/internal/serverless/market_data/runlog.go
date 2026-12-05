package marketdata

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/buildinfo"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/report/logsink"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/plugin"
)

// 云函数的日志经这次调用的入口网关报给日志中心（日志中心设计 5.1 的云函数部分）：
//
//   - 一个函数实例一个缓冲（runLog），冷启动时建好，跨调用保留；运行记录（marketfetch 的批次摘要、失败项、慢项、提交）、
//     冷启动记录、函数里 Warn 及以上的程序日志都放进来。
//   - 每次调用在提交之后、返回之前发一批（marketfetch 的 flushLogs），收下即回（no_wait），失败丢弃、不重试。
//     没经过发送点就返回的调用（定时触发没有到期的频率、建客户端之前出错、出口探测）留下的记录在下一次发送时一起发。
//   - 流是 scf-collector@<空间>（不按函数分流，流太碎会拖慢存储），启动号在冷启动时生成；
//     批次序号与每条记录的序号在实例内跨调用递增（函数单实例单并发）。
//
// 云函数不引入 packages/logship（它装配常驻组件的 tRPC 日志插件），只借用 logsink 的记录转换。
const (
	runLogComponent = "scf-collector"
	ingestService   = "trpc.moox.logcenter.LogCenter"
	ingestMethod    = "Ingest"
	// maxRunLogRecords 与 maxRunLogBytes 是缓冲的上限（也就是一批的上限），超出时丢最旧的。
	maxRunLogRecords = 200
	maxRunLogBytes   = 512 << 10
	// 一条记录的上限，与日志中心的写入校验一致。
	maxMessageBytes    = 4096
	maxFieldValueBytes = 1024
	// warnWriterName 是只收 Warn 及以上、写进缓冲的 tRPC 日志输出。
	warnWriterName = "moox_scf"
)

// runLog 是实例级的日志缓冲，实现 marketfetch.ItemReporter。
type runLog struct {
	host string
	boot string

	mu        sync.Mutex
	seq       uint64
	batchSeq  uint64
	records   []*logshippb.LogRecord
	sizes     []int
	bytes     int
	coldStart sync.Once
}

func newRunLog(host, boot string) *runLog {
	return &runLog{host: host, boot: boot}
}

// Report 放进一条记录：先按日志中心的上限整理（合法 UTF-8、消息与字段值截断、不合格的追踪号去掉），再取一个序号。
// 超过 200 条或 512KB 时丢最旧的：失败项在取数期间就上报，批次摘要与提交在最后，丢旧的留得住它们。
func (l *runLog) Report(record *logshippb.LogRecord) {
	if l == nil || record == nil {
		return
	}
	record.Message = logsink.Truncate(record.GetMessage(), maxMessageBytes)
	for key, value := range record.GetFields() {
		record.Fields[key] = logsink.Truncate(value, maxFieldValueBytes)
	}
	if record.GetTraceId() != "" && !tracecontext.Valid(record.GetTraceId()) {
		record.TraceId = ""
	}
	if record.GetLoggedAt() == 0 {
		record.LoggedAt = time.Now().UnixMilli()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	record.Seq = l.seq
	size := recordSize(record)
	l.records = append(l.records, record)
	l.sizes = append(l.sizes, size)
	l.bytes += size
	drop := 0
	for len(l.records)-drop > maxRunLogRecords || l.bytes > maxRunLogBytes && len(l.records)-drop > 1 {
		l.bytes -= l.sizes[drop]
		drop++
	}
	if drop > 0 {
		l.records = append([]*logshippb.LogRecord(nil), l.records[drop:]...)
		l.sizes = append([]int(nil), l.sizes[drop:]...)
	}
}

// Flush 把缓冲里的记录作为一批发给日志中心（带 no_wait），先清空缓冲再发：发不出去的这一批丢掉，不留到下一次。
// 批次序号不论成败都递增。invoker 为空（没有建入口网关客户端）时不发，记录留到下一次。
func (l *runLog) Flush(ctx context.Context, invoker gatewayclient.Invoker) error {
	if l == nil || invoker == nil {
		return nil
	}
	l.mu.Lock()
	records := l.records
	if len(records) == 0 {
		l.mu.Unlock()
		return nil
	}
	l.records, l.sizes, l.bytes = nil, nil, 0
	l.batchSeq++
	req := &logshippb.IngestReq{Component: runLogComponent, Host: l.host, Boot: l.boot, BatchSeq: l.batchSeq, Records: records, NoWait: true}
	l.mu.Unlock()
	rsp := &logshippb.IngestRsp{}
	if err := invoker.Invoke(ctx, ingestService, ingestMethod, req, rsp); err != nil {
		return fmt.Errorf("发往日志中心失败，丢弃第 %d 批（%d 条）：%w", req.GetBatchSeq(), len(records), err)
	}
	if info := rsp.GetRetInfo(); info.GetCode() != commonpb.ErrorCode_SUCCESS {
		return fmt.Errorf("日志中心不收第 %d 批（%d 条，%s）：%s", req.GetBatchSeq(), len(records), info.GetCode(), info.GetMsg())
	}
	return nil
}

// recordColdStart 在实例的第一次调用里写一条冷启动记录（版本、代码包、地域、函数、CPU 数）。
// 地域取云函数运行时的内置变量 TENCENTCLOUD_REGION，代码包 ID 取对账器写进函数环境的 MOOX_CODE_PACKAGE_ID。
func (l *runLog) recordColdStart(functionName string) {
	if l == nil {
		return
	}
	l.coldStart.Do(func() {
		version, packageID := buildinfo.Current(), strings.TrimSpace(os.Getenv("MOOX_CODE_PACKAGE_ID"))
		fields := map[string]string{
			"log_type": "cold_start", "function": functionName, "region": strings.TrimSpace(os.Getenv("TENCENTCLOUD_REGION")),
			"version": version, "code_package_id": packageID, "num_cpu": strconv.Itoa(runtime.NumCPU()),
		}
		for key, value := range fields {
			if value == "" {
				delete(fields, key)
			}
		}
		l.Report(&logshippb.LogRecord{
			Level: "info", Fields: fields,
			Message: fmt.Sprintf("云函数实例冷启动（函数 %s，版本 %s，代码包 %s）", functionName, version, packageID),
		})
	})
}

// recordSize 估算一条记录编码后的字节数（按字段长度加少量开销），用来按 512KB 截断一批。
func recordSize(record *logshippb.LogRecord) int {
	n := 32 + len(record.GetLevel()) + len(record.GetMessage()) + len(record.GetCaller()) + len(record.GetEvent()) + len(record.GetTraceId())
	for key, value := range record.GetFields() {
		n += 8 + len(key) + len(value)
	}
	return n
}

// installWarnLogs 给默认 logger 加一个只收 Warn 及以上的输出，记录进缓冲：控制台输出照旧（tRPC 的默认配置），
// 另加一项 moox_scf。tracecontext.Start 每次调用都取当时的默认 logger，所以这些日志带得上追踪号。
// 只在云函数入口冷启动时调用一次（本地执行端也用本包的 Execute，不能放在 init 里）。
func installWarnLogs(logs *runLog) {
	log.RegisterWriter(warnWriterName, warnWriter{logs: logs})
	log.Register("default", log.NewZapLogWithCallerSkip(log.Config{
		{Writer: "console", Level: "debug", Formatter: "console"},
		{Writer: warnWriterName, Level: "warn"},
	}, 2))
}

// warnWriter 是 tRPC 日志输出的装配器：输出就是 warnCore。
type warnWriter struct{ logs *runLog }

func (warnWriter) Type() string { return "log" }

func (w warnWriter) Setup(_ string, decoder plugin.Decoder) error {
	output, ok := decoder.(*log.Decoder)
	if !ok {
		return fmt.Errorf("moox_scf: unexpected log decoder %T", decoder)
	}
	level := zap.NewAtomicLevelAt(zapcore.WarnLevel)
	output.Core, output.ZapLevel = &warnCore{logs: w.logs, level: level}, level
	return nil
}

// warnCore 把 Warn 及以上的日志经 logsink 的记录转换放进缓冲。With 累积的字段（含 trace_id）随每条日志一起处理。
type warnCore struct {
	logs   *runLog
	level  zap.AtomicLevel
	fields []zapcore.Field
}

func (c *warnCore) Enabled(level zapcore.Level) bool { return c.level.Enabled(level) }

func (c *warnCore) With(fields []zapcore.Field) zapcore.Core {
	merged := make([]zapcore.Field, 0, len(c.fields)+len(fields))
	merged = append(append(merged, c.fields...), fields...)
	return &warnCore{logs: c.logs, level: c.level, fields: merged}
}

func (c *warnCore) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(entry.Level) {
		return checked.AddCore(entry, c)
	}
	return checked
}

func (c *warnCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	all := fields
	if len(c.fields) > 0 {
		all = make([]zapcore.Field, 0, len(c.fields)+len(fields))
		all = append(append(all, c.fields...), fields...)
	}
	c.logs.Report(logsink.Record(entry, all))
	return nil
}

func (*warnCore) Sync() error { return nil }
