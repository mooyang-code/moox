// Package testkit provides embedded JetStream infrastructure for tests.
package testkit

import (
	"fmt"
	"os"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

type Server struct {
	server     *natsserver.Server
	connection *nats.Conn
	jetStream  nats.JetStreamContext
	url        string
}

// ShutdownServer 同步关闭内嵌 NATS 并带短重试清空其 JetStream StoreDir，
// 避免 macOS APFS/JetStream 后台落盘收尾与 testing.T.TempDir() 单次 RemoveAll 撞车报 directory not empty。
func ShutdownServer(srv *natsserver.Server, storeDir string) {
	if srv != nil {
		srv.Shutdown()
		srv.WaitForShutdown()
	}
	CleanStoreDir(storeDir)
}

// CleanStoreDir 在 JetStream 关闭后带短重试删除目录内容，避免单次 os.RemoveAll 偶发 ENOTEMPTY。
func CleanStoreDir(dir string) {
	if dir == "" {
		return
	}
	for range 20 {
		if err := os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func Start(t testing.TB) *Server {
	t.Helper()
	storeDir := t.TempDir()
	srv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: true,
		StoreDir:  storeDir,
		NoLog:     true,
		NoSigs:    true,
	})
	if err != nil {
		t.Fatalf("create embedded NATS server: %v", err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(5 * time.Second) {
		ShutdownServer(srv, storeDir)
		t.Fatal("embedded NATS server did not become ready")
	}

	url := fmt.Sprintf("nats://%s", srv.Addr())
	connection, err := nats.Connect(url)
	if err != nil {
		ShutdownServer(srv, storeDir)
		t.Fatalf("connect to embedded NATS server: %v", err)
	}
	js, err := connection.JetStream()
	if err != nil {
		connection.Close()
		ShutdownServer(srv, storeDir)
		t.Fatalf("create embedded JetStream context: %v", err)
	}
	server := &Server{server: srv, connection: connection, jetStream: js, url: url}
	t.Cleanup(func() {
		connection.Close()
		ShutdownServer(srv, storeDir)
	})
	return server
}

func (s *Server) URL() string {
	return s.url
}

func (s *Server) JetStream() nats.JetStreamContext {
	return s.jetStream
}

func (s *Server) AddStream(t testing.TB, cfg *nats.StreamConfig) *nats.StreamInfo {
	t.Helper()
	info, err := s.jetStream.AddStream(cfg)
	if err != nil {
		t.Fatalf("add stream: %v", err)
	}
	return info
}
