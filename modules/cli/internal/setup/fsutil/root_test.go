package fsutil

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenPhysicalRootAndWriteReadPrivate(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir := filepath.Join(base, "PrivateDir")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0o700))

	openPath := dir
	if runtime.GOOS == "windows" {
		// Windows 上盘符/目录大小写差异（如 c:\...\privatedir）属于同一物理目录而非符号链接，不应被误判拒绝。
		openPath = strings.ToLower(dir)
	}
	root, err := OpenPhysicalRoot(openPath, true)
	require.NoError(t, err)
	defer root.Close()

	require.NoError(t, WritePrivate(root, "pin.json", []byte("{\"v\":1}\n"), false))
	require.Error(t, WritePrivate(root, "pin.json", []byte("{\"v\":2}\n"), false), "replace=false 时禁止覆盖已有文件")
	require.NoError(t, WritePrivate(root, "pin.json", []byte("{\"v\":2}\n"), true))

	got, err := ReadPrivate(root, "pin.json", 1024)
	require.NoError(t, err)
	require.Equal(t, "{\"v\":2}\n", string(got))

	linkPath := filepath.Join(base, "link-dir")
	if err := os.Symlink(dir, linkPath); err == nil {
		_, err = OpenPhysicalRoot(linkPath, true)
		require.ErrorContains(t, err, "private material directory must be physical")
	}

	publishedDir := filepath.Join(dir, "published")
	published, err := PublishPrivate(context.Background(), publishedDir, map[string][]byte{"nested/key.txt": []byte("secret\n")})
	require.NoError(t, err)
	require.True(t, published)
	rawPub, err := os.ReadFile(filepath.Join(publishedDir, "nested", "key.txt"))
	require.NoError(t, err)
	require.Equal(t, "secret\n", string(rawPub))
	_, err = PublishPrivate(context.Background(), publishedDir, map[string][]byte{"nested/key.txt": []byte("secret2\n")})
	require.Error(t, err, "PublishPrivate 不得覆盖已存在目录")
}
