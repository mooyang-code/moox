package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mooyang-code/moox/modules/strategy/schema"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

// MigrateSchemaOptions 控制策略库离线增量迁移行为。
type MigrateSchemaOptions struct {
	DryRun bool
}

// MigrateSchemaSummary 记录策略库增量迁移的核对与执行结果。
type MigrateSchemaSummary struct {
	DBPath            string   `json:"db_path"`
	AlreadyUpToDate   bool     `json:"already_up_to_date"`
	OldSchemaDigest   string   `json:"old_schema_digest"`
	NewSchemaDigest   string   `json:"new_schema_digest"`
	ReplaysCount      int64    `json:"replays_count"`
	ReplayBarsCount   int64    `json:"replay_bars_count"`
	ReplayEventsCount int64    `json:"replay_events_count"`
	AddedColumns      []string `json:"added_columns,omitempty"`
}

var legacyReplayColumns = []string{
	"c_replay_id",
	"c_strategy_id",
	"c_instance_id",
	"c_session_id",
	"c_dsl_yaml",
	"c_dsl_hash",
	"c_calendar",
	"c_bar",
	"c_space_id",
	"c_tasks_json",
	"c_input",
	"c_start_time",
	"c_end_time",
	"c_spot_fee_bps",
	"c_swap_fee_bps",
	"c_slippage_bps",
	"c_rebalance_threshold",
	"c_factors_json",
	"c_members_json",
	"c_funding_column",
	"c_status",
	"c_progress_time",
	"c_metrics_json",
	"c_error",
	"c_ctime",
	"c_mtime",
}

var currentReplayColumns = []string{
	"c_replay_id",
	"c_strategy_id",
	"c_instance_id",
	"c_session_id",
	"c_dsl_yaml",
	"c_dsl_hash",
	"c_calendar",
	"c_bar",
	"c_space_id",
	"c_tasks_json",
	"c_input",
	"c_fill_mode",
	"c_compact_bars",
	"c_pinned",
	"c_start_time",
	"c_end_time",
	"c_spot_fee_bps",
	"c_swap_fee_bps",
	"c_slippage_bps",
	"c_rebalance_threshold",
	"c_factors_json",
	"c_members_json",
	"c_funding_column",
	"c_status",
	"c_progress_time",
	"c_metrics_json",
	"c_error",
	"c_ctime",
	"c_mtime",
}

// MigrateSchema 对已有的策略 SQLite 数据库执行安全、幂等的离线增量迁移（当前支持为 t_strategy_replays
// 补齐 c_fill_mode / c_compact_bars / c_pinned 默认列并刷新 data-format）。
// 仅当既有 data-format 有效且仅有 sqlite_schema 差异、其余所有表/索引/触发器与当前版本逐字一致时放行。
func MigrateSchema(ctx context.Context, dbPath string, opts MigrateSchemaOptions) (MigrateSchemaSummary, error) {
	if strings.TrimSpace(dbPath) == "" {
		return MigrateSchemaSummary{}, errors.New("策略数据库路径不能为空")
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return MigrateSchemaSummary{}, fmt.Errorf("策略数据库文件 %s 不存在", dbPath)
		}
		return MigrateSchemaSummary{}, fmt.Errorf("检查策略数据库文件 %s 失败：%w", dbPath, err)
	}
	if info.IsDir() {
		return MigrateSchemaSummary{}, fmt.Errorf("策略数据库路径 %s 是目录而非文件", dbPath)
	}

	expectedRec, err := sqlitedb.FormatRecord("strategy", schema.AllSQL(), dataformat.StrategyParts())
	if err != nil {
		return MigrateSchemaSummary{}, fmt.Errorf("计算策略期望格式失败：%w", err)
	}
	formatDir := filepath.Dir(dbPath)
	formatPath := filepath.Join(formatDir, dataformat.FileName)
	actualRec, err := dataformat.ReadFile(formatPath)
	if err != nil {
		return MigrateSchemaSummary{}, fmt.Errorf("读取既有 data-format 失败（无法确认旧库来源，拒绝迁移）：%w", err)
	}
	if actualRec.Component != "strategy" {
		return MigrateSchemaSummary{}, fmt.Errorf("data-format 组件为 %q 而非 strategy，拒绝迁移", actualRec.Component)
	}
	if actualRec.Parts[dataformat.PartLifecycle] != expectedRec.Parts[dataformat.PartLifecycle] {
		return MigrateSchemaSummary{}, fmt.Errorf("strategy lifecycle 格式版本不兼容（实际 %q，期望 %q），无法增量迁移",
			actualRec.Parts[dataformat.PartLifecycle], expectedRec.Parts[dataformat.PartLifecycle])
	}
	if actualRec.Parts[dataformat.PartStrategyState] != expectedRec.Parts[dataformat.PartStrategyState] {
		return MigrateSchemaSummary{}, fmt.Errorf("strategy 状态 JSON 格式版本不兼容（实际 %q，期望 %q），无法增量迁移",
			actualRec.Parts[dataformat.PartStrategyState], expectedRec.Parts[dataformat.PartStrategyState])
	}

	db, err := sqlitedb.OpenSQL(sqlitedb.Options{
		Path:          dbPath,
		ReadOnly:      opts.DryRun,
		SkipCreateDir: true,
		MaxOpenConns:  1,
		MaxIdleConns:  1,
	})
	if err != nil {
		return MigrateSchemaSummary{}, err
	}
	defer func() { _ = db.Close() }()

	summary := MigrateSchemaSummary{
		DBPath:          dbPath,
		OldSchemaDigest: actualRec.Parts[dataformat.PartSQLiteSchema],
		NewSchemaDigest: expectedRec.Parts[dataformat.PartSQLiteSchema],
	}
	if err := countReplayRows(ctx, db, &summary); err != nil {
		return MigrateSchemaSummary{}, err
	}

	if actualRec.Format == expectedRec.Format {
		if err := sqlitedb.ValidateSQL(ctx, db, "strategy", schema.AllSQL(), false); err != nil {
			return MigrateSchemaSummary{}, fmt.Errorf("data-format 已是最新但表结构校验失败：%w", err)
		}
		summary.AlreadyUpToDate = true
		return summary, nil
	}

	// 核对除了 t_strategy_replays 之外的所有表/索引/触发器都已与当前 schema 完全一致。
	if err := verifyNonReplayObjectsMatch(ctx, db, schema.AllSQL()); err != nil {
		return MigrateSchemaSummary{}, err
	}

	cols, err := tableColumns(ctx, db, "t_strategy_replays")
	if err != nil {
		return MigrateSchemaSummary{}, err
	}
	needRebuild := false
	switch {
	case equalStrings(cols, legacyReplayColumns):
		needRebuild = true
		summary.AddedColumns = []string{"c_fill_mode", "c_compact_bars", "c_pinned"}
	case equalStrings(cols, currentReplayColumns):
		// 库表已是最新结构，仅 data-format 尚未刷新：验证全库 schema 逐字匹配。
		if err := sqlitedb.ValidateSQL(ctx, db, "strategy", schema.AllSQL(), false); err != nil {
			return MigrateSchemaSummary{}, fmt.Errorf("t_strategy_replays 列已存在但表结构定义与当前版本不一致：%w", err)
		}
	default:
		return MigrateSchemaSummary{}, fmt.Errorf("t_strategy_replays 列集合不符合可安全迁移的旧版本（当前 %d 列），拒绝迁移", len(cols))
	}

	if opts.DryRun {
		return summary, nil
	}

	if needRebuild {
		if err := rebuildStrategyReplaysTable(ctx, db); err != nil {
			return MigrateSchemaSummary{}, err
		}
	}
	if err := sqlitedb.ValidateSQL(ctx, db, "strategy", schema.AllSQL(), false); err != nil {
		return MigrateSchemaSummary{}, fmt.Errorf("迁移后 schema 校验失败：%w", err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return MigrateSchemaSummary{}, fmt.Errorf("迁移后执行 WAL checkpoint 失败：%w", err)
	}
	if err := dataformat.WriteDir(formatDir, expectedRec); err != nil {
		return MigrateSchemaSummary{}, fmt.Errorf("刷新 strategy data-format 失败：%w", err)
	}
	return summary, nil
}

func countReplayRows(ctx context.Context, db *sql.DB, summary *MigrateSchemaSummary) error {
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t_strategy_replays").Scan(&summary.ReplaysCount); err != nil {
		return fmt.Errorf("统计 t_strategy_replays 行数失败：%w", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t_strategy_replay_bars").Scan(&summary.ReplayBarsCount); err != nil {
		return fmt.Errorf("统计 t_strategy_replay_bars 行数失败：%w", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM t_strategy_replay_events").Scan(&summary.ReplayEventsCount); err != nil {
		return fmt.Errorf("统计 t_strategy_replay_events 行数失败：%w", err)
	}
	return nil
}

func tableColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return nil, fmt.Errorf("读取表 %s 列信息失败：%w", table, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("扫描表 %s 列信息失败：%w", table, err)
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历表 %s 列信息失败：%w", table, err)
	}
	return cols, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func verifyNonReplayObjectsMatch(ctx context.Context, db *sql.DB, expectedSQL string) error {
	ref, err := sql.Open(sqlitedb.DriverName, ":memory:")
	if err != nil {
		return fmt.Errorf("打开参考内存库失败：%w", err)
	}
	defer func() { _ = ref.Close() }()
	if _, err := ref.ExecContext(ctx, expectedSQL); err != nil {
		return fmt.Errorf("载入参考 schema 失败：%w", err)
	}
	want, err := readMasterObjects(ctx, ref)
	if err != nil {
		return err
	}
	got, err := readMasterObjects(ctx, db)
	if err != nil {
		return err
	}

	const replayTableKey = "table\x00t_strategy_replays"
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == replayTableKey {
			if _, ok := got[k]; !ok {
				return errors.New("目标库缺少表 t_strategy_replays，无法增量迁移")
			}
			continue
		}
		g, ok := got[k]
		if !ok {
			return fmt.Errorf("目标库缺少 schema 对象 %s，超出 t_strategy_replays 增量迁移范围", strings.ReplaceAll(k, "\x00", ":"))
		}
		if g != want[k] {
			return fmt.Errorf("目标库 schema 对象 %s 与当前版本不一致，超出 t_strategy_replays 增量迁移范围", strings.ReplaceAll(k, "\x00", ":"))
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			return fmt.Errorf("目标库存在未预期的 schema 对象 %s，拒绝迁移", strings.ReplaceAll(k, "\x00", ":"))
		}
	}
	return nil
}

func readMasterObjects(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `
SELECT type, name, sql
FROM sqlite_master
WHERE type IN ('table', 'index', 'trigger', 'view')
  AND sql IS NOT NULL
  AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, fmt.Errorf("读取 sqlite_master 失败：%w", err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var kind, name, ddl string
		if err := rows.Scan(&kind, &name, &ddl); err != nil {
			return nil, fmt.Errorf("扫描 sqlite_master 失败：%w", err)
		}
		out[kind+"\x00"+name] = sqlitedb.NormalizeSchemaSQL(ddl)
	}
	return out, rows.Err()
}

// rebuildStrategyReplaysTable 严格遵循 SQLite 官方 12 步表重建规范：
// 在事务外关闭 foreign_keys 并启用 legacy_alter_table（防止子表外键被重写或级联删除），
// 在单个 IMMEDIATE 事务内重命名旧表、按当前 schema.AllSQL 重建规范表与索引、无损搬迁全部行并做外键完整性检查。
func rebuildStrategyReplaysTable(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("获取独占 SQLite 连接失败：%w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "PRAGMA legacy_alter_table = OFF")
		_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON")
		_ = conn.Close()
	}()

	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("关闭外键开关失败：%w", err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA legacy_alter_table = ON"); err != nil {
		return fmt.Errorf("开启 legacy_alter_table 失败：%w", err)
	}

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("开启迁移事务失败：%w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if _, err := conn.ExecContext(ctx, "DROP INDEX IF EXISTS idx_t_strategy_replays_space"); err != nil {
		return fmt.Errorf("删除旧索引失败：%w", err)
	}
	if _, err := conn.ExecContext(ctx, "ALTER TABLE t_strategy_replays RENAME TO t_strategy_replays_mig_old"); err != nil {
		return fmt.Errorf("重命名旧表 t_strategy_replays 失败：%w", err)
	}
	if _, err := conn.ExecContext(ctx, schema.AllSQL()); err != nil {
		return fmt.Errorf("按最新 schema 重建 t_strategy_replays 失败：%w", err)
	}

	const copySQL = `
INSERT INTO t_strategy_replays (
    c_replay_id, c_strategy_id, c_instance_id, c_session_id,
    c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id, c_tasks_json,
    c_input, c_fill_mode, c_compact_bars, c_pinned,
    c_start_time, c_end_time,
    c_spot_fee_bps, c_swap_fee_bps, c_slippage_bps, c_rebalance_threshold,
    c_factors_json, c_members_json, c_funding_column,
    c_status, c_progress_time, c_metrics_json, c_error, c_ctime, c_mtime
)
SELECT
    c_replay_id, c_strategy_id, c_instance_id, c_session_id,
    c_dsl_yaml, c_dsl_hash, c_calendar, c_bar, c_space_id, c_tasks_json,
    c_input, 'close', 0, 0,
    c_start_time, c_end_time,
    c_spot_fee_bps, c_swap_fee_bps, c_slippage_bps, c_rebalance_threshold,
    c_factors_json, c_members_json, c_funding_column,
    c_status, c_progress_time, c_metrics_json, c_error, c_ctime, c_mtime
FROM t_strategy_replays_mig_old`
	if _, err := conn.ExecContext(ctx, copySQL); err != nil {
		return fmt.Errorf("搬迁 t_strategy_replays 数据失败：%w", err)
	}
	if _, err := conn.ExecContext(ctx, "DROP TABLE t_strategy_replays_mig_old"); err != nil {
		return fmt.Errorf("清理临时旧表 t_strategy_replays_mig_old 失败：%w", err)
	}

	rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("执行外键完整性检查失败：%w", err)
	}
	defer rows.Close()
	if rows.Next() {
		var tbl, parent string
		var rowid, fkid sql.NullInt64
		_ = rows.Scan(&tbl, &rowid, &parent, &fkid)
		return fmt.Errorf("迁移后外键完整性检查失败：表 %s（rowid=%v）引用 %s 异常", tbl, rowid.Int64, parent)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("遍历外键检查结果失败：%w", err)
	}
	_ = rows.Close()

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("提交策略库迁移事务失败：%w", err)
	}
	committed = true
	return nil
}
