package operator

import (
	"context"
	"errors"
	"fmt"

	"github.com/mooyang-code/moox/modules/trade/internal/application/exposure"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// ErrExposureLimit 表示人工开仓单会让组合的总敞口超过风控设置的上限。
var ErrExposureLimit = errors.New("超过组合总敞口上限")

// EquitySource 给总敞口上限取组合受管权益（严格口径，同目标换算）。
type EquitySource interface {
	ResolveLogicalAccountEquity(context.Context, string, string) (shared.Decimal, int64, error)
}

// checkExposureLimit 在组合设置了总敞口上限时检查人工开仓单：受管持仓市值 + 未成交开仓单 + 本单 ≤ 上限 × 权益。
// 先看方向：减仓方向的单（合约反向、现货卖出）不查，上限读不出来时也照常提交。调用方持有组合锁，同一组合的人工单不会并发通过。
func (s *Service) checkExposureLimit(
	ctx context.Context,
	command ManualOrderCommand,
	instrument store.InstrumentRecord,
	quote Quote,
) error {
	opening, err := s.manualOrderOpens(ctx, command, instrument)
	if err != nil || !opening {
		return err
	}
	limits, err := s.Store.ResolveRiskLimits(ctx, command.SpaceID, command.LogicalAccountID)
	if err != nil || limits.MaxGrossWeight.IsZero() {
		return err
	}
	if s.Equity == nil {
		return ErrServiceConfig
	}
	held, err := s.openExposure(ctx, command.SpaceID, command.LogicalAccountID)
	if err != nil {
		return err
	}
	equity, _, err := s.Equity.ResolveLogicalAccountEquity(ctx, command.SpaceID, command.LogicalAccountID)
	if err != nil {
		return err
	}
	price := quote.Price
	if command.Type == exchange.OrderTypeLimit && command.LimitPrice != nil {
		price = *command.LimitPrice
	}
	order := command.Quantity.Mul(price)
	if held.Add(order).Cmp(equity.Mul(limits.MaxGrossWeight)) <= 0 {
		return nil
	}
	return fmt.Errorf("%w：现有持仓和未成交开仓单 %s 加本单 %s，超过权益 %s 的 %s 倍", ErrExposureLimit,
		held.RoundDown(2), order.RoundDown(2), equity.RoundDown(2), limits.MaxGrossWeight)
}

// manualOrderOpens 报告人工单是不是开仓方向。合约反向单要么只减仓、要么因为穿零被下单服务拒绝，都不算开仓。
func (s *Service) manualOrderOpens(ctx context.Context, command ManualOrderCommand, instrument store.InstrumentRecord) (bool, error) {
	market := exchange.MarketType(instrument.MarketType)
	reducing := false
	if exchange.RuleFor(market).ReduceOnly {
		positions, err := s.Store.ListPositions(ctx, command.SpaceID, command.TradingAccountID,
			exchange.NewSymbolKey(market, instrument.ExchangeSymbol))
		if err != nil {
			return false, err
		}
		net := shared.Zero()
		for _, position := range positions {
			quantity, err := shared.ParseDecimal(position.SignedQuantity)
			if err != nil {
				return false, err
			}
			net = net.Add(quantity)
		}
		reducing = !net.IsZero() && net.IsNegative() == (command.Side == exchange.SideBuy)
	}
	return orderapp.OpensPosition(market, command.Side, reducing), nil
}

// openExposure 返回组合启用成员的受管持仓市值（多空按绝对值相加）加未成交开仓单的金额。
func (s *Service) openExposure(ctx context.Context, spaceID, logicalAccountID string) (shared.Decimal, error) {
	total := shared.Zero()
	logical, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return total, err
	}
	settings, err := s.Store.ResolveFundSettings(logical)
	if err != nil {
		return total, err
	}
	members, err := s.Store.ListLogicalAccountMembers(ctx, spaceID, logicalAccountID, false)
	if err != nil {
		return total, err
	}
	accountIDs := make([]string, 0, len(members))
	for _, member := range members {
		accountIDs = append(accountIDs, member.TradingAccountID)
		account, err := s.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
		if err != nil {
			return total, err
		}
		instruments, err := s.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
		if err != nil {
			return total, err
		}
		index := exposure.Index(instruments, account.SettlementAsset)
		if account.HasBalanceMarket() {
			managed, err := s.Store.ManagedAssets(ctx, spaceID, account.TradingAccountID)
			if err != nil {
				return total, err
			}
			holdings, err := exposure.ManagedSpotHoldings(account, managed)
			if err != nil {
				return total, err
			}
			for _, holding := range holdings {
				// 没有可交易标的的余额（已下架、零头）估不出价，不计入。
				spot, ok := index.TradableSpot(holding.Asset)
				if !ok {
					continue
				}
				quote, err := s.Prices.LatestPrice(ctx, account.TradingAccountID, exchange.NewSymbolKey(spot.MarketType, spot.ExchangeSymbol))
				if err != nil {
					return total, err
				}
				total = total.Add(holding.Total.Mul(quote.Price))
			}
		}
		if account.HasPositionMarket() {
			records, err := s.Store.ListPositions(ctx, spaceID, account.TradingAccountID, exchange.SymbolKey{})
			if err != nil {
				return total, err
			}
			prices := make(map[exchange.SymbolKey]shared.Decimal, len(records))
			for _, record := range records {
				for _, raw := range []string{record.MarkPrice, record.EntryPrice} {
					if price, err := shared.ParseDecimal(raw); err == nil && price.Cmp(shared.Zero()) > 0 {
						prices[exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol)] = price
						break
					}
				}
			}
			positions, err := exposure.ManagedSwapPositions(records, index, settings)
			if err != nil {
				return total, err
			}
			for _, position := range positions {
				price, ok := prices[position.Symbol]
				if !ok {
					return total, fmt.Errorf("持仓 %s 没有价格，算不出敞口", position.Symbol.Symbol)
				}
				total = total.Add(position.Quantity.Abs().Mul(price))
			}
		}
	}
	grouped, err := s.Store.BatchListActiveOrdersForAccounts(ctx, spaceID, accountIDs)
	if err != nil {
		return total, err
	}
	for _, orders := range grouped {
		for _, order := range orders {
			if order.LogicalAccountID != logicalAccountID ||
				!orderapp.OpensPosition(exchange.MarketType(order.MarketType), exchange.Side(order.Side), order.ReduceOnly) {
				continue
			}
			remaining, err := remainingOrderValue(order)
			if err != nil {
				return total, err
			}
			total = total.Add(remaining)
		}
	}
	return total, nil
}

// remainingOrderValue 是订单未成交部分按限价（市价单按参考价）算的金额。
func remainingOrderValue(order store.OrderRecord) (shared.Decimal, error) {
	quantity, err := shared.ParseDecimal(order.Quantity)
	if err != nil {
		return shared.Zero(), err
	}
	filled := shared.Zero()
	if order.FilledQuantity != "" {
		if filled, err = shared.ParseDecimal(order.FilledQuantity); err != nil {
			return shared.Zero(), err
		}
	}
	raw := order.ReferencePrice
	if order.LimitPrice != nil && *order.LimitPrice != "" {
		raw = *order.LimitPrice
	}
	price, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero(), err
	}
	return quantity.Sub(filled).Mul(price), nil
}
