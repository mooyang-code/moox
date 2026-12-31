package sqlite

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coremetadata "github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	storageschema "github.com/mooyang-code/moox/modules/storage/schema"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

func TestTagHistoryTriggersCoverAllWritesAndDeletions(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)

	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "Crypto"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "keep", Name: "Keep"}); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"BTCUSDT", "ETHUSDT", "LUNAUSDT"} {
		if _, err := store.UpsertSubject(ctx, &pb.Subject{SpaceId: "crypto", SubjectId: sub, Name: sub}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpsertSubject(ctx, &pb.Subject{SpaceId: "keep", SubjectId: "BTCUSDT", Name: "BTCUSDT"}); err != nil {
		t.Fatal(err)
	}

	// 新建手动标签与自动标签：各自动写 1 条标签级 anchor。
	if _, err := store.CreateTag(ctx, &pb.Tag{SpaceId: "crypto", TagId: "manual_pool", TagName: "ManualPool", Mode: coremetadata.TagModeManual}); err != nil {
		t.Fatal(err)
	}
	// UpsertTag 更新已有标签不能重复写 anchor。
	if _, err := store.UpsertTag(ctx, &pb.Tag{SpaceId: "crypto", TagId: "manual_pool", TagName: "ManualPoolV2", Mode: coremetadata.TagModeManual}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTag(ctx, &pb.Tag{SpaceId: "crypto", TagId: "binance_swap", TagName: "BinanceSwap", Mode: coremetadata.TagModeAuto}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTag(ctx, &pb.Tag{SpaceId: "keep", TagId: "keep_tag", TagName: "KeepTag", Mode: coremetadata.TagModeManual}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddTagMembers(ctx, "keep", "keep_tag", []string{"BTCUSDT"}); err != nil {
		t.Fatal(err)
	}

	// 1. AddTagMembers -> active/trading
	if _, err := store.AddTagMembers(ctx, "crypto", "manual_pool", []string{"BTCUSDT", "ETHUSDT"}); err != nil {
		t.Fatal(err)
	}
	// 2. SetTagMemberTradingStatus -> active/suspended
	if _, _, err := store.SetTagMemberTradingStatus(ctx, "crypto", "manual_pool", []*pb.TagMemberTradingStatus{
		{SubjectId: "ETHUSDT", TradingStatus: coremetadata.TradingStatusSuspended},
	}); err != nil {
		t.Fatal(err)
	}
	// 3. SetTagMemberStatus -> inactive/suspended（同值重设不产生重复行）
	if _, err := store.SetTagMemberStatus(ctx, "crypto", "manual_pool", []string{"ETHUSDT"}, coremetadata.TagMemberInactive); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetTagMemberStatus(ctx, "crypto", "manual_pool", []string{"ETHUSDT"}, coremetadata.TagMemberInactive); err != nil {
		t.Fatal(err)
	}
	// 4. 修改 c_mtime（不改状态与交易状态）不应追加历史行。
	beforeNoOp, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "manual_pool"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE t_subject_tags SET c_mtime = c_mtime + 1000 WHERE c_space_id = 'crypto' AND c_tag_id = 'manual_pool' AND c_subject_id = 'BTCUSDT'`); err != nil {
		t.Fatal(err)
	}
	afterNoOp, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "manual_pool"})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterNoOp) != len(beforeNoOp) {
		t.Fatalf("updating c_mtime unexpectedly appended history rows: %d -> %d", len(beforeNoOp), len(afterNoOp))
	}

	// 5. RemoveTagMembers（物理 DELETE）-> removed/suspended
	if _, err := store.RemoveTagMembers(ctx, "crypto", "manual_pool", []string{"ETHUSDT"}); err != nil {
		t.Fatal(err)
	}

	// 6. ApplyTagSnapshot（新增、停用、重新激活）+ 删标的（保留历史 + 追加 removed）
	if _, err := store.ApplyTagSnapshot(ctx, "crypto", "binance_swap", []*pb.TagSnapshotItem{
		{SubjectId: "BTCUSDT", Name: "BTC"},
		{SubjectId: "LUNAUSDT", Name: "LUNA"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyTagSnapshot(ctx, "crypto", "binance_swap", []*pb.TagSnapshotItem{
		{SubjectId: "BTCUSDT", Name: "BTC"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyTagSnapshot(ctx, "crypto", "binance_swap", []*pb.TagSnapshotItem{
		{SubjectId: "BTCUSDT", Name: "BTC"},
		{SubjectId: "LUNAUSDT", Name: "LUNA"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM t_subjects WHERE c_space_id = 'crypto' AND c_subject_id = 'LUNAUSDT'`); err != nil {
		t.Fatalf("delete subject LUNAUSDT: %v", err)
	}

	// 7. 删除标签 manual_pool：t_subject_tags 级联删除触发 BTCUSDT removed，且 manual_pool 的全部历史仍完整保留。
	if err := store.DeleteTag(ctx, "crypto", "manual_pool"); err != nil {
		t.Fatalf("DeleteTag manual_pool: %v", err)
	}

	manualEvents, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "manual_pool"})
	if err != nil {
		t.Fatal(err)
	}
	type wantEvent struct {
		subject       string
		eventType     string
		tradingStatus string
		source        string
	}
	wantManual := []wantEvent{
		{subject: "", eventType: coremetadata.TagHistoryEventAnchor, tradingStatus: "", source: coremetadata.TagHistorySourceBaseline},
		{subject: "BTCUSDT", eventType: coremetadata.TagHistoryEventActive, tradingStatus: coremetadata.TradingStatusTrading, source: coremetadata.TagHistorySourceLiveTrigger},
		{subject: "ETHUSDT", eventType: coremetadata.TagHistoryEventActive, tradingStatus: coremetadata.TradingStatusTrading, source: coremetadata.TagHistorySourceLiveTrigger},
		{subject: "ETHUSDT", eventType: coremetadata.TagHistoryEventActive, tradingStatus: coremetadata.TradingStatusSuspended, source: coremetadata.TagHistorySourceLiveTrigger},
		{subject: "ETHUSDT", eventType: coremetadata.TagHistoryEventInactive, tradingStatus: coremetadata.TradingStatusSuspended, source: coremetadata.TagHistorySourceLiveTrigger},
		{subject: "ETHUSDT", eventType: coremetadata.TagHistoryEventRemoved, tradingStatus: coremetadata.TradingStatusSuspended, source: coremetadata.TagHistorySourceLiveTrigger},
		{subject: "BTCUSDT", eventType: coremetadata.TagHistoryEventRemoved, tradingStatus: coremetadata.TradingStatusTrading, source: coremetadata.TagHistorySourceLiveTrigger},
	}
	if len(manualEvents) != len(wantManual) {
		t.Fatalf("manual_pool history count = %d, want %d: %+v", len(manualEvents), len(wantManual), manualEvents)
	}
	for i, w := range wantManual {
		got := manualEvents[i]
		if got.SubjectID != w.subject || got.EventType != w.eventType || got.TradingStatus != w.tradingStatus || got.Source != w.source {
			t.Fatalf("manual_pool[%d] = %+v, want %+v", i, got, w)
		}
		if got.EffectiveAt < minUnixMilli || got.CreatedAt < minUnixMilli {
			t.Fatalf("manual_pool[%d] timestamps not millis: effective=%d ctime=%d", i, got.EffectiveAt, got.CreatedAt)
		}
	}

	swapEvents, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "binance_swap"})
	if err != nil {
		t.Fatal(err)
	}
	var lunaActiveCount, lunaInactiveCount, lunaRemovedCount int
	for _, ev := range swapEvents {
		if ev.SubjectID != "LUNAUSDT" {
			continue
		}
		switch ev.EventType {
		case coremetadata.TagHistoryEventActive:
			lunaActiveCount++
		case coremetadata.TagHistoryEventInactive:
			lunaInactiveCount++
		case coremetadata.TagHistoryEventRemoved:
			lunaRemovedCount++
		}
	}
	if lunaActiveCount != 2 || lunaInactiveCount != 1 || lunaRemovedCount != 1 {
		t.Fatalf("LUNAUSDT event counts = active:%d inactive:%d removed:%d, want 2/1/1", lunaActiveCount, lunaInactiveCount, lunaRemovedCount)
	}

	// 8. 空间改名（ON UPDATE CASCADE）应级联更新 t_subject_tag_history.c_space_id。
	if _, err := store.db.ExecContext(ctx, `UPDATE t_spaces SET c_space_id = 'keep_renamed' WHERE c_space_id = 'keep'`); err != nil {
		t.Fatalf("rename space keep: %v", err)
	}
	renamedEvents, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "keep_renamed"})
	if err != nil || len(renamedEvents) != 2 {
		t.Fatalf("keep_renamed history = %d (err=%v), want 2", len(renamedEvents), err)
	}

	// 9. 删除空间 crypto：正常清理且不触发 FOREIGN KEY constraint failed，同时 keep_renamed 不受影响。
	if err := store.DeleteSpace(ctx, "crypto"); err != nil {
		t.Fatalf("DeleteSpace crypto: %v", err)
	}
	remainingCrypto, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto"})
	if err != nil || len(remainingCrypto) != 0 {
		t.Fatalf("crypto history retained %d rows after DeleteSpace (err=%v)", len(remainingCrypto), err)
	}
	stillKeep, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "keep_renamed"})
	if err != nil || len(stillKeep) != 2 {
		t.Fatalf("keep_renamed history count = %d, want 2 (err=%v)", len(stillKeep), err)
	}
}

// legacyMetadataSQLWithoutTagHistory 构造 M0 上线前的 8 表 schema，用于真实模拟现网升级。
func legacyMetadataSQLWithoutTagHistory(t *testing.T) string {
	t.Helper()
	full := storageschema.AllSQL()
	startMarker := "-- 标签成员历史事件："
	endMarker := "-- ************ Dataset 与 DatasetColumn ************"
	startIdx := strings.Index(full, startMarker)
	endIdx := strings.Index(full, endMarker)
	if startIdx < 0 || endIdx < 0 || endIdx <= startIdx {
		t.Fatalf("failed to locate t_subject_tag_history section: start=%d end=%d", startIdx, endIdx)
	}
	return full[:startIdx] + full[endIdx:]
}

func seedLegacyMetadataDB(t *testing.T, ctx context.Context, dbPath string) string {
	t.Helper()
	legacySQL := legacyMetadataSQLWithoutTagHistory(t)
	legacyDB, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlitedb.ApplySchemaSQL(ctx, legacyDB, "storage-primary", legacySQL); err != nil {
		t.Fatal(err)
	}
	_, err = legacyDB.ExecContext(ctx, `
		INSERT INTO t_spaces (c_space_id, c_name) VALUES ('crypto', 'Crypto');
		INSERT INTO t_subjects (c_space_id, c_subject_id, c_name) VALUES ('crypto', 'BTCUSDT', 'BTC'), ('crypto', 'LUNAUSDT', 'LUNA');
		INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode) VALUES
			('crypto', 'binance_swap', 'BinanceSwap', 'auto'),
			('crypto', 'empty_tag', 'EmptyTag', 'manual');
		INSERT INTO t_subject_tags (c_space_id, c_tag_id, c_subject_id, c_status, c_trading_status) VALUES
			('crypto', 'binance_swap', 'BTCUSDT', 'active', 'trading'),
			('crypto', 'binance_swap', 'LUNAUSDT', 'inactive', 'delisted');
	`)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatal(err)
	}
	return legacySQL
}

func writeLegacyPrimaryFormat(t *testing.T, dir, legacySQL string, overrideParts map[string]string) dataformat.Record {
	t.Helper()
	expectedRec, err := ExpectedPrimaryFormat()
	if err != nil {
		t.Fatal(err)
	}
	legacySchemaHash, err := sqlitedb.SchemaHash(legacySQL)
	if err != nil {
		t.Fatal(err)
	}
	parts := map[string]string{
		dataformat.PartSQLiteSchema:        legacySchemaHash,
		dataformat.PartStoragePebbleLayout: expectedRec.Parts[dataformat.PartStoragePebbleLayout],
		dataformat.PartEvents:              expectedRec.Parts[dataformat.PartEvents],
	}
	for k, v := range overrideParts {
		parts[k] = v
	}
	rec, err := dataformat.Build("storage-primary", parts)
	if err != nil {
		t.Fatal(err)
	}
	if err := dataformat.WriteDir(dir, rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestMigrateMetadataFromLegacySchemaAndIdempotency(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "metadata", "storage_metadata.db")
	legacySQL := seedLegacyMetadataDB(t, ctx, dbPath)
	legacyRec := writeLegacyPrimaryFormat(t, dir, legacySQL, nil)

	// 1. 只读 DryRun：报告待变数量，不改动库与 data-format。
	roStore, err := Open(ctx, Options{Path: dbPath, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	drySummary, err := roStore.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{
		StorageRoot: dir,
		DryRun:      true,
	})
	_ = roStore.Close()
	if err != nil {
		t.Fatalf("MigrateMetadata read-only dry-run: %v", err)
	}
	if !drySummary.SchemaChanged || !drySummary.FormatUpdated || drySummary.AlreadyUpToDate {
		t.Fatalf("unexpected dry-run flags: %+v", drySummary)
	}
	if drySummary.AnchorsAdded != 2 || drySummary.MemberBaselinesAdded != 2 {
		t.Fatalf("dry-run counts = anchors:%d members:%d, want 2/2", drySummary.AnchorsAdded, drySummary.MemberBaselinesAdded)
	}
	recAfterDry, err := dataformat.ReadFile(filepath.Join(dir, dataformat.FileName))
	if err != nil || recAfterDry.Format != legacyRec.Format {
		t.Fatalf("dry-run should not change data-format: got=%q want=%q err=%v", recAfterDry.Format, legacyRec.Format, err)
	}

	// 2. 正式迁移（单事务建表 + 补写基线 + 校验 + 刷新 data-format）。
	store, err := Open(ctx, Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	fixedNow := time.Date(2026, time.December, 31, 9, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return fixedNow }

	realSummary, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{
		StorageRoot: dir,
		DryRun:      false,
	})
	if err != nil {
		t.Fatalf("MigrateMetadata: %v", err)
	}
	if !realSummary.SchemaChanged || !realSummary.FormatUpdated || realSummary.AnchorsAdded != 2 || realSummary.MemberBaselinesAdded != 2 {
		t.Fatalf("unexpected migrate summary: %+v", realSummary)
	}
	if err := store.ValidateSchema(ctx); err != nil {
		t.Fatalf("ValidateSchema after migration: %v", err)
	}
	if err := RecordPrimaryFormat(dir, true); err != nil {
		t.Fatalf("RecordPrimaryFormat after migration: %v", err)
	}

	emptyEvents, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "empty_tag"})
	if err != nil || len(emptyEvents) != 1 || emptyEvents[0].EventType != coremetadata.TagHistoryEventAnchor || emptyEvents[0].EffectiveAt != fixedNow.UnixMilli() {
		t.Fatalf("empty_tag baseline = %+v (err=%v)", emptyEvents, err)
	}
	swapEvents, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "binance_swap"})
	if err != nil || len(swapEvents) != 3 {
		t.Fatalf("binance_swap baseline count = %d, want 3 (err=%v)", len(swapEvents), err)
	}

	// 3. 重复执行迁移必须幂等。
	secondSummary, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{
		StorageRoot: dir,
		DryRun:      false,
	})
	if err != nil {
		t.Fatalf("second MigrateMetadata: %v", err)
	}
	if !secondSummary.AlreadyUpToDate || secondSummary.SchemaChanged || secondSummary.FormatUpdated || secondSummary.AnchorsAdded != 0 || secondSummary.MemberBaselinesAdded != 0 {
		t.Fatalf("second MigrateMetadata not idempotent: %+v", secondSummary)
	}
}

func TestMigrateMetadataSafetyGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects missing data-format", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "metadata", "storage_metadata.db")
		seedLegacyMetadataDB(t, ctx, dbPath)

		store, err := Open(ctx, Options{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		_, err = store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{StorageRoot: dir})
		if !errors.Is(err, dataformat.ErrIncompatibleFormat) {
			t.Fatalf("err = %v, want ErrIncompatibleFormat", err)
		}
		if hasHist, _ := tableExists(ctx, store.db, "t_subject_tag_history"); hasHist {
			t.Fatal("missing data-format must not modify db")
		}
	})

	t.Run("rejects corrupt data-format", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "metadata", "storage_metadata.db")
		seedLegacyMetadataDB(t, ctx, dbPath)
		if err := os.WriteFile(filepath.Join(dir, dataformat.FileName), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		store, err := Open(ctx, Options{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		if _, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{StorageRoot: dir}); !errors.Is(err, dataformat.ErrIncompatibleFormat) {
			t.Fatalf("err = %v, want ErrIncompatibleFormat", err)
		}
	})

	t.Run("rejects mismatched pebble layout in data-format", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "metadata", "storage_metadata.db")
		legacySQL := seedLegacyMetadataDB(t, ctx, dbPath)
		writeLegacyPrimaryFormat(t, dir, legacySQL, map[string]string{
			dataformat.PartStoragePebbleLayout: "999",
		})
		store, err := Open(ctx, Options{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		if _, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{StorageRoot: dir}); !errors.Is(err, dataformat.ErrIncompatibleFormat) || !strings.Contains(err.Error(), dataformat.PartStoragePebbleLayout) {
			t.Fatalf("err = %v, want ErrIncompatibleFormat mentioning %s", err, dataformat.PartStoragePebbleLayout)
		}
	})

	t.Run("rejects mismatched events digest in data-format", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "metadata", "storage_metadata.db")
		legacySQL := seedLegacyMetadataDB(t, ctx, dbPath)
		writeLegacyPrimaryFormat(t, dir, legacySQL, map[string]string{
			dataformat.PartEvents: "sha256:stale",
		})
		store, err := Open(ctx, Options{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		if _, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{StorageRoot: dir}); !errors.Is(err, dataformat.ErrIncompatibleFormat) || !strings.Contains(err.Error(), dataformat.PartEvents) {
			t.Fatalf("err = %v, want ErrIncompatibleFormat mentioning %s", err, dataformat.PartEvents)
		}
	})

	t.Run("rejects incompatible pebble directory layout", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "metadata", "storage_metadata.db")
		legacySQL := seedLegacyMetadataDB(t, ctx, dbPath)
		writeLegacyPrimaryFormat(t, dir, legacySQL, nil)

		pebbleDir := filepath.Join(dir, "pebble", "storage-primary")
		if err := os.MkdirAll(pebbleDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pebbleDir, "CURRENT"), []byte("MANIFEST-000001\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pebbleDir, "storage_layout_version"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		store, err := Open(ctx, Options{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		if _, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{StorageRoot: dir, PebbleDir: pebbleDir}); !errors.Is(err, dataformat.ErrIncompatibleFormat) {
			t.Fatalf("err = %v, want ErrIncompatibleFormat", err)
		}
	})

	t.Run("rejects empty uninitialized db", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "metadata", "storage_metadata.db")
		db, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Close()

		store, err := Open(ctx, Options{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		if _, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{}); !errors.Is(err, sqlitedb.ErrIncompatibleSchema) {
			t.Fatalf("err = %v, want ErrIncompatibleSchema", err)
		}
	})

	t.Run("rejects unknown table", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "metadata", "storage_metadata.db")
		legacySQL := seedLegacyMetadataDB(t, ctx, dbPath)
		writeLegacyPrimaryFormat(t, dir, legacySQL, nil)

		store, err := Open(ctx, Options{Path: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if _, err := store.db.ExecContext(ctx, `CREATE TABLE t_unknown_legacy (c_id INTEGER PRIMARY KEY);`); err != nil {
			t.Fatal(err)
		}

		if _, err := store.MigrateMetadata(ctx, coremetadata.MigrateMetadataOptions{StorageRoot: dir}); !errors.Is(err, sqlitedb.ErrIncompatibleSchema) {
			t.Fatalf("err = %v, want ErrIncompatibleSchema", err)
		}
	})
}

func TestExportAndImportTagHistoryRoundTripAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	srcStore := openTestStore(t, ctx)

	if _, err := srcStore.CreateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "Crypto"}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcStore.UpsertSubject(ctx, &pb.Subject{SpaceId: "crypto", SubjectId: "BTCUSDT", Name: "BTC"}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcStore.CreateTag(ctx, &pb.Tag{SpaceId: "crypto", TagId: "pool", TagName: "Pool", Mode: coremetadata.TagModeManual}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcStore.AddTagMembers(ctx, "crypto", "pool", []string{"BTCUSDT"}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcStore.SetTagMemberStatus(ctx, "crypto", "pool", []string{"BTCUSDT"}, coremetadata.TagMemberInactive); err != nil {
		t.Fatal(err)
	}

	var exported bytes.Buffer
	count, err := srcStore.ExportTagHistoryJSONL(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto"}, &exported)
	if err != nil || count != 3 {
		t.Fatalf("ExportTagHistoryJSONL count=%d err=%v", count, err)
	}

	// 1. 干净库回灌并逐字节验证往返一致 + 幂等去重。
	dstStore := openTestStore(t, ctx)
	if _, err := dstStore.CreateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "Crypto"}); err != nil {
		t.Fatal(err)
	}
	impSummary, err := dstStore.ImportTagHistoryJSONL(ctx, bytes.NewReader(exported.Bytes()), coremetadata.TagHistoryImportOptions{})
	if err != nil || impSummary.InsertedRows != 3 || impSummary.SkippedDuplicates != 0 {
		t.Fatalf("import summary = %+v (err=%v)", impSummary, err)
	}
	dupSummary, err := dstStore.ImportTagHistoryJSONL(ctx, bytes.NewReader(exported.Bytes()), coremetadata.TagHistoryImportOptions{})
	if err != nil || dupSummary.InsertedRows != 0 || dupSummary.SkippedDuplicates != 3 {
		t.Fatalf("second import summary = %+v (err=%v)", dupSummary, err)
	}
	var reexported bytes.Buffer
	if _, err := dstStore.ExportTagHistoryJSONL(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto"}, &reexported); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(exported.Bytes(), reexported.Bytes()) {
		t.Fatalf("round-trip mismatch:\nwant:\n%s\ngot:\n%s", exported.String(), reexported.String())
	}

	// 2. 模拟真实清空重装后目标库已新建标签（已有新 baseline anchor），再回灌旧历史：两段基线共存不冲突。
	reinstalled := openTestStore(t, ctx)
	if _, err := reinstalled.CreateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "Crypto"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reinstalled.CreateTag(ctx, &pb.Tag{SpaceId: "crypto", TagId: "pool", TagName: "Pool", Mode: coremetadata.TagModeManual}); err != nil {
		t.Fatal(err)
	}
	// 将新库自动生成的 baseline anchor 时间向后调 10 秒模拟重装发生在旧历史之后。
	if _, err := reinstalled.db.ExecContext(ctx, `UPDATE t_subject_tag_history SET c_effective_at = c_effective_at + 10000 WHERE c_event_type = 'anchor'`); err != nil {
		t.Fatal(err)
	}
	if _, err := reinstalled.ImportTagHistoryJSONL(ctx, bytes.NewReader(exported.Bytes()), coremetadata.TagHistoryImportOptions{}); err != nil {
		t.Fatalf("import into reinstalled db with existing tag: %v", err)
	}
	merged, err := reinstalled.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "pool"})
	if err != nil || len(merged) != 4 {
		t.Fatalf("merged events = %d, want 4 (old anchor + 2 old member events + new baseline anchor): %+v (err=%v)", len(merged), merged, err)
	}
	if merged[0].EventType != coremetadata.TagHistoryEventAnchor || merged[3].EventType != coremetadata.TagHistoryEventAnchor || merged[3].EffectiveAt <= merged[0].EffectiveAt {
		t.Fatalf("expected old anchor first and newer reinstall baseline anchor last: %+v", merged)
	}

	// 3. 同一毫秒内重复状态切换（active -> inactive -> active）不能丢最后一条。
	sameMS := strings.Join([]string{
		`{"space_id":"crypto","tag_id":"flip","subject_id":"BTCUSDT","event_type":"active","trading_status":"trading","effective_at":1700000000000,"source":"import","evidence_hash":""}`,
		`{"space_id":"crypto","tag_id":"flip","subject_id":"BTCUSDT","event_type":"inactive","trading_status":"trading","effective_at":1700000000000,"source":"import","evidence_hash":""}`,
		`{"space_id":"crypto","tag_id":"flip","subject_id":"BTCUSDT","event_type":"active","trading_status":"trading","effective_at":1700000000000,"source":"import","evidence_hash":""}`,
	}, "\n") + "\n"
	flipRes, err := dstStore.ImportTagHistoryJSONL(ctx, strings.NewReader(sameMS), coremetadata.TagHistoryImportOptions{})
	if err != nil || flipRes.InsertedRows != 3 {
		t.Fatalf("same-ms flip import = %+v (err=%v), want 3 inserted", flipRes, err)
	}
	flipEvents, err := dstStore.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "flip"})
	if err != nil || len(flipEvents) != 3 || flipEvents[2].EventType != coremetadata.TagHistoryEventActive {
		t.Fatalf("same-ms flip lost final active event: %+v (err=%v)", flipEvents, err)
	}
	// 再次导入同一份 3 行文件必须全数去重（跳过 3 行）。
	flipDup, err := dstStore.ImportTagHistoryJSONL(ctx, strings.NewReader(sameMS), coremetadata.TagHistoryImportOptions{})
	if err != nil || flipDup.InsertedRows != 0 || flipDup.SkippedDuplicates != 3 {
		t.Fatalf("same-ms flip second import = %+v (err=%v), want 0/3", flipDup, err)
	}

	// 4. --replace 替换同标签既有 source='import' 行，不影响其他来源。
	revisedImport := `{"space_id":"crypto","tag_id":"flip","subject_id":"ETHUSDT","event_type":"active","trading_status":"trading","effective_at":1700000005000,"source":"import","evidence_hash":""}` + "\n"
	repRes, err := dstStore.ImportTagHistoryJSONL(ctx, strings.NewReader(revisedImport), coremetadata.TagHistoryImportOptions{Replace: true})
	if err != nil || repRes.ReplacedRows != 3 || repRes.InsertedRows != 1 {
		t.Fatalf("replace import = %+v (err=%v), want replaced=3 inserted=1", repRes, err)
	}
	afterRep, err := dstStore.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "flip"})
	if err != nil || len(afterRep) != 1 || afterRep[0].SubjectID != "ETHUSDT" {
		t.Fatalf("after replace events = %+v (err=%v)", afterRep, err)
	}

	// 5. 校验拒收：anchor 非空 subject、秒级时间戳、YYYYMMDD、未知字段、非法 evidence_hash、单行多 JSON。
	for _, tc := range []struct {
		name string
		line string
	}{
		{"anchor_with_subject", `{"space_id":"crypto","tag_id":"pool","subject_id":"BTCUSDT","event_type":"anchor","trading_status":"","effective_at":1700000000000,"source":"import","evidence_hash":""}`},
		{"seconds_timestamp", `{"space_id":"crypto","tag_id":"pool","subject_id":"BTCUSDT","event_type":"active","trading_status":"trading","effective_at":1609459200,"source":"import","evidence_hash":""}`},
		{"yyyymmdd_timestamp", `{"space_id":"crypto","tag_id":"pool","subject_id":"BTCUSDT","event_type":"active","trading_status":"trading","effective_at":20210101,"source":"import","evidence_hash":""}`},
		{"microseconds_timestamp", `{"space_id":"crypto","tag_id":"pool","subject_id":"BTCUSDT","event_type":"active","trading_status":"trading","effective_at":1609459200000000,"source":"import","evidence_hash":""}`},
		{"unknown_field", `{"space_id":"crypto","tag_id":"pool","subject_id":"BTCUSDT","event_type":"active","trading_status":"trading","effective_at":1700000000000,"source":"import","extra":1}`},
		{"bad_evidence_hash", `{"space_id":"crypto","tag_id":"pool","subject_id":"BTCUSDT","event_type":"active","trading_status":"trading","effective_at":1700000000000,"source":"import","evidence_hash":"md5:abc"}`},
		{"two_objects_one_line", `{"space_id":"crypto","tag_id":"pool","subject_id":"BTCUSDT","event_type":"active","trading_status":"trading","effective_at":1700000000000,"source":"import","evidence_hash":""}{"a":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := dstStore.ImportTagHistoryJSONL(ctx, strings.NewReader(tc.line+"\n"), coremetadata.TagHistoryImportOptions{}); err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
		})
	}
}

func TestDeriveTagHistoryRevisionAndCoverage(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ctx)

	if _, err := store.CreateSpace(ctx, &pb.Space{SpaceId: "crypto", Name: "Crypto"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubject(ctx, &pb.Subject{SpaceId: "crypto", SubjectId: "BTCUSDT", Name: "BTC"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertSubject(ctx, &pb.Subject{SpaceId: "crypto", SubjectId: "SOLUSDT", Name: "SOL"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTag(ctx, &pb.Tag{SpaceId: "crypto", TagId: "binance_swap", TagName: "BinanceSwap", Mode: coremetadata.TagModeAuto}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyTagSnapshot(ctx, "crypto", "binance_swap", []*pb.TagSnapshotItem{
		{SubjectId: "BTCUSDT", Name: "BTC"},
		{SubjectId: "SOLUSDT", Name: "SOL"},
	}); err != nil {
		t.Fatal(err)
	}
	revBefore, err := store.SubjectsRevision(ctx, "crypto")
	if err != nil {
		t.Fatal(err)
	}

	listingV1 := strings.Join([]string{
		"subject_id,listed_at,delisted_at",
		"BTCUSDT,2020-01-01T00:00:00Z,",
		"LUNAUSDT,2021-02-01T00:00:00Z,2022-05-13T00:00:00Z",
		"WRONGUSDT,2021-03-01T00:00:00Z,",
	}, "\n") + "\n"

	s1, err := store.DeriveTagHistoryFromListing(ctx, strings.NewReader(listingV1), coremetadata.TagHistoryDeriveOptions{
		SpaceID: "crypto",
		TagID:   "binance_swap",
	})
	if err != nil {
		t.Fatalf("derive v1: %v", err)
	}
	if s1.InsertedRows != 5 || s1.ReplacedRows != 0 || s1.TagExists == nil || !*s1.TagExists || s1.ActiveMembersNotInListing != 1 {
		t.Fatalf("derive v1 summary = %+v, want inserted=5 tagExists=true missingActive=1(SOLUSDT)", s1)
	}
	// 严禁改动线上 t_subjects / t_subject_tags 及修订号。
	revAfter, err := store.SubjectsRevision(ctx, "crypto")
	if err != nil || revAfter != revBefore {
		t.Fatalf("SubjectsRevision changed after derive: %d -> %d (err=%v)", revBefore, revAfter, err)
	}

	// 同清单重跑必须零替换、零插入。
	s1Dup, err := store.DeriveTagHistoryFromListing(ctx, strings.NewReader(listingV1), coremetadata.TagHistoryDeriveOptions{
		SpaceID: "crypto",
		TagID:   "binance_swap",
	})
	if err != nil || s1Dup.ReplacedRows != 0 || s1Dup.InsertedRows != 0 || s1Dup.SkippedDuplicates != 5 {
		t.Fatalf("derive v1 repeat = %+v (err=%v), want 0/0/5", s1Dup, err)
	}

	// 修订清单：修正 LUNA 下架日、移除误收的 WRONGUSDT、补上 SOLUSDT -> 自动替换旧 derived 行，同时保留 live_trigger/baseline 行。
	listingV2 := strings.Join([]string{
		"subject_id,listed_at,delisted_at",
		"BTCUSDT,2020-01-01T00:00:00Z,",
		"SOLUSDT,2020-09-14T00:00:00Z,",
		"LUNAUSDT,2021-02-01T00:00:00Z,2022-05-20T00:00:00Z",
	}, "\n") + "\n"
	s2, err := store.DeriveTagHistoryFromListing(ctx, strings.NewReader(listingV2), coremetadata.TagHistoryDeriveOptions{
		SpaceID: "crypto",
		TagID:   "binance_swap",
	})
	if err != nil {
		t.Fatalf("derive v2: %v", err)
	}
	if s2.ReplacedRows != 5 || s2.InsertedRows != 5 || s2.ActiveMembersNotInListing != 0 {
		t.Fatalf("derive v2 summary = %+v, want replaced=5 inserted=5 missingActive=0", s2)
	}

	allEvents, err := store.ListTagHistory(ctx, coremetadata.TagHistoryQuery{SpaceID: "crypto", TagID: "binance_swap"})
	if err != nil {
		t.Fatal(err)
	}
	var derivedCount, nonDerivedCount int
	for _, ev := range allEvents {
		if ev.SubjectID == "WRONGUSDT" {
			t.Fatalf("removed symbol WRONGUSDT still present after v2 revision: %+v", ev)
		}
		if ev.Source == coremetadata.TagHistorySourceDerived {
			derivedCount++
		} else {
			nonDerivedCount++
		}
	}
	if derivedCount != 5 || nonDerivedCount != 3 {
		t.Fatalf("after v2: derived=%d nonDerived=%d, want 5 and 3 (anchor+BTC+SOL)", derivedCount, nonDerivedCount)
	}

	// 校验非法 CSV：秒级时间戳、YYYYMMDD、重复列名、缺列、anchor 晚于最早 listed_at。
	for _, tc := range []struct {
		name     string
		csv      string
		anchorAt int64
	}{
		{"seconds_ts", "subject_id,listed_at,delisted_at\nBTC,1609459200,\n", 0},
		{"yyyymmdd_ts", "subject_id,listed_at,delisted_at\nBTC,20210101,\n", 0},
		{"dup_header", "subject_id,listed_at,listed_at\nBTC,2020-01-01,2020-01-02\n", 0},
		{"ragged_row", "subject_id,listed_at,delisted_at\nBTC,2020-01-01\n", 0},
		{"delist_before_list", "subject_id,listed_at,delisted_at\nBTC,2022-05-01,2022-01-01\n", 0},
		{"anchor_after_min_listed", "subject_id,listed_at,delisted_at\nBTC,2020-01-01T00:00:00Z,\n", time.Date(2020, 2, 1, 0, 0, 0, 0, time.UTC).UnixMilli()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.DeriveTagHistoryFromListing(ctx, strings.NewReader(tc.csv), coremetadata.TagHistoryDeriveOptions{
				SpaceID:    "crypto",
				TagID:      "binance_swap",
				AnchorAtMS: tc.anchorAt,
			}); err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
		})
	}
}
