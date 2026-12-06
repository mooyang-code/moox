package test

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/kline"
	"github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	monitorrpc "github.com/mooyang-code/moox/modules/monitor/internal/rpc"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	"github.com/mooyang-code/moox/packages/metricspb"
	"github.com/mooyang-code/moox/packages/report"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"
	"trpc.group/trpc-go/trpc-go/server"
)

// monitorInvoker 代替网关传输：服务名与方法名按生成代码里的服务描述核对后，把上报直接交给 Monitor 的 ReportMetrics 实现。
type monitorInvoker struct{ service *monitorrpc.Service }

func (m monitorInvoker) Invoke(ctx context.Context, service, method string, req, rsp any) error {
	desc := monitorpb.MonitorMgrServer_ServiceDesc
	if service != desc.ServiceName || !slices.ContainsFunc(desc.Methods, func(item server.Method) bool { return item.Name == "/"+service+"/"+method }) {
		return fmt.Errorf("Monitor 没有方法 %s/%s", service, method)
	}
	out, err := m.service.ReportMetrics(ctx, req.(*metricspb.MetricReport))
	if err != nil {
		return err
	}
	proto.Merge(rsp.(*metricspb.ReportMetricsRsp), out)
	return nil
}

// TestComponentReportReachesMonitorCatalogAndFreshness 覆盖常驻组件到 Monitor 的指标上报（网关传输以外的部分）：
// packages/report 采集本进程指标、调 Monitor 的 ReportMetrics，Monitor 收下入库后目录与最新值可查，K 线新鲜度据此判定。
func TestComponentReportReachesMonitorCatalogAndFreshness(t *testing.T) {
	t.Setenv("MOOX_INSTANCE_ID", "fixture-1")
	t.Setenv("MOOX_NODE_ID", "node-1")
	t.Setenv("MOOX_BOOT_ID", "boot-e2e")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mgr, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if err := mgr.ApplySchema(schema.SQL()); err != nil {
		t.Fatal(err)
	}
	messageStore, err := store.WithDatabase(mgr, metrics.NewMetricMessageStore)
	if err != nil {
		t.Fatal(err)
	}
	// 与 Monitor 启动时接入的入库同样处理：解析快照、只留监控用的指标、按键写入。
	service := monitorrpc.New(nil, monitorrpc.Options{MetricReports: func(ctx context.Context, metricReport *metricspb.MetricReport) error {
		receivedAt := time.Now().UTC()
		samples, err := metrics.ParseSnapshot(metricReport.GetSnapshot(), metrics.Envelope{
			ServiceName: metricReport.GetServiceName(), InstanceID: metricReport.GetInstanceId(),
			MessageID:  metrics.ReportMessageID(metricReport.GetBootId(), metricReport.GetSequence()),
			ObservedAt: receivedAt,
		}, metrics.DefaultLimits())
		if err != nil {
			return fmt.Errorf("%w：%w", monitorrpc.ErrInvalidReport, err)
		}
		return messageStore.CommitIngest(ctx, receivedAt, metricReport, metrics.FilterHealthSamples(samples))
	}})
	if !report.UseGateway(monitorInvoker{service: service}) {
		t.Fatal("本进程的网关客户端已经交进去过")
	}

	labels := []string{"space_id", "dataset_id", "freq"}
	latestDataTime := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "moox_storage_view_output_latest_data_time_seconds", Help: "Latest data time per dataset."}, labels)
	subjects := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "moox_storage_view_output_subjects", Help: "Subjects per dataset."}, labels)
	runs := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "moox_e2e_dataset_last_run_timestamp_seconds", Help: "Last run per dataset."}, labels)
	prometheus.MustRegister(latestDataTime, subjects, runs)
	dataTime := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	latestDataTime.WithLabelValues("crypto", "dataset_binance_kline_1m", "1m").Set(float64(dataTime.Unix()))
	subjects.WithLabelValues("crypto", "dataset_binance_kline_1m", "1m").Set(1)
	runs.WithLabelValues("crypto", "dataset_binance_kline_1m", "1m").Set(7)

	handler, err := report.NewHandler(report.DefaultConfig("e2e", "fixture-service"))
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.Handle(ctx); err != nil {
		t.Fatalf("上报失败：%v", err)
	}

	series, _, err := metrics.NewCatalog(messageStore).ListSeries(ctx, "fixture-service", "moox_e2e_dataset_last_run_timestamp_seconds", "", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(series) != 1 {
		t.Fatalf("目录里有 %d 条序列，应为 1", len(series))
	}
	latest, err := messageStore.GetLatest(ctx, series[0].SeriesID)
	if err != nil {
		t.Fatal(err)
	}
	if want := metrics.ReportMessageID("boot-e2e", 1); latest.Value != 7 || latest.MessageID != want {
		t.Fatalf("最新值 %+v，应为 7、消息 %q", latest, want)
	}
	reports, err := kline.NewKlineFreshnessEvaluator(metrics.NewQueryService(messageStore, nil), []kline.KlineFreshnessRule{{
		Enabled: true, SpaceID: "crypto", DatasetID: "dataset_binance_kline_1m",
		Frequency: "1m", MarketID: "crypto", Lateness: 5 * time.Minute,
	}}, 20).Evaluate(ctx, time.Now().UTC())
	if err != nil || len(reports) != 1 || !reports[0].Success || reports[0].ObservedCount != 1 {
		t.Fatalf("K 线新鲜度 %+v，错误 %v", reports, err)
	}
}
