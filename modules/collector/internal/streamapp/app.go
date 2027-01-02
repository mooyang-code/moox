package streamapp

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/dnscache"
	"github.com/mooyang-code/moox/modules/collector/internal/localexec"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/marketwiring"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/catalog"
	"github.com/mooyang-code/moox/modules/collector/internal/stream"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/prometheus/client_golang/prometheus"
	"trpc.group/trpc-go/trpc-go/log"
)

// App 是装配好的 collector-stream：每个空间一套推送运行时、定时拉取与计划同步，本地执行端各空间共用。
type App struct {
	Config   *Config
	Gateway  *gatewayclient.Client
	Executor *localexec.Executor
	Spaces   []*Space
	dns      *dnscache.Cache
	wg       sync.WaitGroup
}

// Space 是一个空间的推送运行时、定时拉取与计划同步代理。
type Space struct {
	ID        string
	Runtime   *stream.Runtime
	Agent     *stream.Agent
	Scheduler *localexec.Scheduler
}

// New 打开网关客户端并装配运行时、同步代理与本地执行端（不启动）。
func New(cfg *Config, version string, registerer prometheus.Registerer) (*App, error) {
	gateway, err := cfg.GatewayClient.OpenInternal(cfg.SourcePath(), cfg.DataDir, func(err error) { log.Warnf("collector-stream directory refresh failed: %v", err) })
	if err != nil {
		return nil, fmt.Errorf("open gateway client: %w", err)
	}
	endpoints, err := stream.EndpointsFrom(catalog.Default(), marketdata.Deps{})
	if err != nil {
		_ = gateway.Close()
		return nil, fmt.Errorf("stream source endpoints: %w", err)
	}
	app := &App{Config: cfg, Gateway: gateway}
	app.dns = dnscache.New(dnscache.Config{Domains: endpointHosts(endpoints)})
	storageTimeout := time.Duration(cfg.StorageTimeoutMS) * time.Millisecond
	newStorage := func() (marketfetch.Storage, error) {
		return marketfetch.NewMarketStorage(gateway)
	}
	localRuntime := marketwiring.NewLocalRuntime()
	app.Executor = localexec.New(cfg.SpaceIDs, cfg.LocalExecutor.Concurrency, func() *marketfetch.Handler {
		handler := localRuntime.NewHandler()
		handler.NewStorage = newStorage
		return handler
	})
	metrics := stream.NewMetrics(registerer)
	for _, spaceID := range cfg.SpaceIDs {
		space, err := app.newSpace(spaceID, cfg.InstanceID, version, metrics, newStorage, storageTimeout)
		if err != nil {
			_ = gateway.Close()
			return nil, err
		}
		app.Spaces = append(app.Spaces, space)
	}
	return app, nil
}

// newSpace 装配一个空间的推送运行时、定时拉取与计划同步代理。
func (a *App) newSpace(spaceID, instanceID, version string, metrics *stream.Metrics, newStorage func() (marketfetch.Storage, error), storageTimeout time.Duration) (*Space, error) {
	providers, err := stream.ProvidersFrom(catalog.Default(), marketdata.Deps{})
	if err != nil {
		return nil, err
	}
	space := &Space{ID: spaceID, Scheduler: localexec.NewScheduler(a.Executor, spaceID)}
	space.Runtime = stream.NewRuntime(stream.RuntimeConfig{
		SpaceID:   spaceID,
		Providers: providers,
		NewCommitter: func(market marketfetch.PlanMarket) (stream.PeriodCommitter, error) {
			storage, err := newStorage()
			if err != nil {
				return nil, err
			}
			return &timedCommitter{committer: marketfetch.NewKlineCommitter(storage, market), timeout: storageTimeout}, nil
		},
		Manager:    stream.ManagerOptions{Resolve: a.resolve},
		Metrics:    metrics,
		Report:     func(stat stream.PeriodStat) { space.Agent.Collect(stat) },
		Suspect:    func(suspect stream.Suspect) { space.Agent.Flag(suspect) },
		FundingFor: marketwiring.FundingCacheForMarket,
	})
	space.Agent = stream.NewAgent(&stream.PlanClient{Gateway: a.Gateway, SpaceID: spaceID, InstanceID: instanceID, Version: version}, space.Runtime, space.Scheduler)
	return space, nil
}

// Start 启动运行时、本地定时拉取与计划同步。
func (a *App) Start(ctx context.Context) {
	if err := a.dns.Refresh(ctx); err != nil {
		log.Warnf("collector-stream initial DNS refresh failed: %v", err)
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if a.dns.Due(now) {
					roundCtx := tracecontext.Start(ctx, "")
					if err := a.dns.Refresh(roundCtx); err != nil {
						log.WarnContextf(roundCtx, "collector-stream DNS refresh failed: %v", err)
					}
				}
			}
		}
	}()
	for _, space := range a.Spaces {
		space.Runtime.Start(ctx)
		a.wg.Add(2)
		go func() {
			defer a.wg.Done()
			space.Scheduler.Run(ctx)
		}()
		go func() {
			defer a.wg.Done()
			space.Agent.Run(ctx)
		}()
	}
}

// Wait 等待 Agent.Run、Runtime、Scheduler 与后台 DNS 刷新收尾；在 Close 关闭 Gateway 之前调用。
func (a *App) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		for _, space := range a.Spaces {
			space.Runtime.Wait()
		}
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Ready 表示每个空间都已应用 Collector 要求的计划版本，且全部市场的连接都已订阅完成。
func (a *App) Ready() bool {
	for _, space := range a.Spaces {
		if !space.Agent.Synced() || !space.Runtime.Ready() {
			return false
		}
	}
	return true
}

// Close 关闭网关客户端。
func (a *App) Close() error { return a.Gateway.Close() }

func (a *App) resolve(host string) []string {
	return a.dns.Snapshot()[host].IPs
}

func endpointHosts(endpoints []string) []string {
	seen := map[string]bool{}
	var hosts []string
	for _, endpoint := range endpoints {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Hostname() == "" || seen[parsed.Hostname()] {
			continue
		}
		seen[parsed.Hostname()] = true
		hosts = append(hosts, strings.ToLower(parsed.Hostname()))
	}
	return hosts
}

// timedCommitter 给单次周期提交加上 Storage 写入超时（提交队列另按截止时间约束整体重试）。
type timedCommitter struct {
	committer *marketfetch.KlineCommitter
	timeout   time.Duration
}

func (c *timedCommitter) CommitPeriod(ctx context.Context, batch marketfetch.KlineBatch) (marketfetch.KlineCommitResult, error) {
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	return c.committer.CommitPeriod(ctx, batch)
}
