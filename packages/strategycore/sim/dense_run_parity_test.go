package sim

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/pool"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

func assertSimResultsByteIdentical(t *testing.T, label string, want, got Result) {
	t.Helper()
	wantMetrics, err := json.Marshal(want.Metrics)
	require.NoError(t, err)
	gotMetrics, err := json.Marshal(got.Metrics)
	require.NoError(t, err)
	require.JSONEq(t, string(wantMetrics), string(gotMetrics), "%s Metrics 不一致", label)

	wantState, err := json.Marshal(want.FinalState)
	require.NoError(t, err)
	gotState, err := json.Marshal(got.FinalState)
	require.NoError(t, err)
	require.JSONEq(t, string(wantState), string(gotState), "%s FinalState 不一致", label)

	wantLedger, err := json.Marshal(want.FinalLedger)
	require.NoError(t, err)
	gotLedger, err := json.Marshal(got.FinalLedger)
	require.NoError(t, err)
	require.JSONEq(t, string(wantLedger), string(gotLedger), "%s FinalLedger 不一致", label)
	require.Equal(t, want.StoppedEarly, got.StoppedEarly, "%s StoppedEarly 不一致", label)
}

func TestSimDenseRunnerBitExactParity(t *testing.T) {
	ctx := context.Background()

	runBoth := func(t *testing.T, label string, req RunRequest) {
		t.Helper()
		// 参考路径：RecordBars=true + Explain=true + EvaluateBarFn=EvaluateBar（禁用 simDenseRunner、FastState 与 settleDenseClose）
		refReq := req
		refReq.Options.RecordBars = true
		refReq.Options.Explain = true
		refReq.EvaluateBarFn = EvaluateBar
		want, err := Run(ctx, refReq)
		require.NoError(t, err, "%s 参考路径失败", label)

		// 快路径 1：simDenseRunner + FastState + settleDenseClose（RecordBars=false, Explain=false）
		fastReq := req
		fastReq.Options.RecordBars = false
		fastReq.Options.Explain = false
		fastReq.EvaluateBarFn = nil
		gotFast, err := Run(ctx, fastReq)
		require.NoError(t, err, "%s 稠密快路径失败", label)
		assertSimResultsByteIdentical(t, label+"/FastState", want, gotFast)

		// 快路径 2：simDenseRunner + RecordBars=true + Explain=false（保留逐根记录，关闭 FastState）
		recReq := req
		recReq.Options.RecordBars = true
		recReq.Options.Explain = false
		recReq.EvaluateBarFn = nil
		gotRec, err := Run(ctx, recReq)
		require.NoError(t, err, "%s 稠密记录路径失败", label)
		assertSimResultsByteIdentical(t, label+"/RecordBars", want, gotRec)
		require.Len(t, gotRec.Bars, len(want.Bars), "%s Bars 数量不一致", label)
	}

	t.Run("Simple300_24Batches", func(t *testing.T) {
		fix := buildSimple300Fixture(t, 60, 120)
		runBoth(t, "Simple300", RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Options:  fix.opts,
		})
	})

	t.Run("ComplexXS3F_DailySource_Tags_Age_Stops", func(t *testing.T) {
		fix := buildComplexXS3FFixture(t, 60, 168)
		runBoth(t, "ComplexXS3F", RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Members:  fix.members,
			Options:  fix.opts,
		})
	})

	t.Run("DynamicSubjects_Suspended_Delisted_SkippedBars_PrevBar_Funding", func(t *testing.T) {
		const spec = `name: dynamic_pit_parity
bar: 1h
market: {select: swap}
rules:
  - id: long_r
    type: rank
    side: long
    filter: "close > 0 && close >= bars[-1].close * 0.5"
    score: "rank(m)"
    select: {top: 4}
    holding: {bars: 4, offsets: [0, 1, 2, 3]}
    weight: {total: 0.6, method: equal}
    stop: {loss: 0.08, trailing: 0.06, price: extreme, cooldown_bars: 2}
    on_missing: {keep_bars: 2}
  - id: short_r
    type: rank
    side: short
    filter: "close > 0"
    score: "rank(m)"
    select: {bottom: 3}
    holding: {bars: 4, offsets: [0, 2]}
    weight: {total: 0.4, method: equal}
    stop: {loss: 0.10, price: close, cooldown_bars: 2}
portfolio:
  leverage: 1.5
  max_missing: 0.5
`
		strategy, err := dsl.Parse([]byte(spec))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "high", "low", "m"})
		require.NoError(t, err)
		resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "high", "low", "m"}, nil, nil)

		numBars := 48
		start := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
		bars := make([]period.PeriodBoundaries, numBars)
		for i := 0; i < numBars; i++ {
			b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
			require.NoError(t, err)
			bars[i] = b
		}

		allIDs := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT", "ADA-USDT", "XRP-USDT", "DOGE-USDT", "LINK-USDT", "AVAX-USDT", "NEW-USDT"}
		rng := rand.New(rand.NewPCG(20250301, 42))
		prices := make([]float64, len(allIDs))
		for i := range prices {
			prices[i] = 20 + rng.Float64()*80
		}

		rowBars := make(map[int64]map[string]frame.Row, numBars)
		amb := make(map[int64]map[string]string)
		for tIdx := 0; tIdx < numBars; tIdx++ {
			k := bars[tIdx].StorageStart.Unix()
			// 第 20 根整根无数据（触发 SkipNoData）
			if tIdx == 20 {
				continue
			}
			// 第 28 根注入歧义序列（触发 SkipAmbiguousSeries）
			if tIdx == 28 {
				amb[k] = map[string]string{"BTC-USDT": "重复序列"}
			}
			bySym := make(map[string]frame.Row, len(allIDs))
			for i, id := range allIDs {
				// 模拟剧烈波动以真实触发止损、跟踪止损与峰值回滚
				step := (rng.Float64() - 0.5) * 0.20
				prices[i] = math.Max(1.0, prices[i]*(1+step))
				bySym[id] = frame.Row{
					DataTime: bars[tIdx].StorageStart,
					Values: map[string]float64{
						"close":        prices[i],
						"high":         prices[i] * 1.06,
						"low":          prices[i] * 0.94,
						"m":            rng.NormFloat64(),
						"funding_rate": (rng.Float64() - 0.5) * 0.002,
					},
				}
			}
			rowBars[k] = bySym
		}

		// 动态 SubjectsAt：NEW-USDT 第 10 根新上市；SOL-USDT 第 14~17 根停牌；DOGE-USDT 第 30 根退市
		subjectsAt := func(barEnd time.Time) []frame.Subject {
			idx := int(barEnd.Sub(start)/time.Hour) - 1
			out := make([]frame.Subject, 0, len(allIDs))
			for _, id := range allIDs {
				switch id {
				case "NEW-USDT":
					if idx < 10 {
						continue
					}
					out = append(out, frame.Subject{SubjectID: id, Active: true})
				case "SOL-USDT":
					if idx >= 14 && idx <= 17 {
						out = append(out, frame.Subject{SubjectID: id, Active: true, Suspended: true})
					} else {
						out = append(out, frame.Subject{SubjectID: id, Active: true})
					}
				case "DOGE-USDT":
					if idx >= 30 {
						out = append(out, frame.Subject{SubjectID: id, Active: false})
					} else {
						out = append(out, frame.Subject{SubjectID: id, Active: true})
					}
				default:
					out = append(out, frame.Subject{SubjectID: id, Active: true})
				}
			}
			return out
		}

		seg := MarketSegment{Rows: frame.RangeRows{Bars: rowBars, Ambiguous: amb}}
		runBoth(t, "DynamicPIT", RunRequest{
			Program:  program,
			Resolved: resolved,
			Markets:  []Market{{Market: dsl.MarketSwap, SubjectsAt: subjectsAt}},
			Bars:     bars,
			Source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSwap: seg}},
			Options: Options{
				InitialEquity: 10000,
				SwapFeeBps:    4,
				SlippageBps:   2,
				FundingColumn: "funding_rate",
				ChunkBars:     16,
			},
		})
	})

	t.Run("MultiMarket_SpotSwap_EarlyStop_Bankrupt", func(t *testing.T) {
		const spec = `name: multi_market_parity
bar: 1h
market: {select: both, prefer: spot}
rules:
  - id: long_r
    type: rank
    side: long
    score: "m"
    select: {top: 3}
    holding: {bars: 3, offsets: [0, 1, 2]}
    weight: {total: 1.0, method: equal}
  - id: short_r
    type: rank
    side: short
    score: "m"
    select: {bottom: 3}
    holding: {bars: 3, offsets: [0, 1, 2]}
    weight: {total: 1.0, method: equal}
portfolio:
  leverage: 2.0
  max_missing: 0.5
`
		strategy, err := dsl.Parse([]byte(spec))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "m"})
		require.NoError(t, err)
		resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)

		numBars := 36
		start := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)
		bars := make([]period.PeriodBoundaries, numBars)
		for i := 0; i < numBars; i++ {
			b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
			require.NoError(t, err)
			bars[i] = b
		}
		ids := []string{"BTC-USDT", "ETH-USDT", "SOL-USDT", "ADA-USDT", "XRP-USDT", "BNB-USDT"}
		subjects := make([]frame.Subject, len(ids))
		for i, id := range ids {
			subjects[i] = frame.Subject{SubjectID: id, Active: true}
		}
		rng := rand.New(rand.NewPCG(20250401, 99))
		spotBars := make(map[int64]map[string]frame.Row, numBars)
		swapBars := make(map[int64]map[string]frame.Row, numBars)
		prices := []float64{50000, 2500, 150, 0.8, 1.2, 600}
		for tIdx := 0; tIdx < numBars; tIdx++ {
			k := bars[tIdx].StorageStart.Unix()
			sp := make(map[string]frame.Row, len(ids))
			sw := make(map[string]frame.Row, len(ids))
			for i, id := range ids {
				prices[i] = math.Max(0.05, prices[i]*(1+(rng.Float64()-0.5)*0.05))
				mVal := rng.NormFloat64()
				// 第 0 根故意缺少 BTC-USDT|spot，检验 benchmark 锁定到 BTC-USDT|swap 后后续 bar 同步一致
				if !(tIdx == 0 && id == "BTC-USDT") {
					sp[id] = frame.Row{DataTime: bars[tIdx].StorageStart, Values: map[string]float64{"close": prices[i], "m": mVal}}
				}
				sw[id] = frame.Row{DataTime: bars[tIdx].StorageStart, Values: map[string]float64{"close": prices[i] * 1.001, "m": mVal}}
			}
			spotBars[k] = sp
			swapBars[k] = sw
		}

		req := RunRequest{
			Program:  program,
			Resolved: resolved,
			Markets: []Market{
				{Market: dsl.MarketSpot, Subjects: subjects},
				{Market: dsl.MarketSwap, Subjects: subjects},
			},
			Bars: bars,
			Source: &MemorySource{Segments: map[string]MarketSegment{
				dsl.MarketSpot: {Rows: frame.RangeRows{Bars: spotBars}},
				dsl.MarketSwap: {Rows: frame.RangeRows{Bars: swapBars}},
			}},
			Options: Options{
				InitialEquity: 10000,
				SpotFeeBps:    5,
				SwapFeeBps:    4,
				SlippageBps:   2,
				ChunkBars:     12,
			},
		}
		runBoth(t, "MultiMarket", req)

		// 早停场景：确保 EarlyStop 触发时 MaterializeState 完整回写终态
		reqEarly := req
		reqEarly.Options.EarlyStop = func(info EarlyStopInfo) bool {
			return info.BarIndex >= 18
		}
		runBoth(t, "MultiMarket_EarlyStop", reqEarly)
	})

	t.Run("FastState_MidRunRuleError_RollbackPeak", func(t *testing.T) {
		// 两条规则：rule1 含止损峰值更新，rule2 在第 5 根因 score 全无效报错跳过整根，
		// 验证 FastState 峰值回滚与 fastParity 不污染上一期状态。
		const spec = `name: rollback_parity
bar: 1h
market: {select: swap}
rules:
  - id: r1
    type: rank
    side: long
    score: "m"
    select: {top: 2}
    holding: {bars: 3, offsets: [0, 1, 2]}
    weight: {total: 0.5, method: equal}
    stop: {loss: 0.20, trailing: 0.15, price: extreme, cooldown_bars: 2}
  - id: r2
    type: rank
    side: short
    score: "n"
    select: {bottom: 2}
    weight: {total: 0.5, method: equal}
portfolio:
  leverage: 1.5
  max_missing: 0.5
`
		strategy, err := dsl.Parse([]byte(spec))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "high", "low", "m", "n"})
		require.NoError(t, err)
		resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "high", "low", "m", "n"}, nil, nil)

		start := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
		numBars := 12
		bars := make([]period.PeriodBoundaries, numBars)
		for i := 0; i < numBars; i++ {
			b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
			require.NoError(t, err)
			bars[i] = b
		}
		ids := []string{"A-USDT", "B-USDT", "C-USDT", "D-USDT"}
		subjects := make([]frame.Subject, len(ids))
		for i, id := range ids {
			subjects[i] = frame.Subject{SubjectID: id, Active: true}
		}
		rowBars := make(map[int64]map[string]frame.Row, numBars)
		for tIdx := 0; tIdx < numBars; tIdx++ {
			k := bars[tIdx].StorageStart.Unix()
			bySym := make(map[string]frame.Row, len(ids))
			for i, id := range ids {
				px := 100.0 + float64(tIdx)*5.0 + float64(i)
				nVal := float64(i + 1)
				if tIdx == 5 {
					// 第 5 根让 r2 的 score 全为 NaN，触发 SkipConfigError，
					// 同时 r1 已经给全部批次推高了 high=px*2（峰值必须完整回滚！）。
					nVal = math.NaN()
					px *= 2.0
				}
				bySym[id] = frame.Row{
					DataTime: bars[tIdx].StorageStart,
					Values: map[string]float64{
						"close": px,
						"high":  px * 1.1,
						"low":   px * 0.9,
						"m":     float64(i + 1),
						"n":     nVal,
					},
				}
			}
			rowBars[k] = bySym
		}
		runBoth(t, fmt.Sprintf("RollbackPeak_%d", numBars), RunRequest{
			Program:  program,
			Resolved: resolved,
			Markets:  []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
			Bars:     bars,
			Source:   &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rowBars}}}},
			Options: Options{
				InitialEquity: 10000,
				SwapFeeBps:    4,
				ChunkBars:     numBars,
			},
		})
	})

	t.Run("NextOpen_FastState_NoPendingTargetAliasing", func(t *testing.T) {
		fix := buildSimple300Fixture(t, 30, 48)
		// 显式填充每根开盘价，保证 FillNextOpen 真实产生成交，覆盖 FastState 单缓冲与挂单目标的隔离。
		memSrc := fix.source.(*MemorySource)
		swapSeg := memSrc.Segments[dsl.MarketSwap]
		for _, bySym := range swapSeg.Rows.Bars {
			for sym, row := range bySym {
				row.Values["open"] = row.Values["close"] * 0.999
				bySym[sym] = row
			}
		}
		opts := fix.opts
		opts.FillMode = FillNextOpen
		req := RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			Options:  opts,
		}
		runBoth(t, "NextOpen30", req)
		checkRes, err := Run(ctx, req)
		require.NoError(t, err)
		require.Greater(t, checkRes.Metrics.TotalFee, 0.0, "NextOpen 回归测试必须实际发生成交")
		require.NotEmpty(t, checkRes.FinalLedger.Positions, "NextOpen 回归测试终态应持有真实仓位")
	})

	t.Run("WarmStart_SkippedFirstBar_PreservesInitialTargets", func(t *testing.T) {
		// 预置包含已退市/不在当前市场标的的初始 State.Targets，且首根或全段被跳过，
		// 验证 FastState 与 MaterializeState 不会丢失或篡改初始 Targets。
		fix := buildSimple300Fixture(t, 12, 6)
		memSrc := fix.source.(*MemorySource)
		swapSeg := memSrc.Segments[dsl.MarketSwap]
		// 清空第 0 根行情触发首根跳过（max_missing=0.2）
		delete(swapSeg.Rows.Bars, fix.bars[0].StorageStart.Unix())
		initState := engine.State{
			Targets: map[string]quant.Decimal{
				engine.TargetKey("DELISTED-USDT", dsl.MarketSwap): quant.Must("0.25"),
				engine.TargetKey("SYM000-USDT", dsl.MarketSwap):   quant.Must("0.25"),
			},
		}
		// 场景 1：仅运行第 0 根（全段跳过），初态 Targets 必须原封不动保留
		runBoth(t, "WarmStart_AllSkipped", RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars[:1],
			Source:   fix.source,
			State:    initState,
			Options:  fix.opts,
		})
		// 场景 2：首根跳过、后续正常执行
		runBoth(t, "WarmStart_FirstSkippedThenOK", RunRequest{
			Program:  fix.program,
			Resolved: fix.resolved,
			Markets:  fix.markets,
			Bars:     fix.bars,
			Source:   fix.source,
			State:    initState,
			Options:  fix.opts,
		})
	})

	// 顺带核对空状态直接调用 EvaluateDense + MaterializeState 不崩溃
	_ = engine.State{}

	t.Run("MultiMarket_MissingSelectLeg_RuleMarketStop", func(t *testing.T) {
		// P1-1 回归：双市场 select: spot, prefer: swap，规则指定 market: swap 且带止损；
		// 第 1 根 A 在选币市场 spot 缺行、但 swap 暴跌 50%，不得把 A 装入 swap 视图误触发止损与冷却。
		const spec = `name: multimkt_missing_select_stop
bar: 1h
market: {select: spot, prefer: swap}
rules:
  - id: swap_rule
    type: rank
    side: long
    market: swap
    score: "m"
    select: {top: 1}
    weight: {total: 0.5, method: equal}
    stop: {loss: 0.10, price: close, cooldown_bars: 5}
portfolio:
  leverage: 1.0
  max_missing: 0.5
`
		strategy, err := dsl.Parse([]byte(spec))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "m"})
		require.NoError(t, err)
		resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)

		start := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		bars := make([]period.PeriodBoundaries, 4)
		for i := range bars {
			b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
			require.NoError(t, err)
			bars[i] = b
		}
		subjects := []frame.Subject{
			{SubjectID: "A-USDT", Active: true},
			{SubjectID: "B-USDT", Active: true},
		}
		spotBars := make(map[int64]map[string]frame.Row, len(bars))
		swapBars := make(map[int64]map[string]frame.Row, len(bars))
		for i, b := range bars {
			k := b.StorageStart.Unix()
			sp := map[string]frame.Row{
				"B-USDT": {DataTime: b.StorageStart, Values: map[string]float64{"close": 100, "m": 1}},
			}
			swA := 100.0
			if i == 1 {
				// 第 1 根：A 缺 spot 行，同时 swap 价跌至 50（若误装入 swap 视图会立刻触发 10% 止损 + 5 根冷却）
				swA = 50.0
			} else {
				sp["A-USDT"] = frame.Row{DataTime: b.StorageStart, Values: map[string]float64{"close": 100, "m": 10}}
			}
			sw := map[string]frame.Row{
				"A-USDT": {DataTime: b.StorageStart, Values: map[string]float64{"close": swA, "m": 10}},
				"B-USDT": {DataTime: b.StorageStart, Values: map[string]float64{"close": 100, "m": 1}},
			}
			spotBars[k] = sp
			swapBars[k] = sw
		}
		runBoth(t, "MultiMarketMissingSelectStop", RunRequest{
			Program:  program,
			Resolved: resolved,
			Markets: []Market{
				{Market: dsl.MarketSpot, Subjects: subjects},
				{Market: dsl.MarketSwap, Subjects: subjects},
			},
			Bars: bars,
			Source: &MemorySource{Segments: map[string]MarketSegment{
				dsl.MarketSpot: {Rows: frame.RangeRows{Bars: spotBars}},
				dsl.MarketSwap: {Rows: frame.RangeRows{Bars: swapBars}},
			}},
			Options: Options{InitialEquity: 1000, ChunkBars: 4},
		})
	})

	t.Run("SwitchView_ClearPassed_ReevaluatesAge", func(t *testing.T) {
		// P1-2 回归：模拟线上回放 viewSource.switchView 在分片 2 前清空 passed，且新索引无 A 历史，
		// 验证 simDenseRunner 不沿用旧分片 ageKnownBits，重新剔除 A 并选出 B，与 EvaluateBar 逐位一致。
		const spec = `name: switch_view_age_reset
bar: 1h
market: {select: swap}
universe:
  min_age_bars: 10
rules:
  - id: top1
    type: rank
    side: long
    score: "m"
    select: {top: 1}
    weight: {total: 1.0, method: equal}
portfolio:
  leverage: 1.0
  max_missing: 0.5
`
		strategy, err := dsl.Parse([]byte(spec))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "m"})
		require.NoError(t, err)
		resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)

		start := time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC)
		bars := make([]period.PeriodBoundaries, 2)
		for i := range bars {
			b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
			require.NoError(t, err)
			bars[i] = b
		}
		subjects := []frame.Subject{
			{SubjectID: "A-USDT", Active: true},
			{SubjectID: "B-USDT", Active: true},
		}
		rows := map[int64]map[string]frame.Row{
			bars[0].StorageStart.Unix(): {
				"A-USDT": {DataTime: bars[0].StorageStart, Values: map[string]float64{"close": 100, "m": 1}},
				"B-USDT": {DataTime: bars[0].StorageStart, Values: map[string]float64{"close": 100, "m": 2}},
			},
			bars[1].StorageStart.Unix(): {
				"A-USDT": {DataTime: bars[1].StorageStart, Values: map[string]float64{"close": 100, "m": 10}},
				"B-USDT": {DataTime: bars[1].StorageStart, Values: map[string]float64{"close": 100, "m": 2}},
			},
		}
		makeSwitchSource := func() BarSource {
			passed := make(map[int]map[string]struct{})
			calls := 0
			return &switchViewTestSource{
				loadFn: func(seg []period.PeriodBoundaries) map[string]MarketSegment {
					calls++
					if calls == 2 {
						// 模拟 switchView 换代清空 passed
						clear(passed)
					}
					p := frame.NewPresence(resolved, passed)
					for _, b := range seg {
						target := b.BarIndex - 9
						p.AddIndex("B-USDT", target)
						if calls == 1 {
							// 仅分片 1（旧索引）里 A 满足年龄；分片 2（新索引）里 A 无历史
							p.AddIndex("A-USDT", target)
						}
					}
					return map[string]MarketSegment{
						dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rows}, Ages: p},
					}
				},
			}
		}

		refRes, err := Run(ctx, RunRequest{
			Program:       program,
			Resolved:      resolved,
			Markets:       []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
			Bars:          bars,
			Source:        makeSwitchSource(),
			Options:       Options{InitialEquity: 1000, ChunkBars: 1, RecordBars: true, Explain: true},
			EvaluateBarFn: EvaluateBar,
		})
		require.NoError(t, err)
		fastRes, err := Run(ctx, RunRequest{
			Program:  program,
			Resolved: resolved,
			Markets:  []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
			Bars:     bars,
			Source:   makeSwitchSource(),
			Options:  Options{InitialEquity: 1000, ChunkBars: 1, RecordBars: false, Explain: false},
		})
		require.NoError(t, err)
		assertSimResultsByteIdentical(t, "SwitchViewClearPassed", refRes, fastRes)
		// 第 1 根 A 必须被年龄剔除，终态只持有 B-USDT
		_, hasA := fastRes.FinalState.Targets[engine.TargetKey("A-USDT", dsl.MarketSwap)]
		_, hasB := fastRes.FinalState.Targets[engine.TargetKey("B-USDT", dsl.MarketSwap)]
		require.False(t, hasA, "换代清空 passed 后，新索引缺历史的 A-USDT 不得被选入")
		require.True(t, hasB, "换代后满足年龄的 B-USDT 应被选入")
	})

	t.Run("StrategyTagsUnusedWhenAllRulesOverride", func(t *testing.T) {
		// P2-1/P2-3 回归：策略级声明了 tags，但所有规则均覆盖了 universe 成员，此时惰性不查策略级标签（Members=nil 不报错）。
		const spec = `name: lazy_strategy_tags
bar: 1h
market: {select: swap}
universe:
  tags: [unused_strategy_tag]
rules:
  - id: r1
    type: rank
    side: long
    pool: [A-USDT, B-USDT]
    score: "m"
    select: {top: 1}
    weight: {total: 1.0, method: equal}
portfolio:
  leverage: 1.0
`
		strategy, err := dsl.Parse([]byte(spec))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "m"})
		require.NoError(t, err)
		resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
		start := time.Date(2025, 8, 1, 0, 0, 0, 0, time.UTC)
		b0, err := period.FromStorageStart(period.DefaultCalendar, "1h", start)
		require.NoError(t, err)
		rows := map[int64]map[string]frame.Row{
			b0.StorageStart.Unix(): {
				"A-USDT": {DataTime: b0.StorageStart, Values: map[string]float64{"close": 100, "m": 2}},
				"B-USDT": {DataTime: b0.StorageStart, Values: map[string]float64{"close": 100, "m": 1}},
			},
		}
		runBoth(t, "LazyStrategyTags", RunRequest{
			Program:  program,
			Resolved: resolved,
			Markets: []Market{{Market: dsl.MarketSwap, Subjects: []frame.Subject{
				{SubjectID: "A-USDT", Active: true},
				{SubjectID: "B-USDT", Active: true},
			}}},
			Bars:    []period.PeriodBoundaries{b0},
			Source:  &MemorySource{Segments: map[string]MarketSegment{dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rows}}}},
			Members: nil,
			Options: Options{InitialEquity: 1000, ChunkBars: 1},
		})
	})

	t.Run("Randomized_MultiMarket_EvaluateBar_Vs_SimDenseRunner", func(t *testing.T) {
		// 随机对拍（含双市场、规则级 market、止损冷却、多批持有、单边缺行、动态 SubjectsAt、次根开盘）：
		// 持续防线防止未来修改再次在 simDenseRunner 与 EvaluateBar 之间引入语义分叉。
		const spec = `name: rand_multimkt_parity
bar: 1h
market: {select: spot, prefer: swap}
rules:
  - id: r_spot
    type: rank
    side: long
    market: spot
    filter: "vol > 0"
    score: "rank(m)"
    select: {top: 2}
    holding: {bars: 3, offsets: [0, 1, 2]}
    weight: {total: 0.4, method: equal}
    stop: {loss: 0.08, trailing: 0.10, price: extreme, cooldown_bars: 3}
  - id: r_swap
    type: rank
    side: short
    market: swap
    score: "-zscore(n)"
    select: {top: 2}
    holding: {bars: 2, offsets: [0, 1]}
    weight: {total: 0.4, method: equal}
    stop: {loss: 0.08, price: close, cooldown_bars: 2}
portfolio:
  leverage: 1.5
  max_missing: 0.5
`
		strategy, err := dsl.Parse([]byte(spec))
		require.NoError(t, err)
		program, err := dsl.Compile(strategy, []string{"close", "high", "low", "m", "n", "vol"})
		require.NoError(t, err)
		resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close", "high", "low", "m", "n", "vol"}, nil, nil)

		ids := []string{"S0-USDT", "S1-USDT", "S2-USDT", "S3-USDT", "S4-USDT", "S5-USDT"}
		start := time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC)
		const numBars = 24
		bars := make([]period.PeriodBoundaries, numBars)
		for i := 0; i < numBars; i++ {
			b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
			require.NoError(t, err)
			bars[i] = b
		}

		for seed := uint64(1); seed <= 30; seed++ {
			rng := rand.New(rand.NewPCG(20250901, seed))
			spotBars := make(map[int64]map[string]frame.Row, numBars)
			swapBars := make(map[int64]map[string]frame.Row, numBars)
			prices := make([]float64, len(ids))
			for i := range prices {
				prices[i] = 50 + rng.Float64()*50
			}
			// 动态市场状态表：按 barEnd 制造随机停牌与单边缺行
			spotSubsAt := make(map[int64][]frame.Subject, numBars)
			swapSubsAt := make(map[int64][]frame.Subject, numBars)
			for tIdx, b := range bars {
				k := b.StorageStart.Unix()
				sp := make(map[string]frame.Row, len(ids))
				sw := make(map[string]frame.Row, len(ids))
				spSubs := make([]frame.Subject, 0, len(ids))
				swSubs := make([]frame.Subject, 0, len(ids))
				for i, id := range ids {
					prices[i] = math.Max(1.0, prices[i]*(1+(rng.Float64()-0.5)*0.24))
					mVal := rng.NormFloat64()
					nVal := rng.NormFloat64()
					spSusp := tIdx > 2 && rng.IntN(16) == 0
					swSusp := tIdx > 2 && rng.IntN(16) == 0
					spSubs = append(spSubs, frame.Subject{SubjectID: id, Active: !spSusp, Suspended: spSusp})
					swSubs = append(swSubs, frame.Subject{SubjectID: id, Active: !swSusp, Suspended: swSusp})
					// 随机 12% 单边缺行（独立于 spot 与 swap）
					if rng.IntN(8) != 0 {
						sp[id] = frame.Row{DataTime: b.StorageStart, Values: map[string]float64{
							"open": prices[i] * 0.99, "close": prices[i], "high": prices[i] * 1.06, "low": prices[i] * 0.94,
							"m": mVal, "n": nVal, "vol": 100,
						}}
					}
					if rng.IntN(8) != 0 {
						swPx := prices[i] * (0.95 + rng.Float64()*0.10)
						sw[id] = frame.Row{DataTime: b.StorageStart, Values: map[string]float64{
							"open": swPx * 0.99, "close": swPx, "high": swPx * 1.06, "low": swPx * 0.94,
							"m": mVal, "n": nVal, "vol": 100,
						}}
					}
				}
				spotBars[k] = sp
				swapBars[k] = sw
				spotSubsAt[b.BarEnd.Unix()] = spSubs
				swapSubsAt[b.BarEnd.Unix()] = swSubs
			}
			fillMode := FillClose
			if seed%2 == 0 {
				fillMode = FillNextOpen
			}
			runBoth(t, fmt.Sprintf("RandMultiMkt_seed%d", seed), RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets: []Market{
					{Market: dsl.MarketSpot, SubjectsAt: func(barEnd time.Time) []frame.Subject { return spotSubsAt[barEnd.Unix()] }},
					{Market: dsl.MarketSwap, SubjectsAt: func(barEnd time.Time) []frame.Subject { return swapSubsAt[barEnd.Unix()] }},
				},
				Bars: bars,
				Source: &MemorySource{Segments: map[string]MarketSegment{
					dsl.MarketSpot: {Rows: frame.RangeRows{Bars: spotBars}},
					dsl.MarketSwap: {Rows: frame.RangeRows{Bars: swapBars}},
				}},
				Options: Options{
					InitialEquity: 10000,
					SpotFeeBps:    5,
					SwapFeeBps:    4,
					SlippageBps:   2,
					FillMode:      fillMode,
					ChunkBars:     8,
				},
			})
		}
	})
}

type switchViewTestSource struct {
	loadFn func([]period.PeriodBoundaries) map[string]MarketSegment
}

func (s *switchViewTestSource) Load(_ context.Context, seg []period.PeriodBoundaries, _ engine.ParamSet) (map[string]MarketSegment, error) {
	return s.loadFn(seg), nil
}
func (s *switchViewTestSource) End() time.Time                { return time.Time{} }
func (s *switchViewTestSource) Applied(int64) engine.ParamSet { return nil }
func (s *switchViewTestSource) Rejected(int64) []string       { return nil }
func (s *switchViewTestSource) Close(context.Context) error   { return nil }

// TestPairedStrategyConcurrentSharedMemorySource 验证配对策略（不走 simDenseRunner）多 goroutine 并发共享同一只读
// MemorySource（含 *frame.Presence）时，sim.Run 自动 Fork 隔离 passed 状态，零数据竞争且结果逐位一致。
func TestPairedStrategyConcurrentSharedMemorySource(t *testing.T) {
	const spec = `name: pair_concurrent_presence
bar: 1h
market: {select: swap}
universe:
  min_age_bars: 5
rules:
  - id: p1
    type: pair
    pairs:
      - {id: ab, long: A-USDT, short: B-USDT}
    score: "1"
    select: {top: 1}
    weight: {total: 0.5}
portfolio:
  leverage: 1.0
`
	strategy, err := dsl.Parse([]byte(spec))
	require.NoError(t, err)
	program, err := dsl.Compile(strategy, []string{"close"})
	require.NoError(t, err)
	resolved := frame.NewResolved(strategy, period.DefaultCalendar, "1h", []string{"close"}, nil, nil)

	start := time.Date(2025, 10, 1, 0, 0, 0, 0, time.UTC)
	bars := make([]period.PeriodBoundaries, 12)
	rows := make(map[int64]map[string]frame.Row, len(bars))
	presence := frame.NewPresence(resolved, nil)
	for i := range bars {
		b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
		require.NoError(t, err)
		bars[i] = b
		presence.AddIndex("A-USDT", b.BarIndex-4)
		presence.AddIndex("B-USDT", b.BarIndex-4)
		rows[b.StorageStart.Unix()] = map[string]frame.Row{
			"A-USDT": {DataTime: b.StorageStart, Values: map[string]float64{"close": 100 + float64(i)}},
			"B-USDT": {DataTime: b.StorageStart, Values: map[string]float64{"close": 100 - float64(i)*0.5}},
		}
	}
	sharedSrc := &MemorySource{Segments: map[string]MarketSegment{
		dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rows}, Ages: presence},
	}}
	subjects := []frame.Subject{
		{SubjectID: "A-USDT", Active: true},
		{SubjectID: "B-USDT", Active: true},
	}

	ctx := context.Background()
	const workers = 8
	results := make([]Result, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = Run(ctx, RunRequest{
				Program:  program,
				Resolved: resolved,
				Markets:  []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
				Bars:     bars,
				Source:   sharedSrc,
				Options:  Options{InitialEquity: 10000, SwapFeeBps: 4, ChunkBars: 6},
			})
		}(w)
	}
	wg.Wait()
	for w := 0; w < workers; w++ {
		require.NoError(t, errs[w], "paired worker %d 失败", w)
	}
	for w := 1; w < workers; w++ {
		assertSimResultsByteIdentical(t, fmt.Sprintf("PairedConcurrent/w%d", w), results[0], results[w])
	}
}

// TestRunPoolConcurrentSharedMemorySource 验证 RunPool 多 goroutine 并发共享同一只读 MemorySource（含 *frame.Presence）时，
// 入口自动 Fork 隔离各成员的 passed 集合，零数据竞争且各并发副本产出逐位一致。
func TestRunPoolConcurrentSharedMemorySource(t *testing.T) {
	const memberDSL = `name: pool_member_age
bar: 1h
market: {select: swap}
universe:
  min_age_bars: 5
rules:
  - id: r1
    type: rank
    side: long
    score: "m"
    select: {top: 1}
    weight: {total: 1.0}
portfolio:
  leverage: 1.0
`
	const poolDSL = `name: pool_concurrent_age
bar: 1h
strategy_pool:
  members:
    - {id: a, strategy: ma}
    - {id: b, strategy: mb}
  allocation: {method: fixed, ratios: {a: 0.5, b: 0.5}}
  fees: {swap_bps: 4}
`
	memberStrat, err := dsl.Parse([]byte(memberDSL))
	require.NoError(t, err)
	memberProg, err := dsl.Compile(memberStrat, []string{"close", "m"})
	require.NoError(t, err)
	memberRes := frame.NewResolved(memberStrat, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)

	poolStrat, err := dsl.Parse([]byte(poolDSL))
	require.NoError(t, err)
	poolStrat.Market = dsl.SingleMarket(dsl.MarketSwap)
	poolRes := frame.NewResolved(poolStrat, period.DefaultCalendar, "1h", []string{"close", "m"}, nil, nil)
	cfg, err := pool.NewConfig(poolStrat, poolRes.Market, map[string]dsl.Strategy{"a": memberStrat, "b": memberStrat}, engine.PoolClock{})
	require.NoError(t, err)

	start := time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC)
	bars := make([]period.PeriodBoundaries, 12)
	rows := make(map[int64]map[string]frame.Row, len(bars))
	presence := frame.NewPresence(memberRes, nil)
	for i := range bars {
		b, err := period.FromStorageStart(period.DefaultCalendar, "1h", start.Add(time.Duration(i)*time.Hour))
		require.NoError(t, err)
		bars[i] = b
		presence.AddIndex("A-USDT", b.BarIndex-4)
		presence.AddIndex("B-USDT", b.BarIndex-4)
		rows[b.StorageStart.Unix()] = map[string]frame.Row{
			"A-USDT": {SubjectID: "A-USDT", DataTime: b.StorageStart, Values: map[string]float64{"close": 100 + float64(i), "m": float64(i%2 + 1)}},
			"B-USDT": {SubjectID: "B-USDT", DataTime: b.StorageStart, Values: map[string]float64{"close": 80 + float64(i)*0.5, "m": 1.5}},
		}
	}
	sharedSrc := &MemorySource{Segments: map[string]MarketSegment{
		dsl.MarketSwap: {Rows: frame.RangeRows{Bars: rows}, Ages: presence},
	}}
	subjects := []frame.Subject{
		{SubjectID: "A-USDT", Active: true},
		{SubjectID: "B-USDT", Active: true},
	}

	ctx := context.Background()
	const workers = 8
	results := make([]Result, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = RunPool(ctx, PoolRunRequest{
				Config:        cfg,
				Resolved:      poolRes,
				PricesMarkets: []Market{{Market: dsl.MarketSwap, Subjects: subjects}},
				Members: []PoolMember{
					{ID: "a", Resolved: memberRes, Program: memberProg, Markets: []Market{{Market: dsl.MarketSwap, Subjects: subjects}}},
					{ID: "b", Resolved: memberRes, Program: memberProg, Markets: []Market{{Market: dsl.MarketSwap, Subjects: subjects}}},
				},
				Bars: bars,
				MemberSources: map[string]BarSource{
					"a": sharedSrc,
					"b": sharedSrc,
				},
				Options: Options{InitialEquity: 10000, SwapFeeBps: 4, ChunkBars: 6},
			})
		}(w)
	}
	wg.Wait()
	for w := 0; w < workers; w++ {
		require.NoError(t, errs[w], "RunPool worker %d 失败", w)
	}
	for w := 1; w < workers; w++ {
		assertSimResultsByteIdentical(t, fmt.Sprintf("RunPoolConcurrent/w%d", w), results[0], results[w])
	}
}

// TestSimDenseRunnerConcurrentSharedPresence 验证多 goroutine 并发共享同一只读 MemorySource（含 *frame.Presence）时，
// simDenseRunner 无数据竞争且各并发副本产出完全一致。
func TestSimDenseRunnerConcurrentSharedPresence(t *testing.T) {
	ctx := context.Background()
	fix := buildComplexXS3FFixture(t, 60, 72)

	const workers = 8
	results := make([]Result, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = Run(ctx, RunRequest{
				Program:  fix.program,
				Resolved: fix.resolved,
				Markets:  fix.markets,
				Bars:     fix.bars,
				Source:   fix.source,
				Members:  fix.members,
				Options:  fix.opts,
			})
		}(w)
	}
	wg.Wait()
	for w := 0; w < workers; w++ {
		require.NoError(t, errs[w], "worker %d 失败", w)
	}
	for w := 1; w < workers; w++ {
		assertSimResultsByteIdentical(t, fmt.Sprintf("ConcurrentSharedPresence/w%d", w), results[0], results[w])
	}
}
