// Package performance 提供组合账户与标签的单位净值递推、标签合并、多周期收益与交易日绩效计算。
package performance

import (
	"cmp"
	"slices"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

const (
	// minuteBucketMS 是组合权益点的分钟桶宽（毫秒），用于现金流对齐（t_i + 60s > t_cf）。
	minuteBucketMS = int64(time.Minute / time.Millisecond)
	// navDecimalScale 是十进制递推时份额与净值的舍入精度：
	// shared.Decimal 基于 *big.Rat，若数百笔现金流连续做有理数加除会导致分子分母位数指数膨胀；
	// 保留 18 位小数既有远高于 float64 的十进制精度，又能将分母严格限制在 10^18 以内。
	navDecimalScale = 18
)

var (
	decimalZero        = shared.Zero()
	decimalOne         = shared.MustDecimal("1")
	minEffectiveEquity = shared.MustDecimal("1")
)

// EquitySample 是单条组合权益点样本（BucketTime 为分钟桶起点，Unix 毫秒）。
type EquitySample struct {
	BucketTime int64
	Equity     shared.Decimal
}

// CashflowSample 是单条已确认现金流样本（OccurredAt 为 Unix 毫秒，Value 为结算币带符号金额）。
type CashflowSample struct {
	OccurredAt int64
	Value      shared.Decimal
}

// NAVPoint 是净值递推后每个时间点上的完整状态。
type NAVPoint struct {
	BucketTime         int64
	Equity             shared.Decimal
	NAV                shared.Decimal
	Shares             shared.Decimal
	Cashflow           shared.Decimal
	CumulativeCashflow shared.Decimal
	// Reset 表示该点在权益 >= 1 但份额 <= 0（出入金记录不全）时按当前净值重新发行了份额。
	Reset bool
}

// PeriodReturn 表示单个统计周期的收益率与剔除出入金后的净盈亏。
type PeriodReturn struct {
	Period     string
	ReturnRate *shared.Decimal
	NetPnL     *shared.Decimal
}

// ComputeNAVSeries 按设计文档 2.3 节使用十进制递推计算整段历史的单位净值序列。
// 调用方传入的点与现金流会自动按时间稳定升序排序，同一分钟桶重复权益点仅保留最后一条，原始切片不被修改。
func ComputeNAVSeries(points []EquitySample, cashflows []CashflowSample) []NAVPoint {
	if len(points) == 0 {
		return nil
	}
	sortedPts := append([]EquitySample(nil), points...)
	slices.SortStableFunc(sortedPts, func(a, b EquitySample) int {
		return cmp.Compare(a.BucketTime, b.BucketTime)
	})
	dedupedPts := sortedPts[:0]
	for _, pt := range sortedPts {
		if n := len(dedupedPts); n > 0 && dedupedPts[n-1].BucketTime == pt.BucketTime {
			dedupedPts[n-1] = pt
		} else {
			dedupedPts = append(dedupedPts, pt)
		}
	}
	sortedCFs := append([]CashflowSample(nil), cashflows...)
	slices.SortStableFunc(sortedCFs, func(a, b CashflowSample) int {
		return cmp.Compare(a.OccurredAt, b.OccurredAt)
	})

	out := make([]NAVPoint, len(dedupedPts))
	nav := decimalOne
	shares := decimalZero
	cumCF := decimalZero
	cfIdx := 0

	reissueShares := func(equity shared.Decimal) {
		if nav.Cmp(decimalZero) <= 0 {
			nav = decimalOne
		}
		reissued := RoundHalfUp(equity.Div(nav), navDecimalScale)
		if reissued.Cmp(decimalZero) <= 0 {
			// 极端净值导致重发份额下溢为 0 时重置净值为 1，保证后续不变量 nav > 0 且 shares > 0。
			nav = decimalOne
			reissued = equity
		}
		shares = reissued
	}

	for i, pt := range dedupedPts {
		bucketEnd := pt.BucketTime + minuteBucketMS
		cfSum := decimalZero
		for cfIdx < len(sortedCFs) && sortedCFs[cfIdx].OccurredAt < bucketEnd {
			cfSum = cfSum.Add(sortedCFs[cfIdx].Value)
			cfIdx++
		}
		if !cfSum.IsZero() {
			if nav.Cmp(decimalZero) <= 0 {
				nav = decimalOne
			}
			shares = RoundHalfUp(shares.Add(cfSum.Div(nav)), navDecimalScale)
			cumCF = cumCF.Add(cfSum)
		}

		reset := false
		switch {
		case pt.Equity.Cmp(minEffectiveEquity) < 0:
			// 低于最小有效权益（1 个结算币）视为已清空：份额清零，净值冻结在上一正值。
			shares = decimalZero
		case shares.Cmp(decimalZero) <= 0:
			// 权益仍在但份额非正（缺少入账记录）：按当前净值重发份额并标记口径重置。
			reissueShares(pt.Equity)
			reset = true
		default:
			nextNAV := RoundHalfUp(pt.Equity.Div(shares), navDecimalScale)
			if nextNAV.Cmp(decimalZero) <= 0 {
				// 极端大额现金流或连续剧烈回撤导致净值舍入下溢为 0 时，保留上一正净值并重发份额，杜绝除零。
				reissueShares(pt.Equity)
				reset = true
			} else {
				nav = nextNAV
			}
		}

		out[i] = NAVPoint{
			BucketTime:         pt.BucketTime,
			Equity:             pt.Equity,
			NAV:                nav,
			Shares:             shares,
			Cashflow:           cfSum,
			CumulativeCashflow: cumCF,
			Reset:              reset,
		}
	}
	return out
}

// MergeMemberSeries 按设计文档 2.6 节合并同一标签下各成员组合的权益点：
// 时间轴取并集；每个时刻各成员取不晚于该时刻的最近一个权益点，首个点之前记 0，求和得到标签合计权益。
func MergeMemberSeries(memberPoints map[string][]EquitySample) []EquitySample {
	if len(memberPoints) == 0 {
		return nil
	}
	type memberCursor struct {
		pts []EquitySample
		idx int
		cur shared.Decimal
	}
	cursors := make([]memberCursor, 0, len(memberPoints))
	var allTimes []int64
	for _, pts := range memberPoints {
		if len(pts) == 0 {
			continue
		}
		sorted := append([]EquitySample(nil), pts...)
		slices.SortStableFunc(sorted, func(a, b EquitySample) int {
			return cmp.Compare(a.BucketTime, b.BucketTime)
		})
		// 同一成员同一桶若有重复，只保留最后一条。
		deduped := sorted[:0]
		for _, p := range sorted {
			if n := len(deduped); n > 0 && deduped[n-1].BucketTime == p.BucketTime {
				deduped[n-1] = p
			} else {
				deduped = append(deduped, p)
			}
		}
		for _, p := range deduped {
			allTimes = append(allTimes, p.BucketTime)
		}
		cursors = append(cursors, memberCursor{pts: deduped, idx: -1, cur: decimalZero})
	}
	if len(allTimes) == 0 {
		return nil
	}

	slices.Sort(allTimes)
	uniqueTimes := slices.Compact(allTimes)

	out := make([]EquitySample, len(uniqueTimes))
	runningSum := decimalZero
	for i, ts := range uniqueTimes {
		for m := range cursors {
			c := &cursors[m]
			advanced := false
			for c.idx+1 < len(c.pts) && c.pts[c.idx+1].BucketTime <= ts {
				c.idx++
				advanced = true
			}
			if advanced {
				nextVal := c.pts[c.idx].Equity
				runningSum = runningSum.Sub(c.cur).Add(nextVal)
				c.cur = nextVal
			}
		}
		out[i] = EquitySample{BucketTime: ts, Equity: runningSum}
	}
	return out
}

// WindowStats 计算递推序列闭区间 [startIdx, endIdx] 的净值收益率与剔除出入金后的净盈亏：
// 收益率 = NAV_end / NAV_start - 1；
// 净盈亏 = E_end - E_start - (cumCF_end - cumCF_start)。
func WindowStats(series []NAVPoint, startIdx, endIdx int) (shared.Decimal, shared.Decimal, bool) {
	if startIdx < 0 || endIdx < startIdx || endIdx >= len(series) {
		return decimalZero, decimalZero, false
	}
	start := series[startIdx]
	end := series[endIdx]
	if start.NAV.Cmp(decimalZero) <= 0 {
		return decimalZero, decimalZero, false
	}
	ret := RoundHalfUp(end.NAV.Div(start.NAV).Sub(decimalOne), navDecimalScale)
	windowCF := end.CumulativeCashflow.Sub(start.CumulativeCashflow)
	pnl := end.Equity.Sub(start.Equity).Sub(windowCF)
	return ret, pnl, true
}

// FullHistoryStats 计算从组合递推起点到 endIdx 的累计收益率与剔除出入金后的净盈亏：
// 首个有效建仓点（Shares > 0）未发生口径重置（具备完整初始入账）时从递推初值 (NAV=1, E=0, cumCF=0) 起算，
// 确保历史降采样或首分钟桶含盈亏时 ReturnAll 与 CurrentNAV - 1 一致且不丢失首桶盈亏；
// 若首个有效建仓点发生口径重置（缺少初始入账，含前导零权益点后首次带入未入账本金）则回退从该点起算，避免把初始本金误算为盈亏。
func FullHistoryStats(series []NAVPoint, endIdx int) (shared.Decimal, shared.Decimal, bool) {
	if endIdx < 0 || endIdx >= len(series) {
		return decimalZero, decimalZero, false
	}
	for i := 0; i <= endIdx; i++ {
		if series[i].Shares.Cmp(decimalZero) > 0 {
			if series[i].Reset {
				return WindowStats(series, i, endIdx)
			}
			break
		}
	}
	end := series[endIdx]
	ret := RoundHalfUp(end.NAV.Sub(decimalOne), navDecimalScale)
	pnl := end.Equity.Sub(end.CumulativeCashflow)
	return ret, pnl, true
}

// ComputePeriodReturns 计算 1d、7d、30d、90d、all 五个周期的收益率与剔除出入金后的净盈亏。
// 对于 7d/30d/90d，若组合历史短于对应周期则该周期返回空；1d 在首日至少有 2 个点时允许从递推起点算起。
func ComputePeriodReturns(series []NAVPoint) []PeriodReturn {
	specs := []struct {
		label            string
		duration         time.Duration
		allowPartialDay1 bool
	}{
		{label: "1d", duration: 24 * time.Hour, allowPartialDay1: true},
		{label: "7d", duration: 7 * 24 * time.Hour},
		{label: "30d", duration: 30 * 24 * time.Hour},
		{label: "90d", duration: 90 * 24 * time.Hour},
		{label: "all", duration: 0},
	}
	out := make([]PeriodReturn, 0, len(specs))
	if len(series) == 0 {
		for _, spec := range specs {
			out = append(out, PeriodReturn{Period: spec.label})
		}
		return out
	}

	endIdx := len(series) - 1
	endTime := series[endIdx].BucketTime
	for _, spec := range specs {
		item := PeriodReturn{Period: spec.label}
		var (
			ret shared.Decimal
			pnl shared.Decimal
			ok  bool
		)
		if spec.duration == 0 {
			ret, pnl, ok = FullHistoryStats(series, endIdx)
		} else {
			target := endTime - spec.duration.Milliseconds()
			startIdx := lastIndexAtOrBefore(series, target)
			if startIdx < 0 {
				if spec.allowPartialDay1 && len(series) >= 2 {
					ret, pnl, ok = FullHistoryStats(series, endIdx)
				} else {
					out = append(out, item)
					continue
				}
			} else {
				ret, pnl, ok = WindowStats(series, startIdx, endIdx)
			}
		}
		if ok {
			r, p := ret, pnl
			item.ReturnRate = &r
			item.NetPnL = &p
		}
		out = append(out, item)
	}
	return out
}

// lastIndexAtOrBefore 返回 series 中满足 BucketTime <= target 的最大下标；不存在时返回 -1。
func lastIndexAtOrBefore(series []NAVPoint, target int64) int {
	lo, hi := 0, len(series)-1
	ans := -1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if series[mid].BucketTime <= target {
			ans = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return ans
}

// RoundHalfUp 将十进制数按远离零的四舍五入规则舍入到 scale 位小数，避免连续截断引入系统性向下偏移。
func RoundHalfUp(d shared.Decimal, scale int) shared.Decimal {
	if scale < 0 {
		scale = 0
	}
	half := halfUnit(scale)
	if d.IsNegative() {
		return d.Sub(half).RoundDown(scale)
	}
	return d.Add(half).RoundDown(scale)
}

var halfUnits = func() []shared.Decimal {
	table := make([]shared.Decimal, navDecimalScale+1)
	cur := shared.MustDecimal("0.5")
	ten := shared.MustDecimal("10")
	for i := range table {
		table[i] = cur
		cur = cur.Div(ten)
	}
	return table
}()

func halfUnit(scale int) shared.Decimal {
	if scale >= 0 && scale < len(halfUnits) {
		return halfUnits[scale]
	}
	v := shared.MustDecimal("0.5")
	ten := shared.MustDecimal("10")
	for i := 0; i < scale; i++ {
		v = v.Div(ten)
	}
	return v
}
