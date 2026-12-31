package marketfetch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

// datasetStorage 按数据集记下写入的行。
type datasetStorage struct {
	mu   sync.Mutex
	rows map[string][]*storagepb.Row
}

func (s *datasetStorage) UpsertFields(_ context.Context, rows []*storagepb.Row) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[string][]*storagepb.Row{}
	}
	for _, row := range rows {
		s.rows[row.GetKey().GetDatasetId()] = append(s.rows[row.GetKey().GetDatasetId()], row)
	}
	return nil
}

func (s *datasetStorage) CommitTimeSeriesBatch(ctx context.Context, _ *storagepb.DatasetPeriodExpectation, rows []*storagepb.TimeSeriesBatchRow) error {
	upserts := make([]*storagepb.Row, 0, len(rows))
	for _, row := range rows {
		upserts = append(upserts, row.GetRow())
	}
	return s.UpsertFields(ctx, upserts)
}

var fundingBarBase = time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)

func swapHourBars(count int) []marketdata.NormalizedKline {
	bars := make([]marketdata.NormalizedKline, 0, count)
	for index := 0; index < count; index++ {
		start := fundingBarBase.Add(time.Duration(index) * time.Hour)
		bars = append(bars, marketdata.NormalizedKline{SubjectID: "BTC-USDT", ProviderID: "binance", SourceID: "swap_http", ProviderSymbol: "BTCUSDT", Frequency: "1h",
			BarStart: start, BarEnd: start.Add(time.Hour), Open: 100, High: 110, Low: 90, Close: 105, Volume: 12, Amount: 1234,
			ProviderTimestamp: start.Add(time.Hour), FetchedAt: start.Add(2 * time.Hour), RequestID: "funding"})
	}
	return bars
}

// fundingFieldSource 把资金费率缓存接成附加字段来源（生产里由币安永续适配器担任）。
type fundingFieldSource struct{ *FundingCache }

func (fundingFieldSource) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{ID: "binance", SourceID: "swap_http"}
}
func (fundingFieldSource) FieldSpecs() []marketdata.FieldSpec { return FundingFieldSpecs() }

func fundingPipeline(t *testing.T, bars []marketdata.NormalizedKline, funding *FundingCache, storage Storage) *KlinePipeline {
	t.Helper()
	var fields []marketdata.FieldSource
	if funding != nil {
		fields = []marketdata.FieldSource{fundingFieldSource{funding}}
	}
	now := fundingBarBase.Add(24 * time.Hour)
	registry := marketdata.NewRegistry()
	require.NoError(t, registry.Register(pipelineProvider{id: "binance", sourceID: "swap_http", rows: bars}))
	router, err := marketdata.NewRouter(registry, 1, pipelineClock{now}, func(time.Duration) {})
	require.NoError(t, err)
	return &KlinePipeline{Router: router, Storage: storage, CandidateChain: []string{"binance"}, SpaceID: "crypto", MarketID: "crypto",
		InstrumentType: marketdata.InstrumentSwap, SourceID: "swap_http", Now: func() time.Time { return now }, Fields: fields, ExtraFieldIDs: []string{domain.FieldFundingRate}}
}

// 补采两个目标：选了资金费率的目标写入每根的区间和，另一个目标不出现这一列。
func fundingBackfillRequest(kind domain.BatchKind) Request {
	item := domain.CollectionItem{InstanceID: "i1", SubjectID: "BTC-USDT", Provider: "binance", SourceID: "swap_http", MarketType: "swap", DataType: "kline",
		DatasetID: "with_funding", Frequency: "1h", StartTime: fundingBarBase.Format(time.RFC3339), EndTime: fundingBarBase.Add(3 * time.Hour).Format(time.RFC3339), BarLimit: 3}
	return Request{BatchID: "funding-batch", BatchKind: kind, SpaceID: "crypto", DatasetID: "with_funding", Frequency: "1h", Provider: "binance", SourceID: "swap_http", MarketType: "swap",
		Items: []domain.CollectionItem{item},
		Targets: []domain.WriteTarget{
			{ID: "t-funding", SpaceID: "crypto", InstanceID: "i1", TaskID: "t1", DatasetID: "with_funding", Frequency: "1h", OutputFields: `["close","funding_rate"]`},
			{ID: "t-plain", SpaceID: "crypto", InstanceID: "i1", TaskID: "t2", DatasetID: "plain", Frequency: "1h", OutputFields: `["close"]`},
		}}
}

func fundingRealtimeRequest(target time.Time) Request {
	req := fundingBackfillRequest(domain.BatchKindRealtime)
	req.RequirePeriodCommit = true
	req.Items[0].StartTime = ""
	req.Items[0].EndTime = ""
	req.Items[0].BarLimit = 1
	req.Items[0].TargetDataTime = target.Format(time.RFC3339)
	for i := range req.Targets {
		req.Targets[i].TargetDataTime = req.Items[0].TargetDataTime
		req.Targets[i].SeriesHash = "h"
		req.Targets[i].ExpectedCount = 1
	}
	return req
}

func fundingValues(rows []*storagepb.Row) []float64 {
	var values []float64
	for _, row := range rows {
		if value := findField(row, domain.FieldFundingRate); value != nil {
			values = append(values, value.GetDoubleValue())
		}
	}
	return values
}

// 一根内 0、1、2 次结算；结算晚 1 毫秒仍归本根；下一根开盘时刻的结算不算进上一根。
func TestKlinePipelineBackfillFillsFundingRatePerBar(t *testing.T) {
	source := &fakeFundingSource{rates: []marketdata.FundingRate{
		fundingAt("BTCUSDT", fundingBarBase.Add(time.Hour+time.Millisecond), 0.0001),
		fundingAt("BTCUSDT", fundingBarBase.Add(2*time.Hour), 0.0001),
		fundingAt("BTCUSDT", fundingBarBase.Add(3*time.Hour-time.Millisecond), 0.0002),
		fundingAt("BTCUSDT", fundingBarBase.Add(3*time.Hour), 0.0009),
		fundingAt("ETHUSDT", fundingBarBase.Add(time.Hour), 0.0005),
	}}
	storage := &datasetStorage{}
	pipeline := fundingPipeline(t, swapHourBars(3), NewFundingCache(source, nil), storage)
	payload, err := pipeline.Execute(context.Background(), fundingBackfillRequest(domain.BatchKindBackfill))
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	values := fundingValues(storage.rows["with_funding"])
	require.Len(t, values, 3)
	require.Equal(t, 0.0, values[0])
	require.Equal(t, 0.0001, values[1])
	require.InDelta(t, 0.0003, values[2], 1e-12)
	require.Len(t, storage.rows["plain"], 3)
	require.Empty(t, fundingValues(storage.rows["plain"]), "没选这一列的目标不写资金费率")
	queries := source.queried()
	require.Len(t, queries, 1)
	require.Equal(t, fundingQuery{symbol: "BTCUSDT", start: fundingBarBase, end: fundingBarBase.Add(3 * time.Hour)}, queries[0], "补采按合约查本块区间，补采优先级")
}

// 取不到资金费：只让选了这一列的目标失败，错误归为可重试的 provider_error；另一个目标照常写入。
func TestKlinePipelineFundingFailureFailsOnlyFundingTarget(t *testing.T) {
	source := &fakeFundingSource{failures: 1}
	storage := &datasetStorage{}
	pipeline := fundingPipeline(t, swapHourBars(3), NewFundingCache(source, nil), storage)
	payload, err := pipeline.Execute(context.Background(), fundingBackfillRequest(domain.BatchKindBackfill))
	require.NoError(t, err)
	require.Len(t, payload.Items, 1)
	require.Equal(t, string(domain.ItemOutcomeProviderError), payload.Items[0].Outcome)
	require.Equal(t, "funding_rate", payload.Items[0].ErrorType)
	require.Equal(t, int32(1), payload.RetryCount, "可以重试")
	require.Empty(t, storage.rows["with_funding"])
	require.Len(t, storage.rows["plain"], 3)
}

// 实时批次读进程缓存：缺的小时槽按全市场查询补取，走实时优先级。
func TestKlinePipelineRealtimeReadsFundingCache(t *testing.T) {
	source := &fakeFundingSource{rates: []marketdata.FundingRate{fundingAt("BTCUSDT", fundingBarBase.Add(2*time.Hour), 0.0004)}}
	storage := &datasetStorage{}
	bars := swapHourBars(3)[2:]
	pipeline := fundingPipeline(t, bars, NewFundingCache(source, nil), storage)
	req := fundingRealtimeRequest(bars[0].BarStart)
	payload, err := pipeline.Execute(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	require.Equal(t, []float64{0.0004}, fundingValues(storage.rows["with_funding"]))
	queries := source.queried()
	require.Len(t, queries, 1)
	require.Empty(t, queries[0].symbol)
	require.True(t, queries[0].realtime)
}

type blockingFundingSource struct{}

func (blockingFundingSource) FundingRates(ctx context.Context, _ string, _, _ time.Time) ([]marketdata.FundingRate, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// 实时批次等缓存有一个早于批次截止的上限：等不到只判选了资金费率的目标失败，另一个目标照常写入。
func TestKlinePipelineRealtimeFundingWaitIsBoundedBeforeDeadline(t *testing.T) {
	storage := &datasetStorage{}
	bars := swapHourBars(1)
	pipeline := fundingPipeline(t, bars, NewFundingCache(blockingFundingSource{}, nil), storage)
	req := fundingRealtimeRequest(bars[0].BarStart)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	payload, err := pipeline.Execute(ctx, req)
	require.NoError(t, err)
	require.Less(t, time.Since(started), 900*time.Millisecond, "在批次截止前就停止等待")
	require.Equal(t, string(domain.ItemOutcomeProviderError), payload.Items[0].Outcome)
	require.Empty(t, storage.rows["with_funding"])
	require.Len(t, storage.rows["plain"], 1)
}

// 写入目标选了资金费率，而行情源没有这项能力：配置错误，不重试。
func TestKlinePipelineFundingWithoutCapabilityIsInvalid(t *testing.T) {
	storage := &datasetStorage{}
	pipeline := fundingPipeline(t, swapHourBars(1), nil, storage)
	req := fundingBackfillRequest(domain.BatchKindBackfill)
	req.Targets = req.Targets[:1]
	payload, err := pipeline.Execute(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, string(domain.ItemOutcomeInvalid), payload.Items[0].Outcome)
	require.Empty(t, storage.rows)
}

// 输出字段为空（默认字段）时不包含资金费率，选中时才保留。
func TestSelectOutputFieldsKeepsFundingRateOnlyWhenSelected(t *testing.T) {
	fields := []*storagepb.FieldValue{doubleValue("close", 1), doubleValue(domain.FieldFundingRate, 0.0001)}
	extra := map[string]marketdata.FieldValue{domain.FieldFundingRate: marketdata.DoubleField(0.0001)}
	require.Len(t, selectOutputFields(fields, nil, extra), 1)
	require.Equal(t, "close", selectOutputFields(fields, nil, extra)[0].GetFieldId())
	require.Len(t, selectOutputFields(fields, []string{"close", domain.FieldFundingRate}, extra), 2)
	plain := []*storagepb.FieldValue{doubleValue("close", 1)}
	require.Same(t, plain[0], selectOutputFields(plain, nil, nil)[0])
}

// 计划里数据集选的资金费率要原样进到计划构造的请求里，执行端才知道要取这一列。
// 任务选的字段进到计划这一步，由控制面（fetchplan）的 TestDesiredPlanCarriesFundingRateIntoRequests 验证。
func TestPlanCarriesFundingRateIntoRequests(t *testing.T) {
	plan := testPlan()
	plan.Datasets[2].OutputFields = []string{"close", domain.FieldFundingRate}
	period := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	planned, ok, err := plan.buildFrequencyRequest("crypto", "f", "r", "1h", marketdata.FrequencyHour, period)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEmpty(t, planned.Request.Items)
	for _, item := range planned.Request.Items {
		require.Contains(t, selectedOutputFields(planned.Request, item), domain.FieldFundingRate)
	}
}

// 推送的周期提交：数据集选了资金费率时写入这一列；有一根缺值就整批报错，不能写出缺列的行。
func TestPeriodRowsWritesFundingRateAndRejectsMissingValue(t *testing.T) {
	period := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	plan := swapTestPlan(period)
	plan.Datasets[0].OutputFields = []string{"close", domain.FieldFundingRate}
	committer := NewKlineCommitter(&capturingPeriodStorage{}, plan.Market)
	btc := testSwapBar("BTC-USDT", "", period, 1)
	btc.Extra = map[string]marketdata.FieldValue{domain.FieldFundingRate: marketdata.DoubleField(0.0001)}
	eth := testSwapBar("ETH-USDT", "", period, 2)
	eth.Extra = map[string]marketdata.FieldValue{domain.FieldFundingRate: marketdata.DoubleField(0)}
	batch := KlineBatch{SpaceID: "crypto", BatchID: "b", Market: plan.Market, Dataset: plan.Datasets[0], Period: period, Bars: []marketdata.NormalizedKline{btc, eth}}
	_, rows, _, err := committer.periodRows(batch)
	require.NoError(t, err)
	require.Equal(t, []float64{0.0001, 0}, fundingValues(rows))

	eth.Extra = nil
	batch.Bars = []marketdata.NormalizedKline{btc, eth}
	_, _, _, err = committer.periodRows(batch)
	require.ErrorContains(t, err, "缺资金费率")

	// 不选这一列时，即使 K 线带了值也不写。
	plan.Datasets[0].OutputFields = nil
	batch.Dataset = plan.Datasets[0]
	_, rows, _, err = committer.periodRows(batch)
	require.NoError(t, err)
	require.Empty(t, fundingValues(rows))
}

// 推送的周期提交：数据集选了 funding_count 时写入整型列，缺失时整批报错。
func TestPeriodRowsWritesFundingCountAndRejectsMissingValue(t *testing.T) {
	period := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	plan := swapTestPlan(period)
	plan.Datasets[0].OutputFields = []string{"close", domain.FieldFundingCount}
	committer := NewKlineCommitter(&capturingPeriodStorage{}, plan.Market)
	btc := testSwapBar("BTC-USDT", "", period, 1)
	btc.Extra = map[string]marketdata.FieldValue{domain.FieldFundingCount: marketdata.IntField(1)}
	eth := testSwapBar("ETH-USDT", "", period, 2)
	eth.Extra = map[string]marketdata.FieldValue{domain.FieldFundingCount: marketdata.IntField(0)}
	batch := KlineBatch{SpaceID: "crypto", BatchID: "b", Market: plan.Market, Dataset: plan.Datasets[0], Period: period, Bars: []marketdata.NormalizedKline{btc, eth}}
	_, rows, _, err := committer.periodRows(batch)
	require.NoError(t, err)
	var counts []int64
	for _, row := range rows {
		for _, f := range row.GetFields() {
			if f.GetFieldId() == domain.FieldFundingCount {
				counts = append(counts, f.GetValue().GetIntValue())
			}
		}
	}
	require.Equal(t, []int64{1, 0}, counts)

	eth.Extra = nil
	batch.Bars = []marketdata.NormalizedKline{btc, eth}
	_, _, _, err = committer.periodRows(batch)
	require.ErrorContains(t, err, "缺资金费结算次数")
}

func TestFundingFailureClassification(t *testing.T) {
	item := domain.CollectionItem{SubjectID: "BTC-USDT"}
	require.Equal(t, domain.ItemOutcomeProviderError, fieldFailure(item, domain.FieldFundingRate, context.DeadlineExceeded).Outcome, "等待超时也归为 provider_error")
	require.Equal(t, domain.ItemOutcomeProviderError, fieldFailure(item, domain.FieldFundingRate, errors.New("x")).Outcome)
	require.Equal(t, domain.ItemOutcomeInvalid, fieldFailure(item, domain.FieldFundingRate, errFieldUnsupported).Outcome)
}

// swapMultiFreqProvider 扩展测试用的币安源频率，以覆盖 5m/15m/30m/1h/1d 资金费率管线。
type swapMultiFreqProvider struct{ pipelineProvider }

func (p swapMultiFreqProvider) KlineSpec() marketdata.KlineSpec {
	spec := p.pipelineProvider.KlineSpec()
	spec.Frequencies = []string{"1m", "5m", "15m", "30m", "1h", "1d"}
	return spec
}

func fundingMultiFreqPipeline(t *testing.T, bars []marketdata.NormalizedKline, funding *FundingCache, storage Storage) *KlinePipeline {
	t.Helper()
	now := fundingBarBase.Add(24 * time.Hour)
	registry := marketdata.NewRegistry()
	require.NoError(t, registry.Register(swapMultiFreqProvider{pipelineProvider{id: "binance", sourceID: "swap_http", rows: bars}}))
	router, err := marketdata.NewRouter(registry, 1, pipelineClock{now}, func(time.Duration) {})
	require.NoError(t, err)
	return &KlinePipeline{Router: router, Storage: storage, CandidateChain: []string{"binance"}, SpaceID: "crypto", MarketID: "crypto",
		InstrumentType: marketdata.InstrumentSwap, SourceID: "swap_http", Now: func() time.Time { return now },
		Fields: []marketdata.FieldSource{fundingFieldSource{funding}}, ExtraFieldIDs: []string{domain.FieldFundingRate}}
}

func swap15mBars(base time.Time, count int) []marketdata.NormalizedKline {
	bars := make([]marketdata.NormalizedKline, 0, count)
	for index := 0; index < count; index++ {
		start := base.Add(time.Duration(index) * 15 * time.Minute)
		bars = append(bars, marketdata.NormalizedKline{SubjectID: "BTC-USDT", ProviderID: "binance", SourceID: "swap_http", ProviderSymbol: "BTCUSDT", Frequency: "15m",
			BarStart: start, BarEnd: start.Add(15 * time.Minute), Open: 100, High: 110, Low: 90, Close: 105, Volume: 12, Amount: 1234,
			ProviderTimestamp: start.Add(15 * time.Minute), FetchedAt: start.Add(time.Hour), RequestID: "funding-15m"})
	}
	return bars
}

// 15m 直采与补采带资金费率：08:00 那根写入结算值（含晚几毫秒结算），08:15/08:30/08:45 写 0；
// 实时拉取 08:15 那根不查询小时槽，直接写 0。
func TestKlinePipeline15mFundingBackfillAndRealtimeMatch(t *testing.T) {
	h8 := fundingBarBase.Add(8 * time.Hour)
	bars := swap15mBars(h8, 4)
	source := &fakeFundingSource{rates: []marketdata.FundingRate{
		fundingAt("BTCUSDT", h8.Add(3*time.Millisecond), 0.0002),
		fundingAt("BTCUSDT", h8.Add(time.Hour), 0.0009), // 09:00 下一小时，不应计入
	}}

	// 补采 15m 整小时 4 根。
	bfStorage := &datasetStorage{}
	bfPipeline := fundingMultiFreqPipeline(t, bars, NewFundingCache(source, nil), bfStorage)
	bfReq := fundingBackfillRequest(domain.BatchKindBackfill)
	bfReq.Frequency = "15m"
	bfReq.Items[0].Frequency = "15m"
	bfReq.Items[0].StartTime = h8.Format(time.RFC3339)
	bfReq.Items[0].EndTime = h8.Add(time.Hour).Format(time.RFC3339)
	bfReq.Items[0].BarLimit = 4
	for i := range bfReq.Targets {
		bfReq.Targets[i].Frequency = "15m"
	}
	payload, err := bfPipeline.Execute(context.Background(), bfReq)
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	require.Equal(t, []float64{0.0002, 0, 0, 0}, fundingValues(bfStorage.rows["with_funding"]))

	// 实时 15m 逐根执行：08:00 查缓存得 0.0002；08:15/08:30/08:45 直接写 0 且不再查源。
	rtSource := &fakeFundingSource{rates: source.rates}
	rtCache := NewFundingCache(rtSource, nil)
	var rtGot []float64
	for index, bar := range bars {
		rtStorage := &datasetStorage{}
		rtPipeline := fundingMultiFreqPipeline(t, []marketdata.NormalizedKline{bar}, rtCache, rtStorage)
		rtReq := fundingRealtimeRequest(bar.BarStart)
		rtReq.Frequency = "15m"
		rtReq.Items[0].Frequency = "15m"
		for i := range rtReq.Targets {
			rtReq.Targets[i].Frequency = "15m"
		}
		res, execErr := rtPipeline.Execute(context.Background(), rtReq)
		require.NoError(t, execErr)
		require.Equal(t, "succeeded", res.Status)
		vals := fundingValues(rtStorage.rows["with_funding"])
		require.Len(t, vals, 1, "bar %d", index)
		rtGot = append(rtGot, vals[0])
	}
	require.Equal(t, []float64{0.0002, 0, 0, 0}, rtGot)
	require.Len(t, rtSource.queried(), 1, "只有 08:00 整点那根需要查询 08:00 小时槽")
}
