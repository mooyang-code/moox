// Package bootstrap 组装日志中心进程：格式核对、存储、写入、查询、tRPC 服务、健康端口、指标与上报、每小时的检查。
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/ingest"
	"github.com/mooyang-code/moox/modules/logcenter/internal/query"
	"github.com/mooyang-code/moox/modules/logcenter/internal/rpc"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	logcenterpb "github.com/mooyang-code/moox/modules/logcenter/proto/logcentergen"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/gatewayclient/deployenv"
	"github.com/mooyang-code/moox/packages/healthz"
	"github.com/mooyang-code/moox/packages/report"
	"github.com/mooyang-code/moox/packages/report/logsink"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	trpc "trpc.group/trpc-go/trpc-go"
	"trpc.group/trpc-go/trpc-go/log"
	trpcserver "trpc.group/trpc-go/trpc-go/server"
)

// 服务目录里的组件名与两个 tRPC 服务名。
const (
	Component     = "logcenter"
	ServiceName   = "trpc.moox.logcenter.LogCenter"
	HealthService = "trpc.moox.logcenter.Health"
)

// maintainInterval 是每小时检查（保留期、磁盘上限、过去分区整体合成）的间隔。
const maintainInterval = time.Hour

// BuildInfo 是构建时注入的版本信息。
type BuildInfo struct{ Version, GitCommit string }

// App 是打开的存储、写入与查询，按 Close 的顺序关闭。
type App struct {
	Store    *storage.Storage
	Ingester *ingest.Ingester
	Engine   *query.Engine

	// rejectingSince 是开始拒收的时间（Unix 毫秒），0 表示照常接收。
	rejectingSince atomic.Int64
	stop           chan struct{}
	wg             sync.WaitGroup
}

// Open 核对数据格式、打开存储并做一次检查，然后建好写入与查询，启动每小时的检查。
// 格式核对在打开存储之前：打开会清理 tmp/ 与合并留下的来源 part，格式不符时不能先动数据。
func Open(cfg Config) (*App, error) {
	rec, err := dataformat.Build(Component, map[string]string{
		dataformat.PartLogCenterStorage: strconv.Itoa(dataformat.LogCenterStorageVersion),
	})
	if err != nil {
		return nil, err
	}
	if err := dataformat.VerifyOrWriteDir(cfg.DataDir, rec, dataformat.DirHasEntries(cfg.DataDir)); err != nil {
		return nil, err
	}
	store, err := storage.Open(cfg.DataDir, storage.Options{
		RetentionDays: cfg.RetentionDays,
		MaxDiskBytes:  cfg.MaxDiskBytes,
		OnMerge:       observeMerge,
	})
	if err != nil {
		return nil, fmt.Errorf("打开日志存储 %s 失败：%w", cfg.DataDir, err)
	}
	a := &App{Store: store, stop: make(chan struct{})}
	a.maintain(tracecontext.Start(context.Background(), ""))
	a.Ingester = ingest.New(ingest.Options{
		Write:         store.Write,
		Rejecting:     func() bool { return a.rejectingSince.Load() != 0 },
		Retention:     time.Duration(cfg.RetentionDays) * 24 * time.Hour,
		FlushInterval: cfg.FlushInterval,
	})
	a.Engine = query.New(store, query.Options{
		Timeout:       cfg.QueryTimeout,
		MemoryBytes:   cfg.QueryMemoryBytes,
		MaxConcurrent: cfg.MaxConcurrentQueries,
	})
	a.wg.Add(1)
	go a.maintainLoop()
	return a, nil
}

// maintain 做一次每小时检查，并记下此后是否拒收（拒收状态只在检查时变化）。检查不在写入路径上，出错可以写日志。
// 每次检查是一轮，ctx 带这一轮的链路号。
func (a *App) maintain(ctx context.Context) {
	if err := a.Store.Maintain(); err != nil {
		log.WarnContextf(ctx, "日志存储每小时检查出错（下一次检查时重试）：%v", err)
	}
	if !a.Store.Stats().Rejecting {
		a.rejectingSince.Store(0)
	} else {
		a.rejectingSince.CompareAndSwap(0, time.Now().UnixMilli())
	}
}

func (a *App) maintainLoop() {
	defer a.wg.Done()
	ticker := time.NewTicker(maintainInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			a.maintain(tracecontext.Start(context.Background(), ""))
		case <-a.stop:
			return
		}
	}
}

// Close 停止每小时检查，把写入缓冲里剩下的落盘，再关闭存储。调用前应已停止接收请求，并已 log.Sync() 把自己的日志送进写入。
func (a *App) Close() error {
	close(a.stop)
	a.wg.Wait()
	a.Ingester.Close()
	return a.Store.Close()
}

// Run 启动日志中心，阻塞到 ctx 结束（收到退出信号）或服务意外退出。
// 退出顺序：撤下就绪、拒绝新请求、等在途请求结束；log.Sync() 把自己的日志送进写入；最后落盘并关闭存储。
func Run(ctx context.Context, cfg Config, build BuildInfo) (err error) {
	drain := &healthz.DrainGate{}
	// 先建 tRPC 服务：它按 trpc_go.yaml 装配日志（含 logsink 的输出）与 Prometheus 插件，之后的日志才进文件。
	server := trpc.NewServer(trpcserver.WithFilter(drain.Filter()))
	// 日志装配好了：先写 process_started，它和打开存储之前的日志在 logsink 队列里等着，接上本地写入后写进存储。
	logsink.ProcessStarted(Component)
	app, err := Open(cfg)
	if err != nil {
		return err
	}
	defer func() {
		// 自己最后的日志（含退出原因）先送进写入，再关存储。
		if err != nil {
			log.Errorf("日志中心退出：%v", err)
		}
		log.Sync()
		err = errors.Join(err, app.Close())
	}()
	if !attachSelfLog(app.Ingester) {
		log.Warn("logsink 没有装配，日志中心自己的日志只写本机文件")
	}
	if err := registerMetrics(prometheus.DefaultRegisterer, app.Store); err != nil {
		return fmt.Errorf("登记存储指标失败：%w", err)
	}
	attention, err := report.NewAttention(prometheus.DefaultRegisterer, attentionKinds)
	if err != nil {
		return fmt.Errorf("登记关注项失败：%w", err)
	}
	attention.AddSource("storage", storageAttention(app.Store, &app.rejectingSince))
	service := server.Service(ServiceName)
	if service == nil {
		return fmt.Errorf("trpc_go.yaml 缺少服务 %s", ServiceName)
	}
	logcenterpb.RegisterLogCenterService(service, rpc.New(app.Ingester, app.Engine))

	instance := os.Getenv("MOOX_INSTANCE_ID")
	if instance == "" {
		instance = Component
	}
	state := healthz.NewState(Component, instance, build.Version, build.GitCommit)
	health := server.Service(HealthService)
	if health == nil {
		return fmt.Errorf("trpc_go.yaml 缺少服务 %s", HealthService)
	}
	if err := healthz.RegisterNoProtocolServiceMux(health, healthz.StandardMux(state.Snapshot, promhttp.Handler())); err != nil {
		return err
	}
	// 组件健康只看上报：每 30 秒经网关把指标快照与就绪判断报给 Monitor（照 egress-proxy），网关客户端自己建（见 connectReportGateway）。
	// 部署总会注入运行身份；没有身份时（本机测试）只记一条日志，不上报。
	if reporter, err := report.NewHandler(report.DefaultConfig(Component, Component)); err != nil {
		log.Warnf("日志中心的指标上报没有启用：%v", err)
	} else {
		reporter.SetReadiness(healthz.Readiness(state.Snapshot))
		reportCtx, stopReport := context.WithCancel(ctx)
		defer stopReport()
		go connectReportGateway(reportCtx, deployenv.EnvFromOS(), reportGatewayRetry, dialReportGateway, report.UseGateway)
		go reporter.Run(reportCtx)
	}

	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	state.SetReady(true)
	log.Infof("日志中心已启动：数据目录 %s，保留 %d 天，磁盘上限 %d 字节", cfg.DataDir, cfg.RetentionDays, cfg.MaxDiskBytes)
	select {
	case <-ctx.Done():
		state.SetReady(false)
		drain.Begin()
		return errors.Join(server.Close(nil), <-done)
	case err := <-done:
		state.SetReady(false)
		_ = server.Close(nil)
		// tRPC 自己也监听退出信号，可能比 ctx 先一步结束 Serve：这时按正常退出处理。
		if err == nil && ctx.Err() == nil {
			err = errors.New("tRPC 服务意外退出")
		}
		return err
	}
}
