package cashflow

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func openCashflowFixture(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	ctx := context.Background()
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1", Name: "账号一",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED",
		}))
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合一",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-2", Name: "组合二",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreatePortfolioTag(store.PortfolioTagRecord{
			SpaceID: "crypto", TagID: "tag-1", Name: "标签一",
		}))
		require.NoError(t, tx.CreatePortfolioTag(store.PortfolioTagRecord{
			SpaceID: "crypto", TagID: "tag-empty", Name: "空标签",
		}))
		return tx.SetPortfolioTagMembers("crypto", "tag-1", []string{"la-1", "la-2"})
	}))

	fixedNow := time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC)
	svc := &Service{
		Store: s,
		Now:   func() time.Time { return fixedNow },
	}
	return svc, s
}

func TestCashflowServiceCreateListAndUpdate(t *testing.T) {
	ctx := context.Background()
	svc, s := openCashflowFixture(t)

	// 手工补录：默认结算币、默认数量=折算值；发生时间必填。
	cf1, err := svc.CreateManual(ctx, CreateManualCommand{
		SpaceID:          "crypto",
		LogicalAccountID: "la-1",
		TradingAccountID: "ta-1",
		Value:            "1500.5",
		OccurredAt:       time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC).UnixMilli(),
		Note:             "手工入金",
	})
	require.NoError(t, err)
	require.Equal(t, store.CashflowSourceManual, cf1.Source)
	require.Equal(t, store.ValuationManualInput, cf1.ValuationSource)
	require.Equal(t, store.CashflowStatusConfirmed, cf1.Status)
	require.Equal(t, "USDT", cf1.Asset)
	require.Equal(t, "1500.5", cf1.Amount)
	require.Equal(t, "1500.5", cf1.Value)
	require.Equal(t, time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC).UnixMilli(), cf1.OccurredAt)

	// 非结算币手工补录：必须提供同方向资产数量。
	cf2, err := svc.CreateManual(ctx, CreateManualCommand{
		SpaceID:          "crypto",
		LogicalAccountID: "la-2",
		Asset:            "btc",
		Amount:           "-0.1",
		Value:            "-9000",
		OccurredAt:       time.Date(2026, 12, 1, 9, 55, 0, 0, time.UTC).UnixMilli(),
		Note:             "提币 BTC",
	})
	require.NoError(t, err)
	require.Equal(t, "BTC", cf2.Asset)
	require.Equal(t, "-0.1", cf2.Amount)
	require.Equal(t, "-9000", cf2.Value)

	// 校验负面输入：零金额、异号、非结算币缺数量、不存在的组合/执行账户、负时间。
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "la-1", Value: "0"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "la-1", Asset: "BTC", Value: "100"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "la-1", Asset: "BTC", Amount: "1", Value: "-100"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "la-1", Asset: "USDT", Amount: "100", Value: "500"})
	require.ErrorIs(t, err, store.ErrInvalidRecord, "结算币现金流数量与折算金额不一致必须被拒绝")
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "missing", Value: "10"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "missing", Value: "10"})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "la-1", Value: "10", OccurredAt: -1})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "la-1", Value: "10"})
	require.ErrorIs(t, err, store.ErrInvalidRecord, "不填发生时间要拒绝")
	future := time.Date(2026, 12, 1, 10, 2, 0, 0, time.UTC).UnixMilli()
	_, err = svc.CreateManual(ctx, CreateManualCommand{SpaceID: "crypto", LogicalAccountID: "la-1", Value: "10", OccurredAt: future})
	require.ErrorIs(t, err, store.ErrInvalidRecord, "发生时间晚于当前时刻要拒绝")

	// 按组合与按标签列出（倒序）。
	byLogical, err := svc.List(ctx, ListQuery{SpaceID: "crypto", LogicalAccountID: "la-1"})
	require.NoError(t, err)
	require.Len(t, byLogical, 1)
	require.Equal(t, cf1.CashflowID, byLogical[0].CashflowID)

	byTag, err := svc.List(ctx, ListQuery{SpaceID: "crypto", TagID: "tag-1"})
	require.NoError(t, err)
	require.Len(t, byTag, 2)
	require.Equal(t, []string{cf1.CashflowID, cf2.CashflowID}, []string{byTag[0].CashflowID, byTag[1].CashflowID})

	// 空标签返回空列表，不报错；不存在的标签报错。
	emptyTag, err := svc.List(ctx, ListQuery{SpaceID: "crypto", TagID: "tag-empty"})
	require.NoError(t, err)
	require.Empty(t, emptyTag)
	_, err = svc.List(ctx, ListQuery{SpaceID: "crypto", TagID: "missing-tag"})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// logical_account_id 与 tag_id 同时提供、都为空、负时间/负条数、反转时间窗或非法状态均报错。
	_, err = svc.List(ctx, ListQuery{SpaceID: "crypto"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.List(ctx, ListQuery{SpaceID: "crypto", LogicalAccountID: "la-1", TagID: "tag-1"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.List(ctx, ListQuery{SpaceID: "crypto", LogicalAccountID: "la-1", FromMS: -1})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.List(ctx, ListQuery{SpaceID: "crypto", LogicalAccountID: "la-1", Limit: -1})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.List(ctx, ListQuery{SpaceID: "crypto", LogicalAccountID: "la-1", FromMS: 200, ToMS: 100})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.List(ctx, ListQuery{SpaceID: "crypto", TagID: "tag-empty", Status: "INVALID"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)

	// 按标签 + Limit 截断筛选。
	limited, err := svc.List(ctx, ListQuery{SpaceID: "crypto", TagID: "tag-1", Limit: 1})
	require.NoError(t, err)
	require.Len(t, limited, 1)
	require.Equal(t, cf1.CashflowID, limited[0].CashflowID)

	// Status 与 Note 都为 nil 时拒绝。
	_, err = svc.Update(ctx, UpdateCommand{SpaceID: "crypto", CashflowID: cf1.CashflowID})
	require.ErrorIs(t, err, store.ErrInvalidRecord)

	// 仅改备注；CONFIRMED -> PENDING_REVIEW 拒绝；CONFIRMED -> IGNORED 允许；IGNORED -> CONFIRMED 允许；PENDING_REVIEW -> CONFIRMED / IGNORED 允许。
	ignored := store.CashflowStatusIgnored
	confirmed := store.CashflowStatusConfirmed
	pending := store.CashflowStatusPendingReview
	noteOnly := "仅修改备注"
	updatedNote, err := svc.Update(ctx, UpdateCommand{SpaceID: "crypto", CashflowID: cf1.CashflowID, Note: &noteOnly})
	require.NoError(t, err)
	require.Equal(t, "仅修改备注", updatedNote.Note)
	require.Equal(t, store.CashflowStatusConfirmed, updatedNote.Status)

	_, err = svc.Update(ctx, UpdateCommand{SpaceID: "crypto", CashflowID: cf1.CashflowID, Status: &pending})
	require.ErrorIs(t, err, store.ErrInvalidRecord)

	note := "录入错误已忽略"
	updated, err := svc.Update(ctx, UpdateCommand{SpaceID: "crypto", CashflowID: cf1.CashflowID, Status: &ignored, Note: &note})
	require.NoError(t, err)
	require.Equal(t, store.CashflowStatusIgnored, updated.Status)
	require.Equal(t, "录入错误已忽略", updated.Note)

	restored, err := svc.Update(ctx, UpdateCommand{SpaceID: "crypto", CashflowID: cf1.CashflowID, Status: &confirmed})
	require.NoError(t, err)
	require.Equal(t, store.CashflowStatusConfirmed, restored.Status)

	// 写入两条待核对现金流，分别确认和忽略。
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-pending-1", LogicalAccountID: "la-1",
			Source: store.CashflowSourceJumpSuspect, Asset: "USDT", Amount: "500", Value: "500",
			ValuationSource: store.ValuationSnapshot, OccurredAt: 1_700_000_000_000, Status: store.CashflowStatusPendingReview,
		}))
		return tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-pending-2", LogicalAccountID: "la-1",
			Source: store.CashflowSourceJumpSuspect, Asset: "USDT", Amount: "200", Value: "200",
			ValuationSource: store.ValuationSnapshot, OccurredAt: 1_700_000_001_000, Status: store.CashflowStatusPendingReview,
		})
	}))
	confirmedRec, err := svc.Update(ctx, UpdateCommand{SpaceID: "crypto", CashflowID: "cf-pending-1", Status: &confirmed})
	require.NoError(t, err)
	require.Equal(t, store.CashflowStatusConfirmed, confirmedRec.Status)
	ignoredRec, err := svc.Update(ctx, UpdateCommand{SpaceID: "crypto", CashflowID: "cf-pending-2", Status: &ignored})
	require.NoError(t, err)
	require.Equal(t, store.CashflowStatusIgnored, ignoredRec.Status)
}
