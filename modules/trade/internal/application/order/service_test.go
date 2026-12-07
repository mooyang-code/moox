package order

import (
	"context"
	"errors"
	"fmt"
	"github.com/mooyang-code/moox/modules/trade/internal/execution/adaptertest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type adapterSourceStub struct{ adapter *adapterStub }

func (s adapterSourceStub) Adapter(string) (execution.ExecutionAdapter, error) {
	return s.adapter, nil
}

type adapterStub struct {
	adaptertest.Stub
	placeResult        exchange.Order
	placeErr           error
	cancelErr          error
	placeCalls         int
	cancelCalls        int
	getResult          exchange.Order
	getErr             error
	getCalls           int
	getByExchangeCalls int
	getByClientCalls   int
	lastGetExchangeID  string
	lastGetClientID    string
	lastCancelReq      exchange.CancelOrderRequest
	fills              []exchange.Fill
	fillsErr           error
	placeHook          func()
	cancelHook         func()
	placed             exchange.OrderRequest
}

func (a *adapterStub) Exchange() exchange.Exchange { return exchange.ExchangeBinance }
func (a *adapterStub) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	return nil, nil
}
func (a *adapterStub) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	return exchange.AccountSnapshot{}, nil
}
func (a *adapterStub) ListPositionSnapshots(context.Context) ([]exchange.Position, error) {
	return nil, nil
}
func (a *adapterStub) ListOpenOrders(context.Context) ([]exchange.Order, error) {
	return nil, nil
}

func (a *adapterStub) ListRecentFills(
	context.Context,
	exchange.SymbolKey,
	string,
) ([]exchange.Fill, string, error) {
	return a.fills, "", a.fillsErr
}
func (a *adapterStub) GetOrder(_ context.Context, _ exchange.SymbolKey, clientOrderID string) (exchange.Order, error) {
	a.getCalls++
	a.getByClientCalls++
	a.lastGetClientID = clientOrderID
	return a.getResult, a.getErr
}
func (a *adapterStub) GetOrderByExchangeID(_ context.Context, _ exchange.SymbolKey, exchangeOrderID string) (exchange.Order, error) {
	a.getCalls++
	a.getByExchangeCalls++
	a.lastGetExchangeID = exchangeOrderID
	return a.getResult, a.getErr
}
func (a *adapterStub) PlaceOrder(_ context.Context, request exchange.OrderRequest) (exchange.Order, error) {
	a.placeCalls++
	a.placed = request
	if a.placeHook != nil {
		a.placeHook()
	}
	return a.placeResult, a.placeErr
}
func (a *adapterStub) CancelOrder(_ context.Context, req exchange.CancelOrderRequest) (exchange.Order, error) {
	a.cancelCalls++
	a.lastCancelReq = req
	if a.cancelHook != nil {
		a.cancelHook()
	}
	return exchange.Order{}, a.cancelErr
}

func TestCancelResponseErrorPreservesPrivateTerminal(t *testing.T) {
	for _, kind := range []exchange.ErrorKind{exchange.ErrorRejected, exchange.ErrorTransportUnknown} {
		t.Run(string(kind), func(t *testing.T) {
			s, db, adapter := newTestService(t)
			s.Syncer = &syncerStub{}
			pending, err := s.Place(context.Background(), "space-1", testSpec(time.Unix(1_700_000_000, 0)))
			require.NoError(t, err)
			_, err = s.Submit(context.Background(), "space-1", string(pending.ID))
			require.NoError(t, err)
			adapter.cancelErr = &exchange.Error{Kind: kind}
			adapter.cancelHook = func() {
				record, err := db.GetOrder(context.Background(), "space-1", string(pending.ID))
				require.NoError(t, err)
				version := record.Version
				record.State = "FILLED"
				record.Version++
				require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error { return tx.UpdateOrder(record, version) }))
			}
			got, err := s.Cancel(context.Background(), "space-1", string(pending.ID))
			require.NoError(t, err)
			require.Equal(t, orderdomain.Filled, got.State)
		})
	}
}
func TestCancelErrorCASPreservesConcurrentState(t *testing.T) {
	for _, recoverCancel := range []bool{false, true} {
		for _, state := range []string{"FILLED", "CANCELING"} {
			t.Run(fmt.Sprintf("recover=%t/%s", recoverCancel, state), func(t *testing.T) {
				s, db, adapter := newTestService(t)
				s.Syncer = &syncerStub{}
				ctx := context.Background()
				pending, err := s.Place(ctx, "space-1", testSpec(s.now()))
				require.NoError(t, err)
				_, err = s.Submit(ctx, "space-1", string(pending.ID))
				require.NoError(t, err)
				if recoverCancel {
					_, err = s.Cancel(ctx, "space-1", string(pending.ID))
					require.NoError(t, err)
				}
				armed := false
				fired := false
				require.NoError(t, db.DBForTest().Callback().Query().After("gorm:query").Register("test:cancel_race", func(query *gorm.DB) {
					if !armed || fired || query.Statement.Table != "t_trade_orders" {
						return
					}
					fired = true
					// Advance persisted state after the recovery read, before its CAS.
					require.NoError(t, db.DBForTest().Exec("UPDATE t_trade_orders SET c_state = ?, c_version = c_version + 1 WHERE c_order_id = ?", state, string(pending.ID)).Error)
				}))
				adapter.cancelErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
				if recoverCancel {
					adapter.cancelErr = &exchange.Error{Kind: exchange.ErrorRejected}
				}
				adapter.cancelHook = func() { armed = true }
				var got orderdomain.Order
				if recoverCancel {
					got, err = s.RecoverCancel(ctx, "space-1", string(pending.ID))
				} else {
					got, err = s.Cancel(ctx, "space-1", string(pending.ID))
				}
				require.True(t, fired)
				if state == "FILLED" {
					require.NoError(t, err)
					require.Equal(t, orderdomain.Filled, got.State)
				} else {
					require.ErrorIs(t, err, store.ErrConflict)
				}
			})
		}
	}
}

func TestRecoverCancelUncertainErrorReloadsPrivateTerminal(t *testing.T) {
	s, db, adapter := newTestService(t)
	s.Syncer = &syncerStub{}
	ctx := context.Background()
	pending, err := s.Place(ctx, "space-1", testSpec(s.now()))
	require.NoError(t, err)
	_, err = s.Submit(ctx, "space-1", string(pending.ID))
	require.NoError(t, err)
	adapter.cancelErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	_, err = s.Cancel(ctx, "space-1", string(pending.ID))
	require.Error(t, err)
	adapter.cancelHook = func() {
		require.NoError(t, db.DBForTest().Exec("UPDATE t_trade_orders SET c_state = 'FILLED', c_version = c_version + 1 WHERE c_order_id = ?", string(pending.ID)).Error)
	}
	got, err := s.RecoverCancel(ctx, "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Filled, got.State)
}

func (a *adapterStub) SetLeverage(context.Context, exchange.SymbolKey, shared.Decimal) error {
	return nil
}
func (a *adapterStub) SetMarginMode(context.Context, exchange.SymbolKey, exchange.MarginMode) error {
	return nil
}
func (a *adapterStub) Subscribe(_ context.Context, handler execution.AccountEventHandler) error {
	handler.OnSubscribed()
	return nil
}

type syncerStub struct {
	calls int
	err   error
}

func (s *syncerStub) SyncAccount(context.Context, string) error {
	s.calls++
	return s.err
}

func TestServicePlacePersistsBeforeSubmissionAndIsIdempotent(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	now := time.Unix(1_700_000_000, 0)
	spec := testSpec(now)

	got, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, "PENDING", string(got.State))
	require.Equal(t, 0, adapter.placeCalls)

	record, err := tradeStore.GetOrder(context.Background(), "space-1", "order-1")
	require.NoError(t, err)
	require.Nil(t, record.LimitPrice)
	require.Equal(t, "101", record.ReservedQuantity)
	require.Equal(t, "101", record.RemainingReservedQuantity)
	require.Empty(t, record.ExchangeOrderID)

	got, err = service.Submit(context.Background(), "space-1", "order-1")
	require.NoError(t, err)
	require.Equal(t, "OPEN", string(got.State))
	require.Equal(t, 1, adapter.placeCalls)
	record, err = tradeStore.GetOrder(context.Background(), "space-1", "order-1")
	require.NoError(t, err)
	require.Equal(t, "exchange-order-1", record.ExchangeOrderID)

	service.Validator.Now = func() time.Time {
		return time.Unix(1_700_000_100, 0)
	}
	replayed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, got.ID, replayed.ID)
	require.Equal(t, 1, adapter.placeCalls)

	conflict := spec
	conflict.Quantity = shared.MustDecimal("2")
	_, err = service.Place(context.Background(), "space-1", conflict)
	require.ErrorIs(t, err, ErrIdempotencyConflict)
}

func TestSubmitPendingSubmitsOnce(t *testing.T) {
	service, _, adapter := newTestService(t)
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)

	submitted, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, submitted.State)
	require.Equal(t, 1, adapter.placeCalls)

	replayed, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, submitted.State, replayed.State)
	require.Equal(t, 1, adapter.placeCalls)
}

func TestSubmitTargetRejectsExternalFactBeforeExchangeCall(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	spec := testSpec(service.now())
	setTestOwner(&spec, orderdomain.OwnerTarget)
	pending, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.CreateOrder(store.OrderRecord{
			SpaceID: "space-1", OrderID: "external-order",
			TradingAccountID: "account-1", ClientOrderID: "external-client",
			ExchangeOrderID: "external-exchange-order",
			ExchangeSymbol:  "BTC-USDT", OrderType: "MARKET", Side: "BUY",
			Quantity: "1", ReferencePrice: "100",
			ReferencePriceAt: service.now().UnixMilli(),
			OwnerType:        "EXTERNAL", OwnerID: "external-exchange-order",
			LogicalAccountID: "logical-1", State: "OPEN", Version: 1,
		})
	}))

	got, err := service.Submit(
		context.Background(), "space-1", string(pending.ID),
	)

	require.ErrorIs(t, err, ErrExternalConflict)
	require.Equal(t, orderdomain.Pending, got.State)
	require.Zero(t, adapter.placeCalls)
}

func TestSubmitTargetRechecksAccountReadinessBeforeExchangeCall(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	spec := testSpec(service.now())
	setTestOwner(&spec, orderdomain.OwnerTarget)
	pending, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpdateTradingAccountReadiness(
			"space-1", "account-1", false,
			service.now().UnixMilli(), "private facts awaiting sync",
		)
	}))

	got, err := service.Submit(
		context.Background(), "space-1", string(pending.ID),
	)

	require.ErrorIs(t, err, ErrAccountNotReady)
	require.Equal(t, orderdomain.Pending, got.State)
	require.Zero(t, adapter.placeCalls)
}

func TestSubmitTargetRejectsManualControlBeforeExchangeCall(t *testing.T) {
	s, db, adapter := newTestService(t)
	spec := testSpec(s.now())
	setTestOwner(&spec, orderdomain.OwnerTarget)
	pending, err := s.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.NoError(t, db.DBForTest().Exec("UPDATE t_logical_accounts SET c_control_mode = 'MANUAL'").Error)
	_, err = s.Submit(context.Background(), "space-1", string(pending.ID))
	require.Error(t, err)
	require.Zero(t, adapter.placeCalls)
}

func TestSubmitSubmittingQueriesExchangeBeforeRetry(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)
	setStoredOrderState(t, tradeStore, string(pending.ID), orderdomain.Submitting, service.now())
	adapter.getResult = exchange.Order{Market: exchange.MarketTypeSwap, ExchangeOrderID: "found-1", Status: exchange.OrderStatusOpen}

	got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, got.State)
	require.Equal(t, 1, adapter.getCalls)
	require.Zero(t, adapter.placeCalls)
}

func TestSubmitUnknownQueriesExchangeBeforeRetry(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)
	setStoredOrderState(t, tradeStore, string(pending.ID), orderdomain.SubmitUnknown, service.now())
	adapter.getResult = exchange.Order{Market: exchange.MarketTypeSwap, ExchangeOrderID: "found-1", Status: exchange.OrderStatusOpen}

	got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, got.State)
	require.Equal(t, 1, adapter.getCalls)
	require.Zero(t, adapter.placeCalls)
}

// liveQuoteAdapter 给测试适配器配一个随测试时钟走的实时报价，供“确认不存在后重试”取新鲜报价。
type liveQuoteAdapter struct {
	*adapterStub
	now   func() time.Time
	price string
}

func (a *liveQuoteAdapter) GetQuote(context.Context, exchange.SymbolKey) (execution.MarketQuote, error) {
	price := shared.MustDecimal(a.price)
	return execution.MarketQuote{Bid: price, Ask: price, Last: price, SourceTime: a.now()}, nil
}

func useLiveQuote(service *Service, adapter *adapterStub, price string) *liveQuoteAdapter {
	live := &liveQuoteAdapter{adapterStub: adapter, now: func() time.Time { return service.now() }, price: price}
	service.Adapters = errorBoundarySource{adapter: live}
	return live
}

func TestSubmitUnknownResetsToPendingOnlyAfterConfirmedAbsentAndWindowExpired(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	useLiveQuote(service, adapter, "100")
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)
	setStoredOrderState(t, tradeStore, string(pending.ID), orderdomain.SubmitUnknown, service.now())
	adapter.getErr = &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
	service.UnknownLookupWindow = time.Minute

	withinWindow, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.SubmitUnknown, withinWindow.State)
	require.Zero(t, adapter.placeCalls)

	service.Now = func() time.Time { return time.Unix(1_700_000_061, 0) }
	service.Validator.Now = service.Now
	expired, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Pending, expired.State)
	require.Zero(t, adapter.placeCalls)

	retried, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, retried.State)
	require.Equal(t, 1, adapter.placeCalls)
	require.Equal(t, "client-1", adapter.placed.ClientOrderID)
}

func TestSubmitOpenPartialOrTerminalReturnsStoredOrder(t *testing.T) {
	for _, state := range []orderdomain.State{
		orderdomain.Open,
		orderdomain.PartiallyFilled,
		orderdomain.Filled,
		orderdomain.Canceled,
		orderdomain.PartiallyCanceled,
		orderdomain.Expired,
	} {
		t.Run(string(state), func(t *testing.T) {
			service, tradeStore, adapter := newTestService(t)
			pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
			require.NoError(t, err)
			setStoredOrderState(t, tradeStore, string(pending.ID), state, service.now())

			got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
			require.NoError(t, err)
			require.Equal(t, state, got.State)
			require.Zero(t, adapter.placeCalls)
			require.Zero(t, adapter.getCalls)
		})
	}
}

func TestSubmitRejectedReturnsStableRejection(t *testing.T) {
	service, _, adapter := newTestService(t)
	adapter.placeErr = &exchange.Error{Kind: exchange.ErrorRejected, Err: errors.New("stable reason")}
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)
	_, err = service.Submit(context.Background(), "space-1", string(pending.ID))
	require.EqualError(t, err, "REJECTED: stable reason")

	got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.EqualError(t, err, "交易所返回：stable reason")
	require.Equal(t, orderdomain.Rejected, got.State)
	require.Equal(t, 1, adapter.placeCalls)
}

func TestSubmitSameClientFieldsIgnoresServerReferencePriceAndTime(t *testing.T) {
	service, _, _ := newTestService(t)
	spec := testSpec(service.now())
	first, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)

	spec.ReferencePrice = shared.MustDecimal("101")
	spec.ReferencePriceAt = service.now().Add(500 * time.Millisecond)
	replayed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, first.ID, replayed.ID)
}

func TestSubmitSameClientIDWithDifferentClientFieldsConflicts(t *testing.T) {
	service, _, _ := newTestService(t)
	spec := testSpec(service.now())
	_, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)

	spec.Side = exchange.SideSell
	_, err = service.Place(context.Background(), "space-1", spec)
	require.ErrorIs(t, err, ErrIdempotencyConflict)
}

func TestPlaceGeneratesAndPersistsClientOrderIDOnce(t *testing.T) {
	service, _, adapter := newTestService(t)
	spec := testSpec(service.now())
	spec.ClientOrderID = ""

	placed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Len(t, placed.Spec.ClientOrderID, 20)
	require.Regexp(t, `^[a-z0-9]+$`, placed.Spec.ClientOrderID)

	submitted, err := service.Submit(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, placed.Spec.ClientOrderID, submitted.Spec.ClientOrderID)
	require.Equal(t, 1, adapter.placeCalls)
}

func TestOrderServiceDerivesReducePositionOnlyForSwapReduction(t *testing.T) {
	service, _, _ := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	service.Validator.Positions = positionSourceStub{
		position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")},
	}
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideSell

	placed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.True(t, placed.Spec.ReducePositionOnly)
}

func TestOrderServiceLeavesReducePositionOnlyFalseForSwapIncrease(t *testing.T) {
	service, _, _ := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	service.Validator.Positions = positionSourceStub{
		position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")},
	}
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideBuy
	spec.ReducePositionOnly = true

	placed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.False(t, placed.Spec.ReducePositionOnly)
}

func TestOrderServiceRejectsManualOrderThatWouldCrossZero(t *testing.T) {
	service, _, _ := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	service.Validator.Positions = positionSourceStub{
		position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")},
	}
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideSell
	spec.Quantity = shared.MustDecimal("3")
	setTestOwner(&spec, orderdomain.OwnerOperator)

	_, err := service.Place(context.Background(), "space-1", spec)
	require.ErrorIs(t, err, ErrCrossZero)
}

func TestOrderServiceRejectsTargetOrderThatWouldCrossZero(t *testing.T) {
	service, _, _ := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	service.Validator.Positions = positionSourceStub{
		position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")},
	}
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideSell
	spec.Quantity = shared.MustDecimal("3")
	setTestOwner(&spec, orderdomain.OwnerTarget)

	_, err := service.Place(context.Background(), "space-1", spec)
	require.ErrorIs(t, err, ErrCrossZero)
}

func TestOrderServiceOperatorFlattenCannotCrossZero(t *testing.T) {
	service, _, _ := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	service.Validator.Positions = positionSourceStub{
		position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")},
	}
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideSell
	spec.Quantity = shared.MustDecimal("3")
	setTestOwner(&spec, orderdomain.OwnerOperator)

	_, err := service.Place(context.Background(), "space-1", spec)
	require.ErrorIs(t, err, ErrCrossZero)
}

func TestSubmitRejectsPositionChangeThatWouldCrossZero(t *testing.T) {
	for _, owner := range []orderdomain.OwnerType{
		orderdomain.OwnerTarget,
		orderdomain.OwnerOperator,
	} {
		t.Run(string(owner), func(t *testing.T) {
			service, tradeStore, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
			positions := &positionSourceStub{}
			service.Validator.Positions = positions
			spec := testSpec(service.now())
			spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
			spec.Side = exchange.SideBuy
			setTestOwner(&spec, owner)
			pending, err := service.Place(context.Background(), "space-1", spec)
			require.NoError(t, err)
			require.False(t, pending.Spec.ReducePositionOnly)

			positions.position.SignedQuantity = shared.MustDecimal("-0.5")
			rejected, err := service.Submit(
				context.Background(),
				"space-1",
				string(pending.ID),
			)

			require.ErrorIs(t, err, ErrCrossZero)
			require.Equal(t, orderdomain.Rejected, rejected.State)
			require.Zero(t, adapter.placeCalls)
			stored, getErr := tradeStore.GetOrder(
				context.Background(),
				"space-1",
				string(pending.ID),
			)
			require.NoError(t, getErr)
			require.Equal(t, "REJECTED", stored.State)
			require.False(t, stored.ReduceOnly)
		})
	}
}

func TestSubmitPersistsFreshReducePositionOnlyBeforeSending(t *testing.T) {
	service, tradeStore, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	positions := &positionSourceStub{}
	service.Validator.Positions = positions
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideBuy
	setTestOwner(&spec, orderdomain.OwnerOperator)
	pending, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.False(t, pending.Spec.ReducePositionOnly)

	positions.position.SignedQuantity = shared.MustDecimal("-2")
	submitted, err := service.Submit(
		context.Background(),
		"space-1",
		string(pending.ID),
	)

	require.NoError(t, err)
	require.True(t, adapter.placed.ReduceOnly)
	require.True(t, submitted.Spec.ReducePositionOnly)
	stored, err := tradeStore.GetOrder(
		context.Background(),
		"space-1",
		string(pending.ID),
	)
	require.NoError(t, err)
	require.True(t, stored.ReduceOnly)
}

func TestSubmitRejectsPreviouslyReducingOrderAfterPositionReverses(t *testing.T) {
	for _, owner := range []orderdomain.OwnerType{
		orderdomain.OwnerTarget,
		orderdomain.OwnerOperator,
	} {
		t.Run(string(owner), func(t *testing.T) {
			service, _, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
			positions := &positionSourceStub{
				position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("1")},
			}
			service.Validator.Positions = positions
			spec := testSpec(service.now())
			spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
			spec.Side = exchange.SideSell
			setTestOwner(&spec, owner)
			pending, err := service.Place(context.Background(), "space-1", spec)
			require.NoError(t, err)
			require.True(t, pending.Spec.ReducePositionOnly)

			positions.position.SignedQuantity = shared.MustDecimal("-1")
			rejected, err := service.Submit(
				context.Background(),
				"space-1",
				string(pending.ID),
			)

			require.ErrorIs(t, err, ErrReduceOnly)
			require.Equal(t, orderdomain.Rejected, rejected.State)
			require.Zero(t, adapter.placeCalls)
		})
	}
}

func TestSubmitRejectsOperatorCloseAfterPositionShrinksBelowOrder(t *testing.T) {
	service, _, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	positions := &positionSourceStub{
		position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")},
	}
	service.Validator.Positions = positions
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideSell
	spec.Quantity = shared.MustDecimal("2")
	setTestOwner(&spec, orderdomain.OwnerOperator)
	pending, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)

	positions.position.SignedQuantity = shared.MustDecimal("0.5")
	rejected, err := service.Submit(
		context.Background(), "space-1", string(pending.ID),
	)
	require.ErrorIs(t, err, ErrCrossZero)
	require.Equal(t, orderdomain.Rejected, rejected.State)
	require.Zero(t, adapter.placeCalls)
}

func TestConfirmedAbsentRetryRefreshesReducePositionOnly(t *testing.T) {
	service, tradeStore, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	positions := &positionSourceStub{}
	service.Validator.Positions = positions
	useLiveQuote(service, adapter, "100")
	now := time.Unix(1_700_000_000, 0)
	service.Now = func() time.Time { return now }
	service.Validator.Now = func() time.Time { return now }
	spec := testSpec(now)
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideBuy
	setTestOwner(&spec, orderdomain.OwnerOperator)
	pending, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)

	adapter.placeErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	unknown, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.Error(t, err)
	require.Equal(t, orderdomain.SubmitUnknown, unknown.State)
	require.False(t, adapter.placed.ReduceOnly)

	adapter.getErr = &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
	adapter.placeErr = nil
	now = now.Add(121 * time.Second)
	pending, err = service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Pending, pending.State)
	require.Equal(t, 1, adapter.placeCalls)

	positions.position.SignedQuantity = shared.MustDecimal("-2")
	submitted, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, 2, adapter.placeCalls)
	require.True(t, adapter.placed.ReduceOnly)
	require.True(t, submitted.Spec.ReducePositionOnly)
	require.Equal(t, pending.Spec.ClientOrderID, adapter.placed.ClientOrderID)
	stored, getErr := tradeStore.GetOrder(
		context.Background(),
		"space-1",
		string(pending.ID),
	)
	require.NoError(t, getErr)
	require.True(t, stored.ReduceOnly)
}

func TestOrderServiceNeverSetsReducePositionOnlyForSpot(t *testing.T) {
	service, _, _ := newTestServiceForMarket(t, exchange.MarketTypeSpot)
	spec := testSpec(service.now())
	spec.ReducePositionOnly = true

	placed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.False(t, placed.Spec.ReducePositionOnly)
}

func TestSubmitNonOpenSuccessSyncsWithoutSettlingAggregateResponse(t *testing.T) {
	service, _, adapter := newTestService(t)
	syncer := &syncerStub{}
	service.Syncer = syncer
	adapter.placeResult = exchange.Order{Market: exchange.MarketTypeSwap,
		ExchangeOrderID: "exchange-order-1",
		Status:          exchange.OrderStatusFilled,
		FilledQuantity:  shared.MustDecimal("1"),
		AveragePrice:    shared.MustDecimal("100"),
		UpdatedAt:       service.now(),
	}
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)

	got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, 1, syncer.calls)
	require.Equal(t, orderdomain.Open, got.State)
	require.True(t, got.FilledQuantity.IsZero())
}

// OKX 回执的时间是本地收到时间，晚于订单事件的 uTime：回执只写交易所单号，不写交易所更新时间，
// 否则同步按“记录时间更新就丢弃”防回退时会丢掉随后更早 uTime 的 IOC 撤销。
func TestSubmitAcknowledgementDoesNotStampExchangeUpdatedAt(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	localReceipt := service.now().Add(5 * time.Second)
	adapter.placeResult = exchange.Order{Market: exchange.MarketTypeSpot,
		ExchangeOrderID: "exchange-order-1", Status: exchange.OrderStatusOpen,
		CreatedAt: localReceipt, UpdatedAt: localReceipt,
	}
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)

	got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, got.State)
	record, err := tradeStore.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "exchange-order-1", record.ExchangeOrderID)
	require.Zero(t, record.ExchangeUpdatedAt)
}

func TestServiceDiscardPendingReleasesReservationWithoutExchangeCall(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	now := time.Unix(1_700_000_000, 0)
	_, err := service.Place(context.Background(), "space-1", testSpec(now))
	require.NoError(t, err)

	discarded, err := service.DiscardPending(
		context.Background(),
		"space-1",
		"order-1",
	)

	require.NoError(t, err)
	require.Equal(t, orderdomain.Canceled, discarded.State)
	require.Zero(t, adapter.placeCalls)
	require.Zero(t, adapter.cancelCalls)
	record, err := tradeStore.GetOrder(context.Background(), "space-1", "order-1")
	require.NoError(t, err)
	require.Equal(t, "CANCELED", record.State)
	require.Equal(t, "0", record.RemainingReservedQuantity)
}

func TestServicePlaceUncertainResultRetainsReservation(t *testing.T) {
	for _, kind := range []exchange.ErrorKind{
		exchange.ErrorTransportUnknown,
	} {
		t.Run(string(kind), func(t *testing.T) {
			service, tradeStore, adapter := newTestService(t)
			adapter.placeErr = &exchange.Error{Kind: kind}

			pending, err := service.Place(
				context.Background(),
				"space-1",
				testSpec(time.Unix(1_700_000_000, 0)),
			)
			require.NoError(t, err)
			got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
			require.Error(t, err)
			require.Equal(t, "SUBMIT_UNKNOWN", string(got.State))

			record, getErr := tradeStore.GetOrder(context.Background(), "space-1", "order-1")
			require.NoError(t, getErr)
			require.Equal(t, "SUBMIT_UNKNOWN", record.State)
			require.Equal(t, "101", record.RemainingReservedQuantity)
		})
	}
}

func TestServiceSubmitRevalidatesReadinessAndReferencePrice(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	pending, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	service.Validator.Accounts = accountEligibilityFunc(func(
		context.Context,
		string,
	) (store.TradingAccountRecord, error) {
		return store.TradingAccountRecord{}, tradingaccount.ErrAccountNotExecutable
	})
	_, err = service.Submit(context.Background(), "space-1", string(pending.ID))
	require.ErrorIs(t, err, tradingaccount.ErrAccountNotExecutable)
	require.Equal(t, 0, adapter.placeCalls)
	stored, err := tradeStore.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "PENDING", stored.State)

	service, tradeStore, adapter = newTestService(t)
	pending, err = service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	service.Validator.Now = func() time.Time {
		return time.Unix(1_700_000_002, 0)
	}
	_, err = service.Submit(context.Background(), "space-1", string(pending.ID))
	require.ErrorIs(t, err, orderdomain.ErrReferencePriceStale)
	require.Equal(t, 0, adapter.placeCalls)
	stored, err = tradeStore.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "PENDING", stored.State)
	require.Equal(t, stored.ReservedQuantity, stored.RemainingReservedQuantity)
	require.Zero(t, stored.FinishedAt)
}

func TestServiceResolveUnknownFindsOrderOrReturnsPendingAfterWindow(t *testing.T) {
	service, _, adapter := newTestService(t)
	adapter.placeErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	pending, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	unknown, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.Error(t, err)
	require.Equal(t, "SUBMIT_UNKNOWN", string(unknown.State))

	adapter.getErr = nil
	adapter.getResult = exchange.Order{Market: exchange.MarketTypeSwap, ExchangeOrderID: "recovered-order"}
	resolved, err := service.ResolveUnknown(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "OPEN", string(resolved.State))
	require.Equal(t, "recovered-order", resolved.ExchangeOrderID)

	service, _, adapter = newTestService(t)
	adapter.placeErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	pending, err = service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	_, err = service.Submit(context.Background(), "space-1", string(pending.ID))
	require.Error(t, err)
	stored, err := service.Store.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, int64(1_700_000_000_000), stored.SubmittedAt)
	adapter.getErr = &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
	service.UnknownLookupWindow = time.Minute

	adapter.fills = []exchange.Fill{
		{Market: exchange.MarketTypeSwap, ClientOrderID: "client-1", ExchangeOrderID: "exchange-a"},
		{Market: exchange.MarketTypeSwap, ClientOrderID: "client-1", ExchangeOrderID: "exchange-b"},
	}
	resolved, err = service.ResolveUnknown(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "SUBMIT_UNKNOWN", string(resolved.State))
	adapter.fills = nil
	service.Now = func() time.Time { return time.Unix(1_700_000_061, 0) }
	resolved, err = service.ResolveUnknown(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "PENDING", string(resolved.State))
}

func TestServiceResolveUnknownFoundSynchronizesAuthoritativeState(t *testing.T) {
	service, _, adapter := newTestService(t)
	syncer := &syncerStub{}
	service.Syncer = syncer
	adapter.placeErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	pending, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	_, err = service.Submit(context.Background(), "space-1", string(pending.ID))
	require.Error(t, err)

	adapter.getErr = nil
	adapter.getResult = exchange.Order{Market: exchange.MarketTypeSwap,
		ExchangeOrderID: "recovered-order",
		Status:          exchange.OrderStatusFilled,
		FilledQuantity:  shared.MustDecimal("1"),
		UpdatedAt:       service.now(),
	}
	resolved, err := service.ResolveUnknown(
		context.Background(),
		"space-1",
		string(pending.ID),
	)

	require.NoError(t, err)
	require.Equal(t, 1, syncer.calls)
	require.Equal(t, orderdomain.Open, resolved.State)
	require.Equal(t, "recovered-order", resolved.ExchangeOrderID)
}

func TestServiceSubmitUnknownFoundSynchronizesAuthoritativeState(t *testing.T) {
	service, _, adapter := newTestService(t)
	adapter.placeErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	pending, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	_, err = service.Submit(context.Background(), "space-1", string(pending.ID))
	require.Error(t, err)

	syncer := &syncerStub{}
	service.Syncer = syncer
	adapter.getErr = nil
	adapter.getResult = exchange.Order{Market: exchange.MarketTypeSwap,
		ExchangeOrderID: "recovered-order",
		Status:          exchange.OrderStatusFilled,
		FilledQuantity:  shared.MustDecimal("1"),
		UpdatedAt:       service.now(),
	}
	resolved, err := service.Submit(
		context.Background(),
		"space-1",
		string(pending.ID),
	)

	require.NoError(t, err)
	require.Equal(t, 1, syncer.calls)
	require.Equal(t, orderdomain.Open, resolved.State)
	require.Equal(t, "recovered-order", resolved.ExchangeOrderID)
}

func TestServiceSubmitAcceptsFillThatRacesWithAcknowledgement(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	pending, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	adapter.placeHook = func() {
		record, hookErr := tradeStore.GetOrder(
			context.Background(),
			"space-1",
			string(pending.ID),
		)
		require.NoError(t, hookErr)
		expected := record.Version
		record.ExchangeOrderID = "exchange-order-1"
		record.FilledQuantity = record.Quantity
		record.AveragePrice = "100"
		record.RemainingReservedQuantity = "0"
		record.State = "FILLED"
		record.Version++
		require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
			return tx.UpdateOrder(record, expected)
		}))
	}

	got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "FILLED", string(got.State))
	require.Equal(t, "exchange-order-1", got.ExchangeOrderID)
}

func TestServiceResolveUnknownRecoversSubmittingAfterCrash(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	pending, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	record, err := tradeStore.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	expected := record.Version
	record.State = "SUBMITTING"
	record.SubmittedAt = 1_700_000_000_000
	record.Version++
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}))
	adapter.getErr = &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
	service.UnknownLookupWindow = time.Minute

	got, err := service.ResolveUnknown(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "SUBMIT_UNKNOWN", string(got.State))
}

func TestSubmitErrorPreservesPrivateExecutionState(t *testing.T) {
	for _, state := range []string{"OPEN", "FILLED", "CANCELED", "REJECTED", "EXPIRED"} {
		for _, kind := range []exchange.ErrorKind{exchange.ErrorTransportUnknown, exchange.ErrorRejected, ""} {
			t.Run(state+"/"+string(kind), func(t *testing.T) {
				service, db, adapter := newTestService(t)
				pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
				require.NoError(t, err)
				if kind != "" {
					adapter.placeErr = &exchange.Error{Kind: kind, Err: errors.New("late HTTP failure")}
				}
				adapter.placeResult.ExchangeOrderID = "private-order"
				adapter.placeHook = func() {
					record, err := db.GetOrder(context.Background(), "space-1", string(pending.ID))
					require.NoError(t, err)
					expected := record.Version
					record.ExchangeOrderID = "private-order"
					record.State = state
					record.Version++
					if state == "FILLED" {
						record.FilledQuantity = record.Quantity
						record.AveragePrice = "100"
						record.RemainingReservedQuantity = "0"
					}
					require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error { return tx.UpdateOrder(record, expected) }))
				}
				got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
				require.NoError(t, err)
				require.Equal(t, state, string(got.State))
				require.Equal(t, "private-order", got.ExchangeOrderID)
				require.Equal(t, 1, adapter.placeCalls)
			})
		}
	}
}

func TestSubmitConflictingPrivateIdentityIsAccountScoped(t *testing.T) {
	s, db, adapter := newTestService(t)
	pending, err := s.Place(context.Background(), "space-1", testSpec(s.now()))
	require.NoError(t, err)
	adapter.placeHook = func() {
		record, err := db.GetOrder(context.Background(), "space-1", string(pending.ID))
		require.NoError(t, err)
		expected := record.Version
		record.ExchangeOrderID = "private-order"
		record.State = "FILLED"
		record.FilledQuantity = record.Quantity
		record.AveragePrice = "100"
		record.RemainingReservedQuantity = "0"
		record.Version++
		require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error { return tx.UpdateOrder(record, expected) }))
	}
	_, err = s.Submit(context.Background(), "space-1", string(pending.ID))
	var accountErr *AccountExecutionError
	require.ErrorAs(t, err, &accountErr)
	require.ErrorIs(t, err, orderdomain.ErrInvalidTransition)
	record, err := db.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, "FILLED", record.State)
	require.Equal(t, "private-order", record.ExchangeOrderID)
}

func TestServiceCancelWaitsForAccountSyncBeforeTerminalRelease(t *testing.T) {
	service, tradeStore, _ := newTestService(t)
	syncer := &syncerStub{}
	service.Syncer = syncer
	placed, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	placed, err = service.Submit(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)

	got, err := service.Cancel(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, "CANCELING", string(got.State))
	require.Equal(t, 1, syncer.calls)

	record, err := tradeStore.GetOrder(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, "CANCELING", record.State)
	require.Equal(t, "101", record.RemainingReservedQuantity)
}

// 一批撤单不带同步：撤单照常落 CANCELING，最后由调用方同步一次。
func TestServiceCancelWithoutSyncDefersAccountSync(t *testing.T) {
	service, _, _ := newTestService(t)
	syncer := &syncerStub{}
	service.Syncer = syncer
	placed, err := service.Place(context.Background(), "space-1", testSpec(time.Unix(1_700_000_000, 0)))
	require.NoError(t, err)
	placed, err = service.Submit(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	before := syncer.calls

	got, err := service.CancelWithoutSync(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, "CANCELING", string(got.State))
	require.Equal(t, before, syncer.calls, "撤单后不立刻同步")
	require.NoError(t, service.SyncAfterCancel(context.Background(), "account-1"))
	require.Equal(t, before+1, syncer.calls)
}

func TestServiceCancelRejectionRestoresOpenState(t *testing.T) {
	service, _, adapter := newTestService(t)
	service.Syncer = &syncerStub{}
	placed, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	placed, err = service.Submit(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	adapter.cancelErr = &exchange.Error{Kind: exchange.ErrorRejected}

	got, err := service.Cancel(context.Background(), "space-1", string(placed.ID))
	require.Error(t, err)
	require.Equal(t, "OPEN", string(got.State))
}

func TestServiceCancelRequiresAccountSyncBeforeDispatch(t *testing.T) {
	service, _, adapter := newTestService(t)
	placed, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	placed, err = service.Submit(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)

	_, err = service.Cancel(context.Background(), "space-1", string(placed.ID))
	require.ErrorIs(t, err, ErrServiceConfig)
	require.Equal(t, 0, adapter.cancelCalls)
}

func TestServiceRecoverCancelRetriesCancelingAndUnknown(t *testing.T) {
	service, _, adapter := newTestService(t)
	syncer := &syncerStub{err: errors.New("sync unavailable")}
	service.Syncer = syncer
	placed, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	placed, err = service.Submit(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)

	_, err = service.Cancel(context.Background(), "space-1", string(placed.ID))
	require.EqualError(t, err, "sync unavailable")
	syncer.err = nil
	recovered, err := service.RecoverCancel(
		context.Background(),
		"space-1",
		string(placed.ID),
	)
	require.NoError(t, err)
	require.Equal(t, orderdomain.Canceling, recovered.State)
	require.Equal(t, 2, adapter.cancelCalls)

	adapter.cancelErr = &exchange.Error{Kind: exchange.ErrorTransportUnknown}
	_, err = service.RecoverCancel(context.Background(), "space-1", string(placed.ID))
	require.Error(t, err)
	stored, getErr := service.Get(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, getErr)
	require.Equal(t, orderdomain.CancelUnknown, stored.State)

	adapter.cancelErr = nil
	_, err = service.RecoverCancel(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
}

func TestServiceRejectedSubmissionReleasesReservation(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	adapter.placeErr = &exchange.Error{Kind: exchange.ErrorRejected, Err: errors.New("bad order")}

	pending, err := service.Place(
		context.Background(),
		"space-1",
		testSpec(time.Unix(1_700_000_000, 0)),
	)
	require.NoError(t, err)
	got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.Error(t, err)
	require.Equal(t, "REJECTED", string(got.State))

	record, getErr := tradeStore.GetOrder(context.Background(), "space-1", "order-1")
	require.NoError(t, getErr)
	require.Equal(t, "0", record.RemainingReservedQuantity)
	require.Equal(t, int64(1_700_000_000_000), record.FinishedAt)
}

func TestServiceConcurrentPlaceCannotOverReserveSnapshot(t *testing.T) {
	service, _, _ := newTestService(t)
	service.Validator.MaxChildNotional = shared.MustDecimal("10000")
	var sequence atomic.Int64
	service.NewOrderID = func() string {
		return "order-" + fmt.Sprint(sequence.Add(1))
	}
	specs := []orderdomain.OrderSpec{
		testSpec(time.Unix(1_700_000_000, 0)),
		testSpec(time.Unix(1_700_000_000, 0)),
	}
	specs[0].ClientOrderID = "client-a"
	specs[1].ClientOrderID = "client-b"
	for i := range specs {
		specs[i].Quantity = shared.MustDecimal("6")
	}

	errs := make([]error, len(specs))
	var wait sync.WaitGroup
	for i := range specs {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			_, errs[index] = service.Place(context.Background(), "space-1", specs[index])
		}(i)
	}
	wait.Wait()

	successes := 0
	insufficient := 0
	for _, err := range errs {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrInsufficientFunds) {
			insufficient++
		} else {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	require.Equal(t, 1, successes)
	require.Equal(t, 1, insufficient)
}

func newTestService(t *testing.T) (*Service, *store.Store, *adapterStub) {
	return newTestServiceForMarket(t, exchange.MarketTypeSpot)
}

func newTestServiceForMarket(
	t *testing.T,
	market exchange.MarketType,
) (*Service, *store.Store, *adapterStub) {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })
	account := executableAccount(market)
	instrument := testInstrument(market)
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID, Name: account.Name,
			Exchange: account.Exchange, Markets: []string{account.Markets[0]},
			ExecutionMode:      account.ExecutionMode,
			Environment:        account.Environment,
			CredentialSecretID: account.CredentialSecretID,
			SettlementAsset:    account.SettlementAsset, Status: account.Status,
			Ready: true,
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: account.SpaceID, LogicalAccountID: "logical-1", Name: "logical",
			Environment:     account.Environment,
			SettlementAsset: account.SettlementAsset,
			PauseReason:     "configure",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: account.SpaceID, LogicalAccountID: "logical-1",
			TradingAccountID: account.TradingAccountID, Enabled: true,
		}); err != nil {
			return err
		}
		if err := tx.ResumeLogicalAccount(account.SpaceID, "logical-1"); err != nil {
			return err
		}
		// 目标订单（setTestOwner 的 owner-1）需要当前会话的有效目标。
		if _, _, err := tx.AcceptLogicalAccountTarget(store.LogicalAccountTargetRecord{
			SpaceID: account.SpaceID, LogicalAccountID: "logical-1", TargetID: "owner-1",
			InstanceID: "runner-1", SessionID: "session-1", SessionStartedAt: orderSessionStartedAt("session-1"), StrategyID: "strategy-1",
			BarEndTime: 1, ValidUntil: time.Now().Add(time.Hour).UnixMilli(),
			Status: "PENDING", AcceptedAt: 1,
			Targets: []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-" + exchange.InstrumentSuffix(instrument.MarketType), Quantity: "1"}},
		}); err != nil {
			return err
		}
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: string(instrument.Exchange), MarketType: string(instrument.MarketType),
			ExchangeSymbol: instrument.ExchangeSymbol, InstrumentID: "BTC-USDT-" + exchange.InstrumentSuffix(instrument.MarketType),
			BaseAsset: instrument.BaseAsset, QuoteAsset: instrument.QuoteAsset,
			SettlementAsset:      instrument.SettlementAsset,
			Linear:               instrument.Linear,
			ContractValue:        instrument.ContractValue.String(),
			ContractValueAsset:   instrument.ContractValueAsset,
			ExchangeQuantityStep: instrument.ExchangeQuantityStep.String(),
			MinExchangeQuantity:  instrument.MinExchangeQuantity.String(),
			PriceTick:            instrument.PriceTick.String(), MinNotional: instrument.MinNotional.String(),
			Status: instrument.Status,
		})
	}))
	adapter := &adapterStub{
		placeResult: exchange.Order{Market: exchange.MarketTypeSwap, ExchangeOrderID: "exchange-order-1"},
		getResult:   exchange.Order{Market: exchange.MarketTypeSwap, ExchangeOrderID: "exchange-order-1", Status: exchange.OrderStatusOpen},
	}
	service := &Service{
		Store: tradeStore,
		Validator: Validator{
			Accounts:         accountEligibilityStub{account: account},
			Instruments:      instrumentSourceStub{instrument: instrument},
			Positions:        positionSourceStub{},
			Now:              func() time.Time { return time.Unix(1_700_000_000, 0) },
			MaxReferenceAge:  time.Second,
			MaxChildNotional: shared.MustDecimal("1000"),
			FeeBufferRate:    shared.MustDecimal("0.01"),
		},
		Adapters:   adapterSourceStub{adapter: adapter},
		NewOrderID: func() string { return "order-1" },
		Now:        func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
	return service, tradeStore, adapter
}

func setStoredOrderState(
	t *testing.T,
	tradeStore *store.Store,
	orderID string,
	state orderdomain.State,
	submittedAt time.Time,
) {
	t.Helper()
	record, err := tradeStore.GetOrder(context.Background(), "space-1", orderID)
	require.NoError(t, err)
	expected := record.Version
	record.State = string(state)
	record.SubmittedAt = submittedAt.UnixMilli()
	record.Version++
	if state == orderdomain.Rejected {
		record.RejectReason = "stable reason"
	}
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}))
}

// 确认不存在后的市价单重试必须按新鲜报价重新校验限额：旧报价折算的名义金额在价格大幅上涨后不再成立。
func TestConfirmedAbsentMarketRetryRevalidatesLimitsWithFreshQuote(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	live := useLiveQuote(service, adapter, "100")
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)
	setStoredOrderState(t, tradeStore, string(pending.ID), orderdomain.SubmitUnknown, service.now())
	adapter.getErr = &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
	service.UnknownLookupWindow = time.Minute
	service.Now = func() time.Time { return time.Unix(1_700_000_061, 0) }
	service.Validator.Now = service.Now
	expired, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Pending, expired.State)

	// 下单量按旧报价刚好在限额内；报价涨到 10 倍后名义金额远超限额
	service.Validator.MaxChildNotional = pending.Spec.Quantity.Mul(pending.Spec.ReferencePrice).Mul(shared.MustDecimal("2"))
	live.price = "1000"
	_, err = service.Submit(context.Background(), "space-1", string(pending.ID))
	require.ErrorIs(t, err, ErrNotionalLimit)
	require.Zero(t, adapter.placeCalls, "超限的重试不能提交到交易所")
}

func expireUnknownOrder(t *testing.T, service *Service, tradeStore *store.Store, adapter *adapterStub) orderdomain.Order {
	t.Helper()
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)
	setStoredOrderState(t, tradeStore, string(pending.ID), orderdomain.SubmitUnknown, service.now())
	adapter.getErr = &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
	service.UnknownLookupWindow = time.Minute
	service.Now = func() time.Time { return time.Unix(1_700_000_061, 0) }
	service.Validator.Now = service.Now
	expired, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Pending, expired.State)
	return pending
}

// 重试按新鲜报价重算资金需求：余额只够旧报价时，报价上涨后不能提交；订单的参考价保持原值（订单身份不变）。
func TestConfirmedAbsentMarketRetryRechecksFundsWithFreshQuote(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	live := useLiveQuote(service, adapter, "100")
	pending := expireUnknownOrder(t, service, tradeStore, adapter)

	account := executableAccount(exchange.MarketTypeSpot)
	account.Snapshot.Balances[0].Available = "150"
	service.Validator.Accounts = accountEligibilityStub{account: account}
	live.price = "200"
	_, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.ErrorIs(t, err, ErrInsufficientFunds)
	require.Zero(t, adapter.placeCalls)
	stored, getErr := tradeStore.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, getErr)
	require.Equal(t, pending.Spec.ReferencePrice.String(), stored.ReferencePrice, "订单参考价不因重试而改变")
}

// 报价请求期间时钟推进：校验时间必须取报价返回之后，正常的新鲜报价不能被误判为过期。
func TestConfirmedAbsentMarketRetryAcceptsQuoteStampedDuringRequest(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	useLiveQuote(service, adapter, "100")
	pending := expireUnknownOrder(t, service, tradeStore, adapter)

	tick := time.Unix(1_700_000_061, 0)
	service.Now = func() time.Time {
		tick = tick.Add(time.Millisecond)
		return tick
	}
	submitted, err := service.Submit(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, submitted.State)
	require.Equal(t, 1, adapter.placeCalls)
}

// GetQuote 返回没有时间的报价，相当于行情已过期；需要新鲜报价的测试用 useLiveQuote。
func (*adapterStub) GetQuote(context.Context, exchange.SymbolKey) (execution.MarketQuote, error) {
	return execution.MarketQuote{}, nil
}

type symbolConfigStub struct {
	calls int
	err   error
}

func (s *symbolConfigStub) EnsureSymbolConfig(context.Context, string, exchange.SymbolKey, shared.Decimal) error {
	s.calls++
	return s.err
}

func TestSubmitRejectedSymbolConfigCountsAsExchangeRejection(t *testing.T) {
	service, tradeStore, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	service.Validator.Positions = positionSourceStub{position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")}}
	config := &symbolConfigStub{err: &exchange.Error{Kind: exchange.ErrorRejected, Err: errors.New("leverage too high")}}
	service.SymbolConfig = config
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideBuy
	placed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)

	got, err := service.Submit(context.Background(), "space-1", string(placed.ID))

	require.Error(t, err)
	require.Equal(t, orderdomain.Rejected, got.State)
	require.Equal(t, 1, config.calls)
	require.Zero(t, adapter.placeCalls)
	stored, err := tradeStore.GetOrder(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	require.NotZero(t, stored.SubmittedAt, "拒单规则按提交时间统计")
	require.Contains(t, stored.RejectReason, "leverage too high")
}

func TestSubmitSymbolConfigNetworkErrorKeepsPending(t *testing.T) {
	service, tradeStore, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	service.Validator.Positions = positionSourceStub{position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")}}
	service.SymbolConfig = &symbolConfigStub{err: errors.New("network down")}
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideBuy
	placed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)

	_, err = service.Submit(context.Background(), "space-1", string(placed.ID))

	require.Error(t, err)
	require.Zero(t, adapter.placeCalls)
	stored, err := tradeStore.GetOrder(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, "PENDING", stored.State)
}

// 限流、封禁、系统限流和本地拦截都确定未受理：回到待提交，不计拒单，预留保留。
func TestServiceSubmitNotAcceptedReturnsToPending(t *testing.T) {
	for _, kind := range []exchange.ErrorKind{
		exchange.ErrorRateLimited,
		exchange.ErrorOrderRateLimited,
		exchange.ErrorBanned,
		exchange.ErrorThrottled,
		exchange.ErrorNotSent,
	} {
		t.Run(string(kind), func(t *testing.T) {
			service, tradeStore, adapter := newTestService(t)
			adapter.placeErr = &exchange.Error{Kind: kind}
			pending, err := service.Place(context.Background(), "space-1", testSpec(time.Unix(1_700_000_000, 0)))
			require.NoError(t, err)
			got, err := service.Submit(context.Background(), "space-1", string(pending.ID))
			require.True(t, exchange.IsKind(err, kind), "%v", err)
			require.Equal(t, orderdomain.Pending, got.State)
			record, getErr := tradeStore.GetOrder(context.Background(), "space-1", "order-1")
			require.NoError(t, getErr)
			require.Equal(t, "PENDING", record.State)
			require.Zero(t, record.SubmittedAt)
			require.Empty(t, record.RejectReason)
			require.Equal(t, "101", record.RemainingReservedQuantity)
		})
	}
}

// 伪市价单的尝试次数写进订单表，读回来还在。
func TestPlacePersistsPseudoMarketAttempt(t *testing.T) {
	service, tradeStore, _ := newTestService(t)
	spec := testSpec(service.now())
	spec.Attempt = 2

	placed, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, 2, placed.Spec.Attempt)
	record, err := tradeStore.GetOrder(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, 2, record.Attempt)
}

func TestOrderRecordAndDomainOrderGuardZeroReferencePriceAt(t *testing.T) {
	spec := orderdomain.OrderSpec{
		ClientOrderSpec: orderdomain.ClientOrderSpec{
			TradingAccountID: "acc-1", ClientOrderID: "cli-zero", InstrumentID: "BTC-USDT-SWAP",
			Type: exchange.OrderTypeMarket, FillPolicy: exchange.FillPolicyUnspecified,
			Side: exchange.SideBuy, PositionSide: exchange.PositionSideNet, Quantity: shared.MustDecimal("1"),
		},
		ReferencePrice:   shared.MustDecimal("100"),
		ReferencePriceAt: time.Time{},
		Owner:            orderdomain.OrderOwner{Type: orderdomain.OwnerOperator, OwnerID: "op-1"},
	}
	agg := orderdomain.Order{
		ID:      "ord-zero",
		Spec:    spec,
		State:   orderdomain.Pending,
		Version: 1,
	}
	rec := orderRecord(Validation{
		Account:          store.TradingAccountRecord{SpaceID: "space-1", Exchange: "binance"},
		Instrument:       exchange.Instrument{MarketType: exchange.MarketTypeSwap, InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT"},
		ReservedAsset:    "USDT",
		ReservedQuantity: shared.MustDecimal("100"),
	}, agg)
	require.Zero(t, rec.ReferencePriceAt, "零值 ReferencePriceAt 不得写成 -62135596800000")

	roundTrip, err := domainOrder(rec)
	require.NoError(t, err)
	require.True(t, roundTrip.Spec.ReferencePriceAt.IsZero(), "ReferencePriceAt=0 不得还原成 1970-01-01")
}
