package rpc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"

	delistapp "github.com/mooyang-code/moox/modules/trade/internal/application/delist"
	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	positionapp "github.com/mooyang-code/moox/modules/trade/internal/application/position"
	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type readOnlyAdaptersStub struct{ err error }

func (s readOnlyAdaptersStub) Adapter(string) (execution.ExecutionAdapter, error) {
	return nil, s.err
}

// 管理台组合详情页、列表页轮询的查询接口经只读视图读库：读写连接上开着没提交的事务（例如目标执行正在写）时，
// 照样在短超时内返回，读到的是已提交的数据。
func TestConsoleQueriesDoNotWaitForReadWriteConnection(t *testing.T) {
	tradeStore := openRPCStore(t)
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", Name: "account-1",
			Exchange: "binance", Markets: []string{"spot"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED",
			Snapshot: store.TradingAccountSnapshot{Balances: []store.AssetBalance{
				{Wallet: string(exchange.WalletUnified), Asset: "USDT", Total: "500", Available: "500"},
			}, ExchangeUpdatedAt: 1_000},
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "configure",
		}); err != nil {
			return err
		}
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-1", Enabled: true, Priority: 1,
		})
	}))
	_, err := storetest.BlockInstrument(tradeStore, store.BlockedInstrumentRecord{
		Exchange: "binance", MarketType: "spot", ExchangeSymbol: "DOGEUSDT", Reason: "下架", BlockedAt: 1,
	})
	require.NoError(t, err)
	server := &ConsoleServer{
		AccountServer: &AccountServer{Store: tradeStore},
		LogicalAccountServer: &LogicalAccountServer{
			Store: tradeStore, LogicalAccounts: &logicalapp.Service{Store: tradeStore},
		},
		ExecutionServer: &ExecutionServer{
			Store:     tradeStore,
			Positions: &positionapp.Query{Store: tradeStore.ReadOnly(), Adapters: readOnlyAdaptersStub{err: errors.New("会话未启动")}},
			Pairs:     (&targetapp.Executor{Store: tradeStore}).PairViews,
		},
		Store:  tradeStore,
		Delist: &delistapp.Service{Store: tradeStore},
	}

	require.NoError(t, tradeStore.DBForTest().Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`UPDATE t_logical_accounts SET c_name = 'pending'`).Error)
		ctx, cancel := context.WithTimeout(spacecontext.WithSpaceID(context.Background(), "space-1"), 2*time.Second)
		defer cancel()
		started := time.Now()

		logical, err := server.GetLogicalAccount(ctx, &tradepb.GetLogicalAccountReq{LogicalAccountId: "logical-1"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, logical.GetRetInfo().GetCode(), logical.GetRetInfo())
		require.Equal(t, "logical", logical.GetLogicalAccount().GetName(), "看不到没提交的修改")
		require.Len(t, logical.GetLogicalAccount().GetMembers(), 1)
		require.NotEmpty(t, logical.GetLogicalAccount().GetMarkets())
		// 就绪原因由成员、账户、挂单、目标几次读库得出，读失败会折进原因里，要逐条确认没有超时
		require.NotContains(t, strings.Join(logical.GetLogicalAccount().GetReadinessReasons(), "；"), "deadline")

		logicals, err := server.ListLogicalAccounts(ctx, &tradepb.ListLogicalAccountsReq{})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, logicals.GetRetInfo().GetCode(), logicals.GetRetInfo())
		require.Len(t, logicals.GetLogicalAccounts(), 1)
		require.NotContains(t, strings.Join(logicals.GetLogicalAccounts()[0].GetReadinessReasons(), "；"), "deadline")

		target, err := server.GetLogicalAccountTarget(ctx, &tradepb.GetLogicalAccountTargetReq{LogicalAccountId: "logical-1"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_NOT_FOUND, target.GetRetInfo().GetCode(), target.GetRetInfo())

		accounts, err := server.ListTradingAccounts(ctx, &tradepb.ListTradingAccountsReq{})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, accounts.GetRetInfo().GetCode(), accounts.GetRetInfo())
		require.Len(t, accounts.GetAccounts(), 1)

		positions, err := server.ListPositions(ctx, &tradepb.ListPositionsReq{LogicalAccountId: "logical-1", InstrumentId: "BTC-USDT"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, positions.GetRetInfo().GetCode(), positions.GetRetInfo())

		accountPositions, err := server.ListPositions(ctx, &tradepb.ListPositionsReq{TradingAccountId: "account-1"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, accountPositions.GetRetInfo().GetCode(), accountPositions.GetRetInfo())
		require.Len(t, accountPositions.GetPositions(), 1)

		orders, err := server.ListOrders(ctx, &tradepb.ListOrdersReq{LogicalAccountId: "logical-1", InstrumentId: "BTC-USDT"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, orders.GetRetInfo().GetCode(), orders.GetRetInfo())

		blocked, err := server.ListBlockedInstruments(ctx, &tradepb.ListBlockedInstrumentsReq{})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, blocked.GetRetInfo().GetCode(), blocked.GetRetInfo())
		require.Len(t, blocked.GetInstruments(), 1)

		// 人工操作进行中时页面每 1.5 秒查一次订单和操作记录：查不到是“不存在”，不能是等连接超时
		order, err := server.GetOrder(ctx, &tradepb.GetOrderReq{OrderId: "missing"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_NOT_FOUND, order.GetRetInfo().GetCode(), order.GetRetInfo())
		action, err := server.GetOperatorAction(ctx, &tradepb.GetOperatorActionReq{ActionId: "missing"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_NOT_FOUND, action.GetRetInfo().GetCode(), action.GetRetInfo())

		fills, err := server.ListFills(ctx, &tradepb.ListFillsReq{LogicalAccountId: "logical-1"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, fills.GetRetInfo().GetCode(), fills.GetRetInfo())

		actions, err := server.ListOperatorActions(ctx, &tradepb.ListOperatorActionsReq{LogicalAccountId: "logical-1"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, actions.GetRetInfo().GetCode(), actions.GetRetInfo())

		pairs, err := server.ListPairs(ctx, &tradepb.ListPairsReq{LogicalAccountId: "logical-1"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, pairs.GetRetInfo().GetCode(), pairs.GetRetInfo())

		pnl, err := server.SummarizeAccountPnl(ctx, &tradepb.SummarizeAccountPnlReq{LogicalAccountId: "logical-1"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, pnl.GetRetInfo().GetCode(), pnl.GetRetInfo())

		require.Less(t, time.Since(started), time.Second)
		return nil
	}))
}

// lanesPriceStub 给持仓页的“是否到位”提供报价。
type lanesPriceStub struct{}

func (lanesPriceStub) LatestPrice(context.Context, string, exchange.SymbolKey) (targetapp.Quote, error) {
	return targetapp.Quote{Price: shared.MustDecimal("100")}, nil
}

// 持仓页的 lanes 在“按组合权益比例”的阈值下要现算组合权益：权益也必须走只读连接。
// 否则读写连接上开着没提交的事务时（目标执行正在写），详情页每 5 秒一次的轮询会卡在等连接上。
func TestTargetLanesResolveEquityOnReadOnlyConnection(t *testing.T) {
	ctx := spacecontext.WithSpaceID(context.Background(), "space-1")
	tradeStore := openRPCStore(t)
	const equityRatio = `{"order_mode":"MARKET","min_notional_swap":"0","rebalance_threshold_mode":"EQUITY_RATIO","rebalance_threshold_ratio":"0.05"}`
	now := time.Now().UTC()
	syncedAt := now.UnixMilli()

	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", Name: "account-1",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER",
			SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
			LeverageSettings: store.LeverageSettings{"BTCUSDT": "5"},
			LastSyncAt:       syncedAt, SnapshotSourceTime: syncedAt,
			Snapshot: store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: string(exchange.WalletUnified), Asset: "USDT", Total: "10000", Available: "10000"}},
				Equity:            "10000",
				AvailableFunds:    "10000",
				ExchangeUpdatedAt: syncedAt,
			},
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical",
			Environment: "PAPER", SettlementAsset: "USDT", ControlMode: string(store.ControlStrategy),
			OrderSettingsJSON: equityRatio, PauseReason: "configure",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-1", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap",
			ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValueAsset: "BTC", ContractValue: "1",
			ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
		}); err != nil {
			return err
		}
		if err := tx.UpsertPosition(store.PositionRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", MarketType: "swap",
			InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT", PositionSide: "NET",
			SignedQuantity: "100", EntryPrice: "100", MarkPrice: "100", Leverage: "5",
			MarginMode: "CROSS", ExchangeUpdatedAt: syncedAt,
		}); err != nil {
			return err
		}
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))
	// 目标 104、持仓 100：差额 4 个 = 400，超过权益 10000 的 5%（500）之外要调，之内不调。
	_, accepted, err := storetest.AcceptTarget(ctx, tradeStore, store.LogicalAccountTargetRecord{
		SpaceID: "space-1", LogicalAccountID: "logical-1", TargetID: "target-current",
		InstanceID: "runner-1", SessionID: "session-1", SessionStartedAt: 1_000, StrategyID: "strategy-1",
		BarEndTime: now.Add(-time.Second).UnixMilli(), ValidUntil: now.Add(time.Hour).UnixMilli(),
		Targets: []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "104"}},
		Status:  "PENDING", AcceptedAt: now.UnixMilli(),
	})
	require.NoError(t, err)
	require.True(t, accepted)

	executor := &targetapp.Executor{
		Store:  tradeStore,
		Prices: lanesPriceStub{},
		Now:    func() time.Time { return now },
		Equity: &equityapp.Service{Store: tradeStore},
		// 查询走只读连接上的权益源。
		QueryEquity: &equityapp.Service{Store: tradeStore.ReadOnly()},
	}
	server := &ConsoleServer{
		ExecutionServer: &ExecutionServer{Store: tradeStore, Lanes: executor.LaneStatuses},
		Store:           tradeStore,
	}

	require.NoError(t, tradeStore.DBForTest().Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`UPDATE t_logical_accounts SET c_name = 'pending'`).Error)
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		started := time.Now()

		target, err := server.GetLogicalAccountTarget(callCtx, &tradepb.GetLogicalAccountTargetReq{LogicalAccountId: "logical-1"})
		require.NoError(t, err)
		require.Equal(t, tradepb.ErrorCode_SUCCESS, target.GetRetInfo().GetCode(), target.GetRetInfo())
		require.Len(t, target.GetLanes(), 1)
		require.Equal(t, tradepb.TargetLaneState_TARGET_LANE_STATE_IN_PLACE, target.GetLanes()[0].GetState(),
			"权益 10000 的 5%% 是 500，差额 400 在阈值之内；原因：%s", target.GetLanes()[0].GetReason())
		require.Less(t, time.Since(started), time.Second, "权益走只读连接，不等读写连接上的事务")
		return nil
	}))
}
