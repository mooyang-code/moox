package dsl

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
	frequencypkg "github.com/mooyang-code/moox/packages/frequency"
)

var ruleIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// supportedFrequency 报告 DSL 是否支持这个基础周期：只支持定长的分钟、小时与日线（30 秒、周线、月线不支持）。
func supportedFrequency(bar frequencypkg.Frequency) bool {
	duration := bar.Duration()
	return duration >= time.Minute && duration <= 24*time.Hour
}

// supportedBar 报告 DSL 是否支持这个周期（含可选 K 线偏移）：基础周期须为定长的分钟、小时与日线
// （ParseBar 已拒绝非日内周期带偏移）。
func supportedBar(bar frequencypkg.Bar) bool {
	return supportedFrequency(bar.Base)
}

// supportedBars 返回 DSL 提示用的标准周期，从短到长（其余整除一天的周期如 45m 及日内偏移写法如 1h@15m 也被接受）。
func supportedBars() []string {
	bars := make([]string, 0)
	for _, bar := range frequencypkg.Standard() {
		if supportedFrequency(bar) {
			bars = append(bars, string(bar))
		}
	}
	return bars
}

// 取值上限：超出这些量级的写法没有实际意义，却会让时间换算溢出、权重变成天文数字。
const (
	// MaxCount 是 min_age_bars、min_universe、select.top / bottom / buffer 与 holding.bars 的上限。
	MaxCount = 10000
	// MaxHoldingOffsets 是 holding.offsets 个数的上限：每个批次都随规则状态逐期保存。
	MaxHoldingOffsets = 64
)

// MaxLeverage 是 portfolio.leverage 的上限（各规则 weight.total 之和不超过 leverage，因此也限住了权重）。
var MaxLeverage = quant.Must("10")

// Validate 校验结构、字段取值和表达式语法；不需要知道 View 的列，列的存在性在 Compile 时检查。
// 校验会就地规范化 side 与 method 的默认值；portfolio 的默认值在解析时填入，显式写出的 0 按原值校验。
func Validate(s *Strategy) error {
	if s == nil {
		return errors.New("策略 DSL 为空")
	}
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" {
		return errors.New("策略 DSL 缺少 name")
	}
	if s.Bar != "" {
		bar, err := frequencypkg.ParseBar(s.Bar)
		if err != nil || !supportedBar(bar) {
			return fmt.Errorf("bar %q 不受支持，可选：%s", s.Bar, strings.Join(supportedBars(), "、"))
		}
		s.Bar = bar.String()
	}
	if s.MarketDeclared {
		if err := validateMarketCombination(&s.Market); err != nil {
			return err
		}
	}
	if err := validateSources(s); err != nil {
		return err
	}
	if s.Pool != nil {
		if err := validatePool(s); err != nil {
			return err
		}
		if err := validatePortfolio(&s.Portfolio); err != nil {
			return err
		}
		return validateAnchorAlignment(s)
	}
	if err := validateUniverseAges("universe", s.Universe); err != nil {
		return err
	}
	if err := validatePortfolio(&s.Portfolio); err != nil {
		return err
	}
	if err := validateFactorParams(s); err != nil {
		return err
	}
	if len(s.Rules) == 0 {
		return errors.New("策略 DSL 至少需要一条规则")
	}
	ids := make(map[string]struct{}, len(s.Rules))
	totalBudget := quant.Zero()
	for i := range s.Rules {
		rule := &s.Rules[i]
		if err := validateRule(rule, s.ruleSources(*rule)); err != nil {
			return err
		}
		if _, exists := ids[rule.ID]; exists {
			return fmt.Errorf("规则 id %q 重复", rule.ID)
		}
		if err := validateRuleUniverse("规则 "+rule.ID, s, rule); err != nil {
			return err
		}
		if err := validateRuleMarket(s, rule); err != nil {
			return err
		}
		// rank 规则的可用标的数达不到 min_universe 时整期跳过：只由 include 构成的白名单（含 pool 简写改写而来）
		// 去重后比它还小，这条规则就永远无法运行。写了 allow_empty 的规则不参与守门，不做这项检查。
		universe := s.RuleUniverse(*rule)
		if rule.Type == RuleTypeRank && !rule.AllowEmpty && len(universe.Tags) == 0 && len(universe.Include) > 0 {
			if size := includeOnlyUniverse(universe); size < s.Portfolio.MinUniverse {
				return fmt.Errorf("规则 %s 使用的 universe 只由 include 给出 %d 个标的（去掉 exclude 后），少于 portfolio.min_universe=%d，这条规则永远无法通过守门", rule.ID, size, s.Portfolio.MinUniverse)
			}
		}
		ids[rule.ID] = struct{}{}
		totalBudget = totalBudget.Add(rule.Weight.Total)
	}
	if totalBudget.Cmp(s.Portfolio.Leverage) > 0 {
		return fmt.Errorf("各规则 weight.total 之和 %s 超过 portfolio.leverage %s", totalBudget.String(), s.Portfolio.Leverage.String())
	}
	if err := validatePairStrategy(s); err != nil {
		return err
	}
	if err := validateLimitsTarget(s.Portfolio, ids, "规则 id"); err != nil {
		return err
	}
	if err := validateAnchorAlignment(s); err != nil {
		return err
	}
	if err := validateSourcesReferenced(s); err != nil {
		return err
	}
	// 显式写了 market 时，保存就按这个模式校验做空、杠杆与 factor_params，不必等到启用；没写时模式取决于绑定的任务，启用时再校验。
	if s.MarketDeclared {
		return ValidateMode(*s, s.Market)
	}
	return nil
}

// includeOnlyUniverse 返回只由 include 构成的白名单去掉 exclude 并去重后的标的数。
func includeOnlyUniverse(universe Universe) int {
	excluded := make(map[string]struct{}, len(universe.Exclude))
	for _, id := range universe.Exclude {
		excluded[id] = struct{}{}
	}
	seen := make(map[string]struct{}, len(universe.Include))
	for _, id := range universe.Include {
		if _, ok := excluded[id]; ok {
			continue
		}
		seen[id] = struct{}{}
	}
	return len(seen)
}

func validatePortfolio(p *Portfolio) error {
	if p.Leverage.IsZero() || p.Leverage.IsNegative() {
		return errors.New("portfolio.leverage 必须大于 0")
	}
	if p.Leverage.Cmp(MaxLeverage) > 0 {
		return fmt.Errorf("portfolio.leverage 不能超过 %s", MaxLeverage.String())
	}
	if p.HasMaxWeight {
		if p.MaxWeight.IsZero() || p.MaxWeight.IsNegative() {
			return errors.New("portfolio.max_weight 必须大于 0")
		}
		if p.MaxWeight.Cmp(p.Leverage) > 0 {
			return errors.New("portfolio.max_weight 不能超过 portfolio.leverage")
		}
	}
	if p.MinUniverse < 0 {
		return errors.New("portfolio.min_universe 不能为负数")
	}
	if p.MinUniverse > MaxCount {
		return fmt.Errorf("portfolio.min_universe 不能超过 %d", MaxCount)
	}
	if p.MaxMissing.IsNegative() || p.MaxMissing.Cmp(quant.One()) > 0 {
		return errors.New("portfolio.max_missing 必须在 0 到 1 之间")
	}
	return validateLimits(p)
}

// sources 是已声明的附加来源名：表达式可以用 来源名.列名 读它们的列。
func validateRule(rule *Rule, sources map[string]struct{}) error {
	rule.ID = strings.TrimSpace(rule.ID)
	if rule.ID == "" {
		return errors.New("每条规则都需要 id")
	}
	if !ruleIDPattern.MatchString(rule.ID) {
		return fmt.Errorf("规则 id %q 必须是小写字母开头的 snake_case", rule.ID)
	}
	prefix := "规则 " + rule.ID
	if rule.Side == "" {
		rule.Side = SideLong
	}
	if rule.Side != SideLong && rule.Side != SideShort {
		return fmt.Errorf("%s 的 side 必须是 long 或 short", prefix)
	}
	if err := validateWeight(prefix, &rule.Weight); err != nil {
		return err
	}
	if rule.Scale != nil {
		if _, err := analyzeIn(rule.Scale.Expr, StageScale, sources); err != nil {
			return fmt.Errorf("%s 的 %s 表达式无效：%w", prefix, StageScale, err)
		}
	}
	if rule.Type == "" {
		rule.Type = RuleTypeRank
	}
	switch rule.Type {
	case RuleTypeRank:
		return validateRankRule(prefix, rule, sources)
	case RuleTypePair:
		if err := validatePairRule(prefix, rule); err != nil {
			return err
		}
		return validateRankRule(prefix, rule, sources)
	default:
		return fmt.Errorf("%s 的 type %q 不受支持，只能是 rank 或 pair", prefix, rule.Type)
	}
}

func validateWeight(prefix string, weight *Weight) error {
	if weight.Method == "" {
		weight.Method = WeightMethodEqual
	}
	if weight.Method != WeightMethodEqual && weight.Method != WeightMethodRank && weight.Method != WeightMethodColumn && weight.Method != WeightMethodSignal {
		return fmt.Errorf("%s 的 weight.method 必须是 equal、rank、column 或 signal", prefix)
	}
	if weight.Method == WeightMethodColumn {
		if strings.TrimSpace(weight.Column) == "" {
			return fmt.Errorf("%s 的 weight.method 为 column 时必须设置 weight.column", prefix)
		}
		if err := checkDirectColumn(weight.Column, prefix+" 的 weight.column"); err != nil {
			return err
		}
	} else if weight.Column != "" {
		return fmt.Errorf("%s 的 weight.column 只能在 weight.method 为 column 时使用", prefix)
	}
	if weight.Total.IsZero() || weight.Total.IsNegative() {
		return fmt.Errorf("%s 需要大于 0 的 weight.total", prefix)
	}
	if weight.HasCap {
		if weight.Cap.IsZero() || weight.Cap.IsNegative() {
			return fmt.Errorf("%s 的 weight.cap 必须大于 0", prefix)
		}
		if weight.Cap.Cmp(weight.Total) > 0 {
			return fmt.Errorf("%s 的 weight.cap 不能超过 weight.total", prefix)
		}
	}
	return nil
}

func validateRankRule(prefix string, rule *Rule, sources map[string]struct{}) error {
	if rule.Score == "" {
		return fmt.Errorf("%s 缺少 score", prefix)
	}
	if !rule.HasSelect {
		return fmt.Errorf("%s 缺少 select", prefix)
	}
	if err := validateSelectCount(prefix, &rule.Select); err != nil {
		return err
	}
	if rule.Hold != nil {
		if err := validateHold(prefix, rule); err != nil {
			return err
		}
	}
	sel := rule.Select
	if rule.Weight.Method == WeightMethodSignal && sel.Then != nil {
		return fmt.Errorf("%s 的 weight.method: signal 不能与 select.then 同时使用（存在两段分数）", prefix)
	}
	if sel.Group != nil {
		if source, _ := SplitSourceColumn(sel.Group.By); source != "" {
			if _, declared := sources[source]; !declared {
				return fmt.Errorf("%s 的 select.group.by 写了 %s，但 %s 不是已在 sources 声明的来源", prefix, sel.Group.By, source)
			}
		}
	}
	if !rule.IsPair() && rule.Weight.Method == WeightMethodColumn {
		if source, _ := SplitSourceColumn(rule.Weight.Column); source != "" {
			if _, declared := sources[source]; !declared {
				return fmt.Errorf("%s 的 weight.column 写了 %s，但 %s 不是已在 sources 声明的来源", prefix, rule.Weight.Column, source)
			}
		}
	}
	if rule.Holding != nil {
		if sel.Buffer > 0 {
			return fmt.Errorf("%s 不能同时使用 holding 和 select.buffer", prefix)
		}
		if err := validateHolding(prefix, rule.Holding); err != nil {
			return err
		}
	}
	// 单次配权能覆盖的标的数：就是选中数量（写了 then 时是二次排序取的个数）。holding 规则的每个批次各自按 cap/total 配权（见 engine 的
	// baseShares + applyCapRat），批次之间互不补足，所以这里不能乘批次数放宽。写比例时个数要到运行时才知道，保存时不做这项检查，
	// 运行时分不完的预算按 cap 语义留现金。
	slots, fixed := sel.FixedCount()
	if sel.Then != nil {
		if thenCount, thenFixed := sel.Then.FixedCount(); !thenFixed {
			fixed = false
		} else {
			if !fixed || thenCount < slots {
				slots = thenCount
			}
			fixed = true
		}
	}
	if fixed && rule.Weight.HasCap && rule.Weight.Cap.Mul(quant.Must(fmt.Sprint(slots))).Cmp(rule.Weight.Total) < 0 {
		return fmt.Errorf("%s 的 weight.cap 乘以最多可持有的标的数小于 weight.total，预算永远分不完", prefix)
	}
	return analyzeStages(prefix, rule.stageSources(), sources)
}

// analyzeStages 按固定阶段顺序做语法检查，保证同一份 DSL 总是报告同一个错误。
func analyzeStages(prefix string, stages []stageSource, sources map[string]struct{}) error {
	for _, item := range stages {
		if item.source == "" {
			continue
		}
		if _, err := analyzeIn(item.source, item.stage, sources); err != nil {
			return fmt.Errorf("%s 的 %s 表达式无效：%w", prefix, item.stage, err)
		}
	}
	return nil
}
