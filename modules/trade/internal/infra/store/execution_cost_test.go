package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// 滑点、耗时只算目标单里的市价、IOC 单；挂单占比按成交额；人工单、外部单、区间之外的不算。
func TestExecutionCosts(t *testing.T) {
	s := openTestStore(t)
	seedLiveSummaryFills(t, s) // 只有人工单和外部单
	ctx := context.Background()
	query := FillSummaryQuery{LogicalAccountID: "logical-1", StartTime: 0, EndTime: 10_000}
	none, err := s.ExecutionCosts(ctx, "space-1", query)
	require.NoError(t, err)
	require.Empty(t, none)

	limit := "100"
	add := func(id, side, orderType, tif, reference string, finished int64, fills ...FillRecord) {
		t.Helper()
		order := OrderRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", OrderID: id, ClientOrderID: id, Exchange: "binance", MarketType: "swap",
			ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP", OrderType: orderType, TimeInForce: tif, Side: side, PositionSide: "NET",
			Quantity: "10", ReferencePrice: reference, OwnerType: "OPERATOR", OwnerID: "target-1", LogicalAccountID: "logical-1",
			State: "OPEN", Version: 1, SubmittedAt: 1_000, FinishedAt: finished,
		}
		if orderType == "LIMIT" {
			order.LimitPrice = &limit
		}
		require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
			if err := tx.CreateOrder(order); err != nil {
				return err
			}
			for index, fill := range fills {
				fill.SpaceID, fill.TradingAccountID, fill.Exchange, fill.MarketType = "space-1", "account-1", "binance", "swap"
				fill.InstrumentID, fill.ExchangeSymbol, fill.Side, fill.PositionSide = "BTC-USDT-SWAP", "BTCUSDT", side, "NET"
				fill.OrderID, fill.FillID, fill.SettlementAsset = id, fmt.Sprintf("%s-%d", id, index), "USDT"
				fill.ExchangeTradeID, fill.Fee, fill.RealizedPnL = fill.FillID, "0", "0"
				if _, err := tx.InsertFill(fill); err != nil {
					return err
				}
			}
			return nil
		}))
		// 建目标单要先有当前目标，这里只测汇总，直接改来源。
		require.NoError(t, s.db.Exec(`UPDATE t_trade_orders SET c_owner_type = 'TARGET', c_instance_id = 'instance-1' WHERE c_order_id = ?`, id).Error)
	}
	// 买贵 1、卖便宜 2：多付 2×1 + 3×2 = 8，参考成交额 2×100 + 3×100 = 500，即 160 基点。
	add("market", "BUY", "MARKET", "", "100", 1_300,
		FillRecord{Price: "101", Quantity: "1", Role: "TAKER", TradedAt: 1_200}, FillRecord{Price: "101", Quantity: "1", Role: "TAKER", TradedAt: 1_250})
	add("ioc", "SELL", "LIMIT", "IOC", "100", 1_900, FillRecord{Price: "98", Quantity: "3", Role: "TAKER", TradedAt: 1_900})
	// 挂单只进成交额和挂单占比；区间之后的成交不算。
	add("resting", "BUY", "LIMIT", "GTC", "120", 9_000,
		FillRecord{Price: "100", Quantity: "4", Role: "MAKER", TradedAt: 9_000}, FillRecord{Price: "100", Quantity: "4", Role: "MAKER", TradedAt: 11_000})

	costs, err := s.ExecutionCosts(ctx, "space-1", query)
	require.NoError(t, err)
	require.Len(t, costs, 1)
	cost := costs[0]
	require.Equal(t, "swap", cost.MarketType)
	require.Equal(t, "896", cost.Notional.String())
	require.Equal(t, "400", cost.MakerNotional.String())
	require.Equal(t, "160", cost.SlippageBps.String())
	require.Equal(t, []int64{300, 900, 2, 1_200}, []int64{cost.LatencyP50, cost.LatencyP95, cost.OrderCount, cost.FirstFillAt})

	byAccount, err := s.ExecutionCosts(ctx, "space-1", FillSummaryQuery{TradingAccountID: "account-1", StartTime: 9_000, EndTime: 10_000})
	require.NoError(t, err)
	require.Len(t, byAccount, 1)
	require.Nil(t, byAccount[0].SlippageBps, "只有挂单时没有滑点")
	require.Zero(t, byAccount[0].LatencyP95)
}
