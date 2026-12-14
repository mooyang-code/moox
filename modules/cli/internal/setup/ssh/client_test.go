package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	xssh "golang.org/x/crypto/ssh"
)

type sshFixture struct {
	target      Target
	password    string
	publicKey   xssh.PublicKey
	listener    net.Listener
	done        chan struct{}
	connections sync.WaitGroup
}

func startSSHFixture(t *testing.T, allowedKeys ...xssh.PublicKey) *sshFixture {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := xssh.NewSignerFromKey(privateKey)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	f := &sshFixture{
		target:    Target{Name: "fixture", Address: host, Port: port, Username: "ubuntu"},
		password:  "fixture-password",
		publicKey: signer.PublicKey(),
		listener:  listener,
		done:      make(chan struct{}),
	}
	serverConfig := &xssh.ServerConfig{
		PublicKeyCallback: func(metadata xssh.ConnMetadata, key xssh.PublicKey) (*xssh.Permissions, error) {
			if metadata.User() == f.target.Username {
				for _, allowed := range allowedKeys {
					if string(allowed.Marshal()) == string(key.Marshal()) {
						return nil, nil
					}
				}
			}
			return nil, fmt.Errorf("denied")
		},
		PasswordCallback: func(metadata xssh.ConnMetadata, password []byte) (*xssh.Permissions, error) {
			if metadata.User() != f.target.Username || string(password) != f.password {
				return nil, fmt.Errorf("denied")
			}
			return nil, nil
		},
	}
	serverConfig.AddHostKey(signer)
	f.connections.Add(1)
	go func() {
		defer f.connections.Done()
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			f.connections.Add(1)
			go func() {
				defer f.connections.Done()
				handleFixtureConn(conn, serverConfig)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		f.connections.Wait()
		close(f.done)
	})
	return f
}

type directTCPIP struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

func handleFixtureConn(raw net.Conn, cfg *xssh.ServerConfig) {
	serverConn, channels, requests, err := xssh.NewServerConn(raw, cfg)
	if err != nil {
		_ = raw.Close()
		return
	}
	defer serverConn.Close()
	go xssh.DiscardRequests(requests)
	for channel := range channels {
		if channel.ChannelType() == "session" {
			sshChannel, channelRequests, err := channel.Accept()
			if err != nil {
				continue
			}
			go handleFixtureSession(sshChannel, channelRequests)
			continue
		}
		if channel.ChannelType() != "direct-tcpip" {
			_ = channel.Reject(xssh.UnknownChannelType, "unsupported")
			continue
		}
		var target directTCPIP
		if xssh.Unmarshal(channel.ExtraData(), &target) != nil {
			_ = channel.Reject(xssh.ConnectionFailed, "invalid target")
			continue
		}
		upstream, err := net.Dial("tcp", net.JoinHostPort(target.DestAddr, strconv.Itoa(int(target.DestPort))))
		if err != nil {
			_ = channel.Reject(xssh.ConnectionFailed, "unreachable")
			continue
		}
		sshChannel, channelRequests, err := channel.Accept()
		if err != nil {
			_ = upstream.Close()
			continue
		}
		go xssh.DiscardRequests(channelRequests)
		go func() {
			defer sshChannel.Close()
			defer upstream.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(sshChannel, upstream); done <- struct{}{} }()
			go func() { _, _ = io.Copy(upstream, sshChannel); done <- struct{}{} }()
			<-done
		}()
	}
}

func handleFixtureSession(channel xssh.Channel, requests <-chan *xssh.Request) {
	defer channel.Close()
	for request := range requests {
		switch request.Type {
		case "exec":
			var execReq struct{ Command string }
			if xssh.Unmarshal(request.Payload, &execReq) != nil || !(strings.HasPrefix(execReq.Command, "'mv' '-f' ") || strings.HasPrefix(execReq.Command, "'python3' ")) {
				_ = request.Reply(false, nil)
				continue
			}
			_ = request.Reply(true, nil)
			cmd := exec.Command("sh", "-c", execReq.Command)
			cmd.Stdout = channel
			cmd.Stderr = channel.Stderr()
			exit := uint32(0)
			if err := cmd.Run(); err != nil {
				exit = 1
				if ee, ok := err.(*exec.ExitError); ok {
					exit = uint32(ee.ExitCode())
				}
			}
			_, _ = channel.SendRequest("exit-status", false, xssh.Marshal(struct{ Status uint32 }{Status: exit}))
			return
		case "subsystem":
			var subsystem struct{ Name string }
			if xssh.Unmarshal(request.Payload, &subsystem) != nil || subsystem.Name != "sftp" {
				_ = request.Reply(false, nil)
				continue
			}
			_ = request.Reply(true, nil)
			server, err := sftp.NewServer(channel)
			if err != nil {
				return
			}
			_ = server.Serve()
			_ = server.Close()
			return
		default:
			_ = request.Reply(false, nil)
		}
	}
}

func TestRunBoundsBothSSHOutputStreamsAndDrainsRemoteExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("in-process remote Linux sh/python3 SSH server fixture")
	}
	fixture := startSSHFixture(t)
	knownHosts := knownHostsFile(t)
	require.NoError(t, TrustHost(t.Context(), fixture.target, xssh.FingerprintSHA256(fixture.publicKey), Options{KnownHostsPath: knownHosts}))
	client, err := Dial(t.Context(), fixture.target, fixture.password, Options{KnownHostsPath: knownHosts, OutputLimit: 128})
	require.NoError(t, err)
	defer client.Close()
	for _, stream := range []string{"stdout", "stderr"} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		result, err := client.Run(ctx, []string{"python3", "-c", "import sys;sys." + stream + ".write('x'*100000)"}, nil)
		cancel()
		require.ErrorContains(t, err, "output_exceeded_limit")
		require.Empty(t, result.Stdout)
		require.Empty(t, result.Stderr)
	}
	result, err := client.Run(t.Context(), []string{"python3", "-c", "print('still usable')"}, nil)
	require.NoError(t, err)
	require.Equal(t, "still usable\n", result.Stdout)
}

func knownHostsFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	return path
}

func TestDialRejectsUnknownHostKey(t *testing.T) {
	fixture := startSSHFixture(t)
	password := fixture.password
	_, err := Dial(context.Background(), fixture.target, password, Options{KnownHostsPath: knownHostsFile(t)})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrHostKeyUnknown)
	assert.Contains(t, err.Error(), xssh.FingerprintSHA256(fixture.publicKey))
	assert.NotContains(t, err.Error(), password)
}

func TestTrustHostRequiresMatchingFingerprint(t *testing.T) {
	fixture := startSSHFixture(t)
	knownHosts := knownHostsFile(t)
	err := TrustHost(context.Background(), fixture.target, "SHA256:not-the-key", Options{KnownHostsPath: knownHosts})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrFingerprintMismatch)

	contents, readErr := os.ReadFile(knownHosts)
	require.NoError(t, readErr)
	assert.Empty(t, contents)
}

func TestDialTrustedHostAndRejectsWrongPassword(t *testing.T) {
	fixture := startSSHFixture(t)
	knownHosts := knownHostsFile(t)
	require.NoError(t, TrustHost(context.Background(), fixture.target, xssh.FingerprintSHA256(fixture.publicKey), Options{KnownHostsPath: knownHosts}))

	client, err := Dial(context.Background(), fixture.target, fixture.password, Options{KnownHostsPath: knownHosts})
	require.NoError(t, err)
	require.NoError(t, client.Check(context.Background()))
	require.NoError(t, client.Close())

	_, err = Dial(context.Background(), fixture.target, "wrong-password", Options{KnownHostsPath: knownHosts})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrAuthFailed)
	assert.NotContains(t, err.Error(), "wrong-password")
}

func TestForwardLocalConnectsThroughSSH(t *testing.T) {
	fixture := startSSHFixture(t)
	knownHosts := knownHostsFile(t)
	require.NoError(t, TrustHost(context.Background(), fixture.target, xssh.FingerprintSHA256(fixture.publicKey), Options{KnownHostsPath: knownHosts}))
	client, err := Dial(context.Background(), fixture.target, fixture.password, Options{KnownHostsPath: knownHosts})
	require.NoError(t, err)
	defer client.Close()

	backend := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "setup-ready")
	})}
	backendListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go backend.Serve(backendListener)
	t.Cleanup(func() { _ = backend.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	forward, err := client.ForwardLocal(ctx, backendListener.Addr().String())
	require.NoError(t, err)
	defer forward.Close()

	httpClient := &http.Client{Timeout: 2 * time.Second}
	resp, err := httpClient.Get("http://" + forward.Addr().String())
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, "setup-ready", string(body))

	cancel()
	require.Eventually(t, func() bool {
		conn, dialErr := net.DialTimeout("tcp", forward.Addr().String(), 20*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
		}
		return dialErr != nil
	}, time.Second, 20*time.Millisecond)
}

func TestUploadInstallsFileAtomically(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("in-process remote Linux sh/mv SSH server fixture")
	}
	fixture := startSSHFixture(t)
	knownHosts := knownHostsFile(t)
	require.NoError(t, TrustHost(context.Background(), fixture.target, xssh.FingerprintSHA256(fixture.publicKey), Options{KnownHostsPath: knownHosts}))
	client, err := Dial(context.Background(), fixture.target, fixture.password, Options{KnownHostsPath: knownHosts})
	require.NoError(t, err)
	defer client.Close()

	directory := t.TempDir()
	destination := filepath.Join(directory, "release.tar.gz")
	payload := "release-archive"
	require.NoError(t, client.Upload(context.Background(), strings.NewReader(payload), int64(len(payload)), destination, 0o600))

	contents, err := os.ReadFile(destination)
	require.NoError(t, err)
	assert.Equal(t, payload, string(contents))
	info, err := os.Stat(destination)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	matches, err := filepath.Glob(destination + ".next-*")
	require.NoError(t, err)
	assert.Empty(t, matches)
}

func TestUploadReplacesExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("in-process remote Linux sh/mv SSH server fixture")
	}
	fixture := startSSHFixture(t)
	knownHosts := knownHostsFile(t)
	require.NoError(t, TrustHost(context.Background(), fixture.target, xssh.FingerprintSHA256(fixture.publicKey), Options{KnownHostsPath: knownHosts}))
	client, err := Dial(context.Background(), fixture.target, fixture.password, Options{KnownHostsPath: knownHosts})
	require.NoError(t, err)
	defer client.Close()

	destination := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(destination, []byte("old-ca"), 0o600))
	payload := "new-ca"
	require.NoError(t, client.Upload(context.Background(), strings.NewReader(payload), int64(len(payload)), destination, 0o600))

	contents, err := os.ReadFile(destination)
	require.NoError(t, err)
	assert.Equal(t, payload, string(contents))
	info, err := os.Stat(destination)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestHostKeyFingerprintIsTheBareFingerprintWithoutErrorPrefix(t *testing.T) {
	fixture := startSSHFixture(t)
	_, err := Dial(context.Background(), fixture.target, fixture.password, Options{KnownHostsPath: knownHostsFile(t)})
	require.ErrorIs(t, err, ErrHostKeyUnknown)
	want := xssh.FingerprintSHA256(fixture.publicKey)
	assert.Equal(t, want, HostKeyFingerprint(err))
	// 取出来的指纹必须能直接用于确认，否则会被当成“指纹不一致”。
	require.NoError(t, TrustHost(context.Background(), fixture.target, HostKeyFingerprint(err), Options{KnownHostsPath: knownHostsFile(t)}))
	assert.Empty(t, HostKeyFingerprint(errors.New("连不上")))
}

func TestForgetHostRemovesOnlyThatHostAndRepairsThePermissions(t *testing.T) {
	fixture := startSSHFixture(t)
	path := knownHostsFile(t)
	require.NoError(t, TrustHost(context.Background(), fixture.target, xssh.FingerprintSHA256(fixture.publicKey), Options{KnownHostsPath: path}))
	other := "[203.0.113.9]:22 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOtherOtherOtherOtherOtherOtherOtherOtherOth\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("# 备注\n" + other)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.NoError(t, os.Chmod(path, 0o644))

	require.NoError(t, ForgetHost(fixture.target, Options{KnownHostsPath: path}))

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "# 备注\n"+other, string(raw))
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	// 清掉之后又变回“第一次连接”，要重新确认指纹。
	_, err = Dial(context.Background(), fixture.target, fixture.password, Options{KnownHostsPath: path})
	assert.ErrorIs(t, err, ErrHostKeyUnknown)
}

func TestForgetHostToleratesAMissingFileAndSetsAsideAnInvalidOne(t *testing.T) {
	fixture := startSSHFixture(t)
	dir := t.TempDir()
	require.NoError(t, ForgetHost(fixture.target, Options{KnownHostsPath: filepath.Join(dir, "missing")}))

	target := filepath.Join(dir, "real")
	require.NoError(t, os.WriteFile(target, []byte("x"), 0o600))
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err == nil {
		require.NoError(t, ForgetHost(fixture.target, Options{KnownHostsPath: link}))
		_, err = os.Lstat(link)
		assert.True(t, errors.Is(err, os.ErrNotExist), "符号链接应被改名留底")
		backups, _ := filepath.Glob(link + ".bak-*")
		assert.Len(t, backups, 1)
		// 留底后，重新确认指纹可以正常创建新的指纹文件。
		require.NoError(t, TrustHost(context.Background(), fixture.target, xssh.FingerprintSHA256(fixture.publicKey), Options{KnownHostsPath: link}))
	}
}

func TestUploadLargeFileConcurrentlyAndRejectsOverlongSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("in-process remote Linux sh/mv SSH server fixture")
	}
	fixture := startSSHFixture(t)
	knownHosts := knownHostsFile(t)
	require.NoError(t, TrustHost(context.Background(), fixture.target, xssh.FingerprintSHA256(fixture.publicKey), Options{KnownHostsPath: knownHosts}))
	client, err := Dial(context.Background(), fixture.target, fixture.password, Options{KnownHostsPath: knownHosts})
	require.NoError(t, err)
	defer client.Close()

	destination := filepath.Join(t.TempDir(), "large.bin")
	payload := strings.Repeat("0123456789abcdef", 1<<16) // 1MiB，远大于 32KB 的单包。
	require.NoError(t, client.Upload(context.Background(), strings.NewReader(payload), int64(len(payload)), destination, 0o600))
	contents, err := os.ReadFile(destination)
	require.NoError(t, err)
	assert.Equal(t, payload, string(contents))

	overlong := filepath.Join(t.TempDir(), "overlong.bin")
	require.Error(t, client.Upload(context.Background(), strings.NewReader(payload), int64(len(payload)-1), overlong, 0o600))
	matches, err := filepath.Glob(overlong + "*")
	require.NoError(t, err)
	assert.Empty(t, matches)
}
