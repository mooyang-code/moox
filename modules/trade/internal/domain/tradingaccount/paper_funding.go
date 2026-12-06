package tradingaccount

import (
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

// PaperSwapFill 是一笔永续成交对持仓的带符号变动（买为正、卖为负）。
type PaperSwapFill struct {
	ExchangeSymbol string
	TradedAt       int64
	Delta          shared.Decimal
}

// PaperSwapActivity 是推算结算时刻持仓用的数据：当前的永续持仓，以及某个时刻起（含）的永续成交，按时间升序。
// 模拟盘的持仓只由本地成交投影，所以任一时刻的持仓都能由当前持仓减去之后的成交推出来；前提是那之后的成交都还在：
// 模拟账户结束超过保留天数（账户配置，默认 5 天）的订单连同成交会被清理（runtime.OrderHistoryPruner），
// 清理边界不晚于最近一次结算所在整点的前一小时（即补算起点），所以补算要读的成交不会被删。
type PaperSwapActivity struct {
	Positions map[string]shared.Decimal
	Fills     []PaperSwapFill
}

// Sweep 返回从读取起点起按时间向前推进的持仓：先由当前持仓减去起点之后的全部成交得到起点时刻的持仓，再逐笔加回。
func (a PaperSwapActivity) Sweep() *PaperPositionSweep {
	positions := make(map[string]shared.Decimal, len(a.Positions))
	for symbol, quantity := range a.Positions {
		positions[symbol] = quantity
	}
	for _, fill := range a.Fills {
		positions[fill.ExchangeSymbol] = positions[fill.ExchangeSymbol].Sub(fill.Delta)
	}
	return &PaperPositionSweep{positions: positions, fills: a.Fills}
}

// Symbols 返回当前有持仓或读取起点之后有成交的合约：只有它们可能在起点之后的结算点上有持仓。
func (a PaperSwapActivity) Symbols() map[string]struct{} {
	symbols := make(map[string]struct{}, len(a.Positions)+len(a.Fills))
	for symbol, quantity := range a.Positions {
		if !quantity.IsZero() {
			symbols[symbol] = struct{}{}
		}
	}
	for _, fill := range a.Fills {
		symbols[fill.ExchangeSymbol] = struct{}{}
	}
	return symbols
}

// PaperPositionSweep 按时间向前推进的永续持仓，只能前进，不能后退。
type PaperPositionSweep struct {
	positions map[string]shared.Decimal
	fills     []PaperSwapFill
	next      int
}

// AdvanceTo 把持仓推进到结算时刻 at：严格早于 at 的成交算在持仓里，at 及之后的不算。
func (s *PaperPositionSweep) AdvanceTo(at int64) {
	for s.next < len(s.fills) && s.fills[s.next].TradedAt < at {
		fill := s.fills[s.next]
		s.positions[fill.ExchangeSymbol] = s.positions[fill.ExchangeSymbol].Add(fill.Delta)
		s.next++
	}
}

// Quantity 返回当前推进到的时刻某个合约的持仓，多为正、空为负。
func (s *PaperPositionSweep) Quantity(symbol string) shared.Decimal {
	return s.positions[symbol]
}

// ExposedUntil 报告从当前推进到的时刻到 to（含）之间是否有持仓不为零：现在就有持仓，或这段时间里有成交。
func (s *PaperPositionSweep) ExposedUntil(to int64) bool {
	for _, quantity := range s.positions {
		if !quantity.IsZero() {
			return true
		}
	}
	return s.next < len(s.fills) && s.fills[s.next].TradedAt <= to
}

// PaperFundingAmount 是一次结算记入余额的金额：-持仓数量 × 标记价格 × 费率。费率为正时多头支付、空头收到。
func PaperFundingAmount(quantity, markPrice, rate shared.Decimal) shared.Decimal {
	return quantity.Mul(markPrice).Mul(rate).Neg()
}
