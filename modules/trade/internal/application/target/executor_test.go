package target

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type targetOrderServiceStub struct {
	capacities   map[string]shared.Decimal
	placeErrors  map[string]error
	submitErrors map[string]error
	store        *store.Store
	specs        []orderdomain.OrderSpec
	submitted    []string
	canceled     []string
	cancelErr    error
	discarded    []string
	resolved     []string
	afterPlace   func()
}

func (s *targetOrderServiceStub) Capacity(_ context.Context, _ string, spec orderdomain.OrderSpec) (shared.Decimal, error) {
	if capacity, ok := s.capacities[spec.TradingAccountID]; ok && capacity.Cmp(spec.Quantity) < 0 {
		return capacity, nil
	}
	return spec.Quantity, nil
}

func (s *targetOrderServiceStub) Place(
	_ context.Context,
	_ string,
	spec orderdomain.OrderSpec,
) (orderdomain.Order, error) {
	s.specs = append(s.specs, spec)
	if err := s.placeErrors[spec.TradingAccountID]; err != nil {
		return orderdomain.Order{}, err
	}
	if s.afterPlace != nil {
		s.afterPlace()
	}
	return orderdomain.Order{
		ID:   shared.OrderID("child-" + spec.TradingAccountID),
		Spec: spec, State: orderdomain.Pending,
	}, nil
}

func (s *targetOrderServiceStub) Submit(
	_ context.Context,
	_ string,
	orderID string,
) (orderdomain.Order, error) {
	s.submitted = append(s.submitted, orderID)
	if err := s.submitErrors[orderID]; err != nil {
		return orderdomain.Order{}, err
	}
	return orderdomain.Order{ID: shared.OrderID(orderID)}, nil
}

func (s *targetOrderServiceStub) SubmitBatch(
	ctx context.Context,
	spaceID string,
	orderIDs []string,
) ([]orderapp.BatchResult, error) {
	results := make([]orderapp.BatchResult, 0, len(orderIDs))
	for _, orderID := range orderIDs {
		order, err := s.Submit(ctx, spaceID, orderID)
		results = append(results, orderapp.BatchResult{OrderID: orderID, Order: order, Err: err})
	}
	return results, nil
}

func (s *targetOrderServiceStub) ResolveUnknownBatch(
	ctx context.Context,
	spaceID string,
	orderIDs []string,
) ([]orderapp.BatchResult, error) {
	results := make([]orderapp.BatchResult, 0, len(orderIDs))
	for _, orderID := range orderIDs {
		order, err := s.ResolveUnknown(ctx, spaceID, orderID)
		results = append(results, orderapp.BatchResult{OrderID: orderID, Order: order, Err: err})
	}
	return results, nil
}

func (s *targetOrderServiceStub) Cancel(
	_ context.Context,
	_ string,
	orderID string,
) (orderdomain.Order, error) {
	s.canceled = append(s.canceled, orderID)
	if s.cancelErr != nil {
		return orderdomain.Order{}, s.cancelErr
	}
	return orderdomain.Order{ID: shared.OrderID(orderID)}, nil
}

func (s *targetOrderServiceStub) DiscardPending(
	ctx context.Context,
	spaceID string,
	orderID string,
) (orderdomain.Order, error) {
	s.discarded = append(s.discarded, orderID)
	if s.store == nil {
		return orderdomain.Order{ID: shared.OrderID(orderID)}, nil
	}
	record, err := s.store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	expected := record.Version
	record.State = string(orderdomain.Canceled)
	record.RemainingReservedQuantity = "0"
	record.FinishedAt = time.Now().UnixMilli()
	record.Version++
	if err := s.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return orderdomain.Order{}, err
	}
	return orderdomain.Order{ID: shared.OrderID(orderID), State: orderdomain.Canceled}, nil
}

func (s *targetOrderServiceStub) ResolveUnknown(
	_ context.Context,
	_ string,
	orderID string,
) (orderdomain.Order, error) {
	s.resolved = append(s.resolved, orderID)
	return orderdomain.Order{ID: shared.OrderID(orderID)}, nil
}

// RecoverCancel 默认确认不出结果：不报错，但订单状态留在撤单结果未知——真实的订单服务就有这种路径
// （补发的撤单请求得到不确定响应、或者同步没把订单推进终态）。过期路径遇到这种挂单必须报错重试，
// 不能当作已经撤掉放行，否则限价 GTC 单会留在簿上没人管。能确认结果的用例换 recoveringOrders。
func (s *targetOrderServiceStub) RecoverCancel(context.Context, string, string) (orderdomain.Order, error) {
	return orderdomain.Order{}, nil
}

type targetPriceStub struct {
	price shared.Decimal
	err   error
}

func (s targetPriceStub) LatestPrice(context.Context, string, exchange.SymbolKey) (Quote, error) {
	return Quote{Price: s.price, UpdatedAt: time.UnixMilli(2_000)}, s.err
}

func TestLogicalAccountFullTargetConvergesAcrossBinanceAndOKX(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "1")
	fixture.position(t, "account-b", "BTC-USDT-SWAP", "2")
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "3",
	}})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusConverged, result.Status)
	require.Empty(t, fixture.orders.specs)
	target, err := fixture.store.GetLogicalAccountTarget(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Equal(t, StatusConverged, target.Status)
}

func TestManualAccountCannotExecutePersistedTarget(t *testing.T) {
	f := newTargetFixture(t, exchange.MarketTypeSwap)
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "1"}})
	require.NoError(t, f.store.DBForTest().Exec("UPDATE t_logical_accounts SET c_control_mode = 'MANUAL', c_pause_source = '', c_pause_reason = '', c_margin_reduce_state = ''").Error)
	_, err := f.executor().Converge(context.Background(), "space-1", "logical-1")
	require.Error(t, err)
	require.Empty(t, f.orders.specs)
}

func TestTargetExecutorDiscardsPendingChildWhenAutomationChangesBeforeSubmit(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.orders.submitErrors = map[string]error{
		"child-account-a": orderapp.ErrAutomationPaused,
	}
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "1",
	}})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusPaused, result.Status)
	require.Equal(t, "pause", result.Action)
	require.Equal(t, []string{"child-account-a"}, fixture.orders.discarded)
	account, err := fixture.store.GetLogicalAccount(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Equal(t, "PAUSED", account.AutomationState())
}

// 落单之后、提交之前组合的当前目标换成了别的实例的新会话（开始时刻更晚）：丢弃待提交单，返回 ErrTargetSession。
func TestTargetExecutorDiscardsPendingChildWhenSessionChangesAfterPlace(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.now = time.Now().UTC()
	now := fixture.now
	_, accepted, err := storetest.AcceptTarget(context.Background(), fixture.store, store.LogicalAccountTargetRecord{
		SpaceID: "space-1", LogicalAccountID: "logical-1", TargetID: "target-session-change",
		InstanceID: "instance-1", SessionID: "session-1", SessionStartedAt: sessionStartedAt("session-1"), StrategyID: "strategy-1",
		BarEndTime: now.UnixMilli(), ValidUntil: now.Add(time.Hour).UnixMilli(),
		AcceptedAt: now.UnixMilli(), Targets: []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "1"}}, Status: StatusPending,
	})
	require.NoError(t, err)
	require.True(t, accepted)
	fixture.orders.afterPlace = func() {
		// Converge 持有组合锁，这里只用事务里的写法。
		require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
			_, accepted, err := tx.AcceptLogicalAccountTarget(store.LogicalAccountTargetRecord{
				SpaceID: "space-1", LogicalAccountID: "logical-1", TargetID: "target-next-session",
				InstanceID: "instance-2", SessionID: "session-2", SessionStartedAt: sessionStartedAt("session-2"), StrategyID: "strategy-1",
				BarEndTime: now.UnixMilli(), ValidUntil: now.Add(time.Hour).UnixMilli(),
				AcceptedAt: now.UnixMilli(), Targets: []store.InstrumentQuantity{}, Status: StatusPending,
			})
			require.True(t, accepted)
			return err
		}))
	}
	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")
	require.ErrorIs(t, err, ErrTargetSession)
	require.Empty(t, result.Status)
	require.Equal(t, []string{"child-account-a"}, fixture.orders.discarded)
}

func TestTargetExecutorWaitsWithoutPausingWhenAccountTurnsNotReady(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.orders.submitErrors = map[string]error{
		"child-account-a": orderapp.ErrAccountNotReady,
	}
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "1",
	}})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusPaused, result.Status)
	require.Equal(t, []string{"child-account-a"}, fixture.orders.discarded)
	account, err := fixture.store.GetLogicalAccount(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Equal(t, "ACTIVE", account.AutomationState())
	target, err := fixture.store.GetLogicalAccountTarget(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Equal(t, StatusPending, target.Status)
}

func TestTargetExecutorClosesOpposingBeforeOpening(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "-1")
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "2",
	}})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	spec := fixture.orders.specs[0]
	require.Equal(t, "account-a", spec.TradingAccountID)
	require.Equal(t, exchange.SideBuy, spec.Side)
	require.Equal(t, "1", spec.Quantity.String())
	require.True(t, spec.ReducePositionOnly)
	require.Len(t, fixture.orders.submitted, 1)
}

func TestTargetExecutorReductionSelectsLargestPosition(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "3")
	fixture.position(t, "account-b", "BTC-USDT-SWAP", "1")
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "2",
	}})

	_, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 1)
	spec := fixture.orders.specs[0]
	require.Equal(t, "account-a", spec.TradingAccountID)
	require.Equal(t, exchange.SideSell, spec.Side)
	require.Equal(t, "2", spec.Quantity.String())
	require.True(t, spec.ReducePositionOnly)
}

func TestTargetExecutorIncreaseFallsThroughPriorityOnCapacity(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.orders.placeErrors = map[string]error{
		"account-a": orderapp.ErrInsufficientFunds,
	}
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "1",
	}})

	_, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 2)
	require.Equal(t, "account-a", fixture.orders.specs[0].TradingAccountID)
	require.Equal(t, "account-b", fixture.orders.specs[1].TradingAccountID)
	require.Equal(t, []string{"child-account-b"}, fixture.orders.submitted)
}

func TestTargetExecutorRoutesTotalQuantityToAvailableMember(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.orders.placeErrors = map[string]error{"account-a": orderapp.ErrInsufficientFunds}
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "1",
	}})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 2)
	require.Equal(t, "account-b", fixture.orders.specs[1].TradingAccountID)
	require.Equal(t, []string{"child-account-b"}, fixture.orders.submitted)
	target, err := fixture.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "1", target.Targets[0].Quantity)
}

func TestTargetExecutorKeepsExistingSameDirectionMemberPosition(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-b", "BTC-USDT-SWAP", "1")
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "1",
	}})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverged, result.Status)
	require.Empty(t, fixture.orders.specs)
	require.Empty(t, fixture.orders.submitted)
}

func TestTargetExecutorSplitsCapacityAfterConfirmedFill(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.orders.capacities = map[string]shared.Decimal{
		"account-a": shared.MustDecimal("1"), "account-b": shared.MustDecimal("1"),
	}
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "2"}})
	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "account-a", fixture.orders.specs[0].TradingAccountID)
	require.Equal(t, "1", fixture.orders.specs[0].Quantity.String())

	fixture.position(t, "account-a", "BTCUSDT", "1")
	fixture.orders.capacities["account-a"] = shared.Zero()
	result, err = fixture.executor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 2)
	require.Equal(t, "account-b", fixture.orders.specs[1].TradingAccountID)
	require.Equal(t, "1", fixture.orders.specs[1].Quantity.String())
	current, err := fixture.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "2", current.Targets[0].Quantity)
}

func TestTargetExecutorChildNotionalBelowStepCannotPlace(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "1"}})
	fixture.setOrderSettings(t, `{"order_mode":"MARKET","min_notional_spot":"0","min_notional_swap":"0","max_child_notional":"0.000001"}`)
	executor := fixture.executor()
	result, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusBlocked, result.Status)
	require.Empty(t, fixture.orders.specs)
}

func TestTargetExecutorChildCapBelowMinimumReductionCannotPlace(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "1")
	fixture.target(t, nil)
	instrument := fixture.instruments()[0]
	instrument.MinExchangeQuantity = "100"
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error { return tx.UpsertInstrument(instrument) }))
	fixture.setOrderSettings(t, `{"order_mode":"MARKET","min_notional_spot":"0","min_notional_swap":"0","max_child_notional":"5"}`)
	executor := fixture.executor()
	result, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusBlocked, result.Status)
	require.Empty(t, fixture.orders.specs)
}

func TestTargetExecutorAddsOnFundedMemberWithoutMovingExistingPosition(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-b", "BTC-USDT-SWAP", "1")
	fixture.orders.capacities = map[string]shared.Decimal{"account-a": shared.Zero(), "account-b": shared.MustDecimal("1")}
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "2"}})
	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "account-b", fixture.orders.specs[0].TradingAccountID)
	require.Equal(t, exchange.SideBuy, fixture.orders.specs[0].Side)
	require.Equal(t, "1", fixture.orders.specs[0].Quantity.String())
	require.False(t, fixture.orders.specs[0].ReducePositionOnly)
}

func TestTargetExecutorRetriesQuoteAgainstCurrentMemberPriorityWithoutRevaluation(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "2"}})
	executor := fixture.executor()
	quoteErr := errors.New("temporary quote outage")
	executor.Prices = targetPriceStub{err: quoteErr}
	_, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.ErrorIs(t, err, quoteErr)
	require.Empty(t, fixture.orders.specs)
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.PauseLogicalAccount("space-1", "logical-1", store.UserPause("change priority")); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-b", Enabled: true, Priority: 0,
		}); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))
	executor.Prices = targetPriceStub{price: shared.MustDecimal("200")}
	result, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "account-b", fixture.orders.specs[0].TradingAccountID)
	require.Equal(t, "2", fixture.orders.specs[0].Quantity.String())
	current, err := fixture.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "2", current.Targets[0].Quantity)
}

// 保持标的既不加仓也不减仓：已有持仓不动，目标视为已完成。
func TestTargetExecutorHoldTargetLeavesPositionUntouched(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "3")
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Hold: true}})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverged, result.Status)
	require.Empty(t, fixture.orders.specs, "保持标的不能产生任何订单")
}

// 对照：同样的持仓，目标里省略该标的会被平仓，所以保持必须显式标记。
func TestTargetExecutorOmittedTargetStillClosesPosition(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "3")
	fixture.target(t, nil)

	_, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, exchange.SideSell, fixture.orders.specs[0].Side)
}

// 收敛中途组合已被别处暂停时，执行器的暂停不覆盖已有原因，目标仍记下本次的原因。
func TestTargetExecutorPauseKeepsExistingPauseReason(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.target(t, nil)
	ctx := context.Background()
	logicalAccount, err := fixture.store.GetLogicalAccount(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "ACTIVE", logicalAccount.AutomationState())
	target, err := fixture.store.GetLogicalAccountTarget(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.PauseLogicalAccount("space-1", "logical-1", store.MarginPause(store.MarginReduced))
	}))

	require.NoError(t, fixture.executor().pauseLogicalAccount(ctx, logicalAccount, target, "下单冲突"))

	current, err := fixture.store.GetLogicalAccount(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "PAUSED", current.AutomationState())
	require.Equal(t, store.MarginPause(store.MarginReduced).Reason, current.PauseReason)
	target, err = fixture.store.GetLogicalAccountTarget(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "下单冲突", target.LastError)
}

// 旧目标的市价单挂着时等它结束，不撤单，也不下新单。
func TestTargetExecutorFullOmissionWaitsForOldTargetOrder(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "1")
	fixture.target(t, nil)
	fixture.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "old-child",
		TradingAccountID: "account-a", ClientOrderID: "old-child",
		ExchangeSymbol: "BTCUSDT", OrderType: "MARKET", Side: "BUY",
		PositionSide: "NET", Quantity: "1", ReferencePrice: "100",
		OwnerType: "TARGET", OwnerID: "target-old",
		LogicalAccountID: "logical-1", InstanceID: "runner-1",
		State: "OPEN", Version: 1,
	})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Empty(t, fixture.orders.canceled)
	require.Empty(t, fixture.orders.specs)
}

func TestTargetExecutorPausesOnExternalOrderWithoutCancel(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.target(t, nil)
	fixture.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "external-order",
		TradingAccountID: "account-a", ClientOrderID: "external-order",
		ExchangeOrderID: "exchange-order", ExchangeSymbol: "BTCUSDT",
		OrderType: "MARKET", Side: "BUY", PositionSide: "NET",
		Quantity: "1", ReferencePrice: "100",
		OwnerType: "EXTERNAL", OwnerID: "exchange-order",
		LogicalAccountID: "logical-1", State: "OPEN", Version: 1,
	})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusPaused, result.Status)
	logicalAccount, err := fixture.store.GetLogicalAccount(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Equal(t, "PAUSED", logicalAccount.AutomationState())
	require.Contains(t, logicalAccount.PauseReason, "外部")
	require.Empty(t, fixture.orders.canceled)
}

func TestTargetExecutorPausesWhenAnyMemberNotReady(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.setReady(t, "account-b", false)
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "1",
	}})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusPaused, result.Status)
	require.Empty(t, fixture.orders.specs)
}

func TestTargetExecutorRecordsBelowMinimumBlockedTarget(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "0.0001",
	}})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusBlocked, result.Status)
	target, err := fixture.store.GetLogicalAccountTarget(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Len(t, target.BlockedTargets, 1)
	require.Contains(t, target.BlockedTargets[0].Reason, "最小")
	require.Empty(t, fixture.orders.specs)
}

func TestTargetExecutorRecordsBelowMinimumNotionalAsBlocked(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.setMinNotional(t, "binance", "BTCUSDT", "10")
	fixture.setMinNotional(t, "okx", "BTC-USDT-SWAP", "10")
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "0.001",
	}})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusBlocked, result.Status)
	target, err := fixture.store.GetLogicalAccountTarget(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Len(t, target.BlockedTargets, 1)
	require.Contains(t, target.BlockedTargets[0].Reason, "最小名义金额")
	require.Empty(t, fixture.orders.specs)
}

func TestTargetExecutorFullTargetReportsUnmappedExposure(t *testing.T) {
	t.Run("未受管的现货资产不算敞口", func(t *testing.T) {
		fixture := newTargetFixture(t, exchange.MarketTypeSpot)
		fixture.setBalance(t, "account-a", "DOGE", "12")
		fixture.target(t, nil)

		result, err := fixture.executor().Converge(
			context.Background(), "space-1", "logical-1",
		)

		require.NoError(t, err)
		require.Equal(t, StatusConverged, result.Status)
		require.Empty(t, fixture.orders.specs)
	})

	t.Run("SWAP position", func(t *testing.T) {
		fixture := newTargetFixture(t, exchange.MarketTypeSwap)
		fixture.position(t, "account-a", "ETHUSDT", "2")
		fixture.target(t, nil)

		result, err := fixture.executor().Converge(
			context.Background(), "space-1", "logical-1",
		)

		require.NoError(t, err)
		require.Equal(t, StatusBlocked, result.Status)
		target, err := fixture.store.GetLogicalAccountTarget(
			context.Background(), "space-1", "logical-1",
		)
		require.NoError(t, err)
		require.Len(t, target.BlockedTargets, 1)
		require.Equal(t, "ETHUSDT", target.BlockedTargets[0].InstrumentID)
		require.Equal(t, "2", target.BlockedTargets[0].Quantity)
		require.Contains(t, target.BlockedTargets[0].Reason, "标的")
		require.Empty(t, fixture.orders.specs)
	})
}

func TestTargetExecutorDoesNotTradeWhileExposureIsUnmapped(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "ETHUSDT", "2")
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "1",
	}})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusBlocked, result.Status)
	require.Empty(t, fixture.orders.specs)
	target, err := fixture.store.GetLogicalAccountTarget(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Len(t, target.BlockedTargets, 1)
	require.Equal(t, "ETHUSDT", target.BlockedTargets[0].InstrumentID)
}

// 持仓变成无法映射时，挂着的目标市价单先等它自己结束，不撤单；结束后再按阻塞处理。
func TestTargetExecutorWaitsWithoutCancelWhenExposureBecomesUnmapped(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "ETHUSDT", "2")
	fixture.target(t, []store.InstrumentQuantity{{
		InstrumentID: "BTC-USDT-SWAP", Quantity: "1",
	}})
	fixture.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "current-child",
		TradingAccountID: "account-a", ClientOrderID: "current-child",
		Exchange: "binance", MarketType: "swap", ExchangeSymbol: "BTCUSDT",
		OrderType: "MARKET", Side: "BUY", Quantity: "1",
		ReferencePrice: "100", ReferencePriceAt: 2_000,
		OwnerType: "TARGET", OwnerID: "target-current",
		LogicalAccountID: "logical-1", InstanceID: "runner-1",
		State: "OPEN", Version: 1,
	})

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Equal(t, "wait", result.Action)
	require.Empty(t, fixture.orders.canceled)
	require.Empty(t, fixture.orders.specs)
}

func TestTargetExecutorDiscardsPendingChildWithStaleQuote(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.01"}})
	fixture.order(t, store.OrderRecord{
		SpaceID: "space-1", TradingAccountID: "account-a", OrderID: "stale-child",
		ClientOrderID: "stale-child", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
		OrderType: "MARKET", Side: "BUY", Quantity: "0.01", ReferencePrice: "100", State: "PENDING",
		OwnerType: "TARGET", OwnerID: "target-current", LogicalAccountID: "logical-1", InstanceID: "runner-1",
	})
	fixture.orders.submitErrors = map[string]error{"stale-child": orderdomain.ErrReferencePriceStale}

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Equal(t, []string{"stale-child"}, fixture.orders.discarded)
}

// MooX 买过的币不在目标里时要卖掉，手工持有的币不动。
func TestTargetExecutorSellsManagedAssetAndKeepsUnmanaged(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSpot)
	fixture.setBalance(t, "account-a", "BTC", "2")
	fixture.setBalance(t, "account-a", "BNB", "7")
	fixture.order(t, store.OrderRecord{
		SpaceID: "space-1", TradingAccountID: "account-a", OrderID: "bought", ClientOrderID: "bought",
		Exchange: "binance", MarketType: "spot", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
		OrderType: "MARKET", Side: "BUY", Quantity: "2", FilledQuantity: "2", ReferencePrice: "100",
		State: "FILLED", OwnerType: "OPERATOR", OwnerID: "action-1", LogicalAccountID: "logical-1", Version: 1,
	})
	fixture.target(t, nil)

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "BTC-USDT-SPOT", fixture.orders.specs[0].InstrumentID)
	require.Equal(t, exchange.SideSell, fixture.orders.specs[0].Side)
}

func TestTargetExecutorFullCloseIgnoresMinimumNotional(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "0.001")
	fixture.setMinNotional(t, "binance", "BTCUSDT", "10")
	fixture.target(t, nil)

	result, err := fixture.executor().Converge(
		context.Background(), "space-1", "logical-1",
	)

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.True(t, fixture.orders.specs[0].ReducePositionOnly)
}

func TestTargetExecutorPartialReductionBelowNotionalIsDust(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "0.002")
	fixture.setMinNotional(t, "binance", "BTCUSDT", "10")
	fixture.setMinNotional(t, "okx", "BTC-USDT-SWAP", "10")
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.001"}})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverged, result.Status)
	require.Empty(t, fixture.orders.specs)
}

// 步长 0.001 和 0.01 的两个成员：剩余 0.005 粗步长成员下不了，由细步长成员承接。
func TestTargetExecutorTriesMemberWithFinerStep(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.setQuantityRule(t, "binance", "BTCUSDT", "10", "1")
	fixture.position(t, "account-a", "BTCUSDT", "0.05")
	fixture.position(t, "account-b", "BTC-USDT-SWAP", "0.005")
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.05"}})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "account-b", fixture.orders.specs[0].TradingAccountID)
	require.Equal(t, "0.005", fixture.orders.specs[0].Quantity.String())
}

func TestTargetExecutorRoundedRemainderOnBothMembersIsConverged(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "0.05")
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.0504"}})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverged, result.Status)
	require.Empty(t, fixture.orders.specs)
}

// 一个成员被拒、另一个达不到最小量：有成员本来能下单，不能算完成。
func TestTargetExecutorRejectedMemberIsNotDust(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "0.05")
	fixture.setQuantityRule(t, "okx", "BTC-USDT-SWAP", "100", "100")
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.06"}})
	fixture.order(t, store.OrderRecord{
		SpaceID: "space-1", TradingAccountID: "account-a", OrderID: "rejected-child",
		ClientOrderID: "rejected-child", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
		OrderType: "MARKET", Side: "BUY", Quantity: "0.01", ReferencePrice: "100", State: "REJECTED",
		RejectReason: "保证金不足", SubmittedAt: 1_900, OwnerType: "TARGET", OwnerID: "target-current",
		LogicalAccountID: "logical-1", InstanceID: "runner-1",
	})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusBlocked, result.Status)
	target, err := fixture.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Contains(t, target.BlockedTargets[0].Reason, "保证金不足")
	require.Empty(t, fixture.orders.specs)
}

// 反向零头下不了单时跳过，继续加目标持仓。
func TestTargetExecutorSkipsOpposingDustAndAddsTarget(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "-0.0001")
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.01"}})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, exchange.SideBuy, fixture.orders.specs[0].Side)
	require.False(t, fixture.orders.specs[0].ReducePositionOnly)
}

func TestTargetExecutorReducesBeforeAddingAcrossInstruments(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", MarketType: "swap", ExchangeSymbol: "ZECUSDT", InstrumentID: "ZEC-USDT-SWAP",
			BaseAsset: "ZEC", QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "1",
			MinExchangeQuantity: "1", PriceTick: "0.1", Status: "TRADING", Linear: true,
			ContractValue: "0.001", ContractValueAsset: "ZEC",
		})
	}))
	fixture.position(t, "account-a", "ZECUSDT", "0.005")
	// BTC 按名称排在前面，但 ZEC 是减仓，要先下。
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.01"}})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "ZEC-USDT-SWAP", fixture.orders.specs[0].InstrumentID)
	require.Equal(t, exchange.SideSell, fixture.orders.specs[0].Side)
}

// legacyOrderSettings 让下单行为和下单设置出现之前一致：市价单、不设配置的最小下单额。
const legacyOrderSettings = `{"order_mode":"MARKET","min_notional_spot":"0","min_notional_swap":"0"}`

// setRiskLimits 改写组合覆盖的下单前上限（JSON 原文，不经校验）。
func (f *targetFixture) setRiskLimits(t *testing.T, document string) {
	t.Helper()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PutRiskSettings(store.RiskSettingsRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", RulesJSON: "{}", LimitsJSON: document,
		})
	}))
}

// setOrderSettings 改写组合账户的下单设置（JSON 原文，不经校验）。
func (f *targetFixture) setOrderSettings(t *testing.T, document string) {
	t.Helper()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.SetLogicalAccountOrderSettings("space-1", "logical-1", document)
	}))
}

type targetFixture struct {
	path   string
	t      *testing.T
	store  *store.Store
	orders *targetOrderServiceStub
	market exchange.MarketType
	now    time.Time
}

func newTargetFixture(t *testing.T, market exchange.MarketType) *targetFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trade.db")
	tradeStore, err := store.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })
	fixture := &targetFixture{
		t: t, path: path, store: tradeStore, orders: &targetOrderServiceStub{},
		market: market, now: time.UnixMilli(2_000).UTC(),
	}
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		for _, account := range []store.TradingAccountRecord{
			fixture.account("account-a", "binance"),
			fixture.account("account-b", "okx"),
		} {
			if err := tx.CreateTradingAccount(account); err != nil {
				return err
			}
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical",
			Environment:     "PAPER",
			SettlementAsset: "USDT", OrderSettingsJSON: legacyOrderSettings,
			PauseReason: "configure",
		}); err != nil {
			return err
		}
		for index, accountID := range []string{"account-a", "account-b"} {
			if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
				SpaceID: "space-1", LogicalAccountID: "logical-1",
				TradingAccountID: accountID, Enabled: true, Priority: index + 1,
			}); err != nil {
				return err
			}
		}
		for _, instrument := range fixture.instruments() {
			if err := tx.UpsertInstrument(instrument); err != nil {
				return err
			}
		}
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))
	return fixture
}

func (f *targetFixture) account(
	id string,
	exchangeName string,
) store.TradingAccountRecord {
	return store.TradingAccountRecord{
		SpaceID: "space-1", TradingAccountID: id, Name: id,
		Exchange: exchangeName, Markets: []string{string(f.market)},
		ExecutionMode: "PAPER", Environment: "PAPER",
		SettlementAsset: "USDT", MarginMode: map[bool]string{
			true: "CROSS", false: "",
		}[f.market == exchange.MarketTypeSwap],
		Status: "ENABLED", Ready: true,
		LeverageSettings: store.LeverageSettings{
			"BTCUSDT": "5", "BTC-USDT-SWAP": "5",
		},
		Snapshot: store.TradingAccountSnapshot{
			AvailableFunds: "100000",
			Balances: []store.AssetBalance{{Wallet: "UNIFIED",
				Asset: "USDT", Available: "100000", Total: "100000",
			}},
		},
		LastSyncAt: 1_900, SnapshotSourceTime: 1_900,
	}
}

func (f *targetFixture) instruments() []store.InstrumentRecord {
	values := []store.InstrumentRecord{
		{
			Exchange: "binance", MarketType: string(f.market), ExchangeSymbol: "BTCUSDT",
			InstrumentID: "BTC-USDT-" + exchange.InstrumentSuffix(f.market),
			BaseAsset:    "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1",
			PriceTick: "0.1", Status: "TRADING",
		},
		{
			Exchange: "okx", MarketType: string(f.market), ExchangeSymbol: "BTC-USDT-SWAP",
			InstrumentID: "BTC-USDT-" + exchange.InstrumentSuffix(f.market),
			BaseAsset:    "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1",
			PriceTick: "0.1", Status: "TRADING",
		},
	}
	if f.market == exchange.MarketTypeSwap {
		for index := range values {
			values[index].Linear = true
			values[index].ContractValue = "0.001"
			values[index].ContractValueAsset = "BTC"
		}
	}
	return values
}

// fixtureValidUntil 是测试目标的有效期：取真实时间和测试时钟里较晚的那个再加 90 分钟。
// 只按真实时间加一小时时，测试把时钟拨到“下一个整点”后，在整点刚过的几秒内跑会被判成目标已过期；
// 也不能到两小时，过期用例会把时钟拨后两小时。
func fixtureValidUntil(now time.Time) int64 {
	base := time.Now()
	if now.After(base) {
		base = now
	}
	return base.Add(90 * time.Minute).UnixMilli()
}

// sessionStartedAt 是测试会话的开始时刻（毫秒）：session-1 < session-2 < session-9，别的会话名按 session-1 处理。
func sessionStartedAt(sessionID string) int64 {
	switch sessionID {
	case "session-2":
		return 2_000
	case "session-9":
		return 9_000
	default:
		return 1_000
	}
}

func (f *targetFixture) target(t *testing.T, targets []store.InstrumentQuantity) {
	t.Helper()
	_, accepted, err := storetest.AcceptTarget(
		context.Background(),
		f.store,
		store.LogicalAccountTargetRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1",
			TargetID: "target-current", InstanceID: "runner-1", SessionID: "session-1", SessionStartedAt: sessionStartedAt("session-1"), StrategyID: "strategy-1",
			BarEndTime: f.now.UnixMilli(), ValidUntil: fixtureValidUntil(f.now),
			Targets: targets, Status: StatusPending, AcceptedAt: f.now.UnixMilli(),
		},
	)
	require.NoError(t, err)
	require.True(t, accepted)
}

func (f *targetFixture) position(
	t *testing.T,
	accountID string,
	symbol string,
	quantity string,
) {
	t.Helper()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpsertPosition(store.PositionRecord{
			SpaceID: "space-1", TradingAccountID: accountID,
			ExchangeSymbol: symbol, PositionSide: "NET", SignedQuantity: quantity,
			EntryPrice: "100", MarkPrice: "100", Leverage: "5",
			MarginMode: "CROSS", ExchangeUpdatedAt: 1_900,
		})
	}))
}

func (f *targetFixture) order(t *testing.T, record store.OrderRecord) {
	t.Helper()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := f.ensureOrderTarget(tx, record); err != nil {
			return err
		}
		return storetest.CreateFilledOrder(tx, record)
	}))
}

// ensureOrderTarget 给只想搭一笔目标单的用例补上前提：目标单只能由组合当前目标行所属的实例落库。
// 组合上还没有目标行时，按这笔单的实例写一行空目标（目标号 target-seed、session-1，bar_end_time 取 1，比 f.target 写的早，
// 之后 f.target 照常覆盖）；已有目标行时不动。落库只比较实例，所以目标号不必与单子的一致。
func (f *targetFixture) ensureOrderTarget(tx *store.Tx, record store.OrderRecord) error {
	if record.OwnerType != string(orderdomain.OwnerTarget) || record.LogicalAccountID == "" {
		return nil
	}
	if _, err := tx.GetCurrentTarget(record.SpaceID, record.LogicalAccountID); !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	_, _, err := tx.AcceptLogicalAccountTarget(store.LogicalAccountTargetRecord{
		SpaceID: record.SpaceID, LogicalAccountID: record.LogicalAccountID, TargetID: "target-seed",
		InstanceID: record.InstanceID, SessionID: "session-1", SessionStartedAt: sessionStartedAt("session-1"), StrategyID: "strategy-1",
		BarEndTime: 1, ValidUntil: fixtureValidUntil(f.now),
		Targets: []store.InstrumentQuantity{}, Status: StatusPending, AcceptedAt: f.now.UnixMilli(),
	})
	return err
}

func (f *targetFixture) setReady(t *testing.T, accountID string, ready bool) {
	t.Helper()
	account, err := f.store.GetTradingAccountByID(context.Background(), accountID)
	require.NoError(t, err)
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return storetest.SeedAccount(tx,
			account.SpaceID, account.TradingAccountID,
			storetest.AccountState{
				Ready: ready, Snapshot: account.Snapshot,
				SnapshotSourceTime: account.SnapshotSourceTime,
				LastSyncAt:         f.now.UnixMilli(),
			},
		)
	}))
}

func (f *targetFixture) setBalance(
	t *testing.T,
	accountID string,
	asset string,
	total string,
) {
	t.Helper()
	account, err := f.store.GetTradingAccountByID(context.Background(), accountID)
	require.NoError(t, err)
	account.Snapshot.Balances = append(account.Snapshot.Balances, store.AssetBalance{Wallet: "UNIFIED",
		Asset: asset, Available: total, Total: total,
	})
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return storetest.SeedAccount(tx,
			account.SpaceID,
			account.TradingAccountID,
			storetest.AccountState{
				Ready: account.Ready, Snapshot: account.Snapshot,
				SnapshotSourceTime: account.SnapshotSourceTime,
				LastSyncAt:         account.LastSyncAt,
			},
		)
	}))
}

func (f *targetFixture) setQuantityRule(
	t *testing.T,
	exchangeName string,
	symbol string,
	step string,
	minimum string,
) {
	t.Helper()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		for _, instrument := range f.instruments() {
			if instrument.Exchange == exchangeName && instrument.ExchangeSymbol == symbol {
				instrument.ExchangeQuantityStep, instrument.MinExchangeQuantity = step, minimum
				return tx.UpsertInstrument(instrument)
			}
		}
		return errors.New("instrument not found")
	}))
}

func (f *targetFixture) setMinNotional(
	t *testing.T,
	exchangeName string,
	symbol string,
	minNotional string,
) {
	t.Helper()
	instrument, err := f.store.GetInstrument(
		context.Background(),
		exchangeName,
		string(f.market),
		symbol,
	)
	require.NoError(t, err)
	instrument.MinNotional = minNotional
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpsertInstrument(instrument)
	}))
}

func (f *targetFixture) executor() *Executor {
	return &Executor{
		Store: f.store, Orders: f.orders,
		Prices: targetPriceStub{price: shared.MustDecimal("100")},
		Now:    func() time.Time { return f.now },
	}
}

// 逻辑账户锁被占用（例如完整同步正在持有）时，收敛必须按调用方的期限返回可重试错误，
// 不能无限等待——目标 worker 串行处理账户，一个账户卡住会让后面的健康账户也得不到处理。
func TestConvergeLockWaitHonorsDeadline(t *testing.T) {
	f := newTargetFixture(t, exchange.MarketTypeSwap)
	unlock := f.store.LockLogicalAccount("space-1", "logical-1")
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.executor().Converge(ctx, "space-1", "logical-1")
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(2 * time.Second):
		t.Fatal("Converge kept waiting for the logical account lock past the deadline")
	}
}

// 一个成员拒单后，下一轮换下一个成员。
func TestTargetExecutorMovesToNextMemberAfterRejection(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.01"}})
	fixture.order(t, store.OrderRecord{
		SpaceID: "space-1", TradingAccountID: "account-a", OrderID: "rejected-child",
		ClientOrderID: "rejected-child", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
		OrderType: "MARKET", Side: "BUY", Quantity: "0.01", ReferencePrice: "100", State: "REJECTED",
		RejectReason: "保证金不足", SubmittedAt: 1_900, OwnerType: "TARGET", OwnerID: "target-current",
		LogicalAccountID: "logical-1", InstanceID: "runner-1",
	})

	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "account-b", fixture.orders.specs[0].TradingAccountID)
}

// 一个成员未就绪时整个组合账户停止，恢复后继续。
func TestTargetExecutorResumesAfterMemberRecovers(t *testing.T) {
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.setReady(t, "account-b", false)
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.01"}})
	result, err := fixture.executor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusPaused, result.Status)

	fixture.setReady(t, "account-b", true)
	result, err = fixture.executor().Converge(context.Background(), "space-1", "logical-1")

	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
}
