package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeEngineConfig 以仓库里的示例配置为底，把缺口日志目录指到临时目录。
func writeEngineConfig(t *testing.T, logDir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "engine.yaml"))
	require.NoError(t, err)
	text := strings.Replace(string(raw), "log_dir: ./data/gap", "log_dir: "+logDir, 1)
	require.NotEqual(t, string(raw), text, "示例配置里应有 log_dir")
	path := filepath.Join(t.TempDir(), "engine.yaml")
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	return path
}

func TestResetGapLogRemovesLogFilesOnlyWhenEngineIsStoppedAndConfirmed(t *testing.T) {
	logDir := t.TempDir()
	logFile := filepath.Join(logDir, "factor-gap-202610.jsonl")
	require.NoError(t, os.WriteFile(logFile, []byte("{}\n"), 0o640))
	config := writeEngineConfig(t, logDir)
	stopped := "127.0.0.1:1" // 没有进程监听

	var out bytes.Buffer
	err := run([]string{"reset-gap-log", "--config", config, "--health-addr", stopped}, &out)
	require.ErrorContains(t, err, "--yes")
	require.FileExists(t, logFile, "没有确认时不删")

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	err = run([]string{"reset-gap-log", "--config", config, "--health-addr", listener.Addr().String(), "--yes"}, &out)
	require.ErrorContains(t, err, "仍在运行")
	require.FileExists(t, logFile, "引擎还在运行时不删")

	require.NoError(t, run([]string{"reset-gap-log", "--config", config, "--health-addr", stopped, "--yes"}, &out))
	require.NoFileExists(t, logFile)
	require.Contains(t, out.String(), `"files_removed":1`)
}

func TestResetLocalStateClearsSeriesStoreWatermarksParamCacheAndGapLog(t *testing.T) {
	baseDir := t.TempDir()
	seriesDir := filepath.Join(baseDir, "seriesstore")
	engineDir := filepath.Join(baseDir, "engine")
	logDir := filepath.Join(baseDir, "gap")
	require.NoError(t, os.MkdirAll(seriesDir, 0o755))
	require.NoError(t, os.MkdirAll(engineDir, 0o755))
	require.NoError(t, os.MkdirAll(logDir, 0o755))

	cursorFile := filepath.Join(seriesDir, "CURRENT")
	watermarkFile := filepath.Join(engineDir, "watermarks.json")
	paramCacheFile := filepath.Join(engineDir, "param_cache.json")
	lifecycleFile := filepath.Join(engineDir, "lifecycle.json")
	logFile := filepath.Join(logDir, "factor-gap-202610.jsonl")
	for _, f := range []string{cursorFile, watermarkFile, paramCacheFile, lifecycleFile, logFile} {
		require.NoError(t, os.WriteFile(f, []byte("{}\n"), 0o600))
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "engine.yaml"))
	require.NoError(t, err)
	text := string(raw)
	text = strings.Replace(text, "dir: ./data/seriesstore", "dir: "+seriesDir, 1)
	text = strings.Replace(text, "log_dir: ./data/gap", "log_dir: "+logDir, 1)
	text = strings.Replace(text, "state_file: ./data/engine/watermarks.json", "state_file: "+watermarkFile, 1)
	text = strings.Replace(text, "cache_file: ./data/engine/param_cache.json", "cache_file: "+paramCacheFile, 1)
	text = strings.Replace(text, "state_file: ./data/engine/lifecycle.json", "state_file: "+lifecycleFile, 1)
	config := filepath.Join(t.TempDir(), "engine.yaml")
	require.NoError(t, os.WriteFile(config, []byte(text), 0o600))

	stopped := "127.0.0.1:1"
	var out bytes.Buffer
	err = run([]string{"reset-local-state", "--config", config, "--health-addr", stopped}, &out)
	require.ErrorContains(t, err, "--yes")
	require.FileExists(t, cursorFile)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	err = run([]string{"reset-local-state", "--config", config, "--health-addr", listener.Addr().String(), "--yes"}, &out)
	require.ErrorContains(t, err, "仍在运行")
	require.FileExists(t, cursorFile)

	out.Reset()
	require.NoError(t, run([]string{"reset-local-state", "--config", config, "--health-addr", stopped, "--yes"}, &out))
	require.NoDirExists(t, seriesDir)
	require.NoFileExists(t, watermarkFile)
	require.NoFileExists(t, paramCacheFile)
	require.NoFileExists(t, logFile)
	require.FileExists(t, lifecycleFile, "lifecycle.json 属于模块启停状态，不应被数据重置误删")
	require.Contains(t, out.String(), `"seriesstore_removed":true`)
	require.Contains(t, out.String(), `"watermark_removed":true`)
	require.Contains(t, out.String(), `"param_cache_removed":true`)
	require.Contains(t, out.String(), `"gap_log_dir":`)
	require.Contains(t, out.String(), `"gap_files_removed":1`)
}
