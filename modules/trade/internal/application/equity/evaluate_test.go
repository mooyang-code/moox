package equity

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

type stubSpotAdapter struct {
	execution.ExecutionAdapter
	quotes   map[exchange.SymbolKey]exchange.ReferencePrice
	onQuote  func(key exchange.SymbolKey, call int) (exchange.ReferencePrice, error)
	calls    map[exchange.SymbolKey]int
	err      error
}

func (a *stubSpotAdapter) GetReferencePrice(_ context.Context, key exchange.SymbolKey) (exchange.ReferencePrice, error) {
	if a.calls == nil {
		a.calls = map[exchange.SymbolKey]int{}
	}
	a.calls[key]++
	if a.onQuote != nil {
		return a.onQuote(key, a.calls[key])
	}
	if a.err != nil {
		return exchange.ReferencePrice{}, a.err
	}
	q, ok := a.quotes[key]
	if !ok {
		return exchange.ReferencePrice{}, errors.New("missing quote")
	}
	return q, nil
}

type stubAdapterRegistry struct {
	adapters map[string]execution.ExecutionAdapter
}

func (r stubAdapterRegistry) Adapter(accountID string) (execution.ExecutionAdapter, error) {
	a, ok := r.adapters[accountID]
	if !ok {
		return nil, errors.New("adapter not found")
	}
	return a, nil
}

func TestEvaluateLogicalAccountChangeWithSettingsAndEmptyMembers(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1", Name: "账号一",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED", Ready: true,
			LastSyncAt: now.UnixMilli(),
			Snapshot: store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Available: "1000", Total: "1000", Borrowed: "0"}},
				Equity:            "1050",
				AvailableFunds:    "1000",
				UsedMargin:        "100",
				UnrealizedPnL:     "50",
				ExchangeUpdatedAt: now.UnixMilli(),
			},
		}))
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合一",
			Environment: "PAPER", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: "测试",
		})
	}))

	svc := &Service{Store: s, Now: func() time.Time { return now }}
	withMargin, _, err := fundsettings.ParseDocumentForWrite(fundsettings.Document{
		MarginCoins: map[string]string{"BTC": "500"},
	}, "USDT")
	require.NoError(t, err)

	// 无启用成员（Before）即便配置了保证金币也返回 0 且 TradableFresh=false；有启用成员（After）返回 1550 且 TradableFresh=true。
	emptyVal, val, err := svc.EvaluateLogicalAccountChange(ctx, ChangeValuationRequest{
		SpaceID:          "crypto",
		LogicalAccountID: "la-1",
		BeforeMemberIDs:  nil,
		BeforeSettings:   withMargin,
		AfterMemberIDs:   []string{"ta-1"},
		AfterSettings:    withMargin,
	})
	require.NoError(t, err)
	require.Equal(t, "0", emptyVal.Equity.String())
	require.Zero(t, emptyVal.SourceTime)
	require.False(t, emptyVal.TradableFresh)

	require.Equal(t, "1550", val.Equity.String())
	require.Equal(t, now.UnixMilli(), val.SourceTime)
	require.True(t, val.TradableFresh)
	require.NotNil(t, val.UnrealizedPnL)
	require.Equal(t, "50", val.UnrealizedPnL.String())
}

func TestEvaluateLogicalAccountChangeSpotSettingsAndCaching(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		for _, inst := range []store.InstrumentRecord{
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "ETHUSDT", InstrumentID: "ETH-USDT", BaseAsset: "ETH", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: "TRADING", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.01"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "BNBUSDT", InstrumentID: "BNB-USDT", BaseAsset: "BNB", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: "TRADING", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.01"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "SOLUSDT", InstrumentID: "SOL-USDT", BaseAsset: "SOL", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: "TRADING", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.01"},
			{Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "USDCUSDT", InstrumentID: "USDC-USDT", BaseAsset: "USDC", QuoteAsset: "USDT", SettlementAsset: "USDT", Status: "TRADING", ExchangeQuantityStep: "0.01", MinExchangeQuantity: "0.01", PriceTick: "0.0001"},
		} {
			require.NoError(t, tx.UpsertInstrument(inst))
		}
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-spot", Name: "实盘现货",
			Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "LIVE", Environment: "PRODUCTION",
			CredentialSecretID: "sec-1", SettlementAsset: "USDT", Status: "ENABLED", Ready: true,
			LastSyncAt: now.UnixMilli(),
			Snapshot: store.TradingAccountSnapshot{
				Balances: []store.AssetBalance{
					{Wallet: "SPOT", Asset: "USDT", Available: "10000", Total: "10000", Borrowed: "0"},
					{Wallet: "SPOT", Asset: "SOL", Available: "10", Total: "10", Borrowed: "0"},
					{Wallet: "SPOT", Asset: "ETH", Available: "2", Total: "2", Borrowed: "0"},
					{Wallet: "SPOT", Asset: "BNB", Available: "1", Total: "1", Borrowed: "0"},
					{Wallet: "SPOT", Asset: "USDC", Available: "500", Total: "500", Borrowed: "0"},
				},
				Equity:            "12600",
				AvailableFunds:    "10000",
				UsedMargin:        "0",
				UnrealizedPnL:     "0",
				ExchangeUpdatedAt: now.UnixMilli(),
			},
		}))
		// SOL（Before/After 共有受管资产）与 BNB（将在 After 被 BNB 保留排除）均为受管现货。
		require.NoError(t, tx.SeedInstrumentSummaryForTest(store.InstrumentSummaryRecord{
			SpaceID: "crypto", TradingAccountID: "ta-spot", MarketType: "spot", ExchangeSymbol: "SOLUSDT",
			InstrumentID: "SOL-USDT", Managed: true, Quantity: shared.MustDecimal("10"), Cost: shared.MustDecimal("2000"), LastPrice: shared.MustDecimal("200"),
		}))
		require.NoError(t, tx.SeedInstrumentSummaryForTest(store.InstrumentSummaryRecord{
			SpaceID: "crypto", TradingAccountID: "ta-spot", MarketType: "spot", ExchangeSymbol: "BNBUSDT",
			InstrumentID: "BNB-USDT", Managed: true, Quantity: shared.MustDecimal("1"), Cost: shared.MustDecimal("600"), LastPrice: shared.MustDecimal("600"),
		}))
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-live", Name: "实盘组合",
			Environment: "PRODUCTION", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: "测试",
		})
	}))

	solKey := exchange.NewSymbolKey(exchange.MarketTypeSpot, "SOLUSDT")
	adapter := &stubSpotAdapter{
		calls: map[exchange.SymbolKey]int{},
		onQuote: func(key exchange.SymbolKey, call int) (exchange.ReferencePrice, error) {
			switch key.Symbol {
			case "SOLUSDT":
				// 故意在第 2 次调用返回翻倍价格：若 cachedPriceSource 正确冻结报价，只会调用 1 次且不产生行情抖动差额。
				if call > 1 {
					return exchange.ReferencePrice{Price: shared.MustDecimal("400"), UpdatedAt: now}, nil
				}
				return exchange.ReferencePrice{Price: shared.MustDecimal("200"), UpdatedAt: now}, nil
			case "ETHUSDT":
				return exchange.ReferencePrice{Price: shared.MustDecimal("3000"), UpdatedAt: now}, nil
			case "BNBUSDT":
				return exchange.ReferencePrice{Price: shared.MustDecimal("600"), UpdatedAt: now}, nil
			case "USDCUSDT":
				return exchange.ReferencePrice{Price: shared.MustDecimal("1"), UpdatedAt: now}, nil
			default:
				return exchange.ReferencePrice{}, errors.New("unexpected symbol")
			}
		},
	}
	svc := &Service{
		Store:    s,
		Adapters: stubAdapterRegistry{adapters: map[string]execution.ExecutionAdapter{"ta-spot": adapter}},
		Now:      func() time.Time { return now },
	}

	oldSettings, _, err := fundsettings.ParseDocumentForWrite(fundsettings.Document{}, "USDT")
	require.NoError(t, err)
	// 新设置：把 ETH 纳入底仓（+6000）、开启 USDC 稳定币保证金（+500）、开启 BNB 保留把已受管 BNB 排除（-600）、配置 BTC 保证金币固定值（+1000）。
	newSettings, _, err := fundsettings.ParseDocumentForWrite(fundsettings.Document{
		ArbitrageBaseAssets: []string{"ETH"},
		StablecoinMargin:    map[string]string{"USDT": "0.5", "USDC": "0.5"},
		BNBReserveAmount:    "50",
		MarginCoins:         map[string]string{"BTC": "1000"},
	}, "USDT")
	require.NoError(t, err)

	before, after, err := svc.EvaluateLogicalAccountChange(ctx, ChangeValuationRequest{
		SpaceID:               "crypto",
		LogicalAccountID:      "la-live",
		BeforeMemberIDs:       []string{"ta-spot"},
		BeforeSettings:        oldSettings,
		AfterMemberIDs:        []string{"ta-spot"},
		AfterSettings:         newSettings,
		AllowDegradedFallback: false,
	})
	require.NoError(t, err)
	require.Equal(t, 1, adapter.calls[solKey], "Before/After 共有受管标的 SOL 只能取价一次并由缓存冻结")
	// Before: 10000 USDT + 10 SOL (2000) + 1 BNB (600) = 12600
	require.Equal(t, "12600", before.Equity.String())
	// After: 10000 USDT + 10 SOL (2000) + 2 ETH (6000) + 500 USDC (500) + BTC margin coin (1000) = 19500 (BNB excluded)
	require.Equal(t, "19500", after.Equity.String())
	require.Equal(t, "6900", after.Equity.Sub(before.Equity).String())
	require.True(t, after.TradableFresh)

	// 冷启动无最后已知价时，严格模式（AllowDegradedFallback=false）下报价失败直接报错，不能静默降级为旧快照。
	failAdapter := &stubSpotAdapter{err: errors.New("exchange unreachable")}
	coldSvc := &Service{
		Store:    s,
		Adapters: stubAdapterRegistry{adapters: map[string]execution.ExecutionAdapter{"ta-spot": failAdapter}},
		Now:      func() time.Time { return now },
	}
	_, _, err = coldSvc.EvaluateLogicalAccountChange(ctx, ChangeValuationRequest{
		SpaceID:               "crypto",
		LogicalAccountID:      "la-live",
		BeforeMemberIDs:       []string{"ta-spot"},
		BeforeSettings:        oldSettings,
		AfterMemberIDs:        []string{"ta-spot"},
		AfterSettings:         newSettings,
		AllowDegradedFallback: false,
	})
	require.Error(t, err)

	// 允许降级模式（RemoveMember/Disable）下返回降级值且 TradableFresh=false。
	_, degradedAfter, err := coldSvc.EvaluateLogicalAccountChange(ctx, ChangeValuationRequest{
		SpaceID:               "crypto",
		LogicalAccountID:      "la-live",
		BeforeMemberIDs:       []string{"ta-spot"},
		BeforeSettings:        oldSettings,
		AfterMemberIDs:        []string{"ta-spot"},
		AfterSettings:         newSettings,
		AllowDegradedFallback: true,
	})
	require.NoError(t, err)
	require.False(t, degradedAfter.TradableFresh)
}

func TestSampleLogicalAccountProtectionAgainstConcurrentStructuralChanges(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	now := time.Date(2026, 12, 1, 10, 0, 30, 0, time.UTC)
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot",
			ExchangeSymbol: "ETHUSDT", InstrumentID: "ETH-USDT", BaseAsset: "ETH", QuoteAsset: "USDT",
			SettlementAsset: "USDT", Status: "TRADING", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.01",
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1", Name: "现货账号",
			Exchange: "binance", Markets: []string{"spot"}, ExecutionMode: "LIVE", Environment: "PRODUCTION",
			CredentialSecretID: "sec-1", SettlementAsset: "USDT", Status: "ENABLED", Ready: true,
			LastSyncAt: now.UnixMilli(),
			Snapshot: store.TradingAccountSnapshot{
				Balances: []store.AssetBalance{
					{Wallet: "SPOT", Asset: "USDT", Available: "10000", Total: "10000", Borrowed: "0"},
					{Wallet: "SPOT", Asset: "ETH", Available: "1", Total: "1", Borrowed: "0"},
				},
				Equity:            "10000",
				AvailableFunds:    "10000",
				ExchangeUpdatedAt: now.UnixMilli(),
			},
		}))
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "实盘组合",
			Environment: "PRODUCTION", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: "测试",
			FundSettingsJSON: `{"arbitrage_base_assets":["ETH"]}`,
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-1", Enabled: true, Priority: 1,
		}))
		// 模拟 UpdateFundSettings 刚刚提交的新权益点 13000。
		return tx.ForceUpsertLogicalAccountEquityPoint(store.EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: MinuteBucket(now),
			Equity: "13000", AvailableFunds: "10000", UsedMargin: "0", SourceTime: now.UnixMilli(),
		})
	}))

	adapter := &stubSpotAdapter{
		quotes: map[exchange.SymbolKey]exchange.ReferencePrice{
			exchange.NewSymbolKey(exchange.MarketTypeSpot, "ETHUSDT"): {Price: shared.MustDecimal("3000"), UpdatedAt: now},
		},
	}
	svc := &Service{
		Store:    s,
		Adapters: stubAdapterRegistry{adapters: map[string]execution.ExecutionAdapter{"ta-1": adapter}},
		Now:      func() time.Time { return now },
	}
	logical, err := s.GetLogicalAccount(ctx, "crypto", "la-1")
	require.NoError(t, err)

	// 场景 1（basis 拦截）：传入按旧设置（"{}"）算出来的 staleSampled (Equity=10000)，
	// sampleLogicalAccount 必须识别 basis 不匹配并按新设置重估为 13000，绝不把桶覆回 10000。
	staleSampled := store.TradingAccountSnapshot{
		Equity:            "10000",
		AvailableFunds:    "10000",
		UsedMargin:        "0",
		ExchangeUpdatedAt: now.UnixMilli(),
	}
	require.NoError(t, svc.sampleLogicalAccount(ctx, "crypto", "ta-1", logical, &staleSampled, sampledAccountBasis{
		logicalAccountID: "la-1",
		fundSettingsJSON: "{}",
	}))
	pt, err := s.LatestLogicalAccountEquityPoint(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Equal(t, "13000", pt.Equity)

	// 场景 2（事务内设置复核拦截）：采样开始时读到的 logical 仍是旧设置 "{}"，库里已并发提交新设置与 13000；
	// 事务内复核发现 FundSettingsJSON 变化后直接放弃写入，桶内保持 13000 不被覆回 10000。
	staleLogical := logical
	staleLogical.FundSettingsJSON = "{}"
	require.NoError(t, svc.sampleLogicalAccount(ctx, "crypto", "ta-1", staleLogical, &staleSampled, sampledAccountBasis{
		logicalAccountID: "la-1",
		fundSettingsJSON: "{}",
	}))
	pt, err = s.LatestLogicalAccountEquityPoint(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Equal(t, "13000", pt.Equity)

	// 场景 3（事务内成员复核拦截）：在采样取价期间，并发移出最后一个成员并把当前桶刷新为 0；
	// 事务内复核发现启用成员集合已变，放弃写入，桶内保持 0 不被覆回 13000。
	mutatingAdapter := &stubSpotAdapter{
		onQuote: func(key exchange.SymbolKey, _ int) (exchange.ReferencePrice, error) {
			if err := s.Transaction(ctx, func(tx *store.Tx) error {
				if err := tx.DeleteLogicalAccountMember("crypto", "la-1", "ta-1"); err != nil {
					return err
				}
				return tx.ForceUpsertLogicalAccountEquityPoint(store.EquityPointRecord{
					SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: MinuteBucket(now),
					Equity: "0", AvailableFunds: "0", UsedMargin: "0", SourceTime: now.UnixMilli(),
				})
			}); err != nil {
				return exchange.ReferencePrice{}, err
			}
			return exchange.ReferencePrice{Price: shared.MustDecimal("3000"), UpdatedAt: now}, nil
		},
	}
	svcMut := &Service{
		Store:    s,
		Adapters: stubAdapterRegistry{adapters: map[string]execution.ExecutionAdapter{"ta-1": mutatingAdapter}},
		Now:      func() time.Time { return now },
	}
	require.NoError(t, svcMut.sampleLogicalAccount(ctx, "crypto", "ta-1", logical, nil, sampledAccountBasis{}))
	pt, err = s.LatestLogicalAccountEquityPoint(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Equal(t, "0", pt.Equity, "并发移出最后成员归零后，采样事务内复核必须拦截并保持 0")
}
