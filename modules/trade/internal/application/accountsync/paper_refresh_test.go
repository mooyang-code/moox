package accountsync

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
	"github.com/stretchr/testify/require"
)

// paperRefreshAdapter 是模拟盘适配器的替身：快照只给余额和可用资金，不给权益；参考价可以设成取不到。
type paperRefreshAdapter struct {
	execution.ExecutionAdapter
	at       time.Time
	priceErr error
}

func (a *paperRefreshAdapter) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	return exchange.AccountSnapshot{
		Balances: []exchange.AssetBalance{
			{Wallet: exchange.WalletUnified, Asset: "USDT", Available: shared.MustDecimal("500"), Total: shared.MustDecimal("500")},
			{Wallet: exchange.WalletUnified, Asset: "BTC", Available: shared.MustDecimal("0.01"), Total: shared.MustDecimal("0.01")},
		},
		AvailableFunds: shared.MustDecimal("500"), ExchangeUpdatedAt: a.at,
		Present: exchange.AccountSnapshotPresence{Balances: true, AvailableFunds: true, UsedMargin: true, UnrealizedPnL: true},
	}, nil
}

func (a *paperRefreshAdapter) GetReferencePrice(context.Context, exchange.SymbolKey) (exchange.ReferencePrice, error) {
	if a.priceErr != nil {
		return exchange.ReferencePrice{}, a.priceErr
	}
	return exchange.ReferencePrice{Price: shared.MustDecimal("50000"), UpdatedAt: a.at}, nil
}

// 撮合后的快照刷新：余额取适配器的，权益按统一公式算（受管 BTC 按现货报价计入），同步水位推进到快照时间；
// 估值失败时沿用上一次落库的权益，刷新本身不失败。
func TestRefreshPaperSnapshotUsesUnifiedEquity(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	for _, tc := range []struct {
		name     string
		priceErr error
		want     string
	}{
		{name: "估值成功", want: "1000"}, // 500 + 0.01×50000
		{name: "估值失败沿用上一次", priceErr: &exchange.Error{Kind: exchange.ErrorRateLimited, HTTPStatus: 429}, want: "1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tradeStore := openSyncStore(t)
			require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
				if err := tx.CreateTradingAccount(store.TradingAccountRecord{
					CreatedAt: time.UnixMilli(1), SpaceID: "space-1", TradingAccountID: "paper-1", Name: "模拟盘",
					Exchange: "binance", Markets: []string{"spot"}, ExecutionMode: "PAPER", Environment: "PAPER",
					SettlementAsset: "USDT", Status: "ENABLED", Ready: true,
					Snapshot: store.TradingAccountSnapshot{Equity: "1234", ExchangeUpdatedAt: 1},
					PaperConfig: &store.PaperAccountConfigRecord{SpaceID: "space-1", TradingAccountID: "paper-1",
						InitialBalance: "1000", MakerFeeRate: "0", TakerFeeRate: "0", SlippageBPS: "0"},
				}); err != nil {
					return err
				}
				if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
					SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical", Environment: "PAPER",
					SettlementAsset: "USDT", PauseReason: "test",
				}); err != nil {
					return err
				}
				if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
					SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "paper-1", Enabled: true,
				}); err != nil {
					return err
				}
				if err := tx.UpsertInstrument(store.InstrumentRecord{
					Exchange: "binance", Environment: "PRODUCTION", MarketType: "spot", ExchangeSymbol: "BTCUSDT",
					InstrumentID: "BTC-USDT-SPOT", BaseAsset: "BTC", QuoteAsset: "USDT", ExchangeQuantityStep: "0.001",
					MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
				}); err != nil {
					return err
				}
				// 人工订单的成交让 BTC 成为受管资产，统一公式才会给它估值。
				return storetest.CreateFilledOrder(tx, store.OrderRecord{
					SpaceID: "space-1", TradingAccountID: "paper-1", OrderID: "bought", ClientOrderID: "bought",
					Exchange: "binance", MarketType: "spot", ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
					OrderType: "MARKET", Side: "BUY", Quantity: "0.01", FilledQuantity: "0.01", ReferencePrice: "50000",
					State: "FILLED", OwnerType: "OPERATOR", OwnerID: "action-1", LogicalAccountID: "logical-1", Version: 1,
				})
			}))
			adapter := &paperRefreshAdapter{at: now, priceErr: tc.priceErr}
			service := &Service{
				Store: tradeStore, Adapters: syncAdapterSource{adapter: adapter},
				Equity: &equity.Service{Store: tradeStore, Now: func() time.Time { return now }},
			}

			require.NoError(t, service.RefreshPaperSnapshot(ctx, "paper-1"))

			account, err := tradeStore.GetTradingAccountByID(ctx, "paper-1")
			require.NoError(t, err)
			require.Equal(t, tc.want, account.Snapshot.Equity)
			require.Equal(t, "500", account.Snapshot.AvailableFunds)
			require.Len(t, account.Snapshot.Balances, 2)
			require.Equal(t, now.UnixMilli(), account.Snapshot.ExchangeUpdatedAt)
			require.Equal(t, now.UnixMilli(), account.LastSyncAt)
			require.Equal(t, now.UnixMilli(), account.SnapshotSourceTime)
		})
	}
}
