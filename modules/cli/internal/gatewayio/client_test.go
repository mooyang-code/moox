package gatewayio

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"testing"

	setupssh "github.com/mooyang-code/moox/modules/cli/internal/setup/ssh"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/gatewayauth/authtest"
	"github.com/stretchr/testify/require"
)

func makePrivateForTest(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o600))
		return
	}
	current, err := user.Current()
	require.NoError(t, err)
	out, err := exec.Command("icacls", path, "/inheritance:r", "/grant:r", current.Username+":F").CombinedOutput()
	require.NoError(t, err, "%s", out)
	out, err = exec.Command("icacls", path, "/remove", "*S-1-1-0").CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func makeReadableByOthersForTest(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o644))
		return
	}
	out, err := exec.Command("icacls", path, "/grant", "*S-1-1-0:R").CombinedOutput()
	require.NoError(t, err, "%s", out)
}

// 操作电脑的身份就是 ~/.config/moox/moox-cli.key 这一把私钥：没有时提示怎么得到它；权限放宽、是符号链接或内容不对都拒绝，
// 不回退到别的身份。
func TestOperatorKeyIsRequiredAndMustBePrivate(t *testing.T) {
	directory := t.TempDir()
	open := func() error {
		_, err := open(context.Background(), nil, "control", directory, setupssh.Options{})
		return err
	}
	require.ErrorContains(t, open(), "setup operator --register")
	path := filepath.Join(directory, OperatorKeyFile)
	content := []byte(gatewayauth.EncodeSigningKey(authtest.Key("operator")) + "\n")
	require.NoError(t, os.WriteFile(path, content, 0o644))
	makeReadableByOthersForTest(t, path)
	require.ErrorContains(t, open(), "load operator signing key")
	makePrivateForTest(t, path)
	require.NoError(t, os.WriteFile(path, []byte("caller: moox-cli\nkey_id: old\n"), 0o600))
	makePrivateForTest(t, path)
	require.ErrorContains(t, open(), "load operator signing key")
	require.NoError(t, os.Remove(path))
	target := filepath.Join(t.TempDir(), "elsewhere.key")
	require.NoError(t, os.WriteFile(target, content, 0o600))
	makePrivateForTest(t, target)
	if err := os.Symlink(target, path); err == nil {
		require.ErrorContains(t, open(), "load operator signing key")
		require.NoError(t, os.Remove(path))
	}
	// 私钥没问题时走到取服务目录这一步（这里没有可连的控制机，所以在那里失败），说明身份已经读出来了。
	require.NoError(t, os.WriteFile(path, content, 0o600))
	makePrivateForTest(t, path)
	err := open()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "signing key")
}

func TestResolveAndOpenOperatorDirPrecedence(t *testing.T) {
	envDir := t.TempDir()
	ctxDir := t.TempDir()
	explicitDir := t.TempDir()
	t.Setenv(OperatorDirEnv, envDir)

	got, err := ResolveOperatorDir("")
	require.NoError(t, err)
	require.Equal(t, envDir, got)

	got, err = ResolveOperatorDir(explicitDir)
	require.NoError(t, err)
	require.Equal(t, explicitDir, got)

	ctx := WithOperatorDir(context.Background(), ctxDir)
	require.Equal(t, ctxDir, OperatorDirFromContext(ctx))
	// context.WithoutCancel 必须保留上下文绑定的操作员身份目录。
	require.Equal(t, ctxDir, OperatorDirFromContext(context.WithoutCancel(ctx)))

	cfg := &topology.Config{
		HostCatalog: map[string]topology.HostDefinition{"control": {Address: "127.0.0.1"}},
		Deployments: map[string][]string{"control": {"admin"}},
	}
	// ctxDir 尚无私钥时，Open(ctx, cfg) 应读取 ctxDir 而非 envDir 或 ~/.config/moox。
	content := []byte(gatewayauth.EncodeSigningKey(authtest.Key("operator")) + "\n")
	envKey := filepath.Join(envDir, OperatorKeyFile)
	require.NoError(t, os.WriteFile(envKey, content, 0o600))
	makePrivateForTest(t, envKey)
	_, err = Open(ctx, cfg)
	require.ErrorContains(t, err, "admin_not_ready")

	// 在 ctxDir 写入私钥后，Open(ctx, cfg) 通过身份加载进入目录拉取阶段。
	ctxKey := filepath.Join(ctxDir, OperatorKeyFile)
	require.NoError(t, os.WriteFile(ctxKey, content, 0o600))
	makePrivateForTest(t, ctxKey)
	_, err = Open(ctx, cfg)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "admin_not_ready")
	require.NotContains(t, err.Error(), "signing key")
}
