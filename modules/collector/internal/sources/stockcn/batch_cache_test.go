package stockcn

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBatchCacheExpires(t *testing.T) {
	cache := NewBatchCache[int](time.Minute)
	_, ok := cache.Load()
	require.False(t, ok)

	cache.Store(7)
	value, ok := cache.Load()
	require.True(t, ok)
	require.Equal(t, 7, value)

	cache.fetchedAt = time.Now().Add(-2 * time.Minute)
	_, ok = cache.Load()
	require.False(t, ok, "过期的数据不能再用")
}
