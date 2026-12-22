package operator

import (
	"context"
	"errors"
	"fmt"

	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// CancelOpeningOrders 撤掉组合里开仓方向的人工单和系统单（风控限制开仓时每轮调用）。平仓方向的挂单保留，
// 策略目标单由执行器的暂停流程撤。组合锁被占用时返回 ErrLogicalAccountBusy，下一轮再撤。
// 总时长和清仓一样有上限，交易所超时时撤不完的下一轮继续，免得拖住整轮风控。
func (s *Service) CancelOpeningOrders(ctx context.Context, spaceID, logicalAccountID string) error {
	if err := s.validate(); err != nil {
		return err
	}
	lockCtx, lockCancel := context.WithTimeout(ctx, flattenLockWait)
	unlock, err := s.Store.LockLogicalAccountContext(lockCtx, spaceID, logicalAccountID)
	lockCancel()
	if err != nil {
		return ErrLogicalAccountBusy
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, s.flattenTimeout())
	defer cancel()
	orders, _, err := s.Store.ListOrders(ctx, spaceID, store.OrderQuery{LogicalAccountID: logicalAccountID, OnlyOpen: true, Limit: 1000})
	if err != nil {
		return err
	}
	var errs []error
	for _, current := range orders {
		if current.OwnerType != string(orderdomain.OwnerOperator) && current.OwnerType != string(orderdomain.OwnerSystem) {
			continue
		}
		if !orderapp.OpensPosition(exchange.MarketType(current.MarketType), exchange.Side(current.Side), current.ReduceOnly) {
			continue
		}
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("撤单超过期限，剩下的下一轮再撤：%w", err))
			break
		}
		if err := s.stopOrder(ctx, current); err != nil {
			errs = append(errs, fmt.Errorf("撤单 %s：%w", current.OrderID, err))
		}
	}
	return errors.Join(errs...)
}
