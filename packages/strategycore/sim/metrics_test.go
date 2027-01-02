package sim

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/perfmetrics"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

var origin = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

func assertNear(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %.6f，期望 %.6f（容差 %.6f）", label, got, want, tol)
	}
}

// 年化只在区间不短于一周且结果有限时给出，否则省略并在局限中说明。
func TestAnnualizedReturnRequiresAWeekAndFiniteValue(t *testing.T) {
	short := NewAccumulator(1, PeriodsPerYear("", "1h", time.Hour), MinAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 10; bar++ {
		short.Add(origin.Add(time.Duration(bar)*time.Hour), true, "", position.Outcome{EquityAfter: 1.5}, 1)
	}
	metrics := short.Finish()
	if metrics.AnnualizedReturn != nil || !strings.Contains(strings.Join(metrics.Limitations, "；"), "不给出年化") {
		t.Fatalf("不足一周不应年化：%+v", metrics)
	}
	if metrics.AnnualizedVolatility != nil || metrics.SharpeRatio != nil || metrics.SortinoRatio != nil || metrics.CalmarRatio != nil {
		t.Fatalf("不足一周应省略波动率/Sharpe/Sortino/Calmar：%+v", metrics)
	}
	if _, err := json.Marshal(metrics); err != nil {
		t.Fatalf("指标应能编码：%v", err)
	}
	overflow := NewAccumulator(1, PeriodsPerYear("", "1h", time.Hour), MinAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 200; bar++ {
		overflow.Add(origin.Add(time.Duration(bar)*time.Hour), true, "", position.Outcome{EquityAfter: 1e10}, 1)
	}
	if metrics := overflow.Finish(); metrics.AnnualizedReturn != nil {
		t.Fatalf("溢出的年化应省略：%v", *metrics.AnnualizedReturn)
	}
	normal := NewAccumulator(1, PeriodsPerYear("", "1h", time.Hour), MinAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 200; bar++ {
		normal.Add(origin.Add(time.Duration(bar)*time.Hour), true, "", position.Outcome{EquityAfter: 1.01}, 1)
	}
	if metrics := normal.Finish(); metrics.AnnualizedReturn == nil || *metrics.AnnualizedReturn <= 0 {
		t.Fatalf("区间足够长时应给出年化：%+v", metrics)
	}
}

// 恰好一周（168 根 1h）给出年化；期末权益不为正时说明原因。
func TestAnnualizedBoundaryAndReasons(t *testing.T) {
	week := NewAccumulator(1, PeriodsPerYear("", "1h", time.Hour), MinAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 168; bar++ {
		week.Add(origin.Add(time.Duration(bar)*time.Hour), true, "", position.Outcome{EquityAfter: 1.01}, 1)
	}
	if metrics := week.Finish(); metrics.AnnualizedReturn == nil {
		t.Fatalf("恰好一周应给出年化：%+v", metrics)
	}
	ruined := NewAccumulator(1, PeriodsPerYear("", "1h", time.Hour), MinAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 200; bar++ {
		ruined.Add(origin.Add(time.Duration(bar)*time.Hour), true, "", position.Outcome{EquityAfter: 0}, 0)
	}
	if metrics := ruined.Finish(); metrics.AnnualizedReturn != nil || metrics.SharpeRatio != nil || metrics.SortinoRatio != nil || !strings.Contains(strings.Join(metrics.Limitations, "；"), "期末权益不为正") {
		t.Fatalf("权益归零应说明原因并省略 Sharpe/Sortino：%+v", metrics)
	}
	raw, err := json.Marshal(NewAccumulator(1, 0, MinAnnualizedBars("", "1h", time.Hour)).Finish())
	if err != nil || strings.Contains(string(raw), "first_bar_end") {
		t.Fatalf("没有周期时不应输出零值时间：%s err=%v", raw, err)
	}
}

// 正常序列精确核对年化波动率、夏普、索提诺、卡玛、周期胜率、盈亏比及最大回撤恢复区间。
func TestRiskAdjustedMetricsAndDrawdownRecovery(t *testing.T) {
	// A 股日线：minBars = 5，PeriodsPerYear = 244。
	returns := []float64{0.02, -0.01, 0.03, 0.0, -0.02, 0.04, 0.01, -0.01, 0.02, 0.01}
	acc := NewAccumulator(1, PeriodsPerYear("cn_stock", "1d", 24*time.Hour), MinAnnualizedBars("cn_stock", "1d", 24*time.Hour))
	equity := 1.0
	for i, r := range returns {
		equity *= 1 + r
		acc.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: equity}, 1)
	}
	m := acc.Finish()

	// 独立手算参考值。
	n := float64(len(returns))
	mean := 0.0
	for _, r := range returns {
		mean += r
	}
	mean /= n
	varSum, downSq := 0.0, 0.0
	for _, r := range returns {
		d := r - mean
		varSum += d * d
		if r < 0 {
			downSq += r * r
		}
	}
	s := math.Sqrt(varSum / (n - 1))
	downDev := math.Sqrt(downSq / n)
	scale := math.Sqrt(244)
	wantAnnVol := Round4(s * scale)
	wantSharpe := Round4((mean / s) * scale)
	wantSortino := Round4((mean / downDev) * scale)

	if m.AnnualizedVolatility == nil || m.SharpeRatio == nil || m.SortinoRatio == nil || m.CalmarRatio == nil {
		t.Fatalf("正常序列应给出全部风险调整指标：%+v", m)
	}
	assertNear(t, "annualized_volatility", *m.AnnualizedVolatility, wantAnnVol, 1e-6)
	assertNear(t, "sharpe_ratio", *m.SharpeRatio, wantSharpe, 1e-6)
	assertNear(t, "sortino_ratio", *m.SortinoRatio, wantSortino, 1e-6)

	// 正负平期统计：正 6 期（0.02, 0.03, 0.04, 0.01, 0.02, 0.01），负 3 期（-0.01, -0.02, -0.01），平 1 期（0.0）。
	if m.PositiveBars != 6 || m.NegativeBars != 3 || m.FlatBars != 1 {
		t.Fatalf("正负平期数不对：%d/%d/%d", m.PositiveBars, m.NegativeBars, m.FlatBars)
	}
	assertNear(t, "bar_win_rate", *m.BarWinRate, Round4(6.0/9.0), 1e-6)
	avgPos := (0.02 + 0.03 + 0.04 + 0.01 + 0.02 + 0.01) / 6.0
	avgNeg := (0.01 + 0.02 + 0.01) / 3.0
	assertNear(t, "bar_payoff_ratio", *m.BarPayoffRatio, Round4(avgPos/avgNeg), 1e-6)

	// 最大回撤来自第 3 根（idx 2，峰值）跌至第 5 根（idx 4，-2%），在第 6 根（idx 5，+4%）恢复。
	if !m.MaxDrawdownPeakAt.Equal(origin.AddDate(0, 0, 3)) {
		// 第 4 根（idx 3）收益率 0 仍等于峰值，峰值时刻推进到 idx 3，到 idx 4 跌 2% 历时 1 期，idx 5 恢复历时 1 期。
		t.Fatalf("最大回撤峰值时刻 = %v，期望 idx=3（%v）", m.MaxDrawdownPeakAt, origin.AddDate(0, 0, 3))
	}
	if !m.MaxDrawdownTroughAt.Equal(origin.AddDate(0, 0, 4)) || m.MaxDrawdownBars != 1 {
		t.Fatalf("最大回撤谷底或持续期不对：trough=%v bars=%d", m.MaxDrawdownTroughAt, m.MaxDrawdownBars)
	}
	if !m.MaxDrawdownRecoveredAt.Equal(origin.AddDate(0, 0, 5)) || m.MaxDrawdownRecoveryBars == nil || *m.MaxDrawdownRecoveryBars != 1 {
		t.Fatalf("最大回撤恢复信息不对：at=%v bars=%v", m.MaxDrawdownRecoveredAt, m.MaxDrawdownRecoveryBars)
	}
	wantCalmar := Round4((math.Pow(equity, 244.0/10.0) - 1) / 0.02)
	assertNear(t, "calmar_ratio", *m.CalmarRatio, wantCalmar, 1e-6)
}

// 零亏损期 Sortino 与 PayoffRatio 省略不报 Inf；零回撤 Calmar 与回撤时间戳省略；无波动常收益 Sharpe 省略。
func TestZeroLossAndZeroVolatilityOmitInvalidRatios(t *testing.T) {
	// 有波动但零亏损期：Sharpe 有值，Sortino / Calmar / PayoffRatio 省略。
	posOnly := NewAccumulator(1, 244, 5)
	equity := 1.0
	for i, r := range []float64{0.01, 0.02, 0.005, 0.03, 0.015, 0.025} {
		equity *= 1 + r
		posOnly.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: equity}, 1)
	}
	m := posOnly.Finish()
	if m.SharpeRatio == nil || m.AnnualizedVolatility == nil {
		t.Fatalf("有波动正收益应给出波动率与 Sharpe：%+v", m)
	}
	if m.SortinoRatio != nil || m.CalmarRatio != nil || m.BarPayoffRatio != nil {
		t.Fatalf("零亏损零回撤应省略 Sortino/Calmar/Payoff：%+v", m)
	}
	if !m.MaxDrawdownPeakAt.IsZero() || !m.MaxDrawdownTroughAt.IsZero() || m.MaxDrawdownBars != 0 || m.MaxDrawdownRecoveryBars != nil {
		t.Fatalf("零回撤不应记录回撤区间：%+v", m)
	}
	if m.BarWinRate == nil || *m.BarWinRate != 1 {
		t.Fatalf("全正收益胜率应为 1：%+v", m)
	}

	// 全平盘（s == 0）：Sharpe / Sortino 省略，波动率为 0。
	flat := NewAccumulator(1, 244, 5)
	for i := 0; i < 6; i++ {
		flat.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: 1}, 0)
	}
	mf := flat.Finish()
	if mf.SharpeRatio != nil || mf.SortinoRatio != nil || mf.BarWinRate != nil || mf.BarPayoffRatio != nil {
		t.Fatalf("全平盘应省略比率与胜率：%+v", mf)
	}
	if mf.AnnualizedVolatility == nil || *mf.AnnualizedVolatility != 0 {
		t.Fatalf("全平盘年化波动率应为 0：%+v", mf)
	}
	if mf.FlatBars != 6 {
		t.Fatalf("全平盘 flat_bars 应为 6：%d", mf.FlatBars)
	}

	// 常正收益率（复利，每期精确 +1%）：浮点抖动下仍视为零波动，不产出畸高 Sharpe。
	constant := NewAccumulator(1, 244, 5)
	eq := 1.0
	for i := 0; i < 10; i++ {
		eq *= 1.01
		constant.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: eq}, 1)
	}
	mc := constant.Finish()
	if mc.SharpeRatio != nil {
		t.Fatalf("常收益率序列不应产出畸高 Sharpe：%v", *mc.SharpeRatio)
	}
}

// 爆仓截断后，后续各期空仓零收益不再污染波动率与正负期统计，且 Sharpe/Sortino 省略；未恢复回撤省略恢复时间与期数。
func TestBankruptFreezesReturnSamplesAndUnrecoveredDrawdown(t *testing.T) {
	short := NewAccumulator(1, 244, 5)
	seq := []struct {
		equity   float64
		bankrupt bool
	}{
		{1.1, false},
		{1.2, false},
		{0.9, false},
		{0.5, false},
		{0.0, true},
	}
	for i, step := range seq {
		short.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: step.equity, Bankrupt: step.bankrupt}, 1)
	}
	// 再追加 50 期爆仓后的空仓（权益停在 0）。
	long := NewAccumulator(1, 244, 5)
	for i, step := range seq {
		long.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: step.equity, Bankrupt: step.bankrupt}, 1)
	}
	for i := len(seq); i < len(seq)+50; i++ {
		long.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: 0}, 0)
	}

	ms, ml := short.Finish(), long.Finish()
	if ms.AnnualizedVolatility == nil || ml.AnnualizedVolatility == nil {
		t.Fatalf("爆仓前有足够样本时应给出波动率：short=%+v long=%+v", ms, ml)
	}
	if *ms.AnnualizedVolatility != *ml.AnnualizedVolatility {
		t.Fatalf("爆仓后零收益污染了波动率：short=%v long=%v", *ms.AnnualizedVolatility, *ml.AnnualizedVolatility)
	}
	if ml.PositiveBars != ms.PositiveBars || ml.NegativeBars != ms.NegativeBars || ml.FlatBars != ms.FlatBars {
		t.Fatalf("爆仓后零收益污染了正负平期数：short=(%d,%d,%d) long=(%d,%d,%d)",
			ms.PositiveBars, ms.NegativeBars, ms.FlatBars, ml.PositiveBars, ml.NegativeBars, ml.FlatBars)
	}
	if ml.SharpeRatio != nil || ml.SortinoRatio != nil || ml.CalmarRatio != nil {
		t.Fatalf("爆仓应省略 Sharpe/Sortino/Calmar：%+v", ml)
	}
	if !ml.MaxDrawdownRecoveredAt.IsZero() || ml.MaxDrawdownRecoveryBars != nil {
		t.Fatalf("未恢复回撤不应记录恢复时间与期数：%+v", ml)
	}
	if !ml.MaxDrawdownPeakAt.Equal(origin.AddDate(0, 0, 1)) || !ml.MaxDrawdownTroughAt.Equal(origin.AddDate(0, 0, 4)) || ml.MaxDrawdownBars != 3 {
		t.Fatalf("最大回撤起止区间不对：peak=%v trough=%v bars=%d", ml.MaxDrawdownPeakAt, ml.MaxDrawdownTroughAt, ml.MaxDrawdownBars)
	}
	if _, err := json.Marshal(ml); err != nil {
		t.Fatalf("爆仓指标应可编码 JSON：%v", err)
	}
}

// 补充边界：首根跌破初始权益、非 Bankrupt 标志但 EquityAfter<=0 冻结样本、全负收益、微小回撤修约归零、1-ULP 浮点恢复容差。
func TestMetricsEdgeBoundaries(t *testing.T) {
	// 1. 首根即跌破初始权益并在第 3 根以 1-ULP 误差内回到峰值：peak_at 省略（初始权益无 bar_end），恢复准确判定。
	firstDrop := NewAccumulator(1, 244, 5)
	firstDrop.Add(origin, true, "", position.Outcome{EquityAfter: 0.9}, 1)
	firstDrop.Add(origin.AddDate(0, 0, 1), true, "", position.Outcome{EquityAfter: 0.95}, 1)
	firstDrop.Add(origin.AddDate(0, 0, 2), true, "", position.Outcome{EquityAfter: 1 - 5e-13}, 1)
	m1 := firstDrop.Finish()
	if !m1.MaxDrawdownPeakAt.IsZero() || !m1.MaxDrawdownTroughAt.Equal(origin) || m1.MaxDrawdownBars != 1 {
		t.Fatalf("首根跌破初始权益应省略 peak_at 且 trough=origin, bars=1：%+v", m1)
	}
	if !m1.MaxDrawdownRecoveredAt.Equal(origin.AddDate(0, 0, 2)) || m1.MaxDrawdownRecoveryBars == nil || *m1.MaxDrawdownRecoveryBars != 2 {
		t.Fatalf("1-ULP 容差内回到峰值应判为已恢复：%+v", m1)
	}

	// 2. 调仓扣费导致 EquityAfter <= 0（未置 Bankrupt 标志），后续各期零权益不喂入假 0 样本。
	ruinNoFlagShort := NewAccumulator(1, 244, 5)
	ruinNoFlagLong := NewAccumulator(1, 244, 5)
	baseEq := []float64{1.05, 0.95, 0.8, 0.5, 0.0}
	for i, eq := range baseEq {
		ruinNoFlagShort.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: eq}, 1)
		ruinNoFlagLong.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: eq}, 1)
	}
	for i := len(baseEq); i < len(baseEq)+20; i++ {
		ruinNoFlagLong.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: 0}, 0)
	}
	ms, ml := ruinNoFlagShort.Finish(), ruinNoFlagLong.Finish()
	if ms.AnnualizedVolatility == nil || ml.AnnualizedVolatility == nil || *ms.AnnualizedVolatility != *ml.AnnualizedVolatility {
		t.Fatalf("非 Bankrupt 归零后不应喂入后续零样本：short=%+v long=%+v", ms, ml)
	}
	if ms.FlatBars != ml.FlatBars || ms.NegativeBars != ml.NegativeBars {
		t.Fatalf("非 Bankrupt 归零后正负平期数不应变化：short=(%d,%d) long=(%d,%d)", ms.NegativeBars, ms.FlatBars, ml.NegativeBars, ml.FlatBars)
	}

	// 3. 全负收益：BarWinRate == 0, BarPayoffRatio == 0。
	allNeg := NewAccumulator(1, 244, 5)
	eq := 1.0
	for i := 0; i < 6; i++ {
		eq *= 0.99
		allNeg.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: eq}, 1)
	}
	mn := allNeg.Finish()
	if mn.BarWinRate == nil || *mn.BarWinRate != 0 || mn.BarPayoffRatio == nil || *mn.BarPayoffRatio != 0 {
		t.Fatalf("全负收益胜率与盈亏比应为 0：%+v", mn)
	}

	// 4. 微小回撤（0.001%）经 Round4 归零后，不输出巨额 Calmar 或残余回撤区间。
	tinyDD := NewAccumulator(1, 244, 5)
	for i, v := range []float64{1.01, 1.02, 1.01999, 1.03, 1.04, 1.05} {
		tinyDD.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityAfter: v}, 1)
	}
	mt := tinyDD.Finish()
	if mt.MaxDrawdown != 0 || mt.CalmarRatio != nil || !mt.MaxDrawdownTroughAt.IsZero() || mt.MaxDrawdownBars != 0 {
		t.Fatalf("微小回撤修约归零后应清空 Calmar 与回撤区间：%+v", mt)
	}
}

// TestRefactorParityWithLegacyMetrics 验证回放改用 packages/perfmetrics 后，全量指标与重构前逻辑完全一致。
func TestRefactorParityWithLegacyMetrics(t *testing.T) {
	type step struct {
		ok       bool
		reason   string
		outcome  position.Outcome
		holdings int
	}
	// legacyCompute 精确复现重构前 replay/metrics.go 的独立逐期计算逻辑，用来做逐字段等价回归校验。
	legacyCompute := func(initialEquity, periodsPerYr float64, minBars int, steps []step) Metrics {
		const eps = 1e-12
		m := Metrics{InitialEquity: initialEquity, FinalEquity: initialEquity, SkipReasons: map[string]int{}}
		prevEq := initialEquity
		peak := initialEquity
		var peakAt time.Time
		peakBar := 0
		maxDDPeak := 0.0
		maxDDTroughBar := 0
		maxDDRecovered := false
		frozen := false
		retCount := 0
		retMean, retM2, downSq, posSum, negSum := 0.0, 0.0, 0.0, 0.0, 0.0
		turnoverSum, holdingsSum := 0.0, 0.0

		for i, st := range steps {
			barEnd := origin.Add(time.Duration(i) * time.Hour)
			if m.Bars == 0 {
				m.FirstBarEnd = barEnd
			}
			m.LastBarEnd = barEnd
			m.Bars++
			if st.ok {
				m.OKBars++
				turnoverSum += st.outcome.Turnover
			} else {
				m.SkippedBars++
				m.SkipReasons[st.reason]++
			}
			if len(st.outcome.Unfilled) > 0 {
				m.UnfilledBars++
			}
			m.Liquidations += len(st.outcome.Liquidated)
			if st.outcome.Bankrupt {
				m.BankruptAt = barEnd
			}
			m.TotalFee += st.outcome.Fee
			holdingsSum += float64(st.holdings)

			if !frozen {
				if prevEq > 0 {
					r := st.outcome.EquityAfter/prevEq - 1
					if !math.IsNaN(r) && !math.IsInf(r, 0) {
						retCount++
						d := r - retMean
						retMean += d / float64(retCount)
						retM2 += d * (r - retMean)
						if r < 0 {
							downSq += r * r
						}
						switch {
						case r > eps:
							m.PositiveBars++
							posSum += r
						case r < -eps:
							m.NegativeBars++
							negSum += r
						default:
							m.FlatBars++
						}
					}
				}
				if st.outcome.Bankrupt || st.outcome.EquityAfter <= 0 {
					frozen = true
				}
			}
			prevEq = st.outcome.EquityAfter
			m.FinalEquity = st.outcome.EquityAfter

			if m.MaxDrawdown > 0 && !maxDDRecovered && (maxDDPeak <= 0 || st.outcome.EquityAfter >= maxDDPeak*(1-eps)) {
				maxDDRecovered = true
				m.MaxDrawdownRecoveredAt = barEnd
				bars := m.Bars - maxDDTroughBar
				m.MaxDrawdownRecoveryBars = &bars
			}
			if st.outcome.EquityAfter >= peak {
				peak = st.outcome.EquityAfter
				peakAt = barEnd
				peakBar = m.Bars
			}
			if peak > 0 {
				if dd := 1 - st.outcome.EquityAfter/peak; dd > m.MaxDrawdown && dd > eps {
					m.MaxDrawdown = dd
					maxDDPeak = peak
					maxDDTroughBar = m.Bars
					maxDDRecovered = false
					m.MaxDrawdownPeakAt = peakAt
					m.MaxDrawdownTroughAt = barEnd
					m.MaxDrawdownBars = m.Bars - peakBar
					m.MaxDrawdownRecoveredAt = time.Time{}
					m.MaxDrawdownRecoveryBars = nil
				}
			}
		}

		if m.InitialEquity > 0 {
			m.TotalReturn = m.FinalEquity/m.InitialEquity - 1
		}
		if m.Bars > 0 && periodsPerYr > 0 {
			switch {
			case m.Bars < minBars:
				m.Limitations = append(m.Limitations, "区间不足一周，不给出年化收益")
			case 1+m.TotalReturn <= 0:
				m.Limitations = append(m.Limitations, "期末权益不为正，不给出年化收益")
			default:
				ann := math.Pow(1+m.TotalReturn, periodsPerYr/float64(m.Bars)) - 1
				if math.IsNaN(ann) || math.IsInf(ann, 0) {
					m.Limitations = append(m.Limitations, "年化结果溢出，不给出年化收益")
				} else {
					m.AnnualizedReturn = &ann
				}
			}
		}
		if active := m.PositiveBars + m.NegativeBars; active > 0 {
			v := float64(m.PositiveBars) / float64(active)
			m.BarWinRate = &v
		}
		if m.NegativeBars > 0 {
			avgNeg := math.Abs(negSum / float64(m.NegativeBars))
			if avgNeg > 0 {
				avgPos := 0.0
				if m.PositiveBars > 0 {
					avgPos = posSum / float64(m.PositiveBars)
				}
				v := avgPos / avgNeg
				m.BarPayoffRatio = &v
			}
		}
		if m.AnnualizedReturn != nil && m.MaxDrawdown > 0 {
			v := *m.AnnualizedReturn / m.MaxDrawdown
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				m.CalmarRatio = &v
			}
		}
		if m.Bars >= minBars && periodsPerYr > 0 && retCount >= 2 {
			scale := math.Sqrt(periodsPerYr)
			variance := retM2 / float64(retCount-1)
			if variance < 0 {
				variance = 0
			}
			std := math.Sqrt(variance)
			vol := std * scale
			m.AnnualizedVolatility = &vol
			if !frozen && m.FinalEquity > 0 {
				if std > eps {
					v := (retMean / std) * scale
					m.SharpeRatio = &v
				}
				downDev := math.Sqrt(downSq / float64(retCount))
				if downDev > eps {
					v := (retMean / downDev) * scale
					m.SortinoRatio = &v
				}
			}
		}
		if m.OKBars > 0 {
			m.AverageTurnover = turnoverSum / float64(m.OKBars)
		}
		if m.Bars > 0 {
			m.AverageHoldings = holdingsSum / float64(m.Bars)
		}
		if len(m.SkipReasons) == 0 {
			m.SkipReasons = nil
		}
		return m.Rounded()
	}

	cases := []struct {
		name         string
		initial      float64
		periodsPerYr float64
		minBars      int
		equities     []float64
		bankruptAt   int
	}{
		{
			name:         "multi_wave_drawdown_and_recovery",
			initial:      10000,
			periodsPerYr: 244,
			minBars:      5,
			equities:     []float64{10200, 10500, 10500, 9800, 9450, 9900, 10500, 10900, 10100, 10400, 11200},
			bankruptAt:   -1,
		},
		{
			name:         "short_window_under_min_bars",
			initial:      1,
			periodsPerYr: 365 * 24,
			minBars:      168,
			equities:     []float64{1.02, 0.99, 1.03, 1.01, 1.05},
			bankruptAt:   -1,
		},
		{
			name:         "bankrupt_midway_with_trailing_zeros",
			initial:      1,
			periodsPerYr: 244,
			minBars:      5,
			equities:     []float64{1.1, 1.25, 0.85, 0.4, 0.0, 0.0, 0.0, 0.0},
			bankruptAt:   4,
		},
		{
			name:         "first_bar_drop_then_recover",
			initial:      1,
			periodsPerYr: 365,
			minBars:      7,
			equities:     []float64{0.92, 0.95, 0.99, 1.0, 1.04, 1.01, 1.06, 1.08},
			bankruptAt:   -1,
		},
		{
			name:         "all_flat",
			initial:      100,
			periodsPerYr: 365,
			minBars:      5,
			equities:     []float64{100, 100, 100, 100, 100, 100},
			bankruptAt:   -1,
		},
		{
			name:         "constant_compound_growth",
			initial:      1,
			periodsPerYr: 244,
			minBars:      5,
			equities:     []float64{1.01, 1.0201, 1.030301, 1.04060401, 1.0510100501, 1.061520150601},
			bankruptAt:   -1,
		},
		{
			name:         "zero_loss_with_volatility",
			initial:      1,
			periodsPerYr: 244,
			minBars:      5,
			equities:     []float64{1.01, 1.0302, 1.035351, 1.06641153, 1.08240770295, 1.10946789552375},
			bankruptAt:   -1,
		},
		{
			name:         "all_negative",
			initial:      1,
			periodsPerYr: 244,
			minBars:      5,
			equities:     []float64{0.99, 0.975, 0.96, 0.94, 0.925, 0.90},
			bankruptAt:   -1,
		},
		{
			name:         "one_ulp_recovery_and_tiny_drawdown_rounded_zero",
			initial:      1,
			periodsPerYr: 244,
			minBars:      5,
			equities:     []float64{1.01, 1.02, 1.01999, 1.02 - 5e-13, 1.04, 1.05},
			bankruptAt:   -1,
		},
		{
			name:         "second_deeper_unrecovered_drawdown",
			initial:      100,
			periodsPerYr: 244,
			minBars:      5,
			equities:     []float64{110, 100, 110, 120, 90, 95, 100},
			bankruptAt:   -1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps := make([]step, len(tc.equities))
			acc := NewAccumulator(tc.initial, tc.periodsPerYr, tc.minBars)
			for i, eq := range tc.equities {
				st := step{
					ok:       i%4 != 3,
					reason:   "skip_test",
					outcome:  position.Outcome{EquityAfter: eq, Turnover: 0.15, Fee: 0.5, Bankrupt: i == tc.bankruptAt},
					holdings: 3,
				}
				steps[i] = st
				acc.Add(origin.Add(time.Duration(i)*time.Hour), st.ok, st.reason, st.outcome, st.holdings)
			}
			got := acc.Finish()
			// TestRefactorParityWithLegacyMetrics 核对旧指标口径不变；PR 1a 新增的分期与分腿字段有独立单测覆盖。
			got.Yearly, got.Quarterly, got.WorstYear, got.RecentTwoYears, got.LegAttribution = nil, nil, nil, nil, nil
			want := legacyCompute(tc.initial, tc.periodsPerYr, tc.minBars, steps)
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal got: %v", err)
			}
			wantJSON, err := json.Marshal(want)
			if err != nil {
				t.Fatalf("marshal want: %v", err)
			}
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("refactor mismatch:\n got: %s\nwant: %s", gotJSON, wantJSON)
			}
		})
	}
}

// 真实持仓簿驱动 accumulator：独立按持仓价差反算毛盈亏并与毛 Margin 对拍（锁住资金费符号与滑点累计），同时验证零成交、极小成交归零与 JSON 编码边界。
func TestMarginIdentityWithBookAndZeroTradedOmission(t *testing.T) {
	pb := position.NewBook(1.0, 5, 4, 3)
	pb.SlippageRate = 0.0002 // 2 bps
	acc := NewAccumulatorForBar(1.0, "crypto_24x7", "1h", time.Hour, false)

	pricesSeq := []map[string]float64{
		{"BTC|spot": 100, "ETH|swap": 50},
		{"BTC|spot": 102, "ETH|swap": 49},
		{"BTC|spot": 101, "ETH|swap": 52},
		{"BTC|spot": 105, "ETH|swap": 47},
		{"BTC|spot": 103, "ETH|swap": 49},
	}
	targetsSeq := []map[string]float64{
		{"BTC|spot": 0.6, "ETH|swap": -0.6},
		{"BTC|spot": 0.5, "ETH|swap": 0.5}, // 永续空翻多，确保价差与资金费方向均被覆盖
		{"BTC|spot": 0.7, "ETH|swap": -0.5},
		{"BTC|spot": 0.4, "ETH|swap": -0.4},
		{"BTC|spot": 0.0, "ETH|swap": 0.0},
	}
	fundingSeq := []map[string]float64{
		{"ETH|swap": 0.0001},
		{"ETH|swap": 0.0003},
		{"ETH|swap": -0.0002},
		{"ETH|swap": 0.0004},
		{"ETH|swap": 0.0002},
	}

	// 独立于持仓簿费用/滑点/资金费的纯价差盈亏累计，用来打破恒等式同义反复，锁住资金费符号与滑点累计。
	rawPricePnL := 0.0
	expectedFundingPaid := 0.0
	expectedSlippage := 0.0
	for i := range pricesSeq {
		for key, pos := range pb.Positions {
			if px, ok := pricesSeq[i][key]; ok && px > 0 {
				rawPricePnL += pos.Quantity * (px - pos.LastPrice)
			}
		}
		out := pb.Step(position.Step{Prices: pricesSeq[i], Targets: targetsSeq[i], OK: true, Funding: fundingSeq[i]})
		expectedFundingPaid += out.Funding
		expectedSlippage += out.Traded * pb.SlippageRate
		acc.Add(origin.Add(time.Duration(i+1)*time.Hour), true, "", out, pb.Holdings())
	}

	// 锁住成本与资金费累计（若 TotalFunding 反号或 TotalSlippage 翻倍，此处与下方独立毛 Margin 校验均会立即失败）。
	if expectedFundingPaid == 0 {
		t.Fatal("测试样例应产生非零资金费")
	}
	if diff := math.Abs(acc.metrics.TotalFunding - (-expectedFundingPaid)); diff >= 1e-12 {
		t.Fatalf("TotalFunding 符号或累计有误：got=%.12f want=%.12f", acc.metrics.TotalFunding, -expectedFundingPaid)
	}
	if diff := math.Abs(acc.metrics.TotalSlippage - expectedSlippage); diff >= 1e-12 {
		t.Fatalf("TotalSlippage 累计有误：got=%.12f want=%.12f", acc.metrics.TotalSlippage, expectedSlippage)
	}

	// 取整前：独立价差盈亏推出的毛 Margin 与 ComputeMargin 输出逐位一致（误差 < 1e-9）。
	rawMargin := perfmetrics.ComputeMargin(acc.metrics.InitialEquity, acc.metrics.FinalEquity, acc.metrics.TotalTraded, acc.metrics.TotalFee, acc.metrics.TotalSlippage, acc.metrics.TotalFunding)
	if rawMargin.GrossMarginBps == nil || rawMargin.NetMarginBps == nil {
		t.Fatalf("有成交回放应算出 Margin：%+v", rawMargin)
	}
	independentGrossBps := (rawPricePnL / acc.metrics.TotalTraded) * 10000
	if diff := math.Abs(*rawMargin.GrossMarginBps - independentGrossBps); diff >= 1e-9 {
		t.Fatalf("毛 Margin 与独立价差盈亏不一致：got=%.12f independent=%.12f diff=%g", *rawMargin.GrossMarginBps, independentGrossBps, diff)
	}
	reconstructed := *rawMargin.GrossMarginBps -
		(acc.metrics.TotalFee/acc.metrics.TotalTraded)*10000 -
		(acc.metrics.TotalSlippage/acc.metrics.TotalTraded)*10000 +
		(acc.metrics.TotalFunding/acc.metrics.TotalTraded)*10000
	if diff := math.Abs(*rawMargin.NetMarginBps - reconstructed); diff >= 1e-9 {
		t.Fatalf("未取整 Margin 恒等式误差过大：net=%.12f reconstructed=%.12f diff=%g", *rawMargin.NetMarginBps, reconstructed, diff)
	}

	// 汇总输出：保留总成交额、总费用、总滑点、总资金费与毛/净 Margin，且在 4 位 bps 取整容差内满足恒等式。
	m := acc.Finish()
	if m.TotalTraded <= 0 || m.TotalFee <= 0 || m.TotalSlippage <= 0 || m.GrossMarginBps == nil || m.NetMarginBps == nil {
		t.Fatalf("汇总应输出完整成本与 Margin 字段：%+v", m)
	}
	roundedReconstructed := *m.GrossMarginBps -
		(m.TotalFee/m.TotalTraded)*10000 -
		(m.TotalSlippage/m.TotalTraded)*10000 +
		(m.TotalFunding/m.TotalTraded)*10000
	assertNear(t, "net_margin_bps_identity", *m.NetMarginBps, roundedReconstructed, 2e-4)

	// 零成交回放：省略毛/净 Margin 与 Fitness。
	idle := NewAccumulatorForBar(1.0, "crypto_24x7", "1d", 24*time.Hour, false)
	for i := 1; i <= 10; i++ {
		idle.Add(origin.AddDate(0, 0, i), true, "", position.Outcome{EquityBefore: 1, EquityAfter: 1}, 0)
	}
	mi := idle.Finish()
	if mi.TotalTraded != 0 || mi.GrossMarginBps != nil || mi.NetMarginBps != nil || mi.Fitness != nil {
		t.Fatalf("零成交空仓应省略 Margin 与 Fitness：%+v", mi)
	}

	// 微小成交额（落在 (1e-9, 5e-9) 经 Round8 归零）应同步省略毛/净 Margin，不产生 total_traded=0 却带非空 Margin 的矛盾。
	tinyTraded := NewAccumulatorForBar(1.0, "crypto_24x7", "1h", time.Hour, false)
	tinyTraded.Add(origin.Add(time.Hour), true, "", position.Outcome{EquityBefore: 1.0, EquityAfter: 1.0 + 1e-10, Traded: 2e-9}, 1)
	mt := tinyTraded.Finish()
	if mt.TotalTraded != 0 || mt.GrossMarginBps != nil || mt.NetMarginBps != nil {
		t.Fatalf("total_traded 修约归零时应同步省略 Margin：%+v", mt)
	}

	// 零盈亏但有成交：JSON 应显式保留 gross_margin_bps=0 与 net_margin_bps=0，且 total_slippage=0 被省略。
	zeroPnL := NewAccumulatorForBar(1.0, "crypto_24x7", "1h", time.Hour, false)
	zeroPnL.Add(origin.Add(time.Hour), true, "", position.Outcome{EquityBefore: 1.0, EquityAfter: 1.0, Traded: 0.5}, 1)
	mz := zeroPnL.Finish()
	rawJSON, err := json.Marshal(mz)
	if err != nil {
		t.Fatalf("序列化失败：%v", err)
	}
	if !strings.Contains(string(rawJSON), `"gross_margin_bps":0`) || !strings.Contains(string(rawJSON), `"net_margin_bps":0`) || strings.Contains(string(rawJSON), `"total_slippage"`) {
		t.Fatalf("零盈亏有成交 JSON 编码不符合预期：%s", rawJSON)
	}
}

// 日频重采样、日频 Sharpe 与参考 Fitness（线性年化口径）：验证 1d 等价性、1h/1h@15m UTC 归日、杠杆缩放不变性、
// skipped/空仓/A 股 5m 天数折算、美股夏令时与港股半日市、1w/1mo 省略、极低敞口省略与日内/日线爆仓截断。
func TestDailySharpeAndBrainFitness(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	// 1. A 股 1d：日频 Sharpe 与逐 bar Sharpe 严格相等，且线性年化 Fitness 精确匹配手算值。
	dailyRets := []float64{0.015, -0.008, 0.022, 0.005, -0.012, 0.018, 0.009, -0.004, 0.011, 0.007}
	aDaily := NewAccumulatorForBar(1.0, "cn_stock", "1d", 24*time.Hour, false)
	eq := 1.0
	for i, r := range dailyRets {
		eq *= 1 + r
		barEnd := time.Date(2026, 9, 1+i, 15, 0, 0, 0, shanghai).UTC()
		aDaily.Add(barEnd, true, "", position.Outcome{
			EquityAfter: eq,
			SpotValue:   eq,
			Turnover:    0.10,
			Traded:      0.20 * eq,
		}, 1)
	}
	ma := aDaily.Finish()
	if ma.SharpeRatio == nil || ma.DailySharpeRatio == nil || ma.DailyAnnualizedVolatility == nil || ma.Fitness == nil {
		t.Fatalf("A 股 1d 应输出完整日频指标与 Fitness：%+v", ma)
	}
	if *ma.DailySharpeRatio != *ma.SharpeRatio {
		t.Fatalf("日线回放 DailySharpe(%v) 应等于 Sharpe(%v)", *ma.DailySharpeRatio, *ma.SharpeRatio)
	}
	if *ma.DailyAnnualizedVolatility != *ma.AnnualizedVolatility {
		t.Fatalf("日线回放 DailyVol(%v) 应等于 Vol(%v)", *ma.DailyAnnualizedVolatility, *ma.AnnualizedVolatility)
	}
	aDailyStats := perfmetrics.ComputeReturnStats(dailyRets, 244)
	wantAFit := perfmetrics.BrainFitness(*aDailyStats.SharpeRatio, aDailyStats.MeanReturn*244, 0.10, 1.0)
	assertNear(t, "cn_stock_1d_fitness", *ma.Fitness, Round4(*wantAFit), 1e-6)

	// 2. 加密常规 1h 与偏移 1h@15m：23:00~00:00 与 23:15~00:15 均归属开盘 UTC 日；日频 Sharpe 与线性年化 Fitness 逐位一致。
	dayEndEquities := []float64{1.02, 1.01, 1.04, 1.03, 1.06, 1.05, 1.08, 1.07}
	for _, tc := range []struct {
		name   string
		bar    string
		offset time.Duration
	}{
		{"crypto_1h", "1h", 0},
		{"crypto_1h_offset_15m", "1h@15m", 15 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc := NewAccumulatorForBar(1.0, "crypto_24x7", tc.bar, time.Hour, false)
			start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).Add(tc.offset)
			curEq := 1.0
			for day, targetEq := range dayEndEquities {
				for h := 0; h < 24; h++ {
					stepTarget := curEq + (targetEq-curEq)*float64(h+1)/24.0
					barEnd := start.Add(time.Duration(day*24+h+1) * time.Hour)
					acc.Add(barEnd, true, "", position.Outcome{
						EquityAfter:    stepTarget,
						SwapGrossValue: 2.0 * stepTarget, // 2x 总敞口
						Turnover:       0.01,             // 日单边换手 0.24
						Traded:         0.02 * stepTarget,
					}, 2)
				}
				curEq = targetEq
			}
			m := acc.Finish()
			if m.DailySharpeRatio == nil || m.DailyAnnualizedVolatility == nil || m.Fitness == nil {
				t.Fatalf("%s 应输出日频指标与 Fitness：%+v", tc.name, m)
			}
			pts := make([]perfmetrics.Point, len(dayEndEquities))
			for i, v := range dayEndEquities {
				pts[i] = perfmetrics.Point{Time: start.AddDate(0, 0, i+1), Value: v}
			}
			wantDaily := perfmetrics.ComputeReturnStats(perfmetrics.DailyReturnsFromInitial(1.0, pts), 365)
			assertNear(t, tc.name+"_daily_sharpe", *m.DailySharpeRatio, Round4(*wantDaily.SharpeRatio), 1e-6)
			assertNear(t, tc.name+"_daily_vol", *m.DailyAnnualizedVolatility, Round4(*wantDaily.AnnualizedVolatility), 1e-6)
			wantFit := perfmetrics.BrainFitness(*wantDaily.SharpeRatio, wantDaily.MeanReturn*365, 0.24, 2.0)
			assertNear(t, tc.name+"_fitness", *m.Fitness, Round4(*wantFit), 1e-6)
		})
	}

	// 3. 经由 accumulator 的端到端杠杆缩放不变性（线性年化口径）：日收益、总敞口、换手同乘 2 倍，无论高于还是低于 12.5% 下限，Fitness 均不变。
	for _, baseTO := range []float64{0.10, 0.02} {
		runScaled := func(scale float64) Metrics {
			acc := NewAccumulatorForBar(1.0, "cn_stock", "1d", 24*time.Hour, false)
			cur := 1.0
			for i, r := range dailyRets {
				cur *= 1 + r*scale
				barEnd := time.Date(2026, 9, 1+i, 15, 0, 0, 0, shanghai).UTC()
				acc.Add(barEnd, true, "", position.Outcome{
					EquityAfter:    cur,
					SwapGrossValue: scale * cur,
					Turnover:       baseTO * scale,
					Traded:         2 * baseTO * scale * cur,
				}, 2)
			}
			return acc.Finish()
		}
		m1x, m2x := runScaled(1.0), runScaled(2.0)
		if m1x.Fitness == nil || m2x.Fitness == nil || m1x.DailySharpeRatio == nil || m2x.DailySharpeRatio == nil {
			t.Fatalf("杠杆不变性测试应输出完整指标：1x=%+v 2x=%+v", m1x, m2x)
		}
		assertNear(t, "leverage_invariance_daily_sharpe", *m1x.DailySharpeRatio, *m2x.DailySharpeRatio, 1e-4)
		assertNear(t, "leverage_invariance_fitness", *m1x.Fitness, *m2x.Fitness, 1e-4)
	}

	// 4. 锁住天数折算与敞口/换手口径：含 skipped 期与空仓期的加密 1h，以及 A 股 5m（每日 48 根）。
	t.Run("skipped_and_cash_bars_fitness", func(t *testing.T) {
		acc := NewAccumulatorForBar(1.0, "crypto_24x7", "1h", time.Hour, false)
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		curEq := 1.0
		// 8 天 × 24 根 = 192 根：每天前 6 根 skipped（仍持 2x 敞口、换手 0），中间 6 根空仓（ok、敞口 0、换手 0），后 12 根 ok（持 2x 敞口、每根换手 0.02）。
		for day, targetEq := range dayEndEquities {
			for h := 0; h < 24; h++ {
				barEnd := start.Add(time.Duration(day*24+h+1) * time.Hour)
				stepEq := curEq + (targetEq-curEq)*float64(h+1)/24.0
				switch {
				case h < 6:
					acc.Add(barEnd, false, "no_data", position.Outcome{EquityAfter: stepEq, SwapGrossValue: 2.0 * stepEq}, 2)
				case h < 12:
					acc.Add(barEnd, true, "", position.Outcome{EquityAfter: stepEq}, 0)
				default:
					acc.Add(barEnd, true, "", position.Outcome{EquityAfter: stepEq, SwapGrossValue: 2.0 * stepEq, Turnover: 0.02, Traded: 0.04 * stepEq}, 2)
				}
			}
			curEq = targetEq
		}
		m := acc.Finish()
		if m.DailySharpeRatio == nil || m.Fitness == nil {
			t.Fatalf("含 skipped 与空仓期的 1h 回放应输出日频 Sharpe 与 Fitness：%+v", m)
		}
		// 每天平均敞口 = (6*2 + 6*0 + 12*2) / 24 = 1.5；每天总换手 = 12 * 0.02 = 0.24（按总根数 192/24=8 天折算，而非 ok_bars）。
		pts := make([]perfmetrics.Point, len(dayEndEquities))
		for i, v := range dayEndEquities {
			pts[i] = perfmetrics.Point{Time: start.AddDate(0, 0, i+1), Value: v}
		}
		wantDaily := perfmetrics.ComputeReturnStats(perfmetrics.DailyReturnsFromInitial(1.0, pts), 365)
		wantFit := perfmetrics.BrainFitness(*wantDaily.SharpeRatio, wantDaily.MeanReturn*365, 0.24, 1.5)
		assertNear(t, "skipped_cash_fitness", *m.Fitness, Round4(*wantFit), 1e-6)
	})

	t.Run("cn_stock_5m_48_bars_per_day", func(t *testing.T) {
		acc := NewAccumulatorForBar(1.0, "cn_stock", "5m", 5*time.Minute, false)
		// 6 个交易日 × 48 根/日 = 288 根（>= minBars 240）。
		tradingDays := []int{1, 2, 3, 4, 7, 8}
		dayTargets := []float64{1.01, 1.005, 1.025, 1.02, 1.038, 1.045}
		cur := 1.0
		for dIdx, day := range tradingDays {
			morningStart := time.Date(2026, 9, day, 9, 35, 0, 0, shanghai)
			afternoonStart := time.Date(2026, 9, day, 13, 5, 0, 0, shanghai)
			target := dayTargets[dIdx]
			for b := 0; b < 48; b++ {
				var barEnd time.Time
				if b < 24 {
					barEnd = morningStart.Add(time.Duration(b) * 5 * time.Minute).UTC()
				} else {
					barEnd = afternoonStart.Add(time.Duration(b-24) * 5 * time.Minute).UTC()
				}
				stepEq := cur + (target-cur)*float64(b+1)/48.0
				acc.Add(barEnd, true, "", position.Outcome{
					EquityAfter: stepEq,
					SpotValue:   stepEq,
					Turnover:    0.005, // 48 * 0.005 = 0.24 / 交易日
					Traded:      0.01 * stepEq,
				}, 1)
			}
			cur = target
		}
		m := acc.Finish()
		if m.DailySharpeRatio == nil || m.Fitness == nil {
			t.Fatalf("A 股 5m 6 个交易日应输出日频 Sharpe 与 Fitness：%+v", m)
		}
		pts := make([]perfmetrics.Point, len(dayTargets))
		for i, v := range dayTargets {
			pts[i] = perfmetrics.Point{Time: time.Date(2026, 9, tradingDays[i], 15, 0, 0, 0, shanghai).UTC(), Value: v}
		}
		wantDaily := perfmetrics.ComputeReturnStats(perfmetrics.DailyReturnsFromInitial(1.0, pts), 244)
		wantFit := perfmetrics.BrainFitness(*wantDaily.SharpeRatio, wantDaily.MeanReturn*244, 0.24, 1.0)
		assertNear(t, "cn_stock_5m_daily_sharpe", *m.DailySharpeRatio, Round4(*wantDaily.SharpeRatio), 1e-6)
		assertNear(t, "cn_stock_5m_fitness", *m.Fitness, Round4(*wantFit), 1e-6)
	})

	// 5. 美股夏令时切换（2026-03-08 切换 EDT）与港股半日市：按市场当地交易日归组，点数与交易日数一致。
	t.Run("us_stock_dst_and_hk_half_day", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		usAcc := NewAccumulatorForBar(1.0, "us_stock", "1d", 24*time.Hour, false)
		usDates := []int{4, 5, 6, 9, 10, 11} // 跨越 2026-03-08 美国夏令时切换
		usEq := 1.0
		for i, day := range usDates {
			usEq *= 1 + dailyRets[i]
			// 16:00 纽约当地时间（冬令时 21:00Z，夏令时 20:00Z）均按纽约日期归组。
			barEnd := time.Date(2026, 3, day, 16, 0, 0, 0, ny).UTC()
			usAcc.Add(barEnd, true, "", position.Outcome{EquityAfter: usEq, SpotValue: usEq, Turnover: 0.1}, 1)
		}
		if usAcc.daily.Len() != len(usDates) {
			t.Fatalf("美股跨夏令时应归为 %d 个交易日，实际 %d", len(usDates), usAcc.daily.Len())
		}
		mus := usAcc.Finish()
		if mus.DailySharpeRatio == nil || *mus.DailySharpeRatio != *mus.SharpeRatio {
			t.Fatalf("美股日线跨夏令时 DailySharpe 应等于 Sharpe：%+v", mus)
		}

		hk, err := time.LoadLocation("Asia/Hong_Kong")
		if err != nil {
			t.Fatal(err)
		}
		hkAcc := NewAccumulatorForBar(1.0, "hk_stock", "5m", 5*time.Minute, false)
		// 模拟 1 个半日市（仅上午 30 根，收于 12:00 HKT）+ 5 个完整日（各 66 根，收于 16:00 HKT），共 360 根（>= minBars 330）。
		hkDays := []struct {
			day     int
			halfDay bool
			target  float64
		}{
			{24, true, 1.01}, {28, false, 1.005}, {29, false, 1.02}, {30, false, 1.018}, {31, false, 1.03}, {2, false, 1.035},
		}
		hkEq := 1.0
		for _, d := range hkDays {
			month := time.December
			year := 2026
			if d.day == 2 {
				month = time.January
				year = 2027
			}
			barsInDay := 66
			if d.halfDay {
				barsInDay = 30
			}
			for b := 0; b < barsInDay; b++ {
				var barEnd time.Time
				if b < 30 {
					barEnd = time.Date(year, month, d.day, 9, 35, 0, 0, hk).Add(time.Duration(b) * 5 * time.Minute).UTC()
				} else {
					barEnd = time.Date(year, month, d.day, 13, 5, 0, 0, hk).Add(time.Duration(b-30) * 5 * time.Minute).UTC()
				}
				stepEq := hkEq + (d.target-hkEq)*float64(b+1)/float64(barsInDay)
				hkAcc.Add(barEnd, true, "", position.Outcome{EquityAfter: stepEq, SpotValue: stepEq, Turnover: 0.002}, 1)
			}
			hkEq = d.target
		}
		if hkAcc.daily.Len() != len(hkDays) {
			t.Fatalf("港股含半日市应归为 %d 个交易日，实际 %d", len(hkDays), hkAcc.daily.Len())
		}
		mhk := hkAcc.Finish()
		if mhk.DailySharpeRatio == nil || mhk.Fitness == nil {
			t.Fatalf("港股 5m 含半日市 6 日应输出日频 Sharpe 与 Fitness：%+v", mhk)
		}
	})

	// 6. 粗周期（1w、1mo，周期大于 1 天）：省略日频指标与 Fitness，不错误按 365 升采样年化。
	for _, tc := range []struct {
		bar string
		dur time.Duration
	}{
		{"1w", 7 * 24 * time.Hour},
		{"1mo", 30 * 24 * time.Hour},
	} {
		accCoarse := NewAccumulatorForBar(1.0, "crypto_24x7", tc.bar, tc.dur, false)
		eqC := 1.0
		for i := 1; i <= 6; i++ {
			eqC *= 1 + dailyRets[i-1]
			accCoarse.Add(origin.Add(time.Duration(i)*tc.dur), true, "", position.Outcome{EquityAfter: eqC, SpotValue: eqC, Turnover: 0.1, Traded: 0.2 * eqC}, 1)
		}
		mc := accCoarse.Finish()
		if mc.SharpeRatio == nil {
			t.Fatalf("%s 仍应输出逐 bar Sharpe：%+v", tc.bar, mc)
		}
		if mc.DailySharpeRatio != nil || mc.DailyAnnualizedVolatility != nil || mc.Fitness != nil {
			t.Fatalf("周期大于 1 天（%s）应省略日频指标与 Fitness：%+v", tc.bar, mc)
		}
	}

	// 7. 极低总敞口（< 1%）：有日频 Sharpe，但省略参考 Fitness。
	lowExp := NewAccumulatorForBar(1.0, "cn_stock", "1d", 24*time.Hour, false)
	eqL := 1.0
	for i, r := range dailyRets {
		eqL *= 1 + r*0.001
		barEnd := time.Date(2026, 9, 1+i, 15, 0, 0, 0, shanghai).UTC()
		lowExp.Add(barEnd, true, "", position.Outcome{EquityAfter: eqL, SpotValue: 0.002 * eqL, Turnover: 0.001, Traded: 0.002 * eqL}, 1)
	}
	ml := lowExp.Finish()
	if ml.DailySharpeRatio == nil || ml.Fitness != nil {
		t.Fatalf("平均总敞口低于 1%% 应有日频 Sharpe 且省略 Fitness：%+v", ml)
	}

	// 8. 爆仓冻结日频采样器（日线与日内 1h 中途爆仓）：省略 DailySharpe 与 Fitness，且日频波动不被后续零收益稀释。
	bankrupt := NewAccumulatorForBar(1.0, "cn_stock", "1d", 24*time.Hour, false)
	seq := []struct {
		eq float64
		bp bool
	}{{1.05, false}, {1.08, false}, {0.9, false}, {0.5, false}, {0.0, true}, {0.0, false}, {0.0, false}}
	for i, s := range seq {
		barEnd := time.Date(2026, 9, 1+i, 15, 0, 0, 0, shanghai).UTC()
		bankrupt.Add(barEnd, true, "", position.Outcome{EquityAfter: s.eq, SpotValue: s.eq, Bankrupt: s.bp}, 1)
	}
	mb := bankrupt.Finish()
	if mb.DailySharpeRatio != nil || mb.Fitness != nil {
		t.Fatalf("爆仓应省略 DailySharpe 与 Fitness：%+v", mb)
	}
	if mb.DailyAnnualizedVolatility == nil || *mb.DailyAnnualizedVolatility != *mb.AnnualizedVolatility {
		t.Fatalf("爆仓前日线日频波动应与逐 bar 波动一致且不被后续 0 污染：%+v", mb)
	}

	// 日内 1h 在第 7 天正午爆仓，之后追加 10 天空仓零权益，日频波动与截断处停止的回放完全一致。
	bpShort := NewAccumulatorForBar(1.0, "crypto_24x7", "1h", time.Hour, false)
	bpLong := NewAccumulatorForBar(1.0, "crypto_24x7", "1h", time.Hour, false)
	bpStart := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for h := 0; h < 7*24+12; h++ {
		barEnd := bpStart.Add(time.Duration(h+1) * time.Hour)
		isLast := h == 7*24+11
		eqVal := 1.0 + 0.02*math.Sin(float64(h)/10.0)
		if isLast {
			eqVal = 0
		}
		out := position.Outcome{EquityAfter: eqVal, SpotValue: eqVal, Bankrupt: isLast}
		bpShort.Add(barEnd, true, "", out, 1)
		bpLong.Add(barEnd, true, "", out, 1)
	}
	for h := 7*24 + 12; h < 17*24; h++ {
		barEnd := bpStart.Add(time.Duration(h+1) * time.Hour)
		bpLong.Add(barEnd, true, "", position.Outcome{EquityAfter: 0}, 0)
	}
	ms1h, ml1h := bpShort.Finish(), bpLong.Finish()
	if ms1h.DailyAnnualizedVolatility == nil || ml1h.DailyAnnualizedVolatility == nil {
		t.Fatalf("日内爆仓前样本足够时应给出日频波动：short=%+v long=%+v", ms1h, ml1h)
	}
	if *ms1h.DailyAnnualizedVolatility != *ml1h.DailyAnnualizedVolatility {
		t.Fatalf("日内爆仓后零收益污染了日频波动：short=%v long=%v", *ms1h.DailyAnnualizedVolatility, *ml1h.DailyAnnualizedVolatility)
	}
	if ml1h.DailySharpeRatio != nil || ml1h.Fitness != nil {
		t.Fatalf("日内爆仓应省略日频 Sharpe 与 Fitness：%+v", ml1h)
	}
}
