package ledger

import (
	"encoding/json"
	"math"
	"math/rand"
	"strings"
	"testing"
)

// 理论账本的随机守恒检查：调仓不产生盈亏，只扣手续费与滑点；估值的变化等于持仓 × 价差 − 资金费；保持数量的键数量不变。
func TestLedgerRandomConservation(t *testing.T) {
	problems := map[string]int{}
	report := func(kind string, seed, bar int, format string, args ...any) {
		problems[kind]++
		if problems[kind] <= 3 {
			t.Errorf("【"+kind+"】seed=%d bar=%d "+format, append([]any{seed, bar}, args...)...)
		}
	}
	keys := []string{"A|spot", "B|spot", "C|spot", "A|swap", "B|swap", "C|swap"}
	bars := 0
	for seed := 0; seed < 1000; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		initial := math.Pow(10, float64(r.Intn(7)))
		book := NewLedger(initial, float64(r.Intn(100)), float64(r.Intn(60)), r.Intn(4))
		book.SlippageRate = float64(r.Intn(50)) / 10000
		prices := map[string]float64{}
		for _, key := range keys {
			prices[key] = math.Pow(10, r.Float64()*6-2)
		}
		useFunding := r.Intn(2) == 0
		swing := []float64{0.05, 0.3, 1.2}[r.Intn(3)]
		for i := 0; i < 30; i++ {
			bars++
			step := Step{Prices: map[string]float64{}, Targets: map[string]float64{}, OK: r.Intn(8) > 0}
			for _, key := range keys {
				prices[key] *= math.Max(0.02, 1+(r.Float64()-0.5)*swing)
				if r.Intn(10) > 0 {
					step.Prices[key] = prices[key]
				}
			}
			if useFunding {
				step.Funding = map[string]float64{}
				for _, key := range keys {
					if strings.HasSuffix(key, "|swap") && r.Intn(4) > 0 {
						step.Funding[key] = (r.Float64() - 0.5) * 0.01
					}
				}
			}
			spotLeft, swapLeft := 1.0, 3.0
			for _, key := range keys {
				if r.Intn(2) == 0 {
					continue
				}
				if strings.HasSuffix(key, "|spot") {
					w := math.Min(spotLeft, float64(r.Intn(11))/10)
					spotLeft -= w
					step.Targets[key] = w
				} else {
					w := math.Min(swapLeft, float64(r.Intn(16))/10)
					swapLeft -= w
					if r.Intn(2) == 0 {
						w = -w
					}
					step.Targets[key] = w
				}
			}
			// 部分持仓只保持数量。
			held := map[string]float64{}
			for key, position := range book.Positions {
				if _, targeted := step.Targets[key]; targeted && r.Intn(6) == 0 {
					step.Hold = append(step.Hold, key)
					held[key] = position.Quantity
				}
			}
			// 估值变化 = Σ 持仓 × 价差 − 资金费
			equity := book.Equity()
			expected := equity
			for key, position := range book.Positions {
				if price, ok := step.Prices[key]; ok {
					expected += position.Quantity * (price - position.LastPrice)
				}
			}
			wasBankrupt := book.Bankrupt
			raw, _ := json.Marshal(book)
			var copied Ledger
			if err := json.Unmarshal(raw, &copied); err != nil {
				report("账本 JSON 往返失败", seed, i, "%v", err)
			}
			out := book.Step(step)
			other := copied.Step(step)
			if a, b := mustJSON(out), mustJSON(other); a != b {
				report("JSON 往返后结果不同", seed, i, "%s\n%s", a, b)
			}
			scale := math.Max(math.Abs(equity), 1)
			for _, p := range book.Positions {
				scale = math.Max(scale, math.Abs(p.Value))
			}
			if math.Abs(out.EquityBefore-(expected-out.Funding)) > 1e-7*scale {
				report("估值不守恒", seed, i, "期望 %.12g 实际 %.12g", expected-out.Funding, out.EquityBefore)
			}
			if math.Abs(out.EquityAfter-(out.EquityBefore-out.Fee-out.Slippage)) > 1e-7*scale {
				report("调仓产生盈亏", seed, i, "前 %.12g 后 %.12g 费 %.12g 滑点 %.12g", out.EquityBefore, out.EquityAfter, out.Fee, out.Slippage)
			}
			if math.IsNaN(out.EquityAfter) || math.IsInf(out.EquityAfter, 0) {
				report("权益不是有限数", seed, i, "")
				break
			}
			for key, p := range book.Positions {
				if strings.HasSuffix(key, "|spot") && p.Quantity < 0 {
					report("现货数量为负", seed, i, "%s %g", key, p.Quantity)
				}
			}
			if step.OK && !book.Bankrupt {
				for key, quantity := range held {
					if position, ok := book.Positions[key]; ok && position.Quantity != quantity {
						report("保持数量的键被调仓", seed, i, "%s %g → %g", key, quantity, position.Quantity)
					}
				}
			}
			if wasBankrupt && step.OK {
				for key := range book.Positions {
					if _, ok := step.Prices[key]; ok {
						report("爆仓后仍持有可成交的标的", seed, i, "%s", key)
					}
				}
			}
			if step.OK && !book.Bankrupt && out.BuyScale == nil && len(out.Unfilled) == 0 && out.EquityAfter > 0 {
				// 全部成交时，期末权重应当等于目标（误差只来自费用迭代）。
				for key, w := range step.Targets {
					if _, ok := held[key]; ok {
						continue
					}
					if _, priced := step.Prices[key]; !priced {
						continue // 断价冻结的持仓不动，差一点手续费是对的
					}
					position, ok := book.Positions[key]
					value := 0.0
					if ok {
						value = position.Value
					}
					if math.Abs(value-w*out.EquityAfter) > 1e-4*scale {
						report("成交后偏离目标", seed, i, "%s 目标 %.6g 实际 %.6g 权益 %.6g\n调仓前账本 %s\n输入 %s\n结果 %s", key, w*out.EquityAfter, value, out.EquityAfter, string(raw), mustJSON(step), mustJSON(out))
					}
				}
			}
		}
	}
	t.Logf("共 %d 期", bars)
	for kind, count := range problems {
		t.Logf("%6d  %s", count, kind)
	}
}

func mustJSON(v any) string { raw, _ := json.Marshal(v); return string(raw) }
