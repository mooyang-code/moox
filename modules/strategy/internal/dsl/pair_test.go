package dsl

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const pairDSL = `name: p
market: {select: swap}
rules:
  - id: carry
    type: pair
    pairs: [{id: a, long: A, short: B, ratio: 2}]
    let: {carry: "short.f - long.f", half: "carry / ratio"}
    score: "half"
    weight: {total: 1}
`

func TestPairRuleDefaults(t *testing.T) {
	strategy, err := Parse([]byte(pairDSL))
	require.NoError(t, err)
	rule := strategy.Rules[0]
	require.True(t, rule.AllowEmpty)
	require.Equal(t, 24, rule.OnMissing.KeepBars)
	require.Equal(t, float64(1), rule.Select.Top)
	require.Equal(t, []string{"A", "B"}, rule.Universe.Include)
	columns, err := PairMarketColumns(strategy)
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"swap": {"close", "f"}}, columns)
	program, err := Compile(strategy, []string{"long.f", "short.f"})
	require.NoError(t, err)
	require.Equal(t, []string{"long.f", "short.f", "carry", "half"}, program.Rules[0].Columns())
	_, err = Compile(strategy, []string{"long.f"})
	require.ErrorContains(t, err, "short.f")
}

func TestPairRuleRejects(t *testing.T) {
	for _, tc := range []struct{ name, old, new, want string }{
		{"漏写前缀", `score: "half"`, `score: "f"`, "没有定义"},
		{"let 不能用截面函数", `"short.f - long.f"`, `"rank(short.f)"`, "只能在 score"},
		{"let 引用后面的名字", `carry: "short.f - long.f"`, `carry: "half"`, "没有定义"},
		{"let 用保留名", "half:", "long:", "不可用"},
		{"上一根", `score: "half"`, `score: "half + bars[-1].f"`, "bars[-1]"},
		{"可变参数", `score: "half"`, `score: "half * params(\"x__var\", \"n\")"`, "params()"},
		{"没写市场", "market: {select: swap}\n", "", "必须写 market"},
		{"纯现货", "select: swap", "select: spot", "必须写 market"},
		{"比例越界", "ratio: 2", "ratio: 11", "ratio 必须在"},
		{"同一标的同一市场", "short: B", "short: A", "同时属于配对"},
		{"不支持方向", "score:", "side: short\n    score:", "不支持 side"},
		{"不支持止损", "score:", "stop: {stop_loss: 0.1}\n    score:", "stop"},
		{"没用到的 let", `half: "carry / ratio"`, `half: "carry / ratio", extra: "long.f"`, "没有被用到"},
		{"策略级名单", "rules:", "universe: {exclude: [A]}\nrules:", "不起作用"},
		{"最少标的数", "rules:", "portfolio: {min_universe: 2}\nrules:", "min_universe"},
		{"单标的上限", "rules:", "portfolio: {max_weight: 0.5}\nrules:", "max_weight"},
		{"自动配对要两个市场", "pairs: [{id: a, long: A, short: B, ratio: 2}]", "pairs: spot_swap\n    select: {top: 3}", "select 为 both"},
		{"rank 规则不能写配对", "type: pair", "type: rank", "只能用在 type: pair"},
		{"混写", "rules:", "portfolio: {leverage: 2}\nrules:\n  - {id: r, score: \"f\", select: {top: 1}, weight: 0.1}", "不能与 rank"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, 1, strings.Count(pairDSL, tc.old), tc.old)
			_, err := Parse([]byte(strings.Replace(pairDSL, tc.old, tc.new, 1)))
			require.ErrorContains(t, err, tc.want)
		})
	}
	both := strings.Replace(pairDSL, "select: swap", "select: both, prefer: swap", 1)
	_, err := Parse([]byte(both))
	require.NoError(t, err)
	_, err = Parse([]byte(strings.Replace(strings.Replace(both, "ratio: 2", "ratio: 0.5", 1), "weight: {total: 1}", "weight: {total: 2}\nportfolio: {leverage: 2}", 1)))
	require.ErrorContains(t, err, "现货腿合计")
}
