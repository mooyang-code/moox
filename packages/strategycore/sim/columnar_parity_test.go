package sim

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/stockrule"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/pool"
	"github.com/mooyang-code/moox/packages/strategycore/position"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

func assertFloatBitEqual(t *testing.T, label string, want, got float64) {
	t.Helper()
	if math.IsNaN(want) {
		require.True(t, math.IsNaN(got), "%s: want NaN, got %v", label, got)
		return
	}
	require.Equal(t, math.Float64bits(want), math.Float64bits(got), "%s: float64 bits differ: want %.17g (%#x), got %.17g (%#x)",
		label, want, math.Float64bits(want), got, math.Float64bits(got))
}

func assertSimResultFullBitExact(t *testing.T, label string, want, got Result, checkBars bool) {
	t.Helper()
	assertSimResultsByteIdentical(t, label, want, got)

	assertFloatBitEqual(t, label+"/FinalEquity", want.Metrics.FinalEquity, got.Metrics.FinalEquity)
	assertFloatBitEqual(t, label+"/TotalReturn", want.Metrics.TotalReturn, got.Metrics.TotalReturn)
	assertFloatBitEqual(t, label+"/MaxDrawdown", want.Metrics.MaxDrawdown, got.Metrics.MaxDrawdown)
	assertFloatBitEqual(t, label+"/TotalFee", want.Metrics.TotalFee, got.Metrics.TotalFee)
	assertFloatBitEqual(t, label+"/TotalSlippage", want.Metrics.TotalSlippage, got.Metrics.TotalSlippage)
	assertFloatBitEqual(t, label+"/TotalFunding", want.Metrics.TotalFunding, got.Metrics.TotalFunding)
	assertFloatBitEqual(t, label+"/TotalTraded", want.Metrics.TotalTraded, got.Metrics.TotalTraded)
	assertFloatBitEqual(t, label+"/AverageTurnover", want.Metrics.AverageTurnover, got.Metrics.AverageTurnover)
	if want.Metrics.SharpeRatio != nil || got.Metrics.SharpeRatio != nil {
		require.NotNil(t, want.Metrics.SharpeRatio, label)
		require.NotNil(t, got.Metrics.SharpeRatio, label)
		assertFloatBitEqual(t, label+"/SharpeRatio", *want.Metrics.SharpeRatio, *got.Metrics.SharpeRatio)
	}
	if want.Metrics.DailySharpeRatio != nil || got.Metrics.DailySharpeRatio != nil {
		require.NotNil(t, want.Metrics.DailySharpeRatio, label)
		require.NotNil(t, got.Metrics.DailySharpeRatio, label)
		assertFloatBitEqual(t, label+"/DailySharpeRatio", *want.Metrics.DailySharpeRatio, *got.Metrics.DailySharpeRatio)
	}
	if want.Metrics.ExPostBeta != nil || got.Metrics.ExPostBeta != nil {
		require.NotNil(t, want.Metrics.ExPostBeta, label)
		require.NotNil(t, got.Metrics.ExPostBeta, label)
		assertFloatBitEqual(t, label+"/ExPostBeta", *want.Metrics.ExPostBeta, *got.Metrics.ExPostBeta)
	}
	if want.Metrics.CapacityP10 != nil || got.Metrics.CapacityP10 != nil {
		require.NotNil(t, want.Metrics.CapacityP10, label)
		require.NotNil(t, got.Metrics.CapacityP10, label)
		assertFloatBitEqual(t, label+"/CapacityP10", *want.Metrics.CapacityP10, *got.Metrics.CapacityP10)
	}
	assertFloatBitEqual(t, label+"/FinalCash", want.FinalBook.Cash, got.FinalBook.Cash)

	if !checkBars {
		return
	}
	require.Len(t, got.Bars, len(want.Bars), "%s: Bars length mismatch", label)
	for i := range want.Bars {
		wb, gb := want.Bars[i], got.Bars[i]
		tag := fmt.Sprintf("%s/Bar[%d]", label, i)
		require.Equal(t, wb.Decision.Status, gb.Decision.Status, tag)
		require.Equal(t, wb.Decision.SkipReason, gb.Decision.SkipReason, tag)
		require.Equal(t, wb.Decision.Targets, gb.Decision.Targets, tag+"/Targets")
		assertFloatBitEqual(t, tag+"/Cash", wb.Cash, gb.Cash)
		assertFloatBitEqual(t, tag+"/BarReturn", wb.BarReturn, gb.BarReturn)
		assertFloatBitEqual(t, tag+"/EquityBefore", wb.Outcome.EquityBefore, gb.Outcome.EquityBefore)
		assertFloatBitEqual(t, tag+"/EquityAfter", wb.Outcome.EquityAfter, gb.Outcome.EquityAfter)
		assertFloatBitEqual(t, tag+"/Fee", wb.Outcome.Fee, gb.Outcome.Fee)
		assertFloatBitEqual(t, tag+"/Slippage", wb.Outcome.Slippage, gb.Outcome.Slippage)
		assertFloatBitEqual(t, tag+"/Funding", wb.Outcome.Funding, gb.Outcome.Funding)
		assertFloatBitEqual(t, tag+"/Traded", wb.Outcome.Traded, gb.Outcome.Traded)
		assertFloatBitEqual(t, tag+"/Turnover", wb.Outcome.Turnover, gb.Outcome.Turnover)
		assertFloatBitEqual(t, tag+"/SpotValue", wb.Outcome.SpotValue, gb.Outcome.SpotValue)
		assertFloatBitEqual(t, tag+"/SwapGrossValue", wb.Outcome.SwapGrossValue, gb.Outcome.SwapGrossValue)
		require.Equal(t, wb.Holdings, gb.Holdings, tag+"/Holdings")
		require.Equal(t, wb.Frozen, gb.Frozen, tag+"/Frozen")
		require.Equal(t, wb.Events, gb.Events, tag+"/Events")
		require.Equal(t, len(wb.Positions), len(gb.Positions), tag+"/PositionsLen")
		for k, wp := range wb.Positions {
			gp, ok := gb.Positions[k]
			require.True(t, ok, "%s: missing position %s", tag, k)
			assertFloatBitEqual(t, tag+"/PosQty/"+k, wp.Quantity, gp.Quantity)
			assertFloatBitEqual(t, tag+"/PosVal/"+k, wp.Value, gp.Value)
			assertFloatBitEqual(t, tag+"/PosLast/"+k, wp.LastPrice, gp.LastPrice)
		}
	}
}

// strictColumnarOnlySource 仅实现 ColumnarBarSource（不实现 BarSource），断言仿真全程绝不回退构造 RangeRows。
type strictColumnarOnlySource struct {
	inner ColumnarBarSource
}

func (s strictColumnarOnlySource) LoadColumnar(ctx context.Context, bars []period.PeriodBoundaries, nextParams engine.ParamSet) (map[string]ColumnarMarketSource, error) {
	return s.inner.LoadColumnar(ctx, bars, nextParams)
}
func (s strictColumnarOnlySource) End() time.Time                    { return s.inner.End() }
func (s strictColumnarOnlySource) Applied(key int64) engine.ParamSet { return s.inner.Applied(key) }
func (s strictColumnarOnlySource) Rejected(key int64) []string       { return s.inner.Rejected(key) }
func (s strictColumnarOnlySource) Close(ctx context.Context) error   { return s.inner.Close(ctx) }
func (s strictColumnarOnlySource) ForkColumnar() ColumnarBarSource {
	if fk, ok := s.inner.(ForkableColumnarSource); ok {
		return strictColumnarOnlySource{inner: fk.ForkColumnar()}
	}
	return s
}

func compareColumnarAgainstBarSource(t *testing.T, label string, baseReq RunRequest, colSrc ColumnarBarSource) {
	t.Helper()
	ctx := context.Background()

	// 1. 最严格基准路径：传统 BarSource + EvaluateBar 全帧参考求值 + RecordBars=true
	refReq := baseReq
	refReq.Source = NewBarSourceAdapter(colSrc)
	refReq.ColumnarSource = nil
	refReq.EvaluateBarFn = EvaluateBar
	refReq.Options.RecordBars = true
	refReq.Options.Explain = false
	wantRec, err := Run(ctx, refReq)
	require.NoError(t, err, "%s EvaluateBar 参考路径失败", label)

	// 2. 传统 BarSource + simFastRunner 路径
	barFastReq := baseReq
	barFastReq.Source = NewBarSourceAdapter(colSrc)
	barFastReq.ColumnarSource = nil
	barFastReq.EvaluateBarFn = nil
	barFastReq.Options.RecordBars = true
	barFastReq.Options.Explain = false
	wantBarFast, err := Run(ctx, barFastReq)
	require.NoError(t, err, "%s BarSource 快路径失败", label)
	assertSimResultFullBitExact(t, label+"/BarFastVsRef", wantRec, wantBarFast, true)

	// 3. ColumnarBarSource + RecordBars=true（严格仅提供 ColumnarBarSource，禁止任何 BarSource 回退）
	colRecReq := baseReq
	colRecReq.Source = nil
	colRecReq.ColumnarSource = strictColumnarOnlySource{inner: colSrc}
	colRecReq.EvaluateBarFn = nil
	colRecReq.Options.RecordBars = true
	colRecReq.Options.Explain = false
	gotColRec, err := Run(ctx, colRecReq)
	require.NoError(t, err, "%s Columnar RecordBars=true 路径失败", label)
	assertSimResultFullBitExact(t, label+"/ColumnarRec", wantRec, gotColRec, true)

	// 4. ColumnarBarSource + RecordBars=false（生产参数搜索 / 1.5x 压测零分配热路径）
	colFastReq := baseReq
	colFastReq.Source = nil
	colFastReq.ColumnarSource = strictColumnarOnlySource{inner: colSrc}
	colFastReq.EvaluateBarFn = nil
	colFastReq.Options.RecordBars = false
	colFastReq.Options.Explain = false
	gotColFast, err := Run(ctx, colFastReq)
	require.NoError(t, err, "%s Columnar RecordBars=false 路径失败", label)
	assertSimResultFullBitExact(t, label+"/ColumnarFast", wantRec, gotColFast, false)
}

func TestColumnarBarSourceComplexCryptoParity(t *testing.T) {
	const spec = `name: columnar_crypto_full_matrix
bar: 1h
market: {select: swap}
sources:
  daily: {bar: 1d}
  regime: {bar: 4h}
universe:
  tags: [core_pool]
  min_age_bars: 6
rules:
  - id: long_mom
    type: rank
    side: long
    filter: "daily.d_trend > -0.4 && regime.btc_regime > -0.8 && close >= bars[-1].close * 0.7"
    score: "alpha + 0.25 * daily.d_trend + 0.1 * regime.btc_regime"
    select: {top: 3}
    holding: {bars: 4, offsets: [0, 1, 2, 3]}
    weight: {total: 0.65, method: equal}
    stop: {loss: 0.06, trailing: 0.05, price: extreme, cooldown_bars: 2}
    on_missing: {keep_bars: 2}
  - id: short_rev
    type: rank
    side: short
    filter: "close > 0 && regime.btc_regime < 0.9"
    score: "alpha"
    select: {bottom: 2}
    holding: {bars: 4, offsets: [0, 2]}
    weight: {total: 0.35, method: equal}
    stop: {loss: 0.07, price: close, cooldown_bars: 2}
    on_missing: {keep_bars: 1}
portfolio:
  leverage: 1.4
  max_missing: 0.5
`
	strategy, err := dsl.Parse([]byte(spec))
	require.NoError(t, err)
	sourceBindings := map[string]frame.SourceBinding{
		"daily":  {Bar: "1d", Calendar: period.DefaultCalendar, ViewColumns: []string{"d_trend"}},
		"regime": {Bar: "4h", Calendar: period.DefaultCalendar, ViewColumns: []string{"btc_regime"}, Subject: "BTC-USDT"},
	}
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"open", "high", "low", "close", "alpha"}, nil, sourceBindings)
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	require.NoError(t, err)

	t0 := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
	const totalHours = 120
	allBars, err := period.ReplayBars(period.DefaultCalendar, "1h", t0, t0.Add(totalHours*time.Hour), 500)
	require.NoError(t, err)
	replayBars := allBars[24:] // 前 24 根留作年龄探针与前日种子历史

	subjects := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT", "AVAX-USDT", "DOGE-USDT", "LINK-USDT", "ADA-USDT", "XRP-USDT"}
	numS := len(subjects)
	numT := len(allBars)
	times := make([]time.Time, numT)
	for i, b := range allBars {
		times[i] = b.StorageStart
	}
	series := make([]ColumnarSeriesKey, numS)
	for i, id := range subjects {
		series[i] = ColumnarSeriesKey{Subject: id, Tag: "swap"}
	}

	allocCol := func() []float64 {
		v := make([]float64, numT*numS)
		for i := range v {
			v[i] = math.NaN()
		}
		return v
	}
	realPres := make([]bool, numT*numS)
	openV, highV, lowV, closeV := allocCol(), allocCol(), allocCol(), allocCol()
	alphaV, fundV, qvolV := allocCol(), allocCol(), allocCol()

	presence := frame.NewPresence(resolved, nil)
	slotSyms := make([]uint32, numS)
	slotValid := make([]bool, numS)
	for s, sk := range series {
		slotSyms[s], slotValid[s] = presence.InternSubject(sk.Subject)
	}

	rng := rand.New(rand.NewPCG(2027, 102))
	for tIdx, b := range allBars {
		for s, subj := range subjects {
			// ADA 第 30 小时才上市；LINK 第 78 小时后退市缺价触发清算；SOL 在 tIdx==55 缺真实行。
			if subj == "ADA-USDT" && tIdx < 30 {
				continue
			}
			if subj == "LINK-USDT" && tIdx >= 78 {
				continue
			}
			if subj == "SOL-USDT" && tIdx == 55 {
				continue
			}
			off := tIdx*numS + s
			realPres[off] = true
			base := float64(40+s*25) * (1.0 + 0.04*math.Sin(float64(tIdx)*0.19+float64(s)*0.7) + 0.02*math.Cos(float64(tIdx)*0.11-float64(s)))
			op := base * (1.0 + (rng.Float64()-0.5)*0.015)
			cl := base * (1.0 + (rng.Float64()-0.5)*0.02)
			// 注入几次剧烈高低点以真实触发 extreme 止损与移动止盈
			hi := max(op, cl) * (1.0 + 0.01 + 0.08*boolToFloat(tIdx%17 == s%5))
			lo := min(op, cl) * (1.0 - 0.01 - 0.08*boolToFloat(tIdx%19 == s%4))
			openV[off] = op
			highV[off] = hi
			lowV[off] = lo
			closeV[off] = cl
			// 注入部分 NaN 因子值（有行缺列三态）
			if !(subj == "XRP-USDT" && tIdx%13 == 0) {
				alphaV[off] = math.Sin(float64(tIdx)*0.31+float64(s)*1.1) + (rng.Float64()-0.5)*0.3
			}
			if tIdx%8 == 0 {
				fundV[off] = 0.00012 * float64((s%3)-1)
			} else {
				fundV[off] = 0
			}
			qvolV[off] = 2_000_000 + float64(s*400_000) + float64((tIdx%12)*100_000)
		}
		presence.AddBarPresence(b.BarIndex, slotSyms, slotValid, realPres[tIdx*numS:(tIdx+1)*numS])
	}

	// 构造 1d 附加来源列式表
	dailyBars, err := period.ReplayBars(period.DefaultCalendar, "1d", t0.Add(-24*time.Hour), t0.Add(totalHours*time.Hour), 30)
	require.NoError(t, err)
	dTimes := make([]time.Time, len(dailyBars))
	dReal := make([]bool, len(dailyBars)*numS)
	dTrend := make([]float64, len(dailyBars)*numS)
	for ti, db := range dailyBars {
		dTimes[ti] = db.StorageStart
		for s := 0; s < numS; s++ {
			off := ti*numS + s
			dReal[off] = true
			dTrend[off] = math.Cos(float64(ti)*0.5 + float64(s)*0.8)
		}
	}
	dailyTbl := NewColumnarTable(ColumnarTableConfig{
		Market:      dsl.MarketSwap,
		Times:       dTimes,
		Series:      series,
		RealPresent: dReal,
		Columns:     []ColumnarColumn{{Name: "d_trend", Values: dTrend}},
	})

	// 构造 4h 单参考标的广播附加来源（仅含 BTC-USDT 一条序列，广播给全市场）
	regimeBars, err := period.ReplayBars(period.DefaultCalendar, "4h", t0.Add(-8*time.Hour), t0.Add(totalHours*time.Hour), 60)
	require.NoError(t, err)
	rTimes := make([]time.Time, len(regimeBars))
	rReal := make([]bool, len(regimeBars))
	rVal := make([]float64, len(regimeBars))
	for ti, rb := range regimeBars {
		rTimes[ti] = rb.StorageStart
		rReal[ti] = true
		rVal[ti] = 0.6 * math.Sin(float64(ti)*0.4)
	}
	regimeTbl := NewColumnarTable(ColumnarTableConfig{
		Market:      dsl.MarketSwap,
		Times:       rTimes,
		Series:      []ColumnarSeriesKey{{Subject: "BTC-USDT", Tag: "swap"}},
		RealPresent: rReal,
		Columns:     []ColumnarColumn{{Name: "btc_regime", Values: rVal}},
	})

	mainTbl := NewColumnarTable(ColumnarTableConfig{
		Market:      dsl.MarketSwap,
		Times:       times,
		Series:      series,
		RealPresent: realPres,
		Columns: []ColumnarColumn{
			{Name: "open", Values: openV},
			{Name: "high", Values: highV},
			{Name: "low", Values: lowV},
			{Name: "close", Values: closeV},
			{Name: "alpha", Values: alphaV},
			{Name: "funding_rate", Values: fundV},
			{Name: "quote_volume", Values: qvolV},
		},
		Ages: presence,
		Sources: map[string]*ColumnarTable{
			"daily":  dailyTbl,
			"regime": regimeTbl,
		},
	})
	colSrc := &MemoryColumnarSource{
		Markets: map[string]*ColumnarTable{dsl.MarketSwap: mainTbl},
	}

	// 动态 PIT 市场状态：含 DOGE 盘中停牌冻结、ADA 中途上市、LINK 退市
	dogeSuspStart := allBars[46].BarEnd
	dogeSuspEnd := allBars[54].BarEnd
	adaListAt := allBars[30].BarEnd
	linkDelistAt := allBars[82].BarEnd
	markets := []Market{{
		Market: dsl.MarketSwap,
		SubjectsAt: func(barEnd time.Time) []frame.Subject {
			out := make([]frame.Subject, 0, numS)
			for _, id := range subjects {
				if id == "ADA-USDT" && barEnd.Before(adaListAt) {
					continue
				}
				if id == "LINK-USDT" && !barEnd.Before(linkDelistAt) {
					continue
				}
				if id == "DOGE-USDT" && !barEnd.Before(dogeSuspStart) && barEnd.Before(dogeSuspEnd) {
					out = append(out, frame.Subject{SubjectID: id, Active: false, Suspended: true})
					continue
				}
				out = append(out, frame.Subject{SubjectID: id, Active: true})
			}
			return out
		},
	}}
	members := func(_ context.Context, barEnd time.Time, tag string) ([]string, error) {
		if tag != "core_pool" {
			return nil, nil
		}
		// 模拟时点标签轮换
		if barEnd.Before(allBars[60].BarEnd) {
			return []string{"BTC-USDT", "ETH-USDT", "SOL-USDT", "DOGE-USDT", "LINK-USDT", "XRP-USDT"}, nil
		}
		return []string{"BTC-USDT", "ETH-USDT", "SOL-USDT", "AVAX-USDT", "DOGE-USDT", "ADA-USDT", "XRP-USDT"}, nil
	}

	impactCostModel := position.DefaultCostModel{
		SpotFeeRate:  0.0005,
		SwapFeeRate:  0.0004,
		SlippageRate: 0.0003,
		Impact: position.ImpactConfig{
			ImpactCoeff:          0.08,
			MaxImpactBps:         80,
			MaxParticipationRate: 0.15,
		},
	}

	for _, fillMode := range []string{FillClose, FillNextOpen} {
		t.Run("FillMode_"+fillMode, func(t *testing.T) {
			req := RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  markets,
				Bars:     replayBars,
				Members:  members,
				Options: Options{
					InitialEquity:             200_000,
					SwapFeeBps:                4,
					SlippageBps:               3,
					RebalanceThreshold:        0.005,
					FillMode:                  fillMode,
					FundingColumn:             "funding_rate",
					MissingPriceLiquidateBars: 2,
					LiquidateSet:              true,
					HasAmount:                 true,
					CostModel:                 impactCostModel,
					ChunkBars:                 19,
				},
			}
			compareColumnarAgainstBarSource(t, "CryptoComplex/"+fillMode, req, colSrc)
		})
	}
}

func TestColumnarBarSourceEquitySeedLimitsAdjAndM3bStockRulesParity(t *testing.T) {
	const spec = `name: columnar_equity_m3b_parity
bar: 1h
rules:
  - id: eq_rank
    type: rank
    side: long
    filter: "close > 0"
    score: "sig"
    select: {top: 3}
    holding: {bars: 2, offsets: [0, 1]}
    weight: {total: 0.85, method: equal}
portfolio:
  max_missing: 1
`
	t.Run("AShare_TPlus1_SeedPreviousDay_LimitPct_AdjFactor_Impact", func(t *testing.T) {
		strategy, err := dsl.Parse([]byte(spec))
		require.NoError(t, err)
		strategy.Market = dsl.SingleMarket(dsl.MarketEquity)
		resolved := frame.NewResolved(strategy, "cn_stock", "1h", []string{"open", "close", "sig"}, nil, nil)
		program, err := dsl.Compile(strategy, resolved.CompileColumns())
		require.NoError(t, err)

		// 取 4 个连续交易日：第 1 日最后一根提供 SeedPreviousDay 前收种子，回放第 2~4 日
		start := time.Date(2026, 4, 6, 1, 30, 0, 0, time.UTC)
		end := time.Date(2026, 4, 10, 7, 0, 0, 0, time.UTC)
		allBars, err := period.ReplayBars("cn_stock", "1h", start, end, 200)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(allBars), 12)
		replayBars := allBars[4:] // 第 1 日共 4 根 1h K 线，replayBars[0].PreviousStart 落在 allBars[3]

		stocks := []string{"600519.XSHG", "000858.XSHE", "688001.XSHG", "300750.XSHE", "601318.XSHG"}
		numS := len(stocks)
		numT := len(allBars)
		times := make([]time.Time, numT)
		for i, b := range allBars {
			times[i] = b.StorageStart
		}
		series := make([]ColumnarSeriesKey, numS)
		subjects := make([]frame.Subject, numS)
		for i, id := range stocks {
			series[i] = ColumnarSeriesKey{Subject: id, Tag: "equity", LotSize: 100}
			subjects[i] = frame.Subject{SubjectID: id, Active: true}
		}

		realPres := make([]bool, numT*numS)
		openV := make([]float64, numT*numS)
		closeV := make([]float64, numT*numS)
		adjV := make([]float64, numT*numS)
		limitV := make([]float64, numT*numS)
		amtV := make([]float64, numT*numS)
		sigV := make([]float64, numT*numS)

		for tIdx := 0; tIdx < numT; tIdx++ {
			for s, id := range stocks {
				off := tIdx*numS + s
				realPres[off] = true
				adj := 1.0
				basePx := 30.0 + float64(s)*18.0 + float64(tIdx)*0.35
				// 第 3 交易日模拟 10 送 5 除权（adj_factor 跳升 1.5，名义价格相应除权）
				if s == 1 && tIdx >= 8 {
					adj = 1.5
					basePx /= 1.5
				}
				lp := 0.10
				if id == "688001.XSHG" || id == "300750.XSHE" {
					lp = 0.20
				}
				op := basePx * (1.0 + 0.004*math.Sin(float64(tIdx+s)))
				cl := basePx
				// 在首根回放 bar（tIdx==4）让 s==0 相对 tIdx==3 前收涨停（+10.5% > 10%），直接检验 SeedPreviousDayColumnar！
				if tIdx == 4 && s == 0 {
					prevClose := closeV[3*numS+0]
					op = prevClose * 1.105
					cl = prevClose * 1.105
				}
				// 在 tIdx==9 让 s==2 跌停触发 noSell
				if tIdx == 9 && s == 2 {
					prevClose := closeV[7*numS+2]
					op = prevClose * 0.795
					cl = prevClose * 0.795
				}
				openV[off] = op
				closeV[off] = cl
				adjV[off] = adj
				limitV[off] = lp
				amtV[off] = 15_000_000 + float64(s*3_000_000)
				sigV[off] = math.Sin(float64(tIdx)*0.6 + float64(s)*1.3)
				if tIdx == 4 && s == 0 {
					sigV[off] = 9.9 // 最高分但因首日涨停被 SeedPreviousDay 拦截买入
				}
			}
		}

		tbl := NewColumnarTable(ColumnarTableConfig{
			Market:      dsl.MarketEquity,
			Times:       times,
			Series:      series,
			RealPresent: realPres,
			Columns: []ColumnarColumn{
				{Name: "open", Values: openV},
				{Name: "close", Values: closeV},
				{Name: "adj_factor", Values: adjV},
				{Name: "limit_pct", Values: limitV},
				{Name: "amount", Values: amtV},
				{Name: "sig", Values: sigV},
			},
		})
		colSrc := &MemoryColumnarSource{Markets: map[string]*ColumnarTable{dsl.MarketEquity: tbl}}
		cmAShare, err := position.NewStockMarketCostModel(position.StockMarketConfig{
			Market:      stockrule.MarketAShare,
			SlippageBps: 4,
			Impact:      position.ImpactConfig{ImpactCoeff: 0.06, MaxImpactBps: 60, MaxParticipationRate: 0.1},
		})
		require.NoError(t, err)

		for _, fillMode := range []string{FillClose, FillNextOpen} {
			t.Run("FillMode_"+fillMode, func(t *testing.T) {
				req := RunRequest{
					Program:  program,
					Resolved: resolved,
					Markets:  []Market{{Market: dsl.MarketEquity, Subjects: subjects}},
					Bars:     replayBars,
					Options: Options{
						InitialEquity: 1_500_000,
						FillMode:      fillMode,
						HasAdjFactor:  true,
						HasLimitPct:   true,
						HasAmount:     true,
						CostModel:     cmAShare,
						ChunkBars:     5,
					},
				}
				compareColumnarAgainstBarSource(t, "AShareM3b/"+fillMode, req, colSrc)
			})
		}
	})

	t.Run("HKEX_LotSizesFromColumnarSeries", func(t *testing.T) {
		const hkSpec = `name: columnar_hkex_m3b_parity
bar: 30m
rules:
  - id: eq_rank
    type: rank
    side: long
    filter: "close > 0"
    score: "sig"
    select: {top: 3}
    holding: {bars: 2, offsets: [0, 1]}
    weight: {total: 0.85, method: equal}
portfolio:
  max_missing: 1
`
		strategy, err := dsl.Parse([]byte(hkSpec))
		require.NoError(t, err)
		strategy.Market = dsl.SingleMarket(dsl.MarketEquity)
		resolved := frame.NewResolved(strategy, "hk_stock", "30m", []string{"open", "close", "sig"}, nil, nil)
		program, err := dsl.Compile(strategy, resolved.CompileColumns())
		require.NoError(t, err)

		start := time.Date(2026, 4, 7, 1, 30, 0, 0, time.UTC)
		end := time.Date(2026, 4, 9, 8, 0, 0, 0, time.UTC)
		bars, err := period.ReplayBars("hk_stock", "30m", start, end, 100)
		require.NoError(t, err)

		hkSeries := []ColumnarSeriesKey{
			{Subject: "00700.XHKG", Tag: "equity", LotSize: 100},
			{Subject: "00005.XHKG", Tag: "equity", LotSize: 400},
			{Subject: "09988.XHKG", Tag: "equity", LotSize: 100},
			{Subject: "01299.XHKG", Tag: "equity", LotSize: 200},
		}
		numS, numT := len(hkSeries), len(bars)
		times := make([]time.Time, numT)
		subjects := make([]frame.Subject, numS)
		for i, sk := range hkSeries {
			subjects[i] = frame.Subject{SubjectID: sk.Subject, Active: true}
		}
		realPres := make([]bool, numT*numS)
		openV, closeV, amtV, sigV := make([]float64, numT*numS), make([]float64, numT*numS), make([]float64, numT*numS), make([]float64, numT*numS)
		for ti, b := range bars {
			times[ti] = b.StorageStart
			for s := range hkSeries {
				off := ti*numS + s
				realPres[off] = true
				px := 60.0 + float64(s)*85.0 + float64(ti)*1.2
				openV[off] = px * 0.998
				closeV[off] = px
				amtV[off] = 30_000_000
				sigV[off] = math.Cos(float64(ti)*0.7 + float64(s)*0.9)
			}
		}
		tbl := NewColumnarTable(ColumnarTableConfig{
			Market:      dsl.MarketEquity,
			Times:       times,
			Series:      hkSeries,
			RealPresent: realPres,
			Columns: []ColumnarColumn{
				{Name: "open", Values: openV},
				{Name: "close", Values: closeV},
				{Name: "amount", Values: amtV},
				{Name: "sig", Values: sigV},
			},
		})
		lotMap := make(map[string]int64, tbl.NumSeries())
		for s := 0; s < tbl.NumSeries(); s++ {
			lotMap[tbl.SeriesSubject(s)] = tbl.LotSizeOf(s)
		}
		cmHK, err := position.NewStockMarketCostModel(position.StockMarketConfig{
			Market:      stockrule.MarketHKEX,
			SlippageBps: 5,
			LotSizes:    lotMap,
			Impact:      position.ImpactConfig{ImpactCoeff: 0.05},
		})
		require.NoError(t, err)
		colSrc := &MemoryColumnarSource{Markets: map[string]*ColumnarTable{dsl.MarketEquity: tbl}}

		for _, fillMode := range []string{FillClose, FillNextOpen} {
			req := RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []Market{{Market: dsl.MarketEquity, Subjects: subjects}},
				Bars:     bars,
				Options: Options{
					InitialEquity: 800_000,
					FillMode:      fillMode,
					HasAmount:     true,
					CostModel:     cmHK,
				},
			}
			compareColumnarAgainstBarSource(t, "HKEXM3b/"+fillMode, req, colSrc)
		}
	})
}

func TestRunPoolColumnarBitExactParity(t *testing.T) {
	ctx := context.Background()

	const m1Spec = `name: pool_member_trend
bar: 1h
market: {select: swap}
rules:
  - id: r1
    type: rank
    side: long
    score: "f1"
    select: {top: 2}
    holding: {bars: 2, offsets: [0, 1]}
    weight: {total: 0.8}
    stop: {loss: 0.08, price: extreme, cooldown_bars: 1}
`
	const m2Spec = `name: pool_member_rev
bar: 1h
market: {select: swap}
rules:
  - id: r2
    type: rank
    side: short
    score: "f2"
    select: {bottom: 2}
    weight: {total: 0.6}
`
	s1, err := dsl.Parse([]byte(m1Spec))
	require.NoError(t, err)
	r1 := frame.NewResolved(s1, period.DefaultCalendar, "1h", []string{"open", "high", "low", "close", "f1"}, nil, nil)
	p1, err := dsl.Compile(s1, r1.CompileColumns())
	require.NoError(t, err)

	s2, err := dsl.Parse([]byte(m2Spec))
	require.NoError(t, err)
	r2 := frame.NewResolved(s2, period.DefaultCalendar, "1h", []string{"open", "high", "low", "close", "f2"}, nil, nil)
	p2, err := dsl.Compile(s2, r2.CompileColumns())
	require.NoError(t, err)

	t0 := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", t0, t0.Add(64*time.Hour), 200)
	require.NoError(t, err)

	syms := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT", "AVAX-USDT", "DOGE-USDT"}
	numS, numT := len(syms), len(bars)
	times := make([]time.Time, numT)
	series := make([]ColumnarSeriesKey, numS)
	subjects := make([]frame.Subject, numS)
	for i, id := range syms {
		series[i] = ColumnarSeriesKey{Subject: id, Tag: "swap"}
		subjects[i] = frame.Subject{SubjectID: id, Active: true}
	}
	realPres := make([]bool, numT*numS)
	openV, highV, lowV, closeV := make([]float64, numT*numS), make([]float64, numT*numS), make([]float64, numT*numS), make([]float64, numT*numS)
	f1V, f2V, fundV, qvolV := make([]float64, numT*numS), make([]float64, numT*numS), make([]float64, numT*numS), make([]float64, numT*numS)
	for ti, b := range bars {
		times[ti] = b.StorageStart
		for s := range syms {
			off := ti*numS + s
			realPres[off] = true
			px := float64(50+s*30) * (1.0 + 0.03*math.Sin(float64(ti)*0.22+float64(s)))
			openV[off] = px * 0.997
			closeV[off] = px
			highV[off] = px * 1.02
			lowV[off] = px * 0.97
			f1V[off] = math.Sin(float64(ti)*0.3 + float64(s))
			f2V[off] = math.Cos(float64(ti)*0.25 - float64(s)*0.6)
			if ti%8 == 0 {
				fundV[off] = 0.0001 * float64((s%3)-1)
			}
			qvolV[off] = 4_000_000
		}
	}

	makeColSrc := func(facName string, facVals []float64) ColumnarBarSource {
		tbl := NewColumnarTable(ColumnarTableConfig{
			Market:      dsl.MarketSwap,
			Times:       times,
			Series:      series,
			RealPresent: realPres,
			Columns: []ColumnarColumn{
				{Name: "open", Values: openV},
				{Name: "high", Values: highV},
				{Name: "low", Values: lowV},
				{Name: "close", Values: closeV},
				{Name: facName, Values: facVals},
				{Name: "funding_rate", Values: fundV},
				{Name: "quote_volume", Values: qvolV},
			},
		})
		return strictColumnarOnlySource{inner: &MemoryColumnarSource{Markets: map[string]*ColumnarTable{dsl.MarketSwap: tbl}}}
	}
	cs1 := makeColSrc("f1", f1V)
	cs2 := makeColSrc("f2", f2V)

	const poolYAML = `name: test_pool
bar: 1h
strategy_pool:
  members:
    - {id: m1, strategy: pool_member_trend}
    - {id: m2, strategy: pool_member_rev}
  allocation: {method: fixed, ratios: {m1: 0.6, m2: 0.4}}
  fees: {swap_bps: 4, funding_column: funding_rate}
`
	poolDSL, err := dsl.Parse([]byte(poolYAML))
	require.NoError(t, err)
	poolDSL.Market = dsl.SingleMarket(dsl.MarketSwap)
	poolResolved := frame.NewResolved(poolDSL, period.DefaultCalendar, "1h", nil, nil, nil)
	poolCfg, err := pool.NewConfig(poolDSL, poolResolved.Market, map[string]dsl.Strategy{"m1": s1, "m2": s2}, engine.PoolClock{})
	require.NoError(t, err)
	markets := []Market{{Market: dsl.MarketSwap, Subjects: subjects}}
	members := []PoolMember{
		{ID: "m1", Resolved: r1, Program: p1, Markets: markets},
		{ID: "m2", Resolved: r2, Program: p2, Markets: markets},
	}

	for _, fillMode := range []string{FillClose, FillNextOpen} {
		for _, explicitPoolSrc := range []bool{false, true} {
			tag := fmt.Sprintf("Pool/%s/ExplicitSrc=%v", fillMode, explicitPoolSrc)
			t.Run(tag, func(t *testing.T) {
				opts := Options{
					InitialEquity: 100_000,
					SwapFeeBps:    4,
					SlippageBps:   2,
					FillMode:      fillMode,
					FundingColumn: "funding_rate",
					HasAmount:     true,
					RecordBars:    true,
					ChunkBars:     17,
				}
				barReq := PoolRunRequest{
					Config:        poolCfg,
					Resolved:      poolResolved,
					Members:       members,
					PricesMarkets: markets,
					Bars:          bars,
					MemberSources: map[string]BarSource{
						"m1": NewBarSourceAdapter(cs1),
						"m2": NewBarSourceAdapter(cs2),
					},
					Options: opts,
				}
				if explicitPoolSrc {
					barReq.PoolPricesSource = NewBarSourceAdapter(cs1)
				}
				want, err := RunPool(ctx, barReq)
				require.NoError(t, err)

				colReq := PoolRunRequest{
					Config:        poolCfg,
					Resolved:      poolResolved,
					Members:       members,
					PricesMarkets: markets,
					Bars:          bars,
					MemberColumnarSources: map[string]ColumnarBarSource{
						"m1": cs1,
						"m2": cs2,
					},
					Options: opts,
				}
				if explicitPoolSrc {
					colReq.PoolPricesColumnarSource = cs1
				}
				got, err := RunPool(ctx, colReq)
				require.NoError(t, err)
				assertSimResultFullBitExact(t, tag, want, got, true)
			})
		}
	}
}

func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func TestNewMemoryColumnarSourceFromSegmentsParity(t *testing.T) {
	fix := buildComplexXS3FFixture(t, 40, 120)
	segs, err := fix.source.Load(context.Background(), fix.bars, nil)
	require.NoError(t, err)
	colSrc := NewMemoryColumnarSourceFromSegments(segs, fix.source.End())
	compareColumnarAgainstBarSource(t, "ComplexXS3FFromSegments", RunRequest{
		Program:  fix.program,
		Resolved: fix.resolved,
		Markets:  fix.markets,
		Bars:     fix.bars,
		Members:  fix.members,
		Options:  fix.opts,
	}, colSrc)
}

// TestColumnarSkippedBarsSettlementParity 专门回归 P0-1：
// 覆盖首段 SkipHistoryInsufficient 暖机缺口 + 持仓后遭遇当期 SkipAmbiguousSeries + 次根因 bars[-1] 遭遇上一根 SkipAmbiguousSeries，
// 同时激活 FillClose / FillNextOpen（挂单落入跳过 bar 执行）、资金费率、除权 adj_factor、涨跌停 limit_pct 与 35+ 日 ExPostBeta 基准跟踪，
// 验证跳过 bar 绝不沿用上一根陈旧结算槽位，每一步与 BarSource+EvaluateBar 100% 逐位恒等。
func TestColumnarSkippedBarsSettlementParity(t *testing.T) {
	const spec = `name: skipped_bars_settle_parity
bar: 1d
market: {select: swap}
universe:
  min_age_bars: 6
rules:
  - id: r_long
    type: rank
    side: long
    filter: "close > 0 && bars[-1].close > 0"
    score: "sig"
    select: {top: 2}
    weight: {total: 0.8, method: equal}
portfolio:
  max_missing: 0.5
`
	strategy, err := dsl.Parse([]byte(spec))
	require.NoError(t, err)
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1d", []string{"open", "close", "sig"}, nil, nil)
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	require.NoError(t, err)

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	allBars, err := period.ReplayBars(period.DefaultCalendar, "1d", t0, t0.AddDate(0, 0, 42), 100)
	require.NoError(t, err)
	// 从第 3 根（index=2）开始回放：min_age_bars=6 要求在 index-5 附近有历史行；
	// 前 2 根回放（allBars[2], allBars[3]）因探针窗口在 t0 之前无数据触发 SkipHistoryInsufficient，从 allBars[5] 起进入 StatusOK。
	replayBars := allBars[2:]

	// SOL-USDT 同时存在两条不同 tag 的序列槽位，仅在 allBars[12] 同时标记 RealPresent=true 制造当期与次根上一根 SkipAmbiguousSeries。
	series := []ColumnarSeriesKey{
		{Subject: "BTC-USDT", Tag: "swap"},
		{Subject: "ETH-USDT", Tag: "swap"},
		{Subject: "SOL-USDT", Tag: "swap"},
		{Subject: "SOL-USDT", Tag: "swap_dup"},
	}
	numS, numT := len(series), len(allBars)
	times := make([]time.Time, numT)
	realPres := make([]bool, numT*numS)
	openV := make([]float64, numT*numS)
	closeV := make([]float64, numT*numS)
	adjV := make([]float64, numT*numS)
	limitV := make([]float64, numT*numS)
	fundV := make([]float64, numT*numS)
	amtV := make([]float64, numT*numS)
	sigV := make([]float64, numT*numS)

	presence := frame.NewPresence(resolved, nil)
	for ti, b := range allBars {
		times[ti] = b.StorageStart
		for s, sk := range series {
			if sk.Tag == "swap_dup" && ti != 12 {
				continue
			}
			off := ti*numS + s
			realPres[off] = true
			presence.AddIndex(sk.Subject, b.BarIndex)

			px := float64(100+s*50) * (1.0 + 0.03*math.Sin(float64(ti)*0.35+float64(s)))
			adj := 1.0
			// 在跳过期（ti==12 当期歧义、ti==13 上一根歧义）注入显著价格跳变、除权因子跳变与非零资金费，专门放大陈旧槽位漂移！
			if ti >= 12 && sk.Subject == "ETH-USDT" {
				adj = 1.25
				px /= 1.25
			}
			if ti == 12 || ti == 13 {
				px *= 1.07
			}
			openV[off] = px * 0.992
			closeV[off] = px
			adjV[off] = adj
			limitV[off] = 0.15
			fundV[off] = 0.0005 * float64((ti%3)-1)
			amtV[off] = 5_000_000
			sigV[off] = math.Cos(float64(ti)*0.4 + float64(s)*1.1)
		}
	}

	tbl := NewColumnarTable(ColumnarTableConfig{
		Market:      dsl.MarketSwap,
		Times:       times,
		Series:      series,
		RealPresent: realPres,
		Columns: []ColumnarColumn{
			{Name: "open", Values: openV},
			{Name: "close", Values: closeV},
			{Name: "adj_factor", Values: adjV},
			{Name: "limit_pct", Values: limitV},
			{Name: "funding_rate", Values: fundV},
			{Name: "quote_volume", Values: amtV},
			{Name: "sig", Values: sigV},
		},
		Ages: presence,
	})
	colSrc := &MemoryColumnarSource{Markets: map[string]*ColumnarTable{dsl.MarketSwap: tbl}}
	subjects := []frame.Subject{
		{SubjectID: "BTC-USDT", Active: true},
		{SubjectID: "ETH-USDT", Active: true},
		{SubjectID: "SOL-USDT", Active: true},
	}

	for _, fillMode := range []string{FillClose, FillNextOpen} {
		t.Run("FillMode_"+fillMode, func(t *testing.T) {
			req := RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
				Bars:     replayBars,
				Options: Options{
					InitialEquity: 100_000,
					SwapFeeBps:    4,
					SlippageBps:   2,
					FillMode:      fillMode,
					FundingColumn: "funding_rate",
					HasAdjFactor:  true,
					HasLimitPct:   true,
					HasAmount:     true,
					ChunkBars:     7,
				},
			}
			compareColumnarAgainstBarSource(t, "SkippedBarsSettle/"+fillMode, req, colSrc)
		})
	}
}

// TestRunPoolColumnarAmountOrderIndependenceParity 专门回归 P1-1：
// 成员 m1 仅含备选成交额列 amount，成员 m2 含主成交额列 quote_volume（swap 市场主列为 quote_volume），
// 验证无论成员按 [m1, m2] 还是 [m2, m1] 排列，列式策略池均由主列覆盖备选列，与 BarSource 合并行路径 100% 逐位一致。
func TestRunPoolColumnarAmountOrderIndependenceParity(t *testing.T) {
	ctx := context.Background()
	const mSpec = `name: pool_amt_member
bar: 1h
market: {select: swap}
rules:
  - id: r
    type: rank
    side: long
    score: "f"
    select: {top: 1}
    weight: {total: 0.8}
`
	s1, err := dsl.Parse([]byte(mSpec))
	require.NoError(t, err)
	r1 := frame.NewResolved(s1, period.DefaultCalendar, "1h", []string{"open", "close", "f"}, nil, nil)
	p1, err := dsl.Compile(s1, r1.CompileColumns())
	require.NoError(t, err)

	t0 := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", t0, t0.Add(24*time.Hour), 100)
	require.NoError(t, err)

	syms := []string{"BTC-USDT", "ETH-USDT"}
	numS, numT := len(syms), len(bars)
	times := make([]time.Time, numT)
	series := []ColumnarSeriesKey{{Subject: "BTC-USDT", Tag: "swap"}, {Subject: "ETH-USDT", Tag: "swap"}}
	subjects := []frame.Subject{{SubjectID: "BTC-USDT", Active: true}, {SubjectID: "ETH-USDT", Active: true}}
	realPres := make([]bool, numT*numS)
	openV, closeV, f1V, f2V := make([]float64, numT*numS), make([]float64, numT*numS), make([]float64, numT*numS), make([]float64, numT*numS)
	altAmtV, priAmtV := make([]float64, numT*numS), make([]float64, numT*numS)

	for ti, b := range bars {
		times[ti] = b.StorageStart
		for s := range syms {
			off := ti*numS + s
			realPres[off] = true
			px := float64(100+s*50) * (1.0 + 0.02*math.Sin(float64(ti)*0.4+float64(s)))
			openV[off] = px * 0.998
			closeV[off] = px
			f1V[off] = math.Sin(float64(ti)*0.5 + float64(s))
			f2V[off] = math.Cos(float64(ti)*0.5 + float64(s))
			altAmtV[off] = 500_000   // 备选列 amount 较小
			priAmtV[off] = 9_000_000 // 主列 quote_volume 较大（若误取备选列会显著放大平方根冲击并缩小 CapacityP10）
		}
	}

	// csAlt 只有备选列 amount；csPri 有主列 quote_volume
	csAlt := strictColumnarOnlySource{inner: &MemoryColumnarSource{Markets: map[string]*ColumnarTable{
		dsl.MarketSwap: NewColumnarTable(ColumnarTableConfig{
			Market: dsl.MarketSwap, Times: times, Series: series, RealPresent: realPres,
			Columns: []ColumnarColumn{
				{Name: "open", Values: openV},
				{Name: "close", Values: closeV},
				{Name: "f", Values: f1V},
				{Name: "amount", Values: altAmtV},
			},
		}),
	}}}
	csPri := strictColumnarOnlySource{inner: &MemoryColumnarSource{Markets: map[string]*ColumnarTable{
		dsl.MarketSwap: NewColumnarTable(ColumnarTableConfig{
			Market: dsl.MarketSwap, Times: times, Series: series, RealPresent: realPres,
			Columns: []ColumnarColumn{
				{Name: "open", Values: openV},
				{Name: "close", Values: closeV},
				{Name: "f", Values: f2V},
				{Name: "quote_volume", Values: priAmtV},
			},
		}),
	}}}

	const poolYAML = `name: pool_amt_order
bar: 1h
strategy_pool:
  members:
    - {id: m_alt, strategy: pool_amt_member}
    - {id: m_pri, strategy: pool_amt_member}
  allocation: {method: fixed, ratios: {m_alt: 0.5, m_pri: 0.5}}
  fees: {swap_bps: 4}
`
	poolDSL, err := dsl.Parse([]byte(poolYAML))
	require.NoError(t, err)
	poolDSL.Market = dsl.SingleMarket(dsl.MarketSwap)
	poolResolved := frame.NewResolved(poolDSL, period.DefaultCalendar, "1h", nil, nil, nil)
	poolCfg, err := pool.NewConfig(poolDSL, poolResolved.Market, map[string]dsl.Strategy{"m_alt": s1, "m_pri": s1}, engine.PoolClock{})
	require.NoError(t, err)

	markets := []Market{{Market: dsl.MarketSwap, Subjects: subjects}}
	impactCM := position.DefaultCostModel{
		SwapFeeRate:  0.0004,
		SlippageRate: 0.0002,
		Impact:       position.ImpactConfig{ImpactCoeff: 0.15, MaxImpactBps: 90, MaxParticipationRate: 0.25},
	}

	orders := [][]PoolMember{
		{
			{ID: "m_alt", Resolved: r1, Program: p1, Markets: markets},
			{ID: "m_pri", Resolved: r1, Program: p1, Markets: markets},
		},
		{
			{ID: "m_pri", Resolved: r1, Program: p1, Markets: markets},
			{ID: "m_alt", Resolved: r1, Program: p1, Markets: markets},
		},
	}

	var capByOrder [2]float64
	for oi, members := range orders {
		opts := Options{
			InitialEquity: 100_000,
			FillMode:      FillClose,
			HasAmount:     true,
			CostModel:     impactCM,
			RecordBars:    true,
		}
		want, err := RunPool(ctx, PoolRunRequest{
			Config: poolCfg, Resolved: poolResolved, Members: members, PricesMarkets: markets, Bars: bars,
			MemberSources: map[string]BarSource{"m_alt": NewBarSourceAdapter(csAlt), "m_pri": NewBarSourceAdapter(csPri)},
			Options:       opts,
		})
		require.NoError(t, err)
		got, err := RunPool(ctx, PoolRunRequest{
			Config: poolCfg, Resolved: poolResolved, Members: members, PricesMarkets: markets, Bars: bars,
			MemberColumnarSources: map[string]ColumnarBarSource{"m_alt": csAlt, "m_pri": csPri},
			Options:               opts,
		})
		require.NoError(t, err)
		assertSimResultFullBitExact(t, fmt.Sprintf("PoolAmtOrder[%d]", oi), want, got, true)
		require.NotNil(t, got.Metrics.CapacityP10)
		capByOrder[oi] = *got.Metrics.CapacityP10
	}
	assertFloatBitEqual(t, "PoolAmtOrderCapacityInvariant", capByOrder[0], capByOrder[1])
}

// TestColumnarExplicitPresentMaskZeroValuesParity 专门回归 P1-2：
// 使用全零初始化 []float64（不含 NaN）配合显式 Present []bool 位图编码缺失值（Present=false 处 Values=0.0），
// 验证结算层绝不将 Present=false 的 0.0 误判为显式 0 成交额或 0 资金费率，与 BarSource 路径 100% 逐位一致。
func TestColumnarExplicitPresentMaskZeroValuesParity(t *testing.T) {
	const spec = `name: explicit_present_mask_parity
bar: 1h
market: {select: swap}
rules:
  - id: r
    type: rank
    side: long
    score: "sig"
    select: {top: 1}
    weight: {total: 0.75}
`
	strategy, err := dsl.Parse([]byte(spec))
	require.NoError(t, err)
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"open", "close", "sig"}, nil, nil)
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	require.NoError(t, err)

	t0 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	allBars, err := period.ReplayBars(period.DefaultCalendar, "1h", t0, t0.Add(20*time.Hour), 100)
	require.NoError(t, err)
	replayBars := allBars[1:]

	series := []ColumnarSeriesKey{{Subject: "BTC-USDT", Tag: "swap"}, {Subject: "ETH-USDT", Tag: "swap"}}
	numS, numT := len(series), len(allBars)
	times := make([]time.Time, numT)
	realPres := make([]bool, numT*numS)

	// 所有列数组在 Present=false 处均保持 0.0（而非 NaN）！
	openV, openP := make([]float64, numT*numS), make([]bool, numT*numS)
	closeV, closeP := make([]float64, numT*numS), make([]bool, numT*numS)
	amtV, amtP := make([]float64, numT*numS), make([]bool, numT*numS)
	altV, altP := make([]float64, numT*numS), make([]bool, numT*numS)
	fundV, fundP := make([]float64, numT*numS), make([]bool, numT*numS)
	sigV, sigP := make([]float64, numT*numS), make([]bool, numT*numS)

	for ti, b := range allBars {
		times[ti] = b.StorageStart
		for s := range series {
			off := ti*numS + s
			realPres[off] = true
			px := float64(100+s*40) + float64(ti)*1.5
			openV[off], openP[off] = px-0.5, true
			closeV[off], closeP[off] = px, true
			sigV[off], sigP[off] = math.Sin(float64(ti)*0.7+float64(s)), true

			// 偶数步主列 quote_volume 缺失（Values=0.0, Present=false），应回退读取备选列 amount=3_000_000；
			// 若错误忽略 Present 位图，会把 quote_volume 误当作显式 0.0 而不回退 amount，导致容量采样与冲击成本完全不同！
			if ti%2 == 1 {
				amtV[off], amtP[off] = 6_000_000, true
			} else if ti%4 == 0 {
				altV[off], altP[off] = 3_000_000, true
			}
			// 仅在 8h 整点提供资金费率，其余时刻 Values=0.0, Present=false
			if ti%8 == 0 {
				fundV[off], fundP[off] = 0.0002*float64(s*2-1), true
			}
		}
	}

	tbl := NewColumnarTable(ColumnarTableConfig{
		Market:      dsl.MarketSwap,
		Times:       times,
		Series:      series,
		RealPresent: realPres,
		Columns: []ColumnarColumn{
			{Name: "open", Values: openV, Present: openP},
			{Name: "close", Values: closeV, Present: closeP},
			{Name: "quote_volume", Values: amtV, Present: amtP},
			{Name: "amount", Values: altV, Present: altP},
			{Name: "funding_rate", Values: fundV, Present: fundP},
			{Name: "sig", Values: sigV, Present: sigP},
		},
	})
	colSrc := &MemoryColumnarSource{Markets: map[string]*ColumnarTable{dsl.MarketSwap: tbl}}
	subjects := []frame.Subject{{SubjectID: "BTC-USDT", Active: true}, {SubjectID: "ETH-USDT", Active: true}}

	for _, fillMode := range []string{FillClose, FillNextOpen} {
		req := RunRequest{
			Program:  program,
			Resolved: resolved,
			Markets:  []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
			Bars:     replayBars,
			Options: Options{
				InitialEquity: 100_000,
				SwapFeeBps:    4,
				SlippageBps:   2,
				FillMode:      fillMode,
				FundingColumn: "funding_rate",
				HasAmount:     true,
			},
		}
		compareColumnarAgainstBarSource(t, "ExplicitPresentZero/"+fillMode, req, colSrc)
	}
}

// TestExecutorSettleSlotsStripsSuspendedSlotsWithoutMutatingInput 专门回归 P1-4：
// 直接调用公开 API Executor.SettleSlots 传入包含停牌槽位前向填充价/成交额的切片，
// 验证内部对称剥离停牌槽位（与 Executor.Settle 完全一致）且绝不原地修改调用方传入切片。
func TestExecutorSettleSlotsStripsSuspendedSlotsWithoutMutatingInput(t *testing.T) {
	strategy := dsl.Strategy{Name: "direct_settle_slots", Bar: "1d", Market: dsl.SingleMarket(dsl.MarketEquity)}
	resolved := frame.NewResolved(strategy, "cn_stock", "1d", []string{"open", "close"}, nil, nil)
	bars, err := period.ReplayBars("cn_stock", "1d",
		time.Date(2026, 4, 7, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC), 20)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(bars), 3)

	for _, fillMode := range []string{FillClose, FillNextOpen} {
		opts := Options{
			InitialEquity: 100_000,
			SpotFeeBps:    5,
			SlippageBps:   2,
			FillMode:      fillMode,
			HasAdjFactor:  true,
			HasLimitPct:   true,
			HasAmount:     true,
			RecordBars:    true,
		}
		execMap := NewExecutor(resolved, 24*time.Hour, opts)
		execSlot := NewExecutor(resolved, 24*time.Hour, opts)
		accMap := NewAccumulatorForBar(100_000, "cn_stock", "1d", 24*time.Hour, true)
		accSlot := NewAccumulatorForBar(100_000, "cn_stock", "1d", 24*time.Hour, true)

		tbl := execSlot.Book().SlotTable()
		kA := engine.TargetKey("600000.XSHG", dsl.MarketEquity)
		kB := engine.TargetKey("000001.XSHE", dsl.MarketEquity)
		sA := tbl.Intern(kA)
		sB := tbl.Intern(kB)

		for bi, b := range bars {
			dec := engine.Decision{
				Status: engine.StatusOK,
				Targets: []engine.Target{
					{InstrumentID: "600000.XSHG", Market: dsl.MarketEquity, Weight: quant.Must("0.4")},
					{InstrumentID: "000001.XSHE", Market: dsl.MarketEquity, Weight: quant.Must("0.4")},
				},
			}
			// 第 1 根正常建仓；第 2 根 000001.XSHE 停牌，但调用方传入的 ClosePrices/OpenPrices/Amounts 仍包含其填充价（如 99.0 涨停假价）！
			isSuspB := bi == 1
			if isSuspB {
				dec.Targets[1].Hold = true
			}

			pA, pB := 10.0+float64(bi)*0.3, 20.0+float64(bi)*0.5
			if isSuspB {
				pB = 99.0 // 若未剥离停牌槽位，会污染估值、涨跌停前收与等权基准收益！
			}
			closeMap := map[string]float64{kA: pA, kB: pB}
			openMap := map[string]float64{kA: pA * 0.995, kB: pB * 0.995}
			adjMap := map[string]float64{kA: 1.0, kB: 1.0}
			limMap := map[string]float64{kA: 0.10, kB: 0.10}
			amtMap := map[string]float64{kA: 5_000_000, kB: 5_000_000}
			var suspMap map[string]bool
			var suspSlots []uint32
			if isSuspB {
				suspMap = map[string]bool{kB: true}
				suspSlots = []uint32{sB}
			}

			closeSlice := []position.SlotEntry{{Slot: sA, Value: pA}, {Slot: sB, Value: pB}}
			openSlice := []position.SlotEntry{{Slot: sA, Value: pA * 0.995}, {Slot: sB, Value: pB * 0.995}}
			amtSlice := []position.SlotEntry{{Slot: sA, Value: 5_000_000}, {Slot: sB, Value: 5_000_000}}
			closeOrig := slices.Clone(closeSlice)
			openOrig := slices.Clone(openSlice)
			amtOrig := slices.Clone(amtSlice)

			want, err := execMap.Settle(SettleInput{
				Bar:           b,
				Decision:      dec,
				ClosePrices:   closeMap,
				OpenPrices:    openMap,
				AdjFactors:    adjMap,
				LimitPcts:     limMap,
				Amounts:       amtMap,
				SuspendedKeys: suspMap,
				IsLastBar:     bi == len(bars)-1,
			})
			require.NoError(t, err)
			accMap.AddPending(want.Metric)

			got, err := execSlot.SettleSlots(SlotSettleInput{
				Bar:             b,
				Decision:        dec,
				ClosePrices:     closeSlice,
				OpenPrices:      openSlice,
				AdjFactors:      []position.SlotEntry{{Slot: sA, Value: 1.0}, {Slot: sB, Value: 1.0}},
				LimitPcts:       []position.SlotEntry{{Slot: sA, Value: 0.10}, {Slot: sB, Value: 0.10}},
				Amounts:         amtSlice,
				SuspendedSlots:  suspSlots,
				IsLastBar:       bi == len(bars)-1,
				SessionCalendar: true,
			})
			require.NoError(t, err)
			accSlot.AddPending(got.Metric)

			// 校验调用方入参切片绝未被原地篡改
			require.Equal(t, closeOrig, closeSlice)
			require.Equal(t, openOrig, openSlice)
			require.Equal(t, amtOrig, amtSlice)

			assertFloatBitEqual(t, fmt.Sprintf("SettleSlotsSusp/%s/Bar[%d]/EquityAfter", fillMode, bi), want.Bar.Outcome.EquityAfter, got.Bar.Outcome.EquityAfter)
			assertFloatBitEqual(t, fmt.Sprintf("SettleSlotsSusp/%s/Bar[%d]/Cash", fillMode, bi), want.Bar.Cash, got.Bar.Cash)
			require.Equal(t, want.Bar.Frozen, got.Bar.Frozen)
			require.Equal(t, want.Bar.Events, got.Bar.Events)
		}

		mWant := accMap.Finish()
		mGot := accSlot.Finish()
		assertFloatBitEqual(t, "SettleSlotsSusp/FinalEquity/"+fillMode, mWant.FinalEquity, mGot.FinalEquity)
	}
}

// uncomparableValueMarketSource 是包含切片字段的不可比较值类型 ColumnarMarketSource 实现，
// 若代码直接执行接口 `a == b` 会在运行时立即触发 panic: comparing uncomparable type。
type uncomparableValueMarketSource struct {
	*ColumnarTable
	nonComparableGuard []float64
}

type uncomparableValueBarSource struct {
	mkt string
	src uncomparableValueMarketSource
}

func (u uncomparableValueBarSource) LoadColumnar(context.Context, []period.PeriodBoundaries, engine.ParamSet) (map[string]ColumnarMarketSource, error) {
	return map[string]ColumnarMarketSource{u.mkt: u.src}, nil
}
func (u uncomparableValueBarSource) End() time.Time                { return time.Time{} }
func (u uncomparableValueBarSource) Applied(int64) engine.ParamSet { return nil }
func (u uncomparableValueBarSource) Rejected(int64) []string       { return nil }
func (u uncomparableValueBarSource) Close(context.Context) error   { return nil }

// TestUncomparableValueColumnarMarketSourceAndTimeRemapParams 专门回归 P2-2 与 P2-3：
// 1) 验证含切片的不可比较值类型实现 ColumnarMarketSource 在跨段 Run 与多成员 RunPool 中均零 panic 且逐位恒等；
// 2) 验证 TimeRemap 下 NewBarSourceAdapter 的 paramsByTime 索引与 ColumnarTable.ParamValuesAt 完全对齐。
func TestUncomparableValueColumnarMarketSourceAndTimeRemapParams(t *testing.T) {
	ctx := context.Background()
	const spec = `name: uncomparable_val_src
bar: 1h
market: {select: swap}
rules:
  - id: r
    type: rank
    side: long
    score: "sig"
    select: {top: 1}
    weight: {total: 0.8}
`
	s, err := dsl.Parse([]byte(spec))
	require.NoError(t, err)
	res := frame.NewResolved(s, period.DefaultCalendar, "1h", []string{"close", "sig"}, nil, nil)
	prog, err := dsl.Compile(s, res.CompileColumns())
	require.NoError(t, err)

	t0 := time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", t0, t0.Add(16*time.Hour), 50)
	require.NoError(t, err)
	times := make([]time.Time, len(bars))
	realPres := make([]bool, len(bars)*2)
	closeV, sigV := make([]float64, len(bars)*2), make([]float64, len(bars)*2)
	for ti, b := range bars {
		times[ti] = b.StorageStart
		for si := 0; si < 2; si++ {
			off := ti*2 + si
			realPres[off] = true
			closeV[off] = float64(100+si*20) + float64(ti)
			sigV[off] = math.Sin(float64(ti) + float64(si))
		}
	}
	tbl := NewColumnarTable(ColumnarTableConfig{
		Market:      dsl.MarketSwap,
		Times:       times,
		Series:      []ColumnarSeriesKey{{Subject: "BTC-USDT", Tag: "swap"}, {Subject: "ETH-USDT", Tag: "swap"}},
		RealPresent: realPres,
		Columns:     []ColumnarColumn{{Name: "close", Values: closeV}, {Name: "sig", Values: sigV}},
	})
	valSrc := uncomparableValueBarSource{
		mkt: dsl.MarketSwap,
		src: uncomparableValueMarketSource{ColumnarTable: tbl, nonComparableGuard: []float64{1, 2, 3}},
	}
	subjects := []frame.Subject{{SubjectID: "BTC-USDT", Active: true}, {SubjectID: "ETH-USDT", Active: true}}
	markets := []Market{{Market: dsl.MarketSwap, Subjects: subjects}}

	gotRun, err := Run(ctx, RunRequest{
		Program:        prog,
		Resolved:       res,
		Markets:        markets,
		Bars:           bars,
		ColumnarSource: valSrc,
		Options:        Options{InitialEquity: 10_000, SwapFeeBps: 4, ChunkBars: 5},
	})
	require.NoError(t, err)
	wantRun, err := Run(ctx, RunRequest{
		Program:  prog,
		Resolved: res,
		Markets:  markets,
		Bars:     bars,
		Source:   NewBarSourceAdapter(valSrc),
		Options:  Options{InitialEquity: 10_000, SwapFeeBps: 4, ChunkBars: 5},
	})
	require.NoError(t, err)
	assertSimResultFullBitExact(t, "UncomparableValueRun", wantRun, gotRun, false)

	const poolYAML = `name: uncomparable_pool
bar: 1h
strategy_pool:
  members:
    - {id: m1, strategy: uncomparable_val_src}
    - {id: m2, strategy: uncomparable_val_src}
  allocation: {method: fixed, ratios: {m1: 0.5, m2: 0.5}}
  fees: {swap_bps: 4}
`
	pDSL, err := dsl.Parse([]byte(poolYAML))
	require.NoError(t, err)
	pDSL.Market = dsl.SingleMarket(dsl.MarketSwap)
	pRes := frame.NewResolved(pDSL, period.DefaultCalendar, "1h", nil, nil, nil)
	pCfg, err := pool.NewConfig(pDSL, pRes.Market, map[string]dsl.Strategy{"m1": s, "m2": s}, engine.PoolClock{})
	require.NoError(t, err)

	wantPool, err := RunPool(ctx, PoolRunRequest{
		Config:        pCfg,
		Resolved:      pRes,
		PricesMarkets: markets,
		Members:       []PoolMember{{ID: "m1", Resolved: res, Program: prog, Markets: markets}, {ID: "m2", Resolved: res, Program: prog, Markets: markets}},
		Bars:          bars,
		MemberSources: map[string]BarSource{"m1": NewBarSourceAdapter(valSrc), "m2": NewBarSourceAdapter(valSrc)},
		Options:       Options{InitialEquity: 10_000, SwapFeeBps: 4, ChunkBars: 5},
	})
	require.NoError(t, err)
	gotPool, err := RunPool(ctx, PoolRunRequest{
		Config:                pCfg,
		Resolved:              pRes,
		PricesMarkets:         markets,
		Members:               []PoolMember{{ID: "m1", Resolved: res, Program: prog, Markets: markets}, {ID: "m2", Resolved: res, Program: prog, Markets: markets}},
		Bars:                  bars,
		MemberColumnarSources: map[string]ColumnarBarSource{"m1": valSrc, "m2": valSrc},
		Options:               Options{InitialEquity: 10_000, SwapFeeBps: 4, ChunkBars: 5},
	})
	require.NoError(t, err)
	assertFloatBitEqual(t, "UncomparableValuePool", wantPool.Metrics.FinalEquity, gotPool.Metrics.FinalEquity)

	// P2-3: TimeRemap + ParamsByTime 在 NewBarSourceAdapter 下的对齐检验
	u0 := bars[0].StorageStart.Unix()
	u1 := bars[1].StorageStart.Unix()
	paramTbl := NewColumnarTable(ColumnarTableConfig{
		Market:      dsl.MarketSwap,
		Times:       times[:2],
		Series:      []ColumnarSeriesKey{{Subject: "BTC-USDT", Tag: "swap"}},
		RealPresent: []bool{true, true},
		Columns:     []ColumnarColumn{{Name: "close", Values: []float64{100, 110}}},
		TimeRemap:   map[int64]int{u0: 1}, // u0 重映射到 tIdx=1（即 u1 时刻的参数 42.5）
		ParamsByTime: map[int64]map[[2]string][]float64{
			u0: {{"f", "w"}: {10.0}},
			u1: {{"f", "w"}: {42.5}},
		},
	})
	tIdx, ok := paramTbl.FindBar(u0)
	require.True(t, ok)
	require.Equal(t, 1, tIdx)
	require.Equal(t, []float64{42.5}, paramTbl.ParamValuesAt("f", "w", tIdx))

	adaptedSegs, err := NewBarSourceAdapter(&MemoryColumnarSource{
		Markets: map[string]*ColumnarTable{dsl.MarketSwap: paramTbl},
	}).Load(ctx, bars[:1], nil)
	require.NoError(t, err)
	require.Equal(t, 42.5, adaptedSegs[dsl.MarketSwap].Rows.Bars[u0]["BTC-USDT"].Params["f"]["w"])
}

type ifaceSliceWrapperMarketSource struct {
	ColumnarMarketSource
	payload any
}

// TestSameColumnarMarketSourceHandlesInterfaceHoldingSlice 回归 P2-6：
// 结构体类型本身 Type().Comparable() == true，但其接口字段动态值持有切片 []int 时，
// reflect.Value.Comparable() 必须安全返回 false 而绝不 panic。
func TestSameColumnarMarketSourceHandlesInterfaceHoldingSlice(t *testing.T) {
	tbl := NewColumnarTable(ColumnarTableConfig{Market: dsl.MarketSwap})
	a := ifaceSliceWrapperMarketSource{ColumnarMarketSource: tbl, payload: []int{1, 2}}
	b := ifaceSliceWrapperMarketSource{ColumnarMarketSource: tbl, payload: []int{1, 2}}
	require.NotPanics(t, func() {
		require.False(t, sameColumnarMarketSource(a, b))
	})
}
