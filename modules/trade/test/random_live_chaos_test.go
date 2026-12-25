package test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	"github.com/mooyang-code/moox/modules/trade/internal/application/accountsync"
	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	"github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/eventconsumer"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/execution/adaptertest"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

// 实盘路径的随机故障测试：假交易所自己记账：随机部分成交、零成交、拒单、超时但已受理、超时未受理、推送丢失/重复/乱序。
// 检查：库里的持仓与交易所一致、不重复下单、目标最终到位、没有多余冻结。

// lockedChaos 给假交易所的对外方法加锁：执行器成批并发下单。
type lockedChaos struct {
	mu sync.Mutex
	c  *chaosExchange
}

func (l *lockedChaos) Exchange() exchange.Exchange { return l.c.Exchange() }
func (l *lockedChaos) LoadInstruments(ctx context.Context) ([]exchange.Instrument, error) {
	return l.c.LoadInstruments(ctx)
}
func (l *lockedChaos) SetLeverage(context.Context, exchange.SymbolKey, shared.Decimal) error {
	return nil
}
func (l *lockedChaos) SetMarginMode(context.Context, exchange.SymbolKey, exchange.MarginMode) error {
	return nil
}
func (l *lockedChaos) GetQuote(ctx context.Context, k exchange.SymbolKey) (execution.MarketQuote, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.GetQuote(ctx, k)
}
func (l *lockedChaos) GetReferencePrice(ctx context.Context, k exchange.SymbolKey) (exchange.ReferencePrice, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.GetReferencePrice(ctx, k)
}
func (l *lockedChaos) GetAccountSnapshot(ctx context.Context) (exchange.AccountSnapshot, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.GetAccountSnapshot(ctx)
}
func (l *lockedChaos) ListPositionSnapshots(ctx context.Context) ([]exchange.Position, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.ListPositionSnapshots(ctx)
}
func (l *lockedChaos) ListOpenOrders(ctx context.Context) ([]exchange.Order, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.ListOpenOrders(ctx)
}
func (l *lockedChaos) ListRecentFills(ctx context.Context, k exchange.SymbolKey, cursor string) ([]exchange.Fill, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.ListRecentFills(ctx, k, cursor)
}
func (l *lockedChaos) GetOrder(ctx context.Context, k exchange.SymbolKey, id string) (exchange.Order, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.GetOrder(ctx, k, id)
}
func (l *lockedChaos) GetOrderByExchangeID(ctx context.Context, k exchange.SymbolKey, id string) (exchange.Order, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.GetOrderByExchangeID(ctx, k, id)
}
func (l *lockedChaos) PlaceOrder(ctx context.Context, r exchange.OrderRequest) (exchange.Order, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.PlaceOrder(ctx, r)
}
func (l *lockedChaos) CancelOrder(ctx context.Context, r exchange.CancelOrderRequest) (exchange.Order, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.c.CancelOrder(ctx, r)
}

type chaosExchange struct {
	adaptertest.Stub
	r           *rand.Rand
	w           *randomWorld
	instruments []exchange.Instrument
	coin        map[string]string
	orders      map[string]*exchange.Order
	fills       []exchange.Fill
	position    map[string]shared.Decimal
	entry       map[string]shared.Decimal
	wallet      shared.Decimal
	queue       []func(context.Context, *accountsync.Service) error
	seq         int
	calm        bool
	leverage    shared.Decimal
	accepted    int
	log         []string
	loss        float64
	spot        bool
	oversize    int
	// start 是清仓开始时各标的的持仓：清仓期间持仓不能变号、不能变大。
	start map[string]shared.Decimal
	cross []string
}

func (c *chaosExchange) Exchange() exchange.Exchange { return exchange.ExchangeBinance }
func (c *chaosExchange) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	return c.instruments, nil
}
func (c *chaosExchange) SetLeverage(context.Context, exchange.SymbolKey, shared.Decimal) error {
	return nil
}
func (c *chaosExchange) SetMarginMode(context.Context, exchange.SymbolKey, exchange.MarginMode) error {
	return nil
}
func (c *chaosExchange) mark(symbol string) shared.Decimal {
	return shared.MustDecimal(strconv.FormatFloat(c.w.price[c.coin[symbol]], 'f', 4, 64))
}
func (c *chaosExchange) GetQuote(_ context.Context, key exchange.SymbolKey) (execution.MarketQuote, error) {
	p := c.mark(key.Symbol)
	return execution.MarketQuote{Bid: p, Ask: p, Last: p, SourceTime: c.w.now}, nil
}
func (c *chaosExchange) GetReferencePrice(_ context.Context, key exchange.SymbolKey) (exchange.ReferencePrice, error) {
	return exchange.ReferencePrice{Price: c.mark(key.Symbol), UpdatedAt: c.w.now}, nil
}
func (c *chaosExchange) flaky() error {
	if !c.calm && c.r.Intn(25) == 0 {
		return &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: errors.New("读接口超时")}
	}
	return nil
}
func (c *chaosExchange) snapshot() exchange.AccountSnapshot {
	if c.spot {
		// 现货只给余额；挂单冻结放在 Locked。
		lockedCash := shared.Zero()
		lockedCoin := map[string]shared.Decimal{}
		for _, o := range c.orders {
			if o.LimitPrice == nil || o.TimeInForce != exchange.TimeInForceGTC || (o.Status != exchange.OrderStatusOpen && o.Status != exchange.OrderStatusPartiallyFilled) {
				continue
			}
			left := o.Quantity.Sub(o.FilledQuantity)
			if o.Side == exchange.SideBuy {
				lockedCash = lockedCash.Add(left.Mul(*o.LimitPrice))
			} else {
				lockedCoin[o.ExchangeSymbol] = lockedCoin[o.ExchangeSymbol].Add(left)
			}
		}
		out := exchange.AccountSnapshot{ExchangeUpdatedAt: c.w.now, Present: exchange.AccountSnapshotPresence{Balances: true}}
		out.Balances = append(out.Balances, exchange.AssetBalance{Wallet: exchange.WalletSpot, Asset: "USDT", Available: c.wallet.Sub(lockedCash), Locked: lockedCash, Total: c.wallet})
		for _, i := range c.instruments {
			if total := c.position[i.ExchangeSymbol]; !total.IsZero() {
				out.Balances = append(out.Balances, exchange.AssetBalance{Wallet: exchange.WalletSpot, Asset: i.BaseAsset, Available: total.Sub(lockedCoin[i.ExchangeSymbol]), Locked: lockedCoin[i.ExchangeSymbol], Total: total})
			}
		}
		return out
	}
	upnl, margin := shared.Zero(), shared.Zero()
	for symbol, quantity := range c.position {
		m := c.mark(symbol)
		upnl = upnl.Add(quantity.Mul(m.Sub(c.entry[symbol])))
		margin = margin.Add(quantity.Abs().Mul(m).Div(c.leverage))
	}
	equity := c.wallet.Add(upnl)
	available := equity.Sub(margin)
	if available.IsNegative() {
		available = shared.Zero()
	}
	return exchange.AccountSnapshot{
		Balances: []exchange.AssetBalance{{Wallet: exchange.WalletFutures, Asset: "USDT", Available: available, Total: c.wallet}},
		Equity:   equity, AvailableFunds: available, UsedMargin: margin, MaintenanceMargin: shared.Zero(), UnrealizedPnL: upnl, ExchangeUpdatedAt: c.w.now,
		Present: exchange.AccountSnapshotPresence{Balances: true, Equity: true, AvailableFunds: true, UsedMargin: true, MaintenanceMargin: true, UnrealizedPnL: true},
	}
}
func (c *chaosExchange) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	if err := c.flaky(); err != nil {
		return exchange.AccountSnapshot{}, err
	}
	return c.snapshot(), nil
}
func (c *chaosExchange) positionOf(symbol string) exchange.Position {
	m := c.mark(symbol)
	quantity := c.position[symbol]
	return exchange.Position{Market: exchange.MarketTypeSwap, ExchangeSymbol: symbol, PositionSide: exchange.PositionSideNet, SignedQuantity: quantity, EntryPrice: c.entry[symbol],
		MarkPrice: m, Leverage: c.leverage, MarginMode: exchange.MarginModeCross, UsedMargin: quantity.Abs().Mul(m).Div(c.leverage), UnrealizedPnL: quantity.Mul(m.Sub(c.entry[symbol])), ExchangeUpdatedAt: c.w.now}
}
func (c *chaosExchange) ListPositionSnapshots(context.Context) ([]exchange.Position, error) {
	if err := c.flaky(); err != nil {
		return nil, err
	}
	if c.spot {
		return nil, nil
	}
	var out []exchange.Position
	for _, i := range c.instruments {
		if !c.position[i.ExchangeSymbol].IsZero() {
			out = append(out, c.positionOf(i.ExchangeSymbol))
		}
	}
	return out, nil
}
func (c *chaosExchange) ListOpenOrders(context.Context) ([]exchange.Order, error) {
	if err := c.flaky(); err != nil {
		return nil, err
	}
	var ids []string
	for id := range c.orders {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []exchange.Order
	for _, id := range ids {
		if o := c.orders[id]; o.Status == exchange.OrderStatusOpen || o.Status == exchange.OrderStatusPartiallyFilled {
			out = append(out, *o)
		}
	}
	return out, nil
}
func (c *chaosExchange) ListRecentFills(_ context.Context, key exchange.SymbolKey, cursor string) ([]exchange.Fill, string, error) {
	if err := c.flaky(); err != nil {
		return nil, cursor, err
	}
	from := 0
	if cursor != "" {
		from, _ = strconv.Atoi(strings.TrimPrefix(cursor, "T"))
	}
	var out []exchange.Fill
	next := cursor
	for _, fill := range c.fills {
		id, _ := strconv.Atoi(strings.TrimPrefix(fill.ExchangeTradeID, "T"))
		if fill.ExchangeSymbol == key.Symbol && id > from {
			out = append(out, fill)
			next = fill.ExchangeTradeID
		}
	}
	return out, next, nil
}
func (c *chaosExchange) GetOrder(_ context.Context, _ exchange.SymbolKey, clientID string) (exchange.Order, error) {
	if err := c.flaky(); err != nil {
		return exchange.Order{}, err
	}
	if o, ok := c.orders[clientID]; ok {
		return *o, nil
	}
	return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
}
func (c *chaosExchange) GetOrderByExchangeID(ctx context.Context, key exchange.SymbolKey, id string) (exchange.Order, error) {
	for client, o := range c.orders {
		if o.ExchangeOrderID == id {
			return c.GetOrder(ctx, key, client)
		}
	}
	return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2013"}
}

// push 把推送放进队列：可能丢、可能重复。
func (c *chaosExchange) push(event func(context.Context, *accountsync.Service) error) {
	if !c.calm && c.r.Float64() < c.loss {
		return
	}
	c.queue = append(c.queue, event)
	if !c.calm && c.r.Intn(10) == 0 {
		c.queue = append(c.queue, event)
	}
}

func (c *chaosExchange) fill(o *exchange.Order, quantity shared.Decimal, price shared.Decimal, role string) {
	c.seq++
	signed := quantity
	if o.Side == exchange.SideSell {
		signed = quantity.Neg()
	}
	before := c.position[o.ExchangeSymbol]
	realized := shared.Zero()
	if !before.IsZero() && before.IsNegative() != signed.IsNegative() {
		closing := quantity
		if before.Abs().Cmp(closing) < 0 {
			closing = before.Abs()
		}
		direction := shared.MustDecimal("1")
		if before.IsNegative() {
			direction = direction.Neg()
		}
		realized = price.Sub(c.entry[o.ExchangeSymbol]).Mul(closing).Mul(direction)
	}
	after := before.Add(signed)
	if c.start != nil {
		if started := c.start[o.ExchangeSymbol]; after.Abs().Cmp(started.Abs()) > 0 || (!after.IsZero() && after.IsNegative() != started.IsNegative()) {
			c.cross = append(c.cross, fmt.Sprintf("%s %s %s：%s → %s（清仓开始时 %s）", o.ExchangeSymbol, o.Side, quantity, before, after, started))
		}
	}
	switch {
	case after.IsZero():
		c.entry[o.ExchangeSymbol] = shared.Zero()
	case before.IsZero() || before.IsNegative() != after.IsNegative():
		c.entry[o.ExchangeSymbol] = price
	case after.Abs().Cmp(before.Abs()) > 0:
		c.entry[o.ExchangeSymbol] = c.entry[o.ExchangeSymbol].Mul(before.Abs()).Add(price.Mul(quantity)).Div(after.Abs())
	}
	c.position[o.ExchangeSymbol] = after
	fee := quantity.Mul(price).Mul(shared.MustDecimal("0.0005"))
	feeAsset := "USDT"
	if c.spot {
		realized = shared.Zero()
		c.wallet = c.wallet.Sub(signed.Mul(price))
		if o.Side == exchange.SideBuy {
			// 现货买入的手续费从买到的币里扣。
			feeAsset = c.coin[o.ExchangeSymbol]
			fee = quantity.Mul(shared.MustDecimal("0.001"))
			after = after.Sub(fee)
			c.position[o.ExchangeSymbol] = after
		} else {
			fee = quantity.Mul(price).Mul(shared.MustDecimal("0.001"))
			c.wallet = c.wallet.Sub(fee)
		}
	} else {
		c.wallet = c.wallet.Add(realized).Sub(fee)
	}
	total := o.FilledQuantity.Add(quantity)
	o.AveragePrice = o.AveragePrice.Mul(o.FilledQuantity).Add(price.Mul(quantity)).Div(total)
	o.FilledQuantity = total
	o.UpdatedAt = c.w.now
	if total.Cmp(o.Quantity) >= 0 {
		o.Status = exchange.OrderStatusFilled
	} else {
		o.Status = exchange.OrderStatusPartiallyFilled
	}
	item := exchange.Fill{ExchangeTradeID: fmt.Sprintf("T%d", c.seq), ExchangeOrderID: o.ExchangeOrderID, ClientOrderID: o.ClientOrderID, Market: o.Market, ExchangeSymbol: o.ExchangeSymbol,
		Side: o.Side, PositionSide: o.PositionSide, Quantity: quantity, Price: price, Fee: fee, FeeAsset: feeAsset, RealizedPnL: realized, SettlementAsset: "USDT", LiquidityRole: role, TradedAt: c.w.now}
	c.fills = append(c.fills, item)
	snapshot := *o
	position := c.positionOf(o.ExchangeSymbol)
	account := c.snapshot()
	c.log = append(c.log, fmt.Sprintf("成交 %s %s %s 量=%s 价=%s → 持仓 %s", item.ExchangeTradeID, o.ClientOrderID[max(0, len(o.ClientOrderID)-8):], o.Side, quantity, price, after))
	c.push(func(ctx context.Context, s *accountsync.Service) error {
		_, err := s.ApplyFill(ctx, testAccount, item)
		return err
	})
	c.push(func(ctx context.Context, s *accountsync.Service) error {
		return s.ApplyOrder(ctx, testAccount, snapshot)
	})
	if !c.spot {
		c.push(func(ctx context.Context, s *accountsync.Service) error {
			return s.ApplyPosition(ctx, testAccount, position)
		})
	}
	c.push(func(ctx context.Context, s *accountsync.Service) error {
		return s.ApplyAccountSnapshot(ctx, testAccount, account)
	})
}

func (c *chaosExchange) finish(o *exchange.Order, status exchange.OrderStatus) {
	o.Status, o.UpdatedAt = status, c.w.now
	snapshot := *o
	c.push(func(ctx context.Context, s *accountsync.Service) error {
		return s.ApplyOrder(ctx, testAccount, snapshot)
	})
}

func (c *chaosExchange) PlaceOrder(_ context.Context, request exchange.OrderRequest) (exchange.Order, error) {
	if o, ok := c.orders[request.ClientOrderID]; ok {
		c.log = append(c.log, "重复的客户端单号 "+request.ClientOrderID)
		return *o, &exchange.Error{Kind: exchange.ErrorRejected, Code: "-4116"}
	}
	roll := c.r.Intn(100)
	if c.calm {
		roll = 99
	}
	switch {
	case roll < 4:
		return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: errors.New("超时，未受理")}
	case roll < 7:
		return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorRejected, Code: "-4131", Err: errors.New("对手价超出百分比限制")}
	case roll < 9:
		return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderRateLimited, Code: "-1015"}
	}
	c.seq++
	c.accepted++
	quantity := request.Quantity
	o := &exchange.Order{Market: request.Market, ExchangeOrderID: fmt.Sprintf("X%d", c.seq), ClientOrderID: request.ClientOrderID, ExchangeSymbol: request.ExchangeSymbol,
		OrderType: request.OrderType, TimeInForce: request.NativeTimeInForce(), Side: request.Side, PositionSide: request.PositionSide, Quantity: quantity, ReduceOnly: request.ReduceOnly,
		LimitPrice: request.LimitPrice, Status: exchange.OrderStatusOpen, CreatedAt: c.w.now, UpdatedAt: c.w.now}
	if request.ReduceOnly {
		held := c.position[o.ExchangeSymbol]
		if held.IsZero() || held.IsNegative() == (o.Side == exchange.SideSell) {
			return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorRejected, Code: "-2022", Err: errors.New("只减仓被拒")}
		}
	}
	price := c.mark(o.ExchangeSymbol)
	if c.spot {
		snapshot := c.snapshot()
		for _, balance := range snapshot.Balances {
			need := quantity
			asset := c.coin[o.ExchangeSymbol]
			if o.Side == exchange.SideBuy {
				asset, need = "USDT", quantity.Mul(price)
				if o.LimitPrice != nil {
					need = quantity.Mul(*o.LimitPrice)
				}
			}
			if balance.Asset == asset && balance.Available.Cmp(need) < 0 {
				return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorInsufficientBalance, Code: "-2010", Err: errors.New("余额不足")}
			}
		}
	}
	if o.ReduceOnly {
		if held := c.position[o.ExchangeSymbol].Abs(); quantity.Cmp(held) > 0 {
			c.oversize++
			quantity = held
		}
	}
	c.orders[request.ClientOrderID] = o
	ack := *o
	if c.r.Intn(2) == 0 {
		price = price.Mul(shared.MustDecimal([]string{"1.0005", "0.9995"}[c.r.Intn(2)]))
	}
	marketable := o.LimitPrice == nil || (o.Side == exchange.SideBuy && o.LimitPrice.Cmp(price) >= 0) || (o.Side == exchange.SideSell && o.LimitPrice.Cmp(price) <= 0)
	step := shared.Zero()
	for _, i := range c.instruments {
		if i.ExchangeSymbol == o.ExchangeSymbol {
			step = i.ExchangeQuantityStep.Mul(i.ContractValue)
		}
	}
	kind := c.r.Intn(10)
	if c.calm {
		kind = 9
	}
	gtc := o.TimeInForce == exchange.TimeInForceGTC
	if marketable && !gtc {
		switch {
		case kind < 2 && o.OrderType == exchange.OrderTypeLimit: // 零成交
		case kind < 5 && o.OrderType == exchange.OrderTypeLimit: // 部分成交
			part := shared.FloorToStep(quantity.Mul(shared.MustDecimal(strconv.FormatFloat(0.1+0.8*c.r.Float64(), 'f', 3, 64))), step)
			if part.Cmp(shared.Zero()) > 0 {
				c.fill(o, part, price, "TAKER")
			}
		case kind < 7: // 分两笔全部成交
			half := shared.FloorToStep(quantity.Div(shared.MustDecimal("2")), step)
			if half.Cmp(shared.Zero()) > 0 && half.Cmp(quantity) < 0 {
				c.fill(o, half, price, "TAKER")
				c.fill(o, quantity.Sub(half), price, "TAKER")
			} else {
				c.fill(o, quantity, price, "TAKER")
			}
		default:
			c.fill(o, quantity, price, "TAKER")
		}
	}
	if !gtc && o.Status != exchange.OrderStatusFilled {
		// 币安 IOC 剩余部分的终态是 EXPIRED，OKX 是 canceled。
		c.finish(o, []exchange.OrderStatus{exchange.OrderStatusExpired, exchange.OrderStatusCanceled}[c.r.Intn(2)])
	}
	c.log = append(c.log, fmt.Sprintf("受理 %s %s %s 量=%s 减仓=%t → %s 成交 %s", o.ClientOrderID[max(0, len(o.ClientOrderID)-8):], o.ExchangeSymbol, o.Side, quantity, o.ReduceOnly, o.Status, o.FilledQuantity))
	if roll < 17 {
		return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: errors.New("超时，但已受理")}
	}
	if c.r.Intn(2) == 0 {
		return ack, nil
	}
	return *o, nil
}

func (c *chaosExchange) CancelOrder(_ context.Context, request exchange.CancelOrderRequest) (exchange.Order, error) {
	if err := c.flaky(); err != nil {
		return exchange.Order{}, err
	}
	for id, o := range c.orders {
		if id == request.ClientOrderID || (request.ExchangeOrderID != "" && o.ExchangeOrderID == request.ExchangeOrderID) {
			if o.Status != exchange.OrderStatusOpen && o.Status != exchange.OrderStatusPartiallyFilled {
				return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2011"}
			}
			c.finish(o, exchange.OrderStatusCanceled)
			return *o, nil
		}
	}
	return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "-2011"}
}

// tick 撮合挂着的 GTC 单：随机成交一部分。
func (c *chaosExchange) tick() {
	var ids []string
	for id, o := range c.orders {
		if o.Status == exchange.OrderStatusOpen || o.Status == exchange.OrderStatusPartiallyFilled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		o := c.orders[id]
		if c.r.Intn(3) == 0 {
			c.fill(o, o.Quantity.Sub(o.FilledQuantity), *o.LimitPrice, "MAKER")
		}
	}
}

// 批量发单是并发的，各笔共用一个随机源，同一个种子每次跑的细节会有出入。
func TestRandomLiveChaos(t *testing.T) {
	for _, c := range []struct {
		name          string
		spot, flatten bool
	}{{"合约", false, false}, {"现货", true, false}, {"合约清仓", false, true}, {"现货清仓", true, true}} {
		t.Run(c.name, func(t *testing.T) { runLiveChaos(t, c.spot, c.flatten) })
	}
}

// runLiveChaos 跑一批随机世界；flatten 为真时最后一步改成在故障里整组清仓。
func runLiveChaos(t *testing.T, spot, flatten bool) {
	seeds, from := 10, 0
	if v := os.Getenv("MOOX_RANDOM_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	if v := os.Getenv("MOOX_RANDOM_FROM"); v != "" {
		from, _ = strconv.Atoi(v)
	}
	market, marketName := exchange.MarketTypeSwap, "swap"
	if spot {
		market, marketName = exchange.MarketTypeSpot, "spot"
	}
	stats, problems := map[string]int{}, map[string]int{}
	report := func(kind string, seed, step int, format string, args ...any) {
		problems[kind]++
		if problems[kind] <= 3 {
			t.Errorf("【"+kind+"】seed=%d step=%d "+format, append([]any{seed, step}, args...)...)
		}
	}
	coins := []string{"AAA", "BBB", "CCC", "DDD"}
	for seed := from; seed < from+seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		ctx := spacecontext.WithSpaceID(context.Background(), testSpace)
		w := &randomWorld{now: time.Now().UTC().Add(time.Hour), price: map[string]float64{}, down: map[string]bool{}}
		clock := func() time.Time { return w.now }
		c := &chaosExchange{r: r, w: w, coin: map[string]string{}, orders: map[string]*exchange.Order{}, position: map[string]shared.Decimal{}, entry: map[string]shared.Decimal{},
			wallet: shared.MustDecimal("20000"), leverage: shared.MustDecimal([]string{"2", "5"}[r.Intn(2)]), loss: []float64{0, 0.1, 0.5, 1}[r.Intn(4)], spot: spot}
		if spot {
			c.leverage = shared.MustDecimal("1")
		}
		leverages := store.LeverageSettings{}
		for _, coin := range coins {
			w.price[coin] = math.Pow(10, r.Float64()*4-0.5)
			digits := max(0, int(math.Ceil(math.Log10(w.price[coin])))+r.Intn(2)-1)
			step := strconv.FormatFloat(math.Pow(10, -float64(digits)), 'f', digits, 64)
			c.instruments = append(c.instruments, exchange.Instrument{Exchange: exchange.ExchangeBinance, MarketType: market, ExchangeSymbol: coin + "USDT",
				InstrumentID: coin + "-USDT-" + exchange.InstrumentSuffix(market), BaseAsset: coin, QuoteAsset: "USDT", SettlementAsset: "USDT", Linear: !spot,
				ContractValue: shared.MustDecimal("1"), ContractValueAsset: coin, ExchangeQuantityStep: shared.MustDecimal(step), MinExchangeQuantity: shared.MustDecimal(step),
				PriceTick: shared.MustDecimal("0.0001"), MinNotional: shared.MustDecimal("5"), Status: "TRADING", ExchangeUpdatedAt: w.now})
			c.coin[coin+"USDT"] = coin
			if !spot {
				leverages[coin+"-USDT-"+exchange.InstrumentSuffix(exchange.MarketTypeSwap)] = c.leverage.String()
			}
		}
		db, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
		require.NoError(t, err)
		settings := map[string]any{}
		if r.Intn(4) == 0 {
			settings["order_mode"] = "MARKET"
		}
		if r.Intn(3) == 0 {
			settings["resting_ratio"], settings["resting_ttl_seconds"] = []string{"0.3", "1"}[r.Intn(2)], 60
		}
		if r.Intn(3) == 0 {
			settings["max_child_notional"], settings["randomize_split"] = "3000", r.Intn(2) == 0
		}
		settingsJSON, _ := json.Marshal(settings)
		logicalID := "logical-live"
		marginMode := "CROSS"
		if spot {
			marginMode = ""
		}
		require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
			if err := tx.CreateTradingAccount(store.TradingAccountRecord{SpaceID: testSpace, TradingAccountID: testAccount, Name: "实盘替身", Exchange: "binance", Markets: []string{marketName},
				ExecutionMode: "LIVE", Environment: "TESTNET", CredentialSecretID: "mock-only", SettlementAsset: "USDT", MarginMode: marginMode, Status: "ENABLED", Ready: true, LeverageSettings: leverages}); err != nil {
				return err
			}
			for _, i := range c.instruments {
				if err := tx.UpsertInstrument(store.InstrumentRecord{Exchange: "binance", Environment: "TESTNET", MarketType: marketName, ExchangeSymbol: i.ExchangeSymbol, InstrumentID: i.InstrumentID, BaseAsset: i.BaseAsset,
					QuoteAsset: "USDT", SettlementAsset: "USDT", Linear: !spot, ContractValue: "1", ContractValueAsset: i.BaseAsset, ExchangeQuantityStep: i.ExchangeQuantityStep.String(), MinExchangeQuantity: i.MinExchangeQuantity.String(),
					PriceTick: "0.0001", MinNotional: "5", MaxBuyPriceRatio: "0", MinSellPriceRatio: "0", Status: "TRADING", ExchangeUpdatedAt: w.now.UnixMilli()}); err != nil {
					return err
				}
			}
			if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{SpaceID: testSpace, LogicalAccountID: logicalID, Name: "随机实盘组合", Environment: "TESTNET", SettlementAsset: "USDT", OrderSettingsJSON: string(settingsJSON), PauseReason: "configure"}); err != nil {
				return err
			}
			if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{SpaceID: testSpace, LogicalAccountID: logicalID, TradingAccountID: testAccount, Enabled: true, Priority: 1}); err != nil {
				return err
			}
			return tx.ResumeLogicalAccount(testSpace, logicalID)
		}))
		adapters := randomAdapters{testAccount: &lockedChaos{c: c}}
		accounts := &accountapp.Service{Store: db, SessionState: readySession(true)}
		reducer := &fillreduce.Reducer{Store: db, Now: clock}
		equity := &equityapp.Service{Store: db, Adapters: adapters, Now: clock, SourceMaxAge: time.Minute}
		syncer := &accountsync.Service{Store: db, Adapters: adapters, SessionState: readySession(true), Fills: reducer, Now: clock, Equity: equity}
		orders := &orderapp.Service{Store: db, Validator: orderapp.Validator{Accounts: accounts, Instruments: instrumentSource{store: db}, Positions: positionSource{store: db}, Now: clock, Quotes: adapters,
			MaxReferenceAge: time.Minute, MaxChildNotional: shared.MustDecimal("1000000"), MaxLeverage: shared.MustDecimal("20"), FeeBufferRate: shared.MustDecimal("0.001")},
			Adapters: adapters, Syncer: syncBridge{service: syncer}, Now: clock, UnknownLookupWindow: 5 * time.Second}
		syncer.Orders = orders
		prices := targetapp.ExchangePriceSource{Adapters: adapters, Now: clock}
		options := eventconsumer.TargetOptions{Store: db, Now: clock, WeightResolver: &targetapp.WeightResolver{Store: db, Prices: prices, Equity: equity, Now: clock}}
		executor := &targetapp.Executor{Store: db, Orders: orders, Prices: prices, Now: clock, Equity: equity, MinBatchInterval: time.Second}
		c.calm = true
		if _, err := syncer.SyncAccountFull(ctx, testAccount); err != nil {
			t.Fatalf("seed=%d 首次同步：%v", seed, err)
		}
		deliver := func(all bool) {
			for len(c.queue) > 0 && (all || r.Intn(4) > 0) {
				at := 0
				if !c.calm && r.Intn(5) == 0 {
					at = r.Intn(min(len(c.queue), 4)) // 少量乱序
				}
				event := c.queue[at]
				rest := make([]func(context.Context, *accountsync.Service) error, 0, len(c.queue))
				rest = append(rest, c.queue[:at]...)
				rest = append(rest, c.queue[at+1:]...)
				c.queue = rest
				if event == nil {
					t.Fatal("空事件")
				}
				if err := event(ctx, syncer); err != nil {
					stats["推送处理报错："+short(err)]++
				}
			}
		}
		detail := func() string {
			var b strings.Builder
			list, _, _ := db.ListOrders(ctx, testSpace, store.OrderQuery{TradingAccountID: testAccount, Limit: 40})
			for i := len(list) - 1; i >= 0; i-- {
				o := list[i]
				fmt.Fprintf(&b, "\n    库 %s %s %s 量=%s 成交=%s %s 原因=%s", o.ClientOrderID[max(0, len(o.ClientOrderID)-8):], o.ExchangeSymbol, o.Side, o.Quantity, o.FilledQuantity, o.State, o.RejectReason)
			}
			for _, line := range c.log[max(0, len(c.log)-30):] {
				b.WriteString("\n    所 " + line)
			}
			return b.String()
		}
		for step := 1; step <= 4; step++ {
			w.now = w.now.Add(5 * time.Minute)
			for _, coin := range coins {
				w.price[coin] *= 1 + (r.Float64()-0.5)*0.1
			}
			c.calm = true
			deliver(true)
			if _, err := syncer.SyncAccount(ctx, testAccount); err != nil {
				stats["目标前同步报错："+short(err)]++
			}
			lev, _ := strconv.ParseFloat(c.leverage.String(), 64)
			left := 0.7 * lev
			var targets []randomTarget
			if step < 4 {
				for _, coin := range coins {
					if r.Intn(3) == 0 {
						continue
					}
					weight := math.Min(math.Round(r.Float64()*60)/100, left)
					left -= weight
					if !spot && r.Intn(2) == 0 {
						weight = -weight
					}
					targets = append(targets, randomTarget{coin, marketName, weight})
				}
			}
			if step == 4 && flatten {
				ops := &operator.Service{Store: db, Orders: orders, Syncer: syncBridge{service: syncer}, Prices: prices, Equity: equity, Now: clock, FlattenMaxAttempts: 3, FlattenRetryInterval: time.Millisecond}
				c.start = map[string]shared.Decimal{}
				for symbol, quantity := range c.position {
					c.start[symbol] = quantity
				}
				flatten := func(id string, rounds, calmAfter int) string {
					status := ""
					if _, err := ops.FlattenLogicalAccount(ctx, operator.FlattenCommand{SpaceID: testSpace, ActionID: id, LogicalAccountID: logicalID, Reason: "随机清仓"}); err != nil {
						stats["发起清仓返回错误："+short(err)]++
					}
					for round := 0; round < rounds; round++ {
						if round == calmAfter {
							c.calm = true
						}
						action, err := db.GetOperatorAction(ctx, testSpace, id)
						if err != nil {
							return "没有登记动作：" + err.Error()
						}
						status = action.Status
						if status != "RUNNING" {
							break
						}
						if err := ops.ResumeOperatorAction(ctx, action); err != nil {
							stats["清仓继续执行返回错误："+short(err)]++
						}
						c.tick()
						w.now = w.now.Add(2 * time.Second)
						deliver(false)
						if _, err := syncer.SyncAccountLight(ctx, testAccount); err != nil {
							stats["轻量同步报错："+short(err)]++
						}
					}
					return status
				}
				c.calm = r.Intn(5) == 0
				first := flatten(fmt.Sprintf("flat-%d-1", seed), 60, 40)
				stats["第一次清仓 "+first]++
				c.calm = true
				deliver(true)
				w.now = w.now.Add(time.Minute)
				for i := 0; i < 2; i++ {
					_, _ = syncer.SyncAccountReconcile(ctx, testAccount)
					w.now = w.now.Add(30 * time.Second)
				}
				open := func() string {
					var out []string
					for _, i := range c.instruments {
						q := c.position[i.ExchangeSymbol]
						if spot {
							q = shared.FloorToStep(q, i.ExchangeQuantityStep) // 现货的零头卖不掉
							if value, _ := strconv.ParseFloat(q.String(), 64); value*w.price[c.coin[i.ExchangeSymbol]] < 5 {
								continue // 低于最小名义金额，卖不掉
							}
						}
						if !q.IsZero() {
							out = append(out, i.ExchangeSymbol+"="+q.String())
						}
					}
					return strings.Join(out, ",")
				}
				if first == "COMPLETED" && open() != "" {
					report("清仓写已完成但交易所还有持仓", seed, step, "%s%s", open(), detail())
				}
				if first != "COMPLETED" {
					second := flatten(fmt.Sprintf("flat-%d-2", seed), 60, 0)
					stats["再清一次 "+second]++
					deliver(true)
					if second != "COMPLETED" || open() != "" {
						report("故障结束后再清一次仍没清完", seed, step, "状态=%s 剩余=%s%s", second, open(), detail())
					}
				}
				if len(c.cross) > 0 {
					report("清仓期间持仓变大或反向", seed, step, "%v%s", c.cross, detail())
				}
				if c.oversize > 0 {
					stats["只减仓单数量超过持仓（交易所按持仓截断）"] += c.oversize
				}
				for _, o := range c.orders {
					if o.Status == exchange.OrderStatusOpen || o.Status == exchange.OrderStatusPartiallyFilled {
						report("清仓后交易所还有挂单", seed, step, "%s%s", o.ClientOrderID, detail())
					}
				}
				stats["清仓"]++
				continue
			}
			targetID := fmt.Sprintf("L-%d-%d", seed, step)
			accepted := eventconsumer.HandleTarget(ctx, randomDelivery(t, w.now, logicalID, targetID, targets), options)
			if accepted.Decision != jetstream.ACK {
				stats["目标没被接受："+short(accepted.Err)]++
				continue
			}
			stats["目标"]++
			atStart := map[string]float64{}
			for symbol, quantity := range c.position {
				q, _ := strconv.ParseFloat(quantity.String(), 64)
				atStart[symbol] = math.Abs(q) * w.price[c.coin[symbol]]
			}
			c.calm = r.Intn(5) == 0
			status, lastErr := "", error(nil)
			for round := 0; round < 160; round++ {
				if round == 100 {
					c.calm = true // 故障结束，应当能收敛
				}
				result, err := executor.Converge(ctx, testSpace, logicalID)
				status, lastErr = result.Status, err
				if err != nil {
					stats["收敛返回错误："+short(err)]++
				}
				c.tick()
				w.now = w.now.Add(time.Second)
				deliver(false)
				// 会话的行为：推送处理后做轻量同步；每 30 秒对账一次。
				if round%30 == 29 {
					deliver(true)
					if _, err := syncer.SyncAccountReconcile(ctx, testAccount); err != nil {
						stats["对账报错："+short(err)]++
					}
				} else if _, err := syncer.SyncAccountLight(ctx, testAccount); err != nil {
					stats["轻量同步报错："+short(err)]++
				}
				if status == targetapp.StatusConverged && len(c.queue) == 0 {
					break
				}
			}
			stats["状态 "+status]++
			// 收尾：推送送完、对账两次。
			c.calm = true
			deliver(true)
			w.now = w.now.Add(time.Minute)
			for i := 0; i < 3; i++ {
				if _, err := syncer.SyncAccountReconcile(ctx, testAccount); err != nil {
					stats["收尾对账报错："+short(err)]++
				}
				w.now = w.now.Add(30 * time.Second)
			}
			logical, err := db.GetLogicalAccount(ctx, testSpace, logicalID)
			require.NoError(t, err)
			if logical.PauseReason != "" {
				report("组合被自动暂停", seed, step, "%s：%s%s", logical.PauseSource, logical.PauseReason, detail())
				require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error { return tx.ResumeLogicalAccount(testSpace, logicalID) }))
			}
			// 库里的持仓与交易所一致。
			positions, err := db.ListPositions(ctx, testSpace, testAccount, exchange.SymbolKey{})
			require.NoError(t, err)
			local := map[string]shared.Decimal{}
			for _, p := range positions {
				local[p.ExchangeSymbol] = decimal(p.SignedQuantity)
			}
			if spot {
				account, err := db.GetTradingAccountByID(ctx, testAccount)
				require.NoError(t, err)
				for _, balance := range account.Snapshot.Balances {
					if balance.Asset != "USDT" {
						local[balance.Asset+"USDT"] = decimal(balance.Total)
					}
				}
			}
			for _, i := range c.instruments {
				if local[i.ExchangeSymbol].Cmp(c.position[i.ExchangeSymbol]) != 0 {
					report("持仓与交易所不一致", seed, step, "%s 库 %s 所 %s%s", i.ExchangeSymbol, local[i.ExchangeSymbol], c.position[i.ExchangeSymbol], detail())
				}
			}
			// 成交逐笔入账：库里成交数 = 交易所成交数。
			_, total, err := db.ListFills(ctx, testSpace, store.FillQuery{TradingAccountID: testAccount, Limit: 1})
			require.NoError(t, err)
			if int(total) != len(c.fills) {
				report("成交笔数不一致", seed, step, "库 %d 所 %d%s", total, len(c.fills), detail())
			}
			// 订单：库里已提交的与交易所一一对应；没有多余冻结。
			list, _, err := db.ListOrders(ctx, testSpace, store.OrderQuery{TradingAccountID: testAccount, Limit: 1000})
			require.NoError(t, err)
			// 建仓不挂：目标开始时没有持仓（或只剩零头）的标的，这份目标里不应出现 GTC 单。
			for _, o := range list {
				if o.OwnerID == targetID && o.TimeInForce == string(exchange.FillPolicyGTC) && atStart[o.ExchangeSymbol] < 5 {
					report("建仓单被挂出去", seed, step, "%s 开始时持仓 %.4f USDT 设置=%s%s", o.ExchangeSymbol, atStart[o.ExchangeSymbol], settingsJSON, detail())
				}
			}
			known := map[string]store.OrderRecord{}
			for _, o := range list {
				known[o.ClientOrderID] = o
				if orderdomain.State(o.State).Terminal() && !decimal(o.RemainingReservedQuantity).IsZero() {
					report("已结束订单还有冻结", seed, step, "%s %s", o.State, o.RemainingReservedQuantity)
				}
				if !orderdomain.State(o.State).Terminal() && status == targetapp.StatusConverged {
					remote := c.orders[o.ClientOrderID]
					if remote == nil || (remote.Status != exchange.OrderStatusOpen && remote.Status != exchange.OrderStatusPartiallyFilled) {
						report("交易所已结束而库里还挂着", seed, step, "%s %s%s", o.ClientOrderID, o.State, detail())
					}
				}
			}
			for id, remote := range c.orders {
				o, ok := known[id]
				if !ok {
					report("交易所有、库里没有的订单", seed, step, "%s", id)
					continue
				}
				if decimal(o.FilledQuantity).Cmp(remote.FilledQuantity) != 0 {
					report("订单成交数量不一致", seed, step, "%s 库 %s 所 %s%s", id, o.FilledQuantity, remote.FilledQuantity, detail())
				}
			}
			record, err := db.GetLogicalAccountTarget(ctx, testSpace, logicalID)
			require.NoError(t, err)
			if status == targetapp.StatusBlocked {
				designed := len(record.BlockedTargets) > 0
				for _, b := range record.BlockedTargets {
					if b.ReasonCode != "UNFILLED" && b.ReasonCode != "EXCHANGE_REJECTED" && b.ReasonCode != "INSUFFICIENT_FUNDS" {
						designed = false
					}
				}
				if designed {
					stats["阻塞：次数用满、被交易所拒单，或卖单被拒后没有钱买（设计内的未到位）"]++
					continue
				}
			}
			if status != targetapp.StatusConverged {
				blocked, _ := json.Marshal(record.BlockedTargets)
				report("故障结束后仍没有收敛", seed, step, "状态=%s 最后错误=%v/%s 阻塞=%s 设置=%s 目标=%v%s", status, lastErr, record.LastError, blocked, settingsJSON, targets, detail())
				continue
			}
			// 已收敛：与目标的偏差。
			snapshot := c.snapshot()
			value, _ := strconv.ParseFloat(snapshot.Equity.String(), 64)
			if spot {
				value, _ = strconv.ParseFloat(c.wallet.String(), 64)
				for _, i := range c.instruments {
					quantity, _ := strconv.ParseFloat(c.position[i.ExchangeSymbol].String(), 64)
					value += quantity * w.price[c.coin[i.ExchangeSymbol]]
				}
				if value < 15000 {
					stats["现货权益低于 15000"]++
				}
			}
			want := map[string]float64{}
			for _, target := range targets {
				want[target.coin+"USDT"] = target.weight
			}
			resting := map[string]bool{}
			for _, o := range c.orders {
				if o.Status == exchange.OrderStatusOpen || o.Status == exchange.OrderStatusPartiallyFilled {
					resting[o.ExchangeSymbol] = true
				}
			}
			for _, i := range c.instruments {
				if resting[i.ExchangeSymbol] {
					continue // 加仓、减仓单还挂着等成交
				}
				quantity, _ := strconv.ParseFloat(c.position[i.ExchangeSymbol].String(), 64)
				actual := quantity * w.price[c.coin[i.ExchangeSymbol]] / value
				if deviation := math.Abs(actual-want[i.ExchangeSymbol]) * value; deviation > 0.06*math.Abs(want[i.ExchangeSymbol])*value+0.01*value+30 {
					report("已收敛但偏离目标", seed, step, "%s 目标 %.4f 实际 %.4f 权益 %.0f 设置=%s%s", i.ExchangeSymbol, want[i.ExchangeSymbol], actual, value, settingsJSON, detail())
				}
			}
		}
		_ = db.Close()
	}
	var lines []string
	for k, v := range stats {
		lines = append(lines, fmt.Sprintf("%6d  %s", v, k))
	}
	for k, v := range problems {
		lines = append(lines, fmt.Sprintf("%6d  !!! %s", v, k))
	}
	sort.Strings(lines)
	t.Log("\n" + strings.Join(lines, "\n"))
}
