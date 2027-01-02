package engine

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/pipeline"
	"github.com/mooyang-code/moox/modules/factor/internal/recalcexec"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"github.com/stretchr/testify/require"
)

// startRunningModule 让测试运行时的任务能计算：窗口载入、检查通过（模块本来就在运行）。
func startRunningModule(t *testing.T, r *Runtime) {
	t.Helper()
	r.writes = newInflight()
	require.NoError(t, r.preload.PrepareTask(context.Background(), "ftask_a"))
	require.True(t, r.gate("ftask_a"))
}

// 暂停等在途的写结果操作结束才算收敛：登记之后的写操作没有结束时，Quiesce 一直等；结束后才写入收敛证据。
func TestPauseWaitsForRegisteredWritesBeforeQuiesced(t *testing.T) {
	r, _ := newLifecycleRuntime(t)
	startRunningModule(t, r)
	ctx := context.Background()

	release, ok := r.beginWrite(ctx, "ftask_a", true, false)
	require.True(t, ok)

	done := make(chan lifecycle.State, 1)
	go func() {
		state, _ := r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause})
		done <- state
	}()
	require.Eventually(t, func() bool { return !r.life.Running() }, 5*time.Second, 5*time.Millisecond)
	select {
	case <-done:
		t.Fatal("在途操作还没结束，暂停不应返回收敛")
	case <-time.After(100 * time.Millisecond):
	}
	require.False(t, r.life.State().Quiesced())

	release()
	select {
	case state := <-done:
		require.True(t, state.Quiesced())
	case <-time.After(5 * time.Second):
		t.Fatal("在途操作结束后暂停应当收敛")
	}
	require.Equal(t, "paused", r.lifecycleStatus().Stage)
}

// 暂停之后：新的写操作被拒绝且不留在途登记；不领取补算。
func TestPausedModuleRejectsWritesAndLeases(t *testing.T) {
	r, _ := newLifecycleRuntime(t)
	startRunningModule(t, r)
	ctx := context.Background()
	_, err := r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause})
	require.NoError(t, err)

	_, ok := r.beginWrite(ctx, "ftask_a", true, true)
	require.False(t, ok)
	require.Zero(t, r.writes.count(""), "被拒绝的操作不留登记")
	require.False(t, r.pullAllowed())

	client := &jobClientFake{job: testJob("BTC"), found: true}
	loop := &recalcLoop{client: client, executor: recalcexec.NewExecutor(&planRecorder{}), source: &sourceFake{}, poll: time.Millisecond,
		pullAllowed: r.pullAllowed, moduleOpen: r.moduleRunning, pulling: func() func() { return r.writes.enter("") }}
	found, err := loop.RunOnce(ctx)
	require.NoError(t, err)
	require.False(t, found)
	require.Zero(t, client.pulled, "暂停期间不领取补算")
}

// 模块暂停时补算作业立刻放弃并归还，不占着作业等恢复（放行后重新领取）；任务未就绪时的等待重试仍然保留。
func TestRecalcJobIsAbandonedWhenTheModulePauses(t *testing.T) {
	r, _ := newLifecycleRuntime(t)
	startRunningModule(t, r)
	ctx := context.Background()
	client := &jobClientFake{job: testJob("BTC"), found: true}
	runner := &planRecorder{out: pipeline.Outcome{Status: "complete"}}
	executor := recalcexec.NewExecutor(runner, recalcexec.WithChunkPeriods(2),
		recalcexec.WithWriteScope(func(ctx context.Context, taskID string) (func(), bool) {
			return r.beginWrite(ctx, taskID, true, true)
		}))
	loop := &recalcLoop{client: client, executor: executor, source: &sourceFake{}, poll: time.Millisecond,
		gateWait: 5 * time.Second, gateRetry: time.Millisecond,
		pullAllowed: r.pullAllowed, moduleOpen: r.moduleRunning, pulling: func() func() { return r.writes.enter("") }}

	// 第一块跑完后暂停模块，下一块不允许写；作业不能一直等到模块恢复。
	var chunks int
	pauseDone := make(chan struct{})
	loop.executor = recalcexec.NewExecutor(&hookRunner{inner: runner, after: func() {
		chunks++
		if chunks == 1 {
			// 暂停命令要等这一块的在途登记结束才返回，所以放在后台，只等它先切到暂停。
			go func() {
				defer close(pauseDone)
				_, _ = r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause})
			}()
			require.Eventually(t, func() bool { return !r.life.Running() }, 5*time.Second, time.Millisecond)
		}
	}}, recalcexec.WithChunkPeriods(2),
		recalcexec.WithWriteScope(func(ctx context.Context, taskID string) (func(), bool) {
			return r.beginWrite(ctx, taskID, true, true)
		}))

	started := time.Now()
	found, err := loop.RunOnce(ctx)
	require.NoError(t, err)
	require.False(t, found, "不允许写时按没有任务处理")
	require.Less(t, time.Since(started), 2*time.Second, "不等待模块恢复")
	require.Len(t, runner.plans, 1, "暂停之后没有再写任何分块")
	require.NotContains(t, reportedStatuses(client), jobStatusFailed)
	statuses := reportedStatuses(client)
	require.Equal(t, jobStatusQueued, statuses[len(statuses)-1], "放弃的作业要归还，不等作业租约过期")
	<-pauseDone // 暂停命令还会写生命周期状态文件：等它结束，临时目录才能干净清理
}

// 暂停前领取的作业还在补历史（不在在途登记里）时模块暂停、收敛、恢复进入追赶：catchupGate 允许写分块，
// 但恢复追赶期间不续跑补算作业，补历史结束后作业直接归还，一个分块都不写。
func TestJobPulledBeforePauseDoesNotContinueDuringCatchup(t *testing.T) {
	r, _ := newLifecycleRuntime(t)
	startRunningModule(t, r)
	ctx := context.Background()
	client := &jobClientFake{job: testJob("BTC"), found: true}
	runner := &planRecorder{out: pipeline.Outcome{Status: "complete"}}
	executor := recalcexec.NewExecutor(runner, recalcexec.WithChunkPeriods(2),
		recalcexec.WithWriteScope(func(ctx context.Context, taskID string) (func(), bool) {
			return r.beginWrite(ctx, taskID, true, true)
		}))
	inHistory, unblock := make(chan struct{}), make(chan struct{})
	loop := &recalcLoop{client: client, executor: executor, source: &sourceFake{}, poll: time.Millisecond,
		gateWait: 5 * time.Second, gateRetry: time.Millisecond,
		pullAllowed: r.pullAllowed, moduleOpen: r.moduleRunning, pulling: func() func() { return r.writes.enter("") },
		history: func(context.Context, domain.EngineTask, []string, int) error {
			close(inHistory)
			<-unblock
			return nil
		}}
	type outcome struct {
		found bool
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		found, err := loop.RunOnce(ctx)
		result <- outcome{found, err}
	}()
	<-inHistory
	state, err := r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause})
	require.NoError(t, err)
	require.True(t, state.Quiesced(), "补历史不在在途登记里，暂停立即收敛")
	_, err = r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdResume, ManualRelease: true})
	require.NoError(t, err)
	require.True(t, r.catchupGate("ftask_a"), "恢复追赶期间允许写分块")
	require.False(t, r.pullAllowed())

	started := time.Now()
	close(unblock)
	got := <-result
	require.NoError(t, got.err)
	require.False(t, got.found)
	require.Less(t, time.Since(started), 2*time.Second, "不等模块回到运行")
	require.Empty(t, runner.plans, "恢复追赶期间不续跑暂停前领取的作业")
	require.Equal(t, []string{jobStatusQueued}, reportedStatuses(client), "作业被归还")
}

type hookRunner struct {
	inner *planRecorder
	after func()
}

func (h *hookRunner) Run(ctx context.Context, plan pipeline.Plan) (pipeline.Outcome, error) {
	out, err := h.inner.Run(ctx, plan)
	h.after()
	return out, err
}

func reportedStatuses(c *jobClientFake) []string {
	var out []string
	for _, r := range c.reports {
		out = append(out, r.status)
	}
	return out
}

// 追赶前置条件：恢复开始之后**发出**的目录同步请求成功过才允许追赶写；暂停前发出、恢复后才到达的旧响应不算。
func TestCatchupWaitsForACatalogSyncAfterResume(t *testing.T) {
	r, _ := newLifecycleRuntime(t)
	startRunningModule(t, r)
	ctx := context.Background()
	client := &gatedCatalogClient{release: make(chan struct{}), started: make(chan struct{}, 2)}
	r.syncer = &catalogSyncer{client: client, cache: r.catalog, kick: make(chan struct{}, 1), now: time.Now}

	// 暂停前发出一个请求，响应被卡住。
	oldDone := make(chan error, 1)
	go func() { oldDone <- r.syncer.SyncOnce(ctx) }()
	<-client.started

	_, err := r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause})
	require.NoError(t, err)
	time.Sleep(5 * time.Millisecond)
	_, err = r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdResume, ManualRelease: true})
	require.NoError(t, err)

	// 旧响应在恢复之后才到达并被应用：不能满足前置条件。
	client.release <- struct{}{}
	require.NoError(t, <-oldDone)
	require.NotEmpty(t, r.catchupPrecondition("ftask_a"), "恢复前发出的请求，响应晚到也不算")
	require.False(t, r.catchupGate("ftask_a"))
	require.NotEmpty(t, r.lifecycleStatus().CatchupBlocked)
	select {
	case <-r.syncer.kick:
	default:
		t.Fatal("恢复时应请求一次目录同步")
	}

	// 恢复之后发出的请求成功：放行追赶。
	time.Sleep(5 * time.Millisecond)
	go func() { client.release <- struct{}{} }()
	require.NoError(t, r.syncer.SyncOnce(ctx))
	require.Empty(t, r.catchupPrecondition("ftask_a"))
	require.True(t, r.catchupGate("ftask_a"))
	require.Empty(t, r.lifecycleStatus().CatchupBlocked)
}

// gatedCatalogClient 的 SyncCatalog 发出请求后等 release，用来构造“响应晚到”。
type gatedCatalogClient struct {
	release chan struct{}
	started chan struct{}
}

func (g *gatedCatalogClient) SyncCatalog(ctx context.Context, _ string) (CatalogSnapshot, error) {
	g.started <- struct{}{}
	select {
	case <-g.release:
	case <-ctx.Done():
		return CatalogSnapshot{}, ctx.Err()
	}
	return CatalogSnapshot{NotModified: true}, nil
}

// 未暂停时上报的状态只有阶段。
func TestLifecycleStatusWithoutPause(t *testing.T) {
	r, _ := newLifecycleRuntime(t)
	startRunningModule(t, r)
	st := r.lifecycleStatus()
	require.True(t, st.PausedSince.IsZero())
	require.Equal(t, domain.EngineLifecycle{Stage: st.Stage}, st)
}

// 1D-7：补算分块正在避让窗口或分批写入中等待时触发模块暂停，暂停取消信号立即唤醒并中断分块，
// 释放在途写计数让暂停快速收敛，作业以 queued 归还而不是标为 failed。
func TestPauseCancelsInflightRecalcChunkAndQuiescesPromptly(t *testing.T) {
	r, _ := newLifecycleRuntime(t)
	startRunningModule(t, r)
	ctx := context.Background()

	client := &jobClientFake{job: testJob("BTC"), found: true}
	entered := make(chan struct{})
	var calls int
	blockingRunner := runnerFunc(func(runCtx context.Context, _ pipeline.Plan) (pipeline.Outcome, error) {
		calls++
		close(entered)
		<-runCtx.Done()
		return pipeline.Outcome{}, runCtx.Err()
	})
	executor := recalcexec.NewExecutor(blockingRunner,
		recalcexec.WithChunkPeriods(2),
		recalcexec.WithWriteScope(func(ctx context.Context, taskID string) (func(), bool) {
			return r.beginWrite(ctx, taskID, true, true)
		}),
		recalcexec.WithPauseSignal(r.pauseSig.signal),
	)
	loop := &recalcLoop{
		client: client, executor: executor, source: &sourceFake{}, poll: time.Millisecond,
		gateWait: 5 * time.Second, gateRetry: time.Millisecond,
		pullAllowed: r.pullAllowed, moduleOpen: r.moduleRunning,
		pulling: func() func() { return r.writes.enter("") },
	}

	type runOutcome struct {
		found bool
		err   error
	}
	runDone := make(chan runOutcome, 1)
	go func() {
		found, err := loop.RunOnce(ctx)
		runDone <- runOutcome{found, err}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("等待补算分块开始执行超时")
	}

	started := time.Now()
	state, err := r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause})
	require.NoError(t, err)
	require.Less(t, time.Since(started), 2*time.Second, "暂停应立即取消在途补算分块并收敛")
	require.True(t, state.Quiesced(), "取消后在途写计数归零，暂停立即收敛")

	got := <-runDone
	require.NoError(t, got.err)
	require.False(t, got.found)
	require.Equal(t, 1, calls, "被暂停取消的分块不得重试")
	statuses := reportedStatuses(client)
	require.NotContains(t, statuses, jobStatusFailed, "暂停中断不能把补算作业标为 failed")
	require.Equal(t, []string{jobStatusQueued}, statuses, "作业应归还为 queued 以便恢复后继续")
}

// 1D-7：高频并发暂停与恢复交错下，pauseSignal 在持锁期间读取最新生命周期阶段，
// 结束后通道开关状态始终与 r.life.Stage() 严格一致，不会卡死在过期暂停态或漏取消。
func TestPauseSignalStaysConsistentUnderConcurrentPauseResume(t *testing.T) {
	r, _ := newLifecycleRuntime(t)
	startRunningModule(t, r)
	ctx := context.Background()

	assertMatchesStage := func(label string) {
		t.Helper()
		wantPaused := r.life.Stage() == lifecycle.StagePaused
		select {
		case <-r.pauseSig.signal():
			require.True(t, wantPaused, "%s：生命周期已非暂停（%s），但 pauseSig 仍处于关闭态", label, r.life.Stage())
		default:
			require.False(t, wantPaused, "%s：生命周期处于暂停，但 pauseSig 未关闭", label)
		}
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if (id+i)%2 == 0 {
					_, _ = r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause})
				} else {
					_, _ = r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdResume})
				}
				_ = r.pauseSig.signal()
			}
		}(g)
	}
	wg.Wait()
	assertMatchesStage("并发暂停/恢复结束后")

	// 显式收尾到暂停再恢复到运行，确认状态机与 pauseSig 仍能正常切换。
	_, err := r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdPause})
	require.NoError(t, err)
	assertMatchesStage("显式暂停后")

	_, err = r.life.Execute(ctx, lifecycle.Request{Command: lifecycle.CmdResume})
	require.NoError(t, err)
	assertMatchesStage("显式恢复后")
}
