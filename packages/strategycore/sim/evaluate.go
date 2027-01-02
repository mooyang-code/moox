package sim

import (
	"context"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/factorname"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// EvaluateBar 装配一期的帧并求值（默认 Explain=true 并返回通用 engine.Frame）。
//   - 基础集合只由选币市场的行构成，另一个市场只提供可用标记；
//   - 当 Market.SubjectsAt 返回时点标的状态时：未上市/已退市标的（Active=false, Suspended=false）排除在基础集合与
//     listed 之外；停牌且上期已持有的标的（Suspended=true && held）按活跃放入基础集合并标记 FailedSuspended，由引擎冻结；
//     停牌且未持有的标的不进入候选；
//   - 线上回放传入静态 Active=true 标的列表时，逻辑与历史行为完全一致。
func EvaluateBar(ctx context.Context, program *dsl.Program, resolved frame.Resolved, markets []Market, members frame.Membership, segments map[string]MarketSegment, bar period.PeriodBoundaries, state engine.State) (engine.Decision, engine.Frame, error) {
	assembly, skipped, err := prepareBarAssembly(ctx, program, resolved, markets, members, segments, bar, state)
	if err != nil {
		return engine.Decision{}, engine.Frame{}, err
	}
	if skipped != nil {
		return *skipped, engine.Frame{}, nil
	}
	assembled, err := assembleFrameWithSources(assembly, resolved, markets, segments, bar)
	if err != nil {
		return engine.Decision{}, engine.Frame{}, err
	}
	decision, err := engine.Evaluate(program, assembled, state)
	return decision, assembled, err
}

// EvaluateBarWithOptions 使用指定求值选项（Explain 开关与可复用 EvalSession）装配一期并求值：
// 非配对策略直接装配列式数据帧（AssembleColumnFrame + MergeColumnSource + EvaluateColumns）以跳过中间 map 帧，
// 配对策略回退通用帧装配并透传 EvaluateOptions。
func EvaluateBarWithOptions(ctx context.Context, program *dsl.Program, resolved frame.Resolved, markets []Market, members frame.Membership, segments map[string]MarketSegment, bar period.PeriodBoundaries, state engine.State, opts engine.EvaluateOptions) (engine.Decision, *engine.ColumnFrame, engine.Frame, error) {
	assembly, skipped, err := prepareBarAssembly(ctx, program, resolved, markets, members, segments, bar, state)
	if err != nil {
		return engine.Decision{}, nil, engine.Frame{}, err
	}
	if skipped != nil {
		return *skipped, nil, engine.Frame{}, nil
	}
	if program.Strategy.HasPairs() {
		assembled, err := assembleFrameWithSources(assembly, resolved, markets, segments, bar)
		if err != nil {
			return engine.Decision{}, nil, engine.Frame{}, err
		}
		decision, err := engine.EvaluateWithOptions(program, assembled, state, opts)
		return decision, nil, assembled, err
	}
	session := opts.Session
	if session == nil || session.Program != program {
		session = engine.NewEvalSession(program)
		opts.Session = session
	}
	cf := frame.AssembleColumnFrame(session, assembly, state)
	for _, m := range markets {
		for _, name := range sortedNames(segments[m.Market].Sources) {
			sourceBoundary, err := resolved.Sources[name].Period(bar.BarEnd)
			if err != nil {
				return engine.Decision{}, nil, engine.Frame{}, err
			}
			rows := segments[m.Market].Sources[name]
			at := sourceBoundary.StorageStart.Unix()
			barRows := rows.Bars[at]
			if len(barRows) == 0 {
				continue
			}
			bcast := resolved.Sources[name].Subject
			amb := rows.Ambiguous[at]
			if len(amb) == 0 {
				frame.MergeColumnSourceWithSubject(cf, m.Market, name, bcast, barRows)
				continue
			}
			usable := make(map[string]frame.Row, len(barRows))
			for id, row := range barRows {
				if _, ambiguous := amb[id]; !ambiguous {
					usable[id] = row
				}
			}
			frame.MergeColumnSourceWithSubject(cf, m.Market, name, bcast, usable)
		}
	}
	decision, err := engine.EvaluateColumns(program, cf, state, opts)
	return decision, cf, engine.Frame{}, err
}

func assembleFrameWithSources(assembly frame.Assembly, resolved frame.Resolved, markets []Market, segments map[string]MarketSegment, bar period.PeriodBoundaries) (engine.Frame, error) {
	assembled := frame.AssembleFrame(assembly)
	for _, m := range markets {
		frameRows := assembled.Markets[m.Market].Rows
		// 附加来源按 as-of 取这根主帧应读的那一根；同一标的有多个序列的来源行不可信，按缺数处理。
		for _, name := range sortedNames(segments[m.Market].Sources) {
			sourceBoundary, err := resolved.Sources[name].Period(bar.BarEnd)
			if err != nil {
				return engine.Frame{}, err
			}
			rows := segments[m.Market].Sources[name]
			at := sourceBoundary.StorageStart.Unix()
			usable := make(map[string]frame.Row, len(rows.Bars[at]))
			for id, row := range rows.Bars[at] {
				if _, ambiguous := rows.Ambiguous[at][id]; !ambiguous {
					usable[id] = row
				}
			}
			frame.MergeSourceRowsWithSubject(frameRows, name, resolved.Sources[name].Subject, usable)
		}
	}
	return assembled, nil
}

func prepareBarAssembly(ctx context.Context, program *dsl.Program, resolved frame.Resolved, markets []Market, members frame.Membership, segments map[string]MarketSegment, bar period.PeriodBoundaries, state engine.State) (frame.Assembly, *engine.Decision, error) {
	key := bar.StorageStart.Unix()
	manyMarkets := len(markets) > 1
	var held map[string]map[string]struct{}
	heldLoaded := false
	isHeldIn := func(market, subjectID string) bool {
		if !heldLoaded {
			held = state.HeldMarkets()
			heldLoaded = true
		}
		_, ok := held[market][subjectID]
		return ok
	}

	listed := make(frame.AgeListed, len(markets))
	activeByMarket := make(map[string]map[string]frame.Subject, len(markets))
	hasSuspendedByMarket := make(map[string]bool, len(markets))
	universeSet := make(map[string]struct{})
	subjectSeen := make(map[string]struct{})
	var subjects []frame.Subject
	var nonSelectHeldSuspended []frame.Subject

	for _, m := range markets {
		rawSubjects := m.SubjectsForBar(bar.BarEnd)
		marketActive := make(map[string]frame.Subject, len(rawSubjects))
		marketListed := make(map[string]struct{}, len(rawSubjects))
		activeSlice := make([]frame.Subject, 0, len(rawSubjects))
		var heldSuspendedSlice []frame.Subject
		hasSuspended := false
		for _, subject := range rawSubjects {
			if subject.Suspended {
				if !isHeldIn(m.Market, subject.SubjectID) {
					// 停牌且未持有的一律排除出候选与在架集合，不依赖调用方把 Active 置为 false。
					continue
				}
				subject.Active = true
				marketActive[subject.SubjectID] = subject
				marketListed[subject.SubjectID] = struct{}{}
				activeSlice = append(activeSlice, subject)
				heldSuspendedSlice = append(heldSuspendedSlice, subject)
				hasSuspended = true
				continue
			}
			if subject.Active {
				marketActive[subject.SubjectID] = subject
				marketListed[subject.SubjectID] = struct{}{}
				activeSlice = append(activeSlice, subject)
			}
		}
		listed[m.Market] = marketListed
		activeByMarket[m.Market] = marketActive
		hasSuspendedByMarket[m.Market] = hasSuspended

		if resolved.Market.Select != dsl.MarketBoth && resolved.Market.Select != m.Market {
			// 非选币市场（如 select: spot, prefer: swap 下的 swap）中，若仅有该市场持仓且停牌，
			// 仍须把该停牌持仓纳入基础集合，避免双市场同时停牌时被引擎误按 not_expected 平仓。
			nonSelectHeldSuspended = append(nonSelectHeldSuspended, heldSuspendedSlice...)
			continue
		}
		for _, subject := range activeSlice {
			subjects = append(subjects, subject)
			subjectSeen[subject.SubjectID] = struct{}{}
		}
		for subjectID := range segments[m.Market].Rows.Bars[key] {
			if _, ok := marketActive[subjectID]; ok {
				universeSet[subjectID] = struct{}{}
			}
		}
		for _, subject := range heldSuspendedSlice {
			universeSet[subject.SubjectID] = struct{}{}
		}
	}
	for _, subject := range nonSelectHeldSuspended {
		if _, ok := subjectSeen[subject.SubjectID]; !ok {
			subjects = append(subjects, subject)
			subjectSeen[subject.SubjectID] = struct{}{}
		}
		universeSet[subject.SubjectID] = struct{}{}
	}

	universe := make([]string, 0, len(universeSet))
	for subjectID := range universeSet {
		universe = append(universe, subjectID)
	}
	sort.Strings(universe)
	if program.Strategy.HasPairs() && len(universe) > 0 {
		universe = nil // 配对策略按在架活跃名单取候选，本根缺行的标的不算下架（与实时一致）；整根没有数据时仍按没有数据跳过
	}
	sets, err := frame.BuildSets(ctx, members, program.Strategy, bar.BarEnd, subjects, universe)
	if err != nil {
		return frame.Assembly{}, nil, err
	}
	// 判定顺序与实时一致：当期的歧义 → 年龄探针 → 上一根的歧义。
	involved := sets.Instruments()
	for _, m := range markets {
		if detail := firstAmbiguous(involved, segments[m.Market].Rows.Ambiguous[key]); detail != "" {
			dec := SkippedDecision(state, frame.SkipAmbiguousSeries, marketDetail(m.Market, manyMarkets, detail))
			return frame.Assembly{}, &dec, nil
		}
	}
	probe := func(ctx context.Context, n int, ids []string) (map[string]map[string]struct{}, error) {
		passed := make(map[string]map[string]struct{}, len(markets))
		for _, m := range markets {
			inMarket := make([]string, 0, len(ids))
			for _, id := range ids {
				if _, ok := listed[m.Market][id]; ok {
					inMarket = append(inMarket, id)
				}
			}
			ages := segments[m.Market].Ages
			if ages == nil {
				return nil, &frame.SkipError{Reason: frame.SkipConfigError, Detail: "缺少年龄探针"}
			}
			got, err := ages.Probe(n, bar)(ctx, inMarket)
			if err != nil {
				return nil, err
			}
			passed[m.Market] = got
		}
		return passed, nil
	}
	allPassed, err := sets.ApplyAge(ctx, resolved, listed, probe)
	if err != nil {
		var skip *frame.SkipError
		if errors.As(err, &skip) {
			dec := SkippedDecision(state, skip.Reason, skip.Detail)
			return frame.Assembly{}, &dec, nil
		}
		return frame.Assembly{}, nil, err
	}
	// 按市场剔除行只按策略级 min_age_bars 判断（与实时一致）。
	agePassed := allPassed[resolved.MinAgeBars]
	if program.UsesPreviousBar {
		for _, m := range markets {
			if detail := firstAmbiguous(involved, segments[m.Market].Rows.Ambiguous[bar.PreviousStart.Unix()]); detail != "" {
				dec := SkippedDecision(state, frame.SkipAmbiguousSeries, "上一根："+marketDetail(m.Market, manyMarkets, detail))
				return frame.Assembly{}, &dec, nil
			}
		}
	}
	holdings, err := period.HoldingClocks(resolved.Calendar, resolved.Bar, program.Strategy, bar)
	if err != nil {
		dec := SkippedDecision(state, frame.SkipConfigError, err.Error())
		return frame.Assembly{}, &dec, nil
	}
	marketRows := make([]frame.MarketRows, 0, len(markets))
	var prevBar period.PeriodBoundaries
	var hasPrevBar bool
	if !bar.PreviousStart.IsZero() {
		if pb, err := period.FromStorageStart(resolved.Calendar, resolved.Bar, bar.PreviousStart); err == nil {
			prevBar, hasPrevBar = pb, true
		}
	}
	for _, m := range markets {
		var failed map[string]map[string]string
		if hasSuspendedByMarket[m.Market] {
			failed = frame.MarkSuspended(nil, program, activeByMarket[m.Market])
		}
		current := segments[m.Market].Rows.Bars[key]
		previous := segments[m.Market].Rows.Bars[bar.PreviousStart.Unix()]
		if m.SubjectsAt != nil {
			// 动态时点标的状态模式下，当期行只保留可交易标的（排除未上市、退市、停牌未持仓以及停牌持仓的前向填充脏行），
			// 停牌持仓通过 subjects/universeSet/listed 与 FailedSuspended 进入帧，与实时结构一致。
			current = filterTradableRows(current, activeByMarket[m.Market])
			if hasPrevBar && len(previous) > 0 {
				previous = filterTradableRowsAt(previous, m.SubjectsAt(prevBar.BarEnd))
			}
		}
		marketRows = append(marketRows, frame.MarketRows{
			Market:   m.Market,
			Current:  current,
			Previous: previous,
			Failed:   failed,
		})
	}
	return frame.Assembly{
		Program:      program,
		Boundary:     bar,
		Sets:         sets,
		Holdings:     holdings,
		Listed:       listed,
		MarketPassed: agePassed,
		Markets:      marketRows,
	}, nil, nil
}

// filterTradableRows 只保留在 active 集合中且非停牌的当期行（动态 SubjectsAt 模式防跨市场脏行与停牌前向填充脏行泄漏）。
func filterTradableRows(rows map[string]frame.Row, active map[string]frame.Subject) map[string]frame.Row {
	if len(rows) == 0 {
		return nil
	}
	out := make(map[string]frame.Row, min(len(rows), len(active)))
	for id, row := range rows {
		if s, ok := active[id]; ok && s.Active && !s.Suspended {
			out[id] = row
		}
	}
	return out
}

// filterTradableRowsAt 按给定时刻的标的清单过滤上一根行情行，仅保留 Active && !Suspended 的标的，
// 防止未上市或已退市标的在上一根残留的脏行通过 bars[-1] 泄漏进当期表达式。
func filterTradableRowsAt(rows map[string]frame.Row, subjects []frame.Subject) map[string]frame.Row {
	if len(rows) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(subjects))
	for _, s := range subjects {
		if s.Active && !s.Suspended && s.SubjectID != "" {
			allowed[s.SubjectID] = struct{}{}
		}
	}
	out := make(map[string]frame.Row, min(len(rows), len(allowed)))
	for id, row := range rows {
		if _, ok := allowed[id]; ok {
			out[id] = row
		}
	}
	return out
}

// dynamicMarketState 单次扫描使用了动态 SubjectsAt 的各市场在 barEnd 时刻的标的状态，
// 同步返回可交易集合（Active && !Suspended）与停牌持仓键集合（Suspended）；
// 全部市场均为静态 Subjects 时返回 (nil, nil)（零分配，完全保留线上回放行为）。
func dynamicMarketState(markets []Market, barEnd time.Time) (map[string]map[string]struct{}, map[string]bool) {
	var tradable map[string]map[string]struct{}
	var suspended map[string]bool
	for _, m := range markets {
		if m.SubjectsAt == nil {
			continue
		}
		if tradable == nil {
			tradable = make(map[string]map[string]struct{}, len(markets))
		}
		allowed := make(map[string]struct{})
		for _, subject := range m.SubjectsAt(barEnd) {
			if subject.SubjectID == "" {
				continue
			}
			if subject.Suspended {
				if suspended == nil {
					suspended = map[string]bool{}
				}
				suspended[engine.TargetKey(subject.SubjectID, m.Market)] = true
				continue
			}
			if subject.Active {
				allowed[subject.SubjectID] = struct{}{}
			}
		}
		tradable[m.Market] = allowed
	}
	return tradable, suspended
}

// filterValuesWithTradable 使用单次算好的 dynamicMarketState 可交易集合剔除非可交易标的（未上市、已退市或停牌），
// 避免每根为多列重复调用 SubjectsAt；tradable 为 nil 时零拷贝原样返回。
func filterValuesWithTradable(tradable map[string]map[string]struct{}, values map[string]float64) map[string]float64 {
	if tradable == nil || len(values) == 0 {
		return values
	}
	out := make(map[string]float64, len(values))
	for key, val := range values {
		id, market := engine.SplitTargetKey(key)
		allowed, dynamic := tradable[market]
		if !dynamic {
			out[key] = val
			continue
		}
		if _, ok := allowed[id]; ok {
			out[key] = val
		}
	}
	return out
}

// BarColumn 是一根 bar 上各（标的，市场）的指定正数值列（如 close、open、adj_factor、limit_pct）：
// 按各市场原始行取，不受选币池构造的去重影响；同一标的同一周期有多个序列时按缺值处理。
func BarColumn(markets []Market, segments map[string]MarketSegment, key int64, column string) map[string]float64 {
	values := make(map[string]float64)
	for _, m := range markets {
		rows := segments[m.Market].Rows
		for subjectID, row := range rows.Bars[key] {
			if _, ambiguous := rows.Ambiguous[key][subjectID]; ambiguous {
				continue
			}
			if val, ok := row.Values[column]; ok && val > 0 && !math.IsNaN(val) && !math.IsInf(val, 0) {
				values[engine.TargetKey(subjectID, m.Market)] = val
			}
		}
	}
	return values
}

// BarPrices 是一根 bar 上各（标的，市场）的收盘价。
func BarPrices(markets []Market, segments map[string]MarketSegment, key int64) map[string]float64 {
	return BarColumn(markets, segments, key, "close")
}

// BarAmounts 是一根 bar 上各（标的，市场）的计价币成交额，用于核算低分位资金容量：
// 股票优先读 amount（存在且 >= 0 直接采纳，含显式 0 成交额）再回退 quote_volume；现货/永续优先读 quote_volume 再回退 amount。
// 缺值、歧义或非法负数不写入结果映射，供 BarCapacitySample 识别缺成交额并跳过整期（避免高估容量）。
func BarAmounts(markets []Market, segments map[string]MarketSegment, key int64) map[string]float64 {
	var values map[string]float64
	for _, m := range markets {
		primary, fallback := "quote_volume", "amount"
		if m.Market == dsl.MarketEquity {
			primary, fallback = "amount", "quote_volume"
		}
		rows := segments[m.Market].Rows
		for subjectID, row := range rows.Bars[key] {
			if _, ambiguous := rows.Ambiguous[key][subjectID]; ambiguous {
				continue
			}
			amt, ok := row.Values[primary]
			if !ok || math.IsNaN(amt) || math.IsInf(amt, 0) || amt < 0 {
				amt, ok = row.Values[fallback]
			}
			if ok && !math.IsNaN(amt) && !math.IsInf(amt, 0) && amt >= 0 {
				if values == nil {
					values = make(map[string]float64)
				}
				values[engine.TargetKey(subjectID, m.Market)] = amt
			}
		}
	}
	return values
}

// BarFunding 是一根 bar 上各永续（标的，市场）本根累计的资金费率：column 为空时返回 nil（不计资金费），否则返回非 nil 的映射，
// 只含有有效值的键；同一标的有多个序列时按缺值处理（与 BarPrices 一致）。
func BarFunding(markets []Market, segments map[string]MarketSegment, key int64, column string) map[string]float64 {
	if column == "" {
		return nil
	}
	funding := make(map[string]float64)
	for _, m := range markets {
		if m.Market != dsl.MarketSwap {
			continue
		}
		rows := segments[m.Market].Rows
		for subjectID, row := range rows.Bars[key] {
			if _, ambiguous := rows.Ambiguous[key][subjectID]; ambiguous {
				continue
			}
			if rate, ok := row.Values[column]; ok && !math.IsNaN(rate) && !math.IsInf(rate, 0) {
				funding[engine.TargetKey(subjectID, m.Market)] = rate
			}
		}
	}
	return funding
}

// MainColumns 返回某个市场主帧求值需要读取的列（close、当期列、bars[-1] 列，以及用到 params() 时的 __params 列）。
func MainColumns(program *dsl.Program, market string) []string {
	columns := append(append([]string{"close"}, program.ColumnsFor(market)...), program.PreviousColumns...)
	if len(program.ParamRefs) > 0 {
		columns = append(columns, factorname.ParamsColumn)
	}
	return UniqueStrings(columns)
}

// UsesTags 报告策略或其规则是否引用了标签过滤。
func UsesTags(strategy dsl.Strategy) bool {
	if len(strategy.Universe.Tags) > 0 || len(strategy.Universe.ExcludeTags) > 0 {
		return true
	}
	for _, rule := range strategy.Rules {
		if rule.Universe != nil && len(rule.Universe.Tags)+len(rule.Universe.ExcludeTags) > 0 {
			return true
		}
	}
	return false
}

// SkippedDecision 构造一个跳过的决策：没有目标，规则状态沿用前序。
func SkippedDecision(state engine.State, reason, detail string) engine.Decision {
	return engine.Decision{Status: engine.StatusSkipped, SkipReason: reason, State: state, Summary: engine.Summary{Notes: []string{detail}}}
}

func marketDetail(market string, manyMarkets bool, detail string) string {
	if !manyMarkets {
		return detail
	}
	return market + " 市场：" + detail
}

func firstAmbiguous(involved []string, ambiguous map[string]string) string {
	for _, id := range involved {
		if detail, ok := ambiguous[id]; ok {
			return detail
		}
	}
	return ""
}

func sortedNames[V any](values map[string]V) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// UniqueStrings 返回去重、去空并按字典序排列的字符串切片。
func UniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok || value == "" {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
