package bootstrap

import (
	"crypto/sha256"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	monitorobservability "github.com/mooyang-code/moox/modules/monitor/internal/observability"
	monitorrpc "github.com/mooyang-code/moox/modules/monitor/internal/rpc"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	"github.com/mooyang-code/moox/packages/metricspb"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestMetricReportIngestAcceptsUnregisteredReportsWithoutBypassingValidation(t *testing.T) {
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	require.NoError(t, manager.ApplySchema(schema.SQL()))
	messages, err := store.WithDatabase(manager, monmetrics.NewMetricMessageStore)
	require.NoError(t, err)
	query := monmetrics.NewQueryService(messages, nil)
	catalog, err := servicecatalog.LoadEmbedded()
	require.NoError(t, err)
	now := time.Now().UTC()
	err = manager.Repositories().Topology.Reconcile(t.Context(), domain.TopologySnapshot{Catalog: catalog, ObservedAt: now})
	require.NoError(t, err)
	ingest := metricReportIngest(messages, nil, true)
	raw := []byte("# TYPE moox_collector_dataset_info gauge\nmoox_collector_dataset_info{space_id=\"crypto\",dataset_id=\"dataset_kline_1m\",freq=\"1m\",name=\"\xe7\x8e\xb0\xe8\xb4\xa7\xe5\x88\x86\xe9\x92\x9fK\xe7\xba\xbf\"} 1\n")
	sum := sha256.Sum256(raw)
	report := &metricspb.MetricReport{
		ServiceName: "collector", InstanceId: "collector@control", NodeId: "control", BootId: "boot-1", Sequence: 1,
		Snapshot: &metricspb.MetricSnapshot{SchemaVersion: 1, Format: metricspb.ExpositionFormat_EXPOSITION_FORMAT_PROMETHEUS_TEXT,
			Data: raw, DataSha256: sum[:], SampleCount: 1},
	}
	require.NoError(t, ingest(t.Context(), report))
	require.NoError(t, ingest(t.Context(), report))
	series, _, err := query.Catalog().ListSeries(t.Context(), "collector", "moox_collector_dataset_info", "", 0, 10)
	require.NoError(t, err)
	require.Len(t, series, 1, "网关重发同一份上报保持幂等")
	require.Equal(t, monmetrics.ReportMessageID("boot-1", 1), series[0].MessageID)
	got, err := (monitorobservability.Builder{Metrics: query, Topology: manager.Repositories().Topology, Now: func() time.Time { return now }}).Build(t.Context(), "")
	require.NoError(t, err)
	require.Len(t, got.Unregistered, 1)
	require.Equal(t, "collector", got.Unregistered[0].ServiceName)

	invalid := proto.Clone(report).(*metricspb.MetricReport)
	invalid.ServiceName, invalid.InstanceId = "archive", "archive@control"
	invalid.Snapshot.Data = []byte("corrupted")
	err = ingest(t.Context(), invalid)
	require.ErrorIs(t, err, monitorrpc.ErrInvalidReport)
	require.ErrorContains(t, err, "checksum mismatch")
	anonymous := proto.Clone(report).(*metricspb.MetricReport)
	anonymous.ServiceName = ""
	require.ErrorIs(t, ingest(t.Context(), anonymous), monitorrpc.ErrInvalidReport)
	rows, _, err := query.Catalog().ListServicesAt(t.Context(), "", 0, 10, now)
	require.NoError(t, err)
	require.Len(t, rows, 1, "不合法的上报不入库，连上报方心跳也不记")

	// 没有启用服务指标时收下即丢弃。
	require.NoError(t, metricReportIngest(nil, nil, false)(t.Context(), anonymous))
}

func TestMetricReportIngestCountsFilteredSamplesAndRejectReasons(t *testing.T) {
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	require.NoError(t, manager.ApplySchema(schema.SQL()))
	messages, err := store.WithDatabase(manager, monmetrics.NewMetricMessageStore)
	require.NoError(t, err)
	ingest := metricReportIngest(messages, &Runtime{}, true)
	snapshot := func(raw string) *metricspb.MetricSnapshot {
		sum := sha256.Sum256([]byte(raw))
		return &metricspb.MetricSnapshot{SchemaVersion: 1, Format: metricspb.ExpositionFormat_EXPOSITION_FORMAT_PROMETHEUS_TEXT,
			Data: []byte(raw), DataSha256: sum[:], SampleCount: 2}
	}
	// 一个在白名单里、一个不在：后者按白名单过滤并计数。
	raw := "# TYPE moox_collector_dataset_info gauge\nmoox_collector_dataset_info{space_id=\"crypto\",dataset_id=\"dataset_kline_1m\",freq=\"1m\",name=\"k\"} 1\n# TYPE not_a_health_metric gauge\nnot_a_health_metric 5\n"
	before := counterValue(t, "moox_monitor_metrics_samples_filtered_total", map[string]string{"service": "filter-svc"})
	good := &metricspb.MetricReport{ServiceName: "filter-svc", InstanceId: "filter-svc@node", NodeId: "node", BootId: "boot", Snapshot: snapshot(raw)}
	require.NoError(t, ingest(t.Context(), good))
	require.Equal(t, before+1, counterValue(t, "moox_monitor_metrics_samples_filtered_total", map[string]string{"service": "filter-svc"}))

	// 校验和不对：按 checksum 拒收；缺上报方身份：按 parse 拒收（均计入 Prometheus 拒收指标）。
	beforeChecksum := counterValue(t, "moox_monitor_metrics_ingest_total", map[string]string{"result": "rejected", "reason": monmetrics.RejectChecksum})
	beforeParse := counterValue(t, "moox_monitor_metrics_ingest_total", map[string]string{"result": "rejected", "reason": monmetrics.RejectParse})
	bad := &metricspb.MetricReport{ServiceName: "reject-svc", InstanceId: "reject-svc@node", NodeId: "node", BootId: "boot", Snapshot: snapshot(raw)}
	bad.Snapshot.DataSha256 = make([]byte, 32)
	require.ErrorIs(t, ingest(t.Context(), bad), monitorrpc.ErrInvalidReport)
	require.ErrorIs(t, ingest(t.Context(), &metricspb.MetricReport{ServiceName: "no-instance", Snapshot: snapshot(raw)}), monitorrpc.ErrInvalidReport)

	require.Equal(t, beforeChecksum+1, counterValue(t, "moox_monitor_metrics_ingest_total", map[string]string{"result": "rejected", "reason": monmetrics.RejectChecksum}))
	require.Equal(t, beforeParse+1, counterValue(t, "moox_monitor_metrics_ingest_total", map[string]string{"result": "rejected", "reason": monmetrics.RejectParse}))
}

// counterValue 从默认注册表读出带指定标签的计数器当前值；指标还没出现过时为 0。
func counterValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			matched := 0
			for _, pair := range metric.GetLabel() {
				if want, ok := labels[pair.GetName()]; ok && want == pair.GetValue() {
					matched++
				}
			}
			if matched == len(labels) {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}
