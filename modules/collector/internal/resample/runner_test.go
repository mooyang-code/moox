package resample

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/attention"
	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

type fakeSource struct {
	subjects []string
	info     storagesource.DatasetInfo
}

func (f fakeSource) GetDataset(_ context.Context, spaceID, _ string) (storagesource.DatasetInfo, error) {
	if f.info.Alignment != "" || f.info.ColumnTypes != nil || len(f.info.SubjectTags) > 0 {
		out := f.info
		if len(out.SubjectTags) == 0 {
			out.SubjectTags = []string{"tag"}
		}
		return out, nil
	}
	info := sourceInfoForSpace(spaceID)
	info.SubjectTags = []string{"tag"}
	return info, nil
}

func (f fakeSource) ResolveSubjects(context.Context, string, []string) ([]domain.Subject, error) {
	out := make([]domain.Subject, len(f.subjects))
	for i, id := range f.subjects {
		out[i] = domain.Subject{SubjectID: id}
	}
	return out, nil
}

// seedTask 在库里建一个就绪的合成任务，并给源数据集铺好 [from, to) 内每根 5m。
func seedTask(t *testing.T, mgr *store.Store, storage *fakeStorage, subjects []string, from, to time.Time) {
	t.Helper()
	params := `{"source_dataset_id":"dataset_src","source_frequency":"5m","source_series_tag":"venue:binance","target_frequency":"15m"}`
	require.NoError(t, mgr.Tasks().Create(context.Background(), domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task", DataType: "kline_resample", CollectParams: params, Enabled: true,
		ResultDatasetID: "dataset_task", PrepareState: domain.PrepareStateReady,
	}))
	for at := from; at.Before(to); at = at.Add(5 * time.Minute) {
		for _, subject := range subjects {
			storage.putSource("crypto", "dataset_src", subject, "5m", "venue:binance", at, 1, 2, 0.5, 1, 1, 1, 1)
		}
	}
}

func TestFallbackFillsOnlyMissingSubjectsOfRecentClosedBuckets(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	now := utc("2026-10-21T10:36:30Z")
	seedTask(t, mgr, storage, []string{"BTC", "ETH"}, utc("2026-10-21T09:00:00Z"), utc("2026-10-21T10:30:00Z"))
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	fallback := &Fallback{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC", "ETH"}}, Engine: engine, Config: FallbackConfig{SpaceID: "crypto", LookbackBars: 3}}

	// 最近 3 个已收盘的桶（收盘不晚于 now−60s）：10:00、10:15 已收盘；10:30 的桶 10:45 才收盘。再往前是 09:45。
	// 三个桶都已过迟到容忍且没有完成标记：按源数据集当前的标的合成并上报标记。
	require.NoError(t, fallback.Tick(context.Background(), now))
	require.Len(t, storage.reported, 3, "三个桶各上报一次完成标记")
	for _, start := range []string{"2026-10-21T09:45:00Z", "2026-10-21T10:00:00Z", "2026-10-21T10:15:00Z"} {
		for _, subject := range []string{"BTC", "ETH"} {
			require.NotNil(t, storage.target("crypto", "dataset_task", subject, "15m", "venue:binance", utc(start)), "%s %s", subject, start)
		}
	}
	require.Nil(t, storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", utc("2026-10-21T10:30:00Z")), "未收盘的桶不合成")
	require.Nil(t, storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", utc("2026-10-21T09:30:00Z")), "超出最近 3 根的不管")

	notices, err := mgr.Resample().UnsealedNotices(context.Background(), 10)
	require.NoError(t, err)
	require.Empty(t, notices, "上报完成标记的那次写入不记补写通知")

	// 再检查一次：已经有行，不再写。
	before := len(storage.upserts)
	require.NoError(t, fallback.Tick(context.Background(), now))
	require.Equal(t, before, len(storage.upserts), "兜底检查没有缺口时什么都不写")

	// 删掉一行：已有标记的桶只补这一个标的，不重复上报，补写记为补写通知。
	delete(storage.rows, keyText(rowKey("crypto", "dataset_task", "ETH", "15m", utc("2026-10-21T10:00:00Z"), "venue:binance")))
	require.NoError(t, fallback.Tick(context.Background(), now))
	last := storage.upserts[len(storage.upserts)-1]
	require.Len(t, last, 1)
	require.Equal(t, "ETH", last[0].GetKey().GetTimeSeries().GetSubjectId())
	require.Len(t, storage.reported, 3, "已有标记的桶补写时不重复上报")
	notices, err = mgr.Resample().UnsealedNotices(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, notices, 1)
	require.Equal(t, "ETH", notices[0].SubjectID)
	require.True(t, notices[0].Start.Equal(utc("2026-10-21T10:00:00Z")))
	require.Equal(t, store.NoticeOriginResample, notices[0].Origin)
}

// 没有完成标记的桶：收盘后过了宽限（60 秒）、还没过迟到容忍（120 秒）时仍留给事件主路径，既不写行也不上报；
// 过了迟到容忍兜底检查才按源数据集当前的标的合成并上报。
func TestFallbackReportsUnmarkedBucketOnlyAfterLateness(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	seedTask(t, mgr, storage, []string{"BTC"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:15:00Z"))
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample()}
	fallback := &Fallback{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}, Engine: engine, Config: FallbackConfig{SpaceID: "crypto", LookbackBars: 1}}

	// 10:00 桶 10:15 收盘：10:16:30 已过宽限、未过迟到容忍（10:17:00）。
	require.NoError(t, fallback.Tick(context.Background(), utc("2026-10-21T10:16:30Z")))
	require.Empty(t, storage.upserts, "迟到容忍内不写行")
	require.Empty(t, storage.reported, "迟到容忍内不上报完成标记")

	// 收盘后 121 秒：合成并上报。
	require.NoError(t, fallback.Tick(context.Background(), utc("2026-10-21T10:17:01Z")))
	require.NotNil(t, storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.Len(t, storage.reported, 1)
	marker := storage.reported[0]
	require.Equal(t, utc("2026-10-21T10:00:00Z").Unix(), marker.GetPeriodTime())
	require.Equal(t, "complete", marker.GetStatus())
	require.Equal(t, []string{"BTC"}, marker.GetUniverseSubjectIds())
	require.Empty(t, marker.GetFailedSubjects())
}

// 兜底自建全集时扣掉采集名单排除：被排除的标的实时不采，不能算进失败名单。
func TestFallbackSkipsExcludedSubjects(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	seedTask(t, mgr, storage, []string{"BTC"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:15:00Z"))
	require.NoError(t, mgr.SubjectExclusions().Set(context.Background(), []store.SubjectExclusion{{SpaceID: "crypto", SubjectID: "eth", Reason: "公告下架", Caller: "test"}}))
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample()}
	fallback := &Fallback{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC", "ETH"}}, Exclusions: mgr.SubjectExclusions(), Engine: engine, Config: FallbackConfig{SpaceID: "crypto", LookbackBars: 1}}

	require.NoError(t, fallback.Tick(context.Background(), utc("2026-10-21T10:17:01Z")))
	require.Len(t, storage.reported, 1)
	require.Equal(t, []string{"BTC"}, storage.reported[0].GetUniverseSubjectIds())
	require.Empty(t, storage.reported[0].GetFailedSubjects(), "被排除的 ETH 不算失败")
}

// 宽限内（收盘不到 60 秒）的桶兜底检查不看：即使已有标记、还缺失败标的的行，也留给事件主路径，过了宽限才补；没有就绪的任务不检查。
func TestFallbackSkipsGraceWindowAndUnpreparedTasks(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	seedTask(t, mgr, storage, []string{"BTC"}, utc("2026-10-21T09:45:00Z"), utc("2026-10-21T10:15:00Z"))
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample()}
	fallback := &Fallback{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}, Engine: engine, Config: FallbackConfig{SpaceID: "crypto", LookbackBars: 1}}
	task := makeTask(t, "crypto", "5m", "15m")
	early, _, err := task.Clock.BucketAt(utc("2026-10-21T09:45:00Z"))
	require.NoError(t, err)
	bucket, _, err := task.Clock.BucketAt(utc("2026-10-21T10:00:00Z"))
	require.NoError(t, err)
	// 09:45 桶事件主路径已经做完（有行也有标记）；10:00 桶事件主路径上报时 BTC 的源还不全，记为失败、没有行。
	_, err = engine.CompleteBucket(ctx, task, early, []string{"BTC"}, nil)
	require.NoError(t, err)
	storage.putMarker(task, bucket, []string{"BTC"}, []string{"BTC"})
	upserts, reported := len(storage.upserts), len(storage.reported)

	// 10:15:30：10:00 桶刚收盘 30 秒，在宽限内，兜底检查只看到已经齐了的 09:45 桶。
	require.NoError(t, fallback.Tick(ctx, utc("2026-10-21T10:15:30Z")))
	require.Equal(t, upserts, len(storage.upserts), "宽限内的桶不补")
	require.Equal(t, reported, len(storage.reported), "宽限内不上报")

	// 10:16:30：过了宽限，按已有标记只补 BTC，不重复上报，补写记为补写通知。
	require.NoError(t, fallback.Tick(ctx, utc("2026-10-21T10:16:30Z")))
	require.NotNil(t, storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", bucket.Key))
	require.Equal(t, reported, len(storage.reported), "已有标记的桶不重复上报")
	notices, err := mgr.Resample().UnsealedNotices(ctx, 10)
	require.NoError(t, err)
	require.Len(t, notices, 1)
	require.Equal(t, "BTC", notices[0].SubjectID)
	require.True(t, notices[0].Start.Equal(bucket.Key))

	// 任务没有就绪时不检查：同一个缺口不再补。
	delete(storage.rows, keyText(rowKey("crypto", "dataset_task", "BTC", "15m", bucket.Key, "venue:binance")))
	upserts = len(storage.upserts)
	require.NoError(t, mgr.Tasks().SetPrepareState(ctx, "crypto", "task", domain.PrepareStateWaitingView, ""))
	require.NoError(t, fallback.Tick(ctx, utc("2026-10-21T10:18:30Z")))
	require.Equal(t, upserts, len(storage.upserts), "没有就绪的任务不检查")
}

// SpaceID 为空时兜底检查自动覆盖全部存在启用重采样任务的空间（含自定义空间），不再写死 4 个市场。
func TestFallbackAcrossAllSpacesCoversCustomSpace(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	now := utc("2026-10-21T10:36:30Z")
	params := `{"source_dataset_id":"dataset_src","source_frequency":"5m","source_series_tag":"venue:ext","target_frequency":"15m"}`
	require.NoError(t, mgr.Tasks().Create(context.Background(), domain.CollectionTask{
		SpaceID: "sandbox", TaskID: "task-sandbox", DataType: "kline_resample", CollectParams: params, Enabled: true,
		ResultDatasetID: "dataset_sandbox_15m", PrepareState: domain.PrepareStateReady,
	}))
	for at := utc("2026-10-21T10:00:00Z"); at.Before(utc("2026-10-21T10:30:00Z")); at = at.Add(5 * time.Minute) {
		storage.putSource("sandbox", "dataset_src", "EXT", "5m", "venue:ext", at, 1, 2, 0.5, 1.5, 10, 0, 0)
	}
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	fallback := &Fallback{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"EXT"}}, Engine: engine, Config: FallbackConfig{LookbackBars: 2}}
	require.NoError(t, fallback.Tick(context.Background(), now))
	require.NotNil(t, storage.target("sandbox", "dataset_sandbox_15m", "EXT", "15m", "venue:ext", utc("2026-10-21T10:15:00Z")))
}

// M4：全局暂停（SystemPaused=true）时跳过整个兜底检查，恢复后照常执行。
func TestFallbackSkipsWhenSystemPaused(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	now := utc("2026-10-21T10:17:01Z")
	seedTask(t, mgr, storage, []string{"BTC"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:15:00Z"))
	paused := true
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	fallback := &Fallback{
		Tasks:        mgr.Tasks(),
		Source:       fakeSource{subjects: []string{"BTC"}},
		SystemPaused: func() bool { return paused },
		Engine:       engine,
		Config:       FallbackConfig{SpaceID: "crypto", LookbackBars: 1},
	}

	require.NoError(t, fallback.Tick(ctx, now))
	require.Empty(t, storage.upserts, "全局暂停时不写目标行")
	require.Empty(t, storage.reported, "全局暂停时不上报完成标记")

	paused = false
	require.NoError(t, fallback.Tick(ctx, now))
	require.Len(t, storage.upserts, 1)
	require.Len(t, storage.reported, 1)
}

// M4：处于 PausedSpaces 中的空间跳过兜底检查，未暂停空间照常执行；查询暂停列表失败时不误跑兜底。
func TestFallbackSkipsPausedSpacesAndRunsUnpausedSpaces(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	now := utc("2026-10-21T10:17:01Z")
	params := `{"source_dataset_id":"dataset_src","source_frequency":"5m","source_series_tag":"venue:binance","target_frequency":"15m"}`
	for _, tc := range []struct {
		space, taskID, targetID string
	}{
		{"crypto", "task-crypto", "dataset_crypto_15m"},
		{"sandbox", "task-sandbox", "dataset_sandbox_15m"},
	} {
		require.NoError(t, mgr.Tasks().Create(ctx, domain.CollectionTask{
			SpaceID: tc.space, TaskID: tc.taskID, DataType: "kline_resample", CollectParams: params,
			Enabled: true, ResultDatasetID: tc.targetID, PrepareState: domain.PrepareStateReady,
		}))
		for at := utc("2026-10-21T10:00:00Z"); at.Before(utc("2026-10-21T10:15:00Z")); at = at.Add(5 * time.Minute) {
			storage.putSource(tc.space, "dataset_src", "BTC", "5m", "venue:binance", at, 1, 2, 0.5, 1, 1, 1, 1)
		}
	}
	require.NoError(t, mgr.FetchPlans().SetPaused(ctx, "sandbox", true))

	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	fallback := &Fallback{
		Tasks:        mgr.Tasks(),
		Source:       fakeSource{subjects: []string{"BTC"}},
		PausedSpaces: mgr.FetchPlans().PausedSpaces,
		Engine:       engine,
		Config:       FallbackConfig{LookbackBars: 1},
	}

	require.NoError(t, fallback.Tick(ctx, now))
	require.NotNil(t, storage.target("crypto", "dataset_crypto_15m", "BTC", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.Nil(t, storage.target("sandbox", "dataset_sandbox_15m", "BTC", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")), "暂停空间不写行")
	require.Len(t, storage.reported, 1, "只上报未暂停空间的完成标记")
	require.Equal(t, "dataset_crypto_15m", storage.reported[0].GetDatasetId())

	// 查暂停列表出错时返回错误且不误跑 sandbox。
	fallback.PausedSpaces = func(context.Context) (map[string]bool, error) {
		return nil, errors.New("pause table unavailable")
	}
	require.ErrorContains(t, fallback.Tick(ctx, now), "read paused spaces")
	require.Len(t, storage.reported, 1)

	// 解除 sandbox 暂停后，sandbox 正常执行。
	require.NoError(t, mgr.FetchPlans().SetPaused(ctx, "sandbox", false))
	fallback.PausedSpaces = mgr.FetchPlans().PausedSpaces
	require.NoError(t, fallback.Tick(ctx, now))
	require.NotNil(t, storage.target("sandbox", "dataset_sandbox_15m", "BTC", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.Len(t, storage.reported, 2)
}

// M4：兜底路径遇到 0 行源数据可合成的空桶（完全无源行，或源窗口均不完整导致 0 行产出）时，
// 不写完成标记、不发事件、不增加兜底/跳过指标；待后续源数据齐备后再正常合成并上报。
func TestFallbackSkipsEmptyBucketWithoutReportingMarker(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	now := utc("2026-10-21T10:17:01Z")
	// 只建任务不写任何源数据。
	seedTask(t, mgr, storage, nil, time.Time{}, time.Time{})
	metrics := NewMetrics(prometheus.NewRegistry())
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Metrics: metrics, Now: func() time.Time { return now }}
	fallback := &Fallback{
		Tasks:   mgr.Tasks(),
		Source:  fakeSource{subjects: []string{"BTC", "ETH"}},
		Engine:  engine,
		Metrics: metrics,
		Config:  FallbackConfig{SpaceID: "crypto", LookbackBars: 1},
	}

	// 1. 完全 0 行源数据：不写行、不上报完成标记、不发通知、不记指标。
	require.NoError(t, fallback.Tick(ctx, now))
	require.Empty(t, storage.upserts)
	require.Empty(t, storage.reported, "兜底路径对 0 行空桶不得上报 100% 失败完成标记")
	notices, err := mgr.Resample().UnsealedNotices(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, notices)
	require.Zero(t, testutil.ToFloat64(metrics.Fallbacks))
	require.Zero(t, testutil.ToFloat64(metrics.Skipped))

	// 2. 仅有不完整源窗口（缺最后 1 根 5m），依然 0 行可合成：同样跳过不上报。
	storage.putSource("crypto", "dataset_src", "BTC", "5m", "venue:binance", utc("2026-10-21T10:00:00Z"), 1, 2, 0.5, 1, 1, 1, 1)
	storage.putSource("crypto", "dataset_src", "BTC", "5m", "venue:binance", utc("2026-10-21T10:05:00Z"), 1, 2, 0.5, 1, 1, 1, 1)
	require.NoError(t, fallback.Tick(ctx, now))
	require.Empty(t, storage.upserts)
	require.Empty(t, storage.reported)
	require.Zero(t, testutil.ToFloat64(metrics.Fallbacks))

	// 3. 补齐 BTC 的最后 1 根源 K 线（>=1 个标的可合成）：照常写入并上报 degraded 标记（ETH 失败）。
	storage.putSource("crypto", "dataset_src", "BTC", "5m", "venue:binance", utc("2026-10-21T10:10:00Z"), 1, 2, 0.5, 1, 1, 1, 1)
	require.NoError(t, fallback.Tick(ctx, now))
	require.NotNil(t, storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.Nil(t, storage.target("crypto", "dataset_task", "ETH", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.Len(t, storage.reported, 1)
	marker := storage.reported[0]
	require.Equal(t, "degraded", marker.GetStatus())
	require.Equal(t, []string{"BTC", "ETH"}, marker.GetUniverseSubjectIds())
	require.Equal(t, []string{"ETH"}, marker.GetFailedSubjects())
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.Fallbacks))
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.Skipped))
}

// S5：二级串联合成兜底检查沿用一级目标透传的 market_type，正确过滤按市场类型配置的标的排除规则。
func TestChainedResampleFallbackAppliesMarketTypeExclusions(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	now := utc("2026-10-21T10:17:01Z")

	// 1. 先通过 Catalog 为一级合成任务（1m -> 5m）准备目标数据集，验证 market_type="spot" 被透传写入。
	metadata := newCatalogMetadataFake("")
	catalog := &Catalog{Metadata: metadata, View: catalogViewStateFake{metadata: metadata}}
	level1Task := domain.CollectionTask{SpaceID: "crypto", TaskID: "task-5m", DataType: "kline_resample"}
	level1Params := &domain.CollectParams{
		SourceDatasetID: "dataset_raw_1m", SourceFrequency: "1m", SourceSeriesTag: "venue:binance", TargetFrequency: "5m",
	}
	rawSource := storagesource.DatasetInfo{
		DataSourceID: "binance", Alignment: "epoch_utc", SubjectTags: []string{"binance_spot"},
		Attributes: map[string]string{"market_type": "spot"}, ColumnTypes: cryptoColumnTypes(),
	}
	require.NoError(t, catalog.PrepareTarget(ctx, level1Task, level1Params, rawSource))
	level1ID := taskresult.ResultIDs(level1Task.TaskID).DatasetID
	level1Dataset := metadata.datasets[level1ID]
	require.NotNil(t, level1Dataset)
	require.Equal(t, "spot", level1Dataset.GetAttributes()["market_type"])

	// 2. 以一级合成目标为源建立二级串联合成任务（5m -> 15m），并设置按 market_type 区分的排除名单：
	//    ETH 仅在 spot 排除（应被过滤）；SOL 仅在 swap 排除（不应被过滤）。
	level2Params := fmt.Sprintf(`{"source_dataset_id":%q,"source_frequency":"5m","source_series_tag":"venue:binance","target_frequency":"15m"}`, level1ID)
	require.NoError(t, mgr.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task-15m", DataType: "kline_resample", CollectParams: level2Params,
		Enabled: true, ResultDatasetID: "dataset_task_15m", PrepareState: domain.PrepareStateReady,
	}))
	require.NoError(t, mgr.SubjectExclusions().Set(ctx, []store.SubjectExclusion{
		{SpaceID: "crypto", SubjectID: "ETH", MarketType: "spot", Reason: "现货下架", Caller: "test"},
		{SpaceID: "crypto", SubjectID: "SOL", MarketType: "swap", Reason: "仅永续下架", Caller: "test"},
	}))
	for at := utc("2026-10-21T10:00:00Z"); at.Before(utc("2026-10-21T10:15:00Z")); at = at.Add(5 * time.Minute) {
		for _, subject := range []string{"BTC", "SOL"} {
			storage.putSource("crypto", level1ID, subject, "5m", "venue:binance", at, 1, 2, 0.5, 1, 1, 1, 1)
		}
	}

	level1AsSource := storagesource.DatasetInfo{
		DataSourceID: level1Dataset.GetDataSourceId(),
		Alignment:    level1Dataset.GetAlignment(),
		SubjectTags:  level1Dataset.GetSubjectTags(),
		Attributes:   level1Dataset.GetAttributes(),
		ColumnTypes:  cryptoColumnTypes(),
	}
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	fallback := &Fallback{
		Tasks:      mgr.Tasks(),
		Source:     fakeSource{subjects: []string{"BTC", "ETH", "SOL"}, info: level1AsSource},
		Exclusions: mgr.SubjectExclusions(),
		Engine:     engine,
		Config:     FallbackConfig{SpaceID: "crypto", LookbackBars: 1},
	}

	require.NoError(t, fallback.Tick(ctx, now))
	require.Len(t, storage.reported, 1)
	marker := storage.reported[0]
	require.Equal(t, "complete", marker.GetStatus(), "spot 下被排除的 ETH 不得算进失败名单")
	require.Equal(t, []string{"BTC", "SOL"}, marker.GetUniverseSubjectIds(), "仅排除 spot 的 ETH，保留 swap 排除的 SOL")
	require.Empty(t, marker.GetFailedSubjects())
	require.NotNil(t, storage.target("crypto", "dataset_task_15m", "BTC", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.NotNil(t, storage.target("crypto", "dataset_task_15m", "SOL", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.Nil(t, storage.target("crypto", "dataset_task_15m", "ETH", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
}

func submit(t *testing.T, mgr *store.Store, task *Task, start, end time.Time, subjects []string, now time.Time) store.ResampleJob {
	t.Helper()
	n := 0
	job, _, err := SubmitJob(context.Background(), mgr.Resample(), task, SubmitJobRequest{SpaceID: "crypto", TaskID: "task", RequestID: "req", Start: start, End: end, Subjects: subjects}, func() string {
		n++
		return fmt.Sprintf("job-%d", n)
	}, now)
	require.NoError(t, err)
	return job
}

func TestSubmitJobAlignsOutwardAndEnforcesBucketLimit(t *testing.T) {
	mgr := openState(t)
	task := makeTask(t, "crypto", "5m", "15m")
	now := utc("2026-10-22T00:00:00Z")
	job := submit(t, mgr, task, utc("2026-10-21T10:01:00Z"), utc("2026-10-21T10:31:00Z"), nil, now)
	require.Equal(t, utc("2026-10-21T10:00:00Z"), job.Start)
	require.Equal(t, utc("2026-10-21T10:45:00Z"), job.End, "向外对齐到目标桶：10:31 落在 10:30–10:45")
	require.Equal(t, 3, job.TotalBuckets)

	_, _, err := SubmitJob(context.Background(), mgr.Resample(), task, SubmitJobRequest{SpaceID: "crypto", TaskID: "task", RequestID: "big", Start: utc("2025-01-01T00:00:00Z"), End: utc("2026-01-01T00:00:00Z")}, func() string { return "x" }, now)
	require.ErrorContains(t, err, "more than")
	_, _, err = SubmitJob(context.Background(), mgr.Resample(), task, SubmitJobRequest{SpaceID: "crypto", TaskID: "task", RequestID: "bad", Start: now, End: now}, func() string { return "y" }, now)
	require.ErrorContains(t, err, "after start")
}

func TestJobRunnerBackfillsRangeWithCursorSyncAndSkips(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	seedTask(t, mgr, storage, []string{"BTC", "ETH"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T11:00:00Z"))
	// ETH 在 10:15 桶缺一根源数据。
	delete(storage.rows, keyText(rowKey("crypto", "dataset_src", "ETH", "5m", utc("2026-10-21T10:25:00Z"), "venue:binance")))
	now := utc("2026-10-21T12:00:00Z")
	engine := &Engine{Primary: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	flushed := 0
	runner := &JobRunner{State: mgr.Resample(), Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC", "ETH"}}, Engine: engine,
		Flush: func(context.Context) error { flushed++; return nil }, Config: JobRunnerConfig{BucketsPerRound: 2}}
	task := makeTask(t, "crypto", "5m", "15m")
	job := submit(t, mgr, task, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T11:00:00Z"), nil, now)
	require.Equal(t, 4, job.TotalBuckets)

	// 每轮最多推进 2 个桶：第一轮后游标在 10:30。
	require.NoError(t, runner.Tick(context.Background(), now))
	progress, err := mgr.Resample().GetJob(context.Background(), "crypto", job.JobID)
	require.NoError(t, err)
	require.Equal(t, store.ResampleJobRunning, progress.Status)
	require.Equal(t, 2, progress.DoneBuckets)
	require.Equal(t, utc("2026-10-21T10:30:00Z"), progress.NextBucket)

	require.NoError(t, runner.Tick(context.Background(), now))
	progress, _ = mgr.Resample().GetJob(context.Background(), "crypto", job.JobID)
	require.Equal(t, store.ResampleJobSucceeded, progress.Status, "范围推进完成后直接冲刷通知并标记成功")
	require.EqualValues(t, 7, progress.Written, "4 个桶 × 2 个标的，减去 ETH 跳过的 1 个")
	require.EqualValues(t, 1, progress.Skipped)
	require.Len(t, progress.SkippedSamples, 1)
	require.Contains(t, progress.SkippedSamples[0], "ETH")
	require.GreaterOrEqual(t, flushed, 1)

	// 历史作业的普通写入都记为补写通知，作业 ID 在通知里。
	notices, err := mgr.Resample().UnsealedNotices(context.Background(), 100)
	require.NoError(t, err)
	require.Len(t, notices, 4, "两轮 × 两个标的，每轮每标的合并成一条")
	require.Equal(t, job.JobID, notices[0].JobID)
	require.Equal(t, "dataset_task", notices[0].DatasetID)
}

func TestJobRunnerClipsToLatestClosedBucketAndHonorsCancelAndNotBefore(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	seedTask(t, mgr, storage, []string{"BTC"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T11:00:00Z"))
	now := utc("2026-10-21T10:32:00Z") // 10:30 的桶还没收盘
	engine := &Engine{Primary: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	runner := &JobRunner{State: mgr.Resample(), Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}, Engine: engine}
	task := makeTask(t, "crypto", "5m", "15m")
	job := submit(t, mgr, task, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T11:00:00Z"), nil, now)
	require.NoError(t, runner.Tick(context.Background(), now))
	progress, _ := mgr.Resample().GetJob(context.Background(), "crypto", job.JobID)
	require.Equal(t, store.ResampleJobSucceeded, progress.Status, "所有已收盘桶完成后直接标记成功")
	require.EqualValues(t, 2, progress.Written, "只合成已收盘的 10:00 与 10:15 两个桶")
	require.Nil(t, storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", utc("2026-10-21T10:30:00Z")))

	// 取消后不再推进。
	second := store.ResampleJob{JobID: "later", SpaceID: "crypto", TaskID: "task", RequestID: "later", Origin: store.ResampleOriginManual,
		Start: utc("2026-10-21T10:00:00Z"), End: utc("2026-10-21T10:15:00Z"), NotBefore: now.Add(time.Hour)}
	_, _, err := mgr.Resample().SubmitJob(context.Background(), second)
	require.NoError(t, err)
	require.NoError(t, runner.Tick(context.Background(), now))
	waiting, _ := mgr.Resample().GetJob(context.Background(), "crypto", "later")
	require.Equal(t, store.ResampleJobQueued, waiting.Status, "没到最早开始时间不开始")
	_, err = mgr.Resample().CancelJob(context.Background(), "crypto", "later")
	require.NoError(t, err)
	require.NoError(t, runner.Tick(context.Background(), now.Add(2*time.Hour)))
	cancelled, _ := mgr.Resample().GetJob(context.Background(), "crypto", "later")
	require.Equal(t, store.ResampleJobCancelled, cancelled.Status)
}

func TestJobRunnerFailsJobsWithoutTaskAndRetriesTransientErrors(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	seedTask(t, mgr, storage, []string{"BTC"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:30:00Z"))
	now := utc("2026-10-21T12:00:00Z")
	engine := &Engine{Primary: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	runner := &JobRunner{State: mgr.Resample(), Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}, Engine: engine}
	task := makeTask(t, "crypto", "5m", "15m")

	attn := &fakeAttention{}
	runner.Attention = attn
	storage.readErr = fmt.Errorf("storage down")
	job := submit(t, mgr, task, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:30:00Z"), nil, now)
	at := now
	for i := 1; i <= attentionAfterFailures+1; i++ {
		require.Error(t, runner.Tick(context.Background(), at))
		progress, _ := mgr.Resample().GetJob(context.Background(), "crypto", job.JobID)
		require.Equal(t, store.ResampleJobRunning, progress.Status, "临时错误不让作业失败")
		require.Contains(t, progress.LastError, "storage down")
		require.Equal(t, at.Add(jobBackoff(i)), progress.NotBefore, "按次数退避")
		require.NoError(t, runner.Tick(context.Background(), at), "退避期内不重试")
		require.Equal(t, i >= attentionAfterFailures, len(attn.details) > 0, "第 %d 次", i)
		at = progress.NotBefore
	}
	require.Contains(t, attn.details[0], job.JobID)
	storage.readErr = nil
	require.NoError(t, runner.Tick(context.Background(), at))
	progress, _ := mgr.Resample().GetJob(context.Background(), "crypto", job.JobID)
	require.Equal(t, store.ResampleJobSucceeded, progress.Status)
	require.Empty(t, progress.LastError)
	require.Empty(t, attn.details, "恢复后清除关注项")

	orphan := store.ResampleJob{JobID: "orphan", SpaceID: "crypto", TaskID: "gone", RequestID: "o", Start: utc("2026-10-21T10:00:00Z"), End: utc("2026-10-21T10:15:00Z"), NotBefore: now}
	_, _, err := mgr.Resample().SubmitJob(context.Background(), orphan)
	require.NoError(t, err)
	require.Error(t, runner.Tick(context.Background(), now))
	failed, _ := mgr.Resample().GetJob(context.Background(), "crypto", "orphan")
	require.Equal(t, store.ResampleJobFailed, failed.Status)
}

type fakeAttention struct{ details []string }

func (f *fakeAttention) Set(_ string, details map[string][]string) {
	f.details = details[attention.KindResampleJobStuck]
}

func TestJobBackoffCapsAtLimit(t *testing.T) {
	for failures, want := range map[int]time.Duration{1: time.Minute, 2: 2 * time.Minute, 4: 8 * time.Minute, 5: maxJobBackoff, 100: maxJobBackoff} {
		require.Equal(t, want, jobBackoff(failures), "failures=%d", failures)
	}
}

// 长作业进行中提交的小作业先跑完，长作业回到原游标继续；一轮里每个标的只记一条合并后的补写通知。
func TestJobRunnerRunsSmallJobFirstAndMergesNoticesPerRound(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	seedTask(t, mgr, storage, []string{"BTC", "ETH"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T11:30:00Z"))
	now := utc("2026-10-21T12:00:00Z")
	engine := &Engine{Primary: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	runner := &JobRunner{State: mgr.Resample(), Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC", "ETH"}}, Engine: engine,
		Config: JobRunnerConfig{BucketsPerRound: 3}}
	task := makeTask(t, "crypto", "5m", "15m")
	get := func(id string) store.ResampleJob {
		job, err := mgr.Resample().GetJob(context.Background(), "crypto", id)
		require.NoError(t, err)
		return job
	}

	long := submit(t, mgr, task, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T11:30:00Z"), nil, now)
	require.NoError(t, runner.Tick(context.Background(), now))
	require.Equal(t, utc("2026-10-21T10:45:00Z"), get(long.JobID).NextBucket)
	notices, err := mgr.Resample().UnsealedNotices(context.Background(), 100)
	require.NoError(t, err)
	require.Len(t, notices, 2, "三个桶、两个标的只记两条")
	for _, notice := range notices {
		require.Equal(t, long.JobID, notice.JobID)
		require.True(t, notice.Start.Equal(utc("2026-10-21T10:00:00Z")))
		require.True(t, notice.End.Equal(utc("2026-10-21T10:45:00Z")))
	}

	small, _, err := SubmitJob(context.Background(), mgr.Resample(), task, SubmitJobRequest{
		SpaceID: "crypto", TaskID: "task", RequestID: "small", Start: utc("2026-10-21T11:00:00Z"), End: utc("2026-10-21T11:15:00Z"),
	}, func() string { return "small" }, now)
	require.NoError(t, err)
	require.NoError(t, runner.Tick(context.Background(), now))
	require.Equal(t, store.ResampleJobSucceeded, get(small.JobID).Status)
	require.Equal(t, utc("2026-10-21T10:45:00Z"), get(long.JobID).NextBucket, "长作业游标不动")
	require.NoError(t, runner.Tick(context.Background(), now))
	require.Equal(t, store.ResampleJobSucceeded, get(long.JobID).Status)
}

// 一轮中途出错、被取消或进程退出时，已经写下的桶都要有补写通知。
func TestJobRunnerRecordsNoticesForWrittenBucketsWhenInterrupted(t *testing.T) {
	for _, mode := range []string{"error", "cancel", "shutdown"} {
		t.Run(mode, func(t *testing.T) {
			mgr := openState(t)
			storage := newFakeStorage()
			seedTask(t, mgr, storage, []string{"BTC"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:45:00Z"))
			now := utc("2026-10-21T12:00:00Z")
			engine := &Engine{Primary: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
			runner := &JobRunner{State: mgr.Resample(), Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}, Engine: engine}
			job := submit(t, mgr, makeTask(t, "crypto", "5m", "15m"), utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:45:00Z"), nil, now)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// 第一个桶写成功之后制造中断。
			storage.afterUpsert = func() {
				switch mode {
				case "error":
					storage.readErr = fmt.Errorf("storage down")
				case "cancel":
					_, err := mgr.Resample().CancelJob(context.Background(), "crypto", job.JobID)
					require.NoError(t, err)
				case "shutdown":
					cancel()
				}
			}
			_ = runner.Tick(ctx, now)
			notices, err := mgr.Resample().UnsealedNotices(context.Background(), 100)
			require.NoError(t, err)
			require.Len(t, notices, 1)
			require.True(t, notices[0].Start.Equal(utc("2026-10-21T10:00:00Z")))
			require.True(t, notices[0].End.Equal(utc("2026-10-21T10:15:00Z")))
			got, err := mgr.Resample().GetJob(context.Background(), "crypto", job.JobID)
			require.NoError(t, err)
			if mode != "cancel" {
				require.Equal(t, utc("2026-10-21T10:15:00Z"), got.NextBucket)
				require.Equal(t, store.ResampleJobRunning, got.Status)
			}
		})
	}
}
