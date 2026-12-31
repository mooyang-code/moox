package schema

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/glebarez/go-sqlite"
)

func TestMetadataSchemaContract(t *testing.T) {
	sql, err := os.ReadFile("metadata.sql")
	if err != nil {
		t.Fatal(err)
	}
	text := string(sql)
	if text != AllSQL() {
		t.Fatal("AllSQL() does not match metadata.sql")
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS t_tags (",
		"CREATE TABLE IF NOT EXISTS t_subject_tags (",
		"CREATE TABLE IF NOT EXISTS t_subject_tag_history (",
		"c_subject_tags_json TEXT NOT NULL DEFAULT '[]'",
		"CHECK (c_mode IN ('auto', 'manual'))",
		"CHECK (c_status IN ('active', 'inactive'))",
		"CHECK (c_event_type IN ('anchor', 'active', 'inactive', 'removed'))",
		"CHECK (c_source IN ('live_trigger', 'baseline', 'derived', 'import'))",
		"CREATE TRIGGER IF NOT EXISTS trg_t_tags_mtime",
		"CREATE TRIGGER IF NOT EXISTS trg_t_tags_history_anchor",
		"CREATE TRIGGER IF NOT EXISTS trg_t_subject_tags_mtime",
		"CREATE TRIGGER IF NOT EXISTS trg_t_subject_tags_history_insert",
		"CREATE TRIGGER IF NOT EXISTS trg_t_subject_tags_history_update",
		"CREATE TRIGGER IF NOT EXISTS trg_t_subject_tags_history_delete",
		"idx_t_subject_tag_history_lookup",
		"idx_t_subject_tag_history_subject",
		"c_name TEXT NOT NULL",
		"c_freq TEXT NOT NULL DEFAULT '',",
		"c_revision INTEGER NOT NULL DEFAULT 1,",
		"c_status TEXT NOT NULL DEFAULT 'active',",
		"CHECK (c_revision > 0)",
		"CHECK (c_status IN ('active', 'disabled'))",
		"FOREIGN KEY (c_space_id) REFERENCES t_spaces (c_space_id) ON DELETE CASCADE ON UPDATE CASCADE",
		"c_dataset_id TEXT NOT NULL",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metadata schema missing %q", want)
		}
	}
	if strings.Contains(text, "UNIQUE (c_tag_id)") {
		t.Errorf("metadata schema must not have global UNIQUE (c_tag_id) on t_tags")
	}
	removedTables := []string{
		"t_" + "subject" + "_symbols",
		"t_" + "dataset" + "_subjects",
		"t_" + "dataset_subject_set_staging",
	}
	for _, forbidden := range append([]string{
		"t_" + "primary" + "_" + "store" + "_" + "nodes",
		"t_" + "primary" + "_" + "store" + "_" + "routes",
		"t_dataset_" + "topology" + "_locks",
		"c_" + "retention_window",
		"c_content_hash",
		"c_required",
		"ALTER TABLE",
		"t_subject_symbols",
		"t_dataset_subjects",
		"t_dataset_subject_set_staging",
		"c_primary_dataset_id",
		"c_dataset_ids_json",
		"c_active_slot",
		"c_desired_view_revision",
		"t_view_index_builds",
		"t_view_rebuild_logs",
		"t_data_nodes",
		"t_view_period_dataset_states",
		"t_view_sync_points",
		"t_view_columns",
		"t_views",
		"t_fields",
		"t_field_groups",
		"c_origin_type",
		"c_origin_id",
		"c_active_index_id",
		"c_view_revision",
		"c_active_columns_json",
		"c_active_view_schema_hash",
		"c_indexed_from",
		"c_indexed_to",
		"t_storage_devices",
		"c_attrs_json",
		"'building'",
		"'archived'",
		"DATETIME",
		"CURRENT_TIMESTAMP",
	}, removedTables...) {
		if strings.Contains(text, forbidden) {
			t.Errorf("metadata schema contains removed schema element %q", forbidden)
		}
	}
}

func TestMetadataSchemaDDLExecutes(t *testing.T) {
	schema, err := os.ReadFile("metadata.sql")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "metadata.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, string(schema)); err != nil {
		t.Fatalf("execute metadata schema: %v", err)
	}
	var foreignKeysEnabled int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeysEnabled); err != nil {
		t.Fatal(err)
	}
	if foreignKeysEnabled != 1 {
		t.Fatal("metadata schema did not enable foreign keys")
	}

	var tables int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name LIKE 't\_%' ESCAPE '\'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 9 {
		t.Fatalf("metadata tables = %d, want 9", tables)
	}
	for _, table := range []string{
		"t_" + "primary" + "_" + "store" + "_" + "nodes",
		"t_" + "primary" + "_" + "store" + "_" + "routes",
		"t_dataset_" + "topology" + "_locks",
		"t_data_nodes",
		"t_storage_devices",
		"t_view_columns",
		"t_views",
		"t_fields",
		"t_field_groups",
	} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("removed table %q still exists", table)
		}
	}

	datasetColumns := pragmaTableInfo(t, db, "t_datasets")
	for _, want := range []struct {
		name     string
		typeName string
	}{
		{name: "c_freq", typeName: "TEXT"},
		{name: "c_revision", typeName: "INTEGER"},
		{name: "c_status", typeName: "TEXT"},
		{name: "c_ctime", typeName: "INTEGER"},
		{name: "c_mtime", typeName: "INTEGER"},
	} {
		column := requireColumn(t, datasetColumns, want.name, want.typeName)
		if column.notNull != 1 {
			t.Errorf("t_datasets.%s notnull = %d, want 1", want.name, column.notNull)
		}
	}
	assertColumnDefault(t, datasetColumns, "c_revision", "1")
	assertColumnDefault(t, datasetColumns, "c_status", "'active'")

	subjectTagColumns := pragmaTableInfo(t, db, "t_subject_tags")
	for _, col := range []string{"c_inactive_at", "c_ctime", "c_mtime"} {
		column := requireColumn(t, subjectTagColumns, col, "INTEGER")
		if column.notNull != 1 {
			t.Errorf("t_subject_tags.%s notnull = %d, want 1", col, column.notNull)
		}
	}
	assertColumnDefault(t, subjectTagColumns, "c_inactive_at", "0")

	tagHistoryColumns := pragmaTableInfo(t, db, "t_subject_tag_history")
	for _, col := range []string{"c_effective_at", "c_ctime"} {
		column := requireColumn(t, tagHistoryColumns, col, "INTEGER")
		if column.notNull != 1 {
			t.Errorf("t_subject_tag_history.%s notnull = %d, want 1", col, column.notNull)
		}
	}
	assertColumnDefault(t, tagHistoryColumns, "c_subject_id", "''")
	assertColumnDefault(t, tagHistoryColumns, "c_trading_status", "''")
	assertColumnDefault(t, tagHistoryColumns, "c_source", "'live_trigger'")
	assertColumnDefault(t, tagHistoryColumns, "c_evidence_hash", "''")

	if _, err := db.ExecContext(ctx, `
		INSERT INTO t_spaces (c_space_id, c_name) VALUES ('space', 'Space');
		INSERT INTO t_data_sources (c_space_id, c_data_source_id, c_name)
		VALUES ('space', 'source', 'Source');
		INSERT INTO t_datasets (c_space_id, c_dataset_id, c_data_source_id, c_name, c_data_kind)
		VALUES ('space', 'dataset', 'source', 'Dataset', 'record');
	`); err != nil {
		t.Fatalf("insert dataset: %v", err)
	}

	const minUnixMilli int64 = 1_000_000_000_000
	var ctime, mtime int64
	if err := db.QueryRowContext(ctx, `SELECT c_ctime, c_mtime FROM t_datasets WHERE c_space_id = 'space' AND c_dataset_id = 'dataset'`).Scan(&ctime, &mtime); err != nil {
		t.Fatalf("select dataset timestamps: %v", err)
	}
	if ctime < minUnixMilli || mtime < minUnixMilli {
		t.Fatalf("dataset default timestamps = %d/%d, want >= %d", ctime, mtime, minUnixMilli)
	}
	if _, err := db.ExecContext(ctx, `UPDATE t_datasets SET c_mtime = 1700000000000 WHERE c_space_id = 'space' AND c_dataset_id = 'dataset'`); err != nil {
		t.Fatalf("seed old mtime: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE t_datasets SET c_name = 'Dataset2' WHERE c_space_id = 'space' AND c_dataset_id = 'dataset'`); err != nil {
		t.Fatalf("trigger mtime update: %v", err)
	}
	var updatedMtime int64
	if err := db.QueryRowContext(ctx, `SELECT c_mtime FROM t_datasets WHERE c_space_id = 'space' AND c_dataset_id = 'dataset'`).Scan(&updatedMtime); err != nil {
		t.Fatalf("select updated mtime: %v", err)
	}
	if updatedMtime < minUnixMilli || updatedMtime <= 1700000000000 {
		t.Fatalf("dataset trigger mtime = %d, want > 1700000000000", updatedMtime)
	}
}

type metadataColumn struct {
	typeName     string
	notNull      int
	defaultValue sql.NullString
}

func pragmaTableInfo(t *testing.T, db *sql.DB, table string) map[string]metadataColumn {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info('` + table + `')`)
	if err != nil {
		t.Fatal(err)
	}
	columns := make(map[string]metadataColumn)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		columns[name] = metadataColumn{typeName: columnType, notNull: notNull, defaultValue: defaultValue}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	return columns
}

func requireColumn(t *testing.T, columns map[string]metadataColumn, name, typeName string) metadataColumn {
	t.Helper()
	column, ok := columns[name]
	if !ok {
		t.Fatalf("missing column %q", name)
	}
	if typeName != "" && column.typeName != typeName {
		t.Fatalf("column %s type = %q, want %q", name, column.typeName, typeName)
	}
	return column
}

func assertColumnDefault(t *testing.T, columns map[string]metadataColumn, name, want string) {
	t.Helper()
	column := requireColumn(t, columns, name, "")
	if !column.defaultValue.Valid || column.defaultValue.String != want {
		t.Errorf("column %s default = %q (valid=%t), want %q", name, column.defaultValue.String, column.defaultValue.Valid, want)
	}
}
