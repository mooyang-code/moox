package perfmetrics

import (
	"math"
	"testing"
	"time"
)

func TestComputeMarginIdentityAndGuards(t *testing.T) {
	// 精确恒等式检验：净 Margin = 毛 Margin - 手续费 bps - 滑点 bps + 资金费净收入 bps。
	cases := []struct {
		name     string
		initial  float64
		final    float64
		traded   float64
		fee      float64
		slippage float64
		funding  float64 // 净收入（正为收、负为付）
	}{
		{
			name:     "positive_funding_income_unit_equity",
			initial:  1,
			final:    1.0325,
			traded:   12.5,
			fee:      0.00625,
			slippage: 0.0025,
			funding:  0.00125,
		},
		{
			name:     "negative_funding_paid_large_equity",
			initial:  10000,
			final:    9850.5,
			traded:   250000,
			fee:      125,
			slippage: 50,
			funding:  -32.5,
		},
		{
			name:     "tiny_unit_equity_fee_and_slippage",
			initial:  1,
			final:    0.99998,
			traded:   0.02,
			fee:      0.00001,
			slippage: 0.00001,
			funding:  0,
		},
		{
			name:     "bankrupt_negative_final_equity",
			initial:  1,
			final:    -0.05,
			traded:   4.2,
			fee:      0.0021,
			slippage: 0.00084,
			funding:  -0.001,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeMargin(tc.initial, tc.final, tc.traded, tc.fee, tc.slippage, tc.funding)
			if got.GrossMarginBps == nil || got.NetMarginBps == nil {
				t.Fatalf("有效成交应产出毛/净 Margin：%+v", got)
			}
			feeBps := (tc.fee / tc.traded) * 10000
			slipBps := (tc.slippage / tc.traded) * 10000
			fundingBps := (tc.funding / tc.traded) * 10000
			reconstructedNet := *got.GrossMarginBps - feeBps - slipBps + fundingBps
			if diff := math.Abs(*got.NetMarginBps - reconstructedNet); diff >= 1e-9 {
				t.Fatalf("Margin 恒等式误差过大：net=%.12f reconstructed=%.12f diff=%g", *got.NetMarginBps, reconstructedNet, diff)
			}
			// 规模不变性：所有金额同乘 1000，毛/净 Margin（bps）完全一致。
			scaled := ComputeMargin(tc.initial*1000, tc.final*1000, tc.traded*1000, tc.fee*1000, tc.slippage*1000, tc.funding*1000)
			if scaled.GrossMarginBps == nil || scaled.NetMarginBps == nil {
				t.Fatalf("同比例缩放后应有值：%+v", scaled)
			}
			if math.Abs(*scaled.GrossMarginBps-*got.GrossMarginBps) >= 1e-9 || math.Abs(*scaled.NetMarginBps-*got.NetMarginBps) >= 1e-9 {
				t.Fatalf("规模不变性失效：orig=(%.12f,%.12f) scaled=(%.12f,%.12f)",
					*got.GrossMarginBps, *got.NetMarginBps, *scaled.GrossMarginBps, *scaled.NetMarginBps)
			}
		})
	}

	// 零成交、负成交、粉尘成交与非有限输入均省略。
	invalid := []struct {
		name                                           string
		initial, final, traded, fee, slippage, funding float64
	}{
		{"zero_traded", 1, 1, 0, 0, 0, 0},
		{"negative_traded", 1, 1.1, -0.5, 0, 0, 0},
		{"dust_traded", 10000, 10001, 1e-9, 0, 0, 0},
		{"nan_input", 1, math.NaN(), 10, 0, 0, 0},
		{"inf_input", 1, 1.1, math.Inf(1), 0, 0, 0},
		{"one_sided_overflow_gross", 1, 1.1, 1e-3, 1e307, 0, 0},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeMargin(tc.initial, tc.final, tc.traded, tc.fee, tc.slippage, tc.funding)
			if got.GrossMarginBps != nil || got.NetMarginBps != nil {
				t.Fatalf("非法/零成交输入应省略 Margin：%+v", got)
			}
		})
	}
}

func TestDailyResampleAndReturnsFromInitial(t *testing.T) {
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	// 1h K 线：23:00~00:00（barEnd=次日 00:00）按 barEnd - 1h 归属开盘所在 UTC 日。
	hourKey := func(t time.Time) string { return t.Add(-time.Hour).UTC().Format("2006-01-02") }
	points := []Point{
		{Time: base.Add(1 * time.Hour), Value: 1.01},
		{Time: base.Add(12 * time.Hour), Value: 1.02},
		{Time: base.Add(24 * time.Hour), Value: 1.05}, // 2026-09-01 收盘
		{Time: base.Add(25 * time.Hour), Value: 1.03}, // 2026-09-02 第 1 根
		{Time: base.Add(48 * time.Hour), Value: 1.10}, // 2026-09-02 收盘
		{Time: base.Add(50 * time.Hour), Value: math.NaN()},
		{Time: base.Add(72 * time.Hour), Value: 1.045}, // 2026-09-03 收盘
	}
	daily := ResampleDaily(points, hourKey)
	if len(daily) != 3 {
		t.Fatalf("应重采样为 3 天：%v", daily)
	}
	wantVals := []float64{1.05, 1.10, 1.045}
	for i, want := range wantVals {
		if math.Abs(daily[i].Value-want) > 1e-12 {
			t.Fatalf("第 %d 天收盘权益 = %v，期望 %v", i, daily[i].Value, want)
		}
	}

	// 乱序输入同样按日期键升序并取各日最晚观测值。
	shuffled := []Point{points[4], points[2], points[0], points[6], points[3], points[1]}
	dailyShuffled := ResampleDaily(shuffled, hourKey)
	if len(dailyShuffled) != len(daily) {
		t.Fatalf("乱序重采样长度不一致：%d vs %d", len(dailyShuffled), len(daily))
	}
	for i := range daily {
		if !dailyShuffled[i].Time.Equal(daily[i].Time) || dailyShuffled[i].Value != daily[i].Value {
			t.Fatalf("乱序重采样第 %d 天不一致：got=%+v want=%+v", i, dailyShuffled[i], daily[i])
		}
	}

	rets := DailyReturnsFromInitial(1.0, daily)
	wantRets := []float64{0.05, 1.10/1.05 - 1, 1.045/1.10 - 1}
	if len(rets) != len(wantRets) {
		t.Fatalf("日收益率长度 = %d，期望 %d", len(rets), len(wantRets))
	}
	for i, want := range wantRets {
		if math.Abs(rets[i]-want) > 1e-12 {
			t.Fatalf("第 %d 日收益率 = %.12f，期望 %.12f", i, rets[i], want)
		}
	}

	// 非正初始权益或空序列返回 nil。
	if got := DailyReturnsFromInitial(0, daily); got != nil {
		t.Fatalf("initialEquity=0 应返回 nil：%v", got)
	}
	if got := DailyReturnsFromInitial(1, nil); got != nil {
		t.Fatalf("空点序列应返回 nil：%v", got)
	}

	// 同时间戳覆盖、零值 DailySampler（默认 UTC 日键）与中间遇到 <=0 权益时跳过下一日。
	var zeroSampler DailySampler
	tSame := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	zeroSampler.Add(tSame, 1.0)
	zeroSampler.Add(tSame, 1.2)
	zeroSampler.Add(tSame.Add(-time.Hour), 0.9) // 较早时间戳不覆盖
	zeroSampler.Add(tSame.Add(24*time.Hour), 0.0)
	zeroSampler.Add(tSame.Add(48*time.Hour), 0.0)
	if zeroSampler.Len() != 3 {
		t.Fatalf("零值采样器应覆盖 3 天：%d", zeroSampler.Len())
	}
	zp := zeroSampler.Points()
	if zp[0].Value != 1.2 {
		t.Fatalf("同时间戳应保留后喂入值、较早时间戳不覆盖：%v", zp[0].Value)
	}
	zRets := DailyReturnsFromInitial(1.0, zp)
	// 第 1 日 +20%，第 2 日 -100%（归零），第 3 日因前一日 <= 0 被跳过。
	if len(zRets) != 2 || math.Abs(zRets[0]-0.2) > 1e-12 || math.Abs(zRets[1]-(-1.0)) > 1e-12 {
		t.Fatalf("中途归零后下一日应跳过：%v", zRets)
	}
}

func TestBrainFitnessFormulaAndInvariance(t *testing.T) {
	// 场景 1：2x 总敞口（1x 多 + 1x 空），年化收益 12%，日单边换手 20%（高于 12.5% 下限）。
	// brainReturn = 0.12, brainTurnover = 0.20, fitness = 2.0 * sqrt(0.12 / 0.20)。
	f1 := BrainFitness(2.0, 0.12, 0.20, 2.0)
	if f1 == nil {
		t.Fatal("正常输入应返回 Fitness")
	}
	want1 := 2.0 * math.Sqrt(0.12/0.20)
	if math.Abs(*f1-want1) > 1e-12 {
		t.Fatalf("fitness = %.12f，期望 %.12f", *f1, want1)
	}

	// 杠杆同比例缩半（G=1.0, R=6%, TO=10%）：换算到 BRAIN 口径后完全不变。
	fHalf := BrainFitness(2.0, 0.06, 0.10, 1.0)
	if fHalf == nil || math.Abs(*fHalf-*f1) > 1e-12 {
		t.Fatalf("杠杆缩放不变性失效：f1=%v fHalf=%v", *f1, fHalf)
	}

	// 场景 2：低换手触发 12.5% 下限（G=2.0, TO=0.02 → brainTurnover=0.02 < 0.125）。
	fLowTO := BrainFitness(1.5, 0.10, 0.02, 2.0)
	wantLowTO := 1.5 * math.Sqrt(0.10/0.125)
	if fLowTO == nil || math.Abs(*fLowTO-wantLowTO) > 1e-12 {
		t.Fatalf("低换手下限计算不对：got=%v want=%.12f", fLowTO, wantLowTO)
	}

	// 场景 3：负夏普保留负号。
	fNeg := BrainFitness(-1.2, -0.15, 0.20, 2.0)
	wantNeg := -1.2 * math.Sqrt(0.15/0.20)
	if fNeg == nil || math.Abs(*fNeg-wantNeg) > 1e-12 {
		t.Fatalf("负夏普应保留负号：got=%v want=%.12f", fNeg, wantNeg)
	}

	// 场景 4：极低敞口（< 1%）、负换手或非有限输入省略。
	if got := BrainFitness(2.0, 0.10, 0.05, 0.005); got != nil {
		t.Fatalf("极低敞口应省略 Fitness：%v", *got)
	}
	if got := BrainFitness(2.0, 0.10, -0.01, 1.0); got != nil {
		t.Fatalf("负换手应省略 Fitness：%v", *got)
	}
	if got := BrainFitness(math.NaN(), 0.10, 0.05, 1.0); got != nil {
		t.Fatalf("NaN 输入应省略 Fitness：%v", *got)
	}
}
