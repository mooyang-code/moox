package factorexpr_test

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
)

// 本文件是 WorldQuant BRAIN 经典因子写法的跨类别回归验收集（共 18 条），
// 对应 skills/moox/references/factor-dsl.md 第 11 节：
//   - 价量反转与衰减（01–04）
//   - 成交量动量、双周期比值与截面去极值配方（05–07）
//   - 基本面 CapEx/cap、营业利润率增速（替代缺营业成本科目的毛利率）+ 杠杆动态分桶、组内去极值配方与行业轮动（08–11）
//   - 多元正交残差 cs_resid / 行业+市值正交 gs_resid（12–13）
//   - 窗口内事件记忆 days_from_last_change 与条件持仓 trade_when（14–15）
//   - 双序列滚动回归 Beta 与特质残差（16–17）
//   - 时序套截面持续性与复合 Alpha（18）
//
// 明确不在 MooX 因子表达式范围内的 WorldQuant BRAIN 能力：
//   - 数据源缺口（字段名本身属于源数据集范围，不在编译期阻断）：
//     1. 期权隐含波动率（implied_volatility_* 等）：当前无期权数据源；
//     2. 社交媒体/新闻情绪字段（scl12_*、nws_* 等）：当前无社媒/情绪数据源；
//     3. 融券/借券成本（short_interest、borrow_fee 等）：当前无融券数据源；
//     4. 营业成本/毛利（gross_profit）：当前 A 股财务科目不含营业成本，用营业利润率替代；
//   - 未内置的专有算子（由 TestBrainOutOfScopeBoundaries 断言编译期返回「未知的函数」）：
//     5. 三维嵌套数组算子（vec_avg、vec_sum、vec_max、vec_stddev 等）：MooX 保持二维标量列架构，
//        事件型数据（如公司公告 notice_count / notice_g1~g4）统一在采集层聚合为标量列；
//     6. 跨期持仓状态截断算子 hump(x, h)：MooX 因子层保持无跨期状态纯函数，换手抑制收口在策略层
//        （buffer / hold / holding 及回放 rebalance_threshold）与交易层（rebalance_threshold_mode / rebalance_threshold_ratio）。

// brainRecipe 描述一条 BRAIN 等价配方的编译与元数据契约。
type brainRecipe struct {
	id                 string
	category           string
	brainExpr          string
	spec               string
	wantType           factorexpr.FactorType
	wantLookback       int
	wantCrossPoints    int
	wantInputs         []string
	wantOutputCount    int
	verifyCrossSection bool
}

func compileBrainRecipe(t *testing.T, r brainRecipe) (*factorexpr.Factor, *factorexpr.Program) {
	t.Helper()
	f, err := factorexpr.Compile(r.spec)
	if err != nil {
		t.Fatalf("[%s] compile failed: %v\nspec:\n%s", r.id, err, r.spec)
	}
	if f.Type != r.wantType {
		t.Errorf("[%s] type = %s, want %s", r.id, f.Type, r.wantType)
	}
	if f.Lookback != r.wantLookback {
		t.Errorf("[%s] lookback = %d, want %d", r.id, f.Lookback, r.wantLookback)
	}
	if r.verifyCrossSection && f.CrossSectionPoints() != r.wantCrossPoints {
		t.Errorf("[%s] cross_section_points = %d, want %d", r.id, f.CrossSectionPoints(), r.wantCrossPoints)
	}
	wantOutCount := r.wantOutputCount
	if wantOutCount == 0 {
		wantOutCount = 1
	}
	if len(f.Outputs) != wantOutCount {
		t.Errorf("[%s] output count = %d, want %d", r.id, len(f.Outputs), wantOutCount)
	}
	if len(r.wantInputs) > 0 {
		wantSorted := append([]string(nil), r.wantInputs...)
		sort.Strings(wantSorted)
		if len(f.InputColumns) != len(wantSorted) {
			t.Errorf("[%s] inputs = %v, want %v", r.id, f.InputColumns, wantSorted)
		} else {
			for i := range wantSorted {
				if f.InputColumns[i] != wantSorted[i] {
					t.Errorf("[%s] inputs = %v, want %v", r.id, f.InputColumns, wantSorted)
					break
				}
			}
		}
	}
	prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{{
		Key:      r.id,
		FactorID: r.id,
		Factor:   f,
	}})
	if err != nil {
		t.Fatalf("[%s] NewProgram failed: %v", r.id, err)
	}
	return f, prog
}

func runBrainProgram(t *testing.T, prog *factorexpr.Program, panel *exec.Panel, start, end int) *exec.Result {
	t.Helper()
	res, err := exec.Run(context.Background(), prog, panel, exec.Options{
		Start:   start,
		End:     end,
		Workers: 2,
	})
	if err != nil {
		t.Fatalf("exec.Run failed: %v", err)
	}
	return res
}

func assertNearOrNaN(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.IsNaN(want) {
		if !math.IsNaN(got) {
			t.Fatalf("%s = %.15g, want NaN", label, got)
		}
		return
	}
	if math.IsNaN(got) {
		t.Fatalf("%s = NaN, want %.15g", label, want)
	}
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %.15g, want %.15g (diff=%.3e > tol=%.3e)", label, got, want, math.Abs(got-want), tol)
	}
}

func colIndexByName(t *testing.T, res *exec.Result, name string) int {
	t.Helper()
	for i, c := range res.Columns {
		if c.Name == name {
			return i
		}
	}
	t.Fatalf("output column %q not found", name)
	return -1
}

// --- 独立参考统计函数（仅测试使用，与引擎内部 ops 实现独立） ---

func refCrossRank(vals []float64) []float64 {
	out := make([]float64, len(vals))
	for i := range out {
		out[i] = math.NaN()
	}
	var idx []int
	for i, v := range vals {
		if !math.IsNaN(v) {
			idx = append(idx, i)
		}
	}
	n := len(idx)
	if n == 0 {
		return out
	}
	sort.SliceStable(idx, func(a, b int) bool { return vals[idx[a]] < vals[idx[b]] })
	for i := 0; i < n; {
		j := i
		for j+1 < n && vals[idx[j+1]] == vals[idx[i]] {
			j++
		}
		avgRank := float64(i+1+j+1) / 2.0
		for k := i; k <= j; k++ {
			out[idx[k]] = avgRank / float64(n)
		}
		i = j + 1
	}
	return out
}

func refMeanStd(vals []float64) (mean, sd float64, count int) {
	var valid []float64
	for _, v := range vals {
		if !math.IsNaN(v) {
			valid = append(valid, v)
		}
	}
	count = len(valid)
	if count == 0 {
		return math.NaN(), math.NaN(), 0
	}
	sum := 0.0
	for _, v := range valid {
		sum += v
	}
	mean = sum / float64(count)
	if count < 2 {
		return mean, math.NaN(), count
	}
	ss := 0.0
	for _, v := range valid {
		d := v - mean
		ss += d * d
	}
	sd = math.Sqrt(ss / float64(count-1))
	return mean, sd, count
}

func refTsRank(w []float64) float64 {
	for _, v := range w {
		if math.IsNaN(v) {
			return math.NaN()
		}
	}
	cur := w[len(w)-1]
	less, eq := 0, 0
	for _, v := range w {
		if v < cur {
			less++
		} else if v == cur {
			eq++
		}
	}
	return (float64(less) + float64(eq+1)/2.0) / float64(len(w))
}

func refTsMean(w []float64) float64 {
	sum := 0.0
	for _, v := range w {
		if math.IsNaN(v) {
			return math.NaN()
		}
		sum += v
	}
	return sum / float64(len(w))
}

func refTsStd(w []float64) float64 {
	m := refTsMean(w)
	if math.IsNaN(m) || len(w) < 2 {
		return math.NaN()
	}
	ss := 0.0
	for _, v := range w {
		d := v - m
		ss += d * d
	}
	return math.Sqrt(ss / float64(len(w)-1))
}

func refTsCorr(x, y []float64) float64 {
	mx, my := refTsMean(x), refTsMean(y)
	if math.IsNaN(mx) || math.IsNaN(my) {
		return math.NaN()
	}
	sxy, sxx, syy := 0.0, 0.0, 0.0
	for i := range x {
		dx, dy := x[i]-mx, y[i]-my
		sxy += dx * dy
		sxx += dx * dx
		syy += dy * dy
	}
	if sxx == 0 || syy == 0 {
		return math.NaN()
	}
	return sxy / math.Sqrt(sxx*syy)
}

func refTsDecayLinear(w []float64) float64 {
	num, den := 0.0, 0.0
	for i, v := range w {
		if math.IsNaN(v) {
			return math.NaN()
		}
		wt := float64(i + 1)
		num += wt * v
		den += wt
	}
	return num / den
}

func refGroupDemean(vals, groups []float64) []float64 {
	out := make([]float64, len(vals))
	for i := range out {
		out[i] = math.NaN()
	}
	buckets := map[float64][]int{}
	for i, g := range groups {
		if math.IsNaN(g) {
			continue
		}
		buckets[g] = append(buckets[g], i)
	}
	for _, rows := range buckets {
		sum, cnt := 0.0, 0
		for _, i := range rows {
			if !math.IsNaN(vals[i]) {
				sum += vals[i]
				cnt++
			}
		}
		if cnt == 0 {
			continue
		}
		m := sum / float64(cnt)
		for _, i := range rows {
			if !math.IsNaN(vals[i]) {
				out[i] = vals[i] - m
			}
		}
	}
	return out
}

func refGroupZscore(vals, groups []float64) []float64 {
	out := make([]float64, len(vals))
	for i := range out {
		out[i] = math.NaN()
	}
	buckets := map[float64][]int{}
	for i, g := range groups {
		if math.IsNaN(g) {
			continue
		}
		buckets[g] = append(buckets[g], i)
	}
	for _, rows := range buckets {
		sub := make([]float64, len(rows))
		for k, i := range rows {
			sub[k] = vals[i]
		}
		m, sd, cnt := refMeanStd(sub)
		if cnt < 2 || math.IsNaN(sd) || sd == 0 {
			continue
		}
		for _, i := range rows {
			if !math.IsNaN(vals[i]) {
				out[i] = (vals[i] - m) / sd
			}
		}
	}
	return out
}

func refOLS3(y, x1, x2 []float64) []float64 {
	// 独立求解 3x3 正规方程（截距 + x1 + x2），用于校验 cs_resid。
	out := make([]float64, len(y))
	for i := range out {
		out[i] = math.NaN()
	}
	var idx []int
	for i := range y {
		if !math.IsNaN(y[i]) && !math.IsNaN(x1[i]) && !math.IsNaN(x2[i]) {
			idx = append(idx, i)
		}
	}
	if len(idx) <= 3 {
		return out
	}
	var a [3][4]float64
	for _, i := range idx {
		row := [3]float64{1, x1[i], x2[i]}
		for r := 0; r < 3; r++ {
			for c := 0; c < 3; c++ {
				a[r][c] += row[r] * row[c]
			}
			a[r][3] += row[r] * y[i]
		}
	}
	// 高斯消元（主元选择）。
	for col := 0; col < 3; col++ {
		piv := col
		for r := col + 1; r < 3; r++ {
			if math.Abs(a[r][col]) > math.Abs(a[piv][col]) {
				piv = r
			}
		}
		a[col], a[piv] = a[piv], a[col]
		if math.Abs(a[col][col]) < 1e-14 {
			return out
		}
		for r := col + 1; r < 3; r++ {
			f := a[r][col] / a[col][col]
			for c := col; c < 4; c++ {
				a[r][c] -= f * a[col][c]
			}
		}
	}
	var beta [3]float64
	for r := 2; r >= 0; r-- {
		s := a[r][3]
		for c := r + 1; c < 3; c++ {
			s -= a[r][c] * beta[c]
		}
		beta[r] = s / a[r][r]
	}
	for _, i := range idx {
		out[i] = y[i] - (beta[0] + beta[1]*x1[i] + beta[2]*x2[i])
	}
	return out
}

func makeKeys(subjects ...string) []exec.SeriesKey {
	keys := make([]exec.SeriesKey, len(subjects))
	for i, s := range subjects {
		keys[i] = exec.SeriesKey{Subject: s, Tag: "main"}
	}
	return keys
}

func buildTestPanel(t *testing.T, length int, cols []string, subjects []string, fill func(sIdx int, subject string, tm int) map[string]float64) *exec.Panel {
	t.Helper()
	keys := makeKeys(subjects...)
	panel, err := exec.NewPanel(length, cols, keys)
	if err != nil {
		t.Fatalf("NewPanel: %v", err)
	}
	for _, key := range panel.Series() {
		s, _ := panel.SeriesIndex(key)
		for tm := 0; tm < length; tm++ {
			row := fill(s, key.Subject, tm)
			for colName, val := range row {
				c, ok := panel.ColumnIndex(colName)
				if !ok {
					t.Fatalf("unknown col %q", colName)
				}
				panel.Set(c, s, tm, val)
			}
			panel.MarkPresent(s, tm)
		}
	}
	return panel
}

// TestBrainRecipesAcceptanceSuite 验证 18 条跨类别 WorldQuant BRAIN 经典配方在 MooX DSL 中
// 均可编译、可运行，并且数值结果与独立参考实现逐点一致。
func TestBrainRecipesAcceptanceSuite(t *testing.T) {
	const tol = 1e-12
	const olsTol = 1e-10

	// 01. 价量反转 + 行业中性化：group_neutralize(-ts_rank(returns, 5), industry)
	t.Run("01_price_volume_reversal_industry_neutral", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_01_rev_ind",
			category:           "价量反转",
			brainExpr:          "group_neutralize(-ts_rank(returns, 5), industry)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       6,
			wantCrossPoints:    1,
			wantInputs:         []string{"adj_factor", "close", "sw_l1"},
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
  ret: pct_change(adj_close, 1)
output: gs_demean(-ts_rank(ret, 5), sw_l1)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05", "S06", "S07"}
		groups := []float64{10, 10, 10, 20, 20, 20, math.NaN()}
		const length = 15
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "sw_l1"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			adj := 1.0
			if s == 1 && tm >= 7 {
				adj = 2.0 // 验证复权连续性
			}
			adjPx := 10.0 + float64(s)*1.7 + 0.35*math.Sin(float64(tm*2+s*3)) + 0.08*float64(tm)
			return map[string]float64{
				"close":      adjPx / adj,
				"adj_factor": adj,
				"sw_l1":      groups[s],
			}
		})
		res := runBrainProgram(t, prog, panel, 6, length-1)
		cClose, _ := panel.ColumnIndex("close")
		cAdj, _ := panel.ColumnIndex("adj_factor")
		for tm := 6; tm < length; tm++ {
			raw := make([]float64, len(subjects))
			for s := range subjects {
				rets := make([]float64, 5)
				for k := 0; k < 5; k++ {
					ti := tm - 4 + k
					p0 := panel.Value(cClose, s, ti-1) * panel.Value(cAdj, s, ti-1)
					p1 := panel.Value(cClose, s, ti) * panel.Value(cAdj, s, ti)
					rets[k] = p1/p0 - 1
				}
				raw[s] = -refTsRank(rets)
			}
			want := refGroupDemean(raw, groups)
			sum10, sum20 := 0.0, 0.0
			for s := range subjects {
				got := res.Value(0, s, tm)
				assertNearOrNaN(t, subjects[s], got, want[s], tol)
				if groups[s] == 10 {
					sum10 += got
				} else if groups[s] == 20 {
					sum20 += got
				}
			}
			assertNearOrNaN(t, "group10 sum", sum10, 0, tol)
			assertNearOrNaN(t, "group20 sum", sum20, 0, tol)
		}
	})

	// 02. VWAP 偏离线性衰减 + 市场中性 1x 缩放：scale(demean(ts_decay_linear(rank((vwap - close) / close), 10)))
	t.Run("02_vwap_close_reversal_decay_scale", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_02_vwap_decay",
			category:           "价量反转",
			brainExpr:          "scale(demean(ts_decay_linear(rank((vwap - close) / close), 10)))",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       10,
			wantCrossPoints:    12, // ts_decay_linear 内层 cs_rank 需 10 个截面 + 外层 cs_demean 1 + cs_scale 1
			wantInputs:         []string{"close", "quote_volume", "volume"},
			verifyCrossSection: true,
			spec: `let:
  vwap: quote_volume / volume
  raw: cs_rank((vwap - close) / close)
  decayed: ts_decay_linear(raw, 10)
output: cs_scale(cs_demean(decayed))
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05", "S06"}
		const length = 24
		panel := buildTestPanel(t, length, []string{"close", "volume", "quote_volume"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			c := 20.0 + float64(s)*3.1 + 0.5*math.Cos(float64(tm+s*2))
			vol := 1000.0 + float64((s+1)*137+tm*19)
			// 制造 S06（下标 5）在 tm=12 零成交，验证除以 0 得 NaN 且在 tm=12..21 共 10 根严格传播、tm=22 起恢复正常值。
			if s == 5 && tm == 12 {
				vol = 0
			}
			vwap := c * (1.0 + 0.01*math.Sin(float64(tm*3+s*5)))
			return map[string]float64{
				"close":        c,
				"volume":       vol,
				"quote_volume": vwap * vol,
			}
		})
		res := runBrainProgram(t, prog, panel, 10, length-1)
		cClose, _ := panel.ColumnIndex("close")
		cVol, _ := panel.ColumnIndex("volume")
		cQVol, _ := panel.ColumnIndex("quote_volume")
		// 预先计算每期 cs_rank((vwap - close) / close)
		ranks := make([][]float64, length)
		for tm := 0; tm < length; tm++ {
			vals := make([]float64, len(subjects))
			for s := range subjects {
				v := panel.Value(cVol, s, tm)
				if v == 0 {
					vals[s] = math.NaN()
				} else {
					cl := panel.Value(cClose, s, tm)
					vals[s] = (panel.Value(cQVol, s, tm)/v - cl) / cl
				}
			}
			ranks[tm] = refCrossRank(vals)
		}
		for tm := 10; tm < length; tm++ {
			decayed := make([]float64, len(subjects))
			for s := range subjects {
				w := make([]float64, 10)
				for k := 0; k < 10; k++ {
					w[k] = ranks[tm-9+k][s]
				}
				decayed[s] = refTsDecayLinear(w)
			}
			m, _, _ := refMeanStd(decayed)
			absSum := 0.0
			for _, v := range decayed {
				if !math.IsNaN(v) {
					absSum += math.Abs(v - m)
				}
			}
			gotSum, gotAbsSum := 0.0, 0.0
			for s := range subjects {
				want := math.NaN()
				if !math.IsNaN(decayed[s]) && absSum > 0 {
					want = (decayed[s] - m) / absSum
				}
				got := res.Value(0, s, tm)
				assertNearOrNaN(t, subjects[s], got, want, tol)
				if !math.IsNaN(got) {
					gotSum += got
					gotAbsSum += math.Abs(got)
				}
			}
			assertNearOrNaN(t, "market neutral sum", gotSum, 0, tol)
			assertNearOrNaN(t, "1x gross scale", gotAbsSum, 1, tol)
			if tm >= 12 && tm <= 21 {
				if !math.IsNaN(res.Value(0, 5, tm)) {
					t.Fatalf("tm=%d S06 should be NaN due to zero volume at tm=12", tm)
				}
			} else if tm >= 22 {
				if math.IsNaN(res.Value(0, 5, tm)) {
					t.Fatalf("tm=%d S06 should recover finite value after 10-bar window passes tm=12", tm)
				}
			}
		}
	})

	// 03. 日内振幅符号幂反转：rank(signed_power((close - open) / (high - low), 0.5))
	t.Run("03_signed_power_intraday_bar", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_03_signed_pow",
			category:           "价量反转",
			brainExpr:          "rank(signed_power((close - open) / (high - low), 0.5))",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       1,
			wantCrossPoints:    1,
			wantInputs:         []string{"close", "high", "low", "open"},
			verifyCrossSection: true,
			spec:               "output: cs_rank(signed_power((close - open) / (high - low), 0.5))\n",
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05"}
		// S05（rows[4]）设为涨停一字板（high == low），验证不产生 Inf 且不计入截面排名分母。
		rows := [][4]float64{
			{10.0, 11.0, 9.0, 10.5},  // +0.25 -> +0.5
			{10.0, 11.0, 9.0, 9.5},   // -0.25 -> -0.5
			{10.0, 12.0, 10.0, 10.0}, // 0.0   -> 0.0
			{10.0, 11.0, 9.0, 11.0},  // +0.5  -> +sqrt(0.5)
			{10.0, 10.0, 10.0, 10.0}, // high==low -> NaN
		}
		panel := buildTestPanel(t, 1, []string{"open", "high", "low", "close"}, subjects, func(s int, _ string, _ int) map[string]float64 {
			return map[string]float64{"open": rows[s][0], "high": rows[s][1], "low": rows[s][2], "close": rows[s][3]}
		})
		res := runBrainProgram(t, prog, panel, 0, 0)
		// 有效值排序：S02(-0.5) < S03(0) < S01(+0.5) < S04(+sqrt(0.5))，有效数=4
		want := []float64{0.75, 0.25, 0.5, 1.0, math.NaN()}
		for s := range subjects {
			assertNearOrNaN(t, subjects[s], res.Value(0, s, 0), want[s], tol)
		}
	})

	// 04. 价量秩背离相关系数：-rank(ts_corr(rank(close), rank(volume), 10))
	t.Run("04_price_volume_corr_divergence", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_04_pv_corr",
			category:           "价量反转",
			brainExpr:          "-rank(ts_corr(rank(close), rank(volume), 10))",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       10,
			wantCrossPoints:    21, // 两个内层 cs_rank 各需 10 个截面 + 外层 cs_rank 1 个截面
			wantInputs:         []string{"adj_factor", "close", "volume"},
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
output: -cs_rank(ts_corr(cs_rank(adj_close), cs_rank(volume), 10))
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05", "S06"}
		const length = 16
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "volume"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			// 让 S06（下标 5）始终最高价、最高量（秩恒为 1），触发 ts_corr 零方差返回 NaN。
			if s == 5 {
				return map[string]float64{"close": 1000.0, "adj_factor": 1.0, "volume": 1e9}
			}
			// 使用非周期对齐频率，确保各标的窗口相关系数间距远大于浮点舍入误差，避免跨架构（ARM64 FMA / AMD64）秩次抖动。
			px := 10.0 + 3.0*math.Sin(float64(tm)*1.7+float64(s)*2.3) + float64(s)*0.37
			vol := 500.0 + 200.0*math.Cos(float64(tm)*2.9-float64(s)*1.9) + float64(s)*23.0
			return map[string]float64{"close": px, "adj_factor": 1.0, "volume": vol}
		})
		res := runBrainProgram(t, prog, panel, 9, length-1)
		cClose, _ := panel.ColumnIndex("close")
		cVol, _ := panel.ColumnIndex("volume")
		rP := make([][]float64, length)
		rV := make([][]float64, length)
		for tm := 0; tm < length; tm++ {
			pv, vv := make([]float64, len(subjects)), make([]float64, len(subjects))
			for s := range subjects {
				pv[s], vv[s] = panel.Value(cClose, s, tm), panel.Value(cVol, s, tm)
			}
			rP[tm], rV[tm] = refCrossRank(pv), refCrossRank(vv)
		}
		for tm := 9; tm < length; tm++ {
			corrs := make([]float64, len(subjects))
			for s := range subjects {
				xw, yw := make([]float64, 10), make([]float64, 10)
				for k := 0; k < 10; k++ {
					xw[k], yw[k] = rP[tm-9+k][s], rV[tm-9+k][s]
				}
				corrs[s] = refTsCorr(xw, yw)
			}
			rk := refCrossRank(corrs)
			for s := range subjects {
				assertNearOrNaN(t, subjects[s], res.Value(0, s, tm), -rk[s], tol)
			}
			if !math.IsNaN(res.Value(0, 5, tm)) {
				t.Fatalf("tm=%d constant-rank subject S06 should yield NaN", tm)
			}
		}
	})

	// 05. 成交量动量：rank(ts_mean(volume, 5) / ts_mean(volume, 20)) * sign(delta(close, 5))
	t.Run("05_volume_momentum_direction", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_05_vol_mom",
			category:           "成交量动量",
			brainExpr:          "rank(ts_mean(volume, 5) / ts_mean(volume, 20)) * sign(delta(close, 5))",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       20,
			wantCrossPoints:    1,
			wantInputs:         []string{"adj_factor", "close", "volume"},
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
output: cs_rank(ts_mean(volume, 5) / ts_mean(volume, 20)) * sign(delta(adj_close, 5))
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05"}
		const length = 25
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "volume"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			px := 10.0 + float64(tm)*(float64(s)-2.0)*0.15 // S03 恒为 10（delta=0 -> sign=0）
			vol := 100.0 + float64(tm*tm)*(float64(s)+1.0)
			return map[string]float64{"close": px, "adj_factor": 1.0, "volume": vol}
		})
		res := runBrainProgram(t, prog, panel, 19, length-1)
		cClose, _ := panel.ColumnIndex("close")
		cVol, _ := panel.ColumnIndex("volume")
		for tm := 19; tm < length; tm++ {
			ratios := make([]float64, len(subjects))
			signs := make([]float64, len(subjects))
			for s := range subjects {
				w5, w20 := make([]float64, 5), make([]float64, 20)
				for k := 0; k < 5; k++ {
					w5[k] = panel.Value(cVol, s, tm-4+k)
				}
				for k := 0; k < 20; k++ {
					w20[k] = panel.Value(cVol, s, tm-19+k)
				}
				ratios[s] = refTsMean(w5) / refTsMean(w20)
				d := panel.Value(cClose, s, tm) - panel.Value(cClose, s, tm-5)
				switch {
				case d > 0:
					signs[s] = 1
				case d < 0:
					signs[s] = -1
				default:
					signs[s] = 0
				}
			}
			rk := refCrossRank(ratios)
			for s := range subjects {
				assertNearOrNaN(t, subjects[s], res.Value(0, s, tm), rk[s]*signs[s], tol)
			}
			assertNearOrNaN(t, "flat price zero sign", res.Value(0, 2, tm), 0, tol)
		}
	})

	// 06. 双周期 ts_mean 比值 + 截面 winsorize 等价配方 + zscore：
	//     zscore(winsorize(ts_mean(close, 5) / ts_mean(close, 20), std=3))
	t.Run("06_dual_ts_mean_ratio_cs_winsorize_recipe", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_06_ma_ratio_win",
			category:           "双周期比值与去极值",
			brainExpr:          "zscore(winsorize(ts_mean(close, 5) / ts_mean(close, 20), std=3))",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       20,
			wantCrossPoints:    3, // cs_mean + cs_std + cs_zscore
			wantInputs:         []string{"adj_factor", "close"},
			wantOutputCount:    2,
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
  ratio: ts_mean(adj_close, 5) / ts_mean(adj_close, 20)
  mu: cs_mean(ratio)
  sd: fill_nan(cs_std(ratio), 0)
  win: where(is_nan(ratio), nan, where(sd > 0, clip(ratio, mu - 3 * sd, mu + 3 * sd), ratio))
outputs:
  winsorized: win
  score: cs_zscore(win)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		// 构造 15 只标的，让最后 1 只在末尾 5 期暴涨 20 倍，使得 ratio 超过 mu + 3*sd，
		// 明确验证去极值截断真实触发。
		subjects := make([]string, 15)
		for i := range subjects {
			subjects[i] = string([]byte{'A', byte('A' + i)})
		}
		const length = 22
		panel := buildTestPanel(t, length, []string{"close", "adj_factor"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			px := 10.0 + float64(s)*0.2 + 0.05*float64(tm)
			if s == 14 && tm >= 17 {
				px *= 20.0 // 极端暴涨离群值
			}
			return map[string]float64{"close": px, "adj_factor": 1.0}
		})
		res := runBrainProgram(t, prog, panel, 21, 21)
		cClose, _ := panel.ColumnIndex("close")
		ratios := make([]float64, len(subjects))
		for s := range subjects {
			w5, w20 := make([]float64, 5), make([]float64, 20)
			for k := 0; k < 5; k++ {
				w5[k] = panel.Value(cClose, s, 21-4+k)
			}
			for k := 0; k < 20; k++ {
				w20[k] = panel.Value(cClose, s, 21-19+k)
			}
			ratios[s] = refTsMean(w5) / refTsMean(w20)
		}
		mu, sd, _ := refMeanStd(ratios)
		if !(ratios[14] > mu+3*sd) {
			t.Fatalf("test setup error: outlier ratio %.4f did not exceed mu+3*sd %.4f", ratios[14], mu+3*sd)
		}
		winRef := make([]float64, len(subjects))
		for s, v := range ratios {
			winRef[s] = math.Min(math.Max(v, mu-3*sd), mu+3*sd)
		}
		wMu, wSd, _ := refMeanStd(winRef)
		colWin := colIndexByName(t, res, "winsorized")
		colScore := colIndexByName(t, res, "score")
		for s := range subjects {
			assertNearOrNaN(t, subjects[s]+" win", res.Value(colWin, s, 21), winRef[s], tol)
			assertNearOrNaN(t, subjects[s]+" score", res.Value(colScore, s, 21), (winRef[s]-wMu)/wSd, tol)
		}

		// 额外边界 1：单样本截面（cs_std == NaN）原样保留 x，zscore 返回 NaN。
		degPanel := buildTestPanel(t, 20, []string{"close", "adj_factor"}, []string{"ONLY"}, func(_ int, _ string, _ int) map[string]float64 {
			return map[string]float64{"close": 12.5, "adj_factor": 1.0}
		})
		degRes := runBrainProgram(t, prog, degPanel, 19, 19)
		assertNearOrNaN(t, "single-subject winsorized", degRes.Value(colWin, 0, 19), 1.0, tol)
		assertNearOrNaN(t, "single-subject zscore", degRes.Value(colScore, 0, 19), math.NaN(), tol)

		// 额外边界 2：多标的常值截面（cs_std == 0）加 1 只 NaN 标的——有效标的原样保留 x，NaN 保持 NaN 不污染其他标的。
		constPanel := buildTestPanel(t, 20, []string{"close", "adj_factor"}, []string{"C1", "C2", "C3", "CNAN"}, func(s int, _ string, _ int) map[string]float64 {
			if s == 3 {
				return map[string]float64{"close": math.NaN(), "adj_factor": 1.0}
			}
			return map[string]float64{"close": 15.0, "adj_factor": 1.0}
		})
		constRes := runBrainProgram(t, prog, constPanel, 19, 19)
		for s := 0; s < 3; s++ {
			assertNearOrNaN(t, "const-section winsorized", constRes.Value(colWin, s, 19), 1.0, tol)
			assertNearOrNaN(t, "const-section zscore", constRes.Value(colScore, s, 19), math.NaN(), tol)
		}
		assertNearOrNaN(t, "const-section NaN winsorized", constRes.Value(colWin, 3, 19), math.NaN(), tol)
		assertNearOrNaN(t, "const-section NaN zscore", constRes.Value(colScore, 3, 19), math.NaN(), tol)
	})

	// 07. 波动率调整动量：group_zscore(ts_sum(returns, 20) / ts_std(returns, 20), industry)
	t.Run("07_vol_adjusted_momentum_group_zscore", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_07_vol_mom",
			category:           "动量与波动率",
			brainExpr:          "group_zscore(ts_sum(returns, 20) / ts_std(returns, 20), industry)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       21,
			wantCrossPoints:    1,
			wantInputs:         []string{"adj_factor", "close", "sw_l1"},
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
  ret: pct_change(adj_close, 1)
output: gs_zscore(ts_sum(ret, 20) / ts_std(ret, 20), sw_l1)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05", "S06"}
		groups := []float64{1, 1, 1, 1, 2, 2}
		const length = 24
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "sw_l1"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			if s == 3 {
				// 零波动常值价格 -> ts_std == 0 -> NaN，不污染同组其他成员。
				return map[string]float64{"close": 10.0, "adj_factor": 1.0, "sw_l1": groups[s]}
			}
			if s == 5 {
				// 组 2 中只剩 S05 一个有效样本 -> gs_zscore 应为 NaN。
				return map[string]float64{"close": 10.0, "adj_factor": 1.0, "sw_l1": groups[s]}
			}
			px := 10.0 * math.Exp(float64(tm)*(0.005*float64(s+1))+0.01*math.Sin(float64(tm*2+s)))
			return map[string]float64{"close": px, "adj_factor": 1.0, "sw_l1": groups[s]}
		})
		res := runBrainProgram(t, prog, panel, 20, length-1)
		cClose, _ := panel.ColumnIndex("close")
		for tm := 20; tm < length; tm++ {
			raw := make([]float64, len(subjects))
			for s := range subjects {
				rets := make([]float64, 20)
				sum := 0.0
				for k := 0; k < 20; k++ {
					ti := tm - 19 + k
					rets[k] = panel.Value(cClose, s, ti)/panel.Value(cClose, s, ti-1) - 1
					sum += rets[k]
				}
				sd := refTsStd(rets)
				if sd == 0 || math.IsNaN(sd) {
					raw[s] = math.NaN()
				} else {
					raw[s] = sum / sd
				}
			}
			want := refGroupZscore(raw, groups)
			for s := range subjects {
				assertNearOrNaN(t, subjects[s], res.Value(0, s, tm), want[s], tol)
			}
			assertNearOrNaN(t, "single-valid group2 S05", res.Value(0, 4, tm), math.NaN(), tol)
		}
	})

	// 08. 基本面 CapEx / cap 资本开支密度：group_rank(-capex / cap, industry)
	t.Run("08_fundamental_capex_to_cap", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_08_capex_cap",
			category:           "基本面估值",
			brainExpr:          "group_rank(-capex / cap, industry)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       20,
			wantCrossPoints:    1,
			wantInputs:         []string{"close", "fin_capex_ttm", "sw_l1", "total_shares"},
			verifyCrossSection: true,
			spec: `let:
  mcap: close * ts_last_valid(total_shares, 20)
output: gs_rank(-fin_capex_ttm / mcap, sw_l1)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05"}
		groups := []float64{101, 101, 101, 202, 202}
		capex := []float64{1e8, 3e8, 2e8, 5e8, 1e8}
		const length = 22
		panel := buildTestPanel(t, length, []string{"close", "total_shares", "fin_capex_ttm", "sw_l1"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			shares := 1e9
			// S02 在目标日缺少 total_shares，应通过 ts_last_valid 沿用前值。
			if s == 1 && tm == 21 {
				shares = math.NaN()
			}
			return map[string]float64{
				"close":         10.0,
				"total_shares":  shares,
				"fin_capex_ttm": capex[s],
				"sw_l1":         groups[s],
			}
		})
		res := runBrainProgram(t, prog, panel, 21, 21)
		// 组 101：-capex/mcap 依次为 -0.01, -0.03, -0.02 -> 升序名次 3/3, 1/3, 2/3
		// 组 202：-0.05, -0.01 -> 1/2, 2/2
		want := []float64{1.0, 1.0 / 3.0, 2.0 / 3.0, 0.5, 1.0}
		for s := range subjects {
			assertNearOrNaN(t, subjects[s], res.Value(0, s, 21), want[s], tol)
		}
	})

	// 09. 营业利润率增速（替代缺营业成本科目的毛利率）+ 杠杆动态分桶中性化：
	//     group_neutralize(rank(ts_delta(operating_margin, 20)), bucket(rank(debt / assets), range="0,1,0.2"))
	t.Run("09_margin_growth_leverage_dynamic_bucket", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_09_margin_lev",
			category:           "基本面与动态分桶",
			brainExpr:          `group_neutralize(rank(ts_delta(operating_margin, 20)), bucket(rank(debt / assets), range="0,1,0.2"))`,
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       21,
			wantCrossPoints:    3, // cs_rank(lev) + cs_rank(margin_chg) + gs_demean
			wantInputs:         []string{"fin_operating_profit_ttm", "fin_revenue_ttm", "fin_total_assets", "fin_total_liabilities"},
			verifyCrossSection: true,
			spec: `let:
  margin: fin_operating_profit_ttm / fin_revenue_ttm
  margin_chg: delta(margin, 20)
  lev: fin_total_liabilities / fin_total_assets
  lev_bucket: min(floor(cs_rank(lev) * 5), 4)
output: gs_demean(cs_rank(margin_chg), lev_bucket)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := make([]string, 15)
		for i := range subjects {
			subjects[i] = string([]byte{'B', byte('A' + i)})
		}
		const length = 22
		panel := buildTestPanel(t, length, []string{"fin_operating_profit_ttm", "fin_revenue_ttm", "fin_total_liabilities", "fin_total_assets"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			rev := 1e9
			baseMargin := 0.15 + 0.01*float64(s%5)
			growth := 0.002 * float64((s*7+3)%15-7)
			margin := baseMargin
			if tm >= 20 {
				margin += growth
			}
			// 严格递增杠杆率，保证 cs_rank(lev) 覆盖 1/15..15/15=1.0（验证 1.0 落入桶 4 不溢出）。
			lev := 0.10 + 0.05*float64(s)
			return map[string]float64{
				"fin_operating_profit_ttm": rev * margin,
				"fin_revenue_ttm":          rev,
				"fin_total_liabilities":    1e9 * lev,
				"fin_total_assets":         1e9,
			}
		})
		res := runBrainProgram(t, prog, panel, 21, 21)
		cOp, _ := panel.ColumnIndex("fin_operating_profit_ttm")
		cRev, _ := panel.ColumnIndex("fin_revenue_ttm")
		cDebt, _ := panel.ColumnIndex("fin_total_liabilities")
		cAssets, _ := panel.ColumnIndex("fin_total_assets")
		mChg := make([]float64, len(subjects))
		levs := make([]float64, len(subjects))
		for s := range subjects {
			m0 := panel.Value(cOp, s, 1) / panel.Value(cRev, s, 1)
			m1 := panel.Value(cOp, s, 21) / panel.Value(cRev, s, 21)
			mChg[s] = m1 - m0
			levs[s] = panel.Value(cDebt, s, 21) / panel.Value(cAssets, s, 21)
		}
		levRank := refCrossRank(levs)
		buckets := make([]float64, len(subjects))
		bucketSeen := map[int]int{}
		for s, rk := range levRank {
			b := math.Min(math.Floor(rk*5), 4)
			buckets[s] = b
			bucketSeen[int(b)]++
		}
		if len(bucketSeen) != 5 {
			t.Fatalf("expected all 5 buckets populated, got %v", bucketSeen)
		}
		want := refGroupDemean(refCrossRank(mChg), buckets)
		bucketSums := map[int]float64{}
		for s := range subjects {
			got := res.Value(0, s, 21)
			assertNearOrNaN(t, subjects[s], got, want[s], tol)
			bucketSums[int(buckets[s])] += got
		}
		for b, sum := range bucketSums {
			assertNearOrNaN(t, "bucket sum", sum, 0, tol)
			_ = b
		}
	})

	// 10. 经营现金流/市值 + 组内 winsorize 配方 + 组内标准化：
	//     group_zscore(group_winsorize(operating_cash_flow / cap, std=3, industry), industry)
	t.Run("10_cashflow_quality_gs_winsorize_recipe", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_10_cf_gswin",
			category:           "基本面与组内去极值",
			brainExpr:          "group_zscore(group_winsorize(operating_cash_flow / cap, std=3, industry), industry)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       20,
			wantCrossPoints:    4, // gs_mean + gs_count + gs_sum + gs_zscore
			wantInputs:         []string{"close", "fin_operating_cash_flow_ttm", "sw_l1", "total_shares"},
			wantOutputCount:    2,
			verifyCrossSection: true,
			spec: `let:
  mcap: close * ts_last_valid(total_shares, 20)
  cf_yield: fin_operating_cash_flow_ttm / mcap
  mu: gs_mean(cf_yield, sw_l1)
  cnt: gs_count(not is_nan(cf_yield), sw_l1)
  d: cf_yield - mu
  sd: where(cnt >= 2, sqrt(gs_sum(d * d, sw_l1) / (cnt - 1)), 0)
  win: where(is_nan(cf_yield) or is_nan(sw_l1), nan, where(sd > 0, clip(cf_yield, mu - 3 * sd, mu + 3 * sd), cf_yield))
outputs:
  winsorized: win
  score: gs_zscore(win, sw_l1)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		// 组 10（15 个有效标的含 1 个极端离群值 + 1 个 NaN 混合成员，锁住 gs_count(not is_nan(cf_yield))）、
		// 组 20（单样本组）、组 30（2 个常值样本）、组 40（1 有效 + 1 NaN）、组 50（全 NaN 组）、缺失组（sw_l1=NaN）
		type cfRow struct {
			group float64
			cf    float64
		}
		subjects := make([]string, 0, 24)
		rowsBySub := make(map[string]cfRow, 24)
		for i := 0; i < 15; i++ {
			sub := string([]byte{'C', byte('A' + i)})
			cf := 0.05 + 0.002*float64(i)
			if i == 14 {
				cf = 5.0 // 组 10 极端离群值，必然超过 mu + 3*sd
			}
			subjects = append(subjects, sub)
			rowsBySub[sub] = cfRow{group: 10, cf: cf}
		}
		for _, extra := range []struct {
			sub   string
			group float64
			cf    float64
		}{
			{"MIXNAN", 10, math.NaN()},
			{"SINGLE", 20, 0.12},
			{"CONST1", 30, 0.08},
			{"CONST2", 30, 0.08},
			{"ONEVAL", 40, 0.15},
			{"ONENAN", 40, math.NaN()},
			{"ALLNAN1", 50, math.NaN()},
			{"ALLNAN2", 50, math.NaN()},
			{"NOGRP", math.NaN(), 0.09},
		} {
			subjects = append(subjects, extra.sub)
			rowsBySub[extra.sub] = cfRow{group: extra.group, cf: extra.cf}
		}

		const length = 20
		panel := buildTestPanel(t, length, []string{"close", "total_shares", "fin_operating_cash_flow_ttm", "sw_l1"}, subjects, func(_ int, sub string, _ int) map[string]float64 {
			row := rowsBySub[sub]
			return map[string]float64{
				"close":                       10.0,
				"total_shares":                1e8, // mcap = 1e9
				"fin_operating_cash_flow_ttm": row.cf * 1e9,
				"sw_l1":                       row.group,
			}
		})
		res := runBrainProgram(t, prog, panel, 19, 19)
		colWin := colIndexByName(t, res, "winsorized")
		colScore := colIndexByName(t, res, "score")

		series := panel.Series()
		cCF, _ := panel.ColumnIndex("fin_operating_cash_flow_ttm")
		cGrp, _ := panel.ColumnIndex("sw_l1")
		sortedCF := make([]float64, len(series))
		sortedGrp := make([]float64, len(series))
		for s := range series {
			sortedCF[s] = panel.Value(cCF, s, 19) / 1e9
			sortedGrp[s] = panel.Value(cGrp, s, 19)
		}
		// 独立计算每组 winsorize 与 zscore
		winRef := make([]float64, len(series))
		for s := range series {
			winRef[s] = math.NaN()
		}
		grpRows := map[float64][]int{}
		for s, g := range sortedGrp {
			if !math.IsNaN(g) {
				grpRows[g] = append(grpRows[g], s)
			}
		}
		for g, rows := range grpRows {
			sub := make([]float64, len(rows))
			for k, s := range rows {
				sub[k] = sortedCF[s]
			}
			m, sd, cnt := refMeanStd(sub)
			if g == 10 {
				// 确认离群值确实被截断
				if !(5.0 > m+3*sd) {
					t.Fatalf("group 10 outlier 5.0 did not exceed mu+3*sd %.4f", m+3*sd)
				}
			}
			for _, s := range rows {
				if math.IsNaN(sortedCF[s]) {
					winRef[s] = math.NaN()
				} else if cnt < 2 || math.IsNaN(sd) || sd == 0 {
					winRef[s] = sortedCF[s]
				} else {
					winRef[s] = math.Min(math.Max(sortedCF[s], m-3*sd), m+3*sd)
				}
			}
		}
		scoreRef := refGroupZscore(winRef, sortedGrp)
		for s, key := range series {
			assertNearOrNaN(t, key.Subject+" win", res.Value(colWin, s, 19), winRef[s], tol)
			assertNearOrNaN(t, key.Subject+" score", res.Value(colScore, s, 19), scoreRef[s], tol)
		}

		// 额外边界：截面组数超过 1000 上限（1001 组）时，整截面应返回 NaN 并计入 gs_too_many_groups 告警。
		manySubs := make([]string, 1001)
		for i := range manySubs {
			manySubs[i] = fmt.Sprintf("G%04d", i)
		}
		manyPanel := buildTestPanel(t, 20, []string{"close", "total_shares", "fin_operating_cash_flow_ttm", "sw_l1"}, manySubs, func(s int, _ string, _ int) map[string]float64 {
			return map[string]float64{
				"close":                       10.0,
				"total_shares":                1e8,
				"fin_operating_cash_flow_ttm": float64(s+1) * 1e7,
				"sw_l1":                       float64(s + 1),
			}
		})
		manyRes := runBrainProgram(t, prog, manyPanel, 19, 19)
		for s := range manySubs {
			assertNearOrNaN(t, "too_many_groups win", manyRes.Value(colWin, s, 19), math.NaN(), tol)
			assertNearOrNaN(t, "too_many_groups score", manyRes.Value(colScore, s, 19), math.NaN(), tol)
		}
		if manyRes.Warnings[r.id]["gs_too_many_groups"] <= 0 {
			t.Fatalf("expected gs_too_many_groups warning on 1001 groups, got %+v", manyRes.Warnings)
		}
	})

	// 11. 行业轮动市值加权组间排名：gx_rank(gs_wmean(returns_20, cap, industry), industry)
	t.Run("11_sector_rotation_gx_rank_wmean", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_11_sector_rot",
			category:           "行业轮动",
			brainExpr:          "rank(group_mean(returns_20, industry)) (市值加权增强版)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       21,
			wantCrossPoints:    2, // gs_wmean + gx_rank
			wantInputs:         []string{"adj_factor", "close", "sw_l1", "total_shares"},
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
  mcap: close * ts_last_valid(total_shares, 20)
  ind_mom: gs_wmean(pct_change(adj_close, 20), mcap, sw_l1)
output: gx_rank(ind_mom, sw_l1)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05", "S06", "S07"}
		groups := []float64{1, 1, 2, 2, 3, 3, math.NaN()}
		// 组 1：大票涨 20%、小票跌 10% -> 市值加权均值正；组 2：全涨 5%；组 3：全跌 5%
		rets := []float64{0.20, -0.10, 0.05, 0.05, -0.05, -0.05, 0.50}
		shares := []float64{9e9, 1e9, 5e9, 5e9, 5e9, 5e9, 5e9}
		const length = 21
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "total_shares", "sw_l1"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			px := 10.0
			if tm == 20 {
				px = 10.0 * (1 + rets[s])
			}
			return map[string]float64{"close": px, "adj_factor": 1.0, "total_shares": shares[s], "sw_l1": groups[s]}
		})
		res := runBrainProgram(t, prog, panel, 20, 20)
		// 组加权收益：组 3 (-0.05) < 组 2 (+0.05) < 组 1 ((9*12*0.20 + 1*9*(-0.10))/(9*12+1*9) > 0.17)
		// 组间排名：组 3 -> 1/3，组 2 -> 2/3，组 1 -> 3/3，NaN 组 -> NaN
		want := []float64{1.0, 1.0, 2.0 / 3.0, 2.0 / 3.0, 1.0 / 3.0, 1.0 / 3.0, math.NaN()}
		for s := range subjects {
			assertNearOrNaN(t, subjects[s], res.Value(0, s, 20), want[s], tol)
		}
	})

	// 12. 多元截面正交残差：vector_neut / 多风格因子正交 cs_resid(mom, log(mcap), vol20)
	t.Run("12_multi_factor_cs_resid_orthogonal", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_12_cs_resid",
			category:           "多元正交残差",
			brainExpr:          "vector_neut(vector_neut(returns_20, log(cap)), ts_std(returns, 20)) (联合 OLS)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       21,
			wantCrossPoints:    1,
			wantInputs:         []string{"adj_factor", "close", "total_shares"},
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
  mom: pct_change(adj_close, 20)
  mcap: close * ts_last_valid(total_shares, 20)
  vol20: ts_std(pct_change(adj_close, 1), 20)
output: cs_resid(mom, log(mcap), vol20)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05", "S06", "S07", "S08", "S09"}
		const length = 22
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "total_shares"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			// 构造各标的不同的趋势与波动率，保证设计矩阵满秩；S09（下标 8）全程缺股本，验证 NaN 自变量剔除。
			drift := 0.002*float64(s-4) + 0.001*math.Sin(float64(s*2))
			amp := 0.005 + 0.004*float64((s*3+1)%7)
			px := 10.0 * math.Exp(drift*float64(tm)+amp*math.Sin(float64(tm*3+s)))
			shares := 1e8 * float64((s+1)*(s+2))
			if s == 8 {
				shares = math.NaN()
			}
			return map[string]float64{"close": px, "adj_factor": 1.0, "total_shares": shares}
		})
		res := runBrainProgram(t, prog, panel, 21, 21)
		cClose, _ := panel.ColumnIndex("close")
		cShares, _ := panel.ColumnIndex("total_shares")
		mom, lmcap, vol := make([]float64, len(subjects)), make([]float64, len(subjects)), make([]float64, len(subjects))
		for s := range subjects {
			mom[s] = panel.Value(cClose, s, 21)/panel.Value(cClose, s, 1) - 1
			sh := panel.Value(cShares, s, 21)
			lmcap[s] = math.Log(panel.Value(cClose, s, 21) * sh)
			rets := make([]float64, 20)
			for k := 0; k < 20; k++ {
				ti := 21 - 19 + k
				rets[k] = panel.Value(cClose, s, ti)/panel.Value(cClose, s, ti-1) - 1
			}
			vol[s] = refTsStd(rets)
		}
		want := refOLS3(mom, lmcap, vol)
		dot1, dotCap, dotVol := 0.0, 0.0, 0.0
		for s := range subjects {
			got := res.Value(0, s, 21)
			assertNearOrNaN(t, subjects[s], got, want[s], olsTol)
			if !math.IsNaN(got) {
				dot1 += got
				dotCap += got * lmcap[s]
				dotVol += got * vol[s]
			}
		}
		assertNearOrNaN(t, "orthog const", dot1, 0, olsTol)
		assertNearOrNaN(t, "orthog log(mcap)", dotCap, 0, olsTol)
		assertNearOrNaN(t, "orthog vol20", dotVol, 0, olsTol)
		assertNearOrNaN(t, "NaN regressor subject", res.Value(0, 8, 21), math.NaN(), tol)
	})

	// 13. 行业哑变量 + 市值正交残差：gs_resid(mom, sw_l1, log(mcap))
	t.Run("13_industry_size_gs_resid", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_13_gs_resid",
			category:           "多元正交残差",
			brainExpr:          "group_neutralize(vector_neut(returns_20, log(cap)), industry) (联立行业+市值 OLS)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       21,
			wantCrossPoints:    1,
			wantInputs:         []string{"adj_factor", "close", "sw_l1", "total_shares"},
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
  mom: pct_change(adj_close, 20)
  mcap: close * ts_last_valid(total_shares, 20)
output: gs_resid(mom, sw_l1, log(mcap))
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05", "S06", "S07", "S08"}
		groups := []float64{10, 10, 10, 10, 20, 20, 20, 20}
		const length = 21
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "total_shares", "sw_l1"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			ret := 0.03*float64(s%4) + 0.05*groups[s]/10.0 + 0.02*math.Sin(float64(s*5))
			px := 10.0
			if tm == 20 {
				px = 10.0 * (1 + ret)
			}
			return map[string]float64{
				"close":        px,
				"adj_factor":   1.0,
				"total_shares": 1e8 * float64(s+2),
				"sw_l1":        groups[s],
			}
		})
		res := runBrainProgram(t, prog, panel, 20, 20)
		cClose, _ := panel.ColumnIndex("close")
		cShares, _ := panel.ColumnIndex("total_shares")
		y, x := make([]float64, len(subjects)), make([]float64, len(subjects))
		for s := range subjects {
			y[s] = panel.Value(cClose, s, 20)/panel.Value(cClose, s, 0) - 1
			x[s] = math.Log(panel.Value(cClose, s, 20) * panel.Value(cShares, s, 20))
		}
		// 组内去均值后无截距单变量 OLS
		dy := refGroupDemean(y, groups)
		dx := refGroupDemean(x, groups)
		sxy, sxx := 0.0, 0.0
		for s := range subjects {
			sxy += dx[s] * dy[s]
			sxx += dx[s] * dx[s]
		}
		beta := sxy / sxx
		sum10, sum20, dotX := 0.0, 0.0, 0.0
		for s := range subjects {
			want := dy[s] - beta*dx[s]
			got := res.Value(0, s, 20)
			assertNearOrNaN(t, subjects[s], got, want, olsTol)
			if groups[s] == 10 {
				sum10 += got
			} else {
				sum20 += got
			}
			dotX += got * dx[s]
		}
		assertNearOrNaN(t, "group10 resid sum", sum10, 0, olsTol)
		assertNearOrNaN(t, "group20 resid sum", sum20, 0, olsTol)
		assertNearOrNaN(t, "orthog demeaned log(mcap)", dotX, 0, olsTol)
	})

	// 14. 事件记忆 days_from_last_change：ts_bars_since(x != delay(x, 1), n) + 财报后漂移
	t.Run("14_days_from_last_change_event_memory", func(t *testing.T) {
		r := brainRecipe{
			id:              "brain_14_days_change",
			category:        "事件记忆",
			brainExpr:       "days_from_last_change(fin_report_period)",
			wantType:        factorexpr.FactorTypeTimeSeries,
			wantLookback:    31, // delay(1) + ts_bars_since(30) => 1 + 29 + 1 = 31
			wantInputs:      []string{"adj_factor", "close", "fin_report_period"},
			wantOutputCount: 2,
			spec: `let:
  adj_close: close * adj_factor
  changed: fin_report_period != delay(fin_report_period, 1)
  age: ts_bars_since(changed, 30)
  ref_px: ts_value_when(changed, adj_close, 30)
outputs:
  days_since: age
  drift: adj_close / ref_px - 1
`,
		}
		_, prog := compileBrainRecipe(t, r)
		const length = 60
		// 报告期在 t=12 变为 20260331，t=55 变为 20260630（t=42 起距 t=12 超过 30 根窗口自动变 NaN）
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "fin_report_period"}, []string{"S01"}, func(_ int, _ string, tm int) map[string]float64 {
			period := 20251231.0
			if tm >= 55 {
				period = 20260630
			} else if tm >= 12 {
				period = 20260331
			}
			return map[string]float64{
				"close":             100.0 + float64(tm),
				"adj_factor":        1.0,
				"fin_report_period": period,
			}
		})
		res := runBrainProgram(t, prog, panel, 30, length-1)
		colDays := colIndexByName(t, res, "days_since")
		colDrift := colIndexByName(t, res, "drift")
		// t=30..41：距 t=12 变化点为 18..29 根，在 30 根窗口内
		for tm := 30; tm <= 41; tm++ {
			assertNearOrNaN(t, "days_since", res.Value(colDays, 0, tm), float64(tm-12), tol)
			wantDrift := (100.0+float64(tm))/(100.0+12.0) - 1
			assertNearOrNaN(t, "drift", res.Value(colDrift, 0, tm), wantDrift, tol)
		}
		// t=42..54：距 t=12 变化点 ≥ 30 根，超出窗口 30 -> 均为 NaN
		for tm := 42; tm <= 54; tm++ {
			assertNearOrNaN(t, "expired days_since", res.Value(colDays, 0, tm), math.NaN(), tol)
			assertNearOrNaN(t, "expired drift", res.Value(colDrift, 0, tm), math.NaN(), tol)
		}
		// t=55..59：新报告期切换，距今 0..4 根
		for tm := 55; tm < length; tm++ {
			assertNearOrNaN(t, "reset days_since", res.Value(colDays, 0, tm), float64(tm-55), tol)
			wantDrift := (100.0+float64(tm))/(100.0+55.0) - 1
			assertNearOrNaN(t, "reset drift", res.Value(colDrift, 0, tm), wantDrift, tol)
		}
	})

	// 15. 条件持仓 trade_when(entry, alpha, exit) 状态机配方
	t.Run("15_trade_when_entry_hold_exit_state_machine", func(t *testing.T) {
		r := brainRecipe{
			id:           "brain_15_trade_when",
			category:     "条件交易",
			brainExpr:    "trade_when(entry_cond, alpha, exit_cond)",
			wantType:     factorexpr.FactorTypeTimeSeries,
			wantLookback: 24, // ts_mean(volume, 10) lookback 10 + ts_last_valid/ts_value_when(15) => 9+14+1=24
			wantInputs:   []string{"adj_factor", "close", "volume"},
			spec: `let:
  adj_close: close * adj_factor
  ret5: pct_change(adj_close, 5)
  vol_ratio: volume / ts_mean(volume, 10)
  alpha: -ret5
  # 未知（NaN）条件安全归为假；退出优先于入场，且使用双事件流避免 exit=NaN 被 ts_last_valid 跳过
  entry_ok: fill_nan(where(vol_ratio > 1.5, 1, 0), 0) == 1 and not is_nan(alpha)
  exit_ok: fill_nan(where(ret5 > 0.08, 1, 0), 0) == 1
  active: fill_nan(ts_last_valid(where(exit_ok, 0, where(entry_ok, 1, nan)), 15), 0)
  held_alpha: ts_value_when(entry_ok, alpha, 15)
output: where(active == 1, held_alpha, nan)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		const length = 65
		closes := make([]float64, length)
		vols := make([]float64, length)
		for tm := 0; tm < length; tm++ {
			closes[tm] = 100.0
			vols[tm] = 100.0
		}
		// 构造明确的状态转移事件序列（从 tm=25 开始观察，此时窗口均已暖机完毕）：
		// - tm=26：下跌 3% + 放量 3x -> 触发入场（alpha = +0.03）
		closes[26] = 97.0
		vols[26] = 300.0
		// - tm=27..29：平量微跌 -> 保持持仓（held_alpha 维持 +0.03）
		closes[27], closes[28], closes[29] = 97.5, 97.2, 97.8
		// - tm=30：再下跌至 95 + 放量 3.5x -> 更新持仓信号（ret5 = 95/100 - 1 = -0.05 -> alpha = +0.05）
		closes[30] = 95.0
		vols[30] = 350.0
		// - tm=31..32：保持 +0.05
		closes[31], closes[32] = 96.0, 97.0
		// - tm=33：大涨至 110（ret5 = 110/97.2 - 1 > 0.08）且同时放量 5x -> 同时满足 entry 与 exit，退出必须优先！
		closes[33] = 110.0
		vols[33] = 500.0
		// - tm=34..37：恢复常态 -> 保持空仓 NaN
		for tm := 34; tm <= 37; tm++ {
			closes[tm] = 108.0
		}
		// - tm=38：微跌至 105 + 放量 5x（ret5 = 105/110 - 1 < 0）-> 重新入场
		closes[38] = 105.0
		vols[38] = 500.0
		// - tm=39..55：不再触发任何事件 -> 持有 15 根（tm=38..52），到 tm=53 起超出 15 根有界窗口自动过期为 NaN
		for tm := 39; tm < length; tm++ {
			closes[tm] = 105.0
		}
		panel := buildTestPanel(t, length, []string{"close", "adj_factor", "volume"}, []string{"S01"}, func(_ int, _ string, tm int) map[string]float64 {
			return map[string]float64{"close": closes[tm], "adj_factor": 1.0, "volume": vols[tm]}
		})
		res := runBrainProgram(t, prog, panel, 24, length-1)

		// 独立运行有界 15 根 trade_when 状态机并逐根核对。
		entryEvents := make([]bool, length)
		exitEvents := make([]bool, length)
		alphas := make([]float64, length)
		for tm := 0; tm < length; tm++ {
			alphas[tm] = math.NaN()
			if tm >= 5 {
				ret5 := closes[tm]/closes[tm-5] - 1
				alphas[tm] = -ret5
				if ret5 > 0.08 {
					exitEvents[tm] = true
				}
			}
			if tm >= 9 {
				vm := refTsMean(vols[tm-9 : tm+1])
				if vols[tm]/vm > 1.5 && !math.IsNaN(alphas[tm]) {
					entryEvents[tm] = true
				}
			}
		}
		if !entryEvents[26] || !entryEvents[30] || !(entryEvents[33] && exitEvents[33]) || !entryEvents[38] {
			t.Fatalf("event setup mismatch: e26=%v e30=%v e33=%v x33=%v e38=%v",
				entryEvents[26], entryEvents[30], entryEvents[33], exitEvents[33], entryEvents[38])
		}
		for tm := 24; tm < length; tm++ {
			want := math.NaN()
			active := 0
			for k := tm; k >= tm-14 && k >= 0; k-- {
				if exitEvents[k] {
					active = 0
					break
				}
				if entryEvents[k] {
					active = 1
					break
				}
			}
			if active == 1 {
				for k := tm; k >= tm-14 && k >= 0; k-- {
					if entryEvents[k] {
						want = alphas[k]
						break
					}
				}
			}
			assertNearOrNaN(t, "trade_when bar", res.Value(0, 0, tm), want, tol)
		}
		// 重点断言关键转折点
		assertNearOrNaN(t, "entry tm=26", res.Value(0, 0, 26), 0.03, tol)
		assertNearOrNaN(t, "hold tm=29", res.Value(0, 0, 29), 0.03, tol)
		assertNearOrNaN(t, "update tm=30", res.Value(0, 0, 30), 0.05, tol)
		assertNearOrNaN(t, "exit overrides entry tm=33", res.Value(0, 0, 33), math.NaN(), tol)
		assertNearOrNaN(t, "stays exited tm=35", res.Value(0, 0, 35), math.NaN(), tol)
		assertNearOrNaN(t, "re-enter tm=38", res.Value(0, 0, 38), -(105.0/110.0 - 1), tol)
		assertNearOrNaN(t, "last held bar tm=52", res.Value(0, 0, 52), -(105.0/110.0 - 1), tol)
		assertNearOrNaN(t, "window expired tm=53", res.Value(0, 0, 53), math.NaN(), tol)

		// 独立三列 NaN 条件容错子用例：分离 entry_sig / exit_sig / alpha_raw，显式注入
		// “入场为真而退出为 NaN”、“持仓中入场/退出为 NaN”、“入场为真而 alpha 为 NaN”，
		// 锁住退出侧 fill_nan(where(..., 1, 0), 0) == 1 与 not is_nan(alpha_raw) 不可退化
		// （入场侧裸比较在事件流中同样落入 nan 保持不变，保留归假写法是为了两处对称一致）。
		nanSpec := `let:
  entry_ok: fill_nan(where(entry_sig > 0, 1, 0), 0) == 1 and not is_nan(alpha_raw)
  exit_ok: fill_nan(where(exit_sig > 0, 1, 0), 0) == 1
  active: fill_nan(ts_last_valid(where(exit_ok, 0, where(entry_ok, 1, nan)), 10), 0)
  held_alpha: ts_value_when(entry_ok, alpha_raw, 10)
output: where(active == 1, held_alpha, nan)
`
		nanFactor, err := factorexpr.Compile(nanSpec)
		if err != nil {
			t.Fatalf("compile nan trade_when: %v", err)
		}
		nanProg, err := factorexpr.NewProgram([]factorexpr.ProgramInput{{Key: "tw_nan", FactorID: "tw_nan", Factor: nanFactor}})
		if err != nil {
			t.Fatalf("NewProgram nan trade_when: %v", err)
		}
		nan := math.NaN()
		const nanLen = 20
		eSig := make([]float64, nanLen)
		xSig := make([]float64, nanLen)
		aRaw := make([]float64, nanLen)
		for tm := 0; tm < nanLen; tm++ {
			eSig[tm], xSig[tm], aRaw[tm] = 0, 0, float64(tm+1)*0.1
		}
		// tm=10: entry=1, exit=NaN -> 退出未知归假，应正常入场 (alpha=1.1)
		eSig[10], xSig[10] = 1, nan
		// tm=11: entry=NaN, exit=0 -> 入场未知归假，应维持 1.1
		eSig[11] = nan
		// tm=12: entry=0, exit=NaN -> 退出未知归假，应维持 1.1
		xSig[12] = nan
		// tm=13: entry=1, exit=0, alpha=NaN -> 忽略本次无效 alpha 入场，维持 1.1
		eSig[13], aRaw[13] = 1, nan
		// tm=14: entry=NaN, exit=1 -> 即使入场为 NaN，退出必须立即清空为 NaN
		eSig[14], xSig[14] = nan, 1
		// tm=15: entry=NaN, exit=NaN -> 保持空仓 NaN
		eSig[15], xSig[15] = nan, nan
		nanPanel := buildTestPanel(t, nanLen, []string{"entry_sig", "exit_sig", "alpha_raw"}, []string{"S01"}, func(_ int, _ string, tm int) map[string]float64 {
			return map[string]float64{"entry_sig": eSig[tm], "exit_sig": xSig[tm], "alpha_raw": aRaw[tm]}
		})
		nanRes := runBrainProgram(t, nanProg, nanPanel, 9, nanLen-1)
		assertNearOrNaN(t, "nan-exit entry tm=10", nanRes.Value(0, 0, 10), 1.1, tol)
		assertNearOrNaN(t, "nan-entry hold tm=11", nanRes.Value(0, 0, 11), 1.1, tol)
		assertNearOrNaN(t, "nan-exit hold tm=12", nanRes.Value(0, 0, 12), 1.1, tol)
		assertNearOrNaN(t, "nan-alpha ignored tm=13", nanRes.Value(0, 0, 13), 1.1, tol)
		assertNearOrNaN(t, "nan-entry exit tm=14", nanRes.Value(0, 0, 14), nan, tol)
		assertNearOrNaN(t, "both-nan stay exited tm=15", nanRes.Value(0, 0, 15), nan, tol)
	})

	// 16. 双序列滚动回归 Beta：ts_regression(returns, market_returns, 20, rettype=2)
	t.Run("16_ts_reg_beta_benchmark", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_16_reg_beta",
			category:           "双序列回归",
			brainExpr:          "ts_regression(returns, market_returns, 20, rettype=2)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       21,
			wantCrossPoints:    21, // cs_ref 在 pct_change(1) + ts_cov/ts_var(20) 内，需 21 个历史截面
			wantInputs:         []string{"close"},
			verifyCrossSection: true,
			spec: `let:
  ret: pct_change(close, 1)
  mkt: pct_change(cs_ref(close, "BTC-USDT"), 1)
output: ts_cov(ret, mkt, 20) / ts_var(mkt, 20)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT"}
		const length = 50
		mktRets := make([]float64, length)
		for tm := 1; tm < length; tm++ {
			if tm >= 28 {
				// 后半段构造常数基准收益（0），验证 ts_var(mkt)==0 时干净返回 NaN。
				mktRets[tm] = 0
			} else {
				mktRets[tm] = 0.01*math.Sin(float64(tm)*0.7) + 0.005*math.Cos(float64(tm)*1.3)
			}
		}
		// 严格按精确线性关系构造价格：ETH = 0.002 + 1.5*mkt，SOL = -0.001 + 2.25*mkt
		px := map[string][]float64{
			"BTC-USDT": make([]float64, length),
			"ETH-USDT": make([]float64, length),
			"SOL-USDT": make([]float64, length),
		}
		px["BTC-USDT"][0], px["ETH-USDT"][0], px["SOL-USDT"][0] = 50000, 3000, 150
		for tm := 1; tm < length; tm++ {
			px["BTC-USDT"][tm] = px["BTC-USDT"][tm-1] * (1 + mktRets[tm])
			px["ETH-USDT"][tm] = px["ETH-USDT"][tm-1] * (1 + 0.002 + 1.5*mktRets[tm])
			px["SOL-USDT"][tm] = px["SOL-USDT"][tm-1] * (1 - 0.001 + 2.25*mktRets[tm])
		}
		panel := buildTestPanel(t, length, []string{"close"}, subjects, func(_ int, sub string, tm int) map[string]float64 {
			return map[string]float64{"close": px[sub][tm]}
		})
		res := runBrainProgram(t, prog, panel, 20, length-1)
		sBTC, _ := panel.SeriesIndex(exec.SeriesKey{Subject: "BTC-USDT", Tag: "main"})
		sETH, _ := panel.SeriesIndex(exec.SeriesKey{Subject: "ETH-USDT", Tag: "main"})
		sSOL, _ := panel.SeriesIndex(exec.SeriesKey{Subject: "SOL-USDT", Tag: "main"})
		for tm := 20; tm <= 27; tm++ {
			assertNearOrNaN(t, "BTC beta", res.Value(0, sBTC, tm), 1.0, tol)
			assertNearOrNaN(t, "ETH beta", res.Value(0, sETH, tm), 1.5, tol)
			assertNearOrNaN(t, "SOL beta", res.Value(0, sSOL, tm), 2.25, tol)
		}
		// tm=47..49 整个 20 期窗口内 mkt 恒为 0 -> 分母方差 0 -> NaN
		for tm := 47; tm < length; tm++ {
			assertNearOrNaN(t, "zero-var BTC beta", res.Value(0, sBTC, tm), math.NaN(), tol)
			assertNearOrNaN(t, "zero-var ETH beta", res.Value(0, sETH, tm), math.NaN(), tol)
		}
	})

	// 17. 双序列滚动回归特质残差：ts_regression(returns, market_returns, 20, rettype=0)
	t.Run("17_ts_reg_resid_idiosyncratic", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_17_reg_resid",
			category:           "双序列回归",
			brainExpr:          "ts_regression(returns, market_returns, 20, rettype=0)",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       21,
			wantCrossPoints:    21,
			wantInputs:         []string{"close"},
			verifyCrossSection: true,
			spec: `let:
  ret: pct_change(close, 1)
  mkt: pct_change(cs_ref(close, "BTC-USDT"), 1)
  beta: ts_cov(ret, mkt, 20) / ts_var(mkt, 20)
  alpha: ts_mean(ret, 20) - beta * ts_mean(mkt, 20)
output: ret - (alpha + beta * mkt)
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT"}
		const length = 30
		mktRets := make([]float64, length)
		solRets := make([]float64, length)
		px := map[string][]float64{
			"BTC-USDT": make([]float64, length),
			"ETH-USDT": make([]float64, length),
			"SOL-USDT": make([]float64, length),
		}
		px["BTC-USDT"][0], px["ETH-USDT"][0], px["SOL-USDT"][0] = 50000, 3000, 150
		for tm := 1; tm < length; tm++ {
			mktRets[tm] = 0.01*math.Sin(float64(tm)*0.6) + 0.004*math.Cos(float64(tm)*1.7)
			idio := 0.003 * math.Sin(float64(tm)*2.3)
			solRets[tm] = -0.001 + 1.8*mktRets[tm] + idio
			px["BTC-USDT"][tm] = px["BTC-USDT"][tm-1] * (1 + mktRets[tm])
			px["ETH-USDT"][tm] = px["ETH-USDT"][tm-1] * (1 + 0.002 + 1.5*mktRets[tm])
			px["SOL-USDT"][tm] = px["SOL-USDT"][tm-1] * (1 + solRets[tm])
		}
		panel := buildTestPanel(t, length, []string{"close"}, subjects, func(_ int, sub string, tm int) map[string]float64 {
			return map[string]float64{"close": px[sub][tm]}
		})
		res := runBrainProgram(t, prog, panel, 20, length-1)
		sETH, _ := panel.SeriesIndex(exec.SeriesKey{Subject: "ETH-USDT", Tag: "main"})
		sSOL, _ := panel.SeriesIndex(exec.SeriesKey{Subject: "SOL-USDT", Tag: "main"})
		for tm := 20; tm < length; tm++ {
			// 无噪声线性关系残差精确为 0
			assertNearOrNaN(t, "ETH zero resid", res.Value(0, sETH, tm), 0, tol)
			// 独立计算 SOL 滚动 OLS 残差
			xw := mktRets[tm-19 : tm+1]
			yw := solRets[tm-19 : tm+1]
			mx, my := refTsMean(xw), refTsMean(yw)
			sxy, sxx := 0.0, 0.0
			for k := range xw {
				sxy += (xw[k] - mx) * (yw[k] - my)
				sxx += (xw[k] - mx) * (xw[k] - mx)
			}
			beta := sxy / sxx
			alpha := my - beta*mx
			wantResid := yw[len(yw)-1] - (alpha + beta*xw[len(xw)-1])
			assertNearOrNaN(t, "SOL resid", res.Value(0, sSOL, tm), wantResid, tol)
		}
	})

	// 18. 时序套截面持续性与低波复合 Alpha：ts_mean(rank(returns), 10) - rank(ts_std(returns, 20))
	t.Run("18_ts_of_cs_rank_persistence_low_vol", func(t *testing.T) {
		r := brainRecipe{
			id:                 "brain_18_rank_pers",
			category:           "时序截面复合",
			brainExpr:          "ts_mean(rank(returns), 10) - rank(ts_std(returns, 20))",
			wantType:           factorexpr.FactorTypeCrossSection,
			wantLookback:       21,
			wantCrossPoints:    11, // ts_mean(cs_rank(ret), 10) 占 10 个截面 + cs_rank(ts_std(...)) 占 1 个截面
			wantInputs:         []string{"adj_factor", "close"},
			verifyCrossSection: true,
			spec: `let:
  adj_close: close * adj_factor
  ret: pct_change(adj_close, 1)
output: ts_mean(cs_rank(ret), 10) - cs_rank(ts_std(ret, 20))
`,
		}
		_, prog := compileBrainRecipe(t, r)
		subjects := []string{"S01", "S02", "S03", "S04", "S05", "S06"}
		const length = 26
		panel := buildTestPanel(t, length, []string{"close", "adj_factor"}, subjects, func(s int, _ string, tm int) map[string]float64 {
			// 不同标的拥有不同的收益均值与波动率
			drift := 0.002 * float64(s-2)
			vol := 0.005 + 0.003*float64(s)
			px := 10.0 * math.Exp(drift*float64(tm)+vol*math.Sin(float64(tm*2+s*3)))
			return map[string]float64{"close": px, "adj_factor": 1.0}
		})
		res := runBrainProgram(t, prog, panel, 20, length-1)
		cClose, _ := panel.ColumnIndex("close")
		retRank := make([][]float64, length)
		for tm := 1; tm < length; tm++ {
			rets := make([]float64, len(subjects))
			for s := range subjects {
				rets[s] = panel.Value(cClose, s, tm)/panel.Value(cClose, s, tm-1) - 1
			}
			retRank[tm] = refCrossRank(rets)
		}
		for tm := 20; tm < length; tm++ {
			stds := make([]float64, len(subjects))
			for s := range subjects {
				w := make([]float64, 20)
				for k := 0; k < 20; k++ {
					ti := tm - 19 + k
					w[k] = panel.Value(cClose, s, ti)/panel.Value(cClose, s, ti-1) - 1
				}
				stds[s] = refTsStd(w)
			}
			stdRank := refCrossRank(stds)
			for s := range subjects {
				rkW := make([]float64, 10)
				for k := 0; k < 10; k++ {
					rkW[k] = retRank[tm-9+k][s]
				}
				want := refTsMean(rkW) - stdRank[s]
				assertNearOrNaN(t, subjects[s], res.Value(0, s, tm), want, tol)
			}
		}
	})
}

// TestBrainOutOfScopeBoundaries 显式登记不在 MooX 因子 DSL 范围内的 BRAIN 算子/数据源，
// 并验证未内置的 BRAIN 专有函数名在编译期即被明确拒绝，不静默降级。
func TestBrainOutOfScopeBoundaries(t *testing.T) {
	outOfScope := []struct {
		name   string
		reason string
		spec   string
	}{
		{
			name:   "vec_avg_3d_nested_array",
			reason: "三维嵌套数组算子（vec_*）不在 MooX 标量列架构内；事件数据在采集层聚合为标量列",
			spec:   "output: vec_avg(close)\n",
		},
		{
			name:   "vec_sum_3d_nested_array",
			reason: "三维嵌套数组算子（vec_*）不在 MooX 标量列架构内",
			spec:   "output: vec_sum(volume)\n",
		},
		{
			name:   "hump_stateful_turnover_clamp",
			reason: "状态型换手截断由策略层 buffer/hold/holding 与交易层 rebalance_threshold 承接，不入因子层",
			spec:   "output: hump(cs_rank(close), 0.01)\n",
		},
		{
			name:   "bucket_replaced_by_floor_rank",
			reason: "动态分桶用 min(floor(cs_rank(x) * n), n - 1) 表达，不单独引入 bucket 算子",
			spec:   "output: bucket(cs_rank(close), 5)\n",
		},
		{
			name:   "trade_when_replaced_by_event_memory",
			reason: "条件持仓用 ts_last_valid + ts_value_when 显式有界窗口表达",
			spec:   "output: trade_when(volume > 0, close, close < 0)\n",
		},
		{
			name:   "days_from_last_change_replaced_by_ts_bars_since",
			reason: "事件距今天数用 ts_bars_since(x != delay(x, 1), n) 表达",
			spec:   "output: days_from_last_change(fin_report_period)\n",
		},
	}

	for _, tc := range outOfScope {
		t.Run(tc.name, func(t *testing.T) {
			_, err := factorexpr.Compile(tc.spec)
			if err == nil {
				t.Fatalf("expected %s to be rejected at compile time (%s), but compiled", tc.name, tc.reason)
			}
			if !strings.Contains(err.Error(), "未知的函数") {
				t.Fatalf("expected %s error to mention 未知的函数, got: %v", tc.name, err)
			}
		})
	}
}

// TestFactorDSLSection11SnippetsCompile 自动提取 skills/moox/references/factor-dsl.md 第 11 节中的全部
// YAML 配方代码块并逐一调用 factorexpr.Compile 校验，防止文档示例出现语法错或输出名超长等问题。
func TestFactorDSLSection11SnippetsCompile(t *testing.T) {
	docPath := filepath.Join("..", "..", "skills", "moox", "references", "factor-dsl.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	text := string(raw)
	const sectionHeader = "## 11. WorldQuant BRAIN 常用写法对照与等价配方"
	start := strings.Index(text, sectionHeader)
	if start < 0 {
		t.Fatalf("section %q not found in %s", sectionHeader, docPath)
	}
	section := text[start+len(sectionHeader):]
	if next := strings.Index(section, "\n## "); next >= 0 {
		section = section[:next]
	}

	var blocks []string
	lines := strings.Split(section, "\n")
	inYAML := false
	var buf []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inYAML {
			if trimmed == "```yaml" {
				inYAML = true
				buf = buf[:0]
			}
			continue
		}
		if trimmed == "```" {
			inYAML = false
			blocks = append(blocks, strings.Join(buf, "\n")+"\n")
			continue
		}
		buf = append(buf, line)
	}
	if inYAML {
		t.Fatalf("unclosed ```yaml block in section 11 of %s", docPath)
	}
	if len(blocks) < 6 {
		t.Fatalf("expected at least 6 yaml blocks in section 11, got %d", len(blocks))
	}
	for i, spec := range blocks {
		t.Run(fmt.Sprintf("block_%02d", i+1), func(t *testing.T) {
			if _, err := factorexpr.Compile(spec); err != nil {
				t.Fatalf("section 11 yaml block #%d failed to compile: %v\n---\n%s", i+1, err, spec)
			}
		})
	}
}

// TestBrainFirstClassOpsMatchComposedRecipes 验证新增的四个一等算子（cs_winsorize、gs_winsorize、
// ts_reg_beta、ts_reg_resid）与等价组合配方逐点一致（误差 < 1e-12），且覆盖单样本、常值、NaN 与零方差边界。
func TestBrainFirstClassOpsMatchComposedRecipes(t *testing.T) {
	const tol = 1e-12

	// 1. cs_winsorize(x, 3) 与等价配方一致
	t.Run("cs_winsorize_parity", func(t *testing.T) {
		fBuiltin, err := factorexpr.Compile("output: cs_winsorize(x, 3)\n")
		if err != nil {
			t.Fatalf("compile builtin: %v", err)
		}
		fComposed, err := factorexpr.Compile(`let:
  mu: cs_mean(x)
  sd: fill_nan(cs_std(x), 0)
output: where(is_nan(x), nan, where(sd > 0, clip(x, mu - 3 * sd, mu + 3 * sd), x))
`)
		if err != nil {
			t.Fatalf("compile composed: %v", err)
		}
		prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
			{Key: "builtin", FactorID: "builtin", Factor: fBuiltin},
			{Key: "composed", FactorID: "composed", Factor: fComposed},
		})
		if err != nil {
			t.Fatalf("NewProgram: %v", err)
		}
		subs := make([]string, 14)
		for i := range subs {
			subs[i] = fmt.Sprintf("S%02d", i+1)
		}
		// tm=0 含极端离群值与 NaN；tm=1 全常值；tm=2 仅 1 个有效值
		panel := buildTestPanel(t, 3, []string{"x"}, subs, func(s int, _ string, tm int) map[string]float64 {
			switch tm {
			case 0:
				if s == 13 {
					return map[string]float64{"x": math.NaN()}
				}
				if s == 12 {
					return map[string]float64{"x": 500.0}
				}
				return map[string]float64{"x": float64(s + 1)}
			case 1:
				if s == 13 {
					return map[string]float64{"x": math.NaN()}
				}
				return map[string]float64{"x": 9.5}
			default:
				if s == 0 {
					return map[string]float64{"x": 42.0}
				}
				return map[string]float64{"x": math.NaN()}
			}
		})
		res := runBrainProgram(t, prog, panel, 0, 2)
		for tm := 0; tm < 3; tm++ {
			for s := range subs {
				assertNearOrNaN(t, fmt.Sprintf("tm=%d %s", tm, subs[s]), res.Value(0, s, tm), res.Value(1, s, tm), tol)
			}
		}
	})

	// 2. gs_winsorize(x, 3, g) 与等价配方一致（含动态分桶、混合 NaN、单样本组、常值组、全 NaN 组、g=NaN）
	t.Run("gs_winsorize_parity", func(t *testing.T) {
		fBuiltin, err := factorexpr.Compile("output: gs_winsorize(x, 3, g)\n")
		if err != nil {
			t.Fatalf("compile builtin: %v", err)
		}
		fComposed, err := factorexpr.Compile(`let:
  mu: gs_mean(x, g)
  cnt: gs_count(not is_nan(x), g)
  d: x - mu
  sd: where(cnt >= 2, sqrt(gs_sum(d * d, g) / (cnt - 1)), 0)
output: where(is_nan(x) or is_nan(g), nan, where(sd > 0, clip(x, mu - 3 * sd, mu + 3 * sd), x))
`)
		if err != nil {
			t.Fatalf("compile composed: %v", err)
		}
		prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
			{Key: "builtin", FactorID: "builtin", Factor: fBuiltin},
			{Key: "composed", FactorID: "composed", Factor: fComposed},
		})
		if err != nil {
			t.Fatalf("NewProgram: %v", err)
		}
		subs := make([]string, 20)
		for i := range subs {
			subs[i] = fmt.Sprintf("S%02d", i+1)
		}
		panel := buildTestPanel(t, 1, []string{"x", "g"}, subs, func(s int, _ string, _ int) map[string]float64 {
			switch {
			case s < 12:
				v := float64(s + 1)
				if s == 11 {
					v = 300.0
				}
				return map[string]float64{"x": v, "g": 10}
			case s == 12:
				return map[string]float64{"x": math.NaN(), "g": 10}
			case s == 13:
				return map[string]float64{"x": 7.5, "g": 20}
			case s == 14 || s == 15:
				return map[string]float64{"x": 3.0, "g": 30}
			case s == 16:
				return map[string]float64{"x": 6.0, "g": 40}
			case s == 17:
				return map[string]float64{"x": math.NaN(), "g": 40}
			case s == 18:
				return map[string]float64{"x": math.NaN(), "g": 50}
			default:
				return map[string]float64{"x": 5.0, "g": math.NaN()}
			}
		})
		res := runBrainProgram(t, prog, panel, 0, 0)
		for s := range subs {
			assertNearOrNaN(t, subs[s], res.Value(0, s, 0), res.Value(1, s, 0), tol)
		}
	})

	// 3. ts_reg_beta(y, x, 20) / ts_reg_resid(y, x, 20) 与等价组合配方一致
	t.Run("ts_reg_parity", func(t *testing.T) {
		fBuiltin, err := factorexpr.Compile(`let:
  ret: pct_change(close, 1)
  mkt: pct_change(cs_ref(close, "BTC-USDT"), 1)
outputs:
  beta: ts_reg_beta(ret, mkt, 20)
  resid: ts_reg_resid(ret, mkt, 20)
`)
		if err != nil {
			t.Fatalf("compile builtin: %v", err)
		}
		fComposed, err := factorexpr.Compile(`let:
  ret: pct_change(close, 1)
  mkt: pct_change(cs_ref(close, "BTC-USDT"), 1)
  b: ts_cov(ret, mkt, 20) / ts_var(mkt, 20)
  a: ts_mean(ret, 20) - b * ts_mean(mkt, 20)
outputs:
  beta: b
  resid: ret - (a + b * mkt)
`)
		if err != nil {
			t.Fatalf("compile composed: %v", err)
		}
		prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{
			{Key: "builtin", FactorID: "builtin", Factor: fBuiltin},
			{Key: "composed", FactorID: "composed", Factor: fComposed},
		})
		if err != nil {
			t.Fatalf("NewProgram: %v", err)
		}
		subs := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT"}
		const length = 50
		px := map[string][]float64{
			"BTC-USDT": make([]float64, length),
			"ETH-USDT": make([]float64, length),
			"SOL-USDT": make([]float64, length),
		}
		px["BTC-USDT"][0], px["ETH-USDT"][0], px["SOL-USDT"][0] = 50000, 3000, 150
		for tm := 1; tm < length; tm++ {
			m := 0.01*math.Sin(float64(tm)*0.6) + 0.004*math.Cos(float64(tm)*1.7)
			if tm >= 28 {
				m = 0 // 构造零方差段验证同返 NaN
			}
			px["BTC-USDT"][tm] = px["BTC-USDT"][tm-1] * (1 + m)
			px["ETH-USDT"][tm] = px["ETH-USDT"][tm-1] * (1 + 0.002 + 1.5*m)
			px["SOL-USDT"][tm] = px["SOL-USDT"][tm-1] * (1 - 0.001 + 1.8*m + 0.003*math.Sin(float64(tm)*2.3))
		}
		panel := buildTestPanel(t, length, []string{"close"}, subs, func(_ int, sub string, tm int) map[string]float64 {
			return map[string]float64{"close": px[sub][tm]}
		})
		res := runBrainProgram(t, prog, panel, 20, length-1)
		// Columns: 0=builtin beta, 1=builtin resid, 2=composed beta, 3=composed resid
		for tm := 20; tm < length; tm++ {
			for s := range subs {
				assertNearOrNaN(t, fmt.Sprintf("tm=%d %s beta", tm, subs[s]), res.Value(0, s, tm), res.Value(2, s, tm), tol)
				assertNearOrNaN(t, fmt.Sprintf("tm=%d %s resid", tm, subs[s]), res.Value(1, s, tm), res.Value(3, s, tm), tol)
			}
		}
	})
}
