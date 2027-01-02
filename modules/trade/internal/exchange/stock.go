package exchange

import (
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/packages/stockrule"
)

// A 股费用：佣金按比例、最低 5 元；印花税 0.05% 只收卖方；过户费 0.001% 买卖都收。
// 费率常量与 T+1 起算时刻统一取自公共包 packages/stockrule，确保模拟盘撮合与离线持仓簿零分叉。
var (
	stockMinCommission   = shared.MustDecimal(stockrule.AShareMinCommission)
	stockStampDutyRate   = shared.MustDecimal(stockrule.AShareStampDutyRate)
	stockTransferFeeRate = shared.MustDecimal(stockrule.AShareTransferFeeRate)
)

// AShareFee 是一笔 A 股成交（或预留）的全部费用。下单预留、下单容量、成交扣费三处都经 ExchangeRule.Fee 调它，算出来的数一致。
// notional 为 0 时没有费用（没有成交就不收最低佣金）。
func AShareFee(side Side, notional, commissionRate shared.Decimal) shared.Decimal {
	if notional.Cmp(shared.Zero()) <= 0 {
		return shared.Zero()
	}
	commission := notional.Mul(commissionRate)
	if commission.Cmp(stockMinCommission) < 0 {
		commission = stockMinCommission
	}
	fee := commission.Add(notional.Mul(stockTransferFeeRate))
	if side == SideSell {
		fee = fee.Add(notional.Mul(stockStampDutyRate))
	}
	return fee
}

// T1Since 返回 T+1 的起算时刻：北京时间当天零点。这之后的买入成交当天不能卖。
// 成交只会发生在交易时段内，所以按北京时间的自然日判断就是按交易日判断。只有 A 股是 T+1。
func T1Since(now time.Time) time.Time {
	return stockrule.T1Since(now)
}
