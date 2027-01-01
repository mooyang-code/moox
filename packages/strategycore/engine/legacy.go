package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// 本文件保留 M3a-1 临时对拍用旧引擎（基于 map 帧、expr-lang/expr 运行时解释器与逐轮 *big.Rat 封顶），
// 用于对照样例、10,000 组随机 DSL 逐位对拍以及 M3a-2 堆分配基线对比；M3a-2 验证完成后整文件删除。

// EvaluateLegacy 执行 M3a-1 改造前的原版 map + expr-lang/expr 求值引擎。
func EvaluateLegacy(program *dsl.Program, frame Frame, previous State) (Decision, error) {
	if program == nil {
		return Decision{}, errors.New("策略程序为空")
	}
	mode := program.Strategy.Market
	if mode.IsZero() {
		return Decision{}, errors.New("策略程序没有确定市场模式")
	}
	if program.Strategy.HasPairs() {
		return legacyEvaluatePairs(program, frame, previous), nil
	}
	held := indexHeld(previous)
	poolHeld := unmarkedHeld(program, mode, previous, held)
	columns := append(append([]string(nil), program.Columns...), program.PreviousColumns...)
	views := ruleMarketViews(program, mode, frame, previous)
	frame = restrictShortCandidates(program, mode, selectPool(mode, frame, poolHeld, columns), previous, poolHeld)
	decision := legacyEvaluateFrame(program, mode, frame, views, previous, held, poolHeld)
	labelItems(program, mode, frame, poolHeld, decision.Items)
	sortItems(program, decision.Items)
	return decision, nil
}

func legacyEvaluateFrame(program *dsl.Program, mode dsl.Market, frame Frame, views map[string]Frame, previous State, held, poolHeld heldIndex) Decision {
	decision := Decision{
		Status:  StatusOK,
		State:   State{Rules: make(map[string]RuleState, len(program.Rules)), Targets: map[string]quant.Decimal{}},
		Summary: Summary{Universe: len(frame.Universe), Rules: make(map[string]RuleSummary, len(program.Rules))},
	}
	frozen, holdReasons, streaks := legacyFrozenSet(program, frame, previous, poolHeld.subjects(), "")
	marketFrozen, marketReasons := map[string]map[string]struct{}{}, map[string]map[string]string{}
	frozenKeys := map[string]struct{}{}
	for market, view := range views {
		keyed, reasons, keyedStreaks := legacyFrozenSet(program, view, previous, held.subjectsIn(market), market)
		merged, mergedReasons := make(map[string]struct{}, len(frozen)+len(keyed)), make(map[string]string, len(holdReasons)+len(reasons))
		for id := range keyed {
			merged[id], mergedReasons[id] = struct{}{}, reasons[id]
			frozenKeys[TargetKey(id, market)] = struct{}{}
		}
		for id := range frozen {
			merged[id], mergedReasons[id] = struct{}{}, holdReasons[id]
		}
		marketFrozen[market], marketReasons[market] = merged, mergedReasons
		for ruleID, streak := range keyedStreaks {
			if streaks == nil {
				streaks = make(map[string]map[string]int)
			}
			streaks[ruleID] = streak
		}
	}
	partitions := make([]ruleSets, len(program.Rules))
	skipReason, skipNote := "", ""
	if len(frame.Universe) == 0 {
		skipReason, skipNote = SkipNoData, "本期基础集合为空：没有任何标的的数据"
	}
	for i := range program.Rules {
		rule := &program.Rules[i]
		ruleMarket := dsl.RuleMarket(mode, rule.Rule)
		ruleFrame := frameFor(mode, rule.Rule, frame, views)
		var sets ruleSets
		if ruleMarket != "" {
			sets = legacyPartitionRule(rule, ruleFrame, previous.Rules[rule.Rule.ID].Held, marketFrozen[ruleMarket], marketReasons[ruleMarket])
		} else {
			sets = legacyPartitionRule(rule, ruleFrame, previous.Rules[rule.Rule.ID].Held, frozen, holdReasons)
		}
		if ruleMarket != "" {
			sets.waived = marketUnavailable(frame, ruleMarket)
		} else {
			sets.waived = waivesShortGuard(mode, rule.Rule, frame, sets)
		}
		partitions[i] = sets
		decision.Summary.Rules[rule.Rule.ID] = RuleSummary{
			Expected:  len(sets.expected),
			AgedOut:   len(sets.agedOut),
			Available: len(sets.available),
			Missing:   len(sets.missing),
			Held:      len(sets.frozen),
			Budget:    rule.Rule.Weight.Total.String(),
		}
		decision.Items = append(decision.Items, sets.items(rule.Rule.ID)...)
		if skipReason != "" {
			continue
		}
		if sets.waived && ruleMarket != "" {
			decision.Summary.Notes = append(decision.Summary.Notes, fmt.Sprintf("%s市场本期整体不可用，规则 %s（market: %s）不守门：冻结的持仓保持不动，不新开仓", ruleMarket, rule.Rule.ID, ruleMarket))
			continue
		}
		if sets.waived {
			decision.Summary.Notes = append(decision.Summary.Notes, fmt.Sprintf("永续本期整体不可用，空头规则 %s 不守门：冻结的空头保持不动，不新开空头", rule.Rule.ID))
			continue
		}
		if rule.Rule.AllowEmpty {
			continue
		}
		if reason := guard(program.Strategy.Portfolio, sets, guardedFrozen(mode, sets, previous.Rules[rule.Rule.ID].Held)); reason != "" {
			skipReason = reason
			skipNote = fmt.Sprintf("规则 %s：预期 %d、年龄剔除 %d、可用 %d、缺数 %d", rule.Rule.ID, len(sets.expected), len(sets.agedOut), len(sets.available), len(sets.missing))
		}
	}
	if skipReason != "" {
		for i := range program.Rules {
			decision.Items = append(decision.Items, partitions[i].unevaluated(program.Rules[i].Rule.ID)...)
		}
		return skipped(decision, previous, skipReason, skipNote)
	}
	tolerance := quantizationTolerance(program)
	contributions := make(map[string]quant.Decimal)
	var groups map[string]map[string]quant.Decimal
	if program.Strategy.Portfolio.Limits != nil {
		groups = make(map[string]map[string]quant.Decimal, len(program.Rules))
	}
	for i := range program.Rules {
		rule := &program.Rules[i]
		ruleMarket := dsl.RuleMarket(mode, rule.Rule)
		ruleFrame := frameFor(mode, rule.Rule, frame, views)
		result, err := legacyEvaluateRank(rule, ruleFrame, partitions[i], previous.Rules[rule.Rule.ID], tolerance)
		if err != nil {
			for j := i; j < len(program.Rules); j++ {
				decision.Items = append(decision.Items, partitions[j].unevaluated(program.Rules[j].Rule.ID)...)
			}
			return skipped(decision, previous, SkipConfigError, fmt.Sprintf("规则 %s：%v", rule.Rule.ID, err))
		}
		legacyApplyScale(rule, ruleFrame, &result, tolerance)
		if streak := streaks[rule.Rule.ID]; len(streak) > 0 {
			result.state.MissingStreak = streak
		}
		allocated := quant.Zero()
		var group map[string]quant.Decimal
		if groups != nil {
			group = make(map[string]quant.Decimal, len(result.weights))
			groups[rule.Rule.ID] = group
		}
		weightedCount := 0
		for id, weight := range result.weights {
			market := ruleMarket
			if market == "" {
				market = contributionMarket(mode, frame, poolHeld, id, weight.IsNegative())
			}
			key := TargetKey(id, market)
			contributions[key] = contributions[key].Add(weight)
			if group != nil {
				group[key] = group[key].Add(weight)
			}
			display := abs(truncateWeightWith(weight, tolerance))
			if !display.IsZero() {
				weightedCount++
			}
			allocated = allocated.Add(display)
		}
		summary := decision.Summary.Rules[rule.Rule.ID]
		summary.Filtered, summary.Scored, summary.Selected, summary.Weighted = result.filtered, result.scored, result.selected, weightedCount
		summary.Allocated = allocated.String()
		summary.StopLoss, summary.TrailingStop, summary.TakeProfit = result.stops[reasonStopLoss], result.stops[reasonTrailingStop], result.stops[reasonTakeProfit]
		decision.Summary.Rules[rule.Rule.ID] = summary
		decision.State.Rules[rule.Rule.ID] = result.state
		decision.Summary.Notes = append(decision.Summary.Notes, result.notes...)
		decision.Items = append(decision.Items, partitions[i].notExpected(rule.Rule.ID, previous.Rules[rule.Rule.ID].Held)...)
		decision.Items = mergeStopItems(decision.Items, result.items)
	}
	if err := applyPortfolio(&decision, program.Strategy.Portfolio, mode, contributions, groups, frozen, frozenKeys, previous, held, tolerance); err != nil {
		return skipped(decision, previous, SkipConfigError, err.Error())
	}
	return decision
}

func legacyRunBool(expression *dsl.Expression, id string, row Row, score float64) (bool, error) {
	value, err := expression.RunLegacy(rowEnv(expression, id, row, score, nil))
	if err != nil {
		return false, errExprRuntime
	}
	result, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("表达式返回 %T，需要布尔值", value)
	}
	return result, nil
}

func legacyEvaluateNumeric(expression *dsl.Expression, ids []string, rows map[string]Row) numericResult {
	result := numericResult{values: make(map[string]float64, len(ids)), failed: make(map[string]string)}
	inners := make([]numericResult, len(expression.Normalizers))
	for i, normalizer := range expression.Normalizers {
		inners[i] = legacyEvaluateNumeric(normalizer.Inner, ids, rows)
		for _, id := range ids {
			if reason, failed := inners[i].failed[id]; failed {
				if _, seen := result.failed[id]; !seen {
					result.failed[id] = reason
				}
			}
		}
	}
	sample := without(ids, result.failed)
	vars := make(map[string]map[string]float64, len(sample))
	for _, id := range sample {
		vars[id] = make(map[string]float64, len(expression.Normalizers))
	}
	for i, normalizer := range expression.Normalizers {
		var normalized map[string]float64
		switch normalizer.Kind {
		case "rank":
			normalized = percentileRank(sample, inners[i].values)
		default:
			normalized = zScore(sample, inners[i].values)
		}
		for id, value := range normalized {
			vars[id][normalizer.Variable] = value
		}
	}
	for _, id := range sample {
		if !rowHas(expression, rows[id]) {
			result.failed[id] = scoreRuntimeReason
			continue
		}
		value, err := expression.RunLegacy(rowEnv(expression, id, rows[id], 0, vars[id]))
		if err != nil {
			result.failed[id] = scoreRuntimeReason
			continue
		}
		number, ok := toFloat(value)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
			result.failed[id] = "score_invalid"
			continue
		}
		result.values[id] = number
	}
	return result
}

func legacyScaleOf(rule *dsl.CompiledRule, id string, row Row) (float64, bool) {
	if rule.Scale == nil {
		return 1, true
	}
	value, err := rule.Scale.RunLegacy(rowEnv(rule.Scale, id, row, 0, nil))
	if err != nil {
		return 0, false
	}
	number, ok := toFloat(value)
	if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, false
	}
	return math.Min(math.Max(number, 0), rule.Rule.Scale.Max), true
}

func legacyApplyScale(rule *dsl.CompiledRule, frame Frame, result *ruleResult, tolerance quant.Decimal) {
	if rule.Scale == nil {
		return
	}
	at := make(map[string]int, len(result.items))
	for i, item := range result.items {
		_, wasTruncated := result.truncatedReasons[item.InstrumentID]
		if item.Stage == StageWeighted || (item.Stage == StageDropped && wasTruncated) {
			at[item.InstrumentID] = i
		}
	}
	for _, id := range sortedIDs(result.weights) {
		scale, _ := legacyScaleOf(rule, id, frame.Rows[id])
		factor, err := quant.ParseLiteral(strconv.FormatFloat(scale, 'f', scaleDigits, 64))
		if err != nil {
			factor = quant.Zero()
		}
		weight := result.weights[id].Mul(factor)
		if weight.IsZero() {
			delete(result.weights, id)
		} else {
			result.weights[id] = weight
		}
		if i, ok := at[id]; ok {
			display := truncateWeightWith(weight, tolerance)
			if result.items[i].Stage == StageDropped && !display.IsZero() {
				restored := result.truncatedReasons[id]
				if suffix, ok := strings.CutPrefix(result.items[i].Reason, reasonWeightTruncatedZero+";"); ok && suffix != "" {
					if restored == "" {
						restored = suffix
					} else {
						restored = restored + ";" + suffix
					}
				}
				result.items[i].Stage = StageWeighted
				result.items[i].Reason = restored
			}
			if result.items[i].Stage == StageWeighted {
				result.items[i].Weight = display.String()
				result.items[i].Scale = formatScore(scale)
			}
		}
	}
}

func legacyRuleCauses(rule *dsl.CompiledRule, frame Frame, id string, ruleHeld bool) []cause {
	columns, previousColumns := rule.Columns(), rule.PreviousColumns()
	if ruleHeld {
		columns, previousColumns = heldColumns(rule)
	}
	row, hasRow := frame.Rows[id]
	causes := missingCauses(id, row, hasRow, columns, previousColumns, frame.FailedColumns)
	if len(causes) == 0 && !hasRow && rule.Rule.Hold != nil {
		causes = missingCauses(id, row, hasRow, rule.Columns(), rule.PreviousColumns(), frame.FailedColumns)
		if len(causes) == 0 {
			causes = append(causes, cause{kind: causeOther, text: "no_row"})
		}
	}
	if len(causes) == 0 && hasRow {
		if _, valid := legacyScaleOf(rule, id, row); !valid {
			causes = append(causes, cause{kind: causeOther, text: reasonScaleInvalid})
		}
	}
	return causes
}

func legacyFrozenSet(program *dsl.Program, frame Frame, previous State, candidates []string, scope string) (map[string]struct{}, map[string]string, map[string]map[string]int) {
	frozen, reasons := make(map[string]struct{}), make(map[string]string)
	if program.Strategy.HasOnMissing() {
		return legacyFrozenSetOnMissing(program, frame, previous, candidates, scope)
	}
	for _, id := range candidates {
		protectable, blocked, market, suspended := false, false, false, false
		for i := range program.Rules {
			rule := &program.Rules[i]
			ruleID := rule.Rule.ID
			if dsl.RuleMarket(program.Strategy.Market, rule.Rule) != scope || !contains(frame.Expected[ruleID], id) {
				continue
			}
			ruleHeld := contains(previous.Rules[ruleID].Held, id)
			if !ruleHeld && contains(frame.AgedOut[ruleID], id) {
				continue
			}
			if _, noRow := frame.shortNoRow[ruleID][id]; noRow {
				blocked = true
				continue
			}
			for _, c := range legacyRuleCauses(rule, frame, id, ruleHeld) {
				switch c.kind {
				case causeOther:
					blocked = true
				case causeMarket:
					protectable, market = true, true
				case causeSuspended:
					protectable, suspended = true, true
				default:
					protectable = true
				}
			}
		}
		if protectable && !blocked {
			frozen[id] = struct{}{}
			reasons[id] = holdReason(suspended, market, false)
		}
	}
	return frozen, reasons, nil
}

func legacyFrozenSetOnMissing(program *dsl.Program, frame Frame, previous State, candidates []string, scope string) (map[string]struct{}, map[string]string, map[string]map[string]int) {
	frozen, reasons := make(map[string]struct{}), make(map[string]string)
	streaks := make(map[string]map[string]int)
	for _, id := range candidates {
		protectable, blocked, market, suspended, kept := false, false, false, false, false
		next := make(map[string]int)
		for i := range program.Rules {
			rule := &program.Rules[i]
			ruleID := rule.Rule.ID
			if dsl.RuleMarket(program.Strategy.Market, rule.Rule) != scope || !contains(frame.Expected[ruleID], id) {
				continue
			}
			ruleHeld := contains(previous.Rules[ruleID].Held, id)
			if !ruleHeld && contains(frame.AgedOut[ruleID], id) {
				continue
			}
			if _, noRow := frame.shortNoRow[ruleID][id]; noRow {
				blocked = true
				continue
			}
			other := false
			for _, c := range legacyRuleCauses(rule, frame, id, ruleHeld) {
				switch c.kind {
				case causeOther:
					other = true
				case causeMarket:
					protectable, market = true, true
				case causeSuspended:
					protectable, suspended = true, true
				default:
					protectable = true
				}
			}
			if !other || !ruleHeld {
				continue
			}
			streak := previous.Rules[ruleID].MissingStreak[id] + 1
			if rule.Rule.OnMissing == nil || streak > rule.Rule.OnMissing.KeepBars {
				blocked = true
				continue
			}
			protectable, kept = true, true
			next[ruleID] = streak
		}
		if !protectable || blocked {
			continue
		}
		frozen[id] = struct{}{}
		reasons[id] = holdReason(suspended, market, kept)
		for ruleID, streak := range next {
			if streaks[ruleID] == nil {
				streaks[ruleID] = make(map[string]int)
			}
			streaks[ruleID][id] = streak
		}
	}
	return frozen, reasons, streaks
}

func legacyPartitionRule(rule *dsl.CompiledRule, frame Frame, held []string, frozen map[string]struct{}, holdReasons map[string]string) ruleSets {
	sets := ruleSets{agedOut: make(map[string]struct{}), retired: make(map[string]struct{}), missing: make(map[string]string), frozen: make(map[string]struct{}), holdReason: holdReasons}
	heldSet := make(map[string]struct{}, len(held))
	for _, id := range held {
		heldSet[id] = struct{}{}
	}
	sets.agedOutReason = frame.AgedOutReasons[rule.Rule.ID]
	for _, id := range frame.AgedOut[rule.Rule.ID] {
		if _, isHeld := heldSet[id]; isHeld {
			if sets.agedOutReason[id] != ReasonAgedOutMax {
				continue
			}
			sets.retired[id] = struct{}{}
		}
		sets.agedOut[id] = struct{}{}
	}
	expected := append([]string(nil), frame.Expected[rule.Rule.ID]...)
	sort.Strings(expected)
	sets.expected = expected
	columns := rule.Columns()
	previousColumns := rule.PreviousColumns()
	heldCurrent, heldPrevious := heldColumns(rule)
	for _, id := range expected {
		if _, aged := sets.agedOut[id]; aged {
			continue
		}
		if _, isFrozen := frozen[id]; isFrozen {
			sets.frozen[id] = struct{}{}
			continue
		}
		row, ok := frame.Rows[id]
		if _, noRow := frame.shortNoRow[rule.Rule.ID][id]; !ok || noRow {
			sets.missing[id] = "no_row"
			continue
		}
		current, previous := columns, previousColumns
		if _, isHeld := heldSet[id]; isHeld {
			current, previous = heldCurrent, heldPrevious
		}
		if reason := missingReason(id, row, current, previous, frame.FailedColumns); reason != "" {
			sets.missing[id] = reason
			continue
		}
		if _, valid := legacyScaleOf(rule, id, row); !valid {
			sets.missing[id] = reasonScaleInvalid
			continue
		}
		sets.available = append(sets.available, id)
	}
	return sets
}

func legacyApplyThen(rule *dsl.CompiledRule, chosen []string, rows map[string]Row) (final []string, rejected map[string]string) {
	then := rule.Rule.Select.Then
	if then == nil || len(chosen) == 0 {
		return chosen, nil
	}
	scored := legacyEvaluateNumeric(rule.ThenScore, chosen, rows)
	rejected = make(map[string]string, len(chosen))
	for id, reason := range scored.failed {
		rejected[id] = reasonThen + ":" + reason
	}
	ordered := orderByRank(without(chosen, scored.failed), scored.values, then.Bottom > 0)
	count := then.Count(len(ordered))
	if count < len(ordered) {
		for _, id := range ordered[count:] {
			rejected[id] = reasonThen
		}
		ordered = ordered[:count]
	}
	return ordered, rejected
}

func legacyApplyCapRat(ordered []string, weights map[string]quant.Decimal, cap *big.Rat) map[string]quant.Decimal {
	current := make(map[string]*big.Rat, len(ordered))
	for _, id := range ordered {
		current[id] = weights[id].Rat()
	}
	capped := make(map[string]struct{}, len(ordered))
	for iteration := 0; iteration < len(ordered)+1; iteration++ {
		excess := new(big.Rat)
		uncapped := make([]string, 0, len(ordered))
		for _, id := range ordered {
			if _, done := capped[id]; done {
				continue
			}
			if current[id].Cmp(cap) > 0 {
				excess.Add(excess, new(big.Rat).Sub(current[id], cap))
				current[id] = new(big.Rat).Set(cap)
				capped[id] = struct{}{}
				continue
			}
			uncapped = append(uncapped, id)
		}
		if excess.Sign() == 0 || len(uncapped) == 0 {
			break
		}
		sum := new(big.Rat)
		for _, id := range uncapped {
			sum.Add(sum, current[id])
		}
		if sum.Sign() == 0 {
			share := new(big.Rat).Quo(excess, new(big.Rat).SetInt64(int64(len(uncapped))))
			for _, id := range uncapped {
				current[id] = new(big.Rat).Add(current[id], share)
			}
			continue
		}
		for _, id := range uncapped {
			added := new(big.Rat).Mul(excess, current[id])
			added.Quo(added, sum)
			current[id] = new(big.Rat).Add(current[id], added)
		}
	}
	for _, id := range ordered {
		weights[id] = quant.FromRat(current[id])
	}
	return weights
}

func legacyAllocate(ordered []string, weight dsl.Weight) map[string]quant.Decimal {
	if len(ordered) == 0 {
		return map[string]quant.Decimal{}
	}
	base := baseShares(ordered, weight.Total, weight.Method)
	if !weight.HasCap {
		return base
	}
	return legacyApplyCapRat(ordered, base, weight.Cap.Rat())
}

func legacyEvaluateRank(rule *dsl.CompiledRule, frame Frame, sets ruleSets, previous RuleState, tolerance quant.Decimal) (ruleResult, error) {
	if rule.Rule.Hold != nil {
		return legacyEvaluateHold(rule, frame, sets, previous, tolerance)
	}
	result := ruleResult{weights: map[string]quant.Decimal{}}
	explain := newExplanation(rule.Rule.ID, tolerance)
	for _, id := range sortedSet(sets.retired) {
		explain.items[id] = sets.retiredItem(rule.Rule.ID, id)
	}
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
	passed := make([]string, 0, len(sets.available))
	for _, id := range sets.available {
		if rule.Filter != nil {
			ok, err := legacyRunBool(rule.Filter, id, frame.Rows[id], 0)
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
	scored := legacyEvaluateNumeric(rule.Score, passed, frame.Rows)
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
		rebuild = withoutFrozenBatches(rebuild, previous, sets.frozenExcept(reasonSuspendedHold))
		if sets.waived {
			rebuild = nil
		}
	}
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
	if rule.SelectWhere != nil {
		kept := make([]string, 0, len(ordered))
		for _, id := range ordered {
			ok, err := legacyRunBool(rule.SelectWhere, id, frame.Rows[id], scored.values[id])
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
	count := rule.Rule.Select.Count(len(live))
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
	skipReasons := map[string]string{}
	pick := func(eligible, bufferHeld []string) []string {
		sel := rule.Rule.Select
		eligible = inRange(sel, eligible, rankOf)
		chosen, skipped := selectWithBuffer(eligible, rankOf, count, sel.Buffer, bufferHeld, newGroupQuota(sel.Group, eligible, frame.Rows, nil))
		final, rejected := legacyApplyThen(rule, chosen, frame.Rows)
		for id, reason := range skipped {
			skipReasons[id] = reason
		}
		for id, reason := range rejected {
			skipReasons[id] = reason
		}
		return final
	}
	var chosen []string
	var weights map[string]quant.Decimal
	fresh := make(map[string]struct{})
	notChosenReason := reasonNotSelected
	if rule.Rule.Holding != nil {
		outcome, err := legacyEvaluateHolding(rule, frame, sets, previous, rebuild, ordered, scored.values, pick, explain, rankOf, stops, count, capShortEmitted, capShortText)
		if err != nil {
			return ruleResult{}, err
		}
		chosen, weights, result.state.Batches, fresh = outcome.chosen, outcome.weights, outcome.batches, outcome.fresh
		result.notes = append(result.notes, outcome.notes...)
		if !outcome.rebuilt {
			notChosenReason = reasonNotRebalanced
		}
	} else {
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
			weights = legacyAllocate(chosen, rule.Rule.Weight)
		}
		for _, id := range chosen {
			if _, skip := nonPosSet[id]; skip {
				continue
			}
			if rule.FilterAfter != nil {
				ok, err := legacyRunBool(rule.FilterAfter, id, frame.Rows[id], scored.values[id])
				if err != nil {
					return ruleResult{}, fmt.Errorf("filter_after 在 %s 上执行失败：%w", id, err)
				}
				if !ok {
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
				explain.reject(id, StageScored, "", scoreOf(id), rankOf[id])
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

func legacyEvaluateHolding(rule *dsl.CompiledRule, frame Frame, sets ruleSets, previous RuleState, rebuild []int, ordered []string, scores map[string]float64, pick func(eligible, bufferHeld []string) []string, explain *explanation, rankOf map[string]int, stops *stopTracker, count int, capShortEmitted bool, capShortText string) (holdingOutcome, error) {
	holding := rule.Rule.Holding
	stoppedIn := make(map[int]map[string]bool)
	updatedIn := make(map[int]map[string]StopEntry)
	if stops != nil {
		for _, batch := range previous.Batches {
			stoppedIn[batch.Offset], updatedIn[batch.Offset] = map[string]bool{}, map[string]StopEntry{}
			for _, id := range sortedDecimalKeys(batch.BaseWeights) {
				entry, has := batch.Entries[id]
				_, isFrozen := sets.frozen[id]
				switch {
				case !has:
					if opened, ok := stops.open(id); ok && !isFrozen {
						updatedIn[batch.Offset][id] = opened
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
		kept := make(map[string]quant.Decimal, len(batch.BaseWeights))
		var keptEntries map[string]StopEntry
		for id, raw := range batch.BaseWeights {
			if stoppedIn[batch.Offset][id] {
				continue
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
				base = legacyApplyCapRat(chosen, base, new(big.Rat).Quo(rule.Rule.Weight.Cap.Rat(), rule.Rule.Weight.Total.Rat()))
			}
		}
		raw := make(map[string]quant.Decimal, len(base))
		for _, id := range chosen {
			if _, skip := nonPosSet[id]; skip {
				continue
			}
			score := scores[id]
			if rule.FilterAfter != nil {
				ok, err := legacyRunBool(rule.FilterAfter, id, frame.Rows[id], score)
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
			raw[id] = base[id]
			outcome.fresh[id] = struct{}{}
		}
		for _, target := range rebuild {
			established := establishedBar(holding, frame.BarIndex, frame.Holdings[rule.Rule.ID], target)
			weights := make(map[string]quant.Decimal, len(raw))
			var opened map[string]StopEntry
			for id, value := range raw {
				weights[id] = value
				if stops == nil {
					continue
				}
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
		for id, base := range batch.BaseWeights {
			weights[id] = weights[id].Add(base.Mul(budget))
		}
	}
	if rule.Rule.Weight.HasCap {
		weights = legacyApplyCapRat(sortedIDs(weights), weights, rule.Rule.Weight.Cap.Rat())
	}
	outcome.weights = weights
	outcome.batches = batches
	return outcome, nil
}

func legacyEvaluateHold(rule *dsl.CompiledRule, frame Frame, sets ruleSets, previous RuleState, tolerance quant.Decimal) (ruleResult, error) {
	result := ruleResult{weights: map[string]quant.Decimal{}}
	explain := newExplanation(rule.Rule.ID, tolerance)
	hold := rule.Rule.Hold
	bar := frame.BarIndex
	first := previous.Hold == nil
	prior := previous.Hold
	if prior == nil {
		prior = &HoldState{}
	}
	decide, decided := holdDecision(rule, frame, sets, prior, first)
	stops := newStopTracker(rule, frame, previous)
	filterOK := make(map[string]bool, len(sets.available))
	passed := make([]string, 0, len(sets.available))
	for _, id := range sets.available {
		ok := true
		if rule.Filter != nil {
			var err error
			if ok, err = legacyRunBool(rule.Filter, id, frame.Rows[id], 0); err != nil {
				return ruleResult{}, fmt.Errorf("filter 在 %s 上执行失败：%w", id, err)
			}
		}
		filterOK[id] = ok
		if ok {
			passed = append(passed, id)
		} else {
			result.filtered++
		}
	}
	scored := legacyEvaluateNumeric(rule.Score, passed, frame.Rows)
	live := without(passed, scored.failed)
	result.scored = len(live)
	ordered := orderByRank(live, scored.values, rule.Rule.Select.UsesBottom())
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
	expected := make(map[string]struct{}, len(sets.expected))
	for _, id := range sets.expected {
		expected[id] = struct{}{}
	}
	cooldown := make(map[string]int64, len(prior.Cooldown))
	for id, until := range prior.Cooldown {
		if until >= bar {
			cooldown[id] = until
		}
	}
	entered := make(map[string]int64, len(previous.Held))
	entries := make(map[string]StopEntry)
	exited := make(map[string]struct{})
	exit := func(id string) {
		exited[id] = struct{}{}
		delete(entries, id)
		if !hold.AllowReentry {
			cooldown[id] = bar + int64(hold.CooldownBars)
		}
	}
	held := make([]string, 0, len(previous.Held))
	for _, id := range previous.Held {
		since, ok := prior.Entered[id]
		if !ok {
			since = bar
		}
		if _, isFrozen := sets.frozen[id]; isFrozen {
			held, entered[id] = append(held, id), since
			if entry, ok := previous.Entries[id]; ok {
				entries[id] = entry
			}
			continue
		}
		if _, ok := expected[id]; !ok {
			exit(id)
			continue
		}
		if _, gone := sets.retired[id]; gone {
			exit(id)
			explain.items[id] = sets.retiredItem(rule.Rule.ID, id)
			continue
		}
		if entry, ok := previous.Entries[id]; ok && stops != nil {
			updated, hit := stops.check(id, entry)
			if hit {
				exited[id] = struct{}{}
				explain.items[id] = Item{RuleID: rule.Rule.ID, InstrumentID: id, Stage: StageStopped, Reason: reasonExitStop + ":" + stops.stopped[id]}
				continue
			}
			entries[id] = updated
		}
		if _, missing := sets.missing[id]; missing {
			exit(id)
			explain.items[id] = Item{RuleID: rule.Rule.ID, InstrumentID: id, Stage: StageMissing, Reason: reasonExitMissing}
			continue
		}
		if decide {
			reason := ""
			switch {
			case !filterOK[id]:
				reason = reasonExitFilter
			case rule.HoldExit != nil:
				out, err := legacyRunBool(rule.HoldExit, id, frame.Rows[id], 0)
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
				exit(id)
				explain.reject(id, StageDropped, reason, scoreOf(id), rankOf[id])
				continue
			}
		}
		held, entered[id] = append(held, id), since
	}
	heldSet := make(map[string]struct{}, len(held))
	for _, id := range held {
		heldSet[id] = struct{}{}
	}
	if decide && !rule.Rule.AllowEmpty && rule.Rule.Select.Count(len(passed)) > len(held) {
		candidates, valid := 0, 0
		for _, id := range passed {
			if contains(previous.Held, id) {
				continue
			}
			candidates++
			if _, failed := scored.failed[id]; !failed {
				valid++
			}
		}
		if candidates > 0 && valid == 0 {
			return ruleResult{}, fmt.Errorf("score 对全部 %d 个通过 filter 的候选都无效", candidates)
		}
	}
	fresh := make(map[string]struct{})
	notChosen := reasonNotRebalanced
	target := 0
	capShortEmitted := false
	if decide {
		notChosen = reasonNotSelected
		target = rule.Rule.Select.Count(len(live))
		if note := capShortNote(rule, target); note != "" {
			result.notes = append(result.notes, note)
			capShortEmitted = true
		}
		quota := newGroupQuota(rule.Rule.Select.Group, append(append([]string(nil), ordered...), sortedMissingFromRank(held, rankOf)...), frame.Rows, frozenGroups(prior.Groups, sets.frozen))
		for _, id := range rankedFirst(held, rankOf) {
			quota.admit(id)
		}
		free := target - len(held)
		for _, id := range ordered {
			if _, ok := heldSet[id]; ok {
				continue
			}
			if _, ok := exited[id]; ok && !hold.AllowReentry {
				continue
			}
			reason, stage := "", StageScored
			switch {
			case stops.excluded(id):
				reason, stage = reasonCooldown, StageDropped
			case inCooldown(cooldown, id, bar):
				reason, stage = reasonHoldCooling, StageIdle
			case free <= 0:
				reason = reasonNotSelected
			}
			if reason == "" && rule.SelectWhere != nil {
				ok := false
				if rowHas(rule.SelectWhere, frame.Rows[id]) {
					var err error
					if ok, err = legacyRunBool(rule.SelectWhere, id, frame.Rows[id], scored.values[id]); err != nil {
						return ruleResult{}, fmt.Errorf("select.where 在 %s 上执行失败：%w", id, err)
					}
				}
				if !ok {
					reason = "select.where"
				}
			}
			if reason == "" {
				ok, err := legacyHoldCanEnter(rule, id, frame.Rows[id], hold.AllowReentry)
				if err != nil {
					return ruleResult{}, err
				}
				if !ok {
					reason, stage = reasonHoldNotEntered, StageIdle
				}
			}
			if reason == "" && rule.Rule.Weight.Method == dsl.WeightMethodColumn {
				if v, ok := frame.Rows[id].Values[rule.Rule.Weight.Column]; !ok || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
					reason, stage = reasonWeightNonPositive, StageDropped
				}
			}
			if reason == "" {
				reason = quota.admit(id)
			}
			if reason != "" {
				explain.reject(id, stage, reason, scoreOf(id), rankOf[id])
				continue
			}
			held, entered[id] = append(held, id), bar
			heldSet[id] = struct{}{}
			fresh[id] = struct{}{}
			free--
		}
	}
	for _, id := range sets.available {
		if _, ok := explain.items[id]; ok {
			continue
		}
		if _, ok := heldSet[id]; ok {
			continue
		}
		switch {
		case !filterOK[id]:
			explain.reject(id, StageFiltered, "filter", nil, 0)
		case scored.failed[id] != "":
			explain.reject(id, StageDropped, scored.failed[id], nil, 0)
		default:
			explain.reject(id, StageScored, notChosen, scoreOf(id), rankOf[id])
		}
	}
	result.selected = len(held)
	var weights map[string]quant.Decimal
	var base map[string]quant.Decimal
	var knownWeightValues map[string]float64
	var truncatedZero map[string]bool
	recomputing := false
	if rule.Rule.Weight.Method == dsl.WeightMethodColumn {
		var ratOverrides map[string]*big.Rat
		var frozenNotes []string
		knownWeightValues, ratOverrides, frozenNotes = holdWeightValues(rule, held, frame.Rows, sets.frozen, prior.WeightValues)
		recomputing = !rule.Rule.Holding.IsCalendar() || decide || prior.Weights == nil
		if recomputing {
			result.notes = append(result.notes, frozenNotes...)
		}
		if rule.Rule.Holding.IsCalendar() {
			var calNotes []string
			var err error
			weights, base, truncatedZero, calNotes, err = legacyHoldCalendarWeights(rule, held, rankOf, decide, prior, knownWeightValues, ratOverrides, target, capShortEmitted)
			if err != nil {
				return ruleResult{}, err
			}
			result.notes = append(result.notes, calNotes...)
		} else {
			order := rankedFirst(held, rankOf)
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
			for _, id := range nonPositive {
				if _, isFrozen := sets.frozen[id]; isFrozen {
					continue
				}
				explain.reject(id, StageDropped, reasonWeightNonPositive, scoreOf(id), rankOf[id])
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
		weights, base, _, _, err = legacyHoldCalendarWeights(rule, held, rankOf, decide, prior, nil, nil, target, capShortEmitted)
		if err != nil {
			return ruleResult{}, err
		}
	} else {
		weights = legacyAllocate(rankedFirst(held, rankOf), rule.Rule.Weight)
	}
	short := rule.Rule.Side == dsl.SideShort
	for _, id := range sortedIDs(weights) {
		if _, isFrozen := sets.frozen[id]; isFrozen {
			delete(weights, id)
			continue
		}
		weight := weights[id]
		if weight.IsZero() {
			delete(weights, id)
			if rule.Rule.Weight.Method == dsl.WeightMethodColumn {
				reason := reasonWeightNonPositive
				if truncatedZero[id] {
					reason = reasonWeightTruncatedZero
				}
				explain.reject(id, StageDropped, reason, scoreOf(id), rankOf[id])
			}
			continue
		}
		if short {
			weight = weight.Neg()
			weights[id] = weight
		}
		origReason := reasonHoldKept
		if _, ok := fresh[id]; ok {
			origReason = reasonHoldEntered
		}
		if truncateWeightWith(weight, tolerance).IsZero() {
			if result.truncatedReasons == nil {
				result.truncatedReasons = make(map[string]string)
			}
			result.truncatedReasons[id] = origReason
			explain.reject(id, StageDropped, reasonWeightTruncatedZero, scoreOf(id), rankOf[id])
			continue
		}
		explain.weight(id, weight, scoreOf(id), rankOf[id], true)
		item := explain.items[id]
		item.Reason = origReason
		explain.items[id] = item
	}
	result.weights = weights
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
			if value, ok := groupValue(group, id, frame.Rows, frozenGroups(prior.Groups, sets.frozen)); ok {
				if state.Groups == nil {
					state.Groups = make(map[string]float64, len(held))
				}
				state.Groups[id] = value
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
	result.items = explain.list()
	return result, nil
}

func legacyHoldCalendarWeights(rule *dsl.CompiledRule, held []string, rankOf map[string]int, decide bool, prior *HoldState, knownValues map[string]float64, ratOverrides map[string]*big.Rat, target int, capShortEmitted bool) (map[string]quant.Decimal, map[string]quant.Decimal, map[string]bool, []string, error) {
	weight := rule.Rule.Weight
	base := make(map[string]quant.Decimal, len(held))
	var truncatedZero map[string]bool
	var notes []string
	if decide || prior.Weights == nil {
		order := rankedFirst(held, rankOf)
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
		} else {
			shares := baseShares(order, quant.One(), weight.Method)
			if weight.HasCap {
				shares = legacyApplyCapRat(order, shares, new(big.Rat).Quo(weight.Cap.Rat(), weight.Total.Rat()))
			}
			for id, share := range shares {
				base[id] = share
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

func legacyHoldCanEnter(rule *dsl.CompiledRule, id string, row Row, allowReentry bool) (bool, error) {
	if rule.HoldEntry != nil {
		if !rowHas(rule.HoldEntry, row) {
			return false, nil
		}
		ok, err := legacyRunBool(rule.HoldEntry, id, row, 0)
		if err != nil {
			return false, fmt.Errorf("hold.entry 在 %s 上执行失败：%w", id, err)
		}
		if !ok {
			return false, nil
		}
	}
	if rule.HoldExit != nil && !allowReentry {
		out, err := legacyRunBool(rule.HoldExit, id, row, 0)
		if err != nil {
			return false, fmt.Errorf("hold.exit 在 %s 上执行失败：%w", id, err)
		}
		return !out, nil
	}
	return true, nil
}

func legacyEvaluatePairs(program *dsl.Program, frame Frame, previous State) Decision {
	mode := program.Strategy.Market
	pairs := make(map[string]pairOf)
	synthetic := Frame{BarEnd: frame.BarEnd, BarIndex: frame.BarIndex, Rows: map[string]Row{}, RowMarket: map[string]string{},
		Expected: map[string][]string{}, AgedOut: map[string][]string{}, FailedColumns: map[string]map[string]string{}}
	before := State{Rules: previous.Rules, Targets: map[string]quant.Decimal{}}
	for i := range program.Rules {
		rule := &program.Rules[i]
		for _, pair := range pairCandidates(rule.Rule, mode, frame) {
			pairs[pair.id] = pair
			synthetic.Expected[rule.Rule.ID] = append(synthetic.Expected[rule.Rule.ID], pair.id)
			synthetic.Universe = append(synthetic.Universe, pair.id)
			legacyAddPairRow(rule, frame, pair, &synthetic)
		}
		for _, id := range previous.Rules[rule.Rule.ID].Held {
			pair, ok := pairs[id]
			if !ok {
				if pair, ok = findPair(rule.Rule, mode, id); !ok {
					continue
				}
				pairs[id] = pair
				synthetic.Universe = append(synthetic.Universe, id)
			}
			if weight := pair.previousWeight(previous); !weight.IsZero() {
				before.Targets[TargetKey(id, dsl.MarketSwap)] = weight
			}
		}
	}
	if len(frame.Universe) == 0 {
		synthetic.Universe = nil
	}
	sort.Strings(synthetic.Universe)
	if len(frame.Universe) > 0 && len(synthetic.Universe) == 0 {
		return skipped(Decision{Summary: Summary{Universe: len(frame.Universe), Rules: map[string]RuleSummary{}}}, previous, SkipNoData, "没有两条腿都在架的配对")
	}
	held := indexHeld(before)
	decision := legacyEvaluateFrame(program, dsl.SingleMarket(dsl.MarketSwap), synthetic, nil, before, held, held)
	sortItems(program, decision.Items)
	if decision.Status != StatusOK {
		decision.State = previous
		return decision
	}
	splitPairTargets(&decision, pairs, mode, previous, quantizationTolerance(program))
	return decision
}

func legacyAddPairRow(rule *dsl.CompiledRule, frame Frame, pair pairOf, out *Frame) {
	columns := rule.Columns()
	fail := func(column, reason string) {
		if out.FailedColumns[column] == nil {
			out.FailedColumns[column] = make(map[string]string)
		}
		out.FailedColumns[column][pair.id] = reason
	}
	if reason := pairDown(frame, pair); reason != "" {
		for _, column := range columns {
			fail(column, reason)
		}
		return
	}
	rows, aged := map[string]Row{}, false
	complete := true
	for leg, target := range map[string]Target{dsl.LegLong: pair.long, dsl.LegShort: pair.short} {
		market := frame.Markets[target.Market]
		row, ok := market.Rows[target.InstrumentID]
		complete = complete && ok
		rows[leg] = row
		_, young := market.AgedOut[target.InstrumentID]
		aged = aged || young
	}
	if aged {
		out.AgedOut[rule.Rule.ID] = append(out.AgedOut[rule.Rule.ID], pair.id)
	}
	values := map[string]float64{"ratio": decimalFloat(pair.ratio)}
	for _, name := range columns {
		leg, column := dsl.SplitSourceColumn(name)
		if leg == "" {
			continue
		}
		target := pair.long
		if leg == dsl.LegShort {
			target = pair.short
		}
		if reason, failed := frame.Markets[target.Market].Failed[column][target.InstrumentID]; failed {
			fail(name, reason)
			continue
		}
		if value, ok := rows[leg].Values[column]; ok {
			values[name] = value
		}
	}
	if !complete {
		return
	}
	for _, item := range rule.Let {
		if value, ok := legacyLetValue(item, pair.id, values); ok {
			values[item.Name] = value
		}
	}
	out.Rows[pair.id] = Row{Values: values}
	out.RowMarket[pair.id] = dsl.MarketSwap
}

func legacyLetValue(item dsl.CompiledLet, id string, values map[string]float64) (float64, bool) {
	for _, column := range item.Expression.AllColumns() {
		if _, ok := values[column]; !ok {
			return 0, false
		}
	}
	raw, err := item.Expression.RunLegacy(rowEnv(item.Expression, id, Row{Values: values}, 0, nil))
	if err != nil {
		return 0, false
	}
	value, ok := toFloat(raw)
	return value, ok && !math.IsNaN(value) && !math.IsInf(value, 0)
}
