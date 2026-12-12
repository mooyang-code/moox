package period

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

// T7 & §6.2：crypto 支持偏移周期、保留 1d 偏移 0、区分 1M 与 1m；交易时段市场拒绝非零偏移。
func TestCalendarOffsetClockAndSessionRejection(t *testing.T) {
	require.NoError(t, CheckCalendar(DefaultCalendar, "1h@15m"))
	require.NoError(t, CheckCalendar(DefaultCalendar, "1H@15m"))
	require.NoError(t, CheckCalendar(DefaultCalendar, "4h@90m"))
	require.NoError(t, CheckCalendar(DefaultCalendar, "1h@0m"))
	require.NoError(t, CheckCalendar(DefaultCalendar, "1d"))

	// 1M 是月线（1mo），不能被转小写当成 1m。
	for _, cal := range []string{DefaultCalendar, "cn_stock", "hk_stock", "us_stock"} {
		err := CheckCalendar(cal, "1M")
		require.Error(t, err, "日历 %s 应拒绝 1M", cal)
		require.True(t, errors.Is(err, ErrUnsupportedCalendar), "日历 %s 拒绝 1M 应返回 ErrUnsupportedCalendar：%v", cal, err)
	}
	// 1d 不支持偏移。
	require.Error(t, CheckCalendar(DefaultCalendar, "1d@15m"))

	// 交易时段市场使用偏移频率必须拒绝，并带“交易时段市场不支持 K 线偏移”语义。
	for _, cal := range []string{"cn_stock", "hk_stock", "us_stock"} {
		err := CheckCalendar(cal, "1h@15m")
		require.Error(t, err, "交易时段市场 %s 应拒绝 1h@15m", cal)
		require.True(t, errors.Is(err, ErrUnsupportedCalendar), "err=%v", err)
		require.True(t, errors.Is(err, barclock.ErrOffsetNotSupported), "err=%v", err)
		require.Contains(t, err.Error(), "交易时段市场不支持 K 线偏移")
	}

	// 1h@15m 的 ClosedPeriod、FromStorageStart、FromBarEnd、AdvanceBarEnd、HistoryStart、ReplayBars。
	beforeClose := time.Date(2026, 10, 2, 0, 14, 59, 0, time.UTC)
	closedBefore, err := ClosedPeriod(DefaultCalendar, "1h@15m", beforeClose)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 1, 22, 15, 0, 0, time.UTC), closedBefore.StorageStart)
	require.Equal(t, time.Date(2026, 10, 1, 23, 15, 0, 0, time.UTC), closedBefore.BarEnd)

	atClose := time.Date(2026, 10, 2, 0, 15, 0, 0, time.UTC)
	closedAt, err := ClosedPeriod(DefaultCalendar, "1h@15m", atClose)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 1, 23, 15, 0, 0, time.UTC), closedAt.StorageStart)
	require.Equal(t, time.Date(2026, 10, 2, 0, 15, 0, 0, time.UTC), closedAt.BarEnd)
	require.Equal(t, time.Date(2026, 10, 1, 22, 15, 0, 0, time.UTC), closedAt.PreviousStart)
	require.Equal(t, time.Date(2026, 10, 2, 1, 15, 0, 0, time.UTC), closedAt.NextEnd)
	require.Equal(t, closedBefore.BarIndex+1, closedAt.BarIndex)

	bars, err := ReplayBars(DefaultCalendar, "1h@15m",
		time.Date(2026, 10, 1, 22, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 2, 2, 0, 0, 0, time.UTC), 100)
	require.NoError(t, err)
	require.Len(t, bars, 4)
	wantStarts := []time.Time{
		time.Date(2026, 10, 1, 22, 15, 0, 0, time.UTC),
		time.Date(2026, 10, 1, 23, 15, 0, 0, time.UTC),
		time.Date(2026, 10, 2, 0, 15, 0, 0, time.UTC),
		time.Date(2026, 10, 2, 1, 15, 0, 0, time.UTC),
	}
	for i, bar := range bars {
		require.Equal(t, wantStarts[i], bar.StorageStart)
		require.Equal(t, wantStarts[i].Add(time.Hour), bar.BarEnd)
	}

	// RetentionBars 与 WarmClock 按基础周期计算。
	retentionBars, ok := RetentionBars("720h", DefaultCalendar, "1h@15m")
	require.True(t, ok)
	require.Equal(t, 720, retentionBars)
	require.Equal(t, dsl.BarClock{PerDay: 24}, WarmClock(DefaultCalendar, "1h@15m"))
}

// T7 & §1.2：23:15 那根归当天（cryptoAxis 按桶起点日期定交易日），包含 trading_days / week / month 与锚点校验。
func TestHoldingCalendarOffset2315BelongsToSameDay(t *testing.T) {
	const cal, freq = DefaultCalendar, "1h@15m"

	// 1) trading_days (at: last)：2026-10-01 23:15（次日 00:15 收盘）归 2026-10-01 当天。
	dailyLast := holdingStrategy(t, "{calendar: trading_days, every: 1, days: [1], at: last}")
	bar2215 := barAt(t, cal, freq, "2026-10-01T22:15:00Z")
	bar2315 := barAt(t, cal, freq, "2026-10-01T23:15:00Z")
	barNext0015 := barAt(t, cal, freq, "2026-10-02T00:15:00Z")
	require.Equal(t, "2026-09-30T23:15", scheduledStart(t, cal, freq, dailyLast, bar2215, 1))
	require.Equal(t, "2026-10-01T23:15", scheduledStart(t, cal, freq, dailyLast, bar2315, 1))
	require.Equal(t, "2026-10-01T23:15", scheduledStart(t, cal, freq, dailyLast, barNext0015, 1))

	// 2) month (days: [-1], at: last)：闰年 2024-02-29 23:15（03-01 00:15 收盘）归 2024-02-29 当天。
	monthEnd := holdingStrategy(t, "{calendar: month, days: [-1]}")
	feb29_2215 := barAt(t, cal, freq, "2024-02-29T22:15:00Z")
	feb29_2315 := barAt(t, cal, freq, "2024-02-29T23:15:00Z")
	mar01_0015 := barAt(t, cal, freq, "2024-03-01T00:15:00Z")
	require.Equal(t, "2024-01-31T23:15", scheduledStart(t, cal, freq, monthEnd, feb29_2215, -1))
	require.Equal(t, "2024-02-29T23:15", scheduledStart(t, cal, freq, monthEnd, feb29_2315, -1))
	require.Equal(t, "2024-02-29T23:15", scheduledStart(t, cal, freq, monthEnd, mar01_0015, -1))

	// 3) week (days: [1], at: first)：2024-02-25（周日）23:15 归周日，不提前归周一；2024-02-26（周一）00:15 才建仓。
	weekFirst := holdingStrategy(t, "{calendar: week, days: [1], at: first}")
	sun2315 := barAt(t, cal, freq, "2024-02-25T23:15:00Z")
	mon0015 := barAt(t, cal, freq, "2024-02-26T00:15:00Z")
	require.Equal(t, "2024-02-19T00:15", scheduledStart(t, cal, freq, weekFirst, sun2315, 1))
	require.Equal(t, "2024-02-26T00:15", scheduledStart(t, cal, freq, weekFirst, mon0015, 1))

	// 4) holding.anchor 与 PoolClock 锚点检查：07:15 通过、07:00 拒绝、日期落到当天 00:15。
	anchorOK := holdingStrategy(t, `{bars: 4, offsets: [0], anchor: "2026-10-01T07:15:00Z"}`)
	require.NoError(t, CheckHoldingAnchors(cal, freq, anchorOK))
	anchorBad := holdingStrategy(t, `{bars: 4, offsets: [0], anchor: "2026-10-01T07:00:00Z"}`)
	err := CheckHoldingAnchors(cal, freq, anchorBad)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "不是 1h@15m 周期某根 bar 的起点"), "err=%v", err)

	dayBoundary, err := AnchorBoundaries(cal, freq, "2026-10-01")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 1, 0, 15, 0, 0, time.UTC), dayBoundary.StorageStart)
	require.Equal(t, time.Date(2026, 10, 1, 1, 15, 0, 0, time.UTC), dayBoundary.BarEnd)

	poolOK, err := dsl.Parse([]byte(`name: drift_ok
bar: 1h@15m
strategy_pool:
  members:
    - {id: a, strategy: s1}
  allocation:
    method: drift
    ratios: {a: 1}
    start: "2026-10-01T07:15:00Z"
    sides:
      long: {rebalance: periodic, period_bars: 4, anchor: "2026-10-01T07:15:00Z"}
`))
	require.NoError(t, err)
	poolClock, err := PoolClock(cal, freq, *poolOK.Pool)
	require.NoError(t, err)
	require.True(t, poolClock.HasStart)
	require.Equal(t, poolClock.Start, poolClock.Anchors[dsl.SideLong])

	badPool := *poolOK.Pool
	badPool.Allocation.Start = "2026-10-01T07:00:00Z"
	_, err = PoolClock(cal, freq, badPool)
	require.Error(t, err)
	require.Contains(t, err.Error(), "不是 1h@15m 周期某根 bar 的起点")
}
