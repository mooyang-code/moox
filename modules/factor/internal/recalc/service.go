package recalc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/store"
	"github.com/mooyang-code/moox/packages/avoidwindow"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

type SubjectProvider interface {
	ListDatasetSubjects(context.Context, string, string) ([]string, error)
}

type config struct {
	subjects    SubjectProvider
	retention   time.Duration
	keepPerTask int
	now         func() time.Time
}

type Option func(*config)

func WithSubjectProvider(provider SubjectProvider) Option {
	return func(cfg *config) { cfg.subjects = provider }
}

// WithHistoryRetention 设置已完结历史补算作业的保留窗口与每任务最大保留条数；均不大于 0 时不做触发清理。
func WithHistoryRetention(retention time.Duration, keepPerTask int) Option {
	return func(cfg *config) {
		cfg.retention = retention
		cfg.keepPerTask = keepPerTask
	}
}

func withClock(now func() time.Time) Option {
	return func(cfg *config) { cfg.now = now }
}

// Service owns durable request acceptance and inspection in moox-factor-mgr;
// moox-factor-engine pulls the accepted jobs and runs them with recalcexec.
type Service struct {
	db  *store.Store
	cfg config
}

func NewService(db *store.Store, options ...Option) *Service {
	cfg := config{
		retention:   store.DefaultRecalcJobRetention,
		keepPerTask: store.DefaultRecalcJobKeepPerTask,
		now:         time.Now,
	}
	for _, option := range options {
		if option != nil {
			option(&cfg)
		}
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	return &Service{db: db, cfg: cfg}
}

// Submit 建补算作业。avoid 必填：要避让的策略频率（如 1m,5m）或 none，执行时据此避开策略收线时刻（packages/avoidwindow）。
func (s *Service) Submit(ctx context.Context, taskID string, memberKeys, subjects []string, jobID string, start, end time.Time, avoid string) (store.RecalcJob, error) {
	if s == nil || s.db == nil {
		return store.RecalcJob{}, errors.New("factor recalc store is required")
	}
	jobID = strings.TrimSpace(jobID)
	taskID = strings.TrimSpace(taskID)
	if jobID == "" || taskID == "" {
		return store.RecalcJob{}, domain.Invalid(errors.New("job_id and task_id are required"))
	}
	spec, err := avoidwindow.Parse(avoid)
	if err != nil {
		return store.RecalcJob{}, domain.Invalid(err)
	}
	set, err := s.db.GetTask(ctx, taskID)
	if err != nil {
		return store.RecalcJob{}, err
	}
	start, end, err = AlignRange(set.SpaceID, set.Freq, start, end)
	if err != nil {
		return store.RecalcJob{}, domain.Invalid(err)
	}
	if existing, err := s.db.GetRecalcJob(ctx, jobID); err == nil {
		return existing, nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return store.RecalcJob{}, err
	}
	_, selected, normalizedSubjects, err := s.selection(ctx, taskID, memberKeys, subjects)
	if err != nil {
		return store.RecalcJob{}, err
	}
	ids := make([]string, 0, len(selected))
	for _, member := range selected {
		ids = append(ids, member.Key)
	}
	return s.db.CreateRecalcJob(ctx, store.RecalcJob{
		JobID: jobID, TaskID: taskID,
		Members: ids, Subjects: normalizedSubjects,
		StartTime: start.Unix(), EndTime: end.Unix(), Status: store.RecalcStatusQueued,
		Avoid: spec.String(),
	})
}

func (s *Service) Get(ctx context.Context, jobID string) (store.RecalcJob, error) {
	if s == nil || s.db == nil {
		return store.RecalcJob{}, errors.New("factor recalc store is required")
	}
	return s.db.GetRecalcJob(ctx, jobID)
}

func (s *Service) List(ctx context.Context, taskID string, statuses []string) ([]store.RecalcJob, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("factor recalc store is required")
	}
	return s.db.ListRecalcJobs(ctx, store.RecalcJobFilter{TaskID: taskID, Statuses: statuses})
}

func (s *Service) Cancel(ctx context.Context, jobID string) (store.RecalcJob, error) {
	if s == nil || s.db == nil {
		return store.RecalcJob{}, errors.New("factor recalc store is required")
	}
	job, err := s.db.UpdateRecalcJob(ctx, jobID, func(job *store.RecalcJob) error {
		switch job.Status {
		case store.RecalcStatusSucceeded, store.RecalcStatusFailed, store.RecalcStatusCancelled:
			return nil
		default:
			job.Status = store.RecalcStatusCancelled
			return nil
		}
	})
	if err != nil {
		return store.RecalcJob{}, err
	}
	if _, pruneErr := s.db.PruneRecalcJobs(ctx, s.cfg.now().UTC(), s.cfg.retention, s.cfg.keepPerTask); pruneErr != nil {
		log.WarnContextf(ctx, "factor_recalc_jobs_prune_failed job_id=%s error=%v", job.JobID, pruneErr)
	}
	return job, nil
}

func (s *Service) selection(ctx context.Context, taskID string, memberKeys, subjects []string) (domain.FactorTask, []domain.MemberDef, []string, error) {
	set, err := s.db.GetTask(ctx, taskID)
	if err != nil {
		return domain.FactorTask{}, nil, nil, err
	}
	if set.Status != domain.TaskStatusEnabled {
		return domain.FactorTask{}, nil, nil, fmt.Errorf("%w: factor task %q is not enabled", store.ErrConflict, set.TaskID)
	}
	members, err := s.db.ListMembers(ctx, set.TaskID, "")
	if err != nil {
		return domain.FactorTask{}, nil, nil, err
	}
	selected, err := domain.SelectEnabledMembers(members, memberKeys)
	if err != nil {
		return domain.FactorTask{}, nil, nil, domain.Invalid(err)
	}
	if len(subjects) > 0 {
		if err := rejectObservedSubset(selected); err != nil {
			return domain.FactorTask{}, nil, nil, domain.Invalid(err)
		}
	}
	resolved, err := s.resolveSubjects(ctx, set, subjects)
	if err != nil {
		return domain.FactorTask{}, nil, nil, err
	}
	return set, selected, resolved, nil
}

// rejectObservedSubset 拒绝对写了 cross_section_history: observed 的成员做标的子集补算：没列出的在册标的正在同步、
// 又不在这次补算的范围里，按历史截面的规则既不在当前截面、也不进历史截面，截面比实时少了这些标的，结果与实时、补算全部标的
// 都不同，又会写回结果数据集。这类成员请补算全部标的（不指定 subjects）。
func rejectObservedSubset(members []domain.MemberDef) error {
	for _, member := range members {
		if member.Factor.ObservedHistory() {
			return fmt.Errorf("成员 %s 写了 cross_section_history: observed，不能只补算部分标的（结果会与实时不同）：请补算全部标的，"+
				"或者只选其他成员", member.Key)
		}
	}
	return nil
}

func (s *Service) resolveSubjects(ctx context.Context, set domain.FactorTask, requested []string) ([]string, error) {
	if s.cfg.subjects == nil {
		return nil, errors.New("Storage subject provider is required to resolve factor task subjects")
	}
	// 任务的标的就是源数据集当前的标的：不指定时取全部，指定时必须都属于源数据集。
	all, err := s.cfg.subjects.ListDatasetSubjects(ctx, set.SpaceID, set.SourceDatasetID)
	if err != nil {
		return nil, fmt.Errorf("list source dataset subjects: %w", err)
	}
	explicit := len(requested) > 0
	if !explicit {
		requested = all
	}
	resolved, err := normalizeSubjects(requested)
	if err != nil {
		return nil, domain.Invalid(err)
	}
	if explicit {
		inDataset := make(map[string]struct{}, len(all))
		for _, subject := range all {
			inDataset[subject] = struct{}{}
		}
		for _, subject := range resolved {
			if _, ok := inDataset[subject]; !ok {
				return nil, domain.Invalidf("subject %q is not in source dataset %s", subject, set.SourceDatasetID)
			}
		}
	}
	return resolved, nil
}

// AlignRange 规整补算区间 [start, end)（真实时间，按真实时间入库）。
//   - 7×24 市场：起点、终点都必须按周期对齐（严格校验，不吸附）。
//   - 有交易时段的市场（A 股）：前端按 7×24 的网格给出的区间会落在午休、收盘后、周末，这里吸附到交易 K 线上：
//     起点取不早于它的第一根交易 K 线的开盘时刻，终点取不晚于它的最近一次收盘时刻；吸附后区间里没有 K 线才报错。
//
// 日线的“开盘时刻”是桶起点 Key（交易日的 UTC 零点），排他终点是 Key + 24h（Axis.FromAxisEnd），
// 都不是 barclock 的真实开收盘；按左闭右开两者自洽。所以日线的 start 要按交易日期给：落在 Key 与真实开盘之间
// （A 股、港股是北京时间 08:00～09:30）的 start 会被当作落在这根的盘中，吸附到下一个交易日。
func AlignRange(spaceID, freq string, start, end time.Time) (time.Time, time.Time, error) {
	if start.IsZero() || end.IsZero() || !start.Before(end) {
		return time.Time{}, time.Time{}, errors.New("recalc start must be before end")
	}
	axis, err := periodclock.AxisFor(spaceID, freq)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	start, end = start.UTC(), end.UTC()
	if periodclock.IsContinuous(spaceID) {
		if _, err := axis.ToAxis(start); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("align recalc start: %w", err)
		}
		if _, err := axis.ToAxis(end); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("align recalc end: %w", err)
		}
		return start, end, nil
	}
	// 起点：收盘不晚于 start 的最后一根之后的那一根；它的开盘早于 start（start 落在这根的盘中）时再往后一根。
	axisStart, err := axis.AxisEnd(start)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("align recalc start: %w", err)
	}
	if open, err := axis.FromAxis(axisStart); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("align recalc start: %w", err)
	} else if open.Before(start) {
		axisStart = axisStart.Add(axis.Step())
	}
	axisEnd, err := axis.AxisEnd(end)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("align recalc end: %w", err)
	}
	if !axisStart.Before(axisEnd) {
		return time.Time{}, time.Time{}, fmt.Errorf("补算区间 [%s, %s) 内没有 %s 的交易 K 线", start.Format(time.RFC3339), end.Format(time.RFC3339), freq)
	}
	if start, err = axis.FromAxis(axisStart); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("align recalc start: %w", err)
	}
	if end, err = axis.FromAxisEnd(axisEnd); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("align recalc end: %w", err)
	}
	return start, end, nil
}

func normalizeSubjects(values []string) ([]string, error) {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, errors.New("subjects contains an empty value")
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result, nil
}
