package main

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	"github.com/mooyang-code/moox/modules/trade/internal/application/accountsync"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	operatorapp "github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/wiring"
	"github.com/stretchr/testify/require"
)

type fakeSmokeAdapter struct {
	mu             sync.Mutex
	snapshotCalls  []time.Time
	snapshotFn     func(call int) exchange.AccountSnapshot
	placeOrderFn   func(req exchange.OrderRequest) (exchange.Order, error)
	placeCallCount int
	quotePrice     shared.Decimal
}

func (a *fakeSmokeAdapter) Adapter(string) (execution.ExecutionAdapter, error) { return a, nil }
func (a *fakeSmokeAdapter) Ready(string) bool                                  { return true }
func (a *fakeSmokeAdapter) ReadyFor(store.TradingAccountRecord) bool           { return true }
func (a *fakeSmokeAdapter) LatestPrice(_ context.Context, _ string, _ exchange.SymbolKey) (operatorapp.Quote, error) {
	return operatorapp.Quote{Price: a.quotePrice, UpdatedAt: time.Now()}, nil
}
func (a *fakeSmokeAdapter) GetQuote(_ context.Context, _ exchange.SymbolKey) (execution.MarketQuote, error) {
	return execution.MarketQuote{Bid: a.quotePrice, Ask: a.quotePrice, Last: a.quotePrice, SourceTime: time.Now()}, nil
}
func (a *fakeSmokeAdapter) GetReferencePrice(_ context.Context, _ exchange.SymbolKey) (exchange.ReferencePrice, error) {
	return exchange.ReferencePrice{Price: a.quotePrice, UpdatedAt: time.Now()}, nil
}
func (a *fakeSmokeAdapter) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	return nil, nil
}
func (a *fakeSmokeAdapter) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	a.mu.Lock()
	call := len(a.snapshotCalls) + 1
	a.snapshotCalls = append(a.snapshotCalls, time.Now())
	fn := a.snapshotFn
	a.mu.Unlock()
	if fn != nil {
		return fn(call), nil
	}
	return exchange.AccountSnapshot{
		Balances:          []exchange.AssetBalance{{Wallet: exchange.WalletUnified, Asset: "USDT", Total: shared.MustDecimal("1000"), Available: shared.MustDecimal("1000")}},
		Equity:            shared.MustDecimal("1000"),
		AvailableFunds:    shared.MustDecimal("1000"),
		ExchangeUpdatedAt: time.Now(),
		Present:           exchange.AccountSnapshotPresence{Balances: true, Equity: true, AvailableFunds: true},
	}, nil
}
func (a *fakeSmokeAdapter) ListPositionSnapshots(context.Context) ([]exchange.Position, error) {
	return nil, nil
}
func (a *fakeSmokeAdapter) ListOpenOrders(context.Context) ([]exchange.Order, error) {
	return nil, nil
}
func (a *fakeSmokeAdapter) ListRecentFills(context.Context, exchange.SymbolKey, string) ([]exchange.Fill, string, error) {
	return nil, "", nil
}
func (a *fakeSmokeAdapter) PlaceOrder(_ context.Context, req exchange.OrderRequest) (exchange.Order, error) {
	a.mu.Lock()
	a.placeCallCount++
	fn := a.placeOrderFn
	a.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return exchange.Order{
		Market:          req.Market,
		ExchangeSymbol:  req.ExchangeSymbol,
		ClientOrderID:   req.ClientOrderID,
		ExchangeOrderID: "ex-order-1",
		Status:          exchange.OrderStatusOpen,
		Quantity:        req.Quantity,
		UpdatedAt:       time.Now(),
	}, nil
}
func (a *fakeSmokeAdapter) CancelOrder(_ context.Context, req exchange.CancelOrderRequest) (exchange.Order, error) {
	return exchange.Order{Market: req.Symbol.Market, ExchangeSymbol: req.Symbol.Symbol, ExchangeOrderID: req.ExchangeOrderID, ClientOrderID: req.ClientOrderID, Status: exchange.OrderStatusCanceled}, nil
}
func (a *fakeSmokeAdapter) GetOrder(_ context.Context, key exchange.SymbolKey, clientOrderID string) (exchange.Order, error) {
	return exchange.Order{Market: key.Market, ExchangeSymbol: key.Symbol, ClientOrderID: clientOrderID, ExchangeOrderID: "ex-order-1", Status: exchange.OrderStatusOpen}, nil
}
func (a *fakeSmokeAdapter) GetOrderByExchangeID(_ context.Context, key exchange.SymbolKey, exchangeOrderID string) (exchange.Order, error) {
	return exchange.Order{Market: key.Market, ExchangeSymbol: key.Symbol, ExchangeOrderID: exchangeOrderID, Status: exchange.OrderStatusOpen}, nil
}

func newTestLiveHarness(t *testing.T, adapter *fakeSmokeAdapter) *liveHarness {
	t.Helper()
	ctx := context.Background()
	database, err := store.Open(filepath.Join(t.TempDir(), "smoke.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	options := smokeOptions{
		Exchange: exchange.ExchangeOKX, Environment: exchange.AccountEnvironmentTestnet,
		SecretID: "okx-demo", MarketSelection: marketBoth,
		ExchangeSymbol: "BTC-USDT", SwapExchangeSymbol: "BTC-USDT-SWAP",
		MaxNotional: shared.MustDecimal("20"), SwapMaxNotional: shared.MustDecimal("250"),
	}
	identity, err := seedSmokeStore(ctx, database, options)
	require.NoError(t, err)
	require.NoError(t, database.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "okx", Environment: "TESTNET", MarketType: "spot",
			ExchangeSymbol: "BTC-USDT", InstrumentID: "BTC-USDT-SPOT",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			ContractValue: "1", ContractValueAsset: "BTC",
			PriceTick: "0.1", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001",
			Status: "TRADING",
		})
	}))

	accounts := &accountapp.Service{Store: database, SessionState: adapter, Exchanges: newSmokeRegistry()}
	orders := &orderapp.Service{
		Store: database, Adapters: adapter, UnknownLookupWindow: time.Second,
		Validator: orderapp.Validator{
			Accounts:         accounts,
			Instruments:      wiring.InstrumentSource{Store: database},
			Positions:        wiring.PositionSource{Store: database},
			MaxReferenceAge:  time.Minute,
			MaxChildNotional: shared.MustDecimal("250"),
			MaxLeverage:      shared.MustDecimal("20"),
			FeeBufferRate:    shared.MustDecimal("0.002"),
			Quotes:           adapter,
		},
	}
	syncSvc := &accountsync.Service{
		Store: database, Adapters: adapter, SessionState: adapter,
		Fills: &fillreduce.Reducer{Store: database}, Orders: orders,
	}
	syncer := wiring.AccountSyncer{Service: syncSvc}
	orders.Syncer = syncer
	return &liveHarness{
		options: options, identity: identity, store: database,
		sync: syncSvc, orders: orders,
		operator: &operatorapp.Service{
			Exchanges: newSmokeRegistry(), Store: database, Orders: orders, Syncer: syncer, Prices: adapter,
		},
	}
}

func TestEnsureAccountReadyWaitsBetweenSyncPolls(t *testing.T) {
	prev := smokeReadyPollInterval
	smokeReadyPollInterval = 40 * time.Millisecond
	defer func() { smokeReadyPollInterval = prev }()

	base := time.Now()
	var clockMu sync.Mutex
	current := base
	adapter := &fakeSmokeAdapter{
		quotePrice: shared.MustDecimal("100"),
		snapshotFn: func(call int) exchange.AccountSnapshot {
			clockMu.Lock()
			now := current
			// SyncAccount 在调用 GetAccountSnapshot 之前已读取 AccountReadAt；
			// 第 1 次同步的 AccountReadAt=base+2s（仍在水位之前），完成后将时钟推进到 base+10s 供第 2 次同步越过水位。
			if call == 1 {
				current = base.Add(10 * time.Second)
			}
			clockMu.Unlock()
			return exchange.AccountSnapshot{
				Balances:          []exchange.AssetBalance{{Wallet: exchange.WalletUnified, Asset: "USDT", Total: shared.MustDecimal("1000"), Available: shared.MustDecimal("1000")}},
				Equity:            shared.MustDecimal("1000"),
				AvailableFunds:    shared.MustDecimal("1000"),
				ExchangeUpdatedAt: now,
				Present:           exchange.AccountSnapshotPresence{Balances: true, Equity: true, AvailableFunds: true},
			}
		},
	}
	h := newTestLiveHarness(t, adapter)
	h.sync.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// 先模拟私有流推来更新时间戳更晚的余额变化，抬高 BalancePending[UNIFIED]。
	clockMu.Lock()
	current = base.Add(5 * time.Second)
	clockMu.Unlock()
	require.NoError(t, h.sync.ApplyAccountSnapshot(ctx, h.identity.AccountID, exchange.AccountSnapshot{
		Balances:          []exchange.AssetBalance{{Wallet: exchange.WalletUnified, Asset: "USDT", Total: shared.MustDecimal("990"), Available: shared.MustDecimal("990")}},
		ExchangeUpdatedAt: base.Add(5 * time.Second),
		Present:           exchange.AccountSnapshotPresence{Balances: true},
	}))
	// 第 1 次同步时本地时钟回拨到水位之前，使首轮同步保持 BalancePending（Ready=false），第 2 次同步再越过水位恢复 Ready=true。
	clockMu.Lock()
	current = base.Add(2 * time.Second)
	clockMu.Unlock()

	require.NoError(t, h.ensureAccountReady(ctx))
	require.Len(t, adapter.snapshotCalls, 2, "首次未就绪后不得无间隔连续同步，应在轮询间隔后同步第二次并就绪")
	require.GreaterOrEqual(t, adapter.snapshotCalls[1].Sub(adapter.snapshotCalls[0]), 25*time.Millisecond)
}

func TestPlaceOrderReadyRecoversFromTransientDeferredSubmission(t *testing.T) {
	prev := smokeReadyPollInterval
	smokeReadyPollInterval = 20 * time.Millisecond
	defer func() { smokeReadyPollInterval = prev }()

	base := time.Now()
	var clockMu sync.Mutex
	current := base.Add(2 * time.Second)
	adapter := &fakeSmokeAdapter{
		quotePrice: shared.MustDecimal("100"),
		snapshotFn: func(call int) exchange.AccountSnapshot {
			// 第 1 次同步（operator.PlaceOrder 内部 cancelLogicalAccountOrders）的 AccountReadAt 在水位之前，
			// 使账户在 Orders.Submit 前保持 !Ready，从而复现 takeover 延迟受理（err == nil 且 ExchangeOrderID == ""）。
			// 第 1 次快照返回后将时钟推进到水位之后，第 2 次同步（placeOrderReady 重试里的 ensureAccountReady）恢复 Ready=true。
			clockMu.Lock()
			now := current
			if call == 1 {
				current = base.Add(10 * time.Second)
			}
			clockMu.Unlock()
			return exchange.AccountSnapshot{
				Balances:          []exchange.AssetBalance{{Wallet: exchange.WalletUnified, Asset: "USDT", Total: shared.MustDecimal("1000"), Available: shared.MustDecimal("1000")}},
				Equity:            shared.MustDecimal("1000"),
				AvailableFunds:    shared.MustDecimal("1000"),
				ExchangeUpdatedAt: now,
				Present:           exchange.AccountSnapshotPresence{Balances: true, Equity: true, AvailableFunds: true},
			}
		},
	}
	h := newTestLiveHarness(t, adapter)
	h.sync.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// 抬高 BalancePending 水位到 base+5s，再把 c_ready 临时标为 true 以跳过 placeOrderReady 首轮前置同步，
	// 从而精准命中 operator.PlaceOrder 内部同步后变 !Ready 的竞态窗口。
	clockMu.Lock()
	current = base.Add(5 * time.Second)
	clockMu.Unlock()
	require.NoError(t, h.sync.ApplyAccountSnapshot(ctx, h.identity.AccountID, exchange.AccountSnapshot{
		Balances:          []exchange.AssetBalance{{Wallet: exchange.WalletUnified, Asset: "USDT", Total: shared.MustDecimal("990"), Available: shared.MustDecimal("990")}},
		ExchangeUpdatedAt: base.Add(5 * time.Second),
		Present:           exchange.AccountSnapshotPresence{Balances: true},
	}))
	clockMu.Lock()
	current = base.Add(2 * time.Second)
	clockMu.Unlock()
	require.NoError(t, h.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountReadiness(smokeSpaceID, h.identity.AccountID, true, base.UnixMilli(), "")
	}))

	price := shared.MustDecimal("90")
	result, err := h.placeOrderReady(ctx, operatorapp.ManualOrderCommand{
		SpaceID: smokeSpaceID, ActionID: "act-retry-1", LogicalAccountID: h.identity.LogicalAccountID,
		TradingAccountID: h.identity.AccountID, ClientOrderID: "cidretry1", InstrumentID: "BTC-USDT-SPOT",
		Type: exchange.OrderTypeLimit, FillPolicy: exchange.FillPolicyGTC,
		Side: exchange.SideBuy, Quantity: shared.MustDecimal("0.1"), LimitPrice: &price,
		Reason: "deferred retry test",
	})
	require.NoError(t, err)
	require.Equal(t, "ex-order-1", result.Order.ExchangeOrderID)
	require.Equal(t, 1, adapter.placeCallCount, "延迟受理重试后只向交易所提交一次")
}

func TestPlaceOrderReadyFailsFastWhenOrderStaysDeferred(t *testing.T) {
	prev := smokeReadyPollInterval
	smokeReadyPollInterval = 5 * time.Millisecond
	defer func() { smokeReadyPollInterval = prev }()

	base := time.Now()
	var clockMu sync.Mutex
	current := base.Add(2 * time.Second)
	var h *liveHarness
	adapter := &fakeSmokeAdapter{
		quotePrice: shared.MustDecimal("100"),
		snapshotFn: func(int) exchange.AccountSnapshot {
			clockMu.Lock()
			now := current
			clockMu.Unlock()
			return exchange.AccountSnapshot{
				Balances:          []exchange.AssetBalance{{Wallet: exchange.WalletUnified, Asset: "USDT", Total: shared.MustDecimal("1000"), Available: shared.MustDecimal("1000")}},
				Equity:            shared.MustDecimal("1000"),
				AvailableFunds:    shared.MustDecimal("1000"),
				ExchangeUpdatedAt: now,
				Present:           exchange.AccountSnapshotPresence{Balances: true, Equity: true, AvailableFunds: true},
			}
		},
	}
	h = newTestLiveHarness(t, adapter)
	h.sync.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	// 使用很短的上下文模拟余额长期未追上水位：placeOrderReady 必须快速返回错误而不是返回 err==nil 且无 ExchangeOrderID。
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	clockMu.Lock()
	current = base.Add(5 * time.Second)
	clockMu.Unlock()
	require.NoError(t, h.sync.ApplyAccountSnapshot(ctx, h.identity.AccountID, exchange.AccountSnapshot{
		Balances:          []exchange.AssetBalance{{Wallet: exchange.WalletUnified, Asset: "USDT", Total: shared.MustDecimal("990"), Available: shared.MustDecimal("990")}},
		ExchangeUpdatedAt: base.Add(5 * time.Second),
		Present:           exchange.AccountSnapshotPresence{Balances: true},
	}))
	clockMu.Lock()
	current = base.Add(2 * time.Second)
	clockMu.Unlock()
	require.NoError(t, h.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountReadiness(smokeSpaceID, h.identity.AccountID, true, base.UnixMilli(), "")
	}))

	price := shared.MustDecimal("90")
	_, err := h.placeOrderReady(ctx, operatorapp.ManualOrderCommand{
		SpaceID: smokeSpaceID, ActionID: "act-stuck-pending", LogicalAccountID: h.identity.LogicalAccountID,
		TradingAccountID: h.identity.AccountID, ClientOrderID: "cidstuck1", InstrumentID: "BTC-USDT-SPOT",
		Type: exchange.OrderTypeLimit, FillPolicy: exchange.FillPolicyGTC,
		Side: exchange.SideBuy, Quantity: shared.MustDecimal("0.1"), LimitPrice: &price,
		Reason: "stuck deferred test",
	})
	require.Error(t, err)
	require.Equal(t, 0, adapter.placeCallCount, "账户一直未就绪时不得盲发交易所")
}
