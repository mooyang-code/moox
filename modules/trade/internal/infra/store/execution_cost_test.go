package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// addTargetOrder 写一笔目标单，quantity 不为空时按挂单、吃单各写一笔这么多的成交；建目标单要先有当前目标，这里只测汇总，建好后直接改来源。
func addTargetOrder(t *testing.T, s *Store, order OrderRecord, quantity string) {
	t.Helper()
	ctx := context.Background()
	order.SpaceID, order.TradingAccountID, order.LogicalAccountID = "space-1", "account-1", "logical-1"
	order.ClientOrderID, order.Exchange, order.ExchangeSymbol = order.OrderID, "binance", "BTCUSDT"
	order.PositionSide, order.Quantity, order.OwnerType, order.OwnerID, order.State, order.Version = "NET", "100", "OPERATOR", "target-1", "OPEN", 1
	order.MarketType, order.InstrumentID = "swap", "BTC-USDT-SWAP"
	if order.OrderType == "LIMIT" {
		limit := "100"
		order.LimitPrice = &limit
	}
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		if err := tx.CreateOrder(order); err != nil || quantity == "" {
			return err
		}
		for _, role := range []string{"MAKER", "TAKER"} {
			id := order.OrderID + role
			if _, err := tx.InsertFill(FillRecord{SpaceID: "space-1", TradingAccountID: "account-1", FillID: id, ExchangeTradeID: id, OrderID: order.OrderID,
				Exchange: "binance", MarketType: order.MarketType, InstrumentID: order.InstrumentID, ExchangeSymbol: "BTCUSDT", Side: order.Side, PositionSide: "NET",
				Price: order.AveragePrice, Quantity: quantity, Fee: "0", RealizedPnL: "0", SettlementAsset: "USDT", Role: role, TradedAt: 1}); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, s.db.Exec(`UPDATE t_trade_orders SET c_owner_type = 'TARGET', c_instance_id = 'instance-1' WHERE c_order_id = ?`, order.OrderID).Error)
}

// 滑点只算目标单里的市价、IOC 单；挂单占比按成交角色；人工单、外部单、没成交的、区间之外提交的不算；两个市场分开。
func TestExecutionCosts(t *testing.T) {
	s := openTestStore(t)
	seedLiveSummaryFills(t, s) // 只有人工单和外部单
	ctx := context.Background()
	query := FillSummaryQuery{LogicalAccountID: "logical-1", StartTime: 1_000, EndTime: 10_000}
	costs := func(query FillSummaryQuery) []ExecutionCost {
		t.Helper()
		result, err := s.ExecutionCosts(ctx, "space-1", query)
		require.NoError(t, err)
		return result
	}
	require.Empty(t, costs(query))

	// 买贵 1、卖便宜 2：多付 2×1 + 3×2 = 8，参考成交额 2×100 + 3×100 = 500，即 160 基点。
	addTargetOrder(t, s, OrderRecord{OrderID: "market", Side: "BUY", OrderType: "MARKET", ReferencePrice: "100", AveragePrice: "101", FilledQuantity: "2", SubmittedAt: 1_200}, "")
	addTargetOrder(t, s, OrderRecord{OrderID: "ioc", Side: "SELL", OrderType: "LIMIT", TimeInForce: "IOC", ReferencePrice: "100", AveragePrice: "98", FilledQuantity: "3", SubmittedAt: 1_900}, "")
	// 挂单成交 8，其中 4 按挂单成交，另一半下单时就吃掉了：只进成交额和占比。
	addTargetOrder(t, s, OrderRecord{OrderID: "resting", Side: "BUY", OrderType: "LIMIT", TimeInForce: "GTC", ReferencePrice: "120", AveragePrice: "100", FilledQuantity: "8", SubmittedAt: 9_000}, "4")
	addTargetOrder(t, s, OrderRecord{OrderID: "unfilled", Side: "BUY", OrderType: "MARKET", ReferencePrice: "100", AveragePrice: "0", FilledQuantity: "0", SubmittedAt: 1_100}, "")
	addTargetOrder(t, s, OrderRecord{OrderID: "early", Side: "BUY", OrderType: "MARKET", ReferencePrice: "100", AveragePrice: "150", FilledQuantity: "1", SubmittedAt: 900}, "")
	addTargetOrder(t, s, OrderRecord{OrderID: "late", Side: "BUY", OrderType: "MARKET", ReferencePrice: "100", AveragePrice: "150", FilledQuantity: "1", SubmittedAt: 11_000}, "")
	addTargetOrder(t, s, OrderRecord{OrderID: "spot", Side: "BUY", OrderType: "MARKET",
		ReferencePrice: "100", AveragePrice: "100", FilledQuantity: "1", SubmittedAt: 5_000}, "")

	require.NoError(t, s.db.Exec(`UPDATE t_trade_orders SET c_market_type = 'spot' WHERE c_order_id = 'spot'`).Error)

	for _, query := range []FillSummaryQuery{query, {TradingAccountID: "account-1", StartTime: 1_000, EndTime: 10_000}} {
		result := costs(query)
		require.Len(t, result, 2)
		spot, swap := result[0], result[1]
		require.Equal(t, []any{"spot", 100.0, 0.0, int64(5_000)}, []any{spot.MarketType, spot.Notional, spot.MakerNotional, spot.FirstOrderAt})
		require.True(t, spot.SlippageBps.Valid)
		require.Zero(t, spot.SlippageBps.Float64)
		require.Equal(t, []any{"swap", 1296.0, 400.0, int64(1_200)}, []any{swap.MarketType, swap.Notional, swap.MakerNotional, swap.FirstOrderAt})
		require.InDelta(t, 160, swap.SlippageBps.Float64, 1e-9)
	}
	query.StartTime = 8_000
	require.False(t, costs(query)[0].SlippageBps.Valid, "只有挂单时没有滑点")
}

// 几十万笔订单也走按提交时间的索引，不扫组合的全部订单。
func TestExecutionCostsUseSubmittedIndexes(t *testing.T) {
	s := openTestStore(t)
	for want, query := range map[string]FillSummaryQuery{
		"USING INDEX idx_trade_orders_target_hourly (c_space_id=? AND c_logical_account_id=? AND c_submitted_at>? AND c_submitted_at<?)":     {LogicalAccountID: "logical-1"},
		"USING INDEX idx_trade_orders_account_submitted (c_space_id=? AND c_trading_account_id=? AND c_submitted_at>? AND c_submitted_at<?)": {TradingAccountID: "account-1"},
	} {
		statement, owner := executionCostQuery(query)
		plan := queryPlan(t, s, statement, "space-1", owner, int64(0), int64(1))
		require.Contains(t, plan, want)
		require.Contains(t, plan, "idx_order_fills_order_time (c_space_id=? AND c_order_id=?)")
	}
}
