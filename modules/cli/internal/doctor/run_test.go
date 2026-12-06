package doctor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 单项不理超时时记为无法判断；整轮时限已到之后，剩下的项不再探测，直接记成「没来得及开始」。
func TestCheckRunGivesUpWhenTheDeadlinePasses(t *testing.T) {
	at := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	// 检查自己不理超时：一直阻塞到测试结束，这样 runCheck 里必定走超时那一支（不和检查的返回抢）。
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })

	run := newCheckRun(now, nil)
	slow := run.step(ctx, "slow", nil, func(context.Context) CheckResult {
		<-stuck
		return CheckResult{Status: StatusPass}
	})
	require.Equal(t, StatusUnknown, slow.Status)
	require.Equal(t, "check deadline exceeded", slow.Summary)
	require.Equal(t, context.DeadlineExceeded.Error(), slow.Error)

	// 上一项把整轮时限耗完了，后面的项不再执行。
	ran := false
	next := run.step(ctx, "next", nil, func(context.Context) CheckResult {
		ran = true
		return CheckResult{Status: StatusPass}
	})
	require.False(t, ran, "整轮时限已到后不再探测")
	require.Equal(t, StatusUnknown, next.Status)
	require.Equal(t, "doctor execution deadline reached before check started", next.Summary)

	report := run.finish()
	require.Equal(t, ConclusionInconclusive, report.Conclusion)
	require.Equal(t, []string{"slow", "next"}, report.BlockingCheckIDs)
	require.Empty(t, report.RootCauseCheckIDs)
}

// 上游没通过时下游记 BLOCKED，并且同类结论只记第一现场：下游的失败不再算根因。
func TestCheckRunBlocksDownstreamAndKeepsTheFirstCause(t *testing.T) {
	at := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	run := newCheckRun(func() time.Time { return at }, nil)
	ctx := context.Background()

	first := run.step(ctx, "first", nil, func(context.Context) CheckResult {
		return CheckResult{Status: StatusFail, Summary: "第一现场"}
	})
	second := run.step(ctx, "second", []upstream{required(first)}, func(context.Context) CheckResult {
		t.Fatal("上游失败后不该执行")
		return CheckResult{}
	})
	require.Equal(t, StatusBlocked, second.Status)
	require.Equal(t, []DependencyContext{{CheckID: "first", Status: StatusFail, Summary: "第一现场", Required: true}}, second.DependencyContext)

	// 可选上游没通过只写进 dependency_context，不拦着这一项跑。
	third := run.step(ctx, "third", []upstream{optional(first)}, func(context.Context) CheckResult {
		return CheckResult{Status: StatusWarn, Summary: "降级"}
	})
	require.Equal(t, StatusWarn, third.Status)
	require.Len(t, third.DependencyContext, 1)

	report := run.finish()
	require.Equal(t, ConclusionUnhealthy, report.Conclusion)
	require.Equal(t, []string{"first"}, report.RootCauseCheckIDs)
	require.Empty(t, report.BlockingCheckIDs)
}

// --check 没选中的项整项跳过，不进报告，下游也不把它写进 dependency_context。
func TestCheckRunSkipsChecksOutsideTheSelection(t *testing.T) {
	at := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	run := newCheckRun(func() time.Time { return at }, map[string]bool{"wanted": true})
	ctx := context.Background()

	skipped := run.step(ctx, "skipped", nil, func(context.Context) CheckResult {
		t.Fatal("没选中的项不该执行")
		return CheckResult{}
	})
	require.Nil(t, skipped)
	wanted := run.step(ctx, "wanted", []upstream{required(skipped)}, func(context.Context) CheckResult {
		return CheckResult{Status: StatusPass}
	})
	require.Equal(t, StatusPass, wanted.Status)
	require.Empty(t, wanted.DependencyContext)

	report := run.finish()
	require.Equal(t, ConclusionHealthy, report.Conclusion)
	require.Len(t, report.Checks, 1)
}
