package frame

import (
	"context"
	"fmt"

	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// Presence 记录每个标的在哪些 bar（按日历序号）有行，用于回放与离线仿真中的年龄判定。
// 判定与实时探针一致：目标是 T − (N−1) 根，向前容忍两根，三根中任一有行即满足。
type Presence struct {
	indexes map[string]map[int64]struct{}
	cache   map[int64]int64
	// passed 是已通过年龄判定的标的，按判定根数 N 分开（与实时的年龄通过记录按 N 保存一致）：通过后不再因之后窗口缺口被重新剔除。
	passed map[int]map[string]struct{}
	// resolved 只用来在报错里说明年龄判定来自哪个字段。
	resolved Resolved
}

// NewPresence 构造 3-bar 容忍年龄探针。passed 非空时共用调用方持有的跨段已通过集合。
func NewPresence(resolved Resolved, passed map[int]map[string]struct{}) *Presence {
	if passed == nil {
		passed = make(map[int]map[string]struct{})
	}
	return &Presence{
		indexes:  make(map[string]map[int64]struct{}),
		cache:    make(map[int64]int64),
		passed:   passed,
		resolved: resolved,
	}
}

// Passed 返回各年龄档位已通过判定的标的集合。
func (p *Presence) Passed() map[int]map[string]struct{} { return p.passed }

// PassedFor 返回已通过 n 根判定的标的集合（没有时建一个）。
func (p *Presence) PassedFor(n int) map[string]struct{} {
	if p.passed[n] == nil {
		p.passed[n] = make(map[string]struct{})
	}
	return p.passed[n]
}

// AddIndex 直接登记标的在指定日历序号有行（供离线快照与测试使用）。
func (p *Presence) AddIndex(subjectID string, barIndex int64) {
	if subjectID == "" {
		return
	}
	if p.indexes[subjectID] == nil {
		p.indexes[subjectID] = make(map[int64]struct{})
	}
	p.indexes[subjectID][barIndex] = struct{}{}
}

// Add 登记一段读取到的行。不在日历上的行（例如 A 股节假日误写的一行）不能作为年龄依据，跳过而不是让整个回放失败。
func (p *Presence) Add(resolved Resolved, rows RangeRows) {
	for unix, bySubject := range rows.Bars {
		index, ok := p.cache[unix]
		if !ok {
			onCalendar := false
			for _, row := range bySubject {
				boundary, err := period.FromStorageStart(resolved.Calendar, resolved.Bar, row.DataTime)
				onCalendar = err == nil
				index = boundary.BarIndex
				break
			}
			if !onCalendar {
				continue
			}
			p.cache[unix] = index
		}
		for subjectID := range bySubject {
			if p.indexes[subjectID] == nil {
				p.indexes[subjectID] = make(map[int64]struct{})
			}
			p.indexes[subjectID][index] = struct{}{}
		}
	}
}

// Probe 返回本期判定 n 根年龄的探针。
func (p *Presence) Probe(n int, bar period.PeriodBoundaries) AgeProbe {
	return func(_ context.Context, instruments []string) (map[string]struct{}, error) {
		passed := p.PassedFor(n)
		wanted := make(map[string]struct{}, len(instruments))
		for _, id := range instruments {
			wanted[id] = struct{}{}
		}
		target := bar.BarIndex - int64(n-1)
		inWindow := func(indexes map[int64]struct{}) bool {
			for offset := int64(0); offset <= 2; offset++ {
				if _, ok := indexes[target-offset]; ok {
					return true
				}
			}
			return false
		}
		satisfied := make(map[string]struct{}, len(instruments))
		for id := range wanted {
			if _, ok := passed[id]; ok {
				satisfied[id] = struct{}{}
			}
		}
		anyRows := false
		for subjectID, indexes := range p.indexes {
			if !inWindow(indexes) {
				continue
			}
			anyRows = true
			// 与实时一致：只有本期的候选通过判定才记入已通过集合；不在候选里的标的之后重新出现时仍要重新判定。
			if _, ok := wanted[subjectID]; ok {
				satisfied[subjectID] = struct{}{}
				passed[subjectID] = struct{}{}
			}
		}
		// 与实时一致：已证明年龄的标的放行；其余全部不满足且窗口内整个数据集没有数据时，才是历史缺口。
		if len(instruments) > 0 && len(satisfied) == 0 && !anyRows {
			return nil, &SkipError{
				Reason: SkipHistoryInsufficient,
				Detail: fmt.Sprintf("%s 的探针窗口内整个数据集都没有数据（历史缺口），无法判断上市时间", p.resolved.AgeLabel(n)),
			}
		}
		return satisfied, nil
	}
}
