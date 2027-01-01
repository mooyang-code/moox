// Package perfmetrics 提供与采样频率无关的绩效统计纯函数与增量统计器。
//
// 所有函数均使用 float64，供策略回放（逐根 K 线口径）与交易组合绩效（逐交易日口径）各自喂入数据复用。
package perfmetrics

import (
	"math"
	"time"
)

const (
	// ReturnFlatEps 是区分正收益期、负收益期和平盘期的阈值，屏蔽浮点极小残差。
	ReturnFlatEps = 1e-12
	// ZeroStdEps 是判定波动率或下行偏差退化为 0 的阈值，避免常收益序列因浮点误差放大出无意义的极高比率。
	ZeroStdEps = 1e-12
	// DrawdownEps 是判定有效回撤的最小阈值，避免浮点微扰产生伪回撤区间。
	DrawdownEps = 1e-12
)

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func isPositiveFinite(v float64) bool {
	return v > 0 && isFinite(v)
}

// Point 是带时间戳的净值或权益采样点。
type Point struct {
	Time  time.Time
	Value float64
}

// DrawdownPoint 表示水下回撤序列上的一个点。
// Drawdown 为非正比例：0 表示处于高点，-0.1 表示较历史峰值回撤 10%。
type DrawdownPoint struct {
	Time     time.Time
	Drawdown float64
}

// DrawdownStats 描述一段净值或权益序列的最大回撤与当前回撤。
// MaxDrawdown 与 CurrentDrawdown 为非负比例：0.1 表示回撤 10%。
type DrawdownStats struct {
	MaxDrawdown     float64
	CurrentDrawdown float64
	PeakAt          time.Time
	TroughAt        time.Time
	RecoveredAt     time.Time
	DurationPeriods int
	RecoveryPeriods *int
}

// ReturnStats 描述一串周期收益率的分布与风险调整指标。
type ReturnStats struct {
	Count                int
	PositivePeriods      int
	NegativePeriods      int
	FlatPeriods          int
	MeanReturn           float64
	AnnualizedVolatility *float64
	SharpeRatio          *float64
	SortinoRatio         *float64
	WinRate              *float64
	PayoffRatio          *float64
}

// DrawdownTracker 增量跟踪峰值、最大回撤、恢复位置及水下回撤。
type DrawdownTracker struct {
	stats           DrawdownStats
	hasPeak         bool
	peak            float64
	peakAt          time.Time
	peakStep        int
	step            int
	maxDDPeak       float64
	maxDDTroughStep int
	maxDDRecovered  bool
}

// NewDrawdownTracker 以给定的初始基准值创建回撤跟踪器（适用于包含第 0 期初始权益的序列，如回放）。
// 若 initialPeak 非有限值，则退化为以首个有限点作为初始峰值。
func NewDrawdownTracker(initialPeak float64) DrawdownTracker {
	if !isFinite(initialPeak) {
		return DrawdownTracker{}
	}
	return DrawdownTracker{
		hasPeak: true,
		peak:    initialPeak,
	}
}

// NewSeriesDrawdownTracker 创建不预设初始基准值的回撤跟踪器（以首点为初始峰值，适用于净值序列）。
func NewSeriesDrawdownTracker() DrawdownTracker {
	return DrawdownTracker{}
}

// Add 喂入下一个时间点的净值或权益，返回该点的水下回撤点。
func (d *DrawdownTracker) Add(t time.Time, value float64) DrawdownPoint {
	if !isFinite(value) {
		underwater := 0.0
		if d.stats.CurrentDrawdown > 0 {
			underwater = -d.stats.CurrentDrawdown
		}
		return DrawdownPoint{Time: t, Drawdown: underwater}
	}
	d.step++
	if !d.hasPeak {
		d.hasPeak = true
		d.peak = value
		d.peakAt = t
		d.peakStep = d.step
		d.stats.CurrentDrawdown = 0
		return DrawdownPoint{Time: t, Drawdown: 0}
	}

	if d.stats.MaxDrawdown > 0 && !d.maxDDRecovered && (d.maxDDPeak <= 0 || value >= d.maxDDPeak*(1-DrawdownEps)) {
		d.maxDDRecovered = true
		d.stats.RecoveredAt = t
		periods := d.step - d.maxDDTroughStep
		d.stats.RecoveryPeriods = &periods
	}
	if value >= d.peak {
		d.peak = value
		d.peakAt = t
		d.peakStep = d.step
	}

	curDD := 0.0
	if d.peak > 0 {
		dd := 1 - value/d.peak
		if isFinite(dd) {
			if dd > DrawdownEps {
				curDD = dd
			}
			if dd > d.stats.MaxDrawdown && dd > DrawdownEps {
				d.stats.MaxDrawdown = dd
				d.maxDDPeak = d.peak
				d.maxDDTroughStep = d.step
				d.maxDDRecovered = false
				d.stats.PeakAt = d.peakAt
				d.stats.TroughAt = t
				d.stats.DurationPeriods = d.step - d.peakStep
				d.stats.RecoveredAt = time.Time{}
				d.stats.RecoveryPeriods = nil
			}
		}
	}
	d.stats.CurrentDrawdown = curDD

	underwater := 0.0
	if curDD > 0 {
		underwater = -curDD
	}
	return DrawdownPoint{Time: t, Drawdown: underwater}
}

// Stats 返回当前累积的回撤统计副本。
func (d DrawdownTracker) Stats() DrawdownStats {
	out := d.stats
	if d.stats.RecoveryPeriods != nil {
		v := *d.stats.RecoveryPeriods
		out.RecoveryPeriods = &v
	}
	return out
}

// ComputeDrawdown 以序列首点为初始峰值计算最大回撤统计与水下回撤序列。
func ComputeDrawdown(points []Point) (DrawdownStats, []DrawdownPoint) {
	tracker := NewSeriesDrawdownTracker()
	underwater := make([]DrawdownPoint, 0, len(points))
	for _, p := range points {
		underwater = append(underwater, tracker.Add(p.Time, p.Value))
	}
	return tracker.Stats(), underwater
}

// ComputeDrawdownFromInitial 以 initialPeak 作为第 0 期基准值计算最大回撤统计与水下回撤序列。
func ComputeDrawdownFromInitial(initialPeak float64, points []Point) (DrawdownStats, []DrawdownPoint) {
	tracker := NewDrawdownTracker(initialPeak)
	underwater := make([]DrawdownPoint, 0, len(points))
	for _, p := range points {
		underwater = append(underwater, tracker.Add(p.Time, p.Value))
	}
	return tracker.Stats(), underwater
}

// ReturnTracker 使用 Welford 算法增量累计周期收益率统计。
type ReturnTracker struct {
	count         int
	mean          float64
	m2            float64
	downsideSqSum float64
	positive      int
	negative      int
	flat          int
	positiveSum   float64
	negativeSum   float64
}

// Add 喂入一个周期收益率样本；NaN 与 Inf 会被忽略。
func (r *ReturnTracker) Add(periodReturn float64) {
	if !isFinite(periodReturn) {
		return
	}
	r.count++
	delta := periodReturn - r.mean
	r.mean += delta / float64(r.count)
	delta2 := periodReturn - r.mean
	r.m2 += float64(delta * delta2)
	if periodReturn < 0 {
		r.downsideSqSum += float64(periodReturn * periodReturn)
	}
	switch {
	case periodReturn > ReturnFlatEps:
		r.positive++
		r.positiveSum += periodReturn
	case periodReturn < -ReturnFlatEps:
		r.negative++
		r.negativeSum += periodReturn
	default:
		r.flat++
	}
}

// Count 返回已纳入统计的有效收益样本数。
func (r ReturnTracker) Count() int {
	return r.count
}

// Stats 按给定的年化周期数输出收益率统计；periodsPerYear 非正、非有限或样本不足 2 个时省略年化波动率、夏普与索提诺。
func (r ReturnTracker) Stats(periodsPerYear float64) ReturnStats {
	out := ReturnStats{
		Count:           r.count,
		PositivePeriods: r.positive,
		NegativePeriods: r.negative,
		FlatPeriods:     r.flat,
		MeanReturn:      r.mean,
	}
	if active := r.positive + r.negative; active > 0 {
		out.WinRate = FinitePtr(float64(r.positive) / float64(active))
	}
	if r.negative > 0 {
		avgNeg := math.Abs(r.negativeSum / float64(r.negative))
		if isPositiveFinite(avgNeg) {
			avgPos := 0.0
			if r.positive > 0 {
				avgPos = r.positiveSum / float64(r.positive)
			}
			if isFinite(avgPos) {
				out.PayoffRatio = FinitePtr(avgPos / avgNeg)
			}
		}
	}
	if !isPositiveFinite(periodsPerYear) || r.count < 2 || !isFinite(r.mean) {
		return out
	}

	scale := math.Sqrt(periodsPerYear)
	variance := r.m2 / float64(r.count-1)
	if variance < 0 {
		variance = 0
	}
	stdDev := math.Sqrt(variance)
	if isFinite(stdDev) {
		out.AnnualizedVolatility = FinitePtr(stdDev * scale)
		if stdDev > ZeroStdEps {
			out.SharpeRatio = FinitePtr((r.mean / stdDev) * scale)
		}
	}
	downsideDev := math.Sqrt(r.downsideSqSum / float64(r.count))
	if isFinite(downsideDev) && downsideDev > ZeroStdEps {
		out.SortinoRatio = FinitePtr((r.mean / downsideDev) * scale)
	}
	return out
}

// ComputeReturnStats 对整段周期收益率序列计算波动率、夏普、索提诺、胜率与盈亏比。
func ComputeReturnStats(returns []float64, periodsPerYear float64) ReturnStats {
	var tracker ReturnTracker
	for _, r := range returns {
		tracker.Add(r)
	}
	return tracker.Stats(periodsPerYear)
}

// PointReturns 从按时间排列的净值点序列提取相邻周期简单收益率。
// 前一点非正、任一点非有限或比值溢出时跳过该相邻对。
func PointReturns(points []Point) []float64 {
	if len(points) < 2 {
		return nil
	}
	out := make([]float64, 0, len(points)-1)
	for i := 1; i < len(points); i++ {
		prev := points[i-1].Value
		curr := points[i].Value
		if !isPositiveFinite(prev) || !isFinite(curr) {
			continue
		}
		r := curr/prev - 1
		if !isFinite(r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// AnnualizedReturn 由累计收益率、经历的周期数与年化周期数计算几何年化收益率。
// 周期数或年化系数非正/非有限、期末净值不为正（1+totalReturn <= 0）或结果溢出时返回 nil。
func AnnualizedReturn(totalReturn float64, periods int, periodsPerYear float64) *float64 {
	if periods <= 0 || !isPositiveFinite(periodsPerYear) || !isFinite(totalReturn) {
		return nil
	}
	if 1+totalReturn <= 0 {
		return nil
	}
	return FinitePtr(math.Pow(1+totalReturn, periodsPerYear/float64(periods)) - 1)
}

// CalmarRatio 计算卡玛比率（年化收益 / 最大回撤）；年化收益为空/非有限或最大回撤非正/非有限时返回 nil。
func CalmarRatio(annualizedReturn *float64, maxDrawdown float64) *float64 {
	if annualizedReturn == nil || !isFinite(*annualizedReturn) || !isPositiveFinite(maxDrawdown) {
		return nil
	}
	return FinitePtr(*annualizedReturn / maxDrawdown)
}

// FinitePtr 在 value 为有限浮点数时返回指针，否则返回 nil。
func FinitePtr(value float64) *float64 {
	if !isFinite(value) {
		return nil
	}
	return &value
}
