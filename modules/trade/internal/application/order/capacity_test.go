package order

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

func TestCapacityLiveUsesReservationFormulaAndBaseSteps(t *testing.T) {
	for _, tc := range []struct {
		name        string
		market      exchange.MarketType
		side        exchange.Side
		funds, want string
	}{
		{"spot buy fee", exchange.MarketTypeSpot, exchange.SideBuy, "101", "1"},
		{"spot sell base", exchange.MarketTypeSpot, exchange.SideSell, "1", "1"},
		{"swap buy leverage", exchange.MarketTypeSwap, exchange.SideBuy, "21", "1"},
		{"swap sell leverage", exchange.MarketTypeSwap, exchange.SideSell, "21", "1"},
		{"floor base step", exchange.MarketTypeSwap, exchange.SideBuy, "22", "1"},
		{"below minimum", exchange.MarketTypeSpot, exchange.SideBuy, "1", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newTestServiceForMarket(t, tc.market)
			account := executableAccount(tc.market)
			account.Snapshot.AvailableFunds = tc.funds
			for i := range account.Snapshot.Balances {
				account.Snapshot.Balances[i].Available = tc.funds
			}
			s.Validator.Accounts = accountEligibilityStub{account: account}
			spec := testSpec(s.now())
			spec.Quantity = shared.MustDecimal("2")
			spec.Side = tc.side
			if tc.market == exchange.MarketTypeSwap {
				spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
			}
			got, err := s.Capacity(context.Background(), "space-1", spec)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.String())
		})
	}
}

type capacityPaperAdapter struct {
	*adapterStub
	now time.Time
}

func (a capacityPaperAdapter) GetQuote(context.Context, exchange.SymbolKey) (execution.MarketQuote, error) {
	return execution.MarketQuote{Bid: shared.MustDecimal("100"), Ask: shared.MustDecimal("100"), Last: shared.MustDecimal("90"), SourceTime: a.now}, nil
}
func (a capacityPaperAdapter) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	result := exchange.AccountSnapshot{UsedMargin: shared.MustDecimal("10"), UnrealizedPnL: shared.Zero(), ExchangeUpdatedAt: a.now}
	result.Present.UsedMargin, result.Present.UnrealizedPnL = true, true
	return result, nil
}

func TestCapacityPaperUsesLedgerFeesSlippageAndReservations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		market exchange.MarketType
		side   exchange.Side
		total  string
	}{
		{"spot buy", exchange.MarketTypeSpot, exchange.SideBuy, "103.02"},
		{"spot sell", exchange.MarketTypeSpot, exchange.SideSell, "1"},
		{"swap buy", exchange.MarketTypeSwap, exchange.SideBuy, "32.22"},
		{"swap sell", exchange.MarketTypeSwap, exchange.SideSell, "31.78"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, adapter := newTestServiceForMarket(t, tc.market)
			account := executableAccount(tc.market)
			account.ExecutionMode = string(exchange.ExecutionModePaper)
			account.PaperConfig = &store.PaperAccountConfigRecord{InitialBalance: "99999", MakerFeeRate: "0.02", TakerFeeRate: "0.01", SlippageBPS: "100"}
			account.Snapshot = store.TradingAccountSnapshot{}
			s.Validator.Accounts = accountEligibilityStub{account: account}
			s.Adapters = errorBoundarySource{adapter: capacityPaperAdapter{adapterStub: adapter, now: s.now()}}
			asset := "USDT"
			if tc.market == exchange.MarketTypeSpot && tc.side == exchange.SideSell {
				asset = "BTC"
			}
			require.NoError(t, db.DBForTest().Exec("UPDATE t_trading_accounts SET c_execution_mode='PAPER',c_live_environment='',c_credential_secret_id='' WHERE c_space_id=? AND c_trading_account_id=?", "space-1", "account-1").Error)
			require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error {
				return tx.CreatePaperAccountConfig(store.PaperAccountConfigRecord{SpaceID: "space-1", TradingAccountID: "account-1", InitialBalance: "99999", MakerFeeRate: "0.02", TakerFeeRate: "0.01", SlippageBPS: "100"})
			}))
			require.NoError(t, db.DBForTest().Exec("INSERT INTO t_paper_asset_balances (c_space_id,c_trading_account_id,c_asset,c_total) VALUES (?,?,?,?) ON CONFLICT (c_space_id,c_trading_account_id,c_asset) DO UPDATE SET c_total=excluded.c_total", "space-1", "account-1", asset, tc.total).Error)
			spec := testSpec(s.now())
			spec.Quantity = shared.MustDecimal("2")
			spec.Side = tc.side
			if tc.market == exchange.MarketTypeSwap {
				spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
			}
			got, err := s.Capacity(context.Background(), "space-1", spec)
			require.NoError(t, err)
			require.Equal(t, "1", got.String())
			spec.Quantity = got
			_, err = s.Place(context.Background(), "space-1", spec)
			require.NoError(t, err)
			got, err = s.Capacity(context.Background(), "space-1", spec)
			require.NoError(t, err)
			require.True(t, got.IsZero())
		})
	}
}

func TestCapacityLiveWatermarkDoesNotDoubleDeductReflectedReservations(t *testing.T) {
	s, db, _ := newTestService(t)
	account := executableAccount(exchange.MarketTypeSpot)
	account.SnapshotSourceTime = 200 // 余额快照的版本时间是预留抵扣边界，不是本地同步完成时间
	account.LastSyncAt = 9_999       // 同步完成得再晚也不能让早于快照版本之后提交的挂单被排除
	account.Snapshot.Balances[0].Available = "202"
	s.Validator.Accounts = accountEligibilityStub{account: account}
	ctx := context.Background()
	spec := testSpec(s.now())
	validation, err := s.Validator.Validate(ctx, "space-1", spec)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		for _, item := range []struct {
			id, state string
			submitted int64
		}{{"old", "OPEN", 100}, {"new", "OPEN", 200}} {
			record := store.OrderRecord{SpaceID: "space-1", OrderID: item.id, TradingAccountID: "account-1", ClientOrderID: item.id, Exchange: "binance", MarketType: "spot", ExchangeSymbol: "BTC-USDT", OrderType: "MARKET", Side: "BUY", Quantity: "1", ReferencePrice: "100", OwnerType: "EXTERNAL", OwnerID: item.id, State: item.state, Version: 1, ReservedAsset: validation.ReservedAsset, ReservedQuantity: validation.ReservedQuantity.String(), RemainingReservedQuantity: validation.ReservedQuantity.String(), SubmittedAt: item.submitted}
			if err := tx.CreateOrder(record); err != nil {
				return err
			}
		}
		return nil
	}))
	spec.Quantity = shared.MustDecimal("2")
	got, err := s.Capacity(ctx, "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, "1", got.String())
}

func TestCapacityClipsChildNotionalAndNeverPersistsReservation(t *testing.T) {
	s, db, _ := newTestService(t)
	s.Validator.MaxChildNotional = shared.MustDecimal("150")
	spec := testSpec(s.now())
	spec.Quantity = shared.MustDecimal("2.09")
	for i := 0; i < 2; i++ {
		got, err := s.Capacity(context.Background(), "space-1", spec)
		require.NoError(t, err)
		require.Equal(t, "1.5", got.String())
	}
	var count int64
	require.NoError(t, db.DBForTest().Table("t_trade_orders").Count(&count).Error)
	require.Zero(t, count)
}

func TestCapacityLiveLimitUsesLimitPriceWithoutMarketFee(t *testing.T) {
	s, _, _ := newTestService(t)
	account := executableAccount(exchange.MarketTypeSpot)
	account.Snapshot.Balances[0].Available = "110"
	s.Validator.Accounts = accountEligibilityStub{account: account}
	spec := testSpec(s.now())
	spec.Type, spec.FillPolicy, spec.LimitPrice = exchange.OrderTypeLimit, exchange.FillPolicyGTC, decimalPointer("110")
	spec.Quantity = shared.MustDecimal("2")
	got, err := s.Capacity(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, "1", got.String())
}

func TestCapacityLiveIncludesUnsubmittedReservation(t *testing.T) {
	s, _, _ := newTestService(t)
	account := executableAccount(exchange.MarketTypeSpot)
	account.LastSyncAt = s.now().Add(time.Hour).UnixMilli()
	account.Snapshot.Balances[0].Available = "202"
	s.Validator.Accounts = accountEligibilityStub{account: account}
	spec := testSpec(s.now())
	_, err := s.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	spec.Quantity = shared.MustDecimal("2")
	got, err := s.Capacity(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, "1", got.String())
}

func TestCapacityFloorsExactRationalBelowStepBoundary(t *testing.T) {
	s, _, _ := newTestService(t)
	account := executableAccount(exchange.MarketTypeSpot)
	// The quotient is recurring and less than one by much less than 1e-36.
	account.Snapshot.Balances[0].Available = shared.MustDecimal("101").Sub(shared.MustDecimal("0.0000000000000000000000000000000000000001")).String()
	s.Validator.Accounts = accountEligibilityStub{account: account}
	spec := testSpec(s.now())
	spec.Quantity = shared.MustDecimal("2")
	quantity, err := s.Capacity(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, "0.9", quantity.String())
	spec.Quantity = quantity
	_, err = s.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
}

func TestCapacityAccountLockHonorsDeadline(t *testing.T) {
	s, db, _ := newTestService(t)
	unlock, err := db.LockTradingAccountContext(context.Background(), "account-1")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.Capacity(ctx, "space-1", testSpec(s.now())); done <- err }()
	select {
	case err := <-done:
		unlock()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		var accountErr *AccountExecutionError
		require.ErrorAs(t, err, &accountErr)
	case <-time.After(time.Second):
		unlock()
		<-done
		t.Fatal("capacity estimate waited for account lock beyond its deadline")
	}
}

func TestCapacityLimitChildCapUsesReferenceNotLimitNotional(t *testing.T) {
	for _, limit := range []string{"80", "120"} {
		t.Run(limit, func(t *testing.T) {
			s, _, _ := newTestService(t)
			s.Validator.MaxChildNotional = shared.MustDecimal("100")
			spec := testSpec(s.now())
			spec.Type, spec.FillPolicy, spec.LimitPrice = exchange.OrderTypeLimit, exchange.FillPolicyGTC, decimalPointer(limit)
			spec.Quantity = shared.MustDecimal("2")
			quantity, err := s.Capacity(context.Background(), "space-1", spec)
			require.NoError(t, err)
			require.Equal(t, "1", quantity.String())
			spec.Quantity = quantity
			_, err = s.Place(context.Background(), "space-1", spec)
			require.NoError(t, err)
		})
	}
}

// 预留抵扣边界是余额快照的版本时间：快照比上一轮新，但早于已有挂单的提交时间，这笔挂单的预留尚未反映在余额里，必须继续扣减。
func TestCapacityLiveKeepsDeductingOpenOrderNewerThanSnapshotVersion(t *testing.T) {
	s, db, _ := newTestService(t)
	account := executableAccount(exchange.MarketTypeSpot)
	account.SnapshotSourceTime = 1_500 // 快照版本 1_500，早于挂单提交时间 2_000
	account.LastSyncAt = 3_000         // 本地同步完成时间 3_000 晚于挂单
	account.Snapshot.Balances[0].Available = "202"
	s.Validator.Accounts = accountEligibilityStub{account: account}
	ctx := context.Background()
	spec := testSpec(s.now())
	validation, err := s.Validator.Validate(ctx, "space-1", spec)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateOrder(store.OrderRecord{SpaceID: "space-1", OrderID: "open", TradingAccountID: "account-1", ClientOrderID: "open", Exchange: "binance", MarketType: "spot", ExchangeSymbol: "BTC-USDT", OrderType: "MARKET", Side: "BUY", Quantity: "1", ReferencePrice: "100", OwnerType: "EXTERNAL", OwnerID: "open", State: "OPEN", Version: 1, ReservedAsset: validation.ReservedAsset, ReservedQuantity: validation.ReservedQuantity.String(), RemainingReservedQuantity: validation.ReservedQuantity.String(), SubmittedAt: 2_000})
	}))
	spec.Quantity = shared.MustDecimal("2")
	got, err := s.Capacity(ctx, "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, "1", got.String(), "挂单预留未被快照覆盖，余额 202 扣掉它之后只够再买 1")
}

// noSnapshotAdapter 一旦被要账户快照就报错，用来确认只减仓单不做保证金估值。
type noSnapshotAdapter struct{ capacityPaperAdapter }

func (noSnapshotAdapter) GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error) {
	return exchange.AccountSnapshot{}, errors.New("只减仓单不应读取账户快照")
}

// 模拟盘只减仓单与实盘一致不预留资金：现金已经亏成负数时仍能下单平仓，也不做保证金估值。
func TestPlacePaperReduceOnlyNeedsNoFunds(t *testing.T) {
	s, db, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	account := executableAccount(exchange.MarketTypeSwap)
	account.ExecutionMode = string(exchange.ExecutionModePaper)
	account.PaperConfig = &store.PaperAccountConfigRecord{InitialBalance: "1000", MakerFeeRate: "0.001", TakerFeeRate: "0.001", SlippageBPS: "0"}
	s.Validator.Accounts = accountEligibilityStub{account: account}
	s.Validator.Positions = positionSourceStub{position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")}}
	s.Adapters = errorBoundarySource{adapter: noSnapshotAdapter{capacityPaperAdapter{adapterStub: adapter, now: s.now()}}}
	require.NoError(t, db.DBForTest().Exec("UPDATE t_trading_accounts SET c_execution_mode='PAPER',c_live_environment='',c_credential_secret_id='' WHERE c_space_id=? AND c_trading_account_id=?", "space-1", "account-1").Error)
	require.NoError(t, db.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreatePaperAccountConfig(store.PaperAccountConfigRecord{SpaceID: "space-1", TradingAccountID: "account-1", InitialBalance: "1000", MakerFeeRate: "0.001", TakerFeeRate: "0.001", SlippageBPS: "0"}); err != nil {
			return err
		}
		return tx.UpsertPosition(store.PositionRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", MarketType: "swap", ExchangeSymbol: "BTC-USDT",
			InstrumentID: "BTC-USDT-SWAP", PositionSide: "NET", SignedQuantity: "2", EntryPrice: "100", MarkPrice: "100",
			Leverage: "5", MarginMode: "CROSS", ExchangeUpdatedAt: 1_000,
		})
	}))
	require.NoError(t, db.DBForTest().Exec("INSERT INTO t_paper_asset_balances (c_space_id,c_trading_account_id,c_asset,c_total) VALUES (?,?,?,?) ON CONFLICT (c_space_id,c_trading_account_id,c_asset) DO UPDATE SET c_total=excluded.c_total", "space-1", "account-1", "USDT", "-50").Error)
	spec := testSpec(s.now())
	spec.InstrumentID, spec.PositionSide = "BTC-USDT-SWAP", exchange.PositionSideNet
	spec.Side, spec.ReducePositionOnly = exchange.SideSell, true

	// 可下数量也不受资金限制、不读快照。
	capacity, err := s.Capacity(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.Equal(t, "1", capacity.String())
	placed, err := s.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	record, err := db.GetOrder(context.Background(), "space-1", string(placed.ID))
	require.NoError(t, err)
	require.True(t, record.ReduceOnly)
	require.Equal(t, "USDT", record.ReservedAsset)
	require.Equal(t, "0", record.ReservedQuantity)
	require.Equal(t, "0", record.RemainingReservedQuantity)
}
