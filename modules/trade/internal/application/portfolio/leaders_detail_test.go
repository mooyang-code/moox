package portfolio

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/position"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func TestQueryPositionPnlLeaders_Top10DustFilterAndNonCryptoRejection(t *testing.T) {
	ctx := context.Background()
	s := openPortfolioTestStore(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	nowMS := now.UnixMilli()
	target24h := nowMS - 24*klineHourMS

	seedLogicalWithSyncedEquity(t, s, "crypto", "la-1", "主组合", "PAPER", "USDT", "ta-1", "binance", []string{"spot", "swap"}, "100000", now)

	// 构造 12 个盈利标的、2 个亏损标的、1 个 <10 USDT 零头标的、1 个无公开 K 线标的。
	positions := []position.Position{
		{MarketType: "swap", TradingAccountID: "ta-1", InstrumentID: "DUST-USDT-SWAP", ExchangeSymbol: "DUSTUSDT", Asset: "DUST", SignedQuantity: "5", MarkPrice: "1"},
		{MarketType: "swap", TradingAccountID: "ta-1", InstrumentID: "MISSING-USDT-SWAP", ExchangeSymbol: "MISSINGUSDT", Asset: "MISSING", SignedQuantity: "100", MarkPrice: "10"},
		{MarketType: "swap", TradingAccountID: "ta-1", InstrumentID: "LOSE1-USDT-SWAP", ExchangeSymbol: "LOSE1USDT", Asset: "LOSE1", SignedQuantity: "10", MarkPrice: "80"},   // 跌 20 -> -200
		{MarketType: "swap", TradingAccountID: "ta-1", InstrumentID: "LOSE2-USDT-SWAP", ExchangeSymbol: "LOSE2USDT", Asset: "LOSE2", SignedQuantity: "-10", MarkPrice: "150"}, // 做空涨 50 -> -500
	}
	pastPrices := map[string]string{
		"LOSE1USDT": "100",
		"LOSE2USDT": "100",
	}
	for i := 1; i <= 12; i++ {
		sym := fmt.Sprintf("WIN%02dUSDT", i)
		asset := fmt.Sprintf("WIN%02d", i)
		// 涨幅递增，WIN12 盈利最大（100 * 12 = 1200），WIN01 最小（100 * 1 = 100）。
		curPrice := fmt.Sprintf("%d", 100+i)
		positions = append(positions, position.Position{
			MarketType: "swap", TradingAccountID: "ta-1",
			InstrumentID: asset + "-USDT-SWAP", ExchangeSymbol: sym, Asset: asset,
			SignedQuantity: "100", MarkPrice: curPrice,
		})
		pastPrices[sym] = "100"
	}

	klineStub := funcKlineClient{fn: func(_ context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
		p, ok := pastPrices[q.Symbol]
		if !ok {
			return nil, errors.New("not listed")
		}
		return []exchange.Kline{{
			OpenTime:  target24h - klineHourMS,
			CloseTime: target24h - 1,
			Open:      p,
			High:      p,
			Low:       p,
			Close:     p,
			Volume:    "100",
		}}, nil
	}}

	svc := &Service{
		Store:     s,
		Positions: stubPositions{byLogical: map[string][]position.Position{"la-1": positions}},
		Klines:    klineStub,
		Now:       func() time.Time { return now },
	}

	// 非加密货币空间直接拒绝。
	_, err := svc.QueryPositionPnlLeaders(ctx, PositionPnlLeadersQuery{
		SpaceID: "stockcn", LogicalAccountID: "la-1",
	})
	require.ErrorIs(t, err, store.ErrInvalidRecord)

	res, err := svc.QueryPositionPnlLeaders(ctx, PositionPnlLeadersQuery{
		SpaceID: "crypto", LogicalAccountID: "la-1", WindowHours: 24,
	})
	require.NoError(t, err)
	require.Equal(t, PnlLeadersDisclaimer, res.Note)
	require.Equal(t, int32(24), res.WindowHours)
	require.Len(t, res.Gainers, 10, "盈利榜最多返回前 10")
	require.Equal(t, "WIN12", res.Gainers[0].Asset)
	require.Equal(t, "1200", res.Gainers[0].EstimatedPnL.String())
	require.Equal(t, "WIN03", res.Gainers[9].Asset)

	require.Len(t, res.Losers, 2)
	require.Equal(t, "LOSE2", res.Losers[0].Asset, "亏损最多的排最前")
	require.Equal(t, "-500", res.Losers[0].EstimatedPnL.String())
	require.Equal(t, "LOSE1", res.Losers[1].Asset)
	require.Equal(t, "-200", res.Losers[1].EstimatedPnL.String())

	// MISSING 跳过，DUST(<10U) 被零头规则静默滤除不进 SkippedAssets。
	require.Equal(t, []string{"MISSING"}, res.SkippedAssets)

	// 缺现价回退（无 MarkPrice 时走公开 K 线最新收盘价）、同标的无价现货+有价永续不跨市场串场、以及外层取消报错。
	// 先将 ta-1 的 BTC 现货标记为受管持仓，使现货 0.5 + 永续 0.5 = 1.0 BTC 都被纳入榜单。
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot",
			ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
			BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
		}); err != nil {
			return err
		}
		return tx.SeedInstrumentSummaryForTest(store.InstrumentSummaryRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1",
			MarketType: "spot", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
			Managed: true, Quantity: shared.MustDecimal("0.5"), Cost: shared.MustDecimal("30000"),
			LastPrice: shared.MustDecimal("60000"), LastTradedAt: nowMS,
		})
	}))
	var queryMu sync.Mutex
	var queriedMarkets []exchange.MarketType
	var btcEndTimes []int64
	mixedSvc := &Service{
		Store: s,
		Positions: stubPositions{byLogical: map[string][]position.Position{
			"la-1": {
				// 缺现价现货 + 有现价永续（BTC）：应整体选中永续作为参考行情（不跨市场串场）。
				{MarketType: "spot", TradingAccountID: "ta-1", InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT", Asset: "BTC", SignedQuantity: "0.5"},
				{MarketType: "swap", TradingAccountID: "ta-1", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT", Asset: "BTC", SignedQuantity: "0.5", MarkPrice: "62000"},
				// 纯缺现价标的（ETH）：靠公开 K 线拉取现价（3100）与历史价（3000）得 +100。
				{MarketType: "swap", TradingAccountID: "ta-1", InstrumentID: "ETH-USDT-SWAP", ExchangeSymbol: "ETHUSDT", Asset: "ETH", SignedQuantity: "1"},
			},
		}},
		Klines: funcKlineClient{fn: func(_ context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
			queryMu.Lock()
			queriedMarkets = append(queriedMarkets, q.MarketType)
			if q.Symbol == "BTCUSDT" {
				btcEndTimes = append(btcEndTimes, q.EndTime)
			}
			queryMu.Unlock()
			if q.Symbol == "BTCUSDT" {
				return []exchange.Kline{{OpenTime: target24h - klineHourMS, CloseTime: target24h - 1, Close: "60000"}}, nil
			}
			if q.EndTime <= target24h {
				return []exchange.Kline{{OpenTime: target24h - klineHourMS, CloseTime: target24h - 1, Close: "3000"}}, nil
			}
			return []exchange.Kline{{OpenTime: nowMS - klineHourMS, CloseTime: nowMS - 1, Close: "3100"}}, nil
		}},
		Now: func() time.Time { return now },
	}
	mixedRes, err := mixedSvc.QueryPositionPnlLeaders(ctx, PositionPnlLeadersQuery{
		SpaceID: "crypto", LogicalAccountID: "la-1", WindowHours: 24,
	})
	require.NoError(t, err)
	require.Len(t, mixedRes.Gainers, 2)
	require.Equal(t, "BTC", mixedRes.Gainers[0].Asset)
	require.Equal(t, "2000", mixedRes.Gainers[0].EstimatedPnL.String())
	require.Equal(t, "ETH", mixedRes.Gainers[1].Asset)
	require.Equal(t, "100", mixedRes.Gainers[1].EstimatedPnL.String())
	require.NotEmpty(t, btcEndTimes)
	for _, endMS := range btcEndTimes {
		require.LessOrEqual(t, endMS, target24h, "pastEnd 不得超过 target24h，避免多拉未收盘 K 线")
	}
	for _, m := range queriedMarkets {
		require.Equal(t, exchange.MarketTypeSwap, m, "无价现货+有价永续时应统一走永续市场避免基差错配")
	}

	// 外层上下文取消时必须返回 error，不得伪装 SUCCESS + 空榜单。
	canceledCtx, cancelFn := context.WithCancel(ctx)
	cancelFn()
	_, err = mixedSvc.QueryPositionPnlLeaders(canceledCtx, PositionPnlLeadersQuery{
		SpaceID: "crypto", LogicalAccountID: "la-1", WindowHours: 24,
	})
	require.ErrorIs(t, err, context.Canceled)
}

func TestGetPositionAssetDetail_CostLineRuleFillsAndRetentionBoundary(t *testing.T) {
	ctx := context.Background()
	s := openPortfolioTestStore(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	nowMS := now.UnixMilli()

	// 1. 模拟盘组合（保留 5 天成交明细）与实盘组合（无模拟盘保留边界）。
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		for _, inst := range []store.InstrumentRecord{
			{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot",
				ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
				BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
				ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
			},
			{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap",
				ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SWAP",
				BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
				Linear: true, ContractValue: "1", ContractValueAsset: "BTC",
				ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
			},
			{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap",
				ExchangeSymbol: "ETHUSDT", InstrumentID: "ETH-USDT-SWAP",
				BaseAsset: "ETH", QuoteAsset: "USDT", SettlementAsset: "USDT",
				Linear: true, ContractValue: "1", ContractValueAsset: "ETH",
				ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
			},
		} {
			require.NoError(t, tx.UpsertInstrument(inst))
		}
		// 模拟盘组合（现货+永续，OrderRetentionDays = 5）。
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-paper", Name: "模拟主组",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-paper", Name: "模拟币安",
			Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "PAPER",
			Environment: "PAPER", SettlementAsset: "USDT", Status: "ENABLED",
			PaperConfig: &store.PaperAccountConfigRecord{
				SpaceID: "crypto", TradingAccountID: "ta-paper",
				InitialBalance: "10000", MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0", OrderRetentionDays: 5,
			},
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-paper", TradingAccountID: "ta-paper", Enabled: true, Priority: 1,
		}))
		require.NoError(t, tx.UpdateTradingAccountSnapshot("crypto", "ta-paper", store.TradingAccountSnapshot{
			Equity: "10000", AvailableFunds: "5000", UsedMargin: "0", MaintenanceMargin: "0", UnrealizedPnL: "0",
			ExchangeUpdatedAt: nowMS,
		}))
		require.NoError(t, tx.SeedInstrumentSummaryForTest(store.InstrumentSummaryRecord{
			SpaceID: "crypto", TradingAccountID: "ta-paper",
			MarketType: "spot", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
			Managed: true, Quantity: shared.MustDecimal("0.1"), Cost: shared.MustDecimal("5800"), LastPrice: shared.MustDecimal("60000"), LastTradedAt: nowMS,
		}))

		// 实盘组合（同时含实盘现货与实盘永续，验证实盘现货绝不返回成本线、实盘永续返回成本线）。
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-live", Name: "实盘主组",
			Environment: "PRODUCTION", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-live", Name: "实盘币安",
			Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "LIVE",
			Environment: "PRODUCTION", CredentialSecretID: "sec-1", SettlementAsset: "USDT", Status: "ENABLED",
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-live", TradingAccountID: "ta-live", Enabled: true, Priority: 1,
		}))
		require.NoError(t, tx.UpdateTradingAccountSnapshot("crypto", "ta-live", store.TradingAccountSnapshot{
			Equity: "20000", AvailableFunds: "10000", UsedMargin: "0", MaintenanceMargin: "0", UnrealizedPnL: "0",
			ExchangeUpdatedAt: nowMS,
		}))
		require.NoError(t, tx.SeedInstrumentSummaryForTest(store.InstrumentSummaryRecord{
			SpaceID: "crypto", TradingAccountID: "ta-live",
			MarketType: "spot", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
			Managed: true, Quantity: shared.MustDecimal("0.2"), Cost: shared.MustDecimal("11000"), LastPrice: shared.MustDecimal("60000"), LastTradedAt: nowMS,
		}))

		// 写入 BTC 成交与非 BTC 成交（验证按标的 SQL 过滤不串单）。
		for _, spec := range []struct {
			id, market, inst, sym, side, price string
			at                                 int64
		}{
			{"f-btc-1", "spot", "BTC-USDT-SPOT", "BTCUSDT", "BUY", "58000", nowMS - 2*dayMS},
			{"f-btc-2", "swap", "BTC-USDT-SWAP", "BTCUSDT", "SELL", "61000", nowMS - dayMS},
			{"f-eth-1", "swap", "ETH-USDT-SWAP", "ETHUSDT", "BUY", "3000", nowMS - dayMS},
		} {
			require.NoError(t, tx.CreateOrder(store.OrderRecord{
				SpaceID: "crypto", OrderID: "ord-" + spec.id, ClientOrderID: "cli-" + spec.id,
				LogicalAccountID: "la-paper", TradingAccountID: "ta-paper",
				Exchange: "binance", MarketType: spec.market, InstrumentID: spec.inst, ExchangeSymbol: spec.sym,
				Side: spec.side, PositionSide: "NET", OrderType: "MARKET", TimeInForce: "IOC",
				Quantity: "0.1", ReferencePrice: spec.price, State: "FILLED", OwnerType: "OPERATOR", OwnerID: "act-" + spec.id,
			}))
			_, err := tx.InsertFill(store.FillRecord{
				SpaceID: "crypto", FillID: spec.id, ExchangeTradeID: "ex-" + spec.id,
				OrderID: "ord-" + spec.id, TradingAccountID: "ta-paper", LogicalAccountID: "la-paper",
				Exchange: "binance", MarketType: spec.market, InstrumentID: spec.inst, ExchangeSymbol: spec.sym,
				Side: spec.side, PositionSide: "NET", Price: spec.price, Quantity: "0.1",
				Fee: "0.5", FeeAsset: "USDT", SettlementAsset: "USDT", RealizedPnL: "0", Role: "TAKER", TradedAt: spec.at,
			})
			require.NoError(t, err)
		}
		return nil
	}))

	upnl := "200"
	posStub := stubPositions{byLogical: map[string][]position.Position{
		"la-paper": {
			{MarketType: "spot", TradingAccountID: "ta-paper", InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT", Asset: "BTC", SignedQuantity: "0.1", EntryPrice: "58000", MarkPrice: "60000", UnrealizedPnL: &upnl},
		},
		"la-live": {
			// 实盘现货：即使上游意外带了 EntryPrice，也必须严格隐藏成本线。
			{MarketType: "spot", TradingAccountID: "ta-live", InstrumentID: "BTC-USDT-SPOT", ExchangeSymbol: "BTCUSDT", Asset: "BTC", SignedQuantity: "0.2", EntryPrice: "55000", MarkPrice: "60000", UnrealizedPnL: &upnl},
			// 实盘永续：必须保留成本线。
			{MarketType: "swap", TradingAccountID: "ta-live", InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT", Asset: "BTC", SignedQuantity: "-0.1", EntryPrice: "61000", MarkPrice: "60000", UnrealizedPnL: &upnl},
		},
	}}

	klineStub := funcKlineClient{fn: func(_ context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
		require.Equal(t, "1h", q.Interval)
		return []exchange.Kline{
			{OpenTime: nowMS - 2*klineHourMS, CloseTime: nowMS - klineHourMS - 1, Open: "59000", High: "60500", Low: "58800", Close: "60000", Volume: "50"},
			{OpenTime: nowMS - klineHourMS, CloseTime: nowMS - 1, Open: "60000", High: "61000", Low: "59900", Close: "60800", Volume: "60"},
		}, nil
	}}

	svc := &Service{
		Store:     s,
		Positions: posStub,
		Klines:    klineStub,
		Now:       func() time.Time { return now },
	}

	// 1. 模拟盘复盘（查 7 天 > 5 天保留期）：应返回保留边界、提示文案、模拟盘现货成本线与 2 条 BTC 成交（不含 ETH）。
	paperRes, err := svc.GetPositionAssetDetail(ctx, PositionAssetDetailQuery{
		SpaceID: "crypto", Asset: "BTC-USDT-SWAP", LogicalAccountID: "la-paper", Days: 7,
	})
	require.NoError(t, err)
	require.Equal(t, "BTC", paperRes.Asset)
	require.Len(t, paperRes.Klines, 2)
	require.Len(t, paperRes.Holdings, 1)
	require.True(t, paperRes.Holdings[0].ShowCostLine, "模拟盘现货允许画成本线")
	require.NotNil(t, paperRes.Holdings[0].EntryPrice)
	require.Equal(t, "58000", paperRes.Holdings[0].EntryPrice.String())
	require.Len(t, paperRes.Fills, 2)
	require.Equal(t, "f-btc-1", paperRes.Fills[0].FillID)
	require.Equal(t, "f-btc-2", paperRes.Fills[1].FillID)
	require.Equal(t, nowMS-5*dayMS, paperRes.FillRetentionBoundaryAt)
	require.Equal(t, int32(5), paperRes.FillRetentionDays)
	require.Contains(t, paperRes.FillRetentionNote, "5 天")

	// 2. 实盘复盘：实盘现货不给成本线，实盘永续给成本线，且无模拟盘保留边界。
	liveRes, err := svc.GetPositionAssetDetail(ctx, PositionAssetDetailQuery{
		SpaceID: "crypto", Asset: "BTC", LogicalAccountID: "la-live", Days: 7,
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), liveRes.FillRetentionBoundaryAt)
	require.Empty(t, liveRes.FillRetentionNote)
	require.Len(t, liveRes.Holdings, 2)
	// 按 MarketType 升序：spot 在前，swap 在后。
	require.Equal(t, "spot", liveRes.Holdings[0].MarketType)
	require.False(t, liveRes.Holdings[0].ShowCostLine, "实盘现货不得画成本线")
	require.Nil(t, liveRes.Holdings[0].EntryPrice)
	require.Nil(t, liveRes.Holdings[0].UnrealizedPnL)

	require.Equal(t, "swap", liveRes.Holdings[1].MarketType)
	require.True(t, liveRes.Holdings[1].ShowCostLine, "实盘永续必须画成本线")
	require.NotNil(t, liveRes.Holdings[1].EntryPrice)
	require.Equal(t, "61000", liveRes.Holdings[1].EntryPrice.String())

	// 3. 非加密货币空间与非法 asset（"-spot" / "-" / "-USDT" / "-usdt-spot" / 含空白）均拒绝。
	_, err = svc.GetPositionAssetDetail(ctx, PositionAssetDetailQuery{
		SpaceID: "stockhk", Asset: "00700.XHKG", LogicalAccountID: "la-paper",
	})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	for _, badAsset := range []string{"-spot", "-", "-USDT", "-usdt-spot", "BTC USDT", "  "} {
		_, err = svc.GetPositionAssetDetail(ctx, PositionAssetDetailQuery{
			SpaceID: "crypto", Asset: badAsset, LogicalAccountID: "la-paper",
		})
		require.ErrorIsf(t, err, store.ErrInvalidRecord, "非法 asset %q 应返回 ErrInvalidRecord", badAsset)
	}

	// 4. 窗口短于模拟盘保留天数（Days=3 < 5天保留）时 FillRetentionNote 为空。
	shortPaperRes, err := svc.GetPositionAssetDetail(ctx, PositionAssetDetailQuery{
		SpaceID: "crypto", Asset: "BTC", LogicalAccountID: "la-paper", Days: 3,
	})
	require.NoError(t, err)
	require.Equal(t, int32(5), shortPaperRes.FillRetentionDays)
	require.Empty(t, shortPaperRes.FillRetentionNote)

	// 5. 多模拟盘组合（保留 5 天 + 15 天）取最短正保留期并给混合提示；设为 0（不清理）则无保留边界。
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-paper-long", Name: "15天保留组",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-paper-long", Name: "模拟15天",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			Environment: "PAPER", SettlementAsset: "USDT", Status: "ENABLED",
			PaperConfig: &store.PaperAccountConfigRecord{
				SpaceID: "crypto", TradingAccountID: "ta-paper-long",
				InitialBalance: "10000", MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0", OrderRetentionDays: 15,
			},
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-paper-long", TradingAccountID: "ta-paper-long", Enabled: true, Priority: 1,
		}))

		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-paper-forever", Name: "不清理组",
			Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "测试",
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-paper-forever", Name: "模拟不清理",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			Environment: "PAPER", SettlementAsset: "USDT", Status: "ENABLED",
			PaperConfig: &store.PaperAccountConfigRecord{
				SpaceID: "crypto", TradingAccountID: "ta-paper-forever",
				InitialBalance: "10000", MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0", OrderRetentionDays: 0,
			},
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-paper-forever", TradingAccountID: "ta-paper-forever", Enabled: true, Priority: 1,
		}))
		return nil
	}))
	mixedPaperRes, err := svc.GetPositionAssetDetail(ctx, PositionAssetDetailQuery{
		SpaceID: "crypto", Asset: "BTC", Environment: "PAPER", Days: 10,
	})
	require.NoError(t, err)
	require.Equal(t, int32(5), mixedPaperRes.FillRetentionDays)
	require.Contains(t, mixedPaperRes.FillRetentionNote, "可能不完整")

	foreverRes, err := svc.GetPositionAssetDetail(ctx, PositionAssetDetailQuery{
		SpaceID: "crypto", Asset: "BTC", LogicalAccountID: "la-paper-forever", Days: 30,
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), foreverRes.FillRetentionBoundaryAt)
	require.Empty(t, foreverRes.FillRetentionNote)

	// 6. 同前缀不同标的（BTCB-USDT-SPOT / BTCDOM-USDT-SWAP）成交不得混入 BTC 查询；
	// 且 ListFillsByLogicalAccounts 截断时保留最新成交（而非最旧成交）并按升序返回。
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		for _, decoys := range []struct {
			id, market, inst, sym, base string
		}{
			{"btcb", "spot", "BTCB-USDT-SPOT", "BTCBUSDT", "BTCB"},
			{"btcdom", "swap", "BTCDOM-USDT-SWAP", "BTCDOMUSDT", "BTCDOM"},
		} {
			instRec := store.InstrumentRecord{
				Exchange: "binance", Environment: "PRODUCTION", MarketType: decoys.market,
				ExchangeSymbol: decoys.sym, InstrumentID: decoys.inst,
				BaseAsset: decoys.base, QuoteAsset: "USDT", SettlementAsset: "USDT",
				ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
			}
			if decoys.market == "swap" {
				instRec.Linear = true
				instRec.ContractValue = "1"
				instRec.ContractValueAsset = decoys.base
			}
			require.NoError(t, tx.UpsertInstrument(instRec))
			require.NoError(t, tx.CreateOrder(store.OrderRecord{
				SpaceID: "crypto", OrderID: "o-" + decoys.id, ClientOrderID: "c-" + decoys.id,
				TradingAccountID: "ta-paper", LogicalAccountID: "la-paper",
				Exchange: "binance", OwnerType: "OPERATOR", OwnerID: "op-" + decoys.id,
				MarketType: decoys.market, InstrumentID: decoys.inst, ExchangeSymbol: decoys.sym,
				Side: "BUY", PositionSide: "NET", OrderType: "MARKET", TimeInForce: "IOC", State: "FILLED",
				Quantity: "1", ReferencePrice: "100",
			}))
			_, err := tx.InsertFill(store.FillRecord{
				SpaceID: "crypto", FillID: "f-" + decoys.id, ExchangeTradeID: "ex-" + decoys.id,
				OrderID: "o-" + decoys.id, TradingAccountID: "ta-paper", LogicalAccountID: "la-paper",
				Exchange: "binance", MarketType: decoys.market, InstrumentID: decoys.inst, ExchangeSymbol: decoys.sym,
				Side: "BUY", PositionSide: "NET", Quantity: "1", Price: "100",
				Fee: "0.1", FeeAsset: "USDT", SettlementAsset: "USDT", RealizedPnL: "0", Role: "TAKER",
				TradedAt: nowMS - time.Hour.Milliseconds(),
			})
			require.NoError(t, err)
		}
		return nil
	}))
	btcOnlyFills, _, err := s.ReadOnly().ListFillsByLogicalAccounts(ctx, "crypto", []string{"la-paper"}, "BTC", nowMS-7*dayMS, nowMS, 20)
	require.NoError(t, err)
	require.Len(t, btcOnlyFills, 2, "BTCB/BTCDOM 成交不得混入 BTC 成交列表")
	require.Equal(t, "f-btc-1", btcOnlyFills[0].FillID)
	require.Equal(t, "f-btc-2", btcOnlyFills[1].FillID)

	newestOnly, truncated, err := s.ReadOnly().ListFillsByLogicalAccounts(ctx, "crypto", []string{"la-paper"}, "BTC", nowMS-7*dayMS, nowMS, 1)
	require.NoError(t, err)
	require.True(t, truncated)
	require.Len(t, newestOnly, 1)
	require.Equal(t, "f-btc-2", newestOnly[0].FillID, "截断时必须保留最新成交 f-btc-2 而非最旧成交 f-btc-1")
}
