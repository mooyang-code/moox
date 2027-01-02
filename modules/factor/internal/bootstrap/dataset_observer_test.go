package bootstrap

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/packages/report"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

type fakeEngineView struct {
	sets    []domain.EngineTask
	runs    []domain.TaskRunSummary
	runners []domain.RunnerStatus
	// unknown 为真时模拟引擎还没有心跳（factor-mgr 刚重启）。
	unknown bool
}

func (f *fakeEngineView) Snapshot(context.Context, string) (string, bool, []domain.EngineTask, []string, error) {
	return "hash", false, f.sets, nil, nil
}

func (f *fakeEngineView) Engine(context.Context) (domain.EngineInfo, domain.EngineStatus, bool, error) {
	return domain.EngineInfo{}, domain.EngineStatus{RecentRuns: f.runs, Runners: f.runners}, !f.unknown, nil
}

func TestFactorDatasetObserverReportsEngineRuns(t *testing.T) {
	registry := prometheus.NewRegistry()
	datasets, err := report.NewDatasetMetrics(registry, "factor")
	require.NoError(t, err)
	set := func(id, dataset string, ready bool) domain.EngineTask {
		return domain.EngineTask{Task: domain.FactorTask{TaskID: id, SpaceID: "crypto", ResultDatasetID: dataset, Freq: "1m"}, ResultReady: ready}
	}
	period := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	engine := &fakeEngineView{
		sets: []domain.EngineTask{set("spot", "dataset_factor_spot", true), set("pending", "dataset_factor_pending", false)},
		runs: []domain.TaskRunSummary{{TaskID: "spot", LastPeriodTime: period.Unix(), LastStatus: "complete"}},
	}
	observer := newFactorDatasetObserver(engine, datasets)
	observer.now = func() time.Time { return period.Add(90 * time.Second) }

	require.NoError(t, observer.observe(context.Background()))
	require.NoError(t, observer.observe(context.Background()), "a repeated heartbeat is not another run")
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_spot", 1)
	_, found := datasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_pending")
	require.False(t, found, "a set whose result is not ready is not expected yet")
	requireDatasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_spot", float64(period.Unix()))
	require.Equal(t, 1, testutil.CollectAndCount(registry, "moox_factor_dataset_runs_total"))

	// A warming period is a run, but its results are not formal output.
	engine.runs = []domain.TaskRunSummary{{TaskID: "spot", LastPeriodTime: period.Add(time.Minute).Unix(), LastStatus: "degraded", WarmingSubjects: 3}}
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_spot", float64(period.Unix()))
	require.Equal(t, 2, testutil.CollectAndCount(registry, "moox_factor_dataset_runs_total"))
}

// 生产现象（2026-10-16）：引擎重启后 1h 那一期全部标的预热中，缺口补算几分钟后补齐，但因子环节一直显示“数据积累中”到下一个整点：
// 同一期的摘要升级为完成后，管理端只认更新的期次、不再记录。现在同一期结果变好时照常记录，产出水位前进，到达时间是补齐的时刻。
func TestFactorDatasetObserverAcceptsSamePeriodUpgradedByRepair(t *testing.T) {
	registry := prometheus.NewRegistry()
	datasets, err := report.NewDatasetMetrics(registry, "factor")
	require.NoError(t, err)
	period := time.Date(2026, 10, 16, 15, 0, 0, 0, time.UTC)
	live := period.Add(time.Hour + 9*time.Second)
	repaired := period.Add(time.Hour + 4*time.Minute)
	engine := &fakeEngineView{
		sets: []domain.EngineTask{{Task: domain.FactorTask{TaskID: "spot_1h", SpaceID: "crypto", ResultDatasetID: "dataset_factor_spot_1h", Freq: "1h"}, ResultReady: true}},
		runs: []domain.TaskRunSummary{{TaskID: "spot_1h", LastPeriodTime: period.Unix(), CompletedAt: live, LastStatus: "degraded", WarmingSubjects: 511, FailedSubjects: []string{"A"}}},
	}
	observer := newFactorDatasetObserver(engine, datasets)
	observer.now = func() time.Time { return repaired.Add(time.Second) }
	runs := func() float64 {
		families, err := registry.Gather()
		require.NoError(t, err)
		total := 0.0
		for _, family := range families {
			if family.GetName() == "moox_factor_dataset_runs_total" {
				for _, metric := range family.GetMetric() {
					total += metric.GetCounter().GetValue()
				}
			}
		}
		return total
	}

	require.NoError(t, observer.observe(context.Background()))
	_, found := datasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_spot_1h")
	require.False(t, found, "预热中的结果不推进产出水位")
	requireDatasetValue(t, registry, "moox_factor_dataset_last_partial_timestamp_seconds", "dataset_factor_spot_1h", float64(live.Unix()))

	// 补算补齐后同一期升级为完成：记一次成功，产出水位前进，到达时间是补齐的时刻。
	engine.runs = []domain.TaskRunSummary{{TaskID: "spot_1h", LastPeriodTime: period.Unix(), CompletedAt: repaired, LastStatus: "complete"}}
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_spot_1h", float64(period.Unix()))
	requireDatasetValue(t, registry, "moox_factor_dataset_output_arrival_timestamp_seconds", "dataset_factor_spot_1h", float64(repaired.Unix()))
	requireDatasetValue(t, registry, "moox_factor_dataset_last_success_timestamp_seconds", "dataset_factor_spot_1h", float64(repaired.Unix()))
	require.Equal(t, 2.0, runs())

	// 同一期重复的心跳、结果没有变好的不再记录。
	require.NoError(t, observer.observe(context.Background()))
	engine.runs[0].LastStatus, engine.runs[0].WarmingSubjects = "degraded", 3
	require.NoError(t, observer.observe(context.Background()))
	require.Equal(t, 2.0, runs())
}

// 有标的跳过（记入缺口日志）的一期首次观测时已经是正式结果（推进了水位），补齐后升级为成功：水位不再前进，观察器主动补报一次。
func TestFactorDatasetObserverFlushesWhenFormalPeriodTurnsSuccessful(t *testing.T) {
	registry := prometheus.NewRegistry()
	datasets, err := report.NewDatasetMetrics(registry, "factor")
	require.NoError(t, err)
	period := time.Date(2026, 10, 16, 15, 0, 0, 0, time.UTC)
	partial := domain.TaskRunSummary{
		TaskID: "spot_1h", LastPeriodTime: period.Unix(), CompletedAt: period.Add(time.Hour), LastStatus: "degraded", FailedSubjects: []string{"A"},
		Factors: []domain.FactorPeriodState{{FactorID: "f1", Status: "degraded", FailedSubjects: []string{"A"}}},
	}
	engine := &fakeEngineView{
		sets: []domain.EngineTask{{Task: domain.FactorTask{TaskID: "spot_1h", SpaceID: "crypto", ResultDatasetID: "dataset_factor_spot_1h", Freq: "1h"}, ResultReady: true}},
		runs: []domain.TaskRunSummary{partial},
	}
	observer := newFactorDatasetObserver(engine, datasets)
	flushed := 0
	observer.notify = func() { flushed++ }

	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_spot_1h", float64(period.Unix()))
	require.Zero(t, flushed, "新的一期由水位前进触发补报，观察器不重复触发")

	repaired := period.Add(time.Hour + 20*time.Minute)
	engine.runs = []domain.TaskRunSummary{{TaskID: "spot_1h", LastPeriodTime: period.Unix(), CompletedAt: repaired, LastStatus: "complete"}}
	require.NoError(t, observer.observe(context.Background()))
	require.Equal(t, 1, flushed)
	requireDatasetValue(t, registry, "moox_factor_dataset_last_success_timestamp_seconds", "dataset_factor_spot_1h", float64(repaired.Unix()))
	requireDatasetValue(t, registry, "moox_factor_dataset_output_arrival_timestamp_seconds", "dataset_factor_spot_1h", float64(period.Add(time.Hour).Unix()))
	require.NoError(t, observer.observe(context.Background()))
	require.Equal(t, 1, flushed)
}

// datasetValue returns one dataset's gauge value in a gathered family.
func datasetValue(t *testing.T, registry *prometheus.Registry, name, datasetID string) (float64, bool) {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "dataset_id" && label.GetValue() == datasetID {
					return metric.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

func requireDatasetValue(t *testing.T, registry *prometheus.Registry, name, datasetID string, want float64) {
	t.Helper()
	got, found := datasetValue(t, registry, name, datasetID)
	require.True(t, found, "%s for %s", name, datasetID)
	require.Equal(t, want, got, "%s for %s", name, datasetID)
}

// 失败只来自预热中的运行记为 partial（数据积累中，Monitor 不告警）；
// 有预热之外的失败是意外的不完整，仍记 incomplete；失败与完整照旧。
func TestDatasetResultClassifiesRunsThatAreIncompleteOnlyBecauseDataIsAccumulating(t *testing.T) {
	warmingOnly := domain.TaskRunSummary{LastStatus: "degraded", WarmingSubjects: 507, FailedSubjects: []string{"A", "B", "C"}}
	require.Equal(t, "partial", datasetResult(warmingOnly), "预热中的标的也列在失败标的里")

	mixed := domain.TaskRunSummary{
		LastStatus: "degraded", WarmingSubjects: 2, FailedSubjects: []string{"A", "B"},
		Factors: []domain.FactorPeriodState{{FactorID: "f1", FailedSubjects: []string{"A", "B"}}},
	}
	require.Equal(t, "partial", datasetResult(mixed), "A、B 都是预热中的标的（预热标的也列在失败标的里）")
	mixed.FailedSubjects = []string{"A", "B", "C"}
	require.Equal(t, "incomplete", datasetResult(mixed), "失败标的多于预热中的标的：有意外的失败")

	realFailure := domain.TaskRunSummary{LastStatus: "degraded", FailedSubjects: []string{"A"}, Factors: []domain.FactorPeriodState{{FactorID: "f1", FailedSubjects: []string{"A"}}}}
	require.Equal(t, "incomplete", datasetResult(realFailure), "没有预热的降级是意外的")

	require.Equal(t, "error", datasetResult(domain.TaskRunSummary{LastStatus: "failed", WarmingSubjects: 3}))
	require.Equal(t, "success", datasetResult(domain.TaskRunSummary{LastStatus: "complete"}))
}

// 暂停的任务不再被期望持续产出：数据集的 enabled 变 0（Monitor 据此跳过它与它下游的新鲜度检查），暂停前的最后一期也不再上报；
// 恢复后重新进入期望清单。
func TestFactorDatasetObserverStopsExpectingPausedTasks(t *testing.T) {
	registry := prometheus.NewRegistry()
	datasets, err := report.NewDatasetMetrics(registry, "factor")
	require.NoError(t, err)
	period := time.Date(2026, 10, 27, 6, 0, 0, 0, time.UTC)
	task := func(id, dataset string) domain.EngineTask {
		return domain.EngineTask{Task: domain.FactorTask{TaskID: id, SpaceID: "crypto", ResultDatasetID: dataset, Freq: "1m"}, ResultReady: true}
	}
	engine := &fakeEngineView{
		sets: []domain.EngineTask{task("spot", "dataset_factor_spot"), task("swap", "dataset_factor_swap")},
		runs: []domain.TaskRunSummary{
			{TaskID: "spot", LastPeriodTime: period.Unix(), LastStatus: "complete"},
			{TaskID: "swap", LastPeriodTime: period.Unix(), LastStatus: "complete"},
		},
	}
	observer := newFactorDatasetObserver(engine, datasets)
	observer.now = func() time.Time { return period.Add(time.Minute) }
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_spot", 1)
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_swap", 1)

	// spot 被暂停：它的数据集 enabled 为 0，swap 不受影响。
	engine.runners = []domain.RunnerStatus{{TaskID: "spot", Paused: true}, {TaskID: "swap"}}
	engine.runs = []domain.TaskRunSummary{
		{TaskID: "spot", LastPeriodTime: period.Add(time.Minute).Unix(), LastStatus: "complete"},
		{TaskID: "swap", LastPeriodTime: period.Add(time.Minute).Unix(), LastStatus: "complete"},
	}
	observer.now = func() time.Time { return period.Add(2 * time.Minute) }
	require.NoError(t, observer.observe(context.Background()), "暂停任务的运行摘要不能让清单刷新失败")
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_spot", 0)
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_swap", 1)
	requireDatasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_spot", float64(period.Unix()))
	requireDatasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_swap", float64(period.Add(time.Minute).Unix()))

	// 恢复：回到期望清单。
	engine.runners = []domain.RunnerStatus{{TaskID: "spot"}, {TaskID: "swap"}}
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_spot", 1)
}

// 管理端重启后第一轮清单里，暂停的任务也要有 enabled=0 的序列（而不是没有序列）：
// Monitor 靠它分辨“被有意停下”和“从没有过”，下游 View 检查才不会重新告警。
func TestFactorDatasetObserverReportsPausedTasksAfterARestart(t *testing.T) {
	registry := prometheus.NewRegistry()
	datasets, err := report.NewDatasetMetrics(registry, "factor")
	require.NoError(t, err)
	engine := &fakeEngineView{
		sets:    []domain.EngineTask{{Task: domain.FactorTask{TaskID: "spot", SpaceID: "crypto", ResultDatasetID: "dataset_factor_spot", Freq: "1m"}, ResultReady: true}},
		runners: []domain.RunnerStatus{{TaskID: "spot", Paused: true}},
	}
	observer := newFactorDatasetObserver(engine, datasets)
	observer.now = time.Now
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_spot", 0)
}

// A 股收盘后、周末建的任务：结果数据集建好就进入期望清单，第一期要等下一根 K 线。首次进入期望清单时以当前时刻记一次
// empty 运行（最近运行与最近成功都是这一刻，不推进产出水位），Monitor 不会整夜判为“尚未上报”，由休市豁免接管；
// factor-mgr 重启后（新进程、新指标）再次写这一条；引擎已经上报过一期的任务不需要；引擎状态不明时不做宽限。
func TestFactorDatasetObserverGracesNewTasksBeforeFirstPeriod(t *testing.T) {
	created := time.Date(2026, 10, 9, 8, 0, 0, 0, time.UTC) // 周五 16:00（北京时间）
	set := func(id, dataset string) domain.EngineTask {
		return domain.EngineTask{Task: domain.FactorTask{TaskID: id, SpaceID: "stockcn", ResultDatasetID: dataset, Freq: "5m", CreatedAt: created}, ResultReady: true}
	}
	newObserver := func(engine *fakeEngineView) (*factorDatasetObserver, *prometheus.Registry) {
		registry := prometheus.NewRegistry()
		datasets, err := report.NewDatasetMetrics(registry, "factor")
		require.NoError(t, err)
		observer := newFactorDatasetObserver(engine, datasets)
		observer.now = func() time.Time { return created.Add(30 * time.Hour) } // 周六晚上
		return observer, registry
	}
	period := time.Date(2026, 10, 9, 6, 55, 0, 0, time.UTC)
	engine := &fakeEngineView{
		sets: []domain.EngineTask{set("stock_new", "dataset_factor_new"), set("stock_old", "dataset_factor_old")},
		runs: []domain.TaskRunSummary{{TaskID: "stock_old", LastPeriodTime: period.Unix(), CompletedAt: period.Add(5*time.Minute + 3*time.Second), LastStatus: "complete"}},
	}
	graced := float64(created.Add(30 * time.Hour).Unix())
	for restart := 0; restart < 2; restart++ {
		observer, registry := newObserver(engine)
		// 刚重启、还没收到引擎心跳：看不到已有任务的运行记录，不做宽限，也不标记。
		engine.unknown = true
		require.NoError(t, observer.observe(context.Background()))
		_, found := datasetValue(t, registry, "moox_factor_dataset_last_run_timestamp_seconds", "dataset_factor_old")
		require.False(t, found, "引擎状态不明时不给已有任务写 empty")
		engine.unknown = false
		require.NoError(t, observer.observe(context.Background()))
		require.NoError(t, observer.observe(context.Background()), "同一进程里只记一次")
		requireDatasetValue(t, registry, "moox_factor_dataset_last_run_timestamp_seconds", "dataset_factor_new", graced)
		requireDatasetValue(t, registry, "moox_factor_dataset_last_success_timestamp_seconds", "dataset_factor_new", graced)
		_, found = datasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_new")
		require.False(t, found, "empty 不推进产出水位")
		// 已有一期的任务按引擎上报的运行记录，不写 empty。
		requireDatasetValue(t, registry, "moox_factor_dataset_last_run_timestamp_seconds", "dataset_factor_old", float64(period.Add(5*time.Minute+3*time.Second).Unix()))
		require.Equal(t, 2, testutil.CollectAndCount(registry, "moox_factor_dataset_runs_total"), "new 一条 empty、old 一条 success")
	}
}

// 源数据集在历史补齐中的任务不出结果：结果数据集置“暂停”期望（enabled 为 0，没有引擎暂停记录也一样），补齐结束后回到期望清单。
func TestFactorDatasetObserverPausesSeedingTasks(t *testing.T) {
	registry := prometheus.NewRegistry()
	datasets, err := report.NewDatasetMetrics(registry, "factor")
	require.NoError(t, err)
	task := func(id, dataset string, seeding bool) domain.EngineTask {
		return domain.EngineTask{Task: domain.FactorTask{TaskID: id, SpaceID: "stockus", ResultDatasetID: dataset, Freq: "5m"}, ResultReady: true, SourceSeeding: seeding}
	}
	engine := &fakeEngineView{sets: []domain.EngineTask{task("seeding", "dataset_factor_seeding", true), task("normal", "dataset_factor_normal", false)}}
	observer := newFactorDatasetObserver(engine, datasets)
	observer.now = time.Now
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_seeding", -1) // 暂停且原因是历史补齐：enabled 为 -1，Monitor 显示“待生效”
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_normal", 1)

	engine.sets = []domain.EngineTask{task("seeding", "dataset_factor_seeding", false), task("normal", "dataset_factor_normal", false)}
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_seeding", 1)
}

// 补齐中的任务有过运行（重新登记时已在跑的任务）：它不在期望清单里，运行不上报，也不能让 observe 报错——
// 否则这一轮后面的正常任务（含别的空间）都不上报运行，Monitor 会误报它们的新鲜度过期。
func TestFactorDatasetObserverSkipsRunsOfSeedingTasks(t *testing.T) {
	registry := prometheus.NewRegistry()
	datasets, err := report.NewDatasetMetrics(registry, "factor")
	require.NoError(t, err)
	period := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	now := period.Add(10 * time.Minute)
	task := func(id, space, dataset string, seeding bool) domain.EngineTask {
		return domain.EngineTask{Task: domain.FactorTask{TaskID: id, SpaceID: space, ResultDatasetID: dataset, Freq: "5m"}, ResultReady: true, SourceSeeding: seeding}
	}
	engine := &fakeEngineView{
		sets: []domain.EngineTask{task("a_seeding", "stockus", "dataset_factor_seeding", true), task("b_normal", "crypto", "dataset_factor_normal", false)},
		runs: []domain.TaskRunSummary{
			{TaskID: "a_seeding", LastPeriodTime: period.Unix(), CompletedAt: period.Add(5*time.Minute + time.Second), LastStatus: "complete"},
			{TaskID: "b_normal", LastPeriodTime: period.Unix(), CompletedAt: period.Add(5*time.Minute + 2*time.Second), LastStatus: "complete"},
		},
	}
	observer := newFactorDatasetObserver(engine, datasets)
	observer.now = func() time.Time { return now }
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_last_run_timestamp_seconds", "dataset_factor_normal", float64(period.Add(5*time.Minute+2*time.Second).Unix()))
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_seeding", -1)
	_, found := datasetValue(t, registry, "moox_factor_dataset_last_run_timestamp_seconds", "dataset_factor_seeding")
	require.False(t, found, "补齐中的任务不上报运行，也不写首期宽限")

	// 放行：补齐前的最后一期不再上报（免得最近运行停在补齐前、马上判为运行过期），以放行时刻重新给一次首期等待宽限；
	// 之后引擎算出的新一期照常上报。
	engine.sets[0].SourceSeeding = false
	released := now.Add(2 * time.Hour)
	observer.now = func() time.Time { return released }
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_enabled", "dataset_factor_seeding", 1)
	requireDatasetValue(t, registry, "moox_factor_dataset_last_run_timestamp_seconds", "dataset_factor_seeding", float64(released.Unix()))
	_, found = datasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_seeding")
	require.False(t, found, "宽限不推进产出水位")

	next := released.Truncate(5 * time.Minute)
	engine.runs[0] = domain.TaskRunSummary{TaskID: "a_seeding", LastPeriodTime: next.Unix(), CompletedAt: next.Add(5*time.Minute + time.Second), LastStatus: "complete"}
	observer.now = func() time.Time { return next.Add(6 * time.Minute) }
	require.NoError(t, observer.observe(context.Background()))
	requireDatasetValue(t, registry, "moox_factor_dataset_output_watermark_timestamp_seconds", "dataset_factor_seeding", float64(next.Unix()))
}

type recordingDatasetMetrics struct {
	expected     []report.DatasetExpectation
	observations []report.DatasetObservation
}

func (r *recordingDatasetMetrics) ObserveInventoryRefreshError() {}

func (r *recordingDatasetMetrics) ReplaceExpected(items []report.DatasetExpectation) error {
	r.expected = append([]report.DatasetExpectation(nil), items...)
	return nil
}

func (r *recordingDatasetMetrics) ObserveRun(observation report.DatasetObservation) error {
	r.observations = append(r.observations, observation)
	return nil
}

// 偏移频率（如 1h@15m）必须经 ParseBar 正常进入期望数据集与运行观测，不能被静默跳过，且 Freq 保留完整写法。
func TestFactorDatasetObserverReportsOffsetFrequency(t *testing.T) {
	period := time.Date(2026, 10, 16, 15, 15, 0, 0, time.UTC)
	completedAt := period.Add(time.Hour + 5*time.Second)
	engine := &fakeEngineView{
		sets: []domain.EngineTask{{
			Task:        domain.FactorTask{TaskID: "ftask_off", SpaceID: "crypto", ResultDatasetID: "dataset_factor_off", Freq: "1h@15m"},
			ResultReady: true,
		}},
		runs: []domain.TaskRunSummary{{
			TaskID: "ftask_off", LastPeriodTime: period.Unix(), CompletedAt: completedAt, LastStatus: "complete",
		}},
	}
	metrics := &recordingDatasetMetrics{}
	observer := newFactorDatasetObserver(engine, metrics)
	observer.now = func() time.Time { return completedAt.Add(time.Second) }

	require.NoError(t, observer.observe(context.Background()))
	require.Len(t, metrics.expected, 1)
	require.Equal(t, report.DatasetKey{SpaceID: "crypto", DatasetID: "dataset_factor_off", Freq: "1h@15m"}, metrics.expected[0].Key)
	require.Equal(t, time.Hour, metrics.expected[0].Interval)
	require.False(t, metrics.expected[0].Paused)

	require.Len(t, metrics.observations, 1)
	require.Equal(t, report.DatasetKey{SpaceID: "crypto", DatasetID: "dataset_factor_off", Freq: "1h@15m"}, metrics.observations[0].Key)
	require.Equal(t, "success", metrics.observations[0].Result)
	require.Equal(t, period, metrics.observations[0].OutputWatermark)
}
