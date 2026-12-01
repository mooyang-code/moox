// Package e2e wires the real manager service (SQLite) to the real worker app (SQLite staging) in one process,
// replacing only Storage and the network, to check the mgr/worker contract end to end.
package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/archive/internal/config"
	"github.com/mooyang-code/moox/modules/archive/internal/service"
	"github.com/mooyang-code/moox/modules/archive/internal/store"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/app"
	workerconfig "github.com/mooyang-code/moox/modules/archive/internal/worker/config"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/export"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/manager"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/runner"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/source"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/staging"
	archivepb "github.com/mooyang-code/moox/modules/archive/proto/archivegen"
	"github.com/mooyang-code/moox/packages/commonpb"
)

// inProcess 让 worker 的 manager.Client 直接调用 mgr 的 ArchiveWorker 实现，行为与网关客户端一致（冲突映射成 ErrConflict）。
type inProcess struct {
	svc        *service.WorkerService
	lastSynced int
	lastRegs   int
}

func check(info *commonpb.RetInfo) error {
	switch info.GetCode() {
	case commonpb.ErrorCode_SUCCESS:
		return nil
	case commonpb.ErrorCode_CONFLICT:
		return fmt.Errorf("%w: %s", manager.ErrConflict, info.GetMsg())
	case commonpb.ErrorCode_NOT_FOUND:
		return fmt.Errorf("%w: %s", manager.ErrNotFound, info.GetMsg())
	default:
		return fmt.Errorf("%s", info.GetMsg())
	}
}

func (p *inProcess) Heartbeat(ctx context.Context, req *archivepb.ArchiveWorkerHeartbeatReq) (*archivepb.ArchiveWorkerHeartbeatRsp, error) {
	rsp, _ := p.svc.ArchiveWorkerHeartbeat(ctx, req)
	return rsp, check(rsp.GetRetInfo())
}
func (p *inProcess) ListFollowTasks(ctx context.Context, req *archivepb.ListFollowTasksReq) (*archivepb.ListFollowTasksRsp, error) {
	rsp, _ := p.svc.ListFollowTasks(ctx, req)
	p.lastSynced = len(req.GetSyncedTasks())
	if len(rsp.GetTasks()) > 0 {
		p.lastRegs = len(rsp.GetTasks()[0].GetTask().GetRegisteredPartitions())
	} else {
		p.lastRegs = 0
	}
	return rsp, check(rsp.GetRetInfo())
}
func (p *inProcess) ReportFollowResult(ctx context.Context, req *archivepb.ReportFollowResultReq) (*archivepb.ReportFollowResultRsp, error) {
	rsp, _ := p.svc.ReportFollowResult(ctx, req)
	return rsp, check(rsp.GetRetInfo())
}
func (p *inProcess) Pull(ctx context.Context, req *archivepb.PullArchiveRunReq) (*archivepb.PullArchiveRunRsp, error) {
	rsp, _ := p.svc.PullArchiveRun(ctx, req)
	p.lastSynced = len(req.GetSyncedTasks())
	if len(rsp.GetRuns()) > 0 {
		p.lastRegs = len(rsp.GetRuns()[0].GetTask().GetRegisteredPartitions())
	} else {
		p.lastRegs = 0
	}
	return rsp, check(rsp.GetRetInfo())
}
func (p *inProcess) Progress(ctx context.Context, req *archivepb.ReportArchiveRunProgressReq) (*archivepb.ReportArchiveRunProgressRsp, error) {
	rsp, _ := p.svc.ReportArchiveRunProgress(ctx, req)
	return rsp, check(rsp.GetRetInfo())
}
func (p *inProcess) Complete(ctx context.Context, req *archivepb.CompleteArchiveRunReq) (*archivepb.CompleteArchiveRunRsp, error) {
	rsp, _ := p.svc.CompleteArchiveRun(ctx, req)
	return rsp, check(rsp.GetRetInfo())
}

type datasets struct{}

func (datasets) GetDataset(_ context.Context, space, dataset string) (service.Dataset, error) {
	if dataset != "ds_1m" {
		return service.Dataset{}, fmt.Errorf("%w: %s", service.ErrDatasetNotFound, dataset)
	}
	return service.Dataset{SpaceID: space, DatasetID: dataset, Name: "现货分钟K线", DataKind: "time_series", Freq: "1m", Status: "active", Retention: "forever",
		DataSourceID: "binance", Attributes: map[string]string{"dataset_role": "raw_collection", "market_type": "spot"}}, nil
}

func (datasets) ListDatasets(context.Context) ([]service.Dataset, error) { return nil, nil }

func (datasets) GetSpaceTimezone(context.Context, string) (string, error) { return "UTC", nil }

type fakeStorage struct {
	rows     []staging.Row
	requests []source.Range
}

func (f *fakeStorage) Columns(context.Context, string, string) ([]staging.Column, error) {
	return []staging.Column{{Name: "close", Type: staging.TypeDouble}, {Name: "open", Type: staging.TypeDouble}}, nil
}

func (f *fakeStorage) ReadRange(_ context.Context, req source.Range) (source.Page, error) {
	f.requests = append(f.requests, req)
	var out []staging.Row
	for _, row := range f.rows {
		if !row.DataTime.Before(req.Start) && row.DataTime.Before(req.End) {
			out = append(out, row)
		}
	}
	return source.Page{Rows: out, Bytes: int64(80 * len(out))}, nil
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type instant struct{}

func (instant) AllowedAt(t time.Time) time.Time            { return t }
func (instant) WaitTurn(context.Context) error             { return nil }
func (instant) Throttle(context.Context, int64) error      { return nil }
func (instant) Sleep(context.Context, time.Duration) error { return nil }
func (instant) Interval() time.Duration                    { return 0 }

func TestManagerAndWorkerCompleteAFullArchiveCycle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 17, 0, 34, 25, 0, time.UTC) // 昨天的分区在这次运行结束时导出
	clock := func() time.Time { return now }

	db, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := service.New(db, config.Default(), datasets{}, service.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	statePath := filepath.Join(root, ".state", "staging.db")
	stage, err := staging.Open(statePath, staging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stage.Close() }()
	yesterday := time.Date(2026, 10, 16, 20, 0, 0, 0, time.UTC)
	var rows []staging.Row
	for i := 0; i < 4*60; i++ { // 昨天 20:00–23:59
		for _, subject := range []string{"BTC-USDT", "ETH-USDT"} {
			rows = append(rows, staging.Row{SubjectID: subject, DataTime: yesterday.Add(time.Duration(i) * time.Minute), Values: []any{float64(i), float64(i) + 0.5}})
		}
	}
	storage := &fakeStorage{rows: rows}
	wcfg := workerconfig.Default()
	wcfg.Worker.WorkerID, wcfg.Worker.RootDir = "archive-worker@e2e", root
	files := export.Files{Root: root, Format: export.FormatCSV}
	link := &inProcess{svc: svc.Worker()}
	newWorker := func() *app.App {
		return app.New(app.Options{
			Config: wcfg, Manager: link, Staging: stage, Files: files, Version: "e2e", Now: clock,
			Runner:    &runner.Runner{Source: storage, Staging: stage, Files: files, Pace: instant{}, PageRows: 2000, Now: clock, ReadAttempts: 1},
			DiskUsage: func(string) (uint64, uint64, uint64, error) { return 1 << 40, 1 << 38, 1 << 39, nil },
		})
	}
	worker := newWorker()

	// 1. 创建任务（回补起点在昨天 20:00）：worker 本地循环每分钟拉取启用任务，首次运行从回补起点整段重读。
	created, _ := svc.Mgr().CreateArchiveTask(ctx, &archivepb.CreateArchiveTaskReq{
		SpaceId: "crypto", DatasetId: "ds_1m", BackfillFrom: yesterday.Format(time.RFC3339),
	})
	if created.GetRetInfo().GetCode() != commonpb.ErrorCode_SUCCESS {
		t.Fatalf("create = %v", created.GetRetInfo())
	}

	// 2. worker 心跳、本地跟随一轮（同步等待完成）以及拉取一次性运行（manual/range/import）。
	followOnce := func() {
		t.Helper()
		worker.HeartbeatOnce(ctx)
		worker.FollowOnce(ctx)
	}
	runOnce := func() {
		t.Helper()
		worker.HeartbeatOnce(ctx)
		worker.PullOnce(ctx)
		deadline := time.Now().Add(20 * time.Second)
		for worker.Snapshot().Running > 0 {
			if time.Now().After(deadline) {
				t.Fatal("运行没有结束")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	followOnce()

	// 3. mgr 侧：本地跟随不写 t_archive_runs，直接推进任务与分区登记；昨天的分区在 00:34:25 已过 收盘 + 15 分钟，应已导出。
	runs, _ := svc.Mgr().ListArchiveRuns(ctx, &archivepb.ListArchiveRunsReq{SpaceId: "crypto"})
	if len(runs.GetRuns()) != 0 {
		t.Fatalf("本地跟随不应写运行表: %v", runs.GetRuns())
	}
	parts, _ := svc.Mgr().ListArchivePartitions(ctx, &archivepb.ListArchivePartitionsReq{SpaceId: "crypto", DatasetId: "ds_1m"})
	if len(parts.GetPartitions()) != 1 {
		t.Fatalf("partitions = %v", parts.GetPartitions())
	}
	p := parts.GetPartitions()[0]
	if p.GetPartitionKey() != "2026-10-16" || p.GetStatus() != "exported" || p.GetRowCount() != 2*4*60 || p.GetSubjectCount() != 2 ||
		p.GetFilePath() != "crypto/collect/binance-spot-kline-1m/2026/20261016.csv" || p.GetFileSha256() == "" || p.GetExportCount() != 1 || !strings.HasPrefix(p.GetPreview(), "data_time,subject_id,series_tag,close,open\n") {
		t.Fatalf("partition = %v", p)
	}
	if info, err := os.Stat(files.Abs(p.GetFilePath())); err != nil || fileSHA(t, files.Abs(p.GetFilePath())) != p.GetFileSha256() || uint64(info.Size()) != p.GetFileBytes() {
		t.Fatalf("登记的 sha256/大小要与磁盘文件一致: %v", err)
	}
	// 根目录的对照表列出这个任务目录。
	if raw, err := os.ReadFile(files.Abs("datasets.csv")); err != nil ||
		!strings.HasPrefix(string(raw), "space_id,purpose,dir_name,dataset_id,name,frequency\n") ||
		!strings.Contains(string(raw), "crypto,collect,binance-spot-kline-1m,ds_1m,现货分钟K线,1m\n") {
		t.Fatalf("datasets.csv = %q, %v", raw, err)
	}
	list, _ := svc.Mgr().ListArchiveTasks(ctx, &archivepb.ListArchiveTasksReq{SpaceId: "crypto"})
	task := list.GetTasks()[0]
	if task.GetLastSuccessAt() != now.UnixMilli() || task.GetLastFollowAt() != now.UnixMilli() || task.GetLastFollowError() != "" ||
		task.GetPartitionCount() != 1 || task.GetFileCount() != 1 || task.GetTotalRows() != 480 || task.GetHealth() != "ok" {
		t.Fatalf("task = %v", task)
	}

	// 3b. 下一分钟的本地跟随：变更日志没有新条目，不读行；携带 synced_tasks 且 mgr 不重传 registered_partitions，最近成功时间前进。
	now = time.Date(2026, 10, 17, 0, 35, 25, 0, time.UTC)
	requestsBefore := len(storage.requests)
	followOnce()
	if link.lastSynced != 1 || link.lastRegs != 0 {
		t.Fatalf("稳态 follow 应携带 synced_tasks 且 mgr 不重传 registered_partitions: synced=%d regs=%d", link.lastSynced, link.lastRegs)
	}
	if len(storage.requests) != requestsBefore {
		t.Fatalf("无变更时不应读行: requests=%d", len(storage.requests)-requestsBefore)
	}
	list, _ = svc.Mgr().ListArchiveTasks(ctx, &archivepb.ListArchiveTasksReq{SpaceId: "crypto"})
	if list.GetTasks()[0].GetLastSuccessAt() != now.UnixMilli() || list.GetTasks()[0].GetLastFollowAt() != now.UnixMilli() {
		t.Fatalf("follow 后的任务 = %v", list.GetTasks()[0])
	}

	// 4. 一小时后的本地跟随：没有新数据，不重写文件。
	now = time.Date(2026, 10, 17, 1, 34, 25, 0, time.UTC)
	followOnce()
	again, _ := svc.Mgr().GetArchivePartition(ctx, &archivepb.GetArchivePartitionReq{SpaceId: "crypto", DatasetId: "ds_1m", PartitionKey: "2026-10-16"})
	if again.GetPartition().GetExportCount() != 1 || again.GetPartition().GetFileSha256() != p.GetFileSha256() {
		t.Fatalf("没有变化不应重写: %v", again.GetPartition())
	}

	// 4b. 暂存库整个丢失（分区在 mgr 里是 exported）：worker 按下发的分区登记补齐，没有位点就重建基线，
	// 从最早的分区起整段重读，读到 10-16 的行时读回原文件合并；加一条晚到的行，行数从 480 变成 481，mgr 不判为倒退。
	if err := stage.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(statePath + suffix)
	}
	if stage, err = staging.Open(statePath, staging.Options{}); err != nil {
		t.Fatal(err)
	}
	worker = newWorker()
	storage.rows = append(storage.rows, staging.Row{SubjectID: "XRP-USDT", DataTime: yesterday.Add(2 * time.Hour), Values: []any{3.0, 4.0}})
	now = now.Add(time.Hour)
	followOnce()
	if link.lastSynced != 0 || link.lastRegs != 1 {
		t.Fatalf("暂存库丢失后应按需下发全部已登记分区: synced=%d regs=%d", link.lastSynced, link.lastRegs)
	}
	rebuilt, _ := svc.Mgr().GetArchivePartition(ctx, &archivepb.GetArchivePartitionReq{SpaceId: "crypto", DatasetId: "ds_1m", PartitionKey: "2026-10-16"})
	if rp := rebuilt.GetPartition(); rp.GetRowCount() != 481 || rp.GetSubjectCount() != 3 || rp.GetExportCount() != 2 || rp.GetFilePath() != p.GetFilePath() {
		t.Fatalf("暂存库重建后: %v", rp)
	}

	// 5. 三天之后：分区过了暂存保留期，被定稿，mgr 的定稿边界前进，文件仍在。
	now = time.Date(2026, 10, 20, 1, 34, 25, 0, time.UTC)
	followOnce()
	final, _ := svc.Mgr().GetArchivePartition(ctx, &archivepb.GetArchivePartitionReq{SpaceId: "crypto", DatasetId: "ds_1m", PartitionKey: "2026-10-16"})
	if final.GetPartition().GetStatus() != "final" || final.GetPartition().GetFinalizedAt() == 0 || final.GetPartition().GetRowCount() != 481 {
		t.Fatalf("final = %v", final.GetPartition())
	}
	list, _ = svc.Mgr().ListArchiveTasks(ctx, &archivepb.ListArchiveTasksReq{SpaceId: "crypto"})
	if list.GetTasks()[0].GetFinalUntil() != "2026-10-17T00:00:00Z" {
		t.Fatalf("final_until = %s", list.GetTasks()[0].GetFinalUntil())
	}

	// 6. 补拉区间：读回已定稿的文件、写入晚到的行、重新导出，登记里的行数和导出次数同步更新，并在运行表留一条 range 记录。
	storage.rows = append(storage.rows, staging.Row{SubjectID: "SOL-USDT", DataTime: yesterday.Add(time.Hour), Values: []any{1.0, 2.0}})
	now = now.Add(time.Hour)
	backfill, _ := svc.Mgr().BackfillArchiveRange(ctx, &archivepb.BackfillArchiveRangeReq{SpaceId: "crypto", DatasetId: "ds_1m", RangeStart: "2026-10-16T20:00:00Z", RangeEnd: "2026-10-17T00:00:00Z"})
	if backfill.GetRetInfo().GetCode() != commonpb.ErrorCode_SUCCESS {
		t.Fatalf("backfill = %v", backfill.GetRetInfo())
	}
	runOnce()
	runs, _ = svc.Mgr().ListArchiveRuns(ctx, &archivepb.ListArchiveRunsReq{SpaceId: "crypto"})
	if len(runs.GetRuns()) != 1 || runs.GetRuns()[0].GetKind() != "range" || runs.GetRuns()[0].GetStatus() != "succeeded" {
		t.Fatalf("range runs = %v", runs.GetRuns())
	}
	reopened, _ := svc.Mgr().GetArchivePartition(ctx, &archivepb.GetArchivePartitionReq{SpaceId: "crypto", DatasetId: "ds_1m", PartitionKey: "2026-10-16"})
	rp := reopened.GetPartition()
	if rp.GetStatus() != "final" || rp.GetRowCount() != 482 || rp.GetSubjectCount() != 4 || rp.GetExportCount() != 3 || rp.GetFileSha256() == p.GetFileSha256() {
		t.Fatalf("补拉后: %v", rp)
	}
	if fileSHA(t, files.Abs(rp.GetFilePath())) != rp.GetFileSha256() {
		t.Fatal("重写后的登记要与磁盘文件一致")
	}
}

func (f *fakeStorage) ReadChanges(context.Context, string, string, *source.ChangeCursor) (source.Changes, error) {
	return source.Changes{Next: source.ChangeCursor{StoreID: "store"}}, nil
}
