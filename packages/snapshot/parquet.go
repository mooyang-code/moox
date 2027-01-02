package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/mooyang-code/moox/packages/factorexpr/panel"
)

const (
	// DefaultRowGroupRows 是所有快照 Parquet 文件的固定行组大小，确保重复导出字节一致。
	DefaultRowGroupRows int64 = 65536

	barsColumnsMetaKey = "moox.bars.columns"
	barsWriteBatchSize = 4096
)

func deterministicWriterOptions(extra ...parquet.WriterOption) []parquet.WriterOption {
	opts := make([]parquet.WriterOption, 0, 4+len(extra))
	opts = append(opts,
		parquet.CreatedBy("moox-snapshot", "1", ""),
		parquet.MaxRowsPerRowGroup(DefaultRowGroupRows),
		parquet.Compression(&zstd.Codec{Level: zstd.SpeedDefault}),
		parquet.DataPageVersion(1),
	)
	opts = append(opts, extra...)
	return opts
}

// UniverseRow 表示 universe.parquet 中的一条标的记录（按 (market, subject_id) 唯一并排序）。
type UniverseRow struct {
	SubjectID     string `parquet:"subject_id"`
	Market        string `parquet:"market"`
	ListedAt      *int64 `parquet:"listed_at,optional"`
	DelistedAt    *int64 `parquet:"delisted_at,optional"`
	FirstBarStart *int64 `parquet:"first_bar_start,optional"`
	LotSize       *int64 `parquet:"lot_size,optional"`
}

// TradableRow 表示 tradable.parquet 中的一条区间段可交易/停牌/市场可用记录。
// 区间语义为左闭右开 [EffectiveFrom, EffectiveTo)；EffectiveTo 为 nil 表示持续到快照终点。
type TradableRow struct {
	Market          string `parquet:"market"`
	SubjectID       string `parquet:"subject_id"`
	EffectiveFrom   int64  `parquet:"effective_from"`
	EffectiveTo     *int64 `parquet:"effective_to,optional"`
	Tradable        bool   `parquet:"tradable"`
	Suspended       bool   `parquet:"suspended"`
	MarketAvailable bool   `parquet:"market_available"`
	TradingStatus   string `parquet:"trading_status"`
	Source          string `parquet:"source"`
}

// TagPITRow 表示 tags_pit.parquet 中的一条标签历史事件（含标签级 anchor 与成员状态变更）。
type TagPITRow struct {
	CID           int64  `parquet:"c_id"`
	TagID         string `parquet:"tag_id"`
	SubjectID     string `parquet:"subject_id"`
	EffectiveAt   int64  `parquet:"effective_at"`
	EventType     string `parquet:"event_type"`
	TradingStatus string `parquet:"trading_status"`
	Source        string `parquet:"source"`
	EvidenceHash  string `parquet:"evidence_hash"`
}

// WriteUniverse 确定性写出 universe.parquet（按 (market, subject_id) 排序）。
func WriteUniverse(path string, rows []UniverseRow, perm os.FileMode) (FileDigest, error) {
	sorted, err := sortUniverseRows(rows)
	if err != nil {
		return FileDigest{}, err
	}
	return writeGenericParquet(path, sorted, perm)
}

// WriteUniverseTo 将确定性排序后的 universe.parquet 流式写入任意 io.Writer（供加密终审零明文落盘路径使用）。
func WriteUniverseTo(w io.Writer, rows []UniverseRow) (FileDigest, error) {
	sorted, err := sortUniverseRows(rows)
	if err != nil {
		return FileDigest{}, err
	}
	return writeGenericParquetTo(w, UniverseFileName, sorted)
}

func sortUniverseRows(rows []UniverseRow) ([]UniverseRow, error) {
	sorted := append([]UniverseRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Market != sorted[j].Market {
			return sorted[i].Market < sorted[j].Market
		}
		return sorted[i].SubjectID < sorted[j].SubjectID
	})
	for i := 1; i < len(sorted); i++ {
		if sorted[i].Market == sorted[i-1].Market && sorted[i].SubjectID == sorted[i-1].SubjectID {
			return nil, fmt.Errorf("universe 存在重复标的 (%s, %s)", sorted[i].Market, sorted[i].SubjectID)
		}
	}
	return sorted, nil
}

// ReadUniverse 读取 universe.parquet 全部记录。
func ReadUniverse(path string) ([]UniverseRow, error) {
	return readGenericParquet[UniverseRow](path)
}

// WriteTradable 确定性写出 tradable.parquet（按完整决胜键全序排序）。
func WriteTradable(path string, rows []TradableRow, perm os.FileMode) (FileDigest, error) {
	return writeGenericParquet(path, orderTradableRows(rows), perm)
}

// WriteTradableTo 将确定性排序后的 tradable.parquet 流式写入任意 io.Writer。
func WriteTradableTo(w io.Writer, rows []TradableRow) (FileDigest, error) {
	return writeGenericParquetTo(w, TradableFileName, orderTradableRows(rows))
}

func orderTradableRows(rows []TradableRow) []TradableRow {
	sorted := append([]TradableRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if a.Market != b.Market {
			return a.Market < b.Market
		}
		if a.SubjectID != b.SubjectID {
			return a.SubjectID < b.SubjectID
		}
		if a.EffectiveFrom != b.EffectiveFrom {
			return a.EffectiveFrom < b.EffectiveFrom
		}
		if cmp := compareOptInt64(a.EffectiveTo, b.EffectiveTo); cmp != 0 {
			return cmp < 0
		}
		if a.TradingStatus != b.TradingStatus {
			return a.TradingStatus < b.TradingStatus
		}
		return a.Source < b.Source
	})
	return sorted
}

func compareOptInt64(a, b *int64) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1 // nil 表示无界终点，排在有限终点之后
	case b == nil:
		return -1
	case *a < *b:
		return -1
	case *a > *b:
		return 1
	default:
		return 0
	}
}

// ReadTradable 读取 tradable.parquet 全部记录。
func ReadTradable(path string) ([]TradableRow, error) {
	return readGenericParquet[TradableRow](path)
}

// WriteTagsPIT 确定性写出 tags_pit.parquet（按 (effective_at, c_id, tag_id, event_type_order, subject_id) 排序）。
func WriteTagsPIT(path string, rows []TagPITRow, perm os.FileMode) (FileDigest, error) {
	return writeGenericParquet(path, sortTagsPITRows(rows), perm)
}

// WriteTagsPITTo 将确定性排序后的 tags_pit.parquet 流式写入任意 io.Writer。
func WriteTagsPITTo(w io.Writer, rows []TagPITRow) (FileDigest, error) {
	return writeGenericParquetTo(w, TagsPITFileName, sortTagsPITRows(rows))
}

func sortTagsPITRows(rows []TagPITRow) []TagPITRow {
	sorted := append([]TagPITRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		return CompareTagPITRow(sorted[i], sorted[j]) < 0
	})
	return sorted
}

// ReadTagsPIT 读取 tags_pit.parquet 全部记录。
func ReadTagsPIT(path string) ([]TagPITRow, error) {
	return readGenericParquet[TagPITRow](path)
}

func tagEventTypeOrder(eventType string) int {
	switch eventType {
	case "anchor":
		return 0
	case "active":
		return 1
	case "inactive":
		return 2
	case "removed":
		return 3
	default:
		return 4
	}
}

// CompareTagPITRow 定义标签历史事件的确定性全序：先按 (effective_at, c_id, tag_id)，
// 同毫秒同 c_id 时保证 anchor 排在成员事件之前，确保基线重置语义确定。
func CompareTagPITRow(a, b TagPITRow) int {
	if a.EffectiveAt != b.EffectiveAt {
		if a.EffectiveAt < b.EffectiveAt {
			return -1
		}
		return 1
	}
	if a.CID != b.CID {
		if a.CID < b.CID {
			return -1
		}
		return 1
	}
	if a.TagID != b.TagID {
		if a.TagID < b.TagID {
			return -1
		}
		return 1
	}
	if oa, ob := tagEventTypeOrder(a.EventType), tagEventTypeOrder(b.EventType); oa != ob {
		if oa < ob {
			return -1
		}
		return 1
	}
	if a.SubjectID != b.SubjectID {
		if a.SubjectID < b.SubjectID {
			return -1
		}
		return 1
	}
	if a.EventType != b.EventType {
		if a.EventType < b.EventType {
			return -1
		}
		return 1
	}
	if a.TradingStatus != b.TradingStatus {
		if a.TradingStatus < b.TradingStatus {
			return -1
		}
		return 1
	}
	if a.Source != b.Source {
		if a.Source < b.Source {
			return -1
		}
		return 1
	}
	if a.EvidenceHash < b.EvidenceHash {
		return -1
	}
	if a.EvidenceHash > b.EvidenceHash {
		return 1
	}
	return 0
}

type countingHashWriter struct {
	w      io.Writer
	hasher io.Writer
	bytes  int64
}

func (c *countingHashWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		_, _ = c.hasher.Write(p[:n])
		c.bytes += int64(n)
	}
	return n, err
}

func writeGenericParquetTo[T any](dst io.Writer, logicalName string, rows []T) (FileDigest, error) {
	hasher := sha256.New()
	cw := &countingHashWriter{w: dst, hasher: hasher}
	writer := parquet.NewGenericWriter[T](cw, deterministicWriterOptions()...)
	const chunk = 4096
	for lo := 0; lo < len(rows); lo += chunk {
		hi := min(lo+chunk, len(rows))
		if _, err := writer.Write(rows[lo:hi]); err != nil {
			return FileDigest{}, fmt.Errorf("写入 Parquet %s 失败：%w", logicalName, err)
		}
	}
	if err := writer.Close(); err != nil {
		return FileDigest{}, fmt.Errorf("关闭 Parquet %s 写入器失败：%w", logicalName, err)
	}
	return FileDigest{
		Path:   logicalName,
		SHA256: hex.EncodeToString(hasher.Sum(nil)),
		Rows:   int64(len(rows)),
		Bytes:  cw.bytes,
	}, nil
}

func writeGenericParquet[T any](path string, rows []T, perm os.FileMode) (FileDigest, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return FileDigest{}, fmt.Errorf("创建 Parquet 文件 %s 失败：%w", path, err)
	}
	digest, writeErr := writeGenericParquetTo(file, filepath.Base(path), rows)
	if writeErr != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return FileDigest{}, writeErr
	}
	if err := file.Chmod(perm); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return FileDigest{}, fmt.Errorf("设置 Parquet 文件 %s 权限失败：%w", path, err)
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return FileDigest{}, fmt.Errorf("关闭 Parquet 文件 %s 失败：%w", path, err)
	}
	return digest, nil
}

func readGenericParquet[T any](path string) ([]T, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开 Parquet 文件 %s 失败：%w", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("读取 Parquet 文件信息 %s 失败：%w", path, err)
	}
	pf, err := parquet.OpenFile(file, info.Size())
	if err != nil {
		return nil, fmt.Errorf("解析 Parquet 文件 %s 失败：%w", path, err)
	}
	reader := parquet.NewGenericReader[T](pf)
	defer reader.Close()
	numRows := pf.NumRows()
	if numRows < 0 {
		return nil, fmt.Errorf("Parquet 文件 %s 行数非法：%d", path, numRows)
	}
	const maxInitialCap = 65536
	initCap := int(min(numRows, maxInitialCap))
	out := make([]T, 0, initCap)
	buf := make([]T, min(max(initCap, 1), 4096))
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("读取 Parquet 文件 %s 行失败：%w", path, err)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- 动态列行情 Parquet（bars_<dataset>_<bar>.parquet）

// BarValue 表示行情 Parquet 中的单个可选列单元格值。
type BarValue struct {
	Null  bool
	Float float64
	Int   int64
	Bool  bool
	Str   string
}

// AsFloat64 把数值单元格转为 float64；NULL 或非数值返回 NaN。
func (v BarValue) AsFloat64(colType ColumnType) float64 {
	if v.Null {
		return math.NaN()
	}
	switch colType {
	case ColumnTypeDouble:
		return v.Float
	case ColumnTypeInt:
		return float64(v.Int)
	case ColumnTypeBool:
		if v.Bool {
			return 1
		}
		return 0
	default:
		return math.NaN()
	}
}

// BarRow 表示一条行情行（主键为 (BarStart, SubjectID, SeriesTag)，Values 与规范排序后的列一一对应）。
type BarRow struct {
	BarStart  int64 // Unix 毫秒（UTC）
	SubjectID string
	SeriesTag string
	Values    []BarValue
}

// CompareBarKey 按 (bar_start, subject_id, series_tag) 比较两条行情行主键。
func CompareBarKey(a, b BarRow) int {
	if a.BarStart != b.BarStart {
		if a.BarStart < b.BarStart {
			return -1
		}
		return 1
	}
	if a.SubjectID != b.SubjectID {
		if a.SubjectID < b.SubjectID {
			return -1
		}
		return 1
	}
	if a.SeriesTag < b.SeriesTag {
		return -1
	}
	if a.SeriesTag > b.SeriesTag {
		return 1
	}
	return 0
}

// BuildBarsSchema 按固定系统列 (bar_start, subject_id, series_tag) + 按列名排序的值列构造 Parquet Schema。
func BuildBarsSchema(columns []ColumnSchema) (*parquet.Schema, []ColumnSchema, error) {
	seen := map[string]bool{"bar_start": true, "subject_id": true, "series_tag": true}
	ordered := make([]ColumnSchema, 0, len(columns))
	for _, col := range columns {
		if col.Name == "" {
			return nil, nil, errors.New("行情列名不能为空")
		}
		if seen[col.Name] {
			return nil, nil, fmt.Errorf("行情列名冲突或重复：%q", col.Name)
		}
		seen[col.Name] = true
		col.Type = NormalizeColumnType(string(col.Type))
		if col.Fill == "" {
			col.Fill = panel.DefaultFillRule(col.Name)
		}
		ordered = append(ordered, col)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })

	group := parquet.Group{
		"bar_start":  parquet.Timestamp(parquet.Millisecond),
		"subject_id": parquet.String(),
		"series_tag": parquet.String(),
	}
	for _, col := range ordered {
		switch col.Type {
		case ColumnTypeDouble:
			group[col.Name] = parquet.Optional(parquet.Leaf(parquet.DoubleType))
		case ColumnTypeInt:
			group[col.Name] = parquet.Optional(parquet.Leaf(parquet.Int64Type))
		case ColumnTypeBool:
			group[col.Name] = parquet.Optional(parquet.Leaf(parquet.BooleanType))
		default:
			group[col.Name] = parquet.Optional(parquet.String())
		}
	}
	return parquet.NewSchema("bars", group), ordered, nil
}

// BarsWriter 流式写出按 (bar_start, subject_id, series_tag) 严格升序排列的动态列行情 Parquet。
type BarsWriter struct {
	path        string
	perm        os.FileMode
	file        *os.File
	cw          *countingHashWriter
	hasher      interface{ Sum([]byte) []byte }
	writer      *parquet.Writer
	columns     []ColumnSchema
	barStartCol int
	subjectCol  int
	tagCol      int
	valCols     []int
	numCols     int
	batch       []parquet.Row
	rows        int64
	hasPrev     bool
	prevKey     BarRow
	closed      bool
}

// NewBarsWriter 创建确定性行情 Parquet 流式写入器（落盘到本地文件）。
func NewBarsWriter(path string, columns []ColumnSchema, perm os.FileMode) (*BarsWriter, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return nil, fmt.Errorf("创建行情 Parquet 文件 %s 失败：%w", path, err)
	}
	bw, err := newBarsWriter(file, path, filepath.Base(path), perm, columns)
	if err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, err
	}
	return bw, nil
}

// NewBarsWriterTo 创建确定性行情 Parquet 流式写入器，直接写入任意 io.Writer（不创建本地明文文件）。
func NewBarsWriterTo(dst io.Writer, logicalName string, columns []ColumnSchema) (*BarsWriter, error) {
	if dst == nil {
		return nil, errors.New("目标写入流不能为空")
	}
	return newBarsWriter(dst, "", logicalName, 0, columns)
}

func newBarsWriter(dst io.Writer, path, logicalName string, perm os.FileMode, columns []ColumnSchema) (*BarsWriter, error) {
	schema, ordered, err := BuildBarsSchema(columns)
	if err != nil {
		return nil, err
	}
	metaRaw, err := json.Marshal(ordered)
	if err != nil {
		return nil, fmt.Errorf("编码行情列元信息失败：%w", err)
	}
	barStartLeaf, ok := schema.Lookup("bar_start")
	if !ok {
		return nil, errors.New("schema 缺少 bar_start")
	}
	subjectLeaf, ok := schema.Lookup("subject_id")
	if !ok {
		return nil, errors.New("schema 缺少 subject_id")
	}
	tagLeaf, ok := schema.Lookup("series_tag")
	if !ok {
		return nil, errors.New("schema 缺少 series_tag")
	}
	valCols := make([]int, len(ordered))
	for i, col := range ordered {
		leaf, ok := schema.Lookup(col.Name)
		if !ok {
			return nil, fmt.Errorf("schema 缺少列 %s", col.Name)
		}
		valCols[i] = leaf.ColumnIndex
	}

	hasher := sha256.New()
	cw := &countingHashWriter{w: dst, hasher: hasher}
	cfg, err := parquet.NewWriterConfig(deterministicWriterOptions(
		schema,
		parquet.KeyValueMetadata(barsColumnsMetaKey, string(metaRaw)),
	)...)
	if err != nil {
		return nil, fmt.Errorf("初始化 Parquet 写入配置失败：%w", err)
	}
	writer := parquet.NewWriter(cw, cfg)

	var file *os.File
	if f, ok := dst.(*os.File); ok && path != "" {
		file = f
	}
	return &BarsWriter{
		path:        logicalName,
		perm:        perm,
		file:        file,
		cw:          cw,
		hasher:      hasher,
		writer:      writer,
		columns:     ordered,
		barStartCol: barStartLeaf.ColumnIndex,
		subjectCol:  subjectLeaf.ColumnIndex,
		tagCol:      tagLeaf.ColumnIndex,
		valCols:     valCols,
		numCols:     len(schema.Columns()),
		batch:       make([]parquet.Row, 0, barsWriteBatchSize),
	}, nil
}

// Columns 返回按 Parquet 规范排序后的值列清单副本。
func (w *BarsWriter) Columns() []ColumnSchema {
	return append([]ColumnSchema(nil), w.columns...)
}

// WriteRow 写入一条行情行；调用方须保证行按 (bar_start, subject_id, series_tag) 严格升序。
func (w *BarsWriter) WriteRow(row BarRow) error {
	if w.closed {
		return errors.New("BarsWriter 已关闭")
	}
	if len(row.Values) != len(w.columns) {
		return fmt.Errorf("行情行值数量 %d 与列数 %d 不一致", len(row.Values), len(w.columns))
	}
	if w.hasPrev {
		cmp := CompareBarKey(w.prevKey, row)
		if cmp == 0 {
			return fmt.Errorf("行情行主键重复：(bar_start=%d, subject_id=%q, series_tag=%q)", row.BarStart, row.SubjectID, row.SeriesTag)
		}
		if cmp > 0 {
			return fmt.Errorf("行情行未按 (bar_start, subject_id, series_tag) 升序排列：(%d,%q,%q) 晚于 (%d,%q,%q)",
				w.prevKey.BarStart, w.prevKey.SubjectID, w.prevKey.SeriesTag, row.BarStart, row.SubjectID, row.SeriesTag)
		}
	}
	w.hasPrev = true
	w.prevKey = BarRow{BarStart: row.BarStart, SubjectID: row.SubjectID, SeriesTag: row.SeriesTag}

	prow := make(parquet.Row, w.numCols)
	prow[w.barStartCol] = parquet.Int64Value(row.BarStart).Level(0, 0, w.barStartCol)
	prow[w.subjectCol] = parquet.ValueOf(row.SubjectID).Level(0, 0, w.subjectCol)
	prow[w.tagCol] = parquet.ValueOf(row.SeriesTag).Level(0, 0, w.tagCol)
	for i, col := range w.columns {
		idx := w.valCols[i]
		v := row.Values[i]
		if v.Null {
			prow[idx] = parquet.NullValue().Level(0, 0, idx)
			continue
		}
		switch col.Type {
		case ColumnTypeDouble:
			if math.IsNaN(v.Float) {
				prow[idx] = parquet.NullValue().Level(0, 0, idx)
			} else {
				prow[idx] = parquet.DoubleValue(v.Float).Level(0, 1, idx)
			}
		case ColumnTypeInt:
			prow[idx] = parquet.Int64Value(v.Int).Level(0, 1, idx)
		case ColumnTypeBool:
			prow[idx] = parquet.BooleanValue(v.Bool).Level(0, 1, idx)
		default:
			prow[idx] = parquet.ValueOf(v.Str).Level(0, 1, idx)
		}
	}
	w.batch = append(w.batch, prow)
	w.rows++
	if len(w.batch) >= barsWriteBatchSize {
		return w.flushBatch()
	}
	return nil
}

func (w *BarsWriter) flushBatch() error {
	if len(w.batch) == 0 {
		return nil
	}
	if _, err := w.writer.WriteRows(w.batch); err != nil {
		return fmt.Errorf("写入行情 Parquet 批次失败：%w", err)
	}
	w.batch = w.batch[:0]
	return nil
}

// Close 刷盘并关闭行情 Parquet，返回文件 SHA-256、行数与字节数。
func (w *BarsWriter) Close() (FileDigest, error) {
	if w.closed {
		return FileDigest{}, errors.New("BarsWriter 已关闭")
	}
	w.closed = true
	cleanupFile := func() {
		if w.file != nil {
			name := w.file.Name()
			_ = w.file.Close()
			_ = os.Remove(name)
		}
	}
	if err := w.flushBatch(); err != nil {
		cleanupFile()
		return FileDigest{}, err
	}
	if err := w.writer.Close(); err != nil {
		cleanupFile()
		return FileDigest{}, fmt.Errorf("关闭行情 Parquet 写入器失败：%w", err)
	}
	if w.file != nil {
		name := w.file.Name()
		if err := w.file.Chmod(w.perm); err != nil {
			cleanupFile()
			return FileDigest{}, fmt.Errorf("设置行情 Parquet 权限失败：%w", err)
		}
		if err := w.file.Close(); err != nil {
			_ = os.Remove(name)
			return FileDigest{}, fmt.Errorf("关闭行情 Parquet 文件失败：%w", err)
		}
	}
	return FileDigest{
		Path:   w.path,
		SHA256: hex.EncodeToString(w.hasher.Sum(nil)),
		Rows:   w.rows,
		Bytes:  w.cw.bytes,
	}, nil
}

// Abort 失败时清理未完成的行情 Parquet 文件。
func (w *BarsWriter) Abort() {
	if w == nil || w.closed {
		return
	}
	w.closed = true
	if w.file != nil {
		name := w.file.Name()
		_ = w.file.Close()
		_ = os.Remove(name)
	}
}

// BarsReader 流式读取行情 Parquet（支持单行迭代，便于多路归并和只读装载）。
type BarsReader struct {
	file        *os.File
	reader      *parquet.Reader
	columns     []ColumnSchema
	barStartCol int
	subjectCol  int
	tagCol      int
	valCols     []int
	buf         []parquet.Row
	pos         int
	count       int
	eof         bool
}

// OpenBarsReader 打开行情 Parquet 流式读取器；requestedCols 为空时读取全部值列。
func OpenBarsReader(path string, requestedCols []string) (*BarsReader, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打开行情 Parquet 文件 %s 失败：%w", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("读取行情 Parquet 文件信息 %s 失败：%w", path, err)
	}
	pf, err := parquet.OpenFile(file, info.Size())
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("解析行情 Parquet 文件 %s 失败：%w", path, err)
	}
	rd, err := openBarsReaderFromParquetFile(pf, file, path, requestedCols)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return rd, nil
}

func openBarsReaderFromParquetFile(pf *parquet.File, file *os.File, label string, requestedCols []string) (*BarsReader, error) {
	schema := pf.Schema()
	barStartLeaf, ok := schema.Lookup("bar_start")
	if !ok {
		return nil, fmt.Errorf("%s 缺少 bar_start 列", label)
	}
	subjectLeaf, ok := schema.Lookup("subject_id")
	if !ok {
		return nil, fmt.Errorf("%s 缺少 subject_id 列", label)
	}
	tagLeaf, ok := schema.Lookup("series_tag")
	if !ok {
		return nil, fmt.Errorf("%s 缺少 series_tag 列", label)
	}

	allCols := decodeBarsColumnsMeta(pf, schema)
	byName := make(map[string]ColumnSchema, len(allCols))
	for _, c := range allCols {
		byName[c.Name] = c
	}

	var selected []ColumnSchema
	if len(requestedCols) == 0 {
		selected = allCols
	} else {
		selected = make([]ColumnSchema, 0, len(requestedCols))
		for _, name := range requestedCols {
			col, ok := byName[name]
			if !ok {
				return nil, fmt.Errorf("%s 缺少请求的列 %s", label, name)
			}
			selected = append(selected, col)
		}
	}

	valCols := make([]int, len(selected))
	for i, col := range selected {
		leaf, ok := schema.Lookup(col.Name)
		if !ok {
			return nil, fmt.Errorf("%s schema 缺少列 %s", label, col.Name)
		}
		valCols[i] = leaf.ColumnIndex
	}

	return &BarsReader{
		file:        file,
		reader:      parquet.NewReader(pf),
		columns:     selected,
		barStartCol: barStartLeaf.ColumnIndex,
		subjectCol:  subjectLeaf.ColumnIndex,
		tagCol:      tagLeaf.ColumnIndex,
		valCols:     valCols,
		buf:         make([]parquet.Row, 1024),
	}, nil
}

func decodeBarsColumnsMeta(pf *parquet.File, schema *parquet.Schema) []ColumnSchema {
	if raw, ok := pf.Lookup(barsColumnsMetaKey); ok && raw != "" {
		var cols []ColumnSchema
		if err := json.Unmarshal([]byte(raw), &cols); err == nil && len(cols) > 0 {
			return cols
		}
	}
	var out []ColumnSchema
	for _, field := range schema.Fields() {
		name := field.Name()
		if name == "bar_start" || name == "subject_id" || name == "series_tag" {
			continue
		}
		var colType ColumnType
		switch field.Type().Kind() {
		case parquet.Double, parquet.Float:
			colType = ColumnTypeDouble
		case parquet.Int64, parquet.Int32:
			colType = ColumnTypeInt
		case parquet.Boolean:
			colType = ColumnTypeBool
		default:
			colType = ColumnTypeString
		}
		out = append(out, ColumnSchema{
			Name: name,
			Type: colType,
			Fill: panel.DefaultFillRule(name),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Columns 返回当前读取器返回的值列定义副本。
func (r *BarsReader) Columns() []ColumnSchema {
	return append([]ColumnSchema(nil), r.columns...)
}

// Next 读取下一条行情行；读完返回 io.EOF。
func (r *BarsReader) Next() (BarRow, error) {
	for r.pos >= r.count {
		if r.eof {
			return BarRow{}, io.EOF
		}
		n, err := r.reader.ReadRows(r.buf)
		r.pos = 0
		r.count = n
		if errors.Is(err, io.EOF) {
			r.eof = true
			if n == 0 {
				return BarRow{}, io.EOF
			}
			break
		}
		if err != nil {
			return BarRow{}, err
		}
	}
	prow := r.buf[r.pos]
	r.pos++

	row := BarRow{
		BarStart:  prow[r.barStartCol].Int64(),
		SubjectID: prow[r.subjectCol].String(),
		SeriesTag: prow[r.tagCol].String(),
		Values:    make([]BarValue, len(r.columns)),
	}
	for i, col := range r.columns {
		pv := prow[r.valCols[i]]
		if pv.IsNull() {
			row.Values[i] = BarValue{Null: true}
			continue
		}
		switch col.Type {
		case ColumnTypeDouble:
			row.Values[i] = BarValue{Float: pv.Double()}
		case ColumnTypeInt:
			row.Values[i] = BarValue{Int: pv.Int64()}
		case ColumnTypeBool:
			row.Values[i] = BarValue{Bool: pv.Boolean()}
		default:
			row.Values[i] = BarValue{Str: pv.String()}
		}
	}
	return row, nil
}

// Close 关闭底层 Parquet 读取器与文件句柄。
func (r *BarsReader) Close() error {
	if r == nil {
		return nil
	}
	err1 := r.reader.Close()
	var err2 error
	if r.file != nil {
		err2 = r.file.Close()
	}
	if err1 != nil {
		return err1
	}
	return err2
}

// ReadBars 流式遍历行情 Parquet 的全部行。
func ReadBars(path string, requestedCols []string, onRow func(BarRow) error) ([]ColumnSchema, error) {
	reader, err := OpenBarsReader(path, requestedCols)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return iterateBarsReader(reader, path, onRow)
}

func readBarsFromParquetFile(pf *parquet.File, label string, requestedCols []string, onRow func(BarRow) error) ([]ColumnSchema, error) {
	reader, err := openBarsReaderFromParquetFile(pf, nil, label, requestedCols)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return iterateBarsReader(reader, label, onRow)
}

func iterateBarsReader(reader *BarsReader, label string, onRow func(BarRow) error) ([]ColumnSchema, error) {
	cols := reader.Columns()
	for {
		row, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return cols, nil
		}
		if err != nil {
			return nil, fmt.Errorf("读取行情 Parquet %s 失败：%w", label, err)
		}
		if err := onRow(row); err != nil {
			return nil, err
		}
	}
}
