package dsl

import (
	"fmt"
	"math"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBytecodeVMAllOperatorsAndFastPaths(t *testing.T) {
	t.Parallel()
	cols := columnSet("a", "b", "c", "daily.close", "daily.ma")
	sources := map[string]struct{}{"daily": {}}

	cases := []struct {
		name   string
		source string
		stage  Stage
	}{
		{"float_arith", "(a + b) * c - a / b + (a ** 2) - (-c) + (+a)", StageScore},
		{"caret_pow", "a ^ 2 + b ^ 0.5", StageScore},
		{"int_arith_div_mod", "(10 + 3) * 2 - 7 / 2 + (17 % 5) - (-3)", StageScore},
		{"int_mod_zero_guarded", "a > 0 ? (10 % (b > 0 ? 3 : 0)) : 42", StageScore},
		{"int_mod_zero_shortcircuit_and", "b > 0 && (10 % (b > 0 ? 3 : 0)) == 1", StageFilter},
		{"int_mod_zero_shortcircuit_or", "b <= 0 || (10 % (b > 0 ? 3 : 0)) == 1", StageFilter},
		{"ternary_mixed_num", "a > b ? 1 : 0.5", StageScore},
		{"ternary_nested", "(a > b ? a * 2.0 : 1.0) + (c < 0 ? -1.0 : b / 2.0)", StageScore},
		{"ternary_string_eq", `(a > 0 ? "BTC" : "ETH") + "-USDT" == instrument_id`, StageFilter},
		{"string_ops", `instrument_id matches "^BTC-.*$" && instrument_id contains "USDT" && instrument_id startsWith "BTC" && instrument_id endsWith "USDT"`, StageFilter},
		{"string_not_ops", `not (instrument_id matches "^ETH") && !(instrument_id startsWith "SOL") && instrument_id != "DOGE"`, StageFilter},
		{"string_order", `instrument_id > "AAA" && instrument_id <= "ZZZ"`, StageFilter},
		{"bool_logic_words", `(a > 0 and b >= 0) or (c < 0 and not (a == b))`, StageFilter},
		{"bool_eq_neq", `(a > 0) == (b > 0) && (a < 0) != (c >= 0)`, StageFilter},
		{"bars_prev_and_cur", `bars[0].a > bars[-1].a && bars[0].b <= bars[-1].b`, StageFilter},
		{"source_cols", `daily.close > daily.ma && a + daily.close > 0`, StageFilter},
		{"score_select_where", `score > 0.5 && score != a`, StageSelectWhere},
		{"norm_and_param", `0.6 * rank(a) + 0.4 * zscore(b) + params("ma__var", "window")`, StageScore},
		{"div_by_zero_float", `a / 0`, StageScore},
		{"zero_div_zero", `0 / 0`, StageScore},
		{"neg_zero_cmp", `a == -0.0 && a >= 0 && !(a < 0) && !(a > 0)`, StageFilter},
		{"int_eq_float", `a == 1 && 1 == a && a != 2`, StageFilter},
		{"fast_col", `a`, StageScore},
		{"fast_neg_col", `-daily.close`, StageScore},
		{"fast_const_int", `0`, StageScore},
		{"fast_add_2_norms", `rank(a) + zscore(b)`, StageScore},
		{"fast_col_gt_const", `a > 0`, StageFilter},
		{"fast_and_2_col_cmp", `daily.close > 95.0 && a > 0.5`, StageFilter},
	}

	envs := []map[string]any{
		{
			"a": 2.5, "b": 1.5, "c": -3.0, "score": 0.75, "instrument_id": "BTC-USDT",
			"bars":      []map[string]float64{{"a": 2.5, "b": 1.5, "c": -3.0}, {"a": 2.0, "b": 2.0, "c": -1.0}},
			"daily":     map[string]float64{"close": 105.0, "ma": 100.0},
			"__norm_0":  0.8,
			"__norm_1":  -0.5,
			"__param_0": 20.0,
		},
		{
			"a": 1.0, "b": 0.0, "c": 0.0, "score": 0.25, "instrument_id": "ETH-USDT",
			"bars":      []map[string]float64{{"a": 1.0, "b": 0.0, "c": 0.0}, {"a": 1.0, "b": 0.0, "c": 0.0}},
			"daily":     map[string]float64{"close": 90.0, "ma": 100.0},
			"__norm_0":  0.5,
			"__norm_1":  0.0,
			"__param_0": math.NaN(),
		},
		{
			"a": math.Copysign(0, -1), "b": -2.0, "c": math.NaN(), "score": math.NaN(), "instrument_id": "SOL-USDC",
			"bars":      []map[string]float64{{"a": math.Copysign(0, -1), "b": -2.0, "c": math.NaN()}, {"a": 0.0, "b": -3.0, "c": 1.0}},
			"daily":     map[string]float64{"close": 50.0, "ma": 50.0},
			"__norm_0":  0.0,
			"__norm_1":  1.5,
			"__param_0": 5.0,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expr, err := compileExpressionIn(tc.source, tc.stage, cols, sources)
			require.NoError(t, err)
			for idx, env := range envs {
				got, gotErr := expr.Run(env)
				bindings := buildBindingsFromEnv(expr, env)
				id := env["instrument_id"].(string)
				score := env["score"].(float64)
				if expr.Numeric {
					gotDense, denseErr := expr.EvalFloatAt(bindings, 1, id, score)
					if gotErr != nil {
						require.Error(t, denseErr, "env[%d] 应同步报错", idx)
						continue
					}
					require.NoError(t, denseErr, "env[%d]", idx)
					assertSameEvalResult(t, got, gotDense, "dense env[%d] %s", idx, tc.source)
					// 关闭 fast 特化再核对一次通用解释器与特化快路径完全等价
					if expr.code.fast != fastNone {
						rawVal, rawErr := expr.code.evalAt(bindings, 1, id, score)
						require.NoError(t, rawErr)
						rf, ok := rawVal.asFloat()
						require.True(t, ok)
						assertSameEvalResult(t, rf, gotDense, "fast vs evalAt env[%d] %s", idx, tc.source)
					}
				} else {
					gotDense, denseErr := expr.EvalBoolAt(bindings, 1, id, score)
					if gotErr != nil {
						require.Error(t, denseErr, "env[%d] 应同步报错", idx)
						continue
					}
					require.NoError(t, denseErr, "env[%d]", idx)
					require.Equal(t, got, gotDense, "dense env[%d] %s", idx, tc.source)
					if expr.code.fast != fastNone {
						rawVal, rawErr := expr.code.evalAt(bindings, 1, id, score)
						require.NoError(t, rawErr)
						require.Equal(t, valBool, rawVal.kind)
						require.Equal(t, rawVal.b, gotDense, "fast vs evalAt env[%d] %s", idx, tc.source)
					}
				}
			}
		})
	}
}

func TestBytecodeVM5000RandomExpressionsParity(t *testing.T) {
	t.Parallel()
	cols := columnSet("m", "n", "close", "ma", "daily.close")
	sources := map[string]struct{}{"daily": {}}
	rng := rand.New(rand.NewSource(2026041701))

	atoms := []string{"m", "n", "close", "ma", "bars[-1].m", "bars[0].close", "daily.close", "0", "1", "2", "-1.5", "0.5", "3.14"}
	numOps := []string{"+", "-", "*", "/"}
	cmpOps := []string{"<", "<=", ">", ">=", "==", "!="}
	boolOps := []string{"&&", "||"}

	var genNum func(depth int) string
	var genBool func(depth int) string
	genNum = func(depth int) string {
		if depth <= 0 || rng.Intn(3) == 0 {
			return atoms[rng.Intn(len(atoms))]
		}
		switch rng.Intn(5) {
		case 0:
			return fmt.Sprintf("(-(%s))", genNum(depth-1))
		case 1:
			return fmt.Sprintf("((%s) ? (%s) : (%s))", genBool(depth-1), genNum(depth-1), genNum(depth-1))
		default:
			op := numOps[rng.Intn(len(numOps))]
			return fmt.Sprintf("((%s) %s (%s))", genNum(depth-1), op, genNum(depth-1))
		}
	}
	genBool = func(depth int) string {
		if depth <= 0 || rng.Intn(3) == 0 {
			if rng.Intn(8) == 0 {
				return `instrument_id matches "^(BTC|ETH)"`
			}
			if rng.Intn(8) == 0 {
				return `instrument_id endsWith "USDT"`
			}
			op := cmpOps[rng.Intn(len(cmpOps))]
			return fmt.Sprintf("((%s) %s (%s))", genNum(1), op, genNum(1))
		}
		switch rng.Intn(4) {
		case 0:
			return fmt.Sprintf("!(%s)", genBool(depth-1))
		case 1:
			return fmt.Sprintf("((%s) ? (%s) : (%s))", genBool(depth-1), genBool(depth-1), genBool(depth-1))
		default:
			op := boolOps[rng.Intn(len(boolOps))]
			return fmt.Sprintf("((%s) %s (%s))", genBool(depth-1), op, genBool(depth-1))
		}
	}

	sampleVals := []float64{-3.5, -1.0, math.Copysign(0, -1), 0.0, 0.25, 1.0, 2.0, 10.5, math.NaN()}
	sampleIDs := []string{"BTC-USDT", "ETH-USDC", "SOL-USDT"}

	tested := 0
	for i := 0; tested < 5_000; i++ {
		var src string
		var stage Stage
		if i%2 == 0 {
			src, stage = genNum(3), StageScore
		} else {
			src, stage = genBool(3), StageFilter
		}
		expr, err := compileExpressionIn(src, stage, cols, sources)
		if err != nil {
			continue
		}
		tested++

		pickF := func() float64 { return sampleVals[rng.Intn(len(sampleVals))] }
		m, n, cl, ma, dc := pickF(), pickF(), pickF(), pickF(), pickF()
		pm, pn, pcl, pma := pickF(), pickF(), pickF(), pickF()
		id := sampleIDs[rng.Intn(len(sampleIDs))]
		env := map[string]any{
			"m": m, "n": n, "close": cl, "ma": ma, "score": 0.0, "instrument_id": id,
			"daily": map[string]float64{"close": dc},
			"bars": []map[string]float64{
				{"m": m, "n": n, "close": cl, "ma": ma},
				{"m": pm, "n": pn, "close": pcl, "ma": pma},
			},
		}
		got, gotErr := expr.Run(env)
		bindings := buildBindingsFromEnv(expr, env)
		if expr.Numeric {
			gotDense, denseErr := expr.EvalFloatAt(bindings, 1, id, 0)
			if gotErr != nil {
				require.Error(t, denseErr, "expr=%s", src)
				continue
			}
			require.NoError(t, denseErr, "expr=%s", src)
			assertSameEvalResult(t, got, gotDense, "dense i=%d expr=%s", i, src)
		} else {
			gotDense, denseErr := expr.EvalBoolAt(bindings, 1, id, 0)
			if gotErr != nil {
				require.Error(t, denseErr, "expr=%s", src)
				continue
			}
			require.NoError(t, denseErr, "expr=%s", src)
			require.Equal(t, got, gotDense, "dense i=%d expr=%s", i, src)
		}
	}
}

func TestBytecodeVMZeroAllocHotPath(t *testing.T) {
	cols := columnSet("a", "b", "c")
	scoreExpr, err := CompileExpression("0.6 * rank(a) + 0.4 * zscore(b) - c / 2", StageScore, cols)
	require.NoError(t, err)
	require.True(t, scoreExpr.code.pureFloat)

	filterExpr, err := CompileExpression(`a > bars[-1].a && (b > 0 || instrument_id matches "^BTC") && (c > 0 ? a : b) > 1`, StageFilter, cols)
	require.NoError(t, err)

	scoreBind := &DenseBindings{
		CurCols:  [][]float64{{10.0, 20.0}},
		NormCols: [][]float64{{0.5, 0.8}, {0.2, -0.3}},
	}
	filterBind := &DenseBindings{
		CurCols:  [][]float64{{5.0, 6.0}, {1.0, 2.0}, {0.5, -1.0}},
		PrevCols: [][]float64{{4.0, 3.0}},
	}

	require.Zero(t, testing.AllocsPerRun(200, func() {
		_, _ = scoreExpr.EvalFloatAt(scoreBind, 1, "BTC-USDT", 0)
	}), "pureFloat EvalFloatAt")
	require.Zero(t, testing.AllocsPerRun(200, func() {
		_, _ = filterExpr.EvalBoolAt(filterBind, 1, "BTC-USDT", 0)
	}), "general EvalBoolAt")
}

func buildBindingsFromEnv(expr *Expression, env map[string]any) *DenseBindings {
	bars, _ := env["bars"].([]map[string]float64)
	curCols := make([][]float64, len(expr.Columns))
	for i, col := range expr.Columns {
		var v float64
		if src, field := SplitSourceColumn(col); src != "" {
			if m, ok := env[src].(map[string]float64); ok {
				v = m[field]
			}
		} else if raw, ok := env[col]; ok {
			v, _ = anyToFloat64(raw)
		} else if len(bars) > 0 {
			v = bars[0][col]
		}
		curCols[i] = []float64{0, v}
	}
	prevCols := make([][]float64, len(expr.PreviousColumns))
	for i, col := range expr.PreviousColumns {
		var v float64
		if len(bars) > 1 {
			v = bars[1][col]
		}
		prevCols[i] = []float64{0, v}
	}
	normCols := make([][]float64, len(expr.Normalizers))
	for i, n := range expr.Normalizers {
		v, _ := anyToFloat64(env[n.Variable])
		normCols[i] = []float64{0, v}
	}
	paramCols := make([][]float64, len(expr.ParamRefs))
	for i, p := range expr.ParamRefs {
		v := math.NaN()
		if raw, ok := env[p.Variable]; ok {
			v, _ = anyToFloat64(raw)
		}
		paramCols[i] = []float64{math.NaN(), v}
	}
	return &DenseBindings{
		CurCols:   curCols,
		PrevCols:  prevCols,
		NormCols:  normCols,
		ParamCols: paramCols,
	}
}

func assertSameEvalResult(t *testing.T, want, got any, msgAndArgs ...any) {
	t.Helper()
	wf, wOK := want.(float64)
	gf, gOK := got.(float64)
	if wOK && gOK {
		if math.IsNaN(wf) && math.IsNaN(gf) {
			return
		}
		// -0.0 与 +0.0 逐位比较：检查符号位与数值，避免 FMA 或符号漂移。
		if wf == 0 && gf == 0 {
			require.Equal(t, math.Float64bits(wf), math.Float64bits(gf), msgAndArgs...)
			return
		}
		require.Equal(t, wf, gf, msgAndArgs...)
		return
	}
	require.Equal(t, want, got, msgAndArgs...)
}

func TestExpressionRunMissingDirectColAndEmptyBars(t *testing.T) {
	// 1. 直接引用列缺失应报错；短路分支未触达缺失列时返回正常值。
	eDirect, err := compileExpressionIn("a + 1", StageScore, map[string]struct{}{"a": {}}, nil)
	require.NoError(t, err)
	_, errVM := eDirect.Run(map[string]any{"bars": []map[string]float64{{}, {}}})
	require.Error(t, errVM)

	eShort, err := compileExpressionIn(`instrument_id == "A" ? 1.5 : a`, StageScore, map[string]struct{}{"a": {}}, nil)
	require.NoError(t, err)
	envShort := map[string]any{"instrument_id": "A", "bars": []map[string]float64{{}, {}}}
	gotShort, errVM := eShort.Run(envShort)
	require.NoError(t, errVM)
	assertSameEvalResult(t, 1.5, gotShort)

	// 2. bars[0].a 遇空 bars 切片应报错；bars[0] 存在但缺键时返回 0.0 + 1 = 1.0。
	eBar0, err := compileExpressionIn("bars[0].a + 1", StageScore, map[string]struct{}{"a": {}}, nil)
	require.NoError(t, err)
	_, errVM = eBar0.Run(map[string]any{"a": 9.0, "bars": []map[string]float64{}})
	require.Error(t, errVM)

	envBar0 := map[string]any{"bars": []map[string]float64{{}, {}}}
	gotBar0, errVM := eBar0.Run(envBar0)
	require.NoError(t, errVM)
	assertSameEvalResult(t, 1.0, gotBar0)
}
