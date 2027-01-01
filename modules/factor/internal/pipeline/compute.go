package pipeline

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/serieswindow"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
)

// Compute 每个任务每期（补算每个参数段的每个分块）调用一次 factorexpr 程序（设计 8）：任务内可计算的成员编译成一个程序，
// 按本次的冻结参数在 available 标的的网格面板上算出全部目标时刻，再按源行转换成逐行结果。成员级的判断（严格截面因子
// 跳过、空洞标的失败）都在这里完成。
func (r *Runner) Compute(ctx context.Context, plan Plan, loaded LoadResult) (Computation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil || r.clock == nil {
		return Computation{}, errors.New("factor period clock is required")
	}
	if len(plan.Members) == 0 {
		return Computation{Results: map[string]map[string]ItemResult{}, FactorStates: map[string]storageio.FactorState{}}, nil
	}
	target, err := planTarget(r.clock, plan)
	if err != nil {
		return Computation{}, err
	}
	targets := []time.Time{target}
	if plan.Mode == ModeRecalc {
		targets, err = periodRange(r.clock, plan.TargetStart, plan.TargetEnd, plan.Set.Freq)
		if err != nil {
			return Computation{}, err
		}
	}
	available := intersectLists(plan.Expected, loaded.Available)
	missing := subjectDifference(plan.Expected, available)
	missing = uniqueSorted(append(missing, loaded.FailedSubjects...))
	computation := Computation{
		CrossPeriods: make(map[string]map[int64]periodOutcome),
		Results:      make(map[string]map[string]ItemResult, len(plan.Members)),
		FactorStates: make(map[string]storageio.FactorState, len(plan.Members)),
	}
	compiled := make(map[string]domain.MemberDef, len(plan.Members))
	compileErrs := make(map[string]error)
	for _, member := range plan.Members {
		def, compileErr := r.compile(member.Factor)
		if compileErr != nil {
			compileErrs[member.Key] = fmt.Errorf("成员 %s（因子 %s）在引擎侧编译失败：%w", member.Key, member.Factor.FactorID, compileErr)
			if r.cfg.OnCompileError != nil {
				r.cfg.OnCompileError(plan.Set.TaskID, member.Factor.FactorID)
			}
		}
		withDef := member
		withDef.Factor = def // 复制原成员，只替换已编译的定义：固定参数等成员属性要保留。
		compiled[member.Key] = withDef
		failed := uniqueSorted(append([]string(nil), missing...))
		status := subjectMemberStatus(member.Factor, available, missing)
		computation.Results[member.Key] = make(map[string]ItemResult)
		computation.FactorStates[member.Key] = memberState(compiled[member.Key], status, failed)
	}

	// 参与本次程序的成员：时序因子全部参与；截面因子未被整因子跳过才参与。
	var runnable []domain.MemberDef
	for _, member := range plan.Members {
		if member.Factor.FactorType == domain.FactorTypeCrossSection {
			if computation.FactorStates[member.Key].Status == "skipped" {
				continue
			}
			computation.crossPeriods(member, targets)
		}
		if err := compileErrs[member.Key]; err != nil {
			computation.fail(member, plan, available, err)
			continue
		}
		runnable = append(runnable, compiled[member.Key])
	}
	if len(runnable) == 0 || len(available) == 0 {
		return computation, nil
	}

	workCtx := ctx
	cancel := func() {}
	if plan.Budget > 0 {
		workCtx, cancel = context.WithTimeout(ctx, plan.Budget)
	}
	defer cancel()
	result, grid, runErr := r.run(workCtx, plan, runnable, available, loaded.View)
	if ctx.Err() != nil {
		return computation, ctx.Err()
	}
	computation.BudgetHit = errors.Is(workCtx.Err(), context.DeadlineExceeded)
	if runErr != nil {
		// 补算分块超出内存预算是资源错误：整块失败、不写入、不推进进度。分块在读取前已按预算收窄（observed 成员的历史截面
		// 标的也计入），正常不会出现；读取后按实际的序列数复核时仍可能超出（例如改过 tag 的标的在窗口里有新旧两条序列）。
		if plan.Mode == ModeRecalc && errors.Is(runErr, ErrMemoryBudget) {
			return computation, runErr
		}
		for _, member := range runnable {
			computation.fail(member, plan, available, runErr)
		}
		return computation, nil
	}
	// 只写本期可用标的的行：有 observed 成员时面板里还有历史截面的标的，它们不输出。
	outputs := make(map[string]struct{}, len(available))
	for _, subject := range available {
		outputs[subject] = struct{}{}
	}
	for _, member := range runnable {
		if member.Factor.FactorType == domain.FactorTypeCrossSection {
			computation.addCross(plan, member, result, grid, outputs)
		} else {
			computation.addTimeSeries(plan, member, result, grid, outputs)
		}
		if warnings := result.Warnings[member.ProgramKey(plan.Set.TaskID)]; len(warnings) > 0 {
			if computation.Warnings == nil {
				computation.Warnings = map[string]map[string]int{}
			}
			computation.Warnings[member.Key] = warnings
		}
	}
	return computation, nil
}

// subjectMemberStatus 是成员本期的状态：截面因子没有可用标的、或严格全集（不允许部分全集）下有标的缺数时整个成员跳过（skipped）；
// 其余有标的缺数时是 degraded。
func subjectMemberStatus(factor domain.FactorDef, available, missing []string) string {
	if factor.FactorType == domain.FactorTypeCrossSection && (len(available) == 0 || (len(missing) > 0 && !factor.AllowPartialUniverse)) {
		return "skipped"
	}
	if len(missing) > 0 {
		return "degraded"
	}
	return "complete"
}

// memberState 是成员本期的状态：成员身份、类型与定义的指纹。本期实际用的参数写在结果行的 __params 列里，不进周期标记。
func memberState(member domain.MemberDef, status string, failed []string) storageio.FactorState {
	return storageio.FactorState{
		MemberKey: member.Key, MemberKind: member.Kind, FactorID: member.Factor.FactorID, Status: status, FailedSubjects: failed,
		SourceHash: member.Factor.SpecHash, DefinitionHash: domain.DefinitionHash(member.Factor),
	}
}

// snapshotOf 返回成员本次计算用的参数快照：本次快照（Plan.Params）里有就用它，否则用成员自己的参数。
func snapshotOf(params map[string]domain.ParamSnapshot, member domain.MemberDef) domain.ParamSnapshot {
	if snapshot, ok := params[member.Key]; ok && snapshot != nil {
		return snapshot
	}
	return domain.MemberSnapshot(member)
}

// compile 返回编译好的定义。引擎目录里的定义来自 JSON 快照，没有编译结果；按 (factor_id, spec) 缓存编译结果。
func (r *Runner) compile(factor domain.FactorDef) (domain.FactorDef, error) {
	if factor.CompiledCurrent() {
		return factor, nil
	}
	// 缓存键含自定义算子的绑定：切换版本时 spec 不变，否则会命中旧版本的编译结果。
	key := factor.FactorID + "\x00" + factor.Spec + "\x00" + domain.UDFKey(factor.UDFs)
	if cached, ok := r.compiled.Load(key); ok {
		def := cached.(domain.FactorDef)
		def.Name, def.SpecHash, def.AllowPartialUniverse, def.CategoryID = factor.Name, factor.SpecHash, factor.AllowPartialUniverse, factor.CategoryID
		def.CreatedAt, def.UpdatedAt = factor.CreatedAt, factor.UpdatedAt
		return def, nil
	}
	def, err := domain.CompileDefinition(factor)
	if err != nil {
		return factor, err
	}
	r.compiled.Store(key, def)
	return def, nil
}

// computeGrid 是一次计算的时间网格与目标区间（网格下标）。
type computeGrid struct {
	start    time.Time
	duration time.Duration
	first    int
	last     int
}

func (g computeGrid) at(t int) time.Time { return g.start.Add(time.Duration(t) * g.duration) }

func (g computeGrid) index(at time.Time) int { return int(at.Sub(g.start) / g.duration) }

// run 构建面板并执行程序。网格从“第一个目标周期的任务回看窗口起点”到最后一个目标周期（设计 7.1）。
// 每个成员的参数槽按序列取冻结快照里该标的的值（默认值加按标的覆盖）。
func (r *Runner) run(ctx context.Context, plan Plan, members []domain.MemberDef, subjects []string,
	view *serieswindow.View) (*exec.Result, computeGrid, error) {
	if view == nil {
		return nil, computeGrid{}, errors.New("factor computation has no input view")
	}
	// 面板的标的：只有 current 成员时就是本期可用的标的；有 observed 成员时还要放进本期不可用、但本地有历史的标的
	// （计划里的全部标的，加上历史截面的标的），observed 成员的历史截面按它们组成。
	panelSubjects := subjects
	observed := observedMembers(members)
	if observed {
		panelSubjects = uniqueSorted(append(append(append([]string(nil), subjects...), plan.Available...), plan.HistorySubjects...))
	}
	series := countSeries(panelSubjects, view)
	if r.cfg.MaxMemory > 0 {
		// 读取后按实际的序列数（标的 × series_tag）复核：读取前的预检只能按标的数估计。
		if err := CheckChunkMemory(members, plan.Params, series, planPeriods(r.clock, plan), len(plan.CarryColumns), r.cfg.MaxMemory); err != nil {
			return nil, computeGrid{}, err
		}
	}
	if r.cfg.MemoryAdmission != nil {
		estimate, err := EstimateChunkMemory(members, plan.Params, series, planPeriods(r.clock, plan), len(plan.CarryColumns))
		if err != nil {
			return nil, computeGrid{}, err
		}
		reserveCtx, cancel := ctx, context.CancelFunc(func() {})
		if r.cfg.AdmissionTimeout > 0 {
			reserveCtx, cancel = context.WithTimeout(ctx, r.cfg.AdmissionTimeout)
		}
		release, err := r.cfg.MemoryAdmission.Reserve(reserveCtx, estimate.Total())
		cancel()
		if err != nil {
			return nil, computeGrid{}, fmt.Errorf("%w：等待内存预留失败：%v", ErrMemoryBudget, err)
		}
		defer release()
	}
	program, err := newProgram(members, plan.Set.TaskID)
	if err != nil {
		return nil, computeGrid{}, err
	}
	duration, err := r.clock.Duration(plan.Set.Freq)
	if err != nil {
		return nil, computeGrid{}, err
	}
	last, err := planTarget(r.clock, plan)
	if err != nil {
		return nil, computeGrid{}, err
	}
	first := last
	if plan.Mode == ModeRecalc {
		first = plan.TargetStart.UTC()
	}
	// 网格按参与程序的成员要备的回看建（固定成员按自己的参数），不按程序合并的最坏回看：执行器按实际参数确定每个节点的
	// 需求区间。内存估算用同一个 planLookback 定网格长度。
	window, err := r.clock.Window(first, plan.Set.Freq, planLookback(members, plan.Params))
	if err != nil {
		return nil, computeGrid{}, err
	}
	grid := computeGrid{start: window[0].UTC(), duration: duration}
	grid.first, grid.last = grid.index(first), grid.index(last)
	// 上游判为失败的标的（事件的 failed_subjects）不进面板：本地即使已有这一期的数据也不可信，不能算出值，
	// 也不能参与截面排名，否则会影响别的标的的结果。它们的结果行由 Assemble 写成 NULL。
	panel, err := buildPanel(grid, program.Columns, panelSubjects, view, subjectSet(plan.UpstreamFailed))
	if err != nil {
		return nil, computeGrid{}, err
	}
	var universes map[string][]bool
	var presentOnly map[string]bool
	if observed {
		// observed 成员的截面在每个时刻只用这一刻在网格上有源行的序列（含目标时刻：本期同步失败、迟到的标的也不参与），
		// 否则 cs_rank(delay(close, 1)) 这类表达式会让已下架的标的带着上一根的值进入目标期截面。
		presentOnly = map[string]bool{universeObserved: true}
		// current 成员的截面限制在原来会放进面板的序列（本期可用的标的）之内，结果与只有 current 成员时逐位相同；
		// observed 成员用整个面板。
		universes = map[string][]bool{universeCurrent: availableMask(panel, subjects)}
	}
	params := make(map[string][]float64, len(program.Params))
	keys := panel.Series()
	for _, member := range members {
		snapshot := snapshotOf(plan.Params, member)
		for _, name := range member.ParamNames() {
			vector := make([]float64, len(keys))
			for i, key := range keys {
				vector[i] = snapshot.Value(name, key.Subject)
			}
			params[factorexpr.ParamSlot(member.ProgramKey(plan.Set.TaskID), name)] = vector
		}
	}
	result, err := exec.Run(ctx, program, panel, exec.Options{Start: grid.first, End: grid.last, Workers: r.cfg.ComputeWorkers,
		Params: params, Universes: universes, PresentOnly: presentOnly, UDF: r.cfg.UDF})
	if err != nil {
		return nil, computeGrid{}, err
	}
	return result, grid, nil
}

// 有 observed 成员时两种口径的标的范围名（exec.Options.Universes 的键）。
const (
	universeCurrent  = "current"
	universeObserved = "observed"
)

// newProgram 把成员编成一个程序，成员在程序里的身份是 ProgramKey(taskID)（参数槽与告警按它区分）。有 observed 成员时
// 两种口径的截面节点按不同的标的范围区分，不会被去重成同一个节点。执行与内存估算共用，节点结构相同。
func newProgram(members []domain.MemberDef, taskID string) (*factorexpr.Program, error) {
	observed := observedMembers(members)
	inputs := make([]factorexpr.ProgramInput, 0, len(members))
	for _, member := range members {
		input := factorexpr.ProgramInput{Key: member.ProgramKey(taskID), FactorID: member.Factor.FactorID, Factor: member.Factor.Compiled()}
		if observed {
			input.Universe = universeCurrent
			if member.Factor.ObservedHistory() {
				input.Universe = universeObserved
			}
		}
		inputs = append(inputs, input)
	}
	return factorexpr.NewProgram(inputs)
}

// observedMembers 报告成员里有没有写了 cross_section_history: observed 的。
func observedMembers(members []domain.MemberDef) bool {
	for _, member := range members {
		if member.Factor.ObservedHistory() {
			return true
		}
	}
	return false
}

// availableMask 是面板序列里属于本期可用标的的掩码。
func availableMask(panel *exec.Panel, subjects []string) []bool {
	keep := make(map[string]struct{}, len(subjects))
	for _, subject := range subjects {
		keep[subject] = struct{}{}
	}
	mask := make([]bool, len(panel.Series()))
	for i, key := range panel.Series() {
		_, mask[i] = keep[key.Subject]
	}
	return mask
}

// planPeriods 是计划的目标周期数：实时 1 期，补算为目标区间的周期数。
func planPeriods(clock periodclock.Clock, plan Plan) int {
	if plan.Mode != ModeRecalc {
		return 1
	}
	duration, err := clock.Duration(plan.Set.Freq)
	if err != nil || duration <= 0 {
		return 1
	}
	return max(1, int(plan.TargetEnd.Sub(plan.TargetStart)/duration))
}

// countSeries 数出视图里这些标的的 (标的, series_tag) 序列数；视图里没有的标的按 1 条计。
func countSeries(subjects []string, view *serieswindow.View) int {
	total := 0
	for _, subject := range subjects {
		total += max(1, len(view.Series(subject)))
	}
	return total
}

// precheckMemory 在读取之前检查本次计算的估算峰值内存：每个可读标的按一条序列估计。
func (r *Runner) precheckMemory(plan Plan) error {
	if r.cfg.MaxMemory <= 0 {
		return nil
	}
	series := len(plan.Available)
	// observed 成员的面板还要放进历史截面的标的（每个按一条序列估计）。
	series += len(plan.HistorySubjects)
	return CheckChunkMemory(plan.Members, plan.Params, series, planPeriods(r.clock, plan), len(plan.CarryColumns), r.cfg.MaxMemory)
}

// failAll 返回本期全部成员对全部预期标的计算失败的结果（内存预检不通过时使用，没有读取）。
func (r *Runner) failAll(plan Plan, err error) Computation {
	computation := Computation{
		CrossPeriods: make(map[string]map[int64]periodOutcome),
		Results:      make(map[string]map[string]ItemResult, len(plan.Members)),
		FactorStates: make(map[string]storageio.FactorState, len(plan.Members)),
	}
	targets := []time.Time{}
	if target, targetErr := planTarget(r.clock, plan); targetErr == nil {
		targets = append(targets, target)
	}
	if plan.Mode == ModeRecalc {
		if periods, rangeErr := periodRange(r.clock, plan.TargetStart, plan.TargetEnd, plan.Set.Freq); rangeErr == nil {
			targets = periods
		}
	}
	expected := uniqueSorted(plan.Expected)
	for _, member := range plan.Members {
		computation.Results[member.Key] = make(map[string]ItemResult)
		computation.FactorStates[member.Key] = memberState(member, "degraded", nil)
		if member.Factor.FactorType == domain.FactorTypeCrossSection {
			computation.crossPeriods(member, targets)
		}
		computation.fail(member, plan, expected, err)
	}
	return computation
}

// buildPanel 把各标的的窗口通过统一的 panel.Builder 放到网格上：每个 (标的, series_tag) 一条序列，按 (标的, 标签) 排序，结果与工作线程数无关。
// 视图里的序列按列连续存放（本地数据没有缺行），直接按段复制到面板；null 在窗口里已经是 NaN。
// 虚拟列 is_filled 由填充标记生成；输入列不在视图里（非数值字段）时报错。skip 里的标的不放进面板。
func buildPanel(grid computeGrid, columns []string, subjects []string, view *serieswindow.View, skip map[string]struct{}) (*exec.Panel, error) {
	length := grid.last + 1
	ordered := append([]string(nil), subjects...)
	sort.Strings(ordered)
	var keys []exec.SeriesKey
	for _, subject := range ordered {
		if _, skipped := skip[subject]; skipped {
			continue
		}
		for _, sv := range view.Series(subject) {
			keys = append(keys, exec.SeriesKey{Subject: subject, Tag: sv.Tag})
		}
	}
	positions := make([]int, len(columns))
	for i, column := range columns {
		positions[i] = -2
		if column == panel.FilledColumn {
			continue
		}
		index, ok := view.FieldIndex(column)
		if !ok {
			return nil, fmt.Errorf("窗口缺少输入列 %s（只有数值字段可以作为因子输入）", column)
		}
		positions[i] = index
	}
	builder, err := panel.NewBuilder(panel.Options{
		Times:   length,
		Columns: columns,
		Series:  keys,
	})
	if err != nil {
		return nil, err
	}
	step := int64(grid.duration / time.Second)
	gridStart := grid.start.Unix()
	runCols := make([][]float64, len(columns))
	for _, subject := range ordered {
		for _, sv := range view.Series(subject) {
			s, ok := builder.SeriesIndex(exec.SeriesKey{Subject: subject, Tag: sv.Tag})
			if !ok {
				continue // 不放进面板的序列
			}
			// 行 [r0, r0+count) 对应网格下标 [t0, t0+count)。
			t0, r0 := 0, 0
			if sv.Start >= gridStart {
				t0 = int((sv.Start - gridStart) / step)
			} else {
				r0 = int((gridStart - sv.Start) / step)
			}
			count := min(length-t0, sv.N-r0)
			if count <= 0 {
				continue
			}
			for i, position := range positions {
				if position == -2 {
					runCols[i] = nil
					continue
				}
				runCols[i] = sv.Cols[position][r0 : r0+count]
			}
			if err := builder.AddRun(s, t0, runCols, sv.Filled[r0:r0+count]); err != nil {
				return nil, err
			}
		}
	}
	return builder.Build().Panel, nil
}

// outputColumns 返回成员各输出在结果里的位置（按定义的输出顺序）。
func outputColumns(plan Plan, result *exec.Result, member domain.MemberDef) []int {
	key := member.ProgramKey(plan.Set.TaskID)
	positions := make([]int, 0, len(member.Factor.Outputs))
	for _, output := range member.Factor.Outputs {
		for i, column := range result.Columns {
			if column.Key == key && column.Name == output {
				positions = append(positions, i)
				break
			}
		}
	}
	return positions
}

// rowValues 取一个 (序列, 时刻) 的输出值；NaN 写成 null。
func rowValues(result *exec.Result, positions []int, s, t int) []any {
	values := make([]any, len(positions))
	for i, column := range positions {
		if value := result.Value(column, s, t); !math.IsNaN(value) {
			values[i] = value
		}
	}
	return values
}

// addTimeSeries 把时序因子的结果按标的转换成逐行结果：只在有源行的目标时刻产生行（设计 7.4）。
func (c *Computation) addTimeSeries(plan Plan, member domain.MemberDef, result *exec.Result, grid computeGrid, outputs map[string]struct{}) {
	positions := outputColumns(plan, result, member)
	columns := append([]string{"data_time", "series_tag"}, member.OutputColumns()...)
	for s, key := range result.Series {
		if _, ok := outputs[key.Subject]; !ok {
			continue
		}
		item := c.Results[member.Key][key.Subject]
		item.Member, item.Columns = member.Key, columns
		for t := grid.first; t <= grid.last; t++ {
			if result.Present(s, t) {
				item.Rows = append(item.Rows, append([]any{grid.at(t), key.Tag}, rowValues(result, positions, s, t)...))
			}
		}
		c.Results[member.Key][key.Subject] = item
	}
}

// crossPeriods 预置截面因子各目标周期的结果为 ok，计算失败时由 fail 改为 failed。
func (c *Computation) crossPeriods(member domain.MemberDef, targets []time.Time) {
	for _, period := range targets {
		setCrossPeriod(c, member.Key, period, periodOK)
	}
}

// addCross 把截面因子的结果合成一个以空串为键的结果，跳过记为 gap 的周期。
func (c *Computation) addCross(plan Plan, member domain.MemberDef, result *exec.Result, grid computeGrid, outputs map[string]struct{}) {
	positions := outputColumns(plan, result, member)
	item := ItemResult{Member: member.Key, Columns: append([]string{"data_time", "series_tag", "subject_id"}, member.OutputColumns()...)}
	for t := grid.first; t <= grid.last; t++ {
		if c.CrossPeriods[member.Key][grid.at(t).Unix()] != periodOK {
			continue
		}
		for s, key := range result.Series {
			if _, ok := outputs[key.Subject]; !ok {
				continue
			}
			if result.Present(s, t) {
				item.Rows = append(item.Rows, append([]any{grid.at(t), key.Tag, key.Subject}, rowValues(result, positions, s, t)...))
			}
		}
	}
	c.Results[member.Key][""] = item
}

// fail 记录一个成员本期（本分块）整体计算失败：时序因子对每个标的失败；截面因子未跳过的周期记为 failed，
// 补算时结果不带错误（各周期的结果由 CrossPeriods 表达）。
func (c *Computation) fail(member domain.MemberDef, plan Plan, available []string, err error) {
	state := c.FactorStates[member.Key]
	state.FailedSubjects = uniqueSorted(append(state.FailedSubjects, available...))
	state.Status = "degraded"
	c.FactorStates[member.Key] = state
	if c.Failures == nil {
		c.Failures = map[string]error{}
	}
	c.Failures[member.Key] = err
	if member.Factor.FactorType != domain.FactorTypeCrossSection {
		for _, subject := range available {
			c.Results[member.Key][subject] = ItemResult{Member: member.Key, Err: err}
		}
		return
	}
	for period, outcome := range c.CrossPeriods[member.Key] {
		if outcome == periodOK {
			c.CrossPeriods[member.Key][period] = periodFailed
		}
	}
	item := ItemResult{Member: member.Key, Err: err}
	if plan.Mode == ModeRecalc {
		item.Err = nil
	}
	c.Results[member.Key][""] = item
}

func planTarget(clock periodclock.Clock, plan Plan) (time.Time, error) {
	duration, err := clock.Duration(plan.Set.Freq)
	if err != nil {
		return time.Time{}, err
	}
	target := plan.TargetEnd.Add(-duration)
	aligned, err := clock.Align(target, plan.Set.Freq)
	if err != nil {
		return time.Time{}, err
	}
	return aligned, nil
}

func periodRange(clock periodclock.Clock, start, end time.Time, freq string) ([]time.Time, error) {
	if !start.Before(end) {
		return nil, fmt.Errorf("factor period range must have start before end")
	}
	aligned, err := clock.Align(start, freq)
	if err != nil {
		return nil, err
	}
	if !aligned.Equal(start) {
		return nil, fmt.Errorf("factor period range start is not aligned")
	}
	duration, err := clock.Duration(freq)
	if err != nil {
		return nil, err
	}
	periods := make([]time.Time, 0)
	for at := start.UTC(); at.Before(end); at = at.Add(duration) {
		periods = append(periods, at)
	}
	if len(periods) == 0 {
		return nil, fmt.Errorf("factor period range contains no periods")
	}
	return periods, nil
}

func subjectDifference(expected, available []string) []string {
	availableSet := make(map[string]struct{}, len(available))
	for _, subject := range available {
		availableSet[subject] = struct{}{}
	}
	var missing []string
	for _, subject := range expected {
		if _, ok := availableSet[subject]; !ok {
			missing = append(missing, subject)
		}
	}
	return uniqueSorted(missing)
}

// setCrossPeriod 记录截面因子一个目标周期的结果（调用方负责并发保护）。
func setCrossPeriod(computation *Computation, member string, period time.Time, outcome periodOutcome) {
	if computation.CrossPeriods[member] == nil {
		computation.CrossPeriods[member] = make(map[int64]periodOutcome)
	}
	computation.CrossPeriods[member][period.UTC().Unix()] = outcome
}
