//go:build cgo

package duckdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/storage/internal/service/viewindex"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

func duckRowKey(space, dataset, subject, freq, at, tag string) *pb.RowKey {
	return &pb.RowKey{
		SpaceId: space, DatasetId: dataset,
		Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
			SubjectId: subject, Frequency: freq, DataTime: at, SeriesTag: tag,
		}},
	}
}

func stringPtr(value string) *string { return &value }

func TestExtendColumnsAddsNullsAndRecoversAfterRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	manager, err := OpenIndexManager(IndexManagerOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	current := viewindex.ViewIndexSchema{
		SpaceID: "space", DatasetID: "dataset_factor_btc_1m",
		ViewVersion: 1, Engine: "duckdb", Columns: []*viewindex.Column{{
			ColumnName: "close",
			ValueType:  pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		}},
	}
	current.SchemaHash = viewindex.HashViewIndexSchema(current)
	if err := manager.Prepare(ctx, "factor-view-a", current); err != nil {
		t.Fatal(err)
	}
	rowKey := duckRowKey("space", current.DatasetID, "BTC-USDT", "1m", "2026-10-04T00:00:00Z", "")
	if err := manager.Write(ctx, "factor-view-a", viewindex.ViewIndexWriteBatch{
		ViewRevision: 1, ViewSchemaHash: current.SchemaHash, WriteMode: viewindex.LiveWrite,
		RowWrites: []viewindex.RowWrite{{
			Key: viewindex.RowKey{Key: rowKey},
			Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{
				Value: &pb.TypedValue_DoubleValue{DoubleValue: 1.25},
			}}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	v2 := &viewindex.Column{ColumnName: "bias_20",
		ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, SortOrder: 1}
	version2 := viewindex.ViewIndexSchema{
		SpaceID: current.SpaceID, DatasetID: current.DatasetID,
		ViewVersion: 2, Engine: current.Engine, Columns: append(append([]*viewindex.Column(nil), current.Columns...), v2),
	}
	version2.SchemaHash = viewindex.HashViewIndexSchema(version2)
	if err := manager.ExtendColumns(ctx, "factor-view-a", current, version2); err != nil {
		t.Fatalf("first schema extension: %v", err)
	}

	// 重启后，加列后的契约（列、修订号、哈希）全部从索引文件还原，可以接着加列。
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	manager, err = OpenIndexManager(IndexManagerOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = manager.Close() }()
	v3 := &viewindex.Column{ColumnName: "volume",
		ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, SortOrder: 2}
	version3 := viewindex.ViewIndexSchema{
		SpaceID: current.SpaceID, DatasetID: current.DatasetID,
		ViewVersion: 3, Engine: current.Engine,
		Columns: append(append(append([]*viewindex.Column(nil), current.Columns...), v2), v3),
	}
	version3.SchemaHash = viewindex.HashViewIndexSchema(version3)
	restored, err := manager.StatMetadata(ctx, "factor-view-a")
	if err != nil || restored.ViewVersion != 2 || restored.DatasetID != current.DatasetID || len(restored.Columns) != 2 {
		t.Fatalf("restored contract = %#v err=%v", restored, err)
	}
	restoredSchema := version2
	restoredSchema.Columns = restored.Columns
	if viewindex.HashViewIndexSchema(restoredSchema) != restored.SchemaHash {
		t.Fatalf("还原的列算出的哈希与记下的不一致：%v", restored.Columns)
	}
	if err := manager.ExtendColumns(ctx, "factor-view-a", restoredSchema, version3); err != nil {
		t.Fatalf("extension after restart: %v", err)
	}
	if err := manager.ExtendColumns(ctx, "factor-view-a", restoredSchema, version3); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}

	stats, err := manager.StatMetadata(ctx, "factor-view-a")
	if err != nil || !stats.Exists || stats.ViewVersion != 3 || stats.SchemaHash != version3.SchemaHash {
		t.Fatalf("final physical schema = %#v err=%v, want revision 3", stats, err)
	}

	rows, _, err := manager.Query(ctx, "factor-view-a", viewindex.QuerySpec{
		Selectors: []viewindex.TimeSeriesSelector{{SubjectID: "BTC-USDT", Freq: "1m"}},
		Includes:  []string{"bias_20", "volume"},
	})
	if err != nil || len(rows) != 1 || len(rows[0].GetFields()) != 2 {
		t.Fatalf("query extended row = %v err=%v", rows, err)
	}
	for _, field := range rows[0].GetFields() {
		if field.GetValue().GetNullValue() != pb.NullValue_NULL_VALUE_NULL {
			t.Errorf("new field %q = %v, want NULL", field.GetFieldId(), field.GetValue())
		}
	}
}

func TestExtendColumnsRejectsCorruptPhysicalContract(t *testing.T) {
	ctx := context.Background()
	manager, err := OpenIndexManager(IndexManagerOptions{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	current := viewindex.ViewIndexSchema{
		SpaceID: "space", DatasetID: "dataset_factor_btc_1m",
		ViewVersion: 1, Engine: "duckdb", Columns: []*viewindex.Column{{
			ColumnName: "close",
			ValueType:  pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		}},
	}
	current.SchemaHash = viewindex.HashViewIndexSchema(current)
	if err := manager.Prepare(ctx, "factor-view-a", current); err != nil {
		t.Fatal(err)
	}
	bias := &viewindex.Column{
		ColumnName: "bias_20",
		ValueType:  pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, SortOrder: 1,
	}
	intermediate := viewindex.ViewIndexSchema{
		SpaceID: current.SpaceID, DatasetID: current.DatasetID,
		ViewVersion: 2, Engine: current.Engine, Columns: append(append([]*viewindex.Column(nil), current.Columns...), bias),
	}
	intermediate.SchemaHash = viewindex.HashViewIndexSchema(intermediate)
	if err := manager.ExtendColumns(ctx, "factor-view-a", current, intermediate); err != nil {
		t.Fatalf("create intermediate revision: %v", err)
	}
	db, _, _, _, err := manager.getIndex(ctx, "factor-view-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE view_meta SET schema_hash = 'corrupt' WHERE singleton = 1`); err != nil {
		t.Fatal(err)
	}
	volume := &viewindex.Column{
		ColumnName: "volume",
		ValueType:  pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, SortOrder: 2,
	}
	target := viewindex.ViewIndexSchema{
		SpaceID: current.SpaceID, DatasetID: current.DatasetID,
		ViewVersion: 3, Engine: current.Engine, Columns: append(append(append([]*viewindex.Column(nil), current.Columns...), bias), volume),
	}
	target.SchemaHash = viewindex.HashViewIndexSchema(target)
	if err := manager.ExtendColumns(ctx, "factor-view-a", intermediate, target); !errors.Is(err, viewindex.ErrSchemaExtensionConflict) {
		t.Fatalf("corrupt schema error = %v, want schema extension conflict", err)
	}
}

func TestDuckDBContextDetachesCancellationAfterStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	detached, err := duckDBContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-detached.Done():
		t.Fatal("DuckDB context must not be cancelled after an operation starts")
	default:
	}
}

func TestDuckDBContextRejectsAlreadyCancelledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := duckDBContext(ctx); err != context.Canceled {
		t.Fatalf("duckDBContext error = %v, want context.Canceled", err)
	}
}

func TestDuckDBInterruptDoesNotAbortConcurrentConnections(t *testing.T) {
	const childEnv = "MOOX_TEST_DUCKDB_INTERRUPT_CHILD"
	if os.Getenv(childEnv) == "1" {
		db, err := open(filepath.Join(t.TempDir(), "interrupt.duckdb"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(4)

		started := make(chan struct{}, 4)
		finished := make(chan error, 4)
		for range 4 {
			go func() {
				started <- struct{}{}
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				defer cancel()
				var sum int64
				finished <- db.QueryRowContext(ctx, `SELECT sum(i) FROM range(1000000000000) t(i)`).Scan(&sum)
			}()
		}
		for range 4 {
			<-started
		}
		for range 4 {
			if err := <-finished; err == nil {
				t.Fatal("long-running query unexpectedly completed before cancellation")
			}
		}
		var value int
		if err := db.QueryRow(`SELECT 42`).Scan(&value); err != nil || value != 42 {
			t.Fatalf("connection pool was unusable after interrupt: value=%d err=%v", value, err)
		}
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestDuckDBInterruptDoesNotAbortConcurrentConnections$")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("concurrent DuckDB interruption child failed: %v\n%s", err, output)
	}
}

func TestOpenAppliesResourceLimits(t *testing.T) {
	t.Setenv(duckDBMemoryLimitEnv, "128MB")
	t.Setenv(duckDBThreadsEnv, "1")

	db, err := open(filepath.Join(t.TempDir(), "view.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var memoryLimit string
	if err := db.QueryRow(`SELECT current_setting('memory_limit')`).Scan(&memoryLimit); err != nil {
		t.Fatal(err)
	}
	var memoryMiB float64
	var memoryUnit string
	if _, err := fmt.Sscanf(memoryLimit, "%f %s", &memoryMiB, &memoryUnit); err != nil {
		t.Fatalf("memory_limit=%q is not a DuckDB memory value: %v", memoryLimit, err)
	}
	if memoryMiB < 100 || memoryMiB > 130 || !strings.EqualFold(memoryUnit, "MiB") {
		t.Fatalf("memory_limit=%q, want approximately 128MB", memoryLimit)
	}
	var threads int
	if err := db.QueryRow(`SELECT current_setting('threads')`).Scan(&threads); err != nil {
		t.Fatal(err)
	}
	if threads != 1 {
		t.Fatalf("threads=%d, want 1", threads)
	}
}

func TestOpenUsesDefaultMemoryLimit(t *testing.T) {
	// 未配置时按主机内存推算：4GB 主机上是 256MB；这里固定主机内存，不依赖运行测试的机器规格。
	restore := hostMemoryBytes
	defer func() { hostMemoryBytes = restore }()
	hostMemoryBytes = func() int64 { return 4 << 30 }
	t.Setenv(duckDBMemoryLimitEnv, "")
	t.Setenv(duckDBMaxOpenConnsEnv, "")
	db, err := open(filepath.Join(t.TempDir(), "view.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := db.Stats().MaxOpenConnections; got != defaultMaxOpenConns {
		t.Fatalf("max open connections=%d, want %d", got, defaultMaxOpenConns)
	}
	if _, err := db.ExecContext(context.Background(), "SELECT 1"); err != nil {
		t.Fatalf("prime connection pool: %v", err)
	}
	if got := db.Stats().Idle; got > defaultMaxIdleConns {
		t.Fatalf("idle connections=%d, want <= %d", got, defaultMaxIdleConns)
	}

	var memoryLimit string
	if err := db.QueryRow(`SELECT current_setting('memory_limit')`).Scan(&memoryLimit); err != nil {
		t.Fatal(err)
	}
	var memoryMiB float64
	var memoryUnit string
	if _, err := fmt.Sscanf(memoryLimit, "%f %s", &memoryMiB, &memoryUnit); err != nil {
		t.Fatalf("memory_limit=%q is not a DuckDB memory value: %v", memoryLimit, err)
	}
	if memoryMiB < 230 || memoryMiB > 260 || !strings.EqualFold(memoryUnit, "MiB") {
		t.Fatalf("memory_limit=%q, want approximately 256MB", memoryLimit)
	}
}

func TestOpenUsesConfiguredMaxOpenConnections(t *testing.T) {
	t.Setenv(duckDBMaxOpenConnsEnv, "16")
	db, err := open(filepath.Join(t.TempDir(), "view.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := db.Stats().MaxOpenConnections; got != 16 {
		t.Fatalf("max open connections=%d, want 16", got)
	}
}

func TestOpenRejectsInvalidMaxOpenConnections(t *testing.T) {
	for _, raw := range []string{"0", "65", "not-a-number"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv(duckDBMaxOpenConnsEnv, raw)
			if _, err := open(filepath.Join(t.TempDir(), "view.duckdb")); err == nil {
				t.Fatal("open succeeded with invalid max open connections")
			}
		})
	}
}

func TestConcurrentColdOpenDoesNotLeaveManagerLocked(t *testing.T) {
	root := filepath.Join(t.TempDir(), "duckdb")
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash", Columns: []*viewindex.Column{{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}}}
	first, err := OpenIndexManager(IndexManagerOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	manager, err := OpenIndexManager(IndexManagerOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, _, err := manager.getIndex(context.Background(), "idx")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func rowTags(rows []*pb.Row) []string {
	tags := make([]string, 0, len(rows))
	for _, row := range rows {
		tags = append(tags, row.GetKey().GetTimeSeries().GetSeriesTag())
	}
	return tags
}

func fieldDouble(row *pb.Row, fieldID string) float64 {
	for _, field := range row.GetFields() {
		if field.GetFieldId() == fieldID {
			return field.GetValue().GetDoubleValue()
		}
	}
	return 0
}

func TestDuckDBSeriesTagSchemaIdentitySelectorsAndUpsert(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "prices", ViewVersion: 1,
		Engine: "duckdb", SchemaHash: "hash",
		Columns: []*viewindex.Column{{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}},
	}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	db, _, _, _, err := manager.getIndex(context.Background(), "idx")
	if err != nil {
		t.Fatal(err)
	}
	var tableSQL string
	if err := db.QueryRowContext(context.Background(), `SELECT sql FROM duckdb_tables() WHERE table_name = 'view_rows'`).Scan(&tableSQL); err != nil {
		t.Fatal(err)
	}
	normalized := strings.Join(strings.Fields(strings.ToLower(tableSQL)), " ")
	if !strings.Contains(normalized, "series_tag varchar") {
		t.Fatalf("series_tag is not a scalar system column: %s", tableSQL)
	}
	var seriesTagNotNull bool
	infoRows, err := db.QueryContext(context.Background(), `PRAGMA table_info('view_rows')`)
	if err != nil {
		t.Fatal(err)
	}
	for infoRows.Next() {
		var cid int
		var notNull, primary bool
		var name, columnType string
		var defaultValue any
		if err := infoRows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primary); err != nil {
			t.Fatal(err)
		}
		if name == "series_tag" {
			seriesTagNotNull = notNull
		}
	}
	if err := infoRows.Close(); err != nil {
		t.Fatal(err)
	}
	if !seriesTagNotNull {
		t.Fatalf("series_tag is nullable: %s", tableSQL)
	}
	if !strings.Contains(normalized, "primary key(subject_id, freq, data_time, series_tag)") &&
		!strings.Contains(normalized, "primary key (subject_id, freq, data_time, series_tag)") {
		t.Fatalf("unexpected primary key: %s", tableSQL)
	}
	at := "2026-07-29T00:00:00Z"
	write := func(tag string, close float64) viewindex.RowWrite {
		return viewindex.RowWrite{
			Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC-USDT", "1m", at, tag)},
			Fields: []*pb.FieldValue{{
				FieldId: "close",
				Value:   &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: close}},
			}},
		}
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites:      []viewindex.RowWrite{write("", 1), write("venue:binance", 2), write("venue:okx", 3)},
		ViewRevision:   1,
		ViewSchemaHash: "hash",
		WriteMode:      viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites:      []viewindex.RowWrite{write("venue:okx", 30)},
		ViewRevision:   1,
		ViewSchemaHash: "hash",
		WriteMode:      viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		tag  *string
		want []string
	}{
		{name: "absent", want: []string{"", "venue:binance", "venue:okx"}},
		{name: "present empty", tag: stringPtr(""), want: []string{""}},
		{name: "present value", tag: stringPtr("venue:okx"), want: []string{"venue:okx"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, _, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{
				Selectors: []viewindex.TimeSeriesSelector{{
					SubjectID: "BTC-USDT", Freq: "1m", SeriesTag: tc.tag,
				}},
				Limit: 10,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := rowTags(rows); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("tags=%v want=%v", got, tc.want)
			}
			if tc.name == "absent" {
				wantClose := map[string]float64{"": 1, "venue:binance": 2, "venue:okx": 30}
				for _, row := range rows {
					tag := row.GetKey().GetTimeSeries().GetSeriesTag()
					if got := fieldDouble(row, "close"); got != wantClose[tag] {
						t.Fatalf("%q close=%v want=%v", tag, got, wantClose[tag])
					}
				}
			}
		})
	}
	rows, _, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{
		Keys:  []*pb.RowKey{duckRowKey("s", "prices", "BTC-USDT", "1m", at, "venue:okx")},
		Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := rowTags(rows); !reflect.DeepEqual(got, []string{"venue:okx"}) {
		t.Fatalf("exact key tags=%v", got)
	}
}

func TestBackfillPreservesLiveFields(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "prices", ViewVersion: 1,
		Engine: "duckdb", SchemaHash: "hash",
		Columns: []*viewindex.Column{
			{ColumnName: "open", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
			{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
		},
	}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	// 确认物理表不再包含已清理的内部属性列。
	db, _, _, _, err := manager.getIndex(context.Background(), "idx")
	if err != nil {
		t.Fatal(err)
	}
	colRows, err := db.QueryContext(context.Background(), `PRAGMA table_info('view_rows')`)
	if err != nil {
		t.Fatal(err)
	}
	defer colRows.Close()
	var tableCols []string
	for colRows.Next() {
		var cid int
		var name, colType string
		var notNull, pk bool
		var dflt any
		if err := colRows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		tableCols = append(tableCols, name)
	}
	if len(tableCols) != 6 {
		t.Fatalf("view_rows 列数 = %d (%v)，期望 4 个系统键列 + 2 个数据列", len(tableCols), tableCols)
	}

	key := duckRowKey("s", "prices", "BTC", "1m", "2026-07-29T00:00:00Z", "")
	liveRow := viewindex.RowWrite{
		Key:    viewindex.RowKey{Key: key},
		Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 2}}}},
	}
	backfillRow := viewindex.RowWrite{
		Key: viewindex.RowKey{Key: key},
		Fields: []*pb.FieldValue{
			{FieldId: "open", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 1.5}}},
			{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 1}}},
		},
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{liveRow}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{backfillRow}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.Backfill}); err != nil {
		t.Fatal(err)
	}
	rows, _, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || fieldDouble(rows[0], "close") != 2 || fieldDouble(rows[0], "open") != 1.5 {
		t.Fatalf("backfill should preserve live close=2 and fill open=1.5: rows=%v", rows)
	}
}

func TestDuckDBStableTotalOrderAndPagination(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "prices", ViewVersion: 1,
		Engine: "duckdb", SchemaHash: "hash",
		Columns: []*viewindex.Column{{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}},
	}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	at := "2026-07-29T00:00:00Z"
	writes := []viewindex.RowWrite{
		{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", at, "venue:binance")}},
		{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", at, "venue:okx")}},
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: writes, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}

	queryPages := func(order pb.SortOrder) []string {
		t.Helper()
		var tags []string
		for offset := 0; offset < 2; offset++ {
			rows, _, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{
				Order: order, Limit: 1, Offset: offset,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 {
				t.Fatalf("offset %d returned %d rows", offset, len(rows))
			}
			tags = append(tags, rows[0].GetKey().GetTimeSeries().GetSeriesTag())
		}
		return tags
	}
	asc := queryPages(pb.SortOrder_SORT_ORDER_ASC)
	desc := queryPages(pb.SortOrder_SORT_ORDER_DESC)
	if !reflect.DeepEqual(asc, []string{"venue:binance", "venue:okx"}) {
		t.Fatalf("asc=%v", asc)
	}
	if !reflect.DeepEqual(desc, []string{"venue:okx", "venue:binance"}) {
		t.Fatalf("desc=%v", desc)
	}

	if got := orderSQL(nil, pb.SortOrder_SORT_ORDER_ASC, map[string]pb.FieldValueType{}); got !=
		` ORDER BY "subject_id" ASC, "freq" ASC, "data_time" ASC, "series_tag" ASC` {
		t.Fatalf("default order=%q", got)
	}
	if got := orderSQL(nil, pb.SortOrder_SORT_ORDER_DESC, map[string]pb.FieldValueType{}); got !=
		` ORDER BY "subject_id" DESC, "freq" DESC, "data_time" DESC, "series_tag" DESC` {
		t.Fatalf("desc order=%q", got)
	}
	if got := orderSQL([]*pb.SortSpec{{FieldName: "close", Desc: true}, {FieldName: "data_time", Desc: true}}, pb.SortOrder_SORT_ORDER_ASC, map[string]pb.FieldValueType{"close": pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}); got !=
		` ORDER BY "close" DESC, "data_time" DESC, "subject_id" ASC, "freq" ASC, "series_tag" ASC` {
		t.Fatalf("custom order=%q", got)
	}
}

func TestResolveIncludedColumnsRequiresExactProjectedNames(t *testing.T) {
	columns := map[string]pb.FieldValueType{
		"close":     pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"volume":    pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE,
		"data_time": pb.FieldValueType_FIELD_VALUE_TYPE_TIME,
	}
	got, err := resolveIncludedColumns(columns, []string{"close"})
	if err != nil || !reflect.DeepEqual(got, []string{"close"}) {
		t.Fatalf("resolve exact name = %v err=%v, want [close]", got, err)
	}
	for _, include := range []string{"prices.close", "data_time", "open"} {
		if _, err := resolveIncludedColumns(columns, []string{include}); !errors.Is(err, viewindex.ErrColumnNotProjected) {
			t.Fatalf("include %q error = %v, want not projected", include, err)
		}
	}
}

func TestDuckDBExactKeyRequiresDataTimeAndAllowsEmptySeriesTag(t *testing.T) {
	columns := map[string]pb.FieldValueType{}
	_, _, err := buildWhere(viewindex.QuerySpec{Keys: []*pb.RowKey{
		duckRowKey("s", "prices", "BTC", "1m", "", ""),
	}}, columns)
	if err == nil || !strings.Contains(err.Error(), "data_time") {
		t.Fatalf("empty data_time error=%v", err)
	}

	where, args, err := buildWhere(viewindex.QuerySpec{Keys: []*pb.RowKey{
		duckRowKey("s", "prices", "BTC", "1m", "2026-07-29T00:00:00Z", ""),
	}}, columns)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(where.sql, "data_time = ? AND series_tag = ?") {
		t.Fatalf("exact default-tag where=%q", where.sql)
	}
	if got := args[len(args)-1]; got != "" {
		t.Fatalf("default series_tag arg=%v", got)
	}
}

func TestDuckDBRejectsMalformedSystemSchema(t *testing.T) {
	cases := []struct {
		name string
		ddl  string
	}{
		{
			name: "missing series tag",
			ddl:  `CREATE TABLE view_rows (subject_id VARCHAR NOT NULL, freq VARCHAR NOT NULL, data_time TIMESTAMP_NS NOT NULL, PRIMARY KEY(subject_id, freq, data_time))`,
		},
		{
			name: "legacy dimensions schema",
			ddl:  `CREATE TABLE view_rows (subject_id VARCHAR NOT NULL, freq VARCHAR NOT NULL, data_time TIMESTAMP_NS NOT NULL, dimensions_json VARCHAR NOT NULL, PRIMARY KEY(subject_id, freq, data_time, dimensions_json))`,
		},
		{
			name: "wrong primary key",
			ddl:  `CREATE TABLE view_rows (subject_id VARCHAR NOT NULL, freq VARCHAR NOT NULL, data_time TIMESTAMP_NS NOT NULL, series_tag VARCHAR NOT NULL, PRIMARY KEY(subject_id, freq, data_time))`,
		},
		{
			name: "wrong series tag type",
			ddl:  `CREATE TABLE view_rows (subject_id VARCHAR NOT NULL, freq VARCHAR NOT NULL, data_time TIMESTAMP_NS NOT NULL, series_tag BIGINT NOT NULL, PRIMARY KEY(subject_id, freq, data_time, series_tag))`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "duckdb")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			manager, err := OpenIndexManager(IndexManagerOptions{Root: root})
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Close()
			path := filepath.Join(root, "idx.duckdb")
			db, err := sql.Open("duckdb", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(`
				CREATE TABLE view_meta (singleton INTEGER PRIMARY KEY, view_version UBIGINT NOT NULL, schema_hash VARCHAR NOT NULL, dataset_id VARCHAR NOT NULL, space_id VARCHAR NOT NULL, updated_at VARCHAR NOT NULL);
				INSERT INTO view_meta VALUES (1, 1, 'hash', 'prices', 's', 'now');
				CREATE TABLE view_columns (column_name VARCHAR PRIMARY KEY, value_type INTEGER NOT NULL);
				` + tc.ddl)
			closeErr := db.Close()
			if err != nil {
				t.Fatal(err)
			}
			if closeErr != nil {
				t.Fatal(closeErr)
			}
			_, err = manager.Stat(context.Background(), "idx")
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), "clean") || !strings.Contains(strings.ToLower(err.Error()), "rebuild") {
				t.Fatalf("Stat error=%v, want cleanup/rebuild instruction", err)
			}
		})
	}
}

func TestOpenIndexManagerAcceptsCurrentSchema(t *testing.T) {
	root := filepath.Join(t.TempDir(), "duckdb")
	manager, err := OpenIndexManager(IndexManagerOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Prepare(context.Background(), "current", viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "prices",
		ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash",
	}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenIndexManager(IndexManagerOptions{Root: root})
	if err != nil {
		t.Fatalf("reopen current schema: %v", err)
	}
	defer reopened.Close()
	stats, err := reopened.Stat(context.Background(), "current")
	if err != nil || !stats.Exists {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}
	if stats.PhysicalBytes == 0 {
		t.Fatalf("physical bytes=%d, want non-zero", stats.PhysicalBytes)
	}
}

func TestOpenIndexManagerDefersExistingIndexValidation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "duckdb")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "inactive.duckdb")
	db, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE not_a_view (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	manager, err := OpenIndexManager(IndexManagerOptions{Root: root})
	if err != nil {
		t.Fatalf("incompatible inactive index blocked startup: %v", err)
	}
	defer manager.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("existing index should remain for metadata recovery, stat err=%v", err)
	}
}

func TestOpenIndexManagerRemovesInterruptedPrepareFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "duckdb")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(root, "slot.duckdb.prepare-123")
	if err := os.WriteFile(tempPath, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenIndexManager(IndexManagerOptions{Root: root}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Fatalf("interrupted prepare file remains, stat err=%v", err)
	}
}

func TestRemoveDeletesDatabaseAndWAL(t *testing.T) {
	root := filepath.Join(t.TempDir(), "duckdb")
	manager, err := OpenIndexManager(IndexManagerOptions{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Prepare(context.Background(), "retired", viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash",
	}); err != nil {
		t.Fatal(err)
	}
	path, err := manager.path("retired")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".wal", []byte("stale wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := manager.Remove(context.Background(), "retired"); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{path, path + ".wal"} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("retired index artifact %q still exists, err=%v", file, err)
		}
	}
}

func TestDuckDBPrepareWriteAndPushdownQuery(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash", Columns: []*viewindex.Column{
		{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
		{ColumnName: "volume", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_INT},
	}}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	key := func(subject, when string, close float64, volume int64) viewindex.RowWrite {
		return viewindex.RowWrite{Key: viewindex.RowKey{Key: &pb.RowKey{SpaceId: "s", DatasetId: "prices", Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{SubjectId: subject, Frequency: "1m", DataTime: when}}}}, Fields: []*pb.FieldValue{
			{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: close}}},
			{FieldId: "volume", Value: &pb.TypedValue{Value: &pb.TypedValue_IntValue{IntValue: volume}}},
		}}
	}
	batch := viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{
		key("BTC", "2026-07-20T00:00:00Z", 100, 10),
		key("ETH", "2026-07-20T00:01:00Z", 200, 20),
	}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}
	if err := manager.Write(context.Background(), "idx", batch); err != nil {
		t.Fatal(err)
	}
	rows, total, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{
		Groups: []viewindex.FilterGroup{{Conds: []viewindex.Filter{{Column: "close", Op: pb.FilterOp_FILTER_OP_GTE, Values: []*pb.TypedValue{{Value: &pb.TypedValue_DoubleValue{DoubleValue: 150}}}}}}},
		Sorts:  []*pb.SortSpec{{FieldName: "close", Desc: true}}, Limit: 10, TotalMode: pb.TotalMode_FORCE_EXACT,
	})
	if err != nil || total != 1 || len(rows) != 1 || rows[0].GetKey().GetSpaceId() != "s" || rows[0].GetKey().GetTimeSeries().GetSubjectId() != "ETH" {
		t.Fatalf("rows=%v total=%d err=%v", rows, total, err)
	}
}

// 按标的计数：只统计选择器与时间范围内的行，同一时间点多个 series_tag 只计一次，没有行的标的不出现。
func TestDuckDBCountBySubjectCountsDistinctBarsInRange(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash"}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	row := func(subject, tag string, minute int) viewindex.RowWrite {
		return viewindex.RowWrite{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", subject, "1m", fmt.Sprintf("2026-07-20T00:%02d:00Z", minute), tag)}}
	}
	rows := []viewindex.RowWrite{
		row("BTC", "", 0), row("BTC", "", 1), row("BTC", "venue:other", 1), row("BTC", "", 2), row("BTC", "", 5),
		row("ETH", "", 0), row("SOL", "", 1),
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: rows, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}
	selector := func(subject string) viewindex.TimeSeriesSelector {
		return viewindex.TimeSeriesSelector{SubjectID: subject, Freq: "1m"}
	}
	counts, err := manager.CountBySubject(context.Background(), "idx", viewindex.QuerySpec{
		Selectors: []viewindex.TimeSeriesSelector{selector("BTC"), selector("ETH"), selector("DOGE")},
		TimeRange: &pb.TimeRange{StartTime: "2026-07-20T00:00:00Z", EndTime: "2026-07-20T00:03:00Z"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(counts) != 2 || counts["BTC"] != 3 || counts["ETH"] != 1 {
		t.Fatalf("counts=%v", counts)
	}
}

func TestStatMetadataTracksCoverageWithoutScanningRows(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash"}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	row := func(at string) viewindex.RowWrite {
		return viewindex.RowWrite{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", at, "")}}
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: []viewindex.RowWrite{
			row("2026-07-20T00:01:00Z"),
			row("2026-07-20T00:00:00Z"),
		}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	stats, err := manager.StatMetadata(context.Background(), "idx")
	if err != nil {
		t.Fatal(err)
	}
	if stats.IndexedFrom != "2026-07-20T00:00:00.000000000Z" || stats.IndexedTo != "2026-07-20T00:01:00.000000000Z" {
		t.Fatalf("coverage=%s..%s", stats.IndexedFrom, stats.IndexedTo)
	}
}

func TestDuckDBSeriesCapacityTracksEachSeriesIndependently(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash"}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	row := func(subject, tag string, minute int) viewindex.RowWrite {
		return viewindex.RowWrite{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", subject, "1m", fmt.Sprintf("2026-07-20T00:%02d:00Z", minute), tag)}}
	}
	rows := []viewindex.RowWrite{row("BTC", "venue:binance", 0), row("BTC", "venue:binance", 1), row("BTC", "venue:binance", 2), row("BTC", "venue:other", 0), row("ETH", "venue:binance", 0)}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: rows, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}
	// A field patch for an existing row must not increase the physical count.
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{row("BTC", "venue:binance", 1)}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{row("BTC", "venue:binance", 2)}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}
	db, _, _, _, err := manager.getIndex(context.Background(), "idx")
	if err != nil {
		t.Fatal(err)
	}
	var count uint64
	if err := db.QueryRowContext(context.Background(), `SELECT row_count FROM view_series_counts WHERE subject_id = 'BTC' AND freq = '1m' AND series_tag = 'venue:binance'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("transactional series counter = %d, want 3 after duplicate and distinct-key writes", count)
	}
}

func TestMergeCoverageBoundsIsMonotonicAndCanonical(t *testing.T) {
	from, to := mergeCoverageBounds(
		"2026-08-12T00:00:00Z", "2026-08-12T01:00:00.1Z",
		"2026-08-12T00:30:00.123456789Z", "2026-08-12T00:45:00Z",
	)
	if from != "2026-08-12T00:00:00.000000000Z" || to != "2026-08-12T01:00:00.100000000Z" {
		t.Fatalf("bounds moved backwards or were not canonical: %s..%s", from, to)
	}
	from, to = mergeCoverageBounds(
		"", "", "2026-08-12T00:00:00.1+00:00", "2026-08-12T00:00:00.9+00:00",
	)
	if from != "2026-08-12T00:00:00.100000000Z" || to != "2026-08-12T00:00:00.900000000Z" {
		t.Fatalf("bounds were not normalized: %s..%s", from, to)
	}
}

func TestDuckDBNanosecondDataTimeIdentityAndRange(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "prices",
		ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash",
		Columns: []*viewindex.Column{{ColumnName: "value", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}},
	}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	second := first.Add(time.Nanosecond)
	write := func(at time.Time, value float64) viewindex.RowWrite {
		return viewindex.RowWrite{
			Key: viewindex.RowKey{Key: &pb.RowKey{
				SpaceId: "s", DatasetId: "prices",
				Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
					SubjectId: "BTC", Frequency: "1m", DataTime: at.Format(time.RFC3339Nano),
				}},
			}},
			Fields: []*pb.FieldValue{{
				FieldId: "value",
				Value:   &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: value}},
			}},
		}
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites:      []viewindex.RowWrite{write(first, 1), write(second, 2)},
		ViewRevision:   1,
		ViewSchemaHash: "hash",
		WriteMode:      viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	rows, total, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{
		TimeRange: &pb.TimeRange{
			StartTime: first.Format(time.RFC3339Nano),
			EndTime:   second.Add(time.Nanosecond).Format(time.RFC3339Nano),
		},
		Sorts:     []*pb.SortSpec{{FieldName: "data_time"}},
		Limit:     10,
		TotalMode: pb.TotalMode_FORCE_EXACT,
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("nanosecond-distinct rows collapsed: total=%d rows=%v", total, rows)
	}
	if got := rows[0].GetKey().GetTimeSeries().GetDataTime(); got != first.Format(time.RFC3339Nano) {
		t.Fatalf("first data_time=%q", got)
	}
	if got := rows[1].GetKey().GetTimeSeries().GetDataTime(); got != second.Format(time.RFC3339Nano) {
		t.Fatalf("second data_time=%q", got)
	}
	rows, total, err = manager.Query(context.Background(), "idx", viewindex.QuerySpec{
		TimeRange: &pb.TimeRange{
			StartTime: first.Format(time.RFC3339Nano),
			EndTime:   second.Format(time.RFC3339Nano),
		},
		Limit:     10,
		TotalMode: pb.TotalMode_FORCE_EXACT,
	})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(rows) != 1 || rows[0].GetKey().GetTimeSeries().GetDataTime() != first.Format(time.RFC3339Nano) {
		t.Fatalf("half-open nanosecond range mismatch: total=%d rows=%v", total, rows)
	}
}

func TestDuckTypeMapping(t *testing.T) {
	cases := map[pb.FieldValueType]string{
		pb.FieldValueType_FIELD_VALUE_TYPE_INT:         "BIGINT",
		pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE:      "DOUBLE",
		pb.FieldValueType_FIELD_VALUE_TYPE_BOOL:        "BOOLEAN",
		pb.FieldValueType_FIELD_VALUE_TYPE_TIME:        "TIMESTAMP_NS",
		pb.FieldValueType_FIELD_VALUE_TYPE_BYTES:       "BLOB",
		pb.FieldValueType_FIELD_VALUE_TYPE_JSON:        "JSON",
		pb.FieldValueType_FIELD_VALUE_TYPE_STRING:      "VARCHAR",
		pb.FieldValueType_FIELD_VALUE_TYPE_UNSPECIFIED: "VARCHAR",
	}
	for valueType, want := range cases {
		if got := duckType(valueType); got != want {
			t.Fatalf("duckType(%s)=%q want %q", valueType, got, want)
		}
	}
}

func TestConditionSQLOperators(t *testing.T) {
	col := "close"
	val := []*pb.TypedValue{{Value: &pb.TypedValue_DoubleValue{DoubleValue: 1}}}
	sql, args, err := conditionSQL(viewindex.Filter{Column: col, Op: pb.FilterOp_FILTER_OP_GTE, Values: val}, pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE)
	if err != nil || sql != `"close" >= ?` || len(args) != 1 {
		t.Fatalf("gte: sql=%q args=%v err=%v", sql, args, err)
	}
	sql, args, err = conditionSQL(viewindex.Filter{Column: col, Op: pb.FilterOp_FILTER_OP_IN, Values: []*pb.TypedValue{
		{Value: &pb.TypedValue_DoubleValue{DoubleValue: 1}},
		{Value: &pb.TypedValue_DoubleValue{DoubleValue: 2}},
	}}, pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE)
	if err != nil || sql != `"close" IN (?,?)` || len(args) != 2 {
		t.Fatalf("in: sql=%q args=%v err=%v", sql, args, err)
	}
	sql, args, err = conditionSQL(viewindex.Filter{Column: col, Op: pb.FilterOp_FILTER_OP_BETWEEN, Values: []*pb.TypedValue{
		{Value: &pb.TypedValue_DoubleValue{DoubleValue: 1}},
		{Value: &pb.TypedValue_DoubleValue{DoubleValue: 2}},
	}}, pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE)
	if err != nil || sql != `"close" BETWEEN ? AND ?` || len(args) != 2 {
		t.Fatalf("between: sql=%q args=%v err=%v", sql, args, err)
	}
	sql, args, err = conditionSQL(viewindex.Filter{Column: "name", Op: pb.FilterOp_FILTER_OP_LIKE, Values: []*pb.TypedValue{
		{Value: &pb.TypedValue_StringValue{StringValue: "btc"}},
	}}, pb.FieldValueType_FIELD_VALUE_TYPE_STRING)
	if err != nil || sql != `"name" LIKE '%' || ? || '%'` || len(args) != 1 || args[0] != "btc" {
		t.Fatalf("like substring: sql=%q args=%v err=%v", sql, args, err)
	}
}

func TestFilterSQLGroupLogical(t *testing.T) {
	columns := map[string]pb.FieldValueType{"close": pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, "volume": pb.FieldValueType_FIELD_VALUE_TYPE_INT}
	sql, args, err := filterSQL([]viewindex.FilterGroup{
		{Conds: []viewindex.Filter{{Column: "close", Op: pb.FilterOp_FILTER_OP_GT, Values: []*pb.TypedValue{{Value: &pb.TypedValue_DoubleValue{DoubleValue: 1}}}}}, Logical: pb.FilterLogical_FILTER_LOGICAL_AND},
		{Conds: []viewindex.Filter{{Column: "volume", Op: pb.FilterOp_FILTER_OP_LT, Values: []*pb.TypedValue{{Value: &pb.TypedValue_IntValue{IntValue: 100}}}}}, Logical: pb.FilterLogical_FILTER_LOGICAL_AND},
	}, pb.FilterLogical_FILTER_LOGICAL_OR, columns)
	if err != nil || !strings.Contains(sql, " OR ") || len(args) != 2 {
		t.Fatalf("group or: sql=%q args=%v err=%v", sql, args, err)
	}
}

func TestDuckDBPrepareDDLAndWriteModes(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash", Columns: []*viewindex.Column{
		{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
		{ColumnName: "volume", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_INT},
		{ColumnName: "symbol", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_STRING},
	}}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	db, _, _, _, err := manager.getIndex(context.Background(), "idx")
	if err != nil {
		t.Fatal(err)
	}
	var ddl string
	if err := db.QueryRowContext(context.Background(), `SELECT sql FROM duckdb_indexes() WHERE index_name = 'idx_view_rows_data_time'`).Scan(&ddl); err != nil {
		t.Fatalf("data_time index missing: %v", err)
	}
	if !strings.Contains(strings.ToLower(ddl), "data_time") {
		t.Fatalf("unexpected index ddl: %s", ddl)
	}
	var tableSQL string
	if err := db.QueryRowContext(context.Background(), `SELECT sql FROM duckdb_tables() WHERE table_name = 'view_rows'`).Scan(&tableSQL); err != nil {
		t.Fatalf("view_rows table missing: %v", err)
	}
	lower := strings.ToLower(tableSQL)
	if !strings.Contains(lower, "primary key") || !strings.Contains(lower, "subject_id") {
		t.Fatalf("unexpected table ddl: %s", tableSQL)
	}

	key := &pb.RowKey{SpaceId: "s", DatasetId: "prices", Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{SubjectId: "BTC", Frequency: "1m", DataTime: "2026-07-20T00:00:00Z"}}}
	write := func(mode viewindex.WriteMode, fields []*pb.FieldValue) {
		t.Helper()
		if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
			RowWrites:    []viewindex.RowWrite{{Key: viewindex.RowKey{Key: key}, Fields: fields}},
			ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: mode,
		}); err != nil {
			t.Fatal(err)
		}
	}
	write(viewindex.LiveWrite, []*pb.FieldValue{
		{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 100}}},
		{FieldId: "volume", Value: &pb.TypedValue{Value: &pb.TypedValue_IntValue{IntValue: 10}}},
		{FieldId: "symbol", Value: &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: "btc-usd"}}},
	})
	// LiveWrite updates only the fields present in the patch; omitted columns
	// remain available for the next factor read.
	write(viewindex.LiveWrite, []*pb.FieldValue{
		{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 110}}},
	})
	rows, _, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{Keys: []*pb.RowKey{key}, Limit: 1})
	if err != nil || len(rows) != 1 {
		t.Fatalf("live overwrite query: rows=%v err=%v", rows, err)
	}
	var volumePresent bool
	for _, field := range rows[0].GetFields() {
		if field != nil && field.GetFieldId() == "volume" && field.GetValue() != nil {
			volumePresent = true
		}
	}
	if !volumePresent {
		t.Fatalf("live write should preserve omitted columns: %v", rows[0].GetFields())
	}
	// Seed again, then Backfill only fills missing.
	write(viewindex.LiveWrite, []*pb.FieldValue{
		{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 100}}},
		{FieldId: "symbol", Value: &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: "btc"}}},
	})
	write(viewindex.Backfill, []*pb.FieldValue{
		{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 999}}},
		{FieldId: "volume", Value: &pb.TypedValue{Value: &pb.TypedValue_IntValue{IntValue: 42}}},
	})
	rows, _, err = manager.Query(context.Background(), "idx", viewindex.QuerySpec{Keys: []*pb.RowKey{key}, Limit: 1})
	if err != nil || len(rows) != 1 {
		t.Fatalf("backfill query: rows=%v err=%v", rows, err)
	}
	var closeVal float64
	var volumeVal int64
	for _, field := range rows[0].GetFields() {
		if field == nil || field.GetValue() == nil {
			continue
		}
		switch field.GetFieldId() {
		case "close":
			closeVal = field.GetValue().GetDoubleValue()
		case "volume":
			volumeVal = field.GetValue().GetIntValue()
		}
	}
	if closeVal != 100 || volumeVal != 10 {
		t.Fatalf("backfill should keep existing close and volume: close=%v volume=%v fields=%v", closeVal, volumeVal, rows[0].GetFields())
	}
	rows, _, err = manager.Query(context.Background(), "idx", viewindex.QuerySpec{
		Groups: []viewindex.FilterGroup{{Conds: []viewindex.Filter{{Column: "symbol", Op: pb.FilterOp_FILTER_OP_LIKE, Values: []*pb.TypedValue{{Value: &pb.TypedValue_StringValue{StringValue: "bt"}}}}}}},
		Limit:  10, TotalMode: pb.TotalMode_FORCE_EXACT,
	})
	if err != nil || len(rows) != 1 {
		t.Fatalf("like substring query: rows=%v err=%v", rows, err)
	}
}

func TestDuckDBDuplicateRowKeyUsesLastFieldValue(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash", Columns: []*viewindex.Column{{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}}}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	key := duckRowKey("s", "prices", "BTC", "1m", "2026-07-20T00:00:00Z", "venue:binance")
	value := func(v float64) *pb.FieldValue {
		return &pb.FieldValue{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: v}}}
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: []viewindex.RowWrite{
			{Key: viewindex.RowKey{Key: key}, Fields: []*pb.FieldValue{value(10)}},
			{Key: viewindex.RowKey{Key: key}, Fields: []*pb.FieldValue{value(20)}},
		},
		ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	rows, _, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{Keys: []*pb.RowKey{key}, Limit: 1})
	if err != nil || len(rows) != 1 {
		t.Fatalf("query rows=%v err=%v", rows, err)
	}
	if got := rows[0].GetFields()[0].GetValue().GetDoubleValue(); got != 20 {
		t.Fatalf("close = %v, want last value 20", got)
	}
}

func TestDuckDBDuplicatePhysicalRowKeyCollapsesMetadataDifferences(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash", Columns: []*viewindex.Column{{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}}}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	value := func(v float64) *pb.FieldValue {
		return &pb.FieldValue{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: v}}}
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: []viewindex.RowWrite{
			{Key: viewindex.RowKey{Key: duckRowKey("space-a", "prices", "BTC", "1m", "2026-07-20T00:00:00Z", "venue:binance")}, Fields: []*pb.FieldValue{value(10)}},
			{Key: viewindex.RowKey{Key: duckRowKey("space-b", "other-dataset", "BTC", "1m", "2026-07-20T00:00:00Z", "venue:binance")}, Fields: []*pb.FieldValue{value(20)}},
		},
		ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	key := duckRowKey("s", "prices", "BTC", "1m", "2026-07-20T00:00:00Z", "venue:binance")
	rows, _, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{Keys: []*pb.RowKey{key}, Limit: 1})
	if err != nil || len(rows) != 1 {
		t.Fatalf("query rows=%v err=%v", rows, err)
	}
	if got := rows[0].GetFields()[0].GetValue().GetDoubleValue(); got != 20 {
		t.Fatalf("close = %v, want last value 20", got)
	}
}

func TestPhysicalRowKeyIDAvoidsDelimiterCollisions(t *testing.T) {
	first := &pb.RowKey{Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
		SubjectId: "a", Frequency: "b\x00c", DataTime: "2026-07-20T00:00:00Z", SeriesTag: "tag",
	}}}
	second := &pb.RowKey{Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
		SubjectId: "a\x00b", Frequency: "c", DataTime: "2026-07-20T00:00:00Z", SeriesTag: "tag",
	}}}
	if got, want := physicalRowKeyID(first), physicalRowKeyID(second); got == want {
		t.Fatalf("physical row key IDs collide: %q", got)
	}
}

func TestPhysicalRowKeyIDCanonicalizesEquivalentTimes(t *testing.T) {
	first := &pb.RowKey{Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
		SubjectId: "BTC", Frequency: "1m", DataTime: "2026-01-01T00:00:00Z", SeriesTag: "venue:binance",
	}}}
	second := &pb.RowKey{Kind: &pb.RowKey_TimeSeries{TimeSeries: &pb.TimeSeriesRowKey{
		SubjectId: "BTC", Frequency: "1m", DataTime: "2026-01-01T08:00:00+08:00", SeriesTag: "venue:binance",
	}}}
	if got, want := physicalRowKeyID(first), physicalRowKeyID(second); got != want {
		t.Fatalf("equivalent RFC3339 times have different IDs: %q != %q", got, want)
	}
}

func TestDuckDBEquivalentPhysicalTimesCollapseInOneWrite(t *testing.T) {
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash", Columns: []*viewindex.Column{{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}}}
	if err := manager.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	value := func(v float64) *pb.FieldValue {
		return &pb.FieldValue{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: v}}}
	}
	rows := []viewindex.RowWrite{
		{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", "2026-01-01T00:00:00Z", "venue:binance")}, Fields: []*pb.FieldValue{value(10)}},
		{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", "2026-01-01T08:00:00+08:00", "venue:binance")}, Fields: []*pb.FieldValue{value(20)}},
	}
	if err := manager.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: rows, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}
	key := duckRowKey("s", "prices", "BTC", "1m", "2026-01-01T00:00:00Z", "venue:binance")
	got, _, err := manager.Query(context.Background(), "idx", viewindex.QuerySpec{Keys: []*pb.RowKey{key}, Limit: 1})
	if err != nil || len(got) != 1 {
		t.Fatalf("query rows=%v err=%v", got, err)
	}
	if value := got[0].GetFields()[0].GetValue().GetDoubleValue(); value != 20 {
		t.Fatalf("close = %v, want last value 20", value)
	}
}

func TestNormalizeColumnValueDropsMalformedJSONOnlyDuringBackfill(t *testing.T) {
	value := "map[CalleeContainerName:storage CalleeMethod:GetDataset]"
	got, err := normalizeColumnValue(value, pb.FieldValueType_FIELD_VALUE_TYPE_JSON, viewindex.Backfill)
	if err != nil || got != nil {
		t.Fatalf("backfill malformed JSON = (%v, %v), want (nil, nil)", got, err)
	}
	if _, err := normalizeColumnValue(value, pb.FieldValueType_FIELD_VALUE_TYPE_JSON, viewindex.LiveWrite); err == nil {
		t.Fatal("live malformed JSON should fail")
	}
}

func TestDuckDBStatConcurrentWithWriteDoesNotConflict(t *testing.T) {
	ctx := context.Background()
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash",
		Columns: []*viewindex.Column{{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE}},
	}
	if err := manager.Prepare(ctx, "idx", schema); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	writeAt := func(minute int) error {
		at := base.Add(time.Duration(minute) * time.Minute).Format(time.RFC3339Nano)
		return manager.Write(ctx, "idx", viewindex.ViewIndexWriteBatch{
			RowWrites: []viewindex.RowWrite{{
				Key:    viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", at, "")},
				Fields: []*pb.FieldValue{{FieldId: "close", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: float64(minute)}}}},
			}},
			ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
		})
	}
	if err := writeAt(0); err != nil {
		t.Fatal(err)
	}

	const writes = 40
	const readers = 4
	stopReaders := make(chan struct{})
	errCh := make(chan error, readers+1)
	var readerWG sync.WaitGroup
	for r := 0; r < readers; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				if _, err := manager.Stat(ctx, "idx"); err != nil {
					errCh <- fmt.Errorf("concurrent Stat failed: %w", err)
					return
				}
			}
		}()
	}

	for i := 1; i <= writes; i++ {
		if err := writeAt(i); err != nil {
			close(stopReaders)
			readerWG.Wait()
			t.Fatalf("concurrent Write %d failed: %v", i, err)
		}
	}
	close(stopReaders)
	readerWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	stats, err := manager.Stat(ctx, "idx")
	if err != nil {
		t.Fatal(err)
	}
	wantFrom := canonicalCoverageTime(base)
	wantTo := canonicalCoverageTime(base.Add(writes * time.Minute))
	if stats.EntryCount != writes+1 || stats.IndexedFrom != wantFrom || stats.IndexedTo != wantTo {
		t.Fatalf("final stats = count:%d %s..%s, want %d %s..%s", stats.EntryCount, stats.IndexedFrom, stats.IndexedTo, writes+1, wantFrom, wantTo)
	}
}

func TestDuckDBStatMergesInMemoryWithoutWritingViewMeta(t *testing.T) {
	ctx := context.Background()
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash"}
	if err := manager.Prepare(ctx, "idx", schema); err != nil {
		t.Fatal(err)
	}
	if err := manager.Write(ctx, "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: []viewindex.RowWrite{
			{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", "2026-07-20T00:00:00Z", "")}},
			{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", "2026-07-20T00:05:00Z", "")}},
		},
		ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	// 清空 view_meta 边界模拟未落盘状态，验证 Stat 只在内存合并返回、不写回 view_meta。
	db, _, _, _, err := manager.getIndex(ctx, "idx")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE view_meta SET indexed_from = '', indexed_to = '' WHERE singleton = 1`); err != nil {
		t.Fatal(err)
	}
	stats, err := manager.Stat(ctx, "idx")
	if err != nil {
		t.Fatal(err)
	}
	if stats.IndexedFrom != "2026-07-20T00:00:00.000000000Z" || stats.IndexedTo != "2026-07-20T00:05:00.000000000Z" {
		t.Fatalf("Stat merged bounds = %s..%s", stats.IndexedFrom, stats.IndexedTo)
	}
	meta, err := manager.StatMetadata(ctx, "idx")
	if err != nil {
		t.Fatal(err)
	}
	if meta.IndexedFrom != "" || meta.IndexedTo != "" {
		t.Fatalf("Stat unexpectedly persisted bounds into view_meta: %s..%s", meta.IndexedFrom, meta.IndexedTo)
	}
}

func TestDuckDBStatReturnsEmptyBoundsWhenRowsEmptyDespiteStaleViewMeta(t *testing.T) {
	ctx := context.Background()
	manager, err := OpenIndexManager(IndexManagerOptions{Root: filepath.Join(t.TempDir(), "duckdb")})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "prices", ViewVersion: 1, Engine: "duckdb", SchemaHash: "hash"}
	if err := manager.Prepare(ctx, "idx", schema); err != nil {
		t.Fatal(err)
	}
	if err := manager.Write(ctx, "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: []viewindex.RowWrite{
			{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", "2026-07-20T00:00:00Z", "")}},
			{Key: viewindex.RowKey{Key: duckRowKey("s", "prices", "BTC", "1m", "2026-07-20T00:05:00Z", "")}},
		},
		ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	// 模拟 DeleteOldestRows 删空到 FinishOldestRowsDelete 落盘之间：view_rows 已空而 view_meta 仍有旧边界。
	db, _, _, _, err := manager.getIndex(ctx, "idx")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM view_rows`); err != nil {
		t.Fatal(err)
	}
	stats, err := manager.Stat(ctx, "idx")
	if err != nil {
		t.Fatal(err)
	}
	if stats.EntryCount != 0 || stats.IndexedFrom != "" || stats.IndexedTo != "" {
		t.Fatalf("空表 Stat 应返回空边界，实际 count=%d bounds=%q..%q", stats.EntryCount, stats.IndexedFrom, stats.IndexedTo)
	}
	// Stat 保持完全只读，不修改 view_meta。
	meta, err := manager.StatMetadata(ctx, "idx")
	if err != nil {
		t.Fatal(err)
	}
	if meta.IndexedFrom == "" || meta.IndexedTo == "" {
		t.Fatalf("Stat 不应写回 view_meta，实际=%q..%q", meta.IndexedFrom, meta.IndexedTo)
	}
}

func TestDuckDBToTypedValueBytesRejectsNonBytesWithoutPanic(t *testing.T) {
	if _, err := dbToTypedValue("not-bytes", pb.FieldValueType_FIELD_VALUE_TYPE_BYTES); err == nil {
		t.Fatal("expected error for non-byte-slice value")
	}
	got, err := dbToTypedValue([]byte("abc"), pb.FieldValueType_FIELD_VALUE_TYPE_BYTES)
	if err != nil || string(got.GetBytesValue()) != "abc" {
		t.Fatalf("got=%v err=%v", got, err)
	}
}
