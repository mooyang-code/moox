package marketdata

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCountFundingRatesHalfOpenAndZeroRate(t *testing.T) {
	base := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	end := base.Add(time.Hour)
	rates := []FundingRate{
		{ProviderSymbol: "BTCUSDT", FundingTime: base.Add(-time.Millisecond), Rate: 0.0001}, // 早于起点
		{ProviderSymbol: "BTCUSDT", FundingTime: base, Rate: 0.0001},
		{ProviderSymbol: "BTCUSDT", FundingTime: base.Add(time.Millisecond), Rate: 0.0}, // 晚 1ms 的 0 费率结算
		{ProviderSymbol: "BTCUSDT", FundingTime: end, Rate: 0.0002},                     // 等于右端点，不计入
		{ProviderSymbol: "ETHUSDT", FundingTime: base.Add(2 * time.Millisecond), Rate: 0.0},
	}

	counts := CountFundingRates(rates, base, end)
	require.Equal(t, map[string]int64{
		"BTCUSDT": 2,
		"ETHUSDT": 1,
	}, counts)

	sums := SumFundingRates(rates, base, end)
	require.InDelta(t, 0.0001, sums["BTCUSDT"], 1e-15)
	require.Equal(t, 0.0, sums["ETHUSDT"])
}
