// Command moox-archive-worker 是归档 worker：作为普通调用方（所在主机的密钥、archive-worker 的身份）从本机网关取目录，
// 直连控制机的主机网关领取运行，读取 Storage 的时间区间数据，
// 写入本地 SQLite 暂存区，导出 CSV 分区文件，配置了对象存储时再把文件传一份到标准 S3 接口的对象存储。
// 它只出站，部署在能访问控制机与存储机 11003 的登记主机上。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mooyang-code/moox/modules/archive/internal/worker/app"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/config"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/dataapi"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/export"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/manager"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/pacing"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/runner"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/source"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/staging"
	"github.com/mooyang-code/moox/packages/healthz"
	// 装配 moox 日志输出：Info 及以上的日志发往日志中心。
	_ "github.com/mooyang-code/moox/packages/logship"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	trpc "trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
)

// 构建时通过 -ldflags 注入。
var (
	Version   = "dev"
	BuildTime = ""
	GitCommit = ""
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "version":
			fmt.Printf("moox-archive-worker %s %s %s\n", Version, GitCommit, BuildTime)
			return nil
		case "health":
			return health(args[1:])
		case "probe":
			return probe(args[1:])
		case "check-config":
			return checkConfig(args[1:])
		case "objectstore-check":
			return objectstoreCheck(context.Background(), os.Stdout, args[1:])
		}
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := fs.String("config", "config/app.yaml", "archive worker config")
	frameworkPath := fs.String("conf", "config/trpc_go.yaml", "tRPC 框架配置（只用其中的日志插件）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	closePlugins, err := setupLogging(*frameworkPath)
	if err != nil {
		return err
	}
	// worker 不起 tRPC 服务，没有框架自带的退出刷新：先把日志发完，再关插件。
	defer func() {
		log.Sync()
		_ = closePlugins()
	}()
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	return serve(context.Background(), cfg)
}

// setupLogging 按框架配置装配日志插件：文件输出，另由 logship 发往日志中心。只在 serve 里调用，离线子命令不装配。
func setupLogging(path string) (func() error, error) {
	cfg, err := trpc.LoadConfig(path)
	if err != nil {
		return nil, fmt.Errorf("读 tRPC 框架配置 %s：%w", path, err)
	}
	closePlugins, err := trpc.SetupPlugins(cfg.Plugins)
	if err != nil {
		return nil, fmt.Errorf("装配日志插件：%w", err)
	}
	return closePlugins, nil
}

// serve 运行 worker 直到收到退出信号，或 parent 结束。
func serve(parent context.Context, cfg *config.Config) (err error) {
	gateway, err := cfg.OpenGateway()
	if err != nil {
		return fmt.Errorf("open gateway client: %w", err)
	}
	defer func() { err = errors.Join(err, gateway.Close()) }()
	store, err := staging.Open(cfg.StatePath(), staging.Options{CacheBytes: int64(cfg.Staging.CacheSize)})
	if err != nil {
		return fmt.Errorf("open staging database: %w", err)
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	pacer, err := pacing.New(cfg.PacingConfig(), nil)
	if err != nil {
		return err
	}
	// 配置了对象存储就创建客户端；启动时不连网探测：对象存储暂时不可达不影响启动和读取归档。
	remote, err := cfg.OpenObjectStore()
	if err != nil {
		return fmt.Errorf("open object store: %w", err)
	}
	if cfg.ObjectStore != nil && !cfg.ObjectStore.TLS() {
		log.Warnf("archive worker object store %s uses plain HTTP (use_tls: false); only for a private network", cfg.ObjectStore.Endpoint)
	}
	files := export.Files{Root: cfg.Worker.RootDir, Format: cfg.Worker.ExportFormat}
	worker := app.New(app.Options{
		Config: cfg, Manager: manager.New(gateway), Staging: store, Files: files, Version: Version,
		Runner:    &runner.Runner{Source: source.New(gateway), Staging: store, Files: files, Pace: pacer, PageRows: cfg.Pacing.PageRows, Remote: remote},
		DiskUsage: app.StatfsDiskUsage, Remote: remote,
	})
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownHealth, err := serveHealth(cfg.Health.Addr, worker)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, shutdownHealth()) }()
	// App 先建、后起数据端口：导入写接口把批次交给 App 里正在执行的导入运行。
	dataOpts := dataapi.Options{StatePath: cfg.StatePath(), Files: files, BytesPerSecond: int64(cfg.DataAPI.MaxBytesPerSecond), Imports: worker}
	if remote != nil {
		dataOpts.Remote = remote
	}
	shutdownData, err := serveData(config.DataAddr(), dataapi.New(dataOpts))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, shutdownData()) }()
	log.Infof("moox-archive-worker %s started worker_id=%s root=%s", Version, cfg.Worker.WorkerID, cfg.Worker.RootDir)
	return worker.Run(ctx)
}

// serveHealth 在本机地址上提供 /healthz /readyz /metrics，不验签（只给同机进程与经 SSH 的诊断用）。
func serveHealth(addr string, worker *app.App) (func() error, error) {
	state := healthz.NewState("archive-worker", "archive-worker", Version, GitCommit)
	state.SnapshotFunc = func(context.Context) healthz.Response {
		snap := worker.Snapshot()
		status := "ok"
		var reasons []string
		switch {
		case !snap.Ready:
			status = "error"
			reasons = append(reasons, "no recent heartbeat acknowledged by archive-mgr")
		case snap.DiskInsufficient:
			status = "degraded"
			reasons = append(reasons, "disk_insufficient")
		}
		if snap.LastError != "" {
			reasons = append(reasons, snap.LastError)
		}
		return healthz.Response{
			Module: "archive-worker", Ready: snap.Ready, Status: status, Time: time.Now().UTC(),
			Details: map[string]any{"running": snap.Running, "following": snap.Following, "maintaining": snap.Maintaining, "disk_insufficient": snap.DiskInsufficient, "disk_free_bytes": snap.DiskFree, "reasons": reasons},
		}
	}
	state.SetReady(true)
	handler := healthz.StandardMux(state.Snapshot, promhttp.Handler())
	server := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("archive worker health server: %v", err)
		}
	}()
	return func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(ctx)
	}, nil
}

// serveData 在 127.0.0.1 的数据端口上提供下载、最新数据预览与导入写入。下载可能持续数分钟、导入批次要等写完暂存区，不设写超时；
// 读超时放宽到 1 分钟：导入批次经 control 中转上传较慢；
// 退出时等进行中的请求 5 秒，到期仍未结束就直接断开。
func serveData(addr string, handler http.Handler) (func() error, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("监听数据端口 %s 失败: %w", addr, err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: time.Minute, IdleTimeout: 60 * time.Second}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("archive worker data server: %v", err)
		}
	}()
	return func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			return server.Close()
		}
		return nil
	}, nil
}

// checkConfig 完整载入并校验配置，再读一遍对象存储凭据，不连网。
// 部署脚本在重启服务之前先跑它：配置不对就不重启，旧进程继续跑。
func checkConfig(args []string) error {
	fs := flag.NewFlagSet("check-config", flag.ContinueOnError)
	configPath := fs.String("config", "config/app.yaml", "archive worker config")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if _, err := cfg.OpenObjectStore(); err != nil {
		return err
	}
	fmt.Printf("配置 %s 校验通过（对象存储：%s）\n", *configPath, map[bool]string{true: "已配置", false: "未配置"}[cfg.ObjectStore != nil])
	return nil
}

// health 询问本机 worker 的就绪状态；健康端口只听本机、不验签。
func health(args []string) error {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	url := fs.String("url", "http://127.0.0.1:11418/readyz", "worker health URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodGet, *url, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	fmt.Println(strings.TrimSpace(string(body)))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("archive worker is not ready: HTTP %d", response.StatusCode)
	}
	return nil
}
