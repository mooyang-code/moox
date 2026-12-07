package trigger

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/pool"
	"github.com/mooyang-code/moox/modules/strategy/internal/readiness"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// 本文件是策略池的实时求值（设计 3.5）：每个成员各自做就绪判断、读自己的输入、独立求值，再由 pool.Step 分配资金并合成池目标。

// processedThrough 是实例已处理到的那一期：最近处理的一期；策略池再加上预热终点，两者取晚的。
// 补处理与补记都只看它之后的期，预热窗口里等待期间记下的到达事件不会被当作还没处理。
func processedThrough(rt *runtime, latest store.Result, hasLatest bool) time.Time {
	var through time.Time
	if hasLatest {
		through = latest.BarEndTime
	}
	if rt.pool != nil && rt.pool.warmedThrough.After(through) {
		through = rt.pool.warmedThrough
	}
	return through
}

// checkPoolReady 对每个成员各自做就绪判断（只看它自己用到的市场与因子，相邻周期的核对也按成员的 View 与因子），
// 池自己的结论只在所有成员都没通过时才有原因：取需要人工处理的原因优先，否则取第一个成员的原因。
func (h *Handler) checkPoolReady(ctx context.Context, p *periodContext) (mergedReadiness, error) {
	rt := p.runtime
	out := mergedReadiness{Members: make(map[string]mergedReadiness, len(rt.pool.members)), Results: map[string]readiness.Result{}, Unavailable: map[string]string{}}
	calendar, bar := rt.resolved.Calendar, rt.resolved.Bar
	for _, member := range rt.pool.members {
		var adjacent *store.InputRecord
		if len(member.Resolved.PreviousFactors) > 0 {
			previousEnd, err := advance(calendar, bar, p.boundary.BarEnd, -1)
			if err != nil {
				out.Members[member.ID] = mergedReadiness{Reason: upstream.SkipConfigError, Detail: err.Error()}
				continue
			}
			_, record, found, err := h.Store.AdjacentRecord(ctx, p.instance.InstanceID, member.Resolved.DatasetIDs(), bar, calendar, previousEnd, member.Resolved.PreviousFactors, rt.sessionID)
			if err != nil {
				return mergedReadiness{}, err
			}
			if found {
				adjacent = &record
			}
		}
		out.Members[member.ID] = h.checkReadyFor(p, member.Resolved, adjacent)
	}
	failed := 0
	for _, member := range rt.pool.members {
		if out.Members[member.ID].Reason != "" {
			failed++
		}
	}
	if failed == len(rt.pool.members) {
		id, reason, _ := rt.pool.config.PickSkipReason(func(id string) string { return out.Members[id].Reason })
		out.Reason, out.Detail = reason, fmt.Sprintf("成员 %s：%s", id, out.Members[id].Detail)
		p.memberResults = make([]pool.MemberResult, 0, len(rt.pool.members))
		for _, member := range rt.pool.members {
			ready := out.Members[member.ID]
			p.memberResults = append(p.memberResults, pool.MemberResult{ID: member.ID, Reason: ready.Reason, Detail: ready.Detail})
		}
	}
	return out, nil
}

// evaluatePool 读取各成员的输入并独立求值，再交给 pool.Step。成员本期没通过（就绪判断没过、输入配置类问题、求值被跳过）时
// 沿用它上一期的目标权重；基础设施错误按（事件, 实例）计尝试预算，与普通策略一致。
// 返回值与 evaluate 一致：非空 skip 表示本期没有可用输入、还没落库；decision 与 skip 都为 nil 表示本期已作为 skipped 落库。
func (h *Handler) evaluatePool(ctx context.Context, p *periodContext, key string, ready mergedReadiness) (*engine.Decision, input.Loaded, *upstream.SkipError, error) {
	rt := p.runtime
	evalStart := h.now()
	defer func() { p.timing.eval = h.now().Sub(evalStart) }()
	previous, ok, err := h.previousState(ctx, p)
	if err != nil || !ok {
		return nil, input.Loaded{}, nil, err
	}
	results := make([]pool.MemberResult, len(rt.pool.members))
	var steps []input.Step
	runStart := h.now()
	for i, member := range rt.pool.members {
		memberReady := ready.Members[member.ID]
		if memberReady.Reason != "" {
			results[i] = pool.MemberResult{ID: member.ID, Reason: memberReady.Reason, Detail: memberReady.Detail}
			continue
		}
		loaded, skip, terminal, err := h.loadInput(ctx, p, key, member.Resolved, rt.pool.programs[i], memberReady, previous.Members[member.ID])
		if terminal || err != nil {
			return nil, input.Loaded{}, nil, err
		}
		if skip != nil {
			results[i] = pool.MemberResult{ID: member.ID, Reason: skip.Reason, Detail: skip.Detail}
			continue
		}
		steps = append(steps, loaded.Steps...)
		decision, err := engine.Evaluate(rt.pool.programs[i], loaded.Frame, previous.Members[member.ID])
		if err != nil {
			results[i] = pool.MemberResult{ID: member.ID, Reason: upstream.SkipConfigError, Detail: err.Error()}
			continue
		}
		results[i] = pool.MemberResult{ID: member.ID, Decision: &decision}
	}
	p.timing.evalRun = h.now().Sub(runStart)
	var prices, funding map[string]float64
	// 没有任何成员通过时 pool.Step 直接给出跳过决策，用不上价格与资金费：这一期不读 Storage，
	// 免得白读一次，也免得读取抖动把本该直接落库的 skipped 放大成重试失败。
	if pool.AnyPassed(results) {
		keys, err := pool.PriceKeys(previous, results)
		if err != nil {
			return nil, input.Loaded{}, nil, h.commitSkipped(ctx, p, upstream.SkipConfigError, err.Error())
		}
		skip, terminal, err := h.withReads(ctx, p, key, func() error {
			var readErr error
			prices, funding, readErr = p.loader.LoadPrices(ctx, p.instance.SpaceID, rt.resolved, input.Bar{BarStart: p.boundary.StorageStart}, keys, rt.pool.config.Spec.Fees.FundingColumn)
			return readErr
		})
		if terminal || err != nil {
			return nil, input.Loaded{}, nil, err
		}
		if skip != nil {
			return nil, input.Loaded{}, skip, nil
		}
	}
	stepStart := h.now()
	decision, err := pool.Step(rt.pool.config, previous, pool.Input{BarIndex: p.boundary.BarIndex, Prices: prices, Funding: funding, Members: results})
	p.timing.evalRun += h.now().Sub(stepStart)
	if err != nil {
		return nil, input.Loaded{}, nil, h.commitSkipped(ctx, p, upstream.SkipConfigError, err.Error())
	}
	return &decision, input.Loaded{Boundary: p.boundary, Steps: steps}, nil, nil
}

// carriedSummary 是策略池 skipped 记录里写的摘要与需要人工处理的成员列表：成员的状态与原因（就绪判断或求值阶段各成员的原因；
// 没有逐成员原因时所有成员都记这条跳过原因），账本与比例取实例当前的规则状态（跳过的期不动它）。普通策略写空对象；池的状态读不到或无法解析时按空状态写摘要。
func (h *Handler) carriedSummary(ctx context.Context, p *periodContext, reason, detail string) (json.RawMessage, []string, error) {
	rt := p.runtime
	if rt.pool == nil {
		return json.RawMessage(`{}`), nil, nil
	}
	var previous engine.State
	row, found, err := h.Store.GetState(ctx, p.instance.InstanceID)
	if err != nil {
		return nil, nil, err
	}
	if found && row.SessionID == rt.sessionID {
		if err := json.Unmarshal(row.StateJSON, &previous); err != nil {
			previous = engine.State{}
		}
	}
	results := p.memberResults
	if len(results) == 0 {
		for _, member := range rt.pool.members {
			results = append(results, pool.MemberResult{ID: member.ID, Reason: reason, Detail: detail})
		}
	}
	summary, err := pool.SkippedSummary(rt.pool.config, previous, results)
	if err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(engine.Summary{Rules: map[string]engine.RuleSummary{}, Notes: []string{detail}, Pool: summary})
	if err != nil {
		return nil, nil, err
	}
	return raw, degradedPoolMembers(summary), nil
}

// degradedMembers 返回带需要人工处理的原因的池成员（成员 id：原因）：成员本期没通过的原因在 degradingReasons 里。普通策略与没有这类成员时为空。
func degradedMembers(decision engine.Decision) []string {
	return degradedPoolMembers(decision.Summary.Pool)
}

func degradedPoolMembers(summary *engine.PoolSummary) []string {
	if summary == nil {
		return nil
	}
	var degraded []string
	for _, member := range summary.Members {
		if member.Status != engine.StatusOK && degradingReasons[member.Reason] {
			degraded = append(degraded, member.ID+"："+member.Reason)
		}
	}
	return degraded
}
