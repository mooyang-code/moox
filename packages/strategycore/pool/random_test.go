package pool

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

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// 随机生成策略池定义（各种分配方式）、成员结果与行情，检查推进的不变量与成员账本。MOOX_RANDOM_SEEDS 调整份数。

func pick(r *rand.Rand, items ...string) string { return items[r.Intn(len(items))] }

func randomPoolBody(r *rand.Rand, ids []string, leverage int, sided bool) string {
	var b strings.Builder
	ratio := func() string { return strconv.FormatFloat(float64(r.Intn(13))/10, 'f', -1, 64) }
	ratios := func() string {
		var parts []string
		for _, id := range ids {
			parts = append(parts, id+": "+ratio())
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	method := pick(r, "fixed", "rotation")
	if sided {
		method = pick(r, "fixed", "drift", "drift")
	}
	b.WriteString("  allocation:\n    method: " + method + "\n")
	switch method {
	case "fixed":
		b.WriteString("    ratios: " + ratios() + "\n")
	case "rotation":
		factors := []string{}
		for i := 0; i <= r.Intn(3); i++ {
			factors = append(factors, fmt.Sprintf("{name: %s, window: %d, weight: %d}", []string{"return", "ma_ratio", "drawdown"}[i], 2+r.Intn(5), 1+r.Intn(3)))
		}
		fmt.Fprintf(&b, "    rotation: {top: %d, factors: [%s]}\n", 1+r.Intn(len(ids)), strings.Join(factors, ", "))
	case "drift":
		b.WriteString("    ratios: " + ratios() + "\n")
		if r.Intn(3) > 0 {
			side := func() string {
				kind := pick(r, "none", "every_bar", "periodic", "threshold", "both")
				parts := []string{"rebalance: " + kind, "drift_by: " + pick(r, "notional", "nav")}
				if kind == "periodic" || kind == "both" {
					parts = append(parts, fmt.Sprintf("period_bars: %d", 1+r.Intn(5)))
				}
				if kind == "threshold" || kind == "both" {
					parts = append(parts, "threshold: "+pick(r, "0.05", "0.2"))
				}
				if kind != "none" && r.Intn(2) == 0 {
					parts = append(parts, fmt.Sprintf("spread_bars: %d", 1+r.Intn(4)))
				}
				return "{" + strings.Join(parts, ", ") + "}"
			}
			fmt.Fprintf(&b, "    sides: {long: %s, short: %s}\n", side(), side())
		}
	}
	if sided && len(ids) >= 3 && r.Intn(3) == 0 {
		fmt.Fprintf(&b, "    switch: [{when: {empty: %s}, move: {from: %s, to: [%s]}}]\n", ids[2], ids[0], ids[1])
	}
	if method != "drift" {
		if r.Intn(3) == 0 {
			fmt.Fprintf(&b, "  timing: {window: %d}\n", 2+r.Intn(5))
		}
		if r.Intn(3) == 0 {
			b.WriteString("  step: " + pick(r, "0.05", "0.2") + "\n")
		}
	} else if r.Intn(3) == 0 {
		fmt.Fprintf(&b, "  freeze: {watch: %s, window_bars: %d, threshold: 0.05, bars: %d}\n", pick(r, "["+ids[0]+"]", "["+ids[1]+"]"), 1+r.Intn(4), 1+r.Intn(4))
	}
	if sided && r.Intn(2) == 0 {
		b.WriteString("  exposure: {bands: [{" + pick(r, "min: -0.1, max: 0.3, adjust: reduce_larger", "min: -0.2, max: 0.2, adjust: raise_smaller", "min: 0, max: 0.5, adjust: auto, pivot: 0.8", "min: 0, max: 0, adjust: raise_smaller, when_gross_below: 1") + "}]}\n")
	}
	if sided && r.Intn(2) == 0 {
		b.WriteString("  gross: " + pick(r, "{max: 1}", "{min: 0.5, max: 1}", "{min: 0.8}") + "\n")
	}
	fmt.Fprintf(&b, "  fees: {spot_bps: %d, swap_bps: %d%s}\n", r.Intn(30), r.Intn(20), pick(r, "", ", funding_column: funding_rate"))
	return b.String()
}

func encodePoolDecision(d engine.Decision) string {
	raw, err := json.Marshal(map[string]any{"status": d.Status, "reason": d.SkipReason, "targets": targets(d), "state": d.State, "summary": d.Summary, "items": d.Items})
	if err != nil {
		return "编码失败：" + err.Error()
	}
	return string(raw)
}

func TestPoolRandomSteps(t *testing.T) {
	seeds := 300
	if v := os.Getenv("MOOX_RANDOM_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	problems := map[string]int{}
	report := func(kind string, seed, bar int, text, detail string) {
		problems[kind]++
		if problems[kind] <= 2 {
			t.Errorf("【%s】seed=%d bar=%d\n%s\n%s", kind, seed, bar, detail, text)
		}
	}
	okBars := 0
	for seed := 0; seed < seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		sided := r.Intn(2) == 0
		n := 2 + r.Intn(3)
		ids := []string{"a", "b", "c", "d"}[:n]
		leverage := 1 + r.Intn(3)
		sides := map[string]string{}
		var list strings.Builder
		strategies := map[string]dsl.Strategy{}
		for i, id := range ids {
			sides[id] = dsl.SideLong
			if sided && i%2 == 1 {
				sides[id] = dsl.SideShort
			}
			fmt.Fprintf(&list, "    - {id: %s, strategy: s_%s}\n", id, id)
			strategies[id] = sidedMember(t, sides[id])
		}
		portfolio := fmt.Sprintf("portfolio: {leverage: %d%s}\n", leverage, pick(r, "", "", ", max_weight: 0.4", ", limits: {long_max: 0.3, short_max: 0.3}"))
		text := "name: pool\nbar: 1h\nstrategy_pool:\n  members:\n" + list.String() + randomPoolBody(r, ids, leverage, sided) + portfolio
		strategy, err := dsl.Parse([]byte(text))
		if err != nil {
			problems["解析不通过："+cut(err.Error(), 70)]++
			continue
		}
		mode := dsl.SingleMarket(dsl.MarketSwap)
		if !sided {
			mode = dsl.Market{Select: dsl.MarketBoth, Prefer: dsl.MarketSpot}
		}
		cfg, err := NewConfig(strategy, mode, strategies, engine.PoolClock{})
		if err != nil {
			problems["配置不通过："+cut(err.Error(), 70)]++
			continue
		}
		coins := []string{"X", "Y", "Z", "W", "V"}
		prices := map[string]float64{}
		for _, c := range coins {
			prices[c] = 20 + r.Float64()*100
		}
		state := engine.State{}
		index := int64(1)
		violent := r.Intn(5) == 0
		for i := 0; i < 25; i++ {
			index += int64(1 + r.Intn(8)/7)
			swing := 0.1
			if violent {
				swing = 0.9
			}
			priceKeys, funding := map[string]float64{}, map[string]float64{}
			for _, c := range coins {
				prices[c] *= 1 + (r.Float64()-0.5)*swing
				if r.Intn(15) == 0 {
					continue // 本期没有价格
				}
				priceKeys[c+"|swap"], priceKeys[c+"|spot"] = prices[c]*1.001, prices[c]
				funding[c+"|swap"] = (r.Float64() - 0.5) * 0.002
			}
			var members []MemberResult
			for _, id := range ids {
				if r.Intn(8) == 0 {
					members = append(members, fail(id, pick(r, "no_data", "too_many_missing", "config_error")))
					continue
				}
				count := r.Intn(4)
				picked := map[string]string{}
				var held []string
				for k := 0; k < count; k++ {
					market := "swap"
					if !sided && r.Intn(2) == 0 {
						market = "spot"
					}
					key := coins[r.Intn(len(coins))] + "|" + market
					w := float64(1+r.Intn(10)) / 10 / float64(count)
					if sides[id] == dsl.SideShort {
						w = -w
					}
					picked[key] = strconv.FormatFloat(w, 'f', 4, 64)
					if r.Intn(10) == 0 {
						// 保持标记：权重要等于该成员上期的目标。
						if before, ok := previousMember(state, id)[key]; ok {
							picked[key] = before
							held = append(held, key)
						}
					}
				}
				result := pass(id, picked)
				sort.Slice(result.Decision.Targets, func(a, b int) bool {
					return result.Decision.Targets[a].InstrumentID+result.Decision.Targets[a].Market < result.Decision.Targets[b].InstrumentID+result.Decision.Targets[b].Market
				})
				for k := range result.Decision.Targets {
					target := &result.Decision.Targets[k]
					for _, h := range held {
						if engine.TargetKey(target.InstrumentID, target.Market) == h {
							target.Hold = true
						}
					}
				}
				members = append(members, result)
			}
			in := Input{BarIndex: index, Prices: priceKeys, Funding: funding, Members: members}
			before, _ := json.Marshal(state)
			d, err := Step(cfg, state, in)
			if err != nil {
				report("推进报错", seed, i, text, err.Error())
				break
			}
			after, _ := json.Marshal(state)
			if string(before) != string(after) {
				report("改动了传入的状态", seed, i, text, "")
			}
			got := encodePoolDecision(d)
			if strings.HasPrefix(got, "编码失败") {
				report("结果无法编码（NaN/Inf）", seed, i, text, got)
				break
			}
			again, _ := Step(cfg, state, in)
			if encodePoolDecision(again) != got {
				report("同样输入两次结果不同", seed, i, text, got+"\n→"+encodePoolDecision(again))
			}
			var restored engine.State
			_ = json.Unmarshal(before, &restored)
			viaJSON, _ := Step(cfg, restored, in)
			if encodePoolDecision(viaJSON) != got {
				report("状态经 JSON 往返后结果不同", seed, i, text, got+"\n→"+encodePoolDecision(viaJSON))
			}
			seen := map[string]bool{}
			for _, item := range d.Items {
				key := item.RuleID + "|" + item.InstrumentID
				if seen[key] {
					report("明细重复", seed, i, text, key)
				}
				seen[key] = true
			}
			if d.Status == engine.StatusOK {
				okBars++
				gross, spot := quant.Zero(), quant.Zero()
				for _, target := range d.Targets {
					w := target.Weight
					if w.IsNegative() {
						w = w.Neg()
						if dsl.SpotLike(target.Market) {
							report("现货负权重", seed, i, text, target.InstrumentID)
						}
					}
					gross = gross.Add(w)
					if dsl.SpotLike(target.Market) {
						spot = spot.Add(w)
					}
					if cfg.Portfolio.HasMaxWeight && !target.Hold && mode.Single() && w.Cmp(cfg.Portfolio.MaxWeight) > 0 {
						report("单标的超过 max_weight", seed, i, text, target.InstrumentID+" "+w.String())
					}
				}
				if gross.Cmp(cfg.Portfolio.Leverage) > 0 {
					report("总敞口超过杠杆", seed, i, text, gross.String())
				}
				if spot.Cmp(quant.One()) > 0 {
					report("现货合计超过 1", seed, i, text, spot.String())
				}
				decoded, err := DecodeState(d.State.Pool)
				if err != nil {
					report("池状态无法解码", seed, i, text, err.Error())
				}
				for id, book := range decoded.Ledgers {
					if math.IsNaN(book.Cash) || math.IsInf(book.Cash, 0) {
						report("账本现金不是有限数", seed, i, text, id)
					}
					for key, position := range book.Positions {
						if strings.HasSuffix(key, "|spot") && position.Quantity < 0 {
							report("账本现货数量为负", seed, i, text, id+" "+key)
						}
					}
					if book.Bankrupt && d.Summary.Pool != nil {
						for _, member := range d.Summary.Pool.Members {
							if member.ID == id && i > 0 && member.Equity > 1e-6 && len(book.Positions) > 0 {
								hasPrice := true
								for key := range book.Positions {
									if _, ok := priceKeys[key]; !ok {
										hasPrice = false
									}
								}
								if hasPrice {
									report("爆仓后仍有持仓", seed, i, text, id)
								}
							}
						}
					}
				}
			}
			state = d.State
		}
	}
	t.Logf("池 %d 份，ok %d 期", seeds, okBars)
	var kinds []string
	for kind := range problems {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		t.Logf("%6d  %s", problems[kind], kind)
	}
}

func previousMember(state engine.State, id string) map[string]string {
	if member, ok := state.Members[id]; ok {
		out := make(map[string]string, len(member.Targets))
		for k, v := range member.Targets {
			out[k] = v.String()
		}
		return out
	}
	return nil
}

func cut(text string, n int) string {
	runes := []rune(text)
	if len(runes) > n {
		return string(runes[:n])
	}
	return text
}
