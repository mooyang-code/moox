package resample

import (
	"context"
	"errors"
	"fmt"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/stretchr/testify/require"
)

func TestPeriodTriggerResamplesBucketOnLastSourcePeriodOnly(t *testing.T) {
	mgr := openState(t)
	storage := newFakeStorage()
	seedTask(t, mgr, storage, []string{"BTC", "ETH", "SOL"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:30:00Z"))
	trigger := &PeriodTrigger{Index: &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC", "ETH", "SOL"}}}, Engine: &Engine{Primary: storage, Markers: storage, State: mgr.Resample()}}

	// XRP 的源任务换过主来源：源行记在另一个 tag 下，与合成任务的 SourceSeriesTag 不同。
	for at := utc("2026-10-21T10:00:00Z"); at.Before(utc("2026-10-21T10:30:00Z")); at = at.Add(5 * time.Minute) {
		storage.putSource("crypto", "dataset_src", "XRP", "5m", "venue:okx", at, 1, 2, 0.5, 1, 1, 1, 1)
	}
	payload := func(period time.Time, status string, failed ...string) *eventpb.DatasetPeriodCompleted {
		return &eventpb.DatasetPeriodCompleted{
			DatasetId: "dataset_src", Frequency: "5m", PeriodTime: period.Unix(), Status: status,
			UniverseSubjectIds: []string{"BTC", "ETH", "SOL", "XRP"}, FailedSubjects: failed,
			Source: "tracker", SnapshotRef: "snapshot", CompletedAt: period.Add(6 * time.Minute).UnixMilli(),
		}
	}
	ctx := context.Background()
	// 10:00 桶（10:00–10:15）的前两根源 K 线事件不触发；最后一根（10:10）触发。SOL 在最后一根失败。
	require.NoError(t, trigger.OnPeriod(ctx, "crypto", payload(utc("2026-10-21T10:00:00Z"), "complete")))
	require.NoError(t, trigger.OnPeriod(ctx, "crypto", payload(utc("2026-10-21T10:05:00Z"), "complete")))
	require.Nil(t, storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")), "不是桶内最后一根源周期，不触发")

	require.NoError(t, trigger.OnPeriod(ctx, "crypto", payload(utc("2026-10-21T10:10:00Z"), "degraded", "SOL")))
	require.NotNil(t, storage.target("crypto", "dataset_task", "BTC", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.NotNil(t, storage.target("crypto", "dataset_task", "ETH", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")))
	require.Nil(t, storage.target("crypto", "dataset_task", "SOL", "15m", "venue:binance", utc("2026-10-21T10:00:00Z")), "degraded 事件里失败的标的先跳过，留给兜底")
	for _, tag := range []string{"venue:binance", "venue:okx"} {
		require.Nil(t, storage.target("crypto", "dataset_task", "XRP", "15m", tag, utc("2026-10-21T10:00:00Z")), "源 tag 与合成任务不同：读不到源窗口，跳过且不报错")
	}
	// 目标这一期的完成标记：全集取自源事件，源失败的 SOL 与合不出的 XRP 都在失败名单里。
	require.Len(t, storage.reported, 1)
	marker := storage.reported[0]
	require.Equal(t, utc("2026-10-21T10:00:00Z").Unix(), marker.GetPeriodTime())
	require.Equal(t, []string{"BTC", "ETH", "SOL", "XRP"}, marker.GetUniverseSubjectIds())
	require.Equal(t, []string{"SOL", "XRP"}, marker.GetFailedSubjects())
	require.Equal(t, "degraded", marker.GetStatus())

	// 事件重投：标记已在，只补标记里失败的标的，不重复上报。
	require.NoError(t, trigger.OnPeriod(ctx, "crypto", payload(utc("2026-10-21T10:10:00Z"), "degraded", "SOL")))
	require.Len(t, storage.reported, 1, "同一期不重复上报完成标记")
}

// M4 保护 ST2 主路径：PeriodTrigger 收到源周期完成事件后，即使 0 行源数据可合成（全集失败或主库一行源数据都没有），
// 仍照常上报 status="degraded"、失败名单为全集的完成标记。
func TestPeriodTriggerReportsDegradedMarkerWhenZeroSourceRows(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	// 只建合成任务，不写入任何源 K 线。
	seedTask(t, mgr, storage, nil, time.Time{}, time.Time{})
	trigger := &PeriodTrigger{
		Index:  &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC", "ETH"}}},
		Engine: &Engine{Primary: storage, Markers: storage, State: mgr.Resample()},
	}

	// 场景 1：源完成事件本身标记全部标的失败。
	require.NoError(t, trigger.OnPeriod(ctx, "crypto", &eventpb.DatasetPeriodCompleted{
		DatasetId: "dataset_src", Frequency: "5m", PeriodTime: utc("2026-10-21T10:10:00Z").Unix(), Status: "degraded",
		UniverseSubjectIds: []string{"BTC", "ETH"}, FailedSubjects: []string{"BTC", "ETH"},
		Source: "tracker", CompletedAt: utc("2026-10-21T10:16:00Z").UnixMilli(),
	}))
	// 场景 2：源完成事件未标失败，但 Storage 中该桶 0 行源数据（全部因源窗口不完整跳过）。
	require.NoError(t, trigger.OnPeriod(ctx, "crypto", &eventpb.DatasetPeriodCompleted{
		DatasetId: "dataset_src", Frequency: "5m", PeriodTime: utc("2026-10-21T10:25:00Z").Unix(), Status: "complete",
		UniverseSubjectIds: []string{"BTC", "ETH"},
		Source:             "tracker", CompletedAt: utc("2026-10-21T10:31:00Z").UnixMilli(),
	}))

	require.Empty(t, storage.upserts, "0 行源数据时不写入目标行")
	require.Len(t, storage.reported, 2, "事件主路径遇到 0 行源数据仍须上报 degraded 完成标记")
	for i, wantPeriod := range []time.Time{utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:15:00Z")} {
		marker := storage.reported[i]
		require.Equal(t, wantPeriod.Unix(), marker.GetPeriodTime())
		require.Equal(t, "degraded", marker.GetStatus())
		require.Equal(t, []string{"BTC", "ETH"}, marker.GetUniverseSubjectIds())
		require.Equal(t, []string{"BTC", "ETH"}, marker.GetFailedSubjects())
	}
}

func TestBackfillTriggerSubmitsSourceBackfillJobWithSettleDelay(t *testing.T) {
	mgr := openState(t)
	seedTask(t, mgr, newFakeStorage(), []string{"BTC"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:30:00Z"))
	confirmed := utc("2026-10-21T11:00:00Z")
	trigger := &BackfillTrigger{
		Index: &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}}, State: mgr.Resample(), SettleAfter: time.Minute,
		Now: func() time.Time { return utc("2026-10-21T12:00:00Z") },
	}
	payload := &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"BTC"}, Start: utc("2026-10-21T10:03:00Z").Unix(), End: utc("2026-10-21T10:20:00Z").Unix(),
		Origin: "auto", ConfirmedAt: confirmed.UnixMilli(),
	}
	for i := 0; i < 2; i++ { // 重复投递不重复建作业
		require.NoError(t, trigger.OnBackfilled(context.Background(), "crypto", "kbf-1", payload))
	}
	jobs, err := mgr.Resample().ListJobs(context.Background(), "crypto", "task", "", 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	job := jobs[0]
	require.Equal(t, store.ResampleOriginSourceBackfill, job.Origin)
	require.Equal(t, []string{"BTC"}, job.Subjects)
	require.Equal(t, utc("2026-10-21T10:00:00Z"), job.Start, "向外对齐到目标桶")
	require.Equal(t, utc("2026-10-21T10:30:00Z"), job.End)
	require.Equal(t, confirmed.Add(time.Minute), job.NotBefore, "最早开始时间 = 确认时刻 + 2×执行超时")
}

// 0 桶区间（起止倒挂/相等，或交易时段市场落在周末非交易时间）直接返回 nil，不建作业。
func TestBackfillTriggerIgnoresZeroBucketRanges(t *testing.T) {
	ctx := context.Background()

	// 1. crypto: start == end 与 start > end
	mgr := openState(t)
	seedTask(t, mgr, newFakeStorage(), []string{"BTC"}, utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:30:00Z"))
	trigger := &BackfillTrigger{
		Index: &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}},
		State: mgr.Resample(),
		Now:   func() time.Time { return utc("2026-10-21T12:00:00Z") },
	}
	for _, tc := range []struct {
		id         string
		start, end time.Time
	}{
		{"eq", utc("2026-10-21T10:00:00Z"), utc("2026-10-21T10:00:00Z")},
		{"rev", utc("2026-10-21T10:30:00Z"), utc("2026-10-21T10:00:00Z")},
	} {
		require.NoError(t, trigger.OnBackfilled(ctx, "crypto", tc.id, &eventpb.CollectorKlineBackfilled{
			DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"BTC"},
			Start: tc.start.Unix(), End: tc.end.Unix(), Origin: "auto",
		}))
	}
	jobs, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 10)
	require.NoError(t, err)
	require.Empty(t, jobs)

	// 2. stockcn: 周末区间 start < end，但对齐后有 0 个交易桶。
	stockMgr := openState(t)
	params := `{"source_dataset_id":"dataset_src","source_frequency":"5m","source_series_tag":"default","target_frequency":"15m"}`
	require.NoError(t, stockMgr.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "stockcn", TaskID: "stock_rs", DataType: "kline_resample", CollectParams: params, Enabled: true,
		ResultDatasetID: "dataset_stock_rs", PrepareState: domain.PrepareStateReady,
	}))
	stockTrigger := &BackfillTrigger{
		Index: &TaskIndex{Tasks: stockMgr.Tasks(), Source: fakeSource{subjects: []string{"000001.SZ"}}},
		State: stockMgr.Resample(),
		Now:   func() time.Time { return utc("2026-10-19T00:00:00Z") },
	}
	// 2026-10-17（周六）00:00 UTC 到 2026-10-18（周日）12:00 UTC，A 股无任何交易桶。
	require.NoError(t, stockTrigger.OnBackfilled(ctx, "stockcn", "kbf-weekend", &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"000001.SZ"},
		Start: utc("2026-10-17T00:00:00Z").Unix(), End: utc("2026-10-18T12:00:00Z").Unix(), Origin: "auto",
	}))
	stockJobs, err := stockMgr.Resample().ListJobs(ctx, "stockcn", "stock_rs", "", 10)
	require.NoError(t, err)
	require.Empty(t, stockJobs, "非交易时间 0 桶区间直接忽略，不返回错误也不建作业")
}

// 超过 MaxJobBuckets(10080) 的回补事件按桶数拆成多个确定性 request_id（eventID#idx）的作业，
// 不被 SubmitJob 合回超限大作业，且同一事件重投（无论原作业排队还是已结束）均幂等不重复建作业。
func TestBackfillTriggerSplitsOverMaxBucketsAndIsIdempotentOnRedelivery(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	seedTask(t, mgr, newFakeStorage(), []string{"BTC"}, utc("2026-01-01T00:00:00Z"), utc("2026-01-01T01:00:00Z"))
	confirmed := utc("2026-10-21T11:00:00Z")
	trigger := &BackfillTrigger{
		Index:       &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}},
		State:       mgr.Resample(),
		SettleAfter: time.Minute,
		Now:         func() time.Time { return utc("2026-10-21T12:00:00Z") },
	}
	start := utc("2026-01-01T00:00:00Z")
	// 25000 个 15m 桶 -> 拆成 10080 + 10080 + 4840 三份作业。
	end := start.Add(25000 * 15 * time.Minute)
	payload := &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"BTC"},
		Start: start.Unix(), End: end.Unix(), Origin: "manual", ConfirmedAt: confirmed.UnixMilli(),
	}

	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-big", payload))
	jobs, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 20)
	require.NoError(t, err)
	require.Len(t, jobs, 3, "25000 桶应拆成 3 个独立作业，不能被合并回超限大作业")

	// ListJobs 按创建时间倒序，按 RequestID 整理核对。
	byReq := map[string]store.ResampleJob{}
	for _, job := range jobs {
		byReq[job.RequestID] = job
	}
	j0, ok0 := byReq["kbf-big#0"]
	j1, ok1 := byReq["kbf-big#1"]
	j2, ok2 := byReq["kbf-big#2"]
	require.True(t, ok0 && ok1 && ok2, "拆分作业必须使用确定性 eventID#idx 作为 request_id")
	require.Equal(t, MaxJobBuckets, j0.TotalBuckets)
	require.Equal(t, MaxJobBuckets, j1.TotalBuckets)
	require.Equal(t, 25000-2*MaxJobBuckets, j2.TotalBuckets)
	require.Equal(t, start, j0.Start)
	require.Equal(t, j0.End, j1.Start, "分片无缝衔接")
	require.Equal(t, j1.End, j2.Start, "分片无缝衔接")
	require.Equal(t, end, j2.End)
	for _, job := range []store.ResampleJob{j0, j1, j2} {
		require.Equal(t, store.ResampleOriginSourceBackfill, job.Origin)
		require.Equal(t, confirmed.Add(time.Minute), job.NotBefore)
	}

	// 重投同一事件（全部排队中）：幂等，不重复建作业。
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-big", payload))
	afterRedeliver, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 20)
	require.NoError(t, err)
	require.Len(t, afterRedeliver, 3)

	// 即使其中一份已经完成，再次重投同一事件依然幂等。
	require.NoError(t, mgr.Resample().SetJobStatus(ctx, j0.JobID, store.ResampleJobSucceeded, ""))
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-big", payload))
	afterDoneRedeliver, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 20)
	require.NoError(t, err)
	require.Len(t, afterDoneRedeliver, 3)

	// 相邻小事件（总桶数未超上限）仍照常合并，不破坏既有合并优化。
	smallStart := utc("2026-10-21T10:00:00Z")
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-small-1", &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"BTC"},
		Start: smallStart.Unix(), End: smallStart.Add(30 * time.Minute).Unix(), Origin: "auto", ConfirmedAt: confirmed.UnixMilli(),
	}))
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-small-2", &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"BTC"},
		Start: smallStart.Add(30 * time.Minute).Unix(), End: smallStart.Add(60 * time.Minute).Unix(), Origin: "auto", ConfirmedAt: confirmed.UnixMilli(),
	}))
	allJobs, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 20)
	require.NoError(t, err)
	require.Len(t, allJobs, 4, "两次相邻小事件（2+2 桶 <= 10080）应合并为 1 个作业")
}

// 队列中已有与大事件尾片相邻的小作业时，拆分出的尾片不得合并进该小作业（必须独立落库 eventID#idx），
// 待小作业运行/完成后重投同一大事件依然严格幂等、不重复建作业。
func TestBackfillTriggerSplitTailStaysIdempotentWithAdjacentQueuedSmallJob(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	seedTask(t, mgr, newFakeStorage(), []string{"BTC"}, utc("2026-01-01T00:00:00Z"), utc("2026-01-01T01:00:00Z"))
	confirmed := utc("2026-10-21T11:00:00Z")
	trigger := &BackfillTrigger{
		Index:       &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}},
		State:       mgr.Resample(),
		SettleAfter: time.Minute,
		Now:         func() time.Time { return utc("2026-10-21T12:00:00Z") },
	}
	start := utc("2026-01-01T00:00:00Z")
	end := start.Add(25000 * 15 * time.Minute)

	// 先往队列里放一条与大事件尾片相邻的 2 桶小作业 kbf-tail（[end, end+30m)）。
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-tail", &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"BTC"},
		Start: end.Unix(), End: end.Add(30 * time.Minute).Unix(), Origin: "auto", ConfirmedAt: confirmed.UnixMilli(),
	}))

	// 投递 25000 桶大事件：拆出的 3 个分片均带 NoMerge=true，尾片 kbf-big#2（4840 桶）不会并入 kbf-tail。
	bigPayload := &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"BTC"},
		Start: start.Unix(), End: end.Unix(), Origin: "manual", ConfirmedAt: confirmed.UnixMilli(),
	}
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-big", bigPayload))

	jobs, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 20)
	require.NoError(t, err)
	require.Len(t, jobs, 4, "kbf-tail + kbf-big#0/#1/#2 应为 4 条独立作业")
	byReq := map[string]store.ResampleJob{}
	for _, job := range jobs {
		byReq[job.RequestID] = job
	}
	require.Contains(t, byReq, "kbf-tail")
	require.Equal(t, 2, byReq["kbf-tail"].TotalBuckets)
	require.Contains(t, byReq, "kbf-big#0")
	require.Contains(t, byReq, "kbf-big#1")
	require.Contains(t, byReq, "kbf-big#2")
	require.Equal(t, 25000-2*MaxJobBuckets, byReq["kbf-big#2"].TotalBuckets)

	// 将 kbf-tail 推进至 running / succeeded 后再次重投 kbf-big，不得重复建作业。
	require.NoError(t, mgr.Resample().SetJobStatus(ctx, byReq["kbf-tail"].JobID, store.ResampleJobRunning, ""))
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-big", bigPayload))
	require.NoError(t, mgr.Resample().SetJobStatus(ctx, byReq["kbf-tail"].JobID, store.ResampleJobSucceeded, ""))
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-big", bigPayload))

	after, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 20)
	require.NoError(t, err)
	require.Len(t, after, 4, "kbf-tail 运行/完成后重投同一大事件依然严格幂等")
}

// brokenSource 对指定源数据集返回读取失败，其余走 fakeSource。
type brokenSource struct {
	fakeSource
	broken string
}

func (b brokenSource) GetDataset(ctx context.Context, spaceID, datasetID string) (storagesource.DatasetInfo, error) {
	if datasetID == b.broken {
		return storagesource.DatasetInfo{}, errors.New("dataset not found")
	}
	return b.fakeSource.GetDataset(ctx, spaceID, datasetID)
}

// 一个任务的源数据集读不到（已删但任务仍启用）只跳过它自己，同空间其余合成任务照常匹配事件。
func TestTaskIndexSkipsTaskWhoseSourceDatasetIsUnavailable(t *testing.T) {
	mgr := openState(t)
	seedTask(t, mgr, newFakeStorage(), nil, time.Time{}, time.Time{})
	params := `{"source_dataset_id":"dataset_gone","source_frequency":"5m","source_series_tag":"venue:binance","target_frequency":"15m"}`
	require.NoError(t, mgr.Tasks().Create(context.Background(), domain.CollectionTask{
		SpaceID: "crypto", TaskID: "orphan", DataType: "kline_resample", CollectParams: params, Enabled: true,
		ResultDatasetID: "dataset_orphan", PrepareState: domain.PrepareStateReady,
	}))
	index := &TaskIndex{Tasks: mgr.Tasks(), Source: brokenSource{broken: "dataset_gone"}}

	tasks, err := index.Match(context.Background(), "crypto", "dataset_src", "5m")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, "task", tasks[0].Spec.TaskID)
}

// ConfirmedAt <= 0 时不得调用 time.UnixMilli(0) 写成 1970 绕过 SettleAfter 静默等待期，必须回落到 now + SettleAfter。
func TestBackfillTriggerZeroOrNegativeConfirmedAtRespectsSettleAfter(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	seedTask(t, mgr, newFakeStorage(), []string{"BTC"}, utc("2026-01-01T00:00:00Z"), utc("2026-01-01T01:00:00Z"))
	now := utc("2026-10-21T12:00:00Z")
	settle := 2 * time.Minute
	trigger := &BackfillTrigger{
		Index:       &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}},
		State:       mgr.Resample(),
		SettleAfter: settle,
		Now:         func() time.Time { return now },
	}
	start := utc("2026-10-21T10:00:00Z")
	for _, tc := range []struct {
		eventID     string
		confirmedAt int64
		offset      time.Duration
	}{
		{eventID: "kbf-zero", confirmedAt: 0, offset: 0},
		{eventID: "kbf-negative", confirmedAt: -1000, offset: time.Hour},
	} {
		require.NoError(t, trigger.OnBackfilled(ctx, "crypto", tc.eventID, &eventpb.CollectorKlineBackfilled{
			DatasetId: "dataset_src", Frequency: "5m", SubjectIds: []string{"BTC"},
			Start: start.Add(tc.offset).Unix(), End: start.Add(tc.offset + 30*time.Minute).Unix(),
			Origin: "auto", ConfirmedAt: tc.confirmedAt,
		}))
	}
	jobs, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 10)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	for _, job := range jobs {
		require.Equal(t, now.Add(settle), job.NotBefore, "request=%s 不得绕过 SettleAfter 静默期", job.RequestID)
	}
}

// 补采事件的任务查询：未就绪的任务也提交作业；源数据集读取临时失败时返回错误等事件重投，不存在时忽略。
func TestBackfillTargetsKeepsUnreadyTasksAndRetriesTransientErrors(t *testing.T) {
	mgr := openState(t)
	params := `{"source_dataset_id":"dataset_src","source_frequency":"5m","source_series_tag":"venue:binance","target_frequency":"15m"}`
	require.NoError(t, mgr.Tasks().Create(context.Background(), domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task", DataType: "kline_resample", CollectParams: params, Enabled: true,
		ResultDatasetID: "dataset_task", PrepareState: domain.PrepareStatePending,
	}))
	payload := &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", Start: utc("2026-10-21T10:00:00Z").Unix(), End: utc("2026-10-21T10:30:00Z").Unix(), Origin: "auto",
	}
	index := &TaskIndex{Tasks: mgr.Tasks(), Source: failingSource{err: errors.New("i/o timeout")}}
	trigger := &BackfillTrigger{Index: index, State: mgr.Resample()}
	require.ErrorContains(t, trigger.OnBackfilled(context.Background(), "crypto", "kbf-1", payload), "i/o timeout")

	index.Source = failingSource{err: fmt.Errorf("%w: get dataset", storagesource.ErrNotFound)}
	require.NoError(t, trigger.OnBackfilled(context.Background(), "crypto", "kbf-1", payload))
	jobs, err := mgr.Resample().ListJobs(context.Background(), "crypto", "task", "", 10)
	require.NoError(t, err)
	require.Empty(t, jobs)

	index.Source = fakeSource{subjects: []string{"BTC"}}
	require.NoError(t, trigger.OnBackfilled(context.Background(), "crypto", "kbf-1", payload))
	jobs, err = mgr.Resample().ListJobs(context.Background(), "crypto", "task", "", 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1, "任务还没就绪也要建作业")
}

type failingSource struct {
	fakeSource
	err error
}

func (f failingSource) GetDataset(context.Context, string, string) (storagesource.DatasetInfo, error) {
	return storagesource.DatasetInfo{}, f.err
}
