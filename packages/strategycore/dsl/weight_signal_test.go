package dsl

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWeightSignalParseValidateAndCompile(t *testing.T) {
	t.Run("valid_long_short_and_allowed_options", func(t *testing.T) {
		raw := `
name: signal_alpha_ls
bar: 1h
market:
  select: swap
  prefer: swap
rules:
  - id: long_alpha
    type: rank
    side: long
    score: alpha
    select: { top: 0.5, buffer: 2, where: "score > 0", group: { by: sector, max: 5 } }
    weight: { total: 0.5, method: signal, cap: 0.1 }
    filter_after: vol > 100
    scale: { expr: "0.8", max: 1 }
    on_missing: { keep_bars: 3 }
    stop: { loss: 0.1, cooldown_bars: 2 }

  - id: short_alpha
    type: rank
    side: short
    score: alpha
    select: { bottom: 10000 }
    weight: { total: 0.5, method: signal, cap: 0.1 }
    holding: { bars: 4, offsets: [0, 2] }
portfolio:
  leverage: 1
`
		strategy, err := Parse([]byte(raw))
		require.NoError(t, err)
		require.Len(t, strategy.Rules, 2)
		require.Equal(t, WeightMethodSignal, strategy.Rules[0].Weight.Method)
		require.Equal(t, WeightMethodSignal, strategy.Rules[1].Weight.Method)
		require.Empty(t, strategy.Rules[0].Weight.Column)

		program, err := Compile(strategy, []string{"alpha", "sector", "vol", "close"})
		require.NoError(t, err)
		require.NotNil(t, program)
	})

	t.Run("valid_with_calendar_holding_and_range", func(t *testing.T) {
		raw := `
name: signal_cal
bar: 1d
rules:
  - id: r
    score: alpha
    select: { range: [1, 10] }
    weight: { total: 1, method: signal, cap: 0.2 }
    holding: { calendar: month, days: [1], at: first }
`
		strategy, err := Parse([]byte(raw))
		require.NoError(t, err)
		require.Equal(t, WeightMethodSignal, strategy.Rules[0].Weight.Method)
	})

	t.Run("validation_errors", func(t *testing.T) {
		cases := []struct {
			name    string
			raw     string
			wantErr string
		}{
			{
				name: "unknown_method_lists_signal",
				raw: `
name: bad
rules:
  - id: r
    score: alpha
    select: { top: 5 }
    weight: { total: 1, method: unknown }
`,
				wantErr: "equal、rank、column 或 signal",
			},
			{
				name: "column_forbidden_for_signal",
				raw: `
name: bad
rules:
  - id: r
    score: alpha
    select: { top: 5 }
    weight: { total: 1, method: signal, column: inv_vol }
`,
				wantErr: "只能在 weight.method 为 column 时使用",
			},
			{
				name: "forbidden_with_hold",
				raw: `
name: bad
rules:
  - id: r
    score: alpha
    select: { top: 5 }
    hold:
      entry: "alpha > 0"
      exit: "alpha < 0"
    weight: { total: 1, method: signal }
`,
				wantErr: "weight.method: signal 不能与 hold 同时使用",
			},
			{
				name: "forbidden_with_select_then",
				raw: `
name: bad
rules:
  - id: r
    score: alpha
    select:
      top: 10
      then: { score: beta, top: 5 }
    weight: { total: 1, method: signal }
`,
				wantErr: "weight.method: signal 不能与 select.then 同时使用",
			},
			{
				name: "forbidden_with_pair_rule",
				raw: `
name: bad
market: { select: swap, prefer: swap }
rules:
  - id: p
    type: pair
    pairs: [{ id: btc_eth, long: BTC, short: ETH }]
    score: long.close
    weight: { total: 1, method: signal }
`,
				wantErr: "配对规则，不支持 weight.method: signal",
			},
			{
				name: "forbidden_with_spot_swap_pair_rule",
				raw: `
name: bad
market: { select: both, prefer: swap }
rules:
  - id: p
    type: pair
    pairs: spot_swap
    score: short.close
    select: { top: 5 }
    weight: { total: 0.5, method: signal }
`,
				wantErr: "配对规则，不支持 weight.method: signal",
			},
			{
				name: "cap_times_slots_less_than_total",
				raw: `
name: bad
rules:
  - id: r
    score: alpha
    select: { top: 3 }
    weight: { total: 1, method: signal, cap: 0.3 }
`,
				wantErr: "预算永远分不完",
			},
			{
				name: "cap_exceeds_total",
				raw: `
name: bad
rules:
  - id: r
    score: alpha
    select: { top: 3 }
    weight: { total: 0.5, method: signal, cap: 0.6 }
`,
				wantErr: "weight.cap 不能超过 weight.total",
			},
			{
				name: "cap_non_positive",
				raw: `
name: bad
rules:
  - id: r
    score: alpha
    select: { top: 3 }
    weight: { total: 0.5, method: signal, cap: 0 }
`,
				wantErr: "weight.cap 必须大于 0",
			},
			{
				name: "range_cap_times_slots_less_than_total",
				raw: `
name: bad
rules:
  - id: r
    score: alpha
    select: { range: [1, 3] }
    weight: { total: 1, method: signal, cap: 0.3 }
`,
				wantErr: "预算永远分不完",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := Parse([]byte(tc.raw))
				require.ErrorContains(t, err, tc.wantErr)
			})
		}
	})
}
