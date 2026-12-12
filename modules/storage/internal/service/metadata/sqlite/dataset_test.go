package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/storage/internal/retinfo"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"google.golang.org/protobuf/proto"
)

// 新建的数据集直接启用，修订号从 1 开始；随请求带来的列与数据集在同一事务内写入。
func TestDatasetCreateIsActiveAndCarriesColumns(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	created, err := store.UpsertDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset", DataSourceId: "source",
		Name: "Dataset", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m",
		Status: "disabled", Revision: 99,
	}, &pb.DatasetColumn{ColumnName: "close", DisplayName: "收盘价", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE})
	if err != nil {
		t.Fatal(err)
	}
	if created.GetStatus() != "active" || created.GetRevision() != 1 {
		t.Fatalf("create defaults = status=%q revision=%d", created.GetStatus(), created.GetRevision())
	}
	if created.GetRetention() != "" || created.GetRetentionSource() != "" {
		t.Fatalf("stored retention = %q/%q; retention is resolved on read, never stored", created.GetRetention(), created.GetRetentionSource())
	}
	columns, _, err := store.ListDatasetColumns(ctx, "space", "dataset", nil)
	if err != nil || len(columns) != 1 || columns[0].GetColumnName() != "close" || columns[0].GetDatasetId() != "dataset" {
		t.Fatalf("columns=%v err=%v", columns, err)
	}

	// 列定义有误时数据集也不落库。
	_, err = store.UpsertDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "bad_columns", DataSourceId: "source",
		Name: "Bad columns", DataKind: pb.DataKind_DATA_KIND_RECORD,
	}, &pb.DatasetColumn{ColumnName: "untyped"})
	if err == nil {
		t.Fatal("dataset with an untyped column was created")
	}
	if _, err := store.GetDataset(ctx, "space", "bad_columns"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("rejected dataset persisted: err=%v", err)
	}
}

func TestDeleteDatasetRemovesItsColumnsInOneCall(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	if _, err := store.CreateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset-ordinary", DataSourceId: "source",
		Name: "Ordinary", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m",
	}, &pb.DatasetColumn{ColumnName: "close", DisplayName: "收盘价", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}); err != nil {
		t.Fatal(err)
	}
	// 查询索引不单独登记，删数据集一次调用即可。
	if err := store.DeleteDataset(ctx, "space", "dataset-ordinary"); err != nil {
		t.Fatal(err)
	}
	columns, _, err := store.ListDatasetColumns(ctx, "space", "dataset-ordinary", nil)
	if err != nil || len(columns) != 0 {
		t.Fatalf("删数据集后列应随之删除：%v, %v", columns, err)
	}
}

func TestDatasetMayOmitDataSource(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)

	created, err := store.CreateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset_collector_result",
		Name: "Collector Result", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m",
		Attributes: map[string]string{"owner_module": "collector", "collector_task_id": "task-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.GetDataSourceId() != "" {
		t.Fatalf("collector result data_source_id = %q, want empty", created.GetDataSourceId())
	}
	var source sql.NullString
	if err := store.db.QueryRowContext(ctx, `SELECT c_data_source_id FROM t_datasets WHERE c_space_id = ? AND c_dataset_id = ?`, "space", created.GetDatasetId()).Scan(&source); err != nil {
		t.Fatal(err)
	}
	if source.Valid {
		t.Fatalf("collector result source persisted as %q, want SQL NULL", source.String)
	}

	// data_source_id 对所有数据集都是可选的。
	if _, err = store.CreateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset_missing_source",
		Name: "Missing Source", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m",
	}); err != nil {
		t.Fatalf("dataset without source err = %v", err)
	}
}

// 只改名称的更新不会清掉 alignment 与 allowed_lateness_seconds；alignment 设置后不能改，没设置过的可以补上。
func TestDatasetUpdateKeepsAlignmentAndLateness(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	if _, err := store.CreateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset_session", Name: "Session",
		DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "5m", Alignment: "session", AllowedLatenessSeconds: 120,
	}); err != nil {
		t.Fatal(err)
	}
	updated, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset_session", Name: "Renamed"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetDataset(ctx, "space", "dataset_session")
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetAlignment() != "session" || got.GetAlignment() != "session" || got.GetAllowedLatenessSeconds() != 120 || got.GetName() != "Renamed" {
		t.Fatalf("更新后 = %v", got)
	}
	if _, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset_session", Name: "Renamed", Alignment: "epoch_utc"}); err == nil {
		t.Fatal("alignment 设置后不能修改")
	}
	if _, err := store.CreateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset_plain", Name: "Plain", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "5m"}); err != nil {
		t.Fatal(err)
	}
	if filled, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset_plain", Name: "Plain", Alignment: "session", AllowedLatenessSeconds: 90}); err != nil || filled.GetAlignment() != "session" || filled.GetAllowedLatenessSeconds() != 90 {
		t.Fatalf("补上 alignment 与迟到时间 = %v err=%v", filled, err)
	}
}

func TestDatasetUpdateRevisionAndStatusInvariants(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	created := createTestDataset(t, ctx, store, "dataset")

	updated, err := store.UpdateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset", Name: "Dataset v2", Description: "updated",
		DataSourceId: "source", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m", Status: "disabled", Revision: created.GetRevision(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetRevision() != 2 || updated.GetStatus() != "disabled" {
		t.Fatalf("updated dataset = %v", updated)
	}

	// 停用的数据集可以直接改回启用。
	reenabled, err := store.UpdateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset", Name: "Dataset v2", Status: "active", Revision: updated.GetRevision(),
	})
	if err != nil || reenabled.GetStatus() != "active" || reenabled.GetRevision() != 3 {
		t.Fatalf("re-enable dataset = %v err=%v", reenabled, err)
	}

	before, err := store.GetDataset(ctx, "space", "dataset")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.UpdateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset", Name: "stale", Status: "disabled", Revision: before.GetRevision() - 1,
	})
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale update error = %v, want %v", err, ErrRevisionConflict)
	}
	assertDatasetUnchanged(t, ctx, store, before)
}

func assertDatasetUnchanged(t *testing.T, ctx context.Context, store *Store, want *pb.Dataset) {
	t.Helper()
	assertDatasetMatchesStore(t, ctx, store, want)
}

func assertDatasetMatchesStore(t *testing.T, ctx context.Context, store *Store, want *pb.Dataset) {
	t.Helper()
	got, err := store.GetDataset(ctx, want.GetSpaceId(), want.GetDatasetId())
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, want) {
		t.Fatalf("dataset changed: got=%v want=%v", got, want)
	}
}

func createTestDataset(t *testing.T, ctx context.Context, store *Store, datasetID string) *pb.Dataset {
	t.Helper()
	item, err := store.CreateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: datasetID, DataSourceId: "source",
		Name: datasetID, DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m",
	})
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func openTestStore(t *testing.T, ctx context.Context) *Store {
	t.Helper()
	store, err := Open(ctx, Options{
		Path: filepath.Join(t.TempDir(), "metadata.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.InitSchema(ctx); err != nil {
		t.Fatal(err)
	}
	return store
}

func seedDatasetParents(t *testing.T, ctx context.Context, store *Store) {
	t.Helper()
	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "space", Name: "Space"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"source", "other"} {
		if _, err := store.UpsertDataSource(ctx, &pb.DataSource{SpaceId: "space", DataSourceId: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTimeSeriesDatasetRequiresOneCanonicalImmutableFreq(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	for _, freq := range []string{"", "1H", "60m", "quarter"} {
		_, err := store.CreateDataset(ctx, &pb.Dataset{
			SpaceId: "space", DatasetId: "dataset_bad", DataSourceId: "source",
			Name: "Bad", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: freq,
		})
		if err == nil || !strings.Contains(err.Error(), "time_series dataset frequency must be one of") {
			t.Fatalf("freq %q error = %v, want canonical frequency rejection", freq, err)
		}
	}
	record, err := store.CreateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset_record", DataSourceId: "source",
		Name: "Record", DataKind: pb.DataKind_DATA_KIND_RECORD, Frequency: "quarter",
	})
	if err != nil || record.GetFrequency() != "quarter" {
		t.Fatalf("record dataset = %v, %v; a record Dataset keeps a descriptive freq", record, err)
	}

	created := createTestDataset(t, ctx, store, "dataset")
	if _, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset", Name: "dataset", Frequency: "5m"}); err == nil || !strings.Contains(err.Error(), "frequency is immutable") {
		t.Fatalf("freq change error = %v, want immutable", err)
	}
	updated, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset", Name: "dataset", Description: "renamed"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.GetFrequency() != created.GetFrequency() {
		t.Fatalf("update without freq changed it to %q", updated.GetFrequency())
	}
	listed, _, err := store.ListDatasets(ctx, DatasetQuery{SpaceID: "space", Freq: "1m"})
	if err != nil || len(listed) != 1 || listed[0].GetDatasetId() != "dataset" {
		t.Fatalf("list by freq = %v, %v", listed, err)
	}
}

// 元数据库的错误带类别，由 retinfo.Code 统一映射：参数错误、不存在、冲突，与错误文字无关。
func TestMetadataStoreErrorsCarryKinds(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	created := createTestDataset(t, ctx, store, "dataset")
	if _, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset", Name: "Dataset", Frequency: "5m"}); retinfo.Code(err) != pb.ErrorCode_INVALID_PARAM {
		t.Fatalf("改频率 = %v（%v），想要 INVALID_PARAM", retinfo.Code(err), err)
	}
	if _, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "dataset", Name: "stale", Revision: created.GetRevision() + 5}); retinfo.Code(err) != pb.ErrorCode_CONFLICT {
		t.Fatalf("修订号不符 = %v（%v），想要 CONFLICT", retinfo.Code(err), err)
	}
	if _, err := store.GetDataset(ctx, "space", "missing"); retinfo.Code(err) != pb.ErrorCode_NOT_FOUND {
		t.Fatalf("不存在的数据集 = %v（%v），想要 NOT_FOUND", retinfo.Code(err), err)
	}
}

// 改名撞上同空间的其他数据集返回 CONFLICT，原名称保持不变。
func TestDatasetRenameToExistingNameIsConflict(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	createTestDataset(t, ctx, store, "first")
	second := createTestDataset(t, ctx, store, "second")
	_, err := store.UpdateDataset(ctx, &pb.Dataset{SpaceId: "space", DatasetId: "second", Name: "first", Revision: second.GetRevision()})
	if retinfo.Code(err) != pb.ErrorCode_CONFLICT || !strings.Contains(err.Error(), "数据集名称") {
		t.Fatalf("改名撞上其他数据集 = %v（%v），想要 CONFLICT", retinfo.Code(err), err)
	}
	got, err := store.GetDataset(ctx, "space", "second")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetName() != "second" || got.GetRevision() != second.GetRevision() {
		t.Fatalf("改名失败后数据集 = %q/r%d，应保持 second/r%d", got.GetName(), got.GetRevision(), second.GetRevision())
	}
}

// 数据集的 created_at 是查询索引的归属标识：停用、启用、改优先级之后列出时必须不变，否则索引会被当成不属于它而重建。
func TestDatasetCreatedAtSurvivesUpdates(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	createTestDataset(t, ctx, store, "dataset")
	createdAt := func() int64 {
		t.Helper()
		listed, _, err := store.ListDatasets(ctx, DatasetQuery{SpaceID: "space"})
		if err != nil || len(listed) != 1 {
			t.Fatalf("list = %v, %v", listed, err)
		}
		return listed[0].GetCreatedAt()
	}
	before := createdAt()
	for _, update := range []*pb.Dataset{
		{SpaceId: "space", DatasetId: "dataset", Name: "Dataset", Status: "disabled"},
		{SpaceId: "space", DatasetId: "dataset", Name: "Dataset", Status: "active"},
		{SpaceId: "space", DatasetId: "dataset", Name: "Dataset", MaintenancePriority: 10},
	} {
		if _, err := store.UpdateDataset(ctx, update); err != nil {
			t.Fatal(err)
		}
		if got := createdAt(); got != before {
			t.Fatalf("更新后 created_at = %d，原来是 %d", got, before)
		}
	}
}

// UpsertDataset 更新已有数据集和列在同一事务内：任一列校验失败时整笔回滚，数据集名称与修订号保持不变。
func TestUpsertDatasetRollsBackDatasetUpdateWhenColumnUpdateFails(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)
	created, err := store.CreateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset", DataSourceId: "source",
		Name: "Original", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m",
	}, &pb.DatasetColumn{
		ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, DisplayName: "收盘价",
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.UpsertDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "dataset", DataSourceId: "source",
		Name: "Renamed", DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: "1m",
	}, &pb.DatasetColumn{
		ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_STRING, DisplayName: "改类型应失败",
	})
	if err == nil {
		t.Fatal("expected UpsertDataset to fail on column type change")
	}

	after, err := store.GetDataset(ctx, "space", "dataset")
	if err != nil {
		t.Fatal(err)
	}
	if after.GetName() != "Original" || after.GetRevision() != created.GetRevision() {
		t.Fatalf("dataset was partially updated despite column failure: name=%q rev=%d, want %q rev=%d",
			after.GetName(), after.GetRevision(), "Original", created.GetRevision())
	}
}

// 偏移频率数据集（如 1h@15m、4h@2h）允许创建与按频率查询，且创建后不可改；非规范或非法偏移写法被拒绝。
func TestTimeSeriesDatasetAcceptsCanonicalOffsetBarAndRejectsInvalid(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)
	seedDatasetParents(t, ctx, store)

	for _, tc := range []struct {
		id, freq string
	}{
		{"kline_1h_15m", "1h@15m"},
		{"kline_4h_2h", "4h@2h"},
		{"kline_4h_90m", "4h@90m"},
	} {
		created, err := store.CreateDataset(ctx, &pb.Dataset{
			SpaceId: "space", DatasetId: tc.id, Name: tc.id,
			DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: tc.freq, Alignment: "epoch_utc",
		})
		if err != nil {
			t.Fatalf("CreateDataset(%q) failed: %v", tc.freq, err)
		}
		if created.GetFrequency() != tc.freq {
			t.Fatalf("created frequency = %q, want %q", created.GetFrequency(), tc.freq)
		}
		listed, _, err := store.ListDatasets(ctx, DatasetQuery{SpaceID: "space", Freq: tc.freq})
		if err != nil || len(listed) != 1 || listed[0].GetDatasetId() != tc.id {
			t.Fatalf("ListDatasets(freq=%q) = %v, %v", tc.freq, listed, err)
		}
	}

	// 偏移频率不可修改。
	if _, err := store.UpdateDataset(ctx, &pb.Dataset{
		SpaceId: "space", DatasetId: "kline_1h_15m", Name: "kline_1h_15m", Frequency: "1h",
	}); retinfo.Code(err) != pb.ErrorCode_INVALID_PARAM || !strings.Contains(err.Error(), "frequency is immutable") {
		t.Fatalf("freq change error = %v, want immutable INVALID_PARAM", err)
	}

	// 非规范或非法偏移写法被拒绝。
	for _, bad := range []string{"1H@15m", "1h@0m", "1h@60m", "4h@120m", "1d@16h", "1w@1h", "30s@10s", "1h@05m"} {
		_, err := store.CreateDataset(ctx, &pb.Dataset{
			SpaceId: "space", DatasetId: "bad_" + strings.ReplaceAll(bad, "@", "_"), Name: "Bad " + bad,
			DataKind: pb.DataKind_DATA_KIND_TIME_SERIES, Frequency: bad,
		})
		if err == nil || retinfo.Code(err) != pb.ErrorCode_INVALID_PARAM || !strings.Contains(err.Error(), "time_series dataset frequency must be one of") {
			t.Fatalf("CreateDataset(%q) error = %v (code=%v), want canonical rejection", bad, err, retinfo.Code(err))
		}
	}
}
