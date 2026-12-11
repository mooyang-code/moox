package tlstrust

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func generateTestCertPEM(t *testing.T, isCA bool) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "MooX Test Cert"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  isCA,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestEnsureLocalCATrustInstallsOnlyWhenCheckFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix bash installer path")
	}
	root := t.TempDir()
	script := filepath.Join(root, "scripts", "deploy", "install-moox-ca.sh")
	marker := filepath.Join(root, "installed")
	require.NoError(t, os.MkdirAll(filepath.Dir(script), 0o755))
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nset -eu\ncase \" $* \" in\n  *' --check '*) test -f \"$MARKER\";;\n  *) : >\"$MARKER\";;\nesac\n"), 0o700))
	t.Setenv("MARKER", marker)

	require.NoError(t, EnsureLocalCATrust(context.Background(), root, filepath.Join(root, "root.crt")))
	require.FileExists(t, marker)
}

func TestEnsureLocalCATrustSkipsInstallWhenAlreadyTrusted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix bash installer path")
	}
	root := t.TempDir()
	script := filepath.Join(root, "scripts", "deploy", "install-moox-ca.sh")
	marker := filepath.Join(root, "installed")
	require.NoError(t, os.MkdirAll(filepath.Dir(script), 0o755))
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nset -eu\ncase \" $* \" in\n  *' --check '*) exit 0;;\n  *) : >\"$MARKER\";;\nesac\n"), 0o700))
	t.Setenv("MARKER", marker)

	require.NoError(t, EnsureLocalCATrust(context.Background(), root, filepath.Join(root, "root.crt")))
	_, err := os.Stat(marker)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestLocalCATrustFailuresAreRecognizable(t *testing.T) {
	err := EnsureLocalCATrust(context.Background(), "", "")
	if !errors.Is(err, ErrBrowserCATrust) {
		t.Fatalf("EnsureLocalCATrust error %v does not wrap ErrBrowserCATrust", err)
	}
	if !strings.HasPrefix(err.Error(), "browser_ca_trust_failed: ") {
		t.Fatalf("error text changed: %q", err.Error())
	}
}

func TestEnsureLocalCATrustFallsBackToEmbeddedInstallerWithoutRepoTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix bash installer path")
	}
	emptyDir := t.TempDir()
	// 传入不存在的 CA 文件以验证脱离仓库目录时已通过 bash 真实执行内嵌 install-moox-ca.sh（报错标识为 embedded install-moox-ca.sh，不含已删除的临时路径或 permission denied）。
	err := EnsureLocalCATrust(context.Background(), emptyDir, filepath.Join(emptyDir, "missing-ca.crt"))
	require.ErrorIs(t, err, ErrBrowserCATrust)
	require.Contains(t, err.Error(), "embedded install-moox-ca.sh")
	require.NotContains(t, err.Error(), "installer not found")
	require.NotContains(t, err.Error(), "permission denied")
}

func TestEnsureLocalCATrustRunsNonExecutableScriptViaBash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix bash installer path")
	}
	root := t.TempDir()
	script := filepath.Join(root, "scripts", "deploy", "install-moox-ca.sh")
	marker := filepath.Join(root, "installed-noexec")
	require.NoError(t, os.MkdirAll(filepath.Dir(script), 0o755))
	// 故意写成 0o600（无 +x 可执行位），模拟 noexec 挂载或共享目录丢失 +x 场景
	require.NoError(t, os.WriteFile(script, []byte("#!/usr/bin/env bash\nset -eu\ncase \" $* \" in\n  *' --check '*) test -f \"$MARKER\";;\n  *) : >\"$MARKER\";;\nesac\n"), 0o600))
	t.Setenv("MARKER", marker)

	require.NoError(t, EnsureLocalCATrust(context.Background(), root, filepath.Join(root, "root.crt")))
	require.FileExists(t, marker)
}

func TestParseSingleCACertificate(t *testing.T) {
	caPEM := generateTestCertPEM(t, true)
	cert, fp, err := parseSingleCACertificate(caPEM)
	require.NoError(t, err)
	require.True(t, cert.IsCA)
	require.Len(t, fp, 64)

	_, _, err = parseSingleCACertificate(append(append([]byte{}, caPEM...), caPEM...))
	require.ErrorContains(t, err, "exactly one certificate")

	_, _, err = parseSingleCACertificate([]byte("-----BEGIN RSA PRIVATE KEY-----\nfoo\n-----END RSA PRIVATE KEY-----\n"))
	require.ErrorContains(t, err, "private keys are forbidden")

	leafPEM := generateTestCertPEM(t, false)
	_, _, err = parseSingleCACertificate(leafPEM)
	require.ErrorContains(t, err, "not a CA")
}

func TestEnsureWindowsCATrustPassesEnvVarsWithNoTrailingCommandArgs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mock powershell.exe harness")
	}
	tmp := t.TempDir()
	mockBin := filepath.Join(tmp, "bin")
	require.NoError(t, os.MkdirAll(mockBin, 0o755))
	logPath := filepath.Join(tmp, "ps.log")
	statePath := filepath.Join(tmp, "trusted.thumb")
	mockPS := filepath.Join(mockBin, "powershell.exe")
	mockScript := `#!/usr/bin/env bash
set -euo pipefail
if [[ "$#" -ne 4 || "$1" != "-NoProfile" || "$2" != "-NonInteractive" || "$3" != "-Command" ]]; then
  echo "unexpected powershell.exe argv ($#): $*" >&2
  exit 2
fi
cmd="$4"
if [[ "${cmd}" == *'$args'* || "${cmd}" == *'-LiteralPath'* || "${cmd}" == *'.Thumbprint'* ]]; then
  echo "forbidden PowerShell construct in -Command: ${cmd}" >&2
  exit 3
fi
if [[ "${cmd}" == *"Import-Certificate"* ]]; then
  [[ "${cmd}" == *"-FilePath"* ]] || { echo "Import-Certificate must use -FilePath: ${cmd}" >&2; exit 4; }
  [[ -f "${MOOX_CA_FILE}" ]] || { echo "missing MOOX_CA_FILE=${MOOX_CA_FILE:-}" >&2; exit 4; }
  printf 'import:%s\n' "${MOOX_CA_FILE}" >>"${MOCK_PS_LOG}"
  printf '%s' "${EXPECTED_THUMB}" >"${MOCK_PS_STATE}"
  exit 0
fi
if [[ "${cmd}" == *"Get-ChildItem"* ]]; then
  [[ "${cmd}" == *"SHA256"* && "${cmd}" == *"RawData"* ]] || { echo "Windows trust check must hash RawData with SHA256: ${cmd}" >&2; exit 5; }
  [[ -n "${MOOX_CA_SHA256:-}" ]] || { echo "missing MOOX_CA_SHA256" >&2; exit 5; }
  printf 'check:%s\n' "${MOOX_CA_SHA256}" >>"${MOCK_PS_LOG}"
  if [[ -f "${MOCK_PS_STATE}" && "$(cat "${MOCK_PS_STATE}")" == "${MOOX_CA_SHA256}" ]]; then
    printf '%s\r\n' "${MOOX_CA_SHA256}"
  fi
  exit 0
fi
echo "unknown command: ${cmd}" >&2
exit 6
`
	require.NoError(t, os.WriteFile(mockPS, []byte(mockScript), 0o755))

	caPEM := generateTestCertPEM(t, true)
	_, fpHex, err := parseSingleCACertificate(caPEM)
	require.NoError(t, err)
	caPath := filepath.Join(tmp, "root 'quote' $env;test.crt")
	require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))

	t.Setenv("PATH", mockBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MOCK_PS_LOG", logPath)
	t.Setenv("MOCK_PS_STATE", statePath)
	t.Setenv("EXPECTED_THUMB", fpHex)

	require.NoError(t, ensureWindowsCATrust(context.Background(), caPath))
	// Second run must see it already trusted and skip Import-Certificate.
	require.NoError(t, ensureWindowsCATrust(context.Background(), caPath))

	logRaw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(logRaw)), "\n")
	require.Equal(t, []string{
		"check:" + fpHex,
		"import:" + caPath,
		"check:" + fpHex,
		"check:" + fpHex,
	}, lines)
}

// 没有终端时：macOS 先检查，已信任就不弹框；没信任才弹管理员密码框，装完再检查一次。真实的 osascript 一律替换掉。
func TestEnsureLocalCATrustWithDialogOnDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS 系统确认框路径")
	}
	original := runDarwinAdminDialog
	t.Cleanup(func() { runDarwinAdminDialog = original })
	root := t.TempDir()
	script := filepath.Join(root, "scripts", "deploy", "install-moox-ca.sh")
	marker := filepath.Join(root, "installed")
	require.NoError(t, os.MkdirAll(filepath.Dir(script), 0o755))
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nset -eu\ncase \" $* \" in\n  *' --check '*) test -f \"$MARKER\";;\n  *) exit 9;;\nesac\n"), 0o700))
	t.Setenv("MARKER", marker)
	caPath := filepath.Join(root, "root.crt")

	calls := 0
	runDarwinAdminDialog = func(_ context.Context, path string) error {
		calls++
		require.Equal(t, caPath, path)
		return os.WriteFile(marker, nil, 0o600)
	}
	require.NoError(t, EnsureLocalCATrustWithDialog(context.Background(), root, caPath))
	require.Equal(t, 1, calls)

	// 已信任：不弹框。
	require.NoError(t, EnsureLocalCATrustWithDialog(context.Background(), root, caPath))
	require.Equal(t, 1, calls)

	// 用户取消：报错可识别。
	require.NoError(t, os.Remove(marker))
	runDarwinAdminDialog = func(context.Context, string) error { return errors.New("User canceled") }
	err := EnsureLocalCATrustWithDialog(context.Background(), root, caPath)
	require.ErrorIs(t, err, ErrBrowserCATrust)
	require.ErrorContains(t, err, "User canceled")
}

// Linux（含 WSL）没有系统确认框，只能在用户终端里 sudo。
func TestEnsureLocalCATrustWithDialogNeedsTerminalOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux 路径")
	}
	require.ErrorIs(t, EnsureLocalCATrustWithDialog(context.Background(), "", "/tmp/root.crt"), ErrNeedsTerminal)
}

// AppleScript 里的证书路径经环境变量传入，不拼进脚本文本。
func TestDarwinTrustAppleScriptReadsThePathFromTheEnvironment(t *testing.T) {
	require.Contains(t, darwinTrustAppleScript, `quoted form of (system attribute "MOOX_CA_FILE")`)
	require.Contains(t, darwinTrustAppleScript, "/Library/Keychains/System.keychain")
	require.Contains(t, darwinTrustAppleScript, "with administrator privileges")
}
