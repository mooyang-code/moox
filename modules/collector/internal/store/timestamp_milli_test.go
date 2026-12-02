package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/stretchr/testify/require"
)

// minUnixMilli 是毫秒量级的下界（2001 年）；按秒写入的当前时间约 1.7e9，远小于它。
const minUnixMilli int64 = 1_000_000_000_000

// milliColumn 直接从 SQLite 读一个时间列，断言它存为整数且是 Unix 毫秒量级。
func milliColumn(t *testing.T, s *Store, table, column, where string, args ...any) int64 {
	t.Helper()
	var row struct {
		Value int64  `gorm:"column:v"`
		Kind  string `gorm:"column:k"`
	}
	query := fmt.Sprintf("SELECT %s AS v, typeof(%s) AS k FROM %s WHERE %s", column, column, table, where)
	require.NoError(t, s.db.Raw(query, args...).Scan(&row).Error, "table=%s col=%s", table, column)
	require.Equal(t, "integer", row.Kind, "table=%s col=%s 应存为 INTEGER", table, column)
	require.GreaterOrEqual(t, row.Value, minUnixMilli, "table=%s col=%s 应为 Unix 毫秒量级", table, column)
	return row.Value
}

// 经仓储方法创建、更新后，c_ctime、c_mtime 都是 Unix 毫秒，且更新后 c_mtime 不早于 c_ctime。
func TestCollectorTablesStoreUnixMilliTimestampsOnCreateAndUpdate(t *testing.T) {
	ctx := context.Background()
	s := newCollectorStore(t)
	// 更新前先等过当前毫秒：同一毫秒内更新时新旧 c_mtime 相等，会触发 c_mtime 触发器改用 SQLite 的 julianday 换算，
	// 浮点取整可能比 Go 时钟小 1 毫秒，与本用例要验的量级无关。
	nextMilli := func() { time.Sleep(2 * time.Millisecond) }
	check := func(table, where string, args ...any) {
		t.Helper()
		ctime := milliColumn(t, s, table, "c_ctime", where, args...)
		mtime := milliColumn(t, s, table, "c_mtime", where, args...)
		require.GreaterOrEqual(t, mtime, ctime, "table=%s 的 c_mtime 不应早于 c_ctime", table)
	}

	// 采集任务表：模型没有 GORM 时间标签，靠写入路径显式赋毫秒。
	require.NoError(t, s.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task-milli", DataType: "kline", CollectParams: `{"frequency":"1m"}`, Enabled: true,
	}))
	check("t_collector_tasks", "c_task_id = ?", "task-milli")
	nextMilli()
	require.NoError(t, s.Tasks().SetEnabled(ctx, "crypto", "task-milli", false))
	check("t_collector_tasks", "c_task_id = ?", "task-milli")

	// 采集计划表：模型带 autoCreateTime:milli / autoUpdateTime:milli。
	plan, err := s.FetchPlans().Create(ctx, "crypto", `{"v":1}`, "{}")
	require.NoError(t, err)
	check("t_collector_fetch_plans", "c_id = ?", plan.ID)
	nextMilli()
	require.NoError(t, s.FetchPlans().Update(ctx, plan.ID, FetchPlanApplying, "{}", ""))
	check("t_collector_fetch_plans", "c_id = ?", plan.ID)

	// 补采作业与分块表。
	from := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	require.NoError(t, s.Backfill().CreateJob(ctx, BackfillJob{JobID: "job-milli", SpaceID: "crypto", DatasetID: "d", Frequency: "1m", From: from, To: from.Add(time.Hour)},
		[]BackfillChunk{{DatasetID: "d", Frequency: "1m", SubjectID: "BTC-USDT", From: from, To: from.Add(time.Hour), ChunkID: "chunk-milli"}}))
	check("t_collector_kline_backfill_jobs", "c_job_id = ?", "job-milli")
	milliColumn(t, s, "t_collector_kline_backfill_chunks", "c_mtime", "c_chunk_id = ?", "chunk-milli")
	nextMilli()
	require.NoError(t, s.Backfill().SetJobStatus(ctx, "job-milli", BackfillRunning, ""))
	check("t_collector_kline_backfill_jobs", "c_job_id = ?", "job-milli")
}

// 不显式赋时间、只靠模型标签由 GORM 自动填时也必须是毫秒：GORM 对整数 CreatedAt/UpdatedAt 默认填秒，漏标会静默写错。
func TestCollectorModelTimeTagsFillUnixMilli(t *testing.T) {
	s := newCollectorStore(t)

	plan := fetchPlanRow{SpaceID: "crypto", Status: FetchPlanPending, Plan: `{"v":1}`, Progress: "{}"}
	require.NoError(t, s.db.Create(&plan).Error)
	milliColumn(t, s, "t_collector_fetch_plans", "c_ctime", "c_id = ?", plan.ID)
	milliColumn(t, s, "t_collector_fetch_plans", "c_mtime", "c_id = ?", plan.ID)
	// 把 c_mtime 改小后只更新别的列，由 autoUpdateTime 标签重新填。
	require.NoError(t, s.db.Exec("UPDATE t_collector_fetch_plans SET c_mtime = 1000 WHERE c_id = ?", plan.ID).Error)
	require.NoError(t, s.db.Model(&plan).Update("c_last_error", "tick").Error)
	milliColumn(t, s, "t_collector_fetch_plans", "c_mtime", "c_id = ?", plan.ID)

	from := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
	job := backfillJobRow{JobID: "job-tag", SpaceID: "crypto", Source: BackfillSourceManual, Kind: BackfillKindGap, From: toUnixMilli(from), To: toUnixMilli(from.Add(time.Hour)), Status: BackfillQueued}
	require.NoError(t, s.db.Create(&job).Error)
	milliColumn(t, s, "t_collector_kline_backfill_jobs", "c_ctime", "c_id = ?", job.ID)
	milliColumn(t, s, "t_collector_kline_backfill_jobs", "c_mtime", "c_id = ?", job.ID)

	absence := sourceAbsenceRow{SpaceID: "crypto", DatasetID: "d", Frequency: "1m", SubjectID: "BTC-USDT", From: toUnixMilli(from), To: toUnixMilli(from.Add(time.Minute)), Bars: 1}
	require.NoError(t, s.db.Create(&absence).Error)
	milliColumn(t, s, "t_collector_source_absences", "c_ctime", "c_subject_id = ?", "BTC-USDT")
}
