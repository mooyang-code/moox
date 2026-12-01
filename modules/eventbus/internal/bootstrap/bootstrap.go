// Package bootstrap wires EventBus in its dependency-safe startup order.
package bootstrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/eventbus/internal/broker"
	"github.com/mooyang-code/moox/modules/eventbus/internal/config"
	"github.com/mooyang-code/moox/modules/eventbus/internal/health"
	"github.com/mooyang-code/moox/modules/eventbus/internal/registry"
	"github.com/mooyang-code/moox/modules/eventbus/internal/rpc"
	eventbusgen "github.com/mooyang-code/moox/modules/eventbus/proto/eventbusgen"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/report"
	nats "github.com/nats-io/nats.go"
	yaml "gopkg.in/yaml.v3"
	"trpc.group/trpc-go/trpc-database/timer"
	trpc "trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/server"
)

type Runtime struct {
	Config   *config.Config
	Broker   *broker.Server
	Conn     *nats.Conn
	Registry *registry.Registry
	Health   *health.Server
}

// Initialize 读 configPath 指向的业务配置（-config）并启动 broker。
func Initialize(ctx context.Context, s *server.Server, configPath string) (*server.Server, error) {
	rt, err := Start(ctx, s, configPath)
	if err != nil {
		return nil, err
	}
	log.InfoContextf(ctx, "moox-eventbus initialized at %s", rt.Broker.URL())
	return s, nil
}

func Start(ctx context.Context, s *server.Server, configPath string) (*Runtime, error) {
	if ctx == nil {
		ctx = trpc.BackgroundContext()
	}
	// 1. config
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	// 2. embedded broker（启动前先记录 JetStream 目录是否已有持久化数据）
	hadData := dataformat.DirHasEntries(cfg.Broker.StoreDir)
	b, err := broker.New(cfg)
	if err != nil {
		return nil, err
	}
	if err := b.Start(ctx); err != nil {
		return nil, err
	}
	// broker 启动后、Reconcile 之前核对并写入格式文件：已有数据但格式不符时拒绝启动，
	// 首次启动即使后续 Reconcile 失败也不会留下“有数据无格式文件”。
	if err := recordEventBusFormat(cfg.Broker.StoreDir, hadData); err != nil {
		_ = b.Shutdown(trpc.BackgroundContext())
		return nil, err
	}
	// 3. local JetStream client
	nc, err := connect(ctx, b.URL(), cfg)
	if err != nil {
		_ = b.Shutdown(trpc.BackgroundContext())
		return nil, err
	}
	js, err := nc.JetStream()
	if err != nil {
		nc.Close()
		_ = b.Shutdown(trpc.BackgroundContext())
		return nil, err
	}
	// 4. topology reconciliation gates readiness
	reg, err := registry.New(js, cfg)
	if err != nil {
		nc.Close()
		_ = b.Shutdown(trpc.BackgroundContext())
		return nil, err
	}
	if _, err := reg.Reconcile(ctx); err != nil {
		nc.Close()
		_ = b.Shutdown(trpc.BackgroundContext())
		return nil, err
	}
	// 5. read-only status RPC
	mgr := rpc.New(js, cfg, rpc.Options{Ready: b.Ready, Connections: b.Connections})
	if s != nil {
		svc := s.Service("trpc.moox.eventbus.EventBusMgr")
		if svc != nil {
			eventbusgen.RegisterEventBusMgrService(svc, mgr)
		} else {
			log.Warn("EventBusMgr service is not configured, skip register")
		}
	}
	// 6. health/metrics; ready is set only after every previous stage succeeds.
	hs := health.New(b, reg, nc)
	registerMetricsReporter(s, hs.Readiness())
	hs.SetReady(true)
	if s != nil {
		if err := hs.Register(s.Service("trpc.moox.eventbus.Health")); err != nil {
			hs.SetReady(false)
			_ = hs.Shutdown(trpc.BackgroundContext())
			nc.Close()
			_ = b.Shutdown(trpc.BackgroundContext())
			return nil, err
		}
	}
	rt := &Runtime{Config: cfg, Broker: b, Conn: nc, Registry: reg, Health: hs}
	if s != nil {
		s.RegisterOnShutdown(func() { _ = rt.Shutdown(trpc.BackgroundContext()) })
	}
	return rt, nil
}

func recordEventBusFormat(storeDir string, hadData bool) error {
	if strings.TrimSpace(storeDir) == "" {
		return nil
	}
	digest, err := events.MessagesFormatDigest()
	if err != nil {
		return fmt.Errorf("计算事件格式摘要失败：%w", err)
	}
	rec, err := dataformat.Build("eventbus", map[string]string{
		dataformat.PartEvents:           digest,
		dataformat.PartEventBusTopology: events.TopologyFormatDigest(),
	})
	if err != nil {
		return err
	}
	return dataformat.VerifyOrWriteDir(filepath.Dir(storeDir), rec, hadData)
}

func registerMetricsReporter(s *server.Server, readiness func(context.Context) (bool, string)) {
	if s == nil {
		return
	}
	// The reporter identity must match the SysDeploy service name so Monitor
	// can authorize snapshots without a second, manually maintained registry.
	h, err := report.NewHandler(report.DefaultConfig("eventbus", "eventbus"))
	if err != nil {
		log.Warnf("eventbus metrics reporter disabled: %v", err)
		return
	}
	h.SetReadiness(readiness)
	service := s.Service("trpc.moox.eventbus.metrics.timer")
	if service == nil {
		log.Warn("eventbus metrics timer service is not configured, skip register")
		return
	}
	timer.RegisterHandlerService(service, h.Handle)
}

func connect(ctx context.Context, rawURL string, cfg *config.Config) (*nats.Conn, error) {
	opts := []nats.Option{nats.Name("moox-eventbus-control"), nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1), nats.ReconnectBufSize(-1), nats.Timeout(5 * time.Second)}
	caFile := cfg.Broker.TLS.CAFile
	if cfg.InternalClient.CredentialFile != "" {
		credentials, err := readInternalCredentials(cfg.InternalClient.CredentialFile)
		if err != nil {
			return nil, err
		}
		opts = append(opts, nats.UserInfo(credentials.Username, credentials.Password))
		// 角色文件里写了根证书位置就用它；没写时用 broker 自己的 ca_file（部署时两者都是 MooX CA 根证书）。
		if credentials.CAFile != "" {
			caFile = credentials.CAFile
		}
	}
	if cfg.Broker.TLS.Enabled {
		if caFile != "" {
			opts = append(opts, nats.RootCAs(caFile))
		}
		opts = append(opts, nats.Secure(), nats.TLSHandshakeFirst())
	}
	return nats.Connect(rawURL, opts...)
}

type internalCredentials struct {
	Username string `yaml:"username"`
	Token    string `yaml:"token"`
	Password string `yaml:"password"`
	CAFile   string `yaml:"ca_file"`
}

func readInternalCredentials(path string) (internalCredentials, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return internalCredentials{}, fmt.Errorf("stat internal client credentials: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || !info.Mode().IsRegular() {
		return internalCredentials{}, fmt.Errorf("internal client credentials must be a regular 0600 file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return internalCredentials{}, fmt.Errorf("read internal client credentials: %w", err)
	}
	var credentials internalCredentials
	if err := yaml.Unmarshal(raw, &credentials); err != nil {
		return internalCredentials{}, fmt.Errorf("parse internal client credentials: %w", err)
	}
	credentials.Username = strings.TrimSpace(credentials.Username)
	if credentials.Password == "" {
		credentials.Password = credentials.Token
	}
	if credentials.Username == "" || credentials.Password == "" {
		return internalCredentials{}, fmt.Errorf("internal client credentials require username and token/password")
	}
	credentials.CAFile = strings.TrimSpace(credentials.CAFile)
	if credentials.CAFile != "" && !filepath.IsAbs(credentials.CAFile) {
		credentials.CAFile = filepath.Join(filepath.Dir(path), credentials.CAFile)
	}
	return credentials, nil
}

func (r *Runtime) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if r.Health != nil {
		r.Health.SetReady(false)
		_ = r.Health.Shutdown(ctx)
	}
	if r.Conn != nil {
		_ = r.Conn.Drain()
	}
	if r.Conn != nil {
		r.Conn.Close()
	}
	if r.Broker != nil {
		return r.Broker.Shutdown(ctx)
	}
	return nil
}
