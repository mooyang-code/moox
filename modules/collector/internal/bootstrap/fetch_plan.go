package bootstrap

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/attention"
	"github.com/mooyang-code/moox/modules/collector/internal/cloud"
	"github.com/mooyang-code/moox/modules/collector/internal/cloud/tencentscf"
	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/egressbalance"
	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/klinecheck"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/marketstorage"
	"github.com/mooyang-code/moox/modules/collector/internal/marketwiring"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	collectorresult "github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	collectsvc "github.com/mooyang-code/moox/modules/collector/internal/rpc"
	"github.com/mooyang-code/moox/modules/collector/internal/storageio"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/internal/strategyrpc"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/avoidwindow"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

// managedSpaces 返回管理集合：有启用任务、库里有计划、配置了云函数或处于暂停的空间。只查本地库，不依赖 Admin。
// 暂停的空间必须在内：否则恢复时清不掉暂停开关，收敛也会空转；有计划的空间要留着，停掉最后一个任务后计划才能收尾。
func managedSpaces(ctx context.Context, cfg *Config, dbm *store.Store) ([]string, error) {
	enabled, err := dbm.Tasks().EnabledSpaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("list spaces with enabled tasks: %w", err)
	}
	stored, err := dbm.FetchPlans().Spaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("list spaces with fetch plans: %w", err)
	}
	pausedSet, err := dbm.FetchPlans().PausedSpaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("list paused spaces: %w", err)
	}
	paused := make([]string, 0, len(pausedSet))
	for space := range pausedSet {
		paused = append(paused, space)
	}
	return mergeSpaces(enabled, stored, cfg.scfSpaces(), paused), nil
}

// registerFetchPlanManager 启动采集计划对账与独立补采循环：管理集合里的每个空间各有一个对账协程与补采协程。
// 对账器始终启动，推送采集不依赖云函数配置；系统生命周期状态直接从 life 读取，不落库。
func registerFetchPlanManager(cfg *Config, dbm *store.Store, process *Runtime, results *collectorresult.Manager, metrics *fetchplan.ControlMetrics, svc *collectsvc.Service, stream *collectsvc.StreamService, control *collectorControl, life *lifecycle.Controller, bus *eventBusRuntime, attn *attention.Attention) error {
	managed := func(ctx context.Context) ([]string, error) { return managedSpaces(ctx, cfg, dbm) }
	// 启动时先逐个云函数空间检查部署参数，配置错误尽早暴露。
	for _, space := range cfg.scfSpaces() {
		if _, err := cfg.fetchPlanDeploy(space); err != nil {
			return err
		}
	}
	registrar, err := marketstorage.NewGatewaySnapshotRegistrar(process.gateway)
	if err != nil {
		return fmt.Errorf("initialize snapshot registrar: %w", err)
	}
	if err := tencentscf.ConfigureRateLimits(cfg.Cloud.TencentSCF.APIRateLimits); err != nil {
		return fmt.Errorf("cloud.tencent_scf.api_rate_limits: %w", err)
	}
	// 腾讯云直接在 Collector 里调：账号来自配置 scf_plan.cloud_account，密钥经网关读 Admin 的 GetCloudCredential。
	credentials := &cloud.GatewayCredentials{Gateway: process.gateway}
	account := cfg.SCFPlan.CloudAccount.account()
	functions := cloud.NewFunctions(account, credentials)
	packages := cloud.NewPackages(dbm, account, credentials)
	backend := cloudBackend{TencentFunctions: functions, packages: packages}
	source := storagesource.NewDatasetSource(storageio.NewGatewayClient(process.gateway))
	operations := make(chan struct{}, cfg.SCFPlan.MaxConcurrentOperations)
	reconcilers := &fetchplan.Reconcilers{}
	var autoScans sync.Map
	// planOptions 是空间的采集计划配置：对账器与补采的路由用同一份。
	planOptions := func(spaceID string) (fetchplan.PlanOptions, error) {
		latenessSeconds, err := defaultLatenessSeconds(spaceID)
		if err != nil {
			return fetchplan.PlanOptions{}, err
		}
		options := fetchplan.PlanOptions{
			StreamLatenessS: cfg.Stream.LatenessS,
			SpaceID:         spaceID, Markets: cfg.SCFMarkets[strings.ToLower(spaceID)], BackfillRegion: cfg.SCFPlan.Spaces[strings.ToLower(spaceID)].BackfillRegion, SymbolsPerFunction: cfg.SCFPlan.symbolsPerFunction(spaceID),
			Fetch: cfg.SCFPlan.fetchFor(spaceID, ""), MarketFetch: cfg.SCFPlan.marketFetches(spaceID),
			DefaultLatenessS: latenessSeconds, MarketLatenessS: cfg.SCFPlan.marketLateness(spaceID),
			BackfillReservedConcurrency: cfg.SCFPlan.BackfillReservedConcurrency,
		}
		// 有路由文件的市场，函数内并发等 fetch 参数由各源的限速配置推导，不在计划配置里手填；没有路由文件的市场保持配置值。
		options.DeriveFetch = fetchplan.RouteFetchLimits(spaceID)
		// 每函数标的数的估算看 market.yaml 的 scf_plan.auto_size 配没配；同样只对有路由文件的市场算得出来。
		if sizing := cfg.SCFPlan.autoSizing(spaceID); sizing != nil {
			options.AutoSize = fetchplan.RouteAutoSize(spaceID, *sizing)
		}
		return options, nil
	}
	checker := &klinecheck.Checker{Timeline: dbm.SeriesTimeline(), Rows: storageio.NewGatewayClient(process.gateway), Absences: dbm.Backfill(), Fields: marketwiring.FieldOffers()}
	// 应有时间点与函数侧同一套过滤：只有该市场此频率的交易桶才应有 K 线。
	checker.Calendar = markets.TradingBar
	backfiller := &klinecheck.Backfiller{
		Checker: checker, Store: dbm.Backfill(), Invoker: reconcilers, BaseCtx: process.ctx, Refill: true,
		// 补采的来源与参数取当前任务（与计划同一套推导），交易所符号取标的时间线。
		Routes: &fetchplan.BackfillRoutes{Tasks: dbm.Tasks(), Tags: source, ResolveSourceID: marketwiring.DefaultSourceID, Options: planOptions},
		Tasks:  dbm.Tasks(),
		Paused: func(ctx context.Context, spaceID string) (bool, error) {
			manual, err := dbm.FetchPlans().PausedSpaces(ctx)
			if err != nil || manual[strings.ToLower(spaceID)] {
				// 手工暂停的空间不补采，系统恢复追赶时也一样。
				return true, err
			}
			// 模块处于暂停阶段时不补采；恢复追赶（StageResuming）与运行（StageRunning）允许补采。
			return life != nil && life.Stage() == lifecycle.StagePaused, nil
		},
		// 并发上限：云函数补采受补采函数的预留并发硬性限制（5）；空间的 K 线任务都不用云函数（采集方式是 stream 或 local，
		// 补采走 collector-stream 的本地执行端）时不受这个限制，可以放大，补采（尤其是暂停恢复后补暂停区间）快得多。
		MaxInFlightFor: func(ctx context.Context, spaceID string) int {
			tasks, err := dbm.Tasks().ListKline(ctx, spaceID, "")
			if err != nil || len(tasks) == 0 {
				return 0
			}
			for _, task := range tasks {
				if task.Ingest == domain.IngestSCF {
					return 0
				}
			}
			return klinecheck.LocalMaxInFlight
		},
		Functions: func(spaceID string) klinecheck.FunctionProvider {
			if reconciler := reconcilers.Get(spaceID); reconciler != nil {
				return reconciler
			}
			return nil
		},
		FunctionConcurrency: func(spaceID string) int {
			if reconciler := reconcilers.Get(spaceID); reconciler != nil {
				return reconciler.BackfillReservedConcurrency()
			}
			return 0
		},
		Executor: backfillExecutor(dbm.Tasks(), cfg.DefaultIngest),
		Local:    &fetchplan.LocalExecutorClient{Gateway: process.gateway},
		Seed:     historySeedOptions(cfg, source, reconcilers),
		// 收市后整天重取：时刻取各市场 market.yaml 的 refetch_after_close_minutes，没配的市场不做。
		CloseRefetch: markets.CloseRefetchDay, RefetchFrequency: routedFrequency,
	}
	if bus != nil {
		// 补采作业结束后立刻把分块的补写通知封存成事件，不等维护轮或合成的定时器：因子引擎和合成都订阅这个事件。
		backfiller.FlushNotices = bus.notices.Flush
	}
	// 退出时先等补采协程，再取消并等待全部空间在跑的云端操作（之后不再接受新操作）。
	process.beforeClose = append(process.beforeClose, func() error { backfiller.Wait(); return nil }, func() error { reconcilers.Close(); return nil })
	svc.SetKlineOps(backfiller)
	svc.SetResampleEnabled(cfg.KlineResample.Enabled)
	svc.SetCloud(collectsvc.CloudDeps{Packages: packages, Reconcilers: reconcilers})
	manager := &fetchplan.PlanManager{
		Configured: managed,
		Spaces: func(ctx context.Context) ([]string, error) {
			// 模块暂停时实时采集计划全部停用；恢复追赶阶段照常采集。
			if collectionStopped(life) {
				return nil, nil
			}
			// 运行集合：管理集合 ∩ Storage 中仍启用的空间 − 手工暂停的空间；空间被停用或删除后，管理器先停定时器再退出该空间的协程。
			spaces, err := managed(ctx)
			if err != nil {
				return nil, err
			}
			active, err := activeSpaceIDs(ctx, storageio.NewGatewayClient(process.gateway))
			if err != nil {
				return nil, err
			}
			// 手工暂停的空间不在运行集合里：管理器会先停用它的定时器再退出协程，恢复后重新启用。
			paused, err := dbm.FetchPlans().PausedSpaces(ctx)
			if err != nil {
				return nil, err
			}
			running := make([]string, 0, len(spaces))
			for _, space := range spaces {
				if _, ok := active[strings.ToLower(space)]; ok && !paused[strings.ToLower(space)] {
					running = append(running, space)
				}
			}
			return running, nil
		},
		Factory: func(spaceID string) (*fetchplan.PlanReconciler, error) {
			// 已经建过就复用：对账协程退出又重新启动（暂停后恢复、空间移出又加回）时，
			// 云端操作表与各项缓存（读回、代码包解析、补采函数就绪）都接着用。
			if existing := reconcilers.Get(spaceID); existing != nil {
				return existing, nil
			}
			options, err := planOptions(spaceID)
			if err != nil {
				return nil, err
			}
			deploy, err := cfg.fetchPlanDeploy(spaceID)
			if err != nil {
				return nil, err
			}
			reconciler := &fetchplan.PlanReconciler{
				Preflight: calendarPreflight(spaceID),
				SpaceID:   spaceID, Options: options, Deploy: deploy,
				Groups: &fetchplan.GroupBuilder{
					Tasks: dbm.Tasks(), Symbols: source, ResolveSourceID: marketwiring.DefaultSourceID, ResolveSymbol: marketwiring.ResolveSymbol,
				},
				Store: dbm.FetchPlans(), Storage: registrar, Cloud: backend, Entry: cfg.scfPlanEntryEnvironment, Lateness: results,
				Metrics: metrics, Operations: operations,
				Workers:      dbm.StreamWorkers(),
				StreamOnline: func(ctx context.Context) (bool, error) { return stream.Online(ctx, spaceID) },
				// 进程启动不满一个心跳超时不按离线放行：重启后心跳表里的时间是旧的。
				StartedAt: collectorStartedAt, StreamTimeout: time.Duration(cfg.Stream.HeartbeatTimeoutSeconds) * time.Second,
				Exclusions: dbm.SubjectExclusions(),
			}
			if balance := cfg.SCFPlan.Spaces[strings.ToLower(spaceID)].EgressBalance; balance != nil {
				balancer, err := egressbalance.New(balance.config())
				if err != nil {
					return nil, fmt.Errorf("scf_plan.spaces[%s].egress_balance: %w", spaceID, err)
				}
				reconciler.Egress = balancer
			}
			reconcilers.Store(spaceID, reconciler)
			return reconciler, nil
		},
	}
	// 每分钟按各空间正在运行的策略算一次避让，首次接入的补历史（avoid=auto）据此避开策略收线时刻。
	// 没有在运行的策略（系统初始化）就不避让、全速补齐；查询失败保留上一次的结果（初始为不避让）。
	strategies := strategyrpc.New(process.gateway)
	if !process.launch(func() { refreshRunningAvoid(process.ctx, strategies, managed, backfiller) }) {
		return fmt.Errorf("collector runtime is closing")
	}
	// 恢复追赶的补采分块在下面这一轮里跑完，补完立刻请求推进一次生命周期，采集就不用等下一次周期刷新才自行放行。
	refresher := newLifecycleRefresher(life)
	if !process.launch(func() { refresher.Run(process.ctx) }) {
		return fmt.Errorf("collector runtime is closing")
	}
	backfills := newBackfillLoop(backfillLoopConfig{
		Spaces:       managed,
		ManualPaused: dbm.FetchPlans().PausedSpaces,
		AfterRun:     refresher.Soon,
		Stage: func() lifecycle.Stage {
			if life == nil {
				return lifecycle.StageRunning
			}
			return life.Stage()
		},
		Run: func(ctx context.Context, spaceID string) {
			// 先提交收市后的整天重取（只在“收市 + 延迟”的那一轮有事可做），紧接着的 Tick 就能认领它的分块；失败不挡住补采推进。
			if err := backfiller.RefetchAfterClose(ctx, spaceID); err != nil {
				log.WarnContextf(ctx, "collector close refetch failed space=%s: %v", spaceID, err)
			}
			// 新数据集的历史补齐：建记录、拼作业放在 Tick 之前，这一轮就能认领它的分块。
			if err := backfiller.SeedTick(ctx, spaceID); err != nil {
				log.WarnContextf(ctx, "collector history seed failed space=%s: %v", spaceID, err)
			}
			if err := backfiller.Tick(ctx, spaceID); err != nil {
				log.WarnContextf(ctx, "collector backfill tick failed space=%s: %v", spaceID, err)
				return
			}
			// 自动补采扫描要逐标的读取 Storage，耗时远超单轮预算：放到独立协程里跑，每个空间同一时间只跑一个。
			if _, running := autoScans.LoadOrStore(spaceID, struct{}{}); running {
				return
			}
			// 扫描活得比这一轮久：取消跟着进程，链路号跟着这一轮。
			traceID := tracecontext.FromContext(ctx)
			if !process.launch(func() {
				defer autoScans.Delete(spaceID)
				scanCtx, cancel := context.WithTimeout(tracecontext.Start(process.ctx, traceID), 15*time.Minute)
				defer cancel()
				if err := backfiller.AutoScan(scanCtx, spaceID); err != nil {
					log.WarnContextf(scanCtx, "collector auto backfill scan failed space=%s: %v", spaceID, err)
				}
			}) {
				autoScans.Delete(spaceID)
			}
		},
	})
	// 自动扫描建出作业后立刻唤醒补采循环去认领，与推送缺期立即补采同一个唤醒。
	backfiller.Wake = backfills.Wake
	// 推送采集某一期没提交成功（例如到存储机的链路一时超时）时立即补这一期，不等自动补采每 5 分钟的扫描。
	// 与补采循环同样的前提：模块没有暂停、空间没有手工暂停。
	stream.SetPeriodGapHandler(func(spaceID, datasetID, frequency string, period time.Time) {
		if collectionStopped(life) {
			return
		}
		process.launch(func() {
			ctx, cancel := context.WithTimeout(process.ctx, time.Minute)
			defer cancel()
			paused, err := dbm.FetchPlans().PausedSpaces(ctx)
			if err != nil || paused[strings.ToLower(spaceID)] {
				return
			}
			jobID, chunks, err := backfiller.SubmitPeriodGap(ctx, spaceID, datasetID, frequency, period)
			if err != nil {
				log.WarnContextf(ctx, "collector stream period gap backfill failed space=%s dataset=%s|%s period=%s: %v", spaceID, datasetID, frequency, period.Format(time.RFC3339), err)
				return
			}
			if jobID == "" {
				return
			}
			log.InfoContextf(ctx, "collector stream period gap backfill created space=%s dataset=%s|%s period=%s job=%s chunks=%d", spaceID, datasetID, frequency, period.Format(time.RFC3339), jobID, chunks)
			backfills.Wake()
		})
	})
	// 资金费复核发现晚公布更正后按受影响的已提交 K 线建强制补采作业，并立即唤醒补采循环认领。
	// 与补采循环、推送缺期同样的前提：模块没有暂停、空间没有手工暂停。
	stream.SetFundingFixHandler(newFundingFixHandler(life, dbm.FetchPlans(), process, backfiller, backfills.Wake))
	svc.SetFetchPlanControl(manager)
	svc.SetSourceIDResolver(marketwiring.DefaultSourceID)
	control.bind(dbm.FetchPlans(), backfiller, manager, managed, backfills.Wake)
	if !process.launch(func() { backfills.Run(process.ctx) }) {
		return fmt.Errorf("collector runtime is closing")
	}
	heartbeat := collectsvc.NewStreamHeartbeatAttention(dbm, time.Duration(cfg.Stream.HeartbeatTimeoutSeconds)*time.Second, attn)
	// 心跳中断由关注项判断：每 30 秒读库重算，心跳停了值也会变。
	if !process.launch(func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-process.ctx.Done():
				return
			case <-ticker.C:
				roundCtx := tracecontext.Start(process.ctx, "")
				if err := heartbeat.Refresh(roundCtx, control.managed(roundCtx)); err != nil {
					log.WarnContextf(roundCtx, "collector-stream 心跳关注项未刷新: %v", err)
				}
			}
		}
	}) {
		return fmt.Errorf("collector runtime is closing")
	}
	if !process.launch(func() { manager.Run(process.ctx) }) {
		return fmt.Errorf("collector runtime is closing")
	}
	if !process.launch(func() { runPackageCleanup(process.ctx, packages) }) {
		return fmt.Errorf("collector runtime is closing")
	}
	log.Infof("collector fetch plan reconciliation enabled spaces=%s", strings.Join(control.managed(process.ctx), ","))
	return nil
}

// routedFrequency 报告市场的路由文件里有没有这个周期的 K 线路由（数据源声明支持的周期）；没有路由文件的市场不限周期。
func routedFrequency(spaceID, frequency string) bool {
	route, found, err := marketfetch.LoadRoute(spaceID)
	if err != nil {
		log.Warnf("collector close refetch: 读 %s 路由失败：%v", spaceID, err)
		return false
	}
	if !found {
		return true
	}
	_, err = route.Kline(frequency)
	return err == nil
}

// calendarPreflight 检查空间所在市场的交易日历覆盖期：不足 60 天告警，不足 14 天或已过期则拒绝创建新计划
// （覆盖期之外无法判断哪些周期是交易桶）。连续交易的市场没有交易日历，总是通过。
func calendarPreflight(spaceID string) func(context.Context) error {
	return func(ctx context.Context) error {
		now := time.Now()
		if err := markets.CheckCalendarHorizon(spaceID, now, 14); err != nil {
			return fmt.Errorf("%s 交易日历覆盖期不足：%w", spaceID, err)
		}
		if err := markets.CheckCalendarHorizon(spaceID, now, 60); err != nil {
			log.WarnContextf(ctx, "%s 交易日历覆盖期快用完了：%v", spaceID, err)
		}
		return nil
	}
}

// cloudBackend 是对账器用到的云端能力：云函数操作加按包名取最新的可用代码包。
type cloudBackend struct {
	*cloud.TencentFunctions
	packages *cloud.Packages
}

func (b cloudBackend) LatestPackage(ctx context.Context, packageName string) (*cloud.Package, error) {
	return b.packages.Latest(ctx, packageName)
}

// packageCleanupInterval 是代码包清理的间隔：每个包名只留最新 3 个可用包，上传超过 6 小时仍没完成的删除。
const packageCleanupInterval = 24 * time.Hour

// runPackageCleanup 每天清理一次代码包（启动 10 分钟后第一次）。COS 删除可能较慢，不放进每分钟一轮的维护任务。
func runPackageCleanup(ctx context.Context, packages *cloud.Packages) {
	timer := time.NewTimer(10 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		roundCtx := tracecontext.Start(ctx, "")
		cleanupCtx, cancel := context.WithTimeout(roundCtx, 10*time.Minute)
		result, err := packages.Cleanup(cleanupCtx)
		cancel()
		switch {
		case err != nil:
			log.WarnContextf(roundCtx, "collector code package cleanup failed: %v", err)
		case len(result.Deleted) > 0 || len(result.Failed) > 0:
			log.InfoContextf(roundCtx, "collector code package cleanup deleted=%s failed=%s", strings.Join(result.Deleted, ","), strings.Join(result.Failed, "; "))
		}
		timer.Reset(packageCleanupInterval)
	}
}

type fundingFixSubmitter interface {
	SubmitFundingFixes(ctx context.Context, spaceID string, fixes []marketfetch.FundingFix) ([]string, error)
}

type pausedSpacesReader interface {
	PausedSpaces(ctx context.Context) (map[string]bool, error)
}

func newFundingFixHandler(life *lifecycle.Controller, plans pausedSpacesReader, process *Runtime, submitter fundingFixSubmitter, wake func()) func(string, []marketfetch.FundingFix) {
	return func(spaceID string, fixes []marketfetch.FundingFix) {
		if collectionStopped(life) || len(fixes) == 0 {
			return
		}
		process.launch(func() {
			ctx, cancel := context.WithTimeout(process.ctx, time.Minute)
			defer cancel()
			if plans != nil {
				paused, err := plans.PausedSpaces(ctx)
				if err != nil || paused[strings.ToLower(spaceID)] {
					return
				}
			}
			jobs, err := submitter.SubmitFundingFixes(ctx, spaceID, fixes)
			if err != nil {
				log.WarnContextf(ctx, "collector funding fix backfill failed space=%s fixes=%d: %v", spaceID, len(fixes), err)
			}
			if len(jobs) == 0 {
				return
			}
			log.InfoContextf(ctx, "collector funding fix backfill created space=%s jobs=%d", spaceID, len(jobs))
			if wake != nil {
				wake()
			}
		})
	}
}

// backfillExecutor 按任务的采集方式选补采执行端：选了云函数不支持的附加字段（资金费、持仓量与多空比）时固定走本地执行端
// （共享单一进程级限速器，避免多 SCF 实例打满交易所配额），其余按采集方式选择（scf 走补采函数，stream 与 local 调 collector-stream 里的本地执行端）。
// 任务已删除、只保留了数据的数据集查不到任务，按空间的默认采集方式（defaultIngest）选。
func backfillExecutor(tasks *store.TaskRepository, defaultIngest func(string) string) func(context.Context, string, string) (string, error) {
	return func(ctx context.Context, spaceID, datasetID string) (string, error) {
		listed, err := tasks.ListKline(ctx, spaceID, datasetID)
		if err != nil {
			return "", err
		}
		ingest := defaultIngest(spaceID)
		if len(listed) > 0 {
			if params, parseErr := domain.ParseCollectParams(listed[0].CollectParams, listed[0].DataType); parseErr == nil &&
				len(domain.SCFUnsupportedExtraFields(params.OutputFields)) > 0 {
				return marketfetch.PlanExecutorLocal, nil
			}
			ingest = listed[0].Ingest
		}
		if ingest == domain.IngestStreaming || ingest == domain.IngestLocal {
			return marketfetch.PlanExecutorLocal, nil
		}
		return marketfetch.PlanExecutorSCF, nil
	}
}

// activeSpaceIDs 返回 Storage 中处于启用状态的空间 ID（小写）；采集计划对账据此启停各空间的协程。
func activeSpaceIDs(ctx context.Context, storage *storageio.Client) (map[string]struct{}, error) {
	active := map[string]struct{}{}
	for page := uint32(1); ; page++ {
		rsp, err := storage.ListSpaces(ctx, &storagepb.ListSpacesReq{Status: "active", Page: &storagepb.Page{Page: page, Size: 200}})
		if err != nil {
			return nil, err
		}
		if rsp.GetRetInfo().GetCode() != storagepb.ErrorCode_SUCCESS {
			return nil, fmt.Errorf("list spaces: %s", rsp.GetRetInfo().GetMsg())
		}
		for _, space := range rsp.GetSpaces() {
			active[strings.ToLower(space.GetSpaceId())] = struct{}{}
		}
		if !rsp.GetPageResult().GetHasMore() {
			return active, nil
		}
	}
}

// refreshRunningAvoid 每分钟刷新一次补历史的避让，直到进程退出。
func refreshRunningAvoid(ctx context.Context, strategies *strategyrpc.Client, managed func(context.Context) ([]string, error), backfiller *klinecheck.Backfiller) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	last := ""
	for {
		roundCtx := tracecontext.Start(ctx, "")
		spaces, err := managed(roundCtx)
		if err == nil {
			callCtx, cancel := context.WithTimeout(roundCtx, 30*time.Second)
			var spec avoidwindow.Spec
			spec, err = strategies.RunningAvoid(callCtx, spaces, time.Now())
			cancel()
			if err == nil {
				backfiller.SetRunningAvoid(spec)
				if spec.String() != last {
					log.InfoContextf(roundCtx, "collector backfill running strategy avoid=%s", spec.String())
					last = spec.String()
				}
			}
		}
		if err != nil && ctx.Err() == nil {
			log.WarnContextf(roundCtx, "collector backfill running strategy avoid refresh failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
