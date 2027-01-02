package book

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

func near(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s = %.9f，期望 %.9f", label, got, want)
	}
}

// heldBook 构造 A、B 各持 50、现金 0 的账本。
func heldBook(feeBps float64) *Book {
	b := NewBook(0, feeBps, 0, 3)
	b.Positions["A"] = &Position{Quantity: 5, LastPrice: 10, Value: 50}
	b.Positions["B"] = &Position{Quantity: 50, LastPrice: 1, Value: 50}
	return b
}

// S22 算例一：A 缺价冻结、目标全仓 B：B 不能增持，现金不为负，记录目标未达成，手续费只按实际成交额。
func TestS22FrozenHoldingDoesNotFundPurchases(t *testing.T) {
	b := heldBook(10)
	outcome := b.Step(Step{OK: true, Prices: map[string]float64{"B": 1}, Targets: map[string]float64{"B": 1}})
	near(t, "成交前权益", outcome.EquityBefore, 100)
	near(t, "B 的市值", b.Positions["B"].Value, 50)
	near(t, "A 的市值", b.Positions["A"].Value, 50)
	if !b.Positions["A"].Frozen {
		t.Fatal("A 应冻结")
	}
	if b.Cash < 0 {
		t.Fatalf("现金不能为负：%f", b.Cash)
	}
	near(t, "成交额", outcome.Traded, 0)
	near(t, "手续费", outcome.Fee, 0)
	if !reflect.DeepEqual(outcome.Unfilled, []string{"A", "B"}) {
		t.Fatalf("应记录 A（冻结）与 B（资金不足）目标未达成：%v", outcome.Unfilled)
	}
}

// S22 算例二：A 冻结 50，B 目标 20%：B 卖到 20 而不是 10，目标分母是总权益。
func TestS22TargetsUseTotalEquityDenominator(t *testing.T) {
	b := heldBook(0)
	outcome := b.Step(Step{OK: true, Prices: map[string]float64{"B": 1}, Targets: map[string]float64{"B": 0.2}})
	near(t, "B 的市值", b.Positions["B"].Value, 20)
	near(t, "现金", b.Cash, 30)
	near(t, "成交额", outcome.Traded, 30)
	near(t, "单边换手", outcome.Turnover, 0.15)
	near(t, "成交后权益", outcome.EquityAfter, 100)
}

// 只保持数量的键：价格变了也不调回目标权重、不计费，另一个标的照常调仓；缺价时也不算目标未达成。
func TestHoldKeepsQuantity(t *testing.T) {
	b := heldBook(10)
	outcome := b.Step(Step{OK: true, Prices: map[string]float64{"A": 20, "B": 1}, Targets: map[string]float64{"A": 0.5, "B": 0.1}, Hold: []string{"A"}})
	near(t, "A 的数量", b.Positions["A"].Quantity, 5)
	near(t, "成交额只有 B", outcome.Traded, 50-b.Positions["B"].Value)
	outcome = b.Step(Step{OK: true, Prices: map[string]float64{"B": 1}, Targets: map[string]float64{"A": 0.1, "B": 0.1}, Hold: []string{"A"}})
	near(t, "缺价时 A 的数量", b.Positions["A"].Quantity, 5)
	if len(outcome.Unfilled) != 0 {
		t.Fatalf("保持数量的键不算目标未达成：%v", outcome.Unfilled)
	}
}

// 带费用的全仓建仓与全量换仓：资金守恒、现金不为负、费用只按实际成交额。
func TestBookFullRebalanceConservesCapital(t *testing.T) {
	b := NewBook(100, 10, 0, 3)
	first := b.Step(Step{OK: true, Prices: map[string]float64{"A": 10, "B": 5}, Targets: map[string]float64{"A": 0.5, "B": 0.5}})
	if b.Cash < 0 {
		t.Fatalf("现金不能为负：%f", b.Cash)
	}
	near(t, "首期成交额", first.Traded, b.Positions["A"].Value+b.Positions["B"].Value)
	near(t, "首期手续费", first.Fee, first.Traded*0.001)
	near(t, "首期资金守恒", b.Cash+b.Positions["A"].Value+b.Positions["B"].Value+first.Fee, 100)
	near(t, "A 与 B 等权", b.Positions["A"].Value, b.Positions["B"].Value)
	// 全量换仓到 C。
	equity := b.Equity()
	second := b.Step(Step{OK: true, Prices: map[string]float64{"A": 10, "B": 5, "C": 2}, Targets: map[string]float64{"C": 1}})
	if _, ok := b.Positions["A"]; ok {
		t.Fatal("A 应清空")
	}
	if b.Cash < 0 {
		t.Fatalf("现金不能为负：%f", b.Cash)
	}
	near(t, "换仓后资金守恒", b.Equity()+second.Fee, equity)
	near(t, "换仓费用", second.Fee, second.Traded*0.001)
	if len(second.Unfilled) != 0 {
		t.Fatalf("资金足够时不应有未达成：%v", second.Unfilled)
	}
}

// 目标不变但价格漂移后再平衡：三期已知价格，断言持仓、现金、收益与换手。
func TestBookRebalancesAfterPriceDrift(t *testing.T) {
	b := NewBook(100, 0, 0, 3)
	b.Step(Step{OK: true, Prices: map[string]float64{"A": 10, "B": 10}, Targets: map[string]float64{"A": 0.5, "B": 0.5}})
	near(t, "A 数量", b.Positions["A"].Quantity, 5)
	drift := b.Step(Step{OK: true, Prices: map[string]float64{"A": 20, "B": 10}, Targets: map[string]float64{"A": 0.5, "B": 0.5}})
	near(t, "漂移后成交前权益", drift.EquityBefore, 150)
	near(t, "A 再平衡到 75", b.Positions["A"].Value, 75)
	near(t, "B 再平衡到 75", b.Positions["B"].Value, 75)
	near(t, "再平衡成交额", drift.Traded, 50)
	near(t, "再平衡单边换手", drift.Turnover, 50.0/2/150)
	third := b.Step(Step{OK: true, Prices: map[string]float64{"A": 20, "B": 5}, Targets: map[string]float64{"A": 0.5, "B": 0.5}})
	near(t, "第三期成交前权益", third.EquityBefore, 112.5)
	near(t, "现金", b.Cash, 0)
}

// S27：连续缺价，第 K 期恰好 skipped：不成交、不清算、只推进计数；下一 ok 期仍无价则按最后价清算。
func TestS27LiquidationOnlyOnOkBars(t *testing.T) {
	b := NewBook(0, 10, 0, 3)
	b.Positions["A"] = &Position{Quantity: 10, LastPrice: 10, Value: 100}
	for bar := 1; bar <= 2; bar++ {
		outcome := b.Step(Step{OK: true, Prices: map[string]float64{}, Targets: map[string]float64{"A": 1}})
		if len(outcome.Liquidated) != 0 || b.Positions["A"].MissingBars != bar {
			t.Fatalf("第 %d 期不应清算：%+v %+v", bar, outcome, b.Positions["A"])
		}
	}
	skipped := b.Step(Step{OK: false, Prices: map[string]float64{}})
	if len(skipped.Liquidated) != 0 || b.Positions["A"].MissingBars != 3 || skipped.Traded != 0 {
		t.Fatalf("skipped 期只推进计数：%+v %+v", skipped, b.Positions["A"])
	}
	liquidated := b.Step(Step{OK: true, Prices: map[string]float64{}, Targets: map[string]float64{"A": 1}})
	if !reflect.DeepEqual(liquidated.Liquidated, []string{"A"}) {
		t.Fatalf("下一 ok 期仍无价应清算：%+v", liquidated)
	}
	near(t, "按最后价清算后的现金", b.Cash, 100*(1-0.001))
	near(t, "清算费用", liquidated.Fee, 0.1)
	if _, ok := b.Positions["A"]; ok {
		t.Fatal("清算后不应再持有 A")
	}
}

// S27：重新有价则回到可成交并清零计数，按当期目标处理。
func TestS27PriceReturnResetsCounter(t *testing.T) {
	b := NewBook(0, 0, 0, 3)
	b.Positions["A"] = &Position{Quantity: 10, LastPrice: 10, Value: 100}
	b.Step(Step{OK: true, Prices: map[string]float64{}, Targets: map[string]float64{"A": 1}})
	b.Step(Step{OK: true, Prices: map[string]float64{}, Targets: map[string]float64{"A": 1}})
	b.Step(Step{OK: false, Prices: map[string]float64{}})
	back := b.Step(Step{OK: true, Prices: map[string]float64{"A": 12}, Targets: map[string]float64{"A": 0.5}})
	position := b.Positions["A"]
	if position == nil || position.Frozen || position.MissingBars != 0 || len(back.Liquidated) != 0 {
		t.Fatalf("重新有价应回到可成交并清零计数：%+v %+v", position, back)
	}
	near(t, "按当期目标减仓到一半", position.Value, 60)
	near(t, "现金", b.Cash, 60)
}

// 冻结持仓的调仓记为未成交；下期有价后执行。
func TestFrozenRebalanceExecutesWhenPriceReturns(t *testing.T) {
	b := heldBook(0)
	frozen := b.Step(Step{OK: true, Prices: map[string]float64{"B": 1}, Targets: map[string]float64{"B": 0.5}})
	if !reflect.DeepEqual(frozen.Unfilled, []string{"A"}) {
		t.Fatalf("冻结的 A 应记为未成交：%v", frozen.Unfilled)
	}
	near(t, "A 保留", b.Positions["A"].Value, 50)
	resumed := b.Step(Step{OK: true, Prices: map[string]float64{"A": 10, "B": 1}, Targets: map[string]float64{"B": 0.5}})
	if _, ok := b.Positions["A"]; ok || len(resumed.Unfilled) != 0 {
		t.Fatalf("A 有价后应卖出：%+v %+v", b.Positions, resumed)
	}
	near(t, "现金", b.Cash, 50)
}

// 买单缩减后费用只按实际成交额计。
func TestScaledBuysChargeFeesOnActualTrades(t *testing.T) {
	b := NewBook(10, 100, 0, 3)
	b.Positions["A"] = &Position{Quantity: 9, LastPrice: 10, Value: 90}
	outcome := b.Step(Step{OK: true, Prices: map[string]float64{"B": 1}, Targets: map[string]float64{"A": 0.9, "B": 0.5}})
	if outcome.BuyScale == nil || *outcome.BuyScale <= 0 || *outcome.BuyScale >= 1 {
		t.Fatalf("应按比例缩减买单：%+v", outcome)
	}
	near(t, "费用等于实际成交额乘费率", outcome.Fee, outcome.Traded*0.01)
	if b.Cash < 0 {
		t.Fatalf("现金不能为负：%f", b.Cash)
	}
}

// 初始权益较大时，迭代残差不能被当作目标未达成：粉尘阈值相对权益计算。
// 构造上一期留下的残差：现金 1e-10，B 比目标少约 1e-10；补这笔粉尘级的仓不应报未达成。
func TestLargeEquityResidualIsNotUnfilled(t *testing.T) {
	b := NewBook(1e-10, 10, 0, 3)
	b.Positions["A"] = &Position{Quantity: 10, LastPrice: 5, Value: 50}
	b.Positions["B"] = &Position{Quantity: 4.99999999999, LastPrice: 10, Value: 49.9999999999}
	outcome := b.Step(Step{OK: true, Prices: map[string]float64{"A": 5, "B": 10}, Targets: map[string]float64{"A": 0.5, "B": 0.5}})
	if len(outcome.Unfilled) != 0 || outcome.BuyScale != nil {
		t.Fatalf("粉尘级缺口不应记为未达成：%+v", outcome)
	}
	if b.Cash < 0 {
		t.Fatalf("现金不能为负：%g", b.Cash)
	}
}

// 现金为 0 时买入全部无法成交，缩减比例 0 也要显式给出。
func TestZeroCashReportsZeroBuyScale(t *testing.T) {
	b := NewBook(0, 10, 0, 3)
	b.Positions["A"] = &Position{Quantity: 10, LastPrice: 10, Value: 100}
	outcome := b.Step(Step{OK: true, Prices: map[string]float64{"B": 1}, Targets: map[string]float64{"A": 0.5, "B": 0.5}})
	if outcome.BuyScale == nil || *outcome.BuyScale != 0 {
		t.Fatalf("现金为 0 时缩减比例应为 0：%+v", outcome)
	}
	raw, err := json.Marshal(outcome)
	if err != nil || !strings.Contains(string(raw), `"buy_scale":0`) {
		t.Fatalf("JSON 应包含 buy_scale=0：%s err=%v", raw, err)
	}
}

// 市场中性多空永续：净名义价值抵消为 0，总名义价值等于多空绝对值之和（2 倍权益）；skipped 期同样保留。
func TestSwapGrossValueTracksLongShortExposure(t *testing.T) {
	b := NewBook(100, 0, 0, 3)
	opened := b.Step(Step{
		OK:      true,
		Prices:  map[string]float64{"A|swap": 10, "B|swap": 20},
		Targets: map[string]float64{"A|swap": 1, "B|swap": -1},
	})
	near(t, "现货市值", opened.SpotValue, 0)
	near(t, "永续净名义价值", opened.SwapValue, 0)
	near(t, "永续总名义价值", opened.SwapGrossValue, 2*opened.EquityAfter)

	skipped := b.Step(Step{
		OK:     false,
		Prices: map[string]float64{"A|swap": 12, "B|swap": 20},
	})
	// A 涨 20% → 多头名义 120、空头名义 -100，净值 20，总名义 220。
	near(t, "skipped 期永续净名义价值", skipped.SwapValue, 20)
	near(t, "skipped 期永续总名义价值", skipped.SwapGrossValue, 220)
}
