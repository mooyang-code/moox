package frame

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// SourceBinding 是附加列来源的纯周期与列元数据（不含线上因子任务与 View 绑定）。
type SourceBinding struct {
	// Bar 与 Calendar 是来源的周期与日历（日历与主帧相同）。
	Bar      string `json:"bar"`
	Calendar string `json:"calendar"`
	// Subject 非空时表示单参考标的固定广播模式：按该参考标的的 as-of 行向当期全部有行标的广播列值（供 P3a-2 等单参考标的来源无缝接入）。
	Subject string `json:"subject,omitempty"`
	// ViewColumns 是来源可用的列（排序，不带来源前缀）。
	ViewColumns []string `json:"view_columns,omitempty"`
}

// Period 返回主帧收盘于 barEnd 的这一根应读的来源 bar（收盘时刻不晚于 barEnd 的最新一根）。
func (s SourceBinding) Period(barEnd time.Time) (period.PeriodBoundaries, error) {
	return period.ClosedPeriod(s.Calendar, s.Bar, barEnd)
}

// Resolved 是纯内存帧装配与仿真所需的精简解析元数据（剥离因子任务、View、就绪契约等线上绑定信息）。
type Resolved struct {
	Pool         bool                     `json:"pool,omitempty"`
	Market       dsl.Market               `json:"market"`
	Bar          string                   `json:"bar"`
	Calendar     string                   `json:"calendar"`
	MinAgeBars   int                      `json:"min_age_bars,omitempty"`
	RuleAges     map[string]AgeRule       `json:"rule_ages,omitempty"`
	ViewColumns  []string                 `json:"view_columns,omitempty"`
	PairColumns  map[string][]string      `json:"pair_columns,omitempty"`
	Sources      map[string]SourceBinding `json:"sources,omitempty"`
	FactorParams map[string][]ParamDecl   `json:"factor_params,omitempty"`
}

// NewResolved 由已校验的策略与日历/周期/列元信息构造纯内存 Resolved，供离线回放与测试直接使用。
func NewResolved(strategy dsl.Strategy, calendar, bar string, viewColumns []string, pairColumns map[string][]string, sources map[string]SourceBinding) Resolved {
	if calendar == "" {
		calendar = period.DefaultCalendar
	}
	if bar == "" {
		bar = strategy.Bar
	}
	r := Resolved{
		Pool:        strategy.IsPool(),
		Market:      strategy.Market,
		Bar:         bar,
		Calendar:    calendar,
		MinAgeBars:  strategy.Universe.MinAgeBars,
		RuleAges:    RuleAges(strategy),
		ViewColumns: append([]string(nil), viewColumns...),
	}
	if len(pairColumns) > 0 {
		r.PairColumns = make(map[string][]string, len(pairColumns))
		for k, cols := range pairColumns {
			r.PairColumns[k] = append([]string(nil), cols...)
		}
	}
	if len(sources) > 0 {
		r.Sources = make(map[string]SourceBinding, len(sources))
		for name, src := range sources {
			if src.Calendar == "" {
				src.Calendar = calendar
			}
			src.ViewColumns = append([]string(nil), src.ViewColumns...)
			r.Sources[name] = src
		}
	}
	return r
}

// Markets 返回策略涉及的市场（现货在前、永续其次）。
func (r Resolved) Markets() []string {
	if r.Market.IsZero() {
		return nil
	}
	return r.Market.Markets()
}

// HasSources 报告是否配置了附加来源。
func (r Resolved) HasSources() bool { return len(r.Sources) > 0 }

// SourceNames 返回附加来源名（排序）。
func (r Resolved) SourceNames() []string { return sortedKeys(r.Sources) }

// ExpectedSources 返回主帧收盘于 barEnd 的这一根要等的附加来源名（排序）：
// 当来源的最新一根已收盘 bar（ClosedPeriod(来源日历, 来源周期, barEnd)）的收盘时刻落在
// (上一根主帧收盘, 本根主帧收盘] 内时，本根主帧要等它。
// 相位不同时（如 1h@15m 主帧 + 1d 来源），收盘在次日 00:15 的 23:15 主帧会等次日 00:00 收盘的 D 日日线。
func (r Resolved) ExpectedSources(barEnd time.Time) ([]string, error) {
	if len(r.Sources) == 0 {
		return nil, nil
	}
	mainBoundary, err := period.FromBarEnd(r.Calendar, r.Bar, barEnd)
	if err != nil {
		return nil, err
	}
	if !mainBoundary.BarEnd.Equal(barEnd) {
		return nil, fmt.Errorf("bar_end %s 不是主帧 %s 周期的收盘时刻", barEnd.UTC().Format(time.RFC3339), r.Bar)
	}
	var prevEnd time.Time
	if !mainBoundary.PreviousStart.IsZero() {
		prev, err := period.FromStorageStart(r.Calendar, r.Bar, mainBoundary.PreviousStart)
		if err != nil {
			return nil, err
		}
		prevEnd = prev.BarEnd
	}
	var expected []string
	for _, name := range r.SourceNames() {
		source := r.Sources[name]
		boundary, err := source.Period(mainBoundary.BarEnd)
		if err != nil {
			return nil, err
		}
		if sourceClosesInWindow(boundary.BarEnd, prevEnd, mainBoundary.BarEnd) {
			expected = append(expected, name)
		}
	}
	return expected, nil
}

// sourceClosesInWindow 报告来源收盘时刻 sourceEnd 是否落在 (prevMainEnd, mainEnd] 内。
// 当主帧没有上一根（交易日历首日第一根，prevMainEnd 为零值）时退回精确相等。
func sourceClosesInWindow(sourceEnd, prevMainEnd, mainEnd time.Time) bool {
	if sourceEnd.After(mainEnd) {
		return false
	}
	if prevMainEnd.IsZero() {
		return sourceEnd.Equal(mainEnd)
	}
	return sourceEnd.After(prevMainEnd)
}

// SourceTargetBarEnd 把来源收盘时刻 sourceEnd 映射到收盘时刻不早于 sourceEnd 的第一根主帧（bar_end）：
// 与 ExpectedSources 严格互逆，即 sourceEnd 恰好落在 (上一根主帧收盘, 返回的主帧收盘] 内。
func (r Resolved) SourceTargetBarEnd(sourceEnd time.Time) (time.Time, error) {
	latest, err := period.ClosedPeriod(r.Calendar, r.Bar, sourceEnd)
	if err != nil {
		return time.Time{}, err
	}
	if latest.BarEnd.Equal(sourceEnd) {
		return latest.BarEnd, nil
	}
	if latest.NextEnd.IsZero() {
		return time.Time{}, fmt.Errorf("来源收盘时刻 %s 之后没有可用的主帧周期", sourceEnd.UTC().Format(time.RFC3339))
	}
	return latest.NextEnd, nil
}

// CompileColumns 返回编译 DSL 用的全部列：主帧各市场共有的列，加上写作 来源名.列名 的来源列。
// 配对策略是两条腿所在市场各自的列，写作 long.列名、short.列名。
func (r Resolved) CompileColumns() []string {
	if r.PairColumns != nil {
		var columns []string
		for _, leg := range []string{dsl.LegLong, dsl.LegShort} {
			for _, column := range r.PairColumns[r.Market.LegMarket(leg)] {
				columns = append(columns, dsl.SourceColumn(leg, column))
			}
		}
		return columns
	}
	if !r.HasSources() {
		return r.ViewColumns
	}
	columns := append([]string(nil), r.ViewColumns...)
	for _, name := range r.SourceNames() {
		for _, column := range r.Sources[name].ViewColumns {
			columns = append(columns, dsl.SourceColumn(name, column))
		}
	}
	return columns
}

// CheckAgeMarkets 检查 age_markets: all 只用在绑定了现货、永续两个市场的实例上：只绑一个市场时它与 each 没有区别，
// 用户却以为在核对另一个市场，所以直接拒绝。
func (r Resolved) CheckAgeMarkets() error {
	if len(r.Market.Markets()) >= 2 {
		return nil
	}
	ids := make([]string, 0)
	for id, rule := range r.RuleAges {
		if rule.AllMarkets {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	return fmt.Errorf("规则 %s 写了 age_markets: all，但实例只绑定了 %s 一个市场：all 要在全部绑定市场上判断年龄，只有一个市场时与 each 相同；请去掉 age_markets: all，或把策略改成现货、永续两个市场（market.select 写 both，或 select 与 prefer 写成不同的市场）", strings.Join(ids, "、"), strings.Join(r.Market.Markets(), "、"))
}

// AgeLabel 说明 n 根的年龄判定来自哪些字段，供报错提示该改哪里：例如“年龄判定 24 根（universe.min_age_bars=24）”、
// “年龄判定 8760 根（规则 fresh 的 max_age_bars=8760）”。
func (r Resolved) AgeLabel(n int) string {
	var sources []string
	if r.MinAgeBars == n {
		sources = append(sources, fmt.Sprintf("universe.min_age_bars=%d", n))
	}
	ids := make([]string, 0, len(r.RuleAges))
	for id := range r.RuleAges {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		rule := r.RuleAges[id]
		if rule.MinBars == n && rule.MinBars != r.MinAgeBars {
			sources = append(sources, fmt.Sprintf("规则 %s 的 min_age_bars=%d", id, n))
		}
		if rule.MaxBars == n {
			sources = append(sources, fmt.Sprintf("规则 %s 的 max_age_bars=%d", id, n))
		}
	}
	if len(sources) == 0 {
		return fmt.Sprintf("年龄判定 %d 根", n)
	}
	return fmt.Sprintf("年龄判定 %d 根（%s）", n, strings.Join(sources, "、"))
}

// LongestAgeLabel 说明最长的年龄判定：根数是各规则 min_age_bars、max_age_bars 的最大值，括号里是它的来源字段。
func (r Resolved) LongestAgeLabel() string {
	longest := r.LongestAge()
	label := r.AgeLabel(longest)
	if len(r.RuleAges) == 0 {
		return label
	}
	return strings.Replace(label, "年龄判定", "年龄判定（min_age_bars、max_age_bars 的最大值）", 1)
}

// AgeRuleOf 返回规则的年龄要求。
func (r Resolved) AgeRuleOf(ruleID string) AgeRule {
	if r.RuleAges != nil {
		return r.RuleAges[ruleID]
	}
	return AgeRule{MinBars: r.MinAgeBars}
}

// AgeLevels 返回需要做年龄判定的根数 N（去重升序）：策略级 min_age_bars 与各规则的上下限。
func (r Resolved) AgeLevels() []int {
	set := map[int]struct{}{}
	if r.MinAgeBars > 0 {
		set[r.MinAgeBars] = struct{}{}
	}
	for _, rule := range r.RuleAges {
		for _, n := range []int{rule.MinBars, rule.MaxBars} {
			if n > 0 {
				set[n] = struct{}{}
			}
		}
	}
	levels := make([]int, 0, len(set))
	for n := range set {
		levels = append(levels, n)
	}
	sort.Ints(levels)
	return levels
}

// LongestAge 返回最长的年龄判定根数；没有年龄要求时为 0。历史覆盖、回看与探针窗口按它检查。
func (r Resolved) LongestAge() int {
	levels := r.AgeLevels()
	if len(levels) == 0 {
		return 0
	}
	return levels[len(levels)-1]
}
