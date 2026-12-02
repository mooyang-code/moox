package factorexpr

import "testing"

func TestRecursiveSpan(t *testing.T) {
	cases := []struct {
		alpha float64
		want  int
	}{
		{EMAAlpha(20), 208},
		{SMAAlpha(20, 1), 405},
		{EMAAlpha(5), 52},
		{EMAAlpha(1), 1},
		{1, 1},
	}
	for _, tc := range cases {
		if got := RecursiveSpan(tc.alpha); got != tc.want {
			t.Errorf("RecursiveSpan(%v) = %d, want %d", tc.alpha, got, tc.want)
		}
	}
}

func TestLookbackRules(t *testing.T) {
	cases := []struct {
		expression string
		want       int
	}{
		{`close`, 1},
		{`close * 2`, 1},
		{`delay(close, 3)`, 4},
		{`delta(delay(close, 2), 3)`, 6},
		{`pct_change(close)`, 2},
		{`pct_change(close, 5)`, 6},
		{`ts_mean(close, 20)`, 20},
		{`ts_mean(close, 20) - ts_mean(close, 5)`, 20},
		{`ts_corr(close, ts_mean(volume, 10), 5)`, 14},
		{`ts_quantile(close, 30, 0.5)`, 30},
		{`chip_profit(open, high, low, close, volume, 120)`, 120},
		{`chip_cost(open, high * 2, low, delay(close, 3), volume, 210, 0.5)`, 213},
		{`ema(close, 20)`, 208},
		{`ema(close, 50000, 50000)`, 50000},
		{`ema(close, 20, 0)`, 208},
		{`ema(close, 20, 50000)`, 50000},
		{`ema(ts_mean(close, 20), 1000, 300)`, 319},
		{`sma(close, 20, 1)`, 405},
		{`ema(ts_mean(close, 20), 20)`, 227},
		{`cs_rank(ts_mean(close, 20))`, 20},
		{`ts_mean(cs_rank(pct_change(close)), 10)`, 11},
		{`where(close > delay(close, 1), ts_max(high, 5), 0)`, 5},
		{`ts_count(close > open, 10)`, 10},
	}
	for _, tc := range cases {
		factor, err := Compile(outputSpec(tc.expression))
		if err != nil {
			t.Fatalf("%s: %v", tc.expression, err)
		}
		if factor.Lookback != tc.want {
			t.Errorf("%s: lookback = %d, want %d", tc.expression, factor.Lookback, tc.want)
		}
	}
}

func TestFactorLookbackIsMaxOverOutputs(t *testing.T) {
	factor := mustCompile(t, "outputs:\n  short: ts_mean(close, 5)\n  long: ts_rank(ts_mean(close, 10), 10)\n")
	if factor.Lookback != 19 {
		t.Fatalf("lookback = %d, want 19", factor.Lookback)
	}
	if factor.Outputs[0].Root.Lookback != 5 || factor.Outputs[1].Root.Lookback != 19 {
		t.Fatalf("per-output lookback = %d, %d", factor.Outputs[0].Root.Lookback, factor.Outputs[1].Root.Lookback)
	}
}

func TestLookbackWithFixedParams(t *testing.T) {
	const ema = "params:\n  span: {type: int, min: 2, max: 4825, default: 20}\n  warmup: {type: int, min: 0, max: 50000, default: 0}\noutput: ema(close, span, warmup)\n"
	const rsi = "params: {window: {type: int, min: 2, max: 120, default: 14}}\nlet:\n  d: delta(close, 1)\n  gain: where(d > 0, d, 0)\noutput: 100 * sma(gain, window, 1) / sma(abs(d), window, 1)\n"
	cases := []struct {
		name   string
		spec   string
		values map[string]float64
		want   int
	}{
		{"ema 默认参数", ema, map[string]float64{"span": 20, "warmup": 0}, 208},
		{"ema 显式预热", ema, map[string]float64{"span": 20, "warmup": 50000}, 50000},
		{"缺省参数取默认值", ema, nil, 208},
		{"rsi 共享 let 节点", rsi, map[string]float64{"window": 14}, 281},
		{"没有参数的因子", "output: ts_mean(close, 20)\n", nil, 20},
	}
	for _, tc := range cases {
		f, err := Compile(tc.spec)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := f.LookbackWith(tc.values); got != tc.want {
			t.Errorf("%s: LookbackWith = %d, want %d", tc.name, got, tc.want)
		}
		if got := f.LookbackWith(tc.values); got > f.Lookback {
			t.Errorf("%s: LookbackWith = %d 超过最坏情况 %d", tc.name, got, f.Lookback)
		}
	}
}
