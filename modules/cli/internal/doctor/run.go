package doctor

import (
	"context"
	"time"
)

// 自检的时限：单项最多 checkTimeout，整轮最多 bootstrapTotalTimeout；
// 单项超时记为无法判断，整轮超时后剩下的项不再探测。
const (
	checkTimeout          = 5 * time.Second
	bootstrapTotalTimeout = 2 * time.Minute
)

// upstream 是一项检查的上游。必需的上游没通过时这一项不探测，记为 BLOCKED；
// 可选的上游只在没通过时写进报告的 dependency_context，不拦着这一项跑。
// result 为 nil 表示那一项这轮没跑（--check 没选中它，或清单里没有那个组件）。
type upstream struct {
	result   *CheckResult
	required bool
}

func required(result *CheckResult) upstream { return upstream{result: result, required: true} }

func optional(result *CheckResult) upstream { return upstream{result: result} }

// checkRun 按固定顺序攒出一份自检报告。
type checkRun struct {
	now    func() time.Time
	wanted map[string]bool // nil 表示全跑；非 nil 时只跑里面的项（--check）
	report Report
}

func newCheckRun(now func() time.Time, wanted map[string]bool) *checkRun {
	return &checkRun{now: now, wanted: wanted, report: Report{SchemaVersion: ReportSchemaVersion, StartedAt: now().UTC()}}
}

// step 跑一项检查并记进报告：--check 没选中就跳过（返回 nil，下游当它没跑）；
// 必需上游没通过记 BLOCKED；整轮时限已到记为无法判断（整轮超时之后，上游没通过的仍先记 BLOCKED）；
// 其余情况执行 check。
// 只有真跑过的项才可能是 FAIL 或 UNKNOWN，而真跑过就说明必需上游全通过了，所以根因与阻塞项直接按本项的
// 结论记：上游坏了的下游一律是 BLOCKED，不会和第一现场重复。
func (r *checkRun) step(ctx context.Context, id string, upstreams []upstream, check func(context.Context) CheckResult) *CheckResult {
	if r.wanted != nil && !r.wanted[id] {
		return nil
	}
	var dependencies []DependencyContext
	blocked := false
	for _, up := range upstreams {
		if up.result == nil {
			continue
		}
		status := up.result.Status
		if !up.required && status == StatusPass {
			continue
		}
		dependencies = append(dependencies, DependencyContext{
			CheckID:  up.result.ID,
			Status:   status,
			Summary:  up.result.Summary,
			Required: up.required,
		})
		// 上游都是前面几项固定的检查，取值只有 PASS、FAIL、UNKNOWN、BLOCKED：没通过就不再往下探测。
		blocked = blocked || (up.required && status != StatusPass)
	}
	at := r.now().UTC()
	var result CheckResult
	switch {
	case blocked:
		result = CheckResult{ID: id, Status: StatusBlocked, Summary: "required dependency did not pass",
			DependencyContext: dependencies, StartedAt: at, FinishedAt: at}
	case ctx.Err() != nil:
		result = CheckResult{ID: id, Status: StatusUnknown, Summary: "doctor execution deadline reached before check started",
			Error: ctx.Err().Error(), StartedAt: at, FinishedAt: at}
	default:
		result = runCheck(ctx, id, dependencies, check, r.now)
	}
	r.report.Checks = append(r.report.Checks, result)
	switch result.Status {
	case StatusFail:
		r.report.RootCauseCheckIDs = append(r.report.RootCauseCheckIDs, result.ID)
	case StatusUnknown:
		r.report.BlockingCheckIDs = append(r.report.BlockingCheckIDs, result.ID)
	}
	return &result
}

// finish 收尾：有根因就是故障，只有判断不了的项就是结论不确定，其余看有没有降级项。
func (r *checkRun) finish() Report {
	r.report.FinishedAt = r.now().UTC()
	switch {
	case len(r.report.RootCauseCheckIDs) > 0:
		r.report.Conclusion = ConclusionUnhealthy
	case len(r.report.BlockingCheckIDs) > 0:
		r.report.Conclusion = ConclusionInconclusive
	default:
		r.report.Conclusion = ConclusionHealthy
		for _, check := range r.report.Checks {
			if check.Status == StatusWarn {
				r.report.Conclusion = ConclusionDegraded
				break
			}
		}
	}
	return r.report
}

// runCheck 执行一项检查，最多等 checkTimeout：检查自己不理超时时这里也不跟着等，记为无法判断。
func runCheck(parent context.Context, id string, dependencies []DependencyContext, check func(context.Context) CheckResult, now func() time.Time) CheckResult {
	ctx, cancel := context.WithTimeout(parent, checkTimeout)
	defer cancel()
	startedAt := now().UTC()
	done := make(chan CheckResult, 1)
	go func() { done <- check(ctx) }()
	select {
	case result := <-done:
		result.ID = id
		result.StartedAt, result.FinishedAt = startedAt, now().UTC()
		result.DependencyContext = dependencies
		return result
	case <-ctx.Done():
		return CheckResult{ID: id, Status: StatusUnknown, Summary: "check deadline exceeded", Error: ctx.Err().Error(),
			DependencyContext: dependencies, StartedAt: startedAt, FinishedAt: now().UTC()}
	}
}
