// Package tlstrust 管理操作员本机对 MooX CA（管理台 HTTPS 证书的签发者）的信任。
package tlstrust

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

//go:embed install-moox-ca.sh
var embeddedInstallCAScript []byte

type FileCAStore struct{}

// CAPath 是本机缓存的 MooX CA 根证书：~/.moox/certs/moox-ca-{控制机地址}.crt。
func CAPath(publicHost string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r) {
			return r
		}
		return '_'
	}, publicHost)
	return filepath.Join(home, ".moox", "certs", "moox-ca-"+safe+".crt")
}

func parseSingleCACertificate(raw []byte) (*x509.Certificate, string, error) {
	text := string(raw)
	if strings.Contains(text, "PRIVATE KEY") {
		return nil, "", fmt.Errorf("private keys are forbidden")
	}
	beginCount := strings.Count(text, "\n-----BEGIN ")
	if strings.HasPrefix(text, "-----BEGIN ") {
		beginCount++
	}
	if beginCount != 1 {
		return nil, "", fmt.Errorf("CA file must contain exactly one certificate")
	}
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" || len(strings.TrimSpace(string(rest))) != 0 {
		return nil, "", fmt.Errorf("invalid ca")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !certificate.IsCA {
		return nil, "", fmt.Errorf("certificate is not a CA")
	}
	return certificate, fmt.Sprintf("%X", sha256.Sum256(block.Bytes)), nil
}

func (FileCAStore) Save(publicHost string, raw []byte) error {
	if _, _, err := parseSingleCACertificate(raw); err != nil {
		return fmt.Errorf("invalid ca")
	}
	path := CAPath(publicHost)
	if path == "" {
		return fmt.Errorf("invalid ca path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary := path + ".next"
	if err := os.WriteFile(temporary, raw, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(temporary, 0o600); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

// Fingerprint 返回 PEM 证书文件的 SHA-256 指纹（冒号分隔的大写十六进制）；文件不存在或不是单张证书时返回空串。
func Fingerprint(caPath string) string {
	raw, err := os.ReadFile(caPath)
	if err != nil {
		return ""
	}
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" || len(strings.TrimSpace(string(rest))) != 0 {
		return ""
	}
	sum := sha256.Sum256(block.Bytes)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

// ErrBrowserCATrust 标记操作员本机信任控制台 CA 失败。
var ErrBrowserCATrust = errors.New("browser_ca_trust_failed")

// EnsureLocalCATrust 检查本机是否信任 MooX CA 根证书，没信任时装进系统信任库。Windows 原生进程直接经
// powershell.exe 操作系统证书库；Unix 各平台信任库的细节由 install-moox-ca.sh 负责：若 repositoryRoot 下存在
// scripts/deploy/install-moox-ca.sh 则优先通过 bash 调用它，否则自动回退使用内嵌脚本（经 bash 执行以免疫 /tmp noexec 与缺失 +x）。
func EnsureLocalCATrust(ctx context.Context, repositoryRoot, caPath string) error {
	repositoryRoot = strings.TrimSpace(repositoryRoot)
	caPath = strings.TrimSpace(caPath)
	if caPath == "" {
		return fmt.Errorf("%w: installer or CA path is empty", ErrBrowserCATrust)
	}
	if runtime.GOOS == "windows" {
		return ensureWindowsCATrust(ctx, caPath)
	}
	script, scriptLabel, cleanup, err := installerScript(repositoryRoot)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := runLocalCACommand(ctx, script, caPath, true); err == nil {
		return nil
	} else {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return fmt.Errorf("%w: check %s --ca-file %s: %w", ErrBrowserCATrust, scriptLabel, caPath, err)
		}
	}
	if err := runLocalCACommand(ctx, script, caPath, false); err != nil {
		return fmt.Errorf("%w: install %s --ca-file %s: %w", ErrBrowserCATrust, scriptLabel, caPath, err)
	}
	if err := runLocalCACommand(ctx, script, caPath, true); err != nil {
		return fmt.Errorf("%w: trust store rejected %s after installation: %w", ErrBrowserCATrust, caPath, err)
	}
	return nil
}

// installerScript 返回要执行的 install-moox-ca.sh：仓库里有就用仓库里的，否则把内嵌脚本写到临时目录。cleanup 删掉临时目录。
func installerScript(repositoryRoot string) (script, label string, cleanup func(), err error) {
	if root := strings.TrimSpace(repositoryRoot); root != "" {
		candidate := filepath.Join(root, "scripts", "deploy", "install-moox-ca.sh")
		if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
			return candidate, candidate, func() {}, nil
		}
	}
	tmpDir, err := os.MkdirTemp("", "moox-ca-installer-*")
	if err != nil {
		return "", "", nil, fmt.Errorf("%w: prepare embedded installer: %w", ErrBrowserCATrust, err)
	}
	script = filepath.Join(tmpDir, "install-moox-ca.sh")
	if err := os.WriteFile(script, embeddedInstallCAScript, 0o600); err != nil {
		os.RemoveAll(tmpDir)
		return "", "", nil, fmt.Errorf("%w: write embedded installer: %w", ErrBrowserCATrust, err)
	}
	return script, "embedded install-moox-ca.sh", func() { os.RemoveAll(tmpDir) }, nil
}

// ErrNeedsTerminal 表示这个平台装根证书只能在用户的终端里输管理员密码（Linux、WSL 走 sudo），没有系统确认框可用。
var ErrNeedsTerminal = errors.New("needs terminal")

// EnsureLocalCATrustWithDialog 在没有终端时（例如 Agent 代为运行）装 MooX CA，靠操作系统自己的确认框让用户批准：
//   - Windows：装进当前用户的“受信任的根证书颁发机构”，不要管理员权限，系统会弹“安全警告”，用户点“是”；
//   - macOS：经 osascript 以管理员权限执行与终端路径相同的 security add-trusted-cert（系统钥匙串），系统弹密码框；
//   - 其他平台返回 ErrNeedsTerminal，由调用方提示用户在自己的终端运行。
//
// 密码由用户在系统对话框里输入，不经过本进程。调用方要设超时：没人点确认框时命令会一直等。
func EnsureLocalCATrustWithDialog(ctx context.Context, repositoryRoot, caPath string) error {
	caPath = strings.TrimSpace(caPath)
	if caPath == "" {
		return fmt.Errorf("%w: CA path is empty", ErrBrowserCATrust)
	}
	switch runtime.GOOS {
	case "windows":
		return ensureWindowsCATrust(ctx, caPath)
	case "darwin":
		script, _, cleanup, err := installerScript(repositoryRoot)
		if err != nil {
			return err
		}
		defer cleanup()
		if runLocalCACommand(ctx, script, caPath, true) == nil {
			return nil
		}
		if err := runDarwinAdminDialog(ctx, caPath); err != nil {
			return fmt.Errorf("%w: %w", ErrBrowserCATrust, err)
		}
		if err := runLocalCACommand(ctx, script, caPath, true); err != nil {
			return fmt.Errorf("%w: trust store rejected %s after installation: %w", ErrBrowserCATrust, caPath, err)
		}
		return nil
	default:
		return ErrNeedsTerminal
	}
}

// darwinTrustAppleScript 以管理员权限把 MOOX_CA_FILE 加进系统钥匙串并设为信任根；路径经环境变量传入、quoted form 转义，不拼进脚本。
// 用系统钥匙串而不是登录钥匙串：install-moox-ca.sh 的检查只认系统钥匙串，只进登录钥匙串时 Chrome 仍可能报证书无效。
const darwinTrustAppleScript = `do shell script "/usr/bin/security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain " & quoted form of (system attribute "MOOX_CA_FILE") with prompt "MooX 要把管理台的根证书加入这台 Mac 的系统信任，浏览器打开管理台才不会有安全提示。" with administrator privileges`

// runDarwinAdminDialog 在测试里替换：真实执行会弹出 macOS 的管理员密码框并改系统信任库。
var runDarwinAdminDialog = func(ctx context.Context, caPath string) error {
	command := exec.CommandContext(ctx, "osascript", "-e", darwinTrustAppleScript)
	command.Env = append(os.Environ(), "MOOX_CA_FILE="+caPath)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("osascript: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func runLocalCACommand(ctx context.Context, script, caPath string, checkOnly bool) error {
	args := []string{script, "--ca-file", caPath}
	if checkOnly {
		args = append(args, "--check")
	}
	// 显式通过 bash 解释执行，避免 /tmp 挂载 noexec 或共享目录丢失 +x 权限导致 fork/exec EACCES。
	command := exec.CommandContext(ctx, "bash", args...)
	// Keep the command attached to the invoking terminal so sudo/security can
	// explain what is happening and request the user's administrator approval.
	command.Stdin = os.Stdin
	command.Stdout = os.Stderr
	command.Stderr = os.Stderr
	return command.Run()
}

func ensureWindowsCATrust(ctx context.Context, caPath string) error {
	raw, err := os.ReadFile(caPath)
	if err != nil {
		return fmt.Errorf("%w: read CA file %s: %w", ErrBrowserCATrust, caPath, err)
	}
	_, fingerprintHex, err := parseSingleCACertificate(raw)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBrowserCATrust, caPath, err)
	}
	if isWindowsCATrusted(ctx, fingerprintHex) {
		return nil
	}
	importCmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		`Import-Certificate -FilePath $env:MOOX_CA_FILE -CertStoreLocation Cert:\CurrentUser\Root -ErrorAction Stop | Out-Null`)
	importCmd.Env = append(os.Environ(), "MOOX_CA_FILE="+caPath)
	// 不接 stdin：Windows PowerShell 5.1 的 stdin 是一直不关的管道时（Agent 代为运行），执行完也可能不退出。
	// 确认框是系统自己弹的，不读 stdin。
	importCmd.Stdout = os.Stderr
	importCmd.Stderr = os.Stderr
	if err := importCmd.Run(); err != nil {
		return fmt.Errorf("%w: Import-Certificate %s: %w", ErrBrowserCATrust, caPath, err)
	}
	if !isWindowsCATrusted(ctx, fingerprintHex) {
		return fmt.Errorf("%w: Windows certificate store rejected %s after installation", ErrBrowserCATrust, caPath)
	}
	return nil
}

func isWindowsCATrusted(ctx context.Context, fingerprintHex string) bool {
	checkCmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		`$sha=[System.Security.Cryptography.SHA256]::Create(); try { Get-ChildItem Cert:\CurrentUser\Root,Cert:\LocalMachine\Root -ErrorAction SilentlyContinue | Where-Object { $_.RawData } | ForEach-Object { [System.BitConverter]::ToString($sha.ComputeHash($_.RawData)) -replace '-','' } | Where-Object { $_ -eq $env:MOOX_CA_SHA256 } | Select-Object -First 1 } finally { $sha.Dispose() }`)
	checkCmd.Env = append(os.Environ(), "MOOX_CA_SHA256="+fingerprintHex)
	out, err := checkCmd.Output()
	return err == nil && strings.EqualFold(strings.TrimSpace(string(out)), fingerprintHex)
}
