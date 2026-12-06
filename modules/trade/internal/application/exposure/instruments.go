package exposure

import (
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// Instruments 是一个执行账户的标的索引，整个交易模块只有这一份口径：
// 按（市场，交易所代码）找标的，按现货基础资产找卖出标的。执行器、清仓、减仓、下架判断、权益估值共用，
// 保证“这个资产卖哪个标的”在各处结论一致。
type Instruments struct {
	settlement string
	bySymbol   map[exchange.SymbolKey]store.InstrumentRecord
	// spot 按大写的基础资产索引，含不可交易的标的：下架后剩下的余额也要能判断对应哪个标的。
	spot map[string]store.InstrumentRecord
}

// Index 建立账户标的索引。settlementAsset 是账户的结算资产。
func Index(instruments []store.InstrumentRecord, settlementAsset string) Instruments {
	index := Instruments{
		settlement: settlementAsset,
		bySymbol:   make(map[exchange.SymbolKey]store.InstrumentRecord, len(instruments)),
		spot:       make(map[string]store.InstrumentRecord),
	}
	for _, instrument := range instruments {
		index.bySymbol[exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol)] = instrument
		if !spotSellable(instrument, settlementAsset) {
			continue
		}
		asset := strings.ToUpper(instrument.BaseAsset)
		if current, exists := index.spot[asset]; exists && !preferSpot(current, instrument, settlementAsset) {
			continue
		}
		index.spot[asset] = instrument
	}
	return index
}

// SettlementAsset 返回建立索引时用的结算资产。
func (i Instruments) SettlementAsset() string { return i.settlement }

// Symbol 按（市场，交易所代码）找标的，不过滤状态。
func (i Instruments) Symbol(key exchange.SymbolKey) (store.InstrumentRecord, bool) {
	instrument, found := i.bySymbol[key]
	return instrument, found
}

// Spot 返回资产对应的现货（含股票）卖出标的，不过滤状态：下架、暂停交易的也返回，
// 由调用方自己决定能不能下单。
func (i Instruments) Spot(asset string) (store.InstrumentRecord, bool) {
	instrument, found := i.spot[strings.ToUpper(asset)]
	return instrument, found
}

// TradableSpot 返回资产对应的、当前可交易的现货卖出标的；挑中的那个不可交易时报告找不到。
func (i Instruments) TradableSpot(asset string) (store.InstrumentRecord, bool) {
	instrument, found := i.Spot(asset)
	if !found || !Tradable(instrument, i.settlement) {
		return store.InstrumentRecord{}, false
	}
	return instrument, true
}

// spotSellable 报告这个标的能不能用来买卖某个现货资产：持仓来自余额的市场（现货、股票），
// 计价资产是账户的结算资产，而且基础资产不是结算资产本身。合约标的的持仓在持仓表里，不能用来卖现货。
func spotSellable(instrument store.InstrumentRecord, settlementAsset string) bool {
	return exchange.RuleFor(instrument.MarketType).PositionFromBalance &&
		strings.EqualFold(instrument.QuoteAsset, settlementAsset) &&
		!strings.EqualFold(instrument.BaseAsset, settlementAsset)
}

// preferSpot 报告同一资产上 candidate 是否比 current 更该作为卖出标的：可交易的优先；
// 都可交易或都不可交易时标的 ID 小的优先。只看标的本身，与它在列表里的先后无关，各处挑出的是同一个。
func preferSpot(current, candidate store.InstrumentRecord, settlementAsset string) bool {
	currentOK, candidateOK := Tradable(current, settlementAsset), Tradable(candidate, settlementAsset)
	if currentOK != candidateOK {
		return candidateOK
	}
	return candidate.InstrumentID < current.InstrumentID
}

// Tradable 判断标的在该结算资产下是否可交易。
func Tradable(instrument store.InstrumentRecord, settlementAsset string) bool {
	return exchange.StatusTradable(instrument.Status) &&
		(instrument.SettlementAsset == "" || strings.EqualFold(instrument.SettlementAsset, settlementAsset))
}
