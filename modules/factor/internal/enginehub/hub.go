// Package enginehub is moox-factor-mgr's side of the compute engine contract:
// it records which engine process is current, keeps the latest heartbeat, assembles the
// hashed catalog snapshot and hands recalc jobs to the engine.
package enginehub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/store"
	"trpc.group/trpc-go/trpc-go/log"
)

// ErrLeaseConflict 表示调用方不是当前登记的引擎进程：另一个 engine_id 的引擎还在心跳，或者调用方已被重启后的新进程顶替。
var ErrLeaseConflict = errors.New("因子引擎已由另一个引擎进程登记")

// Store is the catalog and job storage the hub reads from.
type Store interface {
	ListTasks(ctx context.Context) ([]domain.FactorTask, error)
	GetTask(ctx context.Context, taskID string) (domain.FactorTask, error)
	ListMembers(ctx context.Context, taskID, status string) ([]domain.TaskMember, error)
	PullRecalcJob(ctx context.Context, now time.Time, skipTasks map[string]bool) (store.RecalcJob, bool, error)
	ReportRecalcProgress(ctx context.Context, jobID string, progress int64, status, errText string, defaultFilled map[string][]store.TimeRange, now time.Time) (store.RecalcJob, error)
	GetRecalcJob(ctx context.Context, jobID string) (store.RecalcJob, error)
	PruneRecalcJobs(ctx context.Context, now time.Time, retention time.Duration, keepPerTask int) (int64, error)
}

const DefaultEngineLeaseTTL = 45 * time.Second

type Option func(*Hub)

// WithEngineLeaseTTL 设置心跳的新鲜期：超过这个时长没有心跳，引擎显示为离线，别的 engine_id 也可以登记。
func WithEngineLeaseTTL(ttl time.Duration) Option { return func(h *Hub) { h.engineTTL = ttl } }

// WithRecalcHistoryRetention 设置已完结补算作业的触发清理策略（保留窗口与每任务上限）。
func WithRecalcHistoryRetention(retention time.Duration, keepPerTask int) Option {
	return func(h *Hub) {
		h.recalcRetention = retention
		h.recalcKeepPerTask = keepPerTask
	}
}

type Hub struct {
	store             Store
	engineTTL         time.Duration
	recalcRetention   time.Duration
	recalcKeepPerTask int
	now               func() time.Time

	mu    sync.Mutex
	ready map[string]bool
	// seeding 是正在历史补齐的（空间、数据集、频率）：任务的源数据集在里面，目录快照里该任务的 SourceSeeding 为真。
	seeding map[seedKey]int
	engine  *engineState
	// onHeartbeat 在每次心跳被接受后调用（锁外）：因子管理服务据此立刻刷新因子数据集指标并补报。
	onHeartbeat func()
	// heartbeats 保存最近一次心跳（离线告警用），persisted 是最近一次落库的内容。
	heartbeats HeartbeatStore
	persisted  store.EngineHeartbeat
}

// OnHeartbeat 登记每次心跳被接受后调用的函数。
func (h *Hub) OnHeartbeat(hook func()) {
	h.mu.Lock()
	h.onHeartbeat = hook
	h.mu.Unlock()
}

type engineState struct {
	identity domain.EngineIdentity
	status   domain.EngineStatus
	lastSeen time.Time
}

func New(db Store, options ...Option) *Hub {
	h := &Hub{
		store:             db,
		engineTTL:         DefaultEngineLeaseTTL,
		recalcRetention:   store.DefaultRecalcJobRetention,
		recalcKeepPerTask: store.DefaultRecalcJobKeepPerTask,
		now:               time.Now,
		ready:             make(map[string]bool),
	}
	for _, option := range options {
		if option != nil {
			option(h)
		}
	}
	return h
}

// Heartbeat 登记当前引擎进程并记下它上报的状态。系统只有一个引擎：同一 engine_id 换了 boot_id 就是它重启了，
// 新进程立刻顶替旧进程，不用等旧心跳过期。另一个 engine_id 在当前引擎心跳还新鲜时来心跳，说明误起了第二个引擎，
// 以 ErrLeaseConflict 拒绝（它的 /readyz 会显示 lease_conflict，提示停掉多余的那个）。
func (h *Hub) Heartbeat(ctx context.Context, id domain.EngineIdentity, status domain.EngineStatus) (time.Duration, error) {
	if id.EngineID == "" {
		return 0, errors.New("engine_id is required")
	}
	now := h.now().UTC()
	h.mu.Lock()
	if h.engine != nil && h.engine.identity.EngineID != id.EngineID && now.Before(h.engine.lastSeen.Add(h.engineTTL)) {
		h.mu.Unlock()
		return 0, fmt.Errorf("%w: %s (boot %s)", ErrLeaseConflict, h.engine.identity.EngineID, h.engine.identity.BootID)
	}
	h.engine = &engineState{identity: id, status: status, lastSeen: now}
	hook, ttl := h.onHeartbeat, h.engineTTL
	h.mu.Unlock()
	if err := h.persistHeartbeat(ctx, id, now); err != nil {
		log.WarnContextf(ctx, "factor engine heartbeat not persisted: %v", err)
	}
	if hook != nil {
		hook()
	}
	return ttl, nil
}

// SetResultReady records whether a set's result dataset accepted its columns
// in the latest reconciliation; the engine only computes ready sets.
func (h *Hub) SetResultReady(taskID string, ready bool) {
	h.mu.Lock()
	if ready {
		h.ready[taskID] = true
	} else {
		delete(h.ready, taskID)
	}
	h.mu.Unlock()
}

type seedKey struct{ space, dataset, freq string }

// SetHistorySeeds 设置正在历史补齐的（空间、数据集、频率），整体替换；目录快照据此给任务标 SourceSeeding。
func (h *Hub) SetHistorySeeds(keys []store.SeedKey) {
	next := make(map[seedKey]int, len(keys))
	for _, key := range keys {
		next[seedKey{key.SpaceID, key.DatasetID, key.Freq}] = key.ReleasedBars
	}
	h.mu.Lock()
	h.seeding = next
	h.mu.Unlock()
}

// sourceSeeding 报告任务的源数据集是否还要等历史补齐。lookback 是同一数据源上全部启用任务的最大回看：
// 引擎按数据源共用本地数据与覆盖检查，只跟进本地区间内的改动，所以已放行的根数装不下时整个源一起等补齐结束。
func (h *Hub) sourceSeeding(set domain.FactorTask, lookback int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	released, seeding := h.seeding[sourceKey(set)]
	return seeding && lookback > released
}

func sourceKey(set domain.FactorTask) seedKey {
	return seedKey{set.SpaceID, set.SourceDatasetID, set.Freq}
}

// Engine returns the manager's view of the lease holder and its last status.
// ok is false before the first heartbeat. 各任务的滞后由引擎按交易 K 线根数算好（休市不算滞后），引擎在线时原样使用：
// 管理端不再用当前时间减最后一期的开始时间，那样 A 股午休、周末会显示成滞后。引擎离线时见 withOfflineLag。
func (h *Hub) Engine(ctx context.Context) (domain.EngineInfo, domain.EngineStatus, bool, error) {
	now := h.now().UTC()
	h.mu.Lock()
	state := h.engine
	h.mu.Unlock()
	if state == nil {
		return domain.EngineInfo{}, domain.EngineStatus{}, false, nil
	}
	hash, _, _, _, err := h.Snapshot(ctx, "")
	if err != nil {
		return domain.EngineInfo{}, domain.EngineStatus{}, false, err
	}
	status := state.status
	status.RecentRuns = h.withOfflineLag(state, now)
	info := domain.EngineInfo{
		EngineIdentity: state.identity, Online: now.Before(state.lastSeen.Add(h.engineTTL)),
		LastHeartbeatAt: state.lastSeen, CatalogHash: status.CatalogHash, CatalogSyncedAt: status.CatalogSyncedAt,
		CatalogInSync: status.CatalogHash != "" && status.CatalogHash == hash,
	}
	return info, status, true, nil
}

// LatestRun returns the engine's most recent live period of one set.
func (h *Hub) LatestRun(taskID string) domain.TaskRunSummary {
	now := h.now().UTC()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.engine != nil {
		for _, run := range h.withOfflineLag(h.engine, now) {
			if run.TaskID == taskID {
				return run
			}
		}
	}
	return domain.TaskRunSummary{TaskID: taskID}
}

// withOfflineLag 返回引擎上报的各任务运行摘要。引擎心跳已过期（离线）时，滞后停在最后一次心跳的值不再增长，
// 任务会一直显示“已追平”：这时把离线时长按秒加到滞后上（相当于按名义周期估算离线期间落下的根数；引擎离线本身就是异常，
// 不再区分休市）。
func (h *Hub) withOfflineLag(state *engineState, now time.Time) []domain.TaskRunSummary {
	runs := state.status.RecentRuns
	if now.Before(state.lastSeen.Add(h.engineTTL)) {
		return runs
	}
	offline := int64(now.Sub(state.lastSeen) / time.Second)
	out := make([]domain.TaskRunSummary, len(runs))
	for i, run := range runs {
		run.LagSeconds += offline
		out[i] = run
	}
	return out
}

// holdsLease 要求 engine_id 与 boot_id 都和当前登记的进程一致且心跳新鲜：同一 engine_id 的新进程顶替后，
// 旧进程残留的请求（Pull/Report 等）不能再推进或完成作业。
func (h *Hub) holdsLease(id domain.EngineIdentity, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.engine != nil && h.engine.identity.EngineID == id.EngineID && h.engine.identity.BootID == id.BootID &&
		now.Before(h.engine.lastSeen.Add(h.engineTTL))
}

// HoldsLease 报告 id 是否是当前登记的引擎进程（冻结参数等只允许它调用）。
func (h *Hub) HoldsLease(id domain.EngineIdentity) bool { return h.holdsLease(id, h.now().UTC()) }

func (h *Hub) isReady(taskID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ready[taskID]
}
