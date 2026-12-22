package order

import (
	"context"
	"testing"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func restrict(t *testing.T, tradeStore *store.Store) {
	t.Helper()
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.InsertRiskEvent(store.RiskEventRecord{
			SpaceID: "space-1", EventID: "risk-1", LogicalAccountID: "logical-1", Rule: "daily_loss_ratio", Action: "PAUSE",
			Limit: "0.05", Observed: "0.1", BaseEquity: "100", NetCashflow: "0", Equity: "90", TriggeredAt: 1,
		})
	}))
}

func TestPlaceRejectsOpeningOrderWhileRiskRestricted(t *testing.T) {
	service, tradeStore, _ := newTestService(t)
	restrict(t, tradeStore)

	_, err := service.Place(context.Background(), "space-1", testSpec(service.now()))

	require.ErrorIs(t, err, ErrRiskRestricted)
	orders, _, err := tradeStore.ListOrders(context.Background(), "space-1", store.OrderQuery{Limit: 10})
	require.NoError(t, err)
	require.Empty(t, orders)

	// 策略目标单由暂停挡住，不在这里拒绝。
	spec := testSpec(service.now())
	setTestOwner(&spec, orderdomain.OwnerTarget)
	_, err = service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
}

func TestSubmitRejectsPendingOpeningOrderAfterRiskRestriction(t *testing.T) {
	service, tradeStore, adapter := newTestService(t)
	pending, err := service.Place(context.Background(), "space-1", testSpec(service.now()))
	require.NoError(t, err)
	restrict(t, tradeStore)

	got, err := service.Submit(context.Background(), "space-1", string(pending.ID))

	require.ErrorIs(t, err, ErrRiskRestricted)
	require.Equal(t, orderdomain.Rejected, got.State)
	require.Zero(t, adapter.placeCalls)
	record, err := tradeStore.GetOrder(context.Background(), "space-1", string(pending.ID))
	require.NoError(t, err)
	require.Equal(t, string(orderdomain.RejectCodeRiskRestricted), record.RejectCode)
}

// 限制开仓期间平仓单照常受理和提交（合约只减仓由持仓推导）。
func TestPlaceAndSubmitAllowReducingOrderWhileRiskRestricted(t *testing.T) {
	service, tradeStore, adapter := newTestServiceForMarket(t, exchange.MarketTypeSwap)
	restrict(t, tradeStore)
	service.Validator.Positions = positionSourceStub{
		position: exchange.Position{Market: exchange.MarketTypeSwap, SignedQuantity: shared.MustDecimal("2")},
	}
	spec := testSpec(service.now())
	spec.PositionSide, spec.InstrumentID = exchange.PositionSideNet, "BTC-USDT-SWAP"
	spec.Side = exchange.SideSell
	setTestOwner(&spec, orderdomain.OwnerOperator)

	pending, err := service.Place(context.Background(), "space-1", spec)
	require.NoError(t, err)
	require.True(t, pending.Spec.ReducePositionOnly)
	_, err = service.Submit(context.Background(), "space-1", string(pending.ID))

	require.NoError(t, err)
	require.True(t, adapter.placed.ReduceOnly)
}

func TestOpensPosition(t *testing.T) {
	for _, tc := range []struct {
		market     exchange.MarketType
		side       exchange.Side
		reduceOnly bool
		want       bool
	}{
		{exchange.MarketTypeSwap, exchange.SideBuy, false, true},
		{exchange.MarketTypeSwap, exchange.SideSell, false, true},
		{exchange.MarketTypeSwap, exchange.SideBuy, true, false},
		{exchange.MarketTypeSwap, exchange.SideSell, true, false},
		{exchange.MarketTypeSpot, exchange.SideBuy, false, true},
		{exchange.MarketTypeSpot, exchange.SideSell, false, false},
		{exchange.MarketTypeEquity, exchange.SideBuy, false, true},
		{exchange.MarketTypeEquity, exchange.SideSell, false, false},
	} {
		require.Equal(t, tc.want, OpensPosition(tc.market, tc.side, tc.reduceOnly), "%s %s %v", tc.market, tc.side, tc.reduceOnly)
	}
}
