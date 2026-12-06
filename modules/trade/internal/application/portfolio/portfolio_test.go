package portfolio

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	"github.com/mooyang-code/moox/modules/trade/internal/application/position"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type stubPositions struct {
	byLogical map[string][]position.Position
}

func (s stubPositions) List(_ context.Context, req position.ListRequest) ([]position.Position, error) {
	return append([]position.Position(nil), s.byLogical[req.LogicalAccountID]...), nil
}

type stubQuoteAdapter struct {
	execution.ExecutionAdapter
	quotes map[exchange.SymbolKey]shared.Decimal
	now    time.Time
}

func (a stubQuoteAdapter) GetReferencePrice(_ context.Context, key exchange.SymbolKey) (exchange.ReferencePrice, error) {
	price, ok := a.quotes[key]
	if !ok {
		return exchange.ReferencePrice{}, errors.New("quote unavailable")
	}
	return exchange.ReferencePrice{Price: price, UpdatedAt: a.now}, nil
}

type stubAdapterSource struct {
	adapters map[string]execution.ExecutionAdapter
}

func (s stubAdapterSource) Adapter(tradingAccountID string) (execution.ExecutionAdapter, error) {
	a, ok := s.adapters[tradingAccountID]
	if !ok {
		return nil, errors.New("adapter not found")
	}
	return a, nil
}

func openPortfolioTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func seedLogicalWithSyncedEquity(
	t *testing.T,
	s *store.Store,
	spaceID, logicalID, name, env, settlement, tradingID, exchangeName string,
	markets []string,
	equity string,
	now time.Time,
) {
	t.Helper()
	require.NoError(t, s.Transaction(context.Background(), func(tx *store.Tx) error {
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: spaceID, LogicalAccountID: logicalID, Name: name,
			Environment: env, SettlementAsset: settlement, PauseReason: "测试",
		}))
		if tradingID != "" {
			acct := store.TradingAccountRecord{
				SpaceID: spaceID, TradingAccountID: tradingID, Name: tradingID,
				Exchange: exchangeName, Markets: markets, ExecutionMode: "PAPER",
				Environment: env, SettlementAsset: settlement, Status: "ENABLED",
				PaperConfig: &store.PaperAccountConfigRecord{
					SpaceID: spaceID, TradingAccountID: tradingID,
					InitialBalance: "10000", MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0", OrderRetentionDays: 5,
				},
			}
			require.NoError(t, tx.CreateTradingAccount(acct))
			require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
				SpaceID: spaceID, LogicalAccountID: logicalID, TradingAccountID: tradingID, Enabled: true, Priority: 1,
			}))
			if equity != "" {
				require.NoError(t, tx.UpdateTradingAccountSnapshot(spaceID, tradingID, store.TradingAccountSnapshot{
					// 结算币余额与快照权益一致：线上快照里的权益就是按余额用统一公式算出来的。
					Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: settlement, Total: equity, Available: equity}},
					Equity:            equity,
					AvailableFunds:    equity,
					UsedMargin:        "0",
					MaintenanceMargin: "0",
					UnrealizedPnL:     "0",
					ExchangeUpdatedAt: now.UnixMilli(),
				}))
			}
		}
		return nil
	}))
}

func TestPortfolioTagCRUDHomogeneityRollbackAndSpaceIsolation(t *testing.T) {
	ctx := context.Background()
	s := openPortfolioTestStore(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	seedLogicalWithSyncedEquity(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT", "ta-1", "binance", []string{"spot", "swap"}, "10000", now)
	seedLogicalWithSyncedEquity(t, s, "crypto", "la-2", "组合二", "PAPER", "USDT", "ta-2", "binance", []string{"swap"}, "10000", now)
	seedLogicalWithSyncedEquity(t, s, "crypto", "la-prod", "实盘组合", "PRODUCTION", "USDT", "", "binance", []string{"swap"}, "", now)
	seedLogicalWithSyncedEquity(t, s, "stockcn", "cn-1", "A股组合", "PAPER", "CNY", "", "ashare", []string{"equity"}, "", now)

	svc := &Service{
		Store:                         s,
		ConcentrationWarningThreshold: 99.0, // 超上界回退默认 0.30
		Now:                           func() time.Time { return now },
	}
	require.Equal(t, DefaultConcentrationWarningThreshold, svc.concentrationThreshold())
	require.Equal(t, DefaultConcentrationWarningThreshold, (&Service{ConcentrationWarningThreshold: math.NaN()}).concentrationThreshold())

	// CreateTag 传入异构或跨空间成员时必须整事务回滚，不能残留空标签。
	_, err := svc.CreateTag(ctx, CreateTagCommand{
		SpaceID: "crypto", Name: "应回滚标签", LogicalAccountIDs: []string{"la-1", "la-prod"},
	})
	require.ErrorIs(t, err, store.ErrPortfolioTagInhomogeneous)
	_, err = svc.CreateTag(ctx, CreateTagCommand{
		SpaceID: "crypto", Name: "跨空间成员", LogicalAccountIDs: []string{"cn-1"},
	})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	require.Contains(t, err.Error(), "组合账户")

	afterRollback, err := svc.ListTags(ctx, "crypto")
	require.NoError(t, err)
	require.Empty(t, afterRollback, "创建失败必须完整回滚不得残留空标签")

	// 创建带初始成员的标签。
	created, err := svc.CreateTag(ctx, CreateTagCommand{
		SpaceID: "crypto", Name: "趋势组", Description: "CTA", Color: "#165dff",
		LogicalAccountIDs: []string{"la-2", "la-1"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, created.TagID)
	require.Equal(t, []string{"la-1", "la-2"}, created.LogicalAccountIDs)
	require.Equal(t, "PAPER", created.Environment)
	require.Equal(t, "USDT", created.SettlementAsset)

	// 重名返回 ErrPortfolioTagNameTaken。
	_, err = svc.CreateTag(ctx, CreateTagCommand{SpaceID: "crypto", Name: "趋势组"})
	require.ErrorIs(t, err, store.ErrPortfolioTagNameTaken)

	// 跨空间隔离：stockcn 不能更新、修改成员或删除 crypto 的标签。
	_, err = svc.UpdateTag(ctx, UpdateTagCommand{SpaceID: "stockcn", TagID: created.TagID, Name: "越权改名"})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, err = svc.SetTagMembers(ctx, "stockcn", created.TagID, []string{"cn-1"})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.ErrorIs(t, svc.DeleteTag(ctx, "stockcn", created.TagID), gorm.ErrRecordNotFound)

	// 异构环境成员绑定失败，且原子保持原成员。
	_, err = svc.SetTagMembers(ctx, "crypto", created.TagID, []string{"la-1", "la-prod"})
	require.ErrorIs(t, err, store.ErrPortfolioTagInhomogeneous)

	// 更新标签元信息并列出。
	updated, err := svc.UpdateTag(ctx, UpdateTagCommand{
		SpaceID: "crypto", TagID: created.TagID, Name: "趋势主组", Description: "更新后", Color: "#00b42a",
	})
	require.NoError(t, err)
	require.Equal(t, "趋势主组", updated.Name)
	require.Equal(t, []string{"la-1", "la-2"}, updated.LogicalAccountIDs)

	tags, err := svc.ListTags(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, tags, 1)
	require.Equal(t, "PAPER", tags[0].Environment)

	// 删除标签后再查不存在。
	require.NoError(t, svc.DeleteTag(ctx, "crypto", created.TagID))
	require.ErrorIs(t, svc.DeleteTag(ctx, "crypto", created.TagID), gorm.ErrRecordNotFound)
}

// TestQueryCrossAccountExposure_RealPositionQueryAndManagedAlignment 使用真实 *position.Query 端到端验证：
// 1. 多稳定币保证金、BNB 保留、保证金币、非受管现货均被排除；
// 2. 受管现货、套利底仓与永续合约正确归并；
// 3. 统一账户借币（Total - Borrowed）与纯借币空头（Total==0, Borrowed>0）正确扣减；
// 4. 停用成员不混入敞口；
// 5. crypto、stockcn、stockhk、stockus（含带点代码 BRK.B.XNYS）四个空间全部对齐。
func TestQueryCrossAccountExposure_RealPositionQueryAndManagedAlignment(t *testing.T) {
	ctx := context.Background()
	s := openPortfolioTestStore(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	fundSettingsJSON := `{
		"stablecoin_margin": {"USDT": "0.5", "USDC": "0.5"},
		"bnb_reserve_amount": "100",
		"margin_coins": {"WBETH": "2000"},
		"arbitrage_base_assets": ["ETH", "ARB"]
	}`

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		// 标的表（含现货/稳定币/BNB/WBETH/非受管 DOGE 与 A/港/美股 MIC 后缀标的）。
		for _, inst := range []store.InstrumentRecord{
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT", BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "ETHUSDT", InstrumentID: "ETH-USDT-SPOT", BaseAsset: "ETH", QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "USDCUSDT", InstrumentID: "USDC-USDT-SPOT", BaseAsset: "USDC", QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.0001", Status: "TRADING"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "BNBUSDT", InstrumentID: "BNB-USDT-SPOT", BaseAsset: "BNB", QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "0.01", MinExchangeQuantity: "0.01", PriceTick: "0.1", Status: "TRADING"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "WBETHUSDT", InstrumentID: "WBETH-USDT-SPOT", BaseAsset: "WBETH", QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "DOGEUSDT", InstrumentID: "DOGE-USDT-SPOT", BaseAsset: "DOGE", QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.0001", Status: "TRADING"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "LTCUSDT", InstrumentID: "LTC-USDT-SPOT", BaseAsset: "LTC", QuoteAsset: "USDT", SettlementAsset: "USDT", ExchangeQuantityStep: "0.01", MinExchangeQuantity: "0.01", PriceTick: "0.01", Status: "TRADING"},
			{Exchange: "ashare", Environment: "PRODUCTION", MarketType: "equity", ExchangeSymbol: "600519.XSHG", InstrumentID: "600519.XSHG", BaseAsset: "600519.XSHG", QuoteAsset: "CNY", SettlementAsset: "CNY", ExchangeQuantityStep: "100", MinExchangeQuantity: "100", PriceTick: "0.01", Status: "TRADING"},
			{Exchange: "hkex", Environment: "PRODUCTION", MarketType: "equity", ExchangeSymbol: "00700.XHKG", InstrumentID: "00700.XHKG", BaseAsset: "00700.XHKG", QuoteAsset: "HKD", SettlementAsset: "HKD", ExchangeQuantityStep: "100", MinExchangeQuantity: "100", PriceTick: "0.1", Status: "TRADING"},
			{Exchange: "usstock", Environment: "PRODUCTION", MarketType: "equity", ExchangeSymbol: "AAPL.XNAS", InstrumentID: "AAPL.XNAS", BaseAsset: "AAPL.XNAS", QuoteAsset: "USD", SettlementAsset: "USD", ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.01", Status: "TRADING"},
			{Exchange: "usstock", Environment: "PRODUCTION", MarketType: "equity", ExchangeSymbol: "BRK.B.XNYS", InstrumentID: "BRK.B.XNYS", BaseAsset: "BRK.B.XNYS", QuoteAsset: "USD", SettlementAsset: "USD", ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.01", Status: "TRADING"},
		} {
			require.NoError(t, tx.UpsertInstrument(inst))
		}

		// Crypto 组合 la-1（含资金设置与启用成员 ta-1、停用成员 ta-disabled）。
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "加密主组合",
			Environment: "PAPER", SettlementAsset: "USDT", FundSettingsJSON: fundSettingsJSON, PauseReason: "测试",
		}))
		for _, taID := range []string{"ta-1", "ta-disabled"} {
			require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
				SpaceID: "crypto", TradingAccountID: taID, Name: taID,
				Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "PAPER",
				Environment: "PAPER", SettlementAsset: "USDT", Status: "ENABLED",
				Ready: true, LastSyncAt: now.UnixMilli(),
				PaperConfig: &store.PaperAccountConfigRecord{
					SpaceID: "crypto", TradingAccountID: taID,
					InitialBalance: "10000", MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0", OrderRetentionDays: 5,
				},
			}))
		}
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-1", Enabled: true, Priority: 1,
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-disabled", Enabled: false, Priority: 2,
		}))

		// ta-1 快照：
		// - USDT=5000（结算币现金，排除）
		// - USDC=5000（稳定币保证金，排除）
		// - BNB=1（BNB 保留，排除）
		// - WBETH=1（保证金币，排除，但 2000 固定值计入总权益 => 总权益 18000 + 2000 = 20000）
		// - DOGE=10000（非受管现货，未成交过且不在目标，排除）
		// - BTC: Total=0.3, Borrowed=0.1 -> 净现货 +0.2 @ 60000 = +12000（受管：有成交汇总）
		// - ETH: Total=2 -> 套利底仓 +2 @ 3000 = +6000（靠 ArbitrageBaseAssets 纳入）
		// - ARB: Total=10, Borrowed=2（无 ARBUSDT 现货标的，靠 ArbitrageBaseAssets 纳入并扣减借币得 +8，与下方 ARB-USDT-SWAP -8 对冲，标 ValuationIncomplete）
		// - LTC: Total=0, Borrowed=5 -> 纯借币空头 -5（受管：有成交汇总，无价标 ValuationIncomplete）
		require.NoError(t, tx.UpdateTradingAccountSnapshot("crypto", "ta-1", store.TradingAccountSnapshot{
			Balances: []store.AssetBalance{
				{Wallet: "UNIFIED", Asset: "USDT", Total: "5000", Available: "5000"},
				{Wallet: "UNIFIED", Asset: "USDC", Total: "5000", Available: "5000"},
				{Wallet: "UNIFIED", Asset: "BNB", Total: "1", Available: "1"},
				{Wallet: "UNIFIED", Asset: "WBETH", Total: "1", Available: "1"},
				{Wallet: "UNIFIED", Asset: "DOGE", Total: "10000", Available: "10000"},
				{Wallet: "UNIFIED", Asset: "BTC", Total: "0.3", Available: "0.3", Borrowed: "0.1"},
				{Wallet: "UNIFIED", Asset: "ETH", Total: "2", Available: "2"},
				{Wallet: "UNIFIED", Asset: "ARB", Total: "10", Available: "10", Borrowed: "2"},
				{Wallet: "UNIFIED", Asset: "LTC", Total: "0", Available: "0", Borrowed: "5"},
			},
			Equity: "18000", AvailableFunds: "5000", UsedMargin: "0", MaintenanceMargin: "0", UnrealizedPnL: "0",
			ExchangeUpdatedAt: now.UnixMilli(),
		}))
		// 将 BTC、LTC 以及曾经成交过的 USDC、BNB、WBETH 均标为 Managed=true，确保后者真正由资金设置排除规则生效而非“未受管”兜底。
		for _, spec := range []struct{ sym, inst string }{
			{"BTCUSDT", "BTC-USDT-SPOT"},
			{"LTCUSDT", "LTC-USDT-SPOT"},
			{"USDCUSDT", "USDC-USDT-SPOT"},
			{"BNBUSDT", "BNB-USDT-SPOT"},
			{"WBETHUSDT", "WBETH-USDT-SPOT"},
		} {
			require.NoError(t, tx.SeedInstrumentSummaryForTest(store.InstrumentSummaryRecord{
				SpaceID: "crypto", TradingAccountID: "ta-1",
				MarketType: "spot", ExchangeSymbol: spec.sym, InstrumentID: spec.inst,
				Managed: true, Quantity: shared.MustDecimal("1"), Cost: shared.MustDecimal("100"),
				LastPrice: shared.MustDecimal("100"), LastTradedAt: now.UnixMilli(),
			}))
		}
		// ta-1 永续空头 ETH -2 @ 3000 = -6000（与套利底仓现货 +2 完全对冲）；
		// 永续空头 ARB -8 @ 1000 = -8000（与缺现货标的的 ARB 现货 Total=10, Borrowed=2 净多 +8 完全对冲，检验不发生借币方向反转与误报超阈值）。
		require.NoError(t, tx.UpsertPosition(store.PositionRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1", MarketType: "swap",
			InstrumentID: "ETH-USDT-SWAP", ExchangeSymbol: "ETHUSDT", PositionSide: "NET",
			SignedQuantity: "-2", EntryPrice: "3000", MarkPrice: "3000", Leverage: "1", ExchangeUpdatedAt: now.UnixMilli(),
		}))
		require.NoError(t, tx.UpsertPosition(store.PositionRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1", MarketType: "swap",
			InstrumentID: "ARB-USDT-SWAP", ExchangeSymbol: "ARBUSDT", PositionSide: "NET",
			SignedQuantity: "-8", EntryPrice: "1000", MarkPrice: "1000", Leverage: "1", ExchangeUpdatedAt: now.UnixMilli(),
		}))
		// ta-disabled 停用成员遗留永续持仓：必须被排除，不污染敞口分子。
		require.NoError(t, tx.UpsertPosition(store.PositionRecord{
			SpaceID: "crypto", TradingAccountID: "ta-disabled", MarketType: "swap",
			InstrumentID: "XRP-USDT-SWAP", ExchangeSymbol: "XRPUSDT", PositionSide: "NET",
			SignedQuantity: "10000", EntryPrice: "1", MarkPrice: "1", Leverage: "1", ExchangeUpdatedAt: now.UnixMilli(),
		}))

		// 三个股票空间（A 股、港股、美股含 BRK.B.XNYS）。
		// cash 取“声明权益 − 持仓市值”，让按余额重算的权益与 eq 一致：
		// A 股 100×500=50000、港股 200×400=80000、美股 100×200+50×450=42500。
		for _, sp := range []struct {
			space, la, ta, exch, asset, eq, cash string
			holdings                             []struct{ sym, qty string }
		}{
			{"stockcn", "cn-1", "ta-cn", "ashare", "CNY", "100000", "50000", []struct{ sym, qty string }{{"600519.XSHG", "100"}}},
			{"stockhk", "hk-1", "ta-hk", "hkex", "HKD", "200000", "120000", []struct{ sym, qty string }{{"00700.XHKG", "200"}}},
			{"stockus", "us-1", "ta-us", "usstock", "USD", "100000", "57500", []struct{ sym, qty string }{{"AAPL.XNAS", "100"}, {"BRK.B.XNYS", "50"}}},
		} {
			require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
				SpaceID: sp.space, LogicalAccountID: sp.la, Name: sp.la,
				Environment: "PAPER", SettlementAsset: sp.asset, PauseReason: "测试",
			}))
			require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
				SpaceID: sp.space, TradingAccountID: sp.ta, Name: sp.ta,
				Exchange: sp.exch, Markets: []string{"equity"}, ExecutionMode: "PAPER",
				Environment: "PAPER", SettlementAsset: sp.asset, Status: "ENABLED",
				Ready: true, LastSyncAt: now.UnixMilli(),
				PaperConfig: &store.PaperAccountConfigRecord{
					SpaceID: sp.space, TradingAccountID: sp.ta,
					InitialBalance: sp.eq, MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0", OrderRetentionDays: 5,
				},
			}))
			require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
				SpaceID: sp.space, LogicalAccountID: sp.la, TradingAccountID: sp.ta, Enabled: true, Priority: 1,
			}))
			bals := []store.AssetBalance{{Wallet: "UNIFIED", Asset: sp.asset, Total: sp.cash, Available: sp.cash}}
			for _, h := range sp.holdings {
				bals = append(bals, store.AssetBalance{Wallet: "UNIFIED", Asset: h.sym, Total: h.qty, Available: h.qty})
				require.NoError(t, tx.SeedInstrumentSummaryForTest(store.InstrumentSummaryRecord{
					SpaceID: sp.space, TradingAccountID: sp.ta,
					MarketType: "equity", ExchangeSymbol: h.sym, InstrumentID: h.sym,
					Managed: true, Quantity: shared.MustDecimal(h.qty), Cost: shared.MustDecimal("1000"),
					LastPrice: shared.MustDecimal("100"), LastTradedAt: now.UnixMilli(),
				}))
			}
			require.NoError(t, tx.UpdateTradingAccountSnapshot(sp.space, sp.ta, store.TradingAccountSnapshot{
				Balances: bals, Equity: sp.eq, AvailableFunds: sp.cash, UsedMargin: "0", MaintenanceMargin: "0", UnrealizedPnL: "0",
				ExchangeUpdatedAt: now.UnixMilli(),
			}))
		}
		return nil
	}))

	adapters := stubAdapterSource{adapters: map[string]execution.ExecutionAdapter{
		"ta-1": stubQuoteAdapter{now: now, quotes: map[exchange.SymbolKey]shared.Decimal{
			exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTCUSDT"):   shared.MustDecimal("60000"),
			exchange.NewSymbolKey(exchange.MarketTypeSpot, "ETHUSDT"):   shared.MustDecimal("3000"),
			exchange.NewSymbolKey(exchange.MarketTypeSpot, "USDCUSDT"):  shared.MustDecimal("1"),
			exchange.NewSymbolKey(exchange.MarketTypeSpot, "BNBUSDT"):   shared.MustDecimal("600"),
			exchange.NewSymbolKey(exchange.MarketTypeSpot, "WBETHUSDT"): shared.MustDecimal("3200"),
			exchange.NewSymbolKey(exchange.MarketTypeSpot, "DOGEUSDT"):  shared.MustDecimal("0.2"),
		}},
		"ta-cn": stubQuoteAdapter{now: now, quotes: map[exchange.SymbolKey]shared.Decimal{
			exchange.NewSymbolKey(exchange.MarketTypeEquity, "600519.XSHG"): shared.MustDecimal("500"),
		}},
		"ta-hk": stubQuoteAdapter{now: now, quotes: map[exchange.SymbolKey]shared.Decimal{
			exchange.NewSymbolKey(exchange.MarketTypeEquity, "00700.XHKG"): shared.MustDecimal("400"),
		}},
		"ta-us": stubQuoteAdapter{now: now, quotes: map[exchange.SymbolKey]shared.Decimal{
			exchange.NewSymbolKey(exchange.MarketTypeEquity, "AAPL.XNAS"):  shared.MustDecimal("200"),
			exchange.NewSymbolKey(exchange.MarketTypeEquity, "BRK.B.XNYS"): shared.MustDecimal("450"),
		}},
	}}

	svc := &Service{
		Store:                         s,
		Positions:                     &position.Query{Store: s.ReadOnly(), Adapters: adapters},
		Equity:                        &equityapp.Service{Store: s, Adapters: adapters, Now: func() time.Time { return now }},
		ConcentrationWarningThreshold: 0.30,
		Now:                           func() time.Time { return now },
	}
	cryptoRes, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{
		SpaceID: "crypto", Environment: "PAPER",
	})
	require.NoError(t, err)
	// 总权益 = 18000（快照） + 2000（保证金币 WBETH 固定值） = 20000。
	require.Equal(t, "20000", cryptoRes.TotalEquity.String())
	require.False(t, cryptoRes.TotalEquityIncomplete)
	// 仅应有 BTC、ARB、ETH、LTC 四项；即使曾成交受管，USDC/BNB/WBETH 均被资金设置排除，DOGE 非受管、XRP 停用成员均被排除。
	require.Len(t, cryptoRes.Items, 4)

	require.Equal(t, "BTC", cryptoRes.Items[0].Asset)
	require.Equal(t, "0.2", cryptoRes.Items[0].SignedQuantity.String(), "应扣减 0.1 借币")
	require.Equal(t, "12000", cryptoRes.Items[0].NetNotional.String())
	require.Equal(t, "0.6", cryptoRes.Items[0].EquityRatio.String())
	require.True(t, cryptoRes.Items[0].ExceedsThreshold)

	require.Equal(t, "ARB", cryptoRes.Items[1].Asset)
	require.Equal(t, "0", cryptoRes.Items[1].SignedQuantity.String(), "缺现货标的的套利底仓 (10-2=+8) 与永续 -8 对冲后净数量必须为 0")
	require.True(t, cryptoRes.Items[1].ValuationIncomplete)
	require.Nil(t, cryptoRes.Items[1].EquityRatio, "缺价腿不得用单边永续名义值算占比")
	require.False(t, cryptoRes.Items[1].ExceedsThreshold, "缺价对冲仓位不得误报超阈值")

	require.Equal(t, "ETH", cryptoRes.Items[2].Asset)
	require.Equal(t, "0", cryptoRes.Items[2].SignedQuantity.String(), "套利底仓现货 +2 与合约 -2 净敞口抵消为 0")
	require.Equal(t, "12000", cryptoRes.Items[2].GrossNotional.String())
	require.False(t, cryptoRes.Items[2].ExceedsThreshold)

	require.Equal(t, "LTC", cryptoRes.Items[3].Asset)
	require.Equal(t, "-5", cryptoRes.Items[3].SignedQuantity.String(), "纯借币空头应计为 -5")
	require.True(t, cryptoRes.Items[3].ValuationIncomplete)
	require.Nil(t, cryptoRes.Items[3].EquityRatio, "缺价标的不得输出 0% 占比")
	require.False(t, cryptoRes.Items[3].ExceedsThreshold)

	// 验证 A 股、港股、美股（含 BRK.B.XNYS）全部支持。
	cnRes, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "stockcn", Environment: "PAPER"})
	require.NoError(t, err)
	require.Len(t, cnRes.Items, 1)
	require.Equal(t, "600519.XSHG", cnRes.Items[0].Asset)
	require.Equal(t, "0.5", cnRes.Items[0].EquityRatio.String())
	require.True(t, cnRes.Items[0].ExceedsThreshold)

	hkRes, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "stockhk", Environment: "PAPER"})
	require.NoError(t, err)
	require.Len(t, hkRes.Items, 1)
	require.Equal(t, "00700.XHKG", hkRes.Items[0].Asset)
	require.Equal(t, "0.4", hkRes.Items[0].EquityRatio.String())
	require.True(t, hkRes.Items[0].ExceedsThreshold)

	usRes, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "stockus", Environment: "PAPER"})
	require.NoError(t, err)
	require.Len(t, usRes.Items, 2)
	require.Equal(t, "BRK.B.XNYS", usRes.Items[0].Asset)
	require.Equal(t, "22500", usRes.Items[0].NetNotional.String())
	require.Equal(t, "AAPL.XNAS", usRes.Items[1].Asset)
	require.Equal(t, "20000", usRes.Items[1].NetNotional.String())
}

func TestQueryCrossAccountExposure_IncompleteValuationEquityAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	s := openPortfolioTestStore(t)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	// la-1 已同步 10000；la-2 启用成员尚未同步权益（snapshot equity 为空）；la-empty 无启用成员。
	seedLogicalWithSyncedEquity(t, s, "crypto", "la-1", "组合一", "PAPER", "USDT", "ta-1", "binance", []string{"spot", "swap"}, "10000", now)
	seedLogicalWithSyncedEquity(t, s, "crypto", "la-2", "未同步组合", "PAPER", "USDT", "ta-2", "binance", []string{"swap"}, "", now)
	seedLogicalWithSyncedEquity(t, s, "crypto", "la-empty", "空组合", "PAPER", "USDT", "", "binance", []string{"swap"}, "", now)
	seedLogicalWithSyncedEquity(t, s, "crypto", "la-usdc", "USDC组合", "PAPER", "USDC", "ta-usdc", "binance", []string{"spot"}, "5000", now)

	posStub := stubPositions{byLogical: map[string][]position.Position{
		"la-1": {
			// 净空头 -4000 / 10000 = -40% -> 超 30% 阈值。
			{MarketType: "swap", InstrumentID: "SOL-USDT-SWAP", Asset: "SOL", SignedQuantity: "-20", MarkPrice: "200"},
			// 部分腿缺价的对冲仓位（+1 BTC 缺价 + -1 BTC @ 60000）：不得以单边名义值误报超阈值！
			{MarketType: "spot", InstrumentID: "BTC-USDT-SPOT", Asset: "BTC", SignedQuantity: "1"},
			{MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", Asset: "BTC", SignedQuantity: "-1", MarkPrice: "60000"},
		},
		"la-2": {
			{MarketType: "swap", InstrumentID: "ETH-USDT-SWAP", Asset: "ETH", SignedQuantity: "10", MarkPrice: "3000"},
		},
	}}

	svc := &Service{
		Store:                         s,
		Positions:                     posStub,
		Equity:                        &equityapp.Service{Store: s, Now: func() time.Time { return now }},
		ConcentrationWarningThreshold: 0.30,
		Now:                           func() time.Time { return now },
	}

	// 1. 互斥与缺失校验。
	_, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "crypto"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "crypto", Environment: "PAPER", TagID: "t1"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	_, err = svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "crypto", TagID: "missing-tag"})
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// 2. 空标签与空环境返回空结果。
	emptyTag, err := svc.CreateTag(ctx, CreateTagCommand{SpaceID: "crypto", Name: "空标签"})
	require.NoError(t, err)
	emptyTagRes, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "crypto", TagID: emptyTag.TagID})
	require.NoError(t, err)
	require.Empty(t, emptyTagRes.Items)
	require.Equal(t, "0", emptyTagRes.TotalEquity.String())

	emptyEnvRes, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "crypto", Environment: "TESTNET"})
	require.NoError(t, err)
	require.Empty(t, emptyEnvRes.Items)

	// 3. 多结算资产环境未指定 settlement_asset 报错。
	_, err = svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "crypto", Environment: "PAPER"})
	require.ErrorIs(t, err, store.ErrInvalidRecord)

	// 4. 包含未同步组合 la-2 时：TotalEquityIncomplete=true，全部标的 EquityRatio 必须为 nil 且 ExceedsThreshold=false。
	incRes, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{
		SpaceID: "crypto", Environment: "PAPER", SettlementAsset: "USDT",
	})
	require.NoError(t, err)
	require.True(t, incRes.TotalEquityIncomplete)
	for _, item := range incRes.Items {
		require.Nil(t, item.EquityRatio, "分母总权益不完整时不得输出占比：%s", item.Asset)
		require.False(t, item.ExceedsThreshold, "分母总权益不完整时不得误报超阈值：%s", item.Asset)
	}

	// 5. 仅含已同步 la-1 与无成员空组合 la-empty 的标签：TotalEquityIncomplete=false。
	// SOL 净空头 -40% 触发 ExceedsThreshold=true；BTC 部分腿缺价必须 ValuationIncomplete=true 且 EquityRatio=nil、ExceedsThreshold=false。
	tag, err := svc.CreateTag(ctx, CreateTagCommand{
		SpaceID: "crypto", Name: "有效组", LogicalAccountIDs: []string{"la-1", "la-empty"},
	})
	require.NoError(t, err)
	res, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "crypto", TagID: tag.TagID})
	require.NoError(t, err)
	require.False(t, res.TotalEquityIncomplete, "无启用成员的空组合不应标记总权益不完整")
	require.Equal(t, "10000", res.TotalEquity.String())

	byAsset := make(map[string]AssetExposure, len(res.Items))
	for _, item := range res.Items {
		byAsset[item.Asset] = item
	}
	sol := byAsset["SOL"]
	require.NotNil(t, sol.EquityRatio)
	require.Equal(t, "-0.4", sol.EquityRatio.String())
	require.True(t, sol.ExceedsThreshold, "净空头绝对值超过阈值同样必须标出")

	btc := byAsset["BTC"]
	require.True(t, btc.ValuationIncomplete)
	require.Nil(t, btc.EquityRatio, "部分腿缺价的对冲仓位不得用单边残缺名义值算占比")
	require.False(t, btc.ExceedsThreshold, "部分腿缺价的对冲仓位不得误报超阈值")

	// 6. 已同步但 TotalEquity <= 0（TotalEquityIncomplete=false）时：不除零，EquityRatio=nil 且 ExceedsThreshold=false。
	seedLogicalWithSyncedEquity(t, s, "crypto", "la-zero", "零权益组合", "PAPER", "USDT", "ta-zero", "binance", []string{"swap"}, "0", now)
	seedLogicalWithSyncedEquity(t, s, "crypto", "la-neg", "负权益组合", "PAPER", "USDT", "ta-neg", "binance", []string{"swap"}, "-500", now)
	posStub.byLogical["la-zero"] = []position.Position{
		{MarketType: "swap", InstrumentID: "BTC-USDT-SWAP", Asset: "BTC", SignedQuantity: "0.1", MarkPrice: "60000"},
	}
	posStub.byLogical["la-neg"] = []position.Position{
		{MarketType: "swap", InstrumentID: "ETH-USDT-SWAP", Asset: "ETH", SignedQuantity: "1", MarkPrice: "3000"},
	}
	for _, tc := range []struct {
		name string
		laID string
		eq   string
	}{
		{"zero equity", "la-zero", "0"},
		{"negative equity", "la-neg", "-500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zt, err := svc.CreateTag(ctx, CreateTagCommand{SpaceID: "crypto", Name: tc.name, LogicalAccountIDs: []string{tc.laID}})
			require.NoError(t, err)
			zRes, err := svc.QueryCrossAccountExposure(ctx, CrossAccountExposureQuery{SpaceID: "crypto", TagID: zt.TagID})
			require.NoError(t, err)
			require.False(t, zRes.TotalEquityIncomplete)
			require.Equal(t, tc.eq, zRes.TotalEquity.String())
			require.Len(t, zRes.Items, 1)
			require.Nil(t, zRes.Items[0].EquityRatio)
			require.False(t, zRes.Items[0].ExceedsThreshold)
		})
	}
}
