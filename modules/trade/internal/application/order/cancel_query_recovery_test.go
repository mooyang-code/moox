package order

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/stretchr/testify/require"
)

type recoveryQueryAdapter struct {
	*adapterStub
	wait bool
}

type recoveryFillSync struct {
	reducer *fillreduce.Reducer
	fill    exchange.Fill
}

func (s recoveryFillSync) SyncAccount(ctx context.Context, id string) error {
	_, err := s.reducer.ApplyFill(ctx, s.fill, fillreduce.Source{SpaceID: "space-1", TradingAccountID: id, Kind: fillreduce.OriginRESTSnapshot})
	return err
}

func TestRecoverCancelTerminalQueryWaitsForRealFillReducer(t *testing.T) {
	s, db, a := newTestService(t)
	require.NoError(t, db.DBForTest().Exec("UPDATE t_trade_instruments SET c_instrument_id='BTC-USDT-SPOT',c_environment='TESTNET'").Error)
	spec := testSpec(s.now())
	pending, err := s.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	_, err = s.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	setStoredOrderState(t, db, string(pending.ID), orderdomain.CancelUnknown, s.now())
	a.getResult = exchange.Order{Market: exchange.MarketTypeSwap, ExchangeOrderID: "exchange-order-1", Status: exchange.OrderStatusFilled}
	s.Syncer = recoveryFillSync{reducer: &fillreduce.Reducer{Store: db}, fill: exchange.Fill{Market: exchange.MarketTypeSpot, ExchangeTradeID: "terminal-fill", ExchangeOrderID: "exchange-order-1", ClientOrderID: spec.ClientOrderID, ExchangeSymbol: "BTC-USDT", Side: exchange.SideBuy, Quantity: spec.Quantity, Price: shared.MustDecimal("100"), Fee: shared.Zero(), FeeAsset: "USDT", TradedAt: s.now()}}
	result, err := s.RecoverCancel(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Filled, result.State)
	require.Zero(t, a.cancelCalls)
	require.Equal(t, 1, a.getCalls)
	stored, err := db.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "0", stored.RemainingReservedQuantity)
}

func (a recoveryQueryAdapter) Adapter(string) (execution.ExecutionAdapter, error) { return a, nil }
func (a recoveryQueryAdapter) GetOrder(ctx context.Context, symbol exchange.SymbolKey, id string) (exchange.Order, error) {
	if a.wait {
		a.getCalls++
		<-ctx.Done()
		return exchange.Order{}, ctx.Err()
	}
	return a.adapterStub.GetOrder(ctx, symbol, id)
}
func (a recoveryQueryAdapter) GetOrderByExchangeID(ctx context.Context, symbol exchange.SymbolKey, id string) (exchange.Order, error) {
	if a.wait {
		a.getCalls++
		<-ctx.Done()
		return exchange.Order{}, ctx.Err()
	}
	return a.adapterStub.GetOrderByExchangeID(ctx, symbol, id)
}

func TestRecoverCancelQueriesBeforeAnyMutation(t *testing.T) {
	for _, path := range []string{"timeout", "filled", "open"} {
		t.Run(path, func(t *testing.T) {
			s, db, a := newTestService(t)
			pending, err := s.Place(context.Background(), "space-1", testSpec(s.now()))
			require.NoError(t, err)
			_, err = s.Submit(context.Background(), "space-1", string(pending.ID))
			require.NoError(t, err)
			setStoredOrderState(t, db, string(pending.ID), orderdomain.CancelUnknown, s.now())
			s.Syncer = &syncerStub{}
			a.getResult = exchange.Order{Market: exchange.MarketTypeSwap, ExchangeOrderID: "exchange-1", Status: exchange.OrderStatusOpen}
			if path == "filled" {
				a.getResult.Status = exchange.OrderStatusFilled
			}
			s.Adapters = recoveryQueryAdapter{adapterStub: a, wait: path == "timeout"}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			_, err = s.RecoverCancel(ctx, "space-1", string(pending.ID))
			require.Equal(t, 1, a.getCalls)
			if path == "open" {
				require.NoError(t, err)
				require.Equal(t, 1, a.cancelCalls)
			} else {
				require.Zero(t, a.cancelCalls)
			}
			if path == "timeout" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			stored, readErr := db.GetOrder(context.Background(), "space-1", string(pending.ID))
			require.NoError(t, readErr)
			require.Equal(t, "CANCEL_UNKNOWN", stored.State)
			require.NotEqual(t, "0", stored.RemainingReservedQuantity)
		})
	}
}

func TestCancelAndRecoverCancelPreferExchangeOrderID(t *testing.T) {
	t.Run("prefers-exchange-order-id", func(t *testing.T) {
		s, db, a := newTestService(t)
		s.Syncer = &syncerStub{}
		spec := testSpec(s.now())
		pending, err := s.Place(context.Background(), "space-1", spec)
		require.NoError(t, err)
		submitted, err := s.Submit(context.Background(), "space-1", string(pending.ID))
		require.NoError(t, err)
		require.NotEmpty(t, submitted.ExchangeOrderID)

		// 模拟外部导入的无 clOrdId 挂单（本地占位 ClientOrderID + 真实 ExchangeOrderID）。
		require.NoError(t, db.DBForTest().Exec(
			"UPDATE t_trade_orders SET c_client_order_id = ?, c_exchange_order_id = ?, c_owner_type = 'EXTERNAL' WHERE c_order_id = ?",
			"external-swap-BTC-USDT-1752588852617379840", "1752588852617379840", string(pending.ID),
		).Error)

		_, err = s.Cancel(context.Background(), "space-1", string(pending.ID))
		require.NoError(t, err)
		require.Equal(t, "1752588852617379840", a.lastCancelReq.ExchangeOrderID)
		require.Equal(t, "external-swap-BTC-USDT-1752588852617379840", a.lastCancelReq.ClientOrderID)

		// 进入 CANCEL_UNKNOWN 后恢复：优先调 GetOrderByExchangeID，不走 GetOrder；若仍挂着则继续按 ExchangeOrderID 撤单。
		setStoredOrderState(t, db, string(pending.ID), orderdomain.CancelUnknown, s.now())
		a.getResult = exchange.Order{
			Market:          exchange.MarketTypeSwap,
			ExchangeOrderID: "1752588852617379840",
			Status:          exchange.OrderStatusOpen,
		}
		_, err = s.RecoverCancel(context.Background(), "space-1", string(pending.ID))
		require.NoError(t, err)
		require.Equal(t, 1, a.getByExchangeCalls, "有 ExchangeOrderID 时 RecoverCancel 必须走 GetOrderByExchangeID")
		require.Zero(t, a.getByClientCalls, "有 ExchangeOrderID 时不得退回按伪 ClientOrderID 查单")
		require.Equal(t, "1752588852617379840", a.lastGetExchangeID)
		require.Equal(t, "1752588852617379840", a.lastCancelReq.ExchangeOrderID)
	})

	t.Run("falls-back-to-client-order-id-when-exchange-id-empty", func(t *testing.T) {
		s, db, a := newTestService(t)
		s.Syncer = &syncerStub{}
		spec := testSpec(s.now())
		pending, err := s.Place(context.Background(), "space-1", spec)
		require.NoError(t, err)
		_, err = s.Submit(context.Background(), "space-1", string(pending.ID))
		require.NoError(t, err)

		// 清空 ExchangeOrderID 并置为 CANCEL_UNKNOWN：RecoverCancel 回退按 ClientOrderID 查单。
		require.NoError(t, db.DBForTest().Exec(
			"UPDATE t_trade_orders SET c_exchange_order_id = '' WHERE c_order_id = ?",
			string(pending.ID),
		).Error)
		setStoredOrderState(t, db, string(pending.ID), orderdomain.CancelUnknown, s.now())
		a.getResult = exchange.Order{
			Market:          exchange.MarketTypeSwap,
			ExchangeOrderID: "discovered-ex-id",
			ClientOrderID:   spec.ClientOrderID,
			Status:          exchange.OrderStatusOpen,
		}
		_, err = s.RecoverCancel(context.Background(), "space-1", string(pending.ID))
		require.NoError(t, err)
		require.Zero(t, a.getByExchangeCalls)
		require.Equal(t, 1, a.getByClientCalls)
		require.Equal(t, spec.ClientOrderID, a.lastGetClientID)
		require.Equal(t, "discovered-ex-id", a.lastCancelReq.ExchangeOrderID, "查单补回的 ExchangeOrderID 透传给补发撤单")
	})
}
