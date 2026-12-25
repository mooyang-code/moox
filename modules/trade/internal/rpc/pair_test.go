package rpc

import (
	"testing"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/stretchr/testify/require"
)

func pairLegView(instrumentID, position, price string) targetapp.PairLegView {
	view := targetapp.PairLegView{InstrumentID: instrumentID, Position: shared.MustDecimal(position), PositionKnown: true}
	if price != "" {
		value := shared.MustDecimal(price)
		view.Price = &value
	}
	return view
}

func pairFill(instrumentID, side, quantity, price, fee, feeAsset string, at int64) store.FillRecord {
	market := string(exchange.MarketOfInstrumentID(instrumentID))
	return store.FillRecord{FillID: instrumentID + side, InstrumentID: instrumentID, MarketType: market, ExchangeSymbol: exchange.CoinOf(instrumentID) + "USDT",
		Side: side, Quantity: quantity, Price: price, Fee: fee, FeeAsset: feeAsset, TradedAt: at}
}

func performanceOf(t *testing.T, long, short targetapp.PairLegView, funding pairFunding, truncated bool, records ...store.FillRecord) *tradepb.Pair {
	t.Helper()
	fills := map[string][]store.FillRecord{}
	for _, record := range records {
		fills[record.InstrumentID] = append(fills[record.InstrumentID], record)
	}
	pair := &tradepb.Pair{}
	require.NoError(t, pairPerformance(pair, targetapp.PairView{Long: long, Short: short}, fills, funding, "USDT", truncated))
	return pair
}

// 现货多、永续空：价格涨 10%，两条腿相抵，价差为 0。现货成交没有已实现盈亏，不能靠它算。
func TestPairPerformanceSpotSwap(t *testing.T) {
	funding := pairFunding{from: time.UnixMilli(1), entries: []exchange.LedgerEntry{
		{ExchangeSymbol: "BTCUSDT", Asset: "USDT", Amount: shared.MustDecimal("3"), Time: time.UnixMilli(1500)},
		{ExchangeSymbol: "BTCUSDT", Asset: "USDT", Amount: shared.MustDecimal("9"), Time: time.UnixMilli(500)}, // 建仓之前，不算
		{ExchangeSymbol: "ETHUSDT", Asset: "USDT", Amount: shared.MustDecimal("9"), Time: time.UnixMilli(1500)},
	}}
	open := []store.FillRecord{
		pairFill("BTC-USDT-SPOT", "BUY", "10", "100", "1", "USDT", 1000),
		pairFill("BTC-USDT-SWAP", "SELL", "10", "100", "0.5", "USDT", 1001),
	}
	held := performanceOf(t, pairLegView("BTC-USDT-SPOT", "10", "110"), pairLegView("BTC-USDT-SWAP", "-10", "110"), funding, false, open...)
	require.Equal(t, int64(1000), held.GetSince())
	require.Equal(t, []string{"3", "0", "1.5", "1.5"}, []string{held.GetFunding(), held.GetSpread(), held.GetFee(), held.GetNet()})
	require.Empty(t, held.GetNote())

	closed := performanceOf(t, pairLegView("BTC-USDT-SPOT", "0", ""), pairLegView("BTC-USDT-SWAP", "0", ""), funding, false, append(open,
		pairFill("BTC-USDT-SPOT", "SELL", "10", "111", "1", "USDT", 2000), pairFill("BTC-USDT-SWAP", "BUY", "10", "110", "0.5", "USDT", 2001))...)
	require.Equal(t, "10", closed.GetSpread(), "已平仓的不需要现价：现货赚 110，永续亏 100")
	require.Equal(t, "10", closed.GetNet())
}

// 现货买入用买到的币付手续费：持仓少了这部分，折成手续费，不算进价差；BNB 抵扣的手续费单独列。
func TestPairPerformanceFeeAssets(t *testing.T) {
	pair := performanceOf(t, pairLegView("BTC-USDT-SPOT", "9.99", "100"), pairLegView("BTC-USDT-SWAP", "-10", "100"), pairFunding{from: time.UnixMilli(1)}, false,
		pairFill("BTC-USDT-SPOT", "BUY", "10", "100", "0.01", "BTC", 1000), pairFill("BTC-USDT-SWAP", "SELL", "10", "100", "0.002", "BNB", 1000))
	require.Equal(t, []string{"0", "0", "1", "-1"}, []string{pair.GetFunding(), pair.GetSpread(), pair.GetFee(), pair.GetNet()})
	require.Len(t, pair.GetOtherFees(), 1)
	require.Equal(t, "BNB", pair.GetOtherFees()[0].GetAsset())
}

// 算不全时留空并说明，不能给出一个错的数。
func TestPairPerformanceIncomplete(t *testing.T) {
	open := pairFill("BTC-USDT-SWAP", "BUY", "10", "100", "1", "USDT", 1000)
	other := pairFill("ETH-USDT-SWAP", "SELL", "10", "100", "1", "USDT", 1000)
	short := pairLegView("ETH-USDT-SWAP", "-10", "100")
	from := pairFunding{from: time.UnixMilli(1)}

	cleaned := performanceOf(t, pairLegView("BTC-USDT-SWAP", "25", "100"), short, from, false, open, other)
	require.Nil(t, cleaned.Spread)
	require.Nil(t, cleaned.Net)
	require.Equal(t, "2", cleaned.GetFee())
	require.Contains(t, cleaned.GetNote(), "BTC-USDT-SWAP 的持仓与留着的成交对不上")

	noPrice := performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", ""), short, from, false, open, other)
	require.Nil(t, noPrice.Spread)
	require.Contains(t, noPrice.GetNote(), "取不到现价")

	noFunding := performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", "100"), short, pairFunding{from: time.UnixMilli(1), note: "资金费流水查询失败"}, false, open, other)
	require.Nil(t, noFunding.Funding)
	require.Nil(t, noFunding.Net)
	require.Equal(t, "0", noFunding.GetSpread())

	late := performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", "100"), short, pairFunding{from: time.UnixMilli(5000)}, false, open, other)
	require.Nil(t, late.Funding)
	require.Contains(t, late.GetNote(), "90 天")

	require.Nil(t, performanceOf(t, pairLegView("BTC-USDT-SWAP", "10", "100"), short, from, true, open, other).Spread)
	empty := performanceOf(t, pairLegView("BTC-USDT-SWAP", "0", ""), pairLegView("ETH-USDT-SWAP", "0", ""), from, false)
	require.Zero(t, empty.GetSince())
	require.Nil(t, empty.Fee)
}
