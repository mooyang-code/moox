package replay

import (
	"math"
	"strconv"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/ledger"
	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/packages/perfmetrics"
)

const (
	// riskMetricsLimitation 说明风险调整指标与周期胜率/盈亏比的计算口径。
	riskMetricsLimitation = "夏普与索提诺按无风险利率 0、逐期收益按全年 bar 数年化；胜率与盈亏比为逐期（bar）口径，非逐笔开平仓口径"
	// qualityMetricsLimitation 说明日频夏普、参考 Fitness 与毛/净 Margin 的计算口径。
	qualityMetricsLimitation = "日频夏普与日频波动按每日末权益重采样年化（加密按 UTC 日/365 天，股票按交易日/244 天；加密首尾非整日各计一日）；参考 Fitness 按线性年化日收益与平均总敞口换算为 BRAIN 口径，仅作参考、不作硬准入；毛/净 Margin 为单位总成交额盈亏（bps）"
	// exactRebalanceLimitation 是没有设调仓阈值时的说明。
	exactRebalanceLimitation = "每根都精确调到目标金额；实盘按调仓阈值调，长期持有的策略手续费会偏高"
)

// Metrics 是回放的绩效与局限性说明，写入 metrics_json。
type Metrics struct {
	Bars                      int            `json:"bars"`
	OKBars                    int            `json:"ok_bars"`
	SkippedBars               int            `json:"skipped_bars"`
	SkipReasons               map[string]int `json:"skip_reasons,omitempty"`
	InitialEquity             float64        `json:"initial_equity"`
	FinalEquity               float64        `json:"final_equity"`
	TotalReturn               float64        `json:"total_return"`
	AnnualizedReturn          *float64       `json:"annualized_return,omitempty"`
	MaxDrawdown               float64        `json:"max_drawdown"`
	AnnualizedVolatility      *float64       `json:"annualized_volatility,omitempty"`
	DailyAnnualizedVolatility *float64       `json:"daily_annualized_volatility,omitempty"`
	SharpeRatio               *float64       `json:"sharpe_ratio,omitempty"`
	DailySharpeRatio          *float64       `json:"daily_sharpe_ratio,omitempty"`
	SortinoRatio              *float64       `json:"sortino_ratio,omitempty"`
	CalmarRatio               *float64       `json:"calmar_ratio,omitempty"`
	// Fitness 按平均总敞口换算至 BRAIN 等价口径，仅作参考，不作硬准入。
	Fitness                 *float64  `json:"fitness,omitempty"`
	MaxDrawdownPeakAt       time.Time `json:"max_drawdown_peak_at,omitzero"`
	MaxDrawdownTroughAt     time.Time `json:"max_drawdown_trough_at,omitzero"`
	MaxDrawdownRecoveredAt  time.Time `json:"max_drawdown_recovered_at,omitzero"`
	MaxDrawdownBars         int       `json:"max_drawdown_bars,omitempty"`
	MaxDrawdownRecoveryBars *int      `json:"max_drawdown_recovery_bars,omitempty"`
	PositiveBars            int       `json:"positive_bars"`
	NegativeBars            int       `json:"negative_bars"`
	FlatBars                int       `json:"flat_bars"`
	BarWinRate              *float64  `json:"bar_win_rate,omitempty"`
	BarPayoffRatio          *float64  `json:"bar_payoff_ratio,omitempty"`
	AverageTurnover         float64   `json:"average_turnover"`
	AverageHoldings         float64   `json:"average_holdings"`
	// TotalTraded 是全回放累计总成交额（买卖名义金额绝对值之和），用于核算毛/净 Margin（bps）。
	TotalTraded float64 `json:"total_traded"`
	TotalFee    float64 `json:"total_fee"`
	// TotalSlippage 是全回放累计滑点成本（未计滑点时省略）。
	TotalSlippage float64 `json:"total_slippage,omitempty"`
	// TotalFunding 是资金费净收入（收入为正、支出为负），与账本 Outcome.Funding 的符号相反；没有计资金费时省略。
	TotalFunding float64 `json:"total_funding,omitempty"`
	// GrossMarginBps 与 NetMarginBps 分别是单位总成交额的毛/净盈亏（bps）；零成交时省略。
	GrossMarginBps *float64  `json:"gross_margin_bps,omitempty"`
	NetMarginBps   *float64  `json:"net_margin_bps,omitempty"`
	UnfilledBars   int       `json:"unfilled_bars"`
	Liquidations   int       `json:"liquidations"`
	FirstBarEnd    time.Time `json:"first_bar_end,omitzero"`
	LastBarEnd     time.Time `json:"last_bar_end,omitzero"`
	// BankruptAt 是权益首次不超过 0（模拟爆仓）的那一期的 bar_end；没有爆仓时省略。此后各期空仓。
	BankruptAt time.Time `json:"bankrupt_at,omitzero"`
	// CalendarVersion 是执行该回放时内嵌交易日历清单的 data_version（加密货币 7×24 日历为空）。
	CalendarVersion string `json:"calendar_version,omitempty"`
	// ProgramVersion 是执行该回放的 strategy 程序版本号（packages/buildinfo.Current）。
	ProgramVersion string            `json:"program_version,omitempty"`
	Factors        map[string]string `json:"factors,omitempty"`
	Limitations    []string          `json:"limitations"`
}

// accumulator 逐期累计绩效。
type accumulator struct {
	metrics           Metrics
	previousEquity    float64
	drawdown          perfmetrics.DrawdownTracker
	returns           perfmetrics.ReturnTracker
	daily             perfmetrics.DailySampler
	dailyEnabled      bool
	dailyPeriodsYr    float64
	grossExposureSum  float64
	grossExposureBars int
	bankruptFrozen    bool
	turnoverSum       float64
	holdingsSum       float64
	periodsPerYr      float64
	minBars           int
	// notes 是按 key 区分的局限说明，noteOrder 是它们首次出现的顺序；finish 时接在固定的说明之后。
	notes     map[string]string
	noteOrder []string
}

func newAccumulator(initialEquity, periodsPerYear float64, minBars int) *accumulator {
	return &accumulator{
		metrics:        Metrics{InitialEquity: initialEquity, FinalEquity: initialEquity, SkipReasons: map[string]int{}},
		previousEquity: initialEquity,
		drawdown:       perfmetrics.NewDrawdownTracker(initialEquity),
		periodsPerYr:   periodsPerYear,
		minBars:        minBars,
	}
}

// newAccumulatorForBar 按日历与周期构造指标累计器，并启用与该日历一致的日频重采样（周期大于 1 天时省略日频指标）。
func newAccumulatorForBar(initialEquity float64, calendar, bar string, duration time.Duration) *accumulator {
	acc := newAccumulator(initialEquity, periodsPerYear(calendar, bar, duration), minAnnualizedBars(calendar, bar, duration))
	if dailyPerYr, dayKey := dailyConfig(calendar, bar, duration); dailyPerYr > 0 && dayKey != nil {
		acc.daily = perfmetrics.NewDailySampler(dayKey)
		acc.dailyEnabled = true
		acc.dailyPeriodsYr = dailyPerYr
	}
	return acc
}

// dailyConfig 返回日频重采样的年化交易/自然日数与 barEnd 到日期键的映射。
// 股票交易时段日历按市场当地交易日归组（244 天/年）；加密货币等 7×24 日历按 bar 开盘时刻所在的 UTC 自然日归组（365 天/年）；
// 周期大于 1 天（如 1w、1mo）无法向日频升采样，返回 0 省略日频指标。
func dailyConfig(calendar, bar string, duration time.Duration) (float64, func(time.Time) string) {
	if period.SessionCalendar(calendar) {
		if period.TradingDayBars(calendar, bar) <= 0 {
			return 0, nil
		}
		loc := period.MarketLocation(calendar)
		return float64(period.StockTradingDaysPerYear), func(barEnd time.Time) string {
			return barEnd.In(loc).Format("2006-01-02")
		}
	}
	if duration <= 0 || duration > 24*time.Hour {
		return 0, nil
	}
	return 365, func(barEnd time.Time) string {
		return barEnd.Add(-duration).UTC().Format("2006-01-02")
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
	m.TotalTraded += outcome.Traded
	m.TotalFee += outcome.Fee
	m.TotalSlippage += outcome.Slippage
	m.TotalFunding -= outcome.Funding
	a.holdingsSum += float64(holdings)

	prevEquity := a.previousEquity
	a.previousEquity = outcome.EquityAfter
	if !a.bankruptFrozen {
		if prevEquity > 0 {
			a.returns.Add(outcome.EquityAfter/prevEquity - 1)
		}
		if a.dailyEnabled {
			a.daily.Add(barEnd, outcome.EquityAfter)
		}
		if outcome.EquityAfter > 0 {
			gross := (outcome.SpotValue + outcome.SwapGrossValue) / outcome.EquityAfter
			if !math.IsNaN(gross) && !math.IsInf(gross, 0) && gross >= 0 {
				a.grossExposureSum += gross
				a.grossExposureBars++
			}
		}
		if outcome.Bankrupt || outcome.EquityAfter <= 0 {
			// 爆仓或权益归零/转负当期的亏损样本纳入统计，此后各期空仓零收益不再喂入，避免稀释波动率与正负期占比。
			a.bankruptFrozen = true
		}
	}

	m.FinalEquity = outcome.EquityAfter
	a.drawdown.Add(barEnd, outcome.EquityAfter)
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
	dd := a.drawdown.Stats()
	m.MaxDrawdown = dd.MaxDrawdown
	m.MaxDrawdownPeakAt = dd.PeakAt
	m.MaxDrawdownTroughAt = dd.TroughAt
	m.MaxDrawdownRecoveredAt = dd.RecoveredAt
	m.MaxDrawdownBars = dd.DurationPeriods
	m.MaxDrawdownRecoveryBars = dd.RecoveryPeriods
	// 年化只在区间不短于一周时给出：更短的区间外推一年没有意义，还可能溢出为 +Inf 导致指标无法编码。
	if note := a.annualize(&m); note != "" {
		m.Limitations = append(append([]string(nil), m.Limitations...), note)
	}
	a.computeRiskMetrics(&m)
	margin := perfmetrics.ComputeMargin(m.InitialEquity, m.FinalEquity, m.TotalTraded, m.TotalFee, m.TotalSlippage, m.TotalFunding)
	m.GrossMarginBps = margin.GrossMarginBps
	m.NetMarginBps = margin.NetMarginBps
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
	periodsForRisk := 0.0
	if m.Bars >= a.minBars && a.periodsPerYr > 0 {
		periodsForRisk = a.periodsPerYr
	}
	rs := a.returns.Stats(periodsForRisk)
	m.PositiveBars = rs.PositivePeriods
	m.NegativeBars = rs.NegativePeriods
	m.FlatBars = rs.FlatPeriods
	m.BarWinRate = rs.WinRate
	m.BarPayoffRatio = rs.PayoffRatio
	m.AnnualizedVolatility = rs.AnnualizedVolatility
	m.CalmarRatio = perfmetrics.CalmarRatio(m.AnnualizedReturn, m.MaxDrawdown)

	var dailyStats perfmetrics.ReturnStats
	hasDaily := false
	if a.dailyEnabled && m.Bars >= a.minBars && a.dailyPeriodsYr > 0 {
		dailyReturns := perfmetrics.DailyReturnsFromInitial(m.InitialEquity, a.daily.Points())
		dailyStats = perfmetrics.ComputeReturnStats(dailyReturns, a.dailyPeriodsYr)
		m.DailyAnnualizedVolatility = dailyStats.AnnualizedVolatility
		hasDaily = true
	}
	if a.bankruptFrozen || m.FinalEquity <= 0 {
		return
	}
	m.SharpeRatio = rs.SharpeRatio
	m.SortinoRatio = rs.SortinoRatio
	if hasDaily {
		m.DailySharpeRatio = dailyStats.SharpeRatio
	}
	if m.DailySharpeRatio != nil && a.grossExposureBars > 0 && a.periodsPerYr > 0 && a.dailyPeriodsYr > 0 && m.Bars > 0 {
		avgGross := a.grossExposureSum / float64(a.grossExposureBars)
		elapsedDays := float64(m.Bars) * a.dailyPeriodsYr / a.periodsPerYr
		if elapsedDays > 0 {
			linearAnnReturn := dailyStats.MeanReturn * a.dailyPeriodsYr
			dailyMooxTurnover := a.turnoverSum / elapsedDays
			m.Fitness = perfmetrics.BrainFitness(*m.DailySharpeRatio, linearAnnReturn, dailyMooxTurnover, avgGross)
		}
	}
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
	annualized := perfmetrics.AnnualizedReturn(m.TotalReturn, m.Bars, a.periodsPerYr)
	if annualized == nil {
		return "年化结果溢出，不给出年化收益"
	}
	m.AnnualizedReturn = annualized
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
// rebalanceThreshold 是调仓阈值：为 0 时说明每根精确调仓。
func limitations(liquidateAfter int, usesTags, usesSwap bool, fundingColumn string, slippageBps, rebalanceThreshold float64) []string {
	fill, cost := "研究回放：按当期 close 成交的理想化假设，与实盘在 bar_end 之后成交不同", "手续费只按实际成交额计；不含滑点与盘口冲击"
	if slippageBps > 0 {
		fill = "研究回放：按当期 close 加减滑点成交的理想化假设，与实盘在 bar_end 之后成交不同"
		cost = "成交价按当期 close 加减 " + strconv.FormatFloat(slippageBps, 'f', -1, 64) + " bps 滑点（买入上浮、卖出下浮），手续费按收盘价的成交额计；手续费不含滑点成本，滑点从权益扣除并单列 total_slippage；不含盘口冲击"
	}
	rebalance := exactRebalanceLimitation
	if rebalanceThreshold > 0 {
		rebalance = "差额不超过目标金额的 " + strconv.FormatFloat(roundPlaces(rebalanceThreshold*100, 4), 'f', -1, 64) + "% 时不调仓（开仓、清仓与反向照常成交）"
	}
	notes := []string{
		fill,
		"区间内历史行版本未验证：因子结果行不携带版本，只核对了回放开始时的因子定义指纹",
		"基础集合取每期有行的标的，与实时事件名单可能不同；数据集的全部标的绑定（含已停用）都参与读取",
		cost,
		rebalance,
	}
	// 清算阈值为 0 表示不清算（股票成员的账本：停牌时按最后价格保持持仓）。
	if liquidateAfter > 0 {
		notes = append(notes, "持有标的连续缺价 "+strconv.Itoa(liquidateAfter)+" 期后在 ok 期按最后价清算（研究假设）")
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
	notes = append(notes, riskMetricsLimitation, qualityMetricsLimitation)
	return notes
}
