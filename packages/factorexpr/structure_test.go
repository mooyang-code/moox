package factorexpr

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

func TestFactorStatsAccuracy(t *testing.T) {
	// nil 因子与含 nil Output.Root 的手工 AST 均安全不 panic。
	var nilFactor *Factor
	if got := nilFactor.Stats(); got != (ComplexityStats{}) {
		t.Fatalf("nil factor stats = %+v, want zero", got)
	}
	nilRootFactor := &Factor{Outputs: []Output{{Name: "a", Root: nil}}}
	if got := nilRootFactor.Stats(); got != (ComplexityStats{}) {
		t.Fatalf("nil root stats = %+v, want zero", got)
	}

	// 单叶节点：output: close -> TreeNodes=1, UniqueNodes=1, MaxDepth=1, InputColumnCount=1, Lookback=1。
	leaf := mustCompile(t, "output: close\n")
	wantLeaf := ComplexityStats{
		TreeNodes:        1,
		UniqueNodes:      1,
		MaxDepth:         1,
		ParamCount:       0,
		InputColumnCount: 1,
		CrossSectionOps:  0,
		Lookback:         1,
	}
	if got := leaf.Stats(); got != wantLeaf {
		t.Fatalf("leaf stats = %+v, want %+v", got, wantLeaf)
	}

	// 带 let 复用与内联重复表达式应得出完全相同的复杂度统计：
	// let x = close + open (3 节点)，output = x * x (TreeNodes=7, UniqueNodes=4, MaxDepth=3)。
	withLet := mustCompile(t, "let:\n  x: close + open\noutput: x * x\n")
	inlineDup := mustCompile(t, "output: (close + open) * (close + open)\n")
	wantDup := ComplexityStats{
		TreeNodes:        7,
		UniqueNodes:      4,
		MaxDepth:         3,
		ParamCount:       0,
		InputColumnCount: 2,
		CrossSectionOps:  0,
		Lookback:         1,
	}
	if got := withLet.Stats(); got != wantDup {
		t.Fatalf("withLet stats = %+v, want %+v", got, wantDup)
	}
	if got := inlineDup.Stats(); got != wantDup {
		t.Fatalf("inlineDup stats = %+v, want %+v", got, wantDup)
	}

	// 含参数、时序回看与多个截面算子（含父节点 add 不应误计入 CrossSectionOps）：
	complexFactor := mustCompile(t, `
params:
  w: {type: int, min: 5, max: 50, default: 20}
let:
  r: cs_rank(ts_mean(close, w))
  z: cs_zscore(volume)
output: (r + delay(r, 5)) + z
`)
	wantComplex := ComplexityStats{
		TreeNodes:        11,
		UniqueNodes:      8,
		MaxDepth:         6,
		ParamCount:       1,
		InputColumnCount: 2,
		CrossSectionOps:  2,
		Lookback:         55,
	}
	if got := complexFactor.Stats(); got != wantComplex {
		t.Fatalf("complex stats = %+v, want %+v", got, wantComplex)
	}

	// 多输出因子跨输出共享节点。
	multiOut := mustCompile(t, `
outputs:
  a: gs_rank(close, industry)
  b: ts_mean(close, 10)
`)
	wantMulti := ComplexityStats{
		TreeNodes:        5,
		UniqueNodes:      4,
		MaxDepth:         2,
		ParamCount:       0,
		InputColumnCount: 2,
		CrossSectionOps:  1,
		Lookback:         10,
	}
	if got := multiOut.Stats(); got != wantMulti {
		t.Fatalf("multiOut stats = %+v, want %+v", got, wantMulti)
	}
}

func TestCanonicalStructureHashFormatAndNil(t *testing.T) {
	var nilFactor *Factor
	if got := nilFactor.CanonicalStructureHash(false); got != "" {
		t.Fatalf("nil hash = %q, want empty", got)
	}
	h := mustCompile(t, "output: close + open\n").CanonicalStructureHash(false)
	if !strings.HasPrefix(h, "sha256:") || len(h) != len("sha256:")+64 {
		t.Fatalf("unexpected hash format: %q", h)
	}
}

func TestCanonicalStructureHashCommutativityAssociativityAndSynonyms(t *testing.T) {
	equalPairs := []struct {
		name string
		a    string
		b    string
	}{
		{
			name: "add 交换律",
			a:    "output: close + open\n",
			b:    "output: open + close\n",
		},
		{
			name: "mul 交换律",
			a:    "output: close * volume\n",
			b:    "output: volume * close\n",
		},
		{
			name: "add 结合律与重排",
			a:    "output: (close + open) + high\n",
			b:    "output: high + (open + close)\n",
		},
		{
			name: "mul 结合律与重排",
			a:    "output: (close * open) * volume\n",
			b:    "output: volume * (open * close)\n",
		},
		{
			name: "and 结合律与交换律",
			a:    "output: where((close > open && high > low) && volume > 0, close, open)\n",
			b:    "output: where(volume > 0 && (high > low && close > open), close, open)\n",
		},
		{
			name: "or 结合律与交换律",
			a:    "output: where((close > open || high > low) || volume > 0, 1, 0)\n",
			b:    "output: where(volume > 0 || (high > low || close > open), 1, 0)\n",
		},
		{
			name: "min/max 交换律",
			a:    "output: max(close, open) + min(high, low)\n",
			b:    "output: min(low, high) + max(open, close)\n",
		},
		{
			name: "eq/ne 交换律",
			a:    "output: where(close == open || high != low, close, open)\n",
			b:    "output: where(low != high || open == close, close, open)\n",
		},
		{
			name: "ts_corr 交换律",
			a:    "output: ts_corr(close, volume, 20)\n",
			b:    "output: ts_corr(volume, close, 20)\n",
		},
		{
			name: "ts_cov 交换律",
			a:    "output: ts_cov(close, volume, 20)\n",
			b:    "output: ts_cov(volume, close, 20)\n",
		},
		{
			name: "cs_corr 与 relaxed 相关交换律",
			a:    "output: cs_corr(close, volume) + ts_corr_relaxed(open, high, 20, 5) + ts_cov_relaxed(low, close, 20, 5)\n",
			b:    "output: ts_cov_relaxed(close, low, 20, 5) + ts_corr_relaxed(high, open, 20, 5) + cs_corr(volume, close)\n",
		},
		{
			name: "let 内联与常量折叠等价",
			a:    "let:\n  s: close + open\noutput: s + high + (2 + 3)\n",
			b:    "output: 5 + high + (open + close)\n",
		},
		{
			name: "pow 与 power 同义算子归一",
			a:    "output: close ** 2\n",
			b:    "output: power(close, 2)\n",
		},
		{
			name: "gt 与 lt 镜像比较归一",
			a:    "output: where(close > open, 1, 0)\n",
			b:    "output: where(open < close, 1, 0)\n",
		},
		{
			name: "ge 与 le 镜像比较归一",
			a:    "output: where(close >= open, 1, 0)\n",
			b:    "output: where(open <= close, 1, 0)\n",
		},
		{
			name: "忽略未引用死参数声明",
			a:    "output: close + open\n",
			b:    "params: {dead: {type: int, min: 1, max: 10, default: 5}}\noutput: open + close\n",
		},
	}

	for _, tc := range equalPairs {
		fa := mustCompile(t, tc.a)
		fb := mustCompile(t, tc.b)
		if fa.CanonicalStructureHash(false) != fb.CanonicalStructureHash(false) {
			t.Errorf("%s: ignoreNumericLiterals=false 期望哈希一致，但得到不同", tc.name)
		}
		if fa.CanonicalStructureHash(true) != fb.CanonicalStructureHash(true) {
			t.Errorf("%s: ignoreNumericLiterals=true 期望哈希一致，但得到不同", tc.name)
		}
	}
}

func TestCanonicalStructureHashDistinguishesAsymmetricSignAndHistory(t *testing.T) {
	differentPairs := []struct {
		name string
		a    string
		b    string
	}{
		{
			name: "sub 非对称",
			a:    "output: close - open\n",
			b:    "output: open - close\n",
		},
		{
			name: "div 非对称",
			a:    "output: close / open\n",
			b:    "output: open / close\n",
		},
		{
			name: "mod 非对称",
			a:    "output: close % open\n",
			b:    "output: open % close\n",
		},
		{
			name: "power 非对称",
			a:    "output: power(close, open)\n",
			b:    "output: power(open, close)\n",
		},
		{
			name: "lt 方向非对称",
			a:    "output: where(close < open, close, open)\n",
			b:    "output: where(open < close, close, open)\n",
		},
		{
			name: "ts_reg_beta 非对称",
			a:    "output: ts_reg_beta(close, volume, 20)\n",
			b:    "output: ts_reg_beta(volume, close, 20)\n",
		},
		{
			name: "where 分支非对称",
			a:    "output: where(close > open, high, low)\n",
			b:    "output: where(close > open, low, high)\n",
		},
		{
			name: "输入列不同",
			a:    "output: ts_mean(close, 20)\n",
			b:    "output: ts_mean(open, 20)\n",
		},
		{
			name: "布尔常量与 nan 区分",
			a:    "output: where(close > open, close, nan)\n",
			b:    "output: where(close > open, close, 0)\n",
		},
		{
			name: "cs_ref 标的字面量区分",
			a:    "output: close - cs_ref(close, \"BTC-USDT\")\n",
			b:    "output: close - cs_ref(close, \"ETH-USDT\")\n",
		},
		{
			name: "多空正负系数反向因子不碰撞",
			a:    "output: 1.5 * pct_change(close, 20)\n",
			b:    "output: -1.5 * pct_change(close, 20)\n",
		},
		{
			name: "where 多空符号反向不碰撞",
			a:    "output: where(pct_change(close, 5) > 0, 1, -1)\n",
			b:    "output: where(pct_change(close, 5) > 0, -1, 1)\n",
		},
		{
			name: "power 正负指数不碰撞",
			a:    "output: power(close, 2)\n",
			b:    "output: power(close, -1)\n",
		},
		{
			name: "power 正与零指数不碰撞",
			a:    "output: power(close, 2)\n",
			b:    "output: power(close, 0)\n",
		},
		{
			name: "cross_section_history observed 与 current 区分",
			a:    "cross_section_history: observed\noutput: cs_rank(close)\n",
			b:    "cross_section_history: current\noutput: cs_rank(close)\n",
		},
		{
			name: "结合律操作数重数区分",
			a:    "output: close + close + open\n",
			b:    "output: close + open\n",
		},
	}

	for _, tc := range differentPairs {
		fa := mustCompile(t, tc.a)
		fb := mustCompile(t, tc.b)
		if fa.CanonicalStructureHash(false) == fb.CanonicalStructureHash(false) {
			t.Errorf("%s: ignoreNumericLiterals=false 期望哈希不同，但碰撞了", tc.name)
		}
		if fa.CanonicalStructureHash(true) == fb.CanonicalStructureHash(true) {
			t.Errorf("%s: ignoreNumericLiterals=true 期望哈希不同，但碰撞了", tc.name)
		}
	}
}

func TestCanonicalStructureHashIgnoreNumericLiterals(t *testing.T) {
	variantPairs := []struct {
		name string
		a    string
		b    string
	}{
		{
			name: "修改滚动窗口长度",
			a:    "output: ts_rank(close / ts_mean(close, 10) - 1, 10)\n",
			b:    "output: ts_rank(close / ts_mean(close, 25) - 1, 30)\n",
		},
		{
			name: "修改同号线性系数常量并交换加法顺序",
			a:    "output: 0.3 * ts_zscore(close, 20) + 0.7 * ts_zscore(volume, 10)\n",
			b:    "output: ts_zscore(volume, 30) * 1.5 + ts_zscore(close, 60) * 2.5\n",
		},
		{
			name: "修改负系数幅度但保留负号方向",
			a:    "output: -1.5 * pct_change(close, 10)\n",
			b:    "output: -3.0 * pct_change(close, 25)\n",
		},
		{
			name: "修改分位点与截断浮点字面量",
			a:    "output: cs_winsorize(ts_quantile(close, 20, 0.8), 3)\n",
			b:    "output: cs_winsorize(ts_quantile(close, 40, 0.9), 4.5)\n",
		},
		{
			name: "修改参数声明上下界与默认值",
			a:    "params: {w: {type: int, min: 5, max: 30, default: 10}}\noutput: ts_mean(close, w) * 2\n",
			b:    "params: {w: {type: int, min: 10, max: 60, default: 20}}\noutput: ts_mean(close, w) * 5\n",
		},
		{
			name: "参数重命名 w1 -> w2 归并",
			a:    "params: {w1: {type: int, min: 5, max: 50, default: 10}}\noutput: ts_mean(close, w1)\n",
			b:    "params: {w2: {type: int, min: 5, max: 50, default: 20}}\noutput: ts_mean(close, w2)\n",
		},
		{
			name: "窗口抽取为参数与硬编码字面量归并",
			a:    "params: {w: {type: int, min: 5, max: 50, default: 10}}\noutput: ts_mean(close, w)\n",
			b:    "output: ts_mean(close, 20)\n",
		},
		{
			name: "系数抽取为正参数与正字面量归并",
			a:    "params: {k: {type: float, min: 0.1, max: 10, default: 1.5}}\noutput: k * close\n",
			b:    "output: 2.5 * close\n",
		},
	}

	for _, tc := range variantPairs {
		fa := mustCompile(t, tc.a)
		fb := mustCompile(t, tc.b)
		if fa.CanonicalStructureHash(false) == fb.CanonicalStructureHash(false) {
			t.Errorf("%s: ignoreNumericLiterals=false 应当区分数值/窗口/参数变体", tc.name)
		}
		if fa.CanonicalStructureHash(true) != fb.CanonicalStructureHash(true) {
			t.Errorf("%s: ignoreNumericLiterals=true 应当将纯改窗口/系数/参数名变体归并到同一结构哈希", tc.name)
		}
	}
}

func TestCanonicalStructureHashLinearMemoryAndSharedDAGSafety(t *testing.T) {
	// 1. 2000 层深层链式 let（合法且 size <= MaxFactorNodes=4096）：
	// Merkle 节点哈希保证线性内存，分配总量远低于 O(N²) 字符串缓存（~40MB）。
	var b strings.Builder
	b.WriteString("let:\n")
	b.WriteString("  v0: abs(close)\n")
	for i := 1; i < 2000; i++ {
		fmt.Fprintf(&b, "  v%d: abs(v%d)\n", i, i-1)
	}
	b.WriteString("output: v1999\n")
	deep := mustCompile(t, b.String())

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	h1 := deep.CanonicalStructureHash(false)
	h2 := deep.CanonicalStructureHash(true)
	runtime.ReadMemStats(&after)

	if !strings.HasPrefix(h1, "sha256:") || h1 != h2 {
		t.Fatalf("unexpected deep chain hashes: %q vs %q", h1, h2)
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 16<<20 {
		t.Fatalf("deep let chain allocated %d bytes (> 16MB), expected O(N) linear memory", allocated)
	}

	// 2. 手工构造 35 层共享 add DAG（2^35 展开叶节点）：拓扑路径计数在微秒级完成，不发生指数 OOM。
	dag := newColumn("close")
	for i := 0; i < 35; i++ {
		dag = &Node{Op: "add", Kind: KindNumber, Args: []*Node{dag, dag}}
	}
	dagFactor := &Factor{
		Spec:    &Spec{Outputs: []Binding{{Name: ""}}},
		Outputs: []Output{{Root: dag}},
	}
	hDAG := dagFactor.CanonicalStructureHash(false)
	if !strings.HasPrefix(hDAG, "sha256:") || len(hDAG) != len("sha256:")+64 {
		t.Fatalf("unexpected shared DAG hash: %q", hDAG)
	}
	stats := dagFactor.Stats()
	if stats.UniqueNodes != 36 || stats.MaxDepth != 36 {
		t.Fatalf("shared DAG stats = %+v, want UniqueNodes=36 MaxDepth=36", stats)
	}
}
