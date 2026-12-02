package fetchplan

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/stretchr/testify/require"
)

func TestNextBoundarySessionIntradayAndInvariance(t *testing.T) {
	// 1. A 股 1h 按交易时钟取边界（2026-10-12 周一：01:30Z、02:30Z、05:00Z、06:00Z）。
	cases := []struct {
		name   string
		market string
		freq   marketdata.Frequency
		at     time.Time
		want   time.Time
	}{
		{"开盘前落到首根 01:30Z", "stockcn", marketdata.FrequencyHour, time.Date(2026, 10, 12, 1, 22, 0, 0, time.UTC), time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC)},
		{"精确命中 01:30Z", "stockcn", marketdata.FrequencyHour, time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC), time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC)},
		{"首根盘中落到 02:30Z", "stockcn", marketdata.FrequencyHour, time.Date(2026, 10, 12, 1, 32, 0, 0, time.UTC), time.Date(2026, 10, 12, 2, 30, 0, 0, time.UTC)},
		{"午休落到 05:00Z", "stockcn", marketdata.FrequencyHour, time.Date(2026, 10, 12, 3, 35, 0, 0, time.UTC), time.Date(2026, 10, 12, 5, 0, 0, 0, time.UTC)},
		{"收盘后落到次日 01:30Z", "stockcn", marketdata.FrequencyHour, time.Date(2026, 10, 12, 7, 5, 0, 0, time.UTC), time.Date(2026, 10, 13, 1, 30, 0, 0, time.UTC)},
		{"国庆长假落到节后首日 01:30Z", "stockcn", marketdata.FrequencyHour, time.Date(2026, 10, 1, 2, 0, 0, 0, time.UTC), time.Date(2026, 10, 8, 1, 30, 0, 0, time.UTC)},
		// 2. 不变性：A 股 1d 仍按 UTC 零点，crypto 1h 仍按 UTC 整点，A/港/美股 5m 交易时段内仍在 5 分钟边界。
		{"A 股 1d 仍按 UTC 零点", "stockcn", marketdata.FrequencyDay, time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC), time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)},
		{"crypto 1h 仍按 UTC 整点", "crypto", marketdata.FrequencyHour, time.Date(2026, 10, 12, 1, 22, 0, 0, time.UTC), time.Date(2026, 10, 12, 2, 0, 0, 0, time.UTC)},
		{"A 股 5m 交易时段内不变", "stockcn", marketdata.Frequency5Min, time.Date(2026, 10, 12, 1, 32, 0, 0, time.UTC), time.Date(2026, 10, 12, 1, 35, 0, 0, time.UTC)},
		{"港股 5m 交易时段内不变", "stockhk", marketdata.Frequency5Min, time.Date(2026, 11, 12, 1, 32, 0, 0, time.UTC), time.Date(2026, 11, 12, 1, 35, 0, 0, time.UTC)},
		{"美股 5m 交易时段内不变", "stockus", marketdata.Frequency5Min, time.Date(2026, 11, 12, 14, 32, 0, 0, time.UTC), time.Date(2026, 11, 12, 14, 35, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		got := nextBoundary(tc.market, tc.freq, tc.at)
		require.Equal(t, tc.want, got, tc.name)
	}
}

func TestPlanCronUses30MinForSessionMarketHourly(t *testing.T) {
	makePlan := func(marketID string, freqs ...string) *marketfetch.Plan {
		plan := &marketfetch.Plan{
			V: 1, Executor: marketfetch.PlanExecutorSCF,
			Market: marketfetch.PlanMarket{MarketID: marketID, InstrumentType: "equity", Provider: "tdx", SourceID: "normal_7709", MarketType: "equity"},
			Fetch:  marketfetch.PlanFetch{Concurrency: 8},
		}
		for _, freq := range freqs {
			plan.Datasets = append(plan.Datasets, marketfetch.PlanDataset{
				DatasetID: "ds_" + freq, Frequency: freq, LatenessS: 90,
				Copies: []marketfetch.PlanCopy{{From: 1, Hash: "h", Count: 1, Subjects: []marketfetch.PlanSubject{{ID: "600519.XSHG", Index: 0}}}},
			})
		}
		return plan
	}
	require.Equal(t, "0 */30 * * * * *", planCron(makePlan("stockcn", "1h")), "A 股仅 1h 需每 30 分钟触发以覆盖半点收盘")
	require.Equal(t, "0 */30 * * * * *", planCron(makePlan("stockcn", "1h", "1d")), "A 股 1h + 1d 最短日内为 1h，每 30 分钟触发")
	require.Equal(t, "0 */5 * * * * *", planCron(makePlan("stockcn", "5m", "1h", "1d")), "含 5m 时保持每 5 分钟触发")
	require.Equal(t, "0 0 * * * * *", planCron(makePlan("stockcn", "1d")), "仅日线保持每小时整点触发")
	require.Equal(t, "0 0 * * * * *", planCron(makePlan("crypto", "1h")), "crypto 1h 保持每小时整点触发")
	require.Equal(t, "0 0 * * * * *", planCron(makePlan("crypto", "1h", "1d")), "crypto 1h + 1d 保持每小时整点触发")
}

func TestHandoffLatenessDeadlineUsesBarEndAcrossLunchAndClose(t *testing.T) {
	// A 股 1h 交接发生在上午第二根（02:30Z）或下午第二根（06:00Z）时，截止时刻必须是该根的收盘建立时刻（03:30Z / 07:00Z），
	// 而不能按 nextBoundary 推到下一根开盘时刻（05:00Z / 次日 01:30Z）。
	require.Equal(t,
		time.Date(2026, 10, 12, 3, 30, 0, 0, time.UTC),
		handoffLatenessDeadline("1h", time.Date(2026, 10, 12, 2, 30, 0, 0, time.UTC)),
		"上午第二根 1h 的收盘建立时刻是 03:30Z，而非午休后的 05:00Z",
	)
	require.Equal(t,
		time.Date(2026, 10, 12, 7, 0, 0, 0, time.UTC),
		handoffLatenessDeadline("1h", time.Date(2026, 10, 12, 6, 0, 0, 0, time.UTC)),
		"下午第二根 1h 的收盘建立时刻是 07:00Z，而非次日 01:30Z",
	)
	require.Equal(t,
		time.Date(2026, 10, 12, 3, 30, 0, 0, time.UTC),
		handoffLatenessDeadline("5m", time.Date(2026, 10, 12, 3, 25, 0, 0, time.UTC)),
		"上午最后一根 5m 的收盘建立时刻是 03:30Z",
	)
	require.Equal(t,
		time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC),
		handoffLatenessDeadline("1d", time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)),
		"日线保持 +24h",
	)
}
