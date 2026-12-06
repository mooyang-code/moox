package marketdata

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 起点按回看上限查，终点只在声明了数据延迟时查：Delay 为 0 的来源与原来的起点校验相同。
func TestKlineHistoryCapabilityValidateRange(t *testing.T) {
	now := time.Date(2026, 12, 7, 6, 0, 0, 0, time.UTC)
	day := 24 * time.Hour

	bounded := KlineHistoryCapability{MaxLookback: 30 * day}
	require.NoError(t, bounded.ValidateRange(now, time.Time{}, time.Time{}), "取最新一段")
	require.NoError(t, bounded.ValidateRange(now, now.Add(-29*day), now), "没有延迟时终点贴着此刻也行")
	require.ErrorIs(t, bounded.ValidateRange(now, now.Add(-31*day), time.Time{}), ErrHistoryOutOfRange, "起点超出回看上限")
	require.ErrorIs(t, bounded.ValidateRange(now, now.Add(time.Minute), time.Time{}), ErrHistoryOutOfRange, "起点晚于此刻")
	require.ErrorIs(t, KlineHistoryCapability{}.ValidateRange(now, now.Add(-time.Hour), time.Time{}), ErrHistoryOutOfRange, "没声明回看上限")
	require.NoError(t, KlineHistoryCapability{SupportsArbitraryRange: true}.ValidateRange(now, now.Add(-3650*day), now))

	delayed := KlineHistoryCapability{MaxLookback: 1095 * day, Delay: time.Hour}
	require.NoError(t, delayed.ValidateRange(now, now.Add(-2*time.Hour), now.Add(-time.Hour)), "终点正好是此刻 − 延迟")
	require.NoError(t, delayed.ValidateRange(now, now.Add(-300*day), now.Add(-299*day)), "补历史的分块")
	require.ErrorIs(t, delayed.ValidateRange(now, now.Add(-2*time.Hour), now.Add(-55*time.Minute)), ErrHistoryOutOfRange, "终点在最近 60 分钟内")
	require.ErrorIs(t, delayed.ValidateRange(now, now.Add(-2*time.Hour), time.Time{}), ErrHistoryOutOfRange, "终点为空是取到最新")
	require.ErrorIs(t, delayed.ValidateRange(now, time.Time{}, time.Time{}), ErrHistoryOutOfRange, "实时取最新一根")
	require.ErrorIs(t, delayed.ValidateRange(now, now.Add(-1096*day), now.Add(-1095*day)), ErrHistoryOutOfRange, "起点仍按回看上限查")
}
