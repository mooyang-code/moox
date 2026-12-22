package risksettings

import (
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/stretchr/testify/require"
)

func TestParseLimitsRejectsInvalidValues(t *testing.T) {
	for _, raw := range []string{
		`not json`, `[]`, `{"max_weight":"1"}`, `{"Max_Leverage":"3"}`,
		`{"max_symbol_weight":"0"}`, `{"max_symbol_weight":"10.01"}`, `{"max_gross_weight":"21"}`,
		`{"max_leverage":"-1"}`, `{"max_leverage":"21"}`, `{"max_leverage":3}`, `{"max_leverage":"abc"}`,
		`{"hourly_cap_spot":{"BTC-USDT-SWAP":"100"}}`, `{"hourly_cap_swap":{"BTC":"100"}}`,
		`{"hourly_cap_spot":{"BTC-USDT-SPOT":"0"}}`, `{"hourly_cap_spot":{"btc-usdt-spot":"1","BTC-USDT-SPOT":"2"}}`,
	} {
		_, err := ParseLimits(raw)
		require.Error(t, err, raw)
	}
}

func TestEmptyLimitsUseTheHardCeilings(t *testing.T) {
	for _, raw := range []string{"", "{}"} {
		limits, err := ParseLimits(raw)
		require.NoError(t, err)
		require.True(t, limits.Empty())
		require.False(t, limits.HasHourlyCaps())
		require.Equal(t, "10", limits.SymbolWeight().String())
		require.Equal(t, "20", limits.GrossWeight().String())
		require.Equal(t, "20", limits.Leverage().String())
	}
}

// 组合覆盖按字段盖住默认：没写的字段跟随默认；每小时额度按现货、合约两组分别覆盖。
func TestMergeLimitsOverridesByField(t *testing.T) {
	defaults, err := ParseLimits(`{"max_symbol_weight":"0.5","max_leverage":"5","hourly_cap_spot":{"*":"100"},"hourly_cap_swap":{"*":"1000"}}`)
	require.NoError(t, err)
	overrides, err := ParseLimits(`{"max_leverage":"3","max_gross_weight":"1.5","hourly_cap_swap":{"BTC-USDT-SWAP":"50"}}`)
	require.NoError(t, err)
	merged := MergeLimits(defaults, overrides)
	require.Equal(t, "0.5", merged.SymbolWeight().String())
	require.Equal(t, "1.5", merged.GrossWeight().String())
	require.Equal(t, "3", merged.Leverage().String())
	require.Equal(t, LimitsDocument{
		MaxSymbolWeight: "0.5", MaxGrossWeight: "1.5", MaxLeverage: "3",
		HourlyCapSpot: map[string]string{"*": "100"}, HourlyCapSwap: map[string]string{"BTC-USDT-SWAP": "50"},
	}, merged.Document())
}

func TestCanonicalLimitsNormalizes(t *testing.T) {
	_, encoded, err := CanonicalLimits(LimitsDocument{
		MaxLeverage: " 3.0 ", HourlyCapSwap: map[string]string{"btc-usdt-swap": "1000.50"},
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"max_leverage":"3","hourly_cap_swap":{"BTC-USDT-SWAP":"1000.5"}}`, encoded)
	_, encoded, err = CanonicalLimits(LimitsDocument{})
	require.NoError(t, err)
	require.Equal(t, "{}", encoded)
}

func TestHourlyCapLookupFallsBackToWildcard(t *testing.T) {
	limits, err := ParseLimits(`{"hourly_cap_spot":{"btc-usdt-spot":"500","*":"200"},"hourly_cap_swap":{"*":"1000"}}`)
	require.NoError(t, err)
	for _, check := range []struct{ market, instrumentID, want string }{
		{"spot", "BTC-USDT-SPOT", "500"},
		{"spot", "ETH-USDT-SPOT", "200"},
		{"swap", "BTC-USDT-SWAP", "1000"},
		// 股票和现货一样走“现货”项。
		{string(exchange.MarketTypeEquity), "600519.XSHG", "200"},
	} {
		limit, ok := limits.HourlyCap(check.market, check.instrumentID)
		require.True(t, ok, check.instrumentID)
		require.Equal(t, check.want, limit.String(), check.instrumentID)
	}
	_, ok := Limits{}.HourlyCap("spot", "BTC-USDT-SPOT")
	require.False(t, ok, "没配置就是不限")
}

// 现货那一组的键：-SPOT 结尾、股票代码（XSHG、XSHE、XBSE，美股代码可以带点）和 * 都接受；合约那一组和乱写的键被拒。
func TestHourlyCapSpotKeysAcceptStockCodes(t *testing.T) {
	limits, err := ParseLimits(`{"hourly_cap_spot":{"600519.xshg":"100","000001.XSHE":"200","430047.XBSE":"300","BRK.B.XNYS":"10","BTC-USDT-SPOT":"400","*":"50"}}`)
	require.NoError(t, err)
	for key, want := range map[string]string{"600519.XSHG": "100", "000001.XSHE": "200", "430047.XBSE": "300", "BRK.B.XNYS": "10", "BTC-USDT-SPOT": "400", "ETH-USDT-SPOT": "50"} {
		limit, ok := limits.HourlyCap("equity", key)
		require.True(t, ok, key)
		require.Equal(t, want, limit.String(), key)
	}
	for _, raw := range []string{
		`{"hourly_cap_spot":{"BTC":"1"}}`, `{"hourly_cap_spot":{"600519":"1"}}`, `{"hourly_cap_spot":{"600519.XSHG.X":"1"}}`,
		`{"hourly_cap_spot":{"600519.":"1"}}`, `{"hourly_cap_swap":{"600519.XSHG":"1"}}`, `{"hourly_cap_swap":{"BTC-USDT-SPOT":"1"}}`,
	} {
		_, err := ParseLimits(raw)
		require.Error(t, err, raw)
	}
}
