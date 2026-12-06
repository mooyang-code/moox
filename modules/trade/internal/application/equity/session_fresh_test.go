package equity

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/ashare"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/stretchr/testify/require"
)

type sessionCatalog map[exchange.Exchange]execution.ExchangeDescriptor

func (c sessionCatalog) Descriptor(name exchange.Exchange) (execution.ExchangeDescriptor, bool) {
	descriptor, ok := c[name]
	return descriptor, ok
}

// beijing 把北京时间写成 UTC 时刻。
func beijing(value string) time.Time {
	parsed, err := time.Parse("2006-01-02 15:04:05", value)
	if err != nil {
		panic(err)
	}
	return parsed.Add(-8 * time.Hour).UTC()
}

func seedStockAccount(t *testing.T, lastSync time.Time) *store.Store {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tradeStore.Close() })
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "stock-1", Name: "A 股模拟",
			Exchange: "ashare", Markets: []string{"equity"}, ExecutionMode: "PAPER", Environment: "PAPER",
			SettlementAsset: "CNY", Status: "ENABLED", Ready: true, LastSyncAt: lastSync.UnixMilli(),
			Snapshot: store.TradingAccountSnapshot{
				Balances: []store.AssetBalance{
					{Wallet: "UNIFIED", Asset: "CNY", Available: "1000000", Total: "1000000"},
					{Wallet: "UNIFIED", Asset: "600519.XSHG", Available: "100", Total: "100"},
				},
				ExchangeUpdatedAt: lastSync.UnixMilli(),
			},
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical", Environment: "PAPER",
			SettlementAsset: "CNY", PauseReason: "test",
		}); err != nil {
			return err
		}
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "ashare", MarketType: "equity", ExchangeSymbol: "600519.XSHG", InstrumentID: "600519.XSHG",
			BaseAsset: "600519.XSHG", QuoteAsset: "CNY", SettlementAsset: "CNY",
			ExchangeQuantityStep: "100", MinExchangeQuantity: "100", PriceTick: "0.01", Status: "TRADING",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "stock-1", Enabled: true,
		}); err != nil {
			return err
		}
		return storetest.CreateFilledOrder(tx, store.OrderRecord{
			SpaceID: "space-1", TradingAccountID: "stock-1", OrderID: "bought", ClientOrderID: "bought",
			Exchange: "ashare", MarketType: "equity", ExchangeSymbol: "600519.XSHG", InstrumentID: "600519.XSHG",
			OrderType: "MARKET", Side: "BUY", Quantity: "100", FilledQuantity: "100", ReferencePrice: "1450", State: "FILLED",
			OwnerType: "OPERATOR", OwnerID: "action-1", LogicalAccountID: "logical-1", Version: 1,
		})
	}))
	return tradeStore
}

func stockEquityService(t *testing.T, tradeStore *store.Store, now time.Time, quoteAt time.Time) *Service {
	t.Helper()
	session, err := ashare.NewSession()
	require.NoError(t, err)
	adapter := &equityTestAdapter{price: exchange.ReferencePrice{Price: shared.MustDecimal("1453"), UpdatedAt: quoteAt}}
	return &Service{
		Store: tradeStore, Adapters: equityTestAdapters{adapter: adapter}, Now: func() time.Time { return now },
		Exchanges: sessionCatalog{exchange.ExchangeAShare: {Exchange: exchange.ExchangeAShare, Session: session}},
	}
}

// 周六上午：余额每 30 秒同步一次，持仓报价是周五收盘后的，权益照常可用，周五 15:00 的目标第二天也能换算。
func TestStockEquityStaysFreshOutsideSessionWithCloseQuote(t *testing.T) {
	now := beijing("2026-11-07 10:00:00")
	tradeStore := seedStockAccount(t, now.Add(-20*time.Second))
	service := stockEquityService(t, tradeStore, now, beijing("2026-11-06 16:14:58"))

	require.NoError(t, service.SampleAccount(context.Background(), "stock-1"))
	equity, sourceTime, err := service.ResolveLogicalAccountEquity(context.Background(), "space-1", "logical-1")
	require.NoError(t, err, "时段外有效的收盘价不拉低权益的来源时间")
	require.Equal(t, "1145300", equity.String())
	require.Equal(t, now.Add(-20*time.Second).UnixMilli(), sourceTime)
}

// 反例：夜里余额同步失败超过 90 秒，权益仍然判为过期（只放宽报价时间，不放宽同步时间）：
// 组合权益算不出来，净值曲线采样也跟着跳过，不写一个不完整的点。
func TestStockEquityStillRequiresRecentBalanceSync(t *testing.T) {
	ctx := context.Background()
	now := beijing("2026-11-07 10:00:00")
	tradeStore := seedStockAccount(t, now.Add(-2*time.Minute))
	service := stockEquityService(t, tradeStore, now, beijing("2026-11-06 16:14:58"))

	_, _, err := service.ResolveLogicalAccountEquity(ctx, "space-1", "logical-1")
	require.ErrorIs(t, err, ErrLogicalEquityIncomplete)
	require.ErrorContains(t, err, "余额快照已过期")

	require.NoError(t, service.SampleAccount(ctx, "stock-1"))
	points, err := tradeStore.ListLogicalAccountEquityPoints(ctx, "space-1", "logical-1", 0, 0)
	require.NoError(t, err)
	require.Empty(t, points)
}

// 降级用的最后已知价按报价的新鲜度规则判断：时段外按收盘价规则，夜里不会过了 90 秒就失效；
// 仍在交易、暂时取价失败时用它顶上，不发关注项；停止交易照旧发关注项；到了下一个交易时段就不再沿用。
func TestDegradedLastPriceFollowsSession(t *testing.T) {
	session, err := ashare.NewSession()
	require.NoError(t, err)
	account := store.TradingAccountRecord{Exchange: "ashare"}
	freshAt := func(now time.Time) func(time.Time) bool {
		service := &Service{
			Now:       func() time.Time { return now },
			Exchanges: sessionCatalog{exchange.ExchangeAShare: {Exchange: exchange.ExchangeAShare, Session: session}},
		}
		return service.quoteFresh(account)
	}
	last := execution.LastPrice{Price: shared.MustDecimal("10"), At: beijing("2026-11-06 15:00:03")}
	night := freshAt(beijing("2026-11-07 03:00:00"))
	value, err := execution.DegradedPrice(context.Background(), execution.ValuationQuoteFailed, last, night, nil, context.DeadlineExceeded)
	require.NoError(t, err)
	require.Equal(t, "10", value.Price.String())
	require.True(t, value.Transient, "仍在交易、暂时取价失败时用最后已知价顶上，不发关注项")
	halted, err := execution.DegradedPrice(context.Background(), execution.ValuationNotTrading, last, night, nil, context.DeadlineExceeded)
	require.NoError(t, err)
	require.False(t, halted.Transient, "停止交易照旧发关注项")
	monday := freshAt(beijing("2026-11-09 10:00:00"))
	_, err = execution.DegradedPrice(context.Background(), execution.ValuationQuoteFailed, last, monday, nil, context.DeadlineExceeded)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// 时段内照原来的 90 秒：两分钟前的报价过期，估值失败（降级规则里也没有可用的最后已知价）。
// 这里余额同步只有 10 秒，唯一会过期的输入就是报价。
func TestStockEquityInSessionUsesNormalWindow(t *testing.T) {
	ctx := context.Background()
	now := beijing("2026-11-06 10:00:00")
	tradeStore := seedStockAccount(t, now.Add(-10*time.Second))
	service := stockEquityService(t, tradeStore, now, now.Add(-2*time.Minute))

	_, _, err := service.ResolveLogicalAccountEquity(ctx, "space-1", "logical-1")
	require.ErrorIs(t, err, ErrMemberValuationFailed)
	require.ErrorContains(t, service.SampleAccount(ctx, "stock-1"), "无法估值")
}
