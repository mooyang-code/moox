package report

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/metricspb"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"google.golang.org/protobuf/proto"
	trpc "trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
)

// 指标上报调的是 Monitor 的 ReportMetrics（经网关，调用方见服务目录）。
const (
	monitorService = "trpc.moox.monitor.MonitorMgr"
	reportMethod   = "ReportMetrics"
)

// processGateway 是本进程发指标上报用的网关客户端，见 UseGateway。
var processGateway atomic.Pointer[gatewayHolder]

type gatewayHolder struct{ invoker gatewayclient.Invoker }

// UseGateway 交进本进程发指标上报用的网关客户端。常驻组件引入 logship，由它建好网关客户端后交进来，与日志上报共用一个；
// logcenter 不引入 logship，自己建好后交进来。只有第一次生效，返回是否生效；交进来之前的上报按失败处理，下一周期再报。
func UseGateway(invoker gatewayclient.Invoker) bool {
	return invoker != nil && processGateway.CompareAndSwap(nil, &gatewayHolder{invoker: invoker})
}

func processInvoker() gatewayclient.Invoker {
	if holder := processGateway.Load(); holder != nil {
		return holder.invoker
	}
	return nil
}

// ErrInFlight means a timer tick was skipped because the previous snapshot
// is still gathering or publishing. Callers should retain the previous
// health state rather than treating this as a successful fresh report.
var ErrInFlight = errors.New("metrics report already in flight")

type Handler struct {
	cfg      Config
	gatherer prometheus.Gatherer
	// invoker 返回发上报用的网关客户端，默认是本进程经 UseGateway 交进来的那个（测试里替换）。
	invoker         func() gatewayclient.Invoker
	inFlight        atomic.Bool
	sequence        atomic.Uint64
	bootID          string
	reportErrors    prometheus.Counter
	reportLastError prometheus.Gauge
	// flushPending 表示已安排了一次补报（见 FlushOnOutputAdvance）；afterFunc 默认是 time.AfterFunc，测试可替换。
	flushPending atomic.Bool
	afterFunc    func(time.Duration, func())
	// sources 是随上报带给 Monitor 的就绪判断、模块级生命周期与代报的外部程序（见 SetReadiness 等）。
	sourcesMu sync.Mutex
	sources   reportSources
}

// reportSources 是上报里除指标之外的三项内容的来源，各组件在创建好对应的状态之后登记。
type reportSources struct {
	// Readiness 是本进程此刻的就绪判断，必须与 /readyz 用同一个判断函数（healthz.Readiness 提供）；为空时上报不带就绪字段。
	Readiness func(context.Context) (ready bool, reason string)
	// Lifecycle 是模块级生命周期（lifecycle.Controller.ReportState 提供）；为空表示组件没有生命周期。
	Lifecycle func() *metricspb.ModuleLifecycle
	// Delegates 是管理端代为上报的外部程序（因子引擎、归档 worker）。
	Delegates func(context.Context) []*metricspb.DelegatedReport
}

// SetReadiness 登记就绪判断；可以在创建处理器之后再登记（就绪状态往往晚于上报创建）。
func (h *Handler) SetReadiness(fn func(context.Context) (bool, string)) {
	h.sourcesMu.Lock()
	defer h.sourcesMu.Unlock()
	h.sources.Readiness = fn
}

// SetLifecycle 登记模块级生命周期的来源。
func (h *Handler) SetLifecycle(fn func() *metricspb.ModuleLifecycle) {
	h.sourcesMu.Lock()
	defer h.sourcesMu.Unlock()
	h.sources.Lifecycle = fn
}

// SetDelegates 登记管理端代报的外部程序。
func (h *Handler) SetDelegates(fn func(context.Context) []*metricspb.DelegatedReport) {
	h.sourcesMu.Lock()
	defer h.sourcesMu.Unlock()
	h.sources.Delegates = fn
}

// fillReport 把就绪、生命周期与代报写进这一份上报。
func (h *Handler) fillReport(ctx context.Context, report *metricspb.MetricReport) {
	h.sourcesMu.Lock()
	sources := h.sources
	h.sourcesMu.Unlock()
	if sources.Readiness != nil {
		ready, reason := sources.Readiness(ctx)
		report.Ready = proto.Bool(ready)
		if !ready {
			report.NotReadyReason = reason
		}
	}
	if sources.Lifecycle != nil {
		report.Lifecycle = sources.Lifecycle()
	}
	if sources.Delegates != nil {
		report.Delegated = sources.Delegates(ctx)
	}
}

// runTimeout 是 Run 里单次上报的时限。
const runTimeout = 10 * time.Second

// Run 每个上报周期上报一次，直到 ctx 结束；给没有 tRPC 定时服务的进程（collector-stream、egress-proxy）用。
// 启动时先报一次；失败由 Handle 记日志，下一周期重试。每次上报是一轮，各有一个追踪号。
func (h *Handler) Run(ctx context.Context) {
	ticker := time.NewTicker(h.cfg.Interval)
	defer ticker.Stop()
	for {
		callCtx, cancel := context.WithTimeout(tracecontext.Start(ctx, ""), runTimeout)
		_ = h.Handle(callCtx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// flushDelay 是补报的合并窗口：输出水位前进后最多等这么久补报一份快照，窗口内的多次前进合并成一次。
const flushDelay = time.Second

// flushTimeout 是一次补报（采集并发布快照）的最长时间，与定时上报的超时同一量级。
const flushTimeout = 30 * time.Second

var (
	advanceSubscribersMu sync.Mutex
	advanceSubscribers   []*Handler
)

// FlushOnOutputAdvance 让这个处理器在本进程的数据集输出水位前进时尽快补报一份快照，不等 30 秒的定时上报：
// Monitor 因此在约 1 秒内看到新写完的那根 K 线。只有常驻服务在注册定时上报时调用；返回的函数取消订阅（测试用）。
func (h *Handler) FlushOnOutputAdvance() (cancel func()) {
	advanceSubscribersMu.Lock()
	defer advanceSubscribersMu.Unlock()
	advanceSubscribers = append(advanceSubscribers, h)
	return func() {
		advanceSubscribersMu.Lock()
		defer advanceSubscribersMu.Unlock()
		for i, item := range advanceSubscribers {
			if item == h {
				advanceSubscribers = append(advanceSubscribers[:i:i], advanceSubscribers[i+1:]...)
				return
			}
		}
	}
}

// NotifyOutputAdvanced 由数据集输出水位前进的地方调用（DatasetMetrics、Storage View），通知已订阅的处理器补报。
func NotifyOutputAdvanced() {
	advanceSubscribersMu.Lock()
	handlers := append([]*Handler(nil), advanceSubscribers...)
	advanceSubscribersMu.Unlock()
	for _, h := range handlers {
		h.requestFlush()
	}
}

// requestFlush 安排一次补报；已经安排了就合并进去。
func (h *Handler) requestFlush() {
	if !h.flushPending.CompareAndSwap(false, true) {
		return
	}
	after := h.afterFunc
	if after == nil {
		after = func(delay time.Duration, run func()) { time.AfterFunc(delay, run) }
	}
	after(flushDelay, h.flush)
}

// flush 是一次补报，一轮一个追踪号（由 AfterFunc 触发，不经定时服务的过滤器）。
func (h *Handler) flush() {
	// 先清标记再上报：上报期间又有水位前进时会再安排一次，不会漏掉。
	h.flushPending.Store(false)
	ctx, cancel := context.WithTimeout(tracecontext.Start(trpc.BackgroundContext(), ""), flushTimeout)
	defer cancel()
	if err := h.Handle(ctx); errors.Is(err, ErrInFlight) {
		// 定时上报正在进行，它的快照可能是在这次水位前进之前采集的：稍后再补一次。
		h.requestFlush()
	}
}

func NewHandler(cfg Config) (*Handler, error) {
	return newHandler(cfg, prometheus.DefaultRegisterer, prometheus.DefaultGatherer)
}

func newHandler(cfg Config, registerer prometheus.Registerer, gatherer prometheus.Gatherer) (*Handler, error) {
	cfg = cfg.withDefaults()
	if err := validateModuleName(cfg.Module); err != nil {
		return nil, fmt.Errorf("metrics reporter: %w", err)
	}
	if strings.TrimSpace(cfg.ServiceName) == "" {
		return nil, fmt.Errorf("metrics reporter service name is required")
	}
	if err := cfg.validateIdentity(); err != nil {
		return nil, err
	}
	reportErrors, err := registerOrReuseCounter(registerer, prometheus.NewCounter(prometheus.CounterOpts{
		Name: "moox_" + cfg.Module + "_report_errors_total",
		Help: "Metric snapshot reporting failures.",
	}))
	if err != nil {
		return nil, err
	}
	reportLastError, err := registerOrReuseGauge(registerer, prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "moox_" + cfg.Module + "_report_last_error_timestamp_seconds",
		Help: "Unix timestamp of the last metric snapshot reporting failure.",
	}))
	if err != nil {
		return nil, err
	}
	return &Handler{
		cfg: cfg, gatherer: gatherer, invoker: processInvoker, bootID: cfg.BootID,
		reportErrors: reportErrors, reportLastError: reportLastError,
	}, nil
}

// Handle 采集一份快照，经网关交给 Monitor 的 ReportMetrics。上一份还没报完时跳过这一轮（返回 ErrInFlight），
// 不排队等它；失败只记日志与错误计数，下一周期再报。网关客户端可以在调用含糊失败后重发（ReportMetrics 幂等）。
func (h *Handler) Handle(ctx context.Context) error {
	if !h.inFlight.CompareAndSwap(false, true) {
		return ErrInFlight
	}
	defer h.inFlight.Store(false)
	if ctx == nil {
		ctx = trpc.BackgroundContext()
	}
	invoker := h.invoker()
	if invoker == nil {
		return h.reportError(ctx, errors.New("本进程的网关客户端还没建好，这一轮指标没有上报"))
	}
	snapshot, err := h.BuildSnapshot()
	if err != nil {
		return h.reportError(ctx, err)
	}
	report := &metricspb.MetricReport{ServiceName: h.cfg.ServiceName, InstanceId: h.cfg.InstanceID, NodeId: h.cfg.NodeID, BootId: h.bootID, ServiceVersion: h.cfg.Version, Sequence: h.sequence.Add(1), Snapshot: snapshot}
	h.fillReport(ctx, report)
	rsp := &metricspb.ReportMetricsRsp{}
	if err := invoker.Invoke(ctx, monitorService, reportMethod, report, rsp); err != nil {
		return h.reportError(ctx, fmt.Errorf("指标上报调用失败：%w", err))
	}
	if info := rsp.GetRetInfo(); info.GetCode() != commonpb.ErrorCode_SUCCESS {
		return h.reportError(ctx, fmt.Errorf("Monitor 没有收下这份指标上报（%s）：%s", info.GetCode(), info.GetMsg()))
	}
	return nil
}

func (h *Handler) reportError(ctx context.Context, err error) error {
	if err != nil {
		h.reportErrors.Inc()
		h.reportLastError.Set(float64(time.Now().Unix()))
		log.WarnContextf(ctx, "metrics snapshot report failed for %s: %v", h.cfg.ServiceName, err)
	}
	return err
}

func registerOrReuseCounter(registerer prometheus.Registerer, collector prometheus.Counter) (prometheus.Counter, error) {
	if err := registerer.Register(collector); err != nil {
		var already prometheus.AlreadyRegisteredError
		if !errors.As(err, &already) {
			return nil, fmt.Errorf("register reporter error counter: %w", err)
		}
		existing, ok := already.ExistingCollector.(prometheus.Counter)
		if !ok {
			return nil, fmt.Errorf("registered reporter error metric has type %T", already.ExistingCollector)
		}
		return existing, nil
	}
	return collector, nil
}

func registerOrReuseGauge(registerer prometheus.Registerer, collector prometheus.Gauge) (prometheus.Gauge, error) {
	if err := registerer.Register(collector); err != nil {
		var already prometheus.AlreadyRegisteredError
		if !errors.As(err, &already) {
			return nil, fmt.Errorf("register reporter error gauge: %w", err)
		}
		existing, ok := already.ExistingCollector.(prometheus.Gauge)
		if !ok {
			return nil, fmt.Errorf("registered reporter error metric has type %T", already.ExistingCollector)
		}
		return existing, nil
	}
	return collector, nil
}

func (h *Handler) BuildSnapshot() (*metricspb.MetricSnapshot, error) {
	families, err := h.gatherer.Gather()
	if err != nil {
		return nil, fmt.Errorf("gather prometheus metrics: %w", err)
	}
	var raw bytes.Buffer
	encoder := expfmt.NewEncoder(&raw, expfmt.NewFormat(expfmt.TypeTextPlain))
	familyCount, sampleCount := 0, 0
	for _, family := range families {
		name := family.GetName()
		if !IsMonitoredMetric(name) {
			continue
		}
		familyCount++
		if familyCount > h.cfg.MaxMetricFamilies {
			return nil, fmt.Errorf("metric family limit exceeded: %d", h.cfg.MaxMetricFamilies)
		}
		for _, sample := range family.GetMetric() {
			generatedLabels := 0
			switch family.GetType() {
			case io_prometheus_client.MetricType_HISTOGRAM:
				// Prometheus text exposition emits the implicit +Inf bucket in
				// addition to the finite buckets held by the DTO.
				sampleCount += 3 + len(sample.GetHistogram().GetBucket())
				if len(sample.GetHistogram().GetBucket()) > 0 {
					generatedLabels = 1
				}
			case io_prometheus_client.MetricType_SUMMARY:
				sampleCount += 2 + len(sample.GetSummary().GetQuantile())
				if len(sample.GetSummary().GetQuantile()) > 0 {
					generatedLabels = 1
				}
			default:
				sampleCount++
			}
			if len(sample.GetLabel())+generatedLabels > h.cfg.MaxLabelsPerSample {
				return nil, fmt.Errorf("label limit exceeded for %s", name)
			}
			for _, label := range sample.GetLabel() {
				if len(label.GetName()) > h.cfg.MaxLabelNameBytes || len(label.GetValue()) > h.cfg.MaxLabelValueBytes {
					return nil, fmt.Errorf("label byte limit exceeded for %s", name)
				}
			}
		}
		if sampleCount > h.cfg.MaxSamples {
			return nil, fmt.Errorf("sample limit exceeded: %d", h.cfg.MaxSamples)
		}
		if err := encoder.Encode(family); err != nil {
			return nil, fmt.Errorf("encode metric family %s: %w", name, err)
		}
		if raw.Len() > h.cfg.MaxUncompressedBytes {
			return nil, fmt.Errorf("uncompressed metric limit exceeded: %d", h.cfg.MaxUncompressedBytes)
		}
	}
	checksum := sha256.Sum256(raw.Bytes())
	// 跨主机时由网关客户端统一压缩，这里只发 Prometheus 文本原文。
	if raw.Len() > h.cfg.MaxUncompressedBytes {
		return nil, fmt.Errorf("uncompressed metric limit exceeded: %d", h.cfg.MaxUncompressedBytes)
	}
	return &metricspb.MetricSnapshot{
		SchemaVersion:             1,
		CollectionIntervalSeconds: uint32(h.cfg.Interval / time.Second),
		Format:                    metricspb.ExpositionFormat_EXPOSITION_FORMAT_PROMETHEUS_TEXT,
		Data:                      raw.Bytes(), MetricFamilyCount: uint32(familyCount), SampleCount: uint32(sampleCount), DataSha256: checksum[:],
	}, nil
}

// Keep the generated client_model import in this module-owned implementation;
// it documents that families are encoded as complete protobuf metric families.
var _ = &io_prometheus_client.Metric{}
