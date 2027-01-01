package frame

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// Membership 按时刻（barEnd）与标签查询成员；实时查询忽略 barEnd 取当前标签成员，
// 离线快照按 barEnd 做 point-in-time 历史还原。
type Membership func(ctx context.Context, barEnd time.Time, tagID string) ([]string, error)

// Sets 是一期的标的集合划分：基础集合 U、各规则的预期集合与年龄剔除集合。
type Sets struct {
	Universe []string
	Expected map[string][]string
	AgedOut  map[string][]string
	// AgedOutReasons 是 AgedOut 里不按 min_age_bars 剔除的标的的明细原因（见 engine.Frame.AgedOutReasons）。
	AgedOutReasons map[string]map[string]string
	Subjects       map[string]Subject
	// Notes 记录装配过程中的说明（例如事件未携带名单）。
	Notes []string
}

// Instruments 返回 ∪E(r) 中未被年龄剔除的标的（排序）。
func (s Sets) Instruments() []string {
	if len(s.Expected) == 0 {
		return nil
	}
	if len(s.Universe) == 0 {
		aged := make(map[string]struct{})
		for _, ids := range s.AgedOut {
			for _, id := range ids {
				aged[id] = struct{}{}
			}
		}
		set := make(map[string]struct{})
		for _, ids := range s.Expected {
			for _, id := range ids {
				if _, out := aged[id]; !out {
					set[id] = struct{}{}
				}
			}
		}
		return sortedKeys(set)
	}
	idxByID := make(map[string]int, len(s.Universe))
	for i, id := range s.Universe {
		idxByID[id] = i
	}
	words := (len(s.Universe) + 63) >> 6
	agedBits := make([]uint64, words)
	for _, ids := range s.AgedOut {
		for _, id := range ids {
			if idx, ok := idxByID[id]; ok {
				agedBits[idx>>6] |= 1 << (uint(idx) & 63)
			}
		}
	}
	inBits := make([]uint64, words)
	var extra map[string]struct{}
	for _, ids := range s.Expected {
		for _, id := range ids {
			if idx, ok := idxByID[id]; ok {
				if agedBits[idx>>6]&(1<<(uint(idx)&63)) == 0 {
					inBits[idx>>6] |= 1 << (uint(idx) & 63)
				}
				continue
			}
			// 兜底：若调用方手工构造了不在 Universe 里的 Expected 项
			if extra == nil {
				extra = make(map[string]struct{})
			}
			extra[id] = struct{}{}
		}
	}
	if len(extra) > 0 {
		for _, ids := range s.AgedOut {
			for _, id := range ids {
				delete(extra, id)
			}
		}
	}
	out := make([]string, 0, len(s.Universe))
	for i, id := range s.Universe {
		if inBits[i>>6]&(1<<(uint(i)&63)) != 0 {
			out = append(out, id)
		}
	}
	if len(extra) > 0 {
		for id := range extra {
			out = append(out, id)
		}
		sort.Strings(out)
	} else if !slices.IsSorted(out) {
		sort.Strings(out)
	}
	return out
}

// BuildSets 划分一期的标的集合：
// U = 事件名单 ∩ 活跃标的（事件没有名单时为全部活跃标的）；
// E(r) = 规则级 universe（含解析期改写后的 pool 简写）或策略级 universe 过滤后的 U。
// 年龄剔除 G(r) 由 ApplyAge 另行计算，以便实时装配先读当期行、再用同一修订号执行年龄探针。
// barEnd 透传给 members 用于 point-in-time 标签成员查询。
// 内部基于排序后基础集合 U 的稠密下标与 []uint64 位图完成白名单/黑名单/标签求交，避免逐规则重复构 map 与排序。
func BuildSets(ctx context.Context, members Membership, strategy dsl.Strategy, barEnd time.Time, subjects []Subject, eventUniverse []string) (Sets, error) {
	sets := Sets{
		Expected: make(map[string][]string, len(strategy.Rules)),
		AgedOut:  make(map[string][]string, len(strategy.Rules)),
		Subjects: make(map[string]Subject, len(subjects)),
	}
	active := make(map[string]Subject, len(subjects))
	for _, subject := range subjects {
		if !subject.Active || subject.SubjectID == "" {
			continue
		}
		active[subject.SubjectID] = subject
	}
	// nil 表示事件没有携带名单；非 nil 的空名单表示本期没有标的（回放中没有任何行的周期）。
	if eventUniverse == nil {
		sets.Notes = append(sets.Notes, "事件未携带标的名单，基础集合取数据集全部活跃标的")
		sets.Universe = make([]string, 0, len(active))
		for id, subject := range active {
			sets.Universe = append(sets.Universe, id)
			sets.Subjects[id] = subject
		}
	} else {
		sets.Universe = make([]string, 0, min(len(eventUniverse), len(active)))
		for _, id := range eventUniverse {
			if subject, ok := active[id]; ok {
				if _, seen := sets.Subjects[id]; !seen {
					sets.Subjects[id] = subject
					sets.Universe = append(sets.Universe, id)
				}
			}
		}
	}
	sort.Strings(sets.Universe)

	numU := len(sets.Universe)
	words := (numU + 63) >> 6
	uIdx := make(map[string]int, numU)
	for i, id := range sets.Universe {
		uIdx[id] = i
	}

	tagCache := make(map[string][]uint64)
	tagBitsOf := func(tags []string) ([]uint64, error) {
		if len(tags) == 0 {
			return nil, nil
		}
		union := make([]uint64, words)
		for _, tag := range tags {
			bits, cached := tagCache[tag]
			if !cached {
				if members == nil {
					return nil, fmt.Errorf("策略引用了标签 %s，但没有标签查询能力", tag)
				}
				ids, err := members(ctx, barEnd, tag)
				if err != nil {
					return nil, fmt.Errorf("读取标签 %s 的成员：%w", tag, err)
				}
				bits = make([]uint64, words)
				for _, id := range ids {
					if idx, ok := uIdx[id]; ok {
						bits[idx>>6] |= 1 << (uint(idx) & 63)
					}
				}
				tagCache[tag] = bits
			}
			for w := 0; w < words; w++ {
				union[w] |= bits[w]
			}
		}
		return union, nil
	}

	// filtered 返回 universe 过滤后的有序切片（因按 U 稠密下标扫描，天然按字典序排列）。
	filtered := func(u dsl.Universe) ([]string, error) {
		var whiteBits []uint64
		if len(u.Tags) > 0 || len(u.Include) > 0 {
			tagged, err := tagBitsOf(u.Tags)
			if err != nil {
				return nil, err
			}
			whiteBits = tagged
			if whiteBits == nil {
				whiteBits = make([]uint64, words)
			}
			for _, raw := range u.Include {
				if idx, ok := uIdx[strings.TrimSpace(raw)]; ok {
					whiteBits[idx>>6] |= 1 << (uint(idx) & 63)
				}
			}
		}
		exclBits, err := tagBitsOf(u.ExcludeTags)
		if err != nil {
			return nil, err
		}
		if len(u.Exclude) > 0 {
			if exclBits == nil {
				exclBits = make([]uint64, words)
			}
			for _, raw := range u.Exclude {
				if idx, ok := uIdx[strings.TrimSpace(raw)]; ok {
					exclBits[idx>>6] |= 1 << (uint(idx) & 63)
				}
			}
		}
		var out []string
		for i, id := range sets.Universe {
			w := i >> 6
			mask := uint64(1) << (uint(i) & 63)
			if whiteBits != nil && whiteBits[w]&mask == 0 {
				continue
			}
			if exclBits != nil && exclBits[w]&mask != 0 {
				continue
			}
			out = append(out, id)
		}
		return out, nil
	}

	// 策略级 universe 的默认集合只算一次，给没有改写标的范围的规则共用；改写了标签或黑白名单的规则按合并后的 universe 各算一份。
	var defaultExpected []string
	defaultComputed := false
	computeDefault := func() ([]string, error) {
		if defaultComputed {
			return defaultExpected, nil
		}
		defaultComputed = true
		var err error
		defaultExpected, err = filtered(strategy.Universe)
		return defaultExpected, err
	}
	for _, rule := range strategy.Rules {
		var expected []string
		var err error
		if rule.Universe.OverridesMembers() {
			expected, err = filtered(strategy.RuleUniverse(rule))
		} else {
			expected, err = computeDefault()
		}
		if err != nil {
			return Sets{}, err
		}
		sets.Expected[rule.ID] = append([]string(nil), expected...)
	}
	return sets, nil
}
