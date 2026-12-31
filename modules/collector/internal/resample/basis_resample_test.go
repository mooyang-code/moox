package resample

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

// premium_index 与 mark_basis 重采样规则验证：
//   - 采用 ReduceLast（取主桶最后一根快照，不走 AlignEpochBucket 整点平移）；
//   - 支持负值、零值与正值；
//   - 最后一根缺值（Null 或 map 中未填）时结果列为 NULL（绝不伪造 0.0），其余列照常聚合；
//   - Catalog 建目标列时使用中文显示名、合约指标分组，并复制源列的 fill=prev 属性。
func TestBasisFieldsResampleReduceLastAndFillPrev(t *testing.T) {
	srcFreq, err := ParseFixedFrequency("15m")
	require.NoError(t, err)
	dstFreq, err := ParseFixedFrequency("1h@15m")
	require.NoError(t, err)

	colTypes := map[string]storagepb.FieldValueType{
		"open":                   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"high":                   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"low":                    storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"close":                  storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume":                 storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldPremiumIndex: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldMarkBasis:    storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
	}
	rules, err := ResolveTaskRules(colTypes, []string{"open", "high", "low", "close", "volume", domain.FieldPremiumIndex, domain.FieldMarkBasis})
	require.NoError(t, err)
	spec := TaskSpec{
		TaskID: "resample-basis", SpaceID: "crypto",
		SourceDatasetID: "dataset_src", SourceFrequency: srcFreq, SourceSeriesTag: "venue:binance",
		TargetDatasetID: "dataset_dst", TargetFrequency: dstFreq, Rules: rules,
	}
	require.False(t, spec.HasShiftedRule(), "premium_index 与 mark_basis 不走整点平移窗口")

	// 1h@15m 桶：08:15 ~ 09:15，由 08:15、08:30、08:45、09:00 四根 15m 合成。
	bStart := time.Date(2026, 10, 1, 8, 15, 0, 0, time.UTC)
	bucket := barclock.Bucket{Key: bStart, Start: bStart, End: bStart.Add(time.Hour)}
	expected := []time.Time{bStart, bStart.Add(15 * time.Minute), bStart.Add(30 * time.Minute), bStart.Add(45 * time.Minute)}
	makeBar := func(at time.Time, closeVal float64, prem, mark FieldValue) SourceBar {
		return SourceBar{
			SpaceID: "crypto", DatasetID: "dataset_src", SubjectID: "BTC-USDT",
			Frequency: "15m", DataTime: at, SeriesTag: "venue:binance",
			Values: map[string]FieldValue{
				"open": {Float: closeVal}, "high": {Float: closeVal}, "low": {Float: closeVal}, "close": {Float: closeVal}, "volume": {Float: 1},
				domain.FieldPremiumIndex: prem,
				domain.FieldMarkBasis:    mark,
			},
		}
	}

	// 正常聚合：取最后一根（09:00）的负溢价与正基差。
	res, err := Aggregate(spec, "BTC-USDT", bucket, expected, []SourceBar{
		makeBar(expected[0], 100, FieldValue{Float: 0.001}, FieldValue{Float: -0.002}),
		makeBar(expected[1], 101, FieldValue{Float: 0.002}, FieldValue{Float: -0.001}),
		makeBar(expected[2], 102, FieldValue{Float: 0.003}, FieldValue{Float: 0.000}),
		makeBar(expected[3], 103, FieldValue{Float: -0.0005}, FieldValue{Float: 0.0015}),
	})
	require.NoError(t, err)
	require.False(t, res.Values[domain.FieldPremiumIndex].Null)
	require.InDelta(t, -0.0005, res.Values[domain.FieldPremiumIndex].Float, 1e-12)
	require.False(t, res.Values[domain.FieldMarkBasis].Null)
	require.InDelta(t, 0.0015, res.Values[domain.FieldMarkBasis].Float, 1e-12)

	// 最后一根 premium_index 缺失（直接从 map 删除键，验证不会退化成 0.0），mark_basis 仍有值。
	lastMissing := makeBar(expected[3], 103, FieldValue{Null: true}, FieldValue{Float: -0.0025})
	delete(lastMissing.Values, domain.FieldPremiumIndex)
	resNull, err := Aggregate(spec, "BTC-USDT", bucket, expected, []SourceBar{
		makeBar(expected[0], 100, FieldValue{Float: 0.001}, FieldValue{Float: -0.002}),
		makeBar(expected[1], 101, FieldValue{Float: 0.002}, FieldValue{Float: -0.001}),
		makeBar(expected[2], 102, FieldValue{Float: 0.003}, FieldValue{Float: 0.000}),
		lastMissing,
	})
	require.NoError(t, err)
	require.True(t, resNull.Values[domain.FieldPremiumIndex].Null, "最后一根缺值时必须输出 NULL 而非 0")
	require.False(t, resNull.Values[domain.FieldMarkBasis].Null)
	require.InDelta(t, -0.0025, resNull.Values[domain.FieldMarkBasis].Float, 1e-12)

	// Catalog 建列：保留 fill=prev、中文显示名与合约指标分组。
	meta := newCatalogMetadataFake("")
	catalog := &Catalog{Metadata: meta, View: catalogViewStateFake{metadata: meta}}
	task := domain.CollectionTask{
		SpaceID: "crypto", TaskID: "resample-basis", TaskName: "永续溢价 1h@15m",
		DataType: "kline_resample", ResultDatasetID: "dataset_resample_basis",
	}
	params, err := domain.ParseCollectParams(
		`{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m","output_fields":["open","high","low","close","volume","premium_index","mark_basis"]}`,
		"kline_resample",
	)
	require.NoError(t, err)
	source := storagesource.DatasetInfo{
		DataSourceID: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES,
		Status: "active", Freq: "15m", Alignment: "epoch_utc",
		SubjectTags: []string{"binance_swap"}, Attributes: map[string]string{"market_type": "swap"},
		ColumnTypes: colTypes,
		ColumnAttributes: map[string]map[string]string{
			domain.FieldPremiumIndex: {"fill": "prev"},
			domain.FieldMarkBasis:    {"fill": "prev"},
		},
	}
	require.NoError(t, catalog.PrepareTarget(context.Background(), task, params, source))
	colsByName := map[string]*storagepb.DatasetColumn{}
	for _, col := range meta.datasetColumns[task.ResultDatasetID] {
		colsByName[col.GetColumnName()] = col
	}
	require.Equal(t, "永续溢价指数", colsByName[domain.FieldPremiumIndex].GetDisplayName())
	require.Equal(t, "合约指标", colsByName[domain.FieldPremiumIndex].GetGroup())
	require.Equal(t, map[string]string{"fill": "prev"}, colsByName[domain.FieldPremiumIndex].GetAttributes())
	require.False(t, colsByName[domain.FieldPremiumIndex].GetRequired())

	require.Equal(t, "标记基差", colsByName[domain.FieldMarkBasis].GetDisplayName())
	require.Equal(t, "合约指标", colsByName[domain.FieldMarkBasis].GetGroup())
	require.Equal(t, map[string]string{"fill": "prev"}, colsByName[domain.FieldMarkBasis].GetAttributes())
	require.False(t, colsByName[domain.FieldMarkBasis].GetRequired())

	// 混合重采样（15m -> 1h@15m 同时含 funding_rate + premium_index + mark_basis）：
	// HasShiftedRule()==true 时，funding_rate 走整点平移窗口 [08:00, 09:00) 求和，
	// 而 premium_index / mark_basis 仍走主桶 [08:15, 09:15) 取最后一根（09:00），绝不误入平移窗口取 08:45。
	mixedCols := map[string]storagepb.FieldValueType{
		"open":                   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"high":                   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"low":                    storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"close":                  storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume":                 storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldFundingRate:  storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldPremiumIndex: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldMarkBasis:    storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
	}
	mixedRules, err := ResolveTaskRules(mixedCols, []string{"open", "high", "low", "close", "volume", domain.FieldFundingRate, domain.FieldPremiumIndex, domain.FieldMarkBasis})
	require.NoError(t, err)
	mixedSpec := TaskSpec{
		TaskID: "resample-mixed", SpaceID: "crypto",
		SourceDatasetID: "dataset_src", SourceFrequency: srcFreq, SourceSeriesTag: "venue:binance",
		TargetDatasetID: "dataset_dst_mixed", TargetFrequency: dstFreq, Rules: mixedRules,
	}
	require.True(t, mixedSpec.HasShiftedRule())
	t0800 := bStart.Add(-15 * time.Minute)
	makeMixedBar := func(at time.Time, closeVal, funding, prem, mark float64) SourceBar {
		return SourceBar{
			SpaceID: "crypto", DatasetID: "dataset_src", SubjectID: "BTC-USDT",
			Frequency: "15m", DataTime: at, SeriesTag: "venue:binance",
			Values: map[string]FieldValue{
				"open": {Float: closeVal}, "high": {Float: closeVal}, "low": {Float: closeVal}, "close": {Float: closeVal}, "volume": {Float: 1},
				domain.FieldFundingRate:  {Float: funding},
				domain.FieldPremiumIndex: {Float: prem},
				domain.FieldMarkBasis:    {Float: mark},
			},
		}
	}
	mixedRes, err := Aggregate(mixedSpec, "BTC-USDT", bucket, expected, []SourceBar{
		makeMixedBar(t0800, 99, 0.0004, 0.0099, 0.0099),        // 仅在平移窗口内
		makeMixedBar(expected[0], 100, 0.0000, 0.0010, 0.001),  // 08:15
		makeMixedBar(expected[1], 101, 0.0000, 0.0020, 0.002),  // 08:30
		makeMixedBar(expected[2], 102, 0.0000, 0.0030, 0.003),  // 08:45（平移窗口末根）
		makeMixedBar(expected[3], 103, 0.0009, -0.0007, 0.004), // 09:00（主桶末根）
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0004, mixedRes.Values[domain.FieldFundingRate].Float, 1e-12, "funding_rate 应取整点平移窗口 [08:00, 09:00) 之和（不含 09:00）")
	require.InDelta(t, -0.0007, mixedRes.Values[domain.FieldPremiumIndex].Float, 1e-12, "premium_index 应取主桶末根 09:00 而非平移末根 08:45")
	require.InDelta(t, 0.004, mixedRes.Values[domain.FieldMarkBasis].Float, 1e-12, "mark_basis 应取主桶末根 09:00 而非平移末根 08:45")
}
