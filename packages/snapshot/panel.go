package snapshot

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/frequency"
)

// ProgramInput 为快照离线因子计算构造统一口径的 ProgramInput（同时收口 observed 与 current 的 RealPresent 截面样本语义）。
func ProgramInput(key, factorID string, factor *factorexpr.Factor) factorexpr.ProgramInput {
	in := factorexpr.ProgramInput{Key: key, FactorID: factorID, Factor: factor, Universe: panel.UniverseCurrent}
	if factor != nil && factor.ObservedHistory() {
		in.Universe = panel.UniverseObserved
	}
	return in
}

// PresentOnlyForInputs 返回与 ProgramInput 列表对应的 exec.Options.PresentOnly 映射。
func PresentOnlyForInputs(inputs []factorexpr.ProgramInput) map[string]bool {
	out := make(map[string]bool, 2)
	for _, in := range inputs {
		if in.Universe != "" {
			out[in.Universe] = true
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PanelLoadOptions 控制从快照 Parquet 装载因子计算面板的行为。
type PanelLoadOptions struct {
	// Columns 是 exec.Panel 需要的输入列（可含虚拟列 panel.FilledColumn）。
	Columns []string
	// Pad 是网格前置留白槽位数（通常取 program.Lookback - 1）。
	Pad int
	// FillGaps 为真时按 manifest 记录的列级 fill 规则执行内部缺期填充；为假时不填充。
	FillGaps bool
	// ObservedGrid 为真时按实际出现的交易时刻建网格（股票休市跳空场景）；否则按 bar 等距建网格。
	ObservedGrid bool
	// From / To 可选过滤加载的 bar_start 范围 [From, To)。
	From *time.Time
	To   *time.Time
	// SeriesTag 非空时仅装载该 series_tag 的序列。
	SeriesTag string
}

// PanelParquetSource 描述一段用于装载计算面板的 Parquet 行情源，支持本地文件路径或内存 io.ReaderAt + Size，
// 以及可选的 [MinBarStartMS, MaxBarStartMS) 子区间过滤（同时服务明文磁盘快照、纯内存解密与研究+封存拼接快照）。
type PanelParquetSource struct {
	Path          string
	ReaderAt      io.ReaderAt
	Size          int64
	Dataset       DatasetManifest
	MinBarStartMS *int64
	MaxBarStartMS *int64
}

// LoadedPanel 是快照行情文件经统一 panel.Builder 装配后的计算面板与时间轴。
type LoadedPanel struct {
	Built   *panel.Built
	Times   []time.Time
	Dataset DatasetManifest
}

// LoadDatasetPanel 从快照目录读取指定 (datasetID, bar) 的 Parquet 行情，
// 结合 manifest.json 中保留的列级 fill 规则，通过两遍流式扫描与 packages/factorexpr/panel.Builder
// 构造 exec.Panel 与独立 RealPresent 掩码（零 []rawObs 全表驻留缓冲）。
func LoadDatasetPanel(snapshotDir, datasetID, bar string, opts PanelLoadOptions) (*LoadedPanel, error) {
	manifest, err := ReadManifest(snapshotDir)
	if err != nil {
		return nil, err
	}
	var ds *DatasetManifest
	for i := range manifest.Datasets {
		if manifest.Datasets[i].DatasetID == datasetID && manifest.Datasets[i].Bar == bar {
			ds = &manifest.Datasets[i]
			break
		}
	}
	if ds == nil {
		return nil, fmt.Errorf("快照 %s 中不存在数据集 (%s, %s)", snapshotDir, datasetID, bar)
	}
	if ds.File == "" || ds.File == "." || ds.File == ".." || filepath.Base(ds.File) != ds.File || strings.ContainsAny(ds.File, `/\`) {
		return nil, fmt.Errorf("快照数据集 (%s, %s) 文件名非法：%q", datasetID, bar, ds.File)
	}
	barsPath := filepath.Join(snapshotDir, ds.File)
	return LoadDatasetPanelFromSources(*ds, []PanelParquetSource{{
		Path:    barsPath,
		Dataset: *ds,
	}}, opts)
}

type openedPanelSource struct {
	src        PanelParquetSource
	file       *os.File
	pf         *parquet.File
	metaSchema *parquet.Schema
	valTypes   []ColumnType

	pass1Schema *parquet.Schema
	p1BarCol    int
	p1SubjCol   int
	p1TagCol    int

	pass2Schema *parquet.Schema
	p2BarCol    int
	p2SubjCol   int
	p2TagCol    int
	p2ValCols   []int
}

func (o *openedPanelSource) closeFile() {
	if o.file != nil {
		_ = o.file.Close()
		o.file = nil
	}
}

func openPanelParquetSource(src PanelParquetSource, fallbackDS DatasetManifest, reqCols []string) (*openedPanelSource, error) {
	dsMeta := src.Dataset
	if dsMeta.DatasetID == "" && len(dsMeta.Columns) == 0 {
		dsMeta = fallbackDS
	}

	var (
		osFile *os.File
		pf     *parquet.File
		label  string
	)
	switch {
	case src.ReaderAt != nil:
		if src.Size <= 0 {
			return nil, errors.New("内存行情 Parquet 数据为空")
		}
		label = dsMeta.File
		if label == "" {
			label = dsMeta.DatasetID
		}
		var err error
		pf, err = parquet.OpenFile(src.ReaderAt, src.Size)
		if err != nil {
			return nil, fmt.Errorf("解析内存行情 Parquet %s 失败：%w", label, err)
		}
	case src.Path != "":
		label = src.Path
		f, err := os.Open(src.Path)
		if err != nil {
			return nil, fmt.Errorf("打开行情 Parquet 文件 %s 失败：%w", src.Path, err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("读取行情 Parquet 文件信息 %s 失败：%w", src.Path, err)
		}
		pf, err = parquet.OpenFile(f, info.Size())
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("解析行情 Parquet 文件 %s 失败：%w", src.Path, err)
		}
		osFile = f
	default:
		return nil, errors.New("行情 Parquet 数据源未指定文件路径或内存 ReaderAt")
	}

	fileSchema := pf.Schema()
	for _, sysCol := range []string{"bar_start", "subject_id", "series_tag"} {
		if _, ok := fileSchema.Lookup(sysCol); !ok {
			if osFile != nil {
				_ = osFile.Close()
			}
			return nil, fmt.Errorf("%s 缺少 %s 列", label, sysCol)
		}
	}

	byName := make(map[string]ColumnSchema, len(dsMeta.Columns))
	for _, c := range dsMeta.Columns {
		byName[c.Name] = c
	}
	if len(byName) == 0 {
		for _, c := range decodeBarsColumnsMeta(pf, fileSchema) {
			byName[c.Name] = c
		}
	}

	wantPass2 := map[string]bool{
		"bar_start":  true,
		"subject_id": true,
		"series_tag": true,
	}
	valTypes := make([]ColumnType, len(reqCols))
	for i, name := range reqCols {
		col, ok := byName[name]
		if !ok {
			if osFile != nil {
				_ = osFile.Close()
			}
			return nil, fmt.Errorf("%s 缺少请求的列 %s", label, name)
		}
		if _, ok := fileSchema.Lookup(name); !ok {
			if osFile != nil {
				_ = osFile.Close()
			}
			return nil, fmt.Errorf("%s schema 缺少列 %s", label, name)
		}
		valTypes[i] = col.Type
		wantPass2[name] = true
	}

	pass1Group := make(parquet.Group, 3)
	pass2Group := make(parquet.Group, len(wantPass2))
	for _, field := range fileSchema.Fields() {
		fname := field.Name()
		if fname == "bar_start" || fname == "subject_id" || fname == "series_tag" {
			pass1Group[fname] = field
		}
		if wantPass2[fname] {
			pass2Group[fname] = field
		}
	}
	pass1Schema := parquet.NewSchema("bars_pass1", pass1Group)
	p1BarLeaf, _ := pass1Schema.Lookup("bar_start")
	p1SubjLeaf, _ := pass1Schema.Lookup("subject_id")
	p1TagLeaf, _ := pass1Schema.Lookup("series_tag")

	pass2Schema := parquet.NewSchema("bars_pass2", pass2Group)
	p2BarLeaf, _ := pass2Schema.Lookup("bar_start")
	p2SubjLeaf, _ := pass2Schema.Lookup("subject_id")
	p2TagLeaf, _ := pass2Schema.Lookup("series_tag")
	p2ValCols := make([]int, len(reqCols))
	for i, name := range reqCols {
		leaf, _ := pass2Schema.Lookup(name)
		p2ValCols[i] = leaf.ColumnIndex
	}

	return &openedPanelSource{
		src:         src,
		file:        osFile,
		pf:          pf,
		metaSchema:  fileSchema,
		valTypes:    valTypes,
		pass1Schema: pass1Schema,
		p1BarCol:    p1BarLeaf.ColumnIndex,
		p1SubjCol:   p1SubjLeaf.ColumnIndex,
		p1TagCol:    p1TagLeaf.ColumnIndex,
		pass2Schema: pass2Schema,
		p2BarCol:    p2BarLeaf.ColumnIndex,
		p2SubjCol:   p2SubjLeaf.ColumnIndex,
		p2TagCol:    p2TagLeaf.ColumnIndex,
		p2ValCols:   p2ValCols,
	}, nil
}

func parquetValueAsFloat64(pv parquet.Value, colType ColumnType) float64 {
	if pv.IsNull() {
		return math.NaN()
	}
	switch colType {
	case ColumnTypeDouble:
		if pv.Kind() == parquet.Float {
			return float64(pv.Float())
		}
		return pv.Double()
	case ColumnTypeInt:
		if pv.Kind() == parquet.Int32 {
			return float64(pv.Int32())
		}
		return float64(pv.Int64())
	case ColumnTypeBool:
		if pv.Boolean() {
			return 1
		}
		return 0
	default:
		return math.NaN()
	}
}

func internParquetString(pv parquet.Value, pool map[string]string) string {
	if pv.Kind() == parquet.ByteArray {
		raw := pv.ByteArray()
		if len(raw) == 0 {
			return ""
		}
		if s, ok := pool[string(raw)]; ok {
			return s
		}
		s := string(raw)
		pool[s] = s
		return s
	}
	s := pv.String()
	if s == "" {
		return ""
	}
	if existing, ok := pool[s]; ok {
		return existing
	}
	pool[s] = s
	return s
}

// LoadDatasetPanelFromSources 使用两遍流式 Parquet 投影扫描器装配计算面板：
//   - 第一遍：仅投影扫描 (bar_start, subject_id, series_tag) 三列（不解压无关值列、不分配 []rawObs 或逐行 []float64），
//     收集有序序列键、构建并校验时间网格；
//   - 第二遍：按已确定的 (T, S) 维度一次性创建 panel.Builder，仅投影读取目标请求列（及隐式 close 填缺列），
//     直接定位 (sIdx, tIdx) 写入网格并严检重复 (subject_id, series_tag, bar_start) 主键，随后按序列时间序推进缺期填充。
func LoadDatasetPanelFromSources(ds DatasetManifest, sources []PanelParquetSource, opts PanelLoadOptions) (*LoadedPanel, error) {
	if len(sources) == 0 {
		return nil, errors.New("未提供任何行情 Parquet 数据源")
	}
	if opts.Pad < 0 {
		return nil, fmt.Errorf("面板前置留白不能为负数，得到 %d", opts.Pad)
	}
	parsedBar, err := frequency.ParseBar(ds.Bar)
	if err != nil {
		return nil, fmt.Errorf("数据集 %s 的频率 %q 无效：%w", ds.DatasetID, ds.Bar, err)
	}

	colSchemaByName := make(map[string]ColumnSchema, len(ds.Columns))
	fillRules := make(map[string]panel.FillRule, len(ds.Columns))
	for _, c := range ds.Columns {
		colSchemaByName[c.Name] = c
		fillRules[c.Name] = c.Fill
	}

	seenOptCols := make(map[string]bool, len(opts.Columns))
	reqSet := make(map[string]bool, len(opts.Columns)+1)
	reqCols := make([]string, 0, len(opts.Columns)+1)
	for _, name := range opts.Columns {
		if name == "" {
			return nil, errors.New("列名不能为空")
		}
		if seenOptCols[name] {
			return nil, fmt.Errorf("列 %s 重复", name)
		}
		seenOptCols[name] = true
		if name == panel.FilledColumn {
			continue
		}
		col, ok := colSchemaByName[name]
		if !ok {
			return nil, fmt.Errorf("快照数据集 (%s, %s) 缺少列 %s", ds.DatasetID, ds.Bar, name)
		}
		if !col.Type.IsNumeric() {
			return nil, fmt.Errorf("快照数据集 (%s, %s) 列 %s 类型为 %s（只有数值字段可以作为因子输入）", ds.DatasetID, ds.Bar, name, col.Type)
		}
		if !reqSet[name] {
			reqSet[name] = true
			reqCols = append(reqCols, name)
		}
	}
	if opts.FillGaps && ds.HasCloseColumn && !reqSet[panel.CloseField] {
		reqSet[panel.CloseField] = true
		reqCols = append(reqCols, panel.CloseField)
	}

	reqPos := make(map[string]int, len(reqCols))
	for i, name := range reqCols {
		reqPos[name] = i
	}
	panelSlots := make([]int, len(opts.Columns))
	for c, name := range opts.Columns {
		if name == panel.FilledColumn {
			panelSlots[c] = -2
			continue
		}
		panelSlots[c] = reqPos[name]
	}
	closeReqIdx, hasCloseReq := reqPos[panel.CloseField]

	var fromMS, toMS int64
	hasFrom, hasTo := opts.From != nil, opts.To != nil
	if hasFrom {
		fromMS = opts.From.UTC().UnixMilli()
	}
	if hasTo {
		toMS = opts.To.UTC().UnixMilli()
	}

	opened := make([]*openedPanelSource, 0, len(sources))
	defer func() {
		for _, o := range opened {
			o.closeFile()
		}
	}()
	for _, src := range sources {
		o, oerr := openPanelParquetSource(src, ds, reqCols)
		if oerr != nil {
			return nil, oerr
		}
		opened = append(opened, o)
	}

	// ---------------- 第一遍扫描：仅读取 (bar_start, subject_id, series_tag) 构建网格与序列集 ----------------
	subjIntern := make(map[string]string, 256)
	tagIntern := make(map[string]string, 4)
	keySet := make(map[exec.SeriesKey]bool, 256)
	var keys []exec.SeriesKey

	var (
		matchedRows int64
		firstMS     int64
		lastMS      int64
		seenTS      map[int64]struct{}
		tsMS        []int64
	)
	if opts.ObservedGrid {
		seenTS = make(map[int64]struct{}, 1024)
	}
	isMonthly := !opts.ObservedGrid && parsedBar.Base == frequency.Month1
	var stepMS int64
	if !opts.ObservedGrid && !isMonthly {
		stepMS = parsedBar.Base.Duration().Milliseconds()
		if stepMS <= 0 {
			return nil, fmt.Errorf("频率 %s 步长无效", ds.Bar)
		}
	}

	const scanBatchSize = 1024
	rowBuf := make([]parquet.Row, scanBatchSize)

	for _, o := range opened {
		minMS, maxMS := o.src.MinBarStartMS, o.src.MaxBarStartMS
		rd := parquet.NewReader(o.pf, o.pass1Schema)
		for {
			n, rerr := rd.ReadRows(rowBuf)
			for i := 0; i < n; i++ {
				prow := rowBuf[i]
				barStartMS := prow[o.p1BarCol].Int64()
				if minMS != nil && barStartMS < *minMS {
					continue
				}
				if maxMS != nil && barStartMS >= *maxMS {
					continue
				}
				if hasFrom && barStartMS < fromMS {
					continue
				}
				if hasTo && barStartMS >= toMS {
					continue
				}
				if opts.SeriesTag != "" {
					tagPV := prow[o.p1TagCol]
					if tagPV.Kind() == parquet.ByteArray {
						if string(tagPV.ByteArray()) != opts.SeriesTag {
							continue
						}
					} else if tagPV.String() != opts.SeriesTag {
						continue
					}
				}
				subj := internParquetString(prow[o.p1SubjCol], subjIntern)
				tag := opts.SeriesTag
				if tag == "" {
					tag = internParquetString(prow[o.p1TagCol], tagIntern)
				}
				key := exec.SeriesKey{Subject: subj, Tag: tag}
				if !keySet[key] {
					keySet[key] = true
					keys = append(keys, key)
				}

				if matchedRows == 0 {
					firstMS = barStartMS
					lastMS = barStartMS
				} else {
					if barStartMS < firstMS {
						firstMS = barStartMS
					}
					if barStartMS > lastMS {
						lastMS = barStartMS
					}
				}
				matchedRows++

				if opts.ObservedGrid {
					if _, ok := seenTS[barStartMS]; !ok {
						seenTS[barStartMS] = struct{}{}
						tsMS = append(tsMS, barStartMS)
					}
				}
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				_ = rd.Close()
				return nil, fmt.Errorf("扫描行情 Parquet 时间索引失败：%w", rerr)
			}
		}
		if cerr := rd.Close(); cerr != nil {
			return nil, cerr
		}
	}

	if matchedRows == 0 {
		return nil, errors.New("所选范围内没有行情行")
	}

	var (
		times       []time.Time
		useStepGrid bool
	)
	if opts.ObservedGrid {
		slices.Sort(tsMS)
		if len(tsMS) > 10_000_000 {
			return nil, errors.New("时间网格超过一千万个时刻，请缩小范围")
		}
		times = make([]time.Time, len(tsMS))
		for i, ms := range tsMS {
			times[i] = time.UnixMilli(ms).UTC()
		}
	} else {
		first := time.UnixMilli(firstMS).UTC()
		if !parsedBar.Aligned(first) {
			return nil, fmt.Errorf("首根时刻 %s 未按频率 %s 对齐", first.Format(time.RFC3339Nano), parsedBar)
		}
		if isMonthly {
			last := time.UnixMilli(lastMS).UTC()
			if !parsedBar.Aligned(last) {
				return nil, fmt.Errorf("末根时刻 %s 未按频率 %s 对齐", last.Format(time.RFC3339Nano), parsedBar)
			}
			for cur := first; !cur.After(last); cur = cur.AddDate(0, 1, 0) {
				times = append(times, cur)
				tsMS = append(tsMS, cur.UnixMilli())
				if len(times) > 10_000_000 {
					return nil, errors.New("时间网格超过一千万个时刻，请缩小范围")
				}
			}
		} else {
			numSteps := (lastMS-firstMS)/stepMS + 1
			if numSteps > 10_000_000 {
				return nil, errors.New("时间网格超过一千万个时刻，请缩小范围")
			}
			times = make([]time.Time, int(numSteps))
			for i := int64(0); i < numSteps; i++ {
				times[i] = time.UnixMilli(firstMS + i*stepMS).UTC()
			}
			useStepGrid = true
		}
	}

	closeRule := fillRules[panel.CloseField]
	if closeRule == "" {
		closeRule = panel.DefaultFillRule(panel.CloseField)
	}
	builder, err := panel.NewBuilder(panel.Options{
		Times:          len(times),
		Pad:            opts.Pad,
		Columns:        opts.Columns,
		Series:         keys,
		FillGaps:       opts.FillGaps,
		FillRules:      fillRules,
		HasCloseColumn: ds.HasCloseColumn,
		CloseFillRule:  closeRule,
	})
	if err != nil {
		return nil, err
	}

	// ---------------- 第二遍扫描：仅读取请求值列，直接定位 (sIdx, tIdx) 写入网格并严检重复行 ----------------
	vals := make([]float64, len(opts.Columns))
	clear(rowBuf)

	locateTimeIdx := func(barStartMS int64) (int, error) {
		if useStepGrid {
			diff := barStartMS - firstMS
			if diff < 0 || diff > lastMS-firstMS || diff%stepMS != 0 {
				return -1, fmt.Errorf("时刻 %s 不在频率 %s 网格上", time.UnixMilli(barStartMS).UTC().Format(time.RFC3339), ds.Bar)
			}
			return int(diff / stepMS), nil
		}
		ti, ok := slices.BinarySearch(tsMS, barStartMS)
		if !ok {
			return -1, fmt.Errorf("时刻 %s 不在频率 %s 网格上", time.UnixMilli(barStartMS).UTC().Format(time.RFC3339), ds.Bar)
		}
		return ti, nil
	}

	for _, o := range opened {
		minMS, maxMS := o.src.MinBarStartMS, o.src.MaxBarStartMS
		rd := parquet.NewReader(o.pf, o.pass2Schema)
		for {
			n, rerr := rd.ReadRows(rowBuf)
			for i := 0; i < n; i++ {
				prow := rowBuf[i]
				barStartMS := prow[o.p2BarCol].Int64()
				if minMS != nil && barStartMS < *minMS {
					continue
				}
				if maxMS != nil && barStartMS >= *maxMS {
					continue
				}
				if hasFrom && barStartMS < fromMS {
					continue
				}
				if hasTo && barStartMS >= toMS {
					continue
				}
				if opts.SeriesTag != "" {
					tagPV := prow[o.p2TagCol]
					if tagPV.Kind() == parquet.ByteArray {
						if string(tagPV.ByteArray()) != opts.SeriesTag {
							continue
						}
					} else if tagPV.String() != opts.SeriesTag {
						continue
					}
				}
				subj := internParquetString(prow[o.p2SubjCol], subjIntern)
				tag := opts.SeriesTag
				if tag == "" {
					tag = internParquetString(prow[o.p2TagCol], tagIntern)
				}
				key := exec.SeriesKey{Subject: subj, Tag: tag}
				sIdx, ok := builder.SeriesIndex(key)
				if !ok {
					_ = rd.Close()
					return nil, fmt.Errorf("行情扫描期间序列索引不一致：(%q, %q)", subj, tag)
				}
				tIdx, terr := locateTimeIdx(barStartMS)
				if terr != nil {
					_ = rd.Close()
					return nil, terr
				}
				if builder.HasReal(sIdx, tIdx) {
					_ = rd.Close()
					return nil, fmt.Errorf("行情行主键重复：(bar_start=%d, subject_id=%q, series_tag=%q)", barStartMS, subj, tag)
				}

				for c, slot := range panelSlots {
					if slot == -2 {
						vals[c] = 0
						continue
					}
					vals[c] = parquetValueAsFloat64(prow[o.p2ValCols[slot]], o.valTypes[slot])
				}
				closeVal := math.NaN()
				if hasCloseReq {
					closeVal = parquetValueAsFloat64(prow[o.p2ValCols[closeReqIdx]], o.valTypes[closeReqIdx])
				}
				if err := builder.AddRow(sIdx, tIdx, vals, closeVal); err != nil {
					_ = rd.Close()
					return nil, err
				}
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				_ = rd.Close()
				return nil, fmt.Errorf("读取行情 Parquet 值列失败：%w", rerr)
			}
		}
		if cerr := rd.Close(); cerr != nil {
			return nil, cerr
		}
	}

	return &LoadedPanel{
		Built:   builder.Build(),
		Times:   times,
		Dataset: ds,
	}, nil
}
