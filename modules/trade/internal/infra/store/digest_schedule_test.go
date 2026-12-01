package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDigestScheduleUpsertValidationAndDeliveryState(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.CreatePortfolioTag(PortfolioTagRecord{SpaceID: "crypto", TagID: "tag-1", Name: "标签一"})
	}))

	// 创建三种范围的日报计划。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		s1, err := tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID:    "crypto",
			ScheduleID: "sch-space",
			ScopeType:  DigestScopeSpace,
			ScopeID:    "PAPER",
			Enabled:    true,
		})
		require.NoError(t, err)
		require.Equal(t, DefaultDigestTimezone, s1.Timezone)
		require.Equal(t, DefaultDigestSendTime, s1.SendTime)
		require.False(t, s1.RedactAmount)

		s2, err := tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID:      "crypto",
			ScheduleID:   "sch-la",
			ScopeType:    DigestScopeLogicalAccount,
			ScopeID:      "la-1",
			Enabled:      true,
			Timezone:     "UTC",
			SendTime:     "23:30",
			RedactAmount: true,
		})
		require.NoError(t, err)
		require.True(t, s2.RedactAmount)
		require.Equal(t, "UTC", s2.Timezone)

		_, err = tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID:    "crypto",
			ScheduleID: "sch-tag",
			ScopeType:  DigestScopeTag,
			ScopeID:    "tag-1",
			Enabled:    false,
		})
		require.NoError(t, err)
		return nil
	}))

	// ListDigestSchedules 返回该空间全部计划（含停用）。
	allSchedules, err := s.ReadOnly().ListDigestSchedules(ctx, " crypto ")
	require.NoError(t, err)
	require.Len(t, allSchedules, 3)

	// 标记发送成功与失败；同范围 upsert 保留 last_sent_date；改 scope 时重置 last_sent_date 与 last_error；撞 scope 报 ErrConflict。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.MarkDigestScheduleError(" crypto ", " sch-space ", "webhook timeout"))
		got, err := tx.GetDigestSchedule("crypto", "sch-space")
		require.NoError(t, err)
		require.Equal(t, "webhook timeout", got.LastError)

		require.NoError(t, tx.MarkDigestScheduleSent(" crypto ", " sch-space ", "2026-12-01"))
		got, err = tx.GetDigestSchedule("crypto", "sch-space")
		require.NoError(t, err)
		require.Equal(t, "2026-12-01", got.LastSentDate)
		require.Empty(t, got.LastError)

		// 非法日期与不存在计划报错。
		require.ErrorIs(t, tx.MarkDigestScheduleSent("crypto", "sch-space", "2026/12/01"), ErrInvalidRecord)
		require.ErrorIs(t, tx.MarkDigestScheduleSent("crypto", "missing", "2026-12-01"), gorm.ErrRecordNotFound)
		require.ErrorIs(t, tx.MarkDigestScheduleError("crypto", "missing", "err"), gorm.ErrRecordNotFound)

		// 按 (space, scope_type, scope_id) 幂等更新，保留原 schedule_id 与 last_sent_date。
		updated, err := tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID:      "crypto",
			ScopeType:    DigestScopeSpace,
			ScopeID:      "PAPER",
			Enabled:      true,
			Timezone:     "Asia/Shanghai",
			SendTime:     "09:15",
			RedactAmount: true,
		})
		require.NoError(t, err)
		require.Equal(t, "sch-space", updated.ScheduleID)
		require.Equal(t, "09:15", updated.SendTime)
		require.True(t, updated.RedactAmount)
		require.Equal(t, "2026-12-01", updated.LastSentDate)

		// 按已有 ScheduleID 更新自身并改变 scope -> 清空 last_sent_date 与 last_error。
		require.NoError(t, tx.MarkDigestScheduleError("crypto", "sch-space", "old err"))
		moved, err := tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID:    "crypto",
			ScheduleID: "sch-space",
			ScopeType:  DigestScopeSpace,
			ScopeID:    "TESTNET",
			Enabled:    true,
			SendTime:   "10:00",
		})
		require.NoError(t, err)
		require.Equal(t, "TESTNET", moved.ScopeID)
		require.Empty(t, moved.LastSentDate)
		require.Empty(t, moved.LastError)

		// 修改 sch-space 的 scope 撞上已有的 sch-la -> ErrConflict。
		_, err = tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID:    "crypto",
			ScheduleID: "sch-space",
			ScopeType:  DigestScopeLogicalAccount,
			ScopeID:    "la-1",
			Enabled:    true,
		})
		require.ErrorIs(t, err, ErrConflict)
		return nil
	}))

	// 启用计划列表仅返回 enabled=1。
	enabled, err := s.ReadOnly().ListEnabledDigestSchedules(ctx)
	require.NoError(t, err)
	require.Len(t, enabled, 2)

	// 校验非法参数：时区（含 Local）、时刻（含 +8:+5 / -0:-0）、SPACE 环境名、新建空 ScheduleID、不存在目标。
	invalidCases := []DigestScheduleRecord{
		{SpaceID: "crypto", ScheduleID: "bad-1", ScopeType: DigestScopeSpace, ScopeID: "INVALID_ENV"},
		{SpaceID: "crypto", ScheduleID: "bad-2", ScopeType: DigestScopeSpace, ScopeID: "PRODUCTION", Timezone: "Mars/Phobos"},
		{SpaceID: "crypto", ScheduleID: "bad-local", ScopeType: DigestScopeSpace, ScopeID: "PRODUCTION", Timezone: "Local"},
		{SpaceID: "crypto", ScheduleID: "bad-local2", ScopeType: DigestScopeSpace, ScopeID: "PRODUCTION", Timezone: "local"},
		{SpaceID: "crypto", ScheduleID: "bad-3", ScopeType: DigestScopeSpace, ScopeID: "PRODUCTION", SendTime: "24:00"},
		{SpaceID: "crypto", ScheduleID: "bad-4", ScopeType: DigestScopeSpace, ScopeID: "PRODUCTION", SendTime: "08:60"},
		{SpaceID: "crypto", ScheduleID: "bad-plus", ScopeType: DigestScopeSpace, ScopeID: "PRODUCTION", SendTime: "+8:+5"},
		{SpaceID: "crypto", ScheduleID: "bad-minus", ScopeType: DigestScopeSpace, ScopeID: "PRODUCTION", SendTime: "-0:-0"},
		{SpaceID: "crypto", ScheduleID: "", ScopeType: DigestScopeSpace, ScopeID: "PRODUCTION"},
		{SpaceID: "crypto", ScheduleID: "bad-5", ScopeType: DigestScopeLogicalAccount, ScopeID: "missing-la"},
		{SpaceID: "crypto", ScheduleID: "bad-6", ScopeType: DigestScopeTag, ScopeID: "missing-tag"},
	}
	for _, tc := range invalidCases {
		err := s.Transaction(ctx, func(tx *Tx) error {
			_, err := tx.UpsertDigestSchedule(tc)
			return err
		})
		require.ErrorIs(t, err, ErrInvalidRecord, "case %+v", tc)
	}

	// ValidateDigestTimezone 直接拒绝带首尾空白的时区。
	require.ErrorIs(t, ValidateDigestTimezone(" UTC "), ErrInvalidRecord)

	// 删除计划与重复删除。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.DeleteDigestSchedule(" crypto ", " sch-tag "))
		require.ErrorIs(t, tx.DeleteDigestSchedule("crypto", "sch-tag"), gorm.ErrRecordNotFound)
		return nil
	}))
}
