package exec

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/mooyang-code/moox/packages/factorexpr"
)

// groupPanel 是一个时刻、两个 series_tag 的面板，列 x、y 与分组键 g：
//
//	venue:a  A(x=1, y=2, g=1)  B(x=3, y=NaN, g=1)  C(x=5, y=1, g=2)  D(x=2, y=4, g=NaN)  E(没有源行，各列 NaN)
//	venue:b  A(x=10, y=1, g=1) F(x=20, y=3, g=1)  G(x=40, y=2, g=1)
func groupPanel(t *testing.T) *Panel {
	t.Helper()
	keys := []SeriesKey{{"A", "venue:a"}, {"B", "venue:a"}, {"C", "venue:a"}, {"D", "venue:a"}, {"E", "venue:a"},
		{"A", "venue:b"}, {"F", "venue:b"}, {"G", "venue:b"}}
	panel, err := NewPanel(1, []string{"x", "y", "g"}, keys)
	if err != nil {
		t.Fatal(err)
	}
	nan := math.NaN()
	rows := [][3]float64{{1, 2, 1}, {3, nan, 1}, {5, 1, 2}, {2, 4, nan}, {nan, nan, nan}, {10, 1, 1}, {20, 3, 1}, {40, 2, 1}}
	for i, key := range keys {
		s, _ := panel.SeriesIndex(key)
		for c, v := range rows[i] {
			panel.Set(c, s, 0, v)
		}
		if key.Subject != "E" {
			panel.MarkPresent(s, 0)
		}
	}
	return panel
}

func expectCells(t *testing.T, panel *Panel, result *Result, column int, tag string, want map[string]float64) {
	t.Helper()
	for subject, expected := range want {
		if got := valueOf(t, panel, result, column, subject, tag); !sameBits(got, expected) && math.Abs(got-expected) > 1e-12 {
			t.Errorf("%s %s/%s = %v, want %v", result.Columns[column].Name, subject, tag, got, expected)
		}
	}
}

// 双输入：cs_corr 只用两者都有效的行，结果广播到截面每一行（含参数之一为 NaN 的 B 与没有源行的 E）；
// 分组键：gs_mean 写给同组的每一行，g 为 NaN 的 D 与没有源行的 E（g 也是 NaN）为 NaN；cs_mean 则写给 E。
func TestCrossMultipleInputsAndGroupKey(t *testing.T) {
	panel := groupPanel(t)
	program := compileProgram(t, map[string]string{
		"corr": "cs_corr(x, y)", "gmean": "gs_mean(x, g)", "cmean": "cs_mean(x)", "grank": "gs_rank(x, g)",
		"wmean": "gs_wmean(x, y, g)", "resid": "cs_resid(y, x)",
	})
	result := run(t, program, panel, 0, 0, 1)
	nan := math.NaN()
	// venue:a 两者都有效：A(1,2) C(5,1) D(2,4)。
	mx, my := 8.0/3, 7.0/3
	sxy := (1-mx)*(2-my) + (5-mx)*(1-my) + (2-mx)*(4-my)
	sxx := (1-mx)*(1-mx) + (5-mx)*(5-mx) + (2-mx)*(2-mx)
	syy := (2-my)*(2-my) + (1-my)*(1-my) + (4-my)*(4-my)
	corr := sxy / math.Sqrt(sxx*syy)
	expectCells(t, panel, result, columnByName(result, "corr"), "venue:a", map[string]float64{"A": corr, "B": corr, "C": corr, "D": corr, "E": corr})
	expectCells(t, panel, result, columnByName(result, "gmean"), "venue:a", map[string]float64{"A": 2, "B": 2, "C": 5, "D": nan, "E": nan})
	expectCells(t, panel, result, columnByName(result, "cmean"), "venue:a", map[string]float64{"E": 11.0 / 4, "D": 11.0 / 4})
	expectCells(t, panel, result, columnByName(result, "grank"), "venue:a", map[string]float64{"A": 0.5, "B": 1, "C": 1, "D": nan, "E": nan})
	// 加权均值：组 1 里 B 的权重 y 为 NaN，不参与；A 的值 1、权重 2。
	expectCells(t, panel, result, columnByName(result, "wmean"), "venue:a", map[string]float64{"A": 1, "B": 1, "C": 5, "D": nan})
	expectCells(t, panel, result, columnByName(result, "gmean"), "venue:b", map[string]float64{"A": 70.0 / 3, "F": 70.0 / 3, "G": 70.0 / 3})
	// cs_resid：参数之一为 NaN 的行输出 NaN。
	expectCells(t, panel, result, columnByName(result, "resid"), "venue:a", map[string]float64{"B": nan, "E": nan})
	if got := valueOf(t, panel, result, columnByName(result, "resid"), "A", "venue:a"); math.IsNaN(got) {
		t.Fatal("cs_resid on a valid row should not be NaN")
	}
}

// 多输入截面同样只在成员标的范围内计算，范围外为 NaN。
func TestCrossMultipleInputsRespectUniverse(t *testing.T) {
	panel := groupPanel(t)
	factor, err := factorexpr.Compile("output: gs_sum(x, g)\n")
	if err != nil {
		t.Fatal(err)
	}
	program, err := factorexpr.NewProgram([]factorexpr.ProgramInput{{FactorID: "s", Factor: factor, Universe: "u"}})
	if err != nil {
		t.Fatal(err)
	}
	mask := make([]bool, len(panel.Series()))
	for i, key := range panel.Series() {
		mask[i] = key.Subject != "B"
	}
	result, err := Run(context.Background(), program, panel, Options{Start: 0, End: 0, Universes: map[string][]bool{"u": mask}})
	if err != nil {
		t.Fatal(err)
	}
	expectCells(t, panel, result, 0, "venue:a", map[string]float64{"A": 1, "B": math.NaN(), "C": 5})
}

// 告警：奇异截面计入依赖它的每个成员，同一成员的多个输出共用一个节点时只计一次；只统计目标区间内的截面；与工作线程数无关。
func TestCrossWarningsPerMember(t *testing.T) {
	const length = 40
	keys := []SeriesKey{{"A", "t"}, {"B", "t"}, {"C", "t"}, {"D", "t"}}
	panel, err := NewPanel(length, []string{"x", "y"}, keys)
	if err != nil {
		t.Fatal(err)
	}
	for s := range keys {
		for tm := 0; tm < length; tm++ {
			x := float64(s*s + tm%5)
			if tm%4 == 0 {
				x = 7 // 每 4 根有一个截面 x 为常数：与截距共线
			}
			panel.Set(0, s, tm, x)
			panel.Set(1, s, tm, float64(s+tm))
			panel.MarkPresent(s, tm)
		}
	}
	multi, err := factorexpr.Compile("outputs:\n  r1: cs_resid(y, x)\n  r2: cs_resid(y, x) * 2\n")
	if err != nil {
		t.Fatal(err)
	}
	single, err := factorexpr.Compile("output: ts_mean(cs_resid(y, x), 3)\n")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := factorexpr.Compile("output: cs_rank(x)\n")
	if err != nil {
		t.Fatal(err)
	}
	program, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
		{Key: "m", FactorID: "m", Factor: multi}, {Key: "s", FactorID: "s", Factor: single}, {Key: "p", FactorID: "p", Factor: plain}})
	if err != nil {
		t.Fatal(err)
	}
	for _, workers := range []int{1, 8} {
		result, err := Run(context.Background(), program, panel, Options{Start: 10, End: 29, Workers: workers})
		if err != nil {
			t.Fatal(err)
		}
		// 目标区间 [10, 29] 内 x 为常数的截面：12、16、20、24、28，共 5 个；ts_mean 向前需要的 8、9 两根不计。
		want := map[string]map[string]int{"m": {"cs_resid_singular": 5}, "s": {"cs_resid_singular": 5}}
		if len(result.Warnings) != len(want) || result.Warnings["m"]["cs_resid_singular"] != 5 || result.Warnings["s"]["cs_resid_singular"] != 5 {
			t.Fatalf("workers=%d warnings = %v, want %v", workers, result.Warnings, want)
		}
	}
	// 大面板真正走并行：各分块的计数合并后与单线程完全相同（-race 覆盖合并处的锁）。
	big := purityPanel(t, 64, 300, 5)
	for s := range big.Series() {
		for tm := 0; tm < 300; tm += 4 {
			big.Set(0, s, tm, 7)
		}
	}
	const start, end = 20, 299
	one, err := Run(context.Background(), program, big, Options{Start: start, End: end, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	parallel, err := Run(context.Background(), program, big, Options{Start: start, End: end, Workers: 8})
	if err != nil {
		t.Fatal(err)
	}
	if got := one.Warnings["m"]["cs_resid_singular"]; got != 140 {
		t.Fatalf("single-thread warnings = %v, want 140（70 个时刻 × 2 个 series_tag）", one.Warnings)
	}
	if fmt.Sprint(one.Warnings) != fmt.Sprint(parallel.Warnings) {
		t.Fatalf("warnings depend on workers: %v vs %v", one.Warnings, parallel.Warnings)
	}
	result, err := Run(context.Background(), program, panel, Options{Start: 13, End: 15})
	if err != nil {
		t.Fatal(err)
	}
	if result.Warnings != nil {
		t.Fatalf("no singular section in [13, 15], got %v", result.Warnings)
	}
}

// PresentOnly：列出的标的范围里，截面只用这一刻有源行的序列，没有源行的序列这一刻为 NaN；没列出的范围照旧。
func TestCrossPresentOnlyUniverse(t *testing.T) {
	panel := groupPanel(t) // venue:a 的 E 没有源行；D 有源行
	factor, err := factorexpr.Compile("output: cs_count(y > 0)\n")
	if err != nil {
		t.Fatal(err)
	}
	program, err := factorexpr.NewProgram([]factorexpr.ProgramInput{{FactorID: "c", Factor: factor, Universe: "observed"}})
	if err != nil {
		t.Fatal(err)
	}
	// E 的 y 改成有值：没有源行但有值（例如 delay 带过来的上一根）。
	s, _ := panel.SeriesIndex(SeriesKey{Subject: "E", Tag: "venue:a"})
	y, _ := panel.ColumnIndex("y")
	panel.Set(y, s, 0, 9)
	plain, err := Run(context.Background(), program, panel, Options{Start: 0, End: 0})
	if err != nil {
		t.Fatal(err)
	}
	present, err := Run(context.Background(), program, panel, Options{Start: 0, End: 0, PresentOnly: map[string]bool{"observed": true}})
	if err != nil {
		t.Fatal(err)
	}
	// venue:a 的 y：A 2、B NaN、C 1、D 4、E 9。不看源行时 E 计入（4 个），只看源行时不计入（3 个），E 自己为 NaN。
	expectCells(t, panel, plain, 0, "venue:a", map[string]float64{"A": 4, "E": 4})
	expectCells(t, panel, present, 0, "venue:a", map[string]float64{"A": 3, "D": 3, "E": math.NaN()})
}

// 同一程序内混用同一表达式的 current 与 observed（PresentOnly）因子，无论注册顺序如何，runtimeKey 不得错误合并两者的截面节点。
func TestCrossPresentOnlyDoesNotMergeWithCurrent(t *testing.T) {
	panel := groupPanel(t)
	sE, _ := panel.SeriesIndex(SeriesKey{Subject: "E", Tag: "venue:a"})
	yCol, _ := panel.ColumnIndex("y")
	// E 没有源行但列 y 有值（模拟 delay 带来的上一期值）。
	panel.Set(yCol, sE, 0, 9)

	fCur, err := factorexpr.Compile("output: cs_count(y > 0)\n")
	if err != nil {
		t.Fatal(err)
	}
	fObs, err := factorexpr.Compile("cross_section_history: observed\noutput: cs_count(y > 0)\n")
	if err != nil {
		t.Fatal(err)
	}

	orders := [][]factorexpr.ProgramInput{
		{
			{Key: "cur", FactorID: "cur", Factor: fCur, Universe: ""},
			{Key: "obs", FactorID: "obs", Factor: fObs, Universe: "observed"},
		},
		{
			{Key: "obs", FactorID: "obs", Factor: fObs, Universe: "observed"},
			{Key: "cur", FactorID: "cur", Factor: fCur, Universe: ""},
		},
	}
	for orderIdx, inputs := range orders {
		prog, err := factorexpr.NewProgram(inputs)
		if err != nil {
			t.Fatalf("order %d NewProgram: %v", orderIdx, err)
		}
		res, err := Run(context.Background(), prog, panel, Options{
			Start:       0,
			End:         0,
			Workers:     1,
			PresentOnly: map[string]bool{"observed": true},
		})
		if err != nil {
			t.Fatalf("order %d Run: %v", orderIdx, err)
		}
		curCol := columnByName(res, "cur")
		obsCol := columnByName(res, "obs")
		// cur 计入全部 4 条有效序列（含无源行的 E），obs 只计入有源行的 3 条（A/C/D），且 E 在 obs 下为 NaN。
		expectCells(t, panel, res, curCol, "venue:a", map[string]float64{"A": 4, "D": 4, "E": 4})
		expectCells(t, panel, res, obsCol, "venue:a", map[string]float64{"A": 3, "D": 3, "E": math.NaN()})

		// 即使调用方误把 "" 也塞入 PresentOnly，computeCross 与 runtimeKey 均只对非空 Universe 生效，不得合并。
		res2, err := Run(context.Background(), prog, panel, Options{
			Start:       0,
			End:         0,
			Workers:     1,
			PresentOnly: map[string]bool{"": true, "observed": true},
		})
		if err != nil {
			t.Fatalf("order %d Run(empty PresentOnly): %v", orderIdx, err)
		}
		expectCells(t, panel, res2, curCol, "venue:a", map[string]float64{"A": 4, "D": 4, "E": 4})
		expectCells(t, panel, res2, obsCol, "venue:a", map[string]float64{"A": 3, "D": 3, "E": math.NaN()})
	}
}

// M2b：内部缺期填充行（MarkFilled）在 observed 与 current 两种口径下均绝不进入截面样本：
//   - 逐行变换类（cs_rank/cs_zscore/cs_demean/cs_scale/cs_winsorize/cs_resid/gs_rank/gs_resid）在填充行输出 NaN；
//   - 聚合广播类（cs_ref/cs_mean/cs_median/cs_count/cs_sum/cs_corr 与 gs_mean/gs_count/gx_rank 等）仅用真实行计算统计量，
//     并将标量或同组统计量广播给填充行（若参考标的自身为填充行，cs_ref 返回 NaN 保持 Fail-Closed）。
func TestCrossFilledRowSplitBroadcastSemantics(t *testing.T) {
	keys := []SeriesKey{
		{"BTC", "t"}, {"ETH", "t"}, {"SOL", "t"}, {"GAP", "t"}, {"GAP_ORPHAN", "t"}, {"GAP_NANG", "t"},
	}
	panel, err := NewPanel(1, []string{"x", "y", "g"}, keys)
	if err != nil {
		t.Fatal(err)
	}
	setRow := func(subj string, x, y, g float64, filled bool) {
		s, _ := panel.SeriesIndex(SeriesKey{Subject: subj, Tag: "t"})
		panel.Set(0, s, 0, x)
		panel.Set(1, s, 0, y)
		panel.Set(2, s, 0, g)
		if filled {
			panel.MarkFilled(s, 0)
		} else {
			panel.MarkPresent(s, 0)
		}
	}
	// 真实行：BTC(10, 2, g=1), ETH(20, 4, g=1), SOL(30, 6, g=2)
	setRow("BTC", 10, 2, 1, false)
	setRow("ETH", 20, 4, 1, false)
	setRow("SOL", 30, 6, 2, false)
	// 内部填充行：故意放极大极值 9999，若被误计入截面会显著污染均值/排名/计数/回归。
	setRow("GAP", 9999, 9999, 1, true)
	setRow("GAP_ORPHAN", 8888, 8888, 99, true)       // 组 99 在真实行中不存在
	setRow("GAP_NANG", 7777, 7777, math.NaN(), true) // 分组键为 NaN

	exprs := map[string]string{
		"rank":     "cs_rank(x)",
		"zscore":   "cs_zscore(x)",
		"scale":    "cs_scale(x)",
		"winsor":   "cs_winsorize(x, 2)",
		"resid":    "cs_resid(y, x)",
		"grank":    "gs_rank(x, g)",
		"cmean":    "cs_mean(x)",
		"ccount":   "cs_count(x > 0)",
		"csum":     "cs_sum(x)",
		"cref_btc": `cs_ref(x, "BTC")`,
		"cref_gap": `cs_ref(x, "GAP")`,
		"gmean":    "gs_mean(x, g)",
		"gcount":   "gs_count(x > 0, g)",
		"gxrank":   "gx_rank(x, g)",
	}
	nan := math.NaN()
	for _, tc := range []struct {
		name        string
		universe    string
		presentOnly map[string]bool
	}{
		{name: "observed", universe: "observed", presentOnly: map[string]bool{"observed": true}},
		{name: "current", universe: "current", presentOnly: map[string]bool{"current": true}},
		{name: "raw_current_no_present_only", universe: "", presentOnly: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := make([]factorexpr.ProgramInput, 0, len(exprs))
			for id, expr := range exprs {
				f, err := factorexpr.Compile("output: " + expr + "\n")
				if err != nil {
					t.Fatalf("compile %s: %v", id, err)
				}
				inputs = append(inputs, factorexpr.ProgramInput{Key: id, FactorID: id, Factor: f, Universe: tc.universe})
			}
			prog, err := factorexpr.NewProgram(inputs)
			if err != nil {
				t.Fatal(err)
			}
			res, err := Run(context.Background(), prog, panel, Options{Start: 0, End: 0, Workers: 2, PresentOnly: tc.presentOnly})
			if err != nil {
				t.Fatal(err)
			}
			// 逐行变换类：仅 BTC/ETH/SOL 三条真实行参与，所有填充行输出 NaN。
			expectCells(t, panel, res, columnByName(res, "rank"), "t", map[string]float64{
				"BTC": 1.0 / 3, "ETH": 2.0 / 3, "SOL": 1.0, "GAP": nan, "GAP_ORPHAN": nan, "GAP_NANG": nan,
			})
			expectCells(t, panel, res, columnByName(res, "zscore"), "t", map[string]float64{
				"BTC": -1.0, "ETH": 0.0, "SOL": 1.0, "GAP": nan, "GAP_ORPHAN": nan, "GAP_NANG": nan,
			})
			expectCells(t, panel, res, columnByName(res, "scale"), "t", map[string]float64{
				"BTC": 10.0 / 60, "ETH": 20.0 / 60, "SOL": 30.0 / 60, "GAP": nan,
			})
			expectCells(t, panel, res, columnByName(res, "winsor"), "t", map[string]float64{
				"BTC": 10, "ETH": 20, "SOL": 30, "GAP": nan,
			})
			expectCells(t, panel, res, columnByName(res, "resid"), "t", map[string]float64{
				"BTC": 0, "ETH": 0, "SOL": 0, "GAP": nan,
			})
			expectCells(t, panel, res, columnByName(res, "grank"), "t", map[string]float64{
				"BTC": 0.5, "ETH": 1.0, "SOL": 1.0, "GAP": nan, "GAP_ORPHAN": nan, "GAP_NANG": nan,
			})
			// 全截面聚合广播类：仅由 BTC/ETH/SOL 算出（mean=20, count=3, sum=60），但仍广播写给填充行。
			expectCells(t, panel, res, columnByName(res, "cmean"), "t", map[string]float64{
				"BTC": 20, "ETH": 20, "SOL": 20, "GAP": 20, "GAP_ORPHAN": 20, "GAP_NANG": 20,
			})
			expectCells(t, panel, res, columnByName(res, "ccount"), "t", map[string]float64{
				"BTC": 3, "ETH": 3, "SOL": 3, "GAP": 3, "GAP_ORPHAN": 3, "GAP_NANG": 3,
			})
			expectCells(t, panel, res, columnByName(res, "csum"), "t", map[string]float64{
				"BTC": 60, "ETH": 60, "SOL": 60, "GAP": 60,
			})
			expectCells(t, panel, res, columnByName(res, "cref_btc"), "t", map[string]float64{
				"BTC": 10, "ETH": 10, "SOL": 10, "GAP": 10, "GAP_ORPHAN": 10, "GAP_NANG": 10,
			})
			// 参考标的自身为填充行：全截面 Fail-Closed 返回 NaN。
			expectCells(t, panel, res, columnByName(res, "cref_gap"), "t", map[string]float64{
				"BTC": nan, "ETH": nan, "SOL": nan, "GAP": nan, "GAP_ORPHAN": nan, "GAP_NANG": nan,
			})
			// 分组聚合广播类：仅真实行参与各组统计（g=1 均值 15/计数 2，g=2 均值 30/计数 1）；
			// GAP(g=1) 接收组 1 广播值，GAP_ORPHAN(g=99 无真实组) 与 GAP_NANG(g=NaN) 输出 NaN。
			expectCells(t, panel, res, columnByName(res, "gmean"), "t", map[string]float64{
				"BTC": 15, "ETH": 15, "SOL": 30, "GAP": 15, "GAP_ORPHAN": nan, "GAP_NANG": nan,
			})
			expectCells(t, panel, res, columnByName(res, "gcount"), "t", map[string]float64{
				"BTC": 2, "ETH": 2, "SOL": 1, "GAP": 2, "GAP_ORPHAN": nan, "GAP_NANG": nan,
			})
			expectCells(t, panel, res, columnByName(res, "gxrank"), "t", map[string]float64{
				"BTC": 0.5, "ETH": 0.5, "SOL": 1.0, "GAP": 0.5, "GAP_ORPHAN": nan, "GAP_NANG": nan,
			})
		})
	}
}

func TestFilledBarCrossSectionEdgeCases(t *testing.T) {
	nan := math.NaN()

	// 1. 全截面都是填充行（0 条真实行）：逐行与聚合广播全部输出 NaN。
	t.Run("all_filled_empty_samples", func(t *testing.T) {
		p, err := NewPanel(1, []string{"x", "g"}, []SeriesKey{{"A", "t"}, {"B", "t"}})
		if err != nil {
			t.Fatal(err)
		}
		for i, v := range []float64{10, 20} {
			p.Set(0, i, 0, v)
			p.Set(1, i, 0, 1)
			p.MarkPresent(i, 0)
			p.MarkFilled(i, 0)
		}
		fMean, err := factorexpr.Compile("output: cs_mean(x)\n")
		if err != nil {
			t.Fatal(err)
		}
		fGMean, err := factorexpr.Compile("output: gs_mean(x, g)\n")
		if err != nil {
			t.Fatal(err)
		}
		prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
			{Key: "m", FactorID: "m", Factor: fMean, Universe: "observed"},
			{Key: "gm", FactorID: "gm", Factor: fGMean, Universe: "observed"},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := Run(context.Background(), prog, p, Options{Start: 0, End: 0, PresentOnly: map[string]bool{"observed": true}})
		if err != nil {
			t.Fatal(err)
		}
		expectCells(t, p, res, columnByName(res, "m"), "t", map[string]float64{"A": nan, "B": nan})
		expectCells(t, p, res, columnByName(res, "gm"), "t", map[string]float64{"A": nan, "B": nan})
	})

	// 2. 全部真实行值为 NaN，仅填充行有有限值 -> 广播算子仍应输出 NaN（填充行绝不充当样本）。
	t.Run("real_all_nan_filled_finite", func(t *testing.T) {
		p, err := NewPanel(1, []string{"x"}, []SeriesKey{{"REAL", "t"}, {"FILL", "t"}})
		if err != nil {
			t.Fatal(err)
		}
		p.Set(0, 0, 0, nan)
		p.MarkPresent(0, 0)
		p.Set(0, 1, 0, 999)
		p.MarkPresent(1, 0)
		p.MarkFilled(1, 0)
		fMean, err := factorexpr.Compile("output: cs_mean(x)\n")
		if err != nil {
			t.Fatal(err)
		}
		prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
			{Key: "m", FactorID: "m", Factor: fMean, Universe: "observed"},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := Run(context.Background(), prog, p, Options{Start: 0, End: 0, PresentOnly: map[string]bool{"observed": true}})
		if err != nil {
			t.Fatal(err)
		}
		expectCells(t, p, res, columnByName(res, "m"), "t", map[string]float64{"REAL": nan, "FILL": nan})
	})

	// 3. 恰好 1000 个真实分组 + 1 条填充行带第 1001 个分组键：
	//    填充行不计入有效分组数，不得误触发 gs_too_many_groups；填充行因无对应真实组输出 NaN。
	t.Run("filled_1001st_group_does_not_trigger_limit", func(t *testing.T) {
		keys := make([]SeriesKey, 0, 1001)
		for i := 0; i < 1000; i++ {
			keys = append(keys, SeriesKey{Subject: fmt.Sprintf("S%04d", i), Tag: "t"})
		}
		keys = append(keys, SeriesKey{Subject: "FILL_EXTRA", Tag: "t"})
		p, err := NewPanel(1, []string{"x", "g"}, keys)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 1000; i++ {
			s, _ := p.SeriesIndex(SeriesKey{Subject: fmt.Sprintf("S%04d", i), Tag: "t"})
			p.Set(0, s, 0, float64(i+1))
			p.Set(1, s, 0, float64(i+1))
			p.MarkPresent(s, 0)
		}
		sFill, _ := p.SeriesIndex(SeriesKey{Subject: "FILL_EXTRA", Tag: "t"})
		p.Set(0, sFill, 0, 9999)
		p.Set(1, sFill, 0, 1001)
		p.MarkPresent(sFill, 0)
		p.MarkFilled(sFill, 0)
		fGMean, err := factorexpr.Compile("output: gs_mean(x, g)\n")
		if err != nil {
			t.Fatal(err)
		}
		prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
			{Key: "gm", FactorID: "gm", Factor: fGMean, Universe: "observed"},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := Run(context.Background(), prog, p, Options{Start: 0, End: 0, Workers: 4, PresentOnly: map[string]bool{"observed": true}})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Warnings["gm"]) != 0 {
			t.Fatalf("填充行孤立分组不应触发 gs_too_many_groups，实际告警：%v", res.Warnings["gm"])
		}
		expectCells(t, p, res, columnByName(res, "gm"), "t", map[string]float64{
			"S0000":      1,
			"S0999":      1000,
			"FILL_EXTRA": nan,
		})
	})
}
