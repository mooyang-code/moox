package perfmetrics

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

const (
	// MinCompareOverlapDays 是多回放共同区间日频对齐对比所需的最低有效日收益天数。
	MinCompareOverlapDays = 10
	// MinCorrelationDays 是全样本日收益相关系数矩阵给出统计结论所需的最低对齐天数。
	MinCorrelationDays = 60
	// MinDownsideCorrelationDays 是组合下跌日相关系数矩阵给出统计结论所需的最低下跌天数。
	MinDownsideCorrelationDays = 20
)

// KeyedDailyReturn 是单条净值序列由上一有效观测日到当日的简单收益率。
type KeyedDailyReturn struct {
	PrevDay  string
	Day      string
	PrevTime time.Time
	Time     time.Time
	Return   float64
}

// AlignedDailyReturns 表示多条净值序列按共同日期严格内连接后的对齐日收益矩阵。
// 仅保留所有序列均有有效收益且相邻前一日（PrevDay）完全一致的日期，缺失日绝不补 0，
// 也不把跨多日缺口收益与单日收益错位对齐。
type AlignedDailyReturns struct {
	AnchorDay      string
	AnchorTime     time.Time
	Days           []string
	Times          []time.Time
	Returns        [][]float64
	SkippedGapDays int
}

// CorrelationMatrix 描述全样本或下跌日的日收益皮尔逊相关系数矩阵。
type CorrelationMatrix struct {
	Samples            int
	MinSamples         int
	InsufficientSample bool
	Values             [][]*float64
}

// DailySeriesStats 描述对齐日收益序列的重算绩效摘要与归零累计收益曲线。
type DailySeriesStats struct {
	TotalReturn          float64
	AnnualizedReturn     *float64
	AnnualizedVolatility *float64
	DailySharpeRatio     *float64
	MaxDrawdown          float64
	CalmarRatio          *float64
	// CumulativeReturns 长度等于 len(returns)+1，第 0 项为起点锚点 0.0。
	CumulativeReturns []float64
	Bankrupt          bool
}

// ExcessStats 描述策略相对基准在共同对齐日收益上的超额表现与信息比率（IR）。
type ExcessStats struct {
	ExcessTotalReturn      float64
	ExcessAnnualizedReturn *float64
	TrackingError          *float64
	InformationRatio       *float64
}

// MarginalContributionStats 描述候选策略按固定比例加入现有基准组合前后的近似边际贡献。
type MarginalContributionStats struct {
	NormalizedBaseWeights            []float64
	CandidateWeight                  float64
	Before                           DailySeriesStats
	After                            DailySeriesStats
	DeltaTotalReturn                 float64
	DeltaAnnualizedReturn            *float64
	DeltaAnnualizedVolatility        *float64
	DeltaDailySharpeRatio            *float64
	DeltaMaxDrawdown                 float64
	CandidateBaseCorrelation         *float64
	CandidateBaseDownsideCorrelation *float64
	BaseDownsideSamples              int
}

// DailyReturnsFromKeyedPoints 将按日期键升序排列的每日收盘观测点转换为相邻日简单收益率序列。
// 跳过前一日权益非正或当前值非有限的日对；若某日权益降至 <= 0（爆仓），记录该日收益后终止后续日对。
func DailyReturnsFromKeyedPoints(points []DailyKeyedPoint) []KeyedDailyReturn {
	if len(points) < 2 {
		return nil
	}
	out := make([]KeyedDailyReturn, 0, len(points)-1)
	for i := 1; i < len(points); i++ {
		prev, curr := points[i-1], points[i]
		if prev.Day == "" || curr.Day == "" || curr.Day <= prev.Day {
			continue
		}
		if !isPositiveFinite(prev.Value) || !isFinite(curr.Value) {
			if curr.Value <= 0 {
				break
			}
			continue
		}
		ret := curr.Value/prev.Value - 1
		if !isFinite(ret) {
			continue
		}
		out = append(out, KeyedDailyReturn{
			PrevDay:  prev.Day,
			Day:      curr.Day,
			PrevTime: prev.Time,
			Time:     curr.Time,
			Return:   ret,
		})
		if curr.Value <= 0 {
			break
		}
	}
	return out
}

// AlignDailyReturns 对多条每日收盘观测点序列按日期做严格内连接对齐。
// 要求所有序列在每个入选日期 day 上都存在有效日收益且前一日键 PrevDay 相同，避免缺失日补 0 或跨缺口错配。
func AlignDailyReturns(series [][]DailyKeyedPoint) AlignedDailyReturns {
	m := len(series)
	if m == 0 {
		return AlignedDailyReturns{}
	}
	maps := make([]map[string]KeyedDailyReturn, m)
	for i, pts := range series {
		rets := DailyReturnsFromKeyedPoints(pts)
		if len(rets) == 0 {
			return AlignedDailyReturns{}
		}
		byDay := make(map[string]KeyedDailyReturn, len(rets))
		for _, r := range rets {
			byDay[r.Day] = r
		}
		maps[i] = byDay
	}

	// 从第 0 条序列出发求交集并验证全部序列的 PrevDay 一致。
	var commonDays []string
	for day, ref := range maps[0] {
		matched := true
		for i := 1; i < m; i++ {
			other, ok := maps[i][day]
			if !ok || other.PrevDay != ref.PrevDay {
				matched = false
				break
			}
		}
		if matched {
			commonDays = append(commonDays, day)
		}
	}
	if len(commonDays) == 0 {
		return AlignedDailyReturns{}
	}
	sort.Strings(commonDays)

	aligned := AlignedDailyReturns{
		AnchorDay: maps[0][commonDays[0]].PrevDay,
		Days:      commonDays,
		Times:     make([]time.Time, len(commonDays)),
		Returns:   make([][]float64, m),
	}
	for i := 0; i < m; i++ {
		aligned.Returns[i] = make([]float64, len(commonDays))
		if pt := maps[i][commonDays[0]].PrevTime; pt.After(aligned.AnchorTime) {
			aligned.AnchorTime = pt
		}
	}

	alignedSet := make(map[string]struct{}, len(commonDays))
	for k, day := range commonDays {
		alignedSet[day] = struct{}{}
		var maxTime time.Time
		for i := 0; i < m; i++ {
			item := maps[i][day]
			aligned.Returns[i][k] = item.Return
			if item.Time.After(maxTime) {
				maxTime = item.Time
			}
		}
		aligned.Times[k] = maxTime
	}

	// 统计落在 (AnchorDay, LastDay] 区间内、至少出现在某条序列但因缺日或跨日错配被跳过的日期数。
	lastDay := commonDays[len(commonDays)-1]
	skipped := make(map[string]struct{})
	for i := 0; i < m; i++ {
		for day := range maps[i] {
			if day > aligned.AnchorDay && day <= lastDay {
				if _, ok := alignedSet[day]; !ok {
					skipped[day] = struct{}{}
				}
			}
		}
	}
	aligned.SkippedGapDays = len(skipped)
	return aligned
}

// PearsonCorrelation 计算两条等长序列的样本皮尔逊相关系数（与 pandas.DataFrame.corr / numpy.corrcoef 一致）。
// 仅纳入同位置均为有限值的样本对；有效样本不足 2 个或任一序列标准差不大于 ZeroStdEps 时返回 nil。
func PearsonCorrelation(x, y []float64) *float64 {
	n := min(len(x), len(y))
	if n < 2 {
		return nil
	}
	xs := make([]float64, 0, n)
	ys := make([]float64, 0, n)
	sumX, sumY := 0.0, 0.0
	for i := 0; i < n; i++ {
		vx, vy := x[i], y[i]
		if !isFinite(vx) || !isFinite(vy) {
			continue
		}
		xs = append(xs, vx)
		ys = append(ys, vy)
		sumX += vx
		sumY += vy
	}
	valid := len(xs)
	if valid < 2 {
		return nil
	}
	meanX := sumX / float64(valid)
	meanY := sumY / float64(valid)
	var covSum, varXSum, varYSum float64
	for i := 0; i < valid; i++ {
		dx := xs[i] - meanX
		dy := ys[i] - meanY
		covSum += float64(dx * dy)
		varXSum += float64(dx * dx)
		varYSum += float64(dy * dy)
	}
	denomN := float64(valid - 1)
	stdX := math.Sqrt(varXSum / denomN)
	stdY := math.Sqrt(varYSum / denomN)
	if !isPositiveFinite(stdX) || !isPositiveFinite(stdY) || stdX <= ZeroStdEps || stdY <= ZeroStdEps {
		return nil
	}
	denom := math.Sqrt(varXSum * varYSum)
	if !isPositiveFinite(denom) {
		return nil
	}
	corr := covSum / denom
	if !isFinite(corr) {
		return nil
	}
	if corr > 1 {
		corr = 1
	} else if corr < -1 {
		corr = -1
	}
	return FinitePtr(corr)
}

// ComputeCorrelationMatrix 计算多条等长日收益序列的对称皮尔逊相关系数矩阵。
// minSamples <= 0 时默认采用 MinCorrelationDays（60）；样本数低于 minSamples 时标记 InsufficientSample=true。
func ComputeCorrelationMatrix(series [][]float64, minSamples int) CorrelationMatrix {
	if minSamples <= 0 {
		minSamples = MinCorrelationDays
	}
	m := len(series)
	samples := 0
	if m > 0 {
		samples = len(series[0])
		for i := 1; i < m; i++ {
			if len(series[i]) < samples {
				samples = len(series[i])
			}
		}
	}
	values := make([][]*float64, m)
	for i := 0; i < m; i++ {
		values[i] = make([]*float64, m)
	}
	if samples >= 2 {
		for i := 0; i < m; i++ {
			xi := series[i][:samples]
			if PearsonCorrelation(xi, xi) != nil {
				one := 1.0
				values[i][i] = &one
			}
			for j := i + 1; j < m; j++ {
				c := PearsonCorrelation(xi, series[j][:samples])
				if c != nil {
					v1, v2 := *c, *c
					values[i][j] = &v1
					values[j][i] = &v2
				}
			}
		}
	}
	return CorrelationMatrix{
		Samples:            samples,
		MinSamples:         minSamples,
		InsufficientSample: samples < minSamples,
		Values:             values,
	}
}

// ComputeDownsideCorrelationMatrix 在等权参考组合日收益严格小于 0（< -ReturnFlatEps）的交易日上计算皮尔逊相关系数矩阵。
// 专用于识别“平时低相关、大跌一起崩”的尾部共振假分散；minSamples <= 0 时默认采用 MinDownsideCorrelationDays（20）。
func ComputeDownsideCorrelationMatrix(series [][]float64, minSamples int) CorrelationMatrix {
	if minSamples <= 0 {
		minSamples = MinDownsideCorrelationDays
	}
	m := len(series)
	if m == 0 {
		return CorrelationMatrix{MinSamples: minSamples, InsufficientSample: true}
	}
	n := len(series[0])
	for i := 1; i < m; i++ {
		if len(series[i]) < n {
			n = len(series[i])
		}
	}
	downside := make([][]float64, m)
	for i := 0; i < m; i++ {
		downside[i] = make([]float64, 0, n/2)
	}
	for t := 0; t < n; t++ {
		sum := 0.0
		valid := true
		for i := 0; i < m; i++ {
			v := series[i][t]
			if !isFinite(v) {
				valid = false
				break
			}
			sum += v
		}
		if !valid {
			continue
		}
		ew := sum / float64(m)
		if ew < -ReturnFlatEps {
			for i := 0; i < m; i++ {
				downside[i] = append(downside[i], series[i][t])
			}
		}
	}
	return ComputeCorrelationMatrix(downside, minSamples)
}

// ComputeDailySeriesStats 基于对齐日简单收益率序列重算累计收益、年化收益、年化波动率、日频夏普、最大回撤、卡玛与归零累计收益曲线。
func ComputeDailySeriesStats(returns []float64, annualDays float64) DailySeriesStats {
	curve := make([]float64, len(returns)+1)
	curve[0] = 0
	if len(returns) == 0 {
		return DailySeriesStats{CumulativeReturns: curve}
	}

	equity := 1.0
	dd := NewDrawdownTracker(1.0)
	var retTracker ReturnTracker
	bankrupt := false
	for i, r := range returns {
		if !bankrupt {
			if isFinite(r) {
				retTracker.Add(r)
				equity *= 1 + r
			}
			if !isFinite(equity) || equity <= 0 {
				equity = math.Max(0, equity)
				if !isFinite(equity) {
					equity = 0
				}
				dd.Add(time.Time{}, equity)
				bankrupt = true
			} else {
				dd.Add(time.Time{}, equity)
			}
		}
		curve[i+1] = equity - 1
	}

	out := DailySeriesStats{
		TotalReturn:       equity - 1,
		MaxDrawdown:       dd.Stats().MaxDrawdown,
		CumulativeReturns: curve,
		Bankrupt:          bankrupt,
	}
	if bankrupt || !isPositiveFinite(annualDays) {
		return out
	}
	out.AnnualizedReturn = AnnualizedReturn(out.TotalReturn, len(returns), annualDays)
	rs := retTracker.Stats(annualDays)
	out.AnnualizedVolatility = rs.AnnualizedVolatility
	out.DailySharpeRatio = rs.SharpeRatio
	if out.AnnualizedReturn != nil && out.MaxDrawdown > DrawdownEps {
		out.CalmarRatio = FinitePtr(*out.AnnualizedReturn / out.MaxDrawdown)
	}
	return out
}

// ComputeExcessStats 计算策略相对基准在对齐日收益上的累计超额收益、年化超额收益、年化跟踪误差与信息比率（IR）。
// 超额日收益 e_t = r_strategy[t] - r_benchmark[t]；年化超额 = mean(e) * annualDays，
// 跟踪误差 = std(e) * sqrt(annualDays)，IR = mean(e) / std(e) * sqrt(annualDays)。
func ComputeExcessStats(strategyReturns, benchmarkReturns []float64, annualDays float64) ExcessStats {
	n := min(len(strategyReturns), len(benchmarkReturns))
	if n == 0 {
		return ExcessStats{}
	}
	stratStats := ComputeDailySeriesStats(strategyReturns[:n], annualDays)
	benchStats := ComputeDailySeriesStats(benchmarkReturns[:n], annualDays)
	out := ExcessStats{
		ExcessTotalReturn: stratStats.TotalReturn - benchStats.TotalReturn,
	}
	if stratStats.Bankrupt || benchStats.Bankrupt || !isPositiveFinite(annualDays) || n < 2 {
		return out
	}
	excess := make([]float64, 0, n)
	for i := 0; i < n; i++ {
		if isFinite(strategyReturns[i]) && isFinite(benchmarkReturns[i]) {
			excess = append(excess, strategyReturns[i]-benchmarkReturns[i])
		}
	}
	if len(excess) < 2 {
		return out
	}
	rs := ComputeReturnStats(excess, annualDays)
	out.ExcessAnnualizedReturn = FinitePtr(rs.MeanReturn * annualDays)
	out.TrackingError = rs.AnnualizedVolatility
	out.InformationRatio = rs.SharpeRatio
	return out
}

// ComputeMarginalContribution 基于对齐日收益序列计算候选策略按固定比例 candidateWeight 加入原基准组合前后的近似边际贡献。
// baseWeights 会被自动归一化至和为 1；组合合成口径为 r_after[t] = (1 - candidateWeight) * r_before[t] + candidateWeight * r_candidate[t]。
func ComputeMarginalContribution(baseReturns [][]float64, baseWeights []float64, candidateReturns []float64, candidateWeight, annualDays float64) (MarginalContributionStats, error) {
	if len(baseReturns) == 0 || len(baseReturns) != len(baseWeights) {
		return MarginalContributionStats{}, errors.New("基准组合至少需要 1 个回放且权重数量须一致")
	}
	if !isFinite(candidateWeight) || candidateWeight <= 0 || candidateWeight >= 1 {
		return MarginalContributionStats{}, errors.New("candidate_weight 必须在 (0, 1) 区间内")
	}
	weightSum := 0.0
	for i, w := range baseWeights {
		if !isFinite(w) || w <= 0 {
			return MarginalContributionStats{}, fmt.Errorf("第 %d 个基准权重必须大于 0", i+1)
		}
		weightSum += w
	}
	if !isPositiveFinite(weightSum) {
		return MarginalContributionStats{}, errors.New("基准权重之和溢出或无效，请调小权重数值")
	}
	normWeights := make([]float64, len(baseWeights))
	for i, w := range baseWeights {
		normWeights[i] = w / weightSum
	}

	n := len(candidateReturns)
	for _, s := range baseReturns {
		if len(s) < n {
			n = len(s)
		}
	}
	if n == 0 {
		return MarginalContributionStats{}, errors.New("对齐日收益为空，无法计算边际贡献")
	}

	beforeRets := make([]float64, n)
	afterRets := make([]float64, n)
	candDownside := make([]float64, 0, n/2)
	baseDownside := make([]float64, 0, n/2)
	for t := 0; t < n; t++ {
		baseR := 0.0
		for i, s := range baseReturns {
			baseR += float64(normWeights[i] * s[t])
		}
		candR := candidateReturns[t]
		beforeRets[t] = baseR
		afterRets[t] = float64((1-candidateWeight)*baseR) + float64(candidateWeight*candR)
		if isFinite(baseR) && isFinite(candR) && baseR < -ReturnFlatEps {
			baseDownside = append(baseDownside, baseR)
			candDownside = append(candDownside, candR)
		}
	}

	before := ComputeDailySeriesStats(beforeRets, annualDays)
	after := ComputeDailySeriesStats(afterRets, annualDays)

	diffPtr := func(a, b *float64) *float64 {
		if a == nil || b == nil {
			return nil
		}
		return FinitePtr(*a - *b)
	}

	return MarginalContributionStats{
		NormalizedBaseWeights:            normWeights,
		CandidateWeight:                  candidateWeight,
		Before:                           before,
		After:                            after,
		DeltaTotalReturn:                 after.TotalReturn - before.TotalReturn,
		DeltaAnnualizedReturn:            diffPtr(after.AnnualizedReturn, before.AnnualizedReturn),
		DeltaAnnualizedVolatility:        diffPtr(after.AnnualizedVolatility, before.AnnualizedVolatility),
		DeltaDailySharpeRatio:            diffPtr(after.DailySharpeRatio, before.DailySharpeRatio),
		DeltaMaxDrawdown:                 after.MaxDrawdown - before.MaxDrawdown,
		CandidateBaseCorrelation:         PearsonCorrelation(candidateReturns[:n], beforeRets),
		CandidateBaseDownsideCorrelation: PearsonCorrelation(candDownside, baseDownside),
		BaseDownsideSamples:              len(baseDownside),
	}, nil
}
