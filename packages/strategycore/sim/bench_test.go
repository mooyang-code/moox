package sim

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

const benchSimple300YAML = `name: bench_simple_300_24b
bar: 1h
market: {select: swap}
rules:
  - id: long_leg
    type: rank
    side: long
    filter: "vol > 0"
    score: "rank(m) + zscore(n)"
    select: {top: 20}
    holding: {bars: 24, offsets: [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23]}
    weight: {total: 0.5, method: equal}
  - id: short_leg
    type: rank
    side: short
    filter: "vol > 0"
    score: "rank(m) + zscore(n)"
    select: {bottom: 20}
    holding: {bars: 24, offsets: [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23]}
    weight: {total: 0.5, method: equal}
portfolio:
  leverage: 2.0
  max_missing: 0.2
`

const benchComplexXS3FYAML = `name: crypto_alt_rs_xs3f_swap_1h
bar: 1h
market: {select: swap}
sources:
  daily: {bar: 1d}
universe:
  tags: [binance_swap]
  exclude: [BTC-USDT, USDC-USDT, FDUSD-USDT]
  min_age_bars: 720
rules:
  - id: eng_a_alt_short
    name: 引擎A弱势山寨空头
    type: rank
    side: short
    filter: "daily.enga_alpha__in_short > 0.5 && fr_guard_a__allow > 0.5"
    score: "-daily.enga_alpha__cci_pct"
    select: {top: 10000}
    holding: {bars: 120, offsets: [0, 24, 48, 72, 96]}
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
      min_age_bars: 2880
    filter: "daily.engb_xs3f__long_ok > 0.5"
    score: "daily.engb_xs3f__score"
    select: {top: 10000}
    holding: {bars: 168, offsets: [0, 24, 48, 72, 96, 120, 144]}
    weight:
      total: 0.1429
      method: column
      column: daily.engb_xs3f__inv_vol_w
      cap: 0.0107
    stop: {loss: 0.30, price: extreme, cooldown_bars: 168}
    on_missing: {keep_bars: 6}

  - id: eng_b_short
    name: 引擎B截面三因子空头
    type: rank
    side: short
    universe:
      min_age_bars: 1440
    filter: "daily.engb_xs3f__short_ok > 0.5 && fr_guard_b__allow > 0.5"
    score: "-daily.engb_xs3f__score"
    select: {top: 10000}
    holding: {bars: 168, offsets: [0, 24, 48, 72, 96, 120, 144]}
    weight:
      total: 0.1429
      method: column
      column: daily.engb_xs3f__inv_vol_w
      cap: 0.0107
    scale:
      expr: "fr_guard_b__allow"
      max: 1
    stop: {loss: 0.30, price: extreme, cooldown_bars: 168}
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
  min_universe: 20
`

type benchFixture struct {
	program  *dsl.Program
	resolved frame.Resolved
	markets  []Market
	bars     []period.PeriodBoundaries
	source   BarSource
	members  frame.Membership
	opts     Options
}

func buildSimple300Fixture(tb testing.TB, numSyms, numBars int) benchFixture {
	tb.Helper()
	strategy, err := dsl.Parse([]byte(benchSimple300YAML))
	if err != nil {
		tb.Fatal(err)
	}
	program, err := dsl.Compile(strategy, []string{"close", "m", "n", "vol"})
	if err != nil {
		tb.Fatal(err)
	}
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "m", "n", "vol"}, nil, nil)
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	bars := make([]period.PeriodBoundaries, numBars)
	for i := 0; i < numBars; i++ {
		b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
		if err != nil {
			tb.Fatal(err)
		}
		bars[i] = b
	}

	rng := rand.New(rand.NewPCG(20250101, 1001))
	subjects := make([]frame.Subject, numSyms)
	prices := make([]float64, numSyms)
	for i := 0; i < numSyms; i++ {
		subjects[i] = frame.Subject{SubjectID: fmt.Sprintf("SYM%03d-USDT", i), Active: true}
		prices[i] = 10 + rng.Float64()*90
	}

	rowBars := make(map[int64]map[string]frame.Row, numBars)
	for t := 0; t < numBars; t++ {
		k := bars[t].StorageStart.Unix()
		bySym := make(map[string]frame.Row, numSyms)
		for i := 0; i < numSyms; i++ {
			prices[i] = math.Max(0.5, prices[i]*(1+(rng.Float64()-0.5)*0.02))
			bySym[subjects[i].SubjectID] = frame.Row{
				DataTime: bars[t].StorageStart,
				Values: map[string]float64{
					"close": prices[i],
					"m":     rng.NormFloat64(),
					"n":     rng.NormFloat64(),
					"vol":   100 + rng.Float64()*1000,
				},
			}
		}
		rowBars[k] = bySym
	}

	seg := MarketSegment{
		Rows: frame.RangeRows{Bars: rowBars},
	}
	return benchFixture{
		program:  program,
		resolved: resolved,
		markets:  []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
		bars:     bars,
		source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSwap: seg}},
		opts: Options{
			InitialEquity: 10000,
			SpotFeeBps:    5,
			SwapFeeBps:    4,
			SlippageBps:   2,
			ChunkBars:     numBars,
			Explain:       false,
		},
	}
}

func buildComplexXS3FFixture(tb testing.TB, numSyms, numBars int) benchFixture {
	tb.Helper()
	strategy, err := dsl.Parse([]byte(benchComplexXS3FYAML))
	if err != nil {
		tb.Fatal(err)
	}
	cols := []string{
		"close", "high", "low",
		"fr_guard_a__allow", "fr_guard_b__allow",
		"daily.enga_alpha__in_short", "daily.enga_alpha__cci_pct",
		"daily.enga_alpha__inv_vol_w", "daily.enga_alpha__btc_fill",
		"daily.enga_vt12", "daily.enga_regime__reg_sc",
		"daily.engb_xs3f__long_ok", "daily.engb_xs3f__short_ok",
		"daily.engb_xs3f__score", "daily.engb_xs3f__inv_vol_w",
		"daily.engb_hedge",
	}
	program, err := dsl.Compile(strategy, cols)
	if err != nil {
		tb.Fatal(err)
	}
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h",
		[]string{"close", "high", "low", "fr_guard_a__allow", "fr_guard_b__allow"},
		nil,
		map[string]frame.SourceBinding{
			"daily": {
				Calendar: period.DefaultCalendar,
				Bar:      "1d",
				ViewColumns: []string{
					"enga_alpha__in_short", "enga_alpha__cci_pct",
					"enga_alpha__inv_vol_w", "enga_alpha__btc_fill",
					"enga_vt12", "enga_regime__reg_sc",
					"engb_xs3f__long_ok", "engb_xs3f__short_ok",
					"engb_xs3f__score", "engb_xs3f__inv_vol_w",
					"engb_hedge",
				},
			},
		},
	)

	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	bars := make([]period.PeriodBoundaries, numBars)
	for i := 0; i < numBars; i++ {
		b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
		if err != nil {
			tb.Fatal(err)
		}
		bars[i] = b
	}

	rng := rand.New(rand.NewPCG(20250101, 2002))
	subjects := make([]frame.Subject, numSyms)
	tagMembers := make([]string, numSyms)
	prices := make([]float64, numSyms)
	subjects[0] = frame.Subject{SubjectID: "BTC-USDT", Active: true}
	tagMembers[0] = "BTC-USDT"
	prices[0] = 60000
	for i := 1; i < numSyms; i++ {
		id := fmt.Sprintf("ALT%03d-USDT", i)
		subjects[i] = frame.Subject{SubjectID: id, Active: true}
		tagMembers[i] = id
		prices[i] = 1 + rng.Float64()*200
	}

	presence := frame.NewPresence(resolved, nil)
	// 所有标的在回放起点前已存在足够历史，满足 720/1440/2880 探针
	firstIdx := bars[0].BarIndex
	for _, s := range subjects {
		presence.AddIndex(s.SubjectID, firstIdx-2880)
		presence.AddIndex(s.SubjectID, firstIdx-1440)
		presence.AddIndex(s.SubjectID, firstIdx-720)
	}
	for t := 0; t < numBars; t++ {
		if t%24 == 0 {
			for _, s := range subjects {
				presence.AddIndex(s.SubjectID, bars[t].BarIndex-2880)
				presence.AddIndex(s.SubjectID, bars[t].BarIndex-1440)
				presence.AddIndex(s.SubjectID, bars[t].BarIndex-720)
			}
		}
	}

	// 构造 daily 源行（按日历覆盖所有 as-of bar）
	dailyBars := make(map[int64]map[string]frame.Row, numBars/24+4)
	seenDaily := make(map[int64]bool)
	for t := 0; t < numBars; t++ {
		sb, err := resolved.Sources["daily"].Period(bars[t].BarEnd)
		if err != nil {
			tb.Fatal(err)
		}
		dk := sb.StorageStart.Unix()
		if seenDaily[dk] {
			continue
		}
		seenDaily[dk] = true
		bySym := make(map[string]frame.Row, numSyms)
		hedge := (rng.Float64() - 0.5) * 0.6
		vt12 := 0.5 + rng.Float64()*0.5
		regSc := 0.8 + rng.Float64()*0.2
		for i := 0; i < numSyms; i++ {
			id := subjects[i].SubjectID
			score := rng.NormFloat64()
			inShort := 0.0
			if i > 0 && i <= 40 {
				inShort = 1.0
			}
			longOK := 0.0
			if i > 40 && i <= 80 {
				longOK = 1.0
			}
			shortOK := 0.0
			if i > 80 && i <= 120 {
				shortOK = 1.0
			}
			bySym[id] = frame.Row{
				DataTime: sb.StorageStart,
				Values: map[string]float64{
					"enga_alpha__in_short":  inShort,
					"enga_alpha__cci_pct":   rng.Float64(),
					"enga_alpha__inv_vol_w": 0.01 + rng.Float64()*0.05,
					"enga_alpha__btc_fill":  0.9,
					"enga_vt12":             vt12,
					"enga_regime__reg_sc":   regSc,
					"engb_xs3f__long_ok":    longOK,
					"engb_xs3f__short_ok":   shortOK,
					"engb_xs3f__score":      score,
					"engb_xs3f__inv_vol_w":  0.01 + rng.Float64()*0.05,
					"engb_hedge":            hedge,
				},
			}
		}
		dailyBars[dk] = bySym
	}

	rowBars := make(map[int64]map[string]frame.Row, numBars)
	for t := 0; t < numBars; t++ {
		k := bars[t].StorageStart.Unix()
		bySym := make(map[string]frame.Row, numSyms)
		for i := 0; i < numSyms; i++ {
			prices[i] = math.Max(0.1, prices[i]*(1+(rng.Float64()-0.5)*0.02))
			bySym[subjects[i].SubjectID] = frame.Row{
				DataTime: bars[t].StorageStart,
				Values: map[string]float64{
					"close":             prices[i],
					"high":              prices[i] * 1.01,
					"low":               prices[i] * 0.99,
					"fr_guard_a__allow": 1.0,
					"fr_guard_b__allow": 1.0,
				},
			}
		}
		rowBars[k] = bySym
	}

	seg := MarketSegment{
		Rows:    frame.RangeRows{Bars: rowBars},
		Ages:    presence,
		Sources: map[string]frame.RangeRows{"daily": {Bars: dailyBars}},
	}
	members := func(_ context.Context, _ time.Time, tag string) ([]string, error) {
		if tag == "binance_swap" {
			return tagMembers, nil
		}
		return nil, nil
	}
	return benchFixture{
		program:  program,
		resolved: resolved,
		markets:  []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
		bars:     bars,
		source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSwap: seg}},
		members:  members,
		opts: Options{
			InitialEquity: 10000,
			SpotFeeBps:    5,
			SwapFeeBps:    4,
			SlippageBps:   2,
			ChunkBars:     numBars,
			Explain:       false,
		},
	}
}

func BenchmarkSimple300Dense(b *testing.B) {
	fix := buildSimple300Fixture(b, 300, 480)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Run(ctx, RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Options:  fix.opts,
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkComplexXS3FDense(b *testing.B) {
	fix := buildComplexXS3FFixture(b, 300, 480)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Run(ctx, RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Members:  fix.members,
			Options:  fix.opts,
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSimple300Dense8760(b *testing.B) {
	fix := buildSimple300Fixture(b, 300, 8760)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Run(ctx, RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Options:  fix.opts,
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkComplexXS3FDense8760(b *testing.B) {
	fix := buildComplexXS3FFixture(b, 300, 8760)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Run(ctx, RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Members:  fix.members,
			Options:  fix.opts,
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func runParallel10(b *testing.B, fn func() error) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		errCh := make(chan error, 10)
		for w := 0; w < 10; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := fn(); err != nil {
					errCh <- err
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			b.Fatal(err)
		}
	}
}

// BenchmarkSimple300Dense8760Parallel10 按 10 并发同时跑 10 路完整 300×8760 回测（每轮 87600 bar）。
func BenchmarkSimple300Dense8760Parallel10(b *testing.B) {
	fix := buildSimple300Fixture(b, 300, 8760)
	ctx := context.Background()
	runParallel10(b, func() error {
		_, err := Run(ctx, RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Options:  fix.opts,
		})
		return err
	})
}

// BenchmarkComplexXS3FDense8760Parallel10 按 10 并发同时跑 10 路完整复杂策略 300×8760 回测（每轮 87600 bar）。
func BenchmarkComplexXS3FDense8760Parallel10(b *testing.B) {
	fix := buildComplexXS3FFixture(b, 300, 8760)
	ctx := context.Background()
	runParallel10(b, func() error {
		_, err := Run(ctx, RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Members:  fix.members,
			Options:  fix.opts,
		})
		return err
	})
}
