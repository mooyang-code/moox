package factorexpr

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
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
	var countTree func(*Node) int
	countTree = func(n *Node) int {
		if n == nil {
			return 0
		}
		if c, ok := treeMemo[n]; ok {
			return c
		}
		c := 1
		for _, arg := range n.Args {
			c += countTree(arg)
		}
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
		childMax := 0
		for _, arg := range n.Args {
			childMax = max(childMax, nodeDepth(arg))
		}
		d := childMax + 1
		depthMemo[n] = d
		return d
	}

	treeNodes := 0
	maxDepth := 0
	for _, out := range f.Outputs {
		treeNodes += countTree(out.Root)
		maxDepth = max(maxDepth, nodeDepth(out.Root))
	}

	uniqueNodes := 0
	crossSectionOps := 0
	if program, err := NewProgram([]ProgramInput{{Key: "stats", Factor: f}}); err == nil {
		uniqueNodes = len(program.Nodes)
		for _, node := range program.Nodes {
			if node.Function != nil && node.Function.Category == CategoryCrossSection {
				crossSectionOps++
			}
		}
	}

	return ComplexityStats{
		TreeNodes:        treeNodes,
		UniqueNodes:      uniqueNodes,
		MaxDepth:         maxDepth,
		ParamCount:       len(f.Params),
		InputColumnCount: len(f.InputColumns),
		CrossSectionOps:  crossSectionOps,
		Lookback:         f.Lookback,
	}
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
	maskedNumToken = "#NUM"
	maskedIntToken = "#INT"
)

// CanonicalStructureHash 在已内联 let 与常量折叠后的 IR 节点上计算规范结构指纹（格式为 "sha256:<64位小写十六进制>"）：
//   - 展平结合律链（add / mul / and / or）；
//   - 对对称运算（add / mul / and / or / min / max / eq / ne / ts_corr / ts_cov 等）的操作数按规范字符串键排序；
//   - 当 ignoreNumericLiterals 为真时，抹平数值常量、窗口/位移整数字面量、浮点字面量参数及参数声明中的数值上下界/默认值，
//     用于识别仅修改窗口数字或系数常量的重复变体。
func (f *Factor) CanonicalStructureHash(ignoreNumericLiterals bool) string {
	if f == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("structure-v1\x00")
	b.WriteString(ExprVersion)
	b.WriteByte('\n')

	if len(f.Params) > 0 {
		params := append([]Param(nil), f.Params...)
		sort.Slice(params, func(i, j int) bool { return params[i].Name < params[j].Name })
		for _, param := range params {
			if ignoreNumericLiterals {
				fmt.Fprintf(&b, "$%s %s\n", param.Name, param.Type)
			} else {
				fmt.Fprintf(&b, "$%s %s [%s, %s] = %s\n",
					param.Name, param.Type, formatFloat(param.Min), formatFloat(param.Max), formatFloat(param.Default))
			}
		}
	}

	memo := make(map[*Node]string)
	for _, out := range f.Outputs {
		if f.SingleOutput() {
			b.WriteString("output")
		} else {
			b.WriteString(out.Name)
		}
		b.WriteString(" = ")
		b.WriteString(canonicalStructureNode(out.Root, ignoreNumericLiterals, memo))
		b.WriteByte('\n')
	}

	sum := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func canonicalStructureNode(n *Node, ignoreNumericLiterals bool, memo map[*Node]string) string {
	if n == nil {
		return ""
	}
	if cached, ok := memo[n]; ok {
		return cached
	}

	var out string
	switch n.Op {
	case OpColumn:
		out = n.Column
	case OpConst:
		out = formatStructureConst(n, ignoreNumericLiterals)
	case OpParam:
		out = "$" + n.Param
	default:
		var operands []*Node
		if associativeOps[n.Op] {
			collectAssociativeOperands(n, n.Op, &operands)
		} else {
			operands = n.Args
		}

		argKeys := make([]string, len(operands))
		for i, arg := range operands {
			argKeys[i] = canonicalStructureNode(arg, ignoreNumericLiterals, memo)
		}
		if symmetricOps[n.Op] {
			sort.Strings(argKeys)
		}

		var b strings.Builder
		b.WriteString(n.Op)
		b.WriteByte('(')
		first := true
		separate := func() {
			if !first {
				b.WriteByte(',')
			}
			first = false
		}
		for _, key := range argKeys {
			separate()
			b.WriteString(key)
		}
		if n.Subject != "" {
			separate()
			b.WriteString(strconv.Quote(n.Subject))
		}
		for i, value := range n.Ints {
			separate()
			if i < len(n.IntParams) && n.IntParams[i] != "" {
				b.WriteString("$" + n.IntParams[i])
				continue
			}
			if ignoreNumericLiterals {
				b.WriteString(maskedIntToken)
				continue
			}
			b.WriteString(strconv.Itoa(value))
		}
		for i, value := range n.Floats {
			separate()
			if i < len(n.FloatParams) && n.FloatParams[i] != "" {
				b.WriteString("$" + n.FloatParams[i])
				continue
			}
			if ignoreNumericLiterals {
				b.WriteString(maskedNumToken)
				continue
			}
			b.WriteString(formatFloat(value))
		}
		b.WriteByte(')')
		out = b.String()
	}

	memo[n] = out
	return out
}

func collectAssociativeOperands(n *Node, op string, out *[]*Node) {
	if n != nil && n.Op == op {
		for _, arg := range n.Args {
			collectAssociativeOperands(arg, op, out)
		}
		return
	}
	*out = append(*out, n)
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
		return maskedNumToken
	}
	return formatFloat(n.Value)
}
