package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Worker 是 worker 最近一次心跳的状态。
type Worker struct {
	WorkerID string
	// HostID 是 worker 自报的所在主机 ID。
	HostID  string
	Version string
	RootDir string
	// 磁盘：总量、可用（worker 按它判断）、已用，以及 worker 配置的可用空间下限。
	DiskTotalBytes uint64
	DiskFreeBytes  uint64
	DiskUsedBytes  uint64
	MinFreeBytes   uint64
	StagingBytes   uint64
	Maintaining    bool
	// ClaimPaused 是 worker 自报的“可用空间低于下限，已暂停跟随与领取新运行”。
	ClaimPaused   bool
	PacingJSON    string
	RunningRunIDs []string
	LastHeartbeat time.Time
	// ObjectStoreJSON 是心跳带来的对象存储摘要（ObjectStoreInfo 的 JSON，不含凭据）；endpoint 为空表示没有配置。
	ObjectStoreJSON string
}

const workerColumns = `c_worker_id, c_host_id, c_version, c_root_dir, c_disk_total_bytes, c_disk_free_bytes, c_disk_used_bytes, c_min_free_bytes,
c_staging_bytes, c_maintaining, c_claim_paused, c_pacing_json, c_running_json, c_last_heartbeat_at, c_object_store_json`

func scanWorker(row rowScanner) (Worker, error) {
	var w Worker
	var maintaining, claimPaused int
	var running string
	var heartbeat timeValue
	err := row.Scan(&w.WorkerID, &w.HostID, &w.Version, &w.RootDir, &w.DiskTotalBytes, &w.DiskFreeBytes, &w.DiskUsedBytes, &w.MinFreeBytes,
		&w.StagingBytes, &maintaining, &claimPaused,
		&w.PacingJSON, &running, &heartbeat, &w.ObjectStoreJSON)
	if err != nil {
		return Worker{}, err
	}
	w.Maintaining = maintaining == 1
	w.ClaimPaused = claimPaused == 1
	w.LastHeartbeat = heartbeat.Time
	if running != "" {
		_ = json.Unmarshal([]byte(running), &w.RunningRunIDs)
	}
	return w, nil
}

// ReclaimResult 是 worker 启动首次心跳时立即收回旧运行的结果。
type ReclaimResult struct {
	Requeued      int
	FailedImports int
}

// WorkerRestartedImportFailed 是 worker 重启收回 running 中的导入运行时记录的失败原因。
const WorkerRestartedImportFailed = "worker 重启，导入运行已中止；用同一条 moox-cli import 命令重跑会按断点跳过已写批次"

// Heartbeat 记下 worker 最近一次心跳的状态。部署里只有一个 worker：表里只留这一行，换过 worker_id 的旧行随之删除。
// justStarted 为 true 表示 worker 刚启动完成首次握手：在同一事务内立即收回仍为 running 的旧运行（import 标 failed，其余重置回 queued）。
func (s *Store) Heartbeat(ctx context.Context, w Worker, now time.Time, justStarted bool) (ReclaimResult, error) {
	running, _ := json.Marshal(w.RunningRunIDs)
	if w.RunningRunIDs == nil {
		running = []byte("[]")
	}
	maintaining, claimPaused := 0, 0
	if w.Maintaining {
		maintaining = 1
	}
	if w.ClaimPaused {
		claimPaused = 1
	}
	objectStore := w.ObjectStoreJSON
	if objectStore == "" {
		objectStore = "{}"
	}
	var reclaimed ReclaimResult
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM t_archive_workers WHERE c_worker_id != ?`, w.WorkerID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, upsertWorker,
			w.WorkerID, w.HostID, w.Version, w.RootDir, w.DiskTotalBytes, w.DiskFreeBytes, w.DiskUsedBytes, w.MinFreeBytes, w.StagingBytes, maintaining, claimPaused,
			w.PacingJSON, string(running), millisOf(now), objectStore); err != nil {
			return err
		}
		if !justStarted {
			return nil
		}
		impRes, err := tx.ExecContext(ctx, reclaimRunningImports, millisOf(now), WorkerRestartedImportFailed)
		if err != nil {
			return err
		}
		if n, _ := impRes.RowsAffected(); n > 0 {
			reclaimed.FailedImports = int(n)
		}
		reqRes, err := tx.ExecContext(ctx, reclaimRunningOthers)
		if err != nil {
			return err
		}
		if n, _ := reqRes.RowsAffected(); n > 0 {
			reclaimed.Requeued = int(n)
		}
		return nil
	})
	return reclaimed, err
}

// GetWorker 返回 worker 最近一次心跳的状态；ok 为 false 表示还没有 worker 心跳过。
func (s *Store) GetWorker(ctx context.Context) (Worker, bool, error) {
	w, err := scanWorker(s.db.QueryRowContext(ctx, queryWorker))
	if errors.Is(err, sql.ErrNoRows) {
		return Worker{}, false, nil
	}
	if err != nil {
		return Worker{}, false, err
	}
	return w, true, nil
}

// 以下语句整条写成常量，避免在调用处拼接 SQL。
const (
	queryWorker  = `SELECT ` + workerColumns + ` FROM t_archive_workers LIMIT 1`
	upsertWorker = `INSERT INTO t_archive_workers (c_worker_id, c_host_id, c_version, c_root_dir, c_disk_total_bytes, c_disk_free_bytes,
c_disk_used_bytes, c_min_free_bytes, c_staging_bytes, c_maintaining, c_claim_paused, c_pacing_json, c_running_json, c_last_heartbeat_at, c_object_store_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (c_worker_id) DO UPDATE SET c_host_id = excluded.c_host_id, c_version = excluded.c_version, c_root_dir = excluded.c_root_dir,
c_disk_total_bytes = excluded.c_disk_total_bytes, c_disk_free_bytes = excluded.c_disk_free_bytes, c_disk_used_bytes = excluded.c_disk_used_bytes,
c_min_free_bytes = excluded.c_min_free_bytes, c_staging_bytes = excluded.c_staging_bytes, c_maintaining = excluded.c_maintaining,
c_claim_paused = excluded.c_claim_paused, c_pacing_json = excluded.c_pacing_json, c_running_json = excluded.c_running_json,
c_last_heartbeat_at = excluded.c_last_heartbeat_at, c_object_store_json = excluded.c_object_store_json`
	reclaimRunningImports = `UPDATE t_archive_runs SET c_status = 'failed', c_finished_at = ?, c_lease_token = '', c_lease_until = 0, c_message = ?
WHERE c_status = 'running' AND c_kind = 'import'`
	reclaimRunningOthers = `UPDATE t_archive_runs SET c_status = 'queued', c_started_at = 0, c_finished_at = 0, c_lease_token = '', c_lease_until = 0,
c_subjects_done = 0, c_request_count = 0, c_bytes_read = 0, c_rows_read = 0, c_rows_added = 0, c_rows_changed = 0,
c_partitions_exported = 0, c_partitions_finalized = 0, c_partitions_uploaded = 0, c_unrecoverable_json = '[]', c_message = ''
WHERE c_status = 'running' AND c_kind != 'import'`
)
