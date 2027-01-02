package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const minimalEngineConfig = `gateway_client:
  caller: factor-engine
  key_file: ../../secrets/host.key
  host_id: factor
eventbus:
  urls: [tls://control.example:4222]
`

func writeEngineConfig(t *testing.T, contents string) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "config"), 0o755))
	path := filepath.Join(root, "config", "engine.yaml")
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return path
}

func TestEngineConfigDefaultsAndPaths(t *testing.T) {
	path := writeEngineConfig(t, minimalEngineConfig)
	root := filepath.Dir(filepath.Dir(path))

	cfg, err := Load(path)

	require.NoError(t, err)
	require.Contains(t, cfg.Engine.ID, "factor-engine@")
	require.Equal(t, 10*time.Second, cfg.Engine.HeartbeatInterval)
	require.Equal(t, time.Minute, cfg.CatalogSync.Interval)
	require.Equal(t, 45*time.Second, cfg.CatalogSync.Offset)
	require.Equal(t, filepath.Join(root, "data/engine/catalog.json"), cfg.CatalogSync.StateFile)
	require.Equal(t, "../../secrets/host.key", cfg.GatewayClient.KeyFile)
	require.Equal(t, "factor", cfg.GatewayClient.HostID)
	require.Equal(t, "127.0.0.1:11002", cfg.GatewayClient.LocalAddress)
	require.Equal(t, 500, cfg.Recalc.ChunkPeriods)
	require.Equal(t, ByteSize(4<<30), cfg.Compute.MaxMemory)
}

func TestEngineConfigRejectsDatabaseSection(t *testing.T) {
	_, err := Load(writeEngineConfig(t, minimalEngineConfig+"database:\n  path: ./factor.db\n"))
	require.Error(t, err)
}

// 主机 ID 由部署渲染：没有它时配置能载入（离线命令要用），但打不开网关客户端。
func TestEngineGatewayRequiresRenderedHostID(t *testing.T) {
	cfg, err := Load(writeEngineConfig(t, "eventbus:\n  urls: [nats://127.0.0.1:4222]\n"))
	require.NoError(t, err)
	_, err = cfg.OpenGateway()
	require.ErrorContains(t, err, "host_id")
}

func TestEngineConfigRejectsOffsetNotLessThanInterval(t *testing.T) {
	_, err := Load(writeEngineConfig(t, minimalEngineConfig+"catalog_sync:\n  interval: 1m\n  offset: 60s\n"))
	require.ErrorContains(t, err, "catalog_sync.offset")
}

func TestEngineConfigAllowsZeroOffset(t *testing.T) {
	cfg, err := Load(writeEngineConfig(t, minimalEngineConfig+"catalog_sync:\n  offset: 0s\n"))
	require.NoError(t, err)
	require.Zero(t, cfg.CatalogSync.Offset)
}

func TestEngineConfigEngineIDFromEnvironment(t *testing.T) {
	t.Setenv("MOOX_FACTOR_ENGINE_ID", "factor-engine@mac")
	cfg, err := Load(writeEngineConfig(t, minimalEngineConfig))
	require.NoError(t, err)
	require.Equal(t, "factor-engine@mac", cfg.Engine.ID)
}

func TestEngineConfigComputeSection(t *testing.T) {
	cfg, err := Load(writeEngineConfig(t, minimalEngineConfig+"compute:\n  workers: 2\n  max_memory: 512MiB\n"))
	require.NoError(t, err)
	require.Equal(t, 2, cfg.Compute.Workers)
	require.Equal(t, ByteSize(512<<20), cfg.Compute.MaxMemory)
	cfg, err = Load(writeEngineConfig(t, minimalEngineConfig+"compute:\n  max_memory: 1073741824\n"))
	require.NoError(t, err)
	require.Equal(t, ByteSize(1<<30), cfg.Compute.MaxMemory)
	for _, bad := range []string{"1.5GiB", "-1MiB", "lots", "1 TB"} {
		_, err = Load(writeEngineConfig(t, minimalEngineConfig+"compute:\n  max_memory: "+bad+"\n"))
		require.ErrorContains(t, err, "字节数", bad)
	}
	_, err = Load(writeEngineConfig(t, minimalEngineConfig+"compute:\n  workers: -1\n"))
	require.ErrorContains(t, err, "compute.workers")
}

// 缺口日志的默认值与目录按配置根目录解析；本地存储、窗口、内存、同步的默认值与校验。
func TestEngineConfigGapLogAndSeriesStoreDefaults(t *testing.T) {
	path := writeEngineConfig(t, minimalEngineConfig)
	root := filepath.Dir(filepath.Dir(path))
	cfg, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "data/gap"), cfg.Gap.LogDir)
	require.Equal(t, 5*time.Minute, cfg.Gap.SweepInterval)
	require.Equal(t, 6*time.Hour, cfg.Gap.GiveUpAfter)
	require.Equal(t, 20, cfg.Gap.MaxGroupsPerSweep)
	require.Equal(t, 60, cfg.Gap.MaxSpan)

	require.Equal(t, filepath.Join(root, "data/seriesstore"), cfg.SeriesStore.Dir)
	require.Equal(t, ByteSize(512<<20), cfg.SeriesStore.BlockCache)
	require.Equal(t, 4, cfg.Sync.Workers)
	require.Equal(t, 100, cfg.Sync.BatchSubjects)
	require.Equal(t, 30*time.Second, cfg.Sync.FollowInterval)
	require.Zero(t, cfg.Window.MaxMemory, "默认不限制，初始化时按探测结果写入")
	require.Zero(t, cfg.Memory.TotalBudget)

	cfg, err = Load(writeEngineConfig(t, minimalEngineConfig+"seriesstore:\n  dir: /data/series\n  block_cache: 1GiB\nwindow:\n  max_memory: 4GiB\n  headroom: 64\nmemory:\n  total_budget: 12GiB\nsync:\n  workers: 2\n  batch_subjects: 50\n  follow_interval: 10s\n"))
	require.NoError(t, err)
	require.Equal(t, "/data/series", cfg.SeriesStore.Dir)
	require.Equal(t, ByteSize(1<<30), cfg.SeriesStore.BlockCache)
	require.Equal(t, ByteSize(4<<30), cfg.Window.MaxMemory)
	require.Equal(t, 64, cfg.Window.Headroom)
	require.Equal(t, ByteSize(12<<30), cfg.Memory.TotalBudget)
	require.Equal(t, 50, cfg.Sync.BatchSubjects)

	// give_up_after 最多 7 天：启动时只回放当月与上月的缺口日志，待办要在文件被删除之前放弃。
	cfg, err = Load(writeEngineConfig(t, minimalEngineConfig+"gap:\n  give_up_after: 168h\n"))
	require.NoError(t, err)
	require.Equal(t, MaxGapGiveUpAfter, cfg.Gap.GiveUpAfter)

	for _, bad := range []struct{ body, want string }{
		{"\ngap:\n  max_span: -1\n", "gap.max_groups_per_sweep and gap.max_span"},
		{"\ngap:\n  give_up_after: 169h\n", "gap.give_up_after 不能超过 7 天"},
		{"\nsync:\n  batch_subjects: 101\n", "sync.batch_subjects"},
		{"\nwindow:\n  headroom: -1\n", "window.headroom"},
		{"\npipeline:\n  read_workers: 4\n", "read_workers"}, // 旧的读取配置已经删除：严格解析拒绝未知字段
		{"\ngap:\n  mass_ratio: 0.2\n", "mass_ratio"},
	} {
		_, err = Load(writeEngineConfig(t, minimalEngineConfig+bad.body))
		require.ErrorContains(t, err, bad.want, bad.body)
	}
}

func TestWindowLookbackConfig(t *testing.T) {
	window := WindowConfig{Lookback: 10000, LookbackOverrides: map[string]int{"crypto/spot_1h/1h": 8000}}
	require.Equal(t, 8000, window.LookbackFor("crypto", "spot_1h", "1h"))
	require.Equal(t, 10000, window.LookbackFor("crypto", "spot_1m", "1m"))
	require.Equal(t, DefaultWindowBars, WindowConfig{}.LookbackFor("crypto", "x", "1m"))
	// 有交易时段的市场用 session_lookback，不受 7×24 市场的 lookback 影响；按数据源的覆盖对两类市场都优先。
	require.Equal(t, DefaultSessionWindowBars, window.LookbackFor("stockcn", "cn_5m", "5m"))
	require.Equal(t, 3000, WindowConfig{Lookback: 10000, SessionLookback: 3000}.LookbackFor("stockcn", "cn_5m", "5m"))
	require.Equal(t, 800, WindowConfig{LookbackOverrides: map[string]int{"stockcn/cn_5m/5m": 800}}.LookbackFor("stockcn", "cn_5m", "5m"))

	cfg := Default()
	cfg.applyDefaults()
	require.Equal(t, DefaultWindowBars, cfg.Window.Lookback, "没写 window.lookback 时默认 5 万")
	require.Equal(t, DefaultSessionWindowBars, cfg.Window.SessionLookback, "没写 window.session_lookback 时默认 5000")
}
