package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
)

// 随机生成策略定义和逐期数据，检查引擎的不变量：同样输入结果相同、状态经 JSON 往返不变、敞口不超、每个规则标的只有一条明细。
// MOOX_RANDOM_SEEDS 调整份数，MOOX_RANDOM_FROM 指定起始种子。

var randomModes = []dsl.Market{
	{Select: "swap", Prefer: "swap"}, {Select: "spot", Prefer: "spot"}, {Select: "both", Prefer: "spot"},
	{Select: "both", Prefer: "swap"}, {Select: "spot", Prefer: "swap"}, {Select: "equity", Prefer: "equity"},
}

func pick(r *rand.Rand, items ...string) string { return items[r.Intn(len(items))] }

func randomDSL(r *rand.Rand) (string, dsl.Market) {
	mode := randomModes[r.Intn(len(randomModes))]
	hasSwap := mode.Has("swap")
	leverage := 1
	if hasSwap && r.Intn(2) == 0 {
		leverage = 2 + r.Intn(2)
	}
	var b strings.Builder
	b.WriteString("name: random\n")
	if mode.Select != "equity" {
		fmt.Fprintf(&b, "market: {select: %s, prefer: %s}\n", mode.Select, mode.Prefer)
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
		if filter := pick(r, "", "", "liq > 0", "m > bars[-1].m - 3", "close > ma"); filter != "" {
			fmt.Fprintf(&b, "    filter: %q\n", filter)
		}
		fmt.Fprintf(&b, "    score: %q\n", pick(r, "m", "rank(m)", "zscore(n)", "rank(m) + rank(n)", "m - bars[-1].m"))
		useHold := r.Intn(4) == 0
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
		if !useHold && r.Intn(5) == 0 {
			then = true
			sel = append(sel, `then: {score: "n", top: 2}`)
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
		if r.Intn(5) == 0 {
			sel = append(sel, `where: "score > 0"`)
		}
		fmt.Fprintf(&b, "    select: {%s}\n", strings.Join(sel, ", "))
		total := float64(leverage) / float64(rules)
		total = math.Floor(total*100) / 100
		weight := fmt.Sprintf("total: %s, method: %s", strconv.FormatFloat(total, 'f', -1, 64), pick(r, "equal", "rank"))
		if r.Intn(3) == 0 {
			slots := count
			if slots == 0 {
				slots = 4
			}
			cap := math.Min(total, math.Ceil(total/float64(slots)*100)/100*(1+float64(r.Intn(2))))
			weight += ", cap: " + strconv.FormatFloat(cap, 'f', -1, 64)
		}
		fmt.Fprintf(&b, "    weight: {%s}\n", weight)
		if !useHold && r.Intn(4) == 0 {
			b.WriteString("    filter_after: \"ok > 0\"\n")
		}
		if useHolding {
			b.WriteString("    holding: " + pick(r, "{bars: 3, offsets: [0]}", "{bars: 3, offsets: [0, 2]}", "{bars: 4, offsets: all}", "{bars: 1, offsets: [0]}") + "\n")
		}
		if useHold {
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

func randomBar(r *rand.Rand, mode dsl.Market, ids []string, prices map[string]float64) baselineEngineBar {
	bar := baselineEngineBar{Rows: map[string]map[string]map[string]float64{}, Failed: map[string]map[string]map[string]string{}, AgedOut: map[string][]string{}}
	markets := mode.Markets()
	down := ""
	if len(markets) > 1 && r.Intn(12) == 0 {
		down = markets[r.Intn(len(markets))]
	}
	for _, id := range ids {
		prices[id] *= 1 + (r.Float64()-0.5)*0.08
	}
	for _, market := range markets {
		rows := map[string]map[string]float64{}
		failed := map[string]map[string]string{}
		mark := func(column, id, reason string) {
			if failed[column] == nil {
				failed[column] = map[string]string{}
			}
			failed[column][id] = reason
		}
		for k, id := range ids {
			if market == down {
				mark("m", id, FailedMarket)
				continue
			}
			// 市场差异：末尾几个标的只在一个市场有。
			if len(markets) > 1 && ((market == "spot" && k == len(ids)-1) || (market == "swap" && k == len(ids)-2)) {
				continue
			}
			switch r.Intn(25) {
			case 0: // 没有行、也没有失败证据
				bar.Listed = append(bar.Listed, id)
				continue
			case 1:
				mark("m", id, FailedSource)
				continue
			case 2:
				mark("m", id, FailedSuspended)
				continue
			}
			close := prices[id]
			row := map[string]float64{
				"m": math.Round((r.Float64()*10-3)*4) / 4, "n": math.Round((r.Float64()*10-3)*4) / 4,
				"close": close, "high": close * (1 + r.Float64()*0.03), "low": close * (1 - r.Float64()*0.03), "ma": close * (1 + (r.Float64()-0.5)*0.05),
				"ok": float64(r.Intn(6)), "liq": float64(r.Intn(8)), "g": float64(k % 3),
			}
			switch r.Intn(30) {
			case 0:
				delete(row, "m")
				mark("m", id, FailedFactor)
			case 1:
				delete(row, "n")
			case 2:
				delete(row, "close")
			case 3:
				delete(row, "g")
			case 4:
				row["m"] = math.NaN()
			}
			rows[id] = row
			if r.Intn(20) == 0 {
				bar.AgedOut[market] = append(bar.AgedOut[market], id)
			}
		}
		bar.Rows[market] = rows
		if len(failed) > 0 {
			bar.Failed[market] = failed
		}
	}
	return bar
}

func encodeDecision(d Decision) string {
	raw, err := json.Marshal(map[string]any{"status": d.Status, "reason": d.SkipReason, "targets": targetStrings(d), "state": d.State, "summary": d.Summary, "items": d.Items})
	if err != nil {
		return "编码失败：" + err.Error()
	}
	return string(raw)
}

func targetStrings(d Decision) []string {
	var out []string
	for _, t := range d.Targets {
		out = append(out, fmt.Sprintf("%s|%s|%s|%t", t.InstrumentID, t.Market, t.Weight.String(), t.Hold))
	}
	return out
}

func TestEngineRandomStrategies(t *testing.T) {
	seeds := 400
	if v := os.Getenv("MOOX_RANDOM_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	columns := []string{"m", "n", "close", "high", "low", "ma", "ok", "liq", "g"}
	problems := map[string]int{}
	report := func(kind string, seed, bar int, text, detail string) {
		problems[kind]++
		if problems[kind] <= 2 {
			t.Errorf("【%s】seed=%d bar=%d\n%s\n%s", kind, seed, bar, detail, text)
		}
	}
	parsed, okBars, skippedBars := 0, 0, 0
	from := 0
	if v := os.Getenv("MOOX_RANDOM_FROM"); v != "" {
		from, _ = strconv.Atoi(v)
	}
	for seed := from; seed < from+seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		text, mode := randomDSL(r)
		strategy, err := dsl.Parse([]byte(text))
		if err != nil {
			problems["DSL 不通过："+trimAt(err.Error(), 60)]++
			continue
		}
		if mode.Select == "equity" {
			strategy.Market = mode
		}
		if err := dsl.ValidateMode(strategy, strategy.Market); err != nil {
			problems["模式不通过："+trimAt(err.Error(), 60)]++
			continue
		}
		program, err := dsl.Compile(strategy, columns)
		if err != nil {
			problems["编译不通过："+trimAt(err.Error(), 60)]++
			continue
		}
		parsed++
		ids := []string{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J"}
		prices := map[string]float64{}
		for _, id := range ids {
			prices[id] = 50 + r.Float64()*100
		}
		state := State{}
		removed := map[string]map[string]bool{}
		var last *baselineEngineBar
		leverage := strategy.Portfolio.Leverage
		for i := 0; i < 14; i++ {
			bar := randomBar(r, program.Strategy.Market, ids, prices)
			// 标签成员变化：每条规则各自的选币范围随机增减，行仍在；另有少量标的超过 max_age_bars 或年龄不足。
			for _, rule := range program.Rules {
				if removed[rule.Rule.ID] == nil {
					removed[rule.Rule.ID] = map[string]bool{}
				}
				if r.Intn(4) == 0 {
					id := ids[r.Intn(len(ids))]
					removed[rule.Rule.ID][id] = !removed[rule.Rule.ID][id]
				}
			}
			agedID, agedKind := "", 0
			if r.Intn(6) == 0 {
				agedID, agedKind = ids[r.Intn(len(ids))], 1+r.Intn(2)
			}
			frame := func() Frame {
				f := baselineEngineFrame(program, int64(100+i), bar, last)
				for _, rule := range program.Rules {
					var kept []string
					for _, id := range f.Expected[rule.Rule.ID] {
						if !removed[rule.Rule.ID][id] {
							kept = append(kept, id)
						}
					}
					f.Expected[rule.Rule.ID] = kept
					if agedID != "" && contains(kept, agedID) {
						f.AgedOut[rule.Rule.ID] = []string{agedID}
						if agedKind == 1 {
							f.AgedOutReasons = map[string]map[string]string{rule.Rule.ID: {agedID: ReasonAgedOutMax}}
						}
					}
				}
				return f
			}
			before, _ := json.Marshal(state)
			d, err := Evaluate(program, frame(), state)
			if err != nil {
				report("求值报错", seed, i, text, err.Error())
				break
			}
			after, _ := json.Marshal(state)
			if string(before) != string(after) {
				report("改动了传入的上期状态", seed, i, text, string(before)+"\n→ "+string(after))
			}
			got := encodeDecision(d)
			if strings.HasPrefix(got, "编码失败") {
				report("结果无法编码", seed, i, text, got)
			}
			again, _ := Evaluate(program, frame(), state)
			if other := encodeDecision(again); other != got {
				report("同样输入两次结果不同", seed, i, text, got+"\n→ "+other)
			}
			var restored State
			if err := json.Unmarshal(before, &restored); err != nil {
				report("状态无法解码", seed, i, text, err.Error())
			}
			viaJSON, _ := Evaluate(program, frame(), restored)
			if other := encodeDecision(viaJSON); other != got {
				report("状态经 JSON 往返后结果不同", seed, i, text, got+"\n→ "+other)
			}
			// 标的顺序打乱
			shuffled := frame()
			shuffled.Universe = append([]string(nil), shuffled.Universe...)
			r2 := rand.New(rand.NewSource(int64(seed*100 + i)))
			r2.Shuffle(len(shuffled.Universe), func(a, b int) {
				shuffled.Universe[a], shuffled.Universe[b] = shuffled.Universe[b], shuffled.Universe[a]
			})
			for id, list := range shuffled.Expected {
				copied := append([]string(nil), list...)
				r2.Shuffle(len(copied), func(a, b int) { copied[a], copied[b] = copied[b], copied[a] })
				shuffled.Expected[id] = copied
			}
			dShuffled, _ := Evaluate(program, shuffled, state)
			if strings.Join(targetStrings(dShuffled), ",") != strings.Join(targetStrings(d), ",") {
				report("标的顺序影响目标", seed, i, text, strings.Join(targetStrings(d), ",")+"\n→ "+strings.Join(targetStrings(dShuffled), ","))
			}
			seen := map[string]bool{}
			for _, item := range d.Items {
				key := item.RuleID + "|" + item.InstrumentID
				if seen[key] {
					var both []string
					for _, other := range d.Items {
						if other.RuleID+"|"+other.InstrumentID == key {
							raw, _ := json.Marshal(other)
							both = append(both, string(raw))
						}
					}
					rows, _ := json.Marshal(bar)
					report("同一规则标的有两条明细", seed, i, text, key+"\n"+strings.Join(both, "\n")+"\n上期状态："+string(before)+"\n本期目标："+strings.Join(targetStrings(d), ",")+"\n说明："+strings.Join(d.Summary.Notes, ";")+"\n本期数据："+string(rows))
				}
				seen[key] = true
			}
			if d.Status == StatusOK {
				okBars++
				gross, spot := quant.Zero(), quant.Zero()
				perKey := map[string]bool{}
				coin := map[string]quant.Decimal{}
				longSide, shortSide := map[string]quant.Decimal{}, map[string]quant.Decimal{}
				holdGross := quant.Zero()
				anyHold := map[string]bool{}
				for _, target := range d.Targets {
					key := TargetKey(target.InstrumentID, target.Market)
					if perKey[key] {
						report("目标键重复", seed, i, text, key)
					}
					perKey[key] = true
					if !program.Strategy.Market.Has(target.Market) {
						report("目标落在模式外的市场", seed, i, text, key)
					}
					if target.Weight.IsZero() {
						report("出现零权重目标", seed, i, text, key)
					}
					if dsl.SpotLike(target.Market) {
						if target.Weight.IsNegative() {
							report("现货负权重", seed, i, text, key)
						}
						spot = spot.Add(abs(target.Weight))
					}
					gross = gross.Add(abs(target.Weight))
					coin[target.InstrumentID] = coin[target.InstrumentID].Add(abs(target.Weight))
					if target.Weight.IsNegative() {
						shortSide[target.InstrumentID] = shortSide[target.InstrumentID].Add(abs(target.Weight))
					} else {
						longSide[target.InstrumentID] = longSide[target.InstrumentID].Add(target.Weight)
					}
					if target.Hold {
						holdGross = holdGross.Add(abs(target.Weight))
						anyHold[target.InstrumentID] = true
						if state.Targets[key] != target.Weight.String() {
							report("保持目标与上期不同", seed, i, text, key+" 上期 "+state.Targets[key]+" 本期 "+target.Weight.String())
						}
					}
				}
				if gross.Cmp(leverage) > 0 {
					report("总敞口超过杠杆", seed, i, text, gross.String()+"（保持 "+holdGross.String()+"）")
				}
				if spot.Cmp(quant.One()) > 0 {
					report("现货合计超过 1", seed, i, text, spot.String())
				}
				if strategy.Portfolio.HasMaxWeight {
					for id, w := range coin {
						if w.Cmp(strategy.Portfolio.MaxWeight) > 0 && !anyHold[id] {
							report("单币超过 max_weight", seed, i, text, id+" "+w.String())
						}
					}
				}
				if l := strategy.Portfolio.Limits; l != nil {
					for id, w := range longSide {
						if l.HasLongMax && w.Cmp(l.LongMax) > 0 && !anyHold[id] {
							report("多头超过 limits.long_max", seed, i, text, id+" "+w.String())
						}
					}
					for id, w := range shortSide {
						if l.HasShortMax && w.Cmp(l.ShortMax) > 0 && !anyHold[id] {
							report("空头超过 limits.short_max", seed, i, text, id+" "+w.String())
						}
					}
				}
				var stateKeys, targetKeys []string
				for key := range d.State.Targets {
					stateKeys = append(stateKeys, key)
				}
				for key := range perKey {
					targetKeys = append(targetKeys, key)
				}
				sort.Strings(stateKeys)
				sort.Strings(targetKeys)
				if strings.Join(stateKeys, ",") != strings.Join(targetKeys, ",") {
					report("状态里的目标与输出不一致", seed, i, text, strings.Join(stateKeys, ",")+" / "+strings.Join(targetKeys, ","))
				}
				for _, rule := range program.Rules {
					sum := d.Summary.Rules[rule.Rule.ID]
					limit := rule.Rule.Weight.Total
					if rule.Rule.Scale != nil {
						limit = limit.Mul(quant.Must(strconv.FormatFloat(rule.Rule.Scale.Max, 'f', -1, 64)))
					}
					if sum.Allocated != "" && quant.Must(sum.Allocated).Cmp(limit) > 0 {
						report("规则权重超过预算", seed, i, text, rule.Rule.ID+" "+sum.Allocated+" > "+limit.String())
					}
				}
			} else {
				skippedBars++
				if d.SkipReason == SkipConfigError {
					problems["整期 config_error："+trimAt(strings.Join(d.Summary.Notes, ";"), 70)]++
				}
			}
			state = d.State
			copied := bar
			last = &copied
		}
	}
	t.Logf("策略 %d/%d 份可编译，ok %d 期，跳过 %d 期", parsed, seeds, okBars, skippedBars)
	var kinds []string
	for kind := range problems {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		t.Logf("%6d  %s", problems[kind], kind)
	}
}

func trimAt(text string, n int) string {
	runes := []rune(text)
	if len(runes) > n {
		return string(runes[:n])
	}
	return text
}
