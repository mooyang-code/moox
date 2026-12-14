package identitybundle

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/mooyang-code/moox/packages/gatewayauth"
	"github.com/mooyang-code/moox/packages/security"
	"github.com/mooyang-code/moox/packages/servicecatalog/hostbundle"
	"github.com/stretchr/testify/require"
)

// moox-cli 的私钥只在操作电脑上生成：已有就原样复用（重跑安装不换密钥），没有才生成；文件 0600。
func TestEnsureSigningKeyFileCreatesOnceAndReuses(t *testing.T) {
	directory := filepath.Join(privateParent(t), "moox")
	path := filepath.Join(directory, OperatorKeyFile)
	first, created, err := EnsureSigningKeyFile(path)
	require.NoError(t, err)
	require.True(t, created)
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	require.NoError(t, security.CheckPrivateFile(path))
	second, created, err := EnsureSigningKeyFile(path)
	require.NoError(t, err)
	require.False(t, created)
	require.True(t, first.Equal(second))
	loaded, err := ReadOperatorKey(directory)
	require.NoError(t, err)
	require.Equal(t, PublicKey(first), PublicKey(loaded))
	_, err = gatewayauth.ParsePublicKey(PublicKey(first))
	require.NoError(t, err)
	// 文件坏了或权限放宽了：不悄悄换一把新的。
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o644))
	} else {
		out, icaclsErr := exec.Command("icacls", path, "/grant", "*S-1-1-0:R").CombinedOutput()
		require.NoError(t, icaclsErr, "%s", out)
	}
	_, _, err = EnsureSigningKeyFile(path)
	require.Error(t, err)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o600))
	} else {
		require.NoError(t, restrictPrivateKeyFile(path))
	}
	require.NoError(t, os.WriteFile(path, []byte("corrupt\n"), 0o600))
	if runtime.GOOS == "windows" {
		require.NoError(t, restrictPrivateKeyFile(path))
	}
	_, _, err = EnsureSigningKeyFile(path)
	require.Error(t, err)
}

// 操作电脑只存公开的信任信息（控制机与 CA 的指纹、根证书）；已经记了另一套 CA 时拒绝覆盖；清空后才能换。
func TestOperatorTrustPinsOneControlCA(t *testing.T) {
	directory := filepath.Join(privateParent(t), "moox")
	_, _, err := EnsureSigningKeyFile(filepath.Join(directory, OperatorKeyFile))
	require.NoError(t, err)
	first := newFixture(t, "control", true)
	require.NoError(t, InstallOperatorTrust(directory, first.metadata, first.files[hostbundle.CAFile]))
	require.NoError(t, InstallOperatorTrust(directory, first.metadata, first.files[hostbundle.CAFile]), "重跑不报错")
	pin, err := ReadOperatorPin(directory)
	require.NoError(t, err)
	require.Equal(t, OperatorPin{ControlHostID: "control", CA: first.options.ExpectedCA}, pin)
	ca, err := os.ReadFile(filepath.Join(directory, OperatorCAFile))
	require.NoError(t, err)
	require.Equal(t, first.files[hostbundle.CAFile], ca)
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Len(t, entries, 3, "只有私钥、指纹与根证书")

	other := newFixture(t, "control", true)
	require.Error(t, InstallOperatorTrust(directory, other.metadata, other.files[hostbundle.CAFile]), "另一套 CA")
	require.Error(t, InstallOperatorTrust(directory, first.metadata, other.files[hostbundle.CAFile]), "根证书和清单对不上")

	// 全新的控制机：清掉指纹与根证书，私钥留着（新控制机登记的就是它）。
	require.NoError(t, RemoveOperatorTrust(directory))
	_, err = ReadOperatorPin(directory)
	require.Error(t, err)
	_, err = ReadOperatorKey(directory)
	require.NoError(t, err)
	require.NoError(t, InstallOperatorTrust(directory, other.metadata, other.files[hostbundle.CAFile]))
	// 清空全部主机之后：连私钥一起删。
	require.NoError(t, RemoveOperatorIdentity(directory))
	_, err = ReadOperatorKey(directory)
	require.Error(t, err)
	require.NoError(t, RemoveOperatorIdentity(directory), "没有东西可删时不报错")
}

func TestInstallOperatorTrustFromCAAndRollback(t *testing.T) {
	parent := privateParent(t)
	targetDir := filepath.Join(parent, "real")
	require.NoError(t, os.MkdirAll(targetDir, 0o700))
	linkDir := filepath.Join(parent, "symlink-dir")
	if err := os.Symlink(targetDir, linkDir); err == nil {
		_, _, err = EnsureSigningKeyFile(filepath.Join(linkDir, OperatorKeyFile))
		require.ErrorContains(t, err, "private material directory must be physical")
		_, statErr := os.Lstat(filepath.Join(targetDir, OperatorKeyFile))
		require.ErrorIs(t, statErr, os.ErrNotExist, "拒绝符号链接目录时不得穿透落盘私钥")

		// 上级路径是符号链接且子目录尚未创建时，也不得穿透创建子目录。
		_, _, err = EnsureSigningKeyFile(filepath.Join(linkDir, "sub", OperatorKeyFile))
		require.ErrorContains(t, err, "private material directory must be physical")
		_, subErr := os.Lstat(filepath.Join(targetDir, "sub"))
		require.ErrorIs(t, subErr, os.ErrNotExist, "拒绝上级符号链接时不得穿透创建子目录")

		// RemoveOperatorIdentity / RemoveOperatorTrust 同样不得穿透符号链接删除目标真实目录的身份文件。
		_, _, err = EnsureSigningKeyFile(filepath.Join(targetDir, OperatorKeyFile))
		require.NoError(t, err)
		require.ErrorContains(t, RemoveOperatorIdentity(linkDir), "private material directory must be physical")
		require.FileExists(t, filepath.Join(targetDir, OperatorKeyFile), "不得穿透符号链接删除真实身份私钥")
	}

	directory := filepath.Join(parent, "operator-from-ca")
	first := newFixture(t, "control", true)
	// 预置一个目录占用 moox-ca.crt，制造第二步写入 CA 失败，验证新创建的 gateway-bootstrap.json 自动回滚。
	require.NoError(t, os.MkdirAll(filepath.Join(directory, OperatorCAFile), 0o700))
	require.NoError(t, os.Chmod(directory, 0o700))
	_, err := InstallOperatorTrustFromCA(directory, "control", first.files[hostbundle.CAFile])
	require.Error(t, err)
	_, pinErr := os.Lstat(filepath.Join(directory, OperatorPinFile))
	require.ErrorIs(t, pinErr, os.ErrNotExist, "写入根证书失败时必须回滚新写入的 gateway-bootstrap.json")
	require.NoError(t, os.Remove(filepath.Join(directory, OperatorCAFile)))

	sha, err := InstallOperatorTrustFromCA(directory, "control", first.files[hostbundle.CAFile])
	require.NoError(t, err)
	require.Equal(t, first.options.ExpectedCA, sha)
	pin, err := ReadOperatorPin(directory)
	require.NoError(t, err)
	require.Equal(t, OperatorPin{ControlHostID: "control", CA: sha}, pin)

	// 拒绝叶子证书与多证书拼接。
	_, err = InstallOperatorTrustFromCA(filepath.Join(parent, "leaf"), "control", first.files[hostbundle.HostCertificateFile])
	require.Error(t, err)
	twoCerts := append(append([]byte{}, first.files[hostbundle.CAFile]...), first.files[hostbundle.CAFile]...)
	_, err = InstallOperatorTrustFromCA(filepath.Join(parent, "two"), "control", twoCerts)
	require.Error(t, err)
}
