package runtime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"gorm.io/gorm"
)

var ErrTargetWorkerConfig = errors.New("trade runtime: TargetWorker is not configured")

type LogicalTargetStore interface {
	GetLogicalAccountTarget(context.Context, string, string) (store.LogicalAccountTargetRecord, error)
	ListLogicalAccountTargets(
		context.Context,
		...string,
	) ([]store.LogicalAccountTargetRecord, error)
}

type TargetConverger interface {
	Converge(context.Context, string, string) (targetapp.Result, error)
}

type TargetWorker struct {
	Store           LogicalTargetStore
	Executor        TargetConverger
	Interval        time.Duration
	Now             func() time.Time
	ConvergeTimeout time.Duration
	// Gate 非空时收敛前先调用它判断是否暂停：返回 false（系统或手动暂停、恢复追赶）时不再收敛任何目标，
	// 已经提交的订单请求照常结束，由 Quiesce 等待。暂停不撤单、不平仓，未收敛的目标保持原状。
	Gate func() bool
	// inflight 是正在收敛（可能正在向交易所提交订单）的目标数。
	inflight atomic.Int64

	wakeOnce   sync.Once
	wake       chan struct{}
	targetWake chan struct{}
	queueMu    sync.Mutex
	pending    map[targetKey]struct{}
	queue      []targetKey

	// retryTimers 按目标保存定时唤醒：同一个目标新的唤醒替换旧的，不会越积越多。
	retryMu     sync.Mutex
	retryTimers map[targetKey]*time.Timer

	mu           sync.RWMutex
	ready        bool
	lastError    string
	targetErrors []TargetFailure
}

type targetKey struct {
	spaceID          string
	logicalAccountID string
}

func (w *TargetWorker) WakeTarget(spaceID, logicalAccountID string) {
	if w == nil || spaceID == "" || logicalAccountID == "" {
		return
	}
	w.initWake()
	key := targetKey{spaceID, logicalAccountID}
	w.queueMu.Lock()
	if _, exists := w.pending[key]; !exists {
		w.pending[key] = struct{}{}
		w.queue = append(w.queue, key)
	}
	w.queueMu.Unlock()
	select {
	case w.targetWake <- struct{}{}:
	default:
	}
}

func (w *TargetWorker) takeTargets() []targetKey {
	w.queueMu.Lock()
	defer w.queueMu.Unlock()
	// Detach before I/O so a wake arriving during convergence queues a new pass.
	keys := w.queue
	w.queue = nil
	w.pending = make(map[targetKey]struct{})
	return keys
}

type TargetFailure struct {
	SpaceID          string `json:"space_id"`
	LogicalAccountID string `json:"logical_account_id"`
	TargetID         string `json:"target_id"`
	TradingAccountID string `json:"trading_account_id"`
	Error            string `json:"error"`
}

type TargetWorkerSnapshot struct {
	Ready        bool
	LastError    string
	TargetErrors []TargetFailure
}

func (w *TargetWorker) Wake() {
	if w == nil {
		return
	}
	w.initWake()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *TargetWorker) Run(ctx context.Context) error {
	if w == nil || w.Store == nil || w.Executor == nil {
		return ErrTargetWorkerConfig
	}
	defer func() {
		w.stopRetryTimers()
		w.setResult(context.Canceled)
	}()
	w.initWake()
	interval := w.Interval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// 全量、只算活跃、指定目标各算一轮，各有一个链路号。
	w.setResult(w.runOnce(tracecontext.Start(ctx, "")))
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.wake:
			w.setResult(w.runOnce(tracecontext.Start(ctx, "")))
		case <-ticker.C:
			// 已阻塞、已收敛的目标不随定时器重算：每次重算都可能请求报价，账户事实变化时由 wake 触发。
			w.setResult(w.runActive(tracecontext.Start(ctx, "")))
		case <-w.targetWake:
			// Only a full scan can establish that an earlier shared failure recovered.
			if err := w.runTargets(tracecontext.Start(ctx, ""), w.takeTargets()); err != nil {
				w.setResult(err)
			}
		}
	}
}

func (w *TargetWorker) Snapshot() TargetWorkerSnapshot {
	if w == nil {
		return TargetWorkerSnapshot{}
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return TargetWorkerSnapshot{
		Ready: w.ready, LastError: w.lastError,
		TargetErrors: append([]TargetFailure(nil), w.targetErrors...),
	}
}

func (w *TargetWorker) setResult(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ready = err == nil
	w.lastError = ""
	if err != nil {
		w.lastError = err.Error()
	}
}

// open 报告是否可以收敛目标（Gate 为空或返回 true）。
func (w *TargetWorker) open() bool { return w.Gate == nil || w.Gate() }

// Quiesce 等待在途的收敛（订单提交）结束；在 Gate 开始返回 false 之后调用，才能确认没有订单还在路上。
func (w *TargetWorker) Quiesce(ctx context.Context) error {
	if w == nil {
		return nil
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for w.inflight.Load() > 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("仍有 %d 个目标在收敛：%w", w.inflight.Load(), ctx.Err())
		case <-ticker.C:
		}
	}
	return nil
}

func (w *TargetWorker) runOnce(ctx context.Context) error {
	return w.runStatuses(ctx, true, targetapp.StatusPending, targetapp.StatusConverging, targetapp.StatusBlocked, targetapp.StatusConverged)
}

func (w *TargetWorker) runActive(ctx context.Context) error {
	return w.runStatuses(ctx, false, targetapp.StatusPending, targetapp.StatusConverging)
}

func (w *TargetWorker) runStatuses(ctx context.Context, full bool, statuses ...string) error {
	if !w.open() {
		return nil
	}
	records, err := w.Store.ListLogicalAccountTargets(ctx, statuses...)
	if err != nil {
		return err
	}
	return w.runRecords(ctx, records, full)
}

func (w *TargetWorker) runTargets(ctx context.Context, keys []targetKey) error {
	if !w.open() {
		return nil
	}
	var runErrors []error
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, err := w.Store.GetLogicalAccountTarget(ctx, key.spaceID, key.logicalAccountID)
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, store.ErrTargetExpired) {
			continue
		}
		if err != nil {
			runErrors = append(runErrors, err)
			continue
		}
		switch record.Status {
		case targetapp.StatusPending, targetapp.StatusConverging, targetapp.StatusBlocked, targetapp.StatusConverged:
			runErrors = append(runErrors, w.runRecords(ctx, []store.LogicalAccountTargetRecord{record}, false))
		}
	}
	return errors.Join(runErrors...)
}

func (w *TargetWorker) runRecords(ctx context.Context, records []store.LogicalAccountTargetRecord, full bool) error {
	now := time.Now().UTC()
	if w.Now != nil {
		now = w.Now().UTC()
	}
	var runErrors []error
	var failures []TargetFailure
	defer func() {
		w.mu.Lock()
		if !full {
			for _, previous := range w.targetErrors {
				matched := false
				for _, record := range records {
					if previous.SpaceID == record.SpaceID && previous.LogicalAccountID == record.LogicalAccountID {
						matched = true
						break
					}
				}
				if !matched {
					failures = append(failures, previous)
				}
			}
		}
		w.targetErrors = failures
		w.mu.Unlock()
	}()
	timeout := w.ConvergeTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 批量中途被暂停：后面的目标不再收敛（已经开始的那一个照常结束）。
		if !w.open() {
			return errors.Join(runErrors...)
		}
		candidateCtx, cancel := context.WithTimeout(ctx, timeout)
		w.inflight.Add(1)
		result, convergeErr := w.Executor.Converge(
			candidateCtx,
			record.SpaceID,
			record.LogicalAccountID,
		)
		w.inflight.Add(-1)
		cancel()
		if err := ctx.Err(); err != nil {
			return err
		}
		if convergeErr != nil {
			// 列出目标之后、收敛之前目标被删掉（会话释放、组合解绑）：没有目标可收敛，不算失败。
			// 只认没包装过的 ErrRecordNotFound：包在 AccountError 里的是成员账户读不到，要留着诊断。
			if convergeErr == gorm.ErrRecordNotFound {
				// 没有目标可收敛，也不会再有新的运行来清记录：这个组合之前的失败记录就地清掉。
				telemetry.Rebalance.Succeeded(record.LogicalAccountID)
				continue
			}
			if accountErr, ok := convergeErr.(*targetapp.AccountError); ok {
				failures = append(failures, TargetFailure{
					SpaceID: record.SpaceID, LogicalAccountID: record.LogicalAccountID,
					TargetID: record.TargetID, TradingAccountID: accountErr.TradingAccountID,
					Error: convergeErr.Error(),
				})
			} else {
				runErrors = append(runErrors, convergeErr)
			}
		}
		if result.RetryAfter > 0 {
			// 批间隔到期时直接唤醒，不等下一次定时轮询。
			w.scheduleRetry(record.SpaceID, record.LogicalAccountID, result.RetryAfter)
		}
		w.observe(record.LogicalAccountID, result, convergeErr, now)
	}
	return errors.Join(runErrors...)
}

// scheduleRetry 给目标设一个定时唤醒；这个目标已有的定时唤醒先停掉，每个目标最多一个。
func (w *TargetWorker) scheduleRetry(spaceID, logicalAccountID string, after time.Duration) {
	key := targetKey{spaceID, logicalAccountID}
	w.retryMu.Lock()
	defer w.retryMu.Unlock()
	if w.retryTimers == nil {
		w.retryTimers = make(map[targetKey]*time.Timer)
	}
	if previous, ok := w.retryTimers[key]; ok {
		previous.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(after, func() {
		w.retryMu.Lock()
		// 表里已经是新的定时器时不能删掉它。
		if w.retryTimers[key] == timer {
			delete(w.retryTimers, key)
		}
		w.retryMu.Unlock()
		w.WakeTarget(spaceID, logicalAccountID)
	})
	w.retryTimers[key] = timer
}

// stopRetryTimers 在 Run 退出时停掉并清空所有待触发的定时唤醒，避免残留定时器在退出后继续触发。
func (w *TargetWorker) stopRetryTimers() {
	w.retryMu.Lock()
	defer w.retryMu.Unlock()
	for key, timer := range w.retryTimers {
		timer.Stop()
		delete(w.retryTimers, key)
	}
}

// observe 记下一次目标收敛的结果，供关注项 rebalance_failed 上报：收敛出错时记下组合与原因，跑完即清掉。
// 暂停（组合暂停自动执行、时段外、目标未生效、成员未就绪等）是没有调仓可做，不是运行失败：把已有记录清掉，
// 否则用户暂停、解绑之后告警还会提醒到满 1 小时，而且不会再有新的运行来清它。
// 会话授权变化（策略停用释放会话，或新会话盖过正在执行的这一次）既不是失败也不算跑完：这一次没判出结果，
// 不动已有记录——按失败记会把别的原因盖掉，按成功清会在故障仍在时推一条“已恢复”。记录本身有 1 小时遗忘，
// 策略真的停用之后不会一直挂着。
// 目标被拒绝、持续阻塞、组合自动暂停各有自己的关注项，这里只管运行出错。
func (w *TargetWorker) observe(logicalAccountID string, result targetapp.Result, err error, at time.Time) {
	if errors.Is(err, targetapp.ErrTargetSession) {
		return
	}
	if err != nil {
		telemetry.Rebalance.Failed(logicalAccountID, err.Error(), at)
		return
	}
	telemetry.Rebalance.Succeeded(logicalAccountID)
}

func (w *TargetWorker) initWake() {
	w.wakeOnce.Do(func() {
		w.wake = make(chan struct{}, 1)
		w.targetWake = make(chan struct{}, 1)
		w.pending = make(map[targetKey]struct{})
	})
}
