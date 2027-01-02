package snapshot

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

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

// LoadedPanel 是快照行情文件经统一 panel.Builder 装配后的计算面板与时间轴。
type LoadedPanel struct {
	Built   *panel.Built
	Times   []time.Time
	Dataset DatasetManifest
}

// LoadDatasetPanel 从快照目录读取指定 (datasetID, bar) 的 Parquet 行情，
// 结合 manifest.json 中保留的列级 fill 规则，通过 packages/factorexpr/panel.Builder 构造
// exec.Panel 与独立 RealPresent 掩码。
func LoadDatasetPanel(snapshotDir, datasetID, bar string, opts PanelLoadOptions) (*LoadedPanel, error) {
	manifest, err := ReadManifest(snapshotDir)
	if err != nil {
		return nil, err
	}
	return loadDatasetPanelWithManifest(snapshotDir, manifest, datasetID, bar, opts, func(fileName string, reqCols []string, onRow func(BarRow) error) error {
		_, err := ReadBars(filepath.Join(snapshotDir, fileName), reqCols, onRow)
		return err
	})
}

func loadDatasetPanelWithManifest(
	sourceLabel string,
	manifest Manifest,
	datasetID, bar string,
	opts PanelLoadOptions,
	readBars func(fileName string, reqCols []string, onRow func(BarRow) error) error,
) (*LoadedPanel, error) {
	var ds *DatasetManifest
	for i := range manifest.Datasets {
		if manifest.Datasets[i].DatasetID == datasetID && manifest.Datasets[i].Bar == bar {
			ds = &manifest.Datasets[i]
			break
		}
	}
	if ds == nil {
		return nil, fmt.Errorf("快照 %s 中不存在数据集 (%s, %s)", sourceLabel, datasetID, bar)
	}
	if ds.File == "" || ds.File == "." || ds.File == ".." || filepath.Base(ds.File) != ds.File || strings.ContainsAny(ds.File, `/\`) {
		return nil, fmt.Errorf("快照数据集 (%s, %s) 文件名非法：%q", datasetID, bar, ds.File)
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

	reqSet := make(map[string]bool, len(opts.Columns)+1)
	reqCols := make([]string, 0, len(opts.Columns)+1)
	for _, name := range opts.Columns {
		if name == panel.FilledColumn {
			continue
		}
		col, ok := colSchemaByName[name]
		if !ok {
			return nil, fmt.Errorf("快照数据集 (%s, %s) 缺少列 %s", datasetID, bar, name)
		}
		if !col.Type.IsNumeric() {
			return nil, fmt.Errorf("快照数据集 (%s, %s) 列 %s 类型为 %s（只有数值字段可以作为因子输入）", datasetID, bar, name, col.Type)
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

	var fromMS, toMS int64
	hasFrom, hasTo := opts.From != nil, opts.To != nil
	if hasFrom {
		fromMS = opts.From.UTC().UnixMilli()
	}
	if hasTo {
		toMS = opts.To.UTC().UnixMilli()
	}

	type rawObs struct {
		barStartMS int64
		key        exec.SeriesKey
		vals       []float64
		closeVal   float64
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

	var rows []rawObs
	keySet := make(map[exec.SeriesKey]bool)
	var keys []exec.SeriesKey

	err = readBars(ds.File, reqCols, func(row BarRow) error {
		if hasFrom && row.BarStart < fromMS {
			return nil
		}
		if hasTo && row.BarStart >= toMS {
			return nil
		}
		if opts.SeriesTag != "" && row.SeriesTag != opts.SeriesTag {
			return nil
		}
		key := exec.SeriesKey{Subject: row.SubjectID, Tag: row.SeriesTag}
		if !keySet[key] {
			keySet[key] = true
			keys = append(keys, key)
		}
		vals := make([]float64, len(opts.Columns))
		for c, slot := range panelSlots {
			if slot == -2 {
				vals[c] = 0
				continue
			}
			vals[c] = row.Values[slot].AsFloat64(colSchemaByName[reqCols[slot]].Type)
		}
		closeVal := math.NaN()
		if hasCloseReq {
			closeVal = row.Values[closeReqIdx].AsFloat64(colSchemaByName[panel.CloseField].Type)
		}
		rows = append(rows, rawObs{
			barStartMS: row.BarStart,
			key:        key,
			vals:       vals,
			closeVal:   closeVal,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("所选范围内没有行情行")
	}

	var times []time.Time
	if opts.ObservedGrid {
		seen := make(map[int64]struct{}, len(rows))
		tsMS := make([]int64, 0)
		for _, r := range rows {
			if _, ok := seen[r.barStartMS]; !ok {
				seen[r.barStartMS] = struct{}{}
				tsMS = append(tsMS, r.barStartMS)
			}
		}
		slices.Sort(tsMS)
		times = make([]time.Time, len(tsMS))
		for i, ms := range tsMS {
			times[i] = time.UnixMilli(ms).UTC()
		}
	} else {
		firstMS, lastMS := rows[0].barStartMS, rows[0].barStartMS
		for _, r := range rows[1:] {
			if r.barStartMS < firstMS {
				firstMS = r.barStartMS
			}
			if r.barStartMS > lastMS {
				lastMS = r.barStartMS
			}
		}
		first := time.UnixMilli(firstMS).UTC()
		if !parsedBar.Aligned(first) {
			return nil, fmt.Errorf("首根时刻 %s 未按频率 %s 对齐", first.Format(time.RFC3339Nano), parsedBar)
		}
		if parsedBar.Base == frequency.Month1 {
			last := time.UnixMilli(lastMS).UTC()
			if !parsedBar.Aligned(last) {
				return nil, fmt.Errorf("末根时刻 %s 未按频率 %s 对齐", last.Format(time.RFC3339Nano), parsedBar)
			}
			for cur := first; !cur.After(last); cur = cur.AddDate(0, 1, 0) {
				times = append(times, cur)
				if len(times) > 10_000_000 {
					return nil, errors.New("时间网格超过一千万个时刻，请缩小范围")
				}
			}
			valid := make(map[int64]bool, len(times))
			for _, t := range times {
				valid[t.UnixMilli()] = true
			}
			for _, r := range rows {
				if !valid[r.barStartMS] {
					return nil, fmt.Errorf("时刻 %s 不在频率 %s 网格上", time.UnixMilli(r.barStartMS).UTC().Format(time.RFC3339), ds.Bar)
				}
			}
		} else {
			stepMS := parsedBar.Base.Duration().Milliseconds()
			if stepMS <= 0 {
				return nil, fmt.Errorf("频率 %s 步长无效", ds.Bar)
			}
			if (lastMS-firstMS)/stepMS+1 > 10_000_000 {
				return nil, errors.New("时间网格超过一千万个时刻，请缩小范围")
			}
			for _, r := range rows {
				if (r.barStartMS-firstMS)%stepMS != 0 {
					return nil, fmt.Errorf("时刻 %s 不在频率 %s 网格上", time.UnixMilli(r.barStartMS).UTC().Format(time.RFC3339), ds.Bar)
				}
			}
			for ms := firstMS; ms <= lastMS; ms += stepMS {
				times = append(times, time.UnixMilli(ms).UTC())
			}
		}
	}

	pos := make(map[int64]int, len(times))
	for i, t := range times {
		pos[t.UnixMilli()] = i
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
	for _, r := range rows {
		s, ok := builder.SeriesIndex(r.key)
		if !ok {
			continue
		}
		ti, ok := pos[r.barStartMS]
		if !ok {
			continue
		}
		if err := builder.AddRow(s, ti, r.vals, r.closeVal); err != nil {
			return nil, err
		}
	}
	return &LoadedPanel{
		Built:   builder.Build(),
		Times:   times,
		Dataset: cloneDatasetManifest(*ds),
	}, nil
}

func cloneDatasetManifest(ds DatasetManifest) DatasetManifest {
	cp := ds
	if ds.SubjectTags != nil {
		cp.SubjectTags = append([]string(nil), ds.SubjectTags...)
	}
	if ds.Columns != nil {
		cp.Columns = append([]ColumnSchema(nil), ds.Columns...)
	}
	return cp
}
