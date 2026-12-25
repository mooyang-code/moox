package input

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/readiness"
	"github.com/mooyang-code/moox/packages/factorname"
	"github.com/mooyang-code/moox/packages/frequency"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// 本文件是附加列来源（S7）的绑定：实例为每个来源另外绑定一组因子任务，任务键与主帧相同（市场），登记为 来源名:市场。
// 每根主帧按 as-of 读来源里收盘时刻不晚于这根主帧收盘时刻的最新一根，列以 来源名.列名 并进主帧的行。

// SourceBinding 是一个附加来源的绑定解析。
type SourceBinding struct {
	// Bar 与 Calendar 是来源 View 的周期与日历（日历与主帧相同）。
	Bar      string `json:"bar"`
	Calendar string `json:"calendar"`
	// Tasks 是来源在各主帧任务键上的任务（键与 Resolved.Tasks 相同）。
	Tasks map[string]TaskBinding `json:"tasks"`
	// Columns 是被引用的来源列（不带来源前缀）及其来源。
	Columns map[string]ColumnBinding `json:"columns"`
	// Factors 是来源列所属的因子成员及其契约：在要等该来源汇合的主帧（来源收盘时刻落在 (上一根主帧收盘, 本根主帧收盘] 内）上按来源的就绪事件核对。
	Factors map[string]string `json:"factors,omitempty"`
	// ViewColumns 是来源各 View 共有的列（排序，不带来源前缀）。
	ViewColumns []string `json:"view_columns"`
}

// ReadinessBinding 返回来源就绪判定用的绑定：来源不支持 bars[-1]，没有上一根的版本证据。
func (s SourceBinding) ReadinessBinding() readiness.Binding {
	factors := make(map[string]string, len(s.Factors))
	for member, contract := range s.Factors {
		factors[member] = contract
	}
	return readiness.Binding{Factors: factors}
}

// Period 返回主帧收盘于 barEnd 的这一根应读的来源 bar（收盘时刻不晚于 barEnd 的最新一根）。
func (s SourceBinding) Period(barEnd time.Time) (period.PeriodBoundaries, error) {
	return period.ClosedPeriod(s.Calendar, s.Bar, barEnd)
}

// HasSources 报告实例绑定了附加来源。
func (r Resolved) HasSources() bool { return len(r.Sources) > 0 }

// SourceNames 返回绑定的附加来源名（排序）。
func (r Resolved) SourceNames() []string { return sortedKeys(r.Sources) }

// RoleOfDataset 说明一个 View 在绑定里的角色：主帧（source 为空）或附加来源（source 是来源名）。
// key 是主帧与来源的任务键（市场）。
func (r Resolved) RoleOfDataset(datasetID string) (key, source string, ok bool) {
	if key, ok := r.TaskKeyOfDataset(datasetID); ok {
		return key, "", true
	}
	for _, name := range r.SourceNames() {
		for key, task := range r.Sources[name].Tasks {
			if task.DatasetID == datasetID {
				return key, name, true
			}
		}
	}
	return "", "", false
}

// ExpectedSources 返回主帧收盘于 barEnd 的这一根要等的附加来源名（排序）：
// 当来源的最新一根已收盘 bar（ClosedPeriod(来源日历, 来源周期, barEnd)）的收盘时刻落在
// (上一根主帧收盘, 本根主帧收盘] 内时，本根主帧要等它。
// 相位不同时（如 1h@15m 主帧 + 1d 来源），收盘在次日 00:15 的 23:15 主帧会等次日 00:00 收盘的 D 日日线。
func (r Resolved) ExpectedSources(barEnd time.Time) ([]string, error) {
	if len(r.Sources) == 0 {
		return nil, nil
	}
	mainBoundary, err := period.FromBarEnd(r.Calendar, r.Bar, barEnd)
	if err != nil {
		return nil, err
	}
	if !mainBoundary.BarEnd.Equal(barEnd) {
		return nil, fmt.Errorf("bar_end %s 不是主帧 %s 周期的收盘时刻", barEnd.UTC().Format(time.RFC3339), r.Bar)
	}
	var prevEnd time.Time
	if !mainBoundary.PreviousStart.IsZero() {
		prev, err := period.FromStorageStart(r.Calendar, r.Bar, mainBoundary.PreviousStart)
		if err != nil {
			return nil, err
		}
		prevEnd = prev.BarEnd
	}
	var expected []string
	for _, name := range r.SourceNames() {
		source := r.Sources[name]
		boundary, err := source.Period(mainBoundary.BarEnd)
		if err != nil {
			return nil, err
		}
		if sourceClosesInWindow(boundary.BarEnd, prevEnd, mainBoundary.BarEnd) {
			expected = append(expected, name)
		}
	}
	return expected, nil
}

// sourceClosesInWindow 报告来源收盘时刻 sourceEnd 是否落在 (prevMainEnd, mainEnd] 内。
// 当主帧没有上一根（交易日历首日第一根，prevMainEnd 为零值）时退回精确相等。
func sourceClosesInWindow(sourceEnd, prevMainEnd, mainEnd time.Time) bool {
	if sourceEnd.After(mainEnd) {
		return false
	}
	if prevMainEnd.IsZero() {
		return sourceEnd.Equal(mainEnd)
	}
	return sourceEnd.After(prevMainEnd)
}

// SourceTargetBarEnd 把来源收盘时刻 sourceEnd 映射到收盘时刻不早于 sourceEnd 的第一根主帧（bar_end）：
// 与 ExpectedSources 严格互逆，即 sourceEnd 恰好落在 (上一根主帧收盘, 返回的主帧收盘] 内。
func (r Resolved) SourceTargetBarEnd(sourceEnd time.Time) (time.Time, error) {
	latest, err := period.ClosedPeriod(r.Calendar, r.Bar, sourceEnd)
	if err != nil {
		return time.Time{}, err
	}
	if latest.BarEnd.Equal(sourceEnd) {
		return latest.BarEnd, nil
	}
	if latest.NextEnd.IsZero() {
		return time.Time{}, fmt.Errorf("来源收盘时刻 %s 之后没有可用的主帧周期", sourceEnd.UTC().Format(time.RFC3339))
	}
	return latest.NextEnd, nil
}

// ExpectedViews 返回主帧收盘于 barEnd 的这一根要等到齐的 View：主帧的全部 View，加上收盘落在
// (上一根主帧收盘, 本根主帧收盘] 内的附加来源的 View（与 trigger.sweepStale 共用 ExpectedSources）。
func (r Resolved) ExpectedViews(barEnd time.Time) ([]string, error) {
	views := r.DatasetIDs()
	sources, err := r.ExpectedSources(barEnd)
	if err != nil {
		return nil, err
	}
	for _, name := range sources {
		source := r.Sources[name]
		for _, key := range r.TaskKeys() {
			views = append(views, source.Tasks[key].DatasetID)
		}
	}
	return views, nil
}

// AllDatasetIDs 返回全部绑定的 View：主帧与附加来源（就绪记录的到达查询用）。
func (r Resolved) AllDatasetIDs() []string {
	views := r.DatasetIDs()
	for _, name := range r.SourceNames() {
		for _, key := range r.TaskKeys() {
			views = append(views, r.Sources[name].Tasks[key].DatasetID)
		}
	}
	return views
}

// AllTaskBindings 返回全部绑定（任务键 → 绑定）：主帧的键是市场，附加来源的键是 来源名:市场。与实例登记的键一致。
func (r Resolved) AllTaskBindings() map[string]TaskBinding {
	tasks := make(map[string]TaskBinding, len(r.Tasks))
	for key, task := range r.Tasks {
		tasks[key] = task
	}
	for name, source := range r.Sources {
		for key, task := range source.Tasks {
			tasks[dsl.TaskKey(name, key)] = task
		}
	}
	return tasks
}

// AllTasks 返回全部绑定的因子任务（任务键 → 任务 ID，见 AllTaskBindings）。
func (r Resolved) AllTasks() map[string]string {
	bindings := r.AllTaskBindings()
	tasks := make(map[string]string, len(bindings))
	for key, task := range bindings {
		tasks[key] = task.FactorTaskID
	}
	return tasks
}

// CompileColumns 返回编译 DSL 用的全部列：主帧各 View 共有的列，加上写作 来源名.列名 的来源列。
// 配对策略是两条腿所在市场各自的列，写作 long.列名、short.列名。
func (r Resolved) CompileColumns() []string {
	if r.PairColumns != nil {
		var columns []string
		for _, leg := range []string{dsl.LegLong, dsl.LegShort} {
			for _, column := range r.PairColumns[r.Market.LegMarket(leg)] {
				columns = append(columns, dsl.SourceColumn(leg, column))
			}
		}
		return columns
	}
	if !r.HasSources() {
		return r.ViewColumns
	}
	columns := append([]string(nil), r.ViewColumns...)
	for _, name := range r.SourceNames() {
		for _, column := range r.Sources[name].ViewColumns {
			columns = append(columns, dsl.SourceColumn(name, column))
		}
	}
	return columns
}

// boundTasks 是按任务键拆开的实例登记：主帧（市场 → 任务）与附加来源（来源名 → 市场 → 任务）。
type boundTasks struct {
	main    map[string]string
	sources map[string]map[string]string
}

// splitTasks 按 DSL 拆开实例登记的任务：来源名:市场 是附加来源，其余是主帧。
// 登记了 DSL 没声明的来源、或 DSL 声明的来源没有登记任务都报错。
func splitTasks(tasks map[string]string, strategy dsl.Strategy) (boundTasks, error) {
	out := boundTasks{main: map[string]string{}, sources: map[string]map[string]string{}}
	declared := make(map[string]struct{}, len(strategy.Sources))
	for _, name := range strategy.SourceNames() {
		declared[name] = struct{}{}
	}
	for key, taskID := range tasks {
		source, market := dsl.SplitTaskKey(key)
		switch {
		case source != "":
			if _, ok := declared[source]; !ok {
				return boundTasks{}, fmt.Errorf("factor_tasks 登记了来源 %s 的任务（%s），但 DSL 的 sources 没有声明 %s", source, key, source)
			}
			if out.sources[source] == nil {
				out.sources[source] = map[string]string{}
			}
			out.sources[source][market] = taskID
		default:
			out.main[market] = taskID
		}
	}
	for _, name := range strategy.SourceNames() {
		if len(out.sources[name]) == 0 {
			return boundTasks{}, fmt.Errorf("DSL 声明了来源 %s，需要为它绑定因子任务（factor_tasks 写 %s:市场=任务）", name, name)
		}
	}
	if len(out.main) == 0 {
		return boundTasks{}, errors.New("factor_tasks 没有主帧的因子任务")
	}
	return out, nil
}

// ResolveTasks 按实例登记的任务（任务键 → 任务）解析绑定并编译策略：主帧按 Resolve 的规则，另外解析附加来源。
func ResolveTasks(ctx context.Context, client upstream.Client, spaceID string, tasks map[string]string, strategy dsl.Strategy) (Resolved, *dsl.Program, error) {
	if client == nil {
		return Resolved{}, nil, errors.New("Storage 客户端未配置")
	}
	if strategy.IsPool() {
		return Resolved{}, nil, errors.New("策略池需要成员策略的定义，不能按普通策略解析")
	}
	if err := dsl.Validate(&strategy); err != nil {
		return Resolved{}, nil, err
	}
	bound, err := splitTasks(tasks, strategy)
	if err != nil {
		return Resolved{}, nil, err
	}
	mainIDs := TaskIDs(bound.main)
	if len(mainIDs) > 2 {
		return Resolved{}, nil, fmt.Errorf("需要绑定一个或两个（现货、永续各一个）主帧因子任务，实际 %d 个", len(mainIDs))
	}
	views, err := resolveViews(ctx, client, spaceID, mainIDs, strategy.Bar)
	if err != nil {
		return Resolved{}, nil, err
	}
	return bindViewsWith(ctx, client, spaceID, views, strategy, bound)
}

// checkSourceBar 校验来源周期与主帧的关系：日历相同；加密（定长周期）要求来源基础周期是主帧基础周期的整数倍且更长，
// 允许相位（K 线偏移）不同；股票市场（A 股、港股等）的来源只能是 1d，且主帧必须是日内周期（均不支持 K 线偏移）。
func checkSourceBar(name, calendar, mainBar, sourceBar string) error {
	if err := period.CheckCalendar(calendar, mainBar); err != nil {
		return fmt.Errorf("主帧周期 %s 在日历 %s 上不受支持：%w", mainBar, calendar, err)
	}
	if err := period.CheckCalendar(calendar, sourceBar); err != nil {
		return fmt.Errorf("来源 %s 的周期 %s 在日历 %s 上不受支持：%w", name, sourceBar, calendar, err)
	}
	mainParsed, err := frequency.ParseBar(mainBar)
	if err != nil {
		return fmt.Errorf("主帧周期 %q 无效：%w", mainBar, err)
	}
	sourceParsed, err := frequency.ParseBar(sourceBar)
	if err != nil {
		return fmt.Errorf("来源 %s 的周期 %q 无效：%w", name, sourceBar, err)
	}
	if period.SessionCalendar(calendar) {
		if sourceParsed.Base != frequency.Day1 || mainParsed.Base == frequency.Day1 {
			return fmt.Errorf("%s的附加来源只能是 1d，且主帧必须是日内周期：来源 %s 是 %s，主帧是 %s", period.MarketName(calendar), name, sourceParsed.String(), mainParsed.String())
		}
		return nil
	}
	mainDur := mainParsed.Base.Duration()
	sourceDur := sourceParsed.Base.Duration()
	if sourceDur <= mainDur || sourceDur%mainDur != 0 {
		return fmt.Errorf("来源 %s 的周期 %s 必须是主帧周期 %s 的整数倍（且更长）", name, sourceParsed.String(), mainParsed.String())
	}
	return nil
}

// bindSources 解析附加来源：每个来源在主帧的每个任务键上各绑定一个任务（市场一致），周期与日历符合 checkSourceBar，
// DSL 引用的来源列都存在、来源 View 没有可变成员（factor_params 只作用于主帧的任务），各市场里同名列的来源一致。
func bindSources(ctx context.Context, client upstream.Client, spaceID string, resolved *Resolved, strategy dsl.Strategy, sources map[string]map[string]string, referenced []string) error {
	if len(strategy.Sources) == 0 {
		return nil
	}
	wanted := dsl.ColumnsBySource(referenced)
	keys := resolved.TaskKeys()
	resolved.Sources = make(map[string]SourceBinding, len(strategy.Sources))
	for _, declared := range strategy.Sources {
		name := declared.Name
		tasks := sources[name]
		if got := sortedKeys(tasks); strings.Join(got, ",") != strings.Join(sortedStrings(keys), ",") {
			return fmt.Errorf("来源 %s 要按主帧的任务键（%s）各绑定一个任务，实际绑定了 %s", name, strings.Join(keys, "、"), strings.Join(got, "、"))
		}
		binding := SourceBinding{Calendar: resolved.Calendar, Tasks: make(map[string]TaskBinding, len(keys)), Columns: map[string]ColumnBinding{}, Factors: map[string]string{}}
		views := make([]resolvedView, 0, len(keys))
		for _, key := range keys {
			item, err := resolveView(ctx, client, spaceID, strings.TrimSpace(tasks[key]), declared.Bar)
			if err != nil {
				return fmt.Errorf("来源 %s：%w", name, err)
			}
			if item.market != key {
				return fmt.Errorf("来源 %s 的 %s 任务 %s 的源数据集是 %s 市场", name, key, item.taskID, item.market)
			}
			if calendarOf(item) != resolved.Calendar {
				return fmt.Errorf("来源 %s 的 View %s 的日历是 %s，与主帧的 %s 不一致", name, item.view.DatasetID, calendarOf(item), resolved.Calendar)
			}
			for _, column := range item.view.Columns {
				if identity, isFactor := factorColumnIdentity(column.Attributes); isFactor && identity.Kind == factorname.KindVar {
					return fmt.Errorf("来源 %s 的因子任务 %s 有可变成员 %s：factor_params 只作用于主帧的任务，来源任务不能有可变成员", name, item.taskID, identity.Member)
				}
			}
			binding.Tasks[key] = TaskBinding{FactorTaskID: item.taskID, DatasetID: item.view.DatasetID, SourceDatasetID: sourceDatasetID(item)}
			views = append(views, item)
		}
		sourceBar, err := canonicalBar(views[0].view.Frequency)
		if err != nil {
			return fmt.Errorf("来源 %s 的 View %s 的周期 %q 无效：%w", name, views[0].view.DatasetID, views[0].view.Frequency, err)
		}
		binding.Bar = sourceBar
		if err := checkSourceBar(name, resolved.Calendar, resolved.Bar, binding.Bar); err != nil {
			return err
		}
		binding.ViewColumns = commonColumns(views)
		contracts := map[string]string{}
		for i, item := range views {
			var missing []string
			for _, column := range wanted[name] {
				if _, ok := item.columns[column]; !ok {
					missing = append(missing, column)
				}
			}
			if len(missing) > 0 {
				all := viewColumnNames(item)
				return fmt.Errorf("列 %s 不存在于来源 %s 的 View %s（因子任务 %s）；可用列（该任务的全部列）：%s", strings.Join(missing, "、"), name, item.view.DatasetID, item.taskID, strings.Join(all, "、"))
			}
			for _, column := range wanted[name] {
				columnBinding := ColumnBinding{Source: SourceDataset}
				if identity, isFactor := factorColumnIdentity(item.columns[column].Attributes); isFactor {
					hash, ok := contracts[identity.FactorID]
					if !ok {
						factor, err := client.GetFactor(ctx, identity.FactorID)
						if err != nil {
							return err
						}
						if factor.DefinitionHash == "" {
							return fmt.Errorf("因子 %s 没有 definition_hash，请升级 Factor 管理端", identity.FactorID)
						}
						hash = factor.DefinitionHash
						contracts[identity.FactorID] = hash
					}
					contract := readiness.Contract(hash, identity.Kind)
					if existing, ok := binding.Factors[identity.Member]; ok && existing != contract {
						return fmt.Errorf("来源 %s 的成员 %s 在两个因子任务里的因子定义不一致，请让两个任务使用同一份成员", name, identity.Member)
					}
					binding.Factors[identity.Member] = contract
					columnBinding = ColumnBinding{Source: SourceFactor, Member: identity.Member, FactorID: identity.FactorID, OutputName: identity.Output, MemberKind: identity.Kind, DefinitionHash: hash}
				}
				if existing, ok := binding.Columns[column]; ok && i > 0 && existing != columnBinding {
					return fmt.Errorf("来源 %s 的列 %s 在两个 View 里的来源不一致，请让两个任务使用同一份成员", name, column)
				}
				binding.Columns[column] = columnBinding
			}
		}
		if len(binding.Factors) == 0 {
			binding.Factors = nil
		}
		resolved.Sources[name] = binding
	}
	return nil
}

func sortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}
