package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPortfolioTagCRUDAndMemberHomogeneity(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-paper-usdt-1", "模拟U1", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-paper-usdt-2", "模拟U2", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-prod-usdt", "实盘U", "PRODUCTION", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-paper-usdc", "模拟USDC", "PAPER", "USDC")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.CreatePortfolioTag(PortfolioTagRecord{
			SpaceID: "crypto", TagID: "tag-1", Name: "趋势策略", Description: "CTA", Color: "#165dff",
		}))
		require.NoError(t, tx.CreatePortfolioTag(PortfolioTagRecord{
			SpaceID: "crypto", TagID: "tag-2", Name: "全天候", Color: "#00b42a",
		}))
		// 重名冲突。
		err := tx.CreatePortfolioTag(PortfolioTagRecord{SpaceID: "crypto", TagID: "tag-dup", Name: "趋势策略"})
		require.ErrorIs(t, err, ErrPortfolioTagNameTaken)
		return nil
	}))

	// ListPortfolioTags 按名称升序返回。
	tags, err := s.ReadOnly().ListPortfolioTags(ctx, " crypto ")
	require.NoError(t, err)
	require.Len(t, tags, 2)
	require.Equal(t, []string{"全天候", "趋势策略"}, []string{tags[0].Name, tags[1].Name})

	// 校验同环境同结算币成员加入成功；一个组合可属于多个标签。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.SetPortfolioTagMembers(" crypto ", " tag-1 ", []string{"la-paper-usdt-2", "la-paper-usdt-1", "la-paper-usdt-1"}))
		require.NoError(t, tx.SetPortfolioTagMembers("crypto", "tag-2", []string{"la-paper-usdt-1"}))
		return nil
	}))

	members, err := s.ReadOnly().ListPortfolioTagMembers(ctx, " crypto ", " tag-1 ")
	require.NoError(t, err)
	require.Equal(t, []string{"la-paper-usdt-1", "la-paper-usdt-2"}, members)

	tagIDsMap, err := s.ReadOnly().ListTagIDsByLogicalAccounts(ctx, "crypto", []string{"la-paper-usdt-1", "la-paper-usdt-2"})
	require.NoError(t, err)
	require.Equal(t, []string{"tag-1", "tag-2"}, tagIDsMap["la-paper-usdt-1"])
	require.Equal(t, []string{"tag-1"}, tagIDsMap["la-paper-usdt-2"])

	// 环境不同被拒绝，且原子性保证原有成员不被破坏。
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.SetPortfolioTagMembers("crypto", "tag-1", []string{"la-paper-usdt-1", "la-prod-usdt"})
	})
	require.ErrorIs(t, err, ErrPortfolioTagInhomogeneous)
	require.ErrorIs(t, err, ErrInvalidRecord)
	stillMembers, err := s.ReadOnly().ListPortfolioTagMembers(ctx, "crypto", "tag-1")
	require.NoError(t, err)
	require.Equal(t, []string{"la-paper-usdt-1", "la-paper-usdt-2"}, stillMembers)

	// 结算币不同被拒绝。
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.SetPortfolioTagMembers("crypto", "tag-1", []string{"la-paper-usdt-1", "la-paper-usdc"})
	})
	require.ErrorIs(t, err, ErrPortfolioTagInhomogeneous)

	// 成员含空串、不存在的成员组合、不存在的标签均被拒绝。
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.SetPortfolioTagMembers("crypto", "tag-1", []string{"la-paper-usdt-1", "  "})
	})
	require.ErrorIs(t, err, ErrInvalidRecord)
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.SetPortfolioTagMembers("crypto", "tag-1", []string{"missing-la"})
	})
	require.ErrorIs(t, err, ErrInvalidRecord)
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.SetPortfolioTagMembers("crypto", "missing-tag", []string{"la-paper-usdt-1"})
	})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// 清空成员（空切片）允许。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.SetPortfolioTagMembers("crypto", "tag-2", nil)
	}))
	emptyMembers, err := s.ReadOnly().ListPortfolioTagMembers(ctx, "crypto", "tag-2")
	require.NoError(t, err)
	require.Empty(t, emptyMembers)

	// UpdatePortfolioTag 重名冲突与不存在标签报错；并给 tag-1 与空间各建一条日报计划以验证删标签联动清理。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		_, err := tx.UpdatePortfolioTag("crypto", "tag-1", "全天候", "", "")
		require.ErrorIs(t, err, ErrPortfolioTagNameTaken)
		_, err = tx.UpdatePortfolioTag("crypto", "missing-tag", "新名", "", "")
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)

		updated, err := tx.UpdatePortfolioTag("crypto", "tag-1", "趋势主组", "新版", "#ff7d00")
		require.NoError(t, err)
		require.Equal(t, "趋势主组", updated.Name)
		require.Equal(t, "新版", updated.Description)

		_, err = tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID: "crypto", ScheduleID: "sch-tag-1", ScopeType: DigestScopeTag, ScopeID: "tag-1", Enabled: true,
		})
		require.NoError(t, err)
		_, err = tx.UpsertDigestSchedule(DigestScheduleRecord{
			SpaceID: "crypto", ScheduleID: "sch-space", ScopeType: DigestScopeSpace, ScopeID: "PAPER", Enabled: true,
		})
		require.NoError(t, err)

		require.NoError(t, tx.DeletePortfolioTag(" crypto ", " tag-1 "))
		require.ErrorIs(t, tx.DeletePortfolioTag("crypto", "tag-1"), gorm.ErrRecordNotFound)
		return nil
	}))

	// 删除 tag-1 后，其成员和对应的 TAG 日报计划均已清理，但 SPACE 日报计划完好。
	bySpace, err := s.ReadOnly().ListPortfolioTagMembersBySpace(ctx, "crypto")
	require.NoError(t, err)
	require.Empty(t, bySpace["tag-1"])
	_, err = s.ReadOnly().GetDigestSchedule(ctx, "crypto", "sch-tag-1")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	kept, err := s.ReadOnly().GetDigestSchedule(ctx, "crypto", "sch-space")
	require.NoError(t, err)
	require.Equal(t, "sch-space", kept.ScheduleID)
}
