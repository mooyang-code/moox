package tool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/perfmetrics"
	"github.com/mooyang-code/moox/packages/snapshot"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

const (
	// DefaultMaxLookback 是常驻内存面板默认预留的最大回看期数（前置留白 Pad = MaxLookback - 1）。
	DefaultMaxLookback = 1024
	// DefaultMaxMemoryBytes 是批量因子计算默认允许新增的峰值内存上限（2 GiB）。
	DefaultMaxMemoryBytes int64 = 2 << 30
	// DefaultRedundancySamples 是信号数值查重默认均匀抽取的截面数量。
	DefaultRedundancySamples = 128
	// DefaultRedundancyThreshold 是信号数值查重默认的平均绝对截面 Spearman 秩相关判定阈值。
	DefaultRedundancyThreshold = 0.95

	// finalEnvelopeFileNameCompat 兼容 PR #496 终审加密信封文件名，用于防御性拒绝终审快照目录。
	finalEnvelopeFileNameCompat = "final_envelope.json"
)

// SnapshotLoadOptions 控制从不可变研究快照目录加载常驻内存面板 LoadedDataset 的行为。
type SnapshotLoadOptions struct {
	// DatasetID 指定要加载的数据集 ID；多数据集快照必填，单数据集快照留空时自动选中唯一数据集。
	DatasetID string
	// Bar 指定要加载的 K 线频率；留空时取该数据集唯一的频率。
	Bar string
	// MaxLookback 是常驻面板支持的最大因子回看窗口（默认 1024），固定前置 Pad = MaxLookback - 1。
	MaxLookback int
	// Columns 指定要预加载到 exec.Panel 的数值列；留空时加载该数据集的全部数值列。
	Columns []string
	// GroupColumns 指定需额外保留的字符串/枚举分组列（如 sw_l1），仅真实行填充，按 [timeIdx*numSeries+seriesIdx] 存放。
	GroupColumns []string
	// FillGaps 为真时按 manifest 记录的列级 fill 规则执行内部缺期填充；
	// 当 FillGaps 与 NoFillGaps 均为零值时默认开启（true）；需显式关闭缺期填充请设 NoFillGaps: true。
	FillGaps bool
	// NoFillGaps 为真时关闭内部缺期填充（退回回看空洞屏蔽模式），不得与 FillGaps: true 同时指定。
	NoFillGaps bool
	// ObservedGrid 为真时按实际出现的交易时刻建网格（适用于含休市/午休跳空的股票数据）；否则按 bar 等距建网格。
	ObservedGrid bool
	// Calendar 指定交易日历标识（如 period.DefaultCalendar、"cn_stock"、"hk_stock"、"us_stock"）；
	// 非空时严格按 packages/strategycore/period 校验并计算年化根数，消除固定 4 小时估算偏差。
	Calendar string
	// From / To 可选过滤加载的 bar_start 范围 [From, To)。
	From *time.Time
	To   *time.Time
	// SeriesTag 非空时仅加载该 series_tag 的序列。
	SeriesTag string
}

// LoadedDataset 表示从研究快照只读加载的常驻内存计算面板，构造完成后完全不可变，可安全并发复用。
type LoadedDataset struct {
	SnapshotDir    string
	DatasetID      string
	Freq           string
	MaxLookback    int
	Pad            int
	FillGaps       bool
	ObservedGrid   bool
	Built          *panel.Built
	Times          []time.Time
	NumericColumns []string
	// GroupCols 存放预加载的字符串/枚举分组列，下标为 [timeIdx * numSeries + seriesIdx]；非真实行一律为空串。
	GroupCols      map[string][]string
	Calendar       string
	PeriodsPerYear float64
	Dataset        snapshot.DatasetManifest
	SeriesTag      string

	bar frequency.Bar
}

// FactorEvalInput 描述在常驻 LoadedDataset 上评估单个因子的输入定义与参数取值。
type FactorEvalInput struct {
	FactorID string
	// Spec 是 YAML 因子表达式定义文本；当 Factor 为 nil 时由工具编译（拒绝 udf.*）。
	Spec string
	// Factor 是预编译因子对象（可选，优先于 Spec）；若包含 udf.* 引用将被明确拒绝。
	Factor *factorexpr.Factor
	// Params 是可选的参数覆盖（参数名 -> 数值）；未给出的参数自动补齐因子默认值。
	Params map[string]float64
	// AllowPartialUniverse 保留与因子库 YAML 一致的元数据字段。
	AllowPartialUniverse bool
}

// ReportCalcOptions 控制常驻 LoadedDataset 上的离线因子信号评估参数。
type ReportCalcOptions struct {
	EvalFrom  *time.Time
	EvalTo    *time.Time
	Horizons  []int
	DecayLags []int
	Quantiles int
	PriceCol  string
	AdjCol    string
	GroupCol  string
	SeriesTag string
	Workers   int
	// MaxMemory 限制批量计算允许新增的峰值内存上限（字节，<= 0 时默认 2 GiB）。
	MaxMemory int64
}

// StressCalcOptions 控制常驻 LoadedDataset 上的六维鲁棒性压测参数。
type StressCalcOptions struct {
	EvalFrom        *time.Time
	EvalTo          *time.Time
	Horizon         int
	Quantiles       int
	PriceCol        string
	OpenCol         string
	AdjCol          string
	GroupCol        string
	LiquidityCol    string
	CapCol          string
	LiquidityWindow int
	SeriesTag       string
	Workers         int
	// MaxMemory 限制压测计算允许新增的峰值内存上限（字节，<= 0 时默认 2 GiB）。
	MaxMemory int64
	// HideParamPoints 为真时剥离参数邻域各点夏普/RankIC 明文及极值统计，
	// 仅保留是否触发尖峰告警与最大回落幅度，防止在探索阶段基于邻域明细做网格调参。
	HideParamPoints bool
}

// ExternalTrialStats 是外部权威账本传入的跨试验统计量，内部通过保守 DSR（含 1/(T-1) 零假设方差下限）核算。
type ExternalTrialStats struct {
	TotalTrials          int     `json:"total_trials"`
	AnnualizedSRVariance float64 `json:"annualized_sr_variance"`
	IdeaID               string  `json:"idea_id,omitempty"`
}

// RedundancyVector 记录单个因子输出列在均匀抽样截面上的百分位秩向量。
// Ranks 维度为 [len(SampleTimes)][numSeries]，仅 RealPresent 真实行有效，非真实行或缺失记 NaN。
type RedundancyVector struct {
	ID          string      `json:"id"`
	SampleTimes []int64     `json:"sample_times"`
	Ranks       [][]float64 `json:"ranks"`
}

// RedundancyCheckResult 描述 128 截面秩相关数值查重的判定结果。
type RedundancyCheckResult struct {
	IsRedundant     bool    `json:"is_redundant"`
	MatchedID       string  `json:"matched_id,omitempty"`
	MatchedOutput   string  `json:"matched_output,omitempty"`
	MeanAbsRankCorr float64 `json:"mean_abs_rank_corr"`
	OverlapCrossSec int     `json:"overlap_cross_sec"`
}

// InspectReport 是常驻面板数据体检报告（与 InspectResult 同构）。
type InspectReport = InspectResult

// FactorReportItem 是 EvaluateReportOnLoaded 返回的单因子输出列信号评估结果。
type FactorReportItem struct {
	FactorReport
	PeriodsPerYear float64 `json:"periods_per_year,omitempty"`
}

// FactorStressItem 是 EvaluateStressOnLoaded 返回的单因子输出列六维压测结果。
type FactorStressItem struct {
	FactorStressReport
	// BaseLongShortReturns 是基线多空组合的非重叠时间轴单期收益率序列（与 TrialDSR 同源，供外部复核与保守 DSR 计算）。
	BaseLongShortReturns []float64 `json:"base_long_short_returns,omitempty"`
	// HorizonPeriodsPerYear 是主前瞻期对应的年化换仓期数（PeriodsPerYear / Horizon）。
	HorizonPeriodsPerYear float64 `json:"horizon_periods_per_year,omitempty"`
}

// isEncryptedFinalDirCompat 兼容检测加密封存/终审目录（同时识别 seal_envelope.json 与 final_envelope.json）。
func isEncryptedFinalDirCompat(dir string) bool {
	if snapshot.IsEncryptedSealedDir(dir) {
		return true
	}
	info, err := os.Stat(filepath.Join(dir, finalEnvelopeFileNameCompat))
	return err == nil && !info.IsDir()
}

// isSnapshotDir 判断输入路径是否为研究快照或加密终审快照目录。
func isSnapshotDir(inputPath string) bool {
	if strings.TrimSpace(inputPath) == "" {
		return false
	}
	resolved, err := filepath.EvalSymlinks(inputPath)
	if err != nil {
		return false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return false
	}
	if isEncryptedFinalDirCompat(resolved) {
		return true
	}
	mInfo, err := os.Stat(filepath.Join(resolved, snapshot.ManifestFileName))
	return err == nil && !mInfo.IsDir()
}

func isSafeFlatSnapshotFile(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	return filepath.Base(name) == name && !strings.ContainsAny(name, `/\`)
}

func selectSnapshotDataset(manifest snapshot.Manifest, datasetID, barRaw string) (snapshot.DatasetManifest, error) {
	if len(manifest.Datasets) == 0 {
		return snapshot.DatasetManifest{}, errors.New("快照 manifest.json 不包含任何数据集")
	}
	datasetID = strings.TrimSpace(datasetID)
	barRaw = strings.TrimSpace(barRaw)

	if datasetID == "" {
		seen := make(map[string]struct{}, len(manifest.Datasets))
		ids := make([]string, 0, len(manifest.Datasets))
		for _, ds := range manifest.Datasets {
			if _, ok := seen[ds.DatasetID]; !ok {
				seen[ds.DatasetID] = struct{}{}
				ids = append(ids, ds.DatasetID)
			}
		}
		sort.Strings(ids)
		if len(ids) > 1 {
			return snapshot.DatasetManifest{}, fmt.Errorf("快照包含多个数据集（%s），必须指定 --dataset-id / DatasetID", strings.Join(ids, "、"))
		}
		datasetID = ids[0]
	}

	var matched []snapshot.DatasetManifest
	for _, ds := range manifest.Datasets {
		if ds.DatasetID == datasetID {
			matched = append(matched, ds)
		}
	}
	if len(matched) == 0 {
		return snapshot.DatasetManifest{}, fmt.Errorf("快照中不存在数据集 %q", datasetID)
	}

	if barRaw == "" {
		if len(matched) > 1 {
			bars := make([]string, 0, len(matched))
			for _, ds := range matched {
				bars = append(bars, ds.Bar)
			}
			sort.Strings(bars)
			return snapshot.DatasetManifest{}, fmt.Errorf("数据集 %q 包含多个频率（%s），必须指定 --bar / Bar", datasetID, strings.Join(bars, "、"))
		}
		return matched[0], nil
	}

	canonicalBar := barRaw
	if parsed, err := frequency.ParseBar(barRaw); err == nil {
		canonicalBar = parsed.String()
	}
	for _, ds := range matched {
		if ds.Bar == barRaw || ds.Bar == canonicalBar {
			return ds, nil
		}
		if parsed, err := frequency.ParseBar(ds.Bar); err == nil && parsed.String() == canonicalBar {
			return ds, nil
		}
	}
	return snapshot.DatasetManifest{}, fmt.Errorf("快照中不存在数据集 (%s, %s)", datasetID, barRaw)
}

func computePeriodsPerYear(bar frequency.Bar, observedGrid bool, calendar string) float64 {
	calendar = strings.TrimSpace(calendar)
	if calendar != "" {
		if perDay := period.TradingDayBars(calendar, bar.String()); perDay > 0 {
			return float64(period.StockTradingDaysPerYear * perDay)
		}
		dur := bar.Base.NominalDuration()
		if dur <= 0 {
			return 365.0
		}
		return float64(365.0 * (float64(24*time.Hour) / float64(dur)))
	}
	return estimatePeriodsPerYear(bar, observedGrid)
}

func barValueAsString(v snapshot.BarValue, colType snapshot.ColumnType) string {
	if v.Null {
		return ""
	}
	switch colType {
	case snapshot.ColumnTypeDouble:
		if math.IsNaN(v.Float) || math.IsInf(v.Float, 0) {
			return ""
		}
		return strconv.FormatFloat(v.Float, 'g', -1, 64)
	case snapshot.ColumnTypeInt:
		return strconv.FormatInt(v.Int, 10)
	case snapshot.ColumnTypeBool:
		if v.Bool {
			return "true"
		}
		return "false"
	default:
		return strings.TrimSpace(v.Str)
	}
}

// LoadDatasetFromSnapshot 从不可变研究快照目录只读加载指定数据集到常驻内存面板 LoadedDataset。
// 拒绝任何终审/封存快照（Sealed/Final 为真）或加密终审目录；返回的 LoadedDataset 不可变，可并发只读复用。
func LoadDatasetFromSnapshot(snapshotDir string, opts SnapshotLoadOptions) (*LoadedDataset, error) {
	snapshotDir = strings.TrimSpace(snapshotDir)
	if snapshotDir == "" {
		return nil, errors.New("快照目录不能为空")
	}
	if opts.FillGaps && opts.NoFillGaps {
		return nil, errors.New("FillGaps 与 NoFillGaps 不能同时为真")
	}
	fillGaps := !opts.NoFillGaps

	maxLookback := opts.MaxLookback
	if maxLookback == 0 {
		maxLookback = DefaultMaxLookback
	}
	if maxLookback < 1 {
		return nil, fmt.Errorf("MaxLookback 必须为正整数，得到 %d", maxLookback)
	}
	if maxLookback > factorexpr.MaxLookback {
		return nil, fmt.Errorf("MaxLookback=%d 超过上限 %d", maxLookback, factorexpr.MaxLookback)
	}
	pad := maxLookback - 1

	if opts.From != nil && opts.To != nil && !opts.To.After(*opts.From) {
		return nil, errors.New("加载范围终点 To 必须晚于起点 From")
	}

	if isEncryptedFinalDirCompat(snapshotDir) {
		return nil, fmt.Errorf("快照目录 %s 为加密封存/终审目录，研究面板拒绝加载终审快照", snapshotDir)
	}
	manifestPath := filepath.Join(snapshotDir, snapshot.ManifestFileName)
	manifestStat, err := os.Lstat(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("检查快照清单文件 %s 失败：%w", manifestPath, err)
	}
	if !manifestStat.Mode().IsRegular() {
		return nil, fmt.Errorf("快照清单文件 %s 不是常规文件（拒绝软链接或目录）", manifestPath)
	}
	manifest, err := snapshot.ReadManifest(snapshotDir)
	if err != nil {
		return nil, err
	}
	if manifest.Sealed {
		return nil, fmt.Errorf("快照目录 %s 为封存/终审快照，研究面板仅允许只读加载研究快照", snapshotDir)
	}

	dsMeta, err := selectSnapshotDataset(manifest, opts.DatasetID, opts.Bar)
	if err != nil {
		return nil, err
	}
	if !isSafeFlatSnapshotFile(dsMeta.File) {
		return nil, fmt.Errorf("快照数据集 (%s, %s) 文件名非法：%q", dsMeta.DatasetID, dsMeta.Bar, dsMeta.File)
	}
	barsPath := filepath.Join(snapshotDir, dsMeta.File)
	lstatInfo, err := os.Lstat(barsPath)
	if err != nil {
		return nil, fmt.Errorf("检查快照行情文件 %s 失败：%w", barsPath, err)
	}
	if !lstatInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("快照行情文件 %s 不是常规文件（拒绝软链接或目录）", barsPath)
	}

	parsedBar, err := frequency.ParseBar(dsMeta.Bar)
	if err != nil {
		return nil, fmt.Errorf("数据集 %s 的频率 %q 无效：%w", dsMeta.DatasetID, dsMeta.Bar, err)
	}
	calendar := strings.TrimSpace(opts.Calendar)
	if calendar != "" {
		if err := period.CheckCalendar(calendar, parsedBar.String()); err != nil {
			return nil, fmt.Errorf("交易日历 %q 与频率 %q 不兼容：%w", calendar, parsedBar.String(), err)
		}
	}

	colSchemaByName := make(map[string]snapshot.ColumnSchema, len(dsMeta.Columns))
	fillRules := make(map[string]panel.FillRule, len(dsMeta.Columns))
	for _, c := range dsMeta.Columns {
		colSchemaByName[c.Name] = c
		fillRules[c.Name] = c.Fill
	}

	// 解析待预加载数值列：留空时自动加载该数据集全部数值列。
	var numCols []string
	numSeen := make(map[string]bool, len(dsMeta.Columns))
	if len(opts.Columns) == 0 {
		for _, c := range dsMeta.Columns {
			if c.Type.IsNumeric() && !numSeen[c.Name] {
				numSeen[c.Name] = true
				numCols = append(numCols, c.Name)
			}
		}
	} else {
		for _, rawName := range opts.Columns {
			name := strings.TrimSpace(rawName)
			if name == "" || name == panel.FilledColumn {
				continue
			}
			col, ok := colSchemaByName[name]
			if !ok {
				return nil, fmt.Errorf("快照数据集 (%s, %s) 缺少列 %s", dsMeta.DatasetID, dsMeta.Bar, name)
			}
			if !col.Type.IsNumeric() {
				return nil, fmt.Errorf("快照数据集 (%s, %s) 列 %s 类型为 %s（只有数值列可装入计算面板）", dsMeta.DatasetID, dsMeta.Bar, name, col.Type)
			}
			if !numSeen[name] {
				numSeen[name] = true
				numCols = append(numCols, name)
			}
		}
	}

	// 解析待保留的字符串/枚举分组列。
	var groupColNames []string
	groupSeen := make(map[string]bool, len(opts.GroupColumns))
	for _, rawName := range opts.GroupColumns {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		if _, ok := colSchemaByName[name]; !ok {
			return nil, fmt.Errorf("快照数据集 (%s, %s) 缺少分组列 %s", dsMeta.DatasetID, dsMeta.Bar, name)
		}
		if !groupSeen[name] {
			groupSeen[name] = true
			groupColNames = append(groupColNames, name)
		}
	}
	if len(numCols) == 0 && len(groupColNames) == 0 {
		return nil, fmt.Errorf("快照数据集 (%s, %s) 没有可加载的数值列或分组列", dsMeta.DatasetID, dsMeta.Bar)
	}

	// 面板列固定附加虚拟列 is_filled，保证后续任意引用 is_filled 的因子可直接复用常驻面板。
	panelCols := make([]string, 0, len(numCols)+1)
	panelCols = append(panelCols, numCols...)
	panelCols = append(panelCols, panel.FilledColumn)

	// 单遍读取所需全部列：面板数值列 + FillPrevClose 所需的 close + 字符串分组列。
	reqSet := make(map[string]bool, len(numCols)+len(groupColNames)+1)
	reqCols := make([]string, 0, len(numCols)+len(groupColNames)+1)
	addReqCol := func(name string) {
		if !reqSet[name] {
			reqSet[name] = true
			reqCols = append(reqCols, name)
		}
	}
	for _, name := range numCols {
		addReqCol(name)
	}
	if fillGaps && dsMeta.HasCloseColumn {
		addReqCol(panel.CloseField)
	}
	for _, name := range groupColNames {
		addReqCol(name)
	}

	reqPos := make(map[string]int, len(reqCols))
	for i, name := range reqCols {
		reqPos[name] = i
	}
	panelSlots := make([]int, len(panelCols))
	for c, name := range panelCols {
		if name == panel.FilledColumn {
			panelSlots[c] = -2
			continue
		}
		panelSlots[c] = reqPos[name]
	}
	groupSlots := make([]int, len(groupColNames))
	groupTypes := make([]snapshot.ColumnType, len(groupColNames))
	for g, name := range groupColNames {
		groupSlots[g] = reqPos[name]
		groupTypes[g] = colSchemaByName[name].Type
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
	seriesTagFilter := strings.TrimSpace(opts.SeriesTag)

	type rawObs struct {
		barStartMS int64
		key        exec.SeriesKey
		vals       []float64
		closeVal   float64
		groups     []string
	}
	var rows []rawObs
	keySet := make(map[exec.SeriesKey]bool)
	var keys []exec.SeriesKey

	// 驻留低基数字符串以降低长面板内存占用。
	strPool := make(map[string]string, 256)
	intern := func(s string) string {
		if s == "" {
			return ""
		}
		if v, ok := strPool[s]; ok {
			return v
		}
		cloned := strings.Clone(s)
		if len(strPool) < 65536 {
			strPool[cloned] = cloned
		}
		return cloned
	}

	_, err = snapshot.ReadBars(barsPath, reqCols, func(row snapshot.BarRow) error {
		if hasFrom && row.BarStart < fromMS {
			return nil
		}
		if hasTo && row.BarStart >= toMS {
			return nil
		}
		if seriesTagFilter != "" && row.SeriesTag != seriesTagFilter {
			return nil
		}
		key := exec.SeriesKey{Subject: intern(row.SubjectID), Tag: intern(row.SeriesTag)}
		if !keySet[key] {
			keySet[key] = true
			keys = append(keys, key)
		}
		vals := make([]float64, len(panelCols))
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
		var groups []string
		if len(groupSlots) > 0 {
			groups = make([]string, len(groupSlots))
			for g, slot := range groupSlots {
				groups[g] = intern(barValueAsString(row.Values[slot], groupTypes[g]))
			}
		}
		rows = append(rows, rawObs{
			barStartMS: row.BarStart,
			key:        key,
			vals:       vals,
			closeVal:   closeVal,
			groups:     groups,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("所选范围内没有行情行")
	}

	times, err := buildSnapshotTimesGrid(len(rows), func(i int) int64 { return rows[i].barStartMS }, parsedBar, dsMeta.Bar, opts.ObservedGrid)
	if err != nil {
		return nil, err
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
		Pad:            pad,
		Columns:        panelCols,
		Series:         keys,
		FillGaps:       fillGaps,
		FillRules:      fillRules,
		HasCloseColumn: dsMeta.HasCloseColumn,
		CloseFillRule:  closeRule,
	})
	if err != nil {
		return nil, err
	}

	numSeries := len(builder.Series())
	numTimes := len(times)
	var groupCols map[string][]string
	if len(groupColNames) > 0 {
		groupCols = make(map[string][]string, len(groupColNames))
		for _, name := range groupColNames {
			groupCols[name] = make([]string, numTimes*numSeries)
		}
	}

	seenCell := make([]bool, numTimes*numSeries)
	for _, r := range rows {
		s, ok := builder.SeriesIndex(r.key)
		if !ok {
			continue
		}
		ti, ok := pos[r.barStartMS]
		if !ok {
			continue
		}
		cellIdx := ti*numSeries + s
		if seenCell[cellIdx] {
			return nil, fmt.Errorf("快照行情文件 %s 存在重复行键 (bar_start=%d, subject_id=%q, series_tag=%q)",
				dsMeta.File, r.barStartMS, r.key.Subject, r.key.Tag)
		}
		seenCell[cellIdx] = true
		if err := builder.AddRow(s, ti, r.vals, r.closeVal); err != nil {
			return nil, err
		}
		for g, name := range groupColNames {
			groupCols[name][cellIdx] = r.groups[g]
		}
	}

	built := builder.Build()
	return &LoadedDataset{
		SnapshotDir:    snapshotDir,
		DatasetID:      dsMeta.DatasetID,
		Freq:           parsedBar.String(),
		MaxLookback:    maxLookback,
		Pad:            pad,
		FillGaps:       fillGaps,
		ObservedGrid:   opts.ObservedGrid,
		Built:          built,
		Times:          times,
		NumericColumns: numCols,
		GroupCols:      groupCols,
		Calendar:       calendar,
		PeriodsPerYear: computePeriodsPerYear(parsedBar, opts.ObservedGrid, calendar),
		Dataset:        dsMeta,
		SeriesTag:      seriesTagFilter,
		bar:            parsedBar,
	}, nil
}

func buildSnapshotTimesGrid(rowCount int, barStartAt func(int) int64, parsedBar frequency.Bar, rawBar string, observedGrid bool) ([]time.Time, error) {
	if observedGrid {
		seen := make(map[int64]struct{}, rowCount)
		tsMS := make([]int64, 0)
		for i := 0; i < rowCount; i++ {
			ms := barStartAt(i)
			if _, ok := seen[ms]; !ok {
				seen[ms] = struct{}{}
				tsMS = append(tsMS, ms)
			}
		}
		slices.Sort(tsMS)
		times := make([]time.Time, len(tsMS))
		for i, ms := range tsMS {
			times[i] = time.UnixMilli(ms).UTC()
		}
		return times, nil
	}

	firstMS, lastMS := barStartAt(0), barStartAt(0)
	for i := 1; i < rowCount; i++ {
		ms := barStartAt(i)
		if ms < firstMS {
			firstMS = ms
		}
		if ms > lastMS {
			lastMS = ms
		}
	}
	first := time.UnixMilli(firstMS).UTC()
	if !parsedBar.Aligned(first) {
		return nil, fmt.Errorf("首根时刻 %s 未按频率 %s 对齐", first.Format(time.RFC3339Nano), parsedBar)
	}
	var times []time.Time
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
		for i := 0; i < rowCount; i++ {
			ms := barStartAt(i)
			if !valid[ms] {
				return nil, fmt.Errorf("时刻 %s 不在频率 %s 网格上", time.UnixMilli(ms).UTC().Format(time.RFC3339), rawBar)
			}
		}
		return times, nil
	}

	stepMS := parsedBar.Base.Duration().Milliseconds()
	if stepMS <= 0 {
		return nil, fmt.Errorf("频率 %s 步长无效", rawBar)
	}
	if (lastMS-firstMS)/stepMS+1 > 10_000_000 {
		return nil, errors.New("时间网格超过一千万个时刻，请缩小范围")
	}
	for i := 0; i < rowCount; i++ {
		ms := barStartAt(i)
		if (ms-firstMS)%stepMS != 0 {
			return nil, fmt.Errorf("时刻 %s 不在频率 %s 网格上", time.UnixMilli(ms).UTC().Format(time.RFC3339), rawBar)
		}
	}
	for ms := firstMS; ms <= lastMS; ms += stepMS {
		times = append(times, time.UnixMilli(ms).UTC())
	}
	return times, nil
}

// ---------------------------------------------------------------- 公共校验、区间切片、RealPresent 掩码与内存预算

func validateLoadedDataset(ds *LoadedDataset) error {
	if ds == nil || ds.Built == nil || ds.Built.Panel == nil {
		return errors.New("常驻面板 LoadedDataset 为空或未初始化")
	}
	if len(ds.Times) == 0 || ds.Built.Times != len(ds.Times) {
		return errors.New("常驻面板时间轴为空或与面板长度不一致")
	}
	if ds.MaxLookback < 1 || ds.Pad != ds.MaxLookback-1 || ds.Built.Pad != ds.Pad {
		return errors.New("常驻面板 MaxLookback 与前置留白 Pad 不一致")
	}
	return nil
}

func resolveEvalRange(times []time.Time, evalFrom, evalTo *time.Time) (lo, hi int, err error) {
	if evalFrom != nil && evalTo != nil && !evalTo.After(*evalFrom) {
		return 0, 0, errors.New("评估区间终点 evalTo 必须晚于起点 evalFrom")
	}
	lo = 0
	if evalFrom != nil {
		fromUTC := evalFrom.UTC()
		lo = sort.Search(len(times), func(i int) bool { return !times[i].Before(fromUTC) })
	}
	hi = len(times)
	if evalTo != nil {
		toUTC := evalTo.UTC()
		hi = sort.Search(len(times), func(i int) bool { return !times[i].Before(toUTC) })
	}
	if hi <= lo {
		return 0, 0, errors.New("评估时间区间内没有可用的行情时刻")
	}
	return lo, hi, nil
}

type resolvedEvalFactor struct {
	factorID string
	factor   *factorexpr.Factor
	params   map[string]float64
}

func resolveFactorEvalInput(ds *LoadedDataset, in FactorEvalInput) (resolvedEvalFactor, error) {
	factorID := strings.TrimSpace(in.FactorID)
	if factorID == "" {
		return resolvedEvalFactor{}, errors.New("因子评估输入缺少 FactorID")
	}
	f := in.Factor
	if f == nil {
		if strings.TrimSpace(in.Spec) == "" {
			return resolvedEvalFactor{}, fmt.Errorf("因子 %s 缺少 Spec 或预编译 Factor", factorID)
		}
		var err error
		f, err = factorexpr.Compile(in.Spec)
		if err != nil {
			return resolvedEvalFactor{}, fmt.Errorf("编译因子 %s 失败：%w", factorID, err)
		}
	}
	// 强制不变式 2a：拒绝引用自定义 udf.* 算子的因子（不静默降级）。
	if len(f.UDFs) > 0 {
		names := make([]string, len(f.UDFs))
		for i, u := range f.UDFs {
			names[i] = "udf." + u.Name
		}
		return resolvedEvalFactor{}, fmt.Errorf("因子 %s 引用了自定义算子 %s，离线常驻面板不支持自定义算子（udf.*）", factorID, strings.Join(names, "、"))
	}
	// 强制不变式 2b：拒绝 Lookback > ds.MaxLookback 的因子（不静默降级）。
	if f.Lookback > ds.MaxLookback {
		return resolvedEvalFactor{}, fmt.Errorf("因子 %s 回看期 %d 超过常驻面板上限 MaxLookback=%d", factorID, f.Lookback, ds.MaxLookback)
	}
	for _, col := range f.InputColumns {
		if _, ok := ds.Built.Panel.ColumnIndex(col); !ok {
			return resolvedEvalFactor{}, fmt.Errorf("因子 %s 所需输入列 %s 不在已加载面板中", factorID, col)
		}
	}
	resolvedParams := f.Defaults()
	for k, v := range in.Params {
		resolvedParams[k] = v
	}
	if len(in.Params) > 0 || len(f.Params) > 0 {
		if err := f.CheckParams(resolvedParams); err != nil {
			return resolvedEvalFactor{}, fmt.Errorf("因子 %s 参数非法：%w", factorID, err)
		}
	}
	return resolvedEvalFactor{
		factorID: factorID,
		factor:   f,
		params:   resolvedParams,
	}, nil
}

func resolveActiveTags(series []exec.SeriesKey, seriesTag string) ([]string, [][]int, int, string, []bool, error) {
	allTags, allBuckets := groupSeriesByTag(series)
	seriesTag = strings.TrimSpace(seriesTag)
	activeSeries := make([]bool, len(series))
	if seriesTag == "" {
		for i := range activeSeries {
			activeSeries[i] = true
		}
		primaryIdx := pickPrimaryTagBucket(allBuckets)
		primaryTag := ""
		if primaryIdx >= 0 {
			primaryTag = allTags[primaryIdx]
		}
		return allTags, allBuckets, primaryIdx, primaryTag, activeSeries, nil
	}
	for i, t := range allTags {
		if t == seriesTag {
			for _, s := range allBuckets[i] {
				activeSeries[s] = true
			}
			return []string{t}, [][]int{allBuckets[i]}, 0, t, activeSeries, nil
		}
	}
	return nil, nil, -1, "", nil, fmt.Errorf("已加载面板中不存在 series_tag=%q 的序列", seriesTag)
}

func sliceRealPresent(ds *LoadedDataset, lo, hi int, activeSeries []bool) ([][]bool, int) {
	numSeries := len(ds.Built.Panel.Series())
	evalLen := hi - lo
	out := make([][]bool, numSeries)
	totalReal := 0
	for s := 0; s < numSeries; s++ {
		row := make([]bool, evalLen)
		if activeSeries == nil || activeSeries[s] {
			for relT := 0; relT < evalLen; relT++ {
				if ds.Built.IsReal(s, lo+relT) {
					row[relT] = true
					totalReal++
				}
			}
		}
		out[s] = row
	}
	return out, totalReal
}

// extractMaskedEffectivePrice 按强制不变式 1 从 ds.Built.Panel 提取价格矩阵，
// 仅在 ds.Built.IsReal(s, ti) 为真时读取面板值，内部填充行一律掩为 NaN。
func extractMaskedEffectivePrice(ds *LoadedDataset, priceCol, adjCol string, lo, hi int, activeSeries []bool) ([][]float64, error) {
	pIdx, ok := ds.Built.Panel.ColumnIndex(priceCol)
	if !ok {
		return nil, fmt.Errorf("已加载面板缺少价格列 %s", priceCol)
	}
	adjIdx := -1
	if adjCol != "" {
		idx, ok := ds.Built.Panel.ColumnIndex(adjCol)
		if !ok {
			return nil, fmt.Errorf("已加载面板缺少复权因子列 %s", adjCol)
		}
		adjIdx = idx
	}
	numSeries := len(ds.Built.Panel.Series())
	evalLen := hi - lo
	out := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		row := make([]float64, evalLen)
		for relT := 0; relT < evalLen; relT++ {
			row[relT] = math.NaN()
			if activeSeries != nil && !activeSeries[s] {
				continue
			}
			ti := lo + relT
			if !ds.Built.IsReal(s, ti) {
				continue
			}
			px := ds.Built.Panel.Value(pIdx, s, ti+ds.Pad)
			if !isFiniteFloat(px) || px <= 0 {
				continue
			}
			if adjIdx >= 0 {
				adj := ds.Built.Panel.Value(adjIdx, s, ti+ds.Pad)
				if !isFiniteFloat(adj) || adj <= 0 {
					continue
				}
				row[relT] = float64(px * adj)
			} else {
				row[relT] = px
			}
		}
		out[s] = row
	}
	return out, nil
}

// extractMaskedPositiveGrid 按强制不变式 1 提取正值列（如市值列），内部填充行一律掩为 NaN。
func extractMaskedPositiveGrid(ds *LoadedDataset, colName string, lo, hi int, activeSeries []bool) ([][]float64, error) {
	cIdx, ok := ds.Built.Panel.ColumnIndex(colName)
	if !ok {
		return nil, fmt.Errorf("已加载面板缺少列 %s", colName)
	}
	numSeries := len(ds.Built.Panel.Series())
	evalLen := hi - lo
	out := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		row := make([]float64, evalLen)
		for relT := 0; relT < evalLen; relT++ {
			row[relT] = math.NaN()
			if activeSeries != nil && !activeSeries[s] {
				continue
			}
			ti := lo + relT
			if !ds.Built.IsReal(s, ti) {
				continue
			}
			v := ds.Built.Panel.Value(cIdx, s, ti+ds.Pad)
			if isFiniteFloat(v) && v > 0 {
				row[relT] = v
			}
		}
		out[s] = row
	}
	return out, nil
}

// extractMaskedLiquidityGrid 按强制不变式 1 提取流动性列（支持 volume*price 乘积），
// 严格按 ds.Built.IsReal 掩掉 fill=zero 填充行（置 NaN），同时保留真实行的 0 成交进入滚动均额分母。
func extractMaskedLiquidityGrid(ds *LoadedDataset, liqCol, priceCol string, multiplyByPrice bool, lo, hi int, activeSeries []bool) ([][]float64, error) {
	lIdx, ok := ds.Built.Panel.ColumnIndex(liqCol)
	if !ok {
		return nil, fmt.Errorf("已加载面板缺少流动性列 %s", liqCol)
	}
	pIdx := -1
	if multiplyByPrice {
		idx, ok := ds.Built.Panel.ColumnIndex(priceCol)
		if !ok {
			return nil, fmt.Errorf("已加载面板缺少价格列 %s", priceCol)
		}
		pIdx = idx
	}
	numSeries := len(ds.Built.Panel.Series())
	spanLen := hi - lo
	out := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		row := make([]float64, spanLen)
		for relT := 0; relT < spanLen; relT++ {
			row[relT] = math.NaN()
			if activeSeries != nil && !activeSeries[s] {
				continue
			}
			ti := lo + relT
			if !ds.Built.IsReal(s, ti) {
				continue
			}
			lv := ds.Built.Panel.Value(lIdx, s, ti+ds.Pad)
			if !isFiniteFloat(lv) || lv < 0 {
				continue
			}
			if multiplyByPrice {
				px := ds.Built.Panel.Value(pIdx, s, ti+ds.Pad)
				if !isFiniteFloat(px) || px <= 0 {
					continue
				}
				row[relT] = float64(lv * px)
			} else {
				row[relT] = lv
			}
		}
		out[s] = row
	}
	return out, nil
}

func extractMaskedGroupGrid(ds *LoadedDataset, groupCol string, lo, hi int, activeSeries []bool) ([][]string, error) {
	flat, ok := ds.GroupCols[groupCol]
	if !ok {
		return nil, fmt.Errorf("已加载面板缺少分组列 %s（请通过 SnapshotLoadOptions.GroupColumns 预加载）", groupCol)
	}
	numSeries := len(ds.Built.Panel.Series())
	if len(flat) < hi*numSeries {
		return nil, fmt.Errorf("分组列 %s 长度与面板维度不一致", groupCol)
	}
	evalLen := hi - lo
	out := make([][]string, numSeries)
	for s := 0; s < numSeries; s++ {
		row := make([]string, evalLen)
		if activeSeries == nil || activeSeries[s] {
			for relT := 0; relT < evalLen; relT++ {
				ti := lo + relT
				if ds.Built.IsReal(s, ti) {
					row[relT] = flat[ti*numSeries+s]
				}
			}
		}
		out[s] = row
	}
	return out, nil
}

// panelColHasPositiveReal 仅在 RealPresent 真实行上探测列是否包含正有限数值，防止填充行误导自动列探测。
func panelColHasPositiveReal(ds *LoadedDataset, colName string, lo, hi int, activeSeries []bool) bool {
	cIdx, ok := ds.Built.Panel.ColumnIndex(colName)
	if !ok {
		return false
	}
	numSeries := len(ds.Built.Panel.Series())
	for s := 0; s < numSeries; s++ {
		if activeSeries != nil && !activeSeries[s] {
			continue
		}
		for ti := lo; ti < hi; ti++ {
			if !ds.Built.IsReal(s, ti) {
				continue
			}
			v := ds.Built.Panel.Value(cIdx, s, ti+ds.Pad)
			if isFiniteFloat(v) && v > 0 {
				return true
			}
		}
	}
	return false
}

func panelColProductHasPositiveReal(ds *LoadedDataset, colA, colB string, lo, hi int, activeSeries []bool) bool {
	idxA, okA := ds.Built.Panel.ColumnIndex(colA)
	idxB, okB := ds.Built.Panel.ColumnIndex(colB)
	if !okA || !okB {
		return false
	}
	numSeries := len(ds.Built.Panel.Series())
	for s := 0; s < numSeries; s++ {
		if activeSeries != nil && !activeSeries[s] {
			continue
		}
		for ti := lo; ti < hi; ti++ {
			if !ds.Built.IsReal(s, ti) {
				continue
			}
			a := ds.Built.Panel.Value(idxA, s, ti+ds.Pad)
			b := ds.Built.Panel.Value(idxB, s, ti+ds.Pad)
			if isFiniteFloat(a) && isFiniteFloat(b) && a > 0 && b > 0 {
				return true
			}
		}
	}
	return false
}

// gapMaskForSlice 在关闭缺期填充（!ds.FillGaps）模式下计算 [lo, hi) 切片内各因子的回看空洞屏蔽掩码，
// 严格仅扫描 [0, hi)，不触碰 hi 及之后的数据。
func gapMaskForSlice(ds *LoadedDataset, lookbacks map[string]int, lo, hi int) map[string]map[exec.SeriesKey]map[int]bool {
	full := gapMask(ds.Built.Panel, lookbacks, ds.Pad, hi)
	if lo == 0 {
		return full
	}
	out := make(map[string]map[exec.SeriesKey]map[int]bool, len(full))
	for fID, bySeries := range full {
		out[fID] = make(map[exec.SeriesKey]map[int]bool, len(bySeries))
		for key, byT := range bySeries {
			for t := range byT {
				if t >= lo && t < hi {
					if out[fID][key] == nil {
						out[fID][key] = make(map[int]bool)
					}
					out[fID][key][t-lo] = true
				}
			}
		}
	}
	return out
}

func extractSignalGridRange(
	res *exec.Result,
	colIdx, pad, lo, evalLen int,
	realPresent [][]bool,
	masked map[string]map[exec.SeriesKey]map[int]bool,
) [][]float64 {
	numSeries := len(res.Series)
	factorID := res.Columns[colIdx].FactorID
	out := make([][]float64, numSeries)
	for s, key := range res.Series {
		row := make([]float64, evalLen)
		var maskMap map[int]bool
		if masked != nil {
			maskMap = masked[factorID][key]
		}
		for relT := 0; relT < evalLen; relT++ {
			if !realPresent[s][relT] || (maskMap != nil && maskMap[relT]) {
				row[relT] = math.NaN()
				continue
			}
			v := res.Value(colIdx, s, pad+lo+relT)
			if math.IsNaN(v) || math.IsInf(v, 0) {
				row[relT] = math.NaN()
				continue
			}
			row[relT] = v
		}
		out[s] = row
	}
	return out
}

// estimateExecRunBytes 结合 exec.EstimateMemory 估算单次 exec.Run 在已有常驻面板上新增的峰值执行内存（节点峰值缓冲 + 结果）。
func estimateExecRunBytes(program *factorexpr.Program, params map[string][]float64, numSeries, panelLen, start, end int) (int64, exec.Estimate, error) {
	est, err := exec.EstimateMemory(program, params, numSeries, panelLen, start, end)
	if err != nil {
		return 0, exec.Estimate{}, err
	}
	added := est.PeakBuffers + est.Result
	if added < 1 {
		added = 1
	}
	return added, est, nil
}

// computeMemoryBoundedSlots 根据单任务预估内存与预算上限计算最大并发槽位；若单任务超出预算则报错防 OOM。
func computeMemoryBoundedSlots(maxMemory, perTaskBytes int64, maxWorkers int) (int, error) {
	if maxMemory <= 0 {
		maxMemory = DefaultMaxMemoryBytes
	}
	if maxWorkers < 1 {
		maxWorkers = 1
	}
	if perTaskBytes <= 0 {
		return maxWorkers, nil
	}
	if perTaskBytes > maxMemory {
		return 0, fmt.Errorf("单次因子计算预估新增内存 %d 字节超过内存上限 MaxMemory=%d 字节", perTaskBytes, maxMemory)
	}
	slots := int(maxMemory / perTaskBytes)
	if slots < 1 {
		slots = 1
	}
	if slots > maxWorkers {
		slots = maxWorkers
	}
	return slots, nil
}

// memoryGate 实现支持上下文取消的加权内存预算并发闸门，严格保证并发执行中的任务总预估内存不超过 budget。
type memoryGate struct {
	mu      sync.Mutex
	cond    *sync.Cond
	budget  int64
	used    int64
	maxSlot int
	inUse   int
}

func newMemoryGate(budget int64, maxSlots int) *memoryGate {
	if budget <= 0 {
		budget = DefaultMaxMemoryBytes
	}
	if maxSlots < 1 {
		maxSlots = 1
	}
	g := &memoryGate{budget: budget, maxSlot: maxSlots}
	g.cond = sync.NewCond(&g.mu)
	return g
}

func (g *memoryGate) acquire(ctx context.Context, bytes int64) error {
	if bytes > g.budget {
		return fmt.Errorf("单次计算预估新增内存 %d 字节超过内存上限 MaxMemory=%d 字节", bytes, g.budget)
	}
	stop := context.AfterFunc(ctx, func() {
		g.mu.Lock()
		g.cond.Broadcast()
		g.mu.Unlock()
	})
	defer stop()

	g.mu.Lock()
	defer g.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if g.inUse < g.maxSlot && (g.used+bytes <= g.budget || g.inUse == 0) {
			g.used += bytes
			g.inUse++
			return nil
		}
		g.cond.Wait()
	}
}

func (g *memoryGate) release(bytes int64) {
	g.mu.Lock()
	g.used -= bytes
	if g.used < 0 {
		g.used = 0
	}
	g.inUse--
	if g.inUse < 0 {
		g.inUse = 0
	}
	g.cond.Broadcast()
	g.mu.Unlock()
}

// ---------------------------------------------------------------- CheckSignalRedundancy（128 截面秩相关数值查重）

func uniformSampleIndices(lo, hi, sampleCount int) []int {
	evalLen := hi - lo
	if evalLen <= 0 || sampleCount <= 0 {
		return nil
	}
	if evalLen <= sampleCount {
		out := make([]int, evalLen)
		for i := 0; i < evalLen; i++ {
			out[i] = lo + i
		}
		return out
	}
	if sampleCount == 1 {
		return []int{lo + (evalLen-1)/2}
	}
	out := make([]int, sampleCount)
	for k := 0; k < sampleCount; k++ {
		out[k] = lo + (k*(evalLen-1))/(sampleCount-1)
	}
	return out
}

type sampleChunk struct {
	startTI int
	endTI   int
	samples []int // sampleIndices 中的下标位置
}

// buildRedundancyChunks 将抽样截面按因子回看期合并为若干不重叠执行段，
// 既避免回看区间重叠时的重复计算，又在大跨度稀疏抽样时跳过无关中间时段以降低内存与算力开销。
func buildRedundancyChunks(sampleIndices []int, lookback int) []sampleChunk {
	if len(sampleIndices) == 0 {
		return nil
	}
	if lookback < 1 {
		lookback = 1
	}
	chunks := []sampleChunk{{
		startTI: sampleIndices[0],
		endTI:   sampleIndices[0],
		samples: []int{0},
	}}
	for idx := 1; idx < len(sampleIndices); idx++ {
		ti := sampleIndices[idx]
		last := &chunks[len(chunks)-1]
		if ti-last.endTI <= lookback {
			last.endTI = ti
			last.samples = append(last.samples, idx)
		} else {
			chunks = append(chunks, sampleChunk{
				startTI: ti,
				endTI:   ti,
				samples: []int{idx},
			})
		}
	}
	return chunks
}

func redundancyVectorID(factorID string, factor *factorexpr.Factor, outputName string) string {
	if factor != nil && factor.SingleOutput() {
		return factorID
	}
	if outputName == factorID {
		return factorID
	}
	return factorID + "." + outputName
}

// CheckSignalRedundancy 在 [evalFrom, evalTo) 内均匀抽取 sampleCount（默认 128）个截面计算因子输出列
// （绝不读取任何前瞻价格列），提取仅 RealPresent 真实行有效的百分位秩向量，与 existing 逐项计算
// 平均绝对截面 Spearman 秩相关；若 >= threshold（默认 0.95）直接判重复并标记 MatchedID。
func CheckSignalRedundancy(
	ctx context.Context,
	ds *LoadedDataset,
	input FactorEvalInput,
	evalFrom, evalTo *time.Time,
	sampleCount int,
	threshold float64,
	existing []RedundancyVector,
) ([]RedundancyVector, RedundancyCheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, RedundancyCheckResult{}, err
	}
	if err := validateLoadedDataset(ds); err != nil {
		return nil, RedundancyCheckResult{}, err
	}
	if sampleCount == 0 {
		sampleCount = DefaultRedundancySamples
	}
	if sampleCount < 0 {
		return nil, RedundancyCheckResult{}, fmt.Errorf("抽样截面数 sampleCount 不能为负数，得到 %d", sampleCount)
	}
	if threshold == 0 {
		threshold = DefaultRedundancyThreshold
	}
	if !isFiniteFloat(threshold) || threshold <= 0 || threshold > 1 {
		return nil, RedundancyCheckResult{}, fmt.Errorf("查重阈值 threshold 必须在 (0, 1] 内，得到 %v", threshold)
	}

	resolved, err := resolveFactorEvalInput(ds, input)
	if err != nil {
		return nil, RedundancyCheckResult{}, err
	}
	lo, hi, err := resolveEvalRange(ds.Times, evalFrom, evalTo)
	if err != nil {
		return nil, RedundancyCheckResult{}, err
	}

	series := ds.Built.Panel.Series()
	numSeries := len(series)
	for i, ex := range existing {
		if len(ex.SampleTimes) != len(ex.Ranks) {
			return nil, RedundancyCheckResult{}, fmt.Errorf("已有查重向量第 %d 项（%q）的 SampleTimes 长度 %d 与 Ranks 长度 %d 不一致",
				i, ex.ID, len(ex.SampleTimes), len(ex.Ranks))
		}
		for k, row := range ex.Ranks {
			if len(row) != numSeries {
				return nil, RedundancyCheckResult{}, fmt.Errorf("已有查重向量 %q 第 %d 个截面长度 %d 与面板序列数 %d 不一致",
					ex.ID, k, len(row), numSeries)
			}
		}
	}

	sampleIndices := uniformSampleIndices(lo, hi, sampleCount)
	sampleTimes := make([]int64, len(sampleIndices))
	for i, ti := range sampleIndices {
		sampleTimes[i] = ds.Times[ti].UTC().UnixMilli()
	}

	progInputs := []factorexpr.ProgramInput{programInputForFactor(resolved.factorID, resolved.factor)}
	program, err := factorexpr.NewProgram(progInputs)
	if err != nil {
		return nil, RedundancyCheckResult{}, err
	}
	execParams := buildExecParamMap(map[string]map[string]float64{resolved.factorID: resolved.params}, numSeries)
	presentOnly := presentOnlyUniverses(progInputs)
	panelLen := ds.Built.Times + ds.Built.Pad

	// 当 !ds.FillGaps 时，预先计算每条序列在 [0, hi) 内的首个有行时刻，用于还原回看窗口空洞屏蔽。
	var firstPresent []int
	if !ds.FillGaps {
		firstPresent = make([]int, numSeries)
		for s := 0; s < numSeries; s++ {
			firstPresent[s] = -1
			for t := 0; t < hi; t++ {
				if ds.Built.Panel.Present(s, t+ds.Pad) {
					firstPresent[s] = t
					break
				}
			}
		}
	}
	isGapMasked := func(s, ti int) bool {
		if ds.FillGaps {
			return false
		}
		first := firstPresent[s]
		if first < 0 || ti < first {
			return false
		}
		winLo := max(ti-resolved.factor.Lookback+1, first)
		for t := winLo; t <= ti; t++ {
			if !ds.Built.Panel.Present(s, t+ds.Pad) {
				return true
			}
		}
		return false
	}

	// 按因子回看期切分抽样计算段，并受 DefaultMaxMemoryBytes 内存上限保护。
	rawChunks := buildRedundancyChunks(sampleIndices, resolved.factor.Lookback)
	var chunks []sampleChunk
	for _, ch := range rawChunks {
		split, err := splitChunkToMemoryBudget(ch, sampleIndices, program, execParams, numSeries, panelLen, ds.Pad, DefaultMaxMemoryBytes)
		if err != nil {
			return nil, RedundancyCheckResult{}, err
		}
		chunks = append(chunks, split...)
	}

	_, tagBuckets := groupSeriesByTag(series)
	numOut := len(program.Outputs)
	vectors := make([]RedundancyVector, numOut)
	for c, outMeta := range program.Outputs {
		ranks := make([][]float64, len(sampleIndices))
		for k := range ranks {
			row := make([]float64, numSeries)
			for s := range row {
				row[s] = math.NaN()
			}
			ranks[k] = row
		}
		vectors[c] = RedundancyVector{
			ID:          redundancyVectorID(resolved.factorID, resolved.factor, outMeta.Name),
			SampleTimes: append([]int64(nil), sampleTimes...),
			Ranks:       ranks,
		}
	}

	var rawBuf, rankBuf []float64
	for _, ch := range chunks {
		if err := ctx.Err(); err != nil {
			return nil, RedundancyCheckResult{}, err
		}
		execRes, err := exec.Run(ctx, program, ds.Built.Panel, exec.Options{
			Start:       ds.Pad + ch.startTI,
			End:         ds.Pad + ch.endTI,
			Workers:     1,
			Params:      execParams,
			PresentOnly: presentOnly,
		})
		if err != nil {
			return nil, RedundancyCheckResult{}, err
		}
		for _, samplePos := range ch.samples {
			ti := sampleIndices[samplePos]
			panelT := ds.Pad + ti
			for c := 0; c < numOut; c++ {
				dstRow := vectors[c].Ranks[samplePos]
				for _, bucket := range tagBuckets {
					if cap(rawBuf) < len(bucket) {
						rawBuf = make([]float64, len(bucket))
						rankBuf = make([]float64, len(bucket))
					}
					rawBuf = rawBuf[:len(bucket)]
					rankBuf = rankBuf[:len(bucket)]
					for bi, s := range bucket {
						if !ds.Built.IsReal(s, ti) || isGapMasked(s, ti) {
							rawBuf[bi] = math.NaN()
							continue
						}
						v := execRes.Value(c, s, panelT)
						if !isFiniteFloat(v) {
							rawBuf[bi] = math.NaN()
							continue
						}
						rawBuf[bi] = v
					}
					crossSectionRankWithTies(rawBuf, rankBuf)
					for bi, s := range bucket {
						dstRow[s] = rankBuf[bi]
					}
				}
			}
		}
	}

	// 与已有向量库逐项计算平均绝对截面 Spearman 秩相关。
	var best RedundancyCheckResult
	hasMatch := false
	for _, cand := range vectors {
		for _, ex := range existing {
			if err := ctx.Err(); err != nil {
				return nil, RedundancyCheckResult{}, err
			}
			meanAbs, overlap := meanAbsCrossSectionRankCorr(cand, ex, tagBuckets)
			if overlap == 0 {
				continue
			}
			if !hasMatch || meanAbs > best.MeanAbsRankCorr {
				hasMatch = true
				best = RedundancyCheckResult{
					IsRedundant:     meanAbs >= threshold,
					MatchedID:       ex.ID,
					MatchedOutput:   cand.ID,
					MeanAbsRankCorr: meanAbs,
					OverlapCrossSec: overlap,
				}
			}
		}
	}
	return vectors, best, nil
}

func splitChunkToMemoryBudget(
	ch sampleChunk,
	sampleIndices []int,
	program *factorexpr.Program,
	execParams map[string][]float64,
	numSeries, panelLen, pad int,
	maxMemory int64,
) ([]sampleChunk, error) {
	added, _, err := estimateExecRunBytes(program, execParams, numSeries, panelLen, pad+ch.startTI, pad+ch.endTI)
	if err != nil {
		return nil, err
	}
	if added <= maxMemory {
		return []sampleChunk{ch}, nil
	}
	if len(ch.samples) <= 1 {
		return nil, fmt.Errorf("单截面查重计算预估新增内存 %d 字节超过上限 %d 字节", added, maxMemory)
	}
	mid := len(ch.samples) / 2
	leftSamples := ch.samples[:mid]
	rightSamples := ch.samples[mid:]
	leftChunk := sampleChunk{
		startTI: sampleIndices[leftSamples[0]],
		endTI:   sampleIndices[leftSamples[len(leftSamples)-1]],
		samples: leftSamples,
	}
	rightChunk := sampleChunk{
		startTI: sampleIndices[rightSamples[0]],
		endTI:   sampleIndices[rightSamples[len(rightSamples)-1]],
		samples: rightSamples,
	}
	leftOut, err := splitChunkToMemoryBudget(leftChunk, sampleIndices, program, execParams, numSeries, panelLen, pad, maxMemory)
	if err != nil {
		return nil, err
	}
	rightOut, err := splitChunkToMemoryBudget(rightChunk, sampleIndices, program, execParams, numSeries, panelLen, pad, maxMemory)
	if err != nil {
		return nil, err
	}
	return append(leftOut, rightOut...), nil
}

// meanAbsCrossSectionRankCorr 按对齐时间戳计算两个 RedundancyVector 的平均绝对截面 Spearman 秩相关。
func meanAbsCrossSectionRankCorr(a, b RedundancyVector, tagBuckets [][]int) (float64, int) {
	if len(a.SampleTimes) == 0 || len(b.SampleTimes) == 0 {
		return 0, 0
	}
	// 归并匹配共同时间戳（两侧 SampleTimes 均为升序，若无序也用索引表兜底）。
	bIdxByTime := make(map[int64]int, len(b.SampleTimes))
	for j, ts := range b.SampleTimes {
		bIdxByTime[ts] = j
	}
	var xs, ys []float64
	absSum := 0.0
	overlap := 0
	for i, ts := range a.SampleTimes {
		j, ok := bIdxByTime[ts]
		if !ok {
			continue
		}
		rowA := a.Ranks[i]
		rowB := b.Ranks[j]
		dayAbsSum, dayCnt := 0.0, 0
		for _, bucket := range tagBuckets {
			xs = xs[:0]
			ys = ys[:0]
			for _, s := range bucket {
				if s >= len(rowA) || s >= len(rowB) {
					continue
				}
				va, vb := rowA[s], rowB[s]
				if !isFiniteFloat(va) || !isFiniteFloat(vb) {
					continue
				}
				xs = append(xs, va)
				ys = append(ys, vb)
			}
			if corr := spearmanCorrelation(xs, ys); corr != nil {
				dayAbsSum += math.Abs(*corr)
				dayCnt++
			}
		}
		if dayCnt > 0 {
			absSum += dayAbsSum / float64(dayCnt)
			overlap++
		}
	}
	if overlap == 0 {
		return 0, 0
	}
	return absSum / float64(overlap), overlap
}

// ---------------------------------------------------------------- InspectLoaded（常驻面板 6 Tips 体检）

// InspectLoaded 在常驻 LoadedDataset 的 [evalFrom, evalTo) 区间上执行 6 Tips 数据体检，
// 严格仅统计 Built.RealPresent 真实观测行，忽略所有内部缺期填充行。
func InspectLoaded(ctx context.Context, ds *LoadedDataset, evalFrom, evalTo *time.Time, cols []string) (InspectReport, error) {
	if err := ctx.Err(); err != nil {
		return InspectReport{}, err
	}
	if err := validateLoadedDataset(ds); err != nil {
		return InspectReport{}, err
	}
	lo, hi, err := resolveEvalRange(ds.Times, evalFrom, evalTo)
	if err != nil {
		return InspectReport{}, err
	}

	var targetCols []string
	seenCol := make(map[string]bool)
	if len(cols) == 0 {
		for _, c := range ds.NumericColumns {
			if !seenCol[c] {
				seenCol[c] = true
				targetCols = append(targetCols, c)
			}
		}
		var groupNames []string
		for g := range ds.GroupCols {
			if !seenCol[g] {
				groupNames = append(groupNames, g)
			}
		}
		sort.Strings(groupNames)
		for _, g := range groupNames {
			seenCol[g] = true
			targetCols = append(targetCols, g)
		}
	} else {
		for _, raw := range cols {
			c := strings.TrimSpace(raw)
			if c == "" || seenCol[c] {
				continue
			}
			_, inPanel := ds.Built.Panel.ColumnIndex(c)
			_, inGroup := ds.GroupCols[c]
			if !inPanel && !inGroup {
				return InspectReport{}, fmt.Errorf("已加载面板中不存在列 %s", c)
			}
			seenCol[c] = true
			targetCols = append(targetCols, c)
		}
	}
	if len(targetCols) == 0 {
		return InspectReport{}, errors.New("已加载面板没有可体检的值列")
	}

	series := ds.Built.Panel.Series()
	numSeries := len(series)
	evalLen := hi - lo

	// 仅统计区间内真实观测行，构建与 RunInspect 同口径的观测期次与活跃序列元数据。
	periodRealRows := make([]int, evalLen)
	seriesActive := make([]bool, numSeries)
	subjectSet := make(map[string]struct{})
	totalRows := 0
	for s := 0; s < numSeries; s++ {
		for relT := 0; relT < evalLen; relT++ {
			if ds.Built.IsReal(s, lo+relT) {
				periodRealRows[relT]++
				seriesActive[s] = true
				totalRows++
			}
		}
		if seriesActive[s] {
			subjectSet[series[s].Subject] = struct{}{}
		}
	}
	if totalRows == 0 {
		return InspectReport{}, errors.New("指定范围内没有真实行情行")
	}

	obsGridIdx := make([]int, 0, evalLen)
	obsPosOfRel := make([]int, evalLen)
	for relT := 0; relT < evalLen; relT++ {
		if periodRealRows[relT] > 0 {
			obsPosOfRel[relT] = len(obsGridIdx)
			obsGridIdx = append(obsGridIdx, relT)
		} else {
			obsPosOfRel[relT] = -1
		}
	}
	activeSeriesList := make([]int, 0, numSeries)
	for s := 0; s < numSeries; s++ {
		if seriesActive[s] {
			activeSeriesList = append(activeSeriesList, s)
		}
	}

	inputLabel := ds.SnapshotDir
	if inputLabel == "" {
		inputLabel = ds.DatasetID
	}
	res := InspectReport{
		Input:     inputLabel,
		FilesRead: 1,
		TotalRows: totalRows,
		Subjects:  len(subjectSet),
		Series:    len(activeSeriesList),
		Periods:   len(obsGridIdx),
		StartTime: ds.Times[lo+obsGridIdx[0]].UTC().Format(time.RFC3339),
		EndTime:   ds.Times[lo+obsGridIdx[len(obsGridIdx)-1]].UTC().Format(time.RFC3339),
		Frequency: ds.Freq,
		Columns:   make([]ColumnInspect, 0, len(targetCols)),
	}

	for _, col := range targetCols {
		if err := ctx.Err(); err != nil {
			return InspectReport{}, err
		}
		res.Columns = append(res.Columns, inspectLoadedColumn(ds, col, lo, evalLen, activeSeriesList, obsGridIdx, obsPosOfRel, periodRealRows, totalRows))
	}
	return res, nil
}

func inspectLoadedColumn(
	ds *LoadedDataset,
	col string,
	lo, evalLen int,
	activeSeries []int,
	obsGridIdx []int,
	obsPosOfRel []int,
	periodRealRows []int,
	totalRows int,
) ColumnInspect {
	totalPeriods := len(obsGridIdx)
	totalSeries := len(activeSeries)
	numSeries := len(ds.Built.Panel.Series())
	colIdx, inPanel := ds.Built.Panel.ColumnIndex(col)
	groupFlat, inGroup := ds.GroupCols[col]

	validPerObs := make([]int, totalPeriods)
	var firstValid, lastValid time.Time
	validRows := 0
	missingRows := 0
	nonFiniteRows := 0
	activeSpanBars := 0

	var finiteVals []float64
	zeroCount, posCount, negCount := 0, 0, 0
	sum := 0.0
	distinctStr := make(map[string]struct{})

	winChanged := make([]int, len(inspectWindows))
	winTotal := make([]int, len(inspectWindows))
	var intervals []float64

	for _, s := range activeSeries {
		firstSeriesObs := -1
		lastSeriesObs := -1
		hasPrev := false
		prevObs := -1
		prevNum := 0.0
		prevStr := ""
		firstValidObs := -1
		var changePositions []int

		for relT := 0; relT < evalLen; relT++ {
			ti := lo + relT
			if !ds.Built.IsReal(s, ti) {
				continue
			}
			obsIdx := obsPosOfRel[relT]
			if firstSeriesObs < 0 {
				firstSeriesObs = obsIdx
			}
			lastSeriesObs = obsIdx

			if inPanel {
				v := ds.Built.Panel.Value(colIdx, s, ti+ds.Pad)
				if math.IsNaN(v) {
					missingRows++
					continue
				}
				if math.IsInf(v, 0) {
					nonFiniteRows++
					continue
				}
				validRows++
				validPerObs[obsIdx]++
				at := ds.Times[ti]
				if firstValid.IsZero() || at.Before(firstValid) {
					firstValid = at
				}
				if lastValid.IsZero() || at.After(lastValid) {
					lastValid = at
				}
				finiteVals = append(finiteVals, v)
				switch {
				case v == 0:
					zeroCount++
				case v > 0:
					posCount++
				default:
					negCount++
				}
				sum += v
				if !hasPrev {
					hasPrev = true
					firstValidObs = obsIdx
					prevObs = obsIdx
					prevNum = v
				} else if v != prevNum {
					changePositions = append(changePositions, obsIdx)
					intervals = append(intervals, float64(obsIdx-prevObs))
					prevObs = obsIdx
					prevNum = v
				}
			} else if inGroup {
				raw := groupFlat[ti*numSeries+s]
				if raw == "" {
					missingRows++
					continue
				}
				validRows++
				validPerObs[obsIdx]++
				at := ds.Times[ti]
				if firstValid.IsZero() || at.Before(firstValid) {
					firstValid = at
				}
				if lastValid.IsZero() || at.After(lastValid) {
					lastValid = at
				}
				distinctStr[raw] = struct{}{}
				if !hasPrev {
					hasPrev = true
					firstValidObs = obsIdx
					prevObs = obsIdx
					prevStr = raw
				} else if raw != prevStr {
					changePositions = append(changePositions, obsIdx)
					intervals = append(intervals, float64(obsIdx-prevObs))
					prevObs = obsIdx
					prevStr = raw
				}
			}
		}
		if firstSeriesObs >= 0 {
			activeSpanBars += lastSeriesObs - firstSeriesObs + 1
		}
		if firstValidObs >= 0 && lastSeriesObs > firstValidObs {
			accumulateTimelineUpdateStats(firstValidObs, lastSeriesObs, changePositions, winChanged, winTotal)
		}
	}

	kind := "empty"
	if validRows > 0 || nonFiniteRows > 0 {
		if inPanel {
			kind = "numeric"
		} else {
			kind = "string"
		}
	}

	csSum, csMin, csMax := 0.0, 1.0, 0.0
	rowNonNullSum := 0.0
	validPeriods := 0
	if totalPeriods == 0 {
		csMin = 0
	}
	for obsIdx, relT := range obsGridIdx {
		validAt := validPerObs[obsIdx]
		if validAt > 0 {
			validPeriods++
		}
		csCov := 0.0
		if totalSeries > 0 {
			csCov = float64(validAt) / float64(totalSeries)
		}
		csSum += csCov
		if csCov < csMin {
			csMin = csCov
		}
		if csCov > csMax {
			csMax = csCov
		}
		if nRows := periodRealRows[relT]; nRows > 0 {
			rowNonNullSum += float64(validAt) / float64(nRows)
		}
	}
	csMean := 0.0
	rowNonNullMean := 0.0
	timeCov := 0.0
	if totalPeriods > 0 {
		csMean = csSum / float64(totalPeriods)
		rowNonNullMean = rowNonNullSum / float64(totalPeriods)
		timeCov = float64(validPeriods) / float64(totalPeriods)
	}

	rates := make(map[string]*float64, len(inspectWindows))
	for i, w := range inspectWindows {
		key := strconv.Itoa(w)
		if winTotal[i] > 0 {
			r := float64(winChanged[i]) / float64(winTotal[i])
			rates[key] = &r
		} else {
			rates[key] = nil
		}
	}
	var medianInterval *float64
	if len(intervals) > 0 {
		medianInterval = perfmetrics.Percentile(intervals, 0.5)
	}
	inferred := inferUpdateFrequency(rates)

	out := ColumnInspect{
		Column:               col,
		Kind:                 kind,
		ValidRows:            validRows,
		MissingRows:          missingRows,
		NonFiniteRows:        nonFiniteRows,
		MissingRatio:         safeRatio(missingRows+nonFiniteRows, totalRows),
		CSCoverageMean:       csMean,
		CSCoverageMin:        csMin,
		CSCoverageMax:        csMax,
		RowNonNullMean:       rowNonNullMean,
		ValidPeriods:         validPeriods,
		TotalPeriods:         totalPeriods,
		TimeCoverageRatio:    timeCov,
		UpdateChangeRates:    rates,
		MedianUpdateInterval: medianInterval,
		InferredFrequency:    inferred,
	}
	if !firstValid.IsZero() {
		out.FirstValidTime = firstValid.UTC().Format(time.RFC3339)
		out.LastValidTime = lastValid.UTC().Format(time.RFC3339)
	}
	if kind == "string" {
		out.DistinctStrings = len(distinctStr)
	}
	if kind == "numeric" && len(finiteVals) > 0 {
		zr := safeRatio(zeroCount, validRows)
		pr := safeRatio(posCount, validRows)
		nr := safeRatio(negCount, validRows)
		out.ZeroRatio = &zr
		out.PositiveRatio = &pr
		out.NegativeRatio = &nr

		mean := sum / float64(len(finiteVals))
		out.Mean = perfmetrics.FinitePtr(mean)
		if len(finiteVals) >= 2 {
			varAcc := 0.0
			for _, v := range finiteVals {
				d := v - mean
				varAcc += float64(d * d)
			}
			out.Std = perfmetrics.FinitePtr(math.Sqrt(varAcc / float64(len(finiteVals)-1)))
		}
		slices.Sort(finiteVals)
		out.Min = perfmetrics.FinitePtr(finiteVals[0])
		out.P1 = sortedQuantile(finiteVals, 0.01)
		out.P5 = sortedQuantile(finiteVals, 0.05)
		out.P25 = sortedQuantile(finiteVals, 0.25)
		out.P50 = sortedQuantile(finiteVals, 0.50)
		out.P75 = sortedQuantile(finiteVals, 0.75)
		out.P95 = sortedQuantile(finiteVals, 0.95)
		out.P99 = sortedQuantile(finiteVals, 0.99)
		out.Max = perfmetrics.FinitePtr(finiteVals[len(finiteVals)-1])
	}

	if out.CSCoverageMean < 0.5 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("全池截面覆盖率偏低（均值 %.1f%%，行内非空 %.1f%%），做截面排名/标准化前需评估缺行与缺失偏斜", out.CSCoverageMean*100, out.RowNonNullMean*100))
	}
	if activeSpanBars > 0 && validRows > 0 && float64(validRows)/float64(activeSpanBars) < 0.20 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("稀疏事件型字段（有效值仅占活跃期数的 %.1f%%，疑似仅在事件/披露日有值），持续因子建议先用 ts_last_valid 前向填充", safeRatio(validRows, activeSpanBars)*100))
	}
	switch inferred {
	case "monthly_like", "quarterly_like", "annual_like", "static", "sparse":
		out.Warnings = append(out.Warnings, fmt.Sprintf("低频更新字段（推断：%s），时序窗口应匹配真实更新周期或改用截面比较", frequencyLabelZH(inferred)))
	}
	if out.ZeroRatio != nil && *out.ZeroRatio > 0.5 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("零值占比达 %.1f%%，注意排名并列与除零防护", *out.ZeroRatio*100))
	}
	if out.P1 != nil && out.P25 != nil && out.P50 != nil && out.P75 != nil && out.P99 != nil {
		iqr := *out.P75 - *out.P25
		if iqr > 0 && (*out.P99-*out.P50 > 10*iqr || *out.P50-*out.P1 > 10*iqr) {
			out.Warnings = append(out.Warnings, "分布存在显著长尾极值，建议先做对数变换、极值截断或 cs_rank")
		}
	}
	return out
}

// ---------------------------------------------------------------- EvaluateReportOnLoaded

// EvaluateReportOnLoaded 在常驻 LoadedDataset 上批量评估多个因子的离线信号报告。
// 内部结合 exec.EstimateMemory 遵守 opts.MaxMemory（默认 2 GiB）控制批量分片与并发槽位，
// 按 Built.RealPresent 严格掩掉价格列中的内部填充行，且不越过 EvalTo 读取任何未来数据。
func EvaluateReportOnLoaded(ctx context.Context, ds *LoadedDataset, inputs []FactorEvalInput, opts ReportCalcOptions) ([]FactorReportItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateLoadedDataset(ds); err != nil {
		return nil, err
	}
	if len(inputs) == 0 {
		return nil, errors.New("待评估因子列表不能为空")
	}

	workers := opts.Workers
	if workers <= 0 {
		workers = 4
	}
	maxMemory := opts.MaxMemory
	if maxMemory <= 0 {
		maxMemory = DefaultMaxMemoryBytes
	}
	quantiles := opts.Quantiles
	if quantiles == 0 {
		quantiles = defaultQuantiles
	}
	if quantiles < 2 || quantiles > 20 {
		return nil, fmt.Errorf("--quantiles 必须在 2～20 之间，得到 %d", quantiles)
	}
	horizons := opts.Horizons
	if len(horizons) == 0 {
		horizons = []int{1, 5, 20}
	}
	for _, h := range horizons {
		if h < 1 {
			return nil, fmt.Errorf("--horizons 包含无效前瞻期 %d", h)
		}
	}
	decayLags := opts.DecayLags
	if len(decayLags) == 0 {
		decayLags = []int{1, 2, 3, 5, 10}
	}
	for _, lag := range decayLags {
		if lag < 1 {
			return nil, fmt.Errorf("--decay-lags 包含无效滞后期 %d", lag)
		}
	}
	priceCol := strings.TrimSpace(opts.PriceCol)
	if priceCol == "" {
		priceCol = panel.CloseField
	}
	adjCol := strings.TrimSpace(opts.AdjCol)
	groupCol := strings.TrimSpace(opts.GroupCol)

	lo, hi, err := resolveEvalRange(ds.Times, opts.EvalFrom, opts.EvalTo)
	if err != nil {
		return nil, err
	}
	evalLen := hi - lo
	series := ds.Built.Panel.Series()
	numSeries := len(series)

	_, tagBuckets, primaryTagIdx, _, activeSeries, err := resolveActiveTags(series, opts.SeriesTag)
	if err != nil {
		return nil, err
	}
	realPresentSlice, totalRealRows := sliceRealPresent(ds, lo, hi, activeSeries)
	if totalRealRows == 0 {
		return nil, errors.New("评估时间区间内没有真实行情行")
	}

	effPrice, err := extractMaskedEffectivePrice(ds, priceCol, adjCol, lo, hi, activeSeries)
	if err != nil {
		return nil, err
	}
	var groupGrid [][]string
	if groupCol != "" {
		groupGrid, err = extractMaskedGroupGrid(ds, groupCol, lo, hi, activeSeries)
		if err != nil {
			return nil, err
		}
	}

	// 编译并校验全部因子（含 udf.* 拒绝、Lookback <= ds.MaxLookback、输入列与参数检查）。
	resolved := make([]resolvedEvalFactor, 0, len(inputs))
	seenFactorID := make(map[string]bool, len(inputs))
	lookbacks := make(map[string]int, len(inputs))
	outputOffsets := make([]int, len(inputs))
	totalOutputs := 0
	for i, in := range inputs {
		rf, err := resolveFactorEvalInput(ds, in)
		if err != nil {
			return nil, err
		}
		if seenFactorID[rf.factorID] {
			return nil, fmt.Errorf("评估因子列表中存在重复的 FactorID %q", rf.factorID)
		}
		seenFactorID[rf.factorID] = true
		resolved = append(resolved, rf)
		lookbacks[rf.factorID] = rf.factor.Lookback
		outputOffsets[i] = totalOutputs
		totalOutputs += len(rf.factor.Outputs)
	}

	var masked map[string]map[exec.SeriesKey]map[int]bool
	if !ds.FillGaps {
		masked = gapMaskForSlice(ds, lookbacks, lo, hi)
	}

	// 预计算 [lo, hi) 内的前瞻收益矩阵（绝不读取 hi 及之后时刻）。
	fwdReturns := make(map[int][][]float64, len(horizons)+1)
	needHorizons := append([]int{1}, horizons...)
	for _, h := range needHorizons {
		if _, exists := fwdReturns[h]; exists {
			continue
		}
		fwdReturns[h] = buildForwardReturns(effPrice, realPresentSlice, h)
	}

	panelLen := ds.Built.Times + ds.Built.Pad
	startT := ds.Pad + lo
	endT := ds.Pad + hi - 1

	type execBatch struct {
		progInputs  []factorexpr.ProgramInput
		program     *factorexpr.Program
		execParams  map[string][]float64
		presentOnly map[string]bool
		estBytes    int64
		resultBytes int64
		outOffset   int
	}

	buildBatch := func(items []resolvedEvalFactor, outOffset int) (execBatch, error) {
		pInputs := make([]factorexpr.ProgramInput, len(items))
		paramMap := make(map[string]map[string]float64, len(items))
		for i, rf := range items {
			pInputs[i] = programInputForFactor(rf.factorID, rf.factor)
			if len(rf.params) > 0 {
				paramMap[rf.factorID] = rf.params
			}
		}
		prog, err := factorexpr.NewProgram(pInputs)
		if err != nil {
			return execBatch{}, err
		}
		eParams := buildExecParamMap(paramMap, numSeries)
		added, est, err := estimateExecRunBytes(prog, eParams, numSeries, panelLen, startT, endT)
		if err != nil {
			return execBatch{}, err
		}
		return execBatch{
			progInputs:  pInputs,
			program:     prog,
			execParams:  eParams,
			presentOnly: presentOnlyUniverses(pInputs),
			estBytes:    added,
			resultBytes: est.Result,
			outOffset:   outOffset,
		}, nil
	}

	// 优先尝试单 Program 整体打包以享受公共子表达式消除；若超出 maxMemory，则自动切分为内存受控的子批。
	var batches []execBatch
	combined, err := buildBatch(resolved, 0)
	if err != nil {
		return nil, err
	}
	if combined.estBytes <= maxMemory {
		batches = []execBatch{combined}
	} else {
		// 逐个校验单因子是否已超出 maxMemory，再按内存预算贪心装批。
		for idx := 0; idx < len(resolved); {
			cur, err := buildBatch(resolved[idx:idx+1], outputOffsets[idx])
			if err != nil {
				return nil, err
			}
			if cur.estBytes > maxMemory {
				return nil, fmt.Errorf("因子 %s 预估新增执行内存 %d 字节超过内存上限 MaxMemory=%d 字节",
					resolved[idx].factorID, cur.estBytes, maxMemory)
			}
			endIdx := idx + 1
			for endIdx < len(resolved) {
				cand, err := buildBatch(resolved[idx:endIdx+1], outputOffsets[idx])
				if err != nil {
					return nil, err
				}
				if cand.estBytes > maxMemory {
					break
				}
				cur = cand
				endIdx++
			}
			batches = append(batches, cur)
			idx = endIdx
		}
	}

	results := make([]FactorReportItem, totalOutputs)
	perSigEvalBytes := max(int64(numSeries)*int64(evalLen)*8*2, 1)

	if len(batches) == 1 {
		b := batches[0]
		execRes, err := exec.Run(ctx, b.program, ds.Built.Panel, exec.Options{
			Start:       startT,
			End:         endT,
			Workers:     workers,
			Params:      b.execParams,
			PresentOnly: b.presentOnly,
		})
		if err != nil {
			return nil, err
		}
		remBudget := maxMemory - b.resultBytes
		if remBudget < perSigEvalBytes {
			remBudget = perSigEvalBytes
		}
		evalSlots, err := computeMemoryBoundedSlots(remBudget, perSigEvalBytes, workers)
		if err != nil {
			evalSlots = 1
		}
		var wg sync.WaitGroup
		sem := make(chan struct{}, evalSlots)
		for colIdx := range execRes.Columns {
			if err := ctx.Err(); err != nil {
				wg.Wait()
				return nil, err
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(c int) {
				defer wg.Done()
				defer func() { <-sem }()
				if ctx.Err() != nil {
					return
				}
				colMeta := execRes.Columns[c]
				sig := extractSignalGridRange(execRes, c, ds.Pad, lo, evalLen, realPresentSlice, masked)
				rep := evaluateSignal(signalEvalInput{
					factorID:        colMeta.FactorID,
					outputName:      colMeta.Name,
					signal:          sig,
					totalRealRows:   totalRealRows,
					tagBuckets:      tagBuckets,
					primaryTagIndex: primaryTagIdx,
					series:          execRes.Series,
					horizons:        horizons,
					decayLags:       decayLags,
					quantiles:       quantiles,
					fwdReturns:      fwdReturns,
					groupGrid:       groupGrid,
					periodsPerYear:  ds.PeriodsPerYear,
				})
				results[b.outOffset+c] = FactorReportItem{
					FactorReport:   rep,
					PeriodsPerYear: ds.PeriodsPerYear,
				}
			}(colIdx)
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return results, nil
	}

	// 多子批通过加权 memoryGate 控制并发槽位，严格遵守 maxMemory，同时避免 Workers×Workers 过订阅。
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	minBatchBytes := batches[0].estBytes
	for _, b := range batches[1:] {
		if b.estBytes < minBatchBytes {
			minBatchBytes = b.estBytes
		}
	}
	maxFit := min(workers, len(batches))
	if minBatchBytes > 0 {
		if byMem := int(maxMemory / minBatchBytes); byMem < maxFit {
			maxFit = max(1, byMem)
		}
	}
	gate := newMemoryGate(maxMemory, maxFit)
	innerWorkers := max(1, workers/max(1, maxFit))

	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	setErr := func(e error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = e
			cancel()
		}
		errMu.Unlock()
	}

	for _, b := range batches {
		if err := gate.acquire(batchCtx, b.estBytes); err != nil {
			setErr(err)
			break
		}
		wg.Add(1)
		go func(batch execBatch) {
			defer wg.Done()
			defer gate.release(batch.estBytes)
			execRes, err := exec.Run(batchCtx, batch.program, ds.Built.Panel, exec.Options{
				Start:       startT,
				End:         endT,
				Workers:     innerWorkers,
				Params:      batch.execParams,
				PresentOnly: batch.presentOnly,
			})
			if err != nil {
				setErr(err)
				return
			}
			for c, colMeta := range execRes.Columns {
				if err := batchCtx.Err(); err != nil {
					setErr(err)
					return
				}
				sig := extractSignalGridRange(execRes, c, ds.Pad, lo, evalLen, realPresentSlice, masked)
				rep := evaluateSignal(signalEvalInput{
					factorID:        colMeta.FactorID,
					outputName:      colMeta.Name,
					signal:          sig,
					totalRealRows:   totalRealRows,
					tagBuckets:      tagBuckets,
					primaryTagIndex: primaryTagIdx,
					series:          execRes.Series,
					horizons:        horizons,
					decayLags:       decayLags,
					quantiles:       quantiles,
					fwdReturns:      fwdReturns,
					groupGrid:       groupGrid,
					periodsPerYear:  ds.PeriodsPerYear,
				})
				results[batch.outOffset+c] = FactorReportItem{
					FactorReport:   rep,
					PeriodsPerYear: ds.PeriodsPerYear,
				}
			}
		}(b)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

// ---------------------------------------------------------------- EvaluateStressOnLoaded

// EvaluateStressOnLoaded 在常驻 LoadedDataset 上执行单因子的六维鲁棒性压测。
// 全程纯只读无副作用（不读写本地 JSONL 试验日志），严格遵循 RealPresent 价格/流动性掩码、
// MaxMemory 并发内存上限与 HideParamPoints 邻域明文剥离，并通过 perfmetrics.ComputeDeflatedSharpeConservative 计算保守 DSR。
func EvaluateStressOnLoaded(
	ctx context.Context,
	ds *LoadedDataset,
	input FactorEvalInput,
	opts StressCalcOptions,
	external *ExternalTrialStats,
) ([]FactorStressItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateLoadedDataset(ds); err != nil {
		return nil, err
	}
	items, _, err := computeStressOnLoadedInternal(ctx, ds, []FactorEvalInput{input}, opts, external)
	if err != nil {
		return nil, err
	}
	return items, nil
}

type stressLoadedMeta struct {
	openCol        string
	liqMetricLabel string
	capMetricLabel string
	tagNames       []string
	quantileTag    string
	periods        int
	series         int
	startTime      string
	endTime        string
	horizonAnnual  float64
	warnings       []string
}

func computeStressOnLoadedInternal(
	ctx context.Context,
	ds *LoadedDataset,
	inputs []FactorEvalInput,
	opts StressCalcOptions,
	external *ExternalTrialStats,
) ([]FactorStressItem, stressLoadedMeta, error) {
	if len(inputs) == 0 {
		return nil, stressLoadedMeta{}, errors.New("待压测因子列表不能为空")
	}
	workers := opts.Workers
	if workers <= 0 {
		workers = 4
	}
	maxMemory := opts.MaxMemory
	if maxMemory <= 0 {
		maxMemory = DefaultMaxMemoryBytes
	}
	h := opts.Horizon
	if h == 0 {
		h = 1
	}
	if h < 1 {
		return nil, stressLoadedMeta{}, fmt.Errorf("--horizon 必须为正整数，得到 %d", h)
	}
	quantiles := opts.Quantiles
	if quantiles == 0 {
		quantiles = defaultQuantiles
	}
	if quantiles < 2 || quantiles > 20 {
		return nil, stressLoadedMeta{}, fmt.Errorf("--quantiles 必须在 2～20 之间，得到 %d", quantiles)
	}
	liqWin := opts.LiquidityWindow
	if liqWin == 0 {
		liqWin = defaultLiquidityWindow
	}
	if liqWin < 1 {
		return nil, stressLoadedMeta{}, fmt.Errorf("--liquidity-window 必须为正整数，得到 %d", liqWin)
	}

	priceCol := strings.TrimSpace(opts.PriceCol)
	if priceCol == "" {
		priceCol = panel.CloseField
	}
	explicitOpenCol := strings.TrimSpace(opts.OpenCol)
	adjCol := strings.TrimSpace(opts.AdjCol)
	groupCol := strings.TrimSpace(opts.GroupCol)
	explicitLiqCol := strings.TrimSpace(opts.LiquidityCol)
	explicitCapCol := strings.TrimSpace(opts.CapCol)

	lo, hi, err := resolveEvalRange(ds.Times, opts.EvalFrom, opts.EvalTo)
	if err != nil {
		return nil, stressLoadedMeta{}, err
	}
	evalLen := hi - lo
	series := ds.Built.Panel.Series()
	numSeries := len(series)

	tagNames, tagBuckets, primaryTagIdx, quantileTag, activeSeries, err := resolveActiveTags(series, opts.SeriesTag)
	if err != nil {
		return nil, stressLoadedMeta{}, err
	}
	var primaryBucket []int
	if primaryTagIdx >= 0 {
		primaryBucket = tagBuckets[primaryTagIdx]
	}
	realPresentSlice, totalRealRows := sliceRealPresent(ds, lo, hi, activeSeries)
	if totalRealRows == 0 {
		return nil, stressLoadedMeta{}, errors.New("评估时间区间内没有真实行情行")
	}

	// 编译并校验全部因子（udf.* 拒绝、Lookback <= ds.MaxLookback、输入列与参数校验）。
	resolved := make([]resolvedEvalFactor, 0, len(inputs))
	resolvedMap := make(map[string]resolvedEvalFactor, len(inputs))
	lookbacks := make(map[string]int, len(inputs))
	progInputs := make([]factorexpr.ProgramInput, 0, len(inputs))
	baseParams := make(map[string]map[string]float64, len(inputs))
	for _, in := range inputs {
		rf, err := resolveFactorEvalInput(ds, in)
		if err != nil {
			return nil, stressLoadedMeta{}, err
		}
		if _, dup := resolvedMap[rf.factorID]; dup {
			return nil, stressLoadedMeta{}, fmt.Errorf("压测因子列表中存在重复的 FactorID %q", rf.factorID)
		}
		resolved = append(resolved, rf)
		resolvedMap[rf.factorID] = rf
		lookbacks[rf.factorID] = rf.factor.Lookback
		progInputs = append(progInputs, programInputForFactor(rf.factorID, rf.factor))
		baseParams[rf.factorID] = rf.params
	}

	// 提取价格/开盘/流动性/市值/分组矩阵（全部严格遵守强制不变式 1：非 RealPresent 行置 NaN）。
	effClose, err := extractMaskedEffectivePrice(ds, priceCol, adjCol, lo, hi, activeSeries)
	if err != nil {
		return nil, stressLoadedMeta{}, err
	}

	openCol := explicitOpenCol
	if openCol != "" {
		if _, ok := ds.Built.Panel.ColumnIndex(openCol); !ok {
			return nil, stressLoadedMeta{}, fmt.Errorf("已加载面板缺少开盘价列 %s", openCol)
		}
	} else if panelColHasPositiveReal(ds, "open", lo, hi, activeSeries) {
		openCol = "open"
	}
	var effOpen [][]float64
	if openCol != "" {
		effOpen, err = extractMaskedEffectivePrice(ds, openCol, adjCol, lo, hi, activeSeries)
		if err != nil {
			return nil, stressLoadedMeta{}, err
		}
	}

	liqCol := explicitLiqCol
	liqUseVolumeTimesPrice := false
	liqMetricLabel := ""
	if liqCol != "" {
		if _, ok := ds.Built.Panel.ColumnIndex(liqCol); !ok {
			return nil, stressLoadedMeta{}, fmt.Errorf("已加载面板缺少流动性列 %s", liqCol)
		}
		liqMetricLabel = liqCol
	} else {
		for _, cand := range []string{"amount", "quote_volume", "circ_mv", "total_mv", "market_cap"} {
			if panelColHasPositiveReal(ds, cand, lo, hi, activeSeries) {
				liqCol = cand
				liqMetricLabel = cand
				break
			}
		}
		if liqCol == "" && panelColProductHasPositiveReal(ds, "volume", priceCol, lo, hi, activeSeries) {
			liqCol = "volume"
			liqUseVolumeTimesPrice = true
			liqMetricLabel = "volume*" + priceCol
		}
	}

	capCol := explicitCapCol
	capMetricLabel := ""
	capUsesLiquidityProxy := false
	if capCol != "" {
		if _, ok := ds.Built.Panel.ColumnIndex(capCol); !ok {
			return nil, stressLoadedMeta{}, fmt.Errorf("已加载面板缺少市值列 %s", capCol)
		}
		capMetricLabel = capCol
	} else {
		for _, cand := range []string{"circ_mv", "total_mv", "market_cap"} {
			if panelColHasPositiveReal(ds, cand, lo, hi, activeSeries) {
				capCol = cand
				capMetricLabel = cand
				break
			}
		}
		if capCol == "" && liqMetricLabel != "" {
			capUsesLiquidityProxy = true
			capMetricLabel = liqMetricLabel + "（流动性代理）"
		}
	}

	var trailingLiq [][]float64
	if liqCol != "" {
		// 仅使用 <= ti 历史区间（从 max(0, lo-liqWin+1) 到 hi，绝不读取 hi 及之后）预热滚动均额并截回 [lo, hi)。
		liqWarmLo := max(0, lo-liqWin+1)
		rawLiqFull, err := extractMaskedLiquidityGrid(ds, liqCol, priceCol, liqUseVolumeTimesPrice, liqWarmLo, hi, activeSeries)
		if err != nil {
			return nil, stressLoadedMeta{}, err
		}
		trailingFull := buildTrailingMeanLiquidity(rawLiqFull, liqWin)
		offset := lo - liqWarmLo
		trailingLiq = make([][]float64, numSeries)
		for s := 0; s < numSeries; s++ {
			trailingLiq[s] = trailingFull[s][offset : offset+evalLen]
		}
	}

	var sizeGrid [][]float64
	if capCol != "" {
		sizeGrid, err = extractMaskedPositiveGrid(ds, capCol, lo, hi, activeSeries)
		if err != nil {
			return nil, stressLoadedMeta{}, err
		}
	} else if capUsesLiquidityProxy && trailingLiq != nil {
		sizeGrid = trailingLiq
	}

	var groupGrid [][]string
	if groupCol != "" {
		groupGrid, err = extractMaskedGroupGrid(ds, groupCol, lo, hi, activeSeries)
		if err != nil {
			return nil, stressLoadedMeta{}, err
		}
	}

	program, err := factorexpr.NewProgram(progInputs)
	if err != nil {
		return nil, stressLoadedMeta{}, err
	}
	panelLen := ds.Built.Times + ds.Built.Pad
	startT := ds.Pad + lo
	endT := ds.Pad + hi - 1
	execParams := buildExecParamMap(baseParams, numSeries)

	// 强制不变式 3：结合 exec.EstimateMemory 校验并约束并发槽位。
	baseEstBytes, _, err := estimateExecRunBytes(program, execParams, numSeries, panelLen, startT, endT)
	if err != nil {
		return nil, stressLoadedMeta{}, err
	}
	if _, err := computeMemoryBoundedSlots(maxMemory, baseEstBytes, workers); err != nil {
		return nil, stressLoadedMeta{}, err
	}

	execRes, err := exec.Run(ctx, program, ds.Built.Panel, exec.Options{
		Start:       startT,
		End:         endT,
		Workers:     workers,
		Params:      execParams,
		PresentOnly: presentOnlyUniverses(progInputs),
	})
	if err != nil {
		return nil, stressLoadedMeta{}, err
	}

	var masked map[string]map[exec.SeriesKey]map[int]bool
	if !ds.FillGaps {
		masked = gapMaskForSlice(ds, lookbacks, lo, hi)
	}

	nwLag := h - 1
	horizonAnnual := ds.PeriodsPerYear / float64(h)
	retClose := buildForwardReturns(effClose, realPresentSlice, h)
	var retNextOpen [][]float64
	if effOpen != nil {
		retNextOpen = buildNextOpenForwardReturns(effOpen, realPresentSlice, h)
	}

	var warnings []string
	if len(tagNames) > 1 {
		warnings = append(warnings, fmt.Sprintf(
			"输入包含 %d 个 series_tag（%s）：截面 IC 按同日跨 tag 均值合并，多空与压测组合采用序列最多的 %q（建议传 --series-tag 单独压测）",
			len(tagNames), strings.Join(tagNames, "、"), quantileTag,
		))
	}

	// 参数邻域扰动扫描：遵守 ctx 与 maxMemory 槽位上限。
	paramScanCache := make(map[string]map[string]ParamStress, len(resolved))
	for _, rf := range resolved {
		if err := ctx.Err(); err != nil {
			return nil, stressLoadedMeta{}, err
		}
		psByCol, err := runFactorParamScanLoaded(ctx, loadedParamScanInput{
			factorID:      rf.factorID,
			factor:        rf.factor,
			ds:            ds,
			lo:            lo,
			hi:            hi,
			realPresent:   realPresentSlice,
			masked:        masked,
			baseParams:    baseParams[rf.factorID],
			baseExecRes:   execRes,
			tagBuckets:    tagBuckets,
			primaryBucket: primaryBucket,
			series:        series,
			retClose:      retClose,
			horizon:       h,
			quantiles:     quantiles,
			horizonAnnual: horizonAnnual,
			nwLag:         nwLag,
			workers:       workers,
			maxMemory:     maxMemory,
		})
		if err != nil {
			return nil, stressLoadedMeta{}, err
		}
		paramScanCache[rf.factorID] = psByCol
	}

	items := make([]FactorStressItem, len(execRes.Columns))
	for c, colMeta := range execRes.Columns {
		if err := ctx.Err(); err != nil {
			return nil, stressLoadedMeta{}, err
		}
		sig := extractSignalGridRange(execRes, c, ds.Pad, lo, evalLen, realPresentSlice, masked)
		validSignals := countValidSignals(sig)
		baseIC := computeCrossSectionIC(sig, retClose, tagBuckets, evalLen, nwLag)
		_, _, baseLS, baseLSRets := computeQuantilesAndLongShortWithReturns(sig, retClose, primaryBucket, series, evalLen, h, quantiles, horizonAnnual)

		deMag := evaluateDeMagnitudeStress(sig, retClose, tagBuckets, primaryBucket, evalLen, h, nwLag, horizonAnnual)
		delayStress := evaluateDelayStress(sig, realPresentSlice, retClose, retNextOpen, openCol, baseIC, baseLS, tagBuckets, primaryBucket, series, evalLen, h, quantiles, nwLag, horizonAnnual)
		paramStress := paramScanCache[colMeta.FactorID][colMeta.Name]
		if opts.HideParamPoints {
			redactParamStress(&paramStress)
		}
		subUni := evaluateSubUniverseStress(sig, realPresentSlice, trailingLiq, liqMetricLabel, liqWin, retClose, baseIC, baseLS, tagBuckets, primaryBucket, series, evalLen, h, quantiles, nwLag, horizonAnnual)
		neut := evaluateNeutralizationStress(sig, groupGrid, groupCol, sizeGrid, capMetricLabel, retClose, baseIC, baseLS, tagBuckets, primaryBucket, series, evalLen, h, quantiles, nwLag, horizonAnnual)

		// 维度 6：保守 DSR（带 1/(T-1) 零假设理论方差下限保护）。
		totalTrials := 1
		annSRVar := 0.0
		ideaID := colMeta.FactorID
		if external != nil {
			if external.TotalTrials > 0 {
				totalTrials = external.TotalTrials
			}
			annSRVar = external.AnnualizedSRVariance
			if strings.TrimSpace(external.IdeaID) != "" {
				ideaID = strings.TrimSpace(external.IdeaID)
			}
		}

		var dsrStats perfmetrics.DeflatedSharpeStats
		var dsrNotes []string
		if baseLS == nil {
			dsrStats = perfmetrics.DeflatedSharpeStats{Trials: totalTrials}
			dsrNotes = append(dsrNotes, "有效多空换仓样本不足，无法计算 Deflated Sharpe")
		} else if baseLS.Bankrupt {
			dsrStats = perfmetrics.DeflatedSharpeStats{Trials: totalTrials, SampleSize: len(baseLSRets)}
			dsrNotes = append(dsrNotes, "多空组合已爆仓，省略 Deflated Sharpe")
		} else {
			dsrStats = perfmetrics.ComputeDeflatedSharpeConservative(baseLSRets, horizonAnnual, totalTrials, annSRVar)
		}

		overfitTriggered := totalTrials > TrialOverfitWarningThreshold
		if overfitTriggered {
			overfitMsg := fmt.Sprintf("研究思路 %q 累计试验 %d 次，已超 %d 次调参过拟合警戒线（Deflated Sharpe 已按 M=%d 折减）",
				ideaID, totalTrials, TrialOverfitWarningThreshold, totalTrials)
			dsrNotes = append([]string{overfitMsg}, dsrNotes...)
		}
		trialDSR := TrialDSRStress{
			IdeaID:           ideaID,
			TotalTrials:      totalTrials,
			OverfitThreshold: TrialOverfitWarningThreshold,
			OverfitTriggered: overfitTriggered,
			Stats:            dsrStats,
			Message:          strings.Join(dsrNotes, "；"),
		}

		alerts := buildStressAlerts(overfitTriggered, dsrNotes, deMag, delayStress, paramStress, subUni, neut, baseLS, h)
		items[c] = FactorStressItem{
			FactorStressReport: FactorStressReport{
				FactorID:       colMeta.FactorID,
				OutputName:     colMeta.Name,
				ValidSignals:   validSignals,
				TotalRealRows:  totalRealRows,
				CoverageRatio:  safeRatio(validSignals, totalRealRows),
				BaselineIC:     baseIC,
				BaselineLS:     baseLS,
				DeMagnitude:    deMag,
				Delay:          delayStress,
				ParamScan:      paramStress,
				SubUniverse:    subUni,
				Neutralization: neut,
				TrialDSR:       trialDSR,
				Alerts:         alerts,
			},
			BaseLongShortReturns:  baseLSRets,
			HorizonPeriodsPerYear: horizonAnnual,
		}
	}

	activeCount := 0
	for _, ok := range activeSeries {
		if ok {
			activeCount++
		}
	}
	meta := stressLoadedMeta{
		openCol:        openCol,
		liqMetricLabel: liqMetricLabel,
		capMetricLabel: capMetricLabel,
		tagNames:       tagNames,
		quantileTag:    quantileTag,
		periods:        evalLen,
		series:         activeCount,
		startTime:      ds.Times[lo].UTC().Format(time.RFC3339),
		endTime:        ds.Times[hi-1].UTC().Format(time.RFC3339),
		horizonAnnual:  horizonAnnual,
		warnings:       warnings,
	}
	return items, meta, nil
}

func buildStressAlerts(
	overfitTriggered bool,
	dsrNotes []string,
	deMag DeMagnitudeStress,
	delayStress DelayStress,
	paramStress ParamStress,
	subUni SubUniverseStress,
	neut NeutralizationStress,
	baseLS *LongShortStats,
	h int,
) []StressAlert {
	var alerts []StressAlert
	if overfitTriggered && len(dsrNotes) > 0 {
		alerts = append(alerts, StressAlert{Level: "red", Dimension: "trial_dsr", Message: dsrNotes[0]})
	}
	if deMag.Triggered {
		alerts = append(alerts, StressAlert{Level: "red", Dimension: "de_magnitude", Message: deMag.Message})
	} else if deMag.Message != "" && strings.Contains(deMag.Message, "集中度") {
		alerts = append(alerts, StressAlert{Level: "warn", Dimension: "de_magnitude", Message: deMag.Message})
	}
	if delayStress.Delay1Triggered {
		alerts = append(alerts, StressAlert{Level: "red", Dimension: "delay_plus1", Message: delayStress.Delay1Message})
	} else if delayStress.Delay1Message != "" {
		alerts = append(alerts, StressAlert{Level: "warn", Dimension: "delay_plus1", Message: delayStress.Delay1Message})
	}
	if delayStress.NextOpenTriggered {
		alerts = append(alerts, StressAlert{Level: "red", Dimension: "next_open", Message: delayStress.NextOpenMessage})
	}
	if paramStress.Triggered {
		var pMsgs []string
		for _, pr := range paramStress.Params {
			if pr.Triggered && pr.Message != "" {
				pMsgs = append(pMsgs, pr.Message)
			}
		}
		msg := "参数 ±20% 邻域存在显著夏普回落、变号或爆仓，疑似过拟合尖峰"
		if len(pMsgs) > 0 {
			msg = strings.Join(pMsgs, "；")
		}
		alerts = append(alerts, StressAlert{Level: "warn", Dimension: "param_scan", Message: msg})
	}
	if subUni.Triggered {
		alerts = append(alerts, StressAlert{Level: "red", Dimension: "sub_universe", Message: subUni.Message})
	}
	if neut.Triggered {
		alerts = append(alerts, StressAlert{Level: "warn", Dimension: "neutralization", Message: neut.Message})
	}
	if baseLS != nil && baseLS.DroppedObsRatio > 0.05 {
		alerts = append(alerts, StressAlert{
			Level:     "warn",
			Dimension: "baseline",
			Message:   fmt.Sprintf("基线分层后有 %.1f%% 观测因缺少 t+%d 前瞻收益被剔除", baseLS.DroppedObsRatio*100, h),
		})
	}
	return alerts
}

// redactParamStress 在 HideParamPoints 为真时彻底剥离参数邻域各点的夏普/RankIC 明文及极值统计，
// 仅保留是否触发尖峰告警（Triggered）与最大回落幅度（MaxSharpeDropPct）。
func redactParamStress(ps *ParamStress) {
	if ps == nil {
		return
	}
	for i := range ps.Params {
		pr := &ps.Params[i]
		pr.Points = nil
		pr.SharpeMin = nil
		pr.SharpeMean = nil
		pr.SharpeMax = nil
		pr.SharpeSpread = nil
		pr.RankICMin = nil
		pr.RankICMean = nil
		pr.RankICMax = nil

		var reasons []string
		if pr.BankruptCount > 0 {
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域内有 %d 个取值多空爆仓", pr.ParamName, pr.BankruptCount))
		}
		if pr.SignFlipCount > 0 {
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域内有 %d 个取值夏普变号", pr.ParamName, pr.SignFlipCount))
		} else if pr.Triggered && pr.MaxSharpeDropPct != nil && *pr.MaxSharpeDropPct > 0.50 {
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域夏普相对基线最大回落 %.1f%%（超 50%% 过拟合尖峰红线）", pr.ParamName, *pr.MaxSharpeDropPct*100))
		}
		if pr.RankICSignFlipCount > 0 {
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域内有 %d 个取值 RankIC 变号", pr.ParamName, pr.RankICSignFlipCount))
		}
		if pr.Triggered && len(reasons) == 0 {
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域触发尖峰稳定性告警", pr.ParamName))
		}
		if pr.FilteredCount > 0 {
			reasons = append(reasons, fmt.Sprintf("因参数联合约束已跳过 %d 个非法邻点", pr.FilteredCount))
		}
		pr.Message = strings.Join(reasons, "；")
	}
}

type loadedParamScanInput struct {
	factorID      string
	factor        *factorexpr.Factor
	ds            *LoadedDataset
	lo            int
	hi            int
	realPresent   [][]bool
	masked        map[string]map[exec.SeriesKey]map[int]bool
	baseParams    map[string]float64
	baseExecRes   *exec.Result
	tagBuckets    [][]int
	primaryBucket []int
	series        []exec.SeriesKey
	retClose      [][]float64
	horizon       int
	quantiles     int
	horizonAnnual float64
	nwLag         int
	workers       int
	maxMemory     int64
}

func runFactorParamScanLoaded(ctx context.Context, in loadedParamScanInput) (map[string]ParamStress, error) {
	evalLen := in.hi - in.lo
	numSeries := len(in.series)
	var baseColIdxs []int
	for c, meta := range in.baseExecRes.Columns {
		if meta.FactorID == in.factorID {
			baseColIdxs = append(baseColIdxs, c)
		}
	}
	resByCol := make(map[string]ParamStress, len(baseColIdxs))
	if len(in.factor.Params) == 0 {
		for _, c := range baseColIdxs {
			resByCol[in.baseExecRes.Columns[c].Name] = ParamStress{
				SkippedReason: "该因子未声明可调参数（params）",
			}
		}
		return resByCol, nil
	}

	subInputs := []factorexpr.ProgramInput{programInputForFactor(in.factorID, in.factor)}
	subProgram, err := factorexpr.NewProgram(subInputs)
	if err != nil {
		return nil, err
	}
	presentOnly := presentOnlyUniverses(subInputs)
	panelLen := in.ds.Built.Times + in.ds.Built.Pad
	startT := in.ds.Pad + in.lo
	endT := in.ds.Pad + in.hi - 1

	baseICByCol := make(map[string]ICStats, len(baseColIdxs))
	baseLSByCol := make(map[string]*LongShortStats, len(baseColIdxs))
	for _, c := range baseColIdxs {
		colName := in.baseExecRes.Columns[c].Name
		sig := extractSignalGridRange(in.baseExecRes, c, in.ds.Pad, in.lo, evalLen, in.realPresent, in.masked)
		baseICByCol[colName] = computeCrossSectionIC(sig, in.retClose, in.tagBuckets, evalLen, in.nwLag)
		_, _, ls := computeQuantilesAndLongShort(sig, in.retClose, in.primaryBucket, in.series, evalLen, in.horizon, in.quantiles, in.horizonAnnual)
		baseLSByCol[colName] = ls
		resByCol[colName] = ParamStress{
			Params: make([]ParamNeighborhoodResult, 0, len(in.factor.Params)),
		}
	}

	type scanTask struct {
		val     float64
		isBase  bool
		candMap map[string]float64
		estByte int64
	}

	for _, p := range in.factor.Params {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		baseVal := in.baseParams[p.Name]
		grid := buildParamNeighborhoodValues(p, baseVal)
		filteredCnt := 0
		var tasks []scanTask
		var maxTaskBytes int64 = 1
		for _, val := range grid {
			isBase := math.Abs(val-baseVal) <= 1e-12
			candMap := make(map[string]float64, len(in.baseParams))
			for k, v := range in.baseParams {
				candMap[k] = v
			}
			candMap[p.Name] = val
			if err := in.factor.CheckParams(candMap); err != nil {
				filteredCnt++
				continue
			}
			var estByte int64
			if !isBase {
				eParams := buildExecParamMap(map[string]map[string]float64{in.factorID: candMap}, numSeries)
				estByte, _, err = estimateExecRunBytes(subProgram, eParams, numSeries, panelLen, startT, endT)
				if err != nil {
					return nil, err
				}
				if estByte > maxTaskBytes {
					maxTaskBytes = estByte
				}
			}
			tasks = append(tasks, scanTask{val: val, isBase: isBase, candMap: candMap, estByte: estByte})
		}

		slots, err := computeMemoryBoundedSlots(in.maxMemory, maxTaskBytes, in.workers)
		if err != nil {
			return nil, err
		}
		innerWorkers := max(1, in.workers/slots)

		// 预分配每列按任务下标有序存放的点位切片，并发执行同时保证结果完全确定性有序。
		perColPoints := make(map[string][]ParamScanPoint, len(baseColIdxs))
		for _, c := range baseColIdxs {
			perColPoints[in.baseExecRes.Columns[c].Name] = make([]ParamScanPoint, len(tasks))
		}

		scanCtx, cancel := context.WithCancel(ctx)
		sem := make(chan struct{}, slots)
		var wg sync.WaitGroup
		var errMu sync.Mutex
		var firstErr error
		setErr := func(e error) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = e
				cancel()
			}
			errMu.Unlock()
		}

		for ti, task := range tasks {
			if task.isBase {
				for _, c := range baseColIdxs {
					colName := in.baseExecRes.Columns[c].Name
					ic := baseICByCol[colName]
					ls := baseLSByCol[colName]
					pt := ParamScanPoint{
						Value:      task.val,
						IsBase:     true,
						ICMean:     ic.ICMean,
						RankICMean: ic.RankICMean,
						RankICIR:   ic.RankICIR,
					}
					if ls != nil {
						pt.LongShortSharpe = ls.Sharpe
						pt.AnnualizedReturn = ls.AnnualizedReturn
						pt.Bankrupt = ls.Bankrupt
					}
					perColPoints[colName][ti] = pt
				}
				continue
			}

			if err := scanCtx.Err(); err != nil {
				setErr(err)
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, tk scanTask) {
				defer wg.Done()
				defer func() { <-sem }()
				if err := scanCtx.Err(); err != nil {
					setErr(err)
					return
				}
				subRes, err := exec.Run(scanCtx, subProgram, in.ds.Built.Panel, exec.Options{
					Start:       startT,
					End:         endT,
					Workers:     innerWorkers,
					Params:      buildExecParamMap(map[string]map[string]float64{in.factorID: tk.candMap}, numSeries),
					PresentOnly: presentOnly,
				})
				if err != nil {
					setErr(err)
					return
				}
				for sc, meta := range subRes.Columns {
					colName := meta.Name
					sig := extractSignalGridRange(subRes, sc, in.ds.Pad, in.lo, evalLen, in.realPresent, in.masked)
					ic := computeCrossSectionIC(sig, in.retClose, in.tagBuckets, evalLen, in.nwLag)
					_, _, ls := computeQuantilesAndLongShort(sig, in.retClose, in.primaryBucket, in.series, evalLen, in.horizon, in.quantiles, in.horizonAnnual)
					pt := ParamScanPoint{
						Value:      tk.val,
						ICMean:     ic.ICMean,
						RankICMean: ic.RankICMean,
						RankICIR:   ic.RankICIR,
					}
					if ls != nil {
						pt.LongShortSharpe = ls.Sharpe
						pt.AnnualizedReturn = ls.AnnualizedReturn
						pt.Bankrupt = ls.Bankrupt
					}
					perColPoints[colName][idx] = pt
				}
			}(ti, task)
		}
		wg.Wait()
		cancel()
		if firstErr != nil {
			return nil, firstErr
		}

		for _, c := range baseColIdxs {
			colName := in.baseExecRes.Columns[c].Name
			pts := perColPoints[colName]
			nr := summarizeParamNeighborhood(p.Name, baseVal, pts, filteredCnt, baseICByCol[colName], baseLSByCol[colName], in.horizonAnnual)
			ps := resByCol[colName]
			ps.Params = append(ps.Params, nr)
			if nr.Triggered {
				ps.Triggered = true
			}
			resByCol[colName] = ps
		}
	}
	return resByCol, nil
}

// ---------------------------------------------------------------- CLI 快照目录与单 Parquet 兼容桥接

func resolveSnapshotBarFlag(barFlag, freqFlag string) (string, error) {
	barFlag = strings.TrimSpace(barFlag)
	freqFlag = strings.TrimSpace(freqFlag)
	if barFlag == "" {
		return freqFlag, nil
	}
	if freqFlag == "" {
		return barFlag, nil
	}
	b1, err1 := frequency.ParseBar(barFlag)
	b2, err2 := frequency.ParseBar(freqFlag)
	if err1 == nil && err2 == nil {
		if b1.String() != b2.String() {
			return "", fmt.Errorf("--bar (%s) 与 --freq (%s) 不一致", barFlag, freqFlag)
		}
		return b1.String(), nil
	}
	if barFlag != freqFlag {
		return "", fmt.Errorf("--bar (%s) 与 --freq (%s) 不一致", barFlag, freqFlag)
	}
	return barFlag, nil
}

func timeFilterPtrs(filter timeFilter) (*time.Time, *time.Time) {
	var fromPtr, toPtr *time.Time
	if filter.hasFrom {
		t := filter.from
		fromPtr = &t
	}
	if filter.hasTo {
		t := filter.to
		toPtr = &t
	}
	return fromPtr, toPtr
}

// readParquetBarsFile 将单个快照行情 Parquet 文件（bars_*.parquet）读取为 loadedBarData，
// 供 --input 直接传入单个 .parquet 文件时在 eval/inspect/report/stress 间无缝兼容。
func readParquetBarsFile(path string, opts readBarsOptions) (loadedBarData, error) {
	reader, err := snapshot.OpenBarsReader(path, nil)
	if err != nil {
		return loadedBarData{}, err
	}
	allSchemas := reader.Columns()
	if err := reader.Close(); err != nil {
		return loadedBarData{}, err
	}

	schemaByName := make(map[string]snapshot.ColumnSchema, len(allSchemas))
	meta := archiveDatasetMeta{}
	out := loadedBarData{
		columns: map[string]bool{
			"data_time":  true,
			"subject_id": true,
			"series_tag": true,
		},
		allColumns: []string{"data_time", "subject_id", "series_tag"},
		filesRead:  1,
	}
	for _, col := range allSchemas {
		schemaByName[col.Name] = col
		out.columns[col.Name] = true
		out.allColumns = append(out.allColumns, col.Name)
		meta.Columns = append(meta.Columns, struct {
			Name       string            `json:"name"`
			Type       string            `json:"type"`
			Attributes map[string]string `json:"attributes"`
		}{
			Name:       col.Name,
			Type:       string(col.Type),
			Attributes: map[string]string{"fill": string(col.Fill)},
		})
	}
	out.meta = meta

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
	if opts.allValueAsString {
		for _, col := range allSchemas {
			if _, dup := strColIndex[col.Name]; !dup {
				strColIndex[col.Name] = len(strColNames)
				strColNames = append(strColNames, col.Name)
			}
		}
	} else {
		for _, col := range opts.stringColumns {
			if col == "" {
				continue
			}
			if _, dup := strColIndex[col]; !dup {
				strColIndex[col] = len(strColNames)
				strColNames = append(strColNames, col)
			}
		}
	}

	out.numColIndex = numColIndex
	out.strColIndex = strColIndex
	out.strColNames = strColNames

	// 仅从 Parquet 读取实际请求的列。
	reqSet := make(map[string]bool)
	var reqCols []string
	addReq := func(name string) {
		if _, exists := schemaByName[name]; !exists {
			return
		}
		if !reqSet[name] {
			reqSet[name] = true
			reqCols = append(reqCols, name)
		}
	}
	for _, name := range numColNames {
		addReq(name)
	}
	for _, name := range strColNames {
		addReq(name)
	}
	reqPos := make(map[string]int, len(reqCols))
	for i, name := range reqCols {
		reqPos[name] = i
	}

	seen := make(map[rowIdentity]struct{})
	strPool := make(map[string]string, 256)
	intern := func(s string) string {
		if s == "" {
			return ""
		}
		if v, ok := strPool[s]; ok {
			return v
		}
		cloned := strings.Clone(s)
		if len(strPool) < 65536 {
			strPool[cloned] = cloned
		}
		return cloned
	}

	_, err = snapshot.ReadBars(path, reqCols, func(row snapshot.BarRow) error {
		at := time.UnixMilli(row.BarStart).UTC()
		if !opts.filter.match(at) {
			return nil
		}
		key := exec.SeriesKey{Subject: intern(row.SubjectID), Tag: intern(row.SeriesTag)}
		if key.Subject == "" {
			key.Subject = "S"
		}
		id := rowIdentity{subject: key.Subject, tag: key.Tag, unixNano: at.UnixNano()}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("%s 存在重复行键（subject_id=%q, series_tag=%q, data_time=%s）",
				path, key.Subject, key.Tag, at.Format(time.RFC3339))
		}
		seen[id] = struct{}{}

		var numVals []float64
		if len(numColNames) > 0 {
			numVals = make([]float64, len(numColNames))
			for slot, name := range numColNames {
				rIdx, ok := reqPos[name]
				if !ok {
					numVals[slot] = math.NaN()
					continue
				}
				colType := schemaByName[name].Type
				if !colType.IsNumeric() && !row.Values[rIdx].Null {
					v, parseErr := parseNumericCell(row.Values[rIdx].Str)
					if parseErr != nil {
						return fmt.Errorf("%s 列 %s：%w", path, name, parseErr)
					}
					numVals[slot] = v
					continue
				}
				numVals[slot] = row.Values[rIdx].AsFloat64(colType)
			}
		}

		var strVals []string
		if len(strColNames) > 0 {
			strVals = make([]string, len(strColNames))
			for slot, name := range strColNames {
				rIdx, ok := reqPos[name]
				if !ok {
					continue
				}
				raw := barValueAsString(row.Values[rIdx], schemaByName[name].Type)
				if opts.allValueAsString {
					strVals[slot] = raw
				} else {
					strVals[slot] = intern(raw)
				}
			}
		}

		out.rows = append(out.rows, barDataRow{
			time:    at,
			key:     key,
			numVals: numVals,
			strVals: strVals,
		})
		return nil
	})
	if err != nil {
		return loadedBarData{}, err
	}
	return out, nil
}

func runEvalOnSnapshotDir(opts EvalOptions, out io.Writer) (retErr error) {
	if strings.TrimSpace(opts.Library) == "" || strings.TrimSpace(opts.Input) == "" || len(opts.FactorIDs) == 0 {
		return errors.New("--library、--input、--factor-id 必填")
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	reqBar, err := resolveSnapshotBarFlag(opts.Bar, opts.Freq)
	if err != nil {
		return err
	}
	filter, err := parseTimeFilter(opts.From, opts.To)
	if err != nil {
		return err
	}
	entries, err := readLibrary(opts.Library)
	if err != nil {
		return err
	}
	if entries, err = selectEntries(entries, opts.FactorIDs); err != nil {
		return err
	}
	var inputs []factorexpr.ProgramInput
	lookbacks := map[string]int{}
	factors := map[string]*factorexpr.Factor{}
	for _, entry := range entries {
		factor, err := factorexpr.Compile(entry.Spec)
		if err != nil {
			return fmt.Errorf("编译 %s：%w", entry.FactorID, err)
		}
		inputs = append(inputs, programInputForFactor(entry.FactorID, factor))
		lookbacks[entry.FactorID] = factor.Lookback
		factors[entry.FactorID] = factor
	}
	values, err := parseParamFlags(opts.Params, factors)
	if err != nil {
		return err
	}
	program, err := factorexpr.NewProgram(inputs)
	if err != nil {
		return err
	}

	var loadCols []string
	for _, c := range program.Columns {
		if c != FilledColumn {
			loadCols = append(loadCols, c)
		}
	}
	fromPtr, toPtr := timeFilterPtrs(filter)
	fillGaps := !opts.NoFillGaps
	ds, err := LoadDatasetFromSnapshot(opts.Input, SnapshotLoadOptions{
		DatasetID:    opts.DatasetID,
		Bar:          reqBar,
		MaxLookback:  program.Lookback,
		Columns:      loadCols,
		FillGaps:     fillGaps,
		NoFillGaps:   opts.NoFillGaps,
		ObservedGrid: opts.ObservedGrid,
		From:         fromPtr,
		To:           toPtr,
	})
	if err != nil {
		return err
	}
	if _, err := parseEvalFrequency(ds.Freq); err != nil {
		return err
	}
	if err := checkEvenGridHolidayGuard(opts.ObservedGrid, fillGaps, len(ds.Built.Panel.Series()), len(ds.Times), ds.Built.EmptyGridPeriods); err != nil {
		return err
	}

	params := buildExecParamMap(values, len(ds.Built.Panel.Series()))
	result, err := exec.Run(context.Background(), program, ds.Built.Panel, exec.Options{
		Start:       ds.Pad,
		End:         ds.Pad + len(ds.Times) - 1,
		Workers:     opts.Workers,
		Params:      params,
		PresentOnly: presentOnlyUniverses(inputs),
	})
	if err != nil {
		return err
	}
	var masked map[string]map[exec.SeriesKey]map[int]bool
	if !fillGaps {
		masked = gapMask(ds.Built.Panel, lookbacks, ds.Pad, len(ds.Times))
	}
	return writeEvalCSV(result, ds.Times, ds.Pad, ds.Built.RealPresent, masked, opts.Output, out)
}

func runInspectOnSnapshotDir(opts InspectOptions, format string, out io.Writer) error {
	filter, err := parseTimeFilter(opts.From, opts.To)
	if err != nil {
		return err
	}
	if isEncryptedFinalDirCompat(opts.Input) {
		return fmt.Errorf("快照目录 %s 为加密封存/终审目录，研究面板拒绝加载终审快照", opts.Input)
	}
	manifest, err := snapshot.ReadManifest(opts.Input)
	if err != nil {
		return err
	}
	if manifest.Sealed {
		return fmt.Errorf("快照目录 %s 为封存/终审快照，研究面板仅允许只读加载研究快照", opts.Input)
	}
	reqBar := strings.TrimSpace(opts.Bar)
	if reqBar == "" && strings.TrimSpace(opts.Freq) != "" {
		// 仅当数据集含多个频率时借用 --freq 匹配；单频率数据集留空即可自动选中。
		if _, selErr := selectSnapshotDataset(manifest, opts.DatasetID, ""); selErr != nil {
			reqBar = strings.TrimSpace(opts.Freq)
		}
	}
	dsMeta, err := selectSnapshotDataset(manifest, opts.DatasetID, reqBar)
	if err != nil {
		return err
	}

	colSchemaByName := make(map[string]snapshot.ColumnSchema, len(dsMeta.Columns))
	for _, c := range dsMeta.Columns {
		colSchemaByName[c.Name] = c
	}

	var requested []string
	seenReq := make(map[string]bool)
	for _, c := range opts.Columns {
		c = strings.TrimSpace(c)
		if c != "" && !seenReq[c] {
			seenReq[c] = true
			requested = append(requested, c)
		}
	}

	var numCols, groupCols []string
	if len(requested) == 0 {
		for _, c := range dsMeta.Columns {
			if c.Type.IsNumeric() {
				numCols = append(numCols, c.Name)
			} else {
				groupCols = append(groupCols, c.Name)
			}
		}
	} else {
		for _, name := range requested {
			col, ok := colSchemaByName[name]
			if !ok {
				return fmt.Errorf("快照数据集 (%s, %s) 中不存在列 %s", dsMeta.DatasetID, dsMeta.Bar, name)
			}
			if col.Type.IsNumeric() {
				numCols = append(numCols, name)
			} else {
				groupCols = append(groupCols, name)
			}
		}
	}

	fromPtr, toPtr := timeFilterPtrs(filter)
	ds, err := LoadDatasetFromSnapshot(opts.Input, SnapshotLoadOptions{
		DatasetID:    dsMeta.DatasetID,
		Bar:          dsMeta.Bar,
		MaxLookback:  1,
		Columns:      numCols,
		GroupColumns: groupCols,
		NoFillGaps:   true,
		ObservedGrid: true,
		From:         fromPtr,
		To:           toPtr,
	})
	if err != nil {
		return err
	}
	res, err := InspectLoaded(context.Background(), ds, nil, nil, requested)
	if err != nil {
		return err
	}
	if freq := strings.TrimSpace(opts.Freq); freq != "" {
		res.Frequency = freq
	}
	return writeInspectOutput(res, format, opts.Output, out)
}

func computeReportOnSnapshotDir(opts ReportOptions) (ReportResult, error) {
	if strings.TrimSpace(opts.Library) == "" || strings.TrimSpace(opts.Input) == "" {
		return ReportResult{}, errors.New("--library、--input 必填")
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	if opts.Quantiles == 0 {
		opts.Quantiles = defaultQuantiles
	}
	if opts.Quantiles < 2 || opts.Quantiles > 20 {
		return ReportResult{}, fmt.Errorf("--quantiles 必须在 2～20 之间，得到 %d", opts.Quantiles)
	}
	if len(opts.Horizons) == 0 {
		opts.Horizons = []int{1, 5, 20}
	}
	for _, h := range opts.Horizons {
		if h < 1 {
			return ReportResult{}, fmt.Errorf("--horizons 包含无效前瞻期 %d", h)
		}
	}
	if len(opts.DecayLags) == 0 {
		opts.DecayLags = []int{1, 2, 3, 5, 10}
	}
	for _, lag := range opts.DecayLags {
		if lag < 1 {
			return ReportResult{}, fmt.Errorf("--decay-lags 包含无效滞后期 %d", lag)
		}
	}
	priceCol := strings.TrimSpace(opts.PriceCol)
	if priceCol == "" {
		priceCol = panel.CloseField
	}
	adjCol := strings.TrimSpace(opts.AdjCol)
	groupCol := strings.TrimSpace(opts.GroupCol)
	seriesTagFilter := strings.TrimSpace(opts.SeriesTag)

	reqBar, err := resolveSnapshotBarFlag(opts.Bar, opts.Freq)
	if err != nil {
		return ReportResult{}, err
	}
	filter, err := parseTimeFilter(opts.From, opts.To)
	if err != nil {
		return ReportResult{}, err
	}
	entries, err := readLibrary(opts.Library)
	if err != nil {
		return ReportResult{}, err
	}
	if entries, err = selectEntries(entries, opts.FactorIDs); err != nil {
		return ReportResult{}, err
	}
	if len(entries) == 0 {
		return ReportResult{}, errors.New("因子库中没有可评估的因子")
	}

	factors := make(map[string]*factorexpr.Factor, len(entries))
	maxLookback := 1
	needCols := []string{priceCol}
	if adjCol != "" {
		needCols = append(needCols, adjCol)
	}
	for _, entry := range entries {
		factor, err := factorexpr.Compile(entry.Spec)
		if err != nil {
			return ReportResult{}, fmt.Errorf("编译 %s：%w", entry.FactorID, err)
		}
		factors[entry.FactorID] = factor
		if factor.Lookback > maxLookback {
			maxLookback = factor.Lookback
		}
		for _, c := range factor.InputColumns {
			if c != FilledColumn {
				needCols = append(needCols, c)
			}
		}
	}
	paramValues, err := parseParamFlags(opts.Params, factors)
	if err != nil {
		return ReportResult{}, err
	}

	var groupCols []string
	if groupCol != "" {
		groupCols = []string{groupCol}
	}
	fromPtr, toPtr := timeFilterPtrs(filter)
	fillGaps := !opts.NoFillGaps
	ds, err := LoadDatasetFromSnapshot(opts.Input, SnapshotLoadOptions{
		DatasetID:    opts.DatasetID,
		Bar:          reqBar,
		MaxLookback:  maxLookback,
		Columns:      needCols,
		GroupColumns: groupCols,
		FillGaps:     fillGaps,
		NoFillGaps:   opts.NoFillGaps,
		ObservedGrid: opts.ObservedGrid,
		From:         fromPtr,
		To:           toPtr,
		SeriesTag:    seriesTagFilter,
	})
	if err != nil {
		return ReportResult{}, err
	}
	if _, err := parseEvalFrequency(ds.Freq); err != nil {
		return ReportResult{}, err
	}
	numSeries := len(ds.Built.Panel.Series())
	numTimes := len(ds.Times)
	if err := checkEvenGridHolidayGuard(opts.ObservedGrid, fillGaps, numSeries, numTimes, ds.Built.EmptyGridPeriods); err != nil {
		return ReportResult{}, err
	}

	evalInputs := make([]FactorEvalInput, len(entries))
	for i, entry := range entries {
		evalInputs[i] = FactorEvalInput{
			FactorID:             entry.FactorID,
			Factor:               factors[entry.FactorID],
			Params:               paramValues[entry.FactorID],
			AllowPartialUniverse: entry.AllowPartialUniverse,
		}
	}
	items, err := EvaluateReportOnLoaded(context.Background(), ds, evalInputs, ReportCalcOptions{
		Horizons:  opts.Horizons,
		DecayLags: opts.DecayLags,
		Quantiles: opts.Quantiles,
		PriceCol:  priceCol,
		AdjCol:    adjCol,
		GroupCol:  groupCol,
		Workers:   opts.Workers,
	})
	if err != nil {
		return ReportResult{}, err
	}

	var warnings []string
	if !opts.ObservedGrid && ds.Built.EmptyGridPeriods > 0 {
		warnings = append(warnings, fmt.Sprintf("等距网格上有 %d/%d 个时刻全市场无真实行（若为含休市/午休的股票数据，请加 --observed-grid）", ds.Built.EmptyGridPeriods, numTimes))
	}
	tagNames, tagBuckets := groupSeriesByTag(ds.Built.Panel.Series())
	primaryTagIdx := pickPrimaryTagBucket(tagBuckets)
	quantileTag := ""
	if primaryTagIdx >= 0 {
		quantileTag = tagNames[primaryTagIdx]
	}
	if len(tagNames) > 1 {
		warnings = append(warnings, fmt.Sprintf(
			"输入包含 %d 个 series_tag（%s）：截面 IC/衰减已按同日跨 tag 均值合并（不虚增期数与 t-stat），分层与多空采用序列最多的 %q（建议传 --series-tag 单独评估）",
			len(tagNames), strings.Join(tagNames, "、"), quantileTag,
		))
	}

	reports := make([]FactorReport, len(items))
	for i, it := range items {
		reports[i] = it.FactorReport
		for _, hr := range it.Horizons {
			if hr.LongShort != nil && hr.LongShort.DroppedObsRatio > 0.05 {
				warnings = append(warnings, fmt.Sprintf(
					"因子 %s（H=%d）分层后有 %.1f%% 观测因缺少 t+%d 前瞻收益被剔除（桶内按剩余有效标的重新等权，请留意残余偏差）",
					it.OutputName, hr.Horizon, hr.LongShort.DroppedObsRatio*100, hr.Horizon,
				))
			}
		}
	}

	var reportTags []string
	if len(tagNames) > 1 || (len(tagNames) == 1 && tagNames[0] != "") {
		reportTags = tagNames
	}

	return ReportResult{
		Input:             opts.Input,
		Library:           opts.Library,
		Freq:              ds.Freq,
		ObservedGrid:      opts.ObservedGrid,
		FillGaps:          fillGaps,
		PriceCol:          priceCol,
		AdjCol:            adjCol,
		GroupCol:          groupCol,
		SeriesTags:        reportTags,
		QuantileSeriesTag: quantileTag,
		FilesRead:         1,
		Periods:           numTimes,
		Series:            numSeries,
		StartTime:         ds.Times[0].UTC().Format(time.RFC3339),
		EndTime:           ds.Times[numTimes-1].UTC().Format(time.RFC3339),
		PeriodsPerYear:    ds.PeriodsPerYear,
		Quantiles:         opts.Quantiles,
		Warnings:          warnings,
		Factors:           reports,
	}, nil
}

func computeStressOnSnapshotDir(opts StressOptions) (StressResult, error) {
	if strings.TrimSpace(opts.Library) == "" || strings.TrimSpace(opts.Input) == "" {
		return StressResult{}, errors.New("--library、--input 必填")
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	if opts.Horizon == 0 {
		opts.Horizon = 1
	}
	if opts.Horizon < 1 {
		return StressResult{}, fmt.Errorf("--horizon 必须为正整数，得到 %d", opts.Horizon)
	}
	if opts.Quantiles == 0 {
		opts.Quantiles = defaultQuantiles
	}
	if opts.Quantiles < 2 || opts.Quantiles > 20 {
		return StressResult{}, fmt.Errorf("--quantiles 必须在 2～20 之间，得到 %d", opts.Quantiles)
	}
	if opts.LiquidityWindow == 0 {
		opts.LiquidityWindow = defaultLiquidityWindow
	}
	if opts.LiquidityWindow < 1 {
		return StressResult{}, fmt.Errorf("--liquidity-window 必须为正整数，得到 %d", opts.LiquidityWindow)
	}
	if opts.Trials < 0 {
		return StressResult{}, fmt.Errorf("--trials 不能为负数，得到 %d", opts.Trials)
	}

	priceCol := strings.TrimSpace(opts.PriceCol)
	if priceCol == "" {
		priceCol = panel.CloseField
	}
	adjCol := strings.TrimSpace(opts.AdjCol)
	groupCol := strings.TrimSpace(opts.GroupCol)
	seriesTagFilter := strings.TrimSpace(opts.SeriesTag)
	explicitIdeaID := strings.TrimSpace(opts.IdeaID)
	trialLogPath := strings.TrimSpace(opts.TrialLogPath)
	if trialLogPath == "" && !opts.NoTrialLog {
		trialLogPath = DefaultTrialLogPath
	}

	reqBar, err := resolveSnapshotBarFlag(opts.Bar, opts.Freq)
	if err != nil {
		return StressResult{}, err
	}
	filter, err := parseTimeFilter(opts.From, opts.To)
	if err != nil {
		return StressResult{}, err
	}
	entries, err := readLibrary(opts.Library)
	if err != nil {
		return StressResult{}, err
	}
	if entries, err = selectEntries(entries, opts.FactorIDs); err != nil {
		return StressResult{}, err
	}
	if len(entries) == 0 {
		return StressResult{}, errors.New("因子库中没有可压测的因子")
	}

	factors := make(map[string]*factorexpr.Factor, len(entries))
	maxLookback := 1
	for _, entry := range entries {
		factor, err := factorexpr.Compile(entry.Spec)
		if err != nil {
			return StressResult{}, fmt.Errorf("编译 %s：%w", entry.FactorID, err)
		}
		factors[entry.FactorID] = factor
		if factor.Lookback > maxLookback {
			maxLookback = factor.Lookback
		}
	}
	paramValues, err := parseParamFlags(opts.Params, factors)
	if err != nil {
		return StressResult{}, err
	}
	baseParams := make(map[string]map[string]float64, len(factors))
	for factorID, f := range factors {
		if given, ok := paramValues[factorID]; ok {
			cp := make(map[string]float64, len(given))
			for k, v := range given {
				cp[k] = v
			}
			baseParams[factorID] = cp
		} else {
			baseParams[factorID] = f.Defaults()
		}
	}

	var logState trialLogState
	if !opts.NoTrialLog && trialLogPath != "" {
		logState, err = readTrialLogState(trialLogPath)
		if err != nil {
			return StressResult{}, err
		}
	} else {
		logState = trialLogState{counts: map[string]int{}, fingerprints: map[string]bool{}}
	}

	var groupCols []string
	if groupCol != "" {
		groupCols = []string{groupCol}
	}
	fromPtr, toPtr := timeFilterPtrs(filter)
	fillGaps := !opts.NoFillGaps
	// 加载全部数值列，便于自动探测 open / amount / circ_mv / volume 等辅助列。
	ds, err := LoadDatasetFromSnapshot(opts.Input, SnapshotLoadOptions{
		DatasetID:    opts.DatasetID,
		Bar:          reqBar,
		MaxLookback:  maxLookback,
		GroupColumns: groupCols,
		FillGaps:     fillGaps,
		NoFillGaps:   opts.NoFillGaps,
		ObservedGrid: opts.ObservedGrid,
		From:         fromPtr,
		To:           toPtr,
		SeriesTag:    seriesTagFilter,
	})
	if err != nil {
		return StressResult{}, err
	}
	if _, err := parseEvalFrequency(ds.Freq); err != nil {
		return StressResult{}, err
	}
	numSeries := len(ds.Built.Panel.Series())
	numTimes := len(ds.Times)
	if err := checkEvenGridHolidayGuard(opts.ObservedGrid, fillGaps, numSeries, numTimes, ds.Built.EmptyGridPeriods); err != nil {
		return StressResult{}, err
	}

	evalInputs := make([]FactorEvalInput, len(entries))
	for i, entry := range entries {
		evalInputs[i] = FactorEvalInput{
			FactorID:             entry.FactorID,
			Factor:               factors[entry.FactorID],
			Params:               baseParams[entry.FactorID],
			AllowPartialUniverse: entry.AllowPartialUniverse,
		}
	}
	items, meta, err := computeStressOnLoadedInternal(context.Background(), ds, evalInputs, StressCalcOptions{
		Horizon:         opts.Horizon,
		Quantiles:       opts.Quantiles,
		PriceCol:        priceCol,
		OpenCol:         opts.OpenCol,
		AdjCol:          adjCol,
		GroupCol:        groupCol,
		LiquidityCol:    opts.LiquidityCol,
		CapCol:          opts.CapCol,
		LiquidityWindow: opts.LiquidityWindow,
		Workers:         opts.Workers,
	}, nil)
	if err != nil {
		return StressResult{}, err
	}

	// 按 CLI 试验日志规则重算维度 6（含本地 JSONL 去重、红线置顶与写盘），与 CSV 路径口径完全一致。
	cfgHash := stressConfigHash(opts.From, opts.To, opts.Quantiles, seriesTagFilter, priceCol, adjCol, opts.ObservedGrid, fillGaps)
	colHashes := make([]string, len(items))
	ideaIDForCol := make([]string, len(items))
	colIsDup := make([]bool, len(items))
	batchNewCounts := make(map[string]int)
	batchAllCounts := make(map[string]int)
	seenInBatch := make(map[string]bool, len(items))

	for c, it := range items {
		if f := factors[it.FactorID]; f != nil {
			colHashes[c] = factorDefinitionHashShort(f)
		}
		id := explicitIdeaID
		if id == "" {
			id = it.FactorID
		}
		ideaIDForCol[c] = id
		batchAllCounts[id]++
		fp := trialFingerprint(id, it.FactorID, it.OutputName, colHashes[c], cfgHash, baseParams[it.FactorID], opts.Input, ds.Freq, opts.Horizon)
		if !opts.NoTrialLog && (logState.fingerprints[fp] || seenInBatch[fp]) {
			colIsDup[c] = true
		} else {
			seenInBatch[fp] = true
			batchNewCounts[id]++
		}
	}

	factorReports := make([]FactorStressReport, len(items))
	var newTrialRecords []TrialRecord
	nowText := time.Now().UTC().Format(time.RFC3339)

	for c, it := range items {
		ideaID := ideaIDForCol[c]
		prior := logState.counts[ideaID]
		loggedTotal := prior + batchNewCounts[ideaID]
		totalTrials := loggedTotal
		if opts.NoTrialLog {
			prior = 0
			loggedTotal = 0
			totalTrials = batchAllCounts[ideaID]
		}
		if opts.Trials > 0 {
			totalTrials = opts.Trials
		}
		if totalTrials < 1 {
			totalTrials = 1
		}

		var dsrStats perfmetrics.DeflatedSharpeStats
		var periodSR, annSR *float64
		var dsrNotes []string
		if it.BaselineLS == nil {
			dsrStats = perfmetrics.DeflatedSharpeStats{Trials: totalTrials}
			dsrNotes = append(dsrNotes, "有效多空换仓样本不足，无法计算 Deflated Sharpe")
		} else if it.BaselineLS.Bankrupt {
			dsrStats = perfmetrics.DeflatedSharpeStats{Trials: totalTrials, SampleSize: len(it.BaseLongShortReturns)}
			dsrNotes = append(dsrNotes, "多空组合已爆仓，省略 Deflated Sharpe")
		} else {
			dsrStats = perfmetrics.ComputeDeflatedSharpe(it.BaseLongShortReturns, meta.horizonAnnual, totalTrials, 0)
			periodSR = dsrStats.PeriodSharpe
			annSR = dsrStats.ObservedSharpe
		}
		if opts.NoTrialLog && opts.Trials == 0 {
			dsrNotes = append(dsrNotes, "--no-trial-log 模式下未计入本地历史试验次数，DSR 仅按本次试验数折减")
		} else if colIsDup[c] {
			dsrNotes = append(dsrNotes, "本次与试验日志已有完全相同定义/参数/输入的试验记录，未重复累加试验次数")
		}

		overfitCount := max(totalTrials, loggedTotal)
		overfitTriggered := overfitCount > TrialOverfitWarningThreshold
		if overfitTriggered {
			overfitMsg := fmt.Sprintf("研究思路 %q 累计试验 %d 次，已超 %d 次调参过拟合警戒线（Deflated Sharpe 已按 M=%d 折减）",
				ideaID, overfitCount, TrialOverfitWarningThreshold, totalTrials)
			dsrNotes = append([]string{overfitMsg}, dsrNotes...)
		}

		trialDSR := TrialDSRStress{
			IdeaID:           ideaID,
			PriorTrials:      prior,
			LoggedTrials:     loggedTotal,
			TotalTrials:      totalTrials,
			DuplicateSkipped: colIsDup[c],
			OverfitThreshold: TrialOverfitWarningThreshold,
			OverfitTriggered: overfitTriggered,
			Stats:            dsrStats,
			Message:          strings.Join(dsrNotes, "；"),
		}
		if !opts.NoTrialLog {
			trialDSR.TrialLogPath = trialLogPath
			trialDSR.TrialLogWritten = !colIsDup[c]
		}

		rep := it.FactorStressReport
		rep.TrialDSR = trialDSR
		rep.Alerts = buildStressAlerts(overfitTriggered, dsrNotes, rep.DeMagnitude, rep.Delay, rep.ParamScan, rep.SubUniverse, rep.Neutralization, rep.BaselineLS, opts.Horizon)
		factorReports[c] = rep

		if !opts.NoTrialLog && !colIsDup[c] {
			newTrialRecords = append(newTrialRecords, TrialRecord{
				Timestamp:        nowText,
				IdeaID:           ideaID,
				FactorID:         it.FactorID,
				OutputName:       it.OutputName,
				DefinitionHash:   colHashes[c],
				ConfigHash:       cfgHash,
				Params:           baseParams[it.FactorID],
				Input:            opts.Input,
				Freq:             ds.Freq,
				Horizon:          opts.Horizon,
				SampleSize:       dsrStats.SampleSize,
				PeriodSharpe:     periodSR,
				AnnualizedSharpe: annSR,
			})
		}
	}

	var warnings []string
	seenOverfitIdea := make(map[string]bool)
	for _, fr := range factorReports {
		if fr.TrialDSR.OverfitTriggered && !seenOverfitIdea[fr.TrialDSR.IdeaID] {
			seenOverfitIdea[fr.TrialDSR.IdeaID] = true
			warnings = append(warnings, "【红线告警】"+fr.Alerts[0].Message)
		}
	}
	if !opts.ObservedGrid && ds.Built.EmptyGridPeriods > 0 {
		warnings = append(warnings, fmt.Sprintf("等距网格上有 %d/%d 个时刻无真实行（若为含休市/午休的股票数据，请加 --observed-grid）", ds.Built.EmptyGridPeriods, numTimes))
	}
	if numSeries < minCrossSectionForIC {
		warnings = append(warnings, fmt.Sprintf("输入仅有 %d 条序列（低于截面 IC 最小要求 %d），截面指标与分层多空压测无法评估", numSeries, minCrossSectionForIC))
	}
	warnings = append(warnings, meta.warnings...)

	if !opts.NoTrialLog && trialLogPath != "" && len(newTrialRecords) > 0 {
		if err := appendTrialLogRecords(trialLogPath, newTrialRecords); err != nil {
			return StressResult{}, err
		}
	}

	var reportTags []string
	if len(meta.tagNames) > 1 || (len(meta.tagNames) == 1 && meta.tagNames[0] != "") {
		reportTags = meta.tagNames
	}

	return StressResult{
		Input:             opts.Input,
		Library:           opts.Library,
		Freq:              ds.Freq,
		Horizon:           opts.Horizon,
		Quantiles:         opts.Quantiles,
		ObservedGrid:      opts.ObservedGrid,
		FillGaps:          fillGaps,
		PriceCol:          priceCol,
		OpenCol:           meta.openCol,
		AdjCol:            adjCol,
		GroupCol:          groupCol,
		LiquidityMetric:   meta.liqMetricLabel,
		CapMetric:         meta.capMetricLabel,
		SeriesTags:        reportTags,
		QuantileSeriesTag: meta.quantileTag,
		FilesRead:         1,
		Periods:           numTimes,
		Series:            numSeries,
		StartTime:         meta.startTime,
		EndTime:           meta.endTime,
		PeriodsPerYear:    ds.PeriodsPerYear,
		Warnings:          warnings,
		Factors:           factorReports,
	}, nil
}
