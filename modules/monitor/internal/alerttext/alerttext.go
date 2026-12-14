// Package alerttext renders the facts alerts carry in plain Chinese, so the
// person reading a notification knows at once what broke and where.
package alerttext

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/servicecatalog"
)

// Zone renders alert times in Beijing time, which operators read.
var Zone = time.FixedZone("CST", 8*60*60)

// Time renders a time for alert text, such as "10-07 20:15".
func Time(at time.Time) string {
	if at.IsZero() {
		return "未知"
	}
	return at.In(Zone).Format("01-02 15:04")
}

// Duration renders a duration for alert text, such as "1 小时 5 分钟".
func Duration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	}
	minutes := int(d.Minutes())
	hours, minutes := minutes/60, minutes%60
	switch {
	case hours == 0:
		return fmt.Sprintf("%d 分钟", minutes)
	case hours >= 48:
		return fmt.Sprintf("%d 天 %d 小时", hours/24, hours%24)
	case minutes == 0:
		return fmt.Sprintf("%d 小时", hours)
	default:
		return fmt.Sprintf("%d 小时 %d 分钟", hours, minutes)
	}
}

var embeddedCatalog = sync.OnceValues(servicecatalog.LoadEmbedded)

// Service reads the single component-name registry. Unknown IDs stay explicit.
func Service(id string) string {
	catalog, err := embeddedCatalog()
	if err == nil {
		if component, ok := catalog.Component(id); ok {
			return component.Name
		}
	}
	return id
}

// Node renders a node for alert text, such as "storage 节点".
func Node(node string) string {
	node = strings.TrimSpace(node)
	if node == "" {
		return "未知节点"
	}
	return node + " 节点"
}

// Frequency renders a frequency for alert text, such as "1小时" or "1h（偏移 15m）"；偏移按规范写法显示（4h@2h → "4h（偏移 2h）"）。
func Frequency(freq string) string {
	trimmed := strings.TrimSpace(freq)
	bar, err := frequency.ParseBar(trimmed)
	if err != nil {
		return trimmed
	}
	if bar.Offset > 0 {
		_, offset, _ := strings.Cut(bar.String(), "@")
		return fmt.Sprintf("%s（偏移 %s）", bar.Base, offset)
	}
	if bar.Base == frequency.Month1 {
		return "1个月"
	}
	base := string(bar.Base)
	if len(base) < 2 {
		return base
	}
	amount, unit := base[:len(base)-1], base[len(base)-1:]
	switch unit {
	case "s":
		return amount + "秒"
	case "m":
		return amount + "分钟"
	case "h":
		return amount + "小时"
	case "d":
		return amount + "天"
	case "w":
		return amount + "周"
	default:
		return base
	}
}

// Subjects renders up to five subject names, noting how many there are in
// total, such as "A、B、C 等 12 个".
func Subjects(names []string, total int) string {
	const shown = 5
	if len(names) == 0 {
		return ""
	}
	list := names
	if len(list) > shown {
		list = list[:shown]
	}
	text := strings.Join(list, "、")
	if total > len(list) {
		text += fmt.Sprintf(" 等 %d 个", total)
	}
	return text
}

// reasons translates the machine reason codes some checks report; checks
// that already report sentences pass through unchanged.
var reasons = map[string]string{
	"subject_catalog_unavailable": "无法读取采集对象清单",
	"calendar_unavailable":        "无法加载内嵌的交易日历",
	"calendar_expired":            "内嵌的交易日历已过期，请更新 packages/marketcalendar 后重新发布",
	"calendar_expiring":           "内嵌的交易日历即将过期，请尽快更新 packages/marketcalendar 并重新发布",
}

// Reason returns the plain Chinese text for a machine reason code, or the
// reason itself when it is not a known code.
func Reason(reason string) string {
	if text := reasons[strings.TrimSpace(reason)]; text != "" {
		return text
	}
	return reason
}
