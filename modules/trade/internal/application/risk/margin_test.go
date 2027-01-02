package risk

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	operatorapp "github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	"github.com/mooyang-code/moox/modules/trade/internal/application/risk/margin"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/log"
)

// captureLogger 记下 Warnf/Infof/Warn/Info 写的日志，其余方法沿用原来的默认日志器。
type captureLogger struct {
	log.Logger
	warns []string
	infos []string
}

func (c *captureLogger) Warnf(format string, args ...any) {
	c.warns = append(c.warns, fmt.Sprintf(format, args...))
}
func (c *captureLogger) Infof(format string, args ...any) {
	c.infos = append(c.infos, fmt.Sprintf(format, args...))
}
func (c *captureLogger) Warn(args ...any) { c.warns = append(c.warns, fmt.Sprint(args...)) }
func (c *captureLogger) Info(args ...any) { c.infos = append(c.infos, fmt.Sprint(args...)) }

func captureLogs(t *testing.T) *captureLogger {
	t.Helper()
	original := log.GetDefaultLogger()
	capture := &captureLogger{Logger: original}
	log.Register("default", capture)
	t.Cleanup(func() { log.Register("default", original) })
	return capture
}

type reduceCall struct {
	spaceID, actionID, logicalID string
	ratio                        shared.Decimal
	reason                       string
}

// marginFixture 是一个币安普通账户的实盘组合：持仓 10 个、名义 1000，交易所总权益由参数给。
type marginFixture struct {
	t       *testing.T
	store   *store.Store
	service *Service

	reduces   []reduceCall
	pauses    []string
	collect   []string
	flattened []string
	pending   bool
	// busy 为真时 Reduce 返回“组合忙”（例如有下架清仓在跑）。
	busy bool
	// offset 是监控的时钟相对真实时间的偏移：操作记录的创建时间是数据库的真实时间。
	offset time.Duration
}

const (
	marginSpace   = "space-1"
	marginLogical = "logical-1"
	marginAccount = "account-1"
)

// newMarginFixture 的 rules 是组合覆盖的风控规则 JSON，空串表示没有设置（用内置默认）。
func newMarginFixture(t *testing.T, rules, exchangeEquity string) *marginFixture {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })
	account := store.TradingAccountRecord{
		SpaceID: marginSpace, TradingAccountID: marginAccount, Name: "币安主账户", Exchange: "binance",
		Markets: []string{"spot", "swap"}, ExecutionMode: "LIVE", AccountMode: "BINANCE_STANDARD",
		Environment: "PRODUCTION", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
		CredentialSecretID: "secret-1", LastSyncAt: time.Now().UnixMilli(), SnapshotSourceTime: time.Now().UnixMilli(),
		Snapshot: store.TradingAccountSnapshot{ExchangeEquity: exchangeEquity, Balances: []store.AssetBalance{
			{Wallet: "FUTURES", Asset: "USDT", Total: "100", Available: "100"},
			{Wallet: "SPOT", Asset: "USDT", Total: "9999", Available: "9999"},
		}},
	}
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(account); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: marginSpace, LogicalAccountID: marginLogical, Name: "实盘组合", Environment: "PRODUCTION",
			SettlementAsset: "USDT", PauseReason: "configure",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: marginSpace, LogicalAccountID: marginLogical, TradingAccountID: marginAccount, Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT", Linear: true, ContractValue: "1", ContractValueAsset: "BTC",
			PriceTick: "0.1", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", Status: "TRADING",
		}); err != nil {
			return err
		}
		if err := tx.UpsertPosition(store.PositionRecord{
			SpaceID: marginSpace, TradingAccountID: marginAccount, MarketType: "swap", ExchangeSymbol: "BTCUSDT", PositionSide: "NET",
			SignedQuantity: "10", EntryPrice: "100", MarkPrice: "100", Leverage: "5", MarginMode: "CROSS", UnrealizedPnL: "0", ExchangeUpdatedAt: 1,
		}); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount(marginSpace, marginLogical)
	}))
	f := &marginFixture{t: t, store: tradeStore}
	f.service = f.newService()
	if rules != "" {
		f.setRules(rules)
	}
	return f
}

func (f *marginFixture) newService() *Service {
	now := func() time.Time { return time.Now().Add(f.offset) }
	service := &Service{
		Store: f.store, Now: now,
		Flatten: func(_ context.Context, _, actionID, logicalAccountID, _, reason string) error {
			f.flattened = append(f.flattened, actionID+"|"+logicalAccountID+"|"+reason)
			return nil
		},
		CancelOpenings: func(context.Context, string, string) error { return nil },
	}
	service.Margin = &margin.Service{
		Store: f.store, Now: now,
		Reduce: func(_ context.Context, spaceID, actionID, logicalID string, ratio shared.Decimal, pause store.Pause) (store.OperatorActionRecord, error) {
			if f.busy {
				return store.OperatorActionRecord{}, operatorapp.ErrLogicalAccountBusy
			}
			f.reduces = append(f.reduces, reduceCall{spaceID, actionID, logicalID, ratio, pause.Reason})
			// 和真实的 REDUCE 一样：先暂停组合（自主下单组合不暂停）、写下操作记录。
			var record store.OperatorActionRecord
			err := f.store.Transaction(context.Background(), func(tx *store.Tx) error {
				logical, err := tx.GetLogicalAccount(spaceID, logicalID)
				if err != nil {
					return err
				}
				if logical.ControlMode != "MANUAL" {
					if err := tx.PauseLogicalAccount(spaceID, logicalID, pause); err != nil {
						return err
					}
				}
				created := f.service.now().UTC()
				var ensureErr error
				record, _, ensureErr = tx.EnsureOperatorAction(store.OperatorActionRecord{
					SpaceID: spaceID, ActionID: actionID, LogicalAccountID: logicalID, ActionType: "REDUCE",
					Source:      store.ActionSourceMargin,
					Reason:      pause.Reason,
					RequestJSON: `{"logical_account_id":"logical-1","reduce_ratio":"` + ratio.String() + `"}`, Status: "RUNNING",
					CreatedAt: created, UpdatedAt: created,
				})
				return ensureErr
			})
			return record, err
		},
		Pause: func(_ context.Context, spaceID, logicalID string, expected, pause store.Pause) (bool, error) {
			var paused bool
			err := f.store.Transaction(context.Background(), func(tx *store.Tx) error {
				var pauseErr error
				paused, pauseErr = tx.PauseLogicalAccountIf(spaceID, logicalID, expected, pause)
				return pauseErr
			})
			if paused {
				f.pauses = append(f.pauses, pause.Reason)
			}
			return paused, err
		},
		Collect: func(_ context.Context, _, logicalID, actionID string, accounts []store.TradingAccountRecord) (bool, error) {
			f.collect = append(f.collect, logicalID+"|"+actionID+"|"+accounts[0].TradingAccountID)
			return f.pending, nil
		},
	}
	return service
}

// restart 模拟 Trade 重启：新的服务实例，没有任何内存状态，只剩库里的东西。
func (f *marginFixture) restart() {
	now := f.service.Now
	f.service = f.newService()
	f.service.Now, f.service.Margin.Now = now, now
}

func (f *marginFixture) setClock(now func() time.Time) {
	f.service.Now, f.service.Margin.Now = now, now
}

func (f *marginFixture) setRules(rules string) {
	f.t.Helper()
	require.NoError(f.t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PutRiskSettings(store.RiskSettingsRecord{SpaceID: marginSpace, LogicalAccountID: marginLogical, RulesJSON: rules})
	}))
}

func (f *marginFixture) run() {
	f.t.Helper()
	require.NoError(f.t, f.service.RunMargin(context.Background()))
}

func (f *marginFixture) exec(statement string, args ...any) {
	f.t.Helper()
	require.NoError(f.t, f.store.DBForTest().Exec(statement, args...).Error)
}

// advance 把监控的时钟往后拨，同时刷新账户快照时间（快照太旧不判断）。
func (f *marginFixture) advance(d time.Duration) {
	f.t.Helper()
	f.offset += d
	f.exec(`UPDATE t_trading_accounts SET c_last_sync_at = ?`, time.Now().Add(f.offset).UnixMilli())
}

func (f *marginFixture) logical() store.LogicalAccountRecord {
	f.t.Helper()
	record, err := f.store.GetLogicalAccount(context.Background(), marginSpace, marginLogical)
	require.NoError(f.t, err)
	return record
}

func (f *marginFixture) events(activeOnly bool) []store.RiskEventRecord {
	f.t.Helper()
	events, err := f.store.ListRiskEvents(context.Background(), store.RiskEventQuery{SpaceID: marginSpace, LogicalAccountID: marginLogical, ActiveOnly: activeOnly})
	require.NoError(f.t, err)
	return events
}

func (f *marginFixture) release() {
	f.t.Helper()
	var ids []string
	for _, event := range f.events(true) {
		ids = append(ids, event.EventID)
	}
	require.NoError(f.t, f.service.Release(context.Background(), marginSpace, marginLogical, ids, "确认安全"))
}

// resume 模拟用户恢复组合：同一事务解除全部记录并恢复，记下恢复时间和已确认的风控动作号。
func (f *marginFixture) resume() {
	f.t.Helper()
	require.NoError(f.t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		events, err := tx.ListRiskEvents(store.RiskEventQuery{SpaceID: marginSpace, LogicalAccountID: marginLogical, ActiveOnly: true})
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(events))
		for _, event := range events {
			ids = append(ids, event.EventID)
		}
		if _, err := tx.ReleaseRiskEvents(marginSpace, marginLogical, ids, store.RiskReleaseUser, "恢复自动执行", f.service.now().UnixMilli()); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount(marginSpace, marginLogical)
	}))
}

func (f *marginFixture) completeReduces() {
	f.t.Helper()
	f.exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`)
}

// 触发：写触发记录、暂停组合、发起默认 10% 的减仓；动作号带风控前缀，暂停原因是固定文字（不带比值），算保证金风控的暂停。
func TestMarginBreachRecordsReducesAndPausesOnce(t *testing.T) {
	f := newMarginFixture(t, "", "400") // 总权益 400 ÷ 名义 1000 = 0.4 ≤ 0.5
	f.run()

	events := f.events(true)
	require.Len(t, events, 1)
	require.Equal(t, "margin_ratio", events[0].Rule)
	require.Equal(t, "PAUSE_REDUCE", events[0].Action)
	require.Equal(t, "0.5", events[0].Limit)
	require.Equal(t, "0.4", events[0].Observed)
	require.Empty(t, events[0].BaseEquity)

	require.Len(t, f.reduces, 1)
	call := f.reduces[0]
	require.Equal(t, marginSpace, call.spaceID)
	require.Equal(t, marginLogical, call.logicalID)
	require.Contains(t, call.actionID, "margin-logical-1-")
	stored, err := f.store.GetOperatorAction(context.Background(), marginSpace, call.actionID)
	require.NoError(t, err)
	require.Equal(t, store.ActionSourceMargin, stored.Source)
	require.Equal(t, "0.1", call.ratio.String())
	require.Equal(t, store.MarginPause(store.MarginReduced).Reason, call.reason, "暂停原因是固定文字，不带变化的数字")
	require.True(t, f.logical().Pause().Auto(), "风控暂停同时算系统自动暂停")
	require.True(t, f.logical().Pause().Margin())
	restricted, err := f.store.HasRiskRestriction(context.Background(), marginSpace, marginLogical)
	require.NoError(t, err)
	require.True(t, restricted, "限制开仓")

	// 组合已经被暂停、又没有恢复过：下一轮不再触发（不会每个周期再减 10%），记录也不重复。
	f.run()
	f.run()
	require.Len(t, f.reduces, 1)
	require.Len(t, f.events(false), 1)
}

func TestMarginDoesNotTriggerWhenSafeOrDisabledOrStale(t *testing.T) {
	f := newMarginFixture(t, "", "600") // 0.6 > 0.5
	f.run()
	require.Empty(t, f.reduces)
	require.Empty(t, f.events(false))

	f = newMarginFixture(t, `{"margin_ratio":{"enabled":false}}`, "400")
	f.run()
	require.Empty(t, f.reduces)
	require.Empty(t, f.events(false))

	f = newMarginFixture(t, "", "400")
	f.offset = 10 * time.Minute // 快照太久没更新：数据不可信
	f.run()
	require.Empty(t, f.reduces)
	require.Empty(t, f.events(false))

	f = newMarginFixture(t, `{"margin_ratio":{"enabled":true,"limit":"0.3","action":"PAUSE_REDUCE"}}`, "400") // 0.4 高于配置的 0.3
	f.run()
	require.Empty(t, f.reduces)
}

// 设置读不出来时保证金规则按内置默认照常保护。
func TestMarginUsesBuiltinRulesWhenSettingsAreUnreadable(t *testing.T) {
	f := newMarginFixture(t, `{"unknown":{"enabled":true}}`, "400")
	f.run()
	require.Len(t, f.events(true), 1)
	require.Len(t, f.reduces, 1)
}

// 多资产模式下保证金币手工划到合约钱包：合约钱包里结算币只有 100，但总权益够，不能误触发。
func TestMarginDoesNotTriggerOnMultiAssetCollateral(t *testing.T) {
	f := newMarginFixture(t, "", "10100")
	f.run()
	require.Empty(t, f.reduces)
}

// 减仓比例按设置取。
func TestMarginUsesTheConfiguredReduceRatio(t *testing.T) {
	f := newMarginFixture(t, `{"margin_ratio":{"enabled":true,"limit":"0.5","action":"PAUSE_REDUCE","reduce_ratio":"0.3"}}`, "400")
	f.run()
	require.Len(t, f.reduces, 1)
	require.Equal(t, "0.3", f.reduces[0].ratio.String())
}

// 只告警：写记录，不暂停、不减仓、不限制开仓；次日零点自动结束。
func TestMarginAlertOnlyNeitherPausesNorReduces(t *testing.T) {
	f := newMarginFixture(t, `{"margin_ratio":{"enabled":true,"limit":"0.5","action":"ALERT"}}`, "400")
	f.run()
	events := f.events(true)
	require.Len(t, events, 1)
	require.Equal(t, "ALERT", events[0].Action)
	require.Empty(t, f.reduces)
	require.True(t, f.logical().IsActive())
	restricted, err := f.store.HasRiskRestriction(context.Background(), marginSpace, marginLogical)
	require.NoError(t, err)
	require.False(t, restricted)

	f.advance(24 * time.Hour)
	require.NoError(t, f.service.Run(context.Background()))
	require.Empty(t, f.events(true), "当日只告警记录次日结束")
}

// 暂停：写记录并按系统暂停，不减仓。
func TestMarginPauseActionPausesWithoutReducing(t *testing.T) {
	f := newMarginFixture(t, `{"margin_ratio":{"enabled":true,"limit":"0.5","action":"PAUSE"}}`, "400")
	f.run()
	require.Len(t, f.events(true), 1)
	require.Empty(t, f.reduces)
	require.True(t, store.IsRiskPause(f.logical().Pause()))
	require.Equal(t, store.RiskPause("保证金率低于阈值").Reason, f.logical().PauseReason)
}

// 暂停并清仓：发起清仓，不再按比例减仓。
func TestMarginFlattenActionFlattensInsteadOfReducing(t *testing.T) {
	f := newMarginFixture(t, `{"margin_ratio":{"enabled":true,"limit":"0.5","action":"PAUSE_FLATTEN"}}`, "400")
	f.run()
	events := f.events(true)
	require.Len(t, events, 1)
	require.Empty(t, f.reduces)
	require.Equal(t, []string{"risk-" + events[0].EventID + "|logical-1|风控清仓：保证金率"}, f.flattened)
	require.True(t, store.IsRiskPause(f.logical().Pause()))
}

// 本组合别的规则或全部组合要求清仓时不按比例减仓：清仓覆盖减仓，先减仓会占住组合的动作，清仓要等减仓结束。
func TestMarginDoesNotReduceWhileAnotherRecordRequiresFlatten(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.InsertRiskEvent(store.RiskEventRecord{
			SpaceID: marginSpace, EventID: "drawdown-1", LogicalAccountID: marginLogical, Rule: "drawdown",
			Action: "PAUSE_FLATTEN", Limit: "0.2", Observed: "0.25", TriggeredAt: time.Now().UnixMilli(),
		})
	}))
	f.run()
	require.Empty(t, f.reduces)
	require.Equal(t, []string{"risk-drawdown-1|logical-1|风控清仓：最大回撤"}, f.flattened)
	require.Len(t, f.events(true), 2, "保证金记录照写")

	f = newMarginFixture(t, "", "400")
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.InsertRiskTotalEvent(store.RiskTotalEventRecord{
			EventID: "total-1", SpaceID: marginSpace, Environment: "PRODUCTION", SettlementAsset: "USDT", Rule: "daily_loss_ratio",
			Action: "PAUSE_FLATTEN", Limit: "0.05", Observed: "0.06", TriggeredAt: time.Now().UnixMilli(),
		})
	}))
	f.run()
	require.Empty(t, f.reduces)
	require.Equal(t, []string{"risk-total-1-logical-1|logical-1|风控清仓：全部组合当日亏损比例"}, f.flattened)

	// 不同结算币（USDC）的全部组合清仓记录不抑制 USDT 组合的保证金减仓。
	f = newMarginFixture(t, "", "400")
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.InsertRiskTotalEvent(store.RiskTotalEventRecord{
			EventID: "total-usdc", SpaceID: marginSpace, Environment: "PRODUCTION", SettlementAsset: "USDC", Rule: "daily_loss_ratio",
			Action: "PAUSE_FLATTEN", Limit: "0.05", Observed: "0.06", TriggeredAt: time.Now().UnixMilli(),
		})
	}))
	f.run()
	require.Len(t, f.reduces, 1, "USDC 全部组合清仓记录不得覆盖 USDT 组合的保证金减仓")
	require.Empty(t, f.flattened)
}

// 模拟盘、测试网、账户类型未知的账户不监控。
func TestMarginIgnoresPaperAndUnknownTypeAccounts(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.exec(`UPDATE t_logical_accounts SET c_environment = 'PAPER'`)
	f.run()
	require.Empty(t, f.reduces)
	require.Empty(t, f.events(false))

	f = newMarginFixture(t, "", "400")
	f.exec(`UPDATE t_trading_accounts SET c_account_mode = ''`)
	f.run()
	require.Empty(t, f.reduces, "账户类型还没有检测写入：不监控（只告警一次）")
	statuses, err := f.service.Statuses(context.Background(), StatusQuery{SpaceID: marginSpace})
	require.NoError(t, err)
	require.False(t, statuses[0].MarginApplicable, "账户类型未知：保证金率风控不生效")
}

// 整组清仓、减仓在跑时它们自己会暂停组合，这一轮不叠加；人工单这类动作不挡监控。
func TestMarginSkipsReduceOnlyWhileFlattenOrReduceIsRunning(t *testing.T) {
	create := func(f *marginFixture, id, actionType string) {
		_, _, err := f.store.CreateOperatorAction(context.Background(), store.OperatorActionRecord{
			SpaceID: marginSpace, ActionID: id, LogicalAccountID: marginLogical, ActionType: actionType,
			Reason: "人工", RequestJSON: `{"logical_account_id":"logical-1"}`, Status: "RUNNING",
		})
		require.NoError(t, err)
	}
	for _, actionType := range []string{"FLATTEN", "REDUCE"} {
		f := newMarginFixture(t, "", "400")
		create(f, "manual-"+actionType, actionType)
		f.run()
		require.Empty(t, f.reduces, actionType)
		require.Len(t, f.events(true), 1, "记录照写")
	}
	for _, actionType := range []string{"MANUAL_ORDER", "CANCEL_ORDER"} {
		f := newMarginFixture(t, "", "400")
		create(f, "manual-"+actionType, actionType)
		f.run()
		require.Len(t, f.reduces, 1, actionType+" 不挡保证金率风控")
	}
}

// 有下架清仓在跑时减仓排不进去（返回忙）：组合先停住（减仓待执行），下一轮再试减仓。
func TestMarginPausesFirstWhenTheReduceCannotStart(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.busy = true
	f.run()
	require.Empty(t, f.reduces)
	require.Equal(t, store.MarginPause(store.MarginReducePending).Reason, f.logical().PauseReason, "先暂停时不能写已减仓")
	require.Equal(t, "PAUSED", f.logical().AutomationState())

	f.run()
	require.Empty(t, f.pauses, "记录触发时已经暂停，减仓不再重复暂停")

	f.busy = false
	f.run()
	require.Len(t, f.reduces, 1, "下架清仓结束后，下一轮把减仓补上")
}

// 暂停期间用户人工下单、撤单、清仓会改写暂停原因：比值仍低也不会再自动减一次；用户恢复之后重新监控。
func TestMarginDoesNotReduceAgainAfterTheManualOverrideOfThePauseReason(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	require.Len(t, f.reduces, 1)

	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount(marginSpace, marginLogical, store.UserPause("人工清仓"))
	}))
	f.run()
	require.Len(t, f.reduces, 1, "暂停原因被人工操作改写后不再触发")

	// 用户确认后恢复（第一次减仓早已做完）：比值仍低就再触发。
	f.completeReduces()
	f.resume()
	f.run()
	require.Len(t, f.reduces, 2)
	require.Len(t, f.events(false), 2, "恢复后再次触发写新记录")
}

// 只解除限制、没有恢复自动执行：记录会重新写，但不再自动减仓。
func TestMarginReleaseWithoutResumeRecordsAgainButDoesNotReduce(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	f.completeReduces()
	f.release()
	f.run()
	require.Len(t, f.events(true), 1)
	require.Len(t, f.reduces, 1)
}

// 重启不丢保护：几天前触发过风控减仓、用户已恢复，之后用户人工暂停；Trade 重启（进程内存清零）；价格大跌比值很低：
// “恢复过”记在库里，所以照样触发。
func TestMarginRestartKeepsTheProtectionAfterAnEarlierReduceWasResumed(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	require.Len(t, f.reduces, 1)
	f.completeReduces()
	f.resume()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount(marginSpace, marginLogical, store.UserPause("人工暂停"))
	}))

	f.restart()
	f.run()

	require.Len(t, f.reduces, 2, "重启后照样监控")
}

// 重启不丢待补的减仓：减仓排不进去时先暂停；Trade 重启；下架清仓结束后要把减仓补上，先暂停时的原因不能写“已减仓”。
func TestMarginRestartStillCompletesAPendingReduce(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.busy = true
	f.run()
	require.Empty(t, f.reduces)
	require.Equal(t, store.MarginPause(store.MarginReducePending).Reason, f.logical().PauseReason)
	require.NotContains(t, f.logical().PauseReason, "已暂停并按设置的比例减仓", "减仓还没做，不能说已减仓")
	require.True(t, f.logical().Pause().Margin(), "仍然算保证金风控暂停（关注项照报）")

	f.restart()
	f.busy = false
	f.run()

	require.Len(t, f.reduces, 1, "下架清仓结束后补上减仓")
	require.Equal(t, store.MarginPause(store.MarginReduced).Reason, f.logical().PauseReason, "减仓发出后原因换成已减仓")
}

// 人工暂停的组合照样监控（价格不会因为组合暂停就停下），不覆盖人工原因。
func TestMarginMonitorsManuallyPausedGroups(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount(marginSpace, marginLogical, store.UserPause("人工暂停"))
	}))
	f.run()
	require.Len(t, f.reduces, 1)
}

// “减仓待执行”期间保证金率又回到安全线：减仓不会再做，原因改成“没有减仓、等待确认后恢复”；之后比值再跌破阈值，照样补上减仓。
func TestMarginPendingReasonBecomesUnreducedOnceTheRatioIsSafe(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.busy = true
	f.run()
	require.Equal(t, store.MarginPause(store.MarginReducePending).Reason, f.logical().PauseReason)

	// 比值回到安全线（权益涨到 600，数值 0.6）。
	setEquity := func(equity string) {
		f.exec(`UPDATE t_trading_accounts SET c_snapshot_json = json_set(c_snapshot_json, '$.exchange_equity', ?)`, equity)
	}
	setEquity("600")
	f.busy = false
	f.run()
	require.Empty(t, f.reduces)
	require.Equal(t, store.MarginPause(store.MarginUnreduced).Reason, f.logical().PauseReason)
	require.True(t, f.logical().Pause().Margin(), "仍是保证金风控暂停，关注项照报")
	f.run()
	require.Empty(t, f.reduces, "原因改过之后不再重复处理")

	// 比值又跌破阈值：没有对应的风控减仓，照样补上。
	setEquity("400")
	f.run()
	require.Len(t, f.reduces, 1)
}

// 减仓做完后归集一次：减仓还在跑时不归集；pending 时下一轮再调；账户没就绪不记完成；做完后不再重复。
func TestMarginCollectRunsAfterTheReduceFinishes(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	require.Len(t, f.reduces, 1)
	actionID := f.reduces[0].actionID

	f.run()
	require.Empty(t, f.collect, "减仓还在运行，先不归集")

	f.completeReduces()
	f.exec(`UPDATE t_trading_accounts SET c_ready = 0`)
	f.run()
	require.Empty(t, f.collect, "账户这一分钟没就绪：先不归集")
	f.exec(`UPDATE t_trading_accounts SET c_ready = 1`)

	f.pending = true
	f.run()
	require.Equal(t, []string{"logical-1|" + actionID + "|account-1"}, f.collect, "没就绪那一轮没有记完成，现在补上")
	f.run()
	require.Len(t, f.collect, 2, "归集还没完成，下一轮继续")

	f.pending = false
	f.run()
	require.Len(t, f.collect, 3)
	f.run()
	require.Len(t, f.collect, 3, "归集完成后不再重复")
	require.Len(t, f.reduces, 1, "组合仍是暂停的，不会再次触发")
}

// 归集不看暂停原因文字：风控减仓之后撤单、外部成交、人工下单、手动暂停都会改写暂停原因，归集照常做完。
func TestMarginCollectIgnoresRewrittenPauseReasons(t *testing.T) {
	for name, pause := range map[string]store.Pause{
		"外部订单或成交": store.SystemPause("发现外部订单"),
		"人工下单待核实": store.SystemPause("人工下单结果待核实"),
		"用户撤单":    store.UserPause("人工撤单"),
		"用户手动暂停":  store.UserPause("手动暂停"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newMarginFixture(t, "", "400")
			f.run()
			actionID := f.reduces[0].actionID
			f.completeReduces()
			require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
				return tx.PauseLogicalAccount(marginSpace, marginLogical, pause)
			}))

			f.run()

			require.Equal(t, []string{"logical-1|" + actionID + "|account-1"}, f.collect)
		})
	}
}

// 减仓动作之后组合恢复过：不再为旧动作归集（再次触发会有新的动作号）。
func TestMarginCollectStopsOnceThePortfolioWasResumed(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	f.completeReduces()
	f.resume()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount(marginSpace, marginLogical, store.SystemPause("发现外部订单"))
	}))
	f.exec(`UPDATE t_trading_accounts SET c_snapshot_json = json_set(c_snapshot_json, '$.exchange_equity', '600')`)
	f.restart()

	f.run()

	require.Empty(t, f.collect)
}

// 重启之后（进程内缓存清零）仍会调一次归集：是否已经归集完成由归集实现按引用号查记录得出，监控不靠自己的内存。
func TestMarginCollectAfterARestartAsksTheCollectorAgain(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	f.completeReduces()
	f.run()
	require.Len(t, f.collect, 1)
	f.run()
	require.Len(t, f.collect, 1, "完成之后同一个进程里不再问")

	f.restart()
	f.run()

	require.Len(t, f.collect, 2)
}

// 动作结束超过 24 小时且没有任何归集记录：重启后不再归集（用户这期间手动放进现货钱包的资金不能被划走）。
func TestMarginCollectSkipsOldReduceWithoutRecordsAfterARestart(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	f.completeReduces()
	f.advance(25 * time.Hour)
	f.restart()

	f.run()

	require.Empty(t, f.collect)
}

// 有归集记录的（例如上次没做完的未结划转）不受 24 小时限制，按引用号接着做。
func TestMarginCollectContinuesOldReduceThatHasRecords(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	actionID := f.reduces[0].actionID
	f.completeReduces()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.InsertWalletTransfer(store.WalletTransferRecord{
			SpaceID: marginSpace, TransferID: "transfer-1", TradingAccountID: marginAccount, LogicalAccountID: marginLogical,
			Direction: store.TransferToFutures, Asset: "USDT", Amount: "10", ClientRef: actionID + ":TO_FUTURES:1",
			State: store.TransferStatePending, RequestedAt: time.Now().UnixMilli(),
		})
	}))
	f.advance(25 * time.Hour)
	f.restart()

	f.run()

	require.Equal(t, []string{"logical-1|" + actionID + "|account-1"}, f.collect)
}

// 风控减仓失败或只完成一部分：暂停原因如实改写（不再写“已按比例减仓”），关注项详情带上减仓状态；
// 部分完成时现货卖出所得照常归集。
func TestMarginReduceOutcomeIsReflectedInPauseReasonAndAttention(t *testing.T) {
	for status, want := range map[string]string{
		"FAILED":  store.MarginPause(store.MarginReduceFailed).Reason,
		"PARTIAL": store.MarginPause(store.MarginReducePartial).Reason,
	} {
		t.Run(status, func(t *testing.T) {
			f := newMarginFixture(t, "", "400")
			f.run()
			require.Len(t, f.reduces, 1)
			f.exec(`UPDATE t_operator_actions SET c_status = ? WHERE c_action_id = ?`, status, f.reduces[0].actionID)

			f.run()
			require.Equal(t, want, f.logical().PauseReason)
			require.True(t, f.logical().Pause().Margin(), "仍算保证金风控暂停")
			require.Contains(t, store.MarginAttentionDetail(f.logical().MarginReduceState), "人工处理")
			require.Len(t, f.collect, 1, "减仓结束后照常归集")

			f.run()
			require.Len(t, f.reduces, 1, "改写原因后不会再次自动减仓")
		})
	}
}

// 没就绪的账户这一轮不判断，但快照太久没更新的告警照发。
func TestMarginNotReadyAccountStillWarnsWhenSnapshotIsStale(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.exec(`UPDATE t_trading_accounts SET c_ready = 0, c_last_sync_at = 1`)
	capture := captureLogs(t)
	f.run()
	require.Empty(t, f.reduces)
	require.Len(t, capture.warns, 1)
	require.Contains(t, capture.warns[0], "快照太久没有更新")
}

// 账户类型由交易所检测写入：检测写入之前不监控，写入之后对币安普通账户、统一账户生效。
func TestMarginDetectionWritingTheAccountModeEnablesTheMonitor(t *testing.T) {
	writeMode := func(f *marginFixture, mode string) {
		t.Helper()
		require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
			return tx.SetTradingAccountInspection(marginSpace, marginAccount, "secret-1", mode, `{"account_mode":"`+mode+`"}`)
		}))
		// 账户类型变了会把就绪置为否，会话重建、同步成功后才恢复；这里直接模拟恢复。
		f.exec(`UPDATE t_trading_accounts SET c_ready = 1`)
		f.advance(0)
	}

	// 普通账户：总权益 400 ÷ 持仓名义 1000 = 0.4 ≤ 0.5。
	std := newMarginFixture(t, "", "400")
	std.exec(`UPDATE t_trading_accounts SET c_account_mode = ''`)
	std.run()
	require.Empty(t, std.reduces, "检测还没写入账户类型：不监控")
	writeMode(std, "BINANCE_STANDARD")
	std.run()
	require.Len(t, std.reduces, 1, "检测写入普通账户后监控生效")

	// 统一账户：uniMMR = 总权益 ÷ 维持保证金 = 120 ÷ 100 = 1.2 < 1.5。
	unified := newMarginFixture(t, "", "120")
	unified.exec(`UPDATE t_trading_accounts SET c_account_mode = '', c_snapshot_json = json_set(c_snapshot_json, '$.maintenance_margin', '100')`)
	unified.run()
	require.Empty(t, unified.reduces)
	writeMode(unified, "BINANCE_PORTFOLIO_MARGIN")
	unified.run()
	require.Len(t, unified.reduces, 1, "检测写入统一账户后监控生效，数值是 总权益 ÷ 维持保证金")
	events := unified.events(true)
	require.Len(t, events, 1)
	require.Equal(t, "unified_mmr", events[0].Rule)
	require.Equal(t, "1.2", events[0].Observed)
}

// OKX 实盘永续统一账户：mgnRatio（写在 UniMMR）优先，缺失时自己算；不做普通账户的归集；未就绪不触发。
func TestMarginOKXUnifiedAccountReducesWithoutCollectAndRespectsReadiness(t *testing.T) {
	okx := func(uniMMR string) *marginFixture {
		f := newMarginFixture(t, "", "4200")
		f.exec(`UPDATE t_trading_accounts SET c_exchange = 'okx', c_account_mode = 'OKX_UNIFIED',
			c_snapshot_json = json_set(c_snapshot_json, '$.maintenance_margin', '3000', '$.uni_mmr', ?)`, uniMMR)
		return f
	}
	f := okx("1.36")
	f.run()
	require.Len(t, f.reduces, 1)
	require.True(t, f.logical().Pause().Margin())
	f.completeReduces()
	f.run()
	require.Empty(t, f.collect, "OKX 是单钱包统一账户，不做币安普通账户的现货→合约归集")

	// mgnRatio 缺失时退回折算后有效保证金权益 ÷ 维持保证金（4200 / 3000 = 1.4 < 1.5）。
	fallback := okx("")
	fallback.run()
	require.Len(t, fallback.reduces, 1)

	// 余额待确认导致未就绪时保持不触发。
	awaiting := okx("1.2")
	require.NoError(t, awaiting.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpdateTradingAccountReadiness(marginSpace, marginAccount, false, time.Now().UnixMilli(), "awaiting balance confirmation")
	}))
	awaiting.run()
	require.Empty(t, awaiting.reduces, "未就绪不得触发风控减仓")
	require.Empty(t, awaiting.events(false))
}

// OKX 账户类型还没有检测写入时：不监控，只告警一次；写入 OKX_UNIFIED 后立即生效。
func TestMarginOKXUnknownAccountModeWarnsOnce(t *testing.T) {
	f := newMarginFixture(t, "", "4200")
	f.exec(`UPDATE t_trading_accounts SET c_exchange = 'okx', c_account_mode = '',
		c_snapshot_json = json_set(c_snapshot_json, '$.maintenance_margin', '3000', '$.uni_mmr', '1.36')`)
	capture := captureLogs(t)
	f.run()
	f.run()
	require.Empty(t, f.reduces)
	require.Len(t, capture.warns, 1, "只告警一次")
	require.Contains(t, capture.warns[0], "账户类型")

	f.exec(`UPDATE t_trading_accounts SET c_account_mode = 'OKX_UNIFIED'`)
	f.run()
	require.Len(t, f.reduces, 1)
}

// 自主下单组合没有恢复这一步：减仓不暂停、不改写暂停原因；上一次风控减仓结束后比值仍低，照样再减一次。
func TestMarginManualGroupReducesAgainOnceTheLastReduceFinished(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.exec(`UPDATE t_logical_accounts SET c_control_mode = 'MANUAL', c_pause_reason = '', c_pause_source = '', c_margin_reduce_state = ''`)
	setEquity := func(equity string) {
		f.exec(`UPDATE t_trading_accounts SET c_snapshot_json = json_set(c_snapshot_json, '$.exchange_equity', ?)`, equity)
	}

	f.run()
	require.Len(t, f.reduces, 1)
	require.Empty(t, f.logical().PauseReason, "自主下单组合减仓不写入暂停原因")

	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 1, "上一次风控减仓还在跑，不叠加")

	// 减仓做完、比值回到安全线（600 ÷ 1000 = 0.6）：不再减。
	f.completeReduces()
	setEquity("600")
	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 1)

	// 比值再次跌破阈值：不需要恢复，照样再减一次，动作号是新的；记录还没解除，不重复写。
	setEquity("400")
	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 2)
	require.NotEqual(t, f.reduces[0].actionID, f.reduces[1].actionID)
	require.Empty(t, f.pauses, "自主下单组合不暂停")
	require.Empty(t, f.logical().PauseReason)
	require.Len(t, f.events(false), 1)

	// 这一次一笔都没减（持仓太小）：一小时内不再发起，过后再试。
	f.exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED', c_result_json = '{}'`)
	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 2)
	f.advance(time.Hour)
	f.run()
	require.Len(t, f.reduces, 3)
}

// 自主下单组合碰上下架清仓占锁、减仓排不进去时不暂停，关注项扫描报不到（没有动作记录），必须用 Warn 留痕。
func TestMarginManualGroupBehindADelistFlattenLeavesAWarnTrace(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.exec(`UPDATE t_logical_accounts SET c_control_mode = 'MANUAL', c_pause_reason = '', c_pause_source = '', c_margin_reduce_state = ''`)
	f.busy = true
	f.run()
	capture := captureLogs(t)
	f.advance(time.Minute)
	f.run()
	require.Empty(t, f.reduces, "下架清仓占锁，减仓排不进去")
	require.Empty(t, f.pauses, "自主下单组合不暂停")
	require.Empty(t, f.logical().PauseReason)
	require.Len(t, capture.warns, 1)
	require.Contains(t, capture.warns[0], "推迟")
	require.Empty(t, capture.infos)

	f.busy = false
	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 1, "下架清仓结束后，下一轮把减仓补上")
}

// 已经按保证金率风控暂停为减仓待执行的组合，后续轮次下架清仓仍占着锁：有 margin_ratio_low 托底，用 Info 记进展即可。
func TestMarginPendingGroupBehindADelistFlattenLogsInfo(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.busy = true
	f.run()
	require.Equal(t, store.MarginPause(store.MarginReducePending).Reason, f.logical().PauseReason, "第一轮已经暂停为减仓待执行")

	capture := captureLogs(t)
	f.advance(time.Minute)
	f.run()
	require.Empty(t, f.reduces, "下架清仓仍占着锁")
	require.Empty(t, capture.warns, "已经暂停且关注项持续上报，不需要每分钟都 Warn")
	require.Len(t, capture.infos, 1)
	require.Contains(t, capture.infos[0], "推迟")
}

// 并发暂停竞态：读到组合时还在自动执行，减仓排不进去要先暂停时组合已被别处改写了暂停状态：
// 条件更新失败不能悄悄返回，落到忙日志分支，且用 Warn。
func TestMarginConcurrentPauseRaceStillLogs(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount(marginSpace, marginLogical, store.UserPause("并发：用户在风控动手前手动暂停"))
	}))
	stale := f.logical()
	stale.PauseSource, stale.PauseReason, stale.MarginReduceState = "", "", ""
	require.True(t, stale.IsActive(), "模拟读到的是暂停之前的快照")

	f.busy = true
	capture := captureLogs(t)
	require.NoError(t, f.service.Margin.Deleverage(context.Background(), stale, shared.MustDecimal("0.1"), "数值 0.4"))

	require.Empty(t, f.reduces)
	require.Empty(t, f.pauses, "期望状态和实际不匹配，不会再暂停一次")
	require.Equal(t, "并发：用户在风控动手前手动暂停", f.logical().PauseReason, "不覆盖已有的暂停原因")
	require.Len(t, capture.warns, 1)
	require.Contains(t, capture.warns[0], "推迟")
	require.Empty(t, capture.infos)
}

// 同秒甚至同毫秒内快速恢复后，保证金风控照样能再次减仓；恢复时记下动作号，重启后仍准确。
func TestMarginRapidResumeStillTriggersReduce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
	}{
		{name: "同秒内200ms快速恢复", delay: 200 * time.Millisecond},
		{name: "同毫秒0ms快速恢复", delay: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMarginFixture(t, "", "400")
			current := time.Date(2026, 6, 1, 10, 0, 0, 100*int(time.Millisecond), time.UTC)
			f.setClock(func() time.Time { return current })
			sync := func() { f.exec(`UPDATE t_trading_accounts SET c_last_sync_at = ?`, current.UnixMilli()) }
			sync()

			f.run()
			require.Len(t, f.reduces, 1)
			firstActionID := f.reduces[0].actionID
			f.completeReduces()

			current = current.Add(tc.delay)
			f.resume()
			require.Equal(t, firstActionID, f.logical().AckedMarginActionID)
			f.restart()

			// 稍微推进 1ms 确保新动作号不同，保证金率仍低于阈值时必须再次触发减仓。
			current = current.Add(time.Millisecond)
			sync()
			f.run()
			require.Len(t, f.reduces, 2, "同秒/同毫秒恢复后风控必须重新生效，不能永久失效")
			require.NotEqual(t, firstActionID, f.reduces[1].actionID)
		})
	}
}

// 时钟回拨让新动作时间早于上次恢复时间时，仍按动作号判断是否已确认，新动作不会被误判为已确认。
func TestMarginClockRollbackDoesNotFalselyAcknowledge(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	current := base
	f.setClock(func() time.Time { return current })
	sync := func() { f.exec(`UPDATE t_trading_accounts SET c_last_sync_at = ?`, current.UnixMilli()) }
	sync()

	f.run()
	require.Len(t, f.reduces, 1)
	firstID := f.reduces[0].actionID
	f.completeReduces()
	current = base.Add(5 * time.Minute)
	f.resume()

	// 时钟回拨 2 分钟：第二笔风控减仓的创建时间早于恢复时间。
	current = base.Add(3 * time.Minute)
	sync()
	f.run()
	require.Len(t, f.reduces, 2)
	secondID := f.reduces[1].actionID
	f.completeReduces()

	last, err := f.store.LastMarginReduceAction(context.Background(), marginSpace, marginLogical)
	require.NoError(t, err)
	require.NotNil(t, last)
	require.Equal(t, secondID, last.ActionID)
	require.Equal(t, firstID, f.logical().AckedMarginActionID)

	// 重启后仍为第二笔未确认减仓归集，也不再次发起减仓。
	f.restart()
	f.run()
	require.Len(t, f.reduces, 2, "未恢复前不得因时钟回拨再次减仓")
	require.Equal(t, []string{"logical-1|" + secondID + "|account-1"}, f.collect)
}

// 告警与状态：策略组合因保证金减仓暂停时记录不重复列出；自主下单组合照列；保证金规则不看权益点。
func TestMarginAttentionAndStatus(t *testing.T) {
	f := newMarginFixture(t, "", "400")
	f.run()
	now := f.service.now()
	breached, unreadable, err := f.service.Attention(context.Background(), now)
	require.NoError(t, err)
	require.Empty(t, breached, "带减仓状态的 margin_ratio_low 已经在报")
	require.Empty(t, unreadable)

	statuses, err := f.service.Statuses(context.Background(), StatusQuery{SpaceID: marginSpace})
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.True(t, statuses[0].Restricted)
	require.True(t, statuses[0].MarginApplicable)
	var found bool
	for _, rule := range statuses[0].Rules {
		if rule.Effective.Rule == risksettings.RuleMarginRatio {
			found = true
			require.NotNil(t, rule.Readings.Current)
			require.Equal(t, "0.4", rule.Readings.Current.Value.String())
		}
	}
	require.True(t, found)
	require.Equal(t, "保证金率低于阈值，限制开仓", RestrictionReason(f.events(true), nil))

	// 用户把暂停改成人工后，记录照列。
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount(marginSpace, marginLogical, store.UserPause("人工暂停"))
	}))
	breached, _, err = f.service.Attention(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, []string{"实盘组合：保证金率低于阈值（已限制开仓，按设置减仓）"}, breached)

	// 下单前上限读不出来要上报。
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PutRiskSettings(store.RiskSettingsRecord{
			SpaceID: marginSpace, RulesJSON: `{}`, LimitsJSON: `{"max_leverage":"0"}`,
		})
	}))
	_, unreadable, err = f.service.Attention(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, []string{"实盘组合：风控设置读不出来"}, unreadable)
}
