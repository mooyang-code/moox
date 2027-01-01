package engine

import (
	"sort"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// 缺失原因的分类：决定已持仓标的缺数时是保持持仓还是按缺数处理。
const (
	// causeMarket：标的所在市场本期整体不可用（那个市场的因子本期被跳过）：已持仓的标的冻结。
	causeMarket = "market"
	// causeSuspended：已持有的标的在所在市场停牌：冻结。
	causeSuspended = "suspended"
	// causePrevOnly：当期输入齐全，只缺上一根（bars[-1]）的值，且没有失败证据。
	causePrevOnly = "prevonly"
	// causeOther：其余一切缺失（因子失败、K 线失败、无行、值缺失而没有证据）。
	causeOther = "other"

	// 冻结标的的明细原因：reasonPrevHold 是只缺上一根保持持仓，reasonMarketHold 是所在市场本期整体不可用保持持仓，
	// reasonSuspendedHold 是停牌保持持仓。停牌可能持续几个月：suspended_hold 不延后同批次的重建，也不计入守门缺数（见 rank.go、evaluate.go）。
	reasonPrevHold      = "prev_hold"
	reasonMarketHold    = "market_hold"
	reasonSuspendedHold = "suspended_hold"
)

// cause 是一列上的一个缺失原因。text 与明细里的 Reason 一致（例如 market_unavailable:ma、missing:bars[-1].ma）。
type cause struct {
	kind string
	text string
}

// missingCauses 逐列收集标的在检查列上的全部缺失原因（顺序与 missingReason 的判定顺序一致）。hasRow 为 false 表示
// 该标的当期没有行：逐列判断，有失败证据的列按证据归类（市场不可用造成的无行仍是 market），没有证据的必需列记 no_row（other）。
func missingCauses(id string, row Row, hasRow bool, columns, previousColumns []string, failed map[string]map[string]string) []cause {
	var causes []cause
	classify := func(reason string) string {
		switch reason {
		case FailedMarket:
			return causeMarket
		case FailedSuspended:
			return causeSuspended
		}
		return causeOther
	}
	for _, column := range columns {
		if reason, failedSubject := failed[column][id]; failedSubject {
			causes = append(causes, cause{kind: classify(reason), text: reason + ":" + column})
			continue
		}
		if !hasRow {
			causes = append(causes, cause{kind: causeOther, text: "no_row"})
			continue
		}
		if _, ok := row.Values[column]; !ok {
			causes = append(causes, cause{kind: causeOther, text: "missing:" + column})
		}
	}
	for _, column := range previousColumns {
		// 经 bars[-1] 引用的因子同样属于该规则引用的因子：本期上游对该标的失败，整条规则对它视为缺数。
		if reason, failedSubject := failed[column][id]; failedSubject {
			causes = append(causes, cause{kind: classify(reason), text: reason + ":bars[-1]." + column})
			continue
		}
		if !hasRow {
			continue // 无行已由当期列记录
		}
		if _, ok := row.Previous[column]; !ok {
			causes = append(causes, cause{kind: causePrevOnly, text: "missing:bars[-1]." + column})
		}
	}
	return causes
}

// heldColumns 是规则对「该规则已持有的标的」检查的列：hold 规则的持仓只看 filter、hold.exit、scale、select.group.by 与
// method=column 时的 weight.column（含 hold + calendar 的非建仓根，与 select.group.by 同口径：缺数触发 exit_missing），
// score、entry 缺值时不出场，只是不能参与补位。集合划分与冻结判定共用这一个口径。
func heldColumns(rule *dsl.CompiledRule) (columns, previous []string) {
	if rule.Rule.Hold == nil {
		return rule.Columns(), rule.PreviousColumns()
	}
	current, prior := make(map[string]struct{}), make(map[string]struct{})
	for _, expression := range []*dsl.Expression{rule.Filter, rule.HoldExit, rule.Scale} {
		if expression == nil {
			continue
		}
		for _, column := range expression.AllColumns() {
			current[column] = struct{}{}
		}
		for _, column := range expression.AllPreviousColumns() {
			prior[column] = struct{}{}
		}
	}
	for _, column := range rule.Rule.DirectColumns() {
		current[column] = struct{}{}
	}
	return rule.ExpandLets(current), sortedSet(prior)
}

func sortedSet(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// reasonMissingKept 是写了 on_missing 的规则里，持有标的本根缺数、连续缺数没超过 keep_bars 而冻结保持的明细原因。
const reasonMissingKept = "missing_kept"

// holdReason 按优先级给出冻结标的的明细原因：停牌 > 市场不可用 > 按 on_missing 保持 > 只缺上一根。
// 停牌排在最前：停牌持仓所在市场本期整体不可用时也按停牌处理，不延后批次重建、不计入守门缺数。
func holdReason(suspended, market, kept bool) string {
	switch {
	case suspended:
		return reasonSuspendedHold
	case market:
		return reasonMarketHold
	case kept:
		return reasonMissingKept
	}
	return reasonPrevHold
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
