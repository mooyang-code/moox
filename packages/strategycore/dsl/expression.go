package dsl

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/conf"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/vm"

	"github.com/mooyang-code/moox/packages/factorname"
)

// Stage 是表达式所在的阶段，决定返回类型与可用标识符。
type Stage string

const (
	StageFilter      Stage = "filter"
	StageScore       Stage = "score"
	StageSelectWhere Stage = "select.where"
	StageFilterAfter Stage = "filter_after"
	// StageThenScore 是 select.then 的二次排序分数（数值，可用 rank/zscore，在第一段选中的集合上计算）。
	StageThenScore Stage = "select.then.score"
	// StageHoldEntry、StageHoldExit 是 rank 规则 hold 块的入场、出场条件（布尔）。
	StageHoldEntry Stage = "hold.entry"
	StageHoldExit  Stage = "hold.exit"
	// StageScale 是仓位系数（数值，逐行求值，不能用截面函数）。
	StageScale Stage = "scale.expr"
	// stageInner 是 rank/zscore 的参数表达式：数值，可继续嵌套截面函数。
	stageInner Stage = "inner"
)

const (
	normalizerRank   = "rank"
	normalizerZScore = "zscore"
	normalizerPrefix = "__norm_"
	paramRefPrefix   = "__param_"
	paramFunction    = "params"

	identifierBars       = "bars"
	identifierScore      = "score"
	identifierInstrument = "instrument_id"

	maxExpressionNodes = 256
	// maxExpressionLength 限制单条表达式的字符数，同时限制了括号嵌套深度，避免递归解析耗尽栈。
	maxExpressionLength = 1024
)

// numeric 报告阶段的表达式是否返回数值（其余阶段返回布尔）。
func (s Stage) numeric() bool {
	return s == StageScore || s == stageInner || s == StageThenScore || s == StageScale
}

// crossSectional 报告阶段里能否使用 rank、zscore：只有在一个样本上整体求值的分数阶段可以。
func (s Stage) crossSectional() bool {
	return s == StageScore || s == stageInner || s == StageThenScore
}

// Normalizer 是一次截面预计算：先对样本内每行求 Inner，再把 rank 或 zscore 的结果写入 Variable。
type Normalizer struct {
	Variable string
	Kind     string
	Inner    *Expression
}

// ParamRef 是表达式里一处 params(成员键, 参数名) 的引用：求值时它被改写成变量 Variable，值来自这一行的 __params。
type ParamRef struct {
	Variable string
	Member   string
	Name     string
}

// Expression 是一条已分析（可选已编译）的表达式。
type Expression struct {
	Source          string
	Stage           Stage
	Rewritten       string
	Program         *vm.Program
	code            *bytecode
	Normalizers     []*Normalizer
	ParamRefs       []ParamRef
	Columns         []string // 直接引用的当期列（不含截面函数参数内部的引用）；来源列写作 来源名.列名
	PreviousColumns []string // 通过 bars[-1] 引用的上一根列
	// Sources 是直接引用的附加来源名（排序，不含截面函数参数内部的引用）：求值环境里每个来源是一个 列名 → 值 的字典。
	Sources []string
	Numeric bool
}

// AllColumns 返回包括截面函数参数在内的全部当期列。
func (e *Expression) AllColumns() []string {
	set := make(map[string]struct{})
	e.collectColumns(set, false)
	return sortedKeys(set)
}

// AllPreviousColumns 返回包括截面函数参数在内的全部上一根列。
func (e *Expression) AllPreviousColumns() []string {
	set := make(map[string]struct{})
	e.collectColumns(set, true)
	return sortedKeys(set)
}

// AllParamRefs 返回包括截面函数参数在内的全部 params() 引用（去重，按成员键与参数名排序；Variable 取各自表达式里的变量名）。
func (e *Expression) AllParamRefs() []ParamRef {
	if e == nil {
		return nil
	}
	seen := make(map[[2]string]ParamRef)
	e.collectParamRefs(seen)
	refs := make([]ParamRef, 0, len(seen))
	for _, ref := range seen {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Member != refs[j].Member {
			return refs[i].Member < refs[j].Member
		}
		return refs[i].Name < refs[j].Name
	})
	return refs
}

func (e *Expression) collectParamRefs(seen map[[2]string]ParamRef) {
	if e == nil {
		return
	}
	for _, ref := range e.ParamRefs {
		seen[[2]string{ref.Member, ref.Name}] = ParamRef{Member: ref.Member, Name: ref.Name}
	}
	for _, normalizer := range e.Normalizers {
		normalizer.Inner.collectParamRefs(seen)
	}
}

func (e *Expression) collectColumns(set map[string]struct{}, previous bool) {
	if e == nil {
		return
	}
	source := e.Columns
	if previous {
		source = e.PreviousColumns
	}
	for _, column := range source {
		set[column] = struct{}{}
	}
	for _, normalizer := range e.Normalizers {
		normalizer.Inner.collectColumns(set, previous)
	}
}

// Run 对一行环境求值（经编译后的紧凑字节码 VM 执行）。env 由引擎构造：列名 → float64，bars → []map[string]float64{当期, 上一根}，
// score、instrument_id 与各 Normalizer.Variable。
func (e *Expression) Run(env map[string]any) (any, error) {
	if e == nil || e.code == nil {
		return nil, errors.New("表达式尚未编译")
	}
	return e.runEnvViaBytecode(env)
}

// RunLegacy 保留 M3a-1 临时对拍入口，直接调用旧版 expr-lang/expr 运行时解释器（M3a-2 随旧引擎一并删除）。
func (e *Expression) RunLegacy(env map[string]any) (any, error) {
	if e == nil || e.Program == nil {
		return nil, errors.New("表达式尚未编译")
	}
	return expr.Run(e.Program, env)
}

// Analyze 解析并校验一条表达式，不编译。用于保存 DSL 时的语法检查。
func Analyze(source string, stage Stage) (*Expression, error) {
	return analyzeIn(source, stage, nil)
}

// analyzeIn 解析并校验一条表达式；sources 是已声明的附加来源名，表达式可以用 来源名.列名 读它们的列（为空时不允许属性访问）。
func analyzeIn(source string, stage Stage, sources map[string]struct{}) (*Expression, error) {
	if err := checkSourceLength(source); err != nil {
		return nil, err
	}
	return analyze(source, stage, sources)
}

// CompileExpression 分析并编译一条表达式。columns 是绑定 View 的全部列，引用不存在的列会报错。
func CompileExpression(source string, stage Stage, columns map[string]struct{}) (*Expression, error) {
	return compileExpressionIn(source, stage, columns, nil)
}

// compileExpressionIn 是带附加来源的 CompileExpression：columns 里来源列写作 来源名.列名。
func compileExpressionIn(source string, stage Stage, columns map[string]struct{}, sources map[string]struct{}) (*Expression, error) {
	if err := checkSourceLength(source); err != nil {
		return nil, err
	}
	expression, err := analyze(source, stage, sources)
	if err != nil {
		return nil, err
	}
	if err := compileAnalyzed(expression, columns); err != nil {
		return nil, err
	}
	return expression, nil
}

// checkSourceLength 按字符数检查用户写下的表达式原文；截面函数参数是程序重新序列化的子串，不再单独限制长度。
func checkSourceLength(source string) error {
	if utf8.RuneCountInString(strings.TrimSpace(source)) > maxExpressionLength {
		return fmt.Errorf("表达式超过 %d 个字符", maxExpressionLength)
	}
	return nil
}

func analyze(source string, stage Stage, sources map[string]struct{}) (*Expression, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, errors.New("表达式为空")
	}
	config := conf.CreateNew()
	config.MaxNodes = maxExpressionNodes
	tree, err := parser.ParseWithConfig(source, config)
	if err != nil {
		if strings.Contains(err.Error(), "exceeds maximum allowed nodes") {
			return nil, fmt.Errorf("表达式过于复杂：超过 %d 个语法节点", maxExpressionNodes)
		}
		return nil, exprError("语法错误", err, true)
	}
	expression := &Expression{Source: source, Stage: stage, Numeric: stage.numeric()}
	w := &walker{stage: stage, expression: expression, columns: map[string]struct{}{}, previous: map[string]struct{}{}, sources: sources, usedSources: map[string]struct{}{}}
	if err := w.visit(&tree.Node); err != nil {
		return nil, err
	}
	if w.barsIdentifiers != w.barsAccesses {
		return nil, errors.New("bars 必须以 bars[0].列名 或 bars[-1].列名 的形式使用")
	}
	expression.Columns = sortedKeys(w.columns)
	expression.PreviousColumns = sortedKeys(w.previous)
	if len(w.usedSources) > 0 {
		expression.Sources = sortedKeys(w.usedSources)
	}
	expression.ParamRefs = w.paramRefs
	expression.Rewritten = tree.Node.String()
	for _, spec := range w.normalizers {
		inner, err := analyze(spec.innerSource, stageInner, sources)
		if err != nil {
			return nil, fmt.Errorf("%s 的参数无效：%w", spec.kind, err)
		}
		expression.Normalizers = append(expression.Normalizers, &Normalizer{Variable: spec.variable, Kind: spec.kind, Inner: inner})
	}
	return expression, nil
}

func compileAnalyzed(expression *Expression, columns map[string]struct{}) error {
	for _, column := range expression.Columns {
		if _, ok := columns[column]; !ok {
			return fmt.Errorf("列 %q 不存在于绑定的 View", column)
		}
	}
	for _, column := range expression.PreviousColumns {
		if _, ok := columns[column]; !ok {
			return fmt.Errorf("列 %q 不存在于绑定的 View", column)
		}
	}
	for _, normalizer := range expression.Normalizers {
		if err := compileAnalyzed(normalizer.Inner, columns); err != nil {
			return err
		}
	}
	env := make(map[string]any, len(columns)+len(expression.Normalizers)+len(expression.ParamRefs)+3)
	for column := range columns {
		env[column] = float64(0)
	}
	// 来源列以 来源名.列名 访问：环境里每个引用到的来源是一个字典。
	for _, source := range expression.Sources {
		env[source] = map[string]float64{}
	}
	env[identifierBars] = []map[string]float64{}
	env[identifierScore] = float64(0)
	env[identifierInstrument] = ""
	for _, normalizer := range expression.Normalizers {
		env[normalizer.Variable] = float64(0)
	}
	for _, ref := range expression.ParamRefs {
		env[ref.Variable] = float64(0)
	}
	options := []expr.Option{expr.Env(env), expr.DisableAllBuiltins(), expr.MaxNodes(maxExpressionNodes)}
	if expression.Numeric {
		options = append(options, expr.AsFloat64())
	} else {
		options = append(options, expr.AsBool())
	}
	program, err := expr.Compile(expression.Rewritten, options...)
	if err != nil {
		return exprError("编译失败", err, false)
	}
	if err := checkConditionals(program.Node()); err != nil {
		return err
	}
	bc, err := compileBytecode(program.Node(), expression)
	if err != nil {
		return fmt.Errorf("字节码编译失败：%w", err)
	}
	expression.Program = program
	expression.code = bc
	return nil
}

// conditionalChecker 检查编译后的表达式树里每个三元表达式 a ? b : c 的两个分支类型一致（都是布尔、都是数值或都是字符串）：
// 分支类型不同时，表达式库编译能通过，只在走到类型不符的那个分支的行上求值失败，整期结果时好时坏。
type conditionalChecker struct{ err error }

func checkConditionals(root ast.Node) error {
	checker := &conditionalChecker{}
	ast.Walk(&root, checker)
	return checker.err
}

func (c *conditionalChecker) Visit(node *ast.Node) {
	conditional, ok := (*node).(*ast.ConditionalNode)
	if !ok || c.err != nil {
		return
	}
	if left, right := valueClass(conditional.Exp1.Type()), valueClass(conditional.Exp2.Type()); left == "" || left != right {
		c.err = errors.New("三元表达式 ? : 的两个分支类型必须一致（都是布尔、都是数值或都是字符串）")
	}
}

// valueClass 把类型归为 bool、number、string 三类；其余（含类型未知）返回空串。
func valueClass(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Bool:
		return "bool"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.String:
		return "string"
	}
	return ""
}

type normalizerSpec struct {
	variable    string
	kind        string
	innerSource string
}

// walker 以先序遍历检查节点类型、收集依赖，并就地改写 AST：
// rank(x) / zscore(x) 改写为预计算变量，bars[-1] 改写为 bars[1]（环境中第二个元素）。
type walker struct {
	stage           Stage
	expression      *Expression
	columns         map[string]struct{}
	previous        map[string]struct{}
	normalizers     []normalizerSpec
	paramRefs       []ParamRef
	barsIdentifiers int
	barsAccesses    int
	// sources 是已声明的附加来源名，usedSources 是表达式实际引用到的来源。
	sources     map[string]struct{}
	usedSources map[string]struct{}
}

func (w *walker) visit(node *ast.Node) error {
	switch n := (*node).(type) {
	case *ast.IdentifierNode:
		return w.identifier(n)
	case *ast.IntegerNode, *ast.FloatNode, *ast.BoolNode, *ast.StringNode:
		return nil
	case *ast.UnaryNode:
		return w.visit(&n.Node)
	case *ast.BinaryNode:
		if err := w.visit(&n.Left); err != nil {
			return err
		}
		if err := w.visit(&n.Right); err != nil {
			return err
		}
		return checkOperator(n)
	case *ast.ConditionalNode:
		for _, child := range []*ast.Node{&n.Cond, &n.Exp1, &n.Exp2} {
			if err := w.visit(child); err != nil {
				return err
			}
		}
		return nil
	case *ast.MemberNode:
		return w.member(n)
	case *ast.CallNode:
		return w.call(node, n)
	case *ast.BuiltinNode:
		return fmt.Errorf("不允许使用内置函数 %s", n.Name)
	case *ast.NilNode:
		return errors.New("不允许使用 nil")
	case *ast.ChainNode:
		return errors.New("不允许使用可选链 ?.")
	case *ast.SliceNode:
		return errors.New("不允许使用切片")
	case *ast.ArrayNode, *ast.MapNode, *ast.PairNode:
		return errors.New("不允许使用数组或字典字面量")
	case *ast.PredicateNode, *ast.PointerNode:
		return errors.New("不允许使用谓词闭包")
	case *ast.VariableDeclaratorNode, *ast.SequenceNode:
		return errors.New("不允许使用 let 或多条语句")
	default:
		return fmt.Errorf("不支持的表达式节点 %T", *node)
	}
}

// checkOperator 拒绝在编译时能通过、求值时却必然出错的运算符写法，保存时就给出原因：
//   - ?? 的左边是不会为空的列值，求值时必然失败；
//   - 范围 .. 与 in 会为每一行分配整段整数数组（范围过大时直接超出内存预算），数组与字典字面量本来就被禁用；
//   - matches 的正则只能是字符串字面量并在这里校验写法：用数据（例如标的 ID）当正则，ID 里的括号会让整期求值失败。
func checkOperator(n *ast.BinaryNode) error {
	switch n.Operator {
	case "??":
		return errors.New("不允许使用 ??：列值不会为空，求值时必然出错")
	case "..", "in":
		return errors.New("不允许使用范围 .. 与 in")
	case "matches":
		literal, ok := n.Right.(*ast.StringNode)
		if !ok {
			return errors.New("matches 右边只能是字符串字面量（正则表达式）")
		}
		if _, err := regexp.Compile(literal.Value); err != nil {
			return &describedError{message: fmt.Sprintf("matches 的正则表达式无效：%s（%q）", regexpReason(err), literal.Value), cause: err}
		}
	}
	return nil
}

// regexpReasons 是正则语法错误的中文说明。
var regexpReasons = map[syntax.ErrorCode]string{
	syntax.ErrInvalidCharClass:      "字符类写法不合法",
	syntax.ErrInvalidCharRange:      "字符范围不合法",
	syntax.ErrInvalidEscape:         "转义序列不合法",
	syntax.ErrInvalidNamedCapture:   "命名捕获组写法不合法",
	syntax.ErrInvalidPerlOp:         "(?...) 写法不合法",
	syntax.ErrInvalidRepeatOp:       "重复运算符使用不当",
	syntax.ErrInvalidRepeatSize:     "重复次数过大",
	syntax.ErrInvalidUTF8:           "不是合法的 UTF-8",
	syntax.ErrMissingBracket:        "缺少右方括号 ]",
	syntax.ErrMissingParen:          "缺少右括号 )",
	syntax.ErrMissingRepeatArgument: "重复运算符前面没有可重复的内容",
	syntax.ErrTrailingBackslash:     "末尾多了一个反斜杠",
	syntax.ErrUnexpectedParen:       "多了一个右括号 )",
	syntax.ErrNestingDepth:          "括号嵌套太深",
	syntax.ErrLarge:                 "正则表达式太大",
}

func regexpReason(err error) string {
	var syntaxErr *syntax.Error
	if errors.As(err, &syntaxErr) {
		if reason, ok := regexpReasons[syntaxErr.Code]; ok {
			return reason
		}
	}
	return "写法不合法"
}

func (w *walker) identifier(n *ast.IdentifierNode) error {
	switch n.Value {
	case identifierBars:
		w.barsIdentifiers++
		return nil
	case identifierScore:
		if w.stage != StageSelectWhere && w.stage != StageFilterAfter {
			return fmt.Errorf("score 只能在 select.where 和 filter_after 中使用，不能在 %s 中使用", w.stage)
		}
		return nil
	case identifierInstrument:
		return nil
	}
	if strings.HasPrefix(n.Value, normalizerPrefix) || strings.HasPrefix(n.Value, "__") {
		return fmt.Errorf("标识符 %q 是保留名称", n.Value)
	}
	if n.Value == normalizerRank || n.Value == normalizerZScore {
		return fmt.Errorf("%s 必须作为函数调用使用，例如 %s(close)", n.Value, n.Value)
	}
	w.columns[n.Value] = struct{}{}
	return nil
}

func (w *walker) member(n *ast.MemberNode) error {
	inner, ok := n.Node.(*ast.MemberNode)
	if !ok {
		if isBarsIdentifier(n.Node) {
			return errors.New("bars 必须以 bars[0].列名 或 bars[-1].列名 的形式使用")
		}
		if identifier, isIdentifier := n.Node.(*ast.IdentifierNode); isIdentifier && len(w.sources) > 0 {
			return w.sourceMember(identifier.Value, n)
		}
		return errors.New("不允许使用属性访问，只能引用列名或 bars[0].列名、bars[-1].列名")
	}
	if !isBarsIdentifier(inner.Node) {
		return errors.New("不允许使用属性访问，只能引用列名或 bars[0].列名、bars[-1].列名")
	}
	offset, err := barOffset(inner.Property)
	if err != nil {
		return err
	}
	field, ok := memberName(n.Property)
	if !ok {
		return errors.New("bars[...] 之后必须用 .列名 引用列，例如 bars[-1].close")
	}
	if field == identifierScore || field == identifierInstrument || strings.HasPrefix(field, "__") {
		return fmt.Errorf("bars 不能访问 %q", field)
	}
	w.barsIdentifiers++
	w.barsAccesses++
	if offset == 0 {
		w.columns[field] = struct{}{}
	} else {
		w.previous[field] = struct{}{}
		// 环境中 bars 是 [当期, 上一根]，把 -1 改写为 1。
		ast.Patch(&inner.Property, &ast.IntegerNode{Value: 1})
	}
	return nil
}

// sourceMember 记下 来源名.列名 的引用：来源名必须已在 sources 声明，列名不能是保留名称。
func (w *walker) sourceMember(source string, n *ast.MemberNode) error {
	if _, declared := w.sources[source]; !declared {
		return errUndeclaredSource(source)
	}
	field, ok := memberName(n.Property)
	if !ok || n.Method || n.Optional {
		return fmt.Errorf("来源 %s 之后必须用 .列名 引用列，例如 %s.close", source, source)
	}
	if field == identifierScore || field == identifierInstrument || strings.HasPrefix(field, "__") || strings.Contains(field, ".") {
		return fmt.Errorf("来源 %s 不能访问 %q", source, field)
	}
	w.columns[SourceColumn(source, field)] = struct{}{}
	w.usedSources[source] = struct{}{}
	return nil
}

func (w *walker) call(node *ast.Node, n *ast.CallNode) error {
	callee, ok := n.Callee.(*ast.IdentifierNode)
	if !ok {
		return errors.New("不允许调用方法")
	}
	if callee.Value == paramFunction {
		return w.paramCall(node, n)
	}
	if callee.Value != normalizerRank && callee.Value != normalizerZScore {
		return fmt.Errorf("不允许调用函数 %s，只支持 rank、zscore 和 params", callee.Value)
	}
	if !w.stage.crossSectional() {
		return fmt.Errorf("%s 只能在 score 与 select.then.score 中使用", callee.Value)
	}
	if len(n.Arguments) != 1 {
		return fmt.Errorf("%s 需要且只需要一个参数", callee.Value)
	}
	spec := normalizerSpec{variable: fmt.Sprintf("%s%d", normalizerPrefix, len(w.normalizers)), kind: callee.Value, innerSource: n.Arguments[0].String()}
	w.normalizers = append(w.normalizers, spec)
	ast.Patch(node, &ast.IdentifierNode{Value: spec.variable})
	return nil
}

// paramCall 把 params("成员键", "参数名") 改写成变量：两个参数都必须是字符串字面量，成员键必须是可变成员的成员键。
// 变量的值由引擎在每一行从 __params 取（缺值为 NaN）；成员是否在任务里、参数名是否属于该因子由启用时检查。
func (w *walker) paramCall(node *ast.Node, n *ast.CallNode) error {
	if len(n.Arguments) != 2 {
		return errors.New(`params 需要两个参数：params("成员键", "参数名")`)
	}
	member, memberOK := n.Arguments[0].(*ast.StringNode)
	name, nameOK := n.Arguments[1].(*ast.StringNode)
	if !memberOK || !nameOK {
		return errors.New(`params 的两个参数都必须是字符串字面量，例如 params("ma_fast__var", "window")`)
	}
	parsed, err := factorname.ParseMemberKey(member.Value)
	if err != nil {
		return fmt.Errorf("params 的成员键 %q 不合法：%w", member.Value, err)
	}
	if parsed.Kind != factorname.KindVar {
		return fmt.Errorf("params 的成员键 %q 不是可变成员（形如 因子ID__var）", member.Value)
	}
	if err := factorname.ValidateParamName(name.Value); err != nil {
		return fmt.Errorf("params 的参数名不合法：%w", err)
	}
	ref := ParamRef{Variable: fmt.Sprintf("%s%d", paramRefPrefix, len(w.paramRefs)), Member: member.Value, Name: name.Value}
	w.paramRefs = append(w.paramRefs, ref)
	ast.Patch(node, &ast.IdentifierNode{Value: ref.Variable})
	return nil
}

func isBarsIdentifier(node ast.Node) bool {
	identifier, ok := node.(*ast.IdentifierNode)
	return ok && identifier.Value == identifierBars
}

func barOffset(node ast.Node) (int, error) {
	switch n := node.(type) {
	case *ast.IntegerNode:
		if n.Value == 0 {
			return 0, nil
		}
		if n.Value == -1 {
			return -1, nil
		}
	case *ast.UnaryNode:
		if n.Operator == "-" {
			if value, ok := n.Node.(*ast.IntegerNode); ok && value.Value == 1 {
				return -1, nil
			}
		}
	}
	return 0, errors.New("bars 的下标只能是常量 0 或 -1")
}

// memberName 只接受 .列名（或等价的 ["列名"]）形式的属性；bars[0][close] 里的 close 是变量引用，拒绝。
func memberName(node ast.Node) (string, bool) {
	property, ok := node.(*ast.StringNode)
	if !ok {
		return "", false
	}
	return property.Value, property.Value != ""
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
