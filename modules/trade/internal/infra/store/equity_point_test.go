package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpsertAccountEquityPointRejectsOlderSource(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		if err := tx.CreateTradingAccount(TradingAccountRecord{
			SpaceID: "space", TradingAccountID: "account", Name: "Paper",
			Exchange: "binance", Markets: []string{"spot"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED",
		}); err != nil {
			return err
		}
		return tx.UpsertAccountEquityPoint(EquityPointRecord{
			SpaceID: "space", TradingAccountID: "account", BucketTime: 60_000,
			Equity: "100", AvailableFunds: "90", UsedMargin: "10", SourceTime: 200,
		})
	}))
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpsertAccountEquityPoint(EquityPointRecord{
			SpaceID: "space", TradingAccountID: "account", BucketTime: 60_000,
			Equity: "1", AvailableFunds: "1", UsedMargin: "0", SourceTime: 100,
		})
	}))
	points, err := s.ListAccountEquityPoints(ctx, "space", "account", 0, 0)
	require.NoError(t, err)
	require.Len(t, points, 1)
	require.Equal(t, "100", points[0].Equity)
}

func TestListLogicalAccountEquityPointsBatch(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")
	seedPortfolioLogicalAccount(t, s, "crypto", "la-2", "组合二", "PAPER", "USDT")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		require.NoError(t, tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: 60_000,
			Equity: "100", AvailableFunds: "100", UsedMargin: "0", SourceTime: 60_000,
		}))
		require.NoError(t, tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: 120_000,
			Equity: "110", AvailableFunds: "110", UsedMargin: "0", SourceTime: 120_000,
		}))
		require.NoError(t, tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: 180_000,
			Equity: "120", AvailableFunds: "120", UsedMargin: "0", SourceTime: 180_000,
		}))
		require.NoError(t, tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-2", BucketTime: 120_000,
			Equity: "200", AvailableFunds: "200", UsedMargin: "0", SourceTime: 120_000,
		}))
		return nil
	}))

	// 窗口过滤 + 重复 ID 去重 + 首尾空白规范化。
	batch, err := s.ReadOnly().ListLogicalAccountEquityPointsBatch(ctx, " crypto ", []string{"la-1", "la-2", "la-1", " "}, 60_000, 120_000)
	require.NoError(t, err)
	require.Len(t, batch["la-1"], 2)
	require.Equal(t, []string{"100", "110"}, []string{batch["la-1"][0].Equity, batch["la-1"][1].Equity})
	require.Len(t, batch["la-2"], 1)
	require.Equal(t, "200", batch["la-2"][0].Equity)

	// 全历史查询（from=0, to=0）。
	allBatch, err := s.ReadOnly().ListLogicalAccountEquityPointsBatch(ctx, "crypto", []string{"la-1"}, 0, 0)
	require.NoError(t, err)
	require.Len(t, allBatch["la-1"], 3)

	// 空切片与纯空白切片直接返回空 map。
	empty1, err := s.ReadOnly().ListLogicalAccountEquityPointsBatch(ctx, "crypto", nil, 0, 0)
	require.NoError(t, err)
	require.Empty(t, empty1)
	empty2, err := s.ReadOnly().ListLogicalAccountEquityPointsBatch(ctx, "crypto", []string{"  ", ""}, 0, 0)
	require.NoError(t, err)
	require.Empty(t, empty2)
}

func TestForceUpsertLogicalAccountEquityPointOverwritesNewerSourceTime(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	seedPortfolioLogicalAccount(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT")

	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: 60_000,
			Equity: "10000", AvailableFunds: "10000", UsedMargin: "0", SourceTime: 90_000,
		})
	}))
	// 普通 Upsert 遇到更旧 SourceTime 时拒绝覆写。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: 60_000,
			Equity: "1", AvailableFunds: "1", UsedMargin: "0", SourceTime: 70_000,
		})
	}))
	pt, err := s.LatestLogicalAccountEquityPoint(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Equal(t, "10000", pt.Equity)

	// ForceUpsert 在更旧 SourceTime 下仍必须强制覆盖（用于结构性变更刷新同桶权益点）。
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.ForceUpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: 60_000,
			Equity: "15000", AvailableFunds: "15000", UsedMargin: "0", SourceTime: 70_000,
		})
	}))
	pt, err = s.LatestLogicalAccountEquityPoint(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Equal(t, "15000", pt.Equity)
	require.Equal(t, int64(70_000), pt.SourceTime)
}
