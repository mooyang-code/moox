package engine

import (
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
