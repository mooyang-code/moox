package sim

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

// PrevPosition 是调仓前的单标的持仓数量与最后估值价，供 ExtractInstrumentEvents 推导开平仓/反手/清算事件。
type PrevPosition struct {
	Quantity  float64
	LastPrice float64
}

// SettleInput 是持仓簿承接单期决策所需的行情与上下文输入。
type SettleInput struct {
	Bar           period.PeriodBoundaries
	Decision      engine.Decision
	ClosePrices   map[string]float64
	OpenPrices    map[string]float64
	AdjFactors    map[string]float64
	LimitPcts     map[string]float64
	Amounts       map[string]float64
	Funding       map[string]float64
	SuspendedKeys map[string]bool
	Params        engine.ParamSet
	IsLastBar     bool
}

// SettleResult 是 Executor.Settle 的单期结算产出（不含任何持久化或 JSON 编码）。
type SettleResult struct {
	Bar    BarRecord
	Metric PendingMetric
}

// Executor 是纯内存仿真逐期执行器：维护持仓簿、next_open 挂单、涨跌停前收追踪与配对半边缺价冻结，
// 不依赖 store、SQLite 或 trigger 编码。单策略与策略池仿真共用。
type Executor struct {
	resolved        frame.Resolved
	posBook         *position.Book
	fillMode        string
	hasAdjFactor    bool
	recordEvents    bool
	recordPositions bool
	trackCapacity   bool
	dayKeyFn        func(time.Time) string
	limits          *PriceLimitTracker
	hasPending      bool
	pendingDec      engine.Decision
	pendingTargets  []engine.Target
	pairs           map[string][]string
	previousEquity  float64

	// 槽位级持仓簿步进复用缓冲（避免每根构造 DecisionTargets / HeldKeys 等中间映射与切片）。
	slotPrices     []position.SlotEntry
	slotClose      []position.SlotEntry
	slotAdj        []position.SlotEntry
	slotAmounts    []position.SlotEntry
	slotFunding    []position.SlotEntry
	slotTargets    []position.SlotTarget
	slotNoBuy      []uint32
	slotNoSell     []uint32
	slotSuspended  []uint32
	slotPairGroups [][2]uint32
	pairIDBuf      []string

	// SettleSlots 停牌槽位对称剥离复用缓冲（绝不原地篡改调用方入参切片）。
	suspEpoch    []uint32
	curSuspEp    uint32
	cleanClose   []position.SlotEntry
	cleanOpen    []position.SlotEntry
	cleanAmounts []position.SlotEntry
}

// NewExecutor 构造纯内存仿真逐期执行器。
func NewExecutor(resolved frame.Resolved, duration time.Duration, opts Options) *Executor {
	initialEquity := opts.initialEquity()
	pb := position.NewBook(initialEquity, opts.SpotFeeBps, opts.SwapFeeBps, opts.liquidateAfter())
	pb.SlippageRate = opts.SlippageBps / 10000
	pb.RebalanceThreshold = opts.RebalanceThreshold
	pb.CostModel = opts.CostModel
	recordEvents := opts.RecordBars || opts.RecordEvents || opts.OnBar != nil
	recordPositions := (opts.RecordBars || opts.OnBar != nil) && !opts.CompactBars
	if !recordEvents && !recordPositions {
		pb.SetLazyMaps(true)
	}
	var limits *PriceLimitTracker
	if opts.HasLimitPct {
		limits = NewPriceLimitTracker(resolved.Calendar, resolved.Bar, duration)
	}
	return &Executor{
		resolved:        resolved,
		posBook:         pb,
		fillMode:        opts.fillMode(),
		hasAdjFactor:    opts.HasAdjFactor,
		recordEvents:    recordEvents,
		recordPositions: recordPositions,
		trackCapacity:   opts.trackCapacity(recordEvents, recordPositions),
		dayKeyFn:        PeriodDayKey(resolved.Calendar, resolved.Bar, duration),
		limits:          limits,
		pairs:           map[string][]string{},
		previousEquity:  initialEquity,
	}
}

// Book 返回底层持仓簿（供只读检查或序列化快照；若处于高速跳过 map 同步模式则先物化 Positions 与 FundingBasis）。
func (e *Executor) Book() *position.Book {
	e.posBook.SyncPositions()
	return e.posBook
}

// SeedPreviousDay 用首根 bar 的前一根预热涨跌停前收与复权因子（动态标的状态模式下过滤非可交易脏行）。
func (e *Executor) SeedPreviousDay(firstBar period.PeriodBoundaries, markets []Market, segments map[string]MarketSegment) {
	if e.limits == nil || firstBar.PreviousStart.IsZero() {
		return
	}
	prevBar, err := period.FromStorageStart(e.resolved.Calendar, e.resolved.Bar, firstBar.PreviousStart)
	if err != nil {
		return
	}
	prevKey := firstBar.PreviousStart.Unix()
	tradable, _ := dynamicMarketState(markets, prevBar.BarEnd)
	closes := filterValuesWithTradable(tradable, BarColumn(markets, segments, prevKey, "close"))
	if len(closes) == 0 {
		return
	}
	var adjs map[string]float64
	if e.hasAdjFactor {
		adjs = filterValuesWithTradable(tradable, BarColumn(markets, segments, prevKey, "adj_factor"))
	}
	e.limits.Seed(prevBar.BarEnd, firstBar.BarEnd, closes, adjs)
}

// SeedPreviousDayColumnar 直接从列式行情源读取首根前一日收盘价与复权因子预热涨跌停追踪器（零 RangeRows 分配）。
func (e *Executor) SeedPreviousDayColumnar(firstBar period.PeriodBoundaries, markets []Market, colMarkets map[string]ColumnarMarketSource) {
	if e.limits == nil || firstBar.PreviousStart.IsZero() {
		return
	}
	prevBar, err := period.FromStorageStart(e.resolved.Calendar, e.resolved.Bar, firstBar.PreviousStart)
	if err != nil {
		return
	}
	prevKey := firstBar.PreviousStart.Unix()
	tbl := e.posBook.SlotTable()
	e.slotClose = e.slotClose[:0]
	e.slotAdj = e.slotAdj[:0]
	for _, m := range markets {
		cm := colMarkets[m.Market]
		if cm == nil {
			continue
		}
		tIdx, ok := cm.FindBar(prevKey)
		if !ok {
			continue
		}
		var allowed map[string]struct{}
		if m.SubjectsAt != nil {
			subs := m.SubjectsAt(prevBar.BarEnd)
			allowed = make(map[string]struct{}, len(subs))
			for _, sub := range subs {
				if sub.Active && !sub.Suspended && sub.SubjectID != "" {
					allowed[sub.SubjectID] = struct{}{}
				}
			}
		}
		settle := cm.SettlementAt(tIdx, "")
		amb := cm.AmbiguousAt(tIdx)
		var seen map[string]struct{}
		numS := cm.NumSeries()
		for slot := 0; slot < numS; slot++ {
			if len(settle.RealPresent) <= slot || !settle.RealPresent[slot] {
				continue
			}
			subj := cm.SeriesSubject(slot)
			if subj == "" {
				continue
			}
			if allowed != nil {
				if _, isTrad := allowed[subj]; !isTrad {
					continue
				}
			}
			if len(amb) > 0 {
				if _, isAmb := amb[subj]; isAmb {
					continue
				}
			}
			if seen != nil {
				if _, dup := seen[subj]; dup {
					continue
				}
				seen[subj] = struct{}{}
			} else if len(amb) > 0 {
				seen = map[string]struct{}{subj: {}}
			}
			if cp, ok := settlementPositiveAt(settle.Close, settle.ClosePresent, slot); ok {
				bs := tbl.Intern(engine.TargetKey(subj, m.Market))
				e.slotClose = append(e.slotClose, position.SlotEntry{Slot: bs, Value: cp})
				if e.hasAdjFactor {
					if adj, okAdj := settlementPositiveAt(settle.AdjFactor, settle.AdjFactorPresent, slot); okAdj {
						e.slotAdj = append(e.slotAdj, position.SlotEntry{Slot: bs, Value: adj})
					}
				}
			}
		}
	}
	if len(e.slotClose) == 0 {
		return
	}
	e.limits.SeedSlots(prevBar.BarEnd, firstBar.BarEnd, e.slotClose, e.slotAdj)
}

// stepBookMaps 将当期已过滤的 map 行情与目标装载到 Book 复用的槽位缓冲并执行 Book.StepSlots。
func (e *Executor) stepBookMaps(
	prices, closePrices, adjFactors, amounts, funding map[string]float64,
	noBuy, noSell, suspended map[string]bool,
	decision engine.Decision,
	okBar bool,
	tradingDay string,
) position.Outcome {
	tbl := e.posBook.SlotTable()
	e.slotPrices = e.slotPrices[:0]
	for k, p := range prices {
		if p > 0 {
			e.slotPrices = append(e.slotPrices, position.SlotEntry{Slot: tbl.Intern(k), Value: p})
		}
	}
	hasClose := closePrices != nil
	e.slotClose = e.slotClose[:0]
	if hasClose {
		for k, p := range closePrices {
			if p > 0 {
				e.slotClose = append(e.slotClose, position.SlotEntry{Slot: tbl.Intern(k), Value: p})
			}
		}
	}
	e.slotAdj = e.slotAdj[:0]
	for k, a := range adjFactors {
		if a > 0 {
			e.slotAdj = append(e.slotAdj, position.SlotEntry{Slot: tbl.Intern(k), Value: a})
		}
	}
	e.slotTargets = e.slotTargets[:0]
	for _, target := range decision.Targets {
		s := tbl.Intern(engine.TargetKey(target.InstrumentID, target.Market))
		e.slotTargets = append(e.slotTargets, position.SlotTarget{
			Slot:   s,
			Weight: target.Weight.Float64(),
			Hold:   target.Hold,
		})
	}
	e.slotAmounts = e.slotAmounts[:0]
	for k, amt := range amounts {
		if amt >= 0 {
			if s, ok := tbl.Lookup(k); ok {
				e.slotAmounts = append(e.slotAmounts, position.SlotEntry{Slot: s, Value: amt})
			}
		}
	}
	hasFunding := funding != nil
	e.slotFunding = e.slotFunding[:0]
	if hasFunding {
		for k, r := range funding {
			if s, ok := tbl.Lookup(k); ok {
				e.slotFunding = append(e.slotFunding, position.SlotEntry{Slot: s, Value: r})
			}
		}
	}
	e.slotNoBuy = e.slotNoBuy[:0]
	for k, v := range noBuy {
		if v {
			if s, ok := tbl.Lookup(k); ok {
				e.slotNoBuy = append(e.slotNoBuy, s)
			}
		}
	}
	e.slotNoSell = e.slotNoSell[:0]
	for k, v := range noSell {
		if v {
			if s, ok := tbl.Lookup(k); ok {
				e.slotNoSell = append(e.slotNoSell, s)
			}
		}
	}
	e.slotSuspended = e.slotSuspended[:0]
	for k, v := range suspended {
		if v {
			if s, ok := tbl.Lookup(k); ok {
				e.slotSuspended = append(e.slotSuspended, s)
			}
		}
	}
	e.slotPairGroups = e.buildSlotPairGroups(tbl, decision, okBar)
	return e.posBook.StepSlots(position.SlotStep{
		Prices:        e.slotPrices,
		ClosePrices:   e.slotClose,
		HasClose:      hasClose,
		AdjFactors:    e.slotAdj,
		Amounts:       e.slotAmounts,
		NoBuySlots:    e.slotNoBuy,
		NoSellSlots:   e.slotNoSell,
		Targets:       e.slotTargets,
		Suspended:     e.slotSuspended,
		Funding:       e.slotFunding,
		HasFunding:    hasFunding,
		OK:            okBar,
		TrackCapacity: e.trackCapacity,
		TradingDay:    tradingDay,
		PairGroups:    e.slotPairGroups,
	})
}

// buildSlotPairGroups 汇总当期新建仓、在持调仓以及目标消失正在平仓的配对双腿槽位组（按 pairID 排序，确定性无冲突）。
func (e *Executor) buildSlotPairGroups(tbl *position.SlotTable, decision engine.Decision, okBar bool) [][2]uint32 {
	e.slotPairGroups = e.slotPairGroups[:0]
	if !okBar || len(e.pairs) == 0 {
		return nil
	}
	var activePairIDs map[string]bool
	var claimedSlots map[uint32]bool
	if decision.Status == engine.StatusOK {
		for _, tgt := range decision.Targets {
			if tgt.PairID == "" {
				continue
			}
			if activePairIDs == nil {
				activePairIDs = make(map[string]bool)
				claimedSlots = make(map[uint32]bool)
			}
			activePairIDs[tgt.PairID] = true
			if s, ok := tbl.Lookup(engine.TargetKey(tgt.InstrumentID, tgt.Market)); ok {
				claimedSlots[s] = true
			}
		}
	}
	e.pairIDBuf = e.pairIDBuf[:0]
	for pid := range e.pairs {
		e.pairIDBuf = append(e.pairIDBuf, pid)
	}
	sort.Strings(e.pairIDBuf)
	for _, pid := range e.pairIDBuf {
		legs := e.pairs[pid]
		if len(legs) != 2 {
			continue
		}
		s0, ok0 := tbl.Lookup(legs[0])
		s1, ok1 := tbl.Lookup(legs[1])
		if !ok0 || !ok1 || s0 == s1 {
			continue
		}
		if activePairIDs[pid] {
			e.slotPairGroups = append(e.slotPairGroups, [2]uint32{s0, s1})
			continue
		}
		// 目标已消失的配对：仅当至少一条腿仍在持仓中且两腿均未被新配对认领时加入同步平仓组。
		if claimedSlots[s0] || claimedSlots[s1] {
			continue
		}
		if e.posBook.HasHoldingSlot(s0) || e.posBook.HasHoldingSlot(s1) {
			e.slotPairGroups = append(e.slotPairGroups, [2]uint32{s0, s1})
		}
	}
	return e.slotPairGroups
}

// stripSuspended 返回去掉停牌标的键的价格映射；没有需要删除的键时直接原样返回（零分配）。
func stripSuspended(prices map[string]float64, suspended map[string]bool) map[string]float64 {
	if len(suspended) == 0 || len(prices) == 0 {
		return prices
	}
	var out map[string]float64
	for key := range suspended {
		if _, ok := prices[key]; ok {
			if out == nil {
				out = maps.Clone(prices)
			}
			delete(out, key)
		}
	}
	if out == nil {
		return prices
	}
	return out
}

// Settle 让持仓簿承接一期决策并产出纯内存 BarRecord 与 PendingMetric。
func (e *Executor) Settle(in SettleInput) (SettleResult, error) {
	ok := in.Decision.Status == engine.StatusOK
	var prevPositions map[string]PrevPosition
	if e.recordEvents {
		prevPositions = make(map[string]PrevPosition, len(e.posBook.Positions))
		for key, pos := range e.posBook.Positions {
			prevPositions[key] = PrevPosition{Quantity: pos.Quantity, LastPrice: pos.LastPrice}
		}
	}
	var (
		outcome         position.Outcome
		executed        bool
		eventFillPrices map[string]float64
		closeFillPrices map[string]float64
	)
	tradingDay := ""
	if e.dayKeyFn != nil {
		tradingDay = e.dayKeyFn(in.Bar.BarEnd)
	}
	amountsForBook := stripSuspended(in.Amounts, in.SuspendedKeys)
	rawCloseForLimits := stripSuspended(in.ClosePrices, in.SuspendedKeys)
	if e.fillMode == FillNextOpen {
		execDec := engine.Decision{Status: engine.StatusSkipped}
		if e.hasPending {
			execDec = e.pendingDec
		}
		execOK := execDec.Status == engine.StatusOK
		openPrices := in.OpenPrices
		if openPrices == nil {
			openPrices = map[string]float64{}
		}
		closePrices := in.ClosePrices
		if closePrices == nil {
			closePrices = map[string]float64{}
		}
		// 先剥离停牌前向填充价，再做配对半边冻结，确保停牌腿带填充价时对向存活腿同步冻结。
		openNoSusp := stripSuspended(openPrices, in.SuspendedKeys)
		closeNoSusp := stripSuspended(closePrices, in.SuspendedKeys)
		openForBook := e.FreezeHalfPricedPairs(execDec, openNoSusp)
		closeForBook := e.FreezeHalfPricedPairs(execDec, closeNoSusp)
		stepSuspended := pairSuspendedKeys(e.pairs, closeNoSusp, in.SuspendedKeys)
		noBuy, noSell := e.limits.LimitsFor(in.Bar.BarEnd, openForBook, in.AdjFactors, in.LimitPcts)
		outcome = e.stepBookMaps(openForBook, closeForBook, in.AdjFactors, amountsForBook, in.Funding, noBuy, noSell, stepSuspended, execDec, execOK, tradingDay)
		if outcome.Err != nil {
			return SettleResult{}, outcome.Err
		}
		executed = execOK || (outcome.Bankrupt && outcome.Turnover > 0)
		// RecordClose 使用未受配对冻结删键影响的收盘价，确保配对存活腿的前收仍准确更新。
		e.limits.RecordClose(rawCloseForLimits, in.AdjFactors)
		e.pendingTargets = append(e.pendingTargets[:0], in.Decision.Targets...)
		e.pendingDec = engine.Decision{
			Status:     in.Decision.Status,
			SkipReason: in.Decision.SkipReason,
			Targets:    e.pendingTargets,
		}
		e.hasPending = true
		if in.IsLastBar && ok {
			in.Decision.Summary.Notes = append(slices.Clone(in.Decision.Summary.Notes), "次根开盘成交（next_open）：本根为回放区间最后一根，目标权重因无次根开盘价未执行")
		}
		eventFillPrices = openForBook
		closeFillPrices = openForBook
		if len(outcome.CloseFlattened) > 0 {
			// 仅对收盘阶段爆仓强平的持仓按收盘价记平仓事件，同根开盘正常平掉的其他持仓仍保留开盘成交价。
			closeFillPrices = maps.Clone(openForBook)
			for _, key := range outcome.CloseFlattened {
				if p := closeForBook[key]; p > 0 {
					closeFillPrices[key] = p
				}
			}
		}
	} else {
		closeNoSusp := stripSuspended(in.ClosePrices, in.SuspendedKeys)
		closeForBook := e.FreezeHalfPricedPairs(in.Decision, closeNoSusp)
		stepSuspended := pairSuspendedKeys(e.pairs, closeNoSusp, in.SuspendedKeys)
		noBuy, noSell := e.limits.LimitsFor(in.Bar.BarEnd, closeForBook, in.AdjFactors, in.LimitPcts)
		outcome = e.stepBookMaps(closeForBook, nil, in.AdjFactors, amountsForBook, in.Funding, noBuy, noSell, stepSuspended, in.Decision, ok, tradingDay)
		if outcome.Err != nil {
			return SettleResult{}, outcome.Err
		}
		executed = ok
		e.limits.RecordClose(rawCloseForLimits, in.AdjFactors)
		eventFillPrices = closeForBook
		closeFillPrices = closeForBook
	}
	barReturn := 0.0
	if e.previousEquity > 0 {
		barReturn = outcome.EquityAfter/e.previousEquity - 1
	}
	e.previousEquity = outcome.EquityAfter

	var events []InstrumentEvent
	if e.recordEvents {
		var err error
		events, err = ExtractInstrumentEvents(in.Bar.BarEnd, prevPositions, e.posBook.Positions, eventFillPrices, closeFillPrices, outcome.Liquidated)
		if err != nil {
			return SettleResult{}, err
		}
	}
	var positions map[string]position.Holding
	if e.recordPositions {
		positions = make(map[string]position.Holding, len(e.posBook.Positions))
		for key, pos := range e.posBook.Positions {
			positions[key] = *pos
		}
	}
	frozen := e.posBook.FrozenCount()
	holdings := e.posBook.Holdings()
	return SettleResult{
		Bar: BarRecord{
			Bar:       in.Bar,
			Decision:  in.Decision,
			Outcome:   outcome,
			Cash:      e.posBook.Cash,
			BarReturn: barReturn,
			Holdings:  holdings,
			Frozen:    frozen,
			Params:    in.Params,
			Positions: positions,
			Events:    events,
		},
		Metric: PendingMetric{
			BarEnd:      in.Bar.BarEnd,
			OK:          ok,
			Executed:    executed,
			SkipReason:  in.Decision.SkipReason,
			Outcome:     outcome,
			Holdings:    holdings,
			ClosePrices: rawCloseForLimits,
			AdjFactors:  in.AdjFactors,
			Amounts:     in.Amounts,
		},
	}, nil
}

// SlotSettleInput 是非配对策略与策略池的槽位级全场景结算输入（同时覆盖 FillClose、FillNextOpen、涨跌停、复权、资金费、成交额容量、股票整手/T+1/平方根冲击与事件记录，零全市场 map 分配）。
type SlotSettleInput struct {
	Bar              period.PeriodBoundaries
	Decision         engine.Decision
	ClosePrices      []position.SlotEntry
	OpenPrices       []position.SlotEntry
	AdjFactors       []position.SlotEntry
	LimitPcts        []position.SlotEntry
	Amounts          []position.SlotEntry
	Funding          []position.SlotEntry
	HasFunding       bool
	SuspendedSlots   []uint32
	Targets          []position.SlotTarget // 可选：仅在 FillClose 且调用方已预映射 Targets 时直接使用
	BTCSpotPrice     float64
	BTCSwapPrice     float64
	Params           engine.ParamSet
	IsLastBar        bool
	SessionCalendar  bool
	CloneMetricSlots bool
}

func (e *Executor) stripSuspendedSlotSlice(src []position.SlotEntry, ep uint32, dst *[]position.SlotEntry) ([]position.SlotEntry, bool) {
	if len(src) == 0 {
		return src, false
	}
	hasSusp := false
	for _, entry := range src {
		if int(entry.Slot) < len(e.suspEpoch) && e.suspEpoch[entry.Slot] == ep {
			hasSusp = true
			break
		}
	}
	if !hasSusp {
		return src, false
	}
	buf := (*dst)[:0]
	for _, entry := range src {
		if int(entry.Slot) < len(e.suspEpoch) && e.suspEpoch[entry.Slot] == ep {
			continue
		}
		buf = append(buf, entry)
	}
	*dst = buf
	return buf, true
}

func (e *Executor) stripSuspendedForSettleSlots(
	suspended []uint32,
	closeIn, openIn, amtIn []position.SlotEntry,
) (closeOut, openOut, amtOut []position.SlotEntry, closeStripped bool) {
	if len(suspended) == 0 {
		return closeIn, openIn, amtIn, false
	}
	maxSlot := 0
	for _, s := range suspended {
		if int(s) >= maxSlot {
			maxSlot = int(s) + 1
		}
	}
	e.suspEpoch = growLimitSlice(e.suspEpoch, maxSlot)
	e.curSuspEp++
	if e.curSuspEp == 0 {
		clear(e.suspEpoch)
		e.curSuspEp = 1
	}
	ep := e.curSuspEp
	for _, s := range suspended {
		e.suspEpoch[s] = ep
	}
	closeOut, closeStripped = e.stripSuspendedSlotSlice(closeIn, ep, &e.cleanClose)
	openOut, _ = e.stripSuspendedSlotSlice(openIn, ep, &e.cleanOpen)
	amtOut, _ = e.stripSuspendedSlotSlice(amtIn, ep, &e.cleanAmounts)
	return closeOut, openOut, amtOut, closeStripped
}

// SettleSlots 在槽位数组上执行完整单期结算（覆盖 FillClose 与 FillNextOpen 及 v1.3.0 股票/冲击规则），与 Settle 逐位一致且零全市场 map 分配。
func (e *Executor) SettleSlots(in SlotSettleInput) (SettleResult, error) {
	ok := in.Decision.Status == engine.StatusOK
	var prevPositions map[string]PrevPosition
	if e.recordEvents {
		e.posBook.SyncPositions()
		prevPositions = make(map[string]PrevPosition, len(e.posBook.Positions))
		for key, pos := range e.posBook.Positions {
			prevPositions[key] = PrevPosition{Quantity: pos.Quantity, LastPrice: pos.LastPrice}
		}
	}

	tradingDay := ""
	if e.dayKeyFn != nil {
		tradingDay = e.dayKeyFn(in.Bar.BarEnd)
	}
	closeNoSusp, openNoSusp, amountsForBook, closeStripped := e.stripSuspendedForSettleSlots(
		in.SuspendedSlots, in.ClosePrices, in.OpenPrices, in.Amounts,
	)
	tbl := e.posBook.SlotTable()
	var (
		outcome  position.Outcome
		executed bool
	)
	if e.fillMode == FillNextOpen {
		execDec := engine.Decision{Status: engine.StatusSkipped}
		if e.hasPending {
			execDec = e.pendingDec
		}
		execOK := execDec.Status == engine.StatusOK
		noBuy, noSell := e.limits.LimitsForSlots(in.Bar.BarEnd, openNoSusp, in.AdjFactors, in.LimitPcts, e.slotNoBuy, e.slotNoSell)
		e.slotNoBuy, e.slotNoSell = noBuy, noSell
		e.slotTargets = e.slotTargets[:0]
		for _, target := range execDec.Targets {
			s := tbl.Intern(engine.TargetKey(target.InstrumentID, target.Market))
			e.slotTargets = append(e.slotTargets, position.SlotTarget{
				Slot:   s,
				Weight: target.Weight.Float64(),
				Hold:   target.Hold,
			})
		}
		outcome = e.posBook.StepSlots(position.SlotStep{
			Prices:        openNoSusp,
			ClosePrices:   closeNoSusp,
			HasClose:      true,
			AdjFactors:    in.AdjFactors,
			NoBuySlots:    noBuy,
			NoSellSlots:   noSell,
			Targets:       e.slotTargets,
			Suspended:     in.SuspendedSlots,
			Funding:       in.Funding,
			HasFunding:    in.HasFunding,
			Amounts:       amountsForBook,
			OK:            execOK,
			TrackCapacity: e.trackCapacity,
			TradingDay:    tradingDay,
		})
		if outcome.Err != nil {
			return SettleResult{}, outcome.Err
		}
		executed = execOK || (outcome.Bankrupt && outcome.Turnover > 0)
		e.limits.RecordCloseSlots(closeNoSusp, in.AdjFactors)
		e.pendingTargets = append(e.pendingTargets[:0], in.Decision.Targets...)
		e.pendingDec = engine.Decision{
			Status:     in.Decision.Status,
			SkipReason: in.Decision.SkipReason,
			Targets:    e.pendingTargets,
		}
		e.hasPending = true
		if in.IsLastBar && ok {
			in.Decision.Summary.Notes = append(slices.Clone(in.Decision.Summary.Notes), "次根开盘成交（next_open）：本根为回放区间最后一根，目标权重因无次根开盘价未执行")
		}
	} else {
		noBuy, noSell := e.limits.LimitsForSlots(in.Bar.BarEnd, closeNoSusp, in.AdjFactors, in.LimitPcts, e.slotNoBuy, e.slotNoSell)
		e.slotNoBuy, e.slotNoSell = noBuy, noSell
		targets := in.Targets
		if targets == nil {
			e.slotTargets = e.slotTargets[:0]
			for _, target := range in.Decision.Targets {
				s := tbl.Intern(engine.TargetKey(target.InstrumentID, target.Market))
				e.slotTargets = append(e.slotTargets, position.SlotTarget{
					Slot:   s,
					Weight: target.Weight.Float64(),
					Hold:   target.Hold,
				})
			}
			targets = e.slotTargets
		}
		outcome = e.posBook.StepSlots(position.SlotStep{
			Prices:        closeNoSusp,
			AdjFactors:    in.AdjFactors,
			NoBuySlots:    noBuy,
			NoSellSlots:   noSell,
			Targets:       targets,
			Suspended:     in.SuspendedSlots,
			Funding:       in.Funding,
			HasFunding:    in.HasFunding,
			Amounts:       amountsForBook,
			OK:            ok,
			TrackCapacity: e.trackCapacity,
			TradingDay:    tradingDay,
		})
		if outcome.Err != nil {
			return SettleResult{}, outcome.Err
		}
		executed = ok
		e.limits.RecordCloseSlots(closeNoSusp, in.AdjFactors)
	}

	barReturn := 0.0
	if e.previousEquity > 0 {
		barReturn = outcome.EquityAfter/e.previousEquity - 1
	}
	e.previousEquity = outcome.EquityAfter

	var events []InstrumentEvent
	if e.recordEvents {
		e.posBook.SyncPositions()
		var err error
		events, err = ExtractInstrumentEventsFromBook(in.Bar.BarEnd, prevPositions, e.posBook, outcome.CloseFlattened, outcome.Liquidated)
		if err != nil {
			return SettleResult{}, err
		}
	}
	var positions map[string]position.Holding
	if e.recordPositions {
		e.posBook.SyncPositions()
		positions = make(map[string]position.Holding, len(e.posBook.Positions))
		for key, pos := range e.posBook.Positions {
			positions[key] = *pos
		}
	}
	frozen := e.posBook.FrozenCount()
	holdings := e.posBook.Holdings()

	var (
		capSample float64
		hasCap    bool
	)
	capTraded := outcome.TradedByKey
	if len(outcome.RawTradedByKey) > 0 {
		capTraded = outcome.RawTradedByKey
	}
	if outcome.EquityBefore > 0 && len(capTraded) > 0 && len(amountsForBook) > 0 {
		capSample, hasCap = BarCapacitySampleFromBook(outcome.EquityBefore, capTraded, e.posBook, true)
	}

	pm := PendingMetric{
		BarEnd:       in.Bar.BarEnd,
		OK:           ok,
		Executed:     executed,
		SkipReason:   in.Decision.SkipReason,
		Outcome:      outcome,
		Holdings:     holdings,
		btcSpotPrice: in.BTCSpotPrice,
		btcSwapPrice: in.BTCSwapPrice,
		capSample:    capSample,
		hasCapSample: hasCap,
	}
	if in.SessionCalendar {
		closeSlots := closeNoSusp
		adjSlots := in.AdjFactors
		if in.CloneMetricSlots || closeStripped {
			closeSlots = slices.Clone(closeSlots)
		}
		if in.CloneMetricSlots {
			adjSlots = slices.Clone(adjSlots)
		}
		pm.slotTable = tbl
		pm.closeSlots = closeSlots
		pm.adjSlots = adjSlots
	}

	return SettleResult{
		Bar: BarRecord{
			Bar:       in.Bar,
			Decision:  in.Decision,
			Outcome:   outcome,
			Cash:      e.posBook.Cash,
			BarReturn: barReturn,
			Holdings:  holdings,
			Frozen:    frozen,
			Params:    in.Params,
			Positions: positions,
			Events:    events,
		},
		Metric: pm,
	}, nil
}

// ExtractInstrumentEventsFromBook 直接从持仓簿当期槽位价格缓存提取仓位变化事件（零全市场价格 map 分配，与 ExtractInstrumentEvents 逐位一致）。
func ExtractInstrumentEventsFromBook(
	barEnd time.Time,
	prev map[string]PrevPosition,
	book *position.Book,
	closeFlattenedKeys []string,
	liquidatedKeys []string,
) ([]InstrumentEvent, error) {
	curr := book.Positions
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
	var flattened map[string]struct{}
	if len(closeFlattenedKeys) > 0 {
		flattened = make(map[string]struct{}, len(closeFlattenedKeys))
		for _, k := range closeFlattenedKeys {
			flattened[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	events := make([]InstrumentEvent, 0)
	for _, key := range keys {
		prevPos := prev[key]
		currPos := curr[key]
		prevRawQty := prevPos.Quantity
		var currRawQty float64
		if currPos != nil {
			currRawQty = currPos.Quantity
		}
		_, isLiquidated := liquidated[key]
		action := DeriveInstrumentAction(prevRawQty, currRawQty, isLiquidated)
		if action == "" {
			continue
		}
		instrumentID, market := engine.SplitTargetKey(key)
		if instrumentID == "" || market == "" {
			return nil, fmt.Errorf("回放持仓键 %q 缺少市场后缀", key)
		}
		_, isFlattened := flattened[key]
		fillP, closeFillP := book.ExecPricesOfKey(key, isFlattened)
		var price, value float64
		switch action {
		case EventLiquidated:
			price = prevPos.LastPrice
		case EventOpenLong, EventOpenShort, EventReverseLongToShort, EventReverseShortToLong:
			if fillP > 0 {
				price = fillP
				value = Round8(currPos.Quantity * fillP)
			} else {
				price = currPos.LastPrice
				value = Round8(currPos.Value)
			}
		case EventCloseLong, EventCloseShort:
			if closeFillP > 0 {
				price = closeFillP
			} else {
				price = prevPos.LastPrice
			}
		}
		events = append(events, InstrumentEvent{
			Market:       market,
			InstrumentID: instrumentID,
			BarEndTime:   barEnd,
			Action:       action,
			PrevQuantity: FormatEventQuantity(prevRawQty),
			Quantity:     FormatEventQuantity(currRawQty),
			Price:        price,
			Value:        value,
		})
	}
	return events, nil
}

// settleSlotClose 是单段收盘成交且无需事件/快照/涨跌停/成交额/配对时的零 map 分配结算快路径。
func (e *Executor) settleSlotClose(
	bar period.PeriodBoundaries,
	decision engine.Decision,
	prices []position.SlotEntry,
	adjFactors []position.SlotEntry,
	funding []position.SlotEntry,
	hasFunding bool,
	suspended []uint32,
	targets []position.SlotTarget,
	btcSpotPrice float64,
	btcSwapPrice float64,
	params engine.ParamSet,
) (SettleResult, error) {
	ok := decision.Status == engine.StatusOK
	tradingDay := ""
	if e.dayKeyFn != nil {
		tradingDay = e.dayKeyFn(bar.BarEnd)
	}
	outcome := e.posBook.StepSlots(position.SlotStep{
		Prices:        prices,
		AdjFactors:    adjFactors,
		Targets:       targets,
		Suspended:     suspended,
		Funding:       funding,
		HasFunding:    hasFunding,
		OK:            ok,
		TrackCapacity: e.trackCapacity,
		TradingDay:    tradingDay,
	})
	if outcome.Err != nil {
		return SettleResult{}, outcome.Err
	}
	barReturn := 0.0
	if e.previousEquity > 0 {
		barReturn = outcome.EquityAfter/e.previousEquity - 1
	}
	e.previousEquity = outcome.EquityAfter
	frozen := e.posBook.FrozenCount()
	holdings := e.posBook.Holdings()
	return SettleResult{
		Bar: BarRecord{
			Bar:       bar,
			Decision:  decision,
			Outcome:   outcome,
			Cash:      e.posBook.Cash,
			BarReturn: barReturn,
			Holdings:  holdings,
			Frozen:    frozen,
			Params:    params,
		},
		Metric: PendingMetric{
			BarEnd:       bar.BarEnd,
			OK:           ok,
			Executed:     ok,
			SkipReason:   decision.SkipReason,
			Outcome:      outcome,
			Holdings:     holdings,
			btcSpotPrice: btcSpotPrice,
			btcSwapPrice: btcSwapPrice,
		},
	}, nil
}

// pairSuspendedKeys 在停牌集合的基础上，把因配对另一条腿停牌而被伴随冻结的有价腿也纳入停牌集合，
// 防止连续停牌超过清算阈值时存活腿被单边强平、破坏配对同进同退语义；若另一条腿自身也无价（非停牌退市）则不保护。
func pairSuspendedKeys(pairs map[string][]string, pricedWithoutSuspended map[string]float64, suspended map[string]bool) map[string]bool {
	if len(suspended) == 0 || len(pairs) == 0 {
		return suspended
	}
	var expanded map[string]bool
	for _, legs := range pairs {
		hasSuspendedLeg := false
		for _, leg := range legs {
			if suspended[leg] {
				hasSuspendedLeg = true
				break
			}
		}
		if !hasSuspendedLeg {
			continue
		}
		for _, leg := range legs {
			if suspended[leg] {
				continue
			}
			if p := pricedWithoutSuspended[leg]; p > 0 {
				if expanded == nil {
					expanded = maps.Clone(suspended)
				}
				expanded[leg] = true
			}
		}
	}
	if expanded == nil {
		return suspended
	}
	return expanded
}

// FreezeHalfPricedPairs 让配对同进同退：一条腿本根没有价格时，另一条腿也按没有价格处理。在持的两条腿一起停在最后一次都有价的
// 那一根，恢复后一起结算；一直不恢复时缺价根数相同，由持仓簿在同一根按停住的价格一起清算。要新开的一对两条腿都不开。
// 否则先下架的一条腿停在最后价、另一条腿照常涨跌，会算出对冲里并不存在的盈亏。
// 配对记录只增不减：目标里没有了但缺价平不掉的一对，还要停到恢复或清算；同一个（标的，市场）只属于一对，平掉之后留着也没有影响。
// 不原地修改入参 prices：仅在实际需要删键时返回拷贝，以免污染涨跌停前收记录。
func (e *Executor) FreezeHalfPricedPairs(decision engine.Decision, prices map[string]float64) map[string]float64 {
	if decision.Status == engine.StatusOK {
		legs := make(map[string][]string)
		for _, target := range decision.Targets {
			if target.PairID != "" {
				legs[target.PairID] = append(legs[target.PairID], engine.TargetKey(target.InstrumentID, target.Market))
			}
		}
		maps.Copy(e.pairs, legs)
	}
	out := prices
	cloned := false
	for _, legs := range e.pairs {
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

// ExtractInstrumentEvents 对比调仓前后持仓与缺价清算列表，仅记录仓位状态变化（开仓、平仓、反手、缺价清算），不记录持仓期间的加减仓。
func ExtractInstrumentEvents(barEnd time.Time, prev map[string]PrevPosition, curr map[string]*position.Holding, fillPrices, closeFillPrices map[string]float64, liquidatedKeys []string) ([]InstrumentEvent, error) {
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
	events := make([]InstrumentEvent, 0)
	for _, key := range keys {
		prevPos := prev[key]
		currPos := curr[key]
		prevRawQty := prevPos.Quantity
		var currRawQty float64
		if currPos != nil {
			currRawQty = currPos.Quantity
		}
		_, isLiquidated := liquidated[key]
		action := DeriveInstrumentAction(prevRawQty, currRawQty, isLiquidated)
		if action == "" {
			continue
		}
		instrumentID, market := engine.SplitTargetKey(key)
		if instrumentID == "" || market == "" {
			return nil, fmt.Errorf("回放持仓键 %q 缺少市场后缀", key)
		}
		var price, value float64
		switch action {
		case EventLiquidated:
			price = prevPos.LastPrice
		case EventOpenLong, EventOpenShort, EventReverseLongToShort, EventReverseShortToLong:
			if p := fillPrices[key]; p > 0 {
				price = p
				value = Round8(currPos.Quantity * p)
			} else {
				price = currPos.LastPrice
				value = Round8(currPos.Value)
			}
		case EventCloseLong, EventCloseShort:
			if p := closeFillPrices[key]; p > 0 {
				price = p
			} else {
				price = prevPos.LastPrice
			}
		}
		events = append(events, InstrumentEvent{
			Market:       market,
			InstrumentID: instrumentID,
			BarEndTime:   barEnd,
			Action:       action,
			PrevQuantity: FormatEventQuantity(prevRawQty),
			Quantity:     FormatEventQuantity(currRawQty),
			Price:        price,
			Value:        value,
		})
	}
	return events, nil
}

// DeriveInstrumentAction 按调仓前后数量与清算状态推导仓位变动事件动作。
func DeriveInstrumentAction(prevQty, currQty float64, liquidated bool) string {
	if liquidated && prevQty != 0 {
		return EventLiquidated
	}
	switch {
	case prevQty == 0 && currQty > 0:
		return EventOpenLong
	case prevQty == 0 && currQty < 0:
		return EventOpenShort
	case prevQty > 0 && currQty == 0:
		return EventCloseLong
	case prevQty < 0 && currQty == 0:
		return EventCloseShort
	case prevQty > 0 && currQty < 0:
		return EventReverseLongToShort
	case prevQty < 0 && currQty > 0:
		return EventReverseShortToLong
	default:
		return ""
	}
}
