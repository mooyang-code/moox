package dsl

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"

	"github.com/expr-lang/expr/ast"
)

// opcode 是策略 DSL 紧凑字节码指令集。
type opcode uint8

const (
	opConstFloat opcode = iota
	opConstInt
	opConstBool
	opConstStr
	opLoadCol        // arg: index in Expression.Columns（直接顶层主列：缺失时按需报错）
	opLoadBar0       // arg: index in Expression.Columns（bars[0].列名：缺键按 0.0 处理）
	opLoadSrcCol     // arg: index in Expression.Columns（来源名.列名：缺键按 0.0 处理）
	opLoadPrev       // arg: index in Expression.PreviousColumns
	opLoadNorm       // arg: index in Expression.Normalizers
	opLoadParam      // arg: index in Expression.ParamRefs
	opLoadScore      // 当前行的 score
	opLoadInstrument // 当前行的 instrument_id
	opNot
	opNeg
	opAdd
	opSub
	opMul
	opDiv
	opMod
	opPow
	opEq
	opNeq
	opLt
	opLte
	opGt
	opGte
	opMatchesConst // arg: index in bytecode.regexps
	opContains
	opStartsWith
	opEndsWith
	opJumpIfFalsePeek // arg: target pc; top==false 时跳转并保留栈顶，否则弹出
	opJumpIfTruePeek  // arg: target pc; top==true 时跳转并保留栈顶，否则弹出
	opJumpIfFalsePop  // arg: target pc; 弹出栈顶，若为 false 则跳转
	opJump            // arg: target pc
)

type instr struct {
	op  opcode
	arg int32
}

type vmKind uint8

const (
	valFloat vmKind = iota
	valInt
	valBool
	valString
)

type vmVal struct {
	kind vmKind
	f    float64
	i    int
	b    bool
	s    string
}

func (v vmVal) asFloat() (float64, bool) {
	switch v.kind {
	case valFloat:
		return v.f, true
	case valInt:
		return float64(v.i), true
	default:
		return 0, false
	}
}

type fastKind uint8

const (
	fastNone fastKind = iota
	fastConstFloat
	fastCol
	fastNegCol
	fastAdd2Norms
	fastColCmpConst
	fastAnd2ColCmpConst
)

// bytecode 是单条 DSL 表达式编译后的紧凑字节码与常量池（只读、并发安全）。
type bytecode struct {
	code      []instr
	floats    []float64
	ints      []int
	strings   []string
	regexps   []*regexp.Regexp
	maxStack  int
	pureFloat bool // 仅含浮点/变量/四则与幂运算（无跳转、整数、布尔、字符串），走纯 float64 栈快路径

	// 编译期识别的高频极简表达式特化字段（b.CurPresent == nil 时零栈清零直算）
	fast    fastKind
	fastA   int32
	fastB   int32
	fastOpA opcode
	fastOpB opcode
	fastKA  float64
	fastKB  float64
}

// ColumnBindings 是字节码 VM 在连续列数组上的零分配输入视图：
// 各切片下标与 Expression.Columns / PreviousColumns / Normalizers / ParamRefs 一一对应，
// 每条内部切片按标的连续下标 symIdx 寻址。
type ColumnBindings struct {
	CurCols   [][]float64
	PrevCols  [][]float64
	NormCols  [][]float64
	ParamCols [][]float64
	// RowPresent 与 CurPresent 为可选按需存在校验位图（常规热路径已由集合划分保证齐全，保持 nil 零开销）；
	// 仅在可能缺列的延迟求值路径（如 scale 作用于已超 max_age_bars 的延续持仓）下填充，
	// 使 opLoadCol 按短路执行流精确复现 expr.Run 缺主列报错语义，而 opLoadBar0 / opLoadSrcCol 缺键返回 0.0。
	RowPresent []uint64
	CurPresent [][]uint64
}

var (
	errExprNotCompiled  = errors.New("表达式尚未编译")
	errEvalDivideZero   = errors.New("整数取模除以零")
	errEvalType         = errors.New("表达式求值类型不匹配")
	errMissingDirectCol = errors.New("直接引用的列缺失")
	errMissingBars0     = errors.New("bars 缺少当期行情")
	errMissingBars1     = errors.New("bars 缺少上一根行情")
)

// compileBytecode 将经 expr 类型检查（并完成常量折叠）的 AST 编译为紧凑字节码。
func compileBytecode(root ast.Node, expr *Expression) (*bytecode, error) {
	colIndex := make(map[string]int32, len(expr.Columns))
	for i, c := range expr.Columns {
		colIndex[c] = int32(i)
	}
	prevIndex := make(map[string]int32, len(expr.PreviousColumns))
	for i, c := range expr.PreviousColumns {
		prevIndex[c] = int32(i)
	}
	normIndex := make(map[string]int32, len(expr.Normalizers))
	for i, n := range expr.Normalizers {
		normIndex[n.Variable] = int32(i)
	}
	paramIndex := make(map[string]int32, len(expr.ParamRefs))
	for i, p := range expr.ParamRefs {
		paramIndex[p.Variable] = int32(i)
	}
	bc := &bytecode{
		pureFloat: expr.Numeric,
	}
	c := &bcCompiler{
		bc:         bc,
		colIndex:   colIndex,
		prevIndex:  prevIndex,
		normIndex:  normIndex,
		paramIndex: paramIndex,
	}
	if err := c.compile(root); err != nil {
		return nil, err
	}
	bc.maxStack = c.maxStack
	if bc.maxStack < 1 {
		bc.maxStack = 1
	}
	bc.classifyFastPath(expr.Numeric)
	return bc, nil
}

func isLoadCurColOp(op opcode) bool {
	return op == opLoadCol || op == opLoadBar0 || op == opLoadSrcCol
}

func isFloatCmpOp(op opcode) bool {
	return op == opGt || op == opGte || op == opLt || op == opLte
}

func (bc *bytecode) constFloatAt(ins instr) (float64, bool) {
	switch ins.op {
	case opConstFloat:
		return bc.floats[ins.arg], true
	case opConstInt:
		return float64(bc.ints[ins.arg]), true
	default:
		return 0, false
	}
}

func (bc *bytecode) classifyFastPath(numeric bool) {
	code := bc.code
	n := len(code)
	if numeric {
		if n == 1 {
			if v, ok := bc.constFloatAt(code[0]); ok {
				bc.fast = fastConstFloat
				bc.fastKA = v
				return
			}
			if isLoadCurColOp(code[0].op) {
				bc.fast = fastCol
				bc.fastA = code[0].arg
				return
			}
		}
		if n == 2 && isLoadCurColOp(code[0].op) && code[1].op == opNeg {
			bc.fast = fastNegCol
			bc.fastA = code[0].arg
			return
		}
		if n == 3 && code[0].op == opLoadNorm && code[1].op == opLoadNorm && code[2].op == opAdd {
			bc.fast = fastAdd2Norms
			bc.fastA = code[0].arg
			bc.fastB = code[1].arg
			return
		}
		return
	}
	if n == 3 && isLoadCurColOp(code[0].op) && isFloatCmpOp(code[2].op) {
		if k, ok := bc.constFloatAt(code[1]); ok {
			bc.fast = fastColCmpConst
			bc.fastA = code[0].arg
			bc.fastKA = k
			bc.fastOpA = code[2].op
			return
		}
	}
	if n == 7 &&
		isLoadCurColOp(code[0].op) && isFloatCmpOp(code[2].op) &&
		code[3].op == opJumpIfFalsePeek && code[3].arg == 7 &&
		isLoadCurColOp(code[4].op) && isFloatCmpOp(code[6].op) {
		k0, ok0 := bc.constFloatAt(code[1])
		k1, ok1 := bc.constFloatAt(code[5])
		if ok0 && ok1 {
			bc.fast = fastAnd2ColCmpConst
			bc.fastA = code[0].arg
			bc.fastKA = k0
			bc.fastOpA = code[2].op
			bc.fastB = code[4].arg
			bc.fastKB = k1
			bc.fastOpB = code[6].op
			return
		}
	}
}

func evalFastCmp(v, k float64, op opcode) bool {
	switch op {
	case opGt:
		return v > k
	case opGte:
		return v >= k
	case opLt:
		return v < k
	default:
		return v <= k
	}
}

type bcCompiler struct {
	bc         *bytecode
	colIndex   map[string]int32
	prevIndex  map[string]int32
	normIndex  map[string]int32
	paramIndex map[string]int32
	curStack   int
	maxStack   int
}

func (c *bcCompiler) emit(op opcode, arg int32, delta int) int {
	pos := len(c.bc.code)
	c.bc.code = append(c.bc.code, instr{op: op, arg: arg})
	c.curStack += delta
	if c.curStack > c.maxStack {
		c.maxStack = c.curStack
	}
	return pos
}

func (c *bcCompiler) addFloat(v float64) int32 {
	idx := int32(len(c.bc.floats))
	c.bc.floats = append(c.bc.floats, v)
	return idx
}

func (c *bcCompiler) addInt(v int) int32 {
	idx := int32(len(c.bc.ints))
	c.bc.ints = append(c.bc.ints, v)
	return idx
}

func (c *bcCompiler) addString(v string) int32 {
	idx := int32(len(c.bc.strings))
	c.bc.strings = append(c.bc.strings, v)
	return idx
}

func (c *bcCompiler) addRegexp(re *regexp.Regexp) int32 {
	idx := int32(len(c.bc.regexps))
	c.bc.regexps = append(c.bc.regexps, re)
	return idx
}

func (c *bcCompiler) compile(node ast.Node) error {
	switch n := node.(type) {
	case *ast.FloatNode:
		c.emit(opConstFloat, c.addFloat(n.Value), 1)
		return nil
	case *ast.IntegerNode:
		c.bc.pureFloat = false
		c.emit(opConstInt, c.addInt(n.Value), 1)
		return nil
	case *ast.BoolNode:
		c.bc.pureFloat = false
		arg := int32(0)
		if n.Value {
			arg = 1
		}
		c.emit(opConstBool, arg, 1)
		return nil
	case *ast.StringNode:
		c.bc.pureFloat = false
		c.emit(opConstStr, c.addString(n.Value), 1)
		return nil
	case *ast.ConstantNode:
		return c.compileConstant(n.Value)
	case *ast.IdentifierNode:
		return c.compileIdentifier(n.Value)
	case *ast.MemberNode:
		return c.compileMember(n)
	case *ast.UnaryNode:
		if err := c.compile(n.Node); err != nil {
			return err
		}
		switch n.Operator {
		case "+":
			return nil
		case "-":
			c.emit(opNeg, 0, 0)
			return nil
		case "!", "not":
			c.bc.pureFloat = false
			c.emit(opNot, 0, 0)
			return nil
		default:
			return fmt.Errorf("不支持的一元运算符 %q", n.Operator)
		}
	case *ast.BinaryNode:
		return c.compileBinary(n)
	case *ast.ConditionalNode:
		c.bc.pureFloat = false
		if err := c.compile(n.Cond); err != nil {
			return err
		}
		jFalse := c.emit(opJumpIfFalsePop, 0, -1)
		saved := c.curStack
		if err := c.compile(n.Exp1); err != nil {
			return err
		}
		jEnd := c.emit(opJump, 0, 0)
		c.bc.code[jFalse].arg = int32(len(c.bc.code))
		c.curStack = saved
		if err := c.compile(n.Exp2); err != nil {
			return err
		}
		c.bc.code[jEnd].arg = int32(len(c.bc.code))
		return nil
	default:
		return fmt.Errorf("字节码编译器不支持语法节点 %T", node)
	}
}

func (c *bcCompiler) compileConstant(val any) error {
	switch v := val.(type) {
	case float64:
		c.emit(opConstFloat, c.addFloat(v), 1)
		return nil
	case float32:
		c.emit(opConstFloat, c.addFloat(float64(v)), 1)
		return nil
	case int:
		c.bc.pureFloat = false
		c.emit(opConstInt, c.addInt(v), 1)
		return nil
	case int64:
		c.bc.pureFloat = false
		c.emit(opConstInt, c.addInt(int(v)), 1)
		return nil
	case int32:
		c.bc.pureFloat = false
		c.emit(opConstInt, c.addInt(int(v)), 1)
		return nil
	case bool:
		c.bc.pureFloat = false
		arg := int32(0)
		if v {
			arg = 1
		}
		c.emit(opConstBool, arg, 1)
		return nil
	case string:
		c.bc.pureFloat = false
		c.emit(opConstStr, c.addString(v), 1)
		return nil
	default:
		return fmt.Errorf("字节码编译器不支持常量类型 %T", val)
	}
}

func (c *bcCompiler) compileIdentifier(name string) error {
	switch name {
	case identifierScore:
		c.emit(opLoadScore, 0, 1)
		return nil
	case identifierInstrument:
		c.bc.pureFloat = false
		c.emit(opLoadInstrument, 0, 1)
		return nil
	}
	if idx, ok := c.normIndex[name]; ok {
		c.emit(opLoadNorm, idx, 1)
		return nil
	}
	if idx, ok := c.paramIndex[name]; ok {
		c.emit(opLoadParam, idx, 1)
		return nil
	}
	if idx, ok := c.colIndex[name]; ok {
		c.emit(opLoadCol, idx, 1)
		return nil
	}
	return fmt.Errorf("字节码编译器未知标识符 %q", name)
}

func (c *bcCompiler) compileMember(n *ast.MemberNode) error {
	field, ok := constantString(n.Property)
	if !ok {
		return errors.New("字节码编译器遇到非静态属性访问")
	}
	if inner, isInner := n.Node.(*ast.MemberNode); isInner {
		if ident, ok := inner.Node.(*ast.IdentifierNode); ok && ident.Value == identifierBars {
			offset, ok := constantInt(inner.Property)
			if !ok {
				return errors.New("字节码编译器遇到非静态 bars 下标")
			}
			if offset == 0 {
				idx, ok := c.colIndex[field]
				if !ok {
					return fmt.Errorf("字节码编译器未知当期列 %q", field)
				}
				c.emit(opLoadBar0, idx, 1)
				return nil
			}
			if offset == 1 {
				idx, ok := c.prevIndex[field]
				if !ok {
					return fmt.Errorf("字节码编译器未知上一根列 %q", field)
				}
				c.emit(opLoadPrev, idx, 1)
				return nil
			}
			return fmt.Errorf("字节码编译器不支持 bars[%d]", offset)
		}
	}
	if ident, ok := n.Node.(*ast.IdentifierNode); ok {
		col := SourceColumn(ident.Value, field)
		idx, ok := c.colIndex[col]
		if !ok {
			return fmt.Errorf("字节码编译器未知来源列 %q", col)
		}
		c.emit(opLoadSrcCol, idx, 1)
		return nil
	}
	return fmt.Errorf("字节码编译器不支持成员访问 %s", n.String())
}

func (c *bcCompiler) compileBinary(n *ast.BinaryNode) error {
	switch n.Operator {
	case "&&", "and":
		c.bc.pureFloat = false
		if err := c.compile(n.Left); err != nil {
			return err
		}
		jEnd := c.emit(opJumpIfFalsePeek, 0, -1)
		if err := c.compile(n.Right); err != nil {
			return err
		}
		c.bc.code[jEnd].arg = int32(len(c.bc.code))
		return nil
	case "||", "or":
		c.bc.pureFloat = false
		if err := c.compile(n.Left); err != nil {
			return err
		}
		jEnd := c.emit(opJumpIfTruePeek, 0, -1)
		if err := c.compile(n.Right); err != nil {
			return err
		}
		c.bc.code[jEnd].arg = int32(len(c.bc.code))
		return nil
	case "matches":
		c.bc.pureFloat = false
		if err := c.compile(n.Left); err != nil {
			return err
		}
		re, err := extractRegexp(n.Right)
		if err != nil {
			return err
		}
		c.emit(opMatchesConst, c.addRegexp(re), 0)
		return nil
	}

	if err := c.compileNumericOperand(n.Left, n); err != nil {
		return err
	}
	if err := c.compileNumericOperand(n.Right, n); err != nil {
		return err
	}

	switch n.Operator {
	case "+":
		if n.Left.Type() != nil && n.Left.Type().Kind() == reflect.String {
			c.bc.pureFloat = false
		}
		c.emit(opAdd, 0, -1)
	case "-":
		c.emit(opSub, 0, -1)
	case "*":
		c.emit(opMul, 0, -1)
	case "/":
		c.emit(opDiv, 0, -1)
	case "%":
		c.bc.pureFloat = false
		c.emit(opMod, 0, -1)
	case "**", "^":
		c.emit(opPow, 0, -1)
	case "==":
		c.bc.pureFloat = false
		c.emit(opEq, 0, -1)
	case "!=":
		c.bc.pureFloat = false
		c.emit(opNeq, 0, -1)
	case "<":
		c.bc.pureFloat = false
		c.emit(opLt, 0, -1)
	case "<=":
		c.bc.pureFloat = false
		c.emit(opLte, 0, -1)
	case ">":
		c.bc.pureFloat = false
		c.emit(opGt, 0, -1)
	case ">=":
		c.bc.pureFloat = false
		c.emit(opGte, 0, -1)
	case "contains":
		c.bc.pureFloat = false
		c.emit(opContains, 0, -1)
	case "startsWith":
		c.bc.pureFloat = false
		c.emit(opStartsWith, 0, -1)
	case "endsWith":
		c.bc.pureFloat = false
		c.emit(opEndsWith, 0, -1)
	default:
		return fmt.Errorf("字节码编译器不支持二元运算符 %q", n.Operator)
	}
	return nil
}

func (c *bcCompiler) compileNumericOperand(operand ast.Node, parent *ast.BinaryNode) error {
	// 当二元运算符在 expr-lang 中必然把两侧提升为 float64（/、**、^，或结果类型为 float64 的 +、-、*）时，
	// 若操作数是精准可表示为 float64 的整型字面量（|v| <= 2^53），直接编为浮点常量，
	// 让诸如 "0.6 * rank(a) - c / 2" 这类常见打分表达式自动命中 pureFloat 栈快路径。
	promoteToFloat := false
	switch parent.Operator {
	case "/", "**", "^":
		promoteToFloat = true
	case "+", "-", "*":
		if parent.Type() != nil && parent.Type().Kind() == reflect.Float64 {
			promoteToFloat = true
		}
	}
	if promoteToFloat {
		if intNode, ok := operand.(*ast.IntegerNode); ok && intNode.Value >= -(1<<53) && intNode.Value <= (1<<53) {
			c.emit(opConstFloat, c.addFloat(float64(intNode.Value)), 1)
			return nil
		}
	}
	return c.compile(operand)
}

func constantString(node ast.Node) (string, bool) {
	switch n := node.(type) {
	case *ast.StringNode:
		return n.Value, true
	case *ast.ConstantNode:
		s, ok := n.Value.(string)
		return s, ok
	default:
		return "", false
	}
}

func constantInt(node ast.Node) (int, bool) {
	switch n := node.(type) {
	case *ast.IntegerNode:
		return n.Value, true
	case *ast.ConstantNode:
		switch v := n.Value.(type) {
		case int:
			return v, true
		case int64:
			return int(v), true
		}
	}
	return 0, false
}

func extractRegexp(node ast.Node) (*regexp.Regexp, error) {
	switch n := node.(type) {
	case *ast.StringNode:
		return regexp.Compile(n.Value)
	case *ast.ConstantNode:
		switch v := n.Value.(type) {
		case *regexp.Regexp:
			return v, nil
		case string:
			return regexp.Compile(v)
		}
	}
	return nil, errors.New("matches 右边只能是静态正则表达式")
}

// EvalFloatAt 在连续列视图的 symIdx 位置上执行数值表达式（零堆分配）。
func (e *Expression) EvalFloatAt(b *ColumnBindings, symIdx uint32, id string, score float64) (float64, error) {
	if e == nil || e.code == nil {
		return 0, errExprNotCompiled
	}
	bc := e.code
	if b.CurPresent == nil {
		switch bc.fast {
		case fastCol:
			return b.CurCols[bc.fastA][symIdx], nil
		case fastNegCol:
			return -b.CurCols[bc.fastA][symIdx], nil
		case fastConstFloat:
			return bc.fastKA, nil
		case fastAdd2Norms:
			return b.NormCols[bc.fastA][symIdx] + b.NormCols[bc.fastB][symIdx], nil
		}
		if bc.pureFloat {
			return bc.evalPureFloatAt(b, symIdx, score), nil
		}
	}
	val, err := bc.evalAt(b, symIdx, id, score)
	if err != nil {
		return 0, err
	}
	f, ok := val.asFloat()
	if !ok {
		return 0, errEvalType
	}
	return f, nil
}

// EvalBoolAt 在连续列视图的 symIdx 位置上执行布尔表达式（零堆分配）。
func (e *Expression) EvalBoolAt(b *ColumnBindings, symIdx uint32, id string, score float64) (bool, error) {
	if e == nil || e.code == nil {
		return false, errExprNotCompiled
	}
	bc := e.code
	if b.CurPresent == nil {
		switch bc.fast {
		case fastColCmpConst:
			return evalFastCmp(b.CurCols[bc.fastA][symIdx], bc.fastKA, bc.fastOpA), nil
		case fastAnd2ColCmpConst:
			return evalFastCmp(b.CurCols[bc.fastA][symIdx], bc.fastKA, bc.fastOpA) &&
				evalFastCmp(b.CurCols[bc.fastB][symIdx], bc.fastKB, bc.fastOpB), nil
		}
	}
	val, err := bc.evalAt(b, symIdx, id, score)
	if err != nil {
		return false, err
	}
	if val.kind != valBool {
		return false, errEvalType
	}
	return val.b, nil
}

// EvalFloatRow 对单行扁平切片执行数值表达式（零堆分配），切片顺序与 Expression.Columns/PreviousColumns/Normalizers/ParamRefs 对齐。
func (e *Expression) EvalFloatRow(curVals, prevVals, norms, params []float64, id string, score float64) (float64, error) {
	if e == nil || e.code == nil {
		return 0, errExprNotCompiled
	}
	bc := e.code
	if bc.pureFloat {
		return bc.evalPureFloatRow(curVals, prevVals, norms, params, score), nil
	}
	val, err := bc.evalRow(curVals, prevVals, norms, params, id, score)
	if err != nil {
		return 0, err
	}
	f, ok := val.asFloat()
	if !ok {
		return 0, errEvalType
	}
	return f, nil
}

func (bc *bytecode) evalPureFloatAt(b *ColumnBindings, symIdx uint32, score float64) float64 {
	var fixed [8]float64
	stack := fixed[:]
	if bc.maxStack > len(fixed) {
		stack = make([]float64, bc.maxStack)
	}
	sp := 0
	code := bc.code
	floats := bc.floats
	for pc := 0; pc < len(code); pc++ {
		ins := code[pc]
		switch ins.op {
		case opConstFloat:
			stack[sp] = floats[ins.arg]
			sp++
		case opLoadCol, opLoadBar0, opLoadSrcCol:
			stack[sp] = b.CurCols[ins.arg][symIdx]
			sp++
		case opLoadPrev:
			stack[sp] = b.PrevCols[ins.arg][symIdx]
			sp++
		case opLoadNorm:
			stack[sp] = b.NormCols[ins.arg][symIdx]
			sp++
		case opLoadParam:
			col := b.ParamCols[ins.arg]
			if col == nil {
				stack[sp] = math.NaN()
			} else {
				stack[sp] = col[symIdx]
			}
			sp++
		case opLoadScore:
			stack[sp] = score
			sp++
		case opNeg:
			stack[sp-1] = -stack[sp-1]
		case opAdd:
			sp--
			stack[sp-1] = stack[sp-1] + stack[sp]
		case opSub:
			sp--
			stack[sp-1] = stack[sp-1] - stack[sp]
		case opMul:
			sp--
			stack[sp-1] = float64(stack[sp-1] * stack[sp])
		case opDiv:
			sp--
			stack[sp-1] = stack[sp-1] / stack[sp]
		case opPow:
			sp--
			stack[sp-1] = math.Pow(stack[sp-1], stack[sp])
		}
	}
	return stack[0]
}

func (bc *bytecode) evalPureFloatRow(curVals, prevVals, norms, params []float64, score float64) float64 {
	var fixed [8]float64
	stack := fixed[:]
	if bc.maxStack > len(fixed) {
		stack = make([]float64, bc.maxStack)
	}
	sp := 0
	code := bc.code
	floats := bc.floats
	for pc := 0; pc < len(code); pc++ {
		ins := code[pc]
		switch ins.op {
		case opConstFloat:
			stack[sp] = floats[ins.arg]
			sp++
		case opLoadCol, opLoadBar0, opLoadSrcCol:
			stack[sp] = curVals[ins.arg]
			sp++
		case opLoadPrev:
			stack[sp] = prevVals[ins.arg]
			sp++
		case opLoadNorm:
			stack[sp] = norms[ins.arg]
			sp++
		case opLoadParam:
			if int(ins.arg) < len(params) {
				stack[sp] = params[ins.arg]
			} else {
				stack[sp] = math.NaN()
			}
			sp++
		case opLoadScore:
			stack[sp] = score
			sp++
		case opNeg:
			stack[sp-1] = -stack[sp-1]
		case opAdd:
			sp--
			stack[sp-1] = stack[sp-1] + stack[sp]
		case opSub:
			sp--
			stack[sp-1] = stack[sp-1] - stack[sp]
		case opMul:
			sp--
			stack[sp-1] = float64(stack[sp-1] * stack[sp])
		case opDiv:
			sp--
			stack[sp-1] = stack[sp-1] / stack[sp]
		case opPow:
			sp--
			stack[sp-1] = math.Pow(stack[sp-1], stack[sp])
		}
	}
	return stack[0]
}

func (bc *bytecode) evalAt(b *ColumnBindings, symIdx uint32, id string, score float64) (vmVal, error) {
	var fixed [8]vmVal
	stack := fixed[:]
	if bc.maxStack > len(fixed) {
		stack = make([]vmVal, bc.maxStack)
	}
	sp := 0
	code := bc.code
	for pc := 0; pc < len(code); pc++ {
		ins := code[pc]
		switch ins.op {
		case opConstFloat:
			stack[sp] = vmVal{kind: valFloat, f: bc.floats[ins.arg]}
			sp++
		case opConstInt:
			stack[sp] = vmVal{kind: valInt, i: bc.ints[ins.arg]}
			sp++
		case opConstBool:
			stack[sp] = vmVal{kind: valBool, b: ins.arg != 0}
			sp++
		case opConstStr:
			stack[sp] = vmVal{kind: valString, s: bc.strings[ins.arg]}
			sp++
		case opLoadCol:
			if b.CurPresent != nil {
				w := int(symIdx >> 6)
				mask := uint64(1) << (symIdx & 63)
				if b.RowPresent != nil && (w >= len(b.RowPresent) || b.RowPresent[w]&mask == 0) {
					return vmVal{}, errMissingDirectCol
				}
				pres := b.CurPresent[ins.arg]
				if w >= len(pres) || pres[w]&mask == 0 {
					return vmVal{}, errMissingDirectCol
				}
			}
			stack[sp] = vmVal{kind: valFloat, f: b.CurCols[ins.arg][symIdx]}
			sp++
		case opLoadBar0, opLoadSrcCol:
			stack[sp] = vmVal{kind: valFloat, f: b.CurCols[ins.arg][symIdx]}
			sp++
		case opLoadPrev:
			stack[sp] = vmVal{kind: valFloat, f: b.PrevCols[ins.arg][symIdx]}
			sp++
		case opLoadNorm:
			stack[sp] = vmVal{kind: valFloat, f: b.NormCols[ins.arg][symIdx]}
			sp++
		case opLoadParam:
			val := math.NaN()
			if col := b.ParamCols[ins.arg]; col != nil {
				val = col[symIdx]
			}
			stack[sp] = vmVal{kind: valFloat, f: val}
			sp++
		case opLoadScore:
			stack[sp] = vmVal{kind: valFloat, f: score}
			sp++
		case opLoadInstrument:
			stack[sp] = vmVal{kind: valString, s: id}
			sp++
		default:
			var err error
			sp, pc, err = bc.execCommon(ins, stack, sp, pc)
			if err != nil {
				return vmVal{}, err
			}
		}
	}
	return stack[0], nil
}

func (bc *bytecode) evalRow(curVals, prevVals, norms, params []float64, id string, score float64) (vmVal, error) {
	var fixed [8]vmVal
	stack := fixed[:]
	if bc.maxStack > len(fixed) {
		stack = make([]vmVal, bc.maxStack)
	}
	sp := 0
	code := bc.code
	for pc := 0; pc < len(code); pc++ {
		ins := code[pc]
		switch ins.op {
		case opConstFloat:
			stack[sp] = vmVal{kind: valFloat, f: bc.floats[ins.arg]}
			sp++
		case opConstInt:
			stack[sp] = vmVal{kind: valInt, i: bc.ints[ins.arg]}
			sp++
		case opConstBool:
			stack[sp] = vmVal{kind: valBool, b: ins.arg != 0}
			sp++
		case opConstStr:
			stack[sp] = vmVal{kind: valString, s: bc.strings[ins.arg]}
			sp++
		case opLoadCol, opLoadBar0, opLoadSrcCol:
			stack[sp] = vmVal{kind: valFloat, f: curVals[ins.arg]}
			sp++
		case opLoadPrev:
			stack[sp] = vmVal{kind: valFloat, f: prevVals[ins.arg]}
			sp++
		case opLoadNorm:
			stack[sp] = vmVal{kind: valFloat, f: norms[ins.arg]}
			sp++
		case opLoadParam:
			val := math.NaN()
			if int(ins.arg) < len(params) {
				val = params[ins.arg]
			}
			stack[sp] = vmVal{kind: valFloat, f: val}
			sp++
		case opLoadScore:
			stack[sp] = vmVal{kind: valFloat, f: score}
			sp++
		case opLoadInstrument:
			stack[sp] = vmVal{kind: valString, s: id}
			sp++
		default:
			var err error
			sp, pc, err = bc.execCommon(ins, stack, sp, pc)
			if err != nil {
				return vmVal{}, err
			}
		}
	}
	return stack[0], nil
}

func (bc *bytecode) execCommon(ins instr, stack []vmVal, sp, pc int) (int, int, error) {
	switch ins.op {
	case opNot:
		stack[sp-1].b = !stack[sp-1].b
	case opNeg:
		v := &stack[sp-1]
		if v.kind == valInt {
			v.i = -v.i
		} else {
			v.f = -v.f
		}
	case opAdd:
		sp--
		l, r := stack[sp-1], stack[sp]
		if l.kind == valFloat && r.kind == valFloat {
			stack[sp-1] = vmVal{kind: valFloat, f: l.f + r.f}
		} else if l.kind == valInt && r.kind == valInt {
			stack[sp-1] = vmVal{kind: valInt, i: l.i + r.i}
		} else if l.kind == valString && r.kind == valString {
			stack[sp-1] = vmVal{kind: valString, s: l.s + r.s}
		} else {
			lf, okL := l.asFloat()
			rf, okR := r.asFloat()
			if !okL || !okR {
				return sp, pc, errEvalType
			}
			stack[sp-1] = vmVal{kind: valFloat, f: lf + rf}
		}
	case opSub:
		sp--
		l, r := stack[sp-1], stack[sp]
		if l.kind == valFloat && r.kind == valFloat {
			stack[sp-1] = vmVal{kind: valFloat, f: l.f - r.f}
		} else if l.kind == valInt && r.kind == valInt {
			stack[sp-1] = vmVal{kind: valInt, i: l.i - r.i}
		} else {
			lf, okL := l.asFloat()
			rf, okR := r.asFloat()
			if !okL || !okR {
				return sp, pc, errEvalType
			}
			stack[sp-1] = vmVal{kind: valFloat, f: lf - rf}
		}
	case opMul:
		sp--
		l, r := stack[sp-1], stack[sp]
		if l.kind == valFloat && r.kind == valFloat {
			stack[sp-1] = vmVal{kind: valFloat, f: float64(l.f * r.f)}
		} else if l.kind == valInt && r.kind == valInt {
			stack[sp-1] = vmVal{kind: valInt, i: l.i * r.i}
		} else {
			lf, okL := l.asFloat()
			rf, okR := r.asFloat()
			if !okL || !okR {
				return sp, pc, errEvalType
			}
			stack[sp-1] = vmVal{kind: valFloat, f: float64(lf * rf)}
		}
	case opDiv:
		sp--
		lf, okL := stack[sp-1].asFloat()
		rf, okR := stack[sp].asFloat()
		if !okL || !okR {
			return sp, pc, errEvalType
		}
		stack[sp-1] = vmVal{kind: valFloat, f: lf / rf}
	case opMod:
		sp--
		l, r := stack[sp-1], stack[sp]
		if l.kind != valInt || r.kind != valInt {
			return sp, pc, errEvalType
		}
		if r.i == 0 {
			return sp, pc, errEvalDivideZero
		}
		stack[sp-1] = vmVal{kind: valInt, i: l.i % r.i}
	case opPow:
		sp--
		lf, okL := stack[sp-1].asFloat()
		rf, okR := stack[sp].asFloat()
		if !okL || !okR {
			return sp, pc, errEvalType
		}
		stack[sp-1] = vmVal{kind: valFloat, f: math.Pow(lf, rf)}
	case opEq, opNeq:
		sp--
		eq, err := evalEqual(stack[sp-1], stack[sp])
		if err != nil {
			return sp, pc, err
		}
		if ins.op == opNeq {
			eq = !eq
		}
		stack[sp-1] = vmVal{kind: valBool, b: eq}
	case opLt, opLte, opGt, opGte:
		sp--
		res, err := evalOrder(ins.op, stack[sp-1], stack[sp])
		if err != nil {
			return sp, pc, err
		}
		stack[sp-1] = vmVal{kind: valBool, b: res}
	case opMatchesConst:
		v := stack[sp-1]
		if v.kind != valString {
			return sp, pc, errEvalType
		}
		stack[sp-1] = vmVal{kind: valBool, b: bc.regexps[ins.arg].MatchString(v.s)}
	case opContains:
		sp--
		l, r := stack[sp-1], stack[sp]
		if l.kind != valString || r.kind != valString {
			return sp, pc, errEvalType
		}
		stack[sp-1] = vmVal{kind: valBool, b: strings.Contains(l.s, r.s)}
	case opStartsWith:
		sp--
		l, r := stack[sp-1], stack[sp]
		if l.kind != valString || r.kind != valString {
			return sp, pc, errEvalType
		}
		stack[sp-1] = vmVal{kind: valBool, b: strings.HasPrefix(l.s, r.s)}
	case opEndsWith:
		sp--
		l, r := stack[sp-1], stack[sp]
		if l.kind != valString || r.kind != valString {
			return sp, pc, errEvalType
		}
		stack[sp-1] = vmVal{kind: valBool, b: strings.HasSuffix(l.s, r.s)}
	case opJumpIfFalsePeek:
		if !stack[sp-1].b {
			pc = int(ins.arg) - 1
		} else {
			sp--
		}
	case opJumpIfTruePeek:
		if stack[sp-1].b {
			pc = int(ins.arg) - 1
		} else {
			sp--
		}
	case opJumpIfFalsePop:
		sp--
		if !stack[sp].b {
			pc = int(ins.arg) - 1
		}
	case opJump:
		pc = int(ins.arg) - 1
	default:
		return sp, pc, fmt.Errorf("未知字节码指令 %d", ins.op)
	}
	return sp, pc, nil
}

func evalEqual(l, r vmVal) (bool, error) {
	if l.kind == r.kind {
		switch l.kind {
		case valFloat:
			return l.f == r.f, nil
		case valInt:
			return l.i == r.i, nil
		case valBool:
			return l.b == r.b, nil
		case valString:
			return l.s == r.s, nil
		}
	}
	lf, okL := l.asFloat()
	rf, okR := r.asFloat()
	if okL && okR {
		return lf == rf, nil
	}
	return false, errEvalType
}

func evalOrder(op opcode, l, r vmVal) (bool, error) {
	if l.kind == valInt && r.kind == valInt {
		switch op {
		case opLt:
			return l.i < r.i, nil
		case opLte:
			return l.i <= r.i, nil
		case opGt:
			return l.i > r.i, nil
		case opGte:
			return l.i >= r.i, nil
		}
	}
	if l.kind == valString && r.kind == valString {
		switch op {
		case opLt:
			return l.s < r.s, nil
		case opLte:
			return l.s <= r.s, nil
		case opGt:
			return l.s > r.s, nil
		case opGte:
			return l.s >= r.s, nil
		}
	}
	lf, okL := l.asFloat()
	rf, okR := r.asFloat()
	if !okL || !okR {
		return false, errEvalType
	}
	switch op {
	case opLt:
		return lf < rf, nil
	case opLte:
		return lf <= rf, nil
	case opGt:
		return lf > rf, nil
	case opGte:
		return lf >= rf, nil
	}
	return false, errEvalType
}

// runEnvViaBytecode 使用字节码 VM 执行旧的 map[string]any 环境，用于 Expression.Run 兼容入口。
// 按指令精确复现 expr.Run 对缺失顶层主列、缺失 bars[0]/bars[1] 及短路分支的语义。
func (e *Expression) runEnvViaBytecode(env map[string]any) (any, error) {
	if e == nil || e.code == nil {
		return nil, errExprNotCompiled
	}
	var curFixed, bar0Fixed, prevFixed, normFixed, paramFixed [16]float64
	var curPresentFixed [16]bool
	var curVals, bar0Vals, prevVals, norms, params []float64
	var curPresent []bool
	if len(e.Columns) > len(curFixed) {
		curVals = make([]float64, len(e.Columns))
		bar0Vals = make([]float64, len(e.Columns))
		curPresent = make([]bool, len(e.Columns))
	} else {
		curVals = curFixed[:len(e.Columns)]
		bar0Vals = bar0Fixed[:len(e.Columns)]
		curPresent = curPresentFixed[:len(e.Columns)]
	}
	var bars []map[string]float64
	if rawBars, ok := env[identifierBars]; ok {
		bars, _ = rawBars.([]map[string]float64)
	}
	hasBar0 := len(bars) >= 1
	hasBar1 := len(bars) >= 2
	for i, col := range e.Columns {
		if src, field := SplitSourceColumn(col); src != "" {
			if rawSrc, ok := env[src]; ok {
				if srcMap, ok := rawSrc.(map[string]float64); ok {
					curVals[i] = srcMap[field]
					curPresent[i] = true
				}
			}
			continue
		}
		if raw, ok := env[col]; ok {
			if f, ok := anyToFloat64(raw); ok {
				curVals[i] = f
				curPresent[i] = true
			}
		}
		if hasBar0 {
			bar0Vals[i] = bars[0][col]
		}
	}

	if len(e.PreviousColumns) > len(prevFixed) {
		prevVals = make([]float64, len(e.PreviousColumns))
	} else {
		prevVals = prevFixed[:len(e.PreviousColumns)]
	}
	if hasBar1 {
		for i, col := range e.PreviousColumns {
			prevVals[i] = bars[1][col]
		}
	}

	if len(e.Normalizers) > len(normFixed) {
		norms = make([]float64, len(e.Normalizers))
	} else {
		norms = normFixed[:len(e.Normalizers)]
	}
	for i, n := range e.Normalizers {
		if raw, ok := env[n.Variable]; ok {
			if f, ok := anyToFloat64(raw); ok {
				norms[i] = f
			}
		}
	}

	if len(e.ParamRefs) > len(paramFixed) {
		params = make([]float64, len(e.ParamRefs))
	} else {
		params = paramFixed[:len(e.ParamRefs)]
	}
	for i, p := range e.ParamRefs {
		params[i] = math.NaN()
		if raw, ok := env[p.Variable]; ok {
			if f, ok := anyToFloat64(raw); ok {
				params[i] = f
			}
		}
	}

	var score float64
	if raw, ok := env[identifierScore]; ok {
		score, _ = anyToFloat64(raw)
	}
	var id string
	if raw, ok := env[identifierInstrument]; ok {
		id, _ = raw.(string)
	}

	val, err := e.code.evalRowChecked(curVals, bar0Vals, curPresent, hasBar0, prevVals, hasBar1, norms, params, id, score)
	if err != nil {
		return nil, err
	}
	if e.Numeric {
		f, ok := val.asFloat()
		if !ok {
			return nil, errEvalType
		}
		return f, nil
	}
	if val.kind != valBool {
		return nil, errEvalType
	}
	return val.b, nil
}

func (bc *bytecode) evalRowChecked(curVals, bar0Vals []float64, curPresent []bool, hasBar0 bool, prevVals []float64, hasBar1 bool, norms, params []float64, id string, score float64) (vmVal, error) {
	var fixed [32]vmVal
	stack := fixed[:]
	if bc.maxStack > len(fixed) {
		stack = make([]vmVal, bc.maxStack)
	}
	sp := 0
	code := bc.code
	for pc := 0; pc < len(code); pc++ {
		ins := code[pc]
		switch ins.op {
		case opConstFloat:
			stack[sp] = vmVal{kind: valFloat, f: bc.floats[ins.arg]}
			sp++
		case opConstInt:
			stack[sp] = vmVal{kind: valInt, i: bc.ints[ins.arg]}
			sp++
		case opConstBool:
			stack[sp] = vmVal{kind: valBool, b: ins.arg != 0}
			sp++
		case opConstStr:
			stack[sp] = vmVal{kind: valString, s: bc.strings[ins.arg]}
			sp++
		case opLoadCol:
			if !curPresent[ins.arg] {
				return vmVal{}, errMissingDirectCol
			}
			stack[sp] = vmVal{kind: valFloat, f: curVals[ins.arg]}
			sp++
		case opLoadBar0:
			if !hasBar0 {
				return vmVal{}, errMissingBars0
			}
			stack[sp] = vmVal{kind: valFloat, f: bar0Vals[ins.arg]}
			sp++
		case opLoadSrcCol:
			if !curPresent[ins.arg] {
				return vmVal{}, errMissingDirectCol
			}
			stack[sp] = vmVal{kind: valFloat, f: curVals[ins.arg]}
			sp++
		case opLoadPrev:
			if !hasBar1 {
				return vmVal{}, errMissingBars1
			}
			stack[sp] = vmVal{kind: valFloat, f: prevVals[ins.arg]}
			sp++
		case opLoadNorm:
			stack[sp] = vmVal{kind: valFloat, f: norms[ins.arg]}
			sp++
		case opLoadParam:
			val := math.NaN()
			if int(ins.arg) < len(params) {
				val = params[ins.arg]
			}
			stack[sp] = vmVal{kind: valFloat, f: val}
			sp++
		case opLoadScore:
			stack[sp] = vmVal{kind: valFloat, f: score}
			sp++
		case opLoadInstrument:
			stack[sp] = vmVal{kind: valString, s: id}
			sp++
		default:
			var err error
			sp, pc, err = bc.execCommon(ins, stack, sp, pc)
			if err != nil {
				return vmVal{}, err
			}
		}
	}
	return stack[0], nil
}

func anyToFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	default:
		return 0, false
	}
}
