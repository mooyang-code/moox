package accountsync

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/fillapply"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

var ErrServiceConfig = errors.New("trade account sync: service is not configured")

const missingOrderGrace = 5 * time.Minute

type AdapterSource interface {
	Adapter(tradingAccountID string) (execution.ExecutionAdapter, error)
}

type SessionState interface {
	Ready(tradingAccountID string) bool
}

type Metrics interface {
	Observe(tradingAccountID string, now time.Time, maxDifference float64, err error)
}

// EquityValuer 按统一权益公式（与权益采样同一个实现）算账户快照的权益。适配器给的 Equity 各按各的口径
// （币安现货和模拟盘没有、合约是 totalMarginBalance、统一账户是 accountEquity、OKX 只有结算币 cashBal），不能直接落库展示。
type EquityValuer interface {
	ValueEquity(ctx context.Context, account store.TradingAccountRecord, snapshot store.TradingAccountSnapshot, prices execution.ReferencePriceSource) (string, error)
}

type Result struct {
	FillsIngested          int
	OrdersUpdated          int
	PositionsUpdated       int
	AccountSnapshotUpdated bool
	UnknownOrdersResolved  int
	ExternalFactsImported  bool
	Ready                  bool
	// BalancePending 表示本轮完整同步没有确认待确认水位（成交或私有余额更新之后的余额）：同步请求本身成功，但余额尚未确认。
	BalancePending bool
	Warnings       []string
}

type Snapshot struct {
	Fills     []exchange.Fill
	Orders    []exchange.Order
	Positions []exchange.Position
	Account   exchange.AccountSnapshot
	// AccountReadAt 是读取账户快照前的本地时间。适配器的快照时间可能是最后变更时间，
	// 余额没变的成交之后追不上成交时间，判断新旧和清除水位都用这个时间。
	AccountReadAt time.Time
	// PositionsReadAt 是读取持仓快照前的本地时间，持仓滞后保护期从它往前算。
	PositionsReadAt time.Time
	FillCursors     store.FillCursors
	// GoneSymbols 是本轮查成交时交易所确认不存在（已下架）的标的：入账前收掉它们补不上的成交缺口（见 settleGoneFillGaps）。
	GoneSymbols []exchange.SymbolKey
	Ready       bool
	// Prices 是读这份快照的适配器，按统一公式估权益时用它取受管现货的参考价；为空时不重算权益。
	Prices execution.ReferencePriceSource
}

// positionLagGrace 是持仓滞后保护期：持仓接口可能比成交落后数秒，这段时间内的本地持仓不删、不被更旧的 REST 覆盖，
// 也不算不一致。测试网的滞后不能代表生产，不按测试网的数字收紧。
const positionLagGrace = 10 * time.Second

// syncMode 是同步范围。
type syncMode int

const (
	// syncFull 拉有上限的全集成交，用于手动同步。
	syncFull syncMode = iota
	// syncIncremental 读挂单、持仓、账户，只拉需要的标的，不推进轮转；用于撤单确认和未知订单收尾。
	syncIncremental
	// syncReconcile 是 30 秒对账：在增量基础上推进轮转，发现没有其他信号的外部成交。
	syncReconcile
	// syncLight 只读持仓和账户，补拉不一致标的的成交，用于成交事件和下单之后恢复准入。
	syncLight
)

type Service struct {
	rotationMu sync.Mutex
	rotation   map[string]int

	Store          *store.Store
	Adapters       AdapterSource
	SessionState   SessionState
	Fills          *fillapply.Applier
	Orders         *orderapp.Service
	Metrics        Metrics
	Equity         EquityValuer
	WakeTarget     func(spaceID, logicalAccountID string)
	Now            func() time.Time
	LateFillWindow time.Duration
}

// ConfirmCancel exposes the shared applier's terminal cancellation transition
// to deterministic local adapters. Paper cancellation is authoritative once
// the local adapter accepts it; the following sync only refreshes the account
// snapshot after the reservation has been released.
func (s *Service) ConfirmCancel(ctx context.Context, spaceID, orderID string) error {
	if s == nil || s.Fills == nil {
		return errors.New("trade account sync: fill applier is not configured")
	}
	return s.Fills.ConfirmCancel(ctx, spaceID, orderID)
}

// SyncAccount 是增量同步：账户、持仓、挂单都读，成交只拉需要的标的，不推进轮转。
func (s *Service) SyncAccount(ctx context.Context, tradingAccountID string) (Result, error) {
	return s.syncAccount(ctx, tradingAccountID, syncIncremental)
}

// SyncAccountReconcile 是 30 秒对账，在增量同步基础上推进轮转。
func (s *Service) SyncAccountReconcile(ctx context.Context, tradingAccountID string) (Result, error) {
	return s.syncAccount(ctx, tradingAccountID, syncReconcile)
}

// SyncAccountLight 只读持仓和账户，补拉不一致标的的成交后恢复准入。永续一致时只要 10 权重。
func (s *Service) SyncAccountLight(ctx context.Context, tradingAccountID string) (Result, error) {
	return s.syncAccount(ctx, tradingAccountID, syncLight)
}

// SyncAccountFull 拉有上限的全集成交，用于控制台手动同步。
func (s *Service) SyncAccountFull(ctx context.Context, tradingAccountID string) (Result, error) {
	return s.syncAccount(ctx, tradingAccountID, syncFull)
}

func (s *Service) syncAccount(
	ctx context.Context,
	tradingAccountID string,
	mode syncMode,
) (result Result, err error) {
	if err := s.validate(); err != nil {
		return Result{}, err
	}
	maxDifference := 0.0
	defer func() {
		if s.Metrics != nil {
			observed := err
			if observed == nil && result.BalancePending {
				// 同步请求执行成功不等于余额已确认：余额长期未追上待确认水位时，监控必须看到失败而不是“同步新鲜”
				observed = errBalanceNotConfirmed
			}
			s.Metrics.Observe(tradingAccountID, s.now(), maxDifference, observed)
		}
	}()
	scope, err := s.lockSyncScope(ctx, tradingAccountID)
	if err != nil {
		var accountErr *orderapp.AccountExecutionError
		if errors.As(err, &accountErr) {
			return s.failLock(ctx, tradingAccountID, err)
		}
		return Result{}, err
	}
	result, maxDifference, err = s.syncAccountLocked(ctx, tradingAccountID, mode)
	scope.unlockAccount()
	if err == nil && result.ExternalFactsImported {
		err = s.pauseForExternalFact(ctx, tradingAccountID)
	}
	scope.unlockExecution()
	if err != nil {
		return result, err
	}
	result, err = s.resolveUnknownOrders(ctx, tradingAccountID, result)
	if err != nil {
		var accountErr *orderapp.AccountExecutionError
		if errors.As(err, &accountErr) && accountErr.Operation == "resolve_unknown_lock" {
			_, err = s.failLock(ctx, tradingAccountID, err)
		}
		return result, err
	}
	s.wakeTarget(scope.spaceID, scope.logicalAccountID)
	return result, nil
}

// FetchStartupSnapshot 拉取会话启动所需的全量快照（账户、持仓、挂单、全量边界标的的近期成交），
// 与 syncAccountLocked 共用同一套标的范围与成交拉取逻辑。checkAbort 非空时在每步交易所调用后检查私有流是否已断开。
func (s *Service) FetchStartupSnapshot(
	ctx context.Context,
	account store.TradingAccountRecord,
	adapter execution.ExecutionAdapter,
	orderWindow time.Duration,
	checkAbort func() error,
) (Snapshot, error) {
	abort := func() error {
		if checkAbort != nil {
			return checkAbort()
		}
		return nil
	}
	accountReadAt := s.now()
	accountSnapshot, err := adapter.GetAccountSnapshot(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	if err := abort(); err != nil {
		return Snapshot{}, err
	}
	positionsReadAt := s.now()
	positions, err := adapter.ListPositionSnapshots(ctx)
	if err == nil {
		positions, err = s.FilterIsolatedPositions(ctx, account.TradingAccountID, positions)
	}
	if err != nil {
		return Snapshot{}, err
	}
	if err := abort(); err != nil {
		return Snapshot{}, err
	}
	orders, err := adapter.ListOpenOrders(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	if err := abort(); err != nil {
		return Snapshot{}, err
	}
	localOrders, err := s.Store.ListOrdersForAccount(
		ctx,
		account.SpaceID,
		account.TradingAccountID,
		s.now().Add(-orderWindow).UnixMilli(),
	)
	if err != nil {
		return Snapshot{}, err
	}
	instrumentRecords, err := s.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
	if err != nil {
		return Snapshot{}, err
	}
	symbols, err := s.BoundedFullSymbols(ctx, account, orders, localOrders, positions, instrumentRecords, accountSnapshot)
	if err != nil {
		return Snapshot{}, err
	}
	fills, cursors, goneSymbols, err := s.fetchRecentFills(ctx, adapter, account.TradingAccountID, symbols, account.FillCursors, checkAbort)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		Fills:           fills,
		Orders:          orders,
		Positions:       positions,
		Account:         accountSnapshot,
		AccountReadAt:   accountReadAt,
		PositionsReadAt: positionsReadAt,
		FillCursors:     cursors,
		GoneSymbols:     goneSymbols,
		Ready:           false,
		Prices:          adapter,
	}, nil
}

// fetchRecentFills 按标的列表拉取近期成交并推进游标；交易所确认标的不存在（已下架）时跳过并记录进 goneSymbols，游标原样保留。
func (s *Service) fetchRecentFills(
	ctx context.Context,
	adapter execution.ExecutionAdapter,
	tradingAccountID string,
	symbols []exchange.SymbolKey,
	baseCursors store.FillCursors,
	checkAbort func() error,
) ([]exchange.Fill, store.FillCursors, []exchange.SymbolKey, error) {
	fills := make([]exchange.Fill, 0)
	cursors := cloneCursors(baseCursors)
	var goneSymbols []exchange.SymbolKey
	for _, key := range symbols {
		rows, cursor, listErr := adapter.ListRecentFills(ctx, key, cursors[key.String()])
		if exchange.IsInstrumentNotFound(listErr) {
			// 交易所确认标的不存在（已下架）：没有成交可拉，跳过这个标的，不让整次同步或启动失败。
			// 成交游标原样保留：删掉的话标的一旦又查得到（误报、重新上市），币安会从 fromId=0 把全部历史成交重拉一遍。
			// 提示和补不上的成交缺口由入账快照统一处理（见 Snapshot.GoneSymbols）。
			log.WarnContextf(ctx, "标的 %s 在交易所已不存在，跳过成交查询：account=%s", key, tradingAccountID)
			goneSymbols = append(goneSymbols, key)
			continue
		}
		if listErr != nil {
			return nil, nil, nil, listErr
		}
		if checkAbort != nil {
			if err := checkAbort(); err != nil {
				return nil, nil, nil, err
			}
		}
		fills = append(fills, rows...)
		if strings.TrimSpace(cursor) != "" {
			cursors[key.String()] = cursor
		}
	}
	return fills, cursors, goneSymbols, nil
}

func (s *Service) syncAccountLocked(
	ctx context.Context,
	tradingAccountID string,
	mode syncMode,
) (Result, float64, error) {
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return Result{}, 0, err
	}
	adapter, err := s.Adapters.Adapter(tradingAccountID)
	if err != nil {
		result, failErr := s.fail(ctx, account, accountDependencyError(tradingAccountID, "adapter", err))
		return result, 0, failErr
	}

	// 轻量同步不读全部挂单（永续 40 权重、现货 80 权重），挂单由私有流和对账维护。
	var openOrders []exchange.Order
	if mode != syncLight {
		openOrders, err = s.listOpenOrders(ctx, adapter, account, mode)
		if err != nil {
			result, failErr := s.fail(ctx, account, accountDependencyError(tradingAccountID, "list_open_orders", err))
			return result, 0, failErr
		}
	}
	localOrders, err := s.Store.ListOrdersForAccount(
		ctx,
		account.SpaceID,
		account.TradingAccountID,
		s.now().Add(-s.lateFillWindow()).UnixMilli(),
	)
	if err != nil {
		result, failErr := s.fail(ctx, account, err)
		return result, 0, failErr
	}
	positionsReadAt := s.now()
	protectAfter := positionsReadAt.Add(-positionLagGrace).UnixMilli()
	positions, err := adapter.ListPositionSnapshots(ctx)
	if err == nil {
		positions, err = s.FilterIsolatedPositions(ctx, tradingAccountID, positions)
	}
	if err != nil {
		result, failErr := s.fail(ctx, account, accountDependencyError(tradingAccountID, "list_positions", err))
		return result, 0, failErr
	}
	accountReadAt := s.now()
	accountSnapshot, err := adapter.GetAccountSnapshot(ctx)
	if err != nil {
		result, failErr := s.fail(ctx, account, accountDependencyError(tradingAccountID, "snapshot", err))
		return result, 0, failErr
	}
	maxDifference := maxBalanceDifference(
		account.Snapshot.Balances,
		store.SnapshotFromExchange(accountSnapshot).Balances,
	)
	instruments, err := s.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
	if err != nil {
		result, failErr := s.fail(ctx, account, err)
		return result, maxDifference, failErr
	}
	var symbols []exchange.SymbolKey
	switch mode {
	case syncFull:
		symbols, err = s.BoundedFullSymbols(ctx, account, openOrders, localOrders, positions, instruments, accountSnapshot)
	case syncLight:
		symbols, err = s.inconsistentSymbols(ctx, account, positions, instruments, accountSnapshot, protectAfter)
	default:
		symbols, err = s.incrementalSymbols(ctx, account, openOrders, localOrders, positions, instruments, accountSnapshot,
			FullSymbols(account, openOrders, localOrders, positions, instruments, accountSnapshot), mode == syncReconcile, protectAfter)
	}
	if err != nil {
		result, failErr := s.fail(ctx, account, err)
		return result, maxDifference, failErr
	}
	fills, cursors, goneSymbols, listErr := s.fetchRecentFills(ctx, adapter, tradingAccountID, symbols, account.FillCursors, nil)
	if listErr != nil {
		result, failErr := s.fail(ctx, account, accountDependencyError(tradingAccountID, "list_fills", listErr))
		return result, maxDifference, failErr
	}

	orders := append([]exchange.Order(nil), openOrders...)
	// 外部订单可能没有客户端订单号，挂单要同时按交易所订单号比对。
	// 订单号是各市场各自的序列，现货和合约可能撞号，所以都带上市场。
	openByClient := make(map[string]struct{}, len(openOrders)*2)
	openByExchange := make(map[string]struct{}, len(openOrders))
	for _, current := range openOrders {
		openByClient[orderIdentityKey(current.Market, current.ClientOrderID)] = struct{}{}
		if cloid, ok := exchange.NormalizeCloid(current.ClientOrderID); ok {
			openByClient[orderIdentityKey(current.Market, cloid)] = struct{}{}
		}
		openByExchange[orderIdentityKey(current.Market, current.ExchangeOrderID)] = struct{}{}
	}
	var missing, gone []store.OrderRecord
	for _, local := range localOrders {
		if mode == syncLight || orderdomain.State(local.State).Terminal() {
			continue
		}
		localMarket := exchange.MarketType(local.MarketType)
		if _, found := openByClient[orderIdentityKey(localMarket, local.ClientOrderID)]; found {
			continue
		}
		if local.ExchangeCloid != "" {
			if _, found := openByClient[orderIdentityKey(localMarket, strings.ToLower(local.ExchangeCloid))]; found {
				continue
			}
		}
		if _, found := openByExchange[orderIdentityKey(localMarket, local.ExchangeOrderID)]; found && local.ExchangeOrderID != "" {
			continue
		}
		current, lookupErr := lookupLocalOrder(ctx, adapter, local)
		switch {
		case lookupErr == nil:
			orders = append(orders, current)
		case exchange.IsKind(lookupErr, exchange.ErrorOrderNotFound):
			if s.orderMissingOnExchange(local, lookupErr) {
				missing = append(missing, local)
			}
			continue
		case exchange.IsInstrumentNotFound(lookupErr):
			// 标的已下架，这笔单再也查不到：能结束的按过期结束（见 closeInstrumentGone），其余跳过，都不让整次同步失败。
			if s.instrumentGoneClosable(local) {
				gone = append(gone, local)
			}
			continue
		default:
			result, failErr := s.fail(ctx, account, accountDependencyError(tradingAccountID, "get_order", lookupErr))
			return result, maxDifference, failErr
		}
	}
	ready := account.Ready
	if s.SessionState != nil {
		ready = s.SessionState.Ready(account.TradingAccountID)
	}
	result, err := s.applySnapshot(ctx, account.TradingAccountID, Snapshot{
		Fills: fills, Orders: orders, Positions: positions,
		Account: accountSnapshot, AccountReadAt: accountReadAt, PositionsReadAt: positionsReadAt,
		FillCursors: cursors, GoneSymbols: goneSymbols, Ready: ready, Prices: adapter,
	})
	if err != nil {
		return result, maxDifference, err
	}
	for _, local := range missing {
		// 迟到成交仍可入账，领域模型允许已撤销订单继续应用成交。
		if err := s.Fills.ConfirmCancel(ctx, local.SpaceID, local.OrderID); err != nil {
			return result, maxDifference, err
		}
		latest, err := s.Store.GetOrder(ctx, local.SpaceID, local.OrderID)
		if err != nil {
			return result, maxDifference, err
		}
		// 同一轮里迟到成交可能已把订单推到终态，按真实状态写，不一律说“已撤销”。
		switch orderdomain.State(latest.State) {
		case orderdomain.Canceled, orderdomain.PartiallyCanceled:
			result.Warnings = append(result.Warnings, fmt.Sprintf("订单 %s 在交易所已不存在，按已撤销处理", local.OrderID))
		default:
			result.Warnings = append(result.Warnings, fmt.Sprintf("订单 %s 在交易所已不存在，当前状态 %s", local.OrderID, latest.State))
		}
	}
	for _, local := range gone {
		closed, err := s.closeInstrumentGone(ctx, local)
		if err != nil {
			return result, maxDifference, err
		}
		if !closed {
			continue
		}
		result.OrdersUpdated++
		result.Warnings = append(result.Warnings, fmt.Sprintf("订单 %s 的标的已下架，按过期结束，需人工核对", local.OrderID))
		detail := fmt.Sprintf("执行账户 %s：订单 %s（%s %s）的标的已下架，交易所查不到，已按过期结束，需人工核对成交",
			account.Name, local.OrderID, local.MarketType, local.ExchangeSymbol)
		telemetry.Note(telemetry.AttentionOrdersInstrumentGone, detail, s.now())
		log.WarnContextf(ctx, "交易关注项：%s", detail)
	}
	return result, maxDifference, nil
}

// InstrumentGoneReason 是标的已下架、交易所查不到的订单按过期结束时写进原因字段的说明，也是“需人工核对”的标记。
const InstrumentGoneReason = "标的已下架，交易所查不到这笔单，成交以持仓/余额同步为准，需人工核对"

// instrumentGoneClosable 报告交易所确认标的不存在时，这笔本地未结束订单能否直接按过期结束：发出过的单
// （结果未知、挂单中、部分成交、撤单中、撤单结果未知）都算；提交中的要过了 5 分钟（避开正在进行的提交）；
// 待提交的从没发到交易所，交给下单流程（提交时会被交易所拒绝）。
func (s *Service) instrumentGoneClosable(local store.OrderRecord) bool {
	switch orderdomain.State(local.State) {
	case orderdomain.SubmitUnknown, orderdomain.Open, orderdomain.PartiallyFilled, orderdomain.Canceling, orderdomain.CancelUnknown:
		return true
	case orderdomain.Submitting:
		since := local.CreatedAt
		if submitted := time.UnixMilli(local.SubmittedAt); local.SubmittedAt > 0 && submitted.After(since) {
			since = submitted
		}
		return !since.IsZero() && s.now().Sub(since) >= missingOrderGrace
	}
	return false
}

// closeInstrumentGone 把标的已下架、交易所查不到的订单落成 EXPIRED，原因写 InstrumentGoneReason，并释放剩余资金预留。
// 这笔单到底成交了多少已经查不到：持仓、余额照常以交易所同步结果为准，迟到的成交仍可入账（领域模型允许已过期订单应用成交）。
// 调用方持有账户锁；订单已经结束（例如私有流抢先更新）时不动，返回 false。
func (s *Service) closeInstrumentGone(ctx context.Context, local store.OrderRecord) (bool, error) {
	closed := false
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		record, err := tx.GetOrder(local.SpaceID, local.OrderID)
		if err != nil {
			return err
		}
		if !s.instrumentGoneClosable(record) {
			return nil
		}
		closed = true
		return s.Fills.FinishOrderTx(tx, record, orderdomain.Expired, orderdomain.RejectCodeInstrumentGone, InstrumentGoneReason)
	})
	return closed && err == nil, err
}

// InstrumentGoneFillGapReason 是已下架标的上成交缺口被收掉时日志和关注项里的说明。
const InstrumentGoneFillGapReason = "标的已下架，成交明细缺失，以持仓/余额同步为准"

// settleGoneFillGaps 收掉已下架标的上的成交缺口：订单的观察累计成交量（下单回执、订单快照抬高的）领先已入账成交明细，
// 而交易所对这个标的查成交只回“标的不存在”，明细再也补不上，不收掉的话账户每次同步都判有缺口、一直未就绪。
// 在同一个事务里把这些标的上观察成交量大于已入账成交量的订单（含已结束的单）压回已入账值，每笔记关注项、写日志，
// 要人工到交易所核对实际成交。由 applySnapshot 在入账之前调用，调用方持有账户锁。返回给同步结果的提示。
func (s *Service) settleGoneFillGaps(ctx context.Context, account store.TradingAccountRecord, keys []exchange.SymbolKey) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	settled := make(map[exchange.SymbolKey][]string, len(keys))
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		clear(settled)
		for _, key := range keys {
			ids, err := tx.SettleFillGapsOfGoneInstrument(account.SpaceID, account.TradingAccountID, key)
			if err != nil {
				return err
			}
			if len(ids) > 0 {
				settled[key] = ids
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var warnings []string
	for _, key := range keys {
		for _, orderID := range settled[key] {
			warnings = append(warnings, fmt.Sprintf("订单 %s 的%s，成交缺口已收掉，需人工核对", orderID, InstrumentGoneFillGapReason))
			detail := fmt.Sprintf("执行账户 %s：订单 %s（%s %s）%s，观察到的累计成交已压回已入账值，需人工核对成交",
				account.Name, orderID, key.Market, key.Symbol, InstrumentGoneFillGapReason)
			telemetry.Note(telemetry.AttentionOrdersInstrumentGone, detail, s.now())
			log.WarnContextf(ctx, "交易关注项：%s", detail)
		}
	}
	return warnings, nil
}

// orderIdentityKey 是“市场:订单号”，用于在同一批订单里按订单号去重或比对。
func orderIdentityKey(market exchange.MarketType, id string) string {
	return string(market) + ":" + id
}

func lookupLocalOrder(ctx context.Context, adapter execution.ExecutionAdapter, local store.OrderRecord) (exchange.Order, error) {
	if local.ExchangeOrderID != "" {
		return adapter.GetOrderByExchangeID(ctx, exchange.NewSymbolKey(local.MarketType, local.ExchangeSymbol), local.ExchangeOrderID)
	}
	return adapter.GetOrder(ctx, exchange.NewSymbolKey(local.MarketType, local.ExchangeSymbol), local.ClientOrderID)
}

// orderMissingOnExchange 判断本地活动订单是否可以按已撤销处理。只认交易所明确的不存在错误码，
// HTTP 404、响应解析失败或空结果都不算；还要等过了 5 分钟，避免刚提交的订单被误判。
func (s *Service) orderMissingOnExchange(local store.OrderRecord, lookupErr error) bool {
	switch orderdomain.State(local.State) {
	case orderdomain.Open, orderdomain.PartiallyFilled, orderdomain.Canceling, orderdomain.CancelUnknown:
	default:
		return false
	}
	if !exchange.IsConfirmedOrderMissing(lookupErr) {
		return false
	}
	since := local.CreatedAt
	if submitted := time.UnixMilli(local.SubmittedAt); local.SubmittedAt > 0 && submitted.After(since) {
		since = submitted
	}
	return !since.IsZero() && s.now().Sub(since) >= missingOrderGrace
}

func maxBalanceDifference(before, after []store.AssetBalance) float64 {
	// 同一资产可能出现在多个钱包里，按（钱包，资产）比较。
	type balanceKey struct{ wallet, asset string }
	previous := make(map[balanceKey]float64, len(before))
	for _, balance := range before {
		previous[balanceKey{balance.Wallet, balance.Asset}] = parseBalance(balance.Total)
	}
	var maximum float64
	for _, balance := range after {
		key := balanceKey{balance.Wallet, balance.Asset}
		current := parseBalance(balance.Total)
		old := previous[key]
		denominator := math.Max(math.Abs(current), 1e-12)
		maximum = max(maximum, math.Abs(current-old)/denominator)
		delete(previous, key)
	}
	for _, old := range previous {
		if old != 0 {
			maximum = max(maximum, 1)
		}
	}
	return maximum
}

func parseBalance(value string) float64 {
	parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0
	}
	return parsed
}

func (s *Service) ApplySnapshot(
	ctx context.Context,
	tradingAccountID string,
	snapshot Snapshot,
) (Result, error) {
	if err := s.validate(); err != nil {
		return Result{}, err
	}
	scope, err := s.lockSyncScope(ctx, tradingAccountID)
	if err != nil {
		return Result{}, err
	}
	result, err := s.applySnapshot(ctx, tradingAccountID, snapshot)
	scope.unlockAccount()
	if err == nil && result.ExternalFactsImported {
		err = s.pauseForExternalFact(ctx, tradingAccountID)
	}
	scope.unlockExecution()
	if err != nil {
		return result, err
	}
	result, err = s.resolveUnknownOrders(ctx, tradingAccountID, result)
	if err != nil {
		return result, err
	}
	s.wakeTarget(scope.spaceID, scope.logicalAccountID)
	return result, nil
}

// unifiedEquity 用统一公式重算刚采用的完整快照的权益。估值失败（例如受管现货暂时取不到价）不让同步失败：
// 写日志，沿用上一次落库的权益，下一轮同步再算；没有估值服务或价格源（只有测试和测试网冒烟这样装配）时同样沿用上一次的值。
// 还没有上一次的值时只能用适配器给的权益（币安统一账户、只开合约的币安普通账户，口径各不相同）；
// OKX、模拟盘、币安现货和同时开现货与合约的币安普通账户不给（局部余额不是整户总权益），留空交由 ValueEquity 写入。
func (s *Service) unifiedEquity(ctx context.Context, account store.TradingAccountRecord, previous string, prices execution.ReferencePriceSource) string {
	if s.Equity != nil && prices != nil {
		equity, err := s.Equity.ValueEquity(ctx, account, account.Snapshot, prices)
		if err == nil {
			return equity
		}
		log.WarnContextf(ctx, "账户 %s 按统一公式估算权益失败，沿用上一次的值：%v", account.TradingAccountID, err)
	}
	if previous != "" {
		return previous
	}
	return account.Snapshot.Equity
}

// RefreshPaperSnapshot 在模拟盘撮合出成交之后刷新已落库的账户快照：余额、冻结、合约保证金和浮盈亏取模拟盘适配器
// 按库里事实现算的结果，权益和完整同步一样按统一公式算（估值失败沿用上一次的值，见 unifiedEquity）。
// 同步水位一起推进到快照时间：下一笔订单不会把快照里已经扣过的挂单冻结再算一遍，刷新之后新建的订单仍按未反映的冻结计入。
// 调用方（模拟盘撮合）已持有账户锁。
func (s *Service) RefreshPaperSnapshot(ctx context.Context, tradingAccountID string) error {
	if s == nil || s.Store == nil || s.Adapters == nil {
		return ErrServiceConfig
	}
	adapter, err := s.Adapters.Adapter(tradingAccountID)
	if err != nil {
		return err
	}
	snapshot, err := adapter.GetAccountSnapshot(ctx)
	if err != nil {
		return err
	}
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return execution.InfrastructureError{Err: err}
	}
	previousEquity := account.Snapshot.Equity
	account.Snapshot = store.SnapshotFromExchange(snapshot)
	account.Snapshot.Equity = s.unifiedEquity(ctx, account, previousEquity, adapter)
	at := snapshot.ExchangeUpdatedAt.UnixMilli()
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountFacts(account.SpaceID, tradingAccountID, account.FillCursors, account.Snapshot, at, at)
	}); err != nil {
		return execution.InfrastructureError{Err: err}
	}
	return nil
}

func (s *Service) applySnapshot(
	ctx context.Context,
	tradingAccountID string,
	snapshot Snapshot,
) (Result, error) {
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return Result{}, err
	}
	if snapshot.Account.ExchangeUpdatedAt.UnixMilli() <= 0 {
		return s.fail(ctx, account, errors.New(
			"trade account sync: account snapshot has no Exchange timestamp",
		))
	}
	result := Result{Ready: snapshot.Ready}

	for _, key := range snapshot.GoneSymbols {
		result.Warnings = append(result.Warnings, fmt.Sprintf("标的 %s 在交易所已不存在，跳过成交查询", key))
	}
	settledGaps, err := s.settleGoneFillGaps(ctx, account, snapshot.GoneSymbols)
	if err != nil {
		return s.fail(ctx, account, err)
	}
	result.Warnings = append(result.Warnings, settledGaps...)

	// 账户创建前的成交结果已经包含在余额和持仓快照里，只推进游标，不入账也不算外部成交。
	// 要排在 batchQuantities 和 positionDeleteBefore 之前，否则持仓删除边界会被拉回最老的成交。
	snapshot.Fills = fillsAfterCreation(snapshot.Fills, account.CreatedAt)

	batchQuantities := make(map[string]shared.Decimal)
	for _, fill := range snapshot.Fills {
		key := fillBatchKey(fill)
		if key == "" {
			continue
		}
		batchQuantities[key] = batchQuantities[key].Add(fill.Quantity)
	}
	for _, fill := range snapshot.Fills {
		applied, external, applyErr := s.applyFill(
			ctx,
			account,
			fill,
			fillapply.OriginRESTSnapshot,
			batchQuantities[fillBatchKey(fill)],
		)
		if applyErr != nil {
			return s.fail(ctx, account, applyErr)
		}
		if applied {
			result.FillsIngested++
		}
		result.ExternalFactsImported = result.ExternalFactsImported || external
	}
	for _, current := range snapshot.Orders {
		updated, external, warning, applyErr := s.applyOrder(ctx, account, current)
		if applyErr != nil {
			return s.fail(ctx, account, applyErr)
		}
		if updated {
			result.OrdersUpdated++
		}
		if warning != "" {
			result.Warnings = append(result.Warnings, warning)
		}
		result.ExternalFactsImported = result.ExternalFactsImported || external
	}

	positionRecords := make([]store.PositionRecord, 0, len(snapshot.Positions))
	for _, position := range snapshot.Positions {
		if position.ExchangeUpdatedAt.UnixMilli() <= 0 {
			return s.fail(ctx, account, errors.New(
				"trade account sync: position snapshot has no Exchange timestamp",
			))
		}
		positionRecords = append(positionRecords, positionRecord(account, position))
	}
	// 空持仓/缺失持仓的删除边界：持仓列表是先于本轮成交读取的，不能用后取的余额时间当边界，
	// 否则刚补录成交投影出的持仓会被当作“交易所没有”而删除。边界不晚于本轮最早成交之前。
	// 边界取持仓读取时间：账户快照时间是各钱包里最早的（现货钱包几天没变动时会很旧），
	// 用它会让交易所已经平掉（强平、ADL、手工平）的合约仓永远删不掉。
	positionDeleteBefore := snapshot.Account.ExchangeUpdatedAt.UnixMilli()
	if !snapshot.PositionsReadAt.IsZero() {
		positionDeleteBefore = snapshot.PositionsReadAt.UnixMilli()
	}
	for _, fill := range snapshot.Fills {
		if earliest := fill.TradedAt.UnixMilli() - 1; earliest < positionDeleteBefore {
			positionDeleteBefore = earliest
		}
	}
	if positionDeleteBefore <= 0 {
		positionDeleteBefore = 1
	}
	// 持仓滞后保护期：只靠本轮成交压低删除边界只保护第一轮（私有流入账不推进成交游标），
	// 保护期内的本地持仓一律不删、不被更旧的 REST 覆盖。
	protectAfter := int64(0)
	if readAt := snapshot.PositionsReadAt; !readAt.IsZero() {
		protectAfter = readAt.Add(-positionLagGrace).UnixMilli()
	} else if !snapshot.AccountReadAt.IsZero() {
		protectAfter = snapshot.AccountReadAt.Add(-positionLagGrace).UnixMilli()
	}
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.ReplacePositionsForAccount(
			account.SpaceID,
			account.TradingAccountID,
			positionRecords,
			positionDeleteBefore,
			protectAfter,
		)
	}); err != nil {
		return s.fail(ctx, account, err)
	}
	result.PositionsUpdated = len(positionRecords)

	// 完整快照既不能早于已采用的完整快照，也不能早于私有余额更新已合并进来的时间：旧 REST 不得覆盖更新的字段。
	snapshotTime := snapshot.Account.ExchangeUpdatedAt.UnixMilli()
	if !snapshot.AccountReadAt.IsZero() {
		snapshotTime = snapshot.AccountReadAt.UnixMilli()
	}
	freshness := account.SnapshotSourceTime
	if account.Snapshot.ExchangeUpdatedAt > freshness {
		freshness = account.Snapshot.ExchangeUpdatedAt
	}
	if snapshotTime >= freshness {
		previousEquity := account.Snapshot.Equity
		account.Snapshot = store.SnapshotFromExchange(snapshot.Account)
		account.Snapshot.Equity = s.unifiedEquity(ctx, account, previousEquity, snapshot.Prices)
		account.SnapshotSourceTime = snapshotTime
		result.AccountSnapshotUpdated = true
	} else {
		result.Warnings = append(
			result.Warnings,
			"ignored stale REST account snapshot",
		)
	}

	now := s.now().UnixMilli()
	if snapshot.FillCursors == nil {
		snapshot.FillCursors = account.FillCursors
	}
	// 待确认水位：只有被采用且覆盖水位的完整余额快照才能清零并恢复准入；
	// 否则余额仍是成交/私有更新之前的值，沿用旧的 LastSyncAt 抵扣边界并保持未就绪。
	// 本轮刚补录的成交已在入账事务内抬高了水位（account 是处理成交之前读取的），这里重新读取，
	// 避免成交之前读到的余额快照误清零水位。
	latest, latestErr := s.Store.GetTradingAccountByID(ctx, account.TradingAccountID)
	if latestErr != nil {
		return Result{}, latestErr
	}
	// 订单累计成交仍领先本地成交明细时，余额没有被这些成交的明细解释，不能恢复准入（与水位是否为零无关：
	// 首次导入的终态外部订单、由首笔成交触发的导入都可能在水位为零时留下缺口）。
	gaps, gapErr := s.Store.CountOrdersWithFillGap(ctx, account.SpaceID, account.TradingAccountID)
	if gapErr != nil {
		return Result{}, gapErr
	}
	hasGap := gaps > 0
	if hasGap {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%d 个订单的累计成交仍领先已入账的成交明细", gaps))
	}
	// 水位按钱包记：合约成交只让合约钱包等确认，现货钱包的余额不必追上它。
	covered := coveredWallets(latest, snapshot.Account, snapshotTime, result.AccountSnapshotUpdated && !hasGap)
	stillPending := len(latest.BalancePending) > len(covered)
	readinessCause := ""
	if stillPending || hasGap {
		snapshot.Ready = false
		result.Ready = false
		result.BalancePending = true
		readinessCause = fillapply.AwaitingBalanceReason
		result.Warnings = append(result.Warnings, "balance snapshot does not cover the pending fill or private update; admission stays closed")
	}
	// LastSyncAt 同时是资金预留的抵扣边界：只有余额快照真正被采用且没有遗留待确认水位时才能推进；
	// 否则已提交订单的预留会被误认为已反映在余额中，导致可用资金被高估。
	syncBoundary := now
	if (!result.AccountSnapshotUpdated || stillPending || hasGap) && account.LastSyncAt > 0 {
		syncBoundary = account.LastSyncAt
	}
	err = s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.UpdateTradingAccountFacts(
			account.SpaceID,
			account.TradingAccountID,
			snapshot.FillCursors,
			account.Snapshot,
			account.SnapshotSourceTime,
			syncBoundary,
		); err != nil {
			return err
		}
		for _, wallet := range covered {
			if err := tx.ClearBalancePendingThrough(account.SpaceID, account.TradingAccountID, wallet, snapshotTime); err != nil {
				return err
			}
		}
		return tx.UpdateTradingAccountReadiness(
			account.SpaceID,
			account.TradingAccountID,
			snapshot.Ready,
			now,
			readinessCause,
		)
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

// coveredWallets 返回被本次完整余额快照覆盖的待确认钱包：快照读取时间不早于水位；
// 钱包里放着现货持仓（持仓来自余额）时，余额内容的交易所更新时间也不能早于水位，
// 否则会按成交前的余额重复下单。读取时间更晚不代表内容更新。
func coveredWallets(
	account store.TradingAccountRecord,
	snapshot exchange.AccountSnapshot,
	snapshotTime int64,
	adopted bool,
) []exchange.Wallet {
	if !adopted {
		return nil
	}
	var covered []exchange.Wallet
	for name, until := range account.BalancePending {
		wallet := exchange.Wallet(name)
		if snapshotTime < until {
			continue
		}
		if walletHoldsBalancePositions(account, wallet) {
			contentTime := snapshot.ExchangeUpdatedAt
			if at, found := snapshot.WalletUpdatedAt[wallet]; found {
				contentTime = at
			}
			if contentTime.UnixMilli() < until {
				continue
			}
		}
		covered = append(covered, wallet)
	}
	return covered
}

// walletHoldsBalancePositions 报告钱包里是否放着持仓来自余额的市场（现货、股票）。
func walletHoldsBalancePositions(account store.TradingAccountRecord, wallet exchange.Wallet) bool {
	return slices.ContainsFunc(account.Markets, func(market string) bool {
		return exchange.RuleFor(market).PositionFromBalance && account.WalletFor(market) == wallet
	})
}

func (s *Service) resolveUnknownOrders(
	ctx context.Context,
	tradingAccountID string,
	result Result,
) (Result, error) {
	if s.Orders == nil {
		return result, nil
	}
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return result, err
	}
	unknown, err := s.Store.ListOrdersForAccount(
		ctx,
		account.SpaceID,
		account.TradingAccountID,
		s.now().Add(-s.lateFillWindow()).UnixMilli(),
	)
	if err != nil {
		return result, err
	}
	for _, current := range unknown {
		state := orderdomain.State(current.State)
		if state != orderdomain.Submitting && state != orderdomain.SubmitUnknown {
			continue
		}
		// 同步内部解析不再触发同步，每笔订单在未知窗口内最多查两次，避免整批超时时耗尽权重。
		resolved, resolveErr := s.Orders.ResolveUnknownQuiet(
			ctx,
			account.SpaceID,
			current.OrderID,
		)
		if resolveErr != nil {
			if ctx.Err() != nil {
				return result, resolveErr
			}
			result.Warnings = append(result.Warnings, resolveErr.Error())
			continue
		}
		if resolved.State != state {
			result.UnknownOrdersResolved++
		}
	}
	return result, nil
}

var errBalanceNotConfirmed = errors.New("trade account sync: balance snapshot does not cover the pending fill or private update")

func (s *Service) ApplyFill(
	ctx context.Context,
	tradingAccountID string,
	fill exchange.Fill,
) (bool, error) {
	if err := s.validate(); err != nil {
		return false, err
	}
	scope, err := s.lockSyncScope(ctx, tradingAccountID)
	if err != nil {
		return false, err
	}
	applied, err := func() (bool, error) {
		defer scope.unlockExecution()
		account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
		if err != nil {
			scope.unlockAccount()
			return false, err
		}
		applied, external, err := s.applyFill(
			ctx,
			account,
			fill,
			fillapply.OriginPrivateSocket,
			shared.Zero(),
		)
		scope.unlockAccount()
		if err == nil && external {
			err = s.pauseForExternalFact(ctx, tradingAccountID)
		}
		return applied, err
	}()
	if err != nil {
		return applied, err
	}
	s.wakeTarget(scope.spaceID, scope.logicalAccountID)
	return applied, nil
}

func (s *Service) ApplyOrder(
	ctx context.Context,
	tradingAccountID string,
	current exchange.Order,
) error {
	if err := s.validate(); err != nil {
		return err
	}
	scope, err := s.lockSyncScope(ctx, tradingAccountID)
	if err != nil {
		return err
	}
	err = func() error {
		defer scope.unlockExecution()
		account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
		if err != nil {
			scope.unlockAccount()
			return err
		}
		_, external, _, err := s.applyOrder(ctx, account, current)
		scope.unlockAccount()
		if err == nil && external {
			err = s.pauseForExternalFact(ctx, tradingAccountID)
		}
		return err
	}()
	if err != nil {
		return err
	}
	s.wakeTarget(scope.spaceID, scope.logicalAccountID)
	return nil
}

// ApplyPosition 处理私有流持仓事件：不写持仓，只关闭准入并抬高待确认水位。
// 持仓数量只由成交投影和 REST 决定：事件先于成交到达时写入数量，后到的成交会再叠加一次。
func (s *Service) ApplyPosition(
	ctx context.Context,
	tradingAccountID string,
	position exchange.Position,
) error {
	if err := s.validate(); err != nil {
		return err
	}
	if position.MarginMode == exchange.MarginModeIsolated {
		return s.pauseForIsolated(ctx, tradingAccountID, []exchange.Position{position})
	}
	unlock, lockErr := s.Store.LockTradingAccountContext(ctx, tradingAccountID)
	if lockErr != nil {
		return lockErr
	}
	defer unlock()
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return err
	}
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if at := position.ExchangeUpdatedAt.UnixMilli(); at > 0 {
			if err := tx.RaiseBalancePending(account.SpaceID, account.TradingAccountID, account.WalletFor(string(position.Market)), at); err != nil {
				return err
			}
		}
		return tx.UpdateTradingAccountReadiness(
			account.SpaceID,
			account.TradingAccountID,
			false,
			s.now().UnixMilli(),
			"private position update awaiting sync",
		)
	})
}

// privateUpdateWallets 返回私有账户更新涉及的钱包：快照里出现的钱包；快照没带余额明细时，账户所有市场的钱包都要等确认。
func privateUpdateWallets(account store.TradingAccountRecord, snapshot exchange.AccountSnapshot) []exchange.Wallet {
	var wallets []exchange.Wallet
	add := func(wallet exchange.Wallet) {
		if wallet.Valid() && !slices.Contains(wallets, wallet) {
			wallets = append(wallets, wallet)
		}
	}
	for _, balance := range snapshot.Balances {
		add(balance.Wallet)
	}
	if len(wallets) == 0 {
		for _, market := range account.Markets {
			add(account.WalletFor(market))
		}
	}
	return wallets
}

func (s *Service) ApplyAccountSnapshot(
	ctx context.Context,
	tradingAccountID string,
	snapshot exchange.AccountSnapshot,
) error {
	if err := s.validate(); err != nil {
		return err
	}
	unlock, lockErr := s.Store.LockTradingAccountContext(ctx, tradingAccountID)
	if lockErr != nil {
		return lockErr
	}
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		unlock()
		return err
	}
	if snapshot.ExchangeUpdatedAt.UnixMilli() <= 0 {
		unlock()
		return errors.New("trade account sync: account snapshot has no Exchange timestamp")
	}
	// 旧于已存时间的私有更新不合并余额，但账户确实变过，仍要等完整同步确认。
	stale := snapshot.ExchangeUpdatedAt.UnixMilli() < account.Snapshot.ExchangeUpdatedAt
	merged := mergePrivateSnapshot(account.Snapshot, snapshot)
	err = s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if !stale {
			if err := tx.UpdateTradingAccountSnapshot(
				account.SpaceID,
				account.TradingAccountID,
				merged,
			); err != nil {
				return err
			}
		}
		// 私有更新只合并了部分字段：完整余额快照覆盖这个时间之前，不能恢复准入
		for _, wallet := range privateUpdateWallets(account, snapshot) {
			if err := tx.RaiseBalancePending(account.SpaceID, account.TradingAccountID, wallet, snapshot.ExchangeUpdatedAt.UnixMilli()); err != nil {
				return err
			}
		}
		return tx.UpdateTradingAccountReadiness(
			account.SpaceID,
			account.TradingAccountID,
			false,
			s.now().UnixMilli(),
			"private account update awaiting full sync",
		)
	})
	unlock()
	if err != nil {
		return err
	}
	return nil
}

func (s *Service) SetReady(
	ctx context.Context,
	tradingAccountID string,
	ready bool,
	cause error,
) error {
	if s == nil || s.Store == nil {
		return ErrServiceConfig
	}
	unlock, lockErr := s.Store.LockTradingAccountContext(ctx, tradingAccountID)
	if lockErr != nil {
		return lockErr
	}
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		unlock()
		return err
	}
	err = s.setReady(ctx, account, ready, cause)
	unlock()
	if err != nil {
		return err
	}
	s.wakeTargetForAccount(ctx, account.SpaceID, tradingAccountID)
	return nil
}

func (s *Service) setReady(
	ctx context.Context,
	account store.TradingAccountRecord,
	ready bool,
	cause error,
) error {
	now := s.now().UnixMilli()
	lastError := ""
	if cause != nil && !errors.Is(cause, context.Canceled) {
		lastError = cause.Error()
	}
	if ready && account.HasBalancePending() {
		// 还有未被完整余额快照覆盖的成交或私有更新：不能仅凭会话就绪恢复准入
		ready, lastError = false, fillapply.AwaitingBalanceReason
	}
	if ready {
		// 订单累计成交仍领先已入账成交时也不能恢复：回执没有交易所时间时只记了缺口、没抬水位。
		gaps, err := s.Store.CountOrdersWithFillGap(ctx, account.SpaceID, account.TradingAccountID)
		if err != nil {
			return err
		}
		if gaps > 0 {
			ready, lastError = false, fillapply.AwaitingBalanceReason
		}
	}
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountReadiness(
			account.SpaceID,
			account.TradingAccountID,
			ready,
			now,
			lastError,
		)
	})
}

func (s *Service) applyFill(
	ctx context.Context,
	account store.TradingAccountRecord,
	fill exchange.Fill,
	kind fillapply.FillOrigin,
	syntheticQuantity shared.Decimal,
) (bool, bool, error) {
	external, err := s.ensureOrderForFill(
		ctx, account, fill, syntheticQuantity,
	)
	if errors.Is(err, errUnlistedInstrument) {
		// 本地标的表外合约上的外部成交：订单没导入，成交也不入账。
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	applied, err := s.Fills.ApplyFill(ctx, fill, fillapply.Source{
		SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
		Kind: kind,
	})
	if err != nil && ctx.Err() == nil {
		err = s.noteFillFailure(ctx, account, fill, err)
	}
	return applied, external && applied, err
}

// noteFillFailure 把一笔成交入账失败记成关注项（带订单号和原因）并返回带订单号的错误。
// 不隔离这一笔：成交记不进去说明本地账本不准，账户保持未就绪才安全；这里只让用户知道卡在哪。
func (s *Service) noteFillFailure(ctx context.Context, account store.TradingAccountRecord, fill exchange.Fill, cause error) error {
	order := "订单 " + fill.ClientOrderID
	switch {
	case fill.ClientOrderID == "":
		order = "订单 " + fill.ExchangeOrderID
	case fill.ExchangeOrderID != "":
		order += "（交易所单号 " + fill.ExchangeOrderID + "）"
	}
	detail := fmt.Sprintf("执行账户 %s：%s，成交 %s 入账失败：%s",
		account.Name, order, fill.ExchangeTradeID, telemetry.StableReason(cause.Error()))
	telemetry.Note(telemetry.AttentionFillIngestFailed, detail, s.now())
	log.WarnContextf(ctx, "交易关注项：%s", detail)
	return fmt.Errorf("%s，成交 %s 入账失败：%w", order, fill.ExchangeTradeID, cause)
}

func (s *Service) ensureOrderForFill(
	ctx context.Context,
	account store.TradingAccountRecord,
	fill exchange.Fill,
	syntheticQuantity shared.Decimal,
) (bool, error) {
	if fill.ExchangeOrderID != "" {
		if record, err := s.Store.GetOrderByExchangeID(
			ctx,
			account.SpaceID,
			account.TradingAccountID,
			exchange.SymbolKey{Market: fill.Market, Symbol: fill.ExchangeSymbol},
			fill.ExchangeOrderID,
		); err == nil {
			return record.OwnerType == string(orderdomain.OwnerExternal), nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, err
		}
	}
	if fill.ClientOrderID != "" {
		if record, err := s.lookupOrderByClientOrCloid(
			ctx,
			account.SpaceID,
			account.TradingAccountID,
			fill.Market,
			fill.ClientOrderID,
		); err == nil {
			return record.OwnerType == string(orderdomain.OwnerExternal), nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, err
		}
	}
	adapter, err := s.Adapters.Adapter(account.TradingAccountID)
	if err != nil {
		return false, accountDependencyError(account.TradingAccountID, "adapter", err)
	}
	var current exchange.Order
	var lookupErr error
	// 交易所查不到原单（已归档）时按成交合成外部订单：数量只是已知成交之和，后到的成交会放大它。
	synthetic := false
	if fill.ClientOrderID != "" {
		current, lookupErr = adapter.GetOrder(ctx, exchange.NewSymbolKey(fill.Market, fill.ExchangeSymbol), fill.ClientOrderID)
	} else {
		current, lookupErr = adapter.GetOrderByExchangeID(ctx, exchange.NewSymbolKey(fill.Market, fill.ExchangeSymbol), fill.ExchangeOrderID)
	}
	if lookupErr != nil {
		if !exchange.IsKind(lookupErr, exchange.ErrorOrderNotFound) {
			return false, accountDependencyError(account.TradingAccountID, "fill_order_lookup", lookupErr)
		}
		if syntheticQuantity.Cmp(shared.Zero()) <= 0 {
			syntheticQuantity = fill.Quantity
		}
		synthetic = true
		current = exchange.Order{
			ExchangeOrderID: fill.ExchangeOrderID, ClientOrderID: fill.ClientOrderID,
			Market: fill.Market, ExchangeSymbol: fill.ExchangeSymbol, OrderType: exchange.OrderTypeMarket,
			Side: fill.Side, PositionSide: fill.PositionSide,
			Quantity: syntheticQuantity, Status: exchange.OrderStatusOpen,
			CreatedAt: fill.TradedAt, UpdatedAt: fill.TradedAt,
		}
	}
	// The fill stream is authoritative for symbol identity. Some exchange
	// lookup adapters return a cached order without the requested symbol (or
	// with a stale one); never let that collapse fills from two instruments.
	current.ExchangeSymbol = fill.ExchangeSymbol
	current.Market = fill.Market
	// 成交本身只带 oid（如 Hyperliquid WsFill 不含 cloid）且本地单尚未回填 oid 时，
	// 先拿交易所回查出的 ClientOrderID / cloid 反查本地订单并绑定 oid，避免把自家单误导成 EXTERNAL 外部单并误停组合。
	if !synthetic && strings.TrimSpace(current.ClientOrderID) != "" {
		if record, err := s.lookupOrderByClientOrCloid(
			ctx,
			account.SpaceID,
			account.TradingAccountID,
			current.Market,
			current.ClientOrderID,
		); err == nil {
			if record.ExchangeSymbol != fill.ExchangeSymbol {
				return false, fmt.Errorf(
					"trade account sync: fill symbol %q conflicts with local order symbol %q",
					fill.ExchangeSymbol,
					record.ExchangeSymbol,
				)
			}
			exchangeOrderID := fill.ExchangeOrderID
			if exchangeOrderID == "" {
				exchangeOrderID = current.ExchangeOrderID
			}
			if exchangeOrderID != "" {
				if record.ExchangeOrderID != "" && record.ExchangeOrderID != exchangeOrderID {
					return false, fmt.Errorf("trade account sync: conflicting Exchange order ID")
				}
				if record.ExchangeOrderID == "" {
					expected := record.Version
					record.ExchangeOrderID = exchangeOrderID
					record.Version++
					if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
						return tx.UpdateOrder(record, expected)
					}); err != nil {
						return false, err
					}
				}
			}
			if err := s.observeOrderFills(ctx, account, record, current); err != nil {
				return false, err
			}
			return record.OwnerType == string(orderdomain.OwnerExternal), nil
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return false, err
		}
	}
	batchFilled := syntheticQuantity
	if batchFilled.Cmp(shared.Zero()) <= 0 {
		batchFilled = fill.Quantity
	}
	imported, err := s.importExternalOrder(ctx, account, current, batchFilled, synthetic)
	if err != nil {
		return false, err
	}
	if err := s.observeOrderFills(ctx, account, imported, current); err != nil {
		return false, err
	}
	return imported.OwnerType == string(orderdomain.OwnerExternal), nil
}

func fillBatchKey(fill exchange.Fill) string {
	if fill.ExchangeOrderID != "" {
		return string(fill.Market) + "\x00" + fill.ExchangeSymbol + "\x00exchange\x00" + fill.ExchangeOrderID
	}
	if fill.ClientOrderID != "" {
		return string(fill.Market) + "\x00" + fill.ExchangeSymbol + "\x00client\x00" + fill.ClientOrderID
	}
	return ""
}

// lookupOrderByClientOrCloid 先按 client_order_id 精确查找本地订单；未命中且标识为合法 128-bit cloid 时，
// 回退按 c_exchange_cloid 反向查找并核对市场类型，防止 Hyperliquid 仅回传 cloid 时误判为 EXTERNAL 外部单。
func (s *Service) lookupOrderByClientOrCloid(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	market exchange.MarketType,
	clientOrderID string,
) (store.OrderRecord, error) {
	record, err := s.Store.GetOrderByClientID(ctx, spaceID, tradingAccountID, market, clientOrderID)
	if err == nil || !errors.Is(err, gorm.ErrRecordNotFound) {
		return record, err
	}
	if cloid, ok := exchange.NormalizeCloid(clientOrderID); ok {
		record, cloidErr := s.Store.GetOrderByExchangeCloid(ctx, spaceID, tradingAccountID, cloid)
		if cloidErr == nil {
			if exchange.MarketType(record.MarketType) == market {
				return record, nil
			}
			return store.OrderRecord{}, gorm.ErrRecordNotFound
		}
		if !errors.Is(cloidErr, gorm.ErrRecordNotFound) {
			return store.OrderRecord{}, cloidErr
		}
	}
	return store.OrderRecord{}, gorm.ErrRecordNotFound
}

func (s *Service) applyOrder(
	ctx context.Context,
	account store.TradingAccountRecord,
	current exchange.Order,
) (bool, bool, string, error) {
	var record store.OrderRecord
	var err error
	switch {
	case current.ClientOrderID != "":
		record, err = s.lookupOrderByClientOrCloid(
			ctx,
			account.SpaceID,
			account.TradingAccountID,
			current.Market,
			current.ClientOrderID,
		)
	case current.ExchangeOrderID != "":
		record, err = s.Store.GetOrderByExchangeID(
			ctx,
			account.SpaceID,
			account.TradingAccountID,
			exchange.SymbolKey{Market: current.Market, Symbol: current.ExchangeSymbol},
			current.ExchangeOrderID,
		)
	default:
		return false, false, "", errors.New(
			"trade account sync: Exchange order has no stable identifier",
		)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		record, err = s.importExternalOrder(ctx, account, current, shared.Zero(), false)
		if errors.Is(err, errUnlistedInstrument) {
			return false, false, "", nil
		}
		if err != nil {
			return false, false, "", err
		}
		if observeErr := s.observeOrderFills(ctx, account, record, current); observeErr != nil {
			return false, false, "", observeErr
		}
		return true, record.OwnerType == string(orderdomain.OwnerExternal), "", s.applyOrderState(ctx, record, current)
	}
	if err != nil {
		return false, false, "", err
	}
	if observeErr := s.observeOrderFills(ctx, account, record, current); observeErr != nil {
		return false, false, "", observeErr
	}
	storedFilled := shared.MustDecimal(record.FilledQuantity)
	externalChanged := record.OwnerType == string(orderdomain.OwnerExternal) &&
		(current.UpdatedAt.UnixMilli() > record.ExchangeUpdatedAt ||
			current.FilledQuantity.Cmp(storedFilled) > 0)
	if current.FilledQuantity.Cmp(storedFilled) < 0 {
		return false, false, fmt.Sprintf(
			"order %s ignored regressing cumulative filled quantity",
			record.OrderID,
		), nil
	}
	if current.FilledQuantity.Cmp(storedFilled) > 0 {
		return false, externalChanged, fmt.Sprintf(
			"order %s snapshot is ahead of ingested Fills",
			record.OrderID,
		), s.applyOrderState(ctx, record, current)
	}
	return true, externalChanged, "", s.applyOrderState(ctx, record, current)
}

// observeOrderFills 在所有订单入口（已有订单更新、首次导入、由成交触发的导入）统一记录交易所观察到的累计成交量；
// 累计成交领先本地成交明细时，终态转换会释放预留，而余额还没有反映这些成交，所以先抬高待确认水位并关闭准入，
// 明细补齐且余额覆盖该时间后才由完整同步恢复。
func (s *Service) observeOrderFills(
	ctx context.Context,
	account store.TradingAccountRecord,
	record store.OrderRecord,
	current exchange.Order,
) error {
	stored, parseErr := shared.ParseDecimal(record.FilledQuantity)
	if parseErr != nil {
		return parseErr
	}
	ahead := current.FilledQuantity.Cmp(stored) > 0 && account.ExecutionMode != string(exchange.ExecutionModePaper)
	until := current.UpdatedAt.UnixMilli()
	if until <= 0 {
		until = s.now().UnixMilli()
	}
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.RaiseObservedFilledQuantity(record.SpaceID, record.OrderID, current.FilledQuantity); err != nil {
			return err
		}
		if !ahead {
			return nil
		}
		if err := tx.RaiseBalancePending(account.SpaceID, account.TradingAccountID, account.WalletFor(record.MarketType), until); err != nil {
			return err
		}
		return tx.UpdateTradingAccountReadiness(
			account.SpaceID, account.TradingAccountID, false, s.now().UnixMilli(), fillapply.AwaitingBalanceReason,
		)
	})
}

func (s *Service) applyOrderState(
	ctx context.Context,
	record store.OrderRecord,
	current exchange.Order,
) error {
	exchangeUpdatedAt := shared.UnixMilli(current.UpdatedAt)
	if exchangeUpdatedAt <= 0 {
		exchangeUpdatedAt = shared.UnixMilli(current.CreatedAt)
	}
	if exchangeUpdatedAt > 0 && record.ExchangeUpdatedAt > exchangeUpdatedAt {
		return nil
	}
	if current.ExchangeOrderID != "" && record.ExchangeOrderID != "" &&
		record.ExchangeOrderID != current.ExchangeOrderID {
		return fmt.Errorf("trade account sync: conflicting Exchange order ID")
	}
	state := orderdomain.State(record.State)
	if state.Terminal() {
		return nil
	}
	switch current.Status {
	case exchange.OrderStatusCanceled, exchange.OrderStatusPartiallyCanceled:
		return s.Fills.ConfirmCancel(ctx, record.SpaceID, record.OrderID)
	case exchange.OrderStatusRejected, exchange.OrderStatusExpired:
		record.ExchangeUpdatedAt = max(record.ExchangeUpdatedAt, exchangeUpdatedAt)
		return s.terminalize(ctx, record, current.Status)
	}
	next := state
	// 还没有交易所结果的订单，快照里查到它（不论挂着、部分成交还是已成交）就是交易所的证据：先认领成挂单，再走正常迁移。
	unconfirmed := state == orderdomain.Pending || state == orderdomain.Submitting || state == orderdomain.SubmitUnknown
	switch current.Status {
	case exchange.OrderStatusOpen:
		if unconfirmed || state == orderdomain.CancelUnknown {
			next = orderdomain.Open
		}
	case exchange.OrderStatusPartiallyFilled:
		if unconfirmed {
			next = orderdomain.Open
		}
		if !shared.MustDecimal(record.FilledQuantity).IsZero() &&
			state != orderdomain.Filled {
			next = orderdomain.PartiallyFilled
		}
	case exchange.OrderStatusFilled:
		if unconfirmed {
			next = orderdomain.Open
		}
		if shared.MustDecimal(record.FilledQuantity).Cmp(shared.MustDecimal(record.Quantity)) == 0 {
			next = orderdomain.Filled
		}
	}
	exchangeOrderID := record.ExchangeOrderID
	if exchangeOrderID == "" {
		exchangeOrderID = current.ExchangeOrderID
	}
	if next == state && exchangeOrderID == record.ExchangeOrderID &&
		exchangeUpdatedAt <= record.ExchangeUpdatedAt {
		return nil
	}
	expected := record.Version
	record.State = string(next)
	record.ExchangeOrderID = exchangeOrderID
	record.ExchangeUpdatedAt = max(record.ExchangeUpdatedAt, exchangeUpdatedAt)
	record.Version++
	if next.Terminal() && record.FinishedAt == 0 {
		record.FinishedAt = s.now().UnixMilli()
	}
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	})
}

func (s *Service) terminalize(
	ctx context.Context,
	record store.OrderRecord,
	status exchange.OrderStatus,
) error {
	// 唯一调用方 applyOrderState 已对终态订单提前返回，这里只处理未结束的订单。
	next, code, reason := orderdomain.Expired, orderdomain.RejectCodeNone, ""
	if status == exchange.OrderStatusRejected {
		next, code, reason = orderdomain.Rejected, orderdomain.RejectCodeExchangeRejected, record.RejectReason
		if record.RejectCode != "" {
			code = orderdomain.RejectCode(record.RejectCode)
		}
		if reason == "" {
			reason = "交易所拒单"
		}
	}
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return s.Fills.FinishOrderTx(tx, record, next, code, reason)
	})
}

// errUnlistedInstrument 表示外部订单所在的合约不在本地标的表里（如 USDC 本位永续、交割合约）：交易所接口和私有流
// 会返回整个账户的订单和成交，这些合约不归 moox 管，调用方跳过这一笔，不让整轮同步失败。
var errUnlistedInstrument = errors.New("trade account sync: 外部订单的标的不在本地标的表里")

func (s *Service) importExternalOrder(
	ctx context.Context,
	account store.TradingAccountRecord,
	current exchange.Order,
	batchFilled shared.Decimal,
	synthetic bool,
) (store.OrderRecord, error) {
	if strings.TrimSpace(current.ExchangeOrderID) == "" ||
		strings.TrimSpace(current.ExchangeSymbol) == "" ||
		!current.Market.Valid() ||
		!account.SupportsMarket(string(current.Market)) ||
		!current.Side.Valid() ||
		current.Quantity.Cmp(shared.Zero()) <= 0 {
		return store.OrderRecord{}, fmt.Errorf("trade account sync: incomplete external order")
	}
	clientOrderID := strings.TrimSpace(current.ClientOrderID)
	if clientOrderID == "" {
		clientOrderID = "external-" + string(current.Market) + "-" + current.ExchangeSymbol + "-" + current.ExchangeOrderID
	}
	environment := account.Environment
	if account.ExecutionMode == "PAPER" || environment == "" {
		environment = "PRODUCTION"
	}
	instrument, err := s.Store.GetInstrumentInEnvironment(
		ctx, account.Exchange, environment, string(current.Market), current.ExchangeSymbol,
	)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.OrderRecord{}, errUnlistedInstrument
	}
	if err != nil {
		return store.OrderRecord{}, err
	}
	reference := current.AveragePrice
	if current.LimitPrice != nil {
		reference = *current.LimitPrice
	}
	if reference.Cmp(shared.Zero()) <= 0 {
		reference = shared.MustDecimal(instrument.PriceTick)
	}
	orderType := current.OrderType
	if orderType != exchange.OrderTypeLimit && orderType != exchange.OrderTypeMarket {
		orderType = exchange.OrderTypeMarket
	}
	tif := current.TimeInForce
	var limitPrice *string
	if orderType == exchange.OrderTypeLimit {
		if current.LimitPrice == nil {
			return store.OrderRecord{}, fmt.Errorf(
				"trade account sync: external LIMIT order has no price",
			)
		}
		value := current.LimitPrice.String()
		limitPrice = &value
		if !tif.ValidForLimit() {
			tif = exchange.TimeInForceGTC
		}
	} else {
		tif = exchange.TimeInForceUnspecified
	}
	positionSide := exchange.RuleFor(current.Market).PositionSide
	referenceAt := current.CreatedAt
	if referenceAt.IsZero() {
		referenceAt = current.UpdatedAt
	}
	if referenceAt.IsZero() {
		referenceAt = s.now()
	}
	ownerID := current.ExchangeOrderID
	if ownerID == "" {
		ownerID = clientOrderID
	}
	logicalAccountID := ""
	if logicalAccount, _, findErr := s.Store.FindLogicalAccountByTradingAccount(
		ctx, account.SpaceID, account.TradingAccountID,
	); findErr == nil {
		logicalAccountID = logicalAccount.LogicalAccountID
	} else if !errors.Is(findErr, gorm.ErrRecordNotFound) {
		return store.OrderRecord{}, findErr
	}
	// 账户创建前下的挂单，创建前的成交已被过滤，累计成交量要从这里起步，否则缺口永远补不上。
	// 成交先于订单处理，要减掉本批还会入账的部分。
	filledQuantity, averagePrice := "0", "0"
	if !current.CreatedAt.IsZero() && current.CreatedAt.Before(account.CreatedAt) {
		if seed := current.FilledQuantity.Sub(batchFilled); seed.Cmp(shared.Zero()) > 0 {
			filledQuantity, averagePrice = seed.String(), current.AveragePrice.String()
		}
	}
	orderIDPrefix := "external:"
	if synthetic {
		orderIDPrefix = orderdomain.SyntheticOrderIDPrefix
	}
	exchangeCloid := ""
	if exchange.Exchange(account.Exchange) == exchange.ExchangeHyperliquid {
		if normalizedCloid, ok := exchange.NormalizeCloid(current.ClientOrderID); ok {
			exchangeCloid = normalizedCloid
		}
	}
	record := store.OrderRecord{
		SpaceID: account.SpaceID,
		OrderID: orderIDPrefix + account.TradingAccountID + ":" + string(current.Market) + ":" +
			current.ExchangeSymbol + ":" + current.ExchangeOrderID,
		TradingAccountID: account.TradingAccountID,
		ClientOrderID:    clientOrderID, ExchangeCloid: exchangeCloid, ExchangeOrderID: current.ExchangeOrderID,
		Exchange: account.Exchange, MarketType: string(current.Market),
		ExchangeSymbol: current.ExchangeSymbol, OrderType: string(orderType),
		TimeInForce: string(tif), Side: string(current.Side),
		PositionSide: string(positionSide), Quantity: current.Quantity.String(),
		LimitPrice: limitPrice, ReferencePrice: reference.String(),
		ReferencePriceAt: shared.UnixMilli(referenceAt), ReduceOnly: current.ReduceOnly,
		OwnerType: "EXTERNAL", OwnerID: ownerID,
		LogicalAccountID: logicalAccountID, State: string(orderdomain.Open),
		FilledQuantity: filledQuantity, AveragePrice: averagePrice, ReservedQuantity: "0",
		RemainingReservedQuantity: "0",
		ExchangeUpdatedAt:         shared.UnixMilli(current.UpdatedAt),
		Version:                   1,
	}
	err = s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateOrder(record)
	})
	if errors.Is(err, store.ErrConflict) {
		if existing, lookupErr := s.lookupOrderByClientOrCloid(
			ctx,
			account.SpaceID,
			account.TradingAccountID,
			current.Market,
			clientOrderID,
		); lookupErr == nil {
			return existing, nil
		} else if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return store.OrderRecord{}, lookupErr
		}
		if current.ExchangeOrderID != "" {
			return s.Store.GetOrderByExchangeID(
				ctx,
				account.SpaceID,
				account.TradingAccountID,
				exchange.SymbolKey{Market: current.Market, Symbol: current.ExchangeSymbol},
				current.ExchangeOrderID,
			)
		}
		return store.OrderRecord{}, gorm.ErrRecordNotFound
	}
	return record, err
}

func (s *Service) fail(
	ctx context.Context,
	account store.TradingAccountRecord,
	cause error,
) (Result, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if setErr := s.setReady(cleanupCtx, account, false, cause); setErr != nil {
		return Result{}, errors.Join(cause, setErr)
	}
	return Result{}, cause
}

// A failed refresh must disable stale admission even while another operation
// owns the account mutex. Only persist readiness; never retry that mutex here.
func (s *Service) failLock(ctx context.Context, tradingAccountID string, cause error) (Result, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	account, err := s.Store.GetTradingAccountByID(cleanupCtx, tradingAccountID)
	if err != nil {
		return Result{}, errors.Join(cause, err)
	}
	if err := s.setReady(cleanupCtx, account, false, cause); err != nil {
		return Result{}, errors.Join(cause, err)
	}
	return Result{}, cause
}

func (s *Service) validate() error {
	if s == nil || s.Store == nil || s.Adapters == nil || s.Fills == nil {
		return ErrServiceConfig
	}
	return nil
}

// wakeTarget 在账户事实变化后定向唤醒该账户所属组合的目标收敛，调用时不能持有账户锁或执行锁。
func (s *Service) wakeTarget(spaceID, logicalAccountID string) {
	if s.WakeTarget != nil && spaceID != "" && logicalAccountID != "" {
		s.WakeTarget(spaceID, logicalAccountID)
	}
}

func (s *Service) wakeTargetForAccount(ctx context.Context, spaceID, tradingAccountID string) {
	if s.WakeTarget == nil || spaceID == "" || tradingAccountID == "" {
		return
	}
	logicalAccountID, err := s.logicalAccountOf(ctx, spaceID, tradingAccountID)
	if err != nil {
		return
	}
	s.wakeTarget(spaceID, logicalAccountID)
}

type syncScope struct {
	spaceID          string
	logicalAccountID string
	unlockAccount    func()
	unlockExecution  func()
}

// lockSyncScope 拿到同步需要的执行锁和账户锁，不碰全局成员锁：同步期间要调用 REST，
// 持有全局锁会让其他组合账户的同步和成交入账一起排队。成员变更同时持有这两把锁，
// 所以复核通过后归属不会变化；复核不一致说明刚好发生了成员变更，释放后重试。
func (s *Service) lockSyncScope(ctx context.Context, tradingAccountID string) (syncScope, error) {
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return syncScope{}, err
	}
	for attempt := 0; attempt < 4; attempt++ {
		logicalAccountID, err := s.logicalAccountOf(ctx, account.SpaceID, tradingAccountID)
		if err != nil {
			return syncScope{}, err
		}
		execution := func() {}
		if logicalAccountID != "" {
			execution, err = s.Store.LockLogicalAccountExecutionContext(ctx, account.SpaceID, logicalAccountID)
			if err != nil {
				return syncScope{}, &orderapp.AccountExecutionError{TradingAccountID: tradingAccountID, Operation: "sync_execution_lock", Err: err}
			}
		}
		unlock, err := s.Store.LockTradingAccountContext(ctx, tradingAccountID)
		if err != nil {
			execution()
			return syncScope{}, &orderapp.AccountExecutionError{TradingAccountID: tradingAccountID, Operation: "sync_account_lock", Err: err}
		}
		confirmed, err := s.logicalAccountOf(ctx, account.SpaceID, tradingAccountID)
		if err == nil && confirmed == logicalAccountID {
			return syncScope{
				spaceID:          account.SpaceID,
				logicalAccountID: logicalAccountID,
				unlockAccount:    unlock,
				unlockExecution:  execution,
			}, nil
		}
		unlock()
		execution()
		if err != nil {
			return syncScope{}, err
		}
	}
	return syncScope{}, fmt.Errorf("%w: logical account membership changed during sync", store.ErrConflict)
}

func (s *Service) logicalAccountOf(ctx context.Context, spaceID, tradingAccountID string) (string, error) {
	logicalAccount, _, err := s.Store.FindLogicalAccountByTradingAccount(ctx, spaceID, tradingAccountID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return logicalAccount.LogicalAccountID, nil
}

func (s *Service) pauseForExternalFact(
	ctx context.Context,
	tradingAccountID string,
) error {
	account, err := s.Store.GetTradingAccountByID(ctx, tradingAccountID)
	if err != nil {
		return err
	}
	logicalAccount, _, err := s.Store.FindLogicalAccountByTradingAccount(
		ctx,
		account.SpaceID,
		tradingAccountID,
	)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// 自主下单组合没有自动执行，PauseLogicalAccount 对自主下单为空操作。
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		// 组合已经被系统自动暂停（例如保证金率风控）时保留原来的原因：
		// 风控靠这个原因补做减仓、生成关注项，不能被外部订单的原因覆盖。
		current, err := tx.GetLogicalAccount(logicalAccount.SpaceID, logicalAccount.LogicalAccountID)
		if err != nil {
			return err
		}
		if current.Pause().Auto() {
			log.WarnContextf(ctx, "组合 %s 的执行账户 %s 发现外部订单或成交，组合已被系统自动暂停，保留原有原因：%s",
				logicalAccount.LogicalAccountID, tradingAccountID, current.PauseReason)
			return nil
		}
		return tx.PauseLogicalAccount(
			logicalAccount.SpaceID,
			logicalAccount.LogicalAccountID,
			store.SystemPause("发现外部订单或成交 EXTERNAL："+tradingAccountID),
		)
	})
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Service) lateFillWindow() time.Duration {
	if s != nil && s.LateFillWindow > 0 {
		return s.LateFillWindow
	}
	return 5 * time.Minute
}

func cloneCursors(current store.FillCursors) store.FillCursors {
	result := make(store.FillCursors, len(current))
	for symbol, cursor := range current {
		result[symbol] = cursor
	}
	return result
}

func mergePrivateSnapshot(
	current store.TradingAccountSnapshot,
	update exchange.AccountSnapshot,
) store.TradingAccountSnapshot {
	incoming := store.SnapshotFromExchange(update)
	if update.Present.Balances {
		type balanceKey struct{ wallet, asset string }
		balances := make(
			map[balanceKey]store.AssetBalance,
			len(current.Balances)+len(incoming.Balances),
		)
		order := make([]balanceKey, 0, len(current.Balances)+len(incoming.Balances))
		for _, balance := range current.Balances {
			key := balanceKey{balance.Wallet, balance.Asset}
			if _, found := balances[key]; !found {
				order = append(order, key)
			}
			balances[key] = balance
		}
		for _, balance := range incoming.Balances {
			key := balanceKey{balance.Wallet, balance.Asset}
			if _, found := balances[key]; !found {
				order = append(order, key)
			}
			balances[key] = balance
			// 私有流只带来部分钱包的余额：这些钱包的更新时间跟着推进，其他钱包保持原样。
			if current.WalletUpdatedAt == nil {
				current.WalletUpdatedAt = make(map[string]int64)
			}
			current.WalletUpdatedAt[balance.Wallet] = incoming.ExchangeUpdatedAt
		}
		current.Balances = current.Balances[:0]
		for _, key := range order {
			current.Balances = append(current.Balances, balances[key])
		}
	}
	// 权益不跟私有推送：推送里的 Equity 是适配器口径，统一权益由随后的完整同步按公式重算。
	for _, field := range []struct {
		present     bool
		destination *string
		source      string
	}{
		{update.Present.AvailableFunds, &current.AvailableFunds, incoming.AvailableFunds},
		{update.Present.UsedMargin, &current.UsedMargin, incoming.UsedMargin},
		{
			update.Present.MaintenanceMargin,
			&current.MaintenanceMargin,
			incoming.MaintenanceMargin,
		},
		{update.Present.UnrealizedPnL, &current.UnrealizedPnL, incoming.UnrealizedPnL},
	} {
		if field.present {
			*field.destination = field.source
		}
	}
	if update.Present.MaintenanceMargin {
		// 维持保证金被私有事件更新了，上一次完整读到的 uniMMR 已经过期：清掉，监控退回用权益和维持保证金自己算。
		current.UniMMR = ""
	}
	current.ExchangeUpdatedAt = incoming.ExchangeUpdatedAt
	return current
}

func positionRecord(
	account store.TradingAccountRecord,
	position exchange.Position,
) store.PositionRecord {
	exchangeSymbol := position.ExchangeSymbol
	return store.PositionRecord{
		SpaceID: account.SpaceID, TradingAccountID: account.TradingAccountID,
		MarketType: string(position.Market), InstrumentID: position.InstrumentID, ExchangeSymbol: exchangeSymbol,
		PositionSide:   string(position.PositionSide),
		SignedQuantity: position.SignedQuantity.String(),
		EntryPrice:     position.EntryPrice.String(), MarkPrice: position.MarkPrice.String(),
		Leverage: position.Leverage.String(), MarginMode: string(position.MarginMode),
		UsedMargin:        position.UsedMargin.String(),
		LiquidationPrice:  position.LiquidationPrice.String(),
		UnrealizedPnL:     position.UnrealizedPnL.String(),
		RealizedPnL:       position.RealizedPnL.String(),
		ExchangeUpdatedAt: shared.UnixMilli(position.ExchangeUpdatedAt),
	}
}
