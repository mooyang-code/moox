package perfmetrics

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEvaluateSegmentsSortingAndSummaryAccuracy(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	// 构造 4 段 × 40 天 = 160 天收益：前 3 段盈利且正夏普，第 3 段亏损且负夏普（下标 2）。
	series := make([]TimedReturn, 160)
	segMeans := []float64{0.004, 0.002, -0.003, 0.003}
	for seg := 0; seg < 4; seg++ {
		for j := 0; j < 40; j++ {
			idx := seg*40 + j
			osc := 0.01 * math.Sin(float64(j+1)*0.9)
			series[idx] = TimedReturn{
				Time:   base.AddDate(0, 0, idx),
				Return: segMeans[seg] + osc,
			}
		}
	}

	// 打乱输入顺序，验证 EvaluateSegments 自动按时间排序且不修改原切片。
	shuffled := make([]TimedReturn, len(series))
	copy(shuffled, series)
	rng := rand.New(rand.NewPCG(42, 99))
	rng.Shuffle(len(shuffled), func(i, j int) {
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	})
	snapshot := append([]TimedReturn(nil), shuffled...)

	got, err := EvaluateSegments(shuffled, SegmentEvalOptions{
		PeriodsPerYear: 252, // Segments=0 默认 4，MinSegmentObs=0 默认 30
	})
	require.NoError(t, err)
	require.Equal(t, snapshot, shuffled, "EvaluateSegments 不得修改输入切片")
	require.Len(t, got.Segments, DefaultEvalSegments)
	require.Equal(t, 160, got.TotalObservations)
	require.Equal(t, 4, got.ValidSegments)
	require.InDelta(t, 0.75, got.PositiveReturnRatio, 1e-12)
	require.InDelta(t, 0.75, got.PositiveSharpeRatio, 1e-12)
	require.False(t, got.AnyBankrupt)
	require.NotNil(t, got.MedianSharpe)
	require.NotNil(t, got.WorstSharpe)
	require.Less(t, *got.WorstSharpe, 0.0)
	require.Greater(t, *got.MedianSharpe, 0.0)

	// 逐段核对明细与 ComputePeriodStats 完全一致，且连乘总收益等于整段复利收益。
	sharpes := make([]float64, 0, 4)
	worstDD := 0.0
	prod := 1.0
	for s := 0; s < 4; s++ {
		seg := got.Segments[s]
		require.Equal(t, s, seg.Index)
		require.Equal(t, 40, seg.Observations)
		require.Equal(t, series[s*40].Time, seg.Start)
		require.Equal(t, series[s*40+39].Time, seg.End)
		require.True(t, seg.Valid)
		require.False(t, seg.Bankrupt)
		require.NotNil(t, seg.SharpeRatio)
		require.NotNil(t, seg.AnnualizedReturn)
		sharpes = append(sharpes, *seg.SharpeRatio)
		if seg.MaxDrawdown > worstDD {
			worstDD = seg.MaxDrawdown
		}
		prod *= 1 + seg.TotalReturn

		// 独立对比 ComputeReturnStats 夏普口径。
		rawRets := make([]float64, 40)
		for j := 0; j < 40; j++ {
			rawRets[j] = series[s*40+j].Return
		}
		wantRS := ComputeReturnStats(rawRets, 252)
		require.NotNil(t, wantRS.SharpeRatio)
		require.InDelta(t, *wantRS.SharpeRatio, *seg.SharpeRatio, 1e-11)
	}
	fullProd := 1.0
	for _, item := range series {
		fullProd *= 1 + item.Return
	}
	require.InDelta(t, fullProd-1, prod-1, 1e-12)
	require.InDelta(t, worstDD, got.WorstMaxDrawdown, 1e-12)
	require.InDelta(t, *Percentile(sharpes, 0.5), *got.MedianSharpe, 1e-12)
	require.InDelta(t, *got.Segments[2].SharpeRatio, *got.WorstSharpe, 1e-12)
}

func TestEvaluateSegmentsBankruptcyZeroStdAndShortSegments(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	// 1. 第 2 段内发生爆仓（-1.05），验证爆仓段归零冻结、后续段继承爆仓且不会虚增正夏普比例。
	bankruptSeries := make([]TimedReturn, 120)
	for i := range bankruptSeries {
		r := 0.002 + 0.008*math.Sin(float64(i)*0.7)
		if i == 70 {
			r = -1.05
		}
		bankruptSeries[i] = TimedReturn{Time: base.AddDate(0, 0, i), Return: r}
	}
	resB, err := EvaluateSegments(bankruptSeries, SegmentEvalOptions{
		Segments:       4,
		PeriodsPerYear: 365,
		MinSegmentObs:  30,
	})
	require.NoError(t, err)
	require.True(t, resB.AnyBankrupt)
	require.Equal(t, 2, resB.ValidSegments)
	require.InDelta(t, 1.0, resB.WorstMaxDrawdown, 1e-12)
	require.InDelta(t, 0.5, resB.PositiveReturnRatio, 1e-12)
	require.InDelta(t, 0.5, resB.PositiveSharpeRatio, 1e-12)
	require.False(t, resB.Segments[0].Bankrupt)
	require.False(t, resB.Segments[1].Bankrupt)
	require.True(t, resB.Segments[2].Bankrupt)
	require.InDelta(t, -1.0, resB.Segments[2].TotalReturn, 1e-12)
	require.InDelta(t, 1.0, resB.Segments[2].MaxDrawdown, 1e-12)
	require.Nil(t, resB.Segments[2].SharpeRatio)
	require.Nil(t, resB.Segments[2].AnnualizedReturn)
	require.False(t, resB.Segments[2].Valid)
	// 爆仓后续段冻结为 0 收益、0 回撤、已爆仓。
	require.True(t, resB.Segments[3].Bankrupt)
	require.Zero(t, resB.Segments[3].TotalReturn)
	require.Zero(t, resB.Segments[3].MaxDrawdown)
	require.Nil(t, resB.Segments[3].SharpeRatio)
	require.False(t, resB.Segments[3].Valid)

	// 2. ZeroStdEps 语义：某段全部为恒定收益（波动率为 0），夏普必须为 nil 且不计入有效段。
	flatSeries := make([]TimedReturn, 90)
	for i := range flatSeries {
		r := 0.003 + 0.01*math.Cos(float64(i)*0.8)
		if i >= 30 && i < 60 {
			r = 0.001 // 恒定正收益，std == 0
		}
		flatSeries[i] = TimedReturn{Time: base.AddDate(0, 0, i), Return: r}
	}
	resFlat, err := EvaluateSegments(flatSeries, SegmentEvalOptions{
		Segments:       3,
		PeriodsPerYear: 252,
		MinSegmentObs:  30,
	})
	require.NoError(t, err)
	require.Equal(t, 2, resFlat.ValidSegments)
	require.Nil(t, resFlat.Segments[1].SharpeRatio)
	require.NotNil(t, resFlat.Segments[1].AnnualizedReturn)
	require.False(t, resFlat.Segments[1].Valid)
	require.InDelta(t, 1.0, resFlat.PositiveReturnRatio, 1e-12)
	require.InDelta(t, 2.0/3.0, resFlat.PositiveSharpeRatio, 1e-12)

	// 3. 观测数低于 MinSegmentObs：仍返回总收益与最大回撤明细，但省略夏普且 ValidSegments=0。
	shortSeries := make([]TimedReturn, 40)
	for i := range shortSeries {
		shortSeries[i] = TimedReturn{Time: base.AddDate(0, 0, i), Return: 0.001 + 0.005*math.Sin(float64(i))}
	}
	resShort, err := EvaluateSegments(shortSeries, SegmentEvalOptions{
		Segments:       4,
		PeriodsPerYear: 252,
		MinSegmentObs:  30,
	})
	require.NoError(t, err)
	require.Equal(t, 0, resShort.ValidSegments)
	require.Nil(t, resShort.MedianSharpe)
	require.Nil(t, resShort.WorstSharpe)
	require.Zero(t, resShort.PositiveSharpeRatio)
	for _, seg := range resShort.Segments {
		require.Equal(t, 10, seg.Observations)
		require.False(t, seg.Valid)
		require.Nil(t, seg.SharpeRatio)
	}

	// 4. 非整除分段：101 条分成 4 段应为 26, 25, 25, 25，零丢弃样本。
	remSeries := make([]TimedReturn, 101)
	for i := range remSeries {
		remSeries[i] = TimedReturn{Time: base.AddDate(0, 0, i), Return: 0.001 + 0.01*math.Sin(float64(i))}
	}
	resRem, err := EvaluateSegments(remSeries, SegmentEvalOptions{
		Segments:       4,
		PeriodsPerYear: 252,
		MinSegmentObs:  25,
	})
	require.NoError(t, err)
	require.Equal(t, 4, resRem.ValidSegments)
	require.Equal(t, []int{26, 25, 25, 25}, []int{
		resRem.Segments[0].Observations,
		resRem.Segments[1].Observations,
		resRem.Segments[2].Observations,
		resRem.Segments[3].Observations,
	})

	// 5. 首段即爆仓（全爆仓）：全部段均无效，MedianSharpe 与 WorstSharpe 必须为 nil，WorstMaxDrawdown = 1.0。
	firstBankrupt := make([]TimedReturn, 120)
	for i := range firstBankrupt {
		r := 0.002 + 0.005*math.Sin(float64(i))
		if i == 5 {
			r = -1.0
		}
		firstBankrupt[i] = TimedReturn{Time: base.AddDate(0, 0, i), Return: r}
	}
	resAllB, err := EvaluateSegments(firstBankrupt, SegmentEvalOptions{
		Segments:       4,
		PeriodsPerYear: 365,
		MinSegmentObs:  30,
	})
	require.NoError(t, err)
	require.True(t, resAllB.AnyBankrupt)
	require.Equal(t, 0, resAllB.ValidSegments)
	require.Nil(t, resAllB.MedianSharpe)
	require.Nil(t, resAllB.WorstSharpe)
	require.Zero(t, resAllB.PositiveReturnRatio)
	require.Zero(t, resAllB.PositiveSharpeRatio)
	require.InDelta(t, 1.0, resAllB.WorstMaxDrawdown, 1e-12)
	for _, seg := range resAllB.Segments {
		require.True(t, seg.Bankrupt)
		require.False(t, seg.Valid)
		require.Nil(t, seg.SharpeRatio)
	}
}

func TestEvaluateSegmentsInvalidInputs(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	validSeries := []TimedReturn{
		{Time: base, Return: 0.01},
		{Time: base.AddDate(0, 0, 1), Return: -0.01},
		{Time: base.AddDate(0, 0, 2), Return: 0.02},
		{Time: base.AddDate(0, 0, 3), Return: -0.005},
	}

	_, err := EvaluateSegments(nil, SegmentEvalOptions{PeriodsPerYear: 252})
	require.Error(t, err)
	_, err = EvaluateSegments(validSeries, SegmentEvalOptions{Segments: 1, PeriodsPerYear: 252})
	require.Error(t, err)
	_, err = EvaluateSegments(validSeries, SegmentEvalOptions{Segments: 13, PeriodsPerYear: 252})
	require.Error(t, err)
	_, err = EvaluateSegments(validSeries, SegmentEvalOptions{Segments: 4, PeriodsPerYear: 0})
	require.Error(t, err)
	_, err = EvaluateSegments(validSeries, SegmentEvalOptions{Segments: 4, PeriodsPerYear: math.NaN()})
	require.Error(t, err)
	_, err = EvaluateSegments(validSeries, SegmentEvalOptions{Segments: 4, PeriodsPerYear: 252, MinSegmentObs: -1})
	require.Error(t, err)
	_, err = EvaluateSegments(validSeries[:3], SegmentEvalOptions{Segments: 4, PeriodsPerYear: 252})
	require.Error(t, err)

	// 零时间戳、重复时间戳、非有限收益率均报错。
	_, err = EvaluateSegments([]TimedReturn{
		{Time: time.Time{}, Return: 0.01},
		{Time: base, Return: 0.02},
	}, SegmentEvalOptions{Segments: 2, PeriodsPerYear: 252})
	require.Error(t, err)

	_, err = EvaluateSegments([]TimedReturn{
		{Time: base, Return: 0.01},
		{Time: base, Return: 0.02},
	}, SegmentEvalOptions{Segments: 2, PeriodsPerYear: 252})
	require.Error(t, err)

	_, err = EvaluateSegments([]TimedReturn{
		{Time: base, Return: 0.01},
		{Time: base.AddDate(0, 0, 1), Return: math.NaN()},
	}, SegmentEvalOptions{Segments: 2, PeriodsPerYear: 252})
	require.Error(t, err)
}

func TestComputeCSCVOverfitProbNoiseSignalAndOverfit(t *testing.T) {
	// 1. 纯独立同分布零均值噪声矩阵：PBO 应接近 0.5。
	const nNoiseTrials = 24
	const nDays = 160
	rng := rand.New(rand.NewPCG(20260101, 778899))
	noise := make([][]float64, nNoiseTrials)
	for i := 0; i < nNoiseTrials; i++ {
		row := make([]float64, nDays)
		for d := 0; d < nDays; d++ {
			row[d] = rng.NormFloat64() * 0.01
		}
		noise[i] = row
	}
	pboNoise, err := ComputeCSCVOverfitProb(noise, 0) // 默认 slices = 8
	require.NoError(t, err)
	require.GreaterOrEqual(t, pboNoise, 0.35, "纯噪声矩阵 PBO 应接近 0.5")
	require.LessOrEqual(t, pboNoise, 0.65, "纯噪声矩阵 PBO 应接近 0.5")

	// 2. 明确强信号（第 0 条持续强正漂移，其余为纯噪声）：PBO 应接近 0。
	withSignal := make([][]float64, nNoiseTrials)
	for i := range noise {
		withSignal[i] = append([]float64(nil), noise[i]...)
	}
	for d := 0; d < nDays; d++ {
		withSignal[0][d] += 0.008 // 单期夏普约 0.8（年化 > 12），全周期一致占优
	}
	pboSignal, err := ComputeCSCVOverfitProb(withSignal, 8)
	require.NoError(t, err)
	require.LessOrEqual(t, pboSignal, 0.05, "持续强信号 PBO 应接近 0")

	// 3. 强过拟合构造：8 个切片，8 条曲线各自只在唯一一个切片暴涨、其余 7 个切片持续小亏。
	// 对任意 4+4 对称划分，IS 胜出者必然属于 IS 独享切片的 4 条之一，而在 OOS 上全为亏损（落后于 OOS 胜出的 4 条），PBO 精确为 1.0。
	const slices = 8
	const blockLen = 10
	overfit := make([][]float64, slices)
	for k := 0; k < slices; k++ {
		row := make([]float64, slices*blockLen)
		for b := 0; b < slices; b++ {
			for j := 0; j < blockLen; j++ {
				jitter := 0.0005 * math.Sin(float64(j+1)*1.3+float64(k)*0.2)
				if b == k {
					row[b*blockLen+j] = 0.03 + jitter
				} else {
					row[b*blockLen+j] = -0.005 + jitter
				}
			}
		}
		overfit[k] = row
	}
	pboOverfit, err := ComputeCSCVOverfitProb(overfit, slices)
	require.NoError(t, err)
	require.Greater(t, pboOverfit, 0.5)
	require.InDelta(t, 1.0, pboOverfit, 1e-12)

	// 4. 并列处理、缩放不变性与退化零方差过滤：
	// 两条完全相同的曲线（或等比例缩放 2 倍）在每次划分中严格并列，rank=1.5/(2+1)=0.5 => PBO = 1.0；
	// 混入两条全零空仓退化曲线后应自动剔除退化曲线，结果保持不变。
	baseCurve := make([]float64, 40)
	for d := range baseCurve {
		baseCurve[d] = 0.002 + 0.01*math.Sin(float64(d+1)*0.7)
	}
	scaledCurve := make([]float64, len(baseCurve))
	for d, v := range baseCurve {
		scaledCurve[d] = 2.0 * v
	}
	zeroCurve := make([]float64, len(baseCurve))
	pboTies, err := ComputeCSCVOverfitProb([][]float64{baseCurve, scaledCurve, zeroCurve, zeroCurve}, 4)
	require.NoError(t, err)
	require.InDelta(t, 1.0, pboTies, 1e-12)

	// 边界切片数：slices=2 与 slices=16 均可正常计算且落在 [0, 1]。
	pbo2, err := ComputeCSCVOverfitProb(withSignal, 2)
	require.NoError(t, err)
	require.GreaterOrEqual(t, pbo2, 0.0)
	require.LessOrEqual(t, pbo2, 1.0)

	pbo16, err := ComputeCSCVOverfitProb(withSignal, 16)
	require.NoError(t, err)
	require.LessOrEqual(t, pbo16, 0.05)
}

func TestComputeCSCVOverfitProbInvalidInputs(t *testing.T) {
	valid := [][]float64{
		{0.01, -0.02, 0.03, -0.01, 0.02, -0.015, 0.01, 0.005},
		{-0.01, 0.02, -0.01, 0.03, -0.02, 0.01, -0.005, 0.015},
	}

	// 非法切片数（奇数、负数、超过 16）。
	for _, badSlices := range []int{-2, 1, 3, 5, 9, 17, 18} {
		_, err := ComputeCSCVOverfitProb(valid, badSlices)
		require.Error(t, err, "slices=%d 应报错", badSlices)
	}

	// 试验数不足 2。
	_, err := ComputeCSCVOverfitProb(nil, 4)
	require.Error(t, err)
	_, err = ComputeCSCVOverfitProb(valid[:1], 4)
	require.Error(t, err)

	// 空行、不等长、NaN/Inf。
	_, err = ComputeCSCVOverfitProb([][]float64{{}, {}}, 2)
	require.Error(t, err)
	_, err = ComputeCSCVOverfitProb([][]float64{valid[0], valid[1][:6]}, 4)
	require.Error(t, err)
	withNaN := [][]float64{append([]float64(nil), valid[0]...), append([]float64(nil), valid[1]...)}
	withNaN[1][3] = math.NaN()
	_, err = ComputeCSCVOverfitProb(withNaN, 4)
	require.Error(t, err)
	withNaN[1][3] = math.Inf(1)
	_, err = ComputeCSCVOverfitProb(withNaN, 4)
	require.Error(t, err)

	// 天数不足以构成有效半样本。
	_, err = ComputeCSCVOverfitProb([][]float64{{0.01, -0.01, 0.02}, {-0.01, 0.02, -0.01}}, 2)
	require.Error(t, err)
	_, err = ComputeCSCVOverfitProb(valid, 10)
	require.Error(t, err)

	// 剔除零方差退化曲线后不足 2 条有效曲线。
	flat := make([]float64, 8)
	_, err = ComputeCSCVOverfitProb([][]float64{valid[0], flat, flat}, 4)
	require.Error(t, err)
}

func TestComputeCSCVOverfitProbZeroVarSymmetryChanStabilityAndTieSpeed(t *testing.T) {
	// 1. 半段恒亏反例：试验 0 前半段高正夏普、后半段每天恒定亏损 -0.02（零方差）；
	// 试验 1 前半段小亏、后半段微亏（有限负夏普约 -0.05）。
	// 当 IS = 块 0、OOS = 块 1 时，试验 0 在 IS 胜出，其 OOS 恒亏必须判为 -Inf（落后于试验 1 的 -0.05），
	// 而不是被错置为 0.0 反超微亏策略；对称划分 IS = 块 1 时试验 1 胜出且在 OOS = 块 0 落后于试验 0，
	// 两种对称划分均过拟合 => PBO 必须精确为 1.0（旧实现因 OOS 零方差置 0 会误得 0.5）。
	trial0 := make([]float64, 20)
	trial1 := make([]float64, 20)
	for d := 0; d < 10; d++ {
		trial0[d] = 0.02 + 0.002*math.Sin(float64(d+1)*1.1)
		trial1[d] = -0.01 + 0.005*math.Cos(float64(d+1)*1.3)
	}
	for d := 10; d < 20; d++ {
		trial0[d] = -0.02 // 恒定亏损，半样本零方差
		sign := 1.0
		if d%2 == 0 {
			sign = -1.0
		}
		trial1[d] = -0.0005 + 0.01*sign // 微亏，有限负夏普约 -0.05
	}
	pboConstLoss, err := ComputeCSCVOverfitProb([][]float64{trial0, trial1}, 2)
	require.NoError(t, err)
	require.InDelta(t, 1.0, pboConstLoss, 1e-12)

	// 2. 单块 1e7 极端异常值防灾难性抵消（Chan 无减法并块）：
	// 试验 0 第 0 天为 1e7，第 2 块（d=10..19）为正常负均值小波动日收益（std ≈ 1.5e-3，负夏普）；
	// 试验 1 全程温和正收益（正夏普）。
	// 块 0 做 IS 时，试验 0 在 IS 胜出、在 OOS（块 1）正常算出负夏普并落后于试验 1；
	// 块 1 做 IS 时，试验 1 在 IS 胜出、在 OOS（块 0）落后于带 1e7 的试验 0 => 两划分均过拟合，PBO = 1.0。
	// 若用全段 shift 做 sq - n*mean^2，块 1 方差会因 2.5e12 抵消归零被误判退化。
	extreme0 := make([]float64, 20)
	normal1 := make([]float64, 20)
	extreme0[0] = 1e7
	for d := 1; d < 10; d++ {
		extreme0[d] = 0.001 * float64(d)
	}
	for d := 10; d < 20; d++ {
		extreme0[d] = -0.003 + 0.0015*math.Sin(float64(d)*1.7)
	}
	for d := 0; d < 20; d++ {
		normal1[d] = 0.0002 + 0.002*math.Cos(float64(d+1)*0.9)
	}
	pboExtreme, err := ComputeCSCVOverfitProb([][]float64{extreme0, normal1}, 2)
	require.NoError(t, err)
	require.InDelta(t, 1.0, pboExtreme, 1e-12)

	// 3. 400 条完全并列曲线在 S=16（12870 划分）下验证 O(N log N) 排名无 O(N²) 退化且结果准确。
	base := make([]float64, 32)
	for d := range base {
		base[d] = 0.001 + 0.01*math.Sin(float64(d+1)*0.8)
	}
	tied400 := make([][]float64, 400)
	for i := range tied400 {
		tied400[i] = base
	}
	start := time.Now()
	pboTied400, err := ComputeCSCVOverfitProb(tied400, 16)
	require.NoError(t, err)
	require.InDelta(t, 1.0, pboTied400, 1e-12)
	require.Less(t, time.Since(start), 5*time.Second, "400 条并列曲线 S=16 应在秒级完成")
}
