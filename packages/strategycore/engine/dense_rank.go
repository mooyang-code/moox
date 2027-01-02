package engine

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"strings"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// denseEvaluateRank 在高速列帧上执行 rank 规则求值（含 hold、holding、buffer、stop、group、then、column/signal/equal/rank 配权）。
func (c *denseEvalCtx) denseEvaluateRank(ruleIdx int, sets *denseRuleSets, previous RuleState, tolerance quant.Decimal) (ruleResult, error) {
	rp := &c.schema.RulePlans[ruleIdx]
	rule := rp.rule
	if rule.Rule.Hold != nil {
		return c.denseEvaluateHold(ruleIdx, sets, previous, tolerance)
	}
	view := c.ruleView[ruleIdx]
	viewID := c.ruleViewID[ruleIdx]
	syms := c.syms
	numSyms := syms.Len()

	result := ruleResult{weights: map[string]quant.Decimal{}}
	var explain *explanation
	if c.explain {
		explain = newExplanation(rule.Rule.ID, tolerance)
		for _, sym := range sets.retired {
			explain.items[syms.ID(sym)] = Item{RuleID: rule.Rule.ID, InstrumentID: syms.ID(sym), Stage: StageAgedOut, Reason: ReasonAgedOutMax}
		}
	}

	stops := newDenseStopTracker(rp, view, syms, c.df.BarIndex, previous)
	var entries map[string]StopEntry
	if stops != nil && rule.Rule.Holding == nil {
		entries = make(map[string]StopEntry, len(previous.Held))
		for _, id := range previous.Held {
			entry, ok := previous.Entries[id]
			if !ok {
				continue
			}
			if sym, found := syms.Lookup(id); found && hasBit(sets.frozenBits, sym) {
				entries[id] = entry
				continue
			}
			if updated, hit := stops.check(id, entry); !hit {
				entries[id] = updated
			}
		}
	}

	// 1. filter（零分配字节码 VM，复用 session.passedBuf 与 filterBind）
	passed := c.session.passedBuf[:0]
	if cap(passed) < len(sets.available) {
		passed = make([]uint32, 0, len(sets.available))
	}
	if rp.filter == nil {
		passed = append(passed, sets.available...)
	} else {
		filterBind := &c.session.filterBind
		bindExprView(view, rp.filter, nil, filterBind)
		for _, sym := range sets.available {
			ok, err := denseRunBool(rp.filter, filterBind, sym, syms.ID(sym), 0)
			if err != nil {
				return ruleResult{}, fmt.Errorf("filter 在 %s 上执行失败：%w", syms.ID(sym), err)
			}
			if !ok {
				result.filtered++
				if explain != nil {
					explain.reject(syms.ID(sym), StageFiltered, "filter", nil, 0)
				}
				continue
			}
			passed = append(passed, sym)
		}
	}
	c.session.passedBuf = passed

	// 2. score（含截面 rank/zscore 缓存，复用 session.liveBuf）
	scored := denseEvaluateNumeric(viewID, view, rp.score, passed, syms, c.session, c.explain)
	live := c.session.liveBuf[:0]
	if cap(live) < len(passed) {
		live = make([]uint32, 0, len(passed))
	}
	for _, sym := range passed {
		if hasBit(scored.failBit, sym) {
			if explain != nil {
				explain.reject(syms.ID(sym), StageDropped, scored.failed[sym], nil, 0)
			}
			continue
		}
		live = append(live, sym)
	}
	c.session.liveBuf = live

	var rebuild []int
	if rule.Rule.Holding != nil {
		if c.df.BarIndex < 0 {
			return ruleResult{}, fmt.Errorf("holding 需要非负的 bar 序号，当前为 %d", c.df.BarIndex)
		}
		rebuild = denseHoldingRebuilds(rule.Rule.Holding, c.df.BarIndex, c.df.Holdings[rule.Rule.ID], previous, c.session.rebuildBuf)
		c.session.rebuildBuf = rebuild
		rebuild = denseWithoutFrozenBatches(rebuild, previous, sets.frozenExceptBits(reasonSuspendedHold, numSyms), syms)
		if sets.waived {
			rebuild = nil
		}
	}
	if len(passed) > 0 && len(live) == 0 && (rule.Rule.Holding == nil || len(rebuild) > 0) && !rule.Rule.AllowEmpty {
		return ruleResult{}, fmt.Errorf("score 对全部 %d 个通过 filter 的候选都无效", len(passed))
	}
	result.scored = len(live)

	// 3. 排序定名次（passed 来自已按 ID 排序的 expected，故 live 已按 ID 升序；复用 orderedBuf 与 rankBuf）
	// 非重建期且无需解释明细与 select.where 时跳过未使用的排序；纯 Top-K 选币且 K << N 时走最大堆部分选择。
	sel := rule.Rule.Select
	bottom := sel.Bottom > 0
	count := sel.Count(len(live))
	var ordered []uint32
	rankOf := c.session.rankBuf
	needOrder := rule.Rule.Holding == nil || len(rebuild) > 0 || c.explain || rp.selectWhere != nil
	if needOrder {
		noStopExcl := stops == nil || (rule.Rule.Holding == nil && len(stops.stopped) == 0 && len(stops.cooldown) == 0)
		if !c.explain && rp.selectWhere == nil && sel.Group == nil && sel.Buffer == 0 &&
			sel.Then == nil && !sel.HasRange() && noStopExcl &&
			count > 0 && count*4 < len(live) {
			ordered = denseSelectTopK(live, scored.values, bottom, count, c.session, c.session.orderedBuf)
			c.session.orderedBuf = ordered
		} else {
			ordered = denseOrderByRank(live, scored.values, bottom, syms, c.session, true, c.session.orderedBuf)
			c.session.orderedBuf = ordered
			clear(rankOf)
			for i, sym := range ordered {
				rankOf[sym] = int32(i + 1)
			}
		}
	}
	scorePtr := func(sym uint32) *float64 {
		if rankOf[sym] > 0 {
			v := scored.values[sym]
			return &v
		}
		return nil
	}

	// 4. select.where
	if rp.selectWhere != nil {
		whereBind := &c.session.whereBind
		bindExprView(view, rp.selectWhere, nil, whereBind)
		kept := c.session.whereBuf[:0]
		if cap(kept) < len(ordered) {
			kept = make([]uint32, 0, len(ordered))
		}
		for _, sym := range ordered {
			ok, err := denseRunBool(rp.selectWhere, whereBind, sym, syms.ID(sym), scored.values[sym])
			if err != nil {
				return ruleResult{}, fmt.Errorf("select.where 在 %s 上执行失败：%w", syms.ID(sym), err)
			}
			if ok {
				kept = append(kept, sym)
			} else if explain != nil {
				explain.reject(syms.ID(sym), StageScored, "select.where", scorePtr(sym), int(rankOf[sym]))
			}
		}
		c.session.whereBuf = kept
		ordered = kept
	}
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

	var skipReasons map[uint32]string
	if explain != nil {
		skipReasons = map[uint32]string{}
	}
	pick := func(eligible []uint32, bufferHeld []string) []uint32 {
		sel := rule.Rule.Select
		eligible = denseInRange(sel, eligible, rankOf)
		quota := newDenseGroupQuota(sel.Group, rp.groupCol, eligible, view, syms, nil)
		chosen, skippedMap := denseSelectWithBuffer(c.session, eligible, rankOf, count, sel.Buffer, bufferHeld, syms, quota, explain != nil)
		final, rejectedMap := c.denseApplyThen(rp, viewID, view, chosen, explain != nil)
		if explain != nil {
			for sym, reason := range skippedMap {
				skipReasons[sym] = reason
			}
			for sym, reason := range rejectedMap {
				skipReasons[sym] = reason
			}
		}
		return final
	}

	var chosen []uint32
	var weights map[string]quant.Decimal
	var holdingDense []denseSymWeight
	useHoldingDense := false
	var freshBits []uint64
	if explain != nil {
		freshBits = make([]uint64, bitWords(numSyms))
	}
	notChosenReason := reasonNotSelected

	if rule.Rule.Holding != nil {
		outcome, err := c.denseEvaluateHolding(ruleIdx, sets, previous, rebuild, ordered, scored.values, pick, explain, rankOf, stops, count, capShortEmitted, capShortText)
		if err != nil {
			return ruleResult{}, err
		}
		chosen, result.state.Batches, freshBits = outcome.chosen, outcome.batches, outcome.freshBits
		if outcome.useDense {
			holdingDense = outcome.denseWeights
			useHoldingDense = true
		} else {
			weights = outcome.weights
		}
		result.notes = append(result.notes, outcome.notes...)
		if !outcome.rebuilt {
			notChosenReason = reasonNotRebalanced
		}
	} else {
		eligible, bufferHeld := ordered, previous.Held
		if stops != nil {
			eligible = denseWithoutExcluded(ordered, stops, syms)
			bufferHeld = denseWithoutExcludedIDs(previous.Held, stops)
		}
		chosen = pick(eligible, bufferHeld)
		var nonPosBits []uint64
		switch rule.Rule.Weight.Method {
		case dsl.WeightMethodColumn:
			var nonPos []uint32
			var posCount int
			weights, nonPos, posCount = c.denseAllocateColumn(chosen, rule.Rule.Weight, rp.weightCol, view, nil)
			if len(nonPos) > 0 {
				nonPosBits = make([]uint64, bitWords(numSyms))
				for _, sym := range nonPos {
					setBit(nonPosBits, sym)
					if explain != nil {
						explain.reject(syms.ID(sym), StageDropped, reasonWeightNonPositive, scorePtr(sym), int(rankOf[sym]))
					}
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
			var nonPos []uint32
			var posCount int
			weights, nonPos, posCount = c.denseAllocateSignal(chosen, rule.Rule.Weight, scored.values, rule.Rule.Side)
			if len(nonPos) > 0 {
				nonPosBits = make([]uint64, bitWords(numSyms))
				for _, sym := range nonPos {
					setBit(nonPosBits, sym)
					if explain != nil {
						explain.reject(syms.ID(sym), StageDropped, reasonSignalNonPositive, scorePtr(sym), int(rankOf[sym]))
					}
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
			weights = make(map[string]quant.Decimal, len(chosen))
			if len(chosen) > 0 {
				shares := c.session.weights.sharesFor(len(chosen), rule.Rule.Weight, false)
				for i, sym := range chosen {
					weights[syms.ID(sym)] = shares[i]
				}
			}
		}

		afterBind := &c.session.afterBind
		if rp.filterAfter != nil {
			bindExprView(view, rp.filterAfter, nil, afterBind)
		}
		for _, sym := range chosen {
			if hasBit(nonPosBits, sym) {
				continue
			}
			id := syms.ID(sym)
			if rp.filterAfter != nil {
				ok, err := denseRunBool(rp.filterAfter, afterBind, sym, id, scored.values[sym])
				if err != nil {
					return ruleResult{}, fmt.Errorf("filter_after 在 %s 上执行失败：%w", id, err)
				}
				if !ok {
					delete(weights, id)
					if explain != nil {
						explain.reject(id, StageDropped, "filter_after", scorePtr(sym), int(rankOf[sym]))
					}
					continue
				}
			}
			if freshBits != nil {
				setBit(freshBits, sym)
			}
		}
	}

	result.selected = len(chosen)
	if explain != nil {
		chosenBits := make([]uint64, bitWords(numSyms))
		for _, sym := range chosen {
			setBit(chosenBits, sym)
		}
		for _, sym := range ordered {
			if hasBit(chosenBits, sym) {
				continue
			}
			id := syms.ID(sym)
			if stops.justStopped(id) {
				explain.reject(id, StageScored, "", scorePtr(sym), int(rankOf[sym]))
				continue
			}
			if stops.excluded(id) {
				explain.reject(id, StageDropped, reasonCooldown, scorePtr(sym), int(rankOf[sym]))
				continue
			}
			if reason, ok := skipReasons[sym]; ok {
				explain.reject(id, StageScored, reason, scorePtr(sym), int(rankOf[sym]))
				continue
			}
			explain.reject(id, StageScored, notChosenReason, scorePtr(sym), int(rankOf[sym]))
		}
	}

	short := rule.Rule.Side == dsl.SideShort
	if useHoldingDense {
		rw := c.session.ruleWeightsBuf[:0]
		if cap(rw) < len(holdingDense) {
			rw = make([]denseSymWeight, 0, len(holdingDense))
		}
		if c.fastState && !c.explain && len(sets.frozen) == 0 {
			p := c.session.fastParity
			if len(c.session.heldSymsBuf[p]) <= ruleIdx {
				next := make([][]uint32, len(c.schema.RulePlans))
				copy(next, c.session.heldSymsBuf[p])
				c.session.heldSymsBuf[p] = next
			}
			hSyms := c.session.heldSymsBuf[p][ruleIdx][:0]
			if cap(hSyms) < len(holdingDense) {
				hSyms = make([]uint32, 0, max(len(holdingDense), cap(hSyms)*2))
			}
			for _, dw := range holdingDense {
				weight := dw.weight
				if weight.IsZero() {
					continue
				}
				if short {
					weight = weight.Neg()
				}
				rw = append(rw, denseSymWeight{sym: dw.sym, weight: weight})
				hSyms = append(hSyms, dw.sym)
			}
			c.session.heldSymsBuf[p][ruleIdx] = hSyms
			c.session.ruleWeightsBuf = rw
			result.denseWeights = rw
			result.useDenseWeights = true
			result.weights = nil
			result.state.Held = nil
			result.state.heldSyms = hSyms
			result.state.heldSymsIdx = syms
			result.state.heldDirty = true
		} else {
			held := make([]string, 0, len(holdingDense)+len(sets.frozen))
			for _, dw := range holdingDense {
				sym := dw.sym
				if hasBit(sets.frozenBits, sym) {
					continue
				}
				weight := dw.weight
				id := syms.ID(sym)
				if weight.IsZero() {
					if explain != nil {
						explain.reject(id, StageDropped, reasonWeightTruncatedZero, scorePtr(sym), int(rankOf[sym]))
					}
					continue
				}
				if short {
					weight = weight.Neg()
				}
				rw = append(rw, denseSymWeight{sym: sym, weight: weight})
				held = append(held, id)
				if explain != nil {
					isFresh := hasBit(freshBits, sym)
					sp, rk := scorePtr(sym), int(rankOf[sym])
					if truncateWeightWith(weight, tolerance).IsZero() {
						origReason := ""
						if !isFresh {
							origReason = reasonHolding
							if prevItem, ok := explain.items[id]; ok && prevItem.Reason != "" && prevItem.Reason != reasonNotRebalanced {
								origReason = reasonHolding + ":" + prevItem.Reason
							}
						}
						if result.truncatedReasons == nil {
							result.truncatedReasons = make(map[string]string)
						}
						result.truncatedReasons[id] = origReason
						explain.reject(id, StageDropped, reasonWeightTruncatedZero, sp, rk)
						continue
					}
					explain.weight(id, weight, sp, rk, isFresh)
				}
			}
			c.session.ruleWeightsBuf = rw
			result.denseWeights = rw
			result.useDenseWeights = true
			result.weights = nil
			addedFrozen := false
			if previous.heldDirty && previous.heldSymsIdx == syms {
				for _, sym := range previous.heldSyms {
					if hasBit(sets.frozenBits, sym) {
						held = append(held, syms.ID(sym))
						addedFrozen = true
					}
				}
			} else {
				for _, id := range previous.Held {
					if sym, ok := syms.Lookup(id); ok && hasBit(sets.frozenBits, sym) {
						held = append(held, id)
						addedFrozen = true
					}
				}
			}
			if addedFrozen {
				sort.Strings(held)
			}
			result.state.Held = held
		}
	} else {
		for _, sym := range sets.frozen {
			delete(weights, syms.ID(sym))
		}
		held := make([]string, 0, len(weights)+len(sets.frozen))
		for _, id := range sortedIDs(weights) {
			weight := weights[id]
			sym, hasSym := syms.Lookup(id)
			if weight.IsZero() {
				delete(weights, id)
				if explain != nil {
					var sp *float64
					rk := 0
					if hasSym {
						sp, rk = scorePtr(sym), int(rankOf[sym])
					}
					explain.reject(id, StageDropped, reasonWeightTruncatedZero, sp, rk)
				}
				continue
			}
			if short {
				weight = weight.Neg()
				weights[id] = weight
			}
			held = append(held, id)
			if explain != nil {
				isFresh := hasSym && hasBit(freshBits, sym)
				var sp *float64
				rk := 0
				if hasSym {
					sp, rk = scorePtr(sym), int(rankOf[sym])
				}
				if truncateWeightWith(weight, tolerance).IsZero() {
					origReason := ""
					if !isFresh {
						origReason = reasonHolding
						if prevItem, ok := explain.items[id]; ok && prevItem.Reason != "" && prevItem.Reason != reasonNotRebalanced {
							origReason = reasonHolding + ":" + prevItem.Reason
						}
					}
					if result.truncatedReasons == nil {
						result.truncatedReasons = make(map[string]string)
					}
					result.truncatedReasons[id] = origReason
					explain.reject(id, StageDropped, reasonWeightTruncatedZero, sp, rk)
					continue
				}
				explain.weight(id, weight, sp, rk, isFresh)
			}
		}
		for _, id := range previous.Held {
			if sym, ok := syms.Lookup(id); ok && hasBit(sets.frozenBits, sym) {
				held = append(held, id)
			}
		}
		sort.Strings(held)
		result.state.Held = held
		result.weights = weights
	}

	if stops != nil {
		if explain != nil {
			var weighted map[string]bool
			if result.useDenseWeights {
				weighted = make(map[string]bool, len(result.denseWeights))
				for _, dw := range result.denseWeights {
					weighted[syms.ID(dw.sym)] = true
				}
			} else {
				weighted = make(map[string]bool, len(weights))
				for id := range weights {
					weighted[id] = true
				}
			}
			applyStopItems(explain, weighted, stops.stopped, stops.units)
		}
		if rule.Rule.Holding == nil {
			state := make(map[string]StopEntry, len(result.state.Held))
			for _, id := range result.state.Held {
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
	if explain != nil {
		result.items = explain.list()
	}
	return result, nil
}

type denseHoldingOutcome struct {
	rebuilt      bool
	chosen       []uint32
	freshBits    []uint64
	weights      map[string]quant.Decimal
	denseWeights []denseSymWeight
	useDense     bool
	batches      []HoldingBatch
	notes        []string
}

func batchHasDense(b *HoldingBatch, syms *SymbolIndex) bool {
	return b.denseSyms == syms && (b.denseDirty || len(b.dense) == len(b.BaseWeights))
}

func denseHoldingRebuilds(holding *dsl.Holding, barIndex int64, clock HoldingClock, previous RuleState, dst []int) []int {
	rebuild := dst[:0]
	findEst := func(offset int) (int64, bool) {
		for i := range previous.Batches {
			if previous.Batches[i].Offset == offset {
				return previous.Batches[i].EstablishedBar, true
			}
		}
		return 0, false
	}
	if holding.IsCalendar() {
		for _, day := range holding.Days {
			at, built := findEst(day)
			last, scheduled := clock.Scheduled[day]
			if !built || (scheduled && at < last) {
				rebuild = append(rebuild, day)
			}
		}
		return rebuild
	}
	current := int(floorMod(barIndex-clock.Anchor, int64(holding.Bars)))
	for _, offset := range holding.Offsets {
		at, built := findEst(offset)
		if offset == current || !built || barIndex-at >= int64(holding.Bars) {
			rebuild = append(rebuild, offset)
		}
	}
	return rebuild
}

func (c *denseEvalCtx) denseEvaluateHolding(
	ruleIdx int, sets *denseRuleSets, previous RuleState, rebuild []int,
	ordered []uint32, scores []float64,
	pick func(eligible []uint32, bufferHeld []string) []uint32,
	explain *explanation, rankOf []int32, stops *denseStopTracker,
	count int, capShortEmitted bool, capShortText string,
) (denseHoldingOutcome, error) {
	rp := &c.schema.RulePlans[ruleIdx]
	rule := rp.rule
	holding := rule.Rule.Holding
	view := c.ruleView[ruleIdx]
	syms := c.syms
	numSyms := syms.Len()

	outcome := denseHoldingOutcome{}
	if explain != nil {
		outcome.freshBits = make([]uint64, bitWords(numSyms))
	}
	availBits := ensureBits(c.session.tmpBits2, numSyms)
	c.session.tmpBits2 = availBits
	for _, sym := range sets.available {
		setBit(availBits, sym)
	}
	for _, sym := range sets.frozen {
		setBit(availBits, sym)
	}
	for _, sym := range sets.retired {
		setBit(availBits, sym)
	}

	var stoppedIn map[int]map[string]bool
	var updatedIn map[int]map[string]StopEntry
	var entriesChanged map[int]bool
	var denseStoppedIdx map[int][]bool
	var denseUpdatedItems map[int][]denseBatchItem
	if stops != nil && len(previous.Batches) > 0 {
		for bi := range previous.Batches {
			batch := previous.Batches[bi]
			if batchHasDense(&batch, syms) {
				var stoppedFlags []bool
				var updDense []denseBatchItem
				anyStopped := false
				changed := false
				items := batch.dense
				for k := range items {
					item := items[k]
					isFrozen := hasBit(sets.frozenBits, item.sym)
					switch {
					case !item.hasEntry:
						if !isFrozen {
							if closePrice, ok := stops.openPriceSym(item.sym); ok {
								if c.fastState {
									c.session.peakUndo = append(c.session.peakUndo, densePeakUndo{
										items: items, idx: k, hasEntry: false,
										priceVal: item.priceVal, peakVal: item.peakVal, entryBar: item.entryBar,
									})
									items[k].hasEntry = true
									items[k].priceVal = closePrice
									items[k].peakVal = closePrice
									items[k].entryBar = stops.barIndex
									changed = true
								} else {
									if updDense == nil {
										updDense = slices.Clone(items)
									}
									updDense[k].hasEntry = true
									updDense[k].priceVal = closePrice
									updDense[k].peakVal = closePrice
									updDense[k].entryBar = stops.barIndex
									changed = true
								}
							}
						}
					case isFrozen:
					default:
						newPeak, peakChanged, hit := stops.checkNumeric(item.sym, syms.ID(item.sym), item.priceVal, item.peakVal)
						if hit {
							if stoppedFlags == nil {
								stoppedFlags = make([]bool, len(items))
							}
							stoppedFlags[k] = true
							anyStopped = true
							changed = true
						} else if peakChanged {
							if c.fastState {
								c.session.peakUndo = append(c.session.peakUndo, densePeakUndo{
									items: items, idx: k, hasEntry: true,
									priceVal: item.priceVal, peakVal: item.peakVal, entryBar: item.entryBar,
								})
								items[k].peakVal = newPeak
								changed = true
							} else {
								if updDense == nil {
									updDense = slices.Clone(items)
								}
								updDense[k].peakVal = newPeak
								changed = true
							}
						}
					}
				}
				if anyStopped {
					if denseStoppedIdx == nil {
						denseStoppedIdx = make(map[int][]bool, len(previous.Batches))
					}
					denseStoppedIdx[batch.Offset] = stoppedFlags
				}
				if updDense != nil {
					if denseUpdatedItems == nil {
						denseUpdatedItems = make(map[int][]denseBatchItem, len(previous.Batches))
					}
					denseUpdatedItems[batch.Offset] = updDense
				}
				if changed {
					if entriesChanged == nil {
						entriesChanged = make(map[int]bool, len(previous.Batches))
					}
					entriesChanged[batch.Offset] = true
				}
				continue
			}

			var bStopped map[string]bool
			var bUpdated map[string]StopEntry
			changed := false
			keptEntryCount := 0
			ensureUpdated := func() {
				if bUpdated != nil {
					return
				}
				bUpdated = make(map[string]StopEntry, len(batch.BaseWeights))
				for eid, e := range batch.Entries {
					if _, present := batch.BaseWeights[eid]; present {
						bUpdated[eid] = e
					}
				}
			}
			for id := range batch.BaseWeights {
				entry, has := batch.Entries[id]
				sym, hasSym := syms.Lookup(id)
				isFrozen := hasSym && hasBit(sets.frozenBits, sym)
				switch {
				case !has:
					if opened, ok := stops.open(id); ok && !isFrozen {
						ensureUpdated()
						bUpdated[id] = opened
						changed = true
						keptEntryCount++
					}
				case isFrozen:
					keptEntryCount++
					if bUpdated != nil {
						bUpdated[id] = entry
					}
				default:
					updated, hit := stops.check(id, entry)
					if hit {
						if bStopped == nil {
							bStopped = make(map[string]bool, 4)
						}
						bStopped[id] = true
						ensureUpdated()
						delete(bUpdated, id)
						changed = true
					} else {
						keptEntryCount++
						if updated != entry {
							ensureUpdated()
							bUpdated[id] = updated
							changed = true
						} else if bUpdated != nil {
							bUpdated[id] = updated
						}
					}
				}
			}
			if !changed && keptEntryCount != len(batch.Entries) {
				ensureUpdated()
				changed = true
			}
			if len(bStopped) > 0 {
				if stoppedIn == nil {
					stoppedIn = make(map[int]map[string]bool, len(previous.Batches))
				}
				stoppedIn[batch.Offset] = bStopped
			}
			if len(bUpdated) > 0 {
				if updatedIn == nil {
					updatedIn = make(map[int]map[string]StopEntry, len(previous.Batches))
				}
				updatedIn[batch.Offset] = bUpdated
			}
			if changed {
				if entriesChanged == nil {
					entriesChanged = make(map[int]bool, len(previous.Batches))
				}
				entriesChanged[batch.Offset] = true
			}
		}
	}

	findPrevBatch := func(offset int) (HoldingBatch, bool) {
		for _, b := range previous.Batches {
			if b.Offset == offset {
				return b, true
			}
		}
		return HoldingBatch{}, false
	}
	offsetIdxOf := func(offset int) int {
		for idx, v := range rp.holdingOffsets {
			if v == offset {
				return idx
			}
		}
		return -1
	}

	var batches []HoldingBatch
	if c.fastState {
		p := c.session.fastParity
		if len(c.session.batchSliceBuf[p]) <= ruleIdx {
			next := make([][]HoldingBatch, len(c.schema.RulePlans))
			copy(next, c.session.batchSliceBuf[p])
			c.session.batchSliceBuf[p] = next
		}
		buf := c.session.batchSliceBuf[p][ruleIdx][:0]
		if cap(buf) < len(rp.holdingOffsets) {
			buf = make([]HoldingBatch, 0, len(rp.holdingOffsets))
		}
		batches = buf
	} else {
		batches = make([]HoldingBatch, 0, len(rp.holdingOffsets))
	}
	for _, offset := range holding.BatchKeys() {
		batch, carried := findPrevBatch(offset)
		if !carried || containsInt(rebuild, offset) {
			continue
		}
		if batchHasDense(&batch, syms) {
			stoppedFlags := denseStoppedIdx[batch.Offset]
			items := batch.dense
			if upd := denseUpdatedItems[batch.Offset]; upd != nil {
				items = upd
			}
			allKept := stoppedFlags == nil
			if allKept {
				for k := range items {
					if !hasBit(availBits, items[k].sym) {
						allKept = false
						break
					}
				}
			}
			if allKept {
				if c.fastState {
					if entriesChanged[batch.Offset] {
						batch.denseDirty = true
					}
					batches = append(batches, batch)
					continue
				}
				if stops == nil || (!entriesChanged[batch.Offset] && !batch.denseDirty) {
					batches = append(batches, batch)
					continue
				}
				var keptEntries map[string]StopEntry
				for k := range items {
					if items[k].hasEntry {
						if keptEntries == nil {
							keptEntries = make(map[string]StopEntry, len(items))
						}
						keptEntries[syms.ID(items[k].sym)] = StopEntry{
							Price: formatPrice(items[k].priceVal),
							Bar:   items[k].entryBar,
							Peak:  formatPrice(items[k].peakVal),
						}
					}
				}
				bw := batch.BaseWeights
				if batch.denseDirty {
					bw = make(map[string]quant.Decimal, len(items))
					for k := range items {
						bw[syms.ID(items[k].sym)] = items[k].weight
					}
				}
				batches = append(batches, HoldingBatch{
					Offset:         batch.Offset,
					EstablishedBar: batch.EstablishedBar,
					BaseWeights:    bw,
					Entries:        keptEntries,
					dense:          items,
					denseSyms:      syms,
					denseDirty:     false,
				})
				continue
			}

			if c.fastState {
				offIdx := offsetIdxOf(batch.Offset)
				nextBank := batch.poolBank ^ 1
				keptDense := c.session.getBatchItemsBuf(ruleIdx, offIdx, nextBank, len(items))
				for k := range items {
					if stoppedFlags != nil && stoppedFlags[k] {
						continue
					}
					if hasBit(availBits, items[k].sym) {
						keptDense = append(keptDense, items[k])
					}
				}
				c.session.putBatchItemsBuf(ruleIdx, offIdx, nextBank, keptDense)
				batches = append(batches, HoldingBatch{
					Offset:         batch.Offset,
					EstablishedBar: batch.EstablishedBar,
					dense:          keptDense,
					denseSyms:      syms,
					denseDirty:     true,
					poolBank:       nextBank,
				})
				continue
			}
			keptDense := make([]denseBatchItem, 0, len(items))
			kept := make(map[string]quant.Decimal, len(items))
			var keptEntries map[string]StopEntry
			for k := range items {
				if stoppedFlags != nil && stoppedFlags[k] {
					continue
				}
				if hasBit(availBits, items[k].sym) {
					it := items[k]
					id := syms.ID(it.sym)
					keptDense = append(keptDense, it)
					kept[id] = it.weight
					if stops != nil && it.hasEntry {
						if keptEntries == nil {
							keptEntries = make(map[string]StopEntry, len(items))
						}
						keptEntries[id] = StopEntry{
							Price: formatPrice(it.priceVal),
							Bar:   it.entryBar,
							Peak:  formatPrice(it.peakVal),
						}
					}
				}
			}
			batches = append(batches, HoldingBatch{
				Offset:         batch.Offset,
				EstablishedBar: batch.EstablishedBar,
				BaseWeights:    kept,
				Entries:        keptEntries,
				dense:          keptDense,
				denseSyms:      syms,
				denseDirty:     false,
			})
			continue
		}

		bStopped := stoppedIn[batch.Offset]
		// Copy-On-Write：若本批次内无标的止损且全部仍在 availBits 中，零分配直接复用 batch.BaseWeights。
		allKept := len(bStopped) == 0
		if allKept {
			for id := range batch.BaseWeights {
				if sym, ok := syms.Lookup(id); !ok || !hasBit(availBits, sym) {
					allKept = false
					break
				}
			}
		}
		if allKept {
			if stops == nil || !entriesChanged[batch.Offset] {
				batches = append(batches, batch)
				continue
			}
			var keptEntries map[string]StopEntry
			if upd := updatedIn[batch.Offset]; len(upd) > 0 {
				keptEntries = upd
			}
			batches = append(batches, HoldingBatch{Offset: batch.Offset, EstablishedBar: batch.EstablishedBar, BaseWeights: batch.BaseWeights, Entries: keptEntries})
			continue
		}

		kept := make(map[string]quant.Decimal, len(batch.BaseWeights))
		var keptEntries map[string]StopEntry
		upd := updatedIn[batch.Offset]
		if stops != nil && upd == nil && !entriesChanged[batch.Offset] {
			upd = batch.Entries
		}
		for id, w := range batch.BaseWeights {
			if bStopped != nil && bStopped[id] {
				continue
			}
			if sym, ok := syms.Lookup(id); ok && hasBit(availBits, sym) {
				kept[id] = w
				if upd != nil {
					if entry, ok := upd[id]; ok {
						if keptEntries == nil {
							keptEntries = make(map[string]StopEntry, len(batch.BaseWeights))
						}
						keptEntries[id] = entry
					}
				}
			}
		}
		batches = append(batches, HoldingBatch{Offset: batch.Offset, EstablishedBar: batch.EstablishedBar, BaseWeights: kept, Entries: keptEntries})
	}

	if len(rebuild) > 0 {
		outcome.rebuilt = true
		eligible := ordered
		if stops != nil {
			eligible = denseWithoutExcluded(ordered, stops, syms)
		}
		chosen := pick(eligible, nil)
		outcome.chosen = chosen

		var base map[string]quant.Decimal
		var baseShares []quant.Decimal // 与 chosen 一一对应的零 map 份额（default 分支启用）
		var nonPosBits []uint64
		switch rule.Rule.Weight.Method {
		case dsl.WeightMethodColumn:
			var nonPos []uint32
			var posCount int
			if rule.Rule.Weight.HasCap {
				var ok bool
				base, nonPos, posCount, ok = c.denseAllocateColumnRatioCappedFast(chosen, rule.Rule.Weight.Cap, rule.Rule.Weight.Total, rp.weightCol, view)
				if !ok {
					capRat := new(big.Rat).Quo(rule.Rule.Weight.Cap.Rat(), rule.Rule.Weight.Total.Rat())
					base, nonPos, posCount = c.denseAllocateColumnRat(chosen, big.NewRat(1, 1), capRat, rp.weightCol, view, nil)
				}
			} else {
				base, nonPos, posCount = c.denseAllocateColumnRat(chosen, big.NewRat(1, 1), nil, rp.weightCol, view, nil)
			}
			if len(nonPos) > 0 {
				nonPosBits = make([]uint64, bitWords(numSyms))
				for _, sym := range nonPos {
					setBit(nonPosBits, sym)
					if explain != nil {
						sc := scores[sym]
						explain.reject(syms.ID(sym), StageDropped, reasonWeightNonPositive, &sc, int(rankOf[sym]))
					}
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
			var nonPos []uint32
			var posCount int
			base, nonPos, posCount = c.denseAllocateSignalRat(chosen, big.NewRat(1, 1), capRat, scores, rule.Rule.Side)
			if len(nonPos) > 0 {
				nonPosBits = make([]uint64, bitWords(numSyms))
				for _, sym := range nonPos {
					setBit(nonPosBits, sym)
					if explain != nil {
						sc := scores[sym]
						explain.reject(syms.ID(sym), StageDropped, reasonSignalNonPositive, &sc, int(rankOf[sym]))
					}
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
			if len(chosen) > 0 {
				baseShares = c.session.weights.sharesFor(len(chosen), rule.Rule.Weight, true)
			}
		}

		afterBind := &c.session.afterBind
		if rp.filterAfter != nil {
			bindExprView(view, rp.filterAfter, nil, afterBind)
		}
		rawCap := len(base)
		if baseShares != nil {
			rawCap = len(baseShares)
		}
		var rawItems []denseBatchItem
		if c.fastState {
			if cap(c.session.rawItemsScratch) < rawCap {
				c.session.rawItemsScratch = make([]denseBatchItem, 0, max(rawCap, cap(c.session.rawItemsScratch)*2))
			}
			rawItems = c.session.rawItemsScratch[:0]
		} else {
			rawItems = make([]denseBatchItem, 0, rawCap)
		}
		for ci, sym := range chosen {
			if hasBit(nonPosBits, sym) {
				continue
			}
			id := syms.ID(sym)
			sc := scores[sym]
			if rp.filterAfter != nil {
				ok, err := denseRunBool(rp.filterAfter, afterBind, sym, id, sc)
				if err != nil {
					return outcome, fmt.Errorf("filter_after 在 %s 上执行失败：%w", id, err)
				}
				if !ok {
					if explain != nil {
						explain.reject(id, StageDropped, "filter_after", &sc, int(rankOf[sym]))
					}
					continue
				}
			}
			var w quant.Decimal
			if baseShares != nil {
				w = baseShares[ci]
			} else {
				w = base[id]
			}
			if w.IsZero() {
				if explain != nil {
					explain.reject(id, StageDropped, reasonWeightTruncatedZero, &sc, int(rankOf[sym]))
				}
				continue
			}
			item := denseBatchItem{sym: sym, weight: w}
			if stops != nil {
				if closePrice, ok := stops.openPriceSym(sym); ok {
					item.hasEntry = true
					item.priceVal = closePrice
					item.peakVal = closePrice
					item.entryBar = stops.barIndex
				}
			}
			rawItems = append(rawItems, item)
			if outcome.freshBits != nil {
				setBit(outcome.freshBits, sym)
			}
		}
		if c.fastState {
			c.session.rawItemsScratch = rawItems
		}
		for rIdx, target := range rebuild {
			established := establishedBar(holding, c.df.BarIndex, c.df.Holdings[rule.Rule.ID], target)
			if c.fastState {
				offIdx := offsetIdxOf(target)
				nextBank := uint8(0)
				if prevB, found := findPrevBatch(target); found {
					nextBank = prevB.poolBank ^ 1
				}
				batchItems := c.session.getBatchItemsBuf(ruleIdx, offIdx, nextBank, len(rawItems))
				batchItems = append(batchItems, rawItems...)
				c.session.putBatchItemsBuf(ruleIdx, offIdx, nextBank, batchItems)
				batches = append(batches, HoldingBatch{
					Offset:         target,
					EstablishedBar: established,
					dense:          batchItems,
					denseSyms:      syms,
					denseDirty:     true,
					poolBank:       nextBank,
				})
				continue
			}
			batchItems := rawItems
			if rIdx > 0 {
				batchItems = slices.Clone(rawItems)
			}
			bWeights := make(map[string]quant.Decimal, len(batchItems))
			var opened map[string]StopEntry
			for _, it := range batchItems {
				id := syms.ID(it.sym)
				bWeights[id] = it.weight
				if it.hasEntry {
					if opened == nil {
						opened = make(map[string]StopEntry, len(batchItems))
					}
					opened[id] = StopEntry{
						Price: formatPrice(it.priceVal),
						Bar:   it.entryBar,
						Peak:  formatPrice(it.peakVal),
					}
				}
			}
			batches = append(batches, HoldingBatch{
				Offset:         target,
				EstablishedBar: established,
				BaseWeights:    bWeights,
				Entries:        opened,
				dense:          batchItems,
				denseSyms:      syms,
				denseDirty:     false,
			})
		}
	}

	for i := 1; i < len(batches); i++ {
		cur := batches[i]
		j := i - 1
		for j >= 0 && batches[j].Offset > cur.Offset {
			batches[j+1] = batches[j]
			j--
		}
		batches[j+1] = cur
	}
	if c.fastState {
		c.session.batchSliceBuf[c.session.fastParity][ruleIdx] = batches
	}
	sortedOffsets := rp.holdingOffsets
	perBatchSlice := rp.holdingBudgets
	budgetOf := func(offset int) quant.Decimal {
		for idx, v := range sortedOffsets {
			if v == offset {
				return perBatchSlice[idx]
			}
		}
		return quant.Zero()
	}

	// 使用会话连续缓冲与位图按槽位汇总各批次权重（位图扫描天然按 sym 升序，消除 200+ 标的的 pdqsort）。
	s := c.session
	if cap(s.batchWeights) < numSyms {
		s.batchWeights = make([]quant.Decimal, numSyms)
		s.batchEpoch = make([]uint32, numSyms)
	} else {
		s.batchWeights = s.batchWeights[:numSyms]
		s.batchEpoch = s.batchEpoch[:numSyms]
	}
	s.batchBits = ensureBits(s.batchBits, numSyms)
	s.batchCurEpoch++
	if s.batchCurEpoch == 0 {
		clear(s.batchEpoch)
		s.batchCurEpoch = 1
	}
	bEp := s.batchCurEpoch
	var extraWeights map[string]quant.Decimal
	for bi := range batches {
		batch := &batches[bi]
		budget := budgetOf(batch.Offset)
		if batchHasDense(batch, syms) {
			for k := range batch.dense {
				it := batch.dense[k]
				share := it.weight.Mul(budget)
				sym := it.sym
				if s.batchEpoch[sym] != bEp {
					s.batchEpoch[sym] = bEp
					s.batchWeights[sym] = share
					setBit(s.batchBits, sym)
				} else {
					s.batchWeights[sym] = s.batchWeights[sym].Add(share)
				}
			}
			continue
		}
		for id, base := range batch.BaseWeights {
			share := base.Mul(budget)
			if sym, ok := syms.Lookup(id); ok {
				if s.batchEpoch[sym] != bEp {
					s.batchEpoch[sym] = bEp
					s.batchWeights[sym] = share
					setBit(s.batchBits, sym)
				} else {
					s.batchWeights[sym] = s.batchWeights[sym].Add(share)
				}
			} else {
				if extraWeights == nil {
					extraWeights = make(map[string]quant.Decimal)
				}
				extraWeights[id] = extraWeights[id].Add(share)
			}
		}
	}
	s.batchSyms = appendBitsToSlice(s.batchSyms, s.batchBits)
	if len(extraWeights) == 0 {
		syms.sortByID(s.batchSyms)
		hw := s.holdingWeightsBuf[:0]
		if cap(hw) < len(s.batchSyms) {
			hw = make([]denseSymWeight, 0, len(s.batchSyms))
		}
		if rule.Rule.Weight.HasCap && len(s.batchSyms) > 0 {
			if cap(s.capSliceBuf) < len(s.batchSyms) {
				s.capSliceBuf = make([]quant.Decimal, len(s.batchSyms))
			} else {
				s.capSliceBuf = s.capSliceBuf[:len(s.batchSyms)]
			}
			for i, sym := range s.batchSyms {
				s.capSliceBuf[i] = s.batchWeights[sym]
			}
			s.capSliceBuf = quant.ApplyCap(s.capSliceBuf, rule.Rule.Weight.Cap, s.capSliceBuf)
			for i, sym := range s.batchSyms {
				hw = append(hw, denseSymWeight{sym: sym, weight: s.capSliceBuf[i]})
			}
		} else {
			for _, sym := range s.batchSyms {
				hw = append(hw, denseSymWeight{sym: sym, weight: s.batchWeights[sym]})
			}
		}
		s.holdingWeightsBuf = hw
		outcome.denseWeights = hw
		outcome.useDense = true
		outcome.batches = batches
		return outcome, nil
	}
	weights := make(map[string]quant.Decimal, len(s.batchSyms)+len(extraWeights))
	for _, sym := range s.batchSyms {
		weights[syms.ID(sym)] = s.batchWeights[sym]
	}
	for id, w := range extraWeights {
		weights[id] = w
	}
	if rule.Rule.Weight.HasCap {
		weights = applyCap(sortedIDs(weights), weights, rule.Rule.Weight.Cap)
	}
	outcome.weights = weights
	outcome.batches = batches
	return outcome, nil
}

// ---------- 高速 hold 规则求值（保留全部状态字段：TruncatedZero / WeightValues / Groups） ----------

func (c *denseEvalCtx) denseEvaluateHold(ruleIdx int, sets *denseRuleSets, previous RuleState, tolerance quant.Decimal) (ruleResult, error) {
	rp := &c.schema.RulePlans[ruleIdx]
	rule := rp.rule
	hold := rule.Rule.Hold
	view := c.ruleView[ruleIdx]
	viewID := c.ruleViewID[ruleIdx]
	syms := c.syms
	numSyms := syms.Len()
	bar := c.df.BarIndex

	result := ruleResult{weights: map[string]quant.Decimal{}}
	var explain *explanation
	if c.explain {
		explain = newExplanation(rule.Rule.ID, tolerance)
	}

	first := previous.Hold == nil
	prior := previous.Hold
	if prior == nil {
		prior = &HoldState{}
	}
	decide, decided := denseHoldDecision(rule, c.df.BarIndex, c.df.Holdings, sets.waived, prior, first)
	stops := newDenseStopTracker(rp, view, syms, bar, previous)

	// 1. filter 与 score（复用 session 缓冲）
	filterOKBits := ensureBits(c.session.holdFilterBits, numSyms)
	c.session.holdFilterBits = filterOKBits
	passed := c.session.passedBuf[:0]
	if cap(passed) < len(sets.available) {
		passed = make([]uint32, 0, len(sets.available))
	}
	if rp.filter == nil {
		for _, sym := range sets.available {
			setBit(filterOKBits, sym)
			passed = append(passed, sym)
		}
	} else {
		filterBind := &c.session.filterBind
		bindExprView(view, rp.filter, nil, filterBind)
		for _, sym := range sets.available {
			ok, err := denseRunBool(rp.filter, filterBind, sym, syms.ID(sym), 0)
			if err != nil {
				return ruleResult{}, fmt.Errorf("filter 在 %s 上执行失败：%w", syms.ID(sym), err)
			}
			if ok {
				setBit(filterOKBits, sym)
				passed = append(passed, sym)
			} else {
				result.filtered++
			}
		}
	}
	c.session.passedBuf = passed
	scored := denseEvaluateNumeric(viewID, view, rp.score, passed, syms, c.session, c.explain)
	live := c.session.liveBuf[:0]
	if cap(live) < len(passed) {
		live = make([]uint32, 0, len(passed))
	}
	for _, sym := range passed {
		if !hasBit(scored.failBit, sym) {
			live = append(live, sym)
		}
	}
	c.session.liveBuf = live
	result.scored = len(live)

	ordered := denseOrderByRank(live, scored.values, rule.Rule.Select.UsesBottom(), syms, c.session, true, c.session.orderedBuf)
	c.session.orderedBuf = ordered
	rankOf := c.session.rankBuf
	clear(rankOf)
	for i, sym := range ordered {
		rankOf[sym] = int32(i + 1)
	}
	scorePtr := func(sym uint32) *float64 {
		if rankOf[sym] > 0 {
			v := scored.values[sym]
			return &v
		}
		return nil
	}

	expBits := ensureBits(c.session.tmpBits1, numSyms)
	c.session.tmpBits1 = expBits
	for _, sym := range sets.expected {
		setBit(expBits, sym)
	}
	cooldown := make(map[string]int64, len(prior.Cooldown))
	for id, until := range prior.Cooldown {
		if until >= bar {
			cooldown[id] = until
		}
	}
	entered := make(map[string]int64, len(previous.Held))
	entries := make(map[string]StopEntry)
	exitedBits := ensureBits(c.session.holdExitedBits, numSyms)
	c.session.holdExitedBits = exitedBits
	exitSym := func(id string, sym uint32, hasSym bool) {
		if hasSym {
			setBit(exitedBits, sym)
		}
		delete(entries, id)
		if !hold.AllowReentry {
			cooldown[id] = bar + int64(hold.CooldownBars)
		}
	}

	holdExitBind := &c.session.exitBind
	if rp.holdExit != nil {
		bindExprView(view, rp.holdExit, nil, holdExitBind)
	}

	held := make([]string, 0, len(previous.Held))
	for _, id := range previous.Held {
		since, ok := prior.Entered[id]
		if !ok {
			since = bar
		}
		sym, hasSym := syms.Lookup(id)
		if hasSym && hasBit(sets.frozenBits, sym) {
			held = append(held, id)
			entered[id] = since
			if entry, ok := previous.Entries[id]; ok {
				entries[id] = entry
			}
			continue
		}
		if !hasSym || !hasBit(expBits, sym) {
			exitSym(id, sym, hasSym)
			continue
		}
		if hasBit(sets.retiredBits, sym) {
			exitSym(id, sym, true)
			if explain != nil {
				explain.items[id] = Item{RuleID: rule.Rule.ID, InstrumentID: id, Stage: StageAgedOut, Reason: ReasonAgedOutMax}
			}
			continue
		}
		if entry, ok := previous.Entries[id]; ok && stops != nil {
			updated, hit := stops.check(id, entry)
			if hit {
				setBit(exitedBits, sym)
				if explain != nil {
					explain.items[id] = Item{RuleID: rule.Rule.ID, InstrumentID: id, Stage: StageStopped, Reason: reasonExitStop + ":" + stops.stopped[id]}
				}
				continue
			}
			entries[id] = updated
		}
		if hasBit(sets.missingBits, sym) {
			exitSym(id, sym, true)
			if explain != nil {
				explain.items[id] = Item{RuleID: rule.Rule.ID, InstrumentID: id, Stage: StageMissing, Reason: reasonExitMissing}
			}
			continue
		}
		if decide {
			reason := ""
			switch {
			case !hasBit(filterOKBits, sym):
				reason = reasonExitFilter
			case rp.holdExit != nil:
				out, err := denseRunBool(rp.holdExit, holdExitBind, sym, id, 0)
				if err != nil {
					return ruleResult{}, fmt.Errorf("hold.exit 在 %s 上执行失败：%w", id, err)
				}
				if out {
					reason = reasonExitCondition
				}
			}
			if reason == "" && hold.MaxBars > 0 && bar-since >= int64(hold.MaxBars) {
				reason = reasonExitMaxBars
			}
			if reason != "" {
				exitSym(id, sym, true)
				if explain != nil {
					explain.reject(id, StageDropped, reason, scorePtr(sym), int(rankOf[sym]))
				}
				continue
			}
		}
		held = append(held, id)
		entered[id] = since
	}

	heldBits := ensureBits(c.session.holdHeldBits, numSyms)
	c.session.holdHeldBits = heldBits
	for _, id := range held {
		if sym, ok := syms.Lookup(id); ok {
			setBit(heldBits, sym)
		}
	}

	if decide && !rule.Rule.AllowEmpty && rule.Rule.Select.Count(len(passed)) > len(held) {
		prevHeldBits := ensureBits(c.session.tmpBits2, numSyms)
		c.session.tmpBits2 = prevHeldBits
		for _, id := range previous.Held {
			if sym, ok := syms.Lookup(id); ok {
				setBit(prevHeldBits, sym)
			}
		}
		candidates, valid := 0, 0
		for _, sym := range passed {
			if hasBit(prevHeldBits, sym) {
				continue
			}
			candidates++
			if !hasBit(scored.failBit, sym) {
				valid++
			}
		}
		if candidates > 0 && valid == 0 {
			return ruleResult{}, fmt.Errorf("score 对全部 %d 个通过 filter 的候选都无效", candidates)
		}
	}

	var freshBits []uint64
	if explain != nil {
		freshBits = make([]uint64, bitWords(numSyms))
	}
	notChosen := reasonNotRebalanced
	target := 0
	capShortEmitted := false
	var frozenGrps map[string]float64
	if rule.Rule.Select.Group != nil && len(prior.Groups) > 0 && len(sets.frozen) > 0 {
		frozenGrps = make(map[string]float64, len(sets.frozen))
		for _, sym := range sets.frozen {
			id := syms.ID(sym)
			if val, ok := prior.Groups[id]; ok {
				frozenGrps[id] = val
			}
		}
	}

	if decide {
		notChosen = reasonNotSelected
		target = rule.Rule.Select.Count(len(live))
		if note := capShortNote(rule, target); note != "" {
			result.notes = append(result.notes, note)
			capShortEmitted = true
		}
		var quota *denseGroupQuota
		if rule.Rule.Select.Group != nil {
			missingRank := denseSortedMissingFromRank(held, rankOf, syms)
			allForQuota := make([]uint32, 0, len(ordered)+len(missingRank))
			allForQuota = append(allForQuota, ordered...)
			allForQuota = append(allForQuota, missingRank...)
			quota = newDenseGroupQuota(rule.Rule.Select.Group, rp.groupCol, allForQuota, view, syms, frozenGrps)
			for _, sym := range denseRankedFirstSyms(held, rankOf, syms) {
				quota.admit(sym)
			}
		}
		whereBind := &c.session.whereBind
		entryBind := &c.session.entryBind
		if rp.selectWhere != nil {
			bindExprView(view, rp.selectWhere, nil, whereBind)
		}
		if rp.holdEntry != nil {
			bindExprView(view, rp.holdEntry, nil, entryBind)
		}
		free := target - len(held)
		for _, sym := range ordered {
			if hasBit(heldBits, sym) {
				continue
			}
			if hasBit(exitedBits, sym) && !hold.AllowReentry {
				continue
			}
			id := syms.ID(sym)
			reason, stage := "", StageScored
			switch {
			case stops.excluded(id):
				reason, stage = reasonCooldown, StageDropped
			case inCooldown(cooldown, id, bar):
				reason, stage = reasonHoldCooling, StageIdle
			case free <= 0:
				reason = reasonNotSelected
			}
			if reason == "" && rp.selectWhere != nil {
				ok := false
				if denseRowHas(view, rp.selectWhere, sym) {
					var err error
					if ok, err = denseRunBool(rp.selectWhere, whereBind, sym, id, scored.values[sym]); err != nil {
						return ruleResult{}, fmt.Errorf("select.where 在 %s 上执行失败：%w", id, err)
					}
				}
				if !ok {
					reason = "select.where"
				}
			}
			if reason == "" {
				ok, err := denseHoldCanEnter(rp, view, entryBind, holdExitBind, sym, id, hold.AllowReentry)
				if err != nil {
					return ruleResult{}, err
				}
				if !ok {
					reason, stage = reasonHoldNotEntered, StageIdle
				}
			}
			if reason == "" && rule.Rule.Weight.Method == dsl.WeightMethodColumn {
				if rp.weightCol < 0 || !hasBit(view.RowPresent, sym) || !hasBit(view.ColPresent[rp.weightCol], sym) {
					reason, stage = reasonWeightNonPositive, StageDropped
				} else {
					v := view.ColValues[rp.weightCol][sym]
					if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
						reason, stage = reasonWeightNonPositive, StageDropped
					}
				}
			}
			if reason == "" {
				reason = quota.admit(sym)
			}
			if reason != "" {
				if explain != nil {
					explain.reject(id, stage, reason, scorePtr(sym), int(rankOf[sym]))
				}
				continue
			}
			held = append(held, id)
			entered[id] = bar
			setBit(heldBits, sym)
			if freshBits != nil {
				setBit(freshBits, sym)
			}
			free--
		}
	}

	if explain != nil {
		for _, sym := range sets.available {
			id := syms.ID(sym)
			if _, ok := explain.items[id]; ok {
				continue
			}
			if hasBit(heldBits, sym) {
				continue
			}
			switch {
			case !hasBit(filterOKBits, sym):
				explain.reject(id, StageFiltered, "filter", nil, 0)
			case hasBit(scored.failBit, sym):
				explain.reject(id, StageDropped, scored.failed[sym], nil, 0)
			default:
				explain.reject(id, StageScored, notChosen, scorePtr(sym), int(rankOf[sym]))
			}
		}
	}
	result.selected = len(held)

	// 4. 配权（严格保留 truncatedZero 与 knownWeightValues，不受 Explain=false 影响）
	var weights map[string]quant.Decimal
	var base map[string]quant.Decimal
	var knownWeightValues map[string]float64
	var truncatedZero map[string]bool
	if rule.Rule.Weight.Method == dsl.WeightMethodColumn {
		var ratOverrides map[string]*big.Rat
		var frozenNotes []string
		knownWeightValues, ratOverrides, frozenNotes = c.denseHoldWeightValues(rp, held, view, sets.frozenBits, prior.WeightValues)
		recomputing := !rule.Rule.Holding.IsCalendar() || decide || prior.Weights == nil
		if recomputing {
			result.notes = append(result.notes, frozenNotes...)
		}
		if rule.Rule.Holding.IsCalendar() {
			var calNotes []string
			var err error
			weights, base, truncatedZero, calNotes, err = c.denseHoldCalendarWeights(rule, held, rankOf, decide, prior, knownWeightValues, ratOverrides, target, capShortEmitted)
			if err != nil {
				return ruleResult{}, err
			}
			result.notes = append(result.notes, calNotes...)
		} else {
			order := denseRankedFirstIDs(held, rankOf, syms)
			var nonPositive []string
			var posCount int
			weights, nonPositive, posCount = allocateColumn(order, rule.Rule.Weight, knownWeightValues, ratOverrides)
			if len(order) > 0 && posCount == 0 {
				result.notes = append(result.notes, fmt.Sprintf("规则 %s 的权重列 %s 对全部 %d 个持有标的不大于 0，本规则预算留作现金", rule.Rule.ID, rule.Rule.Weight.Column, len(order)))
			} else if posCount > 0 && (!capShortEmitted || posCount < target) {
				if note := columnCapShortNote(rule, posCount); note != "" {
					result.notes = append(result.notes, note)
				}
			}
			if explain != nil {
				for _, id := range nonPositive {
					if sym, ok := syms.Lookup(id); ok && hasBit(sets.frozenBits, sym) {
						continue
					}
					var sp *float64
					rk := 0
					if sym, ok := syms.Lookup(id); ok {
						sp, rk = scorePtr(sym), int(rankOf[sym])
					}
					explain.reject(id, StageDropped, reasonWeightNonPositive, sp, rk)
				}
			}
			truncatedZero = make(map[string]bool)
			for id, w := range weights {
				if w.IsZero() {
					truncatedZero[id] = true
				}
			}
		}
	} else if rule.Rule.Holding.IsCalendar() {
		var err error
		weights, base, _, _, err = c.denseHoldCalendarWeights(rule, held, rankOf, decide, prior, nil, nil, target, capShortEmitted)
		if err != nil {
			return ruleResult{}, err
		}
	} else {
		order := denseRankedFirstIDs(held, rankOf, syms)
		weights = make(map[string]quant.Decimal, len(order))
		if len(order) > 0 {
			shares := c.session.weights.sharesFor(len(order), rule.Rule.Weight, false)
			for i, id := range order {
				weights[id] = shares[i]
			}
		}
	}

	short := rule.Rule.Side == dsl.SideShort
	for _, id := range sortedIDs(weights) {
		sym, hasSym := syms.Lookup(id)
		if hasSym && hasBit(sets.frozenBits, sym) {
			delete(weights, id)
			continue
		}
		weight := weights[id]
		if weight.IsZero() {
			delete(weights, id)
			if explain != nil && rule.Rule.Weight.Method == dsl.WeightMethodColumn {
				reason := reasonWeightNonPositive
				if truncatedZero[id] {
					reason = reasonWeightTruncatedZero
				}
				var sp *float64
				rk := 0
				if hasSym {
					sp, rk = scorePtr(sym), int(rankOf[sym])
				}
				explain.reject(id, StageDropped, reason, sp, rk)
			}
			continue
		}
		if short {
			weight = weight.Neg()
			weights[id] = weight
		}
		if explain != nil {
			origReason := reasonHoldKept
			if hasSym && hasBit(freshBits, sym) {
				origReason = reasonHoldEntered
			}
			var sp *float64
			rk := 0
			if hasSym {
				sp, rk = scorePtr(sym), int(rankOf[sym])
			}
			if truncateWeightWith(weight, tolerance).IsZero() {
				if result.truncatedReasons == nil {
					result.truncatedReasons = make(map[string]string)
				}
				result.truncatedReasons[id] = origReason
				explain.reject(id, StageDropped, reasonWeightTruncatedZero, sp, rk)
				continue
			}
			explain.weight(id, weight, sp, rk, true)
			item := explain.items[id]
			item.Reason = origReason
			explain.items[id] = item
		}
	}
	result.weights = weights

	// 5. 状态（完整构造，Explain=false 不跳过任何状态字段）
	sort.Strings(held)
	result.state.Held = held
	state := &HoldState{Decided: decided, Weights: base}
	if len(truncatedZero) > 0 && rule.Rule.Holding.IsCalendar() {
		saved := make(map[string]bool, len(truncatedZero))
		for _, id := range held {
			if truncatedZero[id] {
				saved[id] = true
			}
		}
		if len(saved) > 0 {
			state.TruncatedZero = saved
		}
	}
	if len(knownWeightValues) > 0 {
		state.WeightValues = make(map[string]float64, len(held))
		for _, id := range held {
			if value, ok := knownWeightValues[id]; ok {
				state.WeightValues[id] = value
			}
		}
		if len(state.WeightValues) == 0 {
			state.WeightValues = nil
		}
	}
	if group := rule.Rule.Select.Group; group != nil {
		for _, id := range held {
			if sym, ok := syms.Lookup(id); ok {
				if value, ok := denseGroupValue(rp.groupCol, sym, view, syms, frozenGrps); ok {
					if state.Groups == nil {
						state.Groups = make(map[string]float64, len(held))
					}
					state.Groups[id] = value
				}
			}
		}
	}
	if len(entered) > 0 {
		state.Entered = make(map[string]int64, len(held))
		for _, id := range held {
			state.Entered[id] = entered[id]
		}
	}
	for id, until := range cooldown {
		if until > bar {
			if state.Cooldown == nil {
				state.Cooldown = make(map[string]int64)
			}
			state.Cooldown[id] = until
		}
	}
	result.state.Hold = state

	if stops != nil {
		open := make(map[string]StopEntry, len(held))
		for _, id := range held {
			if entry, ok := entries[id]; ok {
				open[id] = entry
			} else if entry, ok := stops.open(id); ok {
				open[id] = entry
			}
		}
		if len(open) > 0 {
			result.state.Entries = open
		}
		result.state.Cooldown = stops.cooldownState()
		result.stops = stops.counts
	}
	if raw, err := json.Marshal(state); err == nil && len(raw) > holdStateNoteBytes {
		result.notes = append(result.notes, fmt.Sprintf("规则 %s 的 hold 状态有 %d 字节，超过 %d 字节", rule.Rule.ID, len(raw), holdStateNoteBytes))
	}
	if explain != nil {
		result.items = explain.list()
	}
	return result, nil
}

func denseHoldDecision(rule *dsl.CompiledRule, barIndex int64, holdings map[string]HoldingClock, waived bool, prior *HoldState, first bool) (bool, int64) {
	if waived {
		return false, prior.Decided
	}
	holding := rule.Rule.Holding
	if !holding.IsCalendar() {
		return true, 0
	}
	last, scheduled := holdings[rule.Rule.ID].Scheduled[holding.Days[0]]
	if !first && (!scheduled || prior.Decided >= last) {
		return false, prior.Decided
	}
	if scheduled {
		return true, last
	}
	return true, barIndex
}

func (c *denseEvalCtx) denseHoldWeightValues(rp *ruleDensePlan, held []string, view *DenseMarketView, frozenBits []uint64, priorValues map[string]float64) (known map[string]float64, ratOverrides map[string]*big.Rat, notes []string) {
	col := rp.rule.Rule.Weight.Column
	wCol := rp.weightCol
	syms := c.syms
	known = make(map[string]float64, len(held))
	var missingFrozen []string
	for _, id := range held {
		sym, hasSym := syms.Lookup(id)
		if hasSym && wCol >= 0 && hasBit(view.RowPresent, sym) && hasBit(view.ColPresent[wCol], sym) {
			val := view.ColValues[wCol][sym]
			if !math.IsNaN(val) && !math.IsInf(val, 0) {
				known[id] = val
				continue
			}
		}
		if hasSym && hasBit(frozenBits, sym) {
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
		if sym, ok := syms.Lookup(id); ok && hasBit(frozenBits, sym) {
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
		notes = append(notes, fmt.Sprintf("规则 %s 的冻结标的 %s 缺少权重列 %s 且无历史值，按本期正值均值占位参与归一化", rp.rule.Rule.ID, strings.Join(missingFrozen, "、"), col))
	}
	return known, ratOverrides, notes
}

func (c *denseEvalCtx) denseHoldCalendarWeights(rule *dsl.CompiledRule, held []string, rankOf []int32, decide bool, prior *HoldState, knownValues map[string]float64, ratOverrides map[string]*big.Rat, target int, capShortEmitted bool) (map[string]quant.Decimal, map[string]quant.Decimal, map[string]bool, []string, error) {
	weight := rule.Rule.Weight
	base := make(map[string]quant.Decimal, len(held))
	var truncatedZero map[string]bool
	var notes []string
	if decide || prior.Weights == nil {
		order := denseRankedFirstIDs(held, rankOf, c.syms)
		if weight.Method == dsl.WeightMethodColumn {
			var capRat *big.Rat
			if weight.HasCap {
				capRat = new(big.Rat).Quo(weight.Cap.Rat(), weight.Total.Rat())
			}
			shares, nonPositive, posCount := allocateColumnRat(order, big.NewRat(1, 1), capRat, knownValues, ratOverrides)
			if len(order) > 0 && posCount == 0 {
				notes = append(notes, fmt.Sprintf("规则 %s 的权重列 %s 对全部 %d 个持有标的不大于 0，本规则预算留作现金", rule.Rule.ID, weight.Column, len(order)))
			} else if posCount > 0 && (!capShortEmitted || posCount < target) {
				if note := columnCapShortNote(rule, posCount); note != "" {
					notes = append(notes, note)
				}
			}
			nonPosSet := make(map[string]struct{}, len(nonPositive))
			for _, id := range nonPositive {
				nonPosSet[id] = struct{}{}
			}
			truncatedZero = make(map[string]bool)
			for _, id := range order {
				if share, ok := shares[id]; ok && !share.IsZero() {
					base[id] = share
				} else {
					base[id] = quant.Zero()
					if _, isNonPos := nonPosSet[id]; !isNonPos {
						truncatedZero[id] = true
					}
				}
			}
		} else if len(order) > 0 {
			shares := c.session.weights.sharesFor(len(order), weight, true)
			for i, id := range order {
				base[id] = shares[i]
			}
		}
	} else {
		for _, id := range held {
			if share, ok := prior.Weights[id]; ok {
				base[id] = share
				if prior.TruncatedZero[id] {
					if truncatedZero == nil {
						truncatedZero = make(map[string]bool)
					}
					truncatedZero[id] = true
				}
			}
		}
	}
	weights := make(map[string]quant.Decimal, len(base))
	for id, share := range base {
		prod := share.Mul(weight.Total)
		if !share.IsZero() && prod.IsZero() {
			if truncatedZero == nil {
				truncatedZero = make(map[string]bool)
			}
			truncatedZero[id] = true
		}
		weights[id] = prod
	}
	if len(base) == 0 {
		base = nil
	}
	return weights, base, truncatedZero, notes, nil
}

func denseHoldCanEnter(rp *ruleDensePlan, view *DenseMarketView, entryBind, exitBind *dsl.DenseBindings, sym uint32, id string, allowReentry bool) (bool, error) {
	if rp.holdEntry != nil {
		if !denseRowHas(view, rp.holdEntry, sym) {
			return false, nil
		}
		ok, err := denseRunBool(rp.holdEntry, entryBind, sym, id, 0)
		if err != nil {
			return false, fmt.Errorf("hold.entry 在 %s 上执行失败：%w", id, err)
		}
		if !ok {
			return false, nil
		}
	}
	if rp.holdExit != nil && !allowReentry {
		out, err := denseRunBool(rp.holdExit, exitBind, sym, id, 0)
		if err != nil {
			return false, fmt.Errorf("hold.exit 在 %s 上执行失败：%w", id, err)
		}
		return !out, nil
	}
	return true, nil
}

// ---------- 高速选币、then、配权辅助 ----------

func denseWithoutFrozenBatches(rebuild []int, previous RuleState, frozenBits []uint64, syms *SymbolIndex) []int {
	if len(frozenBits) == 0 || len(rebuild) == 0 {
		return rebuild
	}
	delayed := make(map[int]bool, len(previous.Batches))
	for bi := range previous.Batches {
		batch := &previous.Batches[bi]
		if batchHasDense(batch, syms) {
			for k := range batch.dense {
				if hasBit(frozenBits, batch.dense[k].sym) {
					delayed[batch.Offset] = true
					break
				}
			}
			continue
		}
		for id := range batch.BaseWeights {
			if sym, ok := syms.Lookup(id); ok && hasBit(frozenBits, sym) {
				delayed[batch.Offset] = true
				break
			}
		}
	}
	if len(delayed) == 0 {
		return rebuild
	}
	kept := make([]int, 0, len(rebuild))
	for _, offset := range rebuild {
		if !delayed[offset] {
			kept = append(kept, offset)
		}
	}
	return kept
}

func denseWithoutExcluded(ids []uint32, stops *denseStopTracker, syms *SymbolIndex) []uint32 {
	kept := make([]uint32, 0, len(ids))
	for _, sym := range ids {
		if !stops.excluded(syms.ID(sym)) {
			kept = append(kept, sym)
		}
	}
	return kept
}

func denseWithoutExcludedIDs(ids []string, stops *denseStopTracker) []string {
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if !stops.excluded(id) {
			kept = append(kept, id)
		}
	}
	return kept
}

func denseInRange(sel dsl.Select, ordered []uint32, rankOf []int32) []uint32 {
	if !sel.HasRange() {
		return ordered
	}
	kept := make([]uint32, 0, len(ordered))
	for _, sym := range ordered {
		if rk := int(rankOf[sym]); rk >= sel.Range[0] && rk <= sel.Range[1] {
			kept = append(kept, sym)
		}
	}
	return kept
}

func denseSelectWithBuffer(session *EvalSession, ordered []uint32, rankOf []int32, count, buffer int, previouslyHeld []string, syms *SymbolIndex, quota *denseGroupQuota, needSkipped bool) (chosen []uint32, skipped map[uint32]string) {
	if count <= 0 || len(ordered) == 0 {
		return nil, nil
	}
	numSyms := syms.Len()
	candBits := ensureBits(session.tmpBits1, numSyms)
	session.tmpBits1 = candBits
	for _, sym := range ordered {
		setBit(candBits, sym)
	}
	kept := session.selectKeptBuf[:0]
	for _, id := range previouslyHeld {
		sym, ok := syms.Lookup(id)
		if !ok || !hasBit(candBits, sym) {
			continue
		}
		if rk := int(rankOf[sym]); rk > 0 && rk <= count+buffer {
			kept = append(kept, sym)
		}
	}
	if len(kept) > 1 {
		slices.SortFunc(kept, func(a, b uint32) int { return cmp.Compare(rankOf[a], rankOf[b]) })
	}
	session.selectKeptBuf = kept
	selBits := ensureBits(session.tmpBits2, numSyms)
	session.tmpBits2 = selBits
	skipBits := ensureBits(session.tmpBits3, numSyms)
	session.tmpBits3 = skipBits
	selCount := 0
	admit := func(sym uint32) {
		if reason := quota.admit(sym); reason != "" {
			setBit(skipBits, sym)
			if needSkipped {
				if skipped == nil {
					skipped = make(map[uint32]string)
				}
				skipped[sym] = reason
			}
			return
		}
		if !hasBit(selBits, sym) {
			setBit(selBits, sym)
			selCount++
		}
	}
	for _, sym := range kept {
		if selCount >= count {
			break
		}
		admit(sym)
	}
	for _, sym := range ordered {
		if selCount >= count {
			break
		}
		if hasBit(selBits, sym) || hasBit(skipBits, sym) {
			continue
		}
		admit(sym)
	}
	result := session.selectOutBuf[:0]
	if cap(result) < selCount {
		result = make([]uint32, 0, selCount)
	}
	for _, sym := range ordered {
		if hasBit(selBits, sym) {
			result = append(result, sym)
		}
	}
	session.selectOutBuf = result
	return result, skipped
}

func (c *denseEvalCtx) denseApplyThen(rp *ruleDensePlan, viewID int, view *DenseMarketView, chosen []uint32, needRejected bool) (final []uint32, rejected map[uint32]string) {
	then := rp.rule.Rule.Select.Then
	if then == nil || len(chosen) == 0 {
		return chosen, nil
	}
	// chosen 严格保持第一段的名次顺序，保证 select.then 的 zscore 累加顺序不变。
	scored := denseEvaluateNumeric(viewID, view, rp.thenScore, chosen, c.syms, c.session, needRejected)
	live := make([]uint32, 0, len(chosen))
	for _, sym := range chosen {
		if hasBit(scored.failBit, sym) {
			if needRejected {
				if rejected == nil {
					rejected = make(map[uint32]string, len(chosen))
				}
				rejected[sym] = reasonThen + ":" + scored.failed[sym]
			}
			continue
		}
		live = append(live, sym)
	}
	// live 按第一段名次排列（不一定按 ID 升序），inputAlphaSorted=false 确保同分按标的 ID 升序；写入独立缓冲 thenBuf。
	ordered := denseOrderByRank(live, scored.values, then.Bottom > 0, c.syms, c.session, false, c.session.thenBuf)
	c.session.thenBuf = ordered
	count := then.Count(len(ordered))
	if count < len(ordered) {
		if needRejected {
			if rejected == nil {
				rejected = make(map[uint32]string, len(ordered)-count)
			}
			for _, sym := range ordered[count:] {
				rejected[sym] = reasonThen
			}
		}
		ordered = ordered[:count]
	}
	return ordered, rejected
}

func (c *denseEvalCtx) denseAllocateColumn(chosen []uint32, weight dsl.Weight, weightCol int32, view *DenseMarketView, ratOverrides map[string]*big.Rat) (map[string]quant.Decimal, []uint32, int) {
	if len(ratOverrides) == 0 {
		if !weight.HasCap {
			if w, nonPos, posCount, ok := c.denseAllocateColumnFast(chosen, weight.Total, weightCol, view); ok {
				return w, nonPos, posCount
			}
		} else if w, nonPos, posCount, ok := c.denseAllocateColumnCappedFast(chosen, weight.Total, weight.Cap, weightCol, view); ok {
			return w, nonPos, posCount
		}
	}
	var capRat *big.Rat
	if weight.HasCap {
		capRat = weight.Cap.Rat()
	}
	return c.denseAllocateColumnRat(chosen, weight.Total.Rat(), capRat, weightCol, view, ratOverrides)
}

func (c *denseEvalCtx) collectPositiveColumnVals(chosen []uint32, weightCol int32, view *DenseMarketView) (posSyms []uint32, posVals []float64, nonPos []uint32) {
	s := c.session
	posSyms = s.colPosSyms[:0]
	posVals = s.colPosVals[:0]
	for _, sym := range chosen {
		if weightCol < 0 || !hasBit(view.RowPresent, sym) || !hasBit(view.ColPresent[weightCol], sym) {
			nonPos = append(nonPos, sym)
			continue
		}
		v := view.ColValues[weightCol][sym]
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			nonPos = append(nonPos, sym)
			continue
		}
		posSyms = append(posSyms, sym)
		posVals = append(posVals, v)
	}
	s.colPosSyms = posSyms
	s.colPosVals = posVals
	return posSyms, posVals, nonPos
}

func (c *denseEvalCtx) denseAllocateColumnFast(chosen []uint32, total quant.Decimal, weightCol int32, view *DenseMarketView) (map[string]quant.Decimal, []uint32, int, bool) {
	if len(chosen) == 0 {
		return map[string]quant.Decimal{}, nil, 0, true
	}
	posSyms, posVals, nonPos := c.collectPositiveColumnVals(chosen, weightCol, view)
	if len(posSyms) == 0 {
		return map[string]quant.Decimal{}, nonPos, 0, true
	}
	shares, ok := quant.DistributeFloat64Weights(total, posVals, c.session.colShares)
	if !ok {
		return nil, nil, 0, false
	}
	c.session.colShares = shares
	weights := make(map[string]quant.Decimal, len(posSyms))
	for i, sym := range posSyms {
		weights[c.syms.ID(sym)] = shares[i]
	}
	return weights, nonPos, len(posSyms), true
}

func (c *denseEvalCtx) denseAllocateColumnCappedFast(chosen []uint32, total, capVal quant.Decimal, weightCol int32, view *DenseMarketView) (map[string]quant.Decimal, []uint32, int, bool) {
	if len(chosen) == 0 {
		return map[string]quant.Decimal{}, nil, 0, true
	}
	posSyms, posVals, nonPos := c.collectPositiveColumnVals(chosen, weightCol, view)
	if len(posSyms) == 0 {
		return map[string]quant.Decimal{}, nonPos, 0, true
	}
	shares, ok := quant.DistributeFloat64WeightsCapped(total, capVal, posVals, c.session.colShares)
	if !ok {
		return nil, nil, 0, false
	}
	c.session.colShares = shares
	weights := make(map[string]quant.Decimal, len(posSyms))
	for i, sym := range posSyms {
		weights[c.syms.ID(sym)] = shares[i]
	}
	return weights, nonPos, len(posSyms), true
}

func (c *denseEvalCtx) denseAllocateColumnRatioCappedFast(chosen []uint32, capNum, capDen quant.Decimal, weightCol int32, view *DenseMarketView) (map[string]quant.Decimal, []uint32, int, bool) {
	if len(chosen) == 0 {
		return map[string]quant.Decimal{}, nil, 0, true
	}
	posSyms, posVals, nonPos := c.collectPositiveColumnVals(chosen, weightCol, view)
	if len(posSyms) == 0 {
		return map[string]quant.Decimal{}, nonPos, 0, true
	}
	shares, ok := quant.DistributeFloat64WeightsRatioCapped(capNum, capDen, posVals, c.session.colShares)
	if !ok {
		return nil, nil, 0, false
	}
	c.session.colShares = shares
	weights := make(map[string]quant.Decimal, len(posSyms))
	for i, sym := range posSyms {
		weights[c.syms.ID(sym)] = shares[i]
	}
	return weights, nonPos, len(posSyms), true
}

func (c *denseEvalCtx) denseAllocateColumnRat(chosen []uint32, totalRat, capRat *big.Rat, weightCol int32, view *DenseMarketView, ratOverrides map[string]*big.Rat) (map[string]quant.Decimal, []uint32, int) {
	if capRat == nil && len(ratOverrides) == 0 && totalRat != nil && totalRat.Sign() > 0 && totalRat.Cmp(big.NewRat(1, 1)) == 0 {
		if w, nonPos, posCount, ok := c.denseAllocateColumnFast(chosen, quant.One(), weightCol, view); ok {
			return w, nonPos, posCount
		}
	}
	orderedIDs := make([]string, len(chosen))
	vals := make(map[string]float64, len(chosen))
	for i, sym := range chosen {
		id := c.syms.ID(sym)
		orderedIDs[i] = id
		if weightCol >= 0 && hasBit(view.RowPresent, sym) && hasBit(view.ColPresent[weightCol], sym) {
			v := view.ColValues[weightCol][sym]
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				vals[id] = v
			}
		}
	}
	weights, nonPosIDs, posCount := allocateColumnRat(orderedIDs, totalRat, capRat, vals, ratOverrides)
	var nonPos []uint32
	if len(nonPosIDs) > 0 {
		nonPos = make([]uint32, 0, len(nonPosIDs))
		for _, id := range nonPosIDs {
			if sym, ok := c.syms.Lookup(id); ok {
				nonPos = append(nonPos, sym)
			}
		}
	}
	return weights, nonPos, posCount
}

func (c *denseEvalCtx) denseAllocateSignal(chosen []uint32, weight dsl.Weight, scores []float64, side string) (map[string]quant.Decimal, []uint32, int) {
	var capRat *big.Rat
	if weight.HasCap {
		capRat = weight.Cap.Rat()
	}
	return c.denseAllocateSignalRat(chosen, weight.Total.Rat(), capRat, scores, side)
}

func (c *denseEvalCtx) denseAllocateSignalRat(chosen []uint32, totalRat, capRat *big.Rat, scores []float64, side string) (map[string]quant.Decimal, []uint32, int) {
	orderedIDs := make([]string, len(chosen))
	scoreMap := make(map[string]float64, len(chosen))
	for i, sym := range chosen {
		id := c.syms.ID(sym)
		orderedIDs[i] = id
		scoreMap[id] = scores[sym]
	}
	weights, nonPosIDs, posCount := allocateSignalRat(orderedIDs, totalRat, capRat, scoreMap, side)
	var nonPos []uint32
	if len(nonPosIDs) > 0 {
		nonPos = make([]uint32, 0, len(nonPosIDs))
		for _, id := range nonPosIDs {
			if sym, ok := c.syms.Lookup(id); ok {
				nonPos = append(nonPos, sym)
			}
		}
	}
	return weights, nonPos, posCount
}

func denseRankedFirstIDs(ids []string, rankOf []int32, syms *SymbolIndex) []string {
	out := append([]string(nil), ids...)
	sort.SliceStable(out, func(i, j int) bool {
		symA, okSymA := syms.Lookup(out[i])
		symB, okSymB := syms.Lookup(out[j])
		var rkA, rkB int32
		if okSymA {
			rkA = rankOf[symA]
		}
		if okSymB {
			rkB = rankOf[symB]
		}
		okA, okB := rkA > 0, rkB > 0
		switch {
		case okA && okB:
			return rkA < rkB
		case okA != okB:
			return okA
		}
		return out[i] < out[j]
	})
	return out
}

func denseRankedFirstSyms(ids []string, rankOf []int32, syms *SymbolIndex) []uint32 {
	ordered := denseRankedFirstIDs(ids, rankOf, syms)
	out := make([]uint32, 0, len(ordered))
	for _, id := range ordered {
		if sym, ok := syms.Lookup(id); ok {
			out = append(out, sym)
		}
	}
	return out
}

func denseSortedMissingFromRank(ids []string, rankOf []int32, syms *SymbolIndex) []uint32 {
	var out []uint32
	for _, id := range ids {
		if sym, ok := syms.Lookup(id); ok && rankOf[sym] == 0 {
			out = append(out, sym)
		}
	}
	syms.sortByID(out)
	return out
}
