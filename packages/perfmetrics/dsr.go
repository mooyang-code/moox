package perfmetrics

import "math"

const (
	// eulerMascheroni 是欧拉-马歇罗尼常数 γ，用于 Bailey & López de Prado (2014) 极端值期望最大夏普近似。
	eulerMascheroni = 0.57721566490153286060651209008240243104215933593992
)

// DeflatedSharpeStats 描述 Bailey & López de Prado (2014) 多重检验折减夏普比率（DSR）统计结果。
//
// 所有概率与检验统计量均在原始单期收益率频率下计算（样本量 T、单期夏普 SR、偏度 γ3、原始峰度 γ4，正态分布 γ4 = 3），
// 同时按 periodsPerYear 折算观测年化夏普与零假设期望最大年化夏普，避免将年化夏普误代入单期标准误公式。
type DeflatedSharpeStats struct {
	Trials              int      `json:"trials"`
	SampleSize          int      `json:"sample_size"`
	ObservedSharpe      *float64 `json:"observed_sharpe,omitempty"`
	PeriodSharpe        *float64 `json:"period_sharpe,omitempty"`
	Skewness            *float64 `json:"skewness,omitempty"`
	Kurtosis            *float64 `json:"kurtosis,omitempty"`
	PeriodExpectedMax   *float64 `json:"period_expected_max,omitempty"`
	ExpectedMaxSharpe   *float64 `json:"expected_max_sharpe,omitempty"`
	PSR                 *float64 `json:"psr,omitempty"`
	DSR                 *float64 `json:"dsr,omitempty"`
	ZScore              *float64 `json:"z_score,omitempty"`
	TrialVarianceSource string   `json:"trial_variance_source,omitempty"`
}

// ComputeDeflatedSharpe 根据单期收益率序列计算 Bailey & López de Prado (2014) 折减夏普比率（DSR）。
//
// 参数说明：
//   - returns：非重叠单期收益率序列（至少 2 个有限观测点，忽略非有限值）；
//   - periodsPerYear：用于折算展示年化夏普的年化期数（须 > 0 且有限；为 0 时仅跳过年化展示，不影响单期 DSR）；
//   - trials：独立研究/试参次数 M（< 1 时按 1 处理；M = 1 时退化为单次试验概率夏普 PSR）；
//   - trialSRVariance：可选的跨试验单期夏普方差 V[{SR_m}]；<= 0 时采用零假设理论方差 V0 = 1/(T-1)，
//     确保在缺乏独立跨思路方差估计时 DSR 严格随 M 递增而单调下降。
func ComputeDeflatedSharpe(returns []float64, periodsPerYear float64, trials int, trialSRVariance float64) DeflatedSharpeStats {
	valid := make([]float64, 0, len(returns))
	for _, r := range returns {
		if isFinite(r) {
			valid = append(valid, r)
		}
	}
	n := len(valid)
	if trials < 1 {
		trials = 1
	}
	if n < 2 {
		return DeflatedSharpeStats{Trials: trials, SampleSize: n}
	}

	mean := 0.0
	for _, r := range valid {
		mean += r
	}
	mean /= float64(n)

	m2, m3, m4 := 0.0, 0.0, 0.0
	for _, r := range valid {
		d := r - mean
		d2 := float64(d * d)
		m2 += d2
		m3 += float64(d2 * d)
		m4 += float64(d2 * d2)
	}
	sampleVar := m2 / float64(n-1)
	if !isPositiveFinite(sampleVar) {
		return DeflatedSharpeStats{Trials: trials, SampleSize: n}
	}
	sampleStd := math.Sqrt(sampleVar)
	if sampleStd <= ZeroStdEps {
		return DeflatedSharpeStats{Trials: trials, SampleSize: n}
	}

	// 偏度与原始（Pearson）峰度采用总体中心矩定义，满足 Pearson 不等式 γ4 >= γ3^2 + 1（正态分布 γ4 = 3）。
	popVar := m2 / float64(n)
	popStd := math.Sqrt(popVar)
	if popStd <= ZeroStdEps {
		return DeflatedSharpeStats{Trials: trials, SampleSize: n}
	}
	skew := (m3 / float64(n)) / (popStd * popStd * popStd)
	kurt := (m4 / float64(n)) / (popVar * popVar)
	periodSR := mean / sampleStd

	return DeflatedSharpeFromMoments(periodSR, skew, kurt, n, trials, periodsPerYear, trialSRVariance)
}

// ComputeDeflatedSharpeConservative 在 ComputeDeflatedSharpe 之上施加零假设理论方差下限保护：
// 将同阶段同成本口径历史试验的年化夏普样本方差 annualizedSRVariance 折算至单期尺度
// v = annualizedSRVariance / periodsPerYear（对负数、NaN、Inf、除法溢出或非正 periodsPerYear 安全回退为 0），
// 并与零假设理论方差下限 1/(T-1) 取大：effectiveVar = max(v, 1/(T-1))。
//
// 注意：当 periodsPerYear <= 0 或非有限时无法将年化方差折算至单期尺度，本函数会回退至理论零假设下限 1/(T-1)
// （并同 ComputeDeflatedSharpe 省略年化夏普展示）；若需使用历史年化经验方差，调用方须传入合法正有限 periodsPerYear。
//
// 该下限可防止在试验池中大量堆叠微调窗口的近似变体把经验方差压向 0，从而虚增 DSR；
// 当 v >= 1/(T-1) 时与 ComputeDeflatedSharpe(returns, periodsPerYear, trials, v) 逐位一致；
// 当有效有限样本量 T <= 1 时返回与 ComputeDeflatedSharpe 一致的零值统计。
func ComputeDeflatedSharpeConservative(returns []float64, periodsPerYear float64, trials int, annualizedSRVariance float64) DeflatedSharpeStats {
	n := 0
	for _, r := range returns {
		if isFinite(r) {
			n++
		}
	}
	if n < 2 {
		return ComputeDeflatedSharpe(returns, periodsPerYear, trials, 0)
	}

	periodVar := 0.0
	if isPositiveFinite(annualizedSRVariance) && isPositiveFinite(periodsPerYear) {
		if v := annualizedSRVariance / periodsPerYear; isPositiveFinite(v) {
			periodVar = v
		}
	}

	nullFloor := 1.0 / float64(n-1)
	if periodVar >= nullFloor {
		return ComputeDeflatedSharpe(returns, periodsPerYear, trials, periodVar)
	}
	// 当经验单期方差低于理论零假设下限时，交由 ComputeDeflatedSharpe 使用 1/(T-1) 理论下限并标记 theoretical_null。
	return ComputeDeflatedSharpe(returns, periodsPerYear, trials, 0)
}

// DeflatedSharpeFromMoments 由单期夏普、偏度 γ3、原始（Pearson）峰度 γ4（正态分布为 3）、样本量 T 与试验次数 M
// 直接计算 Bailey & López de Prado (2014) 折减夏普比率（DSR）与单次试验概率夏普（PSR）。
func DeflatedSharpeFromMoments(
	periodSharpe, skewness, kurtosis float64,
	sampleSize, trials int,
	periodsPerYear, trialSRVariance float64,
) DeflatedSharpeStats {
	if trials < 1 {
		trials = 1
	}
	out := DeflatedSharpeStats{
		Trials:     trials,
		SampleSize: sampleSize,
	}
	if sampleSize < 2 || !isFinite(periodSharpe) || !isFinite(skewness) || !isFinite(kurtosis) || kurtosis < 1-1e-12 {
		return out
	}
	if kurtosis < 1 {
		kurtosis = 1
	}

	out.PeriodSharpe = FinitePtr(periodSharpe)
	out.Skewness = FinitePtr(skewness)
	out.Kurtosis = FinitePtr(kurtosis)

	annFactor := 0.0
	if isPositiveFinite(periodsPerYear) {
		annFactor = math.Sqrt(periodsPerYear)
		out.ObservedSharpe = FinitePtr(periodSharpe * annFactor)
	}

	// 单期夏普估计量的非正态渐近方差分子：1 - γ3·SR + ((γ4 - 1)/4)·SR^2。
	srVarNumerator := 1.0 - float64(skewness*periodSharpe) + float64(float64((kurtosis-1.0)/4.0)*float64(periodSharpe*periodSharpe))
	if !isPositiveFinite(srVarNumerator) || srVarNumerator <= ZeroStdEps {
		return out
	}
	srSE := math.Sqrt(srVarNumerator / float64(sampleSize-1))
	if !isPositiveFinite(srSE) || srSE <= ZeroStdEps {
		return out
	}

	// 单次试验（M = 1，基准 SR0 = 0）的概率夏普比率 PSR。
	zPSR := periodSharpe / srSE
	out.PSR = FinitePtr(normCDF(zPSR))

	// 多重检验零假设下的期望最大单期夏普 SR0：
	//   SR0 = sqrt(V) * ((1 - γ) * Φ^{-1}(1 - 1/M) + γ * Φ^{-1}(1 - 1/(M*e)))
	sr0 := 0.0
	if isPositiveFinite(trialSRVariance) {
		out.TrialVarianceSource = "empirical"
	} else {
		out.TrialVarianceSource = "theoretical_null"
		trialSRVariance = 1.0 / float64(sampleSize-1)
	}
	if trials > 1 {
		m := float64(trials)
		zMax := float64((1.0-eulerMascheroni)*normInvUpperTail(1.0/m)) + float64(eulerMascheroni*normInvUpperTail(1.0/(m*math.E)))
		if isFinite(zMax) && zMax > 0 {
			sr0 = math.Sqrt(trialSRVariance) * zMax
		}
	}
	out.PeriodExpectedMax = FinitePtr(sr0)
	if annFactor > 0 {
		out.ExpectedMaxSharpe = FinitePtr(sr0 * annFactor)
	}

	zDSR := (periodSharpe - sr0) / srSE
	out.ZScore = FinitePtr(zDSR)
	out.DSR = FinitePtr(normCDF(zDSR))
	return out
}

// normCDF 返回标准正态分布累计分布函数 Φ(z)。
func normCDF(z float64) float64 {
	return 0.5 * math.Erfc(-z/math.Sqrt2)
}

// normInvUpperTail 直接由上尾概率 q = 1 - Φ(x) ∈ (0, 0.5] 求标准正态分位数 x = Φ^{-1}(1 - q)。
// 采用 Acklam 有理逼近 + 基于 math.Erfc 的一步 Newton 精炼，直接对 q 求解，彻底避免 1 - q 带来的大 M 有效位损失。
func normInvUpperTail(q float64) float64 {
	if q <= 0 {
		return math.Inf(1)
	}
	if q >= 1 {
		return math.Inf(-1)
	}
	if q == 0.5 {
		return 0
	}
	if q > 0.5 {
		return -normInvUpperTail(1.0 - q)
	}

	const (
		a1 = -3.969683028665376e+01
		a2 = 2.209460984245205e+02
		a3 = -2.759285104469687e+02
		a4 = 1.383577518672690e+02
		a5 = -3.066479806614716e+01
		a6 = 2.506628277459239e+00

		b1 = -5.447609879822406e+01
		b2 = 1.615858368580409e+02
		b3 = -1.556989798598866e+02
		b4 = 6.680131188771972e+01
		b5 = -1.328068155288572e+01

		c1 = -7.784894002430293e-03
		c2 = -3.223964580411365e-01
		c3 = -2.400758277161838e+00
		c4 = -2.549732539343734e+00
		c5 = 4.374664141464968e+00
		c6 = 2.938163982698783e+00

		d1 = 7.784695709041462e-03
		d2 = 3.224671290700398e-01
		d3 = 2.445134137142996e+00
		d4 = 3.754408661907416e+00

		qLow = 0.02425
	)

	var x float64
	if q < qLow {
		t := math.Sqrt(-2.0 * math.Log(q))
		// 每一步乘积用显式 float64(...) 隔离，阻止 arm64 FMADDD
		num := float64(c1*t) + c2
		num = float64(num*t) + c3
		num = float64(num*t) + c4
		num = float64(num*t) + c5
		num = float64(num*t) + c6
		den := float64(d1*t) + d2
		den = float64(den*t) + d3
		den = float64(den*t) + d4
		den = float64(den*t) + 1.0
		x = -num / den
	} else {
		// p = 1 - q ∈ [0.5, 1 - qLow]，p - 0.5 = 0.5 - q
		u := 0.5 - q
		r := float64(u * u)
		num := float64(a1*r) + a2
		num = float64(num*r) + a3
		num = float64(num*r) + a4
		num = float64(num*r) + a5
		num = float64(num*r) + a6
		den := float64(b1*r) + b2
		den = float64(den*r) + b3
		den = float64(den*r) + b4
		den = float64(den*r) + b5
		den = float64(den*r) + 1.0
		x = float64(num*u) / den
	}

	// 上尾函数 f(x) = 0.5*erfc(x/sqrt(2)) - q，f'(x) = -φ(x)，Newton 精炼：x <- x + f(x) / φ(x)
	tailErr := float64(0.5*math.Erfc(x/math.Sqrt2)) - q
	pdf := math.Exp(-0.5*x*x) / math.Sqrt(2.0*math.Pi)
	if pdf > 0 {
		x += tailErr / pdf
	}
	return x
}
