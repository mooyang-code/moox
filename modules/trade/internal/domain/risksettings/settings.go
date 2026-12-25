// Package risksettings 定义风控规则、触发动作、下单前上限与设置文档：解析、严格校验、空间默认与组合覆盖的合并。
//
// 规则按“空间默认 + 组合按规则整条覆盖”两级存放：文档的键是规则名，组合覆盖里没有的键表示跟随空间默认，
// 空间默认里没有的键表示用内置默认（亏损规则关闭，保证金规则开启）。下单前上限按字段覆盖。
// 读写用同一套严格校验：读不出来时调用方要上报，不能悄悄当成没开启。
package risksettings

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

// Rule 是风控规则名，同时是设置文档的键和触发记录的 c_rule 取值。
type Rule string

const (
	// RuleDailyLossRatio 是当日亏损比例。
	RuleDailyLossRatio Rule = "daily_loss_ratio"
	// RuleDailyLossAmount 是当日亏损金额（组合结算币）。
	RuleDailyLossAmount Rule = "daily_loss_amount"
	// RuleDrawdown 是从最高点回撤的比例。
	RuleDrawdown Rule = "drawdown"
	// RuleMarginRatio 是币安普通账户的保证金率（总权益 ÷ 合约持仓名义），不高于阈值触发。
	RuleMarginRatio Rule = "margin_ratio"
	// RuleUnifiedMMR 是统一账户的 uniMMR（OKX 为 mgnRatio），低于阈值触发。
	RuleUnifiedMMR Rule = "unified_mmr"
)

// Rules 返回全部规则，页面、接口和每轮判断都按这个顺序。
func Rules() []Rule { return append(LossRules(), MarginRules()...) }

// LossRules 返回按权益判断亏损的规则。
func LossRules() []Rule { return []Rule{RuleDailyLossRatio, RuleDailyLossAmount, RuleDrawdown} }

// MarginRules 返回按账户保证金率判断的规则。
func MarginRules() []Rule { return []Rule{RuleMarginRatio, RuleUnifiedMMR} }

// Valid 报告是不是已知的规则名。
func (r Rule) Valid() bool { return slices.Contains(Rules(), r) }

// Margin 报告是不是保证金规则：按账户快照判断，数值跌到阈值触发；其余规则按权益判断，数值达到上限触发。
func (r Rule) Margin() bool { return slices.Contains(MarginRules(), r) }

// Unified 报告是不是统一账户的保证金规则。
func (r Rule) Unified() bool { return r == RuleUnifiedMMR }

// Percent 报告上限是不是 0 到 1 之间的比例。
func (r Rule) Percent() bool { return r == RuleDailyLossRatio || r == RuleDrawdown }

// Label 是给告警与错误提示用的中文名。
func (r Rule) Label() string {
	switch r {
	case RuleDailyLossRatio:
		return "当日亏损比例"
	case RuleDailyLossAmount:
		return "当日亏损金额"
	case RuleDrawdown:
		return "最大回撤"
	case RuleMarginRatio:
		return "保证金率"
	case RuleUnifiedMMR:
		return "统一账户维持保证金率"
	default:
		return string(r)
	}
}

// Breach 是触发时的说法，接在规则名后面。
func (r Rule) Breach() string {
	if r.Margin() {
		return "低于阈值"
	}
	return "达到上限"
}

// Action 是触发后的动作，每条规则各自设置。
type Action string

const (
	// ActionAlert 只记录并告警，不影响交易。
	ActionAlert Action = "ALERT"
	// ActionPause 限制开仓，策略组合同时暂停自动执行。
	ActionPause Action = "PAUSE"
	// ActionPauseReduce 限制开仓并按比例减仓，只有保证金规则可选。
	ActionPauseReduce Action = "PAUSE_REDUCE"
	// ActionPauseFlatten 限制开仓并清空全部持仓。
	ActionPauseFlatten Action = "PAUSE_FLATTEN"
)

// Valid 报告是不是已知的动作。
func (a Action) Valid() bool { return a.Severity() > 0 }

// Restricts 报告动作是否限制开仓。
func (a Action) Restricts() bool { return a.Severity() > ActionAlert.Severity() }

// Severity 从轻到重排序，同时触发多条规则时执行最重的动作；未知动作为 0。
func (a Action) Severity() int {
	switch a {
	case ActionAlert:
		return 1
	case ActionPause:
		return 2
	case ActionPauseReduce:
		return 3
	case ActionPauseFlatten:
		return 4
	default:
		return 0
	}
}

// Setting 是一条规则的生效设置；未启用且没填时 Limit 为 0、Action 为空。ReduceRatio 只用于 PAUSE_REDUCE。
type Setting struct {
	Enabled     bool
	Limit       shared.Decimal
	Action      Action
	ReduceRatio shared.Decimal
}

// 内置默认：保证金规则默认开启并减仓 10%。
const (
	DefaultMarginRatioThreshold = "0.5"
	DefaultUnifiedMMRThreshold  = "1.5"
	DefaultReduceRatio          = "0.1"
)

// Builtin 返回任何设置都没写这条规则时的值。
func Builtin(rule Rule) Setting {
	switch rule {
	case RuleMarginRatio:
		return marginDefault(DefaultMarginRatioThreshold)
	case RuleUnifiedMMR:
		return marginDefault(DefaultUnifiedMMRThreshold)
	default:
		return Setting{}
	}
}

func marginDefault(threshold string) Setting {
	return Setting{Enabled: true, Limit: shared.MustDecimal(threshold), Action: ActionPauseReduce, ReduceRatio: shared.MustDecimal(DefaultReduceRatio)}
}

// RuleDocument 是一条规则设置的 JSON 形态，数值用字符串小数。
type RuleDocument struct {
	Enabled     bool   `json:"enabled"`
	Limit       string `json:"limit,omitempty"`
	Action      Action `json:"action,omitempty"`
	ReduceRatio string `json:"reduce_ratio,omitempty"`
}

// Document 是设置文档的 JSON 形态。
type Document map[Rule]RuleDocument

// Settings 是解析后的设置文档：只含文档里写了的规则。
type Settings map[Rule]Setting

// rawRule 用于严格解析单条规则：enabled 必须写明。
type rawRule struct {
	Enabled     *bool  `json:"enabled"`
	Limit       string `json:"limit"`
	Action      Action `json:"action"`
	ReduceRatio string `json:"reduce_ratio"`
}

// Parse 严格解析库里的规则设置：未知的键、缺 enabled、启用却缺上限或动作、数值越界都返回错误。空串当作空对象。
func Parse(raw string) (Settings, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return Settings{}, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("风控设置不是合法的 JSON 对象")
	}
	document := make(Document, len(fields))
	for key, value := range fields {
		rule := Rule(key)
		if !rule.Valid() {
			return nil, fmt.Errorf("风控设置里有未知的规则 %q", key)
		}
		if strings.TrimSpace(string(value)) == "null" {
			return nil, fmt.Errorf("%s的设置不能是 null", rule.Label())
		}
		var item rawRule
		if err := shared.DecodeStrictObject(string(value), &item); err != nil {
			return nil, fmt.Errorf("%s的设置不合法：%w", rule.Label(), err)
		}
		if item.Enabled == nil {
			return nil, fmt.Errorf("%s的设置缺少 enabled", rule.Label())
		}
		document[rule] = RuleDocument{Enabled: *item.Enabled, Limit: item.Limit, Action: item.Action, ReduceRatio: item.ReduceRatio}
	}
	return document.settings()
}

// Canonical 校验文档并返回写库用的规范 JSON（键按字母序，数值写成规范小数）。
func Canonical(document Document) (Settings, string, error) {
	settings, err := document.settings()
	if err != nil {
		return nil, "", err
	}
	encoded, err := json.Marshal(settings.Document())
	if err != nil {
		return nil, "", err
	}
	return settings, string(encoded), nil
}

// Document 返回设置的 JSON 形态，没填的数值留空。
func (s Settings) Document() Document {
	document := make(Document, len(s))
	for rule, setting := range s {
		item := RuleDocument{Enabled: setting.Enabled, Action: setting.Action}
		if setting.Limit.Cmp(shared.Zero()) > 0 {
			item.Limit = setting.Limit.String()
		}
		if setting.ReduceRatio.Cmp(shared.Zero()) > 0 {
			item.ReduceRatio = setting.ReduceRatio.String()
		}
		document[rule] = item
	}
	return document
}

func (d Document) settings() (Settings, error) {
	settings := make(Settings, len(d))
	for rule, item := range d {
		if !rule.Valid() {
			return nil, fmt.Errorf("风控设置里有未知的规则 %q", rule)
		}
		setting := Setting{Enabled: item.Enabled, Action: item.Action}
		limit := strings.TrimSpace(item.Limit)
		if limit != "" {
			value, err := parseLimit(rule, limit)
			if err != nil {
				return nil, err
			}
			setting.Limit = value
		}
		if item.Action != "" && !item.Action.Valid() {
			return nil, fmt.Errorf("%s的动作 %q 不支持", rule.Label(), item.Action)
		}
		if item.Action == ActionPauseReduce && !rule.Margin() {
			return nil, fmt.Errorf("%s不支持暂停并减仓", rule.Label())
		}
		ratio := strings.TrimSpace(item.ReduceRatio)
		if ratio != "" && item.Action != ActionPauseReduce {
			return nil, fmt.Errorf("%s只有暂停并减仓时才能填减仓比例", rule.Label())
		}
		if item.Action == ActionPauseReduce {
			if ratio == "" {
				ratio = DefaultReduceRatio
			}
			value, err := shared.ParseDecimal(ratio)
			if err != nil || value.Cmp(shared.Zero()) <= 0 || value.Cmp(shared.MustDecimal("1")) >= 0 {
				return nil, fmt.Errorf("%s的减仓比例必须大于 0 且小于 1", rule.Label())
			}
			setting.ReduceRatio = value
		}
		if item.Enabled {
			if limit == "" {
				return nil, fmt.Errorf("%s已开启，必须填写%s", rule.Label(), limitName(rule))
			}
			if item.Action == "" {
				return nil, fmt.Errorf("%s已开启，必须选择触发后的动作", rule.Label())
			}
		}
		settings[rule] = setting
	}
	return settings, nil
}

func limitName(rule Rule) string {
	if rule.Margin() {
		return "阈值"
	}
	return "上限"
}

// parseLimit 校验上限或阈值：亏损比例在 0 到 1 之间（两端都不含），金额大于 0；保证金率 (0, 10]，uniMMR (1, 100]。
func parseLimit(rule Rule, raw string) (shared.Decimal, error) {
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero(), fmt.Errorf("%s的%s不是合法数字：%q", rule.Label(), limitName(rule), raw)
	}
	switch {
	case rule == RuleMarginRatio && (value.Cmp(shared.Zero()) <= 0 || value.Cmp(shared.MustDecimal("10")) > 0):
		return shared.Zero(), fmt.Errorf("%s的阈值必须大于 0 且不超过 10", rule.Label())
	case rule == RuleUnifiedMMR && (value.Cmp(shared.MustDecimal("1")) <= 0 || value.Cmp(shared.MustDecimal("100")) > 0):
		return shared.Zero(), fmt.Errorf("%s的阈值必须大于 1 且不超过 100", rule.Label())
	case value.Cmp(shared.Zero()) <= 0:
		return shared.Zero(), fmt.Errorf("%s的上限必须大于 0", rule.Label())
	case rule.Percent() && value.Cmp(shared.MustDecimal("1")) >= 0:
		return shared.Zero(), fmt.Errorf("%s的上限是比例，必须小于 1（例如 0.05 表示 5%%）", rule.Label())
	}
	return value, nil
}

// Effective 是一条规则合并后的生效设置；Overridden 表示取的是组合覆盖。
type Effective struct {
	Rule       Rule
	Setting    Setting
	Overridden bool
}

// Merge 按规则整条覆盖合并：组合覆盖里写了的规则取覆盖，否则取空间默认，两边都没有取内置默认。返回值按 Rules() 的顺序。
func Merge(defaults, overrides Settings) []Effective {
	merged := make([]Effective, 0, len(Rules()))
	for _, rule := range Rules() {
		if setting, ok := overrides[rule]; ok {
			merged = append(merged, Effective{Rule: rule, Setting: setting, Overridden: true})
			continue
		}
		setting, ok := defaults[rule]
		if !ok {
			setting = Builtin(rule)
		}
		merged = append(merged, Effective{Rule: rule, Setting: setting})
	}
	return merged
}

// Enabled 返回生效设置里开启的规则。
func Enabled(effective []Effective) []Effective {
	enabled := make([]Effective, 0, len(effective))
	for _, item := range effective {
		if item.Setting.Enabled {
			enabled = append(enabled, item)
		}
	}
	return enabled
}
