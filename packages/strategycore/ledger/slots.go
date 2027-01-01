package ledger

import (
	"math"
	"math/bits"
	"slices"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
)

// SlotTable 维护账本持仓键（engine.TargetKey）到连续槽位下标 uint32 的映射，
// 并维护严格对齐 sortKeys（标的字典序优先、同标的非永续在永续之前）的 rank 顺序。
type SlotTable struct {
	keyToSlot map[string]uint32
	keys      []string
	instIDs   []string
	isSwap    []bool
	rank      []uint32
	maxIdx    uint32
	sorted    bool
	rankDirty bool
}

// NewSlotTable 构造槽位表；capHint 为预期键数量提示。
func NewSlotTable(capHint int) *SlotTable {
	if capHint < 16 {
		capHint = 16
	}
	return &SlotTable{
		keyToSlot: make(map[string]uint32, capHint),
		keys:      make([]string, 0, capHint),
		instIDs:   make([]string, 0, capHint),
		isSwap:    make([]bool, 0, capHint),
		rank:      make([]uint32, 0, capHint),
		sorted:    true,
	}
}

// Len 返回已登记的槽位总数。
func (t *SlotTable) Len() int {
	if t == nil {
		return 0
	}
	return len(t.keys)
}

// Lookup 查询键对应的槽位下标。
func (t *SlotTable) Lookup(key string) (uint32, bool) {
	if t == nil {
		return 0, false
	}
	s, ok := t.keyToSlot[key]
	return s, ok
}

// Key 返回槽位对应的持仓键字符串。
func (t *SlotTable) Key(slot uint32) string {
	return t.keys[slot]
}

// IsSwap 报告槽位是否为永续合约市场。
func (t *SlotTable) IsSwap(slot uint32) bool {
	return t.isSwap[slot]
}

// Intern 登记或查询持仓键并返回稳定槽位下标。
func (t *SlotTable) Intern(key string) uint32 {
	if s, ok := t.keyToSlot[key]; ok {
		return s
	}
	idx := uint32(len(t.keys))
	instID, market := engine.SplitTargetKey(key)
	swap := market == dsl.MarketSwap
	t.keyToSlot[key] = idx
	t.keys = append(t.keys, key)
	t.instIDs = append(t.instIDs, instID)
	t.isSwap = append(t.isSwap, swap)
	t.rank = append(t.rank, idx)

	if idx == 0 {
		t.maxIdx = 0
		t.sorted = true
		t.rankDirty = false
		return 0
	}
	if t.compareSlots(idx, t.maxIdx) > 0 {
		t.maxIdx = idx
		if !t.sorted {
			t.rankDirty = true
		}
	} else {
		t.sorted = false
		t.rankDirty = true
	}
	return idx
}

func (t *SlotTable) compareSlots(a, b uint32) int {
	if t.instIDs[a] != t.instIDs[b] {
		if t.instIDs[a] < t.instIDs[b] {
			return -1
		}
		return 1
	}
	if t.isSwap[a] != t.isSwap[b] {
		if !t.isSwap[a] {
			return -1
		}
		return 1
	}
	if t.keys[a] < t.keys[b] {
		return -1
	}
	if t.keys[a] > t.keys[b] {
		return 1
	}
	return 0
}

func (t *SlotTable) ensureRank() {
	if !t.rankDirty {
		return
	}
	n := len(t.keys)
	order := make([]uint32, n)
	for i := range order {
		order[i] = uint32(i)
	}
	slices.SortFunc(order, func(a, b uint32) int {
		return t.compareSlots(a, b)
	})
	for r, slot := range order {
		t.rank[slot] = uint32(r)
	}
	t.rankDirty = false
}

// SortSlots 按严格对齐 sortKeys 的顺序原地排序槽位切片（零堆分配；已有序 O(k) 返回，尾部少量追加走二分插入）。
func (t *SlotTable) SortSlots(slots []uint32) {
	if len(slots) <= 1 {
		return
	}
	t.ensureRank()
	rank := t.rank
	firstUnsorted := -1
	for i := 1; i < len(slots); i++ {
		if rank[slots[i-1]] > rank[slots[i]] {
			firstUnsorted = i
			break
		}
	}
	if firstUnsorted < 0 {
		return
	}
	if len(slots) <= 32 || len(slots)-firstUnsorted <= 32 {
		for i := firstUnsorted; i < len(slots); i++ {
			cur := slots[i]
			curRank := rank[cur]
			if rank[slots[i-1]] <= curRank {
				continue
			}
			lo, hi := 0, i
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if rank[slots[mid]] <= curRank {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			copy(slots[lo+1:i+1], slots[lo:i])
			slots[lo] = cur
		}
		return
	}
	slices.SortFunc(slots, func(a, b uint32) int {
		ra, rb := rank[a], rank[b]
		if ra < rb {
			return -1
		}
		if ra > rb {
			return 1
		}
		return 0
	})
}

// DenseEntry 表示槽位级标量输入（价格、收盘价、复权因子、资金费率或成交额）。
type DenseEntry struct {
	Slot  uint32
	Value float64
}

// DenseTarget 表示槽位级目标权重与保持数量标记。
type DenseTarget struct {
	Slot   uint32
	Weight float64
	Hold   bool
}

// DenseStep 是零 map 分配的槽位级账本步进输入，语义与 Step 逐位一致。
type DenseStep struct {
	Prices        []DenseEntry
	ClosePrices   []DenseEntry
	HasClose      bool
	AdjFactors    []DenseEntry
	NoBuySlots    []uint32
	NoSellSlots   []uint32
	Targets       []DenseTarget
	HoldSlots     []uint32
	Suspended     []uint32
	Funding       []DenseEntry
	HasFunding    bool
	Amounts       []DenseEntry
	OK            bool
	TrackCapacity bool
}

const (
	flagHold uint8 = 1 << iota
	flagNoBuy
	flagNoSell
	flagSuspended
	flagTradable
	flagUnfilled
	flagBuy
)

// denseLedger 保存 Ledger 的槽位定长持仓数组、活跃槽位表与可复用每期暂存缓冲。
type denseLedger struct {
	table *SlotTable

	// 槽位定长持仓数组与活跃位图/有序活跃列表（activeSlots 严格按 sortKeys 排序）
	slots       []Position
	activeBits  []uint64
	activeSlots []uint32
	activeDirty bool
	activeCount int

	// 资金费快照（槽位索引 + 按 sortKeys 排列的活跃槽位列表）
	fundingValues []float64
	fundingSlots  []uint32

	// skipMapSync 为 true 时跳过每期 l.Positions / l.FundingBasis map 维护（仅在 SyncPositions / MarshalJSON 时物化）。
	skipMapSync    bool
	positionsStale bool
	fundingStale   bool

	// 每期可复用暂存缓冲（通过递增 epoch 实现 O(1) 重置，零堆分配）
	epoch            uint32
	priceEpoch       []uint32
	slotPrices       []float64
	closeEpoch       []uint32
	slotClosePrices  []float64
	adjEpoch         []uint32
	slotAdj          []float64
	targetEpoch      []uint32
	slotTargets      []float64
	flagEpoch        []uint32
	slotFlags        []uint8
	fundingRateEpoch []uint32
	slotFundingRate  []float64
	barAmountEpoch   []uint32
	slotBarAmount    []float64
	slotDesired      []float64
	slotBuys         []float64

	targetSlots     []uint32
	tradableSlots   []uint32
	buySlots        []uint32
	unfilledSlots   []uint32
	liquidatedSlots []uint32
	flattenedSlots  []uint32
}

func newDenseLedger(table *SlotTable) *denseLedger {
	if table == nil {
		table = NewSlotTable(32)
	}
	d := &denseLedger{table: table}
	if n := table.Len(); n > 0 {
		d.ensureCap(n, nil)
	}
	return d
}

func (d *denseLedger) nextEpoch() {
	d.epoch++
	if d.epoch == 0 {
		clear(d.priceEpoch)
		clear(d.closeEpoch)
		clear(d.adjEpoch)
		clear(d.targetEpoch)
		clear(d.flagEpoch)
		clear(d.fundingRateEpoch)
		clear(d.barAmountEpoch)
		d.epoch = 1
	}
}

func growSlice[T any](s []T, need int) []T {
	if need <= len(s) {
		return s
	}
	if need <= cap(s) {
		return s[:need]
	}
	newCap := cap(s) * 2
	if newCap < 64 {
		newCap = 64
	}
	for newCap < need {
		newCap *= 2
	}
	out := make([]T, need, newCap)
	copy(out, s)
	return out
}

// ensureCap 确保全部槽位数组容纳至少 need 个槽位；若 d.slots 发生扩容重分配且外部 Positions 处于同步态，同步重绑指针。
func (d *denseLedger) ensureCap(need int, publicPositions map[string]*Position) {
	if need <= len(d.slots) {
		return
	}
	oldCap := cap(d.slots)
	d.slots = growSlice(d.slots, need)
	words := (need + 63) >> 6
	d.activeBits = growSlice(d.activeBits, words)
	d.fundingValues = growSlice(d.fundingValues, need)

	d.priceEpoch = growSlice(d.priceEpoch, need)
	d.slotPrices = growSlice(d.slotPrices, need)
	d.closeEpoch = growSlice(d.closeEpoch, need)
	d.slotClosePrices = growSlice(d.slotClosePrices, need)
	d.adjEpoch = growSlice(d.adjEpoch, need)
	d.slotAdj = growSlice(d.slotAdj, need)
	d.targetEpoch = growSlice(d.targetEpoch, need)
	d.slotTargets = growSlice(d.slotTargets, need)
	d.flagEpoch = growSlice(d.flagEpoch, need)
	d.slotFlags = growSlice(d.slotFlags, need)
	d.fundingRateEpoch = growSlice(d.fundingRateEpoch, need)
	d.slotFundingRate = growSlice(d.slotFundingRate, need)
	d.barAmountEpoch = growSlice(d.barAmountEpoch, need)
	d.slotBarAmount = growSlice(d.slotBarAmount, need)
	d.slotDesired = growSlice(d.slotDesired, need)
	d.slotBuys = growSlice(d.slotBuys, need)

	if cap(d.slots) != oldCap && publicPositions != nil && !d.skipMapSync && !d.positionsStale && d.activeCount > 0 {
		for w, mask := range d.activeBits {
			for mask != 0 {
				bit := bits.TrailingZeros64(mask)
				s := uint32((w << 6) + bit)
				publicPositions[d.table.keys[s]] = &d.slots[s]
				mask &= mask - 1
			}
		}
	}
}

func (d *denseLedger) isActive(s uint32) bool {
	return int(s) < len(d.slots) && d.activeBits[s>>6]&(1<<(s&63)) != 0
}

func (d *denseLedger) setActive(s uint32) {
	w := s >> 6
	bit := uint64(1) << (s & 63)
	if d.activeBits[w]&bit == 0 {
		d.activeBits[w] |= bit
		d.activeCount++
		d.activeDirty = true
	}
}

func (d *denseLedger) clearActive(s uint32) {
	w := s >> 6
	bit := uint64(1) << (s & 63)
	if d.activeBits[w]&bit != 0 {
		d.activeBits[w] &^= bit
		d.slots[s] = Position{}
		d.activeCount--
		d.activeDirty = true
	}
}

func (d *denseLedger) ensureActiveSorted() {
	if !d.activeDirty {
		if d.table.rankDirty && len(d.activeSlots) > 1 {
			d.table.SortSlots(d.activeSlots)
		}
		return
	}
	d.activeSlots = d.activeSlots[:0]
	if d.activeCount > 0 {
		for w, mask := range d.activeBits {
			for mask != 0 {
				bit := bits.TrailingZeros64(mask)
				d.activeSlots = append(d.activeSlots, uint32((w<<6)+bit))
				mask &= mask - 1
			}
		}
		if !d.table.sorted || d.table.rankDirty {
			d.table.SortSlots(d.activeSlots)
		}
	}
	d.activeDirty = false
}

func (d *denseLedger) posValue(s uint32) float64 {
	if d.isActive(s) {
		return d.slots[s].Value
	}
	return 0
}

func (d *denseLedger) posQty(s uint32) float64 {
	if d.isActive(s) {
		return d.slots[s].Quantity
	}
	return 0
}

func (d *denseLedger) setPrice(s uint32, p float64) {
	d.priceEpoch[s] = d.epoch
	d.slotPrices[s] = p
}

func (d *denseLedger) priceOf(s uint32) (float64, bool) {
	if int(s) < len(d.priceEpoch) && d.priceEpoch[s] == d.epoch {
		p := d.slotPrices[s]
		return p, p > 0
	}
	return 0, false
}

func (d *denseLedger) setClosePrice(s uint32, p float64) {
	d.closeEpoch[s] = d.epoch
	d.slotClosePrices[s] = p
}

func (d *denseLedger) closePriceOf(s uint32) (float64, bool) {
	if int(s) < len(d.closeEpoch) && d.closeEpoch[s] == d.epoch {
		p := d.slotClosePrices[s]
		return p, p > 0
	}
	return 0, false
}

func (d *denseLedger) setAdj(s uint32, adj float64) {
	d.adjEpoch[s] = d.epoch
	d.slotAdj[s] = adj
}

func (d *denseLedger) adjOf(s uint32) float64 {
	if int(s) < len(d.adjEpoch) && d.adjEpoch[s] == d.epoch {
		return d.slotAdj[s]
	}
	return 0
}

func (d *denseLedger) setBarAmount(s uint32, amt float64) {
	d.barAmountEpoch[s] = d.epoch
	d.slotBarAmount[s] = amt
}

func (d *denseLedger) barAmountOf(s uint32) float64 {
	if int(s) < len(d.barAmountEpoch) && d.barAmountEpoch[s] == d.epoch {
		return d.slotBarAmount[s]
	}
	return 0
}

func (d *denseLedger) setTarget(s uint32, w float64) {
	if d.targetEpoch[s] != d.epoch {
		d.targetEpoch[s] = d.epoch
		d.targetSlots = append(d.targetSlots, s)
	}
	d.slotTargets[s] = w
}

func (d *denseLedger) hasTarget(s uint32) bool {
	return int(s) < len(d.targetEpoch) && d.targetEpoch[s] == d.epoch
}

func (d *denseLedger) targetOf(s uint32) float64 {
	if int(s) < len(d.targetEpoch) && d.targetEpoch[s] == d.epoch {
		return d.slotTargets[s]
	}
	return 0
}

func (d *denseLedger) setFlag(s uint32, f uint8) {
	if d.flagEpoch[s] != d.epoch {
		d.flagEpoch[s] = d.epoch
		d.slotFlags[s] = f
		return
	}
	d.slotFlags[s] |= f
}

func (d *denseLedger) hasFlag(s uint32, f uint8) bool {
	return int(s) < len(d.flagEpoch) && d.flagEpoch[s] == d.epoch && d.slotFlags[s]&f != 0
}

func (d *denseLedger) setFundingRate(s uint32, rate float64) {
	d.fundingRateEpoch[s] = d.epoch
	d.slotFundingRate[s] = rate
}

func (d *denseLedger) fundingRateOf(s uint32) (float64, bool) {
	if int(s) < len(d.fundingRateEpoch) && d.fundingRateEpoch[s] == d.epoch {
		return d.slotFundingRate[s], true
	}
	return 0, false
}

func (d *denseLedger) markUnfilled(s uint32) {
	if !d.hasFlag(s, flagUnfilled) {
		d.setFlag(s, flagUnfilled)
		d.unfilledSlots = append(d.unfilledSlots, s)
	}
}

func (d *denseLedger) clearFundingSnapshot() {
	for _, s := range d.fundingSlots {
		d.fundingValues[s] = 0
	}
	d.fundingSlots = d.fundingSlots[:0]
}

// syncFromPublicMapsIfNeeded 将外部直接改写过的 l.Positions / l.FundingBasis 同步进稠密槽位。
func (l *Ledger) syncFromPublicMapsIfNeeded() {
	d := l.ensureDense()
	if d.skipMapSync || d.positionsStale {
		return
	}
	posMatched := len(l.Positions) == d.activeCount
	if posMatched && d.activeCount > 0 {
		d.ensureActiveSorted()
		for _, s := range d.activeSlots {
			if l.Positions[d.table.keys[s]] != &d.slots[s] {
				posMatched = false
				break
			}
		}
	}
	if !posMatched {
		// l.Positions 的指针可能指向 d.slots 自身：必须先按值快照后再清零槽位，避免删键时把剩余持仓一并清空。
		type savedPos struct {
			key string
			pos Position
		}
		var saved []savedPos
		if len(l.Positions) > 0 {
			saved = make([]savedPos, 0, len(l.Positions))
			for key, pos := range l.Positions {
				if pos == nil {
					continue
				}
				saved = append(saved, savedPos{key: key, pos: *pos})
			}
		}
		clear(d.activeBits)
		for _, s := range d.activeSlots {
			d.slots[s] = Position{}
		}
		d.activeSlots = d.activeSlots[:0]
		d.activeCount = 0
		d.activeDirty = true
		if len(saved) > 0 {
			for _, item := range saved {
				s := d.table.Intern(item.key)
				d.ensureCap(d.table.Len(), nil)
				d.slots[s] = item.pos
				d.setActive(s)
			}
			// 全部扩容完成后统一绑定指针，避免中途扩容令先绑定指针失效。
			for w, mask := range d.activeBits {
				for mask != 0 {
					bit := bits.TrailingZeros64(mask)
					s := uint32((w << 6) + bit)
					l.Positions[d.table.keys[s]] = &d.slots[s]
					mask &= mask - 1
				}
			}
		}
	}

	if !d.fundingStale {
		fundMatched := len(l.FundingBasis) == len(d.fundingSlots)
		if fundMatched && len(d.fundingSlots) > 0 {
			for _, s := range d.fundingSlots {
				v, ok := l.FundingBasis[d.table.keys[s]]
				if !ok || math.Float64bits(v) != math.Float64bits(d.fundingValues[s]) {
					fundMatched = false
					break
				}
			}
		}
		if !fundMatched {
			d.clearFundingSnapshot()
			for key, v := range l.FundingBasis {
				s := d.table.Intern(key)
				d.ensureCap(d.table.Len(), l.Positions)
				d.fundingValues[s] = v
				d.fundingSlots = append(d.fundingSlots, s)
			}
			d.table.SortSlots(d.fundingSlots)
		}
	}
}

func (l *Ledger) ensureDense() *denseLedger {
	if l.dense == nil {
		l.dense = newDenseLedger(nil)
		if len(l.Positions) > 0 || len(l.FundingBasis) > 0 {
			l.syncFromPublicMapsIfNeeded()
		}
	}
	return l.dense
}

// loadMarkMapInputs 将 map 形式的 Mark 输入装载进当期 epoch 缓冲。
func (l *Ledger) loadMarkMapInputs(prices, funding, adjFactors map[string]float64, suspended map[string]bool) {
	d := l.dense
	d.ensureCap(d.table.Len(), l.Positions)
	d.nextEpoch()
	for key, p := range prices {
		if p <= 0 {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), l.Positions)
		d.setPrice(s, p)
	}
	for key, adj := range adjFactors {
		if adj <= 0 || math.IsNaN(adj) || math.IsInf(adj, 0) {
			continue
		}
		if s, ok := d.table.Lookup(key); ok {
			d.setAdj(s, adj)
		}
	}
	for key, susp := range suspended {
		if !susp {
			continue
		}
		if s, ok := d.table.Lookup(key); ok {
			d.setFlag(s, flagSuspended)
		}
	}
	for key, rate := range funding {
		if s, ok := d.table.Lookup(key); ok {
			d.setFundingRate(s, rate)
		}
	}
}

func (l *Ledger) loadRebalanceMapInputs(step Step) {
	d := l.dense
	d.ensureCap(d.table.Len(), l.Positions)
	d.nextEpoch()
	d.targetSlots = d.targetSlots[:0]
	for key, p := range step.Prices {
		if p <= 0 {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), l.Positions)
		d.setPrice(s, p)
	}
	for key, adj := range step.AdjFactors {
		if adj <= 0 || math.IsNaN(adj) || math.IsInf(adj, 0) {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), l.Positions)
		d.setAdj(s, adj)
	}
	for key, susp := range step.Suspended {
		if !susp {
			continue
		}
		if s, ok := d.table.Lookup(key); ok {
			d.setFlag(s, flagSuspended)
		}
	}
	if !l.Bankrupt {
		for key, w := range step.Targets {
			s := d.table.Intern(key)
			d.ensureCap(d.table.Len(), l.Positions)
			d.setTarget(s, w)
		}
		for _, key := range step.Hold {
			if s, ok := d.table.Lookup(key); ok {
				d.setFlag(s, flagHold)
			}
		}
		for key, nb := range step.NoBuy {
			if !nb {
				continue
			}
			if s, ok := d.table.Lookup(key); ok {
				d.setFlag(s, flagNoBuy)
			}
		}
		for key, ns := range step.NoSell {
			if !ns {
				continue
			}
			if s, ok := d.table.Lookup(key); ok {
				d.setFlag(s, flagNoSell)
			}
		}
	}
}

func (l *Ledger) loadFullMapInputs(step Step) {
	d := l.dense
	d.ensureCap(d.table.Len(), l.Positions)
	d.nextEpoch()
	d.targetSlots = d.targetSlots[:0]
	for key, p := range step.Prices {
		if p <= 0 {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), l.Positions)
		d.setPrice(s, p)
	}
	for key, cp := range step.ClosePrices {
		if cp <= 0 {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), l.Positions)
		d.setClosePrice(s, cp)
	}
	for key, adj := range step.AdjFactors {
		if adj <= 0 || math.IsNaN(adj) || math.IsInf(adj, 0) {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), l.Positions)
		d.setAdj(s, adj)
	}
	for key, susp := range step.Suspended {
		if !susp {
			continue
		}
		if s, ok := d.table.Lookup(key); ok {
			d.setFlag(s, flagSuspended)
		}
	}
	for key, rate := range step.Funding {
		if s, ok := d.table.Lookup(key); ok {
			d.setFundingRate(s, rate)
		}
	}
	if !l.Bankrupt {
		for key, w := range step.Targets {
			s := d.table.Intern(key)
			d.ensureCap(d.table.Len(), l.Positions)
			d.setTarget(s, w)
		}
		for _, key := range step.Hold {
			if s, ok := d.table.Lookup(key); ok {
				d.setFlag(s, flagHold)
			}
		}
		for key, nb := range step.NoBuy {
			if !nb {
				continue
			}
			if s, ok := d.table.Lookup(key); ok {
				d.setFlag(s, flagNoBuy)
			}
		}
		for key, ns := range step.NoSell {
			if !ns {
				continue
			}
			if s, ok := d.table.Lookup(key); ok {
				d.setFlag(s, flagNoSell)
			}
		}
	}
}

func (l *Ledger) loadDenseInputs(step DenseStep, loadTargets bool) {
	d := l.dense
	d.ensureCap(d.table.Len(), l.Positions)
	d.nextEpoch()
	d.targetSlots = d.targetSlots[:0]
	for _, e := range step.Prices {
		if e.Value > 0 {
			d.setPrice(e.Slot, e.Value)
		}
	}
	if step.HasClose {
		for _, e := range step.ClosePrices {
			if e.Value > 0 {
				d.setClosePrice(e.Slot, e.Value)
			}
		}
	}
	for _, e := range step.AdjFactors {
		if e.Value > 0 && !math.IsNaN(e.Value) && !math.IsInf(e.Value, 0) {
			d.setAdj(e.Slot, e.Value)
		}
	}
	for _, s := range step.Suspended {
		d.setFlag(s, flagSuspended)
	}
	if step.HasFunding {
		for _, e := range step.Funding {
			d.setFundingRate(e.Slot, e.Value)
		}
	}
	for _, e := range step.Amounts {
		if e.Value >= 0 && !math.IsNaN(e.Value) && !math.IsInf(e.Value, 0) {
			d.setBarAmount(e.Slot, e.Value)
		}
	}
	if loadTargets && !l.Bankrupt {
		for _, t := range step.Targets {
			d.setTarget(t.Slot, t.Weight)
			if t.Hold {
				d.setFlag(t.Slot, flagHold)
			}
		}
		for _, s := range step.HoldSlots {
			d.setFlag(s, flagHold)
		}
		for _, s := range step.NoBuySlots {
			d.setFlag(s, flagNoBuy)
		}
		for _, s := range step.NoSellSlots {
			d.setFlag(s, flagNoSell)
		}
	}
}

func (l *Ledger) defaultCostModel() DefaultCostModel {
	return DefaultCostModel{
		SpotFeeRate:  l.SpotFeeRate,
		SwapFeeRate:  l.SwapFeeRate,
		SlippageRate: l.SlippageRate,
	}
}

func (l *Ledger) tradeCost(req TradeRequest) TradeCost {
	if req.Notional <= 0 {
		return TradeCost{}
	}
	if l.CostModel != nil {
		return l.CostModel.TradeCost(req)
	}
	return l.defaultCostModel().TradeCost(req)
}

func (l *Ledger) estimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal float64) float64 {
	if l.CostModel != nil {
		return l.CostModel.EstimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal)
	}
	return l.defaultCostModel().EstimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal)
}

func (l *Ledger) spotBuyCashMultiplier() float64 {
	if l.CostModel != nil {
		return l.CostModel.SpotBuyCashMultiplier()
	}
	return l.defaultCostModel().SpotBuyCashMultiplier()
}

func (l *Ledger) recordMarkPricePnLSlot(outcome *Outcome, s uint32, quantity, oldPrice, newPrice float64) {
	pnl := float64(quantity * (newPrice - oldPrice))
	if !l.dense.table.isSwap[s] {
		outcome.LongPricePnL += pnl
		return
	}
	if quantity > 0 {
		outcome.LongPricePnL += pnl
	} else if quantity < 0 {
		outcome.ShortPricePnL += pnl
	}
}

func (l *Ledger) recordLegTradeSlot(outcome *Outcome, s uint32, longNotional, shortNotional float64, longSide, shortSide TradeSide, price float64, trackCapacity bool) (fee, slip float64) {
	isSwap := l.dense.table.isSwap[s]
	barAmt := l.dense.barAmountOf(s)
	var longCost, shortCost TradeCost
	if longNotional > 0 {
		longCost = l.tradeCost(TradeRequest{
			IsSwap:    isSwap,
			Side:      longSide,
			Notional:  longNotional,
			Price:     price,
			BarAmount: barAmt,
		})
	}
	if shortNotional > 0 {
		shortCost = l.tradeCost(TradeRequest{
			IsSwap:    isSwap,
			Side:      shortSide,
			Notional:  shortNotional,
			Price:     price,
			BarAmount: barAmt,
		})
	}
	notional := longNotional + shortNotional
	fee = longCost.Fee + shortCost.Fee
	slip = longCost.Slippage + shortCost.Slippage
	outcome.Traded += notional
	outcome.Fee += fee
	outcome.Slippage += slip
	outcome.LongFee += longCost.Fee
	outcome.ShortFee += shortCost.Fee
	outcome.LongSlippage += longCost.Slippage
	outcome.ShortSlippage += shortCost.Slippage
	if trackCapacity && notional > 0 {
		if outcome.TradedByKey == nil {
			outcome.TradedByKey = make(map[string]float64)
		}
		outcome.TradedByKey[l.dense.table.keys[s]] += notional
	}
	return fee, slip
}

func (l *Ledger) equityDense() float64 {
	d := l.dense
	d.ensureActiveSorted()
	total := l.Cash
	isSwap := d.table.isSwap
	slots := d.slots
	for _, s := range d.activeSlots {
		if !isSwap[s] {
			total += slots[s].Value
		}
	}
	return total
}

func (l *Ledger) valuesDense() (spot, swapNet, swapGross, longGross, shortGross float64) {
	d := l.dense
	d.ensureActiveSorted()
	isSwap := d.table.isSwap
	slots := d.slots
	for _, s := range d.activeSlots {
		value := slots[s].Value
		if isSwap[s] {
			swapNet += value
			absVal := math.Abs(value)
			swapGross += absVal
			if value > 0 {
				longGross += value
			} else if value < 0 {
				shortGross += absVal
			}
		} else {
			spot += value
			if value > 0 {
				longGross += value
			}
		}
	}
	return spot, swapNet, swapGross, longGross, shortGross
}

func (l *Ledger) payFundingDense(outcome *Outcome) float64 {
	d := l.dense
	if len(d.fundingSlots) == 0 {
		l.FundingBasis = nil
		d.fundingStale = false
		return 0
	}
	if d.table.rankDirty && len(d.fundingSlots) > 1 {
		d.table.SortSlots(d.fundingSlots)
	}
	paid := 0.0
	for _, s := range d.fundingSlots {
		rate, ok := d.fundingRateOf(s)
		if !ok || math.IsNaN(rate) || math.IsInf(rate, 0) {
			continue
		}
		basis := d.fundingValues[s]
		item := float64(basis * rate)
		paid += item
		if basis > 0 {
			outcome.LongFunding += item
		} else if basis < 0 {
			outcome.ShortFunding += item
		}
	}
	l.Cash -= paid
	d.clearFundingSnapshot()
	if !d.skipMapSync {
		l.FundingBasis = nil
		d.fundingStale = false
	} else {
		d.fundingStale = true
	}
	return paid
}

func (l *Ledger) snapshotFundingBasisDense() {
	d := l.dense
	d.clearFundingSnapshot()
	d.ensureActiveSorted()
	isSwap := d.table.isSwap
	slots := d.slots
	for _, s := range d.activeSlots {
		if isSwap[s] && slots[s].Value != 0 {
			d.fundingValues[s] = slots[s].Value
			d.fundingSlots = append(d.fundingSlots, s)
		}
	}
	if d.skipMapSync {
		d.fundingStale = true
		return
	}
	if len(d.fundingSlots) == 0 {
		l.FundingBasis = nil
	} else {
		fb := make(map[string]float64, len(d.fundingSlots))
		for _, s := range d.fundingSlots {
			fb[d.table.keys[s]] = d.fundingValues[s]
		}
		l.FundingBasis = fb
	}
	d.fundingStale = false
}

func (l *Ledger) markDense(hasFunding bool) Outcome {
	d := l.dense
	d.ensureActiveSorted()
	outcome := Outcome{}
	isSwap := d.table.isSwap
	slots := d.slots
	for _, s := range d.activeSlots {
		position := &slots[s]
		if price, ok := d.priceOf(s); ok {
			applyPositionAdjFactor(position, d.adjOf(s))
			l.recordMarkPricePnLSlot(&outcome, s, position.Quantity, position.LastPrice, price)
			if isSwap[s] {
				l.Cash += float64(position.Quantity * (price - position.LastPrice))
			}
			position.LastPrice = price
			position.Frozen = false
			position.MissingBars = 0
		} else {
			position.Frozen = true
			if !d.hasFlag(s, flagSuspended) {
				position.MissingBars++
			}
		}
		position.Value = position.Quantity * position.LastPrice
	}
	if hasFunding {
		outcome.Funding = l.payFundingDense(&outcome)
		l.snapshotFundingBasisDense()
	}
	outcome.EquityBefore = l.equityDense()
	if !l.Bankrupt && outcome.EquityBefore <= 0 && (d.activeCount > 0 || l.Cash < 0) {
		l.Bankrupt, outcome.Bankrupt = true, true
	}
	if d.skipMapSync {
		d.positionsStale = true
	}
	return outcome
}

func (l *Ledger) flattenBankruptDense(useClose bool, outcome *Outcome) []string {
	d := l.dense
	d.ensureActiveSorted()
	d.flattenedSlots = d.flattenedSlots[:0]
	isSwap := d.table.isSwap
	keep := 0
	for _, s := range d.activeSlots {
		var (
			price float64
			ok    bool
		)
		if useClose {
			price, ok = d.closePriceOf(s)
		} else {
			price, ok = d.priceOf(s)
		}
		if !ok {
			d.activeSlots[keep] = s
			keep++
			continue
		}
		position := d.slots[s]
		notional := math.Abs(position.Value)
		longNotional, shortNotional := notional, 0.0
		longSide, shortSide := TradeSell, TradeBuy
		if isSwap[s] && position.Quantity < 0 {
			longNotional, shortNotional = 0, notional
		}
		fee, slip := l.recordLegTradeSlot(outcome, s, longNotional, shortNotional, longSide, shortSide, price, false)
		if isSwap[s] {
			l.Cash -= fee + slip
		} else {
			l.Cash += position.Value - slip - fee
		}
		d.activeBits[s>>6] &^= uint64(1) << (s & 63)
		d.slots[s] = Position{}
		d.activeCount--
		if !d.skipMapSync && l.Positions != nil {
			delete(l.Positions, d.table.keys[s])
		} else if d.skipMapSync {
			d.positionsStale = true
		}
		d.flattenedSlots = append(d.flattenedSlots, s)
	}
	d.activeSlots = d.activeSlots[:keep]
	if outcome.EquityBefore > 0 {
		outcome.Turnover = outcome.Traded / 2 / outcome.EquityBefore
	}
	if len(d.flattenedSlots) == 0 {
		return nil
	}
	out := make([]string, len(d.flattenedSlots))
	for i, s := range d.flattenedSlots {
		out[i] = d.table.keys[s]
	}
	return out
}

func (l *Ledger) stepNextOpenDense(okBar, hasFunding, trackCapacity bool) Outcome {
	d := l.dense
	d.ensureActiveSorted()
	outcome := Outcome{}
	isSwap := d.table.isSwap
	slots := d.slots
	for _, s := range d.activeSlots {
		position := &slots[s]
		if openPrice, ok := d.priceOf(s); ok {
			applyPositionAdjFactor(position, d.adjOf(s))
			l.recordMarkPricePnLSlot(&outcome, s, position.Quantity, position.LastPrice, openPrice)
			if isSwap[s] {
				l.Cash += float64(position.Quantity * (openPrice - position.LastPrice))
			}
			position.LastPrice = openPrice
			position.Frozen = false
			position.MissingBars = 0
		} else {
			position.Frozen = true
			if !d.hasFlag(s, flagSuspended) {
				if _, hasClose := d.closePriceOf(s); !hasClose {
					position.MissingBars++
				}
			}
		}
		position.Value = position.Quantity * position.LastPrice
	}
	if hasFunding {
		outcome.Funding = l.payFundingDense(&outcome)
	}
	outcome.EquityBefore = l.equityDense()
	if !l.Bankrupt && outcome.EquityBefore <= 0 && (d.activeCount > 0 || l.Cash < 0) {
		l.Bankrupt, outcome.Bankrupt = true, true
	}
	if l.Bankrupt && !okBar && d.activeCount > 0 {
		l.flattenBankruptDense(false, &outcome)
	}
	outcome = l.rebalanceDense(outcome, okBar, trackCapacity)

	d.ensureActiveSorted()
	slots = d.slots
	for _, s := range d.activeSlots {
		position := &slots[s]
		if closePrice, ok := d.closePriceOf(s); ok {
			applyPositionAdjFactor(position, d.adjOf(s))
			l.recordMarkPricePnLSlot(&outcome, s, position.Quantity, position.LastPrice, closePrice)
			if isSwap[s] {
				l.Cash += float64(position.Quantity * (closePrice - position.LastPrice))
			}
			position.LastPrice = closePrice
			position.Frozen = false
			position.MissingBars = 0
		} else {
			position.Frozen = true
		}
		position.Value = position.Quantity * position.LastPrice
	}
	if !l.Bankrupt && l.equityDense() <= 0 && (d.activeCount > 0 || l.Cash < 0) {
		l.Bankrupt, outcome.Bankrupt = true, true
	}
	if l.Bankrupt && d.activeCount > 0 {
		outcome.CloseFlattened = l.flattenBankruptDense(true, &outcome)
	}
	if hasFunding {
		l.snapshotFundingBasisDense()
	}
	outcome.EquityAfter = l.equityDense()
	outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = l.valuesDense()
	if d.skipMapSync {
		d.positionsStale = true
	}
	return outcome
}

func (l *Ledger) rebalanceDense(outcome Outcome, okBar, trackCapacity bool) Outcome {
	d := l.dense
	dust := float64(dustRatio * math.Max(outcome.EquityBefore, 1))
	if !okBar {
		outcome.EquityAfter = outcome.EquityBefore
		outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = l.valuesDense()
		return outcome
	}

	// 1. 清算缺价达到阈值的冻结持仓（原地压缩 activeSlots，保持 sortKeys 顺序）。
	d.ensureActiveSorted()
	d.liquidatedSlots = d.liquidatedSlots[:0]
	isSwap := d.table.isSwap
	keep := 0
	for _, s := range d.activeSlots {
		position := d.slots[s]
		if position.Frozen && !d.hasFlag(s, flagSuspended) && l.LiquidateAfter > 0 && position.MissingBars >= l.LiquidateAfter {
			notional := math.Abs(position.Value)
			longNotional, shortNotional := notional, 0.0
			longSide, shortSide := TradeSell, TradeBuy
			if isSwap[s] && position.Quantity < 0 {
				longNotional, shortNotional = 0, notional
			}
			fee, slip := l.recordLegTradeSlot(&outcome, s, longNotional, shortNotional, longSide, shortSide, position.LastPrice, false)
			if isSwap[s] {
				l.Cash -= fee + slip
			} else {
				l.Cash += position.Value - slip - fee
			}
			d.liquidatedSlots = append(d.liquidatedSlots, s)
			d.activeBits[s>>6] &^= uint64(1) << (s & 63)
			d.slots[s] = Position{}
			d.activeCount--
			if !d.skipMapSync && l.Positions != nil {
				delete(l.Positions, d.table.keys[s])
			} else if d.skipMapSync {
				d.positionsStale = true
			}
			continue
		}
		d.activeSlots[keep] = s
		keep++
	}
	d.activeSlots = d.activeSlots[:keep]
	if len(d.liquidatedSlots) > 0 {
		outcome.Liquidated = make([]string, len(d.liquidatedSlots))
		for i, s := range d.liquidatedSlots {
			outcome.Liquidated[i] = d.table.keys[s]
		}
	}

	equity := l.equityDense()
	bankrupt := l.Bankrupt

	// 2. 构造可成交集合（按 sortKeys 排序的槽位列表）与初步未达成集合。
	d.tradableSlots = d.tradableSlots[:0]
	d.unfilledSlots = d.unfilledSlots[:0]

	for _, s := range d.activeSlots {
		if _, ok := d.priceOf(s); ok {
			d.setFlag(s, flagTradable)
			d.tradableSlots = append(d.tradableSlots, s)
		}
	}
	if !bankrupt {
		for _, s := range d.targetSlots {
			if d.hasFlag(s, flagTradable) {
				continue
			}
			if d.slotTargets[s] != 0 {
				if _, ok := d.priceOf(s); ok {
					d.setFlag(s, flagTradable)
					d.tradableSlots = append(d.tradableSlots, s)
				}
			}
		}
		eqTol := float64(convergenceTolerance * math.Max(equity, 1))
		for _, s := range d.targetSlots {
			if d.hasFlag(s, flagTradable) || d.hasFlag(s, flagHold) {
				continue
			}
			w := d.slotTargets[s]
			if !d.isActive(s) {
				if w != 0 {
					d.markUnfilled(s)
				}
				continue
			}
			if math.Abs(float64(w*equity)-d.slots[s].Value) > eqTol {
				d.markUnfilled(s)
			}
		}
	}
	for _, s := range d.activeSlots {
		if !d.slots[s].Frozen {
			continue
		}
		targeted := !bankrupt && d.hasTarget(s)
		if !targeted && math.Abs(d.slots[s].Value) > dust {
			d.markUnfilled(s)
		}
	}

	d.table.SortSlots(d.tradableSlots)

	// 3. 调仓阈值判定（基于扣费前权益判定一次，不放进收敛迭代）。
	if !bankrupt && l.RebalanceThreshold > 0 && equity > 0 {
		for _, s := range d.tradableSlots {
			target := float64(d.targetOf(s) * equity)
			current := d.posValue(s)
			if target*current > 0 && math.Abs(target-current) <= float64(math.Abs(target)*l.RebalanceThreshold) {
				d.setFlag(s, flagHold)
			}
		}
	}

	hasCustomCost := l.CostModel != nil
	wantTarget := func(s uint32, adjusted float64) (desired, raw float64) {
		current := d.posValue(s)
		if bankrupt {
			return 0, 0
		}
		if d.hasFlag(s, flagHold) {
			return current, current
		}
		amount := float64(d.targetOf(s) * adjusted)
		if amount < 0 && !isSwap[s] {
			amount = 0
		}
		if !isSwap[s] && hasCustomCost {
			rawDelta := amount - current
			adjDelta := l.CostModel.AdjustSpotOrder(d.table.keys[s], d.posQty(s), rawDelta, d.slotPrices[s], dust)
			if adjDelta != rawDelta {
				amount = current + adjDelta
				if amount < 0 {
					amount = 0
				}
			}
		}
		raw = amount
		if d.hasFlag(s, flagNoBuy) && amount > current+dust {
			return current, raw
		}
		if d.hasFlag(s, flagNoSell) && amount < current-dust {
			return current, raw
		}
		return amount, raw
	}

	// 4. 扣费后目标权益收敛迭代（至多 maxIterations 次）。
	adjusted := equity
	convTol := float64(convergenceTolerance * math.Max(math.Abs(equity), 1))
	for iteration := 0; iteration < maxIterations; iteration++ {
		spotTotal, spotBuy, spotSell, swapTotal := 0.0, 0.0, 0.0, 0.0
		for _, s := range d.tradableSlots {
			w, _ := wantTarget(s, adjusted)
			diff := w - d.posValue(s)
			absDiff := math.Abs(diff)
			if isSwap[s] {
				swapTotal += absDiff
			} else {
				spotTotal += absDiff
				if hasCustomCost {
					if diff > 0 {
						spotBuy += diff
					} else if diff < 0 {
						spotSell += -diff
					}
				}
			}
		}
		next := equity - l.estimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal)
		converged := math.Abs(next-adjusted) <= convTol
		adjusted = next
		if converged {
			break
		}
	}
	adjusted = math.Max(adjusted, 0)

	// 5. 计算最终目标金额并记录涨跌停未达成原因。
	var unfilledReasons map[string]string
	setUnfilledReason := func(s uint32, reason string) {
		d.markUnfilled(s)
		if unfilledReasons == nil {
			unfilledReasons = make(map[string]string)
		}
		unfilledReasons[d.table.keys[s]] = reason
	}
	for _, s := range d.tradableSlots {
		des, rawTarget := wantTarget(s, adjusted)
		d.slotDesired[s] = des
		if bankrupt || d.hasFlag(s, flagHold) {
			continue
		}
		current := d.posValue(s)
		if d.hasFlag(s, flagNoBuy) && rawTarget > current+dust {
			setUnfilledReason(s, "limit_up")
		} else if d.hasFlag(s, flagNoSell) && rawTarget < current-dust {
			setUnfilledReason(s, "limit_down")
		}
	}

	trackCap := trackCapacity && !bankrupt

	// 6. 先卖现货释放现金。
	for _, s := range d.tradableSlots {
		if isSwap[s] {
			continue
		}
		current := d.posValue(s)
		if d.slotDesired[s] >= current-dust {
			continue
		}
		sell := current - d.slotDesired[s]
		fee, slip := l.recordLegTradeSlot(&outcome, s, sell, 0, TradeSell, TradeBuy, d.slotPrices[s], trackCap)
		l.Cash += sell - slip - fee
		l.adjustSlot(s, -sell, d.slotPrices[s], d.adjOf(s), dust)
	}

	// 7. 再调永续（永续不占用现金）。
	for _, s := range d.tradableSlots {
		if !isSwap[s] {
			continue
		}
		oldVal := d.posValue(s)
		if delta := d.slotDesired[s] - oldVal; math.Abs(delta) > dust {
			longNotional, shortNotional := splitSwapTradeNotional(oldVal, delta)
			longSide, shortSide := swapLegSides(delta)
			fee, slip := l.recordLegTradeSlot(&outcome, s, longNotional, shortNotional, longSide, shortSide, d.slotPrices[s], trackCap)
			l.tradeSwapSlot(s, delta, d.slotPrices[s], d.adjOf(s), dust, fee, slip)
		}
	}

	// 8. 最后买现货（受可用现金约束，现金不足时按比例缩减）。
	d.buySlots = d.buySlots[:0]
	total := 0.0
	for _, s := range d.tradableSlots {
		if isSwap[s] {
			continue
		}
		if amount := d.slotDesired[s] - d.posValue(s); amount > dust {
			d.slotBuys[s] = amount
			d.buySlots = append(d.buySlots, s)
			total += amount
		}
	}
	if total > 0 {
		scale := 1.0
		need := float64(total * l.spotBuyCashMultiplier())
		if need > l.Cash {
			scale = math.Max(l.Cash, 0) / need
			if need-l.Cash > dust {
				reported := scale
				outcome.BuyScale = &reported
				for _, s := range d.buySlots {
					d.markUnfilled(s)
				}
			}
		}
		for _, s := range d.buySlots {
			buy := float64(d.slotBuys[s] * scale)
			if hasCustomCost && scale < 1 {
				if adjBuy := l.CostModel.AdjustSpotOrder(d.table.keys[s], d.posQty(s), buy, d.slotPrices[s], dust); adjBuy != buy {
					buy = adjBuy
				}
			}
			if buy <= dust {
				continue
			}
			fee, slip := l.recordLegTradeSlot(&outcome, s, buy, 0, TradeBuy, TradeSell, d.slotPrices[s], trackCap)
			l.Cash -= buy + slip + fee
			l.adjustSlot(s, buy, d.slotPrices[s], d.adjOf(s), dust)
		}
		negCashTol := -float64(1e-9 * math.Max(equity, 1))
		if l.Cash < 0 && l.Cash > negCashTol {
			l.Cash = 0
		}
	}

	if len(d.unfilledSlots) > 0 {
		d.table.SortSlots(d.unfilledSlots)
		outcome.Unfilled = make([]string, len(d.unfilledSlots))
		for i, s := range d.unfilledSlots {
			outcome.Unfilled[i] = d.table.keys[s]
		}
	}
	outcome.UnfilledReasons = unfilledReasons
	outcome.EquityAfter = l.equityDense()
	outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = l.valuesDense()
	if outcome.EquityBefore > 0 {
		outcome.Turnover = outcome.Traded / 2 / outcome.EquityBefore
	}
	if d.skipMapSync {
		d.positionsStale = true
	}
	return outcome
}

func swapLegSides(delta float64) (longSide, shortSide TradeSide) {
	if delta > 0 {
		// delta > 0：平空（买）或开/加多（买）
		return TradeBuy, TradeBuy
	}
	// delta < 0：平多（卖）或开/加空（卖）
	return TradeSell, TradeSell
}

func (l *Ledger) adjustSlot(s uint32, amount, price, adjFactor, dust float64) {
	d := l.dense
	wasActive := d.isActive(s)
	if !wasActive {
		d.slots[s] = Position{LastPrice: price}
		d.setActive(s)
		if !d.skipMapSync {
			if l.Positions == nil {
				l.Positions = make(map[string]*Position)
			}
			l.Positions[d.table.keys[s]] = &d.slots[s]
		}
	}
	pos := &d.slots[s]
	pos.LastPrice = price
	if adjFactor > 0 && !math.IsNaN(adjFactor) && !math.IsInf(adjFactor, 0) {
		pos.LastAdjFactor = adjFactor
	}
	pos.Quantity += amount / price
	pos.Value = pos.Quantity * price
	if pos.Value <= dust {
		d.clearActive(s)
		if !d.skipMapSync && l.Positions != nil {
			delete(l.Positions, d.table.keys[s])
		}
	}
}

func (l *Ledger) tradeSwapSlot(s uint32, delta, price, adjFactor, dust, fee, slip float64) {
	d := l.dense
	wasActive := d.isActive(s)
	if !wasActive {
		d.slots[s] = Position{LastPrice: price}
		d.setActive(s)
		if !d.skipMapSync {
			if l.Positions == nil {
				l.Positions = make(map[string]*Position)
			}
			l.Positions[d.table.keys[s]] = &d.slots[s]
		}
	}
	l.Cash -= fee + slip
	pos := &d.slots[s]
	pos.LastPrice = price
	if adjFactor > 0 && !math.IsNaN(adjFactor) && !math.IsInf(adjFactor, 0) {
		pos.LastAdjFactor = adjFactor
	}
	pos.Quantity += delta / price
	pos.Value = pos.Quantity * price
	if math.Abs(pos.Value) <= dust {
		d.clearActive(s)
		if !d.skipMapSync && l.Positions != nil {
			delete(l.Positions, d.table.keys[s])
		}
	}
}
