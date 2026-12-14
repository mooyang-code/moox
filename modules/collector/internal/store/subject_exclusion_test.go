package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/stretchr/testify/require"
)

func TestSubjectExclusionsSetUpdateExpireAndClear(t *testing.T) {
	db, err := Open(&Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	repo := db.SubjectExclusions()
	ctx := context.Background()
	now := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	require.NoError(t, repo.Set(ctx, []SubjectExclusion{
		{SpaceID: "Crypto", SubjectID: "btc-usdt", MarketType: "SWAP", Reason: "公告下架", Caller: "moox-cli", CreatedAt: now},
		{SpaceID: "crypto", SubjectID: "ETH-USDT", Reason: "数据异常", Caller: "console", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
	}))
	active, err := repo.Active(ctx, "crypto", now)
	require.NoError(t, err)
	require.Len(t, active, 2)
	require.Equal(t, SubjectExclusion{SpaceID: "crypto", SubjectID: "BTC-USDT", MarketType: "swap", Reason: "公告下架", Caller: "moox-cli", CreatedAt: now}, active[0])
	require.True(t, active[0].Excludes("swap"))
	require.False(t, active[0].Excludes("spot"))
	require.True(t, active[1].Excludes("spot"), "不填市场表示该空间所有市场")

	// 重复设置更新原因与到期时间。
	require.NoError(t, repo.Set(ctx, []SubjectExclusion{{SpaceID: "crypto", SubjectID: "ETH-USDT", Reason: "延长", Caller: "moox-cli", CreatedAt: now, ExpiresAt: now.Add(2 * time.Hour)}}))
	active, _ = repo.Active(ctx, "crypto", now.Add(90*time.Minute))
	require.Len(t, active, 2)
	require.Equal(t, "延长", active[1].Reason)
	require.Equal(t, "moox-cli", active[1].Caller)
	// 到期自动失效。
	active, _ = repo.Active(ctx, "crypto", now.Add(2*time.Hour))
	require.Len(t, active, 1)

	removed, err := repo.Clear(ctx, "crypto", []string{"btc-usdt"}, "spot")
	require.NoError(t, err)
	require.Zero(t, removed)
	removed, err = repo.Clear(ctx, "crypto", []string{"btc-usdt", "eth-usdt"}, "")
	require.NoError(t, err)
	require.EqualValues(t, 2, removed)
	active, _ = repo.Active(ctx, "crypto", now)
	require.Empty(t, active)
	require.Error(t, repo.Set(ctx, []SubjectExclusion{{SpaceID: "crypto"}}))
}

func TestSubjectExclusionsCleanupExpiredPreservesActiveAndPermanent(t *testing.T) {
	db, err := Open(&Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.ApplySchema(schema.AllSQL()))

	repo := db.SubjectExclusions()
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	require.NoError(t, repo.Set(ctx, []SubjectExclusion{
		{SpaceID: "crypto", SubjectID: "EXPIRED-BEFORE", Reason: "past", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Millisecond)},
		{SpaceID: "crypto", SubjectID: "EXPIRED-EXACT", Reason: "exact", CreatedAt: now.Add(-time.Hour), ExpiresAt: now},
		{SpaceID: "crypto", SubjectID: "STILL-ACTIVE", Reason: "future", CreatedAt: now, ExpiresAt: now.Add(time.Millisecond)},
		{SpaceID: "crypto", SubjectID: "PERMANENT", Reason: "never", CreatedAt: now},
		{SpaceID: "stockus", SubjectID: "OTHER-EXPIRED", Reason: "past", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute)},
		{SpaceID: "stockus", SubjectID: "OTHER-ACTIVE", Reason: "future", CreatedAt: now, ExpiresAt: now.Add(time.Hour)},
	}))

	// 按空间清理只删除 crypto 已过期（<= now）的两条，不影响未过期、永不过期及其他空间条目。
	deleted, err := repo.CleanupExpired(ctx, "Crypto", now)
	require.NoError(t, err)
	require.Equal(t, int64(2), deleted)

	var remainingCrypto []string
	require.NoError(t, db.db.Raw(`SELECT c_subject_id FROM t_collector_subject_exclusions WHERE c_space_id = 'crypto' ORDER BY c_subject_id`).Scan(&remainingCrypto).Error)
	require.Equal(t, []string{"PERMANENT", "STILL-ACTIVE"}, remainingCrypto)

	var remainingOther []string
	require.NoError(t, db.db.Raw(`SELECT c_subject_id FROM t_collector_subject_exclusions WHERE c_space_id = 'stockus' ORDER BY c_subject_id`).Scan(&remainingOther).Error)
	require.Equal(t, []string{"OTHER-ACTIVE", "OTHER-EXPIRED"}, remainingOther)

	// 全局清理（spaceID 为空）清除剩余空间的过期条目，仍保留所有未过期与永不过期条目。
	deleted, err = repo.CleanupExpired(ctx, "", now)
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted)

	var allRemaining []string
	require.NoError(t, db.db.Raw(`SELECT c_space_id || ':' || c_subject_id FROM t_collector_subject_exclusions ORDER BY c_space_id, c_subject_id`).Scan(&allRemaining).Error)
	require.Equal(t, []string{"crypto:PERMANENT", "crypto:STILL-ACTIVE", "stockus:OTHER-ACTIVE"}, allRemaining)

	// 再次执行幂等。
	deleted, err = repo.CleanupExpired(ctx, "", now)
	require.NoError(t, err)
	require.Zero(t, deleted)
}
