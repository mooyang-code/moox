package command

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/bundle"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
)

func writeGlobalTestConfigs(t *testing.T, dir string) (string, string) {
	t.Helper()
	t.Cleanup(configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{}))
	require.NoError(t, os.MkdirAll(dir, 0o700))
	cfgPath := filepath.Join(dir, topology.FileName)
	require.NoError(t, os.WriteFile(cfgPath, []byte(`[eventbus]
port = 4333

[hosts.control]
label = "全局控制机"
address = "203.0.113.10"
ssh = { port = 22, username = "ubuntu" }

[deployments]
control = ["admin", "eventbus", "storage-primary"]
`), 0o600))

	secretsRaw := []byte(`[admin]
username = "ops"
password = "secret-password-123"

[tencent_cloud]
secret_id = "AKIDTEST"
secret_key = "SECRETKEYTEST"
`)
	sealed, err := configcrypt.Encrypt(secretsRaw, configcrypt.Default())
	require.NoError(t, err)
	secretsPath := filepath.Join(dir, topology.SecretsFileName)
	require.NoError(t, os.WriteFile(secretsPath, sealed, 0o600))
	return cfgPath, secretsPath
}

func TestConfigPathAndSecretsWorkFromAnyWorkingDirectory(t *testing.T) {
	home := t.TempDir()
	emptyWork := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(topology.ConfigEnv, "")
	t.Setenv("MOOX_OPERATOR_DIR", "")

	globalDir := filepath.Join(home, ".config", "moox")
	cfgPath, secretsPath := writeGlobalTestConfigs(t, globalDir)

	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(emptyWork))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// 1. config path 在任意空目录下自动发现全局 ~/.config/moox/moox.toml。
	pathCmd := newConfigPathCommand()
	var stdout bytes.Buffer
	pathCmd.SetOut(&stdout)
	pathCmd.SetErr(&bytes.Buffer{})
	require.NoError(t, pathCmd.Execute())
	var pathResp map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &pathResp))
	require.Equal(t, cfgPath, pathResp["config_path"])
	require.Equal(t, secretsPath, pathResp["secrets_path"])
	require.Equal(t, "global", pathResp["source"])
	require.Equal(t, true, pathResp["exists"])
	require.Equal(t, true, pathResp["secrets_exists"])

	// 2. config get 不带 --file 自动读全局 moox.toml。
	getCmd := newConfigGetCommand()
	stdout.Reset()
	getCmd.SetOut(&stdout)
	getCmd.SetErr(&bytes.Buffer{})
	getCmd.SetArgs([]string{"hosts.control.label"})
	require.NoError(t, getCmd.Execute())
	require.Contains(t, stdout.String(), "全局控制机")

	// 3. config get --secrets 自动读全局 moox.secrets.toml 并默认打码。
	getSecretsCmd := newConfigGetCommand()
	stdout.Reset()
	getSecretsCmd.SetOut(&stdout)
	getSecretsCmd.SetErr(&bytes.Buffer{})
	getSecretsCmd.SetArgs([]string{"--secrets", "admin"})
	require.NoError(t, getSecretsCmd.Execute())
	var adminResp map[string]any
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &adminResp))
	require.Equal(t, "ops", adminResp["username"])
	require.Equal(t, "***", adminResp["password"])
	require.NotContains(t, stdout.String(), "secret-password-123")

	// 4. config set --secrets --yes 原地更新并加密写回全局 ~/.config/moox/moox.secrets.toml。
	setSecretsCmd := newConfigSetCommand()
	stdout.Reset()
	setSecretsCmd.SetOut(&stdout)
	setSecretsCmd.SetErr(&bytes.Buffer{})
	setSecretsCmd.SetArgs([]string{"--secrets", "admin.username=ops2", "--yes"})
	require.NoError(t, setSecretsCmd.Execute())
	require.Contains(t, stdout.String(), `"written":true`)

	getSecretsCmd2 := newConfigGetCommand()
	stdout.Reset()
	getSecretsCmd2.SetOut(&stdout)
	getSecretsCmd2.SetErr(&bytes.Buffer{})
	getSecretsCmd2.SetArgs([]string{"--secrets", "admin.username"})
	require.NoError(t, getSecretsCmd2.Execute())
	require.Contains(t, stdout.String(), `"ops2"`)

	// 5. console URL 解析与 loadSetupSnapshot 在任意空目录下均无缝命中全局配置。
	_, url, err := resolveConsolePage("", "home")
	require.NoError(t, err)
	require.Equal(t, "https://203.0.113.10:9527", url)

	snap, err := loadSetupSnapshot("")
	require.NoError(t, err)
	require.Equal(t, cfgPath, snap.Manifest.Path())
	require.Equal(t, "ops2", snap.Secrets.Admin.Username)
}

func TestSetupSourceAutoFetchesBundleForReleaseOutsideRepo(t *testing.T) {
	emptyWork := t.TempDir()
	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(emptyWork))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	origVersion := Version
	origEnsure := ensureCachedBundle
	t.Cleanup(func() {
		Version = origVersion
		ensureCachedBundle = origEnsure
	})

	cachedRoot := t.TempDir()
	wantManifest := bundle.Manifest{
		Version:       bundle.ManifestVersion,
		Release:       "v0.9.9",
		CatalogSHA256: bundle.CatalogSHA256(),
	}
	called := 0
	ensureCachedBundle = func(_ context.Context, opts bundle.EnsureOptions) (string, bundle.Manifest, bool, error) {
		called++
		require.Equal(t, "v0.9.9", opts.Release)
		require.Equal(t, bundle.CatalogSHA256(), opts.CatalogSHA256)
		return cachedRoot, wantManifest, true, nil
	}

	// 1. 正式版 CLI 在空目录下运行：自动拉取缓存产物包。
	Version = "v0.9.9"
	var src setupSource
	require.NoError(t, src.resolve(context.Background(), &bytes.Buffer{}))
	require.Equal(t, 1, called)
	require.Equal(t, cachedRoot, src.root)
	require.NotNil(t, src.bundle)
	require.Equal(t, "v0.9.9", src.bundle.Release)

	// 2. 显式指定 --source-dir 时绝不自动拉取。
	explicitDir := t.TempDir()
	srcExplicit := setupSource{sourceDir: explicitDir}
	require.NoError(t, srcExplicit.resolve(context.Background(), &bytes.Buffer{}))
	require.Equal(t, 1, called)
	require.Equal(t, explicitDir, srcExplicit.root)
	require.Nil(t, srcExplicit.bundle)

	// 3. 开发版（dev）在空目录下不自动拉取外网产物。
	Version = "dev"
	var srcDev setupSource
	require.NoError(t, srcDev.resolve(context.Background(), &bytes.Buffer{}))
	require.Equal(t, 1, called)
	require.Nil(t, srcDev.bundle)

	// 4. 在源码仓库目录中运行时（即使 Version 是正式版）优先使用当前源码目录，不拉取。
	Version = "v0.9.9"
	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/moox\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "config", "setup"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "config", "setup", "metadata.yaml"), []byte("spaces: []\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "modules", "admin", "config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "modules", "admin", "config", "app.yaml"), []byte("{}\n"), 0o644))
	require.NoError(t, os.Chdir(repoDir))
	var srcRepo setupSource
	require.NoError(t, srcRepo.resolve(context.Background(), &bytes.Buffer{}))
	require.Equal(t, 1, called)
	require.Nil(t, srcRepo.bundle)
}

func TestResolveCollectorRootAutoFetchesBundleForReleaseOutsideRepo(t *testing.T) {
	emptyWork := t.TempDir()
	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(emptyWork))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	origVersion := Version
	origEnsure := ensureCachedBundle
	t.Cleanup(func() {
		Version = origVersion
		ensureCachedBundle = origEnsure
	})

	cachedRoot := t.TempDir()
	collectorDir := filepath.Join(cachedRoot, "modules", "collector")
	require.NoError(t, os.MkdirAll(filepath.Join(collectorDir, "cmd", "scf", "market_data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(collectorDir, "cmd", "scf", "market_data", "main.go"), []byte("package main\n"), 0o644))

	Version = "v0.9.9"
	ensureCachedBundle = func(_ context.Context, opts bundle.EnsureOptions) (string, bundle.Manifest, bool, error) {
		return cachedRoot, bundle.Manifest{Version: bundle.ManifestVersion, Release: opts.Release}, false, nil
	}

	got, fromCache, err := resolveCollectorRootWithContext(context.Background(), "", &bytes.Buffer{})
	require.NoError(t, err)
	require.True(t, fromCache)
	require.Equal(t, collectorDir, got)
}

func TestCollectorDeleteResultMetadataClientUsesGlobalConfigWhenFileEmpty(t *testing.T) {
	origOpen := openCommandGateway
	t.Cleanup(func() { openCommandGateway = origOpen })

	var gotFile string
	openCommandGateway = func(_ context.Context, file string, _ *topology.Config) (commandGateway, error) {
		gotFile = file
		return nil, os.ErrNotExist
	}

	_, _, err := newCollectorStorageMetadataClient(context.Background(), "")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, "", gotFile)
}
