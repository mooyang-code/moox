package bootstrap

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	defaultBackfillSyncInterval = time.Minute
	defaultBackfillRunInterval  = time.Minute
)

type backfillLoopConfig struct {
	Spaces       func(context.Context) ([]string, error)
	ManualPaused func(context.Context) (map[string]bool, error)
	Stage        func() lifecycle.Stage
	// Run 是一轮补采：收市重取、历史补齐、补采推进与异步自动扫描。恢复追赶阶段做的事和运行阶段一样，只是节奏更快。
	Run func(ctx context.Context, spaceID string)
	// AfterRun 在一轮补采结束后调用：追赶的分块就是在这一轮里跑完的，用来请求立刻推进一次生命周期（见 lifecycleRefresher）。
	AfterRun       func()
	SyncInterval   time.Duration
	RunInterval    time.Duration
	ResumeInterval time.Duration
}

type backfillSpaceWorker struct {
	cancel context.CancelFunc
	wake   chan struct{}
}

// backfillLoop 为管理集合里的每个空间维持独立的补采定时循环，不再挂在采集计划对账协程的 AfterTick 上：
//   - StagePaused 或手工暂停：不跑；
//   - StageResuming（未手工暂停）：按较短间隔跑一轮补采，把暂停区间尽快补齐；
//   - StageRunning（未手工暂停）：按常规分钟间隔跑同样的一轮。
type backfillLoop struct {
	cfg     backfillLoopConfig
	wake    chan struct{}
	mu      sync.Mutex
	workers map[string]*backfillSpaceWorker
	wg      sync.WaitGroup
}

func newBackfillLoop(cfg backfillLoopConfig) *backfillLoop {
	if cfg.SyncInterval <= 0 {
		cfg.SyncInterval = defaultBackfillSyncInterval
	}
	if cfg.RunInterval <= 0 {
		cfg.RunInterval = defaultBackfillRunInterval
	}
	if cfg.ResumeInterval <= 0 {
		cfg.ResumeInterval = recoveryTickEvery
	}
	return &backfillLoop{
		cfg:     cfg,
		wake:    make(chan struct{}, 1),
		workers: map[string]*backfillSpaceWorker{},
	}
}

// Wake 在生命周期阶段变化时唤醒循环：立刻同步空间列表并通知各空间协程按新阶段调整间隔与动作。
func (l *backfillLoop) Wake() {
	if l == nil {
		return
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Run 阻塞运行直到 ctx 取消，并等待全部空间补采协程退出。
func (l *backfillLoop) Run(ctx context.Context) {
	l.sync(ctx, false)
	ticker := time.NewTicker(l.cfg.SyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			l.stopAll()
			l.wg.Wait()
			return
		case <-ticker.C:
			l.sync(ctx, false)
		case <-l.wake:
			l.sync(ctx, true)
		}
	}
}

func (l *backfillLoop) stopAll() {
	l.mu.Lock()
	for space, worker := range l.workers {
		worker.cancel()
		delete(l.workers, space)
	}
	l.mu.Unlock()
}

// sync 是一轮：启停各空间的协程。这一轮的调用与日志用本轮的链路号，空间协程仍从长期上下文派生（它们每一步各设一个号）。
func (l *backfillLoop) sync(ctx context.Context, wakeExisting bool) {
	if l.cfg.Spaces == nil {
		return
	}
	roundCtx := tracecontext.Start(ctx, "")
	spaces, err := l.cfg.Spaces(roundCtx)
	if err != nil {
		log.WarnContextf(roundCtx, "collector backfill loop list managed spaces failed: %v", err)
		return
	}
	wanted := make(map[string]struct{}, len(spaces))
	for _, space := range spaces {
		if trimmed := strings.ToLower(strings.TrimSpace(space)); trimmed != "" {
			wanted[trimmed] = struct{}{}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for space, worker := range l.workers {
		if _, ok := wanted[space]; !ok {
			worker.cancel()
			delete(l.workers, space)
			continue
		}
		if wakeExisting {
			select {
			case worker.wake <- struct{}{}:
			default:
			}
		}
	}
	for space := range wanted {
		if _, exists := l.workers[space]; exists {
			continue
		}
		workerCtx, cancel := context.WithCancel(ctx)
		worker := &backfillSpaceWorker{cancel: cancel, wake: make(chan struct{}, 1)}
		l.workers[space] = worker
		l.wg.Add(1)
		go l.runSpace(workerCtx, space, worker)
	}
}

func (l *backfillLoop) runSpace(ctx context.Context, spaceID string, worker *backfillSpaceWorker) {
	defer l.wg.Done()
	for {
		wait := l.nextInterval()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-worker.wake:
			timer.Stop()
		case <-timer.C:
		}
		l.step(tracecontext.Start(ctx, ""), spaceID)
	}
}

func (l *backfillLoop) nextInterval() time.Duration {
	if l.cfg.Stage != nil && l.cfg.Stage() == lifecycle.StageResuming {
		return l.cfg.ResumeInterval
	}
	return l.cfg.RunInterval
}

func (l *backfillLoop) step(ctx context.Context, spaceID string) {
	stage := lifecycle.StageRunning
	if l.cfg.Stage != nil {
		stage = l.cfg.Stage()
	}
	if stage == lifecycle.StagePaused {
		return
	}
	if l.cfg.ManualPaused != nil {
		paused, err := l.cfg.ManualPaused(ctx)
		if err != nil {
			log.WarnContextf(ctx, "collector backfill loop read manual pauses failed space=%s: %v", spaceID, err)
			return
		}
		if paused[strings.ToLower(spaceID)] {
			return
		}
	}
	if l.cfg.Run != nil {
		l.cfg.Run(ctx, spaceID)
	}
	// 这一轮可能把追赶的最后一个分块跑完了：请求推进一次生命周期（只在恢复追赶阶段有效），补齐后立刻放行，
	// 不用等下一次周期刷新（30 秒）。
	if l.cfg.AfterRun != nil {
		l.cfg.AfterRun()
	}
}
