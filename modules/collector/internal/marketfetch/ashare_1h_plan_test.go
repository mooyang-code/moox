package marketfetch

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

func TestStockCN1hRouteAndFrequencyDueFollowSessionClock(t *testing.T) {
	// 1. 路由配置：stockcn equity 1h 主源通达信、备源东方财富，路由 ID 为 stockcn_equity_kline_1h。
	route, found, err := RouteFor("stockcn", marketdata.InstrumentEquity)
	require.NoError(t, err)
	require.True(t, found)
	kline, err := route.Kline("1h")
	require.NoError(t, err)
	require.Equal(t, []string{"tdx", "eastmoney"}, kline.ProviderChain())
	routeID, sources, err := routeAssignment("stockcn", marketdata.InstrumentEquity, "1h")
	require.NoError(t, err)
	require.Equal(t, "stockcn_equity_kline_1h", routeID)
	require.Len(t, sources, 1)
	require.Equal(t, "tdx", sources[0].Provider)
	require.Equal(t, "normal_7709", sources[0].SourceID)

	// 2. A 股 1h 到期判断：02:30Z、03:30Z、06:00Z、07:00Z 收盘的四根均判为到期，且与 barclock（5m 合成 1h 同款时钟）完全一致。
	hour := marketdata.FrequencyHour
	clock, err := barclock.ClockFor("stockcn", time.Hour)
	require.NoError(t, err)
	dayStart := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC) // 周一
	buckets, err := clock.Between(dayStart, dayStart.Add(24*time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, buckets, 4)

	wantDue := map[time.Time]time.Time{
		time.Date(2026, 10, 12, 2, 30, 0, 0, time.UTC): time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC),
		time.Date(2026, 10, 12, 3, 30, 0, 0, time.UTC): time.Date(2026, 10, 12, 2, 30, 0, 0, time.UTC),
		time.Date(2026, 10, 12, 6, 0, 0, 0, time.UTC):  time.Date(2026, 10, 12, 5, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 12, 7, 0, 0, 0, time.UTC):  time.Date(2026, 10, 12, 6, 0, 0, 0, time.UTC),
	}
	for i, b := range buckets {
		require.Equal(t, wantDue[b.End], b.Start, "bar %d 与 barclock 边界一致", i)
		period, due := frequencyDue("stockcn", hour, b.End)
		require.True(t, due, "收盘时刻 %s 应判为到期", b.End.Format(time.RFC3339))
		require.Equal(t, b.Start, period)
	}

	// 非收盘边界（含 UTC 整点 02:00Z/03:00Z、午休 04:00Z/05:00Z、收盘后、周末、国庆假期）均不到期。
	for _, ts := range []time.Time{
		time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC),
		time.Date(2026, 10, 12, 2, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 12, 3, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 12, 4, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 12, 5, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 11, 2, 30, 0, 0, time.UTC), // 周日
		time.Date(2026, 10, 1, 2, 30, 0, 0, time.UTC),  // 国庆假期
	} {
		_, due := frequencyDue("stockcn", hour, ts)
		require.False(t, due, "%s 不应判为到期", ts.Format(time.RFC3339))
	}

	// 3. BuildRequests 端到端构造 4 根 1h 采集请求，含 adj_factor 输出字段。
	plan := &Plan{
		V: 1, Executor: PlanExecutorSCF,
		Market: PlanMarket{MarketID: "stockcn", InstrumentType: "equity", Provider: "eastmoney", SourceID: "stockcn_http", MarketType: "equity"},
		Fetch:  PlanFetch{Concurrency: 8, NotBeforeMS: 800},
		Datasets: []PlanDataset{{
			DatasetID: "ds_cn_1h", Frequency: "1h", LatenessS: 90, OutputFields: []string{"close", "adj_factor"},
			Copies: []PlanCopy{{From: dayStart.Unix(), Hash: "h1", Count: 1, Subjects: []PlanSubject{{ID: "600519.XSHG", Index: 0}}}},
		}},
	}
	for _, b := range buckets {
		reqs, err := plan.BuildRequests("stockcn", "fn-cn", "req", b.End)
		require.NoError(t, err)
		require.Len(t, reqs, 1)
		require.Equal(t, b.Start, reqs[0].Period)
		require.Equal(t, b.End.Add(90*time.Second), reqs[0].StorageDeadline)
	}
	noWork, err := plan.BuildRequests("stockcn", "fn-cn", "req", time.Date(2026, 10, 12, 2, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Empty(t, noWork)
}

func TestFrequencyDuePreservesCryptoStock5mAndDailyInvariance(t *testing.T) {
	// 1. crypto 1h：每个 UTC 整点到期，半点不到期。
	for h := 0; h < 24; h++ {
		at := time.Date(2026, 10, 12, h, 0, 0, 0, time.UTC)
		period, due := frequencyDue("crypto", marketdata.FrequencyHour, at)
		require.True(t, due)
		require.Equal(t, at.Add(-time.Hour), period)
		_, due = frequencyDue("crypto", marketdata.FrequencyHour, at.Add(30*time.Minute))
		require.False(t, due)
	}

	// 2. A 股 1d：仅在 UTC 00:00 到期，行键为前一自然日 UTC 零点。
	dayKey := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	period, due := frequencyDue("stockcn", marketdata.FrequencyDay, dayKey.Add(24*time.Hour))
	require.True(t, due)
	require.Equal(t, dayKey, period)
	_, due = frequencyDue("stockcn", marketdata.FrequencyDay, dayKey.Add(7*time.Hour)) // 15:00 CST 不到期
	require.False(t, due)

	// 3. A 股 5m：交易时段内 5 分钟边界到期（与改动前一致）。
	period, due = frequencyDue("stockcn", marketdata.Frequency5Min, time.Date(2026, 10, 12, 1, 35, 0, 0, time.UTC))
	require.True(t, due)
	require.Equal(t, time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC), period)
	period, due = frequencyDue("stockcn", marketdata.Frequency5Min, time.Date(2026, 10, 12, 7, 0, 0, 0, time.UTC))
	require.True(t, due)
	require.Equal(t, time.Date(2026, 10, 12, 6, 55, 0, 0, time.UTC), period)

	// 4. 港股 5m：正常交易日与半日市（2026-12-24）。
	period, due = frequencyDue("stockhk", marketdata.Frequency5Min, time.Date(2026, 11, 12, 4, 0, 0, 0, time.UTC)) // 12:00 HKT
	require.True(t, due)
	require.Equal(t, time.Date(2026, 11, 12, 3, 55, 0, 0, time.UTC), period)
	_, due = frequencyDue("stockhk", marketdata.Frequency5Min, time.Date(2026, 12, 24, 5, 5, 0, 0, time.UTC)) // 半日市下午休市
	require.False(t, due)

	// 5. 美股 5m：夏令时（2026-10-26，13:30Z-20:00Z）与冬令时（2026-11-12，14:30Z-21:00Z）。
	period, due = frequencyDue("stockus", marketdata.Frequency5Min, time.Date(2026, 10, 26, 13, 35, 0, 0, time.UTC))
	require.True(t, due)
	require.Equal(t, time.Date(2026, 10, 26, 13, 30, 0, 0, time.UTC), period)
	period, due = frequencyDue("stockus", marketdata.Frequency5Min, time.Date(2026, 11, 12, 14, 50, 0, 0, time.UTC))
	require.True(t, due)
	require.Equal(t, time.Date(2026, 11, 12, 14, 45, 0, 0, time.UTC), period)
}
