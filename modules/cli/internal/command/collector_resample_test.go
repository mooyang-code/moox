package command

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResampleCommandsValidateRequiredFlagsAndBuildRequests(t *testing.T) {
	gw := &rpcFakeGateway{response: `{"ret_info":{"code":0}}`}
	useRPCGateway(t, gw)

	_, _, err := runSpecCommand(t, specByPath(t, "collector", "resample", "backfill"), "--task-id", "t", "--from", "2026-10-01", "--to", "2026-10-02")
	require.ErrorContains(t, err, "--space-id")
	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "backfill"), "--space-id", "crypto")
	require.ErrorContains(t, err, "--task-id")
	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "backfill"), "--space-id", "crypto", "--task-id", "t")
	require.ErrorContains(t, err, "--from")
	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "backfill"), "--space-id", "crypto", "--task-id", "t", "--from", "2026-10-01")
	require.ErrorContains(t, err, "--to")
	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "jobs"))
	require.ErrorContains(t, err, "--space-id")
	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "show"), "--job-id", "j1")
	require.ErrorContains(t, err, "--space-id")
	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "show"), "--space-id", "crypto")
	require.ErrorContains(t, err, "--job-id")
	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "cancel"), "--space-id", "crypto")
	require.ErrorContains(t, err, "--job-id")
	assert.Zero(t, gw.calls)

	// 日期简写自动规范化为 UTC RFC3339，不给 --request-id 时自动生成。
	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "backfill"),
		"--space-id", "crypto", "--task-id", "t1", "--from", "2026-10-01", "--to", "2026-10-02T08:00", "--subjects", "BTC-USDT,ETH-USDT")
	require.NoError(t, err)
	assert.Equal(t, "SubmitKlineResampleJob", gw.method)
	var body map[string]any
	require.NoError(t, json.Unmarshal(gw.body, &body))
	assert.Equal(t, "crypto", body["space_id"])
	assert.Equal(t, "t1", body["task_id"])
	assert.Equal(t, "2026-10-01T00:00:00Z", body["start"])
	assert.Equal(t, "2026-10-02T08:00:00Z", body["end"])
	assert.Equal(t, []any{"BTC-USDT", "ETH-USDT"}, body["subjects"])
	assert.NotEmpty(t, body["request_id"])

	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "jobs"), "--space-id", "crypto", "--task-id", "t1", "--status", "running", "--limit", "10")
	require.NoError(t, err)
	assert.Equal(t, "ListKlineResampleJobs", gw.method)
	assert.JSONEq(t, `{"space_id":"crypto","task_id":"t1","status":"running","limit":10}`, string(gw.body))

	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "show"), "--space-id", "crypto", "--job-id", "j1")
	require.NoError(t, err)
	assert.Equal(t, "GetKlineResampleJob", gw.method)
	assert.JSONEq(t, `{"space_id":"crypto","job_id":"j1"}`, string(gw.body))

	_, _, err = runSpecCommand(t, specByPath(t, "collector", "resample", "cancel"), "--space-id", "crypto", "--job-id", "j1")
	require.NoError(t, err)
	assert.Equal(t, "CancelKlineResampleJob", gw.method)
	assert.JSONEq(t, `{"space_id":"crypto","job_id":"j1"}`, string(gw.body))

	// preview 支持 K 线偏移目标频率，且 help 说明包含 1h@15m 与 backfill-list 的 funding_fix 来源。
	previewSpec := specByPath(t, "collector", "resample", "preview")
	var targetFreqUsage string
	for _, f := range previewSpec.Flags {
		if f.Name == "target-frequency" {
			targetFreqUsage = f.Usage
		}
	}
	assert.Contains(t, targetFreqUsage, "1h@15m")
	_, _, err = runSpecCommand(t, previewSpec, "--space-id", "crypto", "--source-task-id", "t_src", "--target-frequency", "1h@15m")
	require.NoError(t, err)
	assert.Equal(t, "PreviewKlineResampleSource", gw.method)
	assert.JSONEq(t, `{"space_id":"crypto","source_task_id":"t_src","target_frequency":"1h@15m"}`, string(gw.body))

	backfillListSpec := specByPath(t, "collector", "kline", "backfill-list")
	var sourceUsage string
	for _, f := range backfillListSpec.Flags {
		if f.Name == "source" {
			sourceUsage = f.Usage
		}
	}
	assert.Contains(t, sourceUsage, "funding_fix")
	_, _, err = runSpecCommand(t, backfillListSpec, "--space-id", "crypto", "--source", "funding_fix")
	require.NoError(t, err)
	assert.Equal(t, "ListKlineBackfills", gw.method)
	assert.JSONEq(t, `{"space_id":"crypto","source":"funding_fix","page":{"page":1,"size":50}}`, string(gw.body))
}
