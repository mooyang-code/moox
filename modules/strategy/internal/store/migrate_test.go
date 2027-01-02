package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/strategy/schema"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

// legacyStrategySQL 还原 61ad9a2 时期的策略库 schema（t_strategy_replays 尚未添加 c_fill_mode/c_compact_bars/c_pinned）。
func legacyStrategySQL(t *testing.T) string {
	t.Helper()
	sqlText := schema.AllSQL()
	for _, line := range []string{
		"    c_fill_mode TEXT NOT NULL DEFAULT 'close',\n",
		"    c_compact_bars INTEGER NOT NULL DEFAULT 0,\n",
		"    c_pinned INTEGER NOT NULL DEFAULT 0,\n",
		"    CHECK (c_fill_mode IN ('close', 'next_open')),\n",
		"    CHECK (c_compact_bars IN (0, 1)),\n",
		"    CHECK (c_pinned IN (0, 1)),\n",
	} {
		require.Contains(t, sqlText, line, "当前 strategy.sql 中未找到预期行 %q", line)
		sqlText = strings.Replace(sqlText, line, "", 1)
	}
	return sqlText
}

func TestMigrateSchemaFromLegacyReplaysPreservesAllRowsAndForeignKeys(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "strategy.db")

	oldSQL := legacyStrategySQL(t)
	oldRec, err := sqlitedb.FormatRecord("strategy", oldSQL, dataformat.StrategyParts())
	require.NoError(t, err)

	rawDB, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	require.NoError(t, err)
	require.NoError(t, sqlitedb.EnsureSchemaSQL(ctx, rawDB, dbPath, "strategy", oldSQL, dataformat.StrategyParts()))

	// 写入旧版回放主表、子表 bars、子表 events，验证重建主表不会级联删掉子表行且全部列无损保留。
	_, err = rawDB.ExecContext(ctx, `
INSERT INTO t_strategy_replays (
    c_replay_id, c_strategy_id, c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id,
    c_tasks_json, c_input, c_start_time, c_end_time, c_status
) VALUES (
    'rep-1', 'strat-1', 'name: demo', 'h1', 'crypto_24x7', '1h', 'crypto',
    '{}', 'view', 1700000000000, 1700003600000, 'succeeded'
)`)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(ctx, `
INSERT INTO t_strategy_replay_bars (
    c_replay_id, c_bar_end_time, c_status, c_targets_json, c_positions_json, c_summary_json
) VALUES ('rep-1', 1700003600000, 'ok', '[]', '{}', '{}')`)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(ctx, `
INSERT INTO t_strategy_replay_events (
    c_replay_id, c_market, c_instrument_id, c_bar_end_time, c_action, c_prev_qty, c_qty, c_price, c_value
) VALUES ('rep-1', 'swap', 'BTC-USDT', 1700003600000, 'open', 0, 1.5, 60000, 90000)`)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	// 1. Dry-run：只读核对，不修改库与 data-format
	drySummary, err := MigrateSchema(ctx, dbPath, MigrateSchemaOptions{DryRun: true})
	require.NoError(t, err)
	require.False(t, drySummary.AlreadyUpToDate)
	require.Equal(t, int64(1), drySummary.ReplaysCount)
	require.Equal(t, int64(1), drySummary.ReplayBarsCount)
	require.Equal(t, int64(1), drySummary.ReplayEventsCount)
	require.Equal(t, []string{"c_fill_mode", "c_compact_bars", "c_pinned"}, drySummary.AddedColumns)

	afterDryRec, err := dataformat.ReadFile(filepath.Join(dir, dataformat.FileName))
	require.NoError(t, err)
	require.Equal(t, oldRec.Format, afterDryRec.Format, "dry-run 不得修改 data-format")

	// 2. 正式迁移
	migSummary, err := MigrateSchema(ctx, dbPath, MigrateSchemaOptions{DryRun: false})
	require.NoError(t, err)
	require.False(t, migSummary.AlreadyUpToDate)
	require.Equal(t, int64(1), migSummary.ReplaysCount)
	require.Equal(t, int64(1), migSummary.ReplayBarsCount)
	require.Equal(t, int64(1), migSummary.ReplayEventsCount)

	// 3. 用新版 store.Open + ApplySchema 正常启动校验，确认零错误且 data-format 与新版本一致
	reopened, err := Open(dbPath)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	require.NoError(t, reopened.ApplySchema(schema.AllSQL()))

	// 核对旧回放记录与子表全部无损保留，新增列默认值正确
	var fillMode string
	var compactBars, pinned int
	var barsCnt, eventsCnt int
	sqlDB, err := reopened.db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT c_fill_mode, c_compact_bars, c_pinned FROM t_strategy_replays WHERE c_replay_id = 'rep-1'`).Scan(&fillMode, &compactBars, &pinned))
	require.Equal(t, "close", fillMode)
	require.Equal(t, 0, compactBars)
	require.Equal(t, 0, pinned)
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM t_strategy_replay_bars WHERE c_replay_id = 'rep-1'`).Scan(&barsCnt))
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM t_strategy_replay_events WHERE c_replay_id = 'rep-1'`).Scan(&eventsCnt))
	require.Equal(t, 1, barsCnt)
	require.Equal(t, 1, eventsCnt)

	// 核对外键 ON DELETE CASCADE 仍指向 t_strategy_replays（未被 legacy_alter_table 破坏）
	_, err = sqlDB.ExecContext(ctx, `DELETE FROM t_strategy_replays WHERE c_replay_id = 'rep-1'`)
	require.NoError(t, err)
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM t_strategy_replay_bars`).Scan(&barsCnt))
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM t_strategy_replay_events`).Scan(&eventsCnt))
	require.Equal(t, 0, barsCnt)
	require.Equal(t, 0, eventsCnt)

	// 4. 重复运行幂等
	idemSummary, err := MigrateSchema(ctx, dbPath, MigrateSchemaOptions{DryRun: false})
	require.NoError(t, err)
	require.True(t, idemSummary.AlreadyUpToDate)
}

func TestMigrateSchemaRejectsIncompatibleLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "strategy.db")

	rawDB, err := sqlitedb.OpenSQL(sqlitedb.Options{Path: dbPath})
	require.NoError(t, err)
	require.NoError(t, sqlitedb.EnsureSchemaSQL(ctx, rawDB, dbPath, "strategy", legacyStrategySQL(t), dataformat.LifecycleParts()))
	require.NoError(t, rawDB.Close())

	badRec, err := dataformat.Build("strategy", map[string]string{
		dataformat.PartSQLiteSchema: "sha256:old",
		dataformat.PartLifecycle:    "999",
	})
	require.NoError(t, err)
	require.NoError(t, dataformat.WriteDir(dir, badRec))

	_, err = MigrateSchema(ctx, dbPath, MigrateSchemaOptions{DryRun: true})
	require.Error(t, err)
	require.Contains(t, err.Error(), "lifecycle")

	badStateRec, err := dataformat.Build("strategy", map[string]string{
		dataformat.PartSQLiteSchema:  "sha256:old",
		dataformat.PartLifecycle:     "1",
		dataformat.PartStrategyState: "1",
	})
	require.NoError(t, err)
	require.NoError(t, dataformat.WriteDir(dir, badStateRec))

	_, err = MigrateSchema(ctx, dbPath, MigrateSchemaOptions{DryRun: true})
	require.Error(t, err)
	require.Contains(t, err.Error(), "状态 JSON 格式版本不兼容")
}
