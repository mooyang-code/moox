package engine

import (
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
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

// guard 是规则的守门，任一规则不通过都整期跳过，空候选与大面积缺数不能当作"选不出标的"或"退出"去清仓：
// 规则没有可评估的候选（预期集合为空或全部年龄剔除）、进入 filter 的可用标的少于 min_universe 时
// 记 universe_too_small；缺数占（预期 − 年龄剔除）的比例超过 max_missing 时记 too_many_missing。frozen 是计入缺数的冻结标的数（见 guardedFrozen）。
func guard(portfolio dsl.Portfolio, sets ruleSets, frozen int) string {
	denominator := len(sets.expected) - len(sets.agedOut)
	if denominator <= 0 || len(sets.available) < portfolio.MinUniverse {
		return SkipUniverseTooSmall
	}
	// 冻结（保持持仓）的标的仍计入缺数比例：保护中的标的不能伪装成可用。
	missing := len(sets.missing) + frozen
	if denominator > 0 && missing > 0 {
		ratio := quant.FromInt64(int64(missing)).Div(quant.FromInt64(int64(denominator)))
		if ratio.Cmp(portfolio.MaxMissing) > 0 {
			return SkipTooManyMissing
		}
	}
	return ""
}

// guardedFrozen 返回规则守门计入缺数的冻结标的数。通常是规则预期集合里的全部冻结标的；多市场模式下只排除一种：本规则上期没持有、
// 并且是因为所在市场本期整体不可用而冻结（market_hold）的标的。冻结按币，别的规则在不可用市场的持仓（例如永续不可用时的永续空头）
// 会把这个币在所有规则里冻结，本规则没持有它，它对本规则只是本期不参与的候选，计进缺数会让一部分市场不可用变成整期跳过（设计 3.2.1）。
// 本规则持有的冻结标的、以及只缺上一根而冻结（prev_hold）的标的照旧计入：只缺上一根与另一个市场可不可用无关。
// 停牌保持（suspended_hold）的标的单市场、多市场都不计入：停牌可能持续几个月，小池子会在整个停牌期间每期整期跳过。
func guardedFrozen(mode dsl.Market, sets ruleSets, ruleHeld []string) int {
	count := 0
	for id := range sets.frozen {
		switch {
		case sets.holdReason[id] == reasonSuspendedHold:
		case mode.Single() || contains(ruleHeld, id) || sets.holdReason[id] != reasonMarketHold:
			count++
		}
	}
	return count
}
