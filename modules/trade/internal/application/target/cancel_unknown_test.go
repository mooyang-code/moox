package target

import (
	"context"
	"errors"
	"testing"
	"time"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

type cancelUnknownOrderStub struct {
	*targetOrderServiceStub
	recovered []string
	recoverFn func(ctx context.Context, spaceID, orderID string) (orderdomain.Order, error)
}

func (s *cancelUnknownOrderStub) RecoverCancel(ctx context.Context, spaceID, orderID string) (orderdomain.Order, error) {
	s.recovered = append(s.recovered, orderID)
	if s.recoverFn != nil {
		return s.recoverFn(ctx, spaceID, orderID)
	}
	return s.targetOrderServiceStub.RecoverCancel(ctx, spaceID, orderID)
}

func setOrderStateInStore(t *testing.T, s *store.Store, spaceID, orderID string, state orderdomain.State) {
	t.Helper()
	ctx := context.Background()
	record, err := s.GetOrder(ctx, spaceID, orderID)
	require.NoError(t, err)
	expected := record.Version
	record.State = string(state)
	record.Version++
	if state.Terminal() {
		record.RemainingReservedQuantity = "0"
		record.FinishedAt = time.Now().UnixMilli()
	}
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}))
}

// 当前有效目标子单处于 CANCELING 时仍走快路径等待推送/同步；
// 处于 CANCEL_UNKNOWN 时 waitingOnChildren 必须放行，由 handleTargetChildren 调 stopOrder 推进恢复，不得空等。
func TestCurrentTargetCancelUnknownDrivesStopOrderWhileCancelingStaysOnFastPath(t *testing.T) {
	t.Run("canceling-stays-on-fast-path", func(t *testing.T) {
		f := swapPolicyFixture(t, restingSettings)
		f.now = time.Now().UTC()
		f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
		f.gtcOrder(t, "own-canceling", "target-current", "CANCELING")

		targetRec, err := f.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		orders := &cancelUnknownOrderStub{targetOrderServiceStub: f.orders}
		executor := f.restingExecutor()
		executor.Orders = orders

		waiting, err := executor.waitingOnChildren(context.Background(), "space-1", "logical-1", targetRec)
		require.NoError(t, err)
		require.True(t, waiting, "CANCELING 子单必须保留快路径等待推送/同步")

		res, err := executor.Converge(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverging, res.Status)
		require.Equal(t, "wait", res.Action)
		require.Empty(t, orders.recovered, "快路径不得调 RecoverCancel")
		require.Empty(t, orders.canceled, "快路径不得调 Cancel")
	})

	t.Run("cancel-unknown-recovers-to-canceled-then-converges", func(t *testing.T) {
		f := swapPolicyFixture(t, restingSettings)
		f.now = time.Now().UTC()
		f.position(t, "account-a", "BTCUSDT", "10")
		f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
		f.gtcOrder(t, "own-cancel-unknown", "target-current", "CANCEL_UNKNOWN")

		targetRec, err := f.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		orders := &cancelUnknownOrderStub{
			targetOrderServiceStub: f.orders,
			recoverFn: func(_ context.Context, spaceID, orderID string) (orderdomain.Order, error) {
				setOrderStateInStore(t, f.store, spaceID, orderID, orderdomain.Canceled)
				return orderdomain.Order{State: orderdomain.Canceled}, nil
			},
		}
		executor := f.restingExecutor()
		executor.Orders = orders

		waiting, err := executor.waitingOnChildren(context.Background(), "space-1", "logical-1", targetRec)
		require.NoError(t, err)
		require.False(t, waiting, "CANCEL_UNKNOWN 必须退出快路径，交给 handleTargetChildren 推进")

		first, err := executor.Converge(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverging, first.Status)
		require.Equal(t, "wait", first.Action)
		require.Equal(t, []string{"own-cancel-unknown"}, orders.recovered, "必须推进 stopOrder -> RecoverCancel")
		require.Empty(t, orders.canceled, "已确认撤掉不再重发撤单")

		// 下一轮订单已是终态，目标正常收敛。
		second, err := executor.Converge(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverged, second.Status)
	})

	t.Run("cancel-unknown-still-unresolved-waits-without-error", func(t *testing.T) {
		f := swapPolicyFixture(t, restingSettings)
		f.now = time.Now().UTC()
		f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
		f.gtcOrder(t, "own-unresolved", "target-current", "CANCEL_UNKNOWN")

		orders := &cancelUnknownOrderStub{targetOrderServiceStub: f.orders}
		executor := f.restingExecutor()
		executor.Orders = orders

		// RecoverCancel 后仍停在 CANCEL_UNKNOWN：orderapp.Stop 返回 ErrCancelUnresolved，
		// stopOrder 吸收为 nil，本轮保持 CONVERGING/wait 下一轮继续确认。
		res, err := executor.Converge(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverging, res.Status)
		require.Equal(t, "wait", res.Action)
		require.Equal(t, []string{"own-unresolved"}, orders.recovered)
	})

	t.Run("cancel-unknown-reverted-to-open-triggers-recancel", func(t *testing.T) {
		f := swapPolicyFixture(t, restingSettings)
		f.now = time.Now().UTC()
		f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
		f.gtcOrder(t, "own-reopen", "target-current", "CANCEL_UNKNOWN")

		orders := &cancelUnknownOrderStub{
			targetOrderServiceStub: f.orders,
			recoverFn: func(_ context.Context, spaceID, orderID string) (orderdomain.Order, error) {
				setOrderStateInStore(t, f.store, spaceID, orderID, orderdomain.Open)
				return orderdomain.Order{State: orderdomain.Open}, nil
			},
		}
		executor := f.restingExecutor()
		executor.Orders = orders

		res, err := executor.Converge(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverging, res.Status)
		require.Equal(t, "wait", res.Action)
		require.Equal(t, []string{"own-reopen"}, orders.recovered)
		require.Equal(t, []string{"own-reopen"}, orders.canceled, "确认撤单未生效回到 OPEN 后应补发撤单")
	})

	t.Run("cancel-unknown-exchange-error-propagates", func(t *testing.T) {
		f := swapPolicyFixture(t, restingSettings)
		f.now = time.Now().UTC()
		f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
		f.gtcOrder(t, "own-err", "target-current", "CANCEL_UNKNOWN")

		boom := errors.New("exchange rate limited")
		orders := &cancelUnknownOrderStub{
			targetOrderServiceStub: f.orders,
			recoverFn: func(context.Context, string, string) (orderdomain.Order, error) {
				return orderdomain.Order{}, boom
			},
		}
		executor := f.restingExecutor()
		executor.Orders = orders

		_, err := executor.Converge(context.Background(), "space-1", "logical-1")
		require.ErrorIs(t, err, boom)
	})

	t.Run("non-gtc-cancel-unknown-stays-on-fast-path", func(t *testing.T) {
		f := swapPolicyFixture(t, restingSettings)
		f.now = time.Now().UTC()
		f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
		f.order(t, store.OrderRecord{
			SpaceID: "space-1", OrderID: "own-market-cancel-unknown", TradingAccountID: "account-a",
			LogicalAccountID: "logical-1", InstanceID: "runner-1", ClientOrderID: "own-market-cancel-unknown",
			ExchangeOrderID: "exchange-market-1", Exchange: "binance", MarketType: "swap",
			InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
			OrderType: "MARKET", TimeInForce: "", Side: "BUY", Quantity: "1", ReferencePrice: "100",
			OwnerType: "TARGET", OwnerID: "target-current", State: "CANCEL_UNKNOWN",
			SubmittedAt: f.now.UnixMilli(), Version: 1,
		})

		targetRec, err := f.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		orders := &cancelUnknownOrderStub{targetOrderServiceStub: f.orders}
		executor := f.restingExecutor()
		executor.Orders = orders

		waiting, err := executor.waitingOnChildren(context.Background(), "space-1", "logical-1", targetRec)
		require.NoError(t, err)
		require.True(t, waiting, "非 GTC 的 CANCEL_UNKNOWN 子单与 stopOrder(RestingOnly) 口径一致，保留快路径等待推送/对账")

		res, err := executor.Converge(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverging, res.Status)
		require.Equal(t, "wait", res.Action)
		require.Empty(t, orders.recovered, "非 GTC 子单不走 stopOrder 空转")
		require.Empty(t, orders.canceled)
	})
}
