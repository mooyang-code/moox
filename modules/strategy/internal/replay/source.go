package replay

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/sim"
)

// viewMarket 是 View 来源里的一个市场：内嵌纯内存市场信息，配这个市场结果 View 的行读取器、年龄判定用的历史读取器与各附加来源的行读取器。
type viewMarket struct {
	sim.Market
	task    store.ReplayTask
	rows    *input.RangeLoader
	history *input.RangeLoader
	// passed 是整次回放内已通过年龄判定的标的（按判定根数 N 分开），各段共用（与实时一致：通过后不再因窗口缺口被重新剔除）。
	passed map[int]map[string]struct{}
	// sources 是各附加来源的行读取器（来源名 → 读取器）：每段按 as-of 读来源应读的那几根，并进主帧的行。
	sources map[string]*input.RangeLoader
	// seedPrev 为真时首次 Load 对该市场多读 segment[0].PreviousStart 一根，用于给首根 bar 预热前一交易日收盘价与复权因子（涨跌停校验）。
	seedPrev bool
}

func newViewMarket(market sim.Market, task store.ReplayTask, rows, history *input.RangeLoader) *viewMarket {
	return &viewMarket{Market: market, task: task, rows: rows, history: history, passed: make(map[int]map[string]struct{})}
}

// viewSource 是读 View 的输入来源（实现 sim.BarSource）：按段读取各市场回放的行与年龄判定所需的历史，跟随活动索引换代。
type viewSource struct {
	runner   *Runner
	job      store.Replay
	resolved input.Resolved
	program  *dsl.Program
	markets  []*viewMarket
	acc      *sim.Accumulator
	abort    func(context.Context) error
	switches int
	end      time.Time
	group    *readerGroup
}

// newViewSource 构造单策略回放的 View 来源：每个市场一个行读取器与一个年龄判定的历史读取器，加上附加来源的读取器。
// 按回放模式与 View 实际列自动补读 open（next_open 模式）、adj_factor（除权除息）、limit_pct（涨跌停）、amount/quote_volume（资金容量）及永续资金费列。
func (r *Runner) newViewSource(ctx context.Context, job store.Replay, resolved input.Resolved, program *dsl.Program, views map[string]upstream.ViewInfo,
	markets []sim.Market, end time.Time, acc *sim.Accumulator, abort func(context.Context) error) (*viewSource, error) {
	columnsOf := func(market string) []string {
		columns := sim.MainColumns(program, market)
		if job.FillMode == store.ReplayFillNextOpen {
			columns = append(columns, "open")
		}
		if viewHasColumn(views[market], "adj_factor") {
			columns = append(columns, "adj_factor")
		}
		if viewHasColumn(views[market], "limit_pct") {
			columns = append(columns, "limit_pct")
		}
		if viewHasColumn(views[market], "amount") {
			columns = append(columns, "amount")
		}
		if viewHasColumn(views[market], "quote_volume") {
			columns = append(columns, "quote_volume")
		}
		if job.FundingColumn != "" && market == dsl.MarketSwap {
			columns = append(columns, job.FundingColumn)
		}
		return sim.UniqueStrings(columns)
	}
	source := &viewSource{runner: r, job: job, resolved: resolved, program: program, end: end, acc: acc, abort: abort}
	for _, market := range markets {
		view := views[market.Market]
		vm := newViewMarket(market, job.Tasks[market.Market],
			&input.RangeLoader{Client: r.Client, SpaceID: job.SpaceID, View: view, Subjects: market.Subjects, Columns: columnsOf(market.Market), Abort: abort},
			&input.RangeLoader{Client: r.Client, SpaceID: job.SpaceID, View: view, Subjects: market.Subjects, Columns: []string{"close"}, Abort: abort})
		vm.seedPrev = viewHasColumn(view, "limit_pct")
		source.markets = append(source.markets, vm)
	}
	if err := attachSources(ctx, r.Client, job.SpaceID, resolved, program, source.markets, abort); err != nil {
		return nil, err
	}
	return source, nil
}

func (s *viewSource) End() time.Time { return s.end }

// Applied 对 View 来源总是 nil：View 的行按当时提交的参数算好，回放不逐期提交参数。
func (s *viewSource) Applied(int64) engine.ParamSet { return nil }

// Rejected 对 View 来源总是 nil。
func (s *viewSource) Rejected(int64) []string { return nil }

// Close 无事可做：读取器不持有连接。
func (s *viewSource) Close(context.Context) error { return nil }

// usesTask 报告这个来源有没有读任务键（市场）taskKey 上的 View。
func (s *viewSource) usesTask(taskKey string) bool {
	for _, market := range s.markets {
		if market.Market.Market == taskKey {
			return true
		}
	}
	return false
}

// switchView 把任务键（市场）taskKey 的行与历史读取器切到新索引的 View，并清掉它的年龄判定结果：年龄证明属于旧索引，与实时的
// 缓存一致，换代后重新判定。
func (s *viewSource) switchView(taskKey string, view upstream.ViewInfo) {
	for _, market := range s.markets {
		if market.Market.Market == taskKey {
			market.rows.View, market.history.View = view, view
			clear(market.passed)
		}
	}
}

// Load 读一段 bar（View 来源不用 nextParams）。
func (s *viewSource) Load(ctx context.Context, segment []period.PeriodBoundaries, _ engine.ParamSet) (map[string]sim.MarketSegment, error) {
	revisionRereads := 0
reload:
	for {
		loaded := make(map[string]sim.MarketSegment, len(s.markets))
		for _, market := range s.markets {
			readFrom := segment[0].StorageStart
			if (s.program.UsesPreviousBar || market.seedPrev) && !segment[0].PreviousStart.IsZero() {
				readFrom = segment[0].PreviousStart
			}
			market.history.ExpectedRevision = 0
			rows, err := market.rows.Load(ctx, readFrom, segment[len(segment)-1].StorageStart.Add(time.Nanosecond))
			var ages *frame.Presence
			if err == nil {
				// 年龄探针固定到主数据读到的修订号：两次读取之间同一代索引发生原地补算时，丢弃整段重读，不混用两个修订号。
				market.history.ExpectedRevision = rows.Revision
				ages, err = agePresence(ctx, market.history, s.resolved, segment, market.passed)
				var changedRevision *input.RevisionChangedError
				if errors.As(err, &changedRevision) {
					if revisionRereads >= maxRevisionRereads {
						return nil, fmt.Errorf("View %s 在回放读取期间持续有新的写入，没有读到同一修订号的数据，请稍后重新发起回放", market.task.DatasetID)
					}
					revisionRereads++
					continue reload
				}
			}
			var sources map[string]frame.RangeRows
			if err == nil {
				sources, err = loadSourceSegment(ctx, s.resolved, market, segment)
			}
			var changed *input.IndexChangedError
			if !errors.As(err, &changed) {
				if err != nil {
					return nil, err
				}
				loaded[market.Market.Market] = sim.MarketSegment{Rows: rows, Ages: ages, Sources: sources}
				continue
			}
			if s.group != nil {
				if err := s.group.follow(ctx, market.Market.Market, changed.View, segment[0].StorageStart); err != nil {
					return nil, err
				}
				continue reload
			}
			if s.switches >= maxIndexSwitches {
				return nil, fmt.Errorf("View %s 的活动索引在回放过程中持续变化，请稍后重新发起回放", market.task.DatasetID)
			}
			s.switches++
			taskKey := market.Market.Market
			view, end, err := s.runner.recheckView(ctx, s.job, taskKey, s.resolved, s.program, changed.View, segment[0].StorageStart, s.end, true, s.abort)
			if err != nil {
				return nil, err
			}
			s.end = end
			s.switchView(taskKey, view)
			s.acc.SetNote(sim.NoteIndexSwitch, fmt.Sprintf("回放过程中 View 重建了 %d 次索引，每次都按新索引复查了剩余区间后继续", s.switches))
			continue reload
		}
		for _, market := range s.markets {
			market.seedPrev = false
		}
		return loaded, nil
	}
}

// attachSources 给每个市场的读取器加上各附加来源的行读取器：来源 View 是这个市场的来源任务，标的与主帧相同
// （不带 series_tag，读全部序列），只读策略引用的来源列。
func attachSources(ctx context.Context, client upstream.Client, spaceID string, resolved input.Resolved, program *dsl.Program, markets []*viewMarket, abort func(context.Context) error) error {
	if !resolved.HasSources() {
		return nil
	}
	views := map[string]upstream.ViewInfo{}
	for _, reader := range markets {
		reader.sources = map[string]*input.RangeLoader{}
		for _, name := range resolved.SourceNames() {
			columns := program.SourceColumns[name]
			if len(columns) == 0 {
				continue
			}
			task := resolved.Sources[name].Tasks[reader.Market.Market]
			view, ok := views[task.DatasetID]
			if !ok {
				var err error
				if view, err = client.GetView(ctx, spaceID, task.DatasetID); err != nil {
					return err
				}
				views[task.DatasetID] = view
			}
			subjects := make([]frame.Subject, 0, len(reader.Subjects))
			for _, subject := range reader.Subjects {
				subject.SeriesTag = ""
				subjects = append(subjects, subject)
			}
			reader.sources[name] = &input.RangeLoader{Client: client, SpaceID: spaceID, View: view, Subjects: subjects, Columns: columns, Abort: abort}
		}
	}
	return nil
}

// loadSourceSegment 读一段 bar 要用到的来源行：从第一根主帧应读的来源 bar 的前一根（多取一根）到最后一根主帧应读的那一根。
// 来源 View 在回放过程中换了索引时直接失败（不跟随换代），请重新发起回放。
func loadSourceSegment(ctx context.Context, resolved input.Resolved, reader *viewMarket, segment []period.PeriodBoundaries) (map[string]frame.RangeRows, error) {
	if len(reader.sources) == 0 {
		return nil, nil
	}
	out := make(map[string]frame.RangeRows, len(reader.sources))
	for _, name := range slices.Sorted(maps.Keys(reader.sources)) {
		source := resolved.Sources[name]
		first, err := source.Period(segment[0].BarEnd)
		if err != nil {
			return nil, err
		}
		last, err := source.Period(segment[len(segment)-1].BarEnd)
		if err != nil {
			return nil, err
		}
		from := first.StorageStart
		if !first.PreviousStart.IsZero() {
			from = first.PreviousStart
		}
		rows, err := reader.sources[name].Load(ctx, from, last.StorageStart.Add(time.Nanosecond))
		var changed *input.IndexChangedError
		if errors.As(err, &changed) {
			return nil, fmt.Errorf("来源 %s 的 View %s 在回放过程中重建了索引，请重新发起回放", name, changed.View.DatasetID)
		}
		if err != nil {
			return nil, fmt.Errorf("读取来源 %s 的行：%w", name, err)
		}
		out[name] = rows
	}
	return out, nil
}
