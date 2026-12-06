package marketfetch

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

// 只有补缺口、补历史用补采链；强制重取（CompleteOnly）改写实时采集写好的行，和实时采集一样用实时链。
func TestUsesBackfillChainOnlyForGapAndHistoryBackfill(t *testing.T) {
	require.True(t, Request{BatchKind: domain.BatchKindBackfill}.UsesBackfillChain())
	require.False(t, Request{BatchKind: domain.BatchKindBackfill, CompleteOnly: true}.UsesBackfillChain(), "强制重取")
	require.False(t, Request{BatchKind: domain.BatchKindRealtime}.UsesBackfillChain())
}

// 港股 5m 的补采链：通达信是唯一的 primary，东方财富、腾讯兜底；实时链不变，两条链的路由 ID 相同。
// 没配补采链的（A 股）补采与实时同一条。
func TestKlineRouteForPicksTheBackfillChain(t *testing.T) {
	route, found, err := RouteFor("stockhk", marketdata.InstrumentEquity)
	require.NoError(t, err)
	require.True(t, found)
	kline, err := route.Kline("5m")
	require.NoError(t, err)
	realtime, backfill := kline.For(false), kline.For(true)
	require.Equal(t, []string{"eastmoney", "tencent"}, realtime.ProviderChain())
	require.Equal(t, []RouteSource{{Provider: "eastmoney", SourceID: "stockhk_http", Weight: 1}}, realtime.PrimarySources())
	require.Equal(t, []string{"tdx", "eastmoney", "tencent"}, backfill.ProviderChain())
	require.Equal(t, []RouteSource{{Provider: "tdx", SourceID: "mac_7727", Weight: 1}}, backfill.PrimarySources())
	require.Equal(t, "stockhk_equity_kline_5m", realtime.RouteID())
	require.Equal(t, realtime.RouteID(), backfill.RouteID())
	runtimes, err := LoadSourceRuntimes(route)
	require.NoError(t, err)
	require.Contains(t, runtimes, "tdx", "补采链的来源也要读到数据源配置")

	cnRoute, found, err := RouteFor("stockcn", marketdata.InstrumentEquity)
	require.NoError(t, err)
	require.True(t, found)
	for _, frequency := range []string{"1m", "5m", "1h", "1d"} {
		cn, err := cnRoute.Kline(frequency)
		require.NoError(t, err)
		require.Equal(t, cn.For(false), cn.For(true), frequency)
	}
}

// backfill_providers 与 providers 同样校验：id 不空不重复、weight 为正、role 合法、至少一个 primary。
func TestRouteValidatesBackfillProviders(t *testing.T) {
	head := "market_id: stockhk\ninstrument_type: equity\nsettle_delay_ms: 0\nklines:\n  - frequency: 5m\n    providers:\n      - {id: eastmoney, weight: 1, role: primary}\n"
	_, err := parseRoute("stockhk", []byte(head))
	require.NoError(t, err, "不写补采链")
	_, err = parseRoute("stockhk", []byte(head+"    backfill_providers:\n      - {id: tdx, weight: 1, role: primary}\n      - {id: eastmoney, weight: 1, role: fallback}\n"))
	require.NoError(t, err)
	for name, providers := range map[string]string{
		"没有 primary":  "      - {id: tdx, weight: 1, role: fallback}\n",
		"重复":          "      - {id: tdx, weight: 1, role: primary}\n      - {id: tdx, weight: 1, role: fallback}\n",
		"weight 不是正数": "      - {id: tdx, weight: 0, role: primary}\n",
		"role 不对":     "      - {id: tdx, weight: 1, role: backup}\n",
		"id 为空":       "      - {id: '', weight: 1, role: primary}\n",
	} {
		_, err := parseRoute("stockhk", []byte(head+"    backfill_providers:\n"+providers))
		require.ErrorContains(t, err, "backfill_providers", name)
	}
}

// 补采链的取数（港股补采链的形状）：通达信声明 60 分钟数据延迟，是唯一的 primary，东方财富在后。
// 终点不晚于“此刻 − 60 分钟”的区间由通达信取；终点在最近 60 分钟内的跳过通达信（不发请求）由东方财富取；
// 通达信出错时试满 3 次再回落。按标的分配只在补采链自己的 primary 之间，不会把东方财富挪到前面。
func TestKlinePipelineBackfillChainSkipsTheDelayedSourceForRecentRanges(t *testing.T) {
	now := time.Date(2026, 8, 28, 7, 0, 0, 0, time.UTC) // 15:00 Asia/Shanghai
	rowsFrom := func(provider string) func(marketdata.KlineRequest) []marketdata.NormalizedKline {
		return func(req marketdata.KlineRequest) []marketdata.NormalizedKline {
			return []marketdata.NormalizedKline{{
				SubjectID: req.SubjectID, ProviderID: provider, ProviderSymbol: req.ProviderSymbol, Frequency: "1m",
				BarStart: req.StartTime, BarEnd: req.StartTime.Add(time.Minute), Open: 9, High: 9.1, Low: 8.9, Close: 9.05, Volume: 1000, Amount: 9050,
				ProviderTimestamp: req.StartTime.Add(time.Minute), FetchedAt: now, RequestID: req.RequestID,
			}}
		}
	}
	cases := []struct {
		name          string
		end           time.Time
		tdxErr        error
		wantTDXCalls  int32
		wantEMCalls   int32
		wantProvider  string
		wantRouteRank int64
	}{
		{"终点正好是此刻 − 60 分钟：通达信取", now.Add(-time.Hour), nil, 1, 0, "tdx", 1},
		{"终点在最近 60 分钟内：跳过通达信", now.Add(-59 * time.Minute), nil, 0, 1, "eastmoney", 2},
		{"通达信出错：试满 3 次再回落", now.Add(-90 * time.Minute), marketdata.ErrProtocol, klineProviderAttemptBudget, 1, "eastmoney", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tdxCalls, emCalls int32
			registry := marketdata.NewRegistry()
			require.NoError(t, registry.Register(pipelineProvider{id: "tdx", sourceID: "mac_7727", err: tc.tdxErr, calls: &tdxCalls, rowsFor: rowsFrom("tdx"),
				history: &marketdata.KlineHistoryCapability{MaxLookback: 1095 * 24 * time.Hour, Delay: time.Hour}}))
			require.NoError(t, registry.Register(pipelineProvider{id: "eastmoney", sourceID: "stockcn_http", calls: &emCalls, rowsFor: rowsFrom("eastmoney")}))
			router, err := marketdata.NewRouter(registry, 100, pipelineClock{now}, func(time.Duration) {})
			require.NoError(t, err)
			storage := &pipelineStorage{}
			pipeline := &KlinePipeline{
				Router: router, Storage: storage, CandidateChain: []string{"tdx", "eastmoney"}, AutoBindSource: true,
				RouteID: StockCNRouteID("1m"), PrimarySources: []RouteSource{{Provider: "tdx", SourceID: "mac_7727", Weight: 1}},
				MarketID: StockCNSpaceID, SpaceID: StockCNSpaceID, DatasetID: testStockDatasetID, Now: func() time.Time { return now },
			}
			start := tc.end.Add(-time.Minute)
			payload, err := pipeline.Execute(context.Background(), testBackfillRequest(Request{
				BatchID: "backfill", BatchKind: domain.BatchKindBackfill, SpaceID: StockCNSpaceID, DatasetID: testStockDatasetID, Frequency: "1m",
				MarketType: "equity", RequestID: "backfill",
				Items: []domain.CollectionItem{{SubjectID: "600000.XSHG", MarketType: "equity", DataType: "kline", DatasetID: testStockDatasetID, Frequency: "1m",
					StartTime: start.Format(time.RFC3339), EndTime: tc.end.Format(time.RFC3339), BarLimit: 1}},
			}))
			require.NoError(t, err)
			require.Equal(t, "succeeded", payload.Status)
			require.Equal(t, tc.wantTDXCalls, atomic.LoadInt32(&tdxCalls))
			require.Equal(t, tc.wantEMCalls, atomic.LoadInt32(&emCalls))
			require.Len(t, storage.rows, 1)
			fields := map[string]any{}
			for _, field := range storage.rows[0].GetFields() {
				if value := field.GetValue().GetStringValue(); value != "" {
					fields[field.GetFieldId()] = value
				} else {
					fields[field.GetFieldId()] = field.GetValue().GetIntValue()
				}
			}
			require.Equal(t, tc.wantProvider, fields["source_provider"])
			require.Equal(t, tc.wantRouteRank, fields["route_rank"])
			require.Equal(t, StockCNRouteID("1m"), fields["route_id"])
		})
	}
}

// 处理器按请求选链：补缺口、补历史取补采链，强制重取取实时链。
func TestHandlerPicksTheBackfillChainOnlyForGapAndHistoryBackfill(t *testing.T) {
	now := time.Date(2026, 8, 28, 7, 0, 0, 0, time.UTC) // 15:00 Asia/Shanghai
	start := now.Add(-time.Hour)
	bar := marketdata.NormalizedKline{
		SubjectID: "600000.XSHG", ProviderID: "sina", ProviderSymbol: "sh600000", Frequency: "1m",
		BarStart: start, BarEnd: start.Add(time.Minute), Open: 9, High: 9.1, Low: 8.9, Close: 9.05,
		Volume: 1000, Amount: 9050, ProviderTimestamp: start.Add(time.Minute), FetchedAt: now, RequestID: "pick-chain",
	}
	registry := marketdata.NewRegistry()
	require.NoError(t, registry.Register(pipelineProvider{id: "sina", rows: []marketdata.NormalizedKline{bar}}))
	router, err := marketdata.NewRouter(registry, 10, pipelineClock{now}, func(time.Duration) {})
	require.NoError(t, err)
	for _, tc := range []struct {
		name         string
		completeOnly bool
		want         bool
	}{
		{"补缺口、补历史", false, true},
		{"强制重取", true, false},
	} {
		var got []bool
		handler := &Handler{
			NewStorage: func() (Storage, error) { return &pipelineStorage{}, nil },
			NewKlinePipeline: func(s Storage, _ string, _ marketdata.InstrumentType, _, _ string, _ *FeedLimits, backfill bool) (*KlinePipeline, error) {
				got = append(got, backfill)
				return &KlinePipeline{Router: router, Storage: s, CandidateChain: []string{"sina"}, MarketID: StockCNSpaceID, SpaceID: StockCNSpaceID, DatasetID: testStockDatasetID, Now: func() time.Time { return now }}, nil
			},
			Now: func() time.Time { return now },
		}
		req := testBackfillRequest(Request{
			BatchID: "pick-chain", SpaceID: StockCNSpaceID, DatasetID: testStockDatasetID, Frequency: "1m", Provider: "sina", MarketType: "equity",
			RequestID: "pick-chain", CompleteOnly: tc.completeOnly,
			Items: []domain.CollectionItem{{SubjectID: bar.SubjectID, Provider: "sina", MarketType: "equity", DataType: "kline", DatasetID: testStockDatasetID, Frequency: "1m",
				StartTime: start.Format(time.RFC3339), EndTime: bar.BarEnd.Format(time.RFC3339), BarLimit: 1}},
		})
		response, err := handler.handleRequest(context.Background(), req)
		require.NoError(t, err, tc.name)
		require.True(t, response.Success, "%s：%+v", tc.name, response)
		require.Equal(t, []bool{tc.want}, got, tc.name)
	}
}
