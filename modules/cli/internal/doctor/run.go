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

// checkOutcome 是一项检查跑完后的结果，另外记着上游里有没有失败或无法判断的项：
// 上游已经坏了的时候，下游的同类结论不再记进根因与阻塞项，报告里只留第一现场。
type checkOutcome struct {
	result       CheckResult
	failAbove    bool
	unknownAbove bool
}

// upstream 是一项检查的上游。必需的上游没通过时这一项不探测，记为 BLOCKED；
// 可选的上游只在没通过时写进报告的 dependency_context，不拦着这一项跑。
// outcome 为 nil 表示那一项这轮没跑（--check 没选中它，或清单里没有那个组件）。
type upstream struct {
	outcome  *checkOutcome
	required bool
}

func required(outcome *checkOutcome) upstream { return upstream{outcome: outcome, required: true} }

func optional(outcome *checkOutcome) upstream { return upstream{outcome: outcome} }

// checkRun 按固定顺序攒出一份自检报告。
type checkRun struct {
	now    func() time.Time
	wanted map[string]bool // nil 表示全跑；非 nil 时只跑里面的项（--check）
	report Report
	// stopped 表示整轮时限已到，后面的项不再探测。
	stopped bool
}

func newCheckRun(now func() time.Time, wanted map[string]bool) *checkRun {
	return &checkRun{now: now, wanted: wanted, report: Report{SchemaVersion: ReportSchemaVersion, StartedAt: now().UTC()}}
}

// step 跑一项检查并记进报告：--check 没选中就跳过（返回 nil，下游当它没跑）；
// 必需上游没通过记 BLOCKED；整轮时限已到记为无法判断；其余情况执行 check。
func (r *checkRun) step(ctx context.Context, id string, upstreams []upstream, check func(context.Context) CheckResult) *checkOutcome {
	if r.wanted != nil && !r.wanted[id] {
		return nil
	}
	outcome := &checkOutcome{}
	var dependencies []DependencyContext
	blocked := false
	for _, up := range upstreams {
		if up.outcome == nil {
			continue
		}
		status := up.outcome.result.Status
		if !up.required && status == StatusPass {
			continue
		}
		dependencies = append(dependencies, DependencyContext{
			CheckID:  up.outcome.result.ID,
			Status:   status,
			Summary:  up.outcome.result.Summary,
			Required: up.required,
		})
		if !up.required {
			continue
		}
		// 上游都是前面几项固定的检查，取值只有 PASS、FAIL、UNKNOWN、BLOCKED：没通过就不再往下探测。
		blocked = blocked || status != StatusPass
		outcome.failAbove = outcome.failAbove || up.outcome.failAbove || status == StatusFail || status == StatusUnknown
		outcome.unknownAbove = outcome.unknownAbove || up.outcome.unknownAbove || status == StatusUnknown
	}
	at := r.now().UTC()
	switch {
	case blocked:
		outcome.result = CheckResult{ID: id, Status: StatusBlocked, Summary: "required dependency did not pass",
			DependencyContext: dependencies, StartedAt: at, FinishedAt: at}
	case r.stopped:
		outcome.result = CheckResult{ID: id, Status: StatusUnknown, Summary: "doctor execution deadline reached before check started",
			Error: ctx.Err().Error(), StartedAt: at, FinishedAt: at}
	default:
		outcome.result = runCheck(ctx, id, dependencies, check, r.now)
		r.stopped = ctx.Err() != nil
	}
	r.report.Checks = append(r.report.Checks, outcome.result)
	switch outcome.result.Status {
	case StatusFail:
		if !outcome.failAbove {
			r.report.RootCauseCheckIDs = append(r.report.RootCauseCheckIDs, outcome.result.ID)
		}
	case StatusUnknown:
		if !outcome.unknownAbove {
			r.report.BlockingCheckIDs = append(r.report.BlockingCheckIDs, outcome.result.ID)
		}
	}
	return outcome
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
