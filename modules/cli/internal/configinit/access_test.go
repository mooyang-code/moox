package configinit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

func TestGetConfigMasksSecretsUnlessRevealed(t *testing.T) {
	configPath, secretsPath, keys := pairFixture(t)
	const secret = "Adm1n-P@ss"

	admin, err := GetConfig(secretsPath, "admin", false, keys)
	require.NoError(t, err)
	require.Equal(t, MaskedValue, admin.(map[string]any)["password"])
	require.NotEmpty(t, admin.(map[string]any)["username"])

	pw, err := GetConfig(secretsPath, "admin.password", false, keys)
	require.NoError(t, err)
	require.Equal(t, MaskedValue, pw)

	pw, err = GetConfig(secretsPath, "admin.password", true, keys)
	require.NoError(t, err)
	require.Equal(t, secret, pw)

	whole, err := GetConfig(secretsPath, "", false, keys)
	require.NoError(t, err)
	encoded, err := json.Marshal(whole)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), secret)
	require.NotContains(t, string(encoded), "key-example")

	// 在 moox.toml 里找秘密段：提示去秘密文件里找。
	_, err = GetConfig(configPath, "admin.password", false, keys)
	require.ErrorContains(t, err, "加 --file "+secretsPath)
}

// 秘密文件默认整份打码，只有用来辨认是哪一项的键（用户名）看得见；其余密码、密钥在加 --reveal 后才明文返回。
func TestGetConfigMasksTheWholeSecretsFileExceptIdentifyingKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, topology.SecretsFileName)
	plain := `[admin]
username = "admin"
password = "Adm1n-P@ss"

[tencent_cloud]
secret_id = "AKIDexample"
secret_key = "sk-example"
`
	require.NoError(t, os.WriteFile(path, []byte(plain), 0o600))
	keys := &configcrypt.MemoryStore{}

	whole, err := GetConfig(path, "", false, keys)
	require.NoError(t, err)
	encoded, err := json.Marshal(whole)
	require.NoError(t, err)
	for _, secret := range []string{"Adm1n-P@ss", "AKIDexample", "sk-example"} {
		require.NotContains(t, string(encoded), secret)
	}
	admin, err := GetConfig(path, "admin", false, keys)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"username": "admin", "password": MaskedValue}, admin)
	cloud, err := GetConfig(path, "tencent_cloud", false, keys)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"secret_id": MaskedValue, "secret_key": MaskedValue}, cloud)

	secretKey, err := GetConfig(path, "tencent_cloud.secret_key", true, keys)
	require.NoError(t, err)
	require.Equal(t, "sk-example", secretKey, "--reveal 才明文")
}

// 升级说明依赖这一点：旧版本加密的秘密文件里还有已删除的 [logging] 段，严格解析拒绝它，
// config get --reveal 不做严格校验，仍能取出管理员与腾讯云密钥，供用户照示例重写。
func TestGetConfigRevealsSecretsFileWithRemovedSections(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, topology.SecretsFileName)
	plain := `[admin]
username = "admin"
password = "Adm1n-P@ss"

[tencent_cloud]
secret_id = "AKIDexample"
secret_key = "sk-example"

[logging.cls]
writer_secret_id = "writer-id"
writer_secret_key = "writer-key"
`
	keys := &configcrypt.MemoryStore{}
	sealed, err := configcrypt.Encrypt([]byte(plain), keys)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, sealed, 0o600))

	_, err = topology.ParseSecrets([]byte(plain))
	require.Error(t, err, "严格解析拒绝已删除的段")

	admin, err := GetConfig(path, "admin", true, keys)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"username": "admin", "password": "Adm1n-P@ss"}, admin)
	cloud, err := GetConfig(path, "tencent_cloud", true, keys)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"secret_id": "AKIDexample", "secret_key": "sk-example"}, cloud)
}

// config 各命令读秘密文件用 CLI 同一套校验：符号链接、不属于本人的文件都拒绝。
func TestConfigCommandsRefuseSymlinkedOrForeignSecretsFiles(t *testing.T) {
	configPath, secretsPath, keys := pairFixture(t)
	real := filepath.Join(t.TempDir(), "elsewhere.toml")
	raw, err := os.ReadFile(secretsPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(real, raw, 0o600))
	require.NoError(t, os.Remove(secretsPath))
	require.NoError(t, os.Symlink(real, secretsPath))
	_, err = GetConfig(secretsPath, "admin", false, keys)
	require.ErrorContains(t, err, "普通文件")
	_, err = SetConfig(secretsPath, "admin.username", "ops", false, keys, nil)
	require.ErrorContains(t, err, "普通文件")
	_, err = readConfigFile(secretsPath, true)
	require.ErrorContains(t, err, "普通文件")
	_ = configPath

	if os.Geteuid() == 0 {
		t.Skip("以 root 运行时找不到不属于本人的文件")
	}
	foreign := "/etc/hosts"
	if _, err := os.Lstat(foreign); err != nil {
		t.Skip("没有可用的系统文件")
	}
	_, err = readConfigFile(foreign, true)
	require.ErrorContains(t, err, "属于当前用户")
}

func TestGetConfigRejectsUnknownPathAndIndexesArrays(t *testing.T) {
	path, _, keys := pairFixture(t)
	_, err := GetConfig(path, "nope.x", false, keys)
	require.ErrorContains(t, err, "没有 nope.x")
	_, err = GetConfig(path, "hosts.storage.label.x", false, keys)
	require.ErrorContains(t, err, "单个值")
	first, err := GetConfig(path, "deployments.control.0", false, keys)
	require.NoError(t, err)
	require.Equal(t, "admin", first)
	_, err = GetConfig(path, "deployments.control.99", false, keys)
	require.ErrorContains(t, err, "序号")
}

// moox.toml 是普通的明文读写；秘密文件改完重新加密。两者都只动那一行，并留下备份。
func TestSetConfigEditsOneLineAndKeepsEverythingElse(t *testing.T) {
	configPath, secretsPath, keys := pairFixture(t)
	at := time.Date(2026, 10, 28, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	before, _ := os.ReadFile(configPath)

	report, err := SetConfig(configPath, "hosts.storage.label", "存储主机", false, keys, now)
	require.NoError(t, err)
	require.True(t, report.Changed && report.Valid && !report.Written)
	after, _ := os.ReadFile(configPath)
	require.Equal(t, before, after, "预览不写回")

	report, err = SetConfig(configPath, "hosts.storage.label", "存储主机", true, keys, now)
	require.NoError(t, err)
	require.True(t, report.Written)
	require.FileExists(t, report.Backup)
	after, _ = os.ReadFile(configPath)
	require.False(t, configcrypt.IsEncrypted(after), "moox.toml 写回后仍是明文")
	require.Equal(t, strings.Replace(string(before), `label = "存储机"`, `label = "存储主机"`, 1), string(after), "只有那一行变化")

	got, err := GetConfig(configPath, "hosts.storage.label", false, keys)
	require.NoError(t, err)
	require.Equal(t, "存储主机", got)

	sealedBefore, _ := os.ReadFile(secretsPath)
	report, err = SetConfig(secretsPath, "admin.username", "ops", true, keys, now)
	require.NoError(t, err)
	require.True(t, report.Written)
	sealedAfter, _ := os.ReadFile(secretsPath)
	require.True(t, configcrypt.IsEncrypted(sealedAfter), "秘密文件写回后重新加密")
	plainBefore, _ := configcrypt.Decrypt(sealedBefore, keys)
	plainAfter, err := configcrypt.Decrypt(sealedAfter, keys)
	require.NoError(t, err)
	require.Equal(t, strings.Replace(string(plainBefore), `username = "admin"`, `username = "ops"`, 1), string(plainAfter))
}

func TestSetConfigTypesAndRefusals(t *testing.T) {
	configPath, secretsPath, keys := pairFixture(t)
	_, err := SetConfig(configPath, "collector_retention.max_rows_per_pass", "3", false, keys, nil)
	require.NoError(t, err)
	_, err = SetConfig(configPath, "collector_retention.nope", "1", false, keys, nil)
	require.ErrorContains(t, err, "只改已有的键")
	_, err = SetConfig(configPath, "nope.x", "1", false, keys, nil)
	require.ErrorContains(t, err, "只改已有的表")
	_, err = SetConfig(configPath, "deployments.control", "x", false, keys, nil)
	require.ErrorContains(t, err, "不能改")
	_, err = SetConfig(configPath, "hosts.storage.ssh", "x", false, keys, nil)
	require.ErrorContains(t, err, "不能改")
	_, err = SetConfig(configPath, "admin.username", "ops", false, keys, nil)
	require.ErrorContains(t, err, "加 --file "+secretsPath, "在 moox.toml 里改秘密段时提示去秘密文件")
	_, err = SetConfig(secretsPath, "admin.password", "", false, keys, nil)
	require.ErrorContains(t, err, "校验没有通过", "改完按秘密文件的格式校验")

	require.Equal(t, `  # 说明`, trailingComment(`"a"  # 说明`))
	require.Equal(t, "", trailingComment(`"a#b"`))
	// 值里的 \" 不是结束引号：按它算会把 #ef" 当成注释，旧值的片段就跟着新值写回去了。
	require.Equal(t, "", trailingComment(`"ab\"cd#ef"`))
	require.Equal(t, `  # 说明`, trailingComment(`"ab\"cd#ef"  # 说明`))
	require.Equal(t, "", trailingComment(`"没有结束引号#ef`))
}

// 新值按原来那个值的类型写入：原来是数字、布尔就还是数字、布尔，原来是字符串就加引号（包括看着像数字的值）。
func TestSetConfigWritesTheTypeOfTheOldValue(t *testing.T) {
	for _, c := range []struct{ old, value, want string }{
		{"false", "true", "true"},
		{"12", "30", "30"},
		{"1.5", "2", "2.0"},
		{"1.5", "0.25", "0.25"},
		{`"60d"`, "240d", `"240d"`},
		{`"60d"`, "12", `"12"`},
		{`""`, " 两头有空格 ", `" 两头有空格 "`},
		{`"a"  # 说明`, "b", `"b"`},
	} {
		got, err := tomlScalarLike(c.old, c.value, "")
		require.NoError(t, err, c.old)
		require.Equal(t, c.want, got)
	}
	for _, c := range []struct{ old, value, reason string }{
		{"12", "abc", "原来是整数"},
		{"12", "1.5", "原来是整数"},
		{"false", "yes", "原来是布尔值"},
		{"1.5", "abc", "原来是小数"},
		{"1.5", "inf", "原来是小数"},
		{"2026-01-02", "x", "不是单个的字符串、数字或布尔值"},
		{`""`, "控\a制符", "写不成合法的 TOML"},
	} {
		_, err := tomlScalarLike(c.old, c.value, "")
		require.ErrorContains(t, err, c.reason, c.old)
	}

	// 真正改一遍：秘密文件里的密码是字符串，纯数字的新密码也要写成字符串。
	_, secretsPath, keys := pairFixture(t)
	report, err := SetConfig(secretsPath, "admin.password", "123456", true, keys, func() time.Time {
		return time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	})
	require.NoError(t, err)
	require.True(t, report.Written)
	sealed, _ := os.ReadFile(secretsPath)
	plain, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	require.Contains(t, string(plain), `password = "123456"`)
}

// 一段里被取消的若干字段要一次删完：只删一半时剩下的那个仍然让严格解析失败，分几次删谁也写不回去。
// 这里用两个未知键模拟被取消的字段（字段从结构里去掉之后，配置里残留的那两行就是未知键）。
func TestUnsetConfigRemovesSeveralKeysAndValidatesOnce(t *testing.T) {
	configPath, _, keys := pairFixture(t)
	original, err := os.ReadFile(configPath)
	require.NoError(t, err)
	stale := strings.Replace(string(original), "\n[scf_plan.cloud_account]\n",
		"\n[scf_plan.cloud_account]\nstale_account_name = \"Tencent SCF\"\nstale_app_id = 1250000001\n", 1)
	require.NotEqual(t, string(original), stale, "示例配置里应当有 [scf_plan.cloud_account] 段")
	require.NoError(t, os.WriteFile(configPath, []byte(stale), 0o600))
	_, err = topology.Parse([]byte(stale))
	require.Error(t, err, "严格解析拒绝已取消的字段")

	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	both := []string{"scf_plan.cloud_account.stale_account_name", "scf_plan.cloud_account.stale_app_id"}

	// 只删一个：剩下的那个仍然让校验失败，文件不动，也不留备份。
	_, err = UnsetConfig(configPath, both[:1], true, keys, now)
	require.ErrorContains(t, err, "校验没有通过")
	after, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, stale, string(after), "校验没过不写回")
	require.NoFileExists(t, configPath+".bak-20261206090000")

	// 一次删两个：校验通过，但预览不写回。
	report, err := UnsetConfig(configPath, both, false, keys, now)
	require.NoError(t, err)
	require.True(t, report.Valid)
	require.False(t, report.Written)
	require.Equal(t, both, report.Keys)
	require.NotEmpty(t, report.NextAction)
	after, err = os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, stale, string(after), "预览不写回")

	// 加 --yes：写回并留下备份，文件只少了那两行。
	report, err = UnsetConfig(configPath, both, true, keys, now)
	require.NoError(t, err)
	require.True(t, report.Valid && report.Written)
	require.FileExists(t, report.Backup)
	after, err = os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, string(original), string(after), "只删掉那两行")
}

// 删不存在的键、数组、数组表都明确报错；秘密文件删完重新加密。
func TestUnsetConfigRefusalsAndSecretsFile(t *testing.T) {
	configPath, secretsPath, keys := pairFixture(t)
	before, err := os.ReadFile(configPath)
	require.NoError(t, err)

	_, err = UnsetConfig(configPath, nil, false, keys, nil)
	require.ErrorContains(t, err, "至少要给一个路径")
	_, err = UnsetConfig(configPath, []string{"collector_retention.nope"}, false, keys, nil)
	require.ErrorContains(t, err, "只删已有的键", "不存在的键不能静默成功")
	_, err = UnsetConfig(configPath, []string{"nope.x"}, false, keys, nil)
	require.ErrorContains(t, err, "只删已有的键")
	_, err = UnsetConfig(configPath, []string{"scf_plan.spaces.space_id"}, false, keys, nil)
	require.ErrorContains(t, err, "数组表")
	require.ErrorContains(t, err, "moox.toml 是明文", "明文文件的结构性改动直接编辑文件")
	require.Contains(t, structuralAdvice(secretsPath), "config encrypt", "秘密文件没法手工编辑，要给出真走得通的那条路")
	_, err = UnsetConfig(configPath, []string{"scf_plan.spaces.markets.spot"}, false, keys, nil)
	require.ErrorContains(t, err, "现值是数组或多行值")
	_, err = UnsetConfig(configPath, []string{"hosts.storage.label=存储机"}, false, keys, nil)
	require.ErrorContains(t, err, "只写路径")
	_, err = UnsetConfig(configPath, []string{"hosts.storage.label", "hosts.storage.label"}, false, keys, nil)
	require.ErrorContains(t, err, "写了两次")
	_, err = UnsetConfig(configPath, []string{"admin.username"}, false, keys, nil)
	require.ErrorContains(t, err, "加 --file "+secretsPath, "在 moox.toml 里删秘密段时提示去秘密文件")
	_, err = UnsetConfig(configPath, []string{"hosts.storage.address"}, true, keys, nil)
	require.ErrorContains(t, err, "校验没有通过", "删掉必填项时校验拦住")
	after, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Equal(t, before, after, "报错时文件不动")

	// 秘密文件：删完重新加密，明文回到原样。
	sealed, err := os.ReadFile(secretsPath)
	require.NoError(t, err)
	plainBefore, err := configcrypt.Decrypt(sealed, keys)
	require.NoError(t, err)
	stale := strings.Replace(string(plainBefore), "\n[admin]\n", "\n[admin]\nstale_note = \"x\"\n", 1)
	require.NotEqual(t, string(plainBefore), stale)
	resealed, err := configcrypt.Encrypt([]byte(stale), keys)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(secretsPath, resealed, 0o600))

	report, err := UnsetConfig(secretsPath, []string{"admin.stale_note"}, true, keys, nil)
	require.NoError(t, err)
	require.True(t, report.Written)
	sealedAfter, err := os.ReadFile(secretsPath)
	require.NoError(t, err)
	require.True(t, configcrypt.IsEncrypted(sealedAfter), "秘密文件写回后重新加密")
	plainAfter, err := configcrypt.Decrypt(sealedAfter, keys)
	require.NoError(t, err)
	require.Equal(t, string(plainBefore), string(plainAfter))
}
