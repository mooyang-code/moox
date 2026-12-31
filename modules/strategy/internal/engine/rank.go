package engine

import (
	"fmt"
	"math/big"
	"sort"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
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

// evaluateRank 执行截面选股：filter → score → select（buffer 或 holding）→ weight → filter_after。
func evaluateRank(rule *dsl.CompiledRule, frame Frame, sets ruleSets, previous RuleState, tolerance quant.Decimal) (ruleResult, error) {
	if rule.Rule.Hold != nil {
		return evaluateHold(rule, frame, sets, previous, tolerance)
	}
	result := ruleResult{weights: map[string]quant.Decimal{}}
	explain := newExplanation(rule.Rule.ID, tolerance)
	// 超过 max_age_bars 的持有标的不再入选；还留在延续批次里的，配权时明细改记为延续持有（原因保留 aged_out_max）。
	for _, id := range sortedSet(sets.retired) {
		explain.items[id] = sets.retiredItem(rule.Rule.ID, id)
	}
	// 止损先于选币（设计 4.3）：本期触发与冷却中的标的不能入选；holding 规则在 evaluateHolding 里按批次成员判断。
	stops := newStopTracker(rule, frame, previous)
	entries := make(map[string]StopEntry)
	if stops != nil && rule.Rule.Holding == nil {
		for _, id := range previous.Held {
			entry, ok := previous.Entries[id]
			if !ok {
				continue
			}
			if _, isFrozen := sets.frozen[id]; isFrozen {
				entries[id] = entry
				continue
			}
			if updated, hit := stops.check(id, entry); !hit {
				entries[id] = updated
			}
		}
	}
	// filter：引用列已由集合划分保证存在。
	passed := make([]string, 0, len(sets.available))
	for _, id := range sets.available {
		if rule.Filter != nil {
			ok, err := runBool(rule.Filter, id, frame.Rows[id], 0)
			if err != nil {
				return ruleResult{}, fmt.Errorf("filter 在 %s 上执行失败：%w", id, err)
			}
			if !ok {
				result.filtered++
				explain.reject(id, StageFiltered, "filter", nil, 0)
				continue
			}
		}
		passed = append(passed, id)
	}
	// score：截面函数在通过 filter 的样本上计算，结果无效的标的淘汰。
	scored := evaluateNumeric(rule.Score, passed, frame.Rows)
	for id, reason := range scored.failed {
		explain.reject(id, StageDropped, reason, nil, 0)
	}
	live := without(passed, scored.failed)
	var rebuild []int
	if rule.Rule.Holding != nil {
		if frame.BarIndex < 0 {
			return ruleResult{}, fmt.Errorf("holding 需要非负的 bar 序号，当前为 %d", frame.BarIndex)
		}
		rebuild = holdingRebuilds(rule.Rule.Holding, frame.BarIndex, frame.Holdings[rule.Rule.ID], previous)
		// 含冻结成员的批次延后重建：冻结成员不在候选里，现在重建会丢掉它的份额，保持结束后它就会被卖掉。
		// 延后期间不推进批次的 EstablishedBar，保持解除后由「已满 bars 根未重建」的补建逻辑重建，建仓序号仍按 offset 对齐。
		// 停牌保持的成员不延后：停牌可能持续几个月，同批次其他标的不能跟着几个月不换仓；它的持仓由组合层按上期目标保持。
		rebuild = withoutFrozenBatches(rebuild, previous, sets.frozenExcept(reasonSuspendedHold))
		if sets.waived {
			// 不守门的一期没有可用候选，重建会建出空批次（首根 ok bar 上全部批次都是空的），永续恢复后要等各批次到期才配满；
			// 这一期不重建，沿用上期批次，到期没重建的批次在之后第一根 ok bar 上补建。
			rebuild = nil
		}
	}
	// 本期要用分数选择时（普通规则，或 holding 要建仓、补建批次的 bar），分数全部无效说明表达式本身有问题；
	// holding 的其余 bar 只延续批次、不使用本期分数，不能因此整期跳过。allow_empty 的规则不参与任何整期守门：
	// 这时只是本规则选不出标的（无效的分数各自记了原因），预算留现金。
	if len(passed) > 0 && len(live) == 0 && (rule.Rule.Holding == nil || len(rebuild) > 0) && !rule.Rule.AllowEmpty {
		return ruleResult{}, fmt.Errorf("score 对全部 %d 个通过 filter 的候选都无效", len(passed))
	}
	result.scored = len(live)
	bottom := rule.Rule.Select.Bottom > 0
	ordered := orderByRank(live, scored.values, bottom)
	rankOf := make(map[string]int, len(ordered))
	for i, id := range ordered {
		rankOf[id] = i + 1
	}
	scoreOf := func(id string) *float64 {
		if value, ok := scored.values[id]; ok {
			return &value
		}
		return nil
	}
	// select.where：带 score 的二次筛选，名次仍按全样本计算。
	if rule.SelectWhere != nil {
		kept := make([]string, 0, len(ordered))
		for _, id := range ordered {
			ok, err := runBool(rule.SelectWhere, id, frame.Rows[id], scored.values[id])
			if err != nil {
				return ruleResult{}, fmt.Errorf("select.where 在 %s 上执行失败：%w", id, err)
			}
			if ok {
				kept = append(kept, id)
			} else {
				explain.reject(id, StageScored, "select.where", scoreOf(id), rankOf[id])
			}
		}
		ordered = kept
	}
	// 选择个数：比例的分母是通过 filter 且分数有效的样本数（select.where 之前）。
	count := rule.Rule.Select.Count(len(live))
	// 只在本根实际做选择且未跳过守门时说明（普通规则每根都选；holding 只在建仓、补建批次的 bar 上选）。
	// weight.method=signal 推迟到配权后与 len(chosen)==0 / posCount==0 / signalCapShortNote 统一择最精确的一条输出，避免重复说明。
	capShortEmitted := false
	capShortText := ""
	if !sets.waived && (rule.Rule.Holding == nil || len(rebuild) > 0) {
		if note := capShortNote(rule, count); note != "" {
			capShortText = note
			if rule.Rule.Weight.Method != dsl.WeightMethodSignal {
				result.notes = append(result.notes, note)
				capShortEmitted = true
			}
		}
	}
	// skipReasons 记下候选因分组名额、二次排序没能入选的原因（见 select.go）。
	skipReasons := map[string]string{}
	pick := func(eligible, bufferHeld []string) []string {
		sel := rule.Rule.Select
		eligible = inRange(sel, eligible, rankOf)
		chosen, skipped := selectWithBuffer(eligible, rankOf, count, sel.Buffer, bufferHeld, newGroupQuota(sel.Group, eligible, frame.Rows, nil))
		final, rejected := applyThen(rule, chosen, frame.Rows)
		for id, reason := range skipped {
			skipReasons[id] = reason
		}
		for id, reason := range rejected {
			skipReasons[id] = reason
		}
		return final
	}
	// chosen 是本期按名次选中的标的（filter_after 之前）；fresh 是本期选择最终给出权重的标的。
	var chosen []string
	var weights map[string]quant.Decimal
	fresh := make(map[string]struct{})
	notChosenReason := reasonNotSelected
	if rule.Rule.Holding != nil {
		outcome, err := evaluateHolding(rule, frame, sets, previous, rebuild, ordered, scored.values, pick, explain, rankOf, stops, count, capShortEmitted, capShortText)
		if err != nil {
			return ruleResult{}, err
		}
		chosen, weights, result.state.Batches, fresh = outcome.chosen, outcome.weights, outcome.batches, outcome.fresh
		result.notes = append(result.notes, outcome.notes...)
		if !outcome.rebuilt {
			notChosenReason = reasonNotRebalanced
		}
	} else {
		// 先在完整样本上打分定名次，再从选币输入与 buffer 的上期持有里排除本期止损与冷却中的标的，由后面的名次补位。
		eligible, bufferHeld := ordered, previous.Held
		if stops != nil {
			eligible, bufferHeld = withoutExcluded(ordered, stops), withoutExcluded(previous.Held, stops)
		}
		chosen = pick(eligible, bufferHeld)
		var nonPosSet map[string]struct{}
		switch rule.Rule.Weight.Method {
		case dsl.WeightMethodColumn:
			var nonPositive []string
			var posCount int
			weights, nonPositive, posCount = allocateColumn(chosen, rule.Rule.Weight, columnValues(chosen, rule.Rule.Weight.Column, frame.Rows), nil)
			if len(nonPositive) > 0 {
				nonPosSet = make(map[string]struct{}, len(nonPositive))
				for _, id := range nonPositive {
					nonPosSet[id] = struct{}{}
					explain.reject(id, StageDropped, reasonWeightNonPositive, scoreOf(id), rankOf[id])
				}
			}
			if len(chosen) > 0 && posCount == 0 {
				result.notes = append(result.notes, fmt.Sprintf("规则 %s 的权重列 %s 对全部 %d 个选中标的不大于 0，本规则预算留作现金", rule.Rule.ID, rule.Rule.Weight.Column, len(chosen)))
			} else if posCount > 0 && (!capShortEmitted || posCount < count) {
				if note := columnCapShortNote(rule, posCount); note != "" {
					result.notes = append(result.notes, note)
				}
			}
		case dsl.WeightMethodSignal:
			var nonPositive []string
			var posCount int
			weights, nonPositive, posCount = allocateSignal(chosen, rule.Rule.Weight, scored.values, rule.Rule.Side)
			if len(nonPositive) > 0 {
				nonPosSet = make(map[string]struct{}, len(nonPositive))
				for _, id := range nonPositive {
					nonPosSet[id] = struct{}{}
					explain.reject(id, StageDropped, reasonSignalNonPositive, scoreOf(id), rankOf[id])
				}
			}
			switch {
			case len(chosen) == 0 && !sets.waived:
				result.notes = append(result.notes, fmt.Sprintf("规则 %s 本期未选中任何标的，本规则预算留作现金（若与对向规则配对做市场中性，组合净敞口将偏离 0）", rule.Rule.ID))
			case len(chosen) > 0 && posCount == 0:
				result.notes = append(result.notes, fmt.Sprintf("规则 %s 的有效信号强度对全部 %d 个选中标的不大于 0，本规则预算留作现金（若与对向规则配对做市场中性，组合净敞口将偏离 0）", rule.Rule.ID, len(chosen)))
			case posCount > 0 && capShortText != "" && posCount >= count:
				result.notes = append(result.notes, capShortText)
			case posCount > 0:
				if note := signalCapShortNote(rule, posCount); note != "" {
					result.notes = append(result.notes, note)
				}
			}
		default:
			weights = allocate(chosen, rule.Rule.Weight)
		}
		for _, id := range chosen {
			if _, skip := nonPosSet[id]; skip {
				continue
			}
			if rule.FilterAfter != nil {
				ok, err := runBool(rule.FilterAfter, id, frame.Rows[id], scored.values[id])
				if err != nil {
					return ruleResult{}, fmt.Errorf("filter_after 在 %s 上执行失败：%w", id, err)
				}
				if !ok {
					// 只剔除不补位：剔除的份额留现金。
					delete(weights, id)
					explain.reject(id, StageDropped, "filter_after", scoreOf(id), rankOf[id])
					continue
				}
			}
			fresh[id] = struct{}{}
		}
	}
	result.selected = len(chosen)
	chosenSet := make(map[string]struct{}, len(chosen))
	for _, id := range chosen {
		chosenSet[id] = struct{}{}
	}
	for _, id := range ordered {
		if _, ok := chosenSet[id]; !ok {
			if stops.justStopped(id) {
				explain.reject(id, StageScored, "", scoreOf(id), rankOf[id]) // 由 applyStopItems 改写为 stopped，保留分数与名次
				continue
			}
			if stops.excluded(id) {
				explain.reject(id, StageDropped, reasonCooldown, scoreOf(id), rankOf[id])
				continue
			}
			if reason, ok := skipReasons[id]; ok {
				explain.reject(id, StageScored, reason, scoreOf(id), rankOf[id])
				continue
			}
			explain.reject(id, StageScored, notChosenReason, scoreOf(id), rankOf[id])
		}
	}
	// 冻结标的不配权、不进明细：它由组合层的保持目标代替（批次里的份额仍保留，见 evaluateHolding）。
	for id := range sets.frozen {
		delete(weights, id)
	}
	short := rule.Rule.Side == dsl.SideShort
	held := make([]string, 0, len(weights))
	for _, id := range sortedIDs(weights) {
		weight := weights[id]
		if weight.IsZero() {
			delete(weights, id)
			explain.reject(id, StageDropped, reasonWeightTruncatedZero, scoreOf(id), rankOf[id])
			continue
		}
		if short {
			weight = weight.Neg()
			weights[id] = weight
		}
		held = append(held, id)
		_, isFresh := fresh[id]
		if truncateWeightWith(weight, tolerance).IsZero() {
			// 多条规则叠加或 scale 放大后仍可能超过 4 位输出精度，保留内部权重与持有状态（确保持仓止损与缓冲生效），
			// 明细诚实记为截断为 0，并记住原本的入选原因供 applyScale 放大后还原。
			origReason := ""
			if !isFresh {
				origReason = reasonHolding
				if previous, ok := explain.items[id]; ok && previous.Reason != "" && previous.Reason != reasonNotRebalanced {
					origReason = reasonHolding + ":" + previous.Reason
				}
			}
			if result.truncatedReasons == nil {
				result.truncatedReasons = make(map[string]string)
			}
			result.truncatedReasons[id] = origReason
			explain.reject(id, StageDropped, reasonWeightTruncatedZero, scoreOf(id), rankOf[id])
			continue
		}
		explain.weight(id, weight, scoreOf(id), rankOf[id], isFresh)
	}
	// 上期持有的冻结标的仍记为持有：保持结束后 buffer 照常给它缓冲资格。
	for _, id := range previous.Held {
		if _, isFrozen := sets.frozen[id]; isFrozen {
			held = append(held, id)
		}
	}
	sort.Strings(held)
	result.state.Held = held
	result.weights = weights
	if stops != nil {
		weighted := make(map[string]bool, len(weights))
		for id := range weights {
			weighted[id] = true
		}
		applyStopItems(explain, weighted, stops.stopped, stops.units)
		if rule.Rule.Holding == nil {
			// 持有标的的入场记录：延续的沿用，新入场的记本期 close；冻结的原样保留。
			state := make(map[string]StopEntry, len(held))
			for _, id := range held {
				if entry, ok := entries[id]; ok {
					state[id] = entry
				} else if entry, ok := stops.open(id); ok {
					state[id] = entry
				}
			}
			if len(state) > 0 {
				result.state.Entries = state
			}
		}
		result.state.Cooldown = stops.cooldownState()
		result.stops = stops.counts
	}
	result.items = explain.list()
	return result, nil
}

// sortedStringKeys 返回 map 的键（排序），让止损计数与冷却的处理顺序确定。
func sortedStringKeys(values map[string]string) []string {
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

// evaluateHolding 实现分批换仓：bar 序号落在某个 offset 上时用本期选择重建该批次，其余批次按基准权重延续。
// 基准份额在 filter_after 之前按选中数量计算，filter_after 剔除与缺数移除的份额都留作现金，不重新分配；
// 满 bars 根的批次到期并在同一 bar 重建。启用后的第一根 ok bar 上建立全部批次；建仓 bar 没有产生 ok 决策（守门跳过、
// 无数据、停机）时，到期的批次不会被丢弃清仓，而是在之后第一根 ok bar 上补建。补建与首次建立的批次，建仓序号都按
// 各自的 offset 对齐到最近一个应建仓的 bar，下一次照常在 offset 上重建。rebuild 是 holdingRebuilds 给出的本期批次。
func evaluateHolding(rule *dsl.CompiledRule, frame Frame, sets ruleSets, previous RuleState, rebuild []int, ordered []string, scores map[string]float64, pick func(eligible, bufferHeld []string) []string, explain *explanation, rankOf map[string]int, stops *stopTracker, count int, capShortEmitted bool, capShortText string) (holdingOutcome, error) {
	holding := rule.Rule.Holding
	// 止损：先判断上期全部批次的成员（含本期要重建的批次，触发后同样进入冷却），冻结成员不判断。
	stoppedIn := make(map[int]map[string]bool)
	updatedIn := make(map[int]map[string]StopEntry)
	if stops != nil {
		for _, batch := range previous.Batches {
			stoppedIn[batch.Offset], updatedIn[batch.Offset] = map[string]bool{}, map[string]StopEntry{}
			for _, id := range sortedStringKeys(batch.BaseWeights) {
				entry, has := batch.Entries[id]
				_, isFrozen := sets.frozen[id]
				switch {
				case !has:
					if opened, ok := stops.open(id); ok && !isFrozen {
						updatedIn[batch.Offset][id] = opened // 建仓时没有价格，补记入场价
					}
				case isFrozen:
					updatedIn[batch.Offset][id] = entry
				default:
					updated, hit := stops.check(id, entry)
					if hit {
						stoppedIn[batch.Offset][id] = true
					} else {
						updatedIn[batch.Offset][id] = updated
					}
				}
			}
		}
	}
	outcome := holdingOutcome{fresh: map[string]struct{}{}}
	availableSet := make(map[string]struct{}, len(sets.available)+len(sets.frozen))
	for _, id := range sets.available {
		availableSet[id] = struct{}{}
	}
	// 冻结成员的基准权重继续留在延续批次里。超过 max_age_bars 的成员也留到该批次重建：年龄只在建仓时判断（它们不在 ordered 里，
	// 重建的批次不会再选中）。
	for id := range sets.frozen {
		availableSet[id] = struct{}{}
	}
	for id := range sets.retired {
		availableSet[id] = struct{}{}
	}
	previousByOffset := make(map[int]HoldingBatch, len(previous.Batches))
	for _, batch := range previous.Batches {
		previousByOffset[batch.Offset] = batch
	}
	batches := make([]HoldingBatch, 0, len(holding.BatchKeys()))
	for _, offset := range holding.BatchKeys() {
		batch, carried := previousByOffset[offset]
		if !carried || containsInt(rebuild, offset) {
			continue
		}
		kept := make(map[string]string, len(batch.BaseWeights))
		var keptEntries map[string]StopEntry
		for id, raw := range batch.BaseWeights {
			if stoppedIn[batch.Offset][id] {
				continue // 止损的份额留现金，到该批次下次重建
			}
			if _, ok := availableSet[id]; ok {
				kept[id] = raw
				if entry, ok := updatedIn[batch.Offset][id]; ok {
					if keptEntries == nil {
						keptEntries = make(map[string]StopEntry)
					}
					keptEntries[id] = entry
				}
			}
		}
		batches = append(batches, HoldingBatch{Offset: batch.Offset, EstablishedBar: batch.EstablishedBar, BaseWeights: kept, Entries: keptEntries})
	}
	if len(rebuild) > 0 {
		outcome.rebuilt = true
		eligible := ordered
		if stops != nil {
			eligible = withoutExcluded(ordered, stops)
		}
		chosen := pick(eligible, nil)
		outcome.chosen = chosen
		var base map[string]quant.Decimal
		var nonPosSet map[string]struct{}
		switch rule.Rule.Weight.Method {
		case dsl.WeightMethodColumn:
			var capRat *big.Rat
			if rule.Rule.Weight.HasCap {
				capRat = new(big.Rat).Quo(rule.Rule.Weight.Cap.Rat(), rule.Rule.Weight.Total.Rat())
			}
			var nonPositive []string
			var posCount int
			base, nonPositive, posCount = allocateColumnRat(chosen, big.NewRat(1, 1), capRat, columnValues(chosen, rule.Rule.Weight.Column, frame.Rows), nil)
			if len(nonPositive) > 0 {
				nonPosSet = make(map[string]struct{}, len(nonPositive))
				for _, id := range nonPositive {
					nonPosSet[id] = struct{}{}
					score := scores[id]
					explain.reject(id, StageDropped, reasonWeightNonPositive, &score, rankOf[id])
				}
			}
			if len(chosen) > 0 && posCount == 0 {
				outcome.notes = append(outcome.notes, fmt.Sprintf("规则 %s 的权重列 %s 对全部 %d 个选中标的不大于 0，本期新建批次留作现金", rule.Rule.ID, rule.Rule.Weight.Column, len(chosen)))
			} else if posCount > 0 && (!capShortEmitted || posCount < count) {
				if note := columnCapShortNote(rule, posCount); note != "" {
					outcome.notes = append(outcome.notes, note)
				}
			}
		case dsl.WeightMethodSignal:
			var capRat *big.Rat
			if rule.Rule.Weight.HasCap {
				capRat = new(big.Rat).Quo(rule.Rule.Weight.Cap.Rat(), rule.Rule.Weight.Total.Rat())
			}
			var nonPositive []string
			var posCount int
			base, nonPositive, posCount = allocateSignalRat(chosen, big.NewRat(1, 1), capRat, scores, rule.Rule.Side)
			if len(nonPositive) > 0 {
				nonPosSet = make(map[string]struct{}, len(nonPositive))
				for _, id := range nonPositive {
					nonPosSet[id] = struct{}{}
					score := scores[id]
					explain.reject(id, StageDropped, reasonSignalNonPositive, &score, rankOf[id])
				}
			}
			switch {
			case len(chosen) == 0:
				outcome.notes = append(outcome.notes, fmt.Sprintf("规则 %s 本期未选中任何标的，本期新建批次留作现金（若与对向规则配对做市场中性，组合净敞口将偏离 0）", rule.Rule.ID))
			case len(chosen) > 0 && posCount == 0:
				outcome.notes = append(outcome.notes, fmt.Sprintf("规则 %s 的有效信号强度对全部 %d 个选中标的不大于 0，本期新建批次留作现金（若与对向规则配对做市场中性，组合净敞口将偏离 0）", rule.Rule.ID, len(chosen)))
			case posCount > 0 && capShortText != "" && posCount >= count:
				outcome.notes = append(outcome.notes, capShortText)
			case posCount > 0:
				if note := signalCapShortNote(rule, posCount); note != "" {
					outcome.notes = append(outcome.notes, note)
				}
			}
		default:
			base = baseShares(chosen, quant.One(), rule.Rule.Weight.Method)
			if rule.Rule.Weight.HasCap {
				// 先配权（含 cap）再 filter_after：cap 在完整选中集合上按批次份额落实并保存（份额上限 = cap / total，各批次叠加后
				// 不超过 cap），filter_after 剔除与延续期间缺数移除的份额都只留现金。若每期对剩余份额重新套 cap，被裁剪的余量会
				// 重新分给延续的持仓，等于剔除或缺数的份额没有留作现金。
				base = applyCapRat(chosen, base, new(big.Rat).Quo(rule.Rule.Weight.Cap.Rat(), rule.Rule.Weight.Total.Rat()))
			}
		}
		raw := make(map[string]string, len(base))
		for _, id := range chosen {
			if _, skip := nonPosSet[id]; skip {
				continue
			}
			score := scores[id]
			if rule.FilterAfter != nil {
				ok, err := runBool(rule.FilterAfter, id, frame.Rows[id], score)
				if err != nil {
					return outcome, fmt.Errorf("filter_after 在 %s 上执行失败：%w", id, err)
				}
				if !ok {
					explain.reject(id, StageDropped, "filter_after", &score, rankOf[id])
					continue
				}
			}
			if base[id].IsZero() {
				explain.reject(id, StageDropped, reasonWeightTruncatedZero, &score, rankOf[id])
				continue
			}
			raw[id] = base[id].String()
			outcome.fresh[id] = struct{}{}
		}
		for _, target := range rebuild {
			established := establishedBar(holding, frame.BarIndex, frame.Holdings[rule.Rule.ID], target)
			weights := make(map[string]string, len(raw))
			var opened map[string]StopEntry
			for id, value := range raw {
				weights[id] = value
				if stops == nil {
					continue
				}
				// 入场价取实际进入批次的本期 close，不用回填的 EstablishedBar。
				if entry, ok := stops.open(id); ok {
					if opened == nil {
						opened = make(map[string]StopEntry)
					}
					opened[id] = entry
				}
			}
			batches = append(batches, HoldingBatch{Offset: target, EstablishedBar: established, BaseWeights: weights, Entries: opened})
		}
	}
	sort.Slice(batches, func(i, j int) bool { return batches[i].Offset < batches[j].Offset })
	sortedOffsets := append([]int(nil), holding.BatchKeys()...)
	sort.Ints(sortedOffsets)
	offsetKeys := make([]string, 0, len(sortedOffsets))
	for _, value := range sortedOffsets {
		offsetKeys = append(offsetKeys, fmt.Sprint(value))
	}
	perBatch := quant.DivideStable(rule.Rule.Weight.Total, offsetKeys)
	weights := make(map[string]quant.Decimal)
	for _, batch := range batches {
		budget := perBatch[fmt.Sprint(batch.Offset)]
		for id, raw := range batch.BaseWeights {
			base, err := quant.Parse(raw)
			if err != nil {
				return outcome, fmt.Errorf("批次 %d 中 %s 的基准权重无效：%w", batch.Offset, id, err)
			}
			weights[id] = weights[id].Add(base.Mul(budget))
		}
	}
	if rule.Rule.Weight.HasCap {
		weights = applyCap(sortedIDs(weights), weights, rule.Rule.Weight.Cap)
	}
	outcome.weights = weights
	outcome.batches = batches
	return outcome, nil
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
