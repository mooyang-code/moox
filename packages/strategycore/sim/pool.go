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

// PoolRunRequest 是纯内存策略池全区间仿真的输入（线上回放、离线研究与对照测试共用）。
type PoolRunRequest struct {
	Config        pool.Config
	Resolved      frame.Resolved
	Members       []PoolMember
	PricesMarkets []Market
	Bars          []period.PeriodBoundaries
	// MemberSources 按 member.ID 给出各成员的 BarSource（SegmentLoader 为空时必填）。
	MemberSources map[string]BarSource
	// PoolPricesSource 可选：显式指定池级估值/成交行情源；为空时合并全部成员的同市场行情行。
	PoolPricesSource BarSource
	// SegmentLoader 可选：替代默认的逐成员 MemberSources 加载（供线上回放复用 readerGroup 协同换代）。
	SegmentLoader PoolSegmentLoader
	Membership    frame.Membership
	State         engine.State
	Options       Options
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

// RunPool 执行纯内存策略池仿真：每期经 StepPool 推进成员与池状态，再由池级 Book 承接合成目标并累计绩效。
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

	memberSources := req.MemberSources
	if len(memberSources) > 0 {
		forked := make(map[string]BarSource, len(memberSources))
		for id, src := range memberSources {
			if ms, ok := src.(*MemorySource); ok {
				forked[id] = ms.Fork()
			} else {
				forked[id] = src
			}
		}
		memberSources = forked
	}
	poolPricesSource := req.PoolPricesSource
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
