// Package exposure 是一个执行账户“哪些持仓归策略管”的唯一视图：受管现货余额、持仓表里的策略持仓、
// 资产到卖出标的的对应，以及“剩下的算不算零头”。执行器、清仓、减仓、下架判断、权益估值、移除成员都从这里取，
// 各处只保留自己的决定（要不要下单、要不要阻塞、要不要估值），口径必须一致。
package exposure

import (
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// SpotDust 判断现货余额总量是不是下不了单的零头：按步长取整后低于最小数量，
// 或者按价格低于最小名义金额。price 不大于 0 表示拿不到报价，只比较最小数量。
// 规则本身解析不了时不算零头，交给调用方按剩余仓位处理。
// 整手交易的市场（A 股）没有零头：不足一手的零股可以一次卖完。
func SpotDust(total, price shared.Decimal, instrument store.InstrumentRecord) bool {
	if exchange.RuleFor(instrument.MarketType).BoardLot {
		return total.Cmp(shared.Zero()) <= 0
	}
	step, err := shared.ParseDecimal(instrument.ExchangeQuantityStep)
	if err != nil || step.Cmp(shared.Zero()) <= 0 {
		return false
	}
	minimum, err := decimalOrZero(instrument.MinExchangeQuantity)
	if err != nil {
		return false
	}
	floored := shared.FloorToStep(total, step)
	if floored.IsZero() || floored.Cmp(minimum) < 0 {
		return true
	}
	if price.Cmp(shared.Zero()) <= 0 {
		return false
	}
	rawMinNotional, err := instrument.MinNotionalAt(price)
	if err != nil {
		return false
	}
	minNotional, err := decimalOrZero(rawMinNotional)
	if err != nil {
		return false
	}
	return minNotional.Cmp(shared.Zero()) > 0 && floored.Mul(price).Cmp(minNotional) < 0
}

func decimalOrZero(raw string) (shared.Decimal, error) {
	if strings.TrimSpace(raw) == "" {
		return shared.Zero(), nil
	}
	return shared.ParseDecimal(raw)
}
