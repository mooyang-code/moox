package healthview

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/modules/monitor/internal/observability"
	"github.com/stretchr/testify/require"
)

// collectionFacts 造一条采集数据集的三行事实（采集、入库、视图），再加一个因子数据集。
func collectionFacts(now time.Time, storageStatus, storageReason string) observability.Overview {
	return observability.Overview{
		GeneratedAt:   now,
		TopologyKnown: true,
		Services: []observability.ServiceStatus{
			{NodeID: "control", ServiceName: "collector", Source: observability.SourceReporter, Enabled: true, Status: "healthy", ReporterStatus: "healthy"},
			{NodeID: "storage", ServiceName: "storage-primary", Source: observability.SourceReporter, Enabled: true, Status: "healthy", ReporterStatus: "healthy"},
			{NodeID: "storage", ServiceName: "storage-view", Source: observability.SourceReporter, Enabled: true, Status: "healthy", ReporterStatus: "healthy"},
			{NodeID: "factor", ServiceName: "factor-mgr", Source: observability.SourceReporter, Enabled: true, Status: "healthy", ReporterStatus: "healthy"},
		},
		Datasets: []observability.DatasetFrequencyStatus{
			{Producer: "collector", SpaceID: "crypto", DatasetID: "market_kline", Freq: "5m", Status: "healthy", Reason: "normal", LastReportedAt: now},
			{Producer: "storage", SpaceID: "crypto", DatasetID: "market_kline", Freq: "5m", Status: storageStatus, Reason: storageReason, LastReportedAt: now, LateConfirmed: true},
			{Producer: "storage_view", SpaceID: "crypto", DatasetID: "market_kline", PrimaryDatasetID: "market_kline", Freq: "5m", Status: storageStatus, Reason: storageReason, LastReportedAt: now, LateConfirmed: true},
			{Producer: "factor", SpaceID: "crypto", DatasetID: "dataset_f1", Freq: "5m", Status: "stale", Reason: "run stale", LastReportedAt: now, LateConfirmed: true},
		},
	}
}

// stageRow 是一个链路环节与它唯一那行数据集的状态。
type stageRow struct {
	stageStatus, datasetStatus, reason string
	lateConfirmed                      bool
}

func stageByID(t *testing.T, view *Overview, id string) stageRow {
	t.Helper()
	for _, stage := range view.Pipeline {
		if stage.Id != id {
			continue
		}
		require.Len(t, stage.Datasets, 1, id)
		return stageRow{stageStatus: stage.Status, datasetStatus: stage.Datasets[0].Status,
			reason: stage.Datasets[0].Reason, lateConfirmed: stage.Datasets[0].LateConfirmed}
	}
	t.Fatalf("链路里没有 %s 环节", id)
	return stageRow{}
}

// 采集类数据集的入库、视图两行状态取 K 线新鲜度检查的结论：按指标算出的过期不再单独标红，
// 环节状态与「需关注」计数也跟着它。非采集生产者（因子）不受影响。
func TestCollectionDatasetRowsFollowKlineFreshnessVerdict(t *testing.T) {
	now := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)
	verdicts := klineFreshnessVerdicts([]domain.Check{
		{SpaceID: "crypto", CheckID: "kline_freshness:crypto:market_kline:5m", Status: domain.CheckStatusOK, Reason: "最新一根已到达"},
		{SpaceID: "mooxsys", CheckID: "kline_freshness:task_result_inventory", Status: domain.CheckStatusDown, Reason: "采集任务清单读不到"},
	})
	require.Len(t, verdicts, 1, "采集任务清单那条不是某个数据集的结论")

	view := projectFacts(collectionFacts(now, "stale", "success stale"), verdicts)
	for _, id := range []string{"storage", "view"} {
		stage := stageByID(t, view, id)
		require.Equal(t, "healthy", stage.datasetStatus, id)
		require.Equal(t, "最新一根已到达", stage.reason, id)
		require.Equal(t, "healthy", stage.stageStatus, id)
		require.False(t, stage.lateConfirmed, "%s：判正常就不能再按指标说这一根确认迟到（页面据此标红）", id)
	}
	factor := stageByID(t, view, "factor")
	require.Equal(t, "degraded", factor.datasetStatus, "因子数据集仍按指标算")
	require.Equal(t, "任务运行结果已过期", factor.reason)
	require.True(t, factor.lateConfirmed, "因子行不受 K 线结论影响")

	// 反过来：检查判失败时，入库、视图两行跟着标红，即使指标看起来正常。
	view = projectFacts(collectionFacts(now, "healthy", "normal"), klineFreshnessVerdicts([]domain.Check{
		{SpaceID: "crypto", CheckID: "kline_freshness:crypto:market_kline:5m", Status: domain.CheckStatusDown, Reason: "最新一根超过允许迟到仍未到达", RawError: "overdue"},
	}))
	for _, id := range []string{"storage", "view"} {
		stage := stageByID(t, view, id)
		require.Equal(t, "down", stage.datasetStatus, id)
		require.Equal(t, "down", stage.stageStatus, id)
		require.True(t, stage.lateConfirmed, "%s：判失败时原来的迟到标记保留", id)
	}

	// 读不到那条检查时沿用按指标算出的状态。
	view = projectFacts(collectionFacts(now, "stale", "success stale"), nil)
	require.Equal(t, "degraded", stageByID(t, view, "storage").datasetStatus)
}

// 没有入库行时兜底展示的采集行也取 K 线新鲜度结论：判定只在一处，三行不会各说一套。
func TestCollectorFallbackRowFollowsKlineFreshnessVerdict(t *testing.T) {
	now := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)
	facts := collectionFacts(now, "healthy", "normal")
	only := facts.Datasets[:0]
	for _, item := range facts.Datasets {
		if item.Producer == "collector" || item.Producer == "factor" {
			only = append(only, item)
		}
	}
	facts.Datasets = only
	facts.Datasets[0].Status, facts.Datasets[0].Reason = "healthy", "normal"
	facts.Datasets[0].LateConfirmed = true

	view := projectFacts(facts, klineFreshnessVerdicts([]domain.Check{
		{SpaceID: "crypto", CheckID: "kline_freshness:crypto:market_kline:5m", Status: domain.CheckStatusDown, Reason: "最新一根超过允许迟到仍未到达"},
	}))
	stage := stageByID(t, view, "collection")
	require.Equal(t, "down", stage.datasetStatus)
	require.Equal(t, "最新一根超过允许迟到仍未到达", stage.reason)
	require.Equal(t, "down", stage.stageStatus)
}

// datasetScope 与 projectAlert 按 ParseBar 规范化比较频率：
// - 偏移别名（1H@15m → 1h@15m、4h@120m → 4h@2h、1h@0m → 1h）能准确对齐规范指标；
// - 月线别名 1M 归一为 1mo，绝不误伤 1m。
func TestDatasetScopeAndProjectAlertCanonicalizeBarFrequency(t *testing.T) {
	now := time.Date(2026, 12, 5, 3, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()

	// 1. datasetScope / klineFreshnessVerdicts 匹配偏移别名，且 1M 不误命中 1m。
	require.Equal(t, datasetScope("crypto", "ds", "1h@15m"), datasetScope("crypto", "ds", "1H@15m"))
	require.Equal(t, datasetScope("crypto", "ds", "4h@2h"), datasetScope("crypto", "ds", "4h@120m"))
	require.Equal(t, datasetScope("crypto", "ds", "1h"), datasetScope("crypto", "ds", "1h@0m"))
	require.Equal(t, datasetScope("crypto", "ds", "1mo"), datasetScope("crypto", "ds", "1M"))
	require.NotEqual(t, datasetScope("crypto", "ds", "1m"), datasetScope("crypto", "ds", "1M"))

	facts := observability.Overview{
		GeneratedAt:   now,
		TopologyKnown: true,
		Services: []observability.ServiceStatus{
			{NodeID: "storage", ServiceName: "storage-primary", Source: observability.SourceReporter, Enabled: true, Status: "healthy", ReporterStatus: "healthy"},
			{NodeID: "factor", ServiceName: "factor-mgr", Source: observability.SourceReporter, Enabled: true, Status: "healthy", ReporterStatus: "healthy"},
		},
		Datasets: []observability.DatasetFrequencyStatus{
			{Producer: "storage", SpaceID: "crypto", DatasetID: "ds_off", Freq: "4h@2h", Status: "stale", Reason: "success stale", LastReportedAt: now},
			{Producer: "storage", SpaceID: "crypto", DatasetID: "ds_m", Freq: "1m", Status: "healthy", Reason: "normal", LastReportedAt: now},
			{Producer: "storage", SpaceID: "crypto", DatasetID: "ds_m", Freq: "1mo", Status: "healthy", Reason: "normal", LastReportedAt: now},
			{Producer: "factor", SpaceID: "crypto", DatasetID: "ds_f_off", Freq: "4h@2h", Status: "stale", Reason: "run stale", LastReportedAt: now},
			{Producer: "factor", SpaceID: "crypto", DatasetID: "ds_f_m", Freq: "1m", Status: "stale", Reason: "分钟任务过期", LastReportedAt: now},
			{Producer: "factor", SpaceID: "crypto", DatasetID: "ds_f_m", Freq: "1mo", Status: "stale", Reason: "月线任务过期", LastReportedAt: now},
		},
	}
	verdicts := klineFreshnessVerdicts([]domain.Check{
		{SpaceID: "crypto", CheckID: "kline_freshness:crypto:ds_off:4h@120m", Status: domain.CheckStatusOK, Reason: "最新一根已到达"},
		{SpaceID: "crypto", CheckID: "kline_freshness:crypto:ds_m:1M", Status: domain.CheckStatusDown, Reason: "月线逾期"},
	})
	view := projectFacts(facts, verdicts)
	statusByKey := map[string]string{}
	for _, stage := range view.Pipeline {
		if stage.Id != "storage" {
			continue
		}
		for _, ds := range stage.Datasets {
			statusByKey[ds.DatasetId+"/"+ds.Frequency] = ds.Status
		}
	}
	require.Equal(t, "healthy", statusByKey["ds_off/4h@2h"], "4h@120m 应命中 4h@2h")
	require.Equal(t, "healthy", statusByKey["ds_m/1m"], "1M 检查结论不得误伤 1m 数据集")
	require.Equal(t, "down", statusByKey["ds_m/1mo"], "1M 检查结论应命中 1mo 数据集")

	// 2. projectAlert 按规范频率绑定数据集事实：4h@120m 绑定 4h@2h，1M 绑定 1mo 而不误绑 1m。
	offsetAlert, err := (Builder{}).projectAlert(t.Context(), domain.Check{
		SpaceID: "crypto", CheckID: "dataset:factor:ds_f_off:4h@120m", Name: "ds_f_off",
		Severity: domain.SeverityCritical, Status: domain.CheckStatusDown, AlertStatus: domain.AlertStatusFiring,
		TriggeredAt: &nowMs, CheckedAt: nowMs,
	}, facts)
	require.NoError(t, err)
	require.NotNil(t, offsetAlert.Dataset, "4h@120m 告警应绑定到 4h@2h 数据集")
	require.Equal(t, "4h@2h", offsetAlert.Dataset.Frequency)

	monthAlert, err := (Builder{}).projectAlert(t.Context(), domain.Check{
		SpaceID: "crypto", CheckID: "dataset:factor:ds_f_m:1M", Name: "ds_f_m",
		Severity: domain.SeverityCritical, Status: domain.CheckStatusDown, AlertStatus: domain.AlertStatusFiring,
		TriggeredAt: &nowMs, CheckedAt: nowMs,
	}, facts)
	require.NoError(t, err)
	require.NotNil(t, monthAlert.Dataset, "1M 告警应绑定到 1mo 数据集")
	require.Equal(t, "1mo", monthAlert.Dataset.Frequency, "1M 不得误绑到 1m 数据集")
	require.Equal(t, "月线任务过期", monthAlert.Reason)
}
