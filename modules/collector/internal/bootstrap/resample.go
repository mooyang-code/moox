package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/attention"
	"github.com/mooyang-code/moox/modules/collector/internal/marketstorage"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	collectorresample "github.com/mooyang-code/moox/modules/collector/internal/resample"
	"github.com/mooyang-code/moox/modules/collector/internal/resample/eventconsumer"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/xid"
	"trpc.group/trpc-go/trpc-go/log"
)

// resampleRuntime 汇总本地 K 线合成的各个部分：准备目标数据集、兜底检查、历史作业与补写通知发布。
// 事件主路径（订阅源数据集的周期完成事件与补采完成事件）由跨空间通配 consumers 承担，没有配置事件总线时只靠兜底检查。
type resampleRuntime struct {
	cfg       KlineResampleConfig
	life      *lifecycle.Controller
	now       func() time.Time
	preparer  *collectorresample.Preparer
	fallback  *collectorresample.Fallback
	jobs      *collectorresample.JobRunner
	publisher *collectorresample.NoticePublisher
	seeds     *collectorresample.SeedSubmitter
}

func (r *resampleRuntime) currentTime() time.Time {
	if r.now != nil {
		return r.now().UTC()
	}
	return time.Now().UTC()
}

// jobIdleInterval 是没有可推进的历史合成作业时，执行协程多久看一次。
const jobIdleInterval = 5 * time.Second

// newResampleRuntime 构造合成运行时；元数据或存储客户端不可用时返回错误，调用方按“合成关闭”处理。
func newResampleRuntime(process *Runtime, dbm *store.Store, cfg *Config, source *storagesource.DatasetSource, bus *eventBusRuntime, life *lifecycle.Controller, attn *attention.Attention) (*resampleRuntime, error) {
	metadataClient, err := marketstorage.NewGatewayResampleMetadataClient(process.gateway)
	if err != nil {
		return nil, fmt.Errorf("metadata client: %w", err)
	}
	localStorage, err := marketstorage.NewGatewayResampleStorage(process.gateway)
	if err != nil {
		return nil, fmt.Errorf("storage client: %w", err)
	}
	view, ok := localStorage.(collectorresample.ViewWaiter)
	if !ok {
		return nil, errors.New("Storage 适配器没有 DataView 方法")
	}
	catalog := &collectorresample.Catalog{Metadata: metadataClient.Client, View: view}
	k := cfg.KlineResample
	metrics := collectorresample.NewMetrics(prometheus.DefaultRegisterer)
	engine := &collectorresample.Engine{
		Primary: localStorage, Markers: localStorage, State: dbm.Resample(), Absences: dbm.Backfill(), Metrics: metrics,
		ExecTimeout: k.ExecTimeout, MaxReadKeys: k.MaxReadKeys,
	}
	runtime := &resampleRuntime{
		cfg:      k,
		life:     life,
		preparer: &collectorresample.Preparer{Tasks: dbm.Tasks(), Source: source, Catalog: catalog, Limit: 50},
		fallback: &collectorresample.Fallback{
			Tasks: dbm.Tasks(), Source: source, Exclusions: dbm.SubjectExclusions(),
			SystemPaused: func() bool { return collectionStopped(life) },
			PausedSpaces: dbm.FetchPlans().PausedSpaces,
			Engine:       engine, Metrics: metrics,
			Config: collectorresample.FallbackConfig{LookbackBars: k.FallbackLookbackBars, Grace: k.FallbackGrace, MaxBucketsPerTick: k.FallbackMaxBuckets},
		},
	}
	registry, err := events.DefaultRegistry()
	if err != nil {
		return nil, err
	}
	// 没有配置事件总线时用不成批的发布器：通知只保留到保留期。
	runtime.publisher = &collectorresample.NoticePublisher{State: dbm.Resample()}
	if bus != nil {
		runtime.publisher = bus.notices
	}
	jobs := &collectorresample.JobRunner{
		State: dbm.Resample(), Tasks: dbm.Tasks(), Source: source, Engine: engine,
		Flush:     runtime.publisher.Flush,
		Config:    collectorresample.JobRunnerConfig{BucketsPerRound: k.HistoryBucketsPerRound, MaxJobsPerRound: k.HistoryMaxJobs},
		Attention: attn,
	}
	runtime.jobs = jobs
	runtime.seeds = &collectorresample.SeedSubmitter{Tasks: dbm.Tasks(), Source: source, State: dbm.Resample(), Seeds: dbm.Backfill(), SettleAfter: 2 * k.ExecTimeout}

	if bus != nil {
		index := &collectorresample.TaskIndex{Tasks: dbm.Tasks(), Source: source}
		// 启动时事件总线可能还没起来：Collector 级的连接管理器每分钟重试，连上之后才创建消费者。
		bus.hub.OnConnected("K 线合成消费者", func(_ context.Context, client *jetstream.Client) (func() error, error) {
			consumers, startErr := eventconsumer.Start(process.ctx, client, eventconsumer.ConsumersConfig{}, registry,
				&eventconsumer.PeriodHandler{Registry: registry, Trigger: &collectorresample.PeriodTrigger{Index: index, Engine: engine, Metrics: metrics}},
				&eventconsumer.BackfilledHandler{
					Registry: registry,
					Trigger: &collectorresample.BackfillTrigger{
						Index: index, State: dbm.Resample(), SettleAfter: 2 * k.ExecTimeout, Seeds: dbm.Backfill(),
						NewID: func() string { return xid.New().String() },
					},
				})
			if startErr != nil {
				return nil, startErr
			}
			return consumers.Close, nil
		})
	}
	return runtime, nil
}

// prepare 在启动时做一次目标数据集准备。
func (r *resampleRuntime) prepare(ctx context.Context) {
	prepareCtx, cancel := context.WithTimeout(ctx, r.cfg.ScanTimeout)
	defer cancel()
	if err := r.preparer.RunOnce(prepareCtx); err != nil {
		log.WarnContextf(ctx, "collector kline resample initial preparation failed: %v", err)
	}
}

// runJobs 连续推进历史合成作业直到进程退出；模块暂停时停下。
func (r *resampleRuntime) runJobs(ctx context.Context) {
	if r.jobs != nil {
		r.jobs.Run(ctx, jobIdleInterval, func() bool { return collectionStopped(r.life) })
	}
}

// tick 是每分钟第 5 秒的定时器回调内容：准备目标数据集，兜底检查（模块暂停时跳过），封存补写通知，提交跟随历史补齐的作业。历史作业由 runJobs 单独推进。
func (r *resampleRuntime) tick(ctx context.Context) {
	step := func(name string, run func(context.Context) error) {
		stepCtx := ctx
		if r.cfg.ScanTimeout > 0 {
			var cancel context.CancelFunc
			stepCtx, cancel = context.WithTimeout(ctx, r.cfg.ScanTimeout)
			defer cancel()
		}
		if err := run(stepCtx); err != nil {
			log.WarnContextf(ctx, "collector kline resample %s failed: %v", name, err)
		}
	}
	if r.preparer != nil {
		step("preparation", r.preparer.RunOnce)
	}
	if r.fallback != nil && !collectionStopped(r.life) {
		step("fallback check", func(c context.Context) error { return r.fallback.Tick(c, r.currentTime()) })
	}
	if r.publisher != nil {
		step("notice publish", r.publisher.Flush)
	}
	if r.seeds != nil {
		step("history seed jobs", func(c context.Context) error { return r.seeds.Tick(c, r.currentTime()) })
	}
}

// cleanupNoticeState 清理过期的补写通知、已发布事件与已结束的历史合成作业。补写通知也由补采写入，
// 所以每个维护轮都做，不看合成开没开。
func cleanupNoticeState(ctx context.Context, state *store.ResampleStateRepository, now time.Time) error {
	var errs []error
	if _, err := state.CleanupNotices(ctx, now.Add(-noticeRetention)); err != nil {
		errs = append(errs, fmt.Errorf("cleanup backfill notices: %w", err))
	}
	if _, err := state.CleanupFinishedJobs(ctx, now.Add(-resampleJobRetention)); err != nil {
		errs = append(errs, fmt.Errorf("cleanup resample jobs: %w", err))
	}
	return errors.Join(errs...)
}

// sealStaleNotices 是维护轮的兜底封存：只封存创建超过 noticeSealAfter 的通知。
// 合成关闭时只有它和补采作业结束时的封存两处，进行中的补采作业刚写下的通知留到作业结束时一并封存；
// 合成开启时 tick 每分钟用 Flush 封存全部未成批的通知，长的历史补采期间每分钟出一个事件，这里实际只兜合成关闭的情况。
func sealStaleNotices(ctx context.Context, publisher *collectorresample.NoticePublisher, now time.Time) error {
	return publisher.FlushOlderThan(ctx, now.Add(-noticeSealAfter))
}

// 补写通知（含未成批的）与已结束历史作业的保留期；noticeSealAfter 是维护轮兜底封存的通知最小年龄。
const (
	noticeSealAfter      = time.Hour
	noticeRetention      = 7 * 24 * time.Hour
	resampleJobRetention = 30 * 24 * time.Hour
)
