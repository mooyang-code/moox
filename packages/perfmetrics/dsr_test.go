package perfmetrics

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func testNormInvCDF(p float64) float64 {
	if p > 0.5 {
		return normInvUpperTail(1.0 - p)
	}
	if p < 0.5 {
		return -normInvUpperTail(p)
	}
	return 0
}

func TestNormInvCDFMatchesReferencePrecision(t *testing.T) {
	// 与 scipy.stats.norm.ppf / Python statistics.NormalDist().inv_cdf 精确对拍（覆盖中心、常规分位与极尾）。
	cases := []struct {
		p    float64
		want float64
	}{
		{0.5, 0.0},
		{0.8413447460685429, 1.0},
		{0.975, 1.959963984540054},
		{0.99, 2.3263478740408408},
		{0.999, 3.090232306167813},
		{0.001, -3.090232306167813},
		{1.0 - 1.0/100.0, 2.3263478740408408},
		{1.0 - 1.0/(100.0*math.E), 2.680210444966888},
		{1e-7, -5.199337582192818},
		{1.0 - 1e-7, 5.199337582290662},
	}
	for _, tc := range cases {
		got := testNormInvCDF(tc.p)
		require.InDelta(t, tc.want, got, 1e-12, "p=%g", tc.p)
		require.InDelta(t, tc.p, normCDF(got), 1e-14, "round-trip p=%g", tc.p)
	}
	// 直接验证极小上尾 q = 1e-7 与 1e-12 零相减损失。
	require.InDelta(t, 5.199337582192818, normInvUpperTail(1e-7), 1e-13)
	require.InDelta(t, 1e-12, 0.5*math.Erfc(normInvUpperTail(1e-12)/math.Sqrt2), 1e-24)
}

func TestComputeDeflatedSharpeExactMomentsAndTwoPointTolerance(t *testing.T) {
	// 对精确收益切片直接核对 ComputeDeflatedSharpe 的全部中间量与最终 DSR（防止变异修改偏度、ddof=1 或 V0=1/(T-1)）。
	// 收益序列：[-0.04, 0.01, 0.02, 0.01, 0.03, 0.02]，T = 6，均值 = 0.05/6。
	rets := []float64{-0.04, 0.01, 0.02, 0.01, 0.03, 0.02}
	got := ComputeDeflatedSharpe(rets, 252, 10, 0)
	require.Equal(t, 6, got.SampleSize)
	require.Equal(t, 10, got.Trials)
	require.Equal(t, "theoretical_null", got.TrialVarianceSource)

	mean := 0.05 / 6.0
	var m2, m3, m4 float64
	for _, r := range rets {
		d := r - mean
		m2 += d * d
		m3 += d * d * d
		m4 += d * d * d * d
	}
	wantStd := math.Sqrt(m2 / 5.0)
	wantSR := mean / wantStd
	popVar := m2 / 6.0
	wantSkew := (m3 / 6.0) / math.Pow(popVar, 1.5)
	wantKurt := (m4 / 6.0) / (popVar * popVar)
	zMax := (1.0-eulerMascheroni)*normInvUpperTail(1.0/10.0) + eulerMascheroni*normInvUpperTail(1.0/(10.0*math.E))
	wantSR0 := math.Sqrt(1.0/5.0) * zMax
	wantSE := math.Sqrt((1.0 - wantSkew*wantSR + ((wantKurt-1.0)/4.0)*wantSR*wantSR) / 5.0)
	wantPSR := normCDF(wantSR / wantSE)
	wantZ := (wantSR - wantSR0) / wantSE
	wantDSR := normCDF(wantZ)

	require.InDelta(t, wantSR, *got.PeriodSharpe, 1e-12)
	require.InDelta(t, wantSR*math.Sqrt(252), *got.ObservedSharpe, 1e-12)
	require.InDelta(t, wantSkew, *got.Skewness, 1e-12)
	require.InDelta(t, wantKurt, *got.Kurtosis, 1e-12)
	require.InDelta(t, wantSR0, *got.PeriodExpectedMax, 1e-12)
	require.InDelta(t, wantSR0*math.Sqrt(252), *got.ExpectedMaxSharpe, 1e-12)
	require.InDelta(t, wantPSR, *got.PSR, 1e-12)
	require.InDelta(t, wantZ, *got.ZScore, 1e-12)
	require.InDelta(t, wantDSR, *got.DSR, 1e-12)

	// 两点对称分布：原始峰度理论值精确为 1，允许浮点舍入略低于 1（如 1 - 1e-15）而不误判为非法返回 nil。
	twoPt := ComputeDeflatedSharpe([]float64{0.01, 0.03, 0.01, 0.03, 0.01, 0.03}, 252, 5, 0)
	require.NotNil(t, twoPt.DSR)
	require.NotNil(t, twoPt.PSR)
	nearOne := DeflatedSharpeFromMoments(0.2, 0, 1.0-1e-15, 20, 5, 252, 0)
	require.NotNil(t, nearOne.DSR)
}

func TestDeflatedSharpeFromMomentsMatchesBaileyLopezDePrado(t *testing.T) {
	// 按 Bailey & López de Prado (2014) 论文公式独立核算：
	// periodSR = 0.15, skew = -0.5, raw kurtosis = 4.0, T = 250, M = 100, periodsPerYear = 252, empirical V = 0.004
	sr := 0.15
	skew := -0.5
	kurt := 4.0
	T := 250
	M := 100
	vTrials := 0.004

	got := DeflatedSharpeFromMoments(sr, skew, kurt, T, M, 252, vTrials)
	require.Equal(t, M, got.Trials)
	require.Equal(t, T, got.SampleSize)
	require.Equal(t, "empirical", got.TrialVarianceSource)
	require.NotNil(t, got.DSR)
	require.NotNil(t, got.PSR)
	require.NotNil(t, got.ExpectedMaxSharpe)
	require.NotNil(t, got.ObservedSharpe)

	// 独立手算（由 Python statistics.NormalDist().inv_cdf 精确核对）：
	// zMax = (1-γ)*Φ^{-1}(0.99) + γ*Φ^{-1}(1 - 1/(100e))
	//      = 0.42278433509846714 * 2.3263478740408408 + 0.5772156649015329 * 2.680210444966888
	zMax := (1.0-eulerMascheroni)*2.3263478740408408 + eulerMascheroni*2.680210444966888
	wantSR0 := math.Sqrt(vTrials) * zMax
	wantSE := math.Sqrt(1.091875 / 249.0)
	wantDSR := normCDF((sr - wantSR0) / wantSE)
	wantPSR := normCDF(sr / wantSE)

	require.InDelta(t, sr*math.Sqrt(252), *got.ObservedSharpe, 1e-12)
	require.InDelta(t, wantSR0, *got.PeriodExpectedMax, 1e-12)
	require.InDelta(t, wantSR0*math.Sqrt(252), *got.ExpectedMaxSharpe, 1e-12)
	require.InDelta(t, wantPSR, *got.PSR, 1e-12)
	require.InDelta(t, wantDSR, *got.DSR, 1e-12)
}

func TestDeflatedSharpeMonotonicityInTrialsAndNonNormality(t *testing.T) {
	// 构造 200 期含温和负偏与肥尾的收益序列，验证：
	// 1. M = 1 时 DSR == PSR；
	// 2. DSR 与 ZScore 随试验次数 M 严格单调下降；
	// 3. 负偏/肥尾（γ3 < 0, γ4 > 3）在正夏普下降低 DSR，正偏提高 DSR。
	rets := make([]float64, 200)
	for i := range rets {
		v := 0.002 + 0.01*math.Sin(float64(i)*0.7)
		if i%25 == 0 {
			v -= 0.035 // 负偏与肥尾
		}
		rets[i] = v
	}

	s1 := ComputeDeflatedSharpe(rets, 252, 1, 0)
	require.Equal(t, "theoretical_null", s1.TrialVarianceSource)
	require.NotNil(t, s1.DSR)
	require.NotNil(t, s1.PSR)
	require.InDelta(t, *s1.PSR, *s1.DSR, 1e-15, "M=1 时 DSR 必须严格等于 PSR")
	require.InDelta(t, 0.0, *s1.PeriodExpectedMax, 1e-15)
	require.Less(t, *s1.Skewness, 0.0)
	require.Greater(t, *s1.Kurtosis, 3.0)

	prevDSR := *s1.DSR
	prevZ := *s1.ZScore
	for _, m := range []int{2, 5, 10, 25, 50, 100, 500} {
		cur := ComputeDeflatedSharpe(rets, 252, m, 0)
		require.NotNil(t, cur.DSR)
		require.NotNil(t, cur.ZScore)
		require.Less(t, *cur.DSR, prevDSR, "DSR 必须随 M=%d 严格单调递减", m)
		require.Less(t, *cur.ZScore, prevZ, "ZScore 必须随 M=%d 严格单调递减", m)
		prevDSR = *cur.DSR
		prevZ = *cur.ZScore
	}

	// 同夏普下，肥尾/负偏比正态分布给出的 DSR 更保守。
	normCase := DeflatedSharpeFromMoments(0.20, 0.0, 3.0, 200, 20, 252, 0)
	fatTailCase := DeflatedSharpeFromMoments(0.20, -1.0, 8.0, 200, 20, 252, 0)
	require.Greater(t, *normCase.DSR, *fatTailCase.DSR)

	// 退化输入：常收益、样本不足、NaN 不崩溃且返回 nil 比率。
	constStats := ComputeDeflatedSharpe([]float64{0.01, 0.01, 0.01, 0.01}, 252, 10, 0)
	require.Nil(t, constStats.DSR)
	shortStats := ComputeDeflatedSharpe([]float64{0.01, math.NaN()}, 252, 10, 0)
	require.Nil(t, shortStats.DSR)
	badKurt := DeflatedSharpeFromMoments(0.1, 0, 0.5, 100, 5, 252, 0)
	require.Nil(t, badKurt.DSR)
}
