package bootstrap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/stockquote"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestLoadReadsYAMLAndAppliesEnvOverrides(t *testing.T) {
	t.Setenv("MOOX_COLLECTOR_DB_PATH", "./override/collector.db")
	t.Setenv("MOOX_COLLECTOR_STORAGE_RPC_GATEWAY_TARGET", "ip://127.0.0.1:30100")
	t.Setenv("MOOX_GATEWAY_CALLER", "collector")

	path := writeCollectorConfig(t, `
database:
  path: ./original/collector.db
`)

	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "./override/collector.db", cfg.Database.Path)
	assert.Equal(t, "collector", cfg.GatewayClient.Caller)
}

func TestLoadRejectsRemovedCollectorRuntimeGatewayConfig(t *testing.T) {
	_, err := Load(writeCollectorConfig(t, `collector_runtime:
  gateway_target: collector.example:11003
  node_id: control
`))
	require.Error(t, err)
}

func TestCollectorRPCListenersUseNativeLoopbackOnly(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "trpc_go.yaml"))
	require.NoError(t, err)
	var config struct {
		Server struct {
			Service []struct {
				Name     string `yaml:"name"`
				IP       string `yaml:"ip"`
				Port     int    `yaml:"port"`
				Protocol string `yaml:"protocol"`
			} `yaml:"service"`
		} `yaml:"server"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &config))
	foundCollectMgr := false
	for _, service := range config.Server.Service {
		require.NotEqual(t, 11418, service.Port)
		require.NotContains(t, service.Name, "MarketFetchRuntime")
		if service.Name == "trpc.moox.collector.CollectMgr" {
			foundCollectMgr = true
			require.Equal(t, "127.0.0.1", service.IP)
			require.Equal(t, 11402, service.Port)
			require.Equal(t, "trpc", service.Protocol)
		}
	}
	require.True(t, foundCollectMgr)
}

func TestLoadKlineResampleConfig(t *testing.T) {
	cfg, err := Load(writeCollectorConfig(t, `kline_resample:
  enabled: true
  fallback_lookback_bars: 5
eventbus:
  urls: ["nats://127.0.0.1:4222"]
  credential_file: ./secrets/collector-eventbus.yaml
`))
	require.NoError(t, err)
	assert.True(t, cfg.KlineResample.Enabled)
	assert.Equal(t, 5, cfg.KlineResample.FallbackLookbackBars)
	assert.Equal(t, 200, cfg.KlineResample.FallbackMaxBuckets, "未写的项取默认值")
	assert.Equal(t, 30*time.Second, cfg.KlineResample.ExecTimeout)
	assert.True(t, cfg.EventBus.Enabled())
}

func TestLoadKlineResampleDefaultsHaveNoEventBus(t *testing.T) {
	cfg, err := Load(writeCollectorConfig(t, "kline_resample:\n  enabled: true\n"))
	require.NoError(t, err)
	assert.False(t, cfg.EventBus.Enabled(), "没配置事件总线时合成只靠兜底检查")
	assert.Equal(t, 3, cfg.KlineResample.FallbackLookbackBars)
	assert.Equal(t, time.Minute, cfg.KlineResample.FallbackGrace)
}

func TestLoadRejectsRemovedResampleWorkerSettings(t *testing.T) {
	_, err := Load(writeCollectorConfig(t, "kline_resample:\n  worker_concurrency: 2\n"))
	require.Error(t, err, "旧的认领/租约类配置已删除，严格解析会拒绝")
}

func TestLoadRejectsInvalidResampleQuantities(t *testing.T) {
	for _, body := range []string{"kline_resample:\n  fallback_lookback_bars: 0\n", "kline_resample:\n  exec_timeout: 0s\n", "kline_resample:\n  history_buckets_per_round: 0\n"} {
		_, err := Load(writeCollectorConfig(t, body))
		require.Error(t, err, body)
	}
}

func TestLoadCollectorRetentionDefaultsAndOverrides(t *testing.T) {
	cfg, err := Load(writeCollectorConfig(t, "collector_retention:\n  max_rows_per_pass: 25000\n"))
	require.NoError(t, err)
	assert.Equal(t, "1m", cfg.CollectorRetention.MaintenanceInterval)
	assert.Equal(t, "35s", cfg.CollectorRetention.MaintenanceOffset)
	assert.Equal(t, "20s", cfg.CollectorRetention.MaintenanceTimeout)
	assert.Equal(t, 25000, cfg.CollectorRetention.MaxRowsPerPass)
}

// 东方财富限流：旧配置没有 egress_limits 这一段时用代码默认值；只写一部分项时其余保持默认；写了不合法的值启动失败。
func TestLoadEgressLimitsEastmoney(t *testing.T) {
	cfg, err := Load(writeCollectorConfig(t, "delist:\n  auto_detect: true\n"))
	require.NoError(t, err)
	assert.Equal(t, stockquote.DefaultRequestLimitConfig(), cfg.EgressLimits.Eastmoney, "旧配置不写这一段时默认生效")

	cfg, err = Load(writeCollectorConfig(t, "egress_limits:\n  eastmoney:\n    requests_per_second: 1.5\n    cooldown_initial: 5m\n    cooldown_max: 30m\n"))
	require.NoError(t, err)
	want := stockquote.DefaultRequestLimitConfig()
	want.RequestsPerSecond, want.CooldownInitial, want.CooldownMax = 1.5, 5*time.Minute, 30*time.Minute
	assert.Equal(t, want, cfg.EgressLimits.Eastmoney, "未写的项取默认值")

	for _, body := range []string{
		"egress_limits:\n  eastmoney:\n    requests_per_second: 0\n",
		"egress_limits:\n  eastmoney:\n    requests_per_second: 100\n",
		"egress_limits:\n  eastmoney:\n    max_concurrent: 9\n",
		"egress_limits:\n  eastmoney:\n    cooldown_initial: 2h\n",
		"egress_limits:\n  eastmoney:\n    cooldown_initial: 20m\n    cooldown_max: 10m\n",
		"egress_limits:\n  eastmoney:\n    unknown_key: 1\n",
	} {
		_, err := Load(writeCollectorConfig(t, body))
		require.Error(t, err, body)
	}
	_, err = Load(writeCollectorConfig(t, "egress_limits:\n  eastmoney:\n    burst: 0\n"))
	require.ErrorContains(t, err, "egress_limits.eastmoney")
}

// 模板里写出来的限流参数必须等于代码默认值：模板是给人看的说明，不能和默认值悄悄分叉。
func TestTemplateEgressLimitsMatchCodeDefaults(t *testing.T) {
	raw, err := os.ReadFile("../../config/app.yaml")
	require.NoError(t, err)
	var template struct {
		EgressLimits EgressLimitsConfig `yaml:"egress_limits"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &template))
	assert.Equal(t, stockquote.DefaultRequestLimitConfig(), template.EgressLimits.Eastmoney)
}

func TestLoadRejectsInvalidCollectorRetention(t *testing.T) {
	for _, body := range []string{
		"collector_retention:\n  max_rows_per_pass: 0\n",
		"collector_retention:\n  max_rows_per_pass: 50001\n",
		"collector_retention:\n  maintenance_interval: 1m\n  maintenance_timeout: 2m\n",
		// A pass must end before the next minute boundary owned by the market tick.
		"collector_retention:\n  maintenance_offset: 35s\n  maintenance_timeout: 30s\n",
		"collector_retention:\n  maintenance_offset: 1m\n",
		"collector_retention:\n  maintenance_offset: -1s\n",
	} {
		_, err := Load(writeCollectorConfig(t, body))
		require.Error(t, err, body)
		assert.Contains(t, err.Error(), "collector_retention")
	}
}

func TestLoadAcceptsMinimumCollectorRetentionBudget(t *testing.T) {
	cfg, err := Load(writeCollectorConfig(t, "collector_retention:\n  max_rows_per_pass: 1\n"))
	require.NoError(t, err)
	assert.Equal(t, 1, cfg.CollectorRetention.MaxRowsPerPass)
}

func TestLoadRejectsRemovedPeriodReadinessConfig(t *testing.T) {
	_, err := Load(writeCollectorConfig(t, "period_readiness:\n  item_retention: 60\n"))
	require.Error(t, err, "周期就绪已删除，严格解析会拒绝旧配置")
}

func TestLoadRejectsLegacyStorageTargets(t *testing.T) {
	_, err := Load(writeCollectorConfig(t, `
storage:
  metadata_target: 127.0.0.1:20100
  access_target: 127.0.0.1:20102
`))
	require.Error(t, err)
}

func TestLoadRejectsMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "missing.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read config")
}

func TestLoadEgressProxyUsesSharedGateway(t *testing.T) {
	cfg, err := Load(writeCollectorConfig(t, `egress_proxy:
  domains: ["*.binance.com", "data-api.binance.vision"]
`))
	require.NoError(t, err)
	require.Equal(t, []string{"*.binance.com", "data-api.binance.vision"}, cfg.EgressProxy.Domains)
}

func TestLoadRejectsInvalidEgressProxy(t *testing.T) {
	for _, raw := range []string{
		"dns_resolver: {enabled: true}",
		"egress_proxy: {target: 'ip://old.example:11003'}",
		"egress_proxy: {domains: [binance.com.evil/path]}",
		"egress_proxy: {dns: {domains: [api.binance.com]}}",
		"dns: {domains: [api.binance.com]}",
	} {
		_, err := Load(writeCollectorConfig(t, raw))
		require.Error(t, err, raw)
	}
}

func writeCollectorConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestCollectorGatewayIdentityUsesStrictConfiguration(t *testing.T) {
	t.Setenv("MOOX_GATEWAY_CALLER", "wrong-legacy-caller")
	t.Setenv("MOOX_COLLECTOR_STORAGE_RPC_KEY_ID", "obsolete-key")
	t.Setenv("MOOX_COLLECTOR_STORAGE_RPC_HMAC_KEY_FILE", "/nonexistent/obsolete-key")
	cfg, err := Load(writeCollectorConfig(t, "gateway_client:\n  host_id: control\n"))
	require.NoError(t, err)
	require.Equal(t, "collector", cfg.GatewayClient.Caller)
	require.Equal(t, "control", cfg.GatewayClient.HostID)
	require.Equal(t, "../../secrets/host.key", cfg.GatewayClient.KeyFile)
	for _, raw := range []string{
		"gateway_client: {caller: monitor}\n",
		"gateway_client: {key_id: obsolete}\n",
		"gateway_client: {target: 'ip://127.0.0.1:11003'}\n",
		"gateway_client: {key_file: ''}\n",
		"storage: {key_id: old}\n",
		"storage: {hmac_key_file: old}\n",
		"gateway_client: {caller: collector, caller: monitor}\n",
		"{}\n---\n{}\n",
	} {
		_, err := Load(writeCollectorConfig(t, raw))
		require.Error(t, err, raw)
	}
	_, err = Default().OpenGateway(nil)
	require.Error(t, err, "an in-memory default must not manufacture a deployment identity")
}

func TestLoadSubjectSyncFromCollectorConfig(t *testing.T) {
	cfg, err := Load(writeCollectorConfig(t, "subject_sync: {fetch_timeout: 3m, attributes: [{space_id: crypto, sources: [' BINANCE '], cron: '10 8 * * *', timezone: Asia/Shanghai}]}"))
	require.NoError(t, err)
	require.Equal(t, 3*time.Minute, cfg.SubjectSync.FetchTimeout)
	require.Equal(t, []string{"binance"}, cfg.SubjectSync.Attributes[0].Sources)
	defaults, err := Load(writeCollectorConfig(t, "{}"))
	require.NoError(t, err)
	require.Len(t, defaults.SubjectSync.Attributes, 2)
	for _, job := range defaults.SubjectSync.Attributes {
		require.Equal(t, "10 8 * * *", job.Cron)
		require.Equal(t, "Asia/Shanghai", job.Timezone)
	}
	for _, raw := range []string{
		"subject_sync: {fetch_timeout: 0s}", "subject_sync: {fetch_timeout: 11m}",
		"subject_sync: {poll_interval: 1m}", "subject_sync: {health_addr: ':11413'}",
		"subject_sync: {attributes: [{space_id: crypto, sources: [binance], cron: bad}]}",
		"subject_sync: {attributes: [{space_id: crypto, sources: [binance], cron: '0 0 31 2 *'}]}",
		"subject_sync: {attributes: [{space_id: crypto, sources: [binance], cron: '@every 2m'}]}",
		"subject_sync: {attributes: [{space_id: crypto, sources: [binance], timezone: Invalid/Zone}]}",
		"subject_sync: {attributes: [{space_id: crypto, sources: [' ']}]}",
		"subject_sync: {attributes: [{space_id: crypto, sources: [binance, BINANCE]}]}",
		"subject_sync: {attributes: [{space_id: '', sources: [binance]}]}",
	} {
		_, err = Load(writeCollectorConfig(t, raw))
		require.Error(t, err, raw)
	}
}

// testSCFCloudAccount 是配置里那一份云配置（scf_plan.cloud_account）。
func testSCFCloudAccount() SCFCloudAccountConfig {
	return SCFCloudAccountConfig{AccountID: "acct", CredentialSecretID: "tencent-default", COSRegion: "ap-guangzhou", COSBucket: "moox-scf"}
}

func TestSCFPlanConfigValidation(t *testing.T) {
	valid := func() *Config {
		cfg := Default()
		cfg.SCFRegions = map[string]fetchplan.PlanNetwork{"ap-nanjing": {VPCID: "vpc-1", SubnetID: "subnet-1"}}
		cfg.SCFPlan.EntryRoutes = map[string]SCFEntryEndpoint{"ap-nanjing": {Address: "10.0.0.5:11004", Host: "storage"}}
		cfg.SCFMarkets = map[string]map[string][]string{"crypto": {"spot": {"ap-nanjing"}}}
		cfg.SCFPlan.CloudAccount = testSCFCloudAccount()
		cfg.SCFPlan.PackageName, cfg.SCFPlan.BaseEnvironmentFile = "pkg", "scf-env.json"
		return cfg
	}
	require.NoError(t, valid().validateSCFPlan())
	require.Equal(t, []string{"crypto"}, valid().scfSpaces())
	multi := valid()
	multi.SCFMarkets["stockcn"] = map[string][]string{"equity": {"ap-nanjing"}}
	require.Equal(t, []string{"crypto", "stockcn"}, multi.scfSpaces(), "空间集合以 scf_markets 为准，与旧调度的空间环境变量无关")
	onlyStock := valid()
	onlyStock.SCFMarkets = map[string]map[string][]string{"stockcn": {"equity": {"ap-nanjing"}}}
	require.Equal(t, []string{"stockcn"}, onlyStock.scfSpaces())
	require.Equal(t, []string{"crypto", "stockcn"}, mergeSpaces([]string{"stockcn"}, []string{"crypto", "", "STOCKCN"}))

	noRoute := valid()
	noRoute.SCFPlan.EntryRoutes = nil
	require.ErrorContains(t, noRoute.validateSCFPlan(), "no entry route")
	noNetwork := valid()
	noNetwork.SCFRegions = nil
	require.ErrorContains(t, noNetwork.validateSCFPlan(), "no network in scf_regions")
	noDeploy := valid()
	noDeploy.SCFPlan.PackageName = ""
	require.ErrorContains(t, noDeploy.validateSCFPlan(), "package_name")
	// 云配置只有一份，四项都必填。
	for _, clear := range []func(*SCFCloudAccountConfig){
		func(a *SCFCloudAccountConfig) { a.AccountID = "" },
		func(a *SCFCloudAccountConfig) { a.CredentialSecretID = "" },
		func(a *SCFCloudAccountConfig) { a.COSRegion = "" },
		func(a *SCFCloudAccountConfig) { a.COSBucket = "" },
	} {
		incomplete := valid()
		clear(&incomplete.SCFPlan.CloudAccount)
		require.ErrorContains(t, incomplete.validateSCFPlan(), "scf_plan.cloud_account.")
	}
	require.NoError(t, Default().validateSCFPlan(), "spaces without scf_markets keep the Invoke scheduler only")
	// 补采地域要有自己的网络与入口。
	backfill := valid()
	backfill.SCFPlan.Spaces = map[string]SCFPlanSpaceConfig{"crypto": {BackfillRegion: "ap-nanjing"}}
	require.NoError(t, backfill.validateSCFPlan())
	backfill.SCFPlan.Spaces = map[string]SCFPlanSpaceConfig{"crypto": {BackfillRegion: "ap-hongkong"}}
	require.ErrorContains(t, backfill.validateSCFPlan(), "backfill_region ap-hongkong: has no network")
	backfill.SCFRegions["ap-hongkong"] = fetchplan.PlanNetwork{VPCID: "vpc-2", SubnetID: "subnet-2"}
	require.ErrorContains(t, backfill.validateSCFPlan(), "backfill_region ap-hongkong: has no entry route")

	// public 地域不绑 VPC，入口是入口主机的公网地址；带了 VPC、或 vpc 地域缺子网、或 network 写错都拒绝。
	public := valid()
	public.SCFRegions["ap-shanghai"] = fetchplan.PlanNetwork{Network: fetchplan.NetworkPublic}
	public.SCFPlan.EntryRoutes["ap-shanghai"] = SCFEntryEndpoint{Address: "146.56.196.204:11004", Host: "storage"}
	public.SCFMarkets["crypto"]["spot"] = []string{"ap-nanjing", "ap-shanghai"}
	require.NoError(t, public.validateSCFPlan())
	public.SCFRegions["ap-shanghai"] = fetchplan.PlanNetwork{Network: fetchplan.NetworkPublic, VPCID: "vpc-3"}
	require.ErrorContains(t, public.validateSCFPlan(), "must not set vpc_id")
	public.SCFRegions["ap-shanghai"] = fetchplan.PlanNetwork{VPCID: "vpc-3"}
	require.ErrorContains(t, public.validateSCFPlan(), "needs vpc_id and subnet_id")
	public.SCFRegions["ap-shanghai"] = fetchplan.PlanNetwork{Network: "cable"}
	require.ErrorContains(t, public.validateSCFPlan(), "must be vpc or public")
	// 撤地域的过渡期：scf_regions 里有、但没被市场使用的地域照样接受。
	unused := valid()
	unused.SCFRegions["ap-shanghai"] = fetchplan.PlanNetwork{Network: fetchplan.NetworkPublic}
	unused.SCFPlan.EntryRoutes["ap-shanghai"] = SCFEntryEndpoint{Address: "146.56.196.204:11004", Host: "storage"}
	require.NoError(t, unused.validateSCFPlan())

	shared := valid()
	shared.SCFMarkets["stockcn"] = map[string][]string{"stock": {"ap-nanjing"}}
	require.NoError(t, shared.validateSCFPlan(), "多空间允许共享同一个代码包")
	noPkg := valid()
	noPkg.SCFPlan.PackageName = ""
	require.ErrorContains(t, noPkg.validateSCFPlan(), "package_name")
}

func TestFetchPlanDeployForcesTheSpaceIdentity(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "env.json"), []byte(`{"MOOX_SPACE_ID":"crypto","OTHER":"x"}`), 0o600))
	cfg := Default()
	cfg.sourcePath = filepath.Join(dir, "app.yaml")
	cfg.SCFPlan.CloudAccount = testSCFCloudAccount()
	cfg.SCFPlan.PackageName, cfg.SCFPlan.BaseEnvironmentFile = "pkg", "env.json"
	deploy, err := cfg.fetchPlanDeploy("stockcn")
	require.NoError(t, err)
	require.Equal(t, "stockcn", deploy.BaseEnvironment["MOOX_SPACE_ID"])
	require.Equal(t, "pkg", deploy.PackageName)
	cryptoDeploy, err := cfg.fetchPlanDeploy("crypto")
	require.NoError(t, err)
	require.Equal(t, "crypto", cryptoDeploy.BaseEnvironment["MOOX_SPACE_ID"])
	require.Equal(t, "pkg", cryptoDeploy.PackageName)
}

func TestFetchPlanDeployBuildsTheBaseEnvironmentWithoutAFile(t *testing.T) {
	cfg := Default()
	cfg.sourcePath = filepath.Join(t.TempDir(), "app.yaml")
	cfg.SCFPlan.CloudAccount = testSCFCloudAccount()
	cfg.SCFPlan.PackageName = "moox-collector-crypto-plan"
	deploy, err := cfg.fetchPlanDeploy("crypto")
	require.NoError(t, err)
	require.Equal(t, "crypto", deploy.BaseEnvironment["MOOX_SPACE_ID"])
	require.Equal(t, "moox-collector-crypto-plan", deploy.PackageName)
	// 函数写 Storage 不需要口令：内置环境只有空间身份。
	require.Equal(t, map[string]string{"MOOX_SPACE_ID": "crypto"}, deploy.BaseEnvironment)
}

// 代码包只能按全局包名取最新；固定包 ID（package_id）和按空间覆盖包名（spaces.<space>.package_name）已删除，严格解码直接报错。
func TestSCFPlanPackageIsSelectedByNameOnly(t *testing.T) {
	_, err := Load(writeCollectorConfig(t, "scf_plan: {package_id: stale}\n"))
	require.ErrorContains(t, err, "package_id")
	_, err = Load(writeCollectorConfig(t, "scf_plan: {spaces: {stockcn: {package_name: pkg-stockcn}}}\n"))
	require.ErrorContains(t, err, "package_name")
}

// 部署渲染出的 Timer 配置经真实 Load（含 validateSCFPlan）：覆盖 crypto、仅 stockcn、多空间与关闭状态。
const renderedTimerRegions = `scf_regions:
  ap-nanjing: {vpc_id: vpc-1, subnet_id: subnet-1}
`

func renderedTimerPlan(markets, spaces string) string {
	return renderedTimerRegions + "scf_markets:\n" + markets + `scf_plan:
  cloud_account: {account_id: acct, credential_secret_id: tencent-default, cos_region: ap-guangzhou, cos_bucket: moox-scf}
  memory_mb: 128
  symbols_per_function: 50
  entry_routes:
    ap-nanjing: {entry_address: "10.0.0.5:11004", entry_host: storage}
  spaces:
` + spaces
}

func TestLoadRenderedTimerConfigEndToEnd(t *testing.T) {
	t.Run("crypto only", func(t *testing.T) {
		cfg, err := Load(writeCollectorConfig(t, renderedTimerPlan("  crypto: {spot: [ap-nanjing], swap: [ap-nanjing]}\n", "    crypto: {}\n")))
		require.NoError(t, err)
		require.Equal(t, []string{"crypto"}, cfg.scfSpaces())
		deploy, err := cfg.fetchPlanDeploy("crypto")
		require.NoError(t, err)
		require.Equal(t, DefaultSCFPackageName, deploy.PackageName)
		require.Equal(t, "crypto", deploy.BaseEnvironment["MOOX_SPACE_ID"])
		require.Equal(t, 50, cfg.SCFPlan.symbolsPerFunction("crypto"))
	})
	t.Run("only stockcn keeps its own defaults", func(t *testing.T) {
		cfg, err := Load(writeCollectorConfig(t, renderedTimerPlan("  stockcn: {equity: [ap-nanjing]}\n", "    stockcn: {}\n")))
		require.NoError(t, err)
		require.Equal(t, []string{"stockcn"}, cfg.scfSpaces(), "只配置 stockcn 也要启动管理器")
		sizing := cfg.SCFPlan.autoSizing("stockcn")
		require.NotNil(t, sizing, "A 股默认按配置估算每函数标的数")
		require.Equal(t, fetchplan.FleetSizing{TargetFetchMS: 2000, RequestMS: 500, MinFunctions: 8}, *sizing)
		require.Equal(t, 800, cfg.SCFPlan.fetchFor("stockcn", "").NotBeforeMS, "A 股收盘后 0.8 秒取数")
		balance := cfg.SCFPlan.Spaces["stockcn"].EgressBalance
		require.NotNil(t, balance, "A 股默认新建函数后去重出口 IP")
		require.Equal(t, SCFPlanEgressBalance{MaxPerIP: 1, Rounds: 5, IdleStart: "15:10", IdleEnd: "07:50", Timezone: "Asia/Shanghai"}, *balance)
	})
	t.Run("egress balance is configurable for any space and validated", func(t *testing.T) {
		cfg, err := Load(writeCollectorConfig(t, renderedTimerPlan("  crypto: {spot: [ap-nanjing]}\n",
			"    crypto: {egress_balance: {max_per_ip: 2, rounds: 3}}\n")))
		require.NoError(t, err)
		require.Equal(t, SCFPlanEgressBalance{MaxPerIP: 2, Rounds: 3}, *cfg.SCFPlan.Spaces["crypto"].EgressBalance, "任何空间都能配置，不写时段表示任何时候")
		_, err = Load(writeCollectorConfig(t, renderedTimerPlan("  crypto: {spot: [ap-nanjing]}\n",
			"    crypto: {egress_balance: {idle_start: \"25:00\", idle_end: \"09:00\"}}\n")))
		require.ErrorContains(t, err, "egress_balance")
		cfg, err = Load(writeCollectorConfig(t, renderedTimerPlan("  crypto: {spot: [ap-nanjing]}\n", "    crypto: {}\n")))
		require.NoError(t, err)
		require.Nil(t, cfg.SCFPlan.Spaces["crypto"].EgressBalance, "没配置就不做")
	})
	t.Run("several spaces", func(t *testing.T) {
		cfg, err := Load(writeCollectorConfig(t, renderedTimerPlan("  crypto: {spot: [ap-nanjing]}\n  stockcn: {equity: [ap-nanjing]}\n",
			"    crypto: {}\n    stockcn: {}\n")))
		require.NoError(t, err)
		require.Equal(t, []string{"crypto", "stockcn"}, cfg.scfSpaces())
	})
	t.Run("two spaces sharing one package are allowed", func(t *testing.T) {
		cfg, err := Load(writeCollectorConfig(t, renderedTimerPlan("  crypto: {spot: [ap-nanjing]}\n  stockcn: {equity: [ap-nanjing]}\n",
			"    crypto: {}\n    stockcn: {}\n")))
		require.NoError(t, err)
		require.Equal(t, DefaultSCFPackageName, cfg.SCFPlan.PackageName)
	})
	t.Run("disabled renders nothing", func(t *testing.T) {
		cfg, err := Load(writeCollectorConfig(t, "database: {path: ./c.db}\n"))
		require.NoError(t, err)
		require.Empty(t, cfg.scfSpaces())
	})
}

func TestPartialFetchOverridesInheritTheRemainingFields(t *testing.T) {
	defaults := defaultSCFPlan()
	// 只写了 rps：取数时刻、超时等沿用 stockcn 的默认值，不会变成零。
	plan := SCFPlanConfig{Fetch: defaults.Fetch, Spaces: map[string]SCFPlanSpaceConfig{"stockcn": {Fetch: &SCFPlanFetchConfig{RPS: 10}}}}
	plan.mergeSpaceDefaults(defaults.Spaces)
	fetch := plan.fetchFor("stockcn", "")
	require.Equal(t, 10, fetch.RPS)
	require.Equal(t, defaults.Fetch.Concurrency, fetch.Concurrency)
	require.Equal(t, 800, fetch.NotBeforeMS)
	require.Positive(t, fetch.Concurrency)
	require.Positive(t, fetch.Burst)
	require.Positive(t, fetch.RequestTimeoutMS)

	// 没有内置默认的空间只写部分字段：从全局默认补齐。
	other := SCFPlanConfig{Fetch: defaults.Fetch, Spaces: map[string]SCFPlanSpaceConfig{"futures": {Fetch: &SCFPlanFetchConfig{Concurrency: 4}}}}
	other.mergeSpaceDefaults(defaults.Spaces)
	got := other.fetchFor("futures", "")
	require.Equal(t, 4, got.Concurrency)
	require.Equal(t, defaults.Fetch.RPS, got.RPS)
	require.Equal(t, defaults.Fetch.RequestTimeoutMS, got.RequestTimeoutMS)
}

// 取数时刻可以只写需要改的一项，其余沿用默认值；取数时刻按空间设置。
func TestScfPlanFetchYAMLNotBeforeOverride(t *testing.T) {
	cfg := Default()
	decoder := yaml.NewDecoder(strings.NewReader("scf_plan:\n  spaces:\n    crypto:\n      fetch:\n        not_before_ms: 2000\n"))
	decoder.KnownFields(true)
	require.NoError(t, decoder.Decode(&cfg))
	fetch := cfg.SCFPlan.fetchFor("crypto", "")
	require.Equal(t, 2000, fetch.NotBeforeMS)
	require.Equal(t, defaultSCFPlan().Fetch.Concurrency, fetch.Concurrency)
}

// CLI 渲染测试生成的真实产物（modules/cli/internal/setup/topology/testdata/scf_plan_rendered.yaml）必须能被 Collector 真实加载并通过校验。
func TestLoadTheConfigRenderedByTheCLI(t *testing.T) {
	raw, err := os.ReadFile("../../../cli/internal/setup/topology/testdata/scf_plan_rendered.yaml")
	require.NoError(t, err)
	cfg, err := Load(writeCollectorConfig(t, string(raw)))
	require.NoError(t, err)
	require.Equal(t, []string{"crypto", "stockcn"}, cfg.scfSpaces())
	for _, space := range cfg.scfSpaces() {
		deploy, deployErr := cfg.fetchPlanDeploy(space)
		require.NoError(t, deployErr, space)
		require.NotEmpty(t, deploy.PackageName, space)
		require.Contains(t, deploy.Networks, "ap-hongkong")
	}
	require.NotNil(t, cfg.SCFPlan.autoSizing("stockcn"), "渲染产物里只有包名与命名空间，stockcn 的估算参数仍应补回")
	route, err := cfg.scfPlanEntryEnvironmentRoute("ap-hongkong")
	require.NoError(t, err)
	require.Equal(t, "172.19.32.13:11004", route.Address)
	// 公网地域：不绑 VPC，入口是入口主机的公网地址。
	require.Equal(t, fetchplan.PlanNetwork{Network: fetchplan.NetworkPublic}, cfg.SCFRegions["ap-shanghai"])
	route, err = cfg.scfPlanEntryEnvironmentRoute("ap-shanghai")
	require.NoError(t, err)
	require.Equal(t, "2.2.2.2:11004", route.Address)
	require.Equal(t, "storage", route.Host)
}

// 按市场的覆盖只影响该市场，查找顺序是 市场键 → 品种 → 空间 → 全局，未写的字段沿用上一级；
// 内置默认按各家 REST 的定稿时间给 binance-swap 8 秒（截止 20 秒）、okx-swap 5.5 秒（截止 25 秒）、
// binance-spot 与 okx-spot 3 秒后取数，没写的数据源不沿用。
func TestPerMarketFetchOverridesOnlyTheirMarket(t *testing.T) {
	defaults := defaultSCFPlan()
	plan := SCFPlanConfig{Fetch: defaults.Fetch, Spaces: map[string]SCFPlanSpaceConfig{"crypto": {
		Fetch:   &SCFPlanFetchConfig{RPS: 30},
		Markets: map[string]SCFPlanMarketConfig{"swap": {Fetch: &SCFPlanFetchConfig{Concurrency: 7}}},
	}}}
	plan.mergeSpaceDefaults(defaults.Spaces)
	swap, spot := plan.fetchFor("crypto", "binance-swap"), plan.fetchFor("crypto", "binance-spot")
	require.Equal(t, 7, swap.Concurrency, "品种级覆盖对这个品种的每家数据源都有效")
	require.Equal(t, 30, swap.RPS, "市场没写的字段沿用空间值")
	require.Equal(t, 8000, swap.NotBeforeMS, "内置币安合约推迟补齐")
	require.Equal(t, defaults.Fetch.Concurrency, spot.Concurrency, "现货不受合约覆盖影响")
	require.Equal(t, 3000, spot.NotBeforeMS)
	okx := plan.fetchFor("crypto", "okx-swap")
	require.Equal(t, 7, okx.Concurrency, "市场键没写的字段沿用品种级")
	require.Equal(t, 30, okx.RPS)
	require.Equal(t, 5500, okx.NotBeforeMS, "OKX 永续用自己的推迟")
	require.Equal(t, 3000, plan.fetchFor("crypto", "okx-spot").NotBeforeMS, "OKX 现货保持 3 秒")
	gate := plan.fetchFor("crypto", "gate-swap")
	require.Equal(t, 7, gate.Concurrency, "没有市场键覆盖时沿用品种级")
	require.Zero(t, gate.NotBeforeMS, "币安、OKX 的推迟不套到别家")
	require.Zero(t, plan.fetchFor("crypto", "").NotBeforeMS, "空间级参数不带市场推迟")
	require.Equal(t, map[string]int{"binance-swap": 20, "okx-swap": 25}, plan.marketLateness("crypto"))
	require.Zero(t, plan.fetchFor("stockcn", "eastmoney-equity").NotBeforeMS)
}

func TestPerMarketFetchYAMLIsStrictlyParsed(t *testing.T) {
	cfg, err := Load(writeCollectorConfig(t, renderedTimerPlan("  crypto: {spot: [ap-nanjing], swap: [ap-nanjing]}\n",
		"    crypto: {markets: {binance-swap: {fetch: {not_before_ms: 9000}, lateness_s: 25}}}\n")))
	require.NoError(t, err)
	require.Equal(t, 9000, cfg.SCFPlan.fetchFor("crypto", "binance-swap").NotBeforeMS)
	require.Equal(t, 3000, cfg.SCFPlan.fetchFor("crypto", "binance-spot").NotBeforeMS, "未写的市场仍用内置默认")
	require.Equal(t, 25, cfg.SCFPlan.marketLateness("crypto")["binance-swap"])
	_, err = Load(writeCollectorConfig(t, renderedTimerPlan("  crypto: {spot: [ap-nanjing]}\n",
		"    crypto: {markets: {swap: {unknown: 1}}}\n")))
	require.Error(t, err)
}

// 暂停要等在途补采分块结束、SCF 定时器停用确认（最长 collectorQuiesceTimeout）：ControlLifecycle 在 CollectMgr 上，
// 它的服务端请求时限必须大于收敛时限，否则线上会出现「已暂停，但在途操作没有结束」（请求先被截断，模块已切到暂停、确认没做完）。
// 路由超时与服务端超时的对齐由 servicecatalog 的 TestLifecycleMethodsAndTimeoutsCoverQuiesce 核对。
func TestCollectMgrRequestTimeoutCoversPauseQuiesce(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "trpc_go.yaml"))
	require.NoError(t, err)
	var config struct {
		Server struct {
			Service []struct {
				Name    string `yaml:"name"`
				Timeout int    `yaml:"timeout"`
			} `yaml:"service"`
		} `yaml:"server"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &config))
	for _, service := range config.Server.Service {
		if service.Name == "trpc.moox.collector.CollectMgr" {
			require.Greater(t, time.Duration(service.Timeout)*time.Millisecond, collectorQuiesceTimeout)
			return
		}
	}
	t.Fatal("没有找到 trpc.moox.collector.CollectMgr 服务")
}

// 空间固定了 symbols_per_function 时不再估算；auto_size 只写部分字段时其余沿用默认值。
func TestScfPlanAutoSizeOverrides(t *testing.T) {
	defaults := defaultSCFPlan()
	fixed := SCFPlanConfig{Fetch: defaults.Fetch, Spaces: map[string]SCFPlanSpaceConfig{"stockcn": {SymbolsPerFunction: 20}}}
	fixed.mergeSpaceDefaults(defaults.Spaces)
	require.Nil(t, fixed.autoSizing("stockcn"), "固定每函数标的数后不估算")
	require.Equal(t, 20, fixed.symbolsPerFunction("stockcn"))

	partial := SCFPlanConfig{Fetch: defaults.Fetch, Spaces: map[string]SCFPlanSpaceConfig{"stockcn": {AutoSize: &SCFPlanAutoSize{MinFunctions: 6}}}}
	partial.mergeSpaceDefaults(defaults.Spaces)
	sizing := partial.autoSizing("stockcn")
	require.NotNil(t, sizing)
	require.Equal(t, 6, sizing.MinFunctions)
	require.Equal(t, 2000, sizing.TargetFetchMS)
	require.Equal(t, 500, sizing.RequestMS)
	require.Nil(t, defaults.autoSizing("crypto"), "加密货币不估算")
}

// 没开云函数采集时，市场默认走云函数的股票空间改为本机拉取；开了时按市场默认值（漏配照旧报错）。
func TestDefaultIngestFollowsSCFPlan(t *testing.T) {
	without := &Config{}
	require.Equal(t, "local", without.DefaultIngest("stockcn"))
	require.Equal(t, "local", without.DefaultIngest("stockus"))
	require.Equal(t, "stream", without.DefaultIngest("crypto"))
	require.Equal(t, "", without.DefaultIngest("unknown"))

	with := &Config{SCFMarkets: map[string]map[string][]string{"stockcn": {"equity": {"ap-nanjing"}}}}
	require.Equal(t, "scf", with.DefaultIngest("stockcn"))
	require.Equal(t, "scf", with.DefaultIngest("stockhk"), "开了云函数时漏配的空间不改成本机拉取")
	require.Equal(t, "stream", with.DefaultIngest("crypto"))
}

// 极速体验下关闭 scf_markets 仅渲染 scf_plan.spaces.stockus：
// bootstrap.Load 必须通过校验，DefaultIngest("stockus") 保持 local，
// 同时 stockus 实时超时取 10s、写入超时 4s、沿用内置 5s not_before_ms、拉取默认允许迟到 90s。
func TestExpressStockUSPlanOverrideWithoutSCFMarkets(t *testing.T) {
	extra := `scf_plan:
  spaces:
    stockus:
      fetch:
        request_timeout_ms: 10000
        storage_timeout_ms: 4000
      markets:
        equity:
          lateness_s: 90
`
	cfg, err := Load(writeCollectorConfig(t, extra))
	require.NoError(t, err)
	require.Empty(t, cfg.SCFMarkets)
	require.Equal(t, "local", cfg.DefaultIngest("stockus"))
	fetch := cfg.SCFPlan.fetchFor("stockus", "equity")
	require.Equal(t, 10000, fetch.RequestTimeoutMS)
	require.Equal(t, 4000, fetch.StorageTimeoutMS)
	require.Equal(t, 5000, fetch.NotBeforeMS, "未覆盖的 not_before_ms 须从内嵌 stockus/market.yaml 补回")
	require.Equal(t, map[string]int{"equity": 90}, cfg.SCFPlan.marketLateness("stockus"))
	require.Equal(t, 800, cfg.SCFPlan.fetchFor("stockcn", "equity").NotBeforeMS, "stockcn 内嵌默认延迟不受 stockus 覆盖影响")
	require.Equal(t, 3000, cfg.SCFPlan.fetchFor("stockcn", "equity").RequestTimeoutMS, "stockcn 超时不继承 stockus 的 10s 覆盖")
	require.Equal(t, 20, cfg.SCFPlan.marketLateness("crypto")["binance-swap"], "crypto 市场默认迟到不受影响")
}
