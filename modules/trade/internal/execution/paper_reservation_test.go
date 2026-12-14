package execution

import (
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func paperSwapAccount() store.TradingAccountRecord {
	return store.TradingAccountRecord{ExecutionMode: "PAPER", SettlementAsset: "USDT",
		PaperConfig: &store.PaperAccountConfigRecord{InitialBalance: "1000", MakerFeeRate: "0.001", TakerFeeRate: "0.002", SlippageBPS: "0"}}
}

// 合约限价卖单按买一价成交、可能高于限价，要取两者较大的预留；买单成交价不会高于限价，仍按限价。
func TestPaperSwapLimitReservation(t *testing.T) {
	for name, tc := range map[string]struct {
		side        exchange.Side
		limit, want string
	}{
		"卖单限价低于参考价按参考价": {exchange.SideSell, "90", "10.2"},
		"卖单限价高于参考价按限价":  {exchange.SideSell, "110", "11.22"},
		"买单限价低于参考价按限价":  {exchange.SideBuy, "90", "9.18"},
		"买单限价高于参考价按限价":  {exchange.SideBuy, "110", "11.22"},
	} {
		t.Run(name, func(t *testing.T) {
			limit := shared.MustDecimal(tc.limit)
			got, err := PaperOrderPolicy{}.ComputeReservation(ReservationRequest{
				Account: paperSwapAccount(), Instrument: exchange.Instrument{MarketType: exchange.MarketTypeSwap},
				OrderType: exchange.OrderTypeLimit, Side: tc.side, Quantity: shared.MustDecimal("1"),
				ReferencePrice: shared.MustDecimal("100"), LimitPrice: &limit, Leverage: shared.MustDecimal("10"),
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, got.ReservedQuantity.String())
		})
	}
}

// 只减仓单不预留资金，但结算资产、冻结成交价和首次撮合标记要照常带上；重新定价后仍是 0。
func TestPaperSwapReduceOnlyReservesNothing(t *testing.T) {
	instrument := exchange.Instrument{MarketType: exchange.MarketTypeSwap}
	one, price, leverage := shared.MustDecimal("1"), shared.MustDecimal("100"), shared.MustDecimal("10")
	got, err := PaperOrderPolicy{}.ComputeReservation(ReservationRequest{
		Account: paperSwapAccount(), Instrument: instrument, OrderType: exchange.OrderTypeMarket, Side: exchange.SideSell,
		Quantity: one, ReferencePrice: price, ReduceOnly: true, Leverage: leverage,
	})
	require.NoError(t, err)
	require.True(t, got.ReservedQuantity.IsZero())
	require.Equal(t, "USDT", got.ReservedAsset)
	require.True(t, got.FirstMatchPending)
	require.NotNil(t, got.ExecutionPrice)
	require.Equal(t, "100", got.ExecutionPrice.String())

	_, reserved, err := PaperOrderPolicy{}.RepriceMarketOrder(RepriceRequest{
		Account: paperSwapAccount(), Instrument: instrument, Side: exchange.SideSell, Quantity: one,
		NewReferencePrice: price, OldReferencePrice: price, ReduceOnly: true, Leverage: leverage,
	})
	require.NoError(t, err)
	require.True(t, reserved.IsZero())
}
