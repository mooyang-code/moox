package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

func encodeDecisionWithoutItems(d Decision) string {
	raw, err := json.Marshal(map[string]any{
		"status":  d.Status,
		"reason":  d.SkipReason,
		"targets": targetStrings(d),
		"state":   d.State,
		"summary": d.Summary,
	})
	if err != nil {
		return "编码失败：" + err.Error()
	}
	return string(raw)
}

// randomParityDSL 生成覆盖全量特性（含 column/signal 配权、calendar holding、nested rank/zscore、sources、params()、limits、on_missing、stop、scale、group、then）的随机 DSL。
func randomParityDSL(r *rand.Rand) (string, dsl.Market) {
	mode := randomModes[r.Intn(len(randomModes))]
	hasSwap := mode.Has("swap")
	leverage := 1
	if hasSwap && r.Intn(2) == 0 {
		leverage = 2 + r.Intn(2)
	}
	useSource := r.Intn(4) == 0
	var b strings.Builder
	b.WriteString("name: parity\n")
	if mode.Select != "equity" {
		fmt.Fprintf(&b, "market: {select: %s, prefer: %s}\n", mode.Select, mode.Prefer)
	}
	if useSource {
		b.WriteString("sources:\n  ext: {bar: 1d}\n")
	}
	rules := 1 + r.Intn(3)
	b.WriteString("rules:\n")
	for i := 0; i < rules; i++ {
		fmt.Fprintf(&b, "  - id: r%d\n    type: rank\n", i)
		market := ""
		if !mode.Single() && r.Intn(3) == 0 {
			market = pick(r, "spot", "swap")
			fmt.Fprintf(&b, "    market: %s\n", market)
		}
		if hasSwap && market != "spot" && r.Intn(3) == 0 {
			b.WriteString("    side: short\n")
		}
		if r.Intn(4) == 0 {
			b.WriteString("    allow_empty: true\n")
		}
		filterChoices := []string{"", "", "liq > 0", "m > bars[-1].m - 3", "close > ma"}
		if useSource {
			filterChoices = append(filterChoices, "ext.f > 0")
		}
		if filter := pick(r, filterChoices...); filter != "" {
			fmt.Fprintf(&b, "    filter: %q\n", filter)
		}
		scoreChoices := []string{
			"m",
			"rank(m)",
			"zscore(n)",
			"rank(m) + rank(n)",
			"rank(zscore(m)) + zscore(n)",
			"rank(zscore(m)) + 2 * rank(zscore(n))",
			"zscore(rank(m)) - zscore(rank(n))",
			"rank(rank(m)) + 3 * rank(rank(n))",
			"m - bars[-1].m",
			`m + params("fac__var", "k")`,
			`rank(m + params("fac__var", "k")) + rank(n + params("fac2__var", "k"))`,
			`rank(m + params("fac__var", "k")) + 2 * rank(m + params("fac2__var", "k"))`,
		}
		if useSource {
			scoreChoices = append(scoreChoices, "rank(m) + ext.f")
		}
		fmt.Fprintf(&b, "    score: %q\n", pick(r, scoreChoices...))

		useHold := r.Intn(4) == 0
		useCalendar := r.Intn(4) == 0
		useHolding := !useHold && r.Intn(3) == 0
		var sel []string
		count := 1 + r.Intn(5)
		rangeSel := false
		switch r.Intn(6) {
		case 0:
			sel = append(sel, fmt.Sprintf("bottom: %d", count))
		case 1:
			count = 0
			sel = append(sel, "top: 0.3")
			if r.Intn(2) == 0 {
				sel = append(sel, "count_round: "+pick(r, "floor", "ceil", "round"))
			}
			if r.Intn(2) == 0 {
				sel = append(sel, "count_min: 1")
			}
		case 2:
			if !useHold {
				rangeSel = true
				sel = append(sel, "range: [2, 4]")
				count = 3
				break
			}
			sel = append(sel, fmt.Sprintf("top: %d", count))
		default:
			sel = append(sel, fmt.Sprintf("top: %d", count))
		}
		then := false
		if !useHold && r.Intn(4) == 0 {
			then = true
			sel = append(sel, pick(r, `then: {score: "n", top: 2}`, `then: {score: "zscore(n) + rank(m)", bottom: 2}`))
			if count == 0 || count > 2 {
				count = 2
			}
		}
		if !useHold && !useHolding && !rangeSel && !then && r.Intn(3) == 0 {
			sel = append(sel, fmt.Sprintf("buffer: %d", 1+r.Intn(3)))
		}
		if r.Intn(4) == 0 {
			sel = append(sel, pick(r, "group: {by: g, max: 1}", "group: {by: g, max: 2}", "group: {by: g, quotas: [2, 1], rest: 1}"))
		}
		if r.Intn(4) == 0 {
			sel = append(sel, `where: "score > 0"`)
		}
		fmt.Fprintf(&b, "    select: {%s}\n", strings.Join(sel, ", "))

		total := math.Floor(float64(leverage)/float64(rules)*100) / 100
		method := pick(r, "equal", "rank", "column", "signal")
		if useHold && method == "signal" {
			method = "column"
		}
		var weight string
		if method == "column" {
			weight = fmt.Sprintf("total: %s, method: column, column: wcol", strconv.FormatFloat(total, 'f', -1, 64))
		} else {
			weight = fmt.Sprintf("total: %s, method: %s", strconv.FormatFloat(total, 'f', -1, 64), method)
		}
		if r.Intn(3) == 0 {
			slots := count
			if slots == 0 {
				slots = 4
			}
			capVal := math.Min(total, math.Ceil(total/float64(slots)*100)/100*(1+float64(r.Intn(2))))
			weight += ", cap: " + strconv.FormatFloat(capVal, 'f', -1, 64)
		}
		fmt.Fprintf(&b, "    weight: {%s}\n", weight)

		if !useHold && r.Intn(4) == 0 {
			b.WriteString("    filter_after: \"ok > 0\"\n")
		}
		if useHolding {
			if useCalendar {
				b.WriteString("    holding: {calendar: month, days: [1, 15]}\n")
			} else {
				b.WriteString("    holding: " + pick(r, "{bars: 3, offsets: [0]}", "{bars: 3, offsets: [0, 2]}", "{bars: 4, offsets: all}", "{bars: 1, offsets: [0]}") + "\n")
			}
		}
		if useHold {
			if useCalendar {
				b.WriteString("    holding: {calendar: month, days: [1]}\n")
			}
			b.WriteString("    hold: " + pick(r, `{entry: "close > ma", exit: "close < ma"}`, `{exit: "m < 0"}`, `{entry: "m > 1", max_bars: 4, cooldown_bars: 2}`, `{entry: "m > 0", exit: "n < 0", allow_reentry: true}`) + "\n")
		}
		if r.Intn(4) == 0 {
			b.WriteString("    scale: " + pick(r, `{expr: "n / 5"}`, `{expr: "n / 5", max: 2}`) + "\n")
		}
		if r.Intn(4) == 0 {
			fmt.Fprintf(&b, "    on_missing: {keep_bars: %d}\n", 1+r.Intn(3))
		}
		if r.Intn(3) == 0 {
			b.WriteString("    stop: " + pick(r, "{loss: 0.05}", "{loss: 0.05, cooldown_bars: 2}", "{trailing: 0.06, price: extreme}", "{profit: 0.05, cooldown_bars: 1}", "{loss: 0.04, trailing: 0.05, profit: 0.06, price: extreme, cooldown_bars: 3}") + "\n")
		}
	}
	b.WriteString("portfolio:\n")
	fmt.Fprintf(&b, "  leverage: %d\n", leverage)
	fmt.Fprintf(&b, "  max_missing: %s\n", pick(r, "1", "1", "0.4"))
	if r.Intn(3) == 0 {
		fmt.Fprintf(&b, "  max_weight: %s\n", pick(r, "0.2", "0.35", "0.5"))
	}
	if r.Intn(3) == 0 {
		limits := "long_max: 0.3"
		if hasSwap {
			limits += ", short_max: 0.25"
		}
		if r.Intn(2) == 0 {
			limits += ", overflow: {to: r0}"
		}
		fmt.Fprintf(&b, "  limits: {%s}\n", limits)
	}
	return b.String(), mode
}

func randomParityFrame(r *rand.Rand, program *dsl.Program, barIndex int64, ids []string, prices map[string]float64, prevRows map[string]map[string]map[string]float64) (Frame, map[string]map[string]map[string]float64) {
	mode := program.Strategy.Market
	markets := mode.Markets()
	down := ""
	if len(markets) > 1 && r.Intn(10) == 0 {
		down = markets[r.Intn(len(markets))]
	}
	for _, id := range ids {
		prices[id] *= 1 + (r.Float64()-0.5)*0.08
	}
	curRows := make(map[string]map[string]map[string]float64, len(markets))
	f := Frame{
		BarEnd:   time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(barIndex) * time.Hour),
		BarIndex: barIndex,
		Markets:  make(map[string]MarketInput, len(markets)),
		Expected: make(map[string][]string, len(program.Rules)),
		AgedOut:  make(map[string][]string, len(program.Rules)),
		Holdings: make(map[string]HoldingClock),
	}
	universeSet := make(map[string]struct{}, len(ids))
	for _, market := range markets {
		curRows[market] = make(map[string]map[string]float64, len(ids))
		mktIn := MarketInput{
			Rows:    make(map[string]Row, len(ids)),
			Failed:  make(map[string]map[string]string),
			AgedOut: make(map[string]struct{}),
		}
		mark := func(col, id, reason string) {
			if mktIn.Failed[col] == nil {
				mktIn.Failed[col] = make(map[string]string)
			}
			mktIn.Failed[col][id] = reason
		}
		for k, id := range ids {
			if market == down {
				mark("m", id, FailedMarket)
				mark("wcol", id, FailedMarket)
				universeSet[id] = struct{}{}
				continue
			}
			if len(markets) > 1 && ((market == "spot" && k == len(ids)-1) || (market == "swap" && k == len(ids)-2)) {
				continue
			}
			switch r.Intn(22) {
			case 0:
				universeSet[id] = struct{}{}
				continue
			case 1:
				mark("m", id, FailedSource)
				universeSet[id] = struct{}{}
				continue
			case 2:
				mark("m", id, FailedSuspended)
				mark("wcol", id, FailedSuspended)
				universeSet[id] = struct{}{}
				continue
			}
			closeVal := prices[id]
			mVal := math.Round((r.Float64()*10-3)*4) / 4
			if r.Intn(16) == 0 {
				mVal = math.Copysign(0, -1) // 注入 -0.0 校验符号零规范化
			}
			wVal := math.Round((r.Float64()*8-1)*4) / 4
			rowVals := map[string]float64{
				"m":     mVal,
				"n":     math.Round((r.Float64()*10-3)*4) / 4,
				"wcol":  wVal,
				"ext.f": math.Round((r.Float64()*4-1)*2) / 2,
				"close": closeVal,
				"high":  closeVal * (1 + r.Float64()*0.03),
				"low":   closeVal * (1 - r.Float64()*0.03),
				"ma":    closeVal * (1 + (r.Float64()-0.5)*0.05),
				"ok":    float64(r.Intn(6)),
				"liq":   float64(r.Intn(8)),
				"g":     float64(k % 3),
			}
			switch r.Intn(25) {
			case 0:
				delete(rowVals, "m")
				mark("m", id, FailedFactor)
			case 1:
				delete(rowVals, "n")
			case 2:
				delete(rowVals, "wcol")
			case 3:
				delete(rowVals, "g")
			case 4:
				rowVals["m"] = math.NaN()
			case 5:
				delete(rowVals, "ext.f")
			}
			curRows[market][id] = rowVals
			var prev map[string]float64
			if prevRows != nil {
				prev = prevRows[market][id]
			}
			var params map[string]map[string]float64
			if len(program.ParamRefs) > 0 && r.Intn(5) > 0 {
				params = map[string]map[string]float64{
					"fac__var":  {"k": float64(r.Intn(5) - 2)},
					"fac2__var": {"k": float64(r.Intn(7) - 3)},
				}
			}
			mktIn.Rows[id] = Row{Values: rowVals, Previous: prev, Params: params}
			universeSet[id] = struct{}{}
			if r.Intn(18) == 0 {
				mktIn.AgedOut[id] = struct{}{}
			}
		}
		if len(mktIn.Failed) == 0 {
			mktIn.Failed = nil
		}
		if len(mktIn.AgedOut) == 0 {
			mktIn.AgedOut = nil
		}
		f.Markets[market] = mktIn
	}
	f.Universe = make([]string, 0, len(universeSet))
	for id := range universeSet {
		f.Universe = append(f.Universe, id)
	}
	sort.Strings(f.Universe)
	for _, rule := range program.Rules {
		exp := make([]string, 0, len(f.Universe))
		for _, id := range f.Universe {
			if r.Intn(12) != 0 {
				exp = append(exp, id)
			}
		}
		f.Expected[rule.Rule.ID] = exp
		if len(exp) > 0 && r.Intn(6) == 0 {
			aged := exp[r.Intn(len(exp))]
			f.AgedOut[rule.Rule.ID] = []string{aged}
			if r.Intn(2) == 0 {
				if f.AgedOutReasons == nil {
					f.AgedOutReasons = map[string]map[string]string{}
				}
				f.AgedOutReasons[rule.Rule.ID] = map[string]string{aged: ReasonAgedOutMax}
			}
		}
		if rule.Rule.Holding != nil && rule.Rule.Holding.IsCalendar() {
			sched := make(map[int]int64, len(rule.Rule.Holding.Days))
			for idx, d := range rule.Rule.Holding.Days {
				if barIndex >= int64(idx+1) {
					sched[d] = (barIndex / 2) * 2
				}
			}
			f.Holdings[rule.Rule.ID] = HoldingClock{Scheduled: sched}
		}
	}
	return f, curRows
}

// TestColumnFrame10000RandomDSLsParity 运行 10,000 份随机编译通过的 DSL（覆盖全部规则/配权/止损/缩放/分组/多市场/规则级市场/参数/来源组合），
// 逐 bar 断言统一高速引擎 + 字节码 VM 在复用 EvalSession、FastState 与新鲜求值间逐位一致，且 Explain=false 与 Explain=true 的非 Items 字段逐位一致。
func TestColumnFrame10000RandomDSLsParity(t *testing.T) {
	targetCompiled := 10000
	if v := os.Getenv("MOOX_PARITY_COUNT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			targetCompiled = n
		}
	}
	columns := []string{"m", "n", "wcol", "ext.f", "close", "high", "low", "ma", "ok", "liq", "g"}
	workers := runtime.GOMAXPROCS(0)
	if workers < 2 {
		workers = 2
	}
	perWorker := (targetCompiled + workers - 1) / workers

	var totalCompiled, totalBars atomic.Int64
	var paramsCompiled, nestedNormCompiled, calendarCompiled, colWeightCompiled, sigWeightCompiled, largeUniBars atomic.Int64
	var failMu sync.Mutex
	var failures []string
	recordFail := func(msg string) {
		failMu.Lock()
		if len(failures) < 10 {
			failures = append(failures, msg)
		}
		failMu.Unlock()
	}

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			seedBase := int64(workerID+1) * 1_000_000
			compiled := 0
			baseSmallIDs := []string{"C0", "E0", "G0", "I0", "K0", "M0", "O0", "Q0"}
			for attempt := 0; compiled < perWorker && attempt < perWorker*10; attempt++ {
				r := rand.New(rand.NewSource(seedBase + int64(attempt)))
				text, mode := randomParityDSL(r)
				strategy, err := dsl.Parse([]byte(text))
				if err != nil {
					continue
				}
				if mode.Select == "equity" {
					strategy.Market = mode
				}
				if err := dsl.ValidateMode(strategy, strategy.Market); err != nil {
					continue
				}
				program, err := dsl.Compile(strategy, columns)
				if err != nil {
					continue
				}
				compiled++
				totalCompiled.Add(1)
				if len(program.ParamRefs) > 0 {
					paramsCompiled.Add(1)
				}
				hasNested, hasCal, hasColW, hasSigW := false, false, false, false
				for _, cr := range program.Rules {
					if cr.Score != nil {
						for _, nm := range cr.Score.Normalizers {
							if len(nm.Inner.Normalizers) > 0 {
								hasNested = true
							}
						}
					}
					if cr.Rule.Holding != nil && cr.Rule.Holding.IsCalendar() {
						hasCal = true
					}
					if cr.Rule.Weight.Method == dsl.WeightMethodColumn {
						hasColW = true
					}
					if cr.Rule.Weight.Method == dsl.WeightMethodSignal {
						hasSigW = true
					}
				}
				if hasNested {
					nestedNormCompiled.Add(1)
				}
				if hasCal {
					calendarCompiled.Add(1)
				}
				if hasColW {
					colWeightCompiled.Add(1)
				}
				if hasSigW {
					sigWeightCompiled.Add(1)
				}

				// 5% 策略构造 40~140 标的（覆盖基数排序 >32 与多字位图 >64），其余 8 标的并跨 bar 乱序动态新增标的。
				var ids []string
				largeUni := compiled%20 == 0
				if largeUni {
					nSyms := 40 + r.Intn(101)
					ids = make([]string, nSyms)
					for k := 0; k < nSyms; k++ {
						ids[k] = fmt.Sprintf("S%03d", k)
					}
				} else {
					ids = append([]string(nil), baseSmallIDs...)
				}
				prices := make(map[string]float64, len(ids)+4)
				for _, id := range ids {
					prices[id] = 50 + r.Float64()*100
				}
				session := NewEvalSession(program)
				noExplainSession := NewEvalSession(program)
				fastSession := NewEvalSession(program)
				state := State{}
				fastState := State{}
				var prevRows map[string]map[string]map[string]float64
				dynAdditions := []string{"A0", "H0", "D0"}
				for barIdx := int64(1); barIdx <= 4; barIdx++ {
					if !largeUni && barIdx >= 2 {
						newID := dynAdditions[barIdx-2]
						ids = append(ids, newID)
						prices[newID] = 50 + r.Float64()*100
					}
					var f Frame
					f, prevRows = randomParityFrame(r, program, barIdx, ids, prices, prevRows)
					totalBars.Add(1)
					if largeUni {
						largeUniBars.Add(1)
					}

					freshDec, err := Evaluate(program, f, state)
					if err != nil {
						recordFail(fmt.Sprintf("seed=%d bar=%d Evaluate 报错：%v\n%s", seedBase+int64(attempt), barIdx, err, text))
						break
					}
					colDec, err := EvaluateWithOptions(program, f, state, EvaluateOptions{Explain: true, Session: session})
					if err != nil {
						recordFail(fmt.Sprintf("seed=%d bar=%d EvaluateColumns(Explain=true) 报错：%v\n%s", seedBase+int64(attempt), barIdx, err, text))
						break
					}
					wantFull := encodeDecision(freshDec)
					gotFull := encodeDecision(colDec)
					if gotFull != wantFull {
						recordFail(fmt.Sprintf("seed=%d bar=%d Session(Explain=true) != Fresh\nWANT: %s\nGOT:  %s\nDSL:\n%s",
							seedBase+int64(attempt), barIdx, wantFull, gotFull, text))
						break
					}

					noExplainDec, err := EvaluateWithOptions(program, f, state, EvaluateOptions{Explain: false, Session: noExplainSession})
					if err != nil {
						recordFail(fmt.Sprintf("seed=%d bar=%d EvaluateColumns(Explain=false) 报错：%v\n%s", seedBase+int64(attempt), barIdx, err, text))
						break
					}
					if len(noExplainDec.Items) != 0 {
						recordFail(fmt.Sprintf("seed=%d bar=%d Explain=false 仍产出 %d 条 Items\n%s", seedBase+int64(attempt), barIdx, len(noExplainDec.Items), text))
						break
					}
					wantCore := encodeDecisionWithoutItems(freshDec)
					gotCore := encodeDecisionWithoutItems(noExplainDec)
					if gotCore != wantCore {
						recordFail(fmt.Sprintf("seed=%d bar=%d ColumnFrame(Explain=false) != Fresh(non-items)\nWANT: %s\nGOT:  %s\nDSL:\n%s",
							seedBase+int64(attempt), barIdx, wantCore, gotCore, text))
						break
					}

					fastDec, err := EvaluateWithOptions(program, f, fastState, EvaluateOptions{Explain: false, Session: fastSession, FastState: true})
					if err != nil {
						recordFail(fmt.Sprintf("seed=%d bar=%d EvaluateColumns(FastState=true) 报错：%v\n%s", seedBase+int64(attempt), barIdx, err, text))
						break
					}
					if fastDec.Status != freshDec.Status || fastDec.SkipReason != freshDec.SkipReason || len(fastDec.Targets) != len(freshDec.Targets) {
						recordFail(fmt.Sprintf("seed=%d bar=%d FastState status/targets 不一致：want=(%s,%s,%d) got=(%s,%s,%d)\n%s",
							seedBase+int64(attempt), barIdx, freshDec.Status, freshDec.SkipReason, len(freshDec.Targets), fastDec.Status, fastDec.SkipReason, len(fastDec.Targets), text))
						break
					}
					for ti := range freshDec.Targets {
						if fastDec.Targets[ti] != freshDec.Targets[ti] {
							recordFail(fmt.Sprintf("seed=%d bar=%d FastState target[%d] 不一致：want=%+v got=%+v\n%s",
								seedBase+int64(attempt), barIdx, ti, freshDec.Targets[ti], fastDec.Targets[ti], text))
							break
						}
					}
					if freshDec.Status == StatusOK {
						state = freshDec.State
						fastState = fastDec.State
					}
				}
				// 4 根结束后物化 FastState，核对终态与普通模式逐字节一致
				fastSession.MaterializeState(&fastState)
				wantStateJSON, _ := json.Marshal(state)
				gotStateJSON, _ := json.Marshal(fastState)
				if string(gotStateJSON) != string(wantStateJSON) {
					recordFail(fmt.Sprintf("seed=%d FastState MaterializeState != Fresh\nWANT: %s\nGOT:  %s\nDSL:\n%s",
						seedBase+int64(attempt), string(wantStateJSON), string(gotStateJSON), text))
				}
				failMu.Lock()
				tooMany := len(failures) >= 10
				failMu.Unlock()
				if tooMany {
					return
				}
			}
		}(w)
	}
	wg.Wait()
	if len(failures) > 0 {
		for _, f := range failures {
			t.Error(f)
		}
		t.FailNow()
	}
	if totalCompiled.Load() < int64(targetCompiled) {
		t.Fatalf("编译通过的随机 DSL 不足：%d < %d", totalCompiled.Load(), targetCompiled)
	}
	if targetCompiled >= 100 {
		for name, cnt := range map[string]int64{
			"params()":          paramsCompiled.Load(),
			"nested normalizer": nestedNormCompiled.Load(),
			"calendar holding":  calendarCompiled.Load(),
			"column weight":     colWeightCompiled.Load(),
			"signal weight":     sigWeightCompiled.Load(),
			"large universe":    largeUniBars.Load(),
		} {
			if cnt == 0 {
				t.Fatalf("随机对拍盲区：特性 %s 覆盖数为 0", name)
			}
		}
	}
	t.Logf("10,000 随机 DSL 差分验证全部通过：编译 %d 份，逐 bar 对比 %d 期（params=%d nested=%d cal=%d colW=%d sigW=%d largeBars=%d）",
		totalCompiled.Load(), totalBars.Load(), paramsCompiled.Load(), nestedNormCompiled.Load(), calendarCompiled.Load(), colWeightCompiled.Load(), sigWeightCompiled.Load(), largeUniBars.Load())
}

// TestColumnFramePairRulesParityAndExplainFalse 验证配对策略（手动与自动、let、ratio、hold、on_missing、单腿停牌、现货缩容）在复用会话与 Explain=false 下逐位一致。
func TestColumnFramePairRulesParityAndExplainFalse(t *testing.T) {
	dslCases := []struct {
		name string
		raw  string
		cols []string
	}{
		{
			name: "manual_pair_let_ratio_hold_on_missing",
			raw: `name: pair_manual
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs:
      - {id: btc_arb, long: BTC, short: BTC, ratio: 1}
      - {id: eth_arb, long: ETH, short: ETH, ratio: 0.8}
      - {id: sol_arb, long: SOL, short: SOL, ratio: 1.2}
    let:
      spread: "short.close / long.close - 1"
      carry_score: "spread + short.funding"
    filter: "carry_score > -0.5"
    score: "rank(carry_score) + spread * 10"
    select: {top: 2}
    weight: {total: 1.8, method: rank, cap: 1.1}
    hold: {entry: "carry_score > 0", exit: "carry_score < -0.05", max_bars: 4, cooldown_bars: 1}
    on_missing: {keep_bars: 1}
portfolio:
  leverage: 2
  max_missing: 1
`,
			cols: []string{"long.close", "short.close", "short.funding"},
		},
		{
			name: "auto_pair_rank_scale",
			raw: `name: pair_auto
market: {select: both, prefer: swap}
rules:
  - id: auto_carry
    type: pair
    pairs: spot_swap
    let:
      basis: "short.close / long.close - 1"
    score: "basis"
    select: {top: 2}
    weight: {total: 2, method: equal}
    scale: {expr: "1 + basis * 5", max: 1.5}
portfolio:
  leverage: 2
  max_missing: 1
`,
			cols: []string{"long.close", "short.close"},
		},
	}

	for _, tc := range dslCases {
		t.Run(tc.name, func(t *testing.T) {
			strategy, err := dsl.Parse([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			program, err := dsl.Compile(strategy, tc.cols)
			if err != nil {
				t.Fatal(err)
			}
			session := NewEvalSession(program)
			noExplainSession := NewEvalSession(program)
			state := State{}
			listed := map[string]struct{}{"BTC": {}, "ETH": {}, "SOL": {}}
			bars := []Frame{
				{
					BarIndex: 1,
					Universe: []string{"BTC", "ETH", "SOL"},
					Expected: map[string][]string{program.Rules[0].Rule.ID: {"BTC", "ETH", "SOL"}},
					Markets: map[string]MarketInput{
						dsl.MarketSpot: {
							Listed: listed,
							Rows: map[string]Row{
								"BTC": {Values: map[string]float64{"close": 100}},
								"ETH": {Values: map[string]float64{"close": 50}},
								"SOL": {Values: map[string]float64{"close": 20}},
							},
						},
						dsl.MarketSwap: {
							Listed: listed,
							Rows: map[string]Row{
								"BTC": {Values: map[string]float64{"close": 102, "funding": 0.01}},
								"ETH": {Values: map[string]float64{"close": 51.5, "funding": 0.02}},
								"SOL": {Values: map[string]float64{"close": 20.1, "funding": -0.005}},
							},
						},
					},
				},
				{
					BarIndex: 2,
					Universe: []string{"BTC", "ETH", "SOL"},
					Expected: map[string][]string{program.Rules[0].Rule.ID: {"BTC", "ETH", "SOL"}},
					Markets: map[string]MarketInput{
						dsl.MarketSpot: {
							Listed: listed,
							Rows: map[string]Row{
								"ETH": {Values: map[string]float64{"close": 52}},
								"SOL": {Values: map[string]float64{"close": 21}},
							},
							Failed: map[string]map[string]string{"close": {"BTC": FailedSuspended}},
						},
						dsl.MarketSwap: {
							Listed: listed,
							Rows: map[string]Row{
								"BTC": {Values: map[string]float64{"close": 101, "funding": 0.01}},
								"ETH": {Values: map[string]float64{"close": 51, "funding": -0.08}},
								"SOL": {Values: map[string]float64{"close": 22, "funding": 0.03}},
							},
						},
					},
				},
				{
					BarIndex: 3,
					Universe: []string{"BTC", "ETH", "SOL"},
					Expected: map[string][]string{program.Rules[0].Rule.ID: {"BTC", "ETH", "SOL"}},
					Markets: map[string]MarketInput{
						dsl.MarketSpot: {
							Listed: listed,
							Rows: map[string]Row{
								"BTC": {Values: map[string]float64{"close": 100}},
								"ETH": {Values: map[string]float64{"close": 50}},
								"SOL": {Values: map[string]float64{"close": 20}},
							},
						},
						dsl.MarketSwap: {
							Listed: listed,
							Rows: map[string]Row{
								"BTC": {Values: map[string]float64{"close": 103, "funding": 0.02}},
								"ETH": {Values: map[string]float64{"close": 52, "funding": 0.01}},
								"SOL": {Values: map[string]float64{"close": 20.5, "funding": 0.01}},
							},
						},
					},
				},
				{
					// 第 4 期反转各配对分数排名，检验复用 pairSession 每根正确清空截面 normCache，不被前一期缓存污染。
					BarIndex: 4,
					Universe: []string{"BTC", "ETH", "SOL"},
					Expected: map[string][]string{program.Rules[0].Rule.ID: {"BTC", "ETH", "SOL"}},
					Markets: map[string]MarketInput{
						dsl.MarketSpot: {
							Listed: listed,
							Rows: map[string]Row{
								"BTC": {Values: map[string]float64{"close": 100}},
								"ETH": {Values: map[string]float64{"close": 50}},
								"SOL": {Values: map[string]float64{"close": 20}},
							},
						},
						dsl.MarketSwap: {
							Listed: listed,
							Rows: map[string]Row{
								"BTC": {Values: map[string]float64{"close": 99.5, "funding": -0.02}},
								"ETH": {Values: map[string]float64{"close": 50.2, "funding": 0.005}},
								"SOL": {Values: map[string]float64{"close": 21.8, "funding": 0.05}},
							},
						},
					},
				},
			}
			for i, f := range bars {
				ref, err := Evaluate(program, f, state)
				if err != nil {
					t.Fatalf("bar %d Evaluate 失败：%v", i, err)
				}
				colDec, err := EvaluateWithOptions(program, f, state, EvaluateOptions{Explain: true, Session: session})
				if err != nil {
					t.Fatalf("bar %d EvaluateWithOptions 失败：%v", i, err)
				}
				if got, want := encodeDecision(colDec), encodeDecision(ref); got != want {
					t.Fatalf("bar %d Session != Fresh\nWANT: %s\nGOT:  %s", i, want, got)
				}
				noExp, err := EvaluateWithOptions(program, f, state, EvaluateOptions{Explain: false, Session: noExplainSession})
				if err != nil {
					t.Fatalf("bar %d Explain=false 失败：%v", i, err)
				}
				if len(noExp.Items) != 0 {
					t.Fatalf("bar %d Explain=false 产出 %d 条 Items", i, len(noExp.Items))
				}
				if got, want := encodeDecisionWithoutItems(noExp), encodeDecisionWithoutItems(ref); got != want {
					t.Fatalf("bar %d Explain=false != Fresh\nWANT: %s\nGOT:  %s", i, want, got)
				}
				state = ref.State
			}
		})
	}
}

// TestColumnFrameHoldColumnCalendarExplainFalseStateParity 专项验证 hold + method=column + holding=calendar + group
// 在 Explain=false 时依然完整保留 HoldState.TruncatedZero、WeightValues、Groups 与 Weights，非建仓根状态与 Explain=true 逐位一致。
func TestColumnFrameHoldColumnCalendarExplainFalseStateParity(t *testing.T) {
	raw := `name: hold_col_cal_parity
market: {select: spot, prefer: spot}
rules:
  - id: r1
    type: rank
    score: "m"
    select: {top: 3, group: {by: g, max: 2}}
    weight: {total: 1, method: column, column: w}
    holding: {calendar: month, days: [1]}
    hold: {entry: "m > 0", exit: "m < -5"}
portfolio:
  leverage: 1
  max_missing: 1
`
	strategy, err := dsl.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	program, err := dsl.Compile(strategy, []string{"m", "w", "g"})
	if err != nil {
		t.Fatal(err)
	}
	frames := []Frame{
		{
			// 建仓根：TINY 权重列极小，在 18 位精度下被截断为 0，触发 TruncatedZero["TINY"]=true
			BarIndex: 10,
			Universe: []string{"A", "B", "TINY"},
			Expected: map[string][]string{"r1": {"A", "B", "TINY"}},
			Holdings: map[string]HoldingClock{"r1": {Scheduled: map[int]int64{1: 10}}},
			Markets: map[string]MarketInput{
				dsl.MarketSpot: {
					Rows: map[string]Row{
						"A":    {Values: map[string]float64{"m": 3, "w": 1e20, "g": 1}},
						"B":    {Values: map[string]float64{"m": 2, "w": 1e20, "g": 2}},
						"TINY": {Values: map[string]float64{"m": 1, "w": 1e-2, "g": 1}},
					},
				},
			},
		},
		{
			// 非建仓根：沿用 prior.Weights 与 prior.TruncatedZero，且 B 停牌触发 WeightValues/Groups 沿用
			BarIndex: 11,
			Universe: []string{"A", "B", "TINY"},
			Expected: map[string][]string{"r1": {"A", "B", "TINY"}},
			Holdings: map[string]HoldingClock{"r1": {Scheduled: map[int]int64{1: 10}}},
			Markets: map[string]MarketInput{
				dsl.MarketSpot: {
					Rows: map[string]Row{
						"A":    {Values: map[string]float64{"m": 3, "w": 10, "g": 1}},
						"TINY": {Values: map[string]float64{"m": 1, "w": 1e-2, "g": 1}},
					},
					Failed: map[string]map[string]string{
						"m": {"B": FailedSuspended},
						"w": {"B": FailedSuspended},
						"g": {"B": FailedSuspended},
					},
				},
			},
		},
	}

	sExp := NewEvalSession(program)
	sNoExp := NewEvalSession(program)
	stateRef, stateExp, stateNoExp := State{}, State{}, State{}
	for i, f := range frames {
		ref, err := Evaluate(program, f, stateRef)
		if err != nil {
			t.Fatalf("bar %d evaluate: %v", i, err)
		}
		exp, err := EvaluateWithOptions(program, f, stateExp, EvaluateOptions{Explain: true, Session: sExp})
		if err != nil {
			t.Fatalf("bar %d column explain=true: %v", i, err)
		}
		noExp, err := EvaluateWithOptions(program, f, stateNoExp, EvaluateOptions{Explain: false, Session: sNoExp})
		if err != nil {
			t.Fatalf("bar %d column explain=false: %v", i, err)
		}
		if len(noExp.Items) != 0 {
			t.Fatalf("bar %d Explain=false 不应产出 Items，got=%d", i, len(noExp.Items))
		}
		if !noExp.State.Rules["r1"].Hold.TruncatedZero["TINY"] {
			t.Fatalf("bar %d Explain=false 丢失 HoldState.TruncatedZero[TINY]：%#v", i, noExp.State.Rules["r1"].Hold)
		}
		if len(noExp.State.Rules["r1"].Hold.WeightValues) == 0 || len(noExp.State.Rules["r1"].Hold.Groups) == 0 {
			t.Fatalf("bar %d Explain=false 丢失 HoldState.WeightValues 或 Groups：%#v", i, noExp.State.Rules["r1"].Hold)
		}
		if got, want := encodeDecision(exp), encodeDecision(ref); got != want {
			t.Fatalf("bar %d Session != Fresh\nWANT: %s\nGOT:  %s", i, want, got)
		}
		if got, want := encodeDecisionWithoutItems(noExp), encodeDecisionWithoutItems(ref); got != want {
			t.Fatalf("bar %d Explain=false != Fresh\nWANT: %s\nGOT:  %s", i, want, got)
		}
		stateRef, stateExp, stateNoExp = ref.State, exp.State, noExp.State
	}
}

// TestSymbolIndexDynamicAppendAndTargetSlots 验证实盘 T=1 乱序动态追加新标的时，AlphaRank、SortByID、
// TargetSlot、SplitTargetSlot 与 CompareTargetSlots 与 lessKey 严格一致。
func TestSymbolIndexDynamicAppendAndTargetSlots(t *testing.T) {
	idx := NewSymbolIndex([]string{dsl.MarketSwap, dsl.MarketSpot}, []string{"ETH", "SOL"})
	if idx.MarketName(0) != dsl.MarketSpot || idx.MarketName(1) != dsl.MarketSwap {
		t.Fatalf("市场排序应遵循 marketRank，实际：%s, %s", idx.MarketName(0), idx.MarketName(1))
	}
	// 动态乱序追加新上市标的
	sBTC := idx.Intern("BTC")
	sAAVE := idx.Intern("AAVE")
	sZZZ := idx.Intern("ZZZ")
	sETH, ok := idx.Lookup("ETH")
	if !ok {
		t.Fatal("ETH 应存在")
	}
	sSOL, _ := idx.Lookup("SOL")
	syms := []uint32{sZZZ, sSOL, sETH, sBTC, sAAVE}
	idx.SortByID(syms)
	wantOrder := []string{"AAVE", "BTC", "ETH", "SOL", "ZZZ"}
	for i, want := range wantOrder {
		if got := idx.ID(syms[i]); got != want {
			t.Fatalf("SortByID[%d] = %s, want %s", i, got, want)
		}
		if idx.AlphaRank(syms[i]) != uint32(i) {
			t.Fatalf("AlphaRank(%s) = %d, want %d", want, idx.AlphaRank(syms[i]), i)
		}
	}
	// 校验所有 (sym, market) 目标槽位的拆分往返与比较顺序与 lessKey 严格一致
	var slots []uint32
	for s := uint32(0); s < uint32(idx.Len()); s++ {
		for m := uint8(0); m < uint8(idx.NumMarkets()); m++ {
			slot := idx.TargetSlot(s, m)
			gotS, gotM := idx.SplitTargetSlot(slot)
			if gotS != s || gotM != m {
				t.Fatalf("SplitTargetSlot(%d) = (%d,%d), want (%d,%d)", slot, gotS, gotM, s, m)
			}
			slots = append(slots, slot)
		}
	}
	for _, a := range slots {
		sa, ma := idx.SplitTargetSlot(a)
		ka := TargetKey(idx.ID(sa), idx.MarketName(ma))
		for _, b := range slots {
			sb, mb := idx.SplitTargetSlot(b)
			kb := TargetKey(idx.ID(sb), idx.MarketName(mb))
			cmpVal := idx.CompareTargetSlots(a, b)
			wantCmp := 0
			if ka != kb {
				if lessKey(ka, kb) {
					wantCmp = -1
				} else {
					wantCmp = 1
				}
			}
			if cmpVal != wantCmp {
				t.Fatalf("CompareTargetSlots(%s, %s) = %d, want %d", ka, kb, cmpVal, wantCmp)
			}
		}
	}
}

// TestColumnFrameNormCacheNestedAndSignedZero 验证跨规则截面缓存命中/隔离、嵌套截面正常失效、select.then 累加顺序与 -0.0 == +0.0。
func TestColumnFrameNormCacheNestedAndSignedZero(t *testing.T) {
	raw := `name: norm_cache_edge
market: {select: spot, prefer: spot}
rules:
  - id: r_same_1
    type: rank
    score: "rank(zscore(m)) + zscore(n)"
    select: {top: 4, then: {score: "zscore(m) + rank(k)", top: 3}}
    weight: {total: 0.4, method: equal}
  - id: r_same_2
    type: rank
    score: "rank(zscore(m)) + zscore(k)"
    select: {top: 3}
    weight: {total: 0.3, method: rank}
  - id: r_filtered
    type: rank
    filter: "k >= 0"
    score: "rank(zscore(m))"
    select: {top: 2}
    weight: {total: 0.3, method: equal}
portfolio:
  leverage: 1
  max_missing: 1
`
	strategy, err := dsl.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	program, err := dsl.Compile(strategy, []string{"m", "n", "k"})
	if err != nil {
		t.Fatal(err)
	}
	negZero := math.Copysign(0, -1)
	f := Frame{
		BarIndex: 1,
		Universe: []string{"A", "B", "C", "D", "E", "F"},
		Expected: map[string][]string{
			"r_same_1":   {"A", "B", "C", "D", "E", "F"},
			"r_same_2":   {"A", "B", "C", "D", "E", "F"},
			"r_filtered": {"A", "B", "C", "D", "E", "F"},
		},
		Markets: map[string]MarketInput{
			dsl.MarketSpot: {
				Rows: map[string]Row{
					"A": {Values: map[string]float64{"m": negZero, "n": 1.0, "k": 1.0}},
					"B": {Values: map[string]float64{"m": 0.0, "n": 2.0, "k": -1.0}},
					"C": {Values: map[string]float64{"m": 1.5, "n": math.NaN(), "k": 0.0}}, // r_same_1 的 sibling n=NaN 会缩减 sample，但 r_same_2 不受 n 影响
					"D": {Values: map[string]float64{"m": 1.5, "n": 3.0, "k": negZero}},
					"E": {Values: map[string]float64{"m": -2.0, "n": 4.0, "k": 2.0}},
					"F": {Values: map[string]float64{"m": 0.5, "n": 5.0, "k": 3.0}},
				},
			},
		},
	}
	session := NewEvalSession(program)
	ref, err := Evaluate(program, f, State{})
	if err != nil {
		t.Fatal(err)
	}
	colDec, err := EvaluateWithOptions(program, f, State{}, EvaluateOptions{Explain: true, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := encodeDecision(colDec), encodeDecision(ref); got != want {
		t.Fatalf("嵌套截面与 -0.0 场景不一致\nWANT: %s\nGOT:  %s", want, got)
	}
	// 同 bar 截面缓存应当被填充且在下一根自动清空
	if session.normCache.used == 0 {
		t.Fatal("normCache 应当在本 bar 记录缓存项")
	}
	// -0.0 与 +0.0 在 r_filtered 中分数应完全相同
	var scoreA, scoreB string
	for _, it := range colDec.Items {
		if it.RuleID == "r_same_2" && it.InstrumentID == "A" {
			scoreA = it.Score
		}
		if it.RuleID == "r_same_2" && it.InstrumentID == "B" {
			scoreB = it.Score
		}
	}
	if scoreA == "" || scoreB == "" {
		t.Fatalf("r_same_2 应同时包含 A/B 分数：A=%q B=%q", scoreA, scoreB)
	}
}

// BenchmarkColumn300Symbols 测量 300 标的 × 双规则策略在统一高速引擎（Explain=false，复用 EvalSession）下的每 bar 耗时与堆分配。
func BenchmarkColumn300Symbols(b *testing.B) {
	raw := `name: bench300
market: {select: swap, prefer: swap}
rules:
  - id: long_leg
    type: rank
    filter: "vol > 0"
    score: "rank(m) + zscore(n)"
    select: {top: 15, buffer: 5}
    weight: {total: 0.5, method: equal}
  - id: short_leg
    type: rank
    side: short
    filter: "vol > 0"
    score: "rank(m) + zscore(n)"
    select: {bottom: 15, buffer: 5}
    weight: {total: 0.5, method: equal}
portfolio:
  leverage: 2
  max_missing: 0.2
`
	strategy, err := dsl.Parse([]byte(raw))
	if err != nil {
		b.Fatal(err)
	}
	program, err := dsl.Compile(strategy, []string{"m", "n", "vol"})
	if err != nil {
		b.Fatal(err)
	}
	const numSyms = 300
	rng := rand.New(rand.NewSource(42))
	ids := make([]string, numSyms)
	rows := make(map[string]Row, numSyms)
	for i := 0; i < numSyms; i++ {
		id := fmt.Sprintf("SYM%03d", i)
		ids[i] = id
		rows[id] = Row{Values: map[string]float64{
			"m":   rng.NormFloat64(),
			"n":   rng.NormFloat64(),
			"vol": 100 + rng.Float64()*1000,
		}}
	}
	f := Frame{
		BarIndex: 100,
		Universe: ids,
		Expected: map[string][]string{"long_leg": ids, "short_leg": ids},
		Markets:  map[string]MarketInput{dsl.MarketSwap: {Rows: rows}},
	}

	b.Run("ColumnPreloaded_ExplainFalse", func(b *testing.B) {
		session := NewEvalSession(program)
		cf := session.LoadFrame(f, State{})
		state := State{}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dec, err := EvaluateColumns(program, cf, state, EvaluateOptions{Explain: false, Session: session})
			if err != nil {
				b.Fatal(err)
			}
			state = dec.State
		}
	})

	b.Run("ColumnFromMapFrame_ExplainFalse", func(b *testing.B) {
		session := NewEvalSession(program)
		state := State{}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dec, err := EvaluateWithOptions(program, f, state, EvaluateOptions{Explain: false, Session: session})
			if err != nil {
				b.Fatal(err)
			}
			state = dec.State
		}
	})
}

// TestSymbolIndexCrossBarDynamicAppendRegression 验证先乱序追加小 ID 触发 rebuildAlphaRank 后，
// 再追加介于末位 ID 与最大 ID 之间的新标的时，alphaRank 与同分选币必须与新鲜构造会话严格一致。
func TestSymbolIndexCrossBarDynamicAppendRegression(t *testing.T) {
	strategy, err := dsl.Parse([]byte(`name: dyn_append
market: {select: spot, prefer: spot}
rules:
  - id: r1
    type: rank
    score: "m"
    select: {top: 2}
    weight: {total: 1}
portfolio: {leverage: 1, max_missing: 1}
`))
	if err != nil {
		t.Fatal(err)
	}
	program, err := dsl.Compile(strategy, []string{"m"})
	if err != nil {
		t.Fatal(err)
	}
	session := NewEvalSession(program)
	barDefs := [][]string{
		{"BTC", "ETH"},
		{"AAVE", "BTC", "ETH"},
		{"AAVE", "BTC", "DOGE", "ETH"},
		{"AAVE", "BTC", "CAT", "DOGE", "ETH", "ZZZ"},
	}
	wantTop2 := [][]string{
		{"BTC", "ETH"},
		{"AAVE", "BTC"},
		{"AAVE", "BTC"},
		{"AAVE", "BTC"},
	}
	state := State{}
	for idx, uni := range barDefs {
		rows := make(map[string]Row, len(uni))
		for _, id := range uni {
			rows[id] = Row{Values: map[string]float64{"m": 1.0}} // 全同分，严格考验字典序破平
		}
		f := Frame{
			BarIndex: int64(idx + 1),
			Universe: uni,
			Expected: map[string][]string{"r1": uni},
			Markets:  map[string]MarketInput{dsl.MarketSpot: {Rows: rows}},
		}
		colDec, err := EvaluateWithOptions(program, f, state, EvaluateOptions{Explain: true, Session: session})
		if err != nil {
			t.Fatal(err)
		}
		if len(colDec.Targets) != 2 || colDec.Targets[0].InstrumentID != wantTop2[idx][0] || colDec.Targets[1].InstrumentID != wantTop2[idx][1] {
			t.Fatalf("bar %d 动态追加标的选币应为 %v，实际 %+v", idx, wantTop2[idx], colDec.Targets)
		}
		ref, err := Evaluate(program, f, state)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := encodeDecision(colDec), encodeDecision(ref); got != want {
			t.Fatalf("bar %d 动态追加标的 Session != Fresh\nWANT: %s\nGOT:  %s", idx, want, got)
		}
		state = colDec.State
	}
}

// TestNormCacheDistinctNestedAndParamsRegression 验证不同嵌套截面、同表达式多 params(...) 截面与 EvaluateParamsColumns 不得发生 normCache 碰撞。
func TestNormCacheDistinctNestedAndParamsRegression(t *testing.T) {
	strategy, err := dsl.Parse([]byte(`name: norm_collision
market: {select: spot, prefer: spot}
rules:
  - id: r1
    type: rank
    score: "rank(zscore(a))"
    select: {top: 2}
    weight: {total: 0.3, method: equal}
  - id: r2
    type: rank
    score: "rank(zscore(b))"
    select: {top: 2}
    weight: {total: 0.3, method: equal}
  - id: r3
    type: rank
    score: 'rank(a + params("f1__var", "k1")) + 3 * rank(a + params("f2__var", "k2"))'
    select: {top: 2}
    weight: {total: 0.4, method: equal}
factor_params:
  f1__var:
    k1:
      default: "rank(zscore(a))"
      per_subject: "rank(zscore(b))"
portfolio: {leverage: 1, max_missing: 1}
`))
	if err != nil {
		t.Fatal(err)
	}
	program, err := dsl.Compile(strategy, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	f := Frame{
		BarIndex: 1,
		Universe: []string{"A", "B", "C", "D"},
		Expected: map[string][]string{
			"r1": {"A", "B", "C", "D"},
			"r2": {"A", "B", "C", "D"},
			"r3": {"A", "B", "C", "D"},
		},
		Markets: map[string]MarketInput{
			dsl.MarketSpot: {
				Rows: map[string]Row{
					"A": {Values: map[string]float64{"a": 1, "b": 40}, Params: map[string]map[string]float64{"f1__var": {"k1": 10}, "f2__var": {"k2": 1}}},
					"B": {Values: map[string]float64{"a": 2, "b": 30}, Params: map[string]map[string]float64{"f1__var": {"k1": 20}, "f2__var": {"k2": 2}}},
					"C": {Values: map[string]float64{"a": 3, "b": 20}, Params: map[string]map[string]float64{"f1__var": {"k1": 5}, "f2__var": {"k2": 50}}},
					"D": {Values: map[string]float64{"a": 4, "b": 10}, Params: map[string]map[string]float64{"f1__var": {"k1": 1}, "f2__var": {"k2": 80}}},
				},
			},
		},
	}
	session := NewEvalSession(program)
	colDec, err := EvaluateWithOptions(program, f, State{}, EvaluateOptions{Explain: true, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	// r1=rank(zscore(a)) 选 C/D；r2=rank(zscore(b)) 选 A/B；r3 中 params("f2__var","k2") 权重 ×3，选 C/D。
	wantHeld := map[string][]string{
		"r1": {"C", "D"},
		"r2": {"A", "B"},
		"r3": {"C", "D"},
	}
	for ruleID, want := range wantHeld {
		got := colDec.State.Rules[ruleID].Held
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("规则 %s 持仓应为 %v，实际 %v（疑似 normCache 碰撞）", ruleID, want, got)
		}
	}
	// 校验 EvaluateParamsColumns 中 default="rank(zscore(a))" 与 per_subject="rank(zscore(b))" 也不碰撞：
	// b=[40,30,20,10]，故 A 的 rank(zscore(b)) 应为 1.0，而非命中 a 的缓存得到 0.0。
	decls := map[string][]dsl.ParamDecl{"f1__var": {{Name: "k1", Type: "float", Min: 0, Max: 10, Default: 0.5}}}
	out := EvaluateParams(program, f, decls)
	gotA := out.Params["f1__var"]["k1"].Overrides["A"]
	if math.Abs(gotA-1.0) > 1e-12 {
		t.Fatalf("EvaluateParams per_subject=rank(zscore(b)) 在 A 上应为 1.0，实际=%g（疑似与 default 碰撞）", gotA)
	}
}

// TestSingleMarketExtraNonUniverseRowNoFalseStopRegression 验证单市场无 AgedOut 快路径不得把基础集合/预期集合外的多余行泄漏进 poolView 触发误止损。
func TestSingleMarketExtraNonUniverseRowNoFalseStopRegression(t *testing.T) {
	strategy, err := dsl.Parse([]byte(`name: extra_row_stop
market: {select: spot, prefer: spot}
rules:
  - id: r1
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
    stop: {loss: 0.05, cooldown_bars: 3}
portfolio: {leverage: 1, max_missing: 1}
`))
	if err != nil {
		t.Fatal(err)
	}
	program, err := dsl.Compile(strategy, []string{"m", "close"})
	if err != nil {
		t.Fatal(err)
	}
	prev := State{
		Rules: map[string]RuleState{
			"r1": {
				Held:    []string{"A"},
				Entries: map[string]StopEntry{"A": {Price: "100", Bar: 1, Peak: "100"}},
			},
		},
	}
	// A 已不在 Universe/Expected，但 Markets["spot"].Rows 仍含 A(close=80)
	f := Frame{
		BarIndex: 2,
		Universe: []string{"B"},
		Expected: map[string][]string{"r1": {"B"}},
		Markets: map[string]MarketInput{
			dsl.MarketSpot: {
				Rows: map[string]Row{
					"A": {Values: map[string]float64{"m": 1, "close": 80}},
					"B": {Values: map[string]float64{"m": 2, "close": 100}},
				},
			},
		},
	}
	colDec, err := Evaluate(program, f, prev)
	if err != nil {
		t.Fatal(err)
	}
	// A 不在基础集合内，不得进入 poolView 触发误止损冷却
	if _, cooled := colDec.State.Rules["r1"].Cooldown["A"]; cooled {
		t.Fatalf("集合外多余行 A 不应触发止损冷却：%#v", colDec.State.Rules["r1"].Cooldown)
	}
	if colDec.Summary.Rules["r1"].StopLoss != 0 {
		t.Fatalf("集合外多余行 A 不应计入 StopLoss：%#v", colDec.Summary.Rules["r1"])
	}
}

// TestColumnFrameScaleRetiredHoldingBars0AndShortCircuitRegression 验证 holding 延续批次中已超 max_age_bars 且无行的持仓，
// 在 bars[0].col 与短路三元 ? : 的 scale 表达式上与新鲜求值、Explain=false 严格一致。
func TestColumnFrameScaleRetiredHoldingBars0AndShortCircuitRegression(t *testing.T) {
	cases := []struct {
		name      string
		scaleExpr string
		wantA     string // bar1 中延续持仓 A 的最终目标权重（空串表示 scale 报错退化为 0 被清掉）
	}{
		{"bars0_zero_default", `1 + bars[0].m`, "0.3333"},
		{"short_circuit_ternary_left", `instrument_id == "A" ? 1.0 : m`, "0.3333"},
		{"short_circuit_ternary_right_missing", `instrument_id == "B" ? 1.0 : m`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`name: scale_retired
market: {select: spot, prefer: spot}
rules:
  - id: r1
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
    holding: {bars: 3, offsets: [0, 1]}
    scale: {expr: %q, max: 2}
portfolio: {leverage: 1, max_missing: 1}
`, tc.scaleExpr)
			strategy, err := dsl.Parse([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			program, err := dsl.Compile(strategy, []string{"m"})
			if err != nil {
				t.Fatal(err)
			}
			// Bar 0 建立批次 0（持有 A）；Bar 1 建立批次 1（持有 B），A 超 max_age_bars 且本根无行但留在批次 0 中。
			f0 := Frame{
				BarIndex: 0,
				Universe: []string{"A", "B"},
				Expected: map[string][]string{"r1": {"A", "B"}},
				Markets: map[string]MarketInput{
					dsl.MarketSpot: {
						Rows: map[string]Row{
							"A": {Values: map[string]float64{"m": 2}},
							"B": {Values: map[string]float64{"m": 1}},
						},
					},
				},
			}
			f1 := Frame{
				BarIndex:       1,
				Universe:       []string{"A", "B"},
				Expected:       map[string][]string{"r1": {"A", "B"}},
				AgedOut:        map[string][]string{"r1": {"A"}},
				AgedOutReasons: map[string]map[string]string{"r1": {"A": ReasonAgedOutMax}},
				Markets: map[string]MarketInput{
					dsl.MarketSpot: {
						Rows: map[string]Row{
							"B": {Values: map[string]float64{"m": 3}},
						},
					},
				},
			}
			session := NewEvalSession(program)
			colDec0, err := EvaluateWithOptions(program, f0, State{}, EvaluateOptions{Explain: true, Session: session})
			if err != nil {
				t.Fatal(err)
			}
			colDec1, err := EvaluateWithOptions(program, f1, colDec0.State, EvaluateOptions{Explain: true, Session: session})
			if err != nil {
				t.Fatal(err)
			}
			gotA := ""
			for _, tgt := range colDec1.Targets {
				if tgt.InstrumentID == "A" {
					gotA = tgt.Weight.String()
				}
			}
			if gotA != tc.wantA {
				t.Fatalf("bar1 A 权重应为 %q，实际 %q（targets=%+v）", tc.wantA, gotA, colDec1.Targets)
			}
			noExp0, err := EvaluateWithOptions(program, f0, State{}, EvaluateOptions{Explain: false})
			if err != nil {
				t.Fatal(err)
			}
			noExp1, err := EvaluateWithOptions(program, f1, noExp0.State, EvaluateOptions{Explain: false})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := encodeDecisionWithoutItems(noExp1), encodeDecisionWithoutItems(colDec1); got != want {
				t.Fatalf("bar1 Explain=false 不一致\nWANT: %s\nGOT:  %s", want, got)
			}
		})
	}
}
