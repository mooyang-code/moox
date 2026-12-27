package target

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// acceptWeights 接受一份带权重历史的目标：页面的配对与目标比例都从权重历史读。
func (h *pairHarness) acceptWeights(id, weights, quantities string) store.LogicalAccountTargetRecord {
	h.t.Helper()
	h.now = h.now.Add(time.Second)
	unlock := h.store.LockLogicalAccount("space-1", "logical-1")
	defer unlock()
	record, accepted, err := h.store.AcceptLogicalAccountTargetWithHistoryLocked(context.Background(), store.TargetHistoryRecord{
		SpaceID: "space-1", TargetID: id, LogicalAccountID: "logical-1", InstanceID: "runner-1", SessionID: "session-1",
		SessionStartedAt: sessionStartedAt("session-1"), StrategyID: "strategy-1", BarEndTime: h.now.UnixMilli(), ValidUntil: h.now.Add(time.Hour).UnixMilli(),
		RequestHash: id, WeightsJSON: weights, Equity: "10000", EquitySourceTime: 1, ReferencePricesJSON: "{}", QuantityTargetsJSON: quantities, RecordedAt: h.now.UnixMilli(),
	})
	require.NoError(h.t, err)
	require.True(h.t, accepted)
	return record
}

const (
	pairWeights    = `[{"instrument_id":"BTC-USDT-SWAP","target_weight":"0.5","pair_id":"p"},{"instrument_id":"ETH-USDT-SWAP","target_weight":"-1","pair_id":"p"}]`
	pairQuantities = `[{"instrument_id":"BTC-USDT-SWAP","quantity":"10","pair_id":"p"},{"instrument_id":"ETH-USDT-SWAP","quantity":"-20","pair_id":"p"}]`
)

func TestPairViewsStates(t *testing.T) {
	h := newPairHarness(t)
	h.executor.Prices = targetPriceStub{price: shared.MustDecimal("100")}
	view := func() PairView {
		t.Helper()
		views, err := h.executor.PairViews(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		require.Len(t, views, 1)
		return views[0]
	}
	views, err := h.executor.PairViews(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Empty(t, views, "还没有目标")

	h.acceptWeights("t1", pairWeights, pairQuantities)
	opening := view()
	require.Equal(t, PairStateOpening, opening.State)
	require.Equal(t, "2", opening.TargetRatio.String())
	require.Nil(t, opening.ActualRatio())

	h.set(longLeg, "10")
	h.set(shortLeg, "-20")
	normal := view()
	require.Equal(t, PairStateNormal, normal.State)
	require.Equal(t, longLeg, normal.Long.InstrumentID)
	require.Equal(t, shortLeg, normal.Short.InstrumentID)
	require.Equal(t, "2", normal.ActualRatio().String())
	require.Equal(t, "-2000", normal.Short.Notional().String())

	h.set(shortLeg, "-15")
	require.Equal(t, PairStateUnbalanced, view().State)
	h.delistInstrument(t, longLeg)
	suspended := view()
	require.Equal(t, PairStateSuspended, suspended.State)
	require.False(t, suspended.Long.PositionKnown, "停牌的持仓读不到，不能显示成 0")
	h.resumeInstrument(t, longLeg)
	h.set(shortLeg, "-20")
	h.executor.Prices = targetPriceStub{err: errors.New("取不到价")}
	unknown := view()
	require.Equal(t, PairStateUnknown, unknown.State)
	require.Nil(t, unknown.Long.Notional())
	h.executor.Prices = targetPriceStub{price: shared.MustDecimal("100")}

	h.acceptWeights("t2", "[]", "[]")
	require.Equal(t, PairStateClosing, view().State, "退出目标后还没平掉")
	h.set(longLeg, "0")
	h.set(shortLeg, "0")
	require.Equal(t, PairStateClosed, view().State, "平仓后仍能查看")
	h.now = h.now.Add(8 * 24 * time.Hour)
	views, err = h.executor.PairViews(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Empty(t, views, "7 天之后不再列出")
}

// 冷却在执行器里只记在内存，页面查询用的只读执行器要看到同一份；不是配对的目标不列。
func TestPairViewsCoolingAndPlainTargets(t *testing.T) {
	h := newPairHarness(t)
	h.stuck[longLeg] = true
	h.acceptWeights("t1", pairWeights, pairQuantities)
	for range 12 {
		h.step(pairRecheck)
	}
	views, err := h.executor.PairViews(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Len(t, views, 1)
	require.Equal(t, PairStateCooling, views[0].State)
	require.True(t, views[0].CoolingUntil.After(h.now.Add(23*time.Hour)))

	h.acceptWeights("t2", `[{"instrument_id":"BTC-USDT-SWAP","target_weight":"0.5"}]`, `[{"instrument_id":"BTC-USDT-SWAP","quantity":"5"}]`)
	views, err = h.executor.PairViews(context.Background(), "space-1", "logical-1")
	require.NoError(t, err)
	require.Empty(t, views)
}

// 退出目标的配对与 pair_unbalanced 用同一口径：腿已归新的一对、只剩不到最小下单额的零头，都不算没平掉。
func TestPairViewsExitedPairs(t *testing.T) {
	h := newPairHarness(t)
	h.executor.Prices = targetPriceStub{price: shared.MustDecimal("100")}
	views := func() []PairView {
		t.Helper()
		result, err := h.executor.PairViews(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		return result
	}
	h.acceptWeights("t1", pairWeights, pairQuantities)
	h.set(longLeg, "10")
	h.set(shortLeg, "-20")

	h.acceptWeights("t2", strings.ReplaceAll(pairWeights, `"p"`, `"renamed"`), strings.ReplaceAll(pairQuantities, `"p"`, `"renamed"`))
	renamed := views()
	require.Len(t, renamed, 1, "只是改了 id，旧的一行不重复列")
	require.Equal(t, "renamed", renamed[0].ID)
	require.Equal(t, PairStateNormal, renamed[0].State)
	require.Len(t, renamed[0].Long.Holders, 1)

	h.acceptWeights("t2b", strings.ReplaceAll(pairWeights, "BTC-USDT-SWAP", spotLeg), strings.ReplaceAll(pairQuantities, "BTC-USDT-SWAP", spotLeg))
	h.set(longLeg, "0")
	h.set(spotLeg, "10")
	swapped := views()
	require.Equal(t, spotLeg, swapped[0].Long.InstrumentID)
	require.Equal(t, PairStateNormal, swapped[0].State)
	require.Equal(t, PairStateClosed, swapped[1].State, "空腿归了新的一对，旧的一对不算平仓中")
	h.set(spotLeg, "0")

	h.acceptWeights("t3", `[{"instrument_id":"BTC-USDT-SWAP","target_weight":"-0.5","pair_id":"renamed"},{"instrument_id":"ETH-USDT-SWAP","target_weight":"1","pair_id":"renamed"}]`,
		`[{"instrument_id":"BTC-USDT-SWAP","quantity":"-10","pair_id":"renamed"},{"instrument_id":"ETH-USDT-SWAP","quantity":"20","pair_id":"renamed"}]`)
	h.set(longLeg, "-10")
	h.set(shortLeg, "20")
	flipped := views()
	require.Equal(t, "renamed", flipped[0].ID, "对调多空还是同一对，只留最后的方向")
	require.Equal(t, shortLeg, flipped[0].Long.InstrumentID)
	require.Equal(t, PairStateNormal, flipped[0].State)

	empty := h.acceptWeights("t4", "[]", "[]")
	h.set(longLeg, "0")
	h.delistInstrument(t, longLeg)
	require.NotEqual(t, PairStateSuspended, views()[0].State, "早就平掉的腿事后停牌，不影响已退出的配对")
	h.resumeInstrument(t, longLeg)
	h.setOrderSettings(t, `{"min_notional_spot":"10","min_notional_swap":"5"}`)
	h.set(shortLeg, "0.05") // 名义 5，低于最小下单额
	require.Equal(t, PairStateClosed, views()[0].State)
	require.Empty(t, views()[0].Long.Holders)
	require.Len(t, views(), 2, "只是改了 id 的，平仓以后旧的一行也不出现")
	findings, err := h.executor.PairFindings(context.Background(), empty)
	require.NoError(t, err)
	require.Empty(t, findings)
}

// 目标行还留着、但不会再下单的（过期、没有启用成员），没有持仓就是已平仓，不能写成还没建仓。
func TestPairViewsClosedWhileTargetRemains(t *testing.T) {
	h := newPairHarness(t)
	h.executor.Prices = targetPriceStub{price: shared.MustDecimal("100")}
	h.acceptWeights("t1", pairWeights, pairQuantities)
	state := func() PairState {
		t.Helper()
		views, err := h.executor.PairViews(context.Background(), "space-1", "logical-1")
		require.NoError(t, err)
		require.Len(t, views, 1)
		return views[0].State
	}
	require.Equal(t, PairStateOpening, state())
	h.now = h.now.Add(2 * time.Hour)
	require.Equal(t, PairStateClosed, state(), "目标过了有效期")
	h.set(longLeg, "10")
	h.set(shortLeg, "-20")
	require.Equal(t, PairStateNormal, state(), "过期但还持有着，照常判断比例")
}
