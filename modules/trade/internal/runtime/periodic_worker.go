package runtime

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

// PeriodicWorker 是通用的轻量定时任务执行器：启动时运行一次，之后按 Interval 定时运行，
// 并支持显式唤醒（Wake）与按键去重的首次唤醒（WakeOnce）。
type PeriodicWorker struct {
	// Name 是任务名，只用在出错日志里，默认“定时任务”。
	Name string
	// Task 是每轮执行的业务函数（必填）。
	Task func(ctx context.Context) error
	// Interval 是定时运行间隔，默认 1 小时。
	Interval time.Duration
	// Gate 非空时每次运行前先调用它判断是否暂停：返回 false（系统或手动暂停、恢复追赶）时不运行。
	Gate func() bool
	// RunTimeout 是一次运行的最长时间，默认 5 分钟。
	RunTimeout time.Duration

	once  sync.Once
	wake  chan struct{}
	woken sync.Map
}

func (w *PeriodicWorker) init() {
	w.once.Do(func() { w.wake = make(chan struct{}, 1) })
}

// Wake 请求尽快运行一次；已经有待运行的请求时合并。
func (w *PeriodicWorker) Wake() {
	if w == nil {
		return
	}
	w.init()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// WakeOnce 对每个不同的 key 最多唤醒一次（例如执行账户会话首次就绪时补跑一次资金维护）。
func (w *PeriodicWorker) WakeOnce(key string) {
	if w == nil {
		return
	}
	if _, seen := w.woken.LoadOrStore(key, struct{}{}); !seen {
		w.Wake()
	}
}

var errPeriodicWorkerConfig = errors.New("trade runtime: PeriodicWorker is not configured")

// Run 启动时先运行一次，之后每个间隔和每次唤醒各运行一次，直到 ctx 结束。每次运行是一轮，各有一个追踪号。
func (w *PeriodicWorker) Run(ctx context.Context) error {
	if w == nil || w.Task == nil {
		return errPeriodicWorkerConfig
	}
	w.init()
	interval := w.Interval
	if interval <= 0 {
		interval = time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	w.runOnce(tracecontext.Start(ctx, ""))
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			w.runOnce(tracecontext.Start(ctx, ""))
		case <-w.wake:
			w.runOnce(tracecontext.Start(ctx, ""))
		}
	}
}

func (w *PeriodicWorker) runOnce(ctx context.Context) {
	if w.Gate != nil && !w.Gate() {
		return
	}
	timeout := w.RunTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := w.Task(runCtx); err != nil && ctx.Err() == nil {
		name := w.Name
		if name == "" {
			name = "定时任务"
		}
		log.WarnContextf(ctx, "交易关注项：%s有失败，下次再试：%v", name, err)
	}
}
