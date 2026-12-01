package checks

import (
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/marketcalendar"
)

// calendarExpiryWarningDays 是交易日历到期前的告警提前天数：Collector 在距到期 14 天时即开始拒绝新建采集计划，
// 监控提前 60 天发出 warning 提醒更新内嵌日历，避免临期才发现。
const calendarExpiryWarningDays = 60

// CalendarExpiryCheckID 返回市场内嵌交易日历到期检查的标识。
func CalendarExpiryCheckID(marketID string) string {
	return CalendarExpiryPrefix + strings.TrimSpace(marketID)
}

// CalendarExpiryFacts 零配置检查 barclock 中所有交易时段市场的内嵌日历覆盖截止日：
// 已过期报 critical（calendar_expired），距到期 ≤ 60 天报 warning（calendar_expiring），其余正常。
func CalendarExpiryFacts(now time.Time) []Fact {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	markets := barclock.Markets()
	facts := make([]Fact, 0, len(markets))
	for _, market := range markets {
		if market.Alignment != barclock.AlignmentSession {
			continue
		}
		name := market.Name
		if name == "" {
			name = market.ID
		}
		fact := Fact{
			SpaceID:  events.SystemSpaceID,
			CheckID:  CalendarExpiryCheckID(market.ID),
			Name:     "交易日历 · " + name,
			Severity: domain.SeverityWarning,
			Status:   domain.CheckStatusOK,
		}
		calendar, err := marketcalendar.Load(market.CalendarID)
		if err != nil {
			fact.Severity, fact.Status, fact.Reason, fact.RawError = domain.SeverityCritical, domain.CheckStatusDown, "calendar_unavailable", err.Error()
			facts = append(facts, fact)
			continue
		}
		location, err := time.LoadLocation(market.Timezone)
		if err != nil {
			fact.Severity, fact.Status, fact.Reason, fact.RawError = domain.SeverityCritical, domain.CheckStatusDown, "calendar_unavailable", err.Error()
			facts = append(facts, fact)
			continue
		}
		local := now.In(location)
		today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
		last := calendar.LastDate()
		end := time.Date(last.Year(), last.Month(), last.Day(), 0, 0, 0, 0, time.UTC)
		remainingDays := int(end.Sub(today) / (24 * time.Hour))
		switch {
		case remainingDays < 0:
			fact.Severity, fact.Status, fact.Reason = domain.SeverityCritical, domain.CheckStatusDown, "calendar_expired"
		case remainingDays <= calendarExpiryWarningDays:
			fact.Severity, fact.Status, fact.Reason = domain.SeverityWarning, domain.CheckStatusDown, "calendar_expiring"
		default:
			fact.Reason = fmt.Sprintf("交易日历有效（覆盖至 %s）", last)
		}
		facts = append(facts, fact)
	}
	return facts
}
