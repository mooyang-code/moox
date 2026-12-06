package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// 同一分钟桶后写覆盖：来源时间更早也照样覆盖（来源时间只是记录，不参与取舍）。
func TestUpsertLogicalAccountEquityPointOverwritesBucket(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	seedPortfolioLogicalAccount(t, s, "space", "la-1", "组合一", "PAPER", "USDT")
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "space", LogicalAccountID: "la-1", BucketTime: 60_000,
			Equity: "100", AvailableFunds: "90", UsedMargin: "10", SourceTime: 200,
		})
	}))
	require.NoError(t, s.Transaction(ctx, func(tx *Tx) error {
		return tx.UpsertLogicalAccountEquityPoint(EquityPointRecord{
			SpaceID: "space", LogicalAccountID: "la-1", BucketTime: 60_000,
			Equity: "1", AvailableFunds: "1", UsedMargin: "0", SourceTime: 100,
		})
	}))
	points, err := s.ListLogicalAccountEquityPoints(ctx, "space", "la-1", 0, 0)
	require.NoError(t, err)
	require.Len(t, points, 1)
	require.Equal(t, "1", points[0].Equity)
	require.Equal(t, int64(100), points[0].SourceTime)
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
