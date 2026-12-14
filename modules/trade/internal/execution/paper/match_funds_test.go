package paper

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// unrelatedHoldingFacts 是一个现货模拟账户：USDT 现金（本单冻结了 100.2）和一笔与本单无关的 ETH 持仓。
type unrelatedHoldingFacts struct {
	FactStore
}

func (unrelatedHoldingFacts) GetTradingAccountByID(context.Context, string) (store.TradingAccountRecord, error) {
	return store.TradingAccountRecord{
		SpaceID: "space", TradingAccountID: "paper", Name: "模拟盘", Exchange: "binance", Markets: []string{"spot"},
		ExecutionMode: "PAPER", SettlementAsset: "USDT",
	}, nil
}

func (unrelatedHoldingFacts) GetPaperBalanceSnapshot(context.Context, string, string) (store.PaperBalanceSnapshot, error) {
	return store.PaperBalanceSnapshot{
		Totals:   map[string]shared.Decimal{"USDT": shared.MustDecimal("1000"), "ETH": shared.MustDecimal("3")},
		Reserved: map[string]shared.Decimal{"USDT": shared.MustDecimal("100.2")},
	}, nil
}

func (unrelatedHoldingFacts) ListPositions(context.Context, string, string, exchange.SymbolKey) ([]store.PositionRecord, error) {
	return nil, nil
}

// quoteDownMarket 的参考价一律限流失败，并记下问过哪些标的。
type quoteDownMarket struct {
	execution.MarketDataSource
	asked []string
}

func (m *quoteDownMarket) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	return []exchange.Instrument{
		{MarketType: exchange.MarketTypeSpot, ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT"},
		{MarketType: exchange.MarketTypeSpot, ExchangeSymbol: "ETHUSDT", InstrumentID: "ETH-USDT"},
	}, nil
}

func (m *quoteDownMarket) GetReferencePrice(_ context.Context, key exchange.SymbolKey) (exchange.ReferencePrice, error) {
	m.asked = append(m.asked, key.Symbol)
	return exchange.ReferencePrice{}, &exchange.Error{Kind: exchange.ErrorRateLimited, HTTPStatus: 429}
}

// 无关持仓（ETH）取不到价：快照照常生成——不给现货持仓估值、不发取价请求、不给权益；买单照常按可用资金撮合。
func TestUnrelatedHoldingQuoteFailureKeepsSnapshotAndBuyMatching(t *testing.T) {
	d, _, order := deciderFixture(t, "spot")
	now := d.Now()
	market := &quoteDownMarket{}
	paperAdapter := &Adapter{
		Account:    store.TradingAccountRecord{SpaceID: "space", TradingAccountID: "paper"},
		Store:      unrelatedHoldingFacts{},
		MarketData: market, Now: func() time.Time { return now },
	}

	snapshot, err := paperAdapter.GetAccountSnapshot(context.Background())
	require.NoError(t, err)
	require.Empty(t, market.asked, "快照不给现货持仓估值，不发取价请求")
	require.False(t, snapshot.Present.Equity, "模拟盘快照不给权益，落库的权益由统一公式算")
	require.True(t, snapshot.Present.Balances && snapshot.Present.AvailableFunds)
	balances := map[string]exchange.AssetBalance{}
	for _, balance := range snapshot.Balances {
		balances[balance.Asset] = balance
	}
	require.Equal(t, "899.8", balances["USDT"].Available.String())
	require.Equal(t, "100.2", balances["USDT"].Locked.String())
	require.Equal(t, "3", balances["ETH"].Total.String())
	require.Equal(t, "899.8", snapshot.AvailableFunds.String())

	// 买 1 BTC：按下单时冻结的成交价 100 撮合，所需 100 + 手续费 0.2，可用 899.8 加本单冻结 100.2 足够。
	d.Adapters = deciderAdapters{paperAdapter}
	price := "100"
	order.PaperExecutionPrice = &price
	decision, err := d.Decide(context.Background(), order)
	require.NoError(t, err)
	require.False(t, decision.Cancel || decision.Rest)
	require.Equal(t, "1", decision.Fill.Quantity.String())
	require.Equal(t, "100", decision.Fill.Price.String())
	require.Empty(t, market.asked)
}

// snapshotDownAdapter 读快照总是失败，用来确认哪些单子撮合时要读快照。
type snapshotDownAdapter struct{ *deciderAdapter }

func (snapshotDownAdapter) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	return exchange.AccountSnapshot{}, errors.New("snapshot down")
}

// 只有要花钱的单子撮合时才看资金、读快照：现货卖单、合约只减仓单不读；现货买单要读。
func TestPaperFundsCheckOnlyReadsSnapshotForSpendingOrders(t *testing.T) {
	price := "100"
	t.Run("spot-sell", func(t *testing.T) {
		d, adapter, order := deciderFixture(t, "spot")
		d.Adapters = deciderAdapters{snapshotDownAdapter{adapter}}
		order.Side, order.ReservedAsset, order.RemainingReservedQuantity = "SELL", "BTC", "1"
		order.PaperExecutionPrice = &price
		decision, err := d.Decide(context.Background(), order)
		require.NoError(t, err)
		require.False(t, decision.Cancel || decision.Rest)
		require.Equal(t, "1", decision.Fill.Quantity.String())
	})
	t.Run("swap-reduce-only", func(t *testing.T) {
		d, adapter, order := deciderFixture(t, "swap")
		d.Adapters = deciderAdapters{snapshotDownAdapter{adapter}}
		order.Side, order.ReduceOnly = "SELL", true
		order.PaperExecutionPrice = &price
		decision, err := d.Decide(context.Background(), order)
		require.NoError(t, err)
		require.False(t, decision.Cancel || decision.Rest)
		require.Equal(t, "1", decision.Fill.Quantity.String())
	})
	t.Run("spot-buy", func(t *testing.T) {
		d, adapter, order := deciderFixture(t, "spot")
		d.Adapters = deciderAdapters{snapshotDownAdapter{adapter}}
		order.PaperExecutionPrice = &price
		_, err := d.Decide(context.Background(), order)
		require.ErrorContains(t, err, "snapshot down")
	})
}
