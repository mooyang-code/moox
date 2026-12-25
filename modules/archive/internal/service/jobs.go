package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/archive/internal/schedule"
	"github.com/mooyang-code/moox/modules/archive/internal/store"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	reconcileDatasetsEvery = 5 * time.Minute
	cleanupEvery           = time.Hour
	vacuumEvery            = 24 * time.Hour
)

// Maintain 是维护定时器（每分钟一次）：回收过期租约；每 5 分钟向 Storage 全量对账数据集清单
// （刷新元数据内存缓存、标记或恢复源数据集缺失、为符合条件的数据集自动补齐归档任务）；
// 每小时清理运行记录；每天回收空闲页。
func (s *Service) Maintain(ctx context.Context) error {
	now := s.clock()
	worker, ok, err := s.store.GetWorker(ctx)
	if err != nil {
		return fmt.Errorf("读取归档 worker 状态失败: %w", err)
	}
	online := ok && workerOnline(worker, now)
	expired, err := s.store.ExpireLeases(ctx, now, online)
	if err != nil {
		return fmt.Errorf("回收过期的运行租约失败: %w", err)
	}
	if expired > 0 {
		log.WarnContextf(ctx, "归档维护：%d 个运行的租约已过期，记为失败（worker 在线：%v）", expired, online)
	}
	s.mu.Lock()
	doReconcile := now.Sub(s.lastReconcile) >= reconcileDatasetsEvery
	doCleanup := now.Sub(s.lastCleanup) >= cleanupEvery
	doVacuum := now.Sub(s.lastVacuum) >= vacuumEvery
	s.mu.Unlock()
	var firstErr error
	if doReconcile {
		if err := s.reconcileDatasets(ctx, now); err != nil {
			firstErr = err
		} else {
			s.mu.Lock()
			s.lastReconcile = now
			s.mu.Unlock()
		}
	}
	if doCleanup {
		removed, err := s.store.CleanupRuns(ctx, now, s.cfg.Run.Retention)
		if err != nil {
			firstErr = err
		} else {
			s.mu.Lock()
			s.lastCleanup = now
			s.mu.Unlock()
			if removed > 0 {
				log.InfoContextf(ctx, "archive maintain: removed %d old runs", removed)
			}
		}
	}
	if doVacuum {
		if err := s.store.IncrementalVacuum(ctx); err != nil {
			firstErr = err
		} else {
			s.mu.Lock()
			s.lastVacuum = now
			s.mu.Unlock()
		}
	}
	return firstErr
}

// isAutoArchivable 报告数据集是否应自动建立归档任务：已激活（active）、时序类型（time_series）、有限保留期（非空且非 forever）。
func isAutoArchivable(ds Dataset) bool {
	if strings.TrimSpace(ds.SpaceID) == "" || strings.TrimSpace(ds.DatasetID) == "" {
		return false
	}
	if !strings.EqualFold(ds.DataKind, timeSeriesKind) || !strings.EqualFold(ds.Status, datasetActive) {
		return false
	}
	retention := strings.TrimSpace(ds.Retention)
	return retention != "" && !strings.EqualFold(retention, "forever")
}

// EnsureIssues 返回最近一次自动补齐归档任务未能处理的问题列表（供指标上报为关注项）；全部补齐或尚未失败时为空。
func (s *Service) EnsureIssues() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ensureIssues) == 0 {
		return nil
	}
	out := make([]string, len(s.ensureIssues))
	copy(out, s.ensureIssues)
	return out
}

func (s *Service) setEnsureIssues(issues []string) {
	s.mu.Lock()
	s.ensureIssues = issues
	s.mu.Unlock()
}

// listDatasetsFailAlertThreshold 是读取 Storage 数据集清单连续失败多少轮后才上报关注项，
// 避免 Storage 短暂抖动或重启时的单次失败立刻触发 critical 告警。
const listDatasetsFailAlertThreshold = 3

var (
	errInvalidTaskParam = errors.New("invalid archive task param")
	errResolveDirName   = errors.New("resolve archive dir name")
)

type createTaskInput struct {
	Dataset      Dataset
	BackfillFrom string
	DirName      string
	Disabled     bool
	Now          time.Time
}

// createTaskForDataset 统一校验并创建归档任务，供手工 CreateArchiveTask 与定时自动补齐共用。
func (s *Service) createTaskForDataset(ctx context.Context, in createTaskInput) (store.Task, error) {
	ds := in.Dataset
	if _, err := schedule.PartitionUnit(ds.Freq); err != nil {
		return store.Task{}, fmt.Errorf("%w: %w", errInvalidTaskParam, err)
	}
	backfill, err := createBackfill(in.BackfillFrom, ds.Retention, in.Now)
	if err != nil {
		return store.Task{}, fmt.Errorf("%w: %w", errInvalidTaskParam, err)
	}
	dirName := strings.TrimSpace(in.DirName)
	if dirName == "" {
		if dirName, err = s.suggestedDirName(ctx, ds.SpaceID, ds); err != nil {
			return store.Task{}, fmt.Errorf("%w: %w", errResolveDirName, err)
		}
	}
	if err := validateDirName(dirName); err != nil {
		return store.Task{}, fmt.Errorf("%w: %w", errInvalidTaskParam, err)
	}
	status := store.StatusEnabled
	if in.Disabled {
		status = store.StatusDisabled
	}
	task := store.Task{
		Purpose: purposeOf(ds), DirName: dirName,
		SpaceID: ds.SpaceID, DatasetID: ds.DatasetID, Freq: ds.Freq,
		BackfillFrom: backfill, Status: status,
	}
	created, err := s.store.CreateTask(ctx, task)
	if err != nil {
		return store.Task{}, err
	}
	s.cacheDataset(ds, in.Now)
	return created, nil
}

// reconcileDatasets 向 Storage 拉取全量数据集清单，一次完成三件事：
//  1. 刷新全部数据集的元数据内存缓存；
//  2. 已有任务的数据集若已从 Storage 删除则置 SourceMissing=true、取消它排队中的运行并清理缓存，重新出现则置回 false（Storage 通信失败时不动 SourceMissing，留待下一分钟重试）；
//  3. 为符合条件但尚未建任务的数据集按默认参数补齐任务（已有含停用的任务跳过，手工删除的任务重建）。
func (s *Service) reconcileDatasets(ctx context.Context, now time.Time) error {
	tasks, _, err := s.store.ListTasks(ctx, "", maxListedTasks, 0)
	if err != nil {
		return fmt.Errorf("列出已有归档任务失败: %w", err)
	}
	existing := make(map[string]store.Task, len(tasks))
	for _, task := range tasks {
		existing[task.SpaceID+"/"+task.DatasetID] = task
	}
	datasets, err := s.datasets.ListDatasets(ctx)
	if err != nil {
		s.mu.Lock()
		s.listDatasetsFailCount++
		fails := s.listDatasetsFailCount
		if fails >= listDatasetsFailAlertThreshold {
			s.ensureIssues = []string{"读取 Storage 数据集清单失败（详见 archive-mgr 日志）"}
		}
		s.mu.Unlock()
		log.WarnContextf(ctx, "归档维护：对账读取 Storage 数据集清单失败（连续第 %d 次）: %v", fails, err)
		return fmt.Errorf("读取 Storage 数据集清单失败: %w", err)
	}
	s.mu.Lock()
	s.listDatasetsFailCount = 0
	s.mu.Unlock()

	present := make(map[string]bool, len(datasets))
	candidates := make([]Dataset, 0, len(datasets))
	seen := make(map[string]struct{}, len(datasets))
	for _, ds := range datasets {
		ds.SpaceID = strings.TrimSpace(ds.SpaceID)
		ds.DatasetID = strings.TrimSpace(ds.DatasetID)
		if ds.SpaceID == "" || ds.DatasetID == "" {
			continue
		}
		key := ds.SpaceID + "/" + ds.DatasetID
		present[key] = true
		s.cacheDataset(ds, now)
		if task, has := existing[key]; has {
			if task.SourceMissing {
				if err := s.store.ClearSourceMissing(ctx, task.SpaceID, task.DatasetID); err != nil {
					return err
				}
				log.InfoContextf(ctx, "归档维护：数据集 %s/%s 已重新出现，恢复跟随", task.SpaceID, task.DatasetID)
			}
			continue
		}
		if !isAutoArchivable(ds) {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		candidates = append(candidates, ds)
	}
	for _, task := range tasks {
		key := task.SpaceID + "/" + task.DatasetID
		if present[key] {
			continue
		}
		s.evictDataset(task.SpaceID, task.DatasetID)
		// 已标记的任务每轮也调一次：worker 重启会把运行中的运行退回排队，这样的运行同样领不走，要一并取消。
		cancelled, err := s.store.MarkSourceMissing(ctx, task.SpaceID, task.DatasetID, now)
		if err != nil {
			return err
		}
		if !task.SourceMissing || cancelled > 0 {
			log.WarnContextf(ctx, "归档维护：数据集 %s/%s 在 Storage 中不存在，已标记并暂停跟随，取消排队中的运行 %d 条", task.SpaceID, task.DatasetID, cancelled)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].SpaceID+"/"+candidates[i].DatasetID < candidates[j].SpaceID+"/"+candidates[j].DatasetID
	})
	var issues []string
	for _, ds := range candidates {
		if issue := s.ensureDatasetTask(ctx, ds, now); issue != "" {
			issues = append(issues, issue)
		}
	}
	s.setEnsureIssues(issues)
	return nil
}

// ensureDatasetTask 为单个符合条件的数据集按默认参数创建归档任务；成功或并发已创建时返回空串，失败返回稳定的关注项描述。
func (s *Service) ensureDatasetTask(ctx context.Context, ds Dataset, now time.Time) string {
	key := ds.SpaceID + "/" + ds.DatasetID
	created, err := s.createTaskForDataset(ctx, createTaskInput{
		Dataset: ds,
		Now:     now,
	})
	var taken *store.DirNameTakenError
	if errors.As(err, &taken) {
		// 同一市场同一周期可以有多个数据集，建议目录名会相同：后来的加上数据集 ID，不用人工处理。
		created, err = s.createTaskForDataset(ctx, createTaskInput{
			Dataset: ds,
			DirName: uniqueDirName(taken.DirName, ds.DatasetID),
			Now:     now,
		})
	}
	if err != nil {
		switch {
		case errors.As(err, &taken):
			log.WarnContextf(ctx, "归档维护：自动补齐 %s 失败: %v", key, err)
			return fmt.Sprintf("%s：目录名 %s 已被 %s 使用", key, taken.DirName, taken.DatasetID)
		case errors.Is(err, store.ErrConflict):
			return ""
		case errors.Is(err, errResolveDirName):
			log.WarnContextf(ctx, "归档维护：自动补齐 %s 解析建议目录名失败: %v", key, err)
			return fmt.Sprintf("%s：读取源数据集失败（详见 archive-mgr 日志）", key)
		case errors.Is(err, errInvalidTaskParam):
			cause := unwrapCause(err)
			log.WarnContextf(ctx, "归档维护：自动补齐 %s 失败: %v", key, cause)
			return fmt.Sprintf("%s：%s", key, cause.Error())
		default:
			log.WarnContextf(ctx, "归档维护：自动补齐 %s 写库失败: %v", key, err)
			return fmt.Sprintf("%s：创建归档任务失败（详见 archive-mgr 日志）", key)
		}
	}
	log.InfoContextf(ctx, "归档维护：已自动补齐归档任务 %s（目录 %s/%s）", key, created.Purpose, created.DirName)
	return ""
}

// unwrapCause 去掉外层分类哨兵前缀，保留面向调用方或关注项的原始中文错误说明。
func unwrapCause(err error) error {
	type multiUnwrap interface{ Unwrap() []error }
	if multi, ok := err.(multiUnwrap); ok {
		parts := multi.Unwrap()
		if len(parts) > 1 {
			return parts[1]
		}
	}
	return err
}
