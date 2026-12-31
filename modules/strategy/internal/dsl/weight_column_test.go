package dsl

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWeightColumnParseValidateAndCompile(t *testing.T) {
	t.Run("rank_main_column", func(t *testing.T) {
		raw := `
name: inv_vol_rank
rules:
  - id: long_alt
    score: mom
    select:
      top: 5
    weight:
      total: 0.8
      method: column
      column: inv_vol_30d
      cap: 0.25
`
		strategy, err := Parse([]byte(raw))
		require.NoError(t, err)
		require.Equal(t, WeightMethodColumn, strategy.Rules[0].Weight.Method)
		require.Equal(t, "inv_vol_30d", strategy.Rules[0].Weight.Column)
		require.Equal(t, []string{"inv_vol_30d"}, strategy.Rules[0].DirectColumns())

		refs, err := ReferencedColumns(strategy)
		require.NoError(t, err)
		require.Equal(t, []string{"inv_vol_30d", "mom"}, refs)

		program, err := Compile(strategy, []string{"mom", "inv_vol_30d"})
		require.NoError(t, err)
		require.Equal(t, []string{"inv_vol_30d", "mom"}, program.Columns)

		_, err = Compile(strategy, []string{"mom"})
		require.ErrorContains(t, err, "inv_vol_30d")
	})

	t.Run("rank_source_column", func(t *testing.T) {
		raw := `
name: inv_vol_source
bar: 1h
sources:
  daily: { bar: 1d }
rules:
  - id: long_alt
    score: mom
    select:
      top: 3
    weight:
      total: 1
      method: column
      column: daily.inv_vol
`
		strategy, err := Parse([]byte(raw))
		require.NoError(t, err)
		program, err := Compile(strategy, []string{"mom", "daily.inv_vol"})
		require.NoError(t, err)
		require.Equal(t, []string{"inv_vol"}, program.SourceColumns["daily"])
		require.Equal(t, []string{"mom"}, program.MainColumns())
	})

	t.Run("pair_let_leg_and_ratio", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			letYAML string
			col     string
			avail   []string
			wantErr string
		}{
			{
				name: "let_only_used_by_weight_column",
				letYAML: `
    let:
      inv_vol: 1 / long.vol
`,
				col:   "inv_vol",
				avail: []string{"long.close", "short.close", "long.vol"},
			},
			{
				name:  "leg_column",
				col:   "long.inv_vol",
				avail: []string{"long.close", "short.close", "long.inv_vol"},
			},
			{
				name:  "ratio",
				col:   "ratio",
				avail: []string{"long.close", "short.close"},
			},
			{
				name:    "missing_in_view",
				col:     "short.inv_vol",
				avail:   []string{"long.close", "short.close"},
				wantErr: "short.inv_vol",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := `
name: pair_col
market:
  select: both
  prefer: swap
rules:
  - id: carry
    type: pair
    pairs: spot_swap` + tc.letYAML + `
    score: short.close
    select:
      top: 3
    weight:
      total: 0.5
      method: column
      column: ` + tc.col + `
`
				strategy, err := Parse([]byte(raw))
				require.NoError(t, err)
				program, err := Compile(strategy, tc.avail)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, program)
			})
		}
	})

	t.Run("validation_errors", func(t *testing.T) {
		cases := []struct {
			name    string
			raw     string
			wantErr string
		}{
			{
				name: "missing_column_when_method_column",
				raw: `
name: bad
rules:
  - id: r
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: column }
`,
				wantErr: "必须设置 weight.column",
			},
			{
				name: "column_forbidden_for_equal",
				raw: `
name: bad
rules:
  - id: r
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: equal, column: inv_vol }
`,
				wantErr: "只能在 weight.method 为 column 时使用",
			},
			{
				name: "column_forbidden_for_rank",
				raw: `
name: bad
rules:
  - id: r
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: rank, column: inv_vol }
`,
				wantErr: "只能在 weight.method 为 column 时使用",
			},
			{
				name: "invalid_expression_as_column",
				raw: `
name: bad
rules:
  - id: r
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: column, column: "1 / vol" }
`,
				wantErr: "View 里的列名",
			},
			{
				name: "reserved_internal_column",
				raw: `
name: bad
rules:
  - id: r
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: column, column: __params }
`,
				wantErr: "View 里的列名",
			},
			{
				name: "undeclared_source",
				raw: `
name: bad
rules:
  - id: r
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: column, column: daily.inv_vol }
`,
				wantErr: "不是已在 sources 声明的来源",
			},
			{
				name: "pair_undefined_bare_column",
				raw: `
name: bad
market: { select: swap, prefer: swap }
rules:
  - id: p
    type: pair
    pairs: [{ id: btc_eth, long: BTC, short: ETH }]
    score: long.close
    weight: { total: 1, method: column, column: unknown_let }
`,
				wantErr: "没有定义",
			},
			{
				name: "pair_invalid_leg_prefix",
				raw: `
name: bad
market: { select: swap, prefer: swap }
rules:
  - id: p
    type: pair
    pairs: [{ id: btc_eth, long: BTC, short: ETH }]
    score: long.close
    weight: { total: 1, method: column, column: daily.inv_vol }
`,
				wantErr: "配对规则读列要写 long.列名 或 short.列名",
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
