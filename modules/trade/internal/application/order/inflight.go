package order

import (
	"context"
	"errors"
	"fmt"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// ErrSubmitUnconfirmed 表示订单的提交结果还没有从交易所确认下来。这种单不能直接撤：
// 撤单被拒后会得到一个没有交易所单号的挂单。调用方要么报错、要么下一轮重试。
var ErrSubmitUnconfirmed = errors.New("订单的提交结果还没有得到交易所确认")

// ErrCancelUnresolved 表示上一次撤单的结果还没有从交易所确认下来：订单可能已经撤掉，也可能还挂在簿上。
// 这种单不能当作已经收尾放行（放行之后就没人再撤它了），调用方要么报错重试、要么下一轮再确认。
var ErrCancelUnresolved = errors.New("撤单结果还没有得到交易所确认")

// RecordSource 读订单记录，*store.Store 实现它。
type RecordSource interface {
	GetOrder(ctx context.Context, spaceID, orderID string) (store.OrderRecord, error)
}

// InflightOrders 是组合动作 Advance、Stop 用到的单步订单动作，Service 实现它。
// 组合动作按接口调用，各下单方把自己的订单服务传进来即可，状态分支不必各写一份。
type InflightOrders interface {
	DiscardPending(ctx context.Context, spaceID, orderID string) (orderdomain.Order, error)
	ResolveUnknown(ctx context.Context, spaceID, orderID string) (orderdomain.Order, error)
	Cancel(ctx context.Context, spaceID, orderID string) (orderdomain.Order, error)
	RecoverCancel(ctx context.Context, spaceID, orderID string) (orderdomain.Order, error)
}

// deferredCanceler 是能撤单而不立刻同步、撤完一批再同步一次的订单服务（Service 实现）。
type deferredCanceler interface {
	CancelWithoutSync(ctx context.Context, spaceID, orderID string) (orderdomain.Order, error)
}

// StopOptions 是结束一笔在途单时的两个取舍。零值是人工操作与系统单维护的做法：
// 还挂着的单一律撤，撤单中、撤单结果未知的都去确认撤单结果。
type StopOptions struct {
	// RestingOnly 为真时只结束可能一直挂在簿上的单（限价 GTC）：市价、IOC 单提交出去也会自己结束，
	// 撤它只会和成交赛跑，结束后按最新持仓重算更稳；交易所已受理的撤单（撤单中）同样会自己结束。
	// 目标执行器用它。
	RestingOnly bool
	// WithoutSync 为真时撤单请求成功后不同步账户：一次撤一批单时每笔都同步会做 N 次全量同步、超出调用期限。
	// 调用方撤完一批后，对 StopResult.Canceled 为真的账户各调一次 SyncAfterCancel。
	WithoutSync bool
	// AlreadyResolved 为真时不再向交易所确认提交结果：调用方本轮已经批量确认过（见 ResolveUnknownBatch）。
	// 每轮都逐笔查单会在下单超时故障后打满交易所限频，所以目标执行器的第 1 阶段用它。
	// 待提交的单照常丢弃；提交结果仍然未知的直接返回 ErrSubmitUnconfirmed。
	AlreadyResolved bool
}

// StopResult 是结束一笔在途单的结果。
type StopResult struct {
	// Canceled 为真表示这一次向交易所发出了撤单请求并且成功。
	Canceled bool
}

// Advance 把一笔还没有交易所结果的在途单推进到确定状态，返回推进后的订单记录：
//   - 待提交（还没发出去）的丢弃；
//   - 提交中、提交结果未知的先向交易所确认结果，确认下来还是待提交（查无此单）的接着丢弃。
//
// 已经有交易所结果的单（挂单中、部分成交、撤单中、已结束）原样返回。
// 推进之后提交结果仍然未知（还在查单窗口内）不算错误，返回的记录仍是未知状态，调用方下一轮再推进。
func Advance(
	ctx context.Context,
	records RecordSource,
	orders InflightOrders,
	spaceID, orderID string,
) (store.OrderRecord, error) {
	return advance(ctx, records, orders, spaceID, orderID, false)
}

// advance 是 Advance 的实现；alreadyResolved 为真时跳过向交易所确认提交结果这一步（调用方本轮已经确认过）。
func advance(
	ctx context.Context,
	records RecordSource,
	orders InflightOrders,
	spaceID, orderID string,
	alreadyResolved bool,
) (store.OrderRecord, error) {
	record, err := records.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return store.OrderRecord{}, err
	}
	switch orderdomain.State(record.State) {
	case orderdomain.Pending:
		if _, err := orders.DiscardPending(ctx, spaceID, orderID); err != nil {
			return store.OrderRecord{}, err
		}
	case orderdomain.Submitting, orderdomain.SubmitUnknown:
		if alreadyResolved {
			return record, nil
		}
		if _, err := orders.ResolveUnknown(ctx, spaceID, orderID); err != nil {
			return store.OrderRecord{}, err
		}
		latest, err := records.GetOrder(ctx, spaceID, orderID)
		if err != nil {
			return store.OrderRecord{}, err
		}
		// 交易所查无此单：订单退回待提交，接着丢弃，不然目标、清仓、补买会一直被它挡住。
		if orderdomain.State(latest.State) != orderdomain.Pending {
			return latest, nil
		}
		if _, err := orders.DiscardPending(ctx, spaceID, orderID); err != nil {
			return store.OrderRecord{}, err
		}
	default:
		return record, nil
	}
	return records.GetOrder(ctx, spaceID, orderID)
}

// Stop 结束一笔还没成交完的在途单。“提交结果未知的单不能直接撤”“撤单结果确认不下来的单不能当作已收尾”
// 这两条规则整个交易模块只写在这里：先按 Advance 推进到确定状态，再按推进后的状态收尾——
// 还挂着的撤单；撤单中、撤单结果未知的先确认撤单结果（撤单请求可能没到交易所），确认完重读状态：
// 已结束或交易所已受理撤单的收工，改回挂单中的再撤一次，仍然确认不下来的返回 ErrCancelUnresolved；
// 已结束的什么也不做。推进之后提交结果仍然未知时返回 ErrSubmitUnconfirmed，这一轮一律不撤。
func Stop(
	ctx context.Context,
	records RecordSource,
	orders InflightOrders,
	spaceID, orderID string,
	opts StopOptions,
) (StopResult, error) {
	latest, err := advance(ctx, records, orders, spaceID, orderID, opts.AlreadyResolved)
	if err != nil {
		return StopResult{}, err
	}
	state := orderdomain.State(latest.State)
	switch {
	case state == orderdomain.Submitting || state == orderdomain.SubmitUnknown:
		return StopResult{}, fmt.Errorf("%w（订单 %s）", ErrSubmitUnconfirmed, orderID)
	case state.Terminal():
		return StopResult{}, nil
	case opts.RestingOnly && !RestingOrder(latest):
		return StopResult{}, nil
	case state == orderdomain.Canceling, state == orderdomain.CancelUnknown:
		if _, err := orders.RecoverCancel(ctx, spaceID, orderID); err != nil {
			return StopResult{}, err
		}
		// 确认撤单结果不报错不等于撤掉了：账户同步可能刚把它改回挂单中，也可能这一轮还是没确认下来。
		if latest, err = records.GetOrder(ctx, spaceID, orderID); err != nil {
			return StopResult{}, err
		}
		switch state := orderdomain.State(latest.State); {
		case state.Terminal(), state == orderdomain.Canceling:
			// 已结束，或交易所已受理撤单（会自己结束）。
			return StopResult{}, nil
		case state != orderdomain.Open && state != orderdomain.PartiallyFilled:
			return StopResult{}, fmt.Errorf("%w（订单 %s）", ErrCancelUnresolved, orderID)
		}
		// 确认下来撤单没生效、订单还挂着：往下再撤一次。
	}
	if deferred, ok := orders.(deferredCanceler); ok && opts.WithoutSync {
		if _, err := deferred.CancelWithoutSync(ctx, spaceID, orderID); err != nil {
			return StopResult{}, err
		}
		return StopResult{Canceled: true}, nil
	}
	if _, err := orders.Cancel(ctx, spaceID, orderID); err != nil {
		return StopResult{}, err
	}
	return StopResult{Canceled: true}, nil
}

// RestingOrder 报告订单是不是可能一直挂在簿上的单：限价 GTC 而且还挂着（挂单中、部分成交），
// 或者撤单结果未知（交易所可能还没真正撤掉，同步之后会改回挂单中）。
func RestingOrder(record store.OrderRecord) bool {
	if record.OrderType != string(exchange.OrderTypeLimit) ||
		record.TimeInForce != string(exchange.TimeInForceGTC) {
		return false
	}
	switch orderdomain.State(record.State) {
	case orderdomain.Open, orderdomain.PartiallyFilled, orderdomain.CancelUnknown:
		return true
	}
	return false
}
