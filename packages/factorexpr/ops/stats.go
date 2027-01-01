package ops

import (
	"math"
	"sort"

	"github.com/mooyang-code/moox/packages/factorexpr"
)

func allEqual(w []float64) bool {
	for _, v := range w[1:] {
		if v != w[0] {
			return false
		}
	}
	return true
}

// mean 返回均值；窗口内的值全部相同时直接返回这个值（与 pandas 一致），避免舍入让常数窗口的均值偏离原值。
func mean(w []float64) (float64, bool) {
	if allEqual(w) {
		return w[0], true
	}
	return exactSum(w) / float64(len(w)), false
}

func meanValue(w []float64) float64 { m, _ := mean(w); return m }

func stdDev(w []float64) float64 { return math.Sqrt(variance(w)) }

// zscoreLast 是最新一个值在窗口内的标准分 (x − mean) / std；常数窗口或标准差为 0 时为 NaN。
func zscoreLast(w []float64) float64 {
	m, constant := mean(w)
	if constant {
		return nan
	}
	sd := math.Sqrt(variance(w))
	if sd == 0 {
		return nan
	}
	return (w[len(w)-1] - m) / sd
}

// product 是窗口内连乘，从最老到最新。
func product(w []float64) float64 {
	result := 1.0
	for _, v := range w {
		result *= v
	}
	return result
}

// countTrue 是窗口内条件为真（非 0）的个数；输入是布尔（1、0），NaN 由调用方先排除。
func countTrue(w []float64) float64 {
	count := 0.0
	for _, v := range w {
		if v != 0 {
			count++
		}
	}
	return count
}

// variance 是样本方差（ddof=1），两遍法；常数窗口精确为 0。
func variance(w []float64) float64 {
	m, constant := mean(w)
	if constant {
		return 0
	}
	ss := exactSumOf(len(w), func(i int) float64 { d := w[i] - m; return d * d })
	return ss / float64(len(w)-1)
}

func windowMin(w []float64) float64 {
	result := w[0]
	for _, v := range w[1:] {
		if v < result {
			result = v
		}
	}
	return result
}

func windowMax(w []float64) float64 {
	result := w[0]
	for _, v := range w[1:] {
		if v > result {
			result = v
		}
	}
	return result
}

// rankLast 是最新一个值在窗口内的百分位（pandas rank(pct=True, method="average")）：(小于它的个数 + (等于它的个数 + 1) / 2) / n，
// 等于它的个数包括它自己。
func rankLast(w []float64) float64 {
	current := w[len(w)-1]
	less, equal := 0, 0
	for _, v := range w {
		switch {
		case v < current:
			less++
		case v == current:
			equal++
		}
	}
	return (float64(less) + float64(float64(equal+1)/2)) / float64(len(w))
}

// centralMoments 返回二、三、四阶离差和（两遍法）；常数窗口返回 constant=true。
func centralMoments(w []float64) (m2, m3, m4 float64, constant bool) {
	m, constant := mean(w)
	if constant {
		return 0, 0, 0, true
	}
	n := len(w)
	m2 = exactSumOf(n, func(i int) float64 { d := w[i] - m; return d * d })
	m3 = exactSumOf(n, func(i int) float64 { d := w[i] - m; return d * d * d })
	m4 = exactSumOf(n, func(i int) float64 { d := w[i] - m; return d * d * d * d })
	return m2, m3, m4, false
}

// skew 是 pandas 的无偏偏度：sqrt(n(n−1)) · C / ((n−2) · B^1.5)，B、C 为二、三阶中心矩。
func skew(w []float64) float64 {
	m2, m3, _, constant := centralMoments(w)
	if constant || m2 == 0 {
		return nan
	}
	n := float64(len(w))
	b, c := m2/n, m3/n
	r := math.Sqrt(b)
	return math.Sqrt(n*(n-1)) * c / ((n - 2) * r * r * r)
}

// kurt 是 pandas 的无偏超额峰度：((n² − 1) · D / B² − 3(n − 1)²) / ((n − 2)(n − 3))。
func kurt(w []float64) float64 {
	m2, _, m4, constant := centralMoments(w)
	if constant || m2 == 0 {
		return nan
	}
	n := float64(len(w))
	b, d := m2/n, m4/n
	return ((float64(n*n)-1)*d/(b*b) - float64(3*(n-1)*(n-1))) / ((n - 2) * (n - 3))
}

// argExtreme 返回极值距今的根数（0 为最新一根），并列取最早的一根（n − 1 − np.argmax）。
func argExtreme(better func(a, b float64) bool) func(w []float64) float64 {
	return func(w []float64) float64 {
		best := 0
		for i, v := range w[1:] {
			if better(v, w[best]) {
				best = i + 1
			}
		}
		return float64(len(w) - 1 - best)
	}
}

var (
	argMax = argExtreme(func(a, b float64) bool { return a > b })
	argMin = argExtreme(func(a, b float64) bool { return a < b })
)

// decayLinear 是线性衰减加权平均：最新一根权重为 n，最老一根为 1。
func decayLinear(n int) func(w []float64) float64 {
	total := float64(n) * float64(n+1) / 2
	return func(w []float64) float64 {
		return exactSumOf(n, func(i int) float64 { return float64(i+1) * w[i] }) / total
	}
}

type fit struct {
	slope, rsquare, resi float64
}

// regression 对时间序号 1..n 做最小二乘（Qlib 口径）：斜率、R² 与最新一根的残差。y 为常数时斜率、残差为 0，R² 为 NaN。
func regression(w []float64) fit {
	n := len(w)
	ym, constant := mean(w)
	xm := float64(float64(n+1) / 2)
	sxx := float64(n) * (float64(float64(n)*float64(n)) - 1) / 12
	if constant {
		return fit{slope: 0, rsquare: nan, resi: 0}
	}
	sxy := exactSumOf(n, func(i int) float64 { return (float64(i+1) - xm) * (w[i] - ym) })
	syy := exactSumOf(n, func(i int) float64 { d := w[i] - ym; return d * d })
	slope := sxy / sxx
	result := fit{slope: slope, resi: w[n-1] - (ym + float64(slope*(float64(n)-xm)))}
	if syy == 0 {
		result.rsquare = nan
	} else {
		result.rsquare = sxy * sxy / (sxx * syy)
	}
	return result
}

// covariance 是样本协方差（ddof=1），两遍法。
func covariance(x, y []float64) float64 {
	mx, _ := mean(x)
	my, _ := mean(y)
	sxy := exactSumOf(len(x), func(i int) float64 { return (x[i] - mx) * (y[i] - my) })
	return sxy / float64(len(x)-1)
}

// correlation 是皮尔逊相关系数；任一方为常数时为 NaN。
func correlation(x, y []float64) float64 {
	mx, cx := mean(x)
	my, cy := mean(y)
	if cx || cy {
		return nan
	}
	n := len(x)
	sxy := exactSumOf(n, func(i int) float64 { return (x[i] - mx) * (y[i] - my) })
	sxx := exactSumOf(n, func(i int) float64 { d := x[i] - mx; return d * d })
	syy := exactSumOf(n, func(i int) float64 { d := y[i] - my; return d * d })
	if sxx == 0 || syy == 0 {
		return nan
	}
	return sxy / math.Sqrt(sxx*syy)
}

// scaleRatioMul 精确计算 v * (num / den)，通过分离尾数与二进制指数避免中间值 num/den 提前溢出或落入次正规数区。
func scaleRatioMul(v, num, den float64) float64 {
	if v == 0 || num == 0 {
		return 0
	}
	mv, ev := math.Frexp(v)
	mn, en := math.Frexp(num)
	md, ed := math.Frexp(den)
	return math.Ldexp(mv*(mn/md), ev+en-ed)
}

// centeredDiffs 返回相对均值的偏差与最大绝对偏差，同时保证结果与窗口内元素顺序无关（满足 ops/sum.go 的并列/轮换逐位一致约定）：
//   - 当窗口极差有限时，以窗口最小值 wMin 作平移基准（顺序无关；同量级下由 Sterbenz 引理精确无舍入），
//     再在平移后的小量级上求精确均值 meanOffset（若求和超过 float64 上限则先除以 n 再求和）与偏差；
//   - 当极差溢出（例如同时含 ±1.5e308）时，退回不平移直接求均值（溢出时同样先除以 n 再求和）。
//
// 返回值 ok 为假表示均值或偏差溢出/非法。
func centeredDiffs(w []float64) (meanOffset, anchor float64, shifted bool, scale float64, ok bool) {
	wMin, wMax := w[0], w[0]
	for _, v := range w[1:] {
		if v < wMin {
			wMin = v
		}
		if v > wMax {
			wMax = v
		}
	}
	n := float64(len(w))
	if !math.IsInf(wMax-wMin, 0) && !math.IsNaN(wMax-wMin) {
		anchor = wMin
		sum := exactSumOf(len(w), func(i int) float64 { return w[i] - anchor })
		if math.IsInf(sum, 0) || math.IsNaN(sum) {
			meanOffset = exactSumOf(len(w), func(i int) float64 { return (w[i] - anchor) / n })
		} else {
			meanOffset = sum / n
		}
		if math.IsNaN(meanOffset) || math.IsInf(meanOffset, 0) {
			return 0, 0, false, 0, false
		}
		for _, v := range w {
			if a := math.Abs((v - anchor) - meanOffset); a > scale {
				scale = a
			}
		}
		return meanOffset, anchor, true, scale, !math.IsNaN(scale) && !math.IsInf(scale, 0)
	}
	// 极差超过 float64 上限时（如同时含 ±1.2e308），统一先除以 n 再精确求和，保证正负混合输入也不因顺序提前溢出。
	m := exactSumOf(len(w), func(i int) float64 { return w[i] / n })
	if math.IsNaN(m) || math.IsInf(m, 0) {
		return 0, 0, false, 0, false
	}
	for _, v := range w {
		if a := math.Abs(v - m); a > scale {
			scale = a
		}
	}
	return m, 0, false, scale, !math.IsNaN(scale) && !math.IsInf(scale, 0)
}

// rollingOLS 计算窗口内 y 对 x 的带截距最小二乘回归斜率 beta 与当期残差 resid：
//   - 采用窗口最小值 wMin 平移 + 精确求和两遍中心化，再计算 Σ(dx·dy)/Σ(dx²)，兼顾滑窗轮换逐位一致与大均值小方差精度；
//   - 残差采用等价中心化形式 dy_t - beta * dx_t（缩放分支下直接由无量纲斜率计算，保持对 x 尺度的严格不变性，避免跨量级溢出/次正规退化）；
//   - 当 x 为常数或 Var(x) == 0 时（含 x、y 均为常数）返回 NaN；
//   - 当 y 为常数且 x 非退化时，斜率与残差精确为 0。
func rollingOLS(y, x []float64) (beta, resid float64) {
	if allEqual(x) {
		return nan, nan
	}
	mxOff, xAnchor, xShifted, scaleX, okX := centeredDiffs(x)
	if !okX || scaleX == 0 {
		return nan, nan
	}
	if allEqual(y) {
		return 0, 0
	}
	myOff, yAnchor, yShifted, scaleY, okY := centeredDiffs(y)
	if !okY {
		return nan, nan
	}
	if scaleY == 0 {
		return 0, 0
	}
	dxAt := func(i int) float64 {
		if xShifted {
			return (x[i] - xAnchor) - mxOff
		}
		return x[i] - mxOff
	}
	dyAt := func(i int) float64 {
		if yShifted {
			return (y[i] - yAnchor) - myOff
		}
		return y[i] - myOff
	}
	n := len(x)
	if scaleX >= 1e150 || scaleY >= 1e150 || scaleX <= 1e-150 || scaleY <= 1e-150 {
		sxx := exactSumOf(n, func(i int) float64 {
			d := dxAt(i) / scaleX
			return d * d
		})
		if sxx == 0 || math.IsNaN(sxx) || math.IsInf(sxx, 0) {
			return nan, nan
		}
		sxy := exactSumOf(n, func(i int) float64 {
			return (dxAt(i) / scaleX) * (dyAt(i) / scaleY)
		})
		normBeta := factorexpr.Finite(sxy / sxx)
		if math.IsNaN(normBeta) {
			return nan, nan
		}
		beta = factorexpr.Finite(scaleRatioMul(normBeta, scaleY, scaleX))
		// 残差对 x 的尺度严格不变：直接用无量纲 normBeta 在 scaleY 尺度下合成，避免 beta 溢出或下溢污染有限残差。
		normResid := dyAt(n-1)/scaleY - float64(normBeta*(dxAt(n-1)/scaleX))
		resid = factorexpr.Finite(scaleY * normResid)
		return beta, resid
	}
	sxx := exactSumOf(n, func(i int) float64 {
		d := dxAt(i)
		return d * d
	})
	if sxx == 0 || math.IsNaN(sxx) || math.IsInf(sxx, 0) {
		return nan, nan
	}
	sxy := exactSumOf(n, func(i int) float64 {
		return dxAt(i) * dyAt(i)
	})
	beta = factorexpr.Finite(sxy / sxx)
	if math.IsNaN(beta) {
		return nan, nan
	}
	resid = factorexpr.Finite(dyAt(n-1) - float64(beta*dxAt(n-1)))
	return beta, resid
}

func regBeta(y, x []float64) float64 {
	beta, _ := rollingOLS(y, x)
	return beta
}

func regResid(y, x []float64) float64 {
	_, resid := rollingOLS(y, x)
	return resid
}

// quantileLinear 是排好序的窗口的 q 分位数，线性插值（pandas interpolation="linear"）。
func quantileLinear(sorted []float64, q float64) float64 {
	position := float64(q * float64(len(sorted)-1))
	lo := int(math.Floor(position))
	hi := int(math.Ceil(position))
	low, high := sorted[lo], sorted[hi]
	return low + float64((high-low)*(position-float64(lo)))
}

// median 是排好序的窗口的中位数；偶数个时取中间两个的平均（pandas rolling median 的写法）。
func median(sorted []float64) float64 {
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

// sortedWindow 维护窗口内非 NaN 值的有序多重集合，随输出点逐个移入、移出。分位数只取决于窗口内值的多重集合，
// 与从哪里开始维护无关，所以仍满足只依赖窗口的要求；窗口含 NaN 时输出 NaN。
func sortedWindow(n int, fn func(sorted []float64) float64) SeriesKernel {
	return func(out []float64, outStart int, in []Series) {
		x := in[0]
		window := newSortedWindow(x, outStart, n)
		for i := range out {
			if i > 0 {
				window.slide(x, outStart+i, n)
			}
			if window.nans > 0 {
				out[i] = nan
				continue
			}
			out[i] = factorexpr.Finite(fn(window.sorted))
		}
	}
}

// sortedValues 是一个窗口里非 NaN 值的有序多重集合与 NaN 个数。
type sortedValues struct {
	sorted []float64
	nans   int
}

// newSortedWindow 收集以 outStart 结尾、长度为 n 的第一个窗口：一次性收集、排序（O(w log w)）；逐个插入在常数输入时
// 每次都插在最前面，是 O(w²)。−0 归一成 +0，移出时按值查找才不会删错。
func newSortedWindow(x Series, outStart, n int) *sortedValues {
	window := &sortedValues{sorted: make([]float64, 0, n)}
	for t := outStart - n + 1; t <= outStart; t++ {
		if v := x.At(t); math.IsNaN(v) {
			window.nans++
		} else {
			window.sorted = append(window.sorted, v+0)
		}
	}
	sort.Float64s(window.sorted)
	return window
}

// slide 把窗口推进到以 t 结尾：移出 t−n，移入 t。
func (w *sortedValues) slide(x Series, t, n int) {
	if v := x.At(t - n); math.IsNaN(v) {
		w.nans--
	} else {
		v += 0
		i := sort.SearchFloat64s(w.sorted, v)
		w.sorted = append(w.sorted[:i], w.sorted[i+1:]...)
	}
	if v := x.At(t); math.IsNaN(v) {
		w.nans++
	} else {
		v += 0
		i := sort.SearchFloat64s(w.sorted, v)
		w.sorted = append(w.sorted, 0)
		copy(w.sorted[i+1:], w.sorted[i:])
		w.sorted[i] = v
	}
}

// truncatedSmoothing 是截断到 k 根的指数平滑（设计第 5 节）：
// y_t = (1−α)^(K−1)·x_{t−K+1} + Σ_{j=0}^{K−2} α(1−α)^j·x_{t−j}，等价于在 [t−K+1, t] 上以 x_{t−K+1} 为初值递推。
// 权重在准备内核时算好，求和从最老到最新、固定顺序。
func truncatedSmoothing(alpha float64, k int) SeriesKernel {
	weights := make([]float64, k) // weights[i] 对应窗口第 i 个值（0 为最老）
	decay := 1.0
	for j := 0; j < k-1; j++ { // j = 0 是最新一根
		weights[k-1-j] = alpha * decay
		decay *= 1 - alpha
	}
	weights[0] = decay // (1−α)^(K−1)
	return windowed(k, func(w []float64) float64 {
		return exactSumOf(k, func(i int) float64 { return weights[i] * w[i] })
	})
}
