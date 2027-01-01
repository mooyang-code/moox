package engine

import (
	"strings"
	"testing"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// 运行错误只写中文原因，底层求值错误原文不进入结果。通过合法编译的整数取模除零（1 % (close > 0 ? 0 : 1)）
// 实际触发字节码 VM 运行时报错，验证布尔阶段（filter）与分数阶段（score）的中文兜底原因。
func TestRuntimeErrorsAreChinese(t *testing.T) {
	// 1. 布尔阶段运行时错误（filter 触发整数取模除以零）
	boolStrategy, err := dsl.Parse([]byte(`name: bool_err
market: {select: spot, prefer: spot}
rules:
  - id: r1
    type: rank
    filter: "(1 % (close > 0 ? 0 : 1)) == 0"
    score: "close"
    select: {top: 1}
    weight: {total: 1}
portfolio: {leverage: 1, max_missing: 1}
`))
	if err != nil {
		t.Fatal(err)
	}
	boolProgram, err := dsl.Compile(boolStrategy, []string{"close"})
	if err != nil {
		t.Fatal(err)
	}
	f := Frame{
		BarIndex: 1,
		Universe: []string{"A"},
		Expected: map[string][]string{"r1": {"A"}},
		Markets:  map[string]MarketInput{dsl.MarketSpot: {Rows: map[string]Row{"A": {Values: map[string]float64{"close": 1}}}}},
	}
	dec, err := Evaluate(boolProgram, f, State{})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Status != StatusSkipped || dec.SkipReason != SkipConfigError {
		t.Fatalf("布尔阶段运行错误应触发 config_error 跳过，实际 status=%s reason=%s", dec.Status, dec.SkipReason)
	}
	notes := strings.Join(dec.Summary.Notes, ";")
	if !strings.Contains(notes, "表达式求值出错") {
		t.Fatalf("布尔阶段运行错误说明应只含中文原因：%q", notes)
	}

	// 2. 分数阶段运行时错误（score 触发整数取模除以零，allow_empty=true 保留明细检查）
	scoreStrategy, err := dsl.Parse([]byte(`name: score_err
market: {select: spot, prefer: spot}
rules:
  - id: r1
    type: rank
    allow_empty: true
    score: "1 % (close > 0 ? 0 : 1)"
    select: {top: 1}
    weight: {total: 1}
portfolio: {leverage: 1, max_missing: 1}
`))
	if err != nil {
		t.Fatal(err)
	}
	scoreProgram, err := dsl.Compile(scoreStrategy, []string{"close"})
	if err != nil {
		t.Fatal(err)
	}
	dec, err = Evaluate(scoreProgram, f, State{})
	if err != nil {
		t.Fatal(err)
	}
	if len(dec.Items) != 1 || dec.Items[0].Reason != scoreRuntimeReason {
		t.Fatalf("分数阶段运行错误应写成 %q，实际 items=%+v", scoreRuntimeReason, dec.Items)
	}
}
