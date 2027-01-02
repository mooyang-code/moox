package sim

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/pool"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

// PoolMember 描述策略池仿真中的一个成员及其市场/程序元信息。
type PoolMember struct {
	ID       string
	Resolved frame.Resolved
	Program  *dsl.Program
	Markets  []Market
}

// PoolStepInput 是纯内存策略池单期推进（StepPool）的输入。
type PoolStepInput struct {
	Config        pool.Config
	Resolved      frame.Resolved
	Members       []PoolMember
	Membership    frame.Membership
	FundingColumn string
	PricesMarkets []Market
	// MemberSegments 按 member.ID → market → MarketSegment 给出每个成员的本段输入。
	MemberSegments map[string]map[string]MarketSegment
	// PoolSegments 按 market → MarketSegment 给出池级估值/资金费所用的本段行情。
	PoolSegments map[string]MarketSegment
	Bar          period.PeriodBoundaries
	State        engine.State
	// Explain 控制各成员是否产出逐标的展示明细（仅在 EvaluateBarFn 为空时生效）。
	Explain bool
	// Sessions 可选按 member.ID 复用的高速求值会话（仅在 EvaluateBarFn 为空时生效）。
	Sessions map[string]*engine.EvalSession
	// EvaluateBarFn 非空时替换默认 EvaluateBar（测试注入故障用）。
	EvaluateBarFn EvaluateBarFunc
}

// StepPool 执行策略池单期纯内存推进：逐个求值所有成员、按池收盘价与资金费率调用 pool.Step，
// 返回合成后的池决策、当期可交易收盘价与资金费率（线上预热、策略池回放与离线仿真共用）。
func StepPool(ctx context.Context, in PoolStepInput) (engine.Decision, map[string]float64, map[string]float64, error) {
	results := make([]pool.MemberResult, 0, len(in.Members))
	for _, member := range in.Members {
		var (
			decision engine.Decision
			err      error
		)
		if in.EvaluateBarFn != nil {
			decision, _, err = in.EvaluateBarFn(ctx, member.Program, member.Resolved, member.Markets, in.Membership, in.MemberSegments[member.ID], in.Bar, in.State.Members[member.ID])
		} else {
			var session *engine.EvalSession
			if in.Sessions != nil {
				session = in.Sessions[member.ID]
			}
			decision, _, _, err = EvaluateBarWithOptions(ctx, member.Program, member.Resolved, member.Markets, in.Membership, in.MemberSegments[member.ID], in.Bar, in.State.Members[member.ID], engine.EvaluateOptions{
				Explain: in.Explain,
				Session: session,
			})
		}
		if err != nil {
			return engine.Decision{}, nil, nil, fmt.Errorf("成员 %s：%w", member.ID, err)
		}
		results = append(results, pool.MemberResult{ID: member.ID, Decision: &decision})
	}
	key := in.Bar.StorageStart.Unix()
	tradable, suspended := dynamicMarketState(in.PricesMarkets, in.Bar.BarEnd)
	prices := stripSuspended(filterValuesWithTradable(tradable, BarPrices(in.PricesMarkets, in.PoolSegments, key)), suspended)
	funding := filterValuesWithTradable(tradable, BarFunding(in.PricesMarkets, in.PoolSegments, key, in.FundingColumn))
	decision, err := pool.Step(in.Config, in.State, pool.Input{
		BarIndex:  in.Bar.BarIndex,
		Prices:    prices,
		Funding:   funding,
		Suspended: suspended,
		Members:   results,
	})
	if err != nil {
		return engine.Decision{}, nil, nil, fmt.Errorf("%s：%w", period.BarEndLabel(in.Resolved.Calendar, in.Resolved.Bar, in.Bar.BarEnd), err)
	}
	return decision, prices, funding, nil
}

// PoolSegmentLoader 允许线上编排层注入跨成员共享读取与协同换代跟随的分段加载器；
// 返回本段各成员分片、池级合并分片以及可选的截短终点。
type PoolSegmentLoader func(ctx context.Context, segment []period.PeriodBoundaries) (memberSegments map[string]map[string]MarketSegment, poolSegments map[string]MarketSegment, end time.Time, err error)

// PoolColumnarSegmentLoader 是策略池的列式分段加载器（零 RangeRows 行映射）。
type PoolColumnarSegmentLoader func(ctx context.Context, segment []period.PeriodBoundaries) (memberMarkets map[string]map[string]ColumnarMarketSource, poolMarkets map[string][]ColumnarMarketSource, end time.Time, err error)

// PoolRunRequest 是纯内存策略池全区间仿真的输入（线上回放、离线研究与对照测试共用）。
type PoolRunRequest struct {
	Config        pool.Config
	Resolved      frame.Resolved
	Members       []PoolMember
	PricesMarkets []Market
	Bars          []period.PeriodBoundaries
	// MemberSources 按 member.ID 给出各成员的 BarSource（SegmentLoader 与 MemberColumnarSources 均为空时必填）。
	MemberSources map[string]BarSource
	// MemberColumnarSources 按 member.ID 给出各成员的列式数据源（非空或 MemberSources 自身实现 ColumnarBarSource 时全程走列式高速通路）。
	MemberColumnarSources map[string]ColumnarBarSource
	// PoolPricesSource 可选：显式指定池级估值/成交行情源；为空时合并全部成员的同市场行情行。
	PoolPricesSource BarSource
	// PoolPricesColumnarSource 可选：显式指定池级列式估值/成交行情源；为空时直接跨成员列式视图合并结算列。
	PoolPricesColumnarSource ColumnarBarSource
	// SegmentLoader 可选：替代默认的逐成员 MemberSources 加载（供线上回放复用 readerGroup 协同换代）。
	SegmentLoader PoolSegmentLoader
	// ColumnarSegmentLoader 可选：替代默认的逐成员列式加载。
	ColumnarSegmentLoader PoolColumnarSegmentLoader
	Membership            frame.Membership
	State                 engine.State
	Options               Options
	// Accumulator 非空时复用调用方预置的绩效累计器；为空时自动构造。
	Accumulator *Accumulator
	// Abort 在每段读取完成后调用，返回非空错误时提前退出。
	Abort func(context.Context) error
	// OnSegmentFlush 非空时在每段结束与报错退出前调用，落盘成功后才将本段指标喂给 Accumulator；不得与 EarlyStop 同用。
	OnSegmentFlush func(context.Context) error
	// OnFlushError 在段内出错后兜底刷盘失败时回调。
	OnFlushError  func(context.Context, error)
	EvaluateBarFn EvaluateBarFunc
}

type poolColumnarScratch struct {
	prices           map[string]float64
	funding          map[string]float64
	suspended        map[string]bool
	tradableByMkt    []map[string]struct{}
	slotClose        []position.SlotEntry
	slotOpen         []position.SlotEntry
	slotAdj          []position.SlotEntry
	slotLimitPcts    []position.SlotEntry
	slotAmounts      []position.SlotEntry
	slotFunding      []position.SlotEntry
	slotSuspended    []uint32
	btcSpotPrice     float64
	btcSwapPrice     float64
	epoch            uint32
	seenCloseEp      []uint32
	seenOpenEp       []uint32
	seenAdjEp        []uint32
	seenLimitEp      []uint32
	seenAmtPrimaryEp []uint32
	seenAmtAltEp     []uint32
	amtSlotPos       []int
	seenFundEp       []uint32
}

func newPoolColumnarScratch(numMkts int, hasFunding bool) *poolColumnarScratch {
	s := &poolColumnarScratch{
		prices:        make(map[string]float64, 128),
		suspended:     make(map[string]bool),
		tradableByMkt: make([]map[string]struct{}, numMkts),
		epoch:         1,
	}
	if hasFunding {
		s.funding = make(map[string]float64, 128)
	}
	return s
}

func (s *poolColumnarScratch) ensureSlotEpochs(slot uint32) {
	need := int(slot) + 1
	if need <= len(s.seenCloseEp) {
		return
	}
	s.seenCloseEp = growLimitSlice(s.seenCloseEp, need)
	s.seenOpenEp = growLimitSlice(s.seenOpenEp, need)
	s.seenAdjEp = growLimitSlice(s.seenAdjEp, need)
	s.seenLimitEp = growLimitSlice(s.seenLimitEp, need)
	s.seenAmtPrimaryEp = growLimitSlice(s.seenAmtPrimaryEp, need)
	s.seenAmtAltEp = growLimitSlice(s.seenAmtAltEp, need)
	s.amtSlotPos = growLimitSlice(s.amtSlotPos, need)
	s.seenFundEp = growLimitSlice(s.seenFundEp, need)
}

func (s *poolColumnarScratch) nextEpoch() uint32 {
	s.epoch++
	if s.epoch == 0 {
		clear(s.seenCloseEp)
		clear(s.seenOpenEp)
		clear(s.seenAdjEp)
		clear(s.seenLimitEp)
		clear(s.seenAmtPrimaryEp)
		clear(s.seenAmtAltEp)
		clear(s.seenFundEp)
		s.epoch = 1
	}
	return s.epoch
}

// extractPoolBarColumnar 直接从池级各市场列式源切片提取 pool.Step 价格/资金费/停牌集与 Executor.SettleSlots 连续槽位输入（零 RangeRows）。
func extractPoolBarColumnar(
	pricesMarkets []Market,
	poolSources map[string][]ColumnarMarketSource,
	unixKey int64,
	barEnd time.Time,
	opts Options,
	tbl *position.SlotTable,
	sc *poolColumnarScratch,
) {
	clear(sc.prices)
	if sc.funding != nil {
		clear(sc.funding)
	}
	clear(sc.suspended)
	sc.slotClose = sc.slotClose[:0]
	sc.slotOpen = sc.slotOpen[:0]
	sc.slotAdj = sc.slotAdj[:0]
	sc.slotLimitPcts = sc.slotLimitPcts[:0]
	sc.slotAmounts = sc.slotAmounts[:0]
	sc.slotFunding = sc.slotFunding[:0]
	sc.slotSuspended = sc.slotSuspended[:0]
	sc.btcSpotPrice = 0
	sc.btcSwapPrice = 0

	needOpen := opts.fillMode() == FillNextOpen
	needAdj := opts.HasAdjFactor
	needLimit := opts.HasLimitPct
	needAmount := opts.needsAmountsMap()
	fundingCol := opts.FundingColumn
	hasSuspended := false

	for mi, m := range pricesMarkets {
		if m.SubjectsAt == nil {
			sc.tradableByMkt[mi] = nil
		} else {
			allowed := sc.tradableByMkt[mi]
			if allowed == nil {
				allowed = make(map[string]struct{}, 128)
				sc.tradableByMkt[mi] = allowed
			} else {
				clear(allowed)
			}
			for _, sub := range m.SubjectsAt(barEnd) {
				if sub.SubjectID == "" {
					continue
				}
				if sub.Suspended {
					hasSuspended = true
					tkey := engine.TargetKey(sub.SubjectID, m.Market)
					sc.suspended[tkey] = true
					sc.slotSuspended = append(sc.slotSuspended, tbl.Intern(tkey))
					continue
				}
				if sub.Active {
					allowed[sub.SubjectID] = struct{}{}
				}
			}
		}

		srcs := poolSources[m.Market]
		if len(srcs) == 0 {
			continue
		}
		allowed := sc.tradableByMkt[mi]
		isSwapMkt := m.Market == dsl.MarketSwap
		needFunding := fundingCol != "" && isSwapMkt
		multiSrc := len(srcs) > 1
		var ep uint32
		if multiSrc {
			ep = sc.nextEpoch()
		}

		// 多成员合并时：任一成员在该时刻标记为歧义的标的整体视为歧义跳过（与 mergePoolMarketSegment 一致）。
		var mergedAmb map[string]struct{}
		if multiSrc {
			for _, cm := range srcs {
				if cm == nil {
					continue
				}
				if tIdx, ok := cm.FindBar(unixKey); ok {
					for id := range cm.AmbiguousAt(tIdx) {
						if mergedAmb == nil {
							mergedAmb = make(map[string]struct{})
						}
						mergedAmb[id] = struct{}{}
					}
				}
			}
		}

		for _, cm := range srcs {
			if cm == nil {
				continue
			}
			tIdx, ok := cm.FindBar(unixKey)
			if !ok {
				continue
			}
			settle := cm.SettlementAt(tIdx, fundingCol)
			realPres := settle.RealPresent
			if len(realPres) == 0 {
				continue
			}
			amb := cm.AmbiguousAt(tIdx)
			numS := min(cm.NumSeries(), len(realPres))
			var seenSubjInSrc map[string]struct{}
			if len(amb) > 0 {
				seenSubjInSrc = make(map[string]struct{}, numS)
			}

			for slot := 0; slot < numS; slot++ {
				if !realPres[slot] {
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
				if mergedAmb != nil {
					if _, isAmb := mergedAmb[subj]; isAmb {
						continue
					}
				} else if len(amb) > 0 {
					if _, isAmb := amb[subj]; isAmb {
						continue
					}
				}
				if seenSubjInSrc != nil {
					if _, dup := seenSubjInSrc[subj]; dup {
						continue
					}
					seenSubjInSrc[subj] = struct{}{}
				}

				tkey := engine.TargetKey(subj, m.Market)
				bs := tbl.Intern(tkey)
				tkey = tbl.Key(bs)
				if multiSrc {
					sc.ensureSlotEpochs(bs)
				}

				if !multiSrc || sc.seenCloseEp[bs] != ep {
					if cp, ok := settlementPositiveAt(settle.Close, settle.ClosePresent, slot); ok {
						if multiSrc {
							sc.seenCloseEp[bs] = ep
						}
						if !hasSuspended || !sc.suspended[tkey] {
							sc.prices[tkey] = cp
							sc.slotClose = append(sc.slotClose, position.SlotEntry{Slot: bs, Value: cp})
							if subj == "BTC-USDT" {
								if m.Market == dsl.MarketSpot {
									sc.btcSpotPrice = cp
								} else if m.Market == dsl.MarketSwap {
									sc.btcSwapPrice = cp
								}
							}
						}
					}
				}
				if needOpen && (!multiSrc || sc.seenOpenEp[bs] != ep) {
					if op, ok := settlementPositiveAt(settle.Open, settle.OpenPresent, slot); ok {
						if multiSrc {
							sc.seenOpenEp[bs] = ep
						}
						if !hasSuspended || !sc.suspended[tkey] {
							sc.slotOpen = append(sc.slotOpen, position.SlotEntry{Slot: bs, Value: op})
						}
					}
				}
				if needAdj && (!multiSrc || sc.seenAdjEp[bs] != ep) {
					if adj, ok := settlementPositiveAt(settle.AdjFactor, settle.AdjFactorPresent, slot); ok {
						if multiSrc {
							sc.seenAdjEp[bs] = ep
						}
						sc.slotAdj = append(sc.slotAdj, position.SlotEntry{Slot: bs, Value: adj})
					}
				}
				if needLimit && (!multiSrc || sc.seenLimitEp[bs] != ep) {
					if lp, ok := settlementPositiveAt(settle.LimitPct, settle.LimitPctPresent, slot); ok {
						if multiSrc {
							sc.seenLimitEp[bs] = ep
						}
						sc.slotLimitPcts = append(sc.slotLimitPcts, position.SlotEntry{Slot: bs, Value: lp})
					}
				}
				if needAmount && (!hasSuspended || !sc.suspended[tkey]) {
					if !multiSrc {
						amt, okAmt := settlementNonNegAt(settle.Amount, settle.AmountPresent, slot)
						if !okAmt {
							amt, okAmt = settlementNonNegAt(settle.AmountAlt, settle.AmountAltPresent, slot)
						}
						if okAmt {
							sc.slotAmounts = append(sc.slotAmounts, position.SlotEntry{Slot: bs, Value: amt})
						}
					} else if sc.seenAmtPrimaryEp[bs] != ep {
						if amt, okPrimary := settlementNonNegAt(settle.Amount, settle.AmountPresent, slot); okPrimary {
							sc.seenAmtPrimaryEp[bs] = ep
							if sc.seenAmtAltEp[bs] == ep {
								sc.slotAmounts[sc.amtSlotPos[bs]].Value = amt
							} else {
								sc.slotAmounts = append(sc.slotAmounts, position.SlotEntry{Slot: bs, Value: amt})
							}
						} else if sc.seenAmtAltEp[bs] != ep {
							if altAmt, okAlt := settlementNonNegAt(settle.AmountAlt, settle.AmountAltPresent, slot); okAlt {
								sc.seenAmtAltEp[bs] = ep
								sc.amtSlotPos[bs] = len(sc.slotAmounts)
								sc.slotAmounts = append(sc.slotAmounts, position.SlotEntry{Slot: bs, Value: altAmt})
							}
						}
					}
				}
				if needFunding && (!multiSrc || sc.seenFundEp[bs] != ep) {
					if rate, ok := settlementFiniteAt(settle.Funding, settle.FundingPresent, slot); ok {
						if multiSrc {
							sc.seenFundEp[bs] = ep
						}
						sc.funding[tkey] = rate
						sc.slotFunding = append(sc.slotFunding, position.SlotEntry{Slot: bs, Value: rate})
					}
				}
			}
		}
	}
}

func seedPoolPreviousDayColumnar(
	exec *Executor,
	firstBar period.PeriodBoundaries,
	pricesMarkets []Market,
	poolSources map[string][]ColumnarMarketSource,
	sc *poolColumnarScratch,
) {
	if exec.limits == nil || firstBar.PreviousStart.IsZero() {
		return
	}
	prevBar, err := period.FromStorageStart(exec.resolved.Calendar, exec.resolved.Bar, firstBar.PreviousStart)
	if err != nil {
		return
	}
	extractPoolBarColumnar(pricesMarkets, poolSources, firstBar.PreviousStart.Unix(), prevBar.BarEnd, Options{
		HasAdjFactor: exec.hasAdjFactor,
	}, exec.posBook.SlotTable(), sc)
	if len(sc.slotClose) == 0 {
		return
	}
	exec.limits.SeedSlots(prevBar.BarEnd, firstBar.BarEnd, sc.slotClose, sc.slotAdj)
}

func appendUniqueColumnarMarketSource(list []ColumnarMarketSource, cm ColumnarMarketSource) []ColumnarMarketSource {
	if cm == nil {
		return list
	}
	for _, existing := range list {
		if sameColumnarMarketSource(existing, cm) {
			return list
		}
	}
	return append(list, cm)
}

// RunPool 执行纯内存策略池仿真：支持列式 ColumnarBarSource 高速通路（零 RangeRows）与传统 BarSource 路径。
func RunPool(ctx context.Context, req PoolRunRequest) (Result, error) {
	if len(req.Members) == 0 {
		return Result{}, errors.New("策略池仿真缺少成员")
	}
	if len(req.PricesMarkets) == 0 {
		return Result{}, errors.New("策略池仿真缺少池级行情市场列表")
	}
	if len(req.Bars) == 0 {
		return Result{}, errors.New("回放区间内没有完整的 bar")
	}
	if req.OnSegmentFlush != nil && req.Options.EarlyStop != nil {
		return Result{}, errors.New("延迟刷盘（OnSegmentFlush）不能与按期早停（EarlyStop）同时启用")
	}
	barSpec, err := frequency.ParseBar(req.Resolved.Bar)
	if err != nil {
		return Result{}, err
	}
	duration := barSpec.Base.NominalDuration()
	opts := req.Options
	if opts.FundingColumn == "" {
		opts.FundingColumn = req.Config.Spec.Fees.FundingColumn
	}
	acc := req.Accumulator
	if acc == nil {
		acc = NewAccumulatorForBar(opts.initialEquity(), req.Resolved.Calendar, req.Resolved.Bar, duration, opts.HasAdjFactor)
		tags := false
		for _, member := range req.Members {
			if member.Program != nil {
				tags = tags || UsesTags(member.Program.Strategy)
			}
		}
		impactParams := opts.impactParams()
		acc.SetLimitations(append(Limitations(LimitationOptions{
			LiquidateAfter:       opts.liquidateAfter(),
			UsesTags:             tags,
			UsesSwap:             req.Resolved.Market.Has(dsl.MarketSwap),
			HasEquity:            req.Resolved.Market.Has(dsl.MarketEquity),
			Calendar:             req.Resolved.Calendar,
			FundingColumn:        opts.FundingColumn,
			SlippageBps:          opts.effectiveSlippageBps(),
			RebalanceThreshold:   opts.RebalanceThreshold,
			FillMode:             opts.fillMode(),
			HasAdjFactor:         opts.HasAdjFactor,
			HasLimitPct:          opts.HasLimitPct,
			CompactBars:          opts.CompactBars,
			StockMarket:          opts.stockMarket(),
			ImpactCoeff:          impactParams.ImpactCoeff,
			MaxImpactBps:         impactParams.MaxImpactBps,
			MaxParticipationRate: impactParams.MaxParticipationRate,
		}), PoolLimitationNote(opts.effectiveSlippageBps(), opts.RebalanceThreshold, opts.fillMode(), opts.HasAdjFactor, opts.HasLimitPct)))
	}

	exec := NewExecutor(req.Resolved, duration, opts)
	var memberSessions map[string]*engine.EvalSession
	if req.EvaluateBarFn == nil {
		memberSessions = make(map[string]*engine.EvalSession, len(req.Members))
		for _, member := range req.Members {
			if member.Program != nil {
				memberSessions[member.ID] = engine.NewEvalSession(member.Program)
			}
		}
	}
	state := req.State
	bars := req.Bars
	chunk := opts.chunkBars()
	var recorded []BarRecord
	if opts.RecordBars {
		recorded = make([]BarRecord, 0, len(bars))
	}

	addMetric := func(m PendingMetric) {
		acc.AddPending(m)
		if m.Outcome.Bankrupt {
			acc.SetNote(NoteBankrupt, fmt.Sprintf("权益在 %s 这一期不为正（模拟爆仓），此后各期空仓：目标不再成交，权益保持不变", period.BarEndLabel(req.Resolved.Calendar, req.Resolved.Bar, m.BarEnd)))
		}
	}
	var pendingMetrics []PendingMetric
	flushSegment := func(ctx context.Context) error {
		if req.OnSegmentFlush == nil || len(pendingMetrics) == 0 {
			return nil
		}
		pending := pendingMetrics
		pendingMetrics = nil
		if err := req.OnSegmentFlush(ctx); err != nil {
			return err
		}
		for _, m := range pending {
			addMetric(m)
		}
		return nil
	}
	exitWith := func(runErr error) (Result, error) {
		if flushErr := flushSegment(ctx); flushErr != nil && req.OnFlushError != nil {
			req.OnFlushError(ctx, flushErr)
		}
		return Result{Metrics: acc.Finish(), Bars: recorded, FinalState: state, FinalBook: exec.Book()}, runErr
	}

	// 检测是否可走纯列式策略池通路（无配对成员、无自定义 EvaluateBarFn/SegmentLoader，且成员源与池价格源均为 ColumnarBarSource）。
	memberColSources := make(map[string]ColumnarBarSource, len(req.Members))
	allMembersCol := req.SegmentLoader == nil && req.EvaluateBarFn == nil
	if allMembersCol && req.ColumnarSegmentLoader == nil {
		for _, member := range req.Members {
			if member.Program == nil || member.Program.Strategy.HasPairs() {
				allMembersCol = false
				break
			}
			var cs ColumnarBarSource
			if len(req.MemberColumnarSources) > 0 {
				cs = req.MemberColumnarSources[member.ID]
			}
			if cs == nil && len(req.MemberSources) > 0 {
				if casted, ok := req.MemberSources[member.ID].(ColumnarBarSource); ok {
					cs = casted
				}
			}
			if cs == nil {
				allMembersCol = false
				break
			}
			if fk, ok := cs.(ForkableColumnarSource); ok {
				cs = fk.ForkColumnar()
			}
			memberColSources[member.ID] = cs
		}
	} else if allMembersCol && req.ColumnarSegmentLoader != nil {
		for _, member := range req.Members {
			if member.Program == nil || member.Program.Strategy.HasPairs() {
				allMembersCol = false
				break
			}
		}
	}

	poolPricesColSrc := req.PoolPricesColumnarSource
	if poolPricesColSrc == nil && req.PoolPricesSource != nil {
		if casted, ok := req.PoolPricesSource.(ColumnarBarSource); ok {
			poolPricesColSrc = casted
		} else {
			allMembersCol = false
		}
	}
	if allMembersCol && poolPricesColSrc != nil {
		if fk, ok := poolPricesColSrc.(ForkableColumnarSource); ok {
			poolPricesColSrc = fk.ForkColumnar()
		}
	}

	if allMembersCol {
		memberRunners := make(map[string]*simFastRunner, len(req.Members))
		memberOpts := Options{Explain: opts.Explain}
		for _, member := range req.Members {
			memberRunners[member.ID] = newSimFastRunner(member.Program, member.Resolved, member.Markets, req.Membership, memberOpts, memberSessions[member.ID], nil)
		}
		scratch := newPoolColumnarScratch(len(req.PricesMarkets), opts.FundingColumn != "")
		isSessionCal := period.SessionCalendar(req.Resolved.Calendar)
		resultsBuf := make([]pool.MemberResult, len(req.Members))
		decisionsBuf := make([]engine.Decision, len(req.Members))

		for start := 0; start < len(bars); start += chunk {
			segment := bars[start:min(start+chunk, len(bars))]
			var (
				memberMarkets map[string]map[string]ColumnarMarketSource
				poolMarkets   map[string][]ColumnarMarketSource
				sourceEnd     time.Time
			)
			if req.ColumnarSegmentLoader != nil {
				var lerr error
				memberMarkets, poolMarkets, sourceEnd, lerr = req.ColumnarSegmentLoader(ctx, segment)
				if lerr != nil {
					return exitWith(lerr)
				}
			} else {
				memberMarkets = make(map[string]map[string]ColumnarMarketSource, len(req.Members))
				poolMarkets = make(map[string][]ColumnarMarketSource, len(req.PricesMarkets))
				for _, member := range req.Members {
					cs := memberColSources[member.ID]
					loaded, lerr := cs.LoadColumnar(ctx, segment, nil)
					if lerr != nil {
						return exitWith(fmt.Errorf("成员 %s：%w", member.ID, lerr))
					}
					memberMarkets[member.ID] = loaded
					if end := cs.End(); !end.IsZero() && (sourceEnd.IsZero() || end.Before(sourceEnd)) {
						sourceEnd = end
					}
					if poolPricesColSrc == nil {
						for mkt, cm := range loaded {
							poolMarkets[mkt] = appendUniqueColumnarMarketSource(poolMarkets[mkt], cm)
						}
					}
				}
				if poolPricesColSrc != nil {
					loadedPool, lerr := poolPricesColSrc.LoadColumnar(ctx, segment, nil)
					if lerr != nil {
						return exitWith(lerr)
					}
					for mkt, cm := range loadedPool {
						if cm != nil {
							poolMarkets[mkt] = []ColumnarMarketSource{cm}
						}
					}
					if end := poolPricesColSrc.End(); !end.IsZero() && (sourceEnd.IsZero() || end.Before(sourceEnd)) {
						sourceEnd = end
					}
				}
			}
			if req.Abort != nil {
				if aerr := req.Abort(ctx); aerr != nil {
					return exitWith(aerr)
				}
			}
			if !sourceEnd.IsZero() {
				if cut := sort.Search(len(bars), func(i int) bool { return !bars[i].StorageStart.Before(sourceEnd) }); cut < len(bars) {
					if cut == 0 {
						return exitWith(errors.New("View 索引截短后回放区间内没有完整的 bar"))
					}
					if cut < start {
						return exitWith(errors.New("View 索引截短后终点早于已回放进度"))
					}
					bars = bars[:cut]
					acc.SetNote(NoteTruncated, fmt.Sprintf("回放过程中 View 重建了索引，回放区间的终点按新索引截短：区间内最后一根 K 线结束于 %s", period.BarEndLabel(req.Resolved.Calendar, req.Resolved.Bar, bars[cut-1].BarEnd)))
					if cut == start {
						break
					}
					segment = bars[start:min(start+chunk, len(bars))]
				}
			}
			if start == 0 && len(segment) > 0 {
				seedPoolPreviousDayColumnar(exec, segment[0], req.PricesMarkets, poolMarkets, scratch)
			}
			for _, member := range req.Members {
				memberRunners[member.ID].bindColumnarChunk(memberMarkets[member.ID])
			}

			for idx, bar := range segment {
				for mi, member := range req.Members {
					mdec, _, merr := memberRunners[member.ID].evaluateAndExtractColumnar(ctx, memberMarkets[member.ID], bar, state.Members[member.ID], false)
					if merr != nil {
						return exitWith(fmt.Errorf("成员 %s：%w", member.ID, merr))
					}
					decisionsBuf[mi] = mdec
					resultsBuf[mi] = pool.MemberResult{ID: member.ID, Decision: &decisionsBuf[mi]}
				}

				key := bar.StorageStart.Unix()
				extractPoolBarColumnar(req.PricesMarkets, poolMarkets, key, bar.BarEnd, opts, exec.posBook.SlotTable(), scratch)

				var suspArg map[string]bool
				if len(scratch.suspended) > 0 {
					suspArg = scratch.suspended
				}
				decision, perr := pool.Step(req.Config, state, pool.Input{
					BarIndex:  bar.BarIndex,
					Prices:    scratch.prices,
					Funding:   scratch.funding,
					Suspended: suspArg,
					Members:   resultsBuf,
				})
				if perr != nil {
					return exitWith(fmt.Errorf("%s：%w", period.BarEndLabel(req.Resolved.Calendar, req.Resolved.Bar, bar.BarEnd), perr))
				}

				settled, serr := exec.SettleSlots(SlotSettleInput{
					Bar:              bar,
					Decision:         decision,
					ClosePrices:      scratch.slotClose,
					OpenPrices:       scratch.slotOpen,
					AdjFactors:       scratch.slotAdj,
					LimitPcts:        scratch.slotLimitPcts,
					Amounts:          scratch.slotAmounts,
					Funding:          scratch.slotFunding,
					HasFunding:       opts.FundingColumn != "",
					SuspendedSlots:   scratch.slotSuspended,
					BTCSpotPrice:     scratch.btcSpotPrice,
					BTCSwapPrice:     scratch.btcSwapPrice,
					IsLastBar:        start+idx == len(bars)-1,
					SessionCalendar:  isSessionCal,
					CloneMetricSlots: req.OnSegmentFlush != nil,
				})
				if serr != nil {
					return exitWith(serr)
				}
				state = decision.State
				if req.OnSegmentFlush != nil {
					if opts.OnBar != nil {
						if berr := opts.OnBar(settled.Bar, settled.Metric); berr != nil {
							return exitWith(berr)
						}
					}
					pendingMetrics = append(pendingMetrics, settled.Metric)
				} else {
					addMetric(settled.Metric)
					if opts.OnBar != nil {
						if berr := opts.OnBar(settled.Bar, settled.Metric); berr != nil {
							return Result{Metrics: acc.Finish(), Bars: recorded, FinalState: state, FinalBook: exec.Book()}, berr
						}
					}
				}
				if opts.RecordBars {
					recorded = append(recorded, settled.Bar)
				}
				if opts.EarlyStop != nil {
					info := EarlyStopInfo{
						BarIndex:    start + idx,
						TotalBars:   len(bars),
						BarEnd:      bar.BarEnd,
						Equity:      settled.Metric.Outcome.EquityAfter,
						MaxDrawdown: acc.DrawdownStats().MaxDrawdown,
						Bankrupt:    settled.Metric.Outcome.Bankrupt,
					}
					if opts.EarlyStop(info) {
						return Result{
							Metrics:      acc.Finish(),
							Bars:         recorded,
							FinalState:   state,
							FinalBook:    exec.Book(),
							StoppedEarly: true,
						}, nil
					}
				}
			}
			if ferr := flushSegment(ctx); ferr != nil {
				return Result{Metrics: acc.Finish(), Bars: recorded, FinalState: state, FinalBook: exec.Book()}, ferr
			}
		}
		return Result{
			Metrics:    acc.Finish(),
			Bars:       recorded,
			FinalState: state,
			FinalBook:  exec.Book(),
		}, nil
	}

	// 回退路径：含配对成员、自定义 EvaluateBarFn/SegmentLoader 或传统 BarSource
	memberSources := make(map[string]BarSource, len(req.Members))
	for _, member := range req.Members {
		var src BarSource
		if len(req.MemberSources) > 0 {
			src = req.MemberSources[member.ID]
		}
		if src == nil && len(req.MemberColumnarSources) > 0 {
			if cs := req.MemberColumnarSources[member.ID]; cs != nil {
				src = NewBarSourceAdapter(cs)
			}
		}
		if ms, ok := src.(*MemorySource); ok {
			src = ms.Fork()
		}
		if src != nil {
			memberSources[member.ID] = src
		}
	}
	poolPricesSource := req.PoolPricesSource
	if poolPricesSource == nil && req.PoolPricesColumnarSource != nil {
		poolPricesSource = NewBarSourceAdapter(req.PoolPricesColumnarSource)
	}
	if ms, ok := poolPricesSource.(*MemorySource); ok {
		poolPricesSource = ms.Fork()
	}
	for start := 0; start < len(bars); start += chunk {
		segment := bars[start:min(start+chunk, len(bars))]
		var (
			memberSegments map[string]map[string]MarketSegment
			poolSegments   map[string]MarketSegment
			sourceEnd      time.Time
		)
		if req.SegmentLoader != nil {
			memberSegments, poolSegments, sourceEnd, err = req.SegmentLoader(ctx, segment)
			if err != nil {
				return exitWith(err)
			}
		} else {
			memberSegments = make(map[string]map[string]MarketSegment, len(req.Members))
			poolSegments = make(map[string]MarketSegment, len(req.PricesMarkets))
			for _, member := range req.Members {
				src := memberSources[member.ID]
				if src == nil {
					return exitWith(fmt.Errorf("策略池成员 %s 缺少 BarSource", member.ID))
				}
				segs, err := src.Load(ctx, segment, nil)
				if err != nil {
					return exitWith(fmt.Errorf("成员 %s：%w", member.ID, err))
				}
				memberSegments[member.ID] = segs
				if end := src.End(); !end.IsZero() && (sourceEnd.IsZero() || end.Before(sourceEnd)) {
					sourceEnd = end
				}
				if poolPricesSource == nil {
					for market, loaded := range segs {
						poolSegments[market] = mergePoolMarketSegment(poolSegments[market], loaded)
					}
				}
			}
			if poolPricesSource != nil {
				poolSegments, err = poolPricesSource.Load(ctx, segment, nil)
				if err != nil {
					return exitWith(err)
				}
				if end := poolPricesSource.End(); !end.IsZero() && (sourceEnd.IsZero() || end.Before(sourceEnd)) {
					sourceEnd = end
				}
			}
		}
		if req.Abort != nil {
			if err := req.Abort(ctx); err != nil {
				return exitWith(err)
			}
		}
		if !sourceEnd.IsZero() {
			if cut := sort.Search(len(bars), func(i int) bool { return !bars[i].StorageStart.Before(sourceEnd) }); cut < len(bars) {
				if cut == 0 {
					return exitWith(errors.New("View 索引截短后回放区间内没有完整的 bar"))
				}
				if cut < start {
					return exitWith(errors.New("View 索引截短后终点早于已回放进度"))
				}
				bars = bars[:cut]
				acc.SetNote(NoteTruncated, fmt.Sprintf("回放过程中 View 重建了索引，回放区间的终点按新索引截短：区间内最后一根 K 线结束于 %s", period.BarEndLabel(req.Resolved.Calendar, req.Resolved.Bar, bars[cut-1].BarEnd)))
				if cut == start {
					break
				}
				segment = bars[start:min(start+chunk, len(bars))]
			}
		}
		if start == 0 && len(segment) > 0 {
			exec.SeedPreviousDay(segment[0], req.PricesMarkets, poolSegments)
		}
		for idx, bar := range segment {
			decision, prices, funding, err := StepPool(ctx, PoolStepInput{
				Config:         req.Config,
				Resolved:       req.Resolved,
				Members:        req.Members,
				Membership:     req.Membership,
				FundingColumn:  opts.FundingColumn,
				PricesMarkets:  req.PricesMarkets,
				MemberSegments: memberSegments,
				PoolSegments:   poolSegments,
				Bar:            bar,
				State:          state,
				Explain:        opts.Explain,
				Sessions:       memberSessions,
				EvaluateBarFn:  req.EvaluateBarFn,
			})
			if err != nil {
				return exitWith(err)
			}
			key := bar.StorageStart.Unix()
			tradable, suspended := dynamicMarketState(req.PricesMarkets, bar.BarEnd)
			var openPrices, adjFactors, limitPcts, amounts map[string]float64
			if opts.fillMode() == FillNextOpen {
				openPrices = filterValuesWithTradable(tradable, BarColumn(req.PricesMarkets, poolSegments, key, "open"))
			}
			if opts.HasAdjFactor {
				adjFactors = filterValuesWithTradable(tradable, BarColumn(req.PricesMarkets, poolSegments, key, "adj_factor"))
			}
			if opts.HasLimitPct {
				limitPcts = filterValuesWithTradable(tradable, BarColumn(req.PricesMarkets, poolSegments, key, "limit_pct"))
			}
			if opts.needsAmountsMap() {
				amounts = filterValuesWithTradable(tradable, BarAmounts(req.PricesMarkets, poolSegments, key))
			}
			settled, err := exec.Settle(SettleInput{
				Bar:           bar,
				Decision:      decision,
				ClosePrices:   prices,
				OpenPrices:    openPrices,
				AdjFactors:    adjFactors,
				LimitPcts:     limitPcts,
				Amounts:       amounts,
				Funding:       funding,
				SuspendedKeys: suspended,
				IsLastBar:     start+idx == len(bars)-1,
			})
			if err != nil {
				return exitWith(err)
			}
			state = decision.State
			if req.OnSegmentFlush != nil {
				if opts.OnBar != nil {
					if err := opts.OnBar(settled.Bar, settled.Metric); err != nil {
						return exitWith(err)
					}
				}
				pendingMetrics = append(pendingMetrics, settled.Metric)
			} else {
				addMetric(settled.Metric)
				if opts.OnBar != nil {
					if err := opts.OnBar(settled.Bar, settled.Metric); err != nil {
						return Result{Metrics: acc.Finish(), Bars: recorded, FinalState: state, FinalBook: exec.Book()}, err
					}
				}
			}
			if opts.RecordBars {
				recorded = append(recorded, settled.Bar)
			}
			if opts.EarlyStop != nil {
				info := EarlyStopInfo{
					BarIndex:    start + idx,
					TotalBars:   len(bars),
					BarEnd:      bar.BarEnd,
					Equity:      settled.Metric.Outcome.EquityAfter,
					MaxDrawdown: acc.DrawdownStats().MaxDrawdown,
					Bankrupt:    settled.Metric.Outcome.Bankrupt,
				}
				if opts.EarlyStop(info) {
					return Result{
						Metrics:      acc.Finish(),
						Bars:         recorded,
						FinalState:   state,
						FinalBook:    exec.Book(),
						StoppedEarly: true,
					}, nil
				}
			}
		}
		if err := flushSegment(ctx); err != nil {
			return Result{Metrics: acc.Finish(), Bars: recorded, FinalState: state, FinalBook: exec.Book()}, err
		}
	}
	return Result{
		Metrics:    acc.Finish(),
		Bars:       recorded,
		FinalState: state,
		FinalBook:  exec.Book(),
	}, nil
}

// mergePoolMarketSegment 合并策略池多个成员在同一市场的行情行：
//   - 后序成员独有的标的直接并入；
//   - 同一标的在多个成员中均存在时，浅拷贝 Values/Params 并补齐先到成员缺少的列（如 open/funding_rate/adj_factor/limit_pct/amount），
//     确保合并结果与成员排列顺序无关且不原地修改成员分片共享的底层 map。
func mergePoolMarketSegment(dst, src MarketSegment) MarketSegment {
	if len(dst.Rows.Bars) == 0 && len(dst.Rows.Ambiguous) == 0 {
		return src
	}
	if len(src.Rows.Bars) == 0 && len(src.Rows.Ambiguous) == 0 {
		return dst
	}
	bars := make(map[int64]map[string]frame.Row, len(dst.Rows.Bars))
	for k, m := range dst.Rows.Bars {
		bars[k] = maps.Clone(m)
	}
	for k, m := range src.Rows.Bars {
		if bars[k] == nil {
			bars[k] = maps.Clone(m)
			continue
		}
		for id, row := range m {
			existing, exists := bars[k][id]
			if !exists {
				bars[k][id] = row
				continue
			}
			bars[k][id] = mergePoolRow(existing, row)
		}
	}
	amb := make(map[int64]map[string]string, len(dst.Rows.Ambiguous))
	for k, m := range dst.Rows.Ambiguous {
		amb[k] = maps.Clone(m)
	}
	for k, m := range src.Rows.Ambiguous {
		if amb[k] == nil {
			amb[k] = maps.Clone(m)
			continue
		}
		for id, detail := range m {
			if _, exists := amb[k][id]; !exists {
				amb[k][id] = detail
			}
		}
	}
	dst.Rows = frame.RangeRows{Bars: bars, Ambiguous: amb, Revision: dst.Rows.Revision}
	return dst
}

func mergePoolRow(dst, src frame.Row) frame.Row {
	var values map[string]float64
	for col, val := range src.Values {
		if _, has := dst.Values[col]; has {
			continue
		}
		if values == nil {
			values = maps.Clone(dst.Values)
			if values == nil {
				values = make(map[string]float64, len(src.Values))
			}
		}
		values[col] = val
	}
	if values != nil {
		dst.Values = values
	}
	var params map[string]map[string]float64
	for member, mp := range src.Params {
		if _, has := dst.Params[member]; has {
			continue
		}
		if params == nil {
			params = maps.Clone(dst.Params)
			if params == nil {
				params = make(map[string]map[string]float64, len(src.Params))
			}
		}
		params[member] = mp
	}
	if params != nil {
		dst.Params = params
	}
	return dst
}
