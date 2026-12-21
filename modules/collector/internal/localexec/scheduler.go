package localexec

import (
	"context"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/stream"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

// Scheduler 是本地执行端的定时拉取：ingest=pull、executor=local 的数据集由它按收盘时刻触发，
// 计划从 PullStreamPlan 取（与推送分配同一条下发通道），不经过云定时器与函数环境变量。
type Scheduler struct {
	executor *Executor
	spaceID  string
	mu       sync.Mutex
	plans    map[string]*marketfetch.Plan
}

// NewScheduler 构造空间 spaceID 的定时拉取（每个空间一个，计划由该空间的 Agent 下发）；执行占用本地执行端的并发名额。
func NewScheduler(executor *Executor, spaceID string) *Scheduler {
	return &Scheduler{executor: executor, spaceID: normalizeSpace(spaceID), plans: map[string]*marketfetch.Plan{}}
}

// Apply 换成新的本地拉取计划（只取执行端为 local 的项）。按计划项名字区分：项改名交接期间同一个市场键有新旧两项，
// 旧项拉到交接点、新项从交接点起拉。
func (s *Scheduler) Apply(items []stream.PlanItem) {
	plans := map[string]*marketfetch.Plan{}
	for _, item := range items {
		if item.Executor == marketfetch.PlanExecutorLocal && item.Plan != nil {
			plans[item.Name] = item.Plan
		}
	}
	s.mu.Lock()
	s.plans = plans
	s.mu.Unlock()
}

// Run 每分钟收盘时刻对每个计划项执行一次计划（到期的频率由计划按触发时间判断）；退出前等待在途的本地拉取协程收尾。
func (s *Scheduler) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		now := time.Now()
		next := now.Truncate(time.Minute).Add(time.Minute)
		timer := time.NewTimer(next.Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		s.mu.Lock()
		plans := make(map[string]*marketfetch.Plan, len(s.plans))
		for name, plan := range s.plans {
			plans[name] = plan
		}
		s.mu.Unlock()
		for name, plan := range plans {
			name, plan := name, plan
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.run(ctx, name, plan, next)
			}()
		}
	}
}

// run 是一个计划项的一次拉取（函数名就是项名 local-<空间>-<市场键>），一轮一个链路号：号就是拼出的 RequestID。
func (s *Scheduler) run(ctx context.Context, name string, plan *marketfetch.Plan, scheduled time.Time) {
	requestID := name + "-" + scheduled.UTC().Format("200601021504")
	ctx = tracecontext.Start(ctx, requestID)
	response, err := s.executor.RunPlan(ctx, s.spaceID, plan, marketfetch.PlanRun{RequestID: requestID, FunctionName: name, Scheduled: scheduled, Entry: time.Now()})
	switch {
	case err != nil:
		log.WarnContextf(ctx, "local executor pull item=%s scheduled=%s failed: %v", name, scheduled.Format(time.RFC3339), err)
	case response != nil && !response.Success:
		log.WarnContextf(ctx, "local executor pull item=%s scheduled=%s: %s", name, scheduled.Format(time.RFC3339), response.Message)
	}
}
