package engine

// ruleSets 是一条规则的集合划分：预期 E(r)、年龄剔除 G(r)、可用 A(r)、缺数 M(r)，以及保持持仓的冻结集合 F(r)。
// 冻结的标的（因市场不可用、停牌或只缺上一根而缺数的已持仓标的，见 freeze.go）既不算可用也不算缺数：规则对它们不求值，持仓保持不动；
// 但守门仍把它们计入缺数比例（停牌保持的除外，见 guardedFrozen），保护中的标的不能伪装成可用。
type ruleSets struct {
	expected []string
	agedOut  map[string]struct{}
	// agedOutReason 是 agedOut 里不按 min_age_bars 剔除的标的的明细原因（见 Frame.AgedOutReasons）。
	agedOutReason map[string]string
	// retired 是 agedOut 里上期还持有、本期已超过 max_age_bars 的标的：不再入选；分批持有的延续批次保留到该批次重建
	// （见 evaluateHolding），每根重选的规则本期出场。明细由规则求值给出，sets.items 不重复记。
	retired   map[string]struct{}
	available []string
	missing   map[string]string
	frozen    map[string]struct{}
	// holdReason 是冻结标的的明细原因（prev_hold、market_hold、suspended_hold 或 missing_kept，见 frozenSet）。
	holdReason map[string]string
	// waived 表示规则本期不守门（永续整体不可用时的空头规则，见 waivesShortGuard）：规则只保持冻结的持仓，holding 规则不重建批次。
	waived bool
}

// frozenExcept 返回去掉明细原因为 reason 的冻结标的（新集合）。
func (s ruleSets) frozenExcept(reason string) map[string]struct{} {
	out := make(map[string]struct{}, len(s.frozen))
	for id := range s.frozen {
		if s.holdReason[id] != reason {
			out[id] = struct{}{}
		}
	}
	return out
}

// missingReason 返回标的在检查列上的第一个缺失原因（空串表示不缺）；明细只记这一个。
func missingReason(id string, row Row, columns, previousColumns []string, failed map[string]map[string]string) string {
	causes := missingCauses(id, row, true, columns, previousColumns, failed)
	if len(causes) == 0 {
		return ""
	}
	return causes[0].text
}

// 年龄剔除的明细原因：ReasonAgedOutMax 是已通过 max_age_bars、不再算新标的；ReasonAgeMarkets 是 age_markets: all 的规则里
// 标的没在全部绑定市场列出，或某个市场本期整体不可用。
const (
	ReasonAgedOutMax = "aged_out_max"
	ReasonAgeMarkets = "age_markets"
)

// items 为年龄剔除、缺数与保持持仓的标的生成解释明细；其余标的的明细由各规则求值产生。
func (s ruleSets) items(ruleID string) []Item {
	items := make([]Item, 0, len(s.agedOut)+len(s.missing)+len(s.frozen))
	for _, id := range s.expected {
		if _, gone := s.retired[id]; gone {
			continue
		}
		if _, aged := s.agedOut[id]; aged {
			reason := "min_age_bars"
			if special, ok := s.agedOutReason[id]; ok {
				reason = special
			}
			items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageAgedOut, Reason: reason})
			continue
		}
		if _, held := s.frozen[id]; held {
			reason := s.holdReason[id]
			if reason == "" {
				reason = reasonPrevHold
			}
			items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageHeld, Reason: reason})
			continue
		}
		if reason, missing := s.missing[id]; missing {
			items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageMissing, Reason: reason})
		}
	}
	return items
}

// unevaluated 为整期守门跳过时尚未求值的可用标的生成明细，使每条规则的解释仍覆盖全部 E(r)。
func (s ruleSets) unevaluated(ruleID string) []Item {
	items := make([]Item, 0, len(s.available)+len(s.retired))
	for _, id := range s.available {
		items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageIdle, Reason: reasonPeriodSkipped})
	}
	for _, id := range sortedSet(s.retired) {
		items = append(items, s.retiredItem(ruleID, id))
	}
	return items
}

// retiredItem 是 retired 标的的明细：已超过 max_age_bars，不再算新标的。
func (s ruleSets) retiredItem(ruleID, id string) Item {
	return Item{RuleID: ruleID, InstrumentID: id, Stage: StageAgedOut, Reason: ReasonAgedOutMax}
}

// notExpected 为上期持有、本期已不在预期集合中的标的生成 dropped 明细（例如退市或移出标签）。
// 在预期集合中但缺数或年龄不足的标的已有各自的明细。
func (s ruleSets) notExpected(ruleID string, held []string) []Item {
	expected := make(map[string]struct{}, len(s.expected))
	for _, id := range s.expected {
		expected[id] = struct{}{}
	}
	var items []Item
	for _, id := range held {
		if _, ok := expected[id]; !ok {
			items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageDropped, Reason: reasonNotExpected})
		}
	}
	return items
}
