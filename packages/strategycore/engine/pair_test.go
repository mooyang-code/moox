package engine

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

const anuuPair = `name: p
market: {select: swap}
bar: 1h
rules:
  - id: carry
    type: pair
    pairs:
      - {id: anuu, long: ANUU, short: ANT, ratio: 2}
    let: {carry: "(ratio * short.funding_avg - long.funding_avg) / (1 + ratio)"}
    score: "carry"
    hold: {entry: "carry >= 0.0001", exit: "carry < 0"}
    on_missing: {keep_bars: 2}
    weight: {total: 1.5}
portfolio: {leverage: 1.5}
`

const spotSwapPair = `name: p
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs: spot_swap
    let: {carry: "short.funding_avg / 2"}
    score: "carry"
    select: {top: 2}
    hold: {entry: "carry >= 0.0001", exit: "carry < 0"}
    weight: {total: 1, cap: 0.5}
`

func pairProgram(t *testing.T, raw string, columns ...string) *dsl.Program {
	t.Helper()
	strategy, err := dsl.Parse([]byte(raw))
	require.NoError(t, err)
	program, err := dsl.Compile(strategy, columns)
	require.NoError(t, err)
	return program
}

func listedOf(rows map[string]Row) map[string]struct{} {
	out := map[string]struct{}{}
	for id := range rows {
		out[id] = struct{}{}
	}
	return out
}

func fundingRows(values map[string]float64) map[string]Row {
	rows := map[string]Row{}
	for id, value := range values {
		rows[id] = Row{Values: map[string]float64{"close": 1, "funding_avg": value}}
	}
	return rows
}

func anuuFrame(anuu, ant float64) Frame {
	rows := fundingRows(map[string]float64{"ANUU": anuu, "ANT": ant})
	return Frame{Universe: []string{"ANT", "ANUU"}, Expected: map[string][]string{"carry": {"ANT", "ANUU"}},
		Markets: map[string]MarketInput{"swap": {Rows: rows, Listed: listedOf(rows)}}}
}

func pairWeights(decision Decision) map[string]string {
	out := map[string]string{}
	for _, target := range decision.Targets {
		out[TargetKey(target.InstrumentID, target.Market)] = target.Weight.String()
	}
	return out
}

func evaluatePair(t *testing.T, program *dsl.Program, frame Frame, previous State) Decision {
	t.Helper()
	decision, err := Evaluate(program, frame, previous)
	require.NoError(t, err)
	require.Equal(t, StatusOK, decision.Status, decision.Summary.Notes)
	return decision
}

// 建仓按比例拆成两条腿并带配对 id；净费率低于入场线时继续持有，低于出场线时两条腿一起平掉。
func TestPairEntersSplitsAndExits(t *testing.T) {
	program := pairProgram(t, anuuPair, "long.close", "long.funding_avg", "short.close", "short.funding_avg")
	require.Equal(t, map[string][]string{"swap": {"close", "funding_avg"}}, program.MarketColumns)
	first := evaluatePair(t, program, anuuFrame(-0.0016, -0.0002), State{})
	legs := map[string]string{"ANUU|swap": "0.5", "ANT|swap": "-1"}
	require.Equal(t, legs, pairWeights(first))
	require.Equal(t, decMap("ANUU|swap", "0.5", "ANT|swap", "-1"), first.State.Targets)
	for _, target := range first.Targets {
		require.Equal(t, "anuu", target.PairID)
	}
	require.Equal(t, "1.5", first.Summary.Gross)
	require.Equal(t, "-0.5", first.Summary.Net)
	require.Equal(t, []string{"anuu"}, first.State.Rules["carry"].Held)
	require.Len(t, first.Items, 1)
	require.Equal(t, "anuu", first.Items[0].InstrumentID)
	require.Empty(t, first.Items[0].Market)

	kept := evaluatePair(t, program, anuuFrame(-0.0001, 0), first.State)
	require.Equal(t, legs, pairWeights(kept), "低于入场线、高于出场线：继续持有")
	require.Equal(t, "0", kept.Summary.Turnover)
	exit := evaluatePair(t, program, anuuFrame(0.0005, 0), kept.State)
	require.Empty(t, exit.Targets)
	require.Empty(t, exit.State.Targets)
	idle := evaluatePair(t, program, anuuFrame(-0.0001, 0), State{})
	require.Empty(t, idle.Targets, "没到入场线不建仓")
}

// 一条腿缺数：两条腿一起保持，超过 keep_bars 后整对平仓；没持有的不参与、也不让整期跳过。
func TestPairMissingLegHoldsBothThenExits(t *testing.T) {
	program := pairProgram(t, anuuPair, "long.close", "long.funding_avg", "short.close", "short.funding_avg")
	held := evaluatePair(t, program, anuuFrame(-0.0016, -0.0002), State{})
	missing := anuuFrame(-0.0016, -0.0002)
	delete(missing.Markets["swap"].Rows, "ANT")
	state := held.State
	for i := 0; i < 2; i++ {
		decision := evaluatePair(t, program, missing, state)
		require.Equal(t, pairWeights(held), pairWeights(decision))
		for _, target := range decision.Targets {
			require.True(t, target.Hold)
			require.Equal(t, "anuu", target.PairID)
		}
		state = decision.State
	}
	require.Empty(t, evaluatePair(t, program, missing, state).Targets, "超过 keep_bars")
	require.Empty(t, evaluatePair(t, program, missing, State{}).Targets)
}

// 任一条腿停牌、所在市场不可用时整对保持不动，不计入缺数根数；没引用现货列也识别得出来。
func TestPairSuspendedOrUnavailableHolds(t *testing.T) {
	program := pairProgram(t, spotSwapPair, "long.close", "short.close", "short.funding_avg")
	require.Equal(t, map[string][]string{"spot": {"close"}, "swap": {"close", "funding_avg"}}, program.MarketColumns)
	frame := func() Frame {
		spot, swap := fundingRows(map[string]float64{"BTC": 0, "ETH": 0, "SOL": 0}), fundingRows(map[string]float64{"BTC": 0.001, "ETH": 0.002, "DOGE": 0.009})
		return Frame{Universe: []string{"BTC", "DOGE", "ETH", "SOL"}, Expected: map[string][]string{"carry": {"BTC", "DOGE", "ETH", "SOL"}},
			Markets: map[string]MarketInput{"spot": {Rows: spot, Listed: listedOf(spot)}, "swap": {Rows: swap, Listed: listedOf(swap)}}}
	}
	first := evaluatePair(t, program, frame(), State{})
	legs := map[string]string{"BTC|spot": "0.25", "BTC|swap": "-0.25", "ETH|spot": "0.25", "ETH|swap": "-0.25"}
	require.Equal(t, legs, pairWeights(first), "只在一个市场的币不配对")
	require.Equal(t, "0.5", first.Summary.SpotNet)
	require.Equal(t, "-0.5", first.Summary.SwapNet)
	for _, reason := range []string{FailedSuspended, FailedMarket} {
		down := frame()
		spot := down.Markets["spot"]
		delete(spot.Rows, "BTC")
		spot.Failed = map[string]map[string]string{"close": {"BTC": reason}}
		down.Markets["spot"] = spot
		state := first.State
		for i := 0; i < 30; i++ {
			decision := evaluatePair(t, program, down, state)
			require.Equal(t, legs, pairWeights(decision), reason)
			state = decision.State
		}
	}
	// 永续下架：不再在架，现货腿跟着平掉，另一对不受影响。
	gone := frame()
	delete(gone.Markets["swap"].Rows, "BTC")
	delete(gone.Markets["swap"].Listed, "BTC")
	require.Equal(t, map[string]string{"ETH|spot": "0.25", "ETH|swap": "-0.25"}, pairWeights(evaluatePair(t, program, gone, first.State)))
	// 偶尔缺一根但仍在架：保持，不当成下架。
	gap := frame()
	delete(gap.Markets["swap"].Rows, "BTC")
	require.Equal(t, legs, pairWeights(evaluatePair(t, program, gap, first.State)))
	// 基础集合整个没有数据：跳过，状态不变。
	empty, err := Evaluate(program, Frame{}, first.State)
	require.NoError(t, err)
	require.Equal(t, SkipNoData, empty.SkipReason)
	require.Equal(t, first.State, empty.State)
}

// 年龄不够的一条腿拦住新建仓，不影响已持有的。
func TestPairAgedOutOnlyBlocksEntry(t *testing.T) {
	program := pairProgram(t, anuuPair, "long.close", "long.funding_avg", "short.close", "short.funding_avg")
	held := evaluatePair(t, program, anuuFrame(-0.0016, -0.0002), State{})
	young := anuuFrame(-0.0016, -0.0002)
	swap := young.Markets["swap"]
	swap.AgedOut = map[string]struct{}{"ANUU": {}}
	young.Markets["swap"] = swap
	require.Empty(t, evaluatePair(t, program, young, State{}).Targets)
	require.Equal(t, pairWeights(held), pairWeights(evaluatePair(t, program, young, held.State)))
}

// let 算出无穷大时按缺数处理，不能让 >= 判断成立而建仓。
func TestPairLetInfinityIsMissing(t *testing.T) {
	program := pairProgram(t, `name: p
market: {select: swap}
rules:
  - id: carry
    type: pair
    pairs: [{id: a, long: ANUU, short: ANT}]
    let: {spread: "short.close / long.funding_avg - 1"}
    score: "1"
    filter: "spread >= 0.01"
    weight: {total: 1}
`, "long.funding_avg", "short.close")
	frame := anuuFrame(0, 0)
	require.True(t, math.IsInf(1/frame.Markets["swap"].Rows["ANUU"].Values["funding_avg"], 1))
	decision := evaluatePair(t, program, frame, State{})
	require.Empty(t, decision.Targets)
	require.Equal(t, "missing:spread", decision.Items[0].Reason)
}

// 现货预算被保持不动的配对占用时，新的配对两条腿按同一比例缩小。
func TestPairSpotBudgetShrinksBothLegs(t *testing.T) {
	program := pairProgram(t, `name: p
market: {select: both, prefer: swap}
rules:
  - id: x
    type: pair
    pairs: [{id: a, long: A, short: A}, {id: b, long: B, short: B}]
    score: "short.funding_avg"
    weight: {total: 2}
portfolio: {leverage: 3}
`, "short.funding_avg")
	spot, swap := fundingRows(map[string]float64{"A": 0, "B": 0}), fundingRows(map[string]float64{"A": 1, "B": 2})
	frame := Frame{Universe: []string{"A", "B"}, Expected: map[string][]string{"x": {"A", "B"}},
		Markets: map[string]MarketInput{"spot": {Rows: spot, Listed: listedOf(spot)}, "swap": {Rows: swap, Listed: listedOf(swap),
			Failed: map[string]map[string]string{"close": {"A": FailedSuspended}}}}}
	previous := State{Rules: map[string]RuleState{"x": {Held: []string{"a"}}}, Targets: decMap("A|spot", "0.8", "A|swap", "-0.8")}
	decision := evaluatePair(t, program, frame, previous)
	require.Equal(t, map[string]string{"A|spot": "0.8", "A|swap": "-0.8", "B|spot": "0.2", "B|swap": "-0.2"}, pairWeights(decision))
}

// 只写常数分数、没有引用任何列：缺行仍按 on_missing 保持，停牌一直保持，不会当根平仓。
func TestPairConstantScoreStillHolds(t *testing.T) {
	for _, hold := range []string{"", "    hold: {max_bars: 5000}\n"} {
		program := pairProgram(t, `name: p
market: {select: swap}
rules:
  - id: carry
    type: pair
    pairs: [{id: anuu, long: ANUU, short: ANT, ratio: 2}]
    score: "1"
    weight: {total: 1.2}
`+hold+"portfolio: {leverage: 1.2}\n")
		held := evaluatePair(t, program, anuuFrame(0, 0), State{})
		require.Len(t, held.Targets, 2)
		gap := anuuFrame(0, 0)
		delete(gap.Markets["swap"].Rows, "ANT")
		require.Equal(t, pairWeights(held), pairWeights(evaluatePair(t, program, gap, held.State)))
		suspended := gap
		swap := suspended.Markets["swap"]
		swap.Failed = map[string]map[string]string{"close": {"ANT": FailedSuspended}}
		suspended.Markets["swap"] = swap
		state := held.State
		for i := 0; i < 40; i++ {
			decision := evaluatePair(t, program, suspended, state)
			require.Equal(t, pairWeights(held), pairWeights(decision), "第 %d 根", i)
			state = decision.State
		}
	}
}

// 已持有的配对缺 score、entry 的列：不当成 0 参与名次，到期后也不会用缺值当根补回，其他配对照常。
func TestPairMissingScoreColumnIsNotZero(t *testing.T) {
	program := pairProgram(t, `name: p
market: {select: swap}
rules:
  - id: carry
    type: pair
    pairs: [{id: a, long: ANUU, short: ANT}]
    score: "1"
    hold: {entry: "short.funding_avg >= 0", max_bars: 1, allow_reentry: true}
    weight: {total: 1}
`, "short.funding_avg")
	held := evaluatePair(t, program, anuuFrame(0, 0.001), State{})
	require.Len(t, held.Targets, 2)
	frame := anuuFrame(0, 0)
	delete(frame.Markets["swap"].Rows["ANT"].Values, "funding_avg")
	frame.BarIndex = 1
	require.Empty(t, evaluatePair(t, program, frame, held.State).Targets)
}
