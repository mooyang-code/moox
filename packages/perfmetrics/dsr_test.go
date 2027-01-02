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

func TestComputeDeflatedSharpeConservativeFloorAndMonotonicity(t *testing.T) {
	const periodsPerYear = 252.0
	rets := make([]float64, 240)
	for i := range rets {
		rets[i] = 0.0018 + 0.011*math.Sin(float64(i)*0.65) + 0.004*math.Cos(float64(i)*1.3)
	}

	// 模拟刷 300 次微调窗口近似变体：历史年化夏普方差被压到趋近 0（1e-10）。
	// 朴素经验方差 DSR 会因 sqrt(v) -> 0 而虚增至接近 PSR；保守 DSR 必须被 1/(T-1) 下限封顶。
	const tinyAnnVar = 1e-10
	floorRef := ComputeDeflatedSharpe(rets, periodsPerYear, 300, 0)
	naive := ComputeDeflatedSharpe(rets, periodsPerYear, 300, tinyAnnVar/periodsPerYear)
	conservative := ComputeDeflatedSharpeConservative(rets, periodsPerYear, 300, tinyAnnVar)

	require.NotNil(t, floorRef.DSR)
	require.NotNil(t, naive.DSR)
	require.NotNil(t, conservative.DSR)
	require.Greater(t, *naive.DSR, *floorRef.DSR, "极小经验方差下朴素 DSR 会虚增超过理论下限")
	require.Equal(t, "theoretical_null", conservative.TrialVarianceSource)
	require.Equal(t, math.Float64bits(*floorRef.DSR), math.Float64bits(*conservative.DSR))
	require.LessOrEqual(t, *conservative.DSR, *floorRef.DSR)

	// 在极小方差（趋近 0）下，保守 DSR 必须随试验次数 trials 增大单调不升。
	prevDSR := 1.0
	prevZ := math.Inf(1)
	for _, m := range []int{1, 2, 10, 50, 100, 300, 1000} {
		cur := ComputeDeflatedSharpeConservative(rets, periodsPerYear, m, tinyAnnVar)
		require.NotNil(t, cur.DSR)
		require.NotNil(t, cur.ZScore)
		require.LessOrEqual(t, *cur.DSR, prevDSR, "trials=%d 时保守 DSR 不得上升", m)
		require.LessOrEqual(t, *cur.ZScore, prevZ, "trials=%d 时保守 ZScore 不得上升", m)
		prevDSR = *cur.DSR
		prevZ = *cur.ZScore
	}

	// 当单期折算方差 v >= 1/(T-1) 时（含边界 == 与严格 >），必须与 ComputeDeflatedSharpe 逐位一致。
	nullFloor := 1.0 / float64(len(rets)-1)
	for _, annVar := range []float64{nullFloor * periodsPerYear, nullFloor * periodsPerYear * 2.5} {
		want := ComputeDeflatedSharpe(rets, periodsPerYear, 80, annVar/periodsPerYear)
		got := ComputeDeflatedSharpeConservative(rets, periodsPerYear, 80, annVar)
		require.Equal(t, "empirical", got.TrialVarianceSource)
		require.Equal(t, want.TrialVarianceSource, got.TrialVarianceSource)
		require.Equal(t, math.Float64bits(*want.DSR), math.Float64bits(*got.DSR))
		require.Equal(t, math.Float64bits(*want.PSR), math.Float64bits(*got.PSR))
		require.Equal(t, math.Float64bits(*want.ZScore), math.Float64bits(*got.ZScore))
		require.Equal(t, math.Float64bits(*want.PeriodExpectedMax), math.Float64bits(*got.PeriodExpectedMax))
		require.Equal(t, math.Float64bits(*want.ExpectedMaxSharpe), math.Float64bits(*got.ExpectedMaxSharpe))
		require.Equal(t, math.Float64bits(*want.ObservedSharpe), math.Float64bits(*got.ObservedSharpe))
	}

	// 负数 / NaN / ±Inf 方差与溢出折算必须安全回退至理论零假设下限。
	for _, badVar := range []float64{-1.5, 0, math.NaN(), math.Inf(1), math.Inf(-1)} {
		got := ComputeDeflatedSharpeConservative(rets, periodsPerYear, 300, badVar)
		require.NotNil(t, got.DSR)
		require.Equal(t, "theoretical_null", got.TrialVarianceSource)
		require.Equal(t, math.Float64bits(*floorRef.DSR), math.Float64bits(*got.DSR))
	}
	// periodsPerYear 非正或导致折算溢出时安全回退至理论下限。
	overflowGot := ComputeDeflatedSharpeConservative(rets, 1e-300, 300, 1e300)
	overflowWant := ComputeDeflatedSharpe(rets, 1e-300, 300, 0)
	require.Equal(t, "theoretical_null", overflowGot.TrialVarianceSource)
	require.Equal(t, math.Float64bits(*overflowWant.DSR), math.Float64bits(*overflowGot.DSR))

	zeroPeriodGot := ComputeDeflatedSharpeConservative(rets, 0, 300, 5.0)
	zeroPeriodWant := ComputeDeflatedSharpe(rets, 0, 300, 0)
	require.Equal(t, "theoretical_null", zeroPeriodGot.TrialVarianceSource)
	require.Nil(t, zeroPeriodGot.ObservedSharpe)
	require.Equal(t, math.Float64bits(*zeroPeriodWant.DSR), math.Float64bits(*zeroPeriodGot.DSR))

	// T <= 1（含夹杂 NaN 后有效点 <= 1）返回与 ComputeDeflatedSharpe 完全一致的零值结构。
	for _, short := range [][]float64{nil, {}, {0.01}, {0.01, math.NaN(), math.Inf(1)}} {
		want := ComputeDeflatedSharpe(short, periodsPerYear, 0, 0)
		got := ComputeDeflatedSharpeConservative(short, periodsPerYear, 0, 2.0)
		require.Equal(t, want, got)
	}

	// 含 NaN 时按有限样本数 T 计算 1/(T-1) 下限，而不是 len(returns)。
	withNaN := append([]float64{math.NaN(), math.Inf(-1)}, rets[:10]...)
	wantWithNaN := ComputeDeflatedSharpe(withNaN, periodsPerYear, 20, 0)
	gotWithNaN := ComputeDeflatedSharpeConservative(withNaN, periodsPerYear, 20, (1.0/11.0)*periodsPerYear)
	// T = 10 -> 1/(T-1) = 1/9 > 1/11，必须走理论下限而非错误采用 1/11。
	require.Equal(t, "theoretical_null", gotWithNaN.TrialVarianceSource)
	require.Equal(t, math.Float64bits(*wantWithNaN.DSR), math.Float64bits(*gotWithNaN.DSR))
}
