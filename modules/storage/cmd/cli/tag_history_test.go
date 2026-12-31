package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	coremetadata "github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	metasqlite "github.com/mooyang-code/moox/modules/storage/internal/service/metadata/sqlite"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	storageschema "github.com/mooyang-code/moox/modules/storage/schema"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

func writeTestStorageConf(t *testing.T, root string) string {
	t.Helper()
	confPath := filepath.Join(root, "storage.yaml")
	body := "storage:\n  root: " + root + "\n"
	if err := os.WriteFile(confPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return confPath
}

func legacyMetadataSQL(t *testing.T) string {
	t.Helper()
	full := storageschema.AllSQL()
	startIdx := strings.Index(full, "-- 标签成员历史事件：")
	endIdx := strings.Index(full, "-- ************ Dataset 与 DatasetColumn ************")
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatal("failed to construct legacy metadata SQL")
	}
	return full[:startIdx] + full[endIdx:]
}

func TestStorageCLIMigrateAndTagHistoryRoundTrip(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	confPath := writeTestStorageConf(t, root)
	dbPath := filepath.Join(root, "metadata", "storage_metadata.db")

	prevCheck := isStorageUnitActive
	isStorageUnitActive = func(context.Context, string) bool { return false }
	t.Cleanup(func() { isStorageUnitActive = prevCheck })

	// 1. 建立旧版 8 表库与旧 data-format。
	legacySQL := legacyMetadataSQL(t)
	legacyDB, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.ApplySchemaSQL(ctx, legacyDB, "storage-primary", legacySQL); err != nil {
		t.Fatal(err)
	}
	_, err = legacyDB.ExecContext(ctx, `
		INSERT INTO t_spaces (c_space_id, c_name) VALUES ('crypto', 'Crypto');
		INSERT INTO t_subjects (c_space_id, c_subject_id, c_name) VALUES ('crypto', 'BTCUSDT', 'BTC');
		INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode) VALUES ('crypto', 'pool', 'Pool', 'manual');
		INSERT INTO t_subject_tags (c_space_id, c_tag_id, c_subject_id, c_status, c_trading_status) VALUES ('crypto', 'pool', 'BTCUSDT', 'active', 'trading');
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatal(err)
	}
	expectedRec, err := metasqlite.ExpectedPrimaryFormat()
	if err != nil {
		t.Fatal(err)
	}
	legacyHash, err := sqlitedb.SchemaHash(legacySQL)
	if err != nil {
		t.Fatal(err)
	}
	legacyRec, err := dataformat.Build("storage-primary", map[string]string{
		dataformat.PartSQLiteSchema:        legacyHash,
		dataformat.PartStoragePebbleLayout: expectedRec.Parts[dataformat.PartStoragePebbleLayout],
		dataformat.PartEvents:              expectedRec.Parts[dataformat.PartEvents],
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dataformat.WriteDir(root, legacyRec); err != nil {
		t.Fatal(err)
	}

	// 2. 默认不带 --yes 时只读预览。
	var out, errOut bytes.Buffer
	if err := runCommand([]string{"migrate-metadata", "--storage-conf", confPath}, &out, &errOut); err != nil {
		t.Fatalf("migrate-metadata dry-run: %v", err)
	}
	var dryResp struct {
		Status  string                              `json:"status"`
		Summary coremetadata.MigrateMetadataSummary `json:"summary"`
	}
	if err := json.Unmarshal(out.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode dry-run output: %v (%s)", err, out.String())
	}
	if dryResp.Status != "dry_run" || !dryResp.Summary.SchemaChanged || dryResp.Summary.AnchorsAdded != 1 || dryResp.Summary.MemberBaselinesAdded != 1 {
		t.Fatalf("unexpected dry-run response: %+v", dryResp)
	}

	// 3. --yes --dry-run 互斥；服务仍在运行时拒绝迁移。
	if err := runCommand([]string{"migrate-metadata", "--storage-conf", confPath, "--yes", "--dry-run"}, &out, &errOut); err == nil {
		t.Fatal("expected error when both --yes and --dry-run are provided")
	}
	isStorageUnitActive = func(_ context.Context, unit string) bool { return unit == storagePrimaryUnit }
	if err := runCommand([]string{"migrate-metadata", "--storage-conf", confPath, "--yes"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), storagePrimaryUnit) {
		t.Fatalf("expected active service refusal, got: %v", err)
	}
	isStorageUnitActive = func(context.Context, string) bool { return false }

	// 4. --yes 正式迁移。
	out.Reset()
	if err := runCommand([]string{"migrate-metadata", "--storage-conf", confPath, "--yes"}, &out, &errOut); err != nil {
		t.Fatalf("migrate-metadata --yes: %v", err)
	}
	if err := metasqlite.RecordPrimaryFormat(root, true); err != nil {
		t.Fatalf("RecordPrimaryFormat after CLI migrate: %v", err)
	}

	// 5. derive-tag-history 预览与写入。
	listingPath := filepath.Join(t.TempDir(), "binance_swap.csv")
	if err := os.WriteFile(listingPath, []byte("subject_id,listed_at,delisted_at\nBTCUSDT,2020-01-01T00:00:00Z,\nLUNAUSDT,2021-01-01T00:00:00Z,2022-05-13T00:00:00Z\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runCommand([]string{"derive-tag-history", "--storage-conf", confPath, "--space-id", "crypto", "--tag-id", "binance_swap", "--input", listingPath}, &out, &errOut); err != nil {
		t.Fatalf("derive-tag-history dry-run: %v", err)
	}
	if !strings.Contains(out.String(), `"status":"dry_run"`) {
		t.Fatalf("expected dry_run status, got: %s", out.String())
	}
	out.Reset()
	if err := runCommand([]string{"derive-tag-history", "--storage-conf", confPath, "--space-id", "crypto", "--tag-id", "binance_swap", "--input", listingPath, "--yes"}, &out, &errOut); err != nil {
		t.Fatalf("derive-tag-history --yes: %v", err)
	}

	// 6. export-tag-history（stdout 流、时间过滤、--output 文件）-> 清空重装 -> import-tag-history -> 再导出逐字节一致。
	out.Reset()
	if err := runCommand([]string{"export-tag-history", "--storage-conf", confPath, "--space-id", "crypto", "--tag-id", "binance_swap", "--from", "2020-01-01", "--to", "2021-12-31", "--output", "-"}, &out, &errOut); err != nil {
		t.Fatalf("export-tag-history stdout with range: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("range filtered export lines = %d, want 3 (anchor+BTC+LUNA listed): %s", len(lines), out.String())
	}

	exportFile := filepath.Join(t.TempDir(), "backup.jsonl")
	out.Reset()
	if err := runCommand([]string{"export-tag-history", "--storage-conf", confPath, "--output", exportFile}, &out, &errOut); err != nil {
		t.Fatalf("export-tag-history: %v", err)
	}
	exportedBytes, err := os.ReadFile(exportFile)
	if err != nil {
		t.Fatal(err)
	}

	freshRoot := t.TempDir()
	freshConf := writeTestStorageConf(t, freshRoot)
	out.Reset()
	if err := runCommand([]string{"init", "--storage-conf", freshConf}, &out, &errOut); err != nil {
		t.Fatalf("init fresh db: %v", err)
	}
	freshStore, err := metasqlite.Open(ctx, metasqlite.Options{Path: filepath.Join(freshRoot, "metadata", "storage_metadata.db")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := freshStore.CreateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "Crypto"}); err != nil {
		t.Fatal(err)
	}
	if err := freshStore.Close(); err != nil {
		t.Fatal(err)
	}

	// import-tag-history 默认 dry-run 不写入。
	out.Reset()
	if err := runCommand([]string{"import-tag-history", "--storage-conf", freshConf, "--input", exportFile}, &out, &errOut); err != nil {
		t.Fatalf("import-tag-history dry-run: %v", err)
	}
	if !strings.Contains(out.String(), `"status":"dry_run"`) {
		t.Fatalf("expected dry_run status: %s", out.String())
	}
	out.Reset()
	if err := runCommand([]string{"import-tag-history", "--storage-conf", freshConf, "--input", exportFile, "--yes"}, &out, &errOut); err != nil {
		t.Fatalf("import-tag-history --yes: %v", err)
	}
	reexportFile := filepath.Join(t.TempDir(), "reexport.jsonl")
	out.Reset()
	if err := runCommand([]string{"export-tag-history", "--storage-conf", freshConf, "--output", reexportFile}, &out, &errOut); err != nil {
		t.Fatalf("re-export-tag-history: %v", err)
	}
	reexportedBytes, err := os.ReadFile(reexportFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(exportedBytes, reexportedBytes) {
		t.Fatalf("CLI export/import round-trip mismatch:\nwant:\n%s\ngot:\n%s", string(exportedBytes), string(reexportedBytes))
	}
}

func TestStorageCLIMissingDBDoesNotCreateEmptyFile(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "nonexistent-root")
	if err := os.MkdirAll(missingRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	confPath := writeTestStorageConf(t, missingRoot)
	dbPath := filepath.Join(missingRoot, "metadata", "storage_metadata.db")

	var out, errOut bytes.Buffer
	for _, argv := range [][]string{
		{"migrate-metadata", "--storage-conf", confPath},
		{"export-tag-history", "--storage-conf", confPath},
	} {
		if err := runCommand(argv, &out, &errOut); err == nil {
			t.Fatalf("%v: expected missing db error", argv)
		}
		if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
			t.Fatalf("%v: unexpectedly created db file %s", argv, dbPath)
		}
	}
}

func TestIsSystemdUnitStoppedState(t *testing.T) {
	for _, stopped := range []string{"inactive\n", "failed", "unknown "} {
		if !isSystemdUnitStoppedState(stopped) {
			t.Fatalf("expected %q to be treated as stopped", stopped)
		}
	}
	for _, busy := range []string{"active\n", "activating", "deactivating", "reloading", "", "Failed to connect to bus"} {
		if isSystemdUnitStoppedState(busy) {
			t.Fatalf("expected %q to block migration", busy)
		}
	}
}
