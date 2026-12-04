package runtime

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 启动时运行一次，唤醒时再运行一次。
func TestPeriodicWorkerRunsAtStartAndOnWake(t *testing.T) {
	var runs atomic.Int32
	worker := &PeriodicWorker{
		Name:     "测试任务",
		Task:     func(context.Context) error { runs.Add(1); return nil },
		Interval: time.Hour,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	require.Eventually(t, func() bool { return runs.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	worker.Wake()
	require.Eventually(t, func() bool { return runs.Load() == 2 }, 2*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

// Gate 返回 false（系统或手动暂停、恢复追赶、重置）时不运行。
func TestPeriodicWorkerHonoursTheLifecycleGate(t *testing.T) {
	var runs atomic.Int32
	var open atomic.Bool
	worker := &PeriodicWorker{
		Task:     func(context.Context) error { runs.Add(1); return nil },
		Interval: time.Hour,
		Gate:     open.Load,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	worker.Wake()
	time.Sleep(50 * time.Millisecond)
	require.Zero(t, runs.Load(), "Gate 返回 false 时启动和唤醒都不运行")
	open.Store(true)
	worker.Wake()
	require.Eventually(t, func() bool { return runs.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	cancel()
	<-done
}

func TestPeriodicWorkerWithoutATaskReportsConfigError(t *testing.T) {
	require.ErrorIs(t, (&PeriodicWorker{}).Run(context.Background()), errPeriodicWorkerConfig)
}

// WakeOnce 对每个不同的键最多唤醒一次。
func TestPeriodicWorkerWakeOnceDeduplicatesByKey(t *testing.T) {
	var runs atomic.Int32
	worker := &PeriodicWorker{
		Task:     func(context.Context) error { runs.Add(1); return nil },
		Interval: time.Hour,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	require.Eventually(t, func() bool { return runs.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	worker.WakeOnce("account-a")
	require.Eventually(t, func() bool { return runs.Load() == 2 }, 2*time.Second, 5*time.Millisecond)
	worker.WakeOnce("account-a")
	worker.WakeOnce("account-a")
	time.Sleep(50 * time.Millisecond)
	require.EqualValues(t, 2, runs.Load(), "同一个键再次调用不再唤醒")
	worker.WakeOnce("account-b")
	require.Eventually(t, func() bool { return runs.Load() == 3 }, 2*time.Second, 5*time.Millisecond)
	cancel()
	<-done
}
