package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"gorm.io/gorm"
)

const (
	RecalcStatusQueued    = "queued"
	RecalcStatusRunning   = "running"
	RecalcStatusSucceeded = "succeeded"
	RecalcStatusFailed    = "failed"
	RecalcStatusCancelled = "cancelled"

	// DefaultRecalcJobRetention 是已完结历史补算作业的默认保留窗口。
	DefaultRecalcJobRetention = 30 * 24 * time.Hour
	// DefaultRecalcJobKeepPerTask 是每个因子任务默认最多保留的已完结历史补算作业数量。
	DefaultRecalcJobKeepPerTask = 200
)

// RecalcJob is the durable state needed to queue, resume, inspect, or cancel
// one asynchronous factor-task recalculation.
type RecalcJob struct {
	JobID        string   `json:"job_id"`
	TaskID       string   `json:"task_id"`
	Members      []string `json:"members"`
	Subjects     []string `json:"subjects"`
	StartTime    int64    `json:"start_time"`
	EndTime      int64    `json:"end_time"`
	Status       string   `json:"status"`
	ProgressTime int64    `json:"progress_time"`
	Error        string   `json:"error"`
	// DefaultFilled 是按默认参数新补的期次（成员键 → 闭区间 [起始秒, 结束秒] 列表，相邻期次已合并）：
	// 原行不存在、或原行的 __params 里没有这个成员，只能用默认参数算出来，与当时的实时结果不保证一致。
	DefaultFilled map[string][]TimeRange `json:"default_filled,omitempty"`
	// Avoid 是避让频率的规范写法（packages/avoidwin），none 表示不避让。
	Avoid     string    `json:"avoid"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TimeRange 是 Unix 秒的闭区间。
type TimeRange = domain.TimeRange

func encodeDefaultFilled(filled map[string][]TimeRange) (string, error) {
	pairs := make(map[string][][2]int64, len(filled))
	for key, ranges := range filled {
		for _, r := range ranges {
			pairs[key] = append(pairs[key], [2]int64{r.Start, r.End})
		}
	}
	raw, err := json.Marshal(pairs)
	return string(raw), err
}

func decodeDefaultFilled(raw string) (map[string][]TimeRange, error) {
	var pairs map[string][][2]int64
	if err := json.Unmarshal([]byte(raw), &pairs); err != nil {
		return nil, err
	}
	if len(pairs) == 0 {
		return nil, nil
	}
	filled := make(map[string][]TimeRange, len(pairs))
	for key, list := range pairs {
		for _, pair := range list {
			filled[key] = append(filled[key], TimeRange{Start: pair[0], End: pair[1]})
		}
	}
	return filled, nil
}

// recalcJobColumns is the column list every recalc job read selects, in the
// order of recalcJobRow.
const recalcJobColumns = `c_job_id, c_task_id, c_members_json, c_subjects_json,
	 c_start_time, c_end_time, c_status, c_progress_time, c_error,
	 c_default_filled_json, c_avoid, c_ctime, c_mtime`

type recalcJobRow struct {
	JobID         string    `gorm:"column:c_job_id"`
	TaskID        string    `gorm:"column:c_task_id"`
	MembersJSON   string    `gorm:"column:c_members_json"`
	SubjectsJSON  string    `gorm:"column:c_subjects_json"`
	StartTime     int64     `gorm:"column:c_start_time"`
	EndTime       int64     `gorm:"column:c_end_time"`
	Status        string    `gorm:"column:c_status"`
	ProgressTime  int64     `gorm:"column:c_progress_time"`
	Error         string    `gorm:"column:c_error"`
	DefaultFilled string    `gorm:"column:c_default_filled_json"`
	Avoid         string    `gorm:"column:c_avoid"`
	CreatedAt     time.Time `gorm:"column:c_ctime"`
	UpdatedAt     time.Time `gorm:"column:c_mtime"`
}

func (r recalcJobRow) job() (RecalcJob, error) {
	members, err := unmarshalStringSlice(r.MembersJSON)
	if err != nil {
		return RecalcJob{}, fmt.Errorf("decode recalc members: %w", err)
	}
	subjects, err := unmarshalStringSlice(r.SubjectsJSON)
	if err != nil {
		return RecalcJob{}, fmt.Errorf("decode recalc subjects: %w", err)
	}
	filled, err := decodeDefaultFilled(r.DefaultFilled)
	if err != nil {
		return RecalcJob{}, fmt.Errorf("decode recalc default filled: %w", err)
	}
	return RecalcJob{
		JobID: r.JobID, TaskID: r.TaskID,
		Members: members, Subjects: subjects,
		StartTime: r.StartTime, EndTime: r.EndTime, Status: r.Status,
		ProgressTime: r.ProgressTime, Error: r.Error, DefaultFilled: filled, Avoid: r.Avoid,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}, nil
}

// CreateRecalcJob 按 c_job_id 幂等写入补算作业；同 job_id 已存在时直接返回已有记录。
func (s *Store) CreateRecalcJob(ctx context.Context, job RecalcJob) (RecalcJob, error) {
	if s == nil || s.db == nil {
		return RecalcJob{}, fmt.Errorf("factor database is not open")
	}
	job, membersJSON, subjectsJSON, err := normalizeRecalcJob(job)
	if err != nil {
		return RecalcJob{}, err
	}
	var stored RecalcJob
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		stored, err = insertRecalcJob(tx, job, membersJSON, subjectsJSON)
		return err
	})
	if err != nil {
		return RecalcJob{}, err
	}
	return stored, nil
}

func normalizeRecalcJob(job RecalcJob) (RecalcJob, string, string, error) {
	job.JobID = strings.TrimSpace(job.JobID)
	job.TaskID = strings.TrimSpace(job.TaskID)
	if job.JobID == "" || job.TaskID == "" || job.EndTime <= job.StartTime {
		return RecalcJob{}, "", "", fmt.Errorf("recalc job identity or time range is invalid")
	}
	if job.Status == "" {
		job.Status = RecalcStatusQueued
	}
	if job.Members == nil {
		job.Members = []string{}
	}
	if job.Subjects == nil {
		job.Subjects = []string{}
	}
	membersJSON, err := marshalStringSlice(job.Members)
	if err != nil {
		return RecalcJob{}, "", "", err
	}
	subjectsJSON, err := marshalStringSlice(job.Subjects)
	if err != nil {
		return RecalcJob{}, "", "", err
	}
	return job, membersJSON, subjectsJSON, nil
}

func insertRecalcJob(tx *gorm.DB, job RecalcJob, membersJSON, subjectsJSON string) (RecalcJob, error) {
	now := time.Now().UTC()
	result := tx.Exec(`
		INSERT INTO t_factor_recalc_jobs
		(c_job_id, c_task_id, c_members_json, c_subjects_json,
		 c_start_time, c_end_time, c_status, c_progress_time, c_error, c_avoid, c_ctime, c_mtime)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(c_job_id) DO NOTHING
	`, job.JobID, job.TaskID, membersJSON, subjectsJSON,
		job.StartTime, job.EndTime, job.Status, job.ProgressTime, job.Error, job.Avoid, now, now)
	if result.Error != nil {
		return RecalcJob{}, result.Error
	}
	return readRecalcJob(tx, job.JobID)
}

// UpdateRecalcJob atomically applies a mutation, retaining monotonic progress
// and preventing cancelled jobs from being restarted.
func (s *Store) UpdateRecalcJob(ctx context.Context, jobID string, mutate func(*RecalcJob) error) (RecalcJob, error) {
	if s == nil || s.db == nil {
		return RecalcJob{}, fmt.Errorf("factor database is not open")
	}
	if mutate == nil {
		return RecalcJob{}, fmt.Errorf("recalc job mutation is required")
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return RecalcJob{}, fmt.Errorf("recalc job id is required")
	}
	var updated RecalcJob
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row recalcJobRow
		result := tx.Raw(`
			SELECT `+recalcJobColumns+`
			FROM t_factor_recalc_jobs WHERE c_job_id = ?
		`, jobID).Scan(&row)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		current, err := row.job()
		if err != nil {
			return err
		}
		candidate := current
		if err := mutate(&candidate); err != nil {
			return err
		}
		if candidate.ProgressTime < current.ProgressTime {
			candidate.ProgressTime = current.ProgressTime
		}
		if current.Status == RecalcStatusCancelled {
			candidate.Status = RecalcStatusCancelled
			candidate.ProgressTime = current.ProgressTime
		}
		if current.Status == RecalcStatusSucceeded || current.Status == RecalcStatusFailed {
			candidate.Status = current.Status
			candidate.ProgressTime = current.ProgressTime
		}
		result = tx.Exec(`
			UPDATE t_factor_recalc_jobs SET c_status = ?, c_progress_time = ?, c_error = ?, c_mtime = ?
			WHERE c_job_id = ?
		`, candidate.Status, candidate.ProgressTime, candidate.Error, time.Now().UTC(), jobID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		var fresh recalcJobRow
		result = tx.Raw(`
			SELECT `+recalcJobColumns+`
			FROM t_factor_recalc_jobs WHERE c_job_id = ?
		`, jobID).Scan(&fresh)
		if result.Error != nil {
			return result.Error
		}
		updated, err = fresh.job()
		return err
	})
	return updated, err
}

// GetRecalcJob returns one job by id.
func (s *Store) GetRecalcJob(ctx context.Context, jobID string) (RecalcJob, error) {
	if s == nil || s.db == nil {
		return RecalcJob{}, fmt.Errorf("factor database is not open")
	}
	return readRecalcJob(s.db.WithContext(ctx), strings.TrimSpace(jobID))
}

// RecalcJobFilter narrows ListRecalcJobs; zero fields match everything.
type RecalcJobFilter struct {
	TaskID   string
	Statuses []string
}

// ListRecalcJobs returns jobs newest first, optionally restricted to one factor task and statuses.
func (s *Store) ListRecalcJobs(ctx context.Context, filter RecalcJobFilter) ([]RecalcJob, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("factor database is not open")
	}
	query := `SELECT ` + recalcJobColumns + `
	 FROM t_factor_recalc_jobs`
	var conditions []string
	var args []any
	if taskID := strings.TrimSpace(filter.TaskID); taskID != "" {
		conditions = append(conditions, "c_task_id = ?")
		args = append(args, taskID)
	}
	var statuses []string
	for _, status := range filter.Statuses {
		if status = strings.TrimSpace(status); status != "" {
			statuses = append(statuses, status)
		}
	}
	if len(statuses) > 0 {
		conditions = append(conditions, "c_status IN ("+strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")+")")
		for _, status := range statuses {
			args = append(args, status)
		}
	}
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}
	query += " ORDER BY c_ctime DESC, c_job_id"
	var rows []recalcJobRow
	if err := s.db.WithContext(ctx).Raw(query, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	jobs := make([]RecalcJob, 0, len(rows))
	for _, row := range rows {
		job, err := row.job()
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// PruneRecalcJobs 清理已完结（succeeded/failed/cancelled）的历史补算作业，防止 t_factor_recalc_jobs 无限膨胀：
//   - retention > 0 时，删除 c_mtime 早于 now - retention 的已完结作业；
//   - keepPerTask > 0 时，每个任务仅保留最新 keepPerTask 条已完结作业（按 c_ctime DESC, c_job_id DESC）。
//
// 排队中或执行中的作业（queued/running）永不清理。返回本次删除的记录条数。
func (s *Store) PruneRecalcJobs(ctx context.Context, now time.Time, retention time.Duration, keepPerTask int) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("factor database is not open")
	}
	if retention <= 0 && keepPerTask <= 0 {
		return 0, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	var deleted int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if retention > 0 {
			cutoff := now.Add(-retention).Format(time.RFC3339Nano)
			res := tx.Exec(`
				DELETE FROM t_factor_recalc_jobs
				WHERE c_status IN (?, ?, ?)
				  AND julianday(c_mtime) < julianday(?)
			`, RecalcStatusSucceeded, RecalcStatusFailed, RecalcStatusCancelled, cutoff)
			if res.Error != nil {
				return res.Error
			}
			deleted += res.RowsAffected
		}
		if keepPerTask > 0 {
			res := tx.Exec(`
				DELETE FROM t_factor_recalc_jobs
				WHERE c_job_id IN (
					SELECT c_job_id FROM (
						SELECT c_job_id,
						       ROW_NUMBER() OVER (
						           PARTITION BY c_task_id
						           ORDER BY julianday(c_ctime) DESC, c_job_id DESC
						       ) AS rn
						FROM t_factor_recalc_jobs
						WHERE c_status IN (?, ?, ?)
					)
					WHERE rn > ?
				)
			`, RecalcStatusSucceeded, RecalcStatusFailed, RecalcStatusCancelled, keepPerTask)
			if res.Error != nil {
				return res.Error
			}
			deleted += res.RowsAffected
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}
