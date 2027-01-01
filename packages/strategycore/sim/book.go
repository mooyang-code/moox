package sim

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/ledger"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// PrevPosition 是调仓前的单标的持仓数量与最后估值价，供 ExtractInstrumentEvents 推导开平仓/反手/清算事件。
type PrevPosition struct {
	Quantity  float64
	LastPrice float64
}

// SettleInput 是账本承接单期决策所需的行情与上下文输入。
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

// SettleResult 是 Book.Settle 的单期结算产出（不含任何持久化或 JSON 编码）。
type SettleResult struct {
	Bar    BarRecord
	Metric PendingMetric
}

// Book 是纯内存仿真账本封装：维护模拟账本、next_open 挂单、涨跌停前收追踪与配对半边缺价冻结，
// 不依赖 store、SQLite 或 trigger 编码。单策略与策略池仿真共用。
type Book struct {
	resolved        frame.Resolved
	ledger          *ledger.Ledger
	fillMode        string
	hasAdjFactor    bool
	recordEvents    bool
	recordPositions bool
	trackCapacity   bool
	limits          *PriceLimitTracker
	hasPending      bool
	pendingDec      engine.Decision
	pendingTargets  []engine.Target
	pairs           map[string][]string
	previousEquity  float64

	// 槽位级账本步进复用缓冲（避免每根构造 DecisionTargets / HeldKeys 等中间映射与切片）。
	densePrices    []ledger.DenseEntry
	denseClose     []ledger.DenseEntry
	denseAdj       []ledger.DenseEntry
	denseFunding   []ledger.DenseEntry
	denseTargets   []ledger.DenseTarget
	denseNoBuy     []uint32
	denseNoSell    []uint32
	denseSuspended []uint32
}

// NewBook 构造纯内存仿真账本封装。
func NewBook(resolved frame.Resolved, duration time.Duration, opts Options) *Book {
	initialEquity := opts.initialEquity()
	book := ledger.NewLedger(initialEquity, opts.SpotFeeBps, opts.SwapFeeBps, opts.liquidateAfter())
	book.SlippageRate = opts.SlippageBps / 10000
	book.RebalanceThreshold = opts.RebalanceThreshold
	recordEvents := opts.RecordBars || opts.RecordEvents || opts.OnBar != nil
	recordPositions := (opts.RecordBars || opts.OnBar != nil) && !opts.CompactBars
	if !recordEvents && !recordPositions {
		book.SetDenseMode(true)
	}
	var limits *PriceLimitTracker
	if opts.HasLimitPct {
		limits = NewPriceLimitTracker(resolved.Calendar, resolved.Bar, duration)
	}
	return &Book{
		resolved:        resolved,
		ledger:          book,
		fillMode:        opts.fillMode(),
		hasAdjFactor:    opts.HasAdjFactor,
		recordEvents:    recordEvents,
		recordPositions: recordPositions,
		trackCapacity:   opts.HasAmount || recordEvents || recordPositions,
		limits:          limits,
		pairs:           map[string][]string{},
		previousEquity:  initialEquity,
	}
}

// Ledger 返回底层模拟账本（供只读检查或序列化快照；若处于稠密跳过 map 同步模式则先物化 Positions 与 FundingBasis）。
func (b *Book) Ledger() *ledger.Ledger {
	b.ledger.SyncPositions()
	return b.ledger
}

// SeedPreviousDay 用首根 bar 的前一根预热涨跌停前收与复权因子（动态标的状态模式下过滤非可交易脏行）。
func (b *Book) SeedPreviousDay(firstBar period.PeriodBoundaries, markets []Market, segments map[string]MarketSegment) {
	if b.limits == nil || firstBar.PreviousStart.IsZero() {
		return
	}
	prevBar, err := period.FromStorageStart(b.resolved.Calendar, b.resolved.Bar, firstBar.PreviousStart)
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
	if b.hasAdjFactor {
		adjs = filterValuesWithTradable(tradable, BarColumn(markets, segments, prevKey, "adj_factor"))
	}
	b.limits.Seed(prevBar.BarEnd, firstBar.BarEnd, closes, adjs)
}

// stepLedgerMaps 将当期已过滤的 map 行情与目标装载到 Book 复用的槽位缓冲并执行 Ledger.StepDense。
func (b *Book) stepLedgerMaps(prices, closePrices, adjFactors, funding map[string]float64, noBuy, noSell, suspended map[string]bool, decision engine.Decision, okBar bool) ledger.Outcome {
	tbl := b.ledger.SlotTable()
	b.densePrices = b.densePrices[:0]
	for k, p := range prices {
		if p > 0 {
			b.densePrices = append(b.densePrices, ledger.DenseEntry{Slot: tbl.Intern(k), Value: p})
		}
	}
	hasClose := closePrices != nil
	b.denseClose = b.denseClose[:0]
	if hasClose {
		for k, p := range closePrices {
			if p > 0 {
				b.denseClose = append(b.denseClose, ledger.DenseEntry{Slot: tbl.Intern(k), Value: p})
			}
		}
	}
	b.denseAdj = b.denseAdj[:0]
	for k, a := range adjFactors {
		if a > 0 {
			b.denseAdj = append(b.denseAdj, ledger.DenseEntry{Slot: tbl.Intern(k), Value: a})
		}
	}
	hasFunding := funding != nil
	b.denseFunding = b.denseFunding[:0]
	if hasFunding {
		for k, r := range funding {
			if s, ok := tbl.Lookup(k); ok {
				b.denseFunding = append(b.denseFunding, ledger.DenseEntry{Slot: s, Value: r})
			}
		}
	}
	b.denseNoBuy = b.denseNoBuy[:0]
	for k, v := range noBuy {
		if v {
			if s, ok := tbl.Lookup(k); ok {
				b.denseNoBuy = append(b.denseNoBuy, s)
			}
		}
	}
	b.denseNoSell = b.denseNoSell[:0]
	for k, v := range noSell {
		if v {
			if s, ok := tbl.Lookup(k); ok {
				b.denseNoSell = append(b.denseNoSell, s)
			}
		}
	}
	b.denseSuspended = b.denseSuspended[:0]
	for k, v := range suspended {
		if v {
			if s, ok := tbl.Lookup(k); ok {
				b.denseSuspended = append(b.denseSuspended, s)
			}
		}
	}
	b.denseTargets = b.denseTargets[:0]
	for _, target := range decision.Targets {
		s := tbl.Intern(engine.TargetKey(target.InstrumentID, target.Market))
		b.denseTargets = append(b.denseTargets, ledger.DenseTarget{
			Slot:   s,
			Weight: target.Weight.Float64(),
			Hold:   target.Hold,
		})
	}
	return b.ledger.StepDense(ledger.DenseStep{
		Prices:        b.densePrices,
		ClosePrices:   b.denseClose,
		HasClose:      hasClose,
		AdjFactors:    b.denseAdj,
		NoBuySlots:    b.denseNoBuy,
		NoSellSlots:   b.denseNoSell,
		Targets:       b.denseTargets,
		Suspended:     b.denseSuspended,
		Funding:       b.denseFunding,
		HasFunding:    hasFunding,
		OK:            okBar,
		TrackCapacity: b.trackCapacity,
	})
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

// Settle 让账本承接一期决策并产出纯内存 BarRecord 与 PendingMetric。
func (b *Book) Settle(in SettleInput) (SettleResult, error) {
	ok := in.Decision.Status == engine.StatusOK
	var prevPositions map[string]PrevPosition
	if b.recordEvents {
		prevPositions = make(map[string]PrevPosition, len(b.ledger.Positions))
		for key, pos := range b.ledger.Positions {
			prevPositions[key] = PrevPosition{Quantity: pos.Quantity, LastPrice: pos.LastPrice}
		}
	}
	var (
		outcome         ledger.Outcome
		executed        bool
		eventFillPrices map[string]float64
		closeFillPrices map[string]float64
	)
	rawCloseForLimits := stripSuspended(in.ClosePrices, in.SuspendedKeys)
	if b.fillMode == FillNextOpen {
		execDec := engine.Decision{Status: engine.StatusSkipped}
		if b.hasPending {
			execDec = b.pendingDec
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
		openForLedger := b.FreezeHalfPricedPairs(execDec, openNoSusp)
		closeForLedger := b.FreezeHalfPricedPairs(execDec, closeNoSusp)
		stepSuspended := pairSuspendedKeys(b.pairs, closeNoSusp, in.SuspendedKeys)
		noBuy, noSell := b.limits.LimitsFor(in.Bar.BarEnd, openForLedger, in.AdjFactors, in.LimitPcts)
		outcome = b.stepLedgerMaps(openForLedger, closeForLedger, in.AdjFactors, in.Funding, noBuy, noSell, stepSuspended, execDec, execOK)
		executed = execOK || (outcome.Bankrupt && outcome.Turnover > 0)
		// RecordClose 使用未受配对冻结删键影响的收盘价，确保配对存活腿的前收仍准确更新。
		b.limits.RecordClose(rawCloseForLimits, in.AdjFactors)
		b.pendingTargets = append(b.pendingTargets[:0], in.Decision.Targets...)
		b.pendingDec = engine.Decision{
			Status:     in.Decision.Status,
			SkipReason: in.Decision.SkipReason,
			Targets:    b.pendingTargets,
		}
		b.hasPending = true
		if in.IsLastBar && ok {
			in.Decision.Summary.Notes = append(slices.Clone(in.Decision.Summary.Notes), "次根开盘成交（next_open）：本根为回放区间最后一根，目标权重因无次根开盘价未执行")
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
		closeNoSusp := stripSuspended(in.ClosePrices, in.SuspendedKeys)
		closeForLedger := b.FreezeHalfPricedPairs(in.Decision, closeNoSusp)
		stepSuspended := pairSuspendedKeys(b.pairs, closeNoSusp, in.SuspendedKeys)
		noBuy, noSell := b.limits.LimitsFor(in.Bar.BarEnd, closeForLedger, in.AdjFactors, in.LimitPcts)
		outcome = b.stepLedgerMaps(closeForLedger, nil, in.AdjFactors, in.Funding, noBuy, noSell, stepSuspended, in.Decision, ok)
		executed = ok
		b.limits.RecordClose(rawCloseForLimits, in.AdjFactors)
		eventFillPrices = closeForLedger
		closeFillPrices = closeForLedger
	}
	barReturn := 0.0
	if b.previousEquity > 0 {
		barReturn = outcome.EquityAfter/b.previousEquity - 1
	}
	b.previousEquity = outcome.EquityAfter

	var events []InstrumentEvent
	if b.recordEvents {
		var err error
		events, err = ExtractInstrumentEvents(in.Bar.BarEnd, prevPositions, b.ledger.Positions, eventFillPrices, closeFillPrices, outcome.Liquidated)
		if err != nil {
			return SettleResult{}, err
		}
	}
	var positions map[string]ledger.Position
	if b.recordPositions {
		positions = make(map[string]ledger.Position, len(b.ledger.Positions))
		for key, pos := range b.ledger.Positions {
			positions[key] = *pos
		}
	}
	frozen := b.ledger.FrozenCount()
	holdings := b.ledger.Holdings()
	return SettleResult{
		Bar: BarRecord{
			Bar:       in.Bar,
			Decision:  in.Decision,
			Outcome:   outcome,
			Cash:      b.ledger.Cash,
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

// settleDenseClose 是单段收盘成交且无需事件/快照/涨跌停/成交额/配对时的零 map 分配结算快路径。
func (b *Book) settleDenseClose(
	bar period.PeriodBoundaries,
	decision engine.Decision,
	prices []ledger.DenseEntry,
	adjFactors []ledger.DenseEntry,
	funding []ledger.DenseEntry,
	hasFunding bool,
	suspended []uint32,
	targets []ledger.DenseTarget,
	btcSpotPrice float64,
	btcSwapPrice float64,
	params engine.ParamSet,
) SettleResult {
	ok := decision.Status == engine.StatusOK
	outcome := b.ledger.StepDense(ledger.DenseStep{
		Prices:        prices,
		AdjFactors:    adjFactors,
		Targets:       targets,
		Suspended:     suspended,
		Funding:       funding,
		HasFunding:    hasFunding,
		OK:            ok,
		TrackCapacity: b.trackCapacity,
	})
	barReturn := 0.0
	if b.previousEquity > 0 {
		barReturn = outcome.EquityAfter/b.previousEquity - 1
	}
	b.previousEquity = outcome.EquityAfter
	frozen := b.ledger.FrozenCount()
	holdings := b.ledger.Holdings()
	return SettleResult{
		Bar: BarRecord{
			Bar:       bar,
			Decision:  decision,
			Outcome:   outcome,
			Cash:      b.ledger.Cash,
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
	}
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
// 那一根，恢复后一起结算；一直不恢复时缺价根数相同，由账本在同一根按停住的价格一起清算。要新开的一对两条腿都不开。
// 否则先下架的一条腿停在最后价、另一条腿照常涨跌，会算出对冲里并不存在的盈亏。
// 配对记录只增不减：目标里没有了但缺价平不掉的一对，还要停到恢复或清算；同一个（标的，市场）只属于一对，平掉之后留着也没有影响。
// 不原地修改入参 prices：仅在实际需要删键时返回拷贝，以免污染涨跌停前收记录。
func (b *Book) FreezeHalfPricedPairs(decision engine.Decision, prices map[string]float64) map[string]float64 {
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

// ExtractInstrumentEvents 对比调仓前后持仓与缺价清算列表，仅记录仓位状态变化（开仓、平仓、反手、缺价清算），不记录持仓期间的加减仓。
func ExtractInstrumentEvents(barEnd time.Time, prev map[string]PrevPosition, curr map[string]*ledger.Position, fillPrices, closeFillPrices map[string]float64, liquidatedKeys []string) ([]InstrumentEvent, error) {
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
