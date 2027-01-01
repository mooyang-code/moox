package input

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/packages/strategycore/frame"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/strategy/internal/readiness"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
)

const spotSwapDSL = `name: carry
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs: spot_swap
    let: {carry: "short.funding_avg / 2"}
    score: "carry"
    filter: "long.ma_20 > 0"
    select: {top: 5}
    hold: {entry: "carry >= 0.0001", exit: "carry < 0"}
    weight: {total: 1}
`

// newPairClient 的永续 View 比现货多一列 funding_avg，现货没有。
func newPairClient() *fakeClient {
	client := newDualClient()
	swap := client.views["dataset_factor_swap1h"]
	swap.Columns = append(append([]upstream.ViewColumn(nil), swap.Columns...), memberColumn("funding_avg", "funding_avg", "funding_avg", "fixed"))
	client.views["dataset_factor_swap1h"] = swap
	client.factors["funding_avg"] = upstream.FactorInfo{FactorID: "funding_avg", DefinitionHash: "sha256:funding"}
	client.subjects["dataset_factor_1h"] = []frame.Subject{subject("BTC-USDT", true), subject("ETH-USDT", true)}
	return client
}

// 两条腿的列各查各的 View，就绪检查按市场只核对自己的成员，快照往返后能重新编译出同样的结果。
func TestResolvePairBindsColumnsPerMarket(t *testing.T) {
	client, tasks := newPairClient(), []string{"ftask_1h", "ftask_swap1h"}
	resolved, program, err := Resolve(context.Background(), client, "space", tasks, parseStrategy(t, spotSwapDSL))
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"spot": {"close", "ma_20"}, "swap": {"close", "funding_avg"}}, program.MarketColumns)
	require.Equal(t, map[string]string{"ma": "sha256:ma|fixed"}, resolved.ReadinessBinding("spot").Factors)
	require.Equal(t, map[string]string{"funding_avg": "sha256:funding|fixed"}, resolved.ReadinessBinding("swap").Factors)
	raw, err := json.Marshal(resolved)
	require.NoError(t, err)
	parsed, err := ParseResolved(raw)
	require.NoError(t, err)
	again, recompiled, err := Compile(parsed, spotSwapDSL)
	require.NoError(t, err)
	require.Equal(t, program.MarketColumns, recompiled.MarketColumns)
	require.Equal(t, resolved.MarketFactors, again.MarketFactors)

	_, _, err = Resolve(context.Background(), client, "space", tasks, parseStrategy(t, strings.Replace(spotSwapDSL, "long.ma_20", "long.funding_avg", 1)))
	require.ErrorContains(t, err, "funding_avg 不存在于 View dataset_factor_1h")
	explicit := strings.Replace(spotSwapDSL, "pairs: spot_swap", "pairs: [{id: a, long: DOGE-USDT, short: DOGE-USDT}]", 1)
	_, _, err = Resolve(context.Background(), client, "space", tasks, parseStrategy(t, explicit))
	require.ErrorContains(t, err, "long 腿 DOGE-USDT 不在 spot 市场")
}

// 每个市场只读自己的列；事件名单里缺了的标的仍算在架，已持有的配对保持不动；停牌、市场不可用同样保持。
func TestLoadBarPairKeepsHeldPairs(t *testing.T) {
	client, tasks := newPairClient(), []string{"ftask_1h", "ftask_swap1h"}
	resolved, program, err := Resolve(context.Background(), client, "space", tasks, parseStrategy(t, spotSwapDSL))
	require.NoError(t, err)
	missing := ""
	client.rows = func(query upstream.Query) ([]frame.Row, uint64, error) {
		values := map[string]map[string]float64{"BTC-USDT": {"close": 1, "ma_20": 1}, "ETH-USDT": {"close": 1, "ma_20": 1}}
		if query.DatasetID == "dataset_factor_swap1h" {
			values = map[string]map[string]float64{"BTC-USDT": {"close": 1, "funding_avg": 0.001}, "ETH-USDT": {"close": 1, "funding_avg": 0.002}, "DOGE-USDT": {"close": 1, "funding_avg": 0.1}}
			delete(values, missing)
		}
		return rowsAt(barStart, values), 1, nil
	}
	evaluate := func(bar Bar, state engine.State) engine.Decision {
		bar.BarStart, bar.Held = barStart, state.HeldMarkets()
		loaded, err := Loader{Client: client}.LoadBar(context.Background(), "space", resolved, program, bar)
		require.NoError(t, err)
		decision, err := engine.Evaluate(program, loaded.Frame, state)
		require.NoError(t, err)
		require.Equal(t, engine.StatusOK, decision.Status, decision.Summary.Notes)
		return decision
	}
	all := map[string][]string{"spot": {"BTC-USDT", "ETH-USDT"}, "swap": {"BTC-USDT", "ETH-USDT", "DOGE-USDT"}}
	first := evaluate(Bar{EventUniverse: all}, engine.State{})
	require.Len(t, first.Targets, 4)
	for _, query := range client.queries {
		if query.DatasetID == "dataset_factor_1h" {
			require.Equal(t, []string{"close", "ma_20"}, query.Columns)
		}
	}
	missing = "BTC-USDT"
	gap := evaluate(Bar{EventUniverse: map[string][]string{"spot": all["spot"], "swap": {"ETH-USDT", "DOGE-USDT"}}}, first.State)
	require.Equal(t, first.State.Targets, gap.State.Targets, "事件名单缺一个标的不算下架")
	require.Equal(t, 1, gap.State.Rules["carry"].MissingStreak["BTC-USDT"])
	down := evaluate(Bar{EventUniverse: all, Unavailable: map[string]string{"spot": "因子被跳过"}}, first.State)
	require.Equal(t, first.State.Targets, down.State.Targets)
	require.Empty(t, down.State.Rules["carry"].MissingStreak)
	subjects := client.subjects["dataset_factor_swap1h"]
	for i := range subjects {
		if subjects[i].SubjectID == "BTC-USDT" {
			subjects[i].Active, subjects[i].Suspended = false, true
		}
	}
	suspended := evaluate(Bar{EventUniverse: all}, first.State)
	require.Equal(t, first.State.Targets, suspended.State.Targets)
	require.Empty(t, suspended.State.Rules["carry"].MissingStreak)
	require.Len(t, evaluate(Bar{EventUniverse: all}, engine.State{}).Targets, 2, "停牌的一对不新开")
}

// 三对里有一对的因子持续失败：占比超过 max_missing 也不冻住其余配对，该出场的照常出场。
func TestLoadBarPairOneFailureDoesNotFreezeOthers(t *testing.T) {
	client := newPairClient()
	client.subjects["dataset_factor_1h"] = append(client.subjects["dataset_factor_1h"], subject("DOGE-USDT", true))
	resolved, program, err := Resolve(context.Background(), client, "space", []string{"ftask_1h", "ftask_swap1h"}, parseStrategy(t, spotSwapDSL))
	require.NoError(t, err)
	eth := 0.001
	client.rows = func(query upstream.Query) ([]frame.Row, uint64, error) {
		values := map[string]map[string]float64{}
		for id, funding := range map[string]float64{"BTC-USDT": 0.001, "ETH-USDT": eth, "DOGE-USDT": 0.001} {
			values[id] = map[string]float64{"close": 1, "ma_20": 1, "funding_avg": funding}
		}
		return rowsAt(barStart, values), 1, nil
	}
	evaluate := func(state engine.State, ready map[string]readiness.Result) engine.Decision {
		loaded, err := Loader{Client: client}.LoadBar(context.Background(), "space", resolved, program, Bar{BarStart: barStart, Held: state.HeldMarkets(), Readiness: ready})
		require.NoError(t, err)
		decision, err := engine.Evaluate(program, loaded.Frame, state)
		require.NoError(t, err)
		return decision
	}
	first := evaluate(engine.State{}, nil)
	require.Len(t, first.Targets, 6)
	eth = -0.001
	next := evaluate(first.State, map[string]readiness.Result{"swap": {FailedByFactor: map[string][]string{"funding_avg": {"DOGE-USDT"}}}})
	require.Len(t, next.Targets, 4)
	require.NotContains(t, next.State.Targets, "ETH-USDT|spot")
	require.Equal(t, 1, next.State.Rules["carry"].MissingStreak["DOGE-USDT"])
}
