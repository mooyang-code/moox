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

// 持仓量与多空比 5 列重采样规则验证：
//   - 全部登记在 StandardFieldRules（ReduceLast、Nullable=true、NonNegative=true、不走 AlignEpochBucket 整点平移）；
//   - 15m -> 1h@15m 取主桶最后一根快照；最后一根缺值输出 NULL（绝不伪造 0.0）；负数被 NonNegative 拒绝；
//   - Catalog 建目标列保留中文显示名、合约指标分组与 fill=prev 属性；
//   - 与 funding_rate 同框重采样时，funding_rate 走平移窗口、OI/多空比走主桶末根。
func TestOIFieldsResampleReduceLastNonNegativeCatalogAndOffset(t *testing.T) {
	srcFreq, err := ParseFixedFrequency("15m")
	require.NoError(t, err)
	dstFreq, err := ParseFixedFrequency("1h@15m")
	require.NoError(t, err)

	oiFields := []struct {
		id   string
		name string
	}{
		{domain.FieldOpenInterest, "持仓量（币）"},
		{domain.FieldOIValue, "持仓价值（USD）"},
		{domain.FieldLSAccountRatio, "全市场多空人数比"},
		{domain.FieldTopLSAccountRatio, "大户多空人数比"},
		{domain.FieldTopLSPositionRatio, "大户多空持仓比"},
	}
	colTypes := map[string]storagepb.FieldValueType{
		"open":   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"high":   storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"low":    storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"close":  storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
	}
	colAttrs := map[string]map[string]string{}
	reqFields := []string{"open", "high", "low", "close", "volume"}
	for _, f := range oiFields {
		rule, ok := StandardFieldRule(f.id)
		require.True(t, ok, f.id)
		require.Equal(t, ReduceLast, rule.Op, f.id)
		require.True(t, rule.Nullable, f.id)
		require.True(t, rule.NonNegative, f.id)
		require.False(t, rule.AlignEpochBucket, f.id)
		colTypes[f.id] = storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE
		colAttrs[f.id] = map[string]string{"fill": "prev"}
		reqFields = append(reqFields, f.id)
	}

	rules, err := ResolveTaskRules(colTypes, reqFields)
	require.NoError(t, err)
	spec := TaskSpec{
		TaskID: "resample-oi", SpaceID: "crypto",
		SourceDatasetID: "dataset_src", SourceFrequency: srcFreq, SourceSeriesTag: "venue:binance",
		TargetDatasetID: "dataset_dst", TargetFrequency: dstFreq, Rules: rules,
	}
	require.False(t, spec.HasShiftedRule(), "持仓量与多空比不走整点平移窗口")

	bStart := time.Date(2026, 12, 31, 8, 15, 0, 0, time.UTC)
	bucket := barclock.Bucket{Key: bStart, Start: bStart, End: bStart.Add(time.Hour)}
	expected := []time.Time{bStart, bStart.Add(15 * time.Minute), bStart.Add(30 * time.Minute), bStart.Add(45 * time.Minute)}
	makeBar := func(at time.Time, oi, oiVal, lsAcc, topAcc, topPos float64) SourceBar {
		return SourceBar{
			SpaceID: "crypto", DatasetID: "dataset_src", SubjectID: "BTC-USDT",
			Frequency: "15m", DataTime: at, SeriesTag: "venue:binance",
			Values: map[string]FieldValue{
				"open": {Float: 100}, "high": {Float: 102}, "low": {Float: 99}, "close": {Float: 101}, "volume": {Float: 10},
				domain.FieldOpenInterest:       {Float: oi},
				domain.FieldOIValue:            {Float: oiVal},
				domain.FieldLSAccountRatio:     {Float: lsAcc},
				domain.FieldTopLSAccountRatio:  {Float: topAcc},
				domain.FieldTopLSPositionRatio: {Float: topPos},
			},
		}
	}

	// 1. 正常聚合：取最后一根（09:00）快照。
	res, err := Aggregate(spec, "BTC-USDT", bucket, expected, []SourceBar{
		makeBar(expected[0], 1000, 5.0e7, 1.10, 1.20, 0.90),
		makeBar(expected[1], 1010, 5.1e7, 1.15, 1.25, 0.92),
		makeBar(expected[2], 1020, 5.2e7, 1.20, 1.30, 0.95),
		makeBar(expected[3], 1050, 5.5e7, 1.35, 1.45, 1.05),
	})
	require.NoError(t, err)
	require.InDelta(t, 1050, res.Values[domain.FieldOpenInterest].Float, 1e-12)
	require.InDelta(t, 5.5e7, res.Values[domain.FieldOIValue].Float, 1e-6)
	require.InDelta(t, 1.35, res.Values[domain.FieldLSAccountRatio].Float, 1e-12)
	require.InDelta(t, 1.45, res.Values[domain.FieldTopLSAccountRatio].Float, 1e-12)
	require.InDelta(t, 1.05, res.Values[domain.FieldTopLSPositionRatio].Float, 1e-12)

	// 2. 最后一根缺 open_interest（从 map 删除）：输出 NULL 而非 0.0。
	lastMissing := makeBar(expected[3], 0, 5.5e7, 1.35, 1.45, 1.05)
	delete(lastMissing.Values, domain.FieldOpenInterest)
	resNull, err := Aggregate(spec, "BTC-USDT", bucket, expected, []SourceBar{
		makeBar(expected[0], 1000, 5.0e7, 1.10, 1.20, 0.90),
		makeBar(expected[1], 1010, 5.1e7, 1.15, 1.25, 0.92),
		makeBar(expected[2], 1020, 5.2e7, 1.20, 1.30, 0.95),
		lastMissing,
	})
	require.NoError(t, err)
	require.True(t, resNull.Values[domain.FieldOpenInterest].Null, "最后一根缺值时必须输出 NULL 而非 0")
	require.InDelta(t, 5.5e7, resNull.Values[domain.FieldOIValue].Float, 1e-6)

	// 3. NonNegative 校验：Aggregate 的 validateSourceBarValues 拒绝负值 open_interest。
	_, err = Aggregate(spec, "BTC-USDT", bucket, expected, []SourceBar{
		makeBar(expected[0], 1000, 5.0e7, 1.10, 1.20, 0.90),
		makeBar(expected[1], 1010, 5.1e7, 1.15, 1.25, 0.92),
		makeBar(expected[2], 1020, 5.2e7, 1.20, 1.30, 0.95),
		makeBar(expected[3], -5, 5.5e7, 1.35, 1.45, 1.05),
	})
	require.ErrorContains(t, err, "must not be negative", "负数 open_interest 应被 NonNegative 校验拒绝")

	// 4. Catalog 建列：保留中文显示名、合约指标分组与 fill=prev 属性。
	meta := newCatalogMetadataFake("")
	catalog := &Catalog{Metadata: meta, View: catalogViewStateFake{metadata: meta}}
	task := domain.CollectionTask{
		SpaceID: "crypto", TaskID: "resample-oi", TaskName: "永续持仓 1h@15m",
		DataType: "kline_resample", ResultDatasetID: "dataset_resample_oi",
	}
	params, err := domain.ParseCollectParams(
		`{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m","output_fields":["open","high","low","close","volume","open_interest","oi_value","ls_account_ratio","top_ls_account_ratio","top_ls_position_ratio"]}`,
		"kline_resample",
	)
	require.NoError(t, err)
	source := storagesource.DatasetInfo{
		DataSourceID: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES,
		Status: "active", Freq: "15m", Alignment: "epoch_utc",
		SubjectTags: []string{"binance_swap"}, Attributes: map[string]string{"market_type": "swap"},
		ColumnTypes: colTypes, ColumnAttributes: colAttrs,
	}
	require.NoError(t, catalog.PrepareTarget(context.Background(), task, params, source))
	colsByName := map[string]*storagepb.DatasetColumn{}
	for _, col := range meta.datasetColumns[task.ResultDatasetID] {
		colsByName[col.GetColumnName()] = col
	}
	for _, f := range oiFields {
		col := colsByName[f.id]
		require.NotNil(t, col, f.id)
		require.Equal(t, f.name, col.GetDisplayName(), f.id)
		require.Equal(t, "合约指标", col.GetGroup(), f.id)
		require.Equal(t, map[string]string{"fill": "prev"}, col.GetAttributes(), f.id)
		require.False(t, col.GetRequired(), f.id)
	}

	// 5. 偏移混合重采样（15m -> 1h@15m 同时含 funding_rate + open_interest）：
	//    funding_rate 走平移窗口 [08:00, 09:00)，open_interest 走主桶 [08:15, 09:15) 末根 09:00。
	mixedCols := map[string]storagepb.FieldValueType{
		"open": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "high": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"low": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "close": storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume":                 storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldFundingRate:  storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldOpenInterest: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
	}
	mixedRules, err := ResolveTaskRules(mixedCols, []string{"open", "high", "low", "close", "volume", domain.FieldFundingRate, domain.FieldOpenInterest})
	require.NoError(t, err)
	mixedSpec := TaskSpec{
		TaskID: "resample-oi-mixed", SpaceID: "crypto",
		SourceDatasetID: "dataset_src", SourceFrequency: srcFreq, SourceSeriesTag: "venue:binance",
		TargetDatasetID: "dataset_dst_mixed", TargetFrequency: dstFreq, Rules: mixedRules,
	}
	require.True(t, mixedSpec.HasShiftedRule())
	t0800 := bStart.Add(-15 * time.Minute)
	makeMixed := func(at time.Time, fr, oi float64) SourceBar {
		return SourceBar{
			SpaceID: "crypto", DatasetID: "dataset_src", SubjectID: "BTC-USDT",
			Frequency: "15m", DataTime: at, SeriesTag: "venue:binance",
			Values: map[string]FieldValue{
				"open": {Float: 100}, "high": {Float: 101}, "low": {Float: 99}, "close": {Float: 100}, "volume": {Float: 1},
				domain.FieldFundingRate:  {Float: fr},
				domain.FieldOpenInterest: {Float: oi},
			},
		}
	}
	mixedRes, err := Aggregate(mixedSpec, "BTC-USDT", bucket, expected, []SourceBar{
		makeMixed(t0800, 0.0003, 1990),       // 仅在平移窗口内
		makeMixed(expected[0], 0.0, 2000),    // 08:15
		makeMixed(expected[1], 0.0, 2010),    // 08:30
		makeMixed(expected[2], 0.0, 2020),    // 08:45（平移窗口末根）
		makeMixed(expected[3], 0.0008, 2099), // 09:00（主桶末根）
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0003, mixedRes.Values[domain.FieldFundingRate].Float, 1e-12)
	require.InDelta(t, 2099.0, mixedRes.Values[domain.FieldOpenInterest].Float, 1e-12, "open_interest 必须取主桶末根 09:00 而非平移末根 08:45")
}
