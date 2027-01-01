package engine

import (
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// Evaluate 对一帧输入求值。只有编程错误（空程序）返回 error；配置或数据问题以 skipped 决策表达。
// 流程：按规则划分集合并守门 → 逐规则求值 → 组合合成与约束 → 解释明细排序。
func Evaluate(program *dsl.Program, frame Frame, previous State) (Decision, error) {
	return EvaluateWithOptions(program, frame, previous, EvaluateOptions{Explain: true})
}

// mergeStopItems 追加规则的求值明细。止损的标的可能已经有集合划分给出的明细（例如规则引用的因子缺失、
// 但 close 已达止损线），hold 规则缺数出场的持仓也已经有缺数明细：这时改写那一条，原因附上原有原因，保证每个（规则, 标的）只有一条。
func mergeStopItems(items, ruleItems []Item) []Item {
	var index map[string]int
	for _, item := range ruleItems {
		if item.Stage == StageStopped || item.Reason == reasonExitMissing {
			if index == nil {
				index = make(map[string]int, len(items))
				for i, existing := range items {
					index[existing.RuleID+"\x00"+existing.InstrumentID] = i
				}
			}
			if at, ok := index[item.RuleID+"\x00"+item.InstrumentID]; ok {
				if items[at].Reason != "" {
					item.Reason += ";" + items[at].Reason
				}
				items[at] = item
				continue
			}
		}
		items = append(items, item)
	}
	return items
}

// skipped 把决策改为跳过：无目标、状态沿用前序，并追加说明。
func skipped(decision Decision, previous State, reason, note string) Decision {
	decision.Status = StatusSkipped
	decision.SkipReason = reason
	decision.Targets = nil
	decision.State = previous
	if note != "" {
		decision.Summary.Notes = append(decision.Summary.Notes, note)
	}
	return decision
}
