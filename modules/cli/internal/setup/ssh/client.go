package ssh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var (
	ErrHostKeyUnknown      = errors.New("host_key_unknown")
	ErrFingerprintMismatch = errors.New("host_key_fingerprint_mismatch")
	ErrAuthFailed          = errors.New("ssh_auth_failed")
	ErrUnreachable         = errors.New("ssh_unreachable")
	// ErrHostKeyStoreInvalid 表示本机保存主机指纹的文件损坏、不是普通文件或权限不是 0600。
	ErrHostKeyStoreInvalid = errors.New("host_key_store_invalid")
)

type Target struct {
	Name     string
	Address  string
	Port     int
	Username string
}

func (t Target) DialAddress() string {
	return net.JoinHostPort(t.Address, strconv.Itoa(t.Port))
}

type Options struct {
	KnownHostsPath string
	Timeout        time.Duration
	IdentityFiles  []string
	AgentSocket    string
	DisableAgent   bool
	// OutputLimit bounds each command output stream. Zero selects 8 MiB.
	OutputLimit int
}

type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type Client interface {
	Check(ctx context.Context) error
	ForwardLocal(ctx context.Context, remote string) (net.Listener, error)
	Upload(ctx context.Context, src io.Reader, size int64, dst string, mode fs.FileMode) error
	Download(ctx context.Context, src string, dst io.Writer) (int64, error)
	Run(ctx context.Context, argv []string, stdin io.Reader) (Result, error)
	Close() error
}

type transport struct {
	client      *xssh.Client
	mu          sync.Mutex
	closed      bool
	outputLimit int
}

func Dial(ctx context.Context, target Target, password string, opts Options) (Client, error) {
	if opts.OutputLimit < 0 || opts.OutputLimit > 8<<20 {
		return nil, errors.New("ssh_output_limit_invalid")
	}
	if err := validateTarget(target); err != nil {
		return nil, err
	}
	// 第一次使用时指纹文件还不存在：建一个空文件，未知主机照样要用户确认。
	knownHostsPath, err := secureKnownHostsPath(opts.KnownHostsPath, true)
	if err != nil {
		return nil, err
	}
	callback, err := knownhosts.New(knownHostsPath)
	if err != nil {
		return nil, ErrHostKeyStoreInvalid
	}
	wrappedCallback := func(hostname string, remote net.Addr, key xssh.PublicKey) error {
		if err := callback(hostname, remote, key); err != nil {
			return fmt.Errorf("%w: %s", ErrHostKeyUnknown, xssh.FingerprintSHA256(key))
		}
		return nil
	}
	methods, closeAgent := authentication(ctx, password, opts)
	defer closeAgent()
	if len(methods) == 0 {
		return nil, ErrAuthFailed
	}
	config := &xssh.ClientConfig{
		User:            target.Username,
		Auth:            methods,
		HostKeyCallback: wrappedCallback,
		Timeout:         timeout(opts),
	}
	connection, err := dialContext(ctx, target.DialAddress(), config, timeout(opts))
	if err != nil {
		switch {
		case errors.Is(err, ErrHostKeyUnknown):
			return nil, err
		case isAuthenticationError(err):
			return nil, ErrAuthFailed
		default:
			return nil, ErrUnreachable
		}
	}
	return &transport{client: connection, outputLimit: opts.OutputLimit}, nil
}

var errHostKeyCaptured = errors.New("host key captured")

func TrustHost(ctx context.Context, target Target, expectedFingerprint string, opts Options) error {
	if err := validateTarget(target); err != nil {
		return err
	}
	knownHostsPath, err := secureKnownHostsPath(opts.KnownHostsPath, true)
	if err != nil {
		return err
	}
	var captured xssh.PublicKey
	config := &xssh.ClientConfig{
		User: target.Username,
		HostKeyCallback: func(_ string, _ net.Addr, key xssh.PublicKey) error {
			captured = key
			if xssh.FingerprintSHA256(key) != strings.TrimSpace(expectedFingerprint) {
				return ErrFingerprintMismatch
			}
			return errHostKeyCaptured
		},
		Timeout: timeout(opts),
	}
	_, err = dialContext(ctx, target.DialAddress(), config, timeout(opts))
	if errors.Is(err, ErrFingerprintMismatch) {
		return ErrFingerprintMismatch
	}
	if !errors.Is(err, errHostKeyCaptured) || captured == nil {
		return ErrUnreachable
	}
	line := knownhosts.Line([]string{knownhosts.Normalize(target.DialAddress())}, captured) + "\n"
	f, err := os.OpenFile(knownHostsPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return ErrHostKeyStoreInvalid
	}
	defer f.Close()
	if _, err := io.WriteString(f, line); err != nil {
		return ErrHostKeyStoreInvalid
	}
	return f.Sync()
}

func validateTarget(target Target) error {
	if strings.TrimSpace(target.Address) == "" || strings.TrimSpace(target.Username) == "" || target.Port < 1 || target.Port > 65535 {
		return fmt.Errorf("ssh_target_invalid")
	}
	return nil
}

func timeout(opts Options) time.Duration {
	if opts.Timeout <= 0 {
		return 15 * time.Second
	}
	return opts.Timeout
}

// HostKeyFingerprint 从 Dial 返回的 ErrHostKeyUnknown 里取出服务器给出的 SHA256 指纹。
// 错误文本形如“ssh: handshake failed: host_key_unknown: SHA256:xxx”，前缀不属于指纹；取不到时返回空。
func HostKeyFingerprint(err error) string {
	if !errors.Is(err, ErrHostKeyUnknown) {
		return ""
	}
	text := err.Error()
	i := strings.LastIndex(text, "SHA256:")
	if i < 0 {
		return ""
	}
	fields := strings.Fields(text[i:])
	return fields[0]
}

// resolveKnownHostsPath 返回主机指纹文件的路径；没有指定时用 ~/.config/moox/known_hosts。
func resolveKnownHostsPath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", ErrHostKeyStoreInvalid
		}
		path = filepath.Join(home, ".config", "moox", "known_hosts")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", ErrHostKeyStoreInvalid
	}
	return path, nil
}

// ForgetHost 删除本机已记录的这台主机的全部指纹，让下一次连接重新走“核对并确认指纹”。
// 机器重装、换机后指纹变了，或指纹文件损坏、权限不对时使用；其他主机的记录保留（文件其他行也损坏时整个移开）。
// 指纹文件是符号链接或目录时先改名留底，之后确认指纹会重新创建。
func ForgetHost(target Target, opts Options) error {
	if err := validateTarget(target); err != nil {
		return err
	}
	path, err := resolveKnownHostsPath(opts.KnownHostsPath)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ErrHostKeyStoreInvalid
	}
	if !info.Mode().IsRegular() {
		if err := os.Rename(path, path+".bak-"+time.Now().Format("20060102-150405")); err != nil {
			return ErrHostKeyStoreInvalid
		}
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ErrHostKeyStoreInvalid
	}
	host := knownhosts.Normalize(target.DialAddress())
	var kept []string
	for _, line := range strings.SplitAfter(string(raw), "\n") {
		if line != "" && !recordsHost(line, host) {
			kept = append(kept, line)
		}
	}
	// 写新文件再改名：新文件权限是 0600，原来权限不对的文件也一并修好。
	tmp, err := os.CreateTemp(filepath.Dir(path), ".known_hosts-*")
	if err != nil {
		return ErrHostKeyStoreInvalid
	}
	defer os.Remove(tmp.Name())
	if _, err := io.WriteString(tmp, strings.Join(kept, "")); err != nil {
		_ = tmp.Close()
		return ErrHostKeyStoreInvalid
	}
	if err := tmp.Close(); err != nil {
		return ErrHostKeyStoreInvalid
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return ErrHostKeyStoreInvalid
	}
	// 其他行损坏时删掉这一台也修不好，整个文件移开，避免页面反复提示重置。
	if _, err := knownhosts.New(path); err != nil {
		if err := os.Rename(path, path+".bak-"+time.Now().Format("20060102-150405")); err != nil {
			return ErrHostKeyStoreInvalid
		}
	}
	return nil
}

// recordsHost 判断 known_hosts 的一行是不是记录了这台主机（主机字段可以是逗号分隔的多个）。
func recordsHost(line, host string) bool {
	fields := strings.Fields(line)
	if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
		return false
	}
	for _, name := range strings.Split(fields[0], ",") {
		if name == host {
			return true
		}
	}
	return false
}

func secureKnownHostsPath(path string, create bool) (string, error) {
	path, err := resolveKnownHostsPath(path)
	if err != nil {
		return "", ErrHostKeyStoreInvalid
	}
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", ErrHostKeyStoreInvalid
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return "", ErrHostKeyStoreInvalid
		}
		_ = f.Close()
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		return "", fmt.Errorf("%w: known_hosts must be a regular 0600 file", ErrHostKeyStoreInvalid)
	}
	return path, nil
}

func dialContext(ctx context.Context, address string, config *xssh.ClientConfig, timeout time.Duration) (*xssh.Client, error) {
	raw, err := (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(30 * time.Second)
	}
	deadline := time.Now().Add(timeout)
	_ = raw.SetDeadline(deadline)
	connection, channels, requests, err := xssh.NewClientConn(raw, address, config)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	return xssh.NewClient(connection, channels, requests), nil
}

func isAuthenticationError(err error) bool {
	return strings.Contains(err.Error(), "unable to authenticate") || strings.Contains(err.Error(), "no supported methods remain")
}

func (t *transport) Check(ctx context.Context) error {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return ErrUnreachable
	}
	done := make(chan error, 1)
	go func() {
		// A no-reply keepalive checks transport writability without entering
		// x/crypto's global-response drain, which can spin on a closed channel.
		// The subsequent RPC independently bounds response and dial time.
		_, _, err := t.client.SendRequest("keepalive@moox", false, nil)
		done <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		if err != nil {
			return ErrUnreachable
		}
		return nil
	}
}

func (t *transport) ForwardLocal(ctx context.Context, remote string) (net.Listener, error) {
	if _, _, err := net.SplitHostPort(remote); err != nil {
		return nil, fmt.Errorf("ssh_forward_target_invalid")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("ssh_forward_failed")
	}
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	go func() {
		for {
			local, err := listener.Accept()
			if err != nil {
				return
			}
			go t.forwardConnection(local, remote)
		}
	}()
	return listener, nil
}

func (t *transport) forwardConnection(local net.Conn, remote string) {
	upstream, err := t.client.Dial("tcp", remote)
	if err != nil {
		_ = local.Close()
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(local, upstream); done <- struct{}{} }()
	go func() { _, _ = io.Copy(upstream, local); done <- struct{}{} }()
	<-done
	_ = local.Close()
	_ = upstream.Close()
}

func (t *transport) Download(ctx context.Context, src string, dst io.Writer) (int64, error) {
	client, err := sftp.NewClient(t.client)
	if err != nil {
		return 0, fmt.Errorf("ssh_download_failed: %w", err)
	}
	defer closeSFTPClient(client)
	file, err := client.Open(src)
	if err != nil {
		return 0, fmt.Errorf("ssh_download_failed: %w", err)
	}
	defer file.Close()
	return io.Copy(dst, &contextReader{ctx: ctx, reader: file})
}

func (t *transport) Upload(ctx context.Context, src io.Reader, size int64, dst string, mode fs.FileMode) error {
	if size < 0 || !mode.IsRegular() {
		return fmt.Errorf("ssh_upload_invalid")
	}
	client, err := sftp.NewClient(t.client)
	if err != nil {
		return fmt.Errorf("ssh_upload_failed: %w", err)
	}
	defer closeSFTPClient(client)
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Errorf("ssh_upload_failed")
	}
	temporary := dst + ".next-" + hex.EncodeToString(suffix)
	file, err := client.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return fmt.Errorf("ssh_upload_failed: %w", err)
	}
	fileOpen := true
	removeTemporary := true
	defer func() {
		if fileOpen {
			_ = file.Close()
		}
		if removeTemporary {
			_ = client.Remove(temporary)
		}
	}()
	// 默认单路写入每 32KB 等一次确认，高延迟线路只有 0.3 MB/s。并发写入后中途失败可能留下空洞，但临时文件会被删除，上传后还要校验哈希。
	written, err := file.ReadFromWithConcurrency(&contextReader{ctx: ctx, reader: io.LimitReader(src, size+1)}, 0)
	if err != nil {
		return fmt.Errorf("ssh_upload_failed: %w", err)
	}
	if written != size {
		return fmt.Errorf("ssh_upload_failed")
	}
	if err := file.Chmod(mode.Perm()); err != nil {
		return fmt.Errorf("ssh_upload_failed")
	}
	if err := file.Sync(); err != nil && !strings.Contains(err.Error(), "fsync not supported") {
		return fmt.Errorf("ssh_upload_failed")
	}
	fileOpen = false
	if err := file.Close(); err != nil {
		return fmt.Errorf("ssh_upload_failed: %w", err)
	}
	// OpenSSH SFTP rename refuses to replace an existing file. `mv -f` replaces
	// in place so a failed install cannot delete the previous secret first.
	result, err := t.Run(ctx, []string{"mv", "-f", temporary, dst}, nil)
	if err != nil {
		if result.ExitCode != 0 {
			return fmt.Errorf("ssh_upload_failed")
		}
		return fmt.Errorf("ssh_upload_failed: %w", err)
	}
	removeTemporary = false
	return nil
}

func closeSFTPClient(client *sftp.Client) {
	done := make(chan struct{})
	go func() {
		_ = client.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		// Some OpenSSH servers acknowledge the final rename but never finish
		// the SFTP subsystem close handshake. The parent SSH connection owns
		// the channel and will release it when the setup command completes.
	}
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
		return r.reader.Read(p)
	}
}

type commandOutput struct {
	buffer   bytes.Buffer
	limit    int
	overflow bool
}

func (b *commandOutput) Write(raw []byte) (int, error) {
	n := len(raw)
	if remaining := b.limit - b.buffer.Len(); n > remaining {
		b.overflow = true
		raw = raw[:remaining]
	}
	_, _ = b.buffer.Write(raw)
	// Drain the SSH stream even after overflow so a full channel cannot block
	// remote exit. The command's context still bounds its lifetime.
	return n, nil
}

func (t *transport) Run(ctx context.Context, argv []string, stdin io.Reader) (Result, error) {
	if len(argv) == 0 {
		return Result{}, fmt.Errorf("ssh_command_invalid")
	}
	command := make([]string, len(argv))
	for i, arg := range argv {
		command[i] = shellQuote(arg)
	}
	return t.RunCommand(ctx, strings.Join(command, " "), stdin)
}

// RunCommand 原样把命令交给远端的登录 shell，不做 POSIX 转义。
// 只用于远端不是 POSIX shell 的场景（例如 Windows 的 cmd.exe）；其余情况用 Run。
func (t *transport) RunCommand(ctx context.Context, command string, stdin io.Reader) (Result, error) {
	if strings.TrimSpace(command) == "" {
		return Result{}, fmt.Errorf("ssh_command_invalid")
	}
	session, err := t.client.NewSession()
	if err != nil {
		return Result{}, fmt.Errorf("ssh_command_failed: %w", err)
	}
	defer session.Close()
	limit := t.outputLimit
	if limit == 0 {
		limit = 8 << 20
	}
	stdout, stderr := commandOutput{limit: limit}, commandOutput{limit: limit}
	session.Stdout = &stdout
	session.Stderr = &stderr
	session.Stdin = stdin
	done := make(chan error, 1)
	go func() { done <- session.Run(command) }()
	select {
	case <-ctx.Done():
		_ = session.Close()
		return Result{}, ctx.Err()
	case err := <-done:
		if stdout.overflow || stderr.overflow {
			return Result{}, errors.New("ssh_command_output_exceeded_limit")
		}
		result := Result{Stdout: stdout.buffer.String(), Stderr: stderr.buffer.String()}
		if err == nil {
			return result, nil
		}
		var exitErr *xssh.ExitError
		if errors.As(err, &exitErr) {
			result.ExitCode = exitErr.ExitStatus()
		}
		return result, fmt.Errorf("ssh_command_failed: %w", err)
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (t *transport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	return t.client.Close()
}
