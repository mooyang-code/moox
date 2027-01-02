package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// MarketSubject 标识特定市场下的标的（如 crypto 空间下的 ("spot","BTC-USDT") 与 ("swap","BTC-USDT")）。
type MarketSubject struct {
	Market    string
	SubjectID string
}

// TagMemberState 表示某时刻标签下单个标的的还原状态。
type TagMemberState struct {
	Active        bool
	TradingStatus string
}

// EvaluateTagPITStatus 按标签分别评估点时成员历史完整性与幸存者偏差状态。
// 规则：
//   - 若无标签历史来源（!hasHistorySource），全部标签标记 point_in_time_complete=false、survivorship_bias=true；
//   - 否则当且仅当标签存在至少一条 anchor 事件且最早 anchor.effective_at <= snapshotFromMS 时，
//     标记 point_in_time_complete=true、survivorship_bias=false；
//   - evidence_hash 优先复用该标签外部导入/派生事件的确定性摘要，若仅有线上基线/触发器事件则对规范事件序列计算 SHA-256。
func EvaluateTagPITStatus(tagIDs []string, rows []TagPITRow, snapshotFromMS int64, hasHistorySource bool) map[string]TagPITStatus {
	tagSet := make(map[string]struct{}, len(tagIDs))
	for _, id := range tagIDs {
		if id = strings.TrimSpace(id); id != "" {
			tagSet[id] = struct{}{}
		}
	}
	byTag := make(map[string][]TagPITRow)
	for _, ev := range rows {
		tagSet[ev.TagID] = struct{}{}
		byTag[ev.TagID] = append(byTag[ev.TagID], ev)
	}
	allTags := make([]string, 0, len(tagSet))
	for id := range tagSet {
		allTags = append(allTags, id)
	}
	sort.Strings(allTags)

	out := make(map[string]TagPITStatus, len(allTags))
	for _, tagID := range allTags {
		if !hasHistorySource {
			out[tagID] = TagPITStatus{
				PointInTimeComplete: false,
				SurvivorshipBias:    true,
				Reason:              "no_tag_history",
			}
			continue
		}
		events := byTag[tagID]
		sort.Slice(events, func(i, j int) bool { return CompareTagPITRow(events[i], events[j]) < 0 })

		var hasAnchor bool
		var earliestAnchor TagPITRow
		evidenceSet := make(map[string]struct{})
		for _, ev := range events {
			if ev.EvidenceHash != "" {
				evidenceSet[ev.EvidenceHash] = struct{}{}
			}
			if ev.EventType == "anchor" && (!hasAnchor || ev.EffectiveAt < earliestAnchor.EffectiveAt) {
				hasAnchor = true
				earliestAnchor = ev
			}
		}
		evidenceHash := computeTagEvidenceHash(evidenceSet, events)

		if !hasAnchor {
			out[tagID] = TagPITStatus{
				PointInTimeComplete: false,
				SurvivorshipBias:    true,
				EvidenceHash:        evidenceHash,
				Reason:              "no_anchor",
			}
			continue
		}
		if earliestAnchor.EffectiveAt > snapshotFromMS {
			out[tagID] = TagPITStatus{
				PointInTimeComplete:  false,
				SurvivorshipBias:     true,
				EvidenceHash:         evidenceHash,
				EarliestAnchorAt:     earliestAnchor.EffectiveAt,
				EarliestAnchorSource: earliestAnchor.Source,
				Reason:               "anchor_after_snapshot_from",
			}
			continue
		}
		out[tagID] = TagPITStatus{
			PointInTimeComplete:  true,
			SurvivorshipBias:     false,
			EvidenceHash:         evidenceHash,
			EarliestAnchorAt:     earliestAnchor.EffectiveAt,
			EarliestAnchorSource: earliestAnchor.Source,
		}
	}
	return out
}

func computeTagEvidenceHash(evidenceSet map[string]struct{}, sortedEvents []TagPITRow) string {
	if len(evidenceSet) == 1 {
		for h := range evidenceSet {
			return h
		}
	}
	if len(evidenceSet) > 1 {
		hashes := make([]string, 0, len(evidenceSet))
		for h := range evidenceSet {
			hashes = append(hashes, h)
		}
		sort.Strings(hashes)
		sum := sha256.Sum256([]byte(strings.Join(hashes, "\n")))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	if len(sortedEvents) == 0 {
		return ""
	}
	h := sha256.New()
	for _, ev := range sortedEvents {
		_, _ = fmt.Fprintf(h, "%d\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			ev.CID, ev.TagID, ev.SubjectID, ev.EventType, ev.TradingStatus, ev.EffectiveAt, ev.Source, ev.EvidenceHash)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ReconstructTagMembership 按 M0 锚点还原规则重建 tagID 在 atMS 时刻（含）的成员状态：
//   - 按 (effective_at, c_id) 顺序回放 <= atMS 的事件；
//   - c_source='baseline' 的 anchor 在该时刻清空先前状态并建立全量基线；
//   - 最新 baseline anchor 之后只采信 baseline/live_trigger 事件（忽略晚于它的 derived/import 事件）；
//   - c_source='derived'/'import' 的 anchor 仅标明覆盖起点，不清空先前状态。
func ReconstructTagMembership(rows []TagPITRow, tagID string, atMS int64) map[string]TagMemberState {
	events := make([]TagPITRow, 0)
	for _, ev := range rows {
		if ev.TagID == tagID && ev.EffectiveAt <= atMS {
			events = append(events, ev)
		}
	}
	sort.Slice(events, func(i, j int) bool { return CompareTagPITRow(events[i], events[j]) < 0 })

	latestBaselineIdx := -1
	for i, ev := range events {
		if ev.EventType == "anchor" && ev.Source == "baseline" {
			latestBaselineIdx = i
		}
	}

	startIdx := 0
	if latestBaselineIdx >= 0 {
		startIdx = latestBaselineIdx + 1
	}

	state := make(map[string]TagMemberState)
	for i := startIdx; i < len(events); i++ {
		ev := events[i]
		if latestBaselineIdx >= 0 && ev.Source != "baseline" && ev.Source != "live_trigger" {
			continue
		}
		applyTagEvent(state, ev)
	}
	return state
}

func applyTagEvent(state map[string]TagMemberState, ev TagPITRow) {
	switch ev.EventType {
	case "anchor":
		// baseline 重置在调用方按时间点处理；derived/import 锚点不清空状态。
	case "active":
		state[ev.SubjectID] = TagMemberState{Active: true, TradingStatus: ev.TradingStatus}
	case "inactive":
		state[ev.SubjectID] = TagMemberState{Active: false, TradingStatus: ev.TradingStatus}
	case "removed":
		delete(state, ev.SubjectID)
	}
}

type tradableState struct {
	tradable        bool
	suspended       bool
	marketAvailable bool
	tradingStatus   string
}

func combineMarketMemberStates(states []TagMemberState, delistedTerminal bool) (tradableState, bool) {
	if len(states) == 0 {
		if delistedTerminal {
			return tradableState{
				tradable:        false,
				suspended:       false,
				marketAvailable: false,
				tradingStatus:   "delisted",
			}, true
		}
		return tradableState{}, false
	}
	var hasActiveSuspended, hasSuspended, hasDelisted, hasTradingInactive bool
	for _, st := range states {
		if st.Active && st.TradingStatus == "trading" {
			return tradableState{
				tradable:        true,
				suspended:       false,
				marketAvailable: true,
				tradingStatus:   "trading",
			}, true
		}
		if st.Active && st.TradingStatus == "suspended" {
			hasActiveSuspended = true
		}
		if st.TradingStatus == "suspended" {
			hasSuspended = true
		}
		if st.TradingStatus == "delisted" {
			hasDelisted = true
		}
		if !st.Active && st.TradingStatus == "trading" {
			hasTradingInactive = true
		}
	}
	if hasActiveSuspended {
		return tradableState{
			tradable:        false,
			suspended:       true,
			marketAvailable: true,
			tradingStatus:   "suspended",
		}, true
	}
	// 已进入退市终态且未出现任何非退市 active 重上市事件时，即使后续基线仅记录了 inactive+trading（例如 OKX 到期下架），
	// 也必须维持 delisted（market_available=false），不得将已退市合约复活为 market_available=true。
	if hasDelisted || delistedTerminal {
		return tradableState{
			tradable:        false,
			suspended:       false,
			marketAvailable: false,
			tradingStatus:   "delisted",
		}, true
	}
	if hasSuspended {
		return tradableState{
			tradable:        false,
			suspended:       true,
			marketAvailable: true,
			tradingStatus:   "suspended",
		}, true
	}
	// 非退市原因的标签停用/移出（如调出指数成分）：不标为市场退市（market_available 保持 true），仅标 inactive。
	return tradableState{
		tradable:        false,
		suspended:       false,
		marketAvailable: hasTradingInactive,
		tradingStatus:   "inactive",
	}, true
}

// BuildTradableIntervals 基于权威标签（按 tagMarkets 映射市场）的 PIT 历史与实际行情首根时刻，构造区间段可交易/停牌掩码：
//   - 若某标的在首个标签历史区间之前就已有实际行情（典型于 M0 基线锚点晚于历史行情起点的过渡期），
//     在 [barsFirst, firstEventTS) 自动补一段 source="bars_inferred" 的前导可交易区间，避免回测把基线前历史误判为未上市；
//   - 非退市的标签移出（removed 且 trading_status!="delisted"）只令 tradable=false、trading_status="inactive"，
//     market_available 仍保持 true；仅当 trading_status=="delisted" 时才置 market_available=false、trading_status="delisted"。
func BuildTradableIntervals(
	tagMarkets map[string]string,
	tagsPIT []TagPITRow,
	barsFirst map[MarketSubject]int64,
) []TradableRow {
	tagsByMarket := make(map[string]map[string]struct{})
	eventsByMarket := make(map[string][]TagPITRow)
	for _, ev := range tagsPIT {
		market := strings.TrimSpace(tagMarkets[ev.TagID])
		if market == "" {
			continue
		}
		if tagsByMarket[market] == nil {
			tagsByMarket[market] = make(map[string]struct{})
		}
		tagsByMarket[market][ev.TagID] = struct{}{}
		eventsByMarket[market] = append(eventsByMarket[market], ev)
	}

	markets := make([]string, 0, len(eventsByMarket))
	for m := range eventsByMarket {
		markets = append(markets, m)
	}
	sort.Strings(markets)

	var out []TradableRow
	firstIntervalFrom := make(map[MarketSubject]int64)
	hasInterval := make(map[MarketSubject]bool)

	for _, market := range markets {
		events := eventsByMarket[market]
		sort.Slice(events, func(i, j int) bool { return CompareTagPITRow(events[i], events[j]) < 0 })

		tagList := make([]string, 0, len(tagsByMarket[market]))
		for tid := range tagsByMarket[market] {
			tagList = append(tagList, tid)
		}
		sort.Strings(tagList)

		tagState := make(map[string]map[string]TagMemberState, len(tagList))
		tagHasBaseline := make(map[string]bool, len(tagList))
		for _, tid := range tagList {
			tagState[tid] = make(map[string]TagMemberState)
		}

		openIdx := make(map[string]int)
		openState := make(map[string]tradableState)
		// delistedTerminal 记录标的在权威标签下已进入退市终态（涵盖 active/inactive/removed + delisted），
		// 避免后续 baseline anchor 清空 stMap 时把此前经 derived 标记为已退市的合约“复活”为 market_available=true；
		// 仅当后续出现非退市的 active 重上市事件时清除。
		delistedTerminal := make(map[string]bool)

		for i := 0; i < len(events); {
			ts := events[i].EffectiveAt
			touched := make(map[string]struct{})
			for i < len(events) && events[i].EffectiveAt == ts {
				ev := events[i]
				i++
				stMap := tagState[ev.TagID]
				if ev.EventType == "anchor" && ev.Source == "baseline" {
					for subj := range stMap {
						touched[subj] = struct{}{}
					}
					clear(stMap)
					tagHasBaseline[ev.TagID] = true
					continue
				}
				if tagHasBaseline[ev.TagID] && ev.Source != "baseline" && ev.Source != "live_trigger" {
					continue
				}
				if ev.SubjectID != "" {
					touched[ev.SubjectID] = struct{}{}
					if ev.TradingStatus == "delisted" {
						delistedTerminal[ev.SubjectID] = true
					} else if ev.EventType == "active" {
						delete(delistedTerminal, ev.SubjectID)
					}
					applyTagEvent(stMap, ev)
				}
			}
			if len(touched) == 0 {
				continue
			}

			subjs := make([]string, 0, len(touched))
			for subj := range touched {
				subjs = append(subjs, subj)
			}
			sort.Strings(subjs)

			for _, subj := range subjs {
				var states []TagMemberState
				for _, tid := range tagList {
					if st, ok := tagState[tid][subj]; ok {
						states = append(states, st)
					}
				}
				nextSt, present := combineMarketMemberStates(states, delistedTerminal[subj])
				if !present {
					nextSt = tradableState{
						tradable:        false,
						suspended:       false,
						marketAvailable: true,
						tradingStatus:   "inactive",
					}
				}
				prevSt, hadOpen := openState[subj]
				if hadOpen && prevSt == nextSt {
					continue
				}
				if hadOpen {
					tCopy := ts
					out[openIdx[subj]].EffectiveTo = &tCopy
				}
				if !hadOpen && !present {
					continue
				}
				msKey := MarketSubject{Market: market, SubjectID: subj}
				if !hasInterval[msKey] {
					hasInterval[msKey] = true
					firstIntervalFrom[msKey] = ts
				}
				openIdx[subj] = len(out)
				openState[subj] = nextSt
				out = append(out, TradableRow{
					Market:          market,
					SubjectID:       subj,
					EffectiveFrom:   ts,
					EffectiveTo:     nil,
					Tradable:        nextSt.tradable,
					Suspended:       nextSt.suspended,
					MarketAvailable: nextSt.marketAvailable,
					TradingStatus:   nextSt.tradingStatus,
					Source:          "tag_history",
				})
			}
		}
	}

	keys := make([]MarketSubject, 0, len(barsFirst))
	for k := range barsFirst {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Market != keys[j].Market {
			return keys[i].Market < keys[j].Market
		}
		return keys[i].SubjectID < keys[j].SubjectID
	})
	for _, k := range keys {
		barStart := barsFirst[k]
		if !hasInterval[k] {
			out = append(out, TradableRow{
				Market:          k.Market,
				SubjectID:       k.SubjectID,
				EffectiveFrom:   barStart,
				EffectiveTo:     nil,
				Tradable:        true,
				Suspended:       false,
				MarketAvailable: true,
				TradingStatus:   "trading",
				Source:          "bars_inferred",
			})
			continue
		}
		if barStart < firstIntervalFrom[k] {
			endTS := firstIntervalFrom[k]
			out = append(out, TradableRow{
				Market:          k.Market,
				SubjectID:       k.SubjectID,
				EffectiveFrom:   barStart,
				EffectiveTo:     &endTS,
				Tradable:        true,
				Suspended:       false,
				MarketAvailable: true,
				TradingStatus:   "trading",
				Source:          "bars_inferred",
			})
		}
	}
	sortTradableRows(out)
	return out
}

func sortTradableRows(rows []TradableRow) {
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Market != b.Market {
			return a.Market < b.Market
		}
		if a.SubjectID != b.SubjectID {
			return a.SubjectID < b.SubjectID
		}
		if a.EffectiveFrom != b.EffectiveFrom {
			return a.EffectiveFrom < b.EffectiveFrom
		}
		return compareOptInt64(a.EffectiveTo, b.EffectiveTo) < 0
	})
}

// ApplyMemberDelistedFallback 在仅有迁移基线（无历史派生退市事件）的过渡期内，使用成员表登记的
// c_inactive_at（严格 < windowEndMS）回推已退市标的的退市起点并截断过长的 bars_inferred 前导区间，
// 确保 tradable.parquet 与 universe.parquet 的退市时刻完全一致且绝不引入窗口外或终审后成员。
func ApplyMemberDelistedFallback(
	rows []TradableRow,
	memberDelistedAt map[MarketSubject]int64,
	tagsPIT []TagPITRow,
	authTagMarkets map[string]string,
	windowEndMS int64,
) []TradableRow {
	if len(rows) == 0 || len(memberDelistedAt) == 0 {
		return rows
	}
	// 汇总各标的在权威标签里是否已有派生/导入退市事件，以及最晚一次非退市 active 事件时刻。
	hasDerivedDelist := make(map[MarketSubject]bool)
	latestNonDelistedActive := make(map[MarketSubject]int64)
	for _, ev := range tagsPIT {
		if ev.EffectiveAt >= windowEndMS || ev.SubjectID == "" {
			continue
		}
		market := strings.TrimSpace(authTagMarkets[ev.TagID])
		if market == "" {
			continue
		}
		k := MarketSubject{Market: market, SubjectID: ev.SubjectID}
		if ev.TradingStatus == "delisted" && (ev.Source == "derived" || ev.Source == "import") {
			hasDerivedDelist[k] = true
		}
		if ev.EventType == "active" && ev.TradingStatus != "delisted" {
			if prev, ok := latestNonDelistedActive[k]; !ok || ev.EffectiveAt > prev {
				latestNonDelistedActive[k] = ev.EffectiveAt
			}
		}
	}

	byKey := make(map[MarketSubject][]TradableRow)
	order := make([]MarketSubject, 0)
	for _, r := range rows {
		k := MarketSubject{Market: r.Market, SubjectID: r.SubjectID}
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = append(byKey[k], r)
	}

	out := make([]TradableRow, 0, len(rows))
	for _, k := range order {
		seq := byKey[k]
		inactiveAt, ok := memberDelistedAt[k]
		if !ok || inactiveAt <= 0 || inactiveAt >= windowEndMS || hasDerivedDelist[k] {
			out = append(out, seq...)
			continue
		}
		if lastAct, hasAct := latestNonDelistedActive[k]; hasAct && lastAct >= inactiveAt {
			out = append(out, seq...)
			continue
		}

		// 情况 A：仅有 bars_inferred 前导区间（例如终审起点早于迁移基线）-> 截断至 inactiveAt 并追加 delisted 区间。
		if len(seq) == 1 && seq[0].Source == "bars_inferred" {
			r := seq[0]
			if r.EffectiveFrom < inactiveAt {
				endTS := inactiveAt
				r.EffectiveTo = &endTS
				out = append(out, r)
			}
			out = append(out, TradableRow{
				Market:          k.Market,
				SubjectID:       k.SubjectID,
				EffectiveFrom:   inactiveAt,
				EffectiveTo:     nil,
				Tradable:        false,
				Suspended:       false,
				MarketAvailable: false,
				TradingStatus:   "delisted",
				Source:          "tag_member_inactive_at",
			})
			continue
		}

		// 情况 B：末尾是 baseline 写入的 delisted 区间，前面仅有可选的 bars_inferred（无更早的 tag_history 区间），
		// 且 inactiveAt 早于该 delisted 起点 -> 将退市起点回推到 inactiveAt 并截断前导 bars_inferred。
		lastIdx := len(seq) - 1
		if seq[lastIdx].TradingStatus == "delisted" && inactiveAt < seq[lastIdx].EffectiveFrom {
			onlyPrefixBeforeLast := true
			for i := 0; i < lastIdx; i++ {
				if seq[i].Source != "bars_inferred" {
					onlyPrefixBeforeLast = false
					break
				}
			}
			if onlyPrefixBeforeLast {
				for i := 0; i < lastIdx; i++ {
					r := seq[i]
					if r.EffectiveFrom >= inactiveAt {
						continue
					}
					endTS := inactiveAt
					r.EffectiveTo = &endTS
					out = append(out, r)
				}
				last := seq[lastIdx]
				last.EffectiveFrom = inactiveAt
				out = append(out, last)
				continue
			}
		}

		out = append(out, seq...)
	}
	sortTradableRows(out)
	return out
}

// ClipTagsPITForResearch 按 finalFromMS 严格截断标签历史，仅保留 effective_at < finalFromMS 的事件。
func ClipTagsPITForResearch(rows []TagPITRow, finalFromMS int64) []TagPITRow {
	out := make([]TagPITRow, 0, len(rows))
	for _, ev := range rows {
		if ev.EffectiveAt < finalFromMS {
			out = append(out, ev)
		}
	}
	return out
}

// ClipTradableForResearch 按 finalFromMS 严格截断可交易区间，防止研究段看到 >= finalFromMS 的停牌/退市状态变化。
func ClipTradableForResearch(rows []TradableRow, finalFromMS int64) []TradableRow {
	out := make([]TradableRow, 0, len(rows))
	for _, row := range rows {
		if row.EffectiveFrom >= finalFromMS {
			continue
		}
		copied := row
		if copied.EffectiveTo != nil && *copied.EffectiveTo >= finalFromMS {
			copied.EffectiveTo = nil
		}
		out = append(out, copied)
	}
	return out
}

// ClipUniverseForResearch 按 finalFromMS 严格裁剪研究段 universe：
//   - 仅保留存在终审前行情或终审前 PIT 事件的标的（绝不凭终审后才加入当前成员表的旧上市标的放行）；
//   - 若标的在终审前已有行情或事件、但在终审起点后退市又重新上市（导致属性 listed_at >= finalFromMS），
//     保留该行并将 listed_at 改用终审前最早证据（行情首根 / PIT 首次 active 较早者），避免与 bars/tradable 不一致或泄漏未来重上市；
//   - 若 delisted_at >= finalFromMS，将其置空（nil）；
//   - first_bar_start 替换为研究段内的首根行情时刻（严格 < finalFromMS）。
func ClipUniverseForResearch(
	rows []UniverseRow,
	finalFromMS int64,
	researchBarFirst map[MarketSubject]int64,
	researchTagsPIT []TagPITRow,
	tagMarkets map[string]string,
) []UniverseRow {
	pitPresent := make(map[MarketSubject]bool)
	pitActiveEarliest := make(map[MarketSubject]int64)
	for _, ev := range researchTagsPIT {
		if ev.EffectiveAt >= finalFromMS || ev.SubjectID == "" {
			continue
		}
		market := strings.TrimSpace(tagMarkets[ev.TagID])
		if market == "" {
			continue
		}
		k := MarketSubject{Market: market, SubjectID: ev.SubjectID}
		pitPresent[k] = true
		if ev.EventType == "active" && ev.TradingStatus != "delisted" {
			if prev, ok := pitActiveEarliest[k]; !ok || ev.EffectiveAt < prev {
				pitActiveEarliest[k] = ev.EffectiveAt
			}
		}
	}
	out := make([]UniverseRow, 0, len(rows))
	for _, row := range rows {
		key := MarketSubject{Market: row.Market, SubjectID: row.SubjectID}
		barFirst, hasBar := researchBarFirst[key]
		hasPIT := pitPresent[key]
		if !hasBar && !hasPIT {
			continue
		}
		copied := UniverseRow{
			SubjectID: row.SubjectID,
			Market:    row.Market,
		}
		var bestListed *int64
		consider := func(ms int64) {
			if ms >= finalFromMS {
				return
			}
			if bestListed == nil || ms < *bestListed {
				v := ms
				bestListed = &v
			}
		}
		if row.ListedAt != nil {
			consider(*row.ListedAt)
		}
		if hasBar {
			consider(barFirst)
		}
		if pitFirst, ok := pitActiveEarliest[key]; ok {
			consider(pitFirst)
		}
		copied.ListedAt = bestListed
		if row.DelistedAt != nil && *row.DelistedAt < finalFromMS {
			v := *row.DelistedAt
			copied.DelistedAt = &v
		}
		if hasBar {
			v := barFirst
			copied.FirstBarStart = &v
		}
		if row.LotSize != nil && *row.LotSize > 0 {
			v := *row.LotSize
			copied.LotSize = &v
		}
		out = append(out, copied)
	}
	return out
}
