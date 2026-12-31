package perfmetrics

import (
	"math"
	"sort"
	"time"
)

const (
	// MinFitnessGrossExposure 是计算参考 Fitness 所需的最低平均总敞口比例，避免空仓或微仓放大分母噪声。
	MinFitnessGrossExposure = 0.01
	// BrainFitnessTurnoverFloor 是 BRAIN 参考 Fitness 公式中的日换手下限（12.5%）。
	BrainFitnessTurnoverFloor = 0.125
)

// MarginStats 描述单位总成交额的毛/净盈亏效率（基点，bps）。
// 满足恒等式：NetMarginBps = GrossMarginBps - (totalFee/totalTraded)*10000 - (totalSlippage/totalTraded)*10000 + (totalFunding/totalTraded)*10000。
type MarginStats struct {
	GrossMarginBps *float64
	NetMarginBps   *float64
}

// ComputeMargin 计算毛/净 Margin（bps）。
// totalTraded 为累计总成交额（买卖名义金额绝对值之和）；totalFee、totalSlippage 为累计成本；
// totalFunding 为资金费净收入（收入为正、支出为负，与账本支出符号相反）。
// 任一输入非有限或总成交额不超过浮点粉尘阈值时省略两项指标。
func ComputeMargin(initialEquity, finalEquity, totalTraded, totalFee, totalSlippage, totalFunding float64) MarginStats {
	if !isFinite(initialEquity) || !isFinite(finalEquity) || !isFinite(totalTraded) ||
		!isFinite(totalFee) || !isFinite(totalSlippage) || !isFinite(totalFunding) {
		return MarginStats{}
	}
	minTraded := ZeroStdEps * math.Max(math.Abs(initialEquity), 1)
	if totalTraded <= minTraded {
		return MarginStats{}
	}
	netPnL := finalEquity - initialEquity
	grossPnL := netPnL + totalFee + totalSlippage - totalFunding
	gross := FinitePtr((grossPnL / totalTraded) * 10000)
	net := FinitePtr((netPnL / totalTraded) * 10000)
	if gross == nil || net == nil {
		return MarginStats{}
	}
	return MarginStats{
		GrossMarginBps: gross,
		NetMarginBps:   net,
	}
}

func defaultUTCDayKey(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

// DailySampler 按日期键增量提取每日最晚观测点（日末权益/净值），保持按日期键升序。
// 常见按时间升序喂入时零哈希表分配，内存与覆盖天数成正比。
type DailySampler struct {
	dayKey   func(time.Time) string
	points   []Point
	keys     []string
	byKey    map[string]int
	needSort bool
}

// NewDailySampler 创建日频重采样器；dayKey 为空时默认按 UTC 自然日（YYYY-MM-DD）分组。
func NewDailySampler(dayKey func(time.Time) string) DailySampler {
	if dayKey == nil {
		dayKey = defaultUTCDayKey
	}
	return DailySampler{dayKey: dayKey}
}

// Add 喂入一个时间点的权益/净值；非有限值或空日期键会被忽略。
// 同一日期键保留时间戳不早于当前已记录点的观测值。
func (s *DailySampler) Add(t time.Time, value float64) {
	if !isFinite(value) {
		return
	}
	keyFn := s.dayKey
	if keyFn == nil {
		keyFn = defaultUTCDayKey
	}
	s.AddWithKey(keyFn(t), t, value)
}

// AddWithKey 按调用方已算好的日期键喂入一个时间点的权益/净值；非有限值或空日期键会被忽略。
func (s *DailySampler) AddWithKey(key string, t time.Time, value float64) {
	if !isFinite(value) || key == "" {
		return
	}
	if n := len(s.keys); n == 0 {
		s.keys = append(s.keys, key)
		s.points = append(s.points, Point{Time: t, Value: value})
		return
	} else if !s.needSort {
		lastKey := s.keys[n-1]
		if key == lastKey {
			if !t.Before(s.points[n-1].Time) {
				s.points[n-1] = Point{Time: t, Value: value}
			}
			return
		}
		if key > lastKey {
			s.keys = append(s.keys, key)
			s.points = append(s.points, Point{Time: t, Value: value})
			return
		}
		// 遇到乱序输入：退回索引表并标记输出时按日期键排序。
		s.byKey = make(map[string]int, n+1)
		for i, k := range s.keys {
			s.byKey[k] = i
		}
		s.needSort = true
	}

	if idx, ok := s.byKey[key]; ok {
		if !t.Before(s.points[idx].Time) {
			s.points[idx] = Point{Time: t, Value: value}
		}
		return
	}
	s.byKey[key] = len(s.points)
	s.keys = append(s.keys, key)
	s.points = append(s.points, Point{Time: t, Value: value})
}

// Len 返回已覆盖的唯一日期数。
func (s DailySampler) Len() int {
	return len(s.points)
}

// DailyKeyedPoint 是带日期键（如 YYYY-MM-DD）的每日收盘观测点。
type DailyKeyedPoint struct {
	Day   string
	Time  time.Time
	Value float64
}

// Points 返回按日期键升序排列的每日收盘点副本。
func (s DailySampler) Points() []Point {
	keyed := s.KeyedPoints()
	if len(keyed) == 0 {
		return nil
	}
	out := make([]Point, len(keyed))
	for i, item := range keyed {
		out[i] = Point{Time: item.Time, Value: item.Value}
	}
	return out
}

// KeyedPoints 返回按日期键升序排列的每日收盘观测点副本（含日期键），供跨序列按日对齐与分期统计复用。
func (s DailySampler) KeyedPoints() []DailyKeyedPoint {
	if len(s.points) == 0 {
		return nil
	}
	if !s.needSort {
		out := make([]DailyKeyedPoint, len(s.points))
		for i, p := range s.points {
			out[i] = DailyKeyedPoint{Day: s.keys[i], Time: p.Time, Value: p.Value}
		}
		return out
	}
	order := make([]int, len(s.keys))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		return s.keys[order[i]] < s.keys[order[j]]
	})
	out := make([]DailyKeyedPoint, len(order))
	for i, idx := range order {
		out[i] = DailyKeyedPoint{Day: s.keys[idx], Time: s.points[idx].Time, Value: s.points[idx].Value}
	}
	return out
}

// ResampleDaily 按日期键将高/日频净值序列重采样为每日最晚观测点序列（按日期键升序）。
func ResampleDaily(points []Point, dayKey func(time.Time) string) []Point {
	sampler := NewDailySampler(dayKey)
	for _, p := range points {
		sampler.Add(p.Time, p.Value)
	}
	return sampler.Points()
}

// DailyReturnsFromInitial 以 initialEquity 作为第 0 日基准值，计算每日简单收益率序列。
// 这样日线回放的日收益率序列与逐根收益率序列长度和取值完全一致。
func DailyReturnsFromInitial(initialEquity float64, dailyPoints []Point) []float64 {
	if !isPositiveFinite(initialEquity) || len(dailyPoints) == 0 {
		return nil
	}
	out := make([]float64, 0, len(dailyPoints))
	prev := initialEquity
	for _, p := range dailyPoints {
		curr := p.Value
		if isPositiveFinite(prev) && isFinite(curr) {
			if r := curr/prev - 1; isFinite(r) {
				out = append(out, r)
			}
		}
		prev = curr
	}
	return out
}

// BrainFitness 按平均总敞口将 MooX 口径换算至 WorldQuant BRAIN 等价口径，计算参考 Fitness：
//
//	brainTurnover = 2 * dailyMooxTurnover / avgGrossExposure
//	brainReturn   = 2 * linearAnnualizedReturn / avgGrossExposure
//	fitness       = dailySharpe * sqrt(|brainReturn| / max(0.125, brainTurnover))
//
// 其中 linearAnnualizedReturn 为日频简单收益均值 × 年化天数（线性年化，与 BRAIN 固定本金口径及日频夏普分子一致，
// 避免短区间几何复利年化失真并保持杠杆缩放不变性）。仅作横向参考，不作硬准入条件。
// 输入非法或平均总敞口低于 MinFitnessGrossExposure 时返回 nil。
func BrainFitness(dailySharpe, linearAnnualizedReturn, dailyMooxTurnover, avgGrossExposure float64) *float64 {
	if !isFinite(dailySharpe) || !isFinite(linearAnnualizedReturn) ||
		!isFinite(dailyMooxTurnover) || !isFinite(avgGrossExposure) {
		return nil
	}
	if dailyMooxTurnover < 0 || avgGrossExposure < MinFitnessGrossExposure {
		return nil
	}
	brainTurnover := (2 * dailyMooxTurnover) / avgGrossExposure
	brainReturn := (2 * linearAnnualizedReturn) / avgGrossExposure
	denom := math.Max(BrainFitnessTurnoverFloor, brainTurnover)
	ratio := math.Abs(brainReturn) / denom
	if !isFinite(ratio) || ratio < 0 {
		return nil
	}
	return FinitePtr(dailySharpe * math.Sqrt(ratio))
}
