package resample

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/rs/xid"
)

// 合成目标跟随源数据集的历史补齐：补齐进行中忽略它逐块写入产生的补采事件，等源的放行段补完提交一个放行段作业、
// 全部补完（或放弃、手动放行）再提交一个全量作业。作业靠确定性的请求号幂等（也不参与合并与过期清理）：
//
//	seed-release:<补齐数据集>:<补齐开始时刻>        放行段
//	seed:<补齐数据集>:<补齐开始时刻>:<序号>        全量（超过单作业上限时按桶数切分，序号 0 最后提交，它在即提交齐全）
//
// 逐级合成（源是另一个合成任务的目标）时，上游的放行段作业结束视为源已放行，上游的全量作业结束视为源已补完。

// TargetState 是合成目标对下游的状态。
type TargetState int

const (
	// TargetWaiting 还在补历史，下游不生效。
	TargetWaiting TargetState = iota
	// TargetReleased 放行段已经合成完，更早的部分还在补。一旦到这个状态就不会退回 TargetWaiting。
	TargetReleased
	// TargetComplete 全量合成完（或源被手动放行、放弃），不再算补齐中。
	TargetComplete
)

// TargetSeed 是一个合成任务跟随源补齐的进度。
type TargetSeed struct {
	Task      domain.CollectionTask
	SourceID  string
	Frequency string
	State     TargetState
	// Root 是链条最上游的历史补齐记录。
	Root store.HistorySeed
	// SourceReleased、SourceComplete 表示直接源的放行段、全量数据是否已经就绪，决定能提交哪个作业。
	SourceReleased bool
	SourceComplete bool
	// ReleasedBars 是 TargetReleased 时每个标的可用的目标根数（按周期比从源折算）。
	ReleasedBars int
	// 放行段作业与全量作业的桶数进度。
	ReleaseDone, ReleaseTotal int
	Done, Total               int
}

type seedNode struct{ space, dataset, freq string }

type seedStage struct {
	root               store.HistorySeed
	released, complete bool
	bars               int
}

func seedJobKey(root store.HistorySeed) string {
	return fmt.Sprintf("%s:%d", root.DatasetID, root.StartedAt.UnixMilli())
}

func releaseRequestID(root store.HistorySeed) string {
	return store.ResampleSeedReleasePrefix + seedJobKey(root)
}

func fullRequestID(root store.HistorySeed, idx int) string {
	return fmt.Sprintf("%s%s:%d", store.ResampleSeedPrefix, seedJobKey(root), idx)
}

// TargetSeeds 按补齐记录与合成作业推导每个合成任务（源链条上有补齐记录的）的状态，上游在前。
// releasedBars 是源数据集放行时每个标的的根数；jobs 是请求号以 seed 开头的合成作业。
func TargetSeeds(tasks []domain.CollectionTask, seeds []store.HistorySeed, jobs []store.ResampleJob, releasedBars int) []TargetSeed {
	stages := map[seedNode]seedStage{}
	for _, seed := range seeds {
		complete := !seed.Active()
		stages[seedNode{seed.SpaceID, seed.DatasetID, seed.Frequency}] = seedStage{
			root: seed, complete: complete, released: complete || (seed.Staged() && seed.ReleasedAt != nil), bars: releasedBars,
		}
	}
	byTask := map[string][]store.ResampleJob{}
	for _, job := range jobs {
		key := job.SpaceID + "\x00" + job.TaskID
		byTask[key] = append(byTask[key], job)
	}
	var out []TargetSeed
	done := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, task := range tasks {
			id := task.SpaceID + "\x00" + task.TaskID
			if done[id] || task.ResultDatasetID == "" {
				continue
			}
			params, err := domain.ParseCollectParams(task.CollectParams, task.DataType)
			if err != nil {
				continue
			}
			source, ok := stages[seedNode{task.SpaceID, params.SourceDatasetID, params.SourceFrequency}]
			if !ok {
				continue
			}
			done[id], changed = true, true
			item := TargetSeed{
				Task: task, SourceID: params.SourceDatasetID, Frequency: params.TargetFrequency, Root: source.root,
				SourceReleased: source.released, SourceComplete: source.complete,
				ReleasedBars: targetBars(source.bars, params.SourceFrequency, params.TargetFrequency),
			}
			releaseDone, fullDone := item.collectJobs(byTask[id])
			// 源没有可补的历史时不会有作业可提交（提交了也是空区间），目标直接算完成，否则下游永远在等。
			if source.root.Status == store.SeedDone && !source.root.TargetFrom.Before(source.root.EffectiveFrom) {
				releaseDone, fullDone = true, true
			}
			switch {
			case source.root.Status == store.SeedSkipped || source.root.Status == store.SeedFailed || fullDone:
				item.State = TargetComplete
			case releaseDone:
				item.State = TargetReleased
			}
			stages[seedNode{task.SpaceID, task.ResultDatasetID, params.TargetFrequency}] = seedStage{
				root: source.root, released: releaseDone || fullDone, complete: fullDone, bars: item.ReleasedBars,
			}
			out = append(out, item)
		}
	}
	return out
}

// collectJobs 汇总任务属于这次补齐的两类作业，返回放行段作业、全量作业是否已经结束（失败、取消也算结束，不一直挡着下游）。
func (t *TargetSeed) collectJobs(jobs []store.ResampleJob) (releaseDone, fullDone bool) {
	release := releaseRequestID(t.Root)
	fullPrefix := store.ResampleSeedPrefix + seedJobKey(t.Root) + ":"
	first := fullRequestID(t.Root, 0)
	submitted, unfinished := false, false
	for _, job := range jobs {
		switch {
		case job.RequestID == release:
			releaseDone = job.Finished()
			t.ReleaseDone, t.ReleaseTotal = job.DoneBuckets, job.TotalBuckets
		case strings.HasPrefix(job.RequestID, fullPrefix):
			submitted = submitted || job.RequestID == first
			unfinished = unfinished || !job.Finished()
			t.Done, t.Total = t.Done+job.DoneBuckets, t.Total+job.TotalBuckets
		}
	}
	return releaseDone, submitted && !unfinished
}

func targetBars(sourceBars int, sourceFrequency, targetFrequency string) int {
	source, sourceErr := marketdata.ParseFrequency(sourceFrequency)
	target, targetErr := marketdata.ParseFrequency(targetFrequency)
	if sourceErr != nil || targetErr != nil || source.Duration() <= 0 || target.Duration() <= 0 {
		return 0
	}
	return int(int64(sourceBars) * int64(source.Duration()) / int64(target.Duration()))
}

// SeedRecords 读历史补齐记录。
type SeedRecords interface {
	HistorySeeds(ctx context.Context, spaceID string, onlyActive bool) ([]store.HistorySeed, error)
}

// SeedSubmitter 在合成定时器里为就绪的合成任务提交跟随补齐的作业。
type SeedSubmitter struct {
	Tasks  *store.TaskRepository
	Source subjectSource
	State  *store.ResampleStateRepository
	Seeds  SeedRecords
	// SettleAfter 是全量作业最早开始时间相对提交时刻的推迟量（同补采事件触发的作业）。
	SettleAfter time.Duration
	NewID       func() string
}

// Tick 提交缺少的放行段作业与全量作业。一个任务失败不影响其他任务。
func (s *SeedSubmitter) Tick(ctx context.Context, now time.Time) error {
	tasks, err := s.Tasks.ListEnabledResample(ctx)
	if err != nil || len(tasks) == 0 {
		return err
	}
	seeds, err := s.Seeds.HistorySeeds(ctx, "", false)
	if err != nil || len(seeds) == 0 {
		return err
	}
	jobs, err := s.State.SeedJobs(ctx)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for _, job := range jobs {
		existing[job.SpaceID+"\x00"+job.TaskID+"\x00"+job.RequestID] = true
	}
	var errs []error
	for _, target := range TargetSeeds(tasks, seeds, jobs, 0) {
		if target.Task.PrepareState != domain.PrepareStateReady {
			continue
		}
		submitted := func(requestID string) bool {
			return existing[target.Task.SpaceID+"\x00"+target.Task.TaskID+"\x00"+requestID]
		}
		root := target.Root
		var err error
		switch {
		case target.SourceComplete:
			if !submitted(fullRequestID(root, 0)) {
				// 终点取提交时刻：补齐结束后才新建或才就绪的任务，中间这段没有别的路径会补。
				err = s.submit(ctx, target, now, root.TargetFrom, now, now.Add(s.SettleAfter), func(idx int) string { return fullRequestID(root, idx) })
			}
		case target.SourceReleased && root.ReleasedAt != nil:
			// 放行段的分块都已写完，不需要静置。
			if !submitted(releaseRequestID(root)) {
				err = s.submit(ctx, target, now, root.ReleaseFrom, now, now, func(int) string { return releaseRequestID(root) })
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("task %s: %w", target.Task.TaskID, err))
		}
	}
	return errors.Join(errs...)
}

// submit 提交 [from, to) 的全部标的作业；from 不早于源数据集的保留期。
func (s *SeedSubmitter) submit(ctx context.Context, target TargetSeed, now, from, to, notBefore time.Time, requestID func(int) string) error {
	info, err := s.Source.GetDataset(ctx, target.Task.SpaceID, target.SourceID)
	if err != nil {
		return fmt.Errorf("get source dataset: %w", err)
	}
	task, err := NewTaskForSource(target.Task, info)
	if err != nil {
		return err
	}
	if window, ok := info.RetentionWindow(); ok && from.Before(to.Add(-window)) {
		from = to.Add(-window)
	}
	if !to.After(from) {
		return nil
	}
	newID := s.NewID
	if newID == nil {
		newID = func() string { return "rsj-" + xid.New().String() }
	}
	parts, err := splitBuckets(task, from, to)
	if err != nil {
		return err
	}
	// 倒序提交：序号 0 最后落库，它存在就说明各段都提交了。
	for idx := len(parts) - 1; idx >= 0; idx-- {
		if _, _, err := s.State.SubmitJob(ctx, store.ResampleJob{
			JobID: newID(), SpaceID: task.Spec.SpaceID, TaskID: task.Spec.TaskID, RequestID: requestID(idx), Origin: store.ResampleOriginSourceBackfill,
			Start: parts[idx].start, End: parts[idx].end, NotBefore: notBefore.UTC(), TotalBuckets: parts[idx].buckets, NoMerge: true,
		}); err != nil {
			return err
		}
	}
	return nil
}

type jobPart struct {
	start, end time.Time
	buckets    int
}

// splitBuckets 把 [from, to) 按目标桶对齐，超过单作业上限时切成多段；没有桶时返回空。
func splitBuckets(task *Task, from, to time.Time) ([]jobPart, error) {
	var parts []jobPart
	for cursor := from; cursor.Before(to); {
		buckets, err := task.Clock.Between(cursor, to, MaxJobBuckets)
		if err != nil {
			return nil, err
		}
		if len(buckets) == 0 {
			break
		}
		end := buckets[len(buckets)-1].End
		parts = append(parts, jobPart{start: buckets[0].Start, end: end, buckets: len(buckets)})
		if !end.After(cursor) {
			break
		}
		cursor = end
	}
	return parts, nil
}
