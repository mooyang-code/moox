package order

import (
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

// OpensPosition 报告订单是否是开仓方向：合约是不带只减仓的单（超过持仓的反向单本来就拒绝），现货、股票是买入。
func OpensPosition(market exchange.MarketType, side exchange.Side, reduceOnly bool) bool {
	if exchange.RuleFor(market).ReduceOnly {
		return !reduceOnly
	}
	return side == exchange.SideBuy
}

// riskGuarded 报告下单时要不要查风控限制开仓：开仓方向、属于某个组合、且不是策略目标单。
// 目标单由组合暂停挡住，不查库。
func riskGuarded(market exchange.MarketType, spec orderdomain.OrderSpec) bool {
	return spec.Owner.Type != orderdomain.OwnerTarget && spec.Owner.LogicalAccountID != "" &&
		OpensPosition(market, spec.Side, spec.ReducePositionOnly)
}
