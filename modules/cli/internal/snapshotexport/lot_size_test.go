package snapshotexport

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storageschema "github.com/mooyang-code/moox/modules/storage/schema"
	"github.com/mooyang-code/moox/packages/snapshot"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

func TestLoadLotSizesFileFormatsAndValidation(t *testing.T) {
	tmp := t.TempDir()

	// 1. 扁平 JSON
	flatJSON := filepath.Join(tmp, "flat.json")
	require.NoError(t, os.WriteFile(flatJSON, []byte(`{"00700.XHKG": 100, "00005.XHKG": 400}`), 0o644))
	lots, asOf, err := LoadLotSizesFile(flatJSON)
	require.NoError(t, err)
	require.Empty(t, asOf)
	require.Equal(t, map[string]int64{"00700.XHKG": 100, "00005.XHKG": 400}, lots)

	// 2. 带 as_of 的包装 JSON
	wrappedJSON := filepath.Join(tmp, "wrapped.json")
	require.NoError(t, os.WriteFile(wrappedJSON, []byte(`{"as_of":"2026-12-31","lot_sizes":{"00700.XHKG":100,"02800.XHKG":500}}`), 0o644))
	lots, asOf, err = LoadLotSizesFile(wrappedJSON)
	require.NoError(t, err)
	require.Equal(t, "2026-12-31", asOf)
	require.Equal(t, int64(500), lots["02800.XHKG"])

	// 3. CSV（含表头、注释、小写 subject_id 自动转大写与可选 as_of 列）
	csvPath := filepath.Join(tmp, "lots.csv")
	csvBody := "# 港股手数表\nsubject_id,lot_size,as_of\n00700.xhkg,100,2026-12-01\n01810.XHKG,200,2026-12-15\n"
	require.NoError(t, os.WriteFile(csvPath, []byte(csvBody), 0o644))
	lots, asOf, err = LoadLotSizesFile(csvPath)
	require.NoError(t, err)
	require.Equal(t, "2026-12-15", asOf)
	require.Equal(t, map[string]int64{"00700.XHKG": 100, "01810.XHKG": 200}, lots)

	// 4. 非法值拒绝：非正整数、小数、未知字段、大小写重复键、非法 as_of 日期格式
	for name, content := range map[string]string{
		"zero.json":       `{"00700.XHKG": 0}`,
		"neg.json":        `{"00700.XHKG": -100}`,
		"frac.json":       `{"00700.XHKG": 100.5}`,
		"unknown.json":    `{"lot_sizes":{"00700.XHKG":100},"extra":1}`,
		"bad_asof.json":   `{"as_of":"2026/12/31","lot_sizes":{"00700.XHKG":100}}`,
		"bad_row.csv":     "00700.XHKG,0\n",
		"dup_row.csv":     "00700.XHKG,100\n00700.xhkg,100\n",
		"bad_asof.csv":    "00700.XHKG,100,2026/1/5\n",
		"empty_table.csv": "subject_id,lot_size\n",
	} {
		p := filepath.Join(tmp, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
		_, _, err := LoadLotSizesFile(p)
		require.Error(t, err, "case %s should fail", name)
	}
}

func TestExportHKLotSizeUniverseAndManifestDeterminism(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// 构造两只港股的本地归档分区（00700.XHKG 来自 metadata，00005.XHKG 来自外部 --lot-sizes-file）
	dsDir := filepath.Join(tmp, "archive", "stockhk", "collect", "hk-kline-1d")
	require.NoError(t, os.MkdirAll(dsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
		"space_id": "stockhk",
		"dataset_id": "hk_kline_1d",
		"frequency": "1d",
		"dataset": {"alignment": "session", "attributes": {"market_type": "equity"}},
		"columns": [
			{"name": "data_time", "type": "timestamp"},
			{"name": "subject_id", "type": "string"},
			{"name": "series_tag", "type": "string"},
			{"name": "open", "type": "double"},
			{"name": "close", "type": "double"},
			{"name": "amount", "type": "double"}
		]
	}`), 0o644))
	writeGzipFile(t, filepath.Join(dsDir, "2026", "202601.csv.gz"),
		"data_time,subject_id,series_tag,open,close,amount\n"+
			"2026-01-05T00:00:00Z,00005.XHKG,,68.0,68.5,10000000\n"+
			"2026-01-05T00:00:00Z,00700.XHKG,,375.0,376.0,50000000\n")
	writeGzipFile(t, filepath.Join(dsDir, "2026", "202606.csv.gz"),
		"data_time,subject_id,series_tag,open,close,amount\n"+
			"2026-06-01T00:00:00Z,00005.XHKG,,70.0,70.5,12000000\n"+
			"2026-06-01T00:00:00Z,00700.XHKG,,380.0,382.0,60000000\n")

	// 使用真实 SQLite storage_metadata.db + Collector stockhk.Rules 真实产出的 attributes["market"]="XHKG"（非 "equity"），
	// 验证 P0-1 修复后不传外部手数表的标的（00700.XHKG）能端到端导出 LotSize=100 与 ListedAt=2020-01-01。
	dbPath := filepath.Join(tmp, "storage_metadata.db")
	db, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	require.NoError(t, err)
	require.NoError(t, sqlitedb.ApplySchemaSQL(ctx, db, "storage-primary", storageschema.AllSQL()))
	_, err = db.Exec(`INSERT INTO t_spaces (c_space_id, c_name, c_item_json) VALUES ('stockhk', '港股空间', '{"space_id":"stockhk","market":"hk"}')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_subjects (c_space_id, c_subject_id, c_name, c_status, c_item_json) VALUES
		('stockhk', '00700.XHKG', '腾讯控股', 'active', '{"subject_id":"00700.XHKG","attributes":{"subject_type":"stock","market":"XHKG","exchange":"XHKG","currency":"HKD","listed_at":"2020-01-01","lot_size":"100","lot_size_as_of":"2026-11-18"}}')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	lotFile := filepath.Join(tmp, "hk_lots.json")
	require.NoError(t, os.WriteFile(lotFile, []byte(`{"as_of":"2026-12-01","lot_sizes":{"00005.xhkg":400}}`), 0o644))

	tFinal := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	rDir1 := filepath.Join(tmp, "r1", "research")
	fDir1 := filepath.Join(tmp, "f1", "final")
	res1, err := Export(ctx, Options{
		SpaceID:       "stockhk",
		MooXTag:       "v1.3.0",
		MooXCommitSHA: "abc1234",
		DatasetDirs:   map[string]string{"hk_kline_1d": dsDir},
		MetadataDB:    dbPath,
		LotSizesFile:  lotFile,
		FinalFrom:     &tFinal,
		ResearchDir:   rDir1,
		FinalDir:      fDir1,
	})
	require.NoError(t, err)

	// 仅走真实 SQLite 元数据库（完全不传 --lot-sizes-file）验证 LotSizeSource == "storage_metadata"
	metaOnlyOut := filepath.Join(tmp, "meta_only_out")
	_, err = Export(ctx, Options{
		SpaceID:       "stockhk",
		MooXTag:       "v1.3.0",
		MooXCommitSHA: "abc1234",
		DatasetDirs:   map[string]string{"hk_kline_1d": dsDir},
		MetadataDB:    dbPath,
		OutputDir:     metaOnlyOut,
	})
	require.NoError(t, err)
	mMetaOnly, err := snapshot.ReadManifest(metaOnlyOut)
	require.NoError(t, err)
	require.Equal(t, "storage_metadata", mMetaOnly.LotSizeSource)
	require.Equal(t, "2026-11-18", mMetaOnly.LotSizeAsOf)
	uniMetaOnly, err := snapshot.ReadUniverse(filepath.Join(metaOnlyOut, snapshot.UniverseFileName))
	require.NoError(t, err)
	var u700 snapshot.UniverseRow
	for _, u := range uniMetaOnly {
		if u.SubjectID == "00700.XHKG" {
			u700 = u
		}
	}
	require.NotNil(t, u700.LotSize)
	require.Equal(t, int64(100), *u700.LotSize)
	require.NotNil(t, u700.ListedAt)
	require.Equal(t, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), *u700.ListedAt)

	// 重复导出验证 ContentSHA256 严格一致，并同时测试加密终审路径保留 LotSizeSource / LotSizeAsOf
	rDir2 := filepath.Join(tmp, "r2", "research")
	fDir2 := filepath.Join(tmp, "f2", "final")
	pass := []byte("correct-horse-battery-staple")
	res2, err := Export(ctx, Options{
		SpaceID:         "stockhk",
		MooXTag:         "v1.3.0",
		MooXCommitSHA:   "abc1234",
		DatasetDirs:     map[string]string{"hk_kline_1d": dsDir},
		MetadataDB:      dbPath,
		LotSizesFile:    lotFile,
		FinalFrom:       &tFinal,
		ResearchDir:     rDir2,
		FinalDir:        fDir2,
		FinalEncrypt:    true,
		FinalPassphrase: pass,
	})
	require.NoError(t, err)
	require.Equal(t, res1.Research.ContentSHA256, res2.Research.ContentSHA256)
	require.Equal(t, res1.Final.ContentSHA256, res2.Final.ContentSHA256)

	decDir := filepath.Join(tmp, "decrypted_final")
	_, err = snapshot.DecryptFinalDir(fDir2, pass, decDir)
	require.NoError(t, err)

	for _, dir := range []string{rDir1, fDir1, decDir} {
		m, err := snapshot.ReadManifest(dir)
		require.NoError(t, err)
		require.Equal(t, "storage_metadata+external_file", m.LotSizeSource)
		require.Equal(t, "2026-12-01", m.LotSizeAsOf)

		uni, err := snapshot.ReadUniverse(filepath.Join(dir, snapshot.UniverseFileName))
		require.NoError(t, err)
		require.Len(t, uni, 2)
		byID := map[string]*int64{}
		for _, u := range uni {
			byID[u.SubjectID] = u.LotSize
		}
		require.NotNil(t, byID["00005.XHKG"])
		require.Equal(t, int64(400), *byID["00005.XHKG"])
		require.NotNil(t, byID["00700.XHKG"])
		require.Equal(t, int64(100), *byID["00700.XHKG"])
	}
}
