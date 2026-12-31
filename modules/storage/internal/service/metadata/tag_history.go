package metadata

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 标签历史事件类型与来源常量（与 modules/storage/schema/metadata.sql 约束一致）。
const (
	TagHistoryEventAnchor   = "anchor"
	TagHistoryEventActive   = "active"
	TagHistoryEventInactive = "inactive"
	TagHistoryEventRemoved  = "removed"

	TagHistorySourceLiveTrigger = "live_trigger"
	TagHistorySourceBaseline    = "baseline"
	TagHistorySourceDerived     = "derived"
	TagHistorySourceImport      = "import"

	// MinTagHistoryUnixMilli 与 MaxTagHistoryUnixMilli 限定整数时间戳为 12~13 位 Unix 毫秒（1973-03 ~ 2286-11），
	// 覆盖 A 股 1990 年及全部加密标的，同时拦截 8 位 YYYYMMDD、10 位 Unix 秒与 16/19 位微/纳秒误传。
	MinTagHistoryUnixMilli int64 = 100_000_000_000
	MaxTagHistoryUnixMilli int64 = 9_999_999_999_999
)

// ParseTagHistoryTimestampMillis 解析标签历史生效时间（支持 12~13 位 Unix 毫秒整数、RFC3339 或 UTC YYYY-MM-DD 零点）。
func ParseTagHistoryTimestampMillis(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, errors.New("时间戳不能为空")
	}
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if err := ValidateTagHistoryMillis(ms); err != nil {
			return 0, err
		}
		return ms, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			ms := t.UTC().UnixMilli()
			if err := ValidateTagHistoryMillis(ms); err != nil {
				return 0, fmt.Errorf("日期 %s 超出有效范围：%w", raw, err)
			}
			return ms, nil
		}
	}
	return 0, fmt.Errorf("无法解析时间戳 %q（支持 12~13 位 Unix 毫秒、RFC3339 或 UTC YYYY-MM-DD）", raw)
}

// ParseOptionalTagHistoryTimestampMillis 在输入为空串时返回 0，否则按 ParseTagHistoryTimestampMillis 解析。
func ParseOptionalTagHistoryTimestampMillis(raw string) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	return ParseTagHistoryTimestampMillis(raw)
}

// ValidateTagHistoryMillis 校验 Unix 毫秒时间戳处于合理量级，避免秒/微秒/纳秒或 YYYYMMDD 静默写入。
func ValidateTagHistoryMillis(ms int64) error {
	if ms < MinTagHistoryUnixMilli {
		return fmt.Errorf("时间戳 %d 小于毫秒下限 %d（疑似秒级时间戳或 YYYYMMDD，请改用 13 位 Unix 毫秒或 RFC3339）", ms, MinTagHistoryUnixMilli)
	}
	if ms > MaxTagHistoryUnixMilli {
		return fmt.Errorf("时间戳 %d 超过毫秒上限 %d（疑似微秒或纳秒时间戳，请改用 13 位 Unix 毫秒）", ms, MaxTagHistoryUnixMilli)
	}
	return nil
}

// TagHistoryEvent 表示 t_subject_tag_history 中的一条标签成员历史事件（或标签级锚点）。
type TagHistoryEvent struct {
	ID            int64  `json:"-"`
	SpaceID       string `json:"space_id"`
	TagID         string `json:"tag_id"`
	SubjectID     string `json:"subject_id"`
	EventType     string `json:"event_type"`
	TradingStatus string `json:"trading_status"`
	EffectiveAt   int64  `json:"effective_at"`
	Source        string `json:"source"`
	EvidenceHash  string `json:"evidence_hash"`
	CreatedAt     int64  `json:"-"`
}

// TagHistoryQuery 定义按空间、标签与生效时间区间查询历史事件的条件。
type TagHistoryQuery struct {
	SpaceID string
	TagID   string
	FromMS  int64 // Unix 毫秒，含下界；<= 0 不限
	ToMS    int64 // Unix 毫秒，含上界；<= 0 不限
}

// TagHistoryImportOptions 控制 JSONL 历史事件导入行为。
type TagHistoryImportOptions struct {
	// DefaultSource 为空时要求每行自带合法 source；非空时为缺省 source 的行填充。
	DefaultSource string
	// EvidenceHash 非空时覆盖缺失 evidence_hash 的外部导入行（source 为 import/derived）；为空时自动使用输入流 SHA-256。
	EvidenceHash string
	// Replace 为真时仅替换输入文件涉及标签下既有 c_source='import' 的历史行（要求输入行全部为 source='import'），用于修订外部成分清单。
	Replace bool
	DryRun  bool
}

// TagHistoryImportSummary 汇总历史事件导入或派生重建的结果。
type TagHistoryImportSummary struct {
	ReadRows                  int    `json:"read_rows"`
	PlannedEvents             int    `json:"planned_events"`
	ReplacedRows              int    `json:"replaced_rows,omitempty"`
	InsertedRows              int    `json:"inserted_rows"`
	SkippedDuplicates         int    `json:"skipped_duplicates"`
	EvidenceHash              string `json:"evidence_hash,omitempty"`
	TagExists                 *bool  `json:"tag_exists,omitempty"`
	ActiveMembersNotInListing int    `json:"active_members_not_in_listing,omitempty"`
	DryRun                    bool   `json:"dry_run"`
}

// TagHistoryDeriveOptions 定义按外部上市/下架清单派生自动标签历史的参数。
type TagHistoryDeriveOptions struct {
	SpaceID      string
	TagID        string
	AnchorAtMS   int64  // Unix 毫秒；<= 0 时取清单中最早的 listed_at；不得晚于最早 listed_at
	EvidenceHash string // 可选；为空时按输入清单内容计算 sha256:<hex>
	DryRun       bool
}

// MigrateMetadataOptions 定义 storage-primary 元数据库迁移参数。
type MigrateMetadataOptions struct {
	StorageRoot string
	PebbleDir   string
	DryRun      bool
}

// MigrateMetadataSummary 记录元数据迁移与基线回填的检查或执行结果。
type MigrateMetadataSummary struct {
	DBPath               string `json:"db_path"`
	FormatPath           string `json:"format_path,omitempty"`
	SchemaChanged        bool   `json:"schema_changed"`
	FormatUpdated        bool   `json:"format_updated"`
	AlreadyUpToDate      bool   `json:"already_up_to_date"`
	AnchorsAdded         int    `json:"anchors_added"`
	MemberBaselinesAdded int    `json:"member_baselines_added"`
	OldFormat            string `json:"old_format,omitempty"`
	NewFormat            string `json:"new_format,omitempty"`
	DryRun               bool   `json:"dry_run"`
}
