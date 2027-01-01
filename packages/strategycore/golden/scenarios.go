package golden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/pool"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
	"github.com/mooyang-code/moox/packages/strategycore/sim"
)

// AllScenarios 返回全部 13 个确定性对照样例（3 个核心能力 + 7 类边界场景（第 6 类拆为配对半边缺价与 A 股首根涨跌停预热）+ drift/爆仓策略池 + factor_params 动态参数求值）。
func AllScenarios() []Scenario {
	return []Scenario{
		scenarioCoreRankBufferFundingNextOpen(),
		scenarioCoreWeightSignalAndMarketHedge(),
		scenarioCorePoolRotationAndStep(),
		scenarioAltRSXS3FSwap1H(),
		scenarioNonTerminatingBatchCap(),
		scenarioMissingGE171Subjects(),
		scenarioHoldFrozenAvgPlaceholder(),
		scenarioInvVolPoolEmbeddedLedger(),
		scenarioPairHalfPriced(),
		scenarioAShareLimitSeedAndSplit(),
		scenarioSubjectLifecyclePIT(),
		scenarioPoolDriftAndBankrupt(),
		scenarioFactorParamsEval(),
	}
}

func makeSubjects(ids ...string) []frame.Subject {
	out := make([]frame.Subject, 0, len(ids))
	for _, id := range ids {
		out = append(out, frame.Subject{SubjectID: id, Active: true})
	}
	return out
}

// detWave 返回基于固定 16 点精确二进制浮点表的确定性波动值（[-1, 1]），不依赖 math.Sin/Cos，确保跨架构逐位一致。
func detWave(k int) float64 {
	var table = [16]float64{
		0.0, 0.375, 0.75, 0.9375, 1.0, 0.9375, 0.75, 0.375,
		0.0, -0.375, -0.75, -0.9375, -1.0, -0.9375, -0.75, -0.375,
	}
	return table[(k%16+16)%16]
}

// detPow 通过固定顺序连乘计算 base^n（不依赖 math.Pow），确保跨架构逐位一致。
func detPow(base float64, n int) float64 {
	v := 1.0
	for i := 0; i < n; i++ {
		v *= base
	}
	return v
}

func compileSingle(rawDSL, calendar, bar string, viewCols []string, pairCols map[string][]string, sources map[string]frame.SourceBinding) (frame.Resolved, *dsl.Program, error) {
	strategy, err := dsl.Parse([]byte(rawDSL))
	if err != nil {
		return frame.Resolved{}, nil, err
	}
	if strategy.Market.IsZero() {
		if calendar == "cn_stock" {
			strategy.Market = dsl.SingleMarket(dsl.MarketEquity)
		} else {
			strategy.Market = dsl.SingleMarket(dsl.MarketSpot)
		}
	}
	resolved := frame.NewResolved(strategy, calendar, bar, viewCols, pairCols, sources)
	program, err := dsl.Compile(strategy, resolved.CompileColumns())
	if err != nil {
		return frame.Resolved{}, nil, err
	}
	return resolved, program, nil
}

// 1. 核心用例：双市场（both/swap）rank + buffer + funding + slippage + rebalance_threshold + next_open。
func scenarioCoreRankBufferFundingNextOpen() Scenario {
	return Scenario{
		Name: "core_rank_buffer_funding_next_open",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: core_rank_buffer_funding
bar: 1h
market: {select: both, prefer: swap}
rules:
  - id: mom_long
    type: rank
    side: long
    score: "0.6 * rank(mom) + 0.4 * zscore(vol_ratio)"
    select: {top: 2, buffer: 1}
    weight: {total: 0.6, method: equal, cap: 0.4}
  - id: mom_short
    type: rank
    side: short
    score: "-mom"
    select: {top: 1}
    weight: {total: 0.3}
portfolio:
  leverage: 1.2
  max_weight: 0.5
  max_missing: 0.5
`
			cols := []string{"open", "close", "quote_volume", "mom", "vol_ratio", "funding_rate"}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(16*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			spotIDs := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT", "ADA-USDT"}
			swapIDs := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT"}
			spotBars := map[int64]map[string]frame.Row{}
			swapBars := map[int64]map[string]frame.Row{}
			for i, b := range bars {
				key := b.StorageStart.Unix()
				spotBars[key] = map[string]frame.Row{}
				swapBars[key] = map[string]frame.Row{}
				for idx, id := range spotIDs {
					k := i*3 + idx*5 + 1
					wSin := detWave(k)
					wCos := detWave(k + 4)
					closeP := 100.0 + float64(float64(idx)*25.0) + float64(6.0*wSin)
					openP := closeP * (1.0 - float64(0.002*wCos))
					mom := wSin + float64(0.15*float64(idx))
					volR := 1.0 + float64(0.3*detWave(k+2))
					row := frame.Row{
						SubjectID: id,
						DataTime:  b.StorageStart,
						Values: map[string]float64{
							"open":         openP,
							"close":        closeP,
							"quote_volume": 500000 + float64(float64(idx)*100000),
							"mom":          mom,
							"vol_ratio":    volR,
							"funding_rate": float64(0.0001 * detWave(i+idx+1)),
						},
					}
					spotBars[key][id] = row
					if idx < len(swapIDs) {
						swapBars[key][id] = row
					}
				}
			}
			return captureRun(ctx, "core_rank_buffer_funding_next_open", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets: []sim.Market{
					{Market: dsl.MarketSpot, Subjects: makeSubjects(spotIDs...)},
					{Market: dsl.MarketSwap, Subjects: makeSubjects(swapIDs...)},
				},
				Bars: bars,
				Source: &sim.MemorySource{Segments: map[string]sim.MarketSegment{
					dsl.MarketSpot: {Rows: frame.RangeRows{Bars: spotBars}},
					dsl.MarketSwap: {Rows: frame.RangeRows{Bars: swapBars}},
				}},
				Options: sim.Options{
					InitialEquity:      1000,
					SpotFeeBps:         10,
					SwapFeeBps:         5,
					SlippageBps:        3,
					RebalanceThreshold: 0.05,
					FillMode:           sim.FillNextOpen,
					FundingColumn:      "funding_rate",
					HasAmount:          true,
				},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if len(snap.Bars) != 16 || snap.Metrics.OKBars != 16 {
				return fmt.Errorf("期望 16 根全部 OK，实际 bars=%d ok=%d", len(snap.Bars), snap.Metrics.OKBars)
			}
			if snap.Metrics.TotalSlippage <= 0 || snap.Metrics.TotalFee <= 0 || snap.Metrics.TotalFunding == 0 {
				return fmt.Errorf("费用/滑点/资金费均应非零：fee=%v slip=%v funding=%v", snap.Metrics.TotalFee, snap.Metrics.TotalSlippage, snap.Metrics.TotalFunding)
			}
			return nil
		},
	}
}

// 2. 核心用例：weight: {method: signal} + 多空对冲 + leverage/max_weight 组合约束。
func scenarioCoreWeightSignalAndMarketHedge() Scenario {
	return Scenario{
		Name: "core_weight_signal_and_market_hedge",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: core_weight_signal_hedge
bar: 1h
market: {select: swap}
rules:
  - id: sig_long
    type: rank
    side: long
    score: "alpha"
    select: {top: 3}
    weight: {total: 0.8, method: signal, cap: 0.4}
  - id: sig_short
    type: rank
    side: short
    score: "alpha"
    select: {bottom: 2}
    weight: {total: 0.8, method: signal, cap: 0.45}
portfolio:
  leverage: 1.6
  max_weight: 0.35
  max_missing: 0.5
`
			cols := []string{"close", "alpha", "quote_volume"}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(12*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			ids := []string{"A", "B", "C", "D", "E", "F"}
			rows := map[int64]map[string]frame.Row{}
			for i, b := range bars {
				key := b.StorageStart.Unix()
				rows[key] = map[string]frame.Row{}
				for idx, id := range ids {
					alpha := float64(float64(idx-2)*0.8) + float64(0.5*detWave(i*2+idx*3))
					rows[key][id] = frame.Row{
						SubjectID: id,
						DataTime:  b.StorageStart,
						Values: map[string]float64{
							"close":        50 + float64(float64(idx)*10) + float64(float64(float64(i)*0.7)*detWave(idx*3+4)),
							"alpha":        alpha,
							"quote_volume": 200000,
						},
					}
				}
			}
			return captureRun(ctx, "core_weight_signal_and_market_hedge", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []sim.Market{{Market: dsl.MarketSwap, Subjects: makeSubjects(ids...)}},
				Bars:     bars,
				Source:   &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rows}}}},
				Options:  sim.Options{InitialEquity: 100, SwapFeeBps: 4, HasAmount: true},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if snap.Metrics.OKBars != 12 {
				return fmt.Errorf("期望 12 根 OK，实际 %d", snap.Metrics.OKBars)
			}
			if snap.Metrics.LegAttribution == nil || snap.Metrics.LegAttribution.Long.AverageExposure <= 0 || snap.Metrics.LegAttribution.Short.AverageExposure <= 0 {
				return fmt.Errorf("多空分腿敞口均应大于 0：%+v", snap.Metrics.LegAttribution)
			}
			return nil
		},
	}
}

// 3. 核心用例：策略池（rotation + step 步长限制 + 多成员）。
func scenarioCorePoolRotationAndStep() Scenario {
	return Scenario{
		Name: "core_pool_fixed_and_rotation",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			memberADSL := `name: member_a
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m_a"
    select: {top: 1}
    weight: {total: 1}
`
			memberBDSL := `name: member_b
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m_b"
    select: {top: 1}
    weight: {total: 1}
`
			poolDSL := `name: pool_rotation_core
bar: 1h
strategy_pool:
  members:
    - {id: a, strategy: s_a}
    - {id: b, strategy: s_b}
  allocation:
    method: rotation
    rotation:
      top: 1
      factors:
        - {name: return, window: 4, weight: 1}
  step: 0.2
  fees: {spot_bps: 5}
`
			cols := []string{"close", "m_a", "m_b"}
			resA, progA, err := compileSingle(memberADSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			resB, progB, err := compileSingle(memberBDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			poolStrategy, err := dsl.Parse([]byte(poolDSL))
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			poolStrategy.Market = dsl.SingleMarket(dsl.MarketSpot)
			poolResolved := frame.NewResolved(poolStrategy, period.DefaultCalendar, "1h", cols, nil, nil)
			clock, err := period.PoolClock(poolResolved.Calendar, poolResolved.Bar, *poolStrategy.Pool)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			cfg, err := pool.NewConfig(poolStrategy, poolResolved.Market, map[string]dsl.Strategy{"a": progA.Strategy, "b": progB.Strategy}, clock)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(15*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			ids := []string{"X", "Y"}
			rows := map[int64]map[string]frame.Row{}
			for i, b := range bars {
				key := b.StorageStart.Unix()
				pxX := 100 * detPow(1.01, i)
				pxY := 100 * detPow(0.995, i)
				if i >= 8 {
					pxX = 100 * detPow(1.01, 8) * detPow(0.98, i-8)
					pxY = 100 * detPow(0.995, 8) * detPow(1.03, i-8)
				}
				rows[key] = map[string]frame.Row{
					"X": {SubjectID: "X", DataTime: b.StorageStart, Values: map[string]float64{"close": pxX, "m_a": 10, "m_b": 1}},
					"Y": {SubjectID: "Y", DataTime: b.StorageStart, Values: map[string]float64{"close": pxY, "m_a": 1, "m_b": 10}},
				}
			}
			mkt := []sim.Market{{Market: dsl.MarketSpot, Subjects: makeSubjects(ids...)}}
			src := &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}}
			return capturePoolRun(ctx, "core_pool_fixed_and_rotation", sim.PoolRunRequest{
				Config:        cfg,
				Resolved:      poolResolved,
				PricesMarkets: mkt,
				Members: []sim.PoolMember{
					{ID: "a", Resolved: resA, Program: progA, Markets: mkt},
					{ID: "b", Resolved: resB, Program: progB, Markets: mkt},
				},
				Bars:          bars,
				MemberSources: map[string]sim.BarSource{"a": src, "b": src},
				Options:       sim.Options{InitialEquity: 100, SpotFeeBps: 5},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if snap.Metrics.OKBars != 15 {
				return fmt.Errorf("期望 15 根 OK，实际 %d", snap.Metrics.OKBars)
			}
			if !strings.Contains(string(snap.FinalStateJSON), `"pool"`) {
				return errors.New("策略池终态应包含 pool 状态")
			}
			var sawStepLimit bool
			for _, b := range snap.Bars {
				if b.Summary.Pool != nil {
					for _, m := range b.Summary.Pool.Members {
						if m.RatioBefore != "" && m.RatioBefore != m.Ratio {
							sawStepLimit = true
						}
					}
				}
			}
			if !sawStepLimit {
				return errors.New("策略池轮动未触发 step 步长限制")
			}
			return nil
		},
	}
}

// 4. 边界 #1：真实目标策略 alt_rs_xs3f_swap_1h 完整 6 规则 + 1h 主帧 + 1d sources.daily + 按列配权 + scale + stop + on_missing + PIT 标签。
func scenarioAltRSXS3FSwap1H() Scenario {
	return Scenario{
		Name: "alt_rs_xs3f_swap_1h",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: crypto_alt_rs_xs3f_swap_1h
bar: 1h
market: {select: swap}

sources:
  daily: {bar: 1d}

universe:
  tags: [binance_swap]
  exclude: [BTC-USDT, USDC-USDT]
  min_age_bars: 6

rules:
  - id: eng_a_alt_short
    name: 引擎A弱势山寨空头
    type: rank
    side: short
    filter: "daily.enga_alpha__in_short > 0.5 && fr_guard_a__allow > 0.5"
    score: "-daily.enga_alpha__cci_pct"
    select: {top: 10000}
    holding: {bars: 10, offsets: [0, 2, 4, 6, 8]}
    weight:
      total: 0.25
      method: column
      column: daily.enga_alpha__inv_vol_w
      cap: 0.0125
    scale:
      expr: "daily.enga_vt12 * daily.enga_regime__reg_sc * fr_guard_a__allow"
      max: 1
    on_missing: {keep_bars: 6}

  - id: eng_a_btc_long
    name: 引擎ABTC多头对冲腿
    type: rank
    side: long
    allow_empty: true
    pool: [BTC-USDT]
    score: "0"
    select: {top: 1}
    weight: {total: 0.25}
    scale:
      expr: "daily.enga_vt12 * daily.enga_regime__reg_sc * daily.enga_alpha__btc_fill"
      max: 1
    on_missing: {keep_bars: 24}

  - id: eng_b_long
    name: 引擎B截面三因子多头
    type: rank
    side: long
    universe:
      min_age_bars: 12
    filter: "daily.engb_xs3f__long_ok > 0.5"
    score: "daily.engb_xs3f__score"
    select: {top: 10000}
    holding: {bars: 14, offsets: [0, 2, 4, 6, 8, 10, 12]}
    weight:
      total: 0.1429
      method: column
      column: daily.engb_xs3f__inv_vol_w
      cap: 0.0107
    stop: {loss: 0.30, price: extreme, cooldown_bars: 10}
    on_missing: {keep_bars: 6}

  - id: eng_b_short
    name: 引擎B截面三因子空头
    type: rank
    side: short
    universe:
      min_age_bars: 8
    filter: "daily.engb_xs3f__short_ok > 0.5 && fr_guard_b__allow > 0.5"
    score: "-daily.engb_xs3f__score"
    select: {top: 10000}
    holding: {bars: 14, offsets: [0, 2, 4, 6, 8, 10, 12]}
    weight:
      total: 0.1429
      method: column
      column: daily.engb_xs3f__inv_vol_w
      cap: 0.0107
    scale:
      expr: "fr_guard_b__allow"
      max: 1
    stop: {loss: 0.30, price: extreme, cooldown_bars: 10}
    on_missing: {keep_bars: 6}

  - id: eng_b_btc_long
    name: 引擎BBTC残余Beta多头对冲
    type: rank
    side: long
    allow_empty: true
    pool: [BTC-USDT]
    filter: "daily.engb_hedge > 0"
    score: "0"
    select: {top: 1}
    weight: {total: 0.175}
    scale:
      expr: "daily.engb_hedge / 0.35"
      max: 1
    on_missing: {keep_bars: 24}

  - id: eng_b_btc_short
    name: 引擎BBTC残余Beta空头对冲
    type: rank
    side: short
    allow_empty: true
    pool: [BTC-USDT]
    filter: "daily.engb_hedge < 0"
    score: "0"
    select: {top: 1}
    weight: {total: 0.175}
    scale:
      expr: "-daily.engb_hedge / 0.35"
      max: 1
    on_missing: {keep_bars: 24}

portfolio:
  leverage: 1.15
  max_missing: 0.20
  min_universe: 10
`
			mainCols := []string{"open", "high", "low", "close", "quote_volume", "funding_rate", "fr_guard_a__allow", "fr_guard_b__allow"}
			dailyCols := []string{
				"enga_alpha__in_short", "enga_alpha__cci_pct", "enga_alpha__inv_vol_w", "enga_alpha__btc_fill",
				"enga_vt12", "enga_regime__reg_sc",
				"engb_xs3f__long_ok", "engb_xs3f__short_ok", "engb_xs3f__score", "engb_xs3f__inv_vol_w",
				"engb_hedge",
			}
			sources := map[string]frame.SourceBinding{
				"daily": {Bar: "1d", Calendar: period.DefaultCalendar, ViewColumns: dailyCols},
			}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", mainCols, nil, sources)
			if err != nil {
				return ScenarioSnapshot{}, err
			}

			// 60 根 1h bar（2.5 天），外加 20 根历史预热 bar 供 min_age_bars（6/8/12）判断。
			start := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(60*time.Hour), 200)
			if err != nil {
				return ScenarioSnapshot{}, err
			}

			// 26 个标的：BTC-USDT, USDC-USDT, ALT01..ALT24（其中 ALT24 在中段才加入 binance_swap 标签）。
			ids := []string{"BTC-USDT", "USDC-USDT"}
			for i := 1; i <= 24; i++ {
				ids = append(ids, fmt.Sprintf("ALT%02d-USDT", i))
			}

			presence := frame.NewPresence(resolved, nil)
			firstIdx := bars[0].BarIndex
			for idx, id := range ids {
				// ALT23 为次新币（仅满 5 根：含 3-bar 容忍窗口通过 min_age=6，但在首根不满足 eng_b_short 的 8 与 eng_b_long 的 12）
				histBars := int64(20)
				if id == "ALT23-USDT" {
					histBars = 5
				}
				for offset := histBars; offset >= 1; offset-- {
					presence.AddIndex(id, firstIdx-offset)
				}
				_ = idx
			}

			mainRows := map[int64]map[string]frame.Row{}
			for i, b := range bars {
				key := b.StorageStart.Unix()
				mainRows[key] = map[string]frame.Row{}
				for idx, id := range ids {
					base := 20.0 + float64(float64(idx)*3.0)
					if id == "BTC-USDT" {
						base = 65000.0
					}
					closeP := base * (1.0 + float64(0.03*detWave(i+idx*2)))
					highP := closeP * 1.015
					lowP := closeP * 0.985
					// 在第 18 根让多头标的 ALT02 盘中低点暴跌 40%，触发 eng_b_long stop(loss=0.30, price=extreme) 止损与冷却。
					if id == "ALT02-USDT" && i == 18 {
						lowP = closeP * 0.55
						closeP = closeP * 0.65
					}
					// 在第 25 根让空头标的 ALT15 盘中高点暴涨 45%，触发 eng_b_short 止损。
					if id == "ALT15-USDT" && i == 25 {
						highP = closeP * 1.45
						closeP = closeP * 1.35
					}
					frA, frB := 1.0, 1.0
					if i >= 30 && i < 36 {
						frA = 0.6 // 触发 scale 缩放（仍 > 0.5 通过 filter）
						frB = 0.7
					}
					vals := map[string]float64{
						"open":         closeP * 0.998,
						"high":         highP,
						"low":          lowP,
						"close":        closeP,
						"quote_volume": 1000000 + float64(float64(idx)*50000),
						"funding_rate": 0.0001 * float64((i+idx)%3-1),
					}
					// 在第 20~21 根让空头标的 ALT13 保留行情但缺失主帧因子列，触发 on_missing 保持。
					if !(id == "ALT13-USDT" && (i == 20 || i == 21)) {
						vals["fr_guard_a__allow"] = frA
						vals["fr_guard_b__allow"] = frB
					}
					mainRows[key][id] = frame.Row{
						SubjectID: id,
						DataTime:  b.StorageStart,
						Values:    vals,
					}
					presence.AddIndex(id, b.BarIndex)
				}
			}

			// 构造 1d 附加来源（覆盖 2026-05-01 ~ 2026-05-04）。
			dailyRows := map[int64]map[string]frame.Row{}
			for dayOffset := -1; dayOffset <= 3; dayOffset++ {
				dayStart := time.Date(2026, 5, 2+dayOffset, 0, 0, 0, 0, time.UTC)
				key := dayStart.Unix()
				dailyRows[key] = map[string]frame.Row{}
				// 前两天 engb_hedge > 0（触发 eng_b_btc_long），后两天 engb_hedge < 0（触发 eng_b_btc_short）。
				hedge := 0.21
				if dayOffset >= 1 {
					hedge = -0.28
				}
				for idx, id := range ids {
					// ALT01..ALT10 走 eng_b_long；ALT11..ALT24 走 eng_b_short 与 eng_a_alt_short。
					inShortA := 0.0
					longOK := 0.0
					shortOK := 0.0
					scoreB := 0.0
					if idx >= 2 && idx <= 11 {
						longOK = 1.0
						scoreB = 1.5 - float64(float64(idx-2)*0.1)
					} else if idx >= 12 {
						shortOK = 1.0
						inShortA = 1.0
						scoreB = -1.5 + float64(float64(idx-12)*0.08)
					}
					invVolW := 0.05 + float64(float64((idx*7)%11)*0.015)
					dailyRows[key][id] = frame.Row{
						SubjectID: id,
						DataTime:  dayStart,
						Values: map[string]float64{
							"enga_alpha__in_short":  inShortA,
							"enga_alpha__cci_pct":   0.2 + float64(float64(idx)*0.03),
							"enga_alpha__inv_vol_w": invVolW,
							"enga_alpha__btc_fill":  0.85,
							"enga_vt12":             0.80,
							"enga_regime__reg_sc":   0.90,
							"engb_xs3f__long_ok":    longOK,
							"engb_xs3f__short_ok":   shortOK,
							"engb_xs3f__score":      scoreB,
							"engb_xs3f__inv_vol_w":  invVolW,
							"engb_hedge":            hedge,
						},
					}
				}
			}

			// PIT 标签成员：前 24 根不含 ALT24-USDT，之后包含。
			addAt := bars[24].BarEnd
			pitMembers := func(_ context.Context, barEnd time.Time, tagID string) ([]string, error) {
				if tagID != "binance_swap" {
					return nil, fmt.Errorf("未知标签 %s", tagID)
				}
				if barEnd.Before(addAt) {
					return ids[:len(ids)-1], nil
				}
				return ids, nil
			}

			return captureRun(ctx, "alt_rs_xs3f_swap_1h", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []sim.Market{{Market: dsl.MarketSwap, Subjects: makeSubjects(ids...)}},
				Bars:     bars,
				Members:  pitMembers,
				Source: &sim.MemorySource{Segments: map[string]sim.MarketSegment{
					dsl.MarketSwap: {
						Rows: frame.RangeRows{Bars: mainRows},
						Ages: presence,
						Sources: map[string]frame.RangeRows{
							"daily": {Bars: dailyRows},
						},
					},
				}},
				Options: sim.Options{
					InitialEquity: 10000,
					SwapFeeBps:    4,
					SlippageBps:   2,
					FundingColumn: "funding_rate",
					HasAmount:     true,
				},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if len(snap.Bars) != 60 || snap.Metrics.OKBars != 60 {
				return fmt.Errorf("期望 60 根全部 OK，实际 bars=%d ok=%d", len(snap.Bars), snap.Metrics.OKBars)
			}
			// 次新币 ALT23 在首根应通过策略级 min_age_bars=6，但不满 eng_b_short(8) 与 eng_b_long(12)。
			if snap.Bars[0].Summary.Rules["eng_b_short"].AgedOut == 0 || snap.Bars[0].Summary.Rules["eng_b_long"].AgedOut == 0 {
				return fmt.Errorf("Bar 0 次新币 ALT23 应在 eng_b_short 与 eng_b_long 触发年龄过滤：short=%+v long=%+v",
					snap.Bars[0].Summary.Rules["eng_b_short"], snap.Bars[0].Summary.Rules["eng_b_long"])
			}
			// PIT 标签在第 24 根加入 ALT24 后 Expected 数量应严格增加。
			if snap.Bars[24].Summary.Rules["eng_a_alt_short"].Expected <= snap.Bars[23].Summary.Rules["eng_a_alt_short"].Expected {
				return fmt.Errorf("Bar 24 PIT 标签变更应扩大候选集：bar23=%d bar24=%d",
					snap.Bars[23].Summary.Rules["eng_a_alt_short"].Expected, snap.Bars[24].Summary.Rules["eng_a_alt_short"].Expected)
			}
			// 第 30 根 fr_guard_a__allow 降为 0.6，应触发 eng_a_alt_short scale 缩放使 Allocated 下降。
			allocBefore, _ := quant.Parse(snap.Bars[29].Summary.Rules["eng_a_alt_short"].Allocated)
			allocScaled, _ := quant.Parse(snap.Bars[30].Summary.Rules["eng_a_alt_short"].Allocated)
			if allocScaled.Cmp(allocBefore) >= 0 {
				return fmt.Errorf("Bar 30 scale 缩放应压低 eng_a_alt_short 分配预算：bar29=%s bar30=%s", allocBefore.String(), allocScaled.String())
			}
			var sawLongStop, sawShortStop, sawHold, sawBtcLong, sawBtcShort bool
			for _, b := range snap.Bars {
				if rs, ok := b.Summary.Rules["eng_b_long"]; ok && (rs.StopLoss > 0 || rs.TrailingStop > 0 || rs.TakeProfit > 0) {
					sawLongStop = true
				}
				if rs, ok := b.Summary.Rules["eng_b_short"]; ok && (rs.StopLoss > 0 || rs.TrailingStop > 0 || rs.TakeProfit > 0) {
					sawShortStop = true
				}
				if rs, ok := b.Summary.Rules["eng_b_btc_long"]; ok && rs.Selected > 0 {
					sawBtcLong = true
				}
				if rs, ok := b.Summary.Rules["eng_b_btc_short"]; ok && rs.Selected > 0 {
					sawBtcShort = true
				}
				for _, tgt := range b.Targets {
					if tgt.InstrumentID == "ALT13-USDT" && tgt.Hold {
						sawHold = true
					}
				}
			}
			if !sawLongStop || !sawShortStop {
				return fmt.Errorf("多空止损均应触发：long=%v short=%v", sawLongStop, sawShortStop)
			}
			if !sawHold {
				return errors.New("未触发 ALT13-USDT 的 on_missing 保持")
			}
			if !sawBtcLong || !sawBtcShort {
				return fmt.Errorf("BTC 残余 Beta 多空对冲应分别触发：long=%v short=%v", sawBtcLong, sawBtcShort)
			}
			return nil
		},
	}
}

// 5. 边界 #2：不可整除批次 cap/total（0.0107 / 0.1429 与 7 批错开 + 0.0714 / 0.3333）。
func scenarioNonTerminatingBatchCap() Scenario {
	return Scenario{
		Name: "non_terminating_batch_cap",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: non_terminating_batch_cap
bar: 1h
market: {select: swap}
rules:
  - id: r_xs3f
    type: rank
    side: long
    score: "alpha"
    select: {top: 100}
    holding: {bars: 14, offsets: [0, 2, 4, 6, 8, 10, 12]}
    weight:
      total: 0.1429
      method: column
      column: inv_vol_w
      cap: 0.0107
  - id: r_third
    type: rank
    side: short
    filter: "short_ok > 0.5"
    score: "-alpha"
    select: {top: 5}
    holding: {bars: 6, offsets: [0, 2, 4]}
    weight:
      total: 0.3333
      method: equal
      cap: 0.0714
portfolio:
  leverage: 1
  max_missing: 0.5
`
			cols := []string{"close", "alpha", "inv_vol_w", "short_ok"}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(18*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			ids := make([]string, 15)
			for i := range ids {
				ids[i] = fmt.Sprintf("S%02d", i+1)
			}
			rows := map[int64]map[string]frame.Row{}
			for i, b := range bars {
				key := b.StorageStart.Unix()
				rows[key] = map[string]frame.Row{}
				for idx, id := range ids {
					// 随周期轮换极端列权重与排名，使 7 批与 3 批错开重建后各批次权重真实分化；
					// 前 6 根全部通过 short_ok（选 5 个），第 6 根起仅 4 个通过 short_ok，使 r_third 在 equal 配权下真实命中 cap=0.0714 封顶。
					rot := (idx + i) % len(ids)
					w := 0.02 + float64(float64(rot+1)*0.01)
					if rot == 0 || rot == 1 {
						w = 0.85
					}
					shortOK := 1.0
					if i >= 6 && idx >= 4 {
						shortOK = 0.0
					}
					rows[key][id] = frame.Row{
						SubjectID: id,
						DataTime:  b.StorageStart,
						Values: map[string]float64{
							"close":     10 + float64(idx) + float64(0.1*float64(i)),
							"alpha":     float64(15-rot) + float64(0.3*detWave(i+idx)),
							"inv_vol_w": w,
							"short_ok":  shortOK,
						},
					}
				}
			}
			return captureRun(ctx, "non_terminating_batch_cap", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []sim.Market{{Market: dsl.MarketSwap, Subjects: makeSubjects(ids...)}},
				Bars:     bars,
				Source:   &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rows}}}},
				Options:  sim.Options{InitialEquity: 100, SwapFeeBps: 4},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if snap.Metrics.OKBars != 18 {
				return fmt.Errorf("期望 18 根 OK，实际 %d", snap.Metrics.OKBars)
			}
			// 验证 r_third（select: top 4, total: 0.3333, cap: 0.0714）真正命中封顶：Allocated 应等于 4*0.0714 = 0.2856 < 0.3333。
			rThirdAlloc, err := quant.Parse(snap.Bars[10].Summary.Rules["r_third"].Allocated)
			if err != nil {
				return err
			}
			rThirdTotal := quant.Must("0.3333")
			if rThirdAlloc.Cmp(rThirdTotal) >= 0 {
				return fmt.Errorf("r_third 应命中 cap=0.0714 封顶使 Allocated < 0.3333：got=%s", rThirdAlloc.String())
			}
			// 验证错开批次在不同期产出了不同的目标权重。
			raw2, _ := json.Marshal(snap.Bars[2].Targets)
			raw10, _ := json.Marshal(snap.Bars[10].Targets)
			if string(raw2) == string(raw10) {
				return errors.New("错开批次在 Bar 2 与 Bar 10 的目标权重应产生分化")
			}
			return nil
		},
	}
}

// 6. 边界 #3：缺数标的 >= 171 个（验证高缺数计数、精确比例守门与正常/跳过边界）。
func scenarioMissingGE171Subjects() Scenario {
	return Scenario{
		Name: "missing_ge_171_subjects",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: missing_ge_171
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 5}
    weight: {total: 1}
portfolio:
  max_missing: 0.88
  min_universe: 10
`
			cols := []string{"close", "m"}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 6, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(6*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			// 200 个标的：
			// - Bar 0: 全部 200 个有效（建仓）
			// - Bar 1: 175 个缺因子 m（仅带 close，缺数 175/200 = 0.875 <= 0.88，应正常求值！）
			// - Bar 2: 180 个缺因子 m（缺数 180/200 = 0.90 > 0.88，应触发 too_many_missing 整期跳过！）
			// - Bar 3..5: 恢复全量 200 个有效
			ids := make([]string, 200)
			for i := range ids {
				ids[i] = fmt.Sprintf("C%03d", i+1)
			}
			rows := map[int64]map[string]frame.Row{}
			for i, b := range bars {
				key := b.StorageStart.Unix()
				rows[key] = map[string]frame.Row{}
				for idx, id := range ids {
					vals := map[string]float64{"close": 10 + float64(float64(idx)*0.1) + float64(float64(i)*0.2)}
					missingM := (i == 1 && idx >= 25) || (i == 2 && idx >= 20)
					if !missingM {
						vals["m"] = float64(200 - idx + i)
					}
					rows[key][id] = frame.Row{SubjectID: id, DataTime: b.StorageStart, Values: vals}
				}
			}
			return captureRun(ctx, "missing_ge_171_subjects", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []sim.Market{{Market: dsl.MarketSpot, Subjects: makeSubjects(ids...)}},
				Bars:     bars,
				Source:   &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
				Options:  sim.Options{InitialEquity: 100, SpotFeeBps: 5},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if len(snap.Bars) != 6 {
				return fmt.Errorf("期望 6 根，实际 %d", len(snap.Bars))
			}
			if snap.Bars[1].Status != engine.StatusOK || snap.Bars[1].Summary.Rules["r"].Missing != 175 {
				return fmt.Errorf("Bar 1 应 175 个缺数且通过守门：status=%s missing=%d", snap.Bars[1].Status, snap.Bars[1].Summary.Rules["r"].Missing)
			}
			if snap.Bars[2].Status != engine.StatusSkipped || snap.Bars[2].SkipReason != engine.SkipTooManyMissing {
				return fmt.Errorf("Bar 2 应 180 个缺数触发 too_many_missing：status=%s reason=%s", snap.Bars[2].Status, snap.Bars[2].SkipReason)
			}
			return nil
		},
	}
}

// 7. 边界 #4：hold 冻结标的按列配权（同时覆盖无历史 WeightValues 时的 *big.Rat 防溢出均值占位，以及有历史值时的回退）。
func scenarioHoldFrozenAvgPlaceholder() Scenario {
	return Scenario{
		Name: "hold_frozen_avg_placeholder",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: hold_frozen_avg
bar: 1h
market: {select: spot}
rules:
  - id: trend
    type: rank
    allow_empty: true
    score: "0"
    select: {top: 10}
    hold:
      entry: "sig > 1"
      exit: "sig < 0"
    on_missing: {keep_bars: 3}
    weight:
      total: 0.9
      method: column
      column: inv_vol_w
      cap: 0.45
portfolio:
  max_missing: 0.8
`
			cols := []string{"close", "sig", "inv_vol_w"}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 7, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(6*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			ids := []string{"A", "B", "C", "D"}
			rows := map[int64]map[string]frame.Row{}
			set := func(i int, id string, closeP, sig, w float64, omitW bool) {
				key := bars[i].StorageStart.Unix()
				if rows[key] == nil {
					rows[key] = map[string]frame.Row{}
				}
				vals := map[string]float64{"close": closeP, "sig": sig}
				if !omitW {
					vals["inv_vol_w"] = w
				}
				rows[key][id] = frame.Row{SubjectID: id, DataTime: bars[i].StorageStart, Values: vals}
			}
			// 注入前序状态：A、B、C 已持有但 Hold.WeightValues 为空（模拟历史升级态），用于 Bar 0 真实命中 *big.Rat 均值占位（且 B、C 取 0.75e308/1.5e308 测试防溢出）。
			initState := engine.State{
				Targets: map[string]quant.Decimal{"A|spot": quant.Must("0.3"), "B|spot": quant.Must("0.3"), "C|spot": quant.Must("0.3")},
				Rules: map[string]engine.RuleState{
					"trend": {
						Held: []string{"A", "B", "C"},
						Hold: &engine.HoldState{Entered: map[string]int64{
							"A": bars[0].BarIndex - 2,
							"B": bars[0].BarIndex - 2,
							"C": bars[0].BarIndex - 2,
						}},
					},
				},
			}
			// Bar 0: A 缺 inv_vol_w 且无 prior.WeightValues -> 触发 *big.Rat 均值占位（B=0.75e308, C=1.5e308, 均值 1.125e308，不溢出 +Inf）。
			// Bar 1: A 恢复有限权重列 inv_vol_w=2.0（写入 Hold.WeightValues），B=1.0, C=3.0。
			// Bar 2: A 再次缺 inv_vol_w -> 命中 prior.WeightValues 回退（沿用 2.0，不再走均值占位），D 进场（w=4.0），B 出场。
			// Bar 3..5: A 恢复并正常换仓。
			for i := 0; i < 6; i++ {
				p := 100.0 + float64(float64(i)*2.0)
				switch i {
				case 0:
					set(i, "A", p, 0.5, 0, true) // 缺 inv_vol_w + 无历史 WeightValues → 触发均值占位（0.75e308 + 1.5e308 在 float64 中会溢出为 +Inf，必须走 *big.Rat）
					set(i, "B", p, 0.5, 0.75e308, false)
					set(i, "C", p, 0.5, 1.5e308, false)
					set(i, "D", p, 0.5, 1.0, false)
				case 1:
					set(i, "A", p, 0.5, 2.0, false)
					set(i, "B", p, 0.5, 1.0, false)
					set(i, "C", p, 0.5, 3.0, false)
					set(i, "D", p, 0.5, 1.0, false)
				case 2:
					set(i, "A", p, 0.5, 0, true) // 缺 inv_vol_w + 有历史 WeightValues=2.0 → 沿用历史权重
					set(i, "B", p, -1.0, 1.0, false)
					set(i, "C", p, 0.5, 3.0, false)
					set(i, "D", p, 2.0, 4.0, false)
				case 3:
					set(i, "A", p, 0.5, 2.0, false)
					set(i, "B", p, 0.5, 1.0, false)
					set(i, "C", p, 0.5, 3.0, false)
					set(i, "D", p, 0.5, 4.0, false)
				default:
					set(i, "A", p, -1.0, 2.0, false)
					set(i, "B", p, 2.0, 1.5, false)
					set(i, "C", p, 0.5, 3.0, false)
					set(i, "D", p, -1.0, 4.0, false)
				}
			}
			return captureRun(ctx, "hold_frozen_avg_placeholder", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []sim.Market{{Market: dsl.MarketSpot, Subjects: makeSubjects(ids...)}},
				Bars:     bars,
				State:    initState,
				Source:   &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
				Options:  sim.Options{InitialEquity: 100, SpotFeeBps: 5},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			// 1) Bar 0 必须真正命中 *big.Rat 均值占位分支（Summary.Notes 含“均值占位参与归一化”），且 A 冻结、B/C 权重非零（未因 0.75e308+1.5e308 溢出成 0）。
			var sawAvgNote bool
			for _, note := range snap.Bars[0].Summary.Notes {
				if strings.Contains(note, "均值占位参与归一化") {
					sawAvgNote = true
				}
			}
			if !sawAvgNote {
				return fmt.Errorf("Bar 0 应命中 holdWeightValues 均值占位分支：notes=%v", snap.Bars[0].Summary.Notes)
			}
			byID0 := map[string]TargetSnapshot{}
			for _, tgt := range snap.Bars[0].Targets {
				byID0[tgt.InstrumentID] = tgt
			}
			if !byID0["A"].Hold {
				return errors.New("Bar 0 冻结持仓 A 应带 Hold=true")
			}
			// 归一化权重：A 占位 1.125e308（预留 0.3），B=0.75e308, C=1.5e308 → 总和 3.375e308，B=0.9*(0.75/3.375)=0.2，C=0.9*(1.5/3.375)=0.4。
			if byID0["B"].Weight != "0.2" || byID0["C"].Weight != "0.4" {
				return fmt.Errorf("Bar 0 均值占位归一化结果不符（期望 B=0.2, C=0.4）：got B=%s C=%s", byID0["B"].Weight, byID0["C"].Weight)
			}
			// 2) Bar 2 A 再次缺列但已有 prior.WeightValues=2.0，应冻结且不触发均值占位告警。
			for _, note := range snap.Bars[2].Summary.Notes {
				if strings.Contains(note, "均值占位参与归一化") {
					return fmt.Errorf("Bar 2 有历史 WeightValues 时应回退历史值而非均值占位：notes=%v", snap.Bars[2].Summary.Notes)
				}
			}
			var aHeldBar2 bool
			for _, tgt := range snap.Bars[2].Targets {
				if tgt.InstrumentID == "A" && tgt.Hold {
					aHeldBar2 = true
				}
			}
			if !aHeldBar2 {
				return errors.New("Bar 2 中缺数的 hold 持仓 A 应沿用历史权重并冻结保持")
			}
			return nil
		},
	}
}

// 8. 边界 #5：inv_vol 策略池（含 pool.State 嵌 Ledger 的 JSON 逐字节比对）。
func scenarioInvVolPoolEmbeddedLedger() Scenario {
	return Scenario{
		Name: "inv_vol_pool_embedded_ledger",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			memberSpotDSL := `name: m_spot
bar: 1h
market: {select: spot}
rules:
  - id: r
    type: rank
    score: "s_spot"
    select: {top: 1}
    weight: {total: 1}
`
			memberSwapDSL := `name: m_swap
bar: 1h
market: {select: swap}
rules:
  - id: r
    type: rank
    side: short
    score: "s_swap"
    select: {top: 1}
    weight: {total: 1}
`
			poolDSL := `name: pool_inv_vol_golden
bar: 1h
strategy_pool:
  members:
    - {id: m_spot, strategy: st_spot}
    - {id: m_swap, strategy: st_swap}
  allocation:
    method: inv_vol
    inv_vol:
      window: 10
      total: 0.9
      vol_floor: 0.001
  fees:
    spot_bps: 5
    swap_bps: 3
    funding_column: funding_rate
`
			cols := []string{"close", "s_spot", "s_swap", "funding_rate"}
			resSpot, progSpot, err := compileSingle(memberSpotDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			resSwap, progSwap, err := compileSingle(memberSwapDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			poolStrategy, err := dsl.Parse([]byte(poolDSL))
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			poolStrategy.Market = dsl.Market{Select: dsl.MarketBoth, Prefer: dsl.MarketSwap}
			poolResolved := frame.NewResolved(poolStrategy, period.DefaultCalendar, "1h", cols, nil, nil)
			clock, err := period.PoolClock(poolResolved.Calendar, poolResolved.Bar, *poolStrategy.Pool)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			cfg, err := pool.NewConfig(poolStrategy, poolResolved.Market, map[string]dsl.Strategy{"m_spot": progSpot.Strategy, "m_swap": progSwap.Strategy}, clock)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 8, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(20*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			spotRows := map[int64]map[string]frame.Row{}
			swapRows := map[int64]map[string]frame.Row{}
			pxSpot, pxSwap := 100.0, 100.0
			for i, b := range bars {
				key := b.StorageStart.Unix()
				if i > 0 {
					// 现货波动率是永续的 2 倍（±2% vs ±1%），逆波动率期应分配接近 1:2 比例。
					if i%2 == 0 {
						pxSpot *= 1.02
						pxSwap *= 1.01
					} else {
						pxSpot *= 0.98
						pxSwap *= 0.99
					}
				}
				spotRows[key] = map[string]frame.Row{
					"X": {SubjectID: "X", DataTime: b.StorageStart, Values: map[string]float64{"close": pxSpot, "s_spot": 10, "s_swap": 1, "funding_rate": 0}},
				}
				swapRows[key] = map[string]frame.Row{
					"Y": {SubjectID: "Y", DataTime: b.StorageStart, Values: map[string]float64{"close": pxSwap, "s_spot": 1, "s_swap": 10, "funding_rate": 0.0002}},
				}
			}
			spotMkt := []sim.Market{{Market: dsl.MarketSpot, Subjects: makeSubjects("X")}}
			swapMkt := []sim.Market{{Market: dsl.MarketSwap, Subjects: makeSubjects("Y")}}
			allMkt := []sim.Market{spotMkt[0], swapMkt[0]}
			spotSrc := &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: spotRows}}}}
			swapSrc := &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSwap: {Rows: frame.RangeRows{Bars: swapRows}}}}
			return capturePoolRun(ctx, "inv_vol_pool_embedded_ledger", sim.PoolRunRequest{
				Config:        cfg,
				Resolved:      poolResolved,
				PricesMarkets: allMkt,
				Members: []sim.PoolMember{
					{ID: "m_spot", Resolved: resSpot, Program: progSpot, Markets: spotMkt},
					{ID: "m_swap", Resolved: resSwap, Program: progSwap, Markets: swapMkt},
				},
				Bars:          bars,
				MemberSources: map[string]sim.BarSource{"m_spot": spotSrc, "m_swap": swapSrc},
				Options: sim.Options{
					InitialEquity: 1000,
					SpotFeeBps:    5,
					SwapFeeBps:    3,
					FundingColumn: "funding_rate",
				},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if snap.Metrics.OKBars != 20 {
				return fmt.Errorf("期望 20 根 OK，实际 %d", snap.Metrics.OKBars)
			}
			// 验证 pool.State 嵌 Ledger 的 JSON 结构存在（含 ledger.cash / positions / funding_basis）。
			var st map[string]any
			if err := json.Unmarshal(snap.FinalStateJSON, &st); err != nil {
				return err
			}
			raw := string(snap.FinalStateJSON)
			if !strings.Contains(raw, `"ledgers"`) || !strings.Contains(raw, `"series"`) || !strings.Contains(raw, `"funding_basis"`) {
				return fmt.Errorf("pool.State JSON 应内嵌成员 ledgers、series 与 funding_basis：%s", raw)
			}
			lastBar := snap.Bars[len(snap.Bars)-1]
			if lastBar.Summary.Pool == nil || lastBar.Summary.Pool.Method != dsl.AllocationInvVol {
				return errors.New("末期摘要应为 inv_vol")
			}
			var rSpot, rSwap quant.Decimal
			for _, m := range lastBar.Summary.Pool.Members {
				v, err := quant.Parse(m.Ratio)
				if err != nil {
					return err
				}
				switch m.ID {
				case "m_spot":
					rSpot = v
				case "m_swap":
					rSwap = v
				}
			}
			if rSwap.Cmp(rSpot) <= 0 || rSpot.Cmp(quant.Zero()) <= 0 {
				return fmt.Errorf("波动率更低的 m_swap 逆波动率权重应高于 m_spot：m_swap=%s m_spot=%s", rSwap.String(), rSpot.String())
			}
			return nil
		},
	}
}

// 9. 边界 #6a：配对半边缺价 FreezeHalfPricedPairs（单腿缺价同步冻结，恢复后同步估值，持续缺价同根清算）。
func scenarioPairHalfPriced() Scenario {
	return Scenario{
		Name: "pair_half_priced",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: pair_half_priced
bar: 1h
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs:
      - {id: p_btc, long: BTC-USDT, short: BTC-USDT, ratio: 1}
    let: {carry: "short.funding_avg / 2"}
    score: "carry"
    hold: {entry: "carry >= 0.0001", exit: "carry < 0"}
    on_missing: {keep_bars: 2}
    weight: {total: 1}
portfolio:
  leverage: 1.5
`
			pairCols := map[string][]string{
				dsl.MarketSpot: {"close", "funding_avg"},
				dsl.MarketSwap: {"close", "funding_avg"},
			}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", nil, pairCols, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 9, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(10*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			spotRows := map[int64]map[string]frame.Row{}
			swapRows := map[int64]map[string]frame.Row{}
			for i, b := range bars {
				key := b.StorageStart.Unix()
				spotRows[key] = map[string]frame.Row{}
				swapRows[key] = map[string]frame.Row{}
				// Bar 0..1: 两条腿均有价，建仓对冲
				// Bar 2: swap 缺行，spot 暴涨到 150 -> FreezeHalfPricedPairs 使两条腿一起停在 100，不产生虚假盈利
				// Bar 3: 两条腿恢复有价 110 -> 同步估值，对冲净盈亏为 0
				// Bar 4..7: swap 持续缺行（连续 4 根）-> 两条腿在第 6 根（keep_bars+1=3 根缺价）同一根清算！
				pSpot := 100.0
				pSwap := 100.0
				switch i {
				case 2:
					pSpot = 150.0
				case 3:
					pSpot, pSwap = 110.0, 110.0
				case 4, 5, 6, 7, 8, 9:
					pSpot = 115.0 + float64(i)
				}
				spotRows[key]["BTC-USDT"] = frame.Row{
					SubjectID: "BTC-USDT", DataTime: b.StorageStart,
					Values: map[string]float64{"close": pSpot, "funding_avg": 0.0005},
				}
				if i != 2 && i < 4 {
					swapRows[key]["BTC-USDT"] = frame.Row{
						SubjectID: "BTC-USDT", DataTime: b.StorageStart,
						Values: map[string]float64{"close": pSwap, "funding_avg": 0.0005},
					}
				}
			}
			return captureRun(ctx, "pair_half_priced", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets: []sim.Market{
					{Market: dsl.MarketSpot, Subjects: makeSubjects("BTC-USDT")},
					{Market: dsl.MarketSwap, Subjects: makeSubjects("BTC-USDT")},
				},
				Bars: bars,
				Source: &sim.MemorySource{Segments: map[string]sim.MarketSegment{
					dsl.MarketSpot: {Rows: frame.RangeRows{Bars: spotRows}},
					dsl.MarketSwap: {Rows: frame.RangeRows{Bars: swapRows}},
				}},
				Options: sim.Options{InitialEquity: 100, SpotFeeBps: 0, SwapFeeBps: 0, MissingPriceLiquidateBars: 2, LiquidateSet: true},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			// Bar 2 半边缺价时权益必须保持在 100（不能因 spot 涨到 150 产生假盈利）
			if math.Abs(snap.Bars[2].Outcome.EquityAfter-100.0) > 1e-9 {
				return fmt.Errorf("Bar 2 半边缺价应冻结两条腿保持权益 100，实际 %v", snap.Bars[2].Outcome.EquityAfter)
			}
			// 持续缺价后两条腿必须在同一根一起清算
			var bothLiq bool
			for _, b := range snap.Bars {
				if len(b.Outcome.Liquidated) == 2 {
					bothLiq = true
				}
			}
			if !bothLiq {
				return errors.New("持续单腿缺价时两条腿应在同一根一起清算")
			}
			return nil
		},
	}
}

// 10. 边界 #6b：A 股首根前收预热 PriceLimitTracker.Seed + 涨停不可买 + 跌停不可卖 + 10 送 10 除权（adj_factor）。
func scenarioAShareLimitSeedAndSplit() Scenario {
	return Scenario{
		Name: "ashare_limit_seed_and_split",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: ashare_limit_seed_split
bar: 1d
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
`
			cols := []string{"close", "adj_factor", "limit_pct", "amount", "m"}
			resolved, program, err := compileSingle(rawDSL, "cn_stock", "1d", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			// 取 2026-03-02（前一根，用于 SeedPreviousDay）与 2026-03-03..2026-03-09（5 个 A 股交易日）。
			prevDay := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
			start := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
			end := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars("cn_stock", "1d", start, end, 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			ids := []string{"600001.XSHG", "600002.XSHG"}
			rows := map[int64]map[string]frame.Row{
				// PreviousStart (2026-03-02): 前收 10.00，供 SeedPreviousDay 预热！
				prevDay.Unix(): {
					"600001.XSHG": {SubjectID: "600001.XSHG", DataTime: prevDay, Values: map[string]float64{"close": 10.00, "adj_factor": 1.0, "limit_pct": 0.10, "amount": 1e7, "m": 1}},
					"600002.XSHG": {SubjectID: "600002.XSHG", DataTime: prevDay, Values: map[string]float64{"close": 20.00, "adj_factor": 1.0, "limit_pct": 0.10, "amount": 1e7, "m": 1}},
				},
			}
			// Bar 0 (03-03): 600001 涨停 11.00（相对 Seed 的前收 10.00 触及 +10% 涨停），策略想买 600001 被拦 -> Unfilled!
			// Bar 1 (03-04): 600001 打开涨停 11.50（< 12.10），成功买入 600001。
			// Bar 2 (03-05): 600001 10 送 10 除权（价格腰斩 5.75，adj_factor 翻倍 2.0），权益保持连续不变！
			// Bar 3 (03-06): 600001 跌停 5.18（5.75*0.9=5.175 -> 5.18 触及跌停），策略想切 600002 但 600001 跌停卖不出！
			// Bar 4 (03-09): 600001 开板 5.30，正常卖出换仓 600002。
			dayData := []struct {
				p1, adj1, m1 float64
				p2, adj2, m2 float64
			}{
				{11.00, 1.0, 10, 20.00, 1.0, 1},
				{11.50, 1.0, 10, 20.00, 1.0, 1},
				{5.75, 2.0, 10, 20.50, 1.0, 1},
				{5.18, 2.0, 1, 21.00, 1.0, 10},
				{5.30, 2.0, 1, 21.50, 1.0, 10},
			}
			for i, b := range bars {
				d := dayData[i]
				rows[b.StorageStart.Unix()] = map[string]frame.Row{
					"600001.XSHG": {SubjectID: "600001.XSHG", DataTime: b.StorageStart, Values: map[string]float64{"close": d.p1, "adj_factor": d.adj1, "limit_pct": 0.10, "amount": 1e7, "m": d.m1}},
					"600002.XSHG": {SubjectID: "600002.XSHG", DataTime: b.StorageStart, Values: map[string]float64{"close": d.p2, "adj_factor": d.adj2, "limit_pct": 0.10, "amount": 1e7, "m": d.m2}},
				}
			}
			return captureRun(ctx, "ashare_limit_seed_and_split", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []sim.Market{{Market: dsl.MarketEquity, Subjects: makeSubjects(ids...)}},
				Bars:     bars,
				Source:   &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketEquity: {Rows: frame.RangeRows{Bars: rows}}}},
				Options: sim.Options{
					InitialEquity: 1000,
					SpotFeeBps:    5,
					HasAdjFactor:  true,
					HasLimitPct:   true,
					HasAmount:     true,
				},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if len(snap.Bars) != 5 {
				return fmt.Errorf("期望 5 个 A 股交易日，实际 %d", len(snap.Bars))
			}
			if len(snap.Bars[0].Outcome.Unfilled) == 0 || snap.Bars[0].Holdings != 0 || snap.Bars[0].Outcome.UnfilledReasons["600001.XSHG|equity"] != "limit_up" {
				return fmt.Errorf("首根应经 SeedPreviousDay 拦截 600001 涨停买入并记录 limit_up：unfilled=%v reasons=%v holdings=%d",
					snap.Bars[0].Outcome.Unfilled, snap.Bars[0].Outcome.UnfilledReasons, snap.Bars[0].Holdings)
			}
			// Bar 2 除权日权益应与 Bar 1 保持连续（无假亏损）
			if math.Abs(snap.Bars[2].Outcome.EquityAfter-snap.Bars[1].Outcome.EquityAfter) > 1e-6 {
				return fmt.Errorf("除权日权益应连续：bar1=%v bar2=%v", snap.Bars[1].Outcome.EquityAfter, snap.Bars[2].Outcome.EquityAfter)
			}
			// Bar 3 跌停日卖不出 600001 且原因码为 limit_down
			if snap.Bars[3].Outcome.UnfilledReasons["600001.XSHG|equity"] != "limit_down" {
				return fmt.Errorf("Bar 3 跌停日应记录 600001 limit_down：reasons=%v", snap.Bars[3].Outcome.UnfilledReasons)
			}
			return nil
		},
	}
}

// 11. 边界 #7：标的生命周期变迁（未上市、停牌持仓、复牌、退市 + PIT 标签变更）。
func scenarioSubjectLifecyclePIT() Scenario {
	return Scenario{
		Name: "subject_lifecycle_pit",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: subject_lifecycle_pit
bar: 1h
market: {select: spot}
universe:
  tags: [universe_pit]
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 2}
    weight: {total: 1}
portfolio:
  max_missing: 1
`
			cols := []string{"close", "m"}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(10*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			rows := map[int64]map[string]frame.Row{}
			add := func(i int, id string, p, m float64) {
				key := bars[i].StorageStart.Unix()
				if rows[key] == nil {
					rows[key] = map[string]frame.Row{}
				}
				rows[key][id] = frame.Row{SubjectID: id, DataTime: bars[i].StorageStart, Values: map[string]float64{"close": p, "m": m}}
			}
			// Bar 0: A、B 在市，C 未上市（即使脏带高分 C 行也不得入选），D 停牌未持仓也不得入选
			add(0, "A", 10, 100)
			add(0, "B", 10, 80)
			add(0, "C", 10, 999)
			add(0, "D", 10, 888)
			// Bar 1..4（连续 4 根 > LiquidateAfter=2）: A 停牌（已持仓，带前向填充价 10 不得成交也不得强平），B 正常，C 正式上市
			for i := 1; i <= 4; i++ {
				add(i, "A", 10, 100)
				add(i, "B", 10.5+float64(float64(i-1)*0.2), 80)
				add(i, "C", 10+float64(float64(i-1)*0.5), 200)
			}
			// Bar 5: A 复牌涨至 12，B 退市且无行，C=12，D 复牌但不在 PIT 标签中
			add(5, "A", 12, 90)
			add(5, "C", 12, 200)
			add(5, "D", 10, 500)
			// Bar 6: B 缺价第 2 根被清算；A 退市（带脏填充价 50 必须被剥离不成交）；D 加入 PIT 标签并入选
			add(6, "A", 50, 100)
			add(6, "C", 12.5, 200)
			add(6, "D", 10, 150)
			// Bar 7..9: A 退市满 2 根于 Bar 7 清算，之后正常持有 C、D
			for i := 7; i < 10; i++ {
				add(i, "A", 50, 100)
				add(i, "C", 12+float64(i-6), 200)
				add(i, "D", 10+float64(float64(i-6)*0.5), 150)
			}

			subjectsAt := func(barEnd time.Time) []frame.Subject {
				switch {
				case barEnd.Equal(bars[0].BarEnd):
					return []frame.Subject{
						{SubjectID: "A", Active: true},
						{SubjectID: "B", Active: true},
						{SubjectID: "C", Active: false},                  // 未上市
						{SubjectID: "D", Active: false, Suspended: true}, // 停牌且未持仓
					}
				case !barEnd.After(bars[4].BarEnd):
					return []frame.Subject{
						{SubjectID: "A", Active: false, Suspended: true}, // 连续 4 根停牌（> 清算阈值 2）
						{SubjectID: "B", Active: true},
						{SubjectID: "C", Active: true},
						{SubjectID: "D", Active: false, Suspended: true},
					}
				case barEnd.Equal(bars[5].BarEnd):
					return []frame.Subject{
						{SubjectID: "A", Active: true},  // 复牌
						{SubjectID: "B", Active: false}, // 退市
						{SubjectID: "C", Active: true},
						{SubjectID: "D", Active: true},
					}
				default:
					return []frame.Subject{
						{SubjectID: "A", Active: false}, // 退市
						{SubjectID: "B", Active: false}, // 退市
						{SubjectID: "C", Active: true},
						{SubjectID: "D", Active: true},
					}
				}
			}

			pitMembers := func(_ context.Context, barEnd time.Time, tagID string) ([]string, error) {
				if barEnd.Before(bars[6].BarEnd) {
					return []string{"A", "B", "C"}, nil
				}
				return []string{"A", "B", "C", "D"}, nil
			}

			return captureRun(ctx, "subject_lifecycle_pit", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []sim.Market{{Market: dsl.MarketSpot, SubjectsAt: subjectsAt}},
				Bars:     bars,
				Members:  pitMembers,
				Source:   &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSpot: {Rows: frame.RangeRows{Bars: rows}}}},
				Options: sim.Options{
					InitialEquity:             100,
					SpotFeeBps:                5,
					MissingPriceLiquidateBars: 2,
					LiquidateSet:              true,
				},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			// Bar 0 不得含未上市 C 和停牌未持仓 D
			for _, tgt := range snap.Bars[0].Targets {
				if tgt.InstrumentID == "C" || tgt.InstrumentID == "D" {
					return fmt.Errorf("Bar 0 不应选中未上市或停牌未持仓标的：%s", tgt.InstrumentID)
				}
			}
			// Bar 1..4 连续停牌（4 根 > LiquidateAfter=2）：A 始终为 hold 冻结且不被强平清算
			for i := 1; i <= 4; i++ {
				var aFrozen bool
				for _, tgt := range snap.Bars[i].Targets {
					if tgt.InstrumentID == "A" && tgt.Hold {
						aFrozen = true
					}
				}
				if !aFrozen || snap.Bars[i].Frozen != 1 || len(snap.Bars[i].Outcome.Liquidated) != 0 {
					return fmt.Errorf("Bar %d 连续停牌持仓 A 应持续冻结且不强平：frozen=%d liq=%v", i, snap.Bars[i].Frozen, snap.Bars[i].Outcome.Liquidated)
				}
			}
			// Bar 6 清算 B，Bar 7 清算退市 A（脏价 50 不得误成交）
			if len(snap.Bars[6].Outcome.Liquidated) != 1 || snap.Bars[6].Outcome.Liquidated[0] != "B|spot" {
				return fmt.Errorf("Bar 6 应清算退市的 B：%v", snap.Bars[6].Outcome.Liquidated)
			}
			if len(snap.Bars[7].Outcome.Liquidated) != 1 || snap.Bars[7].Outcome.Liquidated[0] != "A|spot" {
				return fmt.Errorf("Bar 7 应清算退市的 A：%v", snap.Bars[7].Outcome.Liquidated)
			}
			return nil
		},
	}
}

// 12. 扩展对照样例：drift 策略池漂移与高杠杆成员爆仓（覆盖 stepDrift 与成员账本爆仓比例归零）。
func scenarioPoolDriftAndBankrupt() Scenario {
	return Scenario{
		Name: "pool_drift_and_bankrupt",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			longDSL := `name: m_long
bar: 1h
market: {select: swap}
rules:
  - id: r
    type: rank
    side: long
    score: "m_l"
    select: {top: 1}
    weight: {total: 4}
portfolio: {leverage: 5}
`
			shortDSL := `name: m_short
bar: 1h
market: {select: swap}
rules:
  - id: r
    type: rank
    side: short
    score: "m_s"
    select: {top: 1}
    weight: {total: 1}
portfolio: {leverage: 2}
`
			poolDSL := `name: pool_drift_bankrupt
bar: 1h
strategy_pool:
  members:
    - {id: m_long, strategy: s_long}
    - {id: m_short, strategy: s_short}
  allocation:
    method: drift
    ratios: {m_long: 0.5, m_short: 0.5}
    sides:
      long: {rebalance: periodic, period_bars: 3}
  fees: {swap_bps: 3}
portfolio: {leverage: 5}
`
			cols := []string{"close", "m_l", "m_s"}
			resL, progL, err := compileSingle(longDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			resS, progS, err := compileSingle(shortDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			poolStrat, err := dsl.Parse([]byte(poolDSL))
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			poolStrat.Market = dsl.SingleMarket(dsl.MarketSwap)
			poolRes := frame.NewResolved(poolStrat, period.DefaultCalendar, "1h", cols, nil, nil)
			clock, err := period.PoolClock(poolRes.Calendar, poolRes.Bar, *poolStrat.Pool)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			cfg, err := pool.NewConfig(poolStrat, poolRes.Market, map[string]dsl.Strategy{"m_long": progL.Strategy, "m_short": progS.Strategy}, clock)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			start := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(8*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			rows := map[int64]map[string]frame.Row{}
			// Bar 0..3: X 缓涨，触发 drift 漂移与第 3 根侧内再平衡；Bar 4: X 暴跌 40%（4 倍多头成员 m_long 权益跌穿 0 爆仓）；Bar 5..7: m_long 比例归零，仅 m_short 继续运行。
			pxX := []float64{100, 105, 110, 115, 65, 66, 67, 68}
			pxY := []float64{100, 99, 98, 97, 96, 95, 94, 93}
			for i, b := range bars {
				rows[b.StorageStart.Unix()] = map[string]frame.Row{
					"X": {SubjectID: "X", DataTime: b.StorageStart, Values: map[string]float64{"close": pxX[i], "m_l": 10, "m_s": 1}},
					"Y": {SubjectID: "Y", DataTime: b.StorageStart, Values: map[string]float64{"close": pxY[i], "m_l": 1, "m_s": 10}},
				}
			}
			mkt := []sim.Market{{Market: dsl.MarketSwap, Subjects: makeSubjects("X", "Y")}}
			src := &sim.MemorySource{Segments: map[string]sim.MarketSegment{dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rows}}}}
			return capturePoolRun(ctx, "pool_drift_and_bankrupt", sim.PoolRunRequest{
				Config:        cfg,
				Resolved:      poolRes,
				PricesMarkets: mkt,
				Members: []sim.PoolMember{
					{ID: "m_long", Resolved: resL, Program: progL, Markets: mkt},
					{ID: "m_short", Resolved: resS, Program: progS, Markets: mkt},
				},
				Bars:          bars,
				MemberSources: map[string]sim.BarSource{"m_long": src, "m_short": src},
				Options:       sim.Options{InitialEquity: 100, SwapFeeBps: 3},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			var sawDrift, sawBankrupt bool
			for _, b := range snap.Bars {
				if b.Summary.Pool != nil && b.Summary.Pool.Drift != nil && b.Summary.Pool.Drift.Phase == engine.DriftRunning {
					sawDrift = true
				}
				if b.Summary.Pool != nil {
					for _, m := range b.Summary.Pool.Members {
						if m.ID == "m_long" && m.Bankrupt {
							sawBankrupt = true
						}
					}
				}
			}
			if !sawDrift {
				return errors.New("未触发 drift 运行期漂移")
			}
			if !sawBankrupt {
				return errors.New("未触发高杠杆成员 m_long 爆仓")
			}
			return nil
		},
	}
}

// dynamicParamSource 模拟“因子现算”逐期接收 EvaluateParams 输出的动态参数，并把生效参数写回行与 Applied(key)。
type dynamicParamSource struct {
	market   string
	bars     []period.PeriodBoundaries
	baseRows map[int64]map[string]frame.Row
	applied  map[int64]engine.ParamSet
	current  engine.ParamSet
}

func (s *dynamicParamSource) Load(_ context.Context, segment []period.PeriodBoundaries, nextParams engine.ParamSet) (map[string]sim.MarketSegment, error) {
	if s.applied == nil {
		s.applied = map[int64]engine.ParamSet{}
	}
	if len(nextParams) > 0 {
		s.current = nextParams
	}
	out := make(map[int64]map[string]frame.Row, len(segment))
	for _, b := range segment {
		key := b.StorageStart.Unix()
		srcRowMap := s.baseRows[key]
		rowMap := make(map[string]frame.Row, len(srcRowMap))
		if len(s.current) > 0 {
			s.applied[key] = s.current
		}
		for id, r := range srcRowMap {
			copied := frame.Row{SubjectID: r.SubjectID, DataTime: r.DataTime, Values: map[string]float64{}}
			for k, v := range r.Values {
				copied.Values[k] = v
			}
			if wVal, ok := s.current["bias__var"]["window"]; ok {
				effW := wVal.Default
				if ov, hasOv := wVal.Overrides[id]; hasOv {
					effW = ov
				}
				copied.Params = map[string]map[string]float64{
					"bias__var": {"window": effW},
				}
			} else {
				copied.Params = map[string]map[string]float64{
					"bias__var": {"window": 20},
				}
			}
			rowMap[id] = copied
		}
		out[key] = rowMap
	}
	return map[string]sim.MarketSegment{s.market: {Rows: frame.RangeRows{Bars: out}}}, nil
}

func (s *dynamicParamSource) End() time.Time                   { return time.Time{} }
func (s *dynamicParamSource) Applied(at int64) engine.ParamSet { return s.applied[at] }
func (s *dynamicParamSource) Rejected(int64) []string          { return nil }
func (s *dynamicParamSource) Close(context.Context) error      { return nil }

// 13. 扩展对照样例：factor_params（default + per_subject）与 params() 函数求值（覆盖 M3a-1 字节码 VM 调参语义）。
func scenarioFactorParamsEval() Scenario {
	return Scenario{
		Name: "factor_params_eval",
		Run: func(ctx context.Context) (ScenarioSnapshot, error) {
			rawDSL := `name: factor_params_eval
bar: 1h
market: {select: spot}
factor_params:
  bias__var:
    window:
      default: "20"
      per_subject: "10 + rank(vol) * 20"
rules:
  - id: r
    type: rank
    score: "bias__var + params(\"bias__var\", \"window\") * 0.01"
    select: {top: 2}
    weight: {total: 1}
`
			cols := []string{"close", "bias__var", "vol"}
			resolved, program, err := compileSingle(rawDSL, period.DefaultCalendar, "1h", cols, nil, nil)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			resolved.FactorParams = map[string][]frame.ParamDecl{
				"bias__var": {
					{Name: "window", Type: "int", Default: 20, Min: 5, Max: 60},
				},
			}
			start := time.Date(2026, 4, 12, 0, 0, 0, 0, time.UTC)
			bars, err := period.ReplayBars(period.DefaultCalendar, "1h", start, start.Add(6*time.Hour), 100)
			if err != nil {
				return ScenarioSnapshot{}, err
			}
			ids := []string{"A", "B", "C", "D"}
			baseRows := map[int64]map[string]frame.Row{}
			for i, b := range bars {
				key := b.StorageStart.Unix()
				baseRows[key] = map[string]frame.Row{}
				for idx, id := range ids {
					rot := (idx + i) % len(ids)
					baseRows[key][id] = frame.Row{
						SubjectID: id,
						DataTime:  b.StorageStart,
						Values: map[string]float64{
							"close":     10 + float64(idx) + float64(float64(i)*0.5),
							"bias__var": float64(rot) * 0.25,
							"vol":       float64(idx+1) * 100,
						},
					}
				}
			}
			src := &dynamicParamSource{market: dsl.MarketSpot, bars: bars, baseRows: baseRows}
			return captureRun(ctx, "factor_params_eval", sim.RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []sim.Market{{Market: dsl.MarketSpot, Subjects: makeSubjects(ids...)}},
				Bars:     bars,
				Source:   src,
				Options: sim.Options{
					InitialEquity: 100,
					SpotFeeBps:    5,
					IsCompute:     true,
					ChunkBars:     1,
				},
			})
		},
		Verify: func(snap ScenarioSnapshot) error {
			if snap.Metrics.OKBars != 6 {
				return fmt.Errorf("期望 6 根 OK，实际 %d", snap.Metrics.OKBars)
			}
			// ChunkBars=1 下，Bar 0 EvaluateParams 产出的 per_subject 参数从 Bar 1 起在 BarSnapshot.Params 生效。
			p1 := snap.Bars[1].Params["bias__var"]["window"]
			if p1.Default != 20 || len(p1.Overrides) != 4 {
				return fmt.Errorf("Bar 1 应捕获 EvaluateParams 产出的 default=20 与 4 个 per_subject 覆盖：got=%+v", p1)
			}
			return nil
		},
	}
}
