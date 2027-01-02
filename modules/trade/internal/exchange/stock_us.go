package exchange

import (
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/packages/stockrule"
)

// 美股费用，模拟盘口径（不是任何券商的实际收费）。全部常量集中在这里，费率调整时只改这一处：
//   - 佣金：成交额 × 账户配置的费率（模拟账户复用 taker 费率字段，建账户页面默认 0.0001），每笔最低 1 美元；
//   - SEC 费（Section 31）：只收卖出，成交额 × 20.60 / 1,000,000，向上取整到分。费率取自 SEC 2026 财年的费率公告
//     （2026-02-27 发布，2026-04-04 起生效，https://www.sec.gov/rules-regulations/fee-rate-advisories/2026-2）；
//   - FINRA 交易活动费（TAF）不收：它按卖出股数收（2026 年 0.000195 美元/股，每笔最多 9.79 美元），而费用函数只有成交额；
//     卖 1000 股约 0.2 美元，写成已知差别。
//
// 汇率不换算：账户以 USD 计价和结算。
var (
	usMinCommission = shared.MustDecimal(stockrule.USMinCommission)
	usSECFeeRate    = shared.MustDecimal(stockrule.USSECFeeRate)
	usCent          = shared.MustDecimal(stockrule.USPriceTick)
)

// USFee 是一笔美股成交（或预留）的全部费用。下单预留、下单容量、成交扣费三处都经 ExchangeRule.Fee 调它。
// notional 为 0 时没有费用（没有成交就不收最低佣金）。
func USFee(side Side, notional, commissionRate shared.Decimal) shared.Decimal {
	if notional.Cmp(shared.Zero()) <= 0 {
		return shared.Zero()
	}
	fee := notional.Mul(commissionRate)
	if fee.Cmp(usMinCommission) < 0 {
		fee = usMinCommission
	}
	if side == SideSell {
		fee = fee.Add(ceilToStep(notional.Mul(usSECFeeRate), usCent))
	}
	return fee
}

// ceilToStep 把正数向上取整到 step 的整数倍。
func ceilToStep(value, step shared.Decimal) shared.Decimal {
	floored := shared.FloorToStep(value, step)
	if floored.Cmp(value) != 0 {
		return floored.Add(step)
	}
	return floored
}
