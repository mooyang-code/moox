package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCollectParamsKlineContract(t *testing.T) {
	params, err := ParseCollectParams(`{"frequency":"60m","output_fields":["close","open","close"],"symbols_per_function":20,"allowed_lateness_seconds":30}`, DataTypeKline)
	require.NoError(t, err)
	require.NoError(t, params.ValidateKline())
	assert.Equal(t, "1h", params.Frequency)
	assert.Equal(t, []string{"close", "open"}, params.OutputFields)
	assert.Equal(t, 20, params.SymbolsPerFunction)
	assert.Equal(t, 30, params.AllowedLatenessSeconds)
}

func TestParseCollectParamsRejectsRemovedFields(t *testing.T) {
	for _, raw := range []string{
		`{"provider":"binance"}`,
		`{"market_type":"spot"}`,
		`{"market_id":"crypto"}`,
		`{"instrument_type":"spot"}`,
		`{"source_id":"binance"}`,
		`{"series_tag":"venue:binance"}`,
		`{"subject_tags":["binance_spot"]}`,
		`{"target_dataset_id":"target-kline"}`,
		`{"alignment":"epoch_utc"}`,
		`{"exchange":"binance"}`,
		`{"market":"spot"}`,
		`{"symbol":"BTC-USDT"}`,
		`{"interval":"1m"}`,
		`{"collector":{"exchange":"binance"}}`,
		`{"target":{"job_type":"collect.binance.kline"}}`,
		`{"schedule":{"timezone":"Asia/Shanghai"}}`,
		`{"objects":["BTCUSDT"]}`,
	} {
		_, err := ParseCollectParams(raw, DataTypeKline)
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), "unknown field")
	}
}

func TestCollectParamsValidateKlineRequiresValidFrequency(t *testing.T) {
	params, err := ParseCollectParams(`{"frequency":"bad"}`, DataTypeKline)
	require.NoError(t, err)
	require.Error(t, params.ValidateKline())

	empty, err := ParseCollectParams(`{}`, DataTypeKline)
	require.NoError(t, err)
	require.ErrorContains(t, empty.ValidateKline(), "frequency")
}

func TestParseCollectParamsInvalidJSONReturnsError(t *testing.T) {
	_, err := ParseCollectParams("{", DataTypeKline)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "parse collect params")
}

func TestCollectParamsValidateKlineUsesWholeMinuteIntervals(t *testing.T) {
	tests := []struct {
		name     string
		interval string
		wantErr  string
	}{
		{name: "go duration", interval: "90m"},
		{name: "day duration", interval: "2d"},
		{name: "week duration", interval: "1w"},
		{name: "month duration", interval: "1mo"},
		{name: "shorter than one minute", interval: "30s", wantErr: "whole minutes"},
		{name: "fractional minute", interval: "90s", wantErr: "whole minutes"},
		{name: "zero days", interval: "0d", wantErr: "positive"},
		{name: "fractional days", interval: "1.5d", wantErr: "positive"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, err := ParseCollectParams(`{"frequency":"`+tt.interval+`"}`, DataTypeKline)
			require.NoError(t, err)

			err = params.ValidateKline()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestParseCollectParamsAcceptsKlineResampleContract(t *testing.T) {
	params, err := ParseCollectParams(`{
		"source_task_id":" src-task ",
		"source_dataset_id":" dataset_binance_kline_1m ",
		"source_frequency":"60m",
		"source_series_tag":" venue:binance ",
		"target_frequency":"240m"
	}`, "kline_resample")
	require.NoError(t, err)

	assert.Equal(t, "src-task", params.SourceTaskID)
	assert.Equal(t, "dataset_binance_kline_1m", params.SourceDatasetID)
	assert.Equal(t, "1h", params.SourceFrequency)
	assert.Equal(t, "venue:binance", params.SourceSeriesTag)
	assert.Equal(t, "4h", params.TargetFrequency)
}

func TestParseCollectParamsRejectsResampleRemovedFields(t *testing.T) {
	for _, raw := range []string{
		`{"source_dataset_id":"s","source_frequency":"1m","target_frequency":"4h","alignment":"epoch_utc"}`,
		`{"source_dataset_id":"s","source_frequency":"1m","target_frequency":"4h","repair_lookback_buckets":3}`,
		`{"source_dataset_id":"s","source_frequency":"1m","target_frequency":"4h","settle_delay_ms":1000}`,
		`{"source_dataset_id":"s","source_frequency":"1m","target_frequency":"4h","target_dataset_id":"target"}`,
	} {
		_, err := ParseCollectParams(raw, "kline_resample")
		require.ErrorContains(t, err, "unknown field", raw)
	}
}

func TestKlineResampleCanonicalJSON(t *testing.T) {
	params, err := ParseCollectParams(`{"source_dataset_id":"source","source_frequency":"60m","source_series_tag":"venue:binance","target_frequency":"240m"}`, "kline_resample")
	require.NoError(t, err)
	raw, err := params.CanonicalJSON()
	require.NoError(t, err)
	assert.Contains(t, raw, `"source_frequency":"1h"`)
	assert.Contains(t, raw, `"target_frequency":"4h"`)
	assert.NotContains(t, raw, "target_dataset_id")
}

func TestKlineResampleAcceptsSourceTaskID(t *testing.T) {
	params, err := ParseCollectParams(`{"source_task_id":"src-task","target_frequency":"45m"}`, "kline_resample")
	require.NoError(t, err)
	assert.Equal(t, "src-task", params.SourceTaskID)
	_, err = ParseCollectParams(`{"source_task_id":"src-task","frequency":"1m"}`, DataTypeKline)
	require.Error(t, err, "source_task_id 只用于合成任务")
}

func TestParseCollectParamsHandlesOffsetResampleAndRejectsDirectOffset(t *testing.T) {
	// 合成任务：TargetFrequency 与非空 SourceFrequency 走 ParseBar 归一，空 SourceFrequency（按 source_task_id 创建）跳过。
	fromTask, err := ParseCollectParams(`{"source_task_id":"src-15m","target_frequency":"1H@15m"}`, "kline_resample")
	require.NoError(t, err)
	assert.Empty(t, fromTask.SourceFrequency)
	assert.Equal(t, "1h@15m", fromTask.TargetFrequency)

	chained, err := ParseCollectParams(`{"source_dataset_id":"ds","source_frequency":"1H@15m","source_series_tag":"venue:binance","target_frequency":"4h@120m"}`, "kline_resample")
	require.NoError(t, err)
	assert.Equal(t, "1h@15m", chained.SourceFrequency)
	assert.Equal(t, "4h@2h", chained.TargetFrequency)

	zeroOff, err := ParseCollectParams(`{"source_task_id":"src-15m","target_frequency":"1h@0m"}`, "kline_resample")
	require.NoError(t, err)
	assert.Equal(t, "1h", zeroOff.TargetFrequency)

	// 规范 JSON 去重：1H@15m 与 1h@15m 生成一致 JSON。
	upper, err := ParseCollectParams(`{"source_dataset_id":"ds","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1H@15m"}`, "kline_resample")
	require.NoError(t, err)
	lower, err := ParseCollectParams(`{"source_dataset_id":"ds","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`, "kline_resample")
	require.NoError(t, err)
	upperJSON, err := upper.CanonicalJSON()
	require.NoError(t, err)
	lowerJSON, err := lower.CanonicalJSON()
	require.NoError(t, err)
	assert.Equal(t, lowerJSON, upperJSON)

	// 合成任务非法频率解析失败直接报错（不再原样返回）。
	for _, raw := range []string{
		`{"source_task_id":"src","target_frequency":""}`,
		`{"source_task_id":"src","target_frequency":"1h@60m"}`,
		`{"source_task_id":"src","target_frequency":"1d@16h"}`,
		`{"source_task_id":"src","target_frequency":"30s@10s"}`,
		`{"source_dataset_id":"ds","source_frequency":"bad","target_frequency":"1h"}`,
	} {
		_, err := ParseCollectParams(raw, "kline_resample")
		require.Error(t, err, raw)
	}

	// 直采任务遇 @ 报明确中文提示。
	for _, raw := range []string{`{"frequency":"1h@15m"}`, `{"frequency":"1H@15m"}`, `{"frequency":"1h@0m"}`} {
		_, err := ParseCollectParams(raw, DataTypeKline)
		require.ErrorIs(t, err, ErrOffsetKlineDirectOnly, raw)
		require.ErrorContains(t, err, "偏移 K 线只能由合成产出，请先建直采任务，再建合成任务")
	}
	direct := &CollectParams{Frequency: "1h@15m"}
	require.ErrorIs(t, direct.ValidateKline(), ErrOffsetKlineDirectOnly)
}
