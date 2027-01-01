package engine

import (
	"sort"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// ruleResult 是一条规则的求值结果。
type ruleResult struct {
	weights  map[string]quant.Decimal
	state    RuleState
	items    []Item
	filtered int
	scored   int
	selected int
	// notes 是写进本期摘要的说明。
	notes []string
	// stops 是本期止损止盈触发的持仓单位数，按原因计。
	stops map[string]int
	// truncatedReasons 记录因 4 位展示精度截断为 0 而记成 StageDropped(weight_truncated_zero) 的标的原本应有的入选原因，
	// 供 applyScale 放大后恢复为 StageWeighted 时还原准确原因（如 hold_entered / hold_kept / holding[:原因]）。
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

// sortedDecimalKeys 返回 map 的键（排序），让止损计数与冷却的处理顺序确定。
func sortedDecimalKeys(values map[string]quant.Decimal) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// withoutExcluded 去掉本期止损与冷却中的标的，保持原有顺序。
func withoutExcluded(ids []string, stops *stopTracker) []string {
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if !stops.excluded(id) {
			kept = append(kept, id)
		}
	}
	return kept
}

// holdingRebuilds 按配置顺序返回本期要建立或重建的批次：
//   - bars/offsets 写法：(bar 序号 − 锚点序号) 对 bars 取模落在 offset 上的批次；还没有建立的批次（启用后的第一根 ok bar）；
//     已满 bars 根却没能按时重建的批次（建仓 bar 没有产生 ok 决策）。锚点只决定相位，没写时为 0，与按 bar 序号取模相同。
//   - 日历写法：还没有建立的批次；建仓序号早于输入层给出的“最近一个应建仓的序号”的批次（本根就是建仓 bar，或之前的建仓 bar
//     没有产生 ok 决策，在之后第一根 ok bar 上补建；到下一个建仓 bar 仍没补上，就按下一个建仓 bar 正常重建）。
func holdingRebuilds(holding *dsl.Holding, barIndex int64, clock HoldingClock, previous RuleState) []int {
	established := make(map[int]int64, len(previous.Batches))
	for _, batch := range previous.Batches {
		established[batch.Offset] = batch.EstablishedBar
	}
	rebuild := make([]int, 0, len(holding.BatchKeys()))
	if holding.IsCalendar() {
		for _, day := range holding.Days {
			at, built := established[day]
			last, scheduled := clock.Scheduled[day]
			if !built || (scheduled && at < last) {
				rebuild = append(rebuild, day)
			}
		}
		return rebuild
	}
	current := int(floorMod(barIndex-clock.Anchor, int64(holding.Bars)))
	for _, offset := range holding.Offsets {
		at, built := established[offset]
		if offset == current || !built || barIndex-at >= int64(holding.Bars) {
			rebuild = append(rebuild, offset)
		}
	}
	return rebuild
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

// holdingOutcome 是分批换仓一期的结果。
type holdingOutcome struct {
	rebuilt bool
	chosen  []string
	fresh   map[string]struct{}
	weights map[string]quant.Decimal
	batches []HoldingBatch
	notes   []string
}

func containsInt(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// withoutFrozenBatches 从待重建的 offset 里去掉旧批次含冻结成员的批次：它们延后到保持解除后再重建。
func withoutFrozenBatches(rebuild []int, previous RuleState, frozen map[string]struct{}) []int {
	if len(frozen) == 0 || len(rebuild) == 0 {
		return rebuild
	}
	delayed := make(map[int]bool, len(previous.Batches))
	for _, batch := range previous.Batches {
		for id := range batch.BaseWeights {
			if _, isFrozen := frozen[id]; isFrozen {
				delayed[batch.Offset] = true
				break
			}
		}
	}
	kept := make([]int, 0, len(rebuild))
	for _, offset := range rebuild {
		if !delayed[offset] {
			kept = append(kept, offset)
		}
	}
	return kept
}
