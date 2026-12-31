package marketfetch

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

type stubBasisDeriverSource struct {
	providerID  string
	deriveBoth  bool // true 模拟 OKX（两者均派生）；false 模拟币安（premium_index 直采，mark_basis 派生）
	premiumVals map[time.Time]float64
	markVals    map[time.Time]float64
	indexVals   map[time.Time]float64
	err         error
}

func (s *stubBasisDeriverSource) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{ID: s.providerID, SourceID: "swap_http", DisplayName: s.providerID}
}

func (s *stubBasisDeriverSource) FieldSpecs() []marketdata.FieldSpec {
	return BasisFieldSpecs()
}

func (s *stubBasisDeriverSource) DerivedFrom(field string) []string {
	switch field {
	case domain.FieldMarkBasis:
		return []string{DerivedInputMarkClose}
	case domain.FieldPremiumIndex:
		if s.deriveBoth {
			return []string{DerivedInputIndexClose}
		}
	}
	return nil
}

func (s *stubBasisDeriverSource) DeriveField(field string, bar marketdata.NormalizedKline, values map[string]marketdata.FieldValue) (marketdata.FieldValue, bool) {
	switch field {
	case domain.FieldMarkBasis:
		v, ok := values[DerivedInputMarkClose]
		if !ok {
			return marketdata.FieldValue{}, false
		}
		return DeriveBasisRatio(bar.Close, v.Double)
	case domain.FieldPremiumIndex:
		if s.deriveBoth {
			v, ok := values[DerivedInputIndexClose]
			if !ok {
				return marketdata.FieldValue{}, false
			}
			return DeriveBasisRatio(bar.Close, v.Double)
		}
	}
	return marketdata.FieldValue{}, false
}

func (s *stubBasisDeriverSource) FetchFields(_ context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	if s.err != nil {
		return nil, s.err
	}
	out := map[time.Time]map[string]marketdata.FieldValue{}
	put := func(at time.Time, k string, v float64) {
		if out[at] == nil {
			out[at] = map[string]marketdata.FieldValue{}
		}
		out[at][k] = marketdata.DoubleField(v)
	}
	for _, f := range req.Fields {
		switch f {
		case domain.FieldPremiumIndex:
			for at, v := range s.premiumVals {
				put(at, f, v)
			}
		case DerivedInputMarkClose:
			for at, v := range s.markVals {
				put(at, f, v)
			}
		case DerivedInputIndexClose:
			for at, v := range s.indexVals {
				put(at, f, v)
			}
		}
	}
	return out, nil
}

// 端到端验证 KlinePipeline + FieldDeriver：
//   - 派生后的 premium_index / mark_basis 正确写入选中的目标；
//   - 内部输入键 __mark_close / __index_close 算完即丢，绝不写入 Storage；
//   - 未选中溢价/基差的目标不会写入这些列。
func TestKlinePipelineDerivesBasisAndStripsInternalInputs(t *testing.T) {
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	now := t1.Add(time.Hour + time.Minute)
	bars := []marketdata.NormalizedKline{
		{
			SubjectID: "BTC-USDT", ProviderID: "binance", SourceID: "swap_http", ProviderSymbol: "BTCUSDT",
			Frequency: "1h", BarStart: t0, BarEnd: t1, Open: 100, High: 102, Low: 99, Close: 101,
			Volume: 10, Amount: 1000, ProviderTimestamp: t1, FetchedAt: now, RequestID: "basis",
		},
		{
			SubjectID: "BTC-USDT", ProviderID: "binance", SourceID: "swap_http", ProviderSymbol: "BTCUSDT",
			Frequency: "1h", BarStart: t1, BarEnd: t1.Add(time.Hour), Open: 101, High: 101, Low: 98, Close: 99,
			Volume: 12, Amount: 1188, ProviderTimestamp: t1.Add(time.Hour), FetchedAt: now, RequestID: "basis",
		},
	}

	source := &stubBasisDeriverSource{
		providerID: "binance",
		deriveBoth: true,
		markVals:   map[time.Time]float64{t0: 100.0, t1: 100.0},
		indexVals:  map[time.Time]float64{t0: 100.5, t1: 100.0},
	}
	storage := &datasetStorage{}
	registry := marketdata.NewRegistry()
	require.NoError(t, registry.Register(pipelineProvider{id: "binance", sourceID: "swap_http", rows: bars}))
	router, err := marketdata.NewRouter(registry, 1, pipelineClock{now}, func(time.Duration) {})
	require.NoError(t, err)
	pipeline := &KlinePipeline{
		Router: router, Storage: storage, CandidateChain: []string{"binance"}, SpaceID: "crypto", MarketID: "crypto",
		InstrumentType: marketdata.InstrumentSwap, SourceID: "swap_http",
		Now:           func() time.Time { return now },
		Fields:        []marketdata.FieldSource{source},
		ExtraFieldIDs: []string{domain.FieldPremiumIndex, domain.FieldMarkBasis},
	}
	completed, err := pipeline.Execute(context.Background(), Request{
		BatchID: "basis-batch", BatchKind: domain.BatchKindBackfill,
		SpaceID: "crypto", DatasetID: "ds_basis", Frequency: "1h",
		Provider: "binance", SourceID: "swap_http", MarketType: "swap",
		Items: []domain.CollectionItem{{
			InstanceID: "i1", SubjectID: "BTC-USDT", Provider: "binance", SourceID: "swap_http",
			MarketType: "swap", DataType: "kline", DatasetID: "ds_basis", Frequency: "1h",
			StartTime: t0.Format(time.RFC3339), EndTime: t1.Add(time.Hour).Format(time.RFC3339), BarLimit: 2,
		}},
		Targets: []domain.WriteTarget{
			{ID: "t-basis", SpaceID: "crypto", InstanceID: "i1", TaskID: "t1", DatasetID: "ds_basis", Frequency: "1h", OutputFields: `["open","high","low","close","volume","premium_index","mark_basis"]`},
			{ID: "t-plain", SpaceID: "crypto", InstanceID: "i1", TaskID: "t2", DatasetID: "ds_plain", Frequency: "1h", OutputFields: `["open","high","low","close","volume"]`},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "succeeded", completed.Status, "items=%+v", completed.Items)

	basisRows := storage.rows["ds_basis"]
	require.Len(t, basisRows, 2)
	for _, row := range basisRows {
		require.Nil(t, findField(row, DerivedInputMarkClose), "内部输入键 __mark_close 绝不能落库")
		require.Nil(t, findField(row, DerivedInputIndexClose), "内部输入键 __index_close 绝不能落库")
	}
	require.InDelta(t, 0.01, findField(basisRows[0], domain.FieldMarkBasis).GetDoubleValue(), 1e-12)
	require.InDelta(t, (101.0-100.5)/100.5, findField(basisRows[0], domain.FieldPremiumIndex).GetDoubleValue(), 1e-12)
	require.InDelta(t, -0.01, findField(basisRows[1], domain.FieldMarkBasis).GetDoubleValue(), 1e-12)
	require.InDelta(t, -0.01, findField(basisRows[1], domain.FieldPremiumIndex).GetDoubleValue(), 1e-12)

	plainRows := storage.rows["ds_plain"]
	require.Len(t, plainRows, 2)
	for _, row := range plainRows {
		require.Nil(t, findField(row, domain.FieldMarkBasis), "未选中 mark_basis 的目标不应写出该列")
		require.Nil(t, findField(row, domain.FieldPremiumIndex), "未选中 premium_index 的目标不应写出该列")
	}

	// 再验证币安形态（premium_index 直采，mark_basis 派生）：仅请求直采字段与派生输入，结果一致且无内部键泄漏。
	bnSource := &stubBasisDeriverSource{
		providerID:  "binance",
		deriveBoth:  false,
		premiumVals: map[time.Time]float64{t0: 0.0008, t1: -0.0004},
		markVals:    map[time.Time]float64{t0: 100.0, t1: 100.0},
	}
	bnStorage := &datasetStorage{}
	bnPipeline := &KlinePipeline{
		Router: router, Storage: bnStorage, CandidateChain: []string{"binance"}, SpaceID: "crypto", MarketID: "crypto",
		InstrumentType: marketdata.InstrumentSwap, SourceID: "swap_http",
		Now:           func() time.Time { return now },
		Fields:        []marketdata.FieldSource{bnSource},
		ExtraFieldIDs: []string{domain.FieldPremiumIndex, domain.FieldMarkBasis},
	}
	bnCompleted, err := bnPipeline.Execute(context.Background(), Request{
		BatchID: "basis-batch-bn", BatchKind: domain.BatchKindBackfill,
		SpaceID: "crypto", DatasetID: "ds_basis", Frequency: "1h",
		Provider: "binance", SourceID: "swap_http", MarketType: "swap",
		Items: []domain.CollectionItem{{
			InstanceID: "i1", SubjectID: "BTC-USDT", Provider: "binance", SourceID: "swap_http",
			MarketType: "swap", DataType: "kline", DatasetID: "ds_basis", Frequency: "1h",
			StartTime: t0.Format(time.RFC3339), EndTime: t1.Add(time.Hour).Format(time.RFC3339), BarLimit: 2,
		}},
		Targets: []domain.WriteTarget{
			{ID: "t-basis", SpaceID: "crypto", InstanceID: "i1", TaskID: "t1", DatasetID: "ds_basis", Frequency: "1h", OutputFields: `["open","high","low","close","volume","premium_index","mark_basis"]`},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "succeeded", bnCompleted.Status)
	bnRows := bnStorage.rows["ds_basis"]
	require.Len(t, bnRows, 2)
	for _, row := range bnRows {
		require.Nil(t, findField(row, DerivedInputMarkClose))
	}
	require.InDelta(t, 0.0008, findField(bnRows[0], domain.FieldPremiumIndex).GetDoubleValue(), 1e-12)
	require.InDelta(t, 0.01, findField(bnRows[0], domain.FieldMarkBasis).GetDoubleValue(), 1e-12)
	require.InDelta(t, -0.0004, findField(bnRows[1], domain.FieldPremiumIndex).GetDoubleValue(), 1e-12)
	require.InDelta(t, -0.01, findField(bnRows[1], domain.FieldMarkBasis).GetDoubleValue(), 1e-12)

	// 纵深防御：即使调用方绕过 RPC 直接在 WriteTarget.OutputFields 写了非公开内部键 __mark_close，管线也必须剥离不落库。
	leakStorage := &datasetStorage{}
	leakPipeline := &KlinePipeline{
		Router: router, Storage: leakStorage, CandidateChain: []string{"binance"}, SpaceID: "crypto", MarketID: "crypto",
		InstrumentType: marketdata.InstrumentSwap, SourceID: "swap_http",
		Now:           func() time.Time { return now },
		Fields:        []marketdata.FieldSource{bnSource},
		ExtraFieldIDs: []string{domain.FieldPremiumIndex, domain.FieldMarkBasis},
	}
	leakCompleted, err := leakPipeline.Execute(context.Background(), Request{
		BatchID: "basis-leak-guard", BatchKind: domain.BatchKindBackfill,
		SpaceID: "crypto", DatasetID: "ds_basis", Frequency: "1h",
		Provider: "binance", SourceID: "swap_http", MarketType: "swap",
		Items: []domain.CollectionItem{{
			InstanceID: "i1", SubjectID: "BTC-USDT", Provider: "binance", SourceID: "swap_http",
			MarketType: "swap", DataType: "kline", DatasetID: "ds_basis", Frequency: "1h",
			StartTime: t0.Format(time.RFC3339), EndTime: t1.Add(time.Hour).Format(time.RFC3339), BarLimit: 2,
		}},
		Targets: []domain.WriteTarget{
			{ID: "t-leak", SpaceID: "crypto", InstanceID: "i1", TaskID: "t1", DatasetID: "ds_basis", Frequency: "1h", OutputFields: `["open","high","low","close","volume","mark_basis","__mark_close"]`},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "succeeded", leakCompleted.Status)
	for _, row := range leakStorage.rows["ds_basis"] {
		require.Nil(t, findField(row, DerivedInputMarkClose), "非公开内部键 __mark_close 即使被绕过 RPC 传入也绝不能落库")
		require.NotNil(t, findField(row, domain.FieldMarkBasis))
	}

	// 实时批次来源返回 ErrNoClosedBar（如 OKX 刚收盘 confirm=0 或暂未返回）：
	// 选了溢价/基差的目标必须记为可重试失败且绝不写空列行，未选这些列的目标照常写入。
	unreadySource := &stubBasisDeriverSource{providerID: "binance", err: marketdata.ErrNoClosedBar}
	unreadyStorage := &datasetStorage{}
	unreadyPipeline := &KlinePipeline{
		Router: router, Storage: unreadyStorage, CandidateChain: []string{"binance"}, SpaceID: "crypto", MarketID: "crypto",
		InstrumentType: marketdata.InstrumentSwap, SourceID: "swap_http",
		Now:           func() time.Time { return now },
		Fields:        []marketdata.FieldSource{unreadySource},
		ExtraFieldIDs: []string{domain.FieldPremiumIndex, domain.FieldMarkBasis},
	}
	unreadyCompleted, err := unreadyPipeline.Execute(context.Background(), Request{
		BatchID: "basis-rt-unready", BatchKind: domain.BatchKindRealtime, RequirePeriodCommit: true,
		SpaceID: "crypto", DatasetID: "ds_basis", Frequency: "1h",
		Provider: "binance", SourceID: "swap_http", MarketType: "swap",
		Items: []domain.CollectionItem{{
			InstanceID: "i1", SubjectID: "BTC-USDT", Provider: "binance", SourceID: "swap_http",
			MarketType: "swap", DataType: "kline", DatasetID: "ds_basis", Frequency: "1h",
			TargetDataTime: t0.Format(time.RFC3339), BarLimit: 1,
		}},
		Targets: []domain.WriteTarget{
			{ID: "t-basis", SpaceID: "crypto", InstanceID: "i1", TaskID: "t1", DatasetID: "ds_basis", Frequency: "1h", TargetDataTime: t0.Format(time.RFC3339), SeriesHash: "h", ExpectedCount: 1, OutputFields: `["close","mark_basis"]`},
			{ID: "t-plain", SpaceID: "crypto", InstanceID: "i1", TaskID: "t2", DatasetID: "ds_plain", Frequency: "1h", TargetDataTime: t0.Format(time.RFC3339), SeriesHash: "h", ExpectedCount: 1, OutputFields: `["close"]`},
		},
	})
	require.NoError(t, err)
	require.Len(t, unreadyCompleted.Items, 1)
	require.Equal(t, string(domain.ItemOutcomeProviderError), unreadyCompleted.Items[0].Outcome, "未定稿必须报可重试 provider_error")
	require.Equal(t, domain.FieldMarkBasis, unreadyCompleted.Items[0].ErrorType)
	require.Empty(t, unreadyStorage.rows["ds_basis"], "未定稿时绝不能向选了 mark_basis 的目标写入空列行")
	require.Len(t, unreadyStorage.rows["ds_plain"], 1, "未选溢价/基差的目标照常写入")
}

// 推送模式防御性拦截：若数据集选了 premium_index / mark_basis 但行上缺值，KlineCommitter 拒绝提交。
func TestKlineCommitterRejectsMissingStreamUnsupportedBasisFields(t *testing.T) {
	period := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	plan := swapTestPlan(period)
	plan.Datasets[0].OutputFields = []string{"close", domain.FieldPremiumIndex}
	committer := NewKlineCommitter(&capturingPeriodStorage{}, plan.Market)
	btc := testSwapBar("BTC-USDT", "", period, 1)
	eth := testSwapBar("ETH-USDT", "", period, 2)
	_, _, _, err := committer.periodRows(KlineBatch{
		SpaceID: "crypto", BatchID: "stream-basis", Market: plan.Market,
		Dataset: plan.Datasets[0], Period: period, Bars: []marketdata.NormalizedKline{btc, eth},
		Origin: KlineOriginStreaming,
	})
	require.ErrorContains(t, err, domain.FieldPremiumIndex)
}
