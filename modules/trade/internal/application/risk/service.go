package risk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	"github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/rs/xid"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	// flattenActionPrefix 与触发记录 ID 组成清仓动作号：重试和重启都用同一个号，不会清两次。
	flattenActionPrefix = "risk-"
	// flattenRetryAfter 是清仓没做完（部分完成或失败）后再试的间隔。
	flattenRetryAfter = time.Hour
)

// Flatten 发起或续做风控清仓。组合正在做别的清仓、或触发记录刚被解除时返回 nil，下一轮再看。
type Flatten func(ctx context.Context, spaceID, actionID, logicalAccountID, eventID, reason string) error

// CancelOpenings 撤掉组合里开仓方向的人工单和系统单；组合正忙时返回 nil，下一轮再撤。
type CancelOpenings func(ctx context.Context, spaceID, logicalAccountID string) error

// Service 每分钟跑一轮亏损风控：结束过期的只告警记录、判断规则并触发、撤开仓挂单、续做清仓。
type Service struct {
	Store *store.Store
	// Exchanges 用来判断股票场所的交易时段与能否下单。
	Exchanges      execution.ExchangeCatalog
	Flatten        Flatten
	CancelOpenings CancelOpenings
	// Wake 唤醒目标执行器撤掉暂停组合的策略挂单。
	Wake func(spaceID, logicalAccountID string)
	Now  func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Run 跑一轮。单个组合出错不影响其他组合。
func (s *Service) Run(ctx context.Context) error {
	if s == nil || s.Store == nil {
		return errors.New("亏损风控服务未配置")
	}
	logicals, err := s.Store.ListAllLogicalAccounts(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, logical := range logicals {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := s.runAccount(ctx, logical); err != nil {
			errs = append(errs, fmt.Errorf("组合 %s：%w", logical.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) runAccount(ctx context.Context, logical store.LogicalAccountRecord) error {
	now := s.now()
	active, err := s.activeEvents(ctx, logical)
	if err != nil {
		return err
	}
	active, rollErr := s.rollDay(ctx, logical, active, now)
	triggered, judgeErr := s.judge(ctx, logical, active, now)
	return errors.Join(rollErr, judgeErr, s.enforce(ctx, logical, append(active, triggered...), now))
}

func (s *Service) activeEvents(ctx context.Context, logical store.LogicalAccountRecord) ([]store.RiskEventRecord, error) {
	return s.Store.ListRiskEvents(ctx, store.RiskEventQuery{SpaceID: logical.SpaceID, LogicalAccountID: logical.LogicalAccountID, ActiveOnly: true})
}

// rollDay 结束前一天留下的当日规则只告警记录，让第二天能重新告警。返回仍未解除的记录。
func (s *Service) rollDay(ctx context.Context, logical store.LogicalAccountRecord, active []store.RiskEventRecord, now time.Time) ([]store.RiskEventRecord, error) {
	location, err := dayLocation(logical.SpaceID)
	if err != nil {
		return active, err
	}
	dayStart := DayStart(now, location)
	var ids []string
	remaining := make([]store.RiskEventRecord, 0, len(active))
	for _, event := range active {
		if event.Action == string(risksettings.ActionAlert) && risksettings.Rule(event.Rule) != risksettings.RuleDrawdown &&
			event.TriggeredAt < dayStart {
			ids = append(ids, event.EventID)
			continue
		}
		remaining = append(remaining, event)
	}
	if len(ids) == 0 {
		return active, nil
	}
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		_, err := tx.ReleaseRiskEvents(logical.SpaceID, logical.LogicalAccountID, ids, store.RiskReleaseDayRoll, "跨日自动结束", now.UnixMilli())
		return err
	}); err != nil {
		return active, err
	}
	return remaining, nil
}

// accountSettings 是一个组合的生效设置，以及它来自的两份原文（触发事务里用来确认设置没改过）。
type accountSettings struct {
	defaults, overrides string
	effective           []risksettings.Effective
}

type settingsReader func(logicalAccountID string) (store.RiskSettingsRecord, bool, error)

// errSettingsUnreadable 表示库里的风控设置内容读不出来（区别于读库出错），要上报让人改。
var errSettingsUnreadable = errors.New("风控设置读不出来")

func readSettings(read settingsReader, logicalAccountID string) (accountSettings, error) {
	defaultsRow, _, err := read("")
	if err != nil {
		return accountSettings{}, err
	}
	overrideRow, _, err := read(logicalAccountID)
	if err != nil {
		return accountSettings{}, err
	}
	defaults, err := risksettings.Parse(defaultsRow.RulesJSON)
	if err != nil {
		return accountSettings{}, fmt.Errorf("%w（空间默认）：%w", errSettingsUnreadable, err)
	}
	overrides, err := risksettings.Parse(overrideRow.RulesJSON)
	if err != nil {
		return accountSettings{}, fmt.Errorf("%w（组合覆盖）：%w", errSettingsUnreadable, err)
	}
	return accountSettings{
		defaults: defaultsRow.RulesJSON, overrides: overrideRow.RulesJSON,
		effective: risksettings.Merge(defaults, overrides),
	}, nil
}

func (s *Service) effectiveSettings(ctx context.Context, logical store.LogicalAccountRecord) (accountSettings, error) {
	return readSettings(func(id string) (store.RiskSettingsRecord, bool, error) {
		return s.Store.GetRiskSettings(ctx, logical.SpaceID, id)
	}, logical.LogicalAccountID)
}

// enabledAccounts 返回组合启用成员的交易账户。
func (s *Service) enabledAccounts(ctx context.Context, logical store.LogicalAccountRecord) ([]store.TradingAccountRecord, error) {
	members, err := s.Store.ListLogicalAccountMembers(ctx, logical.SpaceID, logical.LogicalAccountID, false)
	if err != nil || len(members) == 0 {
		return nil, err
	}
	ids := make([]string, 0, len(members))
	for _, member := range members {
		ids = append(ids, member.TradingAccountID)
	}
	byID, err := s.Store.BatchGetTradingAccountsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	accounts := make([]store.TradingAccountRecord, 0, len(ids))
	for _, id := range ids {
		if account, ok := byID[id]; ok {
			accounts = append(accounts, account)
		}
	}
	return accounts, nil
}

// inSession 报告是否有启用成员在市场时段内（加密货币全天都在）。股票只在时段内判断：开盘前除权价已切换
// 而股数还没调整，会短暂低估权益。
func (s *Service) inSession(accounts []store.TradingAccountRecord, now time.Time) bool {
	return slices.ContainsFunc(accounts, func(account store.TradingAccountRecord) bool {
		return execution.InSession(s.Exchanges, account.Exchange, now)
	})
}

// basis 是一次判断依据的、用户可能同时改动的数据：触发事务里重读，变了就放弃本轮。
type basis struct {
	defaults, overrides string
	released            map[string]int64
	manualAt            int64
}

func (b basis) equal(other basis) bool {
	return b.defaults == other.defaults && b.overrides == other.overrides && b.manualAt == other.manualAt &&
		maps.Equal(b.released, other.released)
}

// errBasisChanged 表示计算之后设置、解除时刻或手工现金流有变化，这一轮放弃触发。
var errBasisChanged = errors.New("风控判断依据已变化")

// judge 判断开启而且没有未解除记录的规则，超限就触发；返回新写入的记录。
func (s *Service) judge(ctx context.Context, logical store.LogicalAccountRecord, active []store.RiskEventRecord, now time.Time) ([]store.RiskEventRecord, error) {
	settings, err := s.effectiveSettings(ctx, logical)
	if err != nil {
		return nil, err
	}
	pending := make([]risksettings.Effective, 0, len(settings.effective))
	for _, item := range risksettings.Enabled(settings.effective) {
		if !slices.ContainsFunc(active, func(event store.RiskEventRecord) bool { return event.Rule == string(item.Rule) }) {
			pending = append(pending, item)
		}
	}
	if len(pending) == 0 {
		return nil, nil
	}
	accounts, err := s.enabledAccounts(ctx, logical)
	if err != nil || len(accounts) == 0 || !s.inSession(accounts, now) {
		return nil, err
	}
	released, err := s.Store.LastRiskReleaseTimes(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		return nil, err
	}
	manualAt, err := s.Store.LatestManualCashflowAt(ctx, logical.SpaceID, logical.LogicalAccountID)
	if err != nil {
		return nil, err
	}
	rules := make([]risksettings.Rule, 0, len(pending))
	for _, item := range pending {
		rules = append(rules, item.Rule)
	}
	input, err := s.input(ctx, logical, rules, released, manualAt, now)
	if err != nil {
		return nil, err
	}
	evaluation := Evaluate(input)
	seen := basis{defaults: settings.defaults, overrides: settings.overrides, released: released, manualAt: manualAt}
	var triggered []store.RiskEventRecord
	var errs []error
	for _, item := range pending {
		readings, ok := evaluation.Readings(item.Rule)
		if !ok || !readings.Breached(item.Setting.Limit, now) {
			continue
		}
		event, inserted, err := s.trigger(ctx, logical, item, evaluation, *readings.Current, seen, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if inserted {
			triggered = append(triggered, event)
		}
	}
	return triggered, errors.Join(errs...)
}

// dayLocation 返回空间“当日”的时区：股票空间取市场时区（美股是纽约时间），其余取北京时间。
func dayLocation(spaceID string) (*time.Location, error) {
	name := "Asia/Shanghai"
	if market, err := barclock.MarketFor(spaceID); err == nil && market.Alignment == barclock.AlignmentSession {
		name = market.Timezone
	}
	return time.LoadLocation(name)
}

// input 读出计算要用的权益点和现金流：权益点从当日零点的起点读起，开了回撤时再往前读到回撤的起算时刻。
func (s *Service) input(ctx context.Context, logical store.LogicalAccountRecord, rules []risksettings.Rule,
	released map[string]int64, manualAt int64, now time.Time,
) (Input, error) {
	location, err := dayLocation(logical.SpaceID)
	if err != nil {
		return Input{}, err
	}
	in := Input{
		Now: now, Location: location, Rules: rules, ManualCashflowAt: manualAt,
		ReleasedAt: make(map[risksettings.Rule]int64, len(released)),
	}
	for rule, at := range released {
		in.ReleasedAt[risksettings.Rule(rule)] = at
	}
	dayStart := DayStart(now, location)
	// 零点前最后一个点和之后的点一次读出，不会重复。
	from := dayStart + 1
	anchor, found, err := s.Store.LatestEquityPointAtOrBefore(ctx, logical.SpaceID, logical.LogicalAccountID, dayStart)
	if err != nil {
		return Input{}, err
	}
	if found {
		from = anchor.BucketTime
	}
	if slices.Contains(rules, risksettings.RuleDrawdown) {
		from = min(from, drawdownSince(in.ReleasedAt, manualAt))
	}
	records, err := s.Store.ListLogicalAccountEquityPoints(ctx, logical.SpaceID, logical.LogicalAccountID, from, 0)
	if err != nil {
		return Input{}, err
	}
	in.Points = make([]Point, 0, len(records))
	for _, record := range records {
		equity, err := shared.ParseDecimal(record.Equity)
		if err != nil {
			return Input{}, fmt.Errorf("权益点 %d 的权益 %q 不是数字：%w", record.BucketTime, record.Equity, err)
		}
		in.Points = append(in.Points, Point{BucketTime: record.BucketTime, Equity: equity, Degraded: record.Degraded})
	}
	if len(in.Points) == 0 {
		return in, nil
	}
	cashflows, err := s.Store.ListCashflows(ctx, store.CashflowListQuery{
		SpaceID: logical.SpaceID, LogicalAccountIDs: []string{logical.LogicalAccountID},
		Status: store.CashflowStatusConfirmed, FromMS: in.Points[0].BucketTime,
	})
	if err != nil {
		return Input{}, err
	}
	in.Cashflows = make([]performance.CashflowSample, 0, len(cashflows))
	for _, cashflow := range cashflows {
		value, err := shared.ParseDecimal(cashflow.Value)
		if err != nil {
			return Input{}, fmt.Errorf("现金流 %s 的金额 %q 不是数字：%w", cashflow.CashflowID, cashflow.Value, err)
		}
		in.Cashflows = append(in.Cashflows, performance.CashflowSample{OccurredAt: cashflow.OccurredAt, Value: value})
	}
	return in, nil
}

// trigger 在一个事务里写触发记录并暂停策略组合。不拿组合锁：执行器整轮收敛都持有它，大跌时等锁会让暂停推迟几分钟；
// 每笔目标单提交前都会重查暂停状态，暂停立即生效。同一规则已有未解除记录、或判断依据变了时不写。
func (s *Service) trigger(ctx context.Context, logical store.LogicalAccountRecord, item risksettings.Effective,
	evaluation Evaluation, reading Reading, seen basis, now time.Time,
) (store.RiskEventRecord, bool, error) {
	action := item.Setting.Action
	// 当天才出现的估值降级可能让亏损是假的，不自动清仓。
	degraded := evaluation.Latest != nil && evaluation.Latest.Degraded && !evaluation.DayStartDegraded
	if degraded && action == risksettings.ActionPauseFlatten {
		action = risksettings.ActionPause
	}
	event := store.RiskEventRecord{
		SpaceID: logical.SpaceID, EventID: xid.New().String(), LogicalAccountID: logical.LogicalAccountID,
		Rule: string(item.Rule), Action: string(action),
		Limit: item.Setting.Limit.String(), Observed: reading.Value.String(),
		BaseTime: reading.BaseTime, BaseEquity: reading.BaseEquity.String(),
		NetCashflow: reading.NetCashflow.String(), Equity: reading.Equity.String(),
		Degraded: degraded, TriggeredAt: now.UnixMilli(),
	}
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		current, err := readSettings(func(id string) (store.RiskSettingsRecord, bool, error) {
			return tx.GetRiskSettings(logical.SpaceID, id)
		}, logical.LogicalAccountID)
		if err != nil {
			return err
		}
		released, err := tx.LastRiskReleaseTimes(logical.SpaceID, logical.LogicalAccountID)
		if err != nil {
			return err
		}
		manualAt, err := tx.LatestManualCashflowAt(logical.SpaceID, logical.LogicalAccountID)
		if err != nil {
			return err
		}
		if !seen.equal(basis{defaults: current.defaults, overrides: current.overrides, released: released, manualAt: manualAt}) {
			return errBasisChanged
		}
		if err := tx.InsertRiskEvent(event); err != nil {
			return err
		}
		if !action.Restricts() || logical.ControlMode != string(store.ControlStrategy) {
			return nil
		}
		// 已经暂停的组合（人工或其他原因）不覆盖它的暂停来源。
		_, err = tx.PauseLogicalAccountIf(logical.SpaceID, logical.LogicalAccountID, store.Pause{}, store.RiskPause(item.Rule.Label()))
		return err
	})
	if errors.Is(err, errBasisChanged) || errors.Is(err, store.ErrConflict) {
		return store.RiskEventRecord{}, false, nil
	}
	if err != nil {
		return store.RiskEventRecord{}, false, err
	}
	log.WarnContextf(ctx, "亏损风控触发：组合 %s（%s）%s 读数 %s（上限 %s），起点权益 %s、净流入 %s、当前权益 %s，动作 %s",
		logical.Name, logical.LogicalAccountID, item.Rule.Label(), event.Observed, event.Limit,
		event.BaseEquity, event.NetCashflow, event.Equity, event.Action)
	if action.Restricts() && logical.ControlMode == string(store.ControlStrategy) {
		s.wake(logical)
	}
	return event, true, nil
}

func (s *Service) wake(logical store.LogicalAccountRecord) {
	if s.Wake != nil {
		s.Wake(logical.SpaceID, logical.LogicalAccountID)
	}
}

// enforce 对限制开仓中的组合撤开仓挂单，清仓规则发起或续做清仓。
func (s *Service) enforce(ctx context.Context, logical store.LogicalAccountRecord, active []store.RiskEventRecord, now time.Time) error {
	restricted := false
	var flattens []store.RiskEventRecord
	for _, event := range active {
		if !event.Restricting() {
			continue
		}
		restricted = true
		if event.Action == string(risksettings.ActionPauseFlatten) {
			flattens = append(flattens, event)
		}
	}
	if !restricted {
		return nil
	}
	errs := []error{s.cancelOpeningOrders(ctx, logical)}
	for _, event := range flattens {
		errs = append(errs, s.continueFlatten(ctx, logical, event, now))
	}
	return errors.Join(errs...)
}

// cancelOpeningOrders 撤开仓方向的未结束订单：策略目标单唤醒执行器按暂停流程撤，人工单和系统单直接撤。
func (s *Service) cancelOpeningOrders(ctx context.Context, logical store.LogicalAccountRecord) error {
	orders, _, err := s.Store.ListOrders(ctx, logical.SpaceID, store.OrderQuery{
		LogicalAccountID: logical.LogicalAccountID, OnlyOpen: true, Limit: 1000,
	})
	if err != nil {
		return err
	}
	var target, manual bool
	for _, order := range orders {
		if !orderapp.OpensPosition(exchange.MarketType(order.MarketType), exchange.Side(order.Side), order.ReduceOnly) {
			continue
		}
		switch order.OwnerType {
		case string(orderdomain.OwnerTarget):
			target = true
		case string(orderdomain.OwnerOperator), string(orderdomain.OwnerSystem):
			manual = true
		}
	}
	if target {
		s.wake(logical)
	}
	if manual && s.CancelOpenings != nil {
		return s.CancelOpenings(ctx, logical.SpaceID, logical.LogicalAccountID)
	}
	return nil
}

// flattenActionID 是触发记录对应的清仓动作号。
func flattenActionID(eventID string) string { return flattenActionPrefix + eventID }

// continueFlatten 按清仓动作的状态处理一条清仓记录：还没有就发起；部分完成或失败满 1 小时后用同一个动作号再做。
// 股票休市时先保持限制开仓，开盘后再清。
func (s *Service) continueFlatten(ctx context.Context, logical store.LogicalAccountRecord, event store.RiskEventRecord, now time.Time) error {
	actionID := flattenActionID(event.EventID)
	action, err := s.Store.GetOperatorAction(ctx, logical.SpaceID, actionID)
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
	case err != nil:
		return err
	case action.Status == store.ActionStatusRunning || action.Status == store.ActionStatusCompleted:
		return nil
	case now.Sub(action.UpdatedAt) < flattenRetryAfter:
		return nil
	}
	accounts, err := s.enabledAccounts(ctx, logical)
	if err != nil {
		return err
	}
	canOrder := slices.ContainsFunc(accounts, func(account store.TradingAccountRecord) bool {
		ok, _ := execution.CanOrder(s.Exchanges, account.Exchange, now)
		return ok
	})
	if !canOrder || s.Flatten == nil {
		return nil
	}
	return s.Flatten(ctx, logical.SpaceID, actionID, logical.LogicalAccountID, event.EventID,
		"亏损风控清仓："+risksettings.Rule(event.Rule).Label())
}
