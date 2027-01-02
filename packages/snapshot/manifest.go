// Package snapshot 定义 MooX 不可变多频率研究快照的格式契约、确定性纯 Go Parquet 读写器、
// 点时（PIT）标签状态计算、物理终审切分裁剪与 SHA-256 完整性校验，供 moox-cli 与外部离线研究平台共用。
package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mooyang-code/moox/packages/factorexpr/panel"
)

const (
	// SchemaVersion 是快照目录 manifest.json 的当前格式版本号。
	SchemaVersion = 1

	ManifestFileName = "manifest.json"
	UniverseFileName = "universe.parquet"
	TradableFileName = "tradable.parquet"
	TagsPITFileName  = "tags_pit.parquet"
)

// ColumnType 描述快照行情 Parquet 中值列的逻辑类型（对齐 Storage/Archive 字段类型）。
type ColumnType string

const (
	ColumnTypeDouble ColumnType = "double"
	ColumnTypeInt    ColumnType = "int"
	ColumnTypeBool   ColumnType = "bool"
	ColumnTypeString ColumnType = "string"
	ColumnTypeTime   ColumnType = "time"
	ColumnTypeJSON   ColumnType = "json"
	ColumnTypeBytes  ColumnType = "bytes"
)

// NormalizeColumnType 把外部列类型文本规范为 ColumnType。
func NormalizeColumnType(raw string) ColumnType {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "double", "float", "float64", "float32", "number":
		return ColumnTypeDouble
	case "int", "int64", "int32", "integer":
		return ColumnTypeInt
	case "bool", "boolean":
		return ColumnTypeBool
	case "time", "timestamp", "datetime":
		return ColumnTypeTime
	case "json":
		return ColumnTypeJSON
	case "bytes", "binary":
		return ColumnTypeBytes
	default:
		return ColumnTypeString
	}
}

// IsNumeric 报告该列是否可作为因子数值列读入 exec.Panel。
func (t ColumnType) IsNumeric() bool {
	return t == ColumnTypeDouble || t == ColumnTypeInt || t == ColumnTypeBool
}

// ColumnSchema 描述行情数据集中单个值列的名称、类型与缺期填充规则。
type ColumnSchema struct {
	Name string         `json:"name"`
	Type ColumnType     `json:"type"`
	Fill panel.FillRule `json:"fill"`
}

// DatasetManifest 记录快照中一份 (dataset_id, bar) 行情 Parquet 文件的元信息。
type DatasetManifest struct {
	DatasetID      string         `json:"dataset_id"`
	Bar            string         `json:"bar"`
	File           string         `json:"file"`
	MarketType     string         `json:"market_type,omitempty"`
	Alignment      string         `json:"alignment,omitempty"`
	SubjectTags    []string       `json:"subject_tags,omitempty"`
	HasCloseColumn bool           `json:"has_close_column"`
	Columns        []ColumnSchema `json:"columns"`
	Rows           int64          `json:"rows"`
	FirstBarStart  string         `json:"first_bar_start,omitempty"`
	LastBarStart   string         `json:"last_bar_start,omitempty"`
}

// TaskBinding 记录可选的因子任务绑定信息，便于离线研究对照线上策略绑定。
type TaskBinding struct {
	TaskID          string `json:"task_id"`
	SourceDatasetID string `json:"source_dataset_id"`
	ResultDatasetID string `json:"result_dataset_id,omitempty"`
	Frequency       string `json:"frequency"`
	Market          string `json:"market,omitempty"`
	Role            string `json:"role,omitempty"`
	SourceName      string `json:"source_name,omitempty"`
}

// TagPITStatus 按标签记录点时成员历史的完整性与幸存者偏差状态。
type TagPITStatus struct {
	PointInTimeComplete  bool   `json:"point_in_time_complete"`
	SurvivorshipBias     bool   `json:"survivorship_bias"`
	EvidenceHash         string `json:"evidence_hash,omitempty"`
	EarliestAnchorAt     int64  `json:"earliest_anchor_at,omitempty"`
	EarliestAnchorSource string `json:"earliest_anchor_source,omitempty"`
	Reason               string `json:"reason,omitempty"`
}

// UnrecoverableGap 记录归档侧已知超出线上保留期、无法补齐的数据区间（已按快照时间区间裁剪）。
type UnrecoverableGap struct {
	DatasetID string `json:"dataset_id"`
	SubjectID string `json:"subject_id"`
	SeriesTag string `json:"series_tag,omitempty"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
}

// DatasetGapSummary 汇总单份行情文件内部的缺口统计（研究段仅基于 < final_from 统计，防泄漏）。
type DatasetGapSummary struct {
	DatasetID         string `json:"dataset_id"`
	Bar               string `json:"bar"`
	SeriesCount       int    `json:"series_count"`
	RealRows          int64  `json:"real_rows"`
	InternalGapRows   int64  `json:"internal_gap_rows"`
	MaxConsecutiveGap int    `json:"max_consecutive_gap"`
	SubjectsWithGaps  int    `json:"subjects_with_gaps"`
	EmptyGridPeriods  int    `json:"empty_grid_periods"`
	GapCheckSkipped   bool   `json:"gap_check_skipped,omitempty"`
	GapCheckNote      string `json:"gap_check_note,omitempty"`
}

// GapsSummary 汇总整份快照的缺口统计与不可恢复区间。
type GapsSummary struct {
	Datasets      []DatasetGapSummary `json:"datasets"`
	Unrecoverable []UnrecoverableGap  `json:"unrecoverable,omitempty"`
}

// FileDigest 记录快照目录内单个数据文件的校验摘要与行数。
type FileDigest struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Rows   int64  `json:"rows"`
	Bytes  int64  `json:"bytes"`
}

// Manifest 是快照根目录 manifest.json 的顶层结构。
// 为保证重复导出字节完全一致，结构中不包含导出墙钟时间等非确定性字段。
type Manifest struct {
	SchemaVersion int    `json:"schema_version"`
	MooXTag       string `json:"moox_tag"`
	MooXCommitSHA string `json:"moox_commit_sha"`
	SpaceID       string `json:"space_id"`
	Final         bool   `json:"final"`
	FinalID       string `json:"final_id,omitempty"`
	FinalFrom     string `json:"final_from,omitempty"`
	ContentSHA256 string `json:"content_sha256,omitempty"`
	// LotSizeSource 记录股票每手股数元数据来源：storage_metadata / external_file / storage_metadata+external_file。
	LotSizeSource string                  `json:"lot_size_source,omitempty"`
	LotSizeAsOf   string                  `json:"lot_size_as_of,omitempty"`
	From          string                  `json:"from"`
	To            string                  `json:"to"`
	Datasets      []DatasetManifest       `json:"datasets"`
	TaskBindings  []TaskBinding           `json:"task_bindings"`
	TagPITStatus  map[string]TagPITStatus `json:"tag_pit_status"`
	GapsSummary   GapsSummary             `json:"gaps_summary"`
	Files         []FileDigest            `json:"files"`
}

// BarsFileName 返回 (dataset_id, bar) 对应的快照行情文件名，并拒绝不安全的路径片段。
func BarsFileName(datasetID, bar string) (string, error) {
	datasetID = strings.TrimSpace(datasetID)
	bar = strings.TrimSpace(bar)
	if err := checkSafeFileToken("dataset_id", datasetID); err != nil {
		return "", err
	}
	if err := checkSafeFileToken("bar", bar); err != nil {
		return "", err
	}
	return fmt.Sprintf("bars_%s_%s.parquet", datasetID, bar), nil
}

func checkSafeFileToken(label, val string) error {
	if val == "" || val == "." || val == ".." || strings.HasPrefix(val, ".") ||
		strings.ContainsAny(val, `/\:*?"<>| `) {
		return fmt.Errorf("%s 包含非法文件名字符：%q", label, val)
	}
	return nil
}

// ComputeFinalID 仅基于稳定身份（空间 + 终审起点）计算确定性 final_id：
// 同一终审边界无论如何微调 --to、增减数据集或升级 Parquet 编码都得到相同 final_id，
// 防止通过重新导出更换 final_id 绕过 L3 的全局终审次数上限。
func ComputeFinalID(spaceID, finalFrom string) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "moox-final-v1\nspace=%s\nfinal_from=%s\n", strings.TrimSpace(spaceID), strings.TrimSpace(finalFrom))
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeContentSHA256 基于快照内所有数据文件的规范摘要列表计算整体内容摘要。
func ComputeContentSHA256(files []FileDigest) string {
	ordered := append([]FileDigest(nil), files...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "moox-snapshot-content-v1\n")
	for _, f := range ordered {
		_, _ = fmt.Fprintf(h, "%s\t%s\t%d\t%d\n", f.Path, f.SHA256, f.Rows, f.Bytes)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Normalize 对 Manifest 内所有切片做确定性排序与空切片归一化，确保序列化结果逐字节可复现。
func (m *Manifest) Normalize() {
	if m.Datasets == nil {
		m.Datasets = []DatasetManifest{}
	}
	for i := range m.Datasets {
		if m.Datasets[i].Columns == nil {
			m.Datasets[i].Columns = []ColumnSchema{}
		}
		sort.Slice(m.Datasets[i].Columns, func(a, b int) bool {
			return m.Datasets[i].Columns[a].Name < m.Datasets[i].Columns[b].Name
		})
		if len(m.Datasets[i].SubjectTags) > 1 {
			sort.Strings(m.Datasets[i].SubjectTags)
		}
	}
	sort.Slice(m.Datasets, func(i, j int) bool {
		if m.Datasets[i].DatasetID != m.Datasets[j].DatasetID {
			return m.Datasets[i].DatasetID < m.Datasets[j].DatasetID
		}
		return m.Datasets[i].Bar < m.Datasets[j].Bar
	})
	if m.TaskBindings == nil {
		m.TaskBindings = []TaskBinding{}
	}
	sort.Slice(m.TaskBindings, func(i, j int) bool {
		a, b := m.TaskBindings[i], m.TaskBindings[j]
		if a.Market != b.Market {
			return a.Market < b.Market
		}
		if a.Role != b.Role {
			return a.Role < b.Role
		}
		if a.SourceName != b.SourceName {
			return a.SourceName < b.SourceName
		}
		if a.TaskID != b.TaskID {
			return a.TaskID < b.TaskID
		}
		return a.SourceDatasetID < b.SourceDatasetID
	})
	if m.TagPITStatus == nil {
		m.TagPITStatus = map[string]TagPITStatus{}
	}
	if m.GapsSummary.Datasets == nil {
		m.GapsSummary.Datasets = []DatasetGapSummary{}
	}
	sort.Slice(m.GapsSummary.Datasets, func(i, j int) bool {
		if m.GapsSummary.Datasets[i].DatasetID != m.GapsSummary.Datasets[j].DatasetID {
			return m.GapsSummary.Datasets[i].DatasetID < m.GapsSummary.Datasets[j].DatasetID
		}
		return m.GapsSummary.Datasets[i].Bar < m.GapsSummary.Datasets[j].Bar
	})
	sort.Slice(m.GapsSummary.Unrecoverable, func(i, j int) bool {
		a, b := m.GapsSummary.Unrecoverable[i], m.GapsSummary.Unrecoverable[j]
		if a.DatasetID != b.DatasetID {
			return a.DatasetID < b.DatasetID
		}
		if a.SubjectID != b.SubjectID {
			return a.SubjectID < b.SubjectID
		}
		if a.SeriesTag != b.SeriesTag {
			return a.SeriesTag < b.SeriesTag
		}
		if a.StartTime != b.StartTime {
			return a.StartTime < b.StartTime
		}
		return a.EndTime < b.EndTime
	})
	if m.Files == nil {
		m.Files = []FileDigest{}
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
}

// MarshalManifest 将 Manifest 规范排序后编码为确定性缩进 JSON 字节。
func MarshalManifest(m Manifest) ([]byte, error) {
	m.Normalize()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return nil, fmt.Errorf("编码 manifest.json 失败：%w", err)
	}
	return buf.Bytes(), nil
}

// ParseManifest 严格解析 manifest.json 字节并校验版本号与必填字段。
func ParseManifest(raw []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("解析 manifest.json 失败：%w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Manifest{}, errors.New("manifest.json 末尾存在多余内容")
	}
	if m.SchemaVersion != SchemaVersion {
		return Manifest{}, fmt.Errorf("不支持的快照 schema_version=%d（期望 %d）", m.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(m.SpaceID) == "" {
		return Manifest{}, errors.New("manifest.json 缺少 space_id")
	}
	return m, nil
}

// WriteManifest 以确定性缩进 JSON 写出 manifest.json。
func WriteManifest(path string, m Manifest, perm os.FileMode) error {
	raw, err := MarshalManifest(m)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, raw, perm); err != nil {
		return fmt.Errorf("写入 %s 失败：%w", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("设置 %s 权限失败：%w", path, err)
	}
	return nil
}

// ReadManifest 从快照目录读取并解析 manifest.json（拒绝符号链接、非普通文件与超限文件）。
func ReadManifest(dir string) (Manifest, error) {
	m, _, err := readManifestRaw(dir)
	return m, err
}

func readManifestRaw(dir string) (Manifest, []byte, error) {
	path := filepath.Join(dir, ManifestFileName)
	info, err := os.Lstat(path)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("访问 %s 失败：%w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return Manifest{}, nil, fmt.Errorf("%s 是非法符号链接，拒绝读取", path)
	}
	if !info.Mode().IsRegular() {
		return Manifest{}, nil, fmt.Errorf("%s 不是普通文件，拒绝读取", path)
	}
	if info.Size() > maxFinalEnvelopeBytes {
		return Manifest{}, nil, fmt.Errorf("%s 文件过大（%d 字节，上限 %d 字节）", path, info.Size(), maxFinalEnvelopeBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("读取 %s 失败：%w", path, err)
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("解析 %s 失败：%w", path, err)
	}
	return m, raw, nil
}
