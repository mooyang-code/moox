package app

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/archive/internal/worker/config"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/dataapi"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/export"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/manager"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/runner"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/source"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/staging"
	archivepb "github.com/mooyang-code/moox/modules/archive/proto/archivegen"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

type fakeManager struct {
	mu                sync.Mutex
	heartbeat         *archivepb.ArchiveWorkerHeartbeatRsp
	heartbeatErr      error
	followTasks       []*archivepb.FollowTask
	listFollowErr     error
	listFollowReqs    []*archivepb.ListFollowTasksReq
	followReports     []*archivepb.ReportFollowResultReq
	reportFollowErrs  []error
	reportFollowCalls int
	followReported    chan struct{}
	assignments       []*archivepb.RunAssignment
	pullErr           error
	progressStop      bool
	completeErrs      []error
	heartbeats        []*archivepb.ArchiveWorkerHeartbeatReq
	pulls             []*archivepb.PullArchiveRunReq
	progresses        []*archivepb.ReportArchiveRunProgressReq
	completes         []*archivepb.CompleteArchiveRunReq
	completeCalls     int
	completed         chan struct{}
	pullGate          chan struct{} // 非空时 Pull 阻塞到它被关闭
	pullEntered       chan struct{} // Pull 进入时发出信号
	hbGate            chan struct{} // 非空时首次 Heartbeat 阻塞到它被关闭
	hbEntered         chan struct{} // 首次 Heartbeat 进入时发出信号
	hbInFlight        int
	hbMaxInFlight     int
	listFollowGate    chan struct{} // 非空时 ListFollowTasks 阻塞到它被关闭
	listFollowEntered chan struct{} // ListFollowTasks 进入时发出信号
}

func newFakeManager() *fakeManager {
	return &fakeManager{
		heartbeat:      &archivepb.ArchiveWorkerHeartbeatRsp{},
		completed:      make(chan struct{}, 16),
		followReported: make(chan struct{}, 16),
	}
}

func (f *fakeManager) Heartbeat(_ context.Context, req *archivepb.ArchiveWorkerHeartbeatReq) (*archivepb.ArchiveWorkerHeartbeatRsp, error) {
	f.mu.Lock()
	f.hbInFlight++
	if f.hbInFlight > f.hbMaxInFlight {
		f.hbMaxInFlight = f.hbInFlight
	}
	gate, entered := f.hbGate, f.hbEntered
	f.hbGate, f.hbEntered = nil, nil
	f.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer func() {
		f.hbInFlight--
		f.mu.Unlock()
	}()
	f.heartbeats = append(f.heartbeats, req)
	return f.heartbeat, f.heartbeatErr
}

func (f *fakeManager) ListFollowTasks(_ context.Context, req *archivepb.ListFollowTasksReq) (*archivepb.ListFollowTasksRsp, error) {
	f.mu.Lock()
	gate, entered := f.listFollowGate, f.listFollowEntered
	f.listFollowGate, f.listFollowEntered = nil, nil
	f.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listFollowReqs = append(f.listFollowReqs, req)
	if f.listFollowErr != nil {
		return nil, f.listFollowErr
	}
	return &archivepb.ListFollowTasksRsp{Tasks: append([]*archivepb.FollowTask(nil), f.followTasks...)}, nil
}

func (f *fakeManager) ReportFollowResult(_ context.Context, req *archivepb.ReportFollowResultReq) (*archivepb.ReportFollowResultRsp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reportFollowCalls++
	if len(f.reportFollowErrs) > 0 {
		err := f.reportFollowErrs[0]
		f.reportFollowErrs = f.reportFollowErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	f.followReports = append(f.followReports, req)
	select {
	case f.followReported <- struct{}{}:
	default:
	}
	return &archivepb.ReportFollowResultRsp{}, nil
}

func (f *fakeManager) Pull(_ context.Context, req *archivepb.PullArchiveRunReq) (*archivepb.PullArchiveRunRsp, error) {
	f.mu.Lock()
	gate, entered := f.pullGate, f.pullEntered
	f.pullEntered = nil
	f.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls = append(f.pulls, req)
	if f.pullErr != nil {
		return nil, f.pullErr
	}
	out := f.assignments
	f.assignments = nil
	return &archivepb.PullArchiveRunRsp{Runs: out}, nil
}

func (f *fakeManager) Progress(_ context.Context, req *archivepb.ReportArchiveRunProgressReq) (*archivepb.ReportArchiveRunProgressRsp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.progresses = append(f.progresses, req)
	return &archivepb.ReportArchiveRunProgressRsp{Cancelled: f.progressStop}, nil
}

func (f *fakeManager) Complete(_ context.Context, req *archivepb.CompleteArchiveRunReq) (*archivepb.CompleteArchiveRunRsp, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalls++
	if len(f.completeErrs) > 0 {
		err := f.completeErrs[0]
		f.completeErrs = f.completeErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	f.completes = append(f.completes, req)
	f.completed <- struct{}{}
	return &archivepb.CompleteArchiveRunRsp{}, nil
}

type fakeSource struct {
	mu       sync.Mutex
	rows     []staging.Row
	block    bool          // 读取一直阻塞到运行被取消
	readGate chan struct{} // 非空时 ReadRange 阻塞到它被关闭（或 ctx 取消）
	delay    time.Duration // 每次读取的耗时
	active   int
	maxAct   int
	calls    int
}

func (f *fakeSource) Columns(context.Context, string, string) ([]staging.Column, error) {
	return []staging.Column{{Name: "close", Type: staging.TypeDouble}}, nil
}

func (f *fakeSource) ReadRange(ctx context.Context, req source.Range) (source.Page, error) {
	f.mu.Lock()
	f.active++
	f.calls++
	if f.active > f.maxAct {
		f.maxAct = f.active
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
	}()
	if f.block {
		<-ctx.Done()
		return source.Page{}, ctx.Err()
	}
	f.mu.Lock()
	gate := f.readGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return source.Page{}, ctx.Err()
		}
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	var out []staging.Row
	for _, row := range f.rows {
		if !row.DataTime.Before(req.Start) && row.DataTime.Before(req.End) {
			out = append(out, row)
		}
	}
	return source.Page{Rows: out, Bytes: int64(100 * len(out))}, nil
}

type instantPacer struct{}

func (instantPacer) AllowedAt(t time.Time) time.Time            { return t }
func (instantPacer) WaitTurn(context.Context) error             { return nil }
func (instantPacer) Throttle(context.Context, int64) error      { return nil }
func (instantPacer) Sleep(context.Context, time.Duration) error { return nil }
func (instantPacer) Interval() time.Duration                    { return 0 }

type harness struct {
	t     *testing.T
	app   *App
	mgr   *fakeManager
	src   *fakeSource
	store *staging.Store
	root  string
	cfg   *config.Config
	now   time.Time
	free  uint64
	// diskErr 非空时 DiskUsage 返回它（模拟 statfs 失败）。
	diskErr error
	slept   []time.Duration
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	store, err := staging.Open(filepath.Join(root, ".state", "staging.db"), staging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &harness{t: t, mgr: newFakeManager(), src: &fakeSource{}, store: store, root: root, cfg: config.Default(), now: time.Date(2026, 10, 17, 1, 4, 43, 0, time.UTC), free: 100 << 30}
	h.cfg.Worker.WorkerID, h.cfg.Worker.RootDir = "w1", root
	files := export.Files{Root: root}
	r := &runner.Runner{Source: h.src, Staging: store, Files: files, Pace: instantPacer{}, PageRows: 2000, Now: func() time.Time { return h.now }, ReadAttempts: 1}
	h.app = New(Options{
		Config: h.cfg, Manager: h.mgr, Runner: r, Staging: store, Files: files, Version: "test",
		Now: func() time.Time { return h.now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			h.slept = append(h.slept, d)
			h.now = h.now.Add(d)
			return ctx.Err()
		},
		DiskUsage: func(string) (uint64, uint64, uint64, error) {
			if h.diskErr != nil {
				return 0, 0, 0, h.diskErr
			}
			return 200 << 30, 90 << 30, h.free, nil
		},
	})
	return h
}

func assignment(runID string, mutate func(*archivepb.RunAssignment)) *archivepb.RunAssignment {
	a := &archivepb.RunAssignment{
		RunId: runID, LeaseToken: "tok-" + runID, Kind: "follow",
		Task: &archivepb.TaskSpec{
			SpaceId: "crypto", DatasetId: "ds_1m", Purpose: "collect", DirName: "kline-1m", TaskId: "1", Frequency: "1m", PartitionUnit: "day",
			Retention: "168h", AllowedLatenessSeconds: 900, SpaceTz: "UTC", StagingRetentionSeconds: 72 * 3600,
		},
		StartedAt: rfcMillis("2026-10-17T01:04:43Z"), ScheduledAt: rfcMillis("2026-10-17T01:04:43Z"),
	}
	if mutate != nil {
		mutate(a)
	}
	return a
}

func (h *harness) waitComplete() *archivepb.CompleteArchiveRunReq {
	h.t.Helper()
	select {
	case <-h.mgr.completed:
	case <-time.After(20 * time.Second):
		h.t.Fatal("等待 CompleteArchiveRun 超时")
	}
	h.mgr.mu.Lock()
	defer h.mgr.mu.Unlock()
	return h.mgr.completes[len(h.mgr.completes)-1]
}

func (h *harness) idle() {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(h.app.runningIDs()) > 0 {
		if time.Now().After(deadline) {
			h.t.Fatal("运行没有结束")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// canPull 调用一次领取，报告它是否真的向 mgr 发出了领取请求。
func (h *harness) canPull(ctx context.Context) bool {
	h.mgr.mu.Lock()
	before := len(h.mgr.pulls)
	h.mgr.mu.Unlock()
	h.app.PullOnce(ctx)
	h.mgr.mu.Lock()
	defer h.mgr.mu.Unlock()
	return len(h.mgr.pulls) > before
}

func TestHeartbeatReportsStateAndAppliesTheManagersInstructions(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.GatewayClient.HostID = "factor"
	cancelled := false
	h.app.mu.Lock()
	h.app.running["r1"] = &activeRun{assignment: assignment("r1", nil), cancel: func() { cancelled = true }}
	h.app.mu.Unlock()
	h.mgr.heartbeat = &archivepb.ArchiveWorkerHeartbeatRsp{CancelRunIds: []string{"r1", "ghost"},
		Tasks: []*archivepb.TaskRef{{SpaceId: "crypto", DatasetId: "ds_1m", TaskId: "7"}}}
	tasks := h.app.heartbeatOnce(ctx, true)
	req := h.mgr.heartbeats[0]
	if req.GetWorkerId() != "w1" || req.GetHostId() != "factor" || req.GetVersion() != "test" || req.GetRootDir() != h.root || req.GetDiskTotalBytes() != 200<<30 ||
		req.GetDiskFreeBytes() != 100<<30 || req.GetDiskUsedBytes() != 90<<30 || req.GetMinFreeBytes() != uint64(h.cfg.Worker.MinFreeBytes) || h.cfg.Worker.MinFreeBytes <= 0 ||
		req.GetClaimPaused() || len(req.GetRunningRunIds()) != 1 || !strings.Contains(req.GetPacingJson(), "max_concurrent_runs") || !req.GetIncludeTasks() {
		t.Fatalf("heartbeat = %v", req)
	}
	if !cancelled || !h.app.running["r1"].stop.Load() {
		t.Fatal("mgr 要求取消的运行应被取消")
	}
	if len(tasks) != 1 || tasks["crypto/ds_1m"] != "7" {
		t.Fatalf("tasks=%v", tasks)
	}
	h.mgr.heartbeat = &archivepb.ArchiveWorkerHeartbeatRsp{}
	if tasks := h.app.heartbeatOnce(ctx, false); tasks == nil || len(tasks) != 0 {
		t.Fatalf("没有任务时应拿到空列表: %v", tasks)
	}
	if h.mgr.heartbeats[1].GetIncludeTasks() {
		t.Fatal("常规心跳不应设置 include_tasks")
	}
	if h.app.Snapshot().DiskInsufficient {
		t.Fatal("可用空间高于下限时不算磁盘不足")
	}
	// 可用空间低于下限：worker 记为磁盘不足、停止领取，心跳带上 claim_paused（页面直接用它，不再按下限自己推算）。
	h.free = 1 << 30
	h.app.heartbeatOnce(ctx, false)
	if last := h.mgr.heartbeats[len(h.mgr.heartbeats)-1]; last.GetDiskFreeBytes() != 1<<30 || last.GetMinFreeBytes() <= last.GetDiskFreeBytes() || !last.GetClaimPaused() {
		t.Fatalf("heartbeat = %v", last)
	}
	if !h.app.Snapshot().DiskInsufficient {
		t.Fatal("可用空间低于 min_free_bytes 应记为磁盘不足")
	}
	// 读不到磁盘用量时沿用上一次的数值与判断，心跳不报 0，claim_paused 也不变。
	h.diskErr = errors.New("statfs failed")
	h.app.heartbeatOnce(ctx, false)
	if last := h.mgr.heartbeats[len(h.mgr.heartbeats)-1]; last.GetDiskTotalBytes() != 200<<30 || last.GetDiskUsedBytes() != 90<<30 || last.GetDiskFreeBytes() != 1<<30 ||
		!last.GetClaimPaused() {
		t.Fatalf("读取失败时应沿用上一次的数值: %v", last)
	}
	if !h.app.Snapshot().DiskInsufficient {
		t.Fatal("读取失败时沿用上一次的判断")
	}
	// 空间恢复后 claim_paused 随之清掉。
	h.diskErr, h.free = nil, 100<<30
	h.app.heartbeatOnce(ctx, false)
	if last := h.mgr.heartbeats[len(h.mgr.heartbeats)-1]; last.GetClaimPaused() {
		t.Fatalf("空间恢复后不再暂停领取: %v", last)
	}
}

// 心跳的 pacing_json 报配置里的秒窗口开关与带宽（两个避让窗口写死，不再上报）。
func TestHeartbeatReportsThePacingConfig(t *testing.T) {
	h := newHarness(t)
	h.cfg.Pacing.MinuteWindow = false
	h.app.heartbeatOnce(context.Background(), false)
	js := h.mgr.heartbeats[0].GetPacingJson()
	if !strings.Contains(js, `"minute_window":false`) || !strings.Contains(js, `"request_interval":"200ms"`) || strings.Contains(js, "every_minutes") {
		t.Fatalf("pacing_json = %s", js)
	}
}

func TestPullStartsAfterTheFirstHeartbeat(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if h.canPull(ctx) {
		t.Fatal("首次心跳成功之前不领取")
	}
	h.app.heartbeatOnce(ctx, false)
	if !h.app.Snapshot().Ready || !h.canPull(ctx) {
		t.Fatal("首次心跳成功后应就绪并可领取")
	}
	// 心跳失败只记下错误，不影响领取。
	h.mgr.heartbeatErr = errors.New("timeout")
	h.app.heartbeatOnce(ctx, false)
	if !h.canPull(ctx) || h.app.Snapshot().LastError == "" {
		t.Fatalf("心跳失败后仍可领取并记下错误: %+v", h.app.Snapshot())
	}
	h.now = h.now.Add(46 * time.Second)
	if snap := h.app.Snapshot(); snap.Ready {
		t.Fatalf("心跳长时间失败应不就绪: %+v", snap)
	}
}

// 运行中的导入不读 Storage，不计入上报给 mgr 的读 Storage 占用。
func TestPullDoesNotCountImportRunsAgainstStorageRuns(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.Pacing.MaxConcurrentRuns, h.cfg.Pacing.MaxStorageRuns = 3, 2
	h.app.heartbeatOnce(ctx, false)
	h.app.mu.Lock()
	h.app.running["a"] = &activeRun{assignment: assignment("a", nil), cancel: func() {}}
	h.app.running["imp"] = &activeRun{assignment: assignment("imp", func(x *archivepb.RunAssignment) { x.Kind = "import" }), cancel: func() {}}
	h.app.mu.Unlock()
	h.app.PullOnce(ctx)
	if len(h.mgr.pulls) != 1 {
		t.Fatalf("pulls = %d", len(h.mgr.pulls))
	}
	req := h.mgr.pulls[0]
	// 导入仍占一个并发槽，但读 Storage 的占用只算普通运行 a。
	if req.GetFreeSlots() != 1 || req.GetBusyStorageRuns() != 1 {
		t.Fatalf("pull = %v", req)
	}
}

func TestPullHonorsSlotsLeaseMaintenanceAndDisk(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.Pacing.MaxConcurrentRuns, h.cfg.Pacing.MaxStorageRuns = 3, 2
	h.app.PullOnce(ctx)
	if len(h.mgr.pulls) != 0 {
		t.Fatal("没有取得租约不领取")
	}
	h.app.heartbeatOnce(ctx, false)
	h.app.mu.Lock()
	h.app.running["a"] = &activeRun{assignment: assignment("a", nil), cancel: func() {}}
	h.app.running["b"] = &activeRun{assignment: assignment("b", nil), cancel: func() {}}
	h.app.mu.Unlock()
	h.app.PullOnce(ctx)
	if len(h.mgr.pulls) != 1 {
		t.Fatalf("pulls = %d", len(h.mgr.pulls))
	}
	req := h.mgr.pulls[0]
	if req.GetFreeSlots() != 1 || req.GetMaxStorageRuns() != 2 || req.GetBusyStorageRuns() != 2 {
		t.Fatalf("pull = %v", req)
	}
	// 槽满：不拉取。
	h.app.mu.Lock()
	h.app.running["c"] = &activeRun{assignment: assignment("c", nil), cancel: func() {}}
	h.app.mu.Unlock()
	h.app.PullOnce(ctx)
	if len(h.mgr.pulls) != 1 {
		t.Fatal("槽满不应拉取")
	}
	h.app.mu.Lock()
	delete(h.app.running, "c")
	h.app.maintaining = true
	h.app.mu.Unlock()
	h.app.PullOnce(ctx)
	h.app.mu.Lock()
	h.app.maintaining, h.app.diskInsufficient = false, true
	h.app.mu.Unlock()
	h.app.PullOnce(ctx)
	if len(h.mgr.pulls) != 1 {
		t.Fatalf("维护中或磁盘不足不应拉取: %d", len(h.mgr.pulls))
	}
	h.app.mu.Lock()
	h.app.diskInsufficient = false
	h.app.mu.Unlock()
	h.mgr.pullErr = errors.New("mgr down")
	h.app.PullOnce(ctx) // 失败只记录日志
	if len(h.mgr.pulls) != 2 {
		t.Fatal("恢复后应再次拉取")
	}
}

func TestPulledRunsAreExecutedAndReportedWithStatsAndPartitions(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 50; i++ {
		h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day.Add(time.Duration(i) * time.Minute), Values: []any{float64(i)}})
	}
	h.mgr.assignments = []*archivepb.RunAssignment{assignment("r1", nil)}
	h.app.heartbeatOnce(ctx, false)
	h.app.PullOnce(ctx)
	req := h.waitComplete()
	if req.GetRunId() != "r1" || req.GetLeaseToken() != "tok-r1" || req.GetStatus() != "succeeded" ||
		req.GetRowsRead() != 50 || req.GetRowsAdded() != 50 || req.GetRequestCount() < 1 || req.GetSubjectsDone() != 1 {
		t.Fatalf("complete = %v", req)
	}
	if len(req.GetPartitions()) != 1 || req.GetPartitions()[0].GetPartitionKey() != "2026-10-17" || req.GetPartitions()[0].GetStatus() != "open" || req.GetPartitions()[0].GetRowCount() != 50 {
		t.Fatalf("partitions = %v", req.GetPartitions())
	}
	h.idle()
	// 同样的数据再跑一次：没有新增，且 pullOnce 应带上已同步的 task_id，让 mgr 跳过重传已登记分区。
	h.mgr.assignments = []*archivepb.RunAssignment{assignment("r2", func(x *archivepb.RunAssignment) { x.StartedAt = rfcMillis("2026-10-17T02:04:43Z") })}
	h.now = h.now.Add(time.Hour)
	h.app.heartbeatOnce(ctx, false) // 一小时后租约需要靠新的心跳续上
	h.app.PullOnce(ctx)
	if second := h.waitComplete(); second.GetRunId() != "r2" || second.GetRowsAdded() != 0 || second.GetStatus() != "succeeded" {
		t.Fatalf("second = %v", second)
	}
	h.mgr.mu.Lock()
	firstSynced := h.mgr.pulls[0].GetSyncedTasks()
	secondSynced := h.mgr.pulls[1].GetSyncedTasks()
	h.mgr.mu.Unlock()
	if len(firstSynced) != 0 {
		t.Fatalf("首次领取不应带 synced_tasks: %v", firstSynced)
	}
	if len(secondSynced) != 1 || secondSynced[0].GetSpaceId() != "crypto" || secondSynced[0].GetDatasetId() != "ds_1m" || secondSynced[0].GetTaskId() != "1" {
		t.Fatalf("第二次领取应带上已同步任务: %v", secondSynced)
	}
}

func TestIndependentProgressTimerRenewsTheLeaseAndHonorsCancellation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.app.progressEvery = 10 * time.Millisecond
	h.src.block = true // 读取一直不返回：只有独立的续租定时器能让 mgr 知道运行还活着
	h.mgr.progressStop = true
	h.mgr.assignments = []*archivepb.RunAssignment{assignment("r1", nil)}
	h.app.heartbeatOnce(ctx, false)
	h.app.PullOnce(ctx)
	req := h.waitComplete()
	if req.GetStatus() != "cancelled" {
		t.Fatalf("mgr 在进度上报里要求取消时应以 cancelled 收尾: %v", req)
	}
	h.mgr.mu.Lock()
	defer h.mgr.mu.Unlock()
	if len(h.mgr.progresses) == 0 || h.mgr.progresses[0].GetLeaseToken() != "tok-r1" {
		t.Fatalf("progresses = %v", h.mgr.progresses)
	}
}

func TestRunsOfTheSameDatasetNeverOverlapLocally(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.app.progressEvery = 10 * time.Millisecond
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day.Add(time.Duration(i) * time.Minute), Values: []any{float64(i)}})
	}
	h.src.delay = 150 * time.Millisecond
	// mgr 取消旧运行后立刻为同一个数据集派发了新运行：两个运行同时在 worker 里，但必须一个接一个执行。
	backfill := func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = day.Format(time.RFC3339) }
	h.mgr.assignments = []*archivepb.RunAssignment{assignment("old", backfill), assignment("new", backfill)}
	h.app.heartbeatOnce(ctx, false)
	h.app.PullOnce(ctx)
	h.waitComplete()
	h.waitComplete()
	h.idle()
	if h.src.maxAct != 1 {
		t.Fatalf("同一数据集的运行不能同时读取/写入暂存区: 最大并发 %d", h.src.maxAct)
	}
	if len(h.mgr.completes) != 2 {
		t.Fatalf("completes = %d", len(h.mgr.completes))
	}
	// 排队等待期间由续租定时器照常续租。
	h.mgr.mu.Lock()
	renewedNew := false
	for _, p := range h.mgr.progresses {
		renewedNew = renewedNew || p.GetRunId() == "new" || p.GetRunId() == "old"
	}
	h.mgr.mu.Unlock()
	if !renewedNew {
		t.Fatal("排队的运行也要续租")
	}
}

func stagedTasks(t *testing.T, h *harness, datasets ...string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, ds := range datasets {
		parts, err := h.store.Partitions(context.Background(), "crypto", ds)
		if err != nil {
			t.Fatal(err)
		}
		out[ds] = len(parts) > 0
	}
	return out
}

// seed 为数据集绑定任务并写一行，让它在暂存库里有状态。
func (h *harness) seed(ds, taskID string) {
	h.t.Helper()
	ctx := context.Background()
	task := staging.Task{SpaceID: "crypto", DatasetID: ds, Purpose: "collect", DirName: ds, Columns: []staging.Column{{Name: "close", Type: staging.TypeDouble}}}
	if err := h.store.BindTask(ctx, task, taskID); err != nil {
		h.t.Fatal(err)
	}
	if err := h.store.EnsureTable(ctx, task); err != nil {
		h.t.Fatal(err)
	}
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	ref := func(time.Time) staging.PartitionRef {
		return staging.PartitionRef{Key: "2026-10-17", Start: day, End: day.AddDate(0, 0, 1)}
	}
	if _, err := h.store.Stage(ctx, task, []staging.Row{{SubjectID: "BTC", DataTime: day, Values: []any{1.0}}}, ref, h.now); err != nil {
		h.t.Fatal(err)
	}
}

func TestMaintenanceWaitsForInFlightPullsThenReconcilesWithAFreshTaskList(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seed("gone", "1")
	h.seed("ds_1m", "1")
	h.app.heartbeatOnce(ctx, false)
	// 领取调用还在途中（运行还没登记）：维护不能开始，也不能对账。
	gate := make(chan struct{})
	entered := make(chan struct{})
	h.mgr.pullGate, h.mgr.pullEntered = gate, entered
	h.mgr.assignments = []*archivepb.RunAssignment{assignment("r1", nil)}
	pulled := make(chan struct{})
	go func() { h.app.PullOnce(ctx); close(pulled) }()
	<-entered
	h.mgr.mu.Lock()
	h.mgr.heartbeat = &archivepb.ArchiveWorkerHeartbeatRsp{Tasks: []*archivepb.TaskRef{{SpaceId: "crypto", DatasetId: "ds_1m", TaskId: "1"}}}
	h.mgr.mu.Unlock()
	h.app.maintainOnce(ctx)
	if got := stagedTasks(t, h, "gone", "ds_1m"); !got["gone"] || !got["ds_1m"] {
		t.Fatalf("在途领取期间维护必须等待（最终跳过），不能对账: %v", got)
	}
	close(gate)
	<-pulled
	h.waitComplete()
	h.idle()
	// 运行结束后维护：先发对账心跳（include_tasks=true）取当前任务列表，删掉不在列表里的「gone」。
	h.mgr.mu.Lock()
	before := len(h.mgr.heartbeats)
	h.mgr.mu.Unlock()
	h.app.maintainOnce(ctx)
	if got := stagedTasks(t, h, "gone", "ds_1m"); got["gone"] || !got["ds_1m"] {
		t.Fatalf("对账后: %v", got)
	}
	if len(h.mgr.heartbeats) != before+1 || !h.mgr.heartbeats[before].GetIncludeTasks() {
		t.Fatalf("维护应主动发一次带 include_tasks 的心跳拿任务列表: %v", h.mgr.heartbeats)
	}
}

func TestMaintenanceSkipsReconcileWhenTheTaskListIsUnavailable(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seed("ds_1m", "1")
	h.mgr.heartbeatErr = errors.New("mgr down")
	h.app.maintainOnce(ctx)
	if got := stagedTasks(t, h, "ds_1m"); !got["ds_1m"] {
		t.Fatal("拿不到任务列表时不能对账删除")
	}
	h.mgr.heartbeatErr = nil
	// 任务被删除后重建（ID 变了）：对账同样清掉旧状态。
	h.mgr.heartbeat = &archivepb.ArchiveWorkerHeartbeatRsp{Tasks: []*archivepb.TaskRef{{SpaceId: "crypto", DatasetId: "ds_1m", TaskId: "2"}}}
	h.app.maintainOnce(ctx)
	if got := stagedTasks(t, h, "ds_1m"); got["ds_1m"] {
		t.Fatal("任务 ID 变了应清掉旧状态")
	}
}

func TestPartitionsAreMarkedReportedOnlyAfterTheManagerAcknowledges(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day.Add(time.Duration(i) * time.Minute), Values: []any{float64(i)}})
	}
	task := staging.Task{SpaceID: "crypto", DatasetID: "ds_1m", Columns: []staging.Column{{Name: "close", Type: staging.TypeDouble}}}
	// 第一次：mgr 一直不可达，分区留在待上报里。
	for i := 0; i < completeRetries; i++ {
		h.mgr.completeErrs = append(h.mgr.completeErrs, errors.New("mgr down"))
	}
	h.mgr.assignments = []*archivepb.RunAssignment{assignment("r1", nil)}
	h.app.heartbeatOnce(ctx, false)
	h.app.PullOnce(ctx)
	h.idle()
	if pending, _ := h.store.PendingReports(ctx, "crypto", "ds_1m"); len(pending) != 1 {
		t.Fatalf("上报失败时分区应留在待上报里: %v", pending)
	}
	// 第二次：上报成功，随后清除标记。
	h.now = h.now.Add(time.Hour)
	h.mgr.assignments = []*archivepb.RunAssignment{assignment("r2", func(a *archivepb.RunAssignment) { a.StartedAt = rfcMillis("2026-10-17T02:04:43Z") })}
	h.app.heartbeatOnce(ctx, false)
	h.app.PullOnce(ctx)
	req := h.waitComplete()
	h.idle()
	if len(req.GetPartitions()) != 1 || req.GetPartitions()[0].GetPartitionKey() != "2026-10-17" {
		t.Fatalf("partitions = %v", req.GetPartitions())
	}
	if pending, _ := h.store.PendingReports(ctx, "crypto", "ds_1m"); len(pending) != 0 {
		t.Fatalf("mgr 确认登记后应清除待上报标记: %v", pending)
	}
	_ = task
}

func TestReportWithRetryRetriesTransientFailuresAndStopsOnConflict(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.mgr.completeErrs = []error{errors.New("timeout"), errors.New("timeout"), nil}
	ok := h.app.reportWithRetry(ctx, "complete run=r1", func(callCtx context.Context) error {
		_, err := h.app.opts.Manager.Complete(callCtx, &archivepb.CompleteArchiveRunReq{RunId: "r1"})
		return err
	})
	if !ok || h.mgr.completeCalls != 3 || len(h.mgr.completes) != 1 {
		t.Fatalf("ok=%v calls=%d completes=%d", ok, h.mgr.completeCalls, len(h.mgr.completes))
	}
	if len(h.slept) != 2 || h.slept[0] != time.Second || h.slept[1] != 2*time.Second {
		t.Fatalf("退避 = %v", h.slept)
	}
	h2 := newHarness(t)
	h2.mgr.completeErrs = []error{errors.Join(manager.ErrConflict, errors.New("done"))}
	if h2.app.reportWithRetry(ctx, "complete run=r1", func(callCtx context.Context) error {
		_, err := h2.app.opts.Manager.Complete(callCtx, &archivepb.CompleteArchiveRunReq{RunId: "r1"})
		return err
	}) || h2.mgr.completeCalls != 1 {
		t.Fatalf("冲突不应重试: %d", h2.mgr.completeCalls)
	}
	h3 := newHarness(t)
	for i := 0; i < 10; i++ {
		h3.mgr.completeErrs = append(h3.mgr.completeErrs, errors.New("down"))
	}
	if h3.app.reportWithRetry(ctx, "complete run=r1", func(callCtx context.Context) error {
		_, err := h3.app.opts.Manager.Complete(callCtx, &archivepb.CompleteArchiveRunReq{RunId: "r1"})
		return err
	}) || h3.mgr.completeCalls != completeRetries {
		t.Fatalf("应在 %d 次后放弃: %d", completeRetries, h3.mgr.completeCalls)
	}
	// follow 上报走同一套重试函数。
	h4 := newHarness(t)
	h4.mgr.reportFollowErrs = []error{errors.New("transient"), nil}
	if !h4.app.reportWithRetry(ctx, "follow task=crypto/ds_1m#1", func(callCtx context.Context) error {
		_, err := h4.app.opts.Manager.ReportFollowResult(callCtx, &archivepb.ReportFollowResultReq{SpaceId: "crypto", DatasetId: "ds_1m", TaskId: "1"})
		return err
	}) || h4.mgr.reportFollowCalls != 2 || len(h4.mgr.followReports) != 1 {
		t.Fatalf("follow 重试失败: calls=%d reports=%d", h4.mgr.reportFollowCalls, len(h4.mgr.followReports))
	}
}

func TestMaintenanceWaitsForRuns(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.seed("old", "1")
	h.app.mu.Lock()
	h.app.running["r1"] = &activeRun{assignment: assignment("r1", nil), cancel: func() {}}
	h.app.mu.Unlock()
	// 有运行一直不结束：等待到期后跳过，不对账。
	h.app.maintainOnce(ctx)
	if got := stagedTasks(t, h, "old"); !got["old"] {
		t.Fatal("运行未结束不应清理")
	}
	if h.app.Snapshot().Maintaining {
		t.Fatal("维护结束后应恢复领取")
	}
	total := time.Duration(0)
	for _, d := range h.slept {
		total += d
	}
	if total < maintenanceWait {
		t.Fatalf("应等满 %s: %s", maintenanceWait, total)
	}
	h.app.mu.Lock()
	delete(h.app.running, "r1")
	h.app.mu.Unlock()
	h.app.maintainOnce(ctx)
	if got := stagedTasks(t, h, "old"); got["old"] {
		t.Fatal("运行结束后维护应删掉不在任务列表里的数据集")
	}
}

func TestUntilMaintenanceIsTheNextConfiguredClockTime(t *testing.T) {
	h := newHarness(t)
	loc := time.FixedZone("test", 8*3600)
	h.now = time.Date(2026, 10, 17, 3, 0, 0, 0, loc)
	if got := h.app.untilMaintenance(); got != 1*time.Hour+17*time.Minute+43*time.Second {
		t.Fatalf("until = %s", got)
	}
	h.now = time.Date(2026, 10, 17, 5, 0, 0, 0, loc)
	if got := h.app.untilMaintenance(); got != 23*time.Hour+17*time.Minute+43*time.Second {
		t.Fatalf("until = %s", got)
	}
}

func TestRunStartsCleansLeftoversAndStopsGracefully(t *testing.T) {
	h := newHarness(t)
	stale := filepath.Join(h.root, "crypto", "ds", "2026", "x.csv.gz.partial")
	if err := mkfile(stale); err != nil {
		t.Fatal(err)
	}
	if err := h.app.Start(); err != nil {
		t.Fatal(err)
	}
	if fileExists(stale) {
		t.Fatal("启动时应清理残留的 .partial")
	}
	h.cfg.Worker.HeartbeatInterval, h.cfg.Worker.PullInterval = time.Second, time.Second
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	// 用真实睡眠的 App 运行主循环，验证取消后能退出。
	real := New(Options{Config: h.cfg, Manager: h.mgr, Runner: h.app.opts.Runner, Staging: h.store, Files: h.app.opts.Files, DiskUsage: h.app.opts.DiskUsage})
	go func() { done <- real.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mgr.mu.Lock()
		n := len(h.mgr.heartbeats)
		h.mgr.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("主循环没有发出心跳")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("取消后主循环没有退出")
	}
	ids := real.runningIDs()
	sort.Strings(ids)
	if len(ids) != 0 {
		t.Fatalf("running = %v", ids)
	}
}

// 导入写接口只接受正在执行的导入运行：未知运行与 follow 运行 404，磁盘不足 507，批次不合法 400；finish 之后运行导出并记成功。
func TestImportSinkDeliversBatchesToTheRunningImport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.app.heartbeatOnce(ctx, false)
	h.src.block = true
	h.mgr.assignments = []*archivepb.RunAssignment{
		assignment("run_imp", func(a *archivepb.RunAssignment) { a.Kind = "import" }),
		assignment("run_follow", func(a *archivepb.RunAssignment) { a.Task.DatasetId, a.Task.DirName = "ds_other", "kline-other" }),
	}
	h.app.PullOnce(ctx)
	row := func(subject string, close float64) *storagepb.PrimaryUpsertFieldsReq {
		return &storagepb.PrimaryUpsertFieldsReq{SpaceId: "crypto", DatasetId: "ds_1m", Rows: []*storagepb.Row{{
			Key: &storagepb.RowKey{SpaceId: "crypto", DatasetId: "ds_1m", Kind: &storagepb.RowKey_TimeSeries{TimeSeries: &storagepb.TimeSeriesRowKey{
				SubjectId: subject, Frequency: "1m", DataTime: "2026-09-01T00:00:00Z"}}},
			Fields: []*storagepb.FieldValue{{FieldId: "close", Value: &storagepb.TypedValue{Value: &storagepb.TypedValue_DoubleValue{DoubleValue: close}}}},
		}}}
	}
	for _, id := range []string{"run_missing", "run_follow"} {
		if _, err := h.app.Write(ctx, id, row("BTC", 1)); !errors.Is(err, dataapi.ErrImportNotFound) {
			t.Fatalf("%s: err = %v", id, err)
		}
		if err := h.app.Finish(id); !errors.Is(err, dataapi.ErrImportNotFound) {
			t.Fatalf("%s finish: err = %v", id, err)
		}
	}
	got, err := h.app.Write(ctx, "run_imp", row("BTC", 1))
	if err != nil || got.Added != 1 {
		h.mgr.mu.Lock()
		t.Fatalf("got = %+v err=%v completes=%v", got, err, h.mgr.completes)
	}
	bad := row("BTC", 1)
	bad.Rows[0].Fields[0].FieldId = "volume"
	if _, err := h.app.Write(ctx, "run_imp", bad); !errors.Is(err, dataapi.ErrInvalidBatch) {
		t.Fatalf("err = %v", err)
	}
	h.app.mu.Lock()
	h.app.diskInsufficient = true
	h.app.mu.Unlock()
	if _, err := h.app.Write(ctx, "run_imp", row("ETH", 2)); !errors.Is(err, dataapi.ErrDiskInsufficient) {
		t.Fatalf("err = %v", err)
	}
	h.app.mu.Lock()
	h.app.diskInsufficient = false
	h.app.mu.Unlock()
	if err := h.app.Finish("run_imp"); err != nil {
		t.Fatal(err)
	}
	req := h.waitComplete()
	if req.GetRunId() != "run_imp" || req.GetStatus() != "succeeded" || len(req.GetPartitions()) != 1 || req.GetPartitions()[0].GetFilePath() == "" {
		t.Fatalf("complete = %v", req)
	}
	if _, err := h.app.Write(ctx, "run_imp", row("ETH", 2)); !errors.Is(err, dataapi.ErrImportNotFound) {
		t.Fatalf("结束后的写入应 404: %v", err)
	}
	h.app.cancelAll()
	h.idle()
}

func followTask(dataset string, mutate func(*archivepb.TaskSpec)) *archivepb.FollowTask {
	spec := &archivepb.TaskSpec{
		SpaceId: "crypto", DatasetId: dataset, TaskId: "1", Purpose: "collect", DirName: "kline-" + strings.ReplaceAll(dataset, "_", "-"),
		Frequency: "1m", PartitionUnit: "day", Retention: "168h", AllowedLatenessSeconds: 900, SpaceTz: "UTC", StagingRetentionSeconds: 72 * 3600,
	}
	if mutate != nil {
		mutate(spec)
	}
	return &archivepb.FollowTask{Task: spec}
}

func TestFollowOnceListsExecutesReportsAndMarksReportedAfterAck(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day.Add(time.Duration(i) * time.Minute), Values: []any{float64(i)}})
	}
	h.mgr.followTasks = []*archivepb.FollowTask{followTask("ds_1m", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) })}

	// 首次心跳成功之前不执行跟随。
	h.app.FollowOnce(ctx)
	if len(h.mgr.listFollowReqs) != 0 {
		t.Fatalf("未心跳前不应拉取跟随清单: %d", len(h.mgr.listFollowReqs))
	}

	h.app.heartbeatOnce(ctx, false)
	// 上报被拒绝（ErrConflict，例如任务重建）时停止重试，分区留在待上报里。
	h.mgr.reportFollowErrs = []error{errors.Join(manager.ErrConflict, errors.New("stale task_id"))}
	h.app.FollowOnce(ctx)
	if h.mgr.reportFollowCalls != 1 {
		t.Fatalf("冲突不应重试: calls=%d", h.mgr.reportFollowCalls)
	}
	if pending, _ := h.store.PendingReports(ctx, "crypto", "ds_1m"); len(pending) != 1 {
		t.Fatalf("未确认时分区应留在待上报: %v", pending)
	}

	// 第二轮上报成功：清除待上报标记，并携带 synced_tasks。
	h.now = h.now.Add(time.Minute)
	h.app.FollowOnce(ctx)
	if len(h.mgr.followReports) != 1 {
		t.Fatalf("followReports = %d", len(h.mgr.followReports))
	}
	rep := h.mgr.followReports[0]
	if rep.GetStatus() != "succeeded" || rep.GetTaskId() != "1" || len(rep.GetPartitions()) != 1 || rep.GetPartitions()[0].GetRowCount() != 10 {
		t.Fatalf("report = %v", rep)
	}
	if pending, _ := h.store.PendingReports(ctx, "crypto", "ds_1m"); len(pending) != 0 {
		t.Fatalf("确认后应清除待上报标记: %v", pending)
	}
	if synced := h.mgr.listFollowReqs[1].GetSyncedTasks(); len(synced) != 1 || synced[0].GetTaskId() != "1" {
		t.Fatalf("第二轮 ListFollowTasks 应携带 synced_tasks: %v", synced)
	}
}

func TestLocalFollowCountsAgainstBusyStorageRunsAndSerializesWithManualRun(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.Pacing.MaxConcurrentRuns, h.cfg.Pacing.MaxStorageRuns = 3, 2
	h.app.progressEvery = 10 * time.Millisecond
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day, Values: []any{1.0}})
	h.src.delay = 120 * time.Millisecond
	h.mgr.followTasks = []*archivepb.FollowTask{followTask("ds_1m", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) })}
	h.app.heartbeatOnce(ctx, false)

	followDone := make(chan struct{})
	go func() {
		h.app.FollowOnce(ctx)
		close(followDone)
	}()
	// 等待本地跟随启动并占住数据集。
	deadline := time.Now().Add(5 * time.Second)
	for h.app.Snapshot().Following == 0 {
		if time.Now().After(deadline) {
			t.Fatal("本地跟随没有启动")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// 跟随进行中拉取一次性运行：busy_storage_runs 必须包含本地跟随，且同数据集的 manual 运行等待跟随结束并在等待期间续租。
	h.mgr.assignments = []*archivepb.RunAssignment{assignment("run_manual", func(a *archivepb.RunAssignment) {
		a.Kind = "manual"
		a.Task.BackfillFrom = day.Format(time.RFC3339)
	})}
	h.app.PullOnce(ctx)
	h.mgr.mu.Lock()
	lastPull := h.mgr.pulls[len(h.mgr.pulls)-1]
	h.mgr.mu.Unlock()
	if lastPull.GetBusyStorageRuns() != 1 || lastPull.GetFreeSlots() != 2 {
		t.Fatalf("本地跟随期间 pull 请求应计入 busy_storage_runs 与占用槽位: %v", h.mgr.pulls)
	}
	<-followDone
	req := h.waitComplete()
	h.idle()
	if req.GetRunId() != "run_manual" || req.GetStatus() != "succeeded" {
		t.Fatalf("manual complete = %v", req)
	}
	if h.src.maxAct != 1 {
		t.Fatalf("本地跟随与 manual 运行不能并发读写同一数据集: maxAct=%d", h.src.maxAct)
	}
	h.mgr.mu.Lock()
	renewed := len(h.mgr.progresses) > 0
	h.mgr.mu.Unlock()
	if !renewed {
		t.Fatal("manual 运行等待本地跟随期间应照常续租")
	}
}

// 并发触发 ScheduleOnce 必须串行调度且不超过 max_concurrent_runs。
func TestConcurrentScheduleOnceSerializesAndRespectsMaxConcurrentRuns(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.Pacing.MaxConcurrentRuns, h.cfg.Pacing.MaxStorageRuns = 2, 2
	h.app.heartbeatOnce(ctx, false)
	h.src.block = true

	gate := make(chan struct{})
	entered := make(chan struct{})
	h.mgr.pullGate, h.mgr.pullEntered = gate, entered
	h.mgr.assignments = []*archivepb.RunAssignment{
		assignment("run_1", func(a *archivepb.RunAssignment) { a.Task.DatasetId, a.Task.DirName = "ds_1", "kline-1" }),
		assignment("run_2", func(a *archivepb.RunAssignment) { a.Task.DatasetId, a.Task.DirName = "ds_2", "kline-2" }),
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); h.app.PullOnce(ctx) }()
	<-entered
	// 第一次调度正在途中：dispatching 为 true，并发触发第二次调度被 schedMu 串行阻塞，不会超发。
	if !h.app.busy() {
		t.Fatal("调度在途时 busy() 必须为 true")
	}
	go func() { defer wg.Done(); h.app.PullOnce(ctx) }()
	time.Sleep(20 * time.Millisecond)

	close(gate)
	wg.Wait()

	h.mgr.mu.Lock()
	totalPulls := len(h.mgr.pulls)
	firstFreeSlots := uint32(0)
	if totalPulls > 0 {
		firstFreeSlots = h.mgr.pulls[0].GetFreeSlots()
	}
	h.mgr.mu.Unlock()
	if totalPulls != 1 || firstFreeSlots != 2 {
		t.Fatalf("首次领取占满 2 个槽位后，串行排队的第二次调度不应再发 Pull: pulls=%d firstFreeSlots=%d", totalPulls, firstFreeSlots)
	}
	if len(h.app.runningIDs()) != 2 {
		t.Fatalf("running = %v, want 2 runs", h.app.runningIDs())
	}
	h.app.cancelAll()
	h.idle()
}

// 总并发 4、读 Storage 上限 2、三个可跟随任务：第三个任务等待 Storage 名额期间，
// 空拉取或 mgr 暂时不可达不能再次唤醒 slotFreed 形成空转。
func TestFollowOnceWaitDoesNotSpinPullArchiveRun(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.Pacing.MaxConcurrentRuns, h.cfg.Pacing.MaxStorageRuns = 4, 2
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day, Values: []any{1.0}})
	readGate := make(chan struct{})
	h.src.readGate = readGate
	h.mgr.followTasks = []*archivepb.FollowTask{
		followTask("ds_1", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) }),
		followTask("ds_2", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) }),
		followTask("ds_3", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) }),
	}
	h.app.heartbeatOnce(ctx, false)

	followDone := make(chan struct{})
	go func() {
		h.app.FollowOnce(ctx)
		close(followDone)
	}()

	// 等前两个任务占满 2 个 Storage 名额，第三个任务留在 pendingFollow 等待槽位释放。
	deadline := time.Now().Add(5 * time.Second)
	for h.app.Snapshot().Following < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("前两个跟随任务没有启动: following=%d", h.app.Snapshot().Following)
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)

	// 等待期间空拉取与 mgr 暂时不可达，均不应唤醒 FollowOnce 形成连环拉取。
	h.app.PullOnce(ctx)
	h.mgr.mu.Lock()
	h.mgr.pullErr = errors.New("mgr unreachable")
	h.mgr.mu.Unlock()
	h.app.PullOnce(ctx)
	// 再注入一次唤醒：FollowOnce 至多试调一次后继续等待，不会自我循环。
	h.app.notifySlot()
	time.Sleep(60 * time.Millisecond)

	h.mgr.mu.Lock()
	pullsWhileWaiting := len(h.mgr.pulls)
	h.mgr.pullErr = nil
	h.mgr.mu.Unlock()
	if pullsWhileWaiting > 4 {
		t.Fatalf("等待 Storage 名额期间 PullArchiveRun 调用次数应有界（<=4），实际=%d（疑似空转）", pullsWhileWaiting)
	}

	close(readGate)
	select {
	case <-followDone:
	case <-time.After(10 * time.Second):
		t.Fatal("释放 Storage 阻塞后 FollowOnce 未完成")
	}

	h.mgr.mu.Lock()
	totalPulls := len(h.mgr.pulls)
	totalReports := len(h.mgr.followReports)
	h.mgr.mu.Unlock()
	if totalReports != 3 {
		t.Fatalf("三个跟随任务都应完成上报: reports=%d", totalReports)
	}
	if totalPulls > 6 {
		t.Fatalf("整轮 FollowOnce 的 PullArchiveRun 调用次数应有界（<=6），实际=%d", totalPulls)
	}
}

// 即使前一次调度正在途且返回 0 个运行，并发到达的 FollowOnce 也不得卡死。
func TestFollowOnceDoesNotHangWhenCollidingWithIdlePullOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.Pacing.MaxConcurrentRuns, h.cfg.Pacing.MaxStorageRuns = 4, 2
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day, Values: []any{1.0}})
	h.mgr.followTasks = []*archivepb.FollowTask{
		followTask("ds_1", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) }),
	}
	h.app.heartbeatOnce(ctx, false)

	pullGate := make(chan struct{})
	pullEntered := make(chan struct{})
	h.mgr.pullGate, h.mgr.pullEntered = pullGate, pullEntered
	pullDone := make(chan struct{})
	go func() { h.app.PullOnce(ctx); close(pullDone) }()
	<-pullEntered

	followDone := make(chan struct{})
	go func() { h.app.FollowOnce(ctx); close(followDone) }()
	time.Sleep(20 * time.Millisecond)

	// 放行在途拉取（返回 0 个运行）：FollowOnce 立即接续调度并完成跟随。
	close(pullGate)
	<-pullDone
	select {
	case <-followDone:
	case <-time.After(5 * time.Second):
		t.Fatal("与空拉取冲突后 FollowOnce 不应卡死")
	}
	h.mgr.mu.Lock()
	reports := len(h.mgr.followReports)
	h.mgr.mu.Unlock()
	if reports != 1 {
		t.Fatalf("reports = %d, want 1", reports)
	}
}

// 启动后首次心跳必须携带 just_started=true（失败重试时仍携带 true），首次成功后的后续心跳携带 false。
func TestFirstHeartbeatSetsJustStartedUntilFirstSuccess(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.mgr.heartbeatErr = errors.New("mgr starting")
	h.app.heartbeatOnce(ctx, false)
	h.mgr.heartbeatErr = nil
	h.app.heartbeatOnce(ctx, false)
	h.app.heartbeatOnce(ctx, false)
	if len(h.mgr.heartbeats) != 3 {
		t.Fatalf("heartbeats = %d", len(h.mgr.heartbeats))
	}
	if !h.mgr.heartbeats[0].GetJustStarted() {
		t.Fatal("首次失败心跳必须带 just_started=true")
	}
	if !h.mgr.heartbeats[1].GetJustStarted() {
		t.Fatal("首次成功前的重试心跳仍必须带 just_started=true")
	}
	if h.mgr.heartbeats[2].GetJustStarted() {
		t.Fatal("首次心跳成功后，后续心跳 just_started 必须为 false")
	}
}

// 并发调用 heartbeatOnce（例如 heartbeatLoop 与 maintainOnce 同时触发）必须由 hbMu 串行化：
// 任意时刻至多 1 个心跳在途，且首次成功后的第二次心跳必须携带 just_started=false。
func TestConcurrentStartupHeartbeatsSerializeAndSendJustStartedOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	hbGate := make(chan struct{})
	hbEntered := make(chan struct{})
	h.mgr.hbGate, h.mgr.hbEntered = hbGate, hbEntered

	done1 := make(chan struct{})
	go func() {
		h.app.heartbeatOnce(ctx, false)
		close(done1)
	}()
	<-hbEntered

	done2 := make(chan struct{})
	go func() {
		h.app.heartbeatOnce(ctx, true)
		close(done2)
	}()
	// 稍等片刻确认第二个心跳阻塞在 hbMu 上，不会与第一个心跳同时进入 RPC。
	time.Sleep(25 * time.Millisecond)
	h.mgr.mu.Lock()
	inFlight := h.mgr.hbInFlight
	h.mgr.mu.Unlock()
	if inFlight != 1 {
		t.Fatalf("同时在途心跳数 = %d, want 1", inFlight)
	}

	close(hbGate)
	<-done1
	<-done2

	h.mgr.mu.Lock()
	defer h.mgr.mu.Unlock()
	if h.mgr.hbMaxInFlight != 1 {
		t.Fatalf("hbMaxInFlight = %d, want 1", h.mgr.hbMaxInFlight)
	}
	if len(h.mgr.heartbeats) != 2 {
		t.Fatalf("heartbeats = %d, want 2", len(h.mgr.heartbeats))
	}
	if !h.mgr.heartbeats[0].GetJustStarted() {
		t.Fatal("第一个完成的心跳必须带 just_started=true")
	}
	if h.mgr.heartbeats[1].GetJustStarted() {
		t.Fatal("第二个串行执行的心跳必须带 just_started=false，避免滞后误收回新运行")
	}
}

// 维护对账必须清空陈旧 pendingFollow，并在维护期间拦截在途 ListFollowTasks 写入，
// 防止维护退出后把已删除任务的旧跟随重新派发并重建回 staging.db。
func TestMaintainClearsStalePendingFollowAndGuardsInFlightList(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.Pacing.MaxConcurrentRuns, h.cfg.Pacing.MaxStorageRuns = 1, 1
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day, Values: []any{1.0}})
	h.app.heartbeatOnce(ctx, false)

	// 场景 A：维护前 ds_deleted 滞留在 pendingFollow 中，维护对账删掉 ds_deleted 后，
	// pendingFollow 必须清空，退出维护再触发调度不得派发 ds_deleted 或重建其暂存状态。
	if err := h.store.BindTask(ctx, staging.Task{SpaceID: "crypto", DatasetID: "ds_keep", Purpose: "collect", DirName: "kline-keep"}, "t_keep"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.BindTask(ctx, staging.Task{SpaceID: "crypto", DatasetID: "ds_deleted", Purpose: "collect", DirName: "kline-del"}, "t_del"); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	h.src.readGate = gate
	h.mgr.followTasks = []*archivepb.FollowTask{
		followTask("ds_keep", func(s *archivepb.TaskSpec) {
			s.TaskId = "t_keep"
			s.DirName = "kline-keep"
			s.BackfillFrom = day.Format(time.RFC3339)
		}),
		followTask("ds_deleted", func(s *archivepb.TaskSpec) {
			s.TaskId = "t_del"
			s.DirName = "kline-del"
			s.BackfillFrom = day.Format(time.RFC3339)
		}),
	}
	h.app.ScheduleOnce(ctx, true)
	h.app.mu.Lock()
	pendingBefore := len(h.app.pendingFollow)
	h.app.mu.Unlock()
	if pendingBefore != 1 {
		t.Fatalf("pendingFollow before maintain = %d, want 1", pendingBefore)
	}

	// 放行 ds_keep 让其结束，但不触发下一次调度，使 ds_deleted 仍留在 pendingFollow 中。
	close(gate)
	deadline := time.Now().Add(5 * time.Second)
	for h.app.Snapshot().Following > 0 {
		if time.Now().After(deadline) {
			t.Fatal("ds_keep follow 没有结束")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// mgr 任务列表已删除 ds_deleted，只保留 ds_keep。
	h.mgr.mu.Lock()
	h.mgr.heartbeat = &archivepb.ArchiveWorkerHeartbeatRsp{
		Tasks: []*archivepb.TaskRef{{SpaceId: "crypto", DatasetId: "ds_keep", TaskId: "t_keep"}},
	}
	h.mgr.followTasks = []*archivepb.FollowTask{
		followTask("ds_keep", func(s *archivepb.TaskSpec) {
			s.TaskId = "t_keep"
			s.DirName = "kline-keep"
			s.BackfillFrom = day.Format(time.RFC3339)
		}),
	}
	h.mgr.mu.Unlock()

	h.app.maintainOnce(ctx)
	h.app.mu.Lock()
	pendingAfter := len(h.app.pendingFollow)
	h.app.mu.Unlock()
	if pendingAfter != 0 {
		t.Fatalf("maintainOnce 后 pendingFollow = %d, want 0", pendingAfter)
	}
	if _, _, ok, err := h.store.TaskDir(ctx, "crypto", "ds_deleted"); err != nil || ok {
		t.Fatalf("维护对账后 ds_deleted 应已被删除: ok=%v err=%v", ok, err)
	}

	// 维护退出后的空唤醒调度（followDue=false）不应派发旧的 ds_deleted，也不得将其重新写回 staging.db。
	h.app.ScheduleOnce(ctx, false)
	if h.app.Snapshot().Following != 0 {
		t.Fatalf("维护后不应派发陈旧 pendingFollow: following=%d", h.app.Snapshot().Following)
	}
	if _, _, ok, err := h.store.TaskDir(ctx, "crypto", "ds_deleted"); err != nil || ok {
		t.Fatalf("维护后调度不应把 ds_deleted 重新建回 staging.db: ok=%v err=%v", ok, err)
	}

	// 场景 B：ListFollowTasks 在途返回时 maintainOnce 已置 maintaining=true，
	// ScheduleOnce 不得写入 pendingFollow，维护结束后 pendingFollow 仍为空。
	listGate := make(chan struct{})
	listEntered := make(chan struct{})
	maintWaiting := make(chan struct{})
	var maintWaitOnce sync.Once
	schedDone := make(chan struct{})
	origSleep := h.app.opts.Sleep
	h.app.opts.Sleep = func(ctx context.Context, _ time.Duration) error {
		maintWaitOnce.Do(func() { close(maintWaiting) })
		select {
		case <-schedDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() { h.app.opts.Sleep = origSleep }()

	h.mgr.mu.Lock()
	h.mgr.followTasks = []*archivepb.FollowTask{
		followTask("ds_deleted", func(s *archivepb.TaskSpec) {
			s.TaskId = "t_del"
			s.DirName = "kline-del"
			s.BackfillFrom = day.Format(time.RFC3339)
		}),
	}
	h.mgr.listFollowGate, h.mgr.listFollowEntered = listGate, listEntered
	h.mgr.mu.Unlock()

	go func() {
		h.app.ScheduleOnce(ctx, true)
		close(schedDone)
	}()
	<-listEntered

	maintDone := make(chan struct{})
	go func() {
		h.app.maintainOnce(ctx)
		close(maintDone)
	}()
	<-maintWaiting

	// 此时 maintainOnce 必然已置 maintaining=true 且正在等待 dispatching 结束；放行在途 ListFollowTasks。
	close(listGate)
	<-schedDone
	<-maintDone

	h.app.mu.Lock()
	pendingAfterRace := len(h.app.pendingFollow)
	h.app.mu.Unlock()
	if pendingAfterRace != 0 {
		t.Fatalf("维护期间在途 ListFollowTasks 返回后 pendingFollow = %d, want 0", pendingAfterRace)
	}
	h.app.ScheduleOnce(ctx, false)
	if h.app.Snapshot().Following != 0 {
		t.Fatalf("维护后不应派发维护期间被拦截的陈旧列表: following=%d", h.app.Snapshot().Following)
	}
	if _, _, ok, err := h.store.TaskDir(ctx, "crypto", "ds_deleted"); err != nil || ok {
		t.Fatalf("维护后调度不应把 ds_deleted 重新建回 staging.db: ok=%v err=%v", ok, err)
	}
}

// 单调度循环下：空闲槽位优先分配显式 run（manual/range/import），余槽派发本轮到点的本地 follow；
// 同数据集在显式 run 与 follow 之间天然互斥，不并发启动。
func TestSingleSchedulerPrioritizesExplicitRunsAndExcludesSameDatasetFollow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.cfg.Pacing.MaxConcurrentRuns, h.cfg.Pacing.MaxStorageRuns = 2, 2
	day := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	h.src.rows = append(h.src.rows, staging.Row{SubjectID: "BTC", DataTime: day, Values: []any{1.0}})
	gate := make(chan struct{})
	h.src.readGate = gate

	// 准备 1 个显式 manual（针对 ds_a）和 3 个到点 follow（ds_a、ds_b、ds_c）。
	h.mgr.assignments = []*archivepb.RunAssignment{
		assignment("run_manual_a", func(a *archivepb.RunAssignment) {
			a.Kind = "manual"
			a.Task.DatasetId, a.Task.DirName = "ds_a", "kline-a"
			a.Task.BackfillFrom = day.Format(time.RFC3339)
		}),
	}
	h.mgr.followTasks = []*archivepb.FollowTask{
		followTask("ds_a", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) }),
		followTask("ds_b", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) }),
		followTask("ds_c", func(s *archivepb.TaskSpec) { s.BackfillFrom = day.Format(time.RFC3339) }),
	}
	h.app.heartbeatOnce(ctx, false)

	// 一轮调度：槽 1 优先给显式 run_manual_a；ds_a 的 follow 因同数据集互斥被跳过；余下的槽 2 派发 ds_b 的 follow；ds_c 留在 pendingFollow。
	h.app.ScheduleOnce(ctx, true)
	h.app.mu.Lock()
	_, runAActive := h.app.running["run_manual_a"]
	_, followAActive := h.app.following["crypto/ds_a"]
	_, followBActive := h.app.following["crypto/ds_b"]
	_, followCActive := h.app.following["crypto/ds_c"]
	pending := len(h.app.pendingFollow)
	h.app.mu.Unlock()
	if !runAActive {
		t.Fatal("空闲槽应优先分配显式 manual 运行 run_manual_a")
	}
	if followAActive {
		t.Fatal("同数据集 ds_a 已有显式运行，不应同时派发本地 follow")
	}
	if !followBActive || followCActive || pending != 1 {
		t.Fatalf("余槽应派发 ds_b 并将 ds_c 留在 pendingFollow: followB=%v followC=%v pending=%d", followBActive, followCActive, pending)
	}

	// 放行当前执行，等槽位释放后再调度一次：ds_c 被派发并全部完成。
	close(gate)
	h.waitComplete()
	h.idle()
	deadline := time.Now().Add(5 * time.Second)
	for h.app.Snapshot().Following > 0 {
		if time.Now().After(deadline) {
			t.Fatal("ds_b follow 没有结束")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.app.ScheduleOnce(ctx, false)
	deadline = time.Now().Add(5 * time.Second)
	for {
		h.mgr.mu.Lock()
		n := len(h.mgr.followReports)
		h.mgr.mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 ds_b 与 ds_c follow 完成超时: reports=%d", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.mgr.mu.Lock()
	var followed []string
	for _, r := range h.mgr.followReports {
		followed = append(followed, r.GetDatasetId())
	}
	h.mgr.mu.Unlock()
	sort.Strings(followed)
	if strings.Join(followed, ",") != "ds_b,ds_c" {
		t.Fatalf("本轮只应跟随 ds_b 与 ds_c（跳过已有显式运行的 ds_a），实际 %v", followed)
	}
}

func (f *fakeSource) ReadChanges(context.Context, string, string, *source.ChangeCursor) (source.Changes, error) {
	return source.Changes{Next: source.ChangeCursor{StoreID: "store"}}, nil
}

// rfcMillis 把测试里写的 RFC3339 时刻换成 Unix 毫秒。
func rfcMillis(text string) int64 {
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		panic(err)
	}
	return at.UnixMilli()
}
