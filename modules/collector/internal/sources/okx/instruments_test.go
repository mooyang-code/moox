package okx

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

// 产品样例取自 2026-12-05 的真实产品列表（字段都是字符串）。
func spotItem(instID, base, quote, state, category, group string) instrument {
	return instrument{InstType: "SPOT", InstID: instID, BaseCcy: base, QuoteCcy: quote, RuleType: "normal", State: state, InstCategory: category, GroupID: group}
}

func swapItem(instID, valueCcy, settle, ctType, ruleType, state, category string) instrument {
	return instrument{InstType: "SWAP", InstID: instID, CtValCcy: valueCcy, SettleCcy: settle, CtType: ctType, RuleType: ruleType, State: state, InstCategory: category, GroupID: "1"}
}

func instrumentsHandler(spot, swap []instrument) func(string, url.Values) okxReply {
	return func(path string, query url.Values) okxReply {
		if path != pathInstruments {
			return okxReply{Code: "50000"}
		}
		if query.Get("instType") == "SWAP" {
			return okxReply{Data: swap}
		}
		return okxReply{Data: spot}
	}
}

func subjectIDs(snapshot marketdata.InstrumentSnapshot) map[string]marketdata.Instrument {
	out := map[string]marketdata.Instrument{}
	for _, item := range snapshot.Instruments {
		out[item.SubjectID] = item
	}
	return out
}

// 现货只要 USDT 计价，永续只要 USDT 结算的线性普通合约；测试与预上线的不要；live 换成统一的正常交易值，其余状态原样保留。
func TestInstrumentSnapshotKeepsTheCollectedScope(t *testing.T) {
	spot := []instrument{
		spotItem("BTC-USDT", "BTC", "USDT", "live", "1", "12"),
		spotItem("XAAPL-USDT", "XAAPL", "USDT", "live", "3", "12"),
		spotItem("OLD-USDT", "OLD", "USDT", "suspend", "1", "12"),
		spotItem("BTC-USDC", "BTC", "USDC", "live", "1", "12"),
		spotItem("BTC-EUR", "BTC", "EUR", "live", "1", "18"),
		spotItem("NEW-USDT", "NEW", "USDT", "preopen", "1", "12"),
		spotItem("TST-USDT", "TST", "USDT", "test", "1", "12"),
	}
	swap := []instrument{
		swapItem("BTC-USDT-SWAP", "BTC", "USDT", "linear", "normal", "live", "1"),
		swapItem("BTC-USD-SWAP", "USD", "BTC", "inverse", "normal", "live", "1"),
		swapItem("ETH-USDC-SWAP", "ETH", "USDC", "linear", "normal", "live", "1"),
		swapItem("PRE-USDT-SWAP", "PRE", "USDT", "linear", "pre_market", "live", "1"),
	}
	fake := &fakeOKX{handle: instrumentsHandler(spot, swap)}
	at := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)

	snapshot, err := testAdapter(marketdata.InstrumentSpot, fake, at).FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{MarketID: "crypto", ExchangeID: "okx"})
	require.NoError(t, err)
	require.Equal(t, "okx", snapshot.SourceProvider)
	require.Equal(t, at, snapshot.FetchedAt)
	items := subjectIDs(snapshot)
	require.Len(t, items, 3)
	require.Equal(t, marketdata.Instrument{SubjectID: "BTC-USDT", ProviderSymbol: "BTC-USDT", Exchange: "okx", Name: "BTC/USDT", Status: "live",
		BaseAsset: "BTC", QuoteAsset: "USDT", TradingStatus: marketdata.InstrumentTrading}, items["BTC-USDT"])
	require.Equal(t, "suspend", items["OLD-USDT"].TradingStatus, "其余状态原样保留")
	require.Contains(t, items, "XAAPL-USDT", "非加密产品照样是标的，由标签按分类剔除")
	require.Equal(t, url.Values{"instType": {"SPOT"}}, fake.log()[0].query)

	snapshot, err = testAdapter(marketdata.InstrumentSwap, fake, at).FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{})
	require.NoError(t, err)
	items = subjectIDs(snapshot)
	require.Len(t, items, 1)
	require.Equal(t, "BTC-USDT-SWAP", items["BTC-USDT"].ProviderSymbol)
	require.Equal(t, "BTC", items["BTC-USDT"].BaseAsset, "永续的基础币取合约面值币种")

	_, err = testAdapter(marketdata.InstrumentSpot, fake, at).FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{ExchangeID: "binance"})
	require.ErrorIs(t, err, marketdata.ErrInvalidRequest)
}

// 交易所代码与按标的算出的写法不一致的跳过（订阅、取数用的是后者）；同一标的出现两次时留正常交易的那条，都是或都不是就都丢；
// 范围内一个也没有时报错（本轮同步失败、成员不变）。
func TestSnapshotInstrumentsSkipsMismatchesAndDuplicates(t *testing.T) {
	items := []instrument{
		swapItem("XBT-USDT-SWAP", "BTC", "USDT", "linear", "normal", "live", "1"),
		swapItem("ETH-USDT-SWAP", "ETH", "USDT", "linear", "normal", "live", "1"),
		swapItem("eth-usdt-swap", "ETH", "USDT", "linear", "normal", "suspend", "1"),
		swapItem("SOL-USDT-SWAP", "SOL", "USDT", "linear", "normal", "live", "1"),
		swapItem("SOL-USDT-SWAP", "SOL", "USDT", "linear", "normal", "live", "1"),
	}
	instruments, err := snapshotInstruments(context.Background(), items, marketdata.InstrumentSwap)
	require.NoError(t, err)
	require.Len(t, instruments, 1)
	require.Equal(t, "ETH-USDT", instruments[0].SubjectID)
	require.Equal(t, marketdata.InstrumentTrading, instruments[0].TradingStatus)

	_, err = snapshotInstruments(context.Background(), items[:1], marketdata.InstrumentSwap)
	require.ErrorIs(t, err, marketdata.ErrProtocol)
	fake := &fakeOKX{handle: func(string, url.Values) okxReply { return okxReply{} }}
	_, err = fetchInstruments(context.Background(), fake, defaultDomain, "SPOT")
	require.ErrorIs(t, err, marketdata.ErrProtocol, "空列表按协议错误")
}

// 分类：instCategory 3～6 记细分类并都记 non_crypto（以后新增的类别也记 non_crypto）；现货稳定币分组（11、17）记 stablecoin；
// 只看采集范围内的产品，现货与永续的分类取并集。
func TestProductCategories(t *testing.T) {
	spot := []instrument{
		spotItem("BTC-USDT", "BTC", "USDT", "live", "1", "12"),
		spotItem("XAAPL-USDT", "XAAPL", "USDT", "live", "3", "12"),
		spotItem("PAXG-USDT", "PAXG", "USDT", "live", "4", "12"),
		spotItem("USDC-USDT", "USDC", "USDT", "live", "1", "11"),
		spotItem("RLUSD-USDT", "RLUSD", "USDT", "live", "1", "17"),
		spotItem("USD1-USDT", "USD1", "USDT", "live", "1", "12"),
		spotItem("FUT-USDT", "FUT", "USDT", "live", "9", "12"),
		spotItem("EMPTY-USDT", "EMPTY", "USDT", "live", "", "12"),
		spotItem("XTSLA-USDC", "XTSLA", "USDC", "live", "3", "12"),
		spotItem("USDT-USD", "USDT", "USD", "live", "1", "17"),
	}
	swap := []instrument{
		swapItem("XAU-USDT-SWAP", "XAU", "USDT", "linear", "normal", "live", "4"),
		swapItem("EURUSD-USDT-SWAP", "EURUSD", "USDT", "linear", "normal", "live", "5"),
		swapItem("USDC-USDT-SWAP", "USDC", "USDT", "linear", "normal", "live", "1"),
		swapItem("XAAPL-USDT-SWAP", "XAAPL", "USDT", "linear", "normal", "live", "3"),
	}
	swap[2].GroupID = "11"
	categories, err := (&ProductCategories{Client: &fakeOKX{handle: instrumentsHandler(spot, swap)}, Domain: defaultDomain}).BaseCategories(context.Background())
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		"XAAPL":  {"stocks", "non_crypto"},
		"PAXG":   {"commodities", "non_crypto"},
		"USDC":   {"stablecoin"},
		"RLUSD":  {"stablecoin"},
		"FUT":    {"non_crypto"},
		"XAU":    {"commodities", "non_crypto"},
		"EURUSD": {"forex", "non_crypto"},
	}, categories, "BTC、空类别、普通费率组的稳定币（USD1）没有分类；USDC 计价、USD 计价的现货不在范围；永续不看稳定币分组")

	failing := &fakeOKX{handle: func(path string, query url.Values) okxReply {
		if query.Get("instType") == "SWAP" {
			return okxReply{Code: "50001", Msg: "busy"}
		}
		return okxReply{Data: spot}
	}}
	_, err = (&ProductCategories{Client: failing, Domain: defaultDomain}).BaseCategories(context.Background())
	require.ErrorIs(t, err, marketdata.ErrRemoteBusy, "任一列表读不到就整轮失败")
}
