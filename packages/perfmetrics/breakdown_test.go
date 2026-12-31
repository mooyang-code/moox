package perfmetrics

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestComputeExPostBetaExactAndThreshold(t *testing.T) {
	// 构造 30 个基准日收益（非零方差）与精确 Beta = 1.0、0.0、-0.75、1.35 的合成策略收益。
	bench := make([]float64, 30)
	for i := range bench {
		bench[i] = math.Sin(float64(i+1)*0.45) * 0.02
	}

	// Beta = 1.0（y = 0.001 + 1.0 * x）
	stratOne := make([]float64, len(bench))
	for i, b := range bench {
		stratOne[i] = 0.001 + 1.0*b
	}
	gotOne := ComputeExPostBeta(stratOne, bench, MinBetaSamples)
	require.Equal(t, 30, gotOne.Samples)
	require.NotNil(t, gotOne.Beta)
	require.InDelta(t, 1.0, *gotOne.Beta, 1e-12)

	// Beta = 0.0（与基准正交：给所有奇数、偶数构造零协方差，这里取对称构造 y = const + 正交分量）
	// 构造严格与 centered(bench) 正交的非零序列：先任取 z，减去投影系数 * centered(bench)。
	meanB := 0.0
	for _, b := range bench {
		meanB += b
	}
	meanB /= float64(len(bench))
	varB := 0.0
	for _, b := range bench {
		d := b - meanB
		varB += d * d
	}
	rawZ := make([]float64, len(bench))
	covZB := 0.0
	for i := range rawZ {
		rawZ[i] = math.Cos(float64(i+1)*0.7) * 0.015
		covZB += rawZ[i] * (bench[i] - meanB)
	}
	stratZero := make([]float64, len(bench))
	for i := range stratZero {
		stratZero[i] = 0.0005 + rawZ[i] - (covZB/varB)*(bench[i]-meanB)
	}
	gotZero := ComputeExPostBeta(stratZero, bench, MinBetaSamples)
	require.Equal(t, 30, gotZero.Samples)
	require.NotNil(t, gotZero.Beta)
	require.InDelta(t, 0.0, *gotZero.Beta, 1e-12)

	// Beta = -0.75，带正交残差仍严格还原斜率。
	stratNeg := make([]float64, len(bench))
	for i := range stratNeg {
		stratNeg[i] = -0.75*bench[i] + stratZero[i]
	}
	gotNeg := ComputeExPostBeta(stratNeg, bench, MinBetaSamples)
	require.NotNil(t, gotNeg.Beta)
	require.InDelta(t, -0.75, *gotNeg.Beta, 1e-12)

	// 样本不足 30 日（29 日）必须省略 Beta，不返回误导数字。
	short := ComputeExPostBeta(stratOne[:29], bench[:29], MinBetaSamples)
	require.Equal(t, 29, short.Samples)
	require.Nil(t, short.Beta)

	// 夹杂 NaN 后有效样本跌破 30 日同样省略。
	withNaN := append([]float64(nil), stratOne...)
	withNaN[5] = math.NaN()
	nanStats := ComputeExPostBeta(withNaN, bench, MinBetaSamples)
	require.Equal(t, 29, nanStats.Samples)
	require.Nil(t, nanStats.Beta)

	// 基准恒为常数（零方差）省略 Beta。
	flatBench := make([]float64, 40)
	flatStrat := make([]float64, 40)
	for i := range flatBench {
		flatBench[i] = 0.001
		flatStrat[i] = float64(i%3) * 0.01
	}
	flatStats := ComputeExPostBeta(flatStrat, flatBench, MinBetaSamples)
	require.Equal(t, 40, flatStats.Samples)
	require.Nil(t, flatStats.Beta)
}

func TestPercentileLinearInterpolation(t *testing.T) {
	// 与 numpy.percentile([10, 20, 30, 40, 50], 10) = 14.0 精确一致，且不修改原切片。
	input := []float64{50, 10, 40, 20, 30}
	snapshot := append([]float64(nil), input...)
	p10 := Percentile(input, 0.10)
	require.NotNil(t, p10)
	require.InDelta(t, 14.0, *p10, 1e-12)
	require.Equal(t, snapshot, input, "Percentile 不得修改输入切片")

	// 10 个有序值 [1..10] 的 p10 = 1 + 0.9*(2-1) = 1.9。
	ten := []float64{10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	p10Ten := Percentile(ten, 0.10)
	require.NotNil(t, p10Ten)
	require.InDelta(t, 1.9, *p10Ten, 1e-12)

	// 含 NaN/Inf 时忽略无效值；单样本直接返回自身；非法 p 返回 nil。
	single := Percentile([]float64{math.NaN(), 42.5, math.Inf(1)}, 0.10)
	require.NotNil(t, single)
	require.Equal(t, 42.5, *single)
	require.Nil(t, Percentile(nil, 0.10))
	require.Nil(t, Percentile([]float64{1, 2}, -0.01))
	require.Nil(t, Percentile([]float64{1, 2}, 1.01))
}

func TestConsistencyRatioGuardsNonPositiveInSample(t *testing.T) {
	pos2 := 2.0
	pos1 := 1.0
	neg1 := -1.0
	zero := 0.0

	r := ConsistencyRatio(&pos2, &pos1)
	require.NotNil(t, r)
	require.InDelta(t, 0.5, *r, 1e-12)

	// 样本内为正、样本外为负时允许给出负比值（直觉暴露 OOS 反转亏损）。
	rNeg := ConsistencyRatio(&pos2, &neg1)
	require.NotNil(t, rNeg)
	require.InDelta(t, -0.5, *rNeg, 1e-12)

	// 样本内为负或零时必须省略，避免 (-1)/(-0.5) = +2 产生虚假高一致性。
	require.Nil(t, ConsistencyRatio(&neg1, &neg1))
	require.Nil(t, ConsistencyRatio(&zero, &pos1))
	require.Nil(t, ConsistencyRatio(nil, &pos1))
	require.Nil(t, ConsistencyRatio(&pos1, nil))
}

func TestComputePeriodStatsTelescopingAndBankruptcy(t *testing.T) {
	// 构造跨 2 年的逐日样本，验证相邻段 (1+r) 连乘与整段 TotalReturn 严格一致。
	base := time.Date(2024, 12, 20, 7, 0, 0, 0, time.UTC)
	dailyRets := []float64{
		0.01, -0.005, 0.02, 0.015, -0.01, 0.008, 0.012, -0.004, 0.006, 0.011, 0.005, 0.009, // 2024 (12 天)
		-0.02, 0.01, 0.005, 0.018, -0.007, 0.012, 0.004, -0.003, 0.015, 0.007, // 2025 (10 天)
	}
	initial := 100.0
	eq := initial
	var samples2024, samples2025 []PeriodSample
	for i, r := range dailyRets {
		at := base.AddDate(0, 0, i)
		eq *= 1 + r
		s := PeriodSample{
			BarEnd:      at,
			DayKey:      at.Format("2006-01-02"),
			OK:          true,
			Executed:    true,
			EquityAfter: eq,
			Turnover:    0.1,
			Traded:      20,
			Fee:         0.01,
			Slippage:    0.005,
			Funding:     0.002,
		}
		if at.Year() == 2024 {
			samples2024 = append(samples2024, s)
		} else {
			samples2025 = append(samples2025, s)
		}
	}

	st2024 := ComputePeriodStats(initial, samples2024, 244, 5, 244, false)
	st2025 := ComputePeriodStats(st2024.EndEquity, samples2025, 244, 5, 244, st2024.Bankrupt)
	fullReturn := eq/initial - 1
	compounded := (1+st2024.TotalReturn)*(1+st2025.TotalReturn) - 1
	require.InDelta(t, fullReturn, compounded, 1e-12)
	require.NotNil(t, st2024.DailySharpeRatio)
	require.NotNil(t, st2025.DailySharpeRatio)
	require.NotNil(t, st2024.GrossMarginBps)
	require.NotNil(t, st2024.NetMarginBps)
	// 验证段内 Margin 恒等式：Net = Gross - FeeBps - SlipBps + FundBps
	expectedNet := *st2024.GrossMarginBps - (st2024.TotalFee/st2024.TotalTraded)*10000 - (st2024.TotalSlippage/st2024.TotalTraded)*10000 + (st2024.TotalFunding/st2024.TotalTraded)*10000
	require.InDelta(t, expectedNet, *st2024.NetMarginBps, 1e-10)

	// 验证段内爆仓与后续段冻结行为。
	bankruptSamples := []PeriodSample{
		{BarEnd: base, DayKey: "2024-12-20", OK: true, Executed: true, EquityAfter: 50},
		{BarEnd: base.AddDate(0, 0, 1), DayKey: "2024-12-21", OK: true, Executed: true, EquityAfter: -5, Bankrupt: true},
		{BarEnd: base.AddDate(0, 0, 2), DayKey: "2024-12-22", OK: true, Executed: false, EquityAfter: -5},
	}
	stB := ComputePeriodStats(100, bankruptSamples, 365, 2, 365, false)
	require.True(t, stB.Bankrupt)
	require.InDelta(t, -1.05, stB.TotalReturn, 1e-12)
	require.Nil(t, stB.AnnualizedReturn)
	require.Nil(t, stB.SharpeRatio)
	require.Nil(t, stB.DailySharpeRatio)

	afterB := ComputePeriodStats(stB.EndEquity, []PeriodSample{
		{BarEnd: base.AddDate(0, 0, 3), DayKey: "2024-12-23", OK: true, Executed: false, EquityAfter: -5},
	}, 365, 1, 365, stB.Bankrupt)
	require.True(t, afterB.Bankrupt)
	require.Zero(t, afterB.TotalReturn)
	require.Zero(t, afterB.MaxDrawdown)
	require.Nil(t, afterB.GrossMarginBps)
	// 爆仓连乘仍与整段收益恒等：(1 - 1.05) * (1 + 0) - 1 = -1.05。
	require.InDelta(t, -1.05, (1+stB.TotalReturn)*(1+afterB.TotalReturn)-1, 1e-12)
}
