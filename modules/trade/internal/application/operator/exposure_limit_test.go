package operator

import (
	"context"
	"testing"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/stretchr/testify/require"
)

// exposureEquityStub 固定返回组合权益。
type exposureEquityStub string

func (s exposureEquityStub) ResolveLogicalAccountEquity(context.Context, string, string) (shared.Decimal, int64, error) {
	return shared.MustDecimal(string(s)), 2_000, nil
}

func setExposureLimit(t *testing.T, f *operatorFixture, maxGross string) {
	t.Helper()
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.PutRiskSettings(store.RiskSettingsRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", RulesJSON: "{}",
			LimitsJSON: `{"max_gross_weight":"` + maxGross + `"}`,
		})
	}))
}

// 合约：持仓 1 个（价格 100）加本单 1 个共 200，权益 100。
func TestManualOrderChecksGrossExposureLimit(t *testing.T) {
	cases := []struct {
		name     string
		maxGross string
		side     exchange.Side
		rejected bool
	}{
		{name: "加仓超过上限", maxGross: "1.5", side: exchange.SideBuy, rejected: true},
		{name: "加仓在上限内", maxGross: "2", side: exchange.SideBuy},
		{name: "减仓不查", maxGross: "0.1", side: exchange.SideSell},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			f := newOperatorFixture(t, exchange.MarketTypeSwap)
			f.position(t, "account-a", "BTCUSDT", "1")
			setExposureLimit(t, f, item.maxGross)
			service := f.service()
			service.Equity = exposureEquityStub("100")
			command := submissionCommand(f)
			command.Side = item.side

			result, err := service.PlaceOrder(context.Background(), command)

			if !item.rejected {
				require.NoError(t, err)
				require.Len(t, f.orders.specs, 1)
				return
			}
			require.ErrorIs(t, err, ErrExposureLimit)
			require.Equal(t, store.ActionStatusFailed, result.Action.Status)
			require.Empty(t, f.orders.specs, "超过上限时不建子单")
		})
	}
}

// 未成交的开仓单也占敞口。
func TestManualOrderExposureCountsOpenOrders(t *testing.T) {
	f := newOperatorFixture(t, exchange.MarketTypeSwap)
	setControlMode(t, f, "MANUAL")
	f.order(t, store.OrderRecord{
		SpaceID: "space-1", OrderID: "open-buy", TradingAccountID: "account-b", ClientOrderID: "open-buy",
		ExchangeSymbol: "BTC-USDT-SWAP", MarketType: "swap", InstrumentID: "BTC-USDT-SWAP",
		OrderType: string(exchange.OrderTypeMarket), Side: string(exchange.SideBuy), Quantity: "2", FilledQuantity: "1",
		ReferencePrice: "100", OwnerType: string(orderdomain.OwnerOperator), OwnerID: "earlier",
		LogicalAccountID: "logical-1", State: string(orderdomain.Open), Version: 1,
	})
	setExposureLimit(t, f, "1.5")
	service := f.service()
	service.Equity = exposureEquityStub("100")

	_, err := service.PlaceOrder(context.Background(), submissionCommand(f))

	require.ErrorIs(t, err, ErrExposureLimit, "未成交 1 个加本单 1 个共 200，超过 150")
}

// 现货：受管余额按报价算敞口，卖出不查。
func TestManualSpotOrderExposureUsesManagedBalances(t *testing.T) {
	f := newOperatorFixture(t, exchange.MarketTypeSpot)
	// 成交过这个标的，BTC 才算受管资产。
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.SeedInstrumentSummaryForTest(store.InstrumentSummaryRecord{
			SpaceID: "space-1", TradingAccountID: "account-a", MarketType: "spot", ExchangeSymbol: "BTCUSDT",
			InstrumentID: "BTC-USDT-SPOT", Managed: true, Quantity: shared.MustDecimal("1"),
			Cost: shared.MustDecimal("100"), LastPrice: shared.MustDecimal("100"), LastTradedAt: 1_000,
		})
	}))
	account := f.account("account-a")
	account.Snapshot.Balances = append(account.Snapshot.Balances, store.AssetBalance{Wallet: "UNIFIED", Asset: "BTC", Available: "1", Total: "1"})
	require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
		return storetest.SeedAccount(tx, "space-1", "account-a", storetest.AccountState{
			Ready: true, Snapshot: account.Snapshot, LeverageSettings: account.LeverageSettings,
			SnapshotSourceTime: account.SnapshotSourceTime, LastSyncAt: account.LastSyncAt,
		})
	}))
	setExposureLimit(t, f, "1.5")
	service := f.service()
	service.Equity = exposureEquityStub("100")

	_, err := service.PlaceOrder(context.Background(), submissionCommand(f))
	require.ErrorIs(t, err, ErrExposureLimit)

	sell := submissionCommand(f)
	sell.ActionID, sell.ClientOrderID, sell.Side = "sell-1", "sell-client", exchange.SideSell
	_, err = service.PlaceOrder(context.Background(), sell)
	require.NoError(t, err)
}

// 上限读不出来时：减仓单照常提交，开仓单报错暂缓、不建子单。
func TestManualOrderWithUnreadableLimits(t *testing.T) {
	for _, item := range []struct {
		name   string
		side   exchange.Side
		blocks bool
	}{
		{name: "减仓照常提交", side: exchange.SideSell},
		{name: "开仓暂缓", side: exchange.SideBuy, blocks: true},
	} {
		t.Run(item.name, func(t *testing.T) {
			f := newOperatorFixture(t, exchange.MarketTypeSwap)
			setControlMode(t, f, "MANUAL")
			f.position(t, "account-a", "BTCUSDT", "1")
			require.NoError(t, f.store.Transaction(context.Background(), func(tx *store.Tx) error {
				return tx.PutRiskSettings(store.RiskSettingsRecord{
					SpaceID: "space-1", LogicalAccountID: "logical-1", RulesJSON: "{}", LimitsJSON: `{"unknown":"1"}`,
				})
			}))
			command := submissionCommand(f)
			command.Side = item.side

			result, err := f.service().PlaceOrder(context.Background(), command)

			if item.blocks {
				require.ErrorIs(t, err, store.ErrRiskLimitsUnreadable)
				require.Equal(t, store.ActionStatusRunning, result.Action.Status, "暂缓提交，稍后重试")
				require.Empty(t, f.orders.specs)
				return
			}
			require.NoError(t, err)
			require.Len(t, f.orders.specs, 1)
		})
	}
}
