package rpc

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	cashflowapp "github.com/mooyang-code/moox/modules/trade/internal/application/cashflow"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

func TestPortfolioPerformanceAndCashflowRPCs(t *testing.T) {
	ctx := spacecontext.WithSpaceID(context.Background(), "crypto")
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	base := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC).UnixMilli()
	dayMS := int64(24 * time.Hour / time.Millisecond)

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合一", Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreatePortfolioTag(store.PortfolioTagRecord{SpaceID: "crypto", TagID: "tag-1", Name: "标签一"}))
		require.NoError(t, tx.SetPortfolioTagMembers("crypto", "tag-1", []string{"la-1"}))
		require.NoError(t, tx.InsertCashflow(store.CashflowRecord{
			SpaceID: "crypto", CashflowID: "cf-init", LogicalAccountID: "la-1",
			Source: store.CashflowSourceMemberJoin, Asset: "USDT", Amount: "10000", Value: "10000",
			ValuationSource: store.ValuationSnapshot, OccurredAt: base + 1000, Status: store.CashflowStatusConfirmed,
		}))
		for i, eq := range []string{"10000", "11000", "12100"} {
			ts := base + int64(i)*dayMS
			require.NoError(t, tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
				SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: ts,
				Equity: eq, AvailableFunds: eq, UsedMargin: "0", SourceTime: ts,
			}))
		}
		return nil
	}))

	perfSvc := &performanceapp.Service{Store: s}
	cfSvc := &cashflowapp.Service{Store: s}
	logicalServer := &LogicalAccountServer{Store: s, Performance: perfSvc}
	console := &ConsoleServer{
		LogicalAccountServer: logicalServer,
		Store:                s,
		Cashflows:            cfSvc,
		Performance:          perfSvc,
	}

	// 1. GetPortfolioPerformance 初始净值 1.21，并透出全局回撤阈值。
	perf1, err := console.GetPortfolioPerformance(ctx, &tradepb.GetPortfolioPerformanceReq{LogicalAccountId: "la-1"})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, perf1.GetRetInfo().GetCode())
	require.Equal(t, "1.21", perf1.GetCurrentNav())
	require.Equal(t, "0.15", perf1.GetDrawdownWarningThreshold())
	require.False(t, perf1.GetDrawdownExceedsThreshold())
	require.NotEmpty(t, perf1.GetMetrics().GetInsufficientSampleReason())

	// 2. 手工补录一笔 +1000 现金流落在第 2 天 -> 净值变化；再改为 IGNORED -> 净值恢复为 1.21（8.4 验收项）。
	created, err := console.CreateManualCashflow(ctx, &tradepb.CreateManualCashflowReq{
		LogicalAccountId: "la-1",
		Value:            "1000",
		OccurredAt:       base + dayMS + 1000,
		Note:             "测试补录",
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, created.GetRetInfo().GetCode())
	cfID := created.GetCashflow().GetCashflowId()

	perf2, err := console.GetPortfolioPerformance(ctx, &tradepb.GetPortfolioPerformanceReq{LogicalAccountId: "la-1"})
	require.NoError(t, err)
	require.NotEqual(t, "1.21", perf2.GetCurrentNav(), "手工补录后净值应变化")

	ignored := store.CashflowStatusIgnored
	updated, err := console.UpdateCashflow(ctx, &tradepb.UpdateCashflowReq{CashflowId: cfID, Status: &ignored})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, updated.GetRetInfo().GetCode())
	require.Equal(t, store.CashflowStatusIgnored, updated.GetCashflow().GetStatus())

	perf3, err := console.GetPortfolioPerformance(ctx, &tradepb.GetPortfolioPerformanceReq{LogicalAccountId: "la-1"})
	require.NoError(t, err)
	require.Equal(t, "1.21", perf3.GetCurrentNav(), "忽略手工现金流后净值应恢复为 1.21")

	// 3. ListCashflows 与 ListLogicalAccounts 携带净值、多周期收益与标签列表。
	listedCFs, err := console.ListCashflows(ctx, &tradepb.ListCashflowsReq{TagId: "tag-1"})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, listedCFs.GetRetInfo().GetCode())
	require.Len(t, listedCFs.GetCashflows(), 2)

	listedLAs, err := console.ListLogicalAccounts(ctx, &tradepb.ListLogicalAccountsReq{})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, listedLAs.GetRetInfo().GetCode())
	require.Len(t, listedLAs.GetLogicalAccounts(), 1)
	la := listedLAs.GetLogicalAccounts()[0]
	require.Equal(t, "1.21", la.GetCurrentNav())
	require.Equal(t, "0.21", la.GetReturnAll())
	require.Equal(t, "0.1", la.GetReturn_1D())
	require.Equal(t, []string{"tag-1"}, la.GetTagIds())

	// 4. GetLogicalAccount 同样携带新增绩效摘要字段。
	gotLA, err := console.GetLogicalAccount(ctx, &tradepb.GetLogicalAccountReq{LogicalAccountId: "la-1"})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, gotLA.GetRetInfo().GetCode())
	require.Equal(t, "1.21", gotLA.GetLogicalAccount().GetCurrentNav())
	require.Equal(t, "0.21", gotLA.GetLogicalAccount().GetReturnAll())
	require.Equal(t, []string{"tag-1"}, gotLA.GetLogicalAccount().GetTagIds())

	// 5. BTCPrices 未配置时请求 btc_denominated=true 返回明确中文说明，不得退化成内部错误兜底文案。
	btcRsp, err := console.GetPortfolioPerformance(ctx, &tradepb.GetPortfolioPerformanceReq{
		LogicalAccountId: "la-1",
		BtcDenominated:   true,
	})
	require.NoError(t, err)
	require.NotEqual(t, tradepb.ErrorCode_SUCCESS, btcRsp.GetRetInfo().GetCode())
	require.Contains(t, btcRsp.GetRetInfo().GetMsg(), "BTC 历史行情")
	require.NotEqual(t, internalErrorMessage, btcRsp.GetRetInfo().GetMsg())

	// 6. formatFloat 极端值不溢出为 +Inf，负零规整为 "0"。
	require.NotContains(t, formatFloat(1e305, 6), "Inf")
	require.Equal(t, "0", formatFloat(-0.00000001, 6))
	require.Equal(t, "-0.05", formatFloat(-0.050000, 6))

	// 7. 回撤超过自定义阈值时 GetPortfolioPerformance 返回 drawdown_exceeds_threshold=true。
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		ts := base + 3*dayMS
		return tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: ts,
			Equity: "9680", AvailableFunds: "9680", UsedMargin: "0", SourceTime: ts,
		})
	}))
	console.Performance = &performanceapp.Service{Store: s, DrawdownWarningThreshold: 0.10}
	ddRsp, err := console.GetPortfolioPerformance(ctx, &tradepb.GetPortfolioPerformanceReq{LogicalAccountId: "la-1"})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, ddRsp.GetRetInfo().GetCode())
	require.Equal(t, "0.1", ddRsp.GetDrawdownWarningThreshold())
	require.True(t, ddRsp.GetDrawdownExceedsThreshold(), "从 12100 跌至 9680（回撤 20%）应触发 10% 阈值")
}
