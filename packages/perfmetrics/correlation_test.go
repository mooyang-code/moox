package perfmetrics

import (
	"math"
	"testing"
	"time"
)

func TestPearsonAndCorrelationMatrixExactAgainstPandas(t *testing.T) {
	// 独立使用 Python pandas.DataFrame.corr() / numpy.corrcoef 验证的精确基准值（误差 < 1e-12）：
	// a = [0.01, -0.02, 0.03, 0.015, -0.005, 0.02, -0.01, 0.005]
	// b = [0.02, -0.01, 0.025, 0.01, -0.015, 0.03, -0.02, 0.01]
	// c = [-0.01, 0.02, -0.03, -0.015, 0.005, -0.02, 0.01, -0.005] (= -a)
	// d = [0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01] (零波动常数列)
	a := []float64{0.01, -0.02, 0.03, 0.015, -0.005, 0.02, -0.01, 0.005}
	b := []float64{0.02, -0.01, 0.025, 0.01, -0.015, 0.03, -0.02, 0.01}
	c := []float64{-0.01, 0.02, -0.03, -0.015, 0.005, -0.02, 0.01, -0.005}
	d := []float64{0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01, 0.01}

	// Python 独立精确计算（与 pandas.DataFrame.corr() / numpy.corrcoef 一致）：
	// mean_a = 0.005625, mean_b = 0.00625
	// sum((a-ma)*(b-mb)) = 0.00194375, sum((a-ma)^2) = 0.001921875, sum((b-mb)^2) = 0.0025375
	// r_ab = 0.00194375 / sqrt(0.001921875 * 0.0025375) = 0.88018672083984151
	wantAB := 0.88018672083984151

	mat := ComputeCorrelationMatrix([][]float64{a, b, c, d}, 60)
	if mat.Samples != 8 || !mat.InsufficientSample || mat.MinSamples != 60 {
		t.Fatalf("样本数与不足标记有误：%+v", mat)
	}
	// 非零波动序列与自身相关系数严格为 1.0；与完全反向序列严格为 -1.0。
	for _, idx := range []int{0, 1, 2} {
		if mat.Values[idx][idx] == nil || *mat.Values[idx][idx] != 1.0 {
			t.Fatalf("对角线 [%d][%d] 应严格为 1.0，实际 %v", idx, idx, mat.Values[idx][idx])
		}
	}
	if mat.Values[0][1] == nil || math.Abs(*mat.Values[0][1]-wantAB) > 1e-12 {
		var got float64
		if mat.Values[0][1] != nil {
			got = *mat.Values[0][1]
		}
		t.Fatalf("r_ab 精度超差：got=%.17f want=%.17f", got, wantAB)
	}
	if mat.Values[1][0] == nil || *mat.Values[1][0] != *mat.Values[0][1] {
		t.Fatalf("矩阵不对称：[%v] vs [%v]", mat.Values[0][1], mat.Values[1][0])
	}
	if mat.Values[0][2] == nil || math.Abs(*mat.Values[0][2]-(-1.0)) > 1e-12 {
		t.Fatalf("完全反向序列相关性应为 -1.0：got=%v", mat.Values[0][2])
	}
	// 零波动常数列所有行列（含对角线）均为 nil，不产出 NaN/Inf。
	for i := 0; i < 4; i++ {
		if mat.Values[3][i] != nil || mat.Values[i][3] != nil {
			t.Fatalf("零波动列应为 nil，位置 %d 实际 %v / %v", i, mat.Values[3][i], mat.Values[i][3])
		}
	}
}

func TestDownsideCorrelationCapturesTailCrashResonance(t *testing.T) {
	// 构造 80 天样本：前 50 天（上涨/震荡）A 与 B 严格反向（+2% vs +0.5%、+0.5% vs +2%），
	// 后 30 天（共同大跌）A 与 B 同步暴跌（等权组合 < 0），验证：
	// 全样本相关性较低，而下跌日相关性接近 +1.0 且样本充足（30 >= 20）。
	a := make([]float64, 80)
	b := make([]float64, 80)
	for i := 0; i < 50; i++ {
		if i%2 == 0 {
			a[i] = 0.03
			b[i] = 0.002
		} else {
			a[i] = 0.002
			b[i] = 0.03
		}
	}
	for i := 50; i < 80; i++ {
		crash := -0.01 - 0.002*float64(i-50)
		a[i] = crash
		b[i] = crash * 1.1
	}

	full := ComputeCorrelationMatrix([][]float64{a, b}, 60)
	down := ComputeDownsideCorrelationMatrix([][]float64{a, b}, 20)
	if full.InsufficientSample || full.Samples != 80 {
		t.Fatalf("全样本应充足：%+v", full)
	}
	if down.InsufficientSample || down.Samples != 30 {
		t.Fatalf("下跌日应恰有 30 天且充足：%+v", down)
	}
	if down.Values[0][1] == nil || *down.Values[0][1] < 0.999 {
		t.Fatalf("同步大跌日相关性应接近 1.0：got=%v", down.Values[0][1])
	}
	if full.Values[0][1] == nil || *full.Values[0][1] >= *down.Values[0][1] {
		t.Fatalf("下跌日相关性(%v)应显著高于全样本(%v)", *down.Values[0][1], *full.Values[0][1])
	}
}

func TestAlignDailyReturnsInnerJoinNoZeroFillAndRejectsCrossGapMismatch(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	makePts := func(days []int, equities []float64) []DailyKeyedPoint {
		out := make([]DailyKeyedPoint, len(days))
		for i, d := range days {
			ts := base.AddDate(0, 0, d)
			out[i] = DailyKeyedPoint{Day: ts.Format("2006-01-02"), Time: ts.Add(24 * time.Hour), Value: equities[i]}
		}
		return out
	}

	// 场景 1：两条序列共同跳过第 4 天（如周末/节假日），第 5 天两者 PrevDay 均为第 3 天 → 应保留。
	// 序列 A 单独缺失第 7 天而序列 B 有第 7 天 → 第 7 天缺日不补 0、第 8 天因 PrevDay 不一致（6 vs 7）也必须跳过！
	ptsA := makePts([]int{0, 1, 2, 3, 5, 6, 8, 9, 10}, []float64{100, 102, 101, 105, 108, 110, 121, 122, 125})
	ptsB := makePts([]int{1, 2, 3, 5, 6, 7, 8, 9, 10}, []float64{50, 51, 50, 52, 53, 54, 55, 56, 57})

	aligned := AlignDailyReturns([][]DailyKeyedPoint{ptsA, ptsB})
	// 共同可用日对：
	// d2 (prev d1), d3 (prev d2), d5 (prev d3, 共同假期保留), d6 (prev d5), d9 (prev d8), d10 (prev d9) -> 共 6 天！
	// d7（A 缺）、d8（A prev=d6, B prev=d7）被跳过 -> SkippedGapDays == 2！
	if len(aligned.Days) != 6 {
		t.Fatalf("期望 6 个严格对齐日，实际 %d: %v", len(aligned.Days), aligned.Days)
	}
	if aligned.AnchorDay != "2026-01-02" {
		t.Fatalf("锚点日应为 2026-01-02，实际 %s", aligned.AnchorDay)
	}
	if aligned.SkippedGapDays != 2 {
		t.Fatalf("应记录跳过 2 个缺日/错配日（d7, d8），实际 %d", aligned.SkippedGapDays)
	}
	// 验证 d5（跨越共同假期 d4）的收益未被误丢，且精确等于 108/105 - 1 与 52/50 - 1。
	if aligned.Days[2] != "2026-01-06" {
		t.Fatalf("第 3 个对齐日应为 2026-01-06，实际 %s", aligned.Days[2])
	}
	if math.Abs(aligned.Returns[0][2]-(108.0/105.0-1)) > 1e-12 || math.Abs(aligned.Returns[1][2]-(52.0/50.0-1)) > 1e-12 {
		t.Fatalf("跨共同假期收益有误：A=%v B=%v", aligned.Returns[0][2], aligned.Returns[1][2])
	}

	// 场景 2：无重叠区间返回空。
	disjoint := AlignDailyReturns([][]DailyKeyedPoint{
		makePts([]int{0, 1, 2}, []float64{100, 101, 102}),
		makePts([]int{10, 11, 12}, []float64{100, 101, 102}),
	})
	if len(disjoint.Days) != 0 {
		t.Fatalf("无重叠区间应返回 0 天，实际 %d", len(disjoint.Days))
	}
}

func TestExcessStatsAndMarginalContributionExact(t *testing.T) {
	// 12 天对齐日收益，构造基准 b 与两条策略 s1, s2。
	bench := []float64{0.01, -0.015, 0.008, -0.005, 0.012, -0.02, 0.006, 0.004, -0.01, 0.015, -0.008, 0.01}
	strat := make([]float64, len(bench))
	cand := make([]float64, len(bench))
	for i, rb := range bench {
		// 策略 1 相对基准有稳定正 Alpha +0.003/日 + 微小交错跟踪误差。
		alpha := 0.003 + 0.001*float64(i%2*2-1)
		strat[i] = rb + alpha
		// 候选策略与策略 1 负相关、正期望，加入后应显著降低波动与回撤、提升夏普。
		cand[i] = 0.004 - 0.5*rb
	}

	excess := ComputeExcessStats(strat, bench, 365)
	if excess.ExcessAnnualizedReturn == nil || excess.TrackingError == nil || excess.InformationRatio == nil {
		t.Fatalf("应输出完整超额指标与 IR：%+v", excess)
	}
	// 精确校验 IR = mean(e) / std(e) * sqrt(365)。
	eRets := make([]float64, len(bench))
	for i := range bench {
		eRets[i] = strat[i] - bench[i]
	}
	wantRS := ComputeReturnStats(eRets, 365)
	if math.Abs(*excess.ExcessAnnualizedReturn-wantRS.MeanReturn*365) > 1e-12 {
		t.Fatalf("年化超额有误：got=%v want=%v", *excess.ExcessAnnualizedReturn, wantRS.MeanReturn*365)
	}
	if math.Abs(*excess.InformationRatio-*wantRS.SharpeRatio) > 1e-12 {
		t.Fatalf("IR 有误：got=%v want=%v", *excess.InformationRatio, *wantRS.SharpeRatio)
	}

	// 基准相对自身：跟踪误差为 0，IR 必须为 nil，累计超额为 0。
	selfExcess := ComputeExcessStats(bench, bench, 365)
	if selfExcess.ExcessTotalReturn != 0 || selfExcess.InformationRatio != nil {
		t.Fatalf("基准相对自身超额应为 0 且省略 IR：%+v", selfExcess)
	}

	// 边际贡献：传入未归一化权重 [2, 2] 应归一化为 [0.5, 0.5]；候选权重 0.25 应改善波动率并提高日频夏普。
	mc, err := ComputeMarginalContribution([][]float64{strat, bench}, []float64{2, 2}, cand, 0.25, 365)
	if err != nil {
		t.Fatalf("边际贡献计算失败：%v", err)
	}
	if math.Abs(mc.NormalizedBaseWeights[0]-0.5) > 1e-12 || math.Abs(mc.NormalizedBaseWeights[1]-0.5) > 1e-12 {
		t.Fatalf("基准权重未正确归一化：%v", mc.NormalizedBaseWeights)
	}
	if mc.DeltaAnnualizedVolatility == nil || *mc.DeltaAnnualizedVolatility >= 0 {
		t.Fatalf("加入低相关候选后年化波动率应下降：delta=%v", mc.DeltaAnnualizedVolatility)
	}
	if mc.DeltaDailySharpeRatio == nil || *mc.DeltaDailySharpeRatio <= 0 {
		t.Fatalf("加入正期望负相关候选后日频夏普应上升：delta=%v", mc.DeltaDailySharpeRatio)
	}
	if mc.CandidateBaseCorrelation == nil || *mc.CandidateBaseCorrelation >= 0 {
		t.Fatalf("候选与原基准相关性应为负：got=%v", mc.CandidateBaseCorrelation)
	}
	if mc.DeltaMaxDrawdown != mc.After.MaxDrawdown-mc.Before.MaxDrawdown {
		t.Fatalf("DeltaMaxDrawdown 口径不一致")
	}

	// 非法权重与求和溢出拒绝。
	if _, err := ComputeMarginalContribution([][]float64{strat}, []float64{1}, cand, 1.0, 365); err == nil {
		t.Fatal("candidateWeight=1.0 应被拒绝")
	}
	if _, err := ComputeMarginalContribution([][]float64{strat}, []float64{0}, cand, 0.2, 365); err == nil {
		t.Fatal("baseWeight=0 应被拒绝")
	}
	if _, err := ComputeMarginalContribution([][]float64{strat, bench}, []float64{1e308, 1e308}, cand, 0.2, 365); err == nil {
		t.Fatal("基准权重求和溢出 +Inf 应被拒绝")
	}
}

func TestCorrelationThresholdsThreeSeriesDownsideUnequalMarginalAndBankruptcy(t *testing.T) {
	// 1. 精确锁定 59 vs 60、19 vs 20 样本门槛边界，拦住 < 与 <= 或门槛数字变异。
	mk := func(n int) [][]float64 {
		x := make([]float64, n)
		y := make([]float64, n)
		for i := 0; i < n; i++ {
			x[i] = math.Sin(float64(i+1)*0.4) * 0.01
			y[i] = math.Cos(float64(i+1)*0.4) * 0.01
		}
		return [][]float64{x, y}
	}
	if m59 := ComputeCorrelationMatrix(mk(59), 0); !m59.InsufficientSample || m59.Samples != 59 || m59.MinSamples != 60 {
		t.Fatalf("59 天必须标记样本不足：%+v", m59)
	}
	if m60 := ComputeCorrelationMatrix(mk(60), 0); m60.InsufficientSample || m60.Samples != 60 {
		t.Fatalf("60 天必须标记样本充足：%+v", m60)
	}

	// 2. 三条序列下跌日筛选：构造 30 天，前 10 天第 0 条为负（-0.01）但其余两条为正（+0.02），等权均值 > 0（不应入选）；
	// 后 20 天等权均值为微负 -0.0005（落在 (-0.002, -1e-12) 内）且第 0 条为正（+0.001），拦住“只看第 0 条”与“阈值放宽到 0.002”变异。
	s0, s1, s2 := make([]float64, 30), make([]float64, 30), make([]float64, 30)
	for i := 0; i < 10; i++ {
		s0[i] = -0.01 - 0.001*float64(i%3)
		s1[i] = 0.02 + 0.001*float64(i%2)
		s2[i] = 0.02 - 0.001*float64(i%2)
	}
	for i := 10; i < 30; i++ {
		// 等权均值 = (0.001 - 0.0012 - 0.0013)/3 = -0.0005 < 0，但 s0 > 0 且 |mean| < 0.002
		delta := 0.0002 * float64((i-10)%5)
		s0[i] = 0.001 + delta
		s1[i] = -0.0012 - delta*0.5
		s2[i] = -0.0013 - delta*0.5
	}
	down20 := ComputeDownsideCorrelationMatrix([][]float64{s0, s1, s2}, 0)
	if down20.Samples != 20 || down20.InsufficientSample {
		t.Fatalf("应恰有 20 个等权下跌日且样本充足：%+v", down20)
	}
	// 仅取前 29 天 -> 19 个下跌日 -> 必须标记样本不足（锁定 19 vs 20 边界）。
	down19 := ComputeDownsideCorrelationMatrix([][]float64{s0[:29], s1[:29], s2[:29]}, 0)
	if down19.Samples != 19 || !down19.InsufficientSample {
		t.Fatalf("19 个下跌日必须标记样本不足：%+v", down19)
	}

	// 3. 不等权边际贡献（权重 3:1 -> 0.75 / 0.25，candidateWeight = 0.2）：逐项精确校验数值（非仅正负号），
	// 拦住漏乘 (1-w_c)、权重对调、退化等权、以及候选下跌日误按候选自身筛选等变异。
	b0 := []float64{0.02, -0.015, 0.01, -0.02, 0.015, -0.01, 0.025, -0.005, 0.01, -0.012, 0.018, -0.008}
	b1 := []float64{-0.01, 0.02, 0.005, 0.01, -0.01, 0.015, -0.005, 0.01, -0.015, 0.02, -0.005, 0.01}
	cand := []float64{-0.015, 0.01, -0.005, 0.012, -0.01, 0.008, -0.02, 0.006, -0.008, 0.015, -0.01, 0.005}
	mc, err := ComputeMarginalContribution([][]float64{b0, b1}, []float64{3, 1}, cand, 0.2, 244)
	if err != nil {
		t.Fatalf("不等权边际贡献失败：%v", err)
	}
	if math.Abs(mc.NormalizedBaseWeights[0]-0.75) > 1e-12 || math.Abs(mc.NormalizedBaseWeights[1]-0.25) > 1e-12 {
		t.Fatalf("归一化权重应为 [0.75, 0.25]：%v", mc.NormalizedBaseWeights)
	}
	// 独立手算 r_before 与 r_after 并逐字段精确比对（误差 < 1e-12）。
	wantBeforeRets := make([]float64, len(b0))
	wantAfterRets := make([]float64, len(b0))
	var wantBaseDown, wantCandDown []float64
	for i := range b0 {
		rb := 0.75*b0[i] + 0.25*b1[i]
		ra := 0.8*rb + 0.2*cand[i]
		wantBeforeRets[i] = rb
		wantAfterRets[i] = ra
		if rb < -ReturnFlatEps {
			wantBaseDown = append(wantBaseDown, rb)
			wantCandDown = append(wantCandDown, cand[i])
		}
	}
	wantBefore := ComputeDailySeriesStats(wantBeforeRets, 244)
	wantAfter := ComputeDailySeriesStats(wantAfterRets, 244)
	if math.Abs(mc.Before.TotalReturn-wantBefore.TotalReturn) > 1e-12 || math.Abs(mc.After.TotalReturn-wantAfter.TotalReturn) > 1e-12 {
		t.Fatalf("组合收益与精确公式不符：before=%.12f/%.12f after=%.12f/%.12f", mc.Before.TotalReturn, wantBefore.TotalReturn, mc.After.TotalReturn, wantAfter.TotalReturn)
	}
	if math.Abs(*mc.DeltaDailySharpeRatio-(*wantAfter.DailySharpeRatio-*wantBefore.DailySharpeRatio)) > 1e-12 {
		t.Fatalf("DeltaDailySharpe 与精确公式不符")
	}
	if math.Abs(*mc.DeltaAnnualizedVolatility-(*wantAfter.AnnualizedVolatility-*wantBefore.AnnualizedVolatility)) > 1e-12 {
		t.Fatalf("DeltaAnnualizedVolatility 与精确公式不符")
	}
	if mc.BaseDownsideSamples != len(wantBaseDown) {
		t.Fatalf("原基准下跌日数应为 %d，实际 %d", len(wantBaseDown), mc.BaseDownsideSamples)
	}
	wantDownCorr := PearsonCorrelation(wantCandDown, wantBaseDown)
	if wantDownCorr == nil || mc.CandidateBaseDownsideCorrelation == nil || math.Abs(*mc.CandidateBaseDownsideCorrelation-*wantDownCorr) > 1e-12 {
		t.Fatalf("候选对原基准下跌日相关性有误：got=%v want=%v", mc.CandidateBaseDownsideCorrelation, wantDownCorr)
	}
	// 精确校验 CalmarRatio = AnnualizedReturn / MaxDrawdown。
	if wantBefore.CalmarRatio == nil || math.Abs(*wantBefore.CalmarRatio-*wantBefore.AnnualizedReturn/wantBefore.MaxDrawdown) > 1e-12 {
		t.Fatalf("CalmarRatio 公式不符：%+v", wantBefore)
	}

	// 4. 爆仓截断与风险指标省略：DailyReturnsFromKeyedPoints 遇权益 <= 0 截断后续；
	// ComputeDailySeriesStats 与 ComputeExcessStats 在爆仓时省略年化、夏普、卡玛与 IR。
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bkPts := []DailyKeyedPoint{
		{Day: "2026-01-01", Time: baseTime, Value: 100},
		{Day: "2026-01-02", Time: baseTime.AddDate(0, 0, 1), Value: 90},
		{Day: "2026-01-03", Time: baseTime.AddDate(0, 0, 2), Value: -5},
		{Day: "2026-01-04", Time: baseTime.AddDate(0, 0, 3), Value: 0},
	}
	bkRets := DailyReturnsFromKeyedPoints(bkPts)
	if len(bkRets) != 2 {
		t.Fatalf("爆仓后必须截断，应仅返回 2 条收益，实际 %d", len(bkRets))
	}
	stBk := ComputeDailySeriesStats([]float64{-0.1, -1.05, 0.2}, 365)
	if !stBk.Bankrupt || stBk.AnnualizedReturn != nil || stBk.AnnualizedVolatility != nil || stBk.DailySharpeRatio != nil || stBk.CalmarRatio != nil {
		t.Fatalf("爆仓序列必须标记 Bankrupt 且省略年化/波动/夏普/卡玛：%+v", stBk)
	}
	if stBk.CumulativeReturns[3] != -1.0 {
		t.Fatalf("爆仓后累计收益应冻结在 -1.0，不被后续 0.2 复活：got=%v", stBk.CumulativeReturns)
	}
	exBk := ComputeExcessStats([]float64{-0.1, -1.05}, []float64{0.01, 0.02}, 365)
	if exBk.InformationRatio != nil || exBk.TrackingError != nil {
		t.Fatalf("爆仓时应省略跟踪误差与 IR：%+v", exBk)
	}
}
