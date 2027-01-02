package order

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	gonanoid "github.com/matoous/go-nanoid/v2"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fillapply"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
	"github.com/rs/xid"
	"gorm.io/gorm"
)

var (
	ErrIdempotencyConflict = errors.New("同一个幂等键已经用于内容不同的订单")
	ErrServiceConfig       = errors.New("下单服务未配置")
	ErrCrossZero           = errors.New("订单不能跨过零持仓")
	ErrExternalConflict    = errors.New("存在外部活动订单")
	ErrAutomationPaused    = errors.New("组合账户自动执行已暂停")
	ErrTargetOwnerConflict = errors.New("目标所属的策略会话已不再持有组合账户")
	ErrTargetExpired       = errors.New("目标已过有效期")
	ErrAccountNotReady     = errors.New("账户未就绪")
	ErrRiskRestricted      = errors.New("组合已被风控限制开仓，只能平仓；解除后再下单")
)

type AdapterSource interface {
	Adapter(tradingAccountID string) (execution.ExecutionAdapter, error)
}

type AccountSyncer interface {
	SyncAccount(context.Context, string) error
}

// LightSyncer 只读持仓和账户恢复准入。同步器实现时，下单之后和余额拒单之后用它，不读全部挂单。
type LightSyncer interface {
	SyncAccountLight(context.Context, string) error
}

func (s *Service) syncLight(ctx context.Context, tradingAccountID string) error {
	if light, ok := s.Syncer.(LightSyncer); ok {
		return light.SyncAccountLight(ctx, tradingAccountID)
	}
	return s.Syncer.SyncAccount(ctx, tradingAccountID)
}

type CancelConfirmer interface {
	ConfirmCancel(context.Context, string, string) error
}

// SymbolConfigurer 在首次开仓前把杠杆设置到交易所。
type SymbolConfigurer interface {
	EnsureSymbolConfig(ctx context.Context, tradingAccountID string, symbol exchange.SymbolKey, leverage shared.Decimal) error
}

type Service struct {
	SymbolConfig        SymbolConfigurer
	Store               *store.Store
	Validator           Validator
	Adapters            AdapterSource
	Syncer              AccountSyncer
	NewOrderID          func() string
	Now                 func() time.Time
	UnknownLookupWindow time.Duration
	// RequestSync 请求账户会话做一次防抖轻量同步，返回 false 时由服务自己同步。
	RequestSync func(tradingAccountID string) bool

	// lookups 记录批量解析未知订单时每笔最近一次查询的时间，用于限制查询次数。
	lookupMu sync.Mutex
	lookups  map[string]time.Time
}

// defaultUnknownLookupWindow 是提交结果未知的订单退回待提交前的观察窗口：交易所已收下请求、后端延迟执行的订单
// 可能晚于几十秒才查得到，窗口取 2 分钟，换这类罕见订单晚 90 秒重发。
const defaultUnknownLookupWindow = 2 * time.Minute

func (s *Service) unknownLookupWindow() time.Duration {
	if s.UnknownLookupWindow > 0 {
		return s.UnknownLookupWindow
	}
	return defaultUnknownLookupWindow
}

func (s *Service) Get(
	ctx context.Context,
	spaceID string,
	orderID string,
) (orderdomain.Order, error) {
	if s == nil || s.Store == nil {
		return orderdomain.Order{}, ErrServiceConfig
	}
	record, err := s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	return domainOrder(record)
}

func (s *Service) Place(
	ctx context.Context,
	spaceID string,
	spec orderdomain.OrderSpec,
) (orderdomain.Order, error) {
	if s == nil || s.Store == nil {
		return orderdomain.Order{}, ErrServiceConfig
	}
	if spec.ClientOrderID == "" {
		spec.ClientOrderID = xid.New().String()
		spec.ClientOrderSpec.ClientOrderID = spec.ClientOrderID
	}
	unlock, err := s.Store.LockTradingAccountContext(ctx, spec.TradingAccountID)
	if err != nil {
		return orderdomain.Order{}, accountExecutionError(spec.TradingAccountID, "place_lock", err)
	}
	defer unlock()
	if existing, err := s.Store.GetOrderByClientID(
		ctx,
		spaceID,
		spec.TradingAccountID,
		exchange.MarketOfInstrumentID(spec.InstrumentID),
		spec.ClientOrderID,
	); err == nil {
		if !sameSpec(existing, spec) {
			return orderdomain.Order{}, ErrIdempotencyConflict
		}
		return domainOrder(existing)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return orderdomain.Order{}, err
	}
	spec, err = s.deriveReducePositionOnly(ctx, spec)
	if err != nil {
		return orderdomain.Order{}, err
	}
	validation, err := s.Validator.validate(ctx, spaceID, spec, true)
	if err != nil {
		return orderdomain.Order{}, err
	}
	// 按适配器的 OrderPolicy 决定是否需现查方向可执行价并重算预留，上层服务不感知模拟盘细节。
	if orderPolicyOf(validation, nil).NeedsExecutableQuote() {
		spec, err = s.adapterExecutableReference(ctx, spec, validation)
		if err != nil {
			return orderdomain.Order{}, err
		}
		validation, err = s.Validator.validate(ctx, spaceID, spec, true)
		if err != nil {
			return orderdomain.Order{}, err
		}
	}

	marginAdjustment, err := s.paperMarginAdjustment(ctx, validation)
	if err != nil {
		return orderdomain.Order{}, err
	}
	id := s.orderID()
	aggregate, err := orderdomain.New(shared.OrderID(id), spec)
	if err != nil {
		return orderdomain.Order{}, err
	}
	record := orderRecord(validation, *aggregate)
	err = s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if riskGuarded(validation.Instrument.MarketType, spec) {
			restricted, err := tx.HasRiskRestriction(validation.Account.SpaceID, spec.Owner.LogicalAccountID)
			if err != nil {
				return err
			}
			if restricted {
				return ErrRiskRestricted
			}
		}
		if validation.Instrument.InstrumentID != "" &&
			exchange.RuleFor(validation.Instrument.MarketType).ReduceOnly &&
			spec.ReducePositionOnly {
			accountRecord, err := tx.GetTradingAccount(validation.Account.SpaceID, spec.TradingAccountID)
			if err != nil {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				accountRecord = store.TradingAccountRecord{}
			}
			instrumentRecord, err := tx.GetInstrumentByIDForAccount(
				validation.Account.SpaceID, spec.TradingAccountID, validation.Instrument.InstrumentID,
			)
			if err != nil {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				instrumentRecord = store.InstrumentRecord{}
			}
			if accountRecord.TradingAccountID != "" && instrumentRecord.InstrumentID != "" {
				reducible, err := tx.AvailableReducibleQuantity(accountRecord, instrumentRecord)
				if err != nil {
					return err
				}
				if spec.Quantity.Cmp(reducible) > 0 {
					return ErrReduceOnly
				}
			}
		}
		if !validation.ReservedQuantity.IsZero() {
			if orderPolicyOf(validation, nil).UsesPaperBalance() {
				if err := checkPaperFunds(tx, validation, marginAdjustment, validation.ReservedQuantity, "", "", s.now()); err != nil {
					return err
				}
				return tx.CreateOrder(record)
			}
			available, err := availableReservationFunds(tx, validation, marginAdjustment, s.now())
			if err != nil {
				return err
			}
			if available.Cmp(validation.ReservedQuantity) < 0 {
				return ErrInsufficientFunds
			}
		}
		if err := tx.CreateOrder(record); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			existing, getErr := s.Store.GetOrderByClientID(
				ctx,
				validation.Account.SpaceID,
				spec.TradingAccountID,
				validation.Instrument.MarketType,
				spec.ClientOrderID,
			)
			if getErr != nil {
				return orderdomain.Order{}, getErr
			}
			if !sameSpec(existing, spec) {
				return orderdomain.Order{}, ErrIdempotencyConflict
			}
			return domainOrder(existing)
		}
		return orderdomain.Order{}, err
	}
	return domainOrder(record)
}

func (s *Service) oppositeDust(
	ctx context.Context,
	account store.TradingAccountRecord,
	spec orderdomain.OrderSpec,
	current shared.Decimal,
) bool {
	if s.Store == nil {
		return false
	}
	instrument, err := s.Store.GetInstrumentByIDForAccount(ctx, account.SpaceID, account.TradingAccountID, spec.InstrumentID)
	if err != nil {
		return false
	}
	step, stepErr := shared.ParseDecimal(instrument.ExchangeQuantityStep)
	minimum, minimumErr := shared.ParseDecimal(instrument.MinExchangeQuantity)
	contractValue, valueErr := shared.ParseDecimal(instrument.ContractValue)
	if stepErr != nil || minimumErr != nil || valueErr != nil || contractValue.Cmp(shared.Zero()) <= 0 {
		return false
	}
	contracts := current.Abs().Div(contractValue)
	return contracts.Cmp(step) < 0 || contracts.Cmp(minimum) < 0
}

func (s *Service) deriveReducePositionOnly(
	ctx context.Context,
	spec orderdomain.OrderSpec,
) (orderdomain.OrderSpec, error) {
	if s.Validator.Accounts == nil {
		return spec, ErrServiceConfig
	}
	account, err := s.Validator.Accounts.ExecutionEligibility(ctx, spec.TradingAccountID)
	if err != nil {
		return spec, err
	}
	spec.ReducePositionOnly = false
	if !exchange.RuleFor(account.MarketForInstrument(spec.InstrumentID)).ReduceOnly {
		return spec, nil
	}
	if s.Validator.Positions == nil {
		return spec, ErrServiceConfig
	}
	var position exchange.Position
	var positionErr error
	if scoped, ok := s.Validator.Positions.(AccountPositionSource); ok {
		position, positionErr = scoped.GetPositionForAccount(ctx, spec.TradingAccountID, spec.InstrumentID)
	} else {
		position, positionErr = s.Validator.Positions.GetPosition(ctx, spec.TradingAccountID, spec.InstrumentID)
	}
	if positionErr != nil {
		return spec, positionErr
	}
	current := position.SignedQuantity
	if current.IsZero() {
		return spec, nil
	}
	reducing := (current.Cmp(shared.Zero()) > 0 && spec.Side == exchange.SideSell) ||
		(current.Cmp(shared.Zero()) < 0 && spec.Side == exchange.SideBuy)
	if !reducing {
		return spec, nil
	}
	if spec.Quantity.Cmp(current.Abs()) > 0 {
		// 下不了单的反向零头不算持仓，目标要能越过它加仓。
		if spec.Owner.Type == orderdomain.OwnerTarget && s.oppositeDust(ctx, account, spec, current) {
			return spec, nil
		}
		if spec.Owner.Type == orderdomain.OwnerOperator ||
			spec.Owner.Type == orderdomain.OwnerTarget {
			return spec, ErrCrossZero
		}
		return spec, nil
	}
	spec.ReducePositionOnly = true
	return spec, nil
}

func (s *Service) refreshReducePositionOnly(
	ctx context.Context,
	spec orderdomain.OrderSpec,
) (orderdomain.OrderSpec, error) {
	previous := spec.ReducePositionOnly
	refreshed, err := s.deriveReducePositionOnly(ctx, spec)
	if err != nil {
		return spec, err
	}
	if previous && !refreshed.ReducePositionOnly {
		return spec, ErrReduceOnly
	}
	return refreshed, nil
}

func (s *Service) Submit(
	ctx context.Context,
	spaceID string,
	orderID string,
) (orderdomain.Order, error) {
	if s == nil || s.Store == nil || s.Adapters == nil {
		return orderdomain.Order{}, ErrServiceConfig
	}
	record, err := s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	var result orderdomain.Order
	var synchronize bool
	err = func() error {
		unlockExecution := func() {}
		if record.OwnerType == string(orderdomain.OwnerTarget) &&
			record.LogicalAccountID != "" {
			// 完整同步可能长时间占着执行锁：等待必须响应调用方的期限，超时后返回可重试错误，
			// 否则串行的目标 worker 会被一个账户卡住，后面的健康账户也得不到处理。
			unlock, lockErr := s.Store.LockLogicalAccountExecutionContext(
				ctx,
				record.SpaceID,
				record.LogicalAccountID,
			)
			if lockErr != nil {
				return &AccountExecutionError{TradingAccountID: record.TradingAccountID, Operation: "submit_execution_lock", Err: lockErr}
			}
			unlockExecution = unlock
		}
		defer unlockExecution()

		unlockAccount, lockErr := s.Store.LockTradingAccountContext(ctx, record.TradingAccountID)
		if lockErr != nil {
			return &AccountExecutionError{TradingAccountID: record.TradingAccountID, Operation: "submit_lock", Err: lockErr}
		}
		defer unlockAccount()
		currentRecord, getErr := s.Store.GetOrder(ctx, spaceID, orderID)
		if getErr != nil {
			return getErr
		}
		current, domainErr := domainOrder(currentRecord)
		if domainErr != nil {
			return domainErr
		}
		switch current.State {
		case orderdomain.Pending:
			if conflictErr := s.rejectTargetExternalConflict(ctx, currentRecord); conflictErr != nil {
				result = current
				return conflictErr
			}
			result, synchronize, domainErr = s.submit(ctx, currentRecord)
		case orderdomain.Submitting, orderdomain.SubmitUnknown:
			result, domainErr = s.resolveUnknown(ctx, currentRecord, current)
			synchronize = domainErr == nil && result.State == orderdomain.Open
		case orderdomain.Rejected:
			result = current
			domainErr = errors.New(currentRecord.RejectReason)
		default:
			result = current
		}
		return domainErr
	}()
	if result.State == orderdomain.Rejected && exchange.IsKind(err, exchange.ErrorInsufficientBalance) && s.Syncer != nil {
		// A definitive balance rejection invalidates the local capacity estimate.
		// Refresh outside execution locks; the next convergence may choose another
		// member, but this call must not submit a second child or mask the rejection.
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return result, errors.Join(err, s.syncLight(refreshCtx, record.TradingAccountID))
	}
	if err != nil || !synchronize || s.Syncer == nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := s.syncLight(ctx, record.TradingAccountID); err != nil {
		return result, err
	}
	return s.Get(ctx, record.SpaceID, record.OrderID)
}

func (s *Service) rejectTargetExternalConflict(
	ctx context.Context,
	record store.OrderRecord,
) error {
	if err := s.authorizeTargetSubmit(ctx, record); err != nil {
		return err
	}
	if record.OwnerType != string(orderdomain.OwnerTarget) ||
		record.LogicalAccountID == "" {
		return nil
	}
	// 查的是整个组合有没有外部订单，同一批各笔子单共用一次结果。
	key := strings.Join([]string{"external", record.SpaceID, record.LogicalAccountID}, "\x00")
	return reuseAuthorization(ctx, key, func() error {
		records, _, err := s.Store.ListOrders(ctx, record.SpaceID, store.OrderQuery{
			LogicalAccountID: record.LogicalAccountID,
			OnlyOpen:         true,
			Limit:            1000,
		})
		if err != nil {
			return err
		}
		for _, current := range records {
			if current.OwnerType == string(orderdomain.OwnerExternal) {
				return ErrExternalConflict
			}
		}
		return nil
	})
}

type authorizationReuseKey struct{}

type authorizationReuse struct {
	mu      sync.Mutex
	results map[string]error
}

// withAuthorizationReuse 让批量提交的一个阶段内，同一执行账户、同一目标的授权检查只做一次。
// 准备阶段和发送前各用一份：准备期间目标变了，发送前那次新检查仍会拦住，不会有子单发出。
func withAuthorizationReuse(ctx context.Context) context.Context {
	return context.WithValue(ctx, authorizationReuseKey{}, &authorizationReuse{results: make(map[string]error)})
}

func (s *Service) authorizeTargetSubmit(
	ctx context.Context,
	record store.OrderRecord,
) error {
	if record.OwnerType != string(orderdomain.OwnerTarget) ||
		record.LogicalAccountID == "" {
		return nil
	}
	key := strings.Join([]string{record.SpaceID, record.TradingAccountID, record.LogicalAccountID, record.InstanceID, record.OwnerID}, "\x00")
	return reuseAuthorization(ctx, key, func() error { return s.checkTargetAuthorization(ctx, record) })
}

// reuseAuthorization 在 ctx 带有复用范围时，同一 key 只调用一次 check 并复用结果（包括错误）。
func reuseAuthorization(ctx context.Context, key string, check func() error) error {
	reuse, _ := ctx.Value(authorizationReuseKey{}).(*authorizationReuse)
	if reuse == nil {
		return check()
	}
	reuse.mu.Lock()
	defer reuse.mu.Unlock()
	if err, ok := reuse.results[key]; ok {
		return err
	}
	err := check()
	if err == nil || reusableAuthorizationError(err) {
		// 存储繁忙、超时这类瞬时错误不复用，同批后面的单各自重试。
		reuse.results[key] = err
	}
	return err
}

func reusableAuthorizationError(err error) bool {
	return errors.Is(err, ErrTargetExpired) || errors.Is(err, ErrTargetOwnerConflict) ||
		errors.Is(err, ErrAutomationPaused) || errors.Is(err, ErrAccountNotReady) || errors.Is(err, ErrExternalConflict)
}

func (s *Service) checkTargetAuthorization(
	ctx context.Context,
	record store.OrderRecord,
) error {
	account, err := s.Store.GetTradingAccountByID(
		ctx,
		record.TradingAccountID,
	)
	if err != nil {
		return err
	}
	if account.Status != string(exchange.AccountStatusEnabled) || !account.Ready {
		return ErrAccountNotReady
	}
	logicalAccount, err := s.Store.GetLogicalAccount(
		ctx,
		record.SpaceID,
		record.LogicalAccountID,
	)
	if err != nil {
		return err
	}
	if logicalAccount.ControlMode != "STRATEGY" {
		return ErrTargetOwnerConflict
	}
	if !logicalAccount.IsActive() {
		return ErrAutomationPaused
	}
	// 目标单可能在提交之前很久就准备好了：提交前再读一次组合的当前目标行，确认这笔单的目标仍是当前目标、
	// 仍属同一个实例（目标号相同就是同一个会话），并且还在有效期内，旧单不能跨过策略会话的边界。
	currentTarget, err := s.Store.GetCurrentTarget(ctx, record.SpaceID, record.LogicalAccountID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrTargetOwnerConflict
	}
	if err != nil {
		return err
	}
	if currentTarget.TargetID != record.OwnerID || currentTarget.InstanceID != record.InstanceID {
		return ErrTargetOwnerConflict
	}
	now := s.now().UTC().UnixMilli()
	if now < currentTarget.BarEndTime || now >= currentTarget.ValidUntil {
		return ErrTargetExpired
	}
	return nil
}

// Cancel 撤单，撤单请求成功后同步一次账户确认撤单结果。
func (s *Service) Cancel(
	ctx context.Context,
	spaceID string,
	orderID string,
) (orderdomain.Order, error) {
	return s.cancel(ctx, spaceID, orderID, true)
}

// CancelWithoutSync 撤单但不做撤单后的账户同步：一次撤一批单（例如目标过期时撤组合里所有目标单）时，
// 每笔都同步会让 N 笔挂单做 N 次全量同步、超出调用期限。调用方撤完之后对每个撤过单的账户调用一次 SyncAfterCancel。
func (s *Service) CancelWithoutSync(
	ctx context.Context,
	spaceID string,
	orderID string,
) (orderdomain.Order, error) {
	return s.cancel(ctx, spaceID, orderID, false)
}

// SyncAfterCancel 在一批撤单之后同步一次账户（读全部挂单，确认撤单结果）。
func (s *Service) SyncAfterCancel(ctx context.Context, tradingAccountID string) error {
	if s == nil || s.Syncer == nil {
		return ErrServiceConfig
	}
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return s.Syncer.SyncAccount(syncCtx, tradingAccountID)
}

func (s *Service) cancel(
	ctx context.Context,
	spaceID string,
	orderID string,
	syncAfter bool,
) (orderdomain.Order, error) {
	if s == nil || s.Store == nil || s.Adapters == nil || s.Syncer == nil {
		return orderdomain.Order{}, ErrServiceConfig
	}
	record, err := s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	adapter, err := s.Adapters.Adapter(record.TradingAccountID)
	if err != nil {
		return orderdomain.Order{}, accountExecutionError(record.TradingAccountID, "adapter", err)
	}
	aggregate, err := domainOrder(record)
	if err != nil {
		return orderdomain.Order{}, err
	}
	expected := aggregate.Version
	if err = aggregate.BeginCancel(); err != nil {
		return orderdomain.Order{}, err
	}
	applyAggregate(&record, aggregate)
	if err = s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return orderdomain.Order{}, err
	}

	response, callErr := adapter.CancelOrder(ctx, cancelOrderRequest(record))
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer persistCancel()
	ctx = persistCtx
	if callErr == nil {
		telemetry.OrderCancels.WithLabelValues(record.TradingAccountID).Inc()
		account, accountErr := s.Store.GetTradingAccountByID(ctx, record.TradingAccountID)
		if accountErr != nil {
			return orderdomain.Order{}, accountErr
		}
		policy := execution.ResolveOrderPolicy(adapter, account)
		if policy.ConfirmsCancelLocally() &&
			response.Status == exchange.OrderStatusCanceled {
			if confirmer, ok := s.Syncer.(CancelConfirmer); ok {
				if confirmErr := confirmer.ConfirmCancel(ctx, record.SpaceID, record.OrderID); confirmErr != nil {
					return orderdomain.Order{}, confirmErr
				}
				if syncAfter {
					if syncErr := s.Syncer.SyncAccount(ctx, record.TradingAccountID); syncErr != nil {
						return orderdomain.Order{}, syncErr
					}
				}
				return s.Get(ctx, record.SpaceID, record.OrderID)
			}
		}
		if !syncAfter {
			return aggregate, nil
		}
		err = s.Syncer.SyncAccount(ctx, record.TradingAccountID)
		return aggregate, err
	}

	latest, getErr := s.Store.GetOrder(persistCtx, spaceID, orderID)
	if getErr != nil {
		return orderdomain.Order{}, getErr
	}
	current, getErr := domainOrder(latest)
	if getErr != nil {
		return orderdomain.Order{}, getErr
	}
	// A private execution update can settle the order while CancelOrder is in
	// flight. The persisted terminal state is authoritative over its late error.
	if current.State.Terminal() {
		return current, nil
	}
	expected = current.Version
	if uncertainExchangeError(callErr) {
		err = current.MarkCancelUnknown()
	} else {
		err = current.CancelRejected()
	}
	if err != nil {
		return orderdomain.Order{}, err
	}
	return s.saveCancelFailure(persistCtx, latest, current, expected, callErr)
}

// saveCancelFailure 把撤单失败后迁移出的新状态落库，返回撤单失败的错误；
// 落库遇到版本冲突而订单已被别处结束时，以已落的终态为准。
func (s *Service) saveCancelFailure(
	ctx context.Context,
	record store.OrderRecord,
	current orderdomain.Order,
	expected uint64,
	callErr error,
) (orderdomain.Order, error) {
	applyAggregate(&record, current)
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return s.cancelUpdateError(ctx, record.SpaceID, record.OrderID, err)
	}
	return current, accountExecutionError(record.TradingAccountID, "cancel", callErr)
}

func (s *Service) RecoverCancel(
	ctx context.Context,
	spaceID string,
	orderID string,
) (orderdomain.Order, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if s == nil || s.Store == nil || s.Adapters == nil || s.Syncer == nil {
		return orderdomain.Order{}, ErrServiceConfig
	}
	record, err := s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	current, err := domainOrder(record)
	if err != nil {
		return orderdomain.Order{}, err
	}
	if current.State != orderdomain.Canceling &&
		current.State != orderdomain.CancelUnknown {
		return current, orderdomain.ErrInvalidTransition
	}
	adapter, err := s.Adapters.Adapter(record.TradingAccountID)
	if err != nil {
		return current, accountExecutionError(record.TradingAccountID, "adapter", err)
	}
	found, lookupErr := lookupOrder(ctx, adapter, record)
	if lookupErr != nil {
		return current, accountExecutionError(record.TradingAccountID, "cancel_lookup", lookupErr)
	}
	if found.Status != exchange.OrderStatusOpen && found.Status != exchange.OrderStatusPartiallyFilled {
		// Only the sync/applier pipeline can import fills and release resources.
		// A terminal lookup suppresses another cancel even while those facts lag.
		if err := ctx.Err(); err != nil {
			return current, accountExecutionError(record.TradingAccountID, "cancel_sync", err)
		}
		if err := s.Syncer.SyncAccount(ctx, record.TradingAccountID); err != nil {
			return current, err
		}
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return s.Get(readCtx, spaceID, orderID)
	}
	latest, err := s.Get(ctx, spaceID, orderID)
	if err != nil {
		return current, err
	}
	if latest.State.Terminal() {
		return latest, nil
	}
	if err := ctx.Err(); err != nil {
		return latest, accountExecutionError(record.TradingAccountID, "cancel_lookup", err)
	}
	ioCtx := ctx
	cancelReq := cancelOrderRequest(record)
	if cancelReq.ExchangeOrderID == "" && found.ExchangeOrderID != "" {
		cancelReq.ExchangeOrderID = found.ExchangeOrderID
	}
	_, callErr := adapter.CancelOrder(ctx, cancelReq)
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer persistCancel()
	if callErr == nil {
		if err := ioCtx.Err(); err != nil {
			return current, accountExecutionError(record.TradingAccountID, "cancel_sync", err)
		}
		if err := s.Syncer.SyncAccount(ioCtx, record.TradingAccountID); err != nil {
			return current, err
		}
		return s.Get(persistCtx, spaceID, orderID)
	}
	if exchange.NotAccepted(callErr) {
		// 限流期间撤单没有发出，状态保持不变，下一轮再试。
		return current, accountExecutionError(record.TradingAccountID, "cancel", callErr)
	}
	if !uncertainExchangeError(callErr) {
		if err := ioCtx.Err(); err != nil {
			return current, errors.Join(accountExecutionError(record.TradingAccountID, "cancel", callErr), accountExecutionError(record.TradingAccountID, "cancel_sync", err))
		}
		if err := s.Syncer.SyncAccount(ioCtx, record.TradingAccountID); err != nil {
			return current, errors.Join(accountExecutionError(record.TradingAccountID, "cancel", callErr), err)
		}
	}
	// Even an uncertain response can arrive after a private terminal update.
	record, err = s.Store.GetOrder(persistCtx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	current, err = domainOrder(record)
	if err != nil {
		return orderdomain.Order{}, err
	}
	if current.State.Terminal() ||
		(current.State != orderdomain.Canceling && current.State != orderdomain.CancelUnknown) {
		return current, nil
	}
	expected := current.Version
	switch {
	case uncertainExchangeError(callErr) && current.State == orderdomain.Canceling:
		err = current.MarkCancelUnknown()
	case uncertainExchangeError(callErr):
		return current, accountExecutionError(record.TradingAccountID, "cancel", callErr)
	case current.State == orderdomain.Canceling:
		err = current.CancelRejected()
	default:
		err = current.CancelStillOpen()
	}
	if err != nil {
		return current, err
	}
	return s.saveCancelFailure(persistCtx, record, current, expected, callErr)
}

func cancelOrderRequest(record store.OrderRecord) exchange.CancelOrderRequest {
	return exchange.CancelOrderRequest{
		Symbol:          exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol),
		ClientOrderID:   record.ClientOrderID,
		ExchangeOrderID: record.ExchangeOrderID,
	}
}

func lookupOrder(
	ctx context.Context,
	adapter execution.ExecutionAdapter,
	record store.OrderRecord,
) (exchange.Order, error) {
	key := exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol)
	if record.ExchangeOrderID != "" {
		return adapter.GetOrderByExchangeID(ctx, key, record.ExchangeOrderID)
	}
	return adapter.GetOrder(ctx, key, record.ClientOrderID)
}

func (s *Service) cancelUpdateError(ctx context.Context, spaceID, orderID string, updateErr error) (orderdomain.Order, error) {
	if errors.Is(updateErr, store.ErrConflict) {
		latest, err := s.Get(ctx, spaceID, orderID)
		if err != nil {
			return orderdomain.Order{}, err
		}
		if latest.State.Terminal() {
			return latest, nil
		}
	}
	return orderdomain.Order{}, updateErr
}

func (s *Service) DiscardPending(
	ctx context.Context,
	spaceID string,
	orderID string,
) (orderdomain.Order, error) {
	if s == nil || s.Store == nil {
		return orderdomain.Order{}, ErrServiceConfig
	}
	record, err := s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	unlock, err := s.Store.LockTradingAccountContext(ctx, record.TradingAccountID)
	if err != nil {
		return orderdomain.Order{}, &AccountExecutionError{TradingAccountID: record.TradingAccountID, Operation: OperationDiscardPendingLock, Err: err}
	}
	defer unlock()
	record, err = s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	current, err := domainOrder(record)
	if err != nil {
		return orderdomain.Order{}, err
	}
	expected := current.Version
	if err := current.DiscardPending(); err != nil {
		return orderdomain.Order{}, err
	}
	applyAggregate(&record, current)
	record.RemainingReservedQuantity = "0"
	record.FinishedAt = s.now().UnixMilli()
	observeOrder(record.TradingAccountID, telemetry.OrderDiscarded)
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return orderdomain.Order{}, err
	}
	return current, nil
}

// ForceExpireUnknownAfter 是提交结果未知的订单允许人工强制结束前必须经过的时间：给交易所查单和成交回报留足时间。
const ForceExpireUnknownAfter = 10 * time.Minute

// ErrUnknownTooRecent 表示订单进入结果未知的时间还不够长，不能强制结束。
var ErrUnknownTooRecent = errors.New("订单提交结果未知的时间还不到 10 分钟，暂不能强制结束")

// ExpireUnknown 由人工撤单调用：提交结果一直查不出来的订单（交易所既不返回订单、也不明确返回“没有这张单”）
// 记为已过期并释放预留，让后续目标、清仓和减仓不再被它挡住。它不向交易所发任何请求；
// 订单若其实已在交易所成交，持仓由账户同步的快照纠正。
func (s *Service) ExpireUnknown(
	ctx context.Context,
	spaceID string,
	orderID string,
	reason string,
) (orderdomain.Order, error) {
	if s == nil || s.Store == nil {
		return orderdomain.Order{}, ErrServiceConfig
	}
	record, err := s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	if record.OwnerType == string(orderdomain.OwnerTarget) && record.LogicalAccountID != "" {
		unlockExecution, err := s.Store.LockLogicalAccountExecutionContext(ctx, record.SpaceID, record.LogicalAccountID)
		if err != nil {
			return orderdomain.Order{}, &AccountExecutionError{TradingAccountID: record.TradingAccountID, Operation: "expire_unknown_lock", Err: err}
		}
		defer unlockExecution()
	}
	unlock, err := s.Store.LockTradingAccountContext(ctx, record.TradingAccountID)
	if err != nil {
		return orderdomain.Order{}, &AccountExecutionError{TradingAccountID: record.TradingAccountID, Operation: "expire_unknown_lock", Err: err}
	}
	defer unlock()
	record, err = s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	current, err := domainOrder(record)
	if err != nil {
		return orderdomain.Order{}, err
	}
	if current.State != orderdomain.SubmitUnknown {
		return current, nil
	}
	if record.SubmittedAt <= 0 || s.now().Sub(time.UnixMilli(record.SubmittedAt)) < ForceExpireUnknownAfter {
		return current, ErrUnknownTooRecent
	}
	expected := current.Version
	if err := current.Expire(); err != nil {
		return orderdomain.Order{}, err
	}
	applyAggregate(&record, current)
	record.RemainingReservedQuantity = "0"
	record.FinishedAt = s.now().UnixMilli()
	record.RejectCode = string(orderdomain.RejectCodeManualExpire)
	record.RejectReason = "提交结果一直未知，人工强制结束：" + strings.TrimSpace(reason)
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return orderdomain.Order{}, err
	}
	return current, nil
}

func (s *Service) ResolveUnknown(
	ctx context.Context,
	spaceID string,
	orderID string,
) (orderdomain.Order, error) {
	if s == nil || s.Store == nil || s.Adapters == nil {
		return orderdomain.Order{}, ErrServiceConfig
	}
	record, err := s.Store.GetOrder(ctx, spaceID, orderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	wasUnknown := record.State == string(orderdomain.Submitting) ||
		record.State == string(orderdomain.SubmitUnknown)
	resolved, err := s.resolveUnknownLocked(ctx, record)
	// 尾部同步在放锁之后：同步要拿执行锁和账户锁。
	if err != nil || !wasUnknown || resolved.State != orderdomain.Open ||
		s.Syncer == nil {
		return resolved, err
	}
	if err := s.Syncer.SyncAccount(ctx, record.TradingAccountID); err != nil {
		return resolved, err
	}
	return s.Get(ctx, record.SpaceID, record.OrderID)
}

// resolveUnknownLocked 持锁解析一笔未知订单，不做尾部同步。目标子单先拿组合账户的执行锁：
// 批量发送时账户锁不跨请求，只有执行锁能保证发送中的 SUBMITTING 不被当成崩溃残留。
func (s *Service) resolveUnknownLocked(ctx context.Context, record store.OrderRecord) (orderdomain.Order, error) {
	if record.OwnerType == string(orderdomain.OwnerTarget) && record.LogicalAccountID != "" {
		unlockExecution, err := s.Store.LockLogicalAccountExecutionContext(ctx, record.SpaceID, record.LogicalAccountID)
		if err != nil {
			return orderdomain.Order{}, &AccountExecutionError{TradingAccountID: record.TradingAccountID, Operation: "resolve_unknown_lock", Err: err}
		}
		defer unlockExecution()
	}
	unlock, err := s.Store.LockTradingAccountContext(ctx, record.TradingAccountID)
	if err != nil {
		return orderdomain.Order{}, &AccountExecutionError{TradingAccountID: record.TradingAccountID, Operation: "resolve_unknown_lock", Err: err}
	}
	defer unlock()
	record, err = s.Store.GetOrder(ctx, record.SpaceID, record.OrderID)
	if err != nil {
		return orderdomain.Order{}, err
	}
	current, err := domainOrder(record)
	if err != nil {
		return current, err
	}
	return s.resolveUnknown(ctx, record, current)
}

func (s *Service) resolveUnknown(
	ctx context.Context,
	record store.OrderRecord,
	current orderdomain.Order,
) (orderdomain.Order, error) {
	if current.State == orderdomain.Submitting {
		expected := current.Version
		if err := current.MarkSubmitUnknown(); err != nil {
			return orderdomain.Order{}, err
		}
		applyAggregate(&record, current)
		if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
			return tx.UpdateOrder(record, expected)
		}); err != nil {
			return orderdomain.Order{}, err
		}
	} else if current.State != orderdomain.SubmitUnknown {
		return current, nil
	}
	adapter, err := s.Adapters.Adapter(record.TradingAccountID)
	if err != nil {
		return current, accountExecutionError(record.TradingAccountID, "adapter", err)
	}
	found, lookupErr := adapter.GetOrder(ctx, exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol), record.ClientOrderID)
	if lookupErr == nil {
		return s.resolveUnknownFound(ctx, record, current, found.ExchangeOrderID)
	}
	// 只有交易所用明确错误码确认“没有这张单”才继续；网关的裸 404 等别的失败一律保持结果未知。
	if !exchange.IsConfirmedOrderMissing(lookupErr) {
		return current, accountExecutionError(record.TradingAccountID, "get_order", lookupErr)
	}
	// 从已同步的位置往后找，不重新拉全部历史。
	cursor := ""
	if account, accountErr := s.Store.GetTradingAccountByID(ctx, record.TradingAccountID); accountErr == nil {
		cursor = account.FillCursors[exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol).String()]
	}
	fills, _, fillsErr := adapter.ListRecentFills(ctx, exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol), cursor)
	if fillsErr != nil {
		return current, accountExecutionError(record.TradingAccountID, "list_fills", fillsErr)
	}
	exchangeOrderID := ""
	for _, fill := range fills {
		if fill.ClientOrderID == record.ClientOrderID ||
			(record.ExchangeCloid != "" && strings.EqualFold(strings.TrimSpace(fill.ClientOrderID), record.ExchangeCloid)) {
			if fill.ExchangeOrderID == "" {
				continue
			}
			if exchangeOrderID != "" && exchangeOrderID != fill.ExchangeOrderID {
				return current, nil
			}
			exchangeOrderID = fill.ExchangeOrderID
		}
	}
	if exchangeOrderID != "" {
		return s.resolveUnknownFound(ctx, record, current, exchangeOrderID)
	}
	window := s.unknownLookupWindow()
	if record.SubmittedAt <= 0 ||
		s.now().Sub(time.UnixMilli(record.SubmittedAt)) < window {
		return current, nil
	}
	expected := current.Version
	if err := current.ReturnToPending(); err != nil {
		return orderdomain.Order{}, err
	}
	applyAggregate(&record, current)
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return orderdomain.Order{}, err
	}
	return current, nil
}

// freshReference 取交易所新鲜报价并刷新订单的参考价；取不到或已过期都返回可重试错误。
func (s *Service) freshReference(
	ctx context.Context,
	record store.OrderRecord,
	spec orderdomain.OrderSpec,
	maxAge time.Duration,
) (orderdomain.OrderSpec, error) {
	adapter, err := s.Adapters.Adapter(record.TradingAccountID)
	if err != nil {
		return spec, accountExecutionError(record.TradingAccountID, "adapter", err)
	}
	quote, err := adapter.GetQuote(ctx, exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol))
	if err != nil {
		return spec, accountExecutionError(record.TradingAccountID, "quote", err)
	}
	if !execution.QuoteWithinAge(quote, s.now(), maxAge) {
		return spec, accountExecutionError(record.TradingAccountID, "quote", orderdomain.ErrReferencePriceStale)
	}
	price, err := execution.ExecutableQuotePrice(spec.Side, quote)
	if err != nil {
		return spec, accountExecutionError(record.TradingAccountID, "quote", err)
	}
	spec.ReferencePrice, spec.ReferencePriceAt = price, quote.SourceTime
	return spec, nil
}

func (s *Service) resolveUnknownFound(
	ctx context.Context,
	record store.OrderRecord,
	current orderdomain.Order,
	exchangeOrderID string,
) (orderdomain.Order, error) {
	expected := current.Version
	if err := current.Acknowledge(exchangeOrderID); err != nil {
		return orderdomain.Order{}, err
	}
	applyAggregate(&record, current)
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return orderdomain.Order{}, err
	}
	return current, nil
}

// submitSend 是已经落为 SUBMITTING、等待发往交易所的订单。
type submitSend struct {
	record     store.OrderRecord
	aggregate  orderdomain.Order
	adapter    execution.ExecutionAdapter
	validation Validation
	// closeReadiness 表示回执带成交、账户需要关闭准入。批量发送时由批次在全部发出后统一关闭，
	// 否则先回来的回执会挡住同批后面还没发出的单。
	closeReadiness bool
}

// submit 是串行提交：准备、发送、记录都在调用方持有的锁里完成。
func (s *Service) submit(
	ctx context.Context,
	record store.OrderRecord,
) (orderdomain.Order, bool, error) {
	send, result, err := s.prepareSubmit(ctx, record)
	if send == nil {
		return result, false, err
	}
	return s.deliverSubmit(ctx, send, nil)
}

// prepareSubmit 完成提交前的全部检查并把订单落为 SUBMITTING。返回空的 send 表示本地已经处理完
// （拒单、暂缓或出错），result 和 err 就是结果。调用方要持有账户锁。
func (s *Service) prepareSubmit(
	ctx context.Context,
	record store.OrderRecord,
) (*submitSend, orderdomain.Order, error) {
	aggregate, err := domainOrder(record)
	if err != nil {
		return nil, orderdomain.Order{}, err
	}
	aggregate.Spec, err = s.refreshReducePositionOnly(ctx, aggregate.Spec)
	if err != nil {
		if permanentValidationError(err) {
			rejected, rejectErr := s.rejectPending(ctx, record, aggregate, err)
			return nil, rejected, rejectErr
		}
		return nil, orderdomain.Order{}, err
	}
	// 本地已受理、还没发到交易所的开仓单，在这里挡下。
	if riskGuarded(exchange.MarketType(record.MarketType), aggregate.Spec) {
		restricted, err := s.Store.HasRiskRestriction(ctx, record.SpaceID, record.LogicalAccountID)
		if err != nil {
			return nil, orderdomain.Order{}, err
		}
		if restricted {
			rejected, rejectErr := s.rejectPending(ctx, record, aggregate, ErrRiskRestricted)
			return nil, rejected, rejectErr
		}
	}
	validator := s.Validator
	retryRepriced := false
	originalReference, originalReferenceAt := aggregate.Spec.ReferencePrice, aggregate.Spec.ReferencePriceAt
	if record.SubmittedAt > 0 {
		if aggregate.Spec.Type == exchange.OrderTypeMarket {
			// 确认不存在后的重试：订单身份（参考价、数量）保持不变，但限额与资金预留都按报价折算，旧报价可能已大幅偏离。
			// 取新鲜报价（取不到就不提交，保持待重试），校验与预留按新旧报价中较高者保守计算；
			// 持久化的参考价仍是原值，只有预留金额按需增大。
			fresh, freshErr := s.freshReference(ctx, record, aggregate.Spec, validator.MaxReferenceAge)
			if freshErr != nil {
				return nil, aggregate, freshErr
			}
			if fresh.ReferencePrice.Cmp(originalReference) < 0 {
				fresh.ReferencePrice = originalReference
			}
			aggregate.Spec = fresh
			retryRepriced = true
			// 校验时间取报价返回之后：报价请求期间产生的时间戳不能比冻结的校验时间更新。
			now := s.now()
			validator.Now = func() time.Time { return now }
		} else {
			// 限价单的名义金额来自限价而非报价：沿用已校验的报价，避免未知查询窗口让每次受控重试都变成过期报价。
			now := s.now()
			validator.Now = func() time.Time { return now }
			validator.MaxReferenceAge = now.Sub(aggregate.Spec.ReferencePriceAt) + time.Second
		}
	}
	validation, err := validator.validate(ctx, record.SpaceID, aggregate.Spec, true)
	if retryRepriced {
		aggregate.Spec.ReferencePrice, aggregate.Spec.ReferencePriceAt = originalReference, originalReferenceAt
	}
	refreshedReference := false
	if errors.Is(err, orderdomain.ErrReferencePriceStale) && record.SubmittedAt == 0 &&
		aggregate.Spec.Owner.Type == orderdomain.OwnerOperator {
		adapter, adapterErr := s.Adapters.Adapter(record.TradingAccountID)
		if adapterErr != nil {
			return nil, aggregate, accountExecutionError(record.TradingAccountID, "adapter", adapterErr)
		}
		quote, quoteErr := adapter.GetQuote(ctx, exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol))
		if quoteErr != nil {
			return nil, aggregate, accountExecutionError(record.TradingAccountID, "quote", quoteErr)
		}
		if !execution.QuoteWithinAge(quote, s.now(), validator.MaxReferenceAge) {
			return nil, aggregate, accountExecutionError(record.TradingAccountID, "quote", orderdomain.ErrReferencePriceStale)
		}
		price, priceErr := execution.ExecutableQuotePrice(aggregate.Spec.Side, quote)
		if priceErr != nil {
			return nil, aggregate, accountExecutionError(record.TradingAccountID, "quote", priceErr)
		}
		aggregate.Spec.ReferencePrice, aggregate.Spec.ReferencePriceAt = price, quote.SourceTime
		validation, err = validator.validate(ctx, record.SpaceID, aggregate.Spec, true)
		refreshedReference = err == nil
	}
	if err != nil {
		if permanentValidationError(err) {
			rejected, rejectErr := s.rejectPending(ctx, record, aggregate, err)
			return nil, rejected, rejectErr
		}
		return nil, orderdomain.Order{}, err
	}
	marginAdjustment, err := s.paperMarginAdjustment(ctx, validation)
	if err != nil {
		return nil, aggregate, err
	}
	adapter, err := s.Adapters.Adapter(record.TradingAccountID)
	if err != nil {
		return nil, orderdomain.Order{}, accountExecutionError(record.TradingAccountID, "adapter", err)
	}
	// 下单准备和保证金估值可能有账户级 I/O，之后再确认一次目标授权，过期的目标留在本地 PENDING。
	// 批量提交时这次检查在准备阶段内复用，准备期间目标若变化，由发送前整批重新检查拦住，
	// 已落 SUBMITTING 的单会退回 PENDING，不会发出。
	if err := s.authorizeTargetSubmit(ctx, record); err != nil {
		return nil, aggregate, err
	}
	if err := ctx.Err(); err != nil {
		return nil, aggregate, err
	}
	if s.SymbolConfig != nil && validation.Account.ExecutionMode == string(exchange.ExecutionModeLive) &&
		exchange.RuleFor(validation.Instrument.MarketType).Leverage && !aggregate.Spec.ReducePositionOnly {
		if err := s.SymbolConfig.EnsureSymbolConfig(ctx, record.TradingAccountID, exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol), validation.Leverage); err != nil {
			if !exchange.IsKind(err, exchange.ErrorRejected) {
				return nil, aggregate, err
			}
			// 交易所明确拒绝：写入提交时间，拒单规则才会把它计入。
			record.SubmittedAt = s.now().UnixMilli()
			rejected, rejectErr := s.rejectPending(ctx, record, aggregate, err)
			return nil, rejected, rejectErr
		}
	}
	expected := aggregate.Version
	if err = aggregate.BeginSubmit(); err != nil {
		return nil, orderdomain.Order{}, err
	}
	releaseReservationForReduction := !record.ReduceOnly &&
		aggregate.Spec.ReducePositionOnly
	record.ReduceOnly = aggregate.Spec.ReducePositionOnly
	oldReservedAsset, oldRemaining := record.ReservedAsset, record.RemainingReservedQuantity
	policy := execution.ResolveOrderPolicy(adapter, validation.Account)
	if refreshedReference && policy.UsesPaperBalance() && aggregate.Spec.Type == exchange.OrderTypeMarket {
		var previousExec *shared.Decimal
		if record.PaperExecutionPrice != nil {
			parsed, parseErr := shared.ParseDecimal(*record.PaperExecutionPrice)
			if parseErr != nil {
				return nil, aggregate, parseErr
			}
			previousExec = &parsed
		}
		oldRef, parseErr := shared.ParseDecimal(record.ReferencePrice)
		if parseErr != nil || oldRef.Cmp(shared.Zero()) <= 0 {
			return nil, aggregate, store.ErrInvalidRecord
		}
		price, reservedQty, repriceErr := policy.RepriceMarketOrder(execution.RepriceRequest{
			Account:                validation.Account,
			Instrument:             validation.Instrument,
			Side:                   aggregate.Spec.Side,
			Quantity:               aggregate.Spec.Quantity,
			NewReferencePrice:      aggregate.Spec.ReferencePrice,
			OldReferencePrice:      oldRef,
			PreviousExecutionPrice: previousExec,
			ReduceOnly:             aggregate.Spec.ReducePositionOnly,
			Leverage:               validation.Leverage,
			DefaultFeeBuffer:       validator.FeeBufferRate,
		})
		if repriceErr != nil {
			return nil, aggregate, repriceErr
		}
		raw := price.String()
		record.PaperExecutionPrice = &raw
		if !reservedQty.IsZero() || exchange.RuleFor(validation.Instrument.MarketType).UsesMargin || aggregate.Spec.Side == exchange.SideBuy {
			validation.ReservedQuantity = reservedQty
		}
	}
	if releaseReservationForReduction || refreshedReference || retryRepriced {
		record.ReservedAsset = validation.ReservedAsset
		record.ReservedQuantity = validation.ReservedQuantity.String()
		record.RemainingReservedQuantity = validation.ReservedQuantity.String()
	}
	applyAggregate(&record, aggregate)
	record.SubmittedAt = s.now().UnixMilli()
	if err = s.Store.Transaction(ctx, func(tx *store.Tx) error {
		if policy.UsesPaperBalance() {
			required, err := shared.ParseDecimal(record.RemainingReservedQuantity)
			if err != nil {
				return err
			}
			if !required.IsZero() {
				if err := checkPaperFunds(tx, validation, marginAdjustment, required, oldReservedAsset, oldRemaining, s.now()); err != nil {
					return err
				}
			}
		} else if refreshedReference || retryRepriced {
			market := validation.Instrument.MarketType
			unreflected, err := tx.GetUnreflectedReservation(
				record.SpaceID, record.TradingAccountID, validation.ReservedAsset,
				validation.Account.MarketsSharingFunds(market),
				validation.Account.SnapshotSourceTime,
			)
			if err != nil {
				return err
			}
			if oldReservedAsset == validation.ReservedAsset {
				previous, parseErr := shared.ParseDecimal(oldRemaining)
				if parseErr != nil {
					return parseErr
				}
				unreflected = unreflected.Sub(previous)
			}
			available := availableFunds(validation.Account, market, validation.ReservedAsset)
			if available.Cmp(unreflected.Add(validation.ReservedQuantity)) < 0 {
				return ErrInsufficientFunds
			}
		}
		if refreshedReference {
			record.ReferencePrice = aggregate.Spec.ReferencePrice.String()
			record.ReferencePriceAt = shared.UnixMilli(aggregate.Spec.ReferencePriceAt)
			if err := tx.UpdatePendingOrderReference(record, expected); err != nil {
				return err
			}
		}
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return nil, orderdomain.Order{}, err
	}
	return &submitSend{record: record, aggregate: aggregate, adapter: adapter, validation: validation}, orderdomain.Order{}, nil
}

// deliverSubmit 把已经落为 SUBMITTING 的订单发往交易所并记录结果。发送前再确认一次目标授权，
// 失败就退回待提交、不发请求。lockAccount 不为空时只在记录结果时持有账户锁，用于批量并发发送。
func (s *Service) deliverSubmit(
	ctx context.Context,
	send *submitSend,
	lockAccount func(context.Context) (func(), error),
) (orderdomain.Order, bool, error) {
	record, aggregate, adapter, validation := send.record, send.aggregate, send.adapter, send.validation
	var expected uint64
	var err error
	if authorizationErr := s.authorizeTargetSubmit(ctx, record); authorizationErr != nil {
		pending, abortErr := s.abortUnsentSubmit(ctx, record, aggregate)
		if abortErr != nil {
			return orderdomain.Order{}, false, errors.Join(authorizationErr, abortErr)
		}
		return pending, false, authorizationErr
	}

	exchangeSymbol := validation.Instrument.ExchangeSymbol
	if exchangeSymbol == "" {
		exchangeSymbol = aggregate.Spec.InstrumentID
	}
	if err := ctx.Err(); err != nil {
		pending, abortErr := s.abortUnsentSubmit(ctx, record, aggregate)
		if abortErr != nil {
			return orderdomain.Order{}, false, errors.Join(err, abortErr)
		}
		return pending, false, err
	}
	response, callErr := adapter.PlaceOrder(ctx, exchange.OrderRequest{
		Market:         validation.Instrument.MarketType,
		ClientOrderID:  aggregate.Spec.ClientOrderID,
		ExchangeSymbol: exchangeSymbol, OrderType: aggregate.Spec.Type,
		FillPolicy: aggregate.Spec.FillPolicy, Side: aggregate.Spec.Side,
		PositionSide: aggregate.Spec.PositionSide, Quantity: aggregate.Spec.Quantity,
		LimitPrice: aggregate.Spec.LimitPrice, ReferencePrice: aggregate.Spec.ReferencePrice,
		ReduceOnly: aggregate.Spec.ReducePositionOnly,
	})

	// Once the adapter was called, record its outcome even if it used the
	// caller's entire budget. This context cannot authorize another POST.
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer persistCancel()
	if lockAccount != nil {
		unlock, lockErr := lockAccount(persistCtx)
		if lockErr != nil {
			return orderdomain.Order{}, false, &AccountExecutionError{TradingAccountID: record.TradingAccountID, Operation: "submit_record_lock", Err: lockErr}
		}
		defer unlock()
	}
	latest, getErr := s.Store.GetOrder(persistCtx, record.SpaceID, record.OrderID)
	if getErr != nil {
		return orderdomain.Order{}, false, getErr
	}
	current, getErr := domainOrder(latest)
	if getErr != nil {
		return orderdomain.Order{}, false, getErr
	}
	if callErr == nil && current.ExchangeOrderID != "" && response.ExchangeOrderID != "" && current.ExchangeOrderID != response.ExchangeOrderID {
		return orderdomain.Order{}, false, accountExecutionError(record.TradingAccountID, "place",
			fmt.Errorf("%w: conflicting Exchange order ID", orderdomain.ErrInvalidTransition))
	}
	// Private execution facts can win the race with a late HTTP error.
	if current.State.Terminal() || (callErr != nil && (current.State == orderdomain.Open || current.State == orderdomain.PartiallyFilled ||
		current.State == orderdomain.Canceling || current.State == orderdomain.CancelUnknown)) {
		return current, false, nil
	}
	if callErr != nil && exchange.NotAccepted(callErr) && current.State == orderdomain.Submitting {
		// 限流、封禁或本地拦截：交易所确定没有受理，回到待提交，不算拒单，也不用查询。
		pending, abortErr := s.abortUnsentSubmit(persistCtx, latest, current)
		if abortErr != nil {
			return orderdomain.Order{}, false, errors.Join(callErr, abortErr)
		}
		observeOrder(record.TradingAccountID, telemetry.OrderNotAccepted)
		return pending, false, accountExecutionError(record.TradingAccountID, "place", callErr)
	}
	expected = current.Version
	switch {
	case callErr == nil:
		err = current.Acknowledge(response.ExchangeOrderID)
	case uncertainExchangeError(callErr):
		err = current.MarkSubmitUnknown()
	default:
		err = current.Reject()
		latest.RejectCode = string(rejectCodeForError(callErr))
		latest.RejectReason = exchange.RejectMessage(callErr)
	}
	if err != nil {
		return orderdomain.Order{}, false, err
	}
	applyAggregate(&latest, current)
	if callErr == nil {
		// 回执只用于认领，不写交易所更新时间：OKX 回执没有交易所时间，适配器填的是本地收到时间，
		// 会晚于随后订单事件的 uTime，同步按“记录时间更新就丢弃”防回退时会把 IOC 撤销当旧事件丢掉。
		latest.ExchangeOrderID = response.ExchangeOrderID
	}
	if current.State == orderdomain.Rejected {
		latest.RemainingReservedQuantity = "0"
		latest.FinishedAt = s.now().UnixMilli()
	}
	if err = s.Store.Transaction(persistCtx, func(tx *store.Tx) error {
		if err := tx.UpdateOrder(latest, expected); err != nil {
			return err
		}
		// 下单回执（币安 RESULT）里的累计成交量写入观察成交量：整条成交事件丢失时也能发现缺口。
		// 实盘有成交就先关闭准入，成交明细补齐、余额覆盖后由同步恢复。
		if callErr == nil && response.FilledQuantity.Cmp(shared.Zero()) > 0 {
			if err := tx.RaiseObservedFilledQuantity(latest.SpaceID, latest.OrderID, response.FilledQuantity); err != nil {
				return err
			}
			if validation.Account.ExecutionMode == string(exchange.ExecutionModeLive) {
				// 水位只用交易所时间：本地时间比成交晚一个往返，现货余额的更新时间永远追不上。
				// 回执没有时间时只关闭准入，成交缺口会挡住恢复，成交入账时再按成交时间抬水位。
				if at := response.UpdatedAt.UnixMilli(); at > 0 {
					if err := tx.RaiseBalancePending(latest.SpaceID, latest.TradingAccountID, exchange.WalletFor(exchange.Exchange(validation.Account.Exchange), exchange.AccountMode(validation.Account.AccountMode), exchange.MarketType(latest.MarketType)), at); err != nil {
						return err
					}
				}
				if lockAccount != nil {
					send.closeReadiness = true
					return nil
				}
				return tx.UpdateTradingAccountReadiness(latest.SpaceID, latest.TradingAccountID, false, s.now().UnixMilli(), fillapply.AwaitingBalanceReason)
			}
		}
		return nil
	}); err != nil {
		return orderdomain.Order{}, false, err
	}
	switch {
	case callErr == nil:
		observeOrder(record.TradingAccountID, telemetry.OrderSubmitted)
		telemetry.OrderNotional.WithLabelValues(record.TradingAccountID, validation.Instrument.QuoteAsset).
			Add(aggregate.Spec.Quantity.Mul(aggregate.Spec.ReferencePrice).Float64())
	case current.State == orderdomain.SubmitUnknown:
		observeOrder(record.TradingAccountID, telemetry.OrderUnknown)
		telemetry.NoteUnknownResult(record.TradingAccountID, s.now())
	case current.State == orderdomain.Rejected:
		observeOrder(record.TradingAccountID, telemetry.OrderRejected)
	}
	return current, callErr == nil &&
		response.Status != "" &&
		response.Status != exchange.OrderStatusOpen, accountExecutionError(record.TradingAccountID, "place", callErr)
}

func (s *Service) abortUnsentSubmit(
	ctx context.Context,
	record store.OrderRecord,
	current orderdomain.Order,
) (orderdomain.Order, error) {
	// This local transition must survive cancellation after SUBMITTING commits.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	expected := current.Version
	if err := current.AbortSubmit(); err != nil {
		return orderdomain.Order{}, err
	}
	applyAggregate(&record, current)
	record.SubmittedAt = 0
	if err := s.Store.Transaction(cleanupCtx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return orderdomain.Order{}, err
	}
	return current, nil
}

func observeOrder(tradingAccountID, result string) {
	telemetry.Orders.WithLabelValues(tradingAccountID, result).Inc()
}

// uncertainExchangeError 报告请求结果是否未知：超时、连接中断、408、503 未知。
// 限流和本地拦截是确定未受理，不在这里。
func uncertainExchangeError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		exchange.IsKind(err, exchange.ErrorTransportUnknown)
}

func (s *Service) rejectPending(
	ctx context.Context,
	record store.OrderRecord,
	current orderdomain.Order,
	cause error,
) (orderdomain.Order, error) {
	expected := current.Version
	if err := current.Reject(); err != nil {
		return orderdomain.Order{}, err
	}
	applyAggregate(&record, current)
	record.RejectCode = string(rejectCodeForError(cause))
	record.RejectReason = exchange.RejectMessage(cause)
	record.RemainingReservedQuantity = "0"
	record.FinishedAt = s.now().UnixMilli()
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateOrder(record, expected)
	}); err != nil {
		return orderdomain.Order{}, err
	}
	return current, cause
}

// IsPermanentValidationError 报告错误是否为重试也不会通过的下单校验失败。
func IsPermanentValidationError(err error) bool {
	return permanentValidationError(err)
}

func permanentValidationError(err error) bool {
	if errors.Is(err, orderdomain.ErrReferencePriceStale) {
		return false
	}
	for _, target := range []error{
		orderdomain.ErrInvalidSpec,
		ErrAccountOwnership,
		ErrInstrumentDisabled,
		ErrQuantityRule,
		ErrNotionalLimit,
		ErrInsufficientFunds,
		ErrLeverageLimit,
		ErrReduceOnly,
		ErrCrossZero,
		ErrPriceLimit,
		ErrRiskRestricted,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func rejectCodeForError(err error) orderdomain.RejectCode {
	switch {
	case err == nil:
		return orderdomain.RejectCodeNone
	case errors.Is(err, execution.ErrOutOfSession):
		return orderdomain.RejectCodeOutOfSession
	case errors.Is(err, ErrInsufficientFunds):
		return orderdomain.RejectCodeInsufficientFunds
	case errors.Is(err, ErrReduceOnly):
		return orderdomain.RejectCodeReduceOnly
	case errors.Is(err, ErrQuantityRule):
		return orderdomain.RejectCodeQuantityRule
	case errors.Is(err, ErrNotionalLimit):
		return orderdomain.RejectCodeNotionalLimit
	case errors.Is(err, ErrLeverageLimit):
		return orderdomain.RejectCodeLeverageLimit
	case errors.Is(err, ErrInstrumentDisabled), errors.Is(err, ErrInstrumentHalted):
		return orderdomain.RejectCodeInstrumentDisabled
	case errors.Is(err, ErrPriceLimit):
		return orderdomain.RejectCodePriceLimit
	case errors.Is(err, orderdomain.ErrInvalidSpec):
		return orderdomain.RejectCodeInvalidSpec
	case errors.Is(err, ErrCrossZero):
		return orderdomain.RejectCodeCrossZero
	case errors.Is(err, ErrAccountOwnership):
		return orderdomain.RejectCodeAccountOwnership
	case errors.Is(err, ErrRiskRestricted):
		return orderdomain.RejectCodeRiskRestricted
	default:
		return orderdomain.RejectCodeExchangeRejected
	}
}

func orderRecord(validation Validation, value orderdomain.Order) store.OrderRecord {
	instrumentID := validation.Instrument.InstrumentID
	exchangeSymbol := validation.Instrument.ExchangeSymbol
	if exchangeSymbol == "" {
		exchangeSymbol = value.Spec.InstrumentID
	}
	var limitPrice *string
	if value.Spec.LimitPrice != nil {
		raw := value.Spec.LimitPrice.String()
		limitPrice = &raw
	}
	var paperExecutionPrice *string
	if validation.ExecutionPrice != nil {
		raw := validation.ExecutionPrice.String()
		paperExecutionPrice = &raw
	}
	exchangeCloid := value.ExchangeCloid
	if exchangeCloid == "" && exchange.Exchange(validation.Account.Exchange) == exchange.ExchangeHyperliquid {
		exchangeCloid = exchange.DeriveCloid(value.Spec.ClientOrderID)
	}
	record := store.OrderRecord{
		SpaceID: validation.Account.SpaceID, OrderID: string(value.ID),
		TradingAccountID: value.Spec.TradingAccountID,
		ClientOrderID:    value.Spec.ClientOrderID,
		ExchangeCloid:    exchangeCloid,
		Exchange:         string(validation.Account.Exchange),
		MarketType:       string(validation.Instrument.MarketType),
		InstrumentID:     instrumentID,
		ExchangeSymbol:   exchangeSymbol,
		OrderType:        string(value.Spec.Type), TimeInForce: string(value.Spec.FillPolicy),
		Side: string(value.Spec.Side), PositionSide: string(value.Spec.PositionSide),
		Quantity: value.Spec.Quantity.String(), LimitPrice: limitPrice,
		ReferencePrice:   value.Spec.ReferencePrice.String(),
		ReferencePriceAt: shared.UnixMilli(value.Spec.ReferencePriceAt),
		ReduceOnly:       value.Spec.ReducePositionOnly,
		OwnerType:        string(value.Spec.Owner.Type), OwnerID: value.Spec.Owner.OwnerID,
		LogicalAccountID: value.Spec.Owner.LogicalAccountID,
		InstanceID:       ownerInstanceID(value.Spec.Owner),
		PositionBefore:   value.Spec.PositionBefore,
		State:            string(value.State), Attempt: value.Spec.Attempt, FilledQuantity: "0", AveragePrice: "0",
		ReservedAsset:             validation.ReservedAsset,
		ReservedQuantity:          validation.ReservedQuantity.String(),
		RemainingReservedQuantity: validation.ReservedQuantity.String(),
		PaperExecutionPrice:       paperExecutionPrice,
		FirstMatchPending:         validation.FirstMatchPending,
		Version:                   value.Version,
	}
	return record
}

func domainOrder(record store.OrderRecord) (orderdomain.Order, error) {
	quantity, err := shared.ParseDecimal(record.Quantity)
	if err != nil {
		return orderdomain.Order{}, err
	}
	referencePrice, err := shared.ParseDecimal(record.ReferencePrice)
	if err != nil {
		return orderdomain.Order{}, err
	}
	filled, err := shared.ParseDecimal(record.FilledQuantity)
	if err != nil {
		return orderdomain.Order{}, err
	}
	average, err := shared.ParseDecimal(record.AveragePrice)
	if err != nil {
		return orderdomain.Order{}, err
	}
	var limitPrice *shared.Decimal
	if record.LimitPrice != nil {
		value, parseErr := shared.ParseDecimal(*record.LimitPrice)
		if parseErr != nil {
			return orderdomain.Order{}, parseErr
		}
		limitPrice = &value
	}
	instrumentID := record.InstrumentID
	if instrumentID == "" {
		instrumentID = record.ExchangeSymbol
	}
	return orderdomain.Order{
		ID: shared.OrderID(record.OrderID),
		Spec: orderdomain.OrderSpec{
			ClientOrderSpec: orderdomain.ClientOrderSpec{
				TradingAccountID: record.TradingAccountID,
				ClientOrderID:    record.ClientOrderID,
				InstrumentID:     instrumentID,
				Type:             exchange.OrderType(record.OrderType),
				FillPolicy:       exchange.FillPolicy(record.TimeInForce),
				Side:             exchange.Side(record.Side),
				PositionSide:     exchange.PositionSide(record.PositionSide),
				Quantity:         quantity,
				LimitPrice:       limitPrice,
			},
			ReferencePrice:     referencePrice,
			ReferencePriceAt:   shared.UnixMilliTime(record.ReferencePriceAt),
			ReducePositionOnly: record.ReduceOnly,
			Owner: orderdomain.OrderOwner{
				Type: orderdomain.OwnerType(record.OwnerType), OwnerID: record.OwnerID,
				LogicalAccountID: record.LogicalAccountID,
				InstanceID:       optionalString(record.InstanceID),
			},
			PositionBefore: record.PositionBefore,
			Attempt:        record.Attempt,
		},
		ExchangeOrderID: record.ExchangeOrderID,
		ExchangeCloid:   record.ExchangeCloid,
		FilledQuantity:  filled, AverageFillPrice: average,
		AppliedFills: make(map[shared.FillID]shared.Decimal),
		State:        orderdomain.State(record.State), Version: record.Version,
	}, nil
}

func applyAggregate(record *store.OrderRecord, aggregate orderdomain.Order) {
	record.ExchangeOrderID = aggregate.ExchangeOrderID
	if aggregate.ExchangeCloid != "" {
		record.ExchangeCloid = aggregate.ExchangeCloid
	}
	record.State = string(aggregate.State)
	record.FilledQuantity = aggregate.FilledQuantity.String()
	record.AveragePrice = aggregate.AverageFillPrice.String()
	record.Version = aggregate.Version
}

func sameSpec(record store.OrderRecord, spec orderdomain.OrderSpec) bool {
	stored, err := domainOrder(record)
	if err != nil {
		return false
	}
	instrumentMatches := stored.Spec.InstrumentID == spec.InstrumentID ||
		record.InstrumentID == spec.InstrumentID
	return stored.Spec.TradingAccountID == spec.TradingAccountID &&
		stored.Spec.ClientOrderID == spec.ClientOrderID &&
		instrumentMatches &&
		stored.Spec.Type == spec.Type &&
		stored.Spec.FillPolicy == spec.FillPolicy &&
		stored.Spec.Side == spec.Side &&
		stored.Spec.PositionSide == spec.PositionSide &&
		stored.Spec.Quantity.Cmp(spec.Quantity) == 0 &&
		equalOptionalDecimal(stored.Spec.LimitPrice, spec.LimitPrice) &&
		stored.Spec.Owner.Type == spec.Owner.Type &&
		stored.Spec.Owner.OwnerID == spec.Owner.OwnerID &&
		stored.Spec.Owner.LogicalAccountID == spec.Owner.LogicalAccountID &&
		equalOptionalString(stored.Spec.Owner.InstanceID, spec.Owner.InstanceID)
}

func equalOptionalDecimal(left, right *shared.Decimal) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Cmp(*right) == 0
}

func ownerInstanceID(owner orderdomain.OrderOwner) string {
	if owner.InstanceID == nil {
		return ""
	}
	return *owner.InstanceID
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func equalOptionalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func (s *Service) orderID() string {
	if s.NewOrderID != nil {
		return s.NewOrderID()
	}
	return gonanoid.Must(21)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) String() string {
	return "trade order service"
}
