package replay

import (
	"math"
	"strconv"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/ledger"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
)

const (
	// returnFlatEps 是区分正收益期、负收益期和平盘期的阈值，屏蔽浮点极小残差。
	returnFlatEps = 1e-12
	// zeroStdEps 是判定波动率/下行偏差退化为 0 的阈值，避免常收益序列因浮点误差放大出无意义的极高比率。
	zeroStdEps = 1e-12
	// drawdownEps 是判定有效回撤的最小阈值，避免浮点微扰产生伪回撤区间。
	drawdownEps = 1e-12
	// riskMetricsLimitation 说明风险调整指标与周期胜率/盈亏比的计算口径。
	riskMetricsLimitation = "夏普与索提诺按无风险利率 0、逐期收益按全年 bar 数年化；胜率与盈亏比为逐期（bar）口径，非逐笔开平仓口径"
)

// Metrics 是回放的绩效与局限性说明，写入 metrics_json。
type Metrics struct {
	Bars                    int            `json:"bars"`
	OKBars                  int            `json:"ok_bars"`
	SkippedBars             int            `json:"skipped_bars"`
	SkipReasons             map[string]int `json:"skip_reasons,omitempty"`
	InitialEquity           float64        `json:"initial_equity"`
	FinalEquity             float64        `json:"final_equity"`
	TotalReturn             float64        `json:"total_return"`
	AnnualizedReturn        *float64       `json:"annualized_return,omitempty"`
	MaxDrawdown             float64        `json:"max_drawdown"`
	AnnualizedVolatility    *float64       `json:"annualized_volatility,omitempty"`
	SharpeRatio             *float64       `json:"sharpe_ratio,omitempty"`
	SortinoRatio            *float64       `json:"sortino_ratio,omitempty"`
	CalmarRatio             *float64       `json:"calmar_ratio,omitempty"`
	MaxDrawdownPeakAt       time.Time      `json:"max_drawdown_peak_at,omitzero"`
	MaxDrawdownTroughAt     time.Time      `json:"max_drawdown_trough_at,omitzero"`
	MaxDrawdownRecoveredAt  time.Time      `json:"max_drawdown_recovered_at,omitzero"`
	MaxDrawdownBars         int            `json:"max_drawdown_bars,omitempty"`
	MaxDrawdownRecoveryBars *int           `json:"max_drawdown_recovery_bars,omitempty"`
	PositiveBars            int            `json:"positive_bars"`
	NegativeBars            int            `json:"negative_bars"`
	FlatBars                int            `json:"flat_bars"`
	BarWinRate              *float64       `json:"bar_win_rate,omitempty"`
	BarPayoffRatio          *float64       `json:"bar_payoff_ratio,omitempty"`
	AverageTurnover         float64        `json:"average_turnover"`
	AverageHoldings         float64        `json:"average_holdings"`
	TotalFee                float64        `json:"total_fee"`
	UnfilledBars            int            `json:"unfilled_bars"`
	Liquidations            int            `json:"liquidations"`
	FirstBarEnd             time.Time      `json:"first_bar_end,omitzero"`
	LastBarEnd              time.Time      `json:"last_bar_end,omitzero"`
	// BankruptAt 是权益首次不超过 0（模拟爆仓）的那一期的 bar_end；没有爆仓时省略。此后各期空仓。
	BankruptAt  time.Time         `json:"bankrupt_at,omitzero"`
	Factors     map[string]string `json:"factors,omitempty"`
	Limitations []string          `json:"limitations"`
}

// accumulator 逐期累计绩效。
type accumulator struct {
	metrics        Metrics
	previousEquity float64
	peak           float64
	peakAt         time.Time
	peakBar        int
	maxDDPeak      float64
	maxDDTroughBar int
	maxDDRecovered bool
	bankruptFrozen bool
	returnCount    int
	returnMean     float64
	returnM2       float64
	downsideSqSum  float64
	positiveSum    float64
	negativeSum    float64
	turnoverSum    float64
	holdingsSum    float64
	periodsPerYr   float64
	minBars        int
	// notes 是按 key 区分的局限说明，noteOrder 是它们首次出现的顺序；finish 时接在固定的说明之后。
	notes     map[string]string
	noteOrder []string
}

func newAccumulator(initialEquity, periodsPerYear float64, minBars int) *accumulator {
	return &accumulator{
		metrics:        Metrics{InitialEquity: initialEquity, FinalEquity: initialEquity, SkipReasons: map[string]int{}},
		previousEquity: initialEquity,
		peak:           initialEquity,
		periodsPerYr:   periodsPerYear,
		minBars:        minBars,
	}
}

// minAnnualizedSpan 是给出年化收益所需的最短区间：一周。
const minAnnualizedSpan = 7 * 24 * time.Hour

// minAnnualizedBars 返回给出年化收益所需的最少根数：A 股是一周的 5 个交易日 × 每个交易日的根数（日线 5 根、5m 240 根），
// 其余按根数 × bar 时长不短于一周。
func minAnnualizedBars(calendar, bar string, duration time.Duration) int {
	if perDay := period.TradingDayBars(calendar, bar); perDay > 0 {
		return 5 * perDay
	}
	if duration <= 0 {
		return 0
	}
	return int((minAnnualizedSpan + duration - 1) / duration)
}

func (a *accumulator) add(barEnd time.Time, ok bool, reason string, outcome ledger.Outcome, holdings int) {
	m := &a.metrics
	if m.Bars == 0 {
		m.FirstBarEnd = barEnd
	}
	m.LastBarEnd = barEnd
	m.Bars++
	if ok {
		m.OKBars++
		a.turnoverSum += outcome.Turnover
	} else {
		m.SkippedBars++
		m.SkipReasons[reason]++
	}
	if len(outcome.Unfilled) > 0 {
		m.UnfilledBars++
	}
	m.Liquidations += len(outcome.Liquidated)
	if outcome.Bankrupt {
		m.BankruptAt = barEnd
	}
	m.TotalFee += outcome.Fee
	a.holdingsSum += float64(holdings)

	prevEquity := a.previousEquity
	a.previousEquity = outcome.EquityAfter
	if !a.bankruptFrozen {
		if prevEquity > 0 {
			a.addReturnSample(outcome.EquityAfter/prevEquity - 1)
		}
		if outcome.Bankrupt || outcome.EquityAfter <= 0 {
			// 爆仓或权益归零/转负当期的亏损样本纳入统计，此后各期空仓零收益不再喂入，避免稀释波动率与正负期占比。
			a.bankruptFrozen = true
		}
	}

	m.FinalEquity = outcome.EquityAfter
	if m.MaxDrawdown > 0 && !a.maxDDRecovered && (a.maxDDPeak <= 0 || outcome.EquityAfter >= a.maxDDPeak*(1-drawdownEps)) {
		a.maxDDRecovered = true
		m.MaxDrawdownRecoveredAt = barEnd
		bars := m.Bars - a.maxDDTroughBar
		m.MaxDrawdownRecoveryBars = &bars
	}
	if outcome.EquityAfter >= a.peak {
		a.peak = outcome.EquityAfter
		a.peakAt = barEnd
		a.peakBar = m.Bars
	}
	if a.peak > 0 {
		if drawdown := 1 - outcome.EquityAfter/a.peak; drawdown > m.MaxDrawdown && drawdown > drawdownEps {
			m.MaxDrawdown = drawdown
			a.maxDDPeak = a.peak
			a.maxDDTroughBar = m.Bars
			a.maxDDRecovered = false
			m.MaxDrawdownPeakAt = a.peakAt
			m.MaxDrawdownTroughAt = barEnd
			m.MaxDrawdownBars = m.Bars - a.peakBar
			m.MaxDrawdownRecoveredAt = time.Time{}
			m.MaxDrawdownRecoveryBars = nil
		}
	}
}

func (a *accumulator) addReturnSample(barReturn float64) {
	if math.IsNaN(barReturn) || math.IsInf(barReturn, 0) {
		return
	}
	a.returnCount++
	delta := barReturn - a.returnMean
	a.returnMean += delta / float64(a.returnCount)
	delta2 := barReturn - a.returnMean
	a.returnM2 += delta * delta2
	if barReturn < 0 {
		a.downsideSqSum += barReturn * barReturn
	}
	switch {
	case barReturn > returnFlatEps:
		a.metrics.PositiveBars++
		a.positiveSum += barReturn
	case barReturn < -returnFlatEps:
		a.metrics.NegativeBars++
		a.negativeSum += barReturn
	default:
		a.metrics.FlatBars++
	}
}

// setNote 设置一条按 key 区分的局限说明：同一 key 只保留最新的一条（例如多次截短只留最后一次的终点）。
func (a *accumulator) setNote(key, text string) {
	if a.notes == nil {
		a.notes = make(map[string]string)
	}
	if _, ok := a.notes[key]; !ok {
		a.noteOrder = append(a.noteOrder, key)
	}
	a.notes[key] = text
}

func (a *accumulator) finish() Metrics {
	m := a.metrics
	if len(a.noteOrder) > 0 {
		m.Limitations = append([]string(nil), m.Limitations...)
		for _, key := range a.noteOrder {
			m.Limitations = append(m.Limitations, a.notes[key])
		}
	}
	if m.InitialEquity > 0 {
		m.TotalReturn = m.FinalEquity/m.InitialEquity - 1
	}
	// 年化只在区间不短于一周时给出：更短的区间外推一年没有意义，还可能溢出为 +Inf 导致指标无法编码。
	if note := a.annualize(&m); note != "" {
		m.Limitations = append(append([]string(nil), m.Limitations...), note)
	}
	a.computeRiskMetrics(&m)
	if m.OKBars > 0 {
		m.AverageTurnover = a.turnoverSum / float64(m.OKBars)
	}
	if m.Bars > 0 {
		m.AverageHoldings = a.holdingsSum / float64(m.Bars)
	}
	if len(m.SkipReasons) == 0 {
		m.SkipReasons = nil
	}
	return m.rounded()
}

func (a *accumulator) computeRiskMetrics(m *Metrics) {
	if active := m.PositiveBars + m.NegativeBars; active > 0 {
		m.BarWinRate = finitePtr(float64(m.PositiveBars) / float64(active))
	}
	if m.NegativeBars > 0 {
		avgNeg := math.Abs(a.negativeSum / float64(m.NegativeBars))
		if avgNeg > 0 {
			avgPos := 0.0
			if m.PositiveBars > 0 {
				avgPos = a.positiveSum / float64(m.PositiveBars)
			}
			m.BarPayoffRatio = finitePtr(avgPos / avgNeg)
		}
	}
	if m.AnnualizedReturn != nil && m.MaxDrawdown > 0 {
		m.CalmarRatio = finitePtr(*m.AnnualizedReturn / m.MaxDrawdown)
	}
	if m.Bars < a.minBars || a.periodsPerYr <= 0 || a.returnCount < 2 {
		return
	}
	scale := math.Sqrt(a.periodsPerYr)
	variance := a.returnM2 / float64(a.returnCount-1)
	if variance < 0 {
		variance = 0
	}
	stdDev := math.Sqrt(variance)
	m.AnnualizedVolatility = finitePtr(stdDev * scale)

	if a.bankruptFrozen || m.FinalEquity <= 0 {
		return
	}
	if stdDev > zeroStdEps {
		m.SharpeRatio = finitePtr((a.returnMean / stdDev) * scale)
	}
	downsideDev := math.Sqrt(a.downsideSqSum / float64(a.returnCount))
	if downsideDev > zeroStdEps {
		m.SortinoRatio = finitePtr((a.returnMean / downsideDev) * scale)
	}
}

func finitePtr(value float64) *float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}

// annualize 计算年化收益；不给出时返回说明原因的局限性条目。
func (a *accumulator) annualize(m *Metrics) string {
	if m.Bars == 0 || a.periodsPerYr <= 0 {
		return ""
	}
	if m.Bars < a.minBars {
		return "区间不足一周，不给出年化收益"
	}
	if 1+m.TotalReturn <= 0 {
		return "期末权益不为正，不给出年化收益"
	}
	annualized := math.Pow(1+m.TotalReturn, a.periodsPerYr/float64(m.Bars)) - 1
	if math.IsNaN(annualized) || math.IsInf(annualized, 0) {
		return "年化结果溢出，不给出年化收益"
	}
	m.AnnualizedReturn = &annualized
	return ""
}

// periodsPerYear 返回一年的 bar 数：A 股按 244 个交易日 × 每个交易日的根数（日线 244、5m 244×48），其余按自然时间。
func periodsPerYear(calendar, bar string, duration time.Duration) float64 {
	if perDay := period.TradingDayBars(calendar, bar); perDay > 0 {
		return float64(period.StockTradingDaysPerYear * perDay)
	}
	if duration <= 0 {
		return 0
	}
	return float64(365*24*time.Hour) / float64(duration)
}

// limitations 是每份回放报告都要标注的局限；用到永续时再注明资金费与强平。
// slippageBps 是回放的滑点（基点）：为 0 时说明不含滑点，否则说明成交价按收盘价加减这个比例。
func limitations(liquidateAfter int, usesTags, usesSwap bool, fundingColumn string, slippageBps float64) []string {
	fill, cost := "研究回放：按当期 close 成交的理想化假设，与实盘在 bar_end 之后成交不同", "手续费只按实际成交额计；不含滑点与盘口冲击"
	if slippageBps > 0 {
		fill = "研究回放：按当期 close 加减滑点成交的理想化假设，与实盘在 bar_end 之后成交不同"
		cost = "成交价按当期 close 加减 " + strconv.FormatFloat(slippageBps, 'f', -1, 64) + " bps 滑点（买入上浮、卖出下浮），手续费按收盘价的成交额计；费用不含滑点成本，滑点只体现在权益里；不含盘口冲击"
	}
	notes := []string{
		fill,
		"区间内历史行版本未验证：因子结果行不携带版本，只核对了回放开始时的因子定义指纹",
		"基础集合取每期有行的标的，与实时事件名单可能不同；数据集的全部标的绑定（含已停用）都参与读取",
		cost,
	}
	// 清算阈值为 0 表示不清算（股票成员的账本：停牌时按最后价格保持持仓）。
	if liquidateAfter > 0 {
		notes = append(notes, "持有标的连续缺价 "+itoa(liquidateAfter)+" 期后在 ok 期按最后价清算（研究假设）")
	} else {
		notes = append(notes, "缺价（停牌）的持仓按最后价格保持，不清算；成员净值只用于分配")
	}
	if usesTags {
		notes = append(notes, "标签只有当前成员关系：按标签选池存在幸存者偏差")
	}
	switch {
	case usesSwap && fundingColumn != "":
		notes = append(notes, "永续按收盘价逐期结算盈亏、不占用现金：资金费按 "+fundingColumn+" 列结算（上一根收盘调仓之前的持仓乘本根费率），不模拟强平与保证金率")
	case usesSwap:
		notes = append(notes, "永续按收盘价逐期结算盈亏、不占用现金：未计资金费，不模拟强平与保证金率")
	}
	notes = append(notes, riskMetricsLimitation)
	return notes
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := ""
	for value > 0 {
		digits = string(rune('0'+value%10)) + digits
		value /= 10
	}
	return digits
}
