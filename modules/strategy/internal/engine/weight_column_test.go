package engine

import (
	"fmt"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
	"github.com/stretchr/testify/require"
)

func compileColumnProgram(t *testing.T, raw string, cols []string) *dsl.Program {
	t.Helper()
	strategy, err := dsl.Parse([]byte(raw))
	require.NoError(t, err)
	if strategy.Market.IsZero() {
		strategy.Market = dsl.SingleMarket(dsl.MarketSwap)
	}
	program, err := dsl.Compile(strategy, cols)
	require.NoError(t, err)
	return program
}

func makeSwapFrame(program *dsl.Program, barIndex int64, rows map[string]map[string]float64) Frame {
	frameRows := make(map[string]Row, len(rows))
	for id, vals := range rows {
		frameRows[id] = Row{Values: vals}
	}
	f := frameOf(program, frameRows)
	f.BarEnd = time.Date(2026, 10, 1, int(barIndex), 0, 0, 0, time.UTC)
	f.BarIndex = barIndex
	return f
}

func targetWeightsMap(decision Decision) map[string]string {
	out := make(map[string]string, len(decision.Targets))
	for _, target := range decision.Targets {
		out[target.InstrumentID] = target.Weight.String()
	}
	return out
}

// 普通 rank 按列配权：精确比例、cap 封顶重分配、空头符号、非正值剔除与全部非正留现金。
func TestWeightColumnRankBasicCapNonPositiveAndFilterAfter(t *testing.T) {
	raw := `
name: col_rank
rules:
  - id: r
    score: mom
    select: { top: 4 }
    weight: { total: 1, method: column, column: inv_vol, cap: 0.45 }
    filter_after: allow > 0
`
	program := compileColumnProgram(t, raw, []string{"mom", "inv_vol", "allow"})

	// A=100(封顶 0.45), B=30, C=10 -> 剩余 0.55 按 30:10 分得 B=0.4125, C=0.1375; D=0 被剔除(weight_non_positive)。
	frame := makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"mom": 4, "inv_vol": 100, "allow": 1},
		"B": {"mom": 3, "inv_vol": 30, "allow": 1},
		"C": {"mom": 2, "inv_vol": 10, "allow": 1},
		"D": {"mom": 1, "inv_vol": 0, "allow": 1},
	})
	dec, err := evalFrame(program, frame, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, dec.Status)
	require.Equal(t, map[string]string{"A": "0.45", "B": "0.4125", "C": "0.1375"}, targetWeightsMap(dec))
	itemD := findItem(t, dec, "r", "D")
	require.Equal(t, StageDropped, itemD.Stage)
	require.Equal(t, reasonWeightNonPositive, itemD.Reason)

	// filter_after 在配权之后执行：B 被 filter_after 剔除，其 0.4125 份额留现金不重分给 A、C。
	frame2 := makeSwapFrame(program, 2, map[string]map[string]float64{
		"A": {"mom": 4, "inv_vol": 100, "allow": 1},
		"B": {"mom": 3, "inv_vol": 30, "allow": 0},
		"C": {"mom": 2, "inv_vol": 10, "allow": 1},
		"D": {"mom": 1, "inv_vol": -2, "allow": 1},
	})
	dec2, err := evalFrame(program, frame2, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.45", "C": "0.1375"}, targetWeightsMap(dec2))
	require.Equal(t, "filter_after", findItem(t, dec2, "r", "B").Reason)
	require.Equal(t, reasonWeightNonPositive, findItem(t, dec2, "r", "D").Reason)

	// 剔除非正值后仅剩 2 个正值标的：0.45 * 2 = 0.9 < 1.0，产出 cap 不足摘要说明，剩余 0.1 留现金。
	frameShort := makeSwapFrame(program, 3, map[string]map[string]float64{
		"A": {"mom": 4, "inv_vol": 10, "allow": 1},
		"B": {"mom": 3, "inv_vol": 1, "allow": 1},
		"C": {"mom": 2, "inv_vol": 0, "allow": 1},
		"D": {"mom": 1, "inv_vol": -1, "allow": 1},
	})
	decShort, err := evalFrame(program, frameShort, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.45", "B": "0.45"}, targetWeightsMap(decShort))
	require.NotEmpty(t, decShort.Summary.Notes)
	require.Contains(t, decShort.Summary.Notes[0], "仅有 2 个正值标的")

	// 全部非正：预算留现金、不整期跳过，产出说明。
	frameAllNeg := makeSwapFrame(program, 4, map[string]map[string]float64{
		"A": {"mom": 4, "inv_vol": 0, "allow": 1},
		"B": {"mom": 3, "inv_vol": -3, "allow": 1},
		"C": {"mom": 2, "inv_vol": math.NaN(), "allow": 1},
		"D": {"mom": 1, "inv_vol": math.Inf(1), "allow": 1},
	})
	decAllNeg, err := evalFrame(program, frameAllNeg, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, decAllNeg.Status)
	require.Empty(t, decAllNeg.Targets)
	require.NotEmpty(t, decAllNeg.Summary.Notes)
	require.Contains(t, decAllNeg.Summary.Notes[0], "不大于 0")
}

// 极小比例截断为 0（4 位输出精度）：单规则明细诚实记为 weight_truncated_zero，
// 多规则叠加后超过 0.0001 时组合目标仍保留（不提前删除内部微小权重）。
func TestWeightColumnTruncatedZeroExplainAndMultiRuleSum(t *testing.T) {
	raw := `
name: tiny_sum
rules:
  - id: r1
    score: mom
    select: { top: 2 }
    weight: { total: 0.5, method: column, column: w }
  - id: r2
    score: mom
    select: { top: 2 }
    weight: { total: 0.5, method: column, column: w }
`
	program := compileColumnProgram(t, raw, []string{"mom", "w"})
	// 每条规则里 B 的精确权重 = 0.5 * 1 / 8334 ≈ 0.000059995（单规则 4 位截断为 0），
	// 但两条规则相加 ≈ 0.00011999 -> 组合输出 0.0001！
	frame := makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"mom": 2, "w": 8333},
		"B": {"mom": 1, "w": 1},
	})
	dec, err := evalFrame(program, frame, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, dec.Status)
	for _, ruleID := range []string{"r1", "r2"} {
		itemB := findItem(t, dec, ruleID, "B")
		require.Equal(t, StageDropped, itemB.Stage)
		require.Equal(t, reasonWeightTruncatedZero, itemB.Reason)
	}
	require.Equal(t, "0.0001", targetWeightsMap(dec)["B"], "多规则叠加后应达到 0.0001 并保留在组合目标中")
}

// 极端动态跨度（1e-300～1e300，200 个标的带 cap）：防位数膨胀算法耗时极低且与数学约束一致。
func TestAllocateColumnRatExtremeDynamicRange(t *testing.T) {
	const n = 200
	ordered := make([]string, n)
	values := make(map[string]float64, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("S%03d", i)
		ordered[i] = id
		exp := -300.0 + 600.0*float64(i)/float64(n-1)
		values[id] = math.Pow(10, exp)
	}
	start := time.Now()
	totalRat := big.NewRat(1, 1)
	capRat := big.NewRat(1, 100) // 0.01，恰好最多 100 个封顶
	weights, nonPos, posCnt := allocateColumnRat(ordered, totalRat, capRat, values, nil)
	elapsed := time.Since(start)
	require.Less(t, elapsed, 10*time.Second, "极端跨度封顶不应因分母膨胀卡慢")
	require.Empty(t, nonPos)
	require.Equal(t, n, posCnt)
	sum := quant.Zero()
	capDec := quant.Must("0.01")
	for _, id := range ordered {
		w := weights[id]
		require.True(t, w.Cmp(capDec) <= 0, "%s 超过 cap: %s", id, w.String())
		sum = sum.Add(w)
	}
	require.True(t, sum.Cmp(quant.One()) <= 0, "总和不得超过 total")
	require.True(t, sum.Cmp(quant.Must("0.9999")) >= 0, "总和应接近 1: %s", sum.String())
}

// holding 分批换仓：建仓 bar 按列固化 BaseWeights，非正值不入批次，非建仓 bar 沿用基准份额。
func TestWeightColumnHoldingBatches(t *testing.T) {
	raw := `
name: col_holding
rules:
  - id: h
    score: mom
    select: { top: 3 }
    weight: { total: 0.9, method: column, column: inv_vol }
    holding: { bars: 3, offsets: [0, 1, 2] }
`
	program := compileColumnProgram(t, raw, []string{"mom", "inv_vol"})

	// 第 0 根：同时建立全部 3 个批次，A=3, B=1, C=0 -> 基准份额 A=0.75, B=0.25，C 不写入 BaseWeights。
	f0 := makeSwapFrame(program, 0, map[string]map[string]float64{
		"A": {"mom": 3, "inv_vol": 3},
		"B": {"mom": 2, "inv_vol": 1},
		"C": {"mom": 1, "inv_vol": 0},
	})
	d0, err := evalFrame(program, f0, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.675", "B": "0.225"}, targetWeightsMap(d0))
	require.Equal(t, reasonWeightNonPositive, findItem(t, d0, "h", "C").Reason)
	require.Len(t, d0.State.Rules["h"].Batches, 3)
	require.NotContains(t, d0.State.Rules["h"].Batches[0].BaseWeights, "C")

	// 第 1 根：只重建 offset=1 批次（此时 A=1, B=1, C=2 -> 0.25, 0.25, 0.5）；
	// 其余 2 个批次沿用 A=0.75, B=0.25，合计：
	// A = 0.3*(0.75+0.75+0.25) = 0.525, B = 0.3*(0.25+0.25+0.25) = 0.225, C = 0.3*0.5 = 0.15。
	f1 := makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"mom": 1, "inv_vol": 1},
		"B": {"mom": 2, "inv_vol": 1},
		"C": {"mom": 3, "inv_vol": 2},
	})
	d1, err := evalFrame(program, f1, d0.State)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.525", "B": "0.225", "C": "0.15"}, targetWeightsMap(d1))
}

// hold 规则全边界：
//  1. 新入场候选权重列 <= 0 时跳过不占名额，下一名候选顺延补位；
//  2. 冻结标的（有行缺权重列 via on_missing，及无行）从 prior.WeightValues 取值，且旧 <= 0 不泄漏更早正值；
//  3. 冻结标的本根与历史均缺值时，用本期非冻结正值的 *big.Rat 精确均值占位（含 1e308 防 float64 溢出）；
//  4. hold + calendar 建仓根全非正写入 "0"（不置 nil），非建仓根不重算且明细报 weight_non_positive。
func TestWeightColumnHoldEntryFrozenAndCalendar(t *testing.T) {
	t.Run("new_entry_skips_non_positive_and_frozen_uses_prior_without_leakage", func(t *testing.T) {
		raw := `
name: hold_col
rules:
  - id: h
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: column, column: inv_vol }
    hold: { max_bars: 10 }
    on_missing: { keep_bars: 3 }
portfolio:
  max_missing: 1
`
		program := compileColumnProgram(t, raw, []string{"mom", "inv_vol"})

		// Bar 0: A 排名第 1 但 inv_vol=0 -> 拒绝入场不占名额；B(3) 和 C(1) 入场，分得 0.75 和 0.25。
		f0 := makeSwapFrame(program, 0, map[string]map[string]float64{
			"A": {"mom": 10, "inv_vol": 0},
			"B": {"mom": 9, "inv_vol": 3},
			"C": {"mom": 8, "inv_vol": 1},
		})
		d0, err := evalFrame(program, f0, State{})
		require.NoError(t, err)
		require.Equal(t, map[string]string{"B": "0.75", "C": "0.25"}, targetWeightsMap(d0))
		require.Equal(t, reasonWeightNonPositive, findItem(t, d0, "h", "A").Reason)
		require.Equal(t, map[string]float64{"B": 3, "C": 1}, d0.State.Rules["h"].Hold.WeightValues)

		// Bar 1: B 有行但缺 inv_vol（触发 on_missing 冻结！），应沿用 prior.WeightValues[B]=3 参与归一化，
		// 因此 C 只拿 1/(3+1)=0.25，而不会被瓜分到 1.0；B 保持上期目标 0.75。
		f1 := makeSwapFrame(program, 1, map[string]map[string]float64{
			"A": {"mom": 10, "inv_vol": 1},
			"B": {"mom": 9}, // 仅缺 inv_vol
			"C": {"mom": 8, "inv_vol": 1},
		})
		d1, err := evalFrame(program, f1, d0.State)
		require.NoError(t, err)
		require.Equal(t, StatusOK, d1.Status)
		require.Equal(t, map[string]string{"B": "0.75", "C": "0.25"}, targetWeightsMap(d1))

		// Bar 2: B 恢复有值但 inv_vol=-1（非正）-> 留在 Held，明细报 weight_non_positive，权重归 C=1.0；
		// 同时 WeightValues[B] 必须更新为 -1，防止 Bar 3 再次冻结时泄漏 Bar 0 的旧正值 3！
		f2 := makeSwapFrame(program, 2, map[string]map[string]float64{
			"A": {"mom": 10, "inv_vol": 1},
			"B": {"mom": 9, "inv_vol": -1},
			"C": {"mom": 8, "inv_vol": 1},
		})
		d2, err := evalFrame(program, f2, d1.State)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"C": "1"}, targetWeightsMap(d2))
		require.Equal(t, reasonWeightNonPositive, findItem(t, d2, "h", "B").Reason)
		require.Equal(t, -1.0, d2.State.Rules["h"].Hold.WeightValues["B"])

		// Bar 3: B 再次冻结（无行，仅因为 C 仍持有；给 d2.State.Targets 加一点模拟 B 因另一条规则持仓）
		d2StateWithB := d2.State
		d2StateWithB.Targets["B|swap"] = "0.2"
		f3 := makeSwapFrame(program, 3, map[string]map[string]float64{
			"A": {"mom": 10, "inv_vol": 1},
			"C": {"mom": 8, "inv_vol": 1},
		})
		f3.Universe = []string{"A", "B", "C"}
		f3.Expected["h"] = []string{"A", "B", "C"} // B 无行 -> on_missing 冻结
		d3, err := evalFrame(program, f3, d2StateWithB)
		require.NoError(t, err)
		// B 从 prior.WeightValues 读到 -1（非正，不占分母），C 拿到 1.0（再因 portfolio leverage=1 与保持 0.2 缩成 0.8）。
		require.Equal(t, "0.8", targetWeightsMap(d3)["C"])
	})

	t.Run("frozen_missing_both_uses_big_rat_mean_without_float64_overflow", func(t *testing.T) {
		raw := `
name: hold_big_mean
rules:
  - id: h
    score: mom
    select: { top: 3 }
    weight: { total: 1, method: column, column: inv_vol }
    hold: { max_bars: 10 }
    on_missing: { keep_bars: 3 }
portfolio:
  max_missing: 1
`
		program := compileColumnProgram(t, raw, []string{"mom", "inv_vol"})
		// 构造前序状态：持有 A、B、C，但 WeightValues 为空（模拟历史状态缺值），且 B、C 的列值为 1e308（float64 直接相加会溢出成 +Inf）。
		prev := State{
			Targets: map[string]string{"A|swap": "0.3333", "B|swap": "0.3333", "C|swap": "0.3333"},
			Rules: map[string]RuleState{
				"h": {Held: []string{"A", "B", "C"}, Hold: &HoldState{Entered: map[string]int64{"A": 0, "B": 0, "C": 0}}},
			},
		}
		f := makeSwapFrame(program, 1, map[string]map[string]float64{
			"A": {"mom": 3}, // 缺 inv_vol，触发 on_missing 冻结且 prior.WeightValues 无记录
			"B": {"mom": 2, "inv_vol": 1e308},
			"C": {"mom": 1, "inv_vol": 1e308},
		})
		dec, err := evalFrame(program, f, prev)
		require.NoError(t, err)
		require.Equal(t, StatusOK, dec.Status)
		// A 占位为 mean(1e308, 1e308) = 1e308，三者等权各 1/3 -> B、C 各得 0.3333，A 保持 0.3333。
		require.Equal(t, map[string]string{"A": "0.3333", "B": "0.3333", "C": "0.3333"}, targetWeightsMap(dec))
		require.Contains(t, dec.Summary.Notes[0], "均值占位参与归一化")
	})

	t.Run("hold_calendar_all_non_positive_writes_zero_and_does_not_recompute", func(t *testing.T) {
		raw := `
name: hold_cal
rules:
  - id: h
    score: mom
    select: { top: 2 }
    weight: { total: 1, method: column, column: inv_vol }
    hold: { max_bars: 10 }
    holding: { calendar: week, days: [1] }
portfolio:
  max_missing: 1
`
		program := compileColumnProgram(t, raw, []string{"mom", "inv_vol"})
		// Bar 0 (建仓根)：B、C 入场后，Bar 1 (建仓根) B、C 的 inv_vol 全变 <= 0 -> Weights 写 {"B":"0","C":"0"} 非 nil。
		f0 := makeSwapFrame(program, 0, map[string]map[string]float64{
			"B": {"mom": 2, "inv_vol": 2},
			"C": {"mom": 1, "inv_vol": 2},
		})
		f0.Holdings = map[string]HoldingClock{"h": {Scheduled: map[int]int64{1: 0}}}
		d0, err := evalFrame(program, f0, State{})
		require.NoError(t, err)
		require.Equal(t, map[string]string{"B": "0.5", "C": "0.5"}, targetWeightsMap(d0))

		// Bar 1 (建仓根，scheduled=1)：B、C 仍满足持有条件但 inv_vol 全 <= 0。
		f1 := makeSwapFrame(program, 1, map[string]map[string]float64{
			"B": {"mom": 2, "inv_vol": 0},
			"C": {"mom": 1, "inv_vol": -1},
		})
		f1.Holdings = map[string]HoldingClock{"h": {Scheduled: map[int]int64{1: 1}}}
		d1, err := evalFrame(program, f1, d0.State)
		require.NoError(t, err)
		require.Empty(t, d1.Targets)
		require.Equal(t, map[string]string{"B": "0", "C": "0"}, d1.State.Rules["h"].Hold.Weights, "全非正必须显式写 0，不能置 nil")
		require.Equal(t, reasonWeightNonPositive, findItem(t, d1, "h", "B").Reason)

		// Bar 2 (非建仓根，scheduled 仍是 1)：即便 inv_vol 恢复为正，也不得重新配权！且非冻结 0 份额标的给出明细原因。
		f2 := makeSwapFrame(program, 2, map[string]map[string]float64{
			"B": {"mom": 2, "inv_vol": 5},
			"C": {"mom": 1, "inv_vol": 5},
		})
		f2.Holdings = map[string]HoldingClock{"h": {Scheduled: map[int]int64{1: 1}}}
		d2, err := evalFrame(program, f2, d1.State)
		require.NoError(t, err)
		require.Empty(t, d2.Targets, "非建仓根必须沿用 0 份额，不得重算")
		require.Equal(t, StageDropped, findItem(t, d2, "h", "B").Stage)
		require.Equal(t, reasonWeightNonPositive, findItem(t, d2, "h", "B").Reason)
	})
}

// pair 配对规则按 let 列配权并拆腿。
func TestWeightColumnPairRule(t *testing.T) {
	raw := `
name: pair_inv_vol
market: { select: both, prefer: swap }
rules:
  - id: carry
    type: pair
    pairs: spot_swap
    let:
      inv_vol: 1 / long.vol
    score: short.funding
    select: { top: 2 }
    weight: { total: 0.8, method: column, column: inv_vol }
`
	strategy, err := dsl.Parse([]byte(raw))
	require.NoError(t, err)
	program, err := dsl.Compile(strategy, []string{"long.close", "short.close", "long.vol", "short.funding"})
	require.NoError(t, err)

	frame := Frame{
		BarEnd:   time.Date(2026, 10, 1, 1, 0, 0, 0, time.UTC),
		BarIndex: 1,
		Universe: []string{"BTC", "ETH"},
		Expected: map[string][]string{"carry": {"BTC", "ETH"}},
		Markets: map[string]MarketInput{
			dsl.MarketSpot: {
				Listed: map[string]struct{}{"BTC": {}, "ETH": {}},
				Rows: map[string]Row{
					"BTC": {Values: map[string]float64{"close": 100, "vol": 0.25}}, // inv_vol = 4
					"ETH": {Values: map[string]float64{"close": 10, "vol": 1.0}},   // inv_vol = 1
				},
			},
			dsl.MarketSwap: {
				Listed: map[string]struct{}{"BTC": {}, "ETH": {}},
				Rows: map[string]Row{
					"BTC": {Values: map[string]float64{"close": 100, "funding": 0.0005}},
					"ETH": {Values: map[string]float64{"close": 10, "funding": 0.0004}},
				},
			},
		},
	}
	dec, err := evalFrame(program, frame, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, dec.Status)
	// BTC 总权重 0.8 * 4/5 = 0.64 -> spot +0.32, swap -0.32;
	// ETH 总权重 0.8 * 1/5 = 0.16 -> spot +0.08, swap -0.08。
	got := map[string]string{}
	for _, tgt := range dec.Targets {
		got[TargetKey(tgt.InstrumentID, tgt.Market)] = tgt.Weight.String()
	}
	require.Equal(t, map[string]string{
		"BTC|spot": "0.32",
		"BTC|swap": "-0.32",
		"ETH|spot": "0.08",
		"ETH|swap": "-0.08",
	}, got)
}

// P1-1 回归：展示权重截断为 0 的标的必须仍记入 Held（记录止损入场价、保留缓冲资格），
// 否则经 scale 放大产生真实持仓后止损会静默失效（equal 与 column 均须覆盖）。
func TestTruncatedZeroWeightStillTrackedInHeldForScaleAndStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		rows map[string]map[string]float64
	}{
		{
			name: "equal_tiny_weight_scale_stop",
			raw: `
name: tiny_equal_scale_stop
market: { select: swap }
rules:
  - id: r
    type: rank
    score: mom
    select: { top: 2 }
    weight: { total: 0.0001, method: equal }
    scale: { expr: "10", max: 10 }
    stop: { loss: 0.1 }
`,
			rows: map[string]map[string]float64{
				"A": {"mom": 2, "close": 100},
				"B": {"mom": 1, "close": 100},
			},
		},
		{
			name: "column_extreme_span_scale_stop",
			raw: `
name: tiny_col_scale_stop
market: { select: swap }
rules:
  - id: r
    type: rank
    score: mom
    select: { top: 2 }
    weight: { total: 0.5, method: column, column: inv_vol }
    scale: { expr: "10", max: 10 }
    stop: { loss: 0.1 }
`,
			rows: map[string]map[string]float64{
				"A": {"mom": 2, "close": 100, "inv_vol": 9999},
				"B": {"mom": 1, "close": 100, "inv_vol": 1},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			strategy, err := dsl.Parse([]byte(tc.raw))
			require.NoError(t, err)
			program, err := dsl.Compile(strategy, []string{"close", "mom", "inv_vol"})
			require.NoError(t, err)

			// Bar 0：B 缩放前展示权重截断为 0（0.00005），经 scale=10 放大后为 0.0005，必须写进 Held 与 Entries。
			d0, err := evalFrame(program, makeSwapFrame(program, 0, tc.rows), State{})
			require.NoError(t, err)
			require.Contains(t, d0.State.Rules["r"].Held, "B")
			require.Contains(t, d0.State.Rules["r"].Entries, "B")
			require.Equal(t, StageWeighted, findItem(t, d0, "r", "B").Stage)
			require.Equal(t, "0.0005", findItem(t, d0, "r", "B").Weight)

			// Bar 1：B 暴跌 50%，必须触发固定止损（stop_loss）并移出目标。
			rows1 := map[string]map[string]float64{}
			for k, v := range tc.rows {
				cp := map[string]float64{}
				for ck, cv := range v {
					cp[ck] = cv
				}
				rows1[k] = cp
			}
			rows1["B"]["close"] = 50
			d1, err := evalFrame(program, makeSwapFrame(program, 1, rows1), d0.State)
			require.NoError(t, err)
			itemB := findItem(t, d1, "r", "B")
			require.Equal(t, StageStopped, itemB.Stage)
			require.Equal(t, reasonStopLoss, itemB.Reason)
			for _, tgt := range d1.Targets {
				require.NotEqual(t, "B", tgt.InstrumentID, "止损后不得再出现在目标中")
			}
		})
	}
}

// P2-1 回归：scale 放大将截断为 0 的标的恢复成 StageWeighted 时，还原其原始入选原因
// （hold 新入场为 hold_entered、续持为 hold_kept；holding 延续批次为 holding / holding:<淘汰原因>）。
func TestScalePromotionRestoresOriginalReason(t *testing.T) {
	t.Run("hold_fresh_and_kept", func(t *testing.T) {
		raw := `
name: hold_scale_reason
market: { select: swap }
rules:
  - id: h
    type: rank
    score: mom
    select: { top: 2 }
    hold: {}
    weight: { total: 0.5, method: column, column: inv_vol }
    scale: { expr: "10", max: 10 }
`
		strategy, err := dsl.Parse([]byte(raw))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "mom", "inv_vol"})
		require.NoError(t, err)

		rows := map[string]map[string]float64{
			"A": {"mom": 2, "inv_vol": 9999},
			"B": {"mom": 1, "inv_vol": 1},
		}
		// Bar 0：B 新入场且经 scale=10 恢复为 weighted，原因必须是 hold_entered。
		d0, err := evalFrame(program, makeSwapFrame(program, 0, rows), State{})
		require.NoError(t, err)
		b0 := findItem(t, d0, "h", "B")
		require.Equal(t, StageWeighted, b0.Stage)
		require.Equal(t, reasonHoldEntered, b0.Reason)

		// Bar 1：B 延续持有且经 scale=10 恢复为 weighted，原因必须是 hold_kept。
		d1, err := evalFrame(program, makeSwapFrame(program, 1, rows), d0.State)
		require.NoError(t, err)
		b1 := findItem(t, d1, "h", "B")
		require.Equal(t, StageWeighted, b1.Stage)
		require.Equal(t, reasonHoldKept, b1.Reason)
	})

	t.Run("holding_carried_batch_reason", func(t *testing.T) {
		raw := `
name: holding_scale_reason
market: { select: swap }
rules:
  - id: r
    type: rank
    filter: "ok > 0"
    score: mom
    select: { top: 2 }
    holding: { bars: 2, offsets: [0] }
    weight: { total: 0.5, method: column, column: inv_vol }
    scale: { expr: "10", max: 10 }
`
		strategy, err := dsl.Parse([]byte(raw))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "mom", "ok", "inv_vol"})
		require.NoError(t, err)

		// Bar 0（重建）：B 入选，经 scale=10 放大后为 weighted，新选入无额外原因。
		d0, err := evalFrame(program, makeSwapFrame(program, 0, map[string]map[string]float64{
			"A": {"ok": 1, "mom": 2, "inv_vol": 9999},
			"B": {"ok": 1, "mom": 1, "inv_vol": 1},
		}), State{})
		require.NoError(t, err)
		b0 := findItem(t, d0, "r", "B")
		require.Equal(t, StageWeighted, b0.Stage)
		require.Equal(t, "", b0.Reason)

		// Bar 1（非重建，且 B 本期未过 filter）：B 通过延续批次持有并经 scale=10 放大后恢复为 weighted，原因保留 holding:filter。
		d1, err := evalFrame(program, makeSwapFrame(program, 1, map[string]map[string]float64{
			"A": {"ok": 1, "mom": 2, "inv_vol": 9999},
			"B": {"ok": 0, "mom": 1, "inv_vol": 1},
		}), d0.State)
		require.NoError(t, err)
		b1 := findItem(t, d1, "r", "B")
		require.Equal(t, StageWeighted, b1.Stage)
		require.Equal(t, "holding:filter", b1.Reason)
	})
}

// P2-2 回归：hold + calendar 建仓根出现 18 位精度截断为 0 的正值标的时，
// 建仓根与后续非建仓根均持续报告 weight_truncated_zero，不会误报为 weight_non_positive。
func TestHoldCalendarPreservesTruncatedZeroReasonOnNonEntryBar(t *testing.T) {
	raw := `
name: hold_cal_trunc_reason
market: { select: swap }
rules:
  - id: h
    type: rank
    score: mom
    select: { top: 2 }
    holding: { calendar: week, days: [1] }
    hold: {}
    weight: { total: 1, method: column, column: inv_vol }
`
	strategy, err := dsl.Parse([]byte(raw))
	require.NoError(t, err)
	program, err := dsl.Compile(strategy, []string{"close", "mom", "inv_vol"})
	require.NoError(t, err)

	rows := map[string]map[string]float64{
		"A": {"mom": 2, "inv_vol": 1e12},
		"B": {"mom": 1, "inv_vol": 1e-12},
	}
	f0 := makeSwapFrame(program, 0, rows)
	f0.Holdings = map[string]HoldingClock{"h": {Scheduled: map[int]int64{1: 0}}}
	d0, err := evalFrame(program, f0, State{})
	require.NoError(t, err)
	require.Equal(t, StageDropped, findItem(t, d0, "h", "B").Stage)
	require.Equal(t, reasonWeightTruncatedZero, findItem(t, d0, "h", "B").Reason)
	require.Equal(t, "0", d0.State.Rules["h"].Hold.Weights["B"])
	require.True(t, d0.State.Rules["h"].Hold.TruncatedZero["B"])

	// Bar 1（非建仓根，scheduled 仍是 0）：B 沿用 "0" 份额，原因仍须是 weight_truncated_zero。
	f1 := makeSwapFrame(program, 1, rows)
	f1.Holdings = map[string]HoldingClock{"h": {Scheduled: map[int]int64{1: 0}}}
	d1, err := evalFrame(program, f1, d0.State)
	require.NoError(t, err)
	require.Equal(t, StageDropped, findItem(t, d1, "h", "B").Stage)
	require.Equal(t, reasonWeightTruncatedZero, findItem(t, d1, "h", "B").Reason)
}

// P2-A 回归：holding 规则部分批次止损且剩余批次展示权重先截断为 0、再被 scale 放大时，
// 明细正确恢复为 StageWeighted 并保留 ;stopped:N 后缀。
func TestScalePromotionPreservesPartialStopSuffix(t *testing.T) {
	raw := `
name: holding_partial_stop_scale
market: { select: swap }
rules:
  - id: r
    type: rank
    score: mom
    select: { top: 1 }
    holding: { bars: 2, offsets: [0, 1] }
    weight: { total: 0.0001, method: equal }
    scale: { expr: "10", max: 10 }
    stop: { loss: 0.1 }
`
	strategy, err := dsl.Parse([]byte(raw))
	require.NoError(t, err)
	program, err := dsl.Compile(strategy, []string{"close", "mom"})
	require.NoError(t, err)

	// Bar 0：建满两个批次（offset 0、1），A 的入场价均为 100。
	d0, err := evalFrame(program, makeSwapFrame(program, 0, map[string]map[string]float64{
		"A": {"mom": 2, "close": 100},
		"B": {"mom": 1, "close": 100},
	}), State{})
	require.NoError(t, err)
	// Bar 1：A 跌到 92（未触 10% 止损），offset=1 重建选 A（入场价 92），offset=0 沿用入场价 100。
	d1, err := evalFrame(program, makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"mom": 2, "close": 92},
		"B": {"mom": 1, "close": 100},
	}), d0.State)
	require.NoError(t, err)
	// Bar 2：A 跌到 89，offset=0（入场 100）止损，offset=1（入场 92）继续持有（原始权重 0.00005 截断为 0，经 scale=10 放大到 0.0005）。
	// 本期 offset=0 重建改选 B（A 在冷却中），所以 A 仅由延续批次 offset=1 持有并带 stopped:1 后缀。
	d2, err := evalFrame(program, makeSwapFrame(program, 2, map[string]map[string]float64{
		"A": {"mom": 2, "close": 89},
		"B": {"mom": 1, "close": 100},
	}), d1.State)
	require.NoError(t, err)
	itemA := findItem(t, d2, "r", "A")
	require.Equal(t, StageWeighted, itemA.Stage)
	require.Equal(t, "0.0005", itemA.Weight)
	require.Equal(t, "10", itemA.Scale)
	require.Equal(t, "holding;stopped:1", itemA.Reason)
}

// P2-B 回归：hold + calendar 份额非 0 但乘以 total 后在 18 位精度下截断为 0 时，建仓根与非建仓根均记为 weight_truncated_zero。
func TestHoldCalendarShareTimesTotalTruncatedZero(t *testing.T) {
	raw := `
name: hold_cal_prod_trunc
market: { select: swap }
rules:
  - id: h
    type: rank
    score: mom
    select: { top: 2 }
    holding: { calendar: week, days: [1] }
    hold: {}
    weight: { total: 0.5, method: column, column: inv_vol }
`
	strategy, err := dsl.Parse([]byte(raw))
	require.NoError(t, err)
	program, err := dsl.Compile(strategy, []string{"close", "mom", "inv_vol"})
	require.NoError(t, err)

	// B 份额约 1.5e-18 -> 18 位小数截断为 0.000000000000000001（非 0），乘 total=0.5 后截断为 0。
	rows := map[string]map[string]float64{
		"A": {"mom": 2, "inv_vol": 1e12},
		"B": {"mom": 1, "inv_vol": 1.5e-6},
	}
	f0 := makeSwapFrame(program, 0, rows)
	f0.Holdings = map[string]HoldingClock{"h": {Scheduled: map[int]int64{1: 0}}}
	d0, err := evalFrame(program, f0, State{})
	require.NoError(t, err)
	require.Equal(t, StageDropped, findItem(t, d0, "h", "B").Stage)
	require.Equal(t, reasonWeightTruncatedZero, findItem(t, d0, "h", "B").Reason)

	f1 := makeSwapFrame(program, 1, rows)
	f1.Holdings = map[string]HoldingClock{"h": {Scheduled: map[int]int64{1: 0}}}
	d1, err := evalFrame(program, f1, d0.State)
	require.NoError(t, err)
	require.Equal(t, StageDropped, findItem(t, d1, "h", "B").Stage)
	require.Equal(t, reasonWeightTruncatedZero, findItem(t, d1, "h", "B").Reason)
}
