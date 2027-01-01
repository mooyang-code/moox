package frame

import (
	"context"
	"fmt"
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

// BuildSets 划分一期的标的集合：
// U = 事件名单 ∩ 活跃标的（事件没有名单时为全部活跃标的）；
// E(r) = 规则级 universe（含解析期改写后的 pool 简写）或策略级 universe 过滤后的 U。
// 年龄剔除 G(r) 由 ApplyAge 另行计算，以便实时装配先读当期行、再用同一修订号执行年龄探针。
// barEnd 透传给 members 用于 point-in-time 标签成员查询。
func BuildSets(ctx context.Context, members Membership, strategy dsl.Strategy, barEnd time.Time, subjects []Subject, eventUniverse []string) (Sets, error) {
	sets := Sets{Expected: map[string][]string{}, AgedOut: map[string][]string{}, Subjects: map[string]Subject{}}
	active := make(map[string]Subject, len(subjects))
	for _, subject := range subjects {
		if !subject.Active || subject.SubjectID == "" {
			continue
		}
		active[subject.SubjectID] = subject
	}
	universe := make(map[string]Subject)
	// nil 表示事件没有携带名单；非 nil 的空名单表示本期没有标的（回放中没有任何行的周期）。
	if eventUniverse == nil {
		sets.Notes = append(sets.Notes, "事件未携带标的名单，基础集合取数据集全部活跃标的")
		universe = active
	} else {
		for _, id := range eventUniverse {
			if subject, ok := active[id]; ok {
				universe[id] = subject
			}
		}
	}
	for id, subject := range universe {
		sets.Universe = append(sets.Universe, id)
		sets.Subjects[id] = subject
	}
	sort.Strings(sets.Universe)
	tagCache := make(map[string]map[string]struct{})
	membersOf := func(tags []string) (map[string]struct{}, error) {
		union := make(map[string]struct{})
		for _, tag := range tags {
			if _, ok := tagCache[tag]; !ok {
				if members == nil {
					return nil, fmt.Errorf("策略引用了标签 %s，但没有标签查询能力", tag)
				}
				ids, err := members(ctx, barEnd, tag)
				if err != nil {
					return nil, fmt.Errorf("读取标签 %s 的成员：%w", tag, err)
				}
				set := make(map[string]struct{}, len(ids))
				for _, id := range ids {
					set[id] = struct{}{}
				}
				tagCache[tag] = set
			}
			for id := range tagCache[tag] {
				union[id] = struct{}{}
			}
		}
		return union, nil
	}
	inSet := func(subject Subject, set map[string]struct{}) bool {
		_, ok := set[subject.SubjectID]
		return ok
	}
	listed := func(ids []string) map[string]struct{} {
		set := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			set[strings.TrimSpace(id)] = struct{}{}
		}
		return set
	}
	// filtered 返回 universe 过滤后的集合：白名单 = tags 成员 ∪ include，两者都为空时不设白名单（全部 U）；再去掉 exclude_tags 与 exclude。
	filtered := func(u dsl.Universe) ([]string, error) {
		var whitelist map[string]struct{}
		if len(u.Tags) > 0 || len(u.Include) > 0 {
			tagged, err := membersOf(u.Tags)
			if err != nil {
				return nil, err
			}
			whitelist = tagged
			for id := range listed(u.Include) {
				whitelist[id] = struct{}{}
			}
		}
		excludedTags, err := membersOf(u.ExcludeTags)
		if err != nil {
			return nil, err
		}
		exclude := listed(u.Exclude)
		var out []string
		for _, subject := range universe {
			if whitelist != nil && !inSet(subject, whitelist) {
				continue
			}
			if inSet(subject, excludedTags) || inSet(subject, exclude) {
				continue
			}
			out = append(out, subject.SubjectID)
		}
		sort.Strings(out)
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
		sort.Strings(expected)
		sets.Expected[rule.ID] = append([]string(nil), expected...)
	}
	return sets, nil
}
