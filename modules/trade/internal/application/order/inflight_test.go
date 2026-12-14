package order

import (
	"context"
	"errors"
	"testing"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// inflightFake 既是订单记录来源，也是单步订单动作的替身：按调用改状态并记下调用顺序，
// 用来锁住组合动作 Advance、Stop 的状态分支。
type inflightFake struct {
	record store.OrderRecord
	calls  []string
	// resolveTo 是解析结果未知之后的状态；为空表示解析不出来，状态不变。
	resolveTo  orderdomain.State
	resolveErr error
	// recoverTo 是确认撤单结果之后的状态；为空表示确认不出来，状态不变（真实的订单服务有这种路径）。
	recoverTo orderdomain.State
}

func (f *inflightFake) GetOrder(_ context.Context, _, _ string) (store.OrderRecord, error) {
	return f.record, nil
}

func (f *inflightFake) DiscardPending(_ context.Context, _, _ string) (orderdomain.Order, error) {
	f.calls = append(f.calls, "discard")
	f.record.State = string(orderdomain.Canceled)
	return orderdomain.Order{}, nil
}

func (f *inflightFake) ResolveUnknown(_ context.Context, _, _ string) (orderdomain.Order, error) {
	f.calls = append(f.calls, "resolve")
	if f.resolveErr != nil {
		return orderdomain.Order{}, f.resolveErr
	}
	if f.resolveTo != "" {
		f.record.State = string(f.resolveTo)
	}
	return orderdomain.Order{}, nil
}

func (f *inflightFake) Cancel(_ context.Context, _, _ string) (orderdomain.Order, error) {
	f.calls = append(f.calls, "cancel")
	return orderdomain.Order{}, nil
}

func (f *inflightFake) CancelWithoutSync(_ context.Context, _, _ string) (orderdomain.Order, error) {
	f.calls = append(f.calls, "cancel_without_sync")
	return orderdomain.Order{}, nil
}

func (f *inflightFake) RecoverCancel(_ context.Context, _, _ string) (orderdomain.Order, error) {
	f.calls = append(f.calls, "recover_cancel")
	if f.recoverTo != "" {
		f.record.State = string(f.recoverTo)
	}
	return orderdomain.Order{}, nil
}

func restingRecord(state orderdomain.State) store.OrderRecord {
	return store.OrderRecord{
		SpaceID: "space-1", OrderID: "order-1", TradingAccountID: "account-a",
		OrderType: "LIMIT", TimeInForce: "GTC", State: string(state),
	}
}

func marketRecord(state orderdomain.State) store.OrderRecord {
	return store.OrderRecord{
		SpaceID: "space-1", OrderID: "order-1", TradingAccountID: "account-a",
		OrderType: "MARKET", TimeInForce: "IOC", State: string(state),
	}
}

func TestAdvanceDiscardsPendingAndResolvesUnknown(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name      string
		record    store.OrderRecord
		resolveTo orderdomain.State
		calls     []string
		state     orderdomain.State
	}{
		{"待提交的直接丢弃", restingRecord(orderdomain.Pending), "", []string{"discard"}, orderdomain.Canceled},
		{"提交中的先确认结果", restingRecord(orderdomain.Submitting), orderdomain.Open, []string{"resolve"}, orderdomain.Open},
		{
			"查无此单退回待提交的接着丢弃",
			restingRecord(orderdomain.SubmitUnknown), orderdomain.Pending,
			[]string{"resolve", "discard"}, orderdomain.Canceled,
		},
		{"确认不出来的保持未知，不报错", restingRecord(orderdomain.SubmitUnknown), "", []string{"resolve"}, orderdomain.SubmitUnknown},
		{"已经有交易所结果的不动", restingRecord(orderdomain.Open), "", nil, orderdomain.Open},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &inflightFake{record: test.record, resolveTo: test.resolveTo}
			latest, err := Advance(ctx, fake, fake, "space-1", "order-1")
			require.NoError(t, err)
			require.Equal(t, test.calls, fake.calls)
			require.Equal(t, string(test.state), latest.State)
		})
	}
}

// 提交结果还没确认下来的单不能直接撤：撤单被拒后会得到一个没有交易所单号的挂单。
func TestStopNeverCancelsAnUnconfirmedSubmit(t *testing.T) {
	fake := &inflightFake{record: restingRecord(orderdomain.SubmitUnknown)}
	result, err := Stop(context.Background(), fake, fake, "space-1", "order-1", StopOptions{})
	require.ErrorIs(t, err, ErrSubmitUnconfirmed)
	require.False(t, result.Canceled)
	require.Equal(t, []string{"resolve"}, fake.calls, "只确认结果，一次撤单都不发")
}

func TestStopTailByState(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name      string
		record    store.OrderRecord
		recoverTo orderdomain.State
		opts      StopOptions
		calls     []string
		canceled  bool
	}{
		{"挂着的单撤掉", restingRecord(orderdomain.Open), "", StopOptions{}, []string{"cancel"}, true},
		{"部分成交的也撤", restingRecord(orderdomain.PartiallyFilled), "", StopOptions{}, []string{"cancel"}, true},
		{"撤单中的去确认撤单结果", restingRecord(orderdomain.Canceling), "", StopOptions{}, []string{"recover_cancel"}, false},
		{
			"撤单结果未知的去确认，确认下来已撤掉就收工",
			restingRecord(orderdomain.CancelUnknown), orderdomain.Canceled,
			StopOptions{}, []string{"recover_cancel"}, false,
		},
		{
			"确认下来订单又挂回簿上：再撤一次",
			restingRecord(orderdomain.CancelUnknown), orderdomain.Open,
			StopOptions{}, []string{"recover_cancel", "cancel"}, true,
		},
		{
			"确认下来订单又挂回簿上：撤一批单时同样不逐笔同步",
			restingRecord(orderdomain.CancelUnknown), orderdomain.Open,
			StopOptions{WithoutSync: true}, []string{"recover_cancel", "cancel_without_sync"}, true,
		},
		{"已结束的什么也不做", restingRecord(orderdomain.Filled), "", StopOptions{}, nil, false},
		{
			"先推进再撤：待提交的只丢弃",
			restingRecord(orderdomain.Pending), "", StopOptions{}, []string{"discard"}, false,
		},
		{
			"只管挂着的单时，市价单不撤",
			marketRecord(orderdomain.Open), "", StopOptions{RestingOnly: true}, nil, false,
		},
		{
			"只管挂着的单时，交易所已受理的撤单不碰",
			restingRecord(orderdomain.Canceling), "", StopOptions{RestingOnly: true}, nil, false,
		},
		{
			"只管挂着的单时，撤单结果未知的限价单仍要确认",
			restingRecord(orderdomain.CancelUnknown), orderdomain.Canceled,
			StopOptions{RestingOnly: true}, []string{"recover_cancel"}, false,
		},
		{
			"撤一批单时不逐笔同步账户",
			restingRecord(orderdomain.Open), "", StopOptions{WithoutSync: true}, []string{"cancel_without_sync"}, true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := &inflightFake{record: test.record, recoverTo: test.recoverTo}
			result, err := Stop(ctx, fake, fake, "space-1", "order-1", test.opts)
			require.NoError(t, err)
			require.Equal(t, test.calls, fake.calls)
			require.Equal(t, test.canceled, result.Canceled)
		})
	}
}

// 推进失败（查单超时等）时一律不撤，错误原样返回给调用方。
func TestStopReturnsAdvanceFailureWithoutCanceling(t *testing.T) {
	wantErr := errors.New("查单超时")
	fake := &inflightFake{record: restingRecord(orderdomain.SubmitUnknown), resolveErr: wantErr}
	result, err := Stop(context.Background(), fake, fake, "space-1", "order-1", StopOptions{})
	require.ErrorIs(t, err, wantErr)
	require.False(t, result.Canceled)
	require.Equal(t, []string{"resolve"}, fake.calls)
}

func TestRestingOrderCoversUnknownCancelResult(t *testing.T) {
	require.True(t, RestingOrder(restingRecord(orderdomain.Open)))
	require.True(t, RestingOrder(restingRecord(orderdomain.PartiallyFilled)))
	// 撤单结果未知：交易所可能还没真正撤掉，账户同步之后会改回挂单中，仍按“可能挂在簿上”处理。
	require.True(t, RestingOrder(restingRecord(orderdomain.CancelUnknown)))
	require.False(t, RestingOrder(restingRecord(orderdomain.Canceling)))
	require.False(t, RestingOrder(marketRecord(orderdomain.Open)))
}

// 确认撤单结果不报错，不等于撤掉了：订单仍是撤单结果未知时不能当作已收尾放行，
// 否则过期目标一置为已过期就没人再撤它，限价 GTC 单会一直挂在簿上。
func TestStopRejectsUnresolvedCancelResult(t *testing.T) {
	for _, opts := range []StopOptions{{}, {RestingOnly: true}, {WithoutSync: true}} {
		fake := &inflightFake{record: restingRecord(orderdomain.CancelUnknown)}
		result, err := Stop(context.Background(), fake, fake, "space-1", "order-1", opts)
		require.ErrorIs(t, err, ErrCancelUnresolved)
		require.False(t, result.Canceled)
		require.Equal(t, []string{"recover_cancel"}, fake.calls, "确认一次，不再撤单")
	}
}

// 本轮已经批量确认过提交结果时不再逐笔查单：待提交的照常丢弃，仍然未知的直接报错。
func TestStopSkipsResolveWhenAlreadyResolved(t *testing.T) {
	ctx := context.Background()
	unknown := &inflightFake{record: restingRecord(orderdomain.SubmitUnknown), resolveTo: orderdomain.Open}
	_, err := Stop(ctx, unknown, unknown, "space-1", "order-1", StopOptions{AlreadyResolved: true})
	require.ErrorIs(t, err, ErrSubmitUnconfirmed)
	require.Empty(t, unknown.calls, "一次查单都不发")

	pending := &inflightFake{record: restingRecord(orderdomain.Pending)}
	result, err := Stop(ctx, pending, pending, "space-1", "order-1", StopOptions{AlreadyResolved: true})
	require.NoError(t, err)
	require.False(t, result.Canceled)
	require.Equal(t, []string{"discard"}, pending.calls)

	open := &inflightFake{record: restingRecord(orderdomain.Open)}
	result, err = Stop(ctx, open, open, "space-1", "order-1", StopOptions{AlreadyResolved: true})
	require.NoError(t, err)
	require.True(t, result.Canceled)
	require.Equal(t, []string{"cancel"}, open.calls)
}
