package target

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/ordersettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// bookPriceStub 是带买一卖一的报价替身。
type bookPriceStub struct {
	targetPriceStub
	bid, ask shared.Decimal
}

func (s bookPriceStub) Book(context.Context, string, exchange.SymbolKey) (shared.Decimal, shared.Decimal, error) {
	return s.bid, s.ask, nil
}

func newBookPrices() bookPriceStub {
	return bookPriceStub{
		targetPriceStub: targetPriceStub{price: shared.MustDecimal("100")},
		bid:             shared.MustDecimal("99.9"), ask: shared.MustDecimal("100.1"),
	}
}

const restingSettings = `{"order_mode":"MARKET","min_notional_swap":"0","resting_ratio":"1"}`

// restingExecutor 用带买一卖一的报价；一轮之内不受批间隔限制。
func (f *targetFixture) restingExecutor() *Executor {
	executor := f.executor()
	executor.MinBatchInterval = 0
	executor.Prices = newBookPrices()
	return executor
}

func (f *targetFixture) restingOrder(t *testing.T, orderID, side, quantity, filled string, submittedAt time.Time) {
	t.Helper()
	state := "OPEN"
	if filled != "0" {
		state = "PARTIALLY_FILLED"
	}
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: orderID, TradingAccountID: "account-a", LogicalAccountID: "logical-1", InstanceID: "runner-1",
		ClientOrderID: orderID, ExchangeOrderID: "exchange-" + orderID, Exchange: "binance", MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
		OrderType: "LIMIT", TimeInForce: "GTC", Side: side, Quantity: quantity, LimitPrice: strPtr("99.9"), ReferencePrice: "100",
		FilledQuantity: filled, OwnerType: "TARGET", OwnerID: "target-current", State: state, SubmittedAt: submittedAt.UnixMilli(), Version: 1,
	})
}

// 加仓的一片按预算挑中后改成挂单：限价 + GTC，买单挂买一价。
func TestRestingBuyIsLimitGTCAtBestBid(t *testing.T) {
	f := swapPolicyFixture(t, restingSettings)
	f.position(t, "account-a", "BTCUSDT", "100")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	_, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Len(t, f.orders.specs, 1)
	spec := f.orders.specs[0]
	require.Equal(t, exchange.OrderTypeLimit, spec.Type)
	require.Equal(t, exchange.FillPolicyGTC, spec.FillPolicy)
	require.Equal(t, "99.9", spec.LimitPrice.String())
	require.Equal(t, "10", spec.Quantity.String())
}

func TestRestingSellIsLimitGTCAtBestAsk(t *testing.T) {
	f := swapPolicyFixture(t, restingSettings)
	f.position(t, "account-a", "BTCUSDT", "120")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	_, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Len(t, f.orders.specs, 1)
	require.Equal(t, exchange.SideSell, f.orders.specs[0].Side)
	require.Equal(t, "100.1", f.orders.specs[0].LimitPrice.String())
}

// 建仓、清仓不挂单，没有买一卖一的报价来源时退回普通下单。
func TestRestingIsSkippedForOpeningClosingAndWithoutABook(t *testing.T) {
	opening := swapPolicyFixture(t, restingSettings)
	opening.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
	_, err := opening.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeMarket, opening.orders.specs[0].Type, "建仓不挂单")

	closing := swapPolicyFixture(t, restingSettings)
	closing.position(t, "account-a", "BTCUSDT", "10")
	closing.target(t, nil)
	_, err = closing.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeMarket, closing.orders.specs[0].Type, "清仓不挂单")

	noBook := swapPolicyFixture(t, restingSettings)
	noBook.position(t, "account-a", "BTCUSDT", "100")
	noBook.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	executor := noBook.executor()
	executor.MinBatchInterval = 0
	_, err = executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeMarket, noBook.orders.specs[0].Type, "取不到买一卖一，退回普通下单")
}

func TestRestingRatioZeroNeverRests(t *testing.T) {
	f := swapPolicyFixture(t, `{"order_mode":"MARKET","min_notional_swap":"0"}`)
	f.position(t, "account-a", "BTCUSDT", "100")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	_, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeMarket, f.orders.specs[0].Type)
}

// 挂单的剩余量当作已在路上：整笔差额都有挂单覆盖时不再下单，目标定为已收敛，唤醒时间取到有效期末。
func TestRestingOrderCoveringTheWholeDifferenceStopsFurtherOrders(t *testing.T) {
	f := swapPolicyFixture(t, restingSettings)
	f.now = time.Now().UTC()
	f.position(t, "account-a", "BTCUSDT", "100")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	f.restingOrder(t, "resting-1", "BUY", "10", "0", f.now)
	result, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Empty(t, f.orders.specs, "挂单覆盖了整笔差额，不再追加吃单")
	require.Empty(t, f.orders.canceled)
	require.Equal(t, StatusConverged, result.Status)
	require.Greater(t, result.RetryAfter, 30*time.Minute)
}

// 挂单部分成交：成交的部分已在持仓里，剩下的挂单量仍然覆盖剩下的差额，不超买。
func TestPartiallyFilledRestingOrderDoesNotCauseOverbuy(t *testing.T) {
	f := swapPolicyFixture(t, restingSettings)
	f.now = time.Now().UTC()
	f.position(t, "account-a", "BTCUSDT", "104")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	f.restingOrder(t, "resting-1", "BUY", "10", "4", f.now)
	_, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Empty(t, f.orders.specs, "剩余挂单 6 正好等于剩余差额 6")
	require.Empty(t, f.orders.canceled)
}

// 挂单只覆盖一部分差额：差额扣掉挂单剩余量后，其余部分照常下单（不再挂单）。
func TestRestingOrderCoveringPartOfTheDifferenceLeavesTheRestToTheTaker(t *testing.T) {
	f := swapPolicyFixture(t, restingSettings)
	f.now = time.Now().UTC()
	f.position(t, "account-a", "BTCUSDT", "100")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	f.restingOrder(t, "resting-1", "BUY", "4", "0", f.now)
	_, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Len(t, f.orders.specs, 1)
	require.Equal(t, "6", f.orders.specs[0].Quantity.String(), "差额 10 − 挂单剩余 4")
	require.Equal(t, exchange.OrderTypeMarket, f.orders.specs[0].Type, "这个标的已经有挂单，不再挂")
}

// 标的已经到位（挂单之外的成交补上了）或差额反向时，挂着的单会买多或卖多：撤掉。
func TestStaleRestingOrdersAreCancelled(t *testing.T) {
	for name, position := range map[string]string{"已到位": "110", "反向": "120", "挂单超出差额": "108"} {
		f := swapPolicyFixture(t, restingSettings)
		f.now = time.Now().UTC()
		f.position(t, "account-a", "BTCUSDT", position)
		f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
		f.restingOrder(t, "resting-1", "BUY", "10", "0", f.now)
		result, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
		require.NoError(t, err, name)
		require.Equal(t, []string{"resting-1"}, f.orders.canceled, name)
		require.Equal(t, StatusConverging, result.Status, name)
		require.Empty(t, f.orders.specs, name)
	}
}

// 超过挂单寿命的挂单撤掉；没到期时唤醒时间取到期时刻。
func TestRestingTTLCancelsExpiredOrdersAndWakesAtExpiry(t *testing.T) {
	settings := `{"order_mode":"MARKET","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":600}`
	expired := swapPolicyFixture(t, settings)
	expired.now = time.Now().UTC()
	expired.position(t, "account-a", "BTCUSDT", "100")
	expired.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	expired.restingOrder(t, "resting-1", "BUY", "10", "0", expired.now.Add(-700*time.Second))
	_, err := expired.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, []string{"resting-1"}, expired.orders.canceled)

	fresh := swapPolicyFixture(t, settings)
	fresh.now = time.Now().UTC()
	fresh.position(t, "account-a", "BTCUSDT", "100")
	fresh.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	fresh.restingOrder(t, "resting-1", "BUY", "10", "0", fresh.now.Add(-100*time.Second))
	result, err := fresh.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Empty(t, fresh.orders.canceled)
	require.Equal(t, StatusConverged, result.Status)
	require.InDelta(t, float64(500*time.Second), float64(result.RetryAfter), float64(2*time.Second), "到期时刻早于有效期末")
}

// 人工单（OPERATOR）不是执行器的：挂单逻辑不会撤它，组合按冲突规则暂停。
func TestRestingLogicNeverCancelsOperatorOrders(t *testing.T) {
	f := swapPolicyFixture(t, restingSettings)
	f.now = time.Now().UTC()
	f.position(t, "account-a", "BTCUSDT", "110")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "manual-1", TradingAccountID: "account-a", LogicalAccountID: "logical-1",
		ClientOrderID: "manual-1", Exchange: "binance", MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
		OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "10", LimitPrice: strPtr("90"), ReferencePrice: "100",
		OwnerType: "OPERATOR", OwnerID: "action-1", State: "OPEN", SubmittedAt: f.now.UnixMilli(), Version: 1,
	})
	result, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusPaused, result.Status)
	require.Empty(t, f.orders.canceled)
}

// 挑选：每个方向单独按预算挑，同一个种子结果相同。
func TestPickRestingIsReproducibleAndFollowsPerDirectionBudget(t *testing.T) {
	var actions []laneAction
	desired := make(map[string]desiredTarget)
	positions := make(map[string]shared.Decimal)
	add := func(symbol string, delta string) {
		id := symbol + "-USDT-SWAP"
		desired[id] = desiredTarget{Quantity: shared.MustDecimal("200")}
		positions[id] = shared.MustDecimal("100")
		actions = append(actions, laneAction{
			instrument: store.InstrumentRecord{InstrumentID: id, MarketType: "swap"},
			delta:      shared.MustDecimal(delta),
		})
	}
	for _, symbol := range []string{"A", "B", "C", "D"} {
		add(symbol, "10")
	}
	for _, symbol := range []string{"E", "F"} {
		add(symbol, "-10")
	}
	members := []memberState{{positions: positions}}
	settings, err := ordersettings.Parse(`{"resting_ratio":"0.5"}`)
	require.NoError(t, err)
	env := &laneEnv{settings: settings}
	notional := func(action laneAction) (shared.Decimal, bool) {
		return action.delta.Abs().Mul(shared.MustDecimal("100")), true
	}
	target := store.LogicalAccountTargetRecord{LogicalAccountID: "logical-1", TargetID: "target-1"}

	now := time.Now().UTC()
	picked := pickResting(env, target, now, actions, desired, members, notional)
	require.Equal(t, picked, pickResting(env, target, now, actions, desired, members, notional), "同一个种子结果相同")
	buys, sells := 0, 0
	for _, action := range actions {
		if _, ok := picked[action.instrument.InstrumentID]; ok {
			if action.delta.IsNegative() {
				sells++
			} else {
				buys++
			}
		}
	}
	require.Equal(t, 2, buys, "买方向 4 个标的，预算一半，挑 2 个")
	require.Equal(t, 1, sells, "卖方向 2 个标的，预算一半，挑 1 个")

	other := store.LogicalAccountTargetRecord{LogicalAccountID: "logical-1", TargetID: "target-2"}
	different := false
	for index := 0; index < 20 && !different; index++ {
		other.TargetID = fmt.Sprintf("target-%d", index)
		different = fmt.Sprint(pickResting(env, other, now, actions, desired, members, notional)) != fmt.Sprint(picked)
	}
	require.True(t, different, "换一个目标挑选的标的不同")
}

func TestRestingEligibleExcludesOpeningClosingAndReversal(t *testing.T) {
	instrument := store.InstrumentRecord{InstrumentID: "BTC-USDT-SWAP"}
	action := laneAction{instrument: instrument, delta: shared.MustDecimal("5")}
	members := func(position string) []memberState {
		return []memberState{{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal(position)}}}
	}
	target := func(quantity string) map[string]desiredTarget {
		return map[string]desiredTarget{"BTC-USDT-SWAP": {Quantity: shared.MustDecimal(quantity)}}
	}
	require.True(t, restingEligible(action, target("10"), members("5"), false, false, false), "加仓")
	require.False(t, restingEligible(action, target("10"), members("0"), false, false, false), "建仓")
	require.False(t, restingEligible(action, target("0"), members("5"), false, false, false), "清仓")
	require.False(t, restingEligible(action, nil, members("5"), false, false, false), "无目标清仓")
	require.False(t, restingEligible(action, target("10"), members("-5"), false, false, false), "反向")
	action.hasResting = true
	require.False(t, restingEligible(action, target("10"), members("5"), false, false, false), "已有挂单")
}

// 系统单（BNB 补买、稳定币调平）不是外部单也不是人工单：不会暂停组合，也不会被当成本目标的子单。
func TestSystemOrdersDoNotPauseTheLogicalAccountOrBlockTheTarget(t *testing.T) {
	f := swapPolicyFixture(t, restingSettings)
	f.now = time.Now().UTC()
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "system-1", TradingAccountID: "account-a", LogicalAccountID: "logical-1",
		ClientOrderID: "system-1", Exchange: "binance", MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
		OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "1", LimitPrice: strPtr("90"), ReferencePrice: "100",
		OwnerType: "SYSTEM", OwnerID: "bnb-reserve", State: "OPEN", SubmittedAt: f.now.UnixMilli(), Version: 1,
	})
	result, err := f.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Equal(t, "place", result.Action)
	require.Len(t, f.orders.specs, 1, "系统单不影响目标下单")
	require.Empty(t, f.orders.canceled, "也不会被当成本目标的挂单撤掉")
	logical, err := f.store.GetLogicalAccount(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "ACTIVE", logical.AutomationState())
}

// 挂单取不到买一卖一时退回伪市价，仍受最多尝试次数限制：已经有 4 笔零成交 IOC 就记未到位，不再下第 5 笔。
func TestRestingFallbackToPseudoMarketStillHonoursMaxAttempts(t *testing.T) {
	f := swapPolicyFixture(t, `{"min_notional_swap":"0","resting_ratio":"1"}`)
	f.now = time.Now().UTC()
	f.position(t, "account-a", "BTCUSDT", "100")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	for attempt := 0; attempt < 4; attempt++ {
		f.iocChild(t, "ioc-a"+string(rune('a'+attempt)), "10", "0", attempt)
		f.iocChildOn(t, "account-b", "okx", "BTC-USDT-SWAP", "ioc-b"+string(rune('a'+attempt)), "10", "0", attempt)
	}
	executor := f.executor() // 没有买一卖一的报价来源：挂单取不到价格
	executor.MinBatchInterval = 0
	result, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Empty(t, f.orders.specs, "次数用满，不再下第 5 笔")
	require.Equal(t, StatusBlocked, result.Status)
	target, err := f.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Contains(t, target.BlockedTargets[0].Reason, "未到位")
	require.Len(t, executor.warned, 1)
}

// 取不到买一卖一、次数没用完时，退回的伪市价单按已有次数继续往上加滑点。
func TestRestingFallbackContinuesTheAttemptCount(t *testing.T) {
	f := swapPolicyFixture(t, `{"min_notional_swap":"0","resting_ratio":"1"}`)
	f.now = time.Now().UTC()
	f.position(t, "account-a", "BTCUSDT", "100")
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"}})
	f.iocChild(t, "ioc-0", "10", "0", 0)
	f.iocChildOn(t, "account-b", "okx", "BTC-USDT-SWAP", "ioc-b0", "10", "0", 0)
	executor := f.executor()
	executor.MinBatchInterval = 0
	_, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Len(t, f.orders.specs, 1)
	require.Equal(t, 2, f.orders.specs[0].Attempt, "两个成员各一笔零成交 IOC，按标的数是第 2 次")
	require.Equal(t, exchange.FillPolicyIOC, f.orders.specs[0].FillPolicy)
}

// 组合上挂着系统单时，收敛的快路径（只在等本目标子单时不加载成员、不逐个标的计算）照常生效。
func TestSystemOrdersDoNotDefeatTheWaitingFastPath(t *testing.T) {
	f := swapPolicyFixture(t, restingSettings)
	f.now = time.Now().UTC()
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
	target, err := f.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "child-open", TradingAccountID: "account-a", LogicalAccountID: "logical-1", InstanceID: "runner-1",
		ClientOrderID: "child-open", Exchange: "binance", MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
		OrderType: "MARKET", Side: "BUY", Quantity: "5", ReferencePrice: "100",
		OwnerType: "TARGET", OwnerID: target.TargetID, State: "OPEN", SubmittedAt: f.now.UnixMilli(), Version: 1,
	})
	waiting, err := f.executor().waitingOnChildren(context.Background(), "space-1", "logical-1", target)
	require.NoError(t, err)
	require.True(t, waiting)
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "system-1", TradingAccountID: "account-a", LogicalAccountID: "logical-1",
		ClientOrderID: "system-1", Exchange: "binance", MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
		OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "1", LimitPrice: strPtr("90"), ReferencePrice: "100",
		OwnerType: "SYSTEM", OwnerID: "stable-rebalance", State: "OPEN", SubmittedAt: f.now.UnixMilli(), Version: 1,
	})
	waiting, err = f.executor().waitingOnChildren(context.Background(), "space-1", "logical-1", target)
	require.NoError(t, err)
	require.True(t, waiting, "挂着系统单，快路径照常")
}

// 挂单到期：先撤单（等待），撤单结束、标的到位后回到原来的状态——这里还有一个真实阻塞的标的，所以回到 BLOCKED。
func TestRestingExpiryGoesFromWaitBackToBlocked(t *testing.T) {
	f := newMixedExecutorFixture(t)
	f.setOrderSettings(t, `{"order_mode":"MARKET","min_notional_spot":"0","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":600}`)
	f.now = time.Now().UTC()
	// BTC 现货买单金额低于交易所最小名义金额（真实阻塞）；BTC 合约有一张挂单。
	require.NoError(t, f.store.DBForTest().Exec("UPDATE t_trade_instruments SET c_min_notional = '100000' WHERE c_instrument_id = 'BTC-USDT-SPOT'").Error)
	f.target(t, []store.InstrumentQuantity{
		{InstrumentID: "BTC-USDT-SWAP", Quantity: "110"},
		{InstrumentID: "BTC-USDT-SPOT", Quantity: "1"},
	})
	f.setSwapPosition("BTCUSDT", "100")
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "resting-1", TradingAccountID: "account-a", LogicalAccountID: "logical-1", InstanceID: "runner-1",
		ClientOrderID: "resting-1", Exchange: "binance", MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
		OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "10", LimitPrice: strPtr("99.9"), ReferencePrice: "100",
		OwnerType: "TARGET", OwnerID: "target-current", State: "OPEN", SubmittedAt: f.now.UnixMilli(), Version: 1,
	})
	executor := f.restingExecutor()

	// 挂单还在寿命内：只剩挂单和一个真实阻塞 → BLOCKED，唤醒时间取到挂单到期。
	first, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusBlocked, first.Status)
	require.InDelta(t, float64(10*time.Minute), float64(first.RetryAfter), float64(2*time.Second))

	// 挂单到期：撤单，目标进入等待。
	f.now = f.now.Add(10*time.Minute + time.Second)
	waiting, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "wait", waiting.Action)
	require.Equal(t, []string{"resting-1"}, f.orders.canceled)

	// 撤单结束、合约这一腿已经到位：回到 BLOCKED（现货那个真实阻塞还在），不再有挂单。
	require.NoError(t, f.store.DBForTest().Exec("UPDATE t_trade_orders SET c_state = 'CANCELED', c_finished_at = ? WHERE c_order_id = 'resting-1'", f.now.UnixMilli()).Error)
	f.setSwapPosition("BTCUSDT", "110")
	last, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusBlocked, last.Status)
	require.Empty(t, f.orders.specs)
}

// 持仓只剩不够最小下单金额的零头时，这一单其实是建仓，不挂单。
func TestPickRestingSkipsDustBelowMinNotional(t *testing.T) {
	instrument := store.InstrumentRecord{InstrumentID: "ETH-USDT-SPOT", MarketType: "spot", BaseAsset: "ETH", MinExchangeQuantity: "0.0001", MinNotional: "5"}
	members := func(position string) []memberState {
		return []memberState{{positions: map[string]shared.Decimal{"ETH-USDT-SPOT": shared.MustDecimal(position)}}}
	}
	require.True(t, belowMinNotional(laneAction{instrument: instrument}, members("0.0048"), shared.MustDecimal("1000")))
	require.False(t, belowMinNotional(laneAction{instrument: instrument}, members("0.006"), shared.MustDecimal("1000")))
	require.False(t, belowMinNotional(laneAction{instrument: instrument}, members("-1"), shared.MustDecimal("1000")))
}

// 建仓、清仓双开关独立生效：
//   - 仅开 resting_allow_open：0 → 非 0 走限价 GTC 挂单，清仓（目标消失）仍走吃单；
//   - 仅开 resting_allow_close：目标消失（!ok）走带 ReduceOnly 的限价 GTC 挂单，建仓仍走吃单；
//   - 反向开仓、多成员异号持仓、下架名单 reduceOnly、多成员清仓始终强制吃单。
func TestRestingAllowOpenAndCloseIndependentlyAndSafetyGuards(t *testing.T) {
	openOnlySettings := `{"order_mode":"MARKET","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":300,"resting_allow_open":true}`
	closeOnlySettings := `{"order_mode":"MARKET","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":300,"resting_allow_close":true}`
	bothSettings := `{"order_mode":"MARKET","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":300,"resting_allow_open":true,"resting_allow_close":true}`

	// 1. 仅允许建仓挂单：建仓挂买一 GTC，空目标清仓仍吃单。
	fOpen := swapPolicyFixture(t, openOnlySettings)
	fOpen.now = time.Now().UTC()
	fOpen.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
	_, err := fOpen.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Len(t, fOpen.orders.specs, 1)
	require.Equal(t, exchange.OrderTypeLimit, fOpen.orders.specs[0].Type)
	require.Equal(t, exchange.FillPolicyGTC, fOpen.orders.specs[0].FillPolicy)
	require.Equal(t, "99.9", fOpen.orders.specs[0].LimitPrice.String())

	fOpenNoClose := swapPolicyFixture(t, openOnlySettings)
	fOpenNoClose.now = time.Now().UTC()
	fOpenNoClose.position(t, "account-a", "BTCUSDT", "10")
	fOpenNoClose.target(t, nil)
	_, err = fOpenNoClose.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeMarket, fOpenNoClose.orders.specs[0].Type, "未开清仓开关时清仓必须吃单")

	// 2. 仅允许清仓挂单：标的从目标中消失（!ok）触发清仓挂单且带 ReducePositionOnly；建仓仍吃单。
	fClose := swapPolicyFixture(t, closeOnlySettings)
	fClose.now = time.Now().UTC()
	fClose.position(t, "account-a", "BTCUSDT", "10")
	fClose.target(t, nil)
	_, err = fClose.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Len(t, fClose.orders.specs, 1)
	require.Equal(t, exchange.OrderTypeLimit, fClose.orders.specs[0].Type, "空目标清仓应挂卖一 GTC")
	require.Equal(t, exchange.FillPolicyGTC, fClose.orders.specs[0].FillPolicy)
	require.Equal(t, exchange.SideSell, fClose.orders.specs[0].Side)
	require.Equal(t, "100.1", fClose.orders.specs[0].LimitPrice.String())
	require.True(t, fClose.orders.specs[0].ReducePositionOnly, "永续清仓挂单必须带只减仓标记")

	fCloseNoOpen := swapPolicyFixture(t, closeOnlySettings)
	fCloseNoOpen.now = time.Now().UTC()
	fCloseNoOpen.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"}})
	_, err = fCloseNoOpen.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeMarket, fCloseNoOpen.orders.specs[0].Type, "未开建仓开关时建仓必须吃单")

	// 3. 反向开仓仍强制吃单。
	fRev := swapPolicyFixture(t, bothSettings)
	fRev.now = time.Now().UTC()
	fRev.position(t, "account-a", "BTCUSDT", "10")
	fRev.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "-10"}})
	_, err = fRev.restingExecutor().Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeMarket, fRev.orders.specs[0].Type, "反向开仓不得挂单")

	// 4. restingEligible 细粒度安全守卫：下架 reduceOnly、多成员清仓、多成员异号持仓一律返回 false；单成员持仓 + 另一成员零头允许清仓挂单。
	inst := store.InstrumentRecord{InstrumentID: "BTC-USDT-SWAP", MinExchangeQuantity: "1", ExchangeQuantityStep: "1"}
	act := laneAction{instrument: inst, delta: shared.MustDecimal("-10"), reducing: true}
	require.False(t, restingEligible(act, nil, []memberState{
		{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("10")}, reduceOnly: map[string]bool{"BTC-USDT-SWAP": true}},
	}, true, true, false), "下架名单标的必须吃单")
	require.False(t, restingEligible(act, nil, []memberState{
		{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("10")}},
		{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("5")}},
	}, true, true, false), "多成员清仓不得挂单")
	require.True(t, restingEligible(act, nil, []memberState{
		{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("10")}},
		{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("0.2")}},
	}, true, true, false), "仅 1 个成员持有可交易量、另一成员为不可交易零头时允许清仓挂单")
	require.False(t, restingEligible(act, nil, []memberState{
		{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("10")}},
		{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("-2")}},
	}, true, true, false), "多成员异号持仓不得挂单")
	require.False(t, restingEligible(act, nil, []memberState{
		{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("10")}},
	}, true, true, true), "配对退场抑制时不得挂单")
}

// 配对退场双腿保护（P0-2 & P1-A）：
//   - 上一份非空正式目标是配对目标时，无论是空目标清仓还是直接切换到普通非空目标，整组合建仓与清仓都禁止挂单；
//   - 上一份非空正式目标是普通目标时，建仓/清仓挂单照常生效。
func TestRestingOpenCloseSuppressedWhenPriorTargetHadPairs(t *testing.T) {
	bothSettings := `{"order_mode":"MARKET","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":300,"resting_allow_open":true,"resting_allow_close":true}`
	ctx := context.Background()

	recordHistory := func(t *testing.T, f *targetFixture, targetID, weightsJSON string, recordedAt time.Time) {
		t.Helper()
		require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
			return tx.InsertTargetHistory(store.TargetHistoryRecord{
				SpaceID: "space-1", TargetID: targetID, LogicalAccountID: "logical-1",
				InstanceID: "runner-1", SessionID: "session-1", SessionStartedAt: 1_000, StrategyID: "strat-1",
				BarEndTime: recordedAt.Add(-time.Minute).UnixMilli(), ValidUntil: recordedAt.Add(time.Hour).UnixMilli(),
				RequestHash: "hash-" + targetID, SignalTime: recordedAt.UnixMilli(),
				WeightsJSON: weightsJSON, Equity: "10000", EquitySourceTime: recordedAt.UnixMilli(),
				ReferencePricesJSON: "{}", QuantityTargetsJSON: "[]", RecordedAt: recordedAt.UnixMilli(),
			})
		}))
	}

	// 1. 配对目标 → 空目标清仓：PriorTargetHadPairs=true，强制吃单。
	fEmpty := swapPolicyFixture(t, bothSettings)
	fEmpty.now = time.Now().UTC()
	fEmpty.position(t, "account-a", "BTCUSDT", "10")
	recordHistory(t, fEmpty, "target-prev-pair", `[{"instrument_id":"BTC-USDT-SWAP","market_type":"swap","target_weight":"0.5","pair_id":"p1"}]`, fEmpty.now.Add(-time.Hour))
	fEmpty.target(t, nil)
	_, err := fEmpty.restingExecutor().Converge(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeMarket, fEmpty.orders.specs[0].Type, "配对空目标清仓必须走吃单")

	// 2. 配对目标 → 直接切普通非空目标（历史表里已写入当前普通非空目标）：
	// PriorTargetHadPairs 排除当前 target_id 后仍检出上一份配对，旧腿平仓与新腿建仓均强制吃单。
	fSwitch := swapPolicyFixture(t, bothSettings)
	fSwitch.now = time.Now().UTC()
	fSwitch.position(t, "account-a", "BTCUSDT", "10")
	recordHistory(t, fSwitch, "target-prev-pair", `[{"instrument_id":"BTC-USDT-SWAP","market_type":"swap","target_weight":"0.5","pair_id":"p1"}]`, fSwitch.now.Add(-time.Hour))
	recordHistory(t, fSwitch, "target-current", `[{"instrument_id":"ETH-USDT-SWAP","market_type":"swap","target_weight":"0.5"}]`, fSwitch.now)
	fSwitch.target(t, []store.InstrumentQuantity{{InstrumentID: "ETH-USDT-SWAP", Quantity: "5"}})
	_, err = fSwitch.restingExecutor().Converge(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.NotEmpty(t, fSwitch.orders.specs)
	for _, spec := range fSwitch.orders.specs {
		require.Equal(t, exchange.OrderTypeMarket, spec.Type, "配对切普通目标时旧腿与新腿均不得挂单：%s", spec.InstrumentID)
	}

	// 3. 普通目标 → 普通清仓：PriorTargetHadPairs=false，清仓挂单照常生效。
	fNormal := swapPolicyFixture(t, bothSettings)
	fNormal.now = time.Now().UTC()
	fNormal.position(t, "account-a", "BTCUSDT", "10")
	recordHistory(t, fNormal, "target-prev-normal", `[{"instrument_id":"BTC-USDT-SWAP","market_type":"swap","target_weight":"0.5"}]`, fNormal.now.Add(-time.Hour))
	fNormal.target(t, nil)
	_, err = fNormal.restingExecutor().Converge(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderTypeLimit, fNormal.orders.specs[0].Type, "非配对历史目标时允许清仓挂单")
}

// 周期安全线与准入前统一检查（P0-3 & P1-B）：
//   - 1h 目标（ValidUntil - BarEndTime = 2h）配 TTL=3600s 时，实际到期被夹在 BarEndTime + 30m（半根 K 线）；
//   - 距离安全线不足 5s（或已超过）时，所有候选（含同向加仓）统一跳过挂单直接吃单。
func TestRestingOpenCloseHalfBarDeadlineCapAndUniformSkip(t *testing.T) {
	settings, err := ordersettings.Parse(`{"resting_ratio":"1","resting_ttl_seconds":3600,"resting_allow_open":true}`)
	require.NoError(t, err)
	barEnd := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	target := store.LogicalAccountTargetRecord{
		LogicalAccountID: "logical-1", TargetID: "target-1",
		BarEndTime: barEnd.UnixMilli(), ValidUntil: barEnd.Add(2 * time.Hour).UnixMilli(),
	}
	submittedAt := barEnd.Add(time.Minute)
	record := store.OrderRecord{SubmittedAt: submittedAt.UnixMilli()}
	expires := restingExpiresAt(record, target, settings)
	wantCap := barEnd.Add(30 * time.Minute)
	require.Equal(t, wantCap, expires, "TTL=3600s 应被周期安全线 30m 封顶")

	// 距安全线只剩 4 秒（< MinOpenCloseRestingTTL=5s）：连同向加仓也统一跳过挂单，防止白挂即撤。
	env := &laneEnv{settings: settings}
	actions := []laneAction{{
		instrument: store.InstrumentRecord{InstrumentID: "BTC-USDT-SWAP", MarketType: "swap"},
		delta:      shared.MustDecimal("10"),
	}}
	desired := map[string]desiredTarget{"BTC-USDT-SWAP": {Quantity: shared.MustDecimal("110")}}
	members := []memberState{{positions: map[string]shared.Decimal{"BTC-USDT-SWAP": shared.MustDecimal("100")}}}
	notional := func(laneAction) (shared.Decimal, bool) { return shared.MustDecimal("1000"), true }

	require.Empty(t, pickResting(env, target, wantCap.Add(-4*time.Second), actions, desired, members, notional), "距安全线不足 5s 统一不挂单")
	require.Empty(t, pickResting(env, target, wantCap.Add(time.Minute), actions, desired, members, notional), "超过安全线统一不挂单")
	require.Contains(t, pickResting(env, target, wantCap.Add(-10*time.Second), actions, desired, members, notional), "BTC-USDT-SWAP", "距安全线充足时允许挂单")
}

// 现货零头残留后重新建仓：allowOpen=true 时跳过 belowMinNotional 排除，允许建仓挂单。
func TestRestingAllowOpenSkipsSpotDustBelowMinNotional(t *testing.T) {
	settingsOpen, err := ordersettings.Parse(`{"resting_ratio":"1","resting_ttl_seconds":300,"resting_allow_open":true}`)
	require.NoError(t, err)
	settingsDefault, err := ordersettings.Parse(`{"resting_ratio":"1","resting_ttl_seconds":300}`)
	require.NoError(t, err)
	inst := store.InstrumentRecord{InstrumentID: "ETH-USDT-SPOT", MarketType: "spot", BaseAsset: "ETH", MinExchangeQuantity: "0.0001", MinNotional: "10"}
	actions := []laneAction{{instrument: inst, delta: shared.MustDecimal("1")}}
	desired := map[string]desiredTarget{"ETH-USDT-SPOT": {Quantity: shared.MustDecimal("1.004")}}
	members := []memberState{{positions: map[string]shared.Decimal{"ETH-USDT-SPOT": shared.MustDecimal("0.004")}}} // $4 < $10 零头
	notional := func(laneAction) (shared.Decimal, bool) { return shared.MustDecimal("1000"), true }
	target := store.LogicalAccountTargetRecord{LogicalAccountID: "logical-1", TargetID: "target-1"}

	require.Empty(t, pickResting(&laneEnv{settings: settingsDefault}, target, time.Now().UTC(), actions, desired, members, notional))
	require.Contains(t, pickResting(&laneEnv{settings: settingsOpen}, target, time.Now().UTC(), actions, desired, members, notional), "ETH-USDT-SPOT")
}

// 普通账户现货建仓挂单闭环（P0-4）：
// 挂单覆盖全部差额 → 目标 CONVERGED 但不提前归集现货资金 → TTL 到期撤单 → 转吃单成交 → 最终归集。
func TestRestingSpotOpenPreventsPrematureWalletCollectionUntilFilled(t *testing.T) {
	f := newMixedExecutorFixture(t)
	f.setOrderSettings(t, `{"order_mode":"MARKET","min_notional_spot":"0","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":60,"resting_allow_open":true}`)
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_execution_mode = 'LIVE', c_live_environment = 'PRODUCTION',
		c_credential_secret_id = 'secret-1', c_account_mode = 'BINANCE_STANDARD'`).Error)
	f.setSpotBalance("ETH", "0")
	f.now = time.Now().UTC()
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SPOT", Quantity: "3"}})
	transfer := &fakeTransfer{}
	executor := f.restingExecutor()
	executor.Transfers = transfer

	// 1. 下现货建仓买一 GTC 挂单。
	res1, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "place", res1.Action)
	require.Len(t, f.orders.specs, 1)
	require.Equal(t, exchange.OrderTypeLimit, f.orders.specs[0].Type)
	require.Equal(t, exchange.FillPolicyGTC, f.orders.specs[0].FillPolicy)
	require.Zero(t, transfer.collectCalls)

	// 2. 模拟挂单在簿（覆盖全部差额 3）：目标定为 CONVERGED，但因有现货挂单不得归集！
	f.orders.specs = nil
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "spot-rest-1", TradingAccountID: "account-a", LogicalAccountID: "logical-1", InstanceID: "runner-1",
		ClientOrderID: "spot-rest-1", ExchangeOrderID: "ex-spot-rest-1", Exchange: "binance", MarketType: "spot",
		InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT", OrderType: "LIMIT", TimeInForce: "GTC",
		Side: "BUY", Quantity: "3", LimitPrice: strPtr("99.9"), ReferencePrice: "100", FilledQuantity: "0",
		OwnerType: "TARGET", OwnerID: "target-current", State: "OPEN", SubmittedAt: f.now.UnixMilli(), Version: 1,
	})
	res2, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverged, res2.Status)
	require.Empty(t, f.orders.specs)
	require.Zero(t, transfer.collectCalls, "簿上还有本目标现货挂单时绝不能提前归集现货钱包")

	// 3. TTL（60s）到期：撤掉挂单进入等待。
	f.now = f.now.Add(61 * time.Second)
	res3, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "wait", res3.Action)
	require.Equal(t, []string{"spot-rest-1"}, f.orders.canceled)
	require.Zero(t, transfer.collectCalls)

	// 4. 挂单已撤（CANCELED）：本标的已挂过单（rested=true），改下吃单。
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trade_orders SET c_state = 'CANCELED', c_finished_at = ? WHERE c_order_id = 'spot-rest-1'`, f.now.UnixMilli()).Error)
	res4, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "place", res4.Action)
	require.Len(t, f.orders.specs, 1)
	require.Equal(t, exchange.OrderTypeMarket, f.orders.specs[0].Type, "挂单到期被撤后改吃单")

	// 5. 吃单成交，持仓到位，簿上无挂单：最终执行归集！
	f.orders.specs = nil
	f.setSpotBalance("BTC", "3")
	res5, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverged, res5.Status)
	require.Equal(t, 1, transfer.collectCalls, "全部完成后才归集现货钱包")
}

// P1-2 回归：建仓/清仓挂单开关都关闭且寿命为 0 的既有配置，簿上有同向现货挂单时仍照常归集，不阻塞历史配置资金回流。
func TestRestingDisabledSwitchesStillCollectSpotWalletWithZeroTTL(t *testing.T) {
	f := newMixedExecutorFixture(t)
	f.setOrderSettings(t, `{"order_mode":"MARKET","min_notional_spot":"0","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":0}`)
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_execution_mode = 'LIVE', c_live_environment = 'PRODUCTION',
		c_credential_secret_id = 'secret-1', c_account_mode = 'BINANCE_STANDARD'`).Error)
	f.setSpotBalance("BTC", "1")
	f.setSpotBalance("ETH", "0")
	f.now = time.Now().UTC()
	f.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SPOT", Quantity: "3"}})
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "spot-legacy-rest-1", TradingAccountID: "account-a", LogicalAccountID: "logical-1", InstanceID: "runner-1",
		ClientOrderID: "spot-legacy-rest-1", ExchangeOrderID: "ex-spot-legacy-rest-1", Exchange: "binance", MarketType: "spot",
		InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT", OrderType: "LIMIT", TimeInForce: "GTC",
		Side: "BUY", Quantity: "2", LimitPrice: strPtr("99.9"), ReferencePrice: "100", FilledQuantity: "0",
		OwnerType: "TARGET", OwnerID: "target-current", State: "OPEN", SubmittedAt: f.now.UnixMilli(), Version: 1,
	})
	transfer := &fakeTransfer{}
	executor := f.restingExecutor()
	executor.Transfers = transfer

	res, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverged, res.Status)
	require.Equal(t, 1, transfer.collectCalls, "两个新开关均关闭时，寿命 0 的旧配置应保持原有归集行为")
}

// P2-6 覆盖：开启 resting_allow_close 后，普通账户现货清仓卖单挂单期间不提前归集，卖单成交后再归集回款。
func TestRestingSpotClosePreventsPrematureWalletCollectionUntilFilled(t *testing.T) {
	f := newMixedExecutorFixture(t)
	f.setOrderSettings(t, `{"order_mode":"MARKET","min_notional_spot":"0","min_notional_swap":"0","resting_ratio":"1","resting_ttl_seconds":60,"resting_allow_close":true}`)
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trading_accounts SET c_execution_mode = 'LIVE', c_live_environment = 'PRODUCTION',
		c_credential_secret_id = 'secret-1', c_account_mode = 'BINANCE_STANDARD'`).Error)
	f.setSpotBalance("BTC", "3")
	f.setSpotBalance("ETH", "0")
	f.now = time.Now().UTC()
	// 记一笔先前目标的成交买单，使 BTC 成为受管现货资产（避免被当作用户自持资产跳过清仓）。
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "spot-prev-buy", TradingAccountID: "account-a", LogicalAccountID: "logical-1", InstanceID: "runner-1",
		ClientOrderID: "spot-prev-buy", ExchangeOrderID: "ex-spot-prev-buy", Exchange: "binance", MarketType: "spot",
		InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT", OrderType: "MARKET", Side: "BUY",
		Quantity: "3", FilledQuantity: "3", ReferencePrice: "100", OwnerType: "TARGET", OwnerID: "target-prev",
		State: "FILLED", SubmittedAt: f.now.Add(-time.Hour).UnixMilli(), Version: 1,
	})
	f.target(t, nil)
	transfer := &fakeTransfer{}
	executor := f.restingExecutor()
	executor.Transfers = transfer

	// 1. 下现货清仓卖一 GTC 挂单。
	res1, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, "place", res1.Action)
	require.Len(t, f.orders.specs, 1)
	require.Equal(t, exchange.OrderTypeLimit, f.orders.specs[0].Type)
	require.Equal(t, exchange.FillPolicyGTC, f.orders.specs[0].FillPolicy)
	require.Equal(t, exchange.SideSell, f.orders.specs[0].Side)
	require.Zero(t, transfer.collectCalls)

	// 2. 卖单在簿覆盖全部持仓：目标 CONVERGED，但不得提前归集（避免同一目标仅归集一次导致后续卖出回款滞留现货钱包）。
	f.orders.specs = nil
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "spot-close-rest-1", TradingAccountID: "account-a", LogicalAccountID: "logical-1", InstanceID: "runner-1",
		ClientOrderID: "spot-close-rest-1", ExchangeOrderID: "ex-spot-close-rest-1", Exchange: "binance", MarketType: "spot",
		InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT", OrderType: "LIMIT", TimeInForce: "GTC",
		Side: "SELL", Quantity: "3", LimitPrice: strPtr("100.1"), ReferencePrice: "100", FilledQuantity: "0",
		OwnerType: "TARGET", OwnerID: "target-current", State: "OPEN", SubmittedAt: f.now.UnixMilli(), Version: 1,
	})
	res2, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverged, res2.Status)
	require.Empty(t, f.orders.specs)
	require.Zero(t, transfer.collectCalls, "簿上还有本目标现货卖单时不得提前归集")

	// 3. 卖单成交，持仓清零且簿上无挂单：执行归集把卖出回款划回合约钱包。
	require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_trade_orders SET c_state = 'FILLED', c_filled_quantity = '3', c_finished_at = ? WHERE c_order_id = 'spot-close-rest-1'`, f.now.UnixMilli()).Error)
	f.setSpotBalance("BTC", "0")
	res3, err := executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverged, res3.Status)
	require.Equal(t, 1, transfer.collectCalls, "现货清仓卖单成交后应归集卖出回款")
}
