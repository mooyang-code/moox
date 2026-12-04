package stream

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/stretchr/testify/require"
)

// traceCommitter 记下每次提交的批次与上下文里的追踪号；fail 里的批次先失败对应的次数。
type traceCommitter struct {
	mu      sync.Mutex
	fail    map[string]int
	batches []string
	traces  []string
}

func (c *traceCommitter) CommitPeriod(ctx context.Context, batch marketfetch.KlineBatch) (marketfetch.KlineCommitResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batches = append(c.batches, batch.BatchID)
	c.traces = append(c.traces, tracecontext.FromContext(ctx))
	if c.fail[batch.BatchID] > 0 {
		c.fail[batch.BatchID]--
		return marketfetch.KlineCommitResult{}, context.DeadlineExceeded
	}
	return marketfetch.KlineCommitResult{}, nil
}

func (c *traceCommitter) snapshot() ([]string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.batches...), append([]string(nil), c.traces...)
}

// hasActiveTimer 报告假时钟里是否有还没触发、也没停掉的定时器。
func (c *FakeClock) hasActiveTimer() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, timer := range c.timers {
		if !timer.stopped {
			return true
		}
	}
	return false
}

// 提交队列一个作业一轮：同一作业失败后的重试沿用它的号，下一个作业换新号。
func TestCommitQueueKeepsTracePerJobAcrossRetries(t *testing.T) {
	clock := NewFakeClock(closeAt)
	queue := NewCommitQueue(clock)
	committer := &traceCommitter{fail: map[string]int{"1h": 1}}
	done := make(chan string, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go queue.Run(ctx)
	queue.submit(&commitJob{committer: committer, batch: marketfetch.KlineBatch{BatchID: "1h"}, deadline: closeAt.Add(8 * time.Second), step: time.Hour, done: func(commitOutcome) { done <- "1h" }})
	require.Eventually(t, func() bool { batches, _ := committer.snapshot(); return len(batches) == 1 }, time.Second, time.Millisecond)
	queue.submit(&commitJob{committer: committer, batch: marketfetch.KlineBatch{BatchID: "1m"}, deadline: closeAt.Add(5 * time.Second), step: time.Minute, done: func(commitOutcome) { done <- "1m" }})
	require.Equal(t, "1m", <-done)
	// 等队列登记好重试定时器再推进：推进若发生在登记之前，定时器落在推进后的当前时刻，假时钟不会再触发它。
	require.Eventually(t, func() bool { return clock.hasActiveTimer() }, time.Second, time.Millisecond)
	clock.Advance(commitRetryInterval)
	select {
	case got := <-done:
		require.Equal(t, "1h", got)
	case <-time.After(5 * time.Second):
		t.Fatal("重试的 1h 作业 5 秒内没有完成")
	}

	batches, traces := committer.snapshot()
	require.Equal(t, []string{"1h", "1m", "1h"}, batches)
	for _, id := range traces {
		require.True(t, tracecontext.Valid(id), "每次提交都带号")
	}
	require.Equal(t, traces[0], traces[2], "同一作业的重试沿用第一次尝试的号")
	require.NotEqual(t, traces[0], traces[1], "不同作业的号不同")
}
