package marketfetch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/model"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/logship/logshippb"
	"github.com/mooyang-code/moox/packages/tencentenv"
	"github.com/mooyang-code/moox/packages/tracecontext"
)

// Handler is the short-lived SCF action handler. Dependencies are built per
// invocation so there is no resident worker, timer, or job lease in SCF.
type Handler struct {
	NewStorage func() (Storage, error)
	// Execute is a test seam for the timer entrypoint. Production leaves it nil
	// and uses the market-specific common pipeline; tests can prove the Timer
	// contract without making an external exchange request.
	Execute func(context.Context, Request, Storage) (*BatchCompleted, error)
	// NewKlinePipeline 由组合根提供：按请求的（市场，品种，频率，数据源，限速）装一条 K 线流水线。
	NewKlinePipeline PipelineFactory
	ResolveSymbol    SymbolResolver
	// SpaceID 是执行端所属空间；为空时读 MOOX_SPACE_ID（SCF 函数）。本地执行端显式设置，不依赖进程环境。
	SpaceID string
	Now     func() time.Time
	// PlanPeriodValid 判断采集计划里某个频率的目标周期是否需要执行（交易时段市场跳过非交易桶）；nil 表示总是执行。
	PlanPeriodValid func(market PlanMarket, frequency string, period time.Time) bool
	// Reporter 收这次调用的运行记录，调用结束前发往日志中心；只有云函数入口装。
	Reporter ItemReporter
	// LogReserve 是从工作截止时间里给日志发送预留的时间，不足 minLogResponseReserve 时按它算。
	LogReserve time.Duration
	// NewGateway 建这次调用到外部入口的网关客户端（Storage 写入与日志发送共用）；为空时按 SCF 环境建。测试注入替身。
	NewGateway func() (Gateway, error)
	// RespectParentDeadline 为真时（本地执行端 collector-stream），单次调用的预算直接沿用调用方 ctx 的截止时间
	// （实时定时拉取为周期 StorageDeadline，本地补采为 chunkInvokeLimit），不受云函数 60 秒执行上限截断；
	// 为假时（云函数 SCF）沿用 MOOX_FETCH_TIMEOUT_SECONDS（默认 60 秒）约束。
	RespectParentDeadline bool
}

// Gateway 是一次调用用的入口网关客户端（*gatewayclient.Client）。
type Gateway interface {
	gatewayclient.Invoker
	Close() error
}

// PipelineFactory 装一条 K 线流水线。来源按路由分配的（市场，品种）按 frequency 取路由的候选链，不看 provider、limits；
// backfill 为真（补缺口、补历史，见 Request.UsesBackfillChain）时取该频率配置的补采候选链，没配置时与实时同一条。
// 其余的用 provider 指定的那一个数据源（source_id 取行情源目录里登记的），limits 非空时按它设置数据源限流与熔断阈值，不看 backfill。
type PipelineFactory func(storage Storage, marketID string, instrumentType marketdata.InstrumentType, frequency, provider string, limits *FeedLimits, backfill bool) (*KlinePipeline, error)

const (
	defaultStorageTimeout      = 5 * time.Second
	instrumentNamesReadTimeout = 250 * time.Millisecond
	minLogResponseReserve      = 750 * time.Millisecond
)

func NewHandler() *Handler { return &Handler{} }

// spaceID 返回执行端所属空间：显式设置优先，否则读 SCF 函数环境。
func (h *Handler) spaceID() string {
	if spaceID := strings.TrimSpace(h.SpaceID); spaceID != "" {
		return spaceID
	}
	return strings.TrimSpace(os.Getenv("MOOX_SPACE_ID"))
}

// prepareInvocation 为这次调用建立一条到外部入口的连接，给 Storage 适配器与日志发送使用，返回它与关闭函数。
// 注入了 Storage 适配器时不建连接（返回的网关为空，由调用方负责）。不在冷启动时建长期客户端：实例冻结期间连接容易失效。
func (h *Handler) prepareInvocation() (*Handler, gatewayclient.Invoker, func(), error) {
	invocation := *h
	if invocation.NewStorage != nil {
		return &invocation, nil, func() {}, nil
	}
	newGateway := h.NewGateway
	if newGateway == nil {
		newGateway = func() (Gateway, error) { return newSCFEntryClient() }
	}
	gateway, err := newGateway()
	if err != nil {
		return nil, nil, nil, err
	}
	invocation.NewStorage = func() (Storage, error) {
		return NewMarketStorage(gateway)
	}
	return &invocation, gateway, func() { _ = gateway.Close() }, nil
}

// MarketFetchEvent 构造调用行情函数的事件（手动与补采调用使用）。
func MarketFetchEvent(req Request) (map[string]any, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	data := map[string]any{}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	event := map[string]any{
		"action":     "market_fetch",
		"request_id": req.BatchID,
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"data":       data,
	}
	// 校验的是实际作为 ClientContext 发送的整个事件，并给 SCF 的 128KB 上限留出余量。
	encoded, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	if len(encoded) > 120*1024 {
		return nil, fmt.Errorf("market_fetch client context exceeds 120KB")
	}
	return event, nil
}

// HandleWithFunctionName 处理手动调用与补采：只写行，不涉及周期状态。请求里的函数名只是提示，
// 以腾讯云运行时提供的函数身份为准。
func (h *Handler) HandleWithFunctionName(ctx context.Context, event model.CloudFunctionEvent, functionName string) (*model.Response, error) {
	return h.handleWithFunctionName(ctx, event, functionName)
}

func (h *Handler) handleWithFunctionName(ctx context.Context, event model.CloudFunctionEvent, runtimeFunctionName string) (*model.Response, error) {
	if h == nil {
		return nil, fmt.Errorf("market fetch handler is nil")
	}
	var req Request
	if err := decodeRequest(event.Data, &req); err != nil {
		return &model.Response{Success: false, Message: err.Error(), RequestID: event.RequestID, Timestamp: time.Now().UTC()}, nil
	}
	if req.RequestID == "" {
		req.RequestID = event.RequestID
	}
	// The runtime identity is authoritative. Keep the environment/payload
	// fallback only for direct library callers without a Tencent context.
	if runtimeFunctionName = strings.TrimSpace(runtimeFunctionName); runtimeFunctionName != "" {
		req.FunctionName = runtimeFunctionName
	} else if strings.TrimSpace(req.FunctionName) == "" {
		req.FunctionName = strings.TrimSpace(os.Getenv("MOOX_SCF_FUNCTION_NAME"))
	}
	if expectedSpaceID := h.spaceID(); expectedSpaceID == "" {
		return &model.Response{Success: false, Message: "MOOX_SPACE_ID is required", RequestID: req.RequestID, Timestamp: time.Now().UTC()}, nil
	} else if req.SpaceID != expectedSpaceID {
		return &model.Response{Success: false, Message: fmt.Sprintf("market_fetch space_id %q does not match function space %q", req.SpaceID, expectedSpaceID), RequestID: req.RequestID, Timestamp: time.Now().UTC()}, nil
	}
	if req.Concurrency == 0 {
		req.Concurrency = DefaultConcurrency
	}
	invocationHandler, gateway, closeGateway, err := h.prepareInvocation()
	if err != nil {
		return nil, err
	}
	// 关闭客户端的 defer 写在发送日志的 defer 之前：后者先执行，发送时客户端还在。
	defer closeGateway()
	if tracecontext.FromContext(ctx) == "" {
		// 链路号：上下文已有就沿用；否则用请求的 request_id（补采时是块 ID），请求没带时 Execute 已换成事件的、再退到运行时的 RequestId。
		ctx = tracecontext.Start(ctx, req.RequestID)
	}
	defer h.sendLogsOnReturn(ctx, gateway)()
	ctx = gatewayclient.WithCallMetadata(ctx, gatewayclient.CallMetadata{SpaceID: req.SpaceID})
	return invocationHandler.handleRequest(ctx, req)
}

func (h *Handler) handleRequest(ctx context.Context, req Request) (*model.Response, error) {
	if h.NewStorage == nil {
		return nil, fmt.Errorf("market Storage factory is required")
	}
	budgetCtx, cancel := h.executionContext(ctx)
	defer cancel()
	storage, err := h.NewStorage()
	if err != nil {
		return nil, err
	}
	storageTimeout := defaultStorageTimeout
	if req.FetchLimits != nil && req.FetchLimits.StorageTimeoutMS > 0 {
		storageTimeout = time.Duration(req.FetchLimits.StorageTimeoutMS) * time.Millisecond
	}
	commitReserve := storageCommitReserve(storageTimeout, h.LogReserve)
	writeCtx, writeCancel := contextWithReserve(budgetCtx, commitReserve-storageTimeout)
	defer writeCancel()
	storage = &reservedDeadlineStorage{Storage: storage, parent: writeCtx, timeout: storageTimeout}
	var payload *BatchCompleted
	if h.Execute != nil {
		payload, err = h.Execute(budgetCtx, req, storage)
	} else {
		if h.NewKlinePipeline == nil {
			return nil, fmt.Errorf("没有配置 K 线流水线的装配函数")
		}
		// 品种以请求写明的为准；没写时由市场的标的规则按 market_type 决定。
		marketID := firstNonEmptyString(req.MarketID, req.SpaceID)
		instrumentType := marketdata.InstrumentType(strings.ToLower(strings.TrimSpace(req.InstrumentType)))
		if instrumentType == "" {
			if instrumentType, err = DefaultInstrumentType(marketID, req.MarketType); err != nil {
				return nil, err
			}
		}
		pipeline, pipelineErr := h.NewKlinePipeline(storage, marketID, instrumentType, req.Frequency, req.Provider, req.FetchLimits, req.UsesBackfillChain())
		if pipelineErr != nil {
			return nil, pipelineErr
		}
		// 单一来源的 source_id 以行情源目录登记的为准：请求和取数项里带的值（可能是登记变更前生成的）对齐到流水线绑定的那一个。
		if pipeline.SourceID != "" {
			req.SourceID = pipeline.SourceID
			for index := range req.Items {
				req.Items[index].SourceID = pipeline.SourceID
			}
		}
		pipeline.DatasetID = strings.TrimSpace(req.DatasetID)
		pipeline.Now = h.Now
		pipeline.Reporter = h.Reporter
		pipeline.FunctionName = req.FunctionName
		workCtx, workCancel := contextWithReserve(budgetCtx, commitReserve)
		defer workCancel()
		payload, err = pipeline.Execute(workCtx, req)
	}
	if err != nil {
		return nil, err
	}
	status := ""
	if payload != nil {
		status = payload.Status
	}
	return &model.Response{Success: status == "succeeded" || status == "partial_failed", Message: status, Data: payload, RequestID: req.RequestID, Timestamp: time.Now().UTC()}, nil
}

// sendLogsOnReturn 返回调用结束时用 defer 执行的函数：把这次调用攒下的运行记录发往日志中心（panic 时同样执行）。
// 发生 panic 时先 recover，把 panic 写成一条带调用栈的 Error 记录放进这一批，发送之后再重新 panic，交给外层照常转成失败响应；
// 否则 panic 那一行要到外层 recover 时才打，这一批已经发走了。没有装 Reporter（本地执行端）时什么都不做，panic 照常往外传。
// recover 必须由 defer 直接调用的函数调用，所以这里返回闭包，写法是 defer h.sendLogsOnReturn(ctx, gateway)()。
func (h *Handler) sendLogsOnReturn(ctx context.Context, invoker gatewayclient.Invoker) func() {
	return func() {
		if h == nil || h.Reporter == nil {
			return
		}
		recovered := recover()
		if recovered != nil {
			h.Reporter.Report(&logshippb.LogRecord{
				LoggedAt: time.Now().UnixMilli(), Level: "error", TraceId: tracecontext.FromContext(ctx),
				Message: fmt.Sprintf("market_data_scf_panic error=%v stack=%s", recovered, debug.Stack()),
			})
		}
		h.flushLogs(ctx, invoker)
		if recovered != nil {
			panic(recovered)
		}
	}
}

// flushLogs 把攒下的运行记录发往日志中心：同步、有界，失败只往标准输出写一行，不重试、不影响采集结果。
// 时限为 LogReserve（至少 750ms）与 logFlushTimeout 中较小的一个，且在函数截止时间之前留出返回余量，所以慢发送不会吃掉函数返回需要的时间。
// 剩余时间不够时不发，记录留在实例的缓冲里，下一次调用一起发。
// 发送路径不能写 tRPC 日志：Warn 及以上会回到同一个缓冲里。
func (h *Handler) flushLogs(parent context.Context, invoker gatewayclient.Invoker) {
	if h == nil || h.Reporter == nil {
		return
	}
	reserve := max(h.LogReserve, minLogResponseReserve)
	end := time.Now().Add(reserve)
	if deadline, ok := parent.Deadline(); ok {
		if latest := deadline.Add(-reportReturnMargin); latest.Before(end) {
			end = latest
		}
	}
	budget := min(time.Until(end), logFlushTimeout)
	if budget <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), budget)
	defer cancel()
	// logcenter 是全局服务：不带这次调用的空间头。
	ctx = gatewayclient.WithCallMetadata(ctx, gatewayclient.CallMetadata{})
	if err := h.Reporter.Flush(ctx, invoker); err != nil {
		fmt.Fprintf(os.Stdout, "%s market_fetch_log_flush_failed: %v\n", time.Now().UTC().Format(time.RFC3339), err)
	}
}

// reportReturnMargin 是日志发送结束到函数截止时间之间必须留出的返回余量。
const reportReturnMargin = 200 * time.Millisecond

// logFlushTimeout 是一次日志发送的时间上限。
const logFlushTimeout = 1500 * time.Millisecond

func contextWithReserve(parent context.Context, reserve time.Duration) (context.Context, context.CancelFunc) {
	if reserve <= 0 {
		return context.WithCancel(parent)
	}
	if deadline, ok := parent.Deadline(); ok {
		workDeadline := deadline.Add(-reserve)
		if workDeadline.Before(time.Now()) {
			workDeadline = time.Now().Add(time.Millisecond)
		}
		return context.WithDeadline(parent, workDeadline)
	}
	return context.WithTimeout(parent, 8*time.Second)
}

type reservedDeadlineStorage struct {
	Storage
	parent        context.Context
	timeout       time.Duration
	mu            sync.Mutex
	writeDeadline time.Time
}

var _ periodStorage = (*reservedDeadlineStorage)(nil)

func (s *reservedDeadlineStorage) UpsertFields(_ context.Context, rows []*storagepb.Row) error {
	ctx, cancel := s.storageContext()
	defer cancel()
	return s.Storage.UpsertFields(ctx, rows)
}

func (s *reservedDeadlineStorage) CommitTimeSeriesBatch(_ context.Context, expectation *storagepb.DatasetPeriodExpectation, rows []*storagepb.TimeSeriesBatchRow) error {
	storage, err := s.periodStorage("CommitTimeSeriesBatch")
	if err != nil {
		return err
	}
	ctx, cancel := s.storageContext()
	defer cancel()
	return storage.CommitTimeSeriesBatch(ctx, expectation, rows)
}

func (s *reservedDeadlineStorage) periodStorage(method string) (periodStorage, error) {
	storage, ok := s.Storage.(periodStorage)
	if !ok {
		return nil, fmt.Errorf("%s requires a Storage client with the complete period commit contract", method)
	}
	return storage, nil
}

func (s *reservedDeadlineStorage) ListInstrumentNames(ctx context.Context, spaceID string, subjectIDs []string) (map[string]string, error) {
	reader, ok := s.Storage.(instrumentNameReader)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, instrumentNamesReadTimeout)
	defer cancel()
	return reader.ListInstrumentNames(ctx, spaceID, subjectIDs)
}

func (s *reservedDeadlineStorage) storageContext() (context.Context, context.CancelFunc) {
	// Provider work has an earlier deadline than this reserved write phase.
	// Keep parent cancellation, but share one write deadline across all RPCs.
	parent := s.parent
	if parent == nil {
		parent = context.Background()
	}
	if s.timeout <= 0 {
		return context.WithCancel(parent)
	}
	s.mu.Lock()
	if s.writeDeadline.IsZero() {
		s.writeDeadline = time.Now().Add(s.timeout)
	}
	deadline := s.writeDeadline
	s.mu.Unlock()
	return context.WithDeadline(parent, deadline)
}

// storageCommitReserve 给 Storage 写入保留完整的配置超时，再加上日志发送的预留：
// Storage 经 SCF -> 网关 -> Storage Primary，不能与日志发送共用一个超时。
func storageCommitReserve(storage, logs time.Duration) time.Duration {
	if storage <= 0 {
		storage = defaultStorageTimeout
	}
	return storage + max(logs, minLogResponseReserve)
}

func (h *Handler) executionContext(parent context.Context) (context.Context, context.CancelFunc) {
	if h != nil && h.RespectParentDeadline {
		if deadline, ok := parent.Deadline(); ok {
			if time.Until(deadline) <= 0 {
				return context.WithTimeout(parent, time.Millisecond)
			}
			return context.WithCancel(parent)
		}
	}
	return executionContext(parent)
}

func executionContext(parent context.Context) (context.Context, context.CancelFunc) {
	seconds := envInt("MOOX_FETCH_TIMEOUT_SECONDS", tencentenv.CollectorTimerTimeoutSeconds)
	budget := time.Duration(seconds) * time.Second
	if deadline, ok := parent.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < budget {
			budget = remaining
		}
	}
	if budget <= 0 {
		budget = time.Millisecond
	}
	return context.WithTimeout(parent, budget)
}

func envInt(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

func decodeRequest(data map[string]interface{}, request *Request) error {
	if len(data) == 0 {
		return fmt.Errorf("market_fetch data is required")
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("encode market_fetch data: %w", err)
	}
	if len(raw) > 128*1024 {
		return fmt.Errorf("market_fetch data exceeds 128KB")
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(request); err != nil {
		return fmt.Errorf("decode market_fetch data: %w", err)
	}
	return request.validate()
}
