package risk

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

const (
	secondLogical = "logical-2"
	secondAccount = "account-2"
	cnSpace       = "stockcn"
	cnLogical     = "logical-cn"
	cnAccount     = "account-cn"
)

// venueSessions 按场所给出交易时段，没列出的场所全天都在。
type venueSessions map[exchange.Exchange]execution.TradingSession

func (c venueSessions) Descriptor(name exchange.Exchange) (execution.ExchangeDescriptor, bool) {
	session, ok := c[name]
	if !ok {
		return execution.ExchangeDescriptor{}, false
	}
	return execution.ExchangeDescriptor{Session: session}, true
}

// addPortfolio 建一个模拟盘策略组合及其启用成员，并恢复自动执行。
func (f *riskFixture) addPortfolio(spaceID, logicalID, accountID, name, exchangeName, asset string) {
	f.t.Helper()
	markets := []string{"equity"}
	if exchangeName == "binance" {
		markets = []string{"swap"}
	}
	f.tx(func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: spaceID, TradingAccountID: accountID, Name: accountID, Exchange: exchangeName,
			Markets: markets, ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: asset,
			MarginMode: "CROSS", Status: "ENABLED", Ready: true,
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: spaceID, LogicalAccountID: logicalID, Name: name, ControlMode: string(store.ControlStrategy),
			Environment: "PAPER", SettlementAsset: asset, PauseReason: "configure",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: spaceID, LogicalAccountID: logicalID, TradingAccountID: accountID, Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount(spaceID, logicalID)
	})
}

// pointsAt 从 at（北京时间）起每分钟给一个组合写一个权益点。
func (f *riskFixture) pointsAt(spaceID, logicalID, at string, equities ...string) {
	f.t.Helper()
	start := clock(f.t, location(f.t, "Asia/Shanghai"), at)
	f.tx(func(tx *store.Tx) error {
		for i, equity := range equities {
			bucket := start.Add(time.Duration(i) * time.Minute).UnixMilli()
			if err := tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
				SpaceID: spaceID, LogicalAccountID: logicalID, BucketTime: bucket, Equity: equity,
				AvailableFunds: "0", UsedMargin: "0", SourceTime: bucket,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// withSecondPortfolio 在同一空间加一个组合：当日起点 140、最近两分钟 126（亏 14，和组合甲一样是 10%）。
func (f *riskFixture) withSecondPortfolio() {
	f.t.Helper()
	f.addPortfolio(testSpace, secondLogical, secondAccount, "组合乙", "binance", "USDT")
	f.pointsAt(testSpace, secondLogical, "2026-12-21 00:00", "140", "140")
	f.pointsAt(testSpace, secondLogical, "2026-12-21 09:58", "126", "126")
}

func (f *riskFixture) spaceRules(spaceID string, document risksettings.Document) {
	f.t.Helper()
	require.NoError(f.t, f.service.UpdateTotalSettings(f.ctx, spaceID, "PAPER", document))
}

func (f *riskFixture) totalRules(document risksettings.Document) {
	f.t.Helper()
	f.spaceRules(testSpace, document)
}

func (f *riskFixture) spaceEvents(spaceID string, activeOnly bool) []store.RiskTotalEventRecord {
	f.t.Helper()
	events, err := f.store.ListRiskTotalEvents(f.ctx, store.RiskTotalEventQuery{SpaceID: spaceID, Environment: "PAPER", ActiveOnly: activeOnly})
	require.NoError(f.t, err)
	return events
}

func (f *riskFixture) totalEvents(activeOnly bool) []store.RiskTotalEventRecord {
	f.t.Helper()
	return f.spaceEvents(testSpace, activeOnly)
}

func (f *riskFixture) spaceStatus(spaceID string) TotalStatus {
	f.t.Helper()
	statuses, err := f.service.TotalStatuses(f.ctx, spaceID, "PAPER")
	require.NoError(f.t, err)
	require.Len(f.t, statuses, 1)
	return statuses[0]
}

func (f *riskFixture) totalStatusNow() TotalStatus {
	f.t.Helper()
	return f.spaceStatus(testSpace)
}

func amountRule(limit string, action risksettings.Action) risksettings.Document {
	return risksettings.Document{risksettings.RuleDailyLossAmount: {Enabled: true, Limit: limit, Action: action}}
}

func TestTotalTriggersAcrossPortfoliosAndRestricts(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.withSecondPortfolio()
	f.addPortfolio(cnSpace, cnLogical, cnAccount, "A股组合", "ashare", "CNY")
	f.lossPoints() // 组合甲：100 → 90
	f.totalRules(lossRule("0.05", risksettings.ActionPauseFlatten))

	f.run()

	events := f.totalEvents(true)
	require.Len(t, events, 1)
	event := events[0]
	require.Equal(t, testSpace, event.SpaceID)
	require.Equal(t, "daily_loss_ratio", event.Rule)
	require.Equal(t, "PAUSE_FLATTEN", event.Action)
	require.Equal(t, "0.1", event.Observed)
	require.Equal(t, "240", event.BaseEquity, "100 + 140")
	require.Equal(t, "216", event.Equity)
	require.Empty(t, f.events(false), "单个组合没有开规则，不记录")

	reason := "自动暂停：风控：全部组合当日亏损比例达到上限，限制开仓"
	require.Equal(t, reason, f.logical().PauseReason)
	second, err := f.store.GetLogicalAccount(f.ctx, testSpace, secondLogical)
	require.NoError(t, err)
	require.Equal(t, reason, second.PauseReason)
	require.ElementsMatch(t, []string{
		"risk-" + event.EventID + "-" + testLogical + "|" + testLogical + "|" + event.EventID + "|风控清仓：全部组合当日亏损比例",
		"risk-" + event.EventID + "-" + secondLogical + "|" + secondLogical + "|" + event.EventID + "|风控清仓：全部组合当日亏损比例",
	}, f.flattened)
	for _, logical := range []string{testLogical, secondLogical} {
		restricted, err := f.store.HasRiskRestriction(f.ctx, testSpace, logical)
		require.NoError(t, err)
		require.True(t, restricted, logical)
	}
	// 别的空间不受影响。
	other, err := f.store.GetLogicalAccount(f.ctx, cnSpace, cnLogical)
	require.NoError(t, err)
	require.Empty(t, other.PauseReason)
	restricted, err := f.store.HasRiskRestriction(f.ctx, cnSpace, cnLogical)
	require.NoError(t, err)
	require.False(t, restricted)
	require.False(t, f.spaceStatus(cnSpace).Restricted)

	status := f.totalStatusNow()
	require.True(t, status.Restricted)
	require.Equal(t, "USDT", status.Currency)
	require.Equal(t, 2, status.Accounts)
	require.Equal(t, "0.1", status.Rules[0].Readings.Current.Value.String())
	require.Equal(t, "24", status.Rules[1].Readings.Current.Value.String(), "没开启的金额规则也给当前值")
	require.Equal(t, "216", status.Latest.Equity.String())
	require.Len(t, status.Events, 1)
	require.Empty(t, status.Events[0].FlattenStatus, "清仓动作还没开始")

	portfolios, err := f.service.Statuses(f.ctx, StatusQuery{SpaceID: testSpace})
	require.NoError(t, err)
	require.True(t, portfolios[0].Restricted)
	require.Equal(t, "全部组合当日亏损比例达到上限，限制开仓", portfolios[0].TotalRestriction)

	breached, _, err := f.service.Attention(f.ctx, f.now)
	require.NoError(t, err)
	require.Contains(t, breached, "全部组合（space-1模拟盘）：当日亏损比例达到上限（已限制开仓，等待清仓）")

	// 有未解除记录时不重复触发。
	f.run()
	require.Len(t, f.totalEvents(false), 1)
}

func TestTotalFlattenStatusAndRelease(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.withSecondPortfolio()
	f.lossPoints()
	f.totalRules(amountRule("20", risksettings.ActionPauseFlatten))
	f.run()
	event := f.totalEvents(true)[0]
	require.Equal(t, "24", event.Observed)

	saveAction := func(logicalID, actionID, actionType, source, status string) {
		f.tx(func(tx *store.Tx) error {
			record := store.OperatorActionRecord{
				SpaceID: testSpace, ActionID: actionID, LogicalAccountID: logicalID,
				ActionType: actionType, Source: source, Reason: "风控清仓", RequestJSON: `{}`,
				Status: status, CreatedAt: f.now, UpdatedAt: f.now,
			}
			if _, created, err := tx.EnsureOperatorAction(record); err != nil || created {
				return err
			}
			return tx.UpdateOperatorAction(record)
		})
	}
	save := func(logicalID, status string) {
		saveAction(logicalID, totalFlattenActionID(event.EventID, logicalID), store.ActionFlatten, store.ActionSourceRisk, status)
	}
	release := func(spaceID, environment string, ids []string, note string) error {
		return f.service.ReleaseTotal(f.ctx, spaceID, environment, ids, note)
	}
	save(testLogical, store.ActionStatusCompleted)
	require.Empty(t, f.totalStatusNow().Events[0].FlattenStatus, "另一个组合还没开始")
	save(secondLogical, store.ActionStatusRunning)
	require.Equal(t, store.ActionStatusRunning, f.totalStatusNow().Events[0].FlattenStatus)
	require.ErrorIs(t, release(testSpace, "PAPER", []string{event.EventID}, "解除"), ErrReleaseRejected, "清仓进行中不能解除")
	save(secondLogical, store.ActionStatusPartial)
	entry := f.totalStatusNow().Events[0]
	require.Equal(t, store.ActionStatusPartial, entry.FlattenStatus)
	require.Equal(t, []string{"组合乙"}, entry.FlattenIncomplete)

	// 组合在做别的清仓类动作（减仓、下架清仓）时同样不能解除限制。
	saveAction(testLogical, "reduce-1", store.ActionReduce, store.ActionSourceMargin, store.ActionStatusRunning)
	require.ErrorIs(t, release(testSpace, "PAPER", []string{event.EventID}, "解除"), ErrReleaseRejected, "减仓进行中不能解除")
	saveAction(testLogical, "reduce-1", store.ActionReduce, store.ActionSourceMargin, store.ActionStatusCompleted)

	require.ErrorIs(t, release(testSpace, "PAPER", []string{event.EventID, "missing"}, "解除"), ErrReleaseRejected)
	require.ErrorIs(t, release(testSpace, "PAPER", []string{event.EventID}, " "), store.ErrInvalidRecord)
	require.ErrorIs(t, release(testSpace, "PRODUCTION", []string{event.EventID}, "解除"), ErrReleaseRejected, "只能按记录所在环境解除")
	require.ErrorIs(t, release(cnSpace, "PAPER", []string{event.EventID}, "解除"), ErrReleaseRejected, "只能按记录所在空间解除")
	require.ErrorIs(t, release("", "PAPER", []string{event.EventID}, "解除"), store.ErrInvalidRecord)
	require.NoError(t, release(testSpace, "PAPER", []string{event.EventID}, "已核对"))
	require.Empty(t, f.totalEvents(true))
	require.Equal(t, store.RiskReleaseUser, f.totalEvents(false)[0].ReleaseSource)
	restricted, err := f.store.HasRiskRestriction(f.ctx, testSpace, testLogical)
	require.NoError(t, err)
	require.False(t, restricted)
	require.NotEmpty(t, f.logical().PauseReason, "策略组合还要单独恢复")

	// 解除后还没有新点：按最后一个点计，亏损为 0，权益仍进分母。
	f.run()
	require.Empty(t, f.totalEvents(true))
	status := f.totalStatusNow()
	require.Equal(t, "0", status.Rules[1].Readings.Current.Value.String())
	require.Equal(t, "216", status.Latest.Equity.String())

	// 解除后继续亏到上限才再触发：从解除后的第一个点重新起算。
	f.pointsAt(testSpace, testLogical, "2026-12-21 10:01", "90", "90", "60", "60")
	f.now = clock(t, location(t, "Asia/Shanghai"), "2026-12-21 10:04").Add(30 * time.Second)
	f.run()
	events := f.totalEvents(true)
	require.Len(t, events, 1)
	require.Equal(t, "30", events[0].Observed)
}

func TestTotalNewPortfolioDoesNotMaskLoss(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.addPortfolio(testSpace, secondLogical, secondAccount, "新组合", "binance", "USDT")
	// 当天新建：第一个点就是起点，带进来的本金不算盈利。
	f.pointsAt(testSpace, secondLogical, "2026-12-21 09:58", "100000", "100000")
	f.lossPoints()
	f.totalRules(amountRule("9", risksettings.ActionPause))

	f.run()

	events := f.totalEvents(true)
	require.Len(t, events, 1)
	require.Equal(t, "10", events[0].Observed)
}

// 按别的币种结算的组合不计入合计（不做汇率换算），但触发后和其他组合一样限制开仓。
func TestTotalCountsOnlySpaceCurrency(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.addPortfolio(testSpace, secondLogical, secondAccount, "USDC组合", "binance", "USDC")
	f.pointsAt(testSpace, secondLogical, "2026-12-21 00:00", "1000", "1000")
	f.pointsAt(testSpace, secondLogical, "2026-12-21 09:58", "500", "500")
	f.lossPoints()
	f.totalRules(amountRule("20", risksettings.ActionPause))

	f.run()
	require.Empty(t, f.totalEvents(false), "只计 USDT 组合的 10")
	status := f.totalStatusNow()
	require.Equal(t, 1, status.Accounts)
	require.Equal(t, []string{"USDC组合（USDC）"}, status.ExcludedAccounts)
	_, unreadable, err := f.service.Attention(f.ctx, f.now)
	require.NoError(t, err)
	require.Empty(t, unreadable)

	f.totalRules(amountRule("9", risksettings.ActionPause))
	f.run()
	require.Len(t, f.totalEvents(true), 1)
	second, err := f.store.GetLogicalAccount(f.ctx, testSpace, secondLogical)
	require.NoError(t, err)
	require.NotEmpty(t, second.PauseReason)

	// 规则全部关掉时删掉设置行。
	f.totalRules(risksettings.Document{})
	_, found, err := f.store.GetRiskTotalSettings(f.ctx, testSpace, "PAPER")
	require.NoError(t, err)
	require.False(t, found)
}

// 股票空间按人民币合计，只在交易时段内判断；设置和记录都按空间分开。
func TestTotalStockSpaceJudgesOnlyInSession(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.addPortfolio(cnSpace, cnLogical, cnAccount, "A股组合", "ashare", "CNY")
	f.pointsAt(cnSpace, cnLogical, "2026-12-21 00:00", "1000", "1000")
	f.pointsAt(cnSpace, cnLogical, "2026-12-21 09:58", "900", "900")
	f.lossPoints()
	f.spaceRules(cnSpace, amountRule("30", risksettings.ActionPause))
	view, err := f.service.TotalSettings(f.ctx, testSpace, "PAPER")
	require.NoError(t, err)
	require.Empty(t, risksettings.Enabled(view.Effective), "别的空间没有设置")

	f.service.Exchanges = venueSessions{"ashare": sessionStub(false)}
	f.run()
	require.Empty(t, f.spaceEvents(cnSpace, false), "时段外不判断")

	f.service.Exchanges = venueSessions{"ashare": sessionStub(true)}
	f.run()
	events := f.spaceEvents(cnSpace, true)
	require.Len(t, events, 1)
	require.Equal(t, "100", events[0].Observed)
	require.Empty(t, f.totalEvents(false))
	require.Equal(t, "CNY", f.spaceStatus(cnSpace).Currency)
	breached, _, err := f.service.Attention(f.ctx, f.now)
	require.NoError(t, err)
	require.Equal(t, []string{"全部组合（A 股模拟盘）：当日亏损金额达到上限（已限制开仓）"}, breached)
}

// 某个组合一次异常读数之后没有新点时，其他组合继续写点也不能把它算两次；它连续两个点都异常才触发。
func TestTotalSingleBadPointDoesNotTrigger(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.addPortfolio(testSpace, secondLogical, secondAccount, "组合乙", "binance", "USDT")
	f.pointsAt(testSpace, secondLogical, "2026-12-21 00:00", "1000", "1000")
	f.pointsAt(testSpace, secondLogical, "2026-12-21 09:57", "1000", "100")
	f.points("00:00", "100", "100")
	f.points("09:58", "100", "100")
	f.totalRules(amountRule("50", risksettings.ActionPauseFlatten))

	f.run()
	require.Empty(t, f.totalEvents(false))
	require.Empty(t, f.flattened)

	f.pointsAt(testSpace, secondLogical, "2026-12-21 09:59", "100")
	f.run()
	events := f.totalEvents(true)
	require.Len(t, events, 1)
	require.Equal(t, "900", events[0].Observed)
}

func TestTotalDegradedDoesNotFlatten(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.lossPoints()
	f.tx(func(tx *store.Tx) error {
		bucket := clock(t, location(t, "Asia/Shanghai"), "2026-12-21 09:59").UnixMilli()
		return tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
			SpaceID: testSpace, LogicalAccountID: testLogical, BucketTime: bucket, Equity: "90",
			AvailableFunds: "0", UsedMargin: "0", SourceTime: bucket, Degraded: true,
		})
	})
	f.totalRules(lossRule("0.05", risksettings.ActionPauseFlatten))

	f.run()

	events := f.totalEvents(true)
	require.Len(t, events, 1)
	require.Equal(t, "PAUSE", events[0].Action)
	require.True(t, events[0].Degraded)
	require.Empty(t, f.flattened)
}

func TestTotalAlertsEndNextDayOrOnSettingsChange(t *testing.T) {
	f := newRiskFixture(t, store.ControlStrategy)
	f.lossPoints()
	f.totalRules(lossRule("0.05", risksettings.ActionAlert))
	f.run()
	require.Len(t, f.totalEvents(true), 1)
	require.Empty(t, f.logical().PauseReason, "只告警不暂停")

	f.totalRules(lossRule("0.05", risksettings.ActionAlert))
	require.Len(t, f.totalEvents(true), 1, "设置没变不结束")
	f.totalRules(lossRule("0.06", risksettings.ActionAlert))
	require.Empty(t, f.totalEvents(true))
	require.Equal(t, store.RiskReleaseSettings, f.totalEvents(false)[0].ReleaseSource)

	f.run()
	require.Len(t, f.totalEvents(true), 1, "按新上限重新判断")
	f.now = clock(t, location(t, "Asia/Shanghai"), "2026-12-22 00:05")
	f.run()
	require.Empty(t, f.totalEvents(true))
	require.Equal(t, store.RiskReleaseDayRoll, f.totalEvents(false)[0].ReleaseSource)
}
