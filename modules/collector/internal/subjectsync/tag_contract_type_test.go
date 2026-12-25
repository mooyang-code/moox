package subjectsync

import (
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/tagattr"
	"github.com/stretchr/testify/require"
)

// 不写 sync.contract_type 的标签不收股票类永续；写 tradfi 的只收股票类永续；取值写错、过滤为空都算失败。
func TestApplyContractType(t *testing.T) {
	items := []marketdata.Instrument{{SubjectID: "BTC-USDT"}, {SubjectID: "ANUU-USDT", TradFi: true}}
	run := func(value string, in []marketdata.Instrument) ([]marketdata.Instrument, error) {
		tag := autoTag("crypto", "t", "auto", "binance", "swap")
		if value != "" {
			tag.Attributes[tagattr.KeySyncContractType] = value
		}
		return applyContractType(tag, in)
	}
	for value, want := range map[string]string{"": "BTC-USDT", "perpetual": "BTC-USDT", "TradFi": "ANUU-USDT"} {
		got, err := run(value, items)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, want, got[0].SubjectID)
	}
	_, err := run("stock", items)
	require.ErrorContains(t, err, "not supported")
	_, err = run("tradfi", items[:1])
	require.ErrorContains(t, err, "matched 0")
}
