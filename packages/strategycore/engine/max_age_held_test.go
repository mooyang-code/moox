package engine

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

// agedOutMax 构造一根 bar：rows 里的标的都有行，aged 里的标的已超过 max_age_bars（年龄剔除原因 aged_out_max）。
func agedOutMax(t *testing.T, ruleID string, index int64, rows map[string]Row, aged ...string) Frame {
	t.Helper()
	frame := frameOfRows(rows)
	frame.BarIndex = index
	frame.Expected[ruleID] = frame.Universe
	frame.AgedOut[ruleID] = aged
	reasons := make(map[string]string, len(aged))
	for _, id := range aged {
		reasons[id] = ReasonAgedOutMax
	}
	frame.AgedOutReasons = map[string]map[string]string{ruleID: reasons}
	return frame
}

func frameOfRows(rows map[string]Row) Frame {
	frame := Frame{Rows: rows, Expected: map[string][]string{}, AgedOut: map[string][]string{}}
	for id := range rows {
		frame.Universe = append(frame.Universe, id)
	}
	sort.Strings(frame.Universe)
	return frame
}

// 只做新标的的分批持有规则：持有的标的变老之后不再进入新建的批次，已建的批次持有到重建为止（年龄只在建仓时判断），
// 之后规则变空。修复前持有的标的一律豁免年龄剔除，全选规则每个批次都把它续上，规则永远不空。
func TestMaxAgeHeldRetiresFromHoldingBatches(t *testing.T) {
	program := compile(t, `name: fresh
rules:
  - id: fresh
    type: rank
    score: "1"
    select: {top: 9999}
    allow_empty: true
    universe: {max_age_bars: 30}
    holding: {bars: 2, offsets: all}
    weight: {total: 1}
portfolio: {max_missing: 1}
`)
	rows := map[string]Row{"X": values(), "Y": values()}
	first := evaluate(t, program, agedOutMax(t, "fresh", 0, rows, "Y"), State{})
	assertOK(t, first)
	assertWeights(t, first, map[string]string{"X": "1"})

	// bar 1：X 已超过 max_age_bars。offset 1 的批次重建，不再选 X；offset 0 的批次延续，X 保留半份。
	second := evaluate(t, program, agedOutMax(t, "fresh", 1, rows, "X", "Y"), first.State)
	assertOK(t, second)
	assertWeights(t, second, map[string]string{"X": "0.5"})
	item := findItem(t, second, "fresh", "X")
	require.Equal(t, StageWeighted, item.Stage)
	require.Equal(t, reasonHolding+":"+ReasonAgedOutMax, item.Reason)

	// bar 2：offset 0 的批次也重建，X 清掉，规则变空。
	third := evaluate(t, program, agedOutMax(t, "fresh", 2, rows, "X", "Y"), second.State)
	assertOK(t, third)
	assertWeights(t, third, map[string]string{})
	item = findItem(t, third, "fresh", "X")
	require.Equal(t, StageAgedOut, item.Stage)
	require.Equal(t, ReasonAgedOutMax, item.Reason)
	require.Empty(t, third.State.Rules["fresh"].Held)
}

// 每根重选的规则：持有的标的超过 max_age_bars 当根出场；进出场持有的规则同样出场。min_age_bars 的豁免不变。
func TestMaxAgeHeldExitsRankAndHoldRules(t *testing.T) {
	for _, extra := range []string{"", "\n    hold: {}"} {
		program := compile(t, `name: fresh
rules:
  - id: fresh
    type: rank
    score: "1"
    select: {top: 9999}
    allow_empty: true
    universe: {max_age_bars: 30}
    weight: {total: 1}`+extra+`
portfolio: {max_missing: 1}
`)
		rows := map[string]Row{"X": values()}
		first := evaluate(t, program, agedOutMax(t, "fresh", 0, rows), State{})
		assertWeights(t, first, map[string]string{"X": "1"})
		second := evaluate(t, program, agedOutMax(t, "fresh", 1, rows, "X"), first.State)
		assertOK(t, second)
		assertWeights(t, second, map[string]string{})
		item := findItem(t, second, "fresh", "X")
		require.Equal(t, StageAgedOut, item.Stage, "hold=%q", extra)
		require.Equal(t, ReasonAgedOutMax, item.Reason)
	}

	// min_age_bars 的年龄剔除（没有特殊原因）对持有的标的仍然豁免：探针窗口缺数不让持仓被当作新上市剔除。
	program := compile(t, `name: aged
universe: {min_age_bars: 3}
rules:
  - id: main
    type: rank
    score: "1"
    select: {top: 9999}
    weight: {total: 1}
portfolio: {max_missing: 1}
`)
	rows := map[string]Row{"X": values()}
	first := evaluate(t, program, frameAt(rows, "main", 0), State{})
	assertWeights(t, first, map[string]string{"X": "1"})
	gap := frameAt(rows, "main", 1)
	gap.AgedOut["main"] = []string{"X"}
	second := evaluate(t, program, gap, first.State)
	assertOK(t, second)
	assertWeights(t, second, map[string]string{"X": "1"})
}

func frameAt(rows map[string]Row, ruleID string, index int64) Frame {
	frame := frameOfRows(rows)
	frame.BarIndex = index
	frame.Expected[ruleID] = frame.Universe
	return frame
}
