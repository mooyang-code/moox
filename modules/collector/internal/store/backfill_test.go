package store

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func createRecheckTestJob(t *testing.T, repo *BackfillRepository, chunkIDs ...string) {
	t.Helper()
	from := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	chunks := make([]BackfillChunk, 0, len(chunkIDs))
	for _, id := range chunkIDs {
		chunks = append(chunks, BackfillChunk{DatasetID: "d", Frequency: "1m", SubjectID: id, From: from, To: from.Add(time.Hour), ChunkID: id})
	}
	require.NoError(t, repo.CreateJob(context.Background(), BackfillJob{JobID: "job", SpaceID: "crypto", DatasetID: "d", Frequency: "1m", From: from, To: from.Add(time.Hour)}, chunks))
}

// 复查仍缺、退回待执行的分块（c_missing 非空）：给了复查时限时，要到最后一次改动早于时限才取出；
// 等待中的分块不挡同一作业里排在后面的分块，也不影响名额过期的运行中分块；时限为零（强制重拉、历史补齐）时立即取出。
func TestClaimChunksWaitsForTheRecheckDelay(t *testing.T) {
	ctx := context.Background()
	repo := openPlanTestStore(t).Backfill()
	createRecheckTestJob(t, repo, "c1", "c2")
	latestEnd := time.Now().Add(time.Minute)
	// 退回刚刚发生：时限取比复查间隔（3 分钟）更早的时刻，分块还在等；时限在未来相当于已经过了间隔。
	waiting, passed := time.Now().Add(-15*time.Minute), time.Now().Add(time.Minute)

	first, err := repo.ClaimChunks(ctx, "job", 1, latestEnd, waiting)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, "c1", first[0].ChunkID, "没有复查记录的分块不受时限影响")
	require.NoError(t, repo.RequeueChunk(ctx, first[0].ID, first[0].Attempts, "60-120", "1 bars are still missing after the backfill"))

	// 没过复查间隔：c1 不取出，也不挡排在后面的 c2。c2 认领时给的最迟结束时间已过，模拟结果不明、名额过期。
	sibling, err := repo.ClaimChunks(ctx, "job", 5, time.Now().Add(-time.Second), waiting)
	require.NoError(t, err)
	require.Len(t, sibling, 1)
	require.Equal(t, "c2", sibling[0].ChunkID)
	expired, err := repo.ClaimChunks(ctx, "job", 5, latestEnd, waiting)
	require.NoError(t, err)
	require.Len(t, expired, 1, "名额过期的运行中分块照常重新认领，等待复查的 c1 仍不取出")
	require.Equal(t, "c2", expired[0].ChunkID)

	again, err := repo.ClaimChunks(ctx, "job", 5, latestEnd, passed)
	require.NoError(t, err)
	require.Len(t, again, 1, "过了复查间隔才取出 c1")
	require.Equal(t, "c1", again[0].ChunkID)
	require.Equal(t, 2, again[0].Attempts)

	require.NoError(t, repo.RequeueChunk(ctx, again[0].ID, again[0].Attempts, "60-120", "1 bars are still missing after the backfill"))
	immediate, err := repo.ClaimChunks(ctx, "job", 5, latestEnd, time.Time{})
	require.NoError(t, err)
	require.Len(t, immediate, 1, "时限为零时退回后立即取出")
	require.Equal(t, "c1", immediate[0].ChunkID)
}

// 认领后因名额已满放回：写回认领前的改动时间，已过复查间隔的分块不从放回那一刻重新等。
func TestReleaseChunkRestoresTheMtimeBeforeTheClaim(t *testing.T) {
	ctx := context.Background()
	repo := openPlanTestStore(t).Backfill()
	createRecheckTestJob(t, repo, "c1")
	latestEnd := time.Now().Add(time.Minute)
	first, err := repo.ClaimChunks(ctx, "job", 1, latestEnd, time.Time{})
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.NoError(t, repo.RequeueChunk(ctx, first[0].ID, first[0].Attempts, "60-120", "1 bars are still missing after the backfill"))
	// 这次退回发生在 1 小时前，早已过了复查间隔。
	requeuedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	require.NoError(t, repo.db.Model(&backfillChunkRow{}).Where("c_id = ?", first[0].ID).Update("c_mtime", requeuedAt.UnixMilli()).Error)

	waiting := time.Now().Add(-15 * time.Minute)
	claimed, err := repo.ClaimChunks(ctx, "job", 1, latestEnd, waiting)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.True(t, claimed[0].UpdatedAt.Equal(requeuedAt), "认领返回认领前的改动时间")
	require.NoError(t, repo.ReleaseChunk(ctx, claimed[0].ID, claimed[0].Attempts, claimed[0].UpdatedAt))

	_, stored, err := repo.GetJob(ctx, "job")
	require.NoError(t, err)
	require.Equal(t, BackfillQueued, stored[0].Status)
	require.Equal(t, 1, stored[0].Attempts, "放回退回这次尝试")
	require.True(t, stored[0].UpdatedAt.Equal(requeuedAt), "放回写回认领前的改动时间")
	again, err := repo.ClaimChunks(ctx, "job", 1, latestEnd, waiting)
	require.NoError(t, err)
	require.Len(t, again, 1, "放回后不重新等复查间隔")
}

// 补采作业来源枚举含 funding_fix；FinishChunk 写补写通知时仅 manual 强制作业记为 force，
// funding_fix 与 close_refetch 等系统强制作业保留作业自身来源。
func TestFinishChunkNoticeOriginPreservesSystemForceSources(t *testing.T) {
	require.True(t, IsValidBackfillSource(BackfillSourceFundingFix))
	require.False(t, IsValidBackfillSource("unknown"))

	ctx := context.Background()
	mgr := openPlanTestStore(t)
	repo := mgr.Backfill()
	from := time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)
	to := from.Add(15 * time.Minute)
	latestEnd := time.Now().Add(time.Minute)

	cases := []struct {
		jobID      string
		source     string
		kind       string
		wantOrigin string
	}{
		{"job-manual-force", BackfillSourceManual, BackfillKindForce, BackfillKindForce},
		{"job-manual-gap", BackfillSourceManual, BackfillKindGap, BackfillSourceManual},
		{"job-funding-fix", BackfillSourceFundingFix, BackfillKindForce, BackfillSourceFundingFix},
		{"job-close-refetch", BackfillSourceCloseRefetch, BackfillKindForce, BackfillSourceCloseRefetch},
	}
	for _, tc := range cases {
		require.NoError(t, repo.CreateJob(ctx, BackfillJob{
			JobID: tc.jobID, SpaceID: "crypto", Source: tc.source, Kind: tc.kind,
			DatasetID: "ds_15m", Frequency: "15m", From: from, To: to,
		}, []BackfillChunk{{
			DatasetID: "ds_15m", Frequency: "15m", SubjectID: "BTC-USDT",
			From: from, To: to, ChunkID: "chunk-" + tc.jobID,
		}}))
		claimed, err := repo.ClaimChunks(ctx, tc.jobID, 1, latestEnd, time.Time{})
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		require.NoError(t, repo.FinishChunk(ctx, claimed[0].ID, claimed[0].Attempts, BackfillSucceeded, 1, ""))
	}

	notices, err := mgr.Resample().UnsealedNotices(ctx, 20)
	require.NoError(t, err)
	got := map[string]string{}
	for _, n := range notices {
		got[n.JobID] = n.Origin
	}
	for _, tc := range cases {
		require.Equal(t, tc.wantOrigin, got[tc.jobID], tc.jobID)
	}
}

// ActiveChunkTargets 关联未结束作业与分块表按（数据集，标的，分块起点）返回在途目标，
// 只筛指定空间与来源，且只认仍在排队的分块：执行中、已完成、已失败的分块都不挡新的更正。
func TestActiveChunkTargetsFiltersBySpaceSourceAndQueuedChunks(t *testing.T) {
	ctx := context.Background()
	repo := openPlanTestStore(t).Backfill()
	bar1 := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	bar2 := time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)

	require.NoError(t, repo.CreateJob(ctx, BackfillJob{
		JobID: "ff-active", SpaceID: "crypto", Source: BackfillSourceFundingFix, Kind: BackfillKindForce,
		DatasetID: "ds_15m", Frequency: "15m", From: bar1, To: bar1.Add(15 * time.Minute),
	}, []BackfillChunk{
		{DatasetID: "ds_15m", Frequency: "15m", SubjectID: "BTC-USDT", From: bar1, To: bar1.Add(15 * time.Minute), ChunkID: "c-btc"},
		{DatasetID: "ds_15m", Frequency: "15m", SubjectID: "ETH-USDT", From: bar1, To: bar1.Add(15 * time.Minute), ChunkID: "c-eth"},
		{DatasetID: "ds_15m", Frequency: "15m", SubjectID: "XRP-USDT", From: bar1, To: bar1.Add(15 * time.Minute), ChunkID: "c-xrp"},
		{DatasetID: "ds_15m", Frequency: "15m", SubjectID: "ADA-USDT", From: bar1, To: bar1.Add(15 * time.Minute), ChunkID: "c-ada"},
	}))
	// 作业运行中：BTC 执行中、ETH 已完成、XRP 已失败，只有 ADA 仍在排队。
	claimed, err := repo.ClaimChunks(ctx, "ff-active", 3, time.Now().Add(time.Minute), time.Time{})
	require.NoError(t, err)
	require.Len(t, claimed, 3)
	require.NoError(t, repo.SetJobStatus(ctx, "ff-active", BackfillRunning, ""))
	require.NoError(t, repo.FinishChunk(ctx, claimed[1].ID, claimed[1].Attempts, BackfillSucceeded, 1, ""))
	require.NoError(t, repo.FinishChunk(ctx, claimed[2].ID, claimed[2].Attempts, BackfillFailed, 0, "err"))

	// 已结束的 funding_fix 作业与其他来源/其他空间的作业均不应返回。
	require.NoError(t, repo.CreateJob(ctx, BackfillJob{
		JobID: "ff-done", SpaceID: "crypto", Source: BackfillSourceFundingFix, Kind: BackfillKindForce,
		DatasetID: "ds_15m", Frequency: "15m", From: bar2, To: bar2.Add(15 * time.Minute),
	}, []BackfillChunk{
		{DatasetID: "ds_15m", Frequency: "15m", SubjectID: "SOL-USDT", From: bar2, To: bar2.Add(15 * time.Minute), ChunkID: "c-sol"},
	}))
	require.NoError(t, repo.SetJobStatus(ctx, "ff-done", BackfillSucceeded, ""))

	require.NoError(t, repo.CreateJob(ctx, BackfillJob{
		JobID: "auto-active", SpaceID: "crypto", Source: BackfillSourceAuto, Kind: BackfillKindGap,
		DatasetID: "ds_15m", Frequency: "15m", From: bar1, To: bar1.Add(15 * time.Minute),
	}, []BackfillChunk{
		{DatasetID: "ds_15m", Frequency: "15m", SubjectID: "DOGE-USDT", From: bar1, To: bar1.Add(15 * time.Minute), ChunkID: "c-doge"},
	}))

	targets, err := repo.ActiveChunkTargets(ctx, "crypto", BackfillSourceFundingFix)
	require.NoError(t, err)
	require.Equal(t, []BackfillChunkTarget{
		{DatasetID: "ds_15m", SubjectID: "ADA-USDT", From: bar1},
	}, targets)
}
