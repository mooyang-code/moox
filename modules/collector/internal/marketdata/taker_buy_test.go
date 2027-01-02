package marketdata

import (
	"math"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/stretchr/testify/require"
)

func TestValidateNormalizedKlineTakerBuyAndFillZeroContract(t *testing.T) {
	// 确保列名与 packages/factorexpr/panel/fill.go 的 FillZero 严格一致，绝不落入 FillPrev。
	require.Equal(t, panel.FillZero, panel.DefaultFillRule("taker_buy_volume"))
	require.Equal(t, panel.FillZero, panel.DefaultFillRule("taker_buy_quote_volume"))

	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	base := NormalizedKline{
		SubjectID:           "BTC-USDT",
		ProviderID:          "binance",
		SourceID:            "spot_http",
		ProviderSymbol:      "BTCUSDT",
		Frequency:           "5m",
		BarStart:            start,
		BarEnd:              start.Add(5 * time.Minute),
		Open:                100,
		High:                110,
		Low:                 95,
		Close:               105,
		Volume:              10,
		Amount:              1050,
		TradeCount:          42,
		HasTakerBuy:         true,
		TakerBuyVolume:      6.5,
		TakerBuyQuoteVolume: 682.5,
		ProviderTimestamp:   start.Add(5*time.Minute - time.Millisecond),
		FetchedAt:           start.Add(5 * time.Minute),
		RequestID:           "req-1",
	}
	require.NoError(t, ValidateNormalizedKline(base))

	negVol := base
	negVol.TakerBuyVolume = -0.1
	require.ErrorContains(t, ValidateNormalizedKline(negVol), "taker_buy_volume must be non-negative")

	nanQuote := base
	nanQuote.TakerBuyQuoteVolume = math.NaN()
	require.ErrorContains(t, ValidateNormalizedKline(nanQuote), "taker_buy_quote_volume must be finite")

	// HasTakerBuy 默认零值（false）代表来源无此字段，忽略 TakerBuyVolume / TakerBuyQuoteVolume 的数值校验。
	defaultMissing := base
	defaultMissing.HasTakerBuy = false
	defaultMissing.TakerBuyVolume = -1
	require.NoError(t, ValidateNormalizedKline(defaultMissing))
}
