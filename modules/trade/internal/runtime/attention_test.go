package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
	"github.com/stretchr/testify/require"
)

func TestStableReasonDropsSignedURL(t *testing.T) {
	first := notReadyReason(`Get "https://fapi.binance.com/x?signature=aaa&timestamp=1": timeout`)
	second := notReadyReason(`Get "https://fapi.binance.com/x?signature=bbb&timestamp=2": timeout`)
	require.Equal(t, first, second)
	require.NotContains(t, first, "signature")
	require.Contains(t, first, "timeout")
	require.Equal(t, "账户未就绪", notReadyReason(""))
}

// 策略每根 K 线都发新目标，阻塞时长要跨目标累计。
func TestAttentionBlockedSpansNewTargets(t *testing.T) {
	worker := &AttentionWorker{blockedSince: map[string]time.Time{}}
	start := time.UnixMilli(1_000_000)
	logical := store.LogicalAccountRecord{LogicalAccountID: "logical-1", Name: "组合"}
	worker.blockedSince["logical-1"] = start
	target := store.LogicalAccountTargetRecord{
		Status: targetapp.StatusBlocked, ValidUntil: 120_000,
		AcceptedAt:     start.Add(5 * time.Minute).UnixMilli(),
		BlockedTargets: []store.BlockedTarget{{InstrumentID: "BTC-USDT-SWAP", Reason: "余额不足"}},
	}
	items := map[string][]string{}
	blocked := map[string]time.Time{}
	require.NoError(t, worker.noteTarget(context.Background(), logical, target, start.Add(5*time.Minute+time.Second), items, blocked))
	require.Equal(t, start, blocked["logical-1"])
	require.Len(t, items[telemetry.AttentionTargetBlocked], 1)
}

// 每小时上限顺延的目标是已收敛（blocked_targets 里写着顺延原因）：不上报“目标持续阻塞”，也不开始计阻塞时长。
func TestAttentionIgnoresHourlyCapDeferral(t *testing.T) {
	worker := &AttentionWorker{blockedSince: map[string]time.Time{}}
	now := time.UnixMilli(1_000_000)
	logical := store.LogicalAccountRecord{LogicalAccountID: "logical-1", Name: "组合"}
	target := store.LogicalAccountTargetRecord{
		Status: targetapp.StatusConverged, ValidUntil: 120_000,
		BlockedTargets: []store.BlockedTarget{{InstrumentID: "BTC-USDT-SWAP", Reason: "单币每小时上限已用完，顺延到下一个整点继续"}},
	}
	items := map[string][]string{}
	blocked := map[string]time.Time{}
	worker.blockedSince["logical-1"] = now.Add(-time.Hour)
	require.NoError(t, worker.noteTarget(context.Background(), logical, target, now, items, blocked))
	require.Empty(t, items[telemetry.AttentionTargetBlocked])
	require.Empty(t, blocked)
}

// 合约钱包可划转资金不足同时有 transfer_shortfall 在报：同一个缺口不再发 target_blocked；别的原因的阻塞照常报。
func TestAttentionFundsShortageIsReportedOnlyAsTransferShortfall(t *testing.T) {
	worker := &AttentionWorker{blockedSince: map[string]time.Time{}}
	start := time.UnixMilli(1_000_000)
	now := start.Add(5*time.Minute + time.Second)
	logical := store.LogicalAccountRecord{LogicalAccountID: "logical-1", Name: "组合"}
	worker.blockedSince["logical-1"] = start
	target := store.LogicalAccountTargetRecord{
		Status: targetapp.StatusBlocked, ValidUntil: 120_000,
		BlockedTargets: []store.BlockedTarget{{
			InstrumentID: "BTC-USDT-SPOT",
			ReasonCode:   store.BlockedReasonTransferShortfall,
			Reason:       "合约钱包可划转的资金不足，现货买入按现有资金缩小",
		}},
	}
	items := map[string][]string{}
	require.NoError(t, worker.noteTarget(context.Background(), logical, target, now, items, map[string]time.Time{}))
	require.Empty(t, items[telemetry.AttentionTargetBlocked])

	target.BlockedTargets = append(target.BlockedTargets, store.BlockedTarget{InstrumentID: "ETH-USDT-SPOT", Reason: "交易所拒单"})
	require.NoError(t, worker.noteTarget(context.Background(), logical, target, now, items, map[string]time.Time{}))
	require.Len(t, items[telemetry.AttentionTargetBlocked], 1)
	require.Contains(t, items[telemetry.AttentionTargetBlocked][0], "ETH-USDT-SPOT")

	// 仅携带中文文案但缺少 ReasonCode 时不再被误判为划转资金缺口（D6 消除文案前缀状态机）。
	textOnly := store.LogicalAccountTargetRecord{
		Status: targetapp.StatusBlocked, ValidUntil: 120_000,
		BlockedTargets: []store.BlockedTarget{{InstrumentID: "SOL-USDT-SPOT", Reason: "合约钱包可划转的资金不足，现货买入按现有资金缩小"}},
	}
	textOnlyItems := map[string][]string{}
	require.NoError(t, worker.noteTarget(context.Background(), logical, textOnly, now, textOnlyItems, map[string]time.Time{}))
	require.Empty(t, textOnlyItems[telemetry.AttentionTransferShortfall])
	require.Len(t, textOnlyItems[telemetry.AttentionTargetBlocked], 1)
}

// 资金缺口是持续状态：目标 BLOCKED 且带着资金不足的项，每次扫描都上报（不等阻塞超过一根 K 线，也不依赖事件窗口）；
// 目标不再阻塞就不报。
func TestAttentionFundsShortageIsDerivedFromCurrentTargetState(t *testing.T) {
	worker := &AttentionWorker{blockedSince: map[string]time.Time{}}
	now := time.UnixMilli(1_000_000)
	logical := store.LogicalAccountRecord{LogicalAccountID: "logical-1", Name: "组合"}
	target := store.LogicalAccountTargetRecord{
		Status: targetapp.StatusBlocked, ValidUntil: 3_600_000,
		BlockedTargets: []store.BlockedTarget{{
			InstrumentID: "BTC-USDT-SPOT",
			Quantity:     "0.005",
			ReasonCode:   store.BlockedReasonTransferShortfall,
			Reason:       "合约钱包可划转的资金不足，现货买入按现有资金缩小",
		}},
	}
	for range 2 {
		items := map[string][]string{}
		require.NoError(t, worker.noteTarget(context.Background(), logical, target, now, items, map[string]time.Time{}))
		require.Equal(t, []string{"组合：合约钱包可划转的资金不足，现货买入被缩小或挡下"}, items[telemetry.AttentionTransferShortfall])
		require.Empty(t, items[telemetry.AttentionTargetBlocked], "同一个缺口不再发 target_blocked")
		now = now.Add(time.Hour)
	}
	target.Status = targetapp.StatusConverged
	items := map[string][]string{}
	require.NoError(t, worker.noteTarget(context.Background(), logical, target, now, items, map[string]time.Time{}))
	require.Empty(t, items[telemetry.AttentionTransferShortfall])
}

// 保证金率风控暂停的组合：只要暂停原因还在（用户没确认恢复）就持续上报 margin_ratio_low，详情是固定文字；
// 不依赖带时间窗口的记录，过了窗口告警也不会丢。别的自动暂停原因不算。
func TestAttentionReportsMarginPauseUntilTheUserResumes(t *testing.T) {
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tradeStore.Close() })
	worker := &AttentionWorker{Store: tradeStore, blockedSince: map[string]time.Time{}}
	scan := func(pause store.Pause) map[string][]string {
		items := map[string][]string{}
		logical := store.LogicalAccountRecord{SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "实盘组合",
			PauseReason: pause.Reason, PauseSource: pause.Source, MarginReduceState: pause.MarginReduce}
		require.NoError(t, worker.scanLogicalAccount(context.Background(), logical, time.Now(), items, map[string]time.Time{}, map[string]pairNote{}))
		return items
	}

	items := scan(store.MarginPause(store.MarginReduced))
	require.Equal(t, []string{"实盘组合：保证金率风控已暂停，等待确认后恢复"}, items[telemetry.AttentionMarginRatioLow])
	require.Len(t, items[telemetry.AttentionAutoPaused], 1, "同时仍是自动暂停")
	require.NotContains(t, items[telemetry.AttentionAutoPaused][0], "0.")

	require.Empty(t, scan(store.SystemPause("发现外部订单"))[telemetry.AttentionMarginRatioLow])
	require.Empty(t, scan(store.UserPause("人工暂停"))[telemetry.AttentionMarginRatioLow])
	require.Empty(t, scan(store.Pause{})[telemetry.AttentionMarginRatioLow], "恢复之后告警消失")
}

// 自主下单组合减仓不暂停、也没有恢复：最近一次风控减仓还在跑或结束不到 5 分钟就报 margin_ratio_low，之后自己消失。
func TestAttentionReportsMarginReduceOfAManualGroupOnlyWhileRecent(t *testing.T) {
	ctx := context.Background()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tradeStore.Close() })
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "自主组合", ControlMode: "MANUAL",
			Environment: "PRODUCTION", SettlementAsset: "USDT",
		})
	}))
	logical, err := tradeStore.GetLogicalAccount(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	worker := &AttentionWorker{Store: tradeStore, blockedSince: map[string]time.Time{}}
	scan := func(now time.Time) []string {
		items := map[string][]string{}
		require.NoError(t, worker.scanLogicalAccount(ctx, logical, now, items, map[string]time.Time{}, map[string]pairNote{}))
		return items[telemetry.AttentionMarginRatioLow]
	}

	require.Empty(t, scan(time.Now()), "没有风控减仓")
	now := time.Now().UTC()
	_, _, err = tradeStore.CreateOperatorAction(ctx, store.OperatorActionRecord{
		SpaceID: "space-1", ActionID: "margin-logical-1-1", LogicalAccountID: "logical-1", ActionType: "REDUCE",
		Source:      store.ActionSourceMargin,
		Reason:      store.MarginPause(store.MarginReduced).Reason,
		RequestJSON: `{"logical_account_id":"logical-1","reduce_ratio":"0.1"}`, Status: "RUNNING",
		CreatedAt: now, UpdatedAt: now,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"自主组合：保证金率过低，风控正在或刚刚按比例减仓"}, scan(time.Now().Add(time.Hour)), "还在跑就一直报")

	require.NoError(t, tradeStore.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = 'COMPLETED'`).Error)
	require.Len(t, scan(time.Now()), 1, "刚结束，窗口内照报，保证 Monitor 采得到")
	require.Empty(t, scan(time.Now().Add(rejectionWindow+time.Minute)), "结束超过窗口，告警自己消失")
}

// 下架事件消费者从启动或断开起 3 分钟仍没在运行才上报；没启用 EventBus（DelistConsumer 为空）时不上报。
func TestAttentionReportsDelistConsumerDownAfterGrace(t *testing.T) {
	since := time.UnixMilli(1_000_000)
	running := false
	worker := &AttentionWorker{DelistConsumer: func() (bool, time.Time) { return running, since }}
	items, err := worker.delistFailed(context.Background(), since.Add(2*time.Minute))
	require.NoError(t, err)
	require.Empty(t, items)
	items, err = worker.delistFailed(context.Background(), since.Add(3*time.Minute))
	require.NoError(t, err)
	require.Equal(t, []string{"下架事件消费者没有运行"}, items)
	running = true
	items, err = worker.delistFailed(context.Background(), since.Add(time.Hour))
	require.NoError(t, err)
	require.Empty(t, items)
	items, err = (&AttentionWorker{}).delistFailed(context.Background(), since.Add(time.Hour))
	require.NoError(t, err)
	require.Empty(t, items)
}

func openAttentionStore(t *testing.T) *store.Store {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tradeStore.Close() })
	return tradeStore
}

// seedExpiredTarget 按线上停用旧组合的走法造数据：建执行账户和策略组合、挂上成员、接受一份目标后置为过期，
// 最后人工暂停组合（移出成员要先暂停）。fundSettings 为空时取默认设置。
func seedExpiredTarget(t *testing.T, tradeStore *store.Store, logicalAccountID, name, tradingAccountID, fundSettings string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: tradingAccountID, Name: tradingAccountID, Exchange: "binance", Markets: []string{"swap"},
			ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: logicalAccountID, Name: name, Environment: "PAPER",
			SettlementAsset: "USDT", FundSettingsJSON: fundSettings, PauseReason: "配置中",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: logicalAccountID, TradingAccountID: tradingAccountID, Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.ResumeLogicalAccount("space-1", logicalAccountID); err != nil {
			return err
		}
		_, _, err := tx.AcceptLogicalAccountTarget(store.LogicalAccountTargetRecord{
			SpaceID: "space-1", LogicalAccountID: logicalAccountID, TargetID: logicalAccountID + "-target",
			InstanceID: "instance-1", SessionID: "session-1", SessionStartedAt: 1_000, StrategyID: "strategy-1",
			BarEndTime: now.Add(-time.Minute).UnixMilli(), ValidUntil: now.Add(9 * time.Minute).UnixMilli(),
			Targets: []store.InstrumentQuantity{}, Status: targetapp.StatusPending, AcceptedAt: now.UnixMilli(),
		})
		return err
	}))
	target, err := tradeStore.GetLogicalAccountTarget(ctx, "space-1", logicalAccountID)
	require.NoError(t, err)
	target.Status = targetapp.StatusExpired
	updated, err := tradeStore.UpdateLogicalAccountTargetState(ctx, target)
	require.NoError(t, err)
	require.True(t, updated)
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		return tx.PauseLogicalAccount("space-1", logicalAccountID, store.UserPause("停用"))
	}))
}

// 成员全部移出的组合不会再下单，留下的最后一份目标也不再执行：不看换手、阻塞和连续过期，也不算扫描出错。
// 线上 12-02 停用的旧默认组合就是这样（暂停、移出成员，过期目标留在目标表里），之前每 30 秒报一次
// “logical account has no enabled members”。
func TestAttentionSkipsTargetChecksOfLogicalAccountWithoutMembers(t *testing.T) {
	ctx := context.Background()
	tradeStore := openAttentionStore(t)
	seedExpiredTarget(t, tradeStore, "retired", "已停用的组合", "account-1", "")
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		return tx.DeleteLogicalAccountMember("space-1", "retired", "account-1")
	}))
	logical, err := tradeStore.GetLogicalAccount(ctx, "space-1", "retired")
	require.NoError(t, err)
	worker := &AttentionWorker{Store: tradeStore, Executor: &targetapp.Executor{Store: tradeStore}}
	for range 2 {
		items := map[string][]string{}
		require.NoError(t, worker.scanLogicalAccount(ctx, logical, time.Now().UTC(), items, map[string]time.Time{}, map[string]pairNote{}))
		require.Empty(t, items[telemetry.AttentionTargetExpired])
	}
}

// 一个组合扫描出错只记下错误（带上组合 ID），其余组合照常扫描、照常上报；没有成员的组合不算出错。
// 组合按名字顺序扫描，出错的和没有成员的都排在要上报的组合前面。
func TestAttentionScanKeepsGoingPastAFailingLogicalAccount(t *testing.T) {
	ctx := context.Background()
	tradeStore := openAttentionStore(t)
	// 稳定币保证金的格式不对：确定不了排除哪些资产，执行器读成员时报错。
	seedExpiredTarget(t, tradeStore, "broken", "A 资金设置写坏的组合", "account-1", `{"stablecoin_margin":1}`)
	seedExpiredTarget(t, tradeStore, "retired", "B 已停用的组合", "account-2", "")
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.DeleteLogicalAccountMember("space-1", "retired", "account-2"); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "paused", Name: "C 自动暂停的组合", Environment: "PAPER",
			SettlementAsset: "USDT", PauseReason: "配置中",
		}); err != nil {
			return err
		}
		return tx.PauseLogicalAccount("space-1", "paused", store.SystemPause("发现外部订单"))
	}))
	t.Cleanup(func() { telemetry.Attention.Set("runtime", nil) })
	worker := &AttentionWorker{Store: tradeStore, Executor: &targetapp.Executor{Store: tradeStore}}

	err := worker.Scan(ctx)
	require.ErrorIs(t, err, store.ErrFundSettingsUnreadable)
	require.True(t, strings.HasPrefix(err.Error(), "组合 broken："), "错误要带上出错的组合：%v", err)
	require.NotContains(t, err.Error(), "retired")
	require.NotContains(t, err.Error(), "no enabled members")
	require.Contains(t, telemetry.Attention.Active()[telemetry.AttentionAutoPaused], "C 自动暂停的组合")
}

type riskAttentionStub struct{}

func (riskAttentionStub) Attention(context.Context, time.Time) ([]string, []string, error) {
	return []string{"风控组合：当日亏损比例达到上限（已限制开仓）"}, []string{"风控组合：超过 10 分钟没有新的权益数据"}, nil
}

// 风控造成的暂停只报 risk_limit_breached，不同时报 auto_paused；记录解除后组合仍暂停时照常报 auto_paused。
func TestAttentionReportsRiskPauseOnce(t *testing.T) {
	ctx := context.Background()
	tradeStore := openAttentionStore(t)
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "risk", Name: "风控组合", Environment: "PAPER",
			SettlementAsset: "USDT", PauseReason: "配置中",
		}); err != nil {
			return err
		}
		if err := tx.PauseLogicalAccount("space-1", "risk", store.RiskPause("当日亏损比例达到上限")); err != nil {
			return err
		}
		return tx.InsertRiskEvent(store.RiskEventRecord{
			SpaceID: "space-1", EventID: "risk-1", LogicalAccountID: "risk", Rule: "daily_loss_ratio", Action: "PAUSE",
			Limit: "0.05", Observed: "0.1", BaseEquity: "100", NetCashflow: "0", Equity: "90", TriggeredAt: 1,
		})
	}))
	// 扫描需要至少一个交易账户所在的空间才会遍历组合。
	seedExpiredTarget(t, tradeStore, "retired", "已停用的组合", "account-1", "")
	t.Cleanup(func() { telemetry.Attention.Set("runtime", nil) })
	worker := &AttentionWorker{Store: tradeStore, Executor: &targetapp.Executor{Store: tradeStore}, Risk: riskAttentionStub{}}

	require.NoError(t, worker.Scan(ctx))
	active := telemetry.Attention.Active()
	require.NotContains(t, active[telemetry.AttentionAutoPaused], "风控组合")
	require.Contains(t, active[telemetry.AttentionRiskLimitBreached], "风控组合")
	require.Contains(t, active[telemetry.AttentionRiskUnreadable], "超过 10 分钟")

	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		_, err := tx.ReleaseRiskEvents("space-1", "risk", []string{"risk-1"}, store.RiskReleaseUser, "知道了", 2)
		return err
	}))
	require.NoError(t, worker.Scan(ctx))
	require.Contains(t, telemetry.Attention.Active()[telemetry.AttentionAutoPaused], "风控组合")
}

type pairPrices struct{ err error }

func (p *pairPrices) LatestPrice(context.Context, string, exchange.SymbolKey) (targetapp.Quote, error) {
	return targetapp.Quote{Price: shared.MustDecimal("100"), UpdatedAt: time.Now()}, p.err
}

// 配对的实际名义比例偏离目标，持续 5 分钟才报；组合暂停、目标过期后照样报；配平后消失。
func TestAttentionReportsUnbalancedPairAfterGrace(t *testing.T) {
	ctx := context.Background()
	tradeStore := openAttentionStore(t)
	seedExpiredTarget(t, tradeStore, "logical-1", "套利", "account-1", "")
	position := func(symbol, quantity string) {
		require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
			return tx.UpsertPosition(store.PositionRecord{SpaceID: "space-1", TradingAccountID: "account-1", MarketType: "swap", ExchangeSymbol: symbol,
				PositionSide: "NET", SignedQuantity: quantity, EntryPrice: "100", MarkPrice: "100", Leverage: "2", MarginMode: "CROSS", ExchangeUpdatedAt: 1})
		}))
	}
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		for _, base := range []string{"ANUU", "ANT"} {
			if err := tx.UpsertInstrument(store.InstrumentRecord{Exchange: "binance", MarketType: "swap", ExchangeSymbol: base + "USDT", InstrumentID: base + "-USDT-SWAP",
				BaseAsset: base, QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "0.01", MinExchangeQuantity: "0.01", PriceTick: "0.01",
				Status: "TRADING", Linear: true, ContractValue: "1", ContractValueAsset: base}); err != nil {
				return err
			}
		}
		return nil
	}))
	position("ANUUUSDT", "10")
	position("ANTUSDT", "-10")
	now := time.Now().UTC().Add(time.Second)
	unlock := tradeStore.LockLogicalAccount("space-1", "logical-1")
	target, accepted, err := tradeStore.AcceptLogicalAccountTargetWithHistoryLocked(ctx, store.TargetHistoryRecord{
		SpaceID: "space-1", TargetID: "pair-target", LogicalAccountID: "logical-1", InstanceID: "pair-runner", SessionID: "pair-session",
		SessionStartedAt: now.UnixMilli(), StrategyID: "strategy", BarEndTime: now.UnixMilli(), ValidUntil: now.Add(time.Hour).UnixMilli(), RequestHash: "h",
		WeightsJSON: `[{"instrument_id":"ANUU-USDT-SWAP","target_weight":"0.5","pair_id":"anuu"},{"instrument_id":"ANT-USDT-SWAP","target_weight":"-1","pair_id":"anuu"}]`,
		Equity:      "1", EquitySourceTime: 1, ReferencePricesJSON: "{}", RecordedAt: now.UnixMilli(),
		QuantityTargetsJSON: `[{"instrument_id":"ANUU-USDT-SWAP","quantity":"10","pair_id":"anuu"},{"instrument_id":"ANT-USDT-SWAP","quantity":"-20","pair_id":"anuu"}]`,
	})
	unlock()
	require.NoError(t, err)
	require.True(t, accepted)
	logical, err := tradeStore.GetLogicalAccount(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.False(t, logical.IsActive(), "组合已暂停")
	prices := &pairPrices{}
	worker := &AttentionWorker{Store: tradeStore, Executor: &targetapp.Executor{Store: tradeStore, Prices: prices}}
	scan := func(at time.Time) []string {
		items, since := map[string][]string{}, map[string]pairNote{}
		require.NoError(t, worker.notePairs(ctx, logical, target, at, items, since))
		worker.pairSince = since
		return items[telemetry.AttentionPairUnbalanced]
	}
	require.Empty(t, scan(now))
	require.Empty(t, scan(now.Add(4*time.Minute)))
	alert := []string{"套利 配对 anuu：两条腿的持仓比例偏离目标超过 10%"}
	require.Equal(t, alert, scan(now.Add(5*time.Minute)))
	prices.err = errors.New("取不到价")
	require.Equal(t, alert, scan(now.Add(5*time.Minute+30*time.Second)), "已经在报的不因取不到价中断")
	prices.err = nil
	position("ANTUSDT", "-20")
	require.Empty(t, scan(now.Add(6*time.Minute)))
	require.Empty(t, worker.pairSince)
	position("ANTUSDT", "-10")
	require.Empty(t, scan(now.Add(10*time.Minute)))
	position("ANTUSDT", "-20")
	prices.err = errors.New("取不到价")
	require.Empty(t, scan(now.Add(16*time.Minute)), "短暂偏差之后取不到价，不能凑满 5 分钟")
}
