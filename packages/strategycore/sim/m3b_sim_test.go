package sim

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/stockrule"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

func TestRunStockAShareTPlus1AndHKLotSizeFailClosed(t *testing.T) {
	ctx := context.Background()

	// 1. A 股 1h 日内策略：09:30~10:30 首根买入后，同交易日第二根信号翻转清仓须受 T+1 拦截，次交易日方可清仓
	strategy, err := dsl.Parse([]byte(`name: ashare_t1_intraday
bar: 1h
rules:
  - id: r
    type: rank
    filter: "sig > 0"
    score: "sig"
    select: {top: 1}
    weight: {total: 0.5}
portfolio:
  max_missing: 1
`))
	require.NoError(t, err)
	strategy.Market = dsl.SingleMarket(dsl.MarketEquity)
	resolved := frame.NewResolved(strategy, "cn_stock", "1h", []string{"close", "open", "amount", "sig"}, nil, nil)
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 4, 7, 1, 30, 0, 0, time.UTC) // 北京时间周二 09:30
	end := time.Date(2026, 4, 8, 7, 0, 0, 0, time.UTC)    // 北京时间周三 15:00
	bars, err := period.ReplayBars("cn_stock", "1h", start, end, 100)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(bars), 6)

	rows := map[int64]map[string]frame.Row{}
	for i, b := range bars {
		sig := -1.0
		if i == 0 {
			sig = 10.0 // 仅首根（周二上午第 1 根）给出买入信号，同日后续根与周三均为清仓信号
		}
		rows[b.StorageStart.Unix()] = map[string]frame.Row{
			"688001.XSHG": {
				SubjectID: "688001.XSHG",
				DataTime:  b.StorageStart,
				Values:    map[string]float64{"open": 50, "close": 50, "amount": 5_000_000, "sig": sig},
			},
		}
	}
	src := &MemorySource{Segments: map[string]MarketSegment{dsl.MarketEquity: {Rows: frame.RangeRows{Bars: rows}}}}
	markets := []Market{{
		Market:   dsl.MarketEquity,
		Subjects: []frame.Subject{{SubjectID: "688001.XSHG", Active: true}},
	}}

	cmAShare, err := position.NewStockMarketCostModel(position.StockMarketConfig{
		Market:      stockrule.MarketAShare,
		SlippageBps: 5,
		Impact:      position.ImpactConfig{ImpactCoeff: 0.1, MaxParticipationRate: 0.1},
	})
	require.NoError(t, err)

	res, err := Run(ctx, RunRequest{
		Program:  program,
		Resolved: resolved,
		Markets:  markets,
		Bars:     bars,
		Source:   src,
		Options: Options{
			InitialEquity: 1_000_000,
			CostModel:     cmAShare,
			RecordBars:    true,
		},
	})
	require.NoError(t, err)
	// 首根买入科创板整股（500,000 / 50 = 10,000 股，或扣费收敛整股 >= 9900 股）
	pos0 := res.Bars[0].Positions["688001.XSHG|equity"]
	require.Greater(t, pos0.Quantity, float64(9900))
	require.Equal(t, math.Trunc(pos0.Quantity), pos0.Quantity)
	// 同交易日第 2 根（周二盘中）清仓被 T+1 拦截
	require.Equal(t, "t_plus_1", res.Bars[1].Outcome.UnfilledReasons["688001.XSHG|equity"])
	require.Equal(t, pos0.Quantity, res.Bars[1].Positions["688001.XSHG|equity"].Quantity)
	// 次交易日（周三）解锁后全部清仓至 0 持仓
	require.Empty(t, res.Bars[len(res.Bars)-1].Positions)
	limText := strings.Join(res.Metrics.Limitations, "\n")
	require.Contains(t, limText, "A 股整手")
	require.Contains(t, limText, "平方根市场冲击")
	require.Contains(t, limText, "5 bps 滑点")
	require.NotContains(t, limText, "不含盘口冲击")
	require.NotContains(t, limText, "不含滑点与盘口冲击")

	// 1b. next_open 模式下 A 股 T+1 跨日执行 + 除权送转组合端到端核验
	adjRows := map[int64]map[string]frame.Row{}
	for i, b := range bars {
		sig := -1.0
		if i == 0 {
			sig = 10.0 // Bar 0 产出买入信号 -> Bar 1（同属周二）开盘买入并当日锁仓；Bar 1 产出清仓信号 -> Bar 2（仍属周二）开盘受 T+1 拦截
		}
		adj := 1.0
		px := 50.0
		if i >= 4 { // 周三除权 10 送 3（adj=1.3），价格 40
			adj = 1.3
			px = 40.0
		}
		adjRows[b.StorageStart.Unix()] = map[string]frame.Row{
			"688001.XSHG": {
				SubjectID: "688001.XSHG",
				DataTime:  b.StorageStart,
				Values:    map[string]float64{"open": px, "close": px, "adj_factor": adj, "amount": 5_000_000, "sig": sig},
			},
		}
	}
	resNextOpen, err := Run(ctx, RunRequest{
		Program:  program,
		Resolved: frame.NewResolved(strategy, "cn_stock", "1h", []string{"close", "open", "adj_factor", "amount", "sig"}, nil, nil),
		Markets:  markets,
		Bars:     bars,
		Source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketEquity: {Rows: frame.RangeRows{Bars: adjRows}}}},
		Options: Options{
			InitialEquity: 1_000_000,
			FillMode:      FillNextOpen,
			HasAdjFactor:  true,
			CostModel:     cmAShare,
			RecordBars:    true,
		},
	})
	require.NoError(t, err)
	require.Empty(t, resNextOpen.Bars[0].Positions, "next_open 首根开盘不成交")
	require.Greater(t, resNextOpen.Bars[1].Positions["688001.XSHG|equity"].Quantity, float64(9900))
	require.Equal(t, "t_plus_1", resNextOpen.Bars[2].Outcome.UnfilledReasons["688001.XSHG|equity"], "同交易日次根开盘清仓须受 T+1 拦截")
	require.Empty(t, resNextOpen.Bars[len(resNextOpen.Bars)-1].Positions, "跨日除权并解锁后全部清仓")
	require.GreaterOrEqual(t, resNextOpen.FinalBook.Cash, 0.0)

	// 2. 港股候选标的缺失 lot_size 时，sim.Run 必须 fail-closed 直接返回 ErrMissingHKLotSize
	cmHKMissing, err := position.NewStockMarketCostModel(position.StockMarketConfig{
		Market:   stockrule.MarketHKEX,
		LotSizes: map[string]int64{"00700.XHKG": 100}, // 故意缺少 00005.XHKG
	})
	require.NoError(t, err)
	hkRows := map[int64]map[string]frame.Row{
		bars[0].StorageStart.Unix(): {
			"00005.XHKG": {
				SubjectID: "00005.XHKG",
				DataTime:  bars[0].StorageStart,
				Values:    map[string]float64{"open": 68, "close": 68, "amount": 1_000_000, "sig": 10},
			},
		},
	}
	_, hkErr := Run(ctx, RunRequest{
		Program:  program,
		Resolved: frame.NewResolved(strategy, "hk_stock", "1h", []string{"close", "open", "amount", "sig"}, nil, nil),
		Markets:  []Market{{Market: dsl.MarketEquity, Subjects: []frame.Subject{{SubjectID: "00005.XHKG", Active: true}}}},
		Bars:     bars[:1],
		Source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketEquity: {Rows: frame.RangeRows{Bars: hkRows}}}},
		Options: Options{
			InitialEquity: 1_000_000,
			CostModel:     cmHKMissing,
		},
	})
	require.ErrorIs(t, hkErr, stockrule.ErrMissingHKLotSize)
}

func TestRunParticipationCapCapacityNoInflationAndPairSyncClose(t *testing.T) {
	ctx := context.Background()

	// 1. 验证开启 MaxParticipationRate 截断成交后，CapacityP10 仍按截断前原始目标调仓金额核算（绝不反推虚高 10 倍）
	stratSingle, err := dsl.Parse([]byte(`name: cap_check
bar: 1h
market: {select: swap}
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
	resSingle := frame.NewResolved(stratSingle, period.DefaultCalendar, "1h", []string{"close", "amount", "m"}, nil, nil)
	progSingle, err := dsl.Compile(stratSingle, resSingle.CompileColumns())
	require.NoError(t, err)

	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(2*time.Hour), 10)
	require.NoError(t, err)

	// 初始资金 1,000,000，目标权重 0.5（原始拟买 500,000，|Δw|=0.5），当根成交额 1,000,000：
	// 真实 1% 容量应为 0.01 * 1,000,000 / 0.5 = 20,000（即使 p_max=0.05 将实际成交截断到 50,000，容量也绝不能虚增到 200,000！）
	rowsSingle := map[int64]map[string]frame.Row{}
	for _, b := range bars {
		rowsSingle[b.StorageStart.Unix()] = map[string]frame.Row{
			"SOL-USDT": {
				SubjectID: "SOL-USDT",
				DataTime:  b.StorageStart,
				Values:    map[string]float64{"close": 100, "amount": 1_000_000, "m": 1},
			},
		}
	}
	cmCap := position.DefaultCostModel{
		Impact: position.ImpactConfig{MaxParticipationRate: 0.05},
	}
	outCap, err := Run(ctx, RunRequest{
		Program:  progSingle,
		Resolved: resSingle,
		Markets:  []Market{{Market: dsl.MarketSwap, Subjects: []frame.Subject{{SubjectID: "SOL-USDT", Active: true}}}},
		Bars:     bars,
		Source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rowsSingle}}}},
		Options: Options{
			InitialEquity:  1_000_000,
			CostModel:      cmCap,
			NeedsBarAmount: true,
			TrackCapacity:  true,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, outCap.Metrics.CapacityP10)
	// Bar 0: |Δw|=0.50 -> 20,000；Bar 1: 已持 50,000、剩余目标变动 450,000 (|Δw|=0.45) -> 22,222.2222；P10 = 20,222.2222（绝不因 p_max=0.05 虚增至 200,000）
	require.InDelta(t, 20_222.2222, *outCap.Metrics.CapacityP10, 1.0)

	// 2. 配对策略（HasPairs）建仓与目标消失平仓时的两腿同步限流（严禁单腿裸露）
	stratPair, err := dsl.Parse([]byte(`name: pair_liq_sync
bar: 1h
market: {select: swap}
rules:
  - id: p
    type: pair
    pairs:
      - {id: ab, long: A-USDT, short: B-USDT}
    filter: "long.spread > 0"
    score: "long.spread"
    weight: {total: 1.0}
portfolio:
  max_missing: 1
`))
	require.NoError(t, err)
	resPair := frame.NewResolved(stratPair, period.DefaultCalendar, "1h", []string{"close", "amount", "spread"}, nil, nil)
	progPair, err := dsl.Compile(stratPair, append(resPair.CompileColumns(), "long.spread", "short.spread"))
	require.NoError(t, err)

	pairBars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(3*time.Hour), 10)
	require.NoError(t, err)
	rowsPair := map[int64]map[string]frame.Row{
		// Bar 0: spread > 0 建仓（目标各 500），但 A 腿成交额仅 2000（p_max=0.10 -> Q_cap=200），B 腿成交额 100,000 -> 两腿必须同步只开 +200 / -200
		pairBars[0].StorageStart.Unix(): {
			"A-USDT": {SubjectID: "A-USDT", DataTime: pairBars[0].StorageStart, Values: map[string]float64{"close": 10, "amount": 2000, "spread": 1}},
			"B-USDT": {SubjectID: "B-USDT", DataTime: pairBars[0].StorageStart, Values: map[string]float64{"close": 20, "amount": 100_000, "spread": 1}},
		},
		// Bar 1: spread <= 0 目标消失触发平仓（各持 200），此时 B 腿成交额仅 1000（Q_cap=100），A 腿成交额 100,000 -> 两腿必须同步各平 100，剩余 +100 / -100
		pairBars[1].StorageStart.Unix(): {
			"A-USDT": {SubjectID: "A-USDT", DataTime: pairBars[1].StorageStart, Values: map[string]float64{"close": 10, "amount": 100_000, "spread": -1}},
			"B-USDT": {SubjectID: "B-USDT", DataTime: pairBars[1].StorageStart, Values: map[string]float64{"close": 20, "amount": 1000, "spread": -1}},
		},
		// Bar 2: 两腿流动性充足，剩余 +100 / -100 同步全部平清
		pairBars[2].StorageStart.Unix(): {
			"A-USDT": {SubjectID: "A-USDT", DataTime: pairBars[2].StorageStart, Values: map[string]float64{"close": 10, "amount": 100_000, "spread": -1}},
			"B-USDT": {SubjectID: "B-USDT", DataTime: pairBars[2].StorageStart, Values: map[string]float64{"close": 20, "amount": 100_000, "spread": -1}},
		},
	}
	outPair, err := Run(ctx, RunRequest{
		Program:  progPair,
		Resolved: resPair,
		Markets: []Market{{
			Market:   dsl.MarketSwap,
			Subjects: []frame.Subject{{SubjectID: "A-USDT", Active: true}, {SubjectID: "B-USDT", Active: true}},
		}},
		Bars:   pairBars,
		Source: &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rowsPair}}}},
		Options: Options{
			InitialEquity: 1000,
			CostModel:     position.DefaultCostModel{Impact: position.ImpactConfig{MaxParticipationRate: 0.10}},
			RecordBars:    true,
		},
	})
	require.NoError(t, err)
	require.InDelta(t, 200.0, outPair.Bars[0].Positions["A-USDT|swap"].Value, 1e-6)
	require.InDelta(t, -200.0, outPair.Bars[0].Positions["B-USDT|swap"].Value, 1e-6)
	require.InDelta(t, 100.0, outPair.Bars[1].Positions["A-USDT|swap"].Value, 1e-6)
	require.InDelta(t, -100.0, outPair.Bars[1].Positions["B-USDT|swap"].Value, 1e-6)
	require.Empty(t, outPair.Bars[2].Positions)

	// 3. 期现配对（pairs: spot_swap）连续换仓 AAA -> BBB -> CCC（含高总权重 1.8 与参与率上限 5%）：全程零单腿裸露，CCC 涨 30% 零方向性亏损
	stratSpotSwap, err := dsl.Parse([]byte(`name: spot_swap_rotation
bar: 1h
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs: spot_swap
    score: "short.carry - long.carry"
    select: {top: 1}
    weight: {total: 1.8}
portfolio:
  leverage: 2
  max_missing: 1
`))
	require.NoError(t, err)
	resSpotSwap := frame.NewResolved(stratSpotSwap, period.DefaultCalendar, "1h", []string{"close", "amount", "carry"}, nil, nil)
	progSpotSwap, err := dsl.Compile(stratSpotSwap, append(resSpotSwap.CompileColumns(), "long.carry", "short.carry"))
	require.NoError(t, err)

	rotBars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(4*time.Hour), 10)
	require.NoError(t, err)
	spotRows := map[int64]map[string]frame.Row{}
	swapRows := map[int64]map[string]frame.Row{}
	rotWinners := []string{"AAA-USDT", "BBB-USDT", "CCC-USDT", "CCC-USDT"}
	for bi, b := range rotBars {
		k := b.StorageStart.Unix()
		spotRows[k] = map[string]frame.Row{}
		swapRows[k] = map[string]frame.Row{}
		for _, id := range []string{"AAA-USDT", "BBB-USDT", "CCC-USDT"} {
			px := 100.0
			if bi == 3 && id == "CCC-USDT" {
				px = 130.0 // 第 4 根 CCC 暴涨 30%
			}
			spotAmt := 100_000_000.0
			if (bi == 1 && id == "AAA-USDT") || (bi == 2 && id == "BBB-USDT") {
				spotAmt = 1_000_000.0 // 被换出标的现货成交额受限（5% = 50,000）
			}
			score := 1.0
			if id == rotWinners[bi] {
				score = 10.0
			}
			spotRows[k][id] = frame.Row{SubjectID: id, DataTime: b.StorageStart, Values: map[string]float64{"close": px, "amount": spotAmt, "carry": 0}}
			swapRows[k][id] = frame.Row{SubjectID: id, DataTime: b.StorageStart, Values: map[string]float64{"close": px, "amount": 100_000_000, "carry": score}}
		}
	}
	subs := []frame.Subject{
		{SubjectID: "AAA-USDT", Active: true},
		{SubjectID: "BBB-USDT", Active: true},
		{SubjectID: "CCC-USDT", Active: true},
	}
	outRot, err := Run(ctx, RunRequest{
		Program:  progSpotSwap,
		Resolved: resSpotSwap,
		Markets: []Market{
			{Market: dsl.MarketSpot, Subjects: subs},
			{Market: dsl.MarketSwap, Subjects: subs},
		},
		Bars: rotBars,
		Source: &MemorySource{Segments: map[string]MarketSegment{
			dsl.MarketSpot: {Rows: frame.RangeRows{Bars: spotRows}},
			dsl.MarketSwap: {Rows: frame.RangeRows{Bars: swapRows}},
		}},
		Options: Options{
			InitialEquity: 1_000_000,
			CostModel:     position.DefaultCostModel{Impact: position.ImpactConfig{MaxParticipationRate: 0.05}},
			RecordBars:    true,
		},
	})
	require.NoError(t, err)
	for bi, br := range outRot.Bars {
		for _, id := range []string{"AAA-USDT", "BBB-USDT", "CCC-USDT"} {
			sp := br.Positions[id+"|spot"].Value
			sw := br.Positions[id+"|swap"].Value
			require.InDelta(t, 0.0, sp+sw, 1e-6, "bar=%d %s spot=%v swap=%v must have zero net exposure", bi, id, sp, sw)
		}
	}
	require.InDelta(t, 1_000_000.0, outRot.Metrics.FinalEquity, 1e-4)
}
