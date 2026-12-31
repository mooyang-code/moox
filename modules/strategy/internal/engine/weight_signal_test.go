package engine

import (
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"strconv"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
	"github.com/stretchr/testify/require"
)

// TestWeightSignalMixedScoresLongShortAndNoAbs 验证多空方向化强度（绝不取绝对值）、非正信号前置剔除（signal_non_positive）与全非正留现金。
func TestWeightSignalMixedScoresLongShortAndNoAbs(t *testing.T) {
	raw := `
name: signal_ls
market: { select: swap, prefer: swap }
rules:
  - id: long_r
    side: long
    score: alpha
    select: { top: 4 }
    weight: { total: 0.5, method: signal }
  - id: short_r
    side: short
    score: alpha
    select: { bottom: 4 }
    weight: { total: 0.5, method: signal }
portfolio:
  leverage: 1
`
	program := compileColumnProgram(t, raw, []string{"alpha"})

	// 1. 正负混合：long 仅分配 A(+3), B(+1) -> +0.375, +0.125；C(0), D(-2) 记 signal_non_positive；
	// short 取 u = -alpha，仅分配 D(+2) -> -0.5；A(-3), B(-1), C(0) 记 signal_non_positive（绝不取绝对值给 A/B 做空）。
	f1 := makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"alpha": 3},
		"B": {"alpha": 1},
		"C": {"alpha": 0},
		"D": {"alpha": -2},
	})
	d1, err := evalFrame(program, f1, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, d1.Status)
	require.Equal(t, map[string]string{"A": "0.375", "B": "0.125", "D": "-0.5"}, targetWeightsMap(d1))
	require.Empty(t, d1.Summary.Notes)

	for _, id := range []string{"C", "D"} {
		item := findItem(t, d1, "long_r", id)
		require.Equal(t, StageDropped, item.Stage)
		require.Equal(t, reasonSignalNonPositive, item.Reason)
	}
	for _, id := range []string{"A", "B", "C"} {
		item := findItem(t, d1, "short_r", id)
		require.Equal(t, StageDropped, item.Stage)
		require.Equal(t, reasonSignalNonPositive, item.Reason)
	}

	// 2. 全部 <= 0（仅多头侧全非正）：多头预算全部留作现金（绝不退化为等权），空头正常配权，并产出净敞口偏离说明。
	f2 := makeSwapFrame(program, 2, map[string]map[string]float64{
		"A": {"alpha": 0},
		"B": {"alpha": -1},
		"C": {"alpha": -3},
		"D": {"alpha": -4},
	})
	d2, err := evalFrame(program, f2, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, d2.Status)
	// 空头总和 u = 1 + 3 + 4 = 8 -> B=-0.0625, C=-0.1875, D=-0.25；多头全部为 0
	require.Equal(t, map[string]string{"B": "-0.0625", "C": "-0.1875", "D": "-0.25"}, targetWeightsMap(d2))
	for _, id := range []string{"A", "B", "C", "D"} {
		item := findItem(t, d2, "long_r", id)
		require.Equal(t, StageDropped, item.Stage)
		require.Equal(t, reasonSignalNonPositive, item.Reason)
	}
	require.NotEmpty(t, d2.Summary.Notes)
	require.Contains(t, d2.Summary.Notes[0], "不大于 0")
	require.Contains(t, d2.Summary.Notes[0], "组合净敞口将偏离 0")

	// 3. 全部为 0：多空两侧均留作现金，targets 为空，绝不退化为等权。
	f3 := makeSwapFrame(program, 3, map[string]map[string]float64{
		"A": {"alpha": 0},
		"B": {"alpha": 0},
		"C": {"alpha": 0},
		"D": {"alpha": 0},
	})
	d3, err := evalFrame(program, f3, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, d3.Status)
	require.Empty(t, d3.Targets)
	require.Len(t, d3.Summary.Notes, 2)
}

// TestWeightSignalCapNeverDistributesToNonPositive 验证多轮 cap 封顶重分配仅在 C+ 内执行，零/负信号绝不分到任何超额权重，
// 以及正信号数不足导致预算分不完时的留现金与净敞口偏离披露。
func TestWeightSignalCapNeverDistributesToNonPositive(t *testing.T) {
	raw := `
name: signal_cap
rules:
  - id: r
    score: alpha
    select: { top: 5 }
    weight: { total: 1, method: signal, cap: 0.4 }
`
	program := compileColumnProgram(t, raw, []string{"alpha"})

	// 1. 多轮 cap 级联 + 零/负信号共存：
	// A=100, B=30, C=10 均 > 0，D=0, E=-5 被剔除。
	// Round 1: A 提案 100/140=0.714 > 0.4 -> A=0.4，剩 0.6；
	// Round 2: B 提案 0.6*30/40=0.45 > 0.4 -> B=0.4，剩 0.2；
	// Round 3: C 提案 0.2 <= 0.4 -> C=0.2。总和 1.0，D/E 恒为 0。
	f1 := makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"alpha": 100},
		"B": {"alpha": 30},
		"C": {"alpha": 10},
		"D": {"alpha": 0},
		"E": {"alpha": -5},
	})
	d1, err := evalFrame(program, f1, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.4", "B": "0.4", "C": "0.2"}, targetWeightsMap(d1))
	require.Empty(t, d1.Summary.Notes)
	require.Equal(t, reasonSignalNonPositive, findItem(t, d1, "r", "D").Reason)
	require.Equal(t, reasonSignalNonPositive, findItem(t, d1, "r", "E").Reason)

	// 2. 仅 2 个正信号（cap=0.4 × 2 = 0.8 < 1.0）：A=0.4, B=0.4，剩余 0.2 留现金；C(0), D(-1), E(-2) 仍为 0，绝不分到超额！
	f2 := makeSwapFrame(program, 2, map[string]map[string]float64{
		"A": {"alpha": 10},
		"B": {"alpha": 1},
		"C": {"alpha": 0},
		"D": {"alpha": -1},
		"E": {"alpha": -2},
	})
	d2, err := evalFrame(program, f2, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.4", "B": "0.4"}, targetWeightsMap(d2))
	require.NotEmpty(t, d2.Summary.Notes)
	require.Contains(t, d2.Summary.Notes[0], "仅有 2 个正信号标的")
	require.Contains(t, d2.Summary.Notes[0], "组合净敞口将偏离 0")

	// 3. 单正信号（cap 生效）：仅 A=0.4，余 0.6 留现金。
	f3 := makeSwapFrame(program, 3, map[string]map[string]float64{
		"A": {"alpha": 5},
		"B": {"alpha": 0},
		"C": {"alpha": -1},
		"D": {"alpha": -2},
		"E": {"alpha": -3},
	})
	d3, err := evalFrame(program, f3, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.4"}, targetWeightsMap(d3))
	require.NotEmpty(t, d3.Summary.Notes)
	require.Contains(t, d3.Summary.Notes[0], "仅有 1 个正信号标的")

	// 4. 边界 cap × 正信号数 恰好等于 total（cap=0.5 × 2 = 1.0）：预算刚好分完，不发留现金 note。
	exactRaw := `
name: signal_cap_exact
rules:
  - id: r
    score: alpha
    select: { top: 4 }
    weight: { total: 1, method: signal, cap: 0.5 }
`
	exactProg := compileColumnProgram(t, exactRaw, []string{"alpha"})
	dExact, err := evalFrame(exactProg, makeSwapFrame(exactProg, 1, map[string]map[string]float64{
		"A": {"alpha": 100},
		"B": {"alpha": 1},
		"C": {"alpha": 0},
		"D": {"alpha": -5},
	}), State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.5", "B": "0.5"}, targetWeightsMap(dExact))
	require.Empty(t, dExact.Summary.Notes)
	require.Equal(t, reasonSignalNonPositive, findItem(t, dExact, "r", "C").Reason)
	require.Equal(t, reasonSignalNonPositive, findItem(t, dExact, "r", "D").Reason)
}

// TestWeightSignalSingleInstrumentUncapped 验证单标的场景（无 cap 拿满 total，非正留现金）。
func TestWeightSignalSingleInstrumentUncapped(t *testing.T) {
	raw := `
name: single_sig
rules:
  - id: r
    score: alpha
    select: { top: 1 }
    weight: { total: 0.75, method: signal }
`
	program := compileColumnProgram(t, raw, []string{"alpha"})
	dPos, err := evalFrame(program, makeSwapFrame(program, 1, map[string]map[string]float64{"A": {"alpha": 0.0001}}), State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.75"}, targetWeightsMap(dPos))

	dNeg, err := evalFrame(program, makeSwapFrame(program, 2, map[string]map[string]float64{"A": {"alpha": -0.0001}}), State{})
	require.NoError(t, err)
	require.Empty(t, dNeg.Targets)
	require.Equal(t, reasonSignalNonPositive, findItem(t, dNeg, "r", "A").Reason)
}

// TestWeightSignalParityWithBRAINScaleDemean 验证去均值信号在无 cap 下与 BRAIN scale(demean(x)) 误差 < 1e-12
// （涵盖对称截面、偏态截面与宽截面 20 标的），并验证多空组合端到端净敞口为 0。
func TestWeightSignalParityWithBRAINScaleDemean(t *testing.T) {
	cases := []struct {
		name string
		raw  []float64 // 原始截面，测试内先 demean
	}{
		{
			name: "symmetric_6",
			raw:  []float64{3.2, 1.5, 0.4, -0.4, -1.5, -3.2},
		},
		{
			name: "skewed_5_with_exact_zero",
			raw:  []float64{10.0, 2.0, 0.0, -3.0, -9.0},
		},
		{
			name: "wide_20_arbitrary",
			raw:  []float64{1.23, -0.87, 2.45, 0.11, -1.92, 0.56, -0.34, 3.18, -2.71, 0.09, -0.62, 1.77, -1.15, 0.42, -0.05, 0.88, -1.49, 2.03, -0.78, -2.80},
		},
		{
			name: "irrational_full_mantissa_fractions",
			raw:  []float64{1.0 / 3.0, 1.0 / 7.0, 1.0 / 11.0, -1.0 / 6.0, -1.0 / 9.0, -math.Pi / 10.0},
		},
		{
			name: "adversarial_4_near_rounding_boundary",
			raw:  []float64{1.00000000000499, 1.00000000000501, -1.00000000000499, -1.00000000000501},
		},
	}

	checkDemean := func(t *testing.T, raw []float64) {
		t.Helper()
		n := len(raw)
		mean := 0.0
		for _, v := range raw {
			mean += v
		}
		mean /= float64(n)
		scores := make(map[string]float64, n)
		ordered := make([]string, n)
		sumAbs := 0.0
		for i, v := range raw {
			id := fmt.Sprintf("S%02d", i)
			ordered[i] = id
			d := v - mean
			scores[id] = d
			sumAbs += math.Abs(d)
		}

		half := big.NewRat(1, 2)
		wLong, _, posLong := allocateSignalRat(ordered, half, nil, scores, dsl.SideLong)
		wShort, _, posShort := allocateSignalRat(ordered, half, nil, scores, dsl.SideShort)
		require.Greater(t, posLong, 0)
		require.Greater(t, posShort, 0)

		maxErr := 0.0
		netSum := 0.0
		grossSum := 0.0
		for _, id := range ordered {
			brainW := scores[id] / sumAbs // BRAIN scale(demean(x))，booksize = 1.0
			gotDec := quant.Zero()
			if w, ok := wLong[id]; ok {
				gotDec = gotDec.Add(w)
			}
			if w, ok := wShort[id]; ok {
				gotDec = gotDec.Sub(w)
			}
			gotF, err := strconv.ParseFloat(gotDec.String(), 64)
			require.NoError(t, err)
			diff := math.Abs(gotF - brainW)
			if diff > maxErr {
				maxErr = diff
			}
			netSum += gotF
			grossSum += math.Abs(gotF)
		}
		require.Less(t, maxErr, 1e-12, "与 BRAIN scale(demean(x)) 最大误差超限: %g", maxErr)
		require.InDelta(t, 0.0, netSum, 1e-12, "多空去均值组合净敞口应为 0")
		require.InDelta(t, 1.0, grossSum, 1e-12, "总敞口应等于 1.0")
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkDemean(t, tc.raw)
		})
	}

	// 500 组固定种子随机全尾数正态截面（N ∈ {3, 4, 5, 10, 50}）：拦截 6 位或 12 位有效数字退化。
	t.Run("random_500_full_mantissa_cross_sections", func(t *testing.T) {
		rng := rand.New(rand.NewSource(20261231))
		for _, n := range []int{3, 4, 5, 10, 50} {
			for trial := 0; trial < 100; trial++ {
				raw := make([]float64, n)
				for i := range raw {
					raw[i] = rng.NormFloat64()
				}
				checkDemean(t, raw)
			}
		}
	})

	// 1/2 与 1/6 的整格权重（理论精确为 0.75 / 0.25）：14 位有效数字误差 < 1e-13（quantizationTolerance），
	// 输出 4 位权重应精确对齐 0.75 / 0.25 而非少一格成 0.7499 / 0.25。
	t.Run("exact_grid_snap_with_repeating_decimal", func(t *testing.T) {
		raw := `
name: grid_snap
rules:
  - id: r
    score: alpha
    select: { top: 2 }
    weight: { total: 1, method: signal }
`
		program := compileColumnProgram(t, raw, []string{"alpha"})
		dec, err := evalFrame(program, makeSwapFrame(program, 1, map[string]map[string]float64{
			"A": {"alpha": 1.0 / 2.0},
			"B": {"alpha": 1.0 / 6.0},
		}), State{})
		require.NoError(t, err)
		require.Equal(t, map[string]string{"A": "0.75", "B": "0.25"}, targetWeightsMap(dec))
	})
}

// TestWeightSignalScaleInvarianceDeterminismAndExtremeRange 验证缩放不变性、14 位有效数字跨架构确定性与极端跨度防膨胀。
func TestWeightSignalScaleInvarianceDeterminismAndExtremeRange(t *testing.T) {
	ordered := []string{"A", "B", "C", "D"}
	baseScores := map[string]float64{"A": 1.23456789012, "B": 0.543210987654, "C": 0.111111111111, "D": -0.5}
	// 1. 缩放不变性：乘以 1e-6 与 1e6 后权重完全一致（14 位有效数字相同）
	wBase, nonPosBase, posBase := allocateSignalRat(ordered, big.NewRat(1, 1), nil, baseScores, dsl.SideLong)
	require.Equal(t, []string{"D"}, nonPosBase)
	require.Equal(t, 3, posBase)
	for _, scale := range []float64{1e-6, 1e6} {
		scaled := make(map[string]float64, len(baseScores))
		for k, v := range baseScores {
			scaled[k] = v * scale
		}
		wScaled, _, _ := allocateSignalRat(ordered, big.NewRat(1, 1), nil, scaled, dsl.SideLong)
		for _, id := range []string{"A", "B", "C"} {
			require.Equal(t, wBase[id].String(), wScaled[id].String(), "缩放 %g 后 %s 权重不一致", scale, id)
		}
	}

	// 2. 跨架构确定性：1 ULP 级别的微小浮点尾数扰动被 14 位有效数字规范化吸收，产出逐位相同结果
	perturbed := map[string]float64{
		"A": baseScores["A"] * (1 + 2e-16),
		"B": baseScores["B"] * (1 - 3e-16),
		"C": baseScores["C"] * (1 + 2e-16),
		"D": baseScores["D"],
	}
	wPerturbed, _, _ := allocateSignalRat(ordered, big.NewRat(1, 1), nil, perturbed, dsl.SideLong)
	for _, id := range []string{"A", "B", "C"} {
		require.Equal(t, wBase[id].String(), wPerturbed[id].String(), "1-ULP 尾数扰动后 %s 权重应逐位一致", id)
	}

	// 2b. 亚正规数（SmallestNonzeroFloat64）与 MaxFloat64 边界安全、误差 < 1e-13 且 4 位输出精确落格
	wSub, nonPosSub, posSub := allocateSignalRat([]string{"A", "B"}, big.NewRat(1, 1), nil, map[string]float64{
		"A": math.SmallestNonzeroFloat64,
		"B": math.SmallestNonzeroFloat64 * 3,
	}, dsl.SideLong)
	require.Empty(t, nonPosSub)
	require.Equal(t, 2, posSub)
	subA, _ := strconv.ParseFloat(wSub["A"].String(), 64)
	subB, _ := strconv.ParseFloat(wSub["B"].String(), 64)
	require.InDelta(t, 0.25, subA, 1e-13)
	require.InDelta(t, 0.75, subB, 1e-13)
	require.Equal(t, "0.25", truncateWeightWith(wSub["A"], noise).String())
	require.Equal(t, "0.75", truncateWeightWith(wSub["B"], noise).String())

	wMax, nonPosMax, posMax := allocateSignalRat([]string{"A", "B"}, big.NewRat(1, 1), nil, map[string]float64{
		"A": math.MaxFloat64,
		"B": math.MaxFloat64 / 3,
	}, dsl.SideLong)
	require.Empty(t, nonPosMax)
	require.Equal(t, 2, posMax)
	maxA, _ := strconv.ParseFloat(wMax["A"].String(), 64)
	maxB, _ := strconv.ParseFloat(wMax["B"].String(), 64)
	require.InDelta(t, 0.75, maxA, 1e-13)
	require.InDelta(t, 0.25, maxB, 1e-13)
	require.Equal(t, "0.75", truncateWeightWith(wMax["A"], noise).String())
	require.Equal(t, "0.25", truncateWeightWith(wMax["B"], noise).String())

	// 3. 极端动态跨度（1e-300～1e300，200 标的带 cap）：防分母膨胀且满足 cap / sum 约束
	const n = 200
	wide := make([]string, n)
	scores := make(map[string]float64, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("S%03d", i)
		wide[i] = id
		exp := -300.0 + 600.0*float64(i)/float64(n-1)
		scores[id] = math.Pow(10, exp)
	}
	start := time.Now()
	wWide, nonPos, posCnt := allocateSignalRat(wide, big.NewRat(1, 1), big.NewRat(1, 100), scores, dsl.SideLong)
	require.Less(t, time.Since(start), 10*time.Second)
	require.Empty(t, nonPos)
	require.Equal(t, n, posCnt)
	sum := quant.Zero()
	capDec := quant.Must("0.01")
	for _, id := range wide {
		require.True(t, wWide[id].Cmp(capDec) <= 0)
		sum = sum.Add(wWide[id])
	}
	require.True(t, sum.Cmp(quant.One()) <= 0)
	require.True(t, sum.Cmp(quant.Must("0.9999")) >= 0)
}

// TestWeightSignalHoldingBatchesAndCarryFrozen 验证 holding 分批换仓（建仓根固化 BaseWeights、非正值不入批次、
// 延续根不重算、批次内持仓当期信号转非正时明细记 holding:signal_non_positive、冻结持仓延后重建）。
func TestWeightSignalHoldingBatchesAndCarryFrozen(t *testing.T) {
	raw := `
name: sig_holding
rules:
  - id: h
    score: alpha
    select: { top: 3 }
    weight: { total: 0.9, method: signal, cap: 0.6 }
    holding: { bars: 3, offsets: [0, 1, 2] }
    on_missing: { keep_bars: 2 }
portfolio:
  max_missing: 1
`
	program := compileColumnProgram(t, raw, []string{"alpha"})

	// Bar 0：首次建齐全部 3 批，A=3, B=1, C=0 -> 每批份额 A=2/3(受 cap/total=0.6/0.9=2/3 封顶恰好为 2/3？3/4=0.75 > 2/3! 所以 A 封顶 2/3，B 得 1/3！)
	// 验证：cap=0.6, total=0.9 -> 单批份额上限 = 2/3。A 原始 3/4 > 2/3 -> A=2/3, B=1/3, C 剔除(signal_non_positive)。
	// 3 批总权重：A = 0.9 * 2/3 = 0.6, B = 0.9 * 1/3 = 0.3。
	f0 := makeSwapFrame(program, 0, map[string]map[string]float64{
		"A": {"alpha": 3},
		"B": {"alpha": 1},
		"C": {"alpha": 0},
	})
	d0, err := evalFrame(program, f0, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.6", "B": "0.3"}, targetWeightsMap(d0))
	require.Equal(t, reasonSignalNonPositive, findItem(t, d0, "h", "C").Reason)

	// Bar 1：重建 offset=1（占 0.3 预算），offset=0,2 沿用旧基准（占 0.6 预算，含 A=0.4, B=0.2）。
	// 本期 A 的 alpha 转为 -1（非正），B=1, C=3 -> offset=1 新建批次：C=2/3(封顶), B=1/3, A 记 signal_non_positive。
	// 但 A 仍在 offset=0,2 延续持有，所以 A 最终 StageWeighted、Reason="holding:signal_non_positive"，权重 0.4；
	// B = 0.2 + 0.3*(1/3) = 0.3；C = 0.3*(2/3) = 0.2。
	f1 := makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"alpha": -1},
		"B": {"alpha": 1},
		"C": {"alpha": 3},
	})
	d1, err := evalFrame(program, f1, d0.State)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.4", "B": "0.3", "C": "0.2"}, targetWeightsMap(d1))
	itemA := findItem(t, d1, "h", "A")
	require.Equal(t, StageWeighted, itemA.Stage)
	require.Equal(t, "holding:signal_non_positive", itemA.Reason)

	// Bar 2：A 缺数（缺少 alpha 列）触发 on_missing 冻结 -> 含 A 的 offset=2 延后重建，不丢失 A 的份额。
	f2 := makeSwapFrame(program, 2, map[string]map[string]float64{
		"A": {},
		"B": {"alpha": 2},
		"C": {"alpha": 2},
	})
	d2, err := evalFrame(program, f2, d1.State)
	require.NoError(t, err)
	require.Equal(t, StatusOK, d2.Status)
	// A 保持冻结（hold=true，沿用上期 0.4）；B=0.3, C=0.2 沿用延续批次不变。
	require.Equal(t, map[string]string{"A": "0.4", "B": "0.3", "C": "0.2"}, targetWeightsMap(d2))
	require.Equal(t, StageHeld, findItem(t, d2, "h", "A").Stage)
	require.Equal(t, "missing_kept", findItem(t, d2, "h", "A").Reason)

	// Bar 3（新状态）：建仓根全部非正 -> 新建批次留现金，不报错且输出说明。
	fAllNeg := makeSwapFrame(program, 0, map[string]map[string]float64{
		"A": {"alpha": -1},
		"B": {"alpha": 0},
		"C": {"alpha": -2},
	})
	dAllNeg, err := evalFrame(program, fAllNeg, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, dAllNeg.Status)
	require.Empty(t, dAllNeg.Targets)
	require.NotEmpty(t, dAllNeg.Summary.Notes)
	require.Contains(t, dAllNeg.Summary.Notes[0], "新建批次留作现金")
}

// TestWeightSignalBufferGroupFilterAfterAndScale 验证与 buffer、select.group、filter_after、scale 及极小权重截断的组合行为。
func TestWeightSignalBufferGroupFilterAfterAndScale(t *testing.T) {
	raw := `
name: sig_combo
rules:
  - id: r
    score: alpha
    select:
      top: 2
      buffer: 1
      group: { by: sec, max: 2 }
    weight: { total: 1, method: signal }
    filter_after: ok > 0
    scale: { expr: "sc", max: 2 }
`
	program := compileColumnProgram(t, raw, []string{"alpha", "sec", "ok", "sc"})

	// Bar 1：A(3), B(1) 选中（C=0.5 未选中），权重 A=0.75, B=0.25（scale=1）。
	f1 := makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"alpha": 3, "sec": 1, "ok": 1, "sc": 1},
		"B": {"alpha": 1, "sec": 1, "ok": 1, "sc": 1},
		"C": {"alpha": 0.5, "sec": 2, "ok": 1, "sc": 1},
	})
	d1, err := evalFrame(program, f1, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.75", "B": "0.25"}, targetWeightsMap(d1))

	// Bar 2：C 升至第 1（alpha=4），A 降至第 2（alpha=1），B 降至第 3（alpha=-0.5，在 top+buffer=3 内，但 buffer 保留 B 后进入配权时 B 的有效强度 <= 0 被 signal_non_positive 剔除！）。
	// buffer 保留名次 <= 3 的上期持有 A(rank2), B(rank3) -> chosen=[A, B]，C 未入选；
	// 配权时 B 的 alpha=-0.5 <= 0 -> B 记 signal_non_positive，A 拿满 1.0，再经 ok=1, sc=0.5 -> A=0.5！
	f2 := makeSwapFrame(program, 2, map[string]map[string]float64{
		"C": {"alpha": 4, "sec": 2, "ok": 1, "sc": 1},
		"A": {"alpha": 1, "sec": 1, "ok": 1, "sc": 0.5},
		"B": {"alpha": -0.5, "sec": 1, "ok": 1, "sc": 1},
	})
	d2, err := evalFrame(program, f2, d1.State)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.5"}, targetWeightsMap(d2))
	require.Equal(t, reasonSignalNonPositive, findItem(t, d2, "r", "B").Reason)

	// Bar 3（新状态）：filter_after 在配权之后剔除份额留现金；同时验证非正信号即使也不满足 filter_after 仍保持 signal_non_positive（拦截删掉 nonPosSet）；
	// 且极小正权重经 scale=2 放大后恢复为 StageWeighted，非正信号仍保持 dropped。
	f3 := makeSwapFrame(program, 3, map[string]map[string]float64{
		"A": {"alpha": 15000, "sec": 1, "ok": 0, "sc": 1}, // 配权 15000/15001 ≈ 0.99993，被 filter_after 剔除留现金
		"B": {"alpha": 1, "sec": 2, "ok": 1, "sc": 2},     // 原始权重 1/15001 ≈ 0.0000666（4 位截断为 0），乘 scale=2 后 0.000133 -> 恢复为 StageWeighted("0.0001")
		"C": {"alpha": -1, "sec": 2, "ok": 0, "sc": 2},    // 未入选（top: 2）
	})
	d3, err := evalFrame(program, f3, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"B": "0.0001"}, targetWeightsMap(d3))
	require.Equal(t, "filter_after", findItem(t, d3, "r", "A").Reason)
	itemB := findItem(t, d3, "r", "B")
	require.Equal(t, StageWeighted, itemB.Stage)
	require.Equal(t, "0.0001", itemB.Weight)

	// Bar 4（空状态）：A(+2, ok=1), B(-1, ok=0) 均在 top:2 内 -> B 同时不满足 alpha>0 与 filter_after，必须保持 signal_non_positive 不被 filter_after 覆盖！
	f4 := makeSwapFrame(program, 4, map[string]map[string]float64{
		"A": {"alpha": 2, "sec": 1, "ok": 1, "sc": 1},
		"B": {"alpha": -1, "sec": 2, "ok": 0, "sc": 1},
	})
	d4, err := evalFrame(program, f4, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "1"}, targetWeightsMap(d4))
	require.Equal(t, reasonSignalNonPositive, findItem(t, d4, "r", "B").Reason)
}

// TestWeightSignalRatioSelectCapShortNote 验证比例 select 与 cap 联合触发时的摘要去重（单条最精确 note）与 sets.waived 抑制。
func TestWeightSignalRatioSelectCapShortNote(t *testing.T) {
	raw := `
name: sig_ratio_cap
rules:
  - id: r
    score: alpha
    select: { top: 0.5 }
    weight: { total: 1, method: signal, cap: 0.4 }
`
	program := compileColumnProgram(t, raw, []string{"alpha"})
	// 1. 4 个候选，top 0.5 -> count=2，2 个均正：仅输出 1 条 capShortNote（含净敞口提示）。
	f1 := makeSwapFrame(program, 1, map[string]map[string]float64{
		"A": {"alpha": 4},
		"B": {"alpha": 3},
		"C": {"alpha": 2},
		"D": {"alpha": 1},
	})
	d1, err := evalFrame(program, f1, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.4", "B": "0.4"}, targetWeightsMap(d1))
	require.Len(t, d1.Summary.Notes, 1)
	require.Contains(t, d1.Summary.Notes[0], "按比例换算出 2 个")
	require.Contains(t, d1.Summary.Notes[0], "组合净敞口将偏离 0")

	// 2. count=2 但仅 1 个正信号：只输出更精确的 signalCapShortNote（“仅有 1 个正信号标的”），不重复输出 capShortNote！
	f2 := makeSwapFrame(program, 2, map[string]map[string]float64{
		"A": {"alpha": 4},
		"B": {"alpha": 0},
		"C": {"alpha": -1},
		"D": {"alpha": -2},
	})
	d2, err := evalFrame(program, f2, State{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"A": "0.4"}, targetWeightsMap(d2))
	require.Len(t, d2.Summary.Notes, 1)
	require.Contains(t, d2.Summary.Notes[0], "仅有 1 个正信号标的")
	require.NotContains(t, d2.Summary.Notes[0], "按比例换算出")

	// 3. count=2 但全部非正（posCount=0）：只输出“全部 2 个选中标的不大于 0”，不重复输出 capShortNote！
	f3 := makeSwapFrame(program, 3, map[string]map[string]float64{
		"A": {"alpha": 0},
		"B": {"alpha": -1},
		"C": {"alpha": -2},
		"D": {"alpha": -3},
	})
	d3, err := evalFrame(program, f3, State{})
	require.NoError(t, err)
	require.Empty(t, d3.Targets)
	require.Len(t, d3.Summary.Notes, 1)
	require.Contains(t, d3.Summary.Notes[0], "对全部 2 个选中标的不大于 0")
	require.NotContains(t, d3.Summary.Notes[0], "按比例换算出")

	// 4. 永续整体不可用（sets.waived=true）且配 count_min + cap：不误发 capShortNote 与未选中任何标的 note。
	waivedRaw := `
name: sig_waived
market: { select: both, prefer: swap }
rules:
  - id: long_r
    side: long
    score: alpha
    select: { top: 2 }
    weight: { total: 0.5, method: signal }
  - id: short_r
    side: short
    score: alpha
    select: { bottom: 0.5, count_min: 2 }
    weight: { total: 0.5, method: signal, cap: 0.2 }
portfolio:
  leverage: 1
`
	waivedProg := compileColumnProgram(t, waivedRaw, []string{"alpha"})
	wf := Frame{
		BarEnd:   time.Date(2026, 10, 1, 1, 0, 0, 0, time.UTC),
		BarIndex: 1,
		Universe: []string{"A", "B", "C", "D"},
		Expected: map[string][]string{
			"long_r":  {"A", "B", "C", "D"},
			"short_r": {"A", "B", "C", "D"},
		},
		Markets: map[string]MarketInput{
			dsl.MarketSpot: {
				Rows: map[string]Row{
					"A": {Values: map[string]float64{"alpha": 2}},
					"B": {Values: map[string]float64{"alpha": 1}},
					"C": {Values: map[string]float64{"alpha": -1}},
					"D": {Values: map[string]float64{"alpha": -2}},
				},
			},
			dsl.MarketSwap: {
				Rows: map[string]Row{},
				Failed: map[string]map[string]string{
					"alpha": {"A": FailedMarket, "B": FailedMarket, "C": FailedMarket, "D": FailedMarket},
				},
			},
		},
	}
	wd, err := Evaluate(waivedProg, wf, State{})
	require.NoError(t, err)
	require.Equal(t, StatusOK, wd.Status)
	for _, note := range wd.Summary.Notes {
		require.NotContains(t, note, "按比例换算出")
		require.NotContains(t, note, "未选中任何标的")
	}
}

// TestWeightSignalShortHoldingCapEmptyAndOptions 覆盖空头 cap 级联、空头 holding 分批、未选中任何标的、holding cap 不足、select.range、stop 与非 holding on_missing 冻结。
func TestWeightSignalShortHoldingCapEmptyAndOptions(t *testing.T) {
	t.Run("short_holding_and_cap_cascade", func(t *testing.T) {
		raw := `
name: short_holding
market: { select: swap, prefer: swap }
rules:
  - id: sh
    side: short
    score: alpha
    select: { bottom: 4 }
    weight: { total: 0.9, method: signal, cap: 0.36 }
    holding: { bars: 3, offsets: [0, 1, 2] }
portfolio:
  leverage: 1
`
		program := compileColumnProgram(t, raw, []string{"alpha"})
		// Bar 0：A=-100, B=-30, C=-10, D=+5（D 正数在空头侧 u=-5 <= 0 剔除）。
		// 单批份额上限 = 0.36 / 0.9 = 0.4；Round 1 A 封顶 0.4（剩 0.6），Round 2 B=0.6*30/40=0.45>0.4 -> B 封顶 0.4（剩 0.2），C=0.2。
		// 3 批合计取负：A=-0.36, B=-0.36, C=-0.18，D=signal_non_positive。
		d0, err := evalFrame(program, makeSwapFrame(program, 0, map[string]map[string]float64{
			"A": {"alpha": -100},
			"B": {"alpha": -30},
			"C": {"alpha": -10},
			"D": {"alpha": 5},
		}), State{})
		require.NoError(t, err)
		require.Equal(t, map[string]string{"A": "-0.36", "B": "-0.36", "C": "-0.18"}, targetWeightsMap(d0))
		require.Equal(t, reasonSignalNonPositive, findItem(t, d0, "sh", "D").Reason)
		require.Empty(t, d0.Summary.Notes)

		// Bar 1（新状态）：仅 1 个有效负信号（cap 0.36 × 1 < 0.9），验证 holding 路径发出 signalCapShortNote。
		dShort, err := evalFrame(program, makeSwapFrame(program, 0, map[string]map[string]float64{
			"A": {"alpha": -5},
			"B": {"alpha": 0},
			"C": {"alpha": 1},
			"D": {"alpha": 2},
		}), State{})
		require.NoError(t, err)
		require.Equal(t, map[string]string{"A": "-0.36"}, targetWeightsMap(dShort))
		require.Len(t, dShort.Summary.Notes, 1)
		require.Contains(t, dShort.Summary.Notes[0], "仅有 1 个正信号标的")
	})

	t.Run("empty_chosen_normal_and_holding", func(t *testing.T) {
		normalRaw := `
name: empty_norm
rules:
  - id: r
    score: alpha
    select: { top: 3, where: "score > 10" }
    weight: { total: 0.5, method: signal }
`
		normProg := compileColumnProgram(t, normalRaw, []string{"alpha"})
		dn, err := evalFrame(normProg, makeSwapFrame(normProg, 1, map[string]map[string]float64{
			"A": {"alpha": 1},
			"B": {"alpha": 2},
		}), State{})
		require.NoError(t, err)
		require.Empty(t, dn.Targets)
		require.Len(t, dn.Summary.Notes, 1)
		require.Contains(t, dn.Summary.Notes[0], "本期未选中任何标的")

		holdRaw := `
name: empty_hold
rules:
  - id: h
    score: alpha
    select: { top: 3, where: "score > 10" }
    weight: { total: 0.5, method: signal }
    holding: { bars: 2, offsets: [0, 1] }
`
		holdProg := compileColumnProgram(t, holdRaw, []string{"alpha"})
		dh, err := evalFrame(holdProg, makeSwapFrame(holdProg, 0, map[string]map[string]float64{
			"A": {"alpha": 1},
			"B": {"alpha": 2},
		}), State{})
		require.NoError(t, err)
		require.Empty(t, dh.Targets)
		require.Len(t, dh.Summary.Notes, 1)
		require.Contains(t, dh.Summary.Notes[0], "本期未选中任何标的")
		require.Contains(t, dh.Summary.Notes[0], "新建批次留作现金")
	})

	t.Run("range_stop_and_non_holding_on_missing", func(t *testing.T) {
		raw := `
name: range_stop_freeze
rules:
  - id: r
    score: alpha
    select: { range: [1, 2] }
    weight: { total: 0.8, method: signal }
    on_missing: { keep_bars: 2 }
    stop: { loss: 0.1, cooldown_bars: 2 }
portfolio:
  leverage: 1
  max_missing: 1
`
		program := compileColumnProgram(t, raw, []string{"alpha", "close"})
		// Bar 1：A(3, close=100), B(1, close=100), C(0.5, close=100) -> 选 range [1,2] 即 A,B -> A=0.6, B=0.2。
		d1, err := evalFrame(program, makeSwapFrame(program, 1, map[string]map[string]float64{
			"A": {"alpha": 3, "close": 100},
			"B": {"alpha": 1, "close": 100},
			"C": {"alpha": 0.5, "close": 100},
		}), State{})
		require.NoError(t, err)
		require.Equal(t, map[string]string{"A": "0.6", "B": "0.2"}, targetWeightsMap(d1))

		// Bar 2：A 暴跌至 85（触发 10% 固定止损），B 缺 alpha 触发 on_missing 冻结（保持 0.2），
		// 剩 C 成为第 1 名拿规则预算 0.8，总权重 B(0.2 冻结) + C(0.8) = 1.0。
		d2, err := evalFrame(program, makeSwapFrame(program, 2, map[string]map[string]float64{
			"A": {"alpha": 3, "close": 85},
			"B": {"close": 100},
			"C": {"alpha": 2, "close": 100},
		}), d1.State)
		require.NoError(t, err)
		require.Equal(t, StageStopped, findItem(t, d2, "r", "A").Stage)
		require.Equal(t, StageHeld, findItem(t, d2, "r", "B").Stage)
		require.Equal(t, "missing_kept", findItem(t, d2, "r", "B").Reason)
		require.Equal(t, map[string]string{"B": "0.2", "C": "0.8"}, targetWeightsMap(d2))
	})
}
