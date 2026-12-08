package resample

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/attention"
	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

// MaxJobBuckets 是单个历史合成作业最多覆盖的目标桶数。
const MaxJobBuckets = domain.MaxResampleBackfillBuckets

// 临时错误不让作业进入失败：按 1、2、4、8 分钟退避（封顶 maxJobBackoff）后重试。
// 连续失败达到 attentionAfterFailures 轮时上报关注项，推进了任何一个桶就清零。
const (
	attentionAfterFailures = 5
	jobBackoffUnit         = time.Minute
	maxJobBackoff          = 15 * time.Minute
)

// jobAttention 上报需要人看的作业（report.Attention）。
type jobAttention interface {
	Set(source string, details map[string][]string)
}

// jobAttentionSource 是历史合成作业在关注项里的来源名。
const jobAttentionSource = "resample_jobs"

// jobBackoff 返回第 failures 次连续失败之后的等待时长。
func jobBackoff(failures int) time.Duration {
	delay := jobBackoffUnit
	for i := 1; i < failures && delay < maxJobBackoff; i++ {
		delay *= 2
	}
	return min(delay, maxJobBackoff)
}

// JobRunnerConfig 是历史合成作业的运行参数。
type JobRunnerConfig struct {
	// BucketsPerRound 是每个作业每轮最多推进的目标桶数，保证单轮有界。
	BucketsPerRound int
	// MaxJobsPerRound 是每轮最多推进的作业数（每个任务一个）。
	MaxJobsPerRound int
}

func (c JobRunnerConfig) withDefaults() JobRunnerConfig {
	if c.BucketsPerRound <= 0 {
		c.BucketsPerRound = 20
	}
	if c.MaxJobsPerRound <= 0 {
		c.MaxJobsPerRound = 8
	}
	return c
}

// JobRunner 推进历史合成作业：范围内的目标桶按游标逐桶执行，进程重启后从游标继续。
// 它与事件主路径、兜底检查互不加锁，三者写同一个桶时写出的是同一个值。
type JobRunner struct {
	State  *store.ResampleStateRepository
	Tasks  *store.TaskRepository
	Source subjectSource
	Engine *Engine
	// Flush 非空时，作业结束时立即冲刷它的补写通知（不等发布协程的下一轮）。
	Flush  func(ctx context.Context) error
	Config JobRunnerConfig
	// Attention 非空时，连续失败的作业上报关注项。
	Attention jobAttention

	mu       sync.Mutex
	failures map[string]int
	stuck    map[string]string
}

// Tick 推进一轮。上一轮还没结束时直接跳过。
func (r *JobRunner) Tick(ctx context.Context, now time.Time) error {
	_, err := r.tick(ctx, now)
	return err
}

// Run 连续推进历史作业直到 ctx 结束：有作业推进就接着做下一轮，没有可做的事时每隔 idle 看一次；paused 为真时不推进。
func (r *JobRunner) Run(ctx context.Context, idle time.Duration, paused func() bool) {
	for ctx.Err() == nil {
		advanced := 0
		if paused == nil || !paused() {
			roundCtx := tracecontext.Start(ctx, "")
			var err error
			advanced, err = r.tick(roundCtx, time.Now().UTC())
			// 单个作业的错误已在 tick 里记过；一个都没推进时再记一次，覆盖读作业清单失败。
			if err != nil && advanced == 0 && ctx.Err() == nil {
				log.WarnContextf(roundCtx, "[Collector] resample job round made no progress: %v", err)
			}
		}
		if advanced > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(idle):
		}
	}
}

func (r *JobRunner) tick(ctx context.Context, now time.Time) (int, error) {
	if r == nil || r.State == nil || r.Tasks == nil || r.Source == nil || r.Engine == nil {
		return 0, errors.New("resample job runner dependencies are required")
	}
	if !r.mu.TryLock() {
		return 0, nil
	}
	defer r.mu.Unlock()
	cfg := r.Config.withDefaults()
	jobs, err := r.State.RunnableJobs(ctx, now)
	if err != nil {
		return 0, err
	}
	if err := r.forgetEnded(ctx); err != nil {
		return 0, err
	}
	var firstErr error
	advanced := 0
	for _, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		if advanced >= cfg.MaxJobsPerRound {
			break
		}
		moved, err := r.advance(ctx, job, now, cfg)
		if moved {
			advanced++
		}
		if err != nil {
			log.WarnContextf(ctx, "[Collector] resample job failed round job=%s task=%s: %v", job.JobID, job.TaskID, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return advanced, firstErr
}

// advance 推进一个作业；moved 表示这一轮确实推进了（停用的任务、一个桶都没成功的作业不算，不占每轮的作业名额）。
func (r *JobRunner) advance(ctx context.Context, job store.ResampleJob, now time.Time, cfg JobRunnerConfig) (moved bool, err error) {
	err = r.advanceJob(ctx, job, now, cfg, &moved)
	return moved, err
}

func (r *JobRunner) advanceJob(ctx context.Context, job store.ResampleJob, now time.Time, cfg JobRunnerConfig, moved *bool) error {
	collection, err := r.Tasks.GetByTaskID(ctx, job.SpaceID, job.TaskID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return r.fail(ctx, job, now, fmt.Errorf("task not found: %w", err), true)
	}
	if err != nil {
		return r.fail(ctx, job, now, fmt.Errorf("get resample task: %w", err), false)
	}
	if !collection.Enabled || collection.PrepareState != domain.PrepareStateReady {
		return nil // 任务停用或还没就绪：作业原地等待
	}
	params, err := domain.ParseCollectParams(collection.CollectParams, collection.DataType)
	if err != nil {
		return r.fail(ctx, job, now, err, true)
	}
	sourceInfo, err := r.Source.GetDataset(ctx, collection.SpaceID, params.SourceDatasetID)
	if err != nil {
		return r.fail(ctx, job, now, fmt.Errorf("get resample source Dataset: %w", err), false)
	}
	task, err := NewTaskForSource(*collection, sourceInfo)
	if err != nil {
		return r.fail(ctx, job, now, err, true)
	}
	if job.Status == store.ResampleJobQueued {
		fresh, started, err := r.State.StartJob(ctx, job.JobID, now)
		if err != nil || !started {
			return err // 已被取消或最早开始时间被合并推后：下一轮再看
		}
		job = fresh
		end, err := r.effectiveEnd(task, job, now)
		if err != nil {
			return r.fail(ctx, job, now, err, false)
		}
		total, countErr := r.countBuckets(task, job.Start, end)
		if countErr != nil {
			return r.fail(ctx, job, now, countErr, false)
		}
		if total > MaxJobBuckets {
			return r.fail(ctx, job, now, fmt.Errorf("job covers %d buckets, more than the limit %d", total, MaxJobBuckets), true)
		}
		if err := r.State.SetJobTotal(ctx, job.JobID, total); err != nil {
			return err
		}
	}
	end, err := r.effectiveEnd(task, job, now)
	if err != nil {
		return r.fail(ctx, job, now, err, false)
	}

	buckets, err := task.Clock.Between(job.NextBucket, end, cfg.BucketsPerRound)
	if err != nil {
		return r.fail(ctx, job, now, err, false)
	}
	if len(buckets) == 0 {
		err := r.finish(ctx, job, task, now)
		*moved = err == nil
		return err
	}
	subjects, err := r.jobSubjects(ctx, task, sourceInfo.SubjectTags, job)
	if err != nil {
		return r.fail(ctx, job, now, err, false)
	}
	progress := store.JobProgress{NextBucket: job.NextBucket}
	spans := &noticeSpans{}
	// commit 保存本轮结果：先记已写桶的补写通知，再推进游标，中途崩溃时游标没动、这些桶会重做，通知不会丢。
	// 进程退出时 ctx 已取消，落库用独立的有限时上下文。
	commit := func() error {
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := r.State.AddNotices(persist, spans.notices(job.JobID)); err != nil {
			return fmt.Errorf("record resample notices: %w", err)
		}
		return r.State.AdvanceJob(persist, job.JobID, progress)
	}
	for _, bucket := range buckets {
		if ctx.Err() != nil {
			break
		}
		// 每个桶开始前确认作业还在运行：取消之后不再继续写。
		if current, getErr := r.State.GetJob(ctx, job.SpaceID, job.JobID); getErr == nil && current.Status != store.ResampleJobRunning {
			return commit()
		}
		result, runErr := r.Engine.runBucket(ctx, task, bucket, subjects, true, spans.add)
		if runErr != nil {
			if commitErr := commit(); commitErr != nil {
				return r.fail(ctx, job, now, errors.Join(runErr, commitErr), false)
			}
			if progress.DoneBuckets > 0 {
				*moved = true
				r.clearFailures(job.JobID)
			}
			return r.fail(ctx, job, now, runErr, false)
		}
		progress.NextBucket = bucket.End
		progress.DoneBuckets++
		progress.Written += int64(result.Written)
		progress.Skipped += int64(len(result.Skipped))
		for _, skipped := range result.Skipped {
			if len(progress.SkippedSamples) < 5 {
				progress.SkippedSamples = append(progress.SkippedSamples, fmt.Sprintf("%s@%s：%s", skipped.SubjectID, bucket.Key.Format(time.RFC3339), skipped.Reason))
			}
		}
	}
	if err := commit(); err != nil {
		return r.fail(ctx, job, now, err, false)
	}
	if progress.DoneBuckets > 0 {
		*moved = true
		r.clearFailures(job.JobID)
		if err := r.State.SetJobStatus(context.WithoutCancel(ctx), job.JobID, store.ResampleJobRunning, ""); err != nil {
			return err
		}
	}
	if !progress.NextBucket.Before(end) {
		return r.finish(ctx, job, task, now)
	}
	return nil
}

// effectiveEnd 把作业终点截到最近一根已收盘的桶，避免合成还在形成的桶。
func (r *JobRunner) effectiveEnd(task *Task, job store.ResampleJob, now time.Time) (time.Time, error) {
	latest, err := task.Clock.LatestClosed(now)
	if err != nil {
		return time.Time{}, err
	}
	if job.End.Before(latest.End) {
		return job.End, nil
	}
	return latest.End, nil
}

func (r *JobRunner) countBuckets(task *Task, start, end time.Time) (int, error) {
	if !end.After(start) {
		return 0, nil
	}
	buckets, err := task.Clock.Between(start, end, MaxJobBuckets+1)
	return len(buckets), err
}

// jobSubjects 返回作业要合成的标的：作业指定了标的就取它与源数据集标的的交集，否则取全部。
func (r *JobRunner) jobSubjects(ctx context.Context, task *Task, tagIDs []string, job store.ResampleJob) ([]string, error) {
	all, err := resolveSubjectIDs(ctx, r.Source, task.Spec.SpaceID, tagIDs)
	if err != nil || len(job.Subjects) == 0 {
		return all, err
	}
	wanted := make(map[string]struct{}, len(job.Subjects))
	for _, subject := range job.Subjects {
		wanted[subject] = struct{}{}
	}
	var out []string
	for _, subject := range all {
		if _, ok := wanted[subject]; ok {
			out = append(out, subject)
		}
	}
	return out, nil
}

// finish 冲刷作业的补写通知，然后标记成功（不等 View：读 View 的消费方按补写通知自己处理）。
func (r *JobRunner) finish(ctx context.Context, job store.ResampleJob, task *Task, now time.Time) error {
	if r.Flush != nil {
		if err := r.Flush(ctx); err != nil {
			return r.fail(ctx, job, now, fmt.Errorf("flush backfill notices: %w", err), false)
		}
	}
	r.clearFailures(job.JobID)
	return r.State.SetJobStatus(ctx, job.JobID, store.ResampleJobSucceeded, "")
}

// fail 记录一次失败。permanent（任务已删除、参数无效、范围超过上限）直接把作业标为失败；
// 其余错误保留作业与游标，退避后重试。
func (r *JobRunner) fail(ctx context.Context, job store.ResampleJob, now time.Time, cause error, permanent bool) error {
	if permanent {
		r.clearFailures(job.JobID)
		if err := r.State.SetJobStatus(ctx, job.JobID, store.ResampleJobFailed, trimError(cause)); err != nil {
			return errors.Join(cause, err)
		}
		return cause
	}
	if ctx.Err() != nil {
		return cause // 进程退出：不计失败，重启后从游标继续
	}
	if r.failures == nil {
		r.failures = map[string]int{}
	}
	r.failures[job.JobID]++
	count := r.failures[job.JobID]
	if err := r.State.PostponeJob(ctx, job.JobID, now.Add(jobBackoff(count)), trimError(cause)); err != nil {
		return errors.Join(cause, err)
	}
	if count >= attentionAfterFailures {
		if r.stuck == nil {
			r.stuck = map[string]string{}
		}
		r.stuck[job.JobID] = fmt.Sprintf("合成作业 %s（任务 %s）连续失败 %d 次：%s", job.JobID, job.TaskID, count, trimError(cause))
		r.reportStuck()
	}
	return cause
}

func (r *JobRunner) clearFailures(jobID string) {
	delete(r.failures, jobID)
	if _, ok := r.stuck[jobID]; ok {
		delete(r.stuck, jobID)
		r.reportStuck()
	}
}

// forgetEnded 清掉已经结束（例如被手工取消）的作业的失败记录。
func (r *JobRunner) forgetEnded(ctx context.Context) error {
	if len(r.failures) == 0 {
		return nil
	}
	open, err := r.State.OpenJobIDs(ctx)
	if err != nil {
		return err
	}
	for jobID := range r.failures {
		if !open[jobID] {
			r.clearFailures(jobID)
		}
	}
	return nil
}

func (r *JobRunner) reportStuck() {
	if r.Attention == nil {
		return
	}
	details := make([]string, 0, len(r.stuck))
	for _, detail := range r.stuck {
		details = append(details, detail)
	}
	sort.Strings(details)
	r.Attention.Set(jobAttentionSource, map[string][]string{attention.KindResampleJobStuck: details})
}

func trimError(err error) string {
	text := strings.TrimSpace(err.Error())
	if len(text) > 500 {
		return text[:500]
	}
	return text
}

// SubmitJobRequest 是提交历史合成作业的参数。
type SubmitJobRequest struct {
	SpaceID   string
	TaskID    string
	RequestID string
	Origin    string
	Subjects  []string
	Start     time.Time
	End       time.Time
	// NotBefore 是最早开始时间；为零表示立即。
	NotBefore time.Time
}

// ErrInvalidParam 表示提交历史合成作业的参数不合法（用于与数据库写入失败等内部错误区分）。
var ErrInvalidParam = errors.New("参数无效")

type invalidParamError struct{ msg string }

func (e invalidParamError) Error() string { return e.msg }
func (e invalidParamError) Unwrap() error { return ErrInvalidParam }

// SubmitJob 校验并提交历史合成作业：范围按 UTC 向外对齐到目标桶，最多 MaxJobBuckets 个桶。已存在同 request_id 的作业时原样返回。
func SubmitJob(ctx context.Context, state *store.ResampleStateRepository, task *Task, req SubmitJobRequest, newID func() string, now time.Time) (store.ResampleJob, bool, error) {
	if state == nil {
		return store.ResampleJob{}, false, errors.New("resample state repository is required")
	}
	if !req.End.After(req.Start) {
		return store.ResampleJob{}, false, invalidParamError{msg: "end must be after start"}
	}
	aligned, err := task.Clock.Between(req.Start, req.End, MaxJobBuckets+1)
	if err != nil {
		return store.ResampleJob{}, false, err
	}
	if len(aligned) == 0 {
		return store.ResampleJob{}, false, invalidParamError{msg: "the range contains no target bucket"}
	}
	if len(aligned) > MaxJobBuckets {
		return store.ResampleJob{}, false, invalidParamError{msg: fmt.Sprintf("the range covers more than %d target buckets", MaxJobBuckets)}
	}
	origin := req.Origin
	if origin == "" {
		origin = store.ResampleOriginManual
	}
	notBefore := req.NotBefore
	if notBefore.IsZero() {
		notBefore = now
	}
	return state.SubmitJob(ctx, store.ResampleJob{
		JobID: newID(), SpaceID: req.SpaceID, TaskID: req.TaskID, RequestID: req.RequestID, Origin: origin, Subjects: req.Subjects,
		Start: aligned[0].Start, End: aligned[len(aligned)-1].End, NotBefore: notBefore.UTC(), TotalBuckets: len(aligned),
	})
}
