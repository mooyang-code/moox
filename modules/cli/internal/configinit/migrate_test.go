package configinit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"

	setupconfig "github.com/mooyang-code/moox/modules/cli/internal/setup/config"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
)

// legacyText 把当前格式的示例配置改回旧格式：因子定义带旧字段、没有中文名、海外机叫 legacy-1。
func legacyText(t *testing.T) string {
	t.Helper()
	text := sampleText(t)
	require.Contains(t, text, "[hosts.overseas]")
	text = strings.ReplaceAll(text, "[hosts.overseas]", "[hosts.legacy-1]")
	text = regexp.MustCompile(`(?m)^overseas = `).ReplaceAllString(text, "legacy-1 = ")
	text = regexp.MustCompile(`(?m)^label = .*\n`).ReplaceAllString(text, "")
	text = regexp.MustCompile(`(?m)^factor_id = "(\w+)"\nfile = "price_volume.yaml"\n`).ReplaceAllString(text,
		"factor_id = \"$1\"\nfactor_type = \"timeseries\"\nfile = \"$1.py\"\nname = \"$1\"\noutputs = [\n  \"x_5\",\n  \"x_20\",\n]\nparams_json = '{\"window\":20}'\nlookback_periods = 20\n")
	_, err := setupconfig.Parse([]byte(text))
	require.ErrorContains(t, err, "no longer supported", "夹具必须是旧格式")
	return text
}

func migrateFixture(t *testing.T, text string) (path, root string, keys *configcrypt.MemoryStore) {
	t.Helper()
	root = t.TempDir()
	library := filepath.Join(root, "modules", "factor", "factors")
	require.NoError(t, os.MkdirAll(library, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(library, "price_volume.yaml"), []byte("- factor_id: bias\n  spec: x\n- factor_id: cci\n  spec: x\n- factor_id: min_max\n  spec: x\n- factor_id: quote_volume_mean\n  spec: x\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(library, "common.yaml"), []byte("- factor_id: ma\n  spec: x\n- factor_id: ema\n  spec: x\n- factor_id: macd\n  spec: x\n- factor_id: rsi\n  spec: x\n- factor_id: roc\n  spec: x\n- factor_id: boll\n  spec: x\n- factor_id: atr\n  spec: x\n- factor_id: atr_pct\n  spec: x\n- factor_id: return_std\n  spec: x\n- factor_id: vwap\n  spec: x\n"), 0o644))
	keys = &configcrypt.MemoryStore{}
	sealed, err := configcrypt.Encrypt([]byte(text), keys)
	require.NoError(t, err)
	path = filepath.Join(root, "moox.toml")
	require.NoError(t, os.WriteFile(path, sealed, 0o600))
	return path, root, keys
}

func TestMigratePreviewsWithoutWritingAndReportsNoValues(t *testing.T) {
	path, root, keys := migrateFixture(t, legacyText(t))
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, RenameFrom: "legacy-1", RenameTo: "overseas"})
	require.NoError(t, err)
	require.True(t, report.Encrypted && report.Changed && report.Valid)
	require.False(t, report.Written)
	require.Len(t, report.Factors, 4)
	require.Equal(t, FactorMigration{FactorID: "bias", File: "price_volume.yaml", RemovedKeys: []string{"factor_type", "lookback_periods", "name", "outputs", "params_json"}}, report.Factors[0])
	require.Equal(t, []HostLabelMigration{{"control", "控制机"}, {"storage", "存储机"}, {"overseas", "海外机"}}, report.Labels)
	require.Equal(t, &HostRename{From: "legacy-1", To: "overseas", Changes: 2}, report.Rename)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after, "预览不能改动文件")
}

func TestMigrateWritesBackupAndReencryptsCurrentFormat(t *testing.T) {
	path, root, keys := migrateFixture(t, legacyText(t))
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	now := func() time.Time { return time.Date(2026, 10, 18, 9, 30, 0, 0, time.UTC) }

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, RenameFrom: "legacy-1", RenameTo: "overseas", Write: true, Now: now})
	require.NoError(t, err)
	require.True(t, report.Written)
	require.Equal(t, path+".bak-20261018093000", report.Backup)
	backup, err := os.ReadFile(report.Backup)
	require.NoError(t, err)
	require.Equal(t, original, backup)

	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, configcrypt.IsEncrypted(sealed))
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	manifest, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.Equal(t, "海外机", manifest.HostByID("overseas").Label)
	require.Equal(t, []string{"trade", "access", "egress-proxy", "collector-stream", "callback-dispatcher"}, manifest.Deployments["overseas"])
	require.NotContains(t, string(plain), "legacy-1")
	require.NotContains(t, string(plain), "factor_type")
	require.Contains(t, string(plain), "# 主机命名", "注释保持不动")

	// 再跑一次没有改动。
	again, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true})
	require.NoError(t, err)
	require.False(t, again.Changed || again.Written)
}

func TestMigrateRejectsUnknownFactorsAndBadRenames(t *testing.T) {
	text := legacyText(t)
	path, root, keys := migrateFixture(t, strings.Replace(text, `factor_id = "cci"`, `factor_id = "missing"`, 1))
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys})
	require.ErrorContains(t, err, "因子库里没有因子 missing")

	path, root, keys = migrateFixture(t, text)
	for _, rename := range [][2]string{{"nope", "overseas"}, {"legacy-1", "storage"}, {"legacy-1", "Bad ID"}} {
		_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, RenameFrom: rename[0], RenameTo: rename[1]})
		require.Error(t, err, rename)
	}
	// 不改名时 legacy-1 不在命名表里，不补中文名，但仍能通过校验。
	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys})
	require.NoError(t, err)
	require.Nil(t, report.Rename)
	require.Len(t, report.Labels, 2)
}

func TestMigrateImportsSCFPlanAndEntryHostNetwork(t *testing.T) {
	path, root, keys := migrateFixture(t, sampleText(t))
	plan := filepath.Join(root, "scf.json")
	require.NoError(t, os.WriteFile(plan, []byte(`{"cloud_account":{"account_id":"acct-test","account_name":"Test","credential_secret_id":"AKIDTEST","app_id":"1250000000","cos_region":"ap-guangzhou","cos_bucket":"moox-scf-test-1250000000"},
"memory_mb":256,"symbols_per_function":40,"assumed_egress_ips":2,
"regions":{"ap-hongkong":{"vpc_id":"vpc-test","subnet_id":"subnet-test","access_host":"overseas"}},
"hosts":{"overseas":{"region":"ap-hongkong","private_address":"10.1.2.3"}},
"spaces":[{"space_id":"crypto","markets":{"spot":["ap-hongkong"],"swap":["ap-hongkong"]},"package_name":"moox-collector-crypto-plan","namespace":"moox-crypto-plan"}]}`), 0o600))

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, SCFImport: plan, Write: true, Now: func() time.Time { return time.Unix(0, 0) }})
	require.NoError(t, err)
	require.True(t, report.Valid && report.Written)
	require.Equal(t, &SCFImportReport{Regions: []string{"ap-hongkong"}, Spaces: map[string][]string{"crypto": {"spot", "swap"}}, Hosts: []string{"overseas"}}, report.SCF)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	manifest, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.True(t, manifest.SCFPlan.Enabled)
	require.Equal(t, 256, manifest.SCFPlan.MemoryMB)
	require.Equal(t, "acct-test", manifest.SCFPlan.CloudAccount.AccountID)
	require.Equal(t, "overseas", manifest.SCFPlan.Regions["ap-hongkong"].AccessHost)
	require.Equal(t, "10.1.2.3", manifest.HostByID("overseas").PrivateAddress)
	address, id, err := manifest.SCFPlanAccess("ap-hongkong")
	require.NoError(t, err)
	require.Equal(t, "10.1.2.3:11004", address)
	require.Equal(t, "access@overseas", id)
	require.Equal(t, 1, strings.Count(string(plain), "[scf_plan]"), "旧的 [scf_plan] 被整体替换")

	// 导入引用了不存在的主机时拒绝，不写回。
	bad := filepath.Join(root, "bad.json")
	require.NoError(t, os.WriteFile(bad, []byte(`{"regions":{"ap-hongkong":{"vpc_id":"v","subnet_id":"s","access_host":"nope"}},"hosts":{"nope":{"region":"ap-hongkong","private_address":"10.0.0.1"}},"spaces":[{"space_id":"crypto","markets":{"spot":["ap-hongkong"]}}]}`), 0o600))
	_, err = MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, SCFImport: bad})
	require.ErrorContains(t, err, "没有主机 nope")
}

// cloudfunction 组件已删除（云账号、代码包与云函数并入 collector），[deployments] 里还写着它会让所有命令拒绝配置；
// migrate 把它删掉并写进报告，之后配置通过校验。
func TestMigrateRemovesRetiredCloudFunctionComponent(t *testing.T) {
	text := legacyText(t)
	require.Contains(t, text, `"collector", "factor-mgr"`)
	text = strings.Replace(text, `"collector", "factor-mgr"`, `"collector", "cloudfunction", "factor-mgr"`, 1)
	path, root, keys := migrateFixture(t, text)

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, RenameFrom: "legacy-1", RenameTo: "overseas", Write: true})
	require.NoError(t, err)
	require.Equal(t, []ComponentRemoval{{Component: "cloudfunction", Changes: 1}}, report.RemovedComponents)
	require.True(t, report.Valid && report.Written)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	require.NotContains(t, string(plain), `"cloudfunction"`)
	require.Contains(t, string(plain), `"collector", "factor-mgr"`)
}

// cloudfunction 更早的名字 cloudnode 同样已下线：[deployments] 里还写着它时，migrate 直接删掉，不再改名成 cloudfunction。
func TestMigrateRemovesRetiredCloudNodeComponent(t *testing.T) {
	text := legacyText(t)
	require.Contains(t, text, `"collector", "factor-mgr"`)
	text = strings.Replace(text, `"collector", "factor-mgr"`, `"collector", "cloudnode", "factor-mgr"`, 1)
	path, root, keys := migrateFixture(t, text)

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, RenameFrom: "legacy-1", RenameTo: "overseas", Write: true})
	require.NoError(t, err)
	require.Equal(t, []ComponentRemoval{{Component: "cloudnode", Changes: 1}}, report.RemovedComponents)
	require.True(t, report.Valid && report.Written)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	require.NotContains(t, string(plain), `"cloudnode"`)
	require.NotContains(t, string(plain), `"cloudfunction"`)
	require.Contains(t, string(plain), `"collector", "factor-mgr"`)
}

// console-proxy、web-host 已并入 admin：旧配置的 control 里还写着它们时所有命令都拒绝配置，config edit、config set 也修不了；
// migrate 把两个组件都删掉并写进报告，之后配置通过校验，重复执行不再变化。
func TestMigrateRemovesRetiredConsoleProxyAndWebHost(t *testing.T) {
	text := sampleText(t)
	require.Contains(t, text, `control = ["admin", `)
	text = strings.Replace(text, `control = ["admin", `, `control = ["console-proxy", "web-host", "admin", `, 1)
	_, err := setupconfig.Parse([]byte(text))
	require.ErrorContains(t, err, `"console-proxy"`)
	require.ErrorContains(t, err, "config migrate --yes")
	path, root, keys := migrateFixture(t, text)

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true})
	require.NoError(t, err)
	require.Equal(t, []ComponentRemoval{{Component: "console-proxy", Changes: 1}, {Component: "web-host", Changes: 1}}, report.RemovedComponents)
	require.True(t, report.Valid && report.Written)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	require.NotContains(t, string(plain), `"console-proxy"`)
	require.NotContains(t, string(plain), `"web-host"`)
	require.Contains(t, string(plain), `control = ["admin", `)
	_, err = setupconfig.Parse(plain)
	require.NoError(t, err)

	again, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys})
	require.NoError(t, err)
	require.False(t, again.Changed)
	require.Empty(t, again.RemovedComponents)
}

// 旧的 [placements] 表改名为 [deployments]：新版解析器不再认旧表，migrate 负责转换，而且可以重复执行。
func TestMigrateRenamesLegacyPlacementsTable(t *testing.T) {
	header := regexp.MustCompile(`(?m)^\[deployments\]$`)
	text := header.ReplaceAllString(legacyText(t), "[placements]")
	require.NotRegexp(t, header, text)
	_, err := setupconfig.Parse([]byte(header.ReplaceAllString(sampleText(t), "[placements]")))
	require.ErrorContains(t, err, "[placements] 已改名为 [deployments]")
	path, root, keys := migrateFixture(t, text)

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, RenameFrom: "legacy-1", RenameTo: "overseas", Write: true})
	require.NoError(t, err)
	require.True(t, report.Deployments && report.Valid && report.Written)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	require.Regexp(t, header, string(plain))
	require.NotRegexp(t, `(?m)^\[placements\]$`, string(plain))

	again, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys})
	require.NoError(t, err)
	require.False(t, again.Changed || again.Deployments, "已转换的配置不再变化")
}

func TestMigrateRejectsBothPlacementsAndDeployments(t *testing.T) {
	text := legacyText(t) + "\n[placements]\ncontrol = [\"admin\"]\n"
	path, root, keys := migrateFixture(t, text)
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, RenameFrom: "legacy-1", RenameTo: "overseas"})
	require.ErrorContains(t, err, "同时有 [placements] 与 [deployments]")
}

// legacyFactorText 在当前格式的示例配置上加回旧的因子机写法：[hosts.factor] 只登记登录方式，[factor_engine] 指向它。
func legacyFactorText(t *testing.T, engine string) string {
	t.Helper()
	text := sampleText(t)
	require.Contains(t, text, "\n[egress_proxy]\n")
	legacy := "[hosts.factor]\naddress = \"192.168.0.103\"\nssh = { port = 22, username = \"builder\", password = \"pw\" }\n\n" +
		"# 因子引擎所在的机器：local 表示运行 moox-cli 的这台电脑。\n[factor_engine]\nhost = \"" + engine + "\"\n\n"
	return strings.Replace(text, "[egress_proxy]\n", legacy+"[egress_proxy]\n", 1)
}

// 旧的 [factor_engine] 转成该主机的只能出站与两个外部程序部署，说明注释一并去掉；重复执行结果不变。
func TestMigrateConvertsFactorEngineIntoAnOutboundDeploymentHost(t *testing.T) {
	text := legacyFactorText(t, "factor")
	_, err := setupconfig.Parse([]byte(text))
	require.ErrorContains(t, err, "[factor_engine] 已取消", "夹具必须是旧格式")
	path, root, keys := migrateFixture(t, text)

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true})
	require.NoError(t, err)
	require.Equal(t, &FactorEngineMigration{Host: "factor"}, report.FactorEngine)
	require.True(t, report.Valid && report.Written)
	require.Contains(t, report.Labels, HostLabelMigration{Host: "factor", Label: "因子机"})

	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	require.NotContains(t, string(plain), "factor_engine")
	require.NotContains(t, string(plain), "因子引擎所在的机器")
	snapshot, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	host := snapshot.HostByID("factor")
	require.Equal(t, "outbound", host.Reachability)
	require.Equal(t, "因子机", host.Label)
	require.Equal(t, []string{"factor-engine", "archive-worker"}, snapshot.Deployments["factor"])

	again, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys})
	require.NoError(t, err)
	require.False(t, again.Changed || again.FactorEngine != nil, "已转换的配置不再变化")
}

func TestMigrateKeepsExistingFactorDeploymentsAndAddsMissingOnes(t *testing.T) {
	text := legacyFactorText(t, "factor")
	text = regexp.MustCompile(`(?m)^(overseas = .*)$`).ReplaceAllString(text, "$1\nfactor = [\"factor-engine\"]")
	path, root, keys := migrateFixture(t, text)
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true})
	require.NoError(t, err)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	snapshot, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.Equal(t, []string{"factor-engine", "archive-worker"}, snapshot.Deployments["factor"])
}

func TestMigrateRejectsLocalFactorEngine(t *testing.T) {
	path, root, keys := migrateFixture(t, legacyFactorText(t, "local"))
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys})
	require.ErrorContains(t, err, "\"local\" 已不再支持")
	require.ErrorContains(t, err, "Linux")
}

func TestMigrateRejectsFactorEngineWithUnknownHost(t *testing.T) {
	path, root, keys := migrateFixture(t, legacyFactorText(t, "missing"))
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys})
	require.ErrorContains(t, err, "没有登记在 [hosts.missing]")
}

// --add-deployment 把组件并入主机的 [deployments] 列表：保留已有组件、不重复，写回后仍是合法配置。
func TestMigrateAddsMissingDeploymentsToAHost(t *testing.T) {
	path, root, keys := migrateFixture(t, legacyFactorText(t, "factor"))
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true})
	require.NoError(t, err)

	report, err := MigrateFile(path, MigrateOptions{
		RepoRoot: root, Keys: keys, Write: true, Now: func() time.Time { return time.Now().Add(time.Hour) },
		AddDeploymentHost: "factor", AddDeploymentComponents: []string{"factor-engine", "access"},
	})
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"factor": {"access"}}, report.AddedDeployments)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	snapshot, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.Equal(t, []string{"factor-engine", "archive-worker", "access"}, snapshot.Deployments["factor"])

	again, err := MigrateFile(path, MigrateOptions{
		RepoRoot: root, Keys: keys,
		AddDeploymentHost: "factor", AddDeploymentComponents: []string{"access"},
	})
	require.NoError(t, err)
	require.Empty(t, again.AddedDeployments)
	require.False(t, again.Changed, "重复执行不产生改动")
}

func TestMigrateAddDeploymentRejectsUnknownHostAndComponent(t *testing.T) {
	path, root, keys := migrateFixture(t, sampleText(t))
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, AddDeploymentHost: "nowhere", AddDeploymentComponents: []string{"access"}})
	require.ErrorContains(t, err, "没有主机 nowhere")
	_, err = MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, AddDeploymentHost: "storage", AddDeploymentComponents: []string{"no-such-component"}})
	require.Error(t, err, "未知组件由配置校验拒绝")
}

// [deployments] 里主机的列表是单引号或多行写法时也按 TOML 读到原有组件，写回时不丢。
func TestMigrateAddDeploymentReadsSingleQuotedAndMultilineArrays(t *testing.T) {
	line := regexp.MustCompile(`(?m)^storage = \[.*\]\n`)
	for name, replacement := range map[string]string{
		"单引号": "storage = ['storage-primary', 'storage-view', 'access'] # 单引号\n",
		"多行":  "storage = [\n  'storage-primary',\n  \"storage-view\",\n  'access',\n]\n",
	} {
		t.Run(name, func(t *testing.T) {
			text := sampleText(t)
			require.True(t, line.MatchString(text))
			path, root, keys := migrateFixture(t, line.ReplaceAllString(text, replacement))
			report, err := MigrateFile(path, MigrateOptions{
				RepoRoot: root, Keys: keys, Write: true,
				AddDeploymentHost: "storage", AddDeploymentComponents: []string{"access", "eventbus"},
			})
			require.NoError(t, err)
			require.Equal(t, map[string][]string{"storage": {"eventbus"}}, report.AddedDeployments)
			sealed, err := os.ReadFile(path)
			require.NoError(t, err)
			plain, err := configcrypt.Decrypt(sealed, keys)
			require.NoError(t, err)
			snapshot, err := setupconfig.Parse(plain)
			require.NoError(t, err)
			require.Equal(t, []string{"storage-primary", "storage-view", "access", "eventbus"}, snapshot.Deployments["storage"])
		})
	}
}

// --add-egress-domain 把域名追加到 [egress_proxy] http_domains：已在名单里（同名或被 *. 后缀覆盖）的不重复，重复执行没有改动。
func TestMigrateAddsEgressDomains(t *testing.T) {
	path, root, keys := migrateFixture(t, sampleText(t))
	report, err := MigrateFile(path, MigrateOptions{
		RepoRoot: root, Keys: keys, Write: true,
		AddEgressDomains: []string{"openapi.okx.com", "fapi.binance.com", " WWW.OKX.COM ", "*.okx.com"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"www.okx.com", "*.okx.com"}, report.AddedEgressDomains)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	manifest, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.Equal(t, []string{"*.binance.com", "data-api.binance.vision", "openapi.okx.com", "www.okx.com", "*.okx.com"}, manifest.EgressProxy.HTTPDomains)
	require.Equal(t, 1, strings.Count(string(plain), "http_domains"))

	again, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, AddEgressDomains: []string{"openapi.okx.com", "www.okx.com"}})
	require.NoError(t, err)
	require.Empty(t, again.AddedEgressDomains)
	require.False(t, again.Changed, "重复执行不产生改动")
}

// 没写 http_domains（多行写法也一样）时从默认名单开始追加，不丢掉默认的币安与 OKX 域名。
func TestMigrateAddEgressDomainStartsFromDefaultsAndReplacesMultilineArray(t *testing.T) {
	text := sampleText(t)
	line := regexp.MustCompile(`(?m)^http_domains = .*\n`)
	require.True(t, line.MatchString(text))

	path, root, keys := migrateFixture(t, line.ReplaceAllString(text, ""))
	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, AddEgressDomains: []string{"www.okx.com"}})
	require.NoError(t, err)
	require.Equal(t, []string{"www.okx.com"}, report.AddedEgressDomains)

	multiline := line.ReplaceAllString(text, "http_domains = [\n  \"*.binance.com\",\n  \"openapi.okx.com\",\n]\n")
	path, root, keys = migrateFixture(t, multiline)
	_, err = MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true, AddEgressDomains: []string{"www.okx.com"}})
	require.NoError(t, err)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	manifest, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.Equal(t, []string{"*.binance.com", "openapi.okx.com", "www.okx.com"}, manifest.EgressProxy.HTTPDomains)
}

// 单引号写法（TOML 字面字符串）也能读到原有域名，写回时不丢。
func TestMigrateAddEgressDomainReadsSingleQuotedArray(t *testing.T) {
	text := regexp.MustCompile(`(?m)^http_domains = .*\n`).ReplaceAllString(sampleText(t), "http_domains = ['*.binance.com', 'openapi.okx.com'] # 单引号\n")
	path, root, keys := migrateFixture(t, text)
	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true, AddEgressDomains: []string{"www.okx.com", "fapi.binance.com"}})
	require.NoError(t, err)
	require.Equal(t, []string{"www.okx.com"}, report.AddedEgressDomains, "fapi.binance.com 已被 *.binance.com 覆盖")
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	manifest, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.Equal(t, []string{"*.binance.com", "openapi.okx.com", "www.okx.com"}, manifest.EgressProxy.HTTPDomains)
}

func TestMigrateAddEgressDomainRejectsInvalidDomain(t *testing.T) {
	path, root, keys := migrateFixture(t, sampleText(t))
	for _, bad := range []string{"https://openapi.okx.com", "127.0.0.1", "okx"} {
		_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, AddEgressDomains: []string{bad}})
		require.ErrorContains(t, err, "不是合法域名", bad)
	}
}

func TestMigrateSetsHostReachability(t *testing.T) {
	path, root, keys := migrateFixture(t, legacyFactorText(t, "factor"))
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true})
	require.NoError(t, err)
	read := func() setupconfig.Manifest {
		sealed, err := os.ReadFile(path)
		require.NoError(t, err)
		plain, err := configcrypt.Decrypt(sealed, keys)
		require.NoError(t, err)
		snapshot, err := setupconfig.Parse(plain)
		require.NoError(t, err)
		return snapshot
	}
	require.Equal(t, "outbound", read().HostByID("factor").Reachability)

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true, Now: func() time.Time { return time.Now().Add(time.Hour) }, ReachabilityHost: "overseas", Reachability: "outbound"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"overseas": "outbound"}, report.Reachability)
	require.Equal(t, "outbound", read().HostByID("overseas").Reachability)

	_, err = MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true, Now: func() time.Time { return time.Now().Add(2 * time.Hour) }, ReachabilityHost: "overseas", Reachability: "direct"})
	require.NoError(t, err)
	require.Empty(t, read().HostByID("overseas").Reachability)
	_, err = MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, ReachabilityHost: "overseas", Reachability: "sideways"})
	require.ErrorContains(t, err, "direct 或 outbound")
}

func TestMigrateSetsFactorsEnabled(t *testing.T) {
	text := regexp.MustCompile(`(?m)^enabled = true$`).ReplaceAllString(sampleText(t), "enabled = false")
	path, root, keys := migrateFixture(t, text)
	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true, FactorsEnabled: "true"})
	require.NoError(t, err)
	require.Equal(t, "true", report.FactorsEnabled)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	manifest, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.True(t, manifest.Factors.Enabled)

	_, err = MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, FactorsEnabled: "yes"})
	require.ErrorContains(t, err, "true 或 false")
}

func TestMigrateRemovesTLSMode(t *testing.T) {
	plain := "[hosts.control]\nlabel = \"控制机\"\ntls_mode = \"auto\"\nssh = { port = 22 }\n"
	report := MigrateReport{}
	migrated, err := migrateManifestText([]byte(plain), nil, "", "", &report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(migrated), "tls_mode") || len(report.RemovedTLSMode) != 1 || report.RemovedTLSMode[0] != "control" {
		t.Fatalf("没有删掉 tls_mode：%s %+v", migrated, report)
	}
}

// [[scf_plan.spaces]] 里的 default_ingest、default_executor 删掉，其余键与别的表里的同名键不动；重复执行结果不变。
func TestMigrateRemovesIngestDefaults(t *testing.T) {
	plain := "[[scf_plan.spaces]]\nspace_id = \"crypto\"\ndefault_ingest = \"stream\"\ndefault_executor = \"local\"\n[scf_plan.spaces.markets]\nspot = [\"ap-hongkong\"]\n\n[[scf_plan.spaces]]\nspace_id = \"stockcn\"\ndefault_ingest = \"pull\"\n\n[other]\ndefault_ingest = \"keep\"\n"
	report := MigrateReport{}
	migrated, err := migrateManifestText([]byte(plain), nil, "", "", &report)
	require.NoError(t, err)
	require.Equal(t, 3, report.RemovedIngestDefaults)
	require.Equal(t, "[[scf_plan.spaces]]\nspace_id = \"crypto\"\n[scf_plan.spaces.markets]\nspot = [\"ap-hongkong\"]\n\n[[scf_plan.spaces]]\nspace_id = \"stockcn\"\n\n[other]\ndefault_ingest = \"keep\"\n", string(migrated))
	again := MigrateReport{}
	second, err := migrateManifestText(migrated, nil, "", "", &again)
	require.NoError(t, err)
	require.Zero(t, again.RemovedIngestDefaults)
	require.Equal(t, string(migrated), string(second))
}

// [egress_proxy.dns] 整个表删掉，前后的表和下一个表的说明注释不动；重复执行结果不变。
func TestMigrateRemovesEgressDNS(t *testing.T) {
	plain := "[egress_proxy]\nhttp_domains = [\"*.binance.com\"]\n\n[egress_proxy.dns]\nprobe_port = 443\ndomains = [\"api.binance.com\"]\n\n# 日志\n[local_logs]\nbackup_count = 5\n"
	report := MigrateReport{}
	migrated, err := migrateManifestText([]byte(plain), nil, "", "", &report)
	require.NoError(t, err)
	require.True(t, report.RemovedEgressDNS)
	require.Equal(t, "[egress_proxy]\nhttp_domains = [\"*.binance.com\"]\n\n\n# 日志\n[local_logs]\nbackup_count = 5\n", string(migrated))
	again := MigrateReport{}
	second, err := migrateManifestText(migrated, nil, "", "", &again)
	require.NoError(t, err)
	require.False(t, again.RemovedEgressDNS)
	require.Equal(t, string(migrated), string(second))
}

// 整条重写时保留原条目首行、末行的行尾注释；多行数组中间几行的注释保不住，报告里列出条目位置。
func TestMigrateRewriteKeepsTrailingComments(t *testing.T) {
	decrypt := func(t *testing.T, path string, keys *configcrypt.MemoryStore) string {
		t.Helper()
		sealed, err := os.ReadFile(path)
		require.NoError(t, err)
		plain, err := configcrypt.Decrypt(sealed, keys)
		require.NoError(t, err)
		_, err = setupconfig.Parse(plain)
		require.NoError(t, err)
		return string(plain)
	}
	t.Run("单行条目的行尾注释", func(t *testing.T) {
		text := regexp.MustCompile(`(?m)^http_domains = .*\n`).ReplaceAllString(sampleText(t), "http_domains = ['*.binance.com', 'openapi.okx.com'] # 走海外机 \"出口\"\n")
		path, root, keys := migrateFixture(t, text)
		report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true, AddEgressDomains: []string{"www.okx.com"}})
		require.NoError(t, err)
		require.Empty(t, report.DroppedComments)
		require.Contains(t, decrypt(t, path, keys), `http_domains = ["*.binance.com", "openapi.okx.com", "www.okx.com"]   # 走海外机 "出口"`)
	})
	t.Run("多行条目首行末行保留、中间几行提示", func(t *testing.T) {
		line := regexp.MustCompile(`(?m)^storage = \[.*\]\n`)
		text := line.ReplaceAllString(sampleText(t), "storage = [ # 存储机\n  'storage-primary', # 主库\n  'storage-view',\n  'access',\n] # 末行\n")
		path, root, keys := migrateFixture(t, text)
		report, err := MigrateFile(path, MigrateOptions{
			RepoRoot: root, Keys: keys, Write: true,
			AddDeploymentHost: "storage", AddDeploymentComponents: []string{"eventbus"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"[deployments] storage：该条目中间几行的注释已去掉"}, report.DroppedComments)
		plain := decrypt(t, path, keys)
		require.Contains(t, plain, `storage = ["storage-primary", "storage-view", "access", "eventbus"]   # 存储机 # 末行`)
		require.NotContains(t, plain, "# 主库")
	})
	t.Run("井号在字符串里不算注释", func(t *testing.T) {
		require.Empty(t, lineComment(`a = ["x#y", 'z#w']`))
		require.Equal(t, "# 真注释", lineComment(`a = ["x\"#y"] # 真注释`))
	})
}

// --add-logging-cls 补上一段没有启用的 [logging.cls]；已经有这一段时不动。补完的整份配置能通过校验。
func TestAddLoggingCLSOnce(t *testing.T) {
	plain := []byte("[admin]\nusername = \"admin\"\n\n\n")
	added, changed := addLoggingCLS(plain)
	require.True(t, changed)
	require.Equal(t, 1, strings.Count(string(added), "[logging.cls]"))
	require.Equal(t, 1, strings.Count(string(added), "[logging]\nretention_days = 2"))
	require.Contains(t, string(added), "enabled = false")
	// 已经有 [logging] 的文件只补 [logging.cls]。
	partial, changed := addLoggingCLS([]byte("[logging]\nretention_days = 7\n"))
	require.True(t, changed)
	require.Equal(t, 1, strings.Count(string(partial), "[logging]\n"))
	require.Contains(t, string(partial), "retention_days = 7")
	again, changed := addLoggingCLS(added)
	require.False(t, changed)
	require.Equal(t, string(added), string(again))
}

func TestMigrateWithLoggingCLSStaysValid(t *testing.T) {
	path, root, keys := migrateFixture(t, legacyFactorText(t, "factor"))
	_, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, Write: true, AddLoggingCLS: true})
	require.NoError(t, err)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(plain), "[logging.cls]"))
	snapshot, err := setupconfig.Parse(plain)
	require.NoError(t, err)
	require.False(t, snapshot.Logging.CLS.Enabled)
	require.Equal(t, "warn", snapshot.Logging.CLS.MinLevel)
}

// 已下线的 storage-node 留在 [deployments] 里会让所有命令拒绝配置：校验报错写出组件名并提示 migrate，
// migrate 把它删掉并写进报告，之后配置通过校验，重复执行不再变化。
func TestMigrateRemovesRetiredDeploymentComponent(t *testing.T) {
	text := legacyText(t)
	require.Contains(t, text, `"storage-primary"`)
	text = strings.Replace(text, `"storage-primary"`, `"storage-primary", "storage-node"`, 1)
	_, err := setupconfig.Parse([]byte(strings.Replace(sampleText(t), `"storage-primary"`, `"storage-primary", "storage-node"`, 1)))
	require.ErrorContains(t, err, `"storage-node"`)
	require.ErrorContains(t, err, "config migrate --yes")
	path, root, keys := migrateFixture(t, text)

	report, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys, RenameFrom: "legacy-1", RenameTo: "overseas", Write: true})
	require.NoError(t, err)
	require.Equal(t, []ComponentRemoval{{Component: "storage-node", Changes: 1}}, report.RemovedComponents)
	require.True(t, report.Valid && report.Written)
	sealed, err := os.ReadFile(path)
	require.NoError(t, err)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	require.NotContains(t, string(plain), `"storage-node"`)
	require.Contains(t, string(plain), `"storage-primary"`)

	again, err := MigrateFile(path, MigrateOptions{RepoRoot: root, Keys: keys})
	require.NoError(t, err)
	require.False(t, again.Changed)
	require.Empty(t, again.RemovedComponents)
}

// 单行数组的开头、中间、结尾，多行数组里独占一行的已下线组件都删掉，逗号保持合法；注释行不动。
func TestRemoveRetiredComponentsHandlesArrayPositions(t *testing.T) {
	blocks := splitBlocks(strings.Split(strings.Join([]string{
		"[deployments]",
		"# \"storage-node\" 已并入 storage-primary",
		"a = ['storage-node', 'admin']",
		"b = [\"access\", \"storage-node\", \"eventbus\"]",
		"c = [\"storage-primary\", \"storage-node\"]",
		"d = [\"storage-node\"]",
		"e = [",
		"  \"access\",",
		"  \"storage-node\",",
		"]",
		"",
	}, "\n"), "\n"))
	var report MigrateReport
	removeRetiredComponents(blocks, &report)
	var out []string
	for _, b := range blocks {
		out = append(out, b.lines...)
	}
	require.Equal(t, strings.Join([]string{
		"[deployments]",
		"# \"storage-node\" 已并入 storage-primary",
		"a = ['admin']",
		"b = [\"access\", \"eventbus\"]",
		"c = [\"storage-primary\"]",
		"d = []",
		"e = [",
		"  \"access\",",
		"]",
		"",
	}, "\n"), strings.Join(out, "\n"))
	require.Equal(t, []ComponentRemoval{{Component: "storage-node", Changes: 5}}, report.RemovedComponents)
	_, err := toml.Decode(strings.Join(out, "\n"), &map[string]any{})
	require.NoError(t, err)
}
