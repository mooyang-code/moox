package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/ledger"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/trigger"
	"github.com/mooyang-code/moox/packages/buildinfo"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/marketcalendar"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/tracecontext"
)

const (
	defaultChunkBars     = 50
	defaultLiquidateBars = 3
	pollInterval         = 30 * time.Second
	// finishRetryDelay 是终态写入遇到临时错误（锁、只读、磁盘）后的初始重试间隔，逐次翻倍，上限是初始间隔的 finishDelayCap 倍。
	finishRetryDelay = 2 * time.Second
	finishDelayCap   = 8
)

var errCancelled = errors.New("回放已取消")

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
			panicEvidence, _ := json.Marshal(Metrics{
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

// finish 写入回放终态。临时写入错误按退避一直重试，直到成功、任务被取消（ErrNotFound）、遇到永久错误或进程退出（ctx 结束）：
// 执行器只认领 pending，终态没写进去的任务会一直停在 running，占用活动任务额度，直到下次启动才被标成 interrupted 并丢掉
// 已算出的指标。数据库不可用期间执行器本来也做不了别的事，所以在这里等它恢复。
func (r *Runner) finish(ctx context.Context, replayID, status string, metricsJSON json.RawMessage, errText string) error {
	return r.retryWrite(ctx, replayID, "终态", func() error {
		return r.Store.FinishReplay(ctx, replayID, status, metricsJSON, errText, r.now())
	})
}

// recordCancelledMetrics 为已取消的回放写入截至取消时的部分指标，重试规则与 finish 相同：任务已经是 cancelled，
// 执行器不会再认领它，启动恢复也只处理 running，写入遇到临时错误后只记日志的话，指标会永久停留在 {}。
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

// viewHasColumn 报告 View 是否包含指定列。
func viewHasColumn(view upstream.ViewInfo, name string) bool {
	for _, column := range view.Columns {
		if column.Name == name {
			return true
		}
	}
	return false
}

// viewsHaveColumn 报告给定市场集合中是否至少有一个 View 包含指定列。
func viewsHaveColumn(views map[string]upstream.ViewInfo, markets []string, name string) bool {
	for _, market := range markets {
		if viewHasColumn(views[market], name) {
			return true
		}
	}
	return false
}

// loadMarketViews 读取绑定的每个市场的结果 View（要有 close 列，next_open 模式另要求 open 列）与数据集的全部标的绑定（含已停用，回放中都视为活跃）。
func loadMarketViews(ctx context.Context, client upstream.Client, spaceID string, resolved input.Resolved, fillMode string) (map[string]upstream.ViewInfo, map[string][]upstream.Subject, error) {
	markets := resolved.Markets()
	views := make(map[string]upstream.ViewInfo, len(markets))
	subjects := make(map[string][]upstream.Subject, len(markets))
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
		active := make([]upstream.Subject, 0, len(bindings))
		for _, subject := range bindings {
			subject.Active = true
			active = append(active, subject)
		}
		if len(active) == 0 {
			return nil, nil, fmt.Errorf("View %s 的数据集没有标的绑定", task.DatasetID)
		}
		views[market], subjects[market] = view, active
	}
	return views, subjects, nil
}

// loadMarketSubjects 读取绑定的每个市场的数据集全部标的绑定（含已停用，回放中都视为活跃），规则与 loadMarketViews 相同：
// “因子现算”的主帧不读 View，只要标的名单。
func loadMarketSubjects(ctx context.Context, client upstream.Client, spaceID string, resolved input.Resolved) (map[string][]upstream.Subject, error) {
	subjects := make(map[string][]upstream.Subject, len(resolved.Markets()))
	for _, market := range resolved.Markets() {
		task := resolved.TaskOf(market)
		bindings, err := client.ListDatasetSubjects(ctx, spaceID, task.DatasetID)
		if err != nil {
			return nil, err
		}
		sort.Slice(bindings, func(i, j int) bool { return bindings[i].SubjectID < bindings[j].SubjectID })
		active := make([]upstream.Subject, 0, len(bindings))
		for _, subject := range bindings {
			subject.Active = true
			active = append(active, subject)
		}
		if len(active) == 0 {
			return nil, fmt.Errorf("因子任务 %s 的结果数据集没有标的绑定", task.FactorTaskID)
		}
		subjects[market] = active
	}
	return subjects, nil
}

func (r *Runner) replay(ctx context.Context, job store.Replay) (Metrics, error) {
	if r.Client == nil {
		return Metrics{}, errors.New("Storage 与 Factor 依赖未配置，不能回放")
	}
	strategy, err := dsl.Parse([]byte(job.DSLYaml))
	if err != nil {
		return Metrics{}, err
	}
	if strategy.IsPool() {
		return r.replayPool(ctx, job, strategy)
	}
	tasks := replayTaskIDs(job)
	resolved, program, err := input.ResolveTasks(ctx, r.Client, job.SpaceID, tasks, strategy)
	if err != nil {
		return Metrics{}, err
	}
	if err := input.CheckResolvedMarkets(resolved, tasks); err != nil {
		return Metrics{}, err
	}
	if drift := factorDrift(job.Factors, resolved.Factors); drift != "" {
		return Metrics{}, fmt.Errorf("因子定义在排队期间发生变化（%s），请重新发起回放", drift)
	}
	compute := job.Input == store.ReplayInputCompute
	markets := resolved.Markets()
	// 退避之前和之后都确认回放没有被取消：写入密集的 View 上一段读取可能退避很久，取消要尽快生效。
	abort := r.abortHook(job.ReplayID)
	end := job.EndTime
	var (
		views    map[string]upstream.ViewInfo
		subjects map[string][]upstream.Subject
	)
	if compute {
		// “因子现算”的主帧不读 View：区间由引擎按本地数据给出，不按 View 的覆盖范围复查或截短。
		if subjects, err = loadMarketSubjects(ctx, r.Client, job.SpaceID, resolved); err != nil {
			return Metrics{}, err
		}
	} else {
		if views, subjects, err = loadMarketViews(ctx, r.Client, job.SpaceID, resolved, job.FillMode); err != nil {
			return Metrics{}, err
		}
		if err := checkFundingColumn(views, job.FundingColumn); err != nil {
			return Metrics{}, err
		}
		// 开始前总是按精确统计复查起点并截断终点：排队期间可能重建过索引（新一代只保留最近的根数），
		// 同一代索引也会由 Storage 定时删除每个序列最旧的数据，提交时校验过的起点可能已经不在了。
		if views, end, err = r.recheckWindow(ctx, job, resolved, program, views, job.StartTime, end, abort); err != nil {
			return Metrics{}, err
		}
	}
	bars, err := period.ReplayBars(resolved.Calendar, resolved.Bar, job.StartTime, end, r.maxBars())
	if err != nil {
		return Metrics{}, err
	}
	if len(bars) == 0 {
		return Metrics{}, errors.New("回放区间内没有完整的 bar")
	}
	barSpec, err := frequency.ParseBar(resolved.Bar)
	if err != nil {
		return Metrics{}, err
	}
	replayMarkets := make([]*replayMarket, 0, len(markets))
	for _, market := range markets {
		replayMarkets = append(replayMarkets, newReplayMarket(market, subjects[market]))
	}
	var (
		source barSource
		acc    *accumulator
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
		computeInput, err := r.newComputeSource(ctx, job, resolved, program, replayMarkets, bars, abort)
		if err != nil {
			return Metrics{}, err
		}
		source, bars, chunk = computeInput, computeInput.bars, computeInput.stepPeriods
		acc = r.newAccumulator(resolved, barSpec.Base.NominalDuration(), job, end, bars, hasAdjFactor)
		acc.setNote(noteCompute, computeInput.note)
	} else {
		acc = r.newAccumulator(resolved, barSpec.Base.NominalDuration(), job, end, bars, hasAdjFactor)
		viewInput, err := r.newViewSource(ctx, job, resolved, program, views, replayMarkets, end, acc, abort)
		if err != nil {
			return Metrics{}, err
		}
		source = viewInput
	}
	defer func() { _ = source.Close(ctx) }()
	acc.metrics.Factors = resolved.Factors
	acc.metrics.Limitations = limitations(limitationOptions{
		LiquidateAfter:     r.liquidateAfterFor(program.Strategy),
		UsesTags:           usesTags(strategy),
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
	})
	members := cachedMembership(r.Client, job.SpaceID)
	book := r.newBook(job, resolved, barSpec.Base.NominalDuration(), acc, hasAdjFactor, hasLimitPct)
	book.ledger.LiquidateAfter = r.liquidateAfterFor(program.Strategy)
	state := engine.State{}
	// 声明了 factor_params 的策略（只在“因子现算”下回放）每段一根：本根 ok 时求出的参数交给下一根的因子计算。
	tuned := compute && len(program.Params) > 0
	exitWith := func(err error) (Metrics, error) {
		if flushErr := book.flush(ctx); flushErr != nil {
			r.logf(ctx, "回放 %s 退出前落盘已算出的周期失败：%v", job.ReplayID, flushErr)
		}
		return acc.finish(), err
	}
	var next engine.ParamSet
	for start := 0; start < len(bars); start += chunk {
		segment := bars[start:min(start+chunk, len(bars))]
		segments, err := source.Load(ctx, segment, next)
		if err != nil {
			return exitWith(err)
		}
		if err := abort(ctx); err != nil {
			return exitWith(err)
		}
		next = nil
		bars, segment = truncateBars(bars, start, chunk, source.End(), resolved, acc)
		if start == 0 {
			book.seedPreviousDay(segment[0], replayMarkets, segments)
		}
		for idx, bar := range segment {
			decision, frame, err := evaluateBarFn(ctx, program, resolved, replayMarkets, members, segments, bar, state)
			if err != nil {
				return exitWith(err)
			}
			if tuned && decision.Status == engine.StatusOK {
				outcome := engine.EvaluateParams(program, frame, resolved.FactorParams)
				if len(outcome.Params) > 0 {
					next = outcome.Params
				}
				decision.Summary.Notes = append(decision.Summary.Notes, outcome.Notes...)
			}
			key := bar.StorageStart.Unix()
			// 引擎拒绝的参数（这一期沿用上一期生效的）写进这一期的说明与日志：持续被拒时结果看起来有效、其实没有调参。
			if rejected := source.Rejected(key); len(rejected) > 0 {
				decision.Summary.Notes = append(decision.Summary.Notes, rejected...)
				r.logf(ctx, "回放 %s 周期 %s：%s", job.ReplayID, bar.BarEnd.UTC().Format(time.RFC3339), strings.Join(rejected, "；"))
			}
			var openPrices, adjFactors, limitPcts, amounts map[string]float64
			if job.FillMode == store.ReplayFillNextOpen {
				openPrices = barColumn(replayMarkets, segments, key, "open")
			}
			if hasAdjFactor {
				adjFactors = barColumn(replayMarkets, segments, key, "adj_factor")
			}
			if hasLimitPct {
				limitPcts = barColumn(replayMarkets, segments, key, "limit_pct")
			}
			if hasAmount {
				amounts = barAmounts(replayMarkets, segments, key)
			}
			if err := book.settle(settleInput{
				bar:         bar,
				decision:    decision,
				closePrices: barPrices(replayMarkets, segments, key),
				openPrices:  openPrices,
				adjFactors:  adjFactors,
				limitPcts:   limitPcts,
				amounts:     amounts,
				funding:     barFunding(replayMarkets, segments, key, job.FundingColumn),
				params:      source.Applied(key),
				isLastBar:   start+idx == len(bars)-1,
			}); err != nil {
				return exitWith(err)
			}
			if decision.Status == engine.StatusOK {
				state = decision.State
			}
		}
		if err := book.flush(ctx); err != nil {
			return acc.finish(), err
		}
	}
	return acc.finish(), nil
}

// newAccumulator 构造回放的指标累计器；排队期间换代截短了终点时先记下说明。
func (r *Runner) newAccumulator(resolved input.Resolved, duration time.Duration, job store.Replay, end time.Time, bars []period.PeriodBoundaries, hasAdjFactor bool) *accumulator {
	acc := newAccumulatorForBarWithAdj(r.initialEquity(), resolved.Calendar, resolved.Bar, duration, hasAdjFactor)
	if end.Before(job.EndTime) {
		acc.setNote(noteTruncated, fmt.Sprintf("排队期间 View 重建了索引，回放区间的终点按新索引截短：区间内最后一根 K 线结束于 %s", period.BarEndLabel(resolved.Calendar, resolved.Bar, bars[len(bars)-1].BarEnd)))
	}
	return acc
}

// truncateBars 在回放过程中换代截短了终点时丢掉终点之后的 bar（复查保证本段至少还剩第一根），返回剩下的 bar 与本段。
func truncateBars(bars []period.PeriodBoundaries, start, chunk int, end time.Time, resolved input.Resolved, acc *accumulator) ([]period.PeriodBoundaries, []period.PeriodBoundaries) {
	if cut := sort.Search(len(bars), func(i int) bool { return !bars[i].StorageStart.Before(end) }); cut < len(bars) {
		bars = bars[:cut]
		acc.setNote(noteTruncated, fmt.Sprintf("回放过程中 View 重建了索引，回放区间的终点按新索引截短：区间内最后一根 K 线结束于 %s", period.BarEndLabel(resolved.Calendar, resolved.Bar, bars[cut-1].BarEnd)))
	}
	return bars, bars[start:min(start+chunk, len(bars))]
}

type prevPosition struct {
	quantity  float64
	lastPrice float64
}

type pendingMetric struct {
	barEnd      time.Time
	ok          bool
	executed    bool
	skipReason  string
	outcome     ledger.Outcome
	holdings    int
	closePrices map[string]float64
	adjFactors  map[string]float64
	amounts     map[string]float64
}

// priceLimitTolerance 是 A 股涨跌停判定容差（0.005 元，与最小价格变动 0.01 元及参考文档口径一致）。
const priceLimitTolerance = 0.005

// priceLimitTracker 按交易日维护全标的的前一交易日收盘价与后复权因子，用于判定涨停（不可买）与跌停（不可卖）。
type priceLimitTracker struct {
	dayKey       func(time.Time) string
	currDay      string
	currClose    map[string]float64
	currAdj      map[string]float64
	prevDayClose map[string]float64
	prevDayAdj   map[string]float64
}

func newPriceLimitTracker(calendar, bar string, duration time.Duration) *priceLimitTracker {
	_, dayKey := dailyConfig(calendar, bar, duration)
	if dayKey == nil {
		loc := period.MarketLocation(calendar)
		dayKey = func(barEnd time.Time) string {
			return barEnd.In(loc).Format("2006-01-02")
		}
	}
	return &priceLimitTracker{
		dayKey:       dayKey,
		currClose:    map[string]float64{},
		currAdj:      map[string]float64{},
		prevDayClose: map[string]float64{},
		prevDayAdj:   map[string]float64{},
	}
}

// seed 用首根 bar 的前一根（须落在前一交易日）初始化前收与前复权因子，使首根 bar 也能校验涨跌停。
func (t *priceLimitTracker) seed(prevBarEnd, firstBarEnd time.Time, closes, adjs map[string]float64) {
	if t == nil || len(closes) == 0 {
		return
	}
	prevDay, firstDay := t.dayKey(prevBarEnd), t.dayKey(firstBarEnd)
	if prevDay == "" || firstDay == "" || prevDay == firstDay {
		return
	}
	t.currDay = firstDay
	for key, closePrice := range closes {
		if closePrice <= 0 || math.IsNaN(closePrice) || math.IsInf(closePrice, 0) {
			continue
		}
		t.prevDayClose[key] = closePrice
		if adj := adjs[key]; adj > 0 && !math.IsNaN(adj) && !math.IsInf(adj, 0) {
			t.prevDayAdj[key] = adj
		}
	}
}

func (t *priceLimitTracker) rollDay(barEnd time.Time) {
	day := t.dayKey(barEnd)
	if day == t.currDay {
		return
	}
	if t.currDay != "" {
		// 合并而非覆盖：停牌标的在停牌日无行，复牌时仍沿用停牌前最后一个交易日的收盘价与复权因子。
		for key, closePrice := range t.currClose {
			t.prevDayClose[key] = closePrice
			if adj, ok := t.currAdj[key]; ok && adj > 0 {
				t.prevDayAdj[key] = adj
			} else {
				delete(t.prevDayAdj, key)
			}
		}
		clear(t.currClose)
		clear(t.currAdj)
	}
	t.currDay = day
}

// limitsFor 按 A 股涨跌停口径判定本期成交价 execPrices 是否触及涨停（noBuy）或跌停（noSell）。
// 除权除息日先按前收 × (prev_adj / curr_adj) 折算前参考价，再四舍五入到分并留 0.005 元容差。
func (t *priceLimitTracker) limitsFor(barEnd time.Time, execPrices, adjFactors, limitPcts map[string]float64) (map[string]bool, map[string]bool) {
	if t == nil {
		return nil, nil
	}
	t.rollDay(barEnd)
	if len(limitPcts) == 0 || len(t.prevDayClose) == 0 {
		return nil, nil
	}
	var noBuy, noSell map[string]bool
	for key, limitPct := range limitPcts {
		if limitPct <= 0 || math.IsNaN(limitPct) || math.IsInf(limitPct, 0) {
			continue
		}
		execPrice := execPrices[key]
		prevClose := t.prevDayClose[key]
		if execPrice <= 0 || prevClose <= 0 {
			continue
		}
		prevRef := prevClose
		if prevAdj, currAdj := t.prevDayAdj[key], adjFactors[key]; prevAdj > 0 && currAdj > 0 {
			prevRef = prevClose * (prevAdj / currAdj)
		}
		// 舍入前加 1e-6 消除浮点二进制表示在半分钱（.5）处向下偏差（如 4.35*0.9=3.9149999999999996 → 3.92），对齐 A 股四舍五入到分规则。
		limitUp := math.Round(prevRef*(1+limitPct)*100+1e-6) / 100
		limitDown := math.Round(prevRef*(1-limitPct)*100+1e-6) / 100
		if execPrice >= limitUp-priceLimitTolerance {
			if noBuy == nil {
				noBuy = map[string]bool{}
			}
			noBuy[key] = true
		}
		if execPrice <= limitDown+priceLimitTolerance {
			if noSell == nil {
				noSell = map[string]bool{}
			}
			noSell[key] = true
		}
	}
	return noBuy, noSell
}

// recordClose 记下本根收盘价与复权因子（日内多根会持续更新为当日最新收盘，跨日时滚入 prevDayClose/prevDayAdj）。
func (t *priceLimitTracker) recordClose(closePrices, adjFactors map[string]float64) {
	if t == nil {
		return
	}
	for key, closePrice := range closePrices {
		if closePrice <= 0 {
			continue
		}
		t.currClose[key] = closePrice
		if adj := adjFactors[key]; adj > 0 && !math.IsNaN(adj) && !math.IsInf(adj, 0) {
			t.currAdj[key] = adj
		} else {
			delete(t.currAdj, key)
		}
	}
}

type settleInput struct {
	bar         period.PeriodBoundaries
	decision    engine.Decision
	closePrices map[string]float64
	openPrices  map[string]float64
	adjFactors  map[string]float64
	limitPcts   map[string]float64
	amounts     map[string]float64
	funding     map[string]float64
	params      engine.ParamSet
	isLastBar   bool
}

// replayBook 是回放的理论账本与按段批量落盘缓冲：按决策的目标调仓、提取单标的仓位状态变化事件、暂存本段记录与待累计指标，
// 在段末或提前退出前经 flush 一次性落盘并累计指标。单策略回放与策略池回放（池级账本承接合成后的池目标）共用。
type replayBook struct {
	runner       *Runner
	job          store.Replay
	resolved     input.Resolved
	acc          *accumulator
	ledger       *ledger.Ledger
	fillMode     string
	compactBars  bool
	hasAdjFactor bool
	limits       *priceLimitTracker
	// next_open 模式下暂存上一根的决策，在下一根开盘价上执行；首根 hasPending 为 false，不调仓。
	hasPending bool
	pendingDec engine.Decision
	// pairs 是出现过的配对（配对 id → 两条腿的持仓键），见 freezeHalfPricedPairs。
	pairs map[string][]string
	// previousEquity 是上一期末的权益（算本期收益用）。
	previousEquity float64
	bars           []store.ReplayBar
	events         []store.ReplayInstrumentEvent
	pending        []pendingMetric
}

// newBook 构造回放的账本：费率、滑点、调仓阈值、成交价模式与紧凑落盘开关均取回放任务的。
func (r *Runner) newBook(job store.Replay, resolved input.Resolved, duration time.Duration, acc *accumulator, hasAdjFactor, hasLimitPct bool) *replayBook {
	book := ledger.NewLedger(r.initialEquity(), job.SpotFeeBps, job.SwapFeeBps, r.liquidateAfter())
	book.SlippageRate = job.SlippageBps / 10000
	book.RebalanceThreshold = job.RebalanceThreshold
	fillMode := job.FillMode
	if fillMode == "" {
		fillMode = store.ReplayFillClose
	}
	var limits *priceLimitTracker
	if hasLimitPct {
		limits = newPriceLimitTracker(resolved.Calendar, resolved.Bar, duration)
	}
	return &replayBook{
		runner:         r,
		job:            job,
		resolved:       resolved,
		acc:            acc,
		ledger:         book,
		fillMode:       fillMode,
		compactBars:    job.CompactBars,
		hasAdjFactor:   hasAdjFactor,
		limits:         limits,
		pairs:          map[string][]string{},
		previousEquity: r.initialEquity(),
	}
}

func (b *replayBook) seedPreviousDay(firstBar period.PeriodBoundaries, readers []*replayMarket, segments map[string]marketSegment) {
	if b.limits == nil || firstBar.PreviousStart.IsZero() {
		return
	}
	prevBar, err := period.FromStorageStart(b.resolved.Calendar, b.resolved.Bar, firstBar.PreviousStart)
	if err != nil {
		return
	}
	prevKey := firstBar.PreviousStart.Unix()
	closes := barColumn(readers, segments, prevKey, "close")
	if len(closes) == 0 {
		return
	}
	var adjs map[string]float64
	if b.hasAdjFactor {
		adjs = barColumn(readers, segments, prevKey, "adj_factor")
	}
	b.limits.seed(prevBar.BarEnd, firstBar.BarEnd, closes, adjs)
}

func decisionTargets(decision engine.Decision) map[string]float64 {
	targets := make(map[string]float64, len(decision.Targets))
	for _, target := range decision.Targets {
		weight, _ := strconv.ParseFloat(target.Weight.String(), 64)
		targets[engine.TargetKey(target.InstrumentID, target.Market)] = weight
	}
	return targets
}

// settle 让账本承接一期的决策（close 模式按当期收盘价调仓；next_open 模式在当期开盘执行上一期决策并估值至收盘），
// 构造本期记录与单标的仓位状态变化事件并暂存到本段缓冲，由 flush 一次性落盘后再累计指标：确保部分指标始终与已写入库表的周期一致。
func (b *replayBook) settle(in settleInput) error {
	ok := in.decision.Status == engine.StatusOK
	prevPositions := make(map[string]prevPosition, len(b.ledger.Positions))
	for key, pos := range b.ledger.Positions {
		prevPositions[key] = prevPosition{quantity: pos.Quantity, lastPrice: pos.LastPrice}
	}
	var (
		outcome         ledger.Outcome
		executed        bool
		eventFillPrices map[string]float64
		closeFillPrices map[string]float64
	)
	if b.fillMode == store.ReplayFillNextOpen {
		execDec := engine.Decision{Status: engine.StatusSkipped}
		if b.hasPending {
			execDec = b.pendingDec
		}
		execOK := execDec.Status == engine.StatusOK
		if in.openPrices == nil {
			in.openPrices = map[string]float64{}
		}
		if in.closePrices == nil {
			in.closePrices = map[string]float64{}
		}
		openForLedger := b.freezeHalfPricedPairs(execDec, in.openPrices)
		closeForLedger := b.freezeHalfPricedPairs(execDec, in.closePrices)
		noBuy, noSell := b.limits.limitsFor(in.bar.BarEnd, openForLedger, in.adjFactors, in.limitPcts)
		outcome = b.ledger.Step(ledger.Step{
			Prices:      openForLedger,
			ClosePrices: closeForLedger,
			AdjFactors:  in.adjFactors,
			NoBuy:       noBuy,
			NoSell:      noSell,
			Targets:     decisionTargets(execDec),
			Hold:        engine.HeldKeys(execDec.Targets),
			OK:          execOK,
			Funding:     in.funding,
		})
		executed = execOK || (outcome.Bankrupt && outcome.Turnover > 0)
		// recordClose 使用未受配对冻结删键影响的原始收盘价，确保配对存活腿的前收仍准确更新。
		b.limits.recordClose(in.closePrices, in.adjFactors)
		b.pendingDec, b.hasPending = in.decision, true
		if in.isLastBar && ok {
			in.decision.Summary.Notes = append(slices.Clone(in.decision.Summary.Notes), "次根开盘成交（next_open）：本根为回放区间最后一根，目标权重因无次根开盘价未执行")
		}
		eventFillPrices = openForLedger
		closeFillPrices = openForLedger
		if len(outcome.CloseFlattened) > 0 {
			// 仅对收盘阶段爆仓强平的持仓按收盘价记平仓事件，同根开盘正常平掉的其他持仓仍保留开盘成交价。
			closeFillPrices = maps.Clone(openForLedger)
			for _, key := range outcome.CloseFlattened {
				if p := closeForLedger[key]; p > 0 {
					closeFillPrices[key] = p
				}
			}
		}
	} else {
		closeForLedger := b.freezeHalfPricedPairs(in.decision, in.closePrices)
		noBuy, noSell := b.limits.limitsFor(in.bar.BarEnd, closeForLedger, in.adjFactors, in.limitPcts)
		outcome = b.ledger.Step(ledger.Step{
			Prices:     closeForLedger,
			AdjFactors: in.adjFactors,
			NoBuy:      noBuy,
			NoSell:     noSell,
			Targets:    decisionTargets(in.decision),
			Hold:       engine.HeldKeys(in.decision.Targets),
			OK:         ok,
			Funding:    in.funding,
		})
		executed = ok
		b.limits.recordClose(in.closePrices, in.adjFactors)
		eventFillPrices = closeForLedger
		closeFillPrices = closeForLedger
	}
	barReturn := 0.0
	if b.previousEquity > 0 {
		barReturn = outcome.EquityAfter/b.previousEquity - 1
	}
	b.previousEquity = outcome.EquityAfter
	record, err := buildReplayBar(b.job.ReplayID, in.bar.BarEnd, in.decision, b.ledger, outcome, barReturn, in.params, b.compactBars)
	if err != nil {
		return err
	}
	barEvents, err := extractReplayEvents(b.job.ReplayID, in.bar.BarEnd, prevPositions, b.ledger.Positions, eventFillPrices, closeFillPrices, outcome.Liquidated)
	if err != nil {
		return err
	}
	b.bars = append(b.bars, record)
	b.events = append(b.events, barEvents...)
	b.pending = append(b.pending, pendingMetric{
		barEnd:      in.bar.BarEnd,
		ok:          ok,
		executed:    executed,
		skipReason:  in.decision.SkipReason,
		outcome:     outcome,
		holdings:    b.ledger.Holdings(),
		closePrices: in.closePrices,
		adjFactors:  in.adjFactors,
		amounts:     in.amounts,
	})
	return nil
}

// freezeHalfPricedPairs 让配对同进同退：一条腿本根没有价格时，另一条腿也按没有价格处理。在持的两条腿一起停在最后一次都有价的
// 那一根，恢复后一起结算；一直不恢复时缺价根数相同，由账本在同一根按停住的价格一起清算。要新开的一对两条腿都不开。
// 否则先下架的一条腿停在最后价、另一条腿照常涨跌，会算出对冲里并不存在的盈亏。
// 配对记录只增不减：目标里没有了但缺价平不掉的一对，还要停到恢复或清算；同一个（标的，市场）只属于一对，平掉之后留着也没有影响。
// 不原地修改入参 prices：仅在实际需要删键时返回拷贝，以免污染涨跌停前收记录。
func (b *replayBook) freezeHalfPricedPairs(decision engine.Decision, prices map[string]float64) map[string]float64 {
	if decision.Status == engine.StatusOK {
		legs := make(map[string][]string)
		for _, target := range decision.Targets {
			if target.PairID != "" {
				legs[target.PairID] = append(legs[target.PairID], engine.TargetKey(target.InstrumentID, target.Market))
			}
		}
		maps.Copy(b.pairs, legs)
	}
	out := prices
	cloned := false
	for _, legs := range b.pairs {
		if slices.ContainsFunc(legs, func(leg string) bool { _, priced := prices[leg]; return !priced }) {
			if !cloned {
				out = maps.Clone(prices)
				cloned = true
			}
			for _, leg := range legs {
				delete(out, leg)
			}
		}
	}
	return out
}

// flush 把本段已结算的周期、事件与进度放入单次 SQLite 事务落盘；落盘成功后才累计指标，确保部分指标只包含已落盘的根。
func (b *replayBook) flush(ctx context.Context) error {
	if len(b.bars) == 0 {
		return nil
	}
	bars, events, pending := b.bars, b.events, b.pending
	b.bars, b.events, b.pending = nil, nil, nil
	if err := b.runner.Store.AppendReplayChunk(ctx, b.job.ReplayID, bars, events, b.runner.now()); err != nil {
		return err
	}
	for _, item := range pending {
		b.acc.addDetailed(item.barEnd, item.ok, item.executed, item.skipReason, item.outcome, item.holdings, barContext{
			closePrices: item.closePrices,
			adjFactors:  item.adjFactors,
			amounts:     item.amounts,
		})
		if item.outcome.Bankrupt {
			b.acc.setNote(noteBankrupt, fmt.Sprintf("权益在 %s 这一期不为正（模拟爆仓），此后各期空仓：目标不再成交，权益保持不变", period.BarEndLabel(b.resolved.Calendar, b.resolved.Bar, item.barEnd)))
		}
	}
	return nil
}

// extractReplayEvents 对比调仓前后持仓与缺价清算列表，仅记录仓位状态变化（开仓、平仓、反手、缺价清算），不记录持仓期间的加减仓。
// 开仓与反手优先取实际成交价 fillPrices[key]（close 模式为收盘价，next_open 模式为开盘价），平仓优先取 closeFillPrices[key]，缺价时回退持仓价。
func extractReplayEvents(replayID string, barEnd time.Time, prev map[string]prevPosition, curr map[string]*ledger.Position, fillPrices, closeFillPrices map[string]float64, liquidatedKeys []string) ([]store.ReplayInstrumentEvent, error) {
	keySet := make(map[string]struct{}, len(prev)+len(curr)+len(liquidatedKeys))
	for key := range prev {
		keySet[key] = struct{}{}
	}
	for key := range curr {
		keySet[key] = struct{}{}
	}
	liquidated := make(map[string]struct{}, len(liquidatedKeys))
	for _, key := range liquidatedKeys {
		liquidated[key] = struct{}{}
		keySet[key] = struct{}{}
	}
	if len(keySet) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	events := make([]store.ReplayInstrumentEvent, 0)
	for _, key := range keys {
		prevPos := prev[key]
		currPos := curr[key]
		prevRawQty := prevPos.quantity
		var currRawQty float64
		if currPos != nil {
			currRawQty = currPos.Quantity
		}
		_, isLiquidated := liquidated[key]
		action := deriveInstrumentAction(prevRawQty, currRawQty, isLiquidated)
		if action == "" {
			continue
		}
		instrumentID, market := engine.SplitTargetKey(key)
		if instrumentID == "" || market == "" {
			return nil, fmt.Errorf("回放持仓键 %q 缺少市场后缀", key)
		}
		var price, value float64
		switch action {
		case store.EventLiquidated:
			price = prevPos.lastPrice
		case store.EventOpenLong, store.EventOpenShort, store.EventReverseLongToShort, store.EventReverseShortToLong:
			if p := fillPrices[key]; p > 0 {
				price = p
				value = round8(currPos.Quantity * p)
			} else {
				price = currPos.LastPrice
				value = round8(currPos.Value)
			}
		case store.EventCloseLong, store.EventCloseShort:
			if p := closeFillPrices[key]; p > 0 {
				price = p
			} else {
				price = prevPos.lastPrice
			}
		}
		events = append(events, store.ReplayInstrumentEvent{
			ReplayID:     replayID,
			Market:       market,
			InstrumentID: instrumentID,
			BarEndTime:   barEnd,
			Action:       action,
			PrevQuantity: formatEventQuantity(prevRawQty),
			Quantity:     formatEventQuantity(currRawQty),
			Price:        price,
			Value:        value,
		})
	}
	return events, nil
}

// formatEventQuantity 保留 8 位小数可读精度，但对小于 5e-9 的真实非零微仓保留原始数量，避免把实仓抹成 0。
func formatEventQuantity(raw float64) float64 {
	if raw == 0 {
		return 0
	}
	if rounded := roundPlaces(raw, quantityPlaces); rounded != 0 {
		return rounded
	}
	return raw
}

func deriveInstrumentAction(prevQty, currQty float64, liquidated bool) string {
	if liquidated && prevQty != 0 {
		return store.EventLiquidated
	}
	switch {
	case prevQty == 0 && currQty > 0:
		return store.EventOpenLong
	case prevQty == 0 && currQty < 0:
		return store.EventOpenShort
	case prevQty > 0 && currQty == 0:
		return store.EventCloseLong
	case prevQty < 0 && currQty == 0:
		return store.EventCloseShort
	case prevQty > 0 && currQty < 0:
		return store.EventReverseLongToShort
	case prevQty < 0 && currQty > 0:
		return store.EventReverseShortToLong
	default:
		return ""
	}
}

// barColumn 是一根 bar 上各（标的，市场）的指定正数值列（如 close、open、adj_factor、limit_pct）：
// 按各 View 的原始行取，不受选币池构造的去重影响；同一标的同一周期有多个序列时按缺值处理。
func barColumn(readers []*replayMarket, segments map[string]marketSegment, key int64, column string) map[string]float64 {
	values := make(map[string]float64)
	for _, market := range readers {
		rows := segments[market.market].rows
		for subjectID, row := range rows.Bars[key] {
			if _, ambiguous := rows.Ambiguous[key][subjectID]; ambiguous {
				continue
			}
			if val, ok := row.Values[column]; ok && val > 0 && !math.IsNaN(val) && !math.IsInf(val, 0) {
				values[engine.TargetKey(subjectID, market.market)] = val
			}
		}
	}
	return values
}

// barPrices 是一根 bar 上各（标的，市场）的收盘价。
func barPrices(readers []*replayMarket, segments map[string]marketSegment, key int64) map[string]float64 {
	return barColumn(readers, segments, key, "close")
}

// barAmounts 是一根 bar 上各（标的，市场）的计价币成交额，用于核算低分位资金容量：
// 股票优先读 amount（存在且 >= 0 直接采纳，含显式 0 成交额）再回退 quote_volume；现货/永续优先读 quote_volume 再回退 amount。
// 缺值、歧义或非法负数不写入结果映射，供 barCapacitySample 识别缺成交额并跳过整期（避免高估容量）。
func barAmounts(readers []*replayMarket, segments map[string]marketSegment, key int64) map[string]float64 {
	var values map[string]float64
	for _, market := range readers {
		primary, fallback := "quote_volume", "amount"
		if market.market == dsl.MarketEquity {
			primary, fallback = "amount", "quote_volume"
		}
		rows := segments[market.market].rows
		for subjectID, row := range rows.Bars[key] {
			if _, ambiguous := rows.Ambiguous[key][subjectID]; ambiguous {
				continue
			}
			amt, ok := row.Values[primary]
			if !ok || math.IsNaN(amt) || math.IsInf(amt, 0) || amt < 0 {
				amt, ok = row.Values[fallback]
			}
			if ok && !math.IsNaN(amt) && !math.IsInf(amt, 0) && amt >= 0 {
				if values == nil {
					values = make(map[string]float64)
				}
				values[engine.TargetKey(subjectID, market.market)] = amt
			}
		}
	}
	return values
}

// barFunding 是一根 bar 上各永续（标的，市场）本根累计的资金费率：column 为空时返回 nil（不计资金费），否则返回非 nil 的映射，
// 只含有有效值的键；同一标的有多个序列时按缺值处理（与 barPrices 一致）。
func barFunding(readers []*replayMarket, segments map[string]marketSegment, key int64, column string) map[string]float64 {
	if column == "" {
		return nil
	}
	funding := make(map[string]float64)
	for _, market := range readers {
		if market.market != dsl.MarketSwap {
			continue
		}
		rows := segments[market.market].rows
		for subjectID, row := range rows.Bars[key] {
			if _, ambiguous := rows.Ambiguous[key][subjectID]; ambiguous {
				continue
			}
			if rate, ok := row.Values[column]; ok && !math.IsNaN(rate) && !math.IsInf(rate, 0) {
				funding[engine.TargetKey(subjectID, market.market)] = rate
			}
		}
	}
	return funding
}

// 按 key 替换的局限说明：同一件事只保留最新的一条。
const (
	noteBankrupt    = "bankrupt"
	noteTruncated   = "truncated"
	noteIndexSwitch = "index_switch"
)

// maxIndexSwitches 是一次回放内允许跟随的索引换代次数（整个回放累计，不按段计）。
const maxIndexSwitches = 3

// maxRecheckRereads 是复查时读取覆盖统计遇到活动索引再次变化、按最新 View 重读的次数上限；第 n 次重读前等待
// n 倍 recheckRereadBackoff（Storage 先改元数据、再切换内存里的活动索引，两者之间短暂不一致）。
const maxRecheckRereads = 3

// maxRevisionRereads 是同一段内主数据与年龄探针修订号不一致时整体重读的最多次数。
const maxRevisionRereads = 5

var recheckRereadBackoff = time.Second

// pause 等待 d，等待前后都确认回放没有被取消（abort 为空时只等待）；ctx 结束时返回 ctx 的错误。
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

// withTransportRetry 调用 call，遇到传输失败（Storage 暂时不可用）时按 1、2、3 倍 recheckRereadBackoff 退避重试，
// 最多 3 次，与分段读取一致：长回放不因复查时的一次瞬时失败而失败。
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

// abortHook 返回确认回放是否已被取消的钩子：已取消返回 errCancelled；读取状态失败按错误返回（与逐期检查一致，数据库
// 持续异常时不会在退避里空等）。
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

// recheckWindow 逐个市场复查绑定的 View（排队期间换了索引或定时删除了最旧数据）：按各自最新的精确统计复查 [start, end)
// 的起点并截断终点，终点取各 View 中最早的；返回各市场更新后的 View。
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
		// 读取覆盖统计时活动索引又换了槽位：稍等后按最新的 View 重新复查。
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
		// 回放过程中复查的是剩余区间，起点是本段的第一根，不是回放起点。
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

func sortedNames[V any](values map[string]V) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// evaluateBarFn 指向逐期求值函数，便于测试在段中途注入求值错误。
var evaluateBarFn = evaluateBar

// evaluate 装配一期的帧并求值。与实时一致：基础集合只由选币市场的行构成，另一个市场只提供可用标记；只有策略涉及的标的
// （∪E(r)，年龄剔除之前）在本期（用到 bars[-1] 时还有上一根）出现多个序列才整期跳过，无关标的的歧义不影响本期，只是它们的价格
// 不用于估值。年龄判定按市场各自的历史；多个市场时，年龄没通过的市场不用它的行。
func evaluateBar(ctx context.Context, program *dsl.Program, resolved input.Resolved, readers []*replayMarket, members input.Membership, segments map[string]marketSegment, bar period.PeriodBoundaries, state engine.State) (engine.Decision, engine.Frame, error) {
	key := bar.StorageStart.Unix()
	manyMarkets := len(readers) > 1
	// 基础集合与标的绑定只取选币市场：基础集合是选币市场本期有行的标的（回放与实时的已知差别见 docs/模块/策略.md 第 10 节）。
	universeSet := make(map[string]struct{})
	var subjects []upstream.Subject
	for _, reader := range readers {
		if resolved.Market.Select != dsl.MarketBoth && resolved.Market.Select != reader.market {
			continue
		}
		subjects = append(subjects, reader.subjects...)
		for subjectID := range segments[reader.market].rows.Bars[key] {
			universeSet[subjectID] = struct{}{}
		}
	}
	universe := make([]string, 0, len(universeSet))
	for subjectID := range universeSet {
		universe = append(universe, subjectID)
	}
	sort.Strings(universe)
	if program.Strategy.HasPairs() && len(universe) > 0 {
		universe = nil // 配对策略按在架名单取候选，本根缺行的标的不算下架（与实时一致）；整根没有数据时仍按没有数据跳过
	}
	sets, err := input.BuildSets(ctx, members, program.Strategy, subjects, universe)
	if err != nil {
		return engine.Decision{}, engine.Frame{}, err
	}
	// 判定顺序与实时一致：当期的歧义 → 年龄探针 → 上一根的歧义。
	involved := sets.Instruments()
	for _, reader := range readers {
		if detail := firstAmbiguous(involved, segments[reader.market].rows.Ambiguous[key]); detail != "" {
			return skippedDecision(state, upstream.SkipAmbiguousSeries, marketDetail(reader.market, manyMarkets, detail)), engine.Frame{}, nil
		}
	}
	// 每个市场列出的标的取它的全部标的绑定（与实时的市场基础集合一致：本根没有行也算列出），探针候选也按它收窄。
	listed := make(input.AgeListed, len(readers))
	for _, reader := range readers {
		listed[reader.market] = reader.listed
	}
	probe := func(ctx context.Context, n int, ids []string) (map[string]map[string]struct{}, error) {
		passed := make(map[string]map[string]struct{}, len(readers))
		for _, reader := range readers {
			inMarket := make([]string, 0, len(ids))
			for _, id := range ids {
				if _, ok := listed[reader.market][id]; ok {
					inMarket = append(inMarket, id)
				}
			}
			got, err := segments[reader.market].ages.probe(n, bar)(ctx, inMarket)
			if err != nil {
				return nil, err
			}
			passed[reader.market] = got
		}
		return passed, nil
	}
	allPassed, err := sets.ApplyAge(ctx, resolved, listed, probe)
	if err != nil {
		var skip *upstream.SkipError
		if errors.As(err, &skip) {
			return skippedDecision(state, skip.Reason, skip.Detail), engine.Frame{}, nil
		}
		return engine.Decision{}, engine.Frame{}, err
	}
	// 按市场剔除行只按策略级 min_age_bars 判断（与实时一致）。
	agePassed := allPassed[resolved.MinAgeBars]
	if program.UsesPreviousBar {
		for _, reader := range readers {
			if detail := firstAmbiguous(involved, segments[reader.market].rows.Ambiguous[bar.PreviousStart.Unix()]); detail != "" {
				return skippedDecision(state, upstream.SkipAmbiguousSeries, "上一根："+marketDetail(reader.market, manyMarkets, detail)), engine.Frame{}, nil
			}
		}
	}
	holdings, err := period.HoldingClocks(resolved.Calendar, resolved.Bar, program.Strategy, bar)
	if err != nil {
		return skippedDecision(state, upstream.SkipConfigError, err.Error()), engine.Frame{}, nil
	}
	markets := make([]input.MarketRows, 0, len(readers))
	for _, reader := range readers {
		markets = append(markets, input.MarketRows{Market: reader.market, Current: segments[reader.market].rows.Bars[key], Previous: segments[reader.market].rows.Bars[bar.PreviousStart.Unix()]})
	}
	frame := input.AssembleFrame(input.Assembly{Program: program, Boundary: bar, Sets: sets, Holdings: holdings, Listed: listed, MarketPassed: agePassed, Markets: markets})
	for _, reader := range readers {
		frameRows := frame.Markets[reader.market].Rows
		// 附加来源按 as-of 取这根主帧应读的那一根；同一标的有多个序列的来源行不可信，按缺数处理。
		for _, name := range sortedNames(segments[reader.market].sources) {
			period, err := resolved.Sources[name].Period(bar.BarEnd)
			if err != nil {
				return engine.Decision{}, engine.Frame{}, err
			}
			rows := segments[reader.market].sources[name]
			at := period.StorageStart.Unix()
			usable := make(map[string]upstream.Row, len(rows.Bars[at]))
			for id, row := range rows.Bars[at] {
				if _, ambiguous := rows.Ambiguous[at][id]; !ambiguous {
					usable[id] = row
				}
			}
			input.MergeSourceRows(frameRows, name, usable)
		}
	}
	decision, err := engine.Evaluate(program, frame, state)
	return decision, frame, err
}

// marketDetail 在多个市场时给说明加上市场名。
func marketDetail(market string, manyMarkets bool, detail string) string {
	if !manyMarkets {
		return detail
	}
	return market + " 市场：" + detail
}

// firstAmbiguous 返回 involved 中第一个出现多个序列的标的的说明；没有时返回空串。
func firstAmbiguous(involved []string, ambiguous map[string]string) string {
	for _, id := range involved {
		if detail, ok := ambiguous[id]; ok {
			return detail
		}
	}
	return ""
}

// skippedDecision 构造一个跳过的决策：没有目标，规则状态沿用前序。
func skippedDecision(state engine.State, reason, detail string) engine.Decision {
	return engine.Decision{Status: engine.StatusSkipped, SkipReason: reason, State: state, Summary: engine.Summary{Notes: []string{detail}}}
}

// factorDrift 比对发起回放时固化的因子指纹与执行时的定义，返回第一处差异（包括排队期间新引用或不再引用的因子）。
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

func buildReplayBar(replayID string, barEnd time.Time, decision engine.Decision, book *ledger.Ledger, outcome ledger.Outcome, barReturn float64, params engine.ParamSet, compact bool) (store.ReplayBar, error) {
	var (
		targetsJSON json.RawMessage
		positions   json.RawMessage
		err         error
	)
	if compact {
		targetsJSON = json.RawMessage("[]")
		positions = json.RawMessage("{}")
	} else {
		targets := decision.Targets
		if decision.Status != engine.StatusOK {
			targets = nil
		}
		_, targetsJSON, err = trigger.EncodeTargets(targets)
		if err != nil {
			return store.ReplayBar{}, err
		}
		positions, err = json.Marshal(snapshotLedger(book))
		if err != nil {
			return store.ReplayBar{}, err
		}
	}
	summary, err := json.Marshal(map[string]any{"skip_reason": decision.SkipReason, "decision": decision.Summary, "ledger": roundedOutcome(outcome)})
	if err != nil {
		return store.ReplayBar{}, err
	}
	paramsJSON, err := encodeParams(params)
	if err != nil {
		return store.ReplayBar{}, err
	}
	frozen := 0
	for _, position := range book.Positions {
		if position.Frozen {
			frozen++
		}
	}
	return store.ReplayBar{
		ReplayID: replayID, BarEndTime: barEnd, Status: decision.Status, TargetsJSON: targetsJSON, PositionsJSON: positions, SummaryJSON: summary, ParamsJSON: paramsJSON,
		Return: round8(barReturn), Equity: round8(outcome.EquityAfter), Turnover: round8(outcome.Turnover), Fee: round8(outcome.Fee),
		SpotValue: round8(outcome.SpotValue), SwapValue: round8(outcome.SwapValue), SwapGrossValue: round8(outcome.SwapGrossValue), Holdings: book.Holdings(), Frozen: frozen, SkipReason: decision.SkipReason, Unfilled: len(outcome.Unfilled), Liquidated: len(outcome.Liquidated),
	}, nil
}

// encodeParams 把一期生效的可变成员参数编码成记录里的 params_json（成员键 → 参数名 → {default, overrides}，与实时结果的
// next_params_json 同一格式）；没有逐期提交的参数时是 {}。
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

// ageWindow 是一段年龄判定要读的历史区间 [From, To)（bar_start）。
type ageWindow struct{ From, To time.Time }

// ageWindows 返回一段 bar 年龄判定要读的区间：每个需要判定的 N 各一个窄窗口 [首根 − (N+1), 末根 − (N−1)]，重叠或相接的合并。
// 不能取 [首根 − (N最大+1), 末根 − (N最小−1)] 一整段：N 相差很大时（例如 24 与 8760）中间几千根都用不到，却全部读进内存。
func ageWindows(resolved input.Resolved, segment []period.PeriodBoundaries) ([]ageWindow, error) {
	var windows []ageWindow
	for _, n := range resolved.AgeLevels() {
		from, err := period.HistoryStart(resolved.Calendar, resolved.Bar, segment[0].StorageStart, n+2)
		if errors.Is(err, marketcalendar.ErrNoPreviousTradingDay) {
			// A 股内嵌日历起点附近没有目标根之前的两根容忍窗口，从目标根读起。
			from, err = period.HistoryStart(resolved.Calendar, resolved.Bar, segment[0].StorageStart, n)
		}
		if err != nil {
			return nil, err
		}
		to, err := period.HistoryStart(resolved.Calendar, resolved.Bar, segment[len(segment)-1].StorageStart, n)
		if err != nil {
			return nil, err
		}
		windows = append(windows, ageWindow{From: from, To: to.Add(time.Nanosecond)})
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].From.Before(windows[j].From) })
	merged := make([]ageWindow, 0, len(windows))
	for _, window := range windows {
		if last := len(merged) - 1; last >= 0 && !window.From.After(merged[last].To) {
			if window.To.After(merged[last].To) {
				merged[last].To = window.To
			}
			continue
		}
		merged = append(merged, window)
	}
	return merged, nil
}

// agePresence 为一段 bar 读取年龄判定所需的历史（只读 close，区间见 ageWindows）；每段重新构造，内存只与段长、标的数和 N 的个数有关，
// 不随年龄根数或回放长度增长；已通过判定的标的集合（按 N 分开）由各段共用。
func agePresence(ctx context.Context, history *input.RangeLoader, resolved input.Resolved, segment []period.PeriodBoundaries, passed map[int]map[string]struct{}) (*presence, error) {
	result := newPresence()
	result.resolved = resolved
	if passed != nil {
		result.passed = passed
	}
	if len(resolved.AgeLevels()) == 0 {
		return result, nil
	}
	windows, err := ageWindows(resolved, segment)
	if err != nil {
		return nil, err
	}
	for _, window := range windows {
		rows, err := history.Load(ctx, window.From, window.To)
		if err != nil {
			return nil, fmt.Errorf("读取年龄判定所需的历史：%w", err)
		}
		result.add(resolved, rows)
	}
	return result, nil
}

func usesTags(strategy dsl.Strategy) bool {
	if len(strategy.Universe.Tags) > 0 || len(strategy.Universe.ExcludeTags) > 0 {
		return true
	}
	for _, rule := range strategy.Rules {
		if rule.Universe != nil && len(rule.Universe.Tags)+len(rule.Universe.ExcludeTags) > 0 {
			return true
		}
	}
	return false
}

// cachedMembership 在一次回放内缓存标签成员（标签只有当前成员关系）。
func cachedMembership(client upstream.Client, spaceID string) input.Membership {
	cache := make(map[string][]string)
	return func(ctx context.Context, tagID string) ([]string, error) {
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

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok || value == "" {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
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

// liquidateAfterFor 是单策略回放的清算根数：配对规则缺数时两条腿一起保持，账本不能更早把缺价的那条腿清掉，否则恢复后按新价重开，
// 中间的对冲盈亏就丢了。
func (r *Runner) liquidateAfterFor(strategy dsl.Strategy) int {
	bars := r.liquidateAfter()
	if strategy.HasPairs() {
		for _, rule := range strategy.Rules {
			bars = max(bars, rule.OnMissing.KeepBars+1)
		}
	}
	return bars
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
