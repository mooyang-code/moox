package test

import (
	"context"
	"errors"
	"testing"
	"time"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	paperexec "github.com/mooyang-code/moox/modules/trade/internal/execution/paper"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func TestClosePaperSimulationCancelsReservationsAndSurvivesRestartE2E(t *testing.T) {
	ctx := context.Background()
	f := newRestingPaperFixture(t, exchange.MarketTypeSpot)
	require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{
			OrderSettingsJSON: legacyOrderSettings,
			SpaceID:           testSpace, LogicalAccountID: "logical-close", Name: "close",
			Environment: "PAPER", SettlementAsset: "USDT",
			PauseReason: "test setup",
		}); err != nil {
			return err
		}
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: testSpace, LogicalAccountID: "logical-close",
			TradingAccountID: testAccount, Enabled: true, Priority: 1,
		})
	}))

	spec := marketSpec("close-open-order", exchange.SideBuy, "0.01")
	spec.Type = exchange.OrderTypeLimit
	spec.FillPolicy = exchange.FillPolicyGTC
	limit := shared.MustDecimal("49000")
	spec.LimitPrice = &limit
	placed := mustPlace(t, f, spec)
	open, err := f.orders.Submit(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, open.State)
	snapshot, err := f.adapter.GetAccountSnapshot(ctx)
	require.NoError(t, err)
	require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountSnapshot(testSpace, testAccount, paperSnapshotRecordForTest(snapshot))
	}))
	beforeClose, err := f.store.GetTradingAccountByID(ctx, testAccount)
	require.NoError(t, err)
	require.NotEqual(t, "0", beforeClose.Snapshot.Balances[0].Locked)
	f.fake.mu.Lock()
	f.fake.quoteErr = errors.New("closing must not require public quotes")
	f.fake.mu.Unlock()

	accountSvc := &accountapp.Service{Store: f.store}
	// 仍在组合中的模拟盘账户不能直接关闭，必须先移出组合。
	_, err = accountSvc.ClosePaperAccount(ctx, testSpace, testAccount)
	require.ErrorIs(t, err, accountapp.ErrAccountInLogicalAccount)
	require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.DeleteLogicalAccountMember(testSpace, "logical-close", testAccount)
	}))

	_, err = accountSvc.ClosePaperAccount(ctx, testSpace, testAccount)
	require.NoError(t, err)
	closed, err := f.store.GetOrder(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, "CANCELED", closed.State)
	require.Equal(t, "0", closed.RemainingReservedQuantity)
	account, err := f.store.GetTradingAccountByID(ctx, testAccount)
	require.NoError(t, err)
	require.Equal(t, "DISABLED", account.Status)
	require.False(t, account.Ready)
	require.Equal(t, beforeClose.Snapshot.ExchangeUpdatedAt, account.Snapshot.ExchangeUpdatedAt)
	require.Equal(t, beforeClose.LastSyncAt, account.LastSyncAt)
	require.Equal(t, beforeClose.SnapshotSourceTime, account.SnapshotSourceTime)
	require.Equal(t, "100000", account.Snapshot.AvailableFunds)
	require.Equal(t, []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Total: "100000", Available: "100000", Locked: "0", Borrowed: "0"}}, account.Snapshot.Balances)
	logical, err := f.store.GetLogicalAccount(ctx, testSpace, "logical-close")
	require.NoError(t, err)
	require.Equal(t, "PAUSED", logical.AutomationState())

	f.close(t)
	restarted, err := store.Open(f.path)
	require.NoError(t, err)
	defer restarted.Close()
	candidates, err := restarted.ListPaperMatchCandidatePage(ctx, false, "", "", 10)
	require.NoError(t, err)
	require.Empty(t, candidates)
	reloaded, err := restarted.GetTradingAccountByID(ctx, testAccount)
	require.NoError(t, err)
	require.Equal(t, "DISABLED", reloaded.Status)
	require.Equal(t, account.Snapshot, reloaded.Snapshot)
}

func TestPaperCancelThroughOrderServiceReleasesReservationE2E(t *testing.T) {
	ctx := context.Background()
	f := newProductionPaperFixture(t, exchange.MarketTypeSpot)
	placed := mustPlace(t, f, marketSpec("paper-cancel", exchange.SideBuy, "0.01"))
	open, err := f.orders.Submit(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Open, open.State)

	canceled, err := f.orders.Cancel(ctx, testSpace, string(open.ID))
	require.NoError(t, err)
	require.Equal(t, orderdomain.Canceled, canceled.State)
	record, err := f.store.GetOrder(ctx, testSpace, string(open.ID))
	require.NoError(t, err)
	require.Equal(t, "CANCELED", record.State)
	require.Equal(t, "0", record.RemainingReservedQuantity)
}

func TestClosePaperSimulationPreservesFilledBalancesWithoutQuotesE2E(t *testing.T) {
	for _, market := range []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap} {
		t.Run(string(market), func(t *testing.T) {
			ctx := context.Background()
			f := newProductionPaperFixture(t, market)
			spec := marketSpec("close-filled", exchange.SideBuy, "0.01")
			if market == exchange.MarketTypeSwap {
				spec = swapSpec("close-filled", exchange.SideBuy, "1", false)
			}
			placed := mustPlace(t, f, spec)
			_, err := f.orders.Submit(ctx, testSpace, string(placed.ID))
			require.NoError(t, err)
			productionPaperMatch(t, f)
			before, err := f.store.GetTradingAccountByID(ctx, testAccount)
			require.NoError(t, err)
			projection, err := f.store.GetPaperBalanceSnapshot(ctx, testSpace, testAccount)
			require.NoError(t, err)
			f.fake.mu.Lock()
			f.fake.quoteErr = errors.New("public quotes unavailable")
			f.fake.mu.Unlock()
			service := &accountapp.Service{Store: f.store}
			_, err = service.ClosePaperAccount(ctx, testSpace, testAccount)
			require.NoError(t, err)
			_, err = service.ClosePaperAccount(ctx, testSpace, testAccount)
			require.NoError(t, err)
			after, err := f.store.GetTradingAccountByID(ctx, testAccount)
			require.NoError(t, err)
			require.Equal(t, before.Snapshot, after.Snapshot)
			require.Equal(t, "DISABLED", after.Status)
			f.close(t)
			restarted, err := store.Open(f.path)
			require.NoError(t, err)
			defer restarted.Close()
			rebuilt, err := restarted.GetPaperBalanceSnapshot(ctx, testSpace, testAccount)
			require.NoError(t, err)
			require.Equal(t, projection, rebuilt)
			fillOrder, err := restarted.GetOrder(ctx, testSpace, string(placed.ID))
			require.NoError(t, err)
			require.Equal(t, "FILLED", fillOrder.State)
		})
	}
}

func TestClosePaperSimulationUsesCommittedPositionAfterRefreshFailureE2E(t *testing.T) {
	t.Run("open", func(t *testing.T) { testCloseAfterPositionRefreshFailure(t, false) })
	t.Run("reduce", func(t *testing.T) { testCloseAfterPositionRefreshFailure(t, true) })
}

func TestClosePaperSimulationUsesPositionMarkTimestampE2E(t *testing.T) {
	t.Run("known", func(t *testing.T) { testClosePositionMarkTimestamp(t, false) })
	t.Run("unknown", func(t *testing.T) { testClosePositionMarkTimestamp(t, true) })
}

func testClosePositionMarkTimestamp(t *testing.T, unknown bool) {
	t.Helper()
	ctx := context.Background()
	f := newProductionPaperFixture(t, exchange.MarketTypeSwap)
	placed := mustPlace(t, f, swapSpec("close-position-timestamp", exchange.SideBuy, "1", false))
	_, err := f.orders.Submit(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	productionPaperMatch(t, f)
	positions, err := f.store.ListPositions(ctx, testSpace, testAccount, exchange.SymbolKey{})
	require.NoError(t, err)
	require.Len(t, positions, 1)
	if unknown {
		// Preserve the facts but emulate a legacy position lacking source time.
		positions[0].ExchangeUpdatedAt = 0
		require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
			if err := tx.ReplacePositionsForAccount(testSpace, testAccount, nil, testNow.Add(time.Hour).UnixMilli(), 0); err != nil {
				return err
			}
			return tx.UpsertPosition(positions[0])
		}))
	}
	t2 := testNow.Add(time.Hour)
	adapter := f.adapter.(recordingAdapter).ExecutionAdapter.(*paperexec.Adapter)
	adapter.Now = func() time.Time { return t2 }
	f.fake.reference = exchange.ReferencePrice{Price: shared.MustDecimal("60000"), UpdatedAt: t2}
	fresh, err := adapter.GetAccountSnapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, "6000", fresh.UsedMargin.String())
	require.NoError(t, f.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountSnapshot(testSpace, testAccount, paperSnapshotRecordForTest(fresh))
	}))
	before, err := f.store.GetTradingAccountByID(ctx, testAccount)
	require.NoError(t, err)
	require.Equal(t, t2.UnixMilli(), before.Snapshot.ExchangeUpdatedAt)
	f.fake.quoteErr = errors.New("quotes unavailable at close")
	_, err = (&accountapp.Service{Store: f.store}).ClosePaperAccount(ctx, testSpace, testAccount)
	require.NoError(t, err)
	closed, err := f.store.GetTradingAccountByID(ctx, testAccount)
	require.NoError(t, err)
	require.Equal(t, "5000", closed.Snapshot.UsedMargin)
	require.Equal(t, "0", closed.Snapshot.UnrealizedPnL)
	require.Equal(t, positions[0].ExchangeUpdatedAt, closed.Snapshot.ExchangeUpdatedAt)
	require.Equal(t, before.LastSyncAt, closed.LastSyncAt)
	require.Equal(t, before.SnapshotSourceTime, closed.SnapshotSourceTime)
}

func testCloseAfterPositionRefreshFailure(t *testing.T, reduce bool) {
	t.Helper()
	ctx := context.Background()
	f := newProductionPaperFixture(t, exchange.MarketTypeSwap)
	side := exchange.SideBuy
	quantity := "1"
	wantMargin, wantAvailable := "5000", "95000"
	if reduce {
		initial := mustPlace(t, f, swapSpec("initial-position", exchange.SideBuy, "1", false))
		_, err := f.orders.Submit(ctx, testSpace, string(initial.ID))
		require.NoError(t, err)
		productionPaperMatch(t, f)
		side = exchange.SideSell
		quantity = "0.5"
		wantMargin, wantAvailable = "2500", "97500"
	}
	placed := mustPlace(t, f, swapSpec("close-after-refresh-failure", side, quantity, reduce))
	_, err := f.orders.Submit(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	candidate, err := f.store.GetOrder(ctx, testSpace, string(placed.ID))
	require.NoError(t, err)
	before, err := f.store.GetTradingAccountByID(ctx, testAccount)
	require.NoError(t, err)
	f.fake.mu.Lock()
	f.fake.quoteErr = errors.New("public quotes unavailable after fill commit")
	f.fake.mu.Unlock()
	decision := paperexec.Decision{Fill: exchange.Fill{Market: exchange.MarketTypeSwap,
		ExchangeTradeID: "committed-before-refresh-failure", ExchangeOrderID: candidate.ExchangeOrderID,
		ClientOrderID: candidate.ClientOrderID, ExchangeSymbol: candidate.ExchangeSymbol,
		Side: side, PositionSide: exchange.PositionSideNet,
		Quantity: shared.MustDecimal(quantity), Price: shared.MustDecimal("50000"),
		TradedAt: testNow.Add(time.Second),
	}}
	matcher := &paperexec.Matcher{
		Store: f.store, Reducer: f.reducer,
		DecideContext: func(context.Context, store.OrderRecord) (paperexec.Decision, error) { return decision, nil },
		Refresh: func(ctx context.Context, _ string) error {
			_, err := f.adapter.GetAccountSnapshot(ctx)
			return err
		},
	}
	// 成交先落库，再由扫描收尾刷新快照；刷新失败只记在账户状态上，不影响已提交的成交。
	require.NoError(t, matcher.Scan(ctx))
	state := matcher.AccountState(testAccount)
	require.Equal(t, "PAPER_REFRESH_FAILED", state.ErrorCode)
	require.Contains(t, state.LastError, "public quotes unavailable")
	positions, err := f.store.ListPositions(ctx, testSpace, testAccount, exchange.SymbolKey{})
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.Equal(t, wantMargin, positions[0].UsedMargin)
	_, err = (&accountapp.Service{Store: f.store}).ClosePaperAccount(ctx, testSpace, testAccount)
	require.NoError(t, err)
	closed, err := f.store.GetTradingAccountByID(ctx, testAccount)
	require.NoError(t, err)
	require.Equal(t, wantMargin, closed.Snapshot.UsedMargin)
	require.Equal(t, "0", closed.Snapshot.UnrealizedPnL)
	require.Equal(t, wantAvailable, closed.Snapshot.AvailableFunds)
	require.Equal(t, before.Snapshot.ExchangeUpdatedAt, closed.Snapshot.ExchangeUpdatedAt)
	require.Equal(t, "DISABLED", closed.Status)
}

// 持仓取不到报价时：合约持仓要按标记价算保证金和浮盈亏，快照照旧报错（单一资金池的可用资金不能少扣）；
// 现货持仓不在快照里估值（权益由统一公式算），快照照常生成。
func TestPaperSnapshotOnValuationQuoteErrorsE2E(t *testing.T) {
	for _, market := range []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap} {
		t.Run(string(market), func(t *testing.T) {
			f := newPaperFixture(t, market)
			spec := marketSpec("valuation-error", exchange.SideBuy, "0.01")
			if market == exchange.MarketTypeSwap {
				spec = swapSpec("valuation-error", exchange.SideBuy, "1", false)
			}
			order := mustPlace(t, f, spec)
			_, err := f.orders.Submit(context.Background(), testSpace, string(order.ID))
			require.NoError(t, err)
			f.fake.mu.Lock()
			f.fake.quoteErr = errors.New("public quote unavailable")
			f.fake.mu.Unlock()
			snapshot, err := f.adapter.GetAccountSnapshot(context.Background())
			if market == exchange.MarketTypeSwap {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.False(t, snapshot.Present.Equity)
			held := shared.Zero()
			for _, balance := range snapshot.Balances {
				if balance.Asset == "BTC" {
					held = balance.Total
				}
			}
			require.Equal(t, "0.01", held.String())
		})
	}
}
