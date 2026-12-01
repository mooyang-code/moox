package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/stretchr/testify/require"
)

func TestOperationalStatsEmptyAndWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collector.db")
	s, err := Open(&Options{Path: path})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, s.ApplySchema(schema.AllSQL()))
	stats, err := s.OperationalStats(context.Background(), "crypto", 10)
	require.NoError(t, err)
	require.Len(t, stats.Rows, len(OperationalTableKinds))
	for _, kind := range OperationalTableKinds {
		row, ok := stats.Rows[kind]
		require.True(t, ok, "missing monitored table kind %q", kind)
		require.Zero(t, row.Count, kind)
		require.False(t, row.Capped, kind)
	}
	require.Positive(t, stats.DBBytes)
	wal, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Equal(t, wal.Size(), stats.WALBytes)

	require.NoError(t, s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error)
	stats, err = s.OperationalStats(context.Background(), "crypto", 10)
	require.NoError(t, err)
	require.Zero(t, stats.WALBytes)
	bytes, err := databaseFileBytes(filepath.Join(t.TempDir(), "missing-wal"), true)
	require.NoError(t, err)
	require.Zero(t, bytes)
	_, err = databaseFileBytes(filepath.Join(t.TempDir(), "missing-db"), false)
	require.Error(t, err)
}

func TestOperationalStatsSpaceCapped(t *testing.T) {
	s, err := Open(&Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, s.ApplySchema(schema.AllSQL()))
	start := time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC).UnixMilli()
	end := time.Date(2026, 10, 21, 11, 0, 0, 0, time.UTC).UnixMilli()
	for _, subject := range []string{"a", "b", "c"} {
		require.NoError(t, s.db.Exec(`INSERT INTO t_collector_backfill_notices (c_space_id, c_dataset_id, c_frequency, c_subject_id, c_start, c_end, c_origin) VALUES ('crypto', 'd', '1m', ?, ?, ?, 'auto')`, subject, start, end).Error)
	}
	require.NoError(t, s.db.Exec(`INSERT INTO t_collector_backfill_notices (c_space_id, c_dataset_id, c_frequency, c_subject_id, c_start, c_end, c_origin) VALUES ('other', 'd', '1m', 'x', ?, ?, 'auto')`, start, end).Error)
	stats, err := s.OperationalStats(context.Background(), "crypto", 2)
	require.NoError(t, err)
	require.Equal(t, OperationalRowCount{Count: 2, Capped: true}, stats.Rows["backfill_notices"])
	uncapped, err := s.OperationalStats(context.Background(), "crypto", 3)
	require.NoError(t, err)
	require.Equal(t, OperationalRowCount{Count: 3, Capped: false}, uncapped.Rows["backfill_notices"])

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.OperationalStats(ctx, "crypto", 2)
	require.Error(t, err)
	_, err = s.OperationalStats(context.Background(), "", 2)
	require.Error(t, err)
}

func TestOperationalStatsCoversAllCoreLargeTablesAndSpaceIsolation(t *testing.T) {
	s, err := Open(&Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	require.NoError(t, s.ApplySchema(schema.AllSQL()))

	ctx := context.Background()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)

	// 写入 crypto 与 other 两个空间的核心大表数据，验证每张表均按空间准确计数。
	require.NoError(t, s.Backfill().CreateJob(ctx, BackfillJob{
		JobID: "bf-crypto", SpaceID: "crypto", DatasetID: "ds1", Frequency: "1m", From: start, To: end,
	}, []BackfillChunk{
		{DatasetID: "ds1", Frequency: "1m", SubjectID: "BTC", From: start, To: end, ChunkID: "c1"},
		{DatasetID: "ds1", Frequency: "1m", SubjectID: "ETH", From: start, To: end, ChunkID: "c2"},
	}))
	require.NoError(t, s.Backfill().CreateJob(ctx, BackfillJob{
		JobID: "bf-other", SpaceID: "other", DatasetID: "ds1", Frequency: "1m", From: start, To: end,
	}, []BackfillChunk{
		{DatasetID: "ds1", Frequency: "1m", SubjectID: "SOL", From: start, To: end, ChunkID: "c3"},
	}))
	require.NoError(t, s.Backfill().AddAbsences(ctx, []SourceAbsence{
		{SpaceID: "crypto", DatasetID: "ds1", Frequency: "1m", SubjectID: "BTC", From: start, To: end, Bars: 60},
		{SpaceID: "other", DatasetID: "ds1", Frequency: "1m", SubjectID: "SOL", From: start, To: end, Bars: 60},
	}))
	require.NoError(t, s.SubjectExclusions().Set(ctx, []SubjectExclusion{
		{SpaceID: "crypto", SubjectID: "BTC-USDT", Reason: "test", CreatedAt: start},
		{SpaceID: "other", SubjectID: "SOL-USDT", Reason: "test", CreatedAt: start},
	}))
	require.NoError(t, s.Resample().AddSnapshot(ctx, ResampleSnapshot{
		SpaceID: "crypto", TaskID: "t1", EffectiveFrom: start.Unix(), SeriesHash: "h1", Subjects: []string{"BTC"},
	}))
	require.NoError(t, s.db.Exec(`INSERT INTO t_collector_series_timeline (c_space_id, c_dataset_id, c_frequency, c_effective_from) VALUES ('crypto', 'ds1', '1m', ?), ('other', 'ds1', '1m', ?)`, start.Unix(), start.Unix()).Error)
	require.NoError(t, s.db.Exec(`INSERT INTO t_collector_event_outbox (c_event_id, c_space_id, c_event_name, c_subject_token, c_payload) VALUES ('e1', 'crypto', 'evt', 'tok', X'01'), ('e2', 'other', 'evt', 'tok', X'01')`).Error)

	stats, err := s.OperationalStats(ctx, "crypto", 10)
	require.NoError(t, err)
	require.Equal(t, OperationalRowCount{Count: 1, Capped: false}, stats.Rows["backfill_jobs"])
	require.Equal(t, OperationalRowCount{Count: 2, Capped: false}, stats.Rows["backfill_chunks"])
	require.Equal(t, OperationalRowCount{Count: 1, Capped: false}, stats.Rows["source_absences"])
	require.Equal(t, OperationalRowCount{Count: 1, Capped: false}, stats.Rows["subject_exclusions"])
	require.Equal(t, OperationalRowCount{Count: 1, Capped: false}, stats.Rows["resample_snapshots"])
	require.Equal(t, OperationalRowCount{Count: 1, Capped: false}, stats.Rows["series_timeline"])
	require.Equal(t, OperationalRowCount{Count: 1, Capped: false}, stats.Rows["event_outbox"])

	// 验证 join 查询（backfill_chunks）同样遵守 limit 封顶语义。
	capped, err := s.OperationalStats(ctx, "crypto", 1)
	require.NoError(t, err)
	require.Equal(t, OperationalRowCount{Count: 1, Capped: true}, capped.Rows["backfill_chunks"])

	// 验证全部 9 张受监控大表的按空间计数查询均命中索引，不走全表 SCAN。
	assertUsesIndex := func(kind, query string) {
		t.Helper()
		var planRows []struct {
			Detail string `gorm:"column:detail"`
		}
		require.NoError(t, s.db.Raw("EXPLAIN QUERY PLAN "+query, "crypto", 11).Scan(&planRows).Error, kind)
		details := make([]string, len(planRows))
		for i, row := range planRows {
			details[i] = row.Detail
		}
		joined := strings.Join(details, " | ")
		require.NotContains(t, joined, "SCAN t_collector_", "大表 %s 行数统计不得全表扫描，实际计划：%s", kind, joined)
		require.Contains(t, joined, "SEARCH ", "大表 %s 行数统计应命中索引，实际计划：%s", kind, joined)
	}
	for kind, table := range operationalTables {
		assertUsesIndex(kind, "SELECT COUNT(*) FROM (SELECT 1 FROM "+table+" WHERE c_space_id = ? LIMIT ?)")
	}
	for kind, query := range operationalJoinQueries {
		assertUsesIndex(kind, query)
	}
}
