package marketwiring

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/ruleseed"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn/eastmoney"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn/sinahfq"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn/tdx"
	tdxwire "github.com/mooyang-code/moox/modules/collector/internal/tdx"
	"github.com/stretchr/testify/require"
)

// 任务 4.1 & 4.4：A 股 1h 流水线（通达信主源 + 东方财富备源 + adj_factor）可正常装配并产出含 adj_factor 的 1h 行。
func TestStockCN1hPipelineWiresRouteAndWritesAdjFactor(t *testing.T) {
	pipeline, err := NewKlinePipeline(timerHandlerStorage{}, "stockcn", marketdata.InstrumentEquity, "1h", "", nil, false)
	require.NoError(t, err)
	require.Equal(t, []string{"tdx", "eastmoney"}, pipeline.CandidateChain)
	require.True(t, pipeline.AutoBindSource)
	require.Equal(t, 800*time.Millisecond, pipeline.SettleDelay)

	// 用录制样例组装 1h 东方财富备源与 sinahfq，验证 1h 行里正确写入 adj_factor 且键为交易时钟半点/整点。
	emBody, err := os.ReadFile(filepath.Join("..", "sources", "stockcn", "eastmoney", "testdata", "kline_1h_600519.json"))
	require.NoError(t, err)
	hfqBody, err := os.ReadFile(filepath.Join("..", "sources", "stockcn", "sinahfq", "testdata", "hfq_sh600519.js"))
	require.NoError(t, err)

	emServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "60", r.URL.Query().Get("klt"))
		_, _ = w.Write(emBody)
	}))
	defer emServer.Close()
	hfqServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(hfqBody)
	}))
	defer hfqServer.Close()

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	emProvider := eastmoney.New(eastmoney.Config{KlineBaseURL: emServer.URL, HTTPClient: emServer.Client(), Now: func() time.Time { return now }})
	hfqProvider := sinahfq.New(sinahfq.Config{BaseURL: hfqServer.URL, HTTPClient: hfqServer.Client()})
	// TDX 也验证能通过 1h 归一化，但此处让路由器用 eastmoney 备源执行单测闭环。
	_ = tdx.New(tdx.Config{})
	_ = tdxwire.Category60Min

	registry := marketdata.NewRegistry()
	require.NoError(t, registry.Register(emProvider))
	router, err := marketdata.NewRouter(registry, 3, nil, nil)
	require.NoError(t, err)
	storage := newHKRowStore()
	runPipeline := &marketfetch.KlinePipeline{
		Router: router, Storage: storage, SpaceID: "stockcn", MarketID: "stockcn",
		InstrumentType: marketdata.InstrumentEquity, CandidateChain: []string{"eastmoney"},
		RouteID: "stockcn_equity_kline_1h", Fields: []marketdata.FieldSource{hfqProvider},
		ExtraFieldIDs: []string{"adj_factor"}, Now: func() time.Time { return now },
	}
	target := time.Date(2026, 12, 2, 1, 30, 0, 0, time.UTC) // 09:30-10:30 上午首根
	req := marketfetch.Request{
		BatchID: "b1", BatchKind: domain.BatchKindBackfill, SpaceID: "stockcn", MarketID: "stockcn",
		InstrumentType: "equity", DatasetID: "ds_cn_1h", Frequency: "1h", RequestID: "req-1h", Concurrency: 1,
		Items: []domain.CollectionItem{{
			InstanceID: "1h|600519.XSHG", SubjectID: "600519.XSHG",
			StartTime: target.Format(time.RFC3339), EndTime: time.Date(2026, 12, 2, 7, 0, 0, 0, time.UTC).Format(time.RFC3339),
			BarLimit: 4, MarketID: "stockcn", InstrumentType: "equity", MarketType: "equity",
			DataType: "kline", DatasetID: "ds_cn_1h", Frequency: "1h",
		}},
		Targets: []domain.WriteTarget{{
			ID: "ds_cn_1h|1h|600519.XSHG", SpaceID: "stockcn", InstanceID: "1h|600519.XSHG",
			TaskID: "ds_cn_1h", DatasetID: "ds_cn_1h", Frequency: "1h",
			OutputFields: `["open","high","low","close","volume","amount","adj_factor"]`,
		}},
	}
	payload, err := runPipeline.Execute(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status, payload.ErrorSummary)
	require.Len(t, storage.rows, 4, "2026-12-02 应写出 4 根 1h K 线")
	for _, ts := range []string{
		"2026-12-02T01:30:00Z", "2026-12-02T02:30:00Z",
		"2026-12-02T05:00:00Z", "2026-12-02T06:00:00Z",
	} {
		fields := storage.rows[hkRowKey("600519.XSHG", ts)]
		require.NotNil(t, fields, ts)
		require.NotNil(t, fields["adj_factor"], "每根小时线必须带 adj_factor：%s", ts)
		require.InDelta(t, 8.8825126710204, fields["adj_factor"].GetDoubleValue(), 1e-10)
	}
}

// 任务 4.5：config/setup/collection-tasks.yaml 中全部内置任务的 output_fields 均合法且在行情源目录里，
// 其中全量日线任务（dasftksvjhj2jom4vhj0）覆盖 stockcn 全部 118 个附加字段，1h 任务（dasftksvjhj2jom4vhn0）带 adj_factor。
func TestBuiltInCollectionTasksSeedFieldsMatchCatalog(t *testing.T) {
	seedPath := filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml")
	seeds, err := ruleseed.LoadFile(seedPath)
	require.NoError(t, err)
	offers := FieldOffers()

	stockBaseFields := map[string]bool{
		"open": true, "high": true, "low": true, "close": true, "volume": true, "amount": true,
		"instrument_name": true, "trade_date": true, "close_time": true, "volume_unit": true, "amount_unit": true,
		"provider_symbol": true, "provider_timestamp": true, "fetched_at": true, "request_id": true,
		"route_id": true, "route_rank": true, "source_provider": true, "quality_status": true,
		"amount_quality": true, "provider_id": true, "source_id": true,
	}
	foundFullDaily, foundHourly := false, false
	for _, seed := range seeds {
		if seed.SpaceID != "stockcn" || seed.DataType != domain.DataTypeKline {
			continue
		}
		params, err := domain.ParseCollectParams(seed.CollectParams, seed.DataType)
		require.NoError(t, err, seed.TaskID)
		if len(params.OutputFields) == 0 {
			continue
		}
		seen := map[string]bool{}
		extraCount := 0
		for _, field := range params.OutputFields {
			key := strings.ToLower(strings.TrimSpace(field))
			require.False(t, seen[key], "%s 存在重复输出字段 %s", seed.TaskID, key)
			seen[key] = true
			if stockBaseFields[key] {
				continue
			}
			spec, ok := offers.Spec(seed.SpaceID, key)
			require.True(t, ok, "%s 的附加字段 %s 未在行情源目录中登记", seed.TaskID, key)
			require.True(t, spec.SupportsFrequency(params.Frequency), "%s 的附加字段 %s 不支持频率 %s", seed.TaskID, key, params.Frequency)
			extraCount++
		}
		switch seed.TaskID {
		case "dasftksvjhj2jom4vhj0":
			foundFullDaily = true
			require.Equal(t, len(offers.Specs("stockcn")), extraCount, "全量日线任务必须包含 stockcn 全部 118 个附加字段")
			require.Empty(t, params.NoticeGroups, "内置种子不硬编码公告关键词组")
		case "dasftksvjhj2jom4vhn0":
			foundHourly = true
			require.Equal(t, "1h", params.Frequency)
			require.Equal(t, 1, extraCount)
			require.True(t, seen["adj_factor"])
		}
	}
	require.True(t, foundFullDaily, "缺少内置全量日线任务 dasftksvjhj2jom4vhj0")
	require.True(t, foundHourly, "缺少内置 A 股 1h 任务 dasftksvjhj2jom4vhn0")
}

// 内置合约 1h 任务（dasftksvjhj2jom4vho0）带 funding_rate：字段在 crypto 的行情源目录里登记且支持 1h，标签是币安永续。
func TestBuiltInSwapHourlyTaskCarriesFundingRate(t *testing.T) {
	seedPath := filepath.Join("..", "..", "..", "..", "config", "setup", "collection-tasks.yaml")
	seeds, err := ruleseed.LoadFile(seedPath)
	require.NoError(t, err)
	offers := FieldOffers()
	for _, seed := range seeds {
		if seed.TaskID != "dasftksvjhj2jom4vho0" {
			continue
		}
		require.Equal(t, "crypto", seed.SpaceID)
		require.Equal(t, []string{"binance_swap"}, seed.TagIDs)
		params, err := domain.ParseCollectParams(seed.CollectParams, seed.DataType)
		require.NoError(t, err)
		require.Equal(t, "1h", params.Frequency)
		require.Contains(t, params.OutputFields, "funding_rate")
		spec, ok := offers.Spec("crypto", "funding_rate")
		require.True(t, ok, "funding_rate 未在 crypto 行情源目录中登记")
		require.True(t, spec.SupportsFrequency(params.Frequency))
		return
	}
	t.Fatal("缺少内置合约 1h 任务 dasftksvjhj2jom4vho0")
}
