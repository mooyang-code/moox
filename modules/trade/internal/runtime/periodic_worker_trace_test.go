package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/mooyang-code/moox/packages/tracecontext/tracetest"
	"github.com/stretchr/testify/require"
)

// 定时任务每次运行是一轮：任务与它失败时的日志同号，启动时那一轮与唤醒的那一轮号不同。
func TestPeriodicWorkerStartsTracePerRun(t *testing.T) {
	logs := tracetest.Observe(t)
	traces := make(chan string, 4)
	worker := &PeriodicWorker{Name: "测试任务", Interval: time.Hour, Task: func(ctx context.Context) error {
		traces <- tracecontext.FromContext(ctx)
		return errors.New("boom")
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = worker.Run(ctx)
	}()
	// 在 tracetest.Observe 恢复默认 logger 之前停掉协程，避免提前失败时残留并发写日志。
	t.Cleanup(func() {
		cancel()
		<-done
	})
	receive := func() string {
		select {
		case id := <-traces:
			return id
		case <-time.After(time.Second):
			t.Fatal("等不到定时任务运行")
			return ""
		}
	}
	first := receive()
	worker.Wake()
	second := receive()
	// runOnce 仅在 ctx.Err() == nil 时记录失败日志；必须等两轮失败日志都写出后再 cancel，
	// 避免第二轮 Task 刚发出 trace 就被 cancel 抢先，导致第二轮日志被静默跳过。
	require.Eventually(t, func() bool {
		return logs.FilterMessageSnippet("测试任务有失败").Len() >= 2
	}, time.Second, time.Millisecond, "两轮失败日志应在取消前写出")
	cancel()
	<-done

	if !tracecontext.Valid(first) || !tracecontext.Valid(second) || first == second {
		t.Fatalf("相邻两轮应各有一个不同的号：%q %q", first, second)
	}
	var got [][]string
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, "测试任务有失败") {
			got = append(got, tracetest.Values(entry, tracecontext.Field))
		}
	}
	if len(got) != 2 || len(got[0]) != 1 || got[0][0] != first || len(got[1]) != 1 || got[1][0] != second {
		t.Fatalf("每轮失败的日志应只带这一轮的号：%v（第一轮 %s，第二轮 %s）", got, first, second)
	}
}
