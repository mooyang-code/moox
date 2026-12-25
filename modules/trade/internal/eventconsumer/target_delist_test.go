package eventconsumer

import (
	"context"
	"errors"
	"testing"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/stretchr/testify/require"
)

// capturingResolver 记下换算器收到的目标，用来确认被跳过的标的已经改成“保持”。
type capturingResolver struct {
	testWeightResolver
	received []*eventpb.InstrumentWeightTarget
}

func (c *capturingResolver) Resolve(ctx context.Context, request *eventpb.LogicalAccountTargetWeightRequested, spaceID string) (targetapp.WeightConversion, error) {
	c.received = request.GetTargets()
	return c.testWeightResolver.Resolve(ctx, request, spaceID)
}

func seedDelistedInstrument(t *testing.T, tradeStore *store.Store, blocked bool) {
	t.Helper()
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "binance", MarketType: "spot", ExchangeSymbol: "FOOUSDT",
			InstrumentID: "FOO-USDT-SPOT", BaseAsset: "FOO", QuoteAsset: "USDT",
			SettlementAsset: "USDT", ExchangeQuantityStep: "0.001",
			MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "BREAK",
		})
	}))
	if blocked {
		_, err := storetest.BlockInstrument(tradeStore, store.BlockedInstrumentRecord{
			Exchange: "binance", MarketType: "spot", ExchangeSymbol: "FOOUSDT", Reason: "下架", BlockedAt: 1,
		})
		require.NoError(t, err)
	}
}

// 名单里已经不能交易的标的：目标里只跳过这一项（改成保持），其余照常接收，不拒绝整份目标。
func TestHandleTargetSkipsBlockedUntradableInstrumentInsteadOfRejecting(t *testing.T) {
	tradeStore := openTargetStore(t)
	seedLogicalTargetAccount(t, tradeStore, true, true)
	seedDelistedInstrument(t, tradeStore, true)
	now := time.Now().UTC()
	resolver := &capturingResolver{}
	options := TargetOptions{Store: tradeStore, Now: func() time.Time { return now }, WeightResolver: resolver}

	result := HandleTarget(context.Background(), logicalTargetDelivery(
		t, now, "target-delist", "runner-1", "logical-1",
		[]*eventpb.InstrumentWeightTarget{
			{InstrumentId: "BTC-USDT-SPOT", MarketType: "spot", TargetWeight: "0.5"},
			{InstrumentId: "FOO-USDT-SPOT", MarketType: "spot", TargetWeight: "0.3"},
		},
	), options)

	require.Equal(t, jetstream.ACK, result.Decision, "err=%v", result.Err)
	held := map[string]bool{}
	for _, target := range resolver.received {
		held[target.GetInstrumentId()] = target.GetHold()
	}
	require.Equal(t, map[string]bool{"BTC-USDT-SPOT": false, "FOO-USDT-SPOT": true}, held)
}

// 不在名单里的不可交易标的仍然整份拒绝。
func TestHandleTargetStillRejectsUntradableInstrumentOutsideTheList(t *testing.T) {
	tradeStore := openTargetStore(t)
	seedLogicalTargetAccount(t, tradeStore, true, true)
	seedDelistedInstrument(t, tradeStore, false)
	now := time.Now().UTC()

	result := HandleTarget(context.Background(), logicalTargetDelivery(
		t, now, "target-untradable", "runner-1", "logical-1",
		[]*eventpb.InstrumentWeightTarget{{InstrumentId: "FOO-USDT-SPOT", MarketType: "spot", TargetWeight: "0.3"}},
	), targetOptions(tradeStore, now))

	require.Equal(t, jetstream.TERM, result.Decision)
	require.Contains(t, result.Err.Error(), "FOO-USDT-SPOT")
}

type fixedEquityStub struct{ equity shared.Decimal }

func (e fixedEquityStub) ResolveLogicalAccountEquity(context.Context, string, string) (shared.Decimal, int64, error) {
	return e.equity, 1000, nil
}

type mapPriceSource struct {
	quotes map[string]targetapp.Quote
	errs   map[string]error
}

func (m mapPriceSource) LatestPrice(_ context.Context, accountID string, key exchange.SymbolKey) (targetapp.Quote, error) {
	k := accountID + ":" + key.Symbol
	if err, ok := m.errs[k]; ok {
		return targetapp.Quote{}, err
	}
	return m.quotes[k], nil
}

// 端到端回归：OKX(优先级 1) 标的表残留 live 且取价回 51001、币安(优先级 2) 正常 TRADING；
// HandleTarget 首次投递即完成回退换算并 ACK，同时将 OKX 陈旧记录更新为 DELISTED，不会反复 NAK 触发 target_rejected。
func TestHandleTargetRecoversFromStaleOKX51001ViaBinanceFallback(t *testing.T) {
	ctx := context.Background()
	tradeStore := openTargetStore(t)
	now := time.Now().UTC()
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		for _, acc := range []store.TradingAccountRecord{
			{
				SpaceID: "space-1", TradingAccountID: "okx-paper", Name: "OKX 模拟",
				Exchange: "okx", Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER",
				SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
			},
			{
				SpaceID: "space-1", TradingAccountID: "binance-paper", Name: "币安模拟",
				Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER",
				SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
			},
		} {
			if err := tx.CreateTradingAccount(acc); err != nil {
				return err
			}
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-swap", Name: "默认合约模拟组合",
			ControlMode: "STRATEGY", Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "setup",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-swap", TradingAccountID: "okx-paper", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-swap", TradingAccountID: "binance-paper", Enabled: true, Priority: 2,
		}); err != nil {
			return err
		}
		if err := tx.ResumeLogicalAccount("space-1", "logical-swap"); err != nil {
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
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.00001", Status: exchange.StatusTrading,
		})
	}))

	resolver := &targetapp.WeightResolver{
		Store:  tradeStore,
		Equity: fixedEquityStub{equity: shared.MustDecimal("10000")},
		Now:    func() time.Time { return now },
		Prices: mapPriceSource{
			errs: map[string]error{
				"okx-paper:PNUT-USDT-SWAP": &exchange.Error{
					Kind: exchange.ErrorRejected, Code: exchange.CodeOKXInstrumentNotFound,
					Err: errors.New("Instrument ID, Instrument ID code, or Spread ID doesn't exist."),
				},
			},
			quotes: map[string]targetapp.Quote{
				"binance-paper:PNUTUSDT": {Price: shared.MustDecimal("0.5"), UpdatedAt: now},
			},
		},
	}
	options := TargetOptions{Store: tradeStore, Now: func() time.Time { return now }, WeightResolver: resolver}
	delivery := logicalTargetDelivery(
		t, now, "target-pnut-51001", "runner-1", "logical-swap",
		[]*eventpb.InstrumentWeightTarget{{InstrumentId: "PNUT-USDT", MarketType: "swap", TargetWeight: "0.1"}},
	)
	result := HandleTarget(ctx, delivery, options)
	require.Equal(t, jetstream.ACK, result.Decision, "err=%v", result.Err)

	okxRec, err := tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, okxRec.Status)
}

// 不在下架名单中的标的若唯一就绪成员返回 51001：首次重试将陈旧标的表标成 DELISTED，
// 下一次投递（delivery_count=2 < 5）即在入口按 unsupported_instrument 明确终止，不再无限重试刷屏。
func TestHandleTargetTerminatesAsUnsupportedAfterNotFoundOutsideBlockedList(t *testing.T) {
	ctx := context.Background()
	tradeStore := openTargetStore(t)
	now := time.Now().UTC()
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "okx-only", Name: "OKX 单成员",
			Exchange: "okx", Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER",
			SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-okx", Name: "OKX 模拟组合",
			ControlMode: "STRATEGY", Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "setup",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-okx", TradingAccountID: "okx-only", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.ResumeLogicalAccount("space-1", "logical-okx"); err != nil {
			return err
		}
		return tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "okx", Environment: "PRODUCTION", MarketType: "swap", ExchangeSymbol: "GHOST-USDT-SWAP",
			InstrumentID: "GHOST-USDT-SWAP", BaseAsset: "GHOST", QuoteAsset: "USDT", SettlementAsset: "USDT",
			Linear: true, ContractValue: "10", ContractValueAsset: "GHOST",
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.0001", Status: exchange.StatusLive,
		})
	}))

	resolver := &targetapp.WeightResolver{
		Store:  tradeStore,
		Equity: fixedEquityStub{equity: shared.MustDecimal("10000")},
		Now:    func() time.Time { return now },
		Prices: mapPriceSource{
			errs: map[string]error{
				"okx-only:GHOST-USDT-SWAP": &exchange.Error{
					Kind: exchange.ErrorRejected, Code: exchange.CodeOKXInstrumentNotFound,
					Err: errors.New("Instrument ID, Instrument ID code, or Spread ID doesn't exist."),
				},
			},
		},
	}
	options := TargetOptions{Store: tradeStore, Now: func() time.Time { return now }, WeightResolver: resolver}
	delivery := logicalTargetDelivery(
		t, now, "target-ghost-1", "runner-1", "logical-okx",
		[]*eventpb.InstrumentWeightTarget{{InstrumentId: "GHOST-USDT", MarketType: "swap", TargetWeight: "0.1"}},
	)
	first := HandleTarget(ctx, delivery, options)
	require.Equal(t, jetstream.RETRY, first.Decision)

	delivery.DeliveryCount = 2
	second := HandleTarget(ctx, delivery, options)
	require.Equal(t, jetstream.TERM, second.Decision)
	require.Contains(t, second.Err.Error(), "GHOST-USDT-SWAP")
}

// 试运行影子目标同样在首选 OKX 返回 51001 时立即标 DELISTED 并回退币安完成换算落库。
func TestHandleShadowTargetRecoversFromStaleOKX51001ViaBinanceFallback(t *testing.T) {
	ctx := context.Background()
	tradeStore := openTargetStore(t)
	now := time.Now().UTC()
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		for _, acc := range []store.TradingAccountRecord{
			{
				SpaceID: "space-1", TradingAccountID: "okx-paper", Name: "OKX 模拟",
				Exchange: "okx", Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER",
				SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
			},
			{
				SpaceID: "space-1", TradingAccountID: "binance-paper", Name: "币安模拟",
				Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER", Environment: "PAPER",
				SettlementAsset: "USDT", MarginMode: "CROSS", Status: "ENABLED", Ready: true,
			},
		} {
			if err := tx.CreateTradingAccount(acc); err != nil {
				return err
			}
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "影子测试组合",
			ControlMode: "STRATEGY", Environment: "PAPER", SettlementAsset: "USDT", PauseReason: "setup",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "okx-paper", Enabled: true, Priority: 1,
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "binance-paper", Enabled: true, Priority: 2,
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
			ExchangeQuantityStep: "1", MinExchangeQuantity: "1", PriceTick: "0.00001", Status: exchange.StatusTrading,
		})
	}))

	resolver := &targetapp.WeightResolver{
		Store:  tradeStore,
		Equity: fixedEquityStub{equity: shared.MustDecimal("10000")},
		Now:    func() time.Time { return now },
		Prices: mapPriceSource{
			errs: map[string]error{
				"okx-paper:PNUT-USDT-SWAP": &exchange.Error{
					Kind: exchange.ErrorRejected, Code: exchange.CodeOKXInstrumentNotFound,
					Err: errors.New("Instrument ID, Instrument ID code, or Spread ID doesn't exist."),
				},
			},
			quotes: map[string]targetapp.Quote{
				"binance-paper:PNUTUSDT": {Price: shared.MustDecimal("0.5"), UpdatedAt: now},
			},
		},
	}
	options := TargetOptions{Store: tradeStore, Now: func() time.Time { return now }, WeightResolver: resolver}
	delivery := shadowDelivery(
		t, now, "shadow-pnut-51001",
		[]*eventpb.InstrumentWeightTarget{{InstrumentId: "PNUT-USDT", MarketType: "swap", TargetWeight: "0.1"}},
	)
	result := HandleTarget(ctx, delivery, options)
	require.Equal(t, jetstream.ACK, result.Decision, "err=%v", result.Err)

	okxRec, err := tradeStore.GetInstrumentInEnvironment(ctx, "okx", "PRODUCTION", "swap", "PNUT-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, exchange.StatusDelisted, okxRec.Status)
	shadows, err := tradeStore.ListShadowTargets(ctx, "space-1", "runner-1", 10)
	require.NoError(t, err)
	require.Len(t, shadows, 1)
	require.Equal(t, "shadow-pnut-51001", shadows[0].TargetID)
}

// 配对的一条腿临时停牌：不拒绝整份目标，这一对两条腿都保持，其他标的照常；一条腿已经下架时只标记这条腿保持、保留原权重，
// 执行器据此把另一条腿平掉。
func TestCheckTargetInstrumentsHoldsPairWithUntradableLeg(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		tradeStore := openTargetStore(t)
		seedLogicalTargetAccount(t, tradeStore, true, true)
		seedDelistedInstrument(t, tradeStore, blocked)
		request, result, done := checkTargetInstruments(context.Background(), tradeStore, nil, "space-1", &eventpb.LogicalAccountTargetWeightRequested{
			LogicalAccountId: "logical-1", Targets: []*eventpb.InstrumentWeightTarget{
				{InstrumentId: "BTC-USDT-SPOT", MarketType: "spot", TargetWeight: "0.3", PairId: "p"},
				{InstrumentId: "FOO-USDT-SPOT", MarketType: "spot", TargetWeight: "-0.3", PairId: "p"},
			},
		})
		require.False(t, done, "err=%v", result.Err)
		require.Equal(t, !blocked, request.GetTargets()[0].GetHold(), "停牌时另一条腿也保持，下架时不保持")
		require.True(t, request.GetTargets()[1].GetHold())
		require.Equal(t, "-0.3", request.GetTargets()[1].GetTargetWeight())
	}
}
