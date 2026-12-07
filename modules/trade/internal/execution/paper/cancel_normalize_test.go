package paper

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func seedPaperOrderStore(t *testing.T, orders ...store.OrderRecord) (*store.Store, store.TradingAccountRecord) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "paper.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	account := store.TradingAccountRecord{
		SpaceID: "space-1", TradingAccountID: "paper-acc-1", Name: "模拟盘",
		Exchange: "binance", Markets: []string{"spot", "swap"},
		ExecutionMode: "PAPER", Environment: "PAPER", SettlementAsset: "USDT",
		Status: "ENABLED", Ready: true,
	}
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(account); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "模拟组合",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "test",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: account.TradingAccountID,
			Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		for _, ord := range orders {
			if err := tx.CreateOrder(ord); err != nil {
				return err
			}
		}
		return nil
	}))
	return db, account
}

// GetOrder 与 GetOrderByExchangeID 共用 normalizePaperOrder：
// CANCELING / CANCEL_UNKNOWN 统一归一为 OrderStatusCanceled，SUBMITTING / SUBMIT_UNKNOWN 重建确定性单号。
func TestPaperGetOrderByExchangeIDNormalizesStates(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	limit := "50000"
	key := exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTCUSDT")

	db, account := seedPaperOrderStore(t,
		store.OrderRecord{
			SpaceID: "space-1", OrderID: "ord-canceling", TradingAccountID: "paper-acc-1",
			ClientOrderID: "cid-canceling", ExchangeOrderID: "paper-ex-canceling",
			Exchange: "binance", MarketType: "spot", InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT",
			OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "1", LimitPrice: &limit, ReferencePrice: "50000",
			OwnerType: "OPERATOR", OwnerID: "act-1", LogicalAccountID: "logical-1", State: "CANCELING", Version: 1,
		},
		store.OrderRecord{
			SpaceID: "space-1", OrderID: "ord-cancel-unknown", TradingAccountID: "paper-acc-1",
			ClientOrderID: "cid-cancel-unknown", ExchangeOrderID: "paper-ex-cancel-unknown",
			Exchange: "binance", MarketType: "spot", InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT",
			OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "1", LimitPrice: &limit, ReferencePrice: "50000",
			OwnerType: "OPERATOR", OwnerID: "act-2", LogicalAccountID: "logical-1", State: "CANCEL_UNKNOWN", Version: 1,
		},
		store.OrderRecord{
			SpaceID: "space-1", OrderID: "ord-submit-unknown", TradingAccountID: "paper-acc-1",
			ClientOrderID: "cid-submit-unknown", ExchangeOrderID: "",
			Exchange: "binance", MarketType: "spot", InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT",
			OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "1", LimitPrice: &limit, ReferencePrice: "50000",
			OwnerType: "OPERATOR", OwnerID: "act-3", LogicalAccountID: "logical-1", State: "SUBMIT_UNKNOWN", Version: 1,
		},
	)
	adapter := &Adapter{Account: account, Store: db, Now: func() time.Time { return now }}

	for _, tc := range []struct {
		name       string
		clientID   string
		exchangeID string
	}{
		{"CANCELING", "cid-canceling", "paper-ex-canceling"},
		{"CANCEL_UNKNOWN", "cid-cancel-unknown", "paper-ex-cancel-unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byClient, err := adapter.GetOrder(ctx, key, tc.clientID)
			require.NoError(t, err)
			require.Equal(t, exchange.OrderStatusCanceled, byClient.Status)

			byExchange, err := adapter.GetOrderByExchangeID(ctx, key, tc.exchangeID)
			require.NoError(t, err)
			require.Equal(t, exchange.OrderStatusCanceled, byExchange.Status)
			require.Equal(t, byClient.ExchangeOrderID, byExchange.ExchangeOrderID)
			require.Equal(t, byClient.ClientOrderID, byExchange.ClientOrderID)
		})
	}

	submitUnknown, err := adapter.GetOrder(ctx, key, "cid-submit-unknown")
	require.NoError(t, err)
	require.Equal(t, paperOrderID(account.TradingAccountID, "cid-submit-unknown"), submitUnknown.ExchangeOrderID)
	require.Equal(t, exchange.OrderStatusOpen, submitUnknown.Status)
}

// 模拟盘 CancelOrder 支持按 ExchangeOrderID 优先查找、回退按 ClientOrderID 查找，查不到返回 ErrorOrderNotFound。
func TestPaperCancelOrderSupportsExchangeAndClientIDLookup(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()
	limit := "50000"
	key := exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTCUSDT")

	db, account := seedPaperOrderStore(t,
		store.OrderRecord{
			SpaceID: "space-1", OrderID: "ord-1", TradingAccountID: "paper-acc-1",
			ClientOrderID: "cid-1", ExchangeOrderID: "paper-ex-1",
			Exchange: "binance", MarketType: "spot", InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT",
			OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", Quantity: "1", LimitPrice: &limit, ReferencePrice: "50000",
			OwnerType: "OPERATOR", OwnerID: "act-1", LogicalAccountID: "logical-1", State: "CANCELING", Version: 1,
		},
	)
	adapter := &Adapter{Account: account, Store: db, Now: func() time.Time { return now }}

	// 1. 按 ExchangeOrderID 查找（即使 ClientOrderID 不同或为空也能找到）
	byEx, err := adapter.CancelOrder(ctx, exchange.CancelOrderRequest{
		Symbol:          key,
		ClientOrderID:   "external-placeholder",
		ExchangeOrderID: "paper-ex-1",
	})
	require.NoError(t, err)
	require.Equal(t, "paper-ex-1", byEx.ExchangeOrderID)
	require.Equal(t, "cid-1", byEx.ClientOrderID)
	require.Equal(t, exchange.OrderStatusCanceled, byEx.Status)

	// 2. 无 ExchangeOrderID 时按 ClientOrderID 查找
	byClient, err := adapter.CancelOrder(ctx, exchange.CancelOrderRequest{
		Symbol:        key,
		ClientOrderID: "cid-1",
	})
	require.NoError(t, err)
	require.Equal(t, "paper-ex-1", byClient.ExchangeOrderID)
	require.Equal(t, exchange.OrderStatusCanceled, byClient.Status)

	// 3. 查无此单返回 ErrorOrderNotFound
	_, err = adapter.CancelOrder(ctx, exchange.CancelOrderRequest{
		Symbol:          key,
		ExchangeOrderID: "non-existent",
	})
	require.True(t, exchange.IsKind(err, exchange.ErrorOrderNotFound), "err = %v", err)
}
