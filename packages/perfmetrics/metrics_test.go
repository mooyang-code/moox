package perfmetrics

import (
	"math"
	"testing"
	"time"
)

func assertNear(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %.10f, want %.10f (tol %.10f)", name, got, want, tol)
	}
}

func TestComputeReturnStats_NormalAndEdgeCases(t *testing.T) {
	returns := []float64{0.02, -0.01, 0.03, 0.0, -0.02, 0.04, 0.01, -0.01, 0.02, 0.01}
	stats := ComputeReturnStats(returns, 244)

	n := float64(len(returns))
	mean := 0.0
	for _, r := range returns {
		mean += r
	}
	mean /= n
	varSum, downSq := 0.0, 0.0
	for _, r := range returns {
		d := r - mean
		varSum += d * d
		if r < 0 {
			downSq += r * r
		}
	}
	std := math.Sqrt(varSum / (n - 1))
	downDev := math.Sqrt(downSq / n)
	scale := math.Sqrt(244)

	if stats.Count != 10 || stats.PositivePeriods != 6 || stats.NegativePeriods != 3 || stats.FlatPeriods != 1 {
		t.Fatalf("unexpected counts: %+v", stats)
	}
	if stats.AnnualizedVolatility == nil || stats.SharpeRatio == nil || stats.SortinoRatio == nil || stats.WinRate == nil || stats.PayoffRatio == nil {
		t.Fatalf("expected all stats populated: %+v", stats)
	}
	assertNear(t, "annualized_volatility", *stats.AnnualizedVolatility, std*scale, 1e-12)
	assertNear(t, "sharpe", *stats.SharpeRatio, (mean/std)*scale, 1e-12)
	assertNear(t, "sortino", *stats.SortinoRatio, (mean/downDev)*scale, 1e-12)
	assertNear(t, "win_rate", *stats.WinRate, 6.0/9.0, 1e-12)
	assertNear(t, "payoff", *stats.PayoffRatio, ((0.13)/6.0)/((0.04)/3.0), 1e-12)

	// ReturnTracker 增量统计与 ComputeReturnStats 完全一致，且多次 Stats() 不共享指针。
	var tracker ReturnTracker
	for _, r := range returns {
		tracker.Add(r)
	}
	if tracker.Count() != len(returns) {
		t.Fatalf("tracker.Count() = %d, want %d", tracker.Count(), len(returns))
	}
	s1 := tracker.Stats(244)
	s2 := tracker.Stats(244)
	assertNear(t, "tracker sharpe", *s1.SharpeRatio, *stats.SharpeRatio, 1e-12)
	*s1.SharpeRatio = 999
	assertNear(t, "tracker stats no alias", *s2.SharpeRatio, *stats.SharpeRatio, 1e-12)

	// periodsPerYear <= 0 / NaN / +Inf 省略年化指标，保留胜率与盈亏比。
	for _, badPY := range []float64{0, -1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		noAnn := ComputeReturnStats(returns, badPY)
		if noAnn.AnnualizedVolatility != nil || noAnn.SharpeRatio != nil || noAnn.SortinoRatio != nil {
			t.Fatalf("periodsPerYear=%v should omit annualized metrics: %+v", badPY, noAnn)
		}
		if noAnn.WinRate == nil || noAnn.PayoffRatio == nil {
			t.Fatalf("periodsPerYear=%v should keep win rate & payoff: %+v", badPY, noAnn)
		}
	}

	// 有波动但零亏损：Sharpe 有值，Sortino 与 PayoffRatio 为 nil，WinRate 为 1。
	posOnly := ComputeReturnStats([]float64{0.01, 0.02, 0.005, 0.03}, 365)
	if posOnly.SharpeRatio == nil || posOnly.AnnualizedVolatility == nil {
		t.Fatalf("positive-only with volatility should have vol & sharpe: %+v", posOnly)
	}
	if posOnly.SortinoRatio != nil || posOnly.PayoffRatio != nil {
		t.Fatalf("positive-only should omit sortino & payoff: %+v", posOnly)
	}
	if posOnly.WinRate == nil || *posOnly.WinRate != 1 {
		t.Fatalf("positive-only win rate should be 1: %+v", posOnly)
	}

	// 全负收益：WinRate == 0, PayoffRatio == 0, Sharpe < 0, Sortino < 0。
	allNeg := ComputeReturnStats([]float64{-0.01, -0.02, -0.015, -0.03}, 365)
	if allNeg.WinRate == nil || *allNeg.WinRate != 0 || allNeg.PayoffRatio == nil || *allNeg.PayoffRatio != 0 {
		t.Fatalf("all-negative win rate & payoff should be 0: %+v", allNeg)
	}
	if allNeg.SharpeRatio == nil || *allNeg.SharpeRatio >= 0 || allNeg.SortinoRatio == nil || *allNeg.SortinoRatio >= 0 {
		t.Fatalf("all-negative sharpe & sortino should be negative: %+v", allNeg)
	}

	// 全平盘与 ReturnFlatEps 内微小残差归入 FlatPeriods。
	allFlat := ComputeReturnStats([]float64{0, 5e-13, -5e-13, 0}, 365)
	if allFlat.FlatPeriods != 4 || allFlat.PositivePeriods != 0 || allFlat.NegativePeriods != 0 {
		t.Fatalf("flat counts unexpected: %+v", allFlat)
	}
	if allFlat.WinRate != nil || allFlat.PayoffRatio != nil || allFlat.SharpeRatio != nil || allFlat.SortinoRatio != nil {
		t.Fatalf("all-flat ratios should be nil: %+v", allFlat)
	}
	if allFlat.AnnualizedVolatility == nil || *allFlat.AnnualizedVolatility > 1e-10 {
		t.Fatalf("all-flat volatility unexpected: %+v", allFlat)
	}

	// Constant positive returns: zero volatility -> Sharpe & Sortino nil.
	constStats := ComputeReturnStats([]float64{0.01, 0.01, 0.01, 0.01}, 365)
	if constStats.SharpeRatio != nil || constStats.SortinoRatio != nil {
		t.Fatalf("constant returns should omit Sharpe/Sortino: %+v", constStats)
	}
	if constStats.AnnualizedVolatility == nil || *constStats.AnnualizedVolatility != 0 {
		t.Fatalf("constant returns volatility should be 0: %+v", constStats)
	}

	// Non-finite samples (NaN, +Inf, -Inf) ignored and result matches clean slice.
	dirty := ComputeReturnStats([]float64{0.02, math.NaN(), math.Inf(1), -0.01, math.Inf(-1), 0.03}, 365)
	clean := ComputeReturnStats([]float64{0.02, -0.01, 0.03}, 365)
	if dirty.Count != clean.Count || dirty.PositivePeriods != clean.PositivePeriods || dirty.NegativePeriods != clean.NegativePeriods {
		t.Fatalf("dirty counts %+v != clean %+v", dirty, clean)
	}
	assertNear(t, "dirty sharpe", *dirty.SharpeRatio, *clean.SharpeRatio, 1e-12)
	assertNear(t, "dirty sortino", *dirty.SortinoRatio, *clean.SortinoRatio, 1e-12)

	// Extreme overflow in variance / downsideSqSum / negativeSum must return nil instead of 0.
	overflowNeg := ComputeReturnStats([]float64{-1e200, -1e200, 1e100}, 365)
	if overflowNeg.AnnualizedVolatility != nil || overflowNeg.SharpeRatio != nil || overflowNeg.SortinoRatio != nil {
		t.Fatalf("overflowed variance/downside should yield nil metrics: %+v", overflowNeg)
	}
	overflowPayoff := ComputeReturnStats([]float64{-1e308, -1e308, 1.0}, 365)
	if overflowPayoff.PayoffRatio != nil {
		t.Fatalf("overflowed negativeSum should yield nil payoff: %+v", overflowPayoff)
	}

	// Empty and single sample.
	empty := ComputeReturnStats(nil, 365)
	if empty.Count != 0 || empty.WinRate != nil || empty.SharpeRatio != nil {
		t.Fatalf("empty stats unexpected: %+v", empty)
	}
	single := ComputeReturnStats([]float64{0.05}, 365)
	if single.Count != 1 || single.SharpeRatio != nil || single.AnnualizedVolatility != nil || single.WinRate == nil || *single.WinRate != 1 {
		t.Fatalf("single sample stats unexpected: %+v", single)
	}
}

func TestComputeDrawdown_SeriesAndInitial(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// 空输入与单点输入。
	emptyStats, emptyUW := ComputeDrawdown(nil)
	if emptyStats.MaxDrawdown != 0 || emptyStats.CurrentDrawdown != 0 || len(emptyUW) != 0 {
		t.Fatalf("empty drawdown unexpected: %+v %v", emptyStats, emptyUW)
	}
	singleStats, singleUW := ComputeDrawdown([]Point{{Time: base, Value: 1.5}})
	if singleStats.MaxDrawdown != 0 || singleStats.CurrentDrawdown != 0 || len(singleUW) != 1 || singleUW[0].Drawdown != 0 {
		t.Fatalf("single drawdown unexpected: %+v %v", singleStats, singleUW)
	}

	// 多波回撤：首波恢复后，再创更深且未恢复的最大回撤，旧恢复信息必须被清空。
	pts := []Point{
		{Time: base, Value: 1.0},
		{Time: base.AddDate(0, 0, 1), Value: 1.2},
		{Time: base.AddDate(0, 0, 2), Value: 0.9},  // -25% from 1.2
		{Time: base.AddDate(0, 0, 3), Value: 1.08}, // -10% from 1.2
		{Time: base.AddDate(0, 0, 4), Value: 1.2},  // recovered
		{Time: base.AddDate(0, 0, 5), Value: 1.14}, // -5% current drawdown
	}
	stats, uw := ComputeDrawdown(pts)
	assertNear(t, "max_drawdown", stats.MaxDrawdown, 0.25, 1e-12)
	assertNear(t, "current_drawdown", stats.CurrentDrawdown, 0.05, 1e-12)
	if !stats.PeakAt.Equal(base.AddDate(0, 0, 1)) || !stats.TroughAt.Equal(base.AddDate(0, 0, 2)) {
		t.Fatalf("unexpected peak/trough: %+v", stats)
	}
	if !stats.RecoveredAt.Equal(base.AddDate(0, 0, 4)) || stats.DurationPeriods != 1 || stats.RecoveryPeriods == nil || *stats.RecoveryPeriods != 2 {
		t.Fatalf("unexpected recovery stats: %+v", stats)
	}
	wantUW := []float64{0, 0, -0.25, -0.1, 0, -0.05}
	for i, w := range wantUW {
		assertNear(t, "underwater", uw[i].Drawdown, w, 1e-12)
	}

	// 追加更深且未恢复的回撤（1.2 -> 0.6 = 50%），确认恢复信息被重置。
	deeperPts := append(append([]Point(nil), pts...),
		Point{Time: base.AddDate(0, 0, 6), Value: 0.6},
		Point{Time: base.AddDate(0, 0, 7), Value: 0.9},
	)
	deeperStats, _ := ComputeDrawdown(deeperPts)
	assertNear(t, "deeper max_drawdown", deeperStats.MaxDrawdown, 0.5, 1e-12)
	if !deeperStats.PeakAt.Equal(base.AddDate(0, 0, 4)) || !deeperStats.TroughAt.Equal(base.AddDate(0, 0, 6)) || deeperStats.DurationPeriods != 2 {
		t.Fatalf("deeper peak/trough unexpected: %+v", deeperStats)
	}
	if !deeperStats.RecoveredAt.IsZero() || deeperStats.RecoveryPeriods != nil {
		t.Fatalf("unrecovered deeper drawdown must clear recovery info: %+v", deeperStats)
	}

	// 单调上涨与小于 DrawdownEps 的微扰：零回撤。
	monoStats, monoUW := ComputeDrawdown([]Point{
		{Time: base, Value: 1.0},
		{Time: base.AddDate(0, 0, 1), Value: 1.0 - 5e-13},
		{Time: base.AddDate(0, 0, 2), Value: 1.2},
	})
	if monoStats.MaxDrawdown != 0 || !monoStats.PeakAt.IsZero() || !monoStats.TroughAt.IsZero() {
		t.Fatalf("monotonic/eps drawdown should be zero: %+v", monoStats)
	}
	for i, p := range monoUW {
		if p.Drawdown != 0 {
			t.Fatalf("monoUW[%d] = %v, want 0", i, p.Drawdown)
		}
	}

	// 首点非正（0 或负）：正值出现后正常记录峰值与回撤；全负不触发伪回撤。
	zeroFirst, _ := ComputeDrawdown([]Point{
		{Time: base, Value: 0},
		{Time: base.AddDate(0, 0, 1), Value: 1.0},
		{Time: base.AddDate(0, 0, 2), Value: 0.8},
	})
	assertNear(t, "zero-first max_drawdown", zeroFirst.MaxDrawdown, 0.2, 1e-12)
	if !zeroFirst.PeakAt.Equal(base.AddDate(0, 0, 1)) || !zeroFirst.TroughAt.Equal(base.AddDate(0, 0, 2)) {
		t.Fatalf("zero-first peak/trough unexpected: %+v", zeroFirst)
	}
	allNegSeries, _ := ComputeDrawdown([]Point{
		{Time: base, Value: -1},
		{Time: base.AddDate(0, 0, 1), Value: -2},
	})
	if allNegSeries.MaxDrawdown != 0 || allNegSeries.CurrentDrawdown != 0 {
		t.Fatalf("all-negative series should have 0 drawdown: %+v", allNegSeries)
	}

	// 归零与转负（爆仓场景）。
	bankruptStats, bankruptUW := ComputeDrawdown([]Point{
		{Time: base, Value: 1.0},
		{Time: base.AddDate(0, 0, 1), Value: 1.2},
		{Time: base.AddDate(0, 0, 2), Value: 0.0},
	})
	assertNear(t, "bankrupt max_drawdown", bankruptStats.MaxDrawdown, 1.0, 1e-12)
	assertNear(t, "bankrupt uw[2]", bankruptUW[2].Drawdown, -1.0, 1e-12)
	if !bankruptStats.RecoveredAt.IsZero() || bankruptStats.RecoveryPeriods != nil {
		t.Fatalf("bankrupt should be unrecovered: %+v", bankruptStats)
	}

	// 极端溢出：极小正峰配极大负值不产出 Inf。
	extremeStats, extremeUW := ComputeDrawdown([]Point{
		{Time: base, Value: 1e-308},
		{Time: base.AddDate(0, 0, 1), Value: -1e308},
	})
	if !isFinite(extremeStats.MaxDrawdown) || !isFinite(extremeStats.CurrentDrawdown) || !isFinite(extremeUW[1].Drawdown) {
		t.Fatalf("extreme drawdown must stay finite: %+v %+v", extremeStats, extremeUW)
	}

	// FromInitial: first point drops below initial peak => PeakAt is zero, DurationPeriods = 1, 1-ULP recovery.
	fromInit, uwInit := ComputeDrawdownFromInitial(1.0, []Point{
		{Time: base, Value: 0.9},
		{Time: base.AddDate(0, 0, 1), Value: 1.0 - 5e-13},
	})
	assertNear(t, "init max_drawdown", fromInit.MaxDrawdown, 0.1, 1e-12)
	if !fromInit.PeakAt.IsZero() || !fromInit.TroughAt.Equal(base) || fromInit.DurationPeriods != 1 {
		t.Fatalf("unexpected initial drop stats: %+v", fromInit)
	}
	if !fromInit.RecoveredAt.Equal(base.AddDate(0, 0, 1)) || fromInit.RecoveryPeriods == nil || *fromInit.RecoveryPeriods != 1 {
		t.Fatalf("expected 1-ULP recovery: %+v", fromInit)
	}
	assertNear(t, "init uw[0]", uwInit[0].Drawdown, -0.1, 1e-12)
	assertNear(t, "init uw[1]", uwInit[1].Drawdown, 0, 1e-12)

	// NewDrawdownTracker 遇到 NaN / +Inf initialPeak 退化为首点为峰，不卡死也不产生伪 100% 回撤。
	for _, badInit := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		st, _ := ComputeDrawdownFromInitial(badInit, []Point{
			{Time: base, Value: 1.0},
			{Time: base.AddDate(0, 0, 1), Value: 0.8},
			{Time: base.AddDate(0, 0, 2), Value: 1.1},
		})
		assertNear(t, "bad initialPeak max_drawdown", st.MaxDrawdown, 0.2, 1e-12)
		if !st.PeakAt.Equal(base) || !st.TroughAt.Equal(base.AddDate(0, 0, 1)) || !st.RecoveredAt.Equal(base.AddDate(0, 0, 2)) {
			t.Fatalf("bad initialPeak=%v stats unexpected: %+v", badInit, st)
		}
	}

	// Add 遇到首点/中间点为 NaN / Inf 时跳过且不破坏状态。
	withNaN, withNaNUW := ComputeDrawdown([]Point{
		{Time: base, Value: math.NaN()},
		{Time: base.AddDate(0, 0, 1), Value: 1.0},
		{Time: base.AddDate(0, 0, 2), Value: math.Inf(1)},
		{Time: base.AddDate(0, 0, 3), Value: 0.75},
		{Time: base.AddDate(0, 0, 4), Value: math.NaN()},
	})
	assertNear(t, "withNaN max_drawdown", withNaN.MaxDrawdown, 0.25, 1e-12)
	assertNear(t, "withNaN uw[0]", withNaNUW[0].Drawdown, 0, 1e-12)
	assertNear(t, "withNaN uw[4] keeps prev dd", withNaNUW[4].Drawdown, -0.25, 1e-12)

	// Stats() 返回的 RecoveryPeriods 指针深拷贝，外部改写不污染 tracker。
	tracker := NewSeriesDrawdownTracker()
	tracker.Add(base, 1.0)
	tracker.Add(base.AddDate(0, 0, 1), 0.8)
	tracker.Add(base.AddDate(0, 0, 2), 1.0)
	st1 := tracker.Stats()
	if st1.RecoveryPeriods == nil || *st1.RecoveryPeriods != 1 {
		t.Fatalf("expected recovery periods 1: %+v", st1)
	}
	*st1.RecoveryPeriods = 999
	st2 := tracker.Stats()
	if st2.RecoveryPeriods == nil || *st2.RecoveryPeriods != 1 {
		t.Fatalf("tracker RecoveryPeriods mutated via alias: %+v", st2)
	}
}

func TestPointReturnsAnnualizedAndCalmar(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Empty and single.
	if got := PointReturns(nil); got != nil {
		t.Fatalf("PointReturns(nil) = %v, want nil", got)
	}
	if got := PointReturns([]Point{{Time: base, Value: 1}}); got != nil {
		t.Fatalf("PointReturns(single) = %v, want nil", got)
	}

	// Normal + skipped invalid pairs (prev <= 0, NaN, Inf, ratio overflow).
	pts := []Point{
		{Time: base, Value: 1.0},
		{Time: base.AddDate(0, 0, 1), Value: 1.1},
		{Time: base.AddDate(0, 0, 2), Value: 0.99},
		{Time: base.AddDate(0, 0, 3), Value: 0},
		{Time: base.AddDate(0, 0, 4), Value: 1.0},
		{Time: base.AddDate(0, 0, 5), Value: math.NaN()},
		{Time: base.AddDate(0, 0, 6), Value: math.Inf(1)},
		{Time: base.AddDate(0, 0, 7), Value: 1e-308},
		{Time: base.AddDate(0, 0, 8), Value: 1e308},
	}
	rets := PointReturns(pts)
	// Valid transitions: 1.0->1.1 (+0.1), 1.1->0.99 (-0.1), 0.99->0 (-1.0); others skipped.
	if len(rets) != 3 {
		t.Fatalf("len(rets)=%d (%v), want 3", len(rets), rets)
	}
	assertNear(t, "ret[0]", rets[0], 0.1, 1e-12)
	assertNear(t, "ret[1]", rets[1], -0.1, 1e-12)
	assertNear(t, "ret[2]", rets[2], -1.0, 1e-12)

	// AnnualizedReturn normal & edge cases (including NaN / +Inf periodsPerYear).
	ann := AnnualizedReturn(0.21, 2, 2)
	if ann == nil {
		t.Fatalf("expected annualized return")
	}
	assertNear(t, "ann", *ann, 0.21, 1e-12)

	invalidAnnCases := []struct {
		totalReturn    float64
		periods        int
		periodsPerYear float64
	}{
		{0.1, 0, 365},
		{0.1, -5, 365},
		{0.1, 10, 0},
		{0.1, 10, -365},
		{0.0, 10, math.NaN()},
		{0.0, 10, math.Inf(1)},
		{-0.5, 10, math.Inf(1)},
		{0.1, 10, math.Inf(-1)},
		{-1.0, 10, 365},
		{-1.5, 10, 365},
		{math.NaN(), 10, 365},
		{math.Inf(1), 10, 365},
		{1e10, 10, 365},
	}
	for _, tc := range invalidAnnCases {
		if got := AnnualizedReturn(tc.totalReturn, tc.periods, tc.periodsPerYear); got != nil {
			t.Fatalf("AnnualizedReturn(%v, %d, %v) = %v, want nil", tc.totalReturn, tc.periods, tc.periodsPerYear, *got)
		}
	}

	// CalmarRatio normal & edge cases.
	calmar := CalmarRatio(ann, 0.1)
	if calmar == nil {
		t.Fatalf("expected calmar ratio")
	}
	assertNear(t, "calmar", *calmar, 2.1, 1e-12)
	nanVal, infVal := math.NaN(), math.Inf(1)
	if CalmarRatio(ann, 0) != nil || CalmarRatio(ann, -0.1) != nil || CalmarRatio(ann, math.NaN()) != nil || CalmarRatio(ann, math.Inf(1)) != nil {
		t.Fatalf("expected nil calmar for invalid maxDrawdown")
	}
	if CalmarRatio(nil, 0.1) != nil || CalmarRatio(&nanVal, 0.1) != nil || CalmarRatio(&infVal, 0.1) != nil {
		t.Fatalf("expected nil calmar for invalid annualizedReturn")
	}

	// FinitePtr edge cases.
	if FinitePtr(math.NaN()) != nil || FinitePtr(math.Inf(1)) != nil || FinitePtr(math.Inf(-1)) != nil {
		t.Fatalf("FinitePtr must return nil for NaN/Inf")
	}
	if p := FinitePtr(42.5); p == nil || *p != 42.5 {
		t.Fatalf("FinitePtr(42.5) unexpected: %v", p)
	}
}
