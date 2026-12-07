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
