package store

import (
	"context"
	"fmt"
	"slices"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

// ExecutionCost 是策略的目标单在一个市场上的成交成本。人工单、清仓单、外部单的参考价口径不同，不算在内。
type ExecutionCost struct {
	MarketType string
	// Notional 是成交额，MakerNotional 是其中按挂单成交的。
	Notional      shared.Decimal
	MakerNotional shared.Decimal
	// SlippageBps 是市价、IOC 单的成交价比下单前最新成交价差多少（基点，按参考价的成交额加权）：正数是买贵了或卖便宜了。
	// 挂单等成交期间的行情变化不是滑点，GTC 限价单不算；没有市价、IOC 单时为空。
	SlippageBps *shared.Decimal
	// LatencyP50、LatencyP95 是市价、IOC 单从提交到结束的毫秒数，OrderCount 是这些单的笔数。
	LatencyP50 int64
	LatencyP95 int64
	OrderCount int64
	// FirstFillAt 是算进来的最早一笔成交的时间：更早的可能已被历史订单清理删掉。
	FirstFillAt int64
}

const sqlExecutionCosts = `
	SELECT f.c_market_type, f.c_side, f.c_price, f.c_quantity, f.c_role, f.c_traded_at,
		o.c_order_id, o.c_reference_price, o.c_submitted_at, o.c_finished_at,
		o.c_order_type = 'LIMIT' AND o.c_time_in_force = 'GTC'
	FROM t_order_fills f
	JOIN t_trade_orders o ON o.c_space_id = f.c_space_id AND o.c_order_id = f.c_order_id
	WHERE f.c_space_id = ? AND f.%s = ? AND f.c_traded_at >= ? AND f.c_traded_at <= ? AND o.c_owner_type = 'TARGET'
	ORDER BY f.c_traded_at`

// ExecutionCosts 按市场汇总目标单的成交成本，只算还留着明细的成交。
func (s *Store) ExecutionCosts(ctx context.Context, spaceID string, query FillSummaryQuery) ([]ExecutionCost, error) {
	column, owner := "c_trading_account_id", query.TradingAccountID
	if query.LogicalAccountID != "" {
		column, owner = "c_logical_account_id", query.LogicalAccountID
	}
	rows, err := s.db.WithContext(ctx).Raw(fmt.Sprintf(sqlExecutionCosts, column), spaceID, owner, query.StartTime, query.EndTime).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type tally struct {
		cost ExecutionCost
		// slippage 是多付（少收）的金额，reference 是同样数量按参考价的成交额。
		slippage, reference shared.Decimal
		orders              map[string]bool
		latencies           []int64
	}
	tallies := map[string]*tally{}
	for rows.Next() {
		var market, side, priceText, quantityText, role, orderID, referenceText string
		var tradedAt, submittedAt, finishedAt int64
		var resting bool
		if err := rows.Scan(&market, &side, &priceText, &quantityText, &role, &tradedAt, &orderID, &referenceText, &submittedAt, &finishedAt, &resting); err != nil {
			return nil, err
		}
		var values [3]shared.Decimal
		for index, text := range []string{priceText, quantityText, referenceText} {
			if values[index], err = shared.ParseDecimal(text); err != nil {
				return nil, fmt.Errorf("订单 %s 的成交无法解析：%w", orderID, err)
			}
		}
		price, quantity, reference := values[0], values[1], values[2]
		current := tallies[market]
		if current == nil {
			current = &tally{cost: ExecutionCost{MarketType: market, FirstFillAt: tradedAt}, orders: map[string]bool{}}
			tallies[market] = current
		}
		current.cost.Notional = current.cost.Notional.Add(price.Mul(quantity))
		if role == "MAKER" {
			current.cost.MakerNotional = current.cost.MakerNotional.Add(price.Mul(quantity))
		}
		if resting {
			continue
		}
		gap := price.Sub(reference)
		if side == "SELL" {
			gap = gap.Neg()
		}
		current.slippage = current.slippage.Add(gap.Mul(quantity))
		current.reference = current.reference.Add(reference.Mul(quantity))
		if !current.orders[orderID] {
			current.orders[orderID] = true
			if submittedAt > 0 && finishedAt >= submittedAt {
				current.latencies = append(current.latencies, finishedAt-submittedAt)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := make([]ExecutionCost, 0, len(tallies))
	for _, current := range tallies {
		if !current.reference.IsZero() {
			bps := current.slippage.Mul(shared.MustDecimal("10000")).Div(current.reference)
			current.cost.SlippageBps = &bps
		}
		current.cost.OrderCount = int64(len(current.orders))
		slices.Sort(current.latencies)
		current.cost.LatencyP50, current.cost.LatencyP95 = percentile(current.latencies, 50), percentile(current.latencies, 95)
		result = append(result, current.cost)
	}
	slices.SortFunc(result, func(a, b ExecutionCost) int {
		if a.MarketType < b.MarketType {
			return -1
		}
		return 1
	})
	return result, nil
}

// percentile 返回已排序的数里不小于 p% 的那个（最近排名法）；没有数时为 0。
func percentile(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[(len(sorted)*p+99)/100-1]
}
