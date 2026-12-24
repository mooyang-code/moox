package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type logicalTargetStoreStub struct {
	mu       sync.Mutex
	records  []store.LogicalAccountTargetRecord
	statuses []string
	err      error
}

// drain 在当前协程里按进队顺序收敛，直到队列为空或 ctx 结束。
func drain(ctx context.Context, w *TargetWorker) {
	w.initWake()
	for ctx.Err() == nil {
		key, ok := w.take()
		if !ok {
			return
		}
		w.converge(ctx, key)
		w.release(key)
	}
}

// runFull、runActive 扫描一遍并收敛列出的目标。
func runFull(ctx context.Context, w *TargetWorker) {
	w.initWake()
	w.scanAll(ctx)
	drain(ctx, w)
}

func runActive(ctx context.Context, w *TargetWorker) {
	w.initWake()
	w.scanActive(ctx)
	drain(ctx, w)
}

func runDirected(ctx context.Context, w *TargetWorker, spaceID, logicalAccountID string) {
	w.WakeTarget(spaceID, logicalAccountID)
	drain(ctx, w)
}

func (s *logicalTargetStoreStub) GetLogicalAccountTarget(_ context.Context, space, logical string) (store.LogicalAccountTargetRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range s.records {
		if record.SpaceID == space && record.LogicalAccountID == logical {
			return record, s.err
		}
	}
	return store.LogicalAccountTargetRecord{}, gorm.ErrRecordNotFound
}

func TestTargetWorkerDirectedWakeCoalescesAndRetainsWakeDuringExecution(t *testing.T) {
	targets := &logicalTargetStoreStub{}
	started := make(chan string, 8)
	release := make(chan struct{}, 8)
	worker := &TargetWorker{Store: targets, Interval: time.Hour, Executor: targetConvergeFunc(func(ctx context.Context, space, logical string) (targetapp.Result, error) {
		started <- space + "/" + logical
		select {
		case <-release:
			return targetapp.Result{}, nil
		case <-ctx.Done():
			return targetapp.Result{}, ctx.Err()
		}
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	t.Cleanup(func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) })
	require.Eventually(t, func() bool { return worker.Snapshot().Ready }, time.Second, time.Millisecond)
	targets.mu.Lock()
	targets.records = []store.LogicalAccountTargetRecord{
		{SpaceID: "space", LogicalAccountID: "one", Status: targetapp.StatusPending},
		{SpaceID: "other-space", LogicalAccountID: "one", Status: targetapp.StatusPending},
	}
	targets.mu.Unlock()
	worker.WakeTarget("space", "one")
	select {
	case got := <-started:
		require.Equal(t, "space/one", got)
	case <-time.After(time.Second):
		t.Fatal("directed wake was lost")
	}
	for range 100 {
		worker.WakeTarget("space", "one")
	}
	release <- struct{}{}
	select {
	case got := <-started:
		require.Equal(t, "space/one", got)
	case <-time.After(time.Second):
		t.Fatal("wake during execution was lost")
	}
	release <- struct{}{}
	select {
	case got := <-started:
		t.Fatalf("unexpected extra target execution: %s", got)
	case <-time.After(30 * time.Millisecond):
	}
	worker.WakeTarget("space", "missing")
	require.Never(t, func() bool { return !worker.Snapshot().Ready }, 30*time.Millisecond, time.Millisecond)
}

func TestTargetWorkerPeriodicScanRecoversUnsignaledTargets(t *testing.T) {
	targets := &logicalTargetStoreStub{}
	converger := &logicalTargetConvergerStub{wake: make(chan struct{}, 4)}
	worker := &TargetWorker{Store: targets, Executor: converger, Interval: 20 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	t.Cleanup(func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) })
	require.Eventually(t, func() bool { return worker.Snapshot().Ready }, time.Second, time.Millisecond)
	targets.mu.Lock()
	targets.records = []store.LogicalAccountTargetRecord{{SpaceID: "space", LogicalAccountID: "unsignaled", Status: targetapp.StatusPending}}
	targets.mu.Unlock()
	select {
	case <-converger.wake:
	case <-time.After(time.Second):
		t.Fatal("periodic recovery did not run")
	}
}

func TestTargetWorkerDirectedCancellationStopsQueuedCandidates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	worker := &TargetWorker{
		Store: &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
			{SpaceID: "space", LogicalAccountID: "first", Status: targetapp.StatusPending},
			{SpaceID: "space", LogicalAccountID: "second", Status: targetapp.StatusPending},
		}},
		Executor: targetConvergeFunc(func(context.Context, string, string) (targetapp.Result, error) {
			calls++
			cancel()
			return targetapp.Result{}, context.Canceled
		}),
	}
	worker.WakeTarget("space", "first")
	worker.WakeTarget("space", "second")
	drain(ctx, worker)
	require.Equal(t, 1, calls)
}

func TestTargetWorkerDirectedWakePreservesAccountLookupDiagnostics(t *testing.T) {
	worker := &TargetWorker{
		Store: &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
			{SpaceID: "space", LogicalAccountID: "logical", Status: targetapp.StatusPending},
		}},
		Executor: targetConvergeFunc(func(context.Context, string, string) (targetapp.Result, error) {
			return targetapp.Result{}, &targetapp.AccountError{TradingAccountID: "account", Err: gorm.ErrRecordNotFound}
		}),
	}
	runDirected(context.Background(), worker, "space", "logical")
	require.Len(t, worker.Snapshot().TargetErrors, 1)
	require.Equal(t, "account", worker.Snapshot().TargetErrors[0].TradingAccountID)
}

func TestTargetWorkerDirectedSuccessPreservesFullScanFailureUntilFullRecovery(t *testing.T) {
	targets := &logicalTargetStoreStub{err: errors.New("invalid target JSON")}
	converger := &logicalTargetConvergerStub{wake: make(chan struct{}, 8)}
	worker := &TargetWorker{Store: targets, Executor: converger, Interval: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	t.Cleanup(func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) })
	require.Eventually(t, func() bool { return worker.Snapshot().LastError == "invalid target JSON" }, time.Second, time.Millisecond)
	targets.mu.Lock()
	targets.err = nil
	targets.records = []store.LogicalAccountTargetRecord{{SpaceID: "space", LogicalAccountID: "healthy", Status: targetapp.StatusPending}}
	targets.mu.Unlock()
	worker.WakeTarget("space", "healthy")
	select {
	case <-converger.wake:
	case <-time.After(time.Second):
		t.Fatal("directed execution did not run")
	}
	require.Never(t, func() bool { return worker.Snapshot().Ready }, 30*time.Millisecond, time.Millisecond)
	require.Equal(t, "invalid target JSON", worker.Snapshot().LastError)
	worker.Wake()
	require.Eventually(t, func() bool { return worker.Snapshot().Ready }, time.Second, time.Millisecond)
	require.Empty(t, worker.Snapshot().LastError)
}

func TestTargetWorkerEmptyDirectedSignalDoesNotClearDirectedFailure(t *testing.T) {
	targets := &logicalTargetStoreStub{}
	worker := &TargetWorker{Store: targets, Interval: time.Hour, Executor: targetConvergeFunc(func(context.Context, string, string) (targetapp.Result, error) {
		return targetapp.Result{}, errors.New("database unavailable")
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	t.Cleanup(func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) })
	require.Eventually(t, func() bool { return worker.Snapshot().Ready }, time.Second, time.Millisecond)
	targets.mu.Lock()
	targets.records = []store.LogicalAccountTargetRecord{{SpaceID: "space", LogicalAccountID: "broken", Status: targetapp.StatusPending}}
	targets.mu.Unlock()
	worker.WakeTarget("space", "broken")
	require.Eventually(t, func() bool { return worker.Snapshot().LastError == "database unavailable" }, time.Second, time.Millisecond)
	worker.queued <- struct{}{}
	require.Never(t, func() bool { return worker.Snapshot().Ready }, 30*time.Millisecond, time.Millisecond)
	require.Equal(t, "database unavailable", worker.Snapshot().LastError)
}

func (s *logicalTargetStoreStub) ListLogicalAccountTargets(
	_ context.Context,
	statuses ...string,
) ([]store.LogicalAccountTargetRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = append([]string(nil), statuses...)
	return append([]store.LogicalAccountTargetRecord(nil), s.records...), s.err
}

type logicalTargetConvergerStub struct {
	mu     sync.Mutex
	calls  []string
	wake   chan struct{}
	result targetapp.Result
	// after 非空时在每次收敛结束时调用（测试用来模拟收敛过程中发生的暂停）。
	after func()
}

func (s *logicalTargetConvergerStub) Converge(
	_ context.Context,
	spaceID string,
	logicalAccountID string,
) (targetapp.Result, error) {
	s.mu.Lock()
	s.calls = append(s.calls, spaceID+"/"+logicalAccountID)
	s.mu.Unlock()
	if s.wake != nil {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	if s.after != nil {
		s.after()
	}
	return s.result, nil
}

func TestTargetWorkerRunsLogicalAccountsInStableOrder(t *testing.T) {
	targets := &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space-1", LogicalAccountID: "logical-1", Status: targetapp.StatusPending},
		{SpaceID: "space-1", LogicalAccountID: "logical-2", Status: targetapp.StatusBlocked},
	}}
	converger := &logicalTargetConvergerStub{
		result: targetapp.Result{Status: targetapp.StatusConverged},
	}
	worker := &TargetWorker{Store: targets, Executor: converger}

	runFull(context.Background(), worker)
	require.True(t, worker.Snapshot().Ready)
	require.Equal(t, []string{
		"space-1/logical-1",
		"space-1/logical-2",
	}, converger.calls)
	require.Contains(t, targets.statuses, targetapp.StatusConverged)
}

// rebalanceDetails 取某个组合的调仓失败详情：telemetry.Rebalance 是进程内共享的，同包其他用例也会写进去。
func rebalanceDetails(now time.Time, logicalAccountID string) []string {
	var out []string
	for _, detail := range telemetry.Rebalance.Details(now, nil) {
		if strings.HasPrefix(detail, logicalAccountID+"：") {
			out = append(out, detail)
		}
	}
	return out
}

// 收敛出错记进关注项（调仓运行失败），再跑完一次即消除；持续失败期间 detail 不变（它是指标标签）；
// 暂停没有调仓可做，把记录清掉；会话授权变化不判结果，记录原样留着。
func TestTargetWorkerNotesRebalanceFailures(t *testing.T) {
	const logicalAccountID = "logical-rebalance"
	telemetry.Rebalance.Succeeded(logicalAccountID)
	t.Cleanup(func() { telemetry.Rebalance.Succeeded(logicalAccountID) })
	worker := &TargetWorker{}
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)

	worker.observe(logicalAccountID, targetapp.Result{}, errors.New("取价失败"), now)
	require.Len(t, rebalanceDetails(now, logicalAccountID), 1)
	first := rebalanceDetails(now, logicalAccountID)[0]
	require.Contains(t, first, "取价失败")
	require.Contains(t, first, "自 07-30 12:00 UTC 起")

	// 目标工人每秒重试：持续失败期间 detail 必须一字不变，否则每分钟换一条新序列，
	// 触及 Monitor 的序列上限后仍在失败的关注项会被当成已恢复。
	for _, at := range []time.Time{now.Add(time.Minute), now.Add(10 * time.Minute)} {
		worker.observe(logicalAccountID, targetapp.Result{}, errors.New("交易所超时"), at)
		require.Equal(t, []string{first}, rebalanceDetails(at, logicalAccountID))
	}

	// 会话授权变化这一次没判出结果：既不记失败也不当成跑完，已有记录原样留着（故障仍在，不能推“已恢复”）。
	worker.observe(logicalAccountID, targetapp.Result{},
		fmt.Errorf("收敛：%w", targetapp.ErrTargetSession), now.Add(20*time.Minute))
	require.Equal(t, []string{first}, rebalanceDetails(now.Add(20*time.Minute), logicalAccountID))

	// 暂停（组合暂停自动执行、时段外、目标未生效）之后不会再有新的运行来清记录，就地清掉，不让告警提醒到满 1 小时。
	worker.observe(logicalAccountID, targetapp.Result{Status: targetapp.StatusPaused}, nil, now)
	require.Empty(t, rebalanceDetails(now, logicalAccountID))

	// 被拒绝（目标被挡）由 target_blocked 单独上报，这里只看运行是否跑完。
	worker.observe(logicalAccountID, targetapp.Result{}, errors.New("落库失败"), now)
	worker.observe(logicalAccountID, targetapp.Result{Status: targetapp.StatusBlocked}, nil, now)
	require.Empty(t, rebalanceDetails(now, logicalAccountID))

	// 最近一次失败之后 1 小时没有新的失败：组合不再有调仓可做，记录清掉。
	worker.observe(logicalAccountID, targetapp.Result{}, errors.New("落库失败"), now)
	require.Empty(t, rebalanceDetails(now.Add(2*time.Hour), logicalAccountID))
}

// 上报时组合 ID 换成组合名；没有名字的退回 ID。
func TestRebalanceDetailsUsesLogicalAccountName(t *testing.T) {
	const logicalAccountID = "logical-rebalance-name"
	telemetry.Rebalance.Succeeded(logicalAccountID)
	t.Cleanup(func() { telemetry.Rebalance.Succeeded(logicalAccountID) })
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	telemetry.Rebalance.Failed(logicalAccountID, "取价失败", now)

	var named []string
	for _, detail := range telemetry.Rebalance.Details(now, map[string]string{logicalAccountID: "双均线组合"}) {
		if strings.HasPrefix(detail, "双均线组合：") {
			named = append(named, detail)
		}
	}
	require.Equal(t, []string{"双均线组合：自 07-30 12:00 UTC 起调仓运行失败，取价失败"}, named)
}

// 全量扫描列出目标之后、收敛之前目标被删掉（会话释放、组合解绑）：不算运行失败，也不让模块显示未就绪。
func TestTargetWorkerFullScanSkipsTargetDeletedBeforeConverge(t *testing.T) {
	targets := &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space-1", LogicalAccountID: "logical-1", Status: targetapp.StatusPending},
	}}
	telemetry.Rebalance.Succeeded("logical-1")
	worker := &TargetWorker{Store: targets, Executor: targetConvergeFunc(
		func(context.Context, string, string) (targetapp.Result, error) {
			return targetapp.Result{}, gorm.ErrRecordNotFound
		},
	)}

	runActive(context.Background(), worker)
	require.Empty(t, rebalanceDetails(time.Now().UTC(), "logical-1"))
	require.Empty(t, worker.Snapshot().TargetErrors)
}

func TestTargetWorkerWakeIsCoalescedAndCancellationStopsRun(t *testing.T) {
	targets := &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{{
		SpaceID: "space-1", LogicalAccountID: "logical-1",
		Status: targetapp.StatusPending,
	}}}
	converger := &logicalTargetConvergerStub{wake: make(chan struct{}, 4)}
	worker := &TargetWorker{
		Store: targets, Executor: converger, Interval: time.Hour,
	}
	worker.Wake()
	worker.Wake()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()

	select {
	case <-converger.wake:
	case <-time.After(time.Second):
		t.Fatal("TargetWorker did not run")
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.False(t, worker.Snapshot().Ready, "an exited worker must not remain ready")
}

func TestTargetWorkerReadinessRecoversAfterTransientStoreError(t *testing.T) {
	targets := &logicalTargetStoreStub{err: errors.New("temporary list failure")}
	worker := &TargetWorker{
		Store: targets, Executor: &logicalTargetConvergerStub{},
		Interval: 10 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()

	require.Eventually(t, func() bool {
		snapshot := worker.Snapshot()
		return !snapshot.Ready && snapshot.LastError == "temporary list failure"
	}, 5*time.Second, 10*time.Millisecond)
	targets.mu.Lock()
	targets.err = nil
	targets.mu.Unlock()
	require.Eventually(t, func() bool {
		snapshot := worker.Snapshot()
		return snapshot.Ready && snapshot.LastError == ""
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

type targetConvergeFunc func(context.Context, string, string) (targetapp.Result, error)

func (f targetConvergeFunc) Converge(ctx context.Context, space, logical string) (targetapp.Result, error) {
	return f(ctx, space, logical)
}

func TestTargetWorkerBoundsSlowCandidateAndContinues(t *testing.T) {
	var calls []string
	worker := &TargetWorker{
		Store: &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
			{SpaceID: "space", LogicalAccountID: "slow", Status: targetapp.StatusPending},
			{SpaceID: "space", LogicalAccountID: "healthy", Status: targetapp.StatusPending},
		}},
		ConvergeTimeout: 20 * time.Millisecond,
		Executor: targetConvergeFunc(func(ctx context.Context, _, logical string) (targetapp.Result, error) {
			calls = append(calls, logical)
			if logical == "slow" {
				if _, ok := ctx.Deadline(); !ok {
					return targetapp.Result{}, errors.New("no candidate deadline")
				}
				<-ctx.Done()
				return targetapp.Result{}, ctx.Err()
			}
			return targetapp.Result{Status: targetapp.StatusConverged}, nil
		}),
	}
	runFull(context.Background(), worker)
	require.False(t, worker.Snapshot().Ready)
	require.Equal(t, context.DeadlineExceeded.Error(), worker.Snapshot().LastError)
	require.Equal(t, []string{"slow", "healthy"}, calls)
}

func TestTargetWorkerParentCancellationStopsRemainingCandidates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	worker := &TargetWorker{
		Store: &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
			{SpaceID: "space", LogicalAccountID: "first", Status: targetapp.StatusPending},
			{SpaceID: "space", LogicalAccountID: "second", Status: targetapp.StatusPending},
		}},
		Executor: targetConvergeFunc(func(context.Context, string, string) (targetapp.Result, error) {
			calls++
			cancel()
			return targetapp.Result{}, context.Canceled
		}),
	}
	runFull(ctx, worker)
	require.Equal(t, 1, calls)
}

func TestTargetWorkerAccountErrorIsDiagnosticAndRecovers(t *testing.T) {
	bad := true
	worker := &TargetWorker{
		Store: &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
			{SpaceID: "space", LogicalAccountID: "logical", TargetID: "target", Status: targetapp.StatusPending},
		}},
		Executor: targetConvergeFunc(func(context.Context, string, string) (targetapp.Result, error) {
			if bad {
				return targetapp.Result{}, &targetapp.AccountError{TradingAccountID: "account", Err: errors.New("quote unavailable")}
			}
			return targetapp.Result{Status: targetapp.StatusConverged}, nil
		}),
	}
	runFull(context.Background(), worker)
	snapshot := worker.Snapshot()
	require.Equal(t, []TargetFailure{{SpaceID: "space", LogicalAccountID: "logical", TargetID: "target", TradingAccountID: "account", Error: "执行账户 account：quote unavailable"}}, snapshot.TargetErrors)
	snapshot.TargetErrors[0].Error = "changed by caller"
	require.NotEqual(t, "changed by caller", worker.Snapshot().TargetErrors[0].Error)
	bad = false
	runFull(context.Background(), worker)
	require.Empty(t, worker.Snapshot().TargetErrors)
}

// Gate 返回 false（暂停）时目标不再收敛，不触碰存储；重新返回 true 后恢复收敛。
func TestTargetWorkerGateClosedDoesNotConverge(t *testing.T) {
	targets := &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space-1", LogicalAccountID: "logical-1", Status: targetapp.StatusPending},
	}}
	converger := &logicalTargetConvergerStub{result: targetapp.Result{Status: targetapp.StatusConverged}}
	open := false
	worker := &TargetWorker{Store: targets, Executor: converger, Gate: func() bool { return open }}

	runFull(context.Background(), worker)
	runDirected(context.Background(), worker, "space-1", "logical-1")
	require.Empty(t, converger.calls, "暂停时一次收敛都不做")

	open = true
	runFull(context.Background(), worker)
	require.Equal(t, []string{"space-1/logical-1"}, converger.calls)
}

// 批量收敛中途被暂停：已经开始的那一个照常结束，后面的目标不再收敛。
func TestTargetWorkerPauseMidBatchStopsRemainingTargets(t *testing.T) {
	targets := &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space-1", LogicalAccountID: "logical-1", Status: targetapp.StatusPending},
		{SpaceID: "space-1", LogicalAccountID: "logical-2", Status: targetapp.StatusPending},
	}}
	open := true
	converger := &logicalTargetConvergerStub{result: targetapp.Result{Status: targetapp.StatusConverged}}
	converger.after = func() { open = false } // 第一个收敛结束时被暂停
	worker := &TargetWorker{Store: targets, Executor: converger, Gate: func() bool { return open }}

	runFull(context.Background(), worker)
	require.Equal(t, []string{"space-1/logical-1"}, converger.calls)
}

// 一个组合卡在交易所上，其他组合照常收敛；同一个组合收敛期间又被唤醒的，不会同时跑两次。
func TestTargetWorkerSlowTargetDoesNotBlockOthers(t *testing.T) {
	targets := &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space", LogicalAccountID: "slow", Status: targetapp.StatusPending},
		{SpaceID: "space", LogicalAccountID: "healthy", Status: targetapp.StatusPending},
	}}
	release := make(chan struct{})
	healthy := make(chan struct{}, 64)
	var slow, slowMax atomic.Int64
	worker := &TargetWorker{Store: targets, Interval: 5 * time.Millisecond, Executor: targetConvergeFunc(func(ctx context.Context, _, logical string) (targetapp.Result, error) {
		if logical == "healthy" {
			select {
			case healthy <- struct{}{}:
			default:
			}
			return targetapp.Result{Status: targetapp.StatusConverged}, nil
		}
		slowMax.Store(max(slowMax.Load(), slow.Add(1)))
		defer slow.Add(-1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return targetapp.Result{Status: targetapp.StatusConverged}, nil
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	for range 5 {
		select {
		case <-healthy:
		case <-time.After(time.Second):
			t.Fatal("卡住的组合拖住了其他组合")
		}
	}
	require.EqualValues(t, 1, slow.Load(), "卡住的组合仍在收敛")
	close(release)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.EqualValues(t, 1, slowMax.Load(), "同一个组合不会同时收敛两次")
}

// 暂停时 Quiesce 要等全部在途的收敛结束；登记在途先于暂停判断，两步之间暂停的那一笔不会再下单。
func TestTargetWorkerQuiesceWaitsForAllConvergers(t *testing.T) {
	targets := &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space", LogicalAccountID: "one", Status: targetapp.StatusPending},
		{SpaceID: "space", LogicalAccountID: "two", Status: targetapp.StatusPending},
	}}
	var open atomic.Bool
	open.Store(true)
	started, release := make(chan struct{}, 8), make(chan struct{})
	worker := &TargetWorker{Store: targets, Interval: time.Hour, Gate: open.Load, Executor: targetConvergeFunc(func(context.Context, string, string) (targetapp.Result, error) {
		started <- struct{}{}
		<-release
		return targetapp.Result{}, nil
	})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	t.Cleanup(func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) })
	<-started
	<-started
	open.Store(false)
	short, stop := context.WithTimeout(ctx, 60*time.Millisecond)
	defer stop()
	require.ErrorContains(t, worker.Quiesce(short), "2 个目标")
	close(release)
	require.NoError(t, worker.Quiesce(ctx))

	// 暂停判断看到的在途数必须已经包含自己。
	checked := &TargetWorker{Store: targets, Executor: worker.Executor}
	checked.Gate = func() bool {
		require.EqualValues(t, 1, checked.inflight.Load())
		return false
	}
	checked.converge(ctx, targetKey{"space", "one"})
	require.Zero(t, checked.inflight.Load())
}

// Quiesce 等在途的收敛（订单提交）结束；超时时报告仍有多少在途。
func TestTargetWorkerQuiesceWaitsForInflightConvergence(t *testing.T) {
	worker := &TargetWorker{}
	require.NoError(t, worker.Quiesce(context.Background()), "没有在途")

	worker.inflight.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	err := worker.Quiesce(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), "1 个目标")

	go func() {
		time.Sleep(40 * time.Millisecond)
		worker.inflight.Add(-1)
	}()
	require.NoError(t, worker.Quiesce(context.Background()), "在途结束后返回")
}

// 定时器不重算已阻塞、已收敛的目标：这些目标只在账户事实变化时重算，否则每秒都会请求报价。
func TestTargetWorkerTickerSkipsSettledTargets(t *testing.T) {
	targets := &logicalTargetStoreStub{}
	worker := &TargetWorker{Store: targets, Executor: &logicalTargetConvergerStub{wake: make(chan struct{}, 4)}}
	runActive(context.Background(), worker)
	require.ElementsMatch(t, []string{targetapp.StatusPending, targetapp.StatusConverging}, withoutExpired(targets.statuses))
	runFull(context.Background(), worker)
	require.Contains(t, targets.statuses, targetapp.StatusBlocked)
	require.Contains(t, targets.statuses, targetapp.StatusConverged)
}

type statusFilteredTargetStore struct {
	mu      sync.Mutex
	records []store.LogicalAccountTargetRecord
}

func (s *statusFilteredTargetStore) GetLogicalAccountTarget(_ context.Context, space, logical string) (store.LogicalAccountTargetRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range s.records {
		if record.SpaceID == space && record.LogicalAccountID == logical {
			return record, nil
		}
	}
	return store.LogicalAccountTargetRecord{}, gorm.ErrRecordNotFound
}

func (s *statusFilteredTargetStore) ListLogicalAccountTargets(_ context.Context, statuses ...string) ([]store.LogicalAccountTargetRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	allowed := make(map[string]struct{}, len(statuses))
	for _, status := range statuses {
		allowed[status] = struct{}{}
	}
	var out []store.LogicalAccountTargetRecord
	for _, record := range s.records {
		if len(allowed) == 0 {
			out = append(out, record)
			continue
		}
		if _, ok := allowed[record.Status]; ok {
			out = append(out, record)
		}
	}
	return out, nil
}

// runActive 只扫描 PENDING/CONVERGING，不能把不在本轮扫描范围内的 BLOCKED 目标诊断错误清掉。
func TestTargetWorkerRunActivePreservesBlockedTargetError(t *testing.T) {
	targets := &statusFilteredTargetStore{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space-1", LogicalAccountID: "logical-blocked", TargetID: "target-blocked", Status: targetapp.StatusBlocked},
		{SpaceID: "space-1", LogicalAccountID: "logical-active", TargetID: "target-active", Status: targetapp.StatusPending},
	}}
	blockedFails := true
	activeFails := true
	worker := &TargetWorker{
		Store: targets,
		Executor: targetConvergeFunc(func(_ context.Context, _, logical string) (targetapp.Result, error) {
			switch logical {
			case "logical-blocked":
				if blockedFails {
					return targetapp.Result{Status: targetapp.StatusBlocked}, &targetapp.AccountError{TradingAccountID: "account-blocked", Err: errors.New("quote unavailable")}
				}
				return targetapp.Result{Status: targetapp.StatusConverged}, nil
			case "logical-active":
				if activeFails {
					return targetapp.Result{Status: targetapp.StatusPending}, &targetapp.AccountError{TradingAccountID: "account-active", Err: errors.New("temporary error")}
				}
				return targetapp.Result{Status: targetapp.StatusConverged}, nil
			default:
				return targetapp.Result{}, nil
			}
		}),
	}

	// 全量扫描记录两个目标的错误。
	runFull(context.Background(), worker)
	require.Len(t, worker.Snapshot().TargetErrors, 2)

	// 活跃目标恢复，runActive 仅清掉活跃目标自己的错误，仍保留已阻塞目标的错误。
	activeFails = false
	runActive(context.Background(), worker)
	require.Equal(t, []TargetFailure{{
		SpaceID:          "space-1",
		LogicalAccountID: "logical-blocked",
		TargetID:         "target-blocked",
		TradingAccountID: "account-blocked",
		Error:            "执行账户 account-blocked：quote unavailable",
	}}, worker.Snapshot().TargetErrors)

	// 即使当前没有活跃目标，定时 runActive 也不能把已阻塞目标的错误清空。
	targets.mu.Lock()
	targets.records[1].Status = targetapp.StatusConverged
	targets.mu.Unlock()
	runActive(context.Background(), worker)
	require.Len(t, worker.Snapshot().TargetErrors, 1)
	require.Equal(t, "logical-blocked", worker.Snapshot().TargetErrors[0].LogicalAccountID)

	// 定向唤醒已阻塞目标并恢复成功后，其错误才被清掉。
	blockedFails = false
	runDirected(context.Background(), worker, "space-1", "logical-blocked")
	require.Empty(t, worker.Snapshot().TargetErrors)
}

// 定向唤醒只重算对应组合（含已阻塞、已收敛目标），不触发其他无关组合的重算。
func TestTargetWorkerDirectedWakeSkipsUnrelatedLogicalAccounts(t *testing.T) {
	targets := &statusFilteredTargetStore{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space-1", LogicalAccountID: "logical-1", TargetID: "target-1", Status: targetapp.StatusBlocked},
		{SpaceID: "space-1", LogicalAccountID: "logical-2", TargetID: "target-2", Status: targetapp.StatusBlocked},
		{SpaceID: "space-1", LogicalAccountID: "logical-3", TargetID: "target-3", Status: targetapp.StatusConverged},
	}}
	converger := &logicalTargetConvergerStub{
		wake:   make(chan struct{}, 8),
		result: targetapp.Result{Status: targetapp.StatusConverged},
	}
	worker := &TargetWorker{Store: targets, Executor: converger, Interval: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	t.Cleanup(func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) })

	// 等待启动时的首轮全量扫描完成，清空调用记录。
	require.Eventually(t, func() bool {
		converger.mu.Lock()
		defer converger.mu.Unlock()
		return len(converger.calls) == 3
	}, time.Second, time.Millisecond)
	converger.mu.Lock()
	converger.calls = nil
	converger.mu.Unlock()
	for len(converger.wake) > 0 {
		<-converger.wake
	}

	// 定向唤醒 logical-1：只有 logical-1 被重算，logical-2 和 logical-3 保持静默。
	worker.WakeTarget("space-1", "logical-1")
	select {
	case <-converger.wake:
	case <-time.After(time.Second):
		t.Fatal("directed wake did not converge logical-1")
	}
	require.Never(t, func() bool {
		converger.mu.Lock()
		defer converger.mu.Unlock()
		return len(converger.calls) > 1
	}, 40*time.Millisecond, 5*time.Millisecond)
	converger.mu.Lock()
	defer converger.mu.Unlock()
	require.Equal(t, []string{"space-1/logical-1"}, converger.calls)
}

func withoutExpired(statuses []string) []string {
	kept := make([]string, 0, len(statuses))
	for _, status := range statuses {
		if status != targetapp.StatusExpired {
			kept = append(kept, status)
		}
	}
	return kept
}
