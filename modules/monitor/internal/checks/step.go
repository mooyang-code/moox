package checks

import (
	"regexp"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
)

// Step 是告警推进的纯函数：输入上一轮的检查行（新检查为零值）、本轮事实、规则与当前时间，
// 返回新的检查行和要写的事件类型（triggered、reminder、resolved，可能为空）。
//   - 失败：失败计数加 1、成功计数清零、记下失败原因与时间；未告警且失败计数达到阈值即触发；
//     已告警且上次推送没送达（NotifiedAt 为空）、距今不少于提醒间隔（见 reminderInterval），或级别从警告升为严重，即提醒。
//   - 通过（ok、degraded）：成功计数加 1、失败计数清零；告警中且成功计数达到阈值即恢复。
func Step(prev domain.Check, fact Fact, rule Rule, now time.Time) (domain.Check, []string) {
	next := prev
	next.SpaceID, next.CheckID, next.Name = fact.SpaceID, fact.CheckID, fact.Name
	next.Severity = fact.Severity
	if next.Severity == "" {
		next.Severity = Severity(fact.CheckID)
	}
	nowMs := domain.ToUnixMilli(now)
	next.Status, next.Reason, next.RawError, next.CheckedAt = fact.Status, fact.Reason, fact.RawError, nowMs
	if next.AlertStatus == "" {
		next.AlertStatus = domain.AlertStatusOK
	}
	if next.CreatedAt == 0 {
		next.CreatedAt = nowMs
	}
	next.UpdatedAt = nowMs
	var events []string
	if !fact.Passed() {
		next.FailureCount++
		next.SuccessCount = 0
		failedAt := nowMs
		next.FailureReason, next.FailureRawError, next.FailedAt = fact.Reason, fact.RawError, &failedAt
		switch {
		case !next.Firing() && next.FailureCount >= rule.Failures:
			triggered := nowMs
			next.AlertStatus, next.TriggeredAt, next.NotifiedAt = domain.AlertStatusFiring, &triggered, &triggered
			events = append(events, domain.AlertEventTriggered)
		case next.Firing() && reminderDue(prev, next, nowMs):
			notified := nowMs
			next.NotifiedAt = &notified
			events = append(events, domain.AlertEventReminder)
		}
		return next, events
	}
	next.SuccessCount++
	next.FailureCount = 0
	if next.Firing() && next.SuccessCount >= rule.Successes {
		next.AlertStatus = domain.AlertStatusOK
		events = append(events, domain.AlertEventResolved)
	}
	return next, events
}

// reminderDue 报告告警中的检查这一轮要不要提醒。
func reminderDue(prev, next domain.Check, nowMs int64) bool {
	if next.NotifiedAt == nil {
		return true
	}
	if prev.Severity == domain.SeverityWarning && next.Severity == domain.SeverityCritical {
		return true
	}
	silent := time.Duration(nowMs-*next.NotifiedAt) * time.Millisecond
	if attentionObjectsChanged(prev, next) && silent >= changedReminder {
		return true
	}
	elapsed := time.Duration(0)
	if next.TriggeredAt != nil {
		elapsed = time.Duration(*next.NotifiedAt-*next.TriggeredAt) * time.Millisecond
	}
	return silent >= reminderInterval(next.Severity, elapsed)
}

// changedReminder 是关注项的对象有变化时，离上次推送至少隔多久才提醒。
const changedReminder = 5 * time.Minute

// attentionNumbers 匹配关注项详情里的数字：时刻、次数、耗时、IP 与端口每轮都可能变，不代表出了新情况。
var attentionNumbers = regexp.MustCompile(`[0-9.]+`)

// attentionObjectsChanged 报告关注项列出的对象和上一轮比有没有变化：一种关注项只有一条检查，后来出问题的对象只能靠提醒告诉人，
// 不能等到下一次例行提醒（警告要一天）。只有数字不同的不算（见文档“已知差别”）。
func attentionObjectsChanged(prev, next domain.Check) bool {
	if !strings.HasPrefix(next.CheckID, "attention:") || prev.FailureReason == "" {
		return false
	}
	strip := func(reason string) string { return attentionNumbers.ReplaceAllString(reason, "") }
	return strip(prev.FailureReason) != strip(next.FailureReason)
}
