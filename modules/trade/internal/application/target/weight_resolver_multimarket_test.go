package target

import (
	"context"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// newMixedResolverStore 建一个同时开通现货和合约的组合：现货钱包里放着用户自己的 BTC 和 BNB。
func newMixedResolverStore(t *testing.T, fundSettings string) *store.Store {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "account-a", Name: "account-a", Exchange: "binance",
			Markets: []string{"spot", "swap"}, ExecutionMode: "PAPER", Environment: "PAPER",
			SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
			LeverageSettings: store.LeverageSettings{"*": "5"},
			Snapshot: store.TradingAccountSnapshot{
				AvailableFunds: "100000",
				Balances: []store.AssetBalance{
					{Wallet: "UNIFIED", Asset: "USDT", Available: "100000", Total: "100000"},
					{Wallet: "UNIFIED", Asset: "BTC", Available: "10", Total: "10"},
					{Wallet: "UNIFIED", Asset: "BNB", Available: "1", Total: "1"},
				},
			},
			LastSyncAt: 1_900, SnapshotSourceTime: 1_900,
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical",
			Environment:     "PAPER",
			SettlementAsset: "USDT", PauseReason: "configure",
			FundSettingsJSON: fundSettings,
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-a", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		for _, instrument := range []struct{ market, base string }{
			{"spot", "BTC"}, {"swap", "BTC"}, {"spot", "BNB"}, {"spot", "ETH"}, {"swap", "ETH"},
		} {
			record := store.InstrumentRecord{
				Exchange: "binance", MarketType: instrument.market, ExchangeSymbol: instrument.base + "USDT",
				InstrumentID: instrument.base + "-USDT-" + exchange.InstrumentSuffix(instrument.market), BaseAsset: instrument.base, QuoteAsset: "USDT",
				SettlementAsset: "USDT", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
			}
			if instrument.market == "swap" {
				record.Linear, record.ContractValue, record.ContractValueAsset = true, "1", instrument.base
			}
			if err := tx.UpsertInstrument(record); err != nil {
				return err
			}
		}
		return tx.ResumeLogicalAccount("space-1", "logical-1")
	}))
	return tradeStore
}

func mixedRequest(targets ...*eventpb.InstrumentWeightTarget) *eventpb.LogicalAccountTargetWeightRequested {
	return &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: "target-1", LogicalAccountId: "logical-1", InstanceId: "instance-1", SessionId: "session-1", StrategyId: "strategy-1",
		BarEndTime: time.UnixMilli(1000).UnixMilli(), ValidUntil: time.UnixMilli(61000).UnixMilli(),
		Targets: targets,
	}
}

func weightTarget(instrumentID, market, weight string) *eventpb.InstrumentWeightTarget {
	return &eventpb.InstrumentWeightTarget{InstrumentId: instrumentID, MarketType: market, TargetWeight: weight}
}

func quantityOf(t *testing.T, conversion WeightConversion, instrumentID string) store.InstrumentQuantity {
	t.Helper()
	for _, target := range conversion.QuantityTargets {
		if target.InstrumentID == instrumentID {
			return target
		}
	}
	t.Fatalf("换算结果里没有 %s", instrumentID)
	return store.InstrumentQuantity{}
}

// 现货 BTC 余额只对现货标的有意义：目标里同时有 BTC 现货和 BTC 合约时，只按现货算一次，合约标的不会把它再加一遍。
func TestUnmanagedTargetValueCountsSpotBalanceOnceAndIgnoresSwap(t *testing.T) {
	tradeStore := newMixedResolverStore(t, "")
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}

	both, err := resolver.Resolve(context.Background(), mixedRequest(
		weightTarget("BTC-USDT-SPOT", "spot", "0.5"), weightTarget("BTC-USDT-SWAP", "swap", "-0.5"),
	), "space-1")
	require.NoError(t, err)
	require.Equal(t, "3000", both.Equity.String(), "权益 2000 加上 10 个现货 BTC 的市值 1000，只加一次")
	require.Equal(t, "15", quantityOf(t, both, "BTC-USDT-SPOT").Quantity)
	require.Equal(t, "-15", quantityOf(t, both, "BTC-USDT-SWAP").Quantity)

	swapOnly, err := resolver.Resolve(context.Background(), mixedRequest(weightTarget("BTC-USDT-SWAP", "swap", "0.5")), "space-1")
	require.NoError(t, err)
	require.Equal(t, "2000", swapOnly.Equity.String(), "只有合约目标时，现货 BTC 不是目标资产，不计入换算权益")
	require.Equal(t, "10", quantityOf(t, swapOnly, "BTC-USDT-SWAP").Quantity)
}

// 排除资产只跳过这一项并按“保持”处理，其余目标照常换算；整份目标全被跳过也不会变成清仓。
func TestExcludedAssetsAreHeldAndOthersConvert(t *testing.T) {
	tradeStore := newMixedResolverStore(t, `{"bnb_reserve_amount":"100","arbitrage_base_assets":["ETH"]}`)
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}

	conversion, err := resolver.Resolve(context.Background(), mixedRequest(
		weightTarget("BNB-USDT-SPOT", "spot", "0.1"), weightTarget("ETH-USDT-SWAP", "swap", "-0.1"),
		weightTarget("ETH-USDT-SPOT", "spot", "0.1"), weightTarget("BTC-USDT-SPOT", "spot", "0.5"),
	), "space-1")
	require.NoError(t, err)
	for _, id := range []string{"BNB-USDT-SPOT", "ETH-USDT-SWAP", "ETH-USDT-SPOT"} {
		require.True(t, quantityOf(t, conversion, id).Hold, "%s 是排除资产，只保持不动", id)
	}
	require.False(t, quantityOf(t, conversion, "BTC-USDT-SPOT").Hold)
	require.Equal(t, "15", quantityOf(t, conversion, "BTC-USDT-SPOT").Quantity)

	onlyExcluded, err := resolver.Resolve(context.Background(), mixedRequest(weightTarget("BNB-USDT-SPOT", "spot", "0.1")), "space-1")
	require.NoError(t, err)
	require.Len(t, onlyExcluded.QuantityTargets, 1)
	require.True(t, onlyExcluded.QuantityTargets[0].Hold, "全被跳过时仍是保持，不是空目标（清仓）")
}

// 同一个组合、同一个资产每天只告警一次。
func TestExcludedAssetWarningOncePerDay(t *testing.T) {
	now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	resolver := WeightResolver{Now: func() time.Time { return now }}
	ctx := context.Background()

	require.True(t, resolver.warnExcluded(ctx, "logical-1", "BNB", "BNB-USDT-SPOT"))
	require.False(t, resolver.warnExcluded(ctx, "logical-1", "BNB", "BNB-USDT-SPOT"))
	require.True(t, resolver.warnExcluded(ctx, "logical-1", "ETH", "ETH-USDT-SPOT"), "换一个资产重新告警")
	require.True(t, resolver.warnExcluded(ctx, "logical-2", "BNB", "BNB-USDT-SPOT"), "换一个组合重新告警")
	now = now.Add(24 * time.Hour)
	require.True(t, resolver.warnExcluded(ctx, "logical-1", "BNB", "BNB-USDT-SPOT"), "第二天再告警一次")
}

// 换算权益 = 权益 + 未受管现货 - 权益 × 资金预留比例 - max(0, 补买目标 - BNB 市值)；普通账户补买目标是 N/2。
func TestConversionEquityDeductsReserveRatioAndBNBShortfall(t *testing.T) {
	// 权益 2000 + 现货 BTC 1000 = 3000；预留 10% = 300；BNB 保留 500，普通账户目标 250，现货钱包有 1 个 BNB = 100，还差 150。
	tradeStore := newMixedResolverStore(t, `{"reserve_ratio":"0.1","bnb_reserve_amount":"500"}`)
	makeBinanceProduction(t, tradeStore, "account-a")
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}

	conversion, err := resolver.Resolve(context.Background(), mixedRequest(weightTarget("BTC-USDT-SPOT", "spot", "0.5")), "space-1")

	require.NoError(t, err)
	require.Equal(t, "2550", conversion.Equity.String())
	require.Equal(t, "12.75", quantityOf(t, conversion, "BTC-USDT-SPOT").Quantity)

	// BNB 买到位（市值不低于保留金额）后不再扣。
	enough := newMixedResolverStore(t, `{"bnb_reserve_amount":"100"}`)
	makeBinanceProduction(t, enough, "account-a")
	resolver.Store = enough
	conversion, err = resolver.Resolve(context.Background(), mixedRequest(weightTarget("BTC-USDT-SPOT", "spot", "0.5")), "space-1")
	require.NoError(t, err)
	require.Equal(t, "3000", conversion.Equity.String())
}

// 做空校验按标的市场：同一份目标里现货不能为负，合约可以为负。
func TestShortingIsCheckedPerInstrumentMarket(t *testing.T) {
	tradeStore := newMixedResolverStore(t, "")
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}

	_, err := resolver.Resolve(context.Background(), mixedRequest(
		weightTarget("BTC-USDT-SWAP", "swap", "-0.2"), weightTarget("ETH-USDT-SPOT", "spot", "-0.1"),
	), "space-1")

	require.ErrorIs(t, err, ErrPermanent)
	require.Contains(t, err.Error(), "ETH-USDT-SPOT")
}

// makeBinanceProduction 把测试账户改成币安生产环境的实盘账户：只有它们才有资金维护（BNB 补买）。
func makeBinanceProduction(t *testing.T, tradeStore *store.Store, accountID string) {
	t.Helper()
	require.NoError(t, tradeStore.DBForTest().Exec(
		`UPDATE t_trading_accounts SET c_execution_mode = 'LIVE', c_live_environment = 'PRODUCTION', c_credential_secret_id = 'secret-1',
			c_account_mode = 'BINANCE_STANDARD', c_snapshot_json = REPLACE(c_snapshot_json, '"UNIFIED"', '"SPOT"') WHERE c_trading_account_id = ?`, accountID).Error)
}

// BNB 保留按每个会补买的币安执行账户各算一份：普通账户只看现货钱包、目标 N/2，两个成员各差 150，一共扣 300；
// 非币安、测试网、模拟盘成员不补买，不为它们留钱。
func TestBNBShortfallIsSummedPerBinanceMember(t *testing.T) {
	// 权益 2000 + 现货 BTC 1000 = 3000；BNB 保留 500，普通账户目标 250，每个成员现货钱包有 1 个 BNB = 100，各差 150。
	tradeStore := newMixedResolverStore(t, `{"bnb_reserve_amount":"500"}`)
	makeBinanceProduction(t, tradeStore, "account-a")
	accounts, err := tradeStore.ListAllTradingAccounts(context.Background())
	require.NoError(t, err)
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		second := accounts[0]
		second.TradingAccountID, second.Name = "account-b", "account-b"
		second.ExecutionMode, second.Environment, second.CredentialSecretID = "LIVE", "PRODUCTION", "secret-2"
		return tx.CreateTradingAccount(second)
	}))
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}
	shortfall, err := resolver.bnbShortfall(context.Background(), []store.LogicalAccountMemberRecord{
		{SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-a"},
		{SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-b"},
	}, shared.MustDecimal("500"))
	require.NoError(t, err)
	require.Equal(t, "300", shortfall.String())

	// 第二个成员是测试网账户：不补买，不留钱。
	require.NoError(t, tradeStore.DBForTest().Exec("UPDATE t_trading_accounts SET c_live_environment = 'TESTNET', c_markets = 'spot' WHERE c_trading_account_id = 'account-b'").Error)
	shortfall, err = resolver.bnbShortfall(context.Background(), []store.LogicalAccountMemberRecord{
		{TradingAccountID: "account-a"}, {TradingAccountID: "account-b"},
	}, shared.MustDecimal("500"))
	require.NoError(t, err)
	require.Equal(t, "150", shortfall.String())

	// 模拟盘成员也不补买。
	require.NoError(t, tradeStore.DBForTest().Exec("UPDATE t_trading_accounts SET c_execution_mode = 'PAPER', c_live_environment = '', c_credential_secret_id = '', c_account_mode = '' WHERE c_trading_account_id = 'account-a'").Error)
	shortfall, err = resolver.bnbShortfall(context.Background(), []store.LogicalAccountMemberRecord{{TradingAccountID: "account-a"}}, shared.MustDecimal("500"))
	require.NoError(t, err)
	require.Equal(t, "0", shortfall.String())
}

// 后来加的写入校验不能让早先保存的设置整个读不出来：目标换算和执行器一样宽松解析。
func TestResolveAcceptsOlderFundSettingsThatFailTheCurrentWriteChecks(t *testing.T) {
	tradeStore := newMixedResolverStore(t, `{"stablecoin_margin":{"USDC":"0.5"},"bnb_reserve_amount":"5"}`)
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}
	conversion, err := resolver.Resolve(context.Background(), mixedRequest(weightTarget("BTC-USDT-SPOT", "spot", "0.5")), "space-1")
	require.NoError(t, err)
	require.False(t, quantityOf(t, conversion, "BTC-USDT-SPOT").Hold)
}

// 缺口口径和资金维护一致：停用、未就绪的成员、BNB 标的不在交易状态时不会补买，也不为它们留钱。
func TestBNBShortfallSkipsMembersAndInstrumentsTheMaintenanceTaskSkips(t *testing.T) {
	tradeStore := newMixedResolverStore(t, `{"bnb_reserve_amount":"500"}`)
	makeBinanceProduction(t, tradeStore, "account-a")
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}
	members := []store.LogicalAccountMemberRecord{{TradingAccountID: "account-a"}}
	shortfall := func() string {
		value, err := resolver.bnbShortfall(context.Background(), members, shared.MustDecimal("500"))
		require.NoError(t, err)
		return value.String()
	}
	require.Equal(t, "150", shortfall())

	require.NoError(t, tradeStore.DBForTest().Exec("UPDATE t_trading_accounts SET c_ready = 0").Error)
	require.Equal(t, "0", shortfall(), "未就绪的账户资金维护不处理")
	require.NoError(t, tradeStore.DBForTest().Exec("UPDATE t_trading_accounts SET c_ready = 1, c_status = 'DISABLED'").Error)
	require.Equal(t, "0", shortfall(), "停用的账户资金维护不处理")
	require.NoError(t, tradeStore.DBForTest().Exec("UPDATE t_trading_accounts SET c_status = 'ENABLED'").Error)
	instruments, err := tradeStore.ListInstrumentsForAccount(context.Background(), "account-a")
	require.NoError(t, err)
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		for _, instrument := range instruments {
			if instrument.InstrumentID == "BNB-USDT-SPOT" {
				instrument.Status = "BREAK"
				return tx.UpsertInstrument(instrument)
			}
		}
		return nil
	}))
	require.Equal(t, "0", shortfall(), "BNB 标的不在交易状态，补买不会下单")
}

// 普通账户只数现货钱包的 BNB、目标是 N/2；合约钱包里的 BNB 是用户自己放的，不算。统一账户一个钱包，目标是 N。
func TestBNBShortfallFollowsFundMaintenanceWalletAndTarget(t *testing.T) {
	tradeStore := newMixedResolverStore(t, `{"bnb_reserve_amount":"500"}`)
	makeBinanceProduction(t, tradeStore, "account-a")
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}
	members := []store.LogicalAccountMemberRecord{{TradingAccountID: "account-a"}}
	shortfall := func() string {
		value, err := resolver.bnbShortfall(context.Background(), members, shared.MustDecimal("500"))
		require.NoError(t, err)
		return value.String()
	}

	// 现货钱包的 BNB 市值 100，目标 250。
	require.Equal(t, "150", shortfall())
	// BNB 只在合约钱包里：现货钱包没有，缺口是整个目标 250。
	require.NoError(t, tradeStore.DBForTest().Exec(
		`UPDATE t_trading_accounts SET c_snapshot_json = REPLACE(c_snapshot_json, '"SPOT"', '"FUTURES"')`).Error)
	require.Equal(t, "250", shortfall())
	// 统一账户一个钱包：BNB 在统一钱包里，目标是 N，缺口 400。
	require.NoError(t, tradeStore.DBForTest().Exec(
		`UPDATE t_trading_accounts SET c_account_mode = 'BINANCE_PORTFOLIO_MARGIN', c_snapshot_json = REPLACE(c_snapshot_json, '"FUTURES"', '"UNIFIED"')`).Error)
	require.Equal(t, "400", shortfall())
}

// 配对的一条腿是排除资产时，两条腿都保持；配对 id 一路带到数量与权重。
func TestExcludedPairLegHoldsBothLegs(t *testing.T) {
	tradeStore := newMixedResolverStore(t, `{"bnb_reserve_amount":"100"}`)
	resolver := WeightResolver{Store: tradeStore, Prices: targetPriceStub{price: shared.MustDecimal("100")}, Equity: conversionEquityStub{}, Now: func() time.Time { return time.UnixMilli(2000) }}
	paired := func(target *eventpb.InstrumentWeightTarget, id string) *eventpb.InstrumentWeightTarget {
		target.PairId = id
		return target
	}
	conversion, err := resolver.Resolve(context.Background(), mixedRequest(
		paired(weightTarget("BNB-USDT-SPOT", "spot", "0.1"), "BNB-USDT"), paired(weightTarget("ETH-USDT-SWAP", "swap", "-0.1"), "BNB-USDT"),
		paired(weightTarget("BTC-USDT-SPOT", "spot", "0.2"), "BTC-USDT"), paired(weightTarget("BTC-USDT-SWAP", "swap", "-0.2"), "BTC-USDT"),
	), "space-1")
	require.NoError(t, err)
	for id, hold := range map[string]bool{"BNB-USDT-SPOT": true, "ETH-USDT-SWAP": true, "BTC-USDT-SPOT": false, "BTC-USDT-SWAP": false} {
		quantity := quantityOf(t, conversion, id)
		require.Equal(t, hold, quantity.Hold, id)
		require.NotEmpty(t, quantity.PairID, id)
	}
	require.Contains(t, conversion.WeightsJSON, `"pair_id":"BTC-USDT"`)
}
