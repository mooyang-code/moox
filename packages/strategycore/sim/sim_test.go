package sim

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/strategycore/book"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/pool"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

func TestRunSubjectLifecycleUnlistedSuspendedDelisted(t *testing.T) {
	strategy, err := dsl.Parse([]byte(`name: lifecycle
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 2}
    weight: {total: 1}
portfolio:
  max_missing: 1
`))
	require.NoError(t, err)
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(6*time.Hour), 100)
	require.NoError(t, err)
	require.Len(t, bars, 6)

	// 场景：
	// - Bar 0: A, B 正常上市可交易；C 尚未上市（即使数据里误带一行也不能被选中）
	// - Bar 1: A 停牌（已持仓，须冻结 hold 且不成交）；B 正常；C 正式上市且得分最高 -> 组合应为 A(0.5 hold) + C(0.5)
	// - Bar 2: A 复牌恢复交易；B 退市 -> 组合重新按得分选 A, C
	// - Bar 3: A 退市（不再活跃也不停牌，且停产行情）-> 目标不再含 A，B 也已退市，只选 C；A 在账本中连续缺价
	// - Bar 4..5: A 缺价满 2 根后被账本按最后价清算，只剩 C
	rows := map[int64]map[string]frame.Row{}
	addRow := func(barIdx int, id string, closePrice, m float64) {
		at := bars[barIdx].StorageStart
		if rows[at.Unix()] == nil {
			rows[at.Unix()] = map[string]frame.Row{}
		}
		rows[at.Unix()][id] = frame.Row{
			SubjectID: id,
			DataTime:  at,
			Values:    map[string]float64{"close": closePrice, "m": m},
		}
	}
	// Bar 0: C 未上市但有脏行，应被 SubjectsAt(barEnd) 排除
	addRow(0, "A", 10, 100)
	addRow(0, "B", 10, 50)
	addRow(0, "C", 10, 999)
	// Bar 1: A 停牌（即便保留前值行也不成交），B=50, C=200 新上市
	addRow(1, "A", 10, 100)
	addRow(1, "B", 10, 50)
	addRow(1, "C", 10, 200)
	// Bar 2: A 复牌涨到 12，C=11
	addRow(2, "A", 12, 80)
	addRow(2, "C", 11, 200)
	// Bar 3..5: A 已退市（无行），C 正常交易
	addRow(3, "C", 12, 200)
	addRow(4, "C", 13, 200)
	addRow(5, "C", 14, 200)

	subjectsAt := func(barEnd time.Time) []frame.Subject {
		switch barEnd {
		case bars[0].BarEnd:
			return []frame.Subject{
				{SubjectID: "A", Active: true},
				{SubjectID: "B", Active: true},
				{SubjectID: "C", Active: false}, // 未上市
			}
		case bars[1].BarEnd:
			return []frame.Subject{
				{SubjectID: "A", Active: false, Suspended: true}, // 停牌
				{SubjectID: "B", Active: true},
				{SubjectID: "C", Active: true}, // 刚上市
			}
		case bars[2].BarEnd:
			return []frame.Subject{
				{SubjectID: "A", Active: true},  // 复牌
				{SubjectID: "B", Active: false}, // 退市
				{SubjectID: "C", Active: true},
			}
		default:
			return []frame.Subject{
				{SubjectID: "A", Active: false}, // 退市
				{SubjectID: "B", Active: false}, // 退市
				{SubjectID: "C", Active: true},
			}
		}
	}

	res, err := Run(context.Background(), RunRequest{
		Program:  program,
		Resolved: resolved,
		Markets:  []Market{{Market: dsl.MarketSpot, SubjectsAt: subjectsAt}},
		Bars:     bars,
		Source: &MemorySource{
			Segments: map[string]MarketSegment{
				dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}},
			},
		},
		Options: Options{
			InitialEquity:             100,
			MissingPriceLiquidateBars: 2,
			LiquidateSet:              true,
			RecordBars:                true,
			Explain:                   true,
		},
	})
	require.NoError(t, err)
	require.Len(t, res.Bars, 6)

	// Bar 0: C 未上市不能被选中，应选 A、B
	bar0Targets := map[string]bool{}
	for _, tgt := range res.Bars[0].Decision.Targets {
		bar0Targets[tgt.InstrumentID] = true
	}
	require.Equal(t, map[string]bool{"A": true, "B": true}, bar0Targets)

	// Bar 1: A 停牌持仓应被冻结为 hold，剩余预算由 B、C 分配（与线上 suspended_hold 一致）
	bar1Targets := map[string]engine.Target{}
	for _, tgt := range res.Bars[1].Decision.Targets {
		bar1Targets[tgt.InstrumentID] = tgt
	}
	require.True(t, bar1Targets["A"].Hold, "停牌持仓 A 应输出 hold 冻结")
	require.Contains(t, bar1Targets, "C", "新上市 C 应进入目标")
	require.Equal(t, 1, res.Bars[1].Frozen, "停牌期账本应冻结 A")

	// Bar 2: A 复牌恢复交易（不再冻结）；B 退市且无行，从目标移除并在账本进入缺价冻结第 1 根
	bar2Targets := map[string]engine.Target{}
	for _, tgt := range res.Bars[2].Decision.Targets {
		bar2Targets[tgt.InstrumentID] = tgt
	}
	require.Contains(t, bar2Targets, "A")
	require.False(t, bar2Targets["A"].Hold, "A 复牌后应解除 hold")
	require.NotContains(t, bar2Targets, "B", "B 退市后应从目标移除")
	require.Equal(t, 1, res.Bars[2].Frozen, "退市且无行的 B 处于缺价冻结第 1 根")

	// Bar 3: B 缺价满 2 根被清算；A 退市无行进入缺价冻结第 1 根，仅剩 C 在目标中
	require.Equal(t, []string{"B|spot"}, res.Bars[3].Outcome.Liquidated)
	for _, tgt := range res.Bars[3].Decision.Targets {
		require.Equal(t, "C", tgt.InstrumentID)
	}
	// Bar 4: A 缺价满 2 根被清算；之后只持 C 且无冻结
	require.Equal(t, []string{"A|spot"}, res.Bars[4].Outcome.Liquidated)
	require.Equal(t, 0, res.Bars[4].Frozen)
	require.Equal(t, 2, res.Metrics.Liquidations)
}

func TestRunEarlyStopAndRecordBarsFalse(t *testing.T) {
	strategy, err := dsl.Parse([]byte(`name: early_stop
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
`))
	require.NoError(t, err)
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(10*time.Hour), 100)
	require.NoError(t, err)

	rows := map[int64]map[string]frame.Row{}
	for i, bar := range bars {
		rows[bar.StorageStart.Unix()] = map[string]frame.Row{
			"A": {SubjectID: "A", DataTime: bar.StorageStart, Values: map[string]float64{"close": float64(100 - i*5), "m": 1}},
		}
	}
	res, err := Run(context.Background(), RunRequest{
		Program:  program,
		Resolved: resolved,
		Markets:  []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{{SubjectID: "A", Active: true}}}},
		Bars:     bars,
		Source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
		Options: Options{
			InitialEquity: 100,
			RecordBars:    false,
			EarlyStop: func(info EarlyStopInfo) bool {
				return info.BarIndex >= 3
			},
		},
	})
	require.NoError(t, err)
	require.True(t, res.StoppedEarly)
	require.Nil(t, res.Bars)
	require.Equal(t, 4, res.Metrics.Bars)
}

func TestEvaluateSplitPureStruct(t *testing.T) {
	start := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	bars := make([]BarSample, 400)
	eq := 1.0
	for i := range bars {
		eq *= 1.0005
		bars[i] = BarSample{
			BarEndTime: start.Add(time.Duration(i) * time.Hour),
			Status:     engine.StatusOK,
			Equity:     eq,
			Turnover:   0.05,
		}
	}
	splitAt := bars[199].BarEndTime
	eval, err := EvaluateSplit(SplitInput{Bar: "1h", Calendar: period.DefaultCalendar, FillMode: FillClose, InitialEquity: 1}, bars, splitAt)
	require.NoError(t, err)
	require.Equal(t, 200, eval.InSample.Bars)
	require.Equal(t, 200, eval.OutOfSample.Bars)
	require.NotNil(t, eval.InSample.AnnualizedReturn)
	require.NotNil(t, eval.OutOfSample.AnnualizedReturn)
}

func TestBookFreezeHalfPricedPairsKeepsSurvivingCloseForLimits(t *testing.T) {
	resolved := frame.Resolved{Calendar: period.DefaultCalendar, Bar: "1h"}
	simBook := NewBook(resolved, time.Hour, Options{
		InitialEquity: 1,
		FillMode:      FillNextOpen,
		HasLimitPct:   true,
	})
	bar0, _ := period.FromStorageStart(period.DefaultCalendar, "1h", origin)
	bar1, _ := period.FromStorageStart(period.DefaultCalendar, "1h", origin.Add(time.Hour))
	bar2, _ := period.FromStorageStart(period.DefaultCalendar, "1h", origin.Add(2*time.Hour))
	decPair := engine.Decision{Status: engine.StatusOK, Targets: []engine.Target{
		{InstrumentID: "A", Market: dsl.MarketSpot, Weight: mustDecSim(t, "0.5"), PairID: "p1"},
		{InstrumentID: "A", Market: dsl.MarketSwap, Weight: mustDecSim(t, "-0.5"), PairID: "p1"},
	}}
	_, err := simBook.Settle(SettleInput{Bar: bar0, Decision: decPair, OpenPrices: map[string]float64{"A|spot": 100, "A|swap": 100}, ClosePrices: map[string]float64{"A|spot": 100, "A|swap": 100}})
	require.NoError(t, err)
	_, err = simBook.Settle(SettleInput{Bar: bar1, Decision: decPair, OpenPrices: map[string]float64{"A|spot": 100, "A|swap": 100}, ClosePrices: map[string]float64{"A|spot": 150}})
	require.NoError(t, err)
	require.Equal(t, 150.0, simBook.limits.currClose["A|spot"], "FreezeHalfPricedPairs 不应污染存活腿的原始收盘价")
	_, err = simBook.Settle(SettleInput{Bar: bar2, Decision: decPair, OpenPrices: map[string]float64{"A|spot": 110, "A|swap": 110}, ClosePrices: map[string]float64{"A|spot": 110, "A|swap": 110}})
	require.NoError(t, err)
	require.InDelta(t, 1.0, simBook.PositionBook().Equity(), 1e-12)
}

func mustDecSim(t *testing.T, s string) quant.Decimal {
	t.Helper()
	d, err := quant.Parse(s)
	require.NoError(t, err)
	return d
}

func TestAccumulatorUnroundedQuarterlyProductExact(t *testing.T) {
	acc := NewAccumulatorForBar(100.0, period.DefaultCalendar, "1d", 24*time.Hour, false)
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	eq := 100.0
	for i := 0; i < 400; i++ {
		day := start.AddDate(0, 0, i)
		prevEq := eq
		eq *= 1 + 0.0003*float64((i%5)-2)
		acc.AddDetailed(day.Add(24*time.Hour), true, true, "", book.Outcome{EquityBefore: prevEq, EquityAfter: eq}, 1, BarContext{})
	}
	unroundedQ := acc.buildBreakdown(quarterKeyOf, 365)
	rawQProd := 1.0
	for _, q := range unroundedQ {
		rawQProd *= 1 + q.TotalReturn
	}
	require.InDelta(t, eq/100.0-1, rawQProd-1, 1e-12)
	require.Len(t, acc.DailyPoints(), 400)
}

func TestPairSuspendedWithForwardFilledPriceCloseAndNextOpen(t *testing.T) {
	for _, fillMode := range []string{FillClose, FillNextOpen} {
		t.Run(fillMode, func(t *testing.T) {
			resolved := frame.Resolved{Calendar: period.DefaultCalendar, Bar: "1h"}
			simBook := NewBook(resolved, time.Hour, Options{
				InitialEquity:             100,
				FillMode:                  fillMode,
				MissingPriceLiquidateBars: 2,
				LiquidateSet:              true,
				HasLimitPct:               true,
			})
			pairDec := engine.Decision{Status: engine.StatusOK, Targets: []engine.Target{
				{InstrumentID: "A", Market: dsl.MarketSpot, Weight: mustDecSim(t, "0.5"), PairID: "p1"},
				{InstrumentID: "A", Market: dsl.MarketSwap, Weight: mustDecSim(t, "-0.5"), PairID: "p1"},
			}}
			barAt := func(h int) period.PeriodBoundaries {
				b, err := period.FromStorageStart(period.DefaultCalendar, "1h", origin.Add(time.Duration(h)*time.Hour))
				require.NoError(t, err)
				return b
			}
			// Bar 0 & Bar 1: 两腿均正常 100 建仓（next_open 在 Bar 1 开盘建仓）。
			for h := 0; h <= 1; h++ {
				_, err := simBook.Settle(SettleInput{
					Bar:         barAt(h),
					Decision:    pairDec,
					OpenPrices:  map[string]float64{"A|spot": 100, "A|swap": 100},
					ClosePrices: map[string]float64{"A|spot": 100, "A|swap": 100},
				})
				require.NoError(t, err)
			}
			require.Equal(t, 2, simBook.PositionBook().Holdings())
			require.InDelta(t, 100.0, simBook.PositionBook().Equity(), 1e-12)

			// Bar 2..5（连续 4 根 > LiquidateAfter=2）：A|swap 停牌但带前向填充价 100，A|spot 暴涨至 150。
			// 正确语义：先剥离停牌价再做配对冻结 → 两条腿同步冻结、权益保持 100、且两条腿均不被强平清算。
			for h := 2; h <= 5; h++ {
				res, err := simBook.Settle(SettleInput{
					Bar:           barAt(h),
					Decision:      pairDec,
					OpenPrices:    map[string]float64{"A|spot": 150, "A|swap": 100},
					ClosePrices:   map[string]float64{"A|spot": 150, "A|swap": 100},
					SuspendedKeys: map[string]bool{"A|swap": true},
				})
				require.NoError(t, err)
				require.Empty(t, res.Bar.Outcome.Liquidated, "停牌配对第 %d 根不应触发清算", h)
				require.Equal(t, 2, simBook.PositionBook().Holdings(), "停牌配对第 %d 根双腿应保持在账本中", h)
				require.InDelta(t, 100.0, res.Bar.Outcome.EquityAfter, 1e-12, "停牌腿带填充价时不应产生单边虚假盈亏")
			}

			// Bar 6: A|swap 复牌，两腿同价 120 同步结算，对冲净权益仍严格为 100。
			res, err := simBook.Settle(SettleInput{
				Bar:         barAt(6),
				Decision:    pairDec,
				OpenPrices:  map[string]float64{"A|spot": 120, "A|swap": 120},
				ClosePrices: map[string]float64{"A|spot": 120, "A|swap": 120},
			})
			require.NoError(t, err)
			require.InDelta(t, 100.0, res.Bar.Outcome.EquityAfter, 1e-12, "复牌后配对净权益应严格为 100")
		})
	}
}

func TestLongSuspensionDoesNotLiquidateAndDelistWithDirtyRowLiquidates(t *testing.T) {
	strategy, err := dsl.Parse([]byte(`name: long_susp
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`))
	require.NoError(t, err)
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(10*time.Hour), 100)
	require.NoError(t, err)

	rows := map[int64]map[string]frame.Row{}
	for i, b := range bars {
		priceA := 10.0
		if i == 5 {
			priceA = 15.0 // 复牌跳空 +50%
		}
		if i >= 6 {
			priceA = 99.0 // 退市后残留的脏填充行，必须被 filterTradableValues 剥离，不能假成交
		}
		rows[b.StorageStart.Unix()] = map[string]frame.Row{
			"A": {SubjectID: "A", DataTime: b.StorageStart, Values: map[string]float64{"close": priceA, "m": 100}},
			"B": {SubjectID: "B", DataTime: b.StorageStart, Values: map[string]float64{"close": 10.0, "m": 10}},
		}
	}
	subjectsAt := func(barEnd time.Time) []frame.Subject {
		switch {
		case barEnd.Equal(bars[0].BarEnd):
			return []frame.Subject{{SubjectID: "A", Active: true}, {SubjectID: "B", Active: true}}
		case !barEnd.After(bars[4].BarEnd):
			// Bar 1..4 连续 4 根停牌（超过 LiquidateAfter=2）
			return []frame.Subject{{SubjectID: "A", Active: true, Suspended: true}, {SubjectID: "B", Active: true}}
		case barEnd.Equal(bars[5].BarEnd):
			// Bar 5 复牌
			return []frame.Subject{{SubjectID: "A", Active: true}, {SubjectID: "B", Active: true}}
		default:
			// Bar 6..9 退市（Active=false, Suspended=false）
			return []frame.Subject{{SubjectID: "A", Active: false}, {SubjectID: "B", Active: true}}
		}
	}

	res, err := Run(context.Background(), RunRequest{
		Program:  program,
		Resolved: resolved,
		Markets:  []Market{{Market: dsl.MarketSpot, SubjectsAt: subjectsAt}},
		Bars:     bars,
		Source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
		Options: Options{
			InitialEquity:             100,
			MissingPriceLiquidateBars: 2,
			LiquidateSet:              true,
			RecordBars:                true,
		},
	})
	require.NoError(t, err)
	// Bar 1..4 持续停牌期间，A 始终保持冻结且不被清算，权益保持 100。
	for i := 1; i <= 4; i++ {
		require.Empty(t, res.Bars[i].Outcome.Liquidated, "连续停牌第 %d 根不应强平", i)
		require.Equal(t, 1, res.Bars[i].Frozen)
		require.InDelta(t, 100.0, res.Bars[i].Outcome.EquityAfter, 1e-12)
	}
	// Bar 5 复牌，A 跳空到 15，权益完整捕获 +50% 复牌跳空收益。
	require.InDelta(t, 150.0, res.Bars[5].Outcome.EquityAfter, 1e-12)
	// Bar 6 退市第 1 根：尽管 rows 里有脏价 99，但被剥离，A 冻结、权益维持 150。
	require.Equal(t, 1, res.Bars[6].Frozen)
	require.Empty(t, res.Bars[6].Outcome.Liquidated)
	require.InDelta(t, 150.0, res.Bars[6].Outcome.EquityAfter, 1e-12)
	// Bar 7 退市满 2 根：按最后有效价 15 清算（不是脏价 99），权益保持 150。
	require.Equal(t, []string{"A|spot"}, res.Bars[7].Outcome.Liquidated)
	require.InDelta(t, 150.0, res.Bars[7].Outcome.EquityAfter, 1e-12)
}

func TestEvaluateBarMultiMarketNoDirtyRowLeakAndNonSelectSuspendedHold(t *testing.T) {
	// 1) select: both, prefer: swap：A 在 spot 活跃、在 swap 未上市（带脏行），不应在 swap 建仓。
	stratBoth, err := dsl.Parse([]byte(`name: both_leak
bar: 1h
market: {select: both, prefer: swap}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`))
	require.NoError(t, err)
	resBoth := frame.NewResolved(stratBoth, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	progBoth, err := dsl.Compile(stratBoth, resBoth.CompileColumns())
	require.NoError(t, err)

	bar0, err := period.FromStorageStart(period.DefaultCalendar, "1h", origin)
	require.NoError(t, err)
	key := bar0.StorageStart.Unix()
	segs := map[string]MarketSegment{
		dsl.MarketSpot: {Rows: frame.RangeRows{Bars: map[int64]map[string]frame.Row{
			key: {"A": {SubjectID: "A", DataTime: bar0.StorageStart, Values: map[string]float64{"close": 10, "m": 5}}},
		}}},
		dsl.MarketSwap: {Rows: frame.RangeRows{Bars: map[int64]map[string]frame.Row{
			key: {"A": {SubjectID: "A", DataTime: bar0.StorageStart, Values: map[string]float64{"close": 10, "m": 5}}}, // swap 脏行
		}}},
	}
	marketsBoth := []Market{
		{Market: dsl.MarketSpot, SubjectsAt: func(time.Time) []frame.Subject { return []frame.Subject{{SubjectID: "A", Active: true}} }},
		{Market: dsl.MarketSwap, SubjectsAt: func(time.Time) []frame.Subject { return []frame.Subject{{SubjectID: "A", Active: false}} }},
	}
	dec, _, err := EvaluateBar(context.Background(), progBoth, resBoth, marketsBoth, nil, segs, bar0, engine.State{})
	require.NoError(t, err)
	require.Equal(t, engine.StatusOK, dec.Status)
	require.Len(t, dec.Targets, 1)
	require.Equal(t, dsl.MarketSpot, dec.Targets[0].Market, "swap 未上市的脏行不得泄漏进帧并触发 swap 建仓")

	// 2) select: spot, prefer: swap：A 上期仅在 swap 持仓，当期 spot 与 swap 同时停牌 → A 须留在基础集合并按 suspended_hold 冻结。
	stratPref, err := dsl.Parse([]byte(`name: pref_susp
bar: 1h
market: {select: spot, prefer: swap}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 0.5}
portfolio:
  max_missing: 1
`))
	require.NoError(t, err)
	resPref := frame.NewResolved(stratPref, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	progPref, err := dsl.Compile(stratPref, resPref.CompileColumns())
	require.NoError(t, err)

	prevState := engine.State{
		Rules:   map[string]engine.RuleState{"r": {Held: []string{"A"}}},
		Targets: map[string]quant.Decimal{"A|swap": quant.Must("0.5")},
	}
	segsPref := map[string]MarketSegment{
		dsl.MarketSpot: {Rows: frame.RangeRows{Bars: map[int64]map[string]frame.Row{
			key: {"B": {SubjectID: "B", DataTime: bar0.StorageStart, Values: map[string]float64{"close": 10, "m": 5}}},
		}}},
		dsl.MarketSwap: {Rows: frame.RangeRows{Bars: map[int64]map[string]frame.Row{
			key: {"B": {SubjectID: "B", DataTime: bar0.StorageStart, Values: map[string]float64{"close": 10, "m": 5}}},
		}}},
	}
	marketsPref := []Market{
		{Market: dsl.MarketSpot, SubjectsAt: func(time.Time) []frame.Subject {
			return []frame.Subject{
				{SubjectID: "A", Active: false, Suspended: true},
				{SubjectID: "B", Active: true},
			}
		}},
		{Market: dsl.MarketSwap, SubjectsAt: func(time.Time) []frame.Subject {
			return []frame.Subject{
				{SubjectID: "A", Active: false, Suspended: true},
				{SubjectID: "B", Active: true},
			}
		}},
	}
	decPref, _, err := EvaluateBar(context.Background(), progPref, resPref, marketsPref, nil, segsPref, bar0, prevState)
	require.NoError(t, err)
	require.Equal(t, engine.StatusOK, decPref.Status)
	var heldA bool
	for _, tgt := range decPref.Targets {
		if tgt.InstrumentID == "A" && tgt.Market == dsl.MarketSwap && tgt.Hold {
			heldA = true
		}
	}
	require.True(t, heldA, "select: spot, prefer: swap 下仅在 swap 持仓且两市场同时停牌的 A 应按 suspended_hold 冻结保持")
}

func TestRunAndRunPoolOnBarWithEarlyStopAndLiquidateZero(t *testing.T) {
	// 1) LiquidateAfterFor(0, pairStrategy) 必须保持 0（永不清算）。
	pairStrat := dsl.Strategy{
		Rules: []dsl.Rule{{
			ID:        "p",
			Type:      dsl.RuleTypePair,
			OnMissing: &dsl.OnMissing{KeepBars: 5},
		}},
	}
	require.Equal(t, 0, LiquidateAfterFor(0, pairStrat))
	require.Equal(t, 6, LiquidateAfterFor(3, pairStrat))

	// 2) Run 设置 OnBar 时仍正常累计 Metrics 且 EarlyStop 拿到真实 MaxDrawdown。
	strat, err := dsl.Parse([]byte(`name: onbar_es
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
`))
	require.NoError(t, err)
	resolved := frame.NewResolved(strat, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	program, err := dsl.Compile(strat, resolved.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(10*time.Hour), 100)
	require.NoError(t, err)
	rows := map[int64]map[string]frame.Row{}
	for i, bar := range bars {
		rows[bar.StorageStart.Unix()] = map[string]frame.Row{
			"A": {SubjectID: "A", DataTime: bar.StorageStart, Values: map[string]float64{"close": float64(100 - i*5), "m": 1}},
		}
	}
	onBarCount := 0
	var seenDD float64
	res, err := Run(context.Background(), RunRequest{
		Program:  program,
		Resolved: resolved,
		Markets:  []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{{SubjectID: "A", Active: true}}}},
		Bars:     bars,
		Source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
		Options: Options{
			InitialEquity: 100,
			OnBar: func(_ BarRecord, _ PendingMetric) error {
				onBarCount++
				return nil
			},
			EarlyStop: func(info EarlyStopInfo) bool {
				seenDD = info.MaxDrawdown
				return info.MaxDrawdown >= 0.20
			},
		},
	})
	require.NoError(t, err)
	require.True(t, res.StoppedEarly)
	require.Greater(t, onBarCount, 0)
	require.Equal(t, onBarCount, res.Metrics.Bars)
	require.GreaterOrEqual(t, seenDD, 0.20)
	require.GreaterOrEqual(t, res.Metrics.MaxDrawdown, 0.20)

	// 3) OnSegmentFlush 与 EarlyStop 同时启用须显式报错。
	_, err = Run(context.Background(), RunRequest{
		Program:        program,
		Resolved:       resolved,
		Markets:        []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{{SubjectID: "A", Active: true}}}},
		Bars:           bars,
		Source:         &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
		OnSegmentFlush: func(context.Context) error { return nil },
		Options:        Options{EarlyStop: func(EarlyStopInfo) bool { return false }},
	})
	require.Error(t, err)

	// 4) RunPool：两个成员同市场各有独有标的 + OnBar + EarlyStop + 停牌持仓成员账本不强平。
	poolDSL := `name: pool_merge_es
bar: 1h
strategy_pool:
  members:
    - {id: a, strategy: sa}
    - {id: b, strategy: sb}
  allocation: {method: fixed, ratios: {a: 0.5, b: 0.5}}
  fees: {spot_bps: 0}
`
	poolStrat, err := dsl.Parse([]byte(poolDSL))
	require.NoError(t, err)
	poolStrat.Market = dsl.SingleMarket(dsl.MarketSpot)
	poolRes := frame.NewResolved(poolStrat, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	cfg, err := pool.NewConfig(poolStrat, poolRes.Market, map[string]dsl.Strategy{"a": strat, "b": strat}, engine.PoolClock{})
	require.NoError(t, err)

	rowsA := map[int64]map[string]frame.Row{}
	rowsB := map[int64]map[string]frame.Row{}
	for i, bar := range bars {
		px := float64(100 - i*5)
		rowsA[bar.StorageStart.Unix()] = map[string]frame.Row{
			"A": {SubjectID: "A", DataTime: bar.StorageStart, Values: map[string]float64{"close": px, "m": 1}},
		}
		rowsB[bar.StorageStart.Unix()] = map[string]frame.Row{
			"B": {SubjectID: "B", DataTime: bar.StorageStart, Values: map[string]float64{"close": px, "m": 1}},
		}
	}
	poolOnBar := 0
	var poolSeenDD float64
	poolResult, err := RunPool(context.Background(), PoolRunRequest{
		Config:   cfg,
		Resolved: poolRes,
		PricesMarkets: []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{
			{SubjectID: "A", Active: true},
			{SubjectID: "B", Active: true},
		}}},
		Members: []PoolMember{
			{ID: "a", Resolved: resolved, Program: program, Markets: []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{{SubjectID: "A", Active: true}}}}},
			{ID: "b", Resolved: resolved, Program: program, Markets: []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{{SubjectID: "B", Active: true}}}}},
		},
		Bars: bars,
		MemberSources: map[string]BarSource{
			"a": &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsA}}}},
			"b": &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsB}}}},
		},
		Options: Options{
			InitialEquity: 100,
			OnBar: func(rec BarRecord, _ PendingMetric) error {
				poolOnBar++
				require.Equal(t, 2, rec.Holdings, "池级行情应合并两个成员独有的 A 与 B")
				return nil
			},
			EarlyStop: func(info EarlyStopInfo) bool {
				poolSeenDD = info.MaxDrawdown
				return info.MaxDrawdown >= 0.20
			},
		},
	})
	require.NoError(t, err)
	require.True(t, poolResult.StoppedEarly)
	require.Greater(t, poolOnBar, 0)
	require.Equal(t, poolOnBar, poolResult.Metrics.Bars)
	require.GreaterOrEqual(t, poolSeenDD, 0.20)
}

type retreatingEndSource struct {
	MemorySource
	retreatTo time.Time
}

func (s *retreatingEndSource) End() time.Time { return s.retreatTo }

func TestRunRetreatingEndReturnsErrorWithoutPanic(t *testing.T) {
	strat, err := dsl.Parse([]byte(`name: retreat
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
`))
	require.NoError(t, err)
	resolved := frame.NewResolved(strat, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	program, err := dsl.Compile(strat, resolved.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 6, 4, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(6*time.Hour), 100)
	require.NoError(t, err)
	rows := map[int64]map[string]frame.Row{}
	for _, bar := range bars {
		rows[bar.StorageStart.Unix()] = map[string]frame.Row{
			"A": {SubjectID: "A", DataTime: bar.StorageStart, Values: map[string]float64{"close": 10, "m": 1}},
		}
	}
	src := &retreatingEndSource{
		MemorySource: MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
		retreatTo:    bars[0].StorageStart,
	}
	_, err = Run(context.Background(), RunRequest{
		Program:  program,
		Resolved: resolved,
		Markets:  []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{{SubjectID: "A", Active: true}}}},
		Bars:     bars,
		Source:   src,
		Options:  Options{ChunkBars: 2},
	})
	require.Error(t, err)
}

type scriptedEndSource struct {
	MemorySource
	calls int
	endAt func(call int) time.Time
}

func (s *scriptedEndSource) Load(ctx context.Context, segment []period.PeriodBoundaries, next engine.ParamSet) (map[string]MarketSegment, error) {
	s.calls++
	return s.MemorySource.Load(ctx, segment, next)
}

func (s *scriptedEndSource) End() time.Time {
	if s.endAt == nil {
		return time.Time{}
	}
	return s.endAt(s.calls)
}

func TestRunTruncationCutEqualCutLessAndFlushFailure(t *testing.T) {
	strat, err := dsl.Parse([]byte(`name: trunc_flush
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
`))
	require.NoError(t, err)
	resolved := frame.NewResolved(strat, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	program, err := dsl.Compile(strat, resolved.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 6, 5, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(6*time.Hour), 100)
	require.NoError(t, err)
	rows := map[int64]map[string]frame.Row{}
	for _, bar := range bars {
		rows[bar.StorageStart.Unix()] = map[string]frame.Row{
			"A": {SubjectID: "A", DataTime: bar.StorageStart, Values: map[string]float64{"close": 10, "m": 1}},
		}
	}
	mkts := []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{{SubjectID: "A", Active: true}}}}

	// 1) cut == start：第 2 段 Load 时终点恰好落到 bars[2].StorageStart，正常结束并保留第 1 段 2 根。
	srcEq := &scriptedEndSource{
		MemorySource: MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
		endAt: func(call int) time.Time {
			if call >= 2 {
				return bars[2].StorageStart
			}
			return time.Time{}
		},
	}
	resEq, err := Run(context.Background(), RunRequest{
		Program: program, Resolved: resolved, Markets: mkts, Bars: bars, Source: srcEq,
		Options: Options{ChunkBars: 2, RecordBars: true},
	})
	require.NoError(t, err)
	require.Equal(t, 2, resEq.Metrics.Bars)

	// 2) cut < start：第 2 段 Load 时终点退回到已执行区间内部（bars[1].StorageStart），必须报错而不越界。
	srcLt := &scriptedEndSource{
		MemorySource: MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
		endAt: func(call int) time.Time {
			if call >= 2 {
				return bars[1].StorageStart
			}
			return time.Time{}
		},
	}
	_, err = Run(context.Background(), RunRequest{
		Program: program, Resolved: resolved, Markets: mkts, Bars: bars, Source: srcLt,
		Options: Options{ChunkBars: 2},
	})
	require.Error(t, err)

	// 3) OnSegmentFlush 在第 2 段失败：返回的 Metrics 只能包含第 1 段已成功落盘的 2 根。
	flushCalls := 0
	resFlush, err := Run(context.Background(), RunRequest{
		Program: program, Resolved: resolved, Markets: mkts, Bars: bars,
		Source: &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
		OnSegmentFlush: func(context.Context) error {
			flushCalls++
			if flushCalls == 2 {
				return errors.New("disk full")
			}
			return nil
		},
		Options: Options{ChunkBars: 2},
	})
	require.Error(t, err)
	require.Equal(t, 2, resFlush.Metrics.Bars)
}

func TestRunPoolColumnMergeOrderIndependentAndPoolPricesSourceEnd(t *testing.T) {
	strat, err := dsl.Parse([]byte(`name: m_col
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
`))
	require.NoError(t, err)
	resolved := frame.NewResolved(strat, period.DefaultCalendar, "1h", []string{"close", "open", "m"}, nil, nil)
	program, err := dsl.Compile(strat, resolved.CompileColumns())
	require.NoError(t, err)

	poolDSL := `name: pool_merge_order
bar: 1h
strategy_pool:
  members:
    - {id: a, strategy: sa}
    - {id: b, strategy: sb}
  allocation: {method: fixed, ratios: {a: 0.5, b: 0.5}}
  fees: {spot_bps: 0}
`
	poolStrat, err := dsl.Parse([]byte(poolDSL))
	require.NoError(t, err)
	poolStrat.Market = dsl.SingleMarket(dsl.MarketSpot)
	poolRes := frame.NewResolved(poolStrat, period.DefaultCalendar, "1h", []string{"close", "open", "m"}, nil, nil)
	cfg, err := pool.NewConfig(poolStrat, poolRes.Market, map[string]dsl.Strategy{"a": strat, "b": strat}, engine.PoolClock{})
	require.NoError(t, err)

	start := time.Date(2026, 6, 6, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(5*time.Hour), 100)
	require.NoError(t, err)

	// 成员数据：一个缺 open，一个带 open（同标的 A），交换顺序后 next_open 成交额与持仓必须完全一致。
	rowsNoOpen := map[int64]map[string]frame.Row{}
	rowsWithOpen := map[int64]map[string]frame.Row{}
	for _, b := range bars {
		rowsNoOpen[b.StorageStart.Unix()] = map[string]frame.Row{
			"A": {SubjectID: "A", DataTime: b.StorageStart, Values: map[string]float64{"close": 100, "m": 1}},
		}
		rowsWithOpen[b.StorageStart.Unix()] = map[string]frame.Row{
			"A": {SubjectID: "A", DataTime: b.StorageStart, Values: map[string]float64{"close": 100, "open": 100, "m": 1}},
		}
	}
	mkt := []Market{{Market: dsl.MarketSpot, Subjects: []frame.Subject{{SubjectID: "A", Active: true}}}}
	runOrder := func(srcA, srcB BarSource) Result {
		res, runErr := RunPool(context.Background(), PoolRunRequest{
			Config:        cfg,
			Resolved:      poolRes,
			PricesMarkets: mkt,
			Members: []PoolMember{
				{ID: "a", Resolved: resolved, Program: program, Markets: mkt},
				{ID: "b", Resolved: resolved, Program: program, Markets: mkt},
			},
			Bars:          bars,
			MemberSources: map[string]BarSource{"a": srcA, "b": srcB},
			Options:       Options{InitialEquity: 100, FillMode: FillNextOpen, RecordBars: true},
		})
		require.NoError(t, runErr)
		return res
	}
	resAB := runOrder(
		&MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsNoOpen}}}},
		&MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsWithOpen}}}},
	)
	resBA := runOrder(
		&MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsWithOpen}}}},
		&MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsNoOpen}}}},
	)
	require.Greater(t, resAB.Metrics.TotalTraded, 0.0, "合并补齐 open 列后 next_open 应正常成交")
	require.Equal(t, resAB.Metrics.TotalTraded, resBA.Metrics.TotalTraded)
	require.Equal(t, resAB.Bars[len(resAB.Bars)-1].Holdings, resBA.Bars[len(resBA.Bars)-1].Holdings)

	// PoolPricesSource.End() 必须生效截短区间。
	poolSrc := &retreatingEndSource{
		MemorySource: MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsWithOpen}}}},
		retreatTo:    bars[3].StorageStart,
	}
	resTrunc, err := RunPool(context.Background(), PoolRunRequest{
		Config:           cfg,
		Resolved:         poolRes,
		PricesMarkets:    mkt,
		PoolPricesSource: poolSrc,
		Members: []PoolMember{
			{ID: "a", Resolved: resolved, Program: program, Markets: mkt},
			{ID: "b", Resolved: resolved, Program: program, Markets: mkt},
		},
		Bars: bars,
		MemberSources: map[string]BarSource{
			"a": &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsNoOpen}}}},
			"b": &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rowsNoOpen}}}},
		},
		Options: Options{InitialEquity: 100, FillMode: FillNextOpen},
	})
	require.NoError(t, err)
	require.Equal(t, 3, resTrunc.Metrics.Bars)

	// PricesMarkets 为空须显式报错。
	_, err = RunPool(context.Background(), PoolRunRequest{
		Config:   cfg,
		Resolved: poolRes,
		Members:  []PoolMember{{ID: "a", Resolved: resolved, Program: program, Markets: mkt}},
		Bars:     bars,
	})
	require.Error(t, err)
}

func TestEvaluateBarFiltersPreviousUnlistedAndSuspendedDirtyRows(t *testing.T) {
	// 1) 上一根未上市的脏行不得通过 bars[-1] 泄漏进当期表达式。
	stratPrev, err := dsl.Parse([]byte(`name: prev_filter
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m - bars[-1].m"
    select: {top: 1}
    weight: {total: 1}
portfolio: {max_missing: 1}
`))
	require.NoError(t, err)
	resPrev := frame.NewResolved(stratPrev, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	progPrev, err := dsl.Compile(stratPrev, resPrev.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 6, 7, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(2*time.Hour), 10)
	require.NoError(t, err)
	segsPrev := map[string]MarketSegment{
		dsl.MarketSpot: {Rows: frame.RangeRows{Bars: map[int64]map[string]frame.Row{
			bars[0].StorageStart.Unix(): {
				"A": {SubjectID: "A", DataTime: bars[0].StorageStart, Values: map[string]float64{"close": 10, "m": 10}},
				"C": {SubjectID: "C", DataTime: bars[0].StorageStart, Values: map[string]float64{"close": 10, "m": 1}}, // C 在 Bar 0 尚未上市的脏行
			},
			bars[1].StorageStart.Unix(): {
				"A": {SubjectID: "A", DataTime: bars[1].StorageStart, Values: map[string]float64{"close": 10, "m": 12}},
				"C": {SubjectID: "C", DataTime: bars[1].StorageStart, Values: map[string]float64{"close": 10, "m": 100}},
			},
		}}},
	}
	mktPrev := []Market{{
		Market: dsl.MarketSpot,
		SubjectsAt: func(barEnd time.Time) []frame.Subject {
			if barEnd.Equal(bars[0].BarEnd) {
				return []frame.Subject{{SubjectID: "A", Active: true}, {SubjectID: "C", Active: false}}
			}
			return []frame.Subject{{SubjectID: "A", Active: true}, {SubjectID: "C", Active: true}}
		},
	}}
	decPrev, _, err := EvaluateBar(context.Background(), progPrev, resPrev, mktPrev, nil, segsPrev, bars[1], engine.State{})
	require.NoError(t, err)
	require.Len(t, decPrev.Targets, 1)
	require.Equal(t, "A", decPrev.Targets[0].InstrumentID, "C 在上一根未上市，脏 bars[-1] 行必须被过滤，不能凭 m - bars[-1].m 入选")

	// 2) 零列规则下，停牌已持仓标的带前向填充脏行时必须被过滤出 Current（不能被当作正常可交易行求值）。
	stratZero, err := dsl.Parse([]byte(`name: susp_dirty_row
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "0"
    select: {top: 2}
    hold:
      entry: "sig > 1"
      exit: "sig < 0"
    weight:
      total: 0.9
      method: column
      column: w
portfolio: {max_missing: 1}
`))
	require.NoError(t, err)
	resZero := frame.NewResolved(stratZero, period.DefaultCalendar, "1h", []string{"close", "sig", "w"}, nil, nil)
	progZero, err := dsl.Compile(stratZero, resZero.CompileColumns())
	require.NoError(t, err)
	prevState := engine.State{
		Targets: map[string]quant.Decimal{"A|spot": quant.Must("0.3"), "B|spot": quant.Must("0.6")},
		Rules: map[string]engine.RuleState{
			"r": {Held: []string{"A", "B"}, Hold: &engine.HoldState{Entered: map[string]int64{"A": bars[0].BarIndex - 1, "B": bars[0].BarIndex - 1}}},
		},
	}
	segsZero := map[string]MarketSegment{
		dsl.MarketSpot: {Rows: frame.RangeRows{Bars: map[int64]map[string]frame.Row{
			bars[0].StorageStart.Unix(): {
				"A": {SubjectID: "A", DataTime: bars[0].StorageStart, Values: map[string]float64{"close": 10, "sig": 0.5, "w": 9999}}, // 停牌脏填充行
				"B": {SubjectID: "B", DataTime: bars[0].StorageStart, Values: map[string]float64{"close": 10, "sig": 0.5, "w": 1}},
			},
		}}},
	}
	mktZero := []Market{{
		Market: dsl.MarketSpot,
		SubjectsAt: func(time.Time) []frame.Subject {
			return []frame.Subject{
				{SubjectID: "A", Active: false, Suspended: true},
				{SubjectID: "B", Active: true},
			}
		},
	}}
	decZero, _, err := EvaluateBar(context.Background(), progZero, resZero, mktZero, nil, segsZero, bars[0], prevState)
	require.NoError(t, err)
	byID := map[string]engine.Target{}
	for _, tgt := range decZero.Targets {
		byID[tgt.InstrumentID] = tgt
	}
	require.True(t, byID["A"].Hold, "停牌持仓 A 应保持冻结")
	// 若脏行 w=9999 泄漏进 holdWeightValues，B 的归一化权重会被压成 ~0.00009；正确剥离后 A 走均值占位(=1)，B 应分得 0.45！
	require.Equal(t, "0.45", byID["B"].Weight.String(), "停牌持仓前向填充脏权重列 w=9999 不得污染其他标的归一化权重")
}
