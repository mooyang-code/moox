package marginmonitor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	operatorapp "github.com/mooyang-code/moox/modules/trade/internal/application/operator"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/httpclient"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/okx"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/log"
)

// captureLogger 记下 Warnf/Infof 写的日志，其余方法沿用原来的默认日志器。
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

func captureLogs(t *testing.T) *captureLogger {
	t.Helper()
	original := log.GetDefaultLogger()
	capture := &captureLogger{Logger: original}
	log.Register("default", capture)
	t.Cleanup(func() { log.Register("default", original) })
	return capture
}

func defaults(t *testing.T) fundsettings.Settings {
	t.Helper()
	settings, _, err := fundsettings.ParseLenient("")
	require.NoError(t, err)
	return settings
}

// standardAccount 是币安普通账户：交易所总权益（合约接口的 totalMarginBalance）写在 ExchangeEquity 里。
func standardAccount(exchangeEquity string) store.TradingAccountRecord {
	return store.TradingAccountRecord{
		TradingAccountID: "std", Name: "std", Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "LIVE",
		AccountMode: "BINANCE_STANDARD", Environment: "PRODUCTION", SettlementAsset: "USDT", Status: "ENABLED", Ready: true,
		Snapshot: store.TradingAccountSnapshot{ExchangeEquity: exchangeEquity, Balances: []store.AssetBalance{
			{Wallet: "FUTURES", Asset: "USDT", Total: "100", Available: "100"},
			{Wallet: "SPOT", Asset: "USDT", Total: "9999", Available: "9999"},
		}},
	}
}

func position(quantity, mark string) store.PositionRecord {
	return store.PositionRecord{MarketType: "swap", ExchangeSymbol: "BTCUSDT", SignedQuantity: quantity, MarkPrice: mark, EntryPrice: "1"}
}

// 普通账户：总权益 ÷ 持仓名义，等于阈值也触发（不高于）。
func TestEvaluateStandardAccountTriggersAtOrBelowThreshold(t *testing.T) {
	settings := defaults(t)                                                           // 阈值 0.5
	positions := []store.PositionRecord{position("10", "100"), position("-5", "100")} // 名义 1500

	reading, ok := Evaluate(standardAccount("750"), positions, settings)
	require.True(t, ok)
	require.False(t, reading.Unified)
	require.Equal(t, "0.5", reading.Value.String())
	require.True(t, reading.Triggered, "等于阈值触发")

	reading, ok = Evaluate(standardAccount("750.01"), positions, settings)
	require.True(t, ok)
	require.False(t, reading.Triggered, "略高于阈值不触发")

	// 没有标记价时用开仓均价算名义。
	noMark := store.PositionRecord{MarketType: "swap", SignedQuantity: "10", EntryPrice: "100"}
	reading, _ = Evaluate(standardAccount("400"), []store.PositionRecord{noMark}, settings)
	require.Equal(t, "0.4", reading.Value.String())
}

// 多资产模式：保证金币（BNB、USDC 等）手工划到合约钱包后，总权益里已经包含它们，分子不能只看钱包里的结算币。
// 合约钱包 USDT 只有 100，但总权益 10100、持仓名义 300：比值远高于阈值，不能误触发。
func TestEvaluateStandardAccountCountsMultiAssetCollateral(t *testing.T) {
	reading, ok := Evaluate(standardAccount("10100"), []store.PositionRecord{position("3", "100")}, defaults(t))
	require.True(t, ok)
	require.False(t, reading.Triggered)
	require.Greater(t, reading.Value.Float64(), 30.0)
}

// 数据缺失不触发：没有持仓、没有总权益、没有维持保证金。
func TestEvaluateWithMissingDataDoesNotTrigger(t *testing.T) {
	settings := defaults(t)
	_, ok := Evaluate(standardAccount("1"), nil, settings)
	require.False(t, ok, "没有持仓：分母为零")
	_, ok = Evaluate(standardAccount("1"), []store.PositionRecord{position("0", "100")}, settings)
	require.False(t, ok)
	_, ok = Evaluate(standardAccount(""), []store.PositionRecord{position("10", "100")}, settings)
	require.False(t, ok, "总权益没填：不能凭空判断，也不拿现货快照的权益兜底")

	unified := standardAccount("1000")
	unified.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	_, ok = Evaluate(unified, nil, settings)
	require.False(t, ok, "维持保证金为零（或还没有数据）不触发")
}

// 统一账户：uniMMR 低于阈值才触发，等于阈值不触发。
func TestEvaluateUnifiedAccountTriggersOnlyBelowThreshold(t *testing.T) {
	settings := defaults(t) // 阈值 1.5
	account := standardAccount("")
	account.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	account.Snapshot.MaintenanceMargin = "100"

	for equity, want := range map[string]bool{"149.99": true, "150": false, "151": false} {
		account.Snapshot.ExchangeEquity = equity
		reading, ok := Evaluate(account, nil, settings)
		require.True(t, ok)
		require.True(t, reading.Unified)
		require.Equal(t, want, reading.Triggered, equity)
	}
}

// 交易所给了 uniMMR 就直接用它比阈值（分子计入抵押率并扣掉挂单浮亏），不用自己算的值：
// 自己算 accountEquity ÷ accountMaintMargin = 2.0 看着安全，交易所的 uniMMR 是 1.4（有挂单浮亏）就要触发。
func TestEvaluateUnifiedAccountPrefersTheExchangeUniMMR(t *testing.T) {
	settings := defaults(t) // 阈值 1.5
	account := standardAccount("200")
	account.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	account.Snapshot.MaintenanceMargin = "100"

	account.Snapshot.UniMMR = "1.4"
	reading, ok := Evaluate(account, nil, settings)
	require.True(t, ok)
	require.True(t, reading.FromUniMMR)
	require.Equal(t, "1.4", reading.Value.String())
	require.Equal(t, "2", reading.Computed.String(), "自己算的值也留着，写日志对照")
	require.True(t, reading.Triggered)

	// 交易所没给 uniMMR 才退回自己算。
	account.Snapshot.UniMMR = ""
	reading, ok = Evaluate(account, nil, settings)
	require.True(t, ok)
	require.False(t, reading.FromUniMMR)
	require.Equal(t, "2", reading.Value.String())
	require.False(t, reading.Triggered)

	// 只有 uniMMR（总权益、维持保证金都没填）也能判断。
	only := standardAccount("")
	only.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	only.Snapshot.UniMMR = "1.2"
	reading, ok = Evaluate(only, nil, settings)
	require.True(t, ok)
	require.True(t, reading.Triggered)
	require.Contains(t, reading.Describe(), "交易所的 uniMMR")
}

func TestEvaluateUsesTheConfiguredThresholds(t *testing.T) {
	settings, _, err := fundsettings.ParseLenient(`{"margin_ratio_threshold":"0.3","unified_mmr_threshold":"2"}`)
	require.NoError(t, err)
	reading, _ := Evaluate(standardAccount("750"), []store.PositionRecord{position("15", "100")}, settings)
	require.False(t, reading.Triggered, "0.5 高于配置的阈值 0.3")
	unified := standardAccount("180")
	unified.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	unified.Snapshot.MaintenanceMargin = "100"
	reading, _ = Evaluate(unified, nil, settings)
	require.True(t, reading.Triggered, "1.8 低于配置的阈值 2")
}

func TestMonitoredBinanceAndOKXProductionLiveAccountsWithAKnownType(t *testing.T) {
	account := standardAccount("1")
	require.True(t, account.MarginMonitored())
	require.Empty(t, unsupportedNote(account))
	for name, mutate := range map[string]func(*store.TradingAccountRecord){
		"模拟盘":  func(a *store.TradingAccountRecord) { a.ExecutionMode = "PAPER" },
		"测试网":  func(a *store.TradingAccountRecord) { a.Environment = "TESTNET" },
		"已停用":  func(a *store.TradingAccountRecord) { a.Status = "DISABLED" },
		"没有永续": func(a *store.TradingAccountRecord) { a.Markets = []string{"spot"} },
	} {
		changed := account
		mutate(&changed)
		require.False(t, changed.MarginMonitored(), name)
		require.Empty(t, unsupportedNote(changed), name+"：不在监控范围，也不用提示")
	}

	// OKX 统一账户已接入监控；模拟盘/测试网/仅现货仍不监控。
	okxAccount := account
	okxAccount.Exchange, okxAccount.AccountMode = "okx", "OKX_UNIFIED"
	require.True(t, okxAccount.MarginMonitored())
	require.Empty(t, unsupportedNote(okxAccount))
	okxTestnet := okxAccount
	okxTestnet.Environment = "TESTNET"
	require.False(t, okxTestnet.MarginMonitored())
	okxSpotOnly := okxAccount
	okxSpotOnly.Markets = []string{"spot"}
	require.False(t, okxSpotOnly.MarginMonitored())

	// 币安和 OKX 账户类型还没有检测写入时：不监控，说明原因。
	unknown := account
	unknown.AccountMode = ""
	require.False(t, unknown.MarginMonitored())
	require.Contains(t, unsupportedNote(unknown), "账户类型")
	unknownOKX := okxAccount
	unknownOKX.AccountMode = ""
	require.False(t, unknownOKX.MarginMonitored())
	require.Contains(t, unsupportedNote(unknownOKX), "账户类型")
}

// ---- 触发流程 ----

type reduceCall struct {
	spaceID, actionID, logicalID string
	ratio                        shared.Decimal
	reason                       string
}

type fixture struct {
	t       *testing.T
	store   *store.Store
	service *Service
	reduces []reduceCall
	pauses  []string
	collect []string
	pending bool
	// busy 为真时 Reduce 返回“组合忙”（例如有下架清仓在跑）。
	busy bool
	// offset 是监控的时钟相对真实时间的偏移：操作记录的创建时间是数据库的真实时间。
	offset time.Duration
}

// newFixture 建一个币安普通账户的实盘组合，持仓 10 个、名义 1000；exchangeEquity 是交易所总权益。
func newFixture(t *testing.T, fundSettings, exchangeEquity string) *fixture {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })
	account := standardAccount(exchangeEquity)
	account.SpaceID, account.TradingAccountID, account.Name = "space-1", "account-1", "币安主账户"
	account.CredentialSecretID = "secret-1"
	now := time.Now()
	account.LastSyncAt, account.SnapshotSourceTime = now.UnixMilli(), now.UnixMilli()
	account.MarginMode = "CROSS"
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(account); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "实盘组合", Environment: "PRODUCTION", SettlementAsset: "USDT",
			FundSettingsJSON: fundSettings, PauseReason: "configure",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-1", Enabled: true, Priority: 1,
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
			SpaceID: "space-1", TradingAccountID: "account-1", MarketType: "swap", ExchangeSymbol: "BTCUSDT", PositionSide: "NET",
			SignedQuantity: "10", EntryPrice: "100", MarkPrice: "100", Leverage: "5", MarginMode: "CROSS", UnrealizedPnL: "0", ExchangeUpdatedAt: 1,
		}); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))
	f := &fixture{t: t, store: tradeStore}
	f.service = &Service{
		Store: tradeStore, Now: func() time.Time { return time.Now().Add(f.offset) },
		Reduce: func(_ context.Context, spaceID, actionID, logicalID string, ratio shared.Decimal, pause store.Pause) (store.OperatorActionRecord, error) {
			reason := pause.Reason
			if f.busy {
				return store.OperatorActionRecord{}, operatorapp.ErrLogicalAccountBusy
			}
			f.reduces = append(f.reduces, reduceCall{spaceID, actionID, logicalID, ratio, reason})
			// 和真实的 REDUCE 一样：先暂停组合（自主下单组合不暂停）、写下操作记录。
			var record store.OperatorActionRecord
			err := tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
				logical, err := tx.GetLogicalAccount(spaceID, logicalID)
				if err != nil {
					return err
				}
				if logical.ControlMode != "MANUAL" {
					if err := tx.PauseLogicalAccount(spaceID, logicalID, pause); err != nil {
						return err
					}
				}
				now := f.service.now().UTC()
				var ensureErr error
				record, _, ensureErr = tx.EnsureOperatorAction(store.OperatorActionRecord{
					SpaceID: spaceID, ActionID: actionID, LogicalAccountID: logicalID, ActionType: "REDUCE",
					Source:      store.ActionSourceMargin,
					Reason:      reason,
					RequestJSON: `{"logical_account_id":"logical-1","reduce_ratio":"0.1"}`, Status: "RUNNING",
					CreatedAt: now, UpdatedAt: now,
				})
				return ensureErr
			})
			return record, err
		},
		Pause: func(_ context.Context, spaceID, logicalID string, expected, pause store.Pause) (bool, error) {
			var paused bool
			err := tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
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
	return f
}

// restart 模拟 Trade 重启：新的监控实例，没有任何内存状态，只剩库里的东西。
func (f *fixture) restart() {
	old := f.service
	f.service = &Service{Store: old.Store, Now: old.Now, Reduce: old.Reduce, Pause: old.Pause, Collect: old.Collect}
}

func (f *fixture) run() {
	f.t.Helper()
	require.NoError(f.t, f.service.RunAll(context.Background()))
}

// advance 把监控的时钟往后拨，同时刷新账户快照时间（快照太旧不判断）。
func (f *fixture) advance(d time.Duration) {
	f.t.Helper()
	f.offset += d
	require.NoError(f.t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_last_sync_at = ?`, time.Now().Add(f.offset).UnixMilli()).Error)
}

func (f *fixture) logical() store.LogicalAccountRecord {
	f.t.Helper()
	record, err := f.store.GetLogicalAccount(context.Background(), "space-1", "logical-1")
	require.NoError(f.t, err)
	return record
}

// 触发：暂停组合、发起默认 10% 的减仓，动作号带风控前缀；暂停原因是固定文字（不带比值），算保证金风控的暂停。
func TestRunTriggersReduceAndPausesOnce(t *testing.T) {
	f := newFixture(t, "", "400") // 总权益 400 ÷ 名义 1000 = 0.4 ≤ 0.5
	f.run()

	require.Len(t, f.reduces, 1)
	call := f.reduces[0]
	require.Equal(t, "space-1", call.spaceID)
	require.Equal(t, "logical-1", call.logicalID)
	require.Contains(t, call.actionID, "margin-logical-1-")
	stored, err := f.store.GetOperatorAction(context.Background(), "space-1", call.actionID)
	require.NoError(t, err)
	require.Equal(t, store.ActionSourceMargin, stored.Source)
	require.Equal(t, "0.1", call.ratio.String())
	require.Equal(t, store.MarginPause(store.MarginReduced).Reason, call.reason, "暂停原因是固定文字，不带变化的数字")
	require.True(t, f.logical().Pause().Auto(), "风控暂停同时算系统自动暂停")
	require.True(t, f.logical().Pause().Margin())

	// 组合已经被暂停、又没有恢复过：下一轮不再触发（不会每个周期再减 10%）。
	f.run()
	f.run()
	require.Len(t, f.reduces, 1)
}

func TestRunDoesNotTriggerWhenSafeOrDisabledOrStale(t *testing.T) {
	f := newFixture(t, "", "600") // 0.6 > 0.5
	f.run()
	require.Empty(t, f.reduces)

	f = newFixture(t, `{"margin_monitor_disabled":true}`, "400")
	f.run()
	require.Empty(t, f.reduces)

	f = newFixture(t, "", "400")
	f.offset = 10 * time.Minute // 快照太久没更新：数据不可信
	f.run()
	require.Empty(t, f.reduces)

	f = newFixture(t, `{"margin_ratio_threshold":"0.3"}`, "400") // 0.4 高于配置的 0.3
	f.run()
	require.Empty(t, f.reduces)
}

// 多资产模式下保证金币手工划到合约钱包：合约钱包里结算币只有 100，但总权益够，不能误触发。
func TestRunDoesNotTriggerOnMultiAssetCollateral(t *testing.T) {
	f := newFixture(t, "", "10100")
	f.run()
	require.Empty(t, f.reduces)
}

// 整组清仓、减仓在跑时它们自己会暂停组合，这一轮不叠加；人工单这类动作不挡监控。
func TestRunSkipsOnlyWhileFlattenOrReduceIsRunning(t *testing.T) {
	create := func(f *fixture, id, actionType string) {
		_, _, err := f.store.CreateOperatorAction(context.Background(), store.OperatorActionRecord{
			SpaceID: "space-1", ActionID: id, LogicalAccountID: "logical-1", ActionType: actionType,
			Reason: "人工", RequestJSON: `{"logical_account_id":"logical-1"}`, Status: "RUNNING",
		})
		require.NoError(t, err)
	}
	for _, actionType := range []string{"FLATTEN", "REDUCE"} {
		f := newFixture(t, "", "400")
		create(f, "manual-"+actionType, actionType)
		f.run()
		require.Empty(t, f.reduces, actionType)
	}
	for _, actionType := range []string{"MANUAL_ORDER", "CANCEL_ORDER"} {
		f := newFixture(t, "", "400")
		create(f, "manual-"+actionType, actionType)
		f.run()
		require.Len(t, f.reduces, 1, actionType+" 不挡保证金率监控")
	}
}

// 有下架清仓在跑时减仓排不进去（返回忙）：先把组合暂停停住并告警，下一轮再试减仓；组合已经暂停了就不重复暂停。
func TestRunPausesFirstWhenTheReduceCannotStart(t *testing.T) {
	f := newFixture(t, "", "400")
	f.busy = true
	f.run()
	require.Empty(t, f.reduces)
	require.Equal(t, []string{store.MarginPause(store.MarginReducePending).Reason}, f.pauses, "先暂停时不能写已减仓")
	require.Equal(t, "PAUSED", f.logical().AutomationState())

	f.run()
	require.Len(t, f.pauses, 1, "已经暂停，不重复暂停")

	f.busy = false
	f.run()
	require.Len(t, f.reduces, 1, "下架清仓结束后，下一轮把减仓补上")
}

// resume 模拟用户恢复组合：通过 store.Tx.ResumeLogicalAccount 原子写入毫秒恢复时间和已确认的风控动作号。
func (f *fixture) resume() {
	f.t.Helper()
	f.resumeAt(f.service.now().Add(5 * time.Second))
}

func (f *fixture) resumeAt(_ time.Time) {
	f.t.Helper()
	require.NoError(f.t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))
}

// 暂停期间用户人工下单、撤单、清仓会改写暂停原因：比值仍低也不会再自动减一次；用户恢复之后重新监控。
func TestRunDoesNotReduceAgainAfterTheManualOverrideOfThePauseReason(t *testing.T) {
	f := newFixture(t, "", "400")
	f.run()
	require.Len(t, f.reduces, 1)

	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount("space-1", "logical-1", store.UserPause("人工清仓"))
	}))
	f.run()
	require.Len(t, f.reduces, 1, "暂停原因被人工操作改写后不再触发")

	// 用户确认后恢复（第一次减仓早已做完）：比值仍低就再触发。
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	f.resume()
	f.run()
	require.Len(t, f.reduces, 2)
}

// 重启不丢保护（M1）：几天前触发过风控减仓、用户已恢复，之后用户人工暂停；Trade 重启（监控的进程内存清零）；价格大跌比值很低：
// “恢复过”记在库里，所以照样触发，不能因为历史上有过风控减仓就漏掉。
func TestRestartKeepsTheProtectionAfterAnEarlierMarginReduceWasResumed(t *testing.T) {
	f := newFixture(t, "", "400")
	f.run()
	require.Len(t, f.reduces, 1)
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	f.resume()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount("space-1", "logical-1", store.UserPause("人工暂停"))
	}))

	f.restart()
	f.run()

	require.Len(t, f.reduces, 2, "重启后照样监控")
}

// 重启不丢待补的减仓（M2）：有下架清仓在跑，减仓排不进去，先暂停；Trade 重启；下架清仓结束后要把减仓补上，
// 而且先暂停时的原因不能写“已减仓”（用户会以为已经减过）。
func TestRestartStillCompletesAReduceThatWasPendingBehindADelistFlatten(t *testing.T) {
	f := newFixture(t, "", "400")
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

// 人工暂停的组合照样监控（价格不会因为组合暂停就停下）。
func TestRunMonitorsManuallyPausedGroups(t *testing.T) {
	f := newFixture(t, "", "400")
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount("space-1", "logical-1", store.UserPause("人工暂停"))
	}))
	f.run()
	require.Len(t, f.reduces, 1)
}

// 模拟盘、OKX、账户类型未知的账户不监控。
func TestRunIgnoresPaperOkxAndUnknownTypeAccounts(t *testing.T) {
	f := newFixture(t, "", "400")
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_environment = 'PAPER'`).Error)
	f.run()
	require.Empty(t, f.reduces)

	f = newFixture(t, "", "400")
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_account_mode = ''`).Error)
	f.run()
	require.Empty(t, f.reduces, "账户类型还没有检测写入：不监控（只告警一次）")
}

// 减仓做完后归集一次：减仓还在跑时不归集；pending 时下一轮再调；账户没就绪不记完成；做完后不再重复。
func TestCollectRunsAfterTheReduceFinishes(t *testing.T) {
	f := newFixture(t, "", "400")
	f.run()
	require.Len(t, f.reduces, 1)
	actionID := f.reduces[0].actionID

	f.run()
	require.Empty(t, f.collect, "减仓还在运行，先不归集")

	complete := func(status string) {
		require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = ? WHERE c_action_id = ?`, status, actionID).Error)
	}
	complete("COMPLETED")

	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_ready = 0`).Error)
	f.run()
	require.Empty(t, f.collect, "账户这一分钟没就绪：先不归集")
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_ready = 1`).Error)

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
func TestCollectIgnoresRewrittenPauseReasons(t *testing.T) {
	for name, pause := range map[string]store.Pause{
		"外部订单或成交": store.SystemPause("发现外部订单"),
		"人工下单待核实": store.SystemPause("人工下单结果待核实"),
		"用户撤单":    store.UserPause("人工撤单"),
		"用户手动暂停":  store.UserPause("手动暂停"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "", "400")
			f.run()
			actionID := f.reduces[0].actionID
			require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
			require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
				return tx.PauseLogicalAccount("space-1", "logical-1", pause)
			}))

			f.run()

			require.Equal(t, []string{"logical-1|" + actionID + "|account-1"}, f.collect)
		})
	}
}

// 减仓动作之后组合恢复过：不再为旧动作归集（再次触发会有新的动作号）。
func TestCollectStopsOnceThePortfolioWasResumed(t *testing.T) {
	f := newFixture(t, "", "400")
	f.run()
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	f.resume()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount("space-1", "logical-1", store.SystemPause("发现外部订单"))
	}))
	f.restart()

	f.run()

	require.Empty(t, f.collect)
}

// 重启之后（进程内缓存清零）仍会调一次归集：是否已经归集完成由归集实现按引用号查记录得出，监控不靠自己的内存。
func TestCollectAfterARestartAsksTheCollectorAgain(t *testing.T) {
	f := newFixture(t, "", "400")
	f.run()
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	f.run()
	require.Len(t, f.collect, 1)
	f.run()
	require.Len(t, f.collect, 1, "完成之后同一个进程里不再问")

	f.restart()
	f.run()

	require.Len(t, f.collect, 2)
}

// 动作结束超过 24 小时且没有任何归集记录：重启后不再归集（用户这期间手动放进现货钱包的资金不能被划走）。
func TestCollectSkipsOldReduceWithoutRecordsAfterARestart(t *testing.T) {
	f := newFixture(t, "", "400")
	f.run()
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	f.advance(25 * time.Hour)
	f.restart()

	f.run()

	require.Empty(t, f.collect)
}

// 有归集记录的（例如上次没做完的未结划转）不受 24 小时限制，按引用号接着做。
func TestCollectContinuesOldReduceThatHasRecords(t *testing.T) {
	f := newFixture(t, "", "400")
	f.run()
	actionID := f.reduces[0].actionID
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.InsertWalletTransfer(store.WalletTransferRecord{
			SpaceID: "space-1", TransferID: "transfer-1", TradingAccountID: "account-1", LogicalAccountID: "logical-1",
			Direction: store.TransferToFutures, Asset: "USDT", Amount: "10", ClientRef: actionID + ":TO_FUTURES:1",
			State: store.TransferStatePending, RequestedAt: time.Now().UnixMilli(),
		})
	}))
	f.advance(25 * time.Hour)
	f.restart()

	f.run()

	require.Equal(t, []string{"logical-1|" + actionID + "|account-1"}, f.collect)
}

// 账户类型由交易所检测写入（T5）：检测写入之前不监控，写入之后对币安普通账户、统一账户生效。
func TestDetectionWritingTheAccountModeEnablesTheMonitor(t *testing.T) {
	writeMode := func(f *fixture, mode string) {
		t.Helper()
		require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
			return tx.SetTradingAccountInspection("space-1", "account-1", "secret-1", mode, `{"account_mode":"`+mode+`"}`)
		}))
		// 账户类型变了会把就绪置为否，会话重建、同步成功后才恢复；这里直接模拟恢复。
		require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_ready = 1`).Error)
		f.advance(0)
	}

	// 普通账户：总权益 400 ÷ 持仓名义 1000 = 0.4 ≤ 0.5。
	std := newFixture(t, "", "400")
	require.NoError(t, std.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_account_mode = ''`).Error)
	std.run()
	require.Empty(t, std.reduces, "检测还没写入账户类型：不监控")
	writeMode(std, "BINANCE_STANDARD")
	std.run()
	require.Len(t, std.reduces, 1, "检测写入普通账户后监控生效")

	// 统一账户：uniMMR = 总权益 ÷ 维持保证金 = 120 ÷ 100 = 1.2 < 1.5。
	unified := newFixture(t, "", "120")
	require.NoError(t, unified.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_account_mode = '',
		c_snapshot_json = json_set(c_snapshot_json, '$.maintenance_margin', '100')`).Error)
	unified.run()
	require.Empty(t, unified.reduces)
	writeMode(unified, "BINANCE_PORTFOLIO_MARGIN")
	unified.run()
	require.Len(t, unified.reduces, 1, "检测写入统一账户后监控生效，读数是 总权益 ÷ 维持保证金")
}

// OKX 实盘永续统一账户（OKX_UNIFIED）接入保证金率监控：
//   - 交易所给了 mgnRatio（写在 UniMMR）直接用它比阈值（默认 1.5）；
//   - mgnRatio 为空时退回折算后有效保证金权益 ÷ 维持保证金；
//   - 触发后暂停组合并按比例减仓，但不触发普通账户的现货→合约归集；
//   - 未就绪（含余额待确认 AwaitingBalance）保持不触发告警/暂停（阶段 T2-4 护栏）。
func TestOKXUnifiedAccountTriggersReduceWithoutCollectAndRespectsReadiness(t *testing.T) {
	// 1) mgnRatio 低于 1.5：触发暂停+减仓；完成后不调用 Collect。
	f := newFixture(t, "", "4200")
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_exchange = 'okx', c_account_mode = 'OKX_UNIFIED',
		c_snapshot_json = json_set(c_snapshot_json, '$.maintenance_margin', '3000', '$.uni_mmr', '1.36')`).Error)
	f.run()
	require.Len(t, f.reduces, 1)
	require.True(t, f.logical().Pause().Margin())
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	f.run()
	require.Empty(t, f.collect, "OKX 是单钱包统一账户，不做币安普通账户的现货→合约归集")

	// 2) mgnRatio 缺失时退回折算后有效保证金权益 ÷ 维持保证金（4200 / 3000 = 1.4 < 1.5）。
	fallback := newFixture(t, "", "4200")
	require.NoError(t, fallback.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_exchange = 'okx', c_account_mode = 'OKX_UNIFIED',
		c_snapshot_json = json_set(c_snapshot_json, '$.maintenance_margin', '3000', '$.uni_mmr', '')`).Error)
	fallback.run()
	require.Len(t, fallback.reduces, 1)

	// 3) 余额待确认导致 !Ready 时保持不触发（阶段 T2-4）。
	awaiting := newFixture(t, "", "4200")
	require.NoError(t, awaiting.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_exchange = 'okx', c_account_mode = 'OKX_UNIFIED',
		c_snapshot_json = json_set(c_snapshot_json, '$.maintenance_margin', '3000', '$.uni_mmr', '1.2')`).Error)
	require.NoError(t, awaiting.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpdateTradingAccountReadiness("space-1", "account-1", false, time.Now().UnixMilli(), "awaiting balance confirmation")
	}))
	awaiting.run()
	require.Empty(t, awaiting.reduces, "AwaitingBalance / !Ready 不得触发风控减仓")
	require.Empty(t, awaiting.pauses, "AwaitingBalance / !Ready 不得触发风控暂停")
}

// OKX 账户类型还没有检测写入时：不监控，只告警一次；写入 OKX_UNIFIED 后立即生效。
func TestOKXUnknownAccountModeWarnsOnceThenActivatesAfterDetection(t *testing.T) {
	f := newFixture(t, "", "4200")
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_exchange = 'okx', c_account_mode = '',
		c_snapshot_json = json_set(c_snapshot_json, '$.maintenance_margin', '3000', '$.uni_mmr', '1.36')`).Error)
	f.run()
	f.run()
	require.Empty(t, f.reduces)
	require.Len(t, f.service.warned, 1, "只告警一次")
	for key := range f.service.warned {
		require.Contains(t, key, "account-1")
	}

	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_account_mode = 'OKX_UNIFIED'`).Error)
	f.run()
	require.Len(t, f.reduces, 1)
}

// 端到端串联 okx.Adapter + 三种账户模式（acctLv=2/3/4）的 testdata 样例 + Evaluate：
// 同时验证交易所给 mgnRatio 与 mgnRatio 为空退回折算后权益自算两条路径都能正确触发（不会被未打折的 totalEq 掩盖风险）。
func TestEvaluateOKXSnapshotsFromRecordedSamples(t *testing.T) {
	settings := defaults(t) // 统一账户阈值 1.5
	cases := []struct {
		name             string
		acctLv           string
		sample           string
		wantValue        string
		wantFallback     string
		wantFallbackTrig bool
	}{
		{"acctLv=2 合约/单币种", "2", "account_balance_acct_lv2.json", "1.35", "1.40625", true},
		{"acctLv=3 跨币种", "3", "account_balance_acct_lv3.json", "1.36", "1.4", true},
		{"acctLv=4 组合保证金", "4", "account_balance_acct_lv4.json", "1.32", "1.3666666666666667", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "exchange", "okx", "testdata", tc.sample))
			require.NoError(t, err)
			clearMgnRatio := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v5/account/config":
					_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"acctLv":"` + tc.acctLv + `","posMode":"net_mode"}]}`))
				case "/api/v5/account/balance":
					if !clearMgnRatio {
						_, _ = w.Write(raw)
						return
					}
					var env struct {
						Code string           `json:"code"`
						Msg  string           `json:"msg"`
						Data []map[string]any `json:"data"`
					}
					require.NoError(t, json.Unmarshal(raw, &env))
					env.Data[0]["mgnRatio"] = ""
					if details, ok := env.Data[0]["details"].([]any); ok {
						for _, item := range details {
							if row, ok := item.(map[string]any); ok {
								row["mgnRatio"] = ""
							}
						}
					}
					out, err := json.Marshal(env)
					require.NoError(t, err)
					_, _ = w.Write(out)
				default:
					t.Errorf("意外路径 %s", r.URL.Path)
				}
			}))
			defer server.Close()

			adapter := okx.NewWithClient(exchange.AccountConfig{
				TradingAccountID: "okx-1", Exchange: exchange.ExchangeOKX,
				Markets:       []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
				ExecutionMode: exchange.ExecutionModeLive, AccountMode: exchange.AccountModeOKXUnified,
				Environment: exchange.AccountEnvironmentProduction, SettlementAsset: "USDT", MarginMode: exchange.MarginModeCross,
			}, exchange.Credential{APIKey: "k", APISecret: "s", Passphrase: "p"}, httpclient.New(server.URL))

			// 路径 A：交易所直接返回 mgnRatio。
			snap, err := adapter.GetAccountSnapshot(context.Background())
			require.NoError(t, err)
			account := store.TradingAccountRecord{
				Name: "OKX", Exchange: "okx", AccountMode: "OKX_UNIFIED",
				Snapshot: store.SnapshotFromExchange(snap),
			}
			reading, ok := Evaluate(account, nil, settings)
			require.True(t, ok)
			require.True(t, reading.Unified)
			require.True(t, reading.FromUniMMR)
			require.Equal(t, tc.wantValue, reading.Value.String())
			require.True(t, reading.Triggered)

			// 路径 B：mgnRatio 缺失，退回折算后权益 ÷ 维持保证金（绝不是 totalEq ÷ mmr）。
			clearMgnRatio = true
			snap, err = adapter.GetAccountSnapshot(context.Background())
			require.NoError(t, err)
			account.Snapshot = store.SnapshotFromExchange(snap)
			reading, ok = Evaluate(account, nil, settings)
			require.True(t, ok)
			require.True(t, reading.Unified)
			require.False(t, reading.FromUniMMR)
			require.Equal(t, tc.wantFallbackTrig, reading.Triggered)
			require.InDelta(t, parseOrZero(tc.wantFallback).Float64(), reading.Value.Float64(), 1e-6)
		})
	}
}

// 边界：OKX acctLv=2/3/4 穿仓负 mgnRatio、负 adjEq / 负 (eq - isoEq) 退回自算均正确触发；
// 零持仓 / 零 mmr / 空串不误触发（ok=false）；acctLv=2 下 BTC 在前且小写 usdt 照样正确触发。
func TestEvaluateOKXEdgeCasesNegativeBankruptZeroMMRAndDetailOrder(t *testing.T) {
	settings := defaults(t) // 统一账户阈值 1.5

	evalBalance := func(t *testing.T, acctLv, balanceBody string) (Reading, bool) {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v5/account/config":
				_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"acctLv":"` + acctLv + `","posMode":"net_mode"}]}`))
			case "/api/v5/account/balance":
				_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[` + balanceBody + `]}`))
			default:
				t.Errorf("意外路径 %s", r.URL.Path)
			}
		}))
		defer server.Close()
		adapter := okx.NewWithClient(exchange.AccountConfig{
			TradingAccountID: "okx-edge", Exchange: exchange.ExchangeOKX,
			Markets:       []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
			ExecutionMode: exchange.ExecutionModeLive, AccountMode: exchange.AccountModeOKXUnified,
			Environment: exchange.AccountEnvironmentProduction, SettlementAsset: "USDT", MarginMode: exchange.MarginModeCross,
		}, exchange.Credential{APIKey: "k", APISecret: "s", Passphrase: "p"}, httpclient.New(server.URL))
		snap, err := adapter.GetAccountSnapshot(context.Background())
		require.NoError(t, err)
		account := store.TradingAccountRecord{
			Name: "OKX", Exchange: "okx", AccountMode: "OKX_UNIFIED",
			Snapshot: store.SnapshotFromExchange(snap),
		}
		return Evaluate(account, nil, settings)
	}

	t.Run("穿仓负 mgnRatio 直接触发（acctLv=2/3/4）", func(t *testing.T) {
		for _, tc := range []struct{ acctLv, body, want string }{
			{
				"2",
				`{"uTime":"1700000000000","totalEq":"50000","adjEq":"","imr":"","mmr":"","mgnRatio":"","details":[
					{"ccy":"BTC","eq":"0.5","cashBal":"0.5","availBal":"0.5","availEq":"0.5","frozenBal":"0"},
					{"ccy":"usdt","eq":"-120","isoEq":"30","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","imr":"500","mmr":"400","mgnRatio":"-0.375","upl":"-120"}
				]}`,
				"-0.375",
			},
			{
				"3",
				`{"uTime":"1700000000000","totalEq":"5000","adjEq":"-200","imr":"800","mmr":"400","mgnRatio":"-0.5","details":[
					{"ccy":"USDT","eq":"-200","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","upl":"-200"}
				]}`,
				"-0.5",
			},
			{
				"4",
				`{"uTime":"1700000000000","totalEq":"9000","adjEq":"-100","imr":"800","mmr":"400","mgnRatio":"-0.25","details":[
					{"ccy":"USDT","eq":"-100","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","upl":"-100"}
				]}`,
				"-0.25",
			},
		} {
			reading, ok := evalBalance(t, tc.acctLv, tc.body)
			require.True(t, ok, "acctLv=%s", tc.acctLv)
			require.True(t, reading.FromUniMMR, "acctLv=%s", tc.acctLv)
			require.Equal(t, tc.want, reading.Value.String(), "acctLv=%s", tc.acctLv)
			require.True(t, reading.Triggered, "acctLv=%s", tc.acctLv)
		}
	})

	t.Run("mgnRatio 缺失且穿仓负有效权益退回自算正确触发（acctLv=2/3/4）", func(t *testing.T) {
		for _, tc := range []struct {
			acctLv, body string
			want         float64
		}{
			{
				"2",
				`{"uTime":"1700000000000","totalEq":"50000","adjEq":"","imr":"","mmr":"","mgnRatio":"","details":[
					{"ccy":"BTC","eq":"0.5","cashBal":"0.5","availBal":"0.5","availEq":"0.5","frozenBal":"0"},
					{"ccy":"usdt","eq":"-120","isoEq":"30","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","imr":"500","mmr":"400","mgnRatio":"","upl":"-120"}
				]}`,
				-0.375, // (-120 - 30) / 400
			},
			{
				"3",
				`{"uTime":"1700000000000","totalEq":"5000","adjEq":"-200","imr":"800","mmr":"400","mgnRatio":"","details":[
					{"ccy":"USDT","eq":"-200","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","upl":"-200"}
				]}`,
				-0.5, // -200 / 400
			},
			{
				"4",
				`{"uTime":"1700000000000","totalEq":"9000","adjEq":"-100","imr":"800","mmr":"400","mgnRatio":"","details":[
					{"ccy":"USDT","eq":"-100","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","upl":"-100"}
				]}`,
				-0.25, // -100 / 400
			},
		} {
			reading, ok := evalBalance(t, tc.acctLv, tc.body)
			require.True(t, ok, "acctLv=%s", tc.acctLv)
			require.False(t, reading.FromUniMMR, "acctLv=%s", tc.acctLv)
			require.InDelta(t, tc.want, reading.Value.Float64(), 1e-6, "acctLv=%s", tc.acctLv)
			require.True(t, reading.Triggered, "acctLv=%s", tc.acctLv)
		}
	})

	t.Run("零持仓、零 mmr 与空串不触发（acctLv=2/3/4）", func(t *testing.T) {
		for _, tc := range []struct{ acctLv, body string }{
			{
				"2",
				`{"uTime":"1700000000000","totalEq":"10000","adjEq":"","imr":"","mmr":"","mgnRatio":"","details":[
					{"ccy":"BTC","eq":"0.1","cashBal":"0.1","availBal":"0.1","availEq":"0.1","frozenBal":"0"},
					{"ccy":"usdt","eq":"1000","isoEq":"0","cashBal":"1000","availBal":"1000","availEq":"1000","frozenBal":"0","imr":"0","mmr":"0","mgnRatio":"","upl":"0"}
				]}`,
			},
			{
				"3",
				`{"uTime":"1700000000000","totalEq":"10000","adjEq":"9500","imr":"0","mmr":"0","mgnRatio":"","details":[
					{"ccy":"USDT","eq":"1000","cashBal":"1000","availBal":"1000","availEq":"1000","frozenBal":"0","upl":"0"}
				]}`,
			},
			{
				"4",
				`{"uTime":"1700000000000","totalEq":"10000","adjEq":"","imr":"","mmr":"","mgnRatio":"","details":[
					{"ccy":"USDT","eq":"1000","cashBal":"1000","availBal":"1000","availEq":"1000","frozenBal":"0","upl":"0"}
				]}`,
			},
		} {
			reading, ok := evalBalance(t, tc.acctLv, tc.body)
			require.False(t, ok, "acctLv=%s 零 mmr/空串应返回 ok=false", tc.acctLv)
			require.False(t, reading.Triggered, "acctLv=%s", tc.acctLv)
		}
	})
}

// “减仓待执行”期间保证金率又回到安全线：减仓不会再做，原因改成“没有减仓、等待确认后恢复”，不能一直写待执行；
// 之后比值再跌破阈值，照样补上减仓。
func TestPendingReasonBecomesUnreducedOnceTheRatioIsSafe(t *testing.T) {
	f := newFixture(t, "", "400")
	f.busy = true
	f.run()
	require.Equal(t, store.MarginPause(store.MarginReducePending).Reason, f.logical().PauseReason)

	// 比值回到安全线（阈值调低到 0.3，读数 0.4）。
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_fund_settings_json = '{"margin_ratio_threshold":"0.3"}'`).Error)
	f.busy = false
	f.run()
	require.Empty(t, f.reduces)
	require.Equal(t, store.MarginPause(store.MarginUnreduced).Reason, f.logical().PauseReason)
	require.True(t, f.logical().Pause().Margin(), "仍是保证金风控暂停，关注项照报")
	require.False(t, (f.logical().MarginReduceState == store.MarginReducePending))
	f.run()
	require.Empty(t, f.reduces, "原因改过之后不再重复处理")

	// 比值又跌破阈值：没有对应的风控减仓，照样补上。
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_fund_settings_json = '{}'`).Error)
	f.run()
	require.Len(t, f.reduces, 1)
}

// 自主下单组合没有恢复这一步：减仓不暂停、不改写暂停原因；上一次风控减仓结束后比值再跌破阈值，照样再减一次。
func TestManualGroupReducesAgainOnceTheLastReduceFinished(t *testing.T) {
	f := newFixture(t, "", "400")
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_control_mode = 'MANUAL',
		c_pause_reason = '', c_pause_source = '', c_margin_reduce_state = ''`).Error)
	setEquity := func(equity string) {
		t.Helper()
		require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_snapshot_json = json_set(c_snapshot_json, '$.exchange_equity', ?)`, equity).Error)
	}

	f.run()
	require.Len(t, f.reduces, 1)
	require.Empty(t, f.logical().PauseReason, "自主下单组合减仓不写入暂停原因")

	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 1, "上一次风控减仓还在跑，不叠加")

	// 减仓做完、比值回到安全线（600 ÷ 1000 = 0.6）：不再减。
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	setEquity("600")
	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 1)

	// 比值再次跌破阈值：不需要恢复，照样再减一次，动作号是新的。
	setEquity("400")
	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 2)
	require.NotEqual(t, f.reduces[0].actionID, f.reduces[1].actionID)
	require.Empty(t, f.pauses, "自主下单组合不暂停")
	require.Empty(t, f.logical().PauseReason)

	// 这一次一笔都没减（持仓太小）：一小时内不再发起，过后再试。
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED', c_result_json = '{}'`).Error)
	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 2)
	f.advance(time.Hour)
	f.run()
	require.Len(t, f.reduces, 3)
}

// 自主下单组合（不暂停）碰上下架清仓占锁导致减仓排不进去：不像普通组合那样先暂停（IsActive() 恒为 false），
// attention.go 的 margin_ratio_low 扫描在这种组合上要有最近的风控减仓动作记录才会报，这里一笔都没减、没有动作记录，
// 扫描报不到，必须用 Warn 留痕，不能悄悄 Info 或者什么都不打——否则最长约 60 分钟的受阻期内零告警零 WARN。
func TestManualGroupBehindADelistFlattenLeavesAWarnTraceInsteadOfSilentlySkipping(t *testing.T) {
	f := newFixture(t, "", "400")
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_control_mode = 'MANUAL',
		c_pause_reason = '', c_pause_source = '', c_margin_reduce_state = ''`).Error)
	capture := captureLogs(t)

	f.busy = true
	f.run()
	require.Empty(t, f.reduces, "下架清仓占锁，减仓排不进去")
	require.Empty(t, f.pauses, "自主下单组合不暂停")
	require.Empty(t, f.logical().PauseReason)
	require.Len(t, capture.warns, 1, "没有动作记录，attention 扫描报不到，必须是 Warn")
	require.Contains(t, capture.warns[0], "logical-1")
	require.Contains(t, capture.warns[0], "推迟")
	require.Empty(t, capture.infos)

	f.busy = false
	f.advance(time.Minute)
	f.run()
	require.Len(t, f.reduces, 1, "下架清仓结束后，下一轮把减仓补上")
}

// 已经按保证金率风控暂停为 MarginReducePending 的组合（第一轮已经 Warn 过、并且 attention.go 会持续上报
// margin_ratio_low），后续轮次下架清仓仍占着锁：这种情况有告警托底，用 Info 做进展轨迹即可，不需要每分钟都 Warn。
func TestAlreadyMarginPausedGroupBehindADelistFlattenLogsInfoBecauseAttentionCoversIt(t *testing.T) {
	f := newFixture(t, "", "400")
	f.busy = true
	f.run()
	require.Equal(t, store.MarginPause(store.MarginReducePending).Reason, f.logical().PauseReason, "第一轮已经暂停为减仓待执行")

	capture := captureLogs(t)
	f.advance(time.Minute)
	f.run()
	require.Empty(t, f.reduces, "下架清仓仍占着锁")
	require.Empty(t, capture.warns, "已经暂停且 attention 会持续上报，不需要每分钟都 Warn")
	require.Len(t, capture.infos, 1)
	require.Contains(t, capture.infos[0], "推迟")
}

// 并发暂停竞态：RunAll 读到组合时还在自动执行（IsActive() 为 true），但 trigger 真正调用 s.Pause 之前，
// 组合被别处（比如用户手动暂停、accountsync 发现外部订单）抢先改写了暂停状态；PauseLogicalAccountIf
// 的期望状态不匹配，返回 paused=false、pauseErr=nil。这一轮不能因为“没报错也没暂停成功”就悄悄 return nil，
// 必须落到统一的忙日志分支，而且因为不是风控暂停（Pause().Margin() 为 false），要用 Warn。
// 直接调用未导出的 trigger（同包测试）：传入一份"读到时还在自动执行"的 logical 快照，但实际库里已经被暂停，
// 复现 RunAll 读出之后、trigger 真正调用 s.Pause 之前被并发改写的时间窗口。
func TestConcurrentPauseRaceStillLogsInsteadOfSilentlyReturning(t *testing.T) {
	f := newFixture(t, "", "400")
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PauseLogicalAccount("space-1", "logical-1", store.UserPause("并发：用户在风控动手前手动暂停"))
	}))
	staleLogical := f.logical()
	staleLogical.PauseSource, staleLogical.PauseReason, staleLogical.MarginReduceState = "", "", ""
	require.True(t, staleLogical.IsActive(), "模拟 RunAll 读到的是暂停之前的快照")

	f.busy = true
	capture := captureLogs(t)
	require.NoError(t, f.service.trigger(context.Background(), staleLogical, defaults(t),
		[]Reading{{AccountName: "main", Value: shared.MustDecimal("0.4"), Threshold: shared.MustDecimal("0.5")}}))

	require.Empty(t, f.reduces)
	require.Empty(t, f.pauses, "CAS 的期望状态和实际不匹配，不会再暂停一次")
	require.Equal(t, "并发：用户在风控动手前手动暂停", f.logical().PauseReason, "不覆盖已有的暂停原因")
	require.Len(t, capture.warns, 1, "既不是 MarginReducePending，attention 扫描报不到，必须 Warn")
	require.Contains(t, capture.warns[0], "推迟")
	require.Empty(t, capture.infos)
}

// 回归测试（D2）：同秒内（+200ms）甚至同毫秒内（+0ms）快速恢复后，保证金风控绝不能因为旧的 1 秒宽容窗口而永久失效。
// 恢复时原子记录 c_acked_margin_action_id 且动作时间为毫秒级，重启后仍准确放行下一次减仓。
func TestRapidResumeWithinSameSecondAndSameMillisecondStillTriggersMarginReduce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
	}{
		{name: "同秒内200ms快速恢复", delay: 200 * time.Millisecond},
		{name: "同毫秒0ms快速恢复", delay: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "", "400")
			base := time.Date(2026, 6, 1, 10, 0, 0, 100*int(time.Millisecond), time.UTC)
			current := base
			f.service.Now = func() time.Time { return current }
			require.NoError(t, f.store.DBForTest().Exec(
				`UPDATE t_trading_accounts SET c_last_sync_at = ?`, current.UnixMilli(),
			).Error)

			// 第一次触发减仓。
			f.run()
			require.Len(t, f.reduces, 1)
			firstActionID := f.reduces[0].actionID
			require.NoError(t, f.store.DBForTest().Exec(
				`UPDATE t_operator_actions SET c_status = 'COMPLETED' WHERE c_action_id = ?`, firstActionID,
			).Error)

			// 亚秒 / 同毫秒内快速恢复，且随后重启。
			current = current.Add(tc.delay)
			f.resumeAt(current)
			require.Equal(t, firstActionID, f.logical().AckedMarginActionID)
			f.restart()

			// 稍微推进 1ms 确保新动作 ID 毫秒戳不同，保证金率仍低于阈值时必须再次触发减仓。
			current = current.Add(time.Millisecond)
			require.NoError(t, f.store.DBForTest().Exec(
				`UPDATE t_trading_accounts SET c_last_sync_at = ?`, current.UnixMilli(),
			).Error)
			f.run()
			require.Len(t, f.reduces, 2, "同秒/同毫秒恢复后风控必须重新生效，不能永久失效")
			require.NotEqual(t, firstActionID, f.reduces[1].actionID)
		})
	}
}

// 回归测试：NTP 时钟回拨导致新触发的风控减仓动作时间早于上次 c_resumed_at 时，
// marginActionAcknowledged 仅按 c_acked_margin_action_id 精确比对，绝不把新动作误判为“已确认”。
func TestClockRollbackDoesNotFalselyAcknowledgeMarginAction(t *testing.T) {
	f := newFixture(t, "", "400")
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	current := base
	f.service.Now = func() time.Time { return current }
	require.NoError(t, f.store.DBForTest().Exec(
		`UPDATE t_trading_accounts SET c_last_sync_at = ?`, current.UnixMilli(),
	).Error)

	// 第一次风控减仓并恢复，记录 c_resumed_at = base + 5m 与 c_acked_margin_action_id = firstID。
	f.run()
	require.Len(t, f.reduces, 1)
	firstID := f.reduces[0].actionID
	require.NoError(t, f.store.DBForTest().Exec(
		`UPDATE t_operator_actions SET c_status = 'COMPLETED' WHERE c_action_id = ?`, firstID,
	).Error)
	current = base.Add(5 * time.Minute)
	f.resumeAt(current)

	// 模拟 NTP 时钟回拨 2 分钟：新触发的第二笔风控减仓 c_created_at < c_resumed_at。
	current = base.Add(3 * time.Minute)
	require.NoError(t, f.store.DBForTest().Exec(
		`UPDATE t_trading_accounts SET c_last_sync_at = ?`, current.UnixMilli(),
	).Error)
	f.run()
	require.Len(t, f.reduces, 2)
	secondID := f.reduces[1].actionID
	require.NoError(t, f.store.DBForTest().Exec(
		`UPDATE t_operator_actions SET c_status = 'COMPLETED' WHERE c_action_id = ?`, secondID,
	).Error)

	logical := f.logical()
	last, err := f.store.LastMarginReduceAction(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.NotNil(t, last)
	require.Equal(t, secondID, last.ActionID)
	require.Equal(t, firstID, logical.AckedMarginActionID)
	require.False(t, marginActionAcknowledged(logical, *last), "未匹配 c_acked_margin_action_id 的新动作绝不能因时钟回拨被误判为已确认")

	// 重启后仍应为第二笔未确认减仓执行归集，且不会误判为已确认而再次发起减仓。
	f.restart()
	f.run()
	require.Len(t, f.reduces, 2, "未恢复前不得因时钟回拨再次强平")
	require.Equal(t, []string{"logical-1|" + secondID + "|account-1"}, f.collect)
}
