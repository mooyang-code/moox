package command

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupArchiveDataTestServer(t *testing.T, handler http.Handler) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	prevHost := archiveImportWorkerHost
	archiveImportWorkerHost = func(string) (string, error) { return "factor", nil }
	t.Cleanup(func() { archiveImportWorkerHost = prevHost })

	prevGateway := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) {
		return &archiveImportGateway{}, nil
	}
	t.Cleanup(func() { openCommandGateway = prevGateway })

	prevDial := dialArchiveDataPort
	dialArchiveDataPort = func(ctx context.Context, _ commandGateway, hostID string) (net.Conn, error) {
		assert.Equal(t, "factor", hostID)
		var dialer net.Dialer
		return dialer.DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	t.Cleanup(func() { dialArchiveDataPort = prevDial })
}

func TestArchivePartitionsDownloadVerifiesSHA256AndPreviewsOverwrite(t *testing.T) {
	payload := []byte("data_time,subject_id,close\n2026-10-01T00:00:00Z,BTC-USDT,65000\n")
	sum := sha256.Sum256(payload)
	validSHA := hex.EncodeToString(sum[:])

	tamper := false
	hits := 0
	setupArchiveDataTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		assert.Equal(t, "/v1/partition", r.URL.Path)
		assert.Equal(t, "crypto", r.URL.Query().Get("space"))
		assert.Equal(t, "kline_1m", r.URL.Query().Get("dataset"))
		assert.Equal(t, "2026-10", r.URL.Query().Get("partition"))
		if tamper {
			w.Header().Set(archiveSHA256Header, "0000000000000000000000000000000000000000000000000000000000000000")
		} else {
			w.Header().Set(archiveSHA256Header, validSHA)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))

	dir := t.TempDir()
	outPath := filepath.Join(dir, "part.csv.gz")

	// 1. 正常流式下载 + SHA-256 校验通过
	cmd := newArchivePartitionsDownloadCommand()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--space-id", "crypto", "--dataset-id", "kline_1m", "--partition", "2026-10", "--output", outPath})
	require.NoError(t, cmd.Execute())

	var result map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), stdout.String())
	assert.Equal(t, outPath, result["path"])
	assert.Equal(t, float64(len(payload)), result["bytes"])
	assert.Equal(t, validSHA, result["sha256"])
	assert.Equal(t, true, result["verified"])
	gotBytes, err := os.ReadFile(outPath)
	require.NoError(t, err)
	assert.Equal(t, payload, gotBytes)

	// 2. 本地文件已存在且未带 --yes 时仅预览，不发 HTTP 请求也不覆盖
	hitsBefore := hits
	cmd = newArchivePartitionsDownloadCommand()
	stdout.Reset()
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--space-id", "crypto", "--dataset-id", "kline_1m", "--partition", "2026-10", "--output", outPath})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, hitsBefore, hits)
	assert.Contains(t, stdout.String(), `"preview": true`)

	// 3. 校验失败（响应头 SHA-256 与正文不符）时报错，并清理临时文件不落盘
	tamper = true
	badOut := filepath.Join(dir, "tampered.csv.gz")
	cmd = newArchivePartitionsDownloadCommand()
	stdout.Reset()
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--space-id", "crypto", "--dataset-id", "kline_1m", "--partition", "2026-10", "--output", badOut})
	err = cmd.Execute()
	require.ErrorContains(t, err, "SHA-256 校验失败")
	_, statErr := os.Stat(badOut)
	assert.True(t, os.IsNotExist(statErr), "校验失败不得生成目标文件")
	entries, readErr := os.ReadDir(dir)
	require.NoError(t, readErr)
	assert.Len(t, entries, 1, "临时文件必须被清理，只剩第一次成功下载的文件")
}

func TestArchiveRecentForwardsQueryParamsAndParsesError(t *testing.T) {
	failMode := false
	setupArchiveDataTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/recent", r.URL.Path)
		assert.Equal(t, "crypto", r.URL.Query().Get("space"))
		assert.Equal(t, "kline_1m", r.URL.Query().Get("dataset"))
		assert.Equal(t, "BTC-USDT", r.URL.Query().Get("subject"))
		assert.Equal(t, "2026-10-01T01:00:00Z", r.URL.Query().Get("before"))
		assert.Equal(t, "20", r.URL.Query().Get("limit"))
		w.Header().Set("Content-Type", "application/json")
		if failMode {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"msg":"该任务不在当前执行器上","success":false}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"columns":[{"name":"close","type":"double"}],"rows":[["65000"]]}`))
	}))

	cmd := newArchiveRecentCommand()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{
		"--space-id", "crypto",
		"--dataset-id", "kline_1m",
		"--subject", "BTC-USDT",
		"--before", "2026-10-01T01:00:00Z",
		"--limit", "20",
	})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, stdout.String(), `"65000"`)

	failMode = true
	cmd = newArchiveRecentCommand()
	stdout.Reset()
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{
		"--space-id", "crypto",
		"--dataset-id", "kline_1m",
		"--subject", "BTC-USDT",
		"--before", "2026-10-01T01:00:00Z",
		"--limit", "20",
	})
	err := cmd.Execute()
	require.ErrorContains(t, err, "HTTP 404")
	require.ErrorContains(t, err, "该任务不在当前执行器上")
}
