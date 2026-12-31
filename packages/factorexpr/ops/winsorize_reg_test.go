package ops

import (
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/mooyang-code/moox/packages/factorexpr"
)

func assertCloseOrNaN(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.IsNaN(want) {
		if !math.IsNaN(got) {
			t.Fatalf("%s = %.15g, want NaN", label, got)
		}
		return
	}
	if math.IsNaN(got) {
		t.Fatalf("%s = NaN, want %.15g", label, want)
	}
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %.15g, want %.15g (diff=%.3e > tol=%.3e)", label, got, want, math.Abs(got-want), tol)
	}
}

func refBigOLS(y, x []float64) (beta, resid float64) {
	if hasNaN(y) || hasNaN(x) || len(x) < 2 {
		return nan, nan
	}
	if allEqual(x) {
		return nan, nan
	}
	mx, my := bigMean(x), bigMean(y)
	sxx := bigSum(len(x), func(i int) *big.Float {
		dx := new(big.Float).SetPrec(precision).Sub(bigFloat(x[i]), mx)
		return dx.Mul(dx, dx)
	})
	if sxx.Sign() == 0 {
		return nan, nan
	}
	if allEqual(y) {
		return 0, 0
	}
	sxy := bigSum(len(x), func(i int) *big.Float {
		dx := new(big.Float).SetPrec(precision).Sub(bigFloat(x[i]), mx)
		dy := new(big.Float).SetPrec(precision).Sub(bigFloat(y[i]), my)
		return dx.Mul(dx, dy)
	})
	bBig := new(big.Float).SetPrec(precision).Quo(sxy, sxx)
	dxLast := new(big.Float).SetPrec(precision).Sub(bigFloat(x[len(x)-1]), mx)
	dyLast := new(big.Float).SetPrec(precision).Sub(bigFloat(y[len(y)-1]), my)
	pred := new(big.Float).SetPrec(precision).Mul(bBig, dxLast)
	rBig := new(big.Float).SetPrec(precision).Sub(dyLast, pred)
	return factorexpr.Finite(toFloat(bBig)), factorexpr.Finite(toFloat(rBig))
}

func refBigWinsorize(values []float64, k float64) []float64 {
	out := make([]float64, len(values))
	for i := range out {
		out[i] = nan
	}
	var idx []int
	var validVals []float64
	for i, v := range values {
		if !math.IsNaN(v) {
			idx = append(idx, i)
			validVals = append(validVals, v)
		}
	}
	if len(idx) == 0 {
		return out
	}
	if len(idx) < 2 || allEqual(validVals) {
		for _, i := range idx {
			out[i] = values[i]
		}
		return out
	}
	m := bigMean(validVals)
	m2 := bigMoment(validVals, 2)
	vBig := new(big.Float).SetPrec(precision).Quo(m2, bigFloat(float64(len(idx)-1)))
	sdBig := new(big.Float).SetPrec(precision).Sqrt(vBig)
	if sdBig.Sign() == 0 {
		for _, i := range idx {
			out[i] = values[i]
		}
		return out
	}
	half := new(big.Float).SetPrec(precision).Mul(bigFloat(k), sdBig)
	lo := new(big.Float).SetPrec(precision).Sub(m, half)
	hi := new(big.Float).SetPrec(precision).Add(m, half)
	for _, i := range idx {
		v := bigFloat(values[i])
		if v.Cmp(lo) < 0 {
			out[i] = factorexpr.Finite(toFloat(lo))
		} else if v.Cmp(hi) > 0 {
			out[i] = factorexpr.Finite(toFloat(hi))
		} else {
			out[i] = values[i]
		}
	}
	return out
}

func TestWinsorizeExactAndBoundaries(t *testing.T) {
	runWin := func(op string, k float64, x, g []float64) ([]float64, string) {
		kernel := CrossKernel(op, []float64{k}, "")
		if kernel == nil {
			t.Fatalf("%s has no kernel", op)
		}
		subs := make([]string, len(x))
		for i := range subs {
			subs[i] = fmt.Sprintf("S%04d", i)
		}
		out := make([]float64, len(x))
		for i := range out {
			out[i] = 99999
		}
		reason := kernel(Section{Args: [][]float64{x}, Group: g, Subjects: subs}, out)
		return out, reason
	}

	// 1. 截断离群值（12 个样本含 1 个极端正离群值，确保超过 μ + 3σ）
	x := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 200}
	got, reason := runWin("cs_winsorize", 3.0, x, nil)
	if reason != "" {
		t.Fatalf("unexpected reason %q", reason)
	}
	want := refBigWinsorize(x, 3.0)
	if !(want[11] < x[11]) {
		t.Fatalf("setup error: outlier %.4f was not clipped (want=%.4f)", x[11], want[11])
	}
	expectRow(t, "cs_winsorize outlier", got, want)

	// 2. ddof=1 vs ddof=0 精确区分边界：
	//    对 [0,...,0,100]，最大样本 z 分数为 (n-1)/sqrt(n)：
	//    n=10 时为 9/sqrt(10)=2.846 < 3（ddof=1 不截断，ddof=0 时 sqrt(9)=3.0 恰达 3）；
	//    n=11 时为 10/sqrt(11)=3.015 > 3（ddof=1 必须截断）。
	t.Run("ddof1_exact_boundary_n10_vs_n11", func(t *testing.T) {
		n10 := []float64{0, 0, 0, 0, 0, 0, 0, 0, 0, 100}
		got10, _ := runWin("cs_winsorize", 3.0, n10, nil)
		expectRow(t, "n=10 unclipped under ddof=1", got10, n10)

		n11 := []float64{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 100}
		got11, _ := runWin("cs_winsorize", 3.0, n11, nil)
		want11 := refBigWinsorize(n11, 3.0)
		if !(got11[10] < 100.0) {
			t.Fatalf("n=11 outlier should be clipped under ddof=1, got %v", got11[10])
		}
		expectRow(t, "n=11 clipped under ddof=1", got11, want11)
	})

	// 3. 单样本截面、常数截面、全 NaN 截面、混合 NaN 截面、大均值小方差
	for _, tc := range []struct {
		name string
		vals []float64
		k    float64
	}{
		{"single", []float64{42.5}, 3},
		{"single_with_nan", []float64{nan, 42.5, nan}, 3},
		{"constant", []float64{7.25, 7.25, 7.25, 7.25}, 3},
		{"all_nan", []float64{nan, nan, nan}, 3},
		{"mixed_nan_tight_k", []float64{1, 2, nan, 3, 4, 100}, 1.0},
		{"big_mean_small_var", []float64{1e9 + 1, 1e9 + 2, 1e9 + 3, 1e9 + 4, 1e9 + 5, 1e9 + 6, 1e9 + 7, 1e9 + 8, 1e9 + 9, 1e9 + 10, 1e9 + 11, 1e9 + 500}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gOut, gReason := runWin("cs_winsorize", tc.k, tc.vals, nil)
			if gReason != "" {
				t.Fatalf("unexpected reason %q", gReason)
			}
			expectRow(t, tc.name, gOut, refBigWinsorize(tc.vals, tc.k))
		})
	}

	// 4. 极大/极小量级（1e200 与 1e-200）、极差溢出非平移分支、接近 MaxFloat64 顺序无关与 k*sd 溢出
	t.Run("extreme_scales_and_overflow_fallback", func(t *testing.T) {
		huge := []float64{1e200, 2e200, 3e200, 4e200, 5e200, 6e200, 7e200, 8e200, 9e200, 10e200, 11e200, 300e200}
		gotHuge, _ := runWin("cs_winsorize", 3.0, huge, nil)
		wantHuge := refBigWinsorize(huge, 3.0)
		for i := range wantHuge {
			assertCloseOrNaN(t, fmt.Sprintf("huge[%d]", i), gotHuge[i], wantHuge[i], 1e-12*math.Abs(wantHuge[i]))
		}

		tiny := []float64{1e-200, 2e-200, 3e-200, 4e-200, 5e-200, 6e-200, 7e-200, 8e-200, 9e-200, 10e-200, 11e-200, 300e-200}
		gotTiny, _ := runWin("cs_winsorize", 3.0, tiny, nil)
		wantTiny := refBigWinsorize(tiny, 3.0)
		for i := range wantTiny {
			assertCloseOrNaN(t, fmt.Sprintf("tiny[%d]", i), gotTiny[i], wantTiny[i], 1e-12*math.Abs(wantTiny[i]))
		}

		// 极差溢出（wMax - wMin == +Inf）触发 centeredDiffs 非平移分支，且正负混合和可能随顺序溢出，
		// 统一走 w[i]/n 精确求和后仍应与排列顺序无关并准确截断。
		spanOverflow := []float64{1.2e308, 1.2e308, -1.2e308, -1.2e308, 0}
		spanPerm := []float64{1.2e308, -1.2e308, 1.2e308, -1.2e308, 0}
		gotSpan, _ := runWin("cs_winsorize", 0.5, spanOverflow, nil)
		gotSpanPerm, _ := runWin("cs_winsorize", 0.5, spanPerm, nil)
		wantSpan := refBigWinsorize(spanOverflow, 0.5)
		for i := range wantSpan {
			assertCloseOrNaN(t, fmt.Sprintf("spanOverflow[%d]", i), gotSpan[i], wantSpan[i], 1e-12*math.Max(1, math.Abs(wantSpan[i])))
		}
		if math.Float64bits(gotSpan[0]) != math.Float64bits(gotSpanPerm[0]) || math.Float64bits(gotSpan[2]) != math.Float64bits(gotSpanPerm[1]) {
			t.Fatalf("spanOverflow order mismatch: %v vs %v", gotSpan, gotSpanPerm)
		}

		// 两元素 [-1.5e308, 1.5e308] 配 k=0.5：sd 约 2.12e308 超出 float64，但 k*sd 约 1.06e308 有限且应精确截断。
		sdOverflowFiniteHalf := []float64{-1.5e308, 1.5e308}
		gotHalf, _ := runWin("cs_winsorize", 0.5, sdOverflowFiniteHalf, nil)
		wantHalf := refBigWinsorize(sdOverflowFiniteHalf, 0.5)
		for i := range wantHalf {
			assertCloseOrNaN(t, fmt.Sprintf("sdOverflowFiniteHalf[%d]", i), gotHalf[i], wantHalf[i], 1e-12*math.Abs(wantHalf[i]))
		}

		// 接近 MaxFloat64 时，[1.7e308, 0, 0] 与 [0, 0, 1.7e308] 以及 [1.7e308, 1.7e308, 0] 与 [0, 1.7e308, 1.7e308]
		// 均须顺序无关并与 256 位参考一致。
		a1, _ := runWin("cs_winsorize", 1.1, []float64{1.7e308, 0, 0}, nil)
		a2, _ := runWin("cs_winsorize", 1.1, []float64{0, 0, 1.7e308}, nil)
		wantA1 := refBigWinsorize([]float64{1.7e308, 0, 0}, 1.1)
		assertCloseOrNaN(t, "nearMax order A1", a1[0], wantA1[0], 1e-12*math.Abs(wantA1[0]))
		if math.Float64bits(a1[0]) != math.Float64bits(a2[2]) {
			t.Fatalf("nearMax order mismatch: %g vs %g", a1[0], a2[2])
		}
		b1, _ := runWin("cs_winsorize", 1.1, []float64{1.7e308, 1.7e308, 0}, nil)
		b2, _ := runWin("cs_winsorize", 1.1, []float64{0, 1.7e308, 1.7e308}, nil)
		wantB1 := refBigWinsorize([]float64{1.7e308, 1.7e308, 0}, 1.1)
		assertCloseOrNaN(t, "nearMax sum overflow B1", b1[2], wantB1[2], 1e-12*math.Abs(wantB1[0]))
		if math.Float64bits(b1[2]) != math.Float64bits(b2[0]) {
			t.Fatalf("nearMax sum overflow order mismatch: %g vs %g", b1[2], b2[0])
		}

		// k*sd 溢出为 +Inf 时，所有有限值都在 (-Inf, +Inf) 内，应原样保留而非变 NaN。
		nearMax := []float64{-1e307, 1e307, 0}
		gotNearMax, _ := runWin("cs_winsorize", 50.0, nearMax, nil)
		for i := range nearMax {
			assertCloseOrNaN(t, fmt.Sprintf("nearMax[%d]", i), gotNearMax[i], nearMax[i], 0)
		}
	})

	// 5. gs_winsorize：多组、-0/+0 同组、组内混合 NaN、单样本组、常值组、全 NaN 组、g=NaN
	t.Run("gs_winsorize_groups", func(t *testing.T) {
		g := []float64{
			0, math.Copysign(0, -1), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, // 组 0：12 有效 + 1 NaN（含离群值）
			1,    // 组 1：单样本组
			2, 2, // 组 2：常值组
			3, 3, // 组 3：1 有效 + 1 NaN
			4, 4, // 组 4：全 NaN 组
			nan, // g = NaN
		}
		vals := []float64{
			1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 200, nan,
			9.5,
			4.0, 4.0,
			8.0, nan,
			nan, nan,
			5.5,
		}
		gotG, rsn := runWin("gs_winsorize", 3.0, vals, g)
		if rsn != "" {
			t.Fatalf("unexpected reason %q", rsn)
		}
		want0 := refBigWinsorize(vals[:13], 3.0)
		wantG := append([]float64{}, want0...)
		wantG = append(wantG,
			9.5,      // 单样本组保留原值
			4.0, 4.0, // 常值组保留原值
			8.0, nan, // 1 有效 + 1 NaN：有效保留原值，NaN 保持 NaN
			nan, nan, // 全 NaN 组
			nan, // g=NaN 输出 NaN
		)
		expectRow(t, "gs_winsorize groups", gotG, wantG)
	})

	// 6. gs_winsorize 1000 组正常 vs 1001 组超限返回 gs_too_many_groups 且整截面为 NaN
	t.Run("gs_winsorize_max_groups_boundary", func(t *testing.T) {
		for _, count := range []int{MaxGroups, MaxGroups + 1} {
			vals := make([]float64, count)
			grps := make([]float64, count)
			for i := 0; i < count; i++ {
				vals[i] = float64(i + 1)
				grps[i] = float64(i + 1)
			}
			gotM, rsn := runWin("gs_winsorize", 3.0, vals, grps)
			if count == MaxGroups {
				if rsn != "" {
					t.Fatalf("count=%d unexpected reason %q", count, rsn)
				}
				expectRow(t, "1000 single-member groups", gotM, vals)
			} else {
				if rsn != ReasonTooManyGroups {
					t.Fatalf("count=%d reason = %q, want %q", count, rsn, ReasonTooManyGroups)
				}
				for i, v := range gotM {
					if !math.IsNaN(v) {
						t.Fatalf("count=%d out[%d] = %v, want NaN", count, i, v)
					}
				}
			}
		}
	})
}

func TestRollingOLSExactAndPrecision(t *testing.T) {
	// 1. 手算精确解：y = [7, 9, 11, 14], x = [1, 2, 3, 4] -> beta = 2.3, resid = 0.3
	b, r := rollingOLS([]float64{7, 9, 11, 14}, []float64{1, 2, 3, 4})
	assertCloseOrNaN(t, "hand beta", b, 2.3, 1e-14)
	assertCloseOrNaN(t, "hand resid", r, 0.3, 1e-14)

	// 2. n=2 最小窗口：两点直线精确拟合，残差为 0
	b, r = rollingOLS([]float64{10, 16}, []float64{2, 5})
	assertCloseOrNaN(t, "n=2 beta", b, 2.0, 1e-14)
	assertCloseOrNaN(t, "n=2 resid", r, 0.0, 1e-14)

	// 3. y 常数 + x 非常数 -> beta=0, resid=0；x 常数（含两者皆常数） -> NaN, NaN
	b, r = rollingOLS([]float64{5, 5, 5, 5}, []float64{1, 2, 3, 4})
	assertCloseOrNaN(t, "const y beta", b, 0, 0)
	assertCloseOrNaN(t, "const y resid", r, 0, 0)
	b, r = rollingOLS([]float64{1, 2, 3, 4}, []float64{9, 9, 9, 9})
	assertCloseOrNaN(t, "const x beta", b, nan, 0)
	assertCloseOrNaN(t, "const x resid", r, nan, 0)
	b, r = rollingOLS([]float64{5, 5, 5, 5}, []float64{9, 9, 9, 9})
	assertCloseOrNaN(t, "both const beta", b, nan, 0)
	assertCloseOrNaN(t, "both const resid", r, nan, 0)

	// 4. 大均值小方差（1e9 + O(1) 与 1e12 + O(1)）对比 256 位高精度参考，验证无大数相消
	for _, base := range []float64{1e9, 1e12} {
		x := make([]float64, 20)
		y := make([]float64, 20)
		for i := range x {
			dx := float64(i) * 0.5
			x[i] = base + dx
			y[i] = 2*base + 3.25*dx + 0.01*math.Sin(float64(i*3+1))
		}
		gotB, gotR := rollingOLS(y, x)
		wantB, wantR := refBigOLS(y, x)
		assertCloseOrNaN(t, fmt.Sprintf("base=%g beta", base), gotB, wantB, 1e-12*math.Max(1, math.Abs(wantB)))
		assertCloseOrNaN(t, fmt.Sprintf("base=%g resid", base), gotR, wantR, 1e-12*math.Max(1, math.Abs(wantR)))
	}

	// 5. 同量级与跨量级极端缩放（1e±200、y~1e-200 vs x~1e200、y~1e160 vs x~1e-160、y~1e-160 vs x~1e160）
	//    残差严格保持对 x 尺度不变，beta 溢出不污染有限残差，且不落入次正规数精度退化区。
	for _, scale := range []float64{1e200, 1e-200} {
		x := []float64{1 * scale, 2 * scale, 3 * scale, 4 * scale, 5 * scale}
		y := []float64{2.5 * scale, 4.5 * scale, 6.5 * scale, 8.5 * scale, 11.5 * scale}
		gotB, gotR := rollingOLS(y, x)
		wantB, wantR := refBigOLS(y, x)
		assertCloseOrNaN(t, fmt.Sprintf("scale=%g beta", scale), gotB, wantB, 1e-12*math.Max(1, math.Abs(wantB)))
		assertCloseOrNaN(t, fmt.Sprintf("scale=%g resid", scale), gotR, wantR, 1e-12*math.Max(scale, math.Abs(wantR)))
	}
	t.Run("cross_scale_resid_invariance", func(t *testing.T) {
		// 5a. 严格共线但 y~1e-200、x~1e200：beta 下溢为 0，残差必须精确为 0（而非 1.5e-200）。
		bCol, rCol := rollingOLS(
			[]float64{1e-200, 2e-200, 3e-200, 4e-200},
			[]float64{1e200, 2e200, 3e200, 4e200},
		)
		assertCloseOrNaN(t, "collinear underflow beta", bCol, 0, 1e-300)
		assertCloseOrNaN(t, "collinear underflow resid", rCol, 0, 1e-212)

		// 5b. y~1e160、x~1e-160：beta 溢出为 NaN，但有限残差 1.5e159 必须精确返回。
		yBig := []float64{1e160, 2e160, 3e160, 4.5e160}
		xSmall := []float64{1e-160, 2e-160, 3e-160, 4e-160}
		bOvf, rOvf := rollingOLS(yBig, xSmall)
		wantBOvf, wantROvf := refBigOLS(yBig, xSmall)
		assertCloseOrNaN(t, "beta overflow", bOvf, wantBOvf, 0)
		assertCloseOrNaN(t, "finite resid when beta overflows", rOvf, wantROvf, 1e-12*math.Abs(wantROvf))

		// 5c. y~1e-160、x~1e160：scaleY/scaleX ~ 1e-320 落入次正规数区，残差仍须达到 < 1e-12 相对精度。
		ySmall := []float64{1e-160, 2e-160, 3e-160, 4.5e-160}
		xBig := []float64{1e160, 2e160, 3e160, 4e160}
		_, rSub := rollingOLS(ySmall, xBig)
		_, wantRSub := refBigOLS(ySmall, xBig)
		assertCloseOrNaN(t, "subnormal-ratio resid precision", rSub, wantRSub, 1e-12*math.Abs(wantRSub))

		// 5c2. scaleY/scaleX 单独计算会溢出（1e109 / 1e-200 = +Inf），但 normBeta*(scaleY/scaleX) 有限，
		// 守护 scaleRatioMul 不可退化为 normBeta * (scaleY / scaleX)。
		yMid := []float64{1e109, 1e109 + 1e106, 1e109 + 2e106, 1e109 + 3e106, 1e109 + 1e109}
		xTiny := []float64{1e-200, 2e-200, 3e-200, 4e-200, 1e-198}
		bScaled, rScaled := rollingOLS(yMid, xTiny)
		wantBScaled, wantRScaled := refBigOLS(yMid, xTiny)
		assertCloseOrNaN(t, "scaleRatioMul finite beta", bScaled, wantBScaled, 1e-12*math.Abs(wantBScaled))
		assertCloseOrNaN(t, "scaleRatioMul finite resid", rScaled, wantRScaled, 1e-12*math.Max(1e106, math.Abs(wantRScaled)))

		// 5d. 接近 MaxFloat64 的 x=[1.7e308, 0, 0] 与 [0, 0, 1.7e308] 必须得出有限结果。
		bNear, rNear := rollingOLS([]float64{1, 2, 3}, []float64{1.7e308, 0, 0})
		wantBNear, wantRNear := refBigOLS([]float64{1, 2, 3}, []float64{1.7e308, 0, 0})
		assertCloseOrNaN(t, "nearMax x beta", bNear, wantBNear, 1e-12*math.Max(1e-308, math.Abs(wantBNear)))
		assertCloseOrNaN(t, "nearMax x resid", rNear, wantRNear, 1e-12*math.Max(1, math.Abs(wantRNear)))
	})

	// 6. 窗口内含 NaN（同时覆盖 y 与 x 两侧注入 NaN）必返回 NaN
	betaKernel := RollingKernel("ts_reg_beta")([]int{4}, nil)
	residKernel := RollingKernel("ts_reg_resid")([]int{4}, nil)
	ySeq := []float64{1, 2, 3, 4, nan, 6, 7, 8, 9, 11, 13, 14, 16}
	xSeq := []float64{2, 4, 5, 7, 8, 9, 10, 11, nan, 14, 15, 17, 19}
	outB, outR := make([]float64, len(ySeq)-3), make([]float64, len(ySeq)-3)
	betaKernel(outB, 3, []Series{{Data: ySeq}, {Data: xSeq}})
	residKernel(outR, 3, []Series{{Data: ySeq}, {Data: xSeq}})
	for i := range outB {
		tm := 3 + i
		wb, wr := refBigOLS(ySeq[tm-3:tm+1], xSeq[tm-3:tm+1])
		assertCloseOrNaN(t, fmt.Sprintf("tm=%d beta", tm), outB[i], wb, 1e-12)
		assertCloseOrNaN(t, fmt.Sprintf("tm=%d resid", tm), outR[i], wr, 1e-12)
	}
}

// TestOrderInvarianceCyclicWindows 守护 ops/sum.go 的核心约定：
// 内容相同、顺序轮换的窗口/截面必须得出逐位相同的 beta 与 winsorize 边界，确保 ts_rank/cs_rank 保住并列。
func TestOrderInvarianceCyclicWindows(t *testing.T) {
	rng := rand.New(rand.NewSource(20261231))
	for trial := 0; trial < 500; trial++ {
		n := 3 + rng.Intn(18)
		baseX := math.Pow(10, float64(rng.Intn(10)))
		baseY := math.Pow(10, float64(rng.Intn(10)))
		x := make([]float64, n)
		y := make([]float64, n)
		for i := 0; i < n; i++ {
			x[i] = baseX + rng.NormFloat64()*0.5
			y[i] = baseY + 1.7*rng.NormFloat64()
		}
		b0, _ := rollingOLS(y, x)
		w0 := make([]float64, n)
		crossWinsorize(3.0)(x, w0)

		// 循环轮换 shift 步，确认 beta 逐位相同且 winsorize 对应元素逐位相同。
		shift := 1 + rng.Intn(n-1)
		xr := make([]float64, n)
		yr := make([]float64, n)
		for i := 0; i < n; i++ {
			xr[i] = x[(i+shift)%n]
			yr[i] = y[(i+shift)%n]
		}
		b1, _ := rollingOLS(yr, xr)
		if math.Float64bits(b0) != math.Float64bits(b1) {
			t.Fatalf("trial=%d cyclic shift=%d changed beta bits: %.17g vs %.17g", trial, shift, b0, b1)
		}
		w1 := make([]float64, n)
		crossWinsorize(3.0)(xr, w1)
		for i := 0; i < n; i++ {
			orig := w0[(i+shift)%n]
			if math.Float64bits(orig) != math.Float64bits(w1[i]) {
				t.Fatalf("trial=%d cyclic shift=%d changed winsorize[%d] bits: %.17g vs %.17g", trial, shift, i, orig, w1[i])
			}
		}
	}
}

func TestWinsorizeRandomParity256Bit(t *testing.T) {
	for seed := int64(0); seed < 200; seed++ {
		rng := rand.New(rand.NewSource(seed + 1000))
		n := 1 + rng.Intn(40)
		vals := make([]float64, n)
		base := math.Pow(10, float64(rng.Intn(10)-2))
		for i := range vals {
			if rng.Float64() < 0.1 {
				vals[i] = nan
				continue
			}
			vals[i] = base + rng.NormFloat64()*0.5
			if rng.Float64() < 0.05 {
				vals[i] += rng.NormFloat64() * 50
			}
		}
		k := 0.5 + rng.Float64()*4.5
		got := make([]float64, n)
		crossWinsorize(k)(vals, got)
		want := refBigWinsorize(vals, k)
		for i := range want {
			assertCloseOrNaN(t, fmt.Sprintf("seed=%d k=%g [%d]", seed, k, i), got[i], want[i], 1e-12*math.Max(1, math.Abs(want[i])))
		}
	}
}
