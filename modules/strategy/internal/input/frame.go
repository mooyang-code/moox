package input

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
	"github.com/mooyang-code/moox/modules/strategy/internal/readiness"
	"github.com/mooyang-code/moox/packages/factorname"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// Loader 为一个启用实例装配一期输入。
type Loader struct {
	Client upstream.Client
	// Meta 是进程级标的元数据缓存；为空时每个事件使用新的缓存。
	Meta *MetaCache
}

// Bar 是一期的输入参数。
type Bar struct {
	BarStart time.Time
	// EventUniverse 是各市场 View 就绪事件里的标的名单（市场 → 名单）。没有某个市场的条目（含整个为 nil，如试算）表示没有事件名单，
	// 该市场的基础集合取数据集全部活跃标的；有条目（含空列表）以名单为准。
	EventUniverse map[string][]string
	// Readiness 是各市场 View 的就绪结论（市场 → 结论）。
	Readiness map[string]readiness.Result
	// Unavailable 是本期整体不可用的市场（市场 → 原因）：那个市场的因子本期被跳过，不读它的行，它的标的记缺失原因“市场不可用”，
	// 已持仓的标的冻结。
	Unavailable map[string]string
	// Held 是上期在各市场持有非零目标（多空都算）的标的（市场 → 标的）：判断一个市场的因子失败比例时，持仓豁免年龄剔除
	// （与单市场守门、选币池构造一致：年龄剔除只拦新进入的标的）。没有上期状态（试算）时为空。
	Held map[string]map[string]struct{}
	// SourceDown 是本期不读的附加来源任务（dsl.TaskKey(来源名, 市场) → 原因）：汇合 bar 上来源在这个市场的因子被整体跳过，
	// 它在这个市场的列按缺数处理，另一个市场照常读。
	SourceDown map[string]string
}

// Loaded 是装配完成的一期输入。
type Loaded struct {
	Frame    engine.Frame
	Sets     Sets
	Boundary period.PeriodBoundaries
	// Steps 是读取各步骤的耗时（按发生顺序），用来定位一期读取时间花在哪。
	Steps []Step
	// SourceRevisions 是本期读附加来源时各来源 View 的修订号（View → 修订号），写进本期的输入记录；没有来源时为空。
	SourceRevisions map[string]uint64
}

// hasRows 报告任一市场本期有行。
func (l Loaded) hasRows() bool {
	for _, market := range l.Frame.Markets {
		if len(market.Rows) > 0 {
			return true
		}
	}
	return false
}

// Step 是一个读取步骤及其耗时。
type Step struct {
	Name string
	Took time.Duration
}

// marketLoad 是 LoadBar 读取一个市场的中间结果。
type marketLoad struct {
	market string
	view   upstream.ViewInfo
	// active 是该市场的活跃标的（含停牌持仓）；universe 是本期该市场的基础集合（事件名单 ∩ 活跃标的，再加上停牌持仓）。
	active   map[string]upstream.Subject
	universe map[string]upstream.Subject
	// unavailable 非空表示该市场本期整体不可用（不读行）。
	unavailable string
	revision    uint64
	current     map[string]upstream.Row
	previous    map[string]upstream.Row
}

// LoadBar 读取绑定 View 的一期数据并装配引擎帧：读取（readBar：集合划分 → 当期行与可选的上一根 → 市场可用性 → 年龄判定）
// → 失败证据 → 装配（AssembleFrame，与回放共用）→ 附加来源。绑定了多个 View 时每个市场读一份，引擎帧按市场分别带行，
// 选币池构造与定市场在引擎里完成（见 engine.Evaluate）。
// 索引或修订号变化返回 ErrStale；配置性问题返回 *SkipError；其余错误视为基础设施错误。
func (l Loader) LoadBar(ctx context.Context, spaceID string, resolved Resolved, program *dsl.Program, bar Bar) (Loaded, error) {
	read, err := l.readBar(ctx, spaceID, resolved, program, bar)
	if err != nil {
		return Loaded{}, err
	}
	holdings, err := period.HoldingClocks(resolved.Calendar, resolved.Bar, program.Strategy, read.boundary)
	if err != nil {
		return Loaded{}, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: err.Error()}
	}
	markets := make([]MarketRows, 0, len(read.loads))
	unavailable := make(map[string]string, len(read.loads))
	for _, load := range read.loads {
		var failed map[string]map[string]string
		if load.unavailable != "" {
			failed = marketUnavailable(program, load.universe, bar.Held[load.market])
		} else {
			failed = failedColumns(resolved, program, bar.Readiness[load.market])
		}
		markSuspended(failed, program, load.universe)
		markets = append(markets, MarketRows{Market: load.market, Current: load.current, Previous: load.previous, Failed: failed})
		unavailable[load.market] = load.unavailable
	}
	frame := AssembleFrame(Assembly{Program: program, Boundary: read.boundary, Sets: read.sets, Holdings: holdings, Listed: read.listed, MarketPassed: read.marketPassed, Markets: markets})
	steps := read.steps
	began := time.Now()
	revisions, err := l.mergeSources(ctx, spaceID, resolved, program, read.boundary.BarEnd, bar.SourceDown, &frame, unavailable)
	if err != nil {
		return Loaded{}, err
	}
	if resolved.HasSources() {
		steps = append(steps, Step{Name: "附加来源", Took: time.Since(began)})
	}
	return Loaded{Frame: frame, Sets: read.sets, Boundary: read.boundary, Steps: steps, SourceRevisions: revisions}, nil
}

// barRead 是 readBar 读出的一期：各市场的行与可用性、集合划分、年龄判定结果。
type barRead struct {
	boundary     period.PeriodBoundaries
	loads        []*marketLoad
	sets         Sets
	listed       AgeListed
	marketPassed map[string]map[string]struct{}
	steps        []Step
}

// readBar 是 LoadBar 的读取部分：集合划分 → 当期行（以及可选的上一根）→ 多市场时判市场整体失败 → 年龄探针。
// 每个市场一个任务、一个结果 View。
func (l Loader) readBar(ctx context.Context, spaceID string, resolved Resolved, program *dsl.Program, bar Bar) (barRead, error) {
	if l.Client == nil || program == nil {
		return barRead{}, fmt.Errorf("输入装配缺少客户端或程序")
	}
	boundary, err := period.FromStorageStart(resolved.Calendar, resolved.Bar, bar.BarStart)
	if err != nil {
		return barRead{}, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: err.Error()}
	}
	// 汇合给出的不可用市场（因子被整体跳过）先判一次：选币市场或全部市场不可用时本期没有候选池，整期跳过。
	// 放在发出任何下游请求之前：这一期什么都不用读，Storage 抖动也不该把它变成重试失败。
	if err := NoUsableMarket(resolved, bar.Unavailable); err != nil {
		return barRead{}, err
	}
	var steps []Step
	mark := func(name string, began time.Time) { steps = append(steps, Step{Name: name, Took: time.Since(began)}) }
	// 一个市场一个任务、一个结果 View；本期不可用的市场不读它的 View。
	markets := resolved.Markets()
	keyDown := func(market string) bool { return bar.Unavailable[market] != "" }
	// 标的修订号与 View 彼此独立：并行读取，View 校验之后再等修订号结果。数据集取启用时固化的绑定，
	// 与 View 实际的数据集不一致时下面的校验会先报配置变化。
	revalidator, canRevalidate := l.Client.(interface {
		Revalidate(ctx context.Context, spaceID, datasetID string) error
	})
	revalidated := make(map[string]chan error, len(markets))
	if canRevalidate {
		for _, key := range markets {
			if keyDown(key) {
				continue
			}
			done := make(chan error, 1)
			revalidated[key] = done
			go func(datasetID string) { done <- revalidator.Revalidate(ctx, spaceID, datasetID) }(resolved.Tasks[key].DatasetID)
		}
	}
	views := make(map[string]upstream.ViewInfo, len(markets))
	for _, key := range markets {
		task := resolved.Tasks[key]
		if keyDown(key) {
			views[key] = upstream.ViewInfo{DatasetID: task.DatasetID, Frequency: resolved.Bar}
			continue
		}
		began := time.Now()
		view, err := l.Client.GetView(ctx, spaceID, task.DatasetID)
		mark("View", began)
		if err != nil {
			return barRead{}, err
		}
		if view.Status != "" && view.Status != "active" {
			return barRead{}, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("View %s 的状态是 %s，不再提供数据，请重新绑定实例", task.DatasetID, view.Status)}
		}
		if view.ActiveIndexID == "" {
			return barRead{}, fmt.Errorf("View %s 没有活动索引", task.DatasetID)
		}
		if !sameBar(view.Frequency, resolved.Bar) {
			return barRead{}, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("View %s 的周期已变化（%s → %s），请重新启用实例", task.DatasetID, resolved.Bar, view.Frequency)}
		}
		if missing := MissingColumns(view, program, key, resolved.LongestAge()); len(missing) > 0 {
			return barRead{}, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("列 %s 已不存在于 View %s，请重新启用实例", strings.Join(missing, "、"), task.DatasetID)}
		}
		views[key] = view
	}
	loads := make([]*marketLoad, 0, len(markets))
	for _, market := range markets {
		loads = append(loads, &marketLoad{market: market, view: views[market], unavailable: bar.Unavailable[market]})
	}
	// 标的元数据缓存按 Storage 的标的修订号校验；必须先于标的绑定、标签与标签成员的读取。
	for _, key := range markets {
		if done, ok := revalidated[key]; ok {
			began := time.Now()
			err := <-done
			mark("修订号等待", began)
			if err != nil {
				return barRead{}, err
			}
		}
	}
	began := time.Now()
	// 标签只在启用时校验过：运行期被删除时成员列表为空，exclude_tags 悄悄失效、按标签选池变空，必须报出来。
	for _, tag := range referencedTags(program.Strategy) {
		if _, err := l.Client.GetTag(ctx, spaceID, tag); err != nil {
			if errors.Is(err, upstream.ErrTagNotFound) {
				return barRead{}, &upstream.SkipError{Reason: upstream.SkipConfigError, Detail: fmt.Sprintf("DSL 引用的标签 %s 已不存在，请修改策略后重新启用实例", tag)}
			}
			return barRead{}, err
		}
	}
	mark("标签", began)
	// 年龄探针需要覆盖统计；事件路径只读 Storage 缓存的统计，不触发全量统计，未知时由探针的确认查询兜底。
	// 覆盖统计只在探针前用到：与标的、集合和行读取并行，探针前再取结果。一个 View 只读一次。
	covered := make(map[string]chan struct {
		view upstream.ViewInfo
		err  error
	})
	if resolved.LongestAge() > 0 {
		for _, key := range markets {
			if keyDown(key) {
				continue
			}
			done := make(chan struct {
				view upstream.ViewInfo
				err  error
			}, 1)
			covered[key] = done
			go func(view upstream.ViewInfo) {
				withCoverage, err := WithCoverage(ctx, l.Client, spaceID, view, false)
				done <- struct {
					view upstream.ViewInfo
					err  error
				}{withCoverage, err}
			}(views[key])
		}
	}
	began = time.Now()
	var mergedActive []upstream.Subject
	var mergedUniverse []string
	hasEventUniverse := false
	for _, load := range loads {
		subjects, err := l.Client.ListDatasetSubjects(ctx, spaceID, load.view.DatasetID)
		if err != nil {
			return barRead{}, err
		}
		// 停牌持仓：上期在这个市场持有、这个市场只是停牌的标的当作活跃标的（Active 置为 true，否则集合划分会滤掉它），
		// 下面再绕过事件名单放进基础集合，由引擎按 suspended_hold 保持持仓。没持有的照旧不进。
		listed := make([]upstream.Subject, 0, len(subjects))
		load.active = make(map[string]upstream.Subject, len(subjects))
		for _, subject := range subjects {
			if _, held := bar.Held[load.market][subject.SubjectID]; subject.Suspended && held {
				subject.Active = true
			}
			if subject.Active {
				load.active[subject.SubjectID] = subject
			}
			listed = append(listed, subject)
		}
		// 配对策略不按事件名单收窄：判断的是“在不在架”，标的偶尔缺一根时不能当成下架而平仓。
		load.universe = make(map[string]upstream.Subject, len(load.active))
		if names, ok := bar.EventUniverse[load.market]; ok && names != nil && !program.Strategy.HasPairs() {
			hasEventUniverse = hasEventUniverse || resolved.Market.Select == dsl.MarketBoth || resolved.Market.Select == load.market
			for _, id := range names {
				if subject, ok := load.active[id]; ok {
					load.universe[id] = subject
				}
			}
		} else {
			for id, subject := range load.active {
				load.universe[id] = subject
			}
		}
		for id, subject := range load.active {
			if subject.Suspended {
				load.universe[id] = subject // 停牌后不再产出行，事件名单里没有它
			}
		}
		// 基础集合只由选币市场构成：select 为单个市场时，另一个市场只提供可用标记（决定下单市场），它独有的标的不进入集合。
		if resolved.Market.Select != dsl.MarketBoth && resolved.Market.Select != load.market {
			continue
		}
		mergedActive = append(mergedActive, listed...)
		for id := range load.universe {
			mergedUniverse = append(mergedUniverse, id)
		}
	}
	mark("标的", began)
	var eventUniverse []string
	if hasEventUniverse {
		eventUniverse = uniqueSorted(mergedUniverse)
		if eventUniverse == nil {
			eventUniverse = []string{}
		}
	}
	members := func(ctx context.Context, tagID string) ([]string, error) {
		tagMembers, err := l.Client.ListTagMembers(ctx, spaceID, tagID)
		return upstream.MemberIDs(tagMembers), err
	}
	began = time.Now()
	sets, err := BuildSets(ctx, members, program.Strategy, mergedActive, eventUniverse)
	mark("集合", began)
	if err != nil {
		return barRead{}, err
	}
	if program.Strategy.HasPairs() {
		sets.Notes = nil // 配对策略是有意不用事件名单，不是事件没带
	}
	instruments := sets.Instruments()
	columnsOf := func(market string) []string {
		columns := append(append([]string(nil), program.ColumnsFor(market)...), program.PreviousColumns...)
		if len(program.ParamRefs) > 0 {
			columns = append(columns, factorname.ParamsColumn)
		}
		return uniqueSorted(columns)
	}
	// 上一根与当期合并成一次范围读取：相邻两根之间没有别的根，少一次往返，也保证两根取自同一修订号。
	start := boundary.StorageStart
	if program.UsesPreviousBar && !boundary.PreviousStart.IsZero() {
		start = boundary.PreviousStart
	}
	for _, load := range loads {
		if load.unavailable != "" {
			continue
		}
		selected := make([]upstream.Subject, 0, len(instruments))
		for _, id := range instruments {
			if subject, ok := load.universe[id]; ok {
				selected = append(selected, subject)
			}
		}
		query := upstream.Query{DatasetID: load.view.DatasetID, Frequency: load.view.Frequency, Subjects: selected, Start: start, End: boundary.StorageStart.Add(time.Nanosecond), Columns: columnsOf(load.market), ExpectedIndexID: load.view.ActiveIndexID}
		began = time.Now()
		rangeRows, revision, err := l.Client.QueryRows(ctx, spaceID, query)
		mark("当期与上一根行", began)
		if err != nil {
			return barRead{}, err
		}
		var currentRows, previousRows []upstream.Row
		for _, row := range rangeRows {
			switch {
			case row.DataTime.Equal(boundary.StorageStart):
				currentRows = append(currentRows, row)
			case !boundary.PreviousStart.IsZero() && row.DataTime.Equal(boundary.PreviousStart):
				previousRows = append(previousRows, row)
			}
		}
		if load.current, err = groupRows(currentRows); err != nil {
			return barRead{}, err
		}
		load.revision = revision
		if len(previousRows) > 0 {
			if load.previous, err = groupRows(previousRows); err != nil {
				return barRead{}, err
			}
		}
	}
	ready := make(map[string]readiness.Result, len(loads))
	for _, load := range loads {
		ready[load.market] = bar.Readiness[load.market]
	}
	// 多个市场时，某个因子在一个市场本期的标的上全部失败（例如时序因子在永续整体晚到），与这个市场的因子被整体跳过没有区别：按这个市场
	// 不可用处理，已持仓的冻结。否则逐币的 factor_failed 不冻结，缺数比例又被另一个市场的行摊薄，持有的永续会被卖成现货。
	// 放在读完行之后、年龄探针之前（整体失败的市场不做探针）：只统计本次实际读行的标的（instruments ∩ 这个市场的基础集合：策略池被收窄、
	// 排除名单里的标的没读行，它们的失败不能算进来），并且只看有行（失败序列写的是 NULL 行）或在失败名单里的标的，因子没有期望的序列
	// （没有行也不在失败名单里）不参与。单市场策略保持原来的缺数处理。
	if len(loads) > 1 {
		for _, load := range loads {
			if load.unavailable == "" {
				if detail := wholeMarketFailure(load, ready[load.market], instruments, nil, quant.Decimal{}, false); detail != "" {
					markUnavailable(load, detail)
				}
			}
		}
		if err := skipWhenSelectionUnavailable(resolved, loads); err != nil {
			return barRead{}, err
		}
	}
	for _, load := range loads {
		if done, ok := covered[load.market]; ok {
			began = time.Now()
			result := <-done
			mark("覆盖统计等待", began)
			if result.err != nil {
				return barRead{}, result.err
			}
			load.view = result.view
		}
	}
	began = time.Now()
	// 每个需要的 N 在各市场各判定一次；规则按自己的上下限与 age_markets 取剔除集合（见 age.go）。
	// 每个绑定市场本期列出的标的（含本期不可用的市场）：age_markets: all 与 max_age_bars 的保守口径要用。
	listed := make(AgeListed, len(loads))
	for _, load := range loads {
		ids := make(map[string]struct{}, len(load.universe))
		for id := range load.universe {
			ids[id] = struct{}{}
		}
		listed[load.market] = ids
	}
	agePassed, err := sets.ApplyAge(ctx, resolved, listed, func(ctx context.Context, n int, ids []string) (map[string]map[string]struct{}, error) {
		passed := make(map[string]map[string]struct{}, len(loads))
		for _, load := range loads {
			if load.unavailable != "" {
				continue
			}
			var inMarket []string
			for _, id := range ids {
				if _, ok := load.universe[id]; ok {
					inMarket = append(inMarket, id)
				}
			}
			probe := NewAgeProbe(l.Client, spaceID, resolved, n, load.view, load.market, load.active, bar.BarStart, load.revision, l.Meta)
			got, err := probe(ctx, inMarket)
			if err != nil {
				return nil, err
			}
			passed[load.market] = got
		}
		return passed, nil
	})
	mark("年龄探针", began)
	if err != nil {
		return barRead{}, err
	}
	// 按市场剔除行只按策略级 min_age_bars 判断；规则级的年龄字段只影响这条规则自己的年龄剔除集合。
	marketPassed := agePassed[resolved.MinAgeBars]
	// 失败的标的占比超过 max_missing 也按这个市场不可用处理：多市场策略里，逐币的 factor_failed 不冻结，没持仓的币又会退回另一个市场的行，
	// 缺数分母被摊薄，持有的永续照样被卖。分母与单市场守门尽量一致：只统计本次读行的标的，并扣掉在这个市场年龄不够的（年龄剔除的标的不算缺数），
	// 但上期在这个市场持仓的豁免（年龄剔除只拦新进入的标的）。配对策略不按占比判断：两条腿的市场固定，不会退回另一个市场的行，
	// 几对里有一对的因子持续失败时，不能把其余配对一起冻住。判为不可用的市场清掉已读的行和年龄剔除记录，规则级的年龄剔除集合也按剩下的市场重算。
	if len(loads) > 1 {
		cleared := false
		for _, load := range loads {
			if load.unavailable != "" {
				continue
			}
			passed, probed := marketPassed[load.market]
			include := func(id string) bool {
				if !probed {
					return true
				}
				if _, ok := passed[id]; ok {
					return true
				}
				_, held := bar.Held[load.market][id]
				return held
			}
			if detail := wholeMarketFailure(load, ready[load.market], instruments, include, program.Strategy.Portfolio.MaxMissing, !program.Strategy.HasPairs()); detail != "" {
				markUnavailable(load, detail)
				for _, byMarket := range agePassed {
					if _, probed := byMarket[load.market]; probed {
						delete(byMarket, load.market)
						cleared = true
					}
				}
			}
		}
		if cleared {
			// 不可用市场的探针结果不再作数：只在它那里通过年龄的标的，规则级也按年龄剔除记（与因子被跳过、全部失败而没做探针的市场口径一致）。
			sets.ApplyAgePassed(resolved, listed, agePassed)
		}
		if err := skipWhenSelectionUnavailable(resolved, loads); err != nil {
			return barRead{}, err
		}
	}
	return barRead{boundary: boundary, loads: loads, sets: sets, listed: listed, marketPassed: marketPassed, steps: steps}, nil
}

// markUnavailable 把一个市场记为本期不可用，并清掉已读的行：必须清，不清的话没持仓的标的会取到不可用市场的行，
// 在引擎里记成 market_unavailable 缺数，而不是退回另一个市场的行。
func markUnavailable(load *marketLoad, detail string) {
	load.unavailable, load.current, load.previous = detail, nil, nil
}

// wholeMarketFailure 判断一个市场本期是否整体失败：某个因子成员在这个市场里失败的标的每个都失败（ratioCheck 为假），或占比严格大于 max_missing
// （ratioCheck 为真，含全部失败）。只统计 instruments 里属于这个市场基础集合、并且有行或在失败名单里的标的（include 非空时还要满足它）；
// 每个因子成员各自统计，只看它自己的失败名单。返回说明，空串表示不是整体失败。
func wholeMarketFailure(load *marketLoad, result readiness.Result, instruments []string, include func(id string) bool, maxMissing quant.Decimal, ratioCheck bool) string {
	for _, factorID := range sortedKeys(result.FailedByFactor) {
		failed := make(map[string]struct{}, len(result.FailedByFactor[factorID]))
		for _, id := range result.FailedByFactor[factorID] {
			failed[id] = struct{}{}
		}
		relevant, failedCount := 0, 0
		for _, id := range instruments {
			if _, ok := load.universe[id]; !ok {
				continue // 没有为这个市场读行的标的
			}
			if include != nil && !include(id) {
				continue
			}
			_, isFailed := failed[id]
			_, hasRow := load.current[id]
			if !isFailed && !hasRow {
				continue // 因子没有期望这条序列
			}
			relevant++
			if isFailed {
				failedCount++
			}
		}
		if relevant == 0 || failedCount == 0 {
			continue
		}
		if failedCount == relevant {
			return fmt.Sprintf("成员 %s 在%s市场本期读取的标的全部失败（%d 个），按这个市场不可用处理", factorID, load.market, failedCount)
		}
		if !ratioCheck {
			continue
		}
		ratio := quant.Must(fmt.Sprint(failedCount)).Div(quant.Must(fmt.Sprint(relevant)))
		if ratio.Cmp(maxMissing) > 0 {
			return fmt.Sprintf("成员 %s 在%s市场本期失败的标的占 %d/%d，超过缺数上限 %s，按这个市场不可用处理", factorID, load.market, failedCount, relevant, maxMissing.String())
		}
	}
	return ""
}

// NoUsableMarket 是“本期没有可用的市场”这条规则唯一的实现（SG2）：unavailable 是本期整体不可用的市场（市场 → 说明）。
// 选币市场不可用（没有候选池）、或全部市场都不可用时返回 market_failed 的跳过；只有下单市场不可用时返回 nil（选币照常）。
// 单市场策略的唯一市场就是选币市场：因子被整体跳过时本期没有候选池，不能让它走“预期标的全部缺数”的 too_many_missing。
// 说明按市场顺序列出各自的原因（因子被跳过，或失败比例超限）。
func NoUsableMarket(resolved Resolved, unavailable map[string]string) error {
	markets := resolved.Markets()
	details := make([]string, 0, len(markets))
	selectDown := false
	for _, market := range markets {
		detail := unavailable[market]
		if detail == "" {
			continue
		}
		details = append(details, fmt.Sprintf("%s市场：%s", market, detail))
		if selectMarket := resolved.Market.Select; selectMarket != dsl.MarketBoth && market == selectMarket {
			selectDown = true
		}
	}
	if selectDown || (len(details) > 0 && len(details) == len(markets)) {
		return &upstream.SkipError{Reason: upstream.SkipMarketFailed, Detail: strings.Join(details, "；")}
	}
	return nil
}

// skipWhenSelectionUnavailable 按本期各市场的不可用状态判断要不要整期跳过（规则见 NoUsableMarket）：
// 汇合给出的不可用市场在 readBar 开头就判过（不读它的行），这里是读完行、判出市场整体失败之后再判一次。
func skipWhenSelectionUnavailable(resolved Resolved, loads []*marketLoad) error {
	unavailable := make(map[string]string, len(loads))
	for _, load := range loads {
		if load.unavailable != "" {
			unavailable[load.market] = load.unavailable
		}
	}
	return NoUsableMarket(resolved, unavailable)
}

// marketUnavailable 构造整个市场本期不可用的失败证据：该市场基础集合里每个标的、以及上期在这个市场持仓的标的（held），在每个引用列上都记
// market_unavailable。持仓要单独补上：它可能已不在这个市场本期的基础集合里（例如永续标签刚移除了它），没有证据时引擎会借用另一个市场的行
// 重新排名（永续空头用现货的因子值），而不是冻结。
func marketUnavailable(program *dsl.Program, universe map[string]upstream.Subject, held map[string]struct{}) map[string]map[string]string {
	failed := make(map[string]map[string]string)
	for _, column := range uniqueSorted(append(append([]string(nil), program.Columns...), program.PreviousColumns...)) {
		failed[column] = make(map[string]string, len(universe)+len(held))
		for id := range universe {
			failed[column][id] = engine.FailedMarket
		}
		for id := range held {
			failed[column][id] = engine.FailedMarket
		}
	}
	return failed
}

// markSuspended 给基础集合里的停牌持仓（Subject.Suspended，只有已持有的才会进基础集合）在每个引用列上记 FailedSuspended，引擎据此冻结。
// 必须覆盖写：停牌当天它可能已在因子或 K 线的失败名单里（留着 factor_failed 会按缺数清掉），市场不可用时也已记成 FailedMarket
// （留着会按 market_hold 延后批次重建、计入守门缺数）。
func markSuspended(failed map[string]map[string]string, program *dsl.Program, universe map[string]upstream.Subject) {
	for id, subject := range universe {
		if !subject.Suspended {
			continue
		}
		for _, column := range uniqueSorted(append(append([]string(nil), program.Columns...), program.PreviousColumns...)) {
			if failed[column] == nil {
				failed[column] = make(map[string]string)
			}
			failed[column][id] = engine.FailedSuspended
		}
	}
}

// MissingColumns 返回策略在这个市场需要、但 View 已不提供的列：当期列、bars[-1] 列，以及 min_age_bars 探针读取的 close。
func MissingColumns(view upstream.ViewInfo, program *dsl.Program, market string, minAgeBars int) []string {
	available := make(map[string]struct{}, len(view.Columns))
	for _, column := range view.Columns {
		available[column.Name] = struct{}{}
	}
	required := append(append([]string(nil), program.ColumnsFor(market)...), program.PreviousColumns...)
	if minAgeBars > 0 {
		required = append(required, ageProbeColumn)
	}
	if len(program.ParamRefs) > 0 {
		required = append(required, factorname.ParamsColumn)
	}
	var missing []string
	for _, column := range uniqueSorted(required) {
		if _, ok := available[column]; !ok {
			missing = append(missing, column)
		}
	}
	return missing
}

// groupRows 按标的归并行；同一标的出现多个序列标签视为配置错误。
func groupRows(rows []upstream.Row) (map[string]upstream.Row, error) {
	grouped := make(map[string]upstream.Row, len(rows))
	tags := make(map[string]string, len(rows))
	for _, row := range rows {
		if row.SubjectID == "" {
			continue
		}
		if tag, seen := tags[row.SubjectID]; seen && tag != row.SeriesTag {
			return nil, &upstream.SkipError{Reason: upstream.SkipAmbiguousSeries, Detail: fmt.Sprintf("标的 %s 在同一周期有多个序列（%s、%s）", row.SubjectID, tag, row.SeriesTag)}
		}
		tags[row.SubjectID] = row.SeriesTag
		grouped[row.SubjectID] = row
	}
	return grouped, nil
}

// failedColumns 把就绪判定的失败标的映射到列：因子失败 → 该因子产出的被引用列（factor_failed）；
// View 级失败（K 线 View 声明的失败标的）→ 全部引用列（source_failed）。
func failedColumns(resolved Resolved, program *dsl.Program, result readiness.Result) map[string]map[string]string {
	failed := make(map[string]map[string]string)
	add := func(column, subject, reason string) {
		if failed[column] == nil {
			failed[column] = make(map[string]string)
		}
		if _, exists := failed[column][subject]; !exists {
			failed[column][subject] = reason
		}
	}
	for factorID, subjects := range result.FailedByFactor {
		for _, column := range resolved.ColumnsOfFactor(factorID) {
			for _, subject := range subjects {
				add(column, subject, engine.FailedFactor)
			}
		}
	}
	if len(result.FailedSubjects) > 0 {
		all := uniqueSorted(append(append([]string(nil), program.Columns...), program.PreviousColumns...))
		for _, column := range all {
			for _, subject := range result.FailedSubjects {
				add(column, subject, engine.FailedSource)
			}
		}
	}
	return failed
}
