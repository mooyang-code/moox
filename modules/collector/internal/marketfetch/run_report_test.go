package marketfetch

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/stretchr/testify/require"
)

type recordingReporter struct {
	mu      sync.Mutex
	entries []*logshippb.LogRecord
	flushed int
	invoker gatewayclient.Invoker
	err     error
}

func (r *recordingReporter) Report(record *logshippb.LogRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, record)
}

func (r *recordingReporter) Flush(_ context.Context, invoker gatewayclient.Invoker) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushed++
	r.invoker = invoker
	return r.err
}

func TestReportItemFailureAndBatchCarryTheFieldsNeededForAnalysis(t *testing.T) {
	reporter := &recordingReporter{}
	pipeline := &KlinePipeline{Reporter: reporter, SpaceID: "crypto", FunctionName: "moox-fetch-plan-crypto-swap-hongkong-000"}
	req := Request{RequestID: "req-1", DatasetID: "ds", Frequency: "1m", BatchKind: domain.BatchKindRealtime}
	item := domain.CollectionItem{SubjectID: "BTC-USDT"}
	cause := errors.New("timeout: context deadline exceeded")
	result := failureResult(item, domain.ItemOutcomeNetworkError, "network_error", cause)
	start := time.Date(2026, 10, 12, 3, 14, 0, 0, time.UTC)
	pipeline.reportItemFailure(req, result, "BTCUSDT", "binance", 3, 4200*time.Millisecond, start, start.Add(time.Minute), cause)
	pipeline.reportBatch(req, 48, 1, 5*time.Second, 40*time.Second)

	require.Len(t, reporter.entries, 2)
	failure := reporter.entries[0]
	require.Equal(t, "warn", failure.GetLevel())
	require.Equal(t, "req-1", failure.GetTraceId(), "请求 ID 进 trace_id 列")
	require.Contains(t, failure.GetMessage(), "BTC-USDT")
	require.Equal(t, "market_fetch_item_failure", failure.Fields["log_type"])
	require.Equal(t, "BTC-USDT", failure.Fields["subject_id"])
	require.Equal(t, "3", failure.Fields["attempts"])
	require.Equal(t, "4200", failure.Fields["fetch_ms"])
	require.Equal(t, "network_error", failure.Fields["error_type"])
	require.Contains(t, failure.Fields["error"], "context deadline exceeded")
	require.Equal(t, "2026-10-12T03:14:00Z", failure.Fields["window_start"])
	require.NotContains(t, failure.Fields, "space_id", "空间由流的主机表示")
	require.NotContains(t, failure.Fields, "request_id")
	batch := reporter.entries[1]
	require.Equal(t, "info", batch.GetLevel())
	require.Equal(t, "market_fetch_batch", batch.Fields["log_type"])
	require.Equal(t, "48", batch.Fields["planned"])
	require.Equal(t, "1", batch.Fields["failed"])
}

// 发送不影响采集结果：失败只写一行标准输出；没有装 Reporter 时什么都不做。发送时拿到的是这次调用的入口网关客户端。
func TestFlushLogsPassesTheInvocationGatewayAndNeverFails(t *testing.T) {
	reporter := &recordingReporter{err: errors.New("logcenter unavailable")}
	handler := &Handler{Reporter: reporter}
	gateway := &fakeInvoker{}
	handler.flushLogs(context.Background(), gateway)
	require.Equal(t, 1, reporter.flushed)
	require.Same(t, gateway, reporter.invoker)
	(&Handler{}).flushLogs(context.Background(), gateway)
}

type fakeInvoker struct{}

func (*fakeInvoker) Invoke(context.Context, string, string, any, any) error { return nil }

// 慢发送不能吃掉函数返回需要的时间：受预留与函数截止时间余量约束。
type blockingReporter struct{ recordingReporter }

func (r *blockingReporter) Flush(ctx context.Context, _ gatewayclient.Invoker) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestFlushLogsRespectsBudgetAndReturnMargin(t *testing.T) {
	handler := &Handler{Reporter: &blockingReporter{}, LogReserve: 800 * time.Millisecond}
	parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := time.Now()
	handler.flushLogs(parent, nil)
	elapsed := time.Since(started)
	require.Less(t, elapsed, 1100*time.Millisecond, "发送不超过预留（800ms）加调度余量")

	// 预留再大，一次发送也不超过 logFlushTimeout。
	long := &Handler{Reporter: &blockingReporter{}, LogReserve: 5 * time.Second}
	started = time.Now()
	long.flushLogs(parent, nil)
	require.Less(t, time.Since(started), logFlushTimeout+300*time.Millisecond)
	require.GreaterOrEqual(t, time.Since(started), logFlushTimeout-50*time.Millisecond)

	// 距函数截止时间不足一个预留时，发送必须在“截止时间减返回余量”之前结束，给函数返回留出时间。
	short, cancelShort := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancelShort()
	deadline, _ := short.Deadline()
	handler.flushLogs(short, nil)
	require.Less(t, time.Until(deadline), 500*time.Millisecond)
	require.GreaterOrEqual(t, time.Until(deadline), reportReturnMargin-40*time.Millisecond, "发送结束时离函数截止时间至少还有返回余量")

	// 剩余时间已不足返回余量：直接跳过，不调用 Flush（记录留在缓冲里，下一次调用一起发）。
	reporter := &recordingReporter{}
	skipped := &Handler{Reporter: reporter}
	tight, cancelTight := context.WithTimeout(context.Background(), reportReturnMargin/2)
	defer cancelTight()
	skipped.flushLogs(tight, nil)
	require.Zero(t, reporter.flushed)
}

// panic 时：发送前把 panic 写成带调用栈的 Error 记录放进这一批，发送之后再重新 panic，交给外层转成失败响应。
func TestSendLogsOnReturnRecordsPanicThenRepanics(t *testing.T) {
	reporter := &recordingReporter{}
	handler := &Handler{Reporter: reporter}
	ctx := tracecontext.Start(context.Background(), "chunk-1")
	recovered := func() (value any) {
		defer func() { value = recover() }()
		func() {
			defer handler.sendLogsOnReturn(ctx, nil)()
			panic("boom")
		}()
		return nil
	}()
	require.Equal(t, "boom", recovered, "发送之后照常往外 panic")
	require.Equal(t, 1, reporter.flushed)
	require.Len(t, reporter.entries, 1)
	record := reporter.entries[0]
	require.Equal(t, "error", record.GetLevel())
	require.Equal(t, "chunk-1", record.GetTraceId())
	require.Contains(t, record.GetMessage(), "market_data_scf_panic error=boom")
	require.Contains(t, record.GetMessage(), "TestSendLogsOnReturnRecordsPanicThenRepanics", "带 panic 处的调用栈")

	// 没有装 Reporter（本地执行端）时不 recover，panic 照常往外传。
	plain := &Handler{}
	require.PanicsWithValue(t, "plain", func() {
		defer plain.sendLogsOnReturn(ctx, nil)()
		panic("plain")
	})
}

// E.3 字段表：每类记录的字段与计划一致（数据齐全时），个数不超过 32、值不超过 1KB，没有记录写 event 列。
func TestRunRecordsMatchTheFieldTable(t *testing.T) {
	reporter := &recordingReporter{}
	pipeline := &KlinePipeline{Reporter: reporter, SpaceID: "crypto", FunctionName: "fn"}
	req := Request{RequestID: "r", DatasetID: "ds", Frequency: "1m", BatchKind: domain.BatchKindRealtime, TimerLateMS: 900}
	closeAt := time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC)
	req.EntryAt = closeAt
	cause := errors.New(strings.Repeat("e", 2000))
	pipeline.reportItemFailure(req, failureResult(domain.CollectionItem{SubjectID: "S"}, domain.ItemOutcomeNetworkError, "network_error", cause), "SYM", "binance", 3, time.Second, closeAt, closeAt.Add(time.Minute), cause)
	timings := []itemTiming{{
		Recorded: true, Subject: "S", Symbol: "SYM", Provider: "binance", Outcome: domain.ItemOutcomeSuccess,
		Queue: 10 * time.Millisecond, Fetch: 1500 * time.Millisecond, StartedAt: closeAt.Add(time.Second), Attempts: 2,
		HTTP: httpclient.TraceSnapshot{Requests: 2, NewConns: 2, DNSMs: 1, ConnectMs: 30, TLSMs: 60, TTFBMs: 800, LastStatus: 200, LastDomain: "api.binance.com", RemoteIP: "1.2.3.4:443",
			Attempts: []httpclient.TraceAttempt{{Domain: "api.binance.com", Phase: "wait_response", Kind: "timeout", Ms: 1200, Reused: true}, {Domain: strings.Repeat("d", 1500), Phase: "done", Status: 200, Ms: 300}}},
	}}
	pipeline.reportBatch(req, 1, 1, time.Second, time.Second,
		batchTimingFields(timings, closeAt.Add(time.Second), closeAt.Add(3*time.Second), closeAt),
		runtimeFields(req, closeAt.Add(2*time.Second), probeResult{maxLag: 5 * time.Millisecond, goroutines: 12}),
		map[string]string{"used_weight": "120"}) // 已用权重来自行情源的全局计数，这里直接补上
	pipeline.reportSlowItems(req, timings, closeAt)
	pipeline.reportCommit(req, 25, 1, 120*time.Millisecond, closeAt.Add(4*time.Second), closeAt, errors.New("storage busy"))

	common := []string{"log_type", "function", "batch_kind", "dataset_id", "frequency"}
	want := map[string][]string{
		"market_fetch_batch": append(append([]string{}, common...),
			"planned", "failed", "fetch_ms", "window_left_ms", "since_close_start_ms", "since_close_fetch_end_ms",
			"item_p50_ms", "item_p90_ms", "item_max_ms", "queue_max_ms", "connect_p90_ms", "tls_p90_ms", "ttfb_p50_ms", "ttfb_p90_ms",
			"timer_late_ms", "entry_to_start_ms", "sched_lag_max_ms", "used_weight", "fail_total", "phase_max", "fail", "http", "runtime"),
		"market_fetch_item_failure": append(append([]string{}, common...),
			"subject_id", "symbol", "provider", "outcome", "error_type", "error", "attempts", "fetch_ms", "window_start", "window_end"),
		"market_fetch_item_slow": append(append([]string{}, common...),
			"subject_id", "symbol", "provider", "endpoint", "remote_addr", "outcome", "http_status", "attempts", "http_requests",
			"conn_new", "conn_reused", "fetch_ms", "queue_ms", "dns_ms", "connect_ms", "tls_ms", "ttfb_ms", "attempt_trace", "since_close_start_ms"),
		"market_fetch_commit": append(append([]string{}, common...),
			"rows", "datasets", "commit_ms", "since_close_done_ms", "error"),
	}
	counts := map[string]int{"market_fetch_batch": 28, "market_fetch_item_failure": 15, "market_fetch_item_slow": 24, "market_fetch_commit": 10}
	levels := map[string]string{"market_fetch_batch": "info", "market_fetch_item_failure": "warn", "market_fetch_item_slow": "info", "market_fetch_commit": "warn"}
	require.Len(t, reporter.entries, 4)
	for _, record := range reporter.entries {
		logType := record.Fields["log_type"]
		var keys []string
		for key, value := range record.Fields {
			keys = append(keys, key)
			require.LessOrEqual(t, len(value), 1024, "%s 的 %s 超过 1KB", logType, key)
		}
		sort.Strings(keys)
		expected := append([]string(nil), want[logType]...)
		sort.Strings(expected)
		require.Equal(t, expected, keys, logType)
		require.Len(t, keys, counts[logType], logType)
		require.LessOrEqual(t, len(keys), 32)
		require.Empty(t, record.GetEvent(), "记录类型在 log_type 字段，不写 event 列")
		require.Equal(t, "r", record.GetTraceId())
		require.Equal(t, levels[logType], record.GetLevel(), logType)
		require.NotEmpty(t, record.GetMessage())
	}
	require.Len(t, reporter.entries[0].Fields["error"], runErrorLimit)
}
