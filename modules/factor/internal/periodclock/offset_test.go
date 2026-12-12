package periodclock

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

func TestOffsetAxisConvertsCryptoBoundaries(t *testing.T) {
	axis, err := AxisFor("crypto", "1h@15m")
	require.NoError(t, err)
	require.False(t, axis.Identity())
	require.Equal(t, time.Hour, axis.Step())

	real0715 := time.Date(2026, 10, 8, 7, 15, 0, 0, time.UTC)
	axis0700 := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC)

	gotAxis, err := axis.ToAxis(real0715)
	require.NoError(t, err)
	require.Equal(t, axis0700, gotAxis)

	gotReal, err := axis.FromAxis(axis0700)
	require.NoError(t, err)
	require.Equal(t, real0715, gotReal)

	// 真实时间整点 07:00 不是 1h@15m 的桶起点，ToAxis 与 EndToAxis 都拒绝。
	real0700 := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC)
	_, err = axis.ToAxis(real0700)
	require.Error(t, err)
	_, err = axis.EndToAxis(real0700)
	require.Error(t, err)
	_, err = axis.ToAxis(real0715.Add(time.Nanosecond))
	require.Error(t, err)

	// 轴上时间必须是基础周期整点，传入 07:15 作为轴上时间报错。
	_, err = axis.FromAxis(real0715)
	require.Error(t, err)

	// AxisEnd：08:14:59 时最新已收盘是 06:15~07:15（轴上 06:00），排他终点 07:00；
	// 08:15:00 时最新已收盘是 07:15~08:15（轴上 07:00），排他终点 08:00。
	endBefore, err := axis.AxisEnd(time.Date(2026, 10, 8, 8, 14, 59, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, axis0700, endBefore)

	axis0800 := time.Date(2026, 10, 8, 8, 0, 0, 0, time.UTC)
	endExact, err := axis.AxisEnd(time.Date(2026, 10, 8, 8, 15, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, axis0800, endExact)

	// FromAxisEnd / EndToAxis 往返与跨天。
	closedAt, err := axis.FromAxisEnd(axis0800)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 8, 8, 15, 0, 0, time.UTC), closedAt)

	endAxis, err := axis.EndToAxis(time.Date(2026, 10, 8, 8, 15, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, axis0800, endAxis)

	// 23:15~次日 00:15 的桶。
	real2315 := time.Date(2026, 10, 8, 23, 15, 0, 0, time.UTC)
	axis2300, err := axis.ToAxis(real2315)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 8, 23, 0, 0, 0, time.UTC), axis2300)
	nextDayClose, err := axis.FromAxisEnd(axis2300.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 9, 0, 15, 0, 0, time.UTC), nextDayClose)

	// Format 把轴上时间还原为真实时间 xx:15。
	require.Equal(t, "2026-10-08T07:15:00Z", axis.Format(axis0700))
	require.Equal(t, "2026-10-08T07:15:00Z", FormatPeriod("crypto", "1h@15m", axis0700))

	// 4h@2h 偏移轴。
	axis4h, err := AxisFor("crypto", "4h@2h")
	require.NoError(t, err)
	require.False(t, axis4h.Identity())
	require.Equal(t, 4*time.Hour, axis4h.Step())
	x, err := axis4h.ToAxis(time.Date(2026, 10, 8, 6, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 8, 4, 0, 0, 0, time.UTC), x)
	back, err := axis4h.FromAxis(x)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 8, 6, 0, 0, 0, time.UTC), back)
}

func TestContinuousIsZeroOffsetAxisClock(t *testing.T) {
	clock := Continuous{}
	d, err := clock.Duration("1h@15m")
	require.NoError(t, err)
	require.Equal(t, time.Hour, d)

	// 轴上时间按基础周期零偏移对齐。
	axis0700 := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC)
	aligned, err := clock.Align(axis0700, "1h@15m")
	require.NoError(t, err)
	require.Equal(t, axis0700, aligned)

	_, err = clock.Align(time.Date(2026, 10, 8, 7, 15, 0, 0, time.UTC), "1h@15m")
	require.Error(t, err)

	window, err := clock.Window(axis0700, "1h@15m", 3)
	require.NoError(t, err)
	require.Equal(t, []time.Time{
		time.Date(2026, 10, 8, 5, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 8, 6, 0, 0, 0, time.UTC),
		axis0700,
	}, window)
}

func TestSessionRejectsOffsetFrequency(t *testing.T) {
	for _, spaceID := range []string{"stockcn", "stockhk", "stockus"} {
		_, err := AxisFor(spaceID, "1h@15m")
		require.Error(t, err, spaceID)
		require.ErrorIs(t, err, ErrUnsupportedFrequency)
		require.ErrorIs(t, err, barclock.ErrOffsetNotSupported)
		require.ErrorContains(t, err, "交易时段市场不支持 K 线偏移")

		clock, err := ForSpace(spaceID)
		require.NoError(t, err)
		_, err = clock.Duration("5m@1m")
		require.Error(t, err, spaceID)
		require.ErrorIs(t, err, barclock.ErrOffsetNotSupported)
	}
}

func TestOffsetAxisRoundTripDoesNotAllocate(t *testing.T) {
	axis, err := AxisFor("crypto", "1h@15m")
	require.NoError(t, err)
	at := time.Date(2026, 10, 8, 7, 15, 0, 0, time.UTC)
	allocs := testing.AllocsPerRun(100, func() {
		x, _ := axis.ToAxis(at)
		_, _ = axis.FromAxis(x)
		_, _ = axis.AxisEnd(at)
	})
	require.Zero(t, allocs)
}
