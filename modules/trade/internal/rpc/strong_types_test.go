package rpc

import (
	"context"
	"testing"
	"time"

	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
)

func TestOperatorActionToPBBuildsStrongTypedResult(t *testing.T) {
	t.Run("manual order", func(t *testing.T) {
		raw := `{"order_id":"ord-1","takeover":true,"deadline_at":1700000000000}`
		pb := operatorActionToPB(store.OperatorActionRecord{
			ActionID: "a-manual", LogicalAccountID: "l1", ActionType: store.ActionManualOrder,
			Status: store.ActionStatusCompleted, ResultJSON: &raw,
		})
		require.NotNil(t, pb.GetResult())
		require.Equal(t, "ord-1", pb.GetResult().GetOrderId())
		require.False(t, pb.GetResult().GetUnblocked())
		require.Empty(t, pb.GetResult().GetAccountStatuses())
	})

	t.Run("flatten with accounts remaining dust manual check and unblocked", func(t *testing.T) {
		raw := `{"unblocked":true,"manual_check_child_order_ids":["c-check"],"accounts":[{"trading_account_id":"acc-1","status":"PARTIAL","child_order_ids":["c1"],"remaining_positions":[{"instrument_id":"BTC-USDT-SWAP","quantity":"2","reason":"被拒"}],"dust_positions":[{"asset":"BTC","quantity":"0.0001","reason":"零头"}],"error":"err-1"}]}`
		pb := operatorActionToPB(store.OperatorActionRecord{
			ActionID: "a-delist", LogicalAccountID: "l1", ActionType: store.ActionDelistFlatten,
			Status: store.ActionStatusPartial, ResultJSON: &raw,
		})
		res := pb.GetResult()
		require.NotNil(t, res)
		require.True(t, res.GetUnblocked())
		require.Equal(t, []string{"c-check"}, res.GetManualCheckOrderIds())
		require.Len(t, res.GetAccountStatuses(), 1)
		status := res.GetAccountStatuses()[0]
		require.Equal(t, "acc-1", status.GetTradingAccountId())
		require.Equal(t, "PARTIAL", status.GetStatus())
		require.Equal(t, []string{"c1"}, status.GetChildOrderIds())
		require.Equal(t, "err-1", status.GetError())
		require.Len(t, status.GetRemainingPositions(), 1)
		require.Equal(t, "BTC-USDT-SWAP", status.GetRemainingPositions()[0].GetInstrumentId())
		require.Len(t, status.GetDustPositions(), 1)
		require.Equal(t, "BTC", status.GetDustPositions()[0].GetAsset())
		require.Len(t, res.GetRemainingPositions(), 1)
		require.Equal(t, "BTC-USDT-SWAP", res.GetRemainingPositions()[0].GetInstrumentId())
	})

	t.Run("empty or invalid json returns nil result", func(t *testing.T) {
		for _, raw := range []string{"", "{}", "{not-json", `{"takeover":true}`} {
			val := raw
			pb := operatorActionToPB(store.OperatorActionRecord{
				ActionID: "a-empty", LogicalAccountID: "l1", ActionType: store.ActionManualOrder,
				Status: store.ActionStatusRunning, ResultJSON: &val,
			})
			require.Nil(t, pb.GetResult(), "raw=%s", raw)
		}
	})
}

func TestStoredInspectionToPBHandlesEmptyAndStructured(t *testing.T) {
	require.Nil(t, storedInspectionToPB(""))
	require.Nil(t, storedInspectionToPB("{}"))
	require.Nil(t, storedInspectionToPB("{bad"))

	encoded, err := (exchange.Inspection{
		AccountMode:         exchange.AccountModeBinancePortfolioMargin,
		CanTradeSpot:        true,
		CanTradeSwap:        true,
		IPRestricted:        true,
		PositionMode:        exchange.PositionModeOneWay,
		AvailableMarkets:    []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
		Blockers:            []exchange.InspectionFinding{{Code: exchange.FindingWithdrawPermission, Message: "提现权限已开启"}},
		InspectedAt:         time.UnixMilli(1700000000123).UTC(),
		ConsecutiveFailures: 2,
		LastFailure:         "timeout",
	}).Encode()
	require.NoError(t, err)
	pb := storedInspectionToPB(encoded)
	require.NotNil(t, pb)
	require.Equal(t, "BINANCE_PORTFOLIO_MARGIN", pb.GetAccountMode())
	require.True(t, pb.GetCanTradeSpot())
	require.True(t, pb.GetCanTradeSwap())
	require.True(t, pb.GetIpRestricted())
	require.Equal(t, "ONE_WAY", pb.GetPositionMode())
	require.Equal(t, []string{"spot", "swap"}, pb.GetAvailableMarkets())
	require.Len(t, pb.GetBlockers(), 1)
	require.Equal(t, int64(1700000000123), pb.GetInspectedAt())
	require.Equal(t, int32(2), pb.GetConsecutiveFailures())
	require.Equal(t, "timeout", pb.GetLastFailure())
}

func TestSubmitOrderDerivesPositionSideFromMarket(t *testing.T) {
	tradeStore := openRPCStore(t)
	ctx := spacecontext.WithSpaceID(context.Background(), "space-1")
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "acc-mixed", Name: "mixed",
			Exchange: "binance", Markets: []string{"spot", "swap"},
			ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED",
		})
	}))
	var got SubmitOrderCommand
	server := &ExecutionServer{
		Store: tradeStore,
		Submit: func(_ context.Context, cmd SubmitOrderCommand) (store.OperatorActionRecord, store.OrderRecord, error) {
			got = cmd
			return store.OperatorActionRecord{ActionID: cmd.ActionID, Status: store.ActionStatusCompleted}, store.OrderRecord{OrderID: "o1"}, nil
		},
	}

	_, err := server.SubmitOrder(ctx, &tradepb.SubmitOrderReq{
		ActionId: "a1", LogicalAccountId: "l1", TradingAccountId: "acc-mixed", ClientOrderId: "c1",
		InstrumentId: "BTC-USDT-SWAP", MarketType: "swap", OrderType: tradepb.OrderType_ORDER_TYPE_MARKET,
		Side: tradepb.OrderSide_ORDER_SIDE_BUY, Quantity: "1", Reason: "test",
	})
	require.NoError(t, err)
	require.Equal(t, exchange.PositionSideNet, got.PositionSide)

	_, err = server.SubmitOrder(ctx, &tradepb.SubmitOrderReq{
		ActionId: "a2", LogicalAccountId: "l1", TradingAccountId: "acc-mixed", ClientOrderId: "c2",
		InstrumentId: "BTC-USDT-SPOT", MarketType: "spot", OrderType: tradepb.OrderType_ORDER_TYPE_MARKET,
		Side: tradepb.OrderSide_ORDER_SIDE_BUY, Quantity: "1", Reason: "test",
	})
	require.NoError(t, err)
	require.Equal(t, exchange.PositionSideUnspecified, got.PositionSide)
}

func TestListLogicalAccountsBatchesMembersMarketsAndReadiness(t *testing.T) {
	tradeStore := openRPCStore(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ctx := spacecontext.WithSpaceID(context.Background(), "space-1")
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		for _, la := range []store.LogicalAccountRecord{
			{SpaceID: "space-1", LogicalAccountID: "la-ready", Name: "alpha", Environment: "PAPER", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: store.DefaultPauseReason},
			{SpaceID: "space-1", LogicalAccountID: "la-ext", Name: "beta", Environment: "PAPER", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: store.DefaultPauseReason},
			{SpaceID: "space-1", LogicalAccountID: "la-empty", Name: "gamma", Environment: "PAPER", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: store.DefaultPauseReason},
		} {
			if err := tx.CreateLogicalAccount(la); err != nil {
				return err
			}
		}
		for _, acc := range []store.TradingAccountRecord{
			{SpaceID: "space-1", TradingAccountID: "acc-1", Name: "acc-1", Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED"},
			{SpaceID: "space-1", TradingAccountID: "acc-2", Name: "acc-2", Exchange: "binance", Markets: []string{"spot"}, ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT", Status: "ENABLED"},
		} {
			if err := tx.CreateTradingAccount(acc); err != nil {
				return err
			}
			if err := storetest.SeedAccount(tx, "space-1", acc.TradingAccountID, storetest.AccountState{
				Ready: true, LastSyncAt: now.UnixMilli(), SnapshotSourceTime: now.UnixMilli(),
			}); err != nil {
				return err
			}
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "la-ready", TradingAccountID: "acc-1", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "la-ext", TradingAccountID: "acc-2", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		price := "100"
		return tx.CreateOrder(store.OrderRecord{
			SpaceID: "space-1", OrderID: "ext-1", TradingAccountID: "acc-2", ClientOrderID: "ext-1",
			Exchange: "binance", MarketType: "spot", InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT",
			OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "1", LimitPrice: &price, ReferencePrice: "100",
			OwnerType: "EXTERNAL", OwnerID: "ext-1", State: "OPEN", Version: 1,
		})
	}))

	server := &LogicalAccountServer{
		LogicalAccounts: &logicalapp.Service{Store: tradeStore, Now: func() time.Time { return now }},
		Store:           tradeStore,
		Now:             func() time.Time { return now },
	}
	rsp, err := server.ListLogicalAccounts(ctx, &tradepb.ListLogicalAccountsReq{})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Len(t, rsp.GetLogicalAccounts(), 3)

	byID := map[string]*tradepb.LogicalAccount{}
	for _, item := range rsp.GetLogicalAccounts() {
		byID[item.GetLogicalAccountId()] = item
	}
	require.True(t, byID["la-ready"].GetReady())
	require.Equal(t, []string{"spot", "swap"}, byID["la-ready"].GetMarkets())
	require.Len(t, byID["la-ready"].GetMembers(), 1)

	require.False(t, byID["la-ext"].GetReady())
	require.Equal(t, []string{"spot"}, byID["la-ext"].GetMarkets())
	require.NotEmpty(t, byID["la-ext"].GetReadinessReasons())
	require.Contains(t, byID["la-ext"].GetReadinessReasons()[0], "外部挂单")

	require.False(t, byID["la-empty"].GetReady())
	require.Empty(t, byID["la-empty"].GetMarkets())
	require.Contains(t, byID["la-empty"].GetReadinessReasons(), "没有启用的成员")
}
