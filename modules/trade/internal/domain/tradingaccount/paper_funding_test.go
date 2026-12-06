package tradingaccount

import (
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/stretchr/testify/require"
)

func TestPaperSwapSweepAndExposure(t *testing.T) {
	activity := PaperSwapActivity{
		Positions: map[string]shared.Decimal{"BTCUSDT": shared.MustDecimal("0")},
		Fills: []PaperSwapFill{
			{ExchangeSymbol: "BTCUSDT", TradedAt: 200, Delta: shared.MustDecimal("1")},
			{ExchangeSymbol: "BTCUSDT", TradedAt: 500, Delta: shared.MustDecimal("-1")},
		},
	}
	sweep := activity.Sweep()
	sweep.AdvanceTo(100)
	require.True(t, sweep.Quantity("BTCUSDT").IsZero())
	require.False(t, sweep.ExposedUntil(150), "开仓之前没有持仓")
	require.True(t, sweep.ExposedUntil(200), "区间里有成交")
	sweep.AdvanceTo(300)
	require.Equal(t, "1", sweep.Quantity("BTCUSDT").String())
	sweep.AdvanceTo(600)
	require.True(t, sweep.Quantity("BTCUSDT").IsZero())
	require.False(t, sweep.ExposedUntil(10_000), "平仓之后没有持仓")
	require.Equal(t, map[string]struct{}{"BTCUSDT": {}}, activity.Symbols())
}

// 费率为正时多头支付、空头收到；费率为负时反过来。
func TestPaperFundingAmountSignFollowsSideAndRate(t *testing.T) {
	long, short := shared.MustDecimal("2"), shared.MustDecimal("-3")
	require.Equal(t, "-10", PaperFundingAmount(long, shared.MustDecimal("50000"), shared.MustDecimal("0.0001")).String())
	require.Equal(t, "1.2", PaperFundingAmount(short, shared.MustDecimal("2000"), shared.MustDecimal("0.0002")).String())
	require.Equal(t, "4", PaperFundingAmount(long, shared.MustDecimal("40000"), shared.MustDecimal("-0.00005")).String())
	require.Equal(t, "-0.3", PaperFundingAmount(short, shared.MustDecimal("1000"), shared.MustDecimal("-0.0001")).String())
}
