package accountsync

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/fillapply"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/execution/adaptertest"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

type hlCloidAdapter struct {
	adaptertest.Stub
	openOrders   []exchange.Order
	ordersByExID map[string]exchange.Order
	fills        []exchange.Fill
	getOrderHit  int
	getExIDHit   int
}

func (*hlCloidAdapter) Exchange() exchange.Exchange { return exchange.ExchangeHyperliquid }
func (*hlCloidAdapter) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	return nil, nil
}
func (*hlCloidAdapter) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	return exchange.AccountSnapshot{
		AvailableFunds:    shared.MustDecimal("9000"),
		Equity:            shared.MustDecimal("10000"),
		ExchangeUpdatedAt: time.UnixMilli(5_000),
	}, nil
}
func (*hlCloidAdapter) ListPositionSnapshots(context.Context) ([]exchange.Position, error) {
	return nil, nil
}
func (a *hlCloidAdapter) ListOpenOrders(context.Context) ([]exchange.Order, error) {
	return a.openOrders, nil
}
func (a *hlCloidAdapter) ListRecentFills(context.Context, exchange.SymbolKey, string) ([]exchange.Fill, string, error) {
	return a.fills, "cursor-1", nil
}
func (a *hlCloidAdapter) GetOrder(context.Context, exchange.SymbolKey, string) (exchange.Order, error) {
	a.getOrderHit++
	return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "hl_not_found"}
}
func (a *hlCloidAdapter) GetOrderByExchangeID(_ context.Context, _ exchange.SymbolKey, exchangeOrderID string) (exchange.Order, error) {
	a.getExIDHit++
	if ord, ok := a.ordersByExID[exchangeOrderID]; ok {
		return ord, nil
	}
	return exchange.Order{}, &exchange.Error{Kind: exchange.ErrorOrderNotFound, Code: "hl_not_found"}
}
func (*hlCloidAdapter) PlaceOrder(context.Context, exchange.OrderRequest) (exchange.Order, error) {
	return exchange.Order{}, nil
}
func (*hlCloidAdapter) CancelOrder(context.Context, exchange.CancelOrderRequest) (exchange.Order, error) {
	return exchange.Order{}, nil
}
func (*hlCloidAdapter) SetLeverage(context.Context, exchange.SymbolKey, shared.Decimal) error {
	return nil
}
func (*hlCloidAdapter) SetMarginMode(context.Context, exchange.SymbolKey, exchange.MarginMode) error {
	return nil
}
func (*hlCloidAdapter) Subscribe(_ context.Context, handler execution.AccountEventHandler) error {
	handler.OnSubscribed()
	return nil
}

func seedHyperliquidCloidSyncAccount(t *testing.T, tradeStore *store.Store) {
	t.Helper()
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "hl-acc-1", Name: "HL实盘账户",
			Exchange: string(exchange.ExchangeHyperliquid), Markets: []string{"swap"},
			ExecutionMode: "LIVE", Environment: "PRODUCTION", CredentialSecretID: "sec-hl-1",
			SettlementAsset: "USDC", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
			LeverageSettings: store.LeverageSettings{"BTC-USDC-SWAP": "5"},
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-hl-usdc", Name: "HL策略组合",
			Environment: "PRODUCTION", SettlementAsset: "USDC", PauseReason: "init",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-hl-usdc", TradingAccountID: "hl-acc-1",
			Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.ResumeLogicalAccount("crypto", "la-hl-usdc"); err != nil {
			return err
		}
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: string(exchange.ExchangeHyperliquid), Environment: "PRODUCTION",
			MarketType: "swap", ExchangeSymbol: "BTC", InstrumentID: "BTC-USDC-SWAP",
			BaseAsset: "BTC", QuoteAsset: "USDC", SettlementAsset: "USDC", Linear: true,
			ContractValue: "1", ContractValueAsset: "BTC",
			ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001",
			PriceTick: "0.1", MinNotional: "10", Status: "TRADING",
		})
	}))
}

func seedLocalHyperliquidOrder(t *testing.T, tradeStore *store.Store, orderID, clientID string) string {
	t.Helper()
	cloid := exchange.DeriveCloid(clientID)
	limitPrice := "100000"
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.CreateOrder(store.OrderRecord{
			SpaceID: "crypto", OrderID: orderID, TradingAccountID: "hl-acc-1",
			ClientOrderID: clientID, ExchangeCloid: cloid,
			Exchange: string(exchange.ExchangeHyperliquid), MarketType: "swap",
			InstrumentID: "BTC-USDC-SWAP", ExchangeSymbol: "BTC",
			OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", PositionSide: "NET",
			Quantity: "0.5", LimitPrice: &limitPrice, ReferencePrice: "100000", ReferencePriceAt: 1000,
			OwnerType: string(orderdomain.OwnerOperator), OwnerID: "op-1", LogicalAccountID: "la-hl-usdc",
			State: string(orderdomain.Open), FilledQuantity: "0", AveragePrice: "0",
			ReservedAsset: "USDC", ReservedQuantity: "5000", RemainingReservedQuantity: "5000",
			SubmittedAt: 1000, Version: 1,
		})
	}))
	return cloid
}

func TestAccountSyncMatchesHyperliquidCloidAcrossAllThreePathsWithoutExternalPause(t *testing.T) {
	ctx := context.Background()

	t.Run("SyncAccount openByClient 与 applyOrder 命中本地 cloid 不触发外部单或冗余 GetOrder", func(t *testing.T) {
		tradeStore := openSyncStore(t)
		seedHyperliquidCloidSyncAccount(t, tradeStore)
		cloid := seedLocalHyperliquidOrder(t, tradeStore, "ord-hl-1", "moox-hl-client-open-1")

		adapter := &hlCloidAdapter{
			openOrders: []exchange.Order{{
				Market:          exchange.MarketTypeSwap,
				ExchangeOrderID: "hl-oid-101",
				// Hyperliquid 仅返回 cloid（含混合大小写与首尾空白），不返回原 client_order_id。
				ClientOrderID:  "  " + strings.ToUpper(cloid) + "  ",
				ExchangeSymbol: "BTC",
				OrderType:      exchange.OrderTypeLimit,
				Side:           exchange.SideBuy,
				PositionSide:   exchange.PositionSideNet,
				Quantity:       shared.MustDecimal("0.5"),
				Status:         exchange.OrderStatusOpen,
				CreatedAt:      time.UnixMilli(1_000),
				UpdatedAt:      time.UnixMilli(2_000),
			}},
		}
		service := Service{
			Store: tradeStore, Adapters: syncAdapterSource{adapter: adapter},
			SessionState: readySessionState(true),
			Fills:        &fillapply.Applier{Store: tradeStore},
			Now:          func() time.Time { return time.UnixMilli(6_000) },
		}

		res, err := service.SyncAccount(ctx, "hl-acc-1")
		require.NoError(t, err)
		require.False(t, res.ExternalFactsImported, "cloid 命中本地订单不得误判为外部单")
		require.Zero(t, adapter.getOrderHit, "openByClient 已按 cloid 命中，不应再多发 GetOrder")

		updated, err := tradeStore.GetOrder(ctx, "crypto", "ord-hl-1")
		require.NoError(t, err)
		require.Equal(t, "hl-oid-101", updated.ExchangeOrderID)
		require.Equal(t, string(orderdomain.OwnerOperator), updated.OwnerType)

		logical, err := tradeStore.GetLogicalAccount(ctx, "crypto", "la-hl-usdc")
		require.NoError(t, err)
		require.True(t, logical.IsActive(), "组合不得被误停")
	})

	t.Run("ApplyOrder 仅带 cloid 匹配本地订单且不触发外部单暂停", func(t *testing.T) {
		tradeStore := openSyncStore(t)
		seedHyperliquidCloidSyncAccount(t, tradeStore)
		cloid := seedLocalHyperliquidOrder(t, tradeStore, "ord-hl-2", "moox-hl-client-upd-2")

		adapter := &hlCloidAdapter{}
		service := Service{
			Store: tradeStore, Adapters: syncAdapterSource{adapter: adapter},
			SessionState: readySessionState(true),
			Fills:        &fillapply.Applier{Store: tradeStore},
			Now:          func() time.Time { return time.UnixMilli(6_000) },
		}

		err := service.ApplyOrder(ctx, "hl-acc-1", exchange.Order{
			Market:          exchange.MarketTypeSwap,
			ExchangeOrderID: "hl-oid-202",
			ClientOrderID:   strings.ToUpper(cloid),
			ExchangeSymbol:  "BTC",
			OrderType:       exchange.OrderTypeLimit,
			Side:            exchange.SideBuy,
			PositionSide:    exchange.PositionSideNet,
			Quantity:        shared.MustDecimal("0.5"),
			Status:          exchange.OrderStatusOpen,
			CreatedAt:       time.UnixMilli(1_000),
			UpdatedAt:       time.UnixMilli(3_000),
		})
		require.NoError(t, err)

		updated, err := tradeStore.GetOrder(ctx, "crypto", "ord-hl-2")
		require.NoError(t, err)
		require.Equal(t, "hl-oid-202", updated.ExchangeOrderID)

		allOrders, _, err := tradeStore.ListOrders(ctx, "crypto", store.OrderQuery{TradingAccountID: "hl-acc-1", Limit: 50})
		require.NoError(t, err)
		require.Len(t, allOrders, 1, "不得新建 EXTERNAL 重复订单")

		logical, err := tradeStore.GetLogicalAccount(ctx, "crypto", "la-hl-usdc")
		require.NoError(t, err)
		require.True(t, logical.IsActive(), "组合不得被误停")
	})

	t.Run("ApplyFill 与 ensureOrderForFill 仅带 cloid 命中本地订单并正常入账不暂停组合", func(t *testing.T) {
		tradeStore := openSyncStore(t)
		seedHyperliquidCloidSyncAccount(t, tradeStore)
		cloid := seedLocalHyperliquidOrder(t, tradeStore, "ord-hl-3", "moox-hl-client-fill-3")

		adapter := &hlCloidAdapter{}
		service := Service{
			Store: tradeStore, Adapters: syncAdapterSource{adapter: adapter},
			SessionState: readySessionState(true),
			Fills:        &fillapply.Applier{Store: tradeStore},
			Now:          func() time.Time { return time.UnixMilli(6_000) },
		}

		applied, err := service.ApplyFill(ctx, "hl-acc-1", exchange.Fill{
			Market:          exchange.MarketTypeSwap,
			ExchangeTradeID: "hl-trade-301",
			ExchangeOrderID: "hl-oid-303",
			ClientOrderID:   " " + strings.ToUpper(cloid) + " ",
			ExchangeSymbol:  "BTC",
			Side:            exchange.SideBuy,
			PositionSide:    exchange.PositionSideNet,
			Price:           shared.MustDecimal("100000"),
			Quantity:        shared.MustDecimal("0.2"),
			Fee:             shared.MustDecimal("2"),
			FeeAsset:        "USDC",
			SettlementAsset: "USDC",
			TradedAt:        time.UnixMilli(4_000),
		})
		require.NoError(t, err)
		require.True(t, applied)
		require.Zero(t, adapter.getOrderHit, "本地 cloid 已命中，不应回查交易所导入外部单")

		updated, err := tradeStore.GetOrder(ctx, "crypto", "ord-hl-3")
		require.NoError(t, err)
		require.Equal(t, "0.2", updated.FilledQuantity)
		require.Equal(t, string(orderdomain.PartiallyFilled), updated.State)

		allOrders, _, err := tradeStore.ListOrders(ctx, "crypto", store.OrderQuery{TradingAccountID: "hl-acc-1", Limit: 50})
		require.NoError(t, err)
		require.Len(t, allOrders, 1, "不得新建 EXTERNAL 订单")

		logical, err := tradeStore.GetLogicalAccount(ctx, "crypto", "la-hl-usdc")
		require.NoError(t, err)
		require.True(t, logical.IsActive(), "组合不得被误停")
	})

	t.Run("WsFill 仅带 oid（不含 cloid）且本地单为 SUBMIT_UNKNOWN 时回查 cloid 认领本地单并释放预留", func(t *testing.T) {
		tradeStore := openSyncStore(t)
		seedHyperliquidCloidSyncAccount(t, tradeStore)
		clientID := "moox-hl-submit-unknown-oid-only"
		cloid := exchange.DeriveCloid(clientID)
		limitPrice := "100000"
		require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
			return tx.CreateOrder(store.OrderRecord{
				SpaceID: "crypto", OrderID: "ord-hl-su-1", TradingAccountID: "hl-acc-1",
				ClientOrderID: clientID, ExchangeCloid: cloid,
				Exchange: string(exchange.ExchangeHyperliquid), MarketType: "swap",
				InstrumentID: "BTC-USDC-SWAP", ExchangeSymbol: "BTC",
				OrderType: "LIMIT", TimeInForce: "GTC", Side: "BUY", PositionSide: "NET",
				Quantity: "0.5", LimitPrice: &limitPrice, ReferencePrice: "100000", ReferencePriceAt: 1000,
				OwnerType: string(orderdomain.OwnerOperator), OwnerID: "op-1", LogicalAccountID: "la-hl-usdc",
				State: string(orderdomain.SubmitUnknown), FilledQuantity: "0", AveragePrice: "0",
				ReservedAsset: "USDC", ReservedQuantity: "5000", RemainingReservedQuantity: "5000",
				SubmittedAt: 1000, Version: 1,
			})
		}))

		adapter := &hlCloidAdapter{
			ordersByExID: map[string]exchange.Order{
				"hl-oid-su-901": {
					Market:          exchange.MarketTypeSwap,
					ExchangeOrderID: "hl-oid-su-901",
					ClientOrderID:   "  " + strings.ToUpper(cloid) + "  ",
					ExchangeSymbol:  "BTC",
					OrderType:       exchange.OrderTypeLimit,
					Side:            exchange.SideBuy,
					PositionSide:    exchange.PositionSideNet,
					Quantity:        shared.MustDecimal("0.5"),
					FilledQuantity:  shared.MustDecimal("0.5"),
					AveragePrice:    shared.MustDecimal("100000"),
					Status:          exchange.OrderStatusFilled,
					CreatedAt:       time.UnixMilli(1_000),
					UpdatedAt:       time.UnixMilli(4_000),
				},
			},
		}
		service := Service{
			Store: tradeStore, Adapters: syncAdapterSource{adapter: adapter},
			SessionState: readySessionState(true),
			Fills:        &fillapply.Applier{Store: tradeStore},
			Now:          func() time.Time { return time.UnixMilli(6_000) },
		}

		// Hyperliquid WsFill 仅携带 oid，不带 cloid。
		applied, err := service.ApplyFill(ctx, "hl-acc-1", exchange.Fill{
			Market:          exchange.MarketTypeSwap,
			ExchangeTradeID: "hl-trade-su-1",
			ExchangeOrderID: "hl-oid-su-901",
			ClientOrderID:   "",
			ExchangeSymbol:  "BTC",
			Side:            exchange.SideBuy,
			PositionSide:    exchange.PositionSideNet,
			Price:           shared.MustDecimal("100000"),
			Quantity:        shared.MustDecimal("0.5"),
			Fee:             shared.MustDecimal("5"),
			FeeAsset:        "USDC",
			SettlementAsset: "USDC",
			TradedAt:        time.UnixMilli(4_000),
		})
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, 1, adapter.getExIDHit, "首次缺 oid 应按 oid 回查一次交易所原单")

		updated, err := tradeStore.GetOrder(ctx, "crypto", "ord-hl-su-1")
		require.NoError(t, err)
		require.Equal(t, "hl-oid-su-901", updated.ExchangeOrderID)
		require.Equal(t, "0.5", updated.FilledQuantity)
		require.Equal(t, string(orderdomain.Filled), updated.State)
		require.Equal(t, "0", updated.RemainingReservedQuantity, "全成交后 5000 USDC 预留必须全部释放")

		allOrders, _, err := tradeStore.ListOrders(ctx, "crypto", store.OrderQuery{TradingAccountID: "hl-acc-1", Limit: 50})
		require.NoError(t, err)
		require.Len(t, allOrders, 1, "不得误建 EXTERNAL 订单")

		logical, err := tradeStore.GetLogicalAccount(ctx, "crypto", "la-hl-usdc")
		require.NoError(t, err)
		require.True(t, logical.IsActive(), "自家单只带 oid 成交不得误停组合")
	})

	t.Run("WsFill 仅带 oid 分批成交本地 OPEN 无 oid 单且后续成交直走本地索引", func(t *testing.T) {
		tradeStore := openSyncStore(t)
		seedHyperliquidCloidSyncAccount(t, tradeStore)
		cloid := seedLocalHyperliquidOrder(t, tradeStore, "ord-hl-open-oid", "moox-hl-open-oid-only")

		adapter := &hlCloidAdapter{
			ordersByExID: map[string]exchange.Order{
				"hl-oid-open-777": {
					Market:          exchange.MarketTypeSwap,
					ExchangeOrderID: "hl-oid-open-777",
					ClientOrderID:   cloid,
					ExchangeSymbol:  "BTC",
					OrderType:       exchange.OrderTypeLimit,
					Side:            exchange.SideBuy,
					PositionSide:    exchange.PositionSideNet,
					Quantity:        shared.MustDecimal("0.5"),
					FilledQuantity:  shared.MustDecimal("0.2"),
					AveragePrice:    shared.MustDecimal("100000"),
					Status:          exchange.OrderStatusPartiallyFilled,
					CreatedAt:       time.UnixMilli(1_000),
					UpdatedAt:       time.UnixMilli(4_000),
				},
			},
		}
		service := Service{
			Store: tradeStore, Adapters: syncAdapterSource{adapter: adapter},
			SessionState: readySessionState(true),
			Fills:        &fillapply.Applier{Store: tradeStore},
			Now:          func() time.Time { return time.UnixMilli(6_000) },
		}

		applied1, err := service.ApplyFill(ctx, "hl-acc-1", exchange.Fill{
			Market: exchange.MarketTypeSwap, ExchangeTradeID: "hl-trade-o1",
			ExchangeOrderID: "hl-oid-open-777", ExchangeSymbol: "BTC",
			Side: exchange.SideBuy, PositionSide: exchange.PositionSideNet,
			Price: shared.MustDecimal("100000"), Quantity: shared.MustDecimal("0.2"),
			Fee: shared.MustDecimal("2"), FeeAsset: "USDC", SettlementAsset: "USDC",
			TradedAt: time.UnixMilli(4_000),
		})
		require.NoError(t, err)
		require.True(t, applied1)
		require.Equal(t, 1, adapter.getExIDHit)

		// 第二笔同 oid 成交应直接命中已绑定的本地订单，不再回查交易所。
		applied2, err := service.ApplyFill(ctx, "hl-acc-1", exchange.Fill{
			Market: exchange.MarketTypeSwap, ExchangeTradeID: "hl-trade-o2",
			ExchangeOrderID: "hl-oid-open-777", ExchangeSymbol: "BTC",
			Side: exchange.SideBuy, PositionSide: exchange.PositionSideNet,
			Price: shared.MustDecimal("100000"), Quantity: shared.MustDecimal("0.3"),
			Fee: shared.MustDecimal("3"), FeeAsset: "USDC", SettlementAsset: "USDC",
			TradedAt: time.UnixMilli(4_500),
		})
		require.NoError(t, err)
		require.True(t, applied2)
		require.Equal(t, 1, adapter.getExIDHit, "绑定 oid 后后续成交不得再回查交易所")

		updated, err := tradeStore.GetOrder(ctx, "crypto", "ord-hl-open-oid")
		require.NoError(t, err)
		require.Equal(t, "hl-oid-open-777", updated.ExchangeOrderID)
		require.Equal(t, "0.5", updated.FilledQuantity)
		require.Equal(t, string(orderdomain.Filled), updated.State)
		require.Equal(t, "0", updated.RemainingReservedQuantity)

		logical, err := tradeStore.GetLogicalAccount(ctx, "crypto", "la-hl-usdc")
		require.NoError(t, err)
		require.True(t, logical.IsActive())
	})

	t.Run("真实外部单带合法 cloid 导入时落库规范化 c_exchange_cloid", func(t *testing.T) {
		tradeStore := openSyncStore(t)
		seedHyperliquidCloidSyncAccount(t, tradeStore)
		extCloid := exchange.DeriveCloid("external-script-order-1")
		limitPrice := shared.MustDecimal("99000")

		adapter := &hlCloidAdapter{
			ordersByExID: map[string]exchange.Order{
				"hl-oid-ext-888": {
					Market:          exchange.MarketTypeSwap,
					ExchangeOrderID: "hl-oid-ext-888",
					ClientOrderID:   "  " + strings.ToUpper(extCloid) + "  ",
					ExchangeSymbol:  "BTC",
					OrderType:       exchange.OrderTypeLimit,
					LimitPrice:      &limitPrice,
					Side:            exchange.SideBuy,
					PositionSide:    exchange.PositionSideNet,
					Quantity:        shared.MustDecimal("0.1"),
					FilledQuantity:  shared.MustDecimal("0.1"),
					AveragePrice:    shared.MustDecimal("99000"),
					Status:          exchange.OrderStatusFilled,
					CreatedAt:       time.UnixMilli(2_000),
					UpdatedAt:       time.UnixMilli(4_000),
				},
			},
		}
		service := Service{
			Store: tradeStore, Adapters: syncAdapterSource{adapter: adapter},
			SessionState: readySessionState(true),
			Fills:        &fillapply.Applier{Store: tradeStore},
			Now:          func() time.Time { return time.UnixMilli(6_000) },
		}

		applied, err := service.ApplyFill(ctx, "hl-acc-1", exchange.Fill{
			Market: exchange.MarketTypeSwap, ExchangeTradeID: "hl-trade-ext-1",
			ExchangeOrderID: "hl-oid-ext-888", ExchangeSymbol: "BTC",
			Side: exchange.SideBuy, PositionSide: exchange.PositionSideNet,
			Price: shared.MustDecimal("99000"), Quantity: shared.MustDecimal("0.1"),
			Fee: shared.MustDecimal("1"), FeeAsset: "USDC", SettlementAsset: "USDC",
			TradedAt: time.UnixMilli(4_000),
		})
		require.NoError(t, err)
		require.True(t, applied)

		extOrder, err := tradeStore.GetOrderByExchangeCloid(ctx, "crypto", "hl-acc-1", extCloid)
		require.NoError(t, err)
		require.Equal(t, string(orderdomain.OwnerExternal), extOrder.OwnerType)
		require.Equal(t, extCloid, extOrder.ExchangeCloid)

		logical, err := tradeStore.GetLogicalAccount(ctx, "crypto", "la-hl-usdc")
		require.NoError(t, err)
		require.False(t, logical.IsActive(), "真实外部单仍须触发组合暂停保护")
	})

	t.Run("非 Hyperliquid 账户（如 Binance）外部单带 0x32hex 客户端单号时不写 c_exchange_cloid 且跨市场不冲突", func(t *testing.T) {
		tradeStore := openSyncStore(t)
		require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
			if err := tx.CreateTradingAccount(store.TradingAccountRecord{
				SpaceID: "crypto", TradingAccountID: "bn-acc-1", Name: "BN多市场",
				Exchange: string(exchange.ExchangeBinance), Markets: []string{"spot", "swap"},
				ExecutionMode: "LIVE", Environment: "PRODUCTION", CredentialSecretID: "sec-bn-1",
				SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
				LeverageSettings: store.LeverageSettings{"BTC-USDT-SWAP": "3"},
			}); err != nil {
				return err
			}
			for _, inst := range []store.InstrumentRecord{
				{
					Exchange: string(exchange.ExchangeBinance), Environment: "PRODUCTION",
					MarketType: "spot", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT",
					BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT", Linear: true,
					ContractValue: "1", ContractValueAsset: "BTC",
					ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001",
					PriceTick: "0.1", MinNotional: "10", Status: "TRADING",
				},
				{
					Exchange: string(exchange.ExchangeBinance), Environment: "PRODUCTION",
					MarketType: "swap", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
					BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT", Linear: true,
					ContractValue: "1", ContractValueAsset: "BTC",
					ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001",
					PriceTick: "0.1", MinNotional: "10", Status: "TRADING",
				},
			} {
				if err := tx.UpsertInstrument(inst); err != nil {
					return err
				}
			}
			return nil
		}))

		hexClientID := exchange.DeriveCloid("binance-same-hex-cid")
		limitPrice := shared.MustDecimal("95000")
		adapter := &hlCloidAdapter{}
		service := Service{
			Store: tradeStore, Adapters: syncAdapterSource{adapter: adapter},
			SessionState: readySessionState(true),
			Fills:        &fillapply.Applier{Store: tradeStore},
			Now:          func() time.Time { return time.UnixMilli(6_000) },
		}

		for idx, market := range []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap} {
			err := service.ApplyOrder(ctx, "bn-acc-1", exchange.Order{
				Market:          market,
				ExchangeOrderID: "bn-oid-" + string(market),
				ClientOrderID:   hexClientID,
				ExchangeSymbol:  "BTCUSDT",
				OrderType:       exchange.OrderTypeLimit,
				LimitPrice:      &limitPrice,
				Side:            exchange.SideBuy,
				PositionSide:    exchange.PositionSideNet,
				Quantity:        shared.MustDecimal("0.1"),
				Status:          exchange.OrderStatusOpen,
				CreatedAt:       time.UnixMilli(2_000 + int64(idx)),
				UpdatedAt:       time.UnixMilli(3_000 + int64(idx)),
			})
			require.NoError(t, err, "市场 %s 外部单不应撞 cloid 索引", market)
		}

		spotRec, err := tradeStore.GetOrderByClientID(ctx, "crypto", "bn-acc-1", exchange.MarketTypeSpot, hexClientID)
		require.NoError(t, err)
		require.Empty(t, spotRec.ExchangeCloid, "Binance 订单不得写 c_exchange_cloid")

		swapRec, err := tradeStore.GetOrderByClientID(ctx, "crypto", "bn-acc-1", exchange.MarketTypeSwap, hexClientID)
		require.NoError(t, err)
		require.Empty(t, swapRec.ExchangeCloid, "Binance 订单不得写 c_exchange_cloid")
	})
}
