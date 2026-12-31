package pool

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
)

// pricePathFromReturns 从初值 100 按给定的逐期简单收益率序列构造价格序列（长度 len(rets)+1）。
func pricePathFromReturns(rets []float64) []float64 {
	prices := make([]float64, len(rets)+1)
	prices[0] = 100
	for i, r := range rets {
		prices[i+1] = prices[i] * (1 + r)
	}
	return prices
}

func sampleStd(vals []float64) float64 {
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	avg := sum / float64(len(vals))
	ss := 0.0
	for _, v := range vals {
		d := v - avg
		ss += d * d
	}
	return math.Sqrt(ss / float64(len(vals)-1))
}

func TestInvVolExactHalfRatioWhenVolIsDouble(t *testing.T) {
	t.Parallel()
	// window=10：成员 A 逐期收益交替 +2%/-2%，成员 B 逐期收益交替 +1%/-1%。
	// 两者均在无 cap、vol_floor=0.001 未触发的条件下运行，A 的波动率精确为 B 的 2 倍，因此 A 的比例精确为 B 的 1/2。
	const window = 10
	retsA := make([]float64, window+2)
	retsB := make([]float64, window+2)
	for i := range retsA {
		if i%2 == 0 {
			retsA[i], retsB[i] = 0.02, 0.01
		} else {
			retsA[i], retsB[i] = -0.02, -0.01
		}
	}
	pxA := pricePathFromReturns(retsA)
	pxB := pricePathFromReturns(retsB)
	bars := make([]bar, len(pxA))
	for i := range bars {
		bars[i] = bar{
			prices: map[string]float64{spotX: pxA[i], spotY: pxB[i]},
			members: []MemberResult{
				pass("a", map[string]string{spotX: "1"}),
				pass("b", map[string]string{spotY: "1"}),
			},
		}
	}

	cfg := poolConfig(t, `  allocation:
    method: inv_vol
    inv_vol:
      window: 10
      total: 0.9
      vol_floor: 0.001
`, "")
	decisions, _ := run(t, cfg, bars)

	// 前 window+1（11）期：截至上一期末净值序列长度依次为 0..10，不足 window+1（11），均回退等权分摊 total=0.9 → 各 0.45，不记 volatility。
	for i := 0; i <= window; i++ {
		requireMap(t, "预热期等权", ratios(decisions[i]), map[string]string{"a": "0.45", "b": "0.45"})
		for _, m := range decisions[i].Summary.Pool.Members {
			if m.Volatility != nil {
				t.Fatalf("第 %d 期（预热期）成员 %s 不应记录 volatility：%v", i+1, m.ID, *m.Volatility)
			}
		}
	}

	// 第 window+2（12）期：截至上一期末已有 11 个净值（10 个收益率），首次按逆波动率分配：
	// A 波动率为 B 的 2 倍，total=0.9 → A 精确 0.3，B 精确 0.6。
	dec := decisions[window+1]
	requireMap(t, "逆波动率精确 1:2 比例", ratios(dec), map[string]string{"a": "0.3", "b": "0.6"})
	if dec.Summary.Pool.Method != dsl.AllocationInvVol {
		t.Fatalf("摘要 method = %q，期望 %q", dec.Summary.Pool.Method, dsl.AllocationInvVol)
	}
	wantVolA := sampleStd(retsA[:window])
	wantVolB := sampleStd(retsB[:window])
	mA, mB := dec.Summary.Pool.Members[0], dec.Summary.Pool.Members[1]
	if mA.Volatility == nil || mB.Volatility == nil {
		t.Fatalf("正常期应记录滚动波动率：%+v %+v", mA, mB)
	}
	if math.Abs(*mA.Volatility-wantVolA) > 1e-8 || math.Abs(*mB.Volatility-wantVolB) > 1e-8 {
		t.Fatalf("滚动波动率不符：got=(%.10f, %.10f) want=(%.10f, %.10f)", *mA.Volatility, *mB.Volatility, wantVolA, wantVolB)
	}
	if mA.Base != "0.3" || mB.Base != "0.6" {
		t.Fatalf("基础比例应记录 inv_vol 目标比例：%+v %+v", mA, mB)
	}

	// 同样验证 total=1.0 时 2*w_A == w_B（18 位定点小数下 0.333333333333333333 与 0.666666666666666666 仍严格满足 1:2）
	cfgOne := poolConfig(t, `  allocation:
    method: inv_vol
    inv_vol: {window: 10, vol_floor: 0.001}
`, "")
	decOne, _ := run(t, cfgOne, bars)
	rOne := ratios(decOne[window+1])
	wA, wB := quant.Must(rOne["a"]), quant.Must(rOne["b"])
	if wA.Mul(quant.Must("2")).Cmp(wB) != 0 {
		t.Fatalf("total=1 时 A 的比例应精确为 B 的 1/2：a=%s b=%s", rOne["a"], rOne["b"])
	}
}

func TestInvVolNoLookaheadUsesOnlyPriorEquity(t *testing.T) {
	t.Parallel()
	retsA := []float64{0.02, -0.01, 0.03, -0.02, 0.01, -0.03, 0.02, -0.01, 0.025, -0.015}
	retsB := []float64{0.005, -0.005, 0.008, -0.004, 0.006, -0.007, 0.005, -0.003, 0.006, -0.004}
	pxA := pricePathFromReturns(retsA)
	pxB := pricePathFromReturns(retsB)
	bars := make([]bar, len(pxA))
	for i := range bars {
		bars[i] = bar{
			prices: map[string]float64{spotX: pxA[i], spotY: pxB[i]},
			members: []MemberResult{
				pass("a", map[string]string{spotX: "1"}),
				pass("b", map[string]string{spotY: "1"}),
			},
		}
	}
	cfg := poolConfig(t, "  allocation:\n    method: inv_vol\n    inv_vol: {window: 10, vol_floor: 0.001}\n", "")
	_, state := run(t, cfg, bars)

	// 下一根价格极端分叉，但本期比例与波动率必须逐位相同（零前视偏差）
	up, err := Step(cfg, state, Input{
		BarIndex: int64(len(bars) + 1),
		Prices:   map[string]float64{spotX: pxA[len(pxA)-1] * 5, spotY: pxB[len(pxB)-1] * 0.2},
		Members:  bars[len(bars)-1].members,
	})
	if err != nil {
		t.Fatal(err)
	}
	down, err := Step(cfg, state, Input{
		BarIndex: int64(len(bars) + 1),
		Prices:   map[string]float64{spotX: pxA[len(pxA)-1] * 0.2, spotY: pxB[len(pxB)-1] * 5},
		Members:  bars[len(bars)-1].members,
	})
	if err != nil {
		t.Fatal(err)
	}
	requireMap(t, "无前视比例一致", ratios(up), ratios(down))
	for i := range up.Summary.Pool.Members {
		ma, mb := up.Summary.Pool.Members[i], down.Summary.Pool.Members[i]
		if ma.Base != mb.Base || ma.Ratio != mb.Ratio || *ma.Volatility != *mb.Volatility {
			t.Fatalf("成员 %s 使用了当期价格：%+v vs %+v", ma.ID, ma, mb)
		}
	}
	if equities(up)["a"] == equities(down)["a"] {
		t.Fatal("本期末净值应随当期价格变化")
	}
}

func TestInvVolZeroVolFloorPreventsMonopolyAndNaN(t *testing.T) {
	t.Parallel()
	// 成员 a 全程空仓（σ_a = 0），成员 b 交替 ±2% 收益（σ_b > 0.005），vol_floor = 0.005。
	// a 触发 vol_floor，不会出现 NaN/Inf 也不会独占 100% 权重；JSON 摘要中 volatility 为 0 且被序列化。
	const window = 10
	retsB := make([]float64, window+1)
	for i := range retsB {
		if i%2 == 0 {
			retsB[i] = 0.02
		} else {
			retsB[i] = -0.02
		}
	}
	pxB := pricePathFromReturns(retsB)
	bars := make([]bar, len(pxB))
	for i := range bars {
		bars[i] = bar{
			prices: map[string]float64{spotX: 100, spotY: pxB[i]},
			members: []MemberResult{
				pass("a", map[string]string{}), // 全程空仓，净值恒为 1
				pass("b", map[string]string{spotY: "1"}),
			},
		}
	}
	cfg := poolConfig(t, `  allocation:
    method: inv_vol
    inv_vol:
      window: 10
      total: 1
      vol_floor: 0.005
`, "")
	decisions, _ := run(t, cfg, bars)
	dec := decisions[window+1]
	r := ratios(dec)
	wA, _ := strconv.ParseFloat(r["a"], 64)
	wB, _ := strconv.ParseFloat(r["b"], 64)
	if math.IsNaN(wA) || math.IsInf(wA, 0) || math.IsNaN(wB) || math.IsInf(wB, 0) {
		t.Fatalf("出现非有限权重：a=%v b=%v", wA, wB)
	}
	if wA >= 1.0 || wB <= 0 {
		t.Fatalf("零波动空仓成员不应独占 100%% 权重：a=%v b=%v", wA, wB)
	}
	sigmaB := sampleStd(retsB[:window])
	wantWA := (1 / 0.005) / (1/0.005 + 1/sigmaB)
	wantWB := (1 / sigmaB) / (1/0.005 + 1/sigmaB)
	if math.Abs(wA-wantWA) > 1e-10 || math.Abs(wB-wantWB) > 1e-10 {
		t.Fatalf("vol_floor 分配不符：got=(%.12f, %.12f) want=(%.12f, %.12f)", wA, wB, wantWA, wantWB)
	}
	// 验证 JSON 中 volatility=0 被明确输出（不因零值被忽略）
	mA := dec.Summary.Pool.Members[0]
	if mA.Volatility == nil || *mA.Volatility != 0 {
		t.Fatalf("全程空仓成员的 volatility 应为 0：%v", mA.Volatility)
	}
	rawJSON, err := json.Marshal(dec.Summary.Pool)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Members []map[string]any `json:"members"`
	}
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatal(err)
	}
	if v, ok := decoded.Members[0]["volatility"]; !ok || v.(float64) != 0 {
		t.Fatalf("JSON 摘要应包含 volatility=0：%s", string(rawJSON))
	}

	// 两个成员同时全程空仓时精确平分
	flatBars := make([]bar, window+2)
	for i := range flatBars {
		flatBars[i] = bar{
			prices:  map[string]float64{spotX: 100, spotY: 100},
			members: []MemberResult{pass("a", map[string]string{}), pass("b", map[string]string{})},
		}
	}
	flatDecs, _ := run(t, cfg, flatBars)
	requireMap(t, "双空仓精确平分", ratios(flatDecs[window+1]), map[string]string{"a": "0.5", "b": "0.5"})
}

func TestInvVolCapRedistributionAndBankruptMember(t *testing.T) {
	t.Parallel()
	// 3 成员：a 波动 0.5%（低波），b 波动 1%，c 波动 2%，total=1.0，cap=0.45。
	// 无 cap 原始权比 4:2:1 → a=4/7≈0.5714 > 0.45 封顶；剩余预算 0.55 按 b:c = 2:1 分 → b=1.1/3, c=0.55/3。
	const window = 10
	mkSeries := func(amp float64) []float64 {
		rets := make([]float64, window)
		for i := range rets {
			if i%2 == 0 {
				rets[i] = amp
			} else {
				rets[i] = -amp
			}
		}
		return pricePathFromReturns(rets)
	}
	spec := &dsl.PoolInvVol{
		Window:   window,
		Total:    quant.One(),
		VolFloor: quant.Must("0.001"),
		Cap:      quant.Must("0.45"),
		HasCap:   true,
	}
	series := map[string][]float64{
		"a": mkSeries(0.005),
		"b": mkSeries(0.01),
		"c": mkSeries(0.02),
	}
	got, vols := invVol(spec, []string{"a", "b", "c"}, series, map[string]bool{})
	if got["a"].String() != "0.45" {
		t.Fatalf("a 应被截断到 cap=0.45，实际 %s", got["a"].String())
	}
	wB, _ := strconv.ParseFloat(got["b"].String(), 64)
	wC, _ := strconv.ParseFloat(got["c"].String(), 64)
	if math.Abs(wB-0.55*2/3) > 1e-12 || math.Abs(wC-0.55/3) > 1e-12 {
		t.Fatalf("cap 超额重分配不符：b=%.12f c=%.12f", wB, wC)
	}
	if len(vols) != 3 {
		t.Fatalf("应记录全部 3 个成员波动率：%v", vols)
	}

	// 若 c 爆仓：剩余 a、b 均受 cap=0.45 限制（2*0.45 = 0.9 < 1.0），两者均封顶 0.45，c 为 0，多余 0.1 留现金。
	gotBankrupt, volsBankrupt := invVol(spec, []string{"a", "b", "c"}, series, map[string]bool{"c": true})
	if gotBankrupt["a"].String() != "0.45" || gotBankrupt["b"].String() != "0.45" || gotBankrupt["c"].String() != "0" {
		t.Fatalf("c 爆仓且剩余全员触发 cap 时结果不符：%v", gotBankrupt)
	}
	if _, hasC := volsBankrupt["c"]; hasC {
		t.Fatal("爆仓成员不应出现在 volatility 映射中")
	}

	// 预热期 c 已爆仓且等权超 cap（total/2=0.5 > 0.45）时，同样被 cap 截断到 0.45
	shortSeries := map[string][]float64{"a": {1, 1.01}, "b": {1, 1.02}, "c": {1, 0}}
	gotWarm, volsWarm := invVol(spec, []string{"a", "b", "c"}, shortSeries, map[string]bool{"c": true})
	if gotWarm["a"].String() != "0.45" || gotWarm["b"].String() != "0.45" || gotWarm["c"].String() != "0" || volsWarm != nil {
		t.Fatalf("预热期带爆仓+cap 等权回退不符：%v %v", gotWarm, volsWarm)
	}

	// 全员爆仓：全部比例为 0，不 panic
	gotAllDead, _ := invVol(spec, []string{"a", "b", "c"}, series, map[string]bool{"a": true, "b": true, "c": true})
	if gotAllDead["a"].String() != "0" || gotAllDead["b"].String() != "0" || gotAllDead["c"].String() != "0" {
		t.Fatalf("全员爆仓应全为 0：%v", gotAllDead)
	}

	// 含非法净值（0 / NaN）时安全回退等权且无 NaN
	badSeries := map[string][]float64{"a": append([]float64(nil), series["a"]...), "b": series["b"], "c": series["c"]}
	badSeries["a"][3] = math.NaN()
	gotBad, volsBad := invVol(spec, []string{"a", "b", "c"}, badSeries, map[string]bool{})
	if volsBad != nil || gotBad["a"].String() != gotBad["b"].String() || gotBad["b"].String() != gotBad["c"].String() {
		t.Fatalf("含 NaN 净值时应回退等权：%v %v", gotBad, volsBad)
	}
}

func TestInvVolBankruptInLedgerStepDropsImmediatelyDespiteStepLimit(t *testing.T) {
	t.Parallel()
	// 成员 swapper 做空永续爆仓，成员 a 正常：验证即使配置了 step: 0.1，爆仓成员下一根比例立即归 0（不受 step 限制）。
	cfg := poolConfig(t, `  allocation:
    method: inv_vol
    inv_vol: {window: 10, total: 1, vol_floor: 0.001}
  step: 0.1
`, "portfolio: {leverage: 2}\n", "a", "swapper")

	bars := []bar{
		// 第 1 期开仓：a 满仓 X（100），swapper 满仓做空永续 Z（100）
		{prices: map[string]float64{spotX: 100, swapZ: 100}, members: []MemberResult{
			pass("a", map[string]string{spotX: "1"}), pass("swapper", map[string]string{swapZ: "-1"}),
		}},
		// 第 2 期 Z 暴涨至 250（亏损 150%），swapper 模拟爆仓（权益 <= 0）
		{prices: map[string]float64{spotX: 101, swapZ: 250}, members: []MemberResult{
			pass("a", map[string]string{spotX: "1"}), pass("swapper", map[string]string{swapZ: "-1"}),
		}},
		// 第 3 期：swapper 比例立刻归 0（不受 step=0.1 制约），a 受 step=0.1 限制从 0.5 升至 0.6
		{prices: map[string]float64{spotX: 102, swapZ: 250}, members: []MemberResult{
			pass("a", map[string]string{spotX: "1"}), pass("swapper", map[string]string{swapZ: "-1"}),
		}},
	}
	decisions, _ := run(t, cfg, bars)
	if !decisions[1].Summary.Pool.Members[1].Bankrupt {
		t.Fatal("第 2 期 swapper 应爆仓")
	}
	requireMap(t, "爆仓下一根比例", ratios(decisions[2]), map[string]string{"a": "0.6", "swapper": "0"})
}

func TestInvVolWithStepTimingExposureAndGross(t *testing.T) {
	t.Parallel()
	// 单方向多头成员 long_a（波动 2%）与空头成员 short_b（波动 1%）：
	// 叠加 step: 0.1、timing: {window: 5}、exposure（净敞口 [-0.1, 0.1]）与 gross（[0.6, 0.9]）。
	const window = 10
	raw := `name: inv_vol_constrained
bar: 1h
strategy_pool:
  members:
    - {id: long_a, strategy: s_long}
    - {id: short_b, strategy: s_short}
  allocation:
    method: inv_vol
    inv_vol:
      window: 10
      total: 1.0
      vol_floor: 0.001
  timing: {window: 5}
  step: 0.1
  exposure:
    bands:
      - {min: -0.1, max: 0.1, adjust: reduce_larger}
  gross: {min: 0.6, max: 0.9}
  fees: {spot_bps: 0, swap_bps: 0}
portfolio: {leverage: 2}
`
	strategy, err := dsl.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	longStrat, err := dsl.Parse([]byte("name: sl\nmarket: {select: swap}\nrules:\n  - {id: r, type: rank, side: long, score: close, select: {top: 1}, weight: 1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	shortStrat, err := dsl.Parse([]byte("name: ss\nmarket: {select: swap}\nrules:\n  - {id: r, type: rank, side: short, score: close, select: {top: 1}, weight: 1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := NewConfig(strategy, dsl.SingleMarket(dsl.MarketSwap), map[string]dsl.Strategy{"long_a": longStrat, "short_b": shortStrat}, engine.PoolClock{})
	if err != nil {
		t.Fatal(err)
	}

	// 构造多空价格：long_a 做多 X（正漂移 + ±2% 波动，净值在均线之上 timing=1），
	// short_b 做空 Z（下跌漂移 + ±1% 波动，净值同样在均线之上 timing=1）。
	bars := make([]bar, window+3)
	pxX, pxZ := 100.0, 100.0
	for i := range bars {
		if i > 0 {
			rX := 0.025
			rZ := -0.012
			if i%2 == 0 {
				rX = -0.015
				rZ = 0.006
			}
			pxX *= 1 + rX
			pxZ *= 1 + rZ
		}
		bars[i] = bar{
			prices: map[string]float64{"X|swap": pxX, swapZ: pxZ},
			members: []MemberResult{
				pass("long_a", map[string]string{"X|swap": "1"}),
				pass("short_b", map[string]string{swapZ: "-1"}),
			},
		}
	}

	decisions, _ := run(t, cfg, bars)
	// 第 window+2（12）期首次进入 inv_vol：
	// 前一期预热等权 (0.5, 0.5)；本期 inv_vol 目标 base 偏向低波 short_b（约 0.34, 0.66），
	// 受 step=0.1 限制，ratio 变为 (0.4, 0.6)（变化恰好 <= 0.1）；
	// 净敞口 0.4 - 0.6 = -0.2 < -0.1 → exposure reduce_larger 把空头缩到 0.5（净敞口 -0.1）；
	// 总敞口 0.4 + 0.5 = 0.9 <= gross.max=0.9，未再缩放。
	dec := decisions[window+1]
	if dec.Summary.Pool.Members[0].Ratio != "0.4" || dec.Summary.Pool.Members[1].Ratio != "0.6" {
		t.Fatalf("step 限制后 ratio 不符：%+v", dec.Summary.Pool.Members)
	}
	if dec.Summary.Pool.Members[1].Composed != "0.5" {
		t.Fatalf("exposure 修正后 short_b 合成比例应为 0.5，实际 %q（adjustments=%+v）",
			dec.Summary.Pool.Members[1].Composed, dec.Summary.Pool.Adjustments)
	}
	if len(dec.Summary.Pool.Adjustments) == 0 || dec.Summary.Pool.Adjustments[0].Kind != "exposure" {
		t.Fatalf("应记录 exposure 修正明细：%+v", dec.Summary.Pool.Adjustments)
	}
}

func TestInvVolWarmupMatchesContinuousReplayPeriodByPeriod(t *testing.T) {
	t.Parallel()
	const window = 10
	retsA := make([]float64, 24)
	retsB := make([]float64, 24)
	for i := range retsA {
		retsA[i] = 0.02*math.Sin(float64(i+1)) + 0.002
		retsB[i] = 0.008*math.Cos(float64(i+1)) + 0.001
	}
	pxA := pricePathFromReturns(retsA)
	pxB := pricePathFromReturns(retsB)
	bars := make([]bar, len(pxA))
	for i := range bars {
		bars[i] = bar{
			prices: map[string]float64{spotX: pxA[i], spotY: pxB[i]},
			members: []MemberResult{
				pass("a", map[string]string{spotX: "0.8"}),
				pass("b", map[string]string{spotY: "0.9"}),
			},
		}
	}

	raw := `name: warm_match
bar: 1h
strategy_pool:
  members:
    - {id: a, strategy: s_a}
    - {id: b, strategy: s_b}
  allocation:
    method: inv_vol
    inv_vol: {window: 10, total: 1, vol_floor: 0.001, cap: 0.7}
  timing: {window: 6}
  step: 0.15
  fees: {spot_bps: 5, swap_bps: 0}
`
	strategy, err := dsl.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := NewConfig(strategy, dsl.SingleMarket(dsl.MarketSpot), nil, engine.PoolClock{})
	if err != nil {
		t.Fatal(err)
	}
	warmBars := dsl.PoolWarmBars(strategy, nil, dsl.BarClock{PerDay: 24})
	if warmBars != window+2 {
		t.Fatalf("warmBars = %d，期望 %d", warmBars, window+2)
	}

	// 1. 一次性连续回放
	fullDecs, _ := run(t, cfg, bars)

	// 2. 分段：前 warmBars 期预热落库（JSON 往返序列化 State），之后逐期在线衔接
	_, warmState := run(t, cfg, bars[:warmBars])
	rawState, err := json.Marshal(warmState)
	if err != nil {
		t.Fatal(err)
	}
	var resumed engine.State
	if err := json.Unmarshal(rawState, &resumed); err != nil {
		t.Fatal(err)
	}
	// 确认预热最后一期已经完成了首次真实 inv_vol 计算（Volatility 非空）
	if fullDecs[warmBars-1].Summary.Pool.Members[0].Volatility == nil {
		t.Fatal("预热最后一期应已完成首次 inv_vol 波动率计算")
	}

	state := resumed
	for i := warmBars; i < len(bars); i++ {
		dec, err := Step(cfg, state, Input{BarIndex: int64(i + 1), Prices: bars[i].prices, Members: bars[i].members})
		if err != nil {
			t.Fatalf("衔接第 %d 期失败：%v", i+1, err)
		}
		state = dec.State
		requireMap(t, "目标逐期一致", targets(dec), targets(fullDecs[i]))
		requireMap(t, "比例逐期一致", ratios(dec), ratios(fullDecs[i]))
		gotJSON, _ := json.Marshal(dec.Summary.Pool)
		wantJSON, _ := json.Marshal(fullDecs[i].Summary.Pool)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("第 %d 期池摘要不一致：\ngot:  %s\nwant: %s", i+1, string(gotJSON), string(wantJSON))
		}
	}
}

func TestInvVolRollingWindowUsesLatestSegment(t *testing.T) {
	t.Parallel()
	const window = 10
	// 1. 直接测 rollingReturnStd：总长 16（15 个收益率），前 5 个收益剧烈波动（±10%），末 10 个收益小幅波动（±1%）。
	// 必须严格等于末 10 期收益率的样本标准差，若错取前段 series[:window+1] 或滞后 1 根均会立刻失败。
	rets := []float64{
		0.10, -0.10, 0.12, -0.08, 0.09,
		0.01, -0.01, 0.012, -0.008, 0.011, -0.009, 0.01, -0.01, 0.013, -0.007,
	}
	eq := pricePathFromReturns(rets)
	gotStd, ok := rollingReturnStd(eq, window)
	if !ok {
		t.Fatal("rollingReturnStd 应成功")
	}
	wantLatest := sampleStd(rets[len(rets)-window:])
	wantHead := sampleStd(rets[:window])
	wantLag1 := sampleStd(rets[len(rets)-window-1 : len(rets)-1])
	if math.Abs(gotStd-wantLatest) > 1e-12 {
		t.Fatalf("rollingReturnStd 应取末段 %d 期：got=%.12f want=%.12f（head=%.12f lag1=%.12f）",
			window, gotStd, wantLatest, wantHead, wantLag1)
	}
	if math.Abs(wantLatest-wantHead) < 1e-2 || math.Abs(wantLatest-wantLag1) < 1e-3 {
		t.Fatalf("测试数据区分度不足：latest=%.6f head=%.6f lag1=%.6f", wantLatest, wantHead, wantLag1)
	}

	// 2. 在 Step 稳态层推进至 window+6（第 16 期），此时 state.Series 长度饱和在 keep=window+2（12 个净值），
	// 比 rollingReturnStd 所需多 1 个；逐期核对第 12..16 期 volatility 精确等于截至上一期末的末 window 期样本标准差。
	retsA := []float64{
		0.10, -0.10, 0.09, -0.09, 0.08, -0.08, 0.07, -0.07, 0.06, -0.06,
		0.01, -0.01, 0.005, -0.005, 0.002,
	}
	retsB := []float64{
		0.005, -0.005, 0.005, -0.005, 0.005, -0.005, 0.005, -0.005, 0.005, -0.005,
		0.04, -0.04, 0.05, -0.05, 0.06,
	}
	pxA := pricePathFromReturns(retsA)
	pxB := pricePathFromReturns(retsB)
	bars := make([]bar, len(pxA))
	for i := range bars {
		bars[i] = bar{
			prices: map[string]float64{spotX: pxA[i], spotY: pxB[i]},
			members: []MemberResult{
				pass("a", map[string]string{spotX: "1"}),
				pass("b", map[string]string{spotY: "1"}),
			},
		}
	}
	cfg := poolConfig(t, "  allocation:\n    method: inv_vol\n    inv_vol: {window: 10, total: 1, vol_floor: 0.001}\n", "")
	decs, _ := run(t, cfg, bars)

	// 第 k 期（0-based idx = k-1，k >= window+2）计算用的是截至上一期末的净值 eq[0..idx-1]，即收益率 rets[0..idx-2] 的末 window 期。
	for idx := window + 1; idx < len(decs); idx++ {
		endRet := idx - 1 // 收益率切片右开边界（第 1 根末净值 1.0，第 2 根末净值 1*(1+rets[0])，共 idx 个净值 → idx-1 个收益率）
		wantA := math.Round(sampleStd(retsA[endRet-window:endRet])*1e8) / 1e8
		wantB := math.Round(sampleStd(retsB[endRet-window:endRet])*1e8) / 1e8
		mA, mB := decs[idx].Summary.Pool.Members[0], decs[idx].Summary.Pool.Members[1]
		if mA.Volatility == nil || mB.Volatility == nil {
			t.Fatalf("第 %d 期应有 volatility", idx+1)
		}
		if math.Abs(*mA.Volatility-wantA) > 1e-8 || math.Abs(*mB.Volatility-wantB) > 1e-8 {
			t.Fatalf("第 %d 期稳态窗口波动率不符：got=(%.8f, %.8f) want=(%.8f, %.8f)",
				idx+1, *mA.Volatility, *mB.Volatility, wantA, wantB)
		}
	}
}

func TestInvVolMultiRoundCapCascadeAndSingleMemberAndFillGap(t *testing.T) {
	t.Parallel()
	const window = 10
	mkSeries := func(amp float64) []float64 {
		rets := make([]float64, window)
		for i := range rets {
			if i%2 == 0 {
				rets[i] = amp
			} else {
				rets[i] = -amp
			}
		}
		return pricePathFromReturns(rets)
	}

	// 1. 多轮级联封顶：3 成员波动率 0.001 / 0.01 / 0.1（逆波动率原权比 100:10:1），total=1.0，cap=0.4。
	// 第 1 轮：a=100/111≈0.9009 > 0.4 封顶，b=10/111≈0.0901 <= 0.4 未封顶；剩余预算 0.6；
	// 第 2 轮：b=0.6*10/11≈0.5455 > 0.4 触发第二轮级联封顶；剩余预算 0.2 全归 c。
	spec := &dsl.PoolInvVol{
		Window:   window,
		Total:    quant.One(),
		VolFloor: quant.Must("0.0001"),
		Cap:      quant.Must("0.4"),
		HasCap:   true,
	}
	got, _ := invVol(spec, []string{"a", "b", "c"}, map[string][]float64{
		"a": mkSeries(0.001),
		"b": mkSeries(0.01),
		"c": mkSeries(0.1),
	}, map[string]bool{})
	if got["a"].String() != "0.4" || got["b"].String() != "0.4" || got["c"].String() != "0.2" {
		t.Fatalf("多轮级联 cap 封顶不符：got=%v，期望 a=0.4 b=0.4 c=0.2", got)
	}

	// 2. 单成员 inv_vol 池（含 cap == total）：预热期与正常期均稳定为 total
	singleCfg := poolConfig(t, "  allocation:\n    method: inv_vol\n    inv_vol: {window: 10, total: 0.8, vol_floor: 0.001, cap: 0.8}\n", "", "a")
	px := mkSeries(0.02)
	singleBars := make([]bar, len(px)+2)
	for i := range singleBars {
		p := px[min(i, len(px)-1)]
		singleBars[i] = bar{prices: map[string]float64{spotX: p}, members: []MemberResult{pass("a", map[string]string{spotX: "1"})}}
	}
	singleDecs, _ := run(t, singleCfg, singleBars)
	requireMap(t, "单成员预热期", ratios(singleDecs[0]), map[string]string{"a": "0.8"})
	requireMap(t, "单成员正常期", ratios(singleDecs[window+1]), map[string]string{"a": "0.8"})
	if singleDecs[window+1].Summary.Pool.Members[0].Volatility == nil {
		t.Fatal("单成员正常期应输出 volatility")
	}

	// 3. 跳期 fillGap：中间跳过 3 根 bar 时，净值沿用上一值补齐（收益为 0），不报错不出现 NaN
	gapCfg := poolConfig(t, "  allocation:\n    method: inv_vol\n    inv_vol: {window: 10, total: 1, vol_floor: 0.001}\n", "")
	state := engine.State{}
	barIndices := []int64{1, 2, 3, 7, 8, 9, 10, 11, 12, 13} // 3→7 跳过 3 根，合计覆盖 13 期
	for i, idx := range barIndices {
		pA := 100.0 * (1 + 0.02*float64(i%2))
		pB := 50.0 * (1 + 0.01*float64(i%2))
		dec, err := Step(gapCfg, state, Input{
			BarIndex: idx,
			Prices:   map[string]float64{spotX: pA, spotY: pB},
			Members:  []MemberResult{pass("a", map[string]string{spotX: "1"}), pass("b", map[string]string{spotY: "1"})},
		})
		if err != nil {
			t.Fatalf("跳期 barIndex=%d 失败：%v", idx, err)
		}
		state = dec.State
		if idx == 13 {
			mA, mB := dec.Summary.Pool.Members[0], dec.Summary.Pool.Members[1]
			if mA.Volatility == nil || mB.Volatility == nil || math.IsNaN(*mA.Volatility) || math.IsNaN(*mB.Volatility) {
				t.Fatalf("跳期补齐满窗口后应产出有效 volatility：%+v %+v", mA, mB)
			}
		}
	}
}
