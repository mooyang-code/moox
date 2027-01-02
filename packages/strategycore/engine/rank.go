package engine

import (
	"sort"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// ruleResult 是一条规则的求值结果。
type ruleResult struct {
	weights          map[string]quant.Decimal
	colWeights       []symWeight
	useColumnWeights bool
	state            RuleState
	items            []Item
	filtered         int
	scored           int
	selected         int
	// notes 是写进本期摘要的说明。
	notes []string
	// stops 是本期止损止盈触发的持仓单位数，按原因计。
	stops map[string]int
	// truncatedReasons 记录因 4 位展示精度截断为 0 而记成 StageDropped(weight_truncated_zero) 的标的原本应有的入选原因，
	// 供 colApplyScale 放大后恢复为 StageWeighted 时还原准确原因（如 hold_entered / hold_kept / holding[:原因]）。
	truncatedReasons map[string]string
}

// 明细原因：holding 规则下只由延续批次持有的标的记 holding，本期又在某个阶段被淘汰时记 holding:<原因>；
// 非建仓 bar 上未持有的标的记 not_rebalanced。
const (
	reasonHolding             = "holding"
	reasonNotSelected         = "not_selected"
	reasonNotRebalanced       = "not_rebalanced"
	reasonNotExpected         = "not_expected"
	reasonPeriodSkipped       = "period_skipped"
	reasonWeightNonPositive   = "weight_non_positive"
	reasonSignalNonPositive   = "signal_non_positive"
	reasonWeightTruncatedZero = "weight_truncated_zero"
)

// explanation 收集一条规则的解释明细，保证每个标的只有一条。
type explanation struct {
	ruleID string
	items  map[string]Item
	// tolerance 是明细里的权重量化时容忍的噪声，与目标量化一致（见 quantizationTolerance）。
	tolerance quant.Decimal
}

func newExplanation(ruleID string, tolerance quant.Decimal) *explanation {
	return &explanation{ruleID: ruleID, items: make(map[string]Item), tolerance: tolerance}
}

// reject 记录本期在某个阶段被淘汰的标的。
func (e *explanation) reject(id, stage, reason string, score *float64, rank int) {
	item := Item{RuleID: e.ruleID, InstrumentID: id, Stage: stage, Reason: reason, Rank: rank}
	if score != nil {
		item.Score = formatScore(*score)
	}
	e.items[id] = item
}

// weight 记录进入目标权重的标的。fresh 为 false 表示权重只来自延续批次；
// 该标的本期若已被淘汰，最终阶段仍是 weighted，原因保留本期的淘汰原因。
func (e *explanation) weight(id string, weight quant.Decimal, score *float64, rank int, fresh bool) {
	item := Item{RuleID: e.ruleID, InstrumentID: id, Stage: StageWeighted, Weight: truncateWeightWith(weight, e.tolerance).String(), Rank: rank}
	if score != nil {
		item.Score = formatScore(*score)
	}
	if !fresh {
		item.Reason = reasonHolding
		if previous, ok := e.items[id]; ok && previous.Reason != "" && previous.Reason != reasonNotRebalanced {
			item.Reason = reasonHolding + ":" + previous.Reason
		}
	}
	e.items[id] = item
}

func (e *explanation) list() []Item {
	items := make([]Item, 0, len(e.items))
	for _, item := range e.items {
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].InstrumentID < items[j].InstrumentID })
	return items
}

// establishedBar 返回本期重建的批次记下的建仓序号：最近一个应建仓的 bar，而不是本期，节奏不随补建漂移。
// 日历写法取输入层给出的序号（还没有过应建仓 bar 时取本期）；bars/offsets 写法按锚点与 offset 对齐。
func establishedBar(holding *dsl.Holding, barIndex int64, clock HoldingClock, key int) int64 {
	if holding.IsCalendar() {
		if last, ok := clock.Scheduled[key]; ok {
			return last
		}
		return barIndex
	}
	return barIndex - floorMod(barIndex-clock.Anchor-int64(key), int64(holding.Bars))
}

// floorMod 是向下取整的取模，结果在 [0, m)：锚点晚于当前时差值为负。
func floorMod(value, m int64) int64 {
	return (value%m + m) % m
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
