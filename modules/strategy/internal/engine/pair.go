package engine

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
)

// 本文件是配对规则（type: pair）的求值：把每一对当成一个标的拼成一帧，直接走普通规则的整套求值（冻结、缺数保持、过滤、打分、
// 选择、进出场、配权、杠杆约束），最后把每一对的权重拆成一多一空两条腿。规则状态按配对 id 保存，组合目标仍按（标的, 市场）保存。

// pairOf 是一对的两条腿：所在的（标的, 市场）与名义比例。
type pairOf struct {
	id    string
	long  Target
	short Target
	ratio quant.Decimal
}

func (p pairOf) legs() [2]Target { return [2]Target{p.long, p.short} }

// split 把一对的总权重拆成两条腿：多腿 w ÷ (1 + ratio)，空腿 −w × ratio ÷ (1 + ratio)，各自向零截断到权重精度。
// 任一条腿截断后为零时两条都不出，不留单腿。
func (p pairOf) split(weight, tolerance quant.Decimal) []Target {
	long, short := p.long, p.short
	total := quant.One().Add(p.ratio)
	long.Weight = truncateWeightWith(weight.Div(total), tolerance)
	short.Weight = truncateWeightWith(weight.Mul(p.ratio).Div(total).Neg(), tolerance)
	if long.Weight.IsZero() || short.Weight.IsZero() {
		return nil
	}
	return []Target{long, short}
}

// evaluatePairs 对一帧输入求配对策略。
func evaluatePairs(program *dsl.Program, frame Frame, previous State) Decision {
	mode := program.Strategy.Market
	pairs := make(map[string]pairOf)
	synthetic := Frame{BarEnd: frame.BarEnd, BarIndex: frame.BarIndex, Rows: map[string]Row{}, RowMarket: map[string]string{},
		Expected: map[string][]string{}, AgedOut: map[string][]string{}, FailedColumns: map[string]map[string]string{}}
	// 上期每一对的权重是两条腿绝对值之和；已持有的配对按规则状态找，这样整对下架、不再是候选时也认得出来。
	before := State{Rules: previous.Rules, Targets: map[string]string{}}
	for i := range program.Rules {
		rule := &program.Rules[i]
		for _, pair := range pairCandidates(rule.Rule, mode, frame) {
			pairs[pair.id] = pair
			synthetic.Expected[rule.Rule.ID] = append(synthetic.Expected[rule.Rule.ID], pair.id)
			synthetic.Universe = append(synthetic.Universe, pair.id)
			addPairRow(rule, frame, pair, &synthetic)
		}
		for _, id := range previous.Rules[rule.Rule.ID].Held {
			pair, ok := pairs[id]
			if !ok {
				if pair, ok = findPair(rule.Rule, mode, id); !ok {
					continue
				}
				pairs[id] = pair
				synthetic.Universe = append(synthetic.Universe, id)
			}
			if weight := pair.previousWeight(previous); !weight.IsZero() {
				before.Targets[TargetKey(id, dsl.MarketSwap)] = weight.String()
			}
		}
	}
	if len(frame.Universe) == 0 {
		synthetic.Universe = nil // 整个基础集合没有数据：整期跳过，不能当成全部下架去平仓
	}
	sort.Strings(synthetic.Universe)
	if len(frame.Universe) > 0 && len(synthetic.Universe) == 0 {
		return skipped(Decision{Summary: Summary{Universe: len(frame.Universe), Rules: map[string]RuleSummary{}}}, previous, SkipNoData, "没有两条腿都在架的配对")
	}
	held := indexHeld(before)
	decision := evaluateFrame(program, dsl.SingleMarket(dsl.MarketSwap), synthetic, nil, before, held, held)
	sortItems(program, decision.Items)
	if decision.Status != StatusOK {
		decision.State = previous
		return decision
	}
	splitPairTargets(&decision, pairs, mode, previous, quantizationTolerance(program))
	return decision
}

// previousWeight 返回这一对上期的总权重：两条腿绝对值之和。
func (p pairOf) previousWeight(previous State) quant.Decimal {
	sum := quant.Zero()
	for _, leg := range p.legs() {
		if weight, err := quant.Parse(previous.Targets[TargetKey(leg.InstrumentID, leg.Market)]); err == nil {
			sum = sum.Add(abs(weight))
		}
	}
	return sum
}

func newPair(mode dsl.Market, id, long, short string, ratio quant.Decimal) pairOf {
	return pairOf{id: id, ratio: ratio,
		long:  Target{InstrumentID: long, Market: mode.LegMarket(dsl.LegLong), PairID: id},
		short: Target{InstrumentID: short, Market: mode.LegMarket(dsl.LegShort), PairID: id}}
}

// pairCandidates 返回规则本期的候选：配对列表，或选币范围里两个市场都在架的标的。任一条腿不在架的不算候选，已持有的会整对平仓。
func pairCandidates(rule dsl.Rule, mode dsl.Market, frame Frame) []pairOf {
	var candidates []pairOf
	if rule.PairsAuto {
		for _, id := range frame.Expected[rule.ID] {
			candidates = append(candidates, newPair(mode, id, id, id, quant.One()))
		}
	} else {
		for _, pair := range rule.Pairs {
			candidates = append(candidates, newPair(mode, pair.ID, pair.Long, pair.Short, pair.Ratio))
		}
	}
	kept := candidates[:0]
	for _, pair := range candidates {
		_, long := frame.Markets[pair.long.Market].Listed[pair.long.InstrumentID]
		_, short := frame.Markets[pair.short.Market].Listed[pair.short.InstrumentID]
		if long && short {
			kept = append(kept, pair)
		}
	}
	return kept
}

// findPair 按 id 找规则里的配对（不要求在架）；自动配对的 id 就是标的 ID。
func findPair(rule dsl.Rule, mode dsl.Market, id string) (pairOf, bool) {
	if rule.PairsAuto {
		return newPair(mode, id, id, id, quant.One()), true
	}
	for _, pair := range rule.Pairs {
		if pair.ID == id {
			return newPair(mode, id, pair.Long, pair.Short, pair.Ratio), true
		}
	}
	return pairOf{}, false
}

// addPairRow 把一对拼成一行：ratio、long.*、short.* 与按顺序算出的 let。
//   - 任一条腿停牌或所在市场本期不可用：整对没有行，并在规则引用的每一列上记这个原因，已持有的据此保持不动；
//   - 任一条腿没有行：整对没有行，按缺数处理；
//   - 某一列上游失败：这一列记失败原因，不使用它的值；
//   - let 依赖的列缺失，或结果不是有限数：不写进行里，按缺数处理。
func addPairRow(rule *dsl.CompiledRule, frame Frame, pair pairOf, out *Frame) {
	columns := rule.Columns()
	fail := func(column, reason string) {
		if out.FailedColumns[column] == nil {
			out.FailedColumns[column] = make(map[string]string)
		}
		out.FailedColumns[column][pair.id] = reason
	}
	if reason := pairDown(frame, pair); reason != "" {
		for _, column := range columns {
			fail(column, reason)
		}
		return
	}
	rows, aged := map[string]Row{}, false
	complete := true
	for leg, target := range map[string]Target{dsl.LegLong: pair.long, dsl.LegShort: pair.short} {
		market := frame.Markets[target.Market]
		row, ok := market.Rows[target.InstrumentID]
		complete = complete && ok
		rows[leg] = row
		_, young := market.AgedOut[target.InstrumentID]
		aged = aged || young
	}
	if aged {
		out.AgedOut[rule.Rule.ID] = append(out.AgedOut[rule.Rule.ID], pair.id)
	}
	values := map[string]float64{"ratio": decimalFloat(pair.ratio)}
	for _, name := range columns {
		leg, column := dsl.SplitSourceColumn(name)
		if leg == "" {
			continue
		}
		target := pair.long
		if leg == dsl.LegShort {
			target = pair.short
		}
		if reason, failed := frame.Markets[target.Market].Failed[column][target.InstrumentID]; failed {
			fail(name, reason)
			continue
		}
		if value, ok := rows[leg].Values[column]; ok {
			values[name] = value
		}
	}
	if !complete {
		return
	}
	for _, item := range rule.Let {
		if value, ok := letValue(item, pair.id, values); ok {
			values[item.Name] = value
		}
	}
	out.Rows[pair.id] = Row{Values: values}
	out.RowMarket[pair.id] = dsl.MarketSwap
}

// pairDown 返回让整对保持不动的原因：任一条腿停牌，或所在市场本期不可用；都没有时为空。
// 输入层把这两种原因记在该市场要读的每一列上（见 input 的 marketUnavailable、markSuspended），看到一列就够。
func pairDown(frame Frame, pair pairOf) string {
	down := ""
	for _, target := range pair.legs() {
		for _, subjects := range frame.Markets[target.Market].Failed {
			switch subjects[target.InstrumentID] {
			case FailedSuspended:
				return FailedSuspended
			case FailedMarket:
				down = FailedMarket
			}
		}
	}
	return down
}

// letValue 求一个中间量；依赖不全或结果不是有限数时返回 false。
func letValue(item dsl.CompiledLet, id string, values map[string]float64) (float64, bool) {
	for _, column := range item.Expression.AllColumns() {
		if _, ok := values[column]; !ok {
			return 0, false
		}
	}
	raw, err := item.Expression.Run(rowEnv(item.Expression, id, Row{Values: values}, 0, nil))
	if err != nil {
		return 0, false
	}
	value, ok := toFloat(raw)
	return value, ok && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func decimalFloat(value quant.Decimal) float64 {
	out, _ := value.Rat().Float64()
	return out
}

// splitPairTargets 把按配对得到的目标拆成两条腿，重算摘要里的敞口与换手，并把状态里的组合目标换成（标的, 市场）键。
// 保持不动的配对沿用两条腿上期的权重；现货腿合计超过预算时，其余配对乘同一个系数，两条腿一起缩小。
func splitPairTargets(decision *Decision, pairs map[string]pairOf, mode dsl.Market, previous State, tolerance quant.Decimal) {
	var targets []Target
	spotHeld, spotNew := quant.Zero(), quant.Zero()
	for _, target := range decision.Targets {
		pair := pairs[target.InstrumentID]
		if !target.Hold {
			if mode.LegMarket(dsl.LegLong) == dsl.MarketSpot {
				spotNew = spotNew.Add(target.Weight.Div(quant.One().Add(pair.ratio)))
			}
			continue
		}
		for _, leg := range pair.legs() {
			weight, err := quant.Parse(previous.Targets[TargetKey(leg.InstrumentID, leg.Market)])
			if err != nil || weight.IsZero() {
				continue
			}
			leg.Weight, leg.Hold = weight, true
			targets = append(targets, leg)
			if leg.Market == dsl.MarketSpot {
				spotHeld = spotHeld.Add(weight)
			}
		}
	}
	remaining := quant.One().Sub(spotHeld)
	if remaining.IsNegative() {
		remaining = quant.Zero()
	}
	shrink := spotNew.Cmp(remaining) > 0
	if shrink {
		decision.Summary.Notes = append(decision.Summary.Notes, fmt.Sprintf("现货腿合计 %s 超过现货预算 %s，除保持不动的以外，各配对的两条腿按同一比例缩小", spotNew.RoundTo(WeightPlaces).String(), remaining.String()))
	}
	for _, target := range decision.Targets {
		if target.Hold {
			continue
		}
		weight := target.Weight
		if shrink {
			weight = scaleWeight(weight, remaining, spotNew)
		}
		targets = append(targets, pairs[target.InstrumentID].split(weight, tolerance)...)
	}
	sort.Slice(targets, func(i, j int) bool {
		return lessKey(TargetKey(targets[i].InstrumentID, targets[i].Market), TargetKey(targets[j].InstrumentID, targets[j].Market))
	})
	gross, spotNet, swapNet := quant.Zero(), quant.Zero(), quant.Zero()
	decision.State.Targets = make(map[string]string, len(targets))
	for _, target := range targets {
		gross = gross.Add(abs(target.Weight))
		if target.Market == dsl.MarketSpot {
			spotNet = spotNet.Add(target.Weight)
		} else {
			swapNet = swapNet.Add(target.Weight)
		}
		decision.State.Targets[TargetKey(target.InstrumentID, target.Market)] = target.Weight.String()
	}
	net := spotNet.Add(swapNet)
	decision.Targets = targets
	decision.Summary.Gross, decision.Summary.Net = gross.String(), net.String()
	decision.Summary.Cash = ""
	if mode.Single() {
		decision.Summary.Cash = quant.One().Sub(net).String()
	} else {
		decision.Summary.SpotNet, decision.Summary.SwapNet = spotNet.String(), swapNet.String()
	}
	decision.Summary.Turnover = turnover(targets, previous.Targets).RoundTo(WeightPlaces).String()
	decision.Summary.Notes = pairNotes(decision.Summary.Notes)
}

// pairNotes 把通用说明里的“标的”换成“配对”：求值时每一对当成一个标的。
func pairNotes(notes []string) []string {
	for i, note := range notes {
		notes[i] = strings.Replace(note, "个标的因", "个配对因", 1)
	}
	return notes
}
