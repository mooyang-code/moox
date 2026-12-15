package target

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/stretchr/testify/require"
)

type accountPriceStub struct {
	quotes map[string]Quote
	errs   map[string]error
	calls  []string
}

func (s *accountPriceStub) LatestPrice(_ context.Context, accountID string, key exchange.SymbolKey) (Quote, error) {
	id := accountID + ":" + key.Symbol
	s.calls = append(s.calls, id)
	if err, ok := s.errs[id]; ok {
		return Quote{}, err
	}
	if quote, ok := s.quotes[id]; ok {
		return quote, nil
	}
	return Quote{}, errors.New("unexpected quote lookup: " + id)
}

func okxNotFoundErr() error {
	return &exchange.Error{
		Kind:       exchange.ErrorRejected,
		HTTPStatus: 200,
		Code:       exchange.CodeOKXInstrumentNotFound,
		Err:        errors.New("Instrument ID, Instrument ID code, or Spread ID doesn't exist."),
	}
}

func binanceNotFoundErr() error {
	return &exchange.Error{
		Kind:       exchange.ErrorRejected,
		HTTPStatus: 400,
		Code:       exchange.CodeBinanceInvalidSymbol,
		Err:        errors.New("Invalid symbol."),
	}
}

// 复现线上事故：OKX(优先级 1) 标的表残留 live，取价返回 51001；币安(优先级 2) 正常 TRADING。
// 换算器应立即把 OKX 陈旧记录标为 DELISTED 并自动回退到币安取价完成换算，不报错、不阻塞组合。
func TestWeightResolverFallsBackToNextMemberOnOKX51001AndRetiresStaleInstrument(t *testing.T) {
	ctx := context.Background()
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	// 把 OKX(account-b) 设为优先级 1、币安(account-a) 设为优先级 2，对齐线上“默认合约模拟组合”。
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.PauseLogicalAccount("space-1", "logical-1", store.UserPause("setup")); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-b", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-a", Enabled: true, Priority: 2,
		}); err != nil {
			return err
		}
		if err := tx.ResumeLogicalAccount("space-1", "logical-1"); err != nil {
			return err
		}
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "okx", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "PNUT-USDT-SWAP",
			InstrumentID: "PNUT-USDT-SWAP", BaseAsset: "PNUT", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "10", ContractValueAsset: "PNUT",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.00001", Status: exchange.StatusLive,
		}); err != nil {
			return err
		}
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "PNUTUSDT",
			InstrumentID: "PNUT-USDT-SWAP", BaseAsset: "PNUT", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "1", ContractValueAsset: "PNUT",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.00001", MinNotional: "5", Status: exchange.StatusTrading,
		})
	}))

	prices := &accountPriceStub{
		errs: map[string]error{
			"account-b:PNUT-USDT-SWAP": okxNotFoundErr(),
		},
		quotes: map[string]Quote{
			"account-a:PNUTUSDT": {Price: shared.MustDecimal("0.5"), UpdatedAt: fixture.now},
		},
	}
	resolver := WeightResolver{Store: fixture.store, Prices: prices, Equity: conversionEquityStub{}, Now: func() time.Time { return fixture.now }}
	request := &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: "target-pnut", LogicalAccountId: "logical-1", InstanceId: "inst-1", SessionId: "sess-1", StrategyId: "strat-1",
		BarEndTime: 1000, ValidUntil: 3000,
		Targets: []*eventpb.InstrumentWeightTarget{{InstrumentId: "PNUT-USDT-SWAP", MarketType: "swap", TargetWeight: "0.25"}},
	}

	conversion, err := resolver.Resolve(ctx, request, "space-1")
	require.NoError(t, err)
	require.Equal(t, []string{"account-b:PNUT-USDT-SWAP", "account-a:PNUTUSDT"}, prices.calls)
	require.Equal(t, "0.5", conversion.ReferencePrices["PNUT-USDT-SWAP"])
	require.Equal(t, []ReferencePriceEvidence{{
		InstrumentID: "PNUT-USDT-SWAP", TradingAccountID: "account-a", ExchangeSymbol: "PNUTUSDT",
		Price: "0.5", UpdatedAt: fixture.now.UnixMilli(),
	}}, conversion.ReferencePriceEvidence)
	require.Equal(t, []store.InstrumentQuantity{{InstrumentID: "PNUT-USDT-SWAP", Quantity: "1000"}}, conversion.QuantityTargets)

	// OKX 陈旧记录已被立刻标成 DELISTED，币安保持 TRADING。
	okxInst, err := fixture.store.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, okxInst.Status)
	binanceInst, err := fixture.store.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "PNUTUSDT")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusTrading, binanceInst.Status)
}

// 全部就绪成员均返回标的不存在且该标的在下架名单中：
// 混合目标仅将该标的改为保持（Hold），其余照常换算；单标的则全部保持走 heldConversion。
func TestWeightResolverHoldsBlockedInstrumentWhenAllReadyMembersReturnNotFound(t *testing.T) {
	ctx := context.Background()
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "okx", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "PNUT-USDT-SWAP",
			InstrumentID: "PNUT-USDT-SWAP", BaseAsset: "PNUT", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "10", ContractValueAsset: "PNUT",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.00001", Status: exchange.StatusLive,
		}); err != nil {
			return err
		}
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "PNUTUSDT",
			InstrumentID: "PNUT-USDT-SWAP", BaseAsset: "PNUT", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "1", ContractValueAsset: "PNUT",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.00001", Status: exchange.StatusTrading,
		})
	}))
	_, err := storetest.BlockInstrument(fixture.store, store.BlockedInstrumentRecord{
		Exchange: "okx", MarketType: "swap", ExchangeSymbol: "PNUT-USDT-SWAP", Reason: "下架", BlockedAt: 1,
	})
	require.NoError(t, err)

	prices := &accountPriceStub{
		errs: map[string]error{
			"account-a:PNUTUSDT":       binanceNotFoundErr(),
			"account-b:PNUT-USDT-SWAP": okxNotFoundErr(),
		},
		quotes: map[string]Quote{
			"account-a:BTCUSDT": {Price: shared.MustDecimal("100"), UpdatedAt: fixture.now},
		},
	}
	resolver := WeightResolver{Store: fixture.store, Prices: prices, Equity: conversionEquityStub{}, Now: func() time.Time { return fixture.now }}
	mixedReq := &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: "target-mixed", LogicalAccountId: "logical-1", InstanceId: "inst-1", SessionId: "sess-1", StrategyId: "strat-1",
		BarEndTime: 1000, ValidUntil: 3000,
		Targets: []*eventpb.InstrumentWeightTarget{
			{InstrumentId: "BTC-USDT-SWAP", MarketType: "swap", TargetWeight: "0.5"},
			{InstrumentId: "PNUT-USDT-SWAP", MarketType: "swap", TargetWeight: "0.2"},
		},
	}
	conversion, err := resolver.Resolve(ctx, mixedReq, "space-1")
	require.NoError(t, err)
	require.Equal(t, []store.InstrumentQuantity{
		{InstrumentID: "BTC-USDT-SWAP", Quantity: "10"},
		{InstrumentID: "PNUT-USDT-SWAP", Hold: true},
	}, conversion.QuantityTargets)
	require.NotContains(t, conversion.ReferencePrices, "PNUT-USDT-SWAP")

	// 重置为可交易再测只有 PNUT 一个标的：所有标的均转为 Hold 时走 heldConversion。
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "okx", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "PNUT-USDT-SWAP",
			InstrumentID: "PNUT-USDT-SWAP", BaseAsset: "PNUT", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "10", ContractValueAsset: "PNUT",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.00001", Status: exchange.StatusLive,
		})
	}))
	onlyReq := &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: "target-only", LogicalAccountId: "logical-1", InstanceId: "inst-1", SessionId: "sess-1", StrategyId: "strat-1",
		BarEndTime: 1000, ValidUntil: 3000,
		Targets: []*eventpb.InstrumentWeightTarget{{InstrumentId: "PNUT-USDT-SWAP", MarketType: "swap", TargetWeight: "0.2"}},
	}
	conversion, err = resolver.Resolve(ctx, onlyReq, "space-1")
	require.NoError(t, err)
	require.Equal(t, []store.InstrumentQuantity{{InstrumentID: "PNUT-USDT-SWAP", Hold: true}}, conversion.QuantityTargets)
	require.True(t, conversion.Equity.IsZero())
	require.Empty(t, conversion.ReferencePrices)
}

// 若组合里还有启用但尚未就绪的成员，即使已就绪成员返回 51001 且在名单里，也只标已就绪成员为 DELISTED 并返回错误等待重试，不提前跳过。
func TestWeightResolverRetriesWhenAnotherEnabledMemberIsNotReady(t *testing.T) {
	ctx := context.Background()
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountReadiness("space-1", "account-a", false, 1000, "warming")
	}))
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "okx", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "PNUT-USDT-SWAP",
			InstrumentID: "PNUT-USDT-SWAP", BaseAsset: "PNUT", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "10", ContractValueAsset: "PNUT",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.00001", Status: exchange.StatusLive,
		})
	}))
	_, err := storetest.BlockInstrument(fixture.store, store.BlockedInstrumentRecord{
		Exchange: "okx", MarketType: "swap", ExchangeSymbol: "PNUT-USDT-SWAP", Reason: "下架", BlockedAt: 1,
	})
	require.NoError(t, err)

	prices := &accountPriceStub{
		errs: map[string]error{"account-b:PNUT-USDT-SWAP": okxNotFoundErr()},
	}
	resolver := WeightResolver{Store: fixture.store, Prices: prices, Equity: conversionEquityStub{}, Now: func() time.Time { return fixture.now }}
	req := &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: "target-wait", LogicalAccountId: "logical-1", InstanceId: "inst-1", SessionId: "sess-1", StrategyId: "strat-1",
		BarEndTime: 1000, ValidUntil: 3000,
		Targets: []*eventpb.InstrumentWeightTarget{{InstrumentId: "PNUT-USDT-SWAP", MarketType: "swap", TargetWeight: "0.2"}},
	}
	_, err = resolver.Resolve(ctx, req, "space-1")
	require.Error(t, err)
	require.True(t, exchange.IsInstrumentNotFound(err))

	okxInst, getErr := fixture.store.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, getErr)
	require.Equal(t, exchange.StatusDelisted, okxInst.Status)
}

// 非“标的不存在”的临时取价错误（限流/超时等）不误标 DELISTED、也不静默回退，原样返回重试。
func TestWeightResolverDoesNotRetireOrFallbackOnTransientError(t *testing.T) {
	ctx := context.Background()
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	transientErr := &exchange.Error{Kind: exchange.ErrorRateLimited, Code: "50011", Err: errors.New("rate limited")}
	prices := &accountPriceStub{
		errs:   map[string]error{"account-a:BTCUSDT": transientErr},
		quotes: map[string]Quote{"account-b:BTC-USDT-SWAP": {Price: shared.MustDecimal("100"), UpdatedAt: fixture.now}},
	}
	resolver := WeightResolver{Store: fixture.store, Prices: prices, Equity: conversionEquityStub{}, Now: func() time.Time { return fixture.now }}
	req := &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: "target-transient", LogicalAccountId: "logical-1", InstanceId: "inst-1", SessionId: "sess-1", StrategyId: "strat-1",
		BarEndTime: 1000, ValidUntil: 3000,
		Targets: []*eventpb.InstrumentWeightTarget{{InstrumentId: "BTC-USDT-SWAP", MarketType: "swap", TargetWeight: "0.5"}},
	}

	_, err := resolver.Resolve(ctx, req, "space-1")
	require.ErrorIs(t, err, transientErr)
	require.Equal(t, []string{"account-a:BTCUSDT"}, prices.calls)

	rec, err := fixture.store.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "BTCUSDT")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusTrading, rec.Status)
}

// 执行器在刷新窗口内遇到首选成员报价返回 51001：标为 DELISTED 并自动切到下一个成员下单，不让整轮收敛报错。
func TestExecutorFallsBackToNextMemberOnInstrumentNotFound(t *testing.T) {
	ctx := context.Background()
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "2"}})

	prices := &accountPriceStub{
		errs: map[string]error{"account-a:BTCUSDT": binanceNotFoundErr()},
		quotes: map[string]Quote{
			"account-b:BTC-USDT-SWAP": {Price: shared.MustDecimal("100"), UpdatedAt: fixture.now},
		},
	}
	exec := fixture.executor()
	exec.Prices = prices

	result, err := exec.Converge(ctx, "space-1", "logical-1")
	require.NoError(t, err)
	require.Equal(t, StatusConverging, result.Status)
	require.Len(t, fixture.orders.specs, 1)
	require.Equal(t, "account-b", fixture.orders.specs[0].TradingAccountID)
	require.Equal(t, "BTC-USDT-SWAP", fixture.orders.specs[0].InstrumentID)

	rec, err := fixture.store.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "BTCUSDT")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, rec.Status)
}

// 首选返回 51001、次选返回限流等临时错误：首选标为 DELISTED，原样返回次选错误，次选保持 TRADING 不误标。
func TestWeightResolverPrimary51001SecondaryTransientErrorRetiresPrimaryOnly(t *testing.T) {
	ctx := context.Background()
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	transientErr := &exchange.Error{Kind: exchange.ErrorRateLimited, Code: "50011", Err: errors.New("rate limited")}
	prices := &accountPriceStub{
		errs: map[string]error{
			"account-a:BTCUSDT":       binanceNotFoundErr(),
			"account-b:BTC-USDT-SWAP": transientErr,
		},
	}
	resolver := WeightResolver{Store: fixture.store, Prices: prices, Equity: conversionEquityStub{}, Now: func() time.Time { return fixture.now }}
	req := &eventpb.LogicalAccountTargetWeightRequested{
		TargetId: "target-fallback-err", LogicalAccountId: "logical-1", InstanceId: "inst-1", SessionId: "sess-1", StrategyId: "strat-1",
		BarEndTime: 1000, ValidUntil: 3000,
		Targets: []*eventpb.InstrumentWeightTarget{{InstrumentId: "BTC-USDT-SWAP", MarketType: "swap", TargetWeight: "0.5"}},
	}
	_, err := resolver.Resolve(ctx, req, "space-1")
	require.ErrorIs(t, err, transientErr)

	binanceRec, err := fixture.store.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "BTCUSDT")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, binanceRec.Status)
	okxRec, err := fixture.store.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "BTC-USDT-SWAP")
	require.NoError(t, err)
	require.True(t, exchange.StatusTradable(okxRec.Status), "次选标的保持可交易状态：%s", okxRec.Status)
}

// DELISTED 且不在下架名单中的标的不能被当成“暂不可交易（suspended）”静默跳过或删除目标项：
// - 持有残留永续仓位或现货余额时，明确记入 BlockedTarget（INSTRUMENT_UNAVAILABLE）；
// - 目标要求该标的且无可用成员时，多轮收敛始终保持 StatusBlocked（绝不翻转成 CONVERGED）。
func TestExecutorDelistedOutsideBlockedSetReportsInstrumentUnavailableInsteadOfConverged(t *testing.T) {
	ctx := context.Background()
	fixture := newTargetFixture(t, exchange.MarketTypeSwap)
	require.NoError(t, fixture.store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "BTCUSDT",
			InstrumentID: "BTC-USDT-SWAP", BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "1", ContractValueAsset: "BTC",
			ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", MinNotional: "5",
			Status: exchange.StatusDelisted,
		}); err != nil {
			return err
		}
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "okx", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "BTC-USDT-SWAP",
			InstrumentID: "BTC-USDT-SWAP", BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "1", ContractValueAsset: "BTC",
			ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1",
			Status: exchange.StatusDelisted,
		})
	}))
	fixture.position(t, "account-a", "BTCUSDT", "1")
	fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "2"}})

	exec := fixture.executor()
	for range 2 {
		result, err := exec.Converge(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusBlocked, result.Status, "未入下架名单的 DELISTED 标的必须阻塞暴露给人工，不能伪装成 CONVERGED")
		current, err := fixture.store.GetLogicalAccountTarget(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.NotEmpty(t, current.BlockedTargets)
		for _, item := range current.BlockedTargets {
			require.Equal(t, store.BlockedReasonInstrumentUnavailable, item.ReasonCode)
		}
	}
}

// 全部候选成员取价返回标的不存在时：
// - 不在下架名单中：记 BlockedReasonInstrumentUnavailable（且带账户前缀，不误标 ORDER_RULE / 成员容量不足）；
// - 在下架名单中（reduceOnly 减仓窗口内交易所已下架）：标 DELISTED 并按跳过处理，不卡在 StatusBlocked。
func TestExecutorAllCandidatesNotFoundClassifiesUnavailableAndSkipsWhenBlocked(t *testing.T) {
	t.Run("不在下架名单记 INSTRUMENT_UNAVAILABLE", func(t *testing.T) {
		ctx := context.Background()
		fixture := newTargetFixture(t, exchange.MarketTypeSwap)
		fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "2"}})
		exec := fixture.executor()
		exec.Prices = &accountPriceStub{
			errs: map[string]error{
				"account-a:BTCUSDT":       binanceNotFoundErr(),
				"account-b:BTC-USDT-SWAP": okxNotFoundErr(),
			},
		}
		result, err := exec.Converge(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusBlocked, result.Status)
		current, err := fixture.store.GetLogicalAccountTarget(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Len(t, current.BlockedTargets, 1)
		require.Equal(t, store.BlockedReasonInstrumentUnavailable, current.BlockedTargets[0].ReasonCode)
		require.Contains(t, current.BlockedTargets[0].Reason, "account-a: 标的已下架")
		require.Contains(t, current.BlockedTargets[0].Reason, "account-b: 标的已下架")
		require.NotContains(t, current.BlockedTargets[0].Reason, "成员容量不足")
	})

	t.Run("在下架名单减仓遇 51001 标 DELISTED 并跳过不阻塞", func(t *testing.T) {
		ctx := context.Background()
		fixture := newTargetFixture(t, exchange.MarketTypeSwap)
		// 两个成员都在下架名单中，account-a 持有 2 份仓位，目标为 0（减仓）；取价时返回 -1121 / 51001。
		_, err := storetest.BlockInstrument(fixture.store, store.BlockedInstrumentRecord{
			Exchange: "binance", MarketType: "swap", ExchangeSymbol: "BTCUSDT", Reason: "下架", BlockedAt: 1,
		})
		require.NoError(t, err)
		_, err = storetest.BlockInstrument(fixture.store, store.BlockedInstrumentRecord{
			Exchange: "okx", MarketType: "swap", ExchangeSymbol: "BTC-USDT-SWAP", Reason: "下架", BlockedAt: 1,
		})
		require.NoError(t, err)
		fixture.position(t, "account-a", "BTCUSDT", "2")
		fixture.target(t, []store.InstrumentQuantity{})

		exec := fixture.executor()
		exec.Prices = &accountPriceStub{
			errs: map[string]error{
				"account-a:BTCUSDT":       binanceNotFoundErr(),
				"account-b:BTC-USDT-SWAP": okxNotFoundErr(),
			},
		}
		result, err := exec.Converge(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverged, result.Status, "下架名单中的标的取价确认已下架后应跳过，不卡在 BLOCKED")
		current, err := fixture.store.GetLogicalAccountTarget(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Empty(t, current.BlockedTargets)

		binanceRec, err := fixture.store.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "BTCUSDT")
		require.NoError(t, err)
		require.Equal(t, exchange.StatusDelisted, binanceRec.Status)
	})

	t.Run("双成员减仓仅一方在下架名单时不得掩盖另一方残留仓位", func(t *testing.T) {
		ctx := context.Background()
		fixture := newTargetFixture(t, exchange.MarketTypeSwap)
		// 仅 binance 在下架名单中，okx 不在名单中；两家都持有真实仓位且均返回标的不存在。
		_, err := storetest.BlockInstrument(fixture.store, store.BlockedInstrumentRecord{
			Exchange: "binance", MarketType: "swap", ExchangeSymbol: "BTCUSDT", Reason: "下架", BlockedAt: 1,
		})
		require.NoError(t, err)
		fixture.position(t, "account-a", "BTCUSDT", "1")
		fixture.position(t, "account-b", "BTC-USDT-SWAP", "2")
		fixture.target(t, []store.InstrumentQuantity{})

		exec := fixture.executor()
		exec.Prices = &accountPriceStub{
			errs: map[string]error{
				"account-a:BTCUSDT":       binanceNotFoundErr(),
				"account-b:BTC-USDT-SWAP": okxNotFoundErr(),
			},
		}
		result, err := exec.Converge(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusBlocked, result.Status, "未入名单的成员残留仓位不得被另一方的名单跳过掩盖")
		current, err := fixture.store.GetLogicalAccountTarget(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Len(t, current.BlockedTargets, 1)
		require.Equal(t, store.BlockedReasonInstrumentUnavailable, current.BlockedTargets[0].ReasonCode)
	})

	t.Run("刷新窗口内加仓一方刚下架且另一方零头低于最小名义金额时仍判已满足", func(t *testing.T) {
		ctx := context.Background()
		fixture := newTargetFixture(t, exchange.MarketTypeSwap)
		require.NoError(t, fixture.store.DBForTest().Exec(
			`UPDATE t_trade_instruments SET c_min_notional = '5' WHERE c_exchange = 'okx' AND c_exchange_symbol = 'BTC-USDT-SWAP'`,
		).Error)
		fixture.store.InvalidateCaches()
		// 已有同向持仓 0.5，目标 0.54：差额 0.04（占比约 7.4% 大于默认调仓阈值且大于步长 0.001，但 0.04 * 100 = 4 < 最小名义金额 5）。
		// account-a 在取价时返回 -1121（instrumentUnavailable=1），account-b 正常取价后因低于最小名义金额记 tooSmall=1 -> 应直接判 CONVERGED。
		fixture.position(t, "account-b", "BTC-USDT-SWAP", "0.5")
		fixture.target(t, []store.InstrumentQuantity{{InstrumentID: "BTC-USDT-SWAP", Quantity: "0.54"}})

		prices := &accountPriceStub{
			errs: map[string]error{"account-a:BTCUSDT": binanceNotFoundErr()},
			quotes: map[string]Quote{
				"account-b:BTC-USDT-SWAP": {Price: shared.MustDecimal("100"), UpdatedAt: fixture.now},
			},
		}
		exec := fixture.executor()
		exec.Prices = prices
		result, err := exec.Converge(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverged, result.Status)
		require.Contains(t, prices.calls, "account-a:BTCUSDT")
		require.Contains(t, prices.calls, "account-b:BTC-USDT-SWAP")
		current, err := fixture.store.GetLogicalAccountTarget(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Empty(t, current.BlockedTargets)
		binanceRec, err := fixture.store.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "swap", "BTCUSDT")
		require.NoError(t, err)
		require.Equal(t, exchange.StatusDelisted, binanceRec.Status)
	})
}

// 币安普通实盘账户（需现货/合约钱包划转）在现货买入遇到 -1121 时：
// spotBuyPrecheck 立刻标币安该现货为 DELISTED，不触发钱包划转等待，
// 有备选成员（OKX）时自动回退由备选成员买入；无备选成员时直接记 INSTRUMENT_UNAVAILABLE。
func TestExecutorSpotBuyPrecheckHandlesBinanceStandardInvalidSymbol(t *testing.T) {
	t.Run("有备选 OKX 成员时跳过币安划转并回退 OKX 下单", func(t *testing.T) {
		ctx := context.Background()
		f, fake, newExecutor := newWalletIntegration(t)
		require.NoError(t, f.store.DBForTest().Exec(`UPDATE t_logical_accounts SET c_environment = 'PRODUCTION' WHERE c_logical_account_id = 'logical-1'`).Error)
		// 增加一个就绪的 OKX 现货备选成员，支持 BTC-USDT-SPOT。
		require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
			if err := tx.CreateTradingAccount(store.TradingAccountRecord{
				SpaceID: "space-1", TradingAccountID: "account-okx", Name: "okx-live",
				Exchange: "okx", Markets: []string{"spot"}, ExecutionMode: "LIVE", Environment: "PRODUCTION",
				CredentialSecretID: "secret-2", AccountMode: string(exchange.AccountModeOKXUnified),
				SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
				Snapshot: store.TradingAccountSnapshot{
					Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Available: "50000", Total: "50000"}},
					AvailableFunds:    "50000",
					ExchangeUpdatedAt: f.now.UnixMilli(),
				},
			}); err != nil {
				return err
			}
			if err := tx.PauseLogicalAccount("space-1", "logical-1", store.UserPause("add-okx")); err != nil {
				return err
			}
			if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
				SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-okx", Enabled: true, Priority: 2,
			}); err != nil {
				return err
			}
			if err := tx.ResumeLogicalAccount("space-1", "logical-1"); err != nil {
				return err
			}
			return tx.UpsertInstrument(store.InstrumentRecord{
				Exchange: "okx", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "BTC-USDT",
				InstrumentID: "BTC-USDT-SPOT", BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
				ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", MinNotional: "5",
				Status: exchange.StatusLive,
			})
		}))

		exec := newExecutor()
		exec.Prices = &accountPriceStub{
			errs: map[string]error{"account-a:BTCUSDT": binanceNotFoundErr()},
			quotes: map[string]Quote{
				"account-okx:BTC-USDT": {Price: shared.MustDecimal("50000"), UpdatedAt: f.now},
			},
		}
		result, err := exec.Converge(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusConverging, result.Status)
		require.Empty(t, fake.Calls(), "币安标的已下架时不应为它发起现货钱包划转")
		require.Len(t, f.orders.specs, 1)
		require.Equal(t, "account-okx", f.orders.specs[0].TradingAccountID)

		binanceRec, err := f.store.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "spot", "BTCUSDT")
		require.NoError(t, err)
		require.Equal(t, exchange.StatusDelisted, binanceRec.Status)
	})

	t.Run("无备选成员时直接记 INSTRUMENT_UNAVAILABLE 且不触发划转", func(t *testing.T) {
		ctx := context.Background()
		f, fake, newExecutor := newWalletIntegration(t)
		exec := newExecutor()
		exec.Prices = &accountPriceStub{
			errs: map[string]error{"account-a:BTCUSDT": binanceNotFoundErr()},
		}
		result, err := exec.Converge(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Equal(t, StatusBlocked, result.Status)
		require.Empty(t, fake.Calls(), "不进入钱包划转重试")
		current, err := f.store.GetLogicalAccountTarget(ctx, "space-1", "logical-1")
		require.NoError(t, err)
		require.Len(t, current.BlockedTargets, 1)
		require.Equal(t, store.BlockedReasonInstrumentUnavailable, current.BlockedTargets[0].ReasonCode)

		binanceRec, err := f.store.GetInstrumentInEnvironment(ctx, "binance", "PRODUCTION", "spot", "BTCUSDT")
		require.NoError(t, err)
		require.Equal(t, exchange.StatusDelisted, binanceRec.Status)
	})
}
