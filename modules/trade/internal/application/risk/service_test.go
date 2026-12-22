package risk

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/stretchr/testify/require"
)

const (
	testSpace   = "space-1"
	testLogical = "logical-1"
	testAccount = "account-a"
)

type riskFixture struct {
	t       *testing.T
	ctx     context.Context
	store   *store.Store
	service *Service
	now     time.Time

	flattened []string
	cancelled []string
	woken     []string
}

func newRiskFixture(t *testing.T, mode store.ControlMode) *riskFixture {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })
	f := &riskFixture{t: t, ctx: context.Background(), store: tradeStore,
		now: clock(t, location(t, "Asia/Shanghai"), "2026-12-21 10:00").Add(30 * time.Second)}
	logical := store.LogicalAccountRecord{
		SpaceID: testSpace, LogicalAccountID: testLogical, Name: "组合甲", ControlMode: string(mode),
		Environment: "PAPER", SettlementAsset: "USDT",
	}
	if mode == store.ControlStrategy {
		logical.PauseReason = "configure"
	}
	f.tx(func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: testSpace, TradingAccountID: testAccount, Name: testAccount, Exchange: "binance",
			Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT",
			MarginMode: "CROSS", Status: "ENABLED", Ready: true,
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(logical); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: testSpace, LogicalAccountID: testLogical, TradingAccountID: testAccount, Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if mode != store.ControlStrategy {
			return nil
		}
		return tx.ResumeLogicalAccount(testSpace, testLogical)
	})
	f.service = &Service{
		Store: tradeStore,
		Now:   func() time.Time { return f.now },
		Flatten: func(_ context.Context, spaceID, actionID, logicalAccountID, eventID, reason string) error {
			f.flattened = append(f.flattened, actionID+"|"+logicalAccountID+"|"+eventID+"|"+reason)
			return nil
		},
		CancelOpenings: func(_ context.Context, spaceID, logicalAccountID string) error {
			f.cancelled = append(f.cancelled, spaceID+"/"+logicalAccountID)
			return nil
		},
		Wake: func(spaceID, logicalAccountID string) { f.woken = append(f.woken, spaceID+"/"+logicalAccountID) },
	}
	return f
}

func (f *riskFixture) tx(apply func(tx *store.Tx) error) {
	f.t.Helper()
	require.NoError(f.t, f.store.Transaction(f.ctx, apply))
}

// points 从当天 clockValue 起每分钟写一个权益点。
func (f *riskFixture) points(clockValue string, equities ...string) {
	f.t.Helper()
	start := clock(f.t, location(f.t, "Asia/Shanghai"), "2026-12-21 "+clockValue)
	f.tx(func(tx *store.Tx) error {
		for i, equity := range equities {
			bucket := start.Add(time.Duration(i) * time.Minute).UnixMilli()
			if err := tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
				SpaceID: testSpace, LogicalAccountID: testLogical, BucketTime: bucket, Equity: equity,
				AvailableFunds: "0", UsedMargin: "0", SourceTime: bucket,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// lossPoints 写出当日起点 100、最近两分钟 90 的权益点（亏 10%）。
func (f *riskFixture) lossPoints() {
	f.points("00:00", "100", "100")
	f.points("09:58", "90", "90")
}

func (f *riskFixture) rules(document risksettings.Document) {
	f.t.Helper()
	require.NoError(f.t, f.service.UpdateSettings(f.ctx, testSpace, "", document, risksettings.LimitsDocument{}))
}

func lossRule(limit string, action risksettings.Action) risksettings.Document {
	return risksettings.Document{risksettings.RuleDailyLossRatio: {Enabled: true, Limit: limit, Action: action}}
}

func (f *riskFixture) run() {
	f.t.Helper()
	require.NoError(f.t, f.service.Run(f.ctx))
}

func (f *riskFixture) events(activeOnly bool) []store.RiskEventRecord {
	f.t.Helper()
	events, err := f.store.ListRiskEvents(f.ctx, store.RiskEventQuery{SpaceID: testSpace, LogicalAccountID: testLogical, ActiveOnly: activeOnly})
	require.NoError(f.t, err)
	return events
}

func (f *riskFixture) logical() store.LogicalAccountRecord {
	f.t.Helper()
	record, err := f.store.GetLogicalAccount(f.ctx, testSpace, testLogical)
	require.NoError(f.t, err)
	return record
}

func (f *riskFixture) insertEvent(rule risksettings.Rule, action risksettings.Action, triggeredAt time.Time) store.RiskEventRecord {
	f.t.Helper()
	event := store.RiskEventRecord{
		SpaceID: testSpace, EventID: "event-" + string(rule), LogicalAccountID: testLogical, Rule: string(rule), Action: string(action),
		Limit: "0.05", Observed: "0.1", BaseTime: 1, BaseEquity: "100", NetCashflow: "0", Equity: "90",
		TriggeredAt: triggeredAt.UnixMilli(),
	}
	f.tx(func(tx *store.Tx) error { return tx.InsertRiskEvent(event) })
	return event
}

func (f *riskFixture) order(orderID, ownerType, side string, reduceOnly bool) {
	f.t.Helper()
	record := store.OrderRecord{
		SpaceID: testSpace, OrderID: orderID, TradingAccountID: testAccount, ClientOrderID: orderID,
		ExchangeSymbol: "BTCUSDT", OrderType: "MARKET", Side: side, PositionSide: "NET", ReduceOnly: reduceOnly,
		Quantity: "1", ReferencePrice: "100", ReferencePriceAt: f.now.UnixMilli(),
		OwnerType: ownerType, OwnerID: "owner-1", LogicalAccountID: testLogical, State: "OPEN", Version: 1,
	}
	f.tx(func(tx *store.Tx) error {
		if ownerType == "TARGET" {
			record.InstanceID = "runner-1"
			if err := storetest.EnsureCurrentTarget(tx, testSpace, testLogical, record.InstanceID); err != nil {
				return err
			}
		}
		return tx.CreateOrder(record)
	})
}

func TestRunTriggersAndPausesStrategyAccount(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPause))
	f.lossPoints()
	f.order("open-target", "TARGET", "BUY", false)

	f.run()

	events := f.events(true)
	require.Len(t, events, 1)
	require.Equal(t, "daily_loss_ratio", events[0].Rule)
	require.Equal(t, "PAUSE", events[0].Action)
	require.Equal(t, "0.1", events[0].Observed)
	require.Equal(t, "0.05", events[0].Limit)
	require.Equal(t, "100", events[0].BaseEquity)
	require.Equal(t, "90", events[0].Equity)
	require.False(t, events[0].Degraded)
	require.True(t, store.IsRiskPause(f.logical().Pause()))
	require.Equal(t, []string{testSpace + "/" + testLogical}, f.woken)

	f.run()
	require.Len(t, f.events(false), 1, "已有未解除记录时不重复触发")
}

func TestRunNeedsTwoConfirmingPoints(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPause))
	f.points("00:00", "100", "100")
	f.points("09:58", "100", "90")

	f.run()
	require.Empty(t, f.events(false))
	require.False(t, f.logical().Pause().Auto())
}

func TestRunKeepsUserPause(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.tx(func(tx *store.Tx) error {
		return tx.PauseLogicalAccount(testSpace, testLogical, store.UserPause("手动暂停"))
	})
	f.rules(lossRule("0.05", risksettings.ActionPause))
	f.lossPoints()

	f.run()

	require.Len(t, f.events(true), 1)
	require.Equal(t, store.UserPause("手动暂停"), f.logical().Pause())
}

func TestRunAlertOnlyDoesNotRestrict(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionAlert))
	f.lossPoints()

	f.run()

	require.Equal(t, "ALERT", f.events(true)[0].Action)
	require.False(t, f.logical().Pause().Auto())
	require.Empty(t, f.woken)
	require.Empty(t, f.flattened)
	restricted, err := f.store.HasRiskRestriction(f.ctx, testSpace, testLogical)
	require.NoError(t, err)
	require.False(t, restricted)
}

type sessionStub bool

func (s sessionStub) InSession(time.Time) bool          { return bool(s) }
func (s sessionStub) CanOrder(time.Time) (bool, string) { return bool(s), "" }
func (s sessionStub) LastBreak(t time.Time) time.Time   { return t }
func (s sessionStub) LastClose(t time.Time) time.Time   { return t }

type sessionCatalog struct{ session sessionStub }

func (c sessionCatalog) Descriptor(exchange.Exchange) (execution.ExchangeDescriptor, bool) {
	return execution.ExchangeDescriptor{Session: c.session}, true
}

func TestRunSkipsOutOfSessionAndWithoutEnabledMembers(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPause))
	f.lossPoints()

	f.service.Exchanges = sessionCatalog{session: false}
	f.run()
	require.Empty(t, f.events(false), "时段外不判断")

	f.service.Exchanges = nil
	f.tx(func(tx *store.Tx) error {
		// 策略组合改成员要先暂停。
		if err := tx.PauseLogicalAccount(testSpace, testLogical, store.UserPause("改成员")); err != nil {
			return err
		}
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: testSpace, LogicalAccountID: testLogical, TradingAccountID: testAccount, Enabled: false, Priority: 1,
		})
	})
	f.run()
	require.Empty(t, f.events(false), "没有启用成员不判断")
}

func TestTriggerAbortsWhenBasisChanged(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPause))
	logical := f.logical()
	item := risksettings.Effective{Rule: risksettings.RuleDailyLossRatio, Setting: risksettings.Setting{
		Enabled: true, Limit: shared.MustDecimal("0.05"), Action: risksettings.ActionPause,
	}}
	reading := Reading{Value: shared.MustDecimal("0.1")}
	settings, err := f.service.effectiveSettings(f.ctx, logical)
	require.NoError(t, err)
	stale := basis{rows: settings.rows, released: map[string]int64{}, manualAt: 1}

	require.NoError(t, f.service.trigger(f.ctx, logical, item, Evaluation{}, reading, stale, f.now))
	require.Empty(t, f.events(false), "计算之后手工现金流时刻变了，放弃本轮")

	changed := settings.rows
	changed.defaults.RulesJSON = "{}"
	stale = basis{rows: changed, released: map[string]int64{}}
	require.NoError(t, f.service.trigger(f.ctx, logical, item, Evaluation{}, reading, stale, f.now))
	require.Empty(t, f.events(false), "设置改过，放弃本轮")

	stale = basis{rows: settings.rows, released: map[string]int64{"daily_loss_ratio": 1}}
	require.NoError(t, f.service.trigger(f.ctx, logical, item, Evaluation{}, reading, stale, f.now))
	require.Empty(t, f.events(false), "解除时刻变了，放弃本轮")
	require.False(t, f.logical().Pause().Auto())
}

func TestRunDegradedPointDoesNotFlatten(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPauseFlatten))
	f.lossPoints()
	f.tx(func(tx *store.Tx) error {
		bucket := clock(t, location(t, "Asia/Shanghai"), "2026-12-21 09:59").UnixMilli()
		return tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
			SpaceID: testSpace, LogicalAccountID: testLogical, BucketTime: bucket, Equity: "90",
			AvailableFunds: "0", UsedMargin: "0", SourceTime: bucket, Degraded: true,
		})
	})

	f.run()

	events := f.events(true)
	require.Len(t, events, 1)
	require.Equal(t, "PAUSE", events[0].Action)
	require.True(t, events[0].Degraded)
	require.Empty(t, f.flattened)
}

func TestRunFlattenLifecycle(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPauseFlatten))
	f.lossPoints()

	f.run()

	event := f.events(true)[0]
	require.Equal(t, []string{"risk-" + event.EventID + "|" + testLogical + "|" + event.EventID + "|风控清仓：当日亏损比例"}, f.flattened)

	// 进行中和已完成不再发起；部分完成要满 1 小时。
	for _, step := range []struct {
		status string
		age    time.Duration
		want   int
	}{
		{store.ActionStatusRunning, 2 * time.Hour, 0},
		{store.ActionStatusCompleted, 2 * time.Hour, 0},
		{store.ActionStatusPartial, 10 * time.Minute, 0},
		{store.ActionStatusPartial, 2 * time.Hour, 1},
		{store.ActionStatusFailed, 2 * time.Hour, 1},
	} {
		f.flattened = nil
		f.saveFlatten(event.EventID, step.status, f.now.Add(-step.age))
		f.run()
		require.Len(t, f.flattened, step.want, "%s %s", step.status, step.age)
	}

	// 场所当前不能下单时先不发起。
	f.flattened = nil
	f.service.Exchanges = sessionCatalog{session: false}
	f.saveFlatten(event.EventID, store.ActionStatusPartial, f.now.Add(-2*time.Hour))
	f.run()
	require.Empty(t, f.flattened)
}

// 执行器整轮收敛都持有组合锁，触发和暂停不能等它。
func TestRunTriggersWhileCompositeLockHeld(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPause))
	f.lossPoints()
	unlock, err := f.store.LockLogicalAccountContext(f.ctx, testSpace, testLogical)
	require.NoError(t, err)
	defer unlock()

	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, f.service.Run(ctx))

	require.Len(t, f.events(true), 1)
	require.True(t, store.IsRiskPause(f.logical().Pause()))
}

// 清仓和撤单要等交易所：轮到它们之前，所有组合都已经判断并暂停。
func TestRunJudgesAllAccountsBeforeFlattening(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPauseFlatten))
	f.lossPoints()
	f.secondAccount()
	var secondPaused []bool
	f.service.Flatten = func(_ context.Context, _, _, logicalAccountID, _, _ string) error {
		record, err := f.store.GetLogicalAccount(f.ctx, testSpace, "logical-2")
		require.NoError(t, err)
		secondPaused = append(secondPaused, store.IsRiskPause(record.Pause()))
		return nil
	}

	f.run()

	require.Equal(t, []bool{true, true}, secondPaused)
}

func TestRunStartsFlattenOnceVenueOpens(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	event := f.insertEvent(risksettings.RuleDailyLossRatio, risksettings.ActionPauseFlatten, f.now)

	f.service.Exchanges = sessionCatalog{session: false}
	f.run()
	require.Empty(t, f.flattened, "休市时先保持限制开仓")

	f.service.Exchanges = nil
	f.run()
	require.Equal(t, []string{"risk-" + event.EventID + "|" + testLogical + "|" + event.EventID + "|风控清仓：当日亏损比例"}, f.flattened)
}

// secondAccount 再建一个同样亏了 10% 的策略组合 logical-2（名称排在组合甲之后）。
func (f *riskFixture) secondAccount() {
	f.t.Helper()
	f.tx(func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: testSpace, TradingAccountID: "account-b", Name: "account-b", Exchange: "binance",
			Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT",
			MarginMode: "CROSS", Status: "ENABLED", Ready: true,
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: testSpace, LogicalAccountID: "logical-2", Name: "组合甲2", ControlMode: string(store.ControlStrategy),
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "configure",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: testSpace, LogicalAccountID: "logical-2", TradingAccountID: "account-b", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.ResumeLogicalAccount(testSpace, "logical-2"); err != nil {
			return err
		}
		start := clock(f.t, location(f.t, "Asia/Shanghai"), "2026-12-21 00:00").UnixMilli()
		later := clock(f.t, location(f.t, "Asia/Shanghai"), "2026-12-21 09:58").UnixMilli()
		for _, point := range []struct {
			bucket int64
			equity string
		}{{start, "100"}, {start + 60_000, "100"}, {later, "90"}, {later + 60_000, "90"}} {
			if err := tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
				SpaceID: testSpace, LogicalAccountID: "logical-2", BucketTime: point.bucket, Equity: point.equity,
				AvailableFunds: "0", UsedMargin: "0", SourceTime: point.bucket,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// saveFlatten 写入或改写清仓动作记录，UpdatedAt 按给定时间。
func (f *riskFixture) saveFlatten(eventID, status string, updatedAt time.Time) {
	f.t.Helper()
	f.tx(func(tx *store.Tx) error {
		record := store.OperatorActionRecord{
			SpaceID: testSpace, ActionID: flattenActionID(eventID), LogicalAccountID: testLogical, ActionType: store.ActionFlatten,
			Source: store.ActionSourceRisk, Reason: "风控清仓：当日亏损比例", RequestJSON: `{}`, Status: status,
			CreatedAt: updatedAt, UpdatedAt: updatedAt,
		}
		if _, created, err := tx.EnsureOperatorAction(record); err != nil || created {
			return err
		}
		return tx.UpdateOperatorAction(record)
	})
}

func TestRunCancelsOpeningOrdersWhileRestricted(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.insertEvent(risksettings.RuleDailyLossRatio, risksettings.ActionPause, f.now)

	f.order("reduce", "OPERATOR", "SELL", true)
	f.run()
	require.Empty(t, f.cancelled, "只有平仓单时不撤")
	require.Empty(t, f.woken)

	f.order("open-target", "TARGET", "BUY", false)
	f.run()
	require.Empty(t, f.cancelled)
	require.Equal(t, []string{testSpace + "/" + testLogical}, f.woken, "策略开仓单由执行器撤")

	f.order("open-manual", "OPERATOR", "BUY", false)
	f.run()
	require.Equal(t, []string{testSpace + "/" + testLogical}, f.cancelled)
}

func TestRunEndsYesterdaysDailyAlerts(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	yesterday := f.now.Add(-24 * time.Hour)
	daily := f.insertEvent(risksettings.RuleDailyLossRatio, risksettings.ActionAlert, yesterday)
	drawdown := f.insertEvent(risksettings.RuleDrawdown, risksettings.ActionAlert, yesterday)
	paused := f.insertEvent(risksettings.RuleDailyLossAmount, risksettings.ActionPause, yesterday)

	f.run()

	released := map[string]store.RiskEventRecord{}
	for _, event := range f.events(false) {
		released[event.EventID] = event
	}
	require.Equal(t, store.RiskReleaseDayRoll, released[daily.EventID].ReleaseSource)
	require.True(t, released[drawdown.EventID].Active(), "回撤记录不按日结束")
	require.True(t, released[paused.EventID].Active(), "限制开仓记录不按日结束")
}

func TestUpdateSettingsEndsStaleAlertsOnly(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(risksettings.Document{
		risksettings.RuleDailyLossRatio: {Enabled: true, Limit: "0.05", Action: risksettings.ActionAlert},
		risksettings.RuleDrawdown:       {Enabled: true, Limit: "0.1", Action: risksettings.ActionAlert},
	})
	changed := f.insertEvent(risksettings.RuleDailyLossRatio, risksettings.ActionAlert, f.now)
	kept := f.insertEvent(risksettings.RuleDrawdown, risksettings.ActionAlert, f.now)
	restricting := f.insertEvent(risksettings.RuleDailyLossAmount, risksettings.ActionPause, f.now)

	// 组合覆盖改当日亏损比例的上限，回撤沿用默认。
	require.NoError(t, f.service.UpdateSettings(f.ctx, testSpace, testLogical, lossRule("0.2", risksettings.ActionAlert), risksettings.LimitsDocument{}))

	events := map[string]store.RiskEventRecord{}
	for _, event := range f.events(false) {
		events[event.EventID] = event
	}
	require.Equal(t, store.RiskReleaseSettings, events[changed.EventID].ReleaseSource)
	require.True(t, events[kept.EventID].Active())
	require.True(t, events[restricting.EventID].Active())

	view, err := f.service.Settings(f.ctx, testSpace, testLogical)
	require.NoError(t, err)
	require.Equal(t, "0.2", view.Effective[0].Setting.Limit.String())
	require.True(t, view.Effective[0].Overridden)
	require.False(t, view.Effective[2].Overridden)

	require.NoError(t, f.service.UpdateSettings(f.ctx, testSpace, testLogical, risksettings.Document{}, risksettings.LimitsDocument{}))
	_, found, err := f.store.GetRiskSettings(f.ctx, testSpace, testLogical)
	require.NoError(t, err)
	require.False(t, found, "覆盖清空后删掉这一行")

	require.ErrorIs(t, f.service.UpdateSettings(f.ctx, testSpace, "", lossRule("2", risksettings.ActionPause), risksettings.LimitsDocument{}), store.ErrInvalidRecord)
	require.Error(t, f.service.UpdateSettings(f.ctx, testSpace, "missing", risksettings.Document{}, risksettings.LimitsDocument{}))
}

func TestReleaseChecksIDsAndRunningFlatten(t *testing.T) {
	f := newRiskFixture(t, store.ControlManual)
	paused := f.insertEvent(risksettings.RuleDailyLossRatio, risksettings.ActionPauseFlatten, f.now)
	alert := f.insertEvent(risksettings.RuleDrawdown, risksettings.ActionAlert, f.now)

	require.ErrorIs(t, f.service.Release(f.ctx, testSpace, testLogical, []string{alert.EventID, "missing"}, "知道了"), ErrReleaseRejected)
	require.ErrorIs(t, f.service.Release(f.ctx, testSpace, testLogical, []string{alert.EventID}, "  "), store.ErrInvalidRecord)
	require.Len(t, f.events(true), 2, "整体拒绝时一条都不解除")

	f.saveFlatten(paused.EventID, store.ActionStatusRunning, f.now)
	require.ErrorIs(t, f.service.Release(f.ctx, testSpace, testLogical, []string{paused.EventID}, "解除"), ErrReleaseRejected)
	require.NoError(t, f.service.Release(f.ctx, testSpace, testLogical, []string{alert.EventID}, "知道了"), "只告警记录不受清仓影响")

	f.saveFlatten(paused.EventID, store.ActionStatusCompleted, f.now)
	require.NoError(t, f.service.Release(f.ctx, testSpace, testLogical, []string{paused.EventID}, "解除限制"))
	require.Empty(t, f.events(true))
	for _, event := range f.events(false) {
		require.Equal(t, store.RiskReleaseUser, event.ReleaseSource)
	}
}

func TestAttentionReportsBreachedAndUnreadable(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPauseFlatten))
	f.points("00:00", "100")

	breached, unreadable, err := f.service.Attention(f.ctx, f.now)
	require.NoError(t, err)
	require.Empty(t, breached)
	require.Equal(t, []string{"组合甲：超过 10 分钟没有新的权益数据"}, unreadable)
	// 页面状态用同一判断
	statuses, err := f.service.Statuses(f.ctx, StatusQuery{SpaceID: testSpace})
	require.NoError(t, err)
	require.Equal(t, "超过 10 分钟没有新的权益数据", statuses[0].DataError)

	f.points("00:01", "100")
	f.points("09:58", "90", "90")
	f.run()
	event := f.events(true)[0]

	breached, unreadable, err = f.service.Attention(f.ctx, f.now)
	require.NoError(t, err)
	require.Equal(t, []string{"组合甲：当日亏损比例达到上限（已限制开仓，等待清仓）"}, breached)
	require.Empty(t, unreadable)
	statuses, err = f.service.Statuses(f.ctx, StatusQuery{SpaceID: testSpace})
	require.NoError(t, err)
	require.Empty(t, statuses[0].DataError)

	for status, want := range map[string]string{
		store.ActionStatusRunning:   "清仓中",
		store.ActionStatusCompleted: "已清仓，限制开仓中",
		store.ActionStatusPartial:   "清仓未完成，需要人工处理",
	} {
		f.saveFlatten(event.EventID, status, f.now)
		breached, _, err = f.service.Attention(f.ctx, f.now)
		require.NoError(t, err)
		require.Equal(t, []string{"组合甲：当日亏损比例达到上限（" + want + "）"}, breached, status)
	}

	f.tx(func(tx *store.Tx) error {
		return tx.PutRiskSettings(store.RiskSettingsRecord{SpaceID: testSpace, RulesJSON: `{"unknown":{"enabled":true}}`})
	})
	_, unreadable, err = f.service.Attention(f.ctx, f.now)
	require.NoError(t, err)
	require.Equal(t, []string{"组合甲：风控设置读不出来"}, unreadable)

	// 只有下单前上限读不出来时，页面状态报设置错误，不当成数据停更。
	f.tx(func(tx *store.Tx) error {
		return tx.PutRiskSettings(store.RiskSettingsRecord{SpaceID: testSpace, RulesJSON: `{}`, LimitsJSON: `{"unknown":"1"}`})
	})
	statuses, err = f.service.Statuses(f.ctx, StatusQuery{SpaceID: testSpace})
	require.NoError(t, err)
	require.Contains(t, statuses[0].SettingsError, "下单前上限读不出来")
	require.Empty(t, statuses[0].DataError)
}

// 解除后当日亏损从解除时刻重新起算：同一水位不再触发，之后继续亏到上限才再触发。
func TestRunRetriggersOnlyAfterFurtherLossSinceRelease(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.rules(lossRule("0.05", risksettings.ActionPause))
	f.lossPoints()
	f.run()
	require.Len(t, f.events(true), 1)
	require.NoError(t, f.service.Release(f.ctx, testSpace, testLogical, []string{f.events(true)[0].EventID}, "解除"))

	f.points("10:01", "90", "90")
	f.now = f.now.Add(3 * time.Minute)
	f.run()
	require.Empty(t, f.events(true), "解除后同样的权益不再触发")

	f.points("10:04", "84", "84")
	f.now = f.now.Add(2 * time.Minute)
	f.run()
	require.Len(t, f.events(true), 1)
}
