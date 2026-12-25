package bootstrap

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	"github.com/stretchr/testify/require"
)

// 拒收时报“写满”；合并连续失败 3 次才报，成功一次即消除。
func TestStorageAttention(t *testing.T) {
	store, err := storage.Open(t.TempDir(), storage.Options{RetentionDays: 7, MaxDiskBytes: 1 << 30, NoSync: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	var since atomic.Int64
	items := storageAttention(store, &since)
	require.Empty(t, items(time.Now()))
	since.Store(time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC).UnixMilli())
	require.Contains(t, items(time.Now())[attentionWriteRejected][0], "自 12-24 03:00 UTC 起")
}
