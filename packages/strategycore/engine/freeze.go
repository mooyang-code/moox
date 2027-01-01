package engine

import (
	"sort"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// 冻结标的的明细原因：reasonPrevHold 是只缺上一根保持持仓，reasonMarketHold 是所在市场本期整体不可用保持持仓，
// reasonSuspendedHold 是停牌保持持仓。停牌可能持续几个月：suspended_hold 不延后同批次的重建，也不计入守门缺数。
const (
	reasonPrevHold      = "prev_hold"
	reasonMarketHold    = "market_hold"
	reasonSuspendedHold = "suspended_hold"
)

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
