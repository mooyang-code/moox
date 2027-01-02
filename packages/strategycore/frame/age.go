package frame

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/marketcalendar"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// AgeRule 是一条规则的年龄要求：MinBars 是下限（没通过 N 根的判定即剔除），MaxBars 是上限（通过了 N 根的判定即剔除，
// 只保留新标的），AllMarkets 为真时要求在实例绑定的全部市场上都通过（age_markets: all），否则任一市场通过即算通过。
// Market 是规则级市场：写了时（age_markets 为 each）只看这个市场的判定结果，年龄按规则所用的市场划分。
type AgeRule struct {
	MinBars    int    `json:"min_bars,omitempty"`
	MaxBars    int    `json:"max_bars,omitempty"`
	AllMarkets bool   `json:"all_markets,omitempty"`
	Market     string `json:"market,omitempty"`
}

// RuleAges 返回各规则的年龄要求；所有规则都只按策略级 min_age_bars、按下单市场判断、也没有规则级市场时返回 nil。
func RuleAges(strategy dsl.Strategy) map[string]AgeRule {
	if !strategy.HasRuleAges() && !strategy.HasRuleMarket() {
		return nil
	}
	ages := make(map[string]AgeRule, len(strategy.Rules))
	for _, rule := range strategy.Rules {
		universe := strategy.RuleUniverse(rule)
		ages[rule.ID] = AgeRule{
			MinBars:    universe.MinAgeBars,
			MaxBars:    universe.MaxAgeBars,
			AllMarkets: universe.AllMarkets(),
			Market:     rule.Market,
		}
	}
	return ages
}

// AgeProbe 返回满足年龄要求的标的集合（有历史行即满足）；失败返回基础设施错误或 *SkipError。
type AgeProbe func(ctx context.Context, instruments []string) (map[string]struct{}, error)

// AgePassed 是一期的年龄判定结果：N → 市场 → 通过 N 根判定的标的。只含实际判定过的市场（不可用的市场不出现）。
type AgePassed map[int]map[string]map[string]struct{}

// MarketAgeProbe 判定一组标的在各市场是否通过 n 根的年龄判定，返回 市场 → 通过的标的。
type MarketAgeProbe func(ctx context.Context, n int, instruments []string) (map[string]map[string]struct{}, error)

// AgeListed 是实例绑定的每个市场本期列出的标的（市场 → 标的）：键是全部绑定市场，本期不可用的市场也在内。
type AgeListed map[string]map[string]struct{}

// AgeWindow 返回年龄探针的读取窗口：目标是 T − (N−1) 根，向前容忍两根，即 [T−(N+1), T−(N−1)] 三根 bar 的 bar_start。
func AgeWindow(calendar, bar string, barStart time.Time, minAgeBars int) (time.Time, time.Time, error) {
	from, err := period.HistoryStart(calendar, bar, barStart, minAgeBars+2)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	target, err := period.HistoryStart(calendar, bar, barStart, minAgeBars)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return from, target.Add(time.Nanosecond), nil
}

// AgeWindowSpan 是一段年龄判定要读的历史区间 [From, To)（bar_start）。
type AgeWindowSpan struct {
	From, To time.Time
}

// AgeWindows 返回一段 bar 年龄判定要读的区间：每个需要判定的 N 各一个窄窗口 [首根 − (N+1), 末根 − (N−1)]，重叠或相接的合并。
// 不能取 [首根 − (N最大+1), 末根 − (N最小−1)] 一整段：N 相差很大时（例如 24 与 8760）中间几千根都用不到，却全部读进内存。
func AgeWindows(resolved Resolved, segment []period.PeriodBoundaries) ([]AgeWindowSpan, error) {
	if len(segment) == 0 {
		return nil, nil
	}
	var windows []AgeWindowSpan
	for _, n := range resolved.AgeLevels() {
		from, err := period.HistoryStart(resolved.Calendar, resolved.Bar, segment[0].StorageStart, n+2)
		if errors.Is(err, marketcalendar.ErrNoPreviousTradingDay) {
			// A 股内嵌日历起点附近没有目标根之前的两根容忍窗口，从目标根读起。
			from, err = period.HistoryStart(resolved.Calendar, resolved.Bar, segment[0].StorageStart, n)
		}
		if err != nil {
			return nil, err
		}
		to, err := period.HistoryStart(resolved.Calendar, resolved.Bar, segment[len(segment)-1].StorageStart, n)
		if err != nil {
			return nil, err
		}
		windows = append(windows, AgeWindowSpan{From: from, To: to.Add(time.Nanosecond)})
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i].From.Before(windows[j].From) })
	merged := make([]AgeWindowSpan, 0, len(windows))
	for _, window := range windows {
		if last := len(merged) - 1; last >= 0 && !window.From.After(merged[last].To) {
			if window.To.After(merged[last].To) {
				merged[last].To = window.To
			}
			continue
		}
		merged = append(merged, window)
	}
	return merged, nil
}

// ApplyAge 用年龄探针计算各规则的 G(r)：对每个需要的 N 判定一次 ∪E(r)，再按规则的上下限与 age_markets 取剔除集合（见 ApplyAgePassed）。
// 返回各 N 的判定结果，供按市场剔除行与重算使用。
func (s *Sets) ApplyAge(ctx context.Context, resolved Resolved, listed AgeListed, probe MarketAgeProbe) (AgePassed, error) {
	levels := resolved.AgeLevels()
	if len(levels) == 0 {
		return AgePassed{}, nil
	}
	if probe == nil {
		return nil, fmt.Errorf("策略设置了年龄要求（min_age_bars 或 max_age_bars），但没有年龄探针")
	}
	instruments := s.Instruments()
	passed := make(AgePassed, len(levels))
	for _, n := range levels {
		got, err := probe(ctx, n, instruments)
		if err != nil {
			return nil, err
		}
		passed[n] = got
	}
	s.ApplyAgePassed(resolved, listed, passed)
	return passed, nil
}

// ApplyAgePassed 按已有的判定结果计算各规则的 G(r) 与其中因超过年龄上限剔除的部分。一个市场“判定过”指它在 passed[N] 里出现
// （本期可用、做了探针）；本期不可用的市场没有判定结果。
//   - age_markets: each（默认）：min_age_bars 在任一判定过的市场通过即算通过（现状）；规则写了规则级市场时只看这个市场。max_age_bars 在任一判定过的市场通过 N 即不是新标的；
//     标的列在某个本期不可用的市场里时，无法确认它在那里是不是老标的，按保守口径算作不是新标的、剔除。
//   - age_markets: all：标的必须在每个绑定市场都列出、且这些市场本期都判定过，否则 min_age_bars 与 max_age_bars 都不通过、剔除；
//     满足时年龄按最晚出现的市场算：min 要求每个市场都通过，max 在每个市场都通过 N 时才不是新标的。
func (s *Sets) ApplyAgePassed(resolved Resolved, listed AgeListed, passed AgePassed) {
	if s.AgedOutReasons == nil {
		s.AgedOutReasons = map[string]map[string]string{}
	}
	// 为所有涉及标的建立连续下标，并预构建各市场与各 (N, market) 的位图，避免内层多重 map 查找。
	idToIdx := make(map[string]int, len(s.Universe))
	for _, ids := range s.Expected {
		for _, id := range ids {
			if _, ok := idToIdx[id]; !ok {
				idToIdx[id] = len(idToIdx)
			}
		}
	}
	numIDs := len(idToIdx)
	words := (numIDs + 63) >> 6

	markets := sortedKeys(listed)
	// 同时收录 passed 中可能出现而 listed 未出现的市场（测试手工构造时兜底）
	mktIndex := make(map[string]int, len(markets))
	for i, m := range markets {
		mktIndex[m] = i
	}
	for _, byMkt := range passed {
		for m := range byMkt {
			if _, ok := mktIndex[m]; !ok {
				mktIndex[m] = len(markets)
				markets = append(markets, m)
			}
		}
	}
	numListed := len(listed)
	listedBits := make([][]uint64, len(markets))
	for m, ids := range listed {
		mi := mktIndex[m]
		bs := make([]uint64, words)
		for id := range ids {
			if idx, ok := idToIdx[id]; ok {
				bs[idx>>6] |= 1 << (uint(idx) & 63)
			}
		}
		listedBits[mi] = bs
	}

	type levelBitsets struct {
		judged []bool
		bits   [][]uint64 // [mktIdx] -> bitset
	}
	levelPassed := make(map[int]levelBitsets, len(passed))
	for n, byMkt := range passed {
		lb := levelBitsets{
			judged: make([]bool, len(markets)),
			bits:   make([][]uint64, len(markets)),
		}
		for m, ids := range byMkt {
			mi := mktIndex[m]
			lb.judged[mi] = true
			bs := make([]uint64, words)
			for id := range ids {
				if idx, ok := idToIdx[id]; ok {
					bs[idx>>6] |= 1 << (uint(idx) & 63)
				}
			}
			lb.bits[mi] = bs
		}
		levelPassed[n] = lb
	}

	hasBitAt := func(bs []uint64, idx int) bool {
		return bs != nil && bs[idx>>6]&(1<<(uint(idx)&63)) != 0
	}

	for ruleID, expected := range s.Expected {
		rule := resolved.AgeRuleOf(ruleID)
		if rule.MinBars <= 0 && rule.MaxBars <= 0 {
			continue
		}
		minLB := levelPassed[rule.MinBars]
		maxLB := levelPassed[rule.MaxBars]

		// 规则级市场范围下标（-1 表示全部市场）
		scopeIdx := -1
		if rule.Market != "" {
			if mi, ok := mktIndex[rule.Market]; ok {
				scopeIdx = mi
			} else {
				scopeIdx = -2 // 指定市场不在任何集合中
			}
		}

		// 对于 all_markets：先检查全部 listed 市场在需要的每个 N 上是否都已判定过。
		allListedJudged := numListed > 0
		if rule.AllMarkets && allListedJudged {
			for mi := 0; mi < numListed; mi++ {
				if rule.MinBars > 0 && (len(minLB.judged) == 0 || !minLB.judged[mi]) {
					allListedJudged = false
					break
				}
				if rule.MaxBars > 0 && (len(maxLB.judged) == 0 || !maxLB.judged[mi]) {
					allListedJudged = false
					break
				}
			}
		}

		passAny := func(lb levelBitsets, idx int) bool {
			if len(lb.bits) == 0 {
				return false
			}
			if scopeIdx == -2 {
				return false
			}
			if scopeIdx >= 0 {
				return hasBitAt(lb.bits[scopeIdx], idx)
			}
			for _, bs := range lb.bits {
				if hasBitAt(bs, idx) {
					return true
				}
			}
			return false
		}
		passAll := func(lb levelBitsets, idx int) bool {
			if numListed == 0 || len(lb.bits) == 0 {
				return false
			}
			for mi := 0; mi < numListed; mi++ {
				if !hasBitAt(lb.bits[mi], idx) {
					return false
				}
			}
			return true
		}
		listedEverywhere := func(idx int) bool {
			if !allListedJudged {
				return false
			}
			for mi := 0; mi < numListed; mi++ {
				if !hasBitAt(listedBits[mi], idx) {
					return false
				}
			}
			return true
		}
		unknownMax := func(idx int) bool {
			if scopeIdx == -2 {
				return false
			}
			if scopeIdx >= 0 {
				return scopeIdx < numListed && hasBitAt(listedBits[scopeIdx], idx) && (len(maxLB.judged) == 0 || !maxLB.judged[scopeIdx])
			}
			for mi := 0; mi < numListed; mi++ {
				if hasBitAt(listedBits[mi], idx) && (len(maxLB.judged) == 0 || !maxLB.judged[mi]) {
					return true
				}
			}
			return false
		}

		var out []string
		var reasons map[string]string
		for _, id := range expected {
			idx := idToIdx[id]
			if rule.AllMarkets {
				switch {
				case !listedEverywhere(idx):
					out = append(out, id)
					if reasons == nil {
						reasons = map[string]string{}
					}
					reasons[id] = engine.ReasonAgeMarkets
				case rule.MaxBars > 0 && passAll(maxLB, idx):
					out = append(out, id)
					if reasons == nil {
						reasons = map[string]string{}
					}
					reasons[id] = engine.ReasonAgedOutMax
				case rule.MinBars > 0 && !passAll(minLB, idx):
					out = append(out, id)
				}
				continue
			}
			switch {
			case rule.MaxBars > 0 && (passAny(maxLB, idx) || unknownMax(idx)):
				out = append(out, id)
				if reasons == nil {
					reasons = map[string]string{}
				}
				reasons[id] = engine.ReasonAgedOutMax
			case rule.MinBars > 0 && !passAny(minLB, idx):
				out = append(out, id)
			}
		}
		s.AgedOut[ruleID] = out
		if len(reasons) > 0 {
			s.AgedOutReasons[ruleID] = reasons
		} else {
			delete(s.AgedOutReasons, ruleID)
		}
	}
}
