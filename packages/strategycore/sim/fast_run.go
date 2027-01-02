package sim

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strings"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

type fastColRef struct {
	name string
	cIdx int32
}

type fastBarRow struct {
	sym uint32
	id  string
	row frame.Row
}

type columnSourceCache struct {
	name        string
	binding     frame.SourceBinding
	cols        []fastColRef
	cacheValid  bool
	cacheAt     int64
	cacheSymLen int
	colVals     [][]float64
	colPres     [][]uint64
}

type fastRuleUniverse struct {
	overrides bool
	u         dsl.Universe
	incSyms   []uint32
	excSyms   []uint32
	hasWhite  bool
	hasExcl   bool
}

type fastRuleAge struct {
	minLevelIdx int // -1 表示无 min_age_bars
	maxLevelIdx int // -1 表示无 max_age_bars
	allMarkets  bool
	scopeMktIdx int // -1 表示全部市场，-2 表示未绑定市场
}

// simFastRunner 是 sim.Run 单策略（非配对、无自定义 EvaluateBarFn）专用的跨 bar 高速帧装配与单遍结算提取器。
// 单次 Run 独享，无跨 goroutine 共享状态。
type simFastRunner struct {
	program         *dsl.Program
	resolved        frame.Resolved
	markets         []Market
	members         frame.Membership
	opts            Options
	session         *engine.EvalSession
	exec            *Executor
	evalOpts        engine.EvaluateOptions
	manyMarkets     bool
	hasHoldingClock bool
	useSlotSettle   bool

	// 每个 req.Markets[i] 对应的 SymbolIndex 市场下标（-1 表示不在引擎市场中）
	reqMktIdx       []int
	staticActive    [][]uint64
	staticAllActive []bool

	// 主帧非来源当期列与上一根列（仅含策略引用列，跳过附加来源列）
	mainCols    []fastColRef
	prevCols    []fastColRef
	suspColIdxs []int32
	closeColIdx int32

	// 附加来源缓存：[reqMktPos][srcPos]
	sources [][]columnSourceCache

	// 规则 universe 与年龄元数据
	defaultUniv     fastRuleUniverse
	usesDefaultUniv bool
	ruleUnivs       []fastRuleUniverse
	ageLevels       []int
	minAgeLvl       int // resolved.MinAgeBars 在 ageLevels 中的下标（-1 表示无）
	ruleAges        []fastRuleAge

	// 槽位映射：symToBookSlot[reqMktPos][sym] = book slot + 1（0 表示未填充）
	symToBookSlot [][]uint32

	// 每根复用的位图与切片缓冲（零每 bar map 分配）
	barSubjects   [][]frame.Subject
	activeBits    [][]uint64
	suspBits      [][]uint64
	hasSuspMkt    []bool
	listedBits    [][]uint64
	tradableBits  [][]uint64
	univBits      []uint64
	involvedBits  []uint64
	defaultExpBit []uint64
	ruleExpBits   [][]uint64
	ruleAgedBits  [][]uint64
	tagWhiteBits  []uint64
	tagExclBits   []uint64
	tagCacheNames []string
	tagCacheBits  [][]uint64
	involvedSyms  []uint32
	inMarketSyms  []uint32
	prevAllowBits []uint64

	// 年龄判定结果：[levelIdx][reqMktPos] -> bitset / judged；每段首根按 Presence.passed 重同步 ageKnownBits 以感知换代清空
	agePassedBits  [][][]uint64
	ageKnownBits   [][][]uint64
	ageSyncPending [][]bool
	ageJudged      [][]bool

	// 单遍结算提取的连续切片缓冲
	curRows        [][]fastBarRow
	slotPrices     []position.SlotEntry
	slotOpenPrices []position.SlotEntry
	slotAdj        []position.SlotEntry
	slotLimitPcts  []position.SlotEntry
	slotAmounts    []position.SlotEntry
	slotFunding    []position.SlotEntry
	slotSuspended  []uint32
	slotTargets    []position.SlotTarget
	btcSpotPrice   float64
	btcSwapPrice   float64
	isSessionCal   bool

	// ColumnarBarSource 跨 bar 绑定的槽位与列索引缓冲
	colBoundSrc     []ColumnarMarketSource
	colSlotToSym    [][]uint32
	colSlotValid    [][]bool
	colSlotBookSlot [][]uint32 // 0 表示未绑定，>0 为 bookSlot+1
	colHasDupSubj   []bool
	colMainColIDs   [][]int
	colPrevColIDs   [][]int
	colCurTIdx      []int
	colHasCurT      []bool
	colSeenSymEpoch []uint32
	colSeenCurEpoch uint32
	colPrevSlotSym  []uint32
	colPrevSlotEp   []uint32
	colPrevCurEp    uint32
}

func newSimFastRunner(program *dsl.Program, resolved frame.Resolved, markets []Market, members frame.Membership, opts Options, session *engine.EvalSession, exec *Executor) *simFastRunner {
	syms := session.Symbols
	schema := session.Schema
	numMkts := len(markets)
	numRules := len(program.Rules)

	var execSlotUse bool
	if exec != nil {
		execSlotUse = !exec.recordEvents && !exec.recordPositions && exec.limits == nil &&
			opts.OnBar == nil && !opts.needsAmountsMap() && opts.fillMode() == FillClose && !period.SessionCalendar(resolved.Calendar)
	}

	r := &simFastRunner{
		program:         program,
		resolved:        resolved,
		markets:         markets,
		members:         members,
		opts:            opts,
		session:         session,
		exec:            exec,
		evalOpts:        engine.EvaluateOptions{Explain: opts.Explain, Session: session, FastState: exec != nil && !opts.RecordBars && opts.OnBar == nil && !opts.Explain},
		manyMarkets:     numMkts > 1,
		useSlotSettle:   execSlotUse,
		isSessionCal:    period.SessionCalendar(resolved.Calendar),
		reqMktIdx:       make([]int, numMkts),
		staticActive:    make([][]uint64, numMkts),
		staticAllActive: make([]bool, numMkts),
		sources:         make([][]columnSourceCache, numMkts),
		symToBookSlot:   make([][]uint32, numMkts),
		barSubjects:     make([][]frame.Subject, numMkts),
		activeBits:      make([][]uint64, numMkts),
		suspBits:        make([][]uint64, numMkts),
		hasSuspMkt:      make([]bool, numMkts),
		listedBits:      make([][]uint64, numMkts),
		tradableBits:    make([][]uint64, numMkts),
		ruleExpBits:     make([][]uint64, numRules),
		ruleAgedBits:    make([][]uint64, numRules),
		curRows:         make([][]fastBarRow, numMkts),
		colBoundSrc:     make([]ColumnarMarketSource, numMkts),
		colSlotToSym:    make([][]uint32, numMkts),
		colSlotValid:    make([][]bool, numMkts),
		colSlotBookSlot: make([][]uint32, numMkts),
		colHasDupSubj:   make([]bool, numMkts),
		colMainColIDs:   make([][]int, numMkts),
		colPrevColIDs:   make([][]int, numMkts),
		colCurTIdx:      make([]int, numMkts),
		colHasCurT:      make([]bool, numMkts),
	}

	for _, rule := range program.Strategy.Rules {
		if rule.Holding != nil && (rule.Holding.Anchor != "" || rule.Holding.IsCalendar()) {
			r.hasHoldingClock = true
			break
		}
	}

	// 1. 预登记静态市场标的、市场下标与持仓簿槽位
	for mi, m := range markets {
		if idx, ok := syms.MarketIndex(m.Market); ok {
			r.reqMktIdx[mi] = int(idx)
		} else {
			r.reqMktIdx[mi] = -1
		}
		if m.SubjectsAt == nil {
			for _, sub := range m.Subjects {
				if sub.SubjectID == "" {
					continue
				}
				syms.Intern(sub.SubjectID)
			}
		}
	}
	// 预登记策略黑白名单里的标的，避免运行时重复 Intern
	internList := func(ids []string) {
		for _, raw := range ids {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				syms.Intern(trimmed)
			}
		}
	}
	internList(program.Strategy.Universe.Include)
	internList(program.Strategy.Universe.Exclude)
	for _, rule := range program.Strategy.Rules {
		if rule.Universe != nil {
			internList(rule.Universe.Include)
			internList(rule.Universe.Exclude)
		}
	}

	numSyms := syms.Len()
	for mi, m := range markets {
		if m.SubjectsAt != nil {
			continue
		}
		act := make([]uint64, colBitWords(numSyms))
		hasSusp := false
		for _, sub := range m.Subjects {
			if sub.SubjectID == "" {
				continue
			}
			s, _ := syms.Lookup(sub.SubjectID)
			if sub.Suspended {
				hasSusp = true
			} else if sub.Active {
				colSetBit(act, s)
			}
		}
		r.staticActive[mi] = act
		r.staticAllActive[mi] = !hasSusp
	}

	// 2. 预编译主帧列与附加来源列映射（零每期字符串拼接）
	r.closeColIdx = -1
	for i, name := range schema.AllCols {
		if !strings.Contains(name, ".") {
			r.mainCols = append(r.mainCols, fastColRef{name: name, cIdx: int32(i)})
			if name == "close" {
				r.closeColIdx = int32(i)
			}
		}
	}
	for i, name := range schema.PrevCols {
		r.prevCols = append(r.prevCols, fastColRef{name: name, cIdx: int32(i)})
	}
	suspSeen := make(map[int32]struct{}, len(program.Columns)+len(program.PreviousColumns))
	addSuspCol := func(col string) {
		cIdx, ok := schema.ColByName[col]
		if !ok {
			cIdx = -1
		}
		if _, dup := suspSeen[cIdx]; !dup {
			suspSeen[cIdx] = struct{}{}
			r.suspColIdxs = append(r.suspColIdxs, cIdx)
		}
	}
	for _, col := range program.Columns {
		addSuspCol(col)
	}
	for _, col := range program.PreviousColumns {
		addSuspCol(col)
	}

	srcNames := resolved.SourceNames()
	for mi := range markets {
		for _, name := range srcNames {
			fields := program.SourceColumns[name]
			var mapped []fastColRef
			for _, f := range fields {
				if cIdx, ok := schema.ColByName[dsl.SourceColumn(name, f)]; ok {
					mapped = append(mapped, fastColRef{name: f, cIdx: cIdx})
				}
			}
			r.sources[mi] = append(r.sources[mi], columnSourceCache{
				name:    name,
				binding: resolved.Sources[name],
				cols:    mapped,
			})
		}
	}

	// 3. 预编译规则 universe 与年龄判定配置
	buildRuleUniv := func(u dsl.Universe, overrides bool) fastRuleUniverse {
		ru := fastRuleUniverse{
			overrides: overrides,
			u:         u,
			hasWhite:  len(u.Tags) > 0 || len(u.Include) > 0,
			hasExcl:   len(u.ExcludeTags) > 0 || len(u.Exclude) > 0,
		}
		for _, raw := range u.Include {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				if s, ok := syms.Lookup(trimmed); ok {
					ru.incSyms = append(ru.incSyms, s)
				}
			}
		}
		for _, raw := range u.Exclude {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				if s, ok := syms.Lookup(trimmed); ok {
					ru.excSyms = append(ru.excSyms, s)
				}
			}
		}
		return ru
	}
	r.defaultUniv = buildRuleUniv(program.Strategy.Universe, false)
	r.ruleUnivs = make([]fastRuleUniverse, numRules)
	for i, rule := range program.Strategy.Rules {
		if rule.Universe.OverridesMembers() {
			r.ruleUnivs[i] = buildRuleUniv(program.Strategy.RuleUniverse(rule), true)
		} else {
			r.ruleUnivs[i] = r.defaultUniv
			r.usesDefaultUniv = true
		}
	}

	r.ageLevels = resolved.AgeLevels()
	r.minAgeLvl = -1
	levelIdxByN := make(map[int]int, len(r.ageLevels))
	for i, n := range r.ageLevels {
		levelIdxByN[n] = i
		if n == resolved.MinAgeBars {
			r.minAgeLvl = i
		}
	}
	r.agePassedBits = make([][][]uint64, len(r.ageLevels))
	r.ageKnownBits = make([][][]uint64, len(r.ageLevels))
	r.ageSyncPending = make([][]bool, len(r.ageLevels))
	r.ageJudged = make([][]bool, len(r.ageLevels))
	for li := range r.ageLevels {
		r.agePassedBits[li] = make([][]uint64, numMkts)
		r.ageKnownBits[li] = make([][]uint64, numMkts)
		r.ageSyncPending[li] = make([]bool, numMkts)
		r.ageJudged[li] = make([]bool, numMkts)
	}
	mktPosByName := make(map[string]int, numMkts)
	for mi, m := range markets {
		mktPosByName[m.Market] = mi
	}
	r.ruleAges = make([]fastRuleAge, numRules)
	for i, rule := range program.Strategy.Rules {
		ar := resolved.AgeRuleOf(rule.ID)
		ra := fastRuleAge{
			minLevelIdx: -1,
			maxLevelIdx: -1,
			allMarkets:  ar.AllMarkets,
			scopeMktIdx: -1,
		}
		if ar.MinBars > 0 {
			if idx, ok := levelIdxByN[ar.MinBars]; ok {
				ra.minLevelIdx = idx
			}
		}
		if ar.MaxBars > 0 {
			if idx, ok := levelIdxByN[ar.MaxBars]; ok {
				ra.maxLevelIdx = idx
			}
		}
		if ar.Market != "" {
			if pos, ok := mktPosByName[ar.Market]; ok {
				ra.scopeMktIdx = pos
			} else {
				ra.scopeMktIdx = -2
			}
		}
		r.ruleAges[i] = ra
	}

	return r
}

func (r *simFastRunner) onNewChunk() {
	for mi := range r.sources {
		for si := range r.sources[mi] {
			r.sources[mi][si].cacheValid = false
		}
	}
	for li := range r.ageSyncPending {
		for mi := range r.ageSyncPending[li] {
			r.ageSyncPending[li][mi] = true
		}
	}
}

func (r *simFastRunner) bookSlot(reqMktPos int, sym uint32) uint32 {
	slots := r.symToBookSlot[reqMktPos]
	if int(sym) >= len(slots) {
		n := r.session.Symbols.Len()
		if cap(slots) < n {
			next := make([]uint32, n, max(n, cap(slots)*2))
			copy(next, slots)
			slots = next
		} else {
			slots = slots[:n]
		}
		r.symToBookSlot[reqMktPos] = slots
	}
	if s := slots[sym]; s != 0 {
		return s - 1
	}
	var key string
	if mIdx := r.reqMktIdx[reqMktPos]; mIdx >= 0 {
		key = r.session.Symbols.TargetKey(sym, uint8(mIdx))
	} else {
		key = engine.TargetKey(r.session.Symbols.ID(sym), r.markets[reqMktPos].Market)
	}
	ls := r.exec.posBook.SlotTable().Intern(key)
	slots[sym] = ls + 1
	return ls
}

func colBitWords(n int) int { return (n + 63) >> 6 }

func colEnsureBits(buf []uint64, n int) []uint64 {
	w := colBitWords(n)
	if cap(buf) < w {
		return make([]uint64, w)
	}
	buf = buf[:w]
	clear(buf)
	return buf
}

func colGrowBits(buf []uint64, n int) []uint64 {
	w := colBitWords(n)
	if len(buf) >= w {
		return buf
	}
	if cap(buf) >= w {
		prev := len(buf)
		buf = buf[:w]
		clear(buf[prev:])
		return buf
	}
	next := make([]uint64, w)
	copy(next, buf)
	return next
}

func colSetBit(bs []uint64, sym uint32) {
	bs[sym>>6] |= 1 << (sym & 63)
}

func colHasBit(bs []uint64, sym uint32) bool {
	w := int(sym >> 6)
	return w < len(bs) && bs[w]&(1<<(sym&63)) != 0
}

func colAppendBits(dst []uint32, bs []uint64) []uint32 {
	dst = dst[:0]
	for w, mask := range bs {
		for mask != 0 {
			bit := bits.TrailingZeros64(mask)
			dst = append(dst, uint32((w<<6)+bit))
			mask &= mask - 1
		}
	}
	return dst
}

// evaluateAndExtract 在单遍扫描中完成帧装配、引擎求值与（适用时）持仓簿价格提取。
// 当 r.useSlotSettle 为真时，已同步填充 slotPrices/slotAdj/slotFunding/slotSuspended，可由 settleDirect 直接调用 r.exec.settleSlotClose。
func (r *simFastRunner) evaluateAndExtract(
	ctx context.Context,
	segments map[string]MarketSegment,
	bar period.PeriodBoundaries,
	state engine.State,
) (decision engine.Decision, cf *engine.ColumnFrame, err error) {
	syms := r.session.Symbols
	schema := r.session.Schema
	key := bar.StorageStart.Unix()
	numMkts := len(r.markets)
	numRules := len(r.program.Rules)

	// 1. 登记可能在本期首次出现的标的并单次拍平当期行情行切片（消除后续 2 遍 map 迭代与 Lookup；动态市场每根仅调用一次 SubjectsAt）
	for mi, m := range r.markets {
		if m.SubjectsAt != nil {
			subs := m.SubjectsAt(bar.BarEnd)
			r.barSubjects[mi] = subs
			for _, sub := range subs {
				if sub.SubjectID != "" {
					syms.Intern(sub.SubjectID)
				}
			}
		} else {
			r.barSubjects[mi] = m.Subjects
		}
		current := segments[m.Market].Rows.Bars[key]
		rows := r.curRows[mi][:0]
		if cap(rows) < len(current) {
			rows = make([]fastBarRow, 0, len(current))
		}
		for id, row := range current {
			sym := syms.Intern(id)
			rows = append(rows, fastBarRow{sym: sym, id: id, row: row})
		}
		r.curRows[mi] = rows
	}
	for tgtKey := range state.Targets {
		id, _ := engine.SplitTargetKey(tgtKey)
		syms.Intern(id)
	}
	for _, rs := range state.Rules {
		for _, id := range rs.Held {
			syms.Intern(id)
		}
	}

	// 标签成员查询也在此前先查并登记，避免后续循环中 numSyms 增长导致位图变长。
	r.tagCacheNames = r.tagCacheNames[:0]
	var tagRawMembers [][]string
	fetchTag := func(tag string) (int, error) {
		for i, name := range r.tagCacheNames {
			if name == tag {
				return i, nil
			}
		}
		if r.members == nil {
			return -1, errors.New("策略引用了标签 " + tag + "，但没有标签查询能力")
		}
		ids, err := r.members(ctx, bar.BarEnd, tag)
		if err != nil {
			return -1, fmt.Errorf("读取标签 %s 的成员：%w", tag, err)
		}
		for _, id := range ids {
			if id != "" {
				syms.Intern(id)
			}
		}
		idx := len(r.tagCacheNames)
		r.tagCacheNames = append(r.tagCacheNames, tag)
		tagRawMembers = append(tagRawMembers, ids)
		return idx, nil
	}
	// 先确保标签成员已全部 Intern（仅在存在使用默认 universe 的规则时才查询策略级标签，与 frame.BuildSets 惰性行为一致）
	collectUnivTags := func(ru fastRuleUniverse) error {
		for _, tag := range ru.u.Tags {
			if _, err := fetchTag(tag); err != nil {
				return err
			}
		}
		for _, tag := range ru.u.ExcludeTags {
			if _, err := fetchTag(tag); err != nil {
				return err
			}
		}
		return nil
	}
	if r.usesDefaultUniv {
		if err := collectUnivTags(r.defaultUniv); err != nil {
			return engine.Decision{}, nil, err
		}
	}
	for i := range r.ruleUnivs {
		if r.ruleUnivs[i].overrides {
			if err := collectUnivTags(r.ruleUnivs[i]); err != nil {
				return engine.Decision{}, nil, err
			}
		}
	}

	numSyms := syms.Len()
	words := colBitWords(numSyms)

	// 2. 构建各市场 activeBits / suspBits / listedBits / tradableBits 与 univBits
	r.univBits = colEnsureBits(r.univBits, numSyms)

	r.slotSuspended = r.slotSuspended[:0]
	for mi, m := range r.markets {
		r.activeBits[mi] = colEnsureBits(r.activeBits[mi], numSyms)
		r.suspBits[mi] = colEnsureBits(r.suspBits[mi], numSyms)
		r.listedBits[mi] = colEnsureBits(r.listedBits[mi], numSyms)
		r.tradableBits[mi] = colEnsureBits(r.tradableBits[mi], numSyms)
		r.hasSuspMkt[mi] = false

		isSelectMkt := r.resolved.Market.Select == dsl.MarketBoth || r.resolved.Market.Select == m.Market
		if m.SubjectsAt == nil && r.staticAllActive[mi] {
			copy(r.activeBits[mi], r.staticActive[mi])
			copy(r.listedBits[mi], r.staticActive[mi])
			copy(r.tradableBits[mi], r.staticActive[mi])
			if isSelectMkt {
				for _, cr := range r.curRows[mi] {
					if colHasBit(r.activeBits[mi], cr.sym) {
						colSetBit(r.univBits, cr.sym)
					}
				}
			}
			continue
		}

		rawSubjects := r.barSubjects[mi]
		for _, sub := range rawSubjects {
			if sub.SubjectID == "" {
				continue
			}
			s, ok := syms.Lookup(sub.SubjectID)
			if !ok {
				continue
			}
			if sub.Suspended {
				if r.useSlotSettle && m.SubjectsAt != nil {
					r.slotSuspended = append(r.slotSuspended, r.bookSlot(mi, s))
				}
				if !r.session.IsTargetHeld(state, m.Market, s) {
					continue
				}
				colSetBit(r.activeBits[mi], s)
				colSetBit(r.suspBits[mi], s)
				colSetBit(r.listedBits[mi], s)
				colSetBit(r.univBits, s)
				r.hasSuspMkt[mi] = true
				continue
			}
			if sub.Active {
				colSetBit(r.activeBits[mi], s)
				colSetBit(r.listedBits[mi], s)
				colSetBit(r.tradableBits[mi], s)
			}
		}
		if isSelectMkt {
			for _, cr := range r.curRows[mi] {
				if colHasBit(r.activeBits[mi], cr.sym) {
					colSetBit(r.univBits, cr.sym)
				}
			}
		}
	}

	// 3. 构造各标签位图（截交 univBits）并计算 defaultExpectedBits 与 ruleExpBits
	if cap(r.tagCacheBits) < len(r.tagCacheNames) {
		r.tagCacheBits = make([][]uint64, len(r.tagCacheNames))
	} else {
		r.tagCacheBits = r.tagCacheBits[:len(r.tagCacheNames)]
	}
	for ti, ids := range tagRawMembers {
		tb := colEnsureBits(r.tagCacheBits[ti], numSyms)
		for _, id := range ids {
			if s, ok := syms.Lookup(id); ok && colHasBit(r.univBits, s) {
				colSetBit(tb, s)
			}
		}
		r.tagCacheBits[ti] = tb
	}
	tagBitIndex := func(tag string) int {
		for i, name := range r.tagCacheNames {
			if name == tag {
				return i
			}
		}
		return -1
	}
	computeRuleExpBits := func(ru fastRuleUniverse, dst []uint64) []uint64 {
		dst = colEnsureBits(dst, numSyms)
		if !ru.hasWhite && !ru.hasExcl {
			copy(dst, r.univBits)
			return dst
		}
		if ru.hasWhite {
			r.tagWhiteBits = colEnsureBits(r.tagWhiteBits, numSyms)
			for _, tag := range ru.u.Tags {
				if ti := tagBitIndex(tag); ti >= 0 {
					tb := r.tagCacheBits[ti]
					for w := 0; w < words; w++ {
						r.tagWhiteBits[w] |= tb[w]
					}
				}
			}
			for _, s := range ru.incSyms {
				colSetBit(r.tagWhiteBits, s)
			}
			for w := 0; w < words; w++ {
				dst[w] = r.univBits[w] & r.tagWhiteBits[w]
			}
		} else {
			copy(dst, r.univBits)
		}
		if ru.hasExcl {
			r.tagExclBits = colEnsureBits(r.tagExclBits, numSyms)
			for _, tag := range ru.u.ExcludeTags {
				if ti := tagBitIndex(tag); ti >= 0 {
					tb := r.tagCacheBits[ti]
					for w := 0; w < words; w++ {
						r.tagExclBits[w] |= tb[w]
					}
				}
			}
			for _, s := range ru.excSyms {
				colSetBit(r.tagExclBits, s)
			}
			for w := 0; w < words; w++ {
				dst[w] &^= r.tagExclBits[w]
			}
		}
		return dst
	}

	r.involvedBits = colEnsureBits(r.involvedBits, numSyms)
	defaultComputed := false
	for i := 0; i < numRules; i++ {
		if r.ruleUnivs[i].overrides {
			r.ruleExpBits[i] = computeRuleExpBits(r.ruleUnivs[i], r.ruleExpBits[i])
		} else {
			if !defaultComputed {
				r.defaultExpBit = computeRuleExpBits(r.defaultUniv, r.defaultExpBit)
				defaultComputed = true
			}
			r.ruleExpBits[i] = colEnsureBits(r.ruleExpBits[i], numSyms)
			copy(r.ruleExpBits[i], r.defaultExpBit)
		}
		eb := r.ruleExpBits[i]
		for w := 0; w < words; w++ {
			r.involvedBits[w] |= eb[w]
		}
	}

	// 4. 当期歧义检查（与 prepareBarAssembly 相同顺序：在年龄判定之前）
	hasAnyCurAmb := false
	for _, m := range r.markets {
		if len(segments[m.Market].Rows.Ambiguous[key]) > 0 {
			hasAnyCurAmb = true
			break
		}
	}
	if hasAnyCurAmb {
		r.involvedSyms = colAppendBits(r.involvedSyms, r.involvedBits)
		syms.SortByID(r.involvedSyms)
		for _, m := range r.markets {
			amb := segments[m.Market].Rows.Ambiguous[key]
			if len(amb) == 0 {
				continue
			}
			for _, s := range r.involvedSyms {
				if detail, ok := amb[syms.ID(s)]; ok {
					return SkippedDecision(state, frame.SkipAmbiguousSeries, marketDetail(m.Market, r.manyMarkets, detail)), nil, nil
				}
			}
		}
	}

	// 5. 年龄探针与规则级年龄剔除（Presence.ProbeSyms 零 map 快路径）
	var agedOutReasons []map[uint32]string
	for i := 0; i < numRules; i++ {
		r.ruleAgedBits[i] = colEnsureBits(r.ruleAgedBits[i], numSyms)
	}
	if len(r.ageLevels) > 0 {
		r.involvedSyms = colAppendBits(r.involvedSyms, r.involvedBits)
		syms.SortByID(r.involvedSyms)
		for li, n := range r.ageLevels {
			for mi, m := range r.markets {
				ages := segments[m.Market].Ages
				if ages == nil {
					return SkippedDecision(state, frame.SkipConfigError, "缺少年龄探针"), nil, nil
				}
				r.agePassedBits[li][mi] = colEnsureBits(r.agePassedBits[li][mi], numSyms)
				r.ageJudged[li][mi] = true
				r.inMarketSyms = r.inMarketSyms[:0]
				for _, s := range r.involvedSyms {
					if colHasBit(r.listedBits[mi], s) {
						r.inMarketSyms = append(r.inMarketSyms, s)
					}
				}
				if p, ok := ages.(*frame.Presence); ok {
					if r.ageSyncPending[li][mi] {
						r.ageKnownBits[li][mi] = colEnsureBits(r.ageKnownBits[li][mi], numSyms)
						p.SeedKnownPassed(n, syms, r.ageKnownBits[li][mi])
						r.ageSyncPending[li][mi] = false
					} else {
						r.ageKnownBits[li][mi] = colGrowBits(r.ageKnownBits[li][mi], numSyms)
					}
					if err := p.ProbeSyms(n, bar, syms, r.inMarketSyms, r.ageKnownBits[li][mi], r.agePassedBits[li][mi]); err != nil {
						var skip *frame.SkipError
						if errors.As(err, &skip) {
							return SkippedDecision(state, skip.Reason, skip.Detail), nil, nil
						}
						return engine.Decision{}, nil, err
					}
				} else {
					ids := make([]string, len(r.inMarketSyms))
					for k, s := range r.inMarketSyms {
						ids[k] = syms.ID(s)
					}
					got, err := ages.Probe(n, bar)(ctx, ids)
					if err != nil {
						var skip *frame.SkipError
						if errors.As(err, &skip) {
							return SkippedDecision(state, skip.Reason, skip.Detail), nil, nil
						}
						return engine.Decision{}, nil, err
					}
					for id := range got {
						if s, ok := syms.Lookup(id); ok {
							colSetBit(r.agePassedBits[li][mi], s)
						}
					}
				}
			}
		}

		// 按 ApplyAgePassed 等价位图规则写入每条规则的 ruleAgedBits 与 agedOutReasons
		for i := 0; i < numRules; i++ {
			ra := r.ruleAges[i]
			if ra.minLevelIdx < 0 && ra.maxLevelIdx < 0 {
				continue
			}
			allListedJudged := numMkts > 0
			if ra.allMarkets && allListedJudged {
				for mi := 0; mi < numMkts; mi++ {
					if ra.minLevelIdx >= 0 && !r.ageJudged[ra.minLevelIdx][mi] {
						allListedJudged = false
						break
					}
					if ra.maxLevelIdx >= 0 && !r.ageJudged[ra.maxLevelIdx][mi] {
						allListedJudged = false
						break
					}
				}
			}
			passAny := func(li int, s uint32) bool {
				if li < 0 || ra.scopeMktIdx == -2 {
					return false
				}
				if ra.scopeMktIdx >= 0 {
					return colHasBit(r.agePassedBits[li][ra.scopeMktIdx], s)
				}
				for mi := 0; mi < numMkts; mi++ {
					if colHasBit(r.agePassedBits[li][mi], s) {
						return true
					}
				}
				return false
			}
			passAll := func(li int, s uint32) bool {
				if li < 0 || numMkts == 0 {
					return false
				}
				for mi := 0; mi < numMkts; mi++ {
					if !colHasBit(r.agePassedBits[li][mi], s) {
						return false
					}
				}
				return true
			}
			listedEverywhere := func(s uint32) bool {
				if !allListedJudged {
					return false
				}
				for mi := 0; mi < numMkts; mi++ {
					if !colHasBit(r.listedBits[mi], s) {
						return false
					}
				}
				return true
			}
			unknownMax := func(s uint32) bool {
				if ra.maxLevelIdx < 0 || ra.scopeMktIdx == -2 {
					return false
				}
				if ra.scopeMktIdx >= 0 {
					return colHasBit(r.listedBits[ra.scopeMktIdx], s) && !r.ageJudged[ra.maxLevelIdx][ra.scopeMktIdx]
				}
				for mi := 0; mi < numMkts; mi++ {
					if colHasBit(r.listedBits[mi], s) && !r.ageJudged[ra.maxLevelIdx][mi] {
						return true
					}
				}
				return false
			}

			var reasons map[uint32]string
			eb := r.ruleExpBits[i]
			ab := r.ruleAgedBits[i]
			for w, mask := range eb {
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					s := uint32((w << 6) + bit)
					mask &= mask - 1
					if ra.allMarkets {
						switch {
						case !listedEverywhere(s):
							colSetBit(ab, s)
							if reasons == nil {
								reasons = make(map[uint32]string)
							}
							reasons[s] = engine.ReasonAgeMarkets
						case ra.maxLevelIdx >= 0 && passAll(ra.maxLevelIdx, s):
							colSetBit(ab, s)
							if reasons == nil {
								reasons = make(map[uint32]string)
							}
							reasons[s] = engine.ReasonAgedOutMax
						case ra.minLevelIdx >= 0 && !passAll(ra.minLevelIdx, s):
							colSetBit(ab, s)
						}
						continue
					}
					switch {
					case ra.maxLevelIdx >= 0 && (passAny(ra.maxLevelIdx, s) || unknownMax(s)):
						colSetBit(ab, s)
						if reasons == nil {
							reasons = make(map[uint32]string)
						}
						reasons[s] = engine.ReasonAgedOutMax
					case ra.minLevelIdx >= 0 && !passAny(ra.minLevelIdx, s):
						colSetBit(ab, s)
					}
				}
			}
			if len(reasons) > 0 {
				if agedOutReasons == nil {
					agedOutReasons = make([]map[uint32]string, numRules)
				}
				agedOutReasons[i] = reasons
			}
		}
	}

	// 6. 上一根歧义检查（与 prepareBarAssembly 相同顺序）
	if r.program.UsesPreviousBar {
		prevKey := bar.PreviousStart.Unix()
		hasPrevAmb := false
		for _, m := range r.markets {
			if len(segments[m.Market].Rows.Ambiguous[prevKey]) > 0 {
				hasPrevAmb = true
				break
			}
		}
		if hasPrevAmb {
			// 与 prepareBarAssembly 一致：复用年龄判定前的 involved 集合（sets.Instruments()）。
			r.involvedSyms = colAppendBits(r.involvedSyms, r.involvedBits)
			syms.SortByID(r.involvedSyms)
			for _, m := range r.markets {
				amb := segments[m.Market].Rows.Ambiguous[prevKey]
				if len(amb) == 0 {
					continue
				}
				for _, s := range r.involvedSyms {
					if detail, ok := amb[syms.ID(s)]; ok {
						return SkippedDecision(state, frame.SkipAmbiguousSeries, "上一根："+marketDetail(m.Market, r.manyMarkets, detail)), nil, nil
					}
				}
			}
		}
	}

	// 7. 换仓时钟（仅在策略含 anchor 或 calendar 持仓时计算）
	var holdings map[string]engine.HoldingClock
	if r.hasHoldingClock {
		var err error
		holdings, err = period.HoldingClocks(r.resolved.Calendar, r.resolved.Bar, r.program.Strategy, bar)
		if err != nil {
			return SkippedDecision(state, frame.SkipConfigError, err.Error()), nil, nil
		}
	}

	// 8. 准备列式数据帧（ColumnFrame）并单遍填充主行情列、上一根列、参数、停牌失败证据与持仓簿价格
	cf = r.session.PrepareColumnFrame(bar.BarEnd, bar.BarIndex, holdings)
	numParams := len(schema.ParamRefs)
	r.slotPrices = r.slotPrices[:0]
	r.slotAdj = r.slotAdj[:0]
	r.slotFunding = r.slotFunding[:0]
	btcSpotPrice, btcSwapPrice := 0.0, 0.0

	var prevBar period.PeriodBoundaries
	hasPrevBar := false
	if r.program.UsesPreviousBar && !bar.PreviousStart.IsZero() {
		if pb, err := period.FromStorageStart(r.resolved.Calendar, r.resolved.Bar, bar.PreviousStart); err == nil {
			prevBar, hasPrevBar = pb, true
		}
	}

	for mi, m := range r.markets {
		mIdx := r.reqMktIdx[mi]
		var view *engine.MarketColumns
		if mIdx >= 0 && mIdx < len(cf.Markets) {
			view = &cf.Markets[mIdx]
		}
		if view != nil && r.hasSuspMkt[mi] {
			failCode := cf.EncodeFail(engine.FailedSuspended)
			sb := r.suspBits[mi]
			for w, mask := range sb {
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					s := uint32((w << 6) + bit)
					mask &= mask - 1
					for _, cIdx := range r.suspColIdxs {
						view.SetFail(cIdx, s, failCode)
					}
				}
			}
		}

		segRows := segments[m.Market].Rows
		amb := segRows.Ambiguous[key]
		previous := segRows.Bars[bar.PreviousStart.Unix()]
		var prevAllowed []uint64
		if r.program.UsesPreviousBar && m.SubjectsAt != nil && hasPrevBar && len(previous) > 0 {
			prevAllowed = colEnsureBits(r.prevAllowBits, numSyms)
			r.prevAllowBits = prevAllowed
			for _, sub := range m.SubjectsAt(prevBar.BarEnd) {
				if sub.Active && !sub.Suspended && sub.SubjectID != "" {
					if s, ok := syms.Lookup(sub.SubjectID); ok {
						colSetBit(prevAllowed, s)
					}
				}
			}
		}

		dynamicMkt := m.SubjectsAt != nil
		hasMinAge := r.manyMarkets && r.minAgeLvl >= 0 && r.ageJudged[r.minAgeLvl][mi]
		isSwapMkt := m.Market == dsl.MarketSwap
		fundingCol := r.opts.FundingColumn

		for _, cr := range r.curRows[mi] {
			s := cr.sym
			id := cr.id
			row := cr.row
			isTradable := !dynamicMkt || colHasBit(r.tradableBits[mi], s)
			if view != nil && isTradable && colHasBit(r.univBits, s) {
				if hasMinAge && colHasBit(r.listedBits[mi], s) && !colHasBit(r.agePassedBits[r.minAgeLvl][mi], s) {
					view.AgedOut[s>>6] |= 1 << (s & 63)
				}
				view.SetRowPresent(s)
				vals := row.Values
				for _, cm := range r.mainCols {
					if val, exists := vals[cm.name]; exists {
						view.SetColValue(cm.cIdx, s, val)
					}
				}
				if r.program.UsesPreviousBar && len(previous) > 0 && (prevAllowed == nil || colHasBit(prevAllowed, s)) {
					if prevRow, hasPrev := previous[id]; hasPrev {
						pvals := prevRow.Values
						for _, pm := range r.prevCols {
							if val, exists := pvals[pm.name]; exists {
								view.SetPrevColValue(pm.cIdx, s, val)
							}
						}
					}
				}
				if numParams > 0 && len(row.Params) > 0 {
					for pIdx, ref := range schema.ParamRefs {
						if mp := row.Params[ref.Member]; mp != nil {
							if val, exists := mp[ref.Name]; exists {
								view.SetParam(int32(pIdx), s, val)
							}
						}
					}
				}
			}

			if r.useSlotSettle && isTradable {
				if len(amb) > 0 {
					if _, isAmb := amb[id]; isAmb {
						continue
					}
				}
				vals := row.Values
				var closeVal float64
				var hasClose bool
				if view != nil && r.closeColIdx >= 0 && colHasBit(view.ColPresent[r.closeColIdx], s) {
					closeVal, hasClose = view.ColValues[r.closeColIdx][s], true
				} else {
					closeVal, hasClose = vals["close"]
				}
				if hasClose && closeVal > 0 && !math.IsNaN(closeVal) && !math.IsInf(closeVal, 0) {
					r.slotPrices = append(r.slotPrices, position.SlotEntry{Slot: r.bookSlot(mi, s), Value: closeVal})
					if id == "BTC-USDT" {
						if m.Market == dsl.MarketSpot {
							btcSpotPrice = closeVal
						} else if m.Market == dsl.MarketSwap {
							btcSwapPrice = closeVal
						}
					}
				}
				if r.opts.HasAdjFactor {
					if adj, hasAdj := vals["adj_factor"]; hasAdj && adj > 0 && !math.IsNaN(adj) && !math.IsInf(adj, 0) {
						r.slotAdj = append(r.slotAdj, position.SlotEntry{Slot: r.bookSlot(mi, s), Value: adj})
					}
				}
				if fundingCol != "" && isSwapMkt {
					if rate, hasRate := vals[fundingCol]; hasRate && !math.IsNaN(rate) && !math.IsInf(rate, 0) {
						r.slotFunding = append(r.slotFunding, position.SlotEntry{Slot: r.bookSlot(mi, s), Value: rate})
					}
				}
			}
		}

		// 9. 合并附加来源（如 daily：段内按 as-of 时刻缓存连续列，23/24 根直接切片拷贝）
		if view != nil && len(r.sources[mi]) > 0 {
			segSources := segments[m.Market].Sources
			for si := range r.sources[mi] {
				sc := &r.sources[mi][si]
				if len(sc.cols) == 0 {
					continue
				}
				srcRows, exists := segSources[sc.name]
				if !exists {
					continue
				}
				srcBoundary, err := sc.binding.Period(bar.BarEnd)
				if err != nil {
					return engine.Decision{}, nil, err
				}
				at := srcBoundary.StorageStart.Unix()
				if !sc.cacheValid || sc.cacheAt != at || sc.cacheSymLen != numSyms {
					numSrcCols := len(sc.cols)
					if cap(sc.colVals) < numSrcCols {
						sc.colVals = make([][]float64, numSrcCols)
						sc.colPres = make([][]uint64, numSrcCols)
					} else {
						sc.colVals = sc.colVals[:numSrcCols]
						sc.colPres = sc.colPres[:numSrcCols]
					}
					for k := 0; k < numSrcCols; k++ {
						if cap(sc.colVals[k]) < numSyms {
							sc.colVals[k] = make([]float64, numSyms)
						} else {
							sc.colVals[k] = sc.colVals[k][:numSyms]
							clear(sc.colVals[k])
						}
						sc.colPres[k] = colEnsureBits(sc.colPres[k], numSyms)
					}
					barRows := srcRows.Bars[at]
					srcAmb := srcRows.Ambiguous[at]
					if bcast := sc.binding.Subject; bcast != "" {
						if _, isAmb := srcAmb[bcast]; !isAmb {
							if srow, hasRef := barRows[bcast]; hasRef && len(srow.Values) > 0 {
								for k, cm := range sc.cols {
									if val, has := srow.Values[cm.name]; has {
										for s := 0; s < numSyms; s++ {
											sc.colVals[k][s] = val
										}
										for w := 0; w < words; w++ {
											sc.colPres[k][w] = ^uint64(0)
										}
									}
								}
							}
						}
					} else {
						for id, srow := range barRows {
							if len(srcAmb) > 0 {
								if _, isAmb := srcAmb[id]; isAmb {
									continue
								}
							}
							if len(srow.Values) == 0 {
								continue
							}
							s, ok := syms.Lookup(id)
							if !ok {
								continue
							}
							for k, cm := range sc.cols {
								if val, has := srow.Values[cm.name]; has {
									sc.colVals[k][s] = val
									colSetBit(sc.colPres[k], s)
								}
							}
						}
					}
					sc.cacheValid = true
					sc.cacheAt = at
					sc.cacheSymLen = numSyms
				}
				for k, cm := range sc.cols {
					cIdx := cm.cIdx
					dstPres := view.ColPresent[cIdx]
					dstVals := view.ColValues[cIdx]
					srcPres := sc.colPres[k]
					srcVals := sc.colVals[k]
					rowPres := view.RowPresent
					for w := 0; w < words; w++ {
						mask := srcPres[w] & rowPres[w]
						if mask == 0 {
							continue
						}
						dstPres[w] |= mask
						for mask != 0 {
							bit := bits.TrailingZeros64(mask)
							s := (w << 6) + bit
							dstVals[s] = srcVals[s]
							mask &= mask - 1
						}
					}
				}
			}
		}
	}

	r.btcSpotPrice = btcSpotPrice
	r.btcSwapPrice = btcSwapPrice

	// 10. 填充 cf.Universe / cf.Expected / cf.AgedOut / cf.AgedOutReasons
	cf.Universe = colAppendBits(cf.Universe, r.univBits)
	syms.SortByID(cf.Universe)
	for i := 0; i < numRules; i++ {
		cf.Expected[i] = colAppendBits(cf.Expected[i], r.ruleExpBits[i])
		syms.SortByID(cf.Expected[i])
		cf.AgedOut[i] = colAppendBits(cf.AgedOut[i], r.ruleAgedBits[i])
		if agedOutReasons != nil && agedOutReasons[i] != nil {
			cf.AgedOutReasons[i] = agedOutReasons[i]
		} else {
			cf.AgedOutReasons[i] = nil
		}
	}

	decision, err = engine.EvaluateColumns(r.program, cf, state, r.evalOpts)
	return decision, cf, err
}

func (r *simFastRunner) settleDirect(bar period.PeriodBoundaries, decision engine.Decision, params engine.ParamSet) (SettleResult, error) {
	syms := r.session.Symbols
	tbl := r.exec.posBook.SlotTable()
	r.slotTargets = r.slotTargets[:0]
	mktPosByName := func(market string) int {
		for mi, m := range r.markets {
			if m.Market == market {
				return mi
			}
		}
		return -1
	}
	for _, tgt := range decision.Targets {
		var slot uint32
		if s, ok := syms.Lookup(tgt.InstrumentID); ok {
			if mi := mktPosByName(tgt.Market); mi >= 0 {
				slot = r.bookSlot(mi, s)
			} else {
				slot = tbl.Intern(engine.TargetKey(tgt.InstrumentID, tgt.Market))
			}
		} else {
			slot = tbl.Intern(engine.TargetKey(tgt.InstrumentID, tgt.Market))
		}
		r.slotTargets = append(r.slotTargets, position.SlotTarget{
			Slot:   slot,
			Weight: tgt.Weight.Float64(),
			Hold:   tgt.Hold,
		})
	}
	return r.exec.settleSlotClose(
		bar,
		decision,
		r.slotPrices,
		r.slotAdj,
		r.slotFunding,
		r.opts.FundingColumn != "",
		r.slotSuspended,
		r.slotTargets,
		r.btcSpotPrice,
		r.btcSwapPrice,
		params,
	)
}
