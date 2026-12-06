package healthview

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/checks"
	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/modules/monitor/internal/observability"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	pb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestOverviewV2MixedFactsSnapshot(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	catalog, err := servicecatalog.LoadEmbedded()
	require.NoError(t, err)
	for i := range catalog.Components {
		if catalog.Components[i].ID == "egress-proxy" {
			catalog.Components[i].Name = "目录中的出口代理"
		}
	}
	facts := observability.Overview{GeneratedAt: now, TopologyKnown: true, Topology: &domain.TopologySnapshot{Catalog: catalog, Hosts: []domain.TopologyHost{{HostID: "control", Address: "control.test", Status: "enabled"}, {HostID: "offline", Address: "offline.test", Status: "enabled"}}},
		Services: []observability.ServiceStatus{
			{NodeID: "control", ServiceName: "egress-proxy", Enabled: true, Status: "healthy", Reason: "reporter fresh", ReporterStatus: "healthy", Readiness: "ready", LastSeenAt: now, Instances: []observability.ReporterInstance{{InstanceID: "egress-1", BootID: "boot-1", Version: "v2", Status: "healthy", LastSeenAt: now}}},
			{NodeID: "control", ServiceName: "monitor", Enabled: true, Status: "down", Reason: "未就绪：上游连不上", ReporterStatus: "healthy", Readiness: "not_ready", NotReadyReason: "上游连不上", LastSeenAt: now},
			{NodeID: "offline", ServiceName: "monitor", Enabled: true, Status: "stale", Reason: "reporter stale", ReporterStatus: "stale", LastSeenAt: now.Add(-10 * time.Minute)},
			{NodeID: "control", ServiceName: "eventbus", Enabled: true, Status: "unknown", Reason: "reporter missing", ReporterStatus: "missing"},
			{NodeID: "control", ServiceName: "archive-mgr", Status: "disabled", Reason: "部署已停用", ReporterStatus: "missing"},
		},
		Unregistered: []observability.ServiceStatus{{NodeID: "control", ServiceName: "unknown-collector-name", Instances: []observability.ReporterInstance{{InstanceID: "orphan", Version: "dev", Status: "healthy", LastSeenAt: now}}}},
		Hosts:        []observability.HostStatus{{HostID: "offline", Hostname: "offline-host", Status: "down", Reason: "agent unreachable", LastSeenAt: now.Add(-10 * time.Minute)}},
		Datasets:     []observability.DatasetFrequencyStatus{{Producer: "storage", SpaceID: "crypto", DatasetID: "bars", Freq: "1m", Status: "degraded", Reason: "输出水位已落后", LastRunAt: now, LastSuccessAt: now.Add(-time.Minute), InputWatermarkAt: now, OutputWatermarkAt: now.Add(-2 * time.Minute), LastReportedAt: now, LatestBarClose: now.Add(-time.Minute), OutputArrivedAt: now.Add(-time.Minute + 3*time.Second), DelaySeconds: 3, DelayKnown: true, ExpectedBarAt: now.Add(-2 * time.Minute), ExpectedBarClose: now.Add(-time.Minute), LatenessLimitSeconds: 600, Timezone: "UTC"}},
	}
	view := projectFacts(facts, nil)
	nowMs := now.UnixMilli()
	hostAlert, err := (Builder{}).projectAlert(t.Context(), domain.Check{CheckID: "host:offline:cpu", Name: "主机 offline · CPU 使用率", Severity: domain.SeverityWarning, Status: domain.CheckStatusDown, AlertStatus: domain.AlertStatusFiring, TriggeredAt: &nowMs, CheckedAt: nowMs}, facts)
	require.NoError(t, err)
	view.Alerts = append(view.Alerts, hostAlert)
	view.Summary.AlertCount = int32(len(view.Alerts))
	require.Len(t, view.Components, 5)
	require.Equal(t, "目录中的出口代理", view.Components[1].Name)
	require.Equal(t, "healthy", view.Components[1].Status)
	var monitorStatus *pb.HealthComponent
	for _, component := range view.Components {
		if component.HostId == "control" && component.ComponentId == "monitor" {
			monitorStatus = component
		}
	}
	require.Equal(t, "down", monitorStatus.Status, "上报了未就绪的组件是异常")
	require.Equal(t, "上游连不上", monitorStatus.NotReadyReason)
	require.Len(t, view.Hosts, 2, "每台登记主机一行")
	require.Equal(t, "control", view.Hosts[0].HostId)
	require.Equal(t, "unknown", view.Hosts[0].Status, "登记主机没有上报采集器时显示未上报")
	require.Equal(t, "offline", view.Hosts[1].HostId)
	require.Equal(t, int32(1), view.Summary.Components.HealthyCount)
	require.Equal(t, int32(1), view.Summary.UnregisteredCount)
	wire, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(view)
	require.NoError(t, err)
	var normalized any
	require.NoError(t, json.Unmarshal(wire, &normalized))
	wire, err = json.MarshalIndent(normalized, "", "  ")
	require.NoError(t, err)
	wire = append(wire, '\n')
	path := filepath.Join("testdata", "overview-v2.json")
	if os.Getenv("UPDATE_HEALTH_GOLDEN") == "1" {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, wire, 0644))
	}
	expected, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(expected), string(wire))
}

func TestActiveHostAlertsAndRecoveryKeepCauseAndLatestCheckSeparate(t *testing.T) {
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	require.NoError(t, manager.ApplySchema(schema.SQL()))
	repos := manager.Repositories()
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	checkID := "ready:control:strategy"
	failedAt := now.Add(-time.Hour).UnixMilli()
	require.NoError(t, repos.Checks.SaveRound(t.Context(), []domain.Check{
		// 最近一次已通过、还在等恢复确认：原因取最近一次失败。
		{SpaceID: "mooxsys", CheckID: checkID, Name: "任意名称", Severity: domain.SeverityCritical, Status: domain.CheckStatusOK, CheckedAt: now.Add(19 * time.Second).UnixMilli(),
			FailureReason: "组件未就绪：证书过期", FailureRawError: "x509: 原始错误\ncertificate expired", FailedAt: &failedAt,
			AlertStatus: domain.AlertStatusFiring, TriggeredAt: &nowMs, CreatedAt: nowMs},
		{SpaceID: "mooxsys", CheckID: "host:control:cpu", Name: "主机 control · CPU 使用率", Severity: domain.SeverityWarning, Status: domain.CheckStatusDown,
			Reason: "CPU 使用率 95.0%，超过阈值 80%", CheckedAt: nowMs, AlertStatus: domain.AlertStatusFiring, TriggeredAt: &nowMs, CreatedAt: nowMs},
	}, nil, nil))
	view, err := (Builder{Checks: repos.Checks, Alerts: repos.Alerts, Now: func() time.Time { return now }}).Build(t.Context(), "crypto")
	require.NoError(t, err)
	require.Len(t, view.Alerts, 2, "global host/component alerts remain visible when a space is selected")
	var hostFound bool
	for _, alert := range view.Alerts {
		if alert.Object.Type == "host" {
			hostFound = true
			require.Equal(t, "control", alert.Object.HostId)
			require.Equal(t, "CPU 使用率 95.0%，超过阈值 80%", alert.Reason, "主机告警和其他告警一样，原因取最近一次失败的检查结果")
			require.Equal(t, "warning", alert.Severity)
		} else {
			require.Equal(t, "strategy", alert.Object.ComponentId)
			require.Equal(t, "x509: 原始错误\ncertificate expired", alert.RawError)
			require.Equal(t, stamp(now.Add(19*time.Second)), alert.LastCheckedAt)
			require.Equal(t, stamp(now), alert.TriggeredAt)
			require.True(t, alert.Recovering, "latest check passed while the alert waits for recovery confirmation")
			require.Equal(t, "任意名称", alert.Title, "alert titles follow the check name used by notifications")
			require.Equal(t, "critical", alert.Severity)
		}
	}
	require.True(t, hostFound)
}

func TestUnknownTopologyNeverInventsComponentsAndNamesNeverMatchSubstrings(t *testing.T) {
	view, err := (Builder{}).Build(t.Context(), "")
	require.NoError(t, err)
	require.False(t, view.TopologyKnown)
	require.Empty(t, view.Components)
	object := alertObject("crypto", "business:random-factor-collector")
	require.Equal(t, "business", object.Type)
	require.Empty(t, object.ComponentId)
	require.Empty(t, object.AttentionKind)
	require.Equal(t, "random-factor-collector", componentName(observability.Overview{}, "random-factor-collector"))
	require.Equal(t, "监控上报正常；从未收到监控上报", ChineseReason("reporter fresh; reporter missing"))
}

func TestDisabledHostAgentDoesNotTurnAnEnabledHostIntoSilenceFailure(t *testing.T) {
	facts := observability.Overview{TopologyKnown: true, Topology: &domain.TopologySnapshot{Hosts: []domain.TopologyHost{{HostID: "control", Status: "enabled"}}, Deployments: []domain.TopologyDeployment{{HostID: "control", ComponentID: "host-agent", Status: "disabled"}}}, Hosts: []observability.HostStatus{{HostID: "control", Status: "down", LastSeenAt: time.Now().Add(-time.Hour)}}, Services: []observability.ServiceStatus{{NodeID: "control", ServiceName: "host-gateway", Source: observability.SourceReporter, Enabled: true, ReporterStatus: "healthy"}}}
	view := projectFacts(facts, nil)
	require.Equal(t, "healthy", view.Hosts[0].Status)
	// 采集部署启用后停报：主机网关仍在上报时主机仍在线，只是 host-agent 停了，显示需关注；网关也停报才是主机失联。
	facts.Topology.Deployments[0].Status = "enabled"
	view = projectFacts(facts, nil)
	require.Equal(t, "degraded", view.Hosts[0].Status)
	facts.Services[0].ReporterStatus = "stale"
	view = projectFacts(facts, nil)
	require.Equal(t, "down", view.Hosts[0].Status)
	facts.Topology.Hosts[0].Status = "disabled"
	view = projectFacts(facts, nil)
	require.Equal(t, "disabled", view.Hosts[0].Status)
}

// 主机从拓扑中删除（移除旧主机）：旧主机上的采集代理不再显示；拓扑未知时照常显示。
func TestAgentOfRemovedHostIsNeitherListedNorAlerted(t *testing.T) {
	facts := observability.Overview{TopologyKnown: true, Topology: &domain.TopologySnapshot{Hosts: []domain.TopologyHost{{HostID: "trading", Status: "enabled"}}}, Hosts: []observability.HostStatus{
		{HostID: "legacy-1", Status: "down", LastSeenAt: time.Now().Add(-time.Hour)},
		{HostID: "trading", Status: "healthy", LastSeenAt: time.Now()},
	}}
	view := projectFacts(facts, nil)
	require.Len(t, view.Hosts, 1)
	require.Equal(t, "trading", view.Hosts[0].HostId)

	facts.Topology = nil
	view = projectFacts(facts, nil)
	require.Len(t, view.Hosts, 2)
}

func TestSeriesLimitAlertIsAWarning(t *testing.T) {
	object := alertObject("mooxsys", "metrics_ingest:series_limit")
	require.Equal(t, "metrics_ingest", object.Kind)
	require.Equal(t, "warning", checks.Severity("metrics_ingest:series_limit"))
	require.Equal(t, "critical", checks.Severity("dataset:storage:bars:1m"), "数据集告警仍是严重")
}

// 每台登记主机一行：上报按 host_id 对到登记主机；未登记的主机不进入主机列表，登记了但没上报的显示未上报。
func TestEachRegisteredHostIsOneRow(t *testing.T) {
	now := time.Now()
	facts := observability.Overview{TopologyKnown: true, Topology: &domain.TopologySnapshot{Hosts: []domain.TopologyHost{
		{HostID: "control", Status: "enabled"}, {HostID: "storage", Status: "enabled"},
	}, Deployments: []domain.TopologyDeployment{{HostID: "control", ComponentID: "host-agent", Status: "enabled"}, {HostID: "storage", ComponentID: "host-agent", Status: "enabled"}}}, Hosts: []observability.HostStatus{
		{HostID: "control", Status: "healthy", LastSeenAt: now},
		{HostID: "legacy-1", Status: "down", LastSeenAt: now.Add(-time.Hour)},
	}}
	view := projectFacts(facts, nil)
	require.Len(t, view.Hosts, 2)
	require.Equal(t, "control", view.Hosts[0].HostId)
	require.Equal(t, "healthy", view.Hosts[0].Status)
	require.Equal(t, "storage", view.Hosts[1].HostId)
	require.Equal(t, "unknown", view.Hosts[1].Status, "登记主机没有采集器上报时显示未上报")
	require.Empty(t, view.Alerts, "告警只来自告警状态，主机事实不再另外投影一份失联告警")

	// host-agent 停报：没有主机网关的上报可确认时按主机失联显示异常；网关仍在上报时主机仍在线，只显示需关注。
	facts.Hosts[0].Status = "down"
	facts.Hosts[0].LastSeenAt = now.Add(-10 * time.Minute)
	view = projectFacts(facts, nil)
	require.Equal(t, "down", view.Hosts[0].Status)
	facts.Services = []observability.ServiceStatus{{NodeID: "control", ServiceName: "host-gateway", Source: observability.SourceReporter, Enabled: true, ReporterStatus: "healthy"}}
	view = projectFacts(facts, nil)
	require.Equal(t, "degraded", view.Hosts[0].Status)
	require.Contains(t, view.Hosts[0].Reason, "主机网关仍在上报")
	require.EqualValues(t, 80, view.Hosts[0].CpuThreshold)
}

// 关注项检查（attention:<服务名>:<kind>）带上服务名与种类（attention_kind）。
func TestAttentionAlertObjectCarriesAttentionKind(t *testing.T) {
	object := alertObject("mooxsys", "attention:collector:delist_readonly_key_missing")
	require.Equal(t, "attention", object.Kind)
	require.Equal(t, "collector", object.ComponentId)
	require.Equal(t, "delist_readonly_key_missing", object.AttentionKind)
	require.Equal(t, "valuation_degraded", alertObject("mooxsys", "attention:trade:valuation_degraded").AttentionKind)
	require.Empty(t, alertObject("crypto", "module:delist_readonly_key_missing").AttentionKind)
}

func TestCalendarExpiryBusinessCheckProjectsWarningAsDegradedAndExpiredAsDown(t *testing.T) {
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	require.NoError(t, manager.ApplySchema(schema.SQL()))
	repos := manager.Repositories()
	now := time.Date(2027, 11, 15, 0, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	require.NoError(t, repos.Checks.SaveRound(t.Context(), []domain.Check{
		{
			SpaceID: "mooxsys", CheckID: "calendar_expiry:stockcn", Name: "交易日历 · A 股（cn_stock）",
			Severity: domain.SeverityWarning, Status: domain.CheckStatusDown,
			Reason:    "内嵌交易日历将在 46 天后到期（最后覆盖 2027-12-31），请尽快更新日历表",
			CheckedAt: nowMs, AlertStatus: domain.AlertStatusFiring, TriggeredAt: &nowMs, CreatedAt: nowMs,
		},
		{
			SpaceID: "mooxsys", CheckID: "calendar_expiry:stockus", Name: "交易日历 · 美股（us_stock）",
			Severity: domain.SeverityCritical, Status: domain.CheckStatusDown,
			Reason:    "内嵌交易日历已过期（最后覆盖 2027-12-31），请立即更新日历表",
			CheckedAt: nowMs, AlertStatus: domain.AlertStatusFiring, TriggeredAt: &nowMs, CreatedAt: nowMs,
		},
	}, nil, nil))
	view, err := (Builder{Checks: repos.Checks, Alerts: repos.Alerts, Now: func() time.Time { return now }}).Build(t.Context(), "")
	require.NoError(t, err)
	statuses := map[string]string{}
	for _, item := range view.BusinessChecks {
		require.Equal(t, "calendar_expiry", item.Kind)
		statuses[item.CheckId] = item.Status
	}
	require.Equal(t, map[string]string{
		"calendar_expiry:stockcn": "degraded",
		"calendar_expiry:stockus": "down",
	}, statuses)
	severities := map[string]string{}
	for _, alert := range view.Alerts {
		severities[alert.Id] = alert.Severity
	}
	require.Equal(t, map[string]string{
		"mooxsys/calendar_expiry:stockcn": "warning",
		"mooxsys/calendar_expiry:stockus": "critical",
	}, severities)
}
