package usstock

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/stockfeed"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/stretchr/testify/require"
)

// nyt 把纽约时间写成 UTC 时刻。
func nyt(value string) time.Time {
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err)
	}
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", value, location)
	if err != nil {
		panic(err)
	}
	return parsed.UTC()
}

type catalog map[exchange.Exchange]execution.ExchangeDescriptor

func (c catalog) Descriptor(name exchange.Exchange) (execution.ExchangeDescriptor, bool) {
	descriptor, ok := c[name]
	return descriptor, ok
}

// 美股时段：纽约 09:30-16:00，随夏令时变化；半日市 13:00 收市；节假日休市。
func TestSessionFollowsUSHoursAndHalfDays(t *testing.T) {
	session, err := NewSession()
	require.NoError(t, err)
	cases := map[string]bool{
		"2026-11-30 09:29:59": false,
		"2026-11-30 09:30:00": true,
		"2026-11-30 12:00:00": true, // 没有午休
		"2026-11-30 15:59:59": true,
		"2026-11-30 16:00:00": false, // 收盘竞价不参与
		"2026-10-30 10:00:00": true,  // 夏令时同样按纽约 09:30-16:00
		"2026-11-26 10:00:00": false, // 感恩节
		"2026-11-27 12:59:59": true,  // 感恩节次日半日市
		"2026-11-27 13:00:00": false,
		"2026-11-28 10:00:00": false, // 周六
		"2026-12-24 12:30:00": true,  // 平安夜半日市
		"2026-12-24 13:30:00": false,
		"2026-12-25 10:00:00": false, // 圣诞节
	}
	for at, want := range cases {
		got, reason := session.CanOrder(nyt(at))
		require.Equal(t, want, got, at)
		if !want {
			require.Equal(t, execution.ReasonOutOfSession, reason, at)
		}
	}
	require.Equal(t, nyt("2026-11-30 16:00:00"), session.LastClose(nyt("2026-11-30 20:00:00")))
	require.Equal(t, nyt("2026-11-27 13:00:00"), session.LastClose(nyt("2026-11-27 15:00:00")), "半日市 13:00 就是日收盘")
	ok, reason := session.CanOrder(nyt("2030-01-03 10:00:00"))
	require.False(t, ok)
	require.Equal(t, stockfeed.ReasonCalendarExpired, reason)
}

// 标的表：标普 500 成分按腾讯后缀换成 MIC，再并上库里已有的；对不上交易所的成分不收录，库里已有的旧成分照旧保留。
func TestListInstrumentsMapsExchangeSuffix(t *testing.T) {
	now := nyt("2026-11-30 08:30:00")
	var asked []string
	exchanges := func(_ context.Context, codes []string) (map[string]string, error) {
		asked = codes
		return map[string]string{"AAPL": "AAPL.OQ", "BRK.B": "BRK.B.N", "CBOE": "CBOE.AM", "ODD": "ODD.XX"}, nil
	}
	constituents := func(context.Context) ([]string, error) {
		return []string{"AAPL", "BRK.B", "CBOE", "ODD", "GONE"}, nil
	}
	old := stockInstrument("OLD.XNYS", nyt("2026-11-01 08:30:00"))
	seed := func(context.Context) ([]exchange.Instrument, error) {
		return []exchange.Instrument{old, stockInstrument("AAPL.XNAS", nyt("2026-11-01 08:30:00"))}, nil
	}
	market := NewMarketFrom(nil, exchanges, constituents, seed)
	market.Now = func() time.Time { return now }
	require.NoError(t, market.RefreshList(context.Background()))
	require.Equal(t, []string{"AAPL", "BRK.B", "CBOE", "ODD", "GONE"}, asked)
	instruments, err := market.LoadInstruments(context.Background())
	require.NoError(t, err)
	byID := map[string]exchange.Instrument{}
	for _, instrument := range instruments {
		byID[instrument.InstrumentID] = instrument
	}
	require.Len(t, byID, 4, "ODD 后缀不认识、GONE 腾讯不认识：都不收录")
	aapl := byID["AAPL.XNAS"]
	require.Equal(t, exchange.ExchangeUSStock, aapl.Exchange)
	require.Equal(t, exchange.MarketTypeEquity, aapl.MarketType)
	require.Equal(t, "AAPL.XNAS", aapl.ExchangeSymbol)
	require.Equal(t, "USD", aapl.QuoteAsset)
	require.Equal(t, "USD", aapl.SettlementAsset)
	require.Equal(t, "1", aapl.ExchangeQuantityStep.String())
	require.Equal(t, "1", aapl.MinExchangeQuantity.String())
	require.Equal(t, "0.01", aapl.PriceTick.String())
	require.True(t, aapl.MaxBuyPriceRatio.IsZero() && aapl.MinSellPriceRatio.IsZero(), "美股没有涨跌停")
	require.Equal(t, now, aapl.ExchangeUpdatedAt, "成分里的用新取的规则")
	require.Contains(t, byID, "BRK.B.XNYS")
	require.Contains(t, byID, "CBOE.XASE")
	require.Equal(t, old, byID["OLD.XNYS"], "被调出指数的旧成分照旧保留")
}

// 一只都对不上时刷新失败，沿用已有列表；成分接口失败同样不替换。
func TestListInstrumentsFailsWithoutAnyExchange(t *testing.T) {
	market := NewMarketFrom(nil,
		func(context.Context, []string) (map[string]string, error) { return map[string]string{}, nil },
		func(context.Context) ([]string, error) { return []string{"AAPL"}, nil }, nil)
	require.ErrorContains(t, market.RefreshList(context.Background()), "没有一只成分对得上交易所")
	_, err := market.LoadInstruments(context.Background())
	require.ErrorIs(t, err, stockfeed.ErrListPending)
	require.ErrorContains(t, err, "美股标的列表还没有加载完")

	failing := NewMarketFrom(nil, nil, func(context.Context) ([]string, error) { return nil, stockquote.ErrTimeout }, nil)
	require.True(t, errors.Is(failing.RefreshList(context.Background()), stockquote.ErrTimeout))
}

func TestMarketIsUSStockWithFilledBook(t *testing.T) {
	market, err := NewMarket(nil, nil)
	require.NoError(t, err)
	require.Equal(t, exchange.ExchangeUSStock, market.Exchange)
	require.True(t, market.FillEmptyBook)
	require.True(t, market.QuoteTimeIsLastTrade)
	require.Equal(t, "America/New_York", market.RefreshLocation.String(), "标的列表按纽约 08:30 刷新")
	require.Equal(t, exchange.ExchangeUSStock, stockfeed.NewAdapter(market).Exchange())
}

// 腾讯美股行情时间比请求时刻落后约 10 秒：报价时间按取到快照的时刻算，盘中不判过期；没有盘口时买一卖一用现价；停牌照旧。
func TestQuoteUsesFetchTimeAndLastPrice(t *testing.T) {
	session, err := NewSession()
	require.NoError(t, err)
	exchanges := catalog{exchange.ExchangeUSStock: {Exchange: exchange.ExchangeUSStock, Session: session}}
	now := nyt("2026-11-30 11:22:32")
	quotes := func(_ context.Context, ids []string) (map[string]stockquote.Quote, error) {
		result := map[string]stockquote.Quote{}
		for _, id := range ids {
			switch id {
			case "AAPL.XNAS":
				result[id] = stockquote.Quote{InstrumentID: id, Last: "354.67", PrevClose: "358.54", Time: now.Add(-13 * time.Second)}
			case "IPFX.XNAS":
				result[id] = stockquote.Quote{InstrumentID: id, Last: "10.15", PrevClose: "10.15", Time: nyt("2026-11-30 09:30:00"), Halted: true}
			}
		}
		return result, nil
	}
	market := NewMarketFrom(quotes, nil, nil, nil)
	market.Now = func() time.Time { return now }
	quote, err := market.GetQuote(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeEquity, "AAPL.XNAS"))
	require.NoError(t, err)
	require.Equal(t, now, quote.SourceTime)
	require.True(t, execution.QuoteFresh(exchanges, "usstock", quote.SourceTime, now, 10*time.Second))
	require.Equal(t, "354.67", quote.Bid.String())
	require.Equal(t, "354.67", quote.Ask.String())
	require.True(t, quote.LimitUp.IsZero() && quote.LimitDown.IsZero(), "没有涨跌停")
	stopped, err := market.GetQuote(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeEquity, "IPFX.XNAS"))
	require.NoError(t, err)
	require.True(t, stopped.Halted)
}
