package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	"github.com/mooyang-code/moox/modules/trade/internal/application/accountsync"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/application/marginmonitor"
	operatorapp "github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	operatordomain "github.com/mooyang-code/moox/modules/trade/internal/domain/operator"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	traderuntime "github.com/mooyang-code/moox/modules/trade/internal/runtime"
	"github.com/mooyang-code/moox/modules/trade/internal/wiring"
	"github.com/rs/xid"
)

type liveHarness struct {
	options  smokeOptions
	identity smokeIdentity
	store    *store.Store
	manager  *traderuntime.Manager
	sync     *accountsync.Service
	orders   *orderapp.Service
	operator *operatorapp.Service
	logical  *logicalapp.Service
	probe    *privateOrderProbe

	cancel context.CancelFunc
	done   chan error
}

func openLiveHarness(
	ctx context.Context,
	options smokeOptions,
	credential exchange.Credential,
) (*liveHarness, error) {
	if options.Environment != exchange.AccountEnvironmentTestnet {
		return nil, errors.New("testnet smoke refuses non-TESTNET environment")
	}
	database, err := store.Open(options.Database)
	if err != nil {
		return nil, err
	}
	identity, err := seedSmokeStore(ctx, database, options)
	if err != nil {
		database.Close()
		return nil, err
	}
	registry := newSmokeRegistry()
	manager := &traderuntime.Manager{
		Accounts: database, PollInterval: 250 * time.Millisecond,
		RetryMin: 250 * time.Millisecond, RetryMax: 2 * time.Second,
	}
	accounts := &accountapp.Service{
		Store:              database,
		SessionState:       manager,
		Exchanges:          registry,
		LiveTradingEnabled: false,
	}
	// SymbolConfig 与生产一致：合约首次开仓前把全仓和账户配置的杠杆（冒烟固定 1 倍）设置到交易所。
	orders := &orderapp.Service{
		Store: database, Adapters: manager, SymbolConfig: manager,
		UnknownLookupWindow: 5 * time.Second,
		Validator: orderapp.Validator{
			Accounts:         accounts,
			Instruments:      wiring.InstrumentSource{Store: database},
			Positions:        wiring.PositionSource{Store: database},
			MaxReferenceAge:  30 * time.Second,
			MaxChildNotional: options.validatorMaxNotional(),
			MaxLeverage:      shared.MustDecimal("20"),
			FeeBufferRate:    shared.MustDecimal("0.002"),
			Quotes:           manager,
		},
	}
	syncService := &accountsync.Service{
		Store: database, Adapters: manager, SessionState: manager,
		Fills: &fillreduce.Reducer{Store: database}, Orders: orders,
	}
	probe := newPrivateOrderProbe()
	syncer := wiring.AccountSyncer{Service: syncService}
	orders.Syncer = syncer
	manager.NewSession = func(record store.TradingAccountRecord) (traderuntime.ManagedSession, error) {
		if record.Environment != string(exchange.AccountEnvironmentTestnet) ||
			record.ExecutionMode != string(exchange.ExecutionModeLive) ||
			!slices.Equal(record.Markets, smokeMarketStrings(options.Exchange, options.MarketSelection)) ||
			record.Exchange != string(options.Exchange) {
			return nil, errors.New("测试网冒烟会话配置偏离预期的 TESTNET LIVE 账户")
		}
		adapter, err := registry.Bind(smokeAccountConfig(record), credential)
		if err != nil {
			return nil, err
		}
		if options.Exchange == exchange.ExchangeOKX {
			if _, isMulti := adapter.(*execution.MultiMarket); isMulti {
				return nil, errors.New("OKX 必须绑定单 WholeAccount 适配器，而非 MultiMarket")
			}
		}
		adapter = newProbingAdapter(adapter, probe)
		accountEvents := execution.AccountEventsOf(adapter)
		if accountEvents == nil {
			return nil, errors.New("测试网适配器未提供私有账户事件流")
		}
		return &traderuntime.ExchangeSession{
			Account: record, Adapter: adapter, MarketData: adapter, AccountEvents: accountEvents, Sync: syncService,
			SyncInterval: 2 * time.Second,
		}, nil
	}
	runtimeCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- manager.Run(runtimeCtx)
	}()
	harness := &liveHarness{
		options: options, identity: identity, store: database,
		manager: manager, sync: syncService, orders: orders,
		operator: &operatorapp.Service{
			Exchanges: registry,
			Store:     database, Orders: orders, Syncer: syncer,
			Prices: targetapp.ExchangePriceSource{Adapters: manager, Exchanges: registry},
		},
		logical: &logicalapp.Service{
			Store: database, Syncer: syncer,
			Prices:         targetapp.ExchangePriceSource{Adapters: manager, Exchanges: registry},
			MaxSnapshotAge: 2 * time.Minute,
		},
		probe:  probe,
		cancel: cancel, done: done,
	}
	return harness, nil
}

func newSmokeRegistry() *execution.Registry {
	registry := execution.NewRegistry()
	wiring.RegisterCryptoExchanges(registry)
	return registry
}

func smokeAccountConfig(record store.TradingAccountRecord) exchange.AccountConfig {
	return exchange.AccountConfig{
		TradingAccountID: record.TradingAccountID,
		Exchange:         exchange.Exchange(record.Exchange),
		Markets:          wiring.MarketTypes(record.Markets),
		ExecutionMode:    exchange.ExecutionMode(record.ExecutionMode),
		AccountMode:      exchange.AccountMode(record.AccountMode),
		Environment:      exchange.AccountEnvironment(record.Environment),
		SettlementAsset:  record.SettlementAsset,
		MarginMode:       exchange.MarginMode(record.MarginMode),
	}
}

func (h *liveHarness) Close() error {
	if h == nil {
		return nil
	}
	h.cancel()
	var runErr error
	select {
	case runErr = <-h.done:
		if errors.Is(runErr, context.Canceled) {
			runErr = nil
		}
	case <-time.After(10 * time.Second):
		runErr = errors.New("testnet smoke runtime did not stop")
	}
	return errors.Join(runErr, h.store.Close())
}

func (h *liveHarness) waitReady(ctx context.Context) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		snapshot := h.manager.Snapshot()
		if snapshot.Reconciled && snapshot.Enabled == 1 && snapshot.Ready == 1 {
			readiness, err := h.logical.Readiness(
				ctx,
				h.logical.Store,
				smokeSpaceID,
				h.identity.LogicalAccountID,
			)
			if err == nil && readiness.Ready {
				return nil
			}
			if err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"wait testnet Manager/LogicalAccount ready: %w; snapshot=%+v",
				ctx.Err(),
				snapshot,
			)
		case <-ticker.C:
		}
	}
}

func (h *liveHarness) waitSessionReady(ctx context.Context) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		snapshot := h.manager.Snapshot()
		if snapshot.Reconciled && snapshot.Enabled == 1 && snapshot.Ready == 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"wait testnet Manager session ready: %w; snapshot=%+v",
				ctx.Err(),
				snapshot,
			)
		case <-ticker.C:
		}
	}
}

func (h *liveHarness) adapter() (execution.ExecutionAdapter, error) {
	return h.manager.Adapter(h.identity.AccountID)
}

// smokeReadyPollInterval 是等待账户同步恢复就绪的轮询间隔（避开 OKX /api/v5/account/config 5次/2秒 限频）。
var smokeReadyPollInterval = 750 * time.Millisecond

const smokeSubmitMaxAttempts = 6

func waitSmokeRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (h *liveHarness) ensureAccountReady(ctx context.Context) error {
	ticker := time.NewTicker(smokeReadyPollInterval)
	defer ticker.Stop()
	for {
		if _, err := h.sync.SyncAccount(ctx, h.identity.AccountID); err != nil {
			return err
		}
		account, err := h.store.GetTradingAccountByID(ctx, h.identity.AccountID)
		if err != nil {
			return err
		}
		if account.Ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait smoke account ready after sync: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// placeOrderReady 在下单前确保账户就绪，并在 takeover 路径因瞬时私有流推送导致 ErrAccountNotReady
// 被 operator.PlaceOrder 转为延迟受理（err == nil 且 ExchangeOrderID 为空）时，等账户同步恢复就绪后
// 用同一 ActionID 重试推进提交，防止在没有 OperatorWorker 的冒烟进程里子单停在 PENDING 或超时挂死。
func (h *liveHarness) placeOrderReady(
	ctx context.Context,
	command operatorapp.ManualOrderCommand,
) (operatorapp.ManualOrderResult, error) {
	var last operatorapp.ManualOrderResult
	for attempt := 0; attempt < smokeSubmitMaxAttempts; attempt++ {
		account, err := h.store.GetTradingAccountByID(ctx, h.identity.AccountID)
		if err != nil {
			return last, err
		}
		if attempt > 0 || !account.Ready {
			if err := h.ensureAccountReady(ctx); err != nil {
				return last, err
			}
		}
		result, err := h.operator.PlaceOrder(ctx, command)
		if err != nil {
			return result, err
		}
		last = result
		if result.Order.ExchangeOrderID != "" {
			return result, nil
		}
		if result.Order.OrderID != "" {
			local, getErr := h.store.GetOrder(ctx, smokeSpaceID, result.Order.OrderID)
			if getErr == nil {
				if local.ExchangeOrderID != "" {
					result.Order = local
					return result, nil
				}
				state := orderdomain.State(local.State)
				if state == orderdomain.Pending || state == orderdomain.Submitting || state == orderdomain.SubmitUnknown {
					if attempt+1 < smokeSubmitMaxAttempts {
						if err := waitSmokeRetry(ctx, smokeReadyPollInterval); err != nil {
							return result, err
						}
						continue
					}
					return result, fmt.Errorf("order %s remained %s without Exchange order ID after retries", local.OrderID, local.State)
				}
				return result, fmt.Errorf("order %s entered state %s without Exchange order ID", local.OrderID, local.State)
			}
		}
		if result.Action.ActionID != "" {
			action, getErr := h.store.GetOperatorAction(ctx, smokeSpaceID, result.Action.ActionID)
			if getErr == nil && action.Status == string(operatordomain.StatusRunning) {
				if attempt+1 < smokeSubmitMaxAttempts {
					if err := waitSmokeRetry(ctx, smokeReadyPollInterval); err != nil {
						return result, err
					}
					continue
				}
				return result, fmt.Errorf("manual order action %s stayed RUNNING without Exchange order ID after retries", action.ActionID)
			}
		}
		return result, errors.New("Exchange accepted order without Exchange order ID")
	}
	return last, errors.New("manual order did not obtain Exchange order ID")
}

func runSubmitPhase(
	ctx context.Context,
	options smokeOptions,
	credential exchange.Credential,
) (err error) {
	harness, err := openLiveHarness(ctx, options, credential)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, harness.Close())
	}()
	if err := harness.waitReady(ctx); err != nil {
		return err
	}
	if _, err := harness.sync.SyncAccount(ctx, harness.identity.AccountID); err != nil {
		return fmt.Errorf("fresh account sync: %w", err)
	}
	if options.Exchange == exchange.ExchangeOKX {
		if peak := harness.probe.peakActiveStreams(); peak != 1 {
			return fmt.Errorf("OKX WholeAccount expected 1 private WS stream, peak active = %d", peak)
		}
	}
	if options.ExerciseFill {
		if err := exerciseSwapFill(ctx, harness, options); err != nil {
			return err
		}
		if err := harness.ensureAccountReady(ctx); err != nil {
			return fmt.Errorf("sync after swap fill cleanup: %w", err)
		}
	}
	adapter, err := harness.adapter()
	if err != nil {
		return err
	}
	priceSource, ok := adapter.(execution.ReferencePriceSource)
	if !ok {
		return errors.New("testnet adapter has no reference price source")
	}
	state := smokeState{
		Version:          2,
		Exchange:         options.Exchange,
		Environment:      exchange.AccountEnvironmentTestnet,
		MarketSelection:  options.MarketSelection,
		SpaceID:          smokeSpaceID,
		AccountID:        harness.identity.AccountID,
		LogicalAccountID: harness.identity.LogicalAccountID,
	}
	for i, market := range options.activeMarkets() {
		if i > 0 {
			if err := harness.ensureAccountReady(ctx); err != nil {
				return fmt.Errorf("ensure account ready before %s passive submit: %w", market, err)
			}
		}
		symbol := options.symbolFor(market)
		instrumentRecord, err := harness.store.GetInstrumentInEnvironment(
			ctx,
			string(options.Exchange), string(exchange.AccountEnvironmentTestnet),
			string(market), symbol,
		)
		if err != nil {
			return err
		}
		instrument := wiring.InstrumentFromRecord(options.Exchange, market, instrumentRecord)
		quote, err := priceSource.GetReferencePrice(ctx, exchange.NewSymbolKey(market, symbol))
		if err != nil {
			return err
		}
		plan, err := planPassiveBuy(
			quote.Price,
			instrument.PriceTick,
			instrument.ExchangeQuantityStep,
			instrument.MinExchangeQuantity,
			instrument.MinNotional,
			instrument.ContractValue,
			options.maxNotionalFor(market),
		)
		if err != nil {
			return err
		}
		baseline, err := harness.exposure(ctx, harness.identity.AccountID, instrumentRecord)
		if err != nil {
			return err
		}
		clientOrderID := xid.New().String()
		result, err := harness.placeOrderReady(
			ctx,
			operatorapp.ManualOrderCommand{
				SpaceID: smokeSpaceID, ActionID: xid.New().String(), LogicalAccountID: harness.identity.LogicalAccountID,
				TradingAccountID: harness.identity.AccountID,
				ClientOrderID:    clientOrderID, InstrumentID: instrument.InstrumentID,
				Type: exchange.OrderTypeLimit, FillPolicy: exchange.FillPolicyGTC,
				Side: exchange.SideBuy, PositionSide: exchange.RuleFor(market).PositionSide,
				Quantity: plan.Quantity, LimitPrice: &plan.Price,
				Reason: "real testnet smoke submit",
			},
		)
		if err != nil {
			if local, getErr := harness.store.GetOrderByClientID(
				ctx,
				smokeSpaceID,
				harness.identity.AccountID,
				instrument.MarketType,
				clientOrderID,
			); getErr == nil {
				state.Orders = append(state.Orders, smokeOrderState{
					MarketType:        market,
					InstrumentID:      instrument.InstrumentID,
					ExchangeSymbol:    instrument.ExchangeSymbol,
					BaseAsset:         instrument.BaseAsset,
					BaselineBaseTotal: baseline.String(),
					ClientOrderID:     clientOrderID,
					OrderID:           local.OrderID,
					ExchangeOrderID:   local.ExchangeOrderID,
				})
				if stateErr := writeState(options.State, state); stateErr != nil {
					return errors.Join(err, stateErr)
				}
			}
			return fmt.Errorf("submit passive %s testnet order: %w", market, err)
		}
		if result.Order.ExchangeOrderID == "" {
			return fmt.Errorf("Exchange accepted %s order without Exchange order ID", market)
		}
		fmt.Printf("%s %s PASS submit client_order_id=%s exchange_order_id=%s\n",
			options.Exchange, market, clientOrderID, result.Order.ExchangeOrderID)
		orderState := smokeOrderState{
			MarketType:        market,
			InstrumentID:      instrument.InstrumentID,
			ExchangeSymbol:    instrument.ExchangeSymbol,
			BaseAsset:         instrument.BaseAsset,
			BaselineBaseTotal: baseline.String(),
			ClientOrderID:     clientOrderID,
			OrderID:           result.Order.OrderID,
			ExchangeOrderID:   result.Order.ExchangeOrderID,
		}
		state.Orders = append(state.Orders, orderState)
		if err := writeState(options.State, state); err != nil {
			return err
		}
		queried, err := adapter.GetOrder(ctx, exchange.NewSymbolKey(orderState.MarketType, orderState.ExchangeSymbol), orderState.ClientOrderID)
		if err != nil {
			return fmt.Errorf("query accepted %s order by client ID: %w", orderState.MarketType, err)
		}
		if err := validateQueriedOrder(orderState, queried); err != nil {
			return err
		}
		fmt.Printf("%s %s PASS query state=%s\n", options.Exchange, orderState.MarketType, queried.Status)
		if err := harness.probe.waitOrder(ctx, orderState.MarketType, orderState.ClientOrderID); err != nil {
			return fmt.Errorf(
				"wait private %s order event for %s: %w",
				orderState.MarketType,
				orderState.ClientOrderID,
				err,
			)
		}
		fmt.Printf("%s %s PASS stream client_order_id=%s\n", options.Exchange, orderState.MarketType, orderState.ClientOrderID)
	}
	if _, err := harness.sync.SyncAccount(ctx, harness.identity.AccountID); err != nil {
		return fmt.Errorf("post-submit account sync convergence: %w", err)
	}
	for _, orderState := range state.Orders {
		local, err := harness.store.GetOrder(ctx, smokeSpaceID, orderState.OrderID)
		if err != nil {
			return err
		}
		if local.ClientOrderID != orderState.ClientOrderID ||
			local.ExchangeOrderID != orderState.ExchangeOrderID {
			return fmt.Errorf("post-submit local %s order identity did not converge", orderState.MarketType)
		}
		fmt.Printf("%s %s PASS sync local_state=%s\n", options.Exchange, orderState.MarketType, local.State)
	}
	if err := logMarginReading(ctx, harness, options.Exchange, false); err != nil {
		return err
	}
	if options.Exchange == exchange.ExchangeOKX {
		if peak := harness.probe.peakActiveStreams(); peak != 1 {
			return fmt.Errorf("OKX WholeAccount expected 1 private WS stream, peak active = %d", peak)
		}
		fmt.Printf("%s PASS single-stream peak_active=%d subscribes=%d\n",
			options.Exchange, harness.probe.peakActiveStreams(), harness.probe.subscribeCalls())
	}
	return nil
}

// exerciseSwapFill 在永续市场执行一笔最小规模市价买单并立即平仓，验证单条私有流上的成交回报、持仓同步与保证金率读数。
func exerciseSwapFill(ctx context.Context, harness *liveHarness, options smokeOptions) (err error) {
	symbol := options.symbolFor(exchange.MarketTypeSwap)
	instrumentRecord, err := harness.store.GetInstrumentInEnvironment(
		ctx,
		string(options.Exchange), string(exchange.AccountEnvironmentTestnet),
		string(exchange.MarketTypeSwap), symbol,
	)
	if err != nil {
		return fmt.Errorf("load swap instrument for fill test: %w", err)
	}
	instrument := wiring.InstrumentFromRecord(options.Exchange, exchange.MarketTypeSwap, instrumentRecord)
	adapter, err := harness.adapter()
	if err != nil {
		return err
	}
	priceSource, ok := adapter.(execution.ReferencePriceSource)
	if !ok {
		return errors.New("testnet adapter has no reference price source")
	}
	quote, err := priceSource.GetReferencePrice(ctx, exchange.NewSymbolKey(exchange.MarketTypeSwap, symbol))
	if err != nil {
		return err
	}
	quantity, err := planMarketBuy(
		quote.Price,
		instrument.ExchangeQuantityStep,
		instrument.MinExchangeQuantity,
		instrument.MinNotional,
		instrument.ContractValue,
		options.maxNotionalFor(exchange.MarketTypeSwap),
	)
	if err != nil {
		return fmt.Errorf("plan swap fill order: %w", err)
	}
	baseline, err := harness.exposure(ctx, harness.identity.AccountID, instrumentRecord)
	if err != nil {
		return err
	}
	buyClientOrderID := xid.New().String()
	buyResult, err := harness.placeOrderReady(
		ctx,
		operatorapp.ManualOrderCommand{
			SpaceID: smokeSpaceID, ActionID: xid.New().String(), LogicalAccountID: harness.identity.LogicalAccountID,
			TradingAccountID: harness.identity.AccountID,
			ClientOrderID:    buyClientOrderID, InstrumentID: instrument.InstrumentID,
			Type: exchange.OrderTypeMarket, Side: exchange.SideBuy,
			PositionSide: exchange.RuleFor(exchange.MarketTypeSwap).PositionSide,
			Quantity:     quantity, Reason: "real testnet smoke swap fill",
		},
	)
	if err != nil {
		return fmt.Errorf("submit swap fill buy: %w", err)
	}
	if buyResult.Order.ExchangeOrderID == "" {
		return errors.New("swap fill buy returned empty Exchange order ID")
	}
	closed := false
	defer func() {
		if closed {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = harness.ensureAccountReady(cleanupCtx)
		buyState := smokeOrderState{
			MarketType:        exchange.MarketTypeSwap,
			InstrumentID:      instrument.InstrumentID,
			ExchangeSymbol:    instrument.ExchangeSymbol,
			BaseAsset:         instrument.BaseAsset,
			BaselineBaseTotal: baseline.String(),
			ClientOrderID:     buyClientOrderID,
			OrderID:           buyResult.Order.OrderID,
			ExchangeOrderID:   buyResult.Order.ExchangeOrderID,
		}
		_, closeErr := cleanupTestExposure(cleanupCtx, harness, harness.identity, buyState)
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("emergency swap fill close: %w", closeErr))
		}
	}()
	if err := waitLocalTerminal(ctx, harness, buyResult.Order.OrderID); err != nil {
		return fmt.Errorf("wait swap fill buy terminal: %w", err)
	}
	if err := harness.probe.waitFill(ctx, exchange.MarketTypeSwap, buyClientOrderID); err != nil {
		return fmt.Errorf("wait private swap fill callback for %s: %w", buyClientOrderID, err)
	}
	if err := harness.ensureAccountReady(ctx); err != nil {
		return fmt.Errorf("sync after swap fill: %w", err)
	}
	afterFill, err := harness.exposure(ctx, harness.identity.AccountID, instrumentRecord)
	if err != nil {
		return err
	}
	delta := afterFill.Sub(baseline)
	if delta.Cmp(shared.Zero()) <= 0 {
		return fmt.Errorf("swap position did not increase after fill: baseline=%s after=%s", baseline, afterFill)
	}
	fmt.Printf("%s swap PASS fill+position client_order_id=%s delta=%s\n", options.Exchange, buyClientOrderID, delta)
	if err := logMarginReading(ctx, harness, options.Exchange, true); err != nil {
		return err
	}
	localBuy, err := harness.store.GetOrder(ctx, smokeSpaceID, buyResult.Order.OrderID)
	if err != nil {
		return err
	}
	closeQty, err := planCleanup(true, baseline, afterFill, mustDecimal(localBuy.FilledQuantity))
	if err != nil || closeQty.Cmp(shared.Zero()) <= 0 {
		return fmt.Errorf("plan swap fill close failed: qty=%s err=%w", closeQty, err)
	}
	sellClientOrderID := xid.New().String()
	sellResult, err := harness.placeOrderReady(
		ctx,
		operatorapp.ManualOrderCommand{
			SpaceID: smokeSpaceID, ActionID: xid.New().String(), LogicalAccountID: harness.identity.LogicalAccountID,
			TradingAccountID: harness.identity.AccountID,
			ClientOrderID:    sellClientOrderID, InstrumentID: instrument.InstrumentID,
			Type: exchange.OrderTypeMarket, Side: exchange.SideSell,
			PositionSide: exchange.RuleFor(exchange.MarketTypeSwap).PositionSide,
			Quantity:     closeQty, Reason: "real testnet smoke swap fill close",
		},
	)
	if err != nil {
		return fmt.Errorf("submit swap fill close: %w", err)
	}
	if sellResult.Order.ExchangeOrderID == "" {
		return errors.New("swap fill close returned empty Exchange order ID")
	}
	if err := waitLocalTerminal(ctx, harness, sellResult.Order.OrderID); err != nil {
		return fmt.Errorf("wait swap fill close terminal: %w", err)
	}
	if err := harness.probe.waitFill(ctx, exchange.MarketTypeSwap, sellClientOrderID); err != nil {
		return fmt.Errorf("wait private swap close fill callback for %s: %w", sellClientOrderID, err)
	}
	if err := harness.ensureAccountReady(ctx); err != nil {
		return fmt.Errorf("sync after swap close: %w", err)
	}
	afterClose, err := harness.exposure(ctx, harness.identity.AccountID, instrumentRecord)
	if err != nil {
		return err
	}
	contractValue := mustDecimal(instrumentRecord.ContractValue)
	if contractValue.Cmp(shared.Zero()) <= 0 {
		contractValue = shared.MustDecimal("1")
	}
	step := mustDecimal(instrumentRecord.ExchangeQuantityStep).Mul(contractValue)
	remaining := afterClose.Sub(baseline)
	if remaining.Abs().Cmp(step) >= 0 {
		return fmt.Errorf("swap position did not return to baseline after close: baseline=%s after=%s", baseline, afterClose)
	}
	closed = true
	fmt.Printf("%s swap PASS fill-close remaining_delta=%s\n", options.Exchange, remaining)
	return nil
}

func logMarginReading(ctx context.Context, harness *liveHarness, exchangeName exchange.Exchange, requireReading bool) error {
	account, err := harness.store.GetTradingAccountByID(ctx, harness.identity.AccountID)
	if err != nil {
		return err
	}
	positions, err := harness.store.ListPositions(ctx, account.SpaceID, account.TradingAccountID, exchange.SymbolKey{})
	if err != nil {
		return err
	}
	settings, _, _ := fundsettings.ParseLenient("")
	reading, ok := marginmonitor.Evaluate(account, positions, settings)
	if !ok {
		if requireReading {
			return fmt.Errorf(
				"%s expected valid margin reading with open swap position, got equity=%q maintenance_margin=%q uni_mmr=%q",
				exchangeName, account.Snapshot.ExchangeEquity, account.Snapshot.MaintenanceMargin, account.Snapshot.UniMMR,
			)
		}
		fmt.Printf("%s margin_snapshot equity=%s maintenance_margin=%s uni_mmr=%s reading=none\n",
			exchangeName, account.Snapshot.ExchangeEquity, account.Snapshot.MaintenanceMargin, account.Snapshot.UniMMR)
		return nil
	}
	if requireReading && reading.Value.Cmp(shared.Zero()) <= 0 {
		return fmt.Errorf("%s expected positive margin ratio reading, got %s", exchangeName, reading.Value)
	}
	fmt.Printf("%s PASS margin_reading unified=%t value=%s from_exchange=%t computed=%s equity=%s maintenance_margin=%s\n",
		exchangeName, reading.Unified, reading.Value, reading.FromUniMMR, reading.Computed,
		account.Snapshot.ExchangeEquity, account.Snapshot.MaintenanceMargin)
	return nil
}

func runRecoverPhase(
	ctx context.Context,
	options smokeOptions,
	credential exchange.Credential,
) (err error) {
	state, err := readState(options.State, options.Exchange, options.MarketSelection)
	if err != nil {
		return err
	}
	harness, err := openLiveHarness(ctx, options, credential)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, harness.Close())
	}()
	if harness.identity.AccountID != state.AccountID ||
		harness.identity.LogicalAccountID != state.LogicalAccountID {
		return errors.New("restart state account identity mismatch")
	}
	// LogicalAccount readiness intentionally blocks SUBMIT_UNKNOWN. Restart
	// recovery therefore waits only for the authenticated ExchangeSession first.
	if err := harness.waitSessionReady(ctx); err != nil {
		return err
	}
	adapter, err := harness.adapter()
	if err != nil {
		return err
	}
	for i := range state.Orders {
		orderState := &state.Orders[i]
		local, err := harness.store.GetOrder(ctx, smokeSpaceID, orderState.OrderID)
		if err != nil {
			return fmt.Errorf("load %s order after restart: %w", orderState.MarketType, err)
		}
		if local.ClientOrderID != orderState.ClientOrderID ||
			(orderState.ExchangeOrderID != "" &&
				local.ExchangeOrderID != orderState.ExchangeOrderID) {
			return fmt.Errorf("persisted local %s order identity changed across restart", orderState.MarketType)
		}
		local, err = recoverPersistedOrder(ctx, harness, *orderState)
		if err != nil {
			return err
		}
		queried, err := adapter.GetOrder(ctx, exchange.NewSymbolKey(orderState.MarketType, orderState.ExchangeSymbol), orderState.ClientOrderID)
		if err != nil {
			return fmt.Errorf("restart query %s by client ID: %w", orderState.MarketType, err)
		}
		if err := validateQueriedOrder(*orderState, queried); err != nil {
			return err
		}
		if orderState.ExchangeOrderID == "" {
			if strings.TrimSpace(queried.ExchangeOrderID) == "" {
				return errors.New("unknown submit recovery returned no Exchange order ID")
			}
			orderState.ExchangeOrderID = queried.ExchangeOrderID
			if err := writeState(options.State, state); err != nil {
				return err
			}
		}
		fmt.Printf("%s %s PASS restart state=%s exchange_order_id=%s\n",
			options.Exchange, orderState.MarketType, queried.Status, queried.ExchangeOrderID)
		if _, err := harness.sync.SyncAccount(ctx, state.AccountID); err != nil {
			return err
		}
		local, err = harness.store.GetOrder(ctx, smokeSpaceID, orderState.OrderID)
		if err != nil {
			return err
		}
		if !orderdomain.State(local.State).Terminal() {
			if _, err := harness.operator.CancelOrder(
				ctx,
				operatorapp.CancelOrderCommand{
					SpaceID: smokeSpaceID, ActionID: xid.New().String(),
					OrderID: orderState.OrderID, Reason: "real testnet smoke cleanup",
				},
			); err != nil {
				return fmt.Errorf("cancel %s testnet order: %w", orderState.MarketType, err)
			}
		}
		if err := waitLocalTerminal(ctx, harness, orderState.OrderID); err != nil {
			return err
		}
		queried, err = adapter.GetOrder(ctx, exchange.NewSymbolKey(orderState.MarketType, orderState.ExchangeSymbol), orderState.ClientOrderID)
		if err != nil {
			return fmt.Errorf("query terminal %s testnet order: %w", orderState.MarketType, err)
		}
		if err := validateQueriedOrder(*orderState, queried); err != nil {
			return err
		}
		if !terminalExchangeStatus(queried.Status) {
			return fmt.Errorf("Exchange %s order remains active after cleanup: %s", orderState.MarketType, queried.Status)
		}
		remaining, err := cleanupTestExposure(ctx, harness, smokeIdentity{
			AccountID: state.AccountID, LogicalAccountID: state.LogicalAccountID,
		}, *orderState)
		fmt.Printf(
			"%s %s remaining_position account=%s asset=%s quantity=%s\n",
			options.Exchange,
			orderState.MarketType,
			state.AccountID,
			orderState.BaseAsset,
			remaining,
		)
		if err != nil {
			return err
		}
		fmt.Printf("%s %s PASS cleanup terminal_state=%s\n", options.Exchange, orderState.MarketType, queried.Status)
	}
	if err := os.Remove(options.State); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func recoverPersistedOrder(
	ctx context.Context,
	harness *liveHarness,
	state smokeOrderState,
) (store.OrderRecord, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, err := harness.store.GetOrder(ctx, smokeSpaceID, state.OrderID)
		if err != nil {
			return store.OrderRecord{}, err
		}
		if current.ClientOrderID != state.ClientOrderID ||
			(state.ExchangeOrderID != "" &&
				current.ExchangeOrderID != "" &&
				current.ExchangeOrderID != state.ExchangeOrderID) {
			return store.OrderRecord{}, errors.New(
				"restart recovery changed the persisted order identity",
			)
		}
		currentState := orderdomain.State(current.State)
		switch currentState {
		case orderdomain.Pending, orderdomain.Submitting, orderdomain.SubmitUnknown:
			if _, submitErr := harness.orders.Submit(
				ctx,
				smokeSpaceID,
				state.OrderID,
			); submitErr != nil {
				latest, getErr := harness.store.GetOrder(
					ctx,
					smokeSpaceID,
					state.OrderID,
				)
				if getErr != nil {
					return store.OrderRecord{}, errors.Join(submitErr, getErr)
				}
				if orderdomain.State(latest.State) == orderdomain.Rejected {
					return store.OrderRecord{}, fmt.Errorf(
						"state-aware restart recovery reached REJECTED: %w",
						submitErr,
					)
				}
				if latestState := orderdomain.State(latest.State); latestState != orderdomain.Submitting &&
					latestState != orderdomain.SubmitUnknown {
					return store.OrderRecord{}, fmt.Errorf(
						"state-aware restart recovery: %w",
						submitErr,
					)
				}
				// The REST outcome is uncertain, so retain the durable unknown
				// state and let the next iteration query by client order ID.
				break
			}
			latest, getErr := harness.store.GetOrder(
				ctx,
				smokeSpaceID,
				state.OrderID,
			)
			if getErr != nil {
				return store.OrderRecord{}, getErr
			}
			latestState := orderdomain.State(latest.State)
			if latestState != orderdomain.Pending &&
				latestState != orderdomain.Submitting &&
				latestState != orderdomain.SubmitUnknown {
				if latestState == orderdomain.Rejected {
					return store.OrderRecord{}, errors.New(
						"state-aware restart recovery reached REJECTED",
					)
				}
				return latest, nil
			}
			// A confirmed missing SUBMIT_UNKNOWN returns to PENDING. The next
			// iteration resubmits with the same client order ID.
		case orderdomain.Rejected:
			return store.OrderRecord{}, errors.New(
				"state-aware restart recovery found a rejected order",
			)
		default:
			return current, nil
		}
		select {
		case <-ctx.Done():
			return store.OrderRecord{}, fmt.Errorf(
				"wait state-aware restart recovery: %w",
				ctx.Err(),
			)
		case <-ticker.C:
		}
	}
}

func waitLocalTerminal(
	ctx context.Context,
	harness *liveHarness,
	orderID string,
) error {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := harness.sync.SyncAccount(ctx, harness.identity.AccountID); err != nil {
			return err
		}
		current, err := harness.store.GetOrder(ctx, smokeSpaceID, orderID)
		if err != nil {
			return err
		}
		if orderdomain.State(current.State).Terminal() {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait local order terminal: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func cleanupTestExposure(
	ctx context.Context,
	harness *liveHarness,
	identity smokeIdentity,
	state smokeOrderState,
) (shared.Decimal, error) {
	if _, err := harness.sync.SyncAccount(ctx, identity.AccountID); err != nil {
		return shared.Zero(), err
	}
	instrumentRecord, err := harness.store.GetInstrumentByIDForAccount(
		ctx, smokeSpaceID, identity.AccountID, state.InstrumentID,
	)
	if err != nil {
		return shared.Zero(), err
	}
	baseline := mustDecimal(state.BaselineBaseTotal)
	total, err := harness.exposure(ctx, identity.AccountID, instrumentRecord)
	if err != nil {
		return shared.Zero(), err
	}
	delta := total.Sub(baseline)
	swap := state.MarketType == exchange.MarketTypeSwap
	original, err := harness.store.GetOrder(ctx, smokeSpaceID, state.OrderID)
	if err != nil {
		return delta, err
	}
	quantity, err := planCleanup(swap, baseline, total, mustDecimal(original.FilledQuantity))
	if err != nil {
		return delta, err
	}
	if quantity.IsZero() {
		return shared.Zero(), nil
	}
	instrument := instrumentRecord
	// 数量步长和最小下单量是交易所单位（OKX 永续是张），换算成基础资产数量后再和基础资产数量比。
	contractValue := mustDecimal(instrument.ContractValue)
	if contractValue.Cmp(shared.Zero()) <= 0 {
		contractValue = shared.MustDecimal("1")
	}
	step := mustDecimal(instrument.ExchangeQuantityStep).Mul(contractValue)
	quantity = shared.FloorToStep(quantity, step)
	if quantity.Cmp(mustDecimal(instrument.MinExchangeQuantity).Mul(contractValue)) < 0 {
		return delta, errors.New("test fill is below the Exchange cleanup minimum")
	}
	cleanup, err := harness.placeOrderReady(
		ctx,
		operatorapp.ManualOrderCommand{
			SpaceID: smokeSpaceID, ActionID: xid.New().String(), LogicalAccountID: identity.LogicalAccountID,
			TradingAccountID: identity.AccountID, ClientOrderID: xid.New().String(),
			InstrumentID: state.InstrumentID, Type: exchange.OrderTypeMarket,
			Side: exchange.SideSell, PositionSide: exchange.RuleFor(state.MarketType).PositionSide, Quantity: quantity,
			Reason: "real testnet smoke reverse cleanup",
		},
	)
	if err != nil {
		return delta, fmt.Errorf("reverse test fill: %w", err)
	}
	if cleanup.Order.ExchangeOrderID == "" {
		return delta, errors.New("reverse cleanup order returned empty Exchange order ID")
	}
	if err := waitLocalTerminal(ctx, harness, cleanup.Order.OrderID); err != nil {
		return delta, err
	}
	total, err = harness.exposure(ctx, identity.AccountID, instrumentRecord)
	if err != nil {
		return delta, err
	}
	remaining := total.Sub(baseline)
	if remaining.IsNegative() {
		return remaining, errors.New("reverse cleanup sold below pre-smoke baseline")
	}
	if remaining.Abs().Cmp(step) >= 0 {
		return remaining, errors.New("test-generated position remains after reverse cleanup")
	}
	return remaining, nil
}

// exposure 是测试标的当前的敞口，单位是基础资产数量：现货取基础资产余额，合约取持仓数量（带符号）。
// 数据来自最近一次账户同步，调用前由调用方同步。
func (h *liveHarness) exposure(ctx context.Context, accountID string, instrument store.InstrumentRecord) (shared.Decimal, error) {
	account, err := h.store.GetTradingAccountByID(ctx, accountID)
	if err != nil {
		return shared.Zero(), err
	}
	if exchange.RuleFor(instrument.MarketType).PositionFromBalance {
		return snapshotAssetTotal(account.Snapshot, instrument.BaseAsset)
	}
	record, found, err := h.store.GetPosition(
		ctx, account.SpaceID, accountID,
		exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol), string(exchange.PositionSideNet),
	)
	if err != nil || !found {
		return shared.Zero(), err
	}
	return shared.ParseDecimal(record.SignedQuantity)
}

// planCleanup 决定清理单的数量（基础资产数量，零表示不需要清理）。清理只回收测试买单自己成交的部分：
//   - 现货余额和合约持仓都不能低于基线：不知道少的是谁卖的、谁平的，不猜，拒绝清理，不去动别人的仓位；
//   - 余额或持仓变了却没有测试单的成交记录，拒绝；
//   - 合约清理只减多头：当前持仓必须是多头，数量不超过当前持仓，不会反手开空。
func planCleanup(swap bool, baseline, total, filled shared.Decimal) (shared.Decimal, error) {
	delta := total.Sub(baseline)
	if delta.IsNegative() {
		return shared.Zero(), errors.New("exposure fell below pre-smoke baseline; refusing to guess cleanup")
	}
	if delta.IsZero() {
		return shared.Zero(), nil
	}
	if swap && total.Cmp(shared.Zero()) <= 0 {
		return shared.Zero(), errors.New("swap position is not long after the test fill; refusing to open a short during cleanup")
	}
	if filled.IsZero() {
		return shared.Zero(), errors.New("exposure changed without a recorded test fill; refusing cleanup")
	}
	quantity := delta
	if quantity.Cmp(filled) > 0 {
		quantity = filled
	}
	if swap && quantity.Cmp(total) > 0 {
		quantity = total
	}
	return quantity, nil
}

func terminalExchangeStatus(status exchange.OrderStatus) bool {
	switch status {
	case exchange.OrderStatusFilled,
		exchange.OrderStatusCanceled,
		exchange.OrderStatusPartiallyCanceled,
		exchange.OrderStatusRejected,
		exchange.OrderStatusExpired:
		return true
	default:
		return false
	}
}

func snapshotAssetTotal(
	snapshot store.TradingAccountSnapshot,
	asset string,
) (shared.Decimal, error) {
	for _, balance := range snapshot.Balances {
		if strings.EqualFold(balance.Asset, asset) {
			return shared.ParseDecimal(balance.Total)
		}
	}
	return shared.Zero(), nil
}

func mustDecimal(raw string) shared.Decimal {
	if strings.TrimSpace(raw) == "" {
		return shared.Zero()
	}
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		panic(err)
	}
	return value
}
