package barclock

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/frequency"
)

func mustBar(t *testing.T, raw string) frequency.Bar {
	t.Helper()
	bar, err := frequency.ParseBar(raw)
	require.NoError(t, err, raw)
	return bar
}

func TestNewEpochOffsetBucketsAndLatestClosed(t *testing.T) {
	clock, err := NewEpochOffset(time.Hour, 15*time.Minute)
	require.NoError(t, err)
	require.Equal(t, AlignmentEpochUTC, clock.Alignment())
	require.Equal(t, time.Hour, clock.Period())

	// BucketAt：10:14:59 仍在 09:15–10:15，10:15:00 进入 10:15–11:15。
	b, ok, err := clock.BucketAt(utc("2026-10-21T10:14:59Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, Bucket{Key: utc("2026-10-21T09:15:00Z"), Start: utc("2026-10-21T09:15:00Z"), End: utc("2026-10-21T10:15:00Z")}, b)

	b, ok, err = clock.BucketAt(utc("2026-10-21T10:15:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, Bucket{Key: utc("2026-10-21T10:15:00Z"), Start: utc("2026-10-21T10:15:00Z"), End: utc("2026-10-21T11:15:00Z")}, b)

	// 跨日：00:00:00 属于前一天最后一根 23:15–次日 00:15。
	b, ok, err = clock.BucketAt(utc("2026-10-22T00:00:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, Bucket{Key: utc("2026-10-21T23:15:00Z"), Start: utc("2026-10-21T23:15:00Z"), End: utc("2026-10-22T00:15:00Z")}, b)

	// LatestClosed 在 xx:14:59 与 xx:15:00 的边界切换。
	latest, err := clock.LatestClosed(utc("2026-10-21T10:14:59Z"))
	require.NoError(t, err)
	require.Equal(t, utc("2026-10-21T08:15:00Z"), latest.Start)
	require.Equal(t, utc("2026-10-21T09:15:00Z"), latest.End)

	latest, err = clock.LatestClosed(utc("2026-10-21T10:15:00Z"))
	require.NoError(t, err)
	require.Equal(t, utc("2026-10-21T09:15:00Z"), latest.Start)
	require.Equal(t, utc("2026-10-21T10:15:00Z"), latest.End)

	// 跨日 LatestClosed 与 Next/Prev。
	latest, err = clock.LatestClosed(utc("2026-10-22T00:14:59Z"))
	require.NoError(t, err)
	require.Equal(t, utc("2026-10-21T22:15:00Z"), latest.Start)

	latest, err = clock.LatestClosed(utc("2026-10-22T00:15:00Z"))
	require.NoError(t, err)
	require.Equal(t, utc("2026-10-21T23:15:00Z"), latest.Start)
	next, err := clock.Next(latest)
	require.NoError(t, err)
	require.Equal(t, utc("2026-10-22T00:15:00Z"), next.Start)
	prev, err := clock.Prev(next)
	require.NoError(t, err)
	require.Equal(t, latest, prev)

	// ClosedBefore 升序返回最近 3 根。
	recent, err := clock.ClosedBefore(utc("2026-10-21T10:15:00Z"), 3)
	require.NoError(t, err)
	require.Len(t, recent, 3)
	require.Equal(t, utc("2026-10-21T07:15:00Z"), recent[0].Start)
	require.Equal(t, utc("2026-10-21T08:15:00Z"), recent[1].Start)
	require.Equal(t, utc("2026-10-21T09:15:00Z"), recent[2].Start)

	// Unix 零点之前（负时间戳）。
	pre, ok, err := clock.BucketAt(utc("1970-01-01T00:00:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, Bucket{Key: utc("1969-12-31T23:15:00Z"), Start: utc("1969-12-31T23:15:00Z"), End: utc("1970-01-01T00:15:00Z")}, pre)

	preClosed, err := clock.LatestClosed(utc("1970-01-01T00:14:59Z"))
	require.NoError(t, err)
	require.Equal(t, utc("1969-12-31T22:15:00Z"), preClosed.Start)
}

func TestNewEpochOffsetOrdinalContinuityAndRoundTrip(t *testing.T) {
	clock, err := NewEpochOffset(time.Hour, 15*time.Minute)
	require.NoError(t, err)

	// 跨日连续性：22:15 -> 23:15 -> 次日 00:15 -> 次日 01:15，序号逐一递增。
	start, _, err := clock.BucketAt(utc("2026-10-21T22:15:00Z"))
	require.NoError(t, err)
	baseOrd, err := clock.Ordinal(start)
	require.NoError(t, err)
	cur := start
	for i := int64(0); i < 6; i++ {
		ord, err := clock.Ordinal(cur)
		require.NoError(t, err)
		require.Equal(t, baseOrd+i, ord)

		back, err := clock.BucketAtOrdinal(ord)
		require.NoError(t, err)
		require.Equal(t, cur, back)

		cur, err = clock.Next(cur)
		require.NoError(t, err)
	}

	// Unix 零点附近正负序号往返。
	epochCases := []struct {
		key string
		ord int64
	}{
		{"1969-12-31T22:15:00Z", -2},
		{"1969-12-31T23:15:00Z", -1},
		{"1970-01-01T00:15:00Z", 0},
		{"1970-01-01T01:15:00Z", 1},
	}
	for _, tc := range epochCases {
		gotOrd, err := clock.Ordinal(Bucket{Key: utc(tc.key)})
		require.NoError(t, err, tc.key)
		require.Equal(t, tc.ord, gotOrd, tc.key)
		back, err := clock.BucketAtOrdinal(tc.ord)
		require.NoError(t, err)
		require.Equal(t, utc(tc.key), back.Key)
	}

	// 非桶起点（整点或带纳秒）返回 ErrNoBucket。
	_, err = clock.Ordinal(Bucket{Key: utc("2026-10-21T10:00:00Z")})
	require.ErrorIs(t, err, ErrNoBucket)
	_, err = clock.Ordinal(Bucket{Key: utc("2026-10-21T10:15:00Z").Add(time.Nanosecond)})
	require.ErrorIs(t, err, ErrNoBucket)
}

func TestNewEpochOffsetBetweenCrossDay(t *testing.T) {
	clock, err := NewEpochOffset(time.Hour, 15*time.Minute)
	require.NoError(t, err)

	// 跨天区间 [22:00, 次日 02:00)：与 21:15、22:15、23:15、次日 00:15、次日 01:15 共 5 个桶相交。
	buckets, err := clock.Between(utc("2026-10-21T22:00:00Z"), utc("2026-10-22T02:00:00Z"), 100)
	require.NoError(t, err)
	require.Len(t, buckets, 5)
	require.Equal(t, []time.Time{
		utc("2026-10-21T21:15:00Z"),
		utc("2026-10-21T22:15:00Z"),
		utc("2026-10-21T23:15:00Z"),
		utc("2026-10-22T00:15:00Z"),
		utc("2026-10-22T01:15:00Z"),
	}, []time.Time{buckets[0].Start, buckets[1].Start, buckets[2].Start, buckets[3].Start, buckets[4].Start})

	// 精确对齐边界 [22:15, 次日 01:15)：返回 3 根。
	exact, err := clock.Between(utc("2026-10-21T22:15:00Z"), utc("2026-10-22T01:15:00Z"), 100)
	require.NoError(t, err)
	require.Len(t, exact, 3)
	require.Equal(t, utc("2026-10-21T22:15:00Z"), exact[0].Start)
	require.Equal(t, utc("2026-10-22T00:15:00Z"), exact[2].Start)

	// limit 与空区间。
	limited, err := clock.Between(utc("2026-10-21T22:00:00Z"), utc("2026-10-22T02:00:00Z"), 2)
	require.NoError(t, err)
	require.Len(t, limited, 2)

	empty, err := clock.Between(utc("2026-10-21T22:00:00Z"), utc("2026-10-21T22:00:00Z"), 10)
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestNewEpochOffsetSourceTimes(t *testing.T) {
	// 15m -> 1h@15m：返回 4 根 15m。
	clock1h, err := NewEpochOffset(time.Hour, 15*time.Minute)
	require.NoError(t, err)
	b, _, err := clock1h.BucketAt(utc("2026-10-21T08:20:00Z"))
	require.NoError(t, err)
	times, err := clock1h.SourceTimes(b, 15*time.Minute)
	require.NoError(t, err)
	require.Equal(t, []time.Time{
		utc("2026-10-21T08:15:00Z"),
		utc("2026-10-21T08:30:00Z"),
		utc("2026-10-21T08:45:00Z"),
		utc("2026-10-21T09:00:00Z"),
	}, times)

	// 逐级合成 1h@15m -> 4h@15m：返回 4 根 1h@15m。
	clock4h, err := NewEpochOffset(4*time.Hour, 15*time.Minute)
	require.NoError(t, err)
	b4, _, err := clock4h.BucketAt(utc("2026-10-21T01:00:00Z"))
	require.NoError(t, err)
	times4, err := clock4h.SourceTimes(b4, time.Hour)
	require.NoError(t, err)
	require.Equal(t, []time.Time{
		utc("2026-10-21T00:15:00Z"),
		utc("2026-10-21T01:15:00Z"),
		utc("2026-10-21T02:15:00Z"),
		utc("2026-10-21T03:15:00Z"),
	}, times4)

	// 不能整除目标周期的源报错。
	_, err = clock1h.SourceTimes(b, 45*time.Minute)
	require.ErrorIs(t, err, ErrPeriodNotDivisible)
}

func TestNewEpochOffsetZeroMatchesNewEpoch(t *testing.T) {
	probes := []time.Time{
		utc("1969-12-31T23:59:59Z"),
		utc("1970-01-01T00:00:00Z"),
		utc("2026-10-21T00:00:00Z"),
		utc("2026-10-21T10:29:59Z"),
		utc("2026-10-21T10:30:00Z"),
		utc("2026-10-21T23:45:00Z"),
	}
	periods := []struct {
		period time.Duration
		source time.Duration
	}{
		{time.Minute, time.Minute},
		{5 * time.Minute, time.Minute},
		{15 * time.Minute, 5 * time.Minute},
		{45 * time.Minute, 15 * time.Minute},
		{time.Hour, 15 * time.Minute},
		{4 * time.Hour, time.Hour},
		{24 * time.Hour, time.Hour},
	}

	for _, tc := range periods {
		base, err := NewEpoch(tc.period)
		require.NoError(t, err, tc.period.String())
		zero, err := NewEpochOffset(tc.period, 0)
		require.NoError(t, err, tc.period.String())

		require.Equal(t, base.Alignment(), zero.Alignment())
		require.Equal(t, base.Period(), zero.Period())
		require.Equal(t, base.ValidateSource(tc.source), zero.ValidateSource(tc.source))

		for _, at := range probes {
			b1, ok1, err1 := base.BucketAt(at)
			b2, ok2, err2 := zero.BucketAt(at)
			require.NoError(t, err1)
			require.NoError(t, err2)
			require.Equal(t, ok1, ok2)
			require.Equal(t, b1, b2)

			lc1, err1 := base.LatestClosed(at)
			lc2, err2 := zero.LatestClosed(at)
			require.NoError(t, err1)
			require.NoError(t, err2)
			require.Equal(t, lc1, lc2)

			cb1, err1 := base.ClosedBefore(at, 3)
			cb2, err2 := zero.ClosedBefore(at, 3)
			require.NoError(t, err1)
			require.NoError(t, err2)
			require.Equal(t, cb1, cb2)

			n1, err1 := base.Next(b1)
			n2, err2 := zero.Next(b2)
			require.NoError(t, err1)
			require.NoError(t, err2)
			require.Equal(t, n1, n2)

			p1, err1 := base.Prev(b1)
			p2, err2 := zero.Prev(b2)
			require.NoError(t, err1)
			require.NoError(t, err2)
			require.Equal(t, p1, p2)

			ord1, err1 := base.Ordinal(b1)
			ord2, err2 := zero.Ordinal(b2)
			require.NoError(t, err1)
			require.NoError(t, err2)
			require.Equal(t, ord1, ord2)

			bo1, err1 := base.BucketAtOrdinal(ord1)
			bo2, err2 := zero.BucketAtOrdinal(ord2)
			require.NoError(t, err1)
			require.NoError(t, err2)
			require.Equal(t, bo1, bo2)

			st1, err1 := base.SourceTimes(b1, tc.source)
			st2, err2 := zero.SourceTimes(b2, tc.source)
			require.NoError(t, err1)
			require.NoError(t, err2)
			require.Equal(t, st1, st2)
		}

		btw1, err1 := base.Between(utc("2026-10-21T00:00:00Z"), utc("2026-10-23T00:00:00Z"), 100)
		btw2, err2 := zero.Between(utc("2026-10-21T00:00:00Z"), utc("2026-10-23T00:00:00Z"), 100)
		require.NoError(t, err1)
		require.NoError(t, err2)
		require.Equal(t, btw1, btw2)
	}
}

func TestNewEpochOffsetRejectsInvalidArguments(t *testing.T) {
	cases := []struct {
		name   string
		period time.Duration
		offset time.Duration
	}{
		{"zero period", 0, 0},
		{"30s period", 30 * time.Second, 0},
		{"non-dividing period", 7 * time.Minute, time.Minute},
		{"1d with offset", 24 * time.Hour, 16 * time.Hour},
		{"1d with 15m offset", 24 * time.Hour, 15 * time.Minute},
		{"negative offset", time.Hour, -15 * time.Minute},
		{"offset equals period", time.Hour, time.Hour},
		{"offset exceeds period", time.Hour, 75 * time.Minute},
		{"1m offset equals period", time.Minute, time.Minute},
		{"sub-minute offset", time.Hour, 30 * time.Second},
		{"non-whole-minute offset", time.Hour, 15*time.Minute + time.Second},
	}
	for _, tc := range cases {
		_, err := NewEpochOffset(tc.period, tc.offset)
		require.Error(t, err, tc.name)
	}
}

func TestClockForBar(t *testing.T) {
	// epoch_utc 带偏移
	for _, pair := range [][2]string{{"", ""}, {"epoch_utc", ""}, {"epoch_utc", "crypto_24x7"}} {
		clock, err := ClockForBar(pair[0], pair[1], mustBar(t, "1h@15m"))
		require.NoError(t, err, pair)
		require.Equal(t, AlignmentEpochUTC, clock.Alignment())
		b, ok, err := clock.BucketAt(utc("2026-10-21T10:20:00Z"))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, utc("2026-10-21T10:15:00Z"), b.Start)
	}

	// epoch_utc 无偏移（含 1d）
	daily, err := ClockForBar("epoch_utc", "", mustBar(t, "1d"))
	require.NoError(t, err)
	b, _, err := daily.BucketAt(utc("2026-10-21T15:00:00Z"))
	require.NoError(t, err)
	require.Equal(t, utc("2026-10-21T00:00:00Z"), b.Start)

	// session 收到非零偏移报错“交易时段市场不支持 K 线偏移”
	for _, pair := range [][2]string{{"session", "cn_stock"}, {"session", "hk_stock"}, {"session", "us_stock"}, {"", "cn_stock"}} {
		_, err := ClockForBar(pair[0], pair[1], mustBar(t, "1h@15m"))
		require.ErrorIs(t, err, ErrOffsetNotSupported, pair)
		require.ErrorContains(t, err, "交易时段市场不支持 K 线偏移")
	}

	// session 偏移为 0 时走原逻辑
	sessClock, err := ClockForBar("session", "cn_stock", mustBar(t, "1h"))
	require.NoError(t, err)
	origClock, err := ClockForDataset("session", "cn_stock", time.Hour)
	require.NoError(t, err)
	b1, ok1, err1 := sessClock.BucketAt(utc("2026-10-21T02:45:00Z"))
	b2, ok2, err2 := origClock.BucketAt(utc("2026-10-21T02:45:00Z"))
	require.NoError(t, err1)
	require.NoError(t, err2)
	require.Equal(t, ok1, ok2)
	require.Equal(t, b1, b2)

	sessDaily, err := ClockForBar("session", "cn_stock", mustBar(t, "1d"))
	require.NoError(t, err)
	require.Equal(t, 24*time.Hour, sessDaily.Period())

	// 不支持的周期（1w / 1mo / 30s / 非法 alignment）
	for _, raw := range []string{"30s", "1w", "1mo"} {
		_, err := ClockForBar("epoch_utc", "", mustBar(t, raw))
		require.Error(t, err, raw)
	}
	_, err = ClockForBar("custom", "", mustBar(t, "1h"))
	require.Error(t, err)
}

func TestValidateBarSource(t *testing.T) {
	accepted := [][2]string{
		{"5m", "1h@15m"},
		{"15m", "1h@15m"},
		{"1h@15m", "4h@15m"},
		{"1h@15m", "4h@75m"},
		{"15m@5m", "1h@20m"},
		{"30m@15m", "1h@15m"},
		{"30m@15m", "4h@45m"},
		{"1m", "1h@7m"},
		{"15m", "45m@15m"},
		{"15m", "1h"},
		{"1h", "4h"},
		{"1h", "1d"},
	}
	for _, pair := range accepted {
		err := ValidateBarSource(mustBar(t, pair[0]), mustBar(t, pair[1]))
		require.NoError(t, err, "%s -> %s should be accepted", pair[0], pair[1])
	}

	rejected := []struct {
		source     string
		target     string
		wantErrIs  error
		wantSubstr string
	}{
		{"30m", "1h@15m", ErrPeriodNotDivisible, "偏移 15 分不是源周期 30m 的整数倍"},
		{"1h", "4h@15m", ErrPeriodNotDivisible, "偏移 15 分不是源周期 1h 的整数倍"},
		{"5m", "1h@7m", ErrPeriodNotDivisible, "偏移 7 分不是源周期 5m 的整数倍"},
		{"1h@15m", "4h", ErrPeriodNotDivisible, "源周期 1h 的整数倍"},
		{"1h@15m", "1d", ErrPeriodNotDivisible, "源周期 1h 的整数倍"},
		{"1h@15m", "4h@30m", ErrPeriodNotDivisible, "源周期 1h 的整数倍"},
		{"15m@5m", "1h@15m", ErrPeriodNotDivisible, "源周期 15m 的整数倍"},
		{"30m", "45m", ErrPeriodNotDivisible, "不是源周期 30m 的整数倍"},
		{"1h", "1h", nil, "必须大于源周期"},
		{"1h", "1h@15m", nil, "必须大于源周期"},
		{"1h@15m", "1h@30m", nil, "必须大于源周期"},
		{"4h", "1h", nil, "必须大于源周期"},
		{"4h@15m", "1h@15m", nil, "必须大于源周期"},
		{"30s", "1m", nil, "无效"},
		{"1d", "1w", nil, "无效"},
		{"1h", "1mo", nil, "无效"},
	}
	for _, tc := range rejected {
		err := ValidateBarSource(mustBar(t, tc.source), mustBar(t, tc.target))
		require.Error(t, err, "%s -> %s should be rejected", tc.source, tc.target)
		if tc.wantErrIs != nil {
			require.ErrorIs(t, err, tc.wantErrIs, "%s -> %s", tc.source, tc.target)
		}
		if tc.wantSubstr != "" {
			require.ErrorContains(t, err, tc.wantSubstr, "%s -> %s", tc.source, tc.target)
		}
	}

	// 手动构造非法 Bar 同样拒绝
	require.Error(t, ValidateBarSource(frequency.Bar{Base: frequency.Hour1}, frequency.Bar{Base: frequency.Day1, Offset: 15 * time.Minute}))
	require.Error(t, ValidateBarSource(frequency.Bar{Base: frequency.Hour1}, frequency.Bar{Base: frequency.Hour4, Offset: 4 * time.Hour}))
	require.Error(t, ValidateBarSource(frequency.Bar{}, frequency.Bar{Base: frequency.Hour1}))
}
