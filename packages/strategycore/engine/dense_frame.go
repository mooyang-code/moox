package engine

import (
	"cmp"
	"math"
	"math/bits"
	"slices"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// 上游失败原因码（DenseMarketView.FailCode）。0 表示无上游失败，1~4 为内置原因码，>= 5 映射至 DenseFrame.customFails。
const (
	FailNone      uint8 = 0
	FailFactor    uint8 = 1
	FailSource    uint8 = 2
	FailMarket    uint8 = 3
	FailSuspended uint8 = 4
	failCustomOff uint8 = 5
)

// EvaluateOptions 控制引擎求值的观测与会话复用选项。
type EvaluateOptions struct {
	// Explain 为 false 时跳过展示用 Decision.Items 的构造与排序，保留全部状态字段、Summary、Notes 与 Limits。
	Explain bool
	// Session 非空时复用跨 bar 的符号索引、编译列计划、权重缓存与工作区切片。
	Session *EvalSession
	// FastState 为 true 时，会话在跨 bar 连续仿真期间就地复用 Decision.Targets 缓冲，跳过展示用 Decision.Summary
	//（含 Gross/Net/Cash/Turnover、Rules 统计与 Notes）构造，并将 State.Targets、RuleState.Held 与批次止损峰值回写延迟至
	// 仿真结束时调用 EvalSession.MaterializeState 一次性物化（仅限不保留中间 Decision 的纯离线回放）。
	FastState bool
}

type denseSymWeight struct {
	sym    uint32
	weight quant.Decimal
}

// denseBatchItem 是纯值类型（零指针，Go 分配在 noscan span，不触发 GC 扫描）的定长批次成员。
type denseBatchItem struct {
	weight   quant.Decimal
	priceVal float64
	peakVal  float64
	entryBar int64
	sym      uint32
	hasEntry bool
}

type densePeakUndo struct {
	items    []denseBatchItem
	idx      int
	priceVal float64
	peakVal  float64
	entryBar int64
	hasEntry bool
}

// SymbolIndex 将标的 ID 映射为连续连续下标 uint32（支持实盘 T=1 长运行动态追加新标的），
// 并为每个（标的, 市场）分配确定目标槽位 TargetSlot。
type SymbolIndex struct {
	ids        []string
	byID       map[string]uint32
	alphaRank  []uint32 // alphaRank[symIdx] 为按标的 ID 字典序的排名（0..Len-1），动态追加时惰性重算
	maxID      string   // 当前已登记标的中的最大字典序 ID，用于 O(1) 判定新追加标的能否直接排末尾
	alphaOK    bool
	markets    []string // 按 marketRank 升序排列的市场名
	mktByID    map[string]uint8
	targetKeys [][]string // targetKeys[mIdx][symIdx] 缓存 TargetKey(ids[symIdx], markets[mIdx])，消除每期字符串拼接分配
}

// NewSymbolIndex 构造连续标的与市场索引。markets 按 marketRank 升序去重固定，initialIDs 可为空。
func NewSymbolIndex(markets []string, initialIDs []string) *SymbolIndex {
	uniqMkts := make([]string, 0, len(markets))
	mktSeen := make(map[string]struct{}, len(markets))
	for _, m := range markets {
		if m == "" {
			continue
		}
		if _, ok := mktSeen[m]; ok {
			continue
		}
		mktSeen[m] = struct{}{}
		uniqMkts = append(uniqMkts, m)
	}
	sort.Slice(uniqMkts, func(i, j int) bool {
		if marketRank(uniqMkts[i]) != marketRank(uniqMkts[j]) {
			return marketRank(uniqMkts[i]) < marketRank(uniqMkts[j])
		}
		return uniqMkts[i] < uniqMkts[j]
	})
	mktByID := make(map[string]uint8, len(uniqMkts))
	for i, m := range uniqMkts {
		mktByID[m] = uint8(i)
	}
	s := &SymbolIndex{
		ids:        make([]string, 0, len(initialIDs)),
		byID:       make(map[string]uint32, len(initialIDs)),
		markets:    uniqMkts,
		mktByID:    mktByID,
		targetKeys: make([][]string, len(uniqMkts)),
		alphaOK:    true,
	}
	for _, id := range initialIDs {
		s.Intern(id)
	}
	return s
}

// Intern 返回标的的连续下标，若尚未登记则动态追加到末尾。
func (s *SymbolIndex) Intern(id string) uint32 {
	if idx, ok := s.byID[id]; ok {
		return idx
	}
	idx := uint32(len(s.ids))
	if idx > 0 && s.alphaOK && id < s.maxID {
		s.alphaOK = false
	}
	if idx == 0 || id > s.maxID {
		s.maxID = id
	}
	s.ids = append(s.ids, id)
	s.byID[id] = idx
	if s.alphaOK {
		s.alphaRank = append(s.alphaRank, idx)
	}
	return idx
}

// TargetKey 返回缓存的 TargetKey(ids[symIdx], markets[mIdx])，首次访问时按需填充，热路径零堆分配。
func (s *SymbolIndex) TargetKey(symIdx uint32, mIdx uint8) string {
	keys := s.targetKeys[mIdx]
	if int(symIdx) >= len(keys) {
		n := len(s.ids)
		if cap(keys) < n {
			next := make([]string, n, max(n, cap(keys)*2))
			copy(next, keys)
			keys = next
		} else {
			keys = keys[:n]
		}
		s.targetKeys[mIdx] = keys
	}
	if k := keys[symIdx]; k != "" {
		return k
	}
	k := TargetKey(s.ids[symIdx], s.markets[mIdx])
	keys[symIdx] = k
	return k
}

// TargetKeyOf 按市场名返回缓存的 TargetKey；未登记市场名时退回实时拼接。
func (s *SymbolIndex) TargetKeyOf(symIdx uint32, market string) string {
	if mIdx, ok := s.mktByID[market]; ok {
		return s.TargetKey(symIdx, mIdx)
	}
	return TargetKey(s.ids[symIdx], market)
}

// Lookup 查询标的的连续下标。
func (s *SymbolIndex) Lookup(id string) (uint32, bool) {
	idx, ok := s.byID[id]
	return idx, ok
}

// ID 返回连续下标对应的标的 ID。
func (s *SymbolIndex) ID(idx uint32) string { return s.ids[idx] }

// Len 返回当前已登记的标的总数。
func (s *SymbolIndex) Len() int { return len(s.ids) }

// NumMarkets 返回已登记的市场数。
func (s *SymbolIndex) NumMarkets() int { return len(s.markets) }

// MarketIndex 返回市场名对应的连续下标。
func (s *SymbolIndex) MarketIndex(market string) (uint8, bool) {
	idx, ok := s.mktByID[market]
	return idx, ok
}

// MarketName 返回市场下标对应的市场名。
func (s *SymbolIndex) MarketName(idx uint8) string { return s.markets[idx] }

// TargetSlot 返回（标的, 市场）的确定目标槽位编号。
func (s *SymbolIndex) TargetSlot(symIdx uint32, marketIdx uint8) uint32 {
	return symIdx*uint32(len(s.markets)) + uint32(marketIdx)
}

// SplitTargetSlot 将目标槽位拆回（标的下标, 市场下标）。
func (s *SymbolIndex) SplitTargetSlot(slot uint32) (uint32, uint8) {
	m := uint32(len(s.markets))
	return slot / m, uint8(slot % m)
}

// AlphaRank 返回标的的字典序排名（0..Len-1），供排序与平分打破零字符串比较。
func (s *SymbolIndex) AlphaRank(symIdx uint32) uint32 {
	if !s.alphaOK {
		s.rebuildAlphaRank()
	}
	return s.alphaRank[symIdx]
}

// CompareTargetSlots 按与 lessKey 严格一致的顺序（标的 ID 升序，其次 marketRank 升序）比较两个目标槽位。
func (s *SymbolIndex) CompareTargetSlots(a, b uint32) int {
	if !s.alphaOK {
		s.rebuildAlphaRank()
	}
	symA, mktA := s.SplitTargetSlot(a)
	symB, mktB := s.SplitTargetSlot(b)
	ra, rb := s.alphaRank[symA], s.alphaRank[symB]
	if ra != rb {
		if ra < rb {
			return -1
		}
		return 1
	}
	if mktA != mktB {
		if mktA < mktB {
			return -1
		}
		return 1
	}
	return 0
}

func (s *SymbolIndex) rebuildAlphaRank() {
	n := len(s.ids)
	order := make([]uint32, n)
	for i := range order {
		order[i] = uint32(i)
	}
	ids := s.ids
	slices.SortFunc(order, func(a, b uint32) int { return cmp.Compare(ids[a], ids[b]) })
	if cap(s.alphaRank) < n {
		s.alphaRank = make([]uint32, n)
	} else {
		s.alphaRank = s.alphaRank[:n]
	}
	for rank, sym := range order {
		s.alphaRank[sym] = uint32(rank)
	}
	s.alphaOK = true
}

// SortByID 将连续标的下标切片按标的 ID 字典序升序排列（已有序时 O(N) 零分配快路径）。
func (s *SymbolIndex) SortByID(syms []uint32) {
	s.sortByID(syms)
}

func (s *SymbolIndex) sortByID(syms []uint32) {
	if len(syms) <= 1 {
		return
	}
	if !s.alphaOK {
		s.rebuildAlphaRank()
	}
	ranks := s.alphaRank
	// 常见有序快路径检查
	sorted := true
	for i := 1; i < len(syms); i++ {
		if ranks[syms[i-1]] > ranks[syms[i]] {
			sorted = false
			break
		}
	}
	if sorted {
		return
	}
	slices.SortFunc(syms, func(a, b uint32) int { return cmp.Compare(ranks[a], ranks[b]) })
}

// ---------- 位图工具（纯栈/预分配，零堆分配） ----------

func bitWords(n int) int { return (n + 63) >> 6 }

func ensureBits(buf []uint64, n int) []uint64 {
	words := bitWords(n)
	if cap(buf) < words {
		buf = make([]uint64, words)
	} else {
		buf = buf[:words]
		clear(buf)
	}
	return buf
}

func ensureFloatSlice(buf []float64, n int) []float64 {
	if cap(buf) < n {
		buf = make([]float64, n)
	} else {
		buf = buf[:n]
	}
	return buf
}

func ensureUint8Slice(buf []uint8, n int) []uint8 {
	if cap(buf) < n {
		buf = make([]uint8, n)
	} else {
		buf = buf[:n]
		clear(buf)
	}
	return buf
}

func setBit(bits []uint64, idx uint32) {
	bits[idx>>6] |= 1 << (idx & 63)
}

func hasBit(bits []uint64, idx uint32) bool {
	w := int(idx >> 6)
	return w < len(bits) && (bits[w]&(1<<(idx&63))) != 0
}

func appendBitsToSlice(dst []uint32, bs []uint64) []uint32 {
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

func popCountBits(bs []uint64) int {
	total := 0
	for _, w := range bs {
		total += bits.OnesCount64(w)
	}
	return total
}

// ---------- 预编译连续列计划（DenseSchema） ----------

type exprPlan struct {
	expr        *dsl.Expression
	curCols     []int32     // 下标对应 expr.Columns -> DenseSchema.AllCols
	prevCols    []int32     // 下标对应 expr.PreviousColumns -> DenseSchema.PrevCols
	paramCols   []int32     // 下标对应 expr.ParamRefs -> DenseSchema.ParamRefs
	normalizers []*exprPlan // 下标对应 expr.Normalizers
}

type ruleDensePlan struct {
	ruleIdx          int
	rule             *dsl.CompiledRule
	ruleMarket       string
	budgetStr        string          // 预格式化的 Weight.Total.String()，避免每期重复格式化
	holdingOffsets   []int           // 预排序的 holding.BatchKeys()
	holdingBudgets   []quant.Decimal // 预计算的单批预算分配（与 holdingOffsets 对齐）
	cols             []int32         // rule.Columns() -> AllCols
	prevCols         []int32         // rule.PreviousColumns() -> PrevCols
	prevFailCols     []int32         // rule.PreviousColumns() -> AllCols（用于查 FailCode）
	heldCols         []int32         // heldColumns(rule) 当期列 -> AllCols
	heldPrevCols     []int32         // heldColumns(rule) 上一根列 -> PrevCols
	heldPrevFailCols []int32         // heldColumns(rule) 上一根列 -> AllCols
	groupCol         int32
	weightCol        int32
	stopCloseCol     int32
	stopHighCol      int32
	stopLowCol       int32
	filter           *exprPlan
	score            *exprPlan
	selectWhere      *exprPlan
	filterAfter      *exprPlan
	thenScore        *exprPlan
	holdEntry        *exprPlan
	holdExit         *exprPlan
	scale            *exprPlan
}

// DenseSchema 是按 *dsl.Program 一次性预编译的连续列/参数/规则索引表，热路径零列名哈希查找。
type DenseSchema struct {
	Program    *dsl.Program
	AllCols    []string
	ColByName  map[string]int32
	PrevCols   []string
	PrevByName map[string]int32
	PrevToAll  []int32
	ParamRefs  []dsl.ParamRef
	ParamByKey map[[2]string]int32
	RulePlans  []ruleDensePlan
	RuleByID   map[string]int
}

// NewDenseSchema 从已编译的策略程序构建连续列索引表。
func NewDenseSchema(program *dsl.Program) *DenseSchema {
	colSet := make(map[string]struct{}, len(program.Columns)+len(program.PreviousColumns))
	for _, c := range program.Columns {
		colSet[c] = struct{}{}
	}
	for _, c := range program.PreviousColumns {
		colSet[c] = struct{}{}
	}
	for i := range program.Rules {
		r := &program.Rules[i]
		for _, c := range r.Columns() {
			colSet[c] = struct{}{}
		}
		for _, c := range r.PreviousColumns() {
			colSet[c] = struct{}{}
		}
		for _, c := range r.Rule.StopColumns() {
			colSet[c] = struct{}{}
		}
		for _, c := range r.Rule.DirectColumns() {
			colSet[c] = struct{}{}
		}
	}
	allCols := sortedSet(colSet)
	colByName := make(map[string]int32, len(allCols))
	for i, c := range allCols {
		colByName[c] = int32(i)
	}
	prevCols := append([]string(nil), program.PreviousColumns...)
	prevByName := make(map[string]int32, len(prevCols))
	prevToAll := make([]int32, len(prevCols))
	for i, c := range prevCols {
		prevByName[c] = int32(i)
		prevToAll[i] = colByName[c]
	}
	paramRefs := append([]dsl.ParamRef(nil), program.ParamRefs...)
	paramByKey := make(map[[2]string]int32, len(paramRefs))
	for i, ref := range paramRefs {
		paramByKey[[2]string{ref.Member, ref.Name}] = int32(i)
	}

	s := &DenseSchema{
		Program:    program,
		AllCols:    allCols,
		ColByName:  colByName,
		PrevCols:   prevCols,
		PrevByName: prevByName,
		PrevToAll:  prevToAll,
		ParamRefs:  paramRefs,
		ParamByKey: paramByKey,
		RulePlans:  make([]ruleDensePlan, len(program.Rules)),
		RuleByID:   make(map[string]int, len(program.Rules)),
	}
	mode := program.Strategy.Market
	for i := range program.Rules {
		r := &program.Rules[i]
		s.RuleByID[r.Rule.ID] = i
		cols := r.Columns()
		pCols := r.PreviousColumns()
		hCols, hPCols := heldColumns(r)
		rp := ruleDensePlan{
			ruleIdx:          i,
			rule:             r,
			ruleMarket:       dsl.RuleMarket(mode, r.Rule),
			budgetStr:        r.Rule.Weight.Total.String(),
			cols:             s.resolveCols(cols),
			prevCols:         s.resolvePrevCols(pCols),
			prevFailCols:     s.resolveCols(pCols),
			heldCols:         s.resolveCols(hCols),
			heldPrevCols:     s.resolvePrevCols(hPCols),
			heldPrevFailCols: s.resolveCols(hPCols),
			groupCol:         -1,
			weightCol:        -1,
			stopCloseCol:     -1,
			stopHighCol:      -1,
			stopLowCol:       -1,
			filter:           s.buildExprPlan(r.Filter),
			score:            s.buildExprPlan(r.Score),
			selectWhere:      s.buildExprPlan(r.SelectWhere),
			filterAfter:      s.buildExprPlan(r.FilterAfter),
			thenScore:        s.buildExprPlan(r.ThenScore),
			holdEntry:        s.buildExprPlan(r.HoldEntry),
			holdExit:         s.buildExprPlan(r.HoldExit),
			scale:            s.buildExprPlan(r.Scale),
		}
		if r.Rule.Select.Group != nil {
			if idx, ok := colByName[r.Rule.Select.Group.By]; ok {
				rp.groupCol = idx
			}
		}
		if r.Rule.Weight.Method == dsl.WeightMethodColumn && r.Rule.Weight.Column != "" {
			if idx, ok := colByName[r.Rule.Weight.Column]; ok {
				rp.weightCol = idx
			}
		}
		if r.Rule.Holding != nil {
			batchKeys := r.Rule.Holding.BatchKeys()
			sortedOffsets := make([]int, len(batchKeys))
			copy(sortedOffsets, batchKeys)
			sort.Ints(sortedOffsets)
			rp.holdingOffsets = sortedOffsets
			rp.holdingBudgets = quant.DivideStableSlice(r.Rule.Weight.Total, len(sortedOffsets), nil)
		}
		if r.Rule.Stop != nil {
			if idx, ok := colByName["close"]; ok {
				rp.stopCloseCol = idx
			}
			if r.Rule.Stop.Price == dsl.StopPriceExtreme {
				if idx, ok := colByName["high"]; ok {
					rp.stopHighCol = idx
				}
				if idx, ok := colByName["low"]; ok {
					rp.stopLowCol = idx
				}
			}
		}
		s.RulePlans[i] = rp
	}
	return s
}

func (s *DenseSchema) resolveCols(names []string) []int32 {
	if len(names) == 0 {
		return nil
	}
	out := make([]int32, len(names))
	for i, name := range names {
		if idx, ok := s.ColByName[name]; ok {
			out[i] = idx
		} else {
			out[i] = -1
		}
	}
	return out
}

func (s *DenseSchema) resolvePrevCols(names []string) []int32 {
	if len(names) == 0 {
		return nil
	}
	out := make([]int32, len(names))
	for i, name := range names {
		if idx, ok := s.PrevByName[name]; ok {
			out[i] = idx
		} else {
			out[i] = -1
		}
	}
	return out
}

func (s *DenseSchema) buildExprPlan(expr *dsl.Expression) *exprPlan {
	if expr == nil {
		return nil
	}
	p := &exprPlan{
		expr:      expr,
		curCols:   s.resolveCols(expr.Columns),
		prevCols:  s.resolvePrevCols(expr.PreviousColumns),
		paramCols: make([]int32, len(expr.ParamRefs)),
	}
	for i, ref := range expr.ParamRefs {
		if idx, ok := s.ParamByKey[[2]string{ref.Member, ref.Name}]; ok {
			p.paramCols[i] = idx
		} else {
			p.paramCols[i] = -1
		}
	}
	if len(expr.Normalizers) > 0 {
		p.normalizers = make([]*exprPlan, len(expr.Normalizers))
		for i, norm := range expr.Normalizers {
			p.normalizers[i] = s.buildExprPlan(norm.Inner)
		}
	}
	return p
}

// ---------- 三态位图高速市场视图与高速列帧 ----------

// DenseMarketView 是一个市场（或选币池视图）在本根的连续列数组与三态位图：
//   - RowPresent：位 s=1 表示标的 s 本期有行；
//   - ColPresent[c] / PrevColPresent[pc]：位 s=1 表示标的 s 在该列有值（RowPresent=1 且 ColPresent=0 即“有行缺列”）；
//   - FailCode[c][s]：0 表示无上游失败，非 0 为上游失败原因码（Factor/Source/Market/Suspended/自定义）。
type DenseMarketView struct {
	RowPresent          []uint64
	ColPresent          [][]uint64
	ColValues           [][]float64
	PrevColPresent      [][]uint64
	PrevColValues       [][]float64
	FailCode            [][]uint8
	ParamValues         [][]float64
	AgedOut             []uint64
	AnyFail             []uint64
	HasFreezableFail    []uint64 // 该市场内至少有一条 FailedMarket 或 FailedSuspended 证据
	HasNonFreezableFail []uint64 // 该市场内存在非 market/suspended 的失败证据
	HasMarketDown       bool
}

// Reset 重置并按 (numSyms, numCols, numPrevCols, numParams) 复用底层切片缓冲。
func (v *DenseMarketView) Reset(numSyms, numCols, numPrevCols, numParams int) {
	v.RowPresent = ensureBits(v.RowPresent, numSyms)
	v.AgedOut = ensureBits(v.AgedOut, numSyms)
	v.AnyFail = ensureBits(v.AnyFail, numSyms)
	v.HasFreezableFail = ensureBits(v.HasFreezableFail, numSyms)
	v.HasNonFreezableFail = ensureBits(v.HasNonFreezableFail, numSyms)
	v.HasMarketDown = false

	if cap(v.ColPresent) < numCols {
		v.ColPresent = make([][]uint64, numCols)
		v.ColValues = make([][]float64, numCols)
		v.FailCode = make([][]uint8, numCols)
	} else {
		v.ColPresent = v.ColPresent[:numCols]
		v.ColValues = v.ColValues[:numCols]
		v.FailCode = v.FailCode[:numCols]
	}
	for c := 0; c < numCols; c++ {
		v.ColPresent[c] = ensureBits(v.ColPresent[c], numSyms)
		v.ColValues[c] = ensureFloatSlice(v.ColValues[c], numSyms)
		clear(v.ColValues[c])
		v.FailCode[c] = ensureUint8Slice(v.FailCode[c], numSyms)
	}

	if cap(v.PrevColPresent) < numPrevCols {
		v.PrevColPresent = make([][]uint64, numPrevCols)
		v.PrevColValues = make([][]float64, numPrevCols)
	} else {
		v.PrevColPresent = v.PrevColPresent[:numPrevCols]
		v.PrevColValues = v.PrevColValues[:numPrevCols]
	}
	for pc := 0; pc < numPrevCols; pc++ {
		v.PrevColPresent[pc] = ensureBits(v.PrevColPresent[pc], numSyms)
		v.PrevColValues[pc] = ensureFloatSlice(v.PrevColValues[pc], numSyms)
		clear(v.PrevColValues[pc])
	}

	if cap(v.ParamValues) < numParams {
		v.ParamValues = make([][]float64, numParams)
	} else {
		v.ParamValues = v.ParamValues[:numParams]
	}
	nan := math.NaN()
	for p := 0; p < numParams; p++ {
		col := ensureFloatSlice(v.ParamValues[p], numSyms)
		for i := range col {
			col[i] = nan
		}
		v.ParamValues[p] = col
	}
}

// SetRowPresent 标记标的本期有行。
func (v *DenseMarketView) SetRowPresent(sym uint32) { setBit(v.RowPresent, sym) }

// SetColValue 写入标的在指定当期列的值并置位 ColPresent。
func (v *DenseMarketView) SetColValue(colIdx int32, sym uint32, val float64) {
	if colIdx < 0 {
		return
	}
	setBit(v.ColPresent[colIdx], sym)
	v.ColValues[colIdx][sym] = val
}

// SetPrevColValue 写入标的在指定上一根列的值并置位 PrevColPresent。
func (v *DenseMarketView) SetPrevColValue(prevColIdx int32, sym uint32, val float64) {
	if prevColIdx < 0 {
		return
	}
	setBit(v.PrevColPresent[prevColIdx], sym)
	v.PrevColValues[prevColIdx][sym] = val
}

// SetFail 写入标的在指定列的上游失败原因码。
func (v *DenseMarketView) SetFail(colIdx int32, sym uint32, code uint8) {
	if code == FailNone {
		return
	}
	if colIdx >= 0 {
		v.FailCode[colIdx][sym] = code
	}
	setBit(v.AnyFail, sym)
	if code == FailMarket || code == FailSuspended {
		setBit(v.HasFreezableFail, sym)
	} else {
		setBit(v.HasNonFreezableFail, sym)
	}
	if code == FailMarket {
		v.HasMarketDown = true
	}
}

// SetParam 写入标的在指定参数槽上的值。
func (v *DenseMarketView) SetParam(paramIdx int32, sym uint32, val float64) {
	if paramIdx < 0 {
		return
	}
	v.ParamValues[paramIdx][sym] = val
}

// DenseFrame 是单根 bar 的高速列输入帧：无 map 热路径，支持 MooLab 直接按列装配或由 Frame 转换构造。
type DenseFrame struct {
	BarEnd         time.Time
	BarIndex       int64
	Symbols        *SymbolIndex
	Schema         *DenseSchema
	Markets        []DenseMarketView // 按 Symbols 市场下标索引
	Universe       []uint32          // 基础集合 U（按 ID 升序）
	Expected       [][]uint32        // [ruleIdx] 规则预期集合 E(r)（按 ID 升序）
	AgedOut        [][]uint32        // [ruleIdx] 年龄剔除集合 G(r)
	AgedOutReasons []map[uint32]string
	Holdings       map[string]HoldingClock

	customFails []string
	// rawPairFrame 仅在配对策略由 Frame 转换进入时保留原始帧（配对策略另行构造合成配对帧）。
	rawPairFrame *Frame
}

// EncodeFail 将失败原因串编码为紧凑 uint8 原因码（内置 4 类零分配，自定义字符串登记到 customFails）。
func (df *DenseFrame) EncodeFail(reason string) uint8 {
	switch reason {
	case "":
		return FailNone
	case FailedFactor:
		return FailFactor
	case FailedSource:
		return FailSource
	case FailedMarket:
		return FailMarket
	case FailedSuspended:
		return FailSuspended
	default:
		for i, existing := range df.customFails {
			if existing == reason {
				return failCustomOff + uint8(i)
			}
		}
		if len(df.customFails) >= 255-int(failCustomOff) {
			panic("engine: 单根自定义失败原因种类超过 250 上限")
		}
		code := failCustomOff + uint8(len(df.customFails))
		df.customFails = append(df.customFails, reason)
		return code
	}
}

// DecodeFail 将 uint8 失败原因码还原为原始字符串。
func (df *DenseFrame) DecodeFail(code uint8) string {
	switch code {
	case FailNone:
		return ""
	case FailFactor:
		return FailedFactor
	case FailSource:
		return FailedSource
	case FailMarket:
		return FailedMarket
	case FailSuspended:
		return FailedSuspended
	default:
		idx := int(code - failCustomOff)
		if idx >= 0 && idx < len(df.customFails) {
			return df.customFails[idx]
		}
		return ""
	}
}

// ---------- 跨 bar 复用会话（EvalSession） ----------

// EvalSession 持有跨 bar 可复用的可复用工作区、符号索引、权重记忆化表与截面缓存。
// 单线程/单 worker 独享，不可并发共享。
type EvalSession struct {
	Program *dsl.Program
	Schema  *DenseSchema
	Symbols *SymbolIndex

	frame       DenseFrame
	evalCtx     denseEvalCtx
	poolView    DenseMarketView
	rowMarket   []uint8    // rowMarket[sym] = 选定市场下标+1（0 表示无行）
	availBits   [][]uint64 // availBits[mktIdx] 位图：标的在该市场本期是否可用
	shortNoRow  [][]uint64 // shortNoRow[ruleIdx] 位图：空头规则按无行处理的持仓
	ruleViewID  []int
	ruleView    []*DenseMarketView
	ruleExpBuf  [][]uint32 // 经 restrictShortCandidates / ruleMarketViews 调整后的预期集合
	ruleAgedBuf [][]uint32 // 经调整后的年龄剔除集合
	hasRuleMkt  []bool
	partitions  []denseRuleSets

	// 跨规则截面 rank/zscore 单 bar 缓存
	normCache normCache
	// equal/rank 权重记忆化缓存
	weights weightMemo

	// 排序与求值复用的 scratch 缓冲
	sortPairs      []symFloat
	sortTmp        []symFloat
	rankBuf        []int32
	passedBuf      []uint32
	liveBuf        []uint32
	orderedBuf     []uint32
	whereBuf       []uint32
	thenBuf        []uint32
	selectKeptBuf  []uint32
	selectOutBuf   []uint32
	subjBits       []uint64
	frozenBits     []uint64
	frozenExpBits  [][]uint64
	frozenAgedBits [][]uint64
	frozenHeldBits [][]uint64
	tmpBits1       []uint64
	tmpBits2       []uint64
	tmpBits3       []uint64
	holdFilterBits []uint64
	holdHeldBits   []uint64
	holdExitedBits []uint64

	normPool     [][]float64
	normUsed     int
	normColsPool [][][]float64
	normColsUsed int
	bitPool      [][]uint64
	bitUsed      int

	// 复用表达式绑定切片（零每期 DenseBindings 切片分配）
	evalBind   dsl.DenseBindings
	filterBind dsl.DenseBindings
	whereBind  dsl.DenseBindings
	afterBind  dsl.DenseBindings
	scaleBind  dsl.DenseBindings
	entryBind  dsl.DenseBindings
	exitBind   dsl.DenseBindings

	// 配对策略复用的合成单市场子会话与程序副本（避免每根重建 DenseSchema 与 SymbolIndex）
	pairProgram *dsl.Program
	pairSession *EvalSession

	// 零 map 分配的持仓/批次累加/单市场组合合成与列配权工作区
	heldSyms          []uint32
	batchWeights      []quant.Decimal
	batchEpoch        []uint32
	batchBits         []uint64
	batchSyms         []uint32
	batchCurEpoch     uint32
	holdingWeightsBuf []denseSymWeight
	ruleWeightsBuf    []denseSymWeight
	rebuildBuf        []int
	contribVals       []quant.Decimal
	contribEpoch      []uint32
	contribBits       []uint64
	contribSyms       []uint32
	contribCurEpoch   uint32
	colPosSyms        []uint32
	colPosVals        []float64
	colShares         []quant.Decimal
	capSliceBuf       []quant.Decimal

	// FastState 模式跨 bar 复用的目标与双缓冲 prevTargets（退出前由 MaterializeState 一次性物化为 State.Targets）
	targetsBuf         []Target
	targetSymsBuf      []uint32
	prevTargetVals     []quant.Decimal
	prevTargetEpoch    []uint32
	prevTargetSyms     []uint32
	prevTargetCurEpoch uint32
	nextTargetVals     []quant.Decimal
	nextTargetEpoch    []uint32
	nextTargetSyms     []uint32
	nextTargetCurEpoch uint32
	prevTargetsMkt     string
	prevTargetsValid   bool
	peakUndo           []densePeakUndo

	// FastState 模式双缓冲（消除每根 batches/held/stateRules/summaryRules/batchItems 堆分配）
	fastParity      int
	batchSliceBuf   [2][][]HoldingBatch
	batchItemsPool  [][][2][]denseBatchItem // [ruleIdx][offsetIdx][bank]
	rawItemsScratch []denseBatchItem
	heldSymsBuf     [2][][]uint32
	stateRulesBuf   [2]map[string]RuleState
	summaryRulesBuf map[string]RuleSummary
}

// NewEvalSession 为指定已编译策略创建跨 bar 复用的高速求值会话。
func NewEvalSession(program *dsl.Program) *EvalSession {
	schema := NewDenseSchema(program)
	var mkts []string
	if !program.Strategy.Market.IsZero() {
		mkts = program.Strategy.Market.Markets()
	}
	return &EvalSession{
		Program: program,
		Schema:  schema,
		Symbols: NewSymbolIndex(mkts, nil),
		weights: newWeightMemo(),
	}
}

func (s *EvalSession) resetBarScratch(numSyms int) {
	s.normCache.reset()
	s.normUsed = 0
	s.normColsUsed = 0
	s.bitUsed = 0
	s.peakUndo = s.peakUndo[:0]
	if cap(s.rankBuf) < numSyms {
		s.rankBuf = make([]int32, numSyms)
	} else {
		s.rankBuf = s.rankBuf[:numSyms]
		clear(s.rankBuf)
	}
}

func (s *EvalSession) getBatchItemsBuf(ruleIdx, offsetIdx int, bank uint8, needCap int) []denseBatchItem {
	numRules := len(s.Schema.RulePlans)
	if len(s.batchItemsPool) < numRules {
		next := make([][][2][]denseBatchItem, numRules)
		copy(next, s.batchItemsPool)
		s.batchItemsPool = next
	}
	numOffsets := len(s.Schema.RulePlans[ruleIdx].holdingOffsets)
	if offsetIdx < 0 || offsetIdx >= numOffsets {
		return make([]denseBatchItem, 0, needCap)
	}
	if len(s.batchItemsPool[ruleIdx]) < numOffsets {
		next := make([][2][]denseBatchItem, numOffsets)
		copy(next, s.batchItemsPool[ruleIdx])
		s.batchItemsPool[ruleIdx] = next
	}
	buf := s.batchItemsPool[ruleIdx][offsetIdx][bank&1]
	if cap(buf) < needCap {
		buf = make([]denseBatchItem, 0, max(needCap, cap(buf)*2))
	} else {
		buf = buf[:0]
	}
	return buf
}

func (s *EvalSession) putBatchItemsBuf(ruleIdx, offsetIdx int, bank uint8, buf []denseBatchItem) {
	if ruleIdx >= 0 && ruleIdx < len(s.batchItemsPool) && offsetIdx >= 0 && offsetIdx < len(s.batchItemsPool[ruleIdx]) {
		s.batchItemsPool[ruleIdx][offsetIdx][bank&1] = buf
	}
}

func (s *EvalSession) rollbackPeakUndo() {
	for i := len(s.peakUndo) - 1; i >= 0; i-- {
		u := s.peakUndo[i]
		u.items[u.idx].hasEntry = u.hasEntry
		u.items[u.idx].priceVal = u.priceVal
		u.items[u.idx].peakVal = u.peakVal
		u.items[u.idx].entryBar = u.entryBar
	}
	s.peakUndo = s.peakUndo[:0]
}

func (s *EvalSession) allocNormCols(n int) [][]float64 {
	if s.normColsUsed >= len(s.normColsPool) {
		s.normColsPool = append(s.normColsPool, make([][]float64, n))
	}
	cols := s.normColsPool[s.normColsUsed]
	if cap(cols) < n {
		cols = make([][]float64, n)
	} else {
		cols = cols[:n]
	}
	s.normColsPool[s.normColsUsed] = cols
	s.normColsUsed++
	return cols
}

func (s *EvalSession) ensureTargetBuffers(numSyms int) {
	growDec := func(buf []quant.Decimal) []quant.Decimal {
		if len(buf) >= numSyms {
			return buf
		}
		if cap(buf) >= numSyms {
			return buf[:numSyms]
		}
		next := make([]quant.Decimal, numSyms, max(numSyms, cap(buf)*2))
		copy(next, buf)
		return next
	}
	growU32 := func(buf []uint32) []uint32 {
		if len(buf) >= numSyms {
			return buf
		}
		if cap(buf) >= numSyms {
			return buf[:numSyms]
		}
		next := make([]uint32, numSyms, max(numSyms, cap(buf)*2))
		copy(next, buf)
		return next
	}
	s.prevTargetVals = growDec(s.prevTargetVals)
	s.prevTargetEpoch = growU32(s.prevTargetEpoch)
	s.nextTargetVals = growDec(s.nextTargetVals)
	s.nextTargetEpoch = growU32(s.nextTargetEpoch)
}

func (s *EvalSession) materializeTargetsMap() map[string]quant.Decimal {
	if s == nil || !s.prevTargetsValid {
		return nil
	}
	mIdx, hasMktIdx := s.Symbols.MarketIndex(s.prevTargetsMkt)
	out := make(map[string]quant.Decimal, len(s.prevTargetSyms))
	ep := s.prevTargetCurEpoch
	for _, sym := range s.prevTargetSyms {
		if int(sym) >= len(s.prevTargetEpoch) || s.prevTargetEpoch[sym] != ep {
			continue
		}
		var key string
		if hasMktIdx {
			key = s.Symbols.TargetKey(sym, mIdx)
		} else {
			key = TargetKey(s.Symbols.ID(sym), s.prevTargetsMkt)
		}
		out[key] = s.prevTargetVals[sym]
	}
	return out
}

// IsTargetHeld 报告指定市场与标的下标在上一期（含 FastState 未物化态）是否持有非零目标（零分配、只读无副作用）。
func (s *EvalSession) IsTargetHeld(state State, market string, sym uint32) bool {
	if s != nil && s.prevTargetsValid {
		if s.prevTargetsMkt != market {
			return false
		}
		return int(sym) < len(s.prevTargetEpoch) && s.prevTargetEpoch[sym] == s.prevTargetCurEpoch && !s.prevTargetVals[sym].IsZero()
	}
	if len(state.Targets) == 0 {
		return false
	}
	id := s.Symbols.ID(sym)
	var key string
	if mIdx, ok := s.Symbols.MarketIndex(market); ok {
		key = s.Symbols.TargetKey(sym, mIdx)
	} else {
		key = TargetKey(id, market)
	}
	w, ok := state.Targets[key]
	return ok && !w.IsZero()
}

func (s *EvalSession) materializeTargetsInto(state *State) {
	if s == nil || !s.prevTargetsValid {
		return
	}
	state.Targets = s.materializeTargetsMap()
	s.prevTargetsValid = false
}

// MaterializeState 将 FastState 模式延迟物化的 State.Targets、RuleState.Held 与 HoldingBatch 映射一次性回写到 state，
// 使终态与普通模式逐位一致。未启用 FastState 或已物化时为零开销空操作。
func (s *EvalSession) MaterializeState(state *State) {
	if s == nil || state == nil {
		return
	}
	s.materializeTargetsInto(state)
	if len(state.Rules) == 0 {
		return
	}
	// 脱离 session 复用缓冲，避免后续复用会话时覆盖调用方持有的终态。
	freshRules := make(map[string]RuleState, len(state.Rules))
	for ruleID, rs := range state.Rules {
		if rs.heldDirty {
			syms := rs.heldSymsIdx
			if syms == nil {
				syms = s.Symbols
			}
			held := make([]string, len(rs.heldSyms))
			for i, sym := range rs.heldSyms {
				held[i] = syms.ID(sym)
			}
			sort.Strings(held)
			rs.Held = held
			rs.heldSyms = nil
			rs.heldDirty = false
		}
		if len(rs.Batches) > 0 {
			batches := make([]HoldingBatch, len(rs.Batches))
			copy(batches, rs.Batches)
			for i := range batches {
				b := &batches[i]
				if !b.denseDirty {
					continue
				}
				syms := b.denseSyms
				if syms == nil {
					syms = s.Symbols
				}
				bw := make(map[string]quant.Decimal, len(b.dense))
				var entries map[string]StopEntry
				for _, item := range b.dense {
					id := syms.ID(item.sym)
					bw[id] = item.weight
					if item.hasEntry {
						if entries == nil {
							entries = make(map[string]StopEntry, len(b.dense))
						}
						entries[id] = StopEntry{
							Price: formatPrice(item.priceVal),
							Bar:   item.entryBar,
							Peak:  formatPrice(item.peakVal),
						}
					}
				}
				b.BaseWeights = bw
				b.Entries = entries
				b.dense = nil
				b.denseSyms = nil
				b.denseDirty = false
			}
			rs.Batches = batches
		}
		freshRules[ruleID] = rs
	}
	state.Rules = freshRules
}

func (s *EvalSession) allocNormCol(numSyms int) []float64 {
	if s.normUsed >= len(s.normPool) {
		s.normPool = append(s.normPool, make([]float64, numSyms))
	}
	col := ensureFloatSlice(s.normPool[s.normUsed], numSyms)
	s.normPool[s.normUsed] = col
	s.normUsed++
	return col
}

func (s *EvalSession) allocBitset(numSyms int) []uint64 {
	if s.bitUsed >= len(s.bitPool) {
		s.bitPool = append(s.bitPool, make([]uint64, bitWords(numSyms)))
	}
	bs := ensureBits(s.bitPool[s.bitUsed], numSyms)
	s.bitPool[s.bitUsed] = bs
	s.bitUsed++
	return bs
}

// PrepareDenseFrame 重置并返回会话复用的 DenseFrame（零每 bar 市场视图/切片重分配），
// 供 frame.AssembleDenseFrame 或 MooLab 离线装配器在完成标的 Intern 后直接写入列数组与集合。
func (s *EvalSession) PrepareDenseFrame(barEnd time.Time, barIndex int64, holdings map[string]HoldingClock) *DenseFrame {
	df := &s.frame
	df.BarEnd = barEnd
	df.BarIndex = barIndex
	df.Symbols = s.Symbols
	df.Schema = s.Schema
	df.Holdings = holdings
	df.customFails = df.customFails[:0]
	df.rawPairFrame = nil

	numSyms := s.Symbols.Len()
	numMkts := s.Symbols.NumMarkets()
	numCols := len(s.Schema.AllCols)
	numPrev := len(s.Schema.PrevCols)
	numParams := len(s.Schema.ParamRefs)

	if cap(df.Markets) < numMkts {
		df.Markets = make([]DenseMarketView, numMkts)
	} else {
		df.Markets = df.Markets[:numMkts]
	}
	for m := 0; m < numMkts; m++ {
		df.Markets[m].Reset(numSyms, numCols, numPrev, numParams)
	}
	df.Universe = df.Universe[:0]

	numRules := len(s.Schema.RulePlans)
	if cap(df.Expected) < numRules {
		df.Expected = make([][]uint32, numRules)
		df.AgedOut = make([][]uint32, numRules)
		df.AgedOutReasons = make([]map[uint32]string, numRules)
	} else {
		df.Expected = df.Expected[:numRules]
		df.AgedOut = df.AgedOut[:numRules]
		df.AgedOutReasons = df.AgedOutReasons[:numRules]
	}
	for i := 0; i < numRules; i++ {
		df.Expected[i] = df.Expected[i][:0]
		df.AgedOut[i] = df.AgedOut[i][:0]
		if df.AgedOutReasons[i] != nil {
			clear(df.AgedOutReasons[i])
		}
	}
	return df
}

// LoadFrame 将通用 Frame 装载进会话复用的 DenseFrame（支持动态追加新标的）。
func (s *EvalSession) LoadFrame(frame Frame, previous State) *DenseFrame {
	df := &s.frame
	df.BarEnd = frame.BarEnd
	df.BarIndex = frame.BarIndex
	df.Symbols = s.Symbols
	df.Schema = s.Schema
	df.Holdings = frame.Holdings
	df.customFails = df.customFails[:0]
	df.rawPairFrame = nil
	if s.Program.Strategy.HasPairs() {
		fcopy := frame
		df.rawPairFrame = &fcopy
		return df
	}
	return s.loadFrameDirect(frame, previous)
}

func (s *EvalSession) loadFrameDirect(frame Frame, previous State) *DenseFrame {
	df := &s.frame
	df.BarEnd = frame.BarEnd
	df.BarIndex = frame.BarIndex
	df.Symbols = s.Symbols
	df.Schema = s.Schema
	df.Holdings = frame.Holdings
	df.customFails = df.customFails[:0]
	df.rawPairFrame = nil

	// 1. 登记本期涉及的全部标的（Universe、Expected、AgedOut、各市场 Rows/Failed/AgedOut、previous.Targets、previous.Rules.Held）
	syms := s.Symbols
	for _, id := range frame.Universe {
		syms.Intern(id)
	}
	for _, ids := range frame.Expected {
		for _, id := range ids {
			syms.Intern(id)
		}
	}
	for _, ids := range frame.AgedOut {
		for _, id := range ids {
			syms.Intern(id)
		}
	}
	for _, mkt := range syms.markets {
		in := frame.Markets[mkt]
		for id := range in.Rows {
			syms.Intern(id)
		}
		for _, subs := range in.Failed {
			for id := range subs {
				syms.Intern(id)
			}
		}
		for id := range in.AgedOut {
			syms.Intern(id)
		}
	}
	for key := range previous.Targets {
		id, _ := SplitTargetKey(key)
		syms.Intern(id)
	}
	for _, rs := range previous.Rules {
		for _, id := range rs.Held {
			syms.Intern(id)
		}
	}

	numSyms := syms.Len()
	numMkts := syms.NumMarkets()
	numCols := len(s.Schema.AllCols)
	numPrev := len(s.Schema.PrevCols)
	numParams := len(s.Schema.ParamRefs)

	// 2. 重置并填充各市场 DenseMarketView
	if cap(df.Markets) < numMkts {
		df.Markets = make([]DenseMarketView, numMkts)
	} else {
		df.Markets = df.Markets[:numMkts]
	}
	for m := 0; m < numMkts; m++ {
		mktName := syms.markets[m]
		in := frame.Markets[mktName]
		view := &df.Markets[m]
		view.Reset(numSyms, numCols, numPrev, numParams)
		for id, row := range in.Rows {
			sym := syms.byID[id]
			view.SetRowPresent(sym)
			for col, val := range row.Values {
				if cIdx, ok := s.Schema.ColByName[col]; ok {
					view.SetColValue(cIdx, sym, val)
				}
			}
			for col, val := range row.Previous {
				if pIdx, ok := s.Schema.PrevByName[col]; ok {
					view.SetPrevColValue(pIdx, sym, val)
				}
			}
			if numParams > 0 && len(row.Params) > 0 {
				for pIdx, ref := range s.Schema.ParamRefs {
					if mp := row.Params[ref.Member]; mp != nil {
						if val, ok := mp[ref.Name]; ok {
							view.SetParam(int32(pIdx), sym, val)
						}
					}
				}
			}
		}
		for col, subs := range in.Failed {
			cIdx, ok := s.Schema.ColByName[col]
			if !ok {
				cIdx = -1
			}
			for id, reason := range subs {
				sym := syms.byID[id]
				view.SetFail(cIdx, sym, df.EncodeFail(reason))
			}
		}
		for id := range in.AgedOut {
			setBit(view.AgedOut, syms.byID[id])
		}
	}

	// 3. 编码 Universe / Expected / AgedOut / AgedOutReasons
	df.Universe = df.Universe[:0]
	for _, id := range frame.Universe {
		df.Universe = append(df.Universe, syms.byID[id])
	}
	syms.sortByID(df.Universe)

	numRules := len(s.Schema.RulePlans)
	if cap(df.Expected) < numRules {
		df.Expected = make([][]uint32, numRules)
		df.AgedOut = make([][]uint32, numRules)
		df.AgedOutReasons = make([]map[uint32]string, numRules)
	} else {
		df.Expected = df.Expected[:numRules]
		df.AgedOut = df.AgedOut[:numRules]
		df.AgedOutReasons = df.AgedOutReasons[:numRules]
	}
	for i := 0; i < numRules; i++ {
		ruleID := s.Schema.RulePlans[i].rule.Rule.ID
		expSrc := frame.Expected[ruleID]
		exp := df.Expected[i][:0]
		for _, id := range expSrc {
			exp = append(exp, syms.byID[id])
		}
		syms.sortByID(exp)
		df.Expected[i] = exp

		agedSrc := frame.AgedOut[ruleID]
		aged := df.AgedOut[i][:0]
		for _, id := range agedSrc {
			aged = append(aged, syms.byID[id])
		}
		df.AgedOut[i] = aged

		if rawReasons := frame.AgedOutReasons[ruleID]; len(rawReasons) > 0 {
			m := df.AgedOutReasons[i]
			if m == nil {
				m = make(map[uint32]string, len(rawReasons))
			} else {
				clear(m)
			}
			for id, reason := range rawReasons {
				if sym, ok := syms.Lookup(id); ok {
					m[sym] = reason
				}
			}
			df.AgedOutReasons[i] = m
		} else {
			df.AgedOutReasons[i] = nil
		}
	}
	return df
}

// copySliceReuse 将 src 复制到 dst 复用的切片里。
func copyU32Slice(dst, src []uint32) []uint32 {
	if cap(dst) < len(src) {
		dst = make([]uint32, len(src))
	} else {
		dst = dst[:len(src)]
	}
	copy(dst, src)
	return dst
}
