package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/gapledger"
	"github.com/mooyang-code/moox/modules/factor/internal/localdata"
	"github.com/mooyang-code/moox/modules/factor/internal/memadmit"
	"github.com/mooyang-code/moox/modules/factor/internal/observability"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/pipeline"
	"github.com/mooyang-code/moox/modules/factor/internal/recalcexec"
	"github.com/mooyang-code/moox/modules/factor/internal/seriesstore"
	"github.com/mooyang-code/moox/modules/factor/internal/setlock"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/mooyang-code/moox/modules/factor/internal/trigger/eventconsumer"
	"github.com/mooyang-code/moox/modules/factor/internal/watermark"
	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/healthz"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"trpc.group/trpc-go/trpc-go/log"
	"trpc.group/trpc-go/trpc-go/server"
)

const healthService = "trpc.moox.factor.Health"

// Runtime owns moox-factor-engine's long-lived resources.
type Runtime struct {
	cfg      *Config
	identity domain.EngineIdentity
	gateway  *gatewayclient.Client
	// storage 是包装了换算边界的 Storage 客户端：引擎内部只见到轴上时间。
	storage  *storageio.Axis
	manager  *ManagerClient
	params   *paramSelector
	catalog  *CatalogCache
	pipeline *pipeline.Runner
	runner   *measuredRunner
	runs     *runTracker
	monitor  *Health
	metrics  *observability.Metrics
	locks    *setlock.Locks
	gap      *gapledger.Ledger
	// continuity 维护各任务的连续水位；advanceKick 唤醒追赶循环、kickGap 唤醒跳过恢复（收到 K 线补写事件时）。
	continuity  *eventconsumer.Continuity
	watermarks  *watermark.Store
	advanceKick chan string
	kickGap     func()
	// appCtx 是引擎运行期的上下文；catchups 记录恢复追赶中各任务的本地数据同步进展。
	appCtx   context.Context
	catchups catchupTracker
	filled   *filledPeriods
	lease    *leaseState
	syncer   *catalogSyncer
	preload  *preloader
	series   *seriesstore.Store
	data     *localdata.Data
	// sources 判断数据源当前能不能计算，运行时就是本地数据层 data。
	sources  sourceGate
	admit    *memadmit.Admitter
	health   *healthz.State
	life     *lifecycle.Controller
	checks   taskChecks
	writes   *inflight
	pauseSig pauseSignal
	udf      *udfModules
	replays  *replayManager

	// reconcileMu serializes consumer start/stop; consumerMu only guards the
	// pointer so status and health reads never wait on EventBus I/O.
	reconcileMu sync.Mutex
	consumerMu  sync.Mutex
	consumer    *eventconsumer.Consumer

	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
	err    error
}

// Initialize assembles the engine and starts its loops. It returns after the
// first catalog sync attempt: with neither a synced nor a saved catalog the
// engine stays not ready and keeps syncing in the background.
func Initialize(ctx context.Context, s *server.Server, cfg *Config, version string) (_ *Runtime, err error) {
	if ctx == nil || s == nil || cfg == nil {
		return nil, errors.New("factor engine context, server and config are required")
	}
	for _, name := range []string{healthService, engineControlService} {
		if s.Service(name) == nil {
			return nil, fmt.Errorf("factor engine service %q is required", name)
		}
	}
	bootID, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	r := &Runtime{
		writes: newInflight(), cfg: cfg, identity: domain.EngineIdentity{EngineID: cfg.Engine.ID, BootID: bootID, Version: version},
		runs: newRunTracker(), monitor: NewHealth(cfg.Pipeline.PeriodBudgetMax), locks: setlock.New(),
		lease: &leaseState{}, health: healthz.NewState("factor-engine", cfg.Engine.ID, version, ""),
	}
	appCtx, cancel := context.WithCancel(ctx)
	r.appCtx = appCtx
	r.cancel = cancel
	defer func() {
		if err != nil {
			err = errors.Join(err, r.Close())
		}
	}()

	if r.gateway, err = cfg.OpenGateway(); err != nil {
		return nil, err
	}
	r.storage = newStorageClient(r.gateway)
	if r.manager, err = NewManagerClient(r.gateway, cfg.Manager.Timeout, r.identity); err != nil {
		return nil, err
	}
	if r.catalog, err = NewCatalogCache(cfg.CatalogSync.StateFile); err != nil {
		return nil, err
	}
	if loaded, loadErr := r.catalog.Load(); loadErr != nil {
		log.ErrorContextf(ctx, "factor_engine_catalog_load_failed error=%v", loadErr)
	} else if loaded {
		log.InfoContextf(ctx, "factor_engine_catalog_loaded hash=%s", r.catalog.Status().Hash)
	}
	if r.metrics, err = observability.NewMetrics(prometheus.DefaultRegisterer); err != nil {
		return nil, fmt.Errorf("register factor pipeline metrics: %w", err)
	}
	// 引擎内部全部在交易序号时间轴上计算：轴本身是连续的，周期数学一律用 Continuous，真实时间只在边界上换算。
	clock := periodclock.Continuous{}
	// 本地时序存储与内存窗口（设计第 3、4 节）：窗口与块缓存是常驻内存，先从进程预算里扣除，计算再向准入器预留。
	r.admit = memadmit.New(int64(cfg.Memory.TotalBudget))
	r.admit.SetResident("seriesstore_block_cache", int64(cfg.SeriesStore.BlockCache))
	// 自定义算子（wasm UDF）：模块存储与宿主；实例的常驻内存经准入器登记并受预算约束。
	if r.udf, err = newUDFModules(appCtx, cfg.UDF, cfg.Compute.Workers, r.admit, r.manager.GetUdfModule); err != nil {
		return nil, fmt.Errorf("create udf modules: %w", err)
	}
	r.udf.reclaim = r.reclaimModules
	r.udf.Host().SetObserver(r.observeUDF)
	// 打开本地状态前先核对或写入数据格式文件：已有旧格式数据时拒绝启动，不触碰旧状态文件。
	if err := recordFactorEngineFormat(cfg.SeriesStore.Dir, factorEngineHasData(cfg)); err != nil {
		return nil, fmt.Errorf("核对或写入因子引擎数据格式文件失败：%w", err)
	}
	if r.series, err = seriesstore.Open(seriesstore.Options{Dir: cfg.SeriesStore.Dir, BlockCacheBytes: int64(cfg.SeriesStore.BlockCache)}); err != nil {
		return nil, fmt.Errorf("open factor series store: %w", err)
	}
	synced := &syncedScope{}
	r.data = localdata.New(localdata.Config{
		Synced: synced.Subjects,
		Store:  r.series, Storage: r.storage, Admit: r.admit,
		Workers: cfg.Sync.Workers, BatchSubjects: cfg.Sync.BatchSubjects, Headroom: cfg.Window.Headroom, WindowMax: int64(cfg.Window.MaxMemory),
		Lookback: func(src seriesstore.Source) int { return cfg.Window.LookbackFor(src.SpaceID, src.DatasetID, src.Freq) },
	})
	r.sources = r.data
	pipelineConfig := pipeline.Config{
		WriteBatchRows: cfg.Pipeline.WriteBatchRows, WriteRetryBackoff: 300 * time.Millisecond,
		ComputeWorkers: cfg.Compute.Workers, MaxMemory: int64(cfg.Compute.MaxMemory),
		OnCompileError:  func(taskID, factorID string) { r.metrics.CompileErrors.WithLabelValues(taskID, factorID).Inc() },
		MemoryAdmission: r.admit, AdmissionTimeout: cfg.Pipeline.PeriodBudgetMax, UDF: r.udf.Host(),
	}
	// 跳过账本与恢复始终开启：预热中、数据取不到而跳过的周期都靠它补算。
	ledger, expired, err := gapledger.Open(cfg.Gap.LedgerDir, time.Now, cfg.Gap.GiveUpAfter)
	if err != nil {
		return nil, fmt.Errorf("open factor gap ledger: %w", err)
	}
	r.gap = ledger
	logExpired(expired, cfg.Gap.GiveUpAfter)
	r.metrics.GapGaveUp.Add(float64(len(expired)))
	log.InfoContextf(ctx, "factor_gap_ledger_opened dir=%s pending=%d ignored_lines=%d expired=%d", cfg.Gap.LedgerDir, ledger.PendingCount(), ledger.Ignored(), len(expired))
	// 记入预热中跳过的项、或者一批预热完成时唤醒跳过恢复：任务预热已就绪时这些项不用再等 Settle。
	gapKick := make(chan struct{}, 1)
	kickGap := func() {
		select {
		case gapKick <- struct{}{}:
		default:
		}
	}
	pipelineConfig.GapSink = warmingKickSink{GapSink: ledger, kick: kickGap, pending: new(atomic.Bool)}
	watermarks, err := watermark.Open(cfg.Watermark.StateFile)
	if err != nil {
		return nil, fmt.Errorf("open factor watermarks: %w", err)
	}
	r.watermarks = watermarks
	if r.continuity, err = eventconsumer.NewContinuity(eventconsumer.ContinuityConfig{
		Store: watermarks, Local: r.data, MaxMissingRatio: cfg.Watermark.MaxMissingRatio, SetRatios: cfg.Watermark.SetRatios, MaxPeriods: cfg.Watermark.MaxPeriods,
	}); err != nil {
		return nil, err
	}
	if r.params, err = newParamSelector(r.manager, cfg.Params.CacheFile, cfg.Params.FetchTimeout); err != nil {
		return nil, err
	}
	r.params.onStale = func(taskID, reason string) { r.metrics.ParamStale.WithLabelValues(taskID, reason).Inc() }
	r.advanceKick, r.filled = make(chan string, 64), newFilledPeriods(time.Now)
	r.kickGap = kickGap
	base := pipeline.NewRunner(&observedStore{Store: r.storage, health: r.monitor}, r.data, clock, pipelineConfig)
	r.pipeline = base
	r.runner = &measuredRunner{inner: base, metrics: r.metrics, health: r.monitor, runs: r.runs}
	r.preload = r.newGatedPreloader(r.storage, r.data, func(string) { kickGap() })
	r.preload.onSubjects = synced.Update
	r.preload.onSeedReleased = r.clearSeedPending
	if r.life, err = r.newLifecycle(); err != nil {
		return nil, fmt.Errorf("open factor lifecycle: %w", err)
	}

	r.syncer = &catalogSyncer{
		client: r.manager, cache: r.catalog, interval: cfg.CatalogSync.Interval, offset: cfg.CatalogSync.Offset,
		onChange: r.reconcileConsumer, now: time.Now, kick: make(chan struct{}, 1),
		prepare: r.prepareSnapshot, applied: r.onCatalogApplied,
	}
	beat := &heartbeater{
		client: r.manager, lease: r.lease, status: r.engineStatus, interval: cfg.Engine.HeartbeatInterval,
		onChange: r.reconcileConsumer, now: time.Now, wake: make(chan struct{}, 1),
	}
	// 每算完一期立刻补发心跳：因子管理服务据此马上更新数据集指标并补报，Monitor 约 1 秒内看到这一期的完成时刻。
	r.runs.setOnRecord(beat.Wake)
	// Heartbeat before the first catalog sync: the sync's onChange reconciles
	// the consumer, and an engine that does not hold the lease must learn so
	// before that, or it briefly consumes periods beside the lease holder.
	beatCtx, cancelBeat := context.WithTimeout(appCtx, cfg.Manager.Timeout)
	_ = beat.BeatOnce(beatCtx)
	cancelBeat()
	syncCtx, cancelSync := context.WithTimeout(appCtx, cfg.Manager.Timeout)
	_ = r.syncer.SyncOnce(syncCtx)
	cancelSync()
	r.reconcileConsumer(appCtx)

	executor := recalcexec.NewExecutor(r.runner,
		recalcexec.WithChunkPeriods(cfg.Recalc.ChunkPeriods), recalcexec.WithLocks(r.locks),
		recalcexec.WithWatermark(committedThrough{r.continuity}.CommittedThrough),
		recalcexec.WithMemoryBudget(int64(cfg.Compute.MaxMemory)),
		recalcexec.WithWriteScope(func(ctx context.Context, taskID string) (func(), bool) { return r.beginWrite(ctx, taskID, true, true) }),
		recalcexec.WithPauseSignal(r.pauseSig.signal),
		recalcexec.WithParamReader(recalcexec.NewStorageParamReader(r.storage)), recalcexec.WithHistory(r.data))
	recalc := &recalcLoop{client: r.manager, executor: executor, source: r.storage, active: r.active, poll: cfg.Recalc.PollInterval,
		prepare: r.prepareJobModules, pullAllowed: r.pullAllowed, moduleOpen: r.moduleRunning, pulling: func() func() { return r.writes.enter("") },
		preloaded: r.preload.Ready,
		history: func(ctx context.Context, set domain.EngineTask, subjects []string, bars int) error {
			_, err := r.data.BackfillTask(ctx, set, subjects, bars, nil)
			return err
		},
		catchUp: r.data.CatchUp}
	filler := &gapFiller{
		ledger: r.gap, sets: r.catalog, source: r.storage, exec: executor, universe: r.storage, clock: clock,
		active: r.active, cfg: cfg.Gap, now: time.Now, onGaveUp: func(n int) { r.metrics.GapGaveUp.Add(float64(n)) },
		kick: gapKick, warmup: r.pipeline.WarmupStatuses, filled: r.filled.covers,
		// 补齐的最新一期记入运行摘要（并立刻补发心跳）：预热中跳过的那一期补算后，因子管理服务马上把它记为完成。
		onRepaired: func(taskID string, period RepairedPeriod) {
			if r.runs.repair(taskID, period, time.Now()) {
				log.Infof("factor_period_repaired task_id=%s period_time=%s", taskID, r.formatTaskPeriod(taskID, period.Period))
			}
		},
	}
	follower := &seriesFollower{
		data: r.data, sets: r.catalog, source: r.storage, exec: executor, periods: committedThrough{r.continuity},
		active: r.active, interval: cfg.Sync.FollowInterval, chunk: cfg.Recalc.ChunkPeriods, now: time.Now,
		onGapped: func(seriesstore.Source) { r.metrics.SeriesChangeGaps.Inc() }, blocked: map[seriesstore.Source]bool{},
	}

	r.goRun(appCtx, r.loadModulesAtStart)
	r.goRun(appCtx, filler.Run)
	r.goRun(appCtx, r.runCatchup)
	r.goRun(appCtx, r.syncer.Run)
	r.goRun(appCtx, beat.Run)
	r.goRun(appCtx, recalc.Run)
	r.goRun(appCtx, r.superviseConsumer)
	r.goRun(appCtx, r.reportMetrics)
	r.goRun(appCtx, r.preload.Run)
	r.goRun(appCtx, follower.Run)
	r.replays = newReplayManager(ReplayDeps{
		Sets: r.catalog, Source: r.storage, Store: r.series, Runner: r.pipeline, Admit: r.admit,
		ComputeReserve: int64(cfg.Compute.MaxMemory),
		Pin:            r.pinTaskModules, Synced: synced.Subjects,
	})
	r.goRun(appCtx, r.replays.Run)
	r.goRun(appCtx, func(ctx context.Context) { r.life.Run(ctx, cfg.Lifecycle.Interval) })
	r.goRun(appCtx, func(ctx context.Context) { r.runTaskChecks(ctx, cfg.Lifecycle.Interval) })

	r.health.SnapshotFunc = r.healthSnapshot
	if err := healthz.RegisterNoProtocolServiceMux(s.Service(healthService), healthz.StandardMux(r.health.Snapshot, promhttp.Handler())); err != nil {
		return nil, fmt.Errorf("register factor engine health service: %w", err)
	}
	factorpb.RegisterEngineControlService(s.Service(engineControlService), r.controlService())
	r.health.SetReady(true)
	log.InfoContextf(ctx, "factor_engine_started engine_id=%s boot_id=%s catalog_loaded=%t lease_conflict=%t",
		r.identity.EngineID, bootID, r.catalog.Loaded(), r.lease.Conflict())
	return r, nil
}

// active reports whether this engine may compute: it has a catalog and no
// other engine holds the lease.
func (r *Runtime) active() bool { return r.catalog.Loaded() && !r.lease.Conflict() }

// factorEngineHasData 报告因子引擎数据目录是否已有持久化本地状态（与部署预检同口径：不含可重拉的 catalog.json 与 udf/）。
func factorEngineHasData(cfg *Config) bool {
	if cfg == nil {
		return false
	}
	paths := []string{
		cfg.Watermark.StateFile,
		cfg.Params.CacheFile,
		cfg.Lifecycle.StateFile,
	}
	if dir := strings.TrimSpace(cfg.SeriesStore.Dir); dir != "" {
		paths = append(paths, filepath.Join(dir, "CURRENT"))
	}
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return true
		}
	}
	return dataformat.DirHasEntries(cfg.Gap.LedgerDir)
}

func recordFactorEngineFormat(seriesStoreDir string, hadData bool) error {
	if strings.TrimSpace(seriesStoreDir) == "" {
		return nil
	}
	rec, err := dataformat.Build("factor-engine", map[string]string{
		dataformat.PartFactorEngineState: strconv.Itoa(dataformat.FactorEngineStateVersion),
		dataformat.PartLifecycle:         strconv.Itoa(dataformat.LifecycleStateVersion),
	})
	if err != nil {
		return err
	}
	return dataformat.VerifyOrWriteDir(filepath.Dir(seriesStoreDir), rec, hadData)
}

// onCatalogApplied 在每次目录同步成功（含 NotModified）后执行：先清理已删除任务的本地状态，再回收不再引用的自定义算子模块。
func (r *Runtime) onCatalogApplied() {
	r.reconcileDeletedTasks()
	r.retainModules()
}

// reconcileDeletedTasks 按管理端权威的现存任务列表（含停用任务）清理已删除任务的本地落盘与内存状态：
//   - localdata：释放已离开启用目录的任务登记，不误删仍被其他活跃任务共享的源数据集；
//   - watermark（watermarks.json）与 continuity 缺席表：删除已删任务的连续水位并落盘；
//   - gapledger：立即将已删任务的全部待恢复项记为 cancelled（task_deleted）并落盘；
//   - param_cache.json、runTracker、filledPeriods、catchups、checks：清理已删任务的残留状态。
//
// 仅停用但未删除的任务仍在 existingTaskIDs 中，因此保留其 watermark 与参数缓存，仅释放 localdata 内存窗口。
func (r *Runtime) reconcileDeletedTasks() {
	if r.catalog == nil {
		return
	}
	if r.preload != nil {
		r.preload.releaseGone()
	}
	enabledIDs := r.catalog.TaskIDs()
	activeSet := make(map[string]struct{}, len(enabledIDs))
	for _, id := range enabledIDs {
		activeSet[id] = struct{}{}
	}
	if r.data != nil {
		if dropped := r.data.RetainTasks(activeSet); len(dropped) > 0 {
			log.Infof("factor_localdata_sources_released sources=%v", dropped)
		}
	}
	r.checks.keep(enabledIDs)

	existingIDs, hasExisting := r.catalog.ExistingTaskIDs()
	if !hasExisting {
		return
	}
	keep := make(map[string]struct{}, len(existingIDs))
	for _, id := range existingIDs {
		keep[id] = struct{}{}
	}

	deleted := map[string]struct{}{}
	if r.watermarks != nil {
		for _, state := range r.watermarks.All() {
			if _, ok := keep[state.TaskID]; !ok {
				deleted[state.TaskID] = struct{}{}
			}
		}
	}
	if r.gap != nil {
		for _, entry := range r.gap.Pending() {
			if _, ok := keep[entry.Set]; !ok {
				deleted[entry.Set] = struct{}{}
			}
		}
	}
	deletedIDs := make([]string, 0, len(deleted))
	for id := range deleted {
		deletedIDs = append(deletedIDs, id)
	}
	sort.Strings(deletedIDs)

	for _, taskID := range deletedIDs {
		r.cleanupDeletedTask(taskID)
	}
	if r.continuity != nil {
		if _, err := r.continuity.RetainTasks(keep); err != nil {
			log.Warnf("factor_deleted_task_watermark_prune_failed error=%v", err)
		}
	} else if r.watermarks != nil {
		if _, err := r.watermarks.Retain(keep); err != nil {
			log.Warnf("factor_deleted_task_watermark_prune_failed error=%v", err)
		}
	}
	if r.params != nil {
		if removed, err := r.params.RetainTasks(keep); err != nil {
			log.Warnf("factor_deleted_task_param_cache_prune_failed error=%v", err)
		} else if len(removed) > 0 {
			log.Infof("factor_deleted_task_param_cache_cleaned tasks=%v", removed)
		}
	}
	if r.runs != nil {
		r.runs.retain(keep)
	}
	if r.filled != nil {
		r.filled.retain(keep)
	}
	r.catchups.retain(keep)
}

func (r *Runtime) cleanupDeletedTask(taskID string) {
	if r.locks != nil {
		unlock := r.locks.Lock(taskID)
		defer unlock()
	}
	// 加锁后复核一次目录，防止并发同步刚把同名任务重新加回。
	if existing, ok := r.catalog.ExistingTaskIDs(); ok {
		for _, id := range existing {
			if id == taskID {
				return
			}
		}
	}
	var wmDeleted bool
	if r.continuity != nil {
		var err error
		if wmDeleted, err = r.continuity.DeleteTask(taskID); err != nil {
			log.Warnf("factor_deleted_task_watermark_cleanup_failed task_id=%s error=%v", taskID, err)
		}
	} else if r.watermarks != nil {
		var err error
		if wmDeleted, err = r.watermarks.Delete(taskID); err != nil {
			log.Warnf("factor_deleted_task_watermark_cleanup_failed task_id=%s error=%v", taskID, err)
		}
	}
	var gapCancelled int
	if r.gap != nil {
		var err error
		if gapCancelled, err = r.gap.CancelTask(taskID, "task_deleted"); err != nil {
			log.Warnf("factor_deleted_task_gapledger_cleanup_failed task_id=%s error=%v", taskID, err)
		}
	}
	if wmDeleted || gapCancelled > 0 {
		log.Infof("factor_deleted_task_cleaned task_id=%s watermark_deleted=%t gap_cancelled=%d", taskID, wmDeleted, gapCancelled)
	}
}

// reconcileConsumer starts the period consumer when the engine becomes active,
// stops it on a lease conflict and refreshes its set filters otherwise. While
// active it also kicks the preloader, so a new lease holder or a newly enabled
// set starts loading its window before its first live period.
// reconcileConsumer 按引擎是否在运行启停事件消费者。ctx 只用来写日志（带调用方那一轮的追踪号）：
// 新建的消费者活得比这一轮久，仍用长期上下文。
func (r *Runtime) reconcileConsumer(ctx context.Context) {
	r.reconcileMu.Lock()
	defer r.reconcileMu.Unlock()
	if r.active() {
		r.preload.Kick()
	}
	current := r.currentConsumer()
	switch {
	case r.active() && current == nil:
		consumer, err := eventconsumer.NewConsumer(context.Background(), eventconsumer.ConsumerConfig{
			URLs: r.cfg.EventBus.URLs, CredentialFile: r.cfg.EventBus.CredentialFile,
			FetchMaxWait: r.cfg.EventBus.FetchMaxWait, PeriodBudgetMin: r.cfg.Pipeline.PeriodBudgetMin,
			PeriodBudgetMax: r.cfg.Pipeline.PeriodBudgetMax, Continuity: r.continuity,
			OnBackfilled: r.onBackfilled,
			// 模块在运行、任务还没就绪（窗口载入中、检查未通过）时到达的周期只记追赶目标（算过的任务）；暂停期间不记。
			NoteWhenClosed: func(string) bool { return r.moduleRunning() },
			Begin: func(ctx context.Context, taskID string, live bool) (func(), bool) {
				return r.beginWrite(ctx, taskID, true, !live)
			},
			Params: r.params,
		}, r.catalog, &observedStore{Store: r.storage, health: r.monitor}, r.runner, r.locks)
		if err != nil {
			log.ErrorContextf(ctx, "factor_engine_consumer_start_failed error=%v", err)
			return
		}
		r.setConsumer(consumer)
		log.InfoContextf(ctx, "factor_engine_consumer_started filters=%v", consumer.CurrentFilterSubjects())
	case !r.active() && current != nil:
		r.setConsumer(nil)
		if err := current.Close(); err != nil {
			log.ErrorContextf(ctx, "factor_engine_consumer_stop_failed error=%v", err)
		}
		log.WarnContextf(ctx, "factor_engine_consumer_stopped lease_conflict=%t", r.lease.Conflict())
	case current != nil:
		current.SetsChanged()
	}
}

// superviseConsumer retries a consumer start that failed (EventBus down). 每次重试是一轮，各有一个追踪号。
func (r *Runtime) superviseConsumer(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if r.currentConsumer() == nil && r.active() {
				r.reconcileConsumer(tracecontext.Start(ctx, ""))
			}
		}
	}
}

func (r *Runtime) setConsumer(consumer *eventconsumer.Consumer) {
	r.consumerMu.Lock()
	r.consumer = consumer
	r.consumerMu.Unlock()
}

func (r *Runtime) currentConsumer() *eventconsumer.Consumer {
	r.consumerMu.Lock()
	defer r.consumerMu.Unlock()
	return r.consumer
}

func (r *Runtime) engineStatus() domain.EngineStatus {
	catalog := r.catalog.Status()
	status := domain.EngineStatus{
		ComputeWorkers: int32(r.cfg.Compute.Workers), ExprVersion: factorexpr.ExprVersion, RecentRuns: r.runs.all(time.Now()),
		CatalogHash: catalog.Hash, CatalogSyncedAt: catalog.SyncedAt,
	}
	if consumer := r.currentConsumer(); consumer != nil {
		status.ConsumerRunning = consumer.Ready()
		for _, runner := range consumer.RunnerStatuses() {
			status.Runners = append(status.Runners, domain.RunnerStatus{TaskID: runner.TaskID, Queued: int32(runner.Queued), Active: runner.Active})
		}
	}
	status.Runners = withWarmup(status.Runners, r.catalog.TaskIDs(), r.pipeline.WarmupStatuses())
	r.markRunners(status.Runners)
	status.Lifecycle = r.lifecycleStatus()
	// 引擎不经 packages/report 上报：就绪判断（与 /readyz 同一个）随心跳交给 factor-mgr 代报。
	status.Ready, status.NotReadyReason = healthz.Readiness(r.healthSnapshot)(context.Background())
	if r.udf != nil {
		status.UDFModules = r.udf.Status()
	}
	if r.continuity != nil {
		for _, state := range r.continuity.States() {
			// 心跳是引擎对外接口：水位里的周期换回真实时间（BlockedSince 本来就是真实时刻）。
			axis, err := periodclock.AxisFor(state.SpaceID, state.Freq)
			if err != nil {
				continue
			}
			status.Watermarks = append(status.Watermarks, domain.SetWatermark{TaskID: state.TaskID, CommittedThrough: realPeriod(axis, state.CommittedThrough),
				Target: realPeriod(axis, state.Target), BlockedSince: state.BlockedSince, BlockedPeriod: realPeriod(axis, state.BlockedPeriod), BlockedReason: state.BlockedReason})
		}
	}
	return status
}

func (r *Runtime) reportMetrics(ctx context.Context) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	knownTasks := make(map[string]struct{})
	var gapSkipped int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.reportGapMetrics(&gapSkipped)
			r.reportUDFMetrics()
			currentTasks := make(map[string]struct{})
			if consumer := r.currentConsumer(); consumer != nil {
				for _, runner := range consumer.RunnerStatuses() {
					currentTasks[runner.TaskID] = struct{}{}
					r.metrics.RunnerBacklog.WithLabelValues(runner.TaskID).Set(float64(runner.Queued))
				}
			}
			for taskID := range knownTasks {
				if _, ok := currentTasks[taskID]; !ok {
					r.metrics.RunnerBacklog.WithLabelValues(taskID).Set(0)
				}
			}
			knownTasks = currentTasks
		}
	}
}

// reportGapMetrics 把账本的待恢复数、累计跳过数与写盘状态同步到指标。
func (r *Runtime) reportGapMetrics(lastSkipped *int64) {
	r.metrics.GapPending.Set(float64(r.gap.PendingCount()))
	if total := r.gap.SkippedTotal(); total > *lastSkipped {
		r.metrics.GapSkipped.Add(float64(total - *lastSkipped))
		*lastSkipped = total
	}
	degraded := 0.0
	if r.gap.Degraded() {
		degraded = 1
	}
	r.metrics.GapLedgerDegraded.Set(degraded)
}

func (r *Runtime) healthSnapshot(context.Context) healthz.Response {
	catalog := r.catalog.Status()
	lease := r.lease.snapshot()
	consumer := r.currentConsumer()
	consumerReady := consumer != nil && consumer.Ready()
	r.monitor.SetDependency("catalog", catalog.Loaded)
	r.monitor.SetDependency("eventbus", consumerReady)
	r.monitor.SetDependency("lease", !lease.Conflict)
	// 账本写盘失败：账本可能不完整，健康检查降级（周期推进不受影响）。
	r.monitor.SetDependency("gap_ledger", !r.gap.Degraded())
	check := r.monitor.Check(time.Now())
	state := "ok"
	if !check.Healthy {
		state = "error"
	}
	details := map[string]any{
		"reasons": check.Reasons, "engine_id": r.identity.EngineID, "boot_id": r.identity.BootID,
		"catalog_hash": catalog.Hash, "catalog_tasks": catalog.Sets, "consumer_ready": consumerReady,
		"lease_conflict": lease.Conflict,
	}
	details["gap_pending"] = r.gap.PendingCount()
	details["gap_ledger_degraded"] = r.gap.Degraded()
	if !catalog.SyncedAt.IsZero() {
		details["catalog_synced_at"] = catalog.SyncedAt.Format(time.RFC3339)
	}
	if !catalog.SyncErrorSince.IsZero() {
		details["catalog_sync_failing_since"] = catalog.SyncErrorSince.Format(time.RFC3339)
		details["catalog_sync_error"] = catalog.SyncError
	}
	if !lease.LastOK.IsZero() {
		details["last_heartbeat_ok_at"] = lease.LastOK.Format(time.RFC3339)
	}
	if lease.LastError != "" {
		details["heartbeat_error"] = lease.LastError
	}
	return healthz.Response{Module: "factor-engine", Ready: check.Healthy, Status: state, Reason: strings.Join(check.Reasons, "；"), Time: time.Now().UTC(), Details: details}
}

func (r *Runtime) goRun(ctx context.Context, run func(context.Context)) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		run(ctx)
	}()
}

func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}
	r.once.Do(func() {
		if r.health != nil {
			r.health.SetReady(false)
		}
		if r.cancel != nil {
			r.cancel()
		}
		r.wg.Wait()
		if r.udf != nil {
			r.err = errors.Join(r.err, r.udf.Close(context.Background()))
		}
		r.reconcileMu.Lock()
		if consumer := r.currentConsumer(); consumer != nil {
			r.setConsumer(nil)
			r.err = errors.Join(r.err, consumer.Close())
		}
		r.reconcileMu.Unlock()
		if r.gap != nil {
			r.err = errors.Join(r.err, r.gap.Close())
		}
		if r.data != nil {
			r.data.Drain() // 热路径的后台落盘要写完，再关闭本地存储
		}
		if r.series != nil {
			r.err = errors.Join(r.err, r.series.Close())
		}
		if r.gateway != nil {
			r.err = errors.Join(r.err, r.gateway.Close())
		}
	})
	return r.err
}

// formatTaskPeriod 把任务的轴上周期格式化成真实时间（日志用）。
func (r *Runtime) formatTaskPeriod(taskID string, period time.Time) string {
	set, _ := r.catalog.SetByID(taskID)
	return periodclock.FormatPeriod(set.Set.SpaceID, set.Set.Freq, period)
}

// realPeriod 把轴上周期换回真实时间；零值保持零值，换不回时也给零值（只用于对外上报）。
func realPeriod(axis periodclock.Axis, period time.Time) time.Time {
	if period.IsZero() {
		return time.Time{}
	}
	at, err := axis.FromAxis(period)
	if err != nil {
		return time.Time{}
	}
	return at
}

// newStorageClient 返回包装了换算边界的 Storage 客户端（引擎与离线维护命令共用）。
func newStorageClient(gateway gatewayclient.Invoker) *storageio.Axis {
	return storageio.NewAxis(storageio.NewGatewayClient(gateway))
}

func randomHex(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate random id: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// withWarmup 给每个启用因子任务的 runner 补上预热状态。只上报目录里启用的因子任务：
// 消费者订阅的是整个采集周期事件族，任何数据集（例如还没有建因子任务的 1h K 线）的事件都会让处理器按
// “数据集+频率”建一条 runner，再去查有没有启用的因子任务；没有因子任务的 runner 不是计算任务，不能上报，
// 否则它们会被标成 warming，永远等不到首个周期。
// 目录里的因子任务自引擎启动以来还没有周期到达，说明还没有载入任何数据，同样是 warming。
func withWarmup(runners []domain.RunnerStatus, setIDs []string, warmups []pipeline.WarmupStatus) []domain.RunnerStatus {
	byTask := make(map[string]pipeline.WarmupStatus, len(warmups))
	for _, warmup := range warmups {
		byTask[warmup.TaskID] = warmup
	}
	enabled := make(map[string]struct{}, len(setIDs))
	for _, taskID := range setIDs {
		enabled[taskID] = struct{}{}
	}
	kept := make([]domain.RunnerStatus, 0, len(enabled))
	index := make(map[string]int, len(enabled))
	for _, runner := range runners {
		if _, ok := enabled[runner.TaskID]; !ok {
			continue
		}
		index[runner.TaskID] = len(kept)
		kept = append(kept, runner)
	}
	for _, taskID := range setIDs {
		if _, ok := index[taskID]; !ok {
			index[taskID] = len(kept)
			kept = append(kept, domain.RunnerStatus{TaskID: taskID})
		}
	}
	for taskID, i := range index {
		warmup, ok := byTask[taskID]
		if !ok {
			kept[i].WarmupState = pipeline.WarmupWarming
			continue
		}
		kept[i].WarmupState = warmup.State
		kept[i].WarmSubjects = int32(warmup.WarmSubjects)
		kept[i].ExpectedSubjects = int32(warmup.ExpectedSubjects)
	}
	return kept
}

// committedThrough 把连续水位适配成失效重算需要的「已经算过的最后一期」。
type committedThrough struct{ c *eventconsumer.Continuity }

func (c committedThrough) CommittedThrough(taskID string) (time.Time, bool) {
	for _, state := range c.c.States() {
		if state.TaskID == taskID && !state.CommittedThrough.IsZero() {
			return state.CommittedThrough, true
		}
	}
	return time.Time{}, false
}
