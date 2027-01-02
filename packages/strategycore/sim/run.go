package sim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// EvaluateBarFunc 允许调用方注入单期求值钩子（默认 EvaluateBar）。
type EvaluateBarFunc func(ctx context.Context, program *dsl.Program, resolved frame.Resolved, markets []Market, members frame.Membership, segments map[string]MarketSegment, bar period.PeriodBoundaries, state engine.State) (engine.Decision, engine.Frame, error)

// RunRequest 是纯内存单策略仿真的全部输入。
type RunRequest struct {
	Program  *dsl.Program
	Resolved frame.Resolved
	Markets  []Market
	Bars     []period.PeriodBoundaries
	Source   BarSource
	// ColumnarSource 非空时（或 Source 自身实现 ColumnarBarSource 时），非配对策略全程走零 RangeRows 列式高速通路；
	// 配对策略（HasPairs）或注入了自定义 EvaluateBarFn 时自动回退 BarSource 路径。
	ColumnarSource ColumnarBarSource
	Members        frame.Membership
	State          engine.State
	Options        Options
	// Accumulator 非空时复用调用方构造好的累计器（例如线上回放预置了截短说明与因子指纹）；为空时自动构造。
	Accumulator *Accumulator
	// Abort 在每段读取完成后调用，返回非空错误时提前退出（用于取消）。
	Abort func(context.Context) error
	// OnRejected 在源返回被拒绝的逐期参数时回调（用于线上日志）。
	OnRejected func(bar period.PeriodBoundaries, rejected []string)
	// OnSegmentFlush 非空时在每段结束（以及段内报错退出前，若有已结算周期）调用以持久化本段缓冲；
	// 仅在回调返回 nil 后才将本段的 PendingMetric 喂给 Accumulator，保证部分绩效只涵盖已落盘周期。
	// 不得与 Options.EarlyStop 同时启用。
	OnSegmentFlush func(context.Context) error
	// OnFlushError 在段内已出错、退出前兜底刷盘又失败时回调（用于记录日志，不覆盖原错误）。
	OnFlushError func(context.Context, error)
	// EvaluateBarFn 非空时替换默认 EvaluateBar（测试注入故障用）。
	EvaluateBarFn EvaluateBarFunc
}

// Run 执行纯内存单策略仿真循环：优先通过 ColumnarBarSource 直喂 ColumnFrame 与槽位结算器（覆盖 FillClose 与 FillNextOpen），
// 配对策略或传统 BarSource 走按段读取路径。
func Run(ctx context.Context, req RunRequest) (Result, error) {
	if req.Program == nil {
		return Result{}, errors.New("仿真缺少已编译的策略程序")
	}
	colSrc := req.ColumnarSource
	if colSrc == nil && req.Source != nil {
		if cs, ok := req.Source.(ColumnarBarSource); ok {
			colSrc = cs
		}
	}
	if req.Source == nil && colSrc == nil {
		return Result{}, errors.New("仿真缺少 BarSource")
	}
	useColumnar := colSrc != nil && !req.Program.Strategy.HasPairs() && req.EvaluateBarFn == nil
	if useColumnar {
		if fk, ok := colSrc.(ForkableColumnarSource); ok {
			colSrc = fk.ForkColumnar()
		}
	} else {
		if req.Source == nil && colSrc != nil {
			req.Source = NewBarSourceAdapter(colSrc)
		}
		if ms, ok := req.Source.(*MemorySource); ok {
			req.Source = ms.Fork()
		}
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
	opts.MissingPriceLiquidateBars = LiquidateAfterFor(opts.liquidateAfter(), req.Program.Strategy)
	opts.LiquidateSet = true

	acc := req.Accumulator
	if acc == nil {
		acc = NewAccumulatorForBar(opts.initialEquity(), req.Resolved.Calendar, req.Resolved.Bar, duration, opts.HasAdjFactor)
		marketNames := make([]string, 0, len(req.Markets))
		for _, m := range req.Markets {
			marketNames = append(marketNames, m.Market)
		}
		impactParams := opts.impactParams()
		acc.SetLimitations(Limitations(LimitationOptions{
			LiquidateAfter:       opts.MissingPriceLiquidateBars,
			UsesTags:             UsesTags(req.Program.Strategy),
			UsesSwap:             slices.Contains(marketNames, dsl.MarketSwap),
			HasEquity:            slices.Contains(marketNames, dsl.MarketEquity),
			Calendar:             req.Resolved.Calendar,
			FundingColumn:        opts.FundingColumn,
			SlippageBps:          opts.effectiveSlippageBps(),
			RebalanceThreshold:   opts.RebalanceThreshold,
			FillMode:             opts.fillMode(),
			HasAdjFactor:         opts.HasAdjFactor,
			HasLimitPct:          opts.HasLimitPct,
			CompactBars:          opts.CompactBars,
			IsCompute:            opts.IsCompute,
			StockMarket:          opts.stockMarket(),
			ImpactCoeff:          impactParams.ImpactCoeff,
			MaxImpactBps:         impactParams.MaxImpactBps,
			MaxParticipationRate: impactParams.MaxParticipationRate,
		}))
	}
	exec := NewExecutor(req.Resolved, duration, opts)
	var session *engine.EvalSession
	var fastRunner *simFastRunner
	if req.EvaluateBarFn == nil {
		session = engine.NewEvalSession(req.Program)
		if !req.Program.Strategy.HasPairs() {
			fastRunner = newSimFastRunner(req.Program, req.Resolved, req.Markets, req.Members, opts, session, exec)
		}
	}
	evalOpts := engine.EvaluateOptions{Explain: opts.Explain, Session: session}
	state := req.State
	bars := req.Bars
	chunk := opts.chunkBars()
	tuned := opts.IsCompute && len(req.Program.Params) > 0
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
		if session != nil {
			session.MaterializeState(&state)
		}
		return Result{Metrics: acc.Finish(), Bars: recorded, FinalState: state, FinalBook: exec.Book()}, runErr
	}

	if useColumnar {
		var next engine.ParamSet
		for start := 0; start < len(bars); start += chunk {
			segment := bars[start:min(start+chunk, len(bars))]
			colMarkets, lerr := colSrc.LoadColumnar(ctx, segment, next)
			if lerr != nil {
				return exitWith(lerr)
			}
			if req.Abort != nil {
				if aerr := req.Abort(ctx); aerr != nil {
					return exitWith(aerr)
				}
			}
			next = nil
			if end := colSrc.End(); !end.IsZero() {
				if cut := sort.Search(len(bars), func(i int) bool { return !bars[i].StorageStart.Before(end) }); cut < len(bars) {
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
				exec.SeedPreviousDayColumnar(segment[0], req.Markets, colMarkets)
			}
			fastRunner.bindColumnarChunk(colMarkets)
			for idx, bar := range segment {
				decision, cf, eerr := fastRunner.evaluateAndExtractColumnar(ctx, colMarkets, bar, state, true)
				if eerr != nil {
					return exitWith(eerr)
				}
				if tuned && decision.Status == engine.StatusOK && cf != nil {
					outcome := engine.EvaluateParamsColumns(req.Program, cf, req.Resolved.FactorParams, session)
					if len(outcome.Params) > 0 {
						next = outcome.Params
					}
					decision.Summary.Notes = append(decision.Summary.Notes, outcome.Notes...)
				}
				key := bar.StorageStart.Unix()
				if rejected := colSrc.Rejected(key); len(rejected) > 0 {
					decision.Summary.Notes = append(decision.Summary.Notes, rejected...)
					if req.OnRejected != nil {
						req.OnRejected(bar, rejected)
					}
				}
				settled, serr := fastRunner.settleColumnar(bar, decision, colSrc.Applied(key), start+idx == len(bars)-1, req.OnSegmentFlush != nil)
				if serr != nil {
					return exitWith(serr)
				}
				if decision.Status == engine.StatusOK {
					state = decision.State
				}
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
							if session != nil {
								session.MaterializeState(&state)
							}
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
						if session != nil {
							session.MaterializeState(&state)
						}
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
				if session != nil {
					session.MaterializeState(&state)
				}
				return Result{Metrics: acc.Finish(), Bars: recorded, FinalState: state, FinalBook: exec.Book()}, ferr
			}
		}
		if session != nil {
			session.MaterializeState(&state)
		}
		return Result{
			Metrics:    acc.Finish(),
			Bars:       recorded,
			FinalState: state,
			FinalBook:  exec.Book(),
		}, nil
	}

	var next engine.ParamSet
	for start := 0; start < len(bars); start += chunk {
		segment := bars[start:min(start+chunk, len(bars))]
		segments, err := req.Source.Load(ctx, segment, next)
		if err != nil {
			return exitWith(err)
		}
		if req.Abort != nil {
			if err := req.Abort(ctx); err != nil {
				return exitWith(err)
			}
		}
		next = nil
		if end := req.Source.End(); !end.IsZero() {
			if cut := sort.Search(len(bars), func(i int) bool { return !bars[i].StorageStart.Before(end) }); cut < len(bars) {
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
			exec.SeedPreviousDay(segment[0], req.Markets, segments)
		}
		if fastRunner != nil {
			fastRunner.onNewChunk()
		}
		for idx, bar := range segment {
			var (
				decision engine.Decision
				cf       *engine.ColumnFrame
				f        engine.Frame
				err      error
			)
			if fastRunner != nil {
				decision, cf, err = fastRunner.evaluateAndExtract(ctx, segments, bar, state)
			} else if req.EvaluateBarFn != nil {
				decision, f, err = req.EvaluateBarFn(ctx, req.Program, req.Resolved, req.Markets, req.Members, segments, bar, state)
			} else {
				decision, cf, f, err = EvaluateBarWithOptions(ctx, req.Program, req.Resolved, req.Markets, req.Members, segments, bar, state, evalOpts)
			}
			if err != nil {
				return exitWith(err)
			}
			if tuned && decision.Status == engine.StatusOK {
				var outcome engine.ParamOutcome
				if cf != nil {
					outcome = engine.EvaluateParamsColumns(req.Program, cf, req.Resolved.FactorParams, session)
				} else {
					outcome = engine.EvaluateParams(req.Program, f, req.Resolved.FactorParams)
				}
				if len(outcome.Params) > 0 {
					next = outcome.Params
				}
				decision.Summary.Notes = append(decision.Summary.Notes, outcome.Notes...)
			}
			key := bar.StorageStart.Unix()
			if rejected := req.Source.Rejected(key); len(rejected) > 0 {
				decision.Summary.Notes = append(decision.Summary.Notes, rejected...)
				if req.OnRejected != nil {
					req.OnRejected(bar, rejected)
				}
			}
			var settled SettleResult
			if fastRunner != nil && fastRunner.useSlotSettle && cf != nil {
				settled, err = fastRunner.settleDirect(bar, decision, req.Source.Applied(key))
				if err != nil {
					return exitWith(err)
				}
			} else {
				tradable, suspended := dynamicMarketState(req.Markets, bar.BarEnd)
				closePrices := filterValuesWithTradable(tradable, BarPrices(req.Markets, segments, key))
				var openPrices, adjFactors, limitPcts, amounts map[string]float64
				if opts.fillMode() == FillNextOpen {
					openPrices = filterValuesWithTradable(tradable, BarColumn(req.Markets, segments, key, "open"))
				}
				if opts.HasAdjFactor {
					adjFactors = filterValuesWithTradable(tradable, BarColumn(req.Markets, segments, key, "adj_factor"))
				}
				if opts.HasLimitPct {
					limitPcts = filterValuesWithTradable(tradable, BarColumn(req.Markets, segments, key, "limit_pct"))
				}
				if opts.needsAmountsMap() {
					amounts = filterValuesWithTradable(tradable, BarAmounts(req.Markets, segments, key))
				}
				funding := filterValuesWithTradable(tradable, BarFunding(req.Markets, segments, key, opts.FundingColumn))
				settled, err = exec.Settle(SettleInput{
					Bar:           bar,
					Decision:      decision,
					ClosePrices:   closePrices,
					OpenPrices:    openPrices,
					AdjFactors:    adjFactors,
					LimitPcts:     limitPcts,
					Amounts:       amounts,
					Funding:       funding,
					SuspendedKeys: suspended,
					Params:        req.Source.Applied(key),
					IsLastBar:     start+idx == len(bars)-1,
				})
				if err != nil {
					return exitWith(err)
				}
			}
			if decision.Status == engine.StatusOK {
				state = decision.State
			}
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
						if session != nil {
							session.MaterializeState(&state)
						}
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
					if session != nil {
						session.MaterializeState(&state)
					}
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
			if session != nil {
				session.MaterializeState(&state)
			}
			return Result{Metrics: acc.Finish(), Bars: recorded, FinalState: state, FinalBook: exec.Book()}, err
		}
	}
	if session != nil {
		session.MaterializeState(&state)
	}
	return Result{
		Metrics:    acc.Finish(),
		Bars:       recorded,
		FinalState: state,
		FinalBook:  exec.Book(),
	}, nil
}
