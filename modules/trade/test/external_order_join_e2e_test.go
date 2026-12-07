package test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	executionpaper "github.com/mooyang-code/moox/modules/trade/internal/execution/paper"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// 账户带着在交易所直接下的挂单加入组合：同步导入这笔外部单时账户还不在组合里，没有组合编号。
// 加入组合（启用成员）时补上组合编号，组合的订单列表能看到它，就绪原因能指出它，人工撤单走真实撤单路径能撤掉。
func TestExternalOrderPlacedBeforeJoiningIsVisibleAndCancelable(t *testing.T) {
	ctx := context.Background()
	fake := newFakeExchange(exchange.MarketTypeSpot)
	f := newFixture(t, exchange.MarketTypeSpot, fake)
	limit := shared.MustDecimal("40000")
	fake.orders["outside-client"] = exchange.Order{Market: exchange.MarketTypeSpot,
		ExchangeOrderID: "outside-order", ClientOrderID: "outside-client",
		ExchangeSymbol: testSymbol, OrderType: exchange.OrderTypeLimit, TimeInForce: exchange.TimeInForceGTC,
		Side: exchange.SideBuy, Quantity: shared.MustDecimal("0.01"), LimitPrice: &limit,
		Status: exchange.OrderStatusOpen, CreatedAt: testNow.Add(time.Second), UpdatedAt: testNow.Add(time.Second),
	}
	_, err := f.sync.SyncAccount(ctx, testAccount)
	require.NoError(t, err)
	imported, err := f.store.GetOrderByClientID(ctx, testSpace, testAccount, exchange.MarketTypeSpot, "outside-client")
	require.NoError(t, err)
	require.Equal(t, "EXTERNAL", imported.OwnerType)
	require.Empty(t, imported.LogicalAccountID, "导入时账户还不在组合里")

	require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: testSpace, LogicalAccountID: testLogicalAccount, Name: "带挂单加入",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "configure",
		})
	}))
	logical := &logicalapp.Service{Store: f.store, Syncer: syncBridge{service: f.sync}, Now: func() time.Time { return testNow }}
	_, err = logical.AddMember(ctx, logicalapp.AddMemberCommand{
		SpaceID: testSpace, LogicalAccountID: testLogicalAccount, TradingAccountID: testAccount,
		Enabled: true, Priority: 1, AdoptExistingExposure: true,
	})
	require.NoError(t, err)

	orders, _, err := f.store.ListOrders(ctx, testSpace, store.OrderQuery{LogicalAccountID: testLogicalAccount, OnlyOpen: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, orders, 1)
	require.Equal(t, imported.OrderID, orders[0].OrderID)
	readiness, err := logical.Readiness(ctx, logical.Store, testSpace, testLogicalAccount)
	require.NoError(t, err)
	require.False(t, readiness.Ready)
	require.True(t, containsText(readiness.Reasons, "E2E 有外部挂单 "+imported.OrderID), readiness.Reasons)

	operatorService := &operator.Service{
		Store: f.store, Orders: f.orders, Syncer: syncBridge{service: f.sync},
		Prices: logicalAccountE2EPriceSource{at: testNow}, Now: func() time.Time { return testNow },
	}
	result, err := operatorService.CancelOrder(ctx, operator.CancelOrderCommand{
		SpaceID: testSpace, ActionID: "cancel-outside", OrderID: imported.OrderID, Reason: "撤掉加入前的挂单",
	})
	require.NoError(t, err)
	require.Equal(t, "COMPLETED", result.Action.Status)
	canceled, err := f.store.GetOrder(ctx, testSpace, imported.OrderID)
	require.NoError(t, err)
	require.Equal(t, "CANCELED", canceled.State)
	require.Equal(t, exchange.OrderStatusCanceled, fake.orders["outside-client"].Status)
}

func containsText(values []string, needle string) bool {
	for _, value := range values {
		if strings.Contains(value, needle) {
			return true
		}
	}
	return false
}

// 交易所网页/App 手工挂单没有 clOrdId（只有 ordId）：同步导入时本地生成占位 ClientOrderID，
// 但人工撤单、CANCEL_UNKNOWN 恢复以及清仓（含该外部挂单）都必须按 ExchangeOrderID 撤单和查单并顺利平仓。
func TestExternalOrderWithoutClientOrderIDCanBeCanceledAndFlattened(t *testing.T) {
	ctx := context.Background()
	fake := newFakeExchange(exchange.MarketTypeSwap)
	f := newFixtureWithMode(t, exchange.MarketTypeSwap, fake, exchange.ExecutionModeLive)

	limit := shared.MustDecimal("40000")
	// 故意用非 synthetic key 存放在 fake.orders 中，且 ClientOrderID=""（真实 OKX 网页手工挂单形态），
	// 确保按伪 ClientOrderID 调 GetOrder/CancelOrder 必然返回 ErrorOrderNotFound。
	fake.orders["exchange-only-1"] = exchange.Order{
		Market:          exchange.MarketTypeSwap,
		ExchangeOrderID: "1752588852617379840",
		ClientOrderID:   "",
		ExchangeSymbol:  testSymbol,
		OrderType:       exchange.OrderTypeLimit,
		TimeInForce:     exchange.TimeInForceGTC,
		Side:            exchange.SideBuy,
		PositionSide:    exchange.PositionSideNet,
		Quantity:        shared.MustDecimal("2"),
		LimitPrice:      &limit,
		Status:          exchange.OrderStatusOpen,
		CreatedAt:       testNow.Add(time.Second),
		UpdatedAt:       testNow.Add(time.Second),
	}
	fake.positions = []exchange.Position{{
		Market:            exchange.MarketTypeSwap,
		TradingAccountID:  testAccount,
		ExchangeSymbol:    testSymbol,
		PositionSide:      exchange.PositionSideNet,
		SignedQuantity:    shared.MustDecimal("3"),
		EntryPrice:        shared.MustDecimal("50000"),
		MarkPrice:         shared.MustDecimal("50000"),
		Leverage:          shared.MustDecimal("5"),
		MarginMode:        exchange.MarginModeCross,
		ExchangeUpdatedAt: testNow.Add(time.Second),
	}}

	_, err := f.sync.SyncAccount(ctx, testAccount)
	require.NoError(t, err)
	imported, err := f.store.GetOrderByExchangeID(ctx, testSpace, testAccount, exchange.NewSymbolKey(exchange.MarketTypeSwap, testSymbol), "1752588852617379840")
	require.NoError(t, err)
	require.Equal(t, "EXTERNAL", imported.OwnerType)
	require.Equal(t, "external-swap-"+testSymbol+"-1752588852617379840", imported.ClientOrderID)

	require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: testSpace, LogicalAccountID: testLogicalAccount, Name: "含外部无clOrdId挂单",
			Environment: "TESTNET", SettlementAsset: "USDT", PauseReason: "configure",
		})
	}))
	logical := &logicalapp.Service{Store: f.store, Syncer: syncBridge{service: f.sync}, Now: func() time.Time { return testNow }}
	_, err = logical.AddMember(ctx, logicalapp.AddMemberCommand{
		SpaceID: testSpace, LogicalAccountID: testLogicalAccount, TradingAccountID: testAccount,
		Enabled: true, Priority: 1, AdoptExistingExposure: true,
	})
	require.NoError(t, err)

	// 1. 先验证 CANCEL_UNKNOWN 状态下的 RecoverCancel 能按 ExchangeOrderID 查单并撤单。
	require.NoError(t, f.store.DBForTest().Exec(
		"UPDATE t_trade_orders SET c_state = 'CANCEL_UNKNOWN' WHERE c_order_id = ?", imported.OrderID,
	).Error)
	recovered, err := f.orders.RecoverCancel(ctx, testSpace, imported.OrderID)
	require.NoError(t, err)
	require.Equal(t, orderdomain.Canceled, recovered.State)
	require.Equal(t, exchange.OrderStatusCanceled, fake.orders["exchange-only-1"].Status)

	// 2. 再放一笔新的无 clOrdId 外部挂单，执行组合清仓：应顺利撤掉外部挂单并发出平仓卖单（不再被撤单中止）。
	fake.orders["exchange-only-2"] = exchange.Order{
		Market:          exchange.MarketTypeSwap,
		ExchangeOrderID: "1752588852617379841",
		ClientOrderID:   "",
		ExchangeSymbol:  testSymbol,
		OrderType:       exchange.OrderTypeLimit,
		TimeInForce:     exchange.TimeInForceGTC,
		Side:            exchange.SideBuy,
		PositionSide:    exchange.PositionSideNet,
		Quantity:        shared.MustDecimal("1"),
		LimitPrice:      &limit,
		Status:          exchange.OrderStatusOpen,
		CreatedAt:       testNow.Add(2 * time.Second),
		UpdatedAt:       testNow.Add(2 * time.Second),
	}
	operatorService := &operator.Service{
		Store: f.store, Orders: f.orders, Syncer: syncBridge{service: f.sync},
		Prices: logicalAccountE2EPriceSource{at: testNow}, Now: func() time.Time { return testNow },
		FlattenMaxAttempts: 1, FlattenRetryInterval: -1,
	}
	flattenRes, _ := operatorService.FlattenLogicalAccount(ctx, operator.FlattenCommand{
		SpaceID: testSpace, ActionID: "flatten-with-ext", LogicalAccountID: testLogicalAccount, Reason: "清仓",
	})
	require.Equal(t, exchange.OrderStatusCanceled, fake.orders["exchange-only-2"].Status, "清仓必须按 ExchangeOrderID 撤掉无 clOrdId 的外部挂单")
	require.NotEmpty(t, fake.requests, "外部挂单撤完后清仓必须继续发出平仓单，flattenRes=%+v", flattenRes)
	require.Equal(t, exchange.SideSell, fake.requests[0].Side)
	require.True(t, fake.requests[0].ReduceOnly)
}

// 模拟盘订单下单即带 ExchangeOrderID：进入 CANCEL_UNKNOWN 后走 RecoverCancel（GetOrderByExchangeID）
// 与 SyncAccount（lookupLocalOrder -> GetOrderByExchangeID）都能被 normalizePaperOrder 正确归一为 CANCELED 并释放预留。
func TestPaperCancelUnknownResolvesViaGetOrderByExchangeID(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "paper_cancel_unknown.db")
	tradeStore, err := store.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })

	fake := newFakeExchange(exchange.MarketTypeSpot)
	seedFixture(t, tradeStore, exchange.MarketTypeSpot, fake.instrument)
	account, err := tradeStore.GetTradingAccountByID(ctx, testAccount)
	require.NoError(t, err)
	paperAdapter := &executionpaper.Adapter{
		Account: account, Store: tradeStore, MarketData: fake, Now: func() time.Time { return testNow },
	}
	_, err = paperAdapter.LoadInstruments(ctx)
	require.NoError(t, err)
	f := buildFixture(tradeStore, path, fake, paperAdapter)

	limit := shared.MustDecimal("40000")
	spec := marketSpec("paper-limit-1", exchange.SideBuy, "0.1")
	spec.Type = exchange.OrderTypeLimit
	spec.FillPolicy = exchange.FillPolicyGTC
	spec.LimitPrice = &limit
	placed := mustPlace(t, f, spec)
	submitted, err := f.orders.Submit(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	require.NotEmpty(t, submitted.ExchangeOrderID)

	// 模拟撤单超时落入 CANCEL_UNKNOWN（带预留未释放）。
	require.NoError(t, f.store.DBForTest().Exec(
		"UPDATE t_trade_orders SET c_state = 'CANCEL_UNKNOWN' WHERE c_order_id = ?", string(placed.ID),
	).Error)

	recovered, err := f.orders.RecoverCancel(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Canceled, recovered.State)
	stored, err := f.store.GetOrder(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, "CANCELED", stored.State)
	require.Equal(t, "0", stored.RemainingReservedQuantity)
}
