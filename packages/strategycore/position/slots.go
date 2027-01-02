package position

import (
	"errors"
	"math"
	"math/bits"
	"slices"

	"github.com/mooyang-code/moox/packages/stockrule"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
)

// SlotTable 维护持仓簿持仓键（engine.TargetKey）到连续槽位下标 uint32 的映射，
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

// SlotEntry 表示槽位级标量输入（价格、收盘价、复权因子、资金费率或成交额）。
type SlotEntry struct {
	Slot  uint32
	Value float64
}

// SlotTarget 表示槽位级目标权重与保持数量标记。
type SlotTarget struct {
	Slot   uint32
	Weight float64
	Hold   bool
}

// SlotStep 是零 map 分配的槽位级持仓簿步进输入，语义与 Step 逐位一致。
type SlotStep struct {
	Prices        []SlotEntry
	ClosePrices   []SlotEntry
	HasClose      bool
	AdjFactors    []SlotEntry
	NoBuySlots    []uint32
	NoSellSlots   []uint32
	Targets       []SlotTarget
	HoldSlots     []uint32
	Suspended     []uint32
	Funding       []SlotEntry
	HasFunding    bool
	Amounts       []SlotEntry
	OK            bool
	TrackCapacity bool
	// TradingDay 是本执行根所属的市场当地交易日键（YYYY-MM-DD，供 A 股 T+1 跨日解锁与当日买入锁仓使用）。
	TradingDay string
	// PairGroups 是当期建仓、调仓及目标消失正在平仓的配对双腿槽位组（供参与率/流动性限流两腿同步缩放）。
	PairGroups [][2]uint32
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

// slotBook 保存 Book 的槽位定长持仓数组、活跃槽位表与可复用每期暂存缓冲。
type slotBook struct {
	table *SlotTable

	// 槽位定长持仓数组与活跃位图/有序活跃列表（activeSlots 严格按 sortKeys 排序）
	slots       []Holding
	activeBits  []uint64
	activeSlots []uint32
	activeDirty bool
	activeCount int

	// 资金费快照（槽位索引 + 按 sortKeys 排列的活跃槽位列表）
	fundingValues []float64
	fundingSlots  []uint32

	// skipMapSync 为 true 时跳过每期 b.Positions / b.FundingBasis map 维护（仅在 SyncPositions / MarshalJSON 时物化）。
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
	slotStartVal     []float64
	slotBuys         []float64
	slotDeltaShares  []int64
	slotOrigDelta    []float64
	slotRawTraded    []float64
	slotReasonCode   []uint8

	tradingDay string
	pairGroups [][2]uint32

	targetSlots     []uint32
	tradableSlots   []uint32
	buySlots        []uint32
	unfilledSlots   []uint32
	liquidatedSlots []uint32
	flattenedSlots  []uint32
	zeroedSlots     []uint32
}

func newSlotBook(table *SlotTable) *slotBook {
	if table == nil {
		table = NewSlotTable(32)
	}
	d := &slotBook{table: table}
	if n := table.Len(); n > 0 {
		d.ensureCap(n, nil)
	}
	return d
}

func (d *slotBook) nextEpoch() {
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
func (d *slotBook) ensureCap(need int, publicPositions map[string]*Holding) {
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
	d.slotStartVal = growSlice(d.slotStartVal, need)
	d.slotBuys = growSlice(d.slotBuys, need)
	d.slotDeltaShares = growSlice(d.slotDeltaShares, need)
	d.slotOrigDelta = growSlice(d.slotOrigDelta, need)
	d.slotRawTraded = growSlice(d.slotRawTraded, need)
	d.slotReasonCode = growSlice(d.slotReasonCode, need)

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

func (d *slotBook) isActive(s uint32) bool {
	return int(s) < len(d.slots) && d.activeBits[s>>6]&(1<<(s&63)) != 0
}

func (d *slotBook) setActive(s uint32) {
	w := s >> 6
	bit := uint64(1) << (s & 63)
	if d.activeBits[w]&bit == 0 {
		d.activeBits[w] |= bit
		d.activeCount++
		d.activeDirty = true
	}
}

func (d *slotBook) clearActive(s uint32) {
	w := s >> 6
	bit := uint64(1) << (s & 63)
	if d.activeBits[w]&bit != 0 {
		d.activeBits[w] &^= bit
		d.slots[s] = Holding{}
		d.activeCount--
		d.activeDirty = true
	}
}

func (d *slotBook) ensureActiveSorted() {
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

func (d *slotBook) posValue(s uint32) float64 {
	if d.isActive(s) {
		return d.slots[s].Value
	}
	return 0
}

func (d *slotBook) posQty(s uint32) float64 {
	if d.isActive(s) {
		return d.slots[s].Quantity
	}
	return 0
}

func (d *slotBook) setPrice(s uint32, p float64) {
	d.priceEpoch[s] = d.epoch
	d.slotPrices[s] = p
}

func (d *slotBook) priceOf(s uint32) (float64, bool) {
	if int(s) < len(d.priceEpoch) && d.priceEpoch[s] == d.epoch {
		p := d.slotPrices[s]
		return p, p > 0
	}
	return 0, false
}

func (d *slotBook) setClosePrice(s uint32, p float64) {
	d.closeEpoch[s] = d.epoch
	d.slotClosePrices[s] = p
}

func (d *slotBook) closePriceOf(s uint32) (float64, bool) {
	if int(s) < len(d.closeEpoch) && d.closeEpoch[s] == d.epoch {
		p := d.slotClosePrices[s]
		return p, p > 0
	}
	return 0, false
}

func (d *slotBook) setAdj(s uint32, adj float64) {
	d.adjEpoch[s] = d.epoch
	d.slotAdj[s] = adj
}

func (d *slotBook) adjOf(s uint32) float64 {
	if int(s) < len(d.adjEpoch) && d.adjEpoch[s] == d.epoch {
		return d.slotAdj[s]
	}
	return 0
}

func (d *slotBook) setBarAmount(s uint32, amt float64) {
	d.barAmountEpoch[s] = d.epoch
	d.slotBarAmount[s] = amt
}

func (d *slotBook) barAmountOf(s uint32) float64 {
	if int(s) < len(d.barAmountEpoch) && d.barAmountEpoch[s] == d.epoch {
		return d.slotBarAmount[s]
	}
	return 0
}

func (d *slotBook) setTarget(s uint32, w float64) {
	if d.targetEpoch[s] != d.epoch {
		d.targetEpoch[s] = d.epoch
		d.targetSlots = append(d.targetSlots, s)
	}
	d.slotTargets[s] = w
}

func (d *slotBook) hasTarget(s uint32) bool {
	return int(s) < len(d.targetEpoch) && d.targetEpoch[s] == d.epoch
}

func (d *slotBook) targetOf(s uint32) float64 {
	if int(s) < len(d.targetEpoch) && d.targetEpoch[s] == d.epoch {
		return d.slotTargets[s]
	}
	return 0
}

func (d *slotBook) setFlag(s uint32, f uint8) {
	if d.flagEpoch[s] != d.epoch {
		d.flagEpoch[s] = d.epoch
		d.slotFlags[s] = f
		return
	}
	d.slotFlags[s] |= f
}

func (d *slotBook) hasFlag(s uint32, f uint8) bool {
	return int(s) < len(d.flagEpoch) && d.flagEpoch[s] == d.epoch && d.slotFlags[s]&f != 0
}

func (d *slotBook) setFundingRate(s uint32, rate float64) {
	d.fundingRateEpoch[s] = d.epoch
	d.slotFundingRate[s] = rate
}

func (d *slotBook) fundingRateOf(s uint32) (float64, bool) {
	if int(s) < len(d.fundingRateEpoch) && d.fundingRateEpoch[s] == d.epoch {
		return d.slotFundingRate[s], true
	}
	return 0, false
}

func (d *slotBook) markUnfilled(s uint32) {
	if !d.hasFlag(s, flagUnfilled) {
		d.setFlag(s, flagUnfilled)
		d.unfilledSlots = append(d.unfilledSlots, s)
	}
}

func (d *slotBook) clearFundingSnapshot() {
	for _, s := range d.fundingSlots {
		d.fundingValues[s] = 0
	}
	d.fundingSlots = d.fundingSlots[:0]
}

// syncFromPublicMapsIfNeeded 将外部直接改写过的 b.Positions / b.FundingBasis 同步进连续槽位。
func (b *Book) syncFromPublicMapsIfNeeded() {
	d := b.ensureSlots()
	if d.skipMapSync || d.positionsStale {
		return
	}
	posMatched := len(b.Positions) == d.activeCount
	if posMatched && d.activeCount > 0 {
		d.ensureActiveSorted()
		for _, s := range d.activeSlots {
			if b.Positions[d.table.keys[s]] != &d.slots[s] {
				posMatched = false
				break
			}
		}
	}
	if !posMatched {
		// b.Positions 的指针可能指向 d.slots 自身：必须先按值快照后再清零槽位，避免删键时把剩余持仓一并清空。
		type savedPos struct {
			key string
			pos Holding
		}
		var saved []savedPos
		if len(b.Positions) > 0 {
			saved = make([]savedPos, 0, len(b.Positions))
			for key, pos := range b.Positions {
				if pos == nil {
					continue
				}
				saved = append(saved, savedPos{key: key, pos: *pos})
			}
		}
		clear(d.activeBits)
		for _, s := range d.activeSlots {
			d.slots[s] = Holding{}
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
					b.Positions[d.table.keys[s]] = &d.slots[s]
					mask &= mask - 1
				}
			}
		}
	}

	if !d.fundingStale {
		fundMatched := len(b.FundingBasis) == len(d.fundingSlots)
		if fundMatched && len(d.fundingSlots) > 0 {
			for _, s := range d.fundingSlots {
				v, ok := b.FundingBasis[d.table.keys[s]]
				if !ok || math.Float64bits(v) != math.Float64bits(d.fundingValues[s]) {
					fundMatched = false
					break
				}
			}
		}
		if !fundMatched {
			d.clearFundingSnapshot()
			for key, v := range b.FundingBasis {
				s := d.table.Intern(key)
				d.ensureCap(d.table.Len(), b.Positions)
				d.fundingValues[s] = v
				d.fundingSlots = append(d.fundingSlots, s)
			}
			d.table.SortSlots(d.fundingSlots)
		}
	}
}

func (b *Book) ensureSlots() *slotBook {
	if b.slots == nil {
		b.slots = newSlotBook(nil)
		if len(b.Positions) > 0 || len(b.FundingBasis) > 0 {
			b.syncFromPublicMapsIfNeeded()
		}
	}
	return b.slots
}

// loadMarkMapInputs 将 map 形式的 Mark 输入装载进当期 epoch 缓冲。
func (b *Book) loadMarkMapInputs(prices, funding, adjFactors map[string]float64, suspended map[string]bool) {
	d := b.slots
	d.ensureCap(d.table.Len(), b.Positions)
	d.nextEpoch()
	d.tradingDay = ""
	d.pairGroups = d.pairGroups[:0]
	for key, p := range prices {
		if p <= 0 {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), b.Positions)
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

func (b *Book) loadRebalanceMapInputs(step Step) {
	d := b.slots
	d.ensureCap(d.table.Len(), b.Positions)
	d.nextEpoch()
	d.targetSlots = d.targetSlots[:0]
	d.tradingDay = step.TradingDay
	d.pairGroups = d.pairGroups[:0]
	for key, p := range step.Prices {
		if p <= 0 {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), b.Positions)
		d.setPrice(s, p)
	}
	for key, adj := range step.AdjFactors {
		if adj <= 0 || math.IsNaN(adj) || math.IsInf(adj, 0) {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), b.Positions)
		d.setAdj(s, adj)
	}
	for key, amt := range step.Amounts {
		if amt < 0 || math.IsNaN(amt) || math.IsInf(amt, 0) {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), b.Positions)
		d.setBarAmount(s, amt)
	}
	for key, susp := range step.Suspended {
		if !susp {
			continue
		}
		if s, ok := d.table.Lookup(key); ok {
			d.setFlag(s, flagSuspended)
		}
	}
	if !b.Bankrupt {
		for key, w := range step.Targets {
			s := d.table.Intern(key)
			d.ensureCap(d.table.Len(), b.Positions)
			d.setTarget(s, w)
		}
		for _, pair := range step.PairGroups {
			if pair[0] == "" || pair[1] == "" {
				continue
			}
			s0 := d.table.Intern(pair[0])
			s1 := d.table.Intern(pair[1])
			d.ensureCap(d.table.Len(), b.Positions)
			d.pairGroups = append(d.pairGroups, [2]uint32{s0, s1})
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

func (b *Book) loadFullMapInputs(step Step) {
	d := b.slots
	d.ensureCap(d.table.Len(), b.Positions)
	d.nextEpoch()
	d.targetSlots = d.targetSlots[:0]
	d.tradingDay = step.TradingDay
	d.pairGroups = d.pairGroups[:0]
	for key, p := range step.Prices {
		if p <= 0 {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), b.Positions)
		d.setPrice(s, p)
	}
	for key, cp := range step.ClosePrices {
		if cp <= 0 {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), b.Positions)
		d.setClosePrice(s, cp)
	}
	for key, adj := range step.AdjFactors {
		if adj <= 0 || math.IsNaN(adj) || math.IsInf(adj, 0) {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), b.Positions)
		d.setAdj(s, adj)
	}
	for key, amt := range step.Amounts {
		if amt < 0 || math.IsNaN(amt) || math.IsInf(amt, 0) {
			continue
		}
		s := d.table.Intern(key)
		d.ensureCap(d.table.Len(), b.Positions)
		d.setBarAmount(s, amt)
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
	if !b.Bankrupt {
		for key, w := range step.Targets {
			s := d.table.Intern(key)
			d.ensureCap(d.table.Len(), b.Positions)
			d.setTarget(s, w)
		}
		for _, pair := range step.PairGroups {
			if pair[0] == "" || pair[1] == "" {
				continue
			}
			s0 := d.table.Intern(pair[0])
			s1 := d.table.Intern(pair[1])
			d.ensureCap(d.table.Len(), b.Positions)
			d.pairGroups = append(d.pairGroups, [2]uint32{s0, s1})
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

func (b *Book) loadSlotInputs(step SlotStep, loadTargets bool) {
	d := b.slots
	d.ensureCap(d.table.Len(), b.Positions)
	d.nextEpoch()
	d.targetSlots = d.targetSlots[:0]
	d.tradingDay = step.TradingDay
	d.pairGroups = d.pairGroups[:0]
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
	if loadTargets && !b.Bankrupt {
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
		if len(step.PairGroups) > 0 {
			d.pairGroups = append(d.pairGroups[:0], step.PairGroups...)
		}
	}
}

func (b *Book) defaultCostModel() DefaultCostModel {
	return DefaultCostModel{
		SpotFeeRate:  b.SpotFeeRate,
		SwapFeeRate:  b.SwapFeeRate,
		SlippageRate: b.SlippageRate,
	}
}

func (b *Book) stockCostModel() StockCostModel {
	if b.CostModel == nil {
		return nil
	}
	sm, _ := b.CostModel.(StockCostModel)
	return sm
}

func (b *Book) impactConfig() ImpactConfig {
	if b.CostModel == nil {
		return ImpactConfig{}
	}
	if ic, ok := b.CostModel.(ImpactCostModel); ok {
		return ic.ImpactParams()
	}
	return ImpactConfig{}
}

func (b *Book) tradeCost(req TradeRequest) TradeCost {
	if req.Notional <= 0 && (req.Shares <= 0 || req.Price <= 0) {
		return TradeCost{}
	}
	if b.CostModel != nil {
		return b.CostModel.TradeCost(req)
	}
	return b.defaultCostModel().TradeCost(req)
}

// clampSpotSellCost 保证全部现货/股票平仓与卖出路径（常规卖出、缺价清算、爆仓平仓）满足：
//   - 当 fee + slip <= sellNotional 时，原样返回费用与净现金增量 sellNotional - slip - fee（与一期逐位恒等）；
//   - 当微小零股卖单出现 fee + slip > sellNotional 时，将 fee 与 slip 按原比例同步封顶至 sellNotional，净现金增量为 0，
//     既防止零股卖出扣出负现金，又严格保持 EquityAfter - prevEquity + Fee + Slippage + Funding == PricePnL 拆账恒等式。
func clampSpotSellCost(sellNotional, fee, slip float64) (clampedFee, clampedSlip, netCash float64) {
	if sellNotional <= 0 {
		return 0, 0, 0
	}
	totalCost := float64(fee + slip)
	if totalCost <= sellNotional {
		net := float64(float64(sellNotional-slip) - fee)
		if net < 0 {
			net = 0
		}
		return fee, slip, net
	}
	if totalCost <= 0 {
		return 0, 0, sellNotional
	}
	clampedFee = float64(sellNotional * float64(fee/totalCost))
	if clampedFee > sellNotional {
		clampedFee = sellNotional
	}
	if clampedFee < 0 {
		clampedFee = 0
	}
	clampedSlip = float64(sellNotional - clampedFee)
	return clampedFee, clampedSlip, 0
}

func (b *Book) estimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal float64) float64 {
	if b.CostModel != nil {
		return b.CostModel.EstimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal)
	}
	return b.defaultCostModel().EstimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal)
}

func (b *Book) spotBuyCashMultiplier() float64 {
	if b.CostModel != nil {
		return b.CostModel.SpotBuyCashMultiplier()
	}
	return b.defaultCostModel().SpotBuyCashMultiplier()
}

func (b *Book) recordMarkPricePnLSlot(outcome *Outcome, s uint32, quantity, oldPrice, newPrice float64) {
	pnl := float64(quantity * (newPrice - oldPrice))
	if !b.slots.table.isSwap[s] {
		outcome.LongPricePnL += pnl
		return
	}
	if quantity > 0 {
		outcome.LongPricePnL += pnl
	} else if quantity < 0 {
		outcome.ShortPricePnL += pnl
	}
}

func (b *Book) recordLegTradeSlot(outcome *Outcome, s uint32, longNotional, shortNotional float64, longSide, shortSide TradeSide, price float64, trackCapacity bool) (fee, slip float64) {
	return b.recordLegTradeSlotExt(outcome, s, longNotional, shortNotional, longSide, shortSide, price, 0, 0, false, false, trackCapacity)
}

func (b *Book) recordLegTradeSlotExt(
	outcome *Outcome,
	s uint32,
	longNotional, shortNotional float64,
	longSide, shortSide TradeSide,
	price float64,
	shares int64,
	impactNotional float64,
	isExiting bool,
	clampSpotSell bool,
	trackCapacity bool,
) (fee, slip float64) {
	isSwap := b.slots.table.isSwap[s]
	barAmt := b.slots.barAmountOf(s)
	var longCost, shortCost TradeCost
	if longNotional > 0 {
		longCost = b.tradeCost(TradeRequest{
			IsSwap:         isSwap,
			Side:           longSide,
			Notional:       longNotional,
			Price:          price,
			BarAmount:      barAmt,
			Shares:         shares,
			ImpactNotional: impactNotional,
			IsExiting:      isExiting,
		})
		if clampSpotSell && !isSwap && longSide == TradeSell {
			longCost.Fee, longCost.Slippage, _ = clampSpotSellCost(longNotional, longCost.Fee, longCost.Slippage)
		}
	}
	if shortNotional > 0 {
		shortCost = b.tradeCost(TradeRequest{
			IsSwap:         isSwap,
			Side:           shortSide,
			Notional:       shortNotional,
			Price:          price,
			BarAmount:      barAmt,
			ImpactNotional: impactNotional,
			IsExiting:      isExiting,
		})
	}
	notional := float64(longNotional + shortNotional)
	fee = float64(longCost.Fee + shortCost.Fee)
	slip = float64(longCost.Slippage + shortCost.Slippage)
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
		outcome.TradedByKey[b.slots.table.keys[s]] += notional
	}
	return fee, slip
}

func (b *Book) equitySlots() float64 {
	d := b.slots
	d.ensureActiveSorted()
	total := b.Cash
	isSwap := d.table.isSwap
	slots := d.slots
	for _, s := range d.activeSlots {
		if !isSwap[s] {
			total += slots[s].Value
		}
	}
	return total
}

func (b *Book) valuesSlots() (spot, swapNet, swapGross, longGross, shortGross float64) {
	d := b.slots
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

func (b *Book) payFundingSlots(outcome *Outcome) float64 {
	d := b.slots
	if len(d.fundingSlots) == 0 {
		b.FundingBasis = nil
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
	b.Cash -= paid
	d.clearFundingSnapshot()
	if !d.skipMapSync {
		b.FundingBasis = nil
		d.fundingStale = false
	} else {
		d.fundingStale = true
	}
	return paid
}

func (b *Book) snapshotFundingBasisSlots() {
	d := b.slots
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
		b.FundingBasis = nil
	} else {
		fb := make(map[string]float64, len(d.fundingSlots))
		for _, s := range d.fundingSlots {
			fb[d.table.keys[s]] = d.fundingValues[s]
		}
		b.FundingBasis = fb
	}
	d.fundingStale = false
}

func (b *Book) unlockT1Slots() {
	d := b.slots
	if d.tradingDay == "" || d.activeCount == 0 {
		return
	}
	d.ensureActiveSorted()
	for _, s := range d.activeSlots {
		pos := &d.slots[s]
		if pos.LockedDay != "" && pos.LockedDay != d.tradingDay {
			pos.LockedQty = 0
			pos.LockedDay = ""
		}
	}
}

func (b *Book) validateStockStep(stockModel StockCostModel, checkTargets bool) error {
	if stockModel == nil {
		return nil
	}
	d := b.slots
	d.ensureActiveSorted()
	hasTargets := checkTargets && len(d.targetSlots) > 0
	if stockModel.IsT1() && d.tradingDay == "" && (d.activeCount > 0 || hasTargets) {
		return errors.New("A 股 T+1 持仓簿步进缺少交易日标识 TradingDay")
	}
	for _, s := range d.activeSlots {
		if err := stockModel.ValidateKey(d.table.keys[s], d.table.isSwap[s], 0); err != nil {
			return err
		}
	}
	if checkTargets {
		for _, s := range d.targetSlots {
			w := d.slotTargets[s]
			if w == 0 {
				continue
			}
			if err := stockModel.ValidateKey(d.table.keys[s], d.table.isSwap[s], w); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Book) markActiveSlotWithPrice(outcome *Outcome, s uint32, price, adj float64, isStock bool) (zeroed bool) {
	d := b.slots
	position := &d.slots[s]
	if !isStock {
		applyPositionAdjFactor(position, adj)
		b.recordMarkPricePnLSlot(outcome, s, position.Quantity, position.LastPrice, price)
		if d.table.isSwap[s] {
			b.Cash += float64(position.Quantity * (price - position.LastPrice))
		}
		position.LastPrice = price
		position.Frozen = false
		position.MissingBars = 0
		position.Value = position.Quantity * position.LastPrice
		return false
	}

	oldValue := position.Value
	cashInLieu := 0.0
	if adj > 0 && !math.IsNaN(adj) && !math.IsInf(adj, 0) {
		if position.LastAdjFactor > 0 && adj != position.LastAdjFactor {
			ratio := float64(adj / position.LastAdjFactor)
			if ratio > 0 && !math.IsNaN(ratio) && !math.IsInf(ratio, 0) {
				exPrice := float64(position.LastPrice / ratio)
				exactQty := float64(position.Quantity * ratio)
				newQty := float64(FloorToStockShares(exactQty))
				remShares := math.Max(0, float64(exactQty-newQty))
				cashInLieu = float64(remShares * exPrice)
				b.Cash = float64(b.Cash + cashInLieu)
				position.Quantity = newQty
				if position.LockedQty > 0 {
					scaledLocked := float64(FloorToStockShares(float64(position.LockedQty * ratio)))
					position.LockedQty = math.Max(0, math.Min(newQty, scaledLocked))
				}
				position.LastPrice = exPrice
			}
		}
		position.LastAdjFactor = adj
	}
	position.LastPrice = price
	position.Frozen = false
	position.MissingBars = 0
	position.Value = float64(position.Quantity * price)
	pnl := float64(float64(position.Value+cashInLieu) - oldValue)
	outcome.LongPricePnL = float64(outcome.LongPricePnL + pnl)
	return position.Quantity <= 0
}

func (b *Book) clearZeroedSlots() {
	d := b.slots
	if len(d.zeroedSlots) == 0 {
		return
	}
	for _, s := range d.zeroedSlots {
		d.clearActive(s)
		if !d.skipMapSync && b.Positions != nil {
			delete(b.Positions, d.table.keys[s])
		} else if d.skipMapSync {
			d.positionsStale = true
		}
	}
	d.zeroedSlots = d.zeroedSlots[:0]
}

func (b *Book) markSlots(hasFunding bool) Outcome {
	d := b.slots
	stockModel := b.stockCostModel()
	if err := b.validateStockStep(stockModel, false); err != nil {
		eq := b.equitySlots()
		out := Outcome{EquityBefore: eq, EquityAfter: eq, Err: err}
		out.SpotValue, out.SwapValue, out.SwapGrossValue, out.LongGrossValue, out.ShortGrossValue = b.valuesSlots()
		return out
	}
	b.unlockT1Slots()
	d.ensureActiveSorted()
	d.zeroedSlots = d.zeroedSlots[:0]
	outcome := Outcome{}
	isStock := stockModel != nil
	slots := d.slots
	for _, s := range d.activeSlots {
		position := &slots[s]
		if price, ok := d.priceOf(s); ok {
			if b.markActiveSlotWithPrice(&outcome, s, price, d.adjOf(s), isStock) {
				d.zeroedSlots = append(d.zeroedSlots, s)
			}
		} else {
			position.Frozen = true
			if !d.hasFlag(s, flagSuspended) {
				position.MissingBars++
			}
			if isStock {
				position.Value = float64(position.Quantity * position.LastPrice)
			} else {
				position.Value = position.Quantity * position.LastPrice
			}
		}
	}
	b.clearZeroedSlots()
	if hasFunding {
		outcome.Funding = b.payFundingSlots(&outcome)
		b.snapshotFundingBasisSlots()
	}
	outcome.EquityBefore = b.equitySlots()
	if !b.Bankrupt && outcome.EquityBefore <= 0 && (d.activeCount > 0 || b.Cash < 0) {
		b.Bankrupt, outcome.Bankrupt = true, true
	}
	if d.skipMapSync {
		d.positionsStale = true
	}
	return outcome
}

func (b *Book) flattenBankruptSlots(useClose bool, outcome *Outcome) []string {
	d := b.slots
	d.ensureActiveSorted()
	d.flattenedSlots = d.flattenedSlots[:0]
	stockModel := b.stockCostModel()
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
		var shares int64
		if stockModel != nil && !isSwap[s] {
			shares = int64(math.Round(position.Quantity))
		}
		fee, slip := b.recordLegTradeSlotExt(outcome, s, longNotional, shortNotional, longSide, shortSide, price, shares, notional, true, !isSwap[s], false)
		if isSwap[s] {
			b.Cash -= fee + slip
		} else {
			_, _, netCash := clampSpotSellCost(position.Value, fee, slip)
			b.Cash = float64(b.Cash + netCash)
		}
		d.activeBits[s>>6] &^= uint64(1) << (s & 63)
		d.slots[s] = Holding{}
		d.activeCount--
		if !d.skipMapSync && b.Positions != nil {
			delete(b.Positions, d.table.keys[s])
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

func (b *Book) stepNextOpenSlots(okBar, hasFunding, trackCapacity bool) Outcome {
	d := b.slots
	stockModel := b.stockCostModel()
	if err := b.validateStockStep(stockModel, okBar); err != nil {
		eq := b.equitySlots()
		out := Outcome{EquityBefore: eq, EquityAfter: eq, Err: err}
		out.SpotValue, out.SwapValue, out.SwapGrossValue, out.LongGrossValue, out.ShortGrossValue = b.valuesSlots()
		return out
	}
	b.unlockT1Slots()
	d.ensureActiveSorted()
	d.zeroedSlots = d.zeroedSlots[:0]
	outcome := Outcome{}
	isStock := stockModel != nil
	slots := d.slots
	for _, s := range d.activeSlots {
		position := &slots[s]
		if openPrice, ok := d.priceOf(s); ok {
			if b.markActiveSlotWithPrice(&outcome, s, openPrice, d.adjOf(s), isStock) {
				d.zeroedSlots = append(d.zeroedSlots, s)
			}
		} else {
			position.Frozen = true
			if !d.hasFlag(s, flagSuspended) {
				if _, hasClose := d.closePriceOf(s); !hasClose {
					position.MissingBars++
				}
			}
			if isStock {
				position.Value = float64(position.Quantity * position.LastPrice)
			} else {
				position.Value = position.Quantity * position.LastPrice
			}
		}
	}
	b.clearZeroedSlots()
	if hasFunding {
		outcome.Funding = b.payFundingSlots(&outcome)
	}
	outcome.EquityBefore = b.equitySlots()
	if !b.Bankrupt && outcome.EquityBefore <= 0 && (d.activeCount > 0 || b.Cash < 0) {
		b.Bankrupt, outcome.Bankrupt = true, true
	}
	if b.Bankrupt && !okBar && d.activeCount > 0 {
		b.flattenBankruptSlots(false, &outcome)
	}
	outcome = b.rebalanceSlots(outcome, okBar, trackCapacity)
	if outcome.Err != nil {
		return outcome
	}

	d.ensureActiveSorted()
	d.zeroedSlots = d.zeroedSlots[:0]
	slots = d.slots
	for _, s := range d.activeSlots {
		position := &slots[s]
		if closePrice, ok := d.closePriceOf(s); ok {
			if b.markActiveSlotWithPrice(&outcome, s, closePrice, d.adjOf(s), isStock) {
				d.zeroedSlots = append(d.zeroedSlots, s)
			}
		} else {
			position.Frozen = true
			if isStock {
				position.Value = float64(position.Quantity * position.LastPrice)
			} else {
				position.Value = position.Quantity * position.LastPrice
			}
		}
	}
	b.clearZeroedSlots()
	if !b.Bankrupt && b.equitySlots() <= 0 && (d.activeCount > 0 || b.Cash < 0) {
		b.Bankrupt, outcome.Bankrupt = true, true
	}
	if b.Bankrupt && d.activeCount > 0 {
		outcome.CloseFlattened = b.flattenBankruptSlots(true, &outcome)
	}
	if hasFunding {
		b.snapshotFundingBasisSlots()
	}
	outcome.EquityAfter = b.equitySlots()
	outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = b.valuesSlots()
	if d.skipMapSync {
		d.positionsStale = true
	}
	return outcome
}

func (b *Book) rebalanceSlots(outcome Outcome, okBar, trackCapacity bool) Outcome {
	if outcome.Err != nil {
		return outcome
	}
	d := b.slots
	dust := float64(dustRatio * math.Max(outcome.EquityBefore, 1))
	if !okBar {
		outcome.EquityAfter = outcome.EquityBefore
		outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = b.valuesSlots()
		return outcome
	}

	stockModel := b.stockCostModel()
	if err := b.validateStockStep(stockModel, true); err != nil {
		outcome.Err = err
		outcome.EquityAfter = outcome.EquityBefore
		outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = b.valuesSlots()
		return outcome
	}

	// 1. 清算缺价达到阈值的冻结持仓（原地压缩 activeSlots，保持 sortKeys 顺序）。
	d.ensureActiveSorted()
	d.liquidatedSlots = d.liquidatedSlots[:0]
	isSwap := d.table.isSwap
	keep := 0
	for _, s := range d.activeSlots {
		position := d.slots[s]
		if position.Frozen && !d.hasFlag(s, flagSuspended) && b.LiquidateAfter > 0 && position.MissingBars >= b.LiquidateAfter {
			notional := math.Abs(position.Value)
			longNotional, shortNotional := notional, 0.0
			longSide, shortSide := TradeSell, TradeBuy
			if isSwap[s] && position.Quantity < 0 {
				longNotional, shortNotional = 0, notional
			}
			var shares int64
			if stockModel != nil && !isSwap[s] {
				shares = int64(math.Round(position.Quantity))
			}
			fee, slip := b.recordLegTradeSlotExt(&outcome, s, longNotional, shortNotional, longSide, shortSide, position.LastPrice, shares, notional, true, !isSwap[s], false)
			if isSwap[s] {
				b.Cash -= fee + slip
			} else {
				_, _, netCash := clampSpotSellCost(position.Value, fee, slip)
				b.Cash = float64(b.Cash + netCash)
			}
			d.liquidatedSlots = append(d.liquidatedSlots, s)
			d.activeBits[s>>6] &^= uint64(1) << (s & 63)
			d.slots[s] = Holding{}
			d.activeCount--
			if !d.skipMapSync && b.Positions != nil {
				delete(b.Positions, d.table.keys[s])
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

	equity := b.equitySlots()
	bankrupt := b.Bankrupt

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
	if !bankrupt && b.RebalanceThreshold > 0 && equity > 0 {
		for _, s := range d.tradableSlots {
			target := float64(d.targetOf(s) * equity)
			current := d.posValue(s)
			if target*current > 0 && math.Abs(target-current) <= float64(math.Abs(target)*b.RebalanceThreshold) {
				d.setFlag(s, flagHold)
			}
		}
	}

	trackCap := trackCapacity && !bankrupt
	impactCfg := b.impactConfig()
	if stockModel != nil || impactCfg.Enabled() {
		return b.rebalanceExtendedSlots(outcome, equity, dust, trackCap, stockModel, impactCfg)
	}

	hasCustomCost := b.CostModel != nil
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
			adjDelta := b.CostModel.AdjustSpotOrder(d.table.keys[s], d.posQty(s), rawDelta, d.slotPrices[s], dust)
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
		next := equity - b.estimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal)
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

	// 6. 先卖现货释放现金（费用超过极小卖单名义金额时同步封顶，杜绝卖单扣出负现金）。
	for _, s := range d.tradableSlots {
		if isSwap[s] {
			continue
		}
		current := d.posValue(s)
		if d.slotDesired[s] >= current-dust {
			continue
		}
		sell := current - d.slotDesired[s]
		fee, slip := b.recordLegTradeSlotExt(&outcome, s, sell, 0, TradeSell, TradeBuy, d.slotPrices[s], 0, sell, true, true, trackCap)
		_, _, netCash := clampSpotSellCost(sell, fee, slip)
		b.Cash += netCash
		b.adjustSlot(s, -sell, d.slotPrices[s], d.adjOf(s), dust)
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
			fee, slip := b.recordLegTradeSlot(&outcome, s, longNotional, shortNotional, longSide, shortSide, d.slotPrices[s], trackCap)
			b.tradeSwapSlot(s, delta, d.slotPrices[s], d.adjOf(s), dust, fee, slip)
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
		need := float64(total * b.spotBuyCashMultiplier())
		if need > b.Cash {
			scale = math.Max(b.Cash, 0) / need
			if need-b.Cash > dust {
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
				if adjBuy := b.CostModel.AdjustSpotOrder(d.table.keys[s], d.posQty(s), buy, d.slotPrices[s], dust); adjBuy != buy {
					buy = adjBuy
				}
			}
			if buy <= dust {
				continue
			}
			fee, slip := b.recordLegTradeSlot(&outcome, s, buy, 0, TradeBuy, TradeSell, d.slotPrices[s], trackCap)
			b.Cash -= buy + slip + fee
			b.adjustSlot(s, buy, d.slotPrices[s], d.adjOf(s), dust)
		}
		negCashTol := -float64(1e-9 * math.Max(equity, 1))
		if b.Cash < 0 && b.Cash > negCashTol {
			b.Cash = 0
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
	outcome.EquityAfter = b.equitySlots()
	outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = b.valuesSlots()
	if outcome.EquityBefore > 0 {
		outcome.Turnover = outcome.Traded / 2 / outcome.EquityBefore
	}
	if d.skipMapSync {
		d.positionsStale = true
	}
	return outcome
}

const (
	unfilledReasonNone uint8 = iota
	unfilledReasonLimitUp
	unfilledReasonLimitDown
	unfilledReasonTPlus1
	unfilledReasonNoLiquidity
	unfilledReasonParticipationCap
	unfilledReasonPairSync
	unfilledReasonLotOrCash
)

func unfilledReasonString(code uint8) string {
	switch code {
	case unfilledReasonLimitUp:
		return "limit_up"
	case unfilledReasonLimitDown:
		return "limit_down"
	case unfilledReasonTPlus1:
		return "t_plus_1"
	case unfilledReasonNoLiquidity:
		return "no_liquidity"
	case unfilledReasonParticipationCap:
		return "participation_cap"
	case unfilledReasonPairSync:
		return "pair_liquidity_sync"
	case unfilledReasonLotOrCash:
		return "lot_or_cash"
	default:
		return ""
	}
}

func (b *Book) lockedSharesOf(s uint32, stockModel StockCostModel) int64 {
	if stockModel == nil || !stockModel.IsT1() {
		return 0
	}
	d := b.slots
	if !d.isActive(s) {
		return 0
	}
	pos := &d.slots[s]
	if pos.LockedDay == d.tradingDay && pos.LockedQty > 0 {
		return int64(math.Round(pos.LockedQty))
	}
	return 0
}

// rebalanceExtendedSlots 执行三地股票整股规则、T+1 锁仓、平方根市场冲击、单根参与率封顶、配对同步缩放与防震荡现金夹紧调仓。
func (b *Book) rebalanceExtendedSlots(
	outcome Outcome,
	equity, dust float64,
	trackCap bool,
	stockModel StockCostModel,
	impactCfg ImpactConfig,
) Outcome {
	d := b.slots
	bankrupt := b.Bankrupt
	isSwap := d.table.isSwap
	hasCustomCost := b.CostModel != nil
	hasImpactOrPart := impactCfg.Enabled()
	pMax := impactCfg.MaxParticipationRate

	// syncPairGroups 将配对双腿按 min(alpha_A, alpha_B) 同步缩放到同一达成比例（覆盖流动性/参与率截断、单腿缺价及期现换仓现金缩减）。
	syncPairGroups := func(adjusted float64, setReason func(s uint32, reason string)) {
		if bankrupt || len(d.pairGroups) == 0 {
			return
		}
		for _, pair := range d.pairGroups {
			sA, sB := pair[0], pair[1]
			tradA := d.hasFlag(sA, flagTradable)
			tradB := d.hasFlag(sB, flagTradable)
			if !tradA && !tradB {
				continue
			}
			alphaA, alphaB := 1.0, 1.0
			var startA, startB, origA, origB float64
			if tradA {
				startA = d.slotStartVal[sA]
				origA = d.slotOrigDelta[sA]
				curA := float64(d.slotDesired[sA] - startA)
				if math.Abs(origA) > dust {
					alphaA = math.Min(1.0, float64(math.Abs(curA)/math.Abs(origA)))
				}
			} else if !d.hasFlag(sA, flagHold) && math.Abs(float64(float64(d.targetOf(sA)*adjusted)-d.posValue(sA))) > dust {
				alphaA = 0
			}
			if tradB {
				startB = d.slotStartVal[sB]
				origB = d.slotOrigDelta[sB]
				curB := float64(d.slotDesired[sB] - startB)
				if math.Abs(origB) > dust {
					alphaB = math.Min(1.0, float64(math.Abs(curB)/math.Abs(origB)))
				}
			} else if !d.hasFlag(sB, flagHold) && math.Abs(float64(float64(d.targetOf(sB)*adjusted)-d.posValue(sB))) > dust {
				alphaB = 0
			}
			alpha := math.Min(alphaA, alphaB)
			if alpha >= 1.0-1e-12 {
				continue
			}
			scaleLeg := func(s uint32, trad bool, startVal, orig, curAlpha float64) {
				if !trad || math.Abs(orig) <= dust || curAlpha <= alpha+1e-12 {
					return
				}
				// 第 6 步已执行完毕的现货/股票卖单禁止在第 6.5 步回改目标值。
				if setReason != nil && !isSwap[s] && float64(d.slotDesired[s]-startVal) < -dust {
					return
				}
				scaled := float64(orig * alpha)
				if math.Abs(scaled) <= dust {
					scaled = 0
				}
				if stockModel != nil && !isSwap[s] {
					lot, _ := stockModel.LotRuleForKey(d.table.keys[s])
					price := d.slotPrices[s]
					if scaled > 0 {
						want := FloorToStockShares(float64(scaled / price))
						sh := stockrule.BuyShares(want, lot)
						d.slotDeltaShares[s] = sh
						scaled = float64(float64(sh) * price)
					} else if scaled < 0 {
						curShares := FloorToStockShares(d.posQty(s))
						sellable := max(int64(0), curShares-b.lockedSharesOf(s, stockModel))
						want := FloorToStockShares(float64((-scaled) / price))
						sh, _ := stockrule.SellShares(min(-d.slotDeltaShares[s], want), sellable, lot)
						d.slotDeltaShares[s] = -sh
						scaled = -float64(float64(sh) * price)
					} else {
						d.slotDeltaShares[s] = 0
					}
				}
				d.slotDesired[s] = float64(startVal + scaled)
				if setReason != nil {
					setReason(s, "pair_liquidity_sync")
				} else if d.slotReasonCode[s] == unfilledReasonNone {
					d.slotReasonCode[s] = unfilledReasonPairSync
				}
			}
			scaleLeg(sA, tradA, startA, origA, alphaA)
			scaleLeg(sB, tradB, startB, origB, alphaB)
		}
	}

	// planAt 给定候选目标基数 adjusted，计算各 tradableSlots 的预计目标值、整股变动、原始未截断成交额与未达成原因码。
	planAt := func(adjusted float64) {
		for _, s := range d.tradableSlots {
			d.slotDeltaShares[s] = 0
			d.slotOrigDelta[s] = 0
			d.slotRawTraded[s] = 0
			d.slotReasonCode[s] = unfilledReasonNone

			price := d.slotPrices[s]
			currentVal := d.posValue(s)
			d.slotStartVal[s] = currentVal
			if bankrupt {
				d.slotDesired[s] = 0
				if stockModel != nil && !isSwap[s] {
					d.slotDeltaShares[s] = -FloorToStockShares(d.posQty(s))
				}
				continue
			}
			if d.hasFlag(s, flagHold) {
				d.slotDesired[s] = currentVal
				continue
			}

			rawTarget := float64(d.targetOf(s) * adjusted)
			if rawTarget < 0 && !isSwap[s] {
				rawTarget = 0
			}
			if d.hasFlag(s, flagNoBuy) && rawTarget > currentVal+dust {
				d.slotDesired[s] = currentVal
				d.slotReasonCode[s] = unfilledReasonLimitUp
				continue
			}
			if d.hasFlag(s, flagNoSell) && rawTarget < currentVal-dust {
				d.slotDesired[s] = currentVal
				d.slotReasonCode[s] = unfilledReasonLimitDown
				continue
			}

			var deltaVal float64
			var deltaShares int64
			if stockModel != nil && !isSwap[s] {
				lot, _ := stockModel.LotRuleForKey(d.table.keys[s])
				curShares := FloorToStockShares(d.posQty(s))
				sellable := max(int64(0), curShares-b.lockedSharesOf(s, stockModel))
				if rawTarget > currentVal+dust {
					wantBuy := FloorToStockShares(float64(float64(rawTarget-currentVal) / price))
					buyShares := stockrule.BuyShares(wantBuy, lot)
					deltaShares = buyShares
					deltaVal = float64(float64(buyShares) * price)
					if curShares == 0 && buyShares == 0 {
						d.slotReasonCode[s] = unfilledReasonLotOrCash
					}
				} else if rawTarget < currentVal-dust {
					var wantSell int64
					if rawTarget <= dust {
						wantSell = curShares
					} else {
						wantSell = min(curShares, FloorToStockShares(float64(float64(currentVal-rawTarget)/price)))
					}
					fullSell, _ := stockrule.SellShares(wantSell, curShares, lot)
					sellShares, _ := stockrule.SellShares(wantSell, sellable, lot)
					if sellShares < fullSell {
						d.slotReasonCode[s] = unfilledReasonTPlus1
					}
					deltaShares = -sellShares
					deltaVal = -float64(float64(sellShares) * price)
				}
			} else {
				deltaVal = float64(rawTarget - currentVal)
				if !isSwap[s] && hasCustomCost {
					adjDelta := b.CostModel.AdjustSpotOrder(d.table.keys[s], d.posQty(s), deltaVal, price, dust)
					if float64(currentVal+adjDelta) < 0 {
						adjDelta = -currentVal
					}
					deltaVal = adjDelta
				}
				if math.Abs(deltaVal) <= dust {
					deltaVal = 0
				}
			}

			d.slotOrigDelta[s] = deltaVal
			d.slotRawTraded[s] = math.Abs(deltaVal)

			// 流动性守卫（V_bar <= 0）与单根最大成交参与率（p_max > 0）截断。
			if hasImpactOrPart && math.Abs(deltaVal) > dust {
				vBar := d.barAmountOf(s)
				wantVal := float64(currentVal + deltaVal)
				if vBar <= 0 {
					if !isSwap[s] {
						if deltaVal > 0 {
							deltaVal = 0
							deltaShares = 0
							d.slotReasonCode[s] = unfilledReasonNoLiquidity
						}
					} else {
						switch {
						case (currentVal >= 0 && deltaVal > 0) || (currentVal <= 0 && deltaVal < 0):
							// 纯开仓或同向加仓：无流动性直接拒单。
							deltaVal = 0
							d.slotReasonCode[s] = unfilledReasonNoLiquidity
						case (currentVal > 0 && wantVal < -dust) || (currentVal < 0 && wantVal > dust):
							// 永续跨零反手：允许平掉既有仓位，拒绝反向新开仓。
							deltaVal = -currentVal
							d.slotReasonCode[s] = unfilledReasonNoLiquidity
						}
					}
				} else if pMax > 0 {
					qCap := float64(pMax * vBar)
					if math.Abs(deltaVal) > qCap+dust {
						if stockModel != nil && !isSwap[s] {
							lot, _ := stockModel.LotRuleForKey(d.table.keys[s])
							maxShares := FloorToStockShares(float64(qCap / price))
							if deltaShares > 0 {
								capped := stockrule.BuyShares(min(deltaShares, maxShares), lot)
								deltaShares = capped
								deltaVal = float64(float64(capped) * price)
							} else if deltaShares < 0 {
								curShares := FloorToStockShares(d.posQty(s))
								sellable := max(int64(0), curShares-b.lockedSharesOf(s, stockModel))
								capped, _ := stockrule.SellShares(min(-deltaShares, maxShares), sellable, lot)
								deltaShares = -capped
								deltaVal = -float64(float64(capped) * price)
							}
						} else {
							// 永续跨零反手时平旧仓与开新仓共享同一根 Q_cap，按 delta 方向截断自动优先平旧仓。
							deltaVal = math.Copysign(qCap, deltaVal)
						}
						d.slotReasonCode[s] = unfilledReasonParticipationCap
					}
				}
			}

			d.slotDeltaShares[s] = deltaShares
			d.slotDesired[s] = float64(currentVal + deltaVal)
		}

		if !bankrupt && len(d.pairGroups) > 0 {
			syncPairGroups(adjusted, nil)
		}
	}

	estimatePlannedCost := func() float64 {
		est := 0.0
		for _, s := range d.tradableSlots {
			currentVal := d.posValue(s)
			delta := float64(d.slotDesired[s] - currentVal)
			if math.Abs(delta) <= dust {
				continue
			}
			price := d.slotPrices[s]
			barAmt := d.barAmountOf(s)
			if !isSwap[s] {
				notional := math.Abs(delta)
				shares := d.slotDeltaShares[s]
				if shares < 0 {
					shares = -shares
				}
				side := TradeBuy
				isExit := false
				if delta < 0 {
					side = TradeSell
					isExit = true
				}
				c := b.tradeCost(TradeRequest{
					IsSwap:    false,
					Side:      side,
					Notional:  notional,
					Price:     price,
					BarAmount: barAmt,
					Shares:    shares,
					IsExiting: isExit,
				})
				if side == TradeSell {
					cf, cs, _ := clampSpotSellCost(notional, c.Fee, c.Slippage)
					est = float64(est + float64(cf+cs))
				} else {
					est = float64(est + float64(c.Fee+c.Slippage))
				}
				continue
			}
			longN, shortN := splitSwapTradeNotional(currentVal, delta)
			combined := float64(longN + shortN)
			longSide, shortSide := swapLegSides(delta)
			if longN > 0 {
				c := b.tradeCost(TradeRequest{
					IsSwap:         true,
					Side:           longSide,
					Notional:       longN,
					Price:          price,
					BarAmount:      barAmt,
					ImpactNotional: combined,
					IsExiting:      currentVal > 0 && delta < 0,
				})
				est = float64(est + float64(c.Fee+c.Slippage))
			}
			if shortN > 0 {
				c := b.tradeCost(TradeRequest{
					IsSwap:         true,
					Side:           shortSide,
					Notional:       shortN,
					Price:          price,
					BarAmount:      barAmt,
					ImpactNotional: combined,
					IsExiting:      currentVal < 0 && delta > 0,
				})
				est = float64(est + float64(c.Fee+c.Slippage))
			}
		}
		return est
	}

	// 4. 逐槽位精确费用迭代与阶梯防震荡单调收敛（相邻两轮方向反转时取 min(next, adjusted) 单调上界）。
	adjusted := math.Max(equity, 0)
	prevAdjusted := adjusted
	oscCeil := math.Inf(1)
	convTol := float64(convergenceTolerance * math.Max(math.Abs(equity), 1))
	for iteration := 0; iteration < maxIterations; iteration++ {
		planAt(adjusted)
		next := math.Max(0, float64(equity-estimatePlannedCost()))
		if next > oscCeil {
			next = oscCeil
		}
		if math.Abs(float64(next-adjusted)) <= convTol {
			adjusted = next
			break
		}
		if iteration > 0 {
			d1 := float64(next - adjusted)
			d0 := float64(adjusted - prevAdjusted)
			// 区分离散整手/最低佣金阶梯往复跳变（|d1| 不收缩）与连续成本模型的正常阻尼交替逼近（|d1| << |d0|）。
			if float64(d1*d0) < 0 && (stockModel != nil || math.Abs(d1) >= float64(0.5*math.Abs(d0)) || iteration >= 6) {
				oscCeil = math.Min(next, adjusted)
				next = oscCeil
			}
		}
		prevAdjusted = adjusted
		adjusted = next
	}
	adjusted = math.Max(adjusted, 0)
	planAt(adjusted)

	var unfilledReasons map[string]string
	setUnfilledReason := func(s uint32, reason string) {
		if reason == "" {
			return
		}
		d.markUnfilled(s)
		if unfilledReasons == nil {
			unfilledReasons = make(map[string]string)
		}
		if _, exists := unfilledReasons[d.table.keys[s]]; !exists {
			unfilledReasons[d.table.keys[s]] = reason
		}
	}
	for _, s := range d.tradableSlots {
		if !bankrupt && d.slotReasonCode[s] != unfilledReasonNone {
			setUnfilledReason(s, unfilledReasonString(d.slotReasonCode[s]))
		}
		if trackCap && hasImpactOrPart && d.slotRawTraded[s] > dust {
			if outcome.RawTradedByKey == nil {
				outcome.RawTradedByKey = make(map[string]float64)
			}
			outcome.RawTradedByKey[d.table.keys[s]] = float64(outcome.RawTradedByKey[d.table.keys[s]] + d.slotRawTraded[s])
		}
	}

	// 6. 先卖现货/股票释放现金（三路径统一费用封顶保净现金 >= 0）。
	for _, s := range d.tradableSlots {
		if isSwap[s] {
			continue
		}
		if stockModel != nil {
			if d.slotDeltaShares[s] >= 0 {
				continue
			}
			sellShares := -d.slotDeltaShares[s]
			price := d.slotPrices[s]
			sellNotional := float64(float64(sellShares) * price)
			fee, slip := b.recordLegTradeSlotExt(&outcome, s, sellNotional, 0, TradeSell, TradeBuy, price, sellShares, sellNotional, true, true, trackCap)
			_, _, netCash := clampSpotSellCost(sellNotional, fee, slip)
			b.Cash = float64(b.Cash + netCash)
			b.adjustStockSlot(s, -sellShares, price, d.adjOf(s), false)
			continue
		}
		current := d.posValue(s)
		if d.slotDesired[s] >= current-dust {
			continue
		}
		sell := float64(current - d.slotDesired[s])
		fee, slip := b.recordLegTradeSlotExt(&outcome, s, sell, 0, TradeSell, TradeBuy, d.slotPrices[s], 0, sell, true, true, trackCap)
		_, _, netCash := clampSpotSellCost(sell, fee, slip)
		b.Cash = float64(b.Cash + netCash)
		b.adjustSlot(s, -sell, d.slotPrices[s], d.adjOf(s), dust)
	}

	// 6.5 现货卖出后、永续执行前：按实际可用现金预核算现货/股票买单规模（含股票整手按 sortKeys 顺序贪心回补），
	// 并对期现配对（spot_swap PairGroups）将现金缩减比例同步传导至永续对向腿，杜绝旧配对卖出受参与率截断导致新配对永续单腿裸露。
	d.buySlots = d.buySlots[:0]
	if stockModel != nil {
		stockBuyNeed := func(s uint32, shares int64) float64 {
			if shares <= 0 {
				return 0
			}
			price := d.slotPrices[s]
			buyNotional := float64(float64(shares) * price)
			cost := b.tradeCost(TradeRequest{
				IsSwap:    false,
				Side:      TradeBuy,
				Notional:  buyNotional,
				Price:     price,
				BarAmount: d.barAmountOf(s),
				Shares:    shares,
			})
			return float64(buyNotional + float64(cost.Fee+cost.Slippage))
		}
		totalNeed := 0.0
		for _, s := range d.tradableSlots {
			if isSwap[s] || d.slotDeltaShares[s] <= 0 {
				continue
			}
			d.slotBuys[s] = float64(d.slotDeltaShares[s])
			totalNeed = float64(totalNeed + stockBuyNeed(s, d.slotDeltaShares[s]))
			d.buySlots = append(d.buySlots, s)
		}
		if len(d.buySlots) > 0 && totalNeed > b.Cash {
			scale0 := 0.0
			if b.Cash > 0 && totalNeed > 0 {
				scale0 = math.Min(1.0, float64(b.Cash/totalNeed))
			}
			if float64(totalNeed-b.Cash) > dust {
				reported := scale0
				outcome.BuyScale = &reported
			}
			evalStockScale := func(sc float64) float64 {
				if sc <= 0 {
					return 0
				}
				need := 0.0
				for _, s := range d.buySlots {
					origShares := int64(d.slotBuys[s])
					lot, _ := stockModel.LotRuleForKey(d.table.keys[s])
					scaledWant := FloorToStockShares(float64(float64(origShares) * sc))
					if scaledWant > origShares {
						scaledWant = origShares
					}
					sh := stockrule.BuyShares(scaledWant, lot)
					need = float64(need + stockBuyNeed(s, sh))
				}
				return need
			}
			// 第一阶段：对比例因子在 [scale0, 1.0]（或 [0, scale0]）二分精化 24 轮，
			// 将平方根冲击在缩量后省出的非线性现金余量按原目标权重等比例回补到全部买单（消除跨板块 Step=100 与 Step=1 比例失真）。
			scale := 0.0
			if b.Cash > 0 && scale0 > 0 {
				var lo, hi float64
				if evalStockScale(scale0) <= b.Cash {
					lo, hi = scale0, 1.0
				} else {
					lo, hi = 0.0, scale0
				}
				for iter := 0; iter < 24; iter++ {
					mid := float64(0.5 * float64(lo+hi))
					if evalStockScale(mid) <= b.Cash {
						lo = mid
					} else {
						hi = mid
					}
				}
				scale = lo
			}
			runningNeed := 0.0
			for _, s := range d.buySlots {
				origShares := int64(d.slotBuys[s])
				lot, _ := stockModel.LotRuleForKey(d.table.keys[s])
				scaledWant := FloorToStockShares(float64(float64(origShares) * scale))
				if scaledWant > origShares {
					scaledWant = origShares
				}
				newShares := stockrule.BuyShares(scaledWant, lot)
				d.slotDeltaShares[s] = newShares
				runningNeed = float64(runningNeed + stockBuyNeed(s, newShares))
			}
			// 第二阶段：按 sortKeys 顺序单趟逐槽位对合法整手步数二分回补（O(M log(MaxSafeStockShares))），
			// 既消除单手买单因微小现金缺口集体归零，又杜绝 lot.Step==1（美股/科创板/北交所）+ 冲击成本下的逐股线性循环。
			for _, s := range d.buySlots {
				if runningNeed >= b.Cash {
					break
				}
				origShares := int64(d.slotBuys[s])
				cur := d.slotDeltaShares[s]
				if cur >= origShares {
					continue
				}
				lot, _ := stockModel.LotRuleForKey(d.table.keys[s])
				if lot.Minimum <= 0 || lot.Step <= 0 {
					continue
				}
				stepToShares := func(k int64) int64 {
					if k <= 0 {
						return cur
					}
					if cur == 0 {
						return lot.Minimum + (k-1)*lot.Step
					}
					return cur + k*lot.Step
				}
				var maxK int64
				if cur == 0 {
					if origShares < lot.Minimum {
						continue
					}
					maxK = 1 + (origShares-lot.Minimum)/lot.Step
				} else {
					maxK = (origShares - cur) / lot.Step
				}
				if maxK < 1 {
					continue
				}
				curNeed := stockBuyNeed(s, cur)
				need1 := stockBuyNeed(s, stepToShares(1))
				if float64(runningNeed+float64(need1-curNeed)) > b.Cash {
					continue
				}
				loK, hiK := int64(1), maxK
				for loK < hiK {
					midK := loK + (hiK-loK+1)/2
					midNeed := stockBuyNeed(s, stepToShares(midK))
					if float64(runningNeed+float64(midNeed-curNeed)) <= b.Cash {
						loK = midK
					} else {
						hiK = midK - 1
					}
				}
				bestShares := stepToShares(loK)
				bestNeed := stockBuyNeed(s, bestShares)
				d.slotDeltaShares[s] = bestShares
				runningNeed = float64(runningNeed + float64(bestNeed-curNeed))
			}
			for _, s := range d.buySlots {
				origShares := int64(d.slotBuys[s])
				if d.slotDeltaShares[s] < origShares {
					setUnfilledReason(s, "lot_or_cash")
				}
				d.slotDesired[s] = float64(d.posValue(s) + float64(float64(d.slotDeltaShares[s])*d.slotPrices[s]))
			}
			if !bankrupt && len(d.pairGroups) > 0 {
				syncPairGroups(adjusted, setUnfilledReason)
			}
		}
	} else {
		totalSpotNeed := 0.0
		for _, s := range d.tradableSlots {
			if isSwap[s] {
				continue
			}
			if amount := float64(d.slotDesired[s] - d.posValue(s)); amount > dust {
				d.slotBuys[s] = amount
				d.buySlots = append(d.buySlots, s)
				cost := b.tradeCost(TradeRequest{
					IsSwap:    false,
					Side:      TradeBuy,
					Notional:  amount,
					Price:     d.slotPrices[s],
					BarAmount: d.barAmountOf(s),
				})
				totalSpotNeed = float64(totalSpotNeed + float64(amount+float64(cost.Fee+cost.Slippage)))
			}
		}
		if len(d.buySlots) > 0 {
			var pairedSwap map[uint32]bool
			if !bankrupt && len(d.pairGroups) > 0 {
				for _, pair := range d.pairGroups {
					sA, sB := pair[0], pair[1]
					if !isSwap[sA] && isSwap[sB] && float64(d.slotDesired[sA]-d.posValue(sA)) > dust {
						if pairedSwap == nil {
							pairedSwap = make(map[uint32]bool)
						}
						pairedSwap[sB] = true
					} else if !isSwap[sB] && isSwap[sA] && float64(d.slotDesired[sB]-d.posValue(sB)) > dust {
						if pairedSwap == nil {
							pairedSwap = make(map[uint32]bool)
						}
						pairedSwap[sA] = true
					}
				}
			}
			fixedSwapCost, pairedSwapCost := 0.0, 0.0
			for _, s := range d.tradableSlots {
				if !isSwap[s] {
					continue
				}
				oldVal := d.posValue(s)
				delta := float64(d.slotDesired[s] - oldVal)
				if math.Abs(delta) <= dust {
					continue
				}
				longN, shortN := splitSwapTradeNotional(oldVal, delta)
				combined := float64(longN + shortN)
				longSide, shortSide := swapLegSides(delta)
				price := d.slotPrices[s]
				barAmt := d.barAmountOf(s)
				swapCost := 0.0
				if longN > 0 {
					c := b.tradeCost(TradeRequest{
						IsSwap:         true,
						Side:           longSide,
						Notional:       longN,
						Price:          price,
						BarAmount:      barAmt,
						ImpactNotional: combined,
						IsExiting:      oldVal > 0 && delta < 0,
					})
					swapCost = float64(swapCost + float64(c.Fee+c.Slippage))
				}
				if shortN > 0 {
					c := b.tradeCost(TradeRequest{
						IsSwap:         true,
						Side:           shortSide,
						Notional:       shortN,
						Price:          price,
						BarAmount:      barAmt,
						ImpactNotional: combined,
						IsExiting:      oldVal < 0 && delta > 0,
					})
					swapCost = float64(swapCost + float64(c.Fee+c.Slippage))
				}
				if pairedSwap != nil && pairedSwap[s] {
					pairedSwapCost = float64(pairedSwapCost + swapCost)
				} else {
					fixedSwapCost = float64(fixedSwapCost + swapCost)
				}
			}
			availCash := math.Max(0, float64(b.Cash-fixedSwapCost))
			totalNeed := float64(totalSpotNeed + pairedSwapCost)
			if totalNeed > availCash {
				scale := 0.0
				if availCash > 0 && totalNeed > 0 {
					scale = float64(availCash / totalNeed)
				}
				if float64(totalNeed-availCash) > dust {
					reported := scale
					outcome.BuyScale = &reported
				}
				for _, s := range d.buySlots {
					origBuy := d.slotBuys[s]
					buy := float64(origBuy * scale)
					if hasCustomCost && scale < 1 {
						if adjBuy := b.CostModel.AdjustSpotOrder(d.table.keys[s], d.posQty(s), buy, d.slotPrices[s], dust); adjBuy != buy {
							buy = adjBuy
						}
					}
					if buy <= dust {
						buy = 0
					}
					if buy < origBuy-dust {
						setUnfilledReason(s, "lot_or_cash")
					} else if outcome.BuyScale != nil {
						d.markUnfilled(s)
					}
					d.slotBuys[s] = buy
					d.slotDesired[s] = float64(d.posValue(s) + buy)
				}
				if !bankrupt && len(d.pairGroups) > 0 {
					syncPairGroups(adjusted, setUnfilledReason)
					for _, s := range d.buySlots {
						d.slotBuys[s] = math.Max(0, float64(d.slotDesired[s]-d.posValue(s)))
					}
				}
			}
		}
	}

	// 7. 再调永续（跨零反手按两腿合并名义金额计算平方根冲击率）。
	for _, s := range d.tradableSlots {
		if !isSwap[s] {
			continue
		}
		oldVal := d.posValue(s)
		if delta := float64(d.slotDesired[s] - oldVal); math.Abs(delta) > dust {
			longNotional, shortNotional := splitSwapTradeNotional(oldVal, delta)
			combined := float64(longNotional + shortNotional)
			longSide, shortSide := swapLegSides(delta)
			isExit := (oldVal > 0 && delta < 0) || (oldVal < 0 && delta > 0)
			fee, slip := b.recordLegTradeSlotExt(&outcome, s, longNotional, shortNotional, longSide, shortSide, d.slotPrices[s], 0, combined, isExit, false, trackCap)
			b.tradeSwapSlot(s, delta, d.slotPrices[s], d.adjOf(s), dust, fee, slip)
		}
	}

	// 8. 最后买现货/股票：逐笔核验含费含冲击总现金，严格保证非永续账户 b.Cash >= 0 且拆账恒等式无残差。
	if stockModel != nil {
		if len(d.buySlots) > 0 {
			lockT1 := stockModel.IsT1()
			for _, s := range d.buySlots {
				origShares := int64(d.slotBuys[s])
				shares := d.slotDeltaShares[s]
				if shares <= 0 {
					continue
				}
				lot, _ := stockModel.LotRuleForKey(d.table.keys[s])
				price := d.slotPrices[s]
				barAmt := d.barAmountOf(s)
				for shares > 0 {
					buyNotional := float64(float64(shares) * price)
					cost := b.tradeCost(TradeRequest{
						IsSwap:    false,
						Side:      TradeBuy,
						Notional:  buyNotional,
						Price:     price,
						BarAmount: barAmt,
						Shares:    shares,
					})
					needCash := float64(buyNotional + float64(cost.Fee+cost.Slippage))
					if needCash <= b.Cash {
						break
					}
					if b.Cash <= 0 {
						shares = 0
						break
					}
					aff := FloorToStockShares(float64(b.Cash / price))
					if aff < shares-lot.Step {
						shares = stockrule.BuyShares(aff, lot)
					} else {
						shares -= lot.Step
						if shares < lot.Minimum {
							shares = 0
						}
					}
				}
				if shares < origShares {
					setUnfilledReason(s, "lot_or_cash")
				}
				if shares <= 0 {
					continue
				}
				buyNotional := float64(float64(shares) * price)
				fee, slip := b.recordLegTradeSlotExt(&outcome, s, buyNotional, 0, TradeBuy, TradeSell, price, shares, buyNotional, false, false, trackCap)
				spent := float64(buyNotional + float64(fee+slip))
				b.Cash = math.Max(0, float64(b.Cash-spent))
				b.adjustStockSlot(s, shares, price, d.adjOf(s), lockT1)
			}
		}
	} else if len(d.buySlots) > 0 {
		for _, s := range d.buySlots {
			buy := d.slotBuys[s]
			if buy <= dust || b.Cash <= 0 {
				continue
			}
			price := d.slotPrices[s]
			barAmt := d.barAmountOf(s)
			cost := b.tradeCost(TradeRequest{
				IsSwap:    false,
				Side:      TradeBuy,
				Notional:  buy,
				Price:     price,
				BarAmount: barAmt,
			})
			if need := float64(buy + float64(cost.Fee+cost.Slippage)); need > b.Cash {
				shrink := float64(b.Cash / need)
				buy = float64(buy * shrink)
				if hasCustomCost {
					buy = b.CostModel.AdjustSpotOrder(d.table.keys[s], d.posQty(s), buy, price, dust)
				}
				if buy <= dust {
					setUnfilledReason(s, "lot_or_cash")
					continue
				}
				recheck := b.tradeCost(TradeRequest{
					IsSwap:    false,
					Side:      TradeBuy,
					Notional:  buy,
					Price:     price,
					BarAmount: barAmt,
				})
				if float64(buy+float64(recheck.Fee+recheck.Slippage)) > float64(b.Cash+dust) {
					setUnfilledReason(s, "lot_or_cash")
					continue
				}
			}
			fee, slip := b.recordLegTradeSlotExt(&outcome, s, buy, 0, TradeBuy, TradeSell, price, 0, buy, false, false, trackCap)
			spent := float64(buy + float64(fee+slip))
			b.Cash = math.Max(0, float64(b.Cash-spent))
			b.adjustSlot(s, buy, price, d.adjOf(s), dust)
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
	outcome.EquityAfter = b.equitySlots()
	outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = b.valuesSlots()
	if outcome.EquityBefore > 0 {
		outcome.Turnover = outcome.Traded / 2 / outcome.EquityBefore
	}
	if d.skipMapSync {
		d.positionsStale = true
	}
	return outcome
}

// adjustStockSlot 以精确整数股数更新股票持仓（杜绝 amount/price 往返浮点截断丢股），并在 T+1 买入时记录当日锁仓。
func (b *Book) adjustStockSlot(s uint32, deltaShares int64, price, adjFactor float64, lockT1Buy bool) {
	if deltaShares == 0 {
		return
	}
	d := b.slots
	wasActive := d.isActive(s)
	if !wasActive {
		if deltaShares < 0 {
			return
		}
		d.slots[s] = Holding{LastPrice: price}
		d.setActive(s)
		if !d.skipMapSync {
			if b.Positions == nil {
				b.Positions = make(map[string]*Holding)
			}
			b.Positions[d.table.keys[s]] = &d.slots[s]
		}
	}
	pos := &d.slots[s]
	pos.LastPrice = price
	if adjFactor > 0 && !math.IsNaN(adjFactor) && !math.IsInf(adjFactor, 0) {
		pos.LastAdjFactor = adjFactor
	}
	newShares := int64(math.Round(pos.Quantity)) + deltaShares
	if newShares <= 0 {
		d.clearActive(s)
		if !d.skipMapSync && b.Positions != nil {
			delete(b.Positions, d.table.keys[s])
		}
		return
	}
	pos.Quantity = float64(newShares)
	pos.Value = float64(pos.Quantity * price)
	if lockT1Buy && deltaShares > 0 {
		if pos.LockedDay != d.tradingDay {
			pos.LockedQty = float64(deltaShares)
			pos.LockedDay = d.tradingDay
		} else {
			pos.LockedQty = float64(int64(math.Round(pos.LockedQty)) + deltaShares)
		}
	}
	if pos.LockedQty > pos.Quantity {
		pos.LockedQty = pos.Quantity
	}
}

func swapLegSides(delta float64) (longSide, shortSide TradeSide) {
	if delta > 0 {
		// delta > 0：平空（买）或开/加多（买）
		return TradeBuy, TradeBuy
	}
	// delta < 0：平多（卖）或开/加空（卖）
	return TradeSell, TradeSell
}

func (b *Book) adjustSlot(s uint32, amount, price, adjFactor, dust float64) {
	d := b.slots
	wasActive := d.isActive(s)
	if !wasActive {
		d.slots[s] = Holding{LastPrice: price}
		d.setActive(s)
		if !d.skipMapSync {
			if b.Positions == nil {
				b.Positions = make(map[string]*Holding)
			}
			b.Positions[d.table.keys[s]] = &d.slots[s]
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
		if !d.skipMapSync && b.Positions != nil {
			delete(b.Positions, d.table.keys[s])
		}
	}
}

func (b *Book) tradeSwapSlot(s uint32, delta, price, adjFactor, dust, fee, slip float64) {
	d := b.slots
	wasActive := d.isActive(s)
	if !wasActive {
		d.slots[s] = Holding{LastPrice: price}
		d.setActive(s)
		if !d.skipMapSync {
			if b.Positions == nil {
				b.Positions = make(map[string]*Holding)
			}
			b.Positions[d.table.keys[s]] = &d.slots[s]
		}
	}
	b.Cash -= fee + slip
	pos := &d.slots[s]
	pos.LastPrice = price
	if adjFactor > 0 && !math.IsNaN(adjFactor) && !math.IsInf(adjFactor, 0) {
		pos.LastAdjFactor = adjFactor
	}
	pos.Quantity += delta / price
	pos.Value = pos.Quantity * price
	if math.Abs(pos.Value) <= dust {
		d.clearActive(s)
		if !d.skipMapSync && b.Positions != nil {
			delete(b.Positions, d.table.keys[s])
		}
	}
}
