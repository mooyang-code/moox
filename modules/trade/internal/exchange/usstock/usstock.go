// Package usstock 是美股场所（USSTOCK）：交易时段、腾讯实时快照做的公共行情、标普 500 成分做的标的列表。
// 只有模拟盘：行情给 Trade 内的模拟撮合用，没有实盘下单通道，也不接任何券商。时段、快照缓存、只读适配器的通用实现在 stockfeed。
package usstock

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/stockfeed"
	"github.com/mooyang-code/moox/packages/stockquote"
	"trpc.group/trpc-go/trpc-go/log"
)

// SettlementAsset 是美股的计价和结算资产。账户以 USD 计，不做汇率换算。
const SettlementAsset = "USD"

// SessionHours 是给人看的下单时段说明。
const SessionHours = "美股纽约时间 09:30-16:00（半日市到 13:00）"

// InstrumentScope 说明美股模拟盘的标的表收录哪些标的，目标里的标的不在表里时写进原因。
const InstrumentScope = "美股模拟盘只收录标普 500 成分里腾讯行情认得交易所的标的"

// NewSession 返回美股的交易时段：纽约时间 09:30-16:00（取 barclock 的 stockus，含夏令时、半日市 13:00 收市）。
// 常规时段内都能发单；开盘、收盘竞价和盘前盘后不参与。
func NewSession() (*stockfeed.Session, error) {
	return stockfeed.NewSession("stockus", 0)
}

// ConstituentSource 读标的范围（不带交易所的代码，如 AAPL、BRK.B）。
type ConstituentSource func(context.Context) ([]string, error)

// ExchangeSource 查一批代码的交易所后缀，返回“代码 → 腾讯第 2 个字段原文”（AAPL.OQ）。
type ExchangeSource func(context.Context, []string) (map[string]string, error)

// NewMarket 用腾讯美股实时快照和标普 500 成分名单构造美股公共行情；client 为空时用各自的默认超时。
func NewMarket(client *http.Client, seed stockfeed.Seed) (*stockfeed.Market, error) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		return nil, err
	}
	tencent := stockquote.TencentClient{HTTPClient: client}
	market := NewMarketFrom(tencent.SnapshotUS, tencent.USExchangeCodes, func(ctx context.Context) ([]string, error) {
		return stockquote.SP500Constituents(ctx, client, "")
	}, seed)
	market.RefreshLocation = newYork
	return market, nil
}

// NewMarketFrom 用给定的快照、交易所后缀和成分来源构造美股公共行情（NewMarket 用腾讯和 datahub；测试换成替身）。
//
// 腾讯美股快照没有盘口（买一卖一为 0），按现价撮合；行情时间比请求时刻落后约 8～13 秒，超过撮合、估值的 10 秒上限，
// 报价时间改按取到快照的时刻算（见 stockfeed.Market 的两个开关和 stockquote 的字段说明）。
func NewMarketFrom(quotes stockfeed.QuoteSource, exchanges ExchangeSource, constituents ConstituentSource, seed stockfeed.Seed) *stockfeed.Market {
	market := &stockfeed.Market{Exchange: exchange.ExchangeUSStock, Label: "美股", FillEmptyBook: true, QuoteTimeIsLastTrade: true, Quotes: quotes, Seed: seed}
	market.List = func(ctx context.Context) ([]exchange.Instrument, error) {
		at := time.Now().UTC()
		if market.Now != nil {
			at = market.Now().UTC()
		}
		return listInstruments(ctx, exchanges, constituents, seed, at)
	}
	return market
}

// listInstruments 生成美股的标的表。
//
// 范围：标普 500 成分（与 Collector 同步 us_spx 同一个来源），加上库里已有的美股标的——被调出指数的旧成分可能还有持仓，
// 不能从表里消失。
//
// 交易所：标的 ID 要与采集逐字一致（AAPL.XNAS、BRK.B.XNYS）。采集按东方财富的市场给 MIC，这里按腾讯快照第 2 个字段的
// 后缀换（.OQ→XNAS、.N→XNYS、.AM→XASE），2026-11-30 对线上 503 只全部一致。腾讯不认识或后缀不在对照里的成分不收录——
// 不猜交易所；之后目标里出现它时整份目标被拒，原因里带 InstrumentScope。两边以后不一致（转板、一方滞后）时同样如此，是已知差别。
func listInstruments(ctx context.Context, exchanges ExchangeSource, constituents ConstituentSource, seed stockfeed.Seed, at time.Time) ([]exchange.Instrument, error) {
	codes, err := constituents(ctx)
	if err != nil {
		return nil, err
	}
	resolved, err := exchanges(ctx, codes)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(codes))
	instruments := make([]exchange.Instrument, 0, len(codes))
	var missing []string
	for _, code := range codes {
		raw, found := resolved[code]
		instrumentID, ok := stockquote.USInstrumentIDFromTencent(raw)
		if !found || !ok {
			missing = append(missing, code+"（腾讯："+raw+"）")
			continue
		}
		if _, dup := seen[instrumentID]; dup {
			continue
		}
		seen[instrumentID] = struct{}{}
		instruments = append(instruments, stockInstrument(instrumentID, at))
	}
	if len(missing) > 0 {
		log.WarnContextf(ctx, "美股成分对不上交易所，不收录（不能下单）：%v", missing)
	}
	if len(instruments) == 0 {
		return nil, errors.New("美股标的列表为空：没有一只成分对得上交易所")
	}
	if seed != nil {
		seeded, err := seed(ctx)
		if err != nil {
			return nil, err
		}
		for _, instrument := range seeded {
			if _, dup := seen[instrument.InstrumentID]; !dup {
				seen[instrument.InstrumentID] = struct{}{}
				instruments = append(instruments, instrument)
			}
		}
	}
	return instruments, nil
}

// stockInstrument 是一只美股的交易规则：最少 1 股、按 1 股递增（不做碎股），价格步长 0.01 美元（标普 500 没有 1 美元以下的
// 股票，不做 0.0001 的低价档）；没有涨跌停和价格笼子（比例为 0）；没有最小名义金额。停牌不写进标的状态，只在报价上标记。
func stockInstrument(instrumentID string, at time.Time) exchange.Instrument {
	one := shared.MustDecimal("1")
	return exchange.Instrument{
		Exchange: exchange.ExchangeUSStock, MarketType: exchange.MarketTypeEquity,
		ExchangeSymbol: instrumentID, InstrumentID: instrumentID,
		BaseAsset: instrumentID, QuoteAsset: SettlementAsset, SettlementAsset: SettlementAsset,
		ExchangeQuantityStep: one, MinExchangeQuantity: one,
		PriceTick: shared.MustDecimal("0.01"), MinNotional: shared.Zero(),
		MaxBuyPriceRatio: shared.Zero(), MinSellPriceRatio: shared.Zero(),
		Status: "TRADING", ExchangeUpdatedAt: at,
	}
}
