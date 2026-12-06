package marketwiring

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	hkeastmoney "github.com/mooyang-code/moox/modules/collector/internal/sources/stockhk/eastmoney"
	hktencent "github.com/mooyang-code/moox/modules/collector/internal/sources/stockhk/tencent"
	"github.com/stretchr/testify/require"
)

// 港股股票的 K 线按路由装配：候选链是东方财富、腾讯（备源），source_id、限速、单次根数来自路由与数据源配置文件，结算延迟 5 秒。
func TestStockHKKlinePipelineComesFromTheRouteFiles(t *testing.T) {
	// 请求里写别的数据源也不影响：来源按路由分配。
	pipeline, err := NewKlinePipeline(timerHandlerStorage{}, "stockhk", marketdata.InstrumentEquity, "5m", "tencent", nil, false)
	require.NoError(t, err)
	require.Equal(t, []string{"eastmoney", "tencent"}, pipeline.CandidateChain)
	require.True(t, pipeline.AutoBindSource)
	require.Empty(t, pipeline.SourceID)
	require.Equal(t, 5*time.Second, pipeline.SettleDelay)
	require.Equal(t, "stockhk", pipeline.SpaceID)
	require.Equal(t, marketdata.InstrumentEquity, pipeline.InstrumentType)
	require.Empty(t, pipeline.Fields, "港股没有附加字段来源")

	provider, err := pipeline.Router.Provider("eastmoney")
	require.NoError(t, err)
	require.Equal(t, "*eastmoney.Provider eastmoney/stockhk_http", fmt.Sprintf("%T %s", provider, provider.Descriptor().SourceKey()))
	require.IsType(t, &hkeastmoney.Provider{}, provider, "是港股的东方财富，不是 A 股的那一个")
	spec, err := pipeline.Router.NewSession().KlineSpec("eastmoney")
	require.NoError(t, err)
	require.Equal(t, []string{"5m"}, spec.Frequencies)
	require.Equal(t, 1205, spec.MaxBarsPerRequest)
	require.Equal(t, marketdata.RateLimitPolicy{RequestsPerSecond: 50, Burst: 20, MaxConcurrent: 4, Cooldown: time.Second, RequestTimeout: 5 * time.Second}, spec.RateLimit)

	// 备源是腾讯分时合成的 K 线，不是恒生指数成分的那个腾讯来源。
	fallback, err := pipeline.Router.Provider("tencent")
	require.NoError(t, err)
	require.Equal(t, "*tencent.KlineProvider tencent/stockhk_minute_http", fmt.Sprintf("%T %s", fallback, fallback.Descriptor().SourceKey()))
	fallbackSpec, err := pipeline.Router.NewSession().KlineSpec("tencent")
	require.NoError(t, err)
	require.Equal(t, []string{"5m"}, fallbackSpec.Frequencies)
	require.False(t, fallbackSpec.CompleteOHLCV)
	require.Equal(t, marketdata.RateLimitPolicy{RequestsPerSecond: 5, Burst: 2, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: 5 * time.Second}, fallbackSpec.RateLimit)

	// 只有 5m 的路由。
	for _, frequency := range []string{"1m", "1d"} {
		_, err = NewKlinePipeline(timerHandlerStorage{}, "stockhk", marketdata.InstrumentEquity, frequency, "", nil, false)
		require.ErrorContains(t, err, "stockhk 没有 "+frequency+" 的 K 线路由")
	}
	require.Equal(t, "stockhk_equity_kline_5m", marketfetch.KlineRouteID("stockhk", marketdata.InstrumentEquity, "5m"))
}

// stockHKPipeline 装一条港股 5m 流水线，只把连网的那一段换掉：数据源仍是港股的东方财富（限速、单次根数与装配出来的相同），
// 熔断阈值沿用装配出来的，请求交给 handler，时钟固定在 now。limits 是请求带的限速，可以为空。
// 备源腾讯的请求一律回 502（要它返回数据的用 stockHKPipelineWithFallback）。
func stockHKPipeline(t *testing.T, storage marketfetch.Storage, now time.Time, limits *marketfetch.FeedLimits, handler http.HandlerFunc) *marketfetch.KlinePipeline {
	t.Helper()
	return stockHKPipelineWithFallback(t, storage, now, limits, handler, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
}

// stockHKPipelineWithFallback 与 stockHKPipeline 相同，备源腾讯的请求交给 fallback。
func stockHKPipelineWithFallback(t *testing.T, storage marketfetch.Storage, now time.Time, limits *marketfetch.FeedLimits, handler, fallback http.HandlerFunc) *marketfetch.KlinePipeline {
	t.Helper()
	pipeline, err := NewKlinePipeline(storage, "stockhk", marketdata.InstrumentEquity, "5m", "", limits, false)
	require.NoError(t, err)
	spec, err := pipeline.Router.NewSession().KlineSpec("eastmoney")
	require.NoError(t, err)
	fallbackSpec, err := pipeline.Router.NewSession().KlineSpec("tencent")
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	fallbackServer := httptest.NewServer(fallback)
	t.Cleanup(fallbackServer.Close)
	clock := func() time.Time { return now }
	registry := marketdata.NewRegistry()
	require.NoError(t, registry.Register(hkeastmoney.New(hkeastmoney.Config{
		BaseURL: server.URL, HTTPClient: server.Client(), Now: clock, RateLimit: spec.RateLimit, MaxBarsPerRequest: spec.MaxBarsPerRequest,
	})))
	require.NoError(t, registry.Register(hktencent.NewKline(hktencent.KlineConfig{
		BaseURL: fallbackServer.URL, HTTPClient: fallbackServer.Client(), Now: clock, RateLimit: fallbackSpec.RateLimit,
	})))
	router, err := marketdata.NewRouter(registry, pipeline.Router.BreakerThreshold(), nil, nil)
	require.NoError(t, err)
	pipeline.Router, pipeline.Now = router, clock
	return pipeline
}

func hkTime(value string) time.Time {
	parsed, err := time.ParseInLocation("2006-01-02 15:04:05", value, time.FixedZone("HKT", 8*3600))
	if err != nil {
		panic(err)
	}
	return parsed.UTC()
}

// 定时请求（只要目标那一根）：冷门股 00836 在 14:50 这个边界之后新一根迟迟不出现，刚收盘的 14:50 仍是返回的最后一根，
// 按开始时刻 14:45 挑出来写入。返回内容是 2026-11-12 14:49:57 实际取到的；14:50:05 这个时刻是构造的，
// 那次实测在 14:49:57 到 14:51:09 之间没有取样（见 sources/stockhk/eastmoney 的测试）。
func TestStockHKScheduledRequestWritesTheTargetBar(t *testing.T) {
	const dataset = "dataset_stockhk_equity_kline_5m"
	target := hkTime("2026-11-12 14:45:00")
	body := []byte(`{"data":{"klines":[` +
		`"2026-11-12 14:45,20.420,20.460,20.460,20.400,212000,4330480.000",` +
		`"2026-11-12 14:50,20.460,20.420,20.460,20.420,24000,490280.000"]}}`)
	request := func() marketfetch.Request {
		item := domain.CollectionItem{
			InstanceID: "instance-1", SubjectID: "00836.XHKG", Provider: "eastmoney", MarketType: "equity", DataType: "kline",
			DatasetID: dataset, Frequency: "5m", TargetDataTime: target.Format(time.RFC3339Nano),
		}
		return marketfetch.Request{
			BatchID: "scheduled", BatchKind: domain.BatchKindRealtime, SpaceID: "stockhk", MarketID: "stockhk", InstrumentType: "equity",
			DatasetID: dataset, Frequency: "5m", MarketType: "equity", RequestID: "scheduled", RequirePeriodCommit: true,
			Items: []domain.CollectionItem{item},
			Targets: []domain.WriteTarget{{
				ID: "target-1", SpaceID: "stockhk", InstanceID: item.InstanceID, TaskID: "task-1", DatasetID: dataset,
				SeriesHash: "series-hash", ExpectedCount: 1, Frequency: "5m", TargetDataTime: item.TargetDataTime,
			}},
		}
	}

	storage := &capturedStorage{}
	var query string
	pipeline := stockHKPipeline(t, storage, hkTime("2026-11-12 14:50:05"), nil, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = w.Write(body)
	})
	payload, err := pipeline.Execute(context.Background(), request())
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status, payload.ErrorSummary)
	require.Contains(t, query, "secid=116.00836&klt=5&fqt=0&beg=20261112&end=20261112&lmt=1205")
	require.Len(t, storage.committed, 1, "只写目标那一根")
	key := storage.committed[0].GetRow().GetKey()
	require.Equal(t, dataset, key.GetDatasetId())
	require.Equal(t, "00836.XHKG", key.GetTimeSeries().GetSubjectId())
	require.Equal(t, "default", key.GetTimeSeries().GetSeriesTag())
	require.Equal(t, "2026-11-12T06:45:00Z", key.GetTimeSeries().GetDataTime(), "键是开盘时刻 14:45（香港时间）")
	fields := rowFields(storage.committed[0].GetRow())
	require.Equal(t, 20.42, fields["close"].GetDoubleValue())
	require.Equal(t, 24000.0, fields["volume"].GetDoubleValue())
	require.Equal(t, 490280.0, fields["amount"].GetDoubleValue())
	require.Equal(t, "shares", fields["volume_unit"].GetStringValue())
	require.Equal(t, "hkd", fields["amount_unit"].GetStringValue())
	require.Equal(t, "eastmoney", fields["provider_id"].GetStringValue())
	require.Equal(t, "stockhk_http", fields["source_id"].GetStringValue())
	require.Equal(t, "00836", fields["provider_symbol"].GetStringValue())
	require.Equal(t, "stockhk_equity_kline_5m", fields["route_id"].GetStringValue())

	// 没等够结算延迟（收盘后 5 秒）就取：目标那根不写，这一项失败，等下一次。
	early := &capturedStorage{}
	pipeline = stockHKPipeline(t, early, hkTime("2026-11-12 14:50:04"), nil, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
	payload, err = pipeline.Execute(context.Background(), request())
	require.NoError(t, err)
	require.Equal(t, "failed", payload.Status)
	require.Empty(t, early.committed)
}

// 补采请求（给区间）：返回区间内的全部根。样例是 00700 在 2026-11-11 整天的实际返回，66 根。
func TestStockHKBackfillRequestWritesEveryBarInTheRange(t *testing.T) {
	const dataset = "dataset_stockhk_equity_kline_5m"
	body, err := os.ReadFile(filepath.Join("..", "sources", "stockhk", "eastmoney", "testdata", "kline_5m_00700_20261111.json"))
	require.NoError(t, err)
	storage := &capturedStorage{}
	pipeline := stockHKPipeline(t, storage, hkTime("2026-11-12 10:00:00"), nil, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "116.00700", r.URL.Query().Get("secid"))
		require.Equal(t, "20261111", r.URL.Query().Get("beg"))
		require.Equal(t, "20261111", r.URL.Query().Get("end"))
		_, _ = w.Write(body)
	})
	run := func(start, end string) []string {
		storage.rows = nil
		payload, err := pipeline.Execute(context.Background(), marketfetch.Request{
			BatchID: "backfill", BatchKind: domain.BatchKindBackfill, SpaceID: "stockhk", MarketID: "stockhk", InstrumentType: "equity",
			DatasetID: dataset, Frequency: "5m", MarketType: "equity", RequestID: "backfill",
			Items: []domain.CollectionItem{{
				InstanceID: "i1", SubjectID: "00700.XHKG", Provider: "eastmoney", MarketType: "equity", DataType: "kline", DatasetID: dataset, Frequency: "5m",
				StartTime: hkTime(start).Format(time.RFC3339Nano), EndTime: hkTime(end).Format(time.RFC3339Nano), BarLimit: 100,
			}},
			Targets: []domain.WriteTarget{{ID: "t1", SpaceID: "stockhk", InstanceID: "i1", TaskID: "backfill", DatasetID: dataset, Frequency: "5m"}},
		})
		require.NoError(t, err)
		require.Equal(t, "succeeded", payload.Status, payload.ErrorSummary)
		times := make([]string, 0, len(storage.rows))
		for _, row := range storage.rows {
			times = append(times, row.GetKey().GetTimeSeries().GetDataTime())
		}
		return times
	}

	day := run("2026-11-11 09:30:00", "2026-11-11 16:00:00")
	require.Len(t, day, 66)
	require.Equal(t, "2026-11-11T01:30:00Z", day[0], "首根 09:30")
	require.Equal(t, "2026-11-11T03:55:00Z", day[29], "上午最后一根 11:55")
	require.Equal(t, "2026-11-11T05:00:00Z", day[30], "下午第一根 13:00")
	require.Equal(t, "2026-11-11T07:55:00Z", day[65], "末根 15:55")
	last := rowFields(storage.rows[65])
	require.Equal(t, 2819000.0, last["volume"].GetDoubleValue(), "16:00 那根是收市竞价并入后的值")
	require.Equal(t, "stockhk_http", last["source_id"].GetStringValue())

	// 区间只有下午的一段：接口仍返回整天，写入时按区间截取。
	require.Equal(t, []string{"2026-11-11T05:00:00Z", "2026-11-11T05:05:00Z", "2026-11-11T05:10:00Z"}, run("2026-11-11 13:00:00", "2026-11-11 13:15:00"))
}

// 只有一个主源时没有同级的来源可换，熔断阈值（同时是在途请求上限）不低于单一来源的口径：每源尝试次数 × 并发。
// 港股的采集计划按东方财富的 max_concurrent 给出并发 4，阈值是 max(2 × 3, 3 × 4) = 12；实际同时在途的请求数由数据源自己的
// max_concurrent（4）限制。有多个主源的（A 股 1m、5m）仍是候选链长度 × 每源尝试次数，不随并发变；A 股 1d 只有通达信一个主源，
// 与港股同一口径。
func TestSinglePrimaryRouteUsesTheSingleSourceBreakerThreshold(t *testing.T) {
	threshold := func(marketID, frequency string, limits *marketfetch.FeedLimits) int {
		pipeline, err := NewKlinePipeline(timerHandlerStorage{}, marketID, marketdata.InstrumentEquity, frequency, "", limits, false)
		require.NoError(t, err)
		return pipeline.Router.BreakerThreshold()
	}
	planned := fetchplan.RouteFetchLimits("stockhk")(fetchplan.TaskGroup{Frequency: "5m"}, marketfetch.PlanFetch{})
	require.Equal(t, 4, planned.FeedConcurrency, "采集计划给港股的源并发")
	require.Equal(t, 4, planned.Concurrency, "一个函数内同时处理的标的数")
	limits := &marketfetch.FeedLimits{FeedConcurrency: planned.FeedConcurrency}
	require.Equal(t, 12, threshold("stockhk", "5m", limits))
	require.Equal(t, 6, threshold("stockhk", "5m", nil), "请求没带限速时按默认并发 1，不低于候选链长度 × 尝试次数")
	// A 股 1m、5m 有两个主源，阈值与请求带不带限速无关；1d 只有一个主源。
	for frequency, want := range map[string]int{"1m": 12, "5m": 12} {
		require.Equal(t, want, threshold("stockcn", frequency, limits), frequency)
		require.Equal(t, want, threshold("stockcn", frequency, nil), frequency)
	}
	require.Equal(t, 12, threshold("stockcn", "1d", limits))
	require.Equal(t, 6, threshold("stockcn", "1d", nil))
	high := &marketfetch.FeedLimits{FeedConcurrency: 16}
	require.Equal(t, 48, threshold("stockhk", "5m", high))
	require.Equal(t, 12, threshold("stockcn", "5m", high))
}

// 一期 25 只、开头 3 次请求被对端断开：断连的 3 只在本次调用内重试后取到，其余标的不受影响，25 只全部写入。
// （阈值按候选链长度算时是 3：这 3 次断连就会让其余标的不发请求直接失败。）
func TestStockHKDisconnectsAtTheStartDoNotFailTheWholeBatch(t *testing.T) {
	const dataset = "dataset_stockhk_equity_kline_5m"
	body := []byte(`{"data":{"klines":[` +
		`"2026-11-12 14:45,20.420,20.460,20.460,20.400,212000,4330480.000",` +
		`"2026-11-12 14:50,20.460,20.420,20.460,20.420,24000,490280.000"]}}`)
	var requests atomic.Int64
	storage := &capturedStorage{}
	limits := &marketfetch.FeedLimits{FeedConcurrency: 16}
	pipeline := stockHKPipeline(t, storage, hkTime("2026-11-12 14:50:05"), limits, func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) <= 3 {
			// 不回任何内容直接断开连接，与实测里东方财富断开新建连接的表现相同。
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = w.Write(body)
	})
	require.Equal(t, 48, pipeline.Router.BreakerThreshold())
	target := hkTime("2026-11-12 14:45:00")
	targetTime := target.Format(time.RFC3339Nano)
	items := make([]domain.CollectionItem, 0, 25)
	targets := make([]domain.WriteTarget, 0, 25)
	for index := 0; index < 25; index++ {
		code := fmt.Sprintf("%05d", 800+index)
		instanceID := "i-" + code
		items = append(items, domain.CollectionItem{
			InstanceID: instanceID, SubjectID: code + ".XHKG", Provider: "eastmoney", MarketType: "equity", DataType: "kline", DatasetID: dataset, Frequency: "5m",
			TargetDataTime: targetTime, BarLimit: 1,
		})
		targets = append(targets, domain.WriteTarget{
			ID: "t-" + code, SpaceID: "stockhk", InstanceID: instanceID, TaskID: "task-1", DatasetID: dataset,
			Frequency: "5m", TargetDataTime: targetTime, SeriesIndex: uint32(index), SeriesHash: "h", ExpectedCount: 25,
		})
	}
	payload, err := pipeline.Execute(context.Background(), marketfetch.Request{
		BatchID: "disconnect", BatchKind: domain.BatchKindRealtime, RequirePeriodCommit: true, SpaceID: "stockhk", MarketID: "stockhk", InstrumentType: "equity",
		DatasetID: dataset, Frequency: "5m", MarketType: "equity", RequestID: "disconnect", Concurrency: 16, FetchLimits: limits, Items: items, Targets: targets,
	})
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status, payload.ErrorSummary)
	subjects := map[string]bool{}
	for _, row := range storage.rows {
		subjects[row.GetKey().GetTimeSeries().GetSubjectId()] = true
		require.Equal(t, "2026-11-12T06:45:00Z", row.GetKey().GetTimeSeries().GetDataTime())
	}
	require.Len(t, subjects, 25, "25 只都取到")
	require.EqualValues(t, 28, requests.Load(), "25 只各一次，加上断连的 3 次重试")
}

// 东方财富整期断开（2026-11-23 的情形）：每只在东方财富重试完后回落到腾讯分时合成的 5m，照常写入，
// 行上记来源是腾讯、route_rank=2、quality_status=fallback。
func TestStockHKFallsBackToTencentWhenEastMoneyDisconnects(t *testing.T) {
	const dataset = "dataset_stockhk_equity_kline_5m"
	var eastmoney, tencent atomic.Int64
	storage := &capturedStorage{}
	limits := &marketfetch.FeedLimits{FeedConcurrency: 4}
	pipeline := stockHKPipelineWithFallback(t, storage, hkTime("2026-11-23 10:05:06"), limits, func(w http.ResponseWriter, _ *http.Request) {
		eastmoney.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		tencent.Add(1)
		code := r.URL.Query().Get("code")
		_, _ = fmt.Fprintf(w, `{"code":0,"msg":"","data":{"%s":{"data":{"date":"20261123","data":[`+
			`"0959 10.000 1000 10000.0","1000 10.100 1100 11010.0",`+
			`"1001 10.200 1200 12030.0","1002 9.900 1300 13020.0","1003 10.000 1400 14020.0","1004 10.000 1450 14520.0","1005 10.300 1500 15035.0",`+
			`"1006 10.300 1510 15138.0"]}}}}`, code)
	})
	require.Equal(t, 12, pipeline.Router.BreakerThreshold())
	target := hkTime("2026-11-23 10:00:00")
	targetTime := target.Format(time.RFC3339Nano)
	codes := []string{"00700", "00005", "09988"}
	items := make([]domain.CollectionItem, 0, len(codes))
	targets := make([]domain.WriteTarget, 0, len(codes))
	for idx, code := range codes {
		instanceID := "i-" + code
		items = append(items, domain.CollectionItem{
			InstanceID: instanceID, SubjectID: code + ".XHKG", Provider: "eastmoney", MarketType: "equity", DataType: "kline", DatasetID: dataset, Frequency: "5m",
			TargetDataTime: targetTime, BarLimit: 1,
		})
		targets = append(targets, domain.WriteTarget{
			ID: "t-" + code, SpaceID: "stockhk", InstanceID: instanceID, TaskID: "task-1", DatasetID: dataset,
			Frequency: "5m", TargetDataTime: targetTime, SeriesIndex: uint32(idx), SeriesHash: "h", ExpectedCount: uint32(len(codes)),
		})
	}
	payload, err := pipeline.Execute(context.Background(), marketfetch.Request{
		BatchID: "fallback", BatchKind: domain.BatchKindRealtime, RequirePeriodCommit: true, SpaceID: "stockhk", MarketID: "stockhk", InstrumentType: "equity",
		DatasetID: dataset, Frequency: "5m", MarketType: "equity", RequestID: "fallback", Concurrency: 4, FetchLimits: limits, Items: items, Targets: targets,
	})
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status, payload.ErrorSummary)
	require.Len(t, storage.rows, 3)
	for _, row := range storage.rows {
		require.Equal(t, "2026-11-23T02:00:00Z", row.GetKey().GetTimeSeries().GetDataTime())
		fields := rowFields(row)
		require.Equal(t, "tencent", fields["source_provider"].GetStringValue())
		require.Equal(t, "stockhk_minute_http", fields["source_id"].GetStringValue())
		require.Equal(t, "fallback", fields["quality_status"].GetStringValue())
		require.EqualValues(t, 2, fields["route_rank"].GetIntValue())
		require.Equal(t, 10.1, fields["open"].GetDoubleValue())
		require.Equal(t, 10.3, fields["high"].GetDoubleValue())
		require.Equal(t, 9.9, fields["low"].GetDoubleValue())
		require.Equal(t, 10.3, fields["close"].GetDoubleValue())
		require.Equal(t, 400.0, fields["volume"].GetDoubleValue())
		require.Equal(t, "reported", fields["amount_quality"].GetStringValue())
	}
	require.EqualValues(t, 9, eastmoney.Load(), "每只先在东方财富试满 3 次")
	require.EqualValues(t, 3, tencent.Load())
}

// 强制补采（收市后整天重取、手工 --force）只用开高低收完整的来源：东方财富失败时分块失败、等退回重试，
// 不用腾讯的近似值覆盖已写好的行；补缺口的补采照常回落到腾讯。
func TestStockHKForcedBackfillSkipsTheApproximateFallback(t *testing.T) {
	const dataset = "dataset_stockhk_equity_kline_5m"
	minutes := `"0930 10.000 1000 10000.0","0935 10.100 1100 11010.0","0940 10.200 1200 12030.0","0941 10.200 1210 12132.0"`
	for _, completeOnly := range []bool{true, false} {
		var eastmoney, tencent atomic.Int64
		storage := &capturedStorage{}
		limits := &marketfetch.FeedLimits{FeedConcurrency: 4}
		pipeline := stockHKPipelineWithFallback(t, storage, hkTime("2026-11-23 16:15:10"), limits, func(w http.ResponseWriter, _ *http.Request) {
			eastmoney.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, func(w http.ResponseWriter, _ *http.Request) {
			tencent.Add(1)
			_, _ = fmt.Fprintf(w, `{"code":0,"msg":"","data":{"hk00700":{"data":{"date":"20261123","data":[%s]}}}}`, minutes)
		})
		from := hkTime("2026-11-23 09:30:00")
		payload, err := pipeline.Execute(context.Background(), marketfetch.Request{
			BatchID: "force", BatchKind: domain.BatchKindBackfill, SpaceID: "stockhk", MarketID: "stockhk", InstrumentType: "equity",
			DatasetID: dataset, Frequency: "5m", MarketType: "equity", RequestID: "force", Concurrency: 1, FetchLimits: limits, PlanRequest: true,
			CompleteOnly: completeOnly,
			Items: []domain.CollectionItem{{
				InstanceID: "i1", SubjectID: "00700.XHKG", Provider: "eastmoney", MarketType: "equity", DataType: "kline", DatasetID: dataset, Frequency: "5m",
				StartTime: from.Format(time.RFC3339Nano), EndTime: from.Add(10 * time.Minute).Format(time.RFC3339Nano), BarLimit: 2,
			}},
			Targets: []domain.WriteTarget{{ID: "t1", SpaceID: "stockhk", InstanceID: "i1", TaskID: "backfill", DatasetID: dataset, Frequency: "5m"}},
		})
		require.NoError(t, err)
		require.EqualValues(t, 3, eastmoney.Load())
		if completeOnly {
			require.Equal(t, "failed", payload.Status)
			require.Empty(t, storage.rows)
			require.Zero(t, tencent.Load(), "强制补采不请求备源")
			continue
		}
		require.Equal(t, "succeeded", payload.Status, payload.ErrorSummary)
		require.Len(t, storage.rows, 2)
		require.EqualValues(t, 1, tencent.Load())
	}
}

// 港股 5m 按请求装配：补缺口、补历史用通达信为主源的补采链，强制重取与实时采集用东方财富为主源的实时链；
// 两条链的路由 ID 相同，通达信只注册在补采链里，声明 60 分钟数据延迟。
func TestStockHKPipelinePicksTheChainPerRequest(t *testing.T) {
	realtime, err := NewKlinePipeline(timerHandlerStorage{}, "stockhk", marketdata.InstrumentEquity, "5m", "", nil, false)
	require.NoError(t, err)
	require.Equal(t, []string{"eastmoney", "tencent"}, realtime.CandidateChain)
	require.Equal(t, []marketfetch.RouteSource{{Provider: "eastmoney", SourceID: "stockhk_http", Weight: 1}}, realtime.PrimarySources)
	backfill, err := NewKlinePipeline(timerHandlerStorage{}, "stockhk", marketdata.InstrumentEquity, "5m", "", nil, true)
	require.NoError(t, err)
	require.Equal(t, []string{"tdx", "eastmoney", "tencent"}, backfill.CandidateChain)
	require.Equal(t, []marketfetch.RouteSource{{Provider: "tdx", SourceID: "mac_7727", Weight: 1}}, backfill.PrimarySources)
	require.Equal(t, "stockhk_equity_kline_5m", realtime.RouteID)
	require.Equal(t, realtime.RouteID, backfill.RouteID)
	spec, err := backfill.Router.NewSession().KlineSpec("tdx")
	require.NoError(t, err)
	require.Equal(t, time.Hour, spec.HistoryFor("5m").Delay)
	_, err = realtime.Router.NewSession().KlineSpec("tdx")
	require.Error(t, err, "实时链不注册通达信")
}
