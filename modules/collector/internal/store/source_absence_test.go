package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/stretchr/testify/require"
)

func TestSourceAbsencesCleanupBeforeAndIndexPlan(t *testing.T) {
	db, err := Open(&Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.ApplySchema(schema.AllSQL()))

	repo := db.Backfill()
	ctx := context.Background()
	cutoff := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	require.NoError(t, repo.AddAbsences(ctx, []SourceAbsence{
		// 完全早于保留期边界 -> 应删除。
		{SpaceID: "crypto", DatasetID: "ds_short", Frequency: "1m", SubjectID: "BTC", From: cutoff.Add(-3 * time.Hour), To: cutoff.Add(-2 * time.Hour), Bars: 60},
		// 恰好结束在保留期边界（半开区间 [from, cutoff) 与 [cutoff, +∞) 无交集）-> 应删除。
		{SpaceID: "crypto", DatasetID: "ds_short", Frequency: "1m", SubjectID: "ETH", From: cutoff.Add(-time.Hour), To: cutoff, Bars: 60},
		// 跨越保留期边界（c_from < cutoff < c_to）-> 不得误删。
		{SpaceID: "crypto", DatasetID: "ds_short", Frequency: "1m", SubjectID: "SOL", From: cutoff.Add(-time.Hour), To: cutoff.Add(time.Minute), Bars: 61},
		// 完全落在保留期内 -> 不得误删。
		{SpaceID: "crypto", DatasetID: "ds_short", Frequency: "1m", SubjectID: "ADA", From: cutoff, To: cutoff.Add(time.Hour), Bars: 60},
		// 其他数据集与其他空间 -> 不得误删。
		{SpaceID: "crypto", DatasetID: "ds_other", Frequency: "1m", SubjectID: "BTC", From: cutoff.Add(-5 * time.Hour), To: cutoff.Add(-4 * time.Hour), Bars: 60},
		{SpaceID: "stockus", DatasetID: "ds_short", Frequency: "1d", SubjectID: "AAPL", From: cutoff.Add(-5 * time.Hour), To: cutoff.Add(-4 * time.Hour), Bars: 1},
	}))

	datasets, err := repo.AbsenceDatasets(ctx, "crypto")
	require.NoError(t, err)
	require.Equal(t, []string{"ds_other", "ds_short"}, datasets)

	// 验证清理 SQL 命中 idx_t_collector_source_absences_to 索引。
	var planRows []struct {
		Detail string `gorm:"column:detail"`
	}
	require.NoError(t, db.db.Raw(
		`EXPLAIN QUERY PLAN DELETE FROM t_collector_source_absences WHERE c_space_id = ? AND c_dataset_id = ? AND c_to <= ?`,
		"crypto", "ds_short", cutoff.UnixMilli(),
	).Scan(&planRows).Error)
	plan := make([]string, len(planRows))
	for i, row := range planRows {
		plan[i] = row.Detail
	}
	joined := strings.Join(plan, " | ")
	require.Contains(t, joined, "idx_t_collector_source_absences_to", "清理语句应命中 (c_space_id, c_dataset_id, c_to) 索引，实际计划：%s", joined)

	deleted, err := repo.CleanupAbsencesBefore(ctx, "crypto", "ds_short", cutoff)
	require.NoError(t, err)
	require.Equal(t, int64(2), deleted)

	var remainingShort []string
	require.NoError(t, db.db.Raw(
		`SELECT c_subject_id FROM t_collector_source_absences WHERE c_space_id = 'crypto' AND c_dataset_id = 'ds_short' ORDER BY c_subject_id`,
	).Scan(&remainingShort).Error)
	require.Equal(t, []string{"ADA", "SOL"}, remainingShort)

	// 其他数据集与其他空间记录完好。
	var otherCount int64
	require.NoError(t, db.db.Raw(`SELECT COUNT(*) FROM t_collector_source_absences WHERE NOT (c_space_id = 'crypto' AND c_dataset_id = 'ds_short')`).Scan(&otherCount).Error)
	require.Equal(t, int64(2), otherCount)

	// 再次执行幂等。
	deleted, err = repo.CleanupAbsencesBefore(ctx, "crypto", "ds_short", cutoff)
	require.NoError(t, err)
	require.Zero(t, deleted)
}
