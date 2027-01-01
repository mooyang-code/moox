package snapshotexport

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/snapshot"
	"github.com/mooyang-code/moox/packages/sqlitedb"
)

const (
	minTagHistoryUnixMilli int64 = 100_000_000_000
	maxTagHistoryUnixMilli int64 = 9_999_999_999_999
)

// MetadataDataset 描述元数据中登记的一个数据集。
type MetadataDataset struct {
	DatasetID       string
	Frequency       string
	Alignment       string
	Calendar        string
	SubjectTags     []string
	MarketType      string
	Columns         []snapshot.ColumnSchema
	DisabledColumns map[string]bool
}

// MetadataSubject 描述元数据中登记的一个标的及其属性。
type MetadataSubject struct {
	SubjectID  string
	Status     string
	CreatedAt  int64
	Market     string
	ListedAt   *int64
	DelistedAt *int64
}

// MetadataTag 描述元数据中登记的一个标签。
type MetadataTag struct {
	TagID      string
	Mode       string
	MarketType string
	CreatedAt  int64
}

// MetadataTagMember 描述 t_subject_tags 中当前在册/失效成员状态。
type MetadataTagMember struct {
	TagID         string
	SubjectID     string
	Status        string
	InactiveAt    int64
	TradingStatus string
}

// MetadataBundle 汇总离线或远端读取到的空间、数据集、标的、标签与点时标签历史元数据。
type MetadataBundle struct {
	SpaceID          string
	SpaceMarket      string
	Datasets         map[string]MetadataDataset
	Subjects         map[string]MetadataSubject
	Tags             map[string]MetadataTag
	TagMembers       []MetadataTagMember
	TagHistory       []snapshot.TagPITRow
	HasHistorySource bool
}

// NewEmptyMetadataBundle 返回空元数据集合。
func NewEmptyMetadataBundle(spaceID string) *MetadataBundle {
	return &MetadataBundle{
		SpaceID:  spaceID,
		Datasets: map[string]MetadataDataset{},
		Subjects: map[string]MetadataSubject{},
		Tags:     map[string]MetadataTag{},
	}
}

// LoadMetadataFromSQLite 以只读模式（query_only=1）从 Storage 元数据库读取指定空间的全部相关元数据。
func LoadMetadataFromSQLite(ctx context.Context, dbPath, spaceID string) (*MetadataBundle, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("metadata-db 路径不能为空")
	}
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("检查 metadata-db %s 失败：%w", dbPath, err)
	}
	db, err := sqlitedb.OpenSQL(sqlitedb.Options{
		Path:          dbPath,
		ReadOnly:      true,
		SkipCreateDir: true,
	})
	if err != nil {
		return nil, fmt.Errorf("以只读模式打开 metadata-db %s 失败：%w", dbPath, err)
	}
	defer db.Close()

	bundle := NewEmptyMetadataBundle(spaceID)

	// 1. Space
	var spaceJSON string
	if err := db.QueryRowContext(ctx, `SELECT c_item_json FROM t_spaces WHERE c_space_id = ?`, spaceID).Scan(&spaceJSON); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("读取空间 %s 元数据失败：%w", spaceID, err)
		}
	} else {
		var sp struct {
			Market string `json:"market"`
		}
		if json.Unmarshal([]byte(spaceJSON), &sp) == nil {
			bundle.SpaceMarket = strings.TrimSpace(sp.Market)
		}
	}

	// 2. Tags
	tagRows, err := db.QueryContext(ctx, `SELECT c_tag_id, c_mode, c_ctime, c_item_json FROM t_tags WHERE c_space_id = ? ORDER BY c_tag_id`, spaceID)
	if err != nil {
		return nil, fmt.Errorf("读取标签表失败：%w", err)
	}
	for tagRows.Next() {
		var tagID, mode, raw string
		var ctime int64
		if err := tagRows.Scan(&tagID, &mode, &ctime, &raw); err != nil {
			_ = tagRows.Close()
			return nil, fmt.Errorf("扫描标签行失败：%w", err)
		}
		var item struct {
			Attributes map[string]string `json:"attributes"`
		}
		_ = json.Unmarshal([]byte(raw), &item)
		bundle.Tags[tagID] = MetadataTag{
			TagID:      tagID,
			Mode:       mode,
			MarketType: strings.TrimSpace(item.Attributes["market_type"]),
			CreatedAt:  ctime,
		}
	}
	if err := tagRows.Err(); err != nil {
		_ = tagRows.Close()
		return nil, fmt.Errorf("遍历标签表失败：%w", err)
	}
	_ = tagRows.Close()

	// 3. Datasets & Columns
	dsRows, err := db.QueryContext(ctx, `SELECT c_dataset_id, c_freq, c_item_json, c_subject_tags_json FROM t_datasets WHERE c_space_id = ? ORDER BY c_dataset_id`, spaceID)
	if err != nil {
		return nil, fmt.Errorf("读取数据集表失败：%w", err)
	}
	for dsRows.Next() {
		var dsID, freq, rawItem, rawTags string
		if err := dsRows.Scan(&dsID, &freq, &rawItem, &rawTags); err != nil {
			_ = dsRows.Close()
			return nil, fmt.Errorf("扫描数据集行失败：%w", err)
		}
		var item struct {
			Alignment  string            `json:"alignment"`
			Attributes map[string]string `json:"attributes"`
		}
		_ = json.Unmarshal([]byte(rawItem), &item)
		var tags []string
		_ = json.Unmarshal([]byte(rawTags), &tags)
		sort.Strings(tags)
		marketType := strings.TrimSpace(item.Attributes["market_type"])
		if marketType == "" {
			marketType = InferMarketFromTags(spaceID, tags, bundle.Tags, bundle.SpaceMarket)
		}
		bundle.Datasets[dsID] = MetadataDataset{
			DatasetID:       dsID,
			Frequency:       strings.TrimSpace(freq),
			Alignment:       strings.TrimSpace(item.Alignment),
			Calendar:        strings.TrimSpace(item.Attributes["calendar"]),
			SubjectTags:     tags,
			MarketType:      marketType,
			DisabledColumns: map[string]bool{},
		}
	}
	if err := dsRows.Err(); err != nil {
		_ = dsRows.Close()
		return nil, fmt.Errorf("遍历数据集表失败：%w", err)
	}
	_ = dsRows.Close()

	colRows, err := db.QueryContext(ctx, `SELECT c_dataset_id, c_column_name, c_status, c_item_json FROM t_dataset_columns WHERE c_space_id = ? ORDER BY c_dataset_id, c_column_name`, spaceID)
	if err != nil {
		return nil, fmt.Errorf("读取数据集列表失败：%w", err)
	}
	for colRows.Next() {
		var dsID, colName, status, raw string
		if err := colRows.Scan(&dsID, &colName, &status, &raw); err != nil {
			_ = colRows.Close()
			return nil, fmt.Errorf("扫描数据集列失败：%w", err)
		}
		ds, ok := bundle.Datasets[dsID]
		if !ok {
			continue
		}
		if status != "" && status != "active" {
			if ds.DisabledColumns == nil {
				ds.DisabledColumns = map[string]bool{}
			}
			ds.DisabledColumns[colName] = true
			bundle.Datasets[dsID] = ds
			continue
		}
		colSchema := parseDatasetColumnJSON(colName, raw)
		ds.Columns = append(ds.Columns, colSchema)
		bundle.Datasets[dsID] = ds
	}
	if err := colRows.Err(); err != nil {
		_ = colRows.Close()
		return nil, fmt.Errorf("遍历数据集列表失败：%w", err)
	}
	_ = colRows.Close()

	// 4. Subjects
	subjRows, err := db.QueryContext(ctx, `SELECT c_subject_id, c_status, c_ctime, c_item_json FROM t_subjects WHERE c_space_id = ? ORDER BY c_subject_id`, spaceID)
	if err != nil {
		return nil, fmt.Errorf("读取标的表失败：%w", err)
	}
	for subjRows.Next() {
		var subjID, status, raw string
		var ctime int64
		if err := subjRows.Scan(&subjID, &status, &ctime, &raw); err != nil {
			_ = subjRows.Close()
			return nil, fmt.Errorf("扫描标的行失败：%w", err)
		}
		var item struct {
			Attributes map[string]string `json:"attributes"`
		}
		_ = json.Unmarshal([]byte(raw), &item)
		bundle.Subjects[subjID] = parseMetadataSubject(subjID, status, ctime, item.Attributes)
	}
	if err := subjRows.Err(); err != nil {
		_ = subjRows.Close()
		return nil, fmt.Errorf("遍历标的表失败：%w", err)
	}
	_ = subjRows.Close()

	// 5. Subject tags (current snapshot)
	memRows, err := db.QueryContext(ctx, `SELECT c_tag_id, c_subject_id, c_status, c_inactive_at, c_trading_status FROM t_subject_tags WHERE c_space_id = ? ORDER BY c_tag_id, c_subject_id`, spaceID)
	if err != nil {
		return nil, fmt.Errorf("读取标签成员表失败：%w", err)
	}
	for memRows.Next() {
		var m MetadataTagMember
		if err := memRows.Scan(&m.TagID, &m.SubjectID, &m.Status, &m.InactiveAt, &m.TradingStatus); err != nil {
			_ = memRows.Close()
			return nil, fmt.Errorf("扫描标签成员行失败：%w", err)
		}
		bundle.TagMembers = append(bundle.TagMembers, m)
	}
	if err := memRows.Err(); err != nil {
		_ = memRows.Close()
		return nil, fmt.Errorf("遍历标签成员表失败：%w", err)
	}
	_ = memRows.Close()

	// 6. Tag PIT history (if table exists in metadata DB)
	var hasHistTable int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = 't_subject_tag_history'`).Scan(&hasHistTable); err != nil {
		return nil, fmt.Errorf("检查 t_subject_tag_history 表失败：%w", err)
	}
	if hasHistTable > 0 {
		bundle.HasHistorySource = true
		histRows, err := db.QueryContext(ctx, `
			SELECT c_id, c_tag_id, c_subject_id, c_event_type, c_trading_status, c_effective_at, c_source, c_evidence_hash
			FROM t_subject_tag_history
			WHERE c_space_id = ?
			ORDER BY c_effective_at, c_id
		`, spaceID)
		if err != nil {
			return nil, fmt.Errorf("读取 t_subject_tag_history 失败：%w", err)
		}
		for histRows.Next() {
			var ev snapshot.TagPITRow
			if err := histRows.Scan(&ev.CID, &ev.TagID, &ev.SubjectID, &ev.EventType, &ev.TradingStatus, &ev.EffectiveAt, &ev.Source, &ev.EvidenceHash); err != nil {
				_ = histRows.Close()
				return nil, fmt.Errorf("扫描标签历史事件失败：%w", err)
			}
			bundle.TagHistory = append(bundle.TagHistory, ev)
		}
		if err := histRows.Err(); err != nil {
			_ = histRows.Close()
			return nil, fmt.Errorf("遍历标签历史事件失败：%w", err)
		}
		_ = histRows.Close()
	}

	return bundle, nil
}

// LoadTagHistoryJSONL 从 moox-storage-cli export-tag-history 产出的 JSONL 文件读取指定空间的标签历史事件，
// 并按输入文件顺序赋单调递增的合成 c_id，保持同毫秒事件次序确定。
func LoadTagHistoryJSONL(path, spaceID string) ([]snapshot.TagPITRow, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开标签历史文件 %s 失败：%w", path, err)
	}
	defer file.Close()

	var out []snapshot.TagPITRow
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var lineNo int64
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec struct {
			SpaceID       string `json:"space_id"`
			TagID         string `json:"tag_id"`
			SubjectID     string `json:"subject_id"`
			EventType     string `json:"event_type"`
			TradingStatus string `json:"trading_status"`
			EffectiveAt   int64  `json:"effective_at"`
			Source        string `json:"source"`
			EvidenceHash  string `json:"evidence_hash"`
		}
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			return nil, fmt.Errorf("%s 第 %d 行 JSON 解析失败：%w", path, lineNo, err)
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s 第 %d 行存在多余内容", path, lineNo)
		}
		rec.SpaceID = strings.TrimSpace(rec.SpaceID)
		rec.TagID = strings.TrimSpace(rec.TagID)
		rec.SubjectID = strings.TrimSpace(rec.SubjectID)
		rec.EventType = strings.TrimSpace(rec.EventType)
		rec.TradingStatus = strings.TrimSpace(rec.TradingStatus)
		rec.Source = strings.TrimSpace(rec.Source)
		rec.EvidenceHash = strings.TrimSpace(rec.EvidenceHash)
		if rec.SpaceID == "" {
			return nil, fmt.Errorf("%s 第 %d 行缺少 space_id", path, lineNo)
		}
		if rec.SpaceID != spaceID {
			continue
		}
		row := snapshot.TagPITRow{
			CID:           lineNo,
			TagID:         rec.TagID,
			SubjectID:     rec.SubjectID,
			EffectiveAt:   rec.EffectiveAt,
			EventType:     rec.EventType,
			TradingStatus: rec.TradingStatus,
			Source:        rec.Source,
			EvidenceHash:  rec.EvidenceHash,
		}
		if err := validateTagPITRow(row); err != nil {
			return nil, fmt.Errorf("%s 第 %d 行校验失败：%w", path, lineNo, err)
		}
		out = append(out, row)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("读取标签历史文件 %s 失败：%w", path, err)
	}
	return out, nil
}

func validateTagPITRow(ev snapshot.TagPITRow) error {
	if ev.TagID == "" {
		return errors.New("tag_id 不能为空")
	}
	if ev.EffectiveAt < minTagHistoryUnixMilli || ev.EffectiveAt > maxTagHistoryUnixMilli {
		return fmt.Errorf("effective_at=%d 超出 12~13 位 Unix 毫秒范围 [%d, %d]（拒绝 0、秒级、YYYYMMDD 或微/纳秒时间戳）",
			ev.EffectiveAt, minTagHistoryUnixMilli, maxTagHistoryUnixMilli)
	}
	switch ev.Source {
	case "live_trigger", "baseline", "derived", "import":
	default:
		return fmt.Errorf("非法 source %q", ev.Source)
	}
	switch ev.EventType {
	case "anchor":
		if ev.SubjectID != "" || ev.TradingStatus != "" {
			return errors.New("anchor 事件的 subject_id 与 trading_status 必须为空")
		}
	case "active", "inactive", "removed":
		if ev.SubjectID == "" {
			return fmt.Errorf("%s 事件缺少 subject_id", ev.EventType)
		}
		switch ev.TradingStatus {
		case "trading", "suspended", "delisted":
		default:
			return fmt.Errorf("%s 事件的 trading_status=%q 非法", ev.EventType, ev.TradingStatus)
		}
	default:
		return fmt.Errorf("非法 event_type %q", ev.EventType)
	}
	if ev.EvidenceHash != "" {
		const prefix = "sha256:"
		if !strings.HasPrefix(ev.EvidenceHash, prefix) {
			return fmt.Errorf("evidence_hash 须以 %q 开头，实际=%q", prefix, ev.EvidenceHash)
		}
		hexPart := strings.TrimPrefix(ev.EvidenceHash, prefix)
		if len(hexPart) != 64 {
			return fmt.Errorf("evidence_hash 须为 64 位十六进制 SHA-256，实际长度=%d", len(hexPart))
		}
		for i := 0; i < len(hexPart); i++ {
			c := hexPart[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return fmt.Errorf("evidence_hash 含非法字符（仅允许小写十六进制）：%q", ev.EvidenceHash)
			}
		}
	}
	return nil
}

// ParseMetadataSubject 从标的属性 map 解析上市/退市时间与市场信息（供远端 RPC 装配复用）。
func ParseMetadataSubject(subjectID, status string, createdAt int64, attrs map[string]string) MetadataSubject {
	return parseMetadataSubject(subjectID, status, createdAt, attrs)
}

func parseMetadataSubject(subjectID, status string, createdAt int64, attrs map[string]string) MetadataSubject {
	sub := MetadataSubject{
		SubjectID: subjectID,
		Status:    status,
		CreatedAt: createdAt,
		Market:    strings.TrimSpace(attrs["market"]),
	}
	for _, key := range []string{"listed_at", "list_date"} {
		if raw := strings.TrimSpace(attrs[key]); raw != "" {
			if ms, ok := parseOptionalMillis(raw); ok {
				sub.ListedAt = &ms
				break
			}
		}
	}
	for _, key := range []string{"delisted_at", "delist_date", "delist_at"} {
		if raw := strings.TrimSpace(attrs[key]); raw != "" {
			if ms, ok := parseOptionalMillis(raw); ok {
				sub.DelistedAt = &ms
				break
			}
		}
	}
	return sub
}

func parseOptionalMillis(raw string) (int64, bool) {
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if ms >= 100_000_000_000 && ms <= 9_999_999_999_999 {
			return ms, true
		}
		if ms >= 100_000_000 && ms < 100_000_000_000 {
			return ms * 1000, true
		}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().UnixMilli(), true
		}
	}
	return 0, false
}

func parseDatasetColumnJSON(colName, raw string) snapshot.ColumnSchema {
	var item struct {
		ValueType  any               `json:"value_type"`
		ValueType2 any               `json:"valueType"`
		Attributes map[string]string `json:"attributes"`
	}
	_ = json.Unmarshal([]byte(raw), &item)
	colType := parseProtoFieldValueType(item.ValueType)
	if colType == "" {
		colType = parseProtoFieldValueType(item.ValueType2)
	}
	if colType == "" {
		colType = snapshot.ColumnTypeDouble
	}
	return snapshot.ColumnSchema{
		Name: colName,
		Type: colType,
		Fill: panel.ResolveFillRule(colName, item.Attributes["fill"]),
	}
}

func parseProtoFieldValueType(v any) snapshot.ColumnType {
	switch val := v.(type) {
	case string:
		s := strings.ToUpper(strings.TrimSpace(val))
		switch s {
		case "FIELD_VALUE_TYPE_DOUBLE", "DOUBLE":
			return snapshot.ColumnTypeDouble
		case "FIELD_VALUE_TYPE_INT", "INT", "INT64":
			return snapshot.ColumnTypeInt
		case "FIELD_VALUE_TYPE_BOOL", "BOOL":
			return snapshot.ColumnTypeBool
		case "FIELD_VALUE_TYPE_STRING", "STRING":
			return snapshot.ColumnTypeString
		case "FIELD_VALUE_TYPE_TIME", "TIME":
			return snapshot.ColumnTypeTime
		case "FIELD_VALUE_TYPE_JSON", "JSON":
			return snapshot.ColumnTypeJSON
		case "FIELD_VALUE_TYPE_BYTES", "BYTES":
			return snapshot.ColumnTypeBytes
		}
	case float64:
		// proto3 enum numeric values in storage/proto/common.proto
		switch int(val) {
		case 1:
			return snapshot.ColumnTypeString
		case 2:
			return snapshot.ColumnTypeInt
		case 3:
			return snapshot.ColumnTypeDouble
		case 4:
			return snapshot.ColumnTypeBool
		case 5:
			return snapshot.ColumnTypeTime
		case 6:
			return snapshot.ColumnTypeJSON
		case 7:
			return snapshot.ColumnTypeBytes
		}
	}
	return ""
}

// InferMarketFromTags 按标签 market_type、空间市场与规范空间 ID 统一推导规范市场标识（本地与远端模式共用）。
func InferMarketFromTags(spaceID string, tags []string, metaTags map[string]MetadataTag, spaceMarket string) string {
	for _, tid := range tags {
		if t, ok := metaTags[tid]; ok && t.MarketType != "" {
			return t.MarketType
		}
	}
	switch strings.ToLower(strings.TrimSpace(spaceMarket)) {
	case "cn", "hk", "us", "equity":
		return "equity"
	case "crypto":
		return "crypto"
	default:
		if spaceMarket != "" {
			return strings.ToLower(strings.TrimSpace(spaceMarket))
		}
	}
	switch strings.ToLower(strings.TrimSpace(spaceID)) {
	case "stockcn", "stockhk", "stockus":
		return "equity"
	case "crypto":
		return "crypto"
	default:
		return "default"
	}
}

// InferAlignment 在归档 dataset.json 与元数据未显式给出 alignment 时，按日历属性、空间与市场推导默认对齐方式。
func InferAlignment(spaceID, marketType, spaceMarket, calendarAttr string) string {
	if cal := strings.ToLower(strings.TrimSpace(calendarAttr)); cal != "" {
		if cal == "crypto" || cal == "crypto_24x7" || cal == "epoch_utc" {
			return "epoch_utc"
		}
		return "session"
	}
	switch strings.ToLower(strings.TrimSpace(spaceID)) {
	case "stockcn", "stockhk", "stockus":
		return "session"
	}
	switch strings.ToLower(strings.TrimSpace(marketType)) {
	case "equity":
		return "session"
	}
	switch strings.ToLower(strings.TrimSpace(spaceMarket)) {
	case "cn", "hk", "us", "equity":
		return "session"
	}
	return "epoch_utc"
}
