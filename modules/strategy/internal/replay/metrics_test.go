package replay

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/ledger"
)

func assertNear(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %.6f，期望 %.6f（容差 %.6f）", label, got, want, tol)
	}
}

// 年化只在区间不短于一周且结果有限时给出，否则省略并在局限中说明。
func TestAnnualizedReturnRequiresAWeekAndFiniteValue(t *testing.T) {
	short := newAccumulator(1, periodsPerYear("", "1h", time.Hour), minAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 10; bar++ {
		short.add(origin.Add(time.Duration(bar)*time.Hour), true, "", ledger.Outcome{EquityAfter: 1.5}, 1)
	}
	metrics := short.finish()
	if metrics.AnnualizedReturn != nil || !strings.Contains(strings.Join(metrics.Limitations, "；"), "不给出年化") {
		t.Fatalf("不足一周不应年化：%+v", metrics)
	}
	if metrics.AnnualizedVolatility != nil || metrics.SharpeRatio != nil || metrics.SortinoRatio != nil || metrics.CalmarRatio != nil {
		t.Fatalf("不足一周应省略波动率/Sharpe/Sortino/Calmar：%+v", metrics)
	}
	if _, err := json.Marshal(metrics); err != nil {
		t.Fatalf("指标应能编码：%v", err)
	}
	overflow := newAccumulator(1, periodsPerYear("", "1h", time.Hour), minAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 200; bar++ {
		overflow.add(origin.Add(time.Duration(bar)*time.Hour), true, "", ledger.Outcome{EquityAfter: 1e10}, 1)
	}
	if metrics := overflow.finish(); metrics.AnnualizedReturn != nil {
		t.Fatalf("溢出的年化应省略：%v", *metrics.AnnualizedReturn)
	}
	normal := newAccumulator(1, periodsPerYear("", "1h", time.Hour), minAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 200; bar++ {
		normal.add(origin.Add(time.Duration(bar)*time.Hour), true, "", ledger.Outcome{EquityAfter: 1.01}, 1)
	}
	if metrics := normal.finish(); metrics.AnnualizedReturn == nil || *metrics.AnnualizedReturn <= 0 {
		t.Fatalf("区间足够长时应给出年化：%+v", metrics)
	}
}

// 恰好一周（168 根 1h）给出年化；期末权益不为正时说明原因。
func TestAnnualizedBoundaryAndReasons(t *testing.T) {
	week := newAccumulator(1, periodsPerYear("", "1h", time.Hour), minAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 168; bar++ {
		week.add(origin.Add(time.Duration(bar)*time.Hour), true, "", ledger.Outcome{EquityAfter: 1.01}, 1)
	}
	if metrics := week.finish(); metrics.AnnualizedReturn == nil {
		t.Fatalf("恰好一周应给出年化：%+v", metrics)
	}
	ruined := newAccumulator(1, periodsPerYear("", "1h", time.Hour), minAnnualizedBars("", "1h", time.Hour))
	for bar := 0; bar < 200; bar++ {
		ruined.add(origin.Add(time.Duration(bar)*time.Hour), true, "", ledger.Outcome{EquityAfter: 0}, 0)
	}
	if metrics := ruined.finish(); metrics.AnnualizedReturn != nil || metrics.SharpeRatio != nil || metrics.SortinoRatio != nil || !strings.Contains(strings.Join(metrics.Limitations, "；"), "期末权益不为正") {
		t.Fatalf("权益归零应说明原因并省略 Sharpe/Sortino：%+v", metrics)
	}
	raw, err := json.Marshal(newAccumulator(1, 0, minAnnualizedBars("", "1h", time.Hour)).finish())
	if err != nil || strings.Contains(string(raw), "first_bar_end") {
		t.Fatalf("没有周期时不应输出零值时间：%s err=%v", raw, err)
	}
}

// 正常序列精确核对年化波动率、夏普、索提诺、卡玛、周期胜率、盈亏比及最大回撤恢复区间。
func TestRiskAdjustedMetricsAndDrawdownRecovery(t *testing.T) {
	// A 股日线：minBars = 5，periodsPerYear = 244。
	returns := []float64{0.02, -0.01, 0.03, 0.0, -0.02, 0.04, 0.01, -0.01, 0.02, 0.01}
	acc := newAccumulator(1, periodsPerYear("cn_stock", "1d", 24*time.Hour), minAnnualizedBars("cn_stock", "1d", 24*time.Hour))
	equity := 1.0
	for i, r := range returns {
		equity *= 1 + r
		acc.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: equity}, 1)
	}
	m := acc.finish()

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
	wantAnnVol := round4(s * scale)
	wantSharpe := round4((mean / s) * scale)
	wantSortino := round4((mean / downDev) * scale)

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
	assertNear(t, "bar_win_rate", *m.BarWinRate, round4(6.0/9.0), 1e-6)
	avgPos := (0.02 + 0.03 + 0.04 + 0.01 + 0.02 + 0.01) / 6.0
	avgNeg := (0.01 + 0.02 + 0.01) / 3.0
	assertNear(t, "bar_payoff_ratio", *m.BarPayoffRatio, round4(avgPos/avgNeg), 1e-6)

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
	wantCalmar := round4((math.Pow(equity, 244.0/10.0) - 1) / 0.02)
	assertNear(t, "calmar_ratio", *m.CalmarRatio, wantCalmar, 1e-6)
}

// 零亏损期 Sortino 与 PayoffRatio 省略不报 Inf；零回撤 Calmar 与回撤时间戳省略；无波动常收益 Sharpe 省略。
func TestZeroLossAndZeroVolatilityOmitInvalidRatios(t *testing.T) {
	// 有波动但零亏损期：Sharpe 有值，Sortino / Calmar / PayoffRatio 省略。
	posOnly := newAccumulator(1, 244, 5)
	equity := 1.0
	for i, r := range []float64{0.01, 0.02, 0.005, 0.03, 0.015, 0.025} {
		equity *= 1 + r
		posOnly.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: equity}, 1)
	}
	m := posOnly.finish()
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
	flat := newAccumulator(1, 244, 5)
	for i := 0; i < 6; i++ {
		flat.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: 1}, 0)
	}
	mf := flat.finish()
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
	constant := newAccumulator(1, 244, 5)
	eq := 1.0
	for i := 0; i < 10; i++ {
		eq *= 1.01
		constant.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: eq}, 1)
	}
	mc := constant.finish()
	if mc.SharpeRatio != nil {
		t.Fatalf("常收益率序列不应产出畸高 Sharpe：%v", *mc.SharpeRatio)
	}
}

// 爆仓截断后，后续各期空仓零收益不再污染波动率与正负期统计，且 Sharpe/Sortino 省略；未恢复回撤省略恢复时间与期数。
func TestBankruptFreezesReturnSamplesAndUnrecoveredDrawdown(t *testing.T) {
	short := newAccumulator(1, 244, 5)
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
		short.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: step.equity, Bankrupt: step.bankrupt}, 1)
	}
	// 再追加 50 期爆仓后的空仓（权益停在 0）。
	long := newAccumulator(1, 244, 5)
	for i, step := range seq {
		long.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: step.equity, Bankrupt: step.bankrupt}, 1)
	}
	for i := len(seq); i < len(seq)+50; i++ {
		long.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: 0}, 0)
	}

	ms, ml := short.finish(), long.finish()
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
	firstDrop := newAccumulator(1, 244, 5)
	firstDrop.add(origin, true, "", ledger.Outcome{EquityAfter: 0.9}, 1)
	firstDrop.add(origin.AddDate(0, 0, 1), true, "", ledger.Outcome{EquityAfter: 0.95}, 1)
	firstDrop.add(origin.AddDate(0, 0, 2), true, "", ledger.Outcome{EquityAfter: 1 - 5e-13}, 1)
	m1 := firstDrop.finish()
	if !m1.MaxDrawdownPeakAt.IsZero() || !m1.MaxDrawdownTroughAt.Equal(origin) || m1.MaxDrawdownBars != 1 {
		t.Fatalf("首根跌破初始权益应省略 peak_at 且 trough=origin, bars=1：%+v", m1)
	}
	if !m1.MaxDrawdownRecoveredAt.Equal(origin.AddDate(0, 0, 2)) || m1.MaxDrawdownRecoveryBars == nil || *m1.MaxDrawdownRecoveryBars != 2 {
		t.Fatalf("1-ULP 容差内回到峰值应判为已恢复：%+v", m1)
	}

	// 2. 调仓扣费导致 EquityAfter <= 0（未置 Bankrupt 标志），后续各期零权益不喂入假 0 样本。
	ruinNoFlagShort := newAccumulator(1, 244, 5)
	ruinNoFlagLong := newAccumulator(1, 244, 5)
	baseEq := []float64{1.05, 0.95, 0.8, 0.5, 0.0}
	for i, eq := range baseEq {
		ruinNoFlagShort.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: eq}, 1)
		ruinNoFlagLong.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: eq}, 1)
	}
	for i := len(baseEq); i < len(baseEq)+20; i++ {
		ruinNoFlagLong.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: 0}, 0)
	}
	ms, ml := ruinNoFlagShort.finish(), ruinNoFlagLong.finish()
	if ms.AnnualizedVolatility == nil || ml.AnnualizedVolatility == nil || *ms.AnnualizedVolatility != *ml.AnnualizedVolatility {
		t.Fatalf("非 Bankrupt 归零后不应喂入后续零样本：short=%+v long=%+v", ms, ml)
	}
	if ms.FlatBars != ml.FlatBars || ms.NegativeBars != ml.NegativeBars {
		t.Fatalf("非 Bankrupt 归零后正负平期数不应变化：short=(%d,%d) long=(%d,%d)", ms.NegativeBars, ms.FlatBars, ml.NegativeBars, ml.FlatBars)
	}

	// 3. 全负收益：BarWinRate == 0, BarPayoffRatio == 0。
	allNeg := newAccumulator(1, 244, 5)
	eq := 1.0
	for i := 0; i < 6; i++ {
		eq *= 0.99
		allNeg.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: eq}, 1)
	}
	mn := allNeg.finish()
	if mn.BarWinRate == nil || *mn.BarWinRate != 0 || mn.BarPayoffRatio == nil || *mn.BarPayoffRatio != 0 {
		t.Fatalf("全负收益胜率与盈亏比应为 0：%+v", mn)
	}

	// 4. 微小回撤（0.001%）经 round4 归零后，不输出巨额 Calmar 或残余回撤区间。
	tinyDD := newAccumulator(1, 244, 5)
	for i, v := range []float64{1.01, 1.02, 1.01999, 1.03, 1.04, 1.05} {
		tinyDD.add(origin.AddDate(0, 0, i), true, "", ledger.Outcome{EquityAfter: v}, 1)
	}
	mt := tinyDD.finish()
	if mt.MaxDrawdown != 0 || mt.CalmarRatio != nil || !mt.MaxDrawdownTroughAt.IsZero() || mt.MaxDrawdownBars != 0 {
		t.Fatalf("微小回撤修约归零后应清空 Calmar 与回撤区间：%+v", mt)
	}
}

// TestRefactorParityWithLegacyMetrics 验证回放改用 packages/perfmetrics 后，全量指标与重构前逻辑完全一致。
func TestRefactorParityWithLegacyMetrics(t *testing.T) {
	type step struct {
		ok       bool
		reason   string
		outcome  ledger.Outcome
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
		return m.rounded()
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
			acc := newAccumulator(tc.initial, tc.periodsPerYr, tc.minBars)
			for i, eq := range tc.equities {
				st := step{
					ok:       i%4 != 3,
					reason:   "skip_test",
					outcome:  ledger.Outcome{EquityAfter: eq, Turnover: 0.15, Fee: 0.5, Bankrupt: i == tc.bankruptAt},
					holdings: 3,
				}
				steps[i] = st
				acc.add(origin.Add(time.Duration(i)*time.Hour), st.ok, st.reason, st.outcome, st.holdings)
			}
			got := acc.finish()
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
