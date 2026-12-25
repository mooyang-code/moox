package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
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

// targetConvergers 是同时收敛的组合数，与目标消费者的并发数一致：一个组合的交易所慢，不拖住其他组合。
const targetConvergers = 4

// TargetWorker 让各组合的目标收敛：定向唤醒、每秒的活跃扫描、全量扫描都只是把组合放进同一个去重队列，由几个常驻协程取出来收敛。
// 同一个组合不会同时收敛两次，收敛期间又被唤醒的，结束后再跑一次。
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

	wakeOnce sync.Once
	wake     chan struct{}
	// queued 在组合进队时通知空闲协程；容量等于协程数，满了说明已经有足够多的协程会醒来取空队列。
	queued  chan struct{}
	queueMu sync.Mutex
	queue   []targetKey
	pending map[targetKey]struct{}
	running map[targetKey]struct{}

	// retryTimers 按目标保存定时唤醒：同一个目标新的唤醒替换旧的，不会越积越多。
	retryMu     sync.Mutex
	retryTimers map[targetKey]*time.Timer

	mu sync.RWMutex
	// scanned 为真表示至少扫描过一遍；scanError 是最近一次扫描的错误，下一次扫描成功后清掉。
	scanned   bool
	scanError string
	// outcomes 按组合记最近一次收敛的错误，跑完即清掉；没有错误的组合不在里面。
	outcomes map[targetKey]targetOutcome
}

type targetKey struct {
	spaceID          string
	logicalAccountID string
}

// targetOutcome 是一个组合最近一次收敛的错误。
type targetOutcome struct {
	// runError 是运行本身出错（读库失败、超时等），让模块未就绪。
	runError string
	// failure 是某个执行账户的问题，只供诊断，不影响就绪。
	failure *TargetFailure
}

func (w *TargetWorker) WakeTarget(spaceID, logicalAccountID string) {
	if w == nil || spaceID == "" || logicalAccountID == "" {
		return
	}
	w.initWake()
	w.enqueue(targetKey{spaceID, logicalAccountID})
}

// enqueue 把组合放进队列；已在队列里的不重复放，正在收敛的等它结束后再放。
func (w *TargetWorker) enqueue(key targetKey) {
	w.queueMu.Lock()
	defer w.queueMu.Unlock()
	if _, exists := w.pending[key]; exists {
		return
	}
	w.pending[key] = struct{}{}
	if _, busy := w.running[key]; !busy {
		w.pushLocked(key)
	}
}

func (w *TargetWorker) pushLocked(key targetKey) {
	w.queue = append(w.queue, key)
	select {
	case w.queued <- struct{}{}:
	default:
	}
}

// take 取出队首的组合并标为正在收敛；队列为空时返回 false。
func (w *TargetWorker) take() (targetKey, bool) {
	w.queueMu.Lock()
	defer w.queueMu.Unlock()
	if len(w.queue) == 0 {
		return targetKey{}, false
	}
	key := w.queue[0]
	w.queue = w.queue[1:]
	delete(w.pending, key)
	w.running[key] = struct{}{}
	return key, true
}

// release 结束一个组合的收敛；期间又被唤醒的重新进队。
func (w *TargetWorker) release(key targetKey) {
	w.queueMu.Lock()
	defer w.queueMu.Unlock()
	delete(w.running, key)
	if _, again := w.pending[key]; again {
		w.pushLocked(key)
	}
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

// Wake 要求做一次全量扫描（含已阻塞、已收敛的目标）。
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
	w.initWake()
	var workers sync.WaitGroup
	defer func() {
		workers.Wait()
		w.stopRetryTimers()
		w.stopped()
	}()
	for range targetConvergers {
		workers.Go(func() { w.work(ctx) })
	}
	interval := w.Interval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	w.scanAll(ctx)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.wake:
			w.scanAll(ctx)
		case <-ticker.C:
			// 已阻塞、已收敛的目标不随定时器重算：每次重算都可能请求报价，账户事实变化时由 wake 触发。
			w.scanActive(ctx)
		}
	}
}

// work 是一个收敛协程：把队列取空，再等下一次进队。每个组合的一次收敛各有一个链路号。
func (w *TargetWorker) work(ctx context.Context) {
	for {
		for ctx.Err() == nil {
			key, ok := w.take()
			if !ok {
				break
			}
			w.converge(tracecontext.Start(ctx, ""), key)
			w.release(key)
		}
		select {
		case <-ctx.Done():
			return
		case <-w.queued:
		}
	}
}

func (w *TargetWorker) Snapshot() TargetWorkerSnapshot {
	if w == nil {
		return TargetWorkerSnapshot{}
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	snapshot := TargetWorkerSnapshot{Ready: w.scanned && w.scanError == "", LastError: w.scanError}
	keys := slices.SortedFunc(maps.Keys(w.outcomes), func(a, b targetKey) int {
		return cmp.Or(cmp.Compare(a.spaceID, b.spaceID), cmp.Compare(a.logicalAccountID, b.logicalAccountID))
	})
	for _, key := range keys {
		outcome := w.outcomes[key]
		if outcome.failure != nil {
			snapshot.TargetErrors = append(snapshot.TargetErrors, *outcome.failure)
		}
		if outcome.runError != "" {
			snapshot.Ready = false
			snapshot.LastError = cmp.Or(snapshot.LastError, outcome.runError)
		}
	}
	return snapshot
}

// stopped 在 Run 退出时置为未就绪。
func (w *TargetWorker) stopped() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scanned, w.scanError = false, context.Canceled.Error()
}

// setOutcome 记下一个组合这次收敛的结果；零值表示没有错误。
func (w *TargetWorker) setOutcome(key targetKey, outcome targetOutcome) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if outcome == (targetOutcome{}) {
		delete(w.outcomes, key)
		return
	}
	if w.outcomes == nil {
		w.outcomes = make(map[targetKey]targetOutcome)
	}
	w.outcomes[key] = outcome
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

func (w *TargetWorker) scanAll(ctx context.Context) {
	w.scan(ctx, true, targetapp.StatusPending, targetapp.StatusConverging, targetapp.StatusBlocked, targetapp.StatusConverged)
}

func (w *TargetWorker) scanActive(ctx context.Context) {
	w.scan(ctx, false, targetapp.StatusPending, targetapp.StatusConverging)
}

// scan 列出这些状态的目标，把它们的组合放进队列。不在列表里的组合没有目标要收敛，清掉它们的运行错误；
// 账户诊断只在全量扫描时清：活跃扫描不含已阻塞的目标，不能把它们的诊断抹掉。
func (w *TargetWorker) scan(ctx context.Context, full bool, statuses ...string) {
	var records []store.LogicalAccountTargetRecord
	var err error
	open := w.open()
	if open {
		records, err = w.Store.ListLogicalAccountTargets(ctx, statuses...)
	}
	if ctx.Err() != nil {
		return
	}
	listed := make(map[targetKey]struct{}, len(records))
	for _, record := range records {
		key := targetKey{record.SpaceID, record.LogicalAccountID}
		listed[key] = struct{}{}
		w.enqueue(key)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scanned, w.scanError = true, ""
	if err != nil {
		w.scanError = err.Error()
		return
	}
	for key, outcome := range w.outcomes {
		if _, ok := listed[key]; ok {
			continue
		}
		outcome.runError = ""
		if outcome.failure == nil || full && open {
			delete(w.outcomes, key)
			continue
		}
		w.outcomes[key] = outcome
	}
}

// converge 收敛一个组合的当前目标并记下结果。
func (w *TargetWorker) converge(ctx context.Context, key targetKey) {
	// 先登记在途、再看是否暂停：反过来的话，暂停恰好落在两步之间时 Quiesce 会看到 0 就返回，而这笔收敛随后还会下单。
	w.inflight.Add(1)
	defer w.inflight.Add(-1)
	if !w.open() {
		return
	}
	record, err := w.Store.GetLogicalAccountTarget(ctx, key.spaceID, key.logicalAccountID)
	if ctx.Err() != nil {
		return
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		w.noTarget(key)
		return
	}
	if err != nil {
		w.setOutcome(key, targetOutcome{runError: err.Error()})
		return
	}
	switch record.Status {
	case targetapp.StatusPending, targetapp.StatusConverging, targetapp.StatusBlocked, targetapp.StatusConverged:
	default:
		w.setOutcome(key, targetOutcome{})
		return
	}
	now := time.Now().UTC()
	if w.Now != nil {
		now = w.Now().UTC()
	}
	timeout := w.ConvergeTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	convergeCtx, cancel := context.WithTimeout(ctx, timeout)
	result, err := w.Executor.Converge(convergeCtx, key.spaceID, key.logicalAccountID)
	cancel()
	if ctx.Err() != nil {
		return
	}
	// 读到目标之后、收敛之前目标被删掉（会话释放、组合解绑）：没有目标可收敛，不算失败。
	// 只认没包装过的 ErrRecordNotFound：包在 AccountError 里的是成员账户读不到，要留着诊断。
	if err == gorm.ErrRecordNotFound {
		w.noTarget(key)
		return
	}
	var outcome targetOutcome
	if accountErr, ok := err.(*targetapp.AccountError); ok {
		outcome.failure = &TargetFailure{
			SpaceID: record.SpaceID, LogicalAccountID: record.LogicalAccountID,
			TargetID: record.TargetID, TradingAccountID: accountErr.TradingAccountID,
			Error: err.Error(),
		}
	} else if err != nil {
		outcome.runError = err.Error()
	}
	w.setOutcome(key, outcome)
	if result.RetryAfter > 0 {
		// 批间隔到期时直接唤醒，不等下一次定时轮询。
		w.scheduleRetry(key.spaceID, key.logicalAccountID, result.RetryAfter)
	}
	w.observe(key.logicalAccountID, result, err, now)
}

// noTarget 清掉一个已经没有目标的组合的错误：不会再有新的运行来清它。
func (w *TargetWorker) noTarget(key targetKey) {
	telemetry.Rebalance.Succeeded(key.logicalAccountID)
	w.setOutcome(key, targetOutcome{})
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
		w.queued = make(chan struct{}, targetConvergers)
		w.pending = make(map[targetKey]struct{})
		w.running = make(map[targetKey]struct{})
	})
}
