// Package preview 在管理端试算一个表达式定义（设计 9.4 PreviewFactor）：在指定因子任务的源数据上，
// 对少量标的计算最近若干期。直接读 Storage，复用周期流水线的读取与计算，不写任何结果，也不经过引擎。
package preview

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/pipeline"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/mooyang-code/moox/modules/factor/internal/udfhost"
)

const (
	// DefaultPeriods 是不指定期数时输出的最近期数。
	DefaultPeriods = 20
	// MaxPeriods 是一次试算最多输出的期数。
	MaxPeriods = 500
	// DefaultSubjects 是不指定标的时取源数据集的前几个标的。
	DefaultSubjects = 5
	// MaxSubjects 是一次试算最多输出的标的数；截面因子仍用任务的全部标的计算。
	MaxSubjects = 20
	// MaxUniverse 是截面因子试算时参与计算的标的上限。
	MaxUniverse = 2000
	// MaxMemory 是一次试算估算峰值内存的上限：试算跑在管理端进程里，与正式计算分开限额。
	MaxMemory = 256 << 20
)

// udfIdleUnload 是试算用的自定义算子版本空闲多久后卸载（释放它占用的试算预算）。
const udfIdleUnload = 10 * time.Minute

// Source 是试算需要的 Storage 读取能力。
type Source interface {
	storageio.Store
	ListDatasetSubjects(ctx context.Context, spaceID, datasetID string) ([]string, error)
}

// Request 是一次试算的输入。
type Request struct {
	Task     domain.FactorTask
	Factor   domain.FactorDef // 已经 NormalizeFactorDefinition 编译过
	Subjects []string
	Periods  int
	// Params 是试算用的参数快照（默认值加按标的覆盖）；为空时用定义的默认值。
	Params domain.ParamSnapshot
}

// Row 是一个 (标的, 标签, 周期) 的输出；Values 与 Result.Columns 一一对应，null 为 nil。
type Row struct {
	Subject  string
	Tag      string
	DataTime time.Time
	Values   []*float64
}

// Result 是试算结果。
type Result struct {
	Columns []string
	Rows    []Row
}

// Service 执行试算。source 必须是换算边界包装过的客户端（storageio.Axis）：管线始终在轴上运行，
// 试算的终点按轴取，结果行的 data_time 换回真实时间再返回。
type Service struct {
	source Source
	now    func() time.Time
	runner *pipeline.Runner
	udf    *udfhost.Host
	fetch  func(ctx context.Context, hash string) ([]byte, error)
}

// Option 配置试算服务。
type Option func(*Service)

// WithUDF 让试算能执行自定义算子：host 是试算专用的宿主（有自己的运行时、预算与时限，与引擎、发布复核分开），
// fetch 按版本哈希取 wasm 字节（定义里的版本可能还没有启用，所以不能只看启用版本）。
func WithUDF(host *udfhost.Host, fetch func(ctx context.Context, hash string) ([]byte, error)) Option {
	return func(s *Service) { s.udf, s.fetch = host, fetch }
}

func New(source Source, workers int, options ...Option) *Service {
	s := &Service{source: source, now: time.Now}
	for _, option := range options {
		if option != nil {
			option(s)
		}
	}
	cfg := pipeline.Config{ComputeWorkers: workers, MaxMemory: MaxMemory}
	if s.udf != nil {
		cfg.UDF = s.udf
	}
	s.runner = pipeline.NewRunner(source, pipeline.NewStorageData(source), periodclock.Continuous{}, cfg)
	return s
}

// Preview 计算 [对齐后的当前周期 - Periods 期, 当前周期) 的结果。
func (s *Service) Preview(ctx context.Context, req Request) (Result, error) {
	if s == nil || s.source == nil {
		return Result{}, errors.New("试算未启用：管理端没有 Storage 读取客户端")
	}
	factor := req.Factor
	if factor.Compiled() == nil {
		return Result{}, errors.New("定义尚未编译")
	}
	if compiled := factor.Compiled(); compiled != nil && len(compiled.UDFs) > 0 {
		if s.udf == nil || s.fetch == nil {
			return Result{}, errors.New("试算未启用自定义算子")
		}
		s.udf.Sweep(ctx, udfIdleUnload)
		for _, ref := range compiled.UDFs {
			if err := s.udf.Ensure(ctx, ref.Hash, s.fetch); err != nil {
				return Result{}, err
			}
		}
	}
	member := domain.MemberDef{Key: factor.FactorID, Factor: factor, Kind: domain.MemberKindFixed}
	params := map[string]domain.ParamSnapshot{}
	if len(req.Params) > 0 {
		if err := domain.CheckSnapshotNumbers(req.Params); err != nil {
			return Result{}, err
		}
		if err := domain.ValidateSnapshot(member, req.Params, nil); err != nil {
			return Result{}, err
		}
		params[member.Key] = req.Params
	}
	periods := req.Periods
	if periods <= 0 {
		periods = DefaultPeriods
	}
	if periods > MaxPeriods {
		return Result{}, fmt.Errorf("periods 最多 %d", MaxPeriods)
	}
	if len(req.Subjects) > MaxSubjects {
		return Result{}, fmt.Errorf("subjects 最多 %d 个", MaxSubjects)
	}
	set := req.Task
	columns, err := s.source.DatasetColumns(ctx, set.SpaceID, set.SourceDatasetID)
	if err != nil {
		return Result{}, fmt.Errorf("读取源数据集的列：%w", err)
	}
	available := make(map[string]bool, len(columns))
	for _, column := range columns {
		available[column] = true
	}
	readColumns := make([]string, 0, len(factor.InputColumns))
	for _, column := range factor.InputColumns {
		if column == domain.FilledColumn {
			continue
		}
		if !available[column] {
			return Result{}, fmt.Errorf("源数据集没有输入列 %s", column)
		}
		readColumns = append(readColumns, column)
	}
	// 只引用虚拟列（如 is_filled）时 Storage ReadWindow 仍需至少一个源列以读出时间轴。
	if len(readColumns) == 0 {
		if len(columns) == 0 {
			return Result{}, errors.New("源数据集没有可读取的列")
		}
		sortedColumns := append([]string(nil), columns...)
		sort.Strings(sortedColumns)
		readColumns = []string{sortedColumns[0]}
	}
	universe, err := s.universe(ctx, set)
	if err != nil {
		return Result{}, err
	}
	shown := req.Subjects
	if len(shown) > 0 {
		inDataset := make(map[string]struct{}, len(universe))
		for _, subject := range universe {
			inDataset[subject] = struct{}{}
		}
		for _, subject := range shown {
			if _, ok := inDataset[subject]; !ok {
				return Result{}, fmt.Errorf("标的 %s 不在源数据集 %s 里", subject, set.SourceDatasetID)
			}
		}
	}
	if len(shown) == 0 {
		shown = universe[:min(DefaultSubjects, len(universe))]
	}
	if len(shown) == 0 {
		return Result{}, errors.New("因子任务没有可用的标的")
	}
	computed := shown
	if factor.FactorType == domain.FactorTypeCrossSection {
		if len(universe) > MaxUniverse {
			return Result{}, fmt.Errorf("截面因子试算最多支持 %d 个标的，任务有 %d 个", MaxUniverse, len(universe))
		}
		computed = universe
	}
	axis, err := periodclock.AxisFor(set.SpaceID, set.Freq)
	if err != nil {
		return Result{}, err
	}
	duration := axis.Step()
	// 轴上的排他终点：最新已收盘一根的下一期（不含当前未收盘的周期）。
	end, err := axis.AxisEnd(s.now())
	if err != nil {
		return Result{}, err
	}
	plan := pipeline.Plan{
		Mode: pipeline.ModeRecalc, Task: set, Members: []domain.MemberDef{member}, Params: params,
		TargetStart: end.Add(-time.Duration(periods) * duration), TargetEnd: end,
		Expected: computed, Available: computed, CarryColumns: readColumns,
	}
	// 先按本期标的数做一次内存预检：本期标的就装不下时不必再探测历史标的。
	if err := pipeline.CheckChunkMemory([]domain.MemberDef{member}, params, len(computed), periods, len(readColumns), MaxMemory); err != nil {
		return Result{}, fmt.Errorf("试算范围太大，请减少期数或标的：%w", err)
	}
	// observed：历史截面还要用源数据集登记过、但不在册的标的（含已下架的），口径见模块文档“试算是近似口径”。
	// 余量是标的上限减去本期标的数：确认数一超过就提前报错，不读完全部候选。
	budget := max(MaxUniverse-len(computed), 1)
	history, err := s.runner.HistorySubjectsWithin(ctx, plan, budget)
	if err != nil {
		var tooMany *pipeline.HistoryTooManyError
		if errors.As(err, &tooMany) {
			return Result{}, historyTooManyError(tooMany, len(computed))
		}
		return Result{}, err
	}
	plan.HistorySubjects = history
	if len(computed)+len(history) > MaxUniverse {
		return Result{}, fmt.Errorf("截面因子试算最多支持 %d 个标的，任务有 %d 个、历史截面另有 %d 个", MaxUniverse, len(computed), len(history))
	}
	// 读取之前按标的数（含历史截面的标的）估算峰值内存，超限直接拒绝，避免长窗口 × 大全集的试算耗尽管理端内存。
	if err := pipeline.CheckChunkMemory([]domain.MemberDef{member}, params, len(computed)+len(history), periods, len(readColumns), MaxMemory); err != nil {
		return Result{}, fmt.Errorf("试算范围太大，请减少期数或标的：%w", err)
	}
	// 试算按标的选范围：读入之后把期望序列补成“标的 × 读到的 series_tag”。
	plan, loaded, err := s.runner.LoadSubjects(ctx, plan)
	if err != nil {
		return Result{}, fmt.Errorf("读取源数据：%w", err)
	}
	computation, err := s.runner.Compute(ctx, plan, loaded)
	if err != nil {
		return Result{}, err
	}
	return collect(factor, computation, shown, axis)
}

// historyTooManyError 是 observed 试算的历史标的超过余量时给用户的说明与处理办法。
func historyTooManyError(e *pipeline.HistoryTooManyError, current int) error {
	remedy := "请缩小任务范围，或者试算时去掉 cross_section_history: observed"
	if e.Coarse {
		return fmt.Errorf("%w：不在册的候选标的 %d 个，超过余量 %d（上限 %d − 本期 %d）的 4 倍，也超过 %d 个。%s",
			pipeline.ErrHistoryTooMany, e.Candidates, e.Limit, MaxUniverse, current, e.Bound, remedy)
	}
	return fmt.Errorf("%w：试算区间内有行的不在册标的超过余量 %d（上限 %d − 本期 %d）。%s",
		pipeline.ErrHistoryTooMany, e.Limit, MaxUniverse, current, remedy)
}

func (s *Service) universe(ctx context.Context, set domain.FactorTask) ([]string, error) {
	subjects, err := s.source.ListDatasetSubjects(ctx, set.SpaceID, set.SourceDatasetID)
	if err != nil {
		return nil, fmt.Errorf("列出源数据集的标的：%w", err)
	}
	sort.Strings(subjects)
	return subjects, nil
}

// collect 把计算结果整理成按 (标的, 周期, 标签) 排序的行，只保留要展示的标的。
func collect(factor domain.FactorDef, computation pipeline.Computation, shown []string, axis periodclock.Axis) (Result, error) {
	wanted := make(map[string]bool, len(shown))
	for _, subject := range shown {
		wanted[subject] = true
	}
	result := Result{Columns: append([]string(nil), factor.Outputs...)}
	if err := computation.Failures[factor.FactorID]; err != nil {
		return Result{}, err
	}
	for key, item := range computation.Results[factor.FactorID] { // 试算的成员别名就是定义 ID
		if item.Err != nil {
			return Result{}, item.Err
		}
		cross := len(item.Columns) > 2 && item.Columns[2] == "subject_id"
		offset := 2
		if cross {
			offset = 3
		}
		for _, values := range item.Rows {
			subject := key
			if cross {
				subject, _ = values[2].(string)
			}
			if !wanted[subject] {
				continue
			}
			at, _ := values[0].(time.Time)
			at, err := axis.FromAxis(at)
			if err != nil {
				return Result{}, err
			}
			tag, _ := values[1].(string)
			row := Row{Subject: subject, Tag: tag, DataTime: at, Values: make([]*float64, len(factor.Outputs))}
			for i := range factor.Outputs {
				if value, ok := values[offset+i].(float64); ok {
					row.Values[i] = &value
				}
			}
			result.Rows = append(result.Rows, row)
		}
	}
	if state, ok := computation.FactorStates[factor.FactorID]; ok && state.Status == "skipped" {
		return Result{}, errors.New("截面因子本次被跳过：任务的标的不完整")
	}
	sort.Slice(result.Rows, func(i, j int) bool {
		left, right := result.Rows[i], result.Rows[j]
		if left.Subject != right.Subject {
			return left.Subject < right.Subject
		}
		if !left.DataTime.Equal(right.DataTime) {
			return left.DataTime.Before(right.DataTime)
		}
		return left.Tag < right.Tag
	})
	return result, nil
}
