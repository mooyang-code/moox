package engine

import (
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// rank 规则的进出场持有（hold 块）。设计里的状态与代码的对应：frozen 是冻结保持阶段（StageHeld），其余是下面的原因码。
const (
	reasonHoldKept       = "hold_kept"
	reasonHoldEntered    = "hold_entered"
	reasonHoldNotEntered = "hold_not_entered"
	reasonHoldCooling    = "hold_cooling"
	reasonExitCondition  = "exit_condition"
	reasonExitMaxBars    = "exit_max_bars"
	reasonExitFilter     = "exit_filter"
	reasonExitMissing    = "exit_missing"
	reasonExitStop       = "exit_stop"

	// holdStateNoteBytes 是 hold 状态的观察阈值：超过时在本期摘要里说明（不截断）。
	holdStateNoteBytes = 256 << 10
)

// HoldState 是 hold 规则的跨期状态：持有标的的入场序号、冷却标的的到期序号（含），以及与日历同写时上一次判进出场的序号
// （与“最近一个应建仓的序号”比较，漏掉的建仓 bar 在之后第一根 ok bar 上补判）。持有集合本身记在 RuleState.Held。
// 状态为 nil 表示规则还没有求值过（启用后的第一根 ok bar，或停用再启用）。
type HoldState struct {
	Entered  map[string]int64 `json:"entered,omitempty"`
	Cooldown map[string]int64 `json:"cooldown,omitempty"`
	Decided  int64            `json:"decided,omitempty"`
	// Weights 是与日历同写时上一次判进出场定下的基准权重（持有标的 → 份额，预算按 1 计，含 cap）；非建仓 bar 沿用它配权。
	Weights map[string]quant.Decimal `json:"weights,omitempty"`
	// Groups 是写了 select.group 时持有标的最近一次已知的分组值：冻结且本根没有行时，用它占所属组的名额。
	Groups map[string]float64 `json:"groups,omitempty"`
	// WeightValues 是 weight.method=column 时持有标的最近一次已知的有限权重列值（含 <= 0，避免旧正值泄漏）：
	// 冻结且本根缺失权重列（含无行或有行只缺该列）时沿用它参与归一化分母。
	WeightValues map[string]float64 `json:"weight_values,omitempty"`
	// TruncatedZero 记录与日历同写时在建仓根因 18 位精度截断为 "0" 份额的持有标的：
	// 让非建仓根沿用 "0" 份额时能准确区分截断为 0（weight_truncated_zero）与列值非正（weight_non_positive）。
	TruncatedZero map[string]bool `json:"truncated_zero,omitempty"`
}

// holdDecision 报告本根是否判 filter、exit、max_bars 与补位，并返回之后记下的“上次判进出场的序号”。
// 不与日历同写时每根都判；与日历同写时只在建仓 bar（含漏掉后的第一根 ok bar）判，首次求值也判。
// 不守门的一期（永续整体不可用时的空头规则）没有可用候选，不判，留到之后的 ok bar。
func holdDecision(rule *dsl.CompiledRule, frame Frame, sets ruleSets, prior *HoldState, first bool) (bool, int64) {
	if sets.waived {
		return false, prior.Decided
	}
	holding := rule.Rule.Holding
	if !holding.IsCalendar() {
		return true, 0
	}
	last, scheduled := frame.Holdings[rule.Rule.ID].Scheduled[holding.Days[0]]
	if !first && (!scheduled || prior.Decided >= last) {
		return false, prior.Decided
	}
	if scheduled {
		return true, last
	}
	return true, frame.BarIndex
}

// holdWeightValues 为 weight.method=column 的 hold 规则准备每个持有标的的权重列值：
//   - 先取本根行的有限值（含 <= 0，防止旧正值泄漏）；
//   - 冻结且本根缺失权重列（含无行，或有行但缺这一列）时，回退读取 priorValues 里最近一次已知的有限值；
//   - 冻结且两处均无已知值时，用本期全部非冻结正值的 *big.Rat 精确均值占位参与归一化并产出说明（避免 float64 求和溢出）。
func holdWeightValues(rule *dsl.CompiledRule, held []string, rows map[string]Row, frozen map[string]struct{}, priorValues map[string]float64) (known map[string]float64, ratOverrides map[string]*big.Rat, notes []string) {
	col := rule.Rule.Weight.Column
	known = make(map[string]float64, len(held))
	var missingFrozen []string
	for _, id := range held {
		if value, ok := rows[id].Values[col]; ok && !math.IsNaN(value) && !math.IsInf(value, 0) {
			known[id] = value
			continue
		}
		if _, isFrozen := frozen[id]; isFrozen {
			if value, ok := priorValues[id]; ok && !math.IsNaN(value) && !math.IsInf(value, 0) {
				known[id] = value
				continue
			}
			missingFrozen = append(missingFrozen, id)
		}
	}
	if len(missingFrozen) == 0 {
		return known, nil, nil
	}
	sort.Strings(missingFrozen)
	sumRat := new(big.Rat)
	posCnt := int64(0)
	for _, id := range held {
		if _, isFrozen := frozen[id]; isFrozen {
			continue
		}
		if value, ok := known[id]; ok && value > 0 {
			if r := new(big.Rat).SetFloat64(value); r != nil {
				sumRat.Add(sumRat, r)
				posCnt++
			}
		}
	}
	if posCnt > 0 {
		meanRat := new(big.Rat).Quo(sumRat, new(big.Rat).SetInt64(posCnt))
		ratOverrides = make(map[string]*big.Rat, len(missingFrozen))
		for _, id := range missingFrozen {
			ratOverrides[id] = meanRat
		}
		notes = append(notes, fmt.Sprintf("规则 %s 的冻结标的 %s 缺少权重列 %s 且无历史值，按本期正值均值占位参与归一化", rule.Rule.ID, strings.Join(missingFrozen, "、"), col))
	}
	return known, ratOverrides, notes
}

// frozenGroups 只保留冻结标的记下的分组值：冻结且本根没有行的持仓沿用它占名额；本根有行、分组值为非数的持仓仍按 group_none 处理。
func frozenGroups(groups map[string]float64, frozen map[string]struct{}) map[string]float64 {
	if len(groups) == 0 || len(frozen) == 0 {
		return nil
	}
	out := make(map[string]float64, len(frozen))
	for id := range frozen {
		if value, ok := groups[id]; ok {
			out[id] = value
		}
	}
	return out
}

// rankedFirst 把标的按本期名次排序，没有名次的（冻结、分数缺失）排在后面并按 id 排序：用于持有集合的组名额与 rank 配权。
func rankedFirst(ids []string, rankOf map[string]int) []string {
	out := append([]string(nil), ids...)
	sort.SliceStable(out, func(i, j int) bool {
		a, okA := rankOf[out[i]]
		b, okB := rankOf[out[j]]
		switch {
		case okA && okB:
			return a < b
		case okA != okB:
			return okA
		}
		return out[i] < out[j]
	})
	return out
}

// sortedMissingFromRank 返回 ids 里没有名次的标的（按 id 排序）：它们也要能取到分组值，参与组名额。
func sortedMissingFromRank(ids []string, rankOf map[string]int) []string {
	var out []string
	for _, id := range ids {
		if _, ok := rankOf[id]; !ok {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}
