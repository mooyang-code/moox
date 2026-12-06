package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/hostmetrics"
	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	monitorrpc "github.com/mooyang-code/moox/modules/monitor/internal/rpc"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/metricspb"
	"github.com/mooyang-code/moox/packages/report"
	"github.com/mooyang-code/moox/packages/timerjob"
	"github.com/prometheus/client_golang/prometheus"
	"trpc.group/trpc-go/trpc-database/timer"
	trpc "trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/server"
)

func registerMetricsReporter(s *server.Server, runtime *Runtime) *report.ModuleMetrics {
	if s == nil {
		if runtime != nil {
			runtime.setMetricsReporterState(false, fmt.Errorf("monitor server is unavailable"))
		}
		return nil
	}
	moduleMetrics, err := report.NewModuleMetrics(prometheus.DefaultRegisterer, "monitor", report.HealthCheckIDsForModule("monitor"))
	if err != nil {
		if runtime != nil {
			runtime.setMetricsReporterState(false, err)
		}
		return nil
	}
	h, err := report.NewHandler(report.DefaultConfig("monitor", "monitor"))
	if err != nil {
		if runtime != nil {
			runtime.setMetricsReporterState(false, err)
		}
		log.WarnContextf(trpc.BackgroundContext(), "monitor metrics reporter disabled: %v", err)
		return moduleMetrics
	}
	if runtime != nil {
		h.SetReadiness(runtime.readiness)
		h.SetLifecycle(func() *metricspb.ModuleLifecycle { return runtime.life.Load().ReportState() })
	}
	service := s.Service("trpc.moox.monitor.metrics.timer")
	if service == nil {
		if runtime != nil {
			runtime.setMetricsReporterState(false, fmt.Errorf("metrics timer service is not configured"))
		}
		log.Warn("monitor metrics timer service is not configured, skip register")
		return moduleMetrics
	}
	timer.RegisterHandlerService(service, timerjob.KeepRunning("monitor_metrics", func(ctx context.Context) error {
		err := h.Handle(ctx)
		if errors.Is(err, report.ErrInFlight) {
			// A slow snapshot is still active. Keep the previous readiness state;
			// a skipped tick is neither a fresh success nor a new failure.
			return nil
		}
		if runtime != nil {
			runtime.setMetricsReporterState(err == nil, err)
		}
		return err
	}))
	return moduleMetrics
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// metricReportIngest 处理各组件经 ReportMetrics 送来的指标上报：校验身份、解析快照、按白名单过滤后入库，并记下写入成败
// （进 Monitor 自己的就绪判断）。样本的观测时刻与上报方的最后上报时间都取收到这份上报的时刻。没有启用服务指标时收下即丢弃。
// 上报本身不合法时返回包着 monitorrpc.ErrInvalidReport 的错误，写库失败原样返回。
func metricReportIngest(
	messageStore *monmetrics.MetricMessageStore,
	moduleMetrics *report.ModuleMetrics,
	runtime *Runtime,
	enabled bool,
) func(context.Context, *metricspb.MetricReport) error {
	return func(ctx context.Context, metricReport *metricspb.MetricReport) error {
		if !enabled {
			return nil
		}
		if messageStore == nil {
			return errors.New("服务指标库没有初始化")
		}
		if strings.TrimSpace(metricReport.GetServiceName()) == "" || strings.TrimSpace(metricReport.GetInstanceId()) == "" || metricReport.GetSnapshot() == nil {
			monmetrics.RecordIngestRejected(moduleMetrics, monmetrics.RejectParse)
			return fmt.Errorf("%w：缺少服务名、实例或指标快照", monitorrpc.ErrInvalidReport)
		}
		receivedAt := time.Now().UTC()
		samples, err := monmetrics.ParseSnapshot(metricReport.GetSnapshot(), monmetrics.Envelope{
			ServiceName: metricReport.GetServiceName(), InstanceID: metricReport.GetInstanceId(),
			MessageID:  monmetrics.ReportMessageID(metricReport.GetBootId(), metricReport.GetSequence()),
			ObservedAt: receivedAt,
		}, monmetrics.DefaultLimits())
		if err != nil {
			monmetrics.RecordIngestRejected(moduleMetrics, monmetrics.RejectReason(err))
			return fmt.Errorf("%w：%w", monitorrpc.ErrInvalidReport, err)
		}
		parsed := len(samples)
		samples = monmetrics.FilterHealthSamples(samples)
		// 服务指标只保存最新值与目录（SQLite），不写 Storage 历史：服务心跳与各序列的最新值在单次 CommitIngest 事务内提交。
		if err := messageStore.CommitIngest(ctx, receivedAt, metricReport, samples); err != nil {
			runtime.recordObservabilityWriteFailure(reasonMetricsCatalog, err)
			return err
		}
		// 过滤数在入库成功之后才计：失败重发不会把同一批过滤样本反复累加。
		monmetrics.RecordSamplesFiltered(metricReport.GetServiceName(), parsed-len(samples))
		runtime.recordObservabilityWriteSuccess()
		monmetrics.RecordIngest(moduleMetrics)
		return nil
	}
}

// hostReportIngest 处理 HostAgent 随拉取主机策略带来的主机快照：校验、入库，并记下写入成败（进 Monitor 自己的就绪判断）。
func hostReportIngest(store *hostmetrics.Store, runtime *Runtime) func(context.Context, *monitorpb.HostReport) error {
	return func(ctx context.Context, report *monitorpb.HostReport) error {
		validated, err := hostmetrics.ValidateReport(report.GetReportId(), report.GetCollectedAt(), report.GetMetric())
		if err != nil {
			return err
		}
		if store == nil {
			err := errors.New("主机快照处理未初始化")
			runtime.recordHostWriteFailure(err)
			return err
		}
		if err := store.Persist(ctx, validated); err != nil {
			runtime.recordHostWriteFailure(err)
			return err
		}
		runtime.recordHostWriteSuccess()
		return nil
	}
}

// 健康原因按出错环节区分，不带原始错误文本（可能含地址或凭据）。
const (
	reasonReport         = "metrics report failed"
	reasonMetricsCatalog = "metrics catalog write failed"
	reasonHostMetrics    = "host metrics write failed"
	reasonAuthSuffix     = ": authentication failed"
)

// failureReason 返回环节原因；凭据类错误追加认证失败说明。
func failureReason(reason string, err error) string {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	for _, secretTerm := range []string{"credential", "authorization", "authentication", "password", "token"} {
		if strings.Contains(message, secretTerm) {
			return reason + reasonAuthSuffix
		}
	}
	return reason
}
