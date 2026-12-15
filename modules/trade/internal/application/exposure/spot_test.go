package exposure

import (
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

func TestSpotDust(t *testing.T) {
	instrument := store.InstrumentRecord{ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", MinNotional: "5"}
	for _, test := range []struct {
		total, price string
		dust         bool
	}{
		{"0.0005", "100", true},  // 取整后为 0
		{"0.02", "100", true},    // 2 低于最小名义金额 5
		{"0.02", "0", false},     // 拿不到报价只比数量
		{"0.0009", "0", true},    // 拿不到报价也能按数量判零头
		{"0.06", "100", false},   // 6 不低于 5
		{"1.0004", "100", false}, // 取整后照常能卖
	} {
		got := SpotDust(shared.MustDecimal(test.total), shared.MustDecimal(test.price), instrument)
		if got != test.dust {
			t.Fatalf("SpotDust(%s, %s) = %v, want %v", test.total, test.price, got, test.dust)
		}
	}
}

func TestIndexSpotPicksSettlementQuotedTradableInstrument(t *testing.T) {
	instruments := []store.InstrumentRecord{
		{InstrumentID: "BTC-USDT-SWAP", MarketType: "swap", BaseAsset: "BTC", QuoteAsset: "USDT", Status: "TRADING"}, // 合约标的不能用来卖现货
		{InstrumentID: "BTC-BUSD", MarketType: "spot", BaseAsset: "BTC", QuoteAsset: "BUSD", Status: "TRADING"},      // 计价币不是结算币
		{InstrumentID: "BTC-USDT-OFF", MarketType: "spot", BaseAsset: "BTC", QuoteAsset: "USDT", Status: "BREAK"},
		{InstrumentID: "BTC-USDT-SPOT", MarketType: "spot", BaseAsset: "BTC", QuoteAsset: "USDT", Status: "TRADING"},
		{InstrumentID: "USDT-USDT", MarketType: "spot", BaseAsset: "USDT", QuoteAsset: "USDT", Status: "TRADING"}, // 结算币本身不是受管持仓
	}
	index := Index(instruments, "USDT")
	instrument, found := index.Spot("BTC")
	if !found || instrument.InstrumentID != "BTC-USDT-SPOT" {
		t.Fatalf("Spot(BTC) = %+v, %v", instrument, found)
	}
	if _, found := index.Spot("USDT"); found {
		t.Fatalf("结算币不该有现货卖出标的")
	}
}

// 同一资产有多个现货标的时，各处必须挑出同一个：可交易的优先，都可交易时标的 ID 小的优先，
// 与标的在列表里的先后无关。执行器、清仓、减仓、估值、移除成员都走 Index，这条顺序一变全都跟着变。
func TestIndexSpotTieBreakIsStableAcrossOrder(t *testing.T) {
	a := store.InstrumentRecord{InstrumentID: "600519.XSHG", MarketType: "equity", BaseAsset: "600519", QuoteAsset: "CNY", Status: "TRADING"}
	b := store.InstrumentRecord{InstrumentID: "600519.XSHE", MarketType: "equity", BaseAsset: "600519", QuoteAsset: "CNY", Status: "TRADING"}
	halted := store.InstrumentRecord{InstrumentID: "600519.AAAA", MarketType: "equity", BaseAsset: "600519", QuoteAsset: "CNY", Status: "BREAK"}
	for _, order := range [][]store.InstrumentRecord{
		{a, b, halted}, {b, a, halted}, {halted, b, a}, {halted, a, b}, {b, halted, a},
	} {
		index := Index(order, "CNY")
		instrument, found := index.Spot("600519")
		if !found || instrument.InstrumentID != "600519.XSHE" {
			t.Fatalf("Spot(600519) = %+v, %v（输入顺序 %v）", instrument, found, order)
		}
		tradable, found := index.TradableSpot("600519")
		if !found || tradable.InstrumentID != "600519.XSHE" {
			t.Fatalf("TradableSpot(600519) = %+v, %v", tradable, found)
		}
	}
	// 只剩不可交易的标的时，Spot 照样返回（下架后剩下的余额要能判断对应哪个标的），TradableSpot 报告找不到，
	// SuspendedSpot 认出它只是暂时不可交易。
	index := Index([]store.InstrumentRecord{halted}, "CNY")
	if instrument, found := index.Spot("600519"); !found || instrument.InstrumentID != halted.InstrumentID {
		t.Fatalf("Spot(600519) = %+v, %v", instrument, found)
	}
	if _, found := index.TradableSpot("600519"); found {
		t.Fatalf("不可交易的标的不该算可交易")
	}
	if _, found := index.SuspendedSpot("600519"); !found {
		t.Fatalf("状态不可交易的标的应算暂时不可交易")
	}
	// 标的 ID 相同、只是交易所代码不同时按代码小的挑（标的表的唯一索引不允许这种数据，这里只是让挑法不依赖输入顺序）。
	renamed := store.InstrumentRecord{InstrumentID: "600519.XSHE", MarketType: "equity", ExchangeSymbol: "600519B", BaseAsset: "600519", QuoteAsset: "CNY", Status: "TRADING"}
	original := renamed
	original.ExchangeSymbol = "600519A"
	for _, order := range [][]store.InstrumentRecord{{renamed, original}, {original, renamed}} {
		if instrument, found := Index(order, "CNY").Spot("600519"); !found || instrument.ExchangeSymbol != "600519A" {
			t.Fatalf("Spot(600519) = %+v, %v（输入顺序 %v）", instrument, found, order)
		}
	}
}

// 结算资产对不上的标的不算“暂时不可交易”：那是真的没有能卖的标的，调用方要阻断而不是跳过。
func TestSuspendedSpotIgnoresSettlementMismatch(t *testing.T) {
	instrument := store.InstrumentRecord{
		InstrumentID: "BTC-USDT-SPOT", MarketType: "spot", ExchangeSymbol: "BTCUSDT",
		BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "FDUSD", Status: "TRADING",
	}
	index := Index([]store.InstrumentRecord{instrument}, "USDT")
	if _, found := index.TradableSpot("BTC"); found {
		t.Fatalf("结算资产对不上的标的不该算可交易")
	}
	if _, found := index.SuspendedSpot("BTC"); found {
		t.Fatalf("结算资产对不上的标的不该算暂时不可交易")
	}
}

// 同一资产有多个标的 ID 不同的可交易标的时报告说不清：调用方（执行器）阻断，不猜该卖哪个。
func TestAmbiguousSpotOnlyCountsDistinctTradableIDs(t *testing.T) {
	spot := func(id, symbol, status string) store.InstrumentRecord {
		return store.InstrumentRecord{
			InstrumentID: id, MarketType: "spot", ExchangeSymbol: symbol,
			BaseAsset: "DUP", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: status,
		}
	}
	if Index([]store.InstrumentRecord{spot("DUP-USDT-SPOT", "DUPUSDT", "TRADING")}, "USDT").AmbiguousSpot("DUP") {
		t.Fatalf("只有一个标的不该说不清")
	}
	// 另一个标的不可交易：挑得出唯一的可交易标的，不算说不清。
	one := Index([]store.InstrumentRecord{
		spot("DUP-USDT-SPOT", "DUPUSDT", "TRADING"),
		spot("DUPALT-USDT-SPOT", "DUP2USDT", "BREAK"),
	}, "USDT")
	if one.AmbiguousSpot("dup") {
		t.Fatalf("只有一个可交易标的不该说不清")
	}
	two := Index([]store.InstrumentRecord{
		spot("DUP-USDT-SPOT", "DUPUSDT", "TRADING"),
		spot("DUPALT-USDT-SPOT", "DUP2USDT", "TRADING"),
	}, "USDT")
	if !two.AmbiguousSpot("DUP") {
		t.Fatalf("两个可交易标的应报告说不清")
	}
}

func TestManagedSpotHoldingsMergesWalletsAndSkipsSettlement(t *testing.T) {
	account := store.TradingAccountRecord{
		SettlementAsset: "USDT",
		Markets:         []string{"spot"},
		Snapshot: store.TradingAccountSnapshot{Balances: []store.AssetBalance{
			{Asset: "BTC", Total: "1", Available: "0.4", Locked: "0.1"},
			{Asset: "BTC", Total: "2", Available: "2", Locked: "0"},
			{Asset: "USDT", Total: "100", Available: "100"},
			{Asset: "ETH", Total: "5", Available: "5"},   // 不受管
			{Asset: "SOL", Total: "0", Available: "0"},   // 总量为零
			{Asset: "DOGE", Total: "-1", Available: "0"}, // 总量为负
		}},
	}
	managed := map[string]struct{}{"BTC": {}, "USDT": {}, "SOL": {}, "DOGE": {}}
	holdings, err := ManagedSpotHoldings(account, managed)
	if err != nil {
		t.Fatalf("ManagedSpotHoldings: %v", err)
	}
	if len(holdings) != 1 || holdings[0].Asset != "BTC" ||
		holdings[0].Total.String() != "3" || holdings[0].Available.String() != "2.4" || holdings[0].Locked.String() != "0.1" {
		t.Fatalf("holdings = %+v", holdings)
	}
}

// 一笔余额不是合法数字时只跳过那个资产：其余受管现货照常返回，清仓与剩余统计才不会整批漏掉。
// 可用量、冻结量没填按零处理（有的钱包只给总量）。
func TestManagedSpotHoldingsSkipsOnlyTheBadAsset(t *testing.T) {
	account := store.TradingAccountRecord{
		SettlementAsset: "USDT",
		Markets:         []string{"spot"},
		Snapshot: store.TradingAccountSnapshot{Balances: []store.AssetBalance{
			{Asset: "BAD", Total: "abc", Available: "0"},
			{Asset: "BTC", Total: "1", Available: ""},
			{Asset: "ETH", Total: "2", Available: "2", Locked: "x"},
		}},
	}
	managed := map[string]struct{}{"BAD": {}, "BTC": {}, "ETH": {}}
	holdings, err := ManagedSpotHoldings(account, managed)
	if err == nil || !strings.Contains(err.Error(), "BAD") {
		t.Fatalf("err = %v，应报告读不出来的那个资产", err)
	}
	if len(holdings) != 2 || holdings[0].Asset != "BTC" || holdings[1].Asset != "ETH" {
		t.Fatalf("holdings = %+v", holdings)
	}
	if holdings[0].Available.String() != "0" || holdings[1].Locked.String() != "0" {
		t.Fatalf("没填的可用量、读不出来的冻结量都该按零：%+v", holdings)
	}
}

func TestManagedSwapPositionsSkipsZeroAndArbitrageBase(t *testing.T) {
	index := Index([]store.InstrumentRecord{
		{InstrumentID: "BTC-USDT-SWAP", MarketType: "swap", ExchangeSymbol: "BTCUSDT", BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: "TRADING"},
		{InstrumentID: "ETH-USDT-SWAP", MarketType: "swap", ExchangeSymbol: "ETHUSDT", BaseAsset: "ETH", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: "TRADING"},
	}, "USDT")
	settings, _, _ := fundsettings.ParseLenient(`{"arbitrage_base_assets":["ETH"]}`)
	positions, err := ManagedSwapPositions([]store.PositionRecord{
		{MarketType: "swap", ExchangeSymbol: "BTCUSDT", SignedQuantity: "-1.5"},
		{MarketType: "swap", ExchangeSymbol: "ETHUSDT", SignedQuantity: "3"},  // 套利底仓的对冲腿
		{MarketType: "swap", ExchangeSymbol: "BTCUSDT", SignedQuantity: "0"},  // 数量为零
		{MarketType: "swap", ExchangeSymbol: "XRPUSDT", SignedQuantity: "10"}, // 标的表里没有
	}, index, settings)
	if err != nil {
		t.Fatalf("ManagedSwapPositions: %v", err)
	}
	if len(positions) != 2 {
		t.Fatalf("positions = %+v", positions)
	}
	if !positions[0].Found || positions[0].Quantity.String() != "-1.5" {
		t.Fatalf("positions[0] = %+v", positions[0])
	}
	if positions[1].Found || positions[1].Symbol.Symbol != "XRPUSDT" {
		t.Fatalf("positions[1] = %+v", positions[1])
	}
}

func TestSuspendedSpotExcludesDelistedStatus(t *testing.T) {
	index := Index([]store.InstrumentRecord{
		{InstrumentID: "HALT-USDT-SPOT", MarketType: "spot", ExchangeSymbol: "HALTUSDT", BaseAsset: "HALT", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: "BREAK"},
		{InstrumentID: "DEAD-USDT-SPOT", MarketType: "spot", ExchangeSymbol: "DEADUSDT", BaseAsset: "DEAD", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: "DELISTED"},
	}, "USDT")
	if _, ok := index.SuspendedSpot("HALT"); !ok {
		t.Fatal("BREAK 应被识别为暂不可交易（suspended）")
	}
	if _, ok := index.SuspendedSpot("DEAD"); ok {
		t.Fatal("已确认下架（DELISTED）不得被识别为暂不可交易")
	}
}
