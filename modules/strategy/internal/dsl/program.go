package dsl

import (
	"fmt"
	"sort"
)

// CompiledRule 是一条规则及其各阶段已编译的表达式。
type CompiledRule struct {
	Rule        Rule
	Filter      *Expression
	Score       *Expression
	SelectWhere *Expression
	FilterAfter *Expression
	ThenScore   *Expression
	HoldEntry   *Expression
	HoldExit    *Expression
	Scale       *Expression
	// Let 是配对规则的中间量，按书写顺序；其他规则为空。
	Let []CompiledLet
}

// stageSource 是规则一个阶段的表达式文本。
type stageSource struct {
	stage  Stage
	source string
}

// stageSources 按固定顺序返回规则各阶段的表达式文本（可能为空）。新增阶段只改这里与 stageTargets，两者顺序一一对应。
func (r Rule) stageSources() []stageSource {
	sources := []stageSource{
		{StageFilter, r.Filter},
		{StageScore, r.Score},
		{StageSelectWhere, r.Select.Where},
		{StageFilterAfter, r.FilterAfter},
		{StageThenScore, ""},
		{StageHoldEntry, ""},
		{StageHoldExit, ""},
		{StageScale, ""},
	}
	if r.Select.Then != nil {
		sources[4].source = r.Select.Then.Score
	}
	if r.Hold != nil {
		sources[5].source, sources[6].source = r.Hold.Entry, r.Hold.Exit
	}
	if r.Scale != nil {
		sources[7].source = r.Scale.Expr
	}
	return sources
}

// stageTargets 返回与 stageSources 同序的编译结果位置。
func (r *CompiledRule) stageTargets() []**Expression {
	return []**Expression{&r.Filter, &r.Score, &r.SelectWhere, &r.FilterAfter, &r.ThenScore, &r.HoldEntry, &r.HoldExit, &r.Scale}
}

// DirectColumns 是规则直接写列名（不经表达式）引用的当期列：select.group.by 与 method=column 时的 weight.column
// （主帧的列名，或写作 来源名.列名 的来源列，以及配对规则的 let/long.*/short.*/ratio；
// 与表达式引用的列走同一条路：计入必需列、SourceColumns 与缺数划分）。
func (r Rule) DirectColumns() []string {
	set := make(map[string]struct{}, 2)
	if r.Select.Group != nil {
		set[r.Select.Group.By] = struct{}{}
	}
	if r.Weight.Method == WeightMethodColumn && r.Weight.Column != "" {
		set[r.Weight.Column] = struct{}{}
	}
	if len(set) == 0 {
		return nil
	}
	return sortedKeys(set)
}

// Expressions 按固定顺序返回非空的阶段表达式。
func (r *CompiledRule) Expressions() []*Expression {
	targets := r.stageTargets()
	out := make([]*Expression, 0, len(targets))
	for _, target := range targets {
		if *target != nil {
			out = append(out, *target)
		}
	}
	return out
}

// Columns 返回该规则引用的全部当期列；配对规则见 ExpandLets。
func (r *CompiledRule) Columns() []string {
	set := make(map[string]struct{})
	for _, expression := range r.Expressions() {
		for _, column := range expression.AllColumns() {
			set[column] = struct{}{}
		}
	}
	for _, column := range r.Rule.DirectColumns() {
		set[column] = struct{}{}
	}
	columns := r.ExpandLets(set)
	if len(columns) == 0 && r.Rule.IsPair() {
		// 只写常数分数的配对也要看两条腿有没有行、是否停牌：没有列就没有地方记原因，缺一根就会被平仓。
		return []string{SourceColumn(LegLong, PairProbeColumn), SourceColumn(LegShort, PairProbeColumn)}
	}
	return columns
}

// PreviousColumns 返回该规则通过 bars[-1] 引用的上一根列。
func (r *CompiledRule) PreviousColumns() []string {
	set := make(map[string]struct{})
	for _, expression := range r.Expressions() {
		for _, column := range expression.AllPreviousColumns() {
			set[column] = struct{}{}
		}
	}
	return sortedKeys(set)
}

// Program 是启用实例时编译出的可执行策略；它只存在于内存，重启后由 DSL 文本与 View 列重新编译。
type Program struct {
	Strategy Strategy
	Rules    []CompiledRule
	// Params 是 factor_params 的已编译表达式（按成员键、参数名排序）。
	Params []CompiledParam
	// ParamRefs 是规则与参数表达式里 params(成员键, 参数名) 引用的全部参数（去重排序）；非空时求值需要读取 __params 列。
	ParamRefs []ParamRef
	// Columns 是引用的全部当期列（排序）：主帧的列，以及写作 来源名.列名 的来源列。
	Columns         []string
	PreviousColumns []string
	UsesPreviousBar bool
	// SourceColumns 是各附加来源被引用的列（来源名 → 去掉前缀的列名，排序）；没有来源时为空。
	SourceColumns map[string][]string
	// MarketColumns 只有配对策略填：各市场要读的列（不带 long.、short. 前缀）；这时 Columns 是它们的并集。
	MarketColumns map[string][]string
}

// ColumnsFor 返回读某个市场的主帧 View 要取的当期列：配对策略两条腿的列可以不同，按市场分开；其余策略各市场相同。
func (p *Program) ColumnsFor(market string) []string {
	if p.MarketColumns != nil {
		return p.MarketColumns[market]
	}
	return p.MainColumns()
}

// MainColumns 返回主帧的当期列（不含来源列）：读主帧 View 的行用它。
func (p *Program) MainColumns() []string {
	if len(p.SourceColumns) == 0 {
		return p.Columns
	}
	return ColumnsBySource(p.Columns)[""]
}

// Compile 用绑定 View 的列编译全部表达式。引用不存在的列、类型不匹配都会在这里报错。
func Compile(strategy Strategy, columns []string) (*Program, error) {
	if err := Validate(&strategy); err != nil {
		return nil, err
	}
	available := make(map[string]struct{}, len(columns))
	for _, column := range columns {
		available[column] = struct{}{}
	}
	if err := checkSourceColumnClash(strategy, available); err != nil {
		return nil, err
	}
	sources := strategy.sourceSet()
	program := &Program{Strategy: strategy, Rules: make([]CompiledRule, 0, len(strategy.Rules))}
	allColumns := make(map[string]struct{})
	allPrevious := make(map[string]struct{})
	refs := make(map[ParamRef]struct{})
	for _, rule := range strategy.Rules {
		if rule.IsPair() {
			compiled, err := compilePairRule(rule, available)
			if err != nil {
				return nil, err
			}
			for _, column := range compiled.Columns() {
				allColumns[column] = struct{}{}
			}
			program.Rules = append(program.Rules, compiled)
			continue
		}
		compiled := CompiledRule{Rule: rule}
		var err error
		targets := compiled.stageTargets()
		for i, item := range rule.stageSources() {
			if item.source == "" {
				continue
			}
			*targets[i], err = compileExpressionIn(item.source, item.stage, available, sources)
			if err != nil {
				return nil, fmt.Errorf("规则 %s 的 %s 表达式无效：%w", rule.ID, item.stage, err)
			}
		}
		for _, column := range rule.DirectColumns() {
			if _, ok := available[column]; !ok {
				return nil, fmt.Errorf("规则 %s 引用的列 %q 不存在于绑定的 View", rule.ID, column)
			}
		}
		for _, column := range compiled.Columns() {
			allColumns[column] = struct{}{}
		}
		// 止损的价格列是可选列：一并读取，但不进规则的必需列（缺值不算缺数）；View 必须提供它们。
		for _, column := range rule.StopColumns() {
			if _, ok := available[column]; !ok {
				return nil, fmt.Errorf("规则 %s 的 stop 需要列 %q，绑定的 View 没有", rule.ID, column)
			}
			allColumns[column] = struct{}{}
		}
		for _, column := range compiled.PreviousColumns() {
			allPrevious[column] = struct{}{}
		}
		for _, expression := range compiled.Expressions() {
			for _, ref := range expression.AllParamRefs() {
				refs[ref] = struct{}{}
			}
		}
		program.Rules = append(program.Rules, compiled)
	}
	if strategy.HasPairs() {
		program.MarketColumns = pairMarketColumns(strategy.Market, allColumns)
		clear(allColumns)
		for _, columns := range program.MarketColumns {
			for _, column := range columns {
				allColumns[column] = struct{}{}
			}
		}
	}
	params, err := compileParams(strategy, available)
	if err != nil {
		return nil, err
	}
	for _, param := range params {
		for _, column := range param.Columns() {
			allColumns[column] = struct{}{}
		}
		for _, column := range param.PreviousColumns() {
			allPrevious[column] = struct{}{}
		}
		for _, expression := range []*Expression{param.Default, param.PerSubject} {
			for _, ref := range expression.AllParamRefs() {
				refs[ref] = struct{}{}
			}
		}
	}
	program.Params = params
	program.ParamRefs = sortedParamRefs(refs)
	program.Columns = sortedKeys(allColumns)
	if strategy.HasSources() {
		grouped := ColumnsBySource(program.Columns)
		delete(grouped, "")
		if len(grouped) > 0 {
			program.SourceColumns = grouped
		}
	}
	program.PreviousColumns = sortedKeys(allPrevious)
	program.UsesPreviousBar = len(program.PreviousColumns) > 0
	return program, nil
}

// ReferencedColumns 在不知道 View 列的情况下返回 DSL 引用的全部列名（当期与上一根的并集）。
// 用于启用前的列解析与提示。配对策略的列带 long.、short. 前缀，结果里还会有 ratio 与 let 名（用 PairMarketColumns 按市场取列）。
func ReferencedColumns(strategy Strategy) ([]string, error) {
	set := make(map[string]struct{})
	for _, rule := range strategy.Rules {
		sources := strategy.ruleSources(rule)
		for _, item := range rule.Let {
			expression, err := analyzeIn(item.Expr, StageScale, sources)
			if err != nil {
				return nil, fmt.Errorf("规则 %s 的 let.%s 表达式无效：%w", rule.ID, item.Name, err)
			}
			for _, column := range expression.AllColumns() {
				set[column] = struct{}{}
			}
		}
		for _, column := range rule.StopColumns() {
			set[column] = struct{}{}
		}
		for _, column := range rule.DirectColumns() {
			set[column] = struct{}{}
		}
		for _, item := range rule.stageSources() {
			if item.source == "" {
				continue
			}
			expression, err := analyzeIn(item.source, item.stage, sources)
			if err != nil {
				return nil, fmt.Errorf("规则 %s 的 %s 表达式无效：%w", rule.ID, item.stage, err)
			}
			for _, column := range expression.AllColumns() {
				set[column] = struct{}{}
			}
			for _, column := range expression.AllPreviousColumns() {
				set[column] = struct{}{}
			}
		}
	}
	if err := referencedParamExprColumns(strategy, set); err != nil {
		return nil, err
	}
	return sortedKeys(set), nil
}

// ReferencedParamRefs 在不知道任务的情况下返回 DSL 里 params(成员键, 参数名) 引用的全部参数（去重排序），
// 以及 factor_params 输出的参数；用于启用前对照任务的成员与定义的参数声明做检查。
func ReferencedParamRefs(strategy Strategy) ([]ParamRef, error) {
	refs := make(map[ParamRef]struct{})
	if strategy.HasPairs() {
		return nil, nil // 配对规则不支持 params()，保存时已拒绝
	}
	sources := strategy.sourceSet()
	collect := func(source string, stage Stage, where string) error {
		if source == "" {
			return nil
		}
		expression, err := analyzeIn(source, stage, sources)
		if err != nil {
			return fmt.Errorf("%s 无效：%w", where, err)
		}
		for _, ref := range expression.AllParamRefs() {
			refs[ref] = struct{}{}
		}
		return nil
	}
	for _, rule := range strategy.Rules {
		for _, item := range rule.stageSources() {
			if err := collect(item.source, item.stage, fmt.Sprintf("规则 %s 的 %s 表达式", rule.ID, item.stage)); err != nil {
				return nil, err
			}
		}
	}
	for _, output := range strategy.FactorParamOutputs() {
		where := "factor_params." + output.Member + "." + output.Name
		if err := collect(output.Expr.Default, StageScore, where+".default"); err != nil {
			return nil, err
		}
		if err := collect(output.Expr.PerSubject, StageScore, where+".per_subject"); err != nil {
			return nil, err
		}
	}
	return sortedParamRefs(refs), nil
}

func sortedParamRefs(set map[ParamRef]struct{}) []ParamRef {
	refs := make([]ParamRef, 0, len(set))
	for ref := range set {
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
