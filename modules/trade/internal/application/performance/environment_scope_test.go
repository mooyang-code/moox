package performance

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// 按环境汇总：同一环境、同一结算币的组合合在一起算净值；环境里有多种结算币时要指定结算币。
func TestGetPerformanceEnvironmentScope(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	dayMS := int64(24 * time.Hour / time.Millisecond)
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		for _, la := range []struct{ id, env, asset string }{
			{"la-1", "PAPER", "USDT"}, {"la-2", "PAPER", "USDT"}, {"la-3", "PRODUCTION", "USDT"},
		} {
			require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
				SpaceID: "crypto", LogicalAccountID: la.id, Name: la.id, Environment: la.env, SettlementAsset: la.asset, PauseReason: "测试",
			}))
			require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
				SpaceID: "crypto", CashflowID: "cf-" + la.id, LogicalAccountID: la.id,
				Source: store.CashflowSourceMemberJoin, Asset: "USDT", Amount: "1000", Value: "1000",
				ValuationSource: store.ValuationSnapshot, OccurredAt: base + 1000, Status: store.CashflowStatusConfirmed,
			}))
			for i, eq := range []string{"1000", "1100"} {
				ts := base + int64(i)*dayMS
				require.NoError(t, tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
					SpaceID: "crypto", LogicalAccountID: la.id, BucketTime: ts, Equity: eq, AvailableFunds: eq, UsedMargin: "0", SourceTime: ts,
				}))
			}
		}
		return nil
	}))
	svc := &Service{Store: s}

	res, err := svc.GetPerformance(ctx, Query{SpaceID: "crypto", Environment: "PAPER"})
	require.NoError(t, err)
	require.Equal(t, "USDT", res.SettlementAsset)
	require.Equal(t, "PAPER", res.Environment)
	require.Equal(t, "2200", res.CurrentEquity.String())
	require.Equal(t, "1.1", res.CurrentNAV.String())

	_, err = svc.GetPerformance(ctx, Query{SpaceID: "crypto", Environment: "PAPER", LogicalAccountID: "la-1"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)

	// 环境里没有组合：返回空结果，不报错。
	empty, err := svc.GetPerformance(ctx, Query{SpaceID: "crypto", Environment: "TESTNET"})
	require.NoError(t, err)
	require.Nil(t, empty.CurrentNAV)

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-4", Name: "la-4", Environment: "PAPER", SettlementAsset: "USDC", PauseReason: "测试",
		})
	}))
	_, err = svc.GetPerformance(ctx, Query{SpaceID: "crypto", Environment: "PAPER"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	usdt, err := svc.GetPerformance(ctx, Query{SpaceID: "crypto", Environment: "PAPER", SettlementAsset: "usdt"})
	require.NoError(t, err)
	require.Equal(t, "2200", usdt.CurrentEquity.String())
}

// 列表摘要带最近的收盘净值走势与当前回撤。
func TestBatchLogicalSummariesSparklineAndDrawdown(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	dayMS := int64(24 * time.Hour / time.Millisecond)
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "la-1", Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-1", LogicalAccountID: "la-1",
			Source: store.CashflowSourceMemberJoin, Asset: "USDT", Amount: "1000", Value: "1000",
			ValuationSource: store.ValuationSnapshot, OccurredAt: base + 1000, Status: store.CashflowStatusConfirmed,
		}))
		// 40 天：前 20 天涨到 1200，之后跌回 960。
		for i := 0; i < 40; i++ {
			eq := 1000 + 10*i
			if i >= 20 {
				eq = 1200 - 12*(i-20)
			}
			ts := base + int64(i)*dayMS
			v := formatTestFloat(float64(eq))
			require.NoError(t, tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
				SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: ts, Equity: v, AvailableFunds: v, UsedMargin: "0", SourceTime: ts,
			}))
		}
		return nil
	}))
	got, err := (&Service{Store: s}).BatchLogicalSummaries(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	item := got["la-1"]
	require.Len(t, item.NavSparkline, 30)
	require.InDelta(t, 0.972, item.NavSparkline[29], 1e-9)
	require.NotNil(t, item.CurrentDrawdown)
	require.InDelta(t, 1-0.972/1.2, *item.CurrentDrawdown, 1e-9)
}
