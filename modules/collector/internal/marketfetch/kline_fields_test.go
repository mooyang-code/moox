package marketfetch

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

// fakeFieldSource 是只提供附加字段的假来源：values 给出每根的值，err 非空时取数失败；记下每次请求。
type fakeFieldSource struct {
	id     string
	specs  []marketdata.FieldSpec
	values func(marketdata.FieldRequest) map[time.Time]map[string]marketdata.FieldValue
	err    error

	mu       sync.Mutex
	requests []marketdata.FieldRequest
}

func (s *fakeFieldSource) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{ID: s.id}
}
func (s *fakeFieldSource) FieldSpecs() []marketdata.FieldSpec { return s.specs }
func (s *fakeFieldSource) FetchFields(_ context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	return s.values(req), nil
}
func (s *fakeFieldSource) requested() []marketdata.FieldRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]marketdata.FieldRequest(nil), s.requests...)
}

// everyHour 给 [Start, End) 内每个整点的根都返回 value(第几根)。
func everyHour(fieldID string, value func(index int) marketdata.FieldValue) func(marketdata.FieldRequest) map[time.Time]map[string]marketdata.FieldValue {
	return func(req marketdata.FieldRequest) map[time.Time]map[string]marketdata.FieldValue {
		out := map[time.Time]map[string]marketdata.FieldValue{}
		for index, at := 0, req.Start; at.Before(req.End); index, at = index+1, at.Add(time.Hour) {
			out[at] = map[string]marketdata.FieldValue{fieldID: value(index)}
		}
		return out
	}
}

func adjSource() *fakeFieldSource {
	return &fakeFieldSource{id: "fake_adj", specs: []marketdata.FieldSpec{{ID: "adj_factor", Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1h"}}},
		values: everyHour("adj_factor", func(index int) marketdata.FieldValue { return marketdata.DoubleField(1.5 + float64(index)) })}
}

func industrySource() *fakeFieldSource {
	return &fakeFieldSource{id: "fake_industry", specs: []marketdata.FieldSpec{{ID: "sw_l1", Type: marketdata.FieldTypeInt, Fill: "prev", Frequencies: []string{"1h"}}},
		values: everyHour("sw_l1", func(int) marketdata.FieldValue { return marketdata.IntField(480000) })}
}

// fieldsRequest 是一次补采：每个写入目标各选各的输出字段。
func fieldsRequest(targets map[string]string) Request {
	req := fundingBackfillRequest(domain.BatchKindBackfill)
	req.Targets = nil
	for datasetID, fields := range targets {
		req.Targets = append(req.Targets, domain.WriteTarget{ID: "t-" + datasetID, InstanceID: "i1", DatasetID: datasetID, OutputFields: fields})
	}
	return req
}

func fieldsPipeline(t *testing.T, storage Storage, sources ...marketdata.FieldSource) *KlinePipeline {
	t.Helper()
	pipeline := fundingPipeline(t, swapHourBars(3), nil, storage)
	pipeline.Fields = sources
	pipeline.ExtraFieldIDs = []string{"adj_factor", "sw_l1"}
	return pipeline
}

// 两个来源各出各的字段：选了的目标写入每根的值，没选的目标不出现这些列；每个来源只被问到自己的字段，区间是本块的覆盖范围。
func TestKlinePipelineFillsFieldsFromTwoSources(t *testing.T) {
	adj, industry := adjSource(), industrySource()
	storage := &datasetStorage{}
	payload, err := fieldsPipeline(t, storage, adj, industry).Execute(context.Background(), fieldsRequest(map[string]string{
		"all": `["close","adj_factor","sw_l1"]`, "plain": `["close"]`,
	}))
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	require.Len(t, storage.rows["all"], 3)
	for index, row := range storage.rows["all"] {
		require.Equal(t, 1.5+float64(index), findField(row, "adj_factor").GetDoubleValue())
		require.Equal(t, int64(480000), findField(row, "sw_l1").GetIntValue())
	}
	require.Len(t, storage.rows["plain"], 3)
	for _, row := range storage.rows["plain"] {
		require.Len(t, row.GetFields(), 1, "没选附加字段的目标只有 close")
	}
	requests := adj.requested()
	require.Len(t, requests, 1)
	require.Equal(t, []string{"adj_factor"}, requests[0].Fields)
	require.Equal(t, fundingBarBase, requests[0].Start)
	require.Equal(t, fundingBarBase.Add(3*time.Hour), requests[0].End)
	require.Equal(t, "BTCUSDT", requests[0].ProviderSymbol)
	require.False(t, requests[0].Realtime)
	require.Equal(t, []string{"sw_l1"}, industry.requested()[0].Fields)
}

// 一个来源报错：只有选了它的字段的目标失败，错误归为可重试的 provider_error；选了另一个来源的目标和没选的目标照常写。
func TestKlinePipelineFieldSourceErrorFailsOnlyTargetsThatSelectedIt(t *testing.T) {
	adj, industry := adjSource(), industrySource()
	adj.err = errors.New("上游暂时不可用")
	storage := &datasetStorage{}
	payload, err := fieldsPipeline(t, storage, adj, industry).Execute(context.Background(), fieldsRequest(map[string]string{
		"with_adj": `["close","adj_factor"]`, "with_industry": `["close","sw_l1"]`, "plain": `["close"]`,
	}))
	require.NoError(t, err)
	require.Len(t, payload.Items, 1)
	require.Equal(t, string(domain.ItemOutcomeProviderError), payload.Items[0].Outcome)
	require.Equal(t, "adj_factor", payload.Items[0].ErrorType)
	require.Equal(t, int32(1), payload.RetryCount, "可以重试")
	require.Empty(t, storage.rows["with_adj"])
	require.Len(t, storage.rows["with_industry"], 3)
	require.NotNil(t, findField(storage.rows["with_industry"][0], "sw_l1"))
	require.Len(t, storage.rows["plain"], 3)
}

// 来源正常返回但某根没有值：照常写行，这一列留空，不算失败。
func TestKlinePipelineWritesRowWhenFieldHasNoValue(t *testing.T) {
	adj, industry := adjSource(), industrySource()
	adj.values = func(req marketdata.FieldRequest) map[time.Time]map[string]marketdata.FieldValue {
		return map[time.Time]map[string]marketdata.FieldValue{req.Start: {"adj_factor": marketdata.DoubleField(2)}}
	}
	industry.values = func(marketdata.FieldRequest) map[time.Time]map[string]marketdata.FieldValue { return nil }
	storage := &datasetStorage{}
	payload, err := fieldsPipeline(t, storage, adj, industry).Execute(context.Background(), fieldsRequest(map[string]string{"all": `["close","adj_factor","sw_l1"]`}))
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	rows := storage.rows["all"]
	require.Len(t, rows, 3)
	require.Equal(t, 2.0, findField(rows[0], "adj_factor").GetDoubleValue())
	require.Nil(t, findField(rows[1], "adj_factor"), "没有值的根这一列为空")
	require.Nil(t, findField(rows[2], "adj_factor"))
	for _, row := range rows {
		require.NotNil(t, findField(row, "close"))
		require.Nil(t, findField(row, "sw_l1"))
	}
}

// 没有目标选附加字段时不取数。
func TestKlinePipelineSkipsFieldSourcesWhenNotSelected(t *testing.T) {
	adj, industry := adjSource(), industrySource()
	storage := &datasetStorage{}
	payload, err := fieldsPipeline(t, storage, adj, industry).Execute(context.Background(), fieldsRequest(map[string]string{"plain": `["close"]`, "default": ""}))
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	require.Empty(t, adj.requested())
	require.Empty(t, industry.requested())
	require.Len(t, storage.rows["plain"], 3)
}

// 区间不完整（没给结束时间）时等 K 线取完，按它们覆盖的范围取附加字段。
func TestKlinePipelineFetchesFieldsAfterKlinesWhenRangeUnknown(t *testing.T) {
	adj := adjSource()
	storage := &datasetStorage{}
	req := fieldsRequest(map[string]string{"all": `["close","adj_factor"]`})
	req.Items[0].EndTime = ""
	payload, err := fieldsPipeline(t, storage, adj).Execute(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	requests := adj.requested()
	require.Len(t, requests, 1)
	require.Equal(t, fundingBarBase, requests[0].Start)
	require.Equal(t, fundingBarBase.Add(3*time.Hour), requests[0].End)
	require.Len(t, storage.rows["all"], 3)
}

// A 股专用的行与通用的行都输出附加字段，按字段名排序，整数与浮点各用各的类型。
func TestKlineRowsCarryExtraFields(t *testing.T) {
	extra := map[string]marketdata.FieldValue{"sw_l1": marketdata.IntField(480000), "adj_factor": marketdata.DoubleField(7.5)}
	assertExtra := func(row *storagepb.Row) {
		fields := row.GetFields()
		require.Equal(t, "adj_factor", fields[len(fields)-2].GetFieldId())
		require.Equal(t, 7.5, fields[len(fields)-2].GetValue().GetDoubleValue())
		require.Equal(t, "sw_l1", fields[len(fields)-1].GetFieldId())
		require.Equal(t, int64(480000), fields[len(fields)-1].GetValue().GetIntValue())
	}
	crypto := swapHourBars(1)[0]
	crypto.Extra = extra
	row, err := (&KlineCommitter{MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap}).rowFor(crypto, Request{SpaceID: "crypto", DatasetID: "bars", Frequency: "1h", MarketType: "swap"}, "route", 1)
	require.NoError(t, err)
	assertExtra(row)

	start := time.Date(2026, 11, 10, 1, 30, 0, 0, time.UTC)
	stock := marketdata.NormalizedKline{SubjectID: "600519.XSHG", ProviderID: "tdx", ProviderSymbol: "sh600519", Frequency: "5m",
		BarStart: start, BarEnd: start.Add(5 * time.Minute), Open: 10, High: 11, Low: 9, Close: 10.5, Volume: 100, Amount: 1050,
		ProviderTimestamp: start.Add(5 * time.Minute), FetchedAt: start.Add(6 * time.Minute), RequestID: "r", Extra: extra}
	row, err = stockKlineRow(stock, "bars", "route", 1, "贵州茅台")
	require.NoError(t, err)
	assertExtra(row)
}

// 资金费率：区间里放不下完整一根时报错，不能当成“没有值”写成空列。
func TestFundingFetchFieldsRejectsBarOutsideQueriedRange(t *testing.T) {
	cache := NewFundingCache(&fakeFundingSource{}, nil)
	req := marketdata.FieldRequest{ProviderSymbol: "BTCUSDT", Frequency: "1h", Start: fundingBarBase, End: fundingBarBase.Add(90 * time.Minute)}
	_, err := cache.FetchFields(context.Background(), req)
	require.ErrorContains(t, err, "超出资金费率查询区间")

	req.End = fundingBarBase.Add(2 * time.Hour)
	values, err := cache.FetchFields(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, values, 2)
	require.Equal(t, marketdata.DoubleField(0), values[fundingBarBase][domain.FieldFundingRate], "本根没有结算写 0")
}

// 字段来源的运行参数按提供方 ID 从数据源配置文件加载，不要求它出现在路由里；没有配置文件的来源用默认值。
func TestLoadSourceRuntimeByProviderID(t *testing.T) {
	writeMarketFile(t, t.TempDir(), "stockcn/sources/fake_hfq.yaml", `provider:
  id: fake_hfq
  market: stockcn
  hosts: [finance.example.com]
  rate_limit:
    scope: egress_ip
    requests_per_second: 3
    burst: 2
    max_concurrent: 2
    cooldown: 1s
    request_timeout: 4s
`)
	config, found, err := LoadSourceRuntime("stockcn", "fake_hfq")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, 3.0, config.RateLimit.RequestsPerSecond)
	require.Equal(t, 4*time.Second, config.RateLimit.RequestTimeout)
	require.Equal(t, []string{"finance.example.com"}, config.Hosts)

	_, found, err = LoadSourceRuntime("stockcn", "no_such_source")
	require.NoError(t, err)
	require.False(t, found)
}

// sharesSource 是带派生字段的假来源：向来源取流通股本 float_shares，换手率 turnover_rate 用这一根的成交量算出。
type sharesSource struct{ *fakeFieldSource }

func (s sharesSource) DerivedFrom(field string) []string {
	if field == "turnover_rate" {
		return []string{"float_shares"}
	}
	return nil
}

func (s sharesSource) DeriveField(field string, bar marketdata.NormalizedKline, values map[string]marketdata.FieldValue) (marketdata.FieldValue, bool) {
	float, ok := values["float_shares"]
	if field != "turnover_rate" || !ok || float.Double <= 0 {
		return marketdata.FieldValue{}, false
	}
	return marketdata.DoubleField(bar.Volume / float.Double * 100), true
}

func newSharesSource() sharesSource {
	return sharesSource{&fakeFieldSource{id: "fake_shares", specs: []marketdata.FieldSpec{
		{ID: "float_shares", Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1h"}},
		{ID: "turnover_rate", Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: []string{"1h"}},
	}, values: everyHour("float_shares", func(int) marketdata.FieldValue { return marketdata.DoubleField(1200) })}}
}

func sharesPipeline(t *testing.T, storage Storage, source sharesSource) *KlinePipeline {
	t.Helper()
	pipeline := fieldsPipeline(t, storage, source)
	pipeline.ExtraFieldIDs = []string{"float_shares", "turnover_rate"}
	return pipeline
}

// 只选派生字段：向来源取的是它的输入（流通股本），每根写出用成交量算出的值；输入没被选中，哪个目标都不写这一列。
func TestKlinePipelineDerivesFieldFromBarAndDropsUnselectedInput(t *testing.T) {
	source := newSharesSource()
	storage := &datasetStorage{}
	payload, err := sharesPipeline(t, storage, source).Execute(context.Background(), fieldsRequest(map[string]string{
		"turnover": `["close","turnover_rate"]`, "plain": `[]`,
	}))
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	require.Equal(t, []string{"float_shares"}, source.requested()[0].Fields)
	require.Len(t, storage.rows["turnover"], 3)
	for _, row := range storage.rows["turnover"] {
		require.InDelta(t, 12.0/1200*100, findField(row, "turnover_rate").GetDoubleValue(), 1e-12)
		require.Nil(t, findField(row, "float_shares"))
	}
	require.Len(t, storage.rows["plain"], 3)
	for _, row := range storage.rows["plain"] {
		require.Nil(t, findField(row, "float_shares"), "没选的目标不写只为推导取的输入")
		require.Nil(t, findField(row, "turnover_rate"))
	}
}

// 派生字段和它的输入都选了：输入只取一次，两列都写。
func TestKlinePipelineWritesDerivedFieldAndSelectedInput(t *testing.T) {
	source := newSharesSource()
	storage := &datasetStorage{}
	_, err := sharesPipeline(t, storage, source).Execute(context.Background(), fieldsRequest(map[string]string{
		"both": `["close","float_shares","turnover_rate"]`,
	}))
	require.NoError(t, err)
	require.Equal(t, []string{"float_shares"}, source.requested()[0].Fields)
	require.Len(t, storage.rows["both"], 3)
	require.Equal(t, 1200.0, findField(storage.rows["both"][0], "float_shares").GetDoubleValue())
	require.InDelta(t, 1.0, findField(storage.rows["both"][0], "turnover_rate").GetDoubleValue(), 1e-12)
}

// 输入取数失败：失败归在选中的派生字段上（不是没选的输入），并记成失败项；没选它的目标照常写。
func TestKlinePipelineDerivedFieldFailsWithItsInputAndIsReported(t *testing.T) {
	source := newSharesSource()
	source.err = errors.New("timeout: 上游断开连接")
	storage := &datasetStorage{}
	reporter := &recordingReporter{}
	pipeline := sharesPipeline(t, storage, source)
	pipeline.Reporter = reporter
	payload, err := pipeline.Execute(context.Background(), fieldsRequest(map[string]string{
		"turnover": `["close","turnover_rate"]`, "plain": `["close"]`,
	}))
	require.NoError(t, err)
	require.Len(t, payload.Items, 1)
	require.Equal(t, string(domain.ItemOutcomeProviderError), payload.Items[0].Outcome)
	require.Equal(t, "turnover_rate", payload.Items[0].ErrorType)
	require.Empty(t, storage.rows["turnover"])
	require.Len(t, storage.rows["plain"], 3)
	var failures []map[string]string
	for _, entry := range reporter.entries {
		if entry.Fields["log_type"] == runLogTypeItemFailure {
			failures = append(failures, entry.Fields)
		}
	}
	require.Len(t, failures, 1, "附加字段失败也要记成失败项")
	require.Equal(t, "turnover_rate", failures[0]["error_type"])
	require.Contains(t, failures[0]["error"], "上游断开连接")
}

// fakeBatchFieldSource 是全市场一份的假来源（marketdata.BatchFieldSource）：PrepareBatch 取一次，
// 之后各标的只读这一份；没取到时把错误记在自己身上，由 FetchFields 报（照真来源的做法）。
type fakeBatchFieldSource struct {
	*fakeFieldSource
	prepareErr error
	// block 非空时 PrepareBatch 等它关闭才返回，用来观察取数期间的上下文。
	block chan struct{}
	// skipUnless 非空时，这一批的标的里没有它才不取数（照 stockcn.AnyFieldSymbol 的做法）。
	skipUnless string

	prepares atomic.Int32
	ready    atomic.Bool
	failure  atomic.Pointer[error]

	subjectsMu sync.Mutex
	subjects   []string
}

func newBatchFieldSource(id, fieldID string) *fakeBatchFieldSource {
	inner := &fakeFieldSource{id: id, specs: []marketdata.FieldSpec{{ID: fieldID, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1h"}}},
		values: everyHour(fieldID, func(int) marketdata.FieldValue { return marketdata.DoubleField(7) })}
	return &fakeBatchFieldSource{fakeFieldSource: inner}
}

func (s *fakeBatchFieldSource) PrepareBatch(ctx context.Context, subjects []string) {
	s.subjectsMu.Lock()
	s.subjects = append([]string(nil), subjects...)
	s.subjectsMu.Unlock()
	if s.skipUnless != "" && !slices.Contains(subjects, s.skipUnless) {
		return // 这一批一个用得上的标的都没有：一次请求都不发。
	}
	s.prepares.Add(1)
	if s.block != nil {
		<-s.block
	}
	// 与真来源一样：上下文废了就取不到，失败记在自己身上。
	if err := ctx.Err(); err != nil {
		s.failure.Store(&err)
		return
	}
	if s.prepareErr != nil {
		s.failure.Store(&s.prepareErr)
		return
	}
	s.ready.Store(true)
}

// preparedSubjects 返回 PrepareBatch 收到的这一批标的。
func (s *fakeBatchFieldSource) preparedSubjects() []string {
	s.subjectsMu.Lock()
	defer s.subjectsMu.Unlock()
	return append([]string(nil), s.subjects...)
}

func (s *fakeBatchFieldSource) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	// 与真来源一样：这一项的上下文废了就取不到。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 照真来源的做法：预取失败在判过这只标的本来有没有值之后才报。
	if failure := s.failure.Load(); failure != nil {
		return nil, *failure
	}
	if !s.ready.Load() {
		return nil, errors.New("批次开始时没有取到全市场数据")
	}
	return s.fakeFieldSource.FetchFields(ctx, req)
}

// 全市场数据来源在一个批次里只取一次：几十个标的并发等同一份，拿到的是同一个结果。
func TestStartBatchFieldsLoadsEachSourceOncePerBatch(t *testing.T) {
	flow, macro := newBatchFieldSource("fake_flow", "mkt_flow"), newBatchFieldSource("fake_macro", "mkt_money")
	plain := adjSource() // 不是全市场来源：不预取、await 直接过
	subjects := []string{"600000.XSHG", "000001.XSHE"}
	loads := startBatchFields(context.Background(), false, subjects, []marketdata.FieldSource{flow, macro, plain})
	require.Len(t, loads, 2, "只有全市场数据来源需要批次开始时取一次")

	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loads.await(flow)
			loads.await(macro)
			loads.await(plain)
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), flow.prepares.Load())
	require.Equal(t, int32(1), macro.prepares.Load())
	require.Equal(t, subjects, flow.preparedSubjects(), "来源要拿到这一批的标的，自己判断用不用得上")

	// 下一批重新取一次。
	next := startBatchFields(context.Background(), false, subjects, []marketdata.FieldSource{flow})
	next.await(flow)
	require.Equal(t, int32(2), flow.prepares.Load())
}

// 整批没有一个用得上的标的（例如整批都是北交所）：这个来源一次请求都不发，本来该留空的标的也不算取数失败。
// 补采是一块一只标的，否则每块都要白取一次全市场数据。
func TestBatchFieldSourceSkipsWhenNoSubjectApplies(t *testing.T) {
	flow := newBatchFieldSource("fake_flow", "adj_factor")
	flow.skipUnless = "600000.XSHG"
	loads := startBatchFields(context.Background(), false, []string{"830799.XBSE"}, []marketdata.FieldSource{flow})
	loads.await(flow)
	require.Equal(t, int32(0), flow.prepares.Load(), "整批都用不上就不该取数")
	require.Equal(t, []string{"830799.XBSE"}, flow.preparedSubjects())
}

// 全市场数据用的是批次的上下文，不是某一项的：第一项取数失败、撤销自己的子 ctx（见 KlinePipeline 里的 fieldCtx）
// 之后，这一批后面的标的仍能读到这一份。
func TestItemCancelDoesNotBreakTheSharedBatchLoad(t *testing.T) {
	flow := newBatchFieldSource("fake_flow", "adj_factor")
	flow.block = make(chan struct{})
	batchCtx, cancelBatch := context.WithCancel(context.Background())
	defer cancelBatch()
	loads := startBatchFields(batchCtx, false, []string{"600000.XSHG"}, []marketdata.FieldSource{flow})

	fetches := []fieldFetch{{source: flow, fields: []string{"adj_factor"}}}
	req := marketdata.FieldRequest{SubjectID: "600000.XSHG", Frequency: "1h", Start: fundingBarBase, End: fundingBarBase.Add(time.Hour)}

	// 第一项：K 线失败，撤销自己的子 ctx。
	itemCtx, cancelItem := context.WithCancel(batchCtx)
	failed := startFields(itemCtx, req, fetches, loads)
	cancelItem()
	close(flow.block)
	require.NotEmpty(t, failed().failed, "被撤销的这一项取不到值")

	// 第二项：照常拿到全市场数据里的值，并且没有重新取。
	outcome := startFields(batchCtx, req, fetches, loads)()
	require.Empty(t, outcome.failed)
	require.Equal(t, 7.0, outcome.values[fundingBarBase.UnixNano()]["adj_factor"].Double)
	require.Equal(t, int32(1), flow.prepares.Load())
}

// 一批里多个标的选了同一个来源：只预取这一个来源一次，没被选的来源不预取。
func TestBatchFieldSourcesDeduplicatesAcrossItems(t *testing.T) {
	flow, unused := newBatchFieldSource("fake_flow", "adj_factor"), newBatchFieldSource("fake_unused", "sw_l1")
	pipeline := fieldsPipeline(t, &datasetStorage{}, flow, unused)
	req := fieldsRequest(map[string]string{"all": `["close","adj_factor"]`})
	req.Items = append(req.Items, req.Items[0])
	req.Items[1].InstanceID = "i2"
	req.Items[1].SubjectID = "ETH-USDT"

	sources := pipeline.batchFieldSources(req)
	require.Len(t, sources, 1)
	require.Equal(t, "fake_flow", sources[0].Descriptor().ID)
}

// 端到端：管线先取全市场数据，再取各标的的字段；写出的行带上这一份里的值。
func TestKlinePipelineFetchesBatchFieldsBeforeItemFields(t *testing.T) {
	flow := newBatchFieldSource("fake_flow", "adj_factor")
	storage := &datasetStorage{}
	payload, err := fieldsPipeline(t, storage, flow).Execute(context.Background(), fieldsRequest(map[string]string{
		"all": `["close","adj_factor"]`, "plain": `["close"]`,
	}))
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	require.Equal(t, int32(1), flow.prepares.Load())
	require.Len(t, flow.requested(), 1)
	require.Len(t, storage.rows["all"], 3)
	for _, row := range storage.rows["all"] {
		require.Equal(t, 7.0, findField(row, "adj_factor").GetDoubleValue())
	}
}

// 全市场数据取不到：只有选了这个来源字段的目标失败（可重试），选了别的来源的目标照常写。
func TestKlinePipelineBatchFieldFailureFailsOnlyThatSourcesFields(t *testing.T) {
	flow, industry := newBatchFieldSource("fake_flow", "adj_factor"), industrySource()
	flow.prepareErr = errors.New("上游 500")
	storage := &datasetStorage{}
	payload, err := fieldsPipeline(t, storage, flow, industry).Execute(context.Background(), fieldsRequest(map[string]string{
		"with_flow": `["close","adj_factor"]`, "with_industry": `["close","sw_l1"]`,
	}))
	require.NoError(t, err)
	require.Len(t, payload.Items, 1)
	require.Equal(t, string(domain.ItemOutcomeProviderError), payload.Items[0].Outcome)
	require.Equal(t, "adj_factor", payload.Items[0].ErrorType)
	require.Empty(t, storage.rows["with_flow"])
	require.Len(t, storage.rows["with_industry"], 3)
	require.Empty(t, flow.requested(), "批次开始时就没取到，不再逐个标的去问")
}
