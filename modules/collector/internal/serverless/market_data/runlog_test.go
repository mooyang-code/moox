package marketdata

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/model"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"trpc.group/trpc-go/trpc-go/log"
)

// fakeGateway 是入口网关客户端的替身：记下发往日志中心的批次，Storage 的调用直接成功。
type fakeGateway struct {
	mu      sync.Mutex
	batches []*logshippb.IngestReq
	err     error
	closed  int
}

func (g *fakeGateway) Invoke(_ context.Context, service, method string, req, rsp any) error {
	if service != ingestService || method != ingestMethod {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.batches = append(g.batches, proto.Clone(req.(*logshippb.IngestReq)).(*logshippb.IngestReq))
	if g.err != nil {
		return g.err
	}
	rsp.(*logshippb.IngestRsp).RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
	return nil
}

func (g *fakeGateway) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed++
	return nil
}

func infoRecord(message string) *logshippb.LogRecord {
	return &logshippb.LogRecord{Level: "info", Message: message, Fields: map[string]string{"log_type": "market_fetch_batch"}}
}

// 一批带流的身份与 no_wait；批次序号与记录序号在实例内跨调用递增，不从 1 重新开始。
func TestRunLogFlushSendsOneNoWaitBatchWithIncreasingSequences(t *testing.T) {
	logs := newRunLog("crypto", "boot-1")
	gateway := &fakeGateway{}
	logs.Report(infoRecord("a"))
	logs.Report(infoRecord("b"))
	require.NoError(t, logs.Flush(context.Background(), gateway))
	require.NoError(t, logs.Flush(context.Background(), gateway), "缓冲为空时不发")
	logs.Report(infoRecord("c"))
	require.NoError(t, logs.Flush(context.Background(), gateway))

	require.Len(t, gateway.batches, 2)
	first, second := gateway.batches[0], gateway.batches[1]
	require.Equal(t, "scf-collector", first.GetComponent())
	require.Equal(t, "crypto", first.GetHost())
	require.Equal(t, "boot-1", first.GetBoot())
	require.True(t, first.GetNoWait())
	require.Equal(t, uint64(1), first.GetBatchSeq())
	require.Equal(t, uint64(2), second.GetBatchSeq())
	require.Equal(t, []uint64{1, 2}, []uint64{first.GetRecords()[0].GetSeq(), first.GetRecords()[1].GetSeq()})
	require.Equal(t, uint64(3), second.GetRecords()[0].GetSeq())
	require.Positive(t, second.GetRecords()[0].GetLoggedAt())
}

// 发送失败：这一批丢掉、不留到下一次，批次序号照样递增；没有网关客户端时不发，记录留到下一次。
func TestRunLogFlushDropsFailedBatchAndKeepsRecordsWithoutGateway(t *testing.T) {
	logs := newRunLog("crypto", "boot-1")
	logs.Report(infoRecord("a"))
	require.NoError(t, logs.Flush(context.Background(), nil))
	failing := &fakeGateway{err: errors.New("connection refused")}
	require.ErrorContains(t, logs.Flush(context.Background(), failing), "丢弃第 1 批（1 条）")
	gateway := &fakeGateway{}
	logs.Report(infoRecord("b"))
	require.NoError(t, logs.Flush(context.Background(), gateway))
	require.Len(t, gateway.batches, 1)
	require.Equal(t, uint64(2), gateway.batches[0].GetBatchSeq())
	require.Len(t, gateway.batches[0].GetRecords(), 1)
	require.Equal(t, "b", gateway.batches[0].GetRecords()[0].GetMessage())
}

// 缓冲最多 200 条、512KB，超出时丢最旧的：批次摘要与提交在最后上报，大量失败项挤不掉它们。
func TestRunLogDropsOldestBeyondLimits(t *testing.T) {
	logs := newRunLog("crypto", "boot-1")
	for i := 0; i < 500; i++ {
		logs.Report(&logshippb.LogRecord{Level: "warn", Message: "failure"})
	}
	logs.Report(infoRecord("batch summary"))
	logs.Report(infoRecord("commit"))
	gateway := &fakeGateway{}
	require.NoError(t, logs.Flush(context.Background(), gateway))
	records := gateway.batches[0].GetRecords()
	require.Len(t, records, maxRunLogRecords)
	require.Equal(t, "commit", records[len(records)-1].GetMessage())
	require.Equal(t, "batch summary", records[len(records)-2].GetMessage())
	require.Equal(t, uint64(502), records[len(records)-1].GetSeq())

	big := newRunLog("crypto", "boot-1")
	for i := 0; i < 150; i++ {
		big.Report(&logshippb.LogRecord{Level: "warn", Message: strings.Repeat("m", 4096)})
	}
	require.NoError(t, big.Flush(context.Background(), gateway))
	total := 0
	for _, record := range gateway.batches[1].GetRecords() {
		total += len(record.GetMessage())
	}
	require.LessOrEqual(t, total, maxRunLogBytes)
	require.Less(t, len(gateway.batches[1].GetRecords()), 150)
}

// 放进缓冲时按日志中心的上限整理：非法 UTF-8（GBK 行情源的错误文字）换掉，否则整批编码失败；消息与字段值截断；不合格的链路号去掉。
func TestRunLogSanitizesRecords(t *testing.T) {
	logs := newRunLog("crypto", "boot-1")
	logs.Report(&logshippb.LogRecord{
		Level: "warn", Message: "bad \xc4\xe3 " + strings.Repeat("x", 5000), TraceId: "has space",
		Fields: map[string]string{"error": "\xb2\xbb\xd6\xa7\xb3\xd6", "attempt_trace": strings.Repeat("t", 2000)},
	})
	gateway := &fakeGateway{}
	require.NoError(t, logs.Flush(context.Background(), gateway))
	record := gateway.batches[0].GetRecords()[0]
	_, err := proto.Marshal(gateway.batches[0])
	require.NoError(t, err, "整理后的批次能编码")
	require.LessOrEqual(t, len(record.GetMessage()), 4096)
	require.LessOrEqual(t, len(record.GetFields()["attempt_trace"]), 1024)
	require.Empty(t, record.GetTraceId())
}

// 冷启动记录每个实例只有一条，字段与 E.3 的表一致。
func TestRunLogColdStartOncePerInstance(t *testing.T) {
	t.Setenv("MOOX_CODE_PACKAGE_ID", "pkg-1")
	t.Setenv("TENCENTCLOUD_REGION", "ap-hongkong")
	logs := newRunLog("crypto", "boot-1")
	logs.recordColdStart("fn-1")
	logs.recordColdStart("fn-1")
	gateway := &fakeGateway{}
	require.NoError(t, logs.Flush(context.Background(), gateway))
	records := gateway.batches[0].GetRecords()
	require.Len(t, records, 1)
	fields := records[0].GetFields()
	require.Equal(t, "cold_start", fields["log_type"])
	require.Equal(t, "fn-1", fields["function"])
	require.Equal(t, "ap-hongkong", fields["region"])
	require.Equal(t, "pkg-1", fields["code_package_id"])
	require.Contains(t, fields, "version")
	require.Contains(t, fields, "num_cpu")
	require.Len(t, fields, 6)
	require.Empty(t, records[0].GetEvent(), "冷启动也不写 event 列")
}

// 函数里打的 Warn 进这次调用的同一批并带链路号；Info 不进。
func TestWarnLogsGoIntoTheBatchWithTraceID(t *testing.T) {
	previous := log.GetDefaultLogger()
	t.Cleanup(func() { log.SetLogger(previous) })
	logs := newRunLog("crypto", "boot-1")
	installWarnLogs(logs)
	ctx := tracecontext.Start(context.Background(), "request-1")
	log.InfoContextf(ctx, "routine info")
	log.WarnContextf(ctx, "collector_http_failed domain=%s", "api.binance.com")
	gateway := &fakeGateway{}
	require.NoError(t, logs.Flush(context.Background(), gateway))
	records := gateway.batches[0].GetRecords()
	require.Len(t, records, 1)
	require.Equal(t, "warn", records[0].GetLevel())
	require.Equal(t, "request-1", records[0].GetTraceId())
	require.Contains(t, records[0].GetMessage(), "collector_http_failed")
	require.NotEmpty(t, records[0].GetCaller())
}

func backfillEvent(t *testing.T, requestID string) json.RawMessage {
	t.Helper()
	req := marketfetch.Request{
		BatchID: "backfill-1", BatchKind: domain.BatchKindBackfill, SpaceID: "crypto", DatasetID: "bars-a", Frequency: "1m",
		Provider: "binance", SourceID: "spot_http", MarketType: "spot", RequestID: requestID,
		Items:   []domain.CollectionItem{{InstanceID: "backfill|1m|BTC-USDT", SubjectID: "BTC-USDT", Provider: "binance", SourceID: "spot_http", MarketType: "spot", DataType: "kline", DatasetID: "bars-a", Frequency: "1m", StartTime: "2026-10-11T00:00:00Z", BarLimit: 100}},
		Targets: []domain.WriteTarget{{ID: "bars-a|1m|BTC-USDT", SpaceID: "crypto", InstanceID: "backfill|1m|BTC-USDT", TaskID: "bars-a", DatasetID: "bars-a", Frequency: "1m"}},
	}
	rawReq, err := json.Marshal(req)
	require.NoError(t, err)
	var data map[string]any
	require.NoError(t, json.Unmarshal(rawReq, &data))
	raw, err := json.Marshal(model.CloudFunctionEvent{Action: model.EventActionMarketFetch, Source: "moox_backfill", RequestID: "runtime-request", Data: data})
	require.NoError(t, err)
	return raw
}

// 补采：运行记录的 trace_id 是块 ID；发送在关闭客户端之前，带 no_wait。
// panic：这一批里有 panic 那条带调用栈的 Error 记录，外层照常转成失败响应。
func TestHandlerSendsLogsBeforeClosingGatewayAndRecordsPanic(t *testing.T) {
	t.Setenv("MOOX_SPACE_ID", "crypto")
	gateway := &fakeGateway{}
	logs := newRunLog("crypto", "boot-1")
	panicking := false
	handler := &Handler{logs: logs, NewMarketFetch: func() *marketfetch.Handler {
		return &marketfetch.Handler{
			NewGateway: func() (marketfetch.Gateway, error) {
				gateway.mu.Lock()
				defer gateway.mu.Unlock()
				require.Zero(t, gateway.closed, "上一次调用的客户端已关闭，这次新建")
				return gateway, nil
			},
			Execute: func(ctx context.Context, request marketfetch.Request, _ marketfetch.Storage) (*marketfetch.BatchCompleted, error) {
				if panicking {
					panic("boom")
				}
				log.WarnContextf(ctx, "something odd")
				return &marketfetch.BatchCompleted{BatchID: request.BatchID, Status: "succeeded"}, nil
			},
		}
	}}
	previous := log.GetDefaultLogger()
	t.Cleanup(func() { log.SetLogger(previous) })
	installWarnLogs(logs)

	response, err := handler.HandleRequest(context.Background(), backfillEvent(t, "bf|chunk-1"))
	require.NoError(t, err)
	require.True(t, response.(*model.Response).Success)
	require.Len(t, gateway.batches, 1)
	require.Equal(t, 1, gateway.closed)
	batch := gateway.batches[0]
	require.True(t, batch.GetNoWait())
	var traced bool
	for _, record := range batch.GetRecords() {
		if record.GetMessage() == "something odd" {
			traced = record.GetTraceId() == "bf|chunk-1"
		}
	}
	require.True(t, traced, "函数里的 Warn 带这次调用的链路号（补采的块 ID）")
	require.Equal(t, "cold_start", batch.GetRecords()[0].GetFields()["log_type"], "第一次调用带上冷启动记录")

	gateway.closed = 0
	panicking = true
	response, err = handler.HandleRequest(context.Background(), backfillEvent(t, "bf|chunk-2"))
	require.NoError(t, err)
	require.False(t, response.(*model.Response).Success, "panic 照常转成失败响应")
	require.Len(t, gateway.batches, 2)
	second := gateway.batches[1]
	require.Equal(t, uint64(2), second.GetBatchSeq())
	var found *logshippb.LogRecord
	for _, record := range second.GetRecords() {
		if strings.Contains(record.GetMessage(), "market_data_scf_panic error=boom") {
			found = record
		}
	}
	require.NotNil(t, found, "这一批里有 panic 那条记录")
	require.Equal(t, "error", found.GetLevel())
	require.Equal(t, "bf|chunk-2", found.GetTraceId())
	require.Contains(t, found.GetMessage(), "goroutine", "带调用栈")
}

// 没经过发送点就返回的调用（定时触发没有到期的频率）留下的记录，在下一次发送时一起发。
func TestEarlyReturnRecordsWaitForTheNextSend(t *testing.T) {
	t.Setenv("MOOX_SPACE_ID", "crypto")
	t.Setenv("MOOX_SCF_FUNCTION_NAME", "function-1")
	t.Setenv(marketfetch.PlanEnvName, testPlanEnv(t))
	gateway := &fakeGateway{}
	logs := newRunLog("crypto", "boot-1")
	now := time.Date(2026, 10, 11, 13, 0, 3, 0, time.UTC)
	handler := &Handler{logs: logs, NewMarketFetch: func() *marketfetch.Handler {
		return &marketfetch.Handler{
			Now:             func() time.Time { return now },
			NewGateway:      func() (marketfetch.Gateway, error) { return gateway, nil },
			PlanPeriodValid: func(marketfetch.PlanMarket, string, time.Time) bool { return now.Minute() == 0 },
			Execute: func(_ context.Context, request marketfetch.Request, _ marketfetch.Storage) (*marketfetch.BatchCompleted, error) {
				return &marketfetch.BatchCompleted{BatchID: request.BatchID, Status: "succeeded"}, nil
			},
		}
	}}
	early := now
	now = early.Add(time.Minute) // 13:01 没有到期的频率：no_work，不建客户端、不发
	response, err := handler.HandleRequest(context.Background(), timerEvent("2026-10-11T13:01:00Z"))
	require.NoError(t, err)
	require.Equal(t, "no_work", response.(*model.Response).Message)
	require.Empty(t, gateway.batches)

	now = early
	_, err = handler.HandleRequest(context.Background(), timerEvent("2026-10-11T13:00:00Z"))
	require.NoError(t, err)
	require.Len(t, gateway.batches, 1)
	records := gateway.batches[0].GetRecords()
	require.NotEmpty(t, records)
	require.Equal(t, "cold_start", records[0].GetFields()["log_type"], "no_work 那次调用的冷启动记录留到这一次发")
	require.Equal(t, uint64(1), gateway.batches[0].GetBatchSeq())
}
