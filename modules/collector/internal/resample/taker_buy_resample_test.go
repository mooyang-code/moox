package resample

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

func TestTakerBuyFieldsResampleReduceSumAllPresentAndExcludeFromBaseKlineFields(t *testing.T) {
	// 1. 绝不进入全市场默认基础字段表 KlineOutputFields，但可通过 KlineOutputField 供合成任务建列。
	for _, base := range taskresult.KlineOutputFields {
		require.NotEqual(t, domain.FieldTakerBuyVolume, base.Name)
		require.NotEqual(t, domain.FieldTakerBuyQuoteVolume, base.Name)
	}
	for _, id := range []string{domain.FieldTakerBuyVolume, domain.FieldTakerBuyQuoteVolume} {
		spec, ok := taskresult.KlineOutputField(id)
		require.True(t, ok, id)
		require.Equal(t, taskresult.GroupTrading, spec.Group)
		rule, ok := StandardFieldRule(id)
		require.True(t, ok, id)
		require.Equal(t, ReduceSumAllPresent, rule.Op)
		require.True(t, rule.Nullable)
		require.True(t, rule.NonNegative)
		require.False(t, rule.AlignEpochBucket)
	}

	// 2. 5m -> 15m 聚合：全齐时精确求和；任一子根缺失（Null=true）时输出 NULL（绝不输出偏小部分和）；负值被拒绝。
	srcFreq, err := ParseFixedFrequency("5m")
	require.NoError(t, err)
	dstFreq, err := ParseFixedFrequency("15m")
	require.NoError(t, err)

	colTypes := map[string]storagepb.FieldValueType{
		"open":                          storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"high":                          storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"low":                           storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"close":                         storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume":                        storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldTakerBuyVolume:      storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		domain.FieldTakerBuyQuoteVolume: storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
	}
	rules, err := ResolveTaskRules(colTypes, nil)
	require.NoError(t, err)
	spec := TaskSpec{
		TaskID: "resample-taker", SpaceID: "crypto",
		SourceDatasetID: "dataset_src", SourceFrequency: srcFreq, SourceSeriesTag: "venue:binance|market:swap|source:swap_http",
		TargetDatasetID: "dataset_dst", TargetFrequency: dstFreq, Rules: rules,
	}

	bStart := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	bucket := barclock.Bucket{Key: bStart, Start: bStart, End: bStart.Add(15 * time.Minute)}
	expected := []time.Time{bStart, bStart.Add(5 * time.Minute), bStart.Add(10 * time.Minute)}
	barAt := func(at time.Time, tbv, tbq FieldValue) SourceBar {
		return SourceBar{
			SpaceID: "crypto", DatasetID: "dataset_src", SubjectID: "BTC-USDT",
			Frequency: "5m", DataTime: at, SeriesTag: spec.SourceSeriesTag,
			Values: map[string]FieldValue{
				"open": {Float: 100}, "high": {Float: 105}, "low": {Float: 98}, "close": {Float: 102}, "volume": {Float: 10},
				domain.FieldTakerBuyVolume:      tbv,
				domain.FieldTakerBuyQuoteVolume: tbq,
			},
		}
	}

	res, err := Aggregate(spec, "BTC-USDT", bucket, expected, []SourceBar{
		barAt(expected[0], FieldValue{Float: 4.5}, FieldValue{Float: 450.0}),
		barAt(expected[1], FieldValue{Float: 3.25}, FieldValue{Float: 330.5}),
		barAt(expected[2], FieldValue{Float: 6.0}, FieldValue{Float: 612.0}),
	})
	require.NoError(t, err)
	require.False(t, res.Values[domain.FieldTakerBuyVolume].Null)
	require.InDelta(t, 13.75, res.Values[domain.FieldTakerBuyVolume].Float, 1e-12)
	require.False(t, res.Values[domain.FieldTakerBuyQuoteVolume].Null)
	require.InDelta(t, 1392.5, res.Values[domain.FieldTakerBuyQuoteVolume].Float, 1e-12)

	// 中间缺一根 taker_buy_volume -> ReduceSumAllPresent 输出 NULL
	resNull, err := Aggregate(spec, "BTC-USDT", bucket, expected, []SourceBar{
		barAt(expected[0], FieldValue{Float: 4.5}, FieldValue{Float: 450.0}),
		barAt(expected[1], FieldValue{Null: true}, FieldValue{Float: 330.5}),
		barAt(expected[2], FieldValue{Float: 6.0}, FieldValue{Float: 612.0}),
	})
	require.NoError(t, err)
	require.True(t, resNull.Values[domain.FieldTakerBuyVolume].Null, "缺任意一根时必须合成为 NULL")
	require.False(t, resNull.Values[domain.FieldTakerBuyQuoteVolume].Null)

	// 负数被 NonNegative 拦截
	_, err = Aggregate(spec, "BTC-USDT", bucket, expected, []SourceBar{
		barAt(expected[0], FieldValue{Float: -1.0}, FieldValue{Float: 450.0}),
		barAt(expected[1], FieldValue{Float: 3.25}, FieldValue{Float: 330.5}),
		barAt(expected[2], FieldValue{Float: 6.0}, FieldValue{Float: 612.0}),
	})
	require.ErrorContains(t, err, "taker_buy_volume")
}
