package runtime

import (
	"context"
	"testing"
	"time"

	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// 同一个目标反复收敛时，定时唤醒按目标去重，不会每次唤醒都多挂一个定时器。
func TestScheduleRetryKeepsOneTimerPerTarget(t *testing.T) {
	worker := &TargetWorker{}
	for range 100 {
		worker.scheduleRetry("space-1", "logical-1", time.Hour)
	}
	worker.scheduleRetry("space-1", "logical-2", time.Hour)

	worker.retryMu.Lock()
	defer worker.retryMu.Unlock()
	require.Len(t, worker.retryTimers, 2)
	for _, timer := range worker.retryTimers {
		timer.Stop()
	}
}

// Run 退出时必须停掉并清空所有待触发的 retryTimers。
func TestTargetWorkerRunStopsAndClearsRetryTimersOnExit(t *testing.T) {
	targets := &logicalTargetStoreStub{records: []store.LogicalAccountTargetRecord{
		{SpaceID: "space-1", LogicalAccountID: "logical-1", Status: targetapp.StatusPending},
	}}
	worker := &TargetWorker{
		Store:    targets,
		Interval: time.Hour,
		Executor: targetConvergeFunc(func(context.Context, string, string) (targetapp.Result, error) {
			return targetapp.Result{Status: targetapp.StatusConverging, RetryAfter: time.Hour}, nil
		}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()

	require.Eventually(t, func() bool {
		worker.retryMu.Lock()
		defer worker.retryMu.Unlock()
		return len(worker.retryTimers) == 1
	}, time.Second, time.Millisecond)

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	worker.retryMu.Lock()
	defer worker.retryMu.Unlock()
	require.Empty(t, worker.retryTimers)
}
