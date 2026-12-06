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
