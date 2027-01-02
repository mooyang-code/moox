package frame

import (
	"maps"
	"math/bits"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// MarketRows 是装配一个市场的输入：本期与上一根的行（按标的归并）、失败证据。实时由 LoadBar 读出，回放由分段读取给出。
type MarketRows struct {
	Market   string
	Current  map[string]Row
	Previous map[string]Row
	// Failed 是该市场的失败证据（列名 → 标的 → 原因）；无失败证据时为空。
	Failed map[string]map[string]string
}

// Assembly 是一期装配引擎帧所需的全部输入，由调用方各自读取、构造：基础集合（Sets）实时与回放的口径不同，这里不关心它从哪来。
type Assembly struct {
	Program  *dsl.Program
	Boundary period.PeriodBoundaries
	Sets     Sets
	Holdings map[string]engine.HoldingClock
	// Listed 是各市场本期列出的标的（年龄判定的口径）；MarketPassed 是策略级 min_age_bars 下各市场通过年龄判定的标的
	// （没做年龄判定的市场不出现）。
	Listed       AgeListed
	MarketPassed map[string]map[string]struct{}
	Markets      []MarketRows
}

// AssembleFrame 把一期的集合划分、年龄判定结果与各市场的行装配成引擎帧（纯函数，不读 Storage）。实时、试算、研究回放、
// 策略池回放与预热、离线研究都调它，附加来源的列之后由调用方用 MergeSourceRows 并进各市场的行。
//
// 规则：只取基础集合里的标的的行；用到 bars[-1] 时带上上一根的值。多个市场时，某个市场里年龄不够的标的不用这个市场的行
// （老币刚上线永续，不能用现货的历史直接通过永续的年龄检查；配对策略按每条腿判断，单市场也记）：只记进该市场的 AgedOut，由选币池构造决定（已持仓的豁免）。
func AssembleFrame(in Assembly) engine.Frame {
	sets := in.Sets
	frame := engine.Frame{
		BarEnd:         in.Boundary.BarEnd,
		BarIndex:       in.Boundary.BarIndex,
		Markets:        make(map[string]engine.MarketInput, len(in.Markets)),
		Universe:       sets.Universe,
		Expected:       sets.Expected,
		AgedOut:        sets.AgedOut,
		AgedOutReasons: sets.AgedOutReasons,
		Holdings:       in.Holdings,
	}
	manyMarkets := len(in.Markets) > 1
	pairs := in.Program.Strategy.HasPairs()
	for _, market := range in.Markets {
		input := engine.MarketInput{Rows: make(map[string]engine.Row, len(market.Current)), Failed: market.Failed}
		if pairs {
			input.Listed = in.Listed[market.Market]
		}
		passed, probed := in.MarketPassed[market.Market]
		for subjectID, row := range market.Current {
			if _, ok := sets.Subjects[subjectID]; !ok {
				continue
			}
			if (manyMarkets || pairs) && probed {
				if _, listed := in.Listed[market.Market][subjectID]; listed {
					if _, ok := passed[subjectID]; !ok {
						if input.AgedOut == nil {
							input.AgedOut = make(map[string]struct{})
						}
						input.AgedOut[subjectID] = struct{}{}
					}
				}
			}
			// 来源读了 __params 时带上各可变成员这一行实际用的参数，params() 读它；没读时为空，params() 取到 NaN。
			engineRow := engine.Row{Values: row.Values, Params: row.Params}
			if in.Program.UsesPreviousBar {
				if prev, ok := market.Previous[subjectID]; ok {
					engineRow.Previous = prev.Values
				}
			}
			input.Rows[subjectID] = engineRow
		}
		frame.Markets[market.Market] = input
	}
	return frame
}

// AssembleColumnFrame 将一期输入直接装配为复用的列式数据帧 engine.ColumnFrame（跳过中间 map[string]engine.Row 构造与来源列 map 克隆），
// 供回放与离线研究热路径直接喂给 engine.EvaluateColumns。配对策略由调用方退回 AssembleFrame。
func AssembleColumnFrame(session *engine.EvalSession, in Assembly, previous engine.State) *engine.ColumnFrame {
	if session == nil || session.Program != in.Program {
		session = engine.NewEvalSession(in.Program)
	}
	if in.Program.Strategy.HasPairs() {
		return session.LoadFrame(AssembleFrame(in), previous)
	}
	syms := session.Symbols
	schema := session.Schema
	sets := in.Sets

	// 1. 登记全部涉及标的
	for _, id := range sets.Universe {
		syms.Intern(id)
	}
	for _, ids := range sets.Expected {
		for _, id := range ids {
			syms.Intern(id)
		}
	}
	for _, ids := range sets.AgedOut {
		for _, id := range ids {
			syms.Intern(id)
		}
	}
	for _, m := range in.Markets {
		for id := range m.Current {
			if _, ok := sets.Subjects[id]; ok {
				syms.Intern(id)
			}
		}
		for _, subs := range m.Failed {
			for id := range subs {
				syms.Intern(id)
			}
		}
	}
	for key := range previous.Targets {
		id, _ := engine.SplitTargetKey(key)
		syms.Intern(id)
	}
	for _, rs := range previous.Rules {
		for _, id := range rs.Held {
			syms.Intern(id)
		}
	}

	numParams := len(schema.ParamRefs)
	cf := session.PrepareColumnFrame(in.Boundary.BarEnd, in.Boundary.BarIndex, in.Holdings)

	manyMarkets := len(in.Markets) > 1
	for _, m := range in.Markets {
		mIdx, ok := syms.MarketIndex(m.Market)
		if !ok {
			continue
		}
		view := &cf.Markets[mIdx]
		passed, probed := in.MarketPassed[m.Market]
		listed := in.Listed[m.Market]
		for subjectID, row := range m.Current {
			if _, ok := sets.Subjects[subjectID]; !ok {
				continue
			}
			sym, ok := syms.Lookup(subjectID)
			if !ok {
				continue
			}
			if manyMarkets && probed {
				if _, isListed := listed[subjectID]; isListed {
					if _, ok := passed[subjectID]; !ok {
						view.AgedOut[sym>>6] |= 1 << (sym & 63)
					}
				}
			}
			view.SetRowPresent(sym)
			for col, val := range row.Values {
				if cIdx, ok := schema.ColByName[col]; ok {
					view.SetColValue(cIdx, sym, val)
				}
			}
			if in.Program.UsesPreviousBar {
				if prev, ok := m.Previous[subjectID]; ok {
					for col, val := range prev.Values {
						if pIdx, ok := schema.PrevByName[col]; ok {
							view.SetPrevColValue(pIdx, sym, val)
						}
					}
				}
			}
			if numParams > 0 && len(row.Params) > 0 {
				for pIdx, ref := range schema.ParamRefs {
					if mp := row.Params[ref.Member]; mp != nil {
						if val, ok := mp[ref.Name]; ok {
							view.SetParam(int32(pIdx), sym, val)
						}
					}
				}
			}
		}
		for col, subs := range m.Failed {
			cIdx, ok := schema.ColByName[col]
			if !ok {
				cIdx = -1
			}
			for id, reason := range subs {
				if sym, ok := syms.Lookup(id); ok {
					view.SetFail(cIdx, sym, cf.EncodeFail(reason))
				}
			}
		}
	}

	for _, id := range sets.Universe {
		if sym, ok := syms.Lookup(id); ok {
			cf.Universe = append(cf.Universe, sym)
		}
	}
	syms.SortByID(cf.Universe)
	for i := range schema.RulePlans {
		ruleID := in.Program.Rules[i].Rule.ID
		exp := cf.Expected[i]
		for _, id := range sets.Expected[ruleID] {
			if sym, ok := syms.Lookup(id); ok {
				exp = append(exp, sym)
			}
		}
		syms.SortByID(exp)
		cf.Expected[i] = exp

		aged := cf.AgedOut[i]
		for _, id := range sets.AgedOut[ruleID] {
			if sym, ok := syms.Lookup(id); ok {
				aged = append(aged, sym)
			}
		}
		cf.AgedOut[i] = aged

		if rawReasons := sets.AgedOutReasons[ruleID]; len(rawReasons) > 0 {
			rm := cf.AgedOutReasons[i]
			if rm == nil {
				rm = make(map[uint32]string, len(rawReasons))
			}
			for id, reason := range rawReasons {
				if sym, ok := syms.Lookup(id); ok {
					rm[sym] = reason
				}
			}
			cf.AgedOutReasons[i] = rm
		} else {
			cf.AgedOutReasons[i] = nil
		}
	}
	return cf
}

// MergeColumnSource 将附加来源的列直接写入列式数据帧（ColumnFrame）指定市场的连续列数组（零行级 map 克隆，仅写入当期已有行的标的）。
func MergeColumnSource(cf *engine.ColumnFrame, market, name string, source map[string]Row) {
	MergeColumnSourceWithSubject(cf, market, name, "", source)
}

// MergeColumnSourceWithSubject 将附加来源的列写入列式数据帧指定市场；当 broadcastSubject 非空时，
// 仅读取 source[broadcastSubject] 并将有效列值向当期全部有行标的固定广播。
func MergeColumnSourceWithSubject(cf *engine.ColumnFrame, market, name, broadcastSubject string, source map[string]Row) {
	if cf == nil || cf.Symbols == nil || cf.Schema == nil || len(source) == 0 {
		return
	}
	mIdx, ok := cf.Symbols.MarketIndex(market)
	if !ok || int(mIdx) >= len(cf.Markets) {
		return
	}
	view := &cf.Markets[mIdx]
	type colMap struct {
		field string
		cIdx  int32
	}
	srcCols := cf.Schema.Program.SourceColumns[name]
	if len(srcCols) == 0 {
		return
	}
	mapped := make([]colMap, 0, len(srcCols))
	for _, field := range srcCols {
		if cIdx, ok := cf.Schema.ColByName[dsl.SourceColumn(name, field)]; ok {
			mapped = append(mapped, colMap{field: field, cIdx: cIdx})
		}
	}
	if len(mapped) == 0 {
		return
	}
	if broadcastSubject != "" {
		got, ok := source[broadcastSubject]
		if !ok || len(got.Values) == 0 {
			return
		}
		for _, cm := range mapped {
			val, exists := got.Values[cm.field]
			if !exists {
				continue
			}
			BroadcastColumnValue(view, cm.cIdx, val)
		}
		return
	}
	for id, got := range source {
		if len(got.Values) == 0 {
			continue
		}
		sym, ok := cf.Symbols.Lookup(id)
		if !ok {
			continue
		}
		if view.RowPresent[sym>>6]&(1<<(sym&63)) == 0 {
			continue
		}
		for _, cm := range mapped {
			if val, exists := got.Values[cm.field]; exists {
				view.SetColValue(cm.cIdx, sym, val)
			}
		}
	}
}

// BroadcastColumnValue 将单参考标的标量值广播写入 view 中所有当期有行（RowPresent=1）的标的槽位。
func BroadcastColumnValue(view *engine.MarketColumns, cIdx int32, val float64) {
	if view == nil || cIdx < 0 || int(cIdx) >= len(view.ColValues) {
		return
	}
	dstPres := view.ColPresent[cIdx]
	dstVals := view.ColValues[cIdx]
	for w, mask := range view.RowPresent {
		if mask == 0 {
			continue
		}
		dstPres[w] |= mask
		for mask != 0 {
			bit := bits.TrailingZeros64(mask)
			s := (w << 6) + bit
			dstVals[s] = val
			mask &= mask - 1
		}
	}
}

// MergeSourceRows 把一个来源的行并进帧里一个市场的行：列名加上 来源名. 前缀；行的列映射复制一份再改，不改动读回的原始行。
func MergeSourceRows(rows map[string]engine.Row, name string, source map[string]Row) {
	MergeSourceRowsWithSubject(rows, name, "", source)
}

// MergeSourceRowsWithSubject 把一个来源的行并进帧里一个市场的行；当 broadcastSubject 非空时，
// 仅读取 source[broadcastSubject] 并将有效列值广播到该市场当期全部已有行。
func MergeSourceRowsWithSubject(rows map[string]engine.Row, name, broadcastSubject string, source map[string]Row) {
	if broadcastSubject != "" {
		got, ok := source[broadcastSubject]
		if !ok || len(got.Values) == 0 {
			return
		}
		for id, row := range rows {
			values := maps.Clone(row.Values)
			if values == nil {
				values = make(map[string]float64, len(got.Values))
			}
			for column, value := range got.Values {
				values[dsl.SourceColumn(name, column)] = value
			}
			row.Values = values
			rows[id] = row
		}
		return
	}
	for id, row := range rows {
		got, ok := source[id]
		if !ok || len(got.Values) == 0 {
			continue
		}
		values := maps.Clone(row.Values)
		if values == nil {
			values = make(map[string]float64, len(got.Values))
		}
		for column, value := range got.Values {
			values[dsl.SourceColumn(name, column)] = value
		}
		row.Values = values
		rows[id] = row
	}
}

// MarkSuspended 给基础集合里的停牌持仓（Subject.Suspended，只有已持有的才会进基础集合）在每个引用列上记 FailedSuspended，引擎据此冻结。
// 必须覆盖写：停牌当天它可能已在因子或 K 线的失败名单里（留着 factor_failed 会按缺数清掉），市场不可用时也已记成 FailedMarket
// （留着会按 market_hold 延后批次重建、计入守门缺数）。
func MarkSuspended(failed map[string]map[string]string, program *dsl.Program, universe map[string]Subject) map[string]map[string]string {
	var allCols []string
	for id, subject := range universe {
		if !subject.Suspended {
			continue
		}
		if allCols == nil {
			allCols = uniqueSorted(append(append([]string(nil), program.Columns...), program.PreviousColumns...))
		}
		if failed == nil {
			failed = make(map[string]map[string]string, len(allCols))
		}
		for _, column := range allCols {
			if failed[column] == nil {
				failed[column] = make(map[string]string)
			}
			failed[column][id] = engine.FailedSuspended
		}
	}
	return failed
}
