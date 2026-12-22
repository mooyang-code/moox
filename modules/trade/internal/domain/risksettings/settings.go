// Package risksettings 定义风控规则、触发动作与设置文档：解析、严格校验、空间默认与组合覆盖的合并。
//
// 设置按“空间默认 + 组合按规则整条覆盖”两级存放：文档的键是规则名，没有的键在空间默认里表示关闭，
// 在组合覆盖里表示跟随空间默认。读写用同一套严格校验：读不出来时调用方要上报，不能悄悄当成没开启。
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
)

// Rules 返回全部规则，页面、接口和每轮判断都按这个顺序。
func Rules() []Rule { return []Rule{RuleDailyLossRatio, RuleDailyLossAmount, RuleDrawdown} }

// Valid 报告是不是已知的规则名。
func (r Rule) Valid() bool { return slices.Contains(Rules(), r) }

// Ratio 报告上限是不是比例（0 到 1）。
func (r Rule) Ratio() bool { return r == RuleDailyLossRatio || r == RuleDrawdown }

// Label 是给告警与错误提示用的中文名。
func (r Rule) Label() string {
	switch r {
	case RuleDailyLossRatio:
		return "当日亏损比例"
	case RuleDailyLossAmount:
		return "当日亏损金额"
	case RuleDrawdown:
		return "最大回撤"
	default:
		return string(r)
	}
}

// Action 是触发后的动作，每条规则各自设置。
type Action string

const (
	// ActionAlert 只记录并告警，不影响交易。
	ActionAlert Action = "ALERT"
	// ActionPause 限制开仓，策略组合同时暂停自动执行。
	ActionPause Action = "PAUSE"
	// ActionPauseFlatten 限制开仓并清空全部持仓。
	ActionPauseFlatten Action = "PAUSE_FLATTEN"
)

// Valid 报告是不是已知的动作。
func (a Action) Valid() bool { return a == ActionAlert || a == ActionPause || a == ActionPauseFlatten }

// Restricts 报告动作是否限制开仓。
func (a Action) Restricts() bool { return a == ActionPause || a == ActionPauseFlatten }

// Setting 是一条规则的生效设置；未启用且没填时 Limit 为 0、Action 为空。
type Setting struct {
	Enabled bool
	Limit   shared.Decimal
	Action  Action
}

// RuleDocument 是一条规则设置的 JSON 形态，上限用字符串小数。
type RuleDocument struct {
	Enabled bool   `json:"enabled"`
	Limit   string `json:"limit,omitempty"`
	Action  Action `json:"action,omitempty"`
}

// Document 是设置文档的 JSON 形态。
type Document map[Rule]RuleDocument

// Settings 是解析后的设置文档：只含文档里写了的规则。
type Settings map[Rule]Setting

// rawRule 用于严格解析单条规则：enabled 必须写明。
type rawRule struct {
	Enabled *bool  `json:"enabled"`
	Limit   string `json:"limit"`
	Action  Action `json:"action"`
}

// Parse 严格解析库里的设置文档：未知的键、缺 enabled、启用却缺上限或动作、上限越界都返回错误。空串当作空对象。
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
		document[rule] = RuleDocument{Enabled: *item.Enabled, Limit: item.Limit, Action: item.Action}
	}
	return document.settings()
}

// Canonical 校验文档并返回写库用的规范 JSON（键按字母序，上限写成规范小数）。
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

// Document 返回设置的 JSON 形态，没填的上限留空。
func (s Settings) Document() Document {
	document := make(Document, len(s))
	for rule, setting := range s {
		item := RuleDocument{Enabled: setting.Enabled, Action: setting.Action}
		if setting.Limit.Cmp(shared.Zero()) > 0 {
			item.Limit = setting.Limit.String()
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
		if item.Enabled {
			if limit == "" {
				return nil, fmt.Errorf("%s已开启，必须填写上限", rule.Label())
			}
			if item.Action == "" {
				return nil, fmt.Errorf("%s已开启，必须选择触发后的动作", rule.Label())
			}
		}
		settings[rule] = setting
	}
	return settings, nil
}

// parseLimit 校验上限：比例在 0 到 1 之间（两端都不含），金额大于 0。
func parseLimit(rule Rule, raw string) (shared.Decimal, error) {
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero(), fmt.Errorf("%s的上限不是合法数字：%q", rule.Label(), raw)
	}
	if value.Cmp(shared.Zero()) <= 0 {
		return shared.Zero(), fmt.Errorf("%s的上限必须大于 0", rule.Label())
	}
	if rule.Ratio() && value.Cmp(shared.MustDecimal("1")) >= 0 {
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

// Merge 按规则整条覆盖合并：组合覆盖里写了的规则取覆盖，否则取空间默认，两边都没有表示关闭。返回值按 Rules() 的顺序。
func Merge(defaults, overrides Settings) []Effective {
	merged := make([]Effective, 0, len(Rules()))
	for _, rule := range Rules() {
		if setting, ok := overrides[rule]; ok {
			merged = append(merged, Effective{Rule: rule, Setting: setting, Overridden: true})
			continue
		}
		merged = append(merged, Effective{Rule: rule, Setting: defaults[rule]})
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
