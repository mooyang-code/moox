package operator

import (
	"context"

	"github.com/mooyang-code/moox/modules/trade/internal/application/exposure"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// fundSettingsOf 读取执行账户所属组合的资金设置，和执行器、受管资产同一个入口：账户不在任何组合里才取默认值，
// 数值字段坏了取默认值，排除字段坏了或其他读错误一律返回错误，清仓这一轮不下单。每个账户每轮只读一次。
func (s *Service) fundSettingsOf(ctx context.Context, spaceID, tradingAccountID string) (fundsettings.Settings, error) {
	return s.Store.FundSettingsForAccount(ctx, spaceID, tradingAccountID)
}

// instrumentIndex 是账户标的的索引：不带可交易过滤，已下架的标的也能判断是否在清仓范围内。
type instrumentIndex struct {
	// bySymbol 按（市场，交易所代码）找标的，所有状态。
	bySymbol map[exchange.SymbolKey]store.InstrumentRecord
	// spot 按基础资产找现货卖出标的（计价资产等于结算资产），有可交易的优先。
	spot map[string]store.InstrumentRecord
}

func newInstrumentIndex(instruments []store.InstrumentRecord, settlementAsset string) instrumentIndex {
	index := instrumentIndex{
		bySymbol: make(map[exchange.SymbolKey]store.InstrumentRecord, len(instruments)),
		spot:     make(map[string]store.InstrumentRecord),
	}
	for _, instrument := range instruments {
		index.bySymbol[exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol)] = instrument
		if !exchange.RuleFor(instrument.MarketType).PositionFromBalance ||
			instrument.QuoteAsset != settlementAsset || instrument.BaseAsset == settlementAsset {
			continue
		}
		current, exists := index.spot[instrument.BaseAsset]
		if !exists || (!exposure.Tradable(current, settlementAsset) && exposure.Tradable(instrument, settlementAsset)) {
			index.spot[instrument.BaseAsset] = instrument
		}
	}
	return index
}

// flattenScope 是一次清仓或减仓要处理的范围：只看哪个标的，以及减仓时每个持仓要减到多少。
type flattenScope struct {
	// instrumentID 非空时清仓的每一步（撤单、平仓、剩余统计）都只看这个标的。
	instrumentID string
	// targets 是减仓要收敛到的持仓数量（键：执行账户|标的 ID，值带符号）。为空表示全部清到零；
	// 减仓发起时一次写定，之后各轮都收敛到这个数量，重试不会再减一次。
	targets map[string]shared.Decimal
	// reducing 为真时只处理 targets 里有的持仓。
	reducing bool
	// ensureTargets 在账户撤单、确认、同步之后计算并落库这个账户的减仓目标，只在第一次计算，之后沿用。
	ensureTargets func(ctx context.Context, tradingAccountID string, settings fundsettings.Settings) error
	// settings 是这个账户这一轮读到的资金设置（flattenAccount 读一次，平仓、剩余统计、减仓目标共用）。
	settings fundsettings.Settings
}

// narrow 报告范围是否被收窄：只平一个标的，或减仓（只处理登记过的持仓）。收窄时范围外的资产和持仓一律跳过。
func (s flattenScope) narrow() bool { return s.instrumentID != "" || s.reducing }

func (s flattenScope) includes(instrumentID string) bool {
	return s.instrumentID == "" || s.instrumentID == instrumentID
}

func scopeKey(tradingAccountID, instrumentID string) string {
	return tradingAccountID + "|" + instrumentID
}

// target 返回持仓要收敛到的数量；减仓里没有登记的持仓（发起之后才出现的）不在范围内。
func (s flattenScope) target(tradingAccountID, instrumentID string) (shared.Decimal, bool) {
	if !s.reducing {
		return shared.Zero(), true
	}
	value, found := s.targets[scopeKey(tradingAccountID, instrumentID)]
	return value, found
}

// excess 返回持仓超出目标的数量（保持持仓方向，绝对值为要减掉的量）；没有超出时返回零。
func excess(current, target shared.Decimal) shared.Decimal {
	if current.Abs().Cmp(target.Abs()) <= 0 {
		return shared.Zero()
	}
	return current.Sub(target)
}

// orderInScope 报告订单是否在清仓范围内：只平一个标的时，别的标的的订单不动。
func (s flattenScope) orderInScope(order store.OrderRecord) bool {
	return s.includes(order.InstrumentID)
}
