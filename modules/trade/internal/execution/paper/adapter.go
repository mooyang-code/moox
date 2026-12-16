package paper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
)

type FactStore interface {
	GetTradingAccountByID(context.Context, string) (store.TradingAccountRecord, error)
	GetPaperBalanceSnapshot(context.Context, string, string) (store.PaperBalanceSnapshot, error)
	GetOrderByClientID(context.Context, string, string, exchange.MarketType, string) (store.OrderRecord, error)
	ListActiveOrdersForAccount(context.Context, string, string) ([]store.OrderRecord, error)
	GetOrderByExchangeID(context.Context, string, string, exchange.SymbolKey, string) (store.OrderRecord, error)
	ListFills(context.Context, string, store.FillQuery) ([]store.FillRecord, int64, error)
	ListPositions(context.Context, string, string, exchange.SymbolKey) ([]store.PositionRecord, error)
}

// 编译期确认模拟盘适配器实现了会话按类型断言使用的可选能力。
var (
	_ execution.ExecutionAdapter = (*Adapter)(nil)
	_ execution.SymbolConfigurer = (*Adapter)(nil)
	_ execution.LedgerSource     = (*Adapter)(nil)
	_ execution.QuotePrefetcher  = (*Adapter)(nil)
	_ execution.ExchangeIdentity = (*Adapter)(nil)
)

// Exchange 返回模拟账户所在的场所，报价新鲜度按这个场所的交易时段判断。
func (a *Adapter) Exchange() exchange.Exchange { return exchange.Exchange(a.Account.Exchange) }

// PrefetchQuotes 交给公共行情批量预取（A 股腾讯快照一次 60 只）；公共行情不支持时什么都不做。
func (a *Adapter) PrefetchQuotes(ctx context.Context, keys []exchange.SymbolKey) error {
	if prefetcher, ok := a.MarketData.(execution.QuotePrefetcher); ok {
		return prefetcher.PrefetchQuotes(ctx, keys)
	}
	return nil
}

type Adapter struct {
	Account store.TradingAccountRecord
	Store   FactStore
	// MarketData 是无需密钥的生产公共行情源，只用于标的列表、报价、参考价与资金费率。
	MarketData execution.PublicMarketData
	// Exchanges 提供场所的交易时段：时段外拒收新单，报价新鲜度按时段判断；为空时全天按时段内处理。
	Exchanges   execution.ExchangeCatalog
	Wake        func()
	Now         func() time.Time
	mu          sync.RWMutex
	instruments map[exchange.SymbolKey]string
	// funding 是资金费结算的内存进度。
	funding fundingProgress
	// corporateActions 是 A 股模拟盘除权除息检查的内存进度（按上海交易日重置，持久化幂等靠 t_paper_corporate_actions）。
	corporateActions corporateActionProgress
}

func (a *Adapter) now() time.Time {
	if a != nil && a.Now != nil {
		return a.Now()
	}
	return time.Now().UTC()
}
func paperOrderID(account, client string) string {
	sum := sha256.Sum256([]byte(account + "\x00" + client))
	return "paper-order-" + hex.EncodeToString(sum[:12])
}

// GetAccountSnapshot 按库里的事实现算模拟账户快照：余额、冻结、T+1 锁定（从可用余额里扣掉）、合约占用保证金和浮盈亏，
// 以及由它们得出的可用资金。现货和股票持仓不在这里估值，也不给权益：落库的权益和实盘一样由统一公式算
// （application/equity，账户同步与撮合后的快照刷新都调它），所以账户里哪个币、哪只股票取不到价都不会让快照失败。
// 合约持仓要按标记价算保证金和浮盈亏（单一资金池的可用资金要扣掉它们），标记价取不到时照旧报错。
func (a *Adapter) GetAccountSnapshot(ctx context.Context) (exchange.AccountSnapshot, error) {
	if a.Store == nil {
		return a.AccountSnapshot(), nil
	}
	account, err := a.Store.GetTradingAccountByID(ctx, a.Account.TradingAccountID)
	if err != nil {
		return exchange.AccountSnapshot{}, storageError(err)
	}
	projection, err := a.Store.GetPaperBalanceSnapshot(ctx, account.SpaceID, account.TradingAccountID)
	if err != nil {
		return exchange.AccountSnapshot{}, storageError(err)
	}
	usedMargin := shared.Zero()
	unrealizedPnL := shared.Zero()
	if account.HasPositionMarket() {
		positions, positionErr := a.Store.ListPositions(ctx, account.SpaceID, account.TradingAccountID, exchange.SymbolKey{})
		if positionErr != nil {
			return exchange.AccountSnapshot{}, storageError(positionErr)
		}
		for _, position := range positions {
			quantity, parseErr := shared.ParseDecimal(position.SignedQuantity)
			if parseErr != nil {
				return exchange.AccountSnapshot{}, fmt.Errorf("%w: paper position quantity", store.ErrInvalidRecord)
			}
			if quantity.IsZero() {
				continue
			}
			entry, parseErr := shared.ParseDecimal(position.EntryPrice)
			if parseErr != nil || entry.Cmp(shared.Zero()) <= 0 {
				return exchange.AccountSnapshot{}, fmt.Errorf("%w: paper position entry price", store.ErrInvalidRecord)
			}
			leverage, parseErr := shared.ParseDecimal(position.Leverage)
			if parseErr != nil || leverage.Cmp(shared.Zero()) <= 0 {
				return exchange.AccountSnapshot{}, fmt.Errorf("%w: paper position leverage", store.ErrInvalidRecord)
			}
			mark, quoteErr := a.valuationQuote(ctx, exchange.NewSymbolKey(position.MarketType, position.ExchangeSymbol))
			if quoteErr != nil {
				return exchange.AccountSnapshot{}, quoteErr
			}
			posMargin, posPnL := tradingaccount.PaperPositionValuation(quantity, entry, mark, leverage)
			usedMargin = usedMargin.Add(posMargin)
			unrealizedPnL = unrealizedPnL.Add(posPnL)
		}
	}
	t1Locked, err := a.loadT1Locked(ctx, account)
	if err != nil {
		return exchange.AccountSnapshot{}, err
	}
	computed := tradingaccount.ComputePaperEquity(tradingaccount.PaperEquityInput{
		SettlementAsset:   account.SettlementAsset,
		HasBalanceMarket:  account.HasBalanceMarket(),
		HasPositionMarket: account.HasPositionMarket(),
		Totals:            projection.Totals,
		Locked:            projection.Reserved,
		T1Locked:          t1Locked,
		UsedMargin:        usedMargin,
		UnrealizedPnL:     unrealizedPnL,
	})
	return exchange.AccountSnapshot{
		Balances:          computed.Balances,
		AvailableFunds:    computed.AvailableFunds,
		UsedMargin:        computed.UsedMargin,
		UnrealizedPnL:     computed.UnrealizedPnL,
		ExchangeUpdatedAt: a.now(),
		Present:           exchange.AccountSnapshotPresence{Balances: true, AvailableFunds: true, UsedMargin: true, UnrealizedPnL: true},
	}, nil
}

// loadT1Locked 读当日买入（北京时间当天）不可卖数量：T+1 的场所（A 股）才查，港股与加密货币返回 nil。
func (a *Adapter) loadT1Locked(ctx context.Context, account store.TradingAccountRecord) (map[string]shared.Decimal, error) {
	if !slices.ContainsFunc(account.Markets, func(market string) bool { return exchange.RuleAt(account.Exchange, market).T1 }) {
		return nil, nil
	}
	source, ok := a.Store.(t1Source)
	if !ok {
		return nil, nil
	}
	bought, err := source.PaperT1Bought(ctx, account.SpaceID, account.TradingAccountID, exchange.T1Since(a.now()).UnixMilli())
	if err != nil {
		return nil, storageError(err)
	}
	return bought, nil
}

// t1Source 是能读当日买入数量的事实存储（*store.Store 实现）；测试替身没有实现时不扣 T+1。
type t1Source interface {
	PaperT1Bought(ctx context.Context, spaceID, accountID string, since int64) (map[string]shared.Decimal, error)
}

// valuationQuoteMaxAge 是时段内合约标记价的最长时延。
const valuationQuoteMaxAge = 10 * time.Second

// valuationQuote 用参考价给合约持仓估保证金和浮盈亏：一笔子单可能读多次快照，逐持仓请求盘口会让子单间隔随持仓数变长。
func (a *Adapter) valuationQuote(ctx context.Context, key exchange.SymbolKey) (shared.Decimal, error) {
	quote, err := a.GetReferencePrice(ctx, key)
	if err != nil {
		return shared.Zero(), err
	}
	if !strictQuoteFresh(a.Exchanges, a.Account.Exchange, quote.UpdatedAt, a.now(), valuationQuoteMaxAge) {
		return shared.Zero(), fmt.Errorf("paper: valuation quote is stale for %s", key)
	}
	if quote.Price.Cmp(shared.Zero()) <= 0 {
		return shared.Zero(), fmt.Errorf("paper: valuation quote is empty for %s", key)
	}
	return quote.Price, nil
}

func (a *Adapter) AccountSnapshot() exchange.AccountSnapshot {
	return exchange.AccountSnapshot{ExchangeUpdatedAt: a.now()}
}
func (a *Adapter) LoadInstruments(ctx context.Context) ([]exchange.Instrument, error) {
	if a.MarketData == nil {
		return nil, nil
	}
	instruments, err := a.MarketData.LoadInstruments(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[exchange.SymbolKey]string, len(instruments))
	for _, instrument := range instruments {
		native := instrument.ExchangeSymbol
		if native != "" {
			byID[exchange.NewSymbolKey(instrument.MarketType, native)] = native
		}
		if instrument.InstrumentID != "" && native != "" {
			byID[exchange.NewSymbolKey(instrument.MarketType, instrument.InstrumentID)] = native
		}
	}
	a.mu.Lock()
	a.instruments = byID
	a.mu.Unlock()
	return instruments, nil
}

func (a *Adapter) IsPartialInstrumentMarket(market exchange.MarketType) bool {
	return execution.IsPartialInstrumentMarket(a.MarketData, market)
}

// nativeSymbol 把内部标的 ID 或交易所代码换成交易所代码；同名代码按市场区分。
func (a *Adapter) nativeSymbol(ctx context.Context, key exchange.SymbolKey) (string, error) {
	a.mu.RLock()
	native, found := a.instruments[key]
	a.mu.RUnlock()
	if found {
		return native, nil
	}
	// RPC/operator paths can request a quote before the session's initial
	// snapshot. Lazily populate the same map used by runPaper so canonical
	// instrument IDs never leak into an exchange's public endpoint.
	if _, err := a.LoadInstruments(ctx); err != nil {
		return "", err
	}
	a.mu.RLock()
	native, found = a.instruments[key]
	a.mu.RUnlock()
	if found {
		return native, nil
	}
	return key.Symbol, nil
}

func (a *Adapter) GetQuote(ctx context.Context, key exchange.SymbolKey) (execution.MarketQuote, error) {
	if a.MarketData == nil {
		return execution.MarketQuote{}, fmt.Errorf("paper: public market data source is unavailable")
	}
	native, err := a.nativeSymbol(ctx, key)
	if err != nil {
		return execution.MarketQuote{}, err
	}
	return a.MarketData.GetQuote(ctx, exchange.SymbolKey{Market: key.Market, Symbol: native})
}

// GetReferencePrice 用公共行情的参考价：目标换算要一次取几百个标的，不能逐个请求盘口。
func (a *Adapter) GetReferencePrice(ctx context.Context, key exchange.SymbolKey) (exchange.ReferencePrice, error) {
	if a.MarketData == nil {
		return exchange.ReferencePrice{}, errors.New("paper: public market data is not configured")
	}
	native, err := a.nativeSymbol(ctx, key)
	if err != nil {
		return exchange.ReferencePrice{}, err
	}
	return a.MarketData.GetReferencePrice(ctx, exchange.SymbolKey{Market: key.Market, Symbol: native})
}

func (a *Adapter) ListPositionSnapshots(ctx context.Context) ([]exchange.Position, error) {
	if a.Store == nil {
		return nil, nil
	}
	rows, err := a.Store.ListPositions(ctx, a.Account.SpaceID, a.Account.TradingAccountID, exchange.SymbolKey{})
	if err != nil {
		return nil, storageError(err)
	}
	result := make([]exchange.Position, 0, len(rows))
	for _, row := range rows {
		position := exchange.Position{
			TradingAccountID: row.TradingAccountID, Market: exchange.MarketType(row.MarketType), InstrumentID: row.InstrumentID,
			ExchangeSymbol: row.ExchangeSymbol,
			PositionSide:   exchange.PositionSide(row.PositionSide),
			SignedQuantity: decimalOrZero(row.SignedQuantity), EntryPrice: decimalOrZero(row.EntryPrice),
			MarkPrice: decimalOrZero(row.MarkPrice), Leverage: decimalOrZero(row.Leverage),
			MarginMode: exchange.MarginMode(row.MarginMode), UsedMargin: decimalOrZero(row.UsedMargin),
			LiquidationPrice: decimalOrZero(row.LiquidationPrice), UnrealizedPnL: decimalOrZero(row.UnrealizedPnL),
			RealizedPnL: decimalOrZero(row.RealizedPnL), ExchangeUpdatedAt: shared.UnixMilliTime(row.ExchangeUpdatedAt),
		}
		if position.Market == exchange.MarketTypeSwap && !position.SignedQuantity.IsZero() {
			quote, quoteErr := a.GetReferencePrice(ctx, exchange.NewSymbolKey(position.Market, position.ExchangeSymbol))
			if quoteErr != nil {
				return nil, quoteErr
			}
			position.MarkPrice = quote.Price
			usedMargin, unrealizedPnL := tradingaccount.PaperPositionValuation(position.SignedQuantity, position.EntryPrice, position.MarkPrice, position.Leverage)
			position.UnrealizedPnL = unrealizedPnL
			if position.Leverage.Cmp(shared.Zero()) > 0 {
				position.UsedMargin = usedMargin
			}
		}
		result = append(result, position)
	}
	return result, nil
}
func (a *Adapter) ListOpenOrders(ctx context.Context) ([]exchange.Order, error) {
	if a.Store == nil {
		return nil, nil
	}
	rows, err := a.Store.ListActiveOrdersForAccount(ctx, a.Account.SpaceID, a.Account.TradingAccountID)
	if err != nil {
		return nil, storageError(err)
	}
	result := make([]exchange.Order, 0, len(rows))
	for _, row := range rows {
		// 查询结果已只含未结束订单；撤单中的订单不算挂单。
		if row.State == "CANCELING" || row.State == "CANCEL_UNKNOWN" {
			continue
		}
		result = append(result, orderFromRecord(row))
	}
	return result, nil
}

// ListRecentFills 对模拟盘恒为空：模拟盘成交是撮合器在同一事务里和余额、持仓一起写进库的，
// 同步时再把库里的成交读出来逐笔入账只会全部判为重复、白白持锁，没有任何作用。
func (a *Adapter) ListRecentFills(context.Context, exchange.SymbolKey, string) ([]exchange.Fill, string, error) {
	return nil, "", nil
}
func (a *Adapter) GetOrder(ctx context.Context, key exchange.SymbolKey, clientID string) (exchange.Order, error) {
	if a.Store == nil {
		return exchange.Order{}, nil
	}
	row, err := a.Store.GetOrderByClientID(ctx, a.Account.SpaceID, a.Account.TradingAccountID, key.Market, clientID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Err: err}
		}
		return exchange.Order{}, storageError(err)
	}
	if key.Symbol != "" && (row.ExchangeSymbol != key.Symbol || (key.Market != "" && row.MarketType != string(key.Market))) {
		return exchange.Order{}, fmt.Errorf("paper: symbol mismatch")
	}
	return a.normalizePaperOrder(row), nil
}
func (a *Adapter) GetOrderByExchangeID(ctx context.Context, key exchange.SymbolKey, exchangeOrderID string) (exchange.Order, error) {
	if a.Store == nil {
		return exchange.Order{}, nil
	}
	row, err := a.Store.GetOrderByExchangeID(ctx, a.Account.SpaceID, a.Account.TradingAccountID, key, exchangeOrderID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Err: err}
		}
		return exchange.Order{}, storageError(err)
	}
	return a.normalizePaperOrder(row), nil
}

func (a *Adapter) normalizePaperOrder(row store.OrderRecord) exchange.Order {
	result := orderFromRecord(row)
	// A crash can happen after the local Paper matcher accepted PlaceOrder but
	// before the execution result was persisted. Paper order IDs are derived
	// solely from account and client ID, so reconstruct the deterministic
	// exchange identity instead of leaving SubmitUnknown permanently stuck.
	if result.ExchangeOrderID == "" && (row.State == "SUBMITTING" || row.State == "SUBMIT_UNKNOWN") {
		result.ExchangeOrderID = paperOrderID(a.Account.TradingAccountID, row.ClientOrderID)
		result.Status = exchange.OrderStatusOpen
	}
	// Paper cancellation is local and deterministic. Returning the terminal
	// exchange view lets the normal account sync path run ConfirmCancel and
	// release the persisted reservation in the same reducer used by Live.
	if row.State == "CANCELING" || row.State == "CANCEL_UNKNOWN" {
		result.Status = exchange.OrderStatusCanceled
	}
	return result
}

func (a *Adapter) PlaceOrder(_ context.Context, req exchange.OrderRequest) (exchange.Order, error) {
	now := a.now()
	// 交易时段拒单收口在 ExecutionAdapter 边界：有交易时段的场所休市时直接拒绝受理新单。
	if a.Exchanges != nil && !execution.InSession(a.Exchanges, a.Account.Exchange, now) {
		return exchange.Order{}, &exchange.Error{
			Kind: exchange.ErrorRejected,
			Err:  execution.ErrOutOfSession,
		}
	}
	if a.Wake != nil {
		a.Wake()
	}
	symbol := req.ExchangeSymbol
	return exchange.Order{ExchangeOrderID: paperOrderID(a.Account.TradingAccountID, req.ClientOrderID), ClientOrderID: req.ClientOrderID, Market: req.Market, ExchangeSymbol: symbol, Status: exchange.OrderStatusOpen, CreatedAt: now, UpdatedAt: now}, nil
}
func (a *Adapter) CancelOrder(ctx context.Context, req exchange.CancelOrderRequest) (exchange.Order, error) {
	now := a.now()
	exchangeOrderID := strings.TrimSpace(req.ExchangeOrderID)
	clientOrderID := strings.TrimSpace(req.ClientOrderID)
	if a.Store != nil {
		var (
			row store.OrderRecord
			err error
		)
		switch {
		case exchangeOrderID != "":
			row, err = a.Store.GetOrderByExchangeID(ctx, a.Account.SpaceID, a.Account.TradingAccountID, req.Symbol, exchangeOrderID)
		case clientOrderID != "":
			row, err = a.Store.GetOrderByClientID(ctx, a.Account.SpaceID, a.Account.TradingAccountID, req.Symbol.Market, clientOrderID)
		default:
			return exchange.Order{}, exchange.Rejected("paper: order id is required", nil)
		}
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Err: err}
			}
			return exchange.Order{}, storageError(err)
		}
		if req.Symbol.Symbol != "" && (row.ExchangeSymbol != req.Symbol.Symbol || (req.Symbol.Market != "" && row.MarketType != string(req.Symbol.Market))) {
			return exchange.Order{}, fmt.Errorf("paper: symbol mismatch")
		}
		result := a.normalizePaperOrder(row)
		switch result.Status {
		case exchange.OrderStatusFilled, exchange.OrderStatusCanceled, exchange.OrderStatusPartiallyCanceled, exchange.OrderStatusRejected, exchange.OrderStatusExpired:
		default:
			result.Status = exchange.OrderStatusCanceled
		}
		result.UpdatedAt = now
		return result, nil
	}
	if exchangeOrderID == "" {
		exchangeOrderID = clientOrderID
	}
	return exchange.Order{
		ExchangeOrderID: exchangeOrderID,
		ClientOrderID:   clientOrderID,
		Market:          req.Symbol.Market,
		ExchangeSymbol:  req.Symbol.Symbol,
		Status:          exchange.OrderStatusCanceled,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
}

func orderFromRecord(row store.OrderRecord) exchange.Order {
	var limit *shared.Decimal
	if row.LimitPrice != nil {
		value, _ := shared.ParseDecimal(*row.LimitPrice)
		limit = &value
	}
	return exchange.Order{ExchangeOrderID: row.ExchangeOrderID, ClientOrderID: row.ClientOrderID, Market: exchange.MarketType(row.MarketType), ExchangeSymbol: row.ExchangeSymbol, OrderType: exchange.OrderType(row.OrderType), TimeInForce: exchange.TimeInForce(row.TimeInForce), Side: exchange.Side(row.Side), PositionSide: exchange.PositionSide(row.PositionSide), Quantity: decimalOrZero(row.Quantity), LimitPrice: limit, FilledQuantity: decimalOrZero(row.FilledQuantity), AveragePrice: decimalOrZero(row.AveragePrice), ReduceOnly: row.ReduceOnly, Status: exchange.OrderStatus(row.State), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
}

func decimalOrZero(raw string) shared.Decimal {
	if raw == "" {
		return shared.Zero()
	}
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero()
	}
	return value
}
func (a *Adapter) SetLeverage(context.Context, exchange.SymbolKey, shared.Decimal) error {
	return nil
}
func (a *Adapter) SetMarginMode(context.Context, exchange.SymbolKey, exchange.MarginMode) error {
	return nil
}
