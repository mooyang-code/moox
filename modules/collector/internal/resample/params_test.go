package resample

import (
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

func parseResampleParams(t *testing.T, source, target string, overrides string) *domain.CollectParams {
	t.Helper()
	raw := `{"source_dataset_id":"dataset_source","source_frequency":"` + source + `","source_series_tag":"venue:binance","target_frequency":"` + target + `"` + overrides + `}`
	params, err := domain.ParseCollectParams(raw, "kline_resample")
	require.NoError(t, err)
	return params
}

func TestValidateTaskParamsAcceptsTaskOwnedTargetWithoutFrequencySuffix(t *testing.T) {
	// 结果 Dataset ID 由任务派生，不带频率后缀；这是启动时清单刷新曾因后缀检查失败的场景。
	require.NoError(t, ValidateTaskParamsForSource(sourceInfoForSpace("crypto"), parseResampleParams(t, "1h", "4h", ""), "dataset_target"))
}

// 归约规则表之外的字段（如 basis）和源数据集不含的可选列（如不含 funding_rate 时的 funding_rate）只有显式选择时才拒绝；
// 源数据集含 funding_rate 列时允许选择 funding_rate。
func TestValidateTaskParamsRejectsNonReducibleField(t *testing.T) {
	require.NoError(t, ValidateTaskParamsForSource(sourceInfoForSpace("crypto"), parseResampleParams(t, "1h", "4h", `,"output_fields":["close"]`), "dataset_target"))
	err := ValidateTaskParamsForSource(sourceInfoForSpace("crypto"), parseResampleParams(t, "1h", "4h", `,"output_fields":["close","funding_rate"]`), "dataset_target")
	require.ErrorContains(t, err, "funding_rate")

	withFunding := sourceInfoForSpace("crypto")
	withFunding.ColumnTypes["funding_rate"] = storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE
	require.NoError(t, ValidateTaskParamsForSource(withFunding, parseResampleParams(t, "15m", "1h@15m", `,"output_fields":["open","high","low","close","volume","funding_rate"]`), "dataset_target"))

	err = ValidateTaskParamsForSource(withFunding, parseResampleParams(t, "1h", "4h", `,"output_fields":["close","basis"]`), "dataset_target")
	require.ErrorContains(t, err, "basis")
}

func TestValidateTaskParamsRejectsInvalidPairAndIdentity(t *testing.T) {
	tests := []struct {
		name      string
		source    string
		target    string
		targetID  string
		overrides string
		want      string
	}{
		{name: "same dataset", source: "1h", target: "4h", targetID: "dataset_same", overrides: `,"source_dataset_id":"dataset_same"`, want: "must differ"},
		{name: "missing series", source: "1h", target: "4h", targetID: "dataset_target", overrides: `,"source_series_tag":""`, want: "source_series_tag"},
		{name: "calendar target", source: "1h", target: "1w", targetID: "dataset_target", want: "cannot be resampled"},
		{name: "target not larger", source: "1h", target: "1h", targetID: "dataset_target", want: "必须大于"},
		{name: "bad dataset id", source: "1h", target: "4h", targetID: "target", want: "dataset_"},
		{name: "not a multiple", source: "30m", target: "45m", targetID: "dataset_target", want: "整数倍"},
		{name: "offset not multiple of source", source: "30m", target: "1h@15m", targetID: "dataset_target", want: "偏移 15 分不是源周期 30m 的整数倍"},
		{name: "hour source to offset 4h", source: "1h", target: "4h@15m", targetID: "dataset_target", want: "偏移 15 分不是源周期 1h 的整数倍"},
		{name: "offset source to zero offset target", source: "1h@15m", target: "4h", targetID: "dataset_target", want: "整数倍"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorContains(t, ValidateTaskParamsForSource(sourceInfoForSpace("crypto"), parseResampleParams(t, tt.source, tt.target, tt.overrides), tt.targetID), tt.want)
		})
	}
}

func TestValidateTaskParamsEpochAcceptsNonStandardDivisorsOfOneDay(t *testing.T) {
	src := sourceInfoForSpace("crypto")
	for _, pair := range [][2]string{{"5m", "45m"}, {"15m", "45m"}, {"1m", "45m"}, {"5m", "2h"}, {"1h", "12h"}, {"15m", "1d"}} {
		require.NoError(t, ValidateTaskParamsForSource(src, parseResampleParams(t, pair[0], pair[1], ""), "dataset_target"), "%s→%s", pair[0], pair[1])
	}
}

func TestValidateTaskParamsSessionDatasetRejectsPeriodsThatDoNotDivideSessions(t *testing.T) {
	src := sourceInfoForSpace("stockcn")
	err := ValidateTaskParamsForSource(src, parseResampleParams(t, "1m", "45m", ""), "dataset_target")
	require.ErrorContains(t, err, "09:30–11:30")
	require.ErrorContains(t, err, "可选的日内周期")
	require.ErrorContains(t, ValidateTaskParamsForSource(src, parseResampleParams(t, "1m", "4h", ""), "dataset_target"), "不能整除")
	// 源周期除不尽时段同样拒绝。
	require.ErrorContains(t, ValidateTaskParamsForSource(src, parseResampleParams(t, "45m", "1d", ""), "dataset_target"), "不能整除")

	for _, pair := range [][2]string{{"1m", "5m"}, {"1m", "1h"}, {"5m", "30m"}, {"15m", "2h"}, {"1m", "1d"}, {"1h", "1d"}} {
		require.NoError(t, ValidateTaskParamsForSource(src, parseResampleParams(t, pair[0], pair[1], ""), "dataset_target"), "%s→%s", pair[0], pair[1])
	}
}

func TestValidateTaskParamsRejectsUnknownSessionCalendar(t *testing.T) {
	unknownCal := storagesource.DatasetInfo{
		Alignment:   "session",
		Attributes:  map[string]string{"calendar": "jp_stock"},
		ColumnTypes: ohlcvColumnTypes(),
	}
	require.ErrorContains(t, ValidateTaskParamsForSource(unknownCal, parseResampleParams(t, "1m", "5m", ""), "dataset_target"), "交易日历")
}

// 重采样只允许选择“标准归约规则表 ∩ 源数据集活跃列”内的输出字段：拒绝 close_time、源数据集缺失的可选列与未知字段。
func TestValidateTaskParamsRejectsUnsupportedOutputFields(t *testing.T) {
	cryptoSrc := sourceInfoForSpace("crypto")
	stockSrc := sourceInfoForSpace("stockcn")
	stockSrc.ColumnTypes = stockSelectedColumnTypes()
	ohlcvSrc := storagesource.DatasetInfo{Alignment: "epoch_utc", ColumnTypes: ohlcvColumnTypes()}

	require.NoError(t, ValidateTaskParamsForSource(cryptoSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["open","close","quote_volume","trade_num"]`), "dataset_target"))
	require.NoError(t, ValidateTaskParamsForSource(stockSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["open","close","volume","amount"]`), "dataset_target"))
	require.NoError(t, ValidateTaskParamsForSource(ohlcvSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["open","high","low","close","volume"]`), "dataset_target"))

	require.ErrorContains(t, ValidateTaskParamsForSource(cryptoSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["close","close_time"]`), "dataset_target"), "close_time")
	require.ErrorContains(t, ValidateTaskParamsForSource(cryptoSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["close","amount"]`), "dataset_target"), "amount")
	require.ErrorContains(t, ValidateTaskParamsForSource(stockSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["close","close_time"]`), "dataset_target"), "close_time")
	require.ErrorContains(t, ValidateTaskParamsForSource(stockSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["close","quote_volume"]`), "dataset_target"), "quote_volume")
	require.ErrorContains(t, ValidateTaskParamsForSource(stockSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["close","trade_num"]`), "dataset_target"), "trade_num")
	require.ErrorContains(t, ValidateTaskParamsForSource(ohlcvSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["close","amount"]`), "dataset_target"), "amount")
	require.ErrorContains(t, ValidateTaskParamsForSource(cryptoSrc, parseResampleParams(t, "1m", "5m", `,"output_fields":["close","unknown_col"]`), "dataset_target"), "unknown_col")
}

func TestValidateTaskParamsOffsetAcceptanceAndRejection(t *testing.T) {
	cryptoSrc := sourceInfoForSpace("crypto")
	for _, pair := range [][2]string{
		{"5m", "1h@15m"},
		{"15m", "1h@15m"},
		{"15m", "1H@15m"},
		{"15m", "4h@120m"},
		{"1h@15m", "4h@15m"},
		{"1h@15m", "4h@75m"},
	} {
		require.NoError(t, ValidateTaskParamsForSource(cryptoSrc, parseResampleParams(t, pair[0], pair[1], ""), "dataset_target"), "%s -> %s", pair[0], pair[1])
	}

	// session（A 股等）市场不支持 K 线偏移，直接拒绝。
	stockSrc := sourceInfoForSpace("stockcn")
	err := ValidateTaskParamsForSource(stockSrc, parseResampleParams(t, "15m", "1h@15m", ""), "dataset_target")
	require.ErrorIs(t, err, barclock.ErrOffsetNotSupported)
	require.ErrorContains(t, err, "交易时段市场不支持 K 线偏移")
}
