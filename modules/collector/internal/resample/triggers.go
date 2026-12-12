package resample

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/rs/xid"
	"trpc.group/trpc-go/trpc-go/log"
)

// TaskIndex 按（空间、源数据集、源频率）找出就绪的合成任务；任务清单按 TTL 缓存，任务变化最多延迟一个 TTL 生效。
type TaskIndex struct {
	Tasks  *store.TaskRepository
	Source subjectSource
	TTL    time.Duration

	mu      sync.Mutex
	cached  map[string]cachedTasks
	nowFunc func() time.Time
}

type cachedTasks struct {
	at    time.Time
	tasks []*Task
}

func (i *TaskIndex) now() time.Time {
	if i.nowFunc != nil {
		return i.nowFunc()
	}
	return time.Now()
}

// Match 返回源数据集与源频率匹配的任务。
func (i *TaskIndex) Match(ctx context.Context, spaceID, datasetID, frequency string) ([]*Task, error) {
	tasks, err := i.space(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	var out []*Task
	for _, task := range tasks {
		if task.Spec.SourceDatasetID == datasetID && task.Source.Storage == frequency {
			out = append(out, task)
		}
	}
	return out, nil
}

func (i *TaskIndex) space(ctx context.Context, spaceID string) ([]*Task, error) {
	ttl := i.TTL
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if entry, ok := i.cached[spaceID]; ok && i.now().Sub(entry.at) < ttl {
		return entry.tasks, nil
	}
	collections, err := i.Tasks.ListEnabled(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	var tasks []*Task
	for _, collection := range collections {
		if !strings.EqualFold(collection.DataType, "kline_resample") || collection.PrepareState != domain.PrepareStateReady {
			continue
		}
		if i.Source == nil {
			return nil, fmt.Errorf("resample task index source is required")
		}
		params, parseErr := domain.ParseCollectParams(collection.CollectParams, collection.DataType)
		if parseErr != nil {
			log.WarnContextf(ctx, "[Collector] resample task %s has invalid params, skipped: %v", collection.TaskID, parseErr)
			continue
		}
		sourceInfo, sourceErr := i.Source.GetDataset(ctx, collection.SpaceID, params.SourceDatasetID)
		if sourceErr != nil {
			// 一个任务的源数据集读不到（例如已删但任务仍启用）只跳过它自己，不能让同空间其余合成任务的事件一起失败；
			// 临时读取失败的任务在缓存过期（一个 TTL）后重新加载，期间由每分钟兜底覆盖。
			log.WarnContextf(ctx, "[Collector] resample task %s source dataset %s/%s is unavailable, skipped: %v", collection.TaskID, collection.SpaceID, params.SourceDatasetID, sourceErr)
			continue
		}
		task, err := NewTaskForSource(collection, sourceInfo)
		if err != nil {
			log.WarnContextf(ctx, "[Collector] resample task %s is invalid, skipped: %v", collection.TaskID, err)
			continue
		}
		tasks = append(tasks, task)
	}
	if i.cached == nil {
		i.cached = map[string]cachedTasks{}
	}
	i.cached[spaceID] = cachedTasks{at: i.now(), tasks: tasks}
	return tasks, nil
}

// BackfillTargets 返回源数据集与源频率匹配的全部启用合成任务，供补采完成事件使用：事件只投递一次有效，
// 漏掉的任务没有兜底能补回整段历史，所以不走缓存、也不要求任务已就绪（作业会原地等任务就绪）。
// 源数据集不存在的任务跳过；读取任务或数据集的临时错误返回给调用方，等事件重投。
func (i *TaskIndex) BackfillTargets(ctx context.Context, spaceID, datasetID, frequency string) ([]*Task, error) {
	collections, err := i.Tasks.ListEnabled(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	var out []*Task
	var errs []error
	for _, collection := range collections {
		if !strings.EqualFold(collection.DataType, "kline_resample") {
			continue
		}
		params, err := domain.ParseCollectParams(collection.CollectParams, collection.DataType)
		if err != nil {
			log.WarnContextf(ctx, "[Collector] resample task %s has invalid params, skipped: %v", collection.TaskID, err)
			continue
		}
		if params.SourceDatasetID != datasetID {
			continue
		}
		if i.Source == nil {
			return nil, fmt.Errorf("resample task index source is required")
		}
		sourceInfo, err := i.Source.GetDataset(ctx, collection.SpaceID, params.SourceDatasetID)
		if errors.Is(err, storagesource.ErrNotFound) {
			log.WarnContextf(ctx, "[Collector] resample task %s source dataset %s/%s does not exist, backfill ignored: %v", collection.TaskID, collection.SpaceID, params.SourceDatasetID, err)
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("task %s: get source dataset: %w", collection.TaskID, err))
			continue
		}
		task, err := NewTaskForSource(collection, sourceInfo)
		if err != nil {
			log.WarnContextf(ctx, "[Collector] resample task %s is invalid, skipped: %v", collection.TaskID, err)
			continue
		}
		if task.Source.Storage == frequency {
			out = append(out, task)
		}
	}
	// 有任务读不到时整个事件重投；已提交过的任务按 request_id 幂等。
	return out, errors.Join(errs...)
}

// PeriodTrigger 处理源数据集的 DatasetPeriodCompleted：收到桶内最后一个源周期的完成事件，就对该桶按数据集批量合成，
// 并上报目标数据集这一期的完成标记（全集与失败名单取自源的完成事件）。
// 传输层（JetStream 解码、确认与重试）在 eventconsumer 子包里，这里只做领域判断；返回错误表示需要重试。
type PeriodTrigger struct {
	Index   *TaskIndex
	Engine  *Engine
	Metrics *Metrics
}

// OnPeriod 处理一个源周期完成事件。
func (t *PeriodTrigger) OnPeriod(ctx context.Context, spaceID string, payload *eventpb.DatasetPeriodCompleted) error {
	if t.Metrics != nil {
		t.Metrics.Events.Inc()
	}
	tasks, err := t.Index.Match(ctx, spaceID, payload.GetDatasetId(), payload.GetFrequency())
	if err != nil {
		return err
	}
	period := time.Unix(payload.GetPeriodTime(), 0).UTC()
	var errs []error
	for _, task := range tasks {
		bucket, ok, err := task.Clock.BucketAt(period)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// 只有桶内最后一个源周期收盘时，桶才收盘；其余源周期的事件不触发。
		if !ok || !bucket.End.Equal(period.Add(task.Source.Duration)) {
			continue
		}
		if _, err := t.Engine.CompleteBucket(ctx, task, bucket, payload.GetUniverseSubjectIds(), payload.GetFailedSubjects()); err != nil {
			errs = append(errs, fmt.Errorf("task %s: %w", task.Spec.TaskID, err))
		}
	}
	return errors.Join(errs...)
}

// BackfillTrigger 处理 event.collector.kline.backfilled：源数据被补写后，对依赖它的合成任务提交历史合成作业。
type BackfillTrigger struct {
	Index *TaskIndex
	State *store.ResampleStateRepository
	// SettleAfter 是作业最早开始时间相对事件确认时刻的推迟量（2×单次执行硬超时），
	// 保证补采写入之前读过旧源数据的执行都已写完或放弃，不会用旧结果盖掉新结果。
	SettleAfter time.Duration
	NewID       func() string
	Now         func() time.Time
	// Seeds 非空时，数据集还在补历史期间忽略补齐分块的事件：补完后由 SeedSubmitter 整段合成一次。
	Seeds interface {
		HistorySeedOf(ctx context.Context, spaceID, datasetID, frequency string) (store.HistorySeed, bool, error)
	}
}

// OnBackfilled 处理一个补采完成事件；0 桶区间直接忽略返回 nil，超过 MaxJobBuckets 时按桶数切分为多作业，
// 使用确定性 request_id（eventID + "#" + idx），重复投递不会重复建作业。
func (t *BackfillTrigger) OnBackfilled(ctx context.Context, spaceID, eventID string, payload *eventpb.CollectorKlineBackfilled) error {
	start := time.Unix(payload.GetStart(), 0).UTC()
	end := time.Unix(payload.GetEnd(), 0).UTC()
	if !end.After(start) {
		return nil
	}
	if t.Seeds != nil && payload.GetOrigin() == store.BackfillSourceSeed {
		seed, found, err := t.Seeds.HistorySeedOf(ctx, spaceID, payload.GetDatasetId(), payload.GetFrequency())
		if err != nil {
			return err
		}
		// 补齐进行中、以及正常结束前确认的分块都由整段的合成作业处理；手动放行后仍在途的分块、
		// 结束之后才确认的分块（事后重试）照常处理。
		finishedBefore := seed.Status == store.SeedDone && seed.FinishedAt != nil &&
			payload.GetConfirmedAt() > 0 && payload.GetConfirmedAt() <= seed.FinishedAt.UnixMilli()
		if found && (seed.Active() || finishedBefore) {
			return nil
		}
	}
	tasks, matchErr := t.Index.BackfillTargets(ctx, spaceID, payload.GetDatasetId(), payload.GetFrequency())
	now := time.Now().UTC()
	if t.Now != nil {
		now = t.Now().UTC()
	}
	newID := t.NewID
	if newID == nil {
		newID = func() string { return "rsj-" + xid.New().String() }
	}
	var notBefore time.Time
	if confirmedAt := payload.GetConfirmedAt(); confirmedAt > 0 {
		notBefore = time.UnixMilli(confirmedAt).UTC().Add(t.SettleAfter)
	}
	errs := []error{matchErr}
	for _, task := range tasks {
		if err := t.submitTask(ctx, task, eventID, payload.GetSubjectIds(), start, end, notBefore, newID, now); err != nil {
			errs = append(errs, fmt.Errorf("task %s: %w", task.Spec.TaskID, err))
		}
	}
	return errors.Join(errs...)
}

func (t *BackfillTrigger) submitTask(ctx context.Context, task *Task, eventID string, subjects []string, start, end, notBefore time.Time, newID func() string, now time.Time) error {
	if t.State == nil {
		return errors.New("resample state repository is required")
	}
	if notBefore.IsZero() {
		notBefore = now.Add(t.SettleAfter)
	}
	count := func(from, to time.Time) (int, error) {
		span, err := task.Clock.Between(from, to, MaxJobBuckets+1)
		return len(span), err
	}
	effectiveEnd := end
	if delta := task.Spec.ShiftDelta(); delta > 0 {
		// 平移窗口列（如 funding_rate）的源行会落入更晚一桶的 [start - Δ, end - Δ)，
		// 源在 [start, end) 补写时需将受影响目标桶查询区间扩为 [start, end + Δ)。
		effectiveEnd = end.Add(delta)
	}
	buckets, err := task.Clock.Between(start, effectiveEnd, MaxJobBuckets+1)
	if err != nil {
		return err
	}
	if len(buckets) == 0 {
		return nil
	}
	if len(buckets) <= MaxJobBuckets {
		_, _, err := t.State.SubmitJob(ctx, store.ResampleJob{
			JobID: newID(), SpaceID: task.Spec.SpaceID, TaskID: task.Spec.TaskID, RequestID: eventID, Origin: store.ResampleOriginSourceBackfill,
			Subjects: subjects, Start: buckets[0].Start, End: buckets[len(buckets)-1].End, NotBefore: notBefore.UTC(), TotalBuckets: len(buckets), CountBuckets: count,
		})
		return err
	}
	cursor := start
	for idx := 0; cursor.Before(effectiveEnd); idx++ {
		var chunk []barclock.Bucket
		if idx == 0 {
			chunk = buckets[:MaxJobBuckets]
		} else {
			chunk, err = task.Clock.Between(cursor, effectiveEnd, MaxJobBuckets)
			if err != nil {
				return err
			}
			if len(chunk) == 0 {
				break
			}
		}
		chunkStart, chunkEnd := chunk[0].Start, chunk[len(chunk)-1].End
		if _, _, err := t.State.SubmitJob(ctx, store.ResampleJob{
			JobID: newID(), SpaceID: task.Spec.SpaceID, TaskID: task.Spec.TaskID, RequestID: fmt.Sprintf("%s#%d", eventID, idx), Origin: store.ResampleOriginSourceBackfill,
			Subjects: subjects, Start: chunkStart, End: chunkEnd, NotBefore: notBefore.UTC(), TotalBuckets: len(chunk), NoMerge: true,
		}); err != nil {
			return err
		}
		if !chunkEnd.After(cursor) {
			break
		}
		cursor = chunkEnd
	}
	return nil
}
