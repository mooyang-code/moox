// Package risk 是 Trade 的风控：当日亏损与回撤按分钟权益点计算，保证金率按账户快照判断（读数、减仓与归集在
// margin 子包）；超限后告警，或限制开仓并暂停、减仓、清仓。
package risk

import (
	"cmp"
	"slices"
	"sort"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

const (
	// confirmWindow 是触发时最后两个权益点必须落在的时间窗。
	confirmWindow = 3 * time.Minute
	// adjacentWindow 是起点和它后一个点取较小值时，两点最多相隔多久。
	adjacentWindow = 3 * time.Minute
	// cashflowGrace 是手工现金流新增或修改后回撤停判的时间：补录和实际到账有先后，权益快照也会晚一两分钟。
	cashflowGrace = 10 * time.Minute
	// ratioScale 是亏损比例与回撤保留的小数位。
	ratioScale = 10

	minuteMS = int64(time.Minute / time.Millisecond)
)

// minLiveEquity 以下按亏光处理：ComputeNAVSeries 在权益低于 1 个结算币时把净值冻结在上一个正值，回撤要另算。
var minLiveEquity = shared.MustDecimal("1")

// Point 是组合的一个分钟权益点。
type Point struct {
	BucketTime int64
	Equity     shared.Decimal
	Degraded   bool
}

// Input 是计算一个组合读数要用的全部数据。
type Input struct {
	Now time.Time
	// Location 决定当日零点：股票空间是市场时区，其余是北京时间。
	Location *time.Location
	// Rules 是要计算的规则。
	Rules []risksettings.Rule
	// Points 按时间升序，同一分钟只有一个点。无论开哪条规则，都要有当日零点之前的最后一个点（库里有的话）和之后的全部点
	//（降级判断和最新点都要用）；开了回撤规则时还要有起算时刻之后的全部点。
	Points []Point
	// Cashflows 是已确认的现金流，顺序不限。
	Cashflows []performance.CashflowSample
	// ReleasedAt 是每条规则最近一次人工解除时刻（毫秒）。
	ReleasedAt map[risksettings.Rule]int64
	// ManualCashflowAt 是最近一次手工现金流的新增或修改时刻（毫秒），没有时为 0。
	ManualCashflowAt int64
}

// Reading 是某条规则在某个权益点上的读数。
type Reading struct {
	PointTime int64
	// Value 是亏损金额、亏损比例或回撤比例；亏损为正。
	Value shared.Decimal
	// BaseTime、BaseEquity 是计算依据：当日规则是起点，回撤规则是最高点。
	BaseTime    int64
	BaseEquity  shared.Decimal
	NetCashflow shared.Decimal
	Equity      shared.Decimal
}

// RuleReadings 是一条规则在最后两个权益点上的读数；算不出时为 nil。
type RuleReadings struct {
	Rule risksettings.Rule
	// Since 是起算时刻（毫秒）；回撤规则为 0 表示从第一个权益点起。
	Since    int64
	Current  *Reading
	Previous *Reading
}

// Breached 报告是否触发：最后两个权益点都在最近 3 分钟内，读数都达到或超过上限。
func (r RuleReadings) Breached(limit shared.Decimal, now time.Time) bool {
	if r.Current == nil || r.Previous == nil {
		return false
	}
	cutoff := now.Add(-confirmWindow).UnixMilli()
	for _, reading := range []*Reading{r.Previous, r.Current} {
		if reading.PointTime < cutoff || reading.Value.Cmp(limit) < 0 {
			return false
		}
	}
	return true
}

// Evaluation 是一个组合一次计算的结果。
type Evaluation struct {
	// Rules 按 Input.Rules 的顺序。
	Rules []RuleReadings
	// Latest 是最后一个权益点；没有权益点时为 nil。
	Latest *Point
	// DayStartDegraded 表示当日零点的起点是降级估值的（长期降级，不算当天新出现）。
	DayStartDegraded bool
}

// Readings 返回某条规则的读数。
func (e Evaluation) Readings(rule risksettings.Rule) (RuleReadings, bool) {
	for _, item := range e.Rules {
		if item.Rule == rule {
			return item, true
		}
	}
	return RuleReadings{}, false
}

// DayStart 返回 now 所在当日在 location 时区的零点（毫秒）。
func DayStart(now time.Time, location *time.Location) int64 {
	year, month, day := now.In(location).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, location).UnixMilli()
}

// Evaluate 计算各规则在最后两个权益点上的读数。
func Evaluate(in Input) Evaluation {
	result := Evaluation{Rules: make([]RuleReadings, 0, len(in.Rules))}
	if len(in.Points) > 0 {
		latest := in.Points[len(in.Points)-1]
		result.Latest = &latest
	}
	flows := newFlowIndex(in.Cashflows)
	dayStart := DayStart(in.Now, in.Location)
	if index, ok := dayBaseIndex(in.Points, dayStart); ok {
		_, result.DayStartDegraded = dailyBase(in.Points, index, flows)
	}
	for _, rule := range in.Rules {
		var readings RuleReadings
		if rule == risksettings.RuleDrawdown {
			readings = drawdownReadings(in, flows)
		} else {
			readings = dailyReadings(in, flows, rule, dayStart)
		}
		result.Rules = append(result.Rules, readings)
	}
	return result
}

// dayBaseIndex 返回当日零点的起点：不晚于零点的最后一个点，没有则取之后的第一个（当天新建的组合）。
func dayBaseIndex(points []Point, dayStart int64) (int, bool) {
	after := sort.Search(len(points), func(i int) bool { return points[i].BucketTime > dayStart })
	if after > 0 {
		return after - 1, true
	}
	return after, after < len(points)
}

// dailyReadings 计算当日亏损比例或金额。起算时刻是当日零点与本规则最近一次人工解除时刻的较晚者。
func dailyReadings(in Input, flows flowIndex, rule risksettings.Rule, dayStart int64) RuleReadings {
	readings := RuleReadings{Rule: rule, Since: dayStart}
	base, ok := dayBaseIndex(in.Points, dayStart)
	if released := in.ReleasedAt[rule]; released > dayStart {
		readings.Since = released
		// 解除后的起点不往前取：取不早于解除时刻的第一个点，还没有新点就本轮不判断。
		base = sort.Search(len(in.Points), func(i int) bool { return in.Points[i].BucketTime >= released })
		ok = base < len(in.Points)
	}
	if !ok {
		return readings
	}
	baseEquity, _ := dailyBase(in.Points, base, flows)
	at := func(index int) *Reading {
		if index < base {
			return nil
		}
		point := in.Points[index]
		net := flows.between(in.Points[base].BucketTime, point.BucketTime)
		loss := baseEquity.Add(net).Sub(point.Equity)
		value := loss
		if rule == risksettings.RuleDailyLossRatio {
			denominator := baseEquity
			if net.Cmp(shared.Zero()) > 0 {
				denominator = denominator.Add(net)
			}
			if denominator.Cmp(shared.Zero()) <= 0 {
				return nil
			}
			value = performance.RoundHalfUp(loss.Div(denominator), ratioScale)
		}
		return &Reading{
			PointTime: point.BucketTime, Value: value, BaseTime: in.Points[base].BucketTime,
			BaseEquity: baseEquity, NetCashflow: net, Equity: point.Equity,
		}
	}
	readings.Current, readings.Previous = lastTwo(len(in.Points), at)
	return readings
}

// dailyBase 返回起点权益，以及它是否是降级估值。取起点和它后一个点的较小值，一次偏高的报价落在起点上
// 就不会让之后每一分钟都显示亏损。后一个点不可比时只用起点：没有后一个点、相隔超过 3 分钟，或两点之间以及
// 后一个点之后 10 分钟内有现金流（补录时刻与实际到账、扣款时刻不一致，拿后一个点当起点会把这笔钱算两次）。
// 只有一个点是降级估值时取没降级的那个：按 0 或旧成交价计的点会把起点压低，当天的亏损就一直少算。
func dailyBase(points []Point, base int, flows flowIndex) (shared.Decimal, bool) {
	first := points[base]
	next := base + 1
	if next >= len(points) || points[next].BucketTime-first.BucketTime > adjacentWindow.Milliseconds() ||
		!flows.between(first.BucketTime, points[next].BucketTime+cashflowGrace.Milliseconds()).IsZero() {
		return first.Equity, first.Degraded
	}
	second := points[next]
	if first.Degraded != second.Degraded {
		if first.Degraded {
			return second.Equity, false
		}
		return first.Equity, false
	}
	if second.Equity.Cmp(first.Equity) < 0 {
		return second.Equity, first.Degraded
	}
	return first.Equity, first.Degraded
}

// drawdownSince 返回回撤的起算时刻：本规则最近一次人工解除时刻与手工现金流（加 10 分钟）的较晚者；0 表示从第一个权益点起。
func drawdownSince(released map[risksettings.Rule]int64, manualAt int64) int64 {
	since := released[risksettings.RuleDrawdown]
	if manualAt > 0 {
		since = max(since, manualAt+cashflowGrace.Milliseconds())
	}
	return since
}

// drawdownReadings 计算回撤。
func drawdownReadings(in Input, flows flowIndex) RuleReadings {
	since := drawdownSince(in.ReleasedAt, in.ManualCashflowAt)
	readings := RuleReadings{Rule: risksettings.RuleDrawdown, Since: since}
	start := sort.Search(len(in.Points), func(i int) bool { return in.Points[i].BucketTime >= since })
	points := in.Points[start:]
	if len(points) == 0 {
		return readings
	}
	series := newDrawdownSeries(points, flows)
	at := func(index int) *Reading {
		if index < start {
			return nil
		}
		return series.reading(index - start)
	}
	readings.Current, readings.Previous = lastTwo(len(in.Points), at)
	return readings
}

// lastTwo 返回最后两个下标上的读数。
func lastTwo(length int, at func(int) *Reading) (current, previous *Reading) {
	if length > 0 {
		current = at(length - 1)
	}
	if length > 1 {
		previous = at(length - 2)
	}
	return current, previous
}

// drawdownSeries 是从起算时刻起的有效净值与逐点最高净值。
type drawdownSeries struct {
	points []Point
	flows  flowIndex
	nav    []shared.Decimal
	valid  []bool
	peak   []int // 最高净值所在点的下标，-1 表示还没有
}

func newDrawdownSeries(points []Point, flows flowIndex) drawdownSeries {
	samples := make([]performance.EquitySample, len(points))
	for i, point := range points {
		samples[i] = performance.EquitySample{BucketTime: point.BucketTime, Equity: point.Equity}
	}
	// 第一个点的权益就是起算本金，只计它那一分钟之后的现金流。
	cashflows := flows.after(points[0].BucketTime)
	navPoints := performance.ComputeNAVSeries(samples, cashflows)

	series := drawdownSeries{
		points: points, flows: flows,
		nav: make([]shared.Decimal, len(points)), valid: make([]bool, len(points)), peak: make([]int, len(points)),
	}
	live := -1 // 最后一个权益不低于 1 的点
	for i, point := range points {
		if point.Equity.Cmp(minLiveEquity) >= 0 {
			series.nav[i], series.valid[i] = navPoints[i].NAV, true
			live = i
			continue
		}
		if live < 0 {
			continue
		}
		// 亏光：按最后一个有效点之后的亏损折算净值，最低为 0。正常提走全部资金时亏损为 0。
		base := points[live]
		net := flows.between(base.BucketTime, point.BucketTime)
		denominator := base.Equity
		if net.Cmp(shared.Zero()) > 0 {
			denominator = denominator.Add(net)
		}
		loss := base.Equity.Add(net).Sub(point.Equity)
		if loss.IsNegative() {
			// 转出后剩下的零头上涨不算盈利：折算净值不能高过最后一个有效点，否则会被当成新的最高点
			loss = shared.Zero()
		}
		value := series.nav[live].Mul(shared.MustDecimal("1").Sub(loss.Div(denominator)))
		if value.IsNegative() {
			value = shared.Zero()
		}
		series.nav[i], series.valid[i] = performance.RoundHalfUp(value, 18), true
	}

	// 最高净值取“相邻两点较小值”里的最大值：一次偏高的报价不会被当成最高点。只有一个点时就是它自己。
	best := -1
	for i := range points {
		if i > 0 && series.valid[i-1] && series.valid[i] {
			candidate := i
			if series.nav[i-1].Cmp(series.nav[i]) < 0 {
				candidate = i - 1
			}
			if best < 0 || series.nav[candidate].Cmp(series.nav[best]) > 0 {
				best = candidate
			}
		}
		current := best
		if current < 0 && series.valid[i] {
			current = i
		}
		series.peak[i] = current
	}
	return series
}

func (s drawdownSeries) reading(index int) *Reading {
	peak := s.peak[index]
	if !s.valid[index] || peak < 0 || s.nav[peak].Cmp(shared.Zero()) <= 0 {
		return nil
	}
	value := shared.MustDecimal("1").Sub(s.nav[index].Div(s.nav[peak]))
	if value.IsNegative() {
		value = shared.Zero()
	}
	net := shared.Zero()
	if peak < index {
		net = s.flows.between(s.points[peak].BucketTime, s.points[index].BucketTime)
	}
	return &Reading{
		PointTime: s.points[index].BucketTime, Value: performance.RoundHalfUp(value, ratioScale),
		BaseTime: s.points[peak].BucketTime, BaseEquity: s.points[peak].Equity,
		NetCashflow: net, Equity: s.points[index].Equity,
	}
}

// flowIndex 是按发生时间排好序的现金流和前缀和。现金流按它发生的那一分钟归属到权益点（与 ComputeNAVSeries 一致）。
type flowIndex struct {
	samples []performance.CashflowSample
	sums    []shared.Decimal // sums[i] 是前 i 笔之和
}

func newFlowIndex(cashflows []performance.CashflowSample) flowIndex {
	samples := slices.Clone(cashflows)
	slices.SortStableFunc(samples, func(a, b performance.CashflowSample) int { return cmp.Compare(a.OccurredAt, b.OccurredAt) })
	sums := make([]shared.Decimal, len(samples)+1)
	sums[0] = shared.Zero()
	for i, sample := range samples {
		sums[i+1] = sums[i].Add(sample.Value)
	}
	return flowIndex{samples: samples, sums: sums}
}

// countBefore 返回发生时间早于 at 的现金流笔数。
func (f flowIndex) countBefore(at int64) int {
	return sort.Search(len(f.samples), func(i int) bool { return f.samples[i].OccurredAt >= at })
}

// between 返回 from 那一分钟之后、直到 to 那一分钟（含）的净流入。
func (f flowIndex) between(from, to int64) shared.Decimal {
	if to <= from {
		return shared.Zero()
	}
	return f.sums[f.countBefore(to+minuteMS)].Sub(f.sums[f.countBefore(from+minuteMS)])
}

// after 返回 bucket 那一分钟之后的现金流。
func (f flowIndex) after(bucket int64) []performance.CashflowSample {
	return f.samples[f.countBefore(bucket+minuteMS):]
}
