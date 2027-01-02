package klinecheck

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"trpc.group/trpc-go/trpc-go/log"
)

// 暂停恢复后的追赶（设计 2.2）：对暂停区间 [since, 现在) 补采全部数据集。
// 追平的判定：区间内没有缺口（确认行情源缺失的周期已扣除，按「不可补」另外统计），并且没有未结束的恢复追赶（catchup）作业。
// 采集任务已删除的数据集不参与检查：时间线里它们停采之前的历史段仍在，缺口却没有任务可补，算进来会永远追不平。

// CatchupState 是一次追赶评估的结果。
type CatchupState struct {
	// Expected 是区间内应有的 K 线根数；Missing 是仍缺的根数；Unfillable 是确认行情源没有、不再补采的根数。
	Expected   int
	Missing    int
	Unfillable int
	// ActiveJobs 是未结束的恢复追赶（catchup）作业数（含这次新提交的）；不统计历史补齐、自动补采等其他来源的作业。
	ActiveJobs int
	// JobID 是这次评估新提交的作业（没有提交为空）。
	JobID string
	// Truncated 为真表示缺口太多，检查结果被截断，不能判定追平。
	Truncated bool
}

// CaughtUp 报告暂停区间是否已补齐。
func (s CatchupState) CaughtUp() bool {
	return s.Missing == 0 && s.ActiveJobs == 0 && !s.Truncated
}

// minCatchupWindow 是追赶子窗口因缺口过多或分块过多缩小时的时间下限（对应最小 K 线周期）。
const minCatchupWindow = time.Minute

// Catchup 评估空间在 [since, to) 内的补采进度：检查缺口，有缺口且没有未结束的追赶作业时提交一个 catchup 作业。
// to 是**固定的追赶目标**（恢复开始的时刻 T0）：目标跟着当前时间走的话，补采的速度赶不上缺口增长的速度
// （每个标的至少一个分块，一个作业要跑十几分钟，这期间又多出新的缺口），永远追不平；T0 之后的根由恢复阶段
// 照常运行的实时采集写入，漏掉的由自动补采的巡检兜底，不用追赶来管。
// to 为零表示取当前时间。整段 [since, to) 超过检查上限（MaxCheckPoints）或缺口数被截断时，
// 在本函数内用游标切分为不超限的子窗口依次检查，跳过已无缺口的子窗口，最终追平全区间。
func (b *Backfiller) Catchup(ctx context.Context, spaceID string, since, to time.Time) (CatchupState, error) {
	if b == nil || b.Checker == nil || b.Store == nil {
		return CatchupState{}, errors.New("backfiller is not initialized")
	}
	if to.IsZero() {
		to = b.now()
	}
	datasetFrom, effectiveSince, err := b.catchupDatasetStarts(ctx, spaceID, since)
	if err != nil {
		return CatchupState{}, fmt.Errorf("计算暂停区间有界回看起点：%w", err)
	}
	since = effectiveSince
	if !since.Before(to) {
		return CatchupState{}, nil
	}
	active, err := b.Store.ActiveJobs(ctx, spaceID)
	if err != nil {
		return CatchupState{}, err
	}
	// 只跟踪 catchup 来源的未结束作业：慢速历史补齐（seed）、收市重取（close_refetch）等不得阻塞系统恢复追赶。
	catchupActive := 0
	for _, job := range active {
		if job.Source == store.BackfillSourceCatchup {
			catchupActive++
		}
	}
	state := CatchupState{ActiveJobs: catchupActive}
	step := to.Sub(since)
	for cursor := since; cursor.Before(to); {
		if err := ctx.Err(); err != nil {
			return state, err
		}
		winEnd := cursor.Add(step)
		if winEnd.After(to) {
			winEnd = to
		}
		// 只有首段（起点为 since）需要 IncludeOpenBar：后续子窗口以精确的上一窗口终点衔接，不会漏也不会重算。
		includeOpen := cursor.Equal(since)
		result, actualEnd, err := b.checkCatchupWindow(ctx, spaceID, cursor, winEnd, includeOpen, datasetFrom)
		if err != nil {
			return state, fmt.Errorf("检查暂停区间的缺口：%w", err)
		}
		if actualEnd.Before(winEnd) {
			step = actualEnd.Sub(cursor)
		}
		state.Expected += result.Expected
		state.Missing += result.Missing
		state.Unfillable += result.Absent
		if result.Truncated {
			state.Truncated = true
		}
		if result.Missing == 0 && !result.Truncated {
			cursor = actualEnd
			continue
		}
		if catchupActive > 0 {
			return state, nil
		}
		jobID, checkedEnd, err := b.submitCatchupWindow(ctx, spaceID, cursor, actualEnd, includeOpen, datasetFrom, result)
		if err != nil {
			return state, fmt.Errorf("提交暂停区间的补采作业：%w", err)
		}
		if jobID != "" {
			state.JobID, state.ActiveJobs = jobID, 1
			return state, nil
		}
		cursor = checkedEnd
	}
	return state, nil
}

// catchupDatasetStarts 按空间内时间线非空且仍有采集任务的数据集 (dataset_id, frequency) 独立计算有界回看起点：
//   - 与 Checker.Check（会通过 extendEarliestSegments 将最早一段前移至检查起点，并按 hasTask 过滤未删任务）保持同一覆盖口径，
//     既避免“已停采但任务未删”的有界数据集漏掉回看裁剪，也避免首段晚于追赶目标才生效的数据集在被 Check 纳入时漏裁或漏补；
//   - 每个数据集仅查询一次 BackfillRoute 并直接复用其 plan.Market 计算回看起点，同时返回 DatasetFrom 回调按数据集独立抬高起点；
//   - 若全部参与追赶的数据集均为有界回看，同时将游标起点 since 推进到它们之中的最早可取起点，免去扫描全空的越界前缀窗口。
func (b *Backfiller) catchupDatasetStarts(ctx context.Context, spaceID string, since time.Time) (func(context.Context, string, string) (time.Time, bool), time.Time, error) {
	if b == nil || b.Seed.Lookback == nil || b.Routes == nil || b.Checker == nil || b.Checker.Timeline == nil {
		return nil, since, nil
	}
	timeline, err := b.loadTimeline(ctx, spaceID)
	if err != nil {
		return nil, since, err
	}
	if len(timeline) == 0 {
		return nil, since, nil
	}
	floors := make(map[string]time.Time)
	var minFloor time.Time
	allBounded := true
	hasCandidate := false
	for key, segments := range timeline {
		if len(segments) == 0 {
			continue
		}
		datasetID, frequencyName, _ := strings.Cut(key, "|")
		plan, exists, err := b.Routes.BackfillRoute(ctx, spaceID, datasetID, frequencyName)
		if err != nil {
			// 查询路由瞬时出错时不可跳过（否则无界数据集被漏掉会导致 allBounded 误判为真而跳掉历史缺口），留给下一轮重试。
			return nil, since, err
		}
		if !exists {
			continue
		}
		hasCandidate = true
		earliest, bounded := b.lookbackWindowStart(ctx, plan.Market, frequencyName, autoLookbackMargin)
		if !bounded {
			allBounded = false
			continue
		}
		floors[key] = earliest
		if since.Before(earliest) {
			log.WarnContextf(ctx, "collector catchup clamped beyond lookback space=%s dataset=%s skipped_from=%s clamped_to=%s",
				spaceID, key, since.UTC().Format(time.RFC3339), earliest.UTC().Format(time.RFC3339))
		}
		if minFloor.IsZero() || earliest.Before(minFloor) {
			minFloor = earliest
		}
	}
	var datasetFrom func(context.Context, string, string) (time.Time, bool)
	if len(floors) > 0 {
		datasetFrom = func(_ context.Context, datasetID, frequency string) (time.Time, bool) {
			floor, ok := floors[DatasetKey(datasetID, frequency)]
			return floor, ok
		}
	}
	if hasCandidate && allBounded && since.Before(minFloor) {
		since = minFloor
	}
	return datasetFrom, since, nil
}

// hasTask 报告数据集是否仍有采集任务（补采的来源、参数取当前任务，任务删除后不能补采）。
// 查询出错时原样返回错误，由调用方下一轮重试，不把查不到当成任务已删除。
func (b *Backfiller) hasTask(spaceID string) func(ctx context.Context, datasetID, frequency string) (bool, error) {
	return func(ctx context.Context, datasetID, frequency string) (bool, error) {
		if b.Routes == nil {
			return false, errors.New("backfill routes are not configured")
		}
		_, exists, err := b.Routes.BackfillRoute(ctx, spaceID, datasetID, frequency)
		return exists, err
	}
}

// checkCatchupWindow 检查子窗口 [from, to)；超过 MaxCheckPoints 或缺口被截断时二分缩小右端点，返回实际检查完成的右端点。
func (b *Backfiller) checkCatchupWindow(ctx context.Context, spaceID string, from, to time.Time, includeOpen bool, datasetFrom func(context.Context, string, string) (time.Time, bool)) (*Result, time.Time, error) {
	end := to
	for {
		result, err := b.Checker.Check(ctx, Request{SpaceID: spaceID, From: from, To: end, IncludeOpenBar: includeOpen, Include: b.hasTask(spaceID), DatasetFrom: datasetFrom, MaxGapBars: MaxChunkBars})
		if errors.Is(err, errTooManyChunks) {
			if span := end.Sub(from); span > time.Second {
				if next := from.Add(span / 2); next.After(from) {
					end = next
					continue
				}
			}
			return nil, end, err
		}
		if err != nil {
			return nil, end, err
		}
		if result.Truncated && end.Sub(from) > minCatchupWindow {
			half := end.Sub(from) / 2
			if half < minCatchupWindow {
				half = minCatchupWindow
			}
			end = from.Add(half)
			continue
		}
		return result, end, nil
	}
}

// submitCatchupWindow 为已检出缺口的子窗口 [from, to) 创建追赶补采作业；分块数超过 MaxChunksPerJob 时二分缩窗重查后提交。
// 返回新建作业 ID（若区间内缺口均无可补采任务则为空）以及本次实际覆盖的右端点。
func (b *Backfiller) submitCatchupWindow(ctx context.Context, spaceID string, from, to time.Time, includeOpen bool, datasetFrom func(context.Context, string, string) (time.Time, bool), result *Result) (string, time.Time, error) {
	end := to
	current := result
	for {
		req := JobRequest{SpaceID: spaceID, From: from, To: end, IncludeOpenBar: includeOpen}
		gaps, err := b.gapsWithTask(ctx, req, current.Gaps)
		if err != nil {
			return "", end, err
		}
		if len(gaps) == 0 {
			return "", end, nil
		}
		job := store.BackfillJob{SpaceID: spaceID, Source: store.BackfillSourceCatchup, Kind: store.BackfillKindGap, From: from, To: end}
		jobID, _, err := b.createJob(ctx, job, gaps, MaxChunksPerJob)
		if errors.Is(err, errTooManyChunks) && end.Sub(from) > minCatchupWindow {
			half := end.Sub(from) / 2
			if half < minCatchupWindow {
				half = minCatchupWindow
			}
			end = from.Add(half)
			var checkErr error
			current, end, checkErr = b.checkCatchupWindow(ctx, spaceID, from, end, includeOpen, datasetFrom)
			if checkErr != nil {
				return "", end, checkErr
			}
			continue
		}
		if err != nil {
			return "", end, err
		}
		return jobID, end, nil
	}
}

// Quiesce 等待已认领、正在执行的补采分块结束（暂停之后不再认领新的分块）。
func (b *Backfiller) Quiesce(ctx context.Context) error {
	if err := b.workers.WaitContext(ctx); err != nil {
		return fmt.Errorf("补采分块仍在执行：%w", err)
	}
	return nil
}
