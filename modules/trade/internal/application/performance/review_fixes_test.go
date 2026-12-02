package performance

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// 建仓首日就亏损：指标以（建仓时刻，净值 1）为起点，首日的回撤和收益不能丢。
func TestInceptionMetricsCountsFirstDayFromBaseNAV(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 5, 0, 0, time.UTC).UnixMilli()
	dayMS := int64(24 * time.Hour / time.Millisecond)
	series := ComputeNAVSeries(
		[]EquitySample{
			{BucketTime: base, Equity: d("10000")},
			{BucketTime: base + 3_600_000, Equity: d("8000")},
			{BucketTime: base + dayMS, Equity: d("8000")},
			{BucketTime: base + 2*dayMS, Equity: d("8000")},
		},
		[]CashflowSample{{OccurredAt: base + 1000, Value: d("10000")}},
	)
	m, underwater := InceptionMetrics(series, "crypto")
	require.InDelta(t, 0.2, m.MaxDrawdown, 1e-9)
	require.InDelta(t, 0.2, m.CurrentDrawdown, 1e-9)
	require.Equal(t, base, m.MaxDrawdownPeakAt)
	// 合成的起点不算交易日，也不出现在水下回撤序列里；首日收益算一个日收益样本。
	require.Equal(t, int32(3), m.TradingDays)
	require.Equal(t, int32(3), m.DailyReturnSamples)
	require.Equal(t, int32(1), m.LossDays)
	require.Len(t, underwater, 3)
	require.InDelta(t, -0.2, underwater[0].Drawdown, 1e-9)

	// 建仓点是口径重置（没有初始入账）时没有可信的初始净值，退回以首日收盘为起点。
	noBase := ComputeNAVSeries([]EquitySample{
		{BucketTime: base, Equity: d("10000")},
		{BucketTime: base + 3_600_000, Equity: d("8000")},
		{BucketTime: base + dayMS, Equity: d("8000")},
	}, nil)
	require.True(t, noBase[0].Reset)
	m2, uw2 := InceptionMetrics(noBase, "crypto")
	require.Zero(t, m2.MaxDrawdown)
	require.Equal(t, int32(2), m2.TradingDays)
	require.Len(t, uw2, 2)
}

func TestEvaluateAccountsMetricsUseFullHistoryAndSkipStaleMemberCashflows(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	dayMS := int64(24 * time.Hour / time.Millisecond)
	point := func(tx *store.Tx, id string, ts int64, eq string) {
		require.NoError(t, tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: id, BucketTime: ts,
			Equity: eq, AvailableFunds: eq, UsedMargin: "0", SourceTime: ts,
		}))
	}
	cashflow := func(tx *store.Tx, cfID, id, source, value string, at int64) {
		require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: cfID, LogicalAccountID: id,
			Source: source, Asset: "USDT", Amount: value, Value: value,
			ValuationSource: store.ValuationSnapshot, OccurredAt: at, Status: store.CashflowStatusConfirmed,
		}))
	}
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		for _, id := range []string{"la-1", "la-2"} {
			require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
				SpaceID: "crypto", LogicalAccountID: id, Name: id, Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
			}))
		}
		require.NoError(t, tx.CreatePortfolioTag(store.PortfolioTagRecord{SpaceID: "crypto", TagID: "tag-1", Name: "标签一"}))
		require.NoError(t, tx.SetPortfolioTagMembers("crypto", "tag-1", []string{"la-1", "la-2"}))

		// la-1：第 2 天涨到 12000，第 3 天跌到 9000，距历史高点回撤 25%。
		cashflow(tx, "cf-1", "la-1", store.CashflowSourceMemberJoin, "10000", base+1000)
		point(tx, "la-1", base, "10000")
		point(tx, "la-1", base+dayMS, "12000")
		point(tx, "la-1", base+2*dayMS, "9000")

		// la-2：只有第 1 天的点（之后未就绪、停止更新），第 2 天才补录了一笔入金。
		cashflow(tx, "cf-2", "la-2", store.CashflowSourceMemberJoin, "5000", base+1000)
		point(tx, "la-2", base, "5000")
		cashflow(tx, "cf-3", "la-2", store.CashflowSourceManual, "3000", base+dayMS+1000)
		return nil
	}))
	svc := &Service{Store: s, DrawdownWarningThreshold: 0.15}

	// 只看最后一天：曲线只有一个点，但回撤与超阈值仍按全历史算。
	res, err := svc.GetPerformance(ctx, Query{SpaceID: "crypto", LogicalAccountID: "la-1", StartTime: base + 2*dayMS})
	require.NoError(t, err)
	require.Len(t, res.Curve, 1)
	require.InDelta(t, 0.25, res.Metrics.MaxDrawdown, 1e-9)
	require.InDelta(t, 0.25, res.Metrics.CurrentDrawdown, 1e-9)
	require.True(t, res.DrawdownExceedsThreshold)
	require.Equal(t, int32(3), res.Metrics.TradingDays)
	// 水下回撤序列按窗口截取，数值仍相对历史高点。
	require.Len(t, res.Underwater, 1)
	require.InDelta(t, -0.25, res.Underwater[0].Drawdown, 1e-9)

	// 标签：la-2 停止更新后才发生的入金还没反映在它的权益里，不计入，也不出现在返回的现金流里。
	tagRes, err := svc.GetPerformance(ctx, Query{SpaceID: "crypto", TagID: "tag-1"})
	require.NoError(t, err)
	require.Len(t, tagRes.Cashflows, 2)
	// 合计权益 15000 -> 17000 -> 14000，没有额外发份额：净值 14000 / 15000。
	require.Equal(t, "14000", tagRes.CurrentEquity.String())
	require.InDelta(t, 14000.0/15000.0, tagRes.CurrentNAV.Float64(), 1e-12)
}
