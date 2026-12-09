package paper

import (
	"context"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// 满额开空（可用资金恰好等于本单预留）：伪市价卖单限价低于买一，成交价高于限价，下单放行的单撮合时不能因资金不足被撤。
func TestDeciderFillsFullCapacityShortLimit(t *testing.T) {
	d, adapter, order := deciderFixture(t, "swap")
	limit := shared.MustDecimal("97.5")
	reservation, err := execution.PaperOrderPolicy{}.ComputeReservation(execution.ReservationRequest{
		Account: store.TradingAccountRecord{ExecutionMode: "PAPER", SettlementAsset: "USDT",
			PaperConfig: &store.PaperAccountConfigRecord{InitialBalance: "10000", MakerFeeRate: "0.001", TakerFeeRate: "0.002", SlippageBPS: "100"}},
		Instrument: exchange.Instrument{MarketType: exchange.MarketTypeSwap}, OrderType: exchange.OrderTypeLimit,
		Side: exchange.SideSell, Quantity: shared.MustDecimal("1"), ReferencePrice: shared.MustDecimal("99"),
		LimitPrice: &limit, Leverage: shared.MustDecimal("10"),
	})
	require.NoError(t, err)
	raw := limit.String()
	order.Side, order.OrderType, order.TimeInForce, order.LimitPrice = "SELL", "LIMIT", "IOC", &raw
	order.FirstMatchPending, order.ReferencePrice = true, "99"
	order.RemainingReservedQuantity = reservation.ReservedQuantity.String()
	adapter.snapshot.AvailableFunds = shared.Zero()

	decision, err := d.Decide(context.Background(), order)
	require.NoError(t, err)
	require.False(t, decision.Cancel, decision.Reason)
	require.Equal(t, "98.01", decision.Fill.Price.String())
}
