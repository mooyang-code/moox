package report

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/metricspb"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeInvoker 记下每次经网关的调用，代替本进程的网关客户端。
type fakeInvoker struct {
	services []string
	methods  []string
	reports  []*metricspb.MetricReport
	err      error
	// retInfo 是 Monitor 回的结果，为空时按成功。
	retInfo *commonpb.RetInfo
}

func (f *fakeInvoker) Invoke(_ context.Context, service, method string, req, rsp any) error {
	f.services = append(f.services, service)
	f.methods = append(f.methods, method)
	f.reports = append(f.reports, req.(*metricspb.MetricReport))
	if f.err != nil {
		return f.err
	}
	info := f.retInfo
	if info == nil {
		info = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
	}
	rsp.(*metricspb.ReportMetricsRsp).RetInfo = info
	return nil
}

type blockingGatherer struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *blockingGatherer) Gather() ([]*io_prometheus_client.MetricFamily, error) {
	g.once.Do(func() { close(g.started) })
	<-g.release
	return nil, nil
}

func validConfig(serviceName string) Config {
	return Config{Module: "monitor", ServiceName: serviceName, InstanceID: serviceName + "@node-a", NodeID: "node-a", BootID: "boot-a"}
}

// newTestHandler 建一个上报处理器：invoker 为空时表示网关客户端还没建好，gatherer 为空时用默认注册表。
func newTestHandler(cfg Config, invoker *fakeInvoker, gatherer prometheus.Gatherer) (*Handler, error) {
	h, err := NewHandler(cfg)
	if err != nil {
		return nil, err
	}
	h.invoker = func() gatewayclient.Invoker {
		if invoker == nil {
			return nil
		}
		return invoker
	}
	if gatherer != nil {
		h.gatherer = gatherer
	}
	return h, nil
}

func TestBuildSnapshotPreservesFamiliesAndLimits(t *testing.T) {
	registry := prometheus.NewRegistry()
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "moox_reporter_dataset_last_success_timestamp_seconds", Help: "reporter help"}, []string{"kind"})
	if err := registry.Register(gauge); err != nil {
		t.Fatal(err)
	}
	gauge.WithLabelValues("unit").Set(42)
	cfg := validConfig("monitor")
	h, err := newTestHandler(cfg, nil, registry)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := h.BuildSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.GetSampleCount() != 1 {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	if len(snapshot.GetDataSha256()) != 32 {
		t.Fatalf("checksum length = %d", len(snapshot.GetDataSha256()))
	}
	raw := snapshot.GetData()
	if !strings.Contains(string(raw), "# HELP moox_reporter_dataset_last_success_timestamp_seconds reporter help") || !strings.Contains(string(raw), "# TYPE moox_reporter_dataset_last_success_timestamp_seconds gauge") {
		t.Fatalf("family metadata missing: %s", raw)
	}
}

func TestBuildSnapshotFiltersAndRejectsOversize(t *testing.T) {
	registry := prometheus.NewRegistry()
	for _, name := range []string{"moox_included_dataset_last_success_timestamp_seconds", "go_excluded_metric"} {
		g := prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: name})
		if err := registry.Register(g); err != nil {
			t.Fatal(err)
		}
		g.Set(1)
	}
	cfg := validConfig("monitor")
	cfg.MaxUncompressedBytes = 8
	h, err := newTestHandler(cfg, nil, registry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.BuildSnapshot(); err == nil {
		t.Fatal("expected uncompressed limit error")
	}
}

func TestBuildSnapshotCountsFlattenedHistogramSamples(t *testing.T) {
	registry := prometheus.NewRegistry()
	hist := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "moox_reporter_dataset_expected_interval_seconds", Help: "histogram", Buckets: []float64{1, 2}})
	if err := registry.Register(hist); err != nil {
		t.Fatal(err)
	}
	hist.Observe(1.5)
	h, err := newTestHandler(validConfig("monitor"), nil, registry)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := h.BuildSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.GetSampleCount() != 5 { // sum, count, two finite buckets, and +Inf
		t.Fatalf("sample count = %d, want 5", snapshot.GetSampleCount())
	}
}

func TestBuildSnapshotSendsOnlyMonitoredFamilies(t *testing.T) {
	registry := prometheus.NewRegistry()
	for _, name := range []string{"moox_demo_dataset_last_success_timestamp_seconds", "moox_demo_request_duration_seconds", "moox_timer_job_runs_total"} {
		g := prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: name})
		if err := registry.Register(g); err != nil {
			t.Fatal(err)
		}
		g.Set(1)
	}
	h, err := newTestHandler(validConfig("monitor"), nil, registry)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := h.BuildSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.GetMetricFamilyCount() != 1 {
		t.Fatalf("families = %d, want only the monitored one", snapshot.GetMetricFamilyCount())
	}
}

func TestDefaultConfigKeepsSnapshotLimitsLargeEnough(t *testing.T) {
	cfg := DefaultConfig("monitor", "moox_monitor")
	if cfg.MaxSamples < 100000 || cfg.MaxUncompressedBytes < 16*1024*1024 {
		t.Fatalf("metric snapshot limits are too small: %+v", cfg)
	}
}

func TestNewHandlerRegistersReportErrorMetricsWithoutLabels(t *testing.T) {
	registry := prometheus.NewRegistry()
	h, err := newHandler(validConfig("moox-monitor"), registry, registry)
	require.NoError(t, err)
	require.Same(t, registry, h.gatherer)
	families, err := registry.Gather()
	require.NoError(t, err)
	requireMetricFamily(t, families, "moox_monitor_report_errors_total")
	requireMetricFamily(t, families, "moox_monitor_report_last_error_timestamp_seconds")
	requireNoLabels(t, families, "service", "module", "subject_id", "job_id", "error")
}

// 一份上报经网关调 Monitor 的 ReportMetrics，请求体就是 MetricReport，序号从 1 起。
func TestHandleSendsReportToMonitor(t *testing.T) {
	registry := prometheus.NewRegistry()
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "moox_reporter_dataset_last_success_timestamp_seconds", Help: "report"})
	require.NoError(t, registry.Register(gauge))
	invoker := &fakeInvoker{}
	cfg := validConfig("moox-monitor")
	cfg.InstanceID = "instance-a"
	h, err := newTestHandler(cfg, invoker, registry)
	require.NoError(t, err)
	require.NoError(t, h.Handle(context.Background()))
	require.Equal(t, []string{"trpc.moox.monitor.MonitorMgr"}, invoker.services)
	require.Equal(t, []string{"ReportMetrics"}, invoker.methods)
	report := invoker.reports[0]
	require.Equal(t, "moox-monitor", report.GetServiceName())
	require.Equal(t, "instance-a", report.GetInstanceId())
	require.Equal(t, "boot-a", report.GetBootId())
	require.EqualValues(t, 1, report.GetSequence())
	require.EqualValues(t, 1, report.GetSnapshot().GetMetricFamilyCount())
	require.NoError(t, h.Handle(context.Background()))
	require.EqualValues(t, 2, invoker.reports[1].GetSequence())
}

func TestHandleSkipsOverlappingInvocations(t *testing.T) {
	registry := prometheus.NewRegistry()
	invoker := &fakeInvoker{}
	h, err := newTestHandler(validConfig("moox-monitor"), invoker, registry)
	require.NoError(t, err)

	gatherer := &blockingGatherer{started: make(chan struct{}), release: make(chan struct{})}
	h.gatherer = gatherer
	firstDone := make(chan error, 1)
	go func() { firstDone <- h.Handle(context.Background()) }()

	select {
	case <-gatherer.started:
	case <-time.After(time.Second):
		t.Fatal("first report did not start gathering")
	}

	secondDone := make(chan error, 1)
	go func() { secondDone <- h.Handle(context.Background()) }()
	select {
	case err := <-secondDone:
		require.ErrorIs(t, err, ErrInFlight)
	case <-time.After(time.Second):
		t.Fatal("overlapping report was queued behind the slow report")
	}
	require.Empty(t, invoker.reports)

	close(gatherer.release)
	require.NoError(t, <-firstDone)
	require.Len(t, invoker.reports, 1)
	require.NoError(t, h.Handle(context.Background()))
	require.Len(t, invoker.reports, 2)
}

// 调用失败、Monitor 不收都算这一轮上报失败：返回错误并计数，下一周期再报。
func TestHandleReportsInvokeAndRejectErrors(t *testing.T) {
	registry := prometheus.NewRegistry()
	invoker := &fakeInvoker{err: errors.New("gateway down")}
	h, err := newTestHandler(validConfig("monitor"), invoker, registry)
	require.NoError(t, err)

	err = h.Handle(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gateway down")

	invoker.err = nil
	invoker.retInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_INVALID_PARAM, Msg: "指标上报不合法：checksum mismatch"}
	err = h.Handle(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "checksum mismatch")
	require.Equal(t, 2.0, testutil.ToFloat64(h.reportErrors))
}

// 网关客户端还没交进来时这一轮按失败处理，不占上报序号。
func TestHandleFailsUntilTheGatewayClientIsReady(t *testing.T) {
	h, err := newTestHandler(validConfig("monitor"), nil, prometheus.NewRegistry())
	require.NoError(t, err)
	require.ErrorContains(t, h.Handle(context.Background()), "网关客户端还没建好")
	require.Zero(t, h.sequence.Load())
}

// UseGateway 只认第一次交进来的网关客户端，处理器默认用它。
func TestUseGatewayKeepsTheFirstClient(t *testing.T) {
	previous := processGateway.Load()
	processGateway.Store(nil)
	t.Cleanup(func() { processGateway.Store(previous) })
	require.Nil(t, processInvoker())
	require.False(t, UseGateway(nil))
	first, second := &fakeInvoker{}, &fakeInvoker{}
	require.True(t, UseGateway(first))
	require.False(t, UseGateway(second))
	h, err := newHandler(validConfig("monitor"), prometheus.NewRegistry(), prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, h.Handle(context.Background()))
	require.Len(t, first.reports, 1)
	require.Empty(t, second.reports)
}
