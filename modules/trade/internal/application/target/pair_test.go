package target

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/stretchr/testify/require"
)

const (
	longLeg  = "BTC-USDT-SWAP"
	shortLeg = "ETH-USDT-SWAP"
	spotLeg  = "BTC-USDT-SPOT"
)

// pairHarness 模拟交易所：下的单当场成交并反映到持仓，stuck 里的标的下了也不成交，fills 限制某个标的累计能成交多少。
type pairHarness struct {
	*targetFixture
	t         *testing.T
	executor  *Executor
	stuck     map[string]bool
	limit     map[string]string
	positions map[string]shared.Decimal
	targets   int
	reversals int
}

func newPairHarness(t *testing.T) *pairHarness {
	f := newMixedExecutorFixture(t)
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", MarketType: "swap", ExchangeSymbol: "ETHUSDT", InstrumentID: shortLeg, BaseAsset: "ETH", QuoteAsset: "USDT", SettlementAsset: "USDT",
			ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING", Linear: true, ContractValue: "1", ContractValueAsset: "ETH",
		})
	}))
	f.now = time.Now().UTC()
	h := &pairHarness{targetFixture: f, t: t, stuck: map[string]bool{}, limit: map[string]string{}, positions: map[string]shared.Decimal{}}
	h.executor = f.executor()
	h.executor.OnReversal = func(string, string, string, time.Time) { h.reversals++ }
	return h
}

func (h *pairHarness) set(instrumentID, quantity string) {
	h.positions[instrumentID] = shared.MustDecimal(quantity)
	switch instrumentID {
	case longLeg:
		h.setSwapPosition("BTCUSDT", quantity)
	case shortLeg:
		h.setSwapPosition("ETHUSDT", quantity)
	case spotLeg:
		h.setSpotBalance("BTC", quantity)
	}
}

func leg(instrumentID, quantity, pairID string) store.InstrumentQuantity {
	return store.InstrumentQuantity{InstrumentID: instrumentID, Quantity: quantity, PairID: pairID}
}

// accept 接受一份新目标（同一会话、更晚的一根）。
func (h *pairHarness) accept(targets ...store.InstrumentQuantity) {
	h.t.Helper()
	h.targets++
	_, accepted, err := storetest.AcceptTarget(context.Background(), h.store, store.LogicalAccountTargetRecord{
		SpaceID: "space-1", LogicalAccountID: "logical-1", TargetID: fmt.Sprintf("target-%d", h.targets), InstanceID: "runner-1",
		SessionID: "session-1", SessionStartedAt: sessionStartedAt("session-1"), StrategyID: "strategy-1",
		BarEndTime: h.now.UnixMilli(), ValidUntil: h.now.Add(2 * time.Hour).UnixMilli(), Targets: targets, Status: StatusPending, AcceptedAt: h.now.UnixMilli(),
	})
	require.NoError(h.t, err)
	require.True(h.t, accepted)
}

// step 把时钟拨快 after 后收敛一轮，返回这一轮下的单。
func (h *pairHarness) step(after time.Duration) ([]string, Result) {
	h.t.Helper()
	h.now = h.now.Add(after)
	h.orders.specs = nil
	result, err := h.executor.Converge(context.Background(), "space-1", "logical-1")
	require.NoError(h.t, err)
	placed := placedInstruments(h.targetFixture)
	for _, spec := range h.orders.specs {
		if h.stuck[spec.InstrumentID] {
			continue
		}
		signed := spec.Quantity
		if spec.Side == exchange.SideSell {
			signed = signed.Neg()
		}
		next := h.positions[spec.InstrumentID].Add(signed)
		if limit := h.limit[spec.InstrumentID]; limit != "" && next.Abs().Cmp(shared.MustDecimal(limit)) > 0 {
			next = shared.MustDecimal(limit)
			if signed.IsNegative() {
				next = next.Neg()
			}
		}
		h.set(spec.InstrumentID, next.String())
	}
	return placed, result
}

func (h *pairHarness) quantity(instrumentID string) string { return h.positions[instrumentID].String() }

// 验收 1：一条腿一直下不了单，另一条腿 2 分钟后退回 0 并冷却，下一份目标不再开仓；24 小时后恢复。哪条腿被拒都一样。
func TestPairStuckLegIsUnwoundAndCooled(t *testing.T) {
	for _, stuck := range []string{longLeg, shortLeg} {
		t.Run(stuck, func(t *testing.T) {
			h := newPairHarness(t)
			h.stuck[stuck] = true
			targets := []store.InstrumentQuantity{leg(longLeg, "10", "anuu"), leg(shortLeg, "-20", "anuu")}
			h.accept(targets...)
			other := shortLeg
			if stuck == shortLeg {
				other = longLeg
			}
			h.step(0)
			require.NotEqual(t, "0", h.quantity(other))
			for elapsed := time.Duration(0); elapsed < 105*time.Second; elapsed += 15 * time.Second {
				_, result := h.step(15 * time.Second)
				require.NotEqual(t, "0", h.quantity(other), "没到时限不退")
				require.LessOrEqual(t, result.RetryAfter, pairRecheck)
				require.NotZero(t, result.RetryAfter)
			}
			require.Empty(t, h.executor.CoolingPairs("space-1", "logical-1"))
			h.step(30 * time.Second)
			require.Equal(t, "0", h.quantity(other), "退回")
			require.Equal(t, []string{"anuu"}, h.executor.CoolingPairs("space-1", "logical-1"))
			require.Zero(t, h.reversals, "退回不当成下多了告警")
			placed, result := h.step(time.Second)
			require.Empty(t, placed)
			require.Equal(t, StatusConverged, result.Status)
			stored, err := h.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
			require.NoError(t, err)
			require.Len(t, stored.BlockedTargets, 2)
			require.Equal(t, store.BlockedReasonPairCooldown, stored.BlockedTargets[0].ReasonCode)
			require.True(t, stored.BlockedTargets[0].Deferred)
			different, err := h.executor.HasDifference(context.Background(), stored)
			require.NoError(t, err)
			require.False(t, different, "冷却中的配对不算没到位")

			h.stuck = map[string]bool{}
			h.now = h.now.Add(time.Hour)
			h.accept(targets...)
			placed, _ = h.step(0)
			require.Empty(t, placed, "冷却中不开仓")
			h.now = h.now.Add(24 * time.Hour)
			h.accept(targets...)
			h.step(0)
			require.Equal(t, "10", h.quantity(longLeg))
			require.Equal(t, "-20", h.quantity(shortLeg))
		})
	}
}

// 验收 2：一条腿只成交了一部分就不动了，另一条腿退到相同进度。
func TestPairPartialLegAlignsTheOther(t *testing.T) {
	h := newPairHarness(t)
	h.limit[longLeg] = "3"
	h.accept(leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p"))
	h.step(0)
	for i := 0; i < 9; i++ {
		h.step(15 * time.Second)
	}
	require.Equal(t, "3", h.quantity(longLeg))
	require.Equal(t, "-6", h.quantity(shortLeg))
	require.Len(t, h.executor.CoolingPairs("space-1", "logical-1"), 1)
}

// 落后的腿还在一点点成交时重新计时，不误退。
func TestPairSlowlyFillingLegIsNotUnwound(t *testing.T) {
	h := newPairHarness(t)
	h.accept(leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p"))
	for i := 1; i <= 9; i++ {
		h.limit[longLeg] = fmt.Sprint(i)
		h.step(50 * time.Second)
	}
	require.Empty(t, h.executor.CoolingPairs("space-1", "logical-1"))
	require.Equal(t, "-20", h.quantity(shortLeg))
}

// 验收 4：现货买不进，永续空头退回。
func TestPairSpotLegStuckUnwindsSwap(t *testing.T) {
	h := newPairHarness(t)
	h.stuck[spotLeg] = true
	h.accept(leg(spotLeg, "5", "BTC-USDT"), leg(longLeg, "-5", "BTC-USDT"))
	for i := 0; i < 12; i++ {
		h.step(15 * time.Second)
	}
	require.Equal(t, "0", h.quantity(longLeg))
	require.Len(t, h.executor.CoolingPairs("space-1", "logical-1"), 1)
}

// 验收 5：一条腿已经不能交易（在下架名单里），另一条腿平到 0；同一份目标里的其他标的照常。
func TestPairGoneLegClosesTheOther(t *testing.T) {
	h := newPairHarness(t)
	h.set(longLeg, "10")
	h.set(shortLeg, "-20")
	h.delistInstrument(t, longLeg)
	h.block(t, "swap", "BTCUSDT")
	h.accept(store.InstrumentQuantity{InstrumentID: longLeg, Hold: true, PairID: "p"}, leg(shortLeg, "-20", "p"))
	h.step(0)
	require.Equal(t, "0", h.quantity(shortLeg))
}

// 下架名单里还能交易：两条腿只减不加，对齐到较小的进度，不进入冷却。
func TestPairReduceOnlyLegAlignsBoth(t *testing.T) {
	h := newPairHarness(t)
	h.set(longLeg, "5")
	h.set(shortLeg, "-20")
	h.block(t, "swap", "BTCUSDT")
	h.accept(leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p"))
	h.step(0)
	require.Equal(t, "5", h.quantity(longLeg))
	require.Equal(t, "-10", h.quantity(shortLeg))
	require.Empty(t, h.executor.CoolingPairs("space-1", "logical-1"))
}

// 验收 6：一条腿临时停牌，另一条腿不动；恢复后照常调仓。
func TestPairSuspendedLegHoldsBoth(t *testing.T) {
	h := newPairHarness(t)
	h.set(longLeg, "10")
	h.set(shortLeg, "-20")
	h.delistInstrument(t, longLeg)
	h.accept(leg(longLeg, "4", "p"), leg(shortLeg, "-8", "p"))
	for i := 0; i < 12; i++ {
		placed, _ := h.step(15 * time.Second)
		require.Empty(t, placed)
	}
	require.Empty(t, h.executor.CoolingPairs("space-1", "logical-1"))
	h.resumeInstrument(t, longLeg)
	h.step(0)
	require.Equal(t, "4", h.quantity(longLeg))
	require.Equal(t, "-8", h.quantity(shortLeg))
}

// 验收 7、11：两条腿的差距来自价格变化或低于最小下单额，本来就不用再下单：不计时、不冷却、不来回下单。
func TestPairSmallDifferencesDoNotCool(t *testing.T) {
	h := newPairHarness(t)
	h.setOrderSettings(t, `{"order_mode":"MARKET","min_notional_spot":"10","min_notional_swap":"30"}`)
	h.set(longLeg, "0.8")
	h.set(shortLeg, "-2")
	h.accept(leg(longLeg, "1", "p"), leg(shortLeg, "-2", "p")) // 差 0.2 × 100 = 20，低于最小下单额 30
	for i := 0; i < 12; i++ {
		placed, result := h.step(15 * time.Second)
		require.Empty(t, placed)
		require.Equal(t, StatusConverged, result.Status)
	}
	require.Empty(t, h.executor.CoolingPairs("space-1", "logical-1"))
	h.accept(leg(longLeg, "0.82", "p"), leg(shortLeg, "-1.9", "p"))
	for i := 0; i < 12; i++ {
		h.step(15 * time.Second)
	}
	require.Empty(t, h.executor.CoolingPairs("space-1", "logical-1"))
}

// 验收 9：偏差持续中换了新目标，计时不清零；中间停过检查（组合暂停）则重新计时。
func TestPairTimerSpansTargetsButNotPauses(t *testing.T) {
	h := newPairHarness(t)
	h.stuck[longLeg] = true
	targets := []store.InstrumentQuantity{leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p")}
	h.accept(targets...)
	h.step(0)
	for i := 0; i < 5; i++ {
		h.step(15 * time.Second)
	}
	h.accept(targets...)
	for i := 0; i < 4; i++ {
		h.step(15 * time.Second)
	}
	require.Len(t, h.executor.CoolingPairs("space-1", "logical-1"), 1, "跨目标累计满 2 分钟")

	paused := newPairHarness(t)
	paused.stuck[longLeg] = true
	paused.accept(targets...)
	paused.step(0)
	paused.step(15 * time.Second)
	paused.step(10 * time.Minute)
	require.Empty(t, paused.executor.CoolingPairs("space-1", "logical-1"), "停过检查重新计时")
}

// 只有一条腿是保持（例如另一条腿的排除资产）：两条腿都不动。
func TestPairSingleHoldLegHoldsBoth(t *testing.T) {
	h := newPairHarness(t)
	h.accept(store.InstrumentQuantity{InstrumentID: longLeg, Hold: true, PairID: "p"}, leg(shortLeg, "-20", "p"))
	placed, _ := h.step(0)
	require.Empty(t, placed)
}

// 验收 13：没有配对字段的同一份目标照常执行，不盯偏差、不退回。
func TestTargetsWithoutPairIDKeepBehavior(t *testing.T) {
	h := newPairHarness(t)
	h.stuck[longLeg] = true
	h.accept(leg(longLeg, "10", ""), leg(shortLeg, "-20", ""))
	for i := 0; i < 20; i++ {
		h.step(15 * time.Second)
	}
	require.Equal(t, "-20", h.quantity(shortLeg))
	require.Empty(t, h.executor.CoolingPairs("space-1", "logical-1"))
}

// 验收 12：按实际名义比例找没配平的配对，以及整对平仓后没平掉的持仓；目标变空也认得出是配对组合。
func TestPairFindings(t *testing.T) {
	h := newPairHarness(t)
	ctx := context.Background()
	h.set(longLeg, "10")
	h.set(shortLeg, "-20")
	h.now = time.Now().UTC()
	accept := func(id, weights, quantities string) store.LogicalAccountTargetRecord {
		h.now = h.now.Add(time.Second)
		unlock := h.store.LockLogicalAccount("space-1", "logical-1")
		defer unlock()
		record, accepted, err := h.store.AcceptLogicalAccountTargetWithHistoryLocked(ctx, store.TargetHistoryRecord{
			SpaceID: "space-1", TargetID: id, LogicalAccountID: "logical-1", InstanceID: "runner-1", SessionID: "session-1",
			SessionStartedAt: sessionStartedAt("session-1"), StrategyID: "strategy-1", BarEndTime: h.now.UnixMilli(), ValidUntil: h.now.Add(time.Hour).UnixMilli(),
			RequestHash: id, WeightsJSON: weights, Equity: "10000", EquitySourceTime: 1, ReferencePricesJSON: "{}", QuantityTargetsJSON: quantities, RecordedAt: h.now.UnixMilli(),
		})
		require.NoError(t, err)
		require.True(t, accepted)
		return record
	}
	weights := `[{"instrument_id":"BTC-USDT-SWAP","target_weight":"0.5","hold":true,"pair_id":"p"},{"instrument_id":"ETH-USDT-SWAP","target_weight":"-1","hold":true,"pair_id":"p"}]`
	held := accept("t1", weights, `[{"instrument_id":"BTC-USDT-SWAP","hold":true,"pair_id":"p"},{"instrument_id":"ETH-USDT-SWAP","hold":true,"pair_id":"p"}]`)
	find := func(target store.LogicalAccountTargetRecord) []PairFinding {
		findings, err := h.executor.PairFindings(ctx, target)
		require.NoError(t, err)
		return findings
	}
	require.Empty(t, find(held), "比例正好 2")
	h.set(shortLeg, "-15")
	require.Equal(t, []PairFinding{{Kind: PairUnbalanced, Subject: "p"}}, find(held))
	h.set(longLeg, "0")
	require.Equal(t, []PairFinding{{Kind: PairUnbalanced, Subject: "p"}}, find(held), "只剩单腿")
	h.delistInstrument(t, longLeg)
	require.Equal(t, []PairFinding{{Kind: PairLegSuspended, Subject: "p"}}, find(held), "停牌的持仓读不到，单独提示核对")
	h.resumeInstrument(t, longLeg)
	h.set(longLeg, "-7.5")
	require.Equal(t, []PairFinding{{Kind: PairUnbalanced, Subject: "p"}}, find(held), "方向相反")
	h.set(longLeg, "0")
	h.executor.Prices = targetPriceStub{err: errors.New("取不到价")}
	require.Equal(t, []PairFinding{{Kind: PairUnbalanced, Subject: "p"}}, find(held), "只剩单腿，没有报价也要报")
	h.set(longLeg, "10")
	require.Equal(t, []PairFinding{{Kind: PairUnknown, Subject: "p"}}, find(held))
	h.executor.Prices = targetPriceStub{price: shared.MustDecimal("100")}
	h.set(longLeg, "0")

	empty := accept("t2", "[]", "[]")
	require.Equal(t, []PairFinding{{Kind: PairLeftover, Subject: shortLeg}}, find(empty), "整对退出后还有一条腿没平掉")
	h.delistInstrument(t, shortLeg)
	require.Equal(t, []PairFinding{{Kind: PairLeftover, Subject: shortLeg}}, find(empty), "停牌也要报")
	h.resumeInstrument(t, shortLeg)
	h.set(shortLeg, "-0.0004")
	require.Empty(t, find(empty), "不够最小数量的零头不算")
	h.executor.Prices = targetPriceStub{err: errors.New("取不到价")}
	require.Empty(t, find(empty))
}

func TestAlignLeg(t *testing.T) {
	d := shared.MustDecimal
	for _, c := range []struct{ target, position, progress, want string }{
		{"10", "3", "0.3", "3"},
		{"-20", "-20", "0.3", "-6"},
		{"-20", "-30", "1", "-20"},
		{"10", "0", "0", "0"},
		{"10", "-5", "0", "0"},
	} {
		require.Equal(t, c.want, alignLeg(d(c.target), d(c.position), d(c.progress)).String(), "%+v", c)
	}
}

// child 给当前目标落一笔已经结束的空腿子单（开仓方向）。
func (h *pairHarness) child(id, orderType, timeInForce, state, quantity, filled string) {
	h.t.Helper()
	record := store.OrderRecord{
		SpaceID: "space-1", OrderID: id, TradingAccountID: "account-a", LogicalAccountID: "logical-1", InstanceID: "runner-1", ClientOrderID: id,
		Exchange: "binance", MarketType: "swap", InstrumentID: shortLeg, ExchangeSymbol: "ETHUSDT", OrderType: orderType, TimeInForce: timeInForce, Side: "SELL",
		Quantity: quantity, FilledQuantity: filled, AveragePrice: "100", ReferencePrice: "100", OwnerType: "TARGET", OwnerID: fmt.Sprintf("target-%d", h.targets),
		State: state, SubmittedAt: h.now.UnixMilli(), FinishedAt: h.now.UnixMilli(), Version: 1,
	}
	if orderType == "LIMIT" {
		record.LimitPrice = strPtr("98.5")
	}
	h.order(h.t, record)
}

// 开仓方向被交易所拒过、伪市价次数用满、方向切换用满，都不能挡住退回。
func TestPairUnwindIgnoresOpeningSideLimits(t *testing.T) {
	for name, seed := range map[string]func(h *pairHarness){
		"开仓被拒过": func(h *pairHarness) { h.child("rejected", "MARKET", "", "REJECTED", "8", "0") },
		"伪市价次数用满": func(h *pairHarness) {
			for i := 0; i < 4; i++ {
				h.child(fmt.Sprint("ioc-", i), "LIMIT", "IOC", "EXPIRED", "8", "1")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPairHarness(t)
			h.setOrderSettings(t, `{"order_mode":"PSEUDO_MARKET","min_notional_spot":"0","min_notional_swap":"0"}`)
			h.set(shortLeg, "-12")
			h.stuck[longLeg] = true
			h.accept(leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p"))
			seed(h)
			for i := 0; i < 12; i++ {
				h.step(15 * time.Second)
			}
			require.Equal(t, "0", h.quantity(shortLeg))
		})
	}
}

// 组合开了挂单比例，配对的两条腿也不挂单。
func TestPairLegsNeverRest(t *testing.T) {
	h := newPairHarness(t)
	h.setOrderSettings(t, `{"order_mode":"MARKET","resting_ratio":"1","min_notional_spot":"0","min_notional_swap":"0"}`)
	h.executor.Prices = newBookPrices()
	h.set(longLeg, "5")
	h.set(shortLeg, "-10")
	h.accept(leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p"))
	h.step(0)
	require.Len(t, h.orders.specs, 2)
	for _, spec := range h.orders.specs {
		require.Equal(t, exchange.OrderTypeMarket, spec.Type)
	}
}

// 一条腿已经下架、还没进下架名单，而且还有持仓：另一条腿照常平掉，目标仍写明阻塞原因；保持标记不挡。
func TestPairDelistedLegOutsideTheListStillClosesTheOther(t *testing.T) {
	h := newPairHarness(t)
	h.set(longLeg, "10")
	h.set(shortLeg, "-20")
	require.NoError(t, h.store.DBForTest().Exec("UPDATE t_trade_instruments SET c_status = 'DELISTED' WHERE c_instrument_id = ?", longLeg).Error)
	h.store.InvalidateCaches()
	h.accept(store.InstrumentQuantity{InstrumentID: longLeg, Hold: true, PairID: "p"}, store.InstrumentQuantity{InstrumentID: shortLeg, Hold: true, PairID: "p"})
	h.step(0)
	require.Equal(t, "0", h.quantity(shortLeg))
	_, result := h.step(time.Second)
	require.Equal(t, StatusBlocked, result.Status)
}

// 有不能交易的持仓时，除了平掉下架那一对的另一条腿，其余目标一律不动；阻塞原因同一个标的只列一条。
func TestPairExposureOnlyUnwindsTheBrokenPair(t *testing.T) {
	h := newPairHarness(t)
	h.set(longLeg, "10")
	h.set(shortLeg, "-20")
	require.NoError(t, h.store.DBForTest().Exec("UPDATE t_trade_instruments SET c_status = 'DELISTED' WHERE c_instrument_id = ?", longLeg).Error)
	h.store.InvalidateCaches()
	h.accept(leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p"), leg(spotLeg, "5", ""))
	for i := 0; i < 3; i++ {
		h.step(time.Second)
	}
	require.Equal(t, "0", h.quantity(shortLeg))
	require.Empty(t, h.positions[spotLeg].Cmp(shared.Zero()), "其他标的不加仓")
	stored, err := h.store.GetLogicalAccountTarget(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusBlocked, stored.Status)
	require.Len(t, stored.BlockedTargets, 1)
}

func TestListedBlockedDropsDuplicates(t *testing.T) {
	item := store.BlockedTarget{InstrumentID: "FOO", Reason: "甲"}
	require.Len(t, listedBlocked([]store.BlockedTarget{item, item}, nil), 1)
	require.Len(t, listedBlocked([]store.BlockedTarget{item, item}, []store.BlockedTarget{item, {InstrumentID: "BAR", Reason: "乙"}}), 2)
}

// 沿用原来的配对 id 换了合约，是新的一对，不受旧冷却影响。
func TestPairCooldownFollowsTheLegs(t *testing.T) {
	h := newPairHarness(t)
	h.stuck[longLeg] = true
	h.accept(leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p"))
	for i := 0; i < 10; i++ {
		h.step(15 * time.Second)
	}
	require.Equal(t, []string{"p"}, h.executor.CoolingPairs("space-1", "logical-1"))
	h.accept(leg(spotLeg, "5", "p"), leg(shortLeg, "-5", "p"))
	h.step(time.Second)
	h.step(time.Second)
	require.Equal(t, "5", h.quantity(spotLeg))
	require.Equal(t, "-5", h.quantity(shortLeg))
}

// 有一笔结果未知的子单时先等结果，不判断偏差。
func TestPairWaitsForUnknownOrders(t *testing.T) {
	h := newPairHarness(t)
	h.set(shortLeg, "-20")
	h.accept(leg(longLeg, "10", "p"), leg(shortLeg, "-20", "p"))
	h.child("unknown", "MARKET", "", "SUBMIT_UNKNOWN", "1", "0")
	for i := 0; i < 12; i++ {
		placed, _ := h.step(15 * time.Second)
		require.Empty(t, placed)
	}
	require.Empty(t, h.executor.CoolingPairs("space-1", "logical-1"))
}

// 多个成员时各看各的最小数量：一个成员够一笔就算持有，全是零头不算。
func TestHeldLegChecksEachMember(t *testing.T) {
	member := func(position, minimum string) memberState {
		return memberState{positions: map[string]shared.Decimal{longLeg: shared.MustDecimal(position)}, instruments: map[string]store.InstrumentRecord{
			longLeg: {MarketType: "swap", Linear: true, ContractValue: "1", ContractValueAsset: "BTC", BaseAsset: "BTC", ExchangeQuantityStep: minimum, MinExchangeQuantity: minimum},
		}}
	}
	require.True(t, heldLeg([]memberState{member("0", "0.01"), member("-0.005", "0.001")}, longLeg))
	require.False(t, heldLeg([]memberState{member("0.0006", "0.001"), member("0.0006", "0.001")}, longLeg))
}
