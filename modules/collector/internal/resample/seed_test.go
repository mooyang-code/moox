package resample

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/stretchr/testify/require"
)

// seedFollowFixture 是跟随补齐的夹具：源 dataset_src（5m）有一条补齐记录，合成任务 task 产出 15m。
func seedFollowFixture(t *testing.T) (*store.Store, *SeedSubmitter, store.HistorySeed) {
	t.Helper()
	mgr := openState(t)
	seedTask(t, mgr, newFakeStorage(), []string{"BTC"}, time.Time{}, time.Time{})
	effective := utc("2026-10-21T10:00:00Z")
	seed := store.HistorySeed{
		SpaceID: "crypto", DatasetID: "dataset_src", Frequency: "5m", Status: store.SeedRunning,
		TargetFrom: effective.Add(-48 * time.Hour), ReleaseFrom: effective.Add(-3 * time.Hour), EffectiveFrom: effective, StartedAt: effective,
	}
	created, err := mgr.Backfill().CreateHistorySeed(context.Background(), seed)
	require.NoError(t, err)
	require.True(t, created)
	n := 0
	submitter := &SeedSubmitter{
		Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}, State: mgr.Resample(), Seeds: mgr.Backfill(), SettleAfter: time.Minute,
		NewID: func() string { n++; return "seed-job-" + string(rune('a'+n)) },
	}
	return mgr, submitter, seed
}

func targetOf(t *testing.T, mgr *store.Store) TargetSeed {
	t.Helper()
	ctx := context.Background()
	tasks, err := mgr.Tasks().ListEnabledResample(ctx)
	require.NoError(t, err)
	seeds, err := mgr.Backfill().HistorySeeds(ctx, "", false)
	require.NoError(t, err)
	jobs, err := mgr.Resample().SeedJobs(ctx)
	require.NoError(t, err)
	targets := TargetSeeds(tasks, seeds, jobs)
	require.Len(t, targets, 1)
	return targets[0]
}

// 放行段补完提交放行段作业；它结束后目标放行；全部补完再提交全量作业，完成前目标一直是已放行、不退回等待。
func TestSeedSubmitterFollowsReleaseThenCompletion(t *testing.T) {
	mgr, submitter, seed := seedFollowFixture(t)
	ctx := context.Background()
	now := seed.EffectiveFrom.Add(10 * time.Minute)
	jobs := func() []store.ResampleJob {
		out, err := mgr.Resample().SeedJobs(ctx)
		require.NoError(t, err)
		return out
	}

	require.NoError(t, submitter.Tick(ctx, now))
	require.Empty(t, jobs(), "放行段还没补完不提交")
	require.Equal(t, TargetWaiting, targetOf(t, mgr).State)

	releasedAt := now
	ok, err := mgr.Backfill().MarkHistorySeedReleased(ctx, "crypto", "dataset_src", "5m", releasedAt)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, submitter.Tick(ctx, now))
	require.NoError(t, submitter.Tick(ctx, now.Add(time.Minute)))
	require.Len(t, jobs(), 1, "重复执行不重复提交")
	release := jobs()[0]
	require.True(t, release.Start.Equal(seed.ReleaseFrom))
	require.True(t, release.NotBefore.Equal(now), "放行段不静置")
	require.Equal(t, TargetWaiting, targetOf(t, mgr).State, "放行段作业没结束前仍在等")

	_, started, err := mgr.Resample().StartJob(ctx, release.JobID, now)
	require.NoError(t, err)
	require.True(t, started)
	require.NoError(t, mgr.Resample().AdvanceJob(ctx, release.JobID, store.JobProgress{NextBucket: release.End, DoneBuckets: 12}))
	require.NoError(t, mgr.Resample().SetJobStatus(ctx, release.JobID, store.ResampleJobSucceeded, ""))
	target := targetOf(t, mgr)
	require.Equal(t, TargetReleased, target.State)
	require.Equal(t, 11, target.ReleasedBars, "实际处理的桶数减去起点那一桶")

	finished := now.Add(time.Hour)
	seed.Status, seed.FinishedAt = store.SeedDone, &finished
	_, err = mgr.Backfill().UpdateHistorySeed(ctx, seed, store.SeedRunning)
	require.NoError(t, err)
	require.Equal(t, TargetReleased, targetOf(t, mgr).State, "源已补完、全量作业还没提交的空档不退回等待")
	require.NoError(t, submitter.Tick(ctx, finished))
	require.Len(t, jobs(), 2)
	full := jobs()[1]
	require.True(t, full.Start.Equal(seed.TargetFrom))
	require.True(t, full.NotBefore.Equal(finished.Add(time.Minute)), "全量作业带静置")
	require.Equal(t, TargetReleased, targetOf(t, mgr).State)

	removed, err := mgr.Resample().CleanupFinishedJobs(ctx, time.Now().Add(24*time.Hour))
	require.NoError(t, err)
	require.Zero(t, removed, "跟随补齐的作业不清理，否则会重新提交")

	require.NoError(t, mgr.Resample().SetJobStatus(ctx, full.JobID, store.ResampleJobSucceeded, ""))
	require.Equal(t, TargetComplete, targetOf(t, mgr).State)
}

// 手动放行与拼作业失败：目标立即不再算补齐中，仍提交一次全量合成。
func TestSeedSubmitterDoesNotHoldTargetsForSkippedOrFailedSeeds(t *testing.T) {
	for _, status := range []string{store.SeedSkipped, store.SeedFailed} {
		mgr, submitter, seed := seedFollowFixture(t)
		ctx := context.Background()
		finished := seed.EffectiveFrom.Add(time.Hour)
		seed.Status, seed.FinishedAt = status, &finished
		_, err := mgr.Backfill().UpdateHistorySeed(ctx, seed, store.SeedRunning)
		require.NoError(t, err)
		require.Equal(t, TargetComplete, targetOf(t, mgr).State, status)
		require.NoError(t, submitter.Tick(ctx, finished))
		jobs, err := mgr.Resample().SeedJobs(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 1, status)
	}
}

// 补齐进行中忽略补齐分块的事件，记录结束后照常处理。
func TestBackfillTriggerIgnoresSeedEventsWhileSeeding(t *testing.T) {
	mgr, _, seed := seedFollowFixture(t)
	ctx := context.Background()
	trigger := &BackfillTrigger{Index: &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}}, State: mgr.Resample(), Seeds: mgr.Backfill()}
	payload := &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "5m", Origin: store.BackfillSourceSeed,
		Start: utc("2026-10-21T08:00:00Z").Unix(), End: utc("2026-10-21T09:00:00Z").Unix(),
	}
	count := func() int {
		jobs, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 10)
		require.NoError(t, err)
		return len(jobs)
	}
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-seed-1", payload))
	require.Zero(t, count())

	finished := seed.EffectiveFrom
	seed.Status, seed.FinishedAt = store.SeedSkipped, &finished
	_, err := mgr.Backfill().UpdateHistorySeed(ctx, seed, store.SeedRunning)
	require.NoError(t, err)
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-seed-2", payload))
	require.Equal(t, 1, count())
}

// 正常结束前确认的补齐事件由全量作业处理；结束之后才确认的（事后重试）照常处理。
func TestBackfillTriggerIgnoresSeedEventsConfirmedBeforeFinish(t *testing.T) {
	mgr, _, seed := seedFollowFixture(t)
	ctx := context.Background()
	trigger := &BackfillTrigger{Index: &TaskIndex{Tasks: mgr.Tasks(), Source: fakeSource{subjects: []string{"BTC"}}}, State: mgr.Resample(), Seeds: mgr.Backfill()}
	finished := seed.EffectiveFrom
	seed.Status, seed.FinishedAt = store.SeedDone, &finished
	_, err := mgr.Backfill().UpdateHistorySeed(ctx, seed, store.SeedRunning)
	require.NoError(t, err)
	deliver := func(id string, confirmedAt time.Time) int {
		require.NoError(t, trigger.OnBackfilled(ctx, "crypto", id, &eventpb.CollectorKlineBackfilled{
			DatasetId: "dataset_src", Frequency: "5m", Origin: store.BackfillSourceSeed, ConfirmedAt: confirmedAt.UnixMilli(),
			Start: utc("2026-10-21T08:00:00Z").Unix(), End: utc("2026-10-21T09:00:00Z").Unix(),
		}))
		jobs, err := mgr.Resample().ListJobs(ctx, "crypto", "task", "", 10)
		require.NoError(t, err)
		return len(jobs)
	}
	require.Zero(t, deliver("kbf-tail", finished.Add(-time.Second)))
	require.Equal(t, 1, deliver("kbf-retry", finished.Add(time.Hour)))
}

// 补齐结束很久之后才轮到提交（合成任务后建或后就绪）：全量作业一直合到提交时刻，中间不留空洞。
func TestSeedSubmitterFullJobReachesSubmitTime(t *testing.T) {
	mgr, submitter, seed := seedFollowFixture(t)
	ctx := context.Background()
	finished := seed.EffectiveFrom.Add(time.Hour)
	seed.Status, seed.FinishedAt = store.SeedDone, &finished
	_, err := mgr.Backfill().UpdateHistorySeed(ctx, seed, store.SeedRunning)
	require.NoError(t, err)

	now := finished.Add(72 * time.Hour)
	require.NoError(t, submitter.Tick(ctx, now))
	jobs, err := mgr.Resample().SeedJobs(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.True(t, jobs[0].Start.Equal(seed.TargetFrom))
	require.False(t, jobs[0].End.Before(now), "终点覆盖到提交时刻")
}

// 记录建出来就没有可补区间（保留期或行情源不允许）：目标不算补齐中。
func TestTargetSeedsCompleteWhenSourceHasNoHistory(t *testing.T) {
	mgr, _, seed := seedFollowFixture(t)
	tasks, err := mgr.Tasks().ListEnabledResample(context.Background())
	require.NoError(t, err)
	finished := seed.EffectiveFrom.Add(-5 * time.Minute)
	seed.Status, seed.FinishedAt, seed.TargetFrom = store.SeedDone, &finished, seed.EffectiveFrom

	targets := TargetSeeds(tasks, []store.HistorySeed{seed}, nil)
	require.Len(t, targets, 1)
	require.Equal(t, TargetComplete, targets[0].State)
}

// 放行段作业失败、被取消，或成功但没有合成出完整的桶时目标没有可用数据：继续等全量作业。
func TestSeedTargetWaitsWhenReleaseJobFails(t *testing.T) {
	for _, status := range []string{store.ResampleJobFailed, store.ResampleJobCancelled, store.ResampleJobSucceeded} {
		mgr, submitter, seed := seedFollowFixture(t)
		ctx := context.Background()
		now := seed.EffectiveFrom.Add(10 * time.Minute)
		ok, err := mgr.Backfill().MarkHistorySeedReleased(ctx, "crypto", "dataset_src", "5m", now)
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, submitter.Tick(ctx, now))
		jobs, err := mgr.Resample().SeedJobs(ctx)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		require.NoError(t, mgr.Resample().SetJobStatus(ctx, jobs[0].JobID, status, ""))
		require.Equal(t, TargetWaiting, targetOf(t, mgr).State, status)
	}
}
