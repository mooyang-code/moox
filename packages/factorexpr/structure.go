package factorexpr

import (
	"bytes"
	"crypto/sha256"
	encbinary "encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ComplexityStats 描述编译后因子的表达式树复杂度与结构统计，用于离线复杂度门禁与研究审计。
type ComplexityStats struct {
	TreeNodes        int `json:"tree_nodes"`
	UniqueNodes      int `json:"unique_nodes"`
	MaxDepth         int `json:"max_depth"`
	ParamCount       int `json:"param_count"`
	InputColumnCount int `json:"input_column_count"`
	CrossSectionOps  int `json:"cross_section_ops"`
	Lookback         int `json:"lookback"`
}

// Stats 统计已编译因子的展开节点数、去重节点数、最大树深、参数个数、输入列数、截面算子数与最坏回看。
// 去重节点数与截面算子数按公共子表达式去重后的计算图口径计算，不受 let 写法或内联展开差异影响。
func (f *Factor) Stats() ComplexityStats {
	if f == nil {
		return ComplexityStats{}
	}

	treeMemo := make(map[*Node]int)
	depthMemo := make(map[*Node]int)
	visitingTree := make(map[*Node]bool)
	visitingDepth := make(map[*Node]bool)

	var countTree func(*Node) int
	countTree = func(n *Node) int {
		if n == nil {
			return 0
		}
		if c, ok := treeMemo[n]; ok {
			return c
		}
		if visitingTree[n] {
			return 0
		}
		visitingTree[n] = true
		c := 1
		for _, arg := range n.Args {
			sub := countTree(arg)
			if c > math.MaxInt-sub {
				c = math.MaxInt
			} else {
				c += sub
			}
		}
		delete(visitingTree, n)
		treeMemo[n] = c
		return c
	}

	var nodeDepth func(*Node) int
	nodeDepth = func(n *Node) int {
		if n == nil {
			return 0
		}
		if d, ok := depthMemo[n]; ok {
			return d
		}
		if visitingDepth[n] {
			return 0
		}
		visitingDepth[n] = true
		childMax := 0
		for _, arg := range n.Args {
			childMax = max(childMax, nodeDepth(arg))
		}
		delete(visitingDepth, n)
		d := childMax + 1
		depthMemo[n] = d
		return d
	}

	interned := make(map[string]int)
	internMemo := make(map[*Node]int)
	visitingIntern := make(map[*Node]bool)
	crossSectionOps := 0

	var intern func(*Node) int
	intern = func(n *Node) int {
		if n == nil {
			return -1
		}
		if idx, ok := internMemo[n]; ok {
			return idx
		}
		if visitingIntern[n] {
			return -1
		}
		visitingIntern[n] = true
		argIDs := make([]int, len(n.Args))
		for i, arg := range n.Args {
			argIDs[i] = intern(arg)
		}
		delete(visitingIntern, n)

		key := statsNodeKey(n, argIDs)
		idx, ok := interned[key]
		if !ok {
			idx = len(interned)
			interned[key] = idx
			if n.Function != nil && n.Function.Category == CategoryCrossSection {
				crossSectionOps++
			}
		}
		internMemo[n] = idx
		return idx
	}

	treeNodes := 0
	maxDepth := 0
	for _, out := range f.Outputs {
		if out.Root == nil {
			continue
		}
		sub := countTree(out.Root)
		if treeNodes > math.MaxInt-sub {
			treeNodes = math.MaxInt
		} else {
			treeNodes += sub
		}
		maxDepth = max(maxDepth, nodeDepth(out.Root))
		intern(out.Root)
	}

	return ComplexityStats{
		TreeNodes:        treeNodes,
		UniqueNodes:      len(interned),
		MaxDepth:         maxDepth,
		ParamCount:       len(f.Params),
		InputColumnCount: len(f.InputColumns),
		CrossSectionOps:  crossSectionOps,
		Lookback:         f.Lookback,
	}
}

func statsNodeKey(node *Node, argIDs []int) string {
	var b strings.Builder
	b.WriteString(node.Op)
	switch node.Op {
	case OpColumn:
		b.WriteString(":" + node.Column)
	case OpConst:
		b.WriteString(":" + strconv.Itoa(int(node.Kind)) + ":" + formatConst(node))
	case OpParam:
		b.WriteString(":" + node.Param)
	}
	b.WriteByte('(')
	for i, arg := range argIDs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(arg))
	}
	if node.Subject != "" {
		b.WriteString(";s=" + strconv.Quote(node.Subject))
	}
	b.WriteString(";")
	for i, value := range node.Ints {
		if i < len(node.IntParams) && node.IntParams[i] != "" {
			b.WriteString("$" + node.IntParams[i] + ",")
			continue
		}
		b.WriteString(strconv.Itoa(value) + ",")
	}
	b.WriteString(";")
	for i, value := range node.Floats {
		if i < len(node.FloatParams) && node.FloatParams[i] != "" {
			b.WriteString("$" + node.FloatParams[i] + ",")
			continue
		}
		b.WriteString(formatFloat(value) + ",")
	}
	b.WriteByte(')')
	return b.String()
}

// associativeOps 标记支持结合律展平的二元算子。
var associativeOps = map[string]bool{
	"add": true,
	"mul": true,
	"and": true,
	"or":  true,
}

// symmetricOps 标记操作数顺序无关的对称算子。
var symmetricOps = map[string]bool{
	"add":             true,
	"mul":             true,
	"and":             true,
	"or":              true,
	"min":             true,
	"max":             true,
	"eq":              true,
	"ne":              true,
	"ts_corr":         true,
	"ts_cov":          true,
	"ts_corr_relaxed": true,
	"ts_cov_relaxed":  true,
	"cs_corr":         true,
}

const (
	maskedNumPosToken = "#NUM+"
	maskedNumNegToken = "#NUM-"
	maskedIntPosToken = "#INT+"
	maskedIntNegToken = "#INT-"
)

// CanonicalStructureHash 在已内联 let 与常量折叠后的 IR 节点上计算规范结构指纹（格式为 "sha256:<64位小写十六进制>"）：
//   - 规范化同义算子与镜像比较（pow -> power，gt(a,b) -> lt(b,a)，ge(a,b) -> le(b,a)）；
//   - 以 DAG 拓扑路径计数方式展平结合律链（add / mul / and / or），避免共享子图指数展开；
//   - 对对称运算（add / mul / and / or / min / max / eq / ne / ts_corr / ts_cov 等）的操作数按定长 Merkle 哈希键排序；
//   - 内部节点采用定长 SHA-256 Merkle 记忆化，确保深层链式 let 保持 O(N) 线性内存；
//   - 顶层纳入 ObservedHistory 截面语义，且仅纳入被输出实际引用的参数声明（彻底忽略未引用死参数）；
//   - 当 ignoreNumericLiterals 为真时，省略参数声明名与上下界，将窗口/浮点参数槽与对应字面量统一按正/零/负三态归并
//     （#NUM+/0/#NUM-、#INT+/0/#INT-），既拦截纯改窗口、改系数或改参数名的重复变体，又保证多空反向因子不发生哈希碰撞。
func (f *Factor) CanonicalStructureHash(ignoreNumericLiterals bool) string {
	if f == nil {
		return ""
	}

	h := sha256.New()
	writeHashStr(h, "structure-v2")
	writeHashStr(h, ExprVersion)
	if f.ObservedHistory() {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}

	if !ignoreNumericLiterals && len(f.Params) > 0 {
		referenced := collectReferencedParams(f.Outputs)
		var usedParams []Param
		for _, param := range f.Params {
			if referenced[param.Name] {
				usedParams = append(usedParams, param)
			}
		}
		sort.Slice(usedParams, func(i, j int) bool { return usedParams[i].Name < usedParams[j].Name })
		writeHashUint64(h, uint64(len(usedParams)))
		for _, param := range usedParams {
			decl := fmt.Sprintf("$%s %s [%s, %s] = %s",
				param.Name, param.Type, formatFloat(param.Min), formatFloat(param.Max), formatFloat(param.Default))
			writeHashStr(h, decl)
		}
	} else {
		writeHashUint64(h, 0)
	}

	memo := make(map[*Node][32]byte)
	visiting := make(map[*Node]bool)
	writeHashUint64(h, uint64(len(f.Outputs)))
	for _, out := range f.Outputs {
		label := out.Name
		if f.SingleOutput() {
			label = "output"
		}
		writeHashStr(h, label)
		digest := merkleStructureNode(out.Root, ignoreNumericLiterals, memo, visiting)
		h.Write(digest[:])
	}

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func collectReferencedParams(outputs []Output) map[string]bool {
	referenced := make(map[string]bool)
	visited := make(map[*Node]bool)
	var walk func(*Node)
	walk = func(n *Node) {
		if n == nil || visited[n] {
			return
		}
		visited[n] = true
		if n.Op == OpParam && n.Param != "" {
			referenced[n.Param] = true
		}
		for _, name := range n.IntParams {
			if name != "" {
				referenced[name] = true
			}
		}
		for _, name := range n.FloatParams {
			if name != "" {
				referenced[name] = true
			}
		}
		for _, arg := range n.Args {
			walk(arg)
		}
	}
	for _, out := range outputs {
		walk(out.Root)
	}
	return referenced
}

func merkleStructureNode(n *Node, ignoreNumericLiterals bool, memo map[*Node][32]byte, visiting map[*Node]bool) [32]byte {
	if n == nil {
		return sha256.Sum256([]byte{'0'})
	}
	if cached, ok := memo[n]; ok {
		return cached
	}
	if visiting[n] {
		return sha256.Sum256([]byte{'R'})
	}
	visiting[n] = true
	defer delete(visiting, n)

	h := sha256.New()
	switch n.Op {
	case OpColumn:
		h.Write([]byte{'C'})
		writeHashStr(h, n.Column)
	case OpConst:
		h.Write([]byte{'K', byte(n.Kind)})
		writeHashStr(h, formatStructureConst(n, ignoreNumericLiterals))
	case OpParam:
		if ignoreNumericLiterals {
			// 与数值常量共用同一正/零/负符号三态域，使参数化系数与字面量系数归并至同一结构指纹。
			h.Write([]byte{'K', byte(KindNumberConst)})
			writeHashStr(h, maskFloatSign(n.Value))
		} else {
			h.Write([]byte{'P'})
			writeHashStr(h, "$"+n.Param)
		}
	default:
		op := normalizeStructureOp(n.Op)
		if associativeOps[op] {
			leafCounts := collectAssociativeLeafCounts(n, op)
			digestCounts := make(map[[32]byte]uint64, len(leafCounts))
			for leaf, cnt := range leafCounts {
				d := merkleStructureNode(leaf, ignoreNumericLiterals, memo, visiting)
				digestCounts[d] = satAddUint64(digestCounts[d], cnt)
			}
			keys := make([][32]byte, 0, len(digestCounts))
			for d := range digestCounts {
				keys = append(keys, d)
			}
			slices.SortFunc(keys, func(a, b [32]byte) int {
				return bytes.Compare(a[:], b[:])
			})
			h.Write([]byte{'A'})
			writeHashStr(h, op)
			writeHashUint64(h, uint64(len(keys)))
			for _, d := range keys {
				h.Write(d[:])
				writeHashUint64(h, digestCounts[d])
			}
		} else {
			operands := n.Args
			if (n.Op == "gt" || n.Op == "ge") && len(operands) == 2 {
				operands = []*Node{operands[1], operands[0]}
			}

			argHashes := make([][32]byte, len(operands))
			for i, arg := range operands {
				argHashes[i] = merkleStructureNode(arg, ignoreNumericLiterals, memo, visiting)
			}
			if symmetricOps[op] {
				slices.SortFunc(argHashes, func(a, b [32]byte) int {
					return bytes.Compare(a[:], b[:])
				})
			}

			h.Write([]byte{'O'})
			writeHashStr(h, op)
			writeHashUint64(h, uint64(len(argHashes)))
			for _, d := range argHashes {
				h.Write(d[:])
			}
			writeHashStr(h, n.Subject)
			writeHashUint64(h, uint64(len(n.Ints)))
			for i, value := range n.Ints {
				if !ignoreNumericLiterals && i < len(n.IntParams) && n.IntParams[i] != "" {
					writeHashStr(h, "$"+n.IntParams[i])
					continue
				}
				if ignoreNumericLiterals {
					writeHashStr(h, maskIntSign(value))
					continue
				}
				writeHashStr(h, strconv.Itoa(value))
			}
			writeHashUint64(h, uint64(len(n.Floats)))
			for i, value := range n.Floats {
				if !ignoreNumericLiterals && i < len(n.FloatParams) && n.FloatParams[i] != "" {
					writeHashStr(h, "$"+n.FloatParams[i])
					continue
				}
				if ignoreNumericLiterals {
					writeHashStr(h, maskFloatSign(value))
					continue
				}
				writeHashStr(h, formatFloat(value))
			}
		}
	}

	var digest [32]byte
	copy(digest[:], h.Sum(nil))
	memo[n] = digest
	return digest
}

func normalizeStructureOp(op string) string {
	switch op {
	case "pow":
		return "power"
	case "gt":
		return "lt"
	case "ge":
		return "le"
	default:
		return op
	}
}

// collectAssociativeLeafCounts 通过 DAG 拓扑路径计数汇总结合律链中各非 op 操作数的出现重数，
// 对任意共享子图保持 O(V+E) 时间与 O(V) 内存，防止共享 DAG 触发指数展开。
func collectAssociativeLeafCounts(root *Node, op string) map[*Node]uint64 {
	var postOrder []*Node
	state := make(map[*Node]uint8) // 0=未访问, 1=访问中, 2=已完成

	var dfs func(*Node)
	dfs = func(u *Node) {
		if u == nil || u.Op != op || state[u] != 0 {
			return
		}
		state[u] = 1
		for _, arg := range u.Args {
			if arg != nil && arg.Op == op {
				dfs(arg)
			}
		}
		state[u] = 2
		postOrder = append(postOrder, u)
	}
	dfs(root)

	ways := make(map[*Node]uint64, len(postOrder))
	ways[root] = 1
	leafCounts := make(map[*Node]uint64)

	// 逆后序即拓扑序：从根向下累加每个 op 节点与叶操作数的路径重数。
	for i := len(postOrder) - 1; i >= 0; i-- {
		u := postOrder[i]
		w := ways[u]
		if w == 0 {
			continue
		}
		for _, arg := range u.Args {
			if arg != nil && arg.Op == op {
				ways[arg] = satAddUint64(ways[arg], w)
			} else {
				leafCounts[arg] = satAddUint64(leafCounts[arg], w)
			}
		}
	}
	return leafCounts
}

func satAddUint64(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

func formatStructureConst(n *Node, ignoreNumericLiterals bool) string {
	if n.Kind == KindBoolConst {
		if n.Value != 0 {
			return "true"
		}
		return "false"
	}
	if math.IsNaN(n.Value) {
		return NaNLiteral
	}
	if ignoreNumericLiterals {
		return maskFloatSign(n.Value)
	}
	return formatFloat(n.Value)
}

func maskFloatSign(v float64) string {
	if math.IsNaN(v) {
		return NaNLiteral
	}
	switch {
	case v > 0:
		return maskedNumPosToken
	case v < 0:
		return maskedNumNegToken
	default:
		return "0"
	}
}

func maskIntSign(v int) string {
	switch {
	case v > 0:
		return maskedIntPosToken
	case v < 0:
		return maskedIntNegToken
	default:
		return "0"
	}
}

func writeHashUint64(h interface{ Write([]byte) (int, error) }, v uint64) {
	var buf [8]byte
	encbinary.LittleEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

func writeHashStr(h interface{ Write([]byte) (int, error) }, s string) {
	writeHashUint64(h, uint64(len(s)))
	_, _ = h.Write([]byte(s))
}
