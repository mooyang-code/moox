package exposure

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// SpotHolding 是账户里一笔归策略管的现货（含股票）余额，同一资产的多个钱包已经合并成一笔。
type SpotHolding struct {
	Asset     string
	Total     shared.Decimal
	Available shared.Decimal
	Locked    shared.Decimal
}

// ManagedSpotHoldings 列出账户里归策略管的现货余额，整个交易模块只有这一份口径：
// 在受管资产集合里、不是结算资产、总量为正；同一资产的多个钱包余额合并；按资产名排序，各处顺序一致。
// 卖哪个标的、算不算零头、要不要估值由各调用方自己决定。
//
// 某个资产的余额不是合法数字时跳过这个资产，把错误并进返回的 err 里，其余资产照常返回：
// 一笔脏余额不该让整个账户的其余受管现货在清仓、减仓、剩余统计里整批消失。
// 调用方自己决定是整轮报错，还是记一笔错误后按返回的持仓继续。
func ManagedSpotHoldings(
	account store.TradingAccountRecord,
	managed map[string]struct{},
) ([]SpotHolding, error) {
	merged := make(map[string]*SpotHolding)
	var errs []error
	for _, balance := range account.SpotBalances() {
		if _, ok := managed[balance.Asset]; !ok || strings.EqualFold(balance.Asset, account.SettlementAsset) {
			continue
		}
		total, available, locked, err := balanceAmounts(balance)
		if err != nil {
			errs = append(errs, fmt.Errorf("资产 %s 的余额不是合法数字：%w", balance.Asset, err))
			continue
		}
		holding, exists := merged[balance.Asset]
		if !exists {
			merged[balance.Asset] = &SpotHolding{
				Asset: balance.Asset, Total: total, Available: available, Locked: locked,
			}
			continue
		}
		holding.Total = holding.Total.Add(total)
		holding.Available = holding.Available.Add(available)
		holding.Locked = holding.Locked.Add(locked)
	}
	holdings := make([]SpotHolding, 0, len(merged))
	for _, holding := range merged {
		if holding.Total.Cmp(shared.Zero()) <= 0 {
			continue
		}
		holdings = append(holdings, *holding)
	}
	sort.Slice(holdings, func(i, j int) bool { return holdings[i].Asset < holdings[j].Asset })
	return holdings, errors.Join(errs...)
}

// balanceAmounts 解析一笔余额。总量、可用量没填按零处理（交易所只给总量的钱包很常见）。
func balanceAmounts(balance store.AssetBalance) (total, available, locked shared.Decimal, err error) {
	if total, err = decimalOrZero(balance.Total); err != nil {
		return shared.Zero(), shared.Zero(), shared.Zero(), err
	}
	if available, err = decimalOrZero(balance.Available); err != nil {
		return shared.Zero(), shared.Zero(), shared.Zero(), err
	}
	// 冻结量读不出来时按零处理：它只用来推算当日买入的 T+1 部分，不能让整轮收敛失败。
	locked, lockedErr := shared.ParseDecimal(balance.Locked)
	if lockedErr != nil {
		locked = shared.Zero()
	}
	return total, available, locked, nil
}

// SwapPosition 是持仓表里归策略管的一笔持仓。Instrument 没找到时 Found 为假，Symbol 仍可用于报错和提示。
type SwapPosition struct {
	Symbol     exchange.SymbolKey
	Quantity   shared.Decimal
	Instrument store.InstrumentRecord
	Found      bool
}

// ManagedSwapPositions 列出持仓表里归策略管的持仓，整个交易模块只有这一份口径：
// 数量不为零、不是套利底仓的对冲腿（平掉它会留下没对冲的底仓现货）。找不到标的的持仓照样返回，
// 由调用方自己决定是阻塞、跳过还是告警。
func ManagedSwapPositions(
	positions []store.PositionRecord,
	index Instruments,
	settings fundsettings.Settings,
) ([]SwapPosition, error) {
	result := make([]SwapPosition, 0, len(positions))
	for _, position := range positions {
		quantity, err := shared.ParseDecimal(position.SignedQuantity)
		if err != nil {
			return nil, fmt.Errorf("持仓 %s 的数量不是合法数字：%w", position.ExchangeSymbol, err)
		}
		if quantity.IsZero() {
			continue
		}
		key := exchange.NewSymbolKey(position.MarketType, position.ExchangeSymbol)
		instrument, found := index.Symbol(key)
		if found && settings.IsArbitrageBase(instrument.BaseAsset) {
			continue
		}
		result = append(result, SwapPosition{
			Symbol: key, Quantity: quantity, Instrument: instrument, Found: found,
		})
	}
	return result, nil
}
