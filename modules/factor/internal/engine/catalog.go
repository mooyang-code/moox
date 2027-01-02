package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/mooyang-code/moox/modules/factor/internal/trigger"
	"github.com/mooyang-code/moox/packages/events"
)

// CatalogCache is the engine's copy of the manager's enabled sets. It is
// replaced atomically on every changed sync, persisted so a restart works
// while the manager is unreachable, and keeps serving the last snapshot when
// syncs fail (computing with a stale snapshot is safe, see the split design).
type CatalogCache struct {
	stateFile string
	registry  *events.Registry
	now       func() time.Time

	mu             sync.RWMutex
	loaded         bool
	hash           string
	sets           []domain.EngineTask
	existing       []string
	syncedAt       time.Time
	syncErrorSince time.Time
	syncError      string
}

type catalogState struct {
	Hash            string              `json:"hash"`
	SyncedAt        time.Time           `json:"synced_at"`
	Tasks           []domain.EngineTask `json:"tasks"`
	ExistingTaskIDs []string            `json:"existing_task_ids,omitempty"`
}

func NewCatalogCache(stateFile string) (*CatalogCache, error) {
	registry, err := events.DefaultRegistry()
	if err != nil {
		return nil, err
	}
	return &CatalogCache{stateFile: stateFile, registry: registry, now: time.Now}, nil
}

// Load restores the snapshot saved by the last successful sync. It reports
// false when no snapshot was saved yet.
func (c *CatalogCache) Load() (bool, error) {
	raw, err := os.ReadFile(c.stateFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read engine catalog: %w", err)
	}
	var state catalogState
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil {
		return false, fmt.Errorf("decode engine catalog %s: %w", c.stateFile, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("decode engine catalog %s: trailing JSON tokens", c.stateFile)
	}
	existing := append([]string(nil), state.ExistingTaskIDs...)
	sort.Strings(existing)
	c.mu.Lock()
	c.loaded, c.hash, c.sets, c.syncedAt = true, state.Hash, compileTasks(sortTasks(state.Tasks)), state.SyncedAt
	c.existing = existing
	c.mu.Unlock()
	return true, nil
}

// Apply installs a sync result. The snapshot is persisted before it becomes
// visible, so a failure leaves the previous snapshot in place; definitions are
// compiled when the snapshot is installed (设计 8). changed reports whether the set of factor tasks changed.
func (c *CatalogCache) Apply(snapshot CatalogSnapshot) (bool, error) {
	now := c.now().UTC()
	if snapshot.NotModified {
		c.mu.Lock()
		c.syncedAt, c.syncErrorSince, c.syncError = now, time.Time{}, ""
		c.mu.Unlock()
		return false, nil
	}
	sets := sortTasks(snapshot.Tasks)
	existing := append([]string(nil), snapshot.ExistingTaskIDs...)
	sort.Strings(existing)
	if err := c.persist(catalogState{
		Hash:            snapshot.Hash,
		SyncedAt:        now,
		Tasks:           sets,
		ExistingTaskIDs: existing,
	}); err != nil {
		return false, err
	}
	sets = compileTasks(sets)
	c.mu.Lock()
	changed := !sameTaskIDs(c.sets, sets)
	c.loaded, c.hash, c.sets = true, snapshot.Hash, sets
	c.existing = existing
	c.syncedAt, c.syncErrorSince, c.syncError = now, time.Time{}, ""
	c.mu.Unlock()
	return changed, nil
}

// MarkSyncFailed records a failed sync; the current snapshot stays in use.
func (c *CatalogCache) MarkSyncFailed(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.syncErrorSince.IsZero() {
		c.syncErrorSince = c.now().UTC()
	}
	c.syncError = err.Error()
}

func (c *CatalogCache) Loaded() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.loaded
}

// CatalogStatus is what the engine reports about its snapshot.
type CatalogStatus struct {
	Loaded         bool
	Hash           string
	SyncedAt       time.Time
	SyncErrorSince time.Time
	SyncError      string
	Tasks          int
}

func (c *CatalogCache) Status() CatalogStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return CatalogStatus{
		Loaded: c.loaded, Hash: c.hash, SyncedAt: c.syncedAt,
		SyncErrorSince: c.syncErrorSince, SyncError: c.syncError, Tasks: len(c.sets),
	}
}

// Tasks 返回快照里全部任务（成员是副本）。
func (c *CatalogCache) Tasks() []domain.EngineTask {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]domain.EngineTask, 0, len(c.sets))
	for _, set := range c.sets {
		copied := set
		copied.Members = append([]domain.MemberDef(nil), set.Members...)
		out = append(out, copied)
	}
	return out
}

// TaskIDs lists the enabled sets of the snapshot.
func (c *CatalogCache) TaskIDs() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ids := make([]string, 0, len(c.sets))
	for _, set := range c.sets {
		ids = append(ids, set.Task.TaskID)
	}
	return ids
}

// ExistingTaskIDs 返回管理端库中当前存在的全部因子任务 ID（含未启用任务）；
// ok 为 false 表示尚未加载过目录快照。
func (c *CatalogCache) ExistingTaskIDs() ([]string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.loaded {
		return nil, false
	}
	return append([]string(nil), c.existing...), true
}

// EnabledTasksByDataset implements trigger.TaskLocator from the snapshot: every
// enabled set over the source dataset (各策略实例的私有任务可以共用一个源数据集). A missing
// snapshot is a transient infrastructure condition so the event is retried
// rather than dropped; sets whose result dataset is not ready are returned
// with ResultReady false and retried by the caller.
func (c *CatalogCache) EnabledTasksByDataset(_ context.Context, spaceID, datasetID, freq string) ([]domain.EngineTask, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.loaded {
		return nil, fmt.Errorf("%w: factor catalog has not been loaded", storageio.ErrInfra)
	}
	var out []domain.EngineTask
	for _, set := range c.sets {
		if set.Task.SpaceID != spaceID || set.Task.SourceDatasetID != datasetID || set.Task.Freq != freq {
			continue
		}
		copied := set
		copied.Members = append([]domain.MemberDef(nil), set.Members...)
		out = append(out, copied)
	}
	return out, nil
}

// EnabledTask implements trigger.TaskLocator: the enabled set with this id.
func (c *CatalogCache) EnabledTask(_ context.Context, taskID string) (domain.EngineTask, bool, error) {
	set, lookup := c.TaskByID(taskID)
	switch lookup {
	case TaskFound:
		return set, true, nil
	case TaskNotReady:
		return domain.EngineTask{}, false, fmt.Errorf("%w: factor task %s is not ready", storageio.ErrInfra, taskID)
	}
	return domain.EngineTask{}, false, nil
}

// TaskLookup 是按任务 ID 查目录的结果。
type TaskLookup int

const (
	// TaskFound：任务已启用且结果数据集就绪。
	TaskFound TaskLookup = iota
	// TaskNotReady：目录尚未加载，或任务的结果数据集还没就绪：本轮等待，不能当作任务已经不存在。
	TaskNotReady
	// TaskGone：目录已加载且里面没有这个启用的任务。
	TaskGone
)

// TaskByID 按任务 ID 取快照里的任务（含因子）。空洞恢复用它在补算执行器的锁内重新取得最新的任务与因子定义。
func (c *CatalogCache) TaskByID(taskID string) (domain.EngineTask, TaskLookup) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.loaded {
		return domain.EngineTask{}, TaskNotReady
	}
	for _, set := range c.sets {
		if set.Task.TaskID != taskID {
			continue
		}
		if !set.ResultReady {
			return domain.EngineTask{}, TaskNotReady
		}
		copied := set
		copied.Members = append([]domain.MemberDef(nil), set.Members...)
		return copied, TaskFound
	}
	return domain.EngineTask{}, TaskGone
}

// FilterSubjects renders the collector period subjects of the snapshot's sets.
func (c *CatalogCache) FilterSubjects(context.Context) ([]string, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	filters := make([]string, 0, len(c.sets))
	for _, set := range c.sets {
		subject, err := c.registry.RenderSubject(events.DatasetPeriodCompleted, set.Task.SpaceID, set.Task.SourceDatasetID)
		if err != nil {
			return nil, fmt.Errorf("render collector period subject for set %s: %w", set.Task.TaskID, err)
		}
		filters = append(filters, subject)
	}
	return trigger.NormalizeFilters(filters), nil
}

// compileTasks 编译快照里的全部定义，填充派生字段（类型、输入列、输出列、回看）。编译失败（mgr 与引擎的 expr
// 版本不一致时才会出现）的定义原样保留，由流水线在计算时按该因子失败处理（设计 7.6），不影响同任务的其他因子。
func compileTasks(sets []domain.EngineTask) []domain.EngineTask {
	out := make([]domain.EngineTask, len(sets))
	for i, set := range sets {
		out[i] = set
		out[i].Members = CompileMembers(set.Members)
	}
	return out
}

// CompileMembers 编译一组成员的定义；编译失败的定义原样返回。
func CompileMembers(members []domain.MemberDef) []domain.MemberDef {
	out := make([]domain.MemberDef, len(members))
	for i, member := range members {
		out[i] = member
		if compiled, err := domain.CompileDefinition(member.Factor); err == nil {
			out[i].Factor = compiled
		}
	}
	return out
}

func (c *CatalogCache) persist(state catalogState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode engine catalog: %w", err)
	}
	dir := filepath.Dir(c.stateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create engine catalog directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".catalog-*.json")
	if err != nil {
		return fmt.Errorf("create engine catalog temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write engine catalog: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync engine catalog: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close engine catalog: %w", err)
	}
	if err := os.Rename(tmp.Name(), c.stateFile); err != nil {
		return fmt.Errorf("install engine catalog: %w", err)
	}
	return nil
}

func sortTasks(sets []domain.EngineTask) []domain.EngineTask {
	out := append([]domain.EngineTask(nil), sets...)
	sort.Slice(out, func(i, j int) bool { return out[i].Task.TaskID < out[j].Task.TaskID })
	return out
}

func sameTaskIDs(left, right []domain.EngineTask) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].Task.TaskID != right[i].Task.TaskID || left[i].Task.SourceDatasetID != right[i].Task.SourceDatasetID {
			return false
		}
	}
	return true
}

var _ trigger.TaskLocator = (*CatalogCache)(nil)

// Task returns one task of the snapshot.
func (c *CatalogCache) Task(taskID string) (domain.EngineTask, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.loaded {
		return domain.EngineTask{}, errors.New("factor catalog is not available: the manager is unreachable and no snapshot was saved")
	}
	for _, set := range c.sets {
		if set.Task.TaskID == taskID {
			return set, nil
		}
	}
	return domain.EngineTask{}, fmt.Errorf("factor task %q is not enabled in the catalog", taskID)
}
