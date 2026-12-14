package notification

import "strings"

// tone 是消息的着色：已恢复为绿，严重为红，警告为黄；其余消息（提示、日报）不着色。
// 各渠道把它换成自己支持的颜色写法，不支持颜色的渠道（通用 Webhook）忽略它。
type tone int

const (
	toneNone tone = iota
	toneResolved
	toneCritical
	toneWarning
)

func messageTone(message Message) tone {
	if message.Resolved {
		return toneResolved
	}
	switch message.Severity {
	case SeverityCritical:
		return toneCritical
	case SeverityWarning:
		return toneWarning
	default:
		return toneNone
	}
}

// colorCriticalHex 是企业微信、钉钉里严重告警的红色。
const colorCriticalHex = "#F5222D"

// statusPrefix 是正文首行状态的写法，例如“状态：已恢复（持续了 5 分钟）”。
const statusPrefix = "状态："

// colorStatus 给正文首行“状态：”后面的状态词（到“（”或行尾为止）套上 wrap；正文不以“状态：”开头时原样返回。
func colorStatus(body string, wrap func(string) string) string {
	if !strings.HasPrefix(body, statusPrefix) {
		return body
	}
	rest := body[len(statusPrefix):]
	end := strings.IndexAny(rest, "（\n")
	if end < 0 {
		end = len(rest)
	}
	if end == 0 {
		return body
	}
	return statusPrefix + wrap(rest[:end]) + rest[end:]
}
