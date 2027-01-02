package sim

import (
	"math"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

// PriceLimitTolerance 是 A 股涨跌停判定容差（0.005 元，与最小价格变动 0.01 元及参考文档口径一致）。
const PriceLimitTolerance = 0.005

// PriceLimitTracker 按交易日维护全标的的前一交易日收盘价与后复权因子，用于判定涨停（不可买）与跌停（不可卖）。
type PriceLimitTracker struct {
	dayKey       func(time.Time) string
	currDay      string
	currClose    map[string]float64
	currAdj      map[string]float64
	prevDayClose map[string]float64
	prevDayAdj   map[string]float64

	// 槽位级零 map 分配追踪状态（供 ColumnarBarSource 与高速槽位结算使用）
	prevDayCloseSlot []float64
	prevDayAdjSlot   []float64
	currCloseSlot    []float64
	currAdjSlot      []float64
	currMarkedEpoch  []uint32
	currMarkedSlots  []uint32
	currEpoch        uint32
	hasPrevDaySlots  bool

	barEpoch       uint32
	execPriceEpoch []uint32
	execPriceSlot  []float64
	barAdjEpoch    []uint32
	barAdjSlot     []float64
}

// NewPriceLimitTracker 按日历与周期构造涨跌停追踪器。
func NewPriceLimitTracker(calendar, bar string, duration time.Duration) *PriceLimitTracker {
	_, dayKey := DailyConfig(calendar, bar, duration)
	if dayKey == nil {
		loc := period.MarketLocation(calendar)
		dayKey = func(barEnd time.Time) string {
			return barEnd.In(loc).Format("2006-01-02")
		}
	}
	return &PriceLimitTracker{
		dayKey:       dayKey,
		currClose:    map[string]float64{},
		currAdj:      map[string]float64{},
		prevDayClose: map[string]float64{},
		prevDayAdj:   map[string]float64{},
		currEpoch:    1,
		barEpoch:     1,
	}
}

func growLimitSlice[T any](s []T, need int) []T {
	if need <= len(s) {
		return s
	}
	if need <= cap(s) {
		prev := len(s)
		s = s[:need]
		clear(s[prev:])
		return s
	}
	newCap := max(cap(s)*2, 64)
	for newCap < need {
		newCap *= 2
	}
	out := make([]T, need, newCap)
	copy(out, s)
	return out
}

func (t *PriceLimitTracker) ensureSlotCap(slot uint32) {
	need := int(slot) + 1
	if need <= len(t.prevDayCloseSlot) {
		return
	}
	t.prevDayCloseSlot = growLimitSlice(t.prevDayCloseSlot, need)
	t.prevDayAdjSlot = growLimitSlice(t.prevDayAdjSlot, need)
	t.currCloseSlot = growLimitSlice(t.currCloseSlot, need)
	t.currAdjSlot = growLimitSlice(t.currAdjSlot, need)
	t.currMarkedEpoch = growLimitSlice(t.currMarkedEpoch, need)
	t.execPriceEpoch = growLimitSlice(t.execPriceEpoch, need)
	t.execPriceSlot = growLimitSlice(t.execPriceSlot, need)
	t.barAdjEpoch = growLimitSlice(t.barAdjEpoch, need)
	t.barAdjSlot = growLimitSlice(t.barAdjSlot, need)
}

func (t *PriceLimitTracker) nextCurrEpoch() {
	t.currEpoch++
	if t.currEpoch == 0 {
		clear(t.currMarkedEpoch)
		t.currEpoch = 1
	}
}

func (t *PriceLimitTracker) nextBarEpoch() {
	t.barEpoch++
	if t.barEpoch == 0 {
		clear(t.execPriceEpoch)
		clear(t.barAdjEpoch)
		t.barEpoch = 1
	}
}

// Seed 用首根 bar 的前一根（须落在前一交易日）初始化前收与前复权因子，使首根 bar 也能校验涨跌停。
func (t *PriceLimitTracker) Seed(prevBarEnd, firstBarEnd time.Time, closes, adjs map[string]float64) {
	if t == nil || len(closes) == 0 {
		return
	}
	prevDay, firstDay := t.dayKey(prevBarEnd), t.dayKey(firstBarEnd)
	if prevDay == "" || firstDay == "" || prevDay == firstDay {
		return
	}
	t.currDay = firstDay
	for key, closePrice := range closes {
		if closePrice <= 0 || math.IsNaN(closePrice) || math.IsInf(closePrice, 0) {
			continue
		}
		t.prevDayClose[key] = closePrice
		if adj := adjs[key]; adj > 0 && !math.IsNaN(adj) && !math.IsInf(adj, 0) {
			t.prevDayAdj[key] = adj
		}
	}
}

// SeedSlots 是 Seed 的槽位级零 map 版本。
func (t *PriceLimitTracker) SeedSlots(prevBarEnd, firstBarEnd time.Time, closes, adjs []position.SlotEntry) {
	if t == nil || len(closes) == 0 {
		return
	}
	prevDay, firstDay := t.dayKey(prevBarEnd), t.dayKey(firstBarEnd)
	if prevDay == "" || firstDay == "" || prevDay == firstDay {
		return
	}
	t.currDay = firstDay
	t.nextBarEpoch()
	for _, e := range adjs {
		if e.Value > 0 && !math.IsNaN(e.Value) && !math.IsInf(e.Value, 0) {
			t.ensureSlotCap(e.Slot)
			t.barAdjEpoch[e.Slot] = t.barEpoch
			t.barAdjSlot[e.Slot] = e.Value
		}
	}
	for _, e := range closes {
		if e.Value <= 0 || math.IsNaN(e.Value) || math.IsInf(e.Value, 0) {
			continue
		}
		t.ensureSlotCap(e.Slot)
		t.prevDayCloseSlot[e.Slot] = e.Value
		t.hasPrevDaySlots = true
		if t.barAdjEpoch[e.Slot] == t.barEpoch {
			t.prevDayAdjSlot[e.Slot] = t.barAdjSlot[e.Slot]
		}
	}
}

func (t *PriceLimitTracker) rollDay(barEnd time.Time) {
	day := t.dayKey(barEnd)
	if day == t.currDay {
		return
	}
	if t.currDay != "" {
		// 合并而非覆盖：停牌标的在停牌日无行，复牌时仍沿用停牌前最后一个交易日的收盘价与复权因子。
		for key, closePrice := range t.currClose {
			t.prevDayClose[key] = closePrice
			if adj, ok := t.currAdj[key]; ok && adj > 0 {
				t.prevDayAdj[key] = adj
			} else {
				delete(t.prevDayAdj, key)
			}
		}
		clear(t.currClose)
		clear(t.currAdj)
	}
	t.currDay = day
}

func (t *PriceLimitTracker) rollDaySlots(barEnd time.Time) {
	day := t.dayKey(barEnd)
	if day == t.currDay {
		return
	}
	if t.currDay != "" {
		for _, s := range t.currMarkedSlots {
			t.prevDayCloseSlot[s] = t.currCloseSlot[s]
			t.hasPrevDaySlots = true
			if adj := t.currAdjSlot[s]; adj > 0 {
				t.prevDayAdjSlot[s] = adj
			} else {
				t.prevDayAdjSlot[s] = 0
			}
		}
		t.currMarkedSlots = t.currMarkedSlots[:0]
		t.nextCurrEpoch()
	}
	t.currDay = day
}

// LimitsFor 按 A 股涨跌停口径判定本期成交价 execPrices 是否触及涨停（noBuy）或跌停（noSell）。
// 除权除息日先按前收 × (prev_adj / curr_adj) 折算前参考价，再四舍五入到分并留 0.005 元容差。
func (t *PriceLimitTracker) LimitsFor(barEnd time.Time, execPrices, adjFactors, limitPcts map[string]float64) (map[string]bool, map[string]bool) {
	if t == nil {
		return nil, nil
	}
	t.rollDay(barEnd)
	if len(limitPcts) == 0 || len(t.prevDayClose) == 0 {
		return nil, nil
	}
	var noBuy, noSell map[string]bool
	for key, limitPct := range limitPcts {
		if limitPct <= 0 || math.IsNaN(limitPct) || math.IsInf(limitPct, 0) {
			continue
		}
		execPrice := execPrices[key]
		prevClose := t.prevDayClose[key]
		if execPrice <= 0 || prevClose <= 0 {
			continue
		}
		prevRef := prevClose
		if prevAdj, currAdj := t.prevDayAdj[key], adjFactors[key]; prevAdj > 0 && currAdj > 0 {
			prevRef = prevClose * (prevAdj / currAdj)
		}
		// 舍入前加 1e-6 消除浮点二进制表示在半分钱（.5）处向下偏差（如 4.35*0.9=3.9149999999999996 → 3.92），对齐 A 股四舍五入到分规则。
		limitUp := math.Round(float64(float64(prevRef*(1+limitPct))*100)+1e-6) / 100
		limitDown := math.Round(float64(float64(prevRef*(1-limitPct))*100)+1e-6) / 100
		if execPrice >= limitUp-PriceLimitTolerance {
			if noBuy == nil {
				noBuy = map[string]bool{}
			}
			noBuy[key] = true
		}
		if execPrice <= limitDown+PriceLimitTolerance {
			if noSell == nil {
				noSell = map[string]bool{}
			}
			noSell[key] = true
		}
	}
	return noBuy, noSell
}

// LimitsForSlots 是 LimitsFor 的槽位级零 map 版本，将涨停/跌停槽位分别写入复用缓冲 dstNoBuy 与 dstNoSell。
func (t *PriceLimitTracker) LimitsForSlots(
	barEnd time.Time,
	execPrices, adjFactors, limitPcts []position.SlotEntry,
	dstNoBuy, dstNoSell []uint32,
) ([]uint32, []uint32) {
	dstNoBuy = dstNoBuy[:0]
	dstNoSell = dstNoSell[:0]
	if t == nil {
		return dstNoBuy, dstNoSell
	}
	t.rollDaySlots(barEnd)
	if len(limitPcts) == 0 || !t.hasPrevDaySlots {
		return dstNoBuy, dstNoSell
	}
	t.nextBarEpoch()
	for _, e := range execPrices {
		if e.Value > 0 && !math.IsNaN(e.Value) && !math.IsInf(e.Value, 0) {
			t.ensureSlotCap(e.Slot)
			t.execPriceEpoch[e.Slot] = t.barEpoch
			t.execPriceSlot[e.Slot] = e.Value
		}
	}
	for _, e := range adjFactors {
		if e.Value > 0 && !math.IsNaN(e.Value) && !math.IsInf(e.Value, 0) {
			t.ensureSlotCap(e.Slot)
			t.barAdjEpoch[e.Slot] = t.barEpoch
			t.barAdjSlot[e.Slot] = e.Value
		}
	}
	for _, e := range limitPcts {
		limitPct := e.Value
		if limitPct <= 0 || math.IsNaN(limitPct) || math.IsInf(limitPct, 0) {
			continue
		}
		s := e.Slot
		if int(s) >= len(t.prevDayCloseSlot) || int(s) >= len(t.execPriceEpoch) || t.execPriceEpoch[s] != t.barEpoch {
			continue
		}
		execPrice := t.execPriceSlot[s]
		prevClose := t.prevDayCloseSlot[s]
		if execPrice <= 0 || prevClose <= 0 {
			continue
		}
		prevRef := prevClose
		if prevAdj := t.prevDayAdjSlot[s]; prevAdj > 0 && t.barAdjEpoch[s] == t.barEpoch {
			if currAdj := t.barAdjSlot[s]; currAdj > 0 {
				prevRef = prevClose * (prevAdj / currAdj)
			}
		}
		limitUp := math.Round(float64(float64(prevRef*(1+limitPct))*100)+1e-6) / 100
		limitDown := math.Round(float64(float64(prevRef*(1-limitPct))*100)+1e-6) / 100
		if execPrice >= limitUp-PriceLimitTolerance {
			dstNoBuy = append(dstNoBuy, s)
		}
		if execPrice <= limitDown+PriceLimitTolerance {
			dstNoSell = append(dstNoSell, s)
		}
	}
	return dstNoBuy, dstNoSell
}

// RecordClose 记下本根收盘价与复权因子（日内多根会持续更新为当日最新收盘，跨日时滚入 prevDayClose/prevDayAdj）。
func (t *PriceLimitTracker) RecordClose(closePrices, adjFactors map[string]float64) {
	if t == nil {
		return
	}
	for key, closePrice := range closePrices {
		if closePrice <= 0 {
			continue
		}
		t.currClose[key] = closePrice
		if adj := adjFactors[key]; adj > 0 && !math.IsNaN(adj) && !math.IsInf(adj, 0) {
			t.currAdj[key] = adj
		} else {
			delete(t.currAdj, key)
		}
	}
}

// RecordCloseSlots 是 RecordClose 的槽位级零 map 版本。
func (t *PriceLimitTracker) RecordCloseSlots(closePrices, adjFactors []position.SlotEntry) {
	if t == nil || len(closePrices) == 0 {
		return
	}
	t.nextBarEpoch()
	for _, e := range adjFactors {
		if e.Value > 0 && !math.IsNaN(e.Value) && !math.IsInf(e.Value, 0) {
			t.ensureSlotCap(e.Slot)
			t.barAdjEpoch[e.Slot] = t.barEpoch
			t.barAdjSlot[e.Slot] = e.Value
		}
	}
	for _, e := range closePrices {
		closePrice := e.Value
		if closePrice <= 0 || math.IsNaN(closePrice) || math.IsInf(closePrice, 0) {
			continue
		}
		s := e.Slot
		t.ensureSlotCap(s)
		if t.currMarkedEpoch[s] != t.currEpoch {
			t.currMarkedEpoch[s] = t.currEpoch
			t.currMarkedSlots = append(t.currMarkedSlots, s)
		}
		t.currCloseSlot[s] = closePrice
		if t.barAdjEpoch[s] == t.barEpoch {
			t.currAdjSlot[s] = t.barAdjSlot[s]
		} else {
			t.currAdjSlot[s] = 0
		}
	}
}
