package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
)

type probeEventKey struct {
	market        exchange.MarketType
	clientOrderID string
}

type privateOrderProbe struct {
	subscribeCount atomic.Int32
	activeStreams  atomic.Int32
	peakStreams    atomic.Int32

	mu          sync.Mutex
	seenOrders  map[probeEventKey]struct{}
	orderWaiter map[probeEventKey]chan struct{}
	seenFills   map[probeEventKey]struct{}
	fillWaiter  map[probeEventKey]chan struct{}
}

func newPrivateOrderProbe() *privateOrderProbe {
	return &privateOrderProbe{
		seenOrders:  make(map[probeEventKey]struct{}),
		orderWaiter: make(map[probeEventKey]chan struct{}),
		seenFills:   make(map[probeEventKey]struct{}),
		fillWaiter:  make(map[probeEventKey]chan struct{}),
	}
}

func (p *privateOrderProbe) enterSubscribe() func() {
	if p == nil {
		return func() {}
	}
	p.subscribeCount.Add(1)
	active := p.activeStreams.Add(1)
	for {
		peak := p.peakStreams.Load()
		if active <= peak || p.peakStreams.CompareAndSwap(peak, active) {
			break
		}
	}
	return func() {
		p.activeStreams.Add(-1)
	}
}

func (p *privateOrderProbe) subscribeCalls() int32 {
	if p == nil {
		return 0
	}
	return p.subscribeCount.Load()
}

func (p *privateOrderProbe) peakActiveStreams() int32 {
	if p == nil {
		return 0
	}
	return p.peakStreams.Load()
}

func (p *privateOrderProbe) observeOrder(market exchange.MarketType, clientOrderID string) {
	if p == nil || clientOrderID == "" {
		return
	}
	key := probeEventKey{market: market, clientOrderID: clientOrderID}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seenOrders[key] = struct{}{}
	if waiter := p.orderWaiter[key]; waiter != nil {
		close(waiter)
		delete(p.orderWaiter, key)
	}
}

func (p *privateOrderProbe) observeFill(market exchange.MarketType, clientOrderID string) {
	if p == nil || clientOrderID == "" {
		return
	}
	key := probeEventKey{market: market, clientOrderID: clientOrderID}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seenFills[key] = struct{}{}
	if waiter := p.fillWaiter[key]; waiter != nil {
		close(waiter)
		delete(p.fillWaiter, key)
	}
	p.seenOrders[key] = struct{}{}
	if waiter := p.orderWaiter[key]; waiter != nil {
		close(waiter)
		delete(p.orderWaiter, key)
	}
}

func (p *privateOrderProbe) waitOrder(ctx context.Context, market exchange.MarketType, clientOrderID string) error {
	return p.wait(ctx, p.seenOrders, p.orderWaiter, probeEventKey{market: market, clientOrderID: clientOrderID})
}

func (p *privateOrderProbe) waitFill(ctx context.Context, market exchange.MarketType, clientOrderID string) error {
	return p.wait(ctx, p.seenFills, p.fillWaiter, probeEventKey{market: market, clientOrderID: clientOrderID})
}

func (p *privateOrderProbe) wait(
	ctx context.Context,
	seen map[probeEventKey]struct{},
	waiters map[probeEventKey]chan struct{},
	key probeEventKey,
) error {
	if p == nil || key.clientOrderID == "" {
		return errors.New("private order probe requires a client order ID")
	}
	p.mu.Lock()
	if _, found := seen[key]; found {
		p.mu.Unlock()
		return nil
	}
	waiter := make(chan struct{})
	waiters[key] = waiter
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		p.mu.Lock()
		delete(waiters, key)
		p.mu.Unlock()
		return ctx.Err()
	case <-waiter:
		return nil
	}
}

type probingAdapter struct {
	execution.ExecutionAdapter
	marketData    execution.MarketDataSource
	accountEvents execution.AccountEventSource
	probe         *privateOrderProbe
}

func newProbingAdapter(adapter execution.ExecutionAdapter, probe *privateOrderProbe) probingAdapter {
	marketData, _ := adapter.(execution.MarketDataSource)
	accountEvents := execution.AccountEventsOf(adapter)
	return probingAdapter{ExecutionAdapter: adapter, marketData: marketData, accountEvents: accountEvents, probe: probe}
}

func (a probingAdapter) Supports(capability string) bool {
	if capability == execution.CapabilityAccountEvents {
		return a.accountEvents != nil
	}
	return execution.Supports(a.ExecutionAdapter, capability)
}

func (a probingAdapter) Subscribe(
	ctx context.Context,
	handler execution.AccountEventHandler,
) error {
	if a.accountEvents == nil {
		return errors.New("testnet adapter has no account-event source")
	}
	leave := a.probe.enterSubscribe()
	defer leave()
	return a.accountEvents.Subscribe(ctx, probingHandler{
		AccountEventHandler: handler,
		probe:               a.probe,
	})
}

func (a probingAdapter) LoadInstruments(ctx context.Context) ([]exchange.Instrument, error) {
	if a.marketData == nil {
		return nil, errors.New("testnet adapter has no market-data source")
	}
	return a.marketData.LoadInstruments(ctx)
}

func (a probingAdapter) GetQuote(ctx context.Context, symbol exchange.SymbolKey) (execution.MarketQuote, error) {
	if a.marketData == nil {
		return execution.MarketQuote{}, errors.New("testnet adapter has no market-data source")
	}
	return a.marketData.GetQuote(ctx, symbol)
}

func (a probingAdapter) GetReferencePrice(
	ctx context.Context,
	symbol exchange.SymbolKey,
) (exchange.ReferencePrice, error) {
	source, ok := a.ExecutionAdapter.(execution.ReferencePriceSource)
	if !ok {
		return exchange.ReferencePrice{}, errors.New(
			"testnet adapter has no reference price source",
		)
	}
	return source.GetReferencePrice(ctx, symbol)
}

func (a probingAdapter) GetOrderByExchangeID(
	ctx context.Context,
	symbol exchange.SymbolKey,
	exchangeOrderID string,
) (exchange.Order, error) {
	lookup, ok := a.ExecutionAdapter.(execution.ExchangeOrderLookup)
	if !ok {
		return exchange.Order{}, errors.New(
			"testnet adapter has no Exchange order lookup",
		)
	}
	return lookup.GetOrderByExchangeID(ctx, symbol, exchangeOrderID)
}

// SetLeverage、SetMarginMode 透传给真实适配器：会话只在适配器实现了 SymbolConfigurer 时才设置全仓和杠杆，
// 不透传就会悄悄跳过，永续测试单用的是交易所上原有的杠杆。
func (a probingAdapter) SetLeverage(ctx context.Context, symbol exchange.SymbolKey, leverage shared.Decimal) error {
	configurer, ok := a.ExecutionAdapter.(execution.SymbolConfigurer)
	if !ok {
		return errors.New("测试网适配器不支持设置杠杆")
	}
	return configurer.SetLeverage(ctx, symbol, leverage)
}

func (a probingAdapter) SetMarginMode(ctx context.Context, symbol exchange.SymbolKey, mode exchange.MarginMode) error {
	configurer, ok := a.ExecutionAdapter.(execution.SymbolConfigurer)
	if !ok {
		return errors.New("测试网适配器不支持设置保证金模式")
	}
	return configurer.SetMarginMode(ctx, symbol, mode)
}

type probingHandler struct {
	execution.AccountEventHandler
	probe *privateOrderProbe
}

func (h probingHandler) OnSubscribed() {
	h.AccountEventHandler.OnSubscribed()
}

func (h probingHandler) OnOrder(
	ctx context.Context,
	order exchange.Order,
) error {
	h.probe.observeOrder(order.Market, order.ClientOrderID)
	return h.AccountEventHandler.OnOrder(ctx, order)
}

func (h probingHandler) OnFill(
	ctx context.Context,
	fill exchange.Fill,
) error {
	h.probe.observeFill(fill.Market, fill.ClientOrderID)
	return h.AccountEventHandler.OnFill(ctx, fill)
}

func (h probingHandler) OnPosition(ctx context.Context, position exchange.Position) error {
	return h.AccountEventHandler.OnPosition(ctx, position)
}

func (h probingHandler) OnAccountSnapshot(ctx context.Context, snapshot exchange.AccountSnapshot) error {
	return h.AccountEventHandler.OnAccountSnapshot(ctx, snapshot)
}
