package okx

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/stretchr/testify/require"
)

// 编进二进制的 okx.yaml：同一个 REST 域名、10 个公共行情/统计接口的进程级速率、推送限额。
func TestLoadConfigFromTheEmbeddedFile(t *testing.T) {
	cfg, err := LoadConfig()
	require.NoError(t, err)
	require.Equal(t, "openapi.okx.com", cfg.SpotDomain)
	require.Equal(t, "openapi.okx.com", cfg.SwapDomain)
	require.Equal(t, 15.0, cfg.CandlesRPS)
	require.Equal(t, 2.0, cfg.HistoryCandlesRPS)
	require.Equal(t, 8.0, cfg.MarkCandlesRPS)
	require.Equal(t, 2.0, cfg.HistoryMarkCandlesRPS)
	require.Equal(t, 8.0, cfg.IndexCandlesRPS)
	require.Equal(t, 1.0, cfg.HistoryIndexCandlesRPS)
	require.Equal(t, 2.0, cfg.RubikOpenInterestRPS)
	require.Equal(t, 1.8, cfg.RubikLSAccountRPS)
	require.Equal(t, 1.8, cfg.RubikTopLSAccountRPS)
	require.Equal(t, 1.8, cfg.RubikTopLSPositionRPS)
	require.Equal(t, StreamConfig{
		SpotEndpoints: []string{"wss://ws.okx.com/ws/v5/business"}, SwapEndpoints: []string{"wss://ws.okx.com/ws/v5/business"},
		StreamsPerConn: 100, MessagesPerSecond: 50, MaxConnAgeHours: 24,
	}, cfg.Stream)
}

// 覆盖目录里的 okx.yaml：没写的字段用内置默认；地址必须是 https://域名；endpoint_rps 只认登记的接口、必须大于 0；
// 不能配每条报文的流数。
func TestLoadConfigValidatesOverrides(t *testing.T) {
	write := func(t *testing.T, body string) {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "crypto", "sources", "okx.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
		t.Setenv(markets.ConfigDirEnv, dir)
	}

	write(t, "api:\n  endpoint_rps:\n    history-candles: 1\n    mark-price-candles: 6\n    history-index-candles: 0.5\n    rubik-open-interest: 1.5\n    rubik-top-ls-position: 1\n")
	cfg, err := LoadConfig()
	require.NoError(t, err)
	require.Equal(t, 15.0, cfg.CandlesRPS, "没写的用默认")
	require.Equal(t, 1.0, cfg.HistoryCandlesRPS)
	require.Equal(t, 6.0, cfg.MarkCandlesRPS)
	require.Equal(t, 2.0, cfg.HistoryMarkCandlesRPS)
	require.Equal(t, 8.0, cfg.IndexCandlesRPS)
	require.Equal(t, 0.5, cfg.HistoryIndexCandlesRPS)
	require.Equal(t, 1.5, cfg.RubikOpenInterestRPS)
	require.Equal(t, 1.8, cfg.RubikLSAccountRPS)
	require.Equal(t, 1.8, cfg.RubikTopLSAccountRPS)
	require.Equal(t, 1.0, cfg.RubikTopLSPositionRPS)
	require.Equal(t, defaultDomain, cfg.SpotDomain)
	require.Equal(t, 100, cfg.Stream.StreamsPerConn)

	for body, want := range map[string]string{
		"api:\n  endpoint_rps:\n    candle: 5\n":                      "不认识接口",
		"api:\n  endpoint_rps:\n    candles: 0\n":                     "必须大于 0",
		"api:\n  spot_base_urls:\n    - \"http://openapi.okx.com\"\n": "不是 https://域名",
		"stream:\n  streams_per_message: 5\n":                         "不支持 streams_per_message",
	} {
		write(t, body)
		_, err := LoadConfig()
		require.ErrorContains(t, err, want, body)
	}
}
