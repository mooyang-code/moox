package marketfetch

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type capturingPeriodStorage struct {
	expectations []*storagepb.DatasetPeriodExpectation
	rows         [][]*storagepb.TimeSeriesBatchRow
	upserts      [][]*storagepb.Row
}

func (s *capturingPeriodStorage) CommitTimeSeriesBatch(_ context.Context, expectation *storagepb.DatasetPeriodExpectation, rows []*storagepb.TimeSeriesBatchRow) error {
	s.expectations = append(s.expectations, expectation)
	s.rows = append(s.rows, rows)
	return nil
}

func (s *capturingPeriodStorage) UpsertFields(_ context.Context, rows []*storagepb.Row) error {
	s.upserts = append(s.upserts, rows)
	return nil
}

func swapTestPlan(period time.Time) *Plan {
	return &Plan{V: 1, Executor: PlanExecutorSCF,
		Market: PlanMarket{MarketID: "crypto", InstrumentType: "swap", Provider: "binance", SourceID: "swap_http", MarketType: "swap"},
		Fetch:  PlanFetch{Concurrency: 4},
		Datasets: []PlanDataset{{DatasetID: "bars_swap_1m", Frequency: "1m", LatenessS: 5, OutputFields: []string{"open", "close", "volume", "quote_volume", "trade_num", "provider_symbol"},
			Copies: []PlanCopy{{From: period.Add(-time.Hour).Unix(), Hash: "h", Count: 3, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}, {ID: "ETH-USDT", Index: 1}, {ID: "XRP-USDT", Index: 2}}}}}},
	}
}

func testSwapBar(subject, symbol string, period time.Time, close float64) marketdata.NormalizedKline {
	return marketdata.NormalizedKline{SubjectID: subject, ProviderID: "binance", SourceID: "swap_http", ProviderSymbol: symbol, Frequency: "1m",
		BarStart: period, BarEnd: period.Add(time.Minute), Open: 1, High: close + 1, Low: 0.5, Close: close, Volume: 10, Amount: 100, TradeCount: 7, ProviderTimestamp: period, FetchedAt: period.Add(time.Minute), RequestID: "r"}
}

// 同一组 K 线经 SCF 的 Execute 与经 KlineCommitter.CommitPeriod 写出的周期提交逐字节相同。
func TestKlineCommitterWritesTheSameRowsAsTheSCFPipeline(t *testing.T) {
	period := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	plan := swapTestPlan(period)
	bars := map[string]marketdata.NormalizedKline{
		"BTC-USDT": testSwapBar("BTC-USDT", "BTCUSDT", period, 101),
		"ETH-USDT": testSwapBar("ETH-USDT", "ETHUSDT", period, 11),
		"XRP-USDT": testSwapBar("XRP-USDT", "XRPUSDT", period, 0.5),
	}
	registry := marketdata.NewRegistry()
	require.NoError(t, registry.Register(pipelineProvider{id: "binance", sourceID: "swap_http", rowsFor: func(req marketdata.KlineRequest) []marketdata.NormalizedKline {
		return []marketdata.NormalizedKline{bars[req.SubjectID]}
	}}))
	router, err := marketdata.NewRouter(registry, 2, pipelineClock{period.Add(10 * time.Second)}, nil)
	require.NoError(t, err)
	scf := &capturingPeriodStorage{}
	pipeline := &KlinePipeline{Router: router, Storage: scf, CandidateChain: []string{"binance"}, SpaceID: "crypto", MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap, SourceID: "swap_http"}
	requests, err := plan.BuildRequests("crypto", "fn", "req", period.Add(time.Minute))
	require.NoError(t, err)
	require.Len(t, requests, 1)
	pipeline.DatasetID = requests[0].Request.DatasetID
	payload, err := pipeline.Execute(context.Background(), requests[0].Request)
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status, "%v", payload.Items)

	stream := &capturingPeriodStorage{}
	committer := NewKlineCommitter(stream, plan.Market)
	streamBars := []marketdata.NormalizedKline{bars["XRP-USDT"], bars["BTC-USDT"], bars["ETH-USDT"]}
	for i := range streamBars {
		streamBars[i].ProviderSymbol = "" // 推送侧按市场规则现算 provider_symbol
	}
	result, err := committer.CommitPeriod(context.Background(), KlineBatch{SpaceID: "crypto", BatchID: "stream|swap|1m", Market: plan.Market, Dataset: plan.Datasets[0], Period: period, Bars: streamBars, Origin: KlineOriginStreaming})
	require.NoError(t, err)
	require.Equal(t, 3, result.Rows)
	require.Empty(t, result.Missing)

	require.Len(t, scf.rows, 1)
	require.Len(t, stream.rows, 1)
	require.True(t, proto.Equal(scf.expectations[0], stream.expectations[0]), "周期期望相同")
	require.Len(t, stream.rows[0], len(scf.rows[0]))
	for i := range scf.rows[0] {
		left, _ := proto.MarshalOptions{Deterministic: true}.Marshal(scf.rows[0][i])
		right, _ := proto.MarshalOptions{Deterministic: true}.Marshal(stream.rows[0][i])
		require.Equal(t, left, right, "row %d", i)
	}
}

// 推送侧：不在本期期望标的里的 K 线丢弃计数，缺的标的列出；没有 K 线就不提交。
func TestKlineCommitterReportsMissingAndUnplanned(t *testing.T) {
	period := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	plan := swapTestPlan(period)
	storage := &capturingPeriodStorage{}
	committer := NewKlineCommitter(storage, plan.Market)
	batch := KlineBatch{SpaceID: "crypto", BatchID: "b", Market: plan.Market, Dataset: plan.Datasets[0], Period: period,
		Bars: []marketdata.NormalizedKline{testSwapBar("BTC-USDT", "", period, 1), testSwapBar("DOGE-USDT", "", period, 1), testSwapBar("ETH-USDT", "", period.Add(time.Minute), 1)}}
	result, err := committer.CommitPeriod(context.Background(), batch)
	require.NoError(t, err)
	require.Equal(t, 1, result.Rows)
	require.Equal(t, 2, result.Unplanned)
	require.Equal(t, []string{"ETH-USDT", "XRP-USDT"}, result.Missing)
	require.Len(t, storage.rows, 1)
	batch.Bars = nil
	_, err = committer.CommitPeriod(context.Background(), batch)
	require.NoError(t, err)
	require.Len(t, storage.rows, 1, "零到达不提交")
}

// 数据源不给成交笔数（OKX）：行照常写 quote_volume，不写 trade_num（不写 0，免得被当成真实值）。
func TestKlineCommitterSkipsTradeNumWhenTheSourceHasNone(t *testing.T) {
	period := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	plan := swapTestPlan(period)
	storage := &capturingPeriodStorage{}
	committer := NewKlineCommitter(storage, plan.Market)
	withCount := testSwapBar("BTC-USDT", "", period, 1)
	withoutCount := testSwapBar("ETH-USDT", "", period, 1)
	withoutCount.TradeCountMissing = true
	_, err := committer.CommitPeriod(context.Background(), KlineBatch{SpaceID: "crypto", BatchID: "b", Market: plan.Market, Dataset: plan.Datasets[0], Period: period,
		Bars: []marketdata.NormalizedKline{withCount, withoutCount}})
	require.NoError(t, err)
	require.Len(t, storage.rows, 1)
	fieldsOf := map[string][]string{}
	for _, row := range storage.rows[0] {
		subject := plan.Datasets[0].Copies[0].Subjects[row.GetSeriesIndex()].ID
		for _, field := range row.GetRow().GetFields() {
			fieldsOf[subject] = append(fieldsOf[subject], field.GetFieldId())
		}
	}
	require.Contains(t, fieldsOf["BTC-USDT"], "trade_num")
	require.Contains(t, fieldsOf["ETH-USDT"], "quote_volume")
	require.NotContains(t, fieldsOf["ETH-USDT"], "trade_num")
}

// 币安（HasTakerBuy=true）选中 taker_buy_volume / taker_buy_quote_volume 时完整写入（含真实 0 值）；
// 默认零值（HasTakerBuy=false，如 OKX 及未来新增未显式声明该字段的数据源）绝不能静默写成 0，必须留空缺失；未选中时默认不写出。
func TestKlineCommitterWritesTakerBuyOnlyWhenPresentAndSelected(t *testing.T) {
	period := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	plan := swapTestPlan(period)
	plan.Datasets[0].OutputFields = []string{
		"open", "close", "volume", "quote_volume", "trade_num",
		"taker_buy_volume", "taker_buy_quote_volume",
	}
	storage := &capturingPeriodStorage{}
	committer := NewKlineCommitter(storage, plan.Market)

	bnBar := testSwapBar("BTC-USDT", "", period, 101)
	bnBar.HasTakerBuy = true
	bnBar.TakerBuyVolume = 6.25
	bnBar.TakerBuyQuoteVolume = 631.25

	bnZeroBar := testSwapBar("XRP-USDT", "", period, 0.5)
	bnZeroBar.HasTakerBuy = true
	bnZeroBar.TakerBuyVolume = 0
	bnZeroBar.TakerBuyQuoteVolume = 0

	// 不设任何 TakerBuy 标志位（正逻辑默认零值 HasTakerBuy=false）：确保默认安全不写 0！
	defaultNoTakerBar := testSwapBar("ETH-USDT", "", period, 11)
	defaultNoTakerBar.TradeCountMissing = true

	_, err := committer.CommitPeriod(context.Background(), KlineBatch{
		SpaceID: "crypto", BatchID: "b-taker", Market: plan.Market, Dataset: plan.Datasets[0], Period: period,
		Bars: []marketdata.NormalizedKline{bnBar, bnZeroBar, defaultNoTakerBar},
	})
	require.NoError(t, err)
	require.Len(t, storage.rows, 1)

	valuesOf := map[string]map[string]float64{}
	for _, row := range storage.rows[0] {
		subject := plan.Datasets[0].Copies[0].Subjects[row.GetSeriesIndex()].ID
		valuesOf[subject] = map[string]float64{}
		for _, field := range row.GetRow().GetFields() {
			valuesOf[subject][field.GetFieldId()] = field.GetValue().GetDoubleValue()
		}
	}
	require.InDelta(t, 6.25, valuesOf["BTC-USDT"]["taker_buy_volume"], 1e-12)
	require.InDelta(t, 631.25, valuesOf["BTC-USDT"]["taker_buy_quote_volume"], 1e-12)

	// 币安真实主动买入为 0（HasTakerBuy=true）应如实写 0
	_, hasZeroV := valuesOf["XRP-USDT"]["taker_buy_volume"]
	_, hasZeroQ := valuesOf["XRP-USDT"]["taker_buy_quote_volume"]
	require.True(t, hasZeroV && hasZeroQ, "币安真实 0 值应写入")
	require.Equal(t, 0.0, valuesOf["XRP-USDT"]["taker_buy_volume"])

	// 默认零值 HasTakerBuy=false 的非币安源绝不写 0！
	require.NotContains(t, valuesOf["ETH-USDT"], "taker_buy_volume", "HasTakerBuy 为假时绝不能写 0")
	require.NotContains(t, valuesOf["ETH-USDT"], "taker_buy_quote_volume", "HasTakerBuy 为假时绝不能写 0")
}
