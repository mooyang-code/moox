package command

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFactorLocalFunctionsCheckAndEval(t *testing.T) {
	dir := t.TempDir()
	libPath := filepath.Join(dir, "lib.yaml")
	libYAML := `- factor_id: ma
  name: 均值
  spec: |
    params: {window: {type: int, min: 1, max: 5, default: 2}}
    output: ts_mean(close, window)
`
	require.NoError(t, os.WriteFile(libPath, []byte(libYAML), 0o600))

	barsPath := filepath.Join(dir, "bars.csv")
	barsCSV := "data_time,subject_id,close\n" +
		"2026-10-01T00:00:00Z,BTC-USDT,10\n" +
		"2026-10-01T00:45:00Z,BTC-USDT,20\n" +
		"2026-10-01T01:30:00Z,BTC-USDT,30\n"
	require.NoError(t, os.WriteFile(barsPath, []byte(barsCSV), 0o600))

	run := func(args ...string) (string, error) {
		cmd := newFactorLocalCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		cmd.SetContext(context.Background())
		err := cmd.Execute()
		return out.String(), err
	}

	// functions --json
	out, err := run("functions", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, `"ts_mean"`)

	// check
	out, err = run("check", "--library", libPath, "--factor-id", "ma")
	require.NoError(t, err)
	assert.Contains(t, out, `"ok":true`)
	assert.Contains(t, out, `"lookback":5`)

	// eval with 45m canonical frequency + custom param + output file
	outCSV := filepath.Join(dir, "out.csv")
	_, err = run("eval", "--library", libPath, "--factor-id", "ma", "--input", barsPath, "--freq", "45m", "--param", "ma.window=3", "--output", outCSV)
	require.NoError(t, err)
	raw, err := os.ReadFile(outCSV)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "2026-10-01T01:30:00Z,BTC-USDT,,20\n")

	// inspect --format json
	out, err = run("inspect", "--input", barsPath, "--columns", "close", "--format", "json")
	require.NoError(t, err)
	assert.Contains(t, out, `"column": "close"`)
	assert.Contains(t, out, `"inferred_frequency": "per_bar"`)

	// report --format json（在 5 标的 × 10 日数据上验证端到端 CLI 注册与参数透传）
	repCSV := filepath.Join(dir, "panel.csv")
	var panelBuf bytes.Buffer
	panelBuf.WriteString("data_time,subject_id,close,adj_factor,sw_l1\n")
	for d := 0; d < 10; d++ {
		ts := "2026-10-" + string([]byte{byte('0' + (d+1)/10), byte('0' + (d+1)%10)}) + "T00:00:00Z"
		for s := 1; s <= 5; s++ {
			px := float64(10*s) * (1 + 0.02*float64(d)*float64(s))
			panelBuf.WriteString(ts + ",S" + string(rune('0'+s)) + "," + json.Number(
				func() string {
					b, _ := json.Marshal(px)
					return string(b)
				}()).String() + ",1.0,G1\n")
		}
	}
	require.NoError(t, os.WriteFile(repCSV, panelBuf.Bytes(), 0o600))
	out, err = run("report", "--library", libPath, "--factor-id", "ma", "--input", repCSV, "--freq", "1d",
		"--horizons", "1,2", "--quantiles", "5", "--adj-col", "adj_factor", "--group-col", "sw_l1", "--format", "json")
	require.NoError(t, err)
	assert.Contains(t, out, `"factor_id": "ma"`)
	assert.Contains(t, out, `"adj_col": "adj_factor"`)
	assert.Contains(t, out, `"group_col": "sw_l1"`)

	// 边界参数校验：--quantiles 0、非法 --format、--fill-gaps=true 与 --no-fill-gaps 冲突均必须报错。
	_, err = run("report", "--library", libPath, "--input", repCSV, "--freq", "1d", "--quantiles", "0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--quantiles")

	_, err = run("report", "--library", libPath, "--input", repCSV, "--freq", "1d", "--format", "invalid")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--format")

	_, err = run("eval", "--library", libPath, "--factor-id", "ma", "--input", barsPath, "--freq", "45m", "--fill-gaps=true", "--no-fill-gaps")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "冲突")

	// stress --format json（不污染当前工作目录，使用独立 trial-log 并校验参数边界拦截）
	trialLog := filepath.Join(dir, "trials.jsonl")
	out, err = run("stress", "--library", libPath, "--factor-id", "ma", "--input", repCSV, "--freq", "1d",
		"--horizon", "1", "--quantiles", "5", "--adj-col", "adj_factor", "--group-col", "sw_l1",
		"--idea-id", "ma_cli_test", "--trial-log", trialLog, "--format", "json")
	require.NoError(t, err)
	assert.Contains(t, out, `"idea_id": "ma_cli_test"`)
	assert.Contains(t, out, `"de_magnitude"`)
	assert.Contains(t, out, `"param_scan"`)
	assert.Contains(t, out, `"trial_dsr"`)

	_, err = run("stress", "--library", libPath, "--input", repCSV, "--freq", "1d", "--horizon", "0", "--no-trial-log")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--horizon")

	_, err = run("stress", "--library", libPath, "--input", repCSV, "--freq", "1d", "--trials", "-1", "--no-trial-log")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--trials")

	_, err = run("stress", "--library", libPath, "--input", repCSV, "--freq", "1d", "--format", "csv", "--no-trial-log")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--format")
}

func TestFactorEngineSeriesInspectionRPCs(t *testing.T) {
	gateway := &rpcFakeGateway{response: `{"ret_info":{"code":0},"exists":true,"earliest":"2026-01-01T00:00:00Z","latest":"2026-10-01T00:00:00Z"}`}
	useRPCGateway(t, gateway)

	out, _, err := runSpecCommand(t, specByPath(t, "factor", "engine", "series-bounds"),
		"--space-id", "crypto", "--dataset-id", "kline_1m", "--frequency", "1m", "--subject-id", "BTC-USDT")
	require.NoError(t, err)
	assert.Equal(t, engineControl, gateway.service)
	assert.Equal(t, "GetSeriesBounds", gateway.method)
	assert.Empty(t, gateway.spaceID, "EngineControl 直接在请求体携带 space_id，不依赖空间头")
	var reqBody map[string]any
	require.NoError(t, json.Unmarshal(gateway.body, &reqBody))
	assert.Equal(t, "crypto", reqBody["space_id"])
	assert.Equal(t, "BTC-USDT", reqBody["subject_id"])
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &decoded))
	assert.Equal(t, true, decoded["exists"])

	_, _, err = runSpecCommand(t, specByPath(t, "factor", "engine", "series-fields"),
		"--space-id", "crypto", "--dataset-id", "kline_1m", "--frequency", "1m")
	require.NoError(t, err)
	assert.Equal(t, "GetSeriesFields", gateway.method)

	_, _, err = runSpecCommand(t, specByPath(t, "factor", "engine", "check-subject"),
		"--space-id", "crypto", "--dataset-id", "kline_1m", "--subject-id", "BTC-USDT")
	require.NoError(t, err)
	assert.Equal(t, "CheckSeriesSubject", gateway.method)
}
