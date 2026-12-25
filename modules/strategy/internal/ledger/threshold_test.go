package ledger

import (
	"math"
	"testing"
)

// 调仓阈值 10%：差额不超过目标的 10% 不动、不收费、不算未达成；超过就调到目标；开仓、清仓、反向不受限制。
func TestRebalanceThreshold(t *testing.T) {
	const key = "A|swap"
	step := func(l *Ledger, price, weight float64) Outcome {
		return l.Step(Step{Prices: map[string]float64{key: price}, Targets: map[string]float64{key: weight}, OK: true})
	}
	open := func() *Ledger {
		l := NewLedger(100, 0, 10, 3)
		l.RebalanceThreshold = 0.1
		if out := step(l, 10, 0.05); out.Fee == 0 {
			t.Fatal("开仓不受阈值限制，差额再小也要成交")
		}
		return l
	}
	l := open()
	quantity := l.Positions[key].Quantity
	if out := step(l, 10.5, 0.05); out.Fee != 0 || out.Traded != 0 || len(out.Unfilled) != 0 || l.Positions[key].Quantity != quantity {
		t.Fatalf("差额约 5%%，应保持不动：%+v", out)
	}
	if out := step(l, 12, 0.05); out.Fee == 0 || math.Abs(l.Positions[key].Value-0.05*out.EquityAfter) > 1e-6 {
		t.Fatalf("差额约 20%%，应调到目标：%+v value=%v", out, l.Positions[key].Value)
	}
	if out := step(l, 12, -0.05); out.Fee == 0 || l.Positions[key].Quantity >= 0 {
		t.Fatalf("反向不受阈值限制：%+v", out)
	}
	if step(l, 12, 0); l.Holdings() != 0 {
		t.Fatal("清仓不受阈值限制")
	}
	// 现货：刚好等于阈值不动。没有手续费，权益 100、目标 50，现有 55 与 45 都正好差 10%。
	for _, price := range []float64{11, 9} {
		s := NewLedger(100, 0, 0, 3)
		s.RebalanceThreshold = 0.1
		s.Positions["A|spot"], s.Cash = &Position{Quantity: 5, LastPrice: price}, 100-5*price
		if out := s.Step(Step{Prices: map[string]float64{"A|spot": price}, Targets: map[string]float64{"A|spot": 0.5}, OK: true}); out.Traded != 0 {
			t.Fatalf("刚好等于阈值应不动：%+v", out)
		}
	}
}
