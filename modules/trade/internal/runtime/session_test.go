package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/execution/adaptertest"

	"github.com/mooyang-code/moox/modules/trade/internal/application/accountsync"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

type sessionAdapterSource struct {
	adapter execution.ExecutionAdapter
}

func (s sessionAdapterSource) Adapter(string) (execution.ExecutionAdapter, error) {
	return s.adapter, nil
}

type scriptedSessionAdapter struct {
	adaptertest.Stub
	mu               sync.Mutex
	calls            []string
	disconnect       chan error
	loadStarted      chan struct{}
	loadRelease      chan struct{}
	positionBuffered chan struct{}
}

func (a *scriptedSessionAdapter) record(call string) {
	a.mu.Lock()
	a.calls = append(a.calls, call)
	a.mu.Unlock()
}

func (a *scriptedSessionAdapter) callSnapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls...)
}

func (*scriptedSessionAdapter) Exchange() exchange.Exchange {
	return exchange.ExchangeBinance
}
func (a *scriptedSessionAdapter) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	a.record("LoadInstruments")
	if a.loadStarted != nil {
		close(a.loadStarted)
		<-a.loadRelease
	}
	return []exchange.Instrument{{
		Exchange: exchange.ExchangeBinance, MarketType: exchange.MarketTypeSwap,
		ExchangeSymbol: "BTC-USDT", InstrumentID: "BTCUSDT",
		BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
		Linear: true, ContractValue: shared.MustDecimal("0.1"),
		ContractValueAsset: "BTC", ExchangeQuantityStep: shared.MustDecimal("1"),
		MinExchangeQuantity: shared.MustDecimal("1"),
		PriceTick:           shared.MustDecimal("0.1"), Status: "TRADING",
		ExchangeUpdatedAt: time.UnixMilli(1_000),
	}}, nil
}

func (*scriptedSessionAdapter) GetQuote(context.Context, exchange.SymbolKey) (execution.MarketQuote, error) {
	return execution.MarketQuote{Last: shared.MustDecimal("100"), SourceTime: time.UnixMilli(2_000)}, nil
}

func TestExchangeSessionNeverBecomesReadyAfterDisconnectDuringStartup(t *testing.T) {
	tradeStore := openRuntimeStore(t)
	account := seedRuntimeAccount(t, tradeStore)
	adapter := &scriptedSessionAdapter{
		disconnect:  make(chan error, 1),
		loadStarted: make(chan struct{}),
		loadRelease: make(chan struct{}),
	}
	session := &ExchangeSession{
		Account: account,
		Adapter: adapter,
		Sync: &accountsync.Service{
			Store: tradeStore, Adapters: sessionAdapterSource{adapter: adapter},
			Fills: &fillreduce.Reducer{Store: tradeStore},
		},
	}
	done := make(chan error, 1)
	go func() { done <- session.Run(context.Background()) }()
	<-adapter.loadStarted
	disconnectErr := errors.New("startup disconnect")
	adapter.disconnect <- disconnectErr
	require.Never(t, session.Ready, 100*time.Millisecond, 10*time.Millisecond)
	close(adapter.loadRelease)
	require.ErrorIs(t, <-done, disconnectErr)
	require.False(t, session.Ready())
	stored, err := tradeStore.GetTradingAccountByID(context.Background(), "account-1")
	require.NoError(t, err)
	require.False(t, stored.Ready)
}
func (a *scriptedSessionAdapter) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	a.record("GetAccountSnapshot")
	return exchange.AccountSnapshot{
		AvailableFunds:    shared.MustDecimal("1000"),
		ExchangeUpdatedAt: time.UnixMilli(2_000),
	}, nil
}
func (a *scriptedSessionAdapter) ListPositionSnapshots(context.Context) ([]exchange.Position, error) {
	a.record("ListPositionSnapshots")
	return nil, nil
}
func (a *scriptedSessionAdapter) ListOpenOrders(context.Context) ([]exchange.Order, error) {
	a.record("ListOpenOrders")
	return nil, nil
}
func (a *scriptedSessionAdapter) ListRecentFills(
	context.Context,
	exchange.SymbolKey,
	string,
) ([]exchange.Fill, string, error) {
	a.record("ListRecentFills")
	return nil, "9", nil
}
func (*scriptedSessionAdapter) GetOrder(context.Context, exchange.SymbolKey, string) (exchange.Order, error) {
	return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound}
}
func (*scriptedSessionAdapter) PlaceOrder(context.Context, exchange.OrderRequest) (exchange.Order, error) {
	return exchange.Order{}, nil
}
func (*scriptedSessionAdapter) CancelOrder(context.Context, exchange.CancelOrderRequest) (exchange.Order, error) {
	return exchange.Order{}, nil
}
func (a *scriptedSessionAdapter) SetLeverage(
	context.Context,
	exchange.SymbolKey,
	shared.Decimal,
) error {
	a.record("SetLeverage")
	return nil
}
func (a *scriptedSessionAdapter) SetMarginMode(
	ctx context.Context,
	_ exchange.SymbolKey,
	_ exchange.MarginMode,
) error {
	a.record("SetMarginMode")
	if a.positionBuffered != nil {
		select {
		case <-a.positionBuffered:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
func (a *scriptedSessionAdapter) Subscribe(
	ctx context.Context,
	handler execution.AccountEventHandler,
) error {
	a.record("Subscribe")
	handler.OnSubscribed()
	if err := handler.OnPosition(ctx, exchange.Position{Market: exchange.MarketTypeSwap,
		ExchangeSymbol: "BTC-USDT", PositionSide: exchange.PositionSideNet,
		SignedQuantity: shared.MustDecimal("0.25"),
		EntryPrice:     shared.MustDecimal("100"), MarkPrice: shared.MustDecimal("101"),
		Leverage: shared.MustDecimal("5"), MarginMode: exchange.MarginModeCross,
		ExchangeUpdatedAt: time.UnixMilli(2_500),
	}); err != nil {
		return err
	}
	if a.positionBuffered != nil {
		close(a.positionBuffered)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-a.disconnect:
		return err
	}
}

func TestExchangeSessionStartsInExactOrderBuffersThenClearsReadyOnDisconnect(
	t *testing.T,
) {
	tradeStore := openRuntimeStore(t)
	account := seedRuntimeAccount(t, tradeStore)
	adapter := &scriptedSessionAdapter{
		disconnect: make(chan error, 1), positionBuffered: make(chan struct{}),
	}
	syncService := &accountsync.Service{
		Store: tradeStore, Adapters: sessionAdapterSource{adapter: adapter},
		Fills: &fillreduce.Reducer{Store: tradeStore},
		// 生产环境里同步服务的会话状态由 Manager 提供；激活前缓冲的持仓事件会让持久化状态等待排队的完整同步确认。
		SessionState: readySessionState(true),
	}
	session := &ExchangeSession{
		Account: account, Adapter: adapter, Sync: syncService,
		SyncInterval: time.Hour,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Error("session did not stop before store cleanup")
		}
	})
	go func() {
		defer close(stopped)
		done <- session.Run(ctx)
	}()

	require.Eventually(t, session.Ready, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return len(adapter.callSnapshot()) >= 7
	}, 2*time.Second, 10*time.Millisecond)
	// 缓冲的持仓事件只关闭准入，防抖后触发轻量同步：只读持仓和账户，不读全部挂单。
	require.Equal(t, []string{
		"LoadInstruments",
		"Subscribe",
		"GetAccountSnapshot",
		"ListPositionSnapshots",
		"ListOpenOrders",
		"ListPositionSnapshots",
		"GetAccountSnapshot",
	}, adapter.callSnapshot())
	// 激活前缓冲的持仓事件在 READY 交接时才应用，应用期间持久化状态会短暂回到未就绪、等完整同步确认后再就绪：
	// session.Ready() 为真时库里的就绪位可能还没落定，要等它稳定为真。
	require.Eventually(t, func() bool {
		stored, err := tradeStore.GetTradingAccountByID(context.Background(), "account-1")
		return err == nil && stored.Ready
	}, 2*time.Second, 10*time.Millisecond)
	var positionRows int64
	require.NoError(t, tradeStore.DBForTest().Raw(`
		SELECT COUNT(*) FROM t_trading_positions
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_exchange_symbol = ?
	`, "space-1", "account-1", "BTC-USDT").Scan(&positionRows).Error)
	require.Zero(t, positionRows, "持仓事件不写持仓，数量只由成交投影和 REST 决定")

	disconnectErr := errors.New("private stream disconnected")
	adapter.disconnect <- disconnectErr
	require.ErrorIs(t, <-done, disconnectErr)
	require.False(t, session.Ready())
	stored, err := tradeStore.GetTradingAccountByID(context.Background(), "account-1")
	require.NoError(t, err)
	require.False(t, stored.Ready)
	require.Contains(t, stored.LastError, "private stream disconnected")
}

func TestSessionHandlerActivationDrainsEventsBeforeReadyHandoff(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	applied := make(chan struct{}, 1)
	handler := newSessionHandler(func(context.Context, privateEvent) error {
		applied <- struct{}{}
		return nil
	})
	require.NoError(t, handler.activate(context.Background(), func() error {
		close(started)
		<-release
		return nil
	}))
	require.NoError(t, handler.handle(context.Background(), privateEvent{}))
	activateDone := make(chan error, 1)
	go func() { activateDone <- handler.finishActivation(context.Background()) }()
	<-started
	select {
	case <-applied:
	default:
		t.Fatal("pre-ready event must apply before readiness persistence")
	}
	eventDone := make(chan error, 1)
	go func() { eventDone <- handler.handle(context.Background(), privateEvent{}) }()
	select {
	case <-eventDone:
		t.Fatal("new event must wait for readiness persistence")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-activateDone)
	select {
	case <-applied:
	case <-time.After(time.Second):
		t.Fatal("activation did not apply the buffered event")
	}
	require.NoError(t, <-eventDone)
}

func TestSessionHandlerPersistsReadyAfterLateBufferedPosition(t *testing.T) {
	ctx := context.Background()
	tradeStore := openRuntimeStore(t)
	account := seedRuntimeAccount(t, tradeStore)
	adapter := &scriptedSessionAdapter{}
	session := &ExchangeSession{
		Account: account,
		Sync: &accountsync.Service{
			Store: tradeStore, Adapters: sessionAdapterSource{adapter: adapter},
			Fills: &fillreduce.Reducer{Store: tradeStore},
		},
	}
	handler := newSessionHandler(session.applyEvent)
	require.NoError(t, handler.activate(ctx, func() error {
		return session.Sync.SetReady(ctx, account.TradingAccountID, true, nil)
	}))
	// This event arrives after the initial activation pass but before its final
	// gate closes, exactly the handoff window between Run's two calls.
	require.NoError(t, handler.OnPosition(ctx, exchange.Position{Market: exchange.MarketTypeSwap,
		ExchangeSymbol: "BTC-USDT", PositionSide: exchange.PositionSideNet,
		SignedQuantity: shared.MustDecimal("0.25"),
		EntryPrice:     shared.MustDecimal("100"), MarkPrice: shared.MustDecimal("101"),
		Leverage: shared.MustDecimal("5"), MarginMode: exchange.MarginModeCross,
		ExchangeUpdatedAt: time.UnixMilli(2_500),
	}))
	require.NoError(t, handler.finishActivation(ctx))
	session.ready.Store(true)
	require.True(t, session.Ready())
	stored, err := tradeStore.GetTradingAccountByID(ctx, account.TradingAccountID)
	require.NoError(t, err)
	require.False(t, stored.Ready, "激活前缓冲的持仓事件已使持久化状态进入等待完整同步，激活不能把它写回就绪")
	session.Sync.SessionState = readySessionState(true)
	_, err = session.Sync.SyncAccount(ctx, account.TradingAccountID)
	require.NoError(t, err)
	stored, err = tradeStore.GetTradingAccountByID(ctx, account.TradingAccountID)
	require.NoError(t, err)
	require.True(t, stored.Ready, "排队的完整同步确认后恢复就绪")
}

func TestSessionHandlerReadinessFailureReleasesEventGate(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	callbackErr := errors.New("readiness write failed")
	handler := newSessionHandler(func(context.Context, privateEvent) error { return nil })
	require.NoError(t, handler.activate(ctx, func() error {
		close(started)
		<-release
		return callbackErr
	}))
	done := make(chan error, 1)
	go func() { done <- handler.finishActivation(ctx) }()
	<-started
	eventDone := make(chan error, 1)
	go func() { eventDone <- handler.handle(ctx, privateEvent{}) }()
	close(release)
	require.ErrorIs(t, <-done, callbackErr)
	select {
	case err := <-eventDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("readiness failure left event admission blocked")
	}
}

func TestSessionHandlerPostActivationPositionRequiresFullSync(t *testing.T) {
	ctx := context.Background()
	tradeStore := openRuntimeStore(t)
	account := seedRuntimeAccount(t, tradeStore)
	adapter := &scriptedSessionAdapter{}
	session := &ExchangeSession{Account: account}
	manager := &Manager{sessions: map[string]*managedEntry{
		account.TradingAccountID: {session: session},
	}}
	session.Sync = &accountsync.Service{
		Store: tradeStore, Adapters: sessionAdapterSource{adapter: adapter},
		Fills: &fillreduce.Reducer{Store: tradeStore}, SessionState: manager,
	}
	handler := newSessionHandler(session.applyEvent)
	require.NoError(t, handler.activate(ctx, func() error {
		return session.Sync.SetReady(ctx, account.TradingAccountID, true, nil)
	}))
	require.NoError(t, handler.finishActivation(ctx))
	session.ready.Store(true)
	require.NoError(t, handler.OnPosition(ctx, exchange.Position{Market: exchange.MarketTypeSwap,
		ExchangeSymbol: "BTC-USDT", PositionSide: exchange.PositionSideNet,
		SignedQuantity: shared.MustDecimal("0.25"),
		EntryPrice:     shared.MustDecimal("100"), MarkPrice: shared.MustDecimal("101"),
		Leverage: shared.MustDecimal("5"), MarginMode: exchange.MarginModeCross,
		ExchangeUpdatedAt: time.UnixMilli(2_500),
	}))
	stored, err := tradeStore.GetTradingAccountByID(ctx, account.TradingAccountID)
	require.NoError(t, err)
	require.False(t, stored.Ready, "post-activation private position requires full sync")
	require.True(t, manager.Ready(account.TradingAccountID))
	_, err = session.Sync.SyncAccount(ctx, account.TradingAccountID)
	require.NoError(t, err)
	stored, err = tradeStore.GetTradingAccountByID(ctx, account.TradingAccountID)
	require.NoError(t, err)
	require.True(t, stored.Ready, "full sync must recover readiness from the running session")
}

func openRuntimeStore(t *testing.T) *store.Store {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })
	return tradeStore
}

func seedRuntimeAccount(
	t *testing.T,
	tradeStore *store.Store,
) store.TradingAccountRecord {
	t.Helper()
	account := store.TradingAccountRecord{
		SpaceID: "space-1", TradingAccountID: "account-1", Name: "main",
		Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "LIVE",
		Environment:        "TESTNET",
		CredentialSecretID: "secret-1", SettlementAsset: "USDT",
		MarginMode: "CROSS", Status: "ENABLED",
		LeverageSettings: store.LeverageSettings{store.DefaultLeverageKey: "5"},
	}
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.CreateTradingAccount(account)
	}))
	return account
}

type readySessionState bool

func (s readySessionState) Ready(string) bool { return bool(s) }

// 激活前只缓冲了私有余额事件（没有成交或持仓）：余额事件只合并了部分字段，激活同样不能把持久化就绪写回 true。
func TestSessionHandlerKeepsAdmissionClosedAfterBufferedAccountEvent(t *testing.T) {
	ctx := context.Background()
	tradeStore := openRuntimeStore(t)
	account := seedRuntimeAccount(t, tradeStore)
	session := &ExchangeSession{
		Account: account,
		Sync: &accountsync.Service{
			Store: tradeStore, Adapters: sessionAdapterSource{adapter: &scriptedSessionAdapter{}},
			Fills: &fillreduce.Reducer{Store: tradeStore},
		},
	}
	handler := newSessionHandler(session.applyEvent)
	require.NoError(t, handler.activate(ctx, func() error {
		return session.Sync.SetReady(ctx, account.TradingAccountID, true, nil)
	}))
	require.NoError(t, handler.OnAccountSnapshot(ctx, exchange.AccountSnapshot{
		AvailableFunds: shared.MustDecimal("100"), ExchangeUpdatedAt: time.UnixMilli(2_500),
		Present: exchange.AccountSnapshotPresence{AvailableFunds: true},
	}))
	require.NoError(t, handler.finishActivation(ctx))
	stored, err := tradeStore.GetTradingAccountByID(ctx, account.TradingAccountID)
	require.NoError(t, err)
	require.False(t, stored.Ready, "缓冲的私有余额事件在完整同步前不得恢复准入")
	require.Equal(t, map[string]int64{"FUTURES": 2_500}, stored.BalancePending)
}

func TestSessionSetsSymbolConfigOnceUntilForgotten(t *testing.T) {
	account := store.TradingAccountRecord{ExecutionMode: string(exchange.ExecutionModeLive)}
	scripted := &scriptedSessionAdapter{disconnect: make(chan error, 1)}
	session := &ExchangeSession{Account: account, Adapter: scripted}
	leverage := shared.MustDecimal("3")
	ctx := context.Background()

	require.NoError(t, session.EnsureSymbolConfig(ctx, exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), leverage))
	require.NoError(t, session.EnsureSymbolConfig(ctx, exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), leverage))
	require.Equal(t, []string{"SetMarginMode", "SetLeverage"}, scripted.callSnapshot())

	session.ForgetSymbolConfig(exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"))
	require.NoError(t, session.EnsureSymbolConfig(ctx, exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), leverage))
	require.Len(t, scripted.callSnapshot(), 4)

	session.ForgetAllSymbolConfigs()
	require.NoError(t, session.EnsureSymbolConfig(ctx, exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), leverage))
	require.Len(t, scripted.callSnapshot(), 6)
}

func TestPaperSessionSkipsSymbolConfig(t *testing.T) {
	scripted := &scriptedSessionAdapter{disconnect: make(chan error, 1)}
	session := &ExchangeSession{
		Account: store.TradingAccountRecord{ExecutionMode: string(exchange.ExecutionModePaper)}, Adapter: scripted,
	}
	require.NoError(t, session.EnsureSymbolConfig(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), shared.MustDecimal("3")))
	require.Empty(t, scripted.callSnapshot())
}

// goneFillsSessionAdapter 模拟有一个已下架标的的交易所：查它的成交回“标的不存在”，其余照常；私有流只订阅、不推事件。
type goneFillsSessionAdapter struct {
	*scriptedSessionAdapter
}

func (a goneFillsSessionAdapter) ListRecentFills(
	_ context.Context,
	key exchange.SymbolKey,
	cursor string,
) ([]exchange.Fill, string, error) {
	if key.Symbol == "DEAD-USDT" {
		return nil, cursor, &exchange.Error{
			Kind: exchange.ErrorRejected, HTTPStatus: 400, Code: exchange.CodeBinanceInvalidSymbol,
		}
	}
	return nil, "9", nil
}

func (a goneFillsSessionAdapter) Subscribe(ctx context.Context, handler execution.AccountEventHandler) error {
	handler.OnSubscribed()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-a.disconnect:
		return err
	}
}

// 账户里留着一笔已下架标的的未结束订单，还带着成交缺口：会话启动拉成交时交易所回“标的不存在”，
// 不能因此断开（否则每次重连都撞同一个错，会话永远起不来）。要和账户同步一样跳过这个标的、
// 保留它的成交游标、收掉补不上的成交缺口，账户照常就绪。
func TestExchangeSessionStartsWithDelistedInstrumentOrder(t *testing.T) {
	tradeStore := openRuntimeStore(t)
	account := seedRuntimeAccount(t, tradeStore)
	ctx, cancel := context.WithCancel(context.Background())
	limit := "1"
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", Environment: "TESTNET", MarketType: "swap", ExchangeSymbol: "DEAD-USDT",
			InstrumentID: "DEADUSDT", BaseAsset: "DEAD", QuoteAsset: "USDT",
			SettlementAsset: "USDT", Linear: true, ContractValue: "1",
			ContractValueAsset: "DEAD", ExchangeQuantityStep: "1",
			MinExchangeQuantity: "1", PriceTick: "0.1", Status: "TRADING",
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical", Environment: "TESTNET",
			SettlementAsset: "USDT", PauseReason: "test",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-1", Enabled: true,
		}); err != nil {
			return err
		}
		if err := tx.CreateOrder(store.OrderRecord{
			SpaceID: "space-1", OrderID: "gone-open", TradingAccountID: "account-1", ClientOrderID: "gone-open-client",
			ExchangeOrderID: "7", MarketType: "swap", ExchangeSymbol: "DEAD-USDT", OrderType: "LIMIT",
			TimeInForce: "GTC", Side: "SELL", PositionSide: "NET", Quantity: "2", LimitPrice: &limit,
			ReferencePrice: "1", ReferencePriceAt: 1_000, ReduceOnly: true, OwnerType: "OPERATOR", OwnerID: "delist-1",
			LogicalAccountID: "logical-1", State: "OPEN", FilledQuantity: "0", ReservedAsset: "USDT",
			ReservedQuantity: "5", RemainingReservedQuantity: "5", SubmittedAt: time.Now().UnixMilli(), Version: 1,
		}); err != nil {
			return err
		}
		return tx.UpdateTradingAccountFacts(
			"space-1", "account-1", store.FillCursors{"swap:DEAD-USDT": "41"}, account.Snapshot, 1, 1,
		)
	}))
	adapter := goneFillsSessionAdapter{&scriptedSessionAdapter{disconnect: make(chan error, 1)}}
	syncService := &accountsync.Service{
		Store: tradeStore, Adapters: sessionAdapterSource{adapter: adapter},
		Fills: &fillreduce.Reducer{Store: tradeStore}, SessionState: readySessionState(true),
	}
	// 订单更新报了部分成交、明细没入账：留下成交缺口，标的下架后再也补不上。
	orderLimit := shared.MustDecimal("1")
	require.NoError(t, syncService.ApplyOrder(ctx, "account-1", exchange.Order{
		Market: exchange.MarketTypeSwap, ExchangeSymbol: "DEAD-USDT", ClientOrderID: "gone-open-client",
		ExchangeOrderID: "7", OrderType: exchange.OrderTypeLimit, Side: exchange.SideSell,
		PositionSide: exchange.PositionSideNet, Quantity: shared.MustDecimal("2"), LimitPrice: &orderLimit,
		FilledQuantity: shared.MustDecimal("1"), Status: exchange.OrderStatusPartiallyFilled,
		CreatedAt: time.UnixMilli(1_000), UpdatedAt: time.UnixMilli(1_500),
	}))
	gaps, err := tradeStore.CountOrdersWithFillGap(ctx, "space-1", "account-1")
	require.NoError(t, err)
	require.Equal(t, 1, gaps, "前提：下架标的的单带着成交缺口")

	session := &ExchangeSession{
		Account: account, Adapter: adapter, Sync: syncService, SyncInterval: time.Hour,
	}
	done := make(chan error, 1)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("session did not stop before store cleanup")
		}
	})
	go func() { done <- session.Run(ctx) }()

	require.Eventually(t, func() bool {
		select {
		case runErr := <-done:
			done <- runErr
			t.Errorf("会话启动时断开了：%v", runErr)
			return true
		default:
			return session.Ready()
		}
	}, 2*time.Second, 10*time.Millisecond)
	require.True(t, session.Ready())
	stored, err := tradeStore.GetTradingAccountByID(context.Background(), "account-1")
	require.NoError(t, err)
	require.True(t, stored.Ready, "缺口收掉后账户要就绪：%s", stored.LastError)
	require.Equal(t, "41", stored.FillCursors["swap:DEAD-USDT"], "下架标的的成交游标原样保留")
	gaps, err = tradeStore.CountOrdersWithFillGap(context.Background(), "space-1", "account-1")
	require.NoError(t, err)
	require.Zero(t, gaps)
}

func TestPersistInstrumentsGuardsZeroExchangeUpdatedAt(t *testing.T) {
	ctx := context.Background()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })

	account := store.TradingAccountRecord{
		SpaceID: "space-1", TradingAccountID: "acc-inst-zero", Name: "paper",
		Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
		Environment: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED",
	}
	session := &ExchangeSession{Account: account, Sync: &accountsync.Service{Store: tradeStore}}
	require.NoError(t, session.persistInstruments(ctx, []exchange.Instrument{{
		Exchange: exchange.ExchangeBinance, MarketType: exchange.MarketTypeSwap,
		ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
		BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
		Linear: true, ContractValue: shared.MustDecimal("1"), ContractValueAsset: "BTC",
		ExchangeQuantityStep: shared.MustDecimal("0.001"), MinExchangeQuantity: shared.MustDecimal("0.001"),
		PriceTick: shared.MustDecimal("0.1"), MinNotional: shared.MustDecimal("5"),
		Status: "TRADING", ExchangeUpdatedAt: time.Time{},
	}}))

	rec, err := tradeStore.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "BTCUSDT")
	require.NoError(t, err)
	require.Zero(t, rec.ExchangeUpdatedAt, "零值 ExchangeUpdatedAt 不得写成 -62135596800000")
}

// OKX 下架合约后会直接从全量列表移除：persistInstruments 必须将其标为 DELISTED（保留行不删）；
// 若未来重新上市回到列表，再自动恢复为 live。
func TestPersistInstrumentsRetiresDisappearedOKXInstrumentsAndRecoversOnRelist(t *testing.T) {
	ctx := context.Background()
	tradeStore := openRuntimeStore(t)
	account := store.TradingAccountRecord{
		SpaceID: "space-1", TradingAccountID: "acc-okx-paper", Name: "okx-paper",
		Exchange: "okx", Markets: []string{"swap"}, ExecutionMode: "PAPER",
		Environment: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED",
	}
	session := &ExchangeSession{Account: account, Sync: &accountsync.Service{Store: tradeStore}}
	makeSwap := func(symbol, base string, at time.Time) exchange.Instrument {
		return exchange.Instrument{
			Exchange: exchange.ExchangeOKX, MarketType: exchange.MarketTypeSwap,
			ExchangeSymbol: symbol, InstrumentID: symbol,
			BaseAsset: base, QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: shared.MustDecimal("10"), ContractValueAsset: base,
			ExchangeQuantityStep: shared.MustDecimal("1"), MinExchangeQuantity: shared.MustDecimal("1"),
			PriceTick: shared.MustDecimal("0.0001"), Status: exchange.StatusLive,
			ExchangeUpdatedAt: at,
		}
	}

	t1 := time.UnixMilli(10_000).UTC()
	require.NoError(t, session.persistInstruments(ctx, []exchange.Instrument{
		makeSwap("BTC-USDT-SWAP", "BTC", t1),
		makeSwap("PNUT-USDT-SWAP", "PNUT", t1),
	}))

	// 下一轮全量刷新不再返回 PNUT-USDT-SWAP。
	t2 := time.UnixMilli(20_000).UTC()
	require.NoError(t, session.persistInstruments(ctx, []exchange.Instrument{
		makeSwap("BTC-USDT-SWAP", "BTC", t2),
	}))

	pnut, err := tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, pnut.Status)
	require.Equal(t, t2.UnixMilli(), pnut.ExchangeUpdatedAt)

	btc, err := tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "BTC-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, btc.Status)

	// 重新出现在全量列表里时自动恢复为 live。
	t3 := time.UnixMilli(30_000).UTC()
	require.NoError(t, session.persistInstruments(ctx, []exchange.Instrument{
		makeSwap("BTC-USDT-SWAP", "BTC", t3),
		makeSwap("PNUT-USDT-SWAP", "PNUT", t3),
	}))
	pnut, err = tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, pnut.Status)
}

// 内容不全的标的不更新、也不当成下架；新出现的不全标的不入库；同一次刷新里真正消失的照常标为下架。
func TestPersistInstrumentsKeepsMalformedInstruments(t *testing.T) {
	ctx := context.Background()
	tradeStore := openRuntimeStore(t)
	session := &ExchangeSession{Account: store.TradingAccountRecord{
		SpaceID: "space-1", TradingAccountID: "acc", Exchange: "okx", Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER",
	}, Sync: &accountsync.Service{Store: tradeStore}}
	complete := func(symbol, base string) exchange.Instrument {
		return exchange.Instrument{
			Exchange: exchange.ExchangeOKX, MarketType: exchange.MarketTypeSwap, ExchangeSymbol: symbol, InstrumentID: symbol,
			BaseAsset: base, QuoteAsset: "USDT", SettlementAsset: "USDT", Linear: true, ContractValue: shared.MustDecimal("10"), ContractValueAsset: base,
			ExchangeQuantityStep: shared.MustDecimal("1"), MinExchangeQuantity: shared.MustDecimal("1"),
			PriceTick: shared.MustDecimal("0.1"), Status: exchange.StatusLive, ExchangeUpdatedAt: time.UnixMilli(10_000),
		}
	}
	malformed := func(symbol string) exchange.Instrument {
		return exchange.Instrument{Exchange: exchange.ExchangeOKX, MarketType: exchange.MarketTypeSwap, ExchangeSymbol: symbol, Malformed: true}
	}
	require.NoError(t, session.persistInstruments(ctx, []exchange.Instrument{complete("BTC-USDT-SWAP", "BTC"), complete("ETH-USDT-SWAP", "ETH"), complete("OLD-USDT-SWAP", "OLD")}))
	require.NoError(t, session.persistInstruments(ctx, []exchange.Instrument{complete("BTC-USDT-SWAP", "BTC"), malformed("ETH-USDT-SWAP"), malformed("NEW-USDT-SWAP")}))

	eth, err := tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "ETH-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, eth.Status, "不全的不当成下架")
	require.Equal(t, "0.1", eth.PriceTick, "沿用旧规则")
	old, err := tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "OLD-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, old.Status)
	_, err = tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "NEW-USDT-SWAP")
	require.Error(t, err)
}

type partialMarketStub struct {
	scriptedSessionAdapter
	partial exchange.MarketType
}

func (p *partialMarketStub) IsPartialInstrumentMarket(market exchange.MarketType) bool {
	return market == p.partial
}

// 币安统一账户现货只返回支持杠杆的子集：持久化时不对该子集市场把缺失标的标成 DELISTED，
// 但对同账户的全量永续市场仍正常收敛下架标的。
func TestPersistInstrumentsSkipsRetirementForPartialMarketAdapter(t *testing.T) {
	ctx := context.Background()
	tradeStore := openRuntimeStore(t)
	account := store.TradingAccountRecord{
		SpaceID: "space-1", TradingAccountID: "acc-pm", Name: "binance-pm",
		Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "LIVE",
		Environment: "PRODUCTION", AccountMode: string(exchange.AccountModeBinancePortfolioMargin),
		SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED",
	}
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		for _, rec := range []store.InstrumentRecord{
			{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot",
				ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
				BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
				ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: exchange.StatusTrading,
			},
			{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot",
				ExchangeSymbol: "NONMARGINUSDT", InstrumentID: "NONMARGIN-USDT-SPOT",
				BaseAsset: "NONMARGIN", QuoteAsset: "USDT", SettlementAsset: "USDT",
				ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.01", Status: exchange.StatusTrading,
			},
			{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap",
				ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
				BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
				Linear: true, ContractValue: "1", ContractValueAsset: "BTC",
				ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: exchange.StatusTrading,
			},
			{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap",
				ExchangeSymbol: "GONEUSDT", InstrumentID: "GONE-USDT-SWAP",
				BaseAsset: "GONE", QuoteAsset: "USDT", SettlementAsset: "USDT",
				Linear: true, ContractValue: "1", ContractValueAsset: "GONE",
				ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.01", Status: exchange.StatusTrading,
			},
		} {
			if err := tx.UpsertInstrument(rec); err != nil {
				return err
			}
		}
		return nil
	}))

	session := &ExchangeSession{
		Account: account,
		Adapter: &partialMarketStub{partial: exchange.MarketTypeSpot},
		Sync:    &accountsync.Service{Store: tradeStore},
	}
	now := time.UnixMilli(50_000).UTC()
	require.NoError(t, session.persistInstruments(ctx, []exchange.Instrument{
		{
			Exchange: exchange.ExchangeBinance, MarketType: exchange.MarketTypeSpot,
			ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			ExchangeQuantityStep: shared.MustDecimal("0.001"), MinExchangeQuantity: shared.MustDecimal("0.001"),
			PriceTick: shared.MustDecimal("0.1"), Status: exchange.StatusTrading, ExchangeUpdatedAt: now,
		},
		{
			Exchange: exchange.ExchangeBinance, MarketType: exchange.MarketTypeSwap,
			ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: shared.MustDecimal("1"), ContractValueAsset: "BTC",
			ExchangeQuantityStep: shared.MustDecimal("0.001"), MinExchangeQuantity: shared.MustDecimal("0.001"),
			PriceTick: shared.MustDecimal("0.1"), Status: exchange.StatusTrading, ExchangeUpdatedAt: now,
		},
	}))

	nonMargin, err := tradeStore.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "spot", "NONMARGINUSDT")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusTrading, nonMargin.Status, "子集现货市场不得误标缺失标的为 DELISTED")

	goneSwap, err := tradeStore.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "GONEUSDT")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, goneSwap.Status, "全量永续市场照常收敛消失标的")
}

type paperRefreshAdapterStub struct {
	scriptedSessionAdapter
	adapterCalls int
	instruments  []exchange.Instrument
}

func (a *paperRefreshAdapterStub) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	a.adapterCalls++
	return a.instruments, nil
}

type marketDataCountStub struct {
	calls int
}

func (m *marketDataCountStub) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	m.calls++
	return nil, nil
}

func (m *marketDataCountStub) GetQuote(context.Context, exchange.SymbolKey) (execution.MarketQuote, error) {
	return execution.MarketQuote{}, nil
}

// 模拟盘定时刷新标的也必须经过 Adapter.LoadInstruments（而非绕过它直接调 MarketData），
// 确保模拟适配器内存符号映射表与数据库标的表同步刷新。
func TestRefreshInstrumentsPaperUsesAdapter(t *testing.T) {
	ctx := context.Background()
	tradeStore := openRuntimeStore(t)
	account := store.TradingAccountRecord{
		SpaceID: "space-1", TradingAccountID: "acc-paper-refresh", Name: "okx-paper",
		Exchange: "okx", Markets: []string{"swap"}, ExecutionMode: "PAPER",
		Environment: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED",
	}
	adapter := &paperRefreshAdapterStub{
		instruments: []exchange.Instrument{{
			Exchange: exchange.ExchangeOKX, MarketType: exchange.MarketTypeSwap,
			ExchangeSymbol: "BTC-USDT-SWAP", InstrumentID: "BTC-USDT-SWAP",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: shared.MustDecimal("1"), ContractValueAsset: "BTC",
			ExchangeQuantityStep: shared.MustDecimal("1"), MinExchangeQuantity: shared.MustDecimal("1"),
			PriceTick: shared.MustDecimal("0.1"), Status: exchange.StatusLive,
			ExchangeUpdatedAt: time.UnixMilli(10_000).UTC(),
		}},
	}
	rawMarket := &marketDataCountStub{}
	session := &ExchangeSession{
		Account:    account,
		Adapter:    adapter,
		MarketData: rawMarket,
		Sync:       &accountsync.Service{Store: tradeStore},
	}

	session.refreshInstruments(ctx)
	require.Equal(t, 1, adapter.adapterCalls)
	require.Zero(t, rawMarket.calls)

	rec, err := tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "BTC-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusLive, rec.Status)
}
