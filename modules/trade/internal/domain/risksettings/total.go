package risksettings

import (
	"fmt"
	"slices"
)

// 全部组合风控：同一空间、同一环境、同一结算币的组合分别分桶合计，只看当日亏损，当日起点和单个组合一样。
// 设置按 (space_id, environment, settlement_asset) 分别存，没有默认与覆盖两级，没写的规则就是关闭。金额按该分桶的结算币计价。

// TotalRules 返回全部组合支持的规则。
func TotalRules() []Rule { return []Rule{RuleDailyLossRatio, RuleDailyLossAmount} }

// ParseTotal 严格解析库里的全部组合规则设置。
func ParseTotal(raw string) (Settings, error) {
	settings, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	return settings, checkTotalRules(settings)
}

// CanonicalTotal 校验全部组合的规则设置并返回写库用的规范 JSON。
func CanonicalTotal(document Document) (Settings, string, error) {
	settings, encoded, err := Canonical(document)
	if err != nil {
		return nil, "", err
	}
	if err := checkTotalRules(settings); err != nil {
		return nil, "", err
	}
	return settings, encoded, nil
}

func checkTotalRules(settings Settings) error {
	for rule := range settings {
		if !slices.Contains(TotalRules(), rule) {
			return fmt.Errorf("全部组合只支持当日亏损比例和当日亏损金额，不支持%s", rule.Label())
		}
	}
	return nil
}

// TotalEffective 按 TotalRules 的顺序返回生效设置，没写的规则关闭。
func TotalEffective(settings Settings) []Effective {
	effective := make([]Effective, 0, len(TotalRules()))
	for _, rule := range TotalRules() {
		effective = append(effective, Effective{Rule: rule, Setting: settings[rule]})
	}
	return effective
}
