package subjectsync

import (
	"context"
	"testing"
	"time"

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
	require.ErrorContains(t, err, "不支持")
	_, err = run("tradfi", items[:1])
	require.ErrorContains(t, err, "一个都没有匹配到")
}

// 股票类永续标签同步时，已存在的标的也要补上推送用的 pair；普通标签不多写。
func TestTradFiTagUpdatesPairOfExistingSubjects(t *testing.T) {
	run := func(contractType string) *fakeTagStore {
		store := &fakeTagStore{applied: map[string]int{}}
		runner := &TagRunner{Store: store, Runs: newFakeRunStore(), FetchTimeout: time.Second, RetryDelays: []time.Duration{},
			Listers: Listers{{MarketID: "crypto", Source: "binance", InstrumentType: "swap"}: fakeSubjectLister{items: []marketdata.Instrument{
				{SubjectID: "BTC-USDT", BaseAsset: "BTC", QuoteAsset: "USDT", Pair: "BTCUSDT"},
				{SubjectID: "ANUU-USDT", BaseAsset: "ANUU", QuoteAsset: "USDT", Pair: "ANUUUSDT_TRADIFI", TradFi: true},
			}}}}
		tag := autoTag("crypto", "t", "auto", "binance", "swap")
		tag.Attributes[tagattr.KeySyncContractType] = contractType
		_, err := runner.runTag(context.Background(), tag, time.Now())
		require.NoError(t, err)
		return store
	}
	store := run("tradfi")
	require.Len(t, store.attributes, 1)
	require.Equal(t, "ANUUUSDT_TRADIFI", store.attributes["ANUU-USDT"]["pair"])
	require.Empty(t, run("").attributes)
}
