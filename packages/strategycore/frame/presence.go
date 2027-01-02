package frame

import (
	"context"
	"fmt"

	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// Presence 记录每个标的在哪些 bar（按日历序号）有行，用于回放与离线仿真中的年龄判定。
// 判定与实时探针一致：目标是 T − (N−1) 根，向前容忍两根，三根中任一有行即满足。
// 内部采用连续标的下标 + 64-bar 页位图（page = barIndex >> 6），兼顾任意跨度与 O(1) 探针窗口查询。
type Presence struct {
	bySubject map[string]uint32
	subjects  []string
	pages     []map[int64]uint64 // pages[symIdx][barIndex>>6] 的 bit (barIndex&63)
	anyPages  map[int64]uint64   // 全标的并集页位图，O(1) 判断窗口内整个数据集是否有任意行
	cache     map[int64]int64
	// passed 是已通过年龄判定的标的，按判定根数 N 分开（与实时的年龄通过记录按 N 保存一致）：通过后不再因之后窗口缺口被重新剔除。
	passed map[int]map[string]struct{}
	// resolved 只用来在报错里说明年龄判定来自哪个字段。
	resolved Resolved
	// readOnly 为 true 表示该实例由 Fork 产生并与父实例共享页位图，禁止再调用 Add / AddIndex 修改页位图。
	readOnly bool
}

// NewPresence 构造 3-bar 容忍年龄探针。passed 非空时共用调用方持有的跨段已通过集合。
func NewPresence(resolved Resolved, passed map[int]map[string]struct{}) *Presence {
	if passed == nil {
		passed = make(map[int]map[string]struct{})
	}
	return &Presence{
		bySubject: make(map[string]uint32),
		anyPages:  make(map[int64]uint64),
		cache:     make(map[int64]int64),
		passed:    passed,
		resolved:  resolved,
	}
}

// Passed 返回各年龄档位已通过判定的标的集合。
func (p *Presence) Passed() map[int]map[string]struct{} { return p.passed }

// Fork 返回共享只读页位图但拥有独立已通过集合（passed）的轻量副本，
// 供并发或多轮独立仿真安全复用同一份只读历史年龄索引，不拷贝页位图，且完整保留既有 passed 种子。
// 副本的页位图为只读视图，禁止对副本调用 Add / AddIndex。
func (p *Presence) Fork() *Presence {
	if p == nil {
		return nil
	}
	passed := make(map[int]map[string]struct{}, len(p.passed))
	for n, set := range p.passed {
		if set == nil {
			continue
		}
		cp := make(map[string]struct{}, len(set))
		for id := range set {
			cp[id] = struct{}{}
		}
		passed[n] = cp
	}
	return &Presence{
		bySubject: p.bySubject,
		subjects:  p.subjects,
		pages:     p.pages,
		anyPages:  p.anyPages,
		resolved:  p.resolved,
		passed:    passed,
		readOnly:  true,
	}
}

// ForkWithResolved 返回共享只读页位图、拥有独立 passed 集合且绑定指定 Resolved 元数据的轻量副本，
// 允许同一数据集时间网格的只读页位图跨不同年龄阈值策略安全共享复用。
func (p *Presence) ForkWithResolved(r Resolved) *Presence {
	if p == nil {
		return nil
	}
	cp := p.Fork()
	cp.resolved = r
	return cp
}

// PassedFor 返回已通过 n 根判定的标的集合（没有时建一个）。
func (p *Presence) PassedFor(n int) map[string]struct{} {
	if p.passed[n] == nil {
		p.passed[n] = make(map[string]struct{})
	}
	return p.passed[n]
}

func (p *Presence) intern(subjectID string) uint32 {
	if idx, ok := p.bySubject[subjectID]; ok {
		return idx
	}
	idx := uint32(len(p.subjects))
	p.bySubject[subjectID] = idx
	p.subjects = append(p.subjects, subjectID)
	p.pages = append(p.pages, make(map[int64]uint64, 4))
	return idx
}

func pageBit(barIndex int64) (page int64, bit uint64) {
	return barIndex >> 6, uint64(1) << uint(barIndex&63)
}

func hasInWindow(pages map[int64]uint64, target int64) bool {
	if len(pages) == 0 {
		return false
	}
	for offset := int64(0); offset <= 2; offset++ {
		pg, bit := pageBit(target - offset)
		if pages[pg]&bit != 0 {
			return true
		}
	}
	return false
}

// AddIndex 直接登记标的在指定日历序号有行（供离线快照与测试使用）。
func (p *Presence) AddIndex(subjectID string, barIndex int64) {
	if p.readOnly {
		panic("frame.Presence: 只读 Fork 副本禁止调用 AddIndex")
	}
	if subjectID == "" {
		return
	}
	sym := p.intern(subjectID)
	pg, bit := pageBit(barIndex)
	p.pages[sym][pg] |= bit
	p.anyPages[pg] |= bit
}

// InternSubject 预登记标的并返回内部连续下标（空串返回 0, false），供批量列式构建免去逐行字符串哈希查找。
func (p *Presence) InternSubject(subjectID string) (uint32, bool) {
	if p.readOnly {
		panic("frame.Presence: 只读 Fork 副本禁止调用 InternSubject")
	}
	if subjectID == "" {
		return 0, false
	}
	return p.intern(subjectID), true
}

// AddBarPresence 按预登记的槽位下标切片批量登记单根 barIndex 上的真实行存在位图。
func (p *Presence) AddBarPresence(barIndex int64, slotSyms []uint32, slotValid []bool, realPresent []bool) {
	if p.readOnly {
		panic("frame.Presence: 只读 Fork 副本禁止调用 AddBarPresence")
	}
	pg, bit := pageBit(barIndex)
	any := false
	n := min(len(slotSyms), len(realPresent))
	for i := 0; i < n; i++ {
		if !realPresent[i] || (slotValid != nil && !slotValid[i]) {
			continue
		}
		p.pages[slotSyms[i]][pg] |= bit
		any = true
	}
	if any {
		p.anyPages[pg] |= bit
	}
}

// EstimateBytes 估算当前 Presence 页位图与索引占用的堆字节数（供缓存池预算统计使用）。
func (p *Presence) EstimateBytes() int64 {
	if p == nil {
		return 0
	}
	total := int64(256 + len(p.subjects)*48 + len(p.anyPages)*24)
	for _, pm := range p.pages {
		total += 48 + int64(len(pm))*24
	}
	return total
}

// Add 登记一段读取到的行。不在日历上的行（例如 A 股节假日误写的一行）不能作为年龄依据，跳过而不是让整个回放失败。
func (p *Presence) Add(resolved Resolved, rows RangeRows) {
	if p.readOnly {
		panic("frame.Presence: 只读 Fork 副本禁止调用 Add")
	}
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
		pg, bit := pageBit(index)
		if len(bySubject) > 0 {
			p.anyPages[pg] |= bit
		}
		for subjectID := range bySubject {
			if subjectID == "" {
				continue
			}
			sym := p.intern(subjectID)
			p.pages[sym][pg] |= bit
		}
	}
}

// Probe 返回本期判定 n 根年龄的探针。
func (p *Presence) Probe(n int, bar period.PeriodBoundaries) AgeProbe {
	return func(_ context.Context, instruments []string) (map[string]struct{}, error) {
		passed := p.PassedFor(n)
		target := bar.BarIndex - int64(n-1)
		anyRows := hasInWindow(p.anyPages, target)

		satisfied := make(map[string]struct{}, len(instruments))
		for _, id := range instruments {
			if _, ok := passed[id]; ok {
				satisfied[id] = struct{}{}
				continue
			}
			if !anyRows {
				continue
			}
			if sym, ok := p.bySubject[id]; ok && hasInWindow(p.pages[sym], target) {
				satisfied[id] = struct{}{}
				passed[id] = struct{}{}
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

// SeedKnownPassed 将 p.passed[n] 中已在 syms 登记的标的同步写入调用方独享的 dst 位图（不清空未登记项，调用前由调用方按需清零）。
func (p *Presence) SeedKnownPassed(n int, syms *engine.SymbolIndex, dst []uint64) {
	if p == nil || len(p.passed) == 0 {
		return
	}
	for id := range p.passed[n] {
		if s, ok := syms.Lookup(id); ok {
			dst[s>>6] |= uint64(1) << (s & 63)
		}
	}
}

// ProbeSyms 是 Probe 的连续位图版本：直接按 SymbolIndex 下标判定 instruments 在 bar 时刻是否满足 n 根年龄要求，
// 满足的标的置位进 dstBits 并保持 p.passed[n] 同步，语义与 Probe 逐位等价。
// 调用方传入独享的 knownPassed 位图（长度须覆盖 syms）以走位图 O(1) 命中跳过字符串 map 查询，新通过的标的同步回写 knownPassed 与 p.passed[n]。
func (p *Presence) ProbeSyms(n int, bar period.PeriodBoundaries, syms *engine.SymbolIndex, instruments []uint32, knownPassed []uint64, dstBits []uint64) error {
	target := bar.BarIndex - int64(n-1)
	anyRows := hasInWindow(p.anyPages, target)

	satisfied := 0
	var seedPassed map[string]struct{}
	if len(p.passed) > 0 {
		seedPassed = p.passed[n]
	}
	for _, s := range instruments {
		w := s >> 6
		bit := uint64(1) << (s & 63)
		if knownPassed[w]&bit != 0 {
			dstBits[w] |= bit
			satisfied++
			continue
		}
		id := syms.ID(s)
		if len(seedPassed) > 0 {
			if _, ok := seedPassed[id]; ok {
				knownPassed[w] |= bit
				dstBits[w] |= bit
				satisfied++
				continue
			}
		}
		if !anyRows {
			continue
		}
		if psym, ok := p.bySubject[id]; ok && hasInWindow(p.pages[psym], target) {
			knownPassed[w] |= bit
			dstBits[w] |= bit
			if seedPassed == nil {
				seedPassed = p.PassedFor(n)
			}
			seedPassed[id] = struct{}{}
			satisfied++
		}
	}
	if len(instruments) > 0 && satisfied == 0 && !anyRows {
		return &SkipError{
			Reason: SkipHistoryInsufficient,
			Detail: fmt.Sprintf("%s 的探针窗口内整个数据集都没有数据（历史缺口），无法判断上市时间", p.resolved.AgeLabel(n)),
		}
	}
	return nil
}
