package replay

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/sim"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/perfmetrics"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

func makeCompareDailyBars(start time.Time, dailyRets []float64) []store.ReplayBar {
	bars := make([]store.ReplayBar, len(dailyRets)+1)
	eq := 100.0
	bars[0] = store.ReplayBar{BarEndTime: start, Status: "ok", Equity: eq}
	for i, r := range dailyRets {
		eq *= 1 + r
		bars[i+1] = store.ReplayBar{BarEndTime: start.AddDate(0, 0, i+1), Status: "ok", Equity: eq}
	}
	return bars
}

func TestCompareReplaysMixedFrequencyAlignmentCorrelationMarginalAndValidation(t *testing.T) {
	// 构造 70 天对齐日收益：
	// - r_1h：加密 1h 频率（每天 24 根），先比 1d 多跑 5 天历史；
	// - r_1d：加密 1d 频率，与 r_1h 在共同 70 天上高正相关（同涨同跌）；
	// - r_neg：加密 1d 频率，与 r_1h 负相关且正期望（用于验证加入后的边际贡献改善）；
	// - r_bench：全池基准，用于验证超额收益与信息比率 IR。
	baseStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	days := 70
	retsA := make([]float64, days)
	retsB := make([]float64, days)
	retsNeg := make([]float64, days)
	retsBench := make([]float64, days)
	for i := 0; i < days; i++ {
		w := math.Sin(float64(i+1)*0.35) * 0.02
		if i%3 == 0 {
			w = -math.Abs(w) - 0.005 // 确保下跌日超过 20 天
		}
		retsBench[i] = w
		retsA[i] = w + 0.0015 + 0.002*math.Cos(float64(i+1)*0.7)
		retsB[i] = 0.8*retsA[i] + 0.0005
		retsNeg[i] = 0.002 - 0.6*retsA[i]
	}

	// r_1h 多 5 天前置区间，加上第 0 天锚点（2026-01-01），然后是 70 天收益日（2026-01-02 .. 2026-03-12）。
	bars1h := make([]store.ReplayBar, 0, (days+6)*24)
	eq1h := 100.0
	preStart := baseStart.AddDate(0, 0, -5)
	for d := 0; d < 6; d++ {
		dayEndEq := eq1h * 1.001
		for h := 0; h < 24; h++ {
			stepEq := eq1h + (dayEndEq-eq1h)*float64(h+1)/24.0
			bars1h = append(bars1h, store.ReplayBar{
				BarEndTime: preStart.Add(time.Duration(d*24+h+1) * time.Hour),
				Status:     "ok",
				Equity:     stepEq,
			})
		}
		eq1h = dayEndEq
	}
	for d := 0; d < days; d++ {
		dayEndEq := eq1h * (1 + retsA[d])
		for h := 0; h < 24; h++ {
			stepEq := eq1h + (dayEndEq-eq1h)*float64(h+1)/24.0
			bars1h = append(bars1h, store.ReplayBar{
				BarEndTime: baseStart.AddDate(0, 0, d+1).Add(time.Duration(h+1) * time.Hour),
				Status:     "ok",
				Equity:     stepEq,
			})
		}
		eq1h = dayEndEq
	}

	// 注意：baseStart 的 24 根 1h barEnd 落在 baseStart+1h .. baseStart+24h，对应 dayKey = 2026-01-01，
	// 1d 回放的第 0 根锚点 barEnd = 2026-01-02 00:00Z（对应 dayKey = 2026-01-01）。
	anchorBarEnd := baseStart.Add(24 * time.Hour)
	bars1dB := makeCompareDailyBars(anchorBarEnd, retsB)
	bars1dNeg := makeCompareDailyBars(anchorBarEnd, retsNeg)
	barsBench := makeCompareDailyBars(anchorBarEnd, retsBench)

	res, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "r_1h", Calendar: period.DefaultCalendar, Bar: "1h"}, Bars: bars1h},
			{Replay: store.Replay{ReplayID: "r_1d", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: bars1dB},
			{Replay: store.Replay{ReplayID: "r_neg", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: bars1dNeg},
			{Replay: store.Replay{ReplayID: "r_bench", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: barsBench},
		},
		BenchmarkID:     "r_bench",
		BaseWeights:     map[string]float64{"r_1h": 1, "r_1d": 1},
		CandidateID:     "r_neg",
		CandidateWeight: 0.25,
	})
	require.NoError(t, err)
	require.Equal(t, period.DefaultCalendar, res.Calendar)
	require.Equal(t, 365, res.AnnualizationDays)
	require.Equal(t, days, res.OverlapDays)
	require.Len(t, res.CurveTimes, days+1)
	require.Len(t, res.Items, 4)

	// 每条归零曲线首项严格为 0，末项等于共同区间累计收益。
	for _, item := range res.Items {
		require.Len(t, item.CumulativeReturns, days+1)
		require.Zero(t, item.CumulativeReturns[0])
		require.InDelta(t, item.TotalReturn, item.CumulativeReturns[days], 1e-8)
		require.NotNil(t, item.DailySharpeRatio)
		require.NotNil(t, item.ExcessTotalReturn)
	}
	// 基准相对自身超额收益为 0 且 IR 为 nil；r_1h 对基准正 Alpha 有正 IR。
	require.Zero(t, *res.Items[3].ExcessTotalReturn)
	require.Nil(t, res.Items[3].InformationRatio)
	require.NotNil(t, res.Items[0].InformationRatio)
	require.Greater(t, *res.Items[0].InformationRatio, 0.0)

	// 全样本相关矩阵充足（70 >= 60）：对角线严格 1.0，r_1h 与 r_1d 强正相关（1.0），与 r_neg 强负相关（-1.0）。
	require.False(t, res.FullCorrelation.InsufficientSample)
	require.Equal(t, days, res.FullCorrelation.Samples)
	require.Equal(t, perfmetrics.MinCorrelationDays, res.FullCorrelation.MinSamples)
	for i := 0; i < 4; i++ {
		require.NotNil(t, res.FullCorrelation.Rows[i].Values[i])
		require.Equal(t, 1.0, *res.FullCorrelation.Rows[i].Values[i])
	}
	require.InDelta(t, 1.0, *res.FullCorrelation.Rows[0].Values[1], 1e-4)
	require.InDelta(t, -1.0, *res.FullCorrelation.Rows[0].Values[2], 1e-4)
	require.False(t, res.DownsideCorrelation.InsufficientSample)
	require.GreaterOrEqual(t, res.DownsideCorrelation.Samples, perfmetrics.MinDownsideCorrelationDays)

	// 边际贡献：r_neg 加入 [r_1h, r_1d] 后显著降低年化波动并提升日频夏普。
	require.NotNil(t, res.Marginal)
	require.InDelta(t, 0.5, res.Marginal.NormalizedBaseWeights["r_1h"], 1e-8)
	require.InDelta(t, 0.5, res.Marginal.NormalizedBaseWeights["r_1d"], 1e-8)
	require.NotNil(t, res.Marginal.DeltaAnnualizedVolatility)
	require.Less(t, *res.Marginal.DeltaAnnualizedVolatility, 0.0)
	require.NotNil(t, res.Marginal.DeltaDailySharpeRatio)
	require.Greater(t, *res.Marginal.DeltaDailySharpeRatio, 0.0)
	require.NotNil(t, res.Marginal.CandidateBaseCorrelation)
	require.InDelta(t, -1.0, *res.Marginal.CandidateBaseCorrelation, 1e-4)
	require.Contains(t, res.Marginal.Note, "完整策略池回放验证")
}

func TestCompareReplaysShortOverlapInsufficientSampleAndValidationErrors(t *testing.T) {
	anchor := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)

	// 1. 共同区间 30 天（>= 10 但 < 60）：正常返回指标，但 full_correlation 必须标记 insufficient_sample=true。
	r30 := make([]float64, 30)
	for i := range r30 {
		r30[i] = 0.005 * math.Sin(float64(i+1))
	}
	res30, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "a", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
			{Replay: store.Replay{ReplayID: "b", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 30, res30.OverlapDays)
	require.True(t, res30.FullCorrelation.InsufficientSample)
	require.Contains(t, res30.Note, "低于 60 天门槛")

	// 2. 共同区间仅 8 天（< 10 天）：直接报错不硬算。
	r8 := r30[:8]
	_, err = CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "a", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r8)},
			{Replay: store.Replay{ReplayID: "b", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r8)},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "至少需要 10 天")

	// 3. 无重叠区间：返回明确中文提示。
	_, err = CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "a", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
			{Replay: store.Replay{ReplayID: "b", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor.AddDate(1, 0, 0), r30)},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "没有可对齐的共同交易日区间")

	// 4. 粗周期 1w、跨日历混比、重复 ID、候选在基准权重中均报错。
	_, err = CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "a", Calendar: period.DefaultCalendar, Bar: "1w"}, Bars: makeCompareDailyBars(anchor, r30)},
			{Replay: store.Replay{ReplayID: "b", Calendar: period.DefaultCalendar, Bar: "1w"}, Bars: makeCompareDailyBars(anchor, r30)},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "仅支持 ≤ 1 天")

	_, err = CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "a", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
			{Replay: store.Replay{ReplayID: "b", Calendar: "cn_stock", Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "交易日历不一致")

	_, err = CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "a", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
			{Replay: store.Replay{ReplayID: "a", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "重复")

	_, err = CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "a", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
			{Replay: store.Replay{ReplayID: "b", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(anchor, r30)},
		},
		BaseWeights:     map[string]float64{"a": 1},
		CandidateID:     "a",
		CandidateWeight: 0.2,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "不能同时出现")
}

func TestFullUniverseEqualWeightBenchmarkTemplateAndCompareIR(t *testing.T) {
	// 验证文档与前端预设的全池等权基准模板（score: "0", select: {top: 10000}）可直接被 Runner 跑通，
	// 并作为 CompareReplays 的 benchmark_id 算出准确超额收益与信息比率 IR。
	equalWeightDSL := `name: full_universe_equal_weight
rules:
  - id: equal_weight
    type: rank
    score: "0"
    select:
      top: 10000
    weight:
      total: 1
`
	alphaDSL := `name: alpha_top1
rules:
  - id: alpha
    type: rank
    score: "mom"
    select:
      top: 1
    weight:
      total: 1
`
	_, err := dsl.Parse([]byte(equalWeightDSL))
	require.NoError(t, err, "全池等权基准模板必须通过 DSL 解析")

	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	days := 25
	client := &pr1aRichClient{
		marketType: "spot",
		bar:        "1d",
		subjects:   []string{"STRONG-USDT", "WEAK-USDT"},
		columns:    []string{"open", "close", "mom"},
		origin:     origin,
		days:       days,
		stepDur:    24 * time.Hour,
		valueFn: func(subject string, step int) map[string]float64 {
			if subject == "STRONG-USDT" {
				// 持续走强且带小幅波动（保证跟踪误差非零）
				px := 100 * math.Exp(0.01*float64(step)+0.008*math.Sin(float64(step)*0.6))
				return map[string]float64{"open": px, "close": px, "mom": 10}
			}
			px := 100 * math.Exp(-0.002*float64(step)+0.006*math.Cos(float64(step)*0.5))
			return map[string]float64{"open": px, "close": px, "mom": -10}
		},
	}

	repo := openStore(t)
	run := func(id, dslText string, factors map[string]string) (store.Replay, []store.ReplayBar) {
		job := store.Replay{
			ReplayID:    id,
			DSLYaml:     dslText,
			DSLHash:     dsl.Hash([]byte(dslText)),
			Calendar:    period.DefaultCalendar,
			Bar:         "1d",
			SpaceID:     "crypto",
			Tasks:       map[string]store.ReplayTask{"spot": {FactorTaskID: "ftask_pr1a", DatasetID: "dataset_factor_pr1a", ViewGeneration: "gen1"}},
			Input:       store.ReplayInputView,
			FillMode:    store.ReplayFillClose,
			CompactBars: true,
			StartTime:   origin,
			EndTime:     origin.AddDate(0, 0, days),
			Factors:     factors,
			CreatedAt:   origin,
		}
		require.NoError(t, repo.CreateReplay(context.Background(), job))
		claimed, ok, err := repo.ClaimNextReplay(context.Background(), origin)
		require.NoError(t, err)
		require.True(t, ok)
		(&Runner{Store: repo, Client: client, InitialEquity: 100}).Execute(context.Background(), claimed)
		done, err := repo.GetReplay(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)
		bars, err := repo.ListAllReplayBarsBrief(context.Background(), id)
		require.NoError(t, err)
		return done, bars
	}

	ewReplay, ewBars := run("ew_bench", equalWeightDSL, map[string]string{})
	alphaReplay, alphaBars := run("alpha_strat", alphaDSL, map[string]string{"mom": "sha256:mom|fixed"})

	// 验证全池等权每根都持有全部 2 个标的。
	var ewMetrics sim.Metrics
	require.NoError(t, json.Unmarshal(ewReplay.MetricsJSON, &ewMetrics))
	require.InDelta(t, 2.0, ewMetrics.AverageHoldings, 1e-6)

	cmp, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: alphaReplay, Bars: alphaBars},
			{Replay: ewReplay, Bars: ewBars},
		},
		BenchmarkID: "ew_bench",
	})
	require.NoError(t, err)
	require.Equal(t, days-1, cmp.OverlapDays)
	require.NotNil(t, cmp.Items[0].ExcessTotalReturn)
	require.Greater(t, *cmp.Items[0].ExcessTotalReturn, 0.0, "做多强势标的相对全池等权应有正超额收益")
	require.NotNil(t, cmp.Items[0].InformationRatio)
	require.Greater(t, *cmp.Items[0].InformationRatio, 0.0)
}

func TestCompareReplaysIncompleteFinalDayBankruptcyCalmarZeroAndAshare(t *testing.T) {
	// 1. 同一条 1h 策略跑 62 天，副本 B 早 12 小时结束且末日后 10 小时暴跌：
	// 不完整末日必须被剔除，避免半日与全日错配拉低相关系数并制造虚假超额收益；同时在 note 中给出提示。
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	totalDays := 62
	fullBars := make([]store.ReplayBar, 0, totalDays*24)
	eq := 100.0
	for d := 0; d < totalDays; d++ {
		for h := 0; h < 24; h++ {
			r := 0.0005 * math.Sin(float64(d*24+h+1)*0.15)
			if d == totalDays-1 && h >= 14 {
				r = -0.025 // 末日后 10 小时大跌
			}
			eq *= 1 + r
			fullBars = append(fullBars, store.ReplayBar{
				BarEndTime: start.Add(time.Duration(d*24+h+1) * time.Hour),
				Status:     "ok",
				Equity:     eq,
			})
		}
	}
	earlyBars := fullBars[:len(fullBars)-12] // 末日停在 12:00Z（半日不完整）

	resInc, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "full_1h", Calendar: period.DefaultCalendar, Bar: "1h"}, Bars: fullBars},
			{Replay: store.Replay{ReplayID: "early_1h", Calendar: period.DefaultCalendar, Bar: "1h"}, Bars: earlyBars},
		},
		BenchmarkID: "full_1h",
	})
	require.NoError(t, err)
	require.Equal(t, totalDays-2, resInc.OverlapDays, "应剔除不完整末日，保留 60 个完整对齐日收益")
	require.False(t, resInc.FullCorrelation.InsufficientSample)
	require.InDelta(t, 1.0, *resInc.FullCorrelation.Rows[0].Values[1], 1e-9)
	require.Zero(t, *resInc.Items[1].ExcessTotalReturn)
	require.Nil(t, resInc.Items[1].InformationRatio)
	require.Contains(t, resInc.Note, "early_1h")
	require.Contains(t, resInc.Note, "末日不完整")

	// 2. 爆仓发生在日内不完整末日（12:00Z）：爆仓日必须保留（不按不完整末日剔除）且标记 BankruptInOverlap=true。
	bkBars := make([]store.ReplayBar, 0, 15*24)
	eqBk := 100.0
	for d := 0; d < 15; d++ {
		limitH := 24
		if d == 14 {
			limitH = 12 // 第 15 天中午爆仓
		}
		for h := 0; h < limitH; h++ {
			if d == 14 && h == 11 {
				eqBk = -2.0
			} else {
				eqBk *= 1 + 0.0003*math.Cos(float64(d*24+h+1))
			}
			bkBars = append(bkBars, store.ReplayBar{
				BarEndTime: start.Add(time.Duration(d*24+h+1) * time.Hour),
				Status:     "ok",
				Equity:     eqBk,
			})
		}
	}
	resBk, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "full_1h", Calendar: period.DefaultCalendar, Bar: "1h"}, Bars: fullBars[:16*24]},
			{Replay: store.Replay{ReplayID: "bk_1h", Calendar: period.DefaultCalendar, Bar: "1h"}, Bars: bkBars},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 14, resBk.OverlapDays)
	require.True(t, resBk.Items[1].BankruptInOverlap)
	require.Nil(t, resBk.Items[1].AnnualizedReturn)
	require.Nil(t, resBk.Items[1].DailySharpeRatio)
	require.Contains(t, resBk.Note, "发生爆仓")

	// 3. 早期爆仓（仅 5 天）：报错必须明确写出爆仓原因与日期；另测某条爆仓日恰好被另一条缺日跳过时 note 仍有提醒。
	earlyBkBars := makeCompareDailyBars(start.Add(24*time.Hour), []float64{0.01, -0.02, 0.01, -0.01, -1.05})
	_, err = CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "ok_d", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(start.Add(24*time.Hour), make([]float64, 20))},
			{Replay: store.Replay{ReplayID: "bk_early", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: earlyBkBars},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "bk_early")
	require.Contains(t, err.Error(), "爆仓截断")

	// 另一条恰好缺爆仓当日（第 13 天），对齐止于第 12 天（11 个对齐日）但 note 必须提醒 bk_missed 发生爆仓。
	rets12 := []float64{0.01, 0.02, -0.01, 0.015, 0.01, -0.005, 0.02, 0.01, 0.005, 0.01, 0.012, -1.05}
	barsWithBk := makeCompareDailyBars(start.Add(24*time.Hour), rets12)
	barsMissingBkDay := makeCompareDailyBars(start.Add(24*time.Hour), rets12[:11])
	// 给 barsMissingBkDay 在第 14 天加一根（跳过第 13 天爆仓日）
	barsMissingBkDay = append(barsMissingBkDay, store.ReplayBar{
		BarEndTime: start.AddDate(0, 0, 15),
		Status:     "ok",
		Equity:     barsMissingBkDay[len(barsMissingBkDay)-1].Equity * 1.01,
	})
	resMissedBk, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "miss_bk_day", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: barsMissingBkDay},
			{Replay: store.Replay{ReplayID: "bk_missed", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: barsWithBk},
		},
	})
	require.NoError(t, err)
	require.Contains(t, resMissedBk.Note, "bk_missed")
	require.Contains(t, resMissedBk.Note, "发生爆仓")

	// 4. 极小回撤（0.00001）经 sim.Round4 修约归零时，必须同步清空 CalmarRatio（避免 max_drawdown=0 伴随巨额卡玛）。
	tinyDD := []float64{0.01, 0.01, -0.00001, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01}
	resTiny, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "t1", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(start.Add(24*time.Hour), tinyDD)},
			{Replay: store.Replay{ReplayID: "t2", Calendar: period.DefaultCalendar, Bar: "1d"}, Bars: makeCompareDailyBars(start.Add(24*time.Hour), tinyDD)},
		},
	})
	require.NoError(t, err)
	require.Zero(t, resTiny.Items[0].MaxDrawdown)
	require.Nil(t, resTiny.Items[0].CalmarRatio, "max_drawdown 修约归零时必须同步省略 calmar_ratio")

	// 5. A 股（cn_stock, 244 天/年）端到端：全池等权基准模板 + 阿尔法策略对比（含真实节假日跳过）。
	shanghai := period.MarketLocation("cn_stock")
	cnStart := time.Date(2026, 1, 5, 0, 0, 0, 0, shanghai)
	cnEnd := time.Date(2026, 2, 14, 0, 0, 0, 0, shanghai)
	cnPeriodBars, err := period.ReplayBars("cn_stock", "1d", cnStart, cnEnd, 200)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(cnPeriodBars), 20)
	// 多提供 1 个后续交易日到 View 覆盖边界，使 [cnStart, cnEnd) 内全部交易日均视为已闭合、不触发末尾截断。
	cnViewBars, err := period.ReplayBars("cn_stock", "1d", cnStart, time.Date(2026, 3, 2, 0, 0, 0, 0, shanghai), 200)
	require.NoError(t, err)
	cnTimestamps := make([]time.Time, len(cnViewBars))
	for i, b := range cnViewBars {
		cnTimestamps[i] = b.StorageStart
	}
	cnClient := &pr1aRichClient{
		marketType: "equity",
		calendar:   "cn_stock",
		bar:        "1d",
		subjects:   []string{"000001.XSHE", "600000.XSHG"},
		columns:    []string{"open", "close", "adj_factor", "mom"},
		timestamps: cnTimestamps,
		valueFn: func(subject string, step int) map[string]float64 {
			if subject == "000001.XSHE" {
				px := 20 * math.Exp(0.01*float64(step)+0.007*math.Sin(float64(step)*0.5))
				return map[string]float64{"open": px, "close": px, "adj_factor": 1.0, "mom": 10}
			}
			px := 40 * math.Exp(-0.003*float64(step)+0.005*math.Cos(float64(step)*0.4))
			return map[string]float64{"open": px, "close": px, "adj_factor": 1.0, "mom": -10}
		},
	}
	cnRepo := openStore(t)
	runCN := func(id, dslText string, factors map[string]string) (store.Replay, []store.ReplayBar) {
		job := store.Replay{
			ReplayID:    id,
			DSLYaml:     dslText,
			DSLHash:     dsl.Hash([]byte(dslText)),
			Calendar:    "cn_stock",
			Bar:         "1d",
			SpaceID:     "cn",
			Tasks:       map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_pr1a", DatasetID: "dataset_factor_pr1a", ViewGeneration: "gen1"}},
			Input:       store.ReplayInputView,
			FillMode:    store.ReplayFillClose,
			CompactBars: true,
			StartTime:   cnStart,
			EndTime:     cnEnd,
			Factors:     factors,
			CreatedAt:   cnStart,
		}
		require.NoError(t, cnRepo.CreateReplay(context.Background(), job))
		claimed, ok, err := cnRepo.ClaimNextReplay(context.Background(), cnStart)
		require.NoError(t, err)
		require.True(t, ok)
		(&Runner{Store: cnRepo, Client: cnClient, InitialEquity: 100}).Execute(context.Background(), claimed)
		done, err := cnRepo.GetReplay(context.Background(), id)
		require.NoError(t, err)
		require.Equal(t, store.ReplaySucceeded, done.Status, done.Error)
		bars, err := cnRepo.ListAllReplayBarsBrief(context.Background(), id)
		require.NoError(t, err)
		return done, bars
	}
	ewCN, ewCNBars := runCN("cn_ew", `name: full_universe_equal_weight
rules:
  - id: equal_weight
    type: rank
    score: "0"
    select:
      top: 10000
    weight:
      total: 1
`, map[string]string{})
	alphaCN, alphaCNBars := runCN("cn_alpha", `name: cn_alpha
rules:
  - id: r
    type: rank
    score: "mom"
    select:
      top: 1
    weight:
      total: 1
`, map[string]string{"mom": "sha256:mom|fixed"})

	cmpCN, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: alphaCN, Bars: alphaCNBars},
			{Replay: ewCN, Bars: ewCNBars},
		},
		BenchmarkID: "cn_ew",
	})
	require.NoError(t, err)
	require.Equal(t, "cn_stock", cmpCN.Calendar)
	require.Equal(t, 244, cmpCN.AnnualizationDays)
	require.Equal(t, len(cnPeriodBars), len(ewCNBars))
	require.Equal(t, len(cnPeriodBars)-1, cmpCN.OverlapDays)
	require.NotContains(t, cmpCN.Note, "末日不完整", "A 股日线完整收盘不得被误判为末日不完整")
	require.NotNil(t, cmpCN.Items[0].InformationRatio)
	require.Greater(t, *cmpCN.Items[0].InformationRatio, 0.0)
}

func TestCompareReplaysOffsetBarCloseSkewNote(t *testing.T) {
	// 从同一条小时级权益路径分别按 1h、4h 与 12h@6h 取样，验证常规同日历混频无错位提示，
	// 偏移 K 线与常规周期混比时在 note 中写明最大收盘时刻错开时长并提示相关性/跟踪误差偏差。
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	totalHours := 35 * 24
	hourlyEquity := make([]float64, totalHours+1)
	hourlyEquity[0] = 100.0
	for h := 1; h <= totalHours; h++ {
		hourlyEquity[h] = hourlyEquity[h-1] * (1 + 0.0002 + 0.004*math.Sin(float64(h)*0.37))
	}

	var bars1h, bars4h, bars12h6h []store.ReplayBar
	for h := 1; h <= totalHours; h++ {
		ts := start.Add(time.Duration(h) * time.Hour)
		bars1h = append(bars1h, store.ReplayBar{BarEndTime: ts, Status: "ok", Equity: hourlyEquity[h]})
		if h%4 == 0 {
			bars4h = append(bars4h, store.ReplayBar{BarEndTime: ts, Status: "ok", Equity: hourlyEquity[h]})
		}
		if h >= 18 && (h-6)%12 == 0 {
			bars12h6h = append(bars12h6h, store.ReplayBar{BarEndTime: ts, Status: "ok", Equity: hourlyEquity[h]})
		}
	}

	// 1. 1h 与 4h 同在 UTC 次日 00:00 闭合：零错位，不应输出收盘时刻错开提示，相关=1 且跟踪误差=0。
	resRegular, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "r_1h", Calendar: period.DefaultCalendar, Bar: "1h"}, Bars: bars1h},
			{Replay: store.Replay{ReplayID: "r_4h", Calendar: period.DefaultCalendar, Bar: "4h"}, Bars: bars4h},
		},
		BenchmarkID: "r_4h",
	})
	require.NoError(t, err)
	require.NotContains(t, resRegular.Note, "收盘时刻错开")
	require.NotNil(t, resRegular.FullCorrelation.Rows[0].Values[1])
	require.InDelta(t, 1.0, *resRegular.FullCorrelation.Rows[0].Values[1], 1e-4)
	require.NotNil(t, resRegular.Items[0].TrackingError)
	require.Zero(t, *resRegular.Items[0].TrackingError)

	// 2. 1h（00:00 闭合）与 12h@6h（06:00 闭合）混比：每日收盘时刻相差 6 小时，必须在 note 明确提示。
	resOffset, err := CompareReplays(CompareInput{
		Entries: []CompareEntry{
			{Replay: store.Replay{ReplayID: "r_1h", Calendar: period.DefaultCalendar, Bar: "1h"}, Bars: bars1h},
			{Replay: store.Replay{ReplayID: "r_off", Calendar: period.DefaultCalendar, Bar: "12h@6h"}, Bars: bars12h6h},
		},
		BenchmarkID: "r_1h",
	})
	require.NoError(t, err)
	require.Contains(t, resOffset.Note, "收盘时刻错开")
	require.Contains(t, resOffset.Note, "6 小时")
	require.Contains(t, resOffset.Note, "相关性偏低")
}

func TestCompareReplaysValidationTable(t *testing.T) {
	anchor := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	r15 := make([]float64, 15)
	for i := range r15 {
		r15[i] = 0.005 * math.Sin(float64(i+1))
	}
	mkEntry := func(id, bar string) CompareEntry {
		return CompareEntry{
			Replay: store.Replay{ReplayID: id, Calendar: period.DefaultCalendar, Bar: bar},
			Bars:   makeCompareDailyBars(anchor, r15),
		}
	}
	eleven := make([]CompareEntry, 11)
	for i := range eleven {
		eleven[i] = mkEntry("r_"+string(rune('a'+i)), "1d")
	}

	cases := []struct {
		name    string
		in      CompareInput
		wantErr string
	}{
		{"less_than_two", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d")}}, "至少需要 2 条"},
		{"over_ten_limit", CompareInput{Entries: eleven}, "最多支持对比 10 条"},
		{"coarse_1mo", CompareInput{Entries: []CompareEntry{mkEntry("a", "1mo"), mkEntry("b", "1mo")}}, "不支持按日频对齐"},
		{"unknown_benchmark", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, BenchmarkID: "ghost"}, "benchmark_id"},
		{"only_base_weights", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, BaseWeights: map[string]float64{"a": 1}}, "candidate_id"},
		{"only_candidate_id", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, CandidateID: "b"}, "base_weights"},
		{"only_candidate_weight", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, CandidateWeight: 0.2}, "base_weights"},
		{"unknown_base_weight_key", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, BaseWeights: map[string]float64{"ghost": 1}, CandidateID: "b", CandidateWeight: 0.2}, "base_weights"},
		{"unknown_candidate_id", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, BaseWeights: map[string]float64{"a": 1}, CandidateID: "ghost", CandidateWeight: 0.2}, "candidate_id"},
		{"zero_base_weight", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, BaseWeights: map[string]float64{"a": 0}, CandidateID: "b", CandidateWeight: 0.2}, "必须大于 0"},
		{"candidate_weight_zero", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, BaseWeights: map[string]float64{"a": 1}, CandidateID: "b", CandidateWeight: 0}, "(0, 1)"},
		{"candidate_weight_one", CompareInput{Entries: []CompareEntry{mkEntry("a", "1d"), mkEntry("b", "1d")}, BaseWeights: map[string]float64{"a": 1}, CandidateID: "b", CandidateWeight: 1}, "(0, 1)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompareReplays(tc.in)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}
