package operator

import (
	"context"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/stretchr/testify/require"
	"sort"
	"testing"
)

// newMixedFlattenFixture 把 account-a 改成同时开通现货和合约：现货钱包里有 2 个 BTC（MooX 买过，受管），
// 合约有 3 个 BTC 多头；两个标的的交易所代码同名（BTCUSDT）。
func newMixedFlattenFixture(t *testing.T) *operatorFixture {
	t.Helper()
	fixture := newOperatorFixture(t, exchange.MarketTypeSpot)
	fixture.orders.nextID = ""
	ctx := context.Background()
	require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_markets = 'spot,swap', c_margin_mode = 'CROSS' WHERE c_trading_account_id = 'account-a'`).Error)
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		swap := fixture.instrument("account-a")
		swap.MarketType, swap.InstrumentID = "swap", "BTC-USDT-SWAP"
		swap.Linear, swap.ContractValue, swap.ContractValueAsset = true, "1", "BTC"
		if err := tx.UpsertInstrument(swap); err != nil {
			return err
		}
		return storetest.CreateFilledOrder(tx, store.OrderRecord{
			SpaceID: "space-1", TradingAccountID: "account-a", OrderID: "bought", ClientOrderID: "bought",
			Exchange: "binance", MarketType: "spot", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
			OrderType: "MARKET", Side: "BUY", Quantity: "2", FilledQuantity: "2", ReferencePrice: "100",
			State: "FILLED", OwnerType: "OPERATOR", OwnerID: "action-0", LogicalAccountID: "logical-1", Version: 1,
		})
	}))
	account, err := fixture.store.GetTradingAccountByID(ctx, "account-a")
	require.NoError(t, err)
	account.Snapshot.Balances = []store.AssetBalance{
		{Wallet: "UNIFIED", Asset: "USDT", Available: "1000", Total: "1000"},
		{Wallet: "UNIFIED", Asset: "BTC", Available: "2", Total: "2"},
	}
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		return storetest.SeedAccount(tx, "space-1", "account-a", storetest.AccountState{
			Ready: true, Snapshot: account.Snapshot, SnapshotSourceTime: fixture.now.UnixMilli(), LastSyncAt: fixture.now.UnixMilli(),
		})
	}))
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpsertPosition(store.PositionRecord{
			SpaceID: "space-1", TradingAccountID: "account-a", MarketType: "swap", ExchangeSymbol: "BTCUSDT", PositionSide: "NET",
			SignedQuantity: "3", EntryPrice: "100", MarkPrice: "100", Leverage: "5", MarginMode: "CROSS", ExchangeUpdatedAt: fixture.now.UnixMilli(),
		})
	}))
	return fixture
}

// block 把标的写进下架名单：下架清仓每一轮先查名单，不在名单里就当作已经解除禁止而结束。
func (f *operatorFixture) block(t *testing.T, market, symbol string) {
	t.Helper()
	_, err := storetest.BlockInstrument(f.store, store.BlockedInstrumentRecord{
		Exchange: "binance", MarketType: market, ExchangeSymbol: symbol, Reason: "测试下架", BlockedAt: 1,
	})
	require.NoError(t, err)
}

func placed(fixture *operatorFixture) []string {
	var result []string
	for _, spec := range fixture.orders.specs {
		result = append(result, spec.InstrumentID+":"+string(spec.Side)+":"+spec.Quantity.String())
	}
	sort.Strings(result)
	return result
}

func flattenCommand(actionID string) FlattenCommand {
	return FlattenCommand{SpaceID: "space-1", ActionID: actionID, LogicalAccountID: "logical-1", Reason: "close risk"}
}

func reduceCommand(actionID, ratio string) ReduceCommand {
	return ReduceCommand{
		SpaceID: "space-1", ActionID: actionID, LogicalAccountID: "logical-1",
		Reason: "close risk", ReduceRatio: shared.MustDecimal(ratio),
	}
}

// 混合持仓的组合一键清仓：同名的现货和合约都清掉，现货卖出，合约 reduceOnly 平掉。
func TestFlattenClearsSpotAndSwapOfOneAccount(t *testing.T) {
	fixture := newMixedFlattenFixture(t)

	_, err := fixture.service().FlattenLogicalAccount(context.Background(), flattenCommand("flatten-1"))

	require.NoError(t, err)
	require.Equal(t, []string{"BTC-USDT-SPOT:SELL:2", "BTC-USDT-SWAP:SELL:3"}, placed(fixture))
	for _, spec := range fixture.orders.specs {
		require.Equal(t, spec.InstrumentID == "BTC-USDT-SWAP", spec.ReducePositionOnly, spec.InstrumentID)
	}
}

// 按比例减仓：两个标的各减一半；目标数量发起时写定并存进动作结果，之后各轮都收敛到它，
// 到位后用同一个动作号再跑不会再减一次。
func TestReduceFixesTargetsAtStartAndDoesNotReduceAgain(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	command := reduceCommand("reduce-1", "0.5")

	result, err := fixture.service().ReduceLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.Equal(t, store.ActionReduce, result.Action.ActionType)
	require.Equal(t, []string{"BTC-USDT-SPOT:SELL:1", "BTC-USDT-SWAP:SELL:1.5"}, placed(fixture))
	require.Equal(t, "1", result.ReduceTargets["account-a|BTC-USDT-SPOT"])
	require.Equal(t, "1.5", result.ReduceTargets["account-a|BTC-USDT-SWAP"])
	require.Len(t, result.ReduceTargets, 2, "目标里不混入账户标记")
	require.ElementsMatch(t, []string{"account-a", "account-b"}, result.ReduceDone)

	// 子单成交、持仓同步到位后重放同一个动作：已经到目标数量，不再下单，动作完成。
	fixture.orders.specs = nil
	account, err := fixture.store.GetTradingAccountByID(context.Background(), "account-a")
	require.NoError(t, err)
	account.Snapshot.Balances = []store.AssetBalance{
		{Wallet: "UNIFIED", Asset: "USDT", Available: "1000", Total: "1000"},
		{Wallet: "UNIFIED", Asset: "BTC", Available: "1", Total: "1"},
	}
	require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := storetest.SeedAccount(tx, "space-1", "account-a", storetest.AccountState{
			Ready: true, Snapshot: account.Snapshot, SnapshotSourceTime: fixture.now.UnixMilli(), LastSyncAt: fixture.now.UnixMilli(),
		}); err != nil {
			return err
		}
		return tx.UpsertPosition(store.PositionRecord{
			SpaceID: "space-1", TradingAccountID: "account-a", MarketType: "swap", ExchangeSymbol: "BTCUSDT", PositionSide: "NET",
			SignedQuantity: "1.5", EntryPrice: "100", MarkPrice: "100", Leverage: "5", MarginMode: "CROSS", ExchangeUpdatedAt: fixture.now.UnixMilli(),
		})
	}))
	// 子单已在上一轮结束，换成终态让重放能继续。
	require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_trade_orders SET c_state = 'FILLED', c_filled_quantity = c_quantity WHERE c_owner_id = 'reduce-1'`).Error)
	replay, err := fixture.service().ReduceLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.Empty(t, fixture.orders.specs, "已到目标数量，不再减仓")
	require.Equal(t, store.ActionStatusCompleted, replay.Action.Status)
}

// 自主下单组合没有自动执行：减仓（包括保证金率风控减仓）和撤单一样不暂停组合，也不写入暂停原因。
func TestReduceDoesNotRewriteThePauseReasonOfAManualGroup(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_control_mode = 'MANUAL',
		c_pause_reason = '', c_pause_source = '', c_margin_reduce_state = '' WHERE c_logical_account_id = 'logical-1'`).Error)
	command := reduceCommand("margin-logical-1-1", "0.5")
	command.Reason = store.MarginPause(store.MarginReduced).Reason
	command.PauseAs = store.MarginPause(store.MarginReduced)

	result, err := fixture.service().ReduceLogicalAccount(context.Background(), command)

	require.NoError(t, err)
	require.Equal(t, store.ActionReduce, result.Action.ActionType)
	require.Equal(t, []string{"BTC-USDT-SPOT:SELL:1", "BTC-USDT-SWAP:SELL:1.5"}, placed(fixture), "照常减仓")
	logical, err := fixture.store.GetLogicalAccount(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Empty(t, logical.PauseReason)
	require.Empty(t, logical.PauseSource)
	require.False(t, logical.IsPaused())
}

// 策略组合的风控减仓按 PauseAs 暂停：来源记保证金率风控、减仓状态记已减仓，原因取对应的固定文字。
func TestMarginReducePausesWithMarginSource(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	command := reduceCommand("margin-logical-1-2", "0.5")
	command.PauseAs = store.MarginPause(store.MarginReduced)
	command.Reason = command.PauseAs.Reason

	_, err := fixture.service().ReduceLogicalAccount(context.Background(), command)

	require.NoError(t, err)
	logical, err := fixture.store.GetLogicalAccount(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, store.MarginPause(store.MarginReduced), logical.Pause())
}

// 风控减仓第一次调用后仍在运行，工作线程按请求 JSON 恢复（PauseAs 为零值）时不再写暂停：来源仍是 MARGIN、减仓状态仍是 REDUCED，
// 否则保证金率风控的关注项报不出来，结束后的减仓状态也改写不了。
func TestMarginReduceResumeKeepsMarginPause(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	command := reduceCommand("margin-logical-1-9", "0.5")
	command.PauseAs = store.MarginPause(store.MarginReduced)
	command.Reason = command.PauseAs.Reason
	_, err := fixture.service().ReduceLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	action, err := fixture.store.GetOperatorAction(context.Background(), "space-1", "margin-logical-1-9")
	require.NoError(t, err)
	require.Equal(t, store.ActionStatusRunning, action.Status, "子单还没成交，动作仍在运行")

	_ = fixture.service().ResumeOperatorAction(context.Background(), action)

	logical, err := fixture.store.GetLogicalAccount(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, store.MarginPause(store.MarginReduced), logical.Pause())
}

// 风控减仓的子单零成交就过期：同一个动作号重试时换号再下，不判部分完成；交易所确定性拒绝才终结。
func TestReduceRetriesWithNewIDsAfterZeroFillExpiryButEndsOnRejection(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	command := reduceCommand("reduce-retry", "0.5")
	_, err := fixture.service().ReduceLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.Len(t, fixture.orders.specs, 2)
	first := []string{fixture.orders.specs[0].ClientOrderID, fixture.orders.specs[1].ClientOrderID}
	// 替身把交易所代码写成了内部标的 ID，这里改回真实代码，按标的查才找得到；两笔都一股没成交就过期了，持仓没变。
	require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_trade_orders SET c_state = 'EXPIRED', c_filled_quantity = '0', c_exchange_symbol = 'BTCUSDT' WHERE c_owner_id = 'reduce-retry'`).Error)
	currentRoundOrders(t, fixture, "reduce-retry")
	fixture.orders.specs = nil

	result, err := fixture.service().ReduceLogicalAccount(context.Background(), command)

	require.NoError(t, err)
	require.Equal(t, []string{"BTC-USDT-SPOT:SELL:1", "BTC-USDT-SWAP:SELL:1.5"}, placed(fixture), "换号重试，数量还是原来的减仓目标")
	require.NotEqual(t, first[0], fixture.orders.specs[0].ClientOrderID)
	require.NotEqual(t, first[1], fixture.orders.specs[1].ClientOrderID)
	require.NotEqual(t, store.ActionStatusPartial, result.Action.Status)

	// 这一轮的单被交易所拒绝：终结，不再换号。
	require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_trade_orders SET c_state = 'REJECTED', c_filled_quantity = '0', c_reject_reason = '交易对暂停', c_submitted_at = 1000, c_exchange_symbol = 'BTCUSDT' WHERE c_owner_id = 'reduce-retry' AND c_state <> 'EXPIRED'`).Error)
	currentRoundOrders(t, fixture, "reduce-retry")
	fixture.orders.specs = nil
	result, err = fixture.service().ReduceLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.Empty(t, fixture.orders.specs)
	require.Equal(t, store.ActionStatusPartial, result.Action.Status)
}

// 只平一个标的：只处理这一个，别的标的的单不撤、仓不动，也不暂停组合。
func TestFlattenSingleInstrumentLeavesOthersAndDoesNotPause(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	other := activeOrder(fixture, "spot-open", "TARGET")
	other.MarketType, other.InstrumentID = "spot", "BTC-USDT-SPOT"
	fixture.order(t, other)
	fixture.block(t, "swap", "BTCUSDT")
	command := delistCommand("delist-1", "BTC-USDT-SWAP")

	result, err := fixture.service().DelistFlattenLogicalAccount(context.Background(), command)

	require.NoError(t, err)
	require.Equal(t, store.ActionDelistFlatten, result.Action.ActionType)
	require.Equal(t, []string{"BTC-USDT-SWAP:SELL:3"}, placed(fixture), "现货 BTC 不动")
	for _, entry := range fixture.trace {
		require.NotContains(t, entry, "cancel:", "别的标的的订单不撤")
	}
	logical, err := fixture.store.GetLogicalAccount(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "ACTIVE", logical.AutomationState(), "单标的清仓不暂停组合")
}

func TestFlattenConflictRules(t *testing.T) {
	running := func(actionType, instrumentID string) store.OperatorActionRecord {
		request := `{"logical_account_id":"logical-1"}`
		if instrumentID != "" {
			request = `{"logical_account_id":"logical-1","instrument_id":"` + instrumentID + `"}`
		}
		return store.OperatorActionRecord{ActionType: actionType, RequestJSON: request}
	}
	service := &Service{}
	whole, err := service.newManualFlattenPlan(flattenCommand("f1"))
	require.NoError(t, err)
	reduce, err := service.newReducePlan(reduceCommand("r1", "0.1"))
	require.NoError(t, err)
	delistBTC, err := service.newDelistFlattenPlan(delistCommand("d1", "BTC-USDT-SWAP"))
	require.NoError(t, err)

	require.True(t, whole.conflicts(running(store.ActionFlatten, "")))
	require.True(t, whole.conflicts(running(store.ActionDelistFlatten, "BTC-USDT-SWAP")), "整组清仓遇到运行中的单标的清仓算忙")
	require.True(t, reduce.conflicts(running(store.ActionDelistFlatten, "BTC-USDT-SWAP")))
	require.True(t, delistBTC.conflicts(running(store.ActionFlatten, "")), "单标的清仓遇到整组清仓算忙")
	require.True(t, delistBTC.conflicts(running(store.ActionReduce, "")))
	require.True(t, delistBTC.conflicts(running(store.ActionDelistFlatten, "BTC-USDT-SWAP")), "同一标的")
	require.False(t, delistBTC.conflicts(running(store.ActionDelistFlatten, "ETH-USDT-SWAP")), "不同标的的单标的清仓不互相冲突")
	require.False(t, whole.conflicts(running(store.ActionManualOrder, "")))
}

// 同一个动作号在 FAILED、PARTIAL 后重放：目标数量沿用第一次算好的，不按当前持仓重算再减一次。
func TestReduceReplayAfterPartialKeepsOriginalTargets(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	command := reduceCommand("reduce-2", "0.5")
	first, err := fixture.service().ReduceLogicalAccount(context.Background(), command)
	require.NoError(t, err)
	require.Equal(t, []string{"BTC-USDT-SPOT:SELL:1", "BTC-USDT-SWAP:SELL:1.5"}, placed(fixture))

	for _, status := range []string{store.ActionStatusPartial, store.ActionStatusFailed} {
		// 第一轮成交了一部分：现货剩 1.5（目标 1），合约剩 2.25（目标 1.5）。
		fixture.orders.specs = nil
		require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_operator_actions SET c_status = ? WHERE c_action_id = 'reduce-2'`, status).Error)
		require.NoError(t, fixture.store.DBForTest().Exec(`DELETE FROM t_trade_orders WHERE c_owner_id = 'reduce-2'`).Error)
		account, err := fixture.store.GetTradingAccountByID(context.Background(), "account-a")
		require.NoError(t, err)
		account.Snapshot.Balances = []store.AssetBalance{
			{Wallet: "UNIFIED", Asset: "USDT", Available: "1000", Total: "1000"},
			{Wallet: "UNIFIED", Asset: "BTC", Available: "1.5", Total: "1.5"},
		}
		require.NoError(t, fixture.store.Transaction(context.Background(), func(tx *store.Tx) error {
			if err := storetest.SeedAccount(tx, "space-1", "account-a", storetest.AccountState{
				Ready: true, Snapshot: account.Snapshot, SnapshotSourceTime: fixture.now.UnixMilli(), LastSyncAt: fixture.now.UnixMilli(),
			}); err != nil {
				return err
			}
			return tx.UpsertPosition(store.PositionRecord{
				SpaceID: "space-1", TradingAccountID: "account-a", MarketType: "swap", ExchangeSymbol: "BTCUSDT", PositionSide: "NET",
				SignedQuantity: "2.25", EntryPrice: "100", MarkPrice: "100", Leverage: "5", MarginMode: "CROSS", ExchangeUpdatedAt: fixture.now.UnixMilli(),
			})
		}))

		_, err = fixture.service().ReduceLogicalAccount(context.Background(), command)

		require.NoError(t, err, status)
		require.Equal(t, []string{"BTC-USDT-SPOT:SELL:0.5", "BTC-USDT-SWAP:SELL:0.75"}, placed(fixture), "只补到原目标，不按当前持仓再减一半（%s）", status)
	}
	require.Equal(t, "1", first.ReduceTargets["account-a|BTC-USDT-SPOT"])
}

// 只平一个标的时，账户里别的已不可交易的受管现货不算这次的剩余，不会让清仓空转。
func TestSingleInstrumentRemainingIgnoresOtherDelistedSpotAsset(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	ctx := context.Background()
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		eth := fixture.instrument("account-a")
		eth.MarketType, eth.ExchangeSymbol, eth.InstrumentID, eth.BaseAsset, eth.Status = "spot", "ETHUSDT", "ETH-USDT-SPOT", "ETH", "BREAK"
		if err := tx.UpsertInstrument(eth); err != nil {
			return err
		}
		return storetest.CreateFilledOrder(tx, store.OrderRecord{
			SpaceID: "space-1", TradingAccountID: "account-a", OrderID: "bought-eth", ClientOrderID: "bought-eth",
			Exchange: "binance", MarketType: "spot", ExchangeSymbol: "ETHUSDT", InstrumentID: "ETH-USDT-SPOT",
			OrderType: "MARKET", Side: "BUY", Quantity: "4", FilledQuantity: "4", ReferencePrice: "100",
			State: "FILLED", OwnerType: "OPERATOR", OwnerID: "action-0", LogicalAccountID: "logical-1", Version: 1,
		})
	}))
	account, err := fixture.store.GetTradingAccountByID(ctx, "account-a")
	require.NoError(t, err)
	account.Snapshot.Balances = append(account.Snapshot.Balances, store.AssetBalance{Wallet: "UNIFIED", Asset: "ETH", Available: "4", Total: "4"})
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		return storetest.SeedAccount(tx, "space-1", "account-a", storetest.AccountState{
			Ready: true, Snapshot: account.Snapshot, SnapshotSourceTime: fixture.now.UnixMilli(), LastSyncAt: fixture.now.UnixMilli(),
		})
	}))
	fixture.block(t, "swap", "BTCUSDT")
	command := delistCommand("delist-2", "BTC-USDT-SWAP")

	result, err := fixture.service().DelistFlattenLogicalAccount(ctx, command)

	require.NoError(t, err)
	for _, remaining := range result.Accounts[0].Remaining {
		require.NotEqual(t, "ETH", remaining.Asset, "范围外的已下架现货不算剩余")
	}
	require.Equal(t, []string{"BTC-USDT-SWAP:SELL:3"}, placed(fixture))
}

// 下架清仓要求标的必填且在成员标的表里可解析；减仓比例必须在 (0, 1) 内。
func TestFlattenScopeValidation(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	missing := delistCommand("delist-3", "NOPE-USDT-SWAP")
	_, err := fixture.service().DelistFlattenLogicalAccount(context.Background(), missing)
	require.ErrorIs(t, err, ErrInvalidCommand)

	emptyInstrument := delistCommand("delist-empty", "")
	_, err = fixture.service().DelistFlattenLogicalAccount(context.Background(), emptyInstrument)
	require.ErrorIs(t, err, ErrInvalidCommand)

	for _, badRatio := range []string{"0", "1", "-0.1", "1.5"} {
		_, err = fixture.service().ReduceLogicalAccount(context.Background(), reduceCommand("reduce-bad-"+badRatio, badRatio))
		require.ErrorIs(t, err, ErrInvalidCommand, badRatio)
	}
}

// 运行中的减仓遇到比例不同的减仓请求：返回忙，不能把别的比例的进度当成这次的。
func TestRunningReduceWithDifferentRatioIsBusy(t *testing.T) {
	running := store.OperatorActionRecord{
		ActionID: "r1", ActionType: store.ActionReduce, Status: store.ActionStatusRunning,
		RequestJSON: `{"logical_account_id":"logical-1","reduce_ratio":"0.1"}`,
	}
	service := &Service{}
	same, err := service.newReducePlan(reduceCommand("r2", "0.1"))
	require.NoError(t, err)
	other, err := service.newReducePlan(reduceCommand("r3", "0.3"))
	require.NoError(t, err)

	_, handled, err := same.reuseRunning(running)
	require.True(t, handled)
	require.NoError(t, err)
	_, handled, err = other.reuseRunning(running)
	require.True(t, handled)
	require.ErrorIs(t, err, ErrLogicalAccountBusy)
}

// 套利底仓：现货和永续对冲腿都不参与清仓，不会平掉对冲腿而留下没对冲的底仓现货。
func TestFlattenKeepsArbitrageBaseAndItsHedgeLeg(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_fund_settings_json = '{"arbitrage_base_assets":["BTC"]}'`).Error)

	result, err := fixture.service().FlattenLogicalAccount(context.Background(), flattenCommand("flatten-base"))

	require.NoError(t, err)
	require.Empty(t, placed(fixture), "底仓现货和永续对冲腿都不动")
	require.Equal(t, store.ActionStatusCompleted, result.Action.Status)
	require.Empty(t, result.Accounts[0].Remaining)
}

// 资金设置的数值字段坏了而底仓设置还在：清仓仍然不动底仓现货和永续对冲腿。
func TestFlattenKeepsArbitrageBaseWhenNumericSettingIsBroken(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_fund_settings_json = '{"arbitrage_base_assets":["BTC"],"reserve_ratio":"oops"}'`).Error)

	_, err := fixture.service().FlattenLogicalAccount(context.Background(), flattenCommand("flatten-broken-number"))

	require.NoError(t, err)
	require.Empty(t, placed(fixture), "数值字段坏了排除资产照样不动")
}

// 排除字段本身坏了：无从知道排除哪些资产，清仓不下单，动作失败。
func TestFlattenDoesNotTradeWhenExclusionSettingIsUnreadable(t *testing.T) {
	fixture := newMixedFlattenFixture(t)
	require.NoError(t, fixture.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_fund_settings_json = '{"arbitrage_base_assets":"BTC"}'`).Error)

	result, err := fixture.service().FlattenLogicalAccount(context.Background(), flattenCommand("flatten-broken-exclusion"))

	require.NoError(t, err, "设置坏了不是模块级故障，不能让 operator 一直未就绪")
	require.Empty(t, placed(fixture), "排除字段读不出来不下单")
	require.Equal(t, store.ActionStatusFailed, result.Action.Status, "直接以失败结束，不一直 RUNNING 被每秒重试")
	require.Contains(t, result.Accounts[0].Error, "套利底仓")
}
