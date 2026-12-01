package bleve

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/mooyang-code/moox/modules/storage/internal/service/viewindex"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

func TestBleveStructuredAndFullTextQuery(t *testing.T) {
	index, err := Open(Options{Path: filepath.Join(t.TempDir(), "bleve")})
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "records", ViewVersion: 1, Engine: "bleve", SchemaHash: "hash", Columns: []*viewindex.Column{
		{ColumnName: "title", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_STRING},
		{ColumnName: "score", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
	}}
	if err := index.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	row := func(id, title string, score float64) viewindex.RowWrite {
		return viewindex.RowWrite{Key: viewindex.RowKey{Key: &pb.RowKey{SpaceId: "s", DatasetId: "records", Kind: &pb.RowKey_Record{Record: &pb.RecordRowKey{RecordId: id, Version: "1"}}}}, Fields: []*pb.FieldValue{
			{FieldId: "title", Value: &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: title}}},
			{FieldId: "score", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: score}}},
		}}
	}
	if err := index.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{row("r1", "quant research", 0.9), row("r2", "macro note", 0.2)}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}
	rows, total, err := index.Query(context.Background(), "idx", viewindex.QuerySpec{TextQuery: "research", Groups: []viewindex.FilterGroup{{Conds: []viewindex.Filter{{Column: "score", Op: pb.FilterOp_FILTER_OP_GT, Values: []*pb.TypedValue{{Value: &pb.TypedValue_DoubleValue{DoubleValue: 0.5}}}}}}}, Limit: 10, TotalMode: pb.TotalMode_FORCE_EXACT})
	if err != nil || total != 1 || len(rows) != 1 || rows[0].GetKey().GetRecord().GetRecordId() != "r1" {
		t.Fatalf("rows=%v total=%d err=%v", rows, total, err)
	}
	// LiveWrite is a field patch; omitted columns remain unchanged.
	if err := index.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: []viewindex.RowWrite{{
			Key:    viewindex.RowKey{Key: rows[0].GetKey()},
			Fields: []*pb.FieldValue{{FieldId: "title", Value: &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: "updated"}}}},
		}},
		ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	rows, _, err = index.Query(context.Background(), "idx", viewindex.QuerySpec{Keys: []*pb.RowKey{rows[0].GetKey()}, Limit: 10})
	if err != nil || len(rows) != 1 {
		t.Fatalf("overwrite query failed: rows=%v err=%v", rows, err)
	}
	var title string
	var scorePresent bool
	for _, field := range rows[0].GetFields() {
		if field == nil {
			continue
		}
		switch field.GetFieldId() {
		case "title":
			title = field.GetValue().GetStringValue()
		case "score":
			scorePresent = field.GetValue() != nil
		}
	}
	if title != "updated" || !scorePresent {
		t.Fatalf("expected partial update to preserve score, got title=%q scorePresent=%v fields=%v", title, scorePresent, rows[0].GetFields())
	}
	if oldRows, _, err := index.Query(context.Background(), "idx", viewindex.QuerySpec{TextQuery: "quant", Limit: 10}); err != nil {
		t.Fatal(err)
	} else if len(oldRows) != 0 {
		t.Fatalf("old full-text value still matches after replacement: %v", oldRows)
	}
	if newRows, _, err := index.Query(context.Background(), "idx", viewindex.QuerySpec{TextQuery: "updated", Limit: 10}); err != nil {
		t.Fatal(err)
	} else if len(newRows) != 1 {
		t.Fatalf("new full-text value did not match: %v", newRows)
	}

	// Multiple partial writes for one RowKey in a single batch must merge
	// against the pending document before Bleve commits the batch.
	if err := index.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: []viewindex.RowWrite{
			{Key: viewindex.RowKey{Key: rows[0].GetKey()}, Fields: []*pb.FieldValue{{FieldId: "title", Value: &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: "batch-title"}}}}},
			{Key: viewindex.RowKey{Key: rows[0].GetKey()}, Fields: []*pb.FieldValue{{FieldId: "score", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 3.0}}}}},
		},
		ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	rows, _, err = index.Query(context.Background(), "idx", viewindex.QuerySpec{Keys: []*pb.RowKey{rows[0].GetKey()}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("batch merge query failed: rows=%v err=%v", rows, err)
	}
	if !hasStringField(rows[0], "title", "batch-title") || !hasFloatField(rows[0], "score", 3.0) {
		t.Fatalf("same-batch partial writes lost fields: %v", rows[0])
	}
}

func TestConcurrentColdOpenDoesNotLeaveIndexLocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bleve")
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "records", ViewVersion: 1, Engine: "bleve", SchemaHash: "hash", Columns: []*viewindex.Column{{ColumnName: "title", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_STRING}}}
	first, err := Open(Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	index, err := Open(Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := index.get("idx")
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

func hasStringField(row *pb.Row, name, want string) bool {
	for _, field := range row.GetFields() {
		if field != nil && field.GetFieldId() == name && field.GetValue().GetStringValue() == want {
			return true
		}
	}
	return false
}

func hasFloatField(row *pb.Row, name string, want float64) bool {
	for _, field := range row.GetFields() {
		if field != nil && field.GetFieldId() == name && field.GetValue().GetDoubleValue() == want {
			return true
		}
	}
	return false
}

func TestBleveBackfillDoesNotOverwriteLiveRecordFields(t *testing.T) {
	index, err := Open(Options{Path: filepath.Join(t.TempDir(), "bleve")})
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "records", ViewVersion: 1, Engine: "bleve", SchemaHash: "hash", Columns: []*viewindex.Column{
		{ColumnName: "title", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_STRING},
		{ColumnName: "score", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
	}}
	if err := index.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	key := &pb.RowKey{SpaceId: "s", DatasetId: "records", Kind: &pb.RowKey_Record{Record: &pb.RecordRowKey{RecordId: "r1", Version: "1"}}}
	field := func(id string, value *pb.TypedValue) *pb.FieldValue { return &pb.FieldValue{FieldId: id, Value: value} }
	if err := index.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{{Key: viewindex.RowKey{Key: key}, Fields: []*pb.FieldValue{
		field("title", &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: "live"}}),
		field("score", &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 2}}),
	}}}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}
	if err := index.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{{Key: viewindex.RowKey{Key: key}, Fields: []*pb.FieldValue{
		field("title", &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: "old"}}),
		field("score", &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 1}}),
	}}}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.Backfill}); err != nil {
		t.Fatal(err)
	}
	rows, _, err := index.Query(context.Background(), "idx", viewindex.QuerySpec{Keys: []*pb.RowKey{key}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	values := map[string]string{}
	var score float64
	for _, f := range rows[0].GetFields() {
		values[f.GetFieldId()] = f.GetValue().GetStringValue()
		if f.GetFieldId() == "score" {
			score = f.GetValue().GetDoubleValue()
		}
	}
	if values["title"] != "live" || score != 2 {
		t.Fatalf("backfill overwrote live values: fields=%v", rows[0].GetFields())
	}
}

func TestBleveSubstringLikeAndMapping(t *testing.T) {
	if got := bleveSubstringPattern("research"); got != "*research*" {
		t.Fatalf("substring pattern=%q", got)
	}
	index, err := Open(Options{Path: filepath.Join(t.TempDir(), "bleve")})
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "records", ViewVersion: 1, Engine: "bleve", SchemaHash: "hash", Columns: []*viewindex.Column{
		{ColumnName: "title", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_STRING},
		{ColumnName: "score", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE},
	}}
	if err := index.Prepare(context.Background(), "idx", schema); err != nil {
		t.Fatal(err)
	}
	if err := index.Write(context.Background(), "idx", viewindex.ViewIndexWriteBatch{
		RowWrites: []viewindex.RowWrite{{
			Key: viewindex.RowKey{Key: &pb.RowKey{SpaceId: "s", DatasetId: "records", Kind: &pb.RowKey_Record{Record: &pb.RecordRowKey{RecordId: "r1", Version: "1"}}}},
			Fields: []*pb.FieldValue{
				{FieldId: "title", Value: &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: "quant research note"}}},
				{FieldId: "score", Value: &pb.TypedValue{Value: &pb.TypedValue_DoubleValue{DoubleValue: 0.8}}},
			},
		}},
		ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite,
	}); err != nil {
		t.Fatal(err)
	}
	rows, total, err := index.Query(context.Background(), "idx", viewindex.QuerySpec{
		Groups: []viewindex.FilterGroup{{Conds: []viewindex.Filter{{Column: "title", Op: pb.FilterOp_FILTER_OP_LIKE, Values: []*pb.TypedValue{{Value: &pb.TypedValue_StringValue{StringValue: "research"}}}}}}},
		Limit:  10, TotalMode: pb.TotalMode_FORCE_EXACT,
	})
	if err != nil || total != 1 || len(rows) != 1 {
		t.Fatalf("like rows=%v total=%d err=%v", rows, total, err)
	}
}

// 跟随位置写在索引旁的元数据里：随行写入落盘，单独落盘只前进不后退，重新打开后仍在。
func TestBleveFollowStatePersists(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "bleve")
	index, err := Open(Options{Path: root})
	if err != nil {
		t.Fatal(err)
	}
	schema := viewindex.ViewIndexSchema{SpaceID: "s", DatasetID: "records", ViewVersion: 1, Engine: "bleve", SchemaHash: "hash", DatasetCreatedAt: 1793491200000, Columns: []*viewindex.Column{
		{ColumnName: "title", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_STRING},
	}}
	if err := index.Prepare(ctx, "idx", schema); err != nil {
		t.Fatal(err)
	}
	if err := index.SaveFollowState(ctx, "idx", viewindex.FollowState{Cursor: viewindex.ChangeCursor{StoreID: "store", Sequence: 5}, BuiltSequence: 7}); err != nil {
		t.Fatal(err)
	}
	row := viewindex.RowWrite{Key: viewindex.RowKey{Key: &pb.RowKey{SpaceId: "s", DatasetId: "records", Kind: &pb.RowKey_Record{Record: &pb.RecordRowKey{RecordId: "r1", Version: "1"}}}}, Fields: []*pb.FieldValue{
		{FieldId: "title", Value: &pb.TypedValue{Value: &pb.TypedValue_StringValue{StringValue: "t"}}},
	}}
	if err := index.Write(ctx, "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{row}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite, Cursor: &viewindex.ChangeCursor{StoreID: "store", Sequence: 9}}); err != nil {
		t.Fatal(err)
	}
	if err := index.SaveFollowState(ctx, "idx", viewindex.FollowState{Cursor: viewindex.ChangeCursor{StoreID: "store", Sequence: 6}}); err != nil {
		t.Fatal(err)
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(Options{Path: root})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	stats, err := reopened.StatMetadata(ctx, "idx")
	if err != nil {
		t.Fatal(err)
	}
	want := viewindex.FollowState{Cursor: viewindex.ChangeCursor{StoreID: "store", Sequence: 9}, BuiltSequence: 7}
	if stats.Follow != want {
		t.Fatalf("跟随进度=%+v，应为 %+v", stats.Follow, want)
	}
	if stats.DatasetCreatedAt != 1793491200000 {
		t.Fatalf("重新打开后 View 创建时间=%d", stats.DatasetCreatedAt)
	}
}

// Prepare 先建目录后写 meta.json：进程在两步之间退出时，统计按半成品返回（存在、没有数据集与跟随进度），不报错。
func TestStatTreatsDirectoryWithoutMetaAsHalfPrepared(t *testing.T) {
	root := filepath.Join(t.TempDir(), "bleve")
	index, err := Open(Options{Path: root})
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	id := viewindex.IndexID("space", "records")
	if err := os.MkdirAll(filepath.Join(root, id), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, stat := range map[string]func(context.Context, string) (viewindex.ViewIndexStats, error){"StatMetadata": index.StatMetadata, "Stat": index.Stat} {
		stats, err := stat(context.Background(), id)
		if err != nil || !stats.Exists || stats.DatasetID != "" || stats.Follow.Cursor.StoreID != "" {
			t.Fatalf("%s = %+v err=%v，想要存在的半成品", name, stats, err)
		}
	}
	if err := index.Remove(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, id)); !os.IsNotExist(err) {
		t.Fatalf("半成品应能删除，stat err=%v", err)
	}
}

func TestBleveRoundTripsJSONAndBytesAndAllowsConcurrentQueries(t *testing.T) {
	ctx := context.Background()
	index, err := Open(Options{Path: filepath.Join(t.TempDir(), "bleve")})
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	schema := viewindex.ViewIndexSchema{
		SpaceID: "s", DatasetID: "records", ViewVersion: 1, Engine: "bleve", SchemaHash: "hash",
		Columns: []*viewindex.Column{
			{ColumnName: "payload", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_JSON},
			{ColumnName: "raw", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_BYTES},
		},
	}
	if err := index.Prepare(ctx, "idx", schema); err != nil {
		t.Fatal(err)
	}
	row := viewindex.RowWrite{
		Key: viewindex.RowKey{Key: &pb.RowKey{SpaceId: "s", DatasetId: "records", Kind: &pb.RowKey_Record{Record: &pb.RecordRowKey{RecordId: "r1", Version: "1"}}}},
		Fields: []*pb.FieldValue{
			{FieldId: "payload", Value: &pb.TypedValue{Value: &pb.TypedValue_JsonValue{JsonValue: `{"k":"v"}`}}},
			{FieldId: "raw", Value: &pb.TypedValue{Value: &pb.TypedValue_BytesValue{BytesValue: []byte("hello-bytes")}}},
		},
	}
	if err := index.Write(ctx, "idx", viewindex.ViewIndexWriteBatch{RowWrites: []viewindex.RowWrite{row}, ViewRevision: 1, ViewSchemaHash: "hash", WriteMode: viewindex.LiveWrite}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 10; n++ {
				rows, _, err := index.Query(ctx, "idx", viewindex.QuerySpec{Limit: 10})
				if err != nil {
					errCh <- err
					return
				}
				if len(rows) != 1 || len(rows[0].GetFields()) != 2 {
					errCh <- os.ErrInvalid
					return
				}
				got := make(map[string]*pb.TypedValue, 2)
				for _, f := range rows[0].GetFields() {
					got[f.GetFieldId()] = f.GetValue()
				}
				if _, ok := got["payload"].GetValue().(*pb.TypedValue_JsonValue); !ok || got["payload"].GetJsonValue() != `{"k":"v"}` {
					errCh <- os.ErrInvalid
					return
				}
				if _, ok := got["raw"].GetValue().(*pb.TypedValue_BytesValue); !ok || string(got["raw"].GetBytesValue()) != "hello-bytes" {
					errCh <- os.ErrInvalid
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Query failed: %v", err)
	}
}
