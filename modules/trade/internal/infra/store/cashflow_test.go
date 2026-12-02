package store

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func seedPortfolioLogicalAccount(t *testing.T, s *Store, spaceID, id, name, env, asset string) {
	t.Helper()
	require.NoError(t, s.Transaction(context.Background(), func(tx *Tx) error {
		return tx.CreateLogicalAccount(LogicalAccountRecord{
			SpaceID:          spaceID,
			LogicalAccountID: id,
			Name:             name,
			Environment:      env,
			SettlementAsset:  asset,
			PauseReason:      "测试",
		})
	}))
}

func TestCashflowCRUDStatusTransitionsAndQueries(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-2", "组合二", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "stockcn", "la-1", "A股组合一", "PAPER", "CNY")

	// 插入多笔现金流（包含手工、成员加入、交易所去重、待核对与另一空间数据）。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID:          " crypto ",
			CashflowID:       " cf-1 ",
			LogicalAccountID: " la-1 ",
			TradingAccountID: "ta-1",
			Source:           CashflowSourceMemberJoin,
			Asset:            "usdt",
			Amount:           "10000.5000",
			Value:            "10000.5000",
			ValuationSource:  ValuationSnapshot,
			OccurredAt:       1_700_000_060_000,
			Note:             "初始入组",
		}))
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID:          "crypto",
			CashflowID:       "cf-2",
			LogicalAccountID: "la-1",
			Source:           CashflowSourceManual,
			Asset:            "USDT",
			Amount:           "-2000",
			Value:            "-2000",
			ValuationSource:  ValuationManualInput,
			OccurredAt:       1_700_000_120_000,
			Status:           CashflowStatusPendingReview,
			Note:             "待确认出金",
		}))
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID:          "crypto",
			CashflowID:       "cf-pending-ignore",
			LogicalAccountID: "la-1",
			Source:           CashflowSourceJumpSuspect,
			Asset:            "USDT",
			Amount:           "300",
			Value:            "300",
			ValuationSource:  ValuationSnapshot,
			OccurredAt:       1_700_000_125_000,
			Status:           CashflowStatusPendingReview,
		}))
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID:          "crypto",
			CashflowID:       "cf-3",
			LogicalAccountID: "la-2",
			TradingAccountID: "ta-2",
			Source:           CashflowSourceExchangeDeposit,
			Asset:            "USDT",
			Amount:           "500",
			Value:            "500",
			ValuationSource:  ValuationSettlementParity,
			ExchangeRefID:    "ex-ref-1",
			OccurredAt:       1_700_000_090_000,
			Status:           CashflowStatusConfirmed,
		}))
		// 另一空间同逻辑账户 ID，用于验证跨空间隔离。
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID:          "stockcn",
			CashflowID:       "cf-cn-1",
			LogicalAccountID: "la-1",
			Source:           CashflowSourceManual,
			Asset:            "CNY",
			Amount:           "50000",
			Value:            "50000",
			ValuationSource:  ValuationManualInput,
			OccurredAt:       1_700_000_095_000,
			Status:           CashflowStatusPendingReview,
		}))
		return nil
	}))

	// 规范化与带首尾空白读取一致。
	got1, err := s.ReadOnly().GetCashflow(ctx, " crypto ", " cf-1 ")
	require.NoError(t, err)
	require.Equal(t, "USDT", got1.Asset)
	require.Equal(t, "10000.5", got1.Amount)
	require.Equal(t, "10000.5", got1.Value)
	require.Equal(t, CashflowStatusConfirmed, got1.Status)

	// 主键冲突、交易所流水号冲突、外键不存在、非法数值均报错。
	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-1", LogicalAccountID: "la-1",
			Source: CashflowSourceManual, Asset: "USDT", Amount: "1", Value: "1",
			ValuationSource: ValuationManualInput, OccurredAt: 1_700_000_090_000,
		})
	})
	require.ErrorIs(t, err, ErrConflict)

	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-dup", LogicalAccountID: "la-2", TradingAccountID: "ta-2",
			Source: CashflowSourceExchangeDeposit, Asset: "USDT", Amount: "500", Value: "500",
			ValuationSource: ValuationSettlementParity, ExchangeRefID: "ex-ref-1", OccurredAt: 1_700_000_090_000,
		})
	})
	require.ErrorIs(t, err, ErrConflict)

	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-fk", LogicalAccountID: "missing-la",
			Source: CashflowSourceManual, Asset: "USDT", Amount: "1", Value: "1",
			ValuationSource: ValuationManualInput, OccurredAt: 1000,
		})
	})
	require.Error(t, err)

	err = s.Transaction(ctx, func(tx *Tx) error {
		return tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-bad", LogicalAccountID: "la-1",
			Source: CashflowSourceManual, Asset: "USDT", Amount: "not-a-num", Value: "1",
			ValuationSource: ValuationManualInput, OccurredAt: 1000,
		})
	})
	require.ErrorIs(t, err, ErrInvalidRecord)

	// 待核对计数：跨空间隔离。
	counts, err := s.ReadOnly().CountPendingCashflowsByLogicalAccounts(ctx, "crypto", []string{"la-1", "la-2"})
	require.NoError(t, err)
	require.Equal(t, int64(2), counts["la-1"])
	require.Equal(t, int64(0), counts["la-2"])

	confirmed, err := s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1", "la-2"})
	require.NoError(t, err)
	require.Len(t, confirmed, 2)
	require.Equal(t, []string{"cf-1", "cf-3"}, []string{confirmed[0].CashflowID, confirmed[1].CashflowID})

	// 空组合切片、纯空白组合切片、非法状态筛选。
	emptyList, err := s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", nil)
	require.NoError(t, err)
	require.Empty(t, emptyList)
	blankIDs, err := s.ReadOnly().ListCashflows(ctx, CashflowListQuery{SpaceID: "crypto", LogicalAccountIDs: []string{"  ", ""}})
	require.NoError(t, err)
	require.Empty(t, blankIDs)
	_, err = s.ReadOnly().ListCashflows(ctx, CashflowListQuery{SpaceID: "crypto", LogicalAccountIDs: []string{"la-1"}, Status: "INVALID"})
	require.ErrorIs(t, err, ErrInvalidRecord)
	_, err = s.ReadOnly().ListCashflows(ctx, CashflowListQuery{SpaceID: "crypto", LogicalAccountIDs: nil, Status: "INVALID"})
	require.ErrorIs(t, err, ErrInvalidRecord)

	// 状态流转全矩阵测试。
	confirmedStatus := CashflowStatusConfirmed
	ignoredStatus := CashflowStatusIgnored
	pendingStatus := CashflowStatusPendingReview
	noteUpdated := "已核实"
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		// PENDING_REVIEW -> IGNORED 允许。
		ign, err := tx.UpdateCashflow("crypto", "cf-pending-ignore", &ignoredStatus, nil)
		require.NoError(t, err)
		require.Equal(t, CashflowStatusIgnored, ign.Status)

		// PENDING_REVIEW -> CONFIRMED 允许，随后 CONFIRMED -> PENDING_REVIEW 拒绝。
		updated, err := tx.UpdateCashflow(" crypto ", " cf-2 ", &confirmedStatus, &noteUpdated)
		require.NoError(t, err)
		require.Equal(t, CashflowStatusConfirmed, updated.Status)
		require.Equal(t, "已核实", updated.Note)
		_, err = tx.UpdateCashflow("crypto", "cf-2", &pendingStatus, nil)
		require.ErrorIs(t, err, ErrInvalidRecord)

		// CONFIRMED -> IGNORED 允许；IGNORED 不能回到 PENDING_REVIEW，但可以改回 CONFIRMED（误点忽略后要能恢复）。
		updated, err = tx.UpdateCashflow("crypto", "cf-2", &ignoredStatus, nil)
		require.NoError(t, err)
		require.Equal(t, CashflowStatusIgnored, updated.Status)
		_, err = tx.UpdateCashflow("crypto", "cf-2", &pendingStatus, nil)
		require.ErrorIs(t, err, ErrInvalidRecord)
		updated, err = tx.UpdateCashflow("crypto", "cf-2", &confirmedStatus, nil)
		require.NoError(t, err)
		require.Equal(t, CashflowStatusConfirmed, updated.Status)
		updated, err = tx.UpdateCashflow("crypto", "cf-2", &ignoredStatus, nil)
		require.NoError(t, err)
		require.Equal(t, CashflowStatusIgnored, updated.Status)

		// 仅改备注允许。
		note2 := "误报已忽略"
		updated, err = tx.UpdateCashflow("crypto", "cf-2", nil, &note2)
		require.NoError(t, err)
		require.Equal(t, "误报已忽略", updated.Note)

		_, err = tx.UpdateCashflow("crypto", "missing", nil, &note2)
		require.True(t, errors.Is(err, gorm.ErrRecordNotFound))
		return nil
	}))

	// 按时间窗、倒序与 Limit 筛选。
	descList, err := s.ReadOnly().ListCashflows(ctx, CashflowListQuery{
		SpaceID:           "crypto",
		LogicalAccountIDs: []string{"la-1", "la-2"},
		FromMS:            1_700_000_080_000,
		ToMS:              1_700_000_130_000,
		OrderDesc:         true,
		Limit:             2,
	})
	require.NoError(t, err)
	require.Len(t, descList, 2)
	require.Equal(t, []string{"cf-pending-ignore", "cf-2"}, []string{descList[0].CashflowID, descList[1].CashflowID})
}

func TestCashflowAndTagChunkedQueriesExceeding500IDs(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	const totalAccounts = inClauseChunkSize + 5
	ids := make([]string, 0, totalAccounts)

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.CreatePortfolioTag(PortfolioTagRecord{SpaceID: "crypto", TagID: "tag-big", Name: "大标签"}))
		for i := 0; i < totalAccounts; i++ {
			id := fmt.Sprintf("la-%04d", i)
			ids = append(ids, id)
			require.NoError(t, tx.CreateLogicalAccount(LogicalAccountRecord{
				SpaceID: "crypto", LogicalAccountID: id, Name: id, Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
			}))
		}
		require.NoError(t, tx.SetPortfolioTagMembers("crypto", "tag-big", ids))

		// 在第 1 块与第 2 块各写入时间戳交错及同毫秒的现金流。
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-b", LogicalAccountID: ids[0],
			Source: CashflowSourceManual, Asset: "USDT", Amount: "10", Value: "10",
			ValuationSource: ValuationManualInput, OccurredAt: 2000, Status: CashflowStatusPendingReview,
		}))
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-a", LogicalAccountID: ids[totalAccounts-1],
			Source: CashflowSourceManual, Asset: "USDT", Amount: "20", Value: "20",
			ValuationSource: ValuationManualInput, OccurredAt: 2000, Status: CashflowStatusPendingReview,
		}))
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-c", LogicalAccountID: ids[totalAccounts-2],
			Source: CashflowSourceManual, Asset: "USDT", Amount: "30", Value: "30",
			ValuationSource: ValuationManualInput, OccurredAt: 1000, Status: CashflowStatusConfirmed,
		}))
		require.NoError(t, tx.InsertCashflow(CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-d", LogicalAccountID: ids[1],
			Source: CashflowSourceManual, Asset: "USDT", Amount: "40", Value: "40",
			ValuationSource: ValuationManualInput, OccurredAt: 3000, Status: CashflowStatusConfirmed,
		}))
		return nil
	}))

	// 升序合并排序 + 同毫秒按 CashflowID 打破平局 + Limit 截断。
	asc, err := s.ReadOnly().ListCashflows(ctx, CashflowListQuery{SpaceID: "crypto", LogicalAccountIDs: ids, Limit: 3})
	require.NoError(t, err)
	require.Equal(t, []string{"cf-c", "cf-a", "cf-b"}, []string{asc[0].CashflowID, asc[1].CashflowID, asc[2].CashflowID})

	// 降序合并排序 + Limit 截断。
	desc, err := s.ReadOnly().ListCashflows(ctx, CashflowListQuery{SpaceID: "crypto", LogicalAccountIDs: ids, OrderDesc: true, Limit: 3})
	require.NoError(t, err)
	require.Equal(t, []string{"cf-d", "cf-b", "cf-a"}, []string{desc[0].CashflowID, desc[1].CashflowID, desc[2].CashflowID})

	// 分块统计待核对现金流与反查标签 ID。
	pending, err := s.ReadOnly().CountPendingCashflowsByLogicalAccounts(ctx, "crypto", ids)
	require.NoError(t, err)
	require.Equal(t, int64(1), pending[ids[0]])
	require.Equal(t, int64(1), pending[ids[totalAccounts-1]])

	tagMap, err := s.ReadOnly().ListTagIDsByLogicalAccounts(ctx, "crypto", ids)
	require.NoError(t, err)
	require.Len(t, tagMap, totalAccounts)
	require.Equal(t, []string{"tag-big"}, tagMap[ids[totalAccounts-1]])
}
