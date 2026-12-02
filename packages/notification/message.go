package notification

import (
	"errors"
	"fmt"
	"unicode/utf8"
)

const (
	maxBodyCharacters       = 4096
	maxLabels               = 16
	maxLabelKeyCharacters   = 64
	maxLabelValueCharacters = 256
)

type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

type Message struct {
	Key      string
	Severity Severity
	Title    string
	Body     string
	Labels   map[string]string
	// HideSeverity 为真时标题前不加“[提示]”这类级别前缀：用于资产日报等不是告警的消息。
	HideSeverity bool
	// Resolved 为真表示这是告警恢复通知：支持颜色的渠道用绿色显示，否则严重用红色、警告用黄色。
	// 正文首行以“状态：”开头时，状态词也按同样的颜色显示；正文本身始终是纯文本。
	Resolved bool
}

func (m Message) validate() error {
	switch m.Severity {
	case SeverityInfo, SeverityWarning, SeverityCritical:
	default:
		return errors.New("notification: invalid message severity")
	}
	if utf8.RuneCountInString(m.Body) > maxBodyCharacters {
		return fmt.Errorf("notification: message body exceeds %d character limit", maxBodyCharacters)
	}
	if len(m.Labels) > maxLabels {
		return fmt.Errorf("notification: labels exceed %d item limit", maxLabels)
	}
	for key, value := range m.Labels {
		if utf8.RuneCountInString(key) > maxLabelKeyCharacters {
			return fmt.Errorf("notification: label key exceeds %d character limit", maxLabelKeyCharacters)
		}
		if utf8.RuneCountInString(value) > maxLabelValueCharacters {
			return fmt.Errorf("notification: label value exceeds %d character limit", maxLabelValueCharacters)
		}
	}
	return nil
}
