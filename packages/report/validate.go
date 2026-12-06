package report

import (
	"fmt"
	"strings"
)

// validateMetricLabel 校验指标标签值：非空、不超过 64 字节，只允许小写字母、数字、下划线与连字符。
func validateMetricLabel(name, value string) error {
	if value == "" || len(value) > 64 {
		return fmt.Errorf("invalid %s %q", name, value)
	}
	for _, r := range value {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return fmt.Errorf("invalid %s %q", name, value)
		}
	}
	return nil
}

// validateModuleName 校验模块名：指标名里会直接拼上它，所以不允许连字符。
func validateModuleName(module string) error {
	if err := validateMetricLabel("module", module); err != nil {
		return err
	}
	if strings.Contains(module, "-") {
		return fmt.Errorf("invalid module %q", module)
	}
	return nil
}

func stringSet(values ...string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}
