package replay

import (
	"math"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/ledger"
)

// 回放输出的精度规范（只作用于写入记录的输出，不改变账本模拟的内部状态）：
// 逐期金额、权益、收益、换手、费用、滑点、资金费、持仓市值、持仓数量，以及汇总中的权益、累计收益、平均单边换手、累计成交额/费用/滑点/资金费保留 8 位小数（避免初始权益为 1 时把小额费用或滑点抹成 0）；
// 其余汇总比率类指标（最大回撤、年化收益、波动率、夏普、索提诺、卡玛、参考 Fitness、胜率、盈亏比、平均持仓数）与 Margin（bps，0.0001 bps 等价于 1e-8 比例）保留 4 位小数；
// 价格是输入数据，原样保留。
const (
	ratioPlaces    = 4
	barPlaces      = 8
	quantityPlaces = 8
)

func roundPlaces(value float64, places int) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return value
	}
	factor := math.Pow(10, float64(places))
	scaled := value * factor
	// 放大后超过 2^52 时浮点的分辨率已经粗于所需的小数精度（取整不改变值），而且很大的值放大会溢出成 Inf：原样返回。
	if math.IsInf(scaled, 0) || math.Abs(scaled) >= 1<<52 {
		return value
	}
	rounded := math.Round(scaled) / factor
	if rounded == 0 {
		return 0 // 避免 -0
	}
	return rounded
}

func round4(value float64) float64 { return roundPlaces(value, ratioPlaces) }

func round4Ptr(value *float64) *float64 {
	if value == nil {
		return nil
	}
	rounded := round4(*value)
	return &rounded
}

func round8(value float64) float64 { return roundPlaces(value, barPlaces) }

func round8Ptr(value *float64) *float64 {
	if value == nil {
		return nil
	}
	rounded := round8(*value)
	return &rounded
}

// roundedOutcome 返回按输出精度取整的账本变化副本。
func roundedOutcome(o ledger.Outcome) ledger.Outcome {
	o.EquityBefore, o.EquityAfter = round8(o.EquityBefore), round8(o.EquityAfter)
	o.Traded, o.Fee, o.Turnover = round8(o.Traded), round8(o.Fee), round8(o.Turnover)
	o.Slippage = round8(o.Slippage)
	o.Funding = round8(o.Funding)
	o.BuyScale = round8Ptr(o.BuyScale)
	o.SpotValue, o.SwapValue, o.SwapGrossValue = round8(o.SpotValue), round8(o.SwapValue), round8(o.SwapGrossValue)
	return o
}

// rounded 返回按输出精度取整的绩效副本。
func (m Metrics) rounded() Metrics {
	m.InitialEquity, m.FinalEquity = round8(m.InitialEquity), round8(m.FinalEquity)
	m.TotalReturn = round8(m.TotalReturn)
	m.MaxDrawdown = round4(m.MaxDrawdown)
	m.AverageTurnover = round8(m.AverageTurnover)
	m.AverageHoldings = round4(m.AverageHoldings)
	m.TotalTraded = round8(m.TotalTraded)
	m.TotalFee, m.TotalSlippage, m.TotalFunding = round8(m.TotalFee), round8(m.TotalSlippage), round8(m.TotalFunding)
	m.GrossMarginBps = round4Ptr(m.GrossMarginBps)
	m.NetMarginBps = round4Ptr(m.NetMarginBps)
	m.AnnualizedReturn = round4Ptr(m.AnnualizedReturn)
	m.AnnualizedVolatility = round4Ptr(m.AnnualizedVolatility)
	m.DailyAnnualizedVolatility = round4Ptr(m.DailyAnnualizedVolatility)
	m.SharpeRatio = round4Ptr(m.SharpeRatio)
	m.DailySharpeRatio = round4Ptr(m.DailySharpeRatio)
	m.SortinoRatio = round4Ptr(m.SortinoRatio)
	m.CalmarRatio = round4Ptr(m.CalmarRatio)
	m.Fitness = round4Ptr(m.Fitness)
	m.BarWinRate = round4Ptr(m.BarWinRate)
	m.BarPayoffRatio = round4Ptr(m.BarPayoffRatio)
	m.ExPostBeta = round4Ptr(m.ExPostBeta)
	m.CapacityP10 = round4Ptr(m.CapacityP10)
	if len(m.Yearly) > 0 {
		yearly := make([]PeriodBreakdown, len(m.Yearly))
		for i, item := range m.Yearly {
			yearly[i] = roundedPeriodBreakdown(item)
		}
		m.Yearly = yearly
	}
	if len(m.Quarterly) > 0 {
		quarterly := make([]PeriodBreakdown, len(m.Quarterly))
		for i, item := range m.Quarterly {
			quarterly[i] = roundedPeriodBreakdown(item)
		}
		m.Quarterly = quarterly
	}
	if m.WorstYear != nil {
		worst := roundedPeriodBreakdown(*m.WorstYear)
		m.WorstYear = &worst
	}
	if m.RecentTwoYears != nil {
		recent := roundedPeriodBreakdown(*m.RecentTwoYears)
		m.RecentTwoYears = &recent
	}
	if m.LegAttribution != nil {
		attr := LegAttribution{
			Long:  roundedLegMetrics(m.LegAttribution.Long),
			Short: roundedLegMetrics(m.LegAttribution.Short),
		}
		m.LegAttribution = &attr
	}
	if m.TotalTraded <= 0 {
		// 微小成交额经 round8 归零时，同步省略毛/净 Margin，避免输出 total_traded=0 却伴随非空 Margin 的矛盾结果。
		m.TotalTraded = 0
		m.GrossMarginBps = nil
		m.NetMarginBps = nil
	}
	if m.MaxDrawdown <= 0 {
		// 微小回撤修约后归零时，同步清空回撤起止区间与卡玛比率，避免输出 max_drawdown=0 却伴随巨额卡玛比率的矛盾结果。
		m.MaxDrawdown = 0
		m.CalmarRatio = nil
		m.MaxDrawdownPeakAt = time.Time{}
		m.MaxDrawdownTroughAt = time.Time{}
		m.MaxDrawdownRecoveredAt = time.Time{}
		m.MaxDrawdownBars = 0
		m.MaxDrawdownRecoveryBars = nil
	}
	return m
}

func roundedPeriodBreakdown(item PeriodBreakdown) PeriodBreakdown {
	item.TotalReturn = round8(item.TotalReturn)
	item.AnnualizedReturn = round4Ptr(item.AnnualizedReturn)
	item.MaxDrawdown = round4(item.MaxDrawdown)
	if item.MaxDrawdown <= 0 {
		item.MaxDrawdown = 0
	}
	item.DailySharpeRatio = round4Ptr(item.DailySharpeRatio)
	item.AverageTurnover = round8(item.AverageTurnover)
	item.TotalTraded = round8(item.TotalTraded)
	item.GrossMarginBps = round4Ptr(item.GrossMarginBps)
	item.NetMarginBps = round4Ptr(item.NetMarginBps)
	if item.TotalTraded <= 0 {
		item.TotalTraded = 0
		item.GrossMarginBps = nil
		item.NetMarginBps = nil
	}
	return item
}

func roundedLegMetrics(leg LegMetrics) LegMetrics {
	leg.PricePnL = round8(leg.PricePnL)
	leg.Fee = round8(leg.Fee)
	leg.Slippage = round8(leg.Slippage)
	leg.Funding = round8(leg.Funding)
	leg.NetPnL = round8(leg.NetPnL)
	leg.AverageExposure = round4(leg.AverageExposure)
	return leg
}
