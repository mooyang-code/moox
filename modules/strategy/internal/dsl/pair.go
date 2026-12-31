package dsl

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
	"gopkg.in/yaml.v3"
)

// 本文件是配对规则（type: pair）：对象是“一对”（多腿 + 空腿）而不是一个标的。表达式用 long.列名、short.列名 读两条腿的列，
// let 定义中间量；过滤、打分、选择、进出场与配权的含义和 rank 规则相同，求值见 engine 的 pair.go。
const (
	// RuleTypePair 是配对规则。
	RuleTypePair = "pair"
	// PairsSpotSwap 是 pairs 的自动写法：现货、永续两个市场都在架的标的各配成一对“现货多、永续空”。
	PairsSpotSwap = "spot_swap"

	LegLong  = "long"
	LegShort = "short"

	identifierRatio = "ratio"
	// defaultPairKeepBars 是配对规则没写 on_missing 时的缺数保持根数：两条腿一起保持，不因偶尔缺一根而平仓。
	defaultPairKeepBars = 24
	// MaxLets 是一条规则 let 的个数上限。
	MaxLets = 32
)

var (
	minPairRatio = quant.Must("0.1")
	maxPairRatio = quant.Must("10")
	pairLegs     = map[string]struct{}{LegLong: {}, LegShort: {}}
)

// Pair 是一对：做多 Long、做空 Short，Ratio 是空腿名义 ÷ 多腿名义。
type Pair struct {
	ID    string
	Long  string
	Short string
	Ratio quant.Decimal
}

// LetItem 是 let 的一项：名字与数值表达式。
type LetItem struct {
	Name string
	Expr string
}

// CompiledLet 是已编译的 let 项。
type CompiledLet struct {
	Name       string
	Expression *Expression
}

// IsPair 报告规则是配对规则。
func (r Rule) IsPair() bool { return r.Type == RuleTypePair }

// HasPairs 报告策略由配对规则组成（配对规则不能与 rank 规则混写，看一条就够）。
func (s Strategy) HasPairs() bool { return len(s.Rules) > 0 && s.Rules[0].IsPair() }

// LegMarket 返回一条腿所在的市场：空腿固定在永续，多腿在 market.select 为 both 时是现货、为 swap 时也是永续。
func (m Market) LegMarket(leg string) string {
	if leg == LegLong && m.Select == MarketBoth {
		return MarketSpot
	}
	return MarketSwap
}

// ruleSources 返回规则的表达式里能用的列前缀：配对规则是 long、short，其余是声明的附加来源。
func (s Strategy) ruleSources(rule Rule) map[string]struct{} {
	if rule.IsPair() {
		return pairLegs
	}
	return s.sourceSet()
}

func decodePairs(node *yaml.Node, path string) (pairs []Pair, auto bool, err error) {
	if node != nil && node.Kind == yaml.ScalarNode {
		if strings.TrimSpace(node.Value) != PairsSpotSwap {
			return nil, false, fmt.Errorf("%s 只能是配对列表或 %s", path, PairsSpotSwap)
		}
		return nil, true, nil
	}
	if node == nil || node.Kind != yaml.SequenceNode || len(node.Content) == 0 {
		return nil, false, fmt.Errorf("%s 必须是非空的配对列表，或 %s", path, PairsSpotSwap)
	}
	for i, item := range node.Content {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		fields, err := mappingFields(item, itemPath)
		if err != nil {
			return nil, false, err
		}
		pair := Pair{Ratio: quant.One()}
		for _, f := range fields {
			fieldPath := itemPath + "." + f.key
			switch f.key {
			case "id":
				pair.ID, err = scalarRequiredText(f.value, fieldPath)
			case "long":
				pair.Long, err = scalarRequiredText(f.value, fieldPath)
			case "short":
				pair.Short, err = scalarRequiredText(f.value, fieldPath)
			case "ratio":
				pair.Ratio, err = scalarDecimal(f.value, fieldPath)
			default:
				return nil, false, fmt.Errorf("%s 包含未知字段 %q", itemPath, f.key)
			}
			if err != nil {
				return nil, false, err
			}
		}
		if pair.ID == "" || pair.Long == "" || pair.Short == "" {
			return nil, false, fmt.Errorf("%s 必须写 id、long、short", itemPath)
		}
		pairs = append(pairs, pair)
	}
	return pairs, false, nil
}

func decodeLet(node *yaml.Node, path string) ([]LetItem, error) {
	fields, err := mappingFields(node, path)
	if err != nil {
		return nil, err
	}
	items := make([]LetItem, 0, len(fields))
	for _, f := range fields {
		expr, err := scalarRequiredText(f.value, path+"."+f.key)
		if err != nil {
			return nil, err
		}
		items = append(items, LetItem{Name: f.key, Expr: expr})
	}
	return items, nil
}

// pairUnsupportedFields 是配对规则不支持的规则字段：方向、市场和标的都由配对决定，分批换仓与止损按单个标的设计。
var pairUnsupportedFields = []string{"side", "market", "pool", "allow_empty", "holding", "stop"}

// checkPairFields 在解析时核对配对规则与 rank 规则各自的字段（written 是规则写出的字段）。
func checkPairFields(path string, rule Rule, written map[string]struct{}) error {
	has := func(key string) bool { _, ok := written[key]; return ok }
	if !rule.IsPair() {
		for _, key := range []string{"pairs", "let"} {
			if has(key) {
				return fmt.Errorf("%s 的 %s 只能用在 type: pair 的规则里", path, key)
			}
		}
		return nil
	}
	if !has("pairs") {
		return fmt.Errorf("%s 是配对规则，必须写 pairs", path)
	}
	for _, key := range pairUnsupportedFields {
		if has(key) {
			return fmt.Errorf("%s 是配对规则，不支持 %s", path, key)
		}
	}
	if has("universe") && !rule.PairsAuto {
		return fmt.Errorf("%s 已经写了配对列表，不能再写 universe", path)
	}
	return nil
}

// validatePairRule 校验一条配对规则并填默认值：不守门（某一对缺数只影响这一对），缺数默认保持，写了配对列表时默认全部可持有。
func validatePairRule(prefix string, rule *Rule) error {
	rule.AllowEmpty = true
	if rule.OnMissing == nil {
		rule.OnMissing = &OnMissing{KeepBars: defaultPairKeepBars}
	}
	if rule.Select.Group != nil {
		return fmt.Errorf("%s 是配对规则，不支持 select.group", prefix)
	}
	if rule.Weight.Method == WeightMethodSignal {
		return fmt.Errorf("%s 是配对规则，不支持 weight.method: signal", prefix)
	}
	if rule.PairsAuto == (len(rule.Pairs) > 0) {
		return fmt.Errorf("%s 的 pairs 必须是非空的配对列表，或 %s", prefix, PairsSpotSwap)
	}
	if !rule.PairsAuto {
		if !rule.HasSelect {
			rule.Select, rule.HasSelect = Select{Top: float64(len(rule.Pairs))}, true
		}
		for _, pair := range rule.Pairs {
			if !ruleIDPattern.MatchString(pair.ID) {
				return fmt.Errorf("%s 的配对 id %q 必须是小写字母开头的 snake_case", prefix, pair.ID)
			}
			if pair.Ratio.Cmp(minPairRatio) < 0 || pair.Ratio.Cmp(maxPairRatio) > 0 {
				return fmt.Errorf("%s 的配对 %s 的 ratio 必须在 %s 到 %s 之间", prefix, pair.ID, minPairRatio.String(), maxPairRatio.String())
			}
		}
		// 两条腿就是这条规则要读的标的：换成规则级选币范围，取数与引用检查沿用同一条路。
		rule.Universe = legUniverse(rule.Pairs)
	} else if u := rule.Universe; u != nil && (u.has(universeMinAge) || u.has(universeMaxAge) || u.has(universeAgeMarkets)) {
		return fmt.Errorf("%s 是配对规则，年龄只能写在策略级 universe.min_age_bars", prefix)
	}
	return validateLets(prefix, rule)
}

// legUniverse 返回只含两条腿标的的规则级选币范围。
func legUniverse(pairs []Pair) *RuleUniverse {
	seen := make(map[string]struct{}, 2*len(pairs))
	var include []string
	for _, pair := range pairs {
		for _, id := range []string{pair.Long, pair.Short} {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				include = append(include, id)
			}
		}
	}
	return &RuleUniverse{Universe: Universe{Include: include}, Fields: map[string]struct{}{
		universeTags: {}, universeExcludeTags: {}, universeInclude: {}, universeExclude: {}}}
}

// validateLets 校验 let 的名字与表达式，再核对全部表达式里的裸名字：只能是 ratio 与已定义的 let，
// 漏写 long.、short. 前缀或写错名字在保存时就报错。
func validateLets(prefix string, rule *Rule) error {
	if len(rule.Let) > MaxLets {
		return fmt.Errorf("%s 的 let 至多 %d 项", prefix, MaxLets)
	}
	known, used := map[string]struct{}{identifierRatio: {}}, map[string]struct{}{}
	check := func(where, source string, stage Stage) error {
		expression, err := analyzeIn(source, stage, pairLegs)
		if err != nil {
			return fmt.Errorf("%s 的 %s 表达式无效：%w", prefix, where, err)
		}
		if len(expression.AllPreviousColumns()) > 0 {
			return fmt.Errorf("%s 的 %s 不能用 bars[-1]", prefix, where)
		}
		if len(expression.AllParamRefs()) > 0 {
			return fmt.Errorf("%s 的 %s 不能用 params()", prefix, where)
		}
		for _, column := range expression.AllColumns() {
			if leg, _ := SplitSourceColumn(column); leg != "" {
				continue
			}
			if _, ok := known[column]; !ok {
				return fmt.Errorf("%s 的 %s 里的 %q 没有定义：读列要写 long.列名 或 short.列名，中间量要先在 let 里定义", prefix, where, column)
			}
			used[column] = struct{}{}
		}
		return nil
	}
	for _, item := range rule.Let {
		where := "let." + item.Name
		if _, exists := known[item.Name]; exists || !ValidSourceName(item.Name) || item.Name == LegLong || item.Name == LegShort {
			return fmt.Errorf("%s 的 let 名字 %q 不可用：要用小写字母开头的 snake_case，不能重复，也不能是 ratio、long、short 等保留名", prefix, item.Name)
		}
		// 与 scale 一样逐行求值的数值表达式，不能用截面函数。
		if err := check(where, item.Expr, StageScale); err != nil {
			return err
		}
		known[item.Name] = struct{}{}
	}
	for _, item := range rule.stageSources() {
		if item.source == "" {
			continue
		}
		if err := check(string(item.stage), item.source, item.stage); err != nil {
			return err
		}
	}
	if rule.Weight.Method == WeightMethodColumn {
		col := rule.Weight.Column
		if leg, _ := SplitSourceColumn(col); leg != "" {
			if _, ok := pairLegs[leg]; !ok {
				return fmt.Errorf("%s 的 weight.column 写了 %s：配对规则读列要写 long.列名 或 short.列名", prefix, col)
			}
		} else if _, ok := known[col]; !ok {
			return fmt.Errorf("%s 的 weight.column 里的 %q 没有定义：读列要写 long.列名 或 short.列名，中间量要先在 let 里定义", prefix, col)
		} else {
			used[col] = struct{}{}
		}
	}
	for _, item := range rule.Let {
		if _, ok := used[item.Name]; !ok {
			return fmt.Errorf("%s 的 let.%s 没有被用到，请删掉", prefix, item.Name)
		}
	}
	return nil
}

// validatePairStrategy 校验含配对规则的策略：只能有配对规则，两条腿各自的市场固定，同一个标的在一个市场只能属于一对。
func validatePairStrategy(s *Strategy) error {
	pairs := 0
	for _, rule := range s.Rules {
		if rule.IsPair() {
			pairs++
		}
	}
	if pairs == 0 {
		return nil
	}
	switch {
	case pairs != len(s.Rules):
		return errors.New("配对规则不能与 rank 规则写在同一份策略里")
	case len(s.Sources) > 0:
		return errors.New("配对策略不支持 sources")
	case len(s.FactorParams) > 0:
		return errors.New("配对策略不支持 factor_params")
	case s.Portfolio.HasMaxWeight || s.Portfolio.Limits != nil:
		return errors.New("配对策略不支持 portfolio.max_weight 与 portfolio.limits：单独截断一条腿会破坏比例，请用规则的 weight.cap 限制每一对")
	case s.Universe.MaxAgeBars > 0 || s.Universe.AllMarkets():
		return errors.New("配对策略的年龄只支持 universe.min_age_bars（两条腿都要满足）")
	case s.Portfolio.MinUniverse > 0:
		return errors.New("配对规则不参与整期守门，portfolio.min_universe 不起作用，请删掉")
	case !s.MarketDeclared || s.Market.Prefer != MarketSwap || (s.Market.Select != MarketSwap && s.Market.Select != MarketBoth):
		return errors.New("配对策略必须写 market：select: swap（两条腿都在永续），或 select: both, prefer: swap（多腿现货、空腿永续）")
	}
	ids, legs := map[string]struct{}{}, map[string]string{}
	spot := quant.Zero()
	for _, rule := range s.Rules {
		if rule.PairsAuto {
			if s.Market.Select != MarketBoth || len(s.Rules) > 1 {
				return fmt.Errorf("规则 %s 的 pairs: %s 需要 market.select 为 both，并且是策略里唯一的规则", rule.ID, PairsSpotSwap)
			}
		}
		if u := s.Universe; !rule.PairsAuto && len(u.Tags)+len(u.ExcludeTags)+len(u.Include)+len(u.Exclude) > 0 {
			return fmt.Errorf("规则 %s 写了配对列表，策略级 universe 的标签与黑白名单不起作用，请删掉", rule.ID)
		}
		minRatio := quant.One()
		for i, pair := range rule.Pairs {
			if _, dup := ids[pair.ID]; dup {
				return fmt.Errorf("配对 id %q 重复", pair.ID)
			}
			ids[pair.ID] = struct{}{}
			for _, leg := range []struct{ name, subject string }{{LegLong, pair.Long}, {LegShort, pair.Short}} {
				key := leg.subject + "|" + s.Market.LegMarket(leg.name)
				if other, used := legs[key]; used {
					return fmt.Errorf("%s 在同一个市场里同时属于配对 %s 与 %s：一个标的只能属于一对，请拆成两个策略", leg.subject, other, pair.ID)
				}
				legs[key] = pair.ID
			}
			if i == 0 || pair.Ratio.Cmp(minRatio) < 0 {
				minRatio = pair.Ratio
			}
		}
		spot = spot.Add(rule.Weight.Total.Div(quant.One().Add(minRatio)))
	}
	if s.Market.Select == MarketBoth && spot.Cmp(quant.One()) > 0 {
		return fmt.Errorf("现货腿合计最多占 %s，超过 1：现货不能加杠杆，请减小 weight.total", spot.RoundTo(4).String())
	}
	return nil
}

// compilePairRule 编译一条配对规则。available 是带 long.、short. 前缀的列。
func compilePairRule(rule Rule, available map[string]struct{}) (CompiledRule, error) {
	compiled := CompiledRule{Rule: rule}
	known := make(map[string]struct{}, len(available)+len(rule.Let)+1)
	for column := range available {
		known[column] = struct{}{}
	}
	known[identifierRatio] = struct{}{}
	for _, item := range rule.Let {
		expression, err := compileExpressionIn(item.Expr, StageScale, known, pairLegs)
		if err != nil {
			return CompiledRule{}, fmt.Errorf("规则 %s 的 let.%s 表达式无效：%w", rule.ID, item.Name, err)
		}
		compiled.Let = append(compiled.Let, CompiledLet{Name: item.Name, Expression: expression})
		known[item.Name] = struct{}{}
	}
	targets := compiled.stageTargets()
	for i, item := range rule.stageSources() {
		if item.source == "" {
			continue
		}
		expression, err := compileExpressionIn(item.source, item.stage, known, pairLegs)
		if err != nil {
			return CompiledRule{}, fmt.Errorf("规则 %s 的 %s 表达式无效：%w", rule.ID, item.stage, err)
		}
		*targets[i] = expression
	}
	for _, column := range rule.DirectColumns() {
		if _, ok := known[column]; !ok {
			return CompiledRule{}, fmt.Errorf("规则 %s 引用的列 %q 不存在于绑定的 View", rule.ID, column)
		}
	}
	return compiled, nil
}

// ExpandLets 把列集合里的 let 名展开：返回两条腿的列（排序）在前、用到的 let 名（书写顺序）在后，去掉恒有值的 ratio。
// 缺数时先报缺的是哪一列，再报哪个中间量算不出来。不是配对规则时原样返回排序后的列。
func (r *CompiledRule) ExpandLets(set map[string]struct{}) []string {
	if !r.Rule.IsPair() {
		return sortedKeys(set)
	}
	used, leaves := make(map[string]struct{}), make(map[string]struct{})
	for name := range set {
		used[name] = struct{}{}
	}
	// 后面的 let 只能引用前面的：倒着展开一遍就够。
	for i := len(r.Let) - 1; i >= 0; i-- {
		if _, ok := used[r.Let[i].Name]; ok {
			for _, column := range r.Let[i].Expression.AllColumns() {
				used[column] = struct{}{}
			}
		}
	}
	for name := range used {
		if leg, _ := SplitSourceColumn(name); leg != "" {
			leaves[name] = struct{}{}
		}
	}
	out := sortedKeys(leaves)
	for _, item := range r.Let {
		if _, ok := used[item.Name]; ok {
			out = append(out, item.Name)
		}
	}
	return out
}

// pairMarketColumns 把两条腿的列换成各市场要读的列。每个市场至少读 close：没有引用某个市场的列时，也要靠它判断
// 这个市场有没有行、标的是否停牌。
func pairMarketColumns(mode Market, legColumns map[string]struct{}) map[string][]string {
	sets := map[string]map[string]struct{}{}
	for _, leg := range []string{LegLong, LegShort} {
		market := mode.LegMarket(leg)
		if sets[market] == nil {
			sets[market] = map[string]struct{}{PairProbeColumn: {}}
		}
	}
	for name := range legColumns {
		if leg, column := SplitSourceColumn(name); leg != "" {
			sets[mode.LegMarket(leg)][column] = struct{}{}
		}
	}
	out := make(map[string][]string, len(sets))
	for market, set := range sets {
		out[market] = sortedKeys(set)
	}
	return out
}

// PairProbeColumn 是配对策略在每个市场必读的列。
const PairProbeColumn = "close"

// PairMarketColumns 返回配对策略在各市场要读的列（不带前缀，排序），不需要知道 View 的列。
func PairMarketColumns(s Strategy) (map[string][]string, error) {
	referenced, err := ReferencedColumns(s)
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(referenced))
	for _, column := range referenced {
		set[column] = struct{}{}
	}
	return pairMarketColumns(s.Market, set), nil
}
