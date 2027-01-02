package topology

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
)

const validConfig = `[eventbus]
port = 4222

[hosts.control]
address = "192.0.2.10"
region = "ap-nanjing"
ssh = { port = 22, username = "ubuntu", private_key_file = "~/.ssh/moox_ed25519" }

[deployments]
control = ["admin", "eventbus"]
`

const validSecrets = `[admin]
username = "admin"
password = "admin-password"

[tencent_cloud]
secret_id = "secret-id"
secret_key = "secret-key"
`

func TestParseRepositoryExample(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "moox.toml.example"))
	require.NoError(t, err)
	cfg, err := Parse(raw)
	require.NoError(t, err)
	assert.Equal(t, "/data/moox", cfg.Paths.DeployRoot)
	assert.Equal(t, "control", cfg.ControlHost().Name)
	assert.Equal(t, "控制机", cfg.ControlHost().Label)
	assert.Equal(t, "ap-guangzhou", cfg.CloudRegion())
	assert.Equal(t, "storage", cfg.StorageHost().Name)
	assert.Equal(t, "storage", cfg.EventBusHost().Name)
	assert.True(t, cfg.HasEgressProxy())
	assert.Equal(t, "outbound", cfg.HostByID("factor").Reachability)
	// 外部入口：存储机、交易机开，控制机、因子机不开；默认入口是存储机。
	assert.True(t, cfg.HostByID("storage").ExternalEntry)
	assert.True(t, cfg.HostByID("trading").ExternalEntry)
	assert.False(t, cfg.HostByID("control").ExternalEntry)
	assert.False(t, cfg.HostByID("factor").ExternalEntry)
	assert.Equal(t, "storage", cfg.EntryHost().Name)
	topology, err := cfg.Topology()
	require.NoError(t, err)
	for _, host := range topology.Hosts {
		assert.Equal(t, host.ID == "storage" || host.ID == "trading", host.ExternalEntry, host.ID)
	}
	assert.Empty(t, cfg.Overrides)
}

func TestParseDefaultsAndHostProjection(t *testing.T) {
	cfg, err := Parse([]byte(strings.Replace(validConfig, "[eventbus]\nport = 4222\n", "", 1)))
	require.NoError(t, err)
	assert.Equal(t, DefaultDeployRoot, cfg.Paths.DeployRoot)
	assert.Equal(t, 4222, cfg.EventBus.Port)
	assert.Equal(t, "ap-nanjing", cfg.CloudRegion(), "腾讯云的默认地域取控制机的 region")
	host := cfg.ControlHost()
	require.Len(t, host.IdentityFiles(), 1)
	assert.True(t, strings.HasSuffix(host.IdentityFiles()[0], filepath.Join(".ssh", "moox_ed25519")))
	assert.False(t, strings.HasPrefix(host.IdentityFiles()[0], "~"))
	assert.Equal(t, []string{"*.binance.com", "data-api.binance.vision", "openapi.okx.com", "api.hyperliquid.xyz", "api.hyperliquid-testnet.xyz"}, cfg.EgressProxy.HTTPDomains)
	assert.Equal(t, "1m", cfg.CollectorRetention.MaintenanceInterval)
	assert.NotEmpty(t, cfg.StorageRetention.Defaults)

	noKey, err := Parse([]byte(strings.Replace(validConfig, `, private_key_file = "~/.ssh/moox_ed25519"`, "", 1)))
	require.NoError(t, err)
	assert.Nil(t, noKey.ControlHost().IdentityFiles(), "没配私钥时用 ssh-agent 与默认私钥")
}

// 放错文件的秘密段直接报错并指出应写入秘密文件；未知键严格拒绝。
func TestParseRejectsMisplacedSecretsAndUnknownKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want []string
	}{
		"[admin]":         {"[admin]\nusername = \"admin\"\n" + validConfig, []string{"[admin]", SecretsFileName}},
		"[tencent_cloud]": {"[tencent_cloud]\nsecret_id = \"x\"\n" + validConfig, []string{"[tencent_cloud]", SecretsFileName}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			require.Error(t, err)
			for _, want := range tc.want {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
	for _, unknown := range []string{
		"unexpected = true\n" + validConfig,
		validConfig + "\n[notification]\nchannel_type = \"wecom\"\n",
		validConfig + "\n[local_logs]\nmax_size_mb = 50\n",
	} {
		_, err := Parse([]byte(unknown))
		require.ErrorContains(t, err, "不认识的键")
	}
}

func TestParseRejectsOldEncryptedFormat(t *testing.T) {
	restore := configcrypt.SetDefaultForTest(memoryKeys{})
	t.Cleanup(restore)
	sealed, err := configcrypt.Encrypt([]byte(validConfig), configcrypt.Default())
	require.NoError(t, err)
	_, err = Parse(sealed)
	require.ErrorContains(t, err, "旧格式")
}

func TestParseValidatesTopology(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"没有 eventbus":    {strings.Replace(validConfig, `, "eventbus"`, "", 1), "deployments must include eventbus"},
		"组件不在目录里":        {strings.Replace(validConfig, `"eventbus"`, `"eventbus", "storage-node"`, 1), "不在服务目录里"},
		"已删除的 access 组件": {strings.Replace(validConfig, `"eventbus"`, `"eventbus", "access"`, 1), "不在服务目录里"},
		"只能出站的主机开外部入口":   {strings.Replace(validConfig, `region = "ap-nanjing"`, "reachability = \"outbound\"\nexternal_entry = true", 1), "external_entry"},
		"主机级组件":          {strings.Replace(validConfig, `"eventbus"`, `"eventbus", "host-gateway"`, 1), "由系统自动部署"},
		"部署根是相对路径":       {"[paths]\ndeploy_root = \"data\"\n" + validConfig, "paths.deploy_root"},
		"Collector 维护":   {validConfig + "\n[collector_retention]\nmaintenance_offset = \"2m\"\n", "maintenance_offset"},
		"停用不在部署里的组件":     {validConfig + "\n[deployments_disabled]\ncontrol = [\"collector\"]\n", "deployments_disabled"},
		"停用受保护组件":        {validConfig + "\n[deployments_disabled]\ncontrol = [\"admin\"]\n", "deployments"},
		"停用控制机":          {strings.Replace(validConfig, `region = "ap-nanjing"`, "region = \"ap-nanjing\"\nenabled = false", 1), "control host"},
		"交易所接入组件在大陆":     {strings.Replace(validConfig, `control = ["admin", "eventbus"]`, `control = ["admin", "eventbus", "egress-proxy"]`, 1), "必须部署在中国大陆以外"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestOverridesAreValidatedButNotApplied(t *testing.T) {
	cfg, err := Parse([]byte(validConfig + `
[overrides."factor-engine"."engine.yaml"]
"window.lookback" = 50000
"compute.max_memory" = "8GiB"
"compute.enabled" = true
`))
	require.NoError(t, err)
	assert.Equal(t, int64(50000), cfg.Overrides["factor-engine"]["engine.yaml"]["window.lookback"])
	assert.Equal(t, "8GiB", cfg.Overrides["factor-engine"]["engine.yaml"]["compute.max_memory"])

	for name, tc := range map[string]struct{ body, want string }{
		"组件不在目录里": {"[overrides.\"no-such\".\"app.yaml\"]\n\"a\" = 1\n", "组件不在服务目录里"},
		"文件名带目录":  {"[overrides.\"collector\".\"config/app.yaml\"]\n\"a\" = 1\n", "只写文件名"},
		"键路径有空段":  {"[overrides.\"collector\".\"app.yaml\"]\n\"a..b\" = 1\n", "键路径"},
		"值是数组":    {"[overrides.\"collector\".\"app.yaml\"]\n\"a\" = [1, 2]\n", "值只能是"},
		// 少写一层：解析库会把标量解成 nil 的表，也不报没解析的键，必须由校验拦下，否则调参悄悄不生效。
		"少写配置文件名": {"[overrides.\"factor-engine\"]\n\"window.lookback\" = 50000\n", "少写了配置文件名这一层"},
		"少写组件表":   {"[overrides]\n\"factor-engine\" = 1\n", "不是表"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(validConfig + "\n" + tc.body))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestLoadAnyPathAndSecretsBeside(t *testing.T) {
	restore := configcrypt.SetDefaultForTest(memoryKeys{})
	t.Cleanup(restore)
	dir := filepath.Join(t.TempDir(), "deploy", "prod")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	configPath := filepath.Join(dir, "site.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(validConfig), 0o644))
	cfg, err := Load(configPath)
	require.NoError(t, err, "明文的 moox.toml 不要求 0600，可以放在任意路径")
	assert.Equal(t, filepath.Join(dir, SecretsFileName), cfg.SecretsPath())

	_, err = LoadSecrets(configPath)
	require.ErrorContains(t, err, "读不到")

	secretsPath := filepath.Join(dir, SecretsFileName)
	require.NoError(t, os.WriteFile(secretsPath, []byte(validSecrets), 0o644))
	require.NoError(t, os.Chmod(secretsPath, 0o644))
	if permissionsChecked {
		_, err = LoadSecrets(configPath)
		require.ErrorContains(t, err, "0600")
	}

	require.NoError(t, os.Chmod(secretsPath, 0o600))
	secrets, err := LoadSecrets(configPath)
	require.NoError(t, err, "明文保存的秘密文件也能读，config encrypt 再加密")
	assert.Equal(t, "admin", secrets.Admin.Username)

	sealed, err := configcrypt.Encrypt([]byte(validSecrets), configcrypt.Default())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(secretsPath, sealed, 0o600))
	secrets, err = LoadSecrets(configPath)
	require.NoError(t, err)
	assert.Equal(t, "secret-id", secrets.TencentCloud.SecretID)
	secrets.Clear()
	assert.Empty(t, secrets.Admin.Password)
	assert.Empty(t, secrets.TencentCloud.SecretKey)
	assert.Empty(t, secrets.Notification.WebhookURL)
}

func TestParseSecretsRules(t *testing.T) {
	// 秘密文件严格拒绝未声明的键（包含已移除的 [[exchange_keys]] / tencent_cloud.region）。
	for _, unknown := range []string{
		validSecrets + "\n[[exchange_keys]]\nname = \"main\"\nexchange = \"okx\"\n",
		strings.Replace(validSecrets, `secret_key = "secret-key"`, "secret_key = \"secret-key\"\nregion = \"ap-guangzhou\"", 1),
		validSecrets + "\n[hosts.control]\naddress = \"192.0.2.10\"\n",
	} {
		_, err := ParseSecrets([]byte(unknown))
		require.ErrorContains(t, err, "写在 moox.toml 里")
	}

	// 解析错误只给行号与键名，不带那一行的内容。
	_, err := ParseSecrets([]byte("[admin]\nusername = \"admin\"\npassword = super-secret-value\n"))
	require.ErrorContains(t, err, "第 3 行")
	assert.NotContains(t, err.Error(), "super-secret-value")

	_, err = ParseSecrets([]byte(validSecrets))
	require.NoError(t, err)
}

// [notification] 是可选的初始告警渠道：没有这一段、三项全空都算没配；填了地址就按 Monitor 添加渠道的规则校验，
// 错误信息不含地址和密钥。
func TestParseSecretsNotificationIsOptionalAndValidated(t *testing.T) {
	const feishuHook = "https://open.feishu.cn/open-apis/bot/v2/hook/hook-token"

	secrets, err := ParseSecrets([]byte(validSecrets))
	require.NoError(t, err)
	assert.False(t, secrets.Notification.Configured())

	secrets, err = ParseSecrets([]byte(validSecrets + "\n[notification]\nchannel_type = \"\"\nwebhook_url = \"\"\nsecret = \"\"\n"))
	require.NoError(t, err)
	assert.False(t, secrets.Notification.Configured())

	secrets, err = ParseSecrets([]byte(validSecrets + "\n[notification]\nchannel_type = \" feishu \"\nwebhook_url = \" " + feishuHook + " \"\nsecret = \" sign-secret \"\n"))
	require.NoError(t, err)
	assert.Equal(t, Notification{ChannelType: "feishu", WebhookURL: feishuHook, Secret: "sign-secret"}, secrets.Notification)
	assert.True(t, secrets.Notification.Configured())

	for name, section := range map[string]string{
		"类型不认识":      "channel_type = \"slack\"\nwebhook_url = \"" + feishuHook + "\"\n",
		"地址不属于该平台":   "channel_type = \"wecom\"\nwebhook_url = \"" + feishuHook + "\"\n",
		"企业微信带密钥":    "channel_type = \"wecom\"\nwebhook_url = \"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=k\"\nsecret = \"sign-secret\"\n",
		"只有密钥没有地址":   "channel_type = \"feishu\"\nsecret = \"sign-secret\"\n",
		"只有类型没有地址":   "channel_type = \"feishu\"\n",
		"地址不是 HTTPS": "channel_type = \"feishu\"\nwebhook_url = \"http://open.feishu.cn/open-apis/bot/v2/hook/hook-token\"\n",
	} {
		_, err := ParseSecrets([]byte(validSecrets + "\n[notification]\n" + section))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "notification", name)
		for _, leaked := range []string{"hook-token", "sign-secret", "feishu.cn"} {
			assert.NotContains(t, err.Error(), leaked, name)
		}
	}
}

// 腾讯云日志服务已不再使用：moox.toml 与秘密文件里的 [logging]（含 [logging.cls]）都被拒绝，
// 报错指明是哪一段，不带任何值。
func TestRemovedLoggingSectionsAreRejectedBySection(t *testing.T) {
	for _, body := range []string{
		validConfig + "\n[logging]\nretention_days = 7\n",
		validConfig + "\n[logging]\nretention_days = 7\n\n[logging.cls]\nenabled = false\nendpoint = \"endpoint-value\"\n",
	} {
		_, err := Parse([]byte(body))
		require.ErrorContains(t, err, "moox.toml 里的 [logging] 已经不用了", body)
		assert.NotContains(t, err.Error(), "endpoint-value")
	}

	for _, body := range []string{
		validSecrets + "\n[logging.cls]\nwriter_secret_id = \"writer-id-value\"\nwriter_secret_key = \"writer-key-value\"\n",
		validSecrets + "\n[logging]\n",
		validSecrets + "\n[logging]\n[logging.cls]\nwriter_secret_id = \"writer-id-value\"\n",
	} {
		_, err := ParseSecrets([]byte(body))
		require.ErrorContains(t, err, SecretsFileName+" 里的 [logging] 已经不用了", body)
		assert.NotContains(t, err.Error(), "writer-id-value")
		assert.NotContains(t, err.Error(), "writer-key-value")
		assert.NotContains(t, err.Error(), "写在 moox.toml 里", "不要提示挪到 moox.toml")
	}
}

// memoryKeys 是测试用的固定密钥。
type memoryKeys struct{}

var testKey = []byte("0123456789abcdef0123456789abcdef")

func (memoryKeys) Load() ([]byte, error)         { return testKey, nil }
func (memoryKeys) LoadOrCreate() ([]byte, error) { return testKey, nil }
func (memoryKeys) Where() string                 { return "测试密钥" }

// 主机 enabled 不写为启用；[deployments_disabled] 只改部署的登记状态；停用的主机只留 host-gateway 的单元在跑。
func TestHostAndDeploymentEnablement(t *testing.T) {
	// Declared 会读 ssh.private_key_file 指向的私钥：用临时的家目录，不依赖本机有没有 ~/.ssh/moox_ed25519。
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".ssh", "moox_ed25519"), []byte("test-private-key\n"), 0o600))
	cfg, err := Parse([]byte(strings.Replace(validConfig, `control = ["admin", "eventbus"]`, `control = ["admin", "eventbus", "collector"]`, 1) + `
[hosts.factor]
address = "192.0.2.30"
reachability = "outbound"
enabled = false
ssh = { port = 22, username = "builder" }

[deployments_disabled]
control = ["collector"]
`))
	require.NoError(t, err)
	require.True(t, cfg.HostByID("control").Enabled)
	require.False(t, cfg.HostByID("factor").Enabled)
	require.False(t, cfg.DeploymentEnabled("control", "collector"))
	require.True(t, cfg.DeploymentEnabled("control", "admin"))
	require.False(t, cfg.UnitEnabled("control", "collector"))
	require.True(t, cfg.UnitEnabled("control", "host-agent"))
	require.True(t, cfg.UnitEnabled("factor", "host-gateway"))
	require.False(t, cfg.UnitEnabled("factor", "host-agent"))
	topology, err := cfg.Topology()
	require.NoError(t, err)
	for _, host := range topology.Hosts {
		want := "enabled"
		if host.ID == "factor" {
			want = "disabled"
		}
		require.Equal(t, want, host.Status, host.ID)
	}
	declared, err := cfg.Declared()
	require.NoError(t, err)
	for _, host := range declared.GetHosts() {
		require.Equal(t, host.GetHostId() != "factor", host.GetEnabled(), host.GetHostId())
		if host.GetHostId() == "control" {
			require.Equal(t, []string{"collector"}, host.GetDisabledComponentIds())
		}
	}
}
