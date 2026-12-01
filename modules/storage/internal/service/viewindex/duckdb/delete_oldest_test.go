//go:build cgo

package duckdb

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/viewindex"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

// deleteOldestTestIndex 建一个三个序列的 1m 索引：A 有 15 根、B 有 12 根、C 有 6 根，时间都从 base 起逐分钟递增。
func deleteOldestTestIndex(t *testing.T) (*IndexManager, time.Time) {
	t.Helper()
	ctx := context.Background()
	m, err := OpenIndexManager(IndexManagerOptions{Root: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	require.NoError(t, m.Prepare(ctx, "idx", viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash",
		DatasetCreatedAt: 1793491200000,
		Columns:          []*viewindex.Column{{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}},
	}))
	base := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	var writes []viewindex.RowWrite
	for subject, bars := range map[string]int{"A": 15, "B": 12, "C": 6} {
		for i := 0; i < bars; i++ {
			writes = append(writes, viewindex.RowWrite{
				Key: viewindex.RowKey{Key: &pb.RowKey{SpaceId: "s", DatasetId: "prices", Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
					SubjectId: subject, Frequency: "1m", DataTime: base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339), SeriesTag: "venue:x",
				}}}},
				Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: float64(i)}}}},
			})
		}
	}
	require.NoError(t, m.Write(ctx, "idx", viewindex.ViewIndexWriteBatch{RowWrites: writes, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}))
	return m, base
}

// seriesState 返回某个序列计数表里的根数、实际行数与最早一根的时间。
func seriesState(t *testing.T, m *IndexManager, subject string) (counted, actual int, oldest time.Time) {
	t.Helper()
	db, _, _, _, err := m.getIndex(context.Background(), "idx")
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(`SELECT row_count FROM view_series_counts WHERE subject_id = ?`, subject).Scan(&counted))
	require.NoError(t, db.QueryRow(`SELECT count(*), min(data_time) FROM view_rows WHERE subject_id = ?`, subject).Scan(&actual, &oldest))
	return counted, actual, oldest
}

func TestDeleteOldestRowsKeepsNewestBarsPerSeries(t *testing.T) {
	ctx := context.Background()
	m, base := deleteOldestTestIndex(t)

	cuts, err := m.PlanOldestRows(ctx, "idx", 10, 64, 100)
	require.NoError(t, err)
	require.Len(t, cuts, 2, "只有超出 10 根的 A、B 需要删除")
	require.Equal(t, "A", cuts[0].SubjectID, "超出最多的序列排在前面")
	require.Equal(t, uint64(5), cuts[0].Rows)
	require.Equal(t, base.Add(5*time.Minute), cuts[0].Before.UTC(), "A 的分界是第 6 旧的那根")
	require.Equal(t, uint64(2), cuts[1].Rows)

	before, err := m.StatMetadata(ctx, "idx")
	require.NoError(t, err)
	time.Sleep(2 * time.Millisecond)
	deleted, err := m.DeleteOldestRows(ctx, "idx", cuts)
	require.NoError(t, err)
	require.Equal(t, uint64(7), deleted)
	after, err := m.StatMetadata(ctx, "idx")
	require.NoError(t, err)
	require.NotEqual(t, before.UpdatedAt, after.UpdatedAt, "删除必须更新修改时间，分页读取才能发现数据变了")
	for subject, wantOldest := range map[string]time.Time{"A": base.Add(5 * time.Minute), "B": base.Add(2 * time.Minute)} {
		counted, actual, oldest := seriesState(t, m, subject)
		require.Equal(t, 10, counted, "%s 的计数应减到保留根数", subject)
		require.Equal(t, 10, actual, "%s 只剩最新的 10 根", subject)
		require.Equal(t, wantOldest, oldest.UTC(), "%s 删掉的必须是最旧的数据", subject)
	}
	counted, actual, _ := seriesState(t, m, "C")
	require.Equal(t, 6, counted)
	require.Equal(t, 6, actual, "没超出保留根数的序列不动")

	from, err := m.FinishOldestRowsDelete(ctx, "idx", 10)
	require.NoError(t, err)
	require.Equal(t, canonicalCoverageTime(base), from, "C 仍从 base 开始，覆盖起点不变")
	stats, err := m.StatMetadata(ctx, "idx")
	require.NoError(t, err)
	require.Equal(t, from, stats.IndexedFrom)
	require.Equal(t, uint64(10), stats.RowsPerSeries, "没有记录保留根数的索引，删除后应记为 keep")

	again, err := m.PlanOldestRows(ctx, "idx", 10, 64, 100)
	require.NoError(t, err)
	require.Empty(t, again, "删到保留根数后不再有要删的")
}

func TestPlanOldestRowsHonoursRowBudgetAndSeriesLimit(t *testing.T) {
	ctx := context.Background()
	m, base := deleteOldestTestIndex(t)

	cuts, err := m.PlanOldestRows(ctx, "idx", 10, 64, 3)
	require.NoError(t, err)
	require.Len(t, cuts, 1, "额度 3 行只够 A 的一部分")
	require.Equal(t, uint64(3), cuts[0].Rows)
	require.Equal(t, base.Add(3*time.Minute), cuts[0].Before.UTC())
	deleted, err := m.DeleteOldestRows(ctx, "idx", cuts)
	require.NoError(t, err)
	require.Equal(t, uint64(3), deleted)
	counted, actual, oldest := seriesState(t, m, "A")
	require.Equal(t, 12, counted)
	require.Equal(t, 12, actual)
	require.Equal(t, base.Add(3*time.Minute), oldest.UTC())

	cuts, err = m.PlanOldestRows(ctx, "idx", 10, 1, 100)
	require.NoError(t, err)
	require.Len(t, cuts, 1, "每批最多 1 个序列")
}

func TestFinishOldestRowsDeleteMovesCoverageForwardAndStatCannotMoveItBack(t *testing.T) {
	ctx := context.Background()
	m, base := deleteOldestTestIndex(t)
	db, _, _, _, err := m.getIndex(ctx, "idx")
	require.NoError(t, err)
	// 去掉 C，让最早的数据只在 A、B 上，删除后覆盖起点应前移。
	_, err = db.Exec(`DELETE FROM view_rows WHERE subject_id = 'C'`)
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM view_series_counts WHERE subject_id = 'C'`)
	require.NoError(t, err)

	cuts, err := m.PlanOldestRows(ctx, "idx", 10, 64, 100)
	require.NoError(t, err)
	_, err = m.DeleteOldestRows(ctx, "idx", cuts)
	require.NoError(t, err)
	from, err := m.FinishOldestRowsDelete(ctx, "idx", 10)
	require.NoError(t, err)
	require.Equal(t, canonicalCoverageTime(base.Add(2*time.Minute)), from, "B 剩下的最早一根是第 3 分钟")
	stats, err := m.StatMetadata(ctx, "idx")
	require.NoError(t, err)
	require.Equal(t, from, stats.IndexedFrom)

	// Stat 只读合并，不写回 view_meta，且以实际最早时间为下限，不把起点改回去。
	fullStats, err := m.Stat(ctx, "idx")
	require.NoError(t, err)
	require.Equal(t, from, fullStats.IndexedFrom, "Stat 返回的覆盖起点应以实际最早时间为下限")
	stats, err = m.StatMetadata(ctx, "idx")
	require.NoError(t, err)
	require.Equal(t, from, stats.IndexedFrom)
}

func TestDeleteOldestRowsHandlesEmptySeriesTagAndOtherFrequency(t *testing.T) {
	ctx := context.Background()
	m, base := deleteOldestTestIndex(t)
	var writes []viewindex.RowWrite
	for _, freq := range []string{"1m", "5m"} {
		for i := 0; i < 12; i++ {
			writes = append(writes, viewindex.RowWrite{
				Key: viewindex.RowKey{Key: &pb.RowKey{SpaceId: "s", DatasetId: "prices", Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
					SubjectId: "D", Frequency: freq, DataTime: base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339), SeriesTag: "",
				}}}},
				Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: float64(i)}}}},
			})
		}
	}
	require.NoError(t, m.Write(ctx, "idx", viewindex.ViewIndexWriteBatch{RowWrites: writes, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}))
	cuts, err := m.PlanOldestRows(ctx, "idx", 10, 64, 100)
	require.NoError(t, err)
	_, err = m.DeleteOldestRows(ctx, "idx", cuts)
	require.NoError(t, err)
	db, _, _, _, err := m.getIndex(ctx, "idx")
	require.NoError(t, err)
	for _, freq := range []string{"1m", "5m"} {
		var counted, actual int
		require.NoError(t, db.QueryRow(`SELECT row_count FROM view_series_counts WHERE subject_id = 'D' AND freq = ? AND series_tag = ''`, freq).Scan(&counted))
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM view_rows WHERE subject_id = 'D' AND freq = ? AND series_tag = ''`, freq).Scan(&actual))
		require.Equal(t, 10, counted, "freq=%s 的空序列标签计数", freq)
		require.Equal(t, 10, actual, "freq=%s 的空序列标签实际行数", freq)
	}
}

// 计划之后、删除之前补进一根更旧的数据：删除按实际删掉的行数减计数，计数仍与实际行数一致。
func TestDeleteOldestRowsCountsRowsWrittenAfterPlan(t *testing.T) {
	ctx := context.Background()
	m, base := deleteOldestTestIndex(t)
	cuts, err := m.PlanOldestRows(ctx, "idx", 10, 64, 100)
	require.NoError(t, err)
	require.Len(t, cuts, 2)
	older := viewindex.RowWrite{
		Key: viewindex.RowKey{Key: &pb.RowKey{SpaceId: "s", DatasetId: "prices", Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
			SubjectId: "A", Frequency: "1m", DataTime: base.Add(-time.Minute).Format(time.RFC3339), SeriesTag: "venue:x",
		}}}},
		Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: -1}}}},
	}
	require.NoError(t, m.Write(ctx, "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{older}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}))
	deleted, err := m.DeleteOldestRows(ctx, "idx", cuts)
	require.NoError(t, err)
	require.Equal(t, uint64(8), deleted, "A 删 5 根加补进来的 1 根，B 删 2 根")
	for _, subject := range []string{"A", "B"} {
		counted, actual, _ := seriesState(t, m, subject)
		require.Equal(t, 10, counted, "%s 的计数", subject)
		require.Equal(t, 10, actual, "%s 的实际行数", subject)
	}
}

func TestFinishOldestRowsDeleteClearsCoverageBoundsWhenEmptied(t *testing.T) {
	ctx := context.Background()
	m, _ := deleteOldestTestIndex(t)
	db, _, _, _, err := m.getIndex(ctx, "idx")
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM view_rows`)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE view_series_counts SET row_count = 0`)
	require.NoError(t, err)

	from, err := m.FinishOldestRowsDelete(ctx, "idx", 10)
	require.NoError(t, err)
	require.Empty(t, from)
	meta, err := m.StatMetadata(ctx, "idx")
	require.NoError(t, err)
	require.Empty(t, meta.IndexedFrom, "删空后应清空覆盖起点")
	require.Empty(t, meta.IndexedTo, "删空后应清空覆盖终点")
}
