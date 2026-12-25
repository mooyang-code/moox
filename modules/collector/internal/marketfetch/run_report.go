package marketfetch

import (
	"fmt"
	"strconv"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
)

// 运行记录（批次摘要、失败项、慢项、提交）发往日志中心：函数自己的程序日志不够用，排查“为什么某个标的这一分钟没采到”
// 要按标的、频率、错误类型检索，分析耗时要对数值字段求分位数。记录在调用结束前一次发出（见 handler.go 的 flushLogs），失败不影响采集。
//
// 记录类型放在普通字段 log_type，不写 event 列：“只看错误与关键事件”看的是 event，每天几万条运行记录会把它挤满。
// 空间由流的主机表示，请求 ID（补采时是块 ID）进 trace_id 列，都不再作为字段。每条最多 32 个字段、值最多 1KB（日志中心的上限）。
const (
	runLogTypeItemFailure = "market_fetch_item_failure"
	runLogTypeBatch       = "market_fetch_batch"
	runErrorLimit         = 600
)

// runRecord 组一条运行记录：带上公共字段（记录类型、函数、批次类型、数据集、频率），空值的字段不带。
func (p *KlinePipeline) runRecord(level, logType, message string, req Request, fields map[string]string) *logshippb.LogRecord {
	out := map[string]string{
		"log_type": logType, "function": p.FunctionName, "batch_kind": string(req.BatchKind),
		"dataset_id": req.DatasetID, "frequency": req.Frequency,
	}
	for key, value := range fields {
		out[key] = value
	}
	for key, value := range out {
		if value == "" {
			delete(out, key)
		}
	}
	return &logshippb.LogRecord{LoggedAt: time.Now().UnixMilli(), Level: level, Message: message, TraceId: req.RequestID, Fields: out}
}

// reportItemFailure 上报一个失败项：包含错误全文、尝试次数与取数耗时，用来判断重试是否有效。
func (p *KlinePipeline) reportItemFailure(req Request, result domain.ItemResult, symbol, provider string, attempts int, elapsed time.Duration, windowStart, windowEnd time.Time, cause error) {
	if p == nil || p.Reporter == nil {
		return
	}
	message := ""
	if cause != nil {
		message = domain.TruncateText(cause.Error(), runErrorLimit)
	}
	p.Reporter.Report(p.runRecord("warn", runLogTypeItemFailure,
		fmt.Sprintf("取数失败 %s（%s，尝试 %d 次）：%s", result.SubjectID, result.ErrorType, attempts, message), req, map[string]string{
			"subject_id": result.SubjectID, "symbol": symbol, "provider": provider,
			"outcome": string(result.Outcome), "error_type": result.ErrorType, "error": message,
			"attempts": strconv.Itoa(attempts), "fetch_ms": strconv.FormatInt(elapsed.Milliseconds(), 10),
			"window_start": formatReportTime(windowStart), "window_end": formatReportTime(windowEnd),
		}))
}

// reportBatch 上报一次取数批次的摘要：条数、失败数、取数耗时与剩余窗口，用来统计整体效率。
// extra 是阶段耗时汇总（run_timing.go）与运行时字段（run_runtime.go）。
func (p *KlinePipeline) reportBatch(req Request, planned, failed int, fetch time.Duration, windowLeft time.Duration, extra ...map[string]string) {
	if p == nil || p.Reporter == nil {
		return
	}
	fields := map[string]string{
		"planned": strconv.Itoa(planned), "failed": strconv.Itoa(failed),
		"fetch_ms": strconv.FormatInt(fetch.Milliseconds(), 10), "window_left_ms": strconv.FormatInt(windowLeft.Milliseconds(), 10),
	}
	for _, more := range extra {
		for key, value := range more {
			fields[key] = value
		}
	}
	// 已用权重：行情源按出口 IP 统计的当前分钟总用量（含同一 IP 上其他函数），用来估算离限额还有多远。
	if used := marketdata.TakeUsedWeight(); used > 0 {
		fields["used_weight"] = strconv.Itoa(used)
	}
	p.Reporter.Report(p.runRecord("info", runLogTypeBatch,
		fmt.Sprintf("取数批次 %s %s：%d 项，失败 %d 项，取数 %dms", req.DatasetID, req.Frequency, planned, failed, fetch.Milliseconds()), req, fields))
}

func formatReportTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}
