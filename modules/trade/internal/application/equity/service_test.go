package equity

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store/storetest"
)

type equityTestAdapter struct {
	execution.ExecutionAdapter
	instruments []exchange.Instrument
	price       exchange.ReferencePrice
	symbol      string
}

func (a *equityTestAdapter) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	return a.instruments, nil
}

func (a *equityTestAdapter) GetReferencePrice(_ context.Context, symbol exchange.SymbolKey) (exchange.ReferencePrice, error) {
	a.symbol = symbol.Symbol
	return a.price, nil
}

type equityTestAdapters struct{ adapter execution.ExecutionAdapter }

func (a equityTestAdapters) Adapter(string) (execution.ExecutionAdapter, error) {
	return a.adapter, nil
}

func TestSampleAccountValuesLiveSpotBalancesWhenSnapshotHasNoEquity(t *testing.T) {
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tradeStore.Close()

	const sourceMillis = int64(1_700_000_000_000)
	if err := tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", Name: "live",
			Exchange: string(exchange.ExchangeBinance), Markets: []string{string(exchange.MarketTypeSpot)},
			ExecutionMode: string(exchange.ExecutionModeLive), Environment: string(exchange.AccountEnvironmentTestnet), CredentialSecretID: "secret-1", SettlementAsset: "USDT",
			Status: string(exchange.AccountStatusEnabled), Ready: true, Snapshot: store.TradingAccountSnapshot{
				Balances: []store.AssetBalance{
					{Wallet: "SPOT", Asset: "USDT", Available: "500", Total: "500"},
					{Wallet: "SPOT", Asset: "BTC", Available: "0.01", Total: "0.01"},
				}, ExchangeUpdatedAt: sourceMillis,
			},
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical",
			Environment:     string(exchange.AccountEnvironmentTestnet),
			SettlementAsset: "USDT", PauseReason: "test",
		}); err != nil {
			return err
		}
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: string(exchange.ExchangeBinance), Environment: string(exchange.AccountEnvironmentTestnet),
			MarketType: string(exchange.MarketTypeSpot), ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT",
			BaseAsset: "BTC", QuoteAsset: "USDT", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001",
			PriceTick: "0.1", Status: "TRADING",
		}); err != nil {
			return err
		}
		if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-1", Enabled: true,
		}); err != nil {
			return err
		}
		return storetest.CreateFilledOrder(tx, store.OrderRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", OrderID: "bought", ClientOrderID: "bought",
			Exchange: string(exchange.ExchangeBinance), MarketType: string(exchange.MarketTypeSpot),
			ExchangeSymbol: "BTCUSDT", InstrumentID: "BTC-USDT-SPOT", OrderType: "MARKET", Side: "BUY",
			Quantity: "0.01", FilledQuantity: "0.01", ReferencePrice: "50000", State: "FILLED",
			OwnerType: "OPERATOR", OwnerID: "action-1", LogicalAccountID: "logical-1", Version: 1,
		})
	}); err != nil {
		t.Fatal(err)
	}
	adapter := &equityTestAdapter{
		instruments: []exchange.Instrument{{MarketType: exchange.MarketTypeSpot, ExchangeSymbol: "BTCUSDT", BaseAsset: "BTC", QuoteAsset: "USDT"}},
		price:       exchange.ReferencePrice{Price: shared.MustDecimal("50000"), UpdatedAt: time.UnixMilli(sourceMillis + 1)},
	}
	service := &Service{Store: tradeStore, Adapters: equityTestAdapters{adapter: adapter}, Now: func() time.Time { return time.UnixMilli(sourceMillis + 2) }}
	if err := service.SampleAccount(context.Background(), "account-1"); err != nil {
		t.Fatal(err)
	}
	if adapter.symbol != "BTCUSDT" {
		t.Fatalf("quote symbol = %q, want instrument ExchangeSymbol", adapter.symbol)
	}
	logicalPoints, err := allLogicalEquityPoints(tradeStore)
	if err != nil {
		t.Fatal(err)
	}
	if len(logicalPoints) != 1 || logicalPoints[0].Equity != "1000" || logicalPoints[0].AvailableFunds != "500" {
		t.Fatalf("logical equity points = %+v", logicalPoints)
	}
}

// 交易所给的余额时间是“最后变更时间”：余额长期不变时它很旧，但完整同步持续成功（LastSyncAt 持续推进）就说明余额仍然准确，
// 权益不能因此被判为过期；权益有效期也要覆盖采样周期，让两次采样之间的策略目标仍能转换。
func TestEquityFreshnessFollowsConfirmedSyncNotBalanceChangeTime(t *testing.T) {
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tradeStore.Close()

	const syncedAt = int64(1_700_000_000_000)
	changedAt := syncedAt - int64(10*time.Minute/time.Millisecond) // 余额 10 分钟前最后一次变更
	if err := tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", Name: "live",
			Exchange: string(exchange.ExchangeBinance), Markets: []string{string(exchange.MarketTypeSpot)},
			ExecutionMode: string(exchange.ExecutionModeLive), Environment: string(exchange.AccountEnvironmentTestnet), CredentialSecretID: "secret-1", SettlementAsset: "USDT",
			Status: string(exchange.AccountStatusEnabled), Ready: true, LastSyncAt: syncedAt,
			Snapshot: store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: "SPOT", Asset: "USDT", Available: "500", Total: "500"}},
				ExchangeUpdatedAt: changedAt,
			},
		}); err != nil {
			return err
		}
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", Name: "logical",
			Environment:     string(exchange.AccountEnvironmentTestnet),
			SettlementAsset: "USDT", PauseReason: "test",
		}); err != nil {
			return err
		}
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-1", Enabled: true,
		})
	}); err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(syncedAt + 40_000) // 上一次采样之后 40 秒，已超过旧的 30 秒有效期
	service := &Service{Store: tradeStore, Now: func() time.Time { return now }}
	if err := service.SampleAccount(context.Background(), "account-1"); err != nil {
		t.Fatal(err)
	}
	equity, sourceTime, err := service.ResolveLogicalAccountEquity(context.Background(), "space-1", "logical-1")
	if err != nil {
		t.Fatalf("equity must stay usable while full syncs keep confirming the balance: %v", err)
	}
	if equity.String() != "500" || sourceTime != syncedAt {
		t.Fatalf("equity = %s source = %d", equity.String(), sourceTime)
	}
}

// 展示口径（持仓集中度分母、资产日报、组合列表与详情的总权益）区分三种结果：
// 启用成员的权益合计（停用成员不计）、合计为 0（"0"）、以及还有成员没同步出有效权益（ErrLogicalEquityIncomplete）。
// 存在保证金币固定值时，组合层只加一次。
func TestLogicalAccountEquityDisplayConvention(t *testing.T) {
	ctx := context.Background()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tradeStore.Close()

	// 快照里的结算资产余额与权益一致：没有接交易所适配器时按余额重算的权益与快照权益相同，
	// 用例盯的是求和与“未同步”的判断，不是取价。
	account := func(id, equity string) store.TradingAccountRecord {
		snapshot := store.TradingAccountSnapshot{}
		if equity != "" {
			snapshot = store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: "SPOT", Asset: "USDT", Available: equity, Total: equity}},
				Equity:            equity,
				ExchangeUpdatedAt: 1_700_000_000_000,
			}
		}
		return store.TradingAccountRecord{
			SpaceID: "s1", TradingAccountID: id, Name: id,
			Exchange: string(exchange.ExchangeBinance), Markets: []string{string(exchange.MarketTypeSpot)},
			ExecutionMode: string(exchange.ExecutionModePaper), Environment: string(exchange.AccountEnvironmentPaper),
			SettlementAsset: "USDT", Status: string(exchange.AccountStatusEnabled), Ready: true, Snapshot: snapshot,
		}
	}
	if err := tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		for _, acc := range []store.TradingAccountRecord{
			account("acc-a", "120.5"),
			account("acc-b", "79.5"),
			account("acc-disabled", "999"),
			account("acc-zero", "0"),
			account("acc-unsynced", ""),
			account("acc-partial-synced", "300"),
			account("acc-partial-unsynced", ""),
		} {
			if err := tx.CreateTradingAccount(acc); err != nil {
				return err
			}
		}
		for _, id := range []string{"log-sum", "log-zero", "log-unsynced", "log-partial"} {
			if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
				SpaceID: "s1", LogicalAccountID: id, Name: id,
				Environment: string(exchange.AccountEnvironmentPaper), SettlementAsset: "USDT", PauseReason: "test",
			}); err != nil {
				return err
			}
		}
		for _, member := range []store.LogicalAccountMemberRecord{
			{SpaceID: "s1", LogicalAccountID: "log-sum", TradingAccountID: "acc-a", Enabled: true, Priority: 1},
			{SpaceID: "s1", LogicalAccountID: "log-sum", TradingAccountID: "acc-b", Enabled: true, Priority: 2},
			{SpaceID: "s1", LogicalAccountID: "log-sum", TradingAccountID: "acc-disabled", Enabled: false, Priority: 3},
			{SpaceID: "s1", LogicalAccountID: "log-zero", TradingAccountID: "acc-zero", Enabled: true, Priority: 1},
			{SpaceID: "s1", LogicalAccountID: "log-unsynced", TradingAccountID: "acc-unsynced", Enabled: true, Priority: 1},
			{SpaceID: "s1", LogicalAccountID: "log-partial", TradingAccountID: "acc-partial-synced", Enabled: true, Priority: 1},
			{SpaceID: "s1", LogicalAccountID: "log-partial", TradingAccountID: "acc-partial-unsynced", Enabled: true, Priority: 2},
		} {
			if err := tx.PutLogicalAccountMember(member); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	service := &Service{Store: tradeStore, Now: func() time.Time { return time.UnixMilli(1_700_000_000_000) }}
	equityOf := func(logicalID string) (string, error) {
		valuation, err := service.LogicalAccountEquity(ctx, "s1", logicalID)
		if err != nil {
			return "", err
		}
		return valuation.Equity.String(), nil
	}

	if got, err := equityOf("log-sum"); err != nil || got != "200" {
		t.Fatalf("启用成员求和（停用成员不计）= %q, err = %v", got, err)
	}
	if got, err := equityOf("log-zero"); err != nil || got != "0" {
		t.Fatalf("合计为 0 要给出 0 而不是报错：= %q, err = %v", got, err)
	}
	if _, err := equityOf("log-unsynced"); !errors.Is(err, ErrLogicalEquityIncomplete) {
		t.Fatalf("成员从未同步出有效权益时要报不完整，实际 err = %v", err)
	}
	if _, err := equityOf("log-partial"); !errors.Is(err, ErrLogicalEquityIncomplete) {
		t.Fatalf("任一启用成员未同步时要报不完整，避免给出误导性的部分和，实际 err = %v", err)
	}

	// 保证金币固定值是组合层的数，只加一次。
	if err := tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		return tx.SetLogicalAccountFundSettings("s1", "log-sum", `{"margin_coins":{"BTC":"500","ETH":"300"}}`)
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := equityOf("log-sum"); err != nil || got != "1000" {
		t.Fatalf("组合层保证金币固定值要加一次：= %q, err = %v", got, err)
	}
}
