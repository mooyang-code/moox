package shared

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUnixMilliZeroSafe(t *testing.T) {
	require.Equal(t, int64(0), UnixMilli(time.Time{}))
	ts := time.Date(2026, 12, 1, 8, 30, 45, 123_000_000, time.FixedZone("CST", 8*3600))
	require.Equal(t, ts.UnixMilli(), UnixMilli(ts))
}

func TestUnixMilliTimeZeroSafe(t *testing.T) {
	require.True(t, UnixMilliTime(0).IsZero())
	require.True(t, UnixMilliTime(-1).IsZero())
	require.True(t, UnixMilliTime(-62135596800000).IsZero())

	ts := time.Date(2026, 12, 1, 0, 30, 45, 123_000_000, time.UTC)
	got := UnixMilliTime(ts.UnixMilli())
	require.Equal(t, ts, got)
	require.Equal(t, time.UTC, got.Location())
}
