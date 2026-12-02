// Package usstock 是美股场所（USSTOCK）：交易时段、腾讯实时快照做的公共行情、采集的标普 500 标签成员做的标的列表。
// 只有模拟盘：行情给 Trade 内的模拟撮合用，没有实盘下单通道，也不接任何券商。时段、快照缓存、只读适配器的通用实现在 stockfeed。
package usstock

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/stockfeed"
	"github.com/mooyang-code/moox/packages/stockquote"
)

// SettlementAsset 是美股的计价和结算资产。账户以 USD 计，不做汇率换算。
const SettlementAsset = "USD"

// SessionHours 是给人看的下单时段说明。
const SessionHours = "美股纽约时间 09:30-16:00（半日市到 13:00）"

// InstrumentScope 说明美股模拟盘的标的表收录哪些标的，目标里的标的不在表里时写进原因。
const InstrumentScope = "美股模拟盘只收录采集标签 us_spx（空间 stockus）的启用成员"

// NewSession 返回美股的交易时段：纽约时间 09:30-16:00（取 barclock 的 stockus，含夏令时、半日市 13:00 收市）。
// 常规时段内都能发单；开盘、收盘竞价和盘前盘后不参与。
func NewSession() (*stockfeed.Session, error) {
	return stockfeed.NewSession("stockus", 0)
}

// MemberSource 读标的范围：标的 ID（AAPL.XNAS、BRK.B.XNYS），交易所以采集给的为准。
type MemberSource func(context.Context) ([]string, error)

// NewMarket 用腾讯美股实时快照和采集的 us_spx 标签成员（经网关读 Storage）构造美股公共行情；client 为空时用默认超时。
func NewMarket(client *http.Client, members MemberSource, seed stockfeed.Seed) (*stockfeed.Market, error) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		return nil, err
	}
	tencent := stockquote.TencentClient{HTTPClient: client}
	market := NewMarketFrom(tencent.SnapshotUS, members, seed)
	market.RefreshLocation = newYork
	return market, nil
}

// NewMarketFrom 用给定的快照和标的范围来源构造美股公共行情（NewMarket 用腾讯和 Storage；测试换成替身）。
//
// 腾讯美股快照没有盘口（买一卖一为 0），按现价撮合；行情时间比请求时刻落后约 8～13 秒，超过撮合、估值的 10 秒上限，
// 报价时间改按取到快照的时刻算（见 stockfeed.Market 的两个开关和 stockquote 的字段说明）。
func NewMarketFrom(quotes stockfeed.QuoteSource, members MemberSource, seed stockfeed.Seed) *stockfeed.Market {
	market := &stockfeed.Market{Exchange: exchange.ExchangeUSStock, Label: "美股", FillEmptyBook: true, QuoteTimeIsLastTrade: true, Quotes: quotes, Seed: seed}
	market.List = func(ctx context.Context) ([]exchange.Instrument, error) {
		at := time.Now().UTC()
		if market.Now != nil {
			at = market.Now().UTC()
		}
		return listInstruments(ctx, members, seed, at)
	}
	return market
}

// listInstruments 生成美股的标的表。
//
// 范围与交易所：采集标签 us_spx 的启用成员，标的 ID 原样使用——策略的目标也来自这个标签，两边逐字一致。采集每天纽约
// 08:00 起同步成员（交易所按东方财富的市场给 MIC，转板时旧 ID 停用、换新 ID），Trade 在纽约 08:30 刷新，开盘前就能拿到当天的。
// 腾讯只按代码取价（标的 ID 去掉最后一段 MIC），不参与定交易所。
//
// 再并上库里已有的美股标的：被调出指数或换了交易所的旧 ID 可能还有持仓，不能从表里消失。
func listInstruments(ctx context.Context, members MemberSource, seed stockfeed.Seed, at time.Time) ([]exchange.Instrument, error) {
	ids, err := members(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(ids))
	instruments := make([]exchange.Instrument, 0, len(ids))
	for _, id := range ids {
		if _, err := stockquote.USTencentSymbol(id); err != nil {
			return nil, fmt.Errorf("美股标签成员 %q 不是“代码.交易所”格式", id)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		instruments = append(instruments, stockInstrument(id, at))
	}
	if len(instruments) == 0 {
		return nil, errors.New("美股标的列表为空：标签 us_spx 没有启用成员")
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
