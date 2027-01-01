package sim

import (
	"math"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/ledger"
)

// 输出精度规范（只作用于写入记录的输出，不改变账本模拟的内部状态）：
// 逐期金额、权益、收益、换手、费用、滑点、资金费、持仓市值、持仓数量，以及汇总中的权益、累计收益、平均单边换手、
// 累计成交额/费用/滑点/资金费保留 8 位小数（避免初始权益为 1 时把小额费用或滑点抹成 0）；
// 其余汇总比率类指标（最大回撤、年化收益、波动率、夏普、索提诺、卡玛、参考 Fitness、胜率、盈亏比、平均持仓数）
// 与 Margin（bps，0.0001 bps 等价于 1e-8 比例）保留 4 位小数；价格原样保留。
const (
	RatioPlaces    = 4
	BarPlaces      = 8
	QuantityPlaces = 8
)

// RoundPlaces 按指定小数位四舍五入，消除 -0，超大或非有限值原样返回。
func RoundPlaces(value float64, places int) float64 {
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

// Round4 保留 4 位小数。
func Round4(value float64) float64 { return RoundPlaces(value, RatioPlaces) }

// Round4Ptr 对可选指标保留 4 位小数。
func Round4Ptr(value *float64) *float64 {
	if value == nil {
		return nil
	}
	rounded := Round4(*value)
	return &rounded
}

// Round8 保留 8 位小数。
func Round8(value float64) float64 { return RoundPlaces(value, BarPlaces) }

// Round8Ptr 对可选金额指标保留 8 位小数。
func Round8Ptr(value *float64) *float64 {
	if value == nil {
		return nil
	}
	rounded := Round8(*value)
	return &rounded
}

// FormatEventQuantity 保留 8 位小数可读精度，但对小于 5e-9 的真实非零微仓保留原始数量，避免把实仓抹成 0。
func FormatEventQuantity(raw float64) float64 {
	if raw == 0 {
		return 0
	}
	if rounded := RoundPlaces(raw, QuantityPlaces); rounded != 0 {
		return rounded
	}
	return raw
}

// RoundedOutcome 返回按输出精度取整的账本变化副本。
func RoundedOutcome(o ledger.Outcome) ledger.Outcome {
	o.EquityBefore, o.EquityAfter = Round8(o.EquityBefore), Round8(o.EquityAfter)
	o.Traded, o.Fee, o.Turnover = Round8(o.Traded), Round8(o.Fee), Round8(o.Turnover)
	o.Slippage = Round8(o.Slippage)
	o.Funding = Round8(o.Funding)
	o.BuyScale = Round8Ptr(o.BuyScale)
	o.SpotValue, o.SwapValue, o.SwapGrossValue = Round8(o.SpotValue), Round8(o.SwapValue), Round8(o.SwapGrossValue)
	return o
}

// SnapshotPosition 是写入 positions_json 的一个持仓：带上标的与市场，键仍是 engine.TargetKey。
type SnapshotPosition struct {
	InstrumentID string `json:"instrument_id"`
	Market       string `json:"market"`
	ledger.Position
}

// SnapshotLedger 返回持仓与现金的拷贝（写入 positions_json），按输出精度取整。
func SnapshotLedger(book *ledger.Ledger) map[string]any {
	positions := make(map[string]SnapshotPosition, len(book.Positions))
	for id, position := range book.Positions {
		copied := *position
		copied.Quantity, copied.Value = RoundPlaces(copied.Quantity, QuantityPlaces), Round8(copied.Value)
		instrument, market := engine.SplitTargetKey(id)
		positions[id] = SnapshotPosition{InstrumentID: instrument, Market: market, Position: copied}
	}
	return map[string]any{"cash": Round8(book.Cash), "positions": positions}
}

// SnapshotLedgerFrom 根据 BarRecord 的只读现金与持仓值副本构造与 SnapshotLedger 逐字节等价的快照映射。
func SnapshotLedgerFrom(cash float64, raw map[string]ledger.Position) map[string]any {
	positions := make(map[string]SnapshotPosition, len(raw))
	for id, position := range raw {
		copied := position
		copied.Quantity, copied.Value = RoundPlaces(copied.Quantity, QuantityPlaces), Round8(copied.Value)
		instrument, market := engine.SplitTargetKey(id)
		positions[id] = SnapshotPosition{InstrumentID: instrument, Market: market, Position: copied}
	}
	return map[string]any{"cash": Round8(cash), "positions": positions}
}

// Rounded 返回按输出精度取整的绩效副本。
func (m Metrics) Rounded() Metrics {
	m.InitialEquity, m.FinalEquity = Round8(m.InitialEquity), Round8(m.FinalEquity)
	m.TotalReturn = Round8(m.TotalReturn)
	m.MaxDrawdown = Round4(m.MaxDrawdown)
	m.AverageTurnover = Round8(m.AverageTurnover)
	m.AverageHoldings = Round4(m.AverageHoldings)
	m.TotalTraded = Round8(m.TotalTraded)
	m.TotalFee, m.TotalSlippage, m.TotalFunding = Round8(m.TotalFee), Round8(m.TotalSlippage), Round8(m.TotalFunding)
	m.GrossMarginBps = Round4Ptr(m.GrossMarginBps)
	m.NetMarginBps = Round4Ptr(m.NetMarginBps)
	m.AnnualizedReturn = Round4Ptr(m.AnnualizedReturn)
	m.AnnualizedVolatility = Round4Ptr(m.AnnualizedVolatility)
	m.DailyAnnualizedVolatility = Round4Ptr(m.DailyAnnualizedVolatility)
	m.SharpeRatio = Round4Ptr(m.SharpeRatio)
	m.DailySharpeRatio = Round4Ptr(m.DailySharpeRatio)
	m.SortinoRatio = Round4Ptr(m.SortinoRatio)
	m.CalmarRatio = Round4Ptr(m.CalmarRatio)
	m.Fitness = Round4Ptr(m.Fitness)
	m.BarWinRate = Round4Ptr(m.BarWinRate)
	m.BarPayoffRatio = Round4Ptr(m.BarPayoffRatio)
	m.ExPostBeta = Round4Ptr(m.ExPostBeta)
	m.CapacityP10 = Round4Ptr(m.CapacityP10)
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
		// 微小成交额经 Round8 归零时，同步省略毛/净 Margin，避免输出 total_traded=0 却伴随非空 Margin 的矛盾结果。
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
	item.TotalReturn = Round8(item.TotalReturn)
	item.AnnualizedReturn = Round4Ptr(item.AnnualizedReturn)
	item.MaxDrawdown = Round4(item.MaxDrawdown)
	if item.MaxDrawdown <= 0 {
		item.MaxDrawdown = 0
	}
	item.DailySharpeRatio = Round4Ptr(item.DailySharpeRatio)
	item.AverageTurnover = Round8(item.AverageTurnover)
	item.TotalTraded = Round8(item.TotalTraded)
	item.GrossMarginBps = Round4Ptr(item.GrossMarginBps)
	item.NetMarginBps = Round4Ptr(item.NetMarginBps)
	if item.TotalTraded <= 0 {
		item.TotalTraded = 0
		item.GrossMarginBps = nil
		item.NetMarginBps = nil
	}
	return item
}

func roundedLegMetrics(leg LegMetrics) LegMetrics {
	leg.PricePnL = Round8(leg.PricePnL)
	leg.Fee = Round8(leg.Fee)
	leg.Slippage = Round8(leg.Slippage)
	leg.Funding = Round8(leg.Funding)
	leg.NetPnL = Round8(leg.NetPnL)
	leg.AverageExposure = Round4(leg.AverageExposure)
	return leg
}
