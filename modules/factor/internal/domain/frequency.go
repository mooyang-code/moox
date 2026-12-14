package domain

import (
	"fmt"
	"time"

	frequencypkg "github.com/mooyang-code/moox/packages/frequency"
)

// ParseFrequency 返回因子支持的规范频率（含日内 K 线偏移，如 1h@15m、4h@2h）：
// 基础周期在 1m～1d 内（含合成出来的 45m、2h 等整除一天的周期）。
// 别名（如 60m、1H、1h@0m、4h@120m）不接受，因子只认规范写法。
func ParseFrequency(value string) (frequencypkg.Bar, error) {
	if !frequencypkg.IsCanonicalBar(value) {
		return frequencypkg.Bar{}, fmt.Errorf("unsupported factor frequency %q", value)
	}
	bar, err := frequencypkg.ParseBar(value)
	if err != nil {
		return frequencypkg.Bar{}, fmt.Errorf("unsupported factor frequency %q", value)
	}
	duration := bar.Base.Duration()
	if duration < time.Minute || duration > 24*time.Hour {
		return frequencypkg.Bar{}, fmt.Errorf("unsupported factor frequency %q", value)
	}
	return bar, nil
}
