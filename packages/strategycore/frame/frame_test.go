package frame

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

func TestBuildSetsPointInTimeMembership(t *testing.T) {
	strategy, err := dsl.Parse([]byte(`name: pit_sets
universe:
  tags: [binance_swap]
  exclude: [BTC-USDT]
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 2}
    weight: {total: 1}
`))
	require.NoError(t, err)

	t1 := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 2, 1, 0, 0, 0, time.UTC)
	pitMembers := func(_ context.Context, barEnd time.Time, tagID string) ([]string, error) {
		require.Equal(t, "binance_swap", tagID)
		if barEnd.Before(t2) {
			return []string{"BTC-USDT", "ETH-USDT", "OLD-USDT"}, nil
		}
		return []string{"BTC-USDT", "ETH-USDT", "NEW-USDT"}, nil
	}
	subjects := []Subject{
		{SubjectID: "BTC-USDT", Active: true},
		{SubjectID: "ETH-USDT", Active: true},
		{SubjectID: "OLD-USDT", Active: true},
		{SubjectID: "NEW-USDT", Active: true},
	}

	s1, err := BuildSets(context.Background(), pitMembers, strategy, t1, subjects, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"ETH-USDT", "OLD-USDT"}, s1.Expected["r"])

	s2, err := BuildSets(context.Background(), pitMembers, strategy, t2, subjects, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"ETH-USDT", "NEW-USDT"}, s2.Expected["r"])
}

func TestResolvedExpectedSourcesAndTargetBarEndOffset(t *testing.T) {
	resolved := Resolved{
		Market:   dsl.SingleMarket(dsl.MarketSwap),
		Bar:      "1h@15m",
		Calendar: period.DefaultCalendar,
		Sources: map[string]SourceBinding{
			"daily": {Bar: "1d", Calendar: period.DefaultCalendar, ViewColumns: []string{"sig"}},
		},
	}
	require.Equal(t, []string{dsl.MarketSwap}, resolved.Markets())
	// 1h@15m 主帧：23:15~00:15 这根的 barEnd 为次日 00:15，包含次日 00:00 收盘的 1d 来源。
	barEnd := time.Date(2026, 6, 2, 0, 15, 0, 0, time.UTC)
	expected, err := resolved.ExpectedSources(barEnd)
	require.NoError(t, err)
	require.Equal(t, []string{"daily"}, expected)

	// 下一根 00:15~01:15 不应再等 daily。
	nextEnd := time.Date(2026, 6, 2, 1, 15, 0, 0, time.UTC)
	expected, err = resolved.ExpectedSources(nextEnd)
	require.NoError(t, err)
	require.Empty(t, expected)

	// 互逆映射：00:00 收盘的日线映射到 00:15 收盘的主帧。
	sourceEnd := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	target, err := resolved.SourceTargetBarEnd(sourceEnd)
	require.NoError(t, err)
	require.Equal(t, barEnd, target)
}

func TestPresence3BarToleranceAndGap(t *testing.T) {
	resolved := Resolved{Calendar: period.DefaultCalendar, Bar: "1h", MinAgeBars: 10}
	p := NewPresence(resolved, nil)
	// bar 100, N=10 => target=91, tolerance window [89, 91].
	p.AddIndex("A", 89) // 容忍窗口左边界
	p.AddIndex("B", 88) // 落在容忍窗口外

	got, err := p.Probe(10, period.PeriodBoundaries{BarIndex: 100})(context.Background(), []string{"A", "B"})
	require.NoError(t, err)
	require.Contains(t, got, "A")
	require.NotContains(t, got, "B")

	// 之后整窗为空：已通过的 A 仍放行，未通过的 B 遇到整窗为空报 history_insufficient。
	got, err = p.Probe(10, period.PeriodBoundaries{BarIndex: 200})(context.Background(), []string{"A"})
	require.NoError(t, err)
	require.Contains(t, got, "A")

	_, err = p.Probe(10, period.PeriodBoundaries{BarIndex: 200})(context.Background(), []string{"B"})
	var skip *SkipError
	require.ErrorAs(t, err, &skip)
	require.Equal(t, SkipHistoryInsufficient, skip.Reason)
}

func TestPresenceForkPreservesPassedAndGuardsReadOnly(t *testing.T) {
	resolved := Resolved{Calendar: period.DefaultCalendar, Bar: "1h", MinAgeBars: 10}
	parent := NewPresence(resolved, map[int]map[string]struct{}{10: {"SEED": {}}})
	parent.AddIndex("A", 89)

	forked := parent.Fork()
	require.Contains(t, forked.Passed()[10], "SEED", "Fork 必须完整保留既有 passed 种子")

	// 在副本上通过新标的，不得污染父对象的 passed
	got, err := forked.Probe(10, period.PeriodBoundaries{BarIndex: 100})(context.Background(), []string{"SEED", "A"})
	require.NoError(t, err)
	require.Contains(t, got, "SEED")
	require.Contains(t, got, "A")
	require.NotContains(t, parent.Passed()[10], "A", "副本写入 passed 不得影响父对象")

	// 只读副本共享页位图，禁止再调用 Add / AddIndex 修改页位图（防止破坏父对象）
	barStart := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)
	require.Panics(t, func() {
		forked.AddIndex("NEW", 100)
	})
	require.Panics(t, func() {
		forked.Add(resolved, RangeRows{
			Bars: map[int64]map[string]Row{
				barStart.Unix(): {"NEW": {DataTime: barStart}},
			},
		})
	})
}

func TestAssembleFrameAndMergeSourceRowsAndMarkSuspended(t *testing.T) {
	strategy, err := dsl.Parse([]byte(`name: assemble_test
bar: 1h
market: {select: swap}
sources:
  daily: {bar: 1d}
rules:
  - id: r
    type: rank
    score: "daily.sig + close"
    select: {top: 1}
    weight: {total: 1}
`))
	require.NoError(t, err)
	resolved := NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close"}, nil, map[string]SourceBinding{
		"daily": {Bar: "1d", Calendar: period.DefaultCalendar, ViewColumns: []string{"sig"}},
	})
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	require.NoError(t, err)

	barStart := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)
	boundary, err := period.FromStorageStart(period.DefaultCalendar, "1h", barStart)
	require.NoError(t, err)

	subjects := []Subject{
		{SubjectID: "A", Active: true},
		{SubjectID: "B", Active: true, Suspended: true},
	}
	sets, err := BuildSets(context.Background(), nil, strategy, boundary.BarEnd, subjects, []string{"A", "B"})
	require.NoError(t, err)

	failed := MarkSuspended(nil, program, sets.Subjects)
	require.Equal(t, engine.FailedSuspended, failed["close"]["B"])

	f := AssembleFrame(Assembly{
		Program:  program,
		Boundary: boundary,
		Sets:     sets,
		Markets: []MarketRows{{
			Market:  dsl.MarketSwap,
			Current: map[string]Row{"A": {SubjectID: "A", DataTime: barStart, Values: map[string]float64{"close": 10}}},
			Failed:  failed,
		}},
	})
	srcRow := Row{SubjectID: "A", Values: map[string]float64{"sig": 2.5}}
	MergeSourceRows(f.Markets[dsl.MarketSwap].Rows, "daily", map[string]Row{"A": srcRow})
	require.Equal(t, 10.0, f.Markets[dsl.MarketSwap].Rows["A"].Values["close"])
	require.Equal(t, 2.5, f.Markets[dsl.MarketSwap].Rows["A"].Values["daily.sig"])

	// 校验 AssembleColumnFrame + MergeColumnSource + EvaluateColumns 与通用帧 + Evaluate 逐位一致，且跨 bar 复用 EvalSession 正确。
	session := engine.NewEvalSession(program)
	assembly := Assembly{
		Program:  program,
		Boundary: boundary,
		Sets:     sets,
		Markets: []MarketRows{{
			Market:  dsl.MarketSwap,
			Current: map[string]Row{"A": {SubjectID: "A", DataTime: barStart, Values: map[string]float64{"close": 10}}},
			Failed:  failed,
		}},
	}
	cf := AssembleColumnFrame(session, assembly, engine.State{})
	MergeColumnSource(cf, dsl.MarketSwap, "daily", map[string]Row{"A": srcRow})
	colDec, err := engine.EvaluateColumns(program, cf, engine.State{}, engine.EvaluateOptions{Explain: true, Session: session})
	require.NoError(t, err)
	ref, err := engine.Evaluate(program, f, engine.State{})
	require.NoError(t, err)
	require.Equal(t, ref.Targets, colDec.Targets)
	require.Equal(t, ref.State, colDec.State)
	require.Equal(t, ref.Summary, colDec.Summary)
	require.Equal(t, ref.Items, colDec.Items)

	// 第二根 bar 复用同一 EvalSession 并新增标的 C、更新来源列与行情，确认跨 bar 复用无残值泄漏。
	barStart2 := barStart.Add(time.Hour)
	boundary2, err := period.FromStorageStart(period.DefaultCalendar, "1h", barStart2)
	require.NoError(t, err)
	subjects2 := []Subject{
		{SubjectID: "A", Active: true},
		{SubjectID: "B", Active: true},
		{SubjectID: "C", Active: true},
	}
	sets2, err := BuildSets(context.Background(), nil, strategy, boundary2.BarEnd, subjects2, []string{"A", "B", "C"})
	require.NoError(t, err)
	assembly2 := Assembly{
		Program:  program,
		Boundary: boundary2,
		Sets:     sets2,
		Markets: []MarketRows{{
			Market: dsl.MarketSwap,
			Current: map[string]Row{
				"A": {SubjectID: "A", DataTime: barStart2, Values: map[string]float64{"close": 8}},
				"C": {SubjectID: "C", DataTime: barStart2, Values: map[string]float64{"close": 12}},
			},
		}},
	}
	srcRows2 := map[string]Row{
		"A": {SubjectID: "A", Values: map[string]float64{"sig": 1.0}},
		"C": {SubjectID: "C", Values: map[string]float64{"sig": 3.5}},
	}
	f2 := AssembleFrame(assembly2)
	MergeSourceRows(f2.Markets[dsl.MarketSwap].Rows, "daily", srcRows2)
	cf2 := AssembleColumnFrame(session, assembly2, colDec.State)
	MergeColumnSource(cf2, dsl.MarketSwap, "daily", srcRows2)
	colDec2, err := engine.EvaluateColumns(program, cf2, colDec.State, engine.EvaluateOptions{Explain: true, Session: session})
	require.NoError(t, err)
	ref2, err := engine.Evaluate(program, f2, ref.State)
	require.NoError(t, err)
	require.Equal(t, ref2.Targets, colDec2.Targets)
	require.Equal(t, ref2.State, colDec2.State)
	require.Equal(t, ref2.Summary, colDec2.Summary)
	require.Equal(t, ref2.Items, colDec2.Items)
}

func TestSetsInstrumentsSortedWithUnsortedUniverse(t *testing.T) {
	s := Sets{
		Universe: []string{"Z", "A", "M"},
		Expected: map[string][]string{"r": {"Z", "A", "M"}},
		AgedOut:  map[string][]string{"r": {"M"}},
	}
	require.Equal(t, []string{"A", "Z"}, s.Instruments())
}
