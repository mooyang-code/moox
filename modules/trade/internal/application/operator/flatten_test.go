package operator

import (
	"context"
	"errors"
	"testing"
	"time"

	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/stretchr/testify/require"
)

func TestFlattenFreshSyncsBeforeCancelAndClose(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.orders.nextID = ""
	fixture.position(t, "account-a", "BTCUSDT", "2")
	fixture.order(t, activeOrder(fixture, "active-order", "EXTERNAL"))

	result, err := fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Equal(t, []string{
		"sync:account-a",
		"cancel:active-order",
		"sync:account-a",
		"place:" + flattenClientOrderIDForSpec(
			"flatten-1", "account-a", exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), exchange.SideSell,
			shared.MustDecimal("2"), 0,
		),
		"submit:child-account-a-BTC-USDT-SWAP",
		"sync:account-a",
		// account-b 没有要撤的单：开始一次、收尾一次。
		"sync:account-b",
		"sync:account-b",
	}, fixture.trace)
	// 子单已成交但持仓还没反映（兜底原因可重试），动作保持运行中，由工作线程继续。
	require.Equal(t, store.ActionStatusRunning, result.Action.Status)
	require.Len(t, fixture.orders.specs, 1)
	spec := fixture.orders.specs[0]
	require.Equal(t, "account-a", spec.TradingAccountID)
	require.Equal(t, exchange.SideSell, spec.Side)
	require.Equal(t, "2", spec.Quantity.String())
	require.True(t, spec.ReducePositionOnly)
	require.Equal(t, orderdomain.OwnerOperator, spec.Owner.Type)
	require.Equal(t, "flatten-1", spec.Owner.OwnerID)
}

func TestFlattenUsesPausedAutomationStateAndRunningAction(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSpot)
	fixture.syncer.onSync = func(ctx context.Context, accountID string, call int) error {
		if call != 1 || accountID != "account-a" {
			return nil
		}
		account, err := fixture.store.GetLogicalAccount(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, "PAUSED", account.AutomationState())
		action, err := fixture.store.GetOperatorAction(ctx, "space-1", "flatten-1")
		require.NoError(t, err)
		require.Equal(t, store.ActionStatusRunning, action.Status)
		return nil
	}

	_, err := fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
}

func TestFlattenCompletedReplayDoesNotPauseAfterResume(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSpot)
	command := FlattenCommand{
		SpaceID: "space-1", ActionID: "flatten-1",
		LogicalAccountID: "logical-1", Reason: "close risk",
	}
	_, err := fixture.service().FlattenLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))

	_, err = fixture.service().FlattenLogicalAccount(context.Background(), command)
	require.NoError(t, err)

	account, err := fixture.store.GetLogicalAccount(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Equal(t, "ACTIVE", account.AutomationState())
}

func TestFlattenWaitsForCancellationConfirmation(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "2")
	fixture.order(t, activeOrder(fixture, "active-order", "TARGET"))
	fixture.orders.leaveOpen = map[string]bool{"active-order": true}

	result, err := fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Empty(t, fixture.orders.specs)
	require.Equal(t, store.ActionStatusRunning, result.Action.Status)
	require.Contains(t, result.Accounts[0].Error, "撤单还没有得到交易所确认")
}

func TestFlattenAttemptsEveryCancellationForOneAccount(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	first := activeOrder(fixture, "active-order-a", "TARGET")
	second := activeOrder(fixture, "active-order-b", "EXTERNAL")
	fixture.order(t, first)
	fixture.order(t, second)
	fixture.orders.cancelError = map[string]error{
		first.OrderID: errors.New("first cancel failed"),
	}

	err := fixture.service().cancelAccountOrders(
		context.Background(), "space-1", "account-a", "flatten-1", flattenScope{},
	)

	require.ErrorContains(t, err, "first cancel failed")
	require.Contains(t, fixture.trace, "cancel:"+first.OrderID)
	require.Contains(t, fixture.trace, "cancel:"+second.OrderID)
	secondRecord, getErr := fixture.store.GetOrder(
		context.Background(), "space-1", second.OrderID,
	)
	require.NoError(t, getErr)
	require.Equal(t, "CANCELED", secondRecord.State)
}

func TestFlattenSkipsStaleFailedAccountAndContinuesOthers(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.orders.nextID = ""
	fixture.position(t, "account-a", "BTCUSDT", "2")
	fixture.position(t, "account-b", "BTC-USDT-SWAP", "-3")
	fixture.syncer.fail = map[string]error{"account-a": &orderapp.AccountExecutionError{TradingAccountID: "account-a", Err: errors.New("sync unavailable")}}

	result, err := fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "account-b", fixture.orders.specs[0].TradingAccountID)
	require.Equal(t, exchange.SideBuy, fixture.orders.specs[0].Side)
	require.Equal(t, "3", fixture.orders.specs[0].Quantity.String())
	require.Equal(t, store.ActionStatusRunning, result.Action.Status)
	require.Equal(t, "sync unavailable", result.Accounts[0].Error)
}

func TestFlattenReportsPartialRemainingPositionsAndEndsPaused(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "0.0005")

	result, err := fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Equal(t, store.ActionStatusPartial, result.Action.Status)
	require.NotEmpty(t, result.Accounts[0].Remaining)
	require.Contains(t, result.Accounts[0].Remaining[0].Reason, "最小值")
	account, err := fixture.store.GetLogicalAccount(
		context.Background(), "space-1", "logical-1",
	)
	require.NoError(t, err)
	require.Equal(t, "PAUSED", account.AutomationState())
}

func TestFlattenRetriesSameActionWithoutDuplicateChildren(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "2")
	fixture.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "existing-child",
		TradingAccountID: "account-a",
		ClientOrderID: flattenClientOrderIDForSpec(
			"flatten-1",
			"account-a",
			exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"),
			exchange.SideSell,
			shared.MustDecimal("2"), 0,
		),
		ExchangeSymbol: "BTCUSDT", OrderType: "MARKET", Side: "SELL",
		PositionSide: "NET", Quantity: "2", ReferencePrice: "100",
		ReferencePriceAt: fixture.now.UnixMilli(), ReduceOnly: true,
		OwnerType: "OPERATOR", OwnerID: "flatten-1",
		LogicalAccountID: "logical-1", State: string(orderdomain.Pending), Version: 1,
	})
	plan, err := (&Service{}).newManualFlattenPlan(FlattenCommand{
		SpaceID: "space-1", ActionID: "flatten-1",
		LogicalAccountID: "logical-1", Reason: "close risk",
	})
	require.NoError(t, err)
	requestJSON := plan.requestJSON
	_, _, err = fixture.store.CreateOperatorAction(
		context.Background(),
		store.OperatorActionRecord{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", ActionType: store.ActionFlatten,
			Reason: "close risk", RequestJSON: requestJSON, Status: store.ActionStatusRunning,
		},
	)
	require.NoError(t, err)

	// 子单重新提交后成交了，而持仓还没同步（仍为 2）：只重新提交它，不另下新单。
	_, err = fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Empty(t, fixture.orders.specs)
	require.Equal(t, 1, fixture.orders.submitCalls)
	require.Contains(t, fixture.trace, "submit:existing-child")
}

// 同一个动作号在部分完成之后重试（风控清仓每小时一次）：上一轮成交过的单要换号，否则相同数量会命中旧单而不下单。
func TestFlattenRetryAfterPartialPlacesNewChild(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.orders.nextID = ""
	fixture.now = time.Now().UTC()
	fixture.position(t, "account-a", "BTCUSDT", "2")
	command := FlattenCommand{SpaceID: "space-1", ActionID: "flatten-1", LogicalAccountID: "logical-1", Reason: "close risk"}
	first, err := fixture.service().FlattenLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 1)

	action := first.Action
	action.Status = store.ActionStatusPartial
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpdateOperatorAction(action)
	}))
	// 一小时后重试，仓位仍是同样的数量（例如又成交进来一份）。
	fixture.now = fixture.now.Add(time.Hour)
	_, err = fixture.service().FlattenLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 2)
	require.NotEqual(t, fixture.orders.specs[0].ClientOrderID, fixture.orders.specs[1].ClientOrderID)
}

// 本机时钟比交易所快时，本轮刚下的单成交时间会早于本轮起点：仍算本轮的单，持仓没同步时不能换号再下一笔。
func TestFlattenChildFilledBeforeRoundStartByExchangeClockNotRepeated(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.orders.nextID = ""
	fixture.now = time.Now().UTC()
	fixture.position(t, "account-a", "BTCUSDT", "2")
	command := FlattenCommand{SpaceID: "space-1", ActionID: "flatten-1", LogicalAccountID: "logical-1", Reason: "close risk"}
	_, err := fixture.service().FlattenLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 1)

	ctx := context.Background()
	orders, _, err := fixture.store.ListOrders(ctx, "space-1", store.OrderQuery{LogicalAccountID: "logical-1", Limit: 10})
	require.NoError(t, err)
	require.Len(t, orders, 1)
	child := orders[0]
	expected := child.Version
	child.Version++
	child.State, child.FilledQuantity = string(orderdomain.Filled), child.Quantity
	child.FinishedAt = fixture.now.Add(-time.Second).UnixMilli() // 交易所时钟慢 1 秒
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(child, expected)
	}))

	_, err = fixture.service().FlattenLogicalAccount(ctx, command)

	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 1, "持仓还没同步，本轮成交过的单不换号再下")
}

func TestFlattenIncludesDisabledMembersAndKeepsSpotSettlementCash(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSpot)
	fixture.orders.nextID = ""
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.PauseLogicalAccount(
			"space-1", "logical-1", store.UserPause("configure"),
		); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1",
			TradingAccountID: "account-b", Enabled: false, Priority: 2,
		}); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))
	account, err := fixture.store.GetTradingAccountByID(context.Background(), "account-b")
	require.NoError(t, err)
	account.Snapshot.Balances = []store.AssetBalance{
		{Wallet: "UNIFIED", Asset: "USDT", Available: "500", Total: "500"},
		{Wallet: "UNIFIED", Asset: "BTC", Available: "1", Total: "1"},
	}
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return storetest.SeedAccount(tx,
			account.SpaceID, account.TradingAccountID,
			storetest.AccountState{
				Ready: true, Snapshot: account.Snapshot,
				SnapshotSourceTime: fixture.now.UnixMilli(),
				LastSyncAt:         fixture.now.UnixMilli(),
			},
		)
	}))

	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return storetest.CreateFilledOrder(tx, store.OrderRecord{
			SpaceID: "space-1", TradingAccountID: "account-b", OrderID: "bought", ClientOrderID: "bought",
			Exchange: account.Exchange, MarketType: "spot", ExchangeSymbol: fixture.instrument("account-b").ExchangeSymbol, InstrumentID: "BTC-USDT-SPOT",
			OrderType: "MARKET", Side: "BUY", Quantity: "1", FilledQuantity: "1", ReferencePrice: "100",
			State: "FILLED", OwnerType: "OPERATOR", OwnerID: "action-0", LogicalAccountID: "logical-1", Version: 1,
		})
	}))

	_, err = fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Contains(t, fixture.trace, "sync:account-b")
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "account-b", fixture.orders.specs[0].TradingAccountID)
	require.Equal(t, exchange.SideSell, fixture.orders.specs[0].Side)
	require.Equal(t, "1", fixture.orders.specs[0].Quantity.String())
}

func TestFlattenRemainsRecoverableWhenEveryMemberIsUnavailable(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.syncer.fail = map[string]error{
		"account-a": &orderapp.AccountExecutionError{TradingAccountID: "account-a", Err: errors.New("a failed")},
		"account-b": &orderapp.AccountExecutionError{TradingAccountID: "account-b", Err: errors.New("b failed")},
	}

	result, err := fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Equal(t, store.ActionStatusRunning, result.Action.Status)
	require.Empty(t, fixture.orders.specs)
}

func activeOrder(
	fixture *operatorFixture,
	orderID string,
	ownerType string,
) store.OrderRecord {
	record := store.OrderRecord{
		SpaceID: "space-1", OrderID: orderID,
		TradingAccountID: "account-a", ClientOrderID: orderID,
		ExchangeSymbol: "BTCUSDT", OrderType: "MARKET", Side: "BUY",
		PositionSide: map[bool]string{
			true: "NET", false: "",
		}[fixture.market == exchange.MarketTypeSwap],
		Quantity: "1", ReferencePrice: "100",
		ReferencePriceAt: fixture.now.UnixMilli(),
		OwnerType:        ownerType, OwnerID: "owner-1",
		LogicalAccountID: "logical-1", State: "OPEN", Version: 1,
	}
	if ownerType == "TARGET" {
		record.InstanceID = "runner-1"
	}
	return record
}

func TestLogicalAccountDoesNotNetOpposingPhysicalPositions(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.orders.nextID = ""
	fixture.position(t, "account-a", "BTCUSDT", "2")
	fixture.position(t, "account-b", "BTC-USDT-SWAP", "-2")

	_, err := fixture.service().FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 2)
	require.Equal(t, shared.MustDecimal("2").String(), fixture.orders.specs[0].Quantity.String())
	require.Equal(t, exchange.SideSell, fixture.orders.specs[0].Side)
	require.Equal(t, shared.MustDecimal("2").String(), fixture.orders.specs[1].Quantity.String())
	require.Equal(t, exchange.SideBuy, fixture.orders.specs[1].Side)
}

func TestFlattenRetriesDelayedFillUntilPositionIsZero(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.orders.nextID = ""
	fixture.orders.leaveOpen = map[string]bool{
		"child-account-a-BTC-USDT-SWAP": true,
	}
	fixture.position(t, "account-a", "BTCUSDT", "2")
	// 第 3 次同步是重试前的那次：没撤单时不再紧接着做第二次轻量同步，所以比原来少一次。
	fixture.syncer.onSync = func(ctx context.Context, accountID string, call int) error {
		if accountID != "account-a" || call != 3 {
			return nil
		}
		require.NoError(t, setOperatorOrderState(
			ctx,
			fixture.store,
			"space-1",
			"child-account-a-BTC-USDT-SWAP",
			"FILLED",
		))
		fixture.position(t, "account-a", "BTCUSDT", "0")
		return nil
	}
	service := fixture.service()
	service.FlattenMaxAttempts = 2

	result, err := service.FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Equal(t, store.ActionStatusCompleted, result.Action.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Empty(t, result.Accounts[0].Remaining)
}

func TestFlattenRetryStopsAtDeadline(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.orders.nextID = ""
	fixture.orders.leaveOpen = map[string]bool{
		"child-account-a-BTC-USDT-SWAP": true,
	}
	fixture.position(t, "account-a", "BTCUSDT", "2")
	service := fixture.service()
	service.FlattenMaxAttempts = 2
	// Leave room for real SQLite work under race instrumentation, while the
	// retry interval remains much longer than the action deadline.
	service.FlattenRetryInterval = 10 * time.Second
	service.FlattenTimeout = time.Second

	started := time.Now()
	result, err := service.FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.Less(t, time.Since(started), 5*time.Second)
	require.Equal(t, store.ActionStatusRunning, result.Action.Status)
	// 开始一次、首轮收尾一次；没撤单时不再多做一次轻量同步。
	require.Equal(t, 2, fixture.syncer.callsFor("account-a"))
}

func TestFlattenRecoveryCallsReceiveDeadlineContext(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSpot)
	allCallsBounded := true
	fixture.syncer.onSync = func(ctx context.Context, _ string, _ int) error {
		if _, ok := ctx.Deadline(); !ok {
			allCallsBounded = false
		}
		return nil
	}
	service := fixture.service()
	service.FlattenTimeout = time.Second

	_, err := service.FlattenLogicalAccount(
		context.Background(),
		FlattenCommand{
			SpaceID: "space-1", ActionID: "flatten-1",
			LogicalAccountID: "logical-1", Reason: "close risk",
		},
	)

	require.NoError(t, err)
	require.True(t, allCallsBounded)
}

func TestFlattenRunningReplayContinuesSameActionWithoutDuplicateChild(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.orders.nextID = ""
	fixture.orders.leaveOpen = map[string]bool{
		"child-account-a-BTC-USDT-SWAP": true,
	}
	fixture.position(t, "account-a", "BTCUSDT", "2")
	command := FlattenCommand{
		SpaceID: "space-1", ActionID: "flatten-1",
		LogicalAccountID: "logical-1", Reason: "close risk",
	}
	first, err := fixture.service().FlattenLogicalAccount(
		context.Background(), command,
	)
	require.NoError(t, err)
	require.Equal(t, store.ActionStatusRunning, first.Action.Status)
	require.NoError(t, setOperatorOrderState(
		context.Background(),
		fixture.store,
		"space-1",
		"child-account-a-BTC-USDT-SWAP",
		"FILLED",
	))
	fixture.position(t, "account-a", "BTCUSDT", "0")

	replayed, err := fixture.service().FlattenLogicalAccount(
		context.Background(), command,
	)

	require.NoError(t, err)
	require.Equal(t, store.ActionStatusCompleted, replayed.Action.Status)
	require.Len(t, fixture.orders.specs, 1)
}

func TestResumeReduceDoesNotRestartOrOverwriteMarginPauseWhenFinishedDuringLockWait(t *testing.T) {
	fixture := newOperatorFixture(t, exchange.MarketTypeSwap)
	fixture.position(t, "account-a", "BTCUSDT", "2")
	ctx := context.Background()
	actionID := "margin-reduce-race"
	reqJSON := `{"logical_account_id":"logical-1","reduce_ratio":"0.5"}`
	runningAction := store.OperatorActionRecord{
		SpaceID:          "space-1",
		ActionID:         actionID,
		LogicalAccountID: "logical-1",
		ActionType:       store.ActionReduce,
		Source:           store.ActionSourceMargin,
		Reason:           "保证金率过低",
		RequestJSON:      reqJSON,
		Status:           store.ActionStatusRunning,
		CreatedAt:        fixture.now,
		UpdatedAt:        fixture.now,
	}
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.PauseLogicalAccount("space-1", "logical-1", store.Pause{
			Source:       store.PauseSourceMargin,
			MarginReduce: store.MarginReduced,
			Reason:       "保证金率过低",
		}); err != nil {
			return err
		}
		_, _, err := tx.EnsureOperatorAction(runningAction)
		return err
	}))

	// 持锁期间启动 ResumeOperatorAction，让它在锁前看到 RUNNING 后阻塞在等锁处；
	// 随后把动作推进为 PARTIAL 终态再释放锁，验证恢复协程不会重启终态动作或覆盖 MARGIN 暂停来源。
	unlock, err := fixture.store.LockLogicalAccountContext(ctx, "space-1", "logical-1")
	require.NoError(t, err)

	service := fixture.service()
	done := make(chan error, 1)
	go func() {
		done <- service.ResumeOperatorAction(ctx, runningAction)
	}()

	time.Sleep(50 * time.Millisecond)
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		finished := runningAction
		finished.Status = store.ActionStatusPartial
		finished.LastError = "已有终态"
		finished.UpdatedAt = fixture.now.Add(time.Second)
		if err := tx.UpdateOperatorAction(finished); err != nil {
			return err
		}
		return tx.PauseLogicalAccount("space-1", "logical-1", store.Pause{
			Source:       store.PauseSourceMargin,
			MarginReduce: store.MarginReducePartial,
			Reason:       "保证金率过低",
		})
	}))
	unlock()

	require.NoError(t, <-done)
	persisted, err := fixture.store.GetOperatorAction(ctx, "space-1", actionID)
	require.NoError(t, err)
	require.Equal(t, store.ActionStatusPartial, persisted.Status, "等锁期间已落终态的动作不得被恢复协程重启")
	logical, err := fixture.store.GetLogicalAccount(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, store.PauseSourceMargin, logical.PauseSource, "不得用默认 USER 暂停覆写 MARGIN 暂停")
	require.Equal(t, store.MarginReducePartial, logical.MarginReduceState)
	require.Empty(t, fixture.orders.specs, "已落终态不得继续发单")
}
