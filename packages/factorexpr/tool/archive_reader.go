package tool

import (
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr/exec"
)

// FilledColumn 是生产因子引擎提供的虚拟列：填充行为 1、真实行为 0，不要求出现在源 CSV 中。
const FilledColumn = "is_filled"

// FillRule 描述网格上缺失周期的填充规则，与 modules/factor/internal/seriesstore 保持一致。
type FillRule string

const (
	FillPrev      FillRule = "prev"
	FillPrevClose FillRule = "prev_close"
	FillZero      FillRule = "zero"
)

// DefaultFillRule 返回字段默认的缺期填充规则，与 modules/factor/internal/seriessync.DefaultFill 完全一致。
func DefaultFillRule(name string) FillRule {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "open", "high", "low", "close":
		return FillPrevClose
	case "volume", "quote_volume", "amount", "turnover", "turnover_rate", "trades", "trade_num", "trade_count", "num_trades", "count",
		"taker_buy_volume", "taker_buy_quote_volume", "taker_buy_base_volume":
		return FillZero
	default:
		return FillPrev
	}
}

type archiveDatasetMeta struct {
	Frequency string `json:"frequency"`
	Columns   []struct {
		Name       string            `json:"name"`
		Type       string            `json:"type"`
		Attributes map[string]string `json:"attributes"`
	} `json:"columns"`
}

// loadArchiveMeta 尝试读取归档目录下的 dataset.json（若输入是年份子目录则向上查一级）；
// 文件不存在时返回空配置，文件存在但读取或 JSON 解析失败时明确报错（防止静默退回错误的默认填充规则）。
func loadArchiveMeta(inputPath string) (archiveDatasetMeta, error) {
	resolved := inputPath
	if target, err := filepath.EvalSymlinks(inputPath); err == nil {
		resolved = target
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return archiveDatasetMeta{}, nil
	}
	dir := resolved
	if !info.IsDir() {
		dir = filepath.Dir(resolved)
	}
	for _, candidate := range []string{
		filepath.Join(dir, "dataset.json"),
		filepath.Join(filepath.Dir(dir), "dataset.json"),
	} {
		raw, err := os.ReadFile(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return archiveDatasetMeta{}, fmt.Errorf("读取归档元数据 %s 失败：%w", candidate, err)
		}
		var meta archiveDatasetMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			return archiveDatasetMeta{}, fmt.Errorf("解析归档元数据 %s 失败：%w", candidate, err)
		}
		return meta, nil
	}
	return archiveDatasetMeta{}, nil
}

func (m archiveDatasetMeta) fillRuleFor(col string) FillRule {
	for _, c := range m.Columns {
		if c.Name == col {
			switch strings.TrimSpace(c.Attributes["fill"]) {
			case string(FillPrev):
				return FillPrev
			case string(FillPrevClose):
				return FillPrevClose
			case string(FillZero):
				return FillZero
			}
			break
		}
	}
	return DefaultFillRule(col)
}

type timeFilter struct {
	hasFrom bool
	from    time.Time
	hasTo   bool
	to      time.Time
}

func parseTimeFilter(fromRaw, toRaw string) (timeFilter, error) {
	var f timeFilter
	if s := strings.TrimSpace(fromRaw); s != "" {
		at, err := parseTime(s)
		if err != nil {
			return timeFilter{}, fmt.Errorf("--from %w", err)
		}
		f.hasFrom = true
		f.from = at
	}
	if s := strings.TrimSpace(toRaw); s != "" {
		at, err := parseTime(s)
		if err != nil {
			return timeFilter{}, fmt.Errorf("--to %w", err)
		}
		f.hasTo = true
		f.to = at
	}
	if f.hasFrom && f.hasTo && !f.to.After(f.from) {
		return timeFilter{}, errors.New("--to 必须晚于 --from")
	}
	return f, nil
}

func (f timeFilter) match(at time.Time) bool {
	if f.hasFrom && at.Before(f.from) {
		return false
	}
	if f.hasTo && !at.Before(f.to) {
		return false
	}
	return true
}

// partitionCouldOverlap 对符合归档命名（YYYYMMDD.csv(.gz) / YYYYMM.csv(.gz)）的分区文件做保守范围裁剪（±1 天缓冲以兼容任意市场时区）。
func (f timeFilter) partitionCouldOverlap(path string) bool {
	if !f.hasFrom && !f.hasTo {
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
	if f.hasFrom && !end.After(f.from) {
		return false
	}
	if f.hasTo && !start.Before(f.to) {
		return false
	}
	return true
}

// discoverInputFiles 解析单个 .csv / .csv.gz 文件，或递归扫描目录中的归档分区文件（支持软链接目录；跳过隐藏目录、.partial 与 datasets.csv）。
func discoverInputFiles(inputPath string, filter timeFilter) ([]string, error) {
	resolved, err := filepath.EvalSymlinks(inputPath)
	if err != nil {
		// 保留原始 os.Stat 报错语义（文件不存在等）。
		if _, statErr := os.Stat(inputPath); statErr != nil {
			return nil, statErr
		}
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{resolved}, nil
	}
	var files []string
	err = filepath.WalkDir(resolved, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() {
			if p != resolved && strings.HasPrefix(name, ".") {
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
		if !filter.partitionCouldOverlap(p) {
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
		return nil, fmt.Errorf("输入目录 %s 中未找到可读取的 .csv 或 .csv.gz 数据文件", inputPath)
	}
	return files, nil
}

func openCSVReader(path string) (*csv.Reader, func() error, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	if strings.HasSuffix(strings.ToLower(path), ".gz") {
		gz, err := gzip.NewReader(file)
		if err != nil {
			_ = file.Close()
			return nil, nil, fmt.Errorf("打开压缩文件 %s：%w", path, err)
		}
		closeFn := func() error {
			err1 := gz.Close()
			err2 := file.Close()
			if err1 != nil {
				return err1
			}
			return err2
		}
		return csv.NewReader(gz), closeFn, nil
	}
	return csv.NewReader(file), file.Close, nil
}

// rowIdentity 用于跨文件去重检查，避免逐行 fmt.Sprintf 产生大量字符串堆分配。
type rowIdentity struct {
	subject  string
	tag      string
	unixNano int64
}

// barDataRow 采用按列下标定长切片存放值，避免百万行级归档数据下每行分配 map 导致数倍内存放大。
type barDataRow struct {
	time    time.Time
	key     exec.SeriesKey
	numVals []float64
	strVals []string
}

type loadedBarData struct {
	rows        []barDataRow
	columns     map[string]bool
	allColumns  []string
	numColIndex map[string]int
	strColIndex map[string]int
	strColNames []string
	filesRead   int
	meta        archiveDatasetMeta
}

type readBarsOptions struct {
	numericColumns   []string
	stringColumns    []string
	allValueAsString bool // inspect 未指定 --columns 时开启：单遍读取全部非系统列为原始字符串，避免重复解压
	filter           timeFilter
}

// readBarsInput 读取单个 CSV/.csv.gz 文件或归档分区目录，按需要解析数值列与字符串列，支持时间过滤与多文件去重校验。
func readBarsInput(inputPath string, opts readBarsOptions) (loadedBarData, error) {
	files, err := discoverInputFiles(inputPath, opts.filter)
	if err != nil {
		return loadedBarData{}, err
	}
	meta, err := loadArchiveMeta(inputPath)
	if err != nil {
		return loadedBarData{}, err
	}

	numColIndex := make(map[string]int, len(opts.numericColumns))
	var numColNames []string
	for _, col := range opts.numericColumns {
		if col == "" || col == FilledColumn {
			continue
		}
		if _, dup := numColIndex[col]; !dup {
			numColIndex[col] = len(numColNames)
			numColNames = append(numColNames, col)
		}
	}

	strColIndex := make(map[string]int, len(opts.stringColumns))
	var strColNames []string
	for _, col := range opts.stringColumns {
		if col == "" {
			continue
		}
		if _, dup := strColIndex[col]; !dup {
			strColIndex[col] = len(strColNames)
			strColNames = append(strColNames, col)
		}
	}

	systemCols := map[string]bool{"data_time": true, "subject_id": true, "series_tag": true}
	out := loadedBarData{
		columns:     map[string]bool{},
		numColIndex: numColIndex,
		strColIndex: strColIndex,
		filesRead:   len(files),
		meta:        meta,
	}
	var colOrder []string
	seen := make(map[rowIdentity]struct{})
	// 驻留低基数字符串（subject_id、series_tag 及低基数分组列），脱离 encoding/csv 整行底层缓冲，避免未引用宽列常驻内存。
	internPool := make(map[string]string, 256)
	intern := func(s string) string {
		if s == "" {
			return ""
		}
		if v, ok := internPool[s]; ok {
			return v
		}
		cloned := strings.Clone(s)
		if len(internPool) < 65536 {
			internPool[cloned] = cloned
		}
		return cloned
	}
	strInternPool := make(map[string]string, 256)
	cloneOrInternStr := func(s string) string {
		if s == "" {
			return ""
		}
		if v, ok := strInternPool[s]; ok {
			return v
		}
		cloned := strings.Clone(s)
		if len(strInternPool) < 4096 {
			strInternPool[cloned] = cloned
		}
		return cloned
	}

	for _, path := range files {
		reader, closeFn, err := openCSVReader(path)
		if err != nil {
			return loadedBarData{}, err
		}
		readErr := func() error {
			header, err := reader.Read()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("读取 %s 表头：%w", path, err)
			}
			index := make(map[string]int, len(header))
			for i, name := range header {
				name = strings.TrimSpace(strings.TrimPrefix(name, "\xef\xbb\xbf"))
				index[name] = i
				if !out.columns[name] {
					out.columns[name] = true
					colOrder = append(colOrder, name)
				}
				if opts.allValueAsString && name != "" && !systemCols[name] {
					if _, exists := strColIndex[name]; !exists {
						strColIndex[name] = len(strColNames)
						strColNames = append(strColNames, name)
					}
				}
			}
			timeIdx, ok := index["data_time"]
			if !ok {
				return fmt.Errorf("%s 缺少 data_time 列", path)
			}
			subIdx, hasSub := index["subject_id"]
			tagIdx, hasTag := index["series_tag"]

			type colPos struct {
				slot int
				name string
				idx  int
			}
			numCols := make([]colPos, 0, len(numColNames))
			for slot, name := range numColNames {
				if idx, ok := index[name]; ok {
					numCols = append(numCols, colPos{slot: slot, name: name, idx: idx})
				}
			}
			strCols := make([]colPos, 0, len(strColNames))
			for slot, name := range strColNames {
				if idx, ok := index[name]; ok {
					strCols = append(strCols, colPos{slot: slot, name: name, idx: idx})
				}
			}

			numSlots := len(numColNames)
			strSlots := len(strColNames)

			for line := 2; ; line++ {
				record, err := reader.Read()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return fmt.Errorf("%s 第 %d 行：%w", path, line, err)
				}
				if timeIdx >= len(record) {
					return fmt.Errorf("%s 第 %d 行列数不足", path, line)
				}
				at, err := parseTime(record[timeIdx])
				if err != nil {
					return fmt.Errorf("%s 第 %d 行 data_time：%w", path, line, err)
				}
				if !opts.filter.match(at) {
					continue
				}
				key := exec.SeriesKey{Subject: "S"}
				if hasSub && subIdx < len(record) {
					key.Subject = intern(strings.TrimSpace(record[subIdx]))
				}
				if hasTag && tagIdx < len(record) {
					key.Tag = intern(strings.TrimSpace(record[tagIdx]))
				}
				id := rowIdentity{subject: key.Subject, tag: key.Tag, unixNano: at.UnixNano()}
				if _, dup := seen[id]; dup {
					return fmt.Errorf("%s 第 %d 行与前面的行身份重复（subject_id、series_tag、data_time）", path, line)
				}
				seen[id] = struct{}{}

				var numVals []float64
				if numSlots > 0 {
					numVals = make([]float64, numSlots)
					for i := range numVals {
						numVals[i] = math.NaN()
					}
					for _, col := range numCols {
						if col.idx >= len(record) {
							continue
						}
						v, err := parseNumericCell(record[col.idx])
						if err != nil {
							return fmt.Errorf("%s 第 %d 行列 %s：%w", path, line, col.name, err)
						}
						numVals[col.slot] = v
					}
				}
				var strVals []string
				if strSlots > 0 {
					strVals = make([]string, strSlots)
					for _, col := range strCols {
						if col.idx >= len(record) {
							continue
						}
						raw := strings.TrimSpace(record[col.idx])
						if raw != "" && !strings.EqualFold(raw, "null") && !strings.EqualFold(raw, "nan") {
							if opts.allValueAsString {
								strVals[col.slot] = raw
							} else {
								strVals[col.slot] = cloneOrInternStr(raw)
							}
						}
					}
				}
				out.rows = append(out.rows, barDataRow{
					time:    at,
					key:     key,
					numVals: numVals,
					strVals: strVals,
				})
			}
			return nil
		}()
		closeErr := closeFn()
		if readErr != nil {
			return loadedBarData{}, readErr
		}
		if closeErr != nil {
			return loadedBarData{}, fmt.Errorf("关闭文件 %s 失败：%w", path, closeErr)
		}
	}
	out.allColumns = colOrder
	out.strColNames = strColNames
	return out, nil
}

func (d *loadedBarData) numVal(row barDataRow, col string) float64 {
	slot, ok := d.numColIndex[col]
	if !ok || slot >= len(row.numVals) {
		return math.NaN()
	}
	return row.numVals[slot]
}

func (d *loadedBarData) strVal(row barDataRow, col string) string {
	slot, ok := d.strColIndex[col]
	if !ok || slot >= len(row.strVals) {
		return ""
	}
	return row.strVals[slot]
}

func parseNumericCell(raw string) (float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "null") || strings.EqualFold(raw, "nan") {
		return math.NaN(), nil
	}
	if strings.EqualFold(raw, "true") {
		return 1, nil
	}
	if strings.EqualFold(raw, "false") {
		return 0, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("不是数值：%q", raw)
	}
	return v, nil
}

type panelBuildResult struct {
	panel            *exec.Panel
	realPresent      [][]bool
	emptyGridPeriods int
}

// buildPanelFromBars 按给定时间网格装配 exec.Panel；fillGaps 为真时严格按生产 seriesstore.fillRow 规则
// （prev_close / zero / prev，按数据集是否含 close 列判定是否回退，并维护虚拟列 is_filled）
// 填充单条序列在 [firstReal, lastReal] 之间的缺失周期，同时统计全市场无真实行的网格时刻数以检测漏传 --observed-grid。
func buildPanelFromBars(
	loaded *loadedBarData,
	times []time.Time,
	panelColumns []string,
	pad int,
	fillGaps bool,
) (panelBuildResult, error) {
	position := make(map[int64]int, len(times))
	for i, at := range times {
		position[at.UnixNano()] = i
	}
	keySet := make(map[exec.SeriesKey]bool)
	var keys []exec.SeriesKey
	for _, row := range loaded.rows {
		if !keySet[row.key] {
			keySet[row.key] = true
			keys = append(keys, row.key)
		}
	}
	panel, err := exec.NewPanel(len(times)+pad, panelColumns, keys)
	if err != nil {
		return panelBuildResult{}, err
	}

	numSeries := len(panel.Series())
	numTimes := len(times)
	realPresent := make([][]bool, numSeries)
	firstReal := make([]int, numSeries)
	lastReal := make([]int, numSeries)
	periodHasReal := make([]bool, numTimes)
	for s := 0; s < numSeries; s++ {
		realPresent[s] = make([]bool, numTimes)
		firstReal[s] = numTimes
		lastReal[s] = -1
	}

	hasCloseCol := loaded.columns["close"]
	closeSlot, closeLoaded := loaded.numColIndex["close"]
	var closeGrid [][]float64
	if fillGaps && hasCloseCol && closeLoaded {
		closeGrid = make([][]float64, numSeries)
		for s := 0; s < numSeries; s++ {
			closeGrid[s] = make([]float64, numTimes)
			for t := 0; t < numTimes; t++ {
				closeGrid[s][t] = math.NaN()
			}
		}
	}

	panelSlots := make([]int, len(panelColumns))
	filledColIdx := -1
	for c, name := range panelColumns {
		if name == FilledColumn {
			panelSlots[c] = -2
			filledColIdx = c
			continue
		}
		if slot, ok := loaded.numColIndex[name]; ok {
			panelSlots[c] = slot
		} else {
			panelSlots[c] = -1
		}
	}

	for _, row := range loaded.rows {
		s, ok := panel.SeriesIndex(row.key)
		if !ok {
			continue
		}
		ti, ok := position[row.time.UnixNano()]
		if !ok {
			continue
		}
		t := ti + pad
		for c, slot := range panelSlots {
			switch slot {
			case -2:
				panel.Set(c, s, t, 0)
			case -1:
				panel.Set(c, s, t, math.NaN())
			default:
				panel.Set(c, s, t, row.numVals[slot])
			}
		}
		if closeGrid != nil && closeSlot < len(row.numVals) {
			closeGrid[s][ti] = row.numVals[closeSlot]
		}
		panel.MarkPresent(s, t)
		realPresent[s][ti] = true
		periodHasReal[ti] = true
		if ti < firstReal[s] {
			firstReal[s] = ti
		}
		if ti > lastReal[s] {
			lastReal[s] = ti
		}
	}

	emptyPeriods := 0
	for _, has := range periodHasReal {
		if !has {
			emptyPeriods++
		}
	}

	if !fillGaps {
		return panelBuildResult{panel: panel, realPresent: realPresent, emptyGridPeriods: emptyPeriods}, nil
	}

	rules := make([]FillRule, len(panelColumns))
	for c, name := range panelColumns {
		if name == FilledColumn {
			continue
		}
		rules[c] = loaded.meta.fillRuleFor(name)
	}
	closeRule := loaded.meta.fillRuleFor("close")
	prevVals := make([]float64, len(panelColumns))
	for s := 0; s < numSeries; s++ {
		if firstReal[s] > lastReal[s] {
			continue
		}
		prevClose := math.NaN()
		for c := range prevVals {
			prevVals[c] = math.NaN()
		}
		for ti := firstReal[s]; ti <= lastReal[s]; ti++ {
			t := ti + pad
			if realPresent[s][ti] {
				for c, name := range panelColumns {
					if name == FilledColumn {
						continue
					}
					prevVals[c] = panel.Value(c, s, t)
				}
				if closeGrid != nil {
					prevClose = closeGrid[s][ti]
				}
				continue
			}
			// 内部缺失周期：与生产 seriesstore.fillRow 逐位对齐。
			// 只要数据集包含 close 列，FillPrevClose 严格取 prevClose（包括 NaN 传播），不退回本列前值；
			// 且即使 close 未被因子直接引用，也按 closeRule 同步推进 nextClose。
			nextClose := prevClose
			if hasCloseCol && closeRule == FillZero {
				nextClose = 0
			}
			for c, name := range panelColumns {
				if name == FilledColumn {
					panel.Set(c, s, t, 1)
					continue
				}
				var val float64
				switch rules[c] {
				case FillZero:
					val = 0
				case FillPrevClose:
					if hasCloseCol {
						val = prevClose
					} else {
						val = prevVals[c]
					}
				default:
					val = prevVals[c]
				}
				panel.Set(c, s, t, val)
				prevVals[c] = val
				if name == "close" {
					nextClose = val
				}
			}
			prevClose = nextClose
			if filledColIdx >= 0 {
				panel.Set(filledColIdx, s, t, 1)
			}
			panel.MarkPresent(s, t)
		}
	}
	return panelBuildResult{panel: panel, realPresent: realPresent, emptyGridPeriods: emptyPeriods}, nil
}

// checkEvenGridHolidayGuard 防止股票等交易时段数据（无论单标的或多标的）漏传 --observed-grid 时在默认 --fill-gaps 下被静默填充周末/休市并算出错误结果。
func checkEvenGridHolidayGuard(observedGrid, fillGaps bool, numSeries, numTimes, emptyPeriods int) error {
	if observedGrid || !fillGaps || numSeries <= 0 || emptyPeriods < 2 || numTimes == 0 {
		return nil
	}
	ratio := float64(emptyPeriods) / float64(numTimes)
	if ratio >= 0.15 {
		return fmt.Errorf(
			"等距网格上有 %d/%d（%.1f%%）个时刻无任何真实行，疑似含休市/周末/午休跳空的股票数据，请加 --observed-grid（若确为连续市场大段缺口，请先补齐数据或传 --no-fill-gaps）",
			emptyPeriods, numTimes, ratio*100,
		)
	}
	return nil
}

func closeOutputFile(file *os.File, path string) error {
	if file == nil {
		return nil
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("关闭输出文件 %s 失败：%w", path, err)
	}
	return nil
}
