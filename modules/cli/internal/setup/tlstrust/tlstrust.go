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
	script := ""
	scriptLabel := "embedded install-moox-ca.sh"
	if repositoryRoot != "" {
		candidate := filepath.Join(repositoryRoot, "scripts", "deploy", "install-moox-ca.sh")
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			script = candidate
			scriptLabel = candidate
		}
	}
	if script == "" {
		tmpDir, err := os.MkdirTemp("", "moox-ca-installer-*")
		if err != nil {
			return fmt.Errorf("%w: prepare embedded installer: %w", ErrBrowserCATrust, err)
		}
		defer os.RemoveAll(tmpDir)
		script = filepath.Join(tmpDir, "install-moox-ca.sh")
		if err := os.WriteFile(script, embeddedInstallCAScript, 0o600); err != nil {
			return fmt.Errorf("%w: write embedded installer: %w", ErrBrowserCATrust, err)
		}
	}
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
	importCmd.Stdin = os.Stdin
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
