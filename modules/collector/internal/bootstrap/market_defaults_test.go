package bootstrap

import (
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/subjectsync"
	"github.com/stretchr/testify/require"
)

// 各空间的采集计划默认值挪进了 market.yaml：取值必须与原来写在代码里的逐项相同。
func TestSCFPlanSpaceDefaultsComeFromMarketFiles(t *testing.T) {
	require.Equal(t, map[string]SCFPlanSpaceConfig{
		"stockcn": {
			EgressBalance: &SCFPlanEgressBalance{MaxPerIP: 1, Rounds: 5, IdleStart: "15:10", IdleEnd: "07:50", Timezone: "Asia/Shanghai"},
			AutoSize:      &SCFPlanAutoSize{TargetFetchMS: 2000, RequestMS: 500, MinFunctions: 8},
			Fetch:         &SCFPlanFetchConfig{RequestTimeoutMS: 3000, StorageTimeoutMS: 2000, NotBeforeMS: 800},
		},
		// 港股：固定每函数 25 只，不估算函数个数、不做出口 IP 去重，收盘后等 5 秒。
		"stockhk": {
			SymbolsPerFunction: 25,
			Fetch:              &SCFPlanFetchConfig{RequestTimeoutMS: 3000, StorageTimeoutMS: 2000, NotBeforeMS: 5000},
		},
		// 美股：固定每函数 50 只（标普 500 共 11 个函数），不估算函数个数、不做出口 IP 去重，收盘后等 5 秒。
		"stockus": {
			SymbolsPerFunction: 50,
			Fetch:              &SCFPlanFetchConfig{RequestTimeoutMS: 3000, StorageTimeoutMS: 2000, NotBeforeMS: 5000},
		},
		// crypto：币安、OKX REST 的定稿时间，按市场键写，别家数据源不沿用。
		"crypto": {
			Markets: map[string]SCFPlanMarketConfig{
				"binance-spot": {Fetch: &SCFPlanFetchConfig{NotBeforeMS: 3000}},
				"binance-swap": {Fetch: &SCFPlanFetchConfig{NotBeforeMS: 8000}, LatenessS: 20},
				"okx-spot":     {Fetch: &SCFPlanFetchConfig{NotBeforeMS: 3000}},
				"okx-swap":     {Fetch: &SCFPlanFetchConfig{NotBeforeMS: 5500}, LatenessS: 25},
			},
		},
	}, defaultSCFPlan().Spaces)
}

// 默认采集方式是 market.yaml 顶层的一项 ingest：crypto 推送，A 股与港美股云函数；没登记的空间没有默认值。
func TestDefaultIngestComesFromMarketFiles(t *testing.T) {
	for space, want := range map[string]string{"crypto": "stream", "stockcn": "scf", "stockhk": "scf", "stockus": "scf", "no_such_space": ""} {
		require.Equal(t, want, markets.DefaultIngest(space), space)
	}
}

// 允许迟到时间：crypto 15 秒、stockcn 90 秒；未登记的空间报错，不再给 60 秒的默认值。
func TestDefaultLatenessSecondsComesFromMarketFiles(t *testing.T) {
	for space, want := range map[string]int{"crypto": 15, "stockcn": 90, "stockhk": 30, "stockus": 30} {
		got, err := defaultLatenessSeconds(space)
		require.NoError(t, err)
		require.Equal(t, want, got, space)
	}
	_, err := defaultLatenessSeconds("no_such_space")
	require.ErrorIs(t, err, markets.ErrUnknownMarket)
}

// 标的属性同步的默认任务取各市场 market.yaml 的 subject_sync，内容与原来写在代码里的相同。
func TestSubjectSyncDefaultsComeFromMarketFiles(t *testing.T) {
	require.ElementsMatch(t, []subjectsync.AttributeJob{
		{SpaceID: "stockcn", Sources: []string{"eastmoney"}, InstrumentType: "equity", Cron: "10 8 * * *", Timezone: "Asia/Shanghai"},
		{SpaceID: "crypto", Sources: []string{"binance"}, InstrumentType: "spot", Cron: "10 8 * * *", Timezone: "Asia/Shanghai"},
	}, subjectsync.DefaultConfig().Attributes)
}
