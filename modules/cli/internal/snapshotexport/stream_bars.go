package snapshotexport

import (
	"bufio"
	"compress/gzip"
	"container/heap"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/snapshot"
)

const (
	defaultMaxChunkRows  = 200_000
	defaultMaxMergeFanIn = 64
)

// DatasetSource 描述导出快照时单个数据集的本地输入源。
type DatasetSource struct {
	DatasetID          string
	Bar                string
	MarketType         string
	Alignment          string
	SubjectTags        []string
	Columns            []snapshot.ColumnSchema
	DisabledColumns    map[string]bool
	Files              []string
	SourceDecryptKey   []byte // 非空时按分块 AES-256-GCM 流式解密输入分区文件（供远端 --seal-encrypt 零明文下载使用）
	SourceDecryptScope string
}

type archiveDatasetJSON struct {
	SpaceID   string `json:"space_id"`
	DatasetID string `json:"dataset_id"`
	Frequency string `json:"frequency"`
	Dataset   struct {
		Alignment   string            `json:"alignment"`
		SubjectTags []string          `json:"subject_tags"`
		Attributes  map[string]string `json:"attributes"`
	} `json:"dataset"`
	Columns []struct {
		Name       string            `json:"name"`
		Type       string            `json:"type"`
		Attributes map[string]string `json:"attributes"`
	} `json:"columns"`
}

// DiscoverLocalDatasetSources 从归档根目录（<root>/<space>/<purpose>/<dir_name>/dataset.json）
// 或显式指定的 --dataset-dir 映射发现全部待导出数据集及其分区文件。
func DiscoverLocalDatasetSources(
	spaceID, archiveDir string,
	datasetDirs map[string]string,
	filterDatasetIDs []string,
	meta *MetadataBundle,
	from, to *time.Time,
) ([]DatasetSource, error) {
	filter := make(map[string]bool, len(filterDatasetIDs))
	for _, id := range filterDatasetIDs {
		if id = strings.TrimSpace(id); id != "" {
			filter[id] = true
		}
	}

	discoveredDirs := make(map[string]string) // dataset_id -> dir
	for dsID, dir := range datasetDirs {
		dsID = strings.TrimSpace(dsID)
		dir = strings.TrimSpace(dir)
		if dsID == "" || dir == "" {
			return nil, errors.New("--dataset-dir 格式须为 <dataset_id>=<目录路径>")
		}
		if len(filter) > 0 && !filter[dsID] {
			continue
		}
		discoveredDirs[dsID] = dir
	}

	if strings.TrimSpace(archiveDir) != "" {
		found, err := scanArchiveRootForSpace(archiveDir, spaceID)
		if err != nil {
			return nil, err
		}
		for dsID, dir := range found {
			if len(filter) > 0 && !filter[dsID] {
				continue
			}
			if _, exists := discoveredDirs[dsID]; !exists {
				discoveredDirs[dsID] = dir
			}
		}
	}

	if len(filter) > 0 {
		for id := range filter {
			if _, ok := discoveredDirs[id]; !ok {
				return nil, fmt.Errorf("在归档目录中未找到数据集 %s（space=%s）", id, spaceID)
			}
		}
	}
	if len(discoveredDirs) == 0 {
		return nil, fmt.Errorf("未发现可导出的数据集（space=%s）", spaceID)
	}

	dsIDs := make([]string, 0, len(discoveredDirs))
	for id := range discoveredDirs {
		dsIDs = append(dsIDs, id)
	}
	sort.Strings(dsIDs)

	sources := make([]DatasetSource, 0, len(dsIDs))
	for _, dsID := range dsIDs {
		src, err := buildLocalDatasetSource(spaceID, dsID, discoveredDirs[dsID], meta, from, to)
		if err != nil {
			return nil, err
		}
		sources = append(sources, src)
	}
	return sources, nil
}

func scanArchiveRootForSpace(archiveDir, spaceID string) (map[string]string, error) {
	resolved, err := filepath.EvalSymlinks(archiveDir)
	if err != nil {
		return nil, fmt.Errorf("访问归档目录 %s 失败：%w", archiveDir, err)
	}
	out := map[string]string{}

	// 兼容两种用法：
	// 1) 传入单个数据集目录（目录下直接含 dataset.json）；
	// 2) 传入归档根目录（<root>/<space>/<purpose>/<dir_name>/dataset.json）或空间子目录。
	if raw, err := os.ReadFile(filepath.Join(resolved, "dataset.json")); err == nil {
		var dm archiveDatasetJSON
		if err := json.Unmarshal(raw, &dm); err != nil {
			return nil, fmt.Errorf("解析 %s 失败：%w", filepath.Join(resolved, "dataset.json"), err)
		}
		if dm.SpaceID == "" || dm.SpaceID == spaceID {
			if dm.DatasetID == "" {
				return nil, fmt.Errorf("%s 缺少 dataset_id", filepath.Join(resolved, "dataset.json"))
			}
			out[dm.DatasetID] = resolved
			return out, nil
		}
	}

	scanRoot := resolved
	if info, err := os.Stat(filepath.Join(resolved, spaceID)); err == nil && info.IsDir() {
		scanRoot = filepath.Join(resolved, spaceID)
	}

	err = filepath.WalkDir(scanRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if p != scanRoot && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "dataset.json" {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("读取 %s 失败：%w", p, err)
		}
		var dm archiveDatasetJSON
		if err := json.Unmarshal(raw, &dm); err != nil {
			return fmt.Errorf("解析 %s 失败：%w", p, err)
		}
		if dm.SpaceID != "" && dm.SpaceID != spaceID {
			return nil
		}
		if dm.DatasetID == "" {
			return fmt.Errorf("%s 缺少 dataset_id", p)
		}
		if prev, dup := out[dm.DatasetID]; dup {
			return fmt.Errorf("归档目录中存在重复数据集 %s：%s 与 %s", dm.DatasetID, prev, filepath.Dir(p))
		}
		out[dm.DatasetID] = filepath.Dir(p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func buildLocalDatasetSource(spaceID, dsID, dir string, meta *MetadataBundle, from, to *time.Time) (DatasetSource, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return DatasetSource{}, fmt.Errorf("访问数据集目录 %s 失败：%w", dir, err)
	}
	var dj archiveDatasetJSON
	hasDJ := false
	if raw, err := os.ReadFile(filepath.Join(resolved, "dataset.json")); err == nil {
		if err := json.Unmarshal(raw, &dj); err != nil {
			return DatasetSource{}, fmt.Errorf("解析 %s 失败：%w", filepath.Join(resolved, "dataset.json"), err)
		}
		hasDJ = true
		if dj.SpaceID != "" && dj.SpaceID != spaceID {
			return DatasetSource{}, fmt.Errorf("目录 %s 的 dataset.json 空间为 %q，与 --space-id=%q 不一致", dir, dj.SpaceID, spaceID)
		}
		if dj.DatasetID != "" && dj.DatasetID != dsID {
			return DatasetSource{}, fmt.Errorf("目录 %s 的 dataset.json 数据集为 %q，与 %q 不一致", dir, dj.DatasetID, dsID)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return DatasetSource{}, fmt.Errorf("读取 %s 失败：%w", filepath.Join(resolved, "dataset.json"), err)
	}

	files, err := discoverPartitionCSVFiles(resolved, from, to)
	if err != nil {
		return DatasetSource{}, err
	}

	var metaDS MetadataDataset
	var hasMetaDS bool
	if meta != nil {
		metaDS, hasMetaDS = meta.Datasets[dsID]
	}

	bar := strings.TrimSpace(dj.Frequency)
	if bar == "" && hasMetaDS {
		bar = strings.TrimSpace(metaDS.Frequency)
	}
	if bar == "" {
		return DatasetSource{}, fmt.Errorf("数据集 %s 未声明频率（缺少 dataset.json.frequency 与元数据）", dsID)
	}
	if !frequency.IsCanonicalBar(bar) {
		parsed, err := frequency.ParseBar(bar)
		if err != nil {
			return DatasetSource{}, fmt.Errorf("数据集 %s 的频率 %q 无效：%w", dsID, bar, err)
		}
		bar = parsed.String()
	}

	tags := append([]string(nil), dj.Dataset.SubjectTags...)
	if len(tags) == 0 && hasMetaDS {
		tags = append([]string(nil), metaDS.SubjectTags...)
	}
	sort.Strings(tags)

	spaceMarket := ""
	if meta != nil {
		spaceMarket = meta.SpaceMarket
	}
	marketType := strings.TrimSpace(dj.Dataset.Attributes["market_type"])
	if marketType == "" && hasMetaDS {
		marketType = metaDS.MarketType
	}
	if marketType == "" {
		var metaTags map[string]MetadataTag
		if meta != nil {
			metaTags = meta.Tags
		}
		marketType = InferMarketFromTags(spaceID, tags, metaTags, spaceMarket)
	}

	alignment := strings.TrimSpace(dj.Dataset.Alignment)
	if alignment == "" && hasMetaDS {
		alignment = strings.TrimSpace(metaDS.Alignment)
	}
	if alignment == "" {
		calendarAttr := strings.TrimSpace(dj.Dataset.Attributes["calendar"])
		if calendarAttr == "" && hasMetaDS {
			calendarAttr = strings.TrimSpace(metaDS.Calendar)
		}
		alignment = InferAlignment(spaceID, marketType, spaceMarket, calendarAttr)
	}

	cols := mergeDatasetColumns(dj, hasDJ, metaDS, hasMetaDS)

	return DatasetSource{
		DatasetID:       dsID,
		Bar:             bar,
		MarketType:      marketType,
		Alignment:       alignment,
		SubjectTags:     tags,
		Columns:         cols,
		DisabledColumns: metaDS.DisabledColumns,
		Files:           files,
	}, nil
}

func mergeDatasetColumns(dj archiveDatasetJSON, hasDJ bool, metaDS MetadataDataset, hasMetaDS bool) []snapshot.ColumnSchema {
	byName := make(map[string]snapshot.ColumnSchema)
	if hasMetaDS {
		for _, c := range metaDS.Columns {
			byName[c.Name] = c
		}
	}
	if hasDJ {
		for _, c := range dj.Columns {
			name := strings.TrimSpace(c.Name)
			if name == "" || name == "data_time" || name == "subject_id" || name == "series_tag" {
				continue
			}
			fillOverride := strings.TrimSpace(c.Attributes["fill"])
			colType := snapshot.NormalizeColumnType(c.Type)
			fill := panel.ResolveFillRule(name, fillOverride)
			// 如果 dataset.json 未显式写 fill，则保留元数据 DB 中的显式覆盖。
			if fillOverride == "" {
				if existing, ok := byName[name]; ok && existing.Fill != "" {
					fill = existing.Fill
				}
			}
			byName[name] = snapshot.ColumnSchema{
				Name: name,
				Type: colType,
				Fill: fill,
			}
		}
	}
	out := make([]snapshot.ColumnSchema, 0, len(byName))
	for _, c := range byName {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func discoverPartitionCSVFiles(dir string, from, to *time.Time) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() {
			if p != dir && strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".partial") || name == "datasets.csv" {
			return nil
		}
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".csv") && !strings.HasSuffix(lower, ".csv.gz") {
			return nil
		}
		if !partitionCouldOverlapRange(p, from, to) {
			return nil
		}
		files = append(files, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("目录 %s 在指定时间范围内没有可读取的 .csv / .csv.gz 分区文件", dir)
	}
	return files, nil
}

func partitionCouldOverlapRange(path string, from, to *time.Time) bool {
	if from == nil && to == nil {
		return true
	}
	base := strings.ToLower(filepath.Base(path))
	base = strings.TrimSuffix(base, ".gz")
	base = strings.TrimSuffix(base, ".csv")
	var start, end time.Time
	switch len(base) {
	case 8:
		d, err := time.Parse("20060102", base)
		if err != nil {
			return true
		}
		start = d.Add(-24 * time.Hour)
		end = d.Add(48 * time.Hour)
	case 6:
		d, err := time.Parse("200601", base)
		if err != nil {
			return true
		}
		start = d.Add(-24 * time.Hour)
		end = d.AddDate(0, 1, 1)
	default:
		return true
	}
	if from != nil && !end.After(*from) {
		return false
	}
	if to != nil && !start.Before(*to) {
		return false
	}
	return true
}

// ---------------------------------------------------------------- 引号保留 CSV 解析器（对齐 archive staging/csvio.go）

type csvField struct {
	value string
	null  bool
}

type archiveCSVReader struct {
	r    *bufio.Reader
	line int
}

func openArchiveCSV(path string, decryptKey []byte, decryptScope string) (*archiveCSVReader, func() error, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	var src io.Reader = f
	lower := strings.ToLower(path)
	if len(decryptKey) > 0 {
		decRd, err := snapshot.NewEncryptedBlobReader(f, decryptKey, decryptScope, filepath.Base(path))
		if err != nil {
			_ = f.Close()
			return nil, nil, fmt.Errorf("打开加密临时分区 %s 失败：%w", path, err)
		}
		src = decRd
		lower = strings.TrimSuffix(lower, ".enc")
	}
	if strings.HasSuffix(lower, ".gz") {
		gz, err := gzip.NewReader(src)
		if err != nil {
			_ = f.Close()
			return nil, nil, fmt.Errorf("解压归档文件 %s 失败：%w", path, err)
		}
		closeFn := func() error {
			e1 := gz.Close()
			e2 := f.Close()
			if e1 != nil {
				return e1
			}
			return e2
		}
		return &archiveCSVReader{r: bufio.NewReaderSize(gz, 64*1024)}, closeFn, nil
	}
	return &archiveCSVReader{r: bufio.NewReaderSize(src, 64*1024)}, f.Close, nil
}

func (c *archiveCSVReader) read() ([]csvField, error) {
	c.line++
	var fields []csvField
	var buf strings.Builder
	quoted, inQuotes, started := false, false, false
	finish := func() {
		fields = append(fields, csvField{value: buf.String(), null: !quoted && buf.Len() == 0})
		buf.Reset()
		quoted = false
	}
	for {
		b, err := c.r.ReadByte()
		if err == io.EOF {
			if inQuotes {
				return nil, errors.New("CSV 引号未闭合")
			}
			if !started {
				return nil, io.EOF
			}
			finish()
			return fields, nil
		}
		if err != nil {
			return nil, err
		}
		started = true
		if inQuotes {
			if b != '"' {
				buf.WriteByte(b)
				continue
			}
			next, err := c.r.ReadByte()
			if err == nil && next == '"' {
				buf.WriteByte('"')
				continue
			}
			if err == nil {
				_ = c.r.UnreadByte()
			}
			inQuotes = false
			continue
		}
		switch b {
		case ',':
			finish()
		case '\n':
			finish()
			return fields, nil
		case '\r':
		case '"':
			if buf.Len() != 0 || quoted {
				return nil, errors.New("CSV 字段中间出现非法引号")
			}
			quoted, inQuotes = true, true
		default:
			buf.WriteByte(b)
		}
	}
}

func parseCSVTimestampMS(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"} {
		if at, err := time.Parse(layout, raw); err == nil {
			return at.UTC().UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("无法解析 data_time %q", raw)
}

func parseCSVCell(colType snapshot.ColumnType, f csvField) (snapshot.BarValue, error) {
	if f.null {
		return snapshot.BarValue{Null: true}, nil
	}
	switch colType {
	case snapshot.ColumnTypeDouble:
		s := strings.TrimSpace(f.value)
		if s == "" || strings.EqualFold(s, "null") || strings.EqualFold(s, "nan") {
			return snapshot.BarValue{Null: true}, nil
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return snapshot.BarValue{}, fmt.Errorf("非法浮点数 %q：%w", s, err)
		}
		if math.IsNaN(v) {
			return snapshot.BarValue{Null: true}, nil
		}
		return snapshot.BarValue{Float: v}, nil
	case snapshot.ColumnTypeInt:
		s := strings.TrimSpace(f.value)
		if s == "" || strings.EqualFold(s, "null") {
			return snapshot.BarValue{Null: true}, nil
		}
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			return snapshot.BarValue{Int: v}, nil
		}
		// 容忍浮点形式的整数（如 3.0），但校验 64 位整数范围防止静默溢出。
		if fv, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(fv) && !math.IsInf(fv, 0) &&
			math.Trunc(fv) == fv && fv >= float64(math.MinInt64) && fv < float64(1<<63) {
			return snapshot.BarValue{Int: int64(fv)}, nil
		}
		return snapshot.BarValue{}, fmt.Errorf("非法整数 %q", s)
	case snapshot.ColumnTypeBool:
		s := strings.TrimSpace(f.value)
		if s == "" || strings.EqualFold(s, "null") {
			return snapshot.BarValue{Null: true}, nil
		}
		if s == "1" || strings.EqualFold(s, "true") {
			return snapshot.BarValue{Bool: true}, nil
		}
		if s == "0" || strings.EqualFold(s, "false") {
			return snapshot.BarValue{Bool: false}, nil
		}
		return snapshot.BarValue{}, fmt.Errorf("非法布尔值 %q", s)
	default:
		return snapshot.BarValue{Str: f.value}, nil
	}
}

// ---------------------------------------------------------------- 流式外排归并 -> Parquet 写出与缺口统计

type streamTarget struct {
	writer          *snapshot.BarsWriter
	encBlob         *snapshot.EncryptedBlobWriter
	encSink         *sealedEncryptSink
	logicalName     string
	gapTracker      *gapTracker
	firstBySubject  map[string]int64
	firstBarStartMS int64
	lastBarStartMS  int64
	hasRows         bool
}

func newStreamTarget(path string, cols []snapshot.ColumnSchema, perm os.FileMode, datasetID, bar, alignment string, stepMS int64) (*streamTarget, error) {
	w, err := snapshot.NewBarsWriter(path, cols, perm)
	if err != nil {
		return nil, err
	}
	return &streamTarget{
		writer:         w,
		gapTracker:     newGapTracker(datasetID, bar, alignment, stepMS),
		firstBySubject: make(map[string]int64),
	}, nil
}

func newEncryptedStreamTarget(sink *sealedEncryptSink, logicalName string, cols []snapshot.ColumnSchema, datasetID, bar, alignment string, stepMS int64) (*streamTarget, error) {
	_, encBlob, err := sink.openBlob(logicalName)
	if err != nil {
		return nil, err
	}
	w, err := snapshot.NewBarsWriterTo(encBlob, logicalName, cols)
	if err != nil {
		encBlob.Abort()
		return nil, err
	}
	return &streamTarget{
		writer:         w,
		encBlob:        encBlob,
		encSink:        sink,
		logicalName:    logicalName,
		gapTracker:     newGapTracker(datasetID, bar, alignment, stepMS),
		firstBySubject: make(map[string]int64),
	}, nil
}

func (st *streamTarget) writeRow(row snapshot.BarRow) error {
	if err := st.writer.WriteRow(row); err != nil {
		return err
	}
	if !st.hasRows {
		st.hasRows = true
		st.firstBarStartMS = row.BarStart
		st.lastBarStartMS = row.BarStart
	} else {
		if row.BarStart < st.firstBarStartMS {
			st.firstBarStartMS = row.BarStart
		}
		if row.BarStart > st.lastBarStartMS {
			st.lastBarStartMS = row.BarStart
		}
	}
	if prev, ok := st.firstBySubject[row.SubjectID]; !ok || row.BarStart < prev {
		st.firstBySubject[row.SubjectID] = row.BarStart
	}
	st.gapTracker.observe(row.BarStart, row.SubjectID, row.SeriesTag)
	return nil
}

func (st *streamTarget) abort() {
	if st == nil {
		return
	}
	if st.writer != nil {
		st.writer.Abort()
	}
	if st.encBlob != nil {
		st.encBlob.Abort()
	}
}

type streamTargetSummary struct {
	Digest         snapshot.FileDigest
	Dataset        snapshot.DatasetManifest
	Gap            snapshot.DatasetGapSummary
	FirstBySubject map[string]int64
}

func (st *streamTarget) finish(src DatasetSource, orderedCols []snapshot.ColumnSchema) (streamTargetSummary, error) {
	digest, err := st.writer.Close()
	if err != nil {
		if st.encBlob != nil {
			st.encBlob.Abort()
		}
		return streamTargetSummary{}, err
	}
	if st.encBlob != nil {
		blobSum, err := st.encBlob.Close()
		if err != nil {
			return streamTargetSummary{}, err
		}
		st.encSink.recordBlob(st.logicalName, blobSum)
	}
	hasClose := false
	for _, c := range orderedCols {
		if c.Name == panel.CloseField {
			hasClose = true
			break
		}
	}
	dm := snapshot.DatasetManifest{
		DatasetID:      src.DatasetID,
		Bar:            src.Bar,
		File:           digest.Path,
		MarketType:     src.MarketType,
		Alignment:      src.Alignment,
		SubjectTags:    append([]string(nil), src.SubjectTags...),
		HasCloseColumn: hasClose,
		Columns:        orderedCols,
		Rows:           digest.Rows,
	}
	if st.hasRows {
		dm.FirstBarStart = time.UnixMilli(st.firstBarStartMS).UTC().Format(time.RFC3339)
		dm.LastBarStart = time.UnixMilli(st.lastBarStartMS).UTC().Format(time.RFC3339)
	}
	return streamTargetSummary{
		Digest:         digest,
		Dataset:        dm,
		Gap:            st.gapTracker.summary(),
		FirstBySubject: st.firstBySubject,
	}, nil
}

type seriesPair struct {
	subject string
	tag     string
}

type gapTracker struct {
	datasetID          string
	bar                string
	alignment          string
	stepMS             int64
	lastBySeries       map[seriesPair]int64
	subjectsWithGaps   map[string]struct{}
	realRows           int64
	internalGapRows    int64
	maxConsecutiveGap  int
	firstObservedMS    int64
	lastObservedMS     int64
	lastDistinctBarMS  int64
	distinctBarPeriods int
}

func newGapTracker(datasetID, bar, alignment string, stepMS int64) *gapTracker {
	return &gapTracker{
		datasetID:        datasetID,
		bar:              bar,
		alignment:        alignment,
		stepMS:           stepMS,
		lastBySeries:     make(map[seriesPair]int64),
		subjectsWithGaps: make(map[string]struct{}),
	}
}

func (g *gapTracker) observe(barStartMS int64, subjectID, seriesTag string) {
	if g.realRows == 0 {
		g.firstObservedMS = barStartMS
		g.lastObservedMS = barStartMS
		g.lastDistinctBarMS = barStartMS
		g.distinctBarPeriods = 1
	} else {
		if barStartMS > g.lastObservedMS {
			g.lastObservedMS = barStartMS
		}
		if barStartMS != g.lastDistinctBarMS {
			g.lastDistinctBarMS = barStartMS
			g.distinctBarPeriods++
		}
	}
	g.realRows++

	key := seriesPair{subject: subjectID, tag: seriesTag}
	if prev, ok := g.lastBySeries[key]; ok && g.stepMS > 0 && g.alignment != "session" {
		diff := barStartMS - prev
		if diff > g.stepMS && diff%g.stepMS == 0 {
			missed := int(diff/g.stepMS) - 1
			g.internalGapRows += int64(missed)
			if missed > g.maxConsecutiveGap {
				g.maxConsecutiveGap = missed
			}
			g.subjectsWithGaps[subjectID] = struct{}{}
		}
	}
	g.lastBySeries[key] = barStartMS
}

func (g *gapTracker) summary() snapshot.DatasetGapSummary {
	if g.alignment == "session" || g.stepMS <= 0 {
		note := "session_alignment_not_counted"
		if g.alignment != "session" {
			note = "variable_bar_length_not_counted"
		}
		return snapshot.DatasetGapSummary{
			DatasetID:       g.datasetID,
			Bar:             g.bar,
			SeriesCount:     len(g.lastBySeries),
			RealRows:        g.realRows,
			GapCheckSkipped: true,
			GapCheckNote:    note,
		}
	}
	emptyPeriods := 0
	if g.realRows > 0 && g.stepMS > 0 {
		expected := int((g.lastObservedMS-g.firstObservedMS)/g.stepMS) + 1
		if expected > g.distinctBarPeriods {
			emptyPeriods = expected - g.distinctBarPeriods
		}
	}
	return snapshot.DatasetGapSummary{
		DatasetID:         g.datasetID,
		Bar:               g.bar,
		SeriesCount:       len(g.lastBySeries),
		RealRows:          g.realRows,
		InternalGapRows:   g.internalGapRows,
		MaxConsecutiveGap: g.maxConsecutiveGap,
		SubjectsWithGaps:  len(g.subjectsWithGaps),
		EmptyGridPeriods:  emptyPeriods,
	}
}

// resolveSourceColumns 合并数据集元数据列与 CSV 表头，跳过已在元数据中停用的列，并按列名排序。
func resolveSourceColumns(src DatasetSource) ([]snapshot.ColumnSchema, error) {
	byName := make(map[string]snapshot.ColumnSchema, len(src.Columns))
	for _, c := range src.Columns {
		if c.Name == "" || c.Name == "data_time" || c.Name == "subject_id" || c.Name == "series_tag" {
			continue
		}
		if src.DisabledColumns[c.Name] {
			continue
		}
		if c.Fill == "" {
			c.Fill = panel.DefaultFillRule(c.Name)
		}
		byName[c.Name] = c
	}
	for _, path := range src.Files {
		reader, closeFn, err := openArchiveCSV(path, src.SourceDecryptKey, src.SourceDecryptScope)
		if err != nil {
			return nil, err
		}
		header, err := reader.read()
		closeErr := closeFn()
		if errors.Is(err, io.EOF) {
			if closeErr != nil {
				return nil, closeErr
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("读取 %s 表头失败：%w", path, err)
		}
		if closeErr != nil {
			return nil, closeErr
		}
		for i, f := range header {
			name := strings.TrimSpace(f.value)
			if i == 0 {
				name = strings.TrimPrefix(name, "\xef\xbb\xbf")
			}
			if name == "" || name == "data_time" || name == "subject_id" || name == "series_tag" || src.DisabledColumns[name] {
				continue
			}
			if _, exists := byName[name]; !exists {
				byName[name] = snapshot.ColumnSchema{
					Name: name,
					Type: snapshot.ColumnTypeDouble,
					Fill: panel.DefaultFillRule(name),
				}
			}
		}
	}
	out := make([]snapshot.ColumnSchema, 0, len(byName))
	for _, c := range byName {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

type spillHeapItem struct {
	runIdx int
	row    snapshot.BarRow
}

type spillMinHeap []spillHeapItem

func (h spillMinHeap) Len() int { return len(h) }
func (h spillMinHeap) Less(i, j int) bool {
	cmp := snapshot.CompareBarKey(h[i].row, h[j].row)
	if cmp != 0 {
		return cmp < 0
	}
	return h[i].runIdx < h[j].runIdx
}
func (h spillMinHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *spillMinHeap) Push(x any)   { *h = append(*h, x.(spillHeapItem)) }
func (h *spillMinHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

type streamExportOutcome struct {
	Primary streamTargetSummary
	Sealed  *streamTargetSummary
	// FullFirstBySubject 记录 [from, to) 全范围内每个标的在本数据集里的首根行情时刻（供 sealed universe 复用）。
	FullFirstBySubject map[string]int64
}

// barEndMillis 返回一根以 barStartMS 开始的 K 线的收盘上界时刻（UTC 毫秒），用于精确拦截跨封存边界的 K 线与计算快照终点。
func barEndMillis(parsedBar frequency.Bar, alignment string, barStartMS int64) int64 {
	start := time.UnixMilli(barStartMS).UTC()
	if alignment == "session" && parsedBar.Base == frequency.Day1 {
		return start.Add(24 * time.Hour).UnixMilli()
	}
	return parsedBar.End(start).UTC().UnixMilli()
}

// streamDatasetToParquet 流式读取源 CSV/.csv.gz 分区文件，采用受限内存与受限文件句柄的多趟 k 路外排归并，
// 确保严格按 (bar_start, subject_id, series_tag) 排序并去重校验，写出单份 Parquet（或按 sealFrom 切分为 research/sealed 两份）。
func streamDatasetToParquet(
	ctx context.Context,
	src DatasetSource,
	primaryPath string,
	primaryPerm os.FileMode,
	sealFromMS *int64,
	sealedPath string,
	sealedPerm os.FileMode,
	sealEnc *sealedEncryptSink,
	sealedLogicalName string,
	fromMS, toMS *int64,
	maxChunkRows int,
	maxMergeFanIn int,
) (streamExportOutcome, error) {
	if maxChunkRows <= 0 {
		maxChunkRows = defaultMaxChunkRows
	}
	if maxMergeFanIn < 2 {
		maxMergeFanIn = defaultMaxMergeFanIn
	}
	parsedBar, err := frequency.ParseBar(src.Bar)
	if err != nil {
		return streamExportOutcome{}, fmt.Errorf("数据集 %s 频率 %q 无效：%w", src.DatasetID, src.Bar, err)
	}
	stepMS := parsedBar.Base.Duration().Milliseconds()

	orderedCols, err := resolveSourceColumns(src)
	if err != nil {
		return streamExportOutcome{}, err
	}

	var spillKey []byte
	if sealEnc != nil {
		spillKey, err = snapshot.NewRandomKey()
		if err != nil {
			return streamExportOutcome{}, err
		}
		defer snapshot.ZeroBytes(spillKey)
	}

	spillDir, err := os.MkdirTemp("", "moox-snap-sort-*")
	if err != nil {
		return streamExportOutcome{}, fmt.Errorf("创建排序临时目录失败：%w", err)
	}
	defer os.RemoveAll(spillDir)

	var spillFiles []string
	spillSeq := 0
	buf := make([]snapshot.BarRow, 0, min(maxChunkRows, 8192))

	flushSpill := func() error {
		if len(buf) == 0 {
			return nil
		}
		sort.Slice(buf, func(i, j int) bool { return snapshot.CompareBarKey(buf[i], buf[j]) < 0 })
		if spillKey != nil {
			name := fmt.Sprintf("run_%06d.enc", spillSeq)
			spillPath := filepath.Join(spillDir, name)
			spillSeq++
			ew, err := createEncryptedSpillWriter(spillPath, spillKey, name, orderedCols)
			if err != nil {
				return err
			}
			for _, r := range buf {
				if err := ew.WriteRow(r); err != nil {
					ew.Abort()
					return fmt.Errorf("数据集 %s 加密排序分片写入失败：%w", src.DatasetID, err)
				}
			}
			if err := ew.Close(); err != nil {
				return err
			}
			spillFiles = append(spillFiles, spillPath)
			buf = buf[:0]
			return nil
		}
		spillPath := filepath.Join(spillDir, fmt.Sprintf("run_%06d.parquet", spillSeq))
		spillSeq++
		bw, err := snapshot.NewBarsWriter(spillPath, orderedCols, 0o600)
		if err != nil {
			return err
		}
		for _, r := range buf {
			if err := bw.WriteRow(r); err != nil {
				bw.Abort()
				return fmt.Errorf("数据集 %s 排序分片写入失败：%w", src.DatasetID, err)
			}
		}
		if _, err := bw.Close(); err != nil {
			return err
		}
		spillFiles = append(spillFiles, spillPath)
		buf = buf[:0]
		return nil
	}

	internPool := make(map[string]string, 256)
	intern := func(s string) string {
		if s == "" {
			return ""
		}
		if v, ok := internPool[s]; ok {
			return v
		}
		c := strings.Clone(s)
		if len(internPool) < 65536 {
			internPool[c] = c
		}
		return c
	}

	preSealHeaderCols := make(map[string]bool)

	for _, filePath := range src.Files {
		if err := ctx.Err(); err != nil {
			return streamExportOutcome{}, err
		}
		reader, closeFn, err := openArchiveCSV(filePath, src.SourceDecryptKey, src.SourceDecryptScope)
		if err != nil {
			return streamExportOutcome{}, err
		}
		readErr := func() error {
			header, err := reader.read()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("读取 %s 表头失败：%w", filePath, err)
			}
			hdrIdx := make(map[string]int, len(header))
			for i, f := range header {
				name := strings.TrimSpace(f.value)
				if i == 0 {
					name = strings.TrimPrefix(name, "\xef\xbb\xbf")
				}
				hdrIdx[name] = i
			}
			timeCol, ok := hdrIdx["data_time"]
			if !ok {
				return fmt.Errorf("%s 缺少 data_time 列", filePath)
			}
			subjCol, hasSubj := hdrIdx["subject_id"]
			tagCol, hasTag := hdrIdx["series_tag"]

			type colBind struct {
				dstSlot int
				srcIdx  int
				colType snapshot.ColumnType
				colName string
			}
			binds := make([]colBind, 0, len(orderedCols))
			for dstSlot, c := range orderedCols {
				if srcIdx, ok := hdrIdx[c.Name]; ok {
					binds = append(binds, colBind{dstSlot: dstSlot, srcIdx: srcIdx, colType: c.Type, colName: c.Name})
				}
			}

			fileHasPreSealRow := false
			rowCounter := 0
			for {
				rowCounter++
				if rowCounter&1023 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				rec, err := reader.read()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return fmt.Errorf("%s 第 %d 行解析失败：%w", filePath, reader.line, err)
				}
				if len(rec) != len(header) {
					return fmt.Errorf("%s 第 %d 行列数=%d 与表头列数=%d 不一致", filePath, reader.line, len(rec), len(header))
				}
				barStartMS, err := parseCSVTimestampMS(rec[timeCol].value)
				if err != nil {
					return fmt.Errorf("%s 第 %d 行：%w", filePath, reader.line, err)
				}
				if fromMS != nil && barStartMS < *fromMS {
					continue
				}
				if toMS != nil && barStartMS >= *toMS {
					continue
				}
				if sealFromMS != nil && barStartMS < *sealFromMS {
					fileHasPreSealRow = true
				}
				subjectID := "S"
				if hasSubj && subjCol < len(rec) {
					subjectID = intern(strings.TrimSpace(rec[subjCol].value))
				}
				seriesTag := ""
				if hasTag && tagCol < len(rec) {
					seriesTag = intern(strings.TrimSpace(rec[tagCol].value))
				}
				vals := make([]snapshot.BarValue, len(orderedCols))
				for i := range vals {
					vals[i] = snapshot.BarValue{Null: true}
				}
				for _, b := range binds {
					v, err := parseCSVCell(b.colType, rec[b.srcIdx])
					if err != nil {
						return fmt.Errorf("%s 第 %d 行列 %s：%w", filePath, reader.line, b.colName, err)
					}
					vals[b.dstSlot] = v
				}
				buf = append(buf, snapshot.BarRow{
					BarStart:  barStartMS,
					SubjectID: subjectID,
					SeriesTag: seriesTag,
					Values:    vals,
				})
				if len(buf) >= maxChunkRows {
					if err := flushSpill(); err != nil {
						return err
					}
				}
			}
			if fileHasPreSealRow {
				for _, b := range binds {
					preSealHeaderCols[b.colName] = true
				}
			}
			return nil
		}()
		closeErr := closeFn()
		if readErr != nil {
			return streamExportOutcome{}, readErr
		}
		if closeErr != nil {
			return streamExportOutcome{}, fmt.Errorf("关闭 %s 失败：%w", filePath, closeErr)
		}
	}

	// 封存切分模式下，研究段仅保留在封存前分区表头中出现过的列，避免封存后新增列名泄漏到研究段 manifest/Parquet。
	primaryCols := orderedCols
	var primaryColSlots []int
	if sealFromMS != nil && len(preSealHeaderCols) > 0 {
		filtered := make([]snapshot.ColumnSchema, 0, len(orderedCols))
		slots := make([]int, 0, len(orderedCols))
		for idx, c := range orderedCols {
			if preSealHeaderCols[c.Name] {
				filtered = append(filtered, c)
				slots = append(slots, idx)
			}
		}
		if len(filtered) > 0 && len(filtered) < len(orderedCols) {
			primaryCols = filtered
			primaryColSlots = slots
		}
	}

	primaryTarget, err := newStreamTarget(primaryPath, primaryCols, primaryPerm, src.DatasetID, src.Bar, src.Alignment, stepMS)
	if err != nil {
		return streamExportOutcome{}, err
	}
	var sealedTarget *streamTarget
	if sealFromMS != nil {
		if sealEnc != nil {
			sealedTarget, err = newEncryptedStreamTarget(sealEnc, sealedLogicalName, orderedCols, src.DatasetID, src.Bar, src.Alignment, stepMS)
		} else {
			sealedTarget, err = newStreamTarget(sealedPath, orderedCols, sealedPerm, src.DatasetID, src.Bar, src.Alignment, stepMS)
		}
		if err != nil {
			primaryTarget.abort()
			return streamExportOutcome{}, err
		}
	}
	abortTargets := func() {
		primaryTarget.abort()
		sealedTarget.abort()
	}

	fullFirstBySubject := make(map[string]int64)
	var prevEmitted snapshot.BarRow
	hasEmitted := false
	emitRow := func(row snapshot.BarRow) error {
		if hasEmitted {
			cmp := snapshot.CompareBarKey(prevEmitted, row)
			if cmp == 0 {
				return fmt.Errorf("数据集 %s 行情行主键重复：(bar_start=%d, subject_id=%q, series_tag=%q)",
					src.DatasetID, row.BarStart, row.SubjectID, row.SeriesTag)
			}
			if cmp > 0 {
				return fmt.Errorf("数据集 %s 归并输出逆序", src.DatasetID)
			}
		}
		hasEmitted = true
		prevEmitted = snapshot.BarRow{BarStart: row.BarStart, SubjectID: row.SubjectID, SeriesTag: row.SeriesTag}

		if prev, ok := fullFirstBySubject[row.SubjectID]; !ok || row.BarStart < prev {
			fullFirstBySubject[row.SubjectID] = row.BarStart
		}
		if sealFromMS != nil {
			barEndMS := barEndMillis(parsedBar, src.Alignment, row.BarStart)
			if row.BarStart < *sealFromMS && barEndMS > *sealFromMS {
				return fmt.Errorf("数据集 %s(%s) 在 %s 的 K 线（收盘 %s）跨越封存边界 %s，拒绝写入研究目录防未来信息泄漏",
					src.DatasetID, src.Bar,
					time.UnixMilli(row.BarStart).UTC().Format(time.RFC3339),
					time.UnixMilli(barEndMS).UTC().Format(time.RFC3339),
					time.UnixMilli(*sealFromMS).UTC().Format(time.RFC3339))
			}
			if row.BarStart >= *sealFromMS {
				return sealedTarget.writeRow(row)
			}
		}
		if len(primaryColSlots) > 0 {
			projected := make([]snapshot.BarValue, len(primaryColSlots))
			for dst, srcSlot := range primaryColSlots {
				projected[dst] = row.Values[srcSlot]
			}
			return primaryTarget.writeRow(snapshot.BarRow{
				BarStart:  row.BarStart,
				SubjectID: row.SubjectID,
				SeriesTag: row.SeriesTag,
				Values:    projected,
			})
		}
		return primaryTarget.writeRow(row)
	}

	if len(spillFiles) == 0 {
		sort.Slice(buf, func(i, j int) bool { return snapshot.CompareBarKey(buf[i], buf[j]) < 0 })
		for idx, r := range buf {
			if idx&1023 == 0 {
				if err := ctx.Err(); err != nil {
					abortTargets()
					return streamExportOutcome{}, err
				}
			}
			if err := emitRow(r); err != nil {
				abortTargets()
				return streamExportOutcome{}, err
			}
		}
	} else {
		if err := flushSpill(); err != nil {
			abortTargets()
			return streamExportOutcome{}, err
		}
		// 多趟 k 路归并：每趟最多同时打开 maxMergeFanIn 个分片文件，避免大数据集触发 EMFILE。
		for len(spillFiles) > maxMergeFanIn {
			var nextPass []string
			for lo := 0; lo < len(spillFiles); lo += maxMergeFanIn {
				hi := min(lo+maxMergeFanIn, len(spillFiles))
				batch := spillFiles[lo:hi]
				if len(batch) == 1 {
					nextPass = append(nextPass, batch[0])
					continue
				}
				if spillKey != nil {
					name := fmt.Sprintf("merge_%06d.enc", spillSeq)
					mergedPath := filepath.Join(spillDir, name)
					spillSeq++
					ew, err := createEncryptedSpillWriter(mergedPath, spillKey, name, orderedCols)
					if err != nil {
						abortTargets()
						return streamExportOutcome{}, err
					}
					if err := mergeEncryptedRuns(ctx, batch, spillKey, orderedCols, ew.WriteRow); err != nil {
						ew.Abort()
						abortTargets()
						return streamExportOutcome{}, err
					}
					if err := ew.Close(); err != nil {
						abortTargets()
						return streamExportOutcome{}, err
					}
					for _, old := range batch {
						_ = os.Remove(old)
					}
					nextPass = append(nextPass, mergedPath)
					continue
				}
				mergedPath := filepath.Join(spillDir, fmt.Sprintf("merge_%06d.parquet", spillSeq))
				spillSeq++
				bw, err := snapshot.NewBarsWriter(mergedPath, orderedCols, 0o600)
				if err != nil {
					abortTargets()
					return streamExportOutcome{}, err
				}
				if err := mergeParquetRuns(ctx, batch, bw.WriteRow); err != nil {
					bw.Abort()
					abortTargets()
					return streamExportOutcome{}, err
				}
				if _, err := bw.Close(); err != nil {
					abortTargets()
					return streamExportOutcome{}, err
				}
				for _, old := range batch {
					_ = os.Remove(old)
				}
				nextPass = append(nextPass, mergedPath)
			}
			spillFiles = nextPass
		}
		if spillKey != nil {
			if err := mergeEncryptedRuns(ctx, spillFiles, spillKey, orderedCols, emitRow); err != nil {
				abortTargets()
				return streamExportOutcome{}, err
			}
		} else if err := mergeParquetRuns(ctx, spillFiles, emitRow); err != nil {
			abortTargets()
			return streamExportOutcome{}, err
		}
	}

	primarySummary, err := primaryTarget.finish(src, primaryCols)
	if err != nil {
		sealedTarget.abort()
		return streamExportOutcome{}, err
	}
	outcome := streamExportOutcome{
		Primary:            primarySummary,
		FullFirstBySubject: fullFirstBySubject,
	}
	if sealedTarget != nil {
		sealedSummary, err := sealedTarget.finish(src, orderedCols)
		if err != nil {
			return streamExportOutcome{}, err
		}
		outcome.Sealed = &sealedSummary
	}
	return outcome, nil
}

func mergeParquetRuns(ctx context.Context, files []string, emit func(snapshot.BarRow) error) error {
	readers := make([]*snapshot.BarsReader, 0, len(files))
	closeReaders := func() {
		for _, rd := range readers {
			_ = rd.Close()
		}
	}
	defer closeReaders()

	h := &spillMinHeap{}
	heap.Init(h)
	for idx, sp := range files {
		rd, err := snapshot.OpenBarsReader(sp, nil)
		if err != nil {
			return err
		}
		readers = append(readers, rd)
		row, err := rd.Next()
		if errors.Is(err, io.EOF) {
			continue
		}
		if err != nil {
			return err
		}
		heap.Push(h, spillHeapItem{runIdx: idx, row: row})
	}
	emitted := 0
	for h.Len() > 0 {
		emitted++
		if emitted&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		item := heap.Pop(h).(spillHeapItem)
		if err := emit(item.row); err != nil {
			return err
		}
		nextRow, err := readers[item.runIdx].Next()
		if errors.Is(err, io.EOF) {
			continue
		}
		if err != nil {
			return err
		}
		heap.Push(h, spillHeapItem{runIdx: item.runIdx, row: nextRow})
	}
	return nil
}

func mergeEncryptedRuns(ctx context.Context, files []string, key []byte, cols []snapshot.ColumnSchema, emit func(snapshot.BarRow) error) error {
	readers := make([]*encryptedSpillReader, 0, len(files))
	defer func() {
		for _, rd := range readers {
			_ = rd.Close()
		}
	}()

	h := &spillMinHeap{}
	heap.Init(h)
	for idx, sp := range files {
		rd, err := openEncryptedSpillReader(sp, key, filepath.Base(sp), cols)
		if err != nil {
			return err
		}
		readers = append(readers, rd)
		row, err := rd.Next()
		if errors.Is(err, io.EOF) {
			continue
		}
		if err != nil {
			return err
		}
		heap.Push(h, spillHeapItem{runIdx: idx, row: row})
	}
	emitted := 0
	for h.Len() > 0 {
		emitted++
		if emitted&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		item := heap.Pop(h).(spillHeapItem)
		if err := emit(item.row); err != nil {
			return err
		}
		nextRow, err := readers[item.runIdx].Next()
		if errors.Is(err, io.EOF) {
			continue
		}
		if err != nil {
			return err
		}
		heap.Push(h, spillHeapItem{runIdx: item.runIdx, row: nextRow})
	}
	return nil
}
