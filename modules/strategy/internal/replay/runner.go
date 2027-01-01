package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/trigger"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/buildinfo"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/sim"
	"github.com/mooyang-code/moox/packages/tracecontext"
)

const (
	defaultChunkBars     = sim.DefaultChunkBars
	defaultLiquidateBars = sim.DefaultLiquidateBars
	pollInterval         = 30 * time.Second
	// finishRetryDelay 是终态写入遇到临时错误（锁、只读、磁盘）后的初始重试间隔，逐次翻倍，上限是初始间隔的 finishDelayCap 倍。
	finishRetryDelay = 2 * time.Second
	finishDelayCap   = 8
)

var errCancelled = errors.New("回放已取消")

// evaluateBarFn 可选单期求值测试钩子；默认为 nil，由 sim.Run / sim.RunPool 走稠密会话复用快路径。
var evaluateBarFn sim.EvaluateBarFunc

// Runner 是进程内单工作协程的回放执行器：同一时刻只跑一个回放，pending 任务排队。
type Runner struct {
	Store  *store.Store
	Client upstream.Client
	// Engine 是“因子现算”来源调用因子引擎 EngineControl 的客户端；为空时这种来源的回放失败。
	Engine                    upstream.EngineClient
	ChunkBars                 int
	MissingPriceLiquidateBars int
	MaxBars                   int
	InitialEquity             float64
	Now                       func() time.Time
	// Logf 写回放日志（生产用 log.InfoContextf）：ctx 是这个回放的上下文，日志带它的链路号。
	Logf func(ctx context.Context, format string, args ...any)
	// FinishRetryDelay 是终态写入失败后的初始重试间隔；零值取默认值。
	FinishRetryDelay time.Duration

	once sync.Once
	wake chan struct{}
}

func (r *Runner) init() {
	r.once.Do(func() { r.wake = make(chan struct{}, 1) })
}

// Wake 通知执行循环有新任务（不阻塞）。
func (r *Runner) Wake() {
	if r == nil {
		return
	}
	r.init()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run 循环认领并执行 pending 回放，直到 ctx 结束。进程退出时运行中的任务保持 running，下次启动标记为 failed(interrupted)。
func (r *Runner) Run(ctx context.Context) {
	if r == nil || r.Store == nil {
		return
	}
	r.init()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		r.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		case <-ticker.C:
		}
	}
}

// drain 依次执行全部 pending 回放：一个回放是一轮，各有一个链路号。
func (r *Runner) drain(ctx context.Context) {
	for ctx.Err() == nil {
		jobCtx := tracecontext.Start(ctx, "")
		job, found, err := r.Store.ClaimNextReplay(jobCtx, r.now())
		if err != nil {
			r.logf(jobCtx, "认领回放失败：%v", err)
			return
		}
		if !found {
			return
		}
		r.Execute(jobCtx, job)
	}
}

// Execute 执行一个已认领（running）的回放并写入终态。回放与实时求值在同一进程，任何 panic 都在这里收住，
// 记为 failed，不能拖垮实时求值。
func (r *Runner) Execute(ctx context.Context, job store.Replay) {
	defer func() {
		if recovered := recover(); recovered != nil {
			r.logf(ctx, "回放 %s 执行异常：%v", job.ReplayID, recovered)
			panicEvidence, _ := json.Marshal(sim.Metrics{
				CalendarVersion: period.CalendarDataVersion(job.Calendar),
				ProgramVersion:  buildinfo.Current(),
			})
			if err := r.finish(ctx, job.ReplayID, store.ReplayFailed, panicEvidence, "回放执行异常，请查看策略模块日志"); err != nil && !errors.Is(err, store.ErrNotFound) {
				r.logf(ctx, "写入回放 %s 的终态失败：%v", job.ReplayID, err)
			}
		}
	}()
	metrics, err := r.replay(ctx, job)
	if ctx.Err() != nil {
		return
	}
	metrics.CalendarVersion = period.CalendarDataVersion(job.Calendar)
	metrics.ProgramVersion = buildinfo.Current()
	raw, marshalErr := json.Marshal(metrics)
	if marshalErr != nil {
		r.logf(ctx, "回放 %s 的指标无法编码：%v", job.ReplayID, marshalErr)
		raw = []byte(`{}`)
	}
	if errors.Is(err, errCancelled) {
		r.logf(ctx, "回放 %s 已取消", job.ReplayID)
		if metrics.Bars > 0 {
			if recordErr := r.recordCancelledMetrics(ctx, job.ReplayID, raw); recordErr != nil {
				r.logf(ctx, "写入回放 %s 取消前的指标失败：%v", job.ReplayID, recordErr)
			}
		}
		return
	}
	status, message := store.ReplaySucceeded, ""
	if err != nil {
		// 记录里只保存不含服务地址、也不含数据库驱动英文原文的概述，原始错误写日志。
		friendly, _ := store.FriendlyMessage(err)
		if errors.Is(err, upstream.ErrViewNotFound) {
			friendly = fmt.Sprintf("View %s 已不存在，回放无法继续", strings.Join(replayDatasetIDs(job), "、"))
		}
		status, message = store.ReplayFailed, friendly
		r.logf(ctx, "回放 %s 失败：%v；原始错误：%v", job.ReplayID, err, upstream.RawCause(err))
	}
	finishErr := r.finish(ctx, job.ReplayID, status, raw, message)
	if errors.Is(finishErr, store.ErrNotFound) {
		// 结束前任务已被取消（取消落在最后一次状态检查之后，或取消后读取又失败）：保留已算出的部分指标。
		if current, err := r.Store.ReplayStatus(ctx, job.ReplayID); err == nil && current == store.ReplayCancelled && metrics.Bars > 0 {
			if recordErr := r.recordCancelledMetrics(ctx, job.ReplayID, raw); recordErr != nil {
				r.logf(ctx, "写入回放 %s 取消前的指标失败：%v", job.ReplayID, recordErr)
			}
		}
		return
	}
	if finishErr != nil {
		r.logf(ctx, "写入回放 %s 的终态失败：%v", job.ReplayID, finishErr)
	}
}

// finish 写入回放终态。临时写入错误按退避一直重试，直到成功、任务被取消（ErrNotFound）、遇到永久错误或进程退出（ctx 结束）。
func (r *Runner) finish(ctx context.Context, replayID, status string, metricsJSON json.RawMessage, errText string) error {
	return r.retryWrite(ctx, replayID, "终态", func() error {
		return r.Store.FinishReplay(ctx, replayID, status, metricsJSON, errText, r.now())
	})
}

// recordCancelledMetrics 为已取消的回放写入截至取消时的部分指标，重试规则与 finish 相同。
func (r *Runner) recordCancelledMetrics(ctx context.Context, replayID string, metricsJSON json.RawMessage) error {
	return r.retryWrite(ctx, replayID, "取消前的指标", func() error {
		return r.Store.RecordCancelledReplayMetrics(ctx, replayID, metricsJSON, r.now())
	})
}

// retryWrite 反复执行 write，遇到临时错误按退避重试（间隔逐次翻倍，上限为初始间隔的 finishDelayCap 倍），直到成功、
// ErrNotFound、永久错误或 ctx 结束。
func (r *Runner) retryWrite(ctx context.Context, replayID, what string, write func() error) error {
	initial := r.FinishRetryDelay
	if initial <= 0 {
		initial = finishRetryDelay
	}
	delay := initial
	for attempt := 1; ; attempt++ {
		err := write()
		if err == nil || errors.Is(err, store.ErrNotFound) || store.IsPermanentWriteError(err) {
			return err
		}
		r.logf(ctx, "写入回放 %s 的%s失败（第 %d 次），稍后重试：%v", replayID, what, attempt, err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		if delay < initial*finishDelayCap {
			delay *= 2
		}
	}
}

// replayTaskIDs 返回回放读取的因子任务（市场 → 任务）。
func replayTaskIDs(job store.Replay) map[string]string {
	tasks := make(map[string]string, len(job.Tasks))
	for market, task := range job.Tasks {
		tasks[market] = task.FactorTaskID
	}
	return tasks
}

// replayDatasetIDs 返回回放读取的结果 View（按任务键先后）。
func replayDatasetIDs(job store.Replay) []string {
	ids := make([]string, 0, len(job.Tasks))
	for _, key := range []string{dsl.MarketSpot, dsl.MarketSwap, dsl.MarketEquity} {
		if task, ok := job.Tasks[key]; ok {
			ids = append(ids, task.DatasetID)
		}
	}
	return ids
}

// checkFundingColumn 确认永续的 View 有资金费列（column 为空时不检查）。
func checkFundingColumn(views map[string]upstream.ViewInfo, column string) error {
	if column == "" {
		return nil
	}
	view, ok := views[dsl.MarketSwap]
	if !ok {
		return fmt.Errorf("没有绑定永续的 View，资金费列 %s 不起作用", column)
	}
	for _, item := range view.Columns {
		if item.Name == column {
			return nil
		}
	}
	return fmt.Errorf("永续的 View %s 没有资金费列 %s", view.DatasetID, column)
}

func viewHasColumn(view upstream.ViewInfo, name string) bool {
	for _, column := range view.Columns {
		if column.Name == name {
			return true
		}
	}
	return false
}

func viewsHaveColumn(views map[string]upstream.ViewInfo, markets []string, name string) bool {
	for _, market := range markets {
		if viewHasColumn(views[market], name) {
			return true
		}
	}
	return false
}

// loadMarketViews 读取绑定的每个市场的结果 View（要有 close 列，next_open 模式另要求 open 列）与数据集的全部标的绑定（含已停用，回放中都视为活跃）。
func loadMarketViews(ctx context.Context, client upstream.Client, spaceID string, resolved input.Resolved, fillMode string) (map[string]upstream.ViewInfo, map[string][]frame.Subject, error) {
	markets := resolved.Markets()
	views := make(map[string]upstream.ViewInfo, len(markets))
	subjects := make(map[string][]frame.Subject, len(markets))
	for _, market := range markets {
		task := resolved.TaskOf(market)
		view, err := client.GetView(ctx, spaceID, task.DatasetID)
		if err != nil {
			return nil, nil, err
		}
		if !viewHasColumn(view, "close") {
			return nil, nil, fmt.Errorf("View %s 没有 close 列，无法估值", task.DatasetID)
		}
		if fillMode == store.ReplayFillNextOpen && !viewHasColumn(view, "open") {
			return nil, nil, fmt.Errorf("View %s 没有 open 列，无法按次根开盘价（next_open）回放", task.DatasetID)
		}
		bindings, err := client.ListDatasetSubjects(ctx, spaceID, view.DatasetID)
		if err != nil {
			return nil, nil, err
		}
		sort.Slice(bindings, func(i, j int) bool { return bindings[i].SubjectID < bindings[j].SubjectID })
		active := make([]frame.Subject, 0, len(bindings))
		for _, subject := range bindings {
			// 线上回放把全部绑定视为活跃且非停牌，避免当前实时停牌名单污染历史回放与策略池预热。
			subject.Active, subject.Suspended = true, false
			active = append(active, subject)
		}
		if len(active) == 0 {
			return nil, nil, fmt.Errorf("View %s 的数据集没有标的绑定", task.DatasetID)
		}
		views[market], subjects[market] = view, active
	}
	return views, subjects, nil
}

// loadMarketSubjects 读取绑定的每个市场的数据集全部标的绑定（含已停用，回放中都视为活跃且非停牌）。
func loadMarketSubjects(ctx context.Context, client upstream.Client, spaceID string, resolved input.Resolved) (map[string][]frame.Subject, error) {
	subjects := make(map[string][]frame.Subject, len(resolved.Markets()))
	for _, market := range resolved.Markets() {
		task := resolved.TaskOf(market)
		bindings, err := client.ListDatasetSubjects(ctx, spaceID, task.DatasetID)
		if err != nil {
			return nil, err
		}
		sort.Slice(bindings, func(i, j int) bool { return bindings[i].SubjectID < bindings[j].SubjectID })
		active := make([]frame.Subject, 0, len(bindings))
		for _, subject := range bindings {
			subject.Active, subject.Suspended = true, false
			active = append(active, subject)
		}
		if len(active) == 0 {
			return nil, fmt.Errorf("因子任务 %s 的结果数据集没有标的绑定", task.FactorTaskID)
		}
		subjects[market] = active
	}
	return subjects, nil
}

func (r *Runner) replay(ctx context.Context, job store.Replay) (sim.Metrics, error) {
	if r.Client == nil {
		return sim.Metrics{}, errors.New("Storage 与 Factor 依赖未配置，不能回放")
	}
	strategy, err := dsl.Parse([]byte(job.DSLYaml))
	if err != nil {
		return sim.Metrics{}, err
	}
	if strategy.IsPool() {
		return r.replayPool(ctx, job, strategy)
	}
	tasks := replayTaskIDs(job)
	resolved, program, err := input.ResolveTasks(ctx, r.Client, job.SpaceID, tasks, strategy)
	if err != nil {
		return sim.Metrics{}, err
	}
	if err := input.CheckResolvedMarkets(resolved, tasks); err != nil {
		return sim.Metrics{}, err
	}
	if drift := factorDrift(job.Factors, resolved.Factors); drift != "" {
		return sim.Metrics{}, fmt.Errorf("因子定义在排队期间发生变化（%s），请重新发起回放", drift)
	}
	compute := job.Input == store.ReplayInputCompute
	markets := resolved.Markets()
	abort := r.abortHook(job.ReplayID)
	end := job.EndTime
	var (
		views    map[string]upstream.ViewInfo
		subjects map[string][]frame.Subject
	)
	if compute {
		if subjects, err = loadMarketSubjects(ctx, r.Client, job.SpaceID, resolved); err != nil {
			return sim.Metrics{}, err
		}
	} else {
		if views, subjects, err = loadMarketViews(ctx, r.Client, job.SpaceID, resolved, job.FillMode); err != nil {
			return sim.Metrics{}, err
		}
		if err := checkFundingColumn(views, job.FundingColumn); err != nil {
			return sim.Metrics{}, err
		}
		if views, end, err = r.recheckWindow(ctx, job, resolved, program, views, job.StartTime, end, abort); err != nil {
			return sim.Metrics{}, err
		}
	}
	bars, err := period.ReplayBars(resolved.Calendar, resolved.Bar, job.StartTime, end, r.maxBars())
	if err != nil {
		return sim.Metrics{}, err
	}
	if len(bars) == 0 {
		return sim.Metrics{}, errors.New("回放区间内没有完整的 bar")
	}
	barSpec, err := frequency.ParseBar(resolved.Bar)
	if err != nil {
		return sim.Metrics{}, err
	}
	simMarkets := make([]sim.Market, 0, len(markets))
	for _, market := range markets {
		simMarkets = append(simMarkets, sim.Market{Market: market, Subjects: subjects[market]})
	}
	var (
		source sim.BarSource
		acc    *sim.Accumulator
	)
	chunk := r.chunkBars()
	hasAdjFactor := !compute && viewsHaveColumn(views, markets, "adj_factor")
	hasLimitPct := !compute && viewsHaveColumn(views, markets, "limit_pct")
	hasAmount := false
	if compute {
		for _, market := range markets {
			cols := ComputeColumns(program, job.FundingColumn, job.FillMode, market)
			if slices.Contains(cols, "amount") || slices.Contains(cols, "quote_volume") {
				hasAmount = true
				break
			}
		}
	} else {
		hasAmount = viewsHaveColumn(views, markets, "amount") || viewsHaveColumn(views, markets, "quote_volume")
	}
	if compute {
		computeInput, err := r.newComputeSource(ctx, job, resolved, program, simMarkets, bars, abort)
		if err != nil {
			return sim.Metrics{}, err
		}
		source, bars, chunk = computeInput, computeInput.bars, computeInput.stepPeriods
		acc = r.newAccumulator(resolved, barSpec.Base.NominalDuration(), job, end, bars, hasAdjFactor)
		acc.SetNote(noteCompute, computeInput.note)
	} else {
		acc = r.newAccumulator(resolved, barSpec.Base.NominalDuration(), job, end, bars, hasAdjFactor)
		viewInput, err := r.newViewSource(ctx, job, resolved, program, views, simMarkets, end, acc, abort)
		if err != nil {
			return sim.Metrics{}, err
		}
		source = viewInput
	}
	defer func() { _ = source.Close(ctx) }()
	liquidateAfter := sim.LiquidateAfterFor(r.liquidateAfter(), program.Strategy)
	acc.SetFactors(resolved.Factors)
	acc.SetLimitations(sim.Limitations(sim.LimitationOptions{
		LiquidateAfter:     liquidateAfter,
		UsesTags:           sim.UsesTags(strategy),
		UsesSwap:           slices.Contains(markets, dsl.MarketSwap),
		HasEquity:          slices.Contains(markets, dsl.MarketEquity),
		Calendar:           resolved.Calendar,
		FundingColumn:      job.FundingColumn,
		SlippageBps:        job.SlippageBps,
		RebalanceThreshold: job.RebalanceThreshold,
		FillMode:           job.FillMode,
		HasAdjFactor:       hasAdjFactor,
		HasLimitPct:        hasLimitPct,
		CompactBars:        job.CompactBars,
		IsCompute:          compute,
	}))
	sink := &replaySink{runner: r, replayID: job.ReplayID, compactBars: job.CompactBars}
	res, err := sim.Run(ctx, sim.RunRequest{
		Program:     program,
		Resolved:    resolved.Frame(),
		Markets:     simMarkets,
		Bars:        bars,
		Source:      source,
		Members:     cachedMembership(r.Client, job.SpaceID),
		Accumulator: acc,
		Abort:       abort,
		OnRejected: func(bar period.PeriodBoundaries, rejected []string) {
			r.logf(ctx, "回放 %s 周期 %s：%s", job.ReplayID, bar.BarEnd.UTC().Format(time.RFC3339), strings.Join(rejected, "；"))
		},
		OnSegmentFlush: sink.flush,
		OnFlushError: func(ctx context.Context, flushErr error) {
			r.logf(ctx, "回放 %s 退出前落盘已算出的周期失败：%v", job.ReplayID, flushErr)
		},
		EvaluateBarFn: evaluateBarFn,
		Options: sim.Options{
			InitialEquity:             r.initialEquity(),
			SpotFeeBps:                job.SpotFeeBps,
			SwapFeeBps:                job.SwapFeeBps,
			SlippageBps:               job.SlippageBps,
			RebalanceThreshold:        job.RebalanceThreshold,
			FillMode:                  job.FillMode,
			FundingColumn:             job.FundingColumn,
			MissingPriceLiquidateBars: r.liquidateAfter(),
			LiquidateSet:              true,
			HasAdjFactor:              hasAdjFactor,
			HasLimitPct:               hasLimitPct,
			HasAmount:                 hasAmount,
			CompactBars:               job.CompactBars,
			IsCompute:                 compute,
			ChunkBars:                 chunk,
			RecordEvents:              true,
			Explain:                   true,
			OnBar:                     sink.collect,
		},
	})
	return res.Metrics, err
}

// newAccumulator 构造回放的指标累计器；排队期间换代截短了终点时先记下说明。
func (r *Runner) newAccumulator(resolved input.Resolved, duration time.Duration, job store.Replay, end time.Time, bars []period.PeriodBoundaries, hasAdjFactor bool) *sim.Accumulator {
	acc := sim.NewAccumulatorForBar(r.initialEquity(), resolved.Calendar, resolved.Bar, duration, hasAdjFactor)
	if end.Before(job.EndTime) {
		acc.SetNote(sim.NoteTruncated, fmt.Sprintf("排队期间 View 重建了索引，回放区间的终点按新索引截短：区间内最后一根 K 线结束于 %s", period.BarEndLabel(resolved.Calendar, resolved.Bar, bars[len(bars)-1].BarEnd)))
	}
	return acc
}

// replaySink 是线上回放的 SQLite 分段批量落盘缓冲：经 sim.Options.OnBar 接收纯内存结算结果并编码，
// 再在 sim.Run / sim.RunPool 每段结束的 OnSegmentFlush 中一次性写入 Store。
type replaySink struct {
	runner      *Runner
	replayID    string
	compactBars bool
	bars        []store.ReplayBar
	events      []store.ReplayInstrumentEvent
}

func (s *replaySink) collect(bar sim.BarRecord, _ sim.PendingMetric) error {
	record, err := buildReplayBar(s.replayID, bar, s.compactBars)
	if err != nil {
		return err
	}
	s.bars = append(s.bars, record)
	for _, ev := range bar.Events {
		s.events = append(s.events, store.ReplayInstrumentEvent{
			ReplayID:     s.replayID,
			Market:       ev.Market,
			InstrumentID: ev.InstrumentID,
			BarEndTime:   ev.BarEndTime,
			Action:       ev.Action,
			PrevQuantity: ev.PrevQuantity,
			Quantity:     ev.Quantity,
			Price:        ev.Price,
			Value:        ev.Value,
		})
	}
	return nil
}

// flush 把本段已编码的周期、事件与进度放入单次 SQLite 事务落盘；sim.Run / sim.RunPool 在本方法返回 nil 后才把指标喂给 Accumulator。
func (s *replaySink) flush(ctx context.Context) error {
	if len(s.bars) == 0 {
		return nil
	}
	bars, events := s.bars, s.events
	s.bars, s.events = nil, nil
	return s.runner.Store.AppendReplayChunk(ctx, s.replayID, bars, events, s.runner.now())
}

// maxIndexSwitches 是一次回放内允许跟随的索引换代次数（整个回放累计，不按段计）。
const maxIndexSwitches = 3

// maxRecheckRereads 是复查时读取覆盖统计遇到活动索引再次变化、按最新 View 重读的次数上限。
const maxRecheckRereads = 3

// maxRevisionRereads 是同一段内主数据与年龄探针修订号不一致时整体重读的最多次数。
const maxRevisionRereads = 5

var recheckRereadBackoff = time.Second

func pause(ctx context.Context, abort func(context.Context) error, d time.Duration) error {
	check := func() error {
		if abort == nil {
			return nil
		}
		return abort(ctx)
	}
	if err := check(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	return check()
}

func withTransportRetry[T any](ctx context.Context, abort func(context.Context) error, call func() (T, error)) (T, error) {
	for retries := 0; ; retries++ {
		value, err := call()
		var transportErr *upstream.TransportError
		if err == nil || !errors.As(err, &transportErr) || retries >= maxRecheckRereads {
			return value, err
		}
		if err := pause(ctx, abort, time.Duration(retries+1)*recheckRereadBackoff); err != nil {
			var zero T
			return zero, err
		}
	}
}

func (r *Runner) abortHook(replayID string) func(context.Context) error {
	return func(ctx context.Context) error {
		status, err := r.Store.ReplayStatus(ctx, replayID)
		if err != nil {
			return fmt.Errorf("读取回放状态：%w", err)
		}
		if status == store.ReplayCancelled {
			return errCancelled
		}
		return nil
	}
}

func (r *Runner) recheckWindow(ctx context.Context, job store.Replay, resolved input.Resolved, program *dsl.Program, views map[string]upstream.ViewInfo, start, end time.Time, abort func(context.Context) error) (map[string]upstream.ViewInfo, time.Time, error) {
	checked := make(map[string]upstream.ViewInfo, len(views))
	for _, market := range resolved.Markets() {
		view, newEnd, err := r.recheckView(ctx, job, market, resolved, program, views[market], start, end, false, abort)
		if err != nil {
			return nil, time.Time{}, err
		}
		checked[market], end = view, newEnd
	}
	return checked, end, nil
}

// recheckView 在一个任务键（一个结果 View）的活动索引换了一代后，按新索引的精确统计复查 [start, end) 的起点并截断终点；midRun 说明换代发生在
// 回放过程中（start 是剩余区间的起点）还是排队期间（start 是回放起点）。新索引的统计未知时无法确认区间仍然有效，拒绝继续。
func (r *Runner) recheckView(ctx context.Context, job store.Replay, taskKey string, resolved input.Resolved, program *dsl.Program, view upstream.ViewInfo, start, end time.Time, midRun bool, abort func(context.Context) error) (upstream.ViewInfo, time.Time, error) {
	task := job.Tasks[taskKey]
	when := "在排队期间"
	if midRun {
		when = "在回放过程中"
	}
	for attempt := 0; ; attempt++ {
		covered, err := withTransportRetry(ctx, abort, func() (upstream.ViewInfo, error) {
			return input.WithCoverage(ctx, r.Client, job.SpaceID, view, true)
		})
		if err == nil {
			view = covered
			break
		}
		if !errors.Is(err, upstream.ErrStale) {
			return upstream.ViewInfo{}, time.Time{}, err
		}
		if attempt >= maxRecheckRereads {
			return upstream.ViewInfo{}, time.Time{}, fmt.Errorf("View %s %s重建了索引，读取新索引的覆盖统计时索引仍在变化：%w；请稍后重新发起回放", task.DatasetID, when, err)
		}
		if err := pause(ctx, abort, time.Duration(attempt+1)*recheckRereadBackoff); err != nil {
			return upstream.ViewInfo{}, time.Time{}, err
		}
		if view, err = withTransportRetry(ctx, abort, func() (upstream.ViewInfo, error) {
			return r.Client.GetView(ctx, job.SpaceID, task.DatasetID)
		}); err != nil {
			return upstream.ViewInfo{}, time.Time{}, err
		}
	}
	// 代次没变时区间变化只可能来自定时删除最旧数据；代次变了才是重建了索引。重读覆盖统计时可能读到了新一代，
	// 所以按重读之后的 View 判断。
	changed := "重建了索引"
	if view.Generation == task.ViewGeneration {
		changed = "删除了最旧的数据"
	}
	// 覆盖统计未知时无法确认区间仍然有效；其余覆盖问题（行全在非交易日上、超出内嵌日历）由 ReplayWindow 说明具体原因。
	// 代次没变时统计暂时未知（例如 Storage 刚重启）按提交的区间执行：同一代索引只会删掉最旧的少量数据，不因此拒绝回放。
	if _, err := input.CoverageBounds(view, resolved, r.now()); errors.Is(err, input.ErrCoverageUnknown) {
		if view.Generation == task.ViewGeneration {
			return view, end, nil
		}
		return upstream.ViewInfo{}, time.Time{}, fmt.Errorf("View %s %s%s，覆盖范围暂时未知，无法确认回放区间仍然有效；请稍后重新发起回放", task.DatasetID, when, changed)
	}
	newEnd, err := input.ReplayWindow(resolved, program, view, start, end, r.now())
	var early *input.EarlyStartError
	if midRun && errors.As(err, &early) {
		label := func(at time.Time) string { return period.PeriodLabel(resolved.Calendar, resolved.Bar, at) }
		requirement := ""
		if early.History > 0 {
			requirement = fmt.Sprintf("，%s 要求它之前还有 %d 根历史", early.Source, early.History)
		}
		err = fmt.Errorf("剩余区间从 %s 起，但新索引的活跃序列从 %s 起才有数据%s（新索引的可用起点为 %s）", label(early.First), label(early.Coverage), requirement, label(early.Earliest))
	}
	if err != nil {
		return upstream.ViewInfo{}, time.Time{}, fmt.Errorf("View %s %s%s：%w；请重新发起回放", task.DatasetID, when, changed, err)
	}
	if view.Generation != task.ViewGeneration {
		r.logf(ctx, "回放 %s：View %s %s重建了索引（→ %s），按新索引复查区间通过", job.ReplayID, task.DatasetID, when, view.Generation)
	}
	return view, newEnd, nil
}

func factorDrift(pinned, current map[string]string) string {
	ids := make([]string, 0, len(pinned)+len(current))
	for id := range pinned {
		ids = append(ids, id)
	}
	for id := range current {
		if _, ok := pinned[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		if pinned[id] != current[id] {
			return fmt.Sprintf("%s：%s → %s", id, pinned[id], current[id])
		}
	}
	return ""
}

func buildReplayBar(replayID string, bar sim.BarRecord, compact bool) (store.ReplayBar, error) {
	var (
		targetsJSON json.RawMessage
		positions   json.RawMessage
		err         error
	)
	if compact {
		targetsJSON = json.RawMessage("[]")
		positions = json.RawMessage("{}")
	} else {
		targets := bar.Decision.Targets
		if bar.Decision.Status != engine.StatusOK {
			targets = nil
		}
		_, targetsJSON, err = trigger.EncodeTargets(targets)
		if err != nil {
			return store.ReplayBar{}, err
		}
		positions, err = json.Marshal(sim.SnapshotLedgerFrom(bar.Cash, bar.Positions))
		if err != nil {
			return store.ReplayBar{}, err
		}
	}
	summary, err := json.Marshal(map[string]any{"skip_reason": bar.Decision.SkipReason, "decision": bar.Decision.Summary, "ledger": sim.RoundedOutcome(bar.Outcome)})
	if err != nil {
		return store.ReplayBar{}, err
	}
	paramsJSON, err := encodeParams(bar.Params)
	if err != nil {
		return store.ReplayBar{}, err
	}
	return store.ReplayBar{
		ReplayID: replayID, BarEndTime: bar.Bar.BarEnd, Status: bar.Decision.Status, TargetsJSON: targetsJSON, PositionsJSON: positions, SummaryJSON: summary, ParamsJSON: paramsJSON,
		Return: sim.Round8(bar.BarReturn), Equity: sim.Round8(bar.Outcome.EquityAfter), Turnover: sim.Round8(bar.Outcome.Turnover), Fee: sim.Round8(bar.Outcome.Fee),
		SpotValue: sim.Round8(bar.Outcome.SpotValue), SwapValue: sim.Round8(bar.Outcome.SwapValue), SwapGrossValue: sim.Round8(bar.Outcome.SwapGrossValue),
		Holdings: bar.Holdings, Frozen: bar.Frozen, SkipReason: bar.Decision.SkipReason, Unfilled: len(bar.Outcome.Unfilled), Liquidated: len(bar.Outcome.Liquidated),
	}, nil
}

func encodeParams(params engine.ParamSet) (json.RawMessage, error) {
	members := make(map[string]map[string]upstream.ParamValue, len(params))
	for member, values := range params {
		members[member] = make(map[string]upstream.ParamValue, len(values))
		for name, value := range values {
			members[member][name] = upstream.ParamValue{Default: value.Default, Overrides: value.Overrides}
		}
	}
	return json.Marshal(members)
}

func agePresence(ctx context.Context, history *input.RangeLoader, resolved input.Resolved, segment []period.PeriodBoundaries, passed map[int]map[string]struct{}) (*frame.Presence, error) {
	frameResolved := resolved.Frame()
	result := frame.NewPresence(frameResolved, passed)
	if len(frameResolved.AgeLevels()) == 0 {
		return result, nil
	}
	windows, err := frame.AgeWindows(frameResolved, segment)
	if err != nil {
		return nil, err
	}
	for _, window := range windows {
		rows, err := history.Load(ctx, window.From, window.To)
		if err != nil {
			return nil, fmt.Errorf("读取年龄判定所需的历史：%w", err)
		}
		result.Add(frameResolved, rows)
	}
	return result, nil
}

func cachedMembership(client upstream.Client, spaceID string) frame.Membership {
	cache := make(map[string][]string)
	return func(ctx context.Context, _ time.Time, tagID string) ([]string, error) {
		if members, ok := cache[tagID]; ok {
			return members, nil
		}
		tagMembers, err := client.ListTagMembers(ctx, spaceID, tagID)
		if err != nil {
			return nil, err
		}
		members := upstream.MemberIDs(tagMembers)
		cache[tagID] = members
		return members, nil
	}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *Runner) maxBars() int {
	if r.MaxBars > 0 {
		return r.MaxBars
	}
	return input.DefaultReplayMaxBars
}

func (r *Runner) chunkBars() int {
	if r.ChunkBars > 0 {
		return r.ChunkBars
	}
	return defaultChunkBars
}

func (r *Runner) liquidateAfter() int {
	if r.MissingPriceLiquidateBars > 0 {
		return r.MissingPriceLiquidateBars
	}
	return defaultLiquidateBars
}

func (r *Runner) initialEquity() float64 {
	if r.InitialEquity > 0 {
		return r.InitialEquity
	}
	return 1
}

func (r *Runner) logf(ctx context.Context, format string, args ...any) {
	if r.Logf != nil {
		r.Logf(ctx, format, args...)
	}
}
