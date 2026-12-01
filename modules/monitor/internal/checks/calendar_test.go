package checks

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/alerttext"
	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/marketcalendar"
	"github.com/stretchr/testify/require"
)

func TestCalendarExpiryFactsCoversSessionMarketsWith60DayLeadAndExpiry(t *testing.T) {
	sessionMarkets := make([]barclock.Market, 0, 3)
	for _, market := range barclock.Markets() {
		if market.Alignment == barclock.AlignmentSession {
			sessionMarkets = append(sessionMarkets, market)
		}
	}
	require.GreaterOrEqual(t, len(sessionMarkets), 3, "应覆盖 A 股、港股、美股三个交易时段市场")

	factsByMarket := func(now time.Time) map[string]Fact {
		facts := CalendarExpiryFacts(now)
		require.Len(t, facts, len(sessionMarkets))
		out := make(map[string]Fact, len(facts))
		for _, fact := range facts {
			require.Equal(t, events.SystemSpaceID, fact.SpaceID)
			require.Equal(t, DomainInspection, DomainOf(fact.CheckID))
			out[fact.CheckID] = fact
		}
		require.NotContains(t, out, CalendarExpiryCheckID("crypto"), "24 小时市场不产生日历到期检查")
		return out
	}

	for _, market := range sessionMarkets {
		t.Run(market.ID, func(t *testing.T) {
			calendar, err := marketcalendar.Load(market.CalendarID)
			require.NoError(t, err)
			loc, err := time.LoadLocation(market.Timezone)
			require.NoError(t, err)
			last := calendar.LastDate()
			checkID := CalendarExpiryCheckID(market.ID)

			// 距到期 61 天：正常
			day61 := time.Date(last.Year(), last.Month(), last.Day()-61, 10, 0, 0, 0, loc)
			okFact := factsByMarket(day61)[checkID]
			require.Equal(t, domain.CheckStatusOK, okFact.Status)
			require.Contains(t, okFact.Reason, last.String())
			require.Equal(t, "交易日历 · "+market.Name, okFact.Name)

			// 距到期恰好 60 天：warning（calendar_expiring）
			day60 := time.Date(last.Year(), last.Month(), last.Day()-60, 10, 0, 0, 0, loc)
			warnFact := factsByMarket(day60)[checkID]
			require.Equal(t, domain.CheckStatusDown, warnFact.Status)
			require.Equal(t, domain.SeverityWarning, warnFact.Severity)
			require.Equal(t, "calendar_expiring", warnFact.Reason)
			require.Contains(t, alerttext.Reason(warnFact.Reason), "即将过期")

			// 截止日当天（距到期 0 天）：仍为 warning（calendar_expiring）
			lastDay := time.Date(last.Year(), last.Month(), last.Day(), 15, 0, 0, 0, loc)
			lastDayFact := factsByMarket(lastDay)[checkID]
			require.Equal(t, domain.CheckStatusDown, lastDayFact.Status)
			require.Equal(t, domain.SeverityWarning, lastDayFact.Severity)
			require.Equal(t, "calendar_expiring", lastDayFact.Reason)

			// 截止日次日：已过期，critical（calendar_expired）
			expiredDay := time.Date(last.Year(), last.Month(), last.Day()+1, 0, 1, 0, 0, loc)
			expiredFact := factsByMarket(expiredDay)[checkID]
			require.Equal(t, domain.CheckStatusDown, expiredFact.Status)
			require.Equal(t, domain.SeverityCritical, expiredFact.Severity)
			require.Equal(t, "calendar_expired", expiredFact.Reason)
			require.Contains(t, alerttext.Reason(expiredFact.Reason), "已过期")
		})
	}
}
