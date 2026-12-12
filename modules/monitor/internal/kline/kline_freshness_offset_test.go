package kline

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestKlineFreshnessEvaluatorHandlesOffsetBars(t *testing.T) {
	rule := KlineFreshnessRule{
		Enabled: true, SpaceID: "crypto", DatasetID: "dataset_swap_1h_15m",
		Frequency: "1h@15m", MarketID: "crypto", Timezone: "UTC", Lateness: 20 * time.Second,
	}
	evaluate := func(r KlineFreshnessRule, sampleFreq string, latest, now time.Time) KlineFreshnessReport {
		query := newViewSummaryQuery(t, []viewSummaryTestSample{{
			SpaceID: "crypto", DatasetID: r.DatasetID, Freq: sampleFreq,
			Latest: latest, Subjects: 1, ObservedAt: now,
		}})
		reports, err := NewKlineFreshnessEvaluator(query, []KlineFreshnessRule{r}, 20).Evaluate(context.Background(), now)
		require.NoError(t, err)
		require.Len(t, reports, 1)
		return reports[0]
	}

	bar0715 := time.Date(2026, 10, 16, 7, 15, 0, 0, time.UTC)
	bar0815 := time.Date(2026, 10, 16, 8, 15, 0, 0, time.UTC)

	// 09:14:59：08:15~09:15 尚未收线，最新数据在 07:15 应判健康。
	beforeClose := evaluate(rule, "1h@15m", bar0715, time.Date(2026, 10, 16, 9, 14, 59, 0, time.UTC))
	require.True(t, beforeClose.Success, "reason=%s diag=%s", beforeClose.Reason, beforeClose.Diagnostic)
	require.Equal(t, "fresh", beforeClose.Reason)

	// 09:15:10：08:15~09:15 刚收线 10s，未超过 20s 允许迟到，仍健康。
	withinLateness := evaluate(rule, "1h@15m", bar0715, time.Date(2026, 10, 16, 9, 15, 10, 0, time.UTC))
	require.True(t, withinLateness.Success, "reason=%s diag=%s", withinLateness.Reason, withinLateness.Diagnostic)

	// 09:15:30：08:15~09:15 已收线 30s，超过 20s 允许迟到，判为整体过期。
	stale := evaluate(rule, "1h@15m", bar0715, time.Date(2026, 10, 16, 9, 15, 30, 0, time.UTC))
	require.False(t, stale.Success)
	require.True(t, stale.ViewStale)
	require.Equal(t, "business_data_stale", stale.Reason)
	require.Equal(t, 30*time.Second, stale.StaleAge)

	// 08:15 那根已到达后恢复健康。
	fresh := evaluate(rule, "1h@15m", bar0815, time.Date(2026, 10, 16, 9, 15, 30, 0, time.UTC))
	require.True(t, fresh.Success, "reason=%s diag=%s", fresh.Reason, fresh.Diagnostic)
	require.Equal(t, "fresh", fresh.Reason)

	// 规则使用大小写别名 1H@15m 时也能匹配规范 View 指标 1h@15m。
	aliasRule := rule
	aliasRule.Frequency = "1H@15m"
	alias := evaluate(aliasRule, "1h@15m", bar0815, time.Date(2026, 10, 16, 9, 15, 30, 0, time.UTC))
	require.True(t, alias.Success, "reason=%s diag=%s", alias.Reason, alias.Diagnostic)
	require.Equal(t, "fresh", alias.Reason)

	require.True(t, isValidKlineFrequency("1h@15m"))
	require.True(t, isValidKlineFrequency("4h@2h"))
	require.False(t, isValidKlineFrequency("1H@15m"))
	require.False(t, isValidKlineFrequency("1d@16h"))
	require.Equal(t, "1h@15m", canonicalRuleFrequency("1H@15m"))
	require.Equal(t, "4h@2h", canonicalRuleFrequency("4h@120m"))
}
