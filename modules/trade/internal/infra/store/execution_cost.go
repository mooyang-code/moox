package store

import (
	"context"
	"database/sql"
	"fmt"
)

// ExecutionCost 是策略的目标单在一个市场上的成交成本。人工单、清仓单、外部单的参考价口径不同，不算在内。
// 只用于展示和估计，按浮点汇总，不参与资金计算。
type ExecutionCost struct {
	MarketType string `gorm:"column:c_market_type"`
	// Notional 是成交额，MakerNotional 是其中按挂单成交的。
	Notional      float64 `gorm:"column:notional"`
	MakerNotional float64 `gorm:"column:maker_notional"`
	// SlippageBps 是市价、IOC 单的成交均价比参考价差多少（基点，按参考价的成交额加权）：正数是买贵了或卖便宜了。
	// 挂单等成交期间的行情变化不是滑点，GTC 限价单不算；没有市价、IOC 单时无效。
	SlippageBps sql.NullFloat64 `gorm:"column:slippage_bps"`
	// FirstOrderAt 是算进来的最早一笔单的提交时间：更早的可能已被历史订单清理删掉。
	FirstOrderAt int64 `gorm:"column:first_order_at"`
}

// 滑点直接用订单上的成交均价算，不逐笔读成交：几十万笔时回查太慢。只有 GTC 限价单可能按挂单成交，才去读它的成交角色。
const (
	sqlExecutionCosts = `
		SELECT c_market_type,
			SUM(filled * average) AS notional,
			SUM(CASE WHEN resting THEN (
				SELECT COALESCE(SUM(CAST(f.c_price AS REAL) * CAST(f.c_quantity AS REAL)), 0) FROM t_order_fills f
				WHERE f.c_space_id = c.c_space_id AND f.c_order_id = c.c_order_id AND f.c_role = 'MAKER'
			) ELSE 0 END) AS maker_notional,
			SUM(CASE WHEN NOT resting THEN direction * (average - reference) * filled END) * 10000
				/ SUM(CASE WHEN NOT resting THEN reference * filled END) AS slippage_bps,
			MIN(c_submitted_at) AS first_order_at
		FROM (
			SELECT c_space_id, c_order_id, c_market_type, c_submitted_at,
				CAST(c_filled_quantity AS REAL) AS filled, CAST(c_average_price AS REAL) AS average, CAST(c_reference_price AS REAL) AS reference,
				CASE c_side WHEN 'SELL' THEN -1 ELSE 1 END AS direction,
				c_order_type = 'LIMIT' AND c_time_in_force = 'GTC' AS resting
			FROM t_trade_orders
			WHERE c_space_id = ? AND %s = ? AND c_owner_type = 'TARGET'
				AND c_submitted_at >= ? AND c_submitted_at <= ? AND c_filled_quantity <> '0'
		) c
		GROUP BY c_market_type
		ORDER BY c_market_type`
)

// ExecutionCosts 按市场汇总在区间内提交、有成交的目标单，只算还留着明细的。
func (s *Store) ExecutionCosts(ctx context.Context, spaceID string, query FillSummaryQuery) ([]ExecutionCost, error) {
	statement, owner := executionCostQuery(query)
	var result []ExecutionCost
	err := s.db.WithContext(ctx).Raw(statement, spaceID, owner, query.StartTime, query.EndTime).Scan(&result).Error
	return result, err
}

func executionCostQuery(query FillSummaryQuery) (statement, owner string) {
	if query.LogicalAccountID != "" {
		return fmt.Sprintf(sqlExecutionCosts, "c_logical_account_id"), query.LogicalAccountID
	}
	return fmt.Sprintf(sqlExecutionCosts, "c_trading_account_id"), query.TradingAccountID
}
