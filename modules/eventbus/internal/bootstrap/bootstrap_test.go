package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/events"
	"trpc.group/trpc-go/trpc-go/server"
	"trpc.group/trpc-go/trpc-go/transport"
)

func writeTestAppConfig(t *testing.T) (string, string) {
	t.Helper()
	raw, err := os.ReadFile("../../config/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	storeDir := filepath.Join(t.TempDir(), "jetstream")
	text := strings.ReplaceAll(string(raw), "port: 4222", "port: "+freePort(t))
	text = strings.ReplaceAll(text, "store_dir: ./data/eventbus/jetstream", "store_dir: "+storeDir)
	text = strings.ReplaceAll(text, "addr: \":11419\"", "addr: \"127.0.0.1:0\"")
	for _, maxBytes := range []string{
		"21474836480", "10737418240", "2147483648",
		"8589934592", "4294967296", "2147483648", "1073741824", "536870912", "268435456",
	} {
		text = strings.ReplaceAll(text, maxBytes, "1048576")
	}
	path := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, storeDir
}

func TestStartOrdersBrokerRegistryAndHealth(t *testing.T) {
	path, storeDir := writeTestAppConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rt, err := Start(ctx, nil, path)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.Broker.Ready() || !rt.Health.Ready() {
		t.Fatal("runtime did not become ready")
	}
	rec, err := dataformat.ReadFile(filepath.Join(filepath.Dir(storeDir), dataformat.FileName))
	if err != nil {
		t.Fatalf("启动后应写入 eventbus 数据格式文件：%v", err)
	}
	wantDigest, err := events.MessagesFormatDigest()
	if err != nil {
		t.Fatalf("计算期望事件摘要失败：%v", err)
	}
	wantTopo := events.TopologyFormatDigest()
	if rec.Component != "eventbus" || rec.Parts[dataformat.PartEvents] != wantDigest || rec.Parts[dataformat.PartEventBusTopology] != wantTopo {
		t.Fatalf("eventbus 数据格式记录异常：%+v", rec)
	}
	if err := rt.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rt.Broker.Ready() {
		t.Fatal("broker remains ready after shutdown")
	}

	// 已有 JetStream 数据且磁盘上的格式文件与当前拓扑/事件摘要不同时，再次启动必须拒绝并提示 setup install --wipe。
	stale, err := dataformat.Build("eventbus", map[string]string{
		dataformat.PartEvents:           wantDigest,
		dataformat.PartEventBusTopology: "sha256:stale-topology",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dataformat.WriteDir(filepath.Dir(storeDir), stale); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(ctx, nil, path); !errors.Is(err, dataformat.ErrIncompatibleFormat) || !strings.Contains(err.Error(), "setup install --wipe") {
		t.Fatalf("期望格式不符拒启，实际 err = %v", err)
	}
}

func TestStartRegistersOnShutdownHook(t *testing.T) {
	path, _ := writeTestAppConfig(t)
	mgrListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	healthListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = mgrListener.Close()
		t.Fatal(err)
	}
	s := &server.Server{}
	s.AddService("trpc.moox.eventbus.EventBusMgr", server.New(
		server.WithServiceName("trpc.moox.eventbus.EventBusMgr"),
		server.WithListener(mgrListener),
		server.WithAddress(mgrListener.Addr().String()),
		server.WithNetwork("tcp"),
		server.WithProtocol("trpc"),
		server.WithTransport(transport.NewServerTransport()),
	))
	s.AddService("trpc.moox.eventbus.Health", server.New(
		server.WithServiceName("trpc.moox.eventbus.Health"),
		server.WithListener(healthListener),
		server.WithAddress(healthListener.Addr().String()),
		server.WithNetwork("tcp"),
		server.WithProtocol("http_no_protocol"),
		server.WithTransport(transport.NewServerTransport()),
	))

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rt, err := Start(ctx, s, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.Background()) })

	if !rt.Broker.Ready() || !rt.Health.Ready() || rt.Conn.IsClosed() {
		t.Fatal("runtime did not become ready")
	}

	// 启动后取消启动上下文不应触发停机（已移除无效的 ctx.Done 协程），真正停机由 server.Close 触发 OnShutdown。
	cancel()
	time.Sleep(50 * time.Millisecond)
	if !rt.Broker.Ready() || !rt.Health.Ready() || rt.Conn.IsClosed() {
		t.Fatal("canceling startup ctx should not shut down runtime")
	}

	if err := s.Close(nil); err != nil {
		t.Fatal(err)
	}
	if rt.Broker.Ready() {
		t.Fatal("broker remains ready after server shutdown")
	}
	if rt.Health.Ready() {
		t.Fatal("health remains ready after server shutdown")
	}
	if !rt.Conn.IsClosed() {
		t.Fatal("nats connection remains open after server shutdown")
	}
}

func TestReadInternalCredentialsResolvesRelativeCAFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "internal-admin.yaml")
	if err := os.WriteFile(path, []byte("username: eventbus-internal-admin\ntoken: secret\nca_file: ../moox-ca.crt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	credentials, err := readInternalCredentials(path)
	if err != nil {
		t.Fatal(err)
	}
	if credentials.CAFile != filepath.Join(dir, "..", "moox-ca.crt") {
		t.Fatalf("CAFile = %q, want %q", credentials.CAFile, filepath.Join(dir, "..", "moox-ca.crt"))
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return fmt.Sprintf("%d", listener.Addr().(*net.TCPAddr).Port)
}
