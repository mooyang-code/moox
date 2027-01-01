package engine

import (
	"sort"
	"strings"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// 本文件实现多市场的选币池构造与定市场（设计 3.1）。规则内部仍按标的计算：这里只负责
// ① 为每个标的在各市场的行里选出一行（连同两个市场的可用标记），② 给规则贡献的权重定下市场并按（标的, 市场）作键。

// targetKeySeparator 分隔 State.Targets 键里的标的 ID 与市场；标的 ID 不含 "|"。
const targetKeySeparator = "|"

// TargetKey 返回目标在 State.Targets 里的键：标的 ID 加市场。同一个币的现货与永续是两个目标。
func TargetKey(instrumentID, market string) string {
	return instrumentID + targetKeySeparator + market
}

// SplitTargetKey 把 State.Targets 的键拆回标的 ID 与市场。
func SplitTargetKey(key string) (instrumentID, market string) {
	if i := strings.LastIndex(key, targetKeySeparator); i >= 0 {
		return key[:i], key[i+1:]
	}
	return key, ""
}

// marketRank 是排序时市场的先后：现货在前，永续其次，股票最后。
func marketRank(market string) int {
	switch market {
	case dsl.MarketSpot:
		return 0
	case dsl.MarketSwap:
		return 1
	default:
		return 2
	}
}

// lessKey 先比较标的，再比较市场（现货在前），单市场策略的输出顺序与按标的排序一致。
func lessKey(a, b string) bool {
	idA, marketA := SplitTargetKey(a)
	idB, marketB := SplitTargetKey(b)
	if idA != idB {
		return idA < idB
	}
	return marketRank(marketA) < marketRank(marketB)
}

func sortKeys(keys []string) {
	sort.Slice(keys, func(i, j int) bool { return lessKey(keys[i], keys[j]) })
}

// heldEntry 是上期目标里某个标的在一个市场的非零权重。
type heldEntry struct {
	market string
	weight quant.Decimal
}

// heldIndex 按标的归并上期 State.Targets 的非零项（各标的内部按市场先后排序）。
type heldIndex map[string][]heldEntry

func indexHeld(previous State) heldIndex {
	index := make(heldIndex)
	for key, weight := range previous.Targets {
		if weight.IsZero() {
			continue
		}
		id, market := SplitTargetKey(key)
		index[id] = append(index[id], heldEntry{market: market, weight: weight})
	}
	for _, entries := range index {
		sort.Slice(entries, func(i, j int) bool { return marketRank(entries[i].market) < marketRank(entries[j].market) })
	}
	return index
}

// HeldMarkets 返回上期各市场持有非零目标（多空都算）的标的（市场 → 标的）。
func (s State) HeldMarkets() map[string]map[string]struct{} {
	held := make(map[string]map[string]struct{})
	for id, entries := range indexHeld(s) {
		for _, entry := range entries {
			if held[entry.market] == nil {
				held[entry.market] = make(map[string]struct{})
			}
			held[entry.market][id] = struct{}{}
		}
	}
	return held
}

// holds 报告上期在这个市场持有标的的非零目标。
func (h heldIndex) holds(id, market string) bool {
	for _, entry := range h[id] {
		if entry.market == market {
			return true
		}
	}
	return false
}

// shortIn 报告上期在这个市场持有标的的空头（负权重目标）。
func (h heldIndex) shortIn(id, market string) bool {
	for _, entry := range h[id] {
		if entry.market == market && entry.weight.IsNegative() {
			return true
		}
	}
	return false
}

// subjects 返回上期持有非零目标的标的（排序）。
func (h heldIndex) subjects() []string {
	ids := make([]string, 0, len(h))
	for id := range h {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// keys 返回标的在上期所有非零的（标的, 市场）键：冻结时按标的展开成这些键。
func (h heldIndex) keys(id string) []string {
	entries := h[id]
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		keys = append(keys, TargetKey(id, entry.market))
	}
	return keys
}

// positiveMarket 返回标的上期有正权重目标所在的市场（粘住规则）；两个市场都有时取 prefer；没有返回空串。
// 只看正权重：上期在永续上的空头不会把本期多头粘到永续上。
func (h heldIndex) positiveMarket(id, prefer string) string {
	found := ""
	for _, entry := range h[id] {
		if entry.weight.IsNegative() {
			continue
		}
		if entry.market == prefer {
			return prefer
		}
		if found == "" {
			found = entry.market
		}
	}
	return found
}

// otherMarket 返回两市场模式里 market 之外的另一个市场。
func otherMarket(mode dsl.Market, market string) string {
	for _, m := range mode.Markets() {
		if m != market {
			return m
		}
	}
	return market
}

// filtersShortCandidates 报告这条规则是否做空头候选过滤：同时涉及现货与永续的模式下的空头规则。
// 写了规则级市场的规则不做这一步：它只用该市场的视图（见 rulemarket.go）。
func filtersShortCandidates(mode dsl.Market, rule dsl.Rule) bool {
	return !mode.Single() && mode.Has(dsl.MarketSwap) && rule.Side == dsl.SideShort && dsl.RuleMarket(mode, rule) == ""
}

// heldMarket 返回标的上期持仓所在的市场：short 为 true 时取负权重目标的市场，否则取正权重目标的市场（两个市场都有时取 prefer）；
// 没有对应方向的持仓时退回任一持仓市场，都没有返回空串。
func (h heldIndex) heldMarket(id string, short bool, prefer string) string {
	if !short {
		if market := h.positiveMarket(id, prefer); market != "" {
			return market
		}
	}
	for _, entry := range h[id] {
		if entry.weight.IsNegative() {
			return entry.market
		}
	}
	if entries := h[id]; len(entries) > 0 {
		return entries[0].market
	}
	return ""
}
