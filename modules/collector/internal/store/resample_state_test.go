package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/stretchr/testify/require"
)

func openResampleStore(t *testing.T) *Store {
	t.Helper()
	mgr, err := Open(&Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	require.NoError(t, mgr.ApplySchema(schema.AllSQL()))
	return mgr
}

func resampleJob(id, request string, start, end time.Time) ResampleJob {
	return ResampleJob{JobID: id, SpaceID: "crypto", TaskID: "task", RequestID: request, Origin: ResampleOriginManual, Start: start, End: end, NotBefore: start}
}

// quarterBuckets 按 15m 数范围里的桶数。
func quarterBuckets(start, end time.Time) (int, error) {
	return int(end.Sub(start) / (15 * time.Minute)), nil
}

func TestSubmitJobIsIdempotentByRequestID(t *testing.T) {
	repo := openResampleStore(t).Resample()
	ctx := context.Background()
	start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	first, created, err := repo.SubmitJob(ctx, resampleJob("job-1", "req-1", start, start.Add(24*time.Hour)))
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, ResampleJobQueued, first.Status)
	require.Equal(t, start, first.NextBucket)

	again, created, err := repo.SubmitJob(ctx, resampleJob("job-2", "req-1", start, start.Add(48*time.Hour)))
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, "job-1", again.JobID, "同一个 request_id 返回已有作业")
}

func TestSourceBackfillJobsMergeWhenOverlappingAndNotStarted(t *testing.T) {
	repo := openResampleStore(t).Resample()
	ctx := context.Background()
	base := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	submit := func(id, request string, start, end time.Time, buckets int, subjects []string, notBefore time.Time) (ResampleJob, bool) {
		job := ResampleJob{JobID: id, SpaceID: "crypto", TaskID: "task", RequestID: request, Origin: ResampleOriginSourceBackfill, Subjects: subjects, Start: start, End: end, NotBefore: notBefore, TotalBuckets: buckets, CountBuckets: quarterBuckets}
		got, created, err := repo.SubmitJob(ctx, job)
		require.NoError(t, err)
		return got, created
	}
	first, created := submit("a", "r1", base, base.Add(time.Hour), 4, []string{"A"}, base)
	require.True(t, created)
	merged, created := submit("b", "r2", base.Add(time.Hour), base.Add(2*time.Hour), 4, []string{"B"}, base.Add(time.Minute))
	require.False(t, created, "相邻范围合并进已有排队作业")
	require.Equal(t, first.JobID, merged.JobID)
	require.Equal(t, base, merged.Start)
	require.Equal(t, base.Add(2*time.Hour), merged.End)
	require.Equal(t, 8, merged.TotalBuckets)
	require.Equal(t, []string{"A", "B"}, merged.Subjects)
	require.Equal(t, base.Add(time.Minute), merged.NotBefore, "最早开始时间取较晚的一个")

	allSubjects, created := submit("c", "r3", base, base.Add(30*time.Minute), 2, nil, base)
	require.False(t, created)
	require.Empty(t, allSubjects.Subjects, "有一个是全部标的，并集仍是全部")
	require.Equal(t, 8, allSubjects.TotalBuckets, "重叠合并按并集范围数桶")

	_, created = submit("d", "r4", base.Add(10*time.Hour), base.Add(11*time.Hour), 4, []string{"A"}, base)
	require.True(t, created, "不相邻的范围单独成作业")

	manual, created, err := repo.SubmitJob(ctx, resampleJob("e", "r5", base, base.Add(time.Hour)))
	require.NoError(t, err)
	require.True(t, created, "手动作业不合并")
	require.Equal(t, ResampleOriginManual, manual.Origin)
}

// 合并按并集范围的实际桶数判断：重叠的两段不重复计数，超过上限、NoMerge 或没给数桶函数时单独建单。
func TestSourceBackfillMergeUsesUnionBucketCount(t *testing.T) {
	repo := openResampleStore(t).Resample()
	ctx := context.Background()
	base := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	bucket := 15 * time.Minute
	submit := func(id string, from, to int, noMerge bool, count func(time.Time, time.Time) (int, error)) (ResampleJob, bool) {
		job, created, err := repo.SubmitJob(ctx, ResampleJob{
			JobID: id, SpaceID: "crypto", TaskID: "task", RequestID: id, Origin: ResampleOriginSourceBackfill,
			Start: base.Add(time.Duration(from) * bucket), End: base.Add(time.Duration(to) * bucket), NotBefore: base,
			TotalBuckets: to - from, NoMerge: noMerge, CountBuckets: count,
		})
		require.NoError(t, err)
		return job, created
	}
	_, created := submit("first", 0, 8000, false, quarterBuckets)
	require.True(t, created)
	same, created := submit("same", 0, 8000, false, quarterBuckets)
	require.False(t, created, "相同区间合成一个")
	require.Equal(t, "first", same.JobID)
	require.Equal(t, 8000, same.TotalBuckets)
	grown, created := submit("grown", 5000, 10080, false, quarterBuckets)
	require.False(t, created, "并集恰好到上限仍合并")
	require.Equal(t, 10080, grown.TotalBuckets)
	over, created := submit("over", 10080, 10081, false, quarterBuckets)
	require.True(t, created, "并集超过上限不合并")
	require.Equal(t, "over", over.JobID)
	_, created = submit("small", 20000, 20002, false, quarterBuckets)
	require.True(t, created)
	_, created = submit("nomerge", 20002, 20010, true, quarterBuckets)
	require.True(t, created)
	_, created = submit("nocount", 20010, 20012, false, nil)
	require.True(t, created)
}

func TestRunnableJobsOneRunningJobPerTaskRespectingNotBefore(t *testing.T) {
	repo := openResampleStore(t).Resample()
	ctx := context.Background()
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	other := resampleJob("other", "r", now.Add(-time.Hour), now)
	other.TaskID = "other-task"
	_, _, err := repo.SubmitJob(ctx, resampleJob("first", "r1", now.Add(-2*time.Hour), now.Add(-time.Hour)))
	require.NoError(t, err)
	_, _, err = repo.SubmitJob(ctx, resampleJob("second", "r2", now.Add(-2*time.Hour), now.Add(-time.Hour)))
	require.NoError(t, err)
	_, _, err = repo.SubmitJob(ctx, other)
	require.NoError(t, err)
	delayed := resampleJob("delayed", "r3", now.Add(-time.Hour), now)
	delayed.TaskID = "delayed-task"
	delayed.NotBefore = now.Add(time.Minute)
	_, _, err = repo.SubmitJob(ctx, delayed)
	require.NoError(t, err)

	runnable, err := repo.RunnableJobs(ctx, now)
	require.NoError(t, err)
	var ids []string
	for _, job := range runnable {
		ids = append(ids, job.JobID)
	}
	require.Equal(t, []string{"first", "other"}, ids, "同一任务只取一个（桶数相同取先创建的），没到开始时间的不取")
}

// 同一任务取剩余桶数最少的作业；还没到开始时间的作业既不参选，也不挡住别的作业。
func TestRunnableJobsPrefersFewestRemainingBuckets(t *testing.T) {
	repo := openResampleStore(t).Resample()
	ctx := context.Background()
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	submit := func(id string, buckets int, notBefore time.Time) {
		job := resampleJob(id, id, now.Add(-2*time.Hour), now.Add(-time.Hour))
		job.TotalBuckets, job.NotBefore = buckets, notBefore
		_, _, err := repo.SubmitJob(ctx, job)
		require.NoError(t, err)
	}
	submit("postponed", 1, now.Add(time.Hour))
	submit("long", 5000, now)
	submit("short", 3, now)
	runnable, err := repo.RunnableJobs(ctx, now)
	require.NoError(t, err)
	require.Len(t, runnable, 1)
	require.Equal(t, "short", runnable[0].JobID)
}

func TestJobProgressStatusAndCancel(t *testing.T) {
	repo := openResampleStore(t).Resample()
	ctx := context.Background()
	start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	_, _, err := repo.SubmitJob(ctx, resampleJob("job", "r", start, start.Add(3*time.Hour)))
	require.NoError(t, err)
	started, ok, err := repo.StartJob(ctx, "job", start)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, ResampleJobRunning, started.Status)
	require.NoError(t, repo.AdvanceJob(ctx, "job", JobProgress{NextBucket: start.Add(time.Hour), DoneBuckets: 1, Written: 10, Skipped: 2, SkippedSamples: []string{"S1@t0"}}))
	require.NoError(t, repo.AdvanceJob(ctx, "job", JobProgress{NextBucket: start.Add(2 * time.Hour), DoneBuckets: 1, Written: 5, Skipped: 1, SkippedSamples: []string{"S2@t1"}}))
	job, err := repo.GetJob(ctx, "crypto", "job")
	require.NoError(t, err)
	require.Equal(t, ResampleJobRunning, job.Status)
	require.Equal(t, 2, job.DoneBuckets)
	require.EqualValues(t, 15, job.Written)
	require.EqualValues(t, 3, job.Skipped)
	require.Equal(t, []string{"S1@t0", "S2@t1"}, job.SkippedSamples)
	require.Equal(t, start.Add(2*time.Hour), job.NextBucket)

	cancelled, err := repo.CancelJob(ctx, "crypto", "job")
	require.NoError(t, err)
	require.Equal(t, ResampleJobCancelled, cancelled.Status)
	require.NoError(t, repo.AdvanceJob(ctx, "job", JobProgress{NextBucket: start.Add(3 * time.Hour), DoneBuckets: 1}), "取消后的推进被忽略")
	job, _ = repo.GetJob(ctx, "crypto", "job")
	require.Equal(t, 2, job.DoneBuckets)
	_, err = repo.CancelJob(ctx, "crypto", "job")
	require.ErrorIs(t, err, ErrResampleJobFinished)
	_, err = repo.GetJob(ctx, "crypto", "missing")
	require.ErrorIs(t, err, ErrResampleJobNotFound)
}

func TestNoticesSealIntoOutboxAtomically(t *testing.T) {
	repo := openResampleStore(t).Resample()
	ctx := context.Background()
	start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	require.NoError(t, repo.AddNotices(ctx, []BackfillNotice{
		{SpaceID: "crypto", DatasetID: "d", Frequency: "5m", SubjectID: "A", Start: start, End: start.Add(time.Hour), Origin: "auto", JobID: "j"},
		{SpaceID: "crypto", DatasetID: "d", Frequency: "5m", SubjectID: "B", Start: start, End: start.Add(time.Hour), Origin: "auto", JobID: "j"},
	}))
	notices, err := repo.UnsealedNotices(ctx, 100)
	require.NoError(t, err)
	require.Len(t, notices, 2)
	ids := []int64{notices[0].ID, notices[1].ID}

	event := OutboxEvent{EventID: "batch-1", SpaceID: "crypto", EventName: "event.collector.kline.backfilled", SubjectToken: "d", Payload: []byte("payload")}
	require.NoError(t, repo.SealBatch(ctx, ids, event))
	require.NoError(t, repo.SealBatch(ctx, ids, event), "重复封存不重复写发件箱")
	left, _ := repo.UnsealedNotices(ctx, 100)
	require.Empty(t, left)
	pending, err := repo.PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, []byte("payload"), pending[0].Payload)
	require.NoError(t, repo.MarkPublished(ctx, pending[0].ID))
	pending, _ = repo.PendingEvents(ctx, 10)
	require.Empty(t, pending)
	removed, err := repo.CleanupNotices(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 3, removed)
}

func TestFinishChunkRecordsNoticeInSameTransaction(t *testing.T) {
	mgr := openResampleStore(t)
	ctx := context.Background()
	start := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	require.NoError(t, mgr.db.Exec(`INSERT INTO t_collector_kline_backfill_jobs (c_job_id, c_space_id, c_source, c_kind, c_from, c_to, c_status) VALUES ('job', 'crypto', 'manual', 'force', ?, ?, 'running')`, start.UnixMilli(), end.UnixMilli()).Error)
	require.NoError(t, mgr.db.Exec(`INSERT INTO t_collector_kline_backfill_chunks (c_job_id, c_dataset_id, c_frequency, c_subject_id, c_from, c_to, c_chunk_id, c_status, c_attempts) VALUES ('job', 'dataset_src', '5m', 'BTC', ?, ?, 'chunk', 'running', 1)`, start.UnixMilli(), end.UnixMilli()).Error)
	var id int64
	require.NoError(t, mgr.db.Raw(`SELECT c_id FROM t_collector_kline_backfill_chunks WHERE c_chunk_id = 'chunk'`).Scan(&id).Error)

	require.NoError(t, mgr.Backfill().FinishChunk(ctx, id, 1, BackfillSucceeded, 12, ""))
	notices, err := mgr.Resample().UnsealedNotices(ctx, 10)
	require.NoError(t, err)
	require.Len(t, notices, 1)
	require.Equal(t, "dataset_src", notices[0].DatasetID)
	require.Equal(t, "BTC", notices[0].SubjectID)
	require.Equal(t, BackfillKindForce, notices[0].Origin, "force 作业的来源记为 force")
	require.Equal(t, start, notices[0].Start)

	// 失败的分块与已不属于该次尝试的分块都不产生通知。
	require.ErrorIs(t, mgr.Backfill().FinishChunk(ctx, id, 1, BackfillSucceeded, 12, ""), ErrChunkLost)
	left, _ := mgr.Resample().UnsealedNotices(ctx, 10)
	require.Len(t, left, 1)

	// FinishChunkWithoutNotice 更新分块成功状态但不写入 backfill_notices（例如越界空分块跳过）。
	require.NoError(t, mgr.db.Exec(`INSERT INTO t_collector_kline_backfill_chunks (c_job_id, c_dataset_id, c_frequency, c_subject_id, c_from, c_to, c_chunk_id, c_status, c_attempts) VALUES ('job', 'dataset_src', '5m', 'ETH', ?, ?, 'chunk-skip', 'running', 1)`, start.UnixMilli(), end.UnixMilli()).Error)
	var skipID int64
	require.NoError(t, mgr.db.Raw(`SELECT c_id FROM t_collector_kline_backfill_chunks WHERE c_chunk_id = 'chunk-skip'`).Scan(&skipID).Error)
	require.NoError(t, mgr.Backfill().FinishChunkWithoutNotice(ctx, skipID, 1, BackfillSucceeded, 0, "早于回看上限，不补"))
	left, err = mgr.Resample().UnsealedNotices(ctx, 10)
	require.NoError(t, err)
	require.Len(t, left, 1, "FinishChunkWithoutNotice 不得写入补写通知")
}
