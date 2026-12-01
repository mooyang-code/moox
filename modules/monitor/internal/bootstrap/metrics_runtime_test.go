package bootstrap

import (
	"crypto/sha256"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	monitorobservability "github.com/mooyang-code/moox/modules/monitor/internal/observability"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/metricspb"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func TestMetricsRouteAcceptsUnregisteredReportsWithoutBypassingValidation(t *testing.T) {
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
	route := metricsObservabilityRoute(messages, nil, nil, true)
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	raw := []byte("# TYPE moox_collector_runs_total gauge\nmoox_collector_runs_total 1\n")
	sum := sha256.Sum256(raw)
	report := &metricspb.MetricReport{
		ServiceName: "collector", InstanceId: "collector@control", NodeId: "control", BootId: "boot-1",
		Snapshot: &metricspb.MetricSnapshot{SchemaVersion: 1, Format: metricspb.ExpositionFormat_EXPOSITION_FORMAT_PROMETHEUS_TEXT,
			Data: raw, DataSha256: sum[:], SampleCount: 1},
	}
	encode := func(id string, observed time.Time, report *metricspb.MetricReport) events.EncodedEvent {
		t.Helper()
		encoded, err := registry.Encode(events.ObservabilityMetricsSnapshotReported, report, events.PublishOptions{EventID: id, SpaceID: "mooxsys", SubjectID: report.ServiceName + "/" + report.InstanceId, OccurredAt: observed})
		require.NoError(t, err)
		encoded.Payload, err = proto.Marshal(encoded.Message)
		require.NoError(t, err)
		return encoded
	}
	ingest := func(encoded events.EncodedEvent) error {
		t.Helper()
		message, payload, err := events.DecodeRaw(registry, encoded.Payload, encoded.Subject, encoded.Message.GetEventId(), events.ContentType)
		require.NoError(t, err)
		return route(t.Context(), message, payload.(*metricspb.MetricReport))
	}
	encoded := encode("unregistered", now, report)
	require.NoError(t, ingest(encoded))
	require.NoError(t, ingest(encoded))
	series, _, err := query.Catalog().ListSeries(t.Context(), "collector", "moox_collector_runs_total", "", 0, 10)
	require.NoError(t, err)
	require.Len(t, series, 1, "redelivery stays idempotent")
	got, err := (monitorobservability.Builder{Metrics: query, Topology: manager.Repositories().Topology, Now: func() time.Time { return now }}).Build(t.Context(), "")
	require.NoError(t, err)
	require.Len(t, got.Unregistered, 1)
	require.Equal(t, "collector", got.Unregistered[0].ServiceName)
	_, _, err = events.DecodeRaw(registry, encoded.Payload, encoded.Subject+".wrong", encoded.Message.GetEventId(), events.ContentType)
	require.ErrorContains(t, err, "subject mismatch")
	_, _, err = events.DecodeRaw(registry, encoded.Payload, encoded.Subject, "wrong-id", events.ContentType)
	require.ErrorContains(t, err, "does not match")
	invalid := proto.Clone(report).(*metricspb.MetricReport)
	invalid.Snapshot.Data = []byte("corrupted")
	require.ErrorContains(t, ingest(encode("invalid-snapshot", now, invalid)), "checksum mismatch")
	dedupeCount, err := store.WithDatabase(manager, func(db *gorm.DB) int64 {
		var count int64
		require.NoError(t, db.Model(&monmetrics.MetricIngestMessage{}).Where("c_message_id = ?", "invalid-snapshot").Count(&count).Error)
		return count
	})
	require.NoError(t, err)
	require.Zero(t, dedupeCount)
	old := proto.Clone(report).(*metricspb.MetricReport)
	old.ServiceName, old.InstanceId = "archive", "archive@control"
	require.NoError(t, ingest(encode("old-report", now.Add(-time.Hour), old)))
	rows, _, err := query.Catalog().ListServicesAt(t.Context(), "", 0, 10, now)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		if row.ServiceName == "archive" {
			require.True(t, row.IsStale, "committing delayed history cannot revive an old reporter")
			require.WithinDuration(t, now.Add(-time.Hour), time.UnixMilli(row.LastSeenAt).UTC(), time.Millisecond)
		}
	}
}

func TestMetricsRouteCountsFilteredSamplesAndRejectReasons(t *testing.T) {
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	require.NoError(t, manager.ApplySchema(schema.SQL()))
	messages, err := store.WithDatabase(manager, monmetrics.NewMetricMessageStore)
	require.NoError(t, err)
	route := metricsObservabilityRoute(messages, nil, &Runtime{}, true)
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)

	ingest := func(id, space string, report *metricspb.MetricReport) error {
		t.Helper()
		encoded, err := registry.Encode(events.ObservabilityMetricsSnapshotReported, report, events.PublishOptions{EventID: id, SpaceID: space, SubjectID: report.ServiceName + "/" + report.InstanceId, OccurredAt: time.Now().UTC()})
		require.NoError(t, err)
		encoded.Payload, err = proto.Marshal(encoded.Message)
		require.NoError(t, err)
		message, payload, err := events.DecodeRaw(registry, encoded.Payload, encoded.Subject, encoded.Message.GetEventId(), events.ContentType)
		require.NoError(t, err)
		return route(t.Context(), message, payload.(*metricspb.MetricReport))
	}
	snapshot := func(raw string) *metricspb.MetricSnapshot {
		sum := sha256.Sum256([]byte(raw))
		return &metricspb.MetricSnapshot{SchemaVersion: 1, Format: metricspb.ExpositionFormat_EXPOSITION_FORMAT_PROMETHEUS_TEXT,
			Data: []byte(raw), DataSha256: sum[:], SampleCount: 2}
	}
	// 一个在白名单里、一个不在：后者按白名单过滤并计数。
	raw := "# TYPE moox_collector_runs_total gauge\nmoox_collector_runs_total 1\n# TYPE not_a_health_metric gauge\nnot_a_health_metric 5\n"
	before := counterValue(t, "moox_monitor_metrics_samples_filtered_total", map[string]string{"service": "filter-svc"})
	good := &metricspb.MetricReport{ServiceName: "filter-svc", InstanceId: "filter-svc@node", NodeId: "node", BootId: "boot", Snapshot: snapshot(raw)}
	require.NoError(t, ingest("filter-1", "mooxsys", good))
	require.Equal(t, before+1, counterValue(t, "moox_monitor_metrics_samples_filtered_total", map[string]string{"service": "filter-svc"}))
	// 同一事件重复投递：已入库的快照不再累加过滤数。
	require.NoError(t, ingest("filter-1", "mooxsys", good))
	require.Equal(t, before+1, counterValue(t, "moox_monitor_metrics_samples_filtered_total", map[string]string{"service": "filter-svc"}))

	// 校验和不对：按 checksum 拒收；空间不对：按 space 拒收（均计入 Prometheus 拒收指标）。
	beforeChecksum := counterValue(t, "moox_monitor_metrics_ingest_total", map[string]string{"result": "rejected", "reason": monmetrics.RejectChecksum})
	beforeSpace := counterValue(t, "moox_monitor_metrics_ingest_total", map[string]string{"result": "rejected", "reason": monmetrics.RejectSpace})
	bad := &metricspb.MetricReport{ServiceName: "reject-svc", InstanceId: "reject-svc@node", NodeId: "node", BootId: "boot", Snapshot: snapshot(raw)}
	bad.Snapshot.DataSha256 = make([]byte, 32)
	require.Error(t, ingest("reject-1", "mooxsys", bad))
	require.Error(t, ingest("reject-2", "crypto", &metricspb.MetricReport{ServiceName: "space-svc", InstanceId: "space-svc@node", NodeId: "node", BootId: "boot", Snapshot: snapshot(raw)}))

	require.Equal(t, beforeChecksum+1, counterValue(t, "moox_monitor_metrics_ingest_total", map[string]string{"result": "rejected", "reason": monmetrics.RejectChecksum}))
	require.Equal(t, beforeSpace+1, counterValue(t, "moox_monitor_metrics_ingest_total", map[string]string{"result": "rejected", "reason": monmetrics.RejectSpace}))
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

// EventBus 断开时观测输入立即转为未就绪（依赖它的检查冻结），重连后置回并重新开始恢复宽限期；
// 本轮连接收尾之后迟到的回调不再改状态。
func TestObservabilityConnectionHandlerFollowsEventBusConnection(t *testing.T) {
	r := &Runtime{}
	var stopped atomic.Bool
	handler := observabilityConnectionHandler(r, &stopped)
	r.setObservabilityIngestState(true, nil)
	past := time.Now().Add(-time.Hour).UnixNano()
	r.ingestReadySince.Store(past)
	require.False(t, r.observationState(true, time.Now()).Suspended)

	handler(false, nil)
	state := r.observationState(true, time.Now())
	require.True(t, state.Suspended)
	require.False(t, state.Ready)
	require.Equal(t, reasonEventbus, state.Reason)

	handler(true, nil)
	state = r.observationState(true, time.Now())
	require.True(t, state.Ready)
	require.True(t, state.Suspended, "重连后重新进入恢复宽限期")
	require.Greater(t, r.ingestReadySince.Load(), past)

	stopped.Store(true)
	handler(false, nil)
	require.True(t, r.ObservabilityIngestReady.Load(), "连接收尾后的回调不改状态")
}
