package replay

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/sim"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/perfmetrics"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

func TestPR1aYearlyQuarterlyWorstYearAndRecentTwoYears(t *testing.T) {
	// 构造横跨 2023-06-01 至 2026-06-30（> 3 年）的日线权益序列，验证：
	// 1. 分年、分季累计收益连乘与整段 TotalReturn 误差 < 1e-8；
	// 2. worst_year 命中亏损年份 2024；
	// 3. recent_two_years 覆盖 (2024-06-30, 2026-06-30] 且独立于整段统计。
	acc := sim.NewAccumulatorForBar(100.0, period.DefaultCalendar, "1d", 24*time.Hour, false)
	start := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	eq := 100.0
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		barEnd := day.Add(24 * time.Hour)
		var dailyRet float64
		switch day.Year() {
		case 2023:
			dailyRet = 0.0005 + float64(day.Day()%3-1)*0.0004
		case 2024:
			dailyRet = -0.0008 + float64(day.Day()%5-2)*0.0005
		case 2025:
			dailyRet = 0.0009 + float64(day.Day()%4-1)*0.0003
		default:
			dailyRet = 0.0002 + float64(day.Day()%3-1)*0.0002
		}
		prevEq := eq
		eq *= 1 + dailyRet
		traded := prevEq * 0.2
		fee := traded * 0.0005
		slip := traded * 0.0002
		funding := -0.001 // 持仓簿负值 = 资金费净收入 +0.001
		pricePnL := (eq - prevEq) + fee + slip + funding
		out := position.Outcome{
			EquityBefore:    prevEq,
			EquityAfter:     eq,
			Traded:          traded,
			Fee:             fee,
			Slippage:        slip,
			Funding:         funding,
			Turnover:        0.1,
			SpotValue:       eq * 0.6,
			SwapGrossValue:  eq * 0.4,
			LongPricePnL:    pricePnL * 0.7,
			ShortPricePnL:   pricePnL * 0.3,
			LongFee:         fee * 0.6,
			ShortFee:        fee * 0.4,
			LongSlippage:    slip * 0.6,
			ShortSlippage:   slip * 0.4,
			LongFunding:     funding * 0.3,
			ShortFunding:    funding * 0.7,
			LongGrossValue:  eq * 0.6,
			ShortGrossValue: eq * 0.4,
		}
		acc.AddDetailed(barEnd, true, true, "", out, 2, sim.BarContext{})
	}

	got := acc.Finish()
	require.Len(t, got.Yearly, 4, "应包含 2023/2024/2025/2026 四个自然年")
	require.Equal(t, []string{"2023", "2024", "2025", "2026"}, []string{
		got.Yearly[0].Period, got.Yearly[1].Period, got.Yearly[2].Period, got.Yearly[3].Period,
	})
	require.Len(t, got.Quarterly, 13, "2023-Q2..2026-Q2 共 13 个自然季")

	// 分年连乘与整段 TotalReturn 误差 < 1e-8。
	yearProd := 1.0
	for _, y := range got.Yearly {
		yearProd *= 1 + y.TotalReturn
		require.NotNil(t, y.DailySharpeRatio)
		require.NotNil(t, y.AnnualizedReturn)
		require.NotNil(t, y.GrossMarginBps)
		require.NotNil(t, y.NetMarginBps)
	}
	require.InDelta(t, got.TotalReturn, yearProd-1, 1e-8, "分年累计收益连乘必须等于整段 TotalReturn")

	// 分季连乘与整段 TotalReturn 误差 < 1e-7（含 13 季 Round8 修约误差）。
	quarterProd := 1.0
	for _, q := range got.Quarterly {
		quarterProd *= 1 + q.TotalReturn
	}
	require.InDelta(t, got.TotalReturn, quarterProd-1, 1e-7, "分季累计收益连乘必须等于整段 TotalReturn（含 13 季 sim.Round8 修约误差）")

	// worst_year 必须命中 2024。
	require.NotNil(t, got.WorstYear)
	require.Equal(t, "2024", got.WorstYear.Period)
	require.Less(t, got.WorstYear.TotalReturn, 0.0)

	// recent_two_years 必须给出且从 2024-07-01 至 2026-06-30。
	require.NotNil(t, got.RecentTwoYears)
	require.Equal(t, "2024-07-01~2026-06-30", got.RecentTwoYears.Period)
	require.Equal(t, 730, got.RecentTwoYears.Bars)
	require.NotNil(t, got.RecentTwoYears.DailySharpeRatio)

	// 验证多空分腿归因恒等式：Long.NetPnL + Short.NetPnL == FinalEquity - InitialEquity。
	require.NotNil(t, got.LegAttribution)
	legSum := got.LegAttribution.Long.NetPnL + got.LegAttribution.Short.NetPnL
	require.InDelta(t, got.FinalEquity-got.InitialEquity, legSum, 1e-6)
	require.InDelta(t, 0.6, got.LegAttribution.Long.AverageExposure, 1e-4)
	require.InDelta(t, 0.4, got.LegAttribution.Short.AverageExposure, 1e-4)

	// 短于 2 年的回放不应生成 recent_two_years。
	shortAcc := sim.NewAccumulatorForBar(100.0, period.DefaultCalendar, "1d", 24*time.Hour, false)
	for i := 0; i < 60; i++ {
		barEnd := start.AddDate(0, 0, i+1)
		shortAcc.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: 100, EquityAfter: 100 + float64(i)*0.1}, 1, sim.BarContext{})
	}
	require.Nil(t, shortAcc.Finish().RecentTwoYears)
}

func TestPR1aExPostBetaCryptoAndStockEqualWeight(t *testing.T) {
	t.Run("crypto_btc_beta_one_zero_and_short_omitted", func(t *testing.T) {
		// 构造 35 天加密日线：BTC-USDT 日收益随正弦变化，策略 1 精确跟踪 BTC（Beta=1），策略 2 与 BTC 正交（Beta=0）。
		days := 35
		benchRets := make([]float64, days-1)
		btcPrices := make([]float64, days)
		btcPrices[0] = 50000
		for i := 1; i < days; i++ {
			r := math.Sin(float64(i)*0.55) * 0.03
			benchRets[i-1] = r
			btcPrices[i] = btcPrices[i-1] * (1 + r)
		}
		// 构造与 benchRets 严格正交的策略 2 日收益序列。
		meanB := 0.0
		for _, r := range benchRets {
			meanB += r
		}
		meanB /= float64(len(benchRets))
		varB := 0.0
		for _, r := range benchRets {
			d := r - meanB
			varB += d * d
		}
		orthRets := make([]float64, len(benchRets))
		cov := 0.0
		for i := range orthRets {
			orthRets[i] = math.Cos(float64(i+1)*0.8) * 0.02
			cov += orthRets[i] * (benchRets[i] - meanB)
		}
		for i := range orthRets {
			orthRets[i] = 0.001 + orthRets[i] - (cov/varB)*(benchRets[i]-meanB)
		}

		accOne := sim.NewAccumulatorForBar(100, period.DefaultCalendar, "1d", 24*time.Hour, false)
		accZero := sim.NewAccumulatorForBar(100, period.DefaultCalendar, "1d", 24*time.Hour, false)
		accShort := sim.NewAccumulatorForBar(100, period.DefaultCalendar, "1d", 24*time.Hour, false)
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		eqOne, eqZero := 100.0, 100.0
		for i := 0; i < days; i++ {
			barEnd := base.AddDate(0, 0, i+1)
			if i > 0 {
				eqOne *= 1 + (0.0005 + 1.0*benchRets[i-1])
				eqZero *= 1 + orthRets[i-1]
			}
			ctx := sim.BarContext{ClosePrices: map[string]float64{"BTC-USDT|spot": btcPrices[i]}}
			accOne.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: eqOne, EquityAfter: eqOne}, 1, ctx)
			accZero.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: eqZero, EquityAfter: eqZero}, 1, ctx)
			if i < 30 {
				// 30 天只有 29 个相邻日收益对，低于 30 日门槛。
				accShort.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: eqOne, EquityAfter: eqOne}, 1, ctx)
			}
		}

		mOne := accOne.Finish()
		require.NotNil(t, mOne.ExPostBeta)
		require.Equal(t, "BTC-USDT", mOne.ExPostBetaBenchmark)
		require.Equal(t, 34, mOne.ExPostBetaSamples)
		require.InDelta(t, 1.0, *mOne.ExPostBeta, 1e-4)

		mZero := accZero.Finish()
		require.NotNil(t, mZero.ExPostBeta)
		require.InDelta(t, 0.0, *mZero.ExPostBeta, 1e-4)

		mShort := accShort.Finish()
		require.Nil(t, mShort.ExPostBeta, "29 个有效日收益对必须省略 Beta")
		require.Empty(t, mShort.ExPostBetaBenchmark)
		require.Zero(t, mShort.ExPostBetaSamples)
	})

	t.Run("stock_equal_weight_with_split_adjustment", func(t *testing.T) {
		// 构造 35 个 A 股交易日、两只股票（第 15 日股票 A 10 送 10 除权：收盘价腰斩、adj_factor 翻倍）。
		// 策略净值严格等于全池复权等权收益，验证 Beta 严格为 1.0000，不被除权假跌污染。
		acc := sim.NewAccumulatorForBar(100, "cn_stock", "1d", 24*time.Hour, true)
		shanghai := period.MarketLocation("cn_stock")
		pA, pB := 20.0, 40.0
		adjA, adjB := 1.0, 1.0
		eq := 100.0
		for i := 0; i < 35; i++ {
			barEnd := time.Date(2026, 1, 1, 15, 0, 0, 0, shanghai).AddDate(0, 0, i)
			if i > 0 {
				rA := math.Sin(float64(i)*0.4) * 0.025
				rB := math.Cos(float64(i)*0.6) * 0.02
				pA *= 1 + rA
				pB *= 1 + rB
				if i == 15 {
					// 10 送 10 除权：不复权价腰斩、后复权因子翻倍，真实含权收益仍为 rA。
					pA *= 0.5
					adjA *= 2.0
				}
				ewRet := (rA + rB) / 2
				eq *= 1 + ewRet
			}
			ctx := sim.BarContext{
				ClosePrices: map[string]float64{"000001.XSHE|equity": pA, "600000.XSHG|equity": pB},
				AdjFactors:  map[string]float64{"000001.XSHE|equity": adjA, "600000.XSHG|equity": adjB},
			}
			acc.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: eq, EquityAfter: eq}, 2, ctx)
		}
		got := acc.Finish()
		require.NotNil(t, got.ExPostBeta)
		require.Equal(t, "数据集全部标的等权（复权）", got.ExPostBetaBenchmark)
		require.Equal(t, 34, got.ExPostBetaSamples)
		require.InDelta(t, 1.0, *got.ExPostBeta, 1e-4)
	})

	t.Run("benchmark_missing_day_skips_mismatched_horizon_stock_and_crypto", func(t *testing.T) {
		// 股票基准缺日：第 15 日全市场无行情（closePrices 为空），第 16 日策略与第 15 日比较（1 天）而基准 prevDay 是第 14 日（跨 2 天）。
		// 校验 ew.prevDay != prev.Day 必须跳过该错位对；如去掉校验且在第 16 日注入巨额偏离收益，Beta 会严重偏离 1.0。
		acc := sim.NewAccumulatorForBar(100, "cn_stock", "1d", 24*time.Hour, false)
		shanghai := period.MarketLocation("cn_stock")
		p := 10.0
		eq := 100.0
		for i := 0; i < 36; i++ {
			barEnd := time.Date(2026, 1, 1, 15, 0, 0, 0, shanghai).AddDate(0, 0, i)
			if i == 15 {
				// 基准缺日，但策略自身权益发生大波动；下日（i=16）基准跨 2 日、策略仅 1 日，不应匹配。
				eq *= 1.08
				acc.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: eq, EquityAfter: eq}, 0, sim.BarContext{})
				continue
			}
			if i > 0 {
				r := math.Sin(float64(i)*0.5) * 0.02
				if i == 16 {
					// 基准跨两天大幅暴跌 -30%，策略这一天仅微涨 +0.5%：若错误配对会把 Beta 显著拉偏。
					p *= 0.70
					eq *= 1.005
				} else {
					p *= 1 + r
					eq *= 1 + r
				}
			}
			acc.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: eq, EquityAfter: eq}, 1, sim.BarContext{
				ClosePrices: map[string]float64{"000001.XSHE|equity": p},
			})
		}
		got := acc.Finish()
		require.NotNil(t, got.ExPostBeta)
		require.Equal(t, "数据集全部标的等权（未复权）", got.ExPostBetaBenchmark)
		// 36 天共 35 个策略相邻日对；第 15 日与第 16 日两组因基准缺日跳过，剩余 33 个严格对齐日样本。
		require.Equal(t, 33, got.ExPostBetaSamples)
		require.InDelta(t, 1.0, *got.ExPostBeta, 1e-4)

		// 加密 BTC-USDT 缺日：第 15 日 BTC 缺价，第 15、16 日两条均不得跨日错配。
		cryptoAcc := sim.NewAccumulatorForBar(100, period.DefaultCalendar, "1d", 24*time.Hour, false)
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		btc := 50000.0
		eqC := 100.0
		for i := 0; i < 36; i++ {
			barEnd := base.AddDate(0, 0, i+1)
			if i == 15 {
				eqC *= 1.10
				cryptoAcc.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: eqC, EquityAfter: eqC}, 0, sim.BarContext{})
				continue
			}
			if i > 0 {
				r := math.Sin(float64(i)*0.5) * 0.025
				if i == 16 {
					btc *= 0.65
					eqC *= 1.01
				} else {
					btc *= 1 + r
					eqC *= 1 + r
				}
			}
			cryptoAcc.AddDetailed(barEnd, true, true, "", position.Outcome{EquityBefore: eqC, EquityAfter: eqC}, 1, sim.BarContext{
				ClosePrices: map[string]float64{"BTC-USDT|spot": btc},
			})
		}
		gotC := cryptoAcc.Finish()
		require.NotNil(t, gotC.ExPostBeta)
		require.Equal(t, 33, gotC.ExPostBetaSamples)
		require.InDelta(t, 1.0, *gotC.ExPostBeta, 1e-4)
	})
}

// pr1aRichClient 是带 quote_volume/amount、BTC-USDT 与可配置价格序列的测试客户端，用于端到端验证 PR 1a 全部指标。
type pr1aRichClient struct {
	marketType string
	calendar   string
	bar        string
	subjects   []string
	columns    []string
	valueFn    func(subject string, step int) map[string]float64
	origin     time.Time
	days       int
	stepDur    time.Duration
	timestamps []time.Time
}

func (c *pr1aRichClient) GetDataset(_ context.Context, _, datasetID string) (upstream.DatasetInfo, error) {
	info := upstream.DatasetInfo{
		DatasetID:   datasetID,
		Status:      "active",
		Frequency:   c.bar,
		Retention:   "forever",
		SubjectTags: []string{"tag_" + c.marketType},
	}
	if c.calendar != "" {
		info.Alignment = "session"
		info.Attributes = map[string]string{"calendar": c.calendar}
	}
	return info, nil
}

func (c *pr1aRichClient) GetView(context.Context, string, string) (upstream.ViewInfo, error) {
	cols := make([]upstream.ViewColumn, 0, len(c.columns))
	for _, name := range c.columns {
		attrs := map[string]string{}
		if name == "mom" {
			attrs = map[string]string{"column_kind": "output", "member_key": "mom", "factor_id": "mom", "member_kind": "fixed", "output_name": "mom"}
		}
		cols = append(cols, upstream.ViewColumn{Name: name, Attributes: attrs})
	}
	return upstream.ViewInfo{
		DatasetID:     "dataset_factor_pr1a",
		Frequency:     c.bar,
		Status:        "active",
		ActiveIndexID: "idx_pr1a",
		Generation:    "gen1",
		Columns:       cols,
	}, nil
}

func (c *pr1aRichClient) ViewGeneration(ctx context.Context, spaceID, datasetID string) (string, error) {
	view, err := c.GetView(ctx, spaceID, datasetID)
	return view.Generation, err
}

func (c *pr1aRichClient) ViewCoverage(context.Context, string, upstream.ViewInfo, bool) (upstream.Coverage, error) {
	if len(c.timestamps) > 0 {
		return upstream.Coverage{
			IndexedFrom: c.timestamps[0].Add(-24 * time.Hour),
			IndexedTo:   c.timestamps[len(c.timestamps)-1].Add(48 * time.Hour),
		}, nil
	}
	return upstream.Coverage{
		IndexedFrom: c.origin.Add(-24 * time.Hour),
		IndexedTo:   c.origin.Add(time.Duration(c.days+5) * c.stepDur),
	}, nil
}

func (c *pr1aRichClient) ListDatasetSubjects(context.Context, string, string) ([]frame.Subject, error) {
	out := make([]frame.Subject, 0, len(c.subjects))
	for _, s := range c.subjects {
		out = append(out, frame.Subject{SubjectID: s, Active: true})
	}
	return out, nil
}

func (c *pr1aRichClient) QueryRows(_ context.Context, _ string, query upstream.Query) ([]frame.Row, uint64, error) {
	var rows []frame.Row
	emit := func(step int, ts time.Time) {
		if ts.Before(query.Start) || !ts.Before(query.End) {
			return
		}
		for _, sub := range query.Subjects {
			vals := c.valueFn(sub.SubjectID, step)
			if len(vals) == 0 {
				continue
			}
			filtered := make(map[string]float64, len(query.Columns))
			for _, col := range query.Columns {
				if v, ok := vals[col]; ok {
					filtered[col] = v
				}
			}
			rows = append(rows, frame.Row{SubjectID: sub.SubjectID, DataTime: ts, Values: filtered})
		}
	}
	if len(c.timestamps) > 0 {
		for step, ts := range c.timestamps {
			emit(step, ts)
		}
		return rows, 1, nil
	}
	for step := 0; step < c.days+5; step++ {
		emit(step, c.origin.Add(time.Duration(step)*c.stepDur))
	}
	return rows, 1, nil
}

func (c *pr1aRichClient) ListTagMembers(context.Context, string, string) ([]upstream.TagMember, error) {
	return nil, nil
}

func (c *pr1aRichClient) GetTag(context.Context, string, string) (upstream.TagInfo, error) {
	return upstream.TagInfo{MarketType: c.marketType}, nil
}

func (c *pr1aRichClient) GetFactor(context.Context, string) (upstream.FactorInfo, error) {
	return upstream.FactorInfo{FactorID: "mom", DefinitionHash: "sha256:mom"}, nil
}

func TestPR1aEndToEndSwapLongShortBetaCapacityAndSplit(t *testing.T) {
	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	days := 40
	// BTC-USDT 作为基准，ALT1 走强（做多），ALT2 走弱（做空）；quote_volume 逐日递增便于精确核对 p10 容量。
	client := &pr1aRichClient{
		marketType: "swap",
		bar:        "1d",
		subjects:   []string{"BTC-USDT", "ALT1-USDT", "ALT2-USDT"},
		columns:    []string{"open", "close", "quote_volume", "funding_rate", "mom"},
		origin:     origin,
		days:       days,
		stepDur:    24 * time.Hour,
		valueFn: func(subject string, step int) map[string]float64 {
			btc := 50000 * math.Exp(0.015*math.Sin(float64(step)*0.45)+0.002*float64(step))
			// 给每期变化的成交额：ALT1 = 100_000*(step+1)，ALT2 = 50_000*(step+1)（瓶颈在 ALT2）
			switch subject {
			case "BTC-USDT":
				return map[string]float64{"open": btc, "close": btc, "quote_volume": 10_000_000, "funding_rate": 0.0001, "mom": 0}
			case "ALT1-USDT":
				p := 100 * (1 + 0.008*float64(step) + 0.01*math.Sin(float64(step)*0.5))
				return map[string]float64{"open": p, "close": p, "quote_volume": 100_000 * float64(step+1), "funding_rate": 0.0002, "mom": 10}
			default: // ALT2-USDT
				p := 100 * (1 - 0.005*float64(step) + 0.008*math.Cos(float64(step)*0.4))
				if p < 20 {
					p = 20
				}
				return map[string]float64{"open": p, "close": p, "quote_volume": 50_000 * float64(step+1), "funding_rate": 0.0003, "mom": -10}
			}
		},
	}

	dslText := `name: pr1a_swap_ls
market: {select: swap}
rules:
  - id: long_leg
    type: rank
    score: "mom"
    select: {top: 1}
    weight: 0.6
  - id: short_leg
    type: rank
    side: short
    score: "-mom"
    select: {top: 1}
    weight: 0.4
portfolio:
  leverage: 2
`
	repo := openStore(t)
	job := store.Replay{
		ReplayID:      "pr1a_swap_ls",
		DSLYaml:       dslText,
		DSLHash:       "h_pr1a",
		Calendar:      period.DefaultCalendar,
		Bar:           "1d",
		SpaceID:       "crypto",
		Tasks:         map[string]store.ReplayTask{"swap": {FactorTaskID: "ftask_pr1a", DatasetID: "dataset_factor_pr1a", ViewGeneration: "gen1"}},
		Input:         store.ReplayInputView,
		FillMode:      store.ReplayFillClose,
		StartTime:     origin,
		EndTime:       origin.AddDate(0, 0, days),
		SpotFeeBps:    5,
		SwapFeeBps:    4,
		SlippageBps:   2,
		FundingColumn: "funding_rate",
		Factors:       map[string]string{"mom": "sha256:mom|fixed"},
		CreatedAt:     origin,
	}
	require.NoError(t, repo.CreateReplay(context.Background(), job))
	claimed, ok, err := repo.ClaimNextReplay(context.Background(), origin)
	require.NoError(t, err)
	require.True(t, ok)

	(&Runner{Store: repo, Client: client, InitialEquity: 100}).Execute(context.Background(), claimed)
	done, err := repo.GetReplay(context.Background(), "pr1a_swap_ls")
	require.NoError(t, err)
	require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)

	var m sim.Metrics
	require.NoError(t, json.Unmarshal(done.MetricsJSON, &m))

	// 1. 分年/分季完整且连乘一致。
	require.Len(t, m.Yearly, 1)
	require.Equal(t, "2026", m.Yearly[0].Period)
	require.InDelta(t, m.TotalReturn, m.Yearly[0].TotalReturn, 1e-8)
	require.Len(t, m.Quarterly, 1)
	require.Equal(t, "2026-Q1", m.Quarterly[0].Period)
	require.NotNil(t, m.WorstYear)
	require.Nil(t, m.RecentTwoYears)

	// 2. 多空分腿归因恒等式 + 方向正确（多头赚价差、空头也赚价差且收正资金费）。
	require.NotNil(t, m.LegAttribution)
	require.Greater(t, m.LegAttribution.Long.PricePnL, 0.0)
	require.Greater(t, m.LegAttribution.Short.PricePnL, 0.0)
	require.Less(t, m.LegAttribution.Long.Funding, 0.0, "正资金费率下多头应为资金费净支出")
	require.Greater(t, m.LegAttribution.Short.Funding, 0.0, "正资金费率下空头应为资金费净收入")
	require.InDelta(t, m.FinalEquity-m.InitialEquity, m.LegAttribution.Long.NetPnL+m.LegAttribution.Short.NetPnL, 1e-6)
	require.InDelta(t, m.TotalFee, m.LegAttribution.Long.Fee+m.LegAttribution.Short.Fee, 1e-6)
	require.InDelta(t, m.TotalSlippage, m.LegAttribution.Long.Slippage+m.LegAttribution.Short.Slippage, 1e-6)
	require.InDelta(t, m.TotalFunding, m.LegAttribution.Long.Funding+m.LegAttribution.Short.Funding, 1e-6)
	require.InDelta(t, 0.6, m.LegAttribution.Long.AverageExposure, 0.02)
	require.InDelta(t, 0.4, m.LegAttribution.Short.AverageExposure, 0.02)

	// 3. 事后 Beta 对 BTC-USDT 已算出（40 天 = 39 个日收益对 >= 30）。
	require.NotNil(t, m.ExPostBeta)
	require.Equal(t, "BTC-USDT", m.ExPostBetaBenchmark)
	require.Equal(t, 39, m.ExPostBetaSamples)

	// 4. 低分位容量 p10：从前 40 根回放中独立按公式重算精确 p10，拦住 1%→10%、min→max、p10→p50 等变异。
	require.NotNil(t, m.CapacityP10)
	require.Equal(t, days, m.CapacitySamples, "40 根均有调仓且成交额齐全")
	// 第 0 根建仓：ALT1 权重 0.6 (amount=100000 → 1666.67)、ALT2 权重 0.4 (amount=50000 → 1250)，瓶颈 1250；
	// 后续各根因两标的走势分化仅做小幅漂移再平衡（|Δw| 约 0.002~0.006），容量高于 1250，p10 落在低端区间；
	// 在下方独立手算用例 TestPR1aCapacityExactZeroMissingPriorityAndPool 中精确断言全部公式变异。
	require.Greater(t, *m.CapacityP10, 1200.0)
	require.Less(t, *m.CapacityP10, 1_000_000.0)

	// 5. EvaluateSplit 在第 25 天切分：验证 (1+IS)*(1+OOS)-1 == TotalReturn 及一致性比值。
	bars, err := repo.ListAllReplayBarsBrief(context.Background(), "pr1a_swap_ls")
	require.NoError(t, err)
	require.Len(t, bars, days)

	splitAt := bars[24].BarEndTime
	splitEval, err := EvaluateSplit(done, bars, splitAt)
	require.NoError(t, err)
	require.Equal(t, 25, splitEval.InSample.Bars)
	require.Equal(t, 15, splitEval.OutOfSample.Bars)
	compounded := (1+splitEval.InSample.TotalReturn)*(1+splitEval.OutOfSample.TotalReturn) - 1
	require.InDelta(t, m.TotalReturn, compounded, 1e-7)
	require.NotNil(t, splitEval.InSample.SharpeRatio)
	require.NotNil(t, splitEval.OutOfSample.SharpeRatio)
	require.NotNil(t, splitEval.SharpeConsistency)
	require.NotNil(t, splitEval.DailySharpeConsistency)
	expectedRatio := *splitEval.OutOfSample.SharpeRatio / *splitEval.InSample.SharpeRatio
	require.InDelta(t, expectedRatio, *splitEval.SharpeConsistency, 1e-3)

	// 切分点落在首根之前或末根之后必须报错。
	_, err = EvaluateSplit(done, bars, bars[0].BarEndTime.Add(-time.Second))
	require.Error(t, err)
	_, err = EvaluateSplit(done, bars, bars[len(bars)-1].BarEndTime)
	require.Error(t, err)
}

func TestPR1aEvaluateSplitNextOpenAndNegativeISSharpe(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// IS 段持续下跌（负夏普），OOS 段反弹上涨，验证 IS 负夏普时一致性比值必须省略且 note 说明原因；
	// 同时验证 next_open 下换手分母按上一根 ok 状态计。
	bars := make([]store.ReplayBar, 20)
	eq := 1.0
	for i := range bars {
		r := -0.01 - float64(i%3)*0.002
		if i >= 10 {
			r = 0.015 + float64(i%2)*0.003
		}
		eq *= 1 + r
		bars[i] = store.ReplayBar{
			BarEndTime: base.AddDate(0, 0, i+1),
			Status:     "ok",
			Return:     r,
			Equity:     eq,
			Turnover:   0.2,
		}
	}
	// next_open 首根（i=0）不执行调仓，Turnover=0。
	bars[0].Turnover = 0
	job := store.Replay{
		ReplayID:    "split_neg_is",
		Calendar:    period.DefaultCalendar,
		Bar:         "1d",
		FillMode:    store.ReplayFillNextOpen,
		MetricsJSON: json.RawMessage(`{"initial_equity":1}`),
	}
	eval, err := EvaluateSplit(job, bars, bars[9].BarEndTime)
	require.NoError(t, err)
	require.NotNil(t, eval.InSample.SharpeRatio)
	require.Less(t, *eval.InSample.SharpeRatio, 0.0)
	require.Nil(t, eval.SharpeConsistency, "IS 夏普为负时不得输出一致性比值")
	require.Nil(t, eval.DailySharpeConsistency)
	require.Contains(t, eval.Note, "非正")
	// next_open 下 IS 有 10 根，其中第 0 根不执行、第 1..9 根共 9 根执行（每次换手 0.2），平均换手应为 0.2 而非 0.18。
	require.InDelta(t, 0.2, eval.InSample.AverageTurnover, 1e-8)
	require.InDelta(t, 0.2, eval.OutOfSample.AverageTurnover, 1e-8)

	// 顺手确认 perfmetrics.MinBetaSamples 常量暴露正确。
	require.Equal(t, 30, perfmetrics.MinBetaSamples)
}

func TestPR1aCapacityExactZeroMissingPriorityAndPool(t *testing.T) {
	t.Run("barCapacitySample_exact_zero_missing_and_dust", func(t *testing.T) {
		// 正常两标的：A |Δw|=0.5, amt=1e9 → 2e7；B |Δw|=0.5, amt=10000 → 200；必须取最小值 200（拦住 min→max 和 1%→10%）。
		capVal, ok := sim.BarCapacitySample(100, map[string]float64{"A|spot": 50, "B|spot": 50}, map[string]float64{"A|spot": 1e9, "B|spot": 10000})
		require.True(t, ok)
		require.InDelta(t, 200.0, capVal, 1e-12)

		// 任一调仓标的显式成交额为 0：当期容量必须为 0，不能跳过以免高估成 2e7。
		capZero, ok := sim.BarCapacitySample(100, map[string]float64{"A|spot": 50, "B|spot": 50}, map[string]float64{"A|spot": 1e9, "B|spot": 0})
		require.True(t, ok)
		require.Equal(t, 0.0, capZero)

		// 任一调仓标的缺失成交额（amounts 不含该键）：整期不出样本（返回 false），不按仅剩的大流动性标的估算。
		_, ok = sim.BarCapacitySample(100, map[string]float64{"A|spot": 50, "B|spot": 50}, map[string]float64{"A|spot": 1e9})
		require.False(t, ok)

		// 粉尘调仓（|Δw| <= 1e-6）被忽略，不因缺成交额破坏正常标的，也不产生虚假无穷大样本。
		capDust, ok := sim.BarCapacitySample(100, map[string]float64{"A|spot": 50, "DUST|spot": 5e-5}, map[string]float64{"A|spot": 10000})
		require.True(t, ok)
		require.InDelta(t, 200.0, capDust, 1e-12)
		_, ok = sim.BarCapacitySample(100, map[string]float64{"DUST|spot": 5e-5}, map[string]float64{"DUST|spot": 10000})
		require.False(t, ok)
	})

	t.Run("barAmounts_column_priority_and_zero_preserved", func(t *testing.T) {
		key := int64(1700000000)
		// 股票优先 amount、忽略 quote_volume；显式 amount=0 保留为 0 不回退 quote_volume。
		eqMarket := sim.Market{Market: "equity"}
		eqSeg := map[string]sim.MarketSegment{
			"equity": {Rows: frame.RangeRows{Bars: map[int64]map[string]frame.Row{
				key: {
					"000001.XSHE": {Values: map[string]float64{"amount": 5000, "quote_volume": 999999}},
					"000002.XSHE": {Values: map[string]float64{"amount": 0, "quote_volume": 888888}},
					"000003.XSHE": {Values: map[string]float64{"quote_volume": 7000}},
				},
			}}},
		}
		eqAmts := sim.BarAmounts([]sim.Market{eqMarket}, eqSeg, key)
		require.Equal(t, 5000.0, eqAmts["000001.XSHE|equity"])
		amtZero, hasZero := eqAmts["000002.XSHE|equity"]
		require.True(t, hasZero, "显式 0 成交额必须保留")
		require.Equal(t, 0.0, amtZero)
		require.Equal(t, 7000.0, eqAmts["000003.XSHE|equity"])

		// 加密优先 quote_volume、忽略 amount；显式 quote_volume=0 保留为 0 不回退 amount；多序列歧义（Ambiguous）必须跳过。
		swMarket := sim.Market{Market: "swap"}
		swSeg := map[string]sim.MarketSegment{
			"swap": {Rows: frame.RangeRows{
				Bars: map[int64]map[string]frame.Row{
					key: {
						"BTC-USDT":  {Values: map[string]float64{"quote_volume": 12000, "amount": 999999}},
						"ALT-USDT":  {Values: map[string]float64{"quote_volume": 0, "amount": 888888}},
						"AMBG-USDT": {Values: map[string]float64{"quote_volume": 50000}},
					},
				},
				Ambiguous: map[int64]map[string]string{
					key: {"AMBG-USDT": "duplicate"},
				},
			}},
		}
		swAmts := sim.BarAmounts([]sim.Market{swMarket}, swSeg, key)
		require.Equal(t, 12000.0, swAmts["BTC-USDT|swap"])
		swZero, hasSwZero := swAmts["ALT-USDT|swap"]
		require.True(t, hasSwZero)
		require.Equal(t, 0.0, swZero)
		_, hasAmbiguous := swAmts["AMBG-USDT|swap"]
		require.False(t, hasAmbiguous, "多序列歧义标的不得写入 sim.BarAmounts")
	})

	t.Run("exact_p10_and_liquidation_excluded", func(t *testing.T) {
		// 10 个调仓期，每期容量分别为 100, 200, ..., 1000 → 精确 p10 = 100 + 0.9*(200-100) = 190（拦住 p10→p50 等变异）。
		// 再加 1 期缺价清算（Traded > 0 但 TradedByKey 为空），不得计入 CapacitySamples。
		acc := sim.NewAccumulatorForBar(100, period.DefaultCalendar, "1d", 24*time.Hour, false)
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for i := 1; i <= 10; i++ {
			barEnd := base.AddDate(0, 0, i)
			// |Δw| = 0.5 (traded=50, equityBefore=100)，令 amt = 5000 * i → 0.01 * amt / 0.5 = 100 * i。
			out := position.Outcome{
				EquityBefore: 100,
				EquityAfter:  100,
				Traded:       50,
				TradedByKey:  map[string]float64{"A|spot": 50, "B|spot": 50},
			}
			ctx := sim.BarContext{Amounts: map[string]float64{"A|spot": float64(5000 * i), "B|spot": 1e9}}
			acc.AddDetailed(barEnd, true, true, "", out, 2, ctx)
		}
		// 第 11 期：缺价清算（TradedByKey 为 nil），不得改变样本数与 p10。
		acc.AddDetailed(base.AddDate(0, 0, 11), true, true, "", position.Outcome{
			EquityBefore: 100,
			EquityAfter:  99.9,
			Traded:       50,
			Liquidated:   []string{"C|spot"},
		}, 1, sim.BarContext{Amounts: map[string]float64{"C|spot": 100}})

		got := acc.Finish()
		require.Equal(t, 10, got.CapacitySamples)
		require.NotNil(t, got.CapacityP10)
		require.InDelta(t, 190.0, *got.CapacityP10, 1e-9)
	})

	t.Run("next_open_reversal_and_pool_replay_with_amount", func(t *testing.T) {
		origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		// 5 天 next_open 永续反手（无手续费/滑点便于精确手算每期 |Δw| 与容量）。
		// Day 0 信号做多 ALT1 (w=0.5)，Day 1 开盘执行（|Δw|=0.5, amt=10000 → cap=200）；
		// Day 1 信号转空 ALT1 (w=-0.5)，Day 2 开盘反手执行（|Δw|=1.0, amt=20000 → cap=200）；
		// Day 2 信号平仓 (w=0)，Day 3 开盘执行（|Δw|=0.5, amt=30000 → cap=600）；
		// 3 个样本 [200, 200, 600] → p10 = 200.0。
		client := &pr1aRichClient{
			marketType: "swap",
			bar:        "1d",
			subjects:   []string{"ALT1-USDT", "ALT2-USDT"},
			columns:    []string{"open", "close", "quote_volume", "mom"},
			origin:     origin,
			days:       5,
			stepDur:    24 * time.Hour,
			valueFn: func(subject string, step int) map[string]float64 {
				mom := 0.0
				if subject == "ALT1-USDT" {
					switch step {
					case 0:
						mom = 10 // 开多
					case 1:
						mom = -10 // 反手开空
					default:
						mom = 0 // 观望平仓
					}
				}
				return map[string]float64{
					"open":         100,
					"close":        100,
					"quote_volume": float64(step) * 10000,
					"mom":          mom,
				}
			},
		}
		dslText := `name: next_open_cap
market: {select: swap}
rules:
  - id: long_r
    type: rank
    filter: "mom > 0"
    score: "mom"
    select: {top: 1}
    weight: 0.5
  - id: short_r
    type: rank
    side: short
    filter: "mom < 0"
    score: "-mom"
    select: {top: 1}
    weight: 0.5
portfolio:
  leverage: 2
`
		repo := openStore(t)
		job := store.Replay{
			ReplayID:  "next_open_cap",
			DSLYaml:   dslText,
			DSLHash:   "h_cap",
			Calendar:  period.DefaultCalendar,
			Bar:       "1d",
			SpaceID:   "crypto",
			Tasks:     map[string]store.ReplayTask{"swap": {FactorTaskID: "ftask_pr1a", DatasetID: "dataset_factor_pr1a", ViewGeneration: "gen1"}},
			Input:     store.ReplayInputView,
			FillMode:  store.ReplayFillNextOpen,
			StartTime: origin,
			EndTime:   origin.AddDate(0, 0, 5),
			Factors:   map[string]string{"mom": "sha256:mom|fixed"},
			CreatedAt: origin,
		}
		require.NoError(t, repo.CreateReplay(context.Background(), job))
		claimed, ok, err := repo.ClaimNextReplay(context.Background(), origin)
		require.NoError(t, err)
		require.True(t, ok)
		(&Runner{Store: repo, Client: client, InitialEquity: 100}).Execute(context.Background(), claimed)
		done, err := repo.GetReplay(context.Background(), "next_open_cap")
		require.NoError(t, err)
		require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)
		var m sim.Metrics
		require.NoError(t, json.Unmarshal(done.MetricsJSON, &m))
		require.Equal(t, 3, m.CapacitySamples)
		require.NotNil(t, m.CapacityP10)
		require.InDelta(t, 200.0, *m.CapacityP10, 1e-6)
	})
}

func TestPR1aLeapDayRecentTwoYearsAndSplitBankruptcyAndCNStock(t *testing.T) {
	// 1. 闰日收尾（2024-02-29）：近 2 年应从 2022-03-01 起至 2024-02-29 共 731 天（覆盖完整两年含闰日）。
	acc := sim.NewAccumulatorForBar(100, period.DefaultCalendar, "1d", 24*time.Hour, false)
	start := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC) // 最后一根 barEnd = 2024-03-01 00:00Z → dayKey = 2024-02-29
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		acc.AddDetailed(day.Add(24*time.Hour), true, true, "", position.Outcome{EquityBefore: 100, EquityAfter: 100}, 0, sim.BarContext{})
	}
	got := acc.Finish()
	require.NotNil(t, got.RecentTwoYears)
	require.Equal(t, "2022-03-01~2024-02-29", got.RecentTwoYears.Period)
	require.Equal(t, 731, got.RecentTwoYears.Bars)

	// 2. EvaluateSplit：IS 爆仓冻结 OOS；OOS 爆仓省略 OOS 风险指标且不吞并 IS 负夏普提示。
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	barsISBankrupt := make([]store.ReplayBar, 14)
	for i := range barsISBankrupt {
		eq := 1.0 - float64(i)*0.15
		if i >= 7 {
			eq = -0.05
		}
		barsISBankrupt[i] = store.ReplayBar{BarEndTime: base.AddDate(0, 0, i+1), Status: "ok", Equity: eq, Turnover: 0.1}
	}
	jobB := store.Replay{
		ReplayID:    "split_is_bankrupt",
		Calendar:    period.DefaultCalendar,
		Bar:         "1d",
		MetricsJSON: json.RawMessage(`{"initial_equity":1,"bankrupt_at":"2026-01-08T00:00:00Z"}`),
	}
	evalIS, err := EvaluateSplit(jobB, barsISBankrupt, barsISBankrupt[7].BarEndTime)
	require.NoError(t, err)
	require.Nil(t, evalIS.InSample.SharpeRatio)
	require.Nil(t, evalIS.OutOfSample.SharpeRatio)
	require.Zero(t, evalIS.OutOfSample.TotalReturn)
	require.Contains(t, evalIS.Note, "样本内已发生爆仓")

	barsOOSBankrupt := make([]store.ReplayBar, 16)
	eq := 1.0
	for i := range barsOOSBankrupt {
		if i < 8 {
			eq *= 0.99 - float64(i%2)*0.005 // IS 负夏普
		} else if i < 12 {
			eq *= 0.7
		} else {
			eq = -0.02
		}
		barsOOSBankrupt[i] = store.ReplayBar{BarEndTime: base.AddDate(0, 0, i+1), Status: "ok", Equity: eq, Turnover: 0.1}
	}
	jobOOSB := store.Replay{
		ReplayID:    "split_oos_bankrupt",
		Calendar:    period.DefaultCalendar,
		Bar:         "1d",
		MetricsJSON: json.RawMessage(`{"initial_equity":1,"bankrupt_at":"2026-01-13T00:00:00Z"}`),
	}
	evalOOS, err := EvaluateSplit(jobOOSB, barsOOSBankrupt, barsOOSBankrupt[7].BarEndTime)
	require.NoError(t, err)
	require.NotNil(t, evalOOS.InSample.SharpeRatio)
	require.Nil(t, evalOOS.OutOfSample.SharpeRatio)
	require.Nil(t, evalOOS.SharpeConsistency)
	require.Contains(t, evalOOS.Note, "样本外发生爆仓")
	require.Contains(t, evalOOS.Note, "样本内逐期夏普非正")

	// 3. EvaluateSplit：A 股日线（cn_stock, 244 天/年, 5 根即满足一周门槛）。
	shanghai := period.MarketLocation("cn_stock")
	cnBars := make([]store.ReplayBar, 12)
	cnEq := 1.0
	for i := range cnBars {
		cnEq *= 1 + 0.01 + float64(i%3)*0.002
		cnBars[i] = store.ReplayBar{
			BarEndTime: time.Date(2026, 1, 5, 15, 0, 0, 0, shanghai).AddDate(0, 0, i),
			Status:     "ok",
			Equity:     cnEq,
			Turnover:   0.2,
		}
	}
	cnEval, err := EvaluateSplit(store.Replay{
		ReplayID:    "split_cn",
		Calendar:    "cn_stock",
		Bar:         "1d",
		MetricsJSON: json.RawMessage(`{"initial_equity":1}`),
	}, cnBars, cnBars[5].BarEndTime)
	require.NoError(t, err)
	require.Equal(t, 6, cnEval.InSample.Bars)
	require.Equal(t, 6, cnEval.OutOfSample.Bars)
	require.NotNil(t, cnEval.InSample.DailySharpeRatio)
	require.NotNil(t, cnEval.OutOfSample.DailySharpeRatio)
	require.NotNil(t, cnEval.DailySharpeConsistency)
}

func TestPR1aPoolReplayCapacityAndSharedReads(t *testing.T) {
	// 验证策略池回放在存在 quote_volume 列时，多成员通过 sharedReads 共享查询且正确汇总容量与多空归因。
	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	baseClient := &pr1aRichClient{
		marketType: "swap",
		bar:        "1d",
		subjects:   []string{"BTC-USDT", "ALT1-USDT", "ALT2-USDT"},
		columns:    []string{"open", "close", "quote_volume", "mom"},
		origin:     origin,
		days:       10,
		stepDur:    24 * time.Hour,
		valueFn: func(subject string, step int) map[string]float64 {
			switch subject {
			case "BTC-USDT":
				return map[string]float64{"open": 50000, "close": 50000, "quote_volume": 1e8, "mom": 0}
			case "ALT1-USDT":
				return map[string]float64{"open": 100 + float64(step), "close": 100 + float64(step), "quote_volume": 10000 * float64(step+1), "mom": 10}
			default:
				return map[string]float64{"open": 100 - float64(step)*0.5, "close": 100 - float64(step)*0.5, "quote_volume": 20000 * float64(step+1), "mom": -10}
			}
		},
	}
	counting := &countingQueryClient{Client: baseClient}

	memberADSL := `name: m_a
bar: 1d
market: {select: swap}
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 1}
    weight: {total: 0.6}
portfolio:
  leverage: 2
`
	memberBDSL := `name: m_b
bar: 1d
market: {select: swap}
rules:
  - id: r
    type: rank
    side: short
    score: "-mom"
    select: {top: 1}
    weight: {total: 0.4}
portfolio:
  leverage: 2
`
	poolDSL := `name: pr1a_pool
bar: 1d
strategy_pool:
  members:
    - {id: a, strategy: m_a}
    - {id: b, strategy: m_b}
  allocation:
    method: fixed
    ratios: {a: 0.5, b: 0.5}
portfolio:
  leverage: 2
`
	poolStrategy, err := dsl.Parse([]byte(poolDSL))
	require.NoError(t, err)
	memberAStrategy, err := dsl.Parse([]byte(memberADSL))
	require.NoError(t, err)
	memberBStrategy, err := dsl.Parse([]byte(memberBDSL))
	require.NoError(t, err)
	pooled, err := input.ResolvePool(context.Background(), baseClient, "crypto", []string{"ftask_pr1a"}, poolStrategy, []input.PoolMemberDef{
		{ID: "a", StrategyID: "m_a", DSLYaml: memberADSL, DSLHash: dsl.Hash([]byte(memberADSL)), Strategy: memberAStrategy},
		{ID: "b", StrategyID: "m_b", DSLYaml: memberBDSL, DSLHash: dsl.Hash([]byte(memberBDSL)), Strategy: memberBStrategy},
	})
	require.NoError(t, err)
	membersJSON, err := pooled.MembersJSON()
	require.NoError(t, err)

	repo := openStore(t)
	job := store.Replay{
		ReplayID:    "pr1a_pool",
		DSLYaml:     poolDSL,
		DSLHash:     dsl.Hash([]byte(poolDSL)),
		Calendar:    pooled.Resolved.Calendar,
		Bar:         pooled.Resolved.Bar,
		SpaceID:     "crypto",
		Tasks:       map[string]store.ReplayTask{"swap": {FactorTaskID: "ftask_pr1a", DatasetID: "dataset_factor_pr1a", ViewGeneration: "gen1"}},
		Input:       store.ReplayInputView,
		FillMode:    store.ReplayFillClose,
		StartTime:   origin,
		EndTime:     origin.AddDate(0, 0, 10),
		MembersJSON: membersJSON,
		Factors:     pooled.Resolved.Factors,
		CreatedAt:   origin,
	}
	require.NoError(t, repo.CreateReplay(context.Background(), job))
	claimed, ok, err := repo.ClaimNextReplay(context.Background(), origin)
	require.NoError(t, err)
	require.True(t, ok)

	(&Runner{Store: repo, Client: counting, InitialEquity: 100}).Execute(context.Background(), claimed)
	done, err := repo.GetReplay(context.Background(), "pr1a_pool")
	require.NoError(t, err)
	require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)

	// 10 根落在单段（chunk=50）内，两个成员必须共享一次 QueryRows（而非 2 次）。
	require.Equal(t, 1, counting.queryCalls, "策略池成员必须通过 sharedReads 共享带 quote_volume 列的查询")

	var m sim.Metrics
	require.NoError(t, json.Unmarshal(done.MetricsJSON, &m))
	require.NotNil(t, m.CapacityP10)
	require.Greater(t, m.CapacitySamples, 0)
	require.NotNil(t, m.LegAttribution)
	require.InDelta(t, m.FinalEquity-m.InitialEquity, m.LegAttribution.Long.NetPnL+m.LegAttribution.Short.NetPnL, 1e-6)
}

type countingQueryClient struct {
	upstream.Client
	queryCalls int
}

func (c *countingQueryClient) QueryRows(ctx context.Context, spaceID string, query upstream.Query) ([]frame.Row, uint64, error) {
	c.queryCalls++
	return c.Client.QueryRows(ctx, spaceID, query)
}

func TestPR1aComputeModeHasAmountAndExplicitReference(t *testing.T) {
	// compute 模式下：策略显式引用 quote_volume 时启用容量估算并产出 capacity_p10；未引用时不强制拉取成交额列并省略容量。
	runCase := func(t *testing.T, id, dslText string) sim.Metrics {
		t.Helper()
		repo := openStore(t)
		client := &pr1aRichClient{
			marketType: "spot",
			bar:        "1h",
			subjects:   []string{"A", "B", "C"},
			columns:    []string{"close", "mom", "quote_volume"},
			origin:     origin,
			days:       24,
			stepDur:    time.Hour,
			valueFn: func(_ string, _ int) map[string]float64 {
				return map[string]float64{"close": 100, "mom": 1, "quote_volume": 50000}
			},
		}
		engine := &fakeEngine{
			tuned: func(sub string, hour int, _ float64) map[string]float64 {
				px := 100.0 + float64(hour)
				mom := 1.0
				qv := 50000.0
				if sub == "A" {
					mom = 10.0
					qv = 20000.0
				}
				return map[string]float64{"close": px, "mom": mom, "quote_volume": qv}
			},
		}
		job := startComputeReplay(t, repo, client, id, dslText, 6)
		(&Runner{Store: repo, Client: client, Engine: engine, InitialEquity: 100}).Execute(context.Background(), job)
		done, err := repo.GetReplay(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)
		var m sim.Metrics
		require.NoError(t, json.Unmarshal(done.MetricsJSON, &m))
		return m
	}

	withRef := runCase(t, "cmp_with_qv", `name: cmp_with_qv
rules:
  - id: r
    type: rank
    filter: "quote_volume > 0"
    score: "mom"
    select: {top: 1}
    weight: {total: 1}
`)
	require.NotNil(t, withRef.CapacityP10, "compute 模式显式引用 quote_volume 时应计算 capacity_p10")
	require.Greater(t, withRef.CapacitySamples, 0)
	require.Contains(t, strings.Join(withRef.Limitations, "\n"), "低分位容量仅在策略显式引用成交额列时给出")

	withoutRef := runCase(t, "cmp_no_qv", `name: cmp_no_qv
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 1}
    weight: {total: 1}
`)
	require.Nil(t, withoutRef.CapacityP10, "compute 模式未引用成交额列时应省略 capacity_p10")
	require.Zero(t, withoutRef.CapacitySamples)
}

func TestPR1aStockRunnerHasAdjFactorBetaAndLimitations(t *testing.T) {
	// 端到端 Runner 股票单策略（含/不含 adj_factor）与策略池（含 adj_factor）：
	// 锁定 runner.go / pool.go 的 hasAdjFactor 传参、ex_post_beta_benchmark 与 attributionLimitation 文案。
	shanghai := period.MarketLocation("cn_stock")
	start := time.Date(2026, 1, 5, 0, 0, 0, 0, shanghai)
	end := time.Date(2026, 3, 25, 0, 0, 0, 0, shanghai)
	periodBars, err := period.ReplayBars("cn_stock", "1d", start, end, 200)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(periodBars), 35)
	timestamps := make([]time.Time, len(periodBars))
	for i, b := range periodBars {
		timestamps[i] = b.StorageStart
	}

	makeClient := func(withAdj bool) *pr1aRichClient {
		cols := []string{"open", "close", "amount", "mom"}
		if withAdj {
			cols = append(cols, "adj_factor")
		}
		return &pr1aRichClient{
			marketType: "equity",
			calendar:   "cn_stock",
			bar:        "1d",
			subjects:   []string{"000001.XSHE", "600000.XSHG"},
			columns:    cols,
			timestamps: timestamps,
			valueFn: func(subject string, step int) map[string]float64 {
				// 给出非零波动的价格序列，并在第 15 日给 000001 安排 10 送 10 除权。
				p := 20.0 * math.Exp(0.015*math.Sin(float64(step)*0.4)+0.002*float64(step))
				adj := 1.0
				mom := 10.0
				if subject == "600000.XSHG" {
					p = 40.0 * math.Exp(0.012*math.Cos(float64(step)*0.5)+0.001*float64(step))
					mom = 1.0
				} else if withAdj && step >= 15 {
					p *= 0.5
					adj = 2.0
				}
				vals := map[string]float64{"open": p, "close": p, "amount": 500000, "mom": mom}
				if withAdj {
					vals["adj_factor"] = adj
				}
				return vals
			},
		}
	}

	singleDSL := `name: cn_single
bar: 1d
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 1}
    weight: {total: 1}
`
	runSingle := func(t *testing.T, id string, withAdj bool) sim.Metrics {
		t.Helper()
		repo := openStore(t)
		job := store.Replay{
			ReplayID:  id,
			DSLYaml:   singleDSL,
			DSLHash:   dsl.Hash([]byte(singleDSL)),
			Calendar:  "cn_stock",
			Bar:       "1d",
			SpaceID:   "cn",
			Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_pr1a", DatasetID: "dataset_factor_pr1a", ViewGeneration: "gen1"}},
			Input:     store.ReplayInputView,
			FillMode:  store.ReplayFillClose,
			StartTime: start,
			EndTime:   end,
			Factors:   map[string]string{"mom": "sha256:mom|fixed"},
			CreatedAt: start,
		}
		require.NoError(t, repo.CreateReplay(context.Background(), job))
		claimed, ok, err := repo.ClaimNextReplay(context.Background(), start)
		require.NoError(t, err)
		require.True(t, ok)
		(&Runner{Store: repo, Client: makeClient(withAdj), InitialEquity: 100}).Execute(context.Background(), claimed)
		done, err := repo.GetReplay(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)
		var m sim.Metrics
		require.NoError(t, json.Unmarshal(done.MetricsJSON, &m))
		return m
	}

	mAdj := runSingle(t, "cn_with_adj", true)
	require.NotNil(t, mAdj.ExPostBeta)
	require.Equal(t, "数据集全部标的等权（复权）", mAdj.ExPostBetaBenchmark)
	require.Contains(t, strings.Join(mAdj.Limitations, "\n"), "股票对数据集全部标的复权等权")
	require.NotContains(t, strings.Join(mAdj.Limitations, "\n"), "股票对数据集全部标的未复权等权")

	mRaw := runSingle(t, "cn_without_adj", false)
	require.NotNil(t, mRaw.ExPostBeta)
	require.Equal(t, "数据集全部标的等权（未复权）", mRaw.ExPostBetaBenchmark)
	require.Contains(t, strings.Join(mRaw.Limitations, "\n"), "股票对数据集全部标的未复权等权")
	require.NotContains(t, strings.Join(mRaw.Limitations, "\n"), "股票对数据集全部标的复权等权")

	// 策略池路径同样校验 hasAdjFactor 透传至复权等权 Beta 基准与局限说明。
	poolClient := makeClient(true)
	poolDSL := `name: cn_pool_adj
bar: 1d
strategy_pool:
  members:
    - {id: a, strategy: cn_single}
  allocation:
    method: fixed
    ratios: {a: 1}
`
	poolStrategy, err := dsl.Parse([]byte(poolDSL))
	require.NoError(t, err)
	memberStrategy, err := dsl.Parse([]byte(singleDSL))
	require.NoError(t, err)
	pooled, err := input.ResolvePool(context.Background(), poolClient, "cn", []string{"ftask_pr1a"}, poolStrategy, []input.PoolMemberDef{
		{ID: "a", StrategyID: "cn_single", DSLYaml: singleDSL, DSLHash: dsl.Hash([]byte(singleDSL)), Strategy: memberStrategy},
	})
	require.NoError(t, err)
	membersJSON, err := pooled.MembersJSON()
	require.NoError(t, err)
	repo := openStore(t)
	poolJob := store.Replay{
		ReplayID:    "cn_pool_adj",
		DSLYaml:     poolDSL,
		DSLHash:     dsl.Hash([]byte(poolDSL)),
		Calendar:    "cn_stock",
		Bar:         "1d",
		SpaceID:     "cn",
		Tasks:       map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_pr1a", DatasetID: "dataset_factor_pr1a", ViewGeneration: "gen1"}},
		Input:       store.ReplayInputView,
		FillMode:    store.ReplayFillClose,
		StartTime:   start,
		EndTime:     end,
		MembersJSON: membersJSON,
		Factors:     pooled.Resolved.Factors,
		CreatedAt:   start,
	}
	require.NoError(t, repo.CreateReplay(context.Background(), poolJob))
	claimed, ok, err := repo.ClaimNextReplay(context.Background(), start)
	require.NoError(t, err)
	require.True(t, ok)
	(&Runner{Store: repo, Client: poolClient, InitialEquity: 100}).Execute(context.Background(), claimed)
	done, err := repo.GetReplay(context.Background(), "cn_pool_adj")
	require.NoError(t, err)
	require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)
	var mPool sim.Metrics
	require.NoError(t, json.Unmarshal(done.MetricsJSON, &mPool))
	require.NotNil(t, mPool.ExPostBeta)
	require.Equal(t, "数据集全部标的等权（复权）", mPool.ExPostBetaBenchmark)
	require.Contains(t, strings.Join(mPool.Limitations, "\n"), "股票对数据集全部标的复权等权")
}
