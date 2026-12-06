package ashare

import (
	"context"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/stockfeed"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/stockquote"
)

// SettlementAsset 是 A 股的计价和结算资产。
const SettlementAsset = "CNY"

// 标的范围取自采集维护的 A 股标签：空间 stockcn 的 cn_a_share（沪深北全部股票），采集每小时第 23 分同步。
const (
	memberSpaceID = "stockcn"
	memberTagID   = "cn_a_share"
)

var (
	priceTick     = shared.MustDecimal("0.01")
	cageBuyRatio  = shared.MustDecimal("1.02")
	cageSellRatio = shared.MustDecimal("0.98")
)

// NewMarket 用腾讯快照、新浪不复权日线和采集的 cn_a_share 标签成员（经网关读 Storage）构造 A 股公共行情。
func NewMarket(gateway gatewayclient.Invoker, seed stockfeed.Seed) *stockfeed.Market {
	market := newMarket(stockquote.TencentClient{}.Snapshot, stockfeed.TagMembers(gateway, memberSpaceID, memberTagID), seed)
	market.PrevDailyClose = stockquote.SinaDailyClient{}.PrevTradingDayClose
	return market
}

// newMarket 用给定的快照和标的范围来源构造 A 股公共行情（NewMarket 用腾讯和 Storage；测试换成替身）。
//
// 标的表 = 标签成员加库里已有的 A 股标的：停用、退市但还有持仓的标的不能从表里消失（见 stockfeed.MemberInstruments）。
func newMarket(quotes stockfeed.QuoteSource, members stockfeed.MemberSource, seed stockfeed.Seed) *stockfeed.Market {
	market := &stockfeed.Market{Exchange: exchange.ExchangeAShare, Label: "A 股", Quotes: quotes, Seed: seed}
	market.List = func(ctx context.Context) ([]exchange.Instrument, error) {
		at := time.Now().UTC()
		if market.Now != nil {
			at = market.Now().UTC()
		}
		return stockfeed.MemberInstruments(ctx, members, seed, func(instrumentID string) (exchange.Instrument, error) {
			instrument, err := stockInstrument(instrumentID, at)
			if err != nil {
				return exchange.Instrument{}, fmt.Errorf("A 股标签成员 %q：%w", instrumentID, err)
			}
			return instrument, nil
		})
	}
	return market
}

// stockInstrument 按代码前缀定交易规则：科创板最少 200 股、按 1 股递增，北交所最少 100 股、按 1 股递增，其余 100 股一手；
// 价格步长 0.01 元；价格笼子的比例部分是基准价 ±2%，“10 个最小价位”在场所规则里（exchange.ExchangeRule.PriceCageTicks）。
// 停牌不写进标的状态（停牌持仓仍要算进组合），只在报价上标记。
func stockInstrument(instrumentID string, at time.Time) (exchange.Instrument, error) {
	board, err := stockquote.BoardOf(instrumentID)
	if err != nil {
		return exchange.Instrument{}, err
	}
	lot := stockquote.LotRuleFor(board)
	return exchange.Instrument{
		Exchange: exchange.ExchangeAShare, MarketType: exchange.MarketTypeEquity,
		ExchangeSymbol: instrumentID, InstrumentID: instrumentID,
		BaseAsset: instrumentID, QuoteAsset: SettlementAsset, SettlementAsset: SettlementAsset,
		ExchangeQuantityStep: shared.MustDecimal(fmt.Sprint(lot.Step)),
		MinExchangeQuantity:  shared.MustDecimal(fmt.Sprint(lot.Minimum)),
		PriceTick:            priceTick, MinNotional: shared.Zero(),
		MaxBuyPriceRatio: cageBuyRatio, MinSellPriceRatio: cageSellRatio,
		Status: "TRADING", ExchangeUpdatedAt: at,
	}, nil
}
