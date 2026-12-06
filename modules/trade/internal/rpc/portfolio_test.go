package rpc

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	positionapp "github.com/mooyang-code/moox/modules/trade/internal/application/position"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

type stubPortfolioPositions struct {
	rows map[string][]positionapp.Position
}

func (s stubPortfolioPositions) List(_ context.Context, req positionapp.ListRequest) ([]positionapp.Position, error) {
	return append([]positionapp.Position(nil), s.rows[req.LogicalAccountID]...), nil
}

func TestPortfolioTagAndCrossAccountExposureRPCs(t *testing.T) {
	ctx := spacecontext.WithSpaceID(context.Background(), "crypto")
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		for _, spec := range []struct {
			id, name, env, asset, taID, eq string
		}{
			{"la-1", "组合一", "PAPER", "USDT", "ta-1", "10000"},
			{"la-2", "组合二", "PAPER", "USDT", "ta-2", "10000"},
			{"la-prod", "实盘", "PRODUCTION", "USDT", "", ""},
		} {
			require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
				SpaceID: "crypto", LogicalAccountID: spec.id, Name: spec.name,
				Environment: spec.env, SettlementAsset: spec.asset, PauseReason: "测试",
			}))
			if spec.taID != "" {
				require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
					SpaceID: "crypto", TradingAccountID: spec.taID, Name: spec.taID,
					Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "PAPER",
					Environment: spec.env, SettlementAsset: spec.asset, Status: "ENABLED",
					PaperConfig: &store.PaperAccountConfigRecord{
						SpaceID: "crypto", TradingAccountID: spec.taID,
						InitialBalance: spec.eq, MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0", OrderRetentionDays: 5,
					},
				}))
				require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
					SpaceID: "crypto", LogicalAccountID: spec.id, TradingAccountID: spec.taID, Enabled: true, Priority: 1,
				}))
				require.NoError(t, tx.UpdateTradingAccountSnapshot("crypto", spec.taID, store.TradingAccountSnapshot{
					// 结算币余额与快照权益一致：组合权益按余额用统一公式重算。
					Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: spec.asset, Total: spec.eq, Available: spec.eq}},
					Equity:            spec.eq,
					AvailableFunds:    spec.eq,
					UsedMargin:        "0",
					MaintenanceMargin: "0",
					UnrealizedPnL:     "0",
					ExchangeUpdatedAt: now.UnixMilli(),
				}))
			}
		}
		return nil
	}))

	posStub := stubPortfolioPositions{rows: map[string][]positionapp.Position{
		"la-1": {{MarketType: "spot", InstrumentID: "BTC-USDT-SPOT", Asset: "BTC", SignedQuantity: "0.2", MarkPrice: "60000"}},
		"la-2": {{MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", Asset: "BTC", SignedQuantity: "-0.05", MarkPrice: "60000"}},
	}}
	console := &ConsoleServer{
		Store: s,
		Portfolio: &portfolioapp.Service{
			Store:                         s,
			Positions:                     posStub,
			Equity:                        &equityapp.Service{Store: s, Now: func() time.Time { return now }},
			ConcentrationWarningThreshold: 0.30,
			Now:                           func() time.Time { return now },
		},
	}

	// 1. 创建标签并绑定同质成员。
	created, err := console.CreatePortfolioTag(ctx, &tradepb.CreatePortfolioTagReq{
		Name: "主力策略", Description: "模拟主组", Color: "#165dff", LogicalAccountIds: []string{"la-1"},
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, created.GetRetInfo().GetCode())
	tagID := created.GetTag().GetTagId()
	require.Equal(t, tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER, created.GetTag().GetEnvironment())
	require.Equal(t, "USDT", created.GetTag().GetSettlementAsset())

	// 2. 重名返回 INVALID_PARAM 与可读中文文案。
	dup, err := console.CreatePortfolioTag(ctx, &tradepb.CreatePortfolioTagReq{Name: "主力策略"})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_INVALID_PARAM, dup.GetRetInfo().GetCode())
	require.Contains(t, dup.GetRetInfo().GetMsg(), "标签名称已被使用")

	// 3. 绑定异构成员与不存在成员均返回 INVALID_PARAM 与可读中文文案；绑定同质成员成功。
	badSet, err := console.SetPortfolioTagMembers(ctx, &tradepb.SetPortfolioTagMembersReq{
		TagId: tagID, LogicalAccountIds: []string{"la-1", "la-prod"},
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_INVALID_PARAM, badSet.GetRetInfo().GetCode())
	require.Contains(t, badSet.GetRetInfo().GetMsg(), "环境与结算币一致")

	missingMember, err := console.SetPortfolioTagMembers(ctx, &tradepb.SetPortfolioTagMembersReq{
		TagId: tagID, LogicalAccountIds: []string{"la-missing"},
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_INVALID_PARAM, missingMember.GetRetInfo().GetCode())
	require.Contains(t, missingMember.GetRetInfo().GetMsg(), "组合账户")

	// 跨空间操作返回 NOT_FOUND。
	otherCtx := spacecontext.WithSpaceID(context.Background(), "stockcn")
	crossDel, err := console.DeletePortfolioTag(otherCtx, &tradepb.DeletePortfolioTagReq{TagId: tagID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_NOT_FOUND, crossDel.GetRetInfo().GetCode())

	okSet, err := console.SetPortfolioTagMembers(ctx, &tradepb.SetPortfolioTagMembersReq{
		TagId: tagID, LogicalAccountIds: []string{"la-1", "la-2"},
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, okSet.GetRetInfo().GetCode())
	require.Equal(t, []string{"la-1", "la-2"}, okSet.GetTag().GetLogicalAccountIds())

	// 4. 更新与列表。
	upd, err := console.UpdatePortfolioTag(ctx, &tradepb.UpdatePortfolioTagReq{
		TagId: tagID, Name: "主力策略组", Description: "已更新", Color: "#00b42a",
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, upd.GetRetInfo().GetCode())
	require.Equal(t, "主力策略组", upd.GetTag().GetName())

	listed, err := console.ListPortfolioTags(ctx, &tradepb.ListPortfolioTagsReq{})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, listed.GetRetInfo().GetCode())
	require.Len(t, listed.GetTags(), 1)

	// 5. 跨账户净敞口查询（按标签与按环境结果一致）。
	expByTag, err := console.QueryCrossAccountExposure(ctx, &tradepb.QueryCrossAccountExposureReq{TagId: tagID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, expByTag.GetRetInfo().GetCode())
	require.Equal(t, "20000", expByTag.GetTotalEquity())
	require.Equal(t, "0.3", expByTag.GetConcentrationThreshold())
	require.Len(t, expByTag.GetItems(), 1)
	require.Equal(t, "BTC", expByTag.GetItems()[0].GetAsset())
	require.Equal(t, "9000", expByTag.GetItems()[0].GetNetNotional())
	require.Equal(t, "15000", expByTag.GetItems()[0].GetGrossNotional())
	require.Equal(t, "0.45", expByTag.GetItems()[0].GetEquityRatio())
	require.True(t, expByTag.GetItems()[0].GetExceedsThreshold())

	expByEnv, err := console.QueryCrossAccountExposure(ctx, &tradepb.QueryCrossAccountExposureReq{
		Environment: tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER,
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, expByEnv.GetRetInfo().GetCode())
	require.Equal(t, "9000", expByEnv.GetItems()[0].GetNetNotional())

	// 6. 删除标签。
	del, err := console.DeletePortfolioTag(ctx, &tradepb.DeletePortfolioTagReq{TagId: tagID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, del.GetRetInfo().GetCode())

	missing, err := console.DeletePortfolioTag(ctx, &tradepb.DeletePortfolioTagReq{TagId: tagID})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_NOT_FOUND, missing.GetRetInfo().GetCode())

	// 7. 盈亏贡献榜与持仓复盘 RPC（含未配置 K 线源报错文案与正常返回）。
	noKlineRsp, err := console.QueryPositionPnlLeaders(ctx, &tradepb.QueryPositionPnlLeadersReq{
		LogicalAccountId: "la-1", WindowHours: 24,
	})
	require.NoError(t, err)
	require.NotEqual(t, tradepb.ErrorCode_SUCCESS, noKlineRsp.GetRetInfo().GetCode())
	require.Contains(t, noKlineRsp.GetRetInfo().GetMsg(), "公开 K 线")
	require.NotEqual(t, internalErrorMessage, noKlineRsp.GetRetInfo().GetMsg())

	hourMS := int64(time.Hour / time.Millisecond)
	console.Portfolio.Klines = stubPublicKlines{klines: []exchange.Kline{
		{OpenTime: now.UnixMilli() - 25*hourMS, CloseTime: now.UnixMilli() - 24*hourMS - 1, Open: "55000", High: "56000", Low: "54500", Close: "55000", Volume: "100"},
	}}
	leadersRsp, err := console.QueryPositionPnlLeaders(ctx, &tradepb.QueryPositionPnlLeadersReq{
		Environment: tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER, WindowHours: 24,
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, leadersRsp.GetRetInfo().GetCode())
	require.Equal(t, portfolioapp.PnlLeadersDisclaimer, leadersRsp.GetNote())
	require.Len(t, leadersRsp.GetGainers(), 1)
	require.Equal(t, "BTC", leadersRsp.GetGainers()[0].GetAsset())
	require.Equal(t, "750", leadersRsp.GetGainers()[0].GetEstimatedPnl())

	detailRsp, err := console.GetPositionAssetDetail(ctx, &tradepb.GetPositionAssetDetailReq{
		Asset: "BTC", LogicalAccountId: "la-1", Days: 7,
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, detailRsp.GetRetInfo().GetCode())
	require.Equal(t, "BTC", detailRsp.GetAsset())
	require.Len(t, detailRsp.GetKlines(), 1)
	require.Equal(t, int32(5), detailRsp.GetFillRetentionDays())
	require.Contains(t, detailRsp.GetFillRetentionNote(), "5 天")

	// 非加密货币空间拒绝。
	stockLeaders, err := console.QueryPositionPnlLeaders(otherCtx, &tradepb.QueryPositionPnlLeadersReq{
		Environment: tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER,
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_INVALID_PARAM, stockLeaders.GetRetInfo().GetCode())
}

type stubPublicKlines struct {
	klines []exchange.Kline
}

func (s stubPublicKlines) FetchKlines(context.Context, exchange.KlineQuery) ([]exchange.Kline, error) {
	return s.klines, nil
}
