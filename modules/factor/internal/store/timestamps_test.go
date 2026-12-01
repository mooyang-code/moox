package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/stretchr/testify/require"
)

const minUnixMilli int64 = 1_000_000_000_000

// 验证因子库全部时间列在创建、更新及 SQLite 默认值/触发器路径下均以整型 Unix 毫秒（>= 1e12）落盘。
func TestFactorTimestampsStoredAsUnixMilliseconds(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	assertIntMilli := func(table, col, where string, args ...any) int64 {
		t.Helper()
		var row struct {
			Typ string `gorm:"column:typ"`
			Val int64  `gorm:"column:val"`
		}
		err := s.db.Raw("SELECT typeof("+col+") AS typ, "+col+" AS val FROM "+table+" WHERE "+where, args...).Scan(&row).Error
		require.NoError(t, err)
		require.Equal(t, "integer", row.Typ, "%s.%s 必须是 integer", table, col)
		require.GreaterOrEqual(t, row.Val, minUnixMilli, "%s.%s 必须是 Unix 毫秒量级", table, col)
		return row.Val
	}

	// 1. 默认分类由建表脚本 DEFAULT 写入，同样应为 Unix 毫秒整数。
	assertIntMilli("t_factor_categories", "c_ctime", "c_category_id = ?", domain.DefaultCategoryID)
	assertIntMilli("t_factor_categories", "c_mtime", "c_category_id = ?", domain.DefaultCategoryID)

	cat, err := s.UpsertCategory(ctx, domain.FactorCategory{CategoryID: "momentum", Name: "动量", SortOrder: 10})
	require.NoError(t, err)
	require.GreaterOrEqual(t, cat.CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, cat.UpdatedAt.UnixMilli(), minUnixMilli)
	assertIntMilli("t_factor_categories", "c_ctime", "c_category_id = ?", "momentum")
	assertIntMilli("t_factor_categories", "c_mtime", "c_category_id = ?", "momentum")

	// 2. 任务创建与更新（含 BindTask 触发器路径与 SetTaskStatus 显式更新路径）。
	require.NoError(t, s.CreateTask(ctx, testTask("task_ts", domain.TaskStatusPending)))
	assertIntMilli("t_factor_tasks", "c_ctime", "c_task_id = ?", "task_ts")
	assertIntMilli("t_factor_tasks", "c_mtime", "c_task_id = ?", "task_ts")
	require.NoError(t, s.SetTaskStatus(ctx, "task_ts", domain.TaskStatusPending, domain.TaskStatusEnabled))
	assertIntMilli("t_factor_tasks", "c_mtime", "c_task_id = ?", "task_ts")
	bound, err := s.BindTask(ctx, "task_ts", "inst-1")
	require.NoError(t, err)
	require.GreaterOrEqual(t, bound.UpdatedAt.UnixMilli(), minUnixMilli)
	assertIntMilli("t_factor_tasks", "c_mtime", "c_task_id = ?", "task_ts")

	// 3. 因子定义创建与更新。
	def := testFactorDef("factor_ts")
	def.CategoryID = "momentum"
	require.NoError(t, s.CreateFactor(ctx, def))
	assertIntMilli("t_factor_defs", "c_ctime", "c_factor_id = ?", "factor_ts")
	assertIntMilli("t_factor_defs", "c_mtime", "c_factor_id = ?", "factor_ts")
	def.Name = "更新后"
	require.NoError(t, s.UpdateFactor(ctx, def))
	assertIntMilli("t_factor_defs", "c_mtime", "c_factor_id = ?", "factor_ts")

	// 4. 任务成员与可变成员参数提交。
	member, err := s.AddMember(ctx, "task_ts", "factor_ts__var", "factor_ts", domain.MemberKindVar, map[string]float64{"span": 10}, domain.MemberStatusDisabled)
	require.NoError(t, err)
	require.GreaterOrEqual(t, member.CreatedAt.UnixMilli(), minUnixMilli)
	assertIntMilli("t_factor_task_members", "c_ctime", "c_task_id = ? AND c_member_key = ?", "task_ts", "factor_ts__var")
	require.NoError(t, s.SetMemberStatus(ctx, "task_ts", "factor_ts__var", domain.MemberStatusDisabled, domain.MemberStatusEnabled))
	assertIntMilli("t_factor_task_members", "c_mtime", "c_task_id = ? AND c_member_key = ?", "task_ts", "factor_ts__var")

	outcomes, err := s.SubmitMemberParams(ctx, "task_ts", 1000, "req-ts", []ParamSubmission{{
		MemberKey: "factor_ts__var",
		Snapshot:  domain.ParamSnapshot{"span": {Default: 20}},
	}})
	require.NoError(t, err)
	require.Equal(t, SubmitAccepted, outcomes[0].Result)
	assertIntMilli("t_factor_member_params", "c_submitted_at", "c_task_id = ? AND c_member_key = ?", "task_ts", "factor_ts__var")
	paramStates, err := s.ListMemberParamStates(ctx, "task_ts")
	require.NoError(t, err)
	require.Len(t, paramStates, 1)
	require.GreaterOrEqual(t, paramStates[0].LastSubmittedAt.UnixMilli(), minUnixMilli)

	// 5. 补算作业创建与更新。
	job, err := s.CreateRecalcJob(ctx, RecalcJob{JobID: "job-ts", TaskID: "task_ts", StartTime: 100, EndTime: 200})
	require.NoError(t, err)
	require.GreaterOrEqual(t, job.CreatedAt.UnixMilli(), minUnixMilli)
	assertIntMilli("t_factor_recalc_jobs", "c_ctime", "c_job_id = ?", "job-ts")
	assertIntMilli("t_factor_recalc_jobs", "c_mtime", "c_job_id = ?", "job-ts")
	updatedJob, err := s.UpdateRecalcJob(ctx, "job-ts", func(j *RecalcJob) error {
		j.Status = RecalcStatusSucceeded
		j.ProgressTime = 200
		return nil
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, updatedJob.UpdatedAt.UnixMilli(), minUnixMilli)
	assertIntMilli("t_factor_recalc_jobs", "c_mtime", "c_job_id = ?", "job-ts")

	// 6. UDF 名称与版本（含 INSERT OR IGNORE 走 DEFAULT 和 SetActiveUdf 更新）。
	created, err := s.PutUdfVersion(ctx, UdfVersion{
		Hash: "sha256:ts", Name: "my_udf", Manifest: `{}`, Wasm: []byte{0x00, 0x61, 0x73, 0x6d},
		SourceRef: "repo@1", SDKVersion: "0.1", Toolchain: "rustc", Report: `{}`,
	})
	require.NoError(t, err)
	require.True(t, created)
	assertIntMilli("t_factor_udfs", "c_ctime", "c_name = ?", "my_udf")
	assertIntMilli("t_factor_udfs", "c_mtime", "c_name = ?", "my_udf")
	assertIntMilli("t_factor_udf_versions", "c_ctime", "c_hash = ?", "sha256:ts")
	require.NoError(t, s.SetActiveUdf(ctx, "my_udf", "sha256:ts"))
	assertIntMilli("t_factor_udfs", "c_mtime", "c_name = ?", "my_udf")
	udfName, udfVersions, err := s.GetUdf(ctx, "my_udf")
	require.NoError(t, err)
	require.GreaterOrEqual(t, udfName.CreatedAt.UnixMilli(), minUnixMilli)
	require.GreaterOrEqual(t, udfName.UpdatedAt.UnixMilli(), minUnixMilli)
	require.Len(t, udfVersions, 1)
	require.GreaterOrEqual(t, udfVersions[0].CreatedAt.UnixMilli(), minUnixMilli)

	// 7. 引擎心跳写入与覆盖更新（不再使用 CURRENT_TIMESTAMP）。
	hbAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, s.SaveEngineHeartbeat(ctx, EngineHeartbeat{EngineID: "eng-1", BootID: "boot-1", At: hbAt}))
	assertIntMilli("t_factor_engine_heartbeat", "c_mtime", "c_id = 1")
	require.NoError(t, s.SaveEngineHeartbeat(ctx, EngineHeartbeat{EngineID: "eng-1", BootID: "boot-2", At: hbAt.Add(time.Minute)}))
	assertIntMilli("t_factor_engine_heartbeat", "c_mtime", "c_id = 1")
}

// 验证 PruneRecalcJobs 的 c_mtime 条件直接按整数毫秒比较并命中 idx_t_factor_recalc_jobs_status 索引，
// 以及按毫秒时间范围查询补算作业的精确边界。
func TestRecalcJobsMillisecondRangeQueryAndIndexPlan(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	seedRecalcParentTask(t, s, "task_range")

	// 1. 验证 EXPLAIN QUERY PLAN 命中 idx_t_factor_recalc_jobs_status。
	var planRows []struct {
		Detail string `gorm:"column:detail"`
	}
	err := s.db.Raw(`
		EXPLAIN QUERY PLAN
		DELETE FROM t_factor_recalc_jobs
		WHERE c_status IN (?, ?, ?)
		  AND c_mtime < ?
	`, RecalcStatusSucceeded, RecalcStatusFailed, RecalcStatusCancelled, int64(1796000000000)).Scan(&planRows).Error
	require.NoError(t, err)
	planDetails := make([]string, len(planRows))
	for i, row := range planRows {
		planDetails[i] = row.Detail
	}
	joined := strings.Join(planDetails, " | ")
	require.Contains(t, joined, "idx_t_factor_recalc_jobs_status", "PruneRecalcJobs 必须命中 (c_status, c_mtime) 索引，实际计划：%s", joined)

	// 2. 按毫秒时间戳范围查询与边界验证（t1 < cutoff == t2 < t3）。
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cutoff := base.Add(-24 * time.Hour)
	seedJob := func(id string, at time.Time) {
		_, createErr := s.CreateRecalcJob(ctx, RecalcJob{
			JobID: id, TaskID: "task_range", StartTime: 100, EndTime: 200, Status: RecalcStatusSucceeded,
		})
		require.NoError(t, createErr)
		require.NoError(t, s.db.Exec(
			`UPDATE t_factor_recalc_jobs SET c_ctime = ?, c_mtime = ? WHERE c_job_id = ?`,
			at.UnixMilli(), at.UnixMilli(), id,
		).Error)
	}
	seedJob("job_before", cutoff.Add(-time.Millisecond))
	seedJob("job_exact", cutoff)
	seedJob("job_after", cutoff.Add(time.Millisecond))

	// 验证区间查询 [cutoff, cutoff+1ms] 只命中 job_exact 和 job_after。
	var inRange []string
	require.NoError(t, s.db.Raw(
		`SELECT c_job_id FROM t_factor_recalc_jobs WHERE c_task_id = ? AND c_ctime >= ? AND c_ctime <= ? ORDER BY c_ctime ASC`,
		"task_range", cutoff.UnixMilli(), cutoff.Add(time.Millisecond).UnixMilli(),
	).Scan(&inRange).Error)
	require.Equal(t, []string{"job_exact", "job_after"}, inRange)

	// PruneRecalcJobs 仅删严格早于 cutoff（差 1 毫秒）的 job_before，保留 job_exact 与 job_after。
	deleted, err := s.PruneRecalcJobs(ctx, base, 24*time.Hour, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted)
	remaining, err := s.ListRecalcJobs(ctx, RecalcJobFilter{TaskID: "task_range"})
	require.NoError(t, err)
	require.Len(t, remaining, 2)
	require.Equal(t, []string{"job_after", "job_exact"}, []string{remaining[0].JobID, remaining[1].JobID})
}
