package command

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/tlstrust"
	"github.com/stretchr/testify/require"
)

// 写一张测试根证书到初始化时缓存的位置，返回它的 SHA-256 指纹。
func writeCachedConsoleCA(t *testing.T, address string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test MooX Root"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	require.NoError(t, tlstrust.FileCAStore{}.Save(address, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	sum := sha256.Sum256(der)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

func TestSetupInitSummaryReportsBrowserTrustForInternalCA(t *testing.T) {
	testHome := t.TempDir()
	t.Setenv("HOME", testHome)
	t.Setenv("USERPROFILE", testHome)
	snapshot := testSetupSnapshot(t)
	control := snapshot.Manifest.ControlHost()
	want := writeCachedConsoleCA(t, control.Address)

	trust := describeSetupBrowserTrust(snapshot)
	require.NotNil(t, trust)
	require.Equal(t, "pending", trust.Status, "信任要用户自己做")
	require.Contains(t, trust.Note, "setup trust-browser")
	require.Equal(t, want, trust.Fingerprint)
	require.Equal(t, tlstrust.CAPath(control.Address), trust.CAPath)
	require.True(t, strings.HasPrefix(trust.CAPath, os.Getenv("HOME")))
	for _, text := range []string{"https://" + control.Address + ":9527", "下载并安装根证书", "AGENT-INSTALL.md", "setup trust-host", "setup trust-browser", "不要不加检查地运行包内脚本"} {
		require.Contains(t, trust.OtherMachines, text)
	}
	require.NotContains(t, trust.OtherMachines, "直接运行包内")
}

func TestTLSTrustFingerprintRejectsMissingOrInvalidFiles(t *testing.T) {
	dir := t.TempDir()
	require.Empty(t, tlstrust.Fingerprint(filepath.Join(dir, "missing.crt")))
	bad := filepath.Join(dir, "bad.crt")
	require.NoError(t, os.WriteFile(bad, []byte("not pem"), 0o600))
	require.Empty(t, tlstrust.Fingerprint(bad))
}

// 没有终端时改走系统确认框：成功就算装好；平台没有确认框（Linux）或确认框没完成（没人点、超时）时给出手工命令。
// 测试一律替换掉真实的确认框，不碰本机信任库。
func TestSetupBrowserTrustWithoutTerminalUsesTheSystemDialog(t *testing.T) {
	testHome := t.TempDir()
	t.Setenv("HOME", testHome)
	t.Setenv("USERPROFILE", testHome)
	refresh, terminal, dialog := refreshSetupConsoleCA, setupHasTerminal, installBrowserCAWithDialog
	t.Cleanup(func() {
		refreshSetupConsoleCA, setupHasTerminal, installBrowserCAWithDialog = refresh, terminal, dialog
	})
	refreshSetupConsoleCA = func(context.Context, *topology.Config) error { return nil }
	setupHasTerminal = func() bool { return false }
	snapshot := testSetupSnapshot(t)
	caPath := tlstrust.CAPath(snapshot.Manifest.ControlHost().Address)

	var gotPath string
	var hasDeadline bool
	installBrowserCAWithDialog = func(ctx context.Context, _, path string) error {
		gotPath = path
		_, hasDeadline = ctx.Deadline()
		return nil
	}
	require.NoError(t, ensureSetupBrowserCATrust(context.Background(), snapshot))
	require.Equal(t, caPath, gotPath)
	require.True(t, hasDeadline, "等系统确认框要有超时，没人点时不能一直挂着")

	installBrowserCAWithDialog = func(context.Context, string, string) error { return tlstrust.ErrNeedsTerminal }
	err := ensureSetupBrowserCATrust(context.Background(), snapshot)
	require.ErrorContains(t, err, "browser_trust_manual")
	require.ErrorContains(t, err, "当前没有终端")
	require.ErrorContains(t, err, caPath)

	installBrowserCAWithDialog = func(context.Context, string, string) error { return errors.New("user canceled") }
	err = ensureSetupBrowserCATrust(context.Background(), snapshot)
	require.ErrorContains(t, err, "系统确认框没有完成")
	require.ErrorContains(t, err, "user canceled")
	require.ErrorContains(t, err, caPath)
}

// 浏览器信任每次都先经 SSH 从控制机取回内部 CA 根证书，取不回时报 browser_ca_trust_failed，不用本机残留的旧副本。
func TestEnsureSetupBrowserCATrustRefreshesNativeControlCA(t *testing.T) {
	original := refreshSetupConsoleCA
	t.Cleanup(func() { refreshSetupConsoleCA = original })
	calls := 0
	refreshSetupConsoleCA = func(context.Context, *topology.Config) error {
		calls++
		return errors.New("ssh unavailable")
	}

	err := ensureSetupBrowserCATrust(context.Background(), testSetupSnapshot(t))
	require.ErrorContains(t, err, "browser_ca_trust_failed")
	require.True(t, strings.Contains(err.Error(), "ssh unavailable"))
	require.Equal(t, 1, calls)
}

// --check 只做握手判断：自签证书的服务器判为 untrusted，关掉的端口判为 unreachable，都不改信任库。
func TestConsoleTrustCheckClassifiesTheHandshake(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	hostport := server.Listener.Addr().String()
	status, reason := classifyConsoleTrust(checkConsoleTrust(context.Background(), hostport, "127.0.0.1"))
	require.Equal(t, "untrusted", status, reason)
	require.Contains(t, reason, "浏览器会提示不安全")
	server.Close()

	status, reason = classifyConsoleTrust(checkConsoleTrust(context.Background(), hostport, "127.0.0.1"))
	require.Equal(t, "unreachable", status, reason)

	status, reason = classifyConsoleTrust(nil)
	require.Equal(t, "trusted", status)
	require.Empty(t, reason)
}

func TestSetupTrustBrowserCheckOnlyReportsTheStatus(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	control := snapshot.Manifest.ControlHost()
	var dialed, serverName string
	original := checkConsoleTrust
	checkConsoleTrust = func(_ context.Context, hostport, name string) error {
		dialed, serverName = hostport, name
		return x509.UnknownAuthorityError{}
	}
	t.Cleanup(func() { checkConsoleTrust = original })
	originalDialog := installBrowserCAWithDialog
	installBrowserCAWithDialog = func(context.Context, string, string) error {
		t.Fatal("--check 不能改信任库")
		return nil
	}
	t.Cleanup(func() { installBrowserCAWithDialog = originalDialog })

	cmd := newSetupCommand(setupDeps{load: func(string) (*setupSnapshot, error) { return snapshot, nil }})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"trust-browser", "--check", "--file", "moox.toml"})
	require.NoError(t, cmd.Execute())
	require.Equal(t, net.JoinHostPort(control.Address, "9527"), dialed)
	require.Equal(t, control.Address, serverName)
	require.Contains(t, out.String(), `"status":"untrusted"`)
	require.Contains(t, out.String(), "https://"+control.Address+":9527")
}

// 手工信任的分步说明：命令原样带上用户配置里的证书路径，Windows 写明 Win+R、粘贴命令、点“是”，最后用 --check 确认。
func TestManualBrowserTrustStepsCarryTheRealCommand(t *testing.T) {
	command := `Import-Certificate -FilePath 'C:\Users\someone\.moox\certs\moox-ca-198.51.100.10.crt' -CertStoreLocation Cert:\CurrentUser\Root`
	steps := manualBrowserTrustSteps("windows", command)
	for _, want := range []string{"第 1 步：按 Win + R，输入 powershell", "第 2 步：粘贴这条命令并回车：\n" + command + "\n", "第 3 步：弹出「安全警告」时点「是」", "不需要管理员", "setup trust-browser --check"} {
		require.Contains(t, steps, want)
	}
	for _, goos := range []string{"darwin", "linux"} {
		steps := manualBrowserTrustSteps(goos, "sudo something /path/ca.crt")
		require.Contains(t, steps, "sudo something /path/ca.crt")
		require.Contains(t, steps, "setup trust-browser --check")
	}
}
