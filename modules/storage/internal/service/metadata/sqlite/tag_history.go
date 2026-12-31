package sqlite

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/mooyang-code/moox/modules/storage/internal/service/datanode/pebble"
	coremetadata "github.com/mooyang-code/moox/modules/storage/internal/service/metadata"
	storageschema "github.com/mooyang-code/moox/modules/storage/schema"
	"github.com/mooyang-code/moox/packages/dataformat"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

const maxTagHistoryLineBytes = 4 << 20 // 单行 JSONL 上限 4 MiB

type tagHistoryKey struct {
	spaceID       string
	tagID         string
	subjectID     string
	eventType     string
	tradingStatus string
	effectiveAt   int64
	source        string
	evidenceHash  string
}

type spaceTagKey struct {
	spaceID string
	tagID   string
}

func makeTagHistoryKey(ev coremetadata.TagHistoryEvent) tagHistoryKey {
	return tagHistoryKey{
		spaceID:       ev.SpaceID,
		tagID:         ev.TagID,
		subjectID:     ev.SubjectID,
		eventType:     ev.EventType,
		tradingStatus: ev.TradingStatus,
		effectiveAt:   ev.EffectiveAt,
		source:        ev.Source,
		evidenceHash:  ev.EvidenceHash,
	}
}

// ExpectedPrimaryFormat 计算当前版本 storage-primary 期望的复合 data-format 记录。
func ExpectedPrimaryFormat() (dataformat.Record, error) {
	eventsDigest, err := events.StorageMessagesFormatDigest()
	if err != nil {
		return dataformat.Record{}, fmt.Errorf("计算事件格式摘要失败：%w", err)
	}
	return sqlitedb.FormatRecord(
		"storage-primary",
		storageschema.AllSQL(),
		map[string]string{
			dataformat.PartStoragePebbleLayout: strconv.Itoa(dataformat.StoragePebbleLayoutVersion),
			dataformat.PartEvents:              eventsDigest,
		},
	)
}

// MigrateMetadata 对已有 storage-primary 元数据库执行安全增量迁移：
// 1. 若传入 StorageRoot，必须存在有效 data-format，且仅允许 sqlite_schema 这一项不同（缺失或 Pebble/events 不符直接拒绝）；
// 2. 校验 Pebble 目录兼容性、基础核心表已初始化及既有 SQLite 对象一致性；
// 3. 在单个 BEGIN IMMEDIATE 事务中完成建新表与触发器、幂等补写标签级 anchor 与现有成员起始状态行，提交后校验完整 schema 并原子刷新 data-format。
func (s *Store) MigrateMetadata(ctx context.Context, opts coremetadata.MigrateMetadataOptions) (coremetadata.MigrateMetadataSummary, error) {
	if s == nil || s.db == nil {
		return coremetadata.MigrateMetadataSummary{}, errors.New("metadata store is not open")
	}
	expectedRec, err := ExpectedPrimaryFormat()
	if err != nil {
		return coremetadata.MigrateMetadataSummary{}, err
	}
	summary := coremetadata.MigrateMetadataSummary{
		NewFormat: expectedRec.Format,
		DryRun:    opts.DryRun,
	}

	var formatPath string
	var existingFormat *dataformat.Record
	if strings.TrimSpace(opts.StorageRoot) != "" {
		formatPath = filepath.Join(opts.StorageRoot, dataformat.FileName)
		summary.FormatPath = formatPath
		rec, readErr := dataformat.ReadFile(formatPath)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				return coremetadata.MigrateMetadataSummary{}, fmt.Errorf("%w：缺少既有格式文件 %s，无法确认 events 与 Pebble 布局兼容性，拒绝迁移；请备份后执行全新部署",
					dataformat.ErrIncompatibleFormat, formatPath)
			}
			return coremetadata.MigrateMetadataSummary{}, fmt.Errorf("%w：读取既有格式文件 %s 失败（%v），拒绝迁移",
				dataformat.ErrIncompatibleFormat, formatPath, readErr)
		}
		existingFormat = &rec
		summary.OldFormat = rec.Format
		if err := verifyMigratablePrimaryFormat(rec, expectedRec); err != nil {
			return coremetadata.MigrateMetadataSummary{}, err
		}
	}

	if strings.TrimSpace(opts.PebbleDir) != "" {
		ok, err := pebble.IsCompatibleOrEmpty(opts.PebbleDir)
		if err != nil {
			return coremetadata.MigrateMetadataSummary{}, fmt.Errorf("检查 Pebble 数据布局失败：%w", err)
		}
		if !ok {
			return coremetadata.MigrateMetadataSummary{}, fmt.Errorf("%w：Pebble 存储布局与当前版本不兼容，拒绝迁移", dataformat.ErrIncompatibleFormat)
		}
	}

	// 前置校验：拒绝空库或未初始化的基础库，且已有表/索引/触发器必须逐对象与当前 schema 一致。
	if err := ensureBaseMetadataTablesExist(ctx, s.db); err != nil {
		return coremetadata.MigrateMetadataSummary{}, err
	}
	if err := sqlitedb.ValidateSQL(ctx, s.db, "storage-primary", storageschema.AllSQL(), true); err != nil {
		return coremetadata.MigrateMetadataSummary{}, err
	}
	schemaMatched := sqlitedb.ValidateSQL(ctx, s.db, "storage-primary", storageschema.AllSQL(), false) == nil
	summary.SchemaChanged = !schemaMatched

	hasHistoryTable, err := tableExists(ctx, s.db, "t_subject_tag_history")
	if err != nil {
		return coremetadata.MigrateMetadataSummary{}, err
	}
	missingAnchors, missingMembers, err := countMissingTagHistoryBaselines(ctx, s.db, hasHistoryTable)
	if err != nil {
		return coremetadata.MigrateMetadataSummary{}, err
	}
	summary.AnchorsAdded = missingAnchors
	summary.MemberBaselinesAdded = missingMembers

	formatNeedsWrite := formatPath != "" && existingFormat != nil && existingFormat.Format != expectedRec.Format
	summary.FormatUpdated = formatNeedsWrite
	summary.AlreadyUpToDate = !summary.SchemaChanged && missingAnchors == 0 && missingMembers == 0 && !formatNeedsWrite

	if opts.DryRun {
		return summary, nil
	}

	anchorsAdded, membersAdded, err := s.applySchemaAndBackfillTx(ctx, summary.SchemaChanged)
	if err != nil {
		return coremetadata.MigrateMetadataSummary{}, err
	}
	summary.AnchorsAdded = anchorsAdded
	summary.MemberBaselinesAdded = membersAdded

	if err := s.ValidateSchema(ctx); err != nil {
		return coremetadata.MigrateMetadataSummary{}, err
	}
	if formatNeedsWrite {
		if err := dataformat.WriteDir(opts.StorageRoot, expectedRec); err != nil {
			return coremetadata.MigrateMetadataSummary{}, fmt.Errorf("写入 data-format 失败：%w", err)
		}
	}
	return summary, nil
}

func verifyMigratablePrimaryFormat(existing, expected dataformat.Record) error {
	if existing.Component != expected.Component {
		return fmt.Errorf("%w：data-format 组件为 %q，期望 %q", dataformat.ErrIncompatibleFormat, existing.Component, expected.Component)
	}
	if existing.Format == expected.Format {
		return nil
	}
	diff := dataformat.DiffParts(expected, existing)
	var incompatible []string
	for _, k := range diff {
		if k == dataformat.PartSQLiteSchema {
			continue
		}
		incompatible = append(incompatible, k)
	}
	if len(incompatible) > 0 {
		return fmt.Errorf("%w：data-format 除 %s 外还存在不兼容项（%s），拒绝执行元数据迁移；请备份后执行全新部署",
			dataformat.ErrIncompatibleFormat, dataformat.PartSQLiteSchema, strings.Join(incompatible, ", "))
	}
	return nil
}

func ensureBaseMetadataTablesExist(ctx context.Context, db *sql.DB) error {
	for _, name := range []string{"t_spaces", "t_tags", "t_subject_tags"} {
		ok, err := tableExists(ctx, db, name)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w：元数据库缺少基础表 %s（疑似空库或未初始化），请先使用 moox-storage-cli init 初始化",
				sqlitedb.ErrIncompatibleSchema, name)
		}
	}
	return nil
}

func tableExists(ctx context.Context, db *sql.DB, tableName string) (bool, error) {
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = ?`, tableName).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func countMissingTagHistoryBaselines(ctx context.Context, db *sql.DB, hasHistoryTable bool) (int, int, error) {
	var missingAnchors, missingMembers int
	if !hasHistoryTable {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM t_tags`).Scan(&missingAnchors); err != nil {
			return 0, 0, err
		}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM t_subject_tags`).Scan(&missingMembers); err != nil {
			return 0, 0, err
		}
		return missingAnchors, missingMembers, nil
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM t_tags t
		WHERE NOT EXISTS (
			SELECT 1 FROM t_subject_tag_history h
			WHERE h.c_space_id = t.c_space_id AND h.c_tag_id = t.c_tag_id AND h.c_subject_id = '' AND h.c_event_type = 'anchor'
		)
	`).Scan(&missingAnchors); err != nil {
		return 0, 0, err
	}
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM t_subject_tags m
		WHERE NOT EXISTS (
			SELECT 1 FROM t_subject_tag_history h
			WHERE h.c_space_id = m.c_space_id AND h.c_tag_id = m.c_tag_id AND h.c_subject_id = m.c_subject_id AND h.c_event_type != 'anchor'
		)
	`).Scan(&missingMembers); err != nil {
		return 0, 0, err
	}
	return missingAnchors, missingMembers, nil
}

// applySchemaAndBackfillTx 在单个 BEGIN IMMEDIATE 事务内同步完成增量建表/触发器与基线回填，避免出现半迁移状态。
func (s *Store) applySchemaAndBackfillTx(ctx context.Context, applySchema bool) (int, int, error) {
	nowMS := s.nowUTC().UnixMilli()
	tx, err := beginImmediate(ctx, s.db)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if applySchema {
		if _, err := tx.ExecContext(ctx, storageschema.AllSQL()); err != nil {
			return 0, 0, fmt.Errorf("执行 storage-primary schema 失败：%w", err)
		}
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO t_subject_tag_history (
			c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash, c_ctime
		)
		SELECT t.c_space_id, t.c_tag_id, '', 'anchor', '', ?, 'baseline', '', ?
		FROM t_tags t
		WHERE NOT EXISTS (
			SELECT 1 FROM t_subject_tag_history h
			WHERE h.c_space_id = t.c_space_id AND h.c_tag_id = t.c_tag_id AND h.c_subject_id = '' AND h.c_event_type = 'anchor'
		)
		ORDER BY t.c_space_id, t.c_tag_id
	`, nowMS, nowMS)
	if err != nil {
		return 0, 0, fmt.Errorf("补写标签基线锚点失败：%w", err)
	}
	a, err := res.RowsAffected()
	if err != nil {
		return 0, 0, err
	}

	res, err = tx.ExecContext(ctx, `
		INSERT INTO t_subject_tag_history (
			c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash, c_ctime
		)
		SELECT m.c_space_id, m.c_tag_id, m.c_subject_id, m.c_status, m.c_trading_status, ?, 'baseline', '', ?
		FROM t_subject_tags m
		WHERE NOT EXISTS (
			SELECT 1 FROM t_subject_tag_history h
			WHERE h.c_space_id = m.c_space_id AND h.c_tag_id = m.c_tag_id AND h.c_subject_id = m.c_subject_id AND h.c_event_type != 'anchor'
		)
		ORDER BY m.c_space_id, m.c_tag_id, m.c_subject_id
	`, nowMS, nowMS)
	if err != nil {
		return 0, 0, fmt.Errorf("补写标签成员初始状态失败：%w", err)
	}
	m, err := res.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return int(a), int(m), nil
}

// ListTagHistory 按确定顺序查询标签成员历史事件（含标签级锚点）。
func (s *Store) ListTagHistory(ctx context.Context, query coremetadata.TagHistoryQuery) ([]coremetadata.TagHistoryEvent, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("metadata store is not open")
	}
	var conds []string
	var args []any
	if spaceID := strings.TrimSpace(query.SpaceID); spaceID != "" {
		conds = append(conds, "c_space_id = ?")
		args = append(args, spaceID)
	}
	if tagID := strings.TrimSpace(query.TagID); tagID != "" {
		conds = append(conds, "c_tag_id = ?")
		args = append(args, tagID)
	}
	if query.FromMS > 0 {
		conds = append(conds, "c_effective_at >= ?")
		args = append(args, query.FromMS)
	}
	if query.ToMS > 0 {
		conds = append(conds, "c_effective_at <= ?")
		args = append(args, query.ToMS)
	}
	stmt := `
		SELECT c_id, c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash, c_ctime
		FROM t_subject_tag_history
	`
	if len(conds) > 0 {
		stmt += " WHERE " + strings.Join(conds, " AND ")
	}
	stmt += " ORDER BY c_space_id, c_tag_id, c_effective_at, c_id"

	rows, err := s.queryDB(ctx).QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]coremetadata.TagHistoryEvent, 0)
	for rows.Next() {
		var ev coremetadata.TagHistoryEvent
		if err := rows.Scan(
			&ev.ID,
			&ev.SpaceID,
			&ev.TagID,
			&ev.SubjectID,
			&ev.EventType,
			&ev.TradingStatus,
			&ev.EffectiveAt,
			&ev.Source,
			&ev.EvidenceHash,
			&ev.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ExportTagHistoryJSONL 按确定顺序把标签历史事件导出为 JSONL，供清空重装备份或外部核验。
func (s *Store) ExportTagHistoryJSONL(ctx context.Context, query coremetadata.TagHistoryQuery, w io.Writer) (int, error) {
	if w == nil {
		return 0, errors.New("export writer is nil")
	}
	eventsList, err := s.ListTagHistory(ctx, query)
	if err != nil {
		return 0, err
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, ev := range eventsList {
		if err := enc.Encode(ev); err != nil {
			return 0, err
		}
	}
	return len(eventsList), nil
}

// ImportTagHistoryJSONL 流式读取 JSONL 并幂等导入标签历史事件（支持清空重装回灌与外部历史成分导入/替换）。
func (s *Store) ImportTagHistoryJSONL(ctx context.Context, r io.Reader, opts coremetadata.TagHistoryImportOptions) (coremetadata.TagHistoryImportSummary, error) {
	if s == nil || s.db == nil {
		return coremetadata.TagHistoryImportSummary{}, errors.New("metadata store is not open")
	}
	if r == nil {
		return coremetadata.TagHistoryImportSummary{}, errors.New("import reader is nil")
	}
	explicitEvidence := strings.TrimSpace(opts.EvidenceHash)
	if explicitEvidence != "" {
		if err := validateEvidenceHash(explicitEvidence); err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
	}
	defaultSource := strings.TrimSpace(opts.DefaultSource)
	if defaultSource != "" && !isValidTagHistorySource(defaultSource) {
		return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("非法的默认 source %q", defaultSource)
	}

	hasher := sha256.New()
	tee := io.TeeReader(r, hasher)
	parsed := make([]coremetadata.TagHistoryEvent, 0)
	scanner := bufio.NewScanner(tee)
	scanner.Buffer(make([]byte, 0, 64*1024), maxTagHistoryLineBytes)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev coremetadata.TagHistoryEvent
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&ev); err != nil {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("第 %d 行 JSON 解析失败：%w", lineNo, err)
		}
		if err := ensureEOF(dec); err != nil {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("第 %d 行存在多余内容：%w", lineNo, err)
		}
		ev.SpaceID = strings.TrimSpace(ev.SpaceID)
		ev.TagID = strings.TrimSpace(ev.TagID)
		ev.SubjectID = strings.TrimSpace(ev.SubjectID)
		ev.EventType = strings.TrimSpace(ev.EventType)
		ev.TradingStatus = strings.TrimSpace(ev.TradingStatus)
		ev.Source = strings.TrimSpace(ev.Source)
		ev.EvidenceHash = strings.TrimSpace(ev.EvidenceHash)
		if ev.Source == "" {
			ev.Source = defaultSource
		}
		if opts.Replace && ev.Source != coremetadata.TagHistorySourceImport {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("第 %d 行使用 --replace 时仅允许 source='import'，实际=%q", lineNo, ev.Source)
		}
		parsed = append(parsed, ev)
	}
	if err := scanner.Err(); err != nil {
		return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("读取 JSONL 失败：%w", err)
	}

	inputDigest := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
	defaultEvidence := explicitEvidence
	if defaultEvidence == "" {
		defaultEvidence = inputDigest
	}
	for i := range parsed {
		if parsed[i].EvidenceHash == "" && (parsed[i].Source == coremetadata.TagHistorySourceImport || parsed[i].Source == coremetadata.TagHistorySourceDerived) {
			parsed[i].EvidenceHash = defaultEvidence
		}
		if err := validateTagHistoryEvent(parsed[i]); err != nil {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("第 %d 条事件校验失败：%w", i+1, err)
		}
	}

	var summary coremetadata.TagHistoryImportSummary
	var err error
	if opts.Replace {
		summary, err = s.replaceSourceTagHistoryEvents(ctx, coremetadata.TagHistorySourceImport, parsed, opts.DryRun)
	} else {
		summary, err = s.insertTagHistoryEvents(ctx, parsed, opts.DryRun)
	}
	if err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	summary.ReadRows = len(parsed)
	summary.EvidenceHash = defaultEvidence
	return summary, nil
}

// DeriveTagHistoryFromListing 按外部核验的上市/下架清单 CSV（列：subject_id,listed_at[,delisted_at]）
// 为自动市场标签（如 binance_swap）派生历史成员事件：
//   - 仅写入 t_subject_tag_history，不改动线上 t_subjects 或 t_subject_tags；
//   - 若清单修订导致派生事件集合变化，在同一事务中替换该标签既有 c_source='derived' 行；内容相同时保持幂等不变。
func (s *Store) DeriveTagHistoryFromListing(ctx context.Context, r io.Reader, opts coremetadata.TagHistoryDeriveOptions) (coremetadata.TagHistoryImportSummary, error) {
	if s == nil || s.db == nil {
		return coremetadata.TagHistoryImportSummary{}, errors.New("metadata store is not open")
	}
	if r == nil {
		return coremetadata.TagHistoryImportSummary{}, errors.New("listing reader is nil")
	}
	spaceID := strings.TrimSpace(opts.SpaceID)
	tagID := strings.TrimSpace(opts.TagID)
	if spaceID == "" || tagID == "" {
		return coremetadata.TagHistoryImportSummary{}, errors.New("space_id 和 tag_id 均不能为空")
	}
	explicitEvidence := strings.TrimSpace(opts.EvidenceHash)
	if explicitEvidence != "" {
		if err := validateEvidenceHash(explicitEvidence); err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
	}

	hasher := sha256.New()
	cr := csv.NewReader(io.TeeReader(r, hasher))
	cr.FieldsPerRecord = -1
	header, err := cr.Read()
	if err != nil {
		return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("读取清单表头失败：%w", err)
	}
	colIdx := make(map[string]int, len(header))
	for i, h := range header {
		name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "\ufeff")))
		if name == "" {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("清单表头第 %d 列名为空", i+1)
		}
		if _, dup := colIdx[name]; dup {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("清单表头存在重复列名 %q", name)
		}
		colIdx[name] = i
	}
	subIdx, okSub := colIdx["subject_id"]
	listIdx, okList := colIdx["listed_at"]
	if !okSub || !okList {
		return coremetadata.TagHistoryImportSummary{}, errors.New("上市/下架清单缺少必填列 subject_id 或 listed_at")
	}
	delistIdx, hasDelist := colIdx["delisted_at"]

	type listingEntry struct {
		subjectID  string
		listedAt   int64
		delistedAt int64
	}
	entries := make([]listingEntry, 0)
	seen := make(map[string]struct{})
	minListed := int64(0)
	rowNo := 1
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("读取清单第 %d 行失败：%w", rowNo+1, err)
		}
		rowNo++
		if allCSVFieldsEmpty(rec) {
			continue
		}
		if len(rec) != len(header) {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("清单第 %d 行列数为 %d，与表头列数 %d 不一致", rowNo, len(rec), len(header))
		}
		subjectID := csvField(rec, subIdx)
		if subjectID == "" {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("清单第 %d 行 subject_id 为空", rowNo)
		}
		if _, dup := seen[subjectID]; dup {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("清单第 %d 行存在重复 subject_id %q（同标的退市后重新上市请改用 JSONL import-tag-history）", rowNo, subjectID)
		}
		seen[subjectID] = struct{}{}

		listedAt, err := coremetadata.ParseTagHistoryTimestampMillis(csvField(rec, listIdx))
		if err != nil {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("清单第 %d 行 listed_at 无效：%w", rowNo, err)
		}
		var delistedAt int64
		if hasDelist {
			if rawDelist := csvField(rec, delistIdx); rawDelist != "" {
				delistedAt, err = coremetadata.ParseTagHistoryTimestampMillis(rawDelist)
				if err != nil {
					return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("清单第 %d 行 delisted_at 无效：%w", rowNo, err)
				}
				if delistedAt < listedAt {
					return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("清单第 %d 行 subject_id=%s 的 delisted_at(%d) 早于 listed_at(%d)", rowNo, subjectID, delistedAt, listedAt)
				}
			}
		}
		if minListed == 0 || listedAt < minListed {
			minListed = listedAt
		}
		entries = append(entries, listingEntry{
			subjectID:  subjectID,
			listedAt:   listedAt,
			delistedAt: delistedAt,
		})
	}
	if len(entries) == 0 {
		return coremetadata.TagHistoryImportSummary{}, errors.New("上市/下架清单不包含任何有效标的记录")
	}

	evidenceHash := explicitEvidence
	if evidenceHash == "" {
		evidenceHash = "sha256:" + hex.EncodeToString(hasher.Sum(nil))
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].listedAt != entries[j].listedAt {
			return entries[i].listedAt < entries[j].listedAt
		}
		return entries[i].subjectID < entries[j].subjectID
	})

	anchorAt := opts.AnchorAtMS
	if anchorAt <= 0 {
		anchorAt = minListed
	} else {
		if err := coremetadata.ValidateTagHistoryMillis(anchorAt); err != nil {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("anchor_at 无效：%w", err)
		}
		if anchorAt > minListed {
			return coremetadata.TagHistoryImportSummary{}, fmt.Errorf("anchor_at(%d) 不能晚于清单最早 listed_at(%d)", anchorAt, minListed)
		}
	}

	derived := make([]coremetadata.TagHistoryEvent, 0, 1+len(entries)*2)
	derived = append(derived, coremetadata.TagHistoryEvent{
		SpaceID:       spaceID,
		TagID:         tagID,
		SubjectID:     "",
		EventType:     coremetadata.TagHistoryEventAnchor,
		TradingStatus: "",
		EffectiveAt:   anchorAt,
		Source:        coremetadata.TagHistorySourceDerived,
		EvidenceHash:  evidenceHash,
	})
	for _, entry := range entries {
		derived = append(derived, coremetadata.TagHistoryEvent{
			SpaceID:       spaceID,
			TagID:         tagID,
			SubjectID:     entry.subjectID,
			EventType:     coremetadata.TagHistoryEventActive,
			TradingStatus: coremetadata.TradingStatusTrading,
			EffectiveAt:   entry.listedAt,
			Source:        coremetadata.TagHistorySourceDerived,
			EvidenceHash:  evidenceHash,
		})
		if entry.delistedAt > 0 {
			derived = append(derived, coremetadata.TagHistoryEvent{
				SpaceID:       spaceID,
				TagID:         tagID,
				SubjectID:     entry.subjectID,
				EventType:     coremetadata.TagHistoryEventInactive,
				TradingStatus: coremetadata.TradingStatusDelisted,
				EffectiveAt:   entry.delistedAt,
				Source:        coremetadata.TagHistorySourceDerived,
				EvidenceHash:  evidenceHash,
			})
		}
	}

	sort.SliceStable(derived, func(i, j int) bool {
		if derived[i].EffectiveAt != derived[j].EffectiveAt {
			return derived[i].EffectiveAt < derived[j].EffectiveAt
		}
		iAnchor := derived[i].EventType == coremetadata.TagHistoryEventAnchor
		jAnchor := derived[j].EventType == coremetadata.TagHistoryEventAnchor
		if iAnchor != jAnchor {
			return iAnchor
		}
		if derived[i].SubjectID != derived[j].SubjectID {
			return derived[i].SubjectID < derived[j].SubjectID
		}
		return derived[i].EventType < derived[j].EventType
	})

	summary, err := s.replaceSourceTagHistoryEvents(ctx, coremetadata.TagHistorySourceDerived, derived, opts.DryRun)
	if err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	tagExists, missingInListing, err := s.inspectListingCoverage(ctx, spaceID, tagID, seen)
	if err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	summary.ReadRows = len(entries)
	summary.EvidenceHash = evidenceHash
	summary.TagExists = &tagExists
	summary.ActiveMembersNotInListing = missingInListing
	return summary, nil
}

func (s *Store) inspectListingCoverage(ctx context.Context, spaceID, tagID string, listed map[string]struct{}) (bool, int, error) {
	var tagCnt int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM t_tags WHERE c_space_id = ? AND c_tag_id = ?`, spaceID, tagID).Scan(&tagCnt); err != nil {
		return false, 0, err
	}
	tagExists := tagCnt > 0
	if !tagExists {
		return false, 0, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c_subject_id FROM t_subject_tags WHERE c_space_id = ? AND c_tag_id = ? AND c_status = 'active'`, spaceID, tagID)
	if err != nil {
		return true, 0, err
	}
	defer rows.Close()
	missing := 0
	for rows.Next() {
		var subjectID string
		if err := rows.Scan(&subjectID); err != nil {
			return true, 0, err
		}
		if _, ok := listed[subjectID]; !ok {
			missing++
		}
	}
	if err := rows.Err(); err != nil {
		return true, 0, err
	}
	return true, missing, nil
}

// insertTagHistoryEvents 按多重集计数去重写入事件：
// 先按涉及的 (space_id, tag_id) 一次性加载已有键计数到内存（避免同毫秒大量事件回表 O(N^2)），
// 并在保留同毫秒重复状态切换（如 active -> inactive -> active）的同时保持重跑幂等。
func (s *Store) insertTagHistoryEvents(ctx context.Context, eventsList []coremetadata.TagHistoryEvent, dryRun bool) (coremetadata.TagHistoryImportSummary, error) {
	summary := coremetadata.TagHistoryImportSummary{
		PlannedEvents: len(eventsList),
		DryRun:        dryRun,
	}
	if len(eventsList) == 0 {
		return summary, nil
	}

	spaces, tags := collectSortedScopes(eventsList)
	if dryRun {
		if err := checkSpacesExist(ctx, s.db, spaces); err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
		existingCounts, err := loadTagHistoryKeyCounts(ctx, s.db, tags, "")
		if err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
		toInsert, skipped := diffEventMultiset(eventsList, existingCounts)
		summary.InsertedRows = len(toInsert)
		summary.SkippedDuplicates = skipped
		return summary, nil
	}

	nowMS := s.nowUTC().UnixMilli()
	tx, err := beginImmediate(ctx, s.db)
	if err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := checkSpacesExist(ctx, tx, spaces); err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	existingCounts, err := loadTagHistoryKeyCounts(ctx, tx, tags, "")
	if err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	toInsert, skipped := diffEventMultiset(eventsList, existingCounts)
	for _, ev := range toInsert {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO t_subject_tag_history (
				c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash, c_ctime
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, ev.SpaceID, ev.TagID, ev.SubjectID, ev.EventType, ev.TradingStatus, ev.EffectiveAt, ev.Source, ev.EvidenceHash, nowMS); err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	summary.InsertedRows = len(toInsert)
	summary.SkippedDuplicates = skipped
	return summary, nil
}

// replaceSourceTagHistoryEvents 在单事务内按 (space_id, tag_id, source) 替换历史事件：
// 按 (effective_at, id) 顺序比对既有序列与待写序列，完全一致时保持零改写（幂等）；否则先删该来源旧行再按序写入。
func (s *Store) replaceSourceTagHistoryEvents(ctx context.Context, source string, eventsList []coremetadata.TagHistoryEvent, dryRun bool) (coremetadata.TagHistoryImportSummary, error) {
	summary := coremetadata.TagHistoryImportSummary{
		PlannedEvents: len(eventsList),
		DryRun:        dryRun,
	}
	if len(eventsList) == 0 {
		return summary, nil
	}
	spaces, tags := collectSortedScopes(eventsList)
	plannedByTag := make(map[spaceTagKey][]coremetadata.TagHistoryEvent, len(tags))
	for _, ev := range eventsList {
		k := spaceTagKey{spaceID: ev.SpaceID, tagID: ev.TagID}
		plannedByTag[k] = append(plannedByTag[k], ev)
	}
	for _, tag := range tags {
		// 按生效时间稳定排序，确保同毫秒内输入先后次序保留，同时与 ORDER BY c_effective_at, c_id 读出顺序一致。
		sort.SliceStable(plannedByTag[tag], func(i, j int) bool {
			return plannedByTag[tag][i].EffectiveAt < plannedByTag[tag][j].EffectiveAt
		})
	}

	if dryRun {
		if err := checkSpacesExist(ctx, s.db, spaces); err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
		existingByTag, err := loadTagHistoryKeySequences(ctx, s.db, tags, source)
		if err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
		for _, tag := range tags {
			tagEvents := plannedByTag[tag]
			existingSeq := existingByTag[tag]
			if orderedKeysEqual(tagEvents, existingSeq) {
				summary.SkippedDuplicates += len(tagEvents)
				continue
			}
			summary.ReplacedRows += len(existingSeq)
			summary.InsertedRows += len(tagEvents)
		}
		return summary, nil
	}

	nowMS := s.nowUTC().UnixMilli()
	tx, err := beginImmediate(ctx, s.db)
	if err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := checkSpacesExist(ctx, tx, spaces); err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	existingByTag, err := loadTagHistoryKeySequences(ctx, tx, tags, source)
	if err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	for _, tag := range tags {
		tagEvents := plannedByTag[tag]
		existingSeq := existingByTag[tag]
		if orderedKeysEqual(tagEvents, existingSeq) {
			summary.SkippedDuplicates += len(tagEvents)
			continue
		}
		res, err := tx.ExecContext(ctx, `
			DELETE FROM t_subject_tag_history
			WHERE c_space_id = ? AND c_tag_id = ? AND c_source = ?
		`, tag.spaceID, tag.tagID, source)
		if err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
		deleted, err := res.RowsAffected()
		if err != nil {
			return coremetadata.TagHistoryImportSummary{}, err
		}
		summary.ReplacedRows += int(deleted)
		for _, ev := range tagEvents {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO t_subject_tag_history (
					c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash, c_ctime
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, ev.SpaceID, ev.TagID, ev.SubjectID, ev.EventType, ev.TradingStatus, ev.EffectiveAt, ev.Source, ev.EvidenceHash, nowMS); err != nil {
				return coremetadata.TagHistoryImportSummary{}, err
			}
			summary.InsertedRows++
		}
	}
	if err := tx.Commit(); err != nil {
		return coremetadata.TagHistoryImportSummary{}, err
	}
	return summary, nil
}

func collectSortedScopes(eventsList []coremetadata.TagHistoryEvent) ([]string, []spaceTagKey) {
	spaceSet := make(map[string]struct{})
	tagSet := make(map[spaceTagKey]struct{})
	for _, ev := range eventsList {
		spaceSet[ev.SpaceID] = struct{}{}
		tagSet[spaceTagKey{spaceID: ev.SpaceID, tagID: ev.TagID}] = struct{}{}
	}
	spaces := make([]string, 0, len(spaceSet))
	for sp := range spaceSet {
		spaces = append(spaces, sp)
	}
	sort.Strings(spaces)

	tags := make([]spaceTagKey, 0, len(tagSet))
	for tk := range tagSet {
		tags = append(tags, tk)
	}
	sort.Slice(tags, func(i, j int) bool {
		if tags[i].spaceID != tags[j].spaceID {
			return tags[i].spaceID < tags[j].spaceID
		}
		return tags[i].tagID < tags[j].tagID
	})
	return spaces, tags
}

func checkSpacesExist(ctx context.Context, db queryRower, spaces []string) error {
	for _, spaceID := range spaces {
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM t_spaces WHERE c_space_id = ?`, spaceID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return fmt.Errorf("空间 %q 不存在，无法导入标签历史", spaceID)
		}
	}
	return nil
}

func loadTagHistoryKeyCounts(ctx context.Context, db readDB, tags []spaceTagKey, source string) (map[tagHistoryKey]int, error) {
	counts := make(map[tagHistoryKey]int)
	for _, tag := range tags {
		var rows *sql.Rows
		var err error
		if source != "" {
			rows, err = db.QueryContext(ctx, `
				SELECT c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash
				FROM t_subject_tag_history
				WHERE c_space_id = ? AND c_tag_id = ? AND c_source = ?
			`, tag.spaceID, tag.tagID, source)
		} else {
			rows, err = db.QueryContext(ctx, `
				SELECT c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash
				FROM t_subject_tag_history
				WHERE c_space_id = ? AND c_tag_id = ?
			`, tag.spaceID, tag.tagID)
		}
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k tagHistoryKey
			if err := rows.Scan(&k.spaceID, &k.tagID, &k.subjectID, &k.eventType, &k.tradingStatus, &k.effectiveAt, &k.source, &k.evidenceHash); err != nil {
				_ = rows.Close()
				return nil, err
			}
			counts[k]++
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return counts, nil
}

func diffEventMultiset(eventsList []coremetadata.TagHistoryEvent, existing map[tagHistoryKey]int) ([]coremetadata.TagHistoryEvent, int) {
	remaining := make(map[tagHistoryKey]int, len(existing))
	for k, v := range existing {
		remaining[k] = v
	}
	toInsert := make([]coremetadata.TagHistoryEvent, 0, len(eventsList))
	skipped := 0
	for _, ev := range eventsList {
		k := makeTagHistoryKey(ev)
		if remaining[k] > 0 {
			remaining[k]--
			skipped++
			continue
		}
		toInsert = append(toInsert, ev)
	}
	return toInsert, skipped
}

func loadTagHistoryKeySequences(ctx context.Context, db readDB, tags []spaceTagKey, source string) (map[spaceTagKey][]tagHistoryKey, error) {
	out := make(map[spaceTagKey][]tagHistoryKey, len(tags))
	for _, tag := range tags {
		rows, err := db.QueryContext(ctx, `
			SELECT c_space_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash
			FROM t_subject_tag_history
			WHERE c_space_id = ? AND c_tag_id = ? AND c_source = ?
			ORDER BY c_effective_at, c_id
		`, tag.spaceID, tag.tagID, source)
		if err != nil {
			return nil, err
		}
		seq := make([]tagHistoryKey, 0)
		for rows.Next() {
			var k tagHistoryKey
			if err := rows.Scan(&k.spaceID, &k.tagID, &k.subjectID, &k.eventType, &k.tradingStatus, &k.effectiveAt, &k.source, &k.evidenceHash); err != nil {
				_ = rows.Close()
				return nil, err
			}
			seq = append(seq, k)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		out[tag] = seq
	}
	return out, nil
}

func orderedKeysEqual(eventsList []coremetadata.TagHistoryEvent, existing []tagHistoryKey) bool {
	if len(eventsList) != len(existing) {
		return false
	}
	for i, ev := range eventsList {
		if makeTagHistoryKey(ev) != existing[i] {
			return false
		}
	}
	return true
}

func validateTagHistoryEvent(ev coremetadata.TagHistoryEvent) error {
	if ev.SpaceID == "" {
		return errors.New("space_id 不能为空")
	}
	if ev.TagID == "" {
		return errors.New("tag_id 不能为空")
	}
	if err := coremetadata.ValidateTagHistoryMillis(ev.EffectiveAt); err != nil {
		return fmt.Errorf("effective_at 无效：%w", err)
	}
	if !isValidTagHistorySource(ev.Source) {
		return fmt.Errorf("非法 source %q", ev.Source)
	}
	if ev.EvidenceHash != "" {
		if err := validateEvidenceHash(ev.EvidenceHash); err != nil {
			return err
		}
	}
	switch ev.EventType {
	case coremetadata.TagHistoryEventAnchor:
		if ev.SubjectID != "" || ev.TradingStatus != "" {
			return errors.New("anchor 事件的 subject_id 与 trading_status 必须为空")
		}
	case coremetadata.TagHistoryEventActive, coremetadata.TagHistoryEventInactive, coremetadata.TagHistoryEventRemoved:
		if ev.SubjectID == "" {
			return fmt.Errorf("%s 事件的 subject_id 不能为空", ev.EventType)
		}
		if !coremetadata.ValidTradingStatus(ev.TradingStatus) {
			return fmt.Errorf("非法 trading_status %q", ev.TradingStatus)
		}
	default:
		return fmt.Errorf("非法 event_type %q", ev.EventType)
	}
	return nil
}

func validateEvidenceHash(hash string) error {
	const prefix = "sha256:"
	if !strings.HasPrefix(hash, prefix) {
		return fmt.Errorf("evidence_hash 须以 %q 开头，实际=%q", prefix, hash)
	}
	hexPart := strings.TrimPrefix(hash, prefix)
	if len(hexPart) != 64 {
		return fmt.Errorf("evidence_hash 须为 64 位十六进制 SHA-256，实际长度=%d", len(hexPart))
	}
	for _, r := range hexPart {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return fmt.Errorf("evidence_hash 含非法字符（仅允许小写十六进制）：%q", hash)
		}
	}
	return nil
}

func isValidTagHistorySource(source string) bool {
	switch source {
	case coremetadata.TagHistorySourceLiveTrigger,
		coremetadata.TagHistorySourceBaseline,
		coremetadata.TagHistorySourceDerived,
		coremetadata.TagHistorySourceImport:
		return true
	default:
		return false
	}
}

func ensureEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return errors.New("单行包含多个 JSON 对象")
}

func csvField(rec []string, idx int) string {
	if idx < 0 || idx >= len(rec) {
		return ""
	}
	return strings.TrimSpace(rec[idx])
}

func allCSVFieldsEmpty(rec []string) bool {
	for _, f := range rec {
		if strings.TrimSpace(f) != "" {
			return false
		}
	}
	return true
}
