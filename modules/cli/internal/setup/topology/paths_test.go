package topology

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func setTestHomeDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}

func TestResolveConfigPriority(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()
	setTestHomeDir(t, home)
	t.Setenv(ConfigEnv, "")

	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(work))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	globalDir := filepath.Join(home, ".config", "moox")
	globalFile := filepath.Join(globalDir, FileName)
	cwdFile := filepath.Join(work, FileName)

	// 1. 当前目录与全局目录都不存在时，落回全局默认路径（Exists=false）。
	got, err := ResolveConfig("")
	require.NoError(t, err)
	require.Equal(t, globalFile, got.Path)
	require.Equal(t, ConfigSourceDefault, got.Source)
	require.False(t, got.Exists)

	// 2. 全局目录存在时，任意目录都能自动找到 ~/.config/moox/moox.toml。
	require.NoError(t, os.MkdirAll(globalDir, 0o700))
	require.NoError(t, os.WriteFile(globalFile, []byte("# global\n"), 0o600))
	got, err = ResolveConfig("")
	require.NoError(t, err)
	require.Equal(t, globalFile, got.Path)
	require.Equal(t, ConfigSourceGlobal, got.Source)
	require.True(t, got.Exists)

	// 3. 当前目录存在 ./moox.toml 时优先于全局目录（兼容源码仓/多套独立目录工作流）。
	require.NoError(t, os.WriteFile(cwdFile, []byte("# cwd\n"), 0o600))
	got, err = ResolveConfig("")
	require.NoError(t, err)
	cwdReal, err := filepath.EvalSymlinks(cwdFile)
	require.NoError(t, err)
	gotReal, err := filepath.EvalSymlinks(got.Path)
	require.NoError(t, err)
	require.Equal(t, cwdReal, gotReal)
	require.Equal(t, ConfigSourceCWD, got.Source)
	require.True(t, got.Exists)

	// 4. $MOOX_CONFIG 优先于当前目录和全局目录，且不存在时不静默回退。
	envFile := filepath.Join(t.TempDir(), "custom.toml")
	t.Setenv(ConfigEnv, envFile)
	got, err = ResolveConfig("")
	require.NoError(t, err)
	require.Equal(t, envFile, got.Path)
	require.Equal(t, ConfigSourceEnv, got.Source)
	require.False(t, got.Exists)

	// 5. 显式参数最高优先级，且不存在时不静默回退。
	flagFile := filepath.Join(t.TempDir(), "flag.toml")
	got, err = ResolveConfig(flagFile)
	require.NoError(t, err)
	require.Equal(t, flagFile, got.Path)
	require.Equal(t, ConfigSourceFlag, got.Source)
	require.False(t, got.Exists)
}

func TestResolveInitOutputPath(t *testing.T) {
	home := t.TempDir()
	setTestHomeDir(t, home)
	t.Setenv(ConfigEnv, "")

	globalFile := filepath.Join(home, ".config", "moox", FileName)
	got, err := ResolveInitOutputPath("")
	require.NoError(t, err)
	require.Equal(t, globalFile, got)

	envFile := filepath.Join(t.TempDir(), "env-moox.toml")
	t.Setenv(ConfigEnv, envFile)
	got, err = ResolveInitOutputPath("")
	require.NoError(t, err)
	require.Equal(t, envFile, got)

	explicit := filepath.Join(t.TempDir(), "explicit-moox.toml")
	got, err = ResolveInitOutputPath(explicit)
	require.NoError(t, err)
	require.Equal(t, explicit, got)
}
