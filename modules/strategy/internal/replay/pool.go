package replay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/pool"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/factorname"
	"github.com/mooyang-code/moox/packages/frequency"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// PoolRun 是策略池的一次历史推进（设计 3.5 预热）：复用研究回放的历史读取，按真实历史依次求值所有成员、推进成员账本，
// 每一期都调用与实时求值同一个 pool.Step。启用后的预热就是用它从启用时刻往前推进到最新已收盘的一期。
type PoolRun struct {
	Client   upstream.Client
	SpaceID  string
	Resolved input.Resolved
	Members  []input.PoolMember
	Programs []*dsl.Program
	Config   pool.Config
	// State 是推进的起点状态（零值表示从头开始）。
	State engine.State
	// Start 与 End 是 bar_start 的区间 [Start, End)。
	Start, End time.Time
	Now        func() time.Time
	// ChunkBars 是每段读取的 bar 数，零值取默认值。
	ChunkBars int
	Logf      func(format string, args ...any)
	// Abort 在每期之前与每次退避重读之前调用，返回非空错误时放弃（例如会话已被停用）；可以为空。
	Abort func(context.Context) error
	// IncludeLatest 为真时终点可以包含 View 里已闭合的最新一根：研究回放把最新一根当作可能还没写完而排除在外，但预热的终点之后
	// 不会再有这一根的事件（它的就绪事件在启用之前就发出了），排除它会在池的历史上留下一期空洞。调用方保证区间的终点已留过宽限。
	IncludeLatest bool
	// OnBar 非空时每推进一期调用一次（测试与观测用）。
	OnBar func(bar period.PeriodBoundaries, decision engine.Decision)
}

// PoolRunResult 是历史推进的结果。
type PoolRunResult struct {
	// State 是推进到最后一期之后的完整引擎状态；Through 是最后一期的 bar_end；Bars 是推进的期数。
	State   engine.State
	Through time.Time
	Bars    int
	// Reads 是向 Storage 读取行的次数（成员之间共享读取，同一段同一市场的同一次查询只读一次）。
	Reads int
}

// sharedReads 在一段之内共享行读取：策略池的成员读同一个 View 的同一段数据，读取的列取全体成员的并集后，每个成员的读取器发出的查询完全相同，
// 第一个成员读 Storage，其余命中缓存。每段读完调用 reset，缓存只活一段。
type sharedReads struct {
	upstream.Client
	mu    sync.Mutex
	cache map[string]cachedRows
	reads int
}

type cachedRows struct {
	rows     []upstream.Row
	revision uint64
}

func (c *sharedReads) QueryRows(ctx context.Context, spaceID string, query upstream.Query) ([]upstream.Row, uint64, error) {
	subjects := make([]string, 0, len(query.Subjects))
	for _, subject := range query.Subjects {
		subjects = append(subjects, subject.SubjectID+"\x00"+subject.SeriesTag)
	}
	key := fmt.Sprintf("%s|%d|%d|%s|%s|%d|%s", query.DatasetID, query.Start.UnixNano(), query.End.UnixNano(), strings.Join(query.Columns, ","), query.ExpectedIndexID, query.ExpectedRevision, strings.Join(subjects, ","))
	c.mu.Lock()
	if hit, ok := c.cache[key]; ok {
		c.mu.Unlock()
		return hit.rows, hit.revision, nil
	}
	c.mu.Unlock()
	rows, revision, err := c.Client.QueryRows(ctx, spaceID, query)
	if err != nil {
		return nil, 0, err
	}
	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[string]cachedRows{}
	}
	c.cache[key] = cachedRows{rows: rows, revision: revision}
	c.reads++
	c.mu.Unlock()
	return rows, revision, nil
}

func (c *sharedReads) reset() {
	c.mu.Lock()
	c.cache = nil
	c.mu.Unlock()
}

// poolMemberRun 是一个成员在历史推进里的读取与求值上下文：成员自己的绑定与程序、市场与 View 来源（年龄判定的历史读取与
// 已通过集合各自独立）。
type poolMemberRun struct {
	id       string
	resolved input.Resolved
	program  *dsl.Program
	markets  []*replayMarket
	source   *viewSource
	segments map[string]marketSegment
}

// poolPass 是策略池按历史逐期推进的公共部分，预热（RunPool）与策略池的研究回放（Runner.replayPool）共用：每段先读全部成员的行
// （成员之间共享读取），再逐期求值所有成员、调用与实时求值同一个 pool.Step。
type poolPass struct {
	cfg        pool.Config
	resolved   input.Resolved
	members    []*poolMemberRun
	shared     *sharedReads
	membership input.Membership
	// funding 是池 DSL 的 fees.funding_column（成员账本与池回放的池级账本都按它结算资金费）；prices 是池绑定的各市场，按市场取本段的行。
	funding string
	prices  []*replayMarket
	// segments 是当前段各市场的行（取第一个读这个市场的成员读到的，成员之间读到的相同），估值与资金费按它取。
	segments map[string]marketSegment
	// group 非空时读取期间的索引换代由它统一跟随（策略池回放）；为空时不跟随（预热：换代后由调用方整体重试）。
	group *readerGroup
}

// newPoolPass 构造各成员的读取器：读取的列取全体成员的并集，每个成员的行读取器发出完全相同的查询，成员之间经 shared 共享读取；
// 写了 fees.funding_column 时永续的行另读这一列；有成员用了 params() 时另读 __params 列。follow 为真时读取期间的索引换代按整个池跟随
// （见 readerGroup），否则遇到换代直接失败。
func newPoolPass(shared *sharedReads, spaceID string, resolved input.Resolved, members []input.PoolMember, programs []*dsl.Program, cfg pool.Config,
	views map[string]upstream.ViewInfo, subjects map[string][]upstream.Subject, job store.Replay, runner *Runner, end time.Time, acc *accumulator, abort func(context.Context) error, follow bool) *poolPass {
	columns := []string{"close"}
	for _, program := range programs {
		columns = append(columns, program.Columns...)
		columns = append(columns, program.PreviousColumns...)
		if len(program.ParamRefs) > 0 {
			columns = append(columns, factorname.ParamsColumn)
		}
	}
	columns = uniqueStrings(columns)
	fundingColumn := cfg.Spec.Fees.FundingColumn
	columnsOf := func(market string) []string {
		cols := append([]string(nil), columns...)
		if follow && job.FillMode == store.ReplayFillNextOpen {
			cols = append(cols, "open")
		}
		if follow && viewHasColumn(views[market], "adj_factor") {
			cols = append(cols, "adj_factor")
		}
		if follow && viewHasColumn(views[market], "limit_pct") {
			cols = append(cols, "limit_pct")
		}
		if follow && viewHasColumn(views[market], "amount") {
			cols = append(cols, "amount")
		}
		if follow && viewHasColumn(views[market], "quote_volume") {
			cols = append(cols, "quote_volume")
		}
		if fundingColumn != "" && market == dsl.MarketSwap {
			cols = append(cols, fundingColumn)
		}
		return uniqueStrings(cols)
	}
	pass := &poolPass{cfg: cfg, resolved: resolved, shared: shared, membership: cachedMembership(shared, spaceID), funding: fundingColumn}
	if follow {
		pass.group = &readerGroup{end: end, acc: acc}
	}
	switches := maxIndexSwitches
	if follow {
		switches = 0
	}
	// 各市场的标的对全体成员相同，共用一份；年龄判定的已通过集合在各成员的 View 来源里，各自独立。
	markets := make(map[string]*replayMarket, len(resolved.Markets()))
	for _, market := range resolved.Markets() {
		markets[market] = newReplayMarket(market, subjects[market])
		pass.prices = append(pass.prices, markets[market])
	}
	for i, member := range members {
		item := &poolMemberRun{id: member.ID, resolved: member.Resolved, program: programs[i]}
		item.source = &viewSource{runner: runner, job: job, resolved: item.resolved, program: item.program, end: end, acc: acc, abort: abort, switches: switches, group: pass.group}
		for _, market := range member.Resolved.Markets() {
			view := views[market]
			item.markets = append(item.markets, markets[market])
			vm := newViewMarket(markets[market], job.Tasks[market],
				&input.RangeLoader{Client: shared, SpaceID: spaceID, View: view, Subjects: subjects[market], Columns: columnsOf(market), Abort: abort},
				&input.RangeLoader{Client: shared, SpaceID: spaceID, View: view, Subjects: subjects[market], Columns: []string{"close"}, Abort: abort})
			vm.seedPrev = follow && viewHasColumn(view, "limit_pct")
			item.source.markets = append(item.source.markets, vm)
		}
		pass.members = append(pass.members, item)
		if pass.group != nil {
			pass.group.sources = append(pass.group.sources, item.source)
		}
	}
	return pass
}

// load 读一段：每个成员读自己市场的行与年龄判定的历史（成员之间共享读取，读完清掉缓存）。
func (p *poolPass) load(ctx context.Context, segment []period.PeriodBoundaries) error {
	p.segments = make(map[string]marketSegment, len(p.resolved.Tasks))
	for _, member := range p.members {
		var err error
		if member.segments, err = member.source.Load(ctx, segment, nil); err != nil {
			return fmt.Errorf("成员 %s：%w", member.id, err)
		}
		for market, loaded := range member.segments {
			if _, ok := p.segments[market]; !ok {
				p.segments[market] = loaded
			}
		}
	}
	p.shared.reset()
	return nil
}

// end 是当前有效的终点（不含）：读取期间跟随换代后可能被新索引截短，取各成员中最早的。
func (p *poolPass) end() time.Time {
	end := time.Time{}
	for _, member := range p.members {
		if source := member.source.End(); end.IsZero() || source.Before(end) {
			end = source
		}
	}
	return end
}

// step 推进一期：成员本期求值被跳过（缺数、守门等）记为没通过，沿用上一期的目标权重，与实时一致；所有成员都被跳过的期，池 skipped、
// 状态不变。返回池的决策，以及这一期的收盘价与资金费率（池回放的池级账本也按它们估值、结算）。
func (p *poolPass) step(ctx context.Context, bar period.PeriodBoundaries, state engine.State) (engine.Decision, map[string]float64, map[string]float64, error) {
	results := make([]pool.MemberResult, 0, len(p.members))
	for _, member := range p.members {
		decision, _, err := evaluateBarFn(ctx, member.program, member.resolved, member.markets, p.membership, member.segments, bar, state.Members[member.id])
		if err != nil {
			return engine.Decision{}, nil, nil, fmt.Errorf("成员 %s：%w", member.id, err)
		}
		results = append(results, pool.MemberResult{ID: member.id, Decision: &decision})
	}
	key := bar.StorageStart.Unix()
	prices, funding := barPrices(p.prices, p.segments, key), barFunding(p.prices, p.segments, key, p.funding)
	decision, err := pool.Step(p.cfg, state, pool.Input{BarIndex: bar.BarIndex, Prices: prices, Funding: funding, Members: results})
	if err != nil {
		return engine.Decision{}, nil, nil, fmt.Errorf("%s：%w", period.BarEndLabel(p.resolved.Calendar, p.resolved.Bar, bar.BarEnd), err)
	}
	return decision, prices, funding, nil
}

// readerGroup 让策略池回放的全部成员一起跟随索引换代：一次回放累计最多跟随 maxIndexSwitches 次（整个池共用一个计数）；某个成员读到换代时，
// 按每个用到这个市场的成员各自的回看要求依次复查剩余区间，通过后把同一任务键上所有成员的 View 来源都切到新索引、清掉它们的年龄判定结果，
// 终点取复查后最早的，其余成员不会再为同一次换代复查一遍。
type readerGroup struct {
	sources  []*viewSource
	switches int
	end      time.Time
	acc      *accumulator
}

func (g *readerGroup) follow(ctx context.Context, taskKey string, changed upstream.ViewInfo, from time.Time) error {
	if g.switches >= maxIndexSwitches {
		return fmt.Errorf("View %s 的活动索引在回放过程中持续变化，请稍后重新发起回放", changed.DatasetID)
	}
	g.switches++
	view := changed
	for _, source := range g.sources {
		if !source.usesTask(taskKey) {
			continue
		}
		var err error
		if view, g.end, err = source.runner.recheckView(ctx, source.job, taskKey, source.resolved, source.program, view, from, g.end, true, source.abort); err != nil {
			return err
		}
	}
	for _, source := range g.sources {
		source.end = g.end
		source.switchView(taskKey, view)
	}
	g.acc.setNote(noteIndexSwitch, fmt.Sprintf("回放过程中 View 重建了 %d 次索引，每次都按新索引复查了剩余区间后继续", g.switches))
	return nil
}

// RunPool 执行历史推进（逐期逻辑见 poolPass.step）。读取期间活动索引换了一代时不跟随，直接返回错误，由调用方整体重试。
func RunPool(ctx context.Context, run PoolRun) (PoolRunResult, error) {
	if run.Client == nil {
		return PoolRunResult{}, errors.New("Storage 与 Factor 依赖未配置，不能推进策略池")
	}
	if len(run.Members) == 0 || len(run.Members) != len(run.Programs) {
		return PoolRunResult{}, errors.New("策略池的成员与程序不一致")
	}
	shared := &sharedReads{Client: run.Client}
	runner := &Runner{Client: shared, Now: run.Now}
	if run.Logf != nil {
		runner.Logf = func(_ context.Context, format string, args ...any) { run.Logf(format, args...) }
	}
	resolved := run.Resolved
	views, subjects, err := loadMarketViews(ctx, shared, run.SpaceID, resolved, store.ReplayFillClose)
	if err != nil {
		return PoolRunResult{}, err
	}
	if err := checkFundingColumn(views, run.Config.Spec.Fees.FundingColumn); err != nil {
		return PoolRunResult{}, err
	}
	end, err := run.checkWindow(ctx, views)
	if err != nil {
		return PoolRunResult{}, err
	}
	bars, err := period.ReplayBars(resolved.Calendar, resolved.Bar, run.Start, end, runner.maxBars())
	if err != nil {
		return PoolRunResult{}, err
	}
	if len(bars) == 0 {
		return PoolRunResult{}, fmt.Errorf("%w：历史推进的区间内没有完整的 bar", input.ErrNoCompleteBar)
	}
	abort := run.Abort
	if abort == nil {
		abort = func(context.Context) error { return nil }
	}
	job := store.Replay{ReplayID: "pool", SpaceID: run.SpaceID, Tasks: make(map[string]store.ReplayTask, len(resolved.Tasks))}
	for market, task := range resolved.Tasks {
		job.Tasks[market] = store.ReplayTask{FactorTaskID: task.FactorTaskID, DatasetID: task.DatasetID, ViewGeneration: views[market].Generation}
	}
	pass := newPoolPass(shared, run.SpaceID, resolved, run.Members, run.Programs, run.Config, views, subjects, job, runner, end, newAccumulator(1, 1, 1), abort, false)
	chunk := runner.chunkBars()
	state := run.State
	result := PoolRunResult{}
	for start := 0; start < len(bars); start += chunk {
		segment := bars[start:min(start+chunk, len(bars))]
		if err := pass.load(ctx, segment); err != nil {
			return PoolRunResult{}, err
		}
		for _, bar := range segment {
			if err := abort(ctx); err != nil {
				return PoolRunResult{}, err
			}
			decision, _, _, err := pass.step(ctx, bar, state)
			if err != nil {
				return PoolRunResult{}, err
			}
			state = decision.State
			result.Through, result.Bars = bar.BarEnd, result.Bars+1
			if run.OnBar != nil {
				run.OnBar(bar, decision)
			}
		}
	}
	result.State, result.Reads = state, shared.reads
	return result, nil
}

// replayPool 执行策略池的研究回放（设计 V1）：成员取回放记录里固化的成员快照（不重读成员定义），按快照里的 DSL 重新解析绑定并核对因子指纹；
// 逐期复用预热的推进逻辑（poolPass），合成后的池目标由一个池级账本承接（费率用回放任务的，资金费按池 DSL 的 fees.funding_column）；
// 进度写入、换代截断与指标累计与单策略回放一致。回放从空状态开始，与从同一起点开始的预热逐期一致。
func (r *Runner) replayPool(ctx context.Context, job store.Replay, strategy dsl.Strategy) (Metrics, error) {
	defs, err := input.PoolMemberDefs(job.MembersJSON)
	if err != nil {
		return Metrics{}, fmt.Errorf("策略池回放：%w", err)
	}
	tasks := replayTaskIDs(job)
	pooled, err := input.ResolvePool(ctx, r.Client, job.SpaceID, input.TaskIDs(tasks), strategy, defs)
	if err != nil {
		return Metrics{}, err
	}
	resolved := pooled.Resolved
	if err := input.CheckResolvedMarkets(resolved, tasks); err != nil {
		return Metrics{}, err
	}
	if drift := factorDrift(job.Factors, resolved.Factors); drift != "" {
		return Metrics{}, fmt.Errorf("因子定义在排队期间发生变化（%s），请重新发起回放", drift)
	}
	clock, err := period.PoolClock(resolved.Calendar, resolved.Bar, *strategy.Pool)
	if err != nil {
		return Metrics{}, err
	}
	cfg, err := pool.NewConfig(strategy, resolved.Market, input.MemberStrategies(pooled.Members, pooled.Programs), clock)
	if err != nil {
		return Metrics{}, err
	}
	shared := &sharedReads{Client: r.Client}
	views, subjects, err := loadMarketViews(ctx, shared, job.SpaceID, resolved, job.FillMode)
	if err != nil {
		return Metrics{}, err
	}
	if err := checkFundingColumn(views, cfg.Spec.Fees.FundingColumn); err != nil {
		return Metrics{}, err
	}
	abort := r.abortHook(job.ReplayID)
	end := job.EndTime
	if views, end, err = r.recheckPoolWindow(ctx, job, pooled, views, job.StartTime, end, abort); err != nil {
		return Metrics{}, err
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
	markets := resolved.Markets()
	hasAdjFactor := viewsHaveColumn(views, markets, "adj_factor")
	hasLimitPct := viewsHaveColumn(views, markets, "limit_pct")
	hasAmount := viewsHaveColumn(views, markets, "amount") || viewsHaveColumn(views, markets, "quote_volume")
	acc := r.newAccumulator(resolved, barSpec.Base.NominalDuration(), job, end, bars, hasAdjFactor)
	acc.metrics.Factors = resolved.Factors
	tags := false
	for _, program := range pooled.Programs {
		tags = tags || usesTags(program.Strategy)
	}
	poolNote := "策略池：成员按回放发起时固化的成员版本求值，成员账本是按收盘价成交的模拟曲线（费率用池 DSL 的 fees），只用来分配资金；池目标由池级账本按回放任务的费率承接"
	if job.SlippageBps > 0 {
		poolNote = "策略池：成员按回放发起时固化的成员版本求值，成员账本是按收盘价成交的模拟曲线（费率用池 DSL 的 fees，不计滑点），只用来分配资金；池目标由池级账本按回放任务的费率与滑点承接"
	}
	if job.RebalanceThreshold > 0 {
		poolNote += "；调仓阈值只作用于池级账本"
	}
	var poolOnlyFeatures []string
	if job.FillMode == store.ReplayFillNextOpen {
		poolOnlyFeatures = append(poolOnlyFeatures, "次根开盘成交")
	}
	if hasAdjFactor {
		poolOnlyFeatures = append(poolOnlyFeatures, "复权因子")
	}
	if hasLimitPct {
		poolOnlyFeatures = append(poolOnlyFeatures, "涨跌停约束")
	}
	if len(poolOnlyFeatures) > 0 {
		poolNote += "；" + strings.Join(poolOnlyFeatures, "、") + "只作用于池级账本"
	}
	acc.metrics.Limitations = append(limitations(limitationOptions{
		LiquidateAfter:     r.liquidateAfter(),
		UsesTags:           tags,
		UsesSwap:           resolved.Market.Has(dsl.MarketSwap),
		HasEquity:          resolved.Market.Has(dsl.MarketEquity),
		Calendar:           resolved.Calendar,
		FundingColumn:      cfg.Spec.Fees.FundingColumn,
		SlippageBps:        job.SlippageBps,
		RebalanceThreshold: job.RebalanceThreshold,
		FillMode:           job.FillMode,
		HasAdjFactor:       hasAdjFactor,
		HasLimitPct:        hasLimitPct,
		CompactBars:        job.CompactBars,
	}), poolNote)
	pass := newPoolPass(shared, job.SpaceID, resolved, pooled.Members, pooled.Programs, cfg, views, subjects, job, r, end, acc, abort, true)
	book := r.newBook(job, resolved, barSpec.Base.NominalDuration(), acc, hasAdjFactor, hasLimitPct)
	exitWith := func(err error) (Metrics, error) {
		if flushErr := book.flush(ctx); flushErr != nil {
			r.logf(ctx, "回放 %s 退出前落盘已算出的周期失败：%v", job.ReplayID, flushErr)
		}
		return acc.finish(), err
	}
	state := engine.State{}
	chunk := r.chunkBars()
	for start := 0; start < len(bars); start += chunk {
		segment := bars[start:min(start+chunk, len(bars))]
		if err := pass.load(ctx, segment); err != nil {
			return exitWith(err)
		}
		if err := abort(ctx); err != nil {
			return exitWith(err)
		}
		bars, segment = truncateBars(bars, start, chunk, pass.end(), resolved, acc)
		if start == 0 {
			book.seedPreviousDay(segment[0], pass.prices, pass.segments)
		}
		for idx, bar := range segment {
			decision, prices, funding, err := pass.step(ctx, bar, state)
			if err != nil {
				return exitWith(err)
			}
			key := bar.StorageStart.Unix()
			var openPrices, adjFactors, limitPcts, amounts map[string]float64
			if job.FillMode == store.ReplayFillNextOpen {
				openPrices = barColumn(pass.prices, pass.segments, key, "open")
			}
			if hasAdjFactor {
				adjFactors = barColumn(pass.prices, pass.segments, key, "adj_factor")
			}
			if hasLimitPct {
				limitPcts = barColumn(pass.prices, pass.segments, key, "limit_pct")
			}
			if hasAmount {
				amounts = barAmounts(pass.prices, pass.segments, key)
			}
			if err := book.settle(settleInput{
				bar:         bar,
				decision:    decision,
				closePrices: prices,
				openPrices:  openPrices,
				adjFactors:  adjFactors,
				limitPcts:   limitPcts,
				amounts:     amounts,
				funding:     funding,
				isLastBar:   start+idx == len(bars)-1,
			}); err != nil {
				return exitWith(err)
			}
			state = decision.State
		}
		if err := book.flush(ctx); err != nil {
			return acc.finish(), err
		}
	}
	return acc.finish(), nil
}

// recheckPoolWindow 是策略池回放开始前的复查（排队期间可能换了索引或定时删除了最旧数据）：每个市场按每个用到它的成员各自的回看要求
// 依次复查起点并截断终点（见 recheckView），复查后的 View 由这些成员共用；终点取各市场、各成员中最早的。
func (r *Runner) recheckPoolWindow(ctx context.Context, job store.Replay, pooled input.PoolResolved, views map[string]upstream.ViewInfo, start, end time.Time, abort func(context.Context) error) (map[string]upstream.ViewInfo, time.Time, error) {
	checked := make(map[string]upstream.ViewInfo, len(views))
	for _, market := range pooled.Resolved.Markets() {
		view := views[market]
		for i, member := range pooled.Members {
			if _, ok := member.Resolved.Tasks[market]; !ok {
				continue
			}
			var err error
			if view, end, err = r.recheckView(ctx, job, market, member.Resolved, pooled.Programs[i], view, start, end, false, abort); err != nil {
				return nil, time.Time{}, fmt.Errorf("成员 %s：%w", member.ID, err)
			}
		}
		checked[market] = view
	}
	return checked, end, nil
}

// checkWindow 复查历史推进的区间（见 input.PoolWindow）。
func (run PoolRun) checkWindow(ctx context.Context, views map[string]upstream.ViewInfo) (time.Time, error) {
	now := time.Now().UTC()
	if run.Now != nil {
		now = run.Now().UTC()
	}
	return input.PoolWindow(ctx, run.Client, run.SpaceID, run.Resolved, run.Members, run.Programs, views, run.Start, run.End, now, run.IncludeLatest)
}
