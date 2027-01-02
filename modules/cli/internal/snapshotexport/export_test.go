package snapshotexport

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storageschema "github.com/mooyang-code/moox/modules/storage/schema"
	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/snapshot"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

func writeGzipFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	f, err := os.Create(path)
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	_, err = gz.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func snapshotDirHashes(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	out := map[string]string{}
	for _, e := range entries {
		require.False(t, e.IsDir(), "unexpected subdir %s", e.Name())
		out[e.Name()] = fileSHA256(t, filepath.Join(dir, e.Name()))
	}
	return out
}

func buildTestMetadataDB(t *testing.T, dbPath string, tStart, tOldDelist, tSusp, tFinal, tPost time.Time) {
	t.Helper()
	db, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, sqlitedb.ApplySchemaSQL(context.Background(), db, "storage-primary", storageschema.AllSQL()))

	_, err = db.Exec(`INSERT INTO t_spaces (c_space_id, c_name, c_item_json) VALUES ('crypto', '加密空间', '{"space_id":"crypto","market":"crypto"}')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_data_sources (c_space_id, c_data_source_id, c_name) VALUES ('crypto', 'binance', '币安')`)
	require.NoError(t, err)

	// 插入两个标签：binance_swap（有早于起点的 derived 锚点）与 manual_watch（锚点晚于起点）。
	_, err = db.Exec(`INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode, c_item_json) VALUES
		('crypto', 'binance_swap', '币安永续', 'auto', '{"attributes":{"market_type":"swap"}}'),
		('crypto', 'manual_watch', '手工观察', 'manual', '{"attributes":{"market_type":"swap"}}')`)
	require.NoError(t, err)

	// 清掉触发器默认写的当前时刻 anchor，按测试时间轴构造确定性 PIT 历史。
	_, err = db.Exec(`DELETE FROM t_subject_tag_history`)
	require.NoError(t, err)

	_, err = db.Exec(`INSERT INTO t_datasets (c_space_id, c_dataset_id, c_data_source_id, c_name, c_data_kind, c_freq, c_item_json, c_subject_tags_json) VALUES
		('crypto', 'kline_swap_1h', 'binance', '永续1h', 'time_series', '1h', '{"alignment":"epoch_utc","attributes":{"market_type":"swap"}}', '["binance_swap"]'),
		('crypto', 'kline_swap_1d', 'binance', '永续1d', 'time_series', '1d', '{"alignment":"epoch_utc","attributes":{"market_type":"swap"}}', '["binance_swap"]')`)
	require.NoError(t, err)

	_, err = db.Exec(`INSERT INTO t_dataset_columns (c_space_id, c_dataset_id, c_column_name, c_status, c_item_json) VALUES
		('crypto', 'kline_swap_1h', 'open', 'active', '{"value_type":"FIELD_VALUE_TYPE_DOUBLE"}'),
		('crypto', 'kline_swap_1h', 'high', 'active', '{"value_type":"FIELD_VALUE_TYPE_DOUBLE"}'),
		('crypto', 'kline_swap_1h', 'low', 'active', '{"value_type":"FIELD_VALUE_TYPE_DOUBLE"}'),
		('crypto', 'kline_swap_1h', 'close', 'active', '{"value_type":"FIELD_VALUE_TYPE_DOUBLE"}'),
		('crypto', 'kline_swap_1h', 'volume', 'active', '{"value_type":"FIELD_VALUE_TYPE_DOUBLE"}'),
		('crypto', 'kline_swap_1h', 'funding_rate', 'active', '{"value_type":"FIELD_VALUE_TYPE_DOUBLE"}'),
		('crypto', 'kline_swap_1h', 'funding_count', 'active', '{"value_type":"FIELD_VALUE_TYPE_INT","attributes":{"fill":"zero"}}')`)
	require.NoError(t, err)

	btcAttrs, _ := json.Marshal(map[string]any{"attributes": map[string]string{"listed_at": tStart.Format(time.RFC3339)}})
	oldAttrs, _ := json.Marshal(map[string]any{"attributes": map[string]string{"listed_at": tStart.Format(time.RFC3339), "delisted_at": tOldDelist.Format(time.RFC3339)}})
	lunaAttrs, _ := json.Marshal(map[string]any{"attributes": map[string]string{"listed_at": tStart.Format(time.RFC3339), "delisted_at": tPost.Format(time.RFC3339)}})
	newAttrs, _ := json.Marshal(map[string]any{"attributes": map[string]string{"listed_at": tPost.Format(time.RFC3339)}})

	_, err = db.Exec(`INSERT INTO t_subjects (c_space_id, c_subject_id, c_name, c_item_json) VALUES
		('crypto', 'BTC-USDT', 'BTC', ?),
		('crypto', 'OLD-USDT', 'OLD', ?),
		('crypto', 'LUNA-USDT', 'LUNA', ?),
		('crypto', 'NEW-USDT', 'NEW', ?)`,
		string(btcAttrs), string(oldAttrs), string(lunaAttrs), string(newAttrs))
	require.NoError(t, err)

	_, err = db.Exec(`INSERT INTO t_subject_tags (c_space_id, c_tag_id, c_subject_id, c_status, c_inactive_at, c_trading_status) VALUES
		('crypto', 'binance_swap', 'BTC-USDT', 'active', 0, 'trading'),
		('crypto', 'binance_swap', 'OLD-USDT', 'inactive', ?, 'delisted'),
		('crypto', 'binance_swap', 'LUNA-USDT', 'inactive', ?, 'delisted'),
		('crypto', 'binance_swap', 'NEW-USDT', 'active', 0, 'trading')`,
		tOldDelist.UnixMilli(), tPost.UnixMilli())
	require.NoError(t, err)

	// 清空上面 INSERT t_subject_tags 触发的当前时间事件，写入可控测试时间线的 PIT 历史。
	_, err = db.Exec(`DELETE FROM t_subject_tag_history`)
	require.NoError(t, err)

	evHash := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	_, err = db.Exec(`INSERT INTO t_subject_tag_history (c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash) VALUES
		('crypto', 'binance_swap', '', 'anchor', '', ?, 'derived', ?),
		('crypto', 'binance_swap', 'BTC-USDT', 'active', 'trading', ?, 'derived', ?),
		('crypto', 'binance_swap', 'OLD-USDT', 'active', 'trading', ?, 'derived', ?),
		('crypto', 'binance_swap', 'LUNA-USDT', 'active', 'trading', ?, 'derived', ?),
		('crypto', 'binance_swap', 'OLD-USDT', 'inactive', 'delisted', ?, 'derived', ?),
		('crypto', 'binance_swap', 'LUNA-USDT', 'active', 'suspended', ?, 'live_trigger', ''),
		('crypto', 'manual_watch', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'LUNA-USDT', 'inactive', 'delisted', ?, 'live_trigger', ''),
		('crypto', 'binance_swap', 'NEW-USDT', 'active', 'trading', ?, 'live_trigger', '')`,
		tStart.UnixMilli(), evHash,
		tStart.UnixMilli(), evHash,
		tStart.UnixMilli(), evHash,
		tStart.UnixMilli(), evHash,
		tOldDelist.UnixMilli(), evHash,
		tSusp.UnixMilli(),
		tSusp.UnixMilli(),
		tPost.UnixMilli(),
		tPost.UnixMilli())
	require.NoError(t, err)
	_ = tFinal
}

func buildTestArchiveRoot(t *testing.T, root string) {
	t.Helper()

	// 1h 数据集：横跨 2024-12-31（研究段）与 2025-01-01（终审段），故意乱序写入检验外部归并排序。
	ds1hDir := filepath.Join(root, "crypto", "collect", "kline-swap-1h")
	require.NoError(t, os.MkdirAll(ds1hDir, 0o755))
	ds1hMeta := `{
  "space_id": "crypto",
  "dataset_id": "kline_swap_1h",
  "frequency": "1h",
  "dataset": {"alignment": "epoch_utc", "subject_tags": ["binance_swap"], "attributes": {"market_type": "swap"}},
  "columns": [
    {"name": "data_time", "type": "timestamp"},
    {"name": "subject_id", "type": "string"},
    {"name": "series_tag", "type": "string"},
    {"name": "open", "type": "double"},
    {"name": "high", "type": "double"},
    {"name": "low", "type": "double"},
    {"name": "close", "type": "double"},
    {"name": "volume", "type": "double"},
    {"name": "funding_rate", "type": "double"},
    {"name": "funding_count", "type": "int", "attributes": {"fill": "zero"}}
  ]
}`
	require.NoError(t, os.WriteFile(filepath.Join(ds1hDir, "dataset.json"), []byte(ds1hMeta), 0o644))

	// 分区 1（2024-12-31，含缺口：BTC 缺 01:00，LUNA 在 02:00 有数据，OLD 在 00:00 有数据）
	writeGzipFile(t, filepath.Join(ds1hDir, "2024", "20241231.csv.gz"),
		"data_time,subject_id,series_tag,open,high,low,close,volume,funding_rate,funding_count\n"+
			"2024-12-31T02:00:00Z,BTC-USDT,swap,102.0,104.0,101.0,103.0,200.0,0.0002,1\n"+
			"2024-12-31T00:00:00Z,BTC-USDT,swap,100.0,101.0,99.0,100.5,150.0,0.0001,0\n"+
			"2024-12-31T00:00:00Z,OLD-USDT,swap,10.0,10.5,9.5,10.2,50.0,0.0000,0\n"+
			"2024-12-31T00:00:00Z,LUNA-USDT,swap,20.0,21.0,19.0,20.5,80.0,-0.0001,1\n"+
			"2024-12-31T01:00:00Z,LUNA-USDT,swap,20.5,21.5,20.0,21.0,90.0,-0.0002,0\n"+
			"2024-12-31T23:00:00Z,BTC-USDT,swap,105.0,106.0,104.0,105.5,300.0,0.0003,1\n")

	// 分区 2（2025-01-01 终审段，含终审后新上市的 NEW-USDT 与 BTC-USDT）
	writeGzipFile(t, filepath.Join(ds1hDir, "2025", "20250101.csv.gz"),
		"data_time,subject_id,series_tag,open,high,low,close,volume,funding_rate,funding_count\n"+
			"2025-01-01T00:00:00Z,BTC-USDT,swap,105.5,107.0,105.0,106.5,250.0,0.0001,0\n"+
			"2025-01-01T01:00:00Z,BTC-USDT,swap,106.5,108.0,106.0,107.5,260.0,0.0002,1\n"+
			"2025-01-01T02:00:00Z,NEW-USDT,swap,5.0,5.5,4.8,5.2,500.0,0.0005,1\n")

	// 1d 数据集（验证多频率同目录导出）
	ds1dDir := filepath.Join(root, "crypto", "collect", "kline-swap-1d")
	require.NoError(t, os.MkdirAll(ds1dDir, 0o755))
	ds1dMeta := `{
  "space_id": "crypto",
  "dataset_id": "kline_swap_1d",
  "frequency": "1d",
  "dataset": {"alignment": "epoch_utc", "subject_tags": ["binance_swap"], "attributes": {"market_type": "swap"}},
  "columns": [
    {"name": "data_time", "type": "timestamp"},
    {"name": "subject_id", "type": "string"},
    {"name": "series_tag", "type": "string"},
    {"name": "close", "type": "double"}
  ]
}`
	require.NoError(t, os.WriteFile(filepath.Join(ds1dDir, "dataset.json"), []byte(ds1dMeta), 0o644))
	writeGzipFile(t, filepath.Join(ds1dDir, "2024", "202412.csv.gz"),
		"data_time,subject_id,series_tag,close\n"+
			"2024-12-31T00:00:00Z,BTC-USDT,swap,105.5\n")
	writeGzipFile(t, filepath.Join(ds1dDir, "2025", "202501.csv.gz"),
		"data_time,subject_id,series_tag,close\n"+
			"2025-01-01T00:00:00Z,BTC-USDT,swap,107.5\n"+
			"2025-01-01T00:00:00Z,NEW-USDT,swap,5.2\n")
}

func TestExportDeterministicRepeatAndSpillMerge(t *testing.T) {
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")
	buildTestArchiveRoot(t, archiveRoot)

	tStart := time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC)
	tOldDelist := time.Date(2024, 12, 31, 1, 0, 0, 0, time.UTC)
	tSusp := time.Date(2024, 12, 31, 2, 0, 0, 0, time.UTC)
	tFinal := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	tPost := time.Date(2025, 1, 1, 2, 0, 0, 0, time.UTC)
	dbPath := filepath.Join(tmp, "storage_metadata.db")
	buildTestMetadataDB(t, dbPath, tStart, tOldDelist, tSusp, tFinal, tPost)

	out1 := filepath.Join(tmp, "snap1")
	out2 := filepath.Join(tmp, "snap2")

	baseOpts := Options{
		SpaceID:       "crypto",
		MooXTag:       "v1.2.3",
		MooXCommitSHA: "deadbeef",
		ArchiveDir:    archiveRoot,
		MetadataDB:    dbPath,
		// 强制走多路外排落盘归并（单次运行仅 2 行即落盘），验证流式归并与单次排序结果字节一致。
		MaxChunkRows: 2,
	}

	opts1 := baseOpts
	opts1.OutputDir = out1
	res1, err := Export(context.Background(), opts1)
	require.NoError(t, err)
	require.Equal(t, "single", res1.Mode)
	require.NotNil(t, res1.Output)
	require.Equal(t, 2, res1.Output.Datasets)

	opts2 := baseOpts
	opts2.OutputDir = out2
	opts2.MaxChunkRows = 1000 // 不同分片大小也必须产出完全相同的 Parquet 与 manifest SHA-256！
	res2, err := Export(context.Background(), opts2)
	require.NoError(t, err)
	require.Equal(t, res1.Output.TotalRows, res2.Output.TotalRows)

	h1 := snapshotDirHashes(t, out1)
	h2 := snapshotDirHashes(t, out2)
	require.Equal(t, h1, h2, "同一输入重复导出（含不同外排分片大小）全部文件 SHA-256 必须严格一致")

	// 验证列 fill 属性、按标签记录的 PIT 状态与排序。
	m, err := snapshot.ReadManifest(out1)
	require.NoError(t, err)
	require.True(t, m.TagPITStatus["binance_swap"].PointInTimeComplete)
	require.False(t, m.TagPITStatus["binance_swap"].SurvivorshipBias)
	require.False(t, m.TagPITStatus["manual_watch"].PointInTimeComplete)
	require.True(t, m.TagPITStatus["manual_watch"].SurvivorshipBias)
	require.Equal(t, "anchor_after_snapshot_from", m.TagPITStatus["manual_watch"].Reason)

	var ds1h snapshot.DatasetManifest
	for _, d := range m.Datasets {
		if d.DatasetID == "kline_swap_1h" {
			ds1h = d
		}
	}
	require.True(t, ds1h.HasCloseColumn)
	fillByCol := map[string]panel.FillRule{}
	for _, c := range ds1h.Columns {
		fillByCol[c.Name] = c.Fill
	}
	require.Equal(t, panel.FillZero, fillByCol["funding_count"])
	require.Equal(t, panel.FillPrevClose, fillByCol["high"])
	require.Equal(t, panel.FillPrevClose, fillByCol["low"])
	require.Equal(t, panel.FillPrev, fillByCol["funding_rate"])
}

func TestExportFinalFromZeroLeakagePermissionsAndDeterminism(t *testing.T) {
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")
	buildTestArchiveRoot(t, archiveRoot)

	tStart := time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC)
	tOldDelist := time.Date(2024, 12, 31, 1, 0, 0, 0, time.UTC)
	tSusp := time.Date(2024, 12, 31, 2, 0, 0, 0, time.UTC)
	tFinal := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	tPost := time.Date(2025, 1, 1, 2, 0, 0, 0, time.UTC)
	dbPath := filepath.Join(tmp, "storage_metadata.db")
	buildTestMetadataDB(t, dbPath, tStart, tOldDelist, tSusp, tFinal, tPost)

	research1 := filepath.Join(tmp, "research_parent_1", "snap")
	final1 := filepath.Join(tmp, "final_parent_1", "snap")
	research2 := filepath.Join(tmp, "research_parent_2", "snap")
	final2 := filepath.Join(tmp, "final_parent_2", "snap")

	runSplit := func(rDir, fDir string) Result {
		res, err := Export(context.Background(), Options{
			SpaceID:       "crypto",
			MooXTag:       "v1.2.3",
			MooXCommitSHA: "deadbeef",
			ArchiveDir:    archiveRoot,
			MetadataDB:    dbPath,
			FinalFrom:     &tFinal,
			ResearchDir:   rDir,
			FinalDir:      fDir,
			Unrecoverable: []snapshot.UnrecoverableGap{
				// 横跨终审起点的不可恢复区间：研究段必须严格截断到 tFinal。
				{
					DatasetID: "kline_swap_1h",
					SubjectID: "BTC-USDT",
					StartTime: "2024-12-31T20:00:00Z",
					EndTime:   "2025-01-01T01:00:00Z",
				},
			},
		})
		require.NoError(t, err)
		return res
	}

	res1 := runSplit(research1, final1)
	res2 := runSplit(research2, final2)
	require.Equal(t, "final_split", res1.Mode)
	require.Equal(t, res1.Final.FinalID, res2.Final.FinalID, "确定性 final_id 必须一致")
	require.NotEmpty(t, res1.Final.FinalID)
	require.Empty(t, res1.Research.FinalID, "研究段不得携带终审段的 final_id")

	// 两次切分导出研究目录与终审目录的全部文件 SHA-256 严格一致。
	require.Equal(t, snapshotDirHashes(t, research1), snapshotDirHashes(t, research2))
	require.Equal(t, snapshotDirHashes(t, final1), snapshotDirHashes(t, final2))

	// 检查终审目录与文件权限收紧至 0700 / 0600（Windows 不支持 POSIX 目录/文件权限位）。
	if runtime.GOOS != "windows" {
		sInfo, err := os.Stat(final1)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o700), sInfo.Mode().Perm())
		mInfo, err := os.Stat(filepath.Join(final1, snapshot.ManifestFileName))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), mInfo.Mode().Perm())
	}

	// 严格防泄漏检查（研究目录不得含任何 >= tFinal 的行情、标的、退市时间、停牌终点或标签事件）。
	rManifest, err := snapshot.ReadManifest(research1)
	require.NoError(t, err)
	require.False(t, rManifest.Final)
	require.Equal(t, tFinal.Format(time.RFC3339), rManifest.To)
	require.Len(t, rManifest.GapsSummary.Unrecoverable, 1)
	require.Equal(t, tFinal.Format(time.RFC3339), rManifest.GapsSummary.Unrecoverable[0].EndTime)

	// 1. 行情：所有 bar_start < tFinal，不含 NEW-USDT。
	for _, ds := range rManifest.Datasets {
		_, err := snapshot.ReadBars(filepath.Join(research1, ds.File), nil, func(row snapshot.BarRow) error {
			require.Less(t, row.BarStart, tFinal.UnixMilli(), "研究段行情泄漏 >= final-from: %s", ds.File)
			require.NotEqual(t, "NEW-USDT", row.SubjectID)
			return nil
		})
		require.NoError(t, err)
	}

	// 2. universe.parquet：排除 NEW-USDT；保留 OLD-USDT 的终审前退市时间；LUNA-USDT 的终审后退市时间必须置空！
	rUni, err := snapshot.ReadUniverse(filepath.Join(research1, snapshot.UniverseFileName))
	require.NoError(t, err)
	uniBySubj := map[string]snapshot.UniverseRow{}
	for _, u := range rUni {
		uniBySubj[u.SubjectID] = u
		if u.ListedAt != nil {
			require.Less(t, *u.ListedAt, tFinal.UnixMilli())
		}
		if u.DelistedAt != nil {
			require.Less(t, *u.DelistedAt, tFinal.UnixMilli())
		}
		if u.FirstBarStart != nil {
			require.Less(t, *u.FirstBarStart, tFinal.UnixMilli())
		}
	}
	require.NotContains(t, uniBySubj, "NEW-USDT", "晚于 final-from 上市的标的必须排除")
	require.Contains(t, uniBySubj, "BTC-USDT")
	require.Contains(t, uniBySubj, "OLD-USDT")
	require.NotNil(t, uniBySubj["OLD-USDT"].DelistedAt)
	require.Equal(t, tOldDelist.UnixMilli(), *uniBySubj["OLD-USDT"].DelistedAt)
	require.Contains(t, uniBySubj, "LUNA-USDT")
	require.Nil(t, uniBySubj["LUNA-USDT"].DelistedAt, "delisted_at >= final-from 必须置空")

	// 3. tradable.parquet：不含 NEW-USDT，不含 >= final-from 的起点，跨越 final-from 的区间终点必须为 nil。
	rTrad, err := snapshot.ReadTradable(filepath.Join(research1, snapshot.TradableFileName))
	require.NoError(t, err)
	for _, tr := range rTrad {
		require.NotEqual(t, "NEW-USDT", tr.SubjectID)
		require.Less(t, tr.EffectiveFrom, tFinal.UnixMilli())
		if tr.EffectiveTo != nil {
			require.Less(t, *tr.EffectiveTo, tFinal.UnixMilli())
		}
		if tr.SubjectID == "LUNA-USDT" && tr.TradingStatus == "suspended" {
			require.Nil(t, tr.EffectiveTo)
		}
	}

	// 4. tags_pit.parquet：所有事件严格 < tFinal。
	rPIT, err := snapshot.ReadTagsPIT(filepath.Join(research1, snapshot.TagsPITFileName))
	require.NoError(t, err)
	for _, ev := range rPIT {
		require.Less(t, ev.EffectiveAt, tFinal.UnixMilli())
		require.NotEqual(t, "NEW-USDT", ev.SubjectID)
	}

	// 5. 终审段检查：包含 >= tFinal 的行情、NEW-USDT 与 LUNA-USDT 的退市时间。
	sManifest, err := snapshot.ReadManifest(final1)
	require.NoError(t, err)
	require.True(t, sManifest.Final)
	require.Equal(t, tFinal.Format(time.RFC3339), sManifest.From)
	for _, ds := range sManifest.Datasets {
		var count int
		_, err := snapshot.ReadBars(filepath.Join(final1, ds.File), nil, func(row snapshot.BarRow) error {
			require.GreaterOrEqual(t, row.BarStart, tFinal.UnixMilli())
			count++
			return nil
		})
		require.NoError(t, err)
		require.Greater(t, count, 0)
	}
	sUni, err := snapshot.ReadUniverse(filepath.Join(final1, snapshot.UniverseFileName))
	require.NoError(t, err)
	sUniMap := map[string]snapshot.UniverseRow{}
	for _, u := range sUni {
		sUniMap[u.SubjectID] = u
	}
	require.Contains(t, sUniMap, "NEW-USDT")
	require.NotNil(t, sUniMap["LUNA-USDT"].DelistedAt)
	require.Equal(t, tPost.UnixMilli(), *sUniMap["LUNA-USDT"].DelistedAt)
}

func TestExportPathIsolationAndTagHistoryJSONL(t *testing.T) {
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")
	buildTestArchiveRoot(t, archiveRoot)
	tFinal := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	// 同目录或嵌套目录必须拒绝。
	sameDir := filepath.Join(tmp, "same")
	_, err := Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, FinalFrom: &tFinal, ResearchDir: sameDir, FinalDir: sameDir,
	})
	require.ErrorContains(t, err, "同一个目录")

	_, err = Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, FinalFrom: &tFinal,
		ResearchDir: sameDir, FinalDir: filepath.Join(sameDir, "nested"),
	})
	require.ErrorContains(t, err, "互相包含")

	// 测试 --tag-history JSONL 单独载入。
	histPath := filepath.Join(tmp, "tags.jsonl")
	tStart := time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC).UnixMilli()
	jsonl := `{"space_id":"crypto","tag_id":"binance_swap","subject_id":"","event_type":"anchor","trading_status":"","effective_at":` +
		jsonInt(tStart) + `,"source":"baseline","evidence_hash":""}` + "\n" +
		`{"space_id":"crypto","tag_id":"binance_swap","subject_id":"BTC-USDT","event_type":"active","trading_status":"trading","effective_at":` +
		jsonInt(tStart) + `,"source":"baseline","evidence_hash":""}` + "\n"
	require.NoError(t, os.WriteFile(histPath, []byte(jsonl), 0o644))

	outDir := filepath.Join(tmp, "out_jsonl")
	res, err := Export(context.Background(), Options{
		SpaceID:        "crypto",
		ArchiveDir:     archiveRoot,
		TagHistoryPath: histPath,
		OutputDir:      outDir,
	})
	require.NoError(t, err)
	require.True(t, res.Output.TagPITStatus["binance_swap"].PointInTimeComplete)

	// 再次导出到同一个非空目录必须拒绝（快照不可变）。
	_, err = Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, OutputDir: outDir,
	})
	require.ErrorContains(t, err, "非空")
}

func jsonInt(v int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestExportFinalFromRejectsStraddlingBars(t *testing.T) {
	t.Run("offset_1h@15m_unaligned_final", func(t *testing.T) {
		tmp := t.TempDir()
		dsDir := filepath.Join(tmp, "arch", "crypto", "collect", "swap-1h15")
		require.NoError(t, os.MkdirAll(dsDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
			"space_id": "crypto",
			"dataset_id": "kline_1h15",
			"frequency": "1h@15m",
			"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
		}`), 0o644))
		writeGzipFile(t, filepath.Join(dsDir, "2024", "20241231.csv.gz"),
			"data_time,subject_id,close\n"+
				"2024-12-31T22:15:00Z,BTC,100\n"+
				"2024-12-31T23:15:00Z,BTC,101\n"+
				"2025-01-01T00:15:00Z,BTC,102\n")
		finalAt := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		_, err := Export(context.Background(), Options{
			SpaceID: "crypto", ArchiveDir: filepath.Join(tmp, "arch"),
			FinalFrom: &finalAt, ResearchDir: filepath.Join(tmp, "r"), FinalDir: filepath.Join(tmp, "f"),
		})
		require.ErrorContains(t, err, "不对齐")
	})

	t.Run("daily_intraday_final", func(t *testing.T) {
		tmp := t.TempDir()
		dsDir := filepath.Join(tmp, "arch", "crypto", "collect", "swap-1d")
		require.NoError(t, os.MkdirAll(dsDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
			"space_id": "crypto",
			"dataset_id": "kline_1d",
			"frequency": "1d",
			"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
		}`), 0o644))
		writeGzipFile(t, filepath.Join(dsDir, "2025", "202501.csv.gz"),
			"data_time,subject_id,close\n2025-01-01T00:00:00Z,BTC,100\n2025-01-02T00:00:00Z,BTC,102\n2025-01-03T00:00:00Z,BTC,103\n")
		finalAt := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
		_, err := Export(context.Background(), Options{
			SpaceID: "crypto", ArchiveDir: filepath.Join(tmp, "arch"),
			FinalFrom: &finalAt, ResearchDir: filepath.Join(tmp, "r"), FinalDir: filepath.Join(tmp, "f"),
		})
		require.ErrorContains(t, err, "不对齐")
	})

	t.Run("weekly_midweek_final", func(t *testing.T) {
		tmp := t.TempDir()
		dsDir := filepath.Join(tmp, "arch", "crypto", "collect", "swap-1w")
		require.NoError(t, os.MkdirAll(dsDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
			"space_id": "crypto",
			"dataset_id": "kline_1w",
			"frequency": "1w",
			"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
		}`), 0o644))
		writeGzipFile(t, filepath.Join(dsDir, "2024", "202412.csv.gz"),
			"data_time,subject_id,close\n2024-12-30T00:00:00Z,BTC,100\n2025-01-06T00:00:00Z,BTC,105\n")
		finalAt := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC) // 周四
		_, err := Export(context.Background(), Options{
			SpaceID: "crypto", ArchiveDir: filepath.Join(tmp, "arch"),
			FinalFrom: &finalAt, ResearchDir: filepath.Join(tmp, "r"), FinalDir: filepath.Join(tmp, "f"),
		})
		require.ErrorContains(t, err, "不对齐")
	})

	t.Run("session_daily_non_midnight_final", func(t *testing.T) {
		tmp := t.TempDir()
		dsDir := filepath.Join(tmp, "arch", "stockus", "collect", "us-1d")
		require.NoError(t, os.MkdirAll(dsDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
			"space_id": "stockus",
			"dataset_id": "kline_us_1d",
			"frequency": "1d",
			"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
		}`), 0o644))
		writeGzipFile(t, filepath.Join(dsDir, "2025", "202501.csv.gz"),
			"data_time,subject_id,close\n2025-01-02T00:00:00Z,AAPL,200\n2025-01-03T00:00:00Z,AAPL,205\n")
		finalAt := time.Date(2025, 1, 2, 5, 0, 0, 0, time.UTC)
		_, err := Export(context.Background(), Options{
			SpaceID: "stockus", ArchiveDir: filepath.Join(tmp, "arch"),
			FinalFrom: &finalAt, ResearchDir: filepath.Join(tmp, "r"), FinalDir: filepath.Join(tmp, "f"),
		})
		require.ErrorContains(t, err, "不对齐")
	})

	t.Run("session_intraday_straddling_bar", func(t *testing.T) {
		tmp := t.TempDir()
		dsDir := filepath.Join(tmp, "arch", "stockcn", "collect", "cn-5m")
		require.NoError(t, os.MkdirAll(dsDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
			"space_id": "stockcn",
			"dataset_id": "kline_cn_5m",
			"frequency": "5m",
			"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
		}`), 0o644))
		writeGzipFile(t, filepath.Join(dsDir, "2025", "20250102.csv.gz"),
			"data_time,subject_id,close\n2025-01-02T01:30:00Z,600519.XSHG,1500\n2025-01-02T01:35:00Z,600519.XSHG,1505\n")
		finalAt := time.Date(2025, 1, 2, 1, 32, 0, 0, time.UTC)
		_, err := Export(context.Background(), Options{
			SpaceID: "stockcn", ArchiveDir: filepath.Join(tmp, "arch"),
			FinalFrom: &finalAt, ResearchDir: filepath.Join(tmp, "r"), FinalDir: filepath.Join(tmp, "f"),
		})
		require.ErrorContains(t, err, "跨越终审边界")
	})
}

func TestExportFinalFromZeroLeakageFutureTagsMembersRelistedAndStableFinalID(t *testing.T) {
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")
	// 构造 spot（终审前+终审后）与 swap（仅终审后新增 BTC-USDT swap 行情）两个数据集。
	spotDir := filepath.Join(archiveRoot, "crypto", "collect", "spot-1h")
	require.NoError(t, os.MkdirAll(spotDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(spotDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "kline_spot_1h",
		"frequency": "1h",
		"dataset": {"alignment": "epoch_utc", "subject_tags": ["binance_spot"], "attributes": {"market_type": "spot"}},
		"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
	}`), 0o644))
	writeGzipFile(t, filepath.Join(spotDir, "2024", "20241231.csv.gz"),
		"data_time,subject_id,close\n"+
			"2024-12-31T22:00:00Z,BTC-USDT,100\n"+
			"2024-12-31T23:00:00Z,BTC-USDT,101\n"+
			"2024-12-31T22:00:00Z,RELIST-USDT,10\n"+
			"2024-12-31T23:00:00Z,RELIST-USDT,11\n")
	writeGzipFile(t, filepath.Join(spotDir, "2025", "20250101.csv.gz"),
		"data_time,subject_id,close\n"+
			"2025-01-01T00:00:00Z,BTC-USDT,102\n"+
			"2025-01-01T01:00:00Z,BTC-USDT,103\n"+
			"2025-01-01T02:00:00Z,BTC-USDT,104\n"+
			"2025-01-01T02:00:00Z,OLD-LATE-ADD,50\n")

	tOldListed := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	tPre := time.Date(2024, 12, 31, 22, 0, 0, 0, time.UTC)
	tFinal := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	tPost := time.Date(2025, 1, 1, 2, 0, 0, 0, time.UTC)

	dbPath := filepath.Join(tmp, "meta.db")
	db, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	require.NoError(t, err)
	require.NoError(t, sqlitedb.ApplySchemaSQL(context.Background(), db, "storage-primary", storageschema.AllSQL()))
	_, err = db.Exec(`INSERT INTO t_spaces (c_space_id, c_name, c_item_json) VALUES ('crypto', '加密', '{"space_id":"crypto","market":"crypto"}')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_data_sources (c_space_id, c_data_source_id, c_name) VALUES ('crypto', 'binance', '币安')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode, c_ctime, c_item_json) VALUES
		('crypto', 'binance_spot', '现货', 'auto', ?, '{"attributes":{"market_type":"spot"}}'),
		('crypto', 'binance_swap', '永续', 'auto', ?, '{"attributes":{"market_type":"swap"}}'),
		('crypto', 'future_tag', '终审后新建标签', 'manual', ?, '{"attributes":{"market_type":"spot"}}')`,
		tPre.UnixMilli(), tPost.UnixMilli(), tPost.UnixMilli())
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM t_subject_tag_history`)
	require.NoError(t, err)

	// RELIST-USDT 在终审后重上市导致 listed_at >= finalFrom；OLD-LATE-ADD 早已上市（2020）但终审后才被纳入标签。
	relistAttr, _ := json.Marshal(map[string]any{"attributes": map[string]string{"listed_at": tPost.Format(time.RFC3339)}})
	oldLateAttr, _ := json.Marshal(map[string]any{"attributes": map[string]string{"listed_at": tOldListed.Format(time.RFC3339)}})
	_, err = db.Exec(`INSERT INTO t_subjects (c_space_id, c_subject_id, c_name, c_item_json) VALUES
		('crypto', 'BTC-USDT', 'BTC', '{}'),
		('crypto', 'RELIST-USDT', 'RELIST', ?),
		('crypto', 'OLD-LATE-ADD', 'OLDLATE', ?)`,
		string(relistAttr), string(oldLateAttr))
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_subject_tags (c_space_id, c_tag_id, c_subject_id, c_status, c_trading_status) VALUES
		('crypto', 'binance_spot', 'BTC-USDT', 'active', 'trading'),
		('crypto', 'binance_spot', 'RELIST-USDT', 'active', 'trading'),
		('crypto', 'binance_spot', 'OLD-LATE-ADD', 'active', 'trading'),
		('crypto', 'binance_swap', 'BTC-USDT', 'active', 'trading')`)
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM t_subject_tag_history`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_subject_tag_history (c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash) VALUES
		('crypto', 'binance_spot', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'binance_spot', 'BTC-USDT', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_spot', 'RELIST-USDT', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_spot', 'OLD-LATE-ADD', 'active', 'trading', ?, 'live_trigger', ''),
		('crypto', 'binance_swap', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'BTC-USDT', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'future_tag', '', 'anchor', '', ?, 'baseline', '')`,
		tPre.UnixMilli(), tPre.UnixMilli(), tPre.UnixMilli(), tPost.UnixMilli(), tPost.UnixMilli(), tPost.UnixMilli(), tPost.UnixMilli())
	require.NoError(t, err)
	require.NoError(t, db.Close())

	toA := time.Date(2025, 1, 1, 2, 0, 0, 0, time.UTC)
	toB := time.Date(2025, 1, 1, 3, 0, 0, 0, time.UTC)
	resA, err := Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, MetadataDB: dbPath,
		To: &toA, FinalFrom: &tFinal,
		ResearchDir: filepath.Join(tmp, "rA", "snap"), FinalDir: filepath.Join(tmp, "fA", "snap"),
	})
	require.NoError(t, err)
	resB, err := Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, MetadataDB: dbPath,
		To: &toB, FinalFrom: &tFinal,
		ResearchDir: filepath.Join(tmp, "rB", "snap"), FinalDir: filepath.Join(tmp, "fB", "snap"),
	})
	require.NoError(t, err)

	// 1. final_id 不随 --to 变化而飘移，但 content_sha256 区分不同内容。
	require.Equal(t, resA.Final.FinalID, resB.Final.FinalID, "不同 --to 下同一终审起点的 final_id 必须恒定")
	require.NotEqual(t, resA.Final.ContentSHA256, resB.Final.ContentSHA256)

	// 2. 研究段 manifest.tag_pit_status 不得暴露终审后新建的 future_tag 或 binance_swap。
	rm, err := snapshot.ReadManifest(filepath.Join(tmp, "rB", "snap"))
	require.NoError(t, err)
	require.Contains(t, rm.TagPITStatus, "binance_spot")
	require.NotContains(t, rm.TagPITStatus, "future_tag", "终审后新建标签不得泄漏到研究段 manifest")
	require.NotContains(t, rm.TagPITStatus, "binance_swap", "终审后新建市场标签不得泄漏到研究段 manifest")

	// 3. 研究段 universe：
	//    - 不含 OLD-LATE-ADD（虽然 listed_at=2020，但终审前无行情也无 PIT 事件）
	//    - 不含 ("swap", "BTC-USDT")（终审后才加入 swap）
	//    - 保留 RELIST-USDT 且 listed_at 回退到终审前首根行情 tPre！
	rUni, err := snapshot.ReadUniverse(filepath.Join(tmp, "rB", "snap", snapshot.UniverseFileName))
	require.NoError(t, err)
	gotKeys := map[snapshot.MarketSubject]snapshot.UniverseRow{}
	for _, u := range rUni {
		gotKeys[snapshot.MarketSubject{Market: u.Market, SubjectID: u.SubjectID}] = u
	}
	require.Len(t, gotKeys, 2)
	require.Contains(t, gotKeys, snapshot.MarketSubject{Market: "spot", SubjectID: "BTC-USDT"})
	require.Contains(t, gotKeys, snapshot.MarketSubject{Market: "spot", SubjectID: "RELIST-USDT"})
	require.NotContains(t, gotKeys, snapshot.MarketSubject{Market: "spot", SubjectID: "OLD-LATE-ADD"})
	require.NotContains(t, gotKeys, snapshot.MarketSubject{Market: "swap", SubjectID: "BTC-USDT"})
	relistRow := gotKeys[snapshot.MarketSubject{Market: "spot", SubjectID: "RELIST-USDT"}]
	require.NotNil(t, relistRow.ListedAt)
	require.Equal(t, tPre.UnixMilli(), *relistRow.ListedAt)
}

func TestExportBaselineAfterStartTagRemovalVsDelistingAndManualOverride(t *testing.T) {
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")
	dsDir := filepath.Join(archiveRoot, "crypto", "collect", "swap-1h")
	require.NoError(t, os.MkdirAll(dsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "kline_swap_1h",
		"frequency": "1h",
		"dataset": {"alignment": "epoch_utc", "subject_tags": ["binance_swap", "manual_watch"], "attributes": {"market_type": "swap"}},
		"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
	}`), 0o644))

	t0 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	tBase := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	tEvent := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
	tEnd := time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC)

	writeGzipFile(t, filepath.Join(dsDir, "2024", "202401.csv.gz"),
		"data_time,subject_id,close\n"+
			"2024-01-01T00:00:00Z,IDX-DROP,10\n"+
			"2024-01-01T00:00:00Z,DELIST-ACT,20\n"+
			"2024-01-01T00:00:00Z,LUNA,30\n"+
			"2024-07-31T23:00:00Z,IDX-DROP,11\n")

	dbPath := filepath.Join(tmp, "meta.db")
	db, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	require.NoError(t, err)
	require.NoError(t, sqlitedb.ApplySchemaSQL(context.Background(), db, "storage-primary", storageschema.AllSQL()))
	_, err = db.Exec(`INSERT INTO t_spaces (c_space_id, c_name, c_item_json) VALUES ('crypto', '加密', '{"space_id":"crypto","market":"crypto"}')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode, c_ctime, c_item_json) VALUES
		('crypto', 'binance_swap', '自动永续', 'auto', ?, '{"attributes":{"market_type":"swap"}}'),
		('crypto', 'manual_watch', '手工观察', 'manual', ?, '{"attributes":{"market_type":"swap"}}'),
		('crypto', 'untyped_manual', '无市场手工', 'manual', ?, '{}')`,
		t0.UnixMilli(), t0.UnixMilli(), t0.UnixMilli())
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM t_subject_tag_history`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_subjects (c_space_id, c_subject_id, c_name, c_item_json) VALUES
		('crypto', 'IDX-DROP', 'IDX', '{}'),
		('crypto', 'DELIST-ACT', 'DA', '{}'),
		('crypto', 'LUNA', 'LUNA', '{}')`)
	require.NoError(t, err)
	// 基线锚点晚于行情起点（tBase > t0）：
	//  - IDX-DROP 在 tEvent 被非退市移出（removed + trading）
	//  - DELIST-ACT 在 tEvent 变为 active + delisted
	//  - LUNA 在 auto 标签于 tEvent 退市（inactive + delisted），但 manual_watch 仍保持 active + trading
	//  - untyped_manual 包含 LUNA，但不应凭空制造 market="crypto" 的重复行
	_, err = db.Exec(`INSERT INTO t_subject_tag_history (c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash) VALUES
		('crypto', 'binance_swap', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'IDX-DROP', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'DELIST-ACT', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'LUNA', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'manual_watch', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'manual_watch', 'LUNA', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'untyped_manual', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'untyped_manual', 'LUNA', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'IDX-DROP', 'removed', 'trading', ?, 'live_trigger', ''),
		('crypto', 'binance_swap', 'DELIST-ACT', 'active', 'delisted', ?, 'live_trigger', ''),
		('crypto', 'binance_swap', 'LUNA', 'inactive', 'delisted', ?, 'live_trigger', '')`,
		tBase.UnixMilli(), tBase.UnixMilli(), tBase.UnixMilli(), tBase.UnixMilli(),
		tBase.UnixMilli(), tBase.UnixMilli(), tBase.UnixMilli(), tBase.UnixMilli(),
		tEvent.UnixMilli(), tEvent.UnixMilli(), tEvent.UnixMilli())
	require.NoError(t, err)
	require.NoError(t, db.Close())

	outDir := filepath.Join(tmp, "out")
	_, err = Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, MetadataDB: dbPath,
		From: &t0, To: &tEnd, OutputDir: outDir,
	})
	require.NoError(t, err)

	uni, err := snapshot.ReadUniverse(filepath.Join(outDir, snapshot.UniverseFileName))
	require.NoError(t, err)
	uniMap := map[string]snapshot.UniverseRow{}
	for _, u := range uni {
		require.Equal(t, "swap", u.Market, "无 market_type 的手工标签不得制造虚构市场行：%s", u.Market)
		uniMap[u.SubjectID] = u
	}
	// 基线晚于首根行情：所有标的 listed_at 均应回退到 t0（不晚于 first_bar_start）。
	for _, subj := range []string{"IDX-DROP", "DELIST-ACT", "LUNA"} {
		require.NotNil(t, uniMap[subj].ListedAt)
		require.Equal(t, t0.UnixMilli(), *uniMap[subj].ListedAt, "标的 %s listed_at 应等于首根行情", subj)
	}
	// IDX-DROP 非退市移出 -> delisted_at 必须为 nil！
	require.Nil(t, uniMap["IDX-DROP"].DelistedAt)
	// DELIST-ACT（active+delisted）与 LUNA（auto delisted，不被 manual 掩盖）-> delisted_at 必须为 tEvent！
	require.NotNil(t, uniMap["DELIST-ACT"].DelistedAt)
	require.Equal(t, tEvent.UnixMilli(), *uniMap["DELIST-ACT"].DelistedAt)
	require.NotNil(t, uniMap["LUNA"].DelistedAt)
	require.Equal(t, tEvent.UnixMilli(), *uniMap["LUNA"].DelistedAt)

	trad, err := snapshot.ReadTradable(filepath.Join(outDir, snapshot.TradableFileName))
	require.NoError(t, err)
	tradBySubj := map[string][]snapshot.TradableRow{}
	for _, r := range trad {
		tradBySubj[r.SubjectID] = append(tradBySubj[r.SubjectID], r)
	}
	// 均有 [t0, tBase) bars_inferred 前导区间。
	require.Equal(t, "bars_inferred", tradBySubj["LUNA"][0].Source)
	require.Equal(t, t0.UnixMilli(), tradBySubj["LUNA"][0].EffectiveFrom)
	require.Equal(t, tBase.UnixMilli(), *tradBySubj["LUNA"][0].EffectiveTo)
	// LUNA 在 tEvent 必须被判 delisted（未被 manual_watch 掩盖）。
	lastLuna := tradBySubj["LUNA"][len(tradBySubj["LUNA"])-1]
	require.False(t, lastLuna.MarketAvailable)
	require.Equal(t, "delisted", lastLuna.TradingStatus)
	// IDX-DROP 在 tEvent 必须为 inactive + market_available=true。
	lastIdx := tradBySubj["IDX-DROP"][len(tradBySubj["IDX-DROP"])-1]
	require.True(t, lastIdx.MarketAvailable)
	require.Equal(t, "inactive", lastIdx.TradingStatus)
}

func TestExportStockSessionAlignment1moAndMultiPassMerge(t *testing.T) {
	tmp := t.TempDir()
	// 1. 股票归档省略 alignment -> 自动识别 session + equity + GapCheckSkipped=true。
	stockArch := filepath.Join(tmp, "stock_arch")
	cnDir := filepath.Join(stockArch, "stockcn", "collect", "cn-1d")
	require.NoError(t, os.MkdirAll(cnDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(cnDir, "dataset.json"), []byte(`{
		"space_id": "stockcn",
		"dataset_id": "kline_cn_1d",
		"frequency": "1d",
		"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
	}`), 0o644))
	writeGzipFile(t, filepath.Join(cnDir, "2025", "202501.csv.gz"),
		"data_time,subject_id,close\n2025-01-02T00:00:00Z,600519.XSHG,1500\n2025-01-06T00:00:00Z,600519.XSHG,1520\n")

	stockOut := filepath.Join(tmp, "stock_snap")
	_, err := Export(context.Background(), Options{SpaceID: "stockcn", ArchiveDir: stockArch, OutputDir: stockOut})
	require.NoError(t, err)
	sm, err := snapshot.ReadManifest(stockOut)
	require.NoError(t, err)
	require.Equal(t, "session", sm.Datasets[0].Alignment)
	require.Equal(t, "equity", sm.Datasets[0].MarketType)
	require.True(t, sm.GapsSummary.Datasets[0].GapCheckSkipped)
	require.Equal(t, "session_alignment_not_counted", sm.GapsSummary.Datasets[0].GapCheckNote)

	// 2. 1mo 频率正确按自然月推进 To，且多趟受限扇入（MaxChunkRows=2, MaxMergeFanIn=2）与单趟结果字节一致。
	moArch := filepath.Join(tmp, "mo_arch")
	moDir := filepath.Join(moArch, "crypto", "collect", "swap-1mo")
	require.NoError(t, os.MkdirAll(moDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(moDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "kline_1mo",
		"frequency": "1mo",
		"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
	}`), 0o644))
	writeGzipFile(t, filepath.Join(moDir, "2025", "2025.csv.gz"),
		"data_time,subject_id,close\n"+
			"2025-03-01T00:00:00Z,ETH,3000\n"+
			"2025-01-01T00:00:00Z,BTC,100\n"+
			"2025-02-01T00:00:00Z,BTC,110\n"+
			"2025-03-01T00:00:00Z,BTC,120\n"+
			"2025-01-01T00:00:00Z,ETH,2800\n"+
			"2025-02-01T00:00:00Z,ETH,2900\n"+
			"2025-01-01T00:00:00Z,SOL,150\n")

	moOut1 := filepath.Join(tmp, "mo_single")
	moOut2 := filepath.Join(tmp, "mo_multipass")
	_, err = Export(context.Background(), Options{SpaceID: "crypto", ArchiveDir: moArch, OutputDir: moOut1, MaxChunkRows: 100})
	require.NoError(t, err)
	_, err = Export(context.Background(), Options{SpaceID: "crypto", ArchiveDir: moArch, OutputDir: moOut2, MaxChunkRows: 2, MaxMergeFanIn: 2})
	require.NoError(t, err)
	require.Equal(t, snapshotDirHashes(t, moOut1), snapshotDirHashes(t, moOut2))

	mm, err := snapshot.ReadManifest(moOut1)
	require.NoError(t, err)
	require.Equal(t, "2025-01-01T00:00:00Z", mm.From)
	require.Equal(t, "2025-04-01T00:00:00Z", mm.To, "1mo 终点必须按自然月 Bar.End 推至次月 1 日")
	require.True(t, mm.GapsSummary.Datasets[0].GapCheckSkipped)
}

func TestLoadTagHistoryJSONLStrictValidation(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{
			name: "zero_effective_at",
			line: `{"space_id":"crypto","tag_id":"t","subject_id":"","event_type":"anchor","trading_status":"","effective_at":0,"source":"baseline","evidence_hash":""}`,
			want: "Unix 毫秒范围",
		},
		{
			name: "seconds_timestamp",
			line: `{"space_id":"crypto","tag_id":"t","subject_id":"","event_type":"anchor","trading_status":"","effective_at":1700000000,"source":"baseline","evidence_hash":""}`,
			want: "Unix 毫秒范围",
		},
		{
			name: "invalid_event_type",
			line: `{"space_id":"crypto","tag_id":"t","subject_id":"BTC","event_type":"added","trading_status":"trading","effective_at":1735689600000,"source":"baseline","evidence_hash":""}`,
			want: "非法 event_type",
		},
		{
			name: "invalid_source",
			line: `{"space_id":"crypto","tag_id":"t","subject_id":"","event_type":"anchor","trading_status":"","effective_at":1735689600000,"source":"manual","evidence_hash":""}`,
			want: "非法 source",
		},
		{
			name: "anchor_with_subject",
			line: `{"space_id":"crypto","tag_id":"t","subject_id":"BTC","event_type":"anchor","trading_status":"","effective_at":1735689600000,"source":"baseline","evidence_hash":""}`,
			want: "必须为空",
		},
		{
			name: "bad_evidence_hash",
			line: `{"space_id":"crypto","tag_id":"t","subject_id":"","event_type":"anchor","trading_status":"","effective_at":1735689600000,"source":"derived","evidence_hash":"md5:1234"}`,
			want: "evidence_hash",
		},
		{
			name: "trailing_tokens",
			line: `{"space_id":"crypto","tag_id":"t","subject_id":"","event_type":"anchor","trading_status":"","effective_at":1735689600000,"source":"baseline","evidence_hash":""} {"extra":1}`,
			want: "多余内容",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "hist.jsonl")
			require.NoError(t, os.WriteFile(p, []byte(tc.line+"\n"), 0o644))
			_, err := LoadTagHistoryJSONL(p, "crypto")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestExportRejectsSymlinkAndEndToEndLoadDatasetPanel(t *testing.T) {
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")
	buildTestArchiveRoot(t, archiveRoot)

	// 1. 目标路径为符号链接（含带尾随斜杠的路径）必须拒绝。
	realDir := filepath.Join(tmp, "real_empty")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	linkDir := filepath.Join(tmp, "link_out")
	require.NoError(t, os.Symlink(realDir, linkDir))
	_, err := Export(context.Background(), Options{SpaceID: "crypto", ArchiveDir: archiveRoot, OutputDir: linkDir})
	require.ErrorContains(t, err, "符号链接")
	_, err = Export(context.Background(), Options{SpaceID: "crypto", ArchiveDir: archiveRoot, OutputDir: linkDir + string(filepath.Separator)})
	require.ErrorContains(t, err, "符号链接")

	// 亚秒精度边界必须拒绝。
	subSec := time.Date(2025, 1, 1, 0, 0, 0, 500_000_000, time.UTC)
	_, err = Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot,
		FinalFrom: &subSec, ResearchDir: filepath.Join(tmp, "rs"), FinalDir: filepath.Join(tmp, "fs"),
	})
	require.ErrorContains(t, err, "亚秒精度")

	// 2. 端到端验证：snapshotexport.Export -> snapshot.LoadDatasetPanel -> factorexpr/exec.Run。
	outDir := filepath.Join(tmp, "e2e_snap")
	_, err = Export(context.Background(), Options{SpaceID: "crypto", ArchiveDir: archiveRoot, OutputDir: outDir})
	require.NoError(t, err)

	f, err := factorexpr.Compile("output: ts_mean(close, 2) + ts_sum(funding_count, 2) + is_filled\n")
	require.NoError(t, err)
	prog, err := factorexpr.NewProgram([]factorexpr.ProgramInput{{Key: "f1", FactorID: "f1", Factor: f}})
	require.NoError(t, err)

	pad := prog.Lookback - 1
	loaded, err := snapshot.LoadDatasetPanel(outDir, "kline_swap_1h", "1h", snapshot.PanelLoadOptions{
		Columns:  prog.Columns,
		Pad:      pad,
		FillGaps: true,
	})
	require.NoError(t, err)
	res, err := exec.Run(context.Background(), prog, loaded.Built.Panel, exec.Options{
		Start: pad + 1,
		End:   pad + len(loaded.Times) - 1,
	})
	require.NoError(t, err)
	require.Greater(t, len(res.Series), 0)
}

func TestExportDelistedAtMatchesTradableAllFourScenarios(t *testing.T) {
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")
	dsDir := filepath.Join(archiveRoot, "crypto", "collect", "swap-1d")
	require.NoError(t, os.MkdirAll(dsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dsDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "kline_swap_1d",
		"frequency": "1d",
		"dataset": {"alignment": "epoch_utc", "subject_tags": ["binance_swap"], "attributes": {"market_type": "swap"}},
		"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
	}`), 0o644))

	tJan01 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	tFeb01 := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	tMar01 := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	tJun01 := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	tOct01 := time.Date(2024, 10, 1, 0, 0, 0, 0, time.UTC)
	tNov01 := time.Date(2024, 11, 1, 0, 0, 0, 0, time.UTC)
	tNov15 := time.Date(2024, 11, 15, 0, 0, 0, 0, time.UTC)
	tDec10 := time.Date(2024, 12, 10, 0, 0, 0, 0, time.UTC)
	tDec15 := time.Date(2024, 12, 15, 0, 0, 0, 0, time.UTC)
	tEnd := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	writeGzipFile(t, filepath.Join(dsDir, "2024", "2024.csv.gz"),
		"data_time,subject_id,close\n"+
			"2024-01-01T00:00:00Z,S1_DERIVED_AND_BASE,10\n"+
			"2024-01-01T00:00:00Z,S1B_DERIVED_OMIT_BASE,10\n"+
			"2024-01-01T00:00:00Z,S1C_DERIVED_BASE_INACTIVE_TRADING,10\n"+
			"2024-01-01T00:00:00Z,S2_MULTI_DELIST,20\n"+
			"2024-01-01T00:00:00Z,S3_DELIST_RELIST_DROP,30\n"+
			"2024-01-01T00:00:00Z,S4_BASE_ONLY_INACTIVE_AT,40\n"+
			"2024-12-31T00:00:00Z,BTC,100\n")

	dbPath := filepath.Join(tmp, "meta.db")
	db, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	require.NoError(t, err)
	require.NoError(t, sqlitedb.ApplySchemaSQL(context.Background(), db, "storage-primary", storageschema.AllSQL()))
	_, err = db.Exec(`INSERT INTO t_spaces (c_space_id, c_name, c_item_json) VALUES ('crypto', '加密', '{"space_id":"crypto","market":"crypto"}')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode, c_ctime, c_item_json) VALUES
		('crypto', 'binance_swap', '自动永续', 'auto', ?, '{"attributes":{"market_type":"swap"}}')`, tJan01.UnixMilli())
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM t_subject_tag_history`)
	require.NoError(t, err)
	for _, s := range []string{"BTC", "S1_DERIVED_AND_BASE", "S1B_DERIVED_OMIT_BASE", "S1C_DERIVED_BASE_INACTIVE_TRADING", "S2_MULTI_DELIST", "S3_DELIST_RELIST_DROP", "S4_BASE_ONLY_INACTIVE_AT"} {
		_, err = db.Exec(`INSERT INTO t_subjects (c_space_id, c_subject_id, c_name, c_item_json) VALUES ('crypto', ?, ?, '{}')`, s, s)
		require.NoError(t, err)
	}
	// S4 在成员表记了 c_inactive_at = 2024-03-01（仅有 10-01 迁移基线，无派生历史）。
	_, err = db.Exec(`INSERT INTO t_subject_tags (c_space_id, c_tag_id, c_subject_id, c_status, c_inactive_at, c_trading_status) VALUES
		('crypto', 'binance_swap', 'BTC', 'active', 0, 'trading'),
		('crypto', 'binance_swap', 'S1_DERIVED_AND_BASE', 'inactive', ?, 'delisted'),
		('crypto', 'binance_swap', 'S1C_DERIVED_BASE_INACTIVE_TRADING', 'inactive', ?, 'trading'),
		('crypto', 'binance_swap', 'S4_BASE_ONLY_INACTIVE_AT', 'inactive', ?, 'delisted')`,
		tMar01.UnixMilli(), tMar01.UnixMilli(), tMar01.UnixMilli())
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM t_subject_tag_history`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_subject_tag_history (c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash) VALUES
		('crypto', 'binance_swap', '', 'anchor', '', ?, 'derived', ''),
		('crypto', 'binance_swap', 'BTC', 'active', 'trading', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S1_DERIVED_AND_BASE', 'active', 'trading', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S1B_DERIVED_OMIT_BASE', 'active', 'trading', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S1C_DERIVED_BASE_INACTIVE_TRADING', 'active', 'trading', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S2_MULTI_DELIST', 'active', 'trading', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S3_DELIST_RELIST_DROP', 'active', 'trading', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S3_DELIST_RELIST_DROP', 'inactive', 'delisted', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S1_DERIVED_AND_BASE', 'inactive', 'delisted', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S1B_DERIVED_OMIT_BASE', 'inactive', 'delisted', ?, 'derived', ''),
		('crypto', 'binance_swap', 'S1C_DERIVED_BASE_INACTIVE_TRADING', 'inactive', 'delisted', ?, 'derived', ''),
		('crypto', 'binance_swap', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'BTC', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'S1_DERIVED_AND_BASE', 'inactive', 'delisted', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'S1C_DERIVED_BASE_INACTIVE_TRADING', 'inactive', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'S2_MULTI_DELIST', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'S3_DELIST_RELIST_DROP', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'S4_BASE_ONLY_INACTIVE_AT', 'inactive', 'delisted', ?, 'baseline', ''),
		('crypto', 'binance_swap', 'S2_MULTI_DELIST', 'active', 'delisted', ?, 'live_trigger', ''),
		('crypto', 'binance_swap', 'S2_MULTI_DELIST', 'inactive', 'delisted', ?, 'live_trigger', ''),
		('crypto', 'binance_swap', 'S2_MULTI_DELIST', 'removed', 'delisted', ?, 'live_trigger', ''),
		('crypto', 'binance_swap', 'S3_DELIST_RELIST_DROP', 'inactive', 'trading', ?, 'live_trigger', '')`,
		tJan01.UnixMilli(), tJan01.UnixMilli(), tJan01.UnixMilli(), tJan01.UnixMilli(), tJan01.UnixMilli(), tJan01.UnixMilli(), tJan01.UnixMilli(),
		tFeb01.UnixMilli(),
		tMar01.UnixMilli(), tMar01.UnixMilli(), tMar01.UnixMilli(),
		tOct01.UnixMilli(), tOct01.UnixMilli(), tOct01.UnixMilli(), tOct01.UnixMilli(), tOct01.UnixMilli(), tOct01.UnixMilli(), tOct01.UnixMilli(),
		tNov01.UnixMilli(), tNov15.UnixMilli(), tDec15.UnixMilli(),
		tDec10.UnixMilli())
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// 1. 全量快照校验 5 个标的的 universe.delisted_at 与 tradable 严格一致！
	fullDir := filepath.Join(tmp, "full")
	_, err = Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, MetadataDB: dbPath,
		From: &tJan01, To: &tEnd, OutputDir: fullDir,
	})
	require.NoError(t, err)

	assertDir := func(dir string, wantDelisted map[string]*int64) {
		uni, err := snapshot.ReadUniverse(filepath.Join(dir, snapshot.UniverseFileName))
		require.NoError(t, err)
		uniMap := map[string]snapshot.UniverseRow{}
		for _, u := range uni {
			uniMap[u.SubjectID] = u
		}
		trad, err := snapshot.ReadTradable(filepath.Join(dir, snapshot.TradableFileName))
		require.NoError(t, err)
		lastTrad := map[string]snapshot.TradableRow{}
		for _, tr := range trad {
			lastTrad[tr.SubjectID] = tr
		}
		for subj, want := range wantDelisted {
			u := uniMap[subj]
			tr := lastTrad[subj]
			if want == nil {
				require.Nil(t, u.DelistedAt, "%s universe.delisted_at 应为空", subj)
				require.NotEqual(t, "delisted", tr.TradingStatus, "%s tradable 期末不应为 delisted", subj)
			} else {
				require.NotNil(t, u.DelistedAt, "%s universe.delisted_at 不应为空", subj)
				require.Equal(t, *want, *u.DelistedAt, "%s universe.delisted_at 应为连续退市段起点", subj)
				require.Equal(t, "delisted", tr.TradingStatus, "%s tradable 期末应为 delisted", subj)
				require.False(t, tr.MarketAvailable, "%s tradable 期末 market_available 应为 false", subj)
				require.Equal(t, *want, tr.EffectiveFrom, "%s universe.delisted_at 必须与 tradable 退市段起点完全一致", subj)
			}
		}
	}

	marMS := tMar01.UnixMilli()
	novMS := tNov01.UnixMilli()
	assertDir(fullDir, map[string]*int64{
		"S1_DERIVED_AND_BASE":               &marMS,
		"S1B_DERIVED_OMIT_BASE":             &marMS,
		"S1C_DERIVED_BASE_INACTIVE_TRADING": &marMS,
		"S2_MULTI_DELIST":                   &novMS,
		"S3_DELIST_RELIST_DROP":             nil,
		"S4_BASE_ONLY_INACTIVE_AT":          &marMS,
	})

	// 2. 终审切分（final = 06-01）：研究段 S1 与 S4 均应得到 03-01（与全量一致）；
	//    若终审起点早于 03-01（final = 02-01），S4 的 03-01 不得泄漏到研究段！
	rJun := filepath.Join(tmp, "r_jun", "snap")
	fJun := filepath.Join(tmp, "f_jun", "snap")
	_, err = Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, MetadataDB: dbPath,
		From: &tJan01, To: &tEnd, FinalFrom: &tJun01, ResearchDir: rJun, FinalDir: fJun,
	})
	require.NoError(t, err)
	assertDir(rJun, map[string]*int64{
		"S1_DERIVED_AND_BASE":      &marMS,
		"S1B_DERIVED_OMIT_BASE":    &marMS,
		"S4_BASE_ONLY_INACTIVE_AT": &marMS,
	})

	rFeb := filepath.Join(tmp, "r_feb", "snap")
	fFeb := filepath.Join(tmp, "f_feb", "snap")
	_, err = Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: archiveRoot, MetadataDB: dbPath,
		From: &tJan01, To: &tEnd, FinalFrom: &tFeb01, ResearchDir: rFeb, FinalDir: fFeb,
	})
	require.NoError(t, err)
	assertDir(rFeb, map[string]*int64{
		"S4_BASE_ONLY_INACTIVE_AT": nil,
	})
}

func TestExportCrypto24x7PerMarketBoundTagsFinalAutoTagAndPostFinalColumn(t *testing.T) {
	tmp := t.TempDir()
	arch := filepath.Join(tmp, "arch")
	// spot 绑定 binance_spot 且带 calendar=crypto_24x7（不写 alignment），终审后分区新增列 future_col；
	// swap 不写 subject_tags，验证 spot 的绑定不会误杀 swap 的权威标签！
	spotDir := filepath.Join(arch, "crypto", "collect", "spot-1h")
	require.NoError(t, os.MkdirAll(spotDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(spotDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "kline_spot_1h",
		"frequency": "1h",
		"dataset": {"subject_tags": ["binance_spot"], "attributes": {"market_type": "spot", "calendar": "crypto_24x7"}},
		"columns": [
			{"name": "data_time", "type": "timestamp"},
			{"name": "subject_id", "type": "string"},
			{"name": "close", "type": "double"},
			{"name": "future_col", "type": "double"}
		]
	}`), 0o644))
	writeGzipFile(t, filepath.Join(spotDir, "2024", "20241231.csv.gz"),
		"data_time,subject_id,close\n2024-12-31T22:00:00Z,BTC,100\n2024-12-31T23:00:00Z,BTC,101\n")
	writeGzipFile(t, filepath.Join(spotDir, "2025", "20250101.csv.gz"),
		"data_time,subject_id,close,future_col\n2025-01-01T00:00:00Z,BTC,102,9.9\n")

	// swap 绑定了终审后才新建的 auto_swap_post，验证研究段不仅不会泄漏 auto_swap_post，也不会用它排除终审前有效的 manual_swap！
	swapDir := filepath.Join(arch, "crypto", "collect", "swap-1h")
	require.NoError(t, os.MkdirAll(swapDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(swapDir, "dataset.json"), []byte(`{
		"space_id": "crypto",
		"dataset_id": "kline_swap_1h",
		"frequency": "1h",
		"dataset": {"subject_tags": ["auto_swap_post"], "attributes": {"market_type": "swap"}},
		"columns": [{"name": "data_time", "type": "timestamp"}, {"name": "subject_id", "type": "string"}, {"name": "close", "type": "double"}]
	}`), 0o644))
	writeGzipFile(t, filepath.Join(swapDir, "2024", "20241231.csv.gz"),
		"data_time,subject_id,close\n2024-12-31T22:00:00Z,LUNA,10\n")
	writeGzipFile(t, filepath.Join(swapDir, "2025", "20250101.csv.gz"),
		"data_time,subject_id,close\n2025-01-01T00:00:00Z,BTC,102\n")

	tPre := time.Date(2024, 12, 31, 22, 0, 0, 0, time.UTC)
	tDelist := time.Date(2024, 12, 31, 23, 0, 0, 0, time.UTC)
	tFinal := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	tPost := time.Date(2025, 1, 1, 1, 0, 0, 0, time.UTC)

	dbPath := filepath.Join(tmp, "meta.db")
	db, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	require.NoError(t, err)
	require.NoError(t, sqlitedb.ApplySchemaSQL(context.Background(), db, "storage-primary", storageschema.AllSQL()))
	_, err = db.Exec(`INSERT INTO t_spaces (c_space_id, c_name, c_item_json) VALUES ('crypto', '加密', '{"space_id":"crypto","market":"crypto"}')`)
	require.NoError(t, err)
	// swap 市场研究期仅有 manual_swap（记录 LUNA 终审前退市），终审后新建 auto_swap_post（c_ctime >= tFinal）不得反向抹除研究段 manual_swap！
	_, err = db.Exec(`INSERT INTO t_tags (c_space_id, c_tag_id, c_tag_name, c_mode, c_ctime, c_item_json) VALUES
		('crypto', 'binance_spot', '现货', 'auto', ?, '{"attributes":{"market_type":"spot"}}'),
		('crypto', 'manual_swap', '研究期永续', 'manual', ?, '{"attributes":{"market_type":"swap"}}'),
		('crypto', 'auto_swap_post', '终审后自动永续', 'auto', ?, '{"attributes":{"market_type":"swap"}}')`,
		tPre.UnixMilli(), tPre.UnixMilli(), tPost.UnixMilli())
	require.NoError(t, err)
	_, err = db.Exec(`DELETE FROM t_subject_tag_history`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_subjects (c_space_id, c_subject_id, c_name, c_item_json) VALUES ('crypto', 'BTC', 'BTC', '{}'), ('crypto', 'LUNA', 'LUNA', '{}')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO t_subject_tag_history (c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash) VALUES
		('crypto', 'binance_spot', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'binance_spot', 'BTC', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'manual_swap', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'manual_swap', 'LUNA', 'active', 'trading', ?, 'baseline', ''),
		('crypto', 'manual_swap', 'LUNA', 'inactive', 'delisted', ?, 'live_trigger', ''),
		('crypto', 'auto_swap_post', '', 'anchor', '', ?, 'baseline', ''),
		('crypto', 'auto_swap_post', 'BTC', 'active', 'trading', ?, 'baseline', '')`,
		tPre.UnixMilli(), tPre.UnixMilli(), tPre.UnixMilli(), tPre.UnixMilli(), tDelist.UnixMilli(), tPost.UnixMilli(), tPost.UnixMilli())
	require.NoError(t, err)
	require.NoError(t, db.Close())

	rDir := filepath.Join(tmp, "res", "snap")
	fDir := filepath.Join(tmp, "final", "snap")
	_, err = Export(context.Background(), Options{
		SpaceID: "crypto", ArchiveDir: arch, MetadataDB: dbPath,
		FinalFrom: &tFinal, ResearchDir: rDir, FinalDir: fDir,
	})
	require.NoError(t, err)

	rm, err := snapshot.ReadManifest(rDir)
	require.NoError(t, err)
	fm, err := snapshot.ReadManifest(fDir)
	require.NoError(t, err)

	// 1. crypto_24x7 必须识别为 epoch_utc 且启用缺口统计（GapCheckSkipped=false）。
	for _, ds := range rm.Datasets {
		if ds.DatasetID == "kline_spot_1h" {
			require.Equal(t, "epoch_utc", ds.Alignment)
			// 2. 终审后新增的 future_col 不得出现在研究段 manifest 列清单里！
			for _, col := range ds.Columns {
				require.NotEqual(t, "future_col", col.Name, "终审后新增列名不得泄漏到研究段")
			}
		}
	}
	for _, g := range rm.GapsSummary.Datasets {
		if g.DatasetID == "kline_spot_1h" {
			require.False(t, g.GapCheckSkipped)
		}
	}
	// 终审段应保留 future_col。
	foundFutureCol := false
	for _, ds := range fm.Datasets {
		if ds.DatasetID == "kline_spot_1h" {
			for _, col := range ds.Columns {
				if col.Name == "future_col" {
					foundFutureCol = true
				}
			}
		}
	}
	require.True(t, foundFutureCol)

	// 3. 研究段 swap 市场（数据集绑定了终审后新建的 auto_swap_post）必须不泄漏 auto_swap_post，并仍保留 manual_swap 的 LUNA 退市状态！
	require.NotContains(t, rm.TagPITStatus, "auto_swap_post", "终审后新建标签即使后来被绑定数据集，也不得泄漏到研究段 manifest")
	rUni, err := snapshot.ReadUniverse(filepath.Join(rDir, snapshot.UniverseFileName))
	require.NoError(t, err)
	var lunaSwap *snapshot.UniverseRow
	for i := range rUni {
		if rUni[i].Market == "swap" && rUni[i].SubjectID == "LUNA" {
			lunaSwap = &rUni[i]
		}
	}
	require.NotNil(t, lunaSwap)
	require.NotNil(t, lunaSwap.DelistedAt, "未绑定市场的标签与终审前 manual 标签在研究段不得被误杀")
	require.Equal(t, tDelist.UnixMilli(), *lunaSwap.DelistedAt)
}
