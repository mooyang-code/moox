package perfmetrics

import (
	"math"
	"sort"
	"time"
)

const (
	// MinBetaSamples 是计算事后 Beta 所需的最低对齐日样本数，避免短区间噪声误导判断。
	MinBetaSamples = 30
)

// BetaStats 描述策略日收益对基准日收益的 OLS 回归斜率（事后 Beta）及实际参与回归的有效样本日数。
type BetaStats struct {
	Beta    *float64
	Samples int
}

// ComputeExPostBeta 计算策略收益序列对基准收益序列的 OLS 回归 Beta（Cov(y, x) / Var(x)）。
// 仅纳入两者同位置均为有限值的样本对；有效样本数不足 minSamples（至少为 2，传入 <= 0 时取 MinBetaSamples）
// 或基准方差退化为 0 时省略 Beta（Beta 为 nil，仍保留有效对齐样本数 Samples 便于诊断）。
func ComputeExPostBeta(strategyReturns, benchmarkReturns []float64, minSamples int) BetaStats {
	n := min(len(strategyReturns), len(benchmarkReturns))
	if minSamples <= 0 {
		minSamples = MinBetaSamples
	}
	if minSamples < 2 {
		minSamples = 2
	}
	if n == 0 {
		return BetaStats{}
	}
	xs := make([]float64, 0, n)
	ys := make([]float64, 0, n)
	sumX, sumY := 0.0, 0.0
	for i := 0; i < n; i++ {
		y, x := strategyReturns[i], benchmarkReturns[i]
		if !isFinite(y) || !isFinite(x) {
			continue
		}
		ys = append(ys, y)
		xs = append(xs, x)
		sumY += y
		sumX += x
	}
	valid := len(xs)
	if valid < minSamples {
		return BetaStats{Samples: valid}
	}
	meanX := sumX / float64(valid)
	meanY := sumY / float64(valid)
	covSum, varXSum := 0.0, 0.0
	for i := 0; i < valid; i++ {
		dx := xs[i] - meanX
		dy := ys[i] - meanY
		covSum += float64(dx * dy)
		varXSum += float64(dx * dx)
	}
	varX := varXSum / float64(valid-1)
	if !isPositiveFinite(varX) || math.Sqrt(varX) <= ZeroStdEps {
		return BetaStats{Samples: valid}
	}
	beta := (covSum / float64(valid-1)) / varX
	return BetaStats{
		Beta:    FinitePtr(beta),
		Samples: valid,
	}
}

// Percentile 按线性插值（与 numpy.percentile / pandas.quantile 默认口径一致）计算有限样本的 p 分位数（p ∈ [0, 1]）。
// 不修改输入切片；无有效有限样本或 p 超出 [0, 1] 时返回 nil。
func Percentile(values []float64, p float64) *float64 {
	if !isFinite(p) || p < 0 || p > 1 || len(values) == 0 {
		return nil
	}
	sorted := make([]float64, 0, len(values))
	for _, v := range values {
		if isFinite(v) {
			sorted = append(sorted, v)
		}
	}
	n := len(sorted)
	if n == 0 {
		return nil
	}
	sort.Float64s(sorted)
	if n == 1 {
		return FinitePtr(sorted[0])
	}
	pos := float64(p * float64(n-1))
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return FinitePtr(sorted[lo])
	}
	weight := pos - float64(lo)
	return FinitePtr(sorted[lo] + float64(weight*(sorted[hi]-sorted[lo])))
}

// ConsistencyRatio 计算样本外与样本内指标的一致性比值（oos / is）。
// 仅在两者均有有限值且样本内指标严格为正（> ZeroStdEps）时给出，避免负分母把双负结果扭曲为正一致性。
func ConsistencyRatio(inSample, outOfSample *float64) *float64 {
	if inSample == nil || outOfSample == nil {
		return nil
	}
	if !isFinite(*inSample) || !isFinite(*outOfSample) || *inSample <= ZeroStdEps {
		return nil
	}
	return FinitePtr(*outOfSample / *inSample)
}

// PeriodSample 是分期（分年、分季、近 2 年、IS/OOS 切分）绩效统计的逐根输入样本。
type PeriodSample struct {
	BarEnd      time.Time
	DayKey      string
	OK          bool
	Executed    bool
	EquityAfter float64
	Turnover    float64
	Traded      float64
	Fee         float64
	Slippage    float64
	// Funding 为资金费净收入（收入为正、支出为负），与 Metrics.TotalFunding 同号。
	Funding  float64
	Bankrupt bool
}

// PeriodStats 是一段连续周期的完整绩效摘要，供分年/分季拆解与 IS/OOS 切分共用同一口径。
type PeriodStats struct {
	Bars             int
	OKBars           int
	FirstBarEnd      time.Time
	LastBarEnd       time.Time
	StartEquity      float64
	EndEquity        float64
	TotalReturn      float64
	AnnualizedReturn *float64
	MaxDrawdown      float64
	SharpeRatio      *float64
	DailySharpeRatio *float64
	AverageTurnover  float64
	TotalTraded      float64
	TotalFee         float64
	TotalSlippage    float64
	TotalFunding     float64
	GrossMarginBps   *float64
	NetMarginBps     *float64
	// Bankrupt 为真表示本段开始前已爆仓或本段内发生爆仓/权益不大于 0。
	Bankrupt bool
}

// ComputePeriodStats 对一段连续周期样本计算收益、回撤、逐期/日频夏普、换手与毛/净 Margin。
// startEquity 为该段首根之前的期末权益（首段为回放初始权益，后续段为上一段的期末权益），保证相邻各段的
// (1 + TotalReturn) 连乘严格等于整段 (1 + TotalReturn)。
// dailyPeriodsPerYear <= 0 时省略日频夏普；minAnnualizedBars 控制年化收益与夏普所需的最少根数。
func ComputePeriodStats(startEquity float64, samples []PeriodSample, periodsPerYear float64, minAnnualizedBars int, dailyPeriodsPerYear float64, alreadyBankrupt bool) PeriodStats {
	out := PeriodStats{
		StartEquity: startEquity,
		EndEquity:   startEquity,
		Bankrupt:    alreadyBankrupt,
	}
	if len(samples) == 0 {
		return out
	}
	out.Bars = len(samples)
	out.FirstBarEnd = samples[0].BarEnd
	out.LastBarEnd = samples[len(samples)-1].BarEnd

	frozen := alreadyBankrupt || !isPositiveFinite(startEquity)
	prevEquity := startEquity
	var drawdown DrawdownTracker
	if !frozen {
		drawdown = NewDrawdownTracker(startEquity)
	}
	var retTracker ReturnTracker
	dailyEnabled := isPositiveFinite(dailyPeriodsPerYear)
	var dailySampler DailySampler

	turnoverSum := 0.0
	turnoverBars := 0
	for _, s := range samples {
		if s.OK {
			out.OKBars++
		}
		if s.Executed {
			turnoverSum += s.Turnover
			turnoverBars++
		}
		out.TotalTraded += s.Traded
		out.TotalFee += s.Fee
		out.TotalSlippage += s.Slippage
		out.TotalFunding += s.Funding
		out.EndEquity = s.EquityAfter

		if !frozen {
			if prevEquity > 0 && isFinite(s.EquityAfter) {
				retTracker.Add(s.EquityAfter/prevEquity - 1)
			}
			if dailyEnabled {
				dailySampler.AddWithKey(s.DayKey, s.BarEnd, s.EquityAfter)
			}
			drawdown.Add(s.BarEnd, s.EquityAfter)
			if s.Bankrupt || s.EquityAfter <= 0 {
				frozen = true
				out.Bankrupt = true
			}
		} else if s.Bankrupt || s.EquityAfter <= 0 {
			out.Bankrupt = true
		}
		prevEquity = s.EquityAfter
	}

	if turnoverBars > 0 {
		out.AverageTurnover = turnoverSum / float64(turnoverBars)
	}
	if !alreadyBankrupt && isPositiveFinite(startEquity) && isFinite(out.EndEquity) {
		out.TotalReturn = out.EndEquity/startEquity - 1
		out.MaxDrawdown = drawdown.Stats().MaxDrawdown
		margin := ComputeMargin(startEquity, out.EndEquity, out.TotalTraded, out.TotalFee, out.TotalSlippage, out.TotalFunding)
		out.GrossMarginBps = margin.GrossMarginBps
		out.NetMarginBps = margin.NetMarginBps
	}

	if out.Bankrupt || !isPositiveFinite(out.EndEquity) || !isPositiveFinite(startEquity) {
		return out
	}
	if out.Bars >= minAnnualizedBars && isPositiveFinite(periodsPerYear) {
		out.AnnualizedReturn = AnnualizedReturn(out.TotalReturn, out.Bars, periodsPerYear)
		rs := retTracker.Stats(periodsPerYear)
		out.SharpeRatio = rs.SharpeRatio
		if dailyEnabled {
			dailyReturns := DailyReturnsFromInitial(startEquity, dailySampler.Points())
			out.DailySharpeRatio = ComputeReturnStats(dailyReturns, dailyPeriodsPerYear).SharpeRatio
		}
	}
	return out
}
