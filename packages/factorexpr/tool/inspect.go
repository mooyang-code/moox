package tool

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/perfmetrics"
)

// InspectOptions 是离线数据 6 Tips 体检（factor local inspect）的参数。
type InspectOptions struct {
	Input     string
	DatasetID string
	Bar       string
	Columns   []string
	From      string
	To        string
	Freq      string
	Format    string
	Output    string
}

// ColumnInspect 是单个字段的 BRAIN 6 Tips 体检摘要：全池截面覆盖度、行内非空率、时间范围、真实更新频率探测、零值/符号比例与分位数分布。
type ColumnInspect struct {
	Column        string  `json:"column"`
	Kind          string  `json:"kind"` // numeric | string | empty
	ValidRows     int     `json:"valid_rows"`
	MissingRows   int     `json:"missing_rows"`
	NonFiniteRows int     `json:"non_finite_rows,omitempty"`
	MissingRatio  float64 `json:"missing_ratio"`
	// CSCoverage* 以数据集全部序列数（Series）为分母，同时捕捉单元格空值与整行缺失（标的未到位）。
	CSCoverageMean float64 `json:"cs_coverage_mean"`
	CSCoverageMin  float64 `json:"cs_coverage_min"`
	CSCoverageMax  float64 `json:"cs_coverage_max"`
	// RowNonNullMean 以各时刻实际存在行数为分母（行内非空率），便于区分“整行缺失”与“行内空值”。
	RowNonNullMean       float64             `json:"row_non_null_mean"`
	FirstValidTime       string              `json:"first_valid_time,omitempty"`
	LastValidTime        string              `json:"last_valid_time,omitempty"`
	ValidPeriods         int                 `json:"valid_periods"`
	TotalPeriods         int                 `json:"total_periods"`
	TimeCoverageRatio    float64             `json:"time_coverage_ratio"`
	UpdateChangeRates    map[string]*float64 `json:"update_change_rates"` // 键 "1","5","22","66","252"：按原始时间轴前向延续口径在各窗口内发生变动的占比
	MedianUpdateInterval *float64            `json:"median_update_interval,omitempty"`
	InferredFrequency    string              `json:"inferred_frequency"` // per_bar | weekly_like | monthly_like | quarterly_like | annual_like | static | sparse | insufficient_data
	ZeroRatio            *float64            `json:"zero_ratio,omitempty"`
	PositiveRatio        *float64            `json:"positive_ratio,omitempty"`
	NegativeRatio        *float64            `json:"negative_ratio,omitempty"`
	Mean                 *float64            `json:"mean,omitempty"`
	Std                  *float64            `json:"std,omitempty"`
	Min                  *float64            `json:"min,omitempty"`
	P1                   *float64            `json:"p1,omitempty"`
	P5                   *float64            `json:"p5,omitempty"`
	P25                  *float64            `json:"p25,omitempty"`
	P50                  *float64            `json:"p50,omitempty"`
	P75                  *float64            `json:"p75,omitempty"`
	P95                  *float64            `json:"p95,omitempty"`
	P99                  *float64            `json:"p99,omitempty"`
	Max                  *float64            `json:"max,omitempty"`
	DistinctStrings      int                 `json:"distinct_strings,omitempty"`
	Warnings             []string            `json:"warnings,omitempty"`
}

// InspectResult 是 factor local inspect 的完整输出。
type InspectResult struct {
	Input     string          `json:"input"`
	FilesRead int             `json:"files_read"`
	TotalRows int             `json:"total_rows"`
	Subjects  int             `json:"subjects"`
	Series    int             `json:"series"`
	Periods   int             `json:"periods"`
	StartTime string          `json:"start_time,omitempty"`
	EndTime   string          `json:"end_time,omitempty"`
	Frequency string          `json:"frequency,omitempty"`
	Columns   []ColumnInspect `json:"columns"`
}

var inspectWindows = []int{1, 5, 22, 66, 252}

// RunInspectArgs 解析命令行参数并执行离线数据体检。
func RunInspectArgs(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	input := fs.String("input", "", "K 线 CSV / .csv.gz / .parquet 文件、归档分区目录或研究快照目录（必填）")
	datasetID := fs.String("dataset-id", "", "研究快照数据集 ID（--input 为多数据集快照目录时必填）")
	bar := fs.String("bar", "", "研究快照频率（--input 为多频率快照目录时必填）")
	from := fs.String("from", "", "起始数据时间（含，RFC3339 或 UTC 日期）")
	to := fs.String("to", "", "结束数据时间（不含，RFC3339 或 UTC 日期）")
	freq := fs.String("freq", "", "数据频率标签（可选，不传时尝试从 dataset.json 或快照清单读取）")
	format := fs.String("format", "markdown", "输出格式：markdown | json | csv")
	output := fs.String("output", "", "输出文件路径（留空打印到标准输出）")
	var cols listFlag
	fs.Var(&cols, "columns", "待体检的列名（可重复或逗号分隔；省略时体检全部非系统列）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return RunInspect(InspectOptions{
		Input:     *input,
		DatasetID: *datasetID,
		Bar:       *bar,
		Columns:   cols,
		From:      *from,
		To:        *to,
		Freq:      *freq,
		Format:    *format,
		Output:    *output,
	}, out)
}

// RunInspect 执行自动化 BRAIN 6 Tips 数据体检：全池覆盖率、时间范围、真实更新频率、零值/符号占比与分位数分布。
func RunInspect(opts InspectOptions, out io.Writer) error {
	if strings.TrimSpace(opts.Input) == "" {
		return errors.New("--input 必填")
	}
	format, err := normalizeReportFormat(opts.Format)
	if err != nil {
		return err
	}
	if isSnapshotDir(opts.Input) {
		return runInspectOnSnapshotDir(opts, format, out)
	}
	if strings.TrimSpace(opts.DatasetID) != "" || strings.TrimSpace(opts.Bar) != "" {
		return errors.New("--dataset-id 与 --bar 仅在 --input 为研究快照目录时有效")
	}
	filter, err := parseTimeFilter(opts.From, opts.To)
	if err != nil {
		return err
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

	// 单遍读取（未传 --columns 时直接读全部非系统列为原始字符串），避免对归档 .csv.gz 重复解压扫描两次。
	data, err := readBarsInput(opts.Input, readBarsOptions{
		stringColumns:    requested,
		allValueAsString: len(requested) == 0,
		filter:           filter,
	})
	if err != nil {
		return err
	}
	if len(requested) > 0 {
		for _, col := range requested {
			if !data.columns[col] {
				return fmt.Errorf("输入数据中不存在列 %s", col)
			}
		}
	}
	targetCols := requested
	if len(targetCols) == 0 {
		targetCols = data.strColNames
	}
	if len(targetCols) == 0 {
		return errors.New("输入数据没有可体检的值列")
	}
	if len(data.rows) == 0 {
		return errors.New("指定范围内没有数据行")
	}

	// 汇总数据集级元信息与升序时间轴索引，用于保留真实期次步距探测更新频率。
	subjectSet := make(map[string]struct{})
	seriesSet := make(map[exec.SeriesKey]struct{})
	periodRows := make(map[int64]int)
	var uniqueTimes []time.Time
	for _, row := range data.rows {
		subjectSet[row.key.Subject] = struct{}{}
		seriesSet[row.key] = struct{}{}
		ns := row.time.UnixNano()
		if periodRows[ns] == 0 {
			uniqueTimes = append(uniqueTimes, row.time)
		}
		periodRows[ns]++
	}
	slices.SortFunc(uniqueTimes, func(a, b time.Time) int { return a.Compare(b) })
	timeIndex := make(map[int64]int, len(uniqueTimes))
	for i, at := range uniqueTimes {
		timeIndex[at.UnixNano()] = i
	}

	// 按 (series, time) 排序索引，避免复制整个 row 切片。
	order := make([]int, len(data.rows))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		ra, rb := data.rows[a], data.rows[b]
		if ra.key.Subject != rb.key.Subject {
			return strings.Compare(ra.key.Subject, rb.key.Subject)
		}
		if ra.key.Tag != rb.key.Tag {
			return strings.Compare(ra.key.Tag, rb.key.Tag)
		}
		return ra.time.Compare(rb.time)
	})

	freq := strings.TrimSpace(opts.Freq)
	if freq == "" {
		freq = data.meta.Frequency
	}
	res := InspectResult{
		Input:     opts.Input,
		FilesRead: data.filesRead,
		TotalRows: len(data.rows),
		Subjects:  len(subjectSet),
		Series:    len(seriesSet),
		Periods:   len(uniqueTimes),
		StartTime: uniqueTimes[0].UTC().Format(time.RFC3339),
		EndTime:   uniqueTimes[len(uniqueTimes)-1].UTC().Format(time.RFC3339),
		Frequency: freq,
		Columns:   make([]ColumnInspect, 0, len(targetCols)),
	}

	for _, col := range targetCols {
		res.Columns = append(res.Columns, inspectColumn(&data, col, order, periodRows, timeIndex, len(seriesSet)))
	}
	return writeInspectOutput(res, format, opts.Output, out)
}

func inspectColumn(
	data *loadedBarData,
	col string,
	order []int,
	periodRows map[int64]int,
	timeIndex map[int64]int,
	totalSeries int,
) ColumnInspect {
	rows := data.rows
	totalRows := len(rows)
	totalPeriods := len(periodRows)
	slot, hasSlot := data.strColIndex[col]
	// 跨分区文件发生列演进（后期分区新增列）时，早期行的 strVals 长度小于新列 slot，读取前必须做边界保护。
	strAt := func(row barDataRow) string {
		if !hasSlot || slot >= len(row.strVals) {
			return ""
		}
		return row.strVals[slot]
	}

	// 判断列类型：统计能解析为数值与非数值的单元格，若混合脏文本则给出显式提醒。
	numParseOK, numParseFail := 0, 0
	var firstBadSample string
	for _, row := range rows {
		raw := strAt(row)
		if raw == "" {
			continue
		}
		if _, err := parseNumericCell(raw); err != nil {
			numParseFail++
			if firstBadSample == "" {
				firstBadSample = raw
			}
		} else {
			numParseOK++
		}
	}
	kind := "numeric"
	if numParseOK == 0 && numParseFail == 0 {
		kind = "empty"
	} else if numParseFail > 0 {
		kind = "string"
	}

	validPerPeriod := make(map[int64]int, totalPeriods)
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

	// 按排序后的 (series, time) 逐序列扫描，并按原始时间轴下标（不压缩缺失期）探测真实更新频率。
	for start := 0; start < len(order); {
		key := rows[order[start]].key
		end := start + 1
		for end < len(order) && rows[order[end]].key == key {
			end++
		}
		firstSeriesTi := timeIndex[rows[order[start]].time.UnixNano()]
		lastSeriesTi := timeIndex[rows[order[end-1]].time.UnixNano()]
		activeSpanBars += lastSeriesTi - firstSeriesTi + 1

		hasPrev := false
		prevTi := -1
		prevNum := 0.0
		prevInt := int64(0)
		prevIsInt := false
		prevStr := ""
		firstValidTi := -1
		var changePositions []int

		for idx := start; idx < end; idx++ {
			row := rows[order[idx]]
			ti := timeIndex[row.time.UnixNano()]
			raw := strAt(row)
			if raw == "" {
				missingRows++
				continue
			}
			if kind == "numeric" {
				v, err := parseNumericCell(raw)
				if err != nil || math.IsNaN(v) {
					missingRows++
					continue
				}
				if math.IsInf(v, 0) {
					nonFiniteRows++
					continue
				}
				validRows++
				validPerPeriod[row.time.UnixNano()]++
				if firstValid.IsZero() || row.time.Before(firstValid) {
					firstValid = row.time
				}
				if lastValid.IsZero() || row.time.After(lastValid) {
					lastValid = row.time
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

				// 精确比较变动：双 int64 按整数比（防 19 位整数转 float64 丢精度），否则按 float64 精确不等（防 1e-13 量级被误判静态）。
				intVal, isInt := parseExactInt64(raw)
				if !hasPrev {
					hasPrev = true
					firstValidTi = ti
					prevTi = ti
					prevNum = v
					prevInt = intVal
					prevIsInt = isInt
				} else {
					changed := false
					if isInt && prevIsInt {
						changed = intVal != prevInt
					} else {
						changed = v != prevNum
					}
					if changed {
						changePositions = append(changePositions, ti)
						intervals = append(intervals, float64(ti-prevTi))
						prevTi = ti
						prevNum = v
						prevInt = intVal
						prevIsInt = isInt
					}
				}
			} else if kind == "string" {
				validRows++
				validPerPeriod[row.time.UnixNano()]++
				if firstValid.IsZero() || row.time.Before(firstValid) {
					firstValid = row.time
				}
				if lastValid.IsZero() || row.time.After(lastValid) {
					lastValid = row.time
				}
				distinctStr[raw] = struct{}{}
				if !hasPrev {
					hasPrev = true
					firstValidTi = ti
					prevTi = ti
					prevStr = raw
				} else if raw != prevStr {
					changePositions = append(changePositions, ti)
					intervals = append(intervals, float64(ti-prevTi))
					prevTi = ti
					prevStr = raw
				}
			}
		}

		// 在原始时间轴 [firstValidTi .. lastSeriesTi] 上统计各窗口变动率（缺失期视为前值延续未变动）。
		if firstValidTi >= 0 && lastSeriesTi > firstValidTi {
			accumulateTimelineUpdateStats(firstValidTi, lastSeriesTi, changePositions, winChanged, winTotal)
		}
		start = end
	}

	// 计算双覆盖率：
	// 1) CSCoverage* 以全池总序列数 totalSeries 为分母（同时反映单元格缺失与整行缺失）；
	// 2) RowNonNullMean 以当期实际存在行数为分母（行内非空率）。
	csSum, csMin, csMax := 0.0, 1.0, 0.0
	rowNonNullSum := 0.0
	if totalPeriods == 0 {
		csMin = 0
	}
	for ts, nRows := range periodRows {
		validAtTs := validPerPeriod[ts]
		csCov := 0.0
		if totalSeries > 0 {
			csCov = float64(validAtTs) / float64(totalSeries)
		}
		csSum += csCov
		if csCov < csMin {
			csMin = csCov
		}
		if csCov > csMax {
			csMax = csCov
		}
		if nRows > 0 {
			rowNonNullSum += float64(validAtTs) / float64(nRows)
		}
	}
	csMean := 0.0
	rowNonNullMean := 0.0
	if totalPeriods > 0 {
		csMean = csSum / float64(totalPeriods)
		rowNonNullMean = rowNonNullSum / float64(totalPeriods)
	}
	validPeriods := len(validPerPeriod)
	timeCov := 0.0
	if totalPeriods > 0 {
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
		if numParseOK > 0 && numParseFail > 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf("该列混合了 %d 个数值与 %d 个非数值文本（如 %q），已按字符串列处理，请检查脏数据", numParseOK, numParseFail, firstBadSample))
		}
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
			// 双遍中心化方差，避免大均值小方差下的相消误差。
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

	// 生成可读诊断提醒。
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

func parseExactInt64(raw string) (int64, bool) {
	if strings.ContainsAny(raw, ".eE") {
		return 0, false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// accumulateTimelineUpdateStats 在原始时间轴 [firstTi .. lastTi] 上（缺失期按前向延续计为未变动）
// 统计 N=1（相邻步变动率）与 N∈{5,22,66,252}（长度为 N 的窗口内存在至少一次变动的比例，与前向填充后 ts_std(x, N) != 0 等价）。
func accumulateTimelineUpdateStats(firstTi, lastTi int, changePositions []int, winChanged, winTotal []int) {
	span := lastTi - firstTi + 1
	if span < 2 {
		return
	}
	changePrefix := make([]int, span)
	for _, pos := range changePositions {
		rel := pos - firstTi
		if rel > 0 && rel < span {
			changePrefix[rel] = 1
		}
	}
	for i := 1; i < span; i++ {
		changePrefix[i] += changePrefix[i-1]
	}
	// N=1（相邻一期发生变动的占比）
	winTotal[0] += span - 1
	winChanged[0] += changePrefix[span-1]

	for wi := 1; wi < len(inspectWindows); wi++ {
		w := inspectWindows[wi]
		if span < w {
			continue
		}
		for i := w - 1; i < span; i++ {
			winTotal[wi]++
			if changePrefix[i]-changePrefix[i-w+1] > 0 {
				winChanged[wi]++
			}
		}
	}
}

func inferUpdateFrequency(rates map[string]*float64) string {
	r1 := rates["1"]
	if r1 == nil {
		return "insufficient_data"
	}
	if *r1 >= 0.50 {
		return "per_bar"
	}
	if r5 := rates["5"]; r5 != nil && *r5 >= 0.60 {
		return "weekly_like"
	}
	if r22 := rates["22"]; r22 != nil && *r22 >= 0.60 {
		return "monthly_like"
	}
	if r66 := rates["66"]; r66 != nil && *r66 >= 0.60 {
		return "quarterly_like"
	}
	if r252 := rates["252"]; r252 != nil && *r252 >= 0.60 {
		return "annual_like"
	}
	// 样本长度不足 252 期且短窗口未达高变动率时，无法区分低频（月/季/年频）与静态/稀疏，明确标记为样本不足。
	if rates["252"] == nil {
		return "insufficient_data"
	}
	maxRate := *r1
	for _, w := range inspectWindows[1:] {
		if ptr := rates[strconv.Itoa(w)]; ptr != nil && *ptr > maxRate {
			maxRate = *ptr
		}
	}
	if maxRate < 0.01 {
		return "static"
	}
	return "sparse"
}

func frequencyLabelZH(code string) string {
	switch code {
	case "per_bar":
		return "逐期更新"
	case "weekly_like":
		return "周频级（约 5 期）"
	case "monthly_like":
		return "月频级（约 22 期）"
	case "quarterly_like":
		return "季频级（约 66 期）"
	case "annual_like":
		return "年频级（约 252 期）"
	case "static":
		return "静态/常值"
	case "sparse":
		return "稀疏低频"
	default:
		return "样本不足"
	}
}

func sortedQuantile(sorted []float64, p float64) *float64 {
	n := len(sorted)
	if n == 0 {
		return nil
	}
	if n == 1 {
		return perfmetrics.FinitePtr(sorted[0])
	}
	pos := float64(p * float64(n-1))
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return perfmetrics.FinitePtr(sorted[lo])
	}
	w := pos - float64(lo)
	return perfmetrics.FinitePtr(sorted[lo] + float64(w*(sorted[hi]-sorted[lo])))
}

func safeRatio(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func normalizeReportFormat(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "" {
		return "markdown", nil
	}
	switch f {
	case "markdown", "json", "csv":
		return f, nil
	default:
		return "", fmt.Errorf("--format 只支持 markdown、json 或 csv，得到 %q", raw)
	}
}

func writeInspectOutput(res InspectResult, format, outputPath string, out io.Writer) (retErr error) {
	writer := out
	var file *os.File
	if strings.TrimSpace(outputPath) != "" {
		var err error
		file, err = os.Create(outputPath)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := closeOutputFile(file, outputPath); retErr == nil && closeErr != nil {
				retErr = closeErr
			}
		}()
		writer = file
	}
	switch format {
	case "json":
		enc := json.NewEncoder(writer)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	case "csv":
		return writeInspectCSV(res, writer)
	default:
		return writeInspectMarkdown(res, writer)
	}
}

func writeInspectCSV(res InspectResult, out io.Writer) error {
	w := csv.NewWriter(out)
	header := []string{
		"column", "kind", "valid_rows", "missing_rows", "non_finite_rows", "missing_ratio",
		"cs_coverage_mean", "cs_coverage_min", "cs_coverage_max", "row_non_null_mean",
		"first_valid_time", "last_valid_time", "time_coverage_ratio",
		"inferred_frequency", "median_update_interval",
		"change_rate_1", "change_rate_5", "change_rate_22", "change_rate_66", "change_rate_252",
		"zero_ratio", "positive_ratio", "negative_ratio",
		"p1", "p5", "p25", "p50", "p75", "p95", "p99", "warnings",
	}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, col := range res.Columns {
		rec := []string{
			col.Column, col.Kind, strconv.Itoa(col.ValidRows), strconv.Itoa(col.MissingRows), strconv.Itoa(col.NonFiniteRows), fmtCSVFloat(col.MissingRatio),
			fmtCSVFloat(col.CSCoverageMean), fmtCSVFloat(col.CSCoverageMin), fmtCSVFloat(col.CSCoverageMax), fmtCSVFloat(col.RowNonNullMean),
			col.FirstValidTime, col.LastValidTime, fmtCSVFloat(col.TimeCoverageRatio),
			col.InferredFrequency, fmtCSVFloatPtr(col.MedianUpdateInterval),
			fmtCSVFloatPtr(col.UpdateChangeRates["1"]), fmtCSVFloatPtr(col.UpdateChangeRates["5"]),
			fmtCSVFloatPtr(col.UpdateChangeRates["22"]), fmtCSVFloatPtr(col.UpdateChangeRates["66"]), fmtCSVFloatPtr(col.UpdateChangeRates["252"]),
			fmtCSVFloatPtr(col.ZeroRatio), fmtCSVFloatPtr(col.PositiveRatio), fmtCSVFloatPtr(col.NegativeRatio),
			fmtCSVFloatPtr(col.P1), fmtCSVFloatPtr(col.P5), fmtCSVFloatPtr(col.P25), fmtCSVFloatPtr(col.P50),
			fmtCSVFloatPtr(col.P75), fmtCSVFloatPtr(col.P95), fmtCSVFloatPtr(col.P99),
			strings.Join(col.Warnings, "；"),
		}
		if err := w.Write(rec); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

func writeInspectMarkdown(res InspectResult, out io.Writer) error {
	if _, err := fmt.Fprintf(out, "# 数据体检报告（6 Tips）\n\n"); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "- **输入**：`%s`（读取 %d 个文件，共 %d 行）\n", res.Input, res.FilesRead, res.TotalRows); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "- **范围**：%s → %s（%d 期 × %d 标的 / %d 条序列", res.StartTime, res.EndTime, res.Periods, res.Subjects, res.Series); err != nil {
		return err
	}
	if res.Frequency != "" {
		if _, err := fmt.Fprintf(out, " · 频率 %s", res.Frequency); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintln(out, "）"); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "\n## 字段覆盖率与更新频率"); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "| 字段 | 类型 | 全池截面覆盖（均/最小/最大） | 行内非空 | 时间覆盖 | 推断频率 | 变动率 N=1/5/22/66/252 | 零值 / 正 / 负 |"); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- | --- | --- |"); err != nil {
		return err
	}
	hasNumeric := false
	for _, col := range res.Columns {
		if col.Kind == "numeric" {
			hasNumeric = true
		}
		ratesText := fmt.Sprintf("%s / %s / %s / %s / %s",
			fmtPctPtr(col.UpdateChangeRates["1"]), fmtPctPtr(col.UpdateChangeRates["5"]),
			fmtPctPtr(col.UpdateChangeRates["22"]), fmtPctPtr(col.UpdateChangeRates["66"]), fmtPctPtr(col.UpdateChangeRates["252"]))
		signText := "—"
		if col.Kind == "numeric" {
			signText = fmt.Sprintf("%s / %s / %s", fmtPctPtr(col.ZeroRatio), fmtPctPtr(col.PositiveRatio), fmtPctPtr(col.NegativeRatio))
		} else if col.Kind == "string" {
			signText = fmt.Sprintf("基数 %d", col.DistinctStrings)
		}
		if _, err := fmt.Fprintf(out, "| `%s` | %s | %.1f%% / %.1f%% / %.1f%% | %.1f%% | %.1f%% (%d/%d) | %s | %s | %s |\n",
			col.Column, col.Kind,
			col.CSCoverageMean*100, col.CSCoverageMin*100, col.CSCoverageMax*100,
			col.RowNonNullMean*100,
			col.TimeCoverageRatio*100, col.ValidPeriods, col.TotalPeriods,
			frequencyLabelZH(col.InferredFrequency), ratesText, signText); err != nil {
			return err
		}
	}

	if hasNumeric {
		if _, err := fmt.Fprintln(out, "\n## 数值分位数分布"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| 字段 | p1 | p5 | p25 | p50 | p75 | p95 | p99 | 均值 / 标准差 |"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- | --- | --- | --- |"); err != nil {
			return err
		}
		for _, col := range res.Columns {
			if col.Kind != "numeric" {
				continue
			}
			if _, err := fmt.Fprintf(out, "| `%s` | %s | %s | %s | %s | %s | %s | %s | %s / %s |\n",
				col.Column,
				fmtNumPtr(col.P1), fmtNumPtr(col.P5), fmtNumPtr(col.P25), fmtNumPtr(col.P50),
				fmtNumPtr(col.P75), fmtNumPtr(col.P95), fmtNumPtr(col.P99),
				fmtNumPtr(col.Mean), fmtNumPtr(col.Std)); err != nil {
				return err
			}
		}
	}

	hasWarnings := false
	for _, col := range res.Columns {
		if len(col.Warnings) > 0 {
			if !hasWarnings {
				if _, err := fmt.Fprintln(out, "\n## 诊断提醒"); err != nil {
					return err
				}
				hasWarnings = true
			}
			for _, w := range col.Warnings {
				if _, err := fmt.Fprintf(out, "- `%s`：%s\n", col.Column, w); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func fmtPctPtr(p *float64) string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", *p*100)
}

func fmtNumPtr(p *float64) string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return "—"
	}
	return fmt.Sprintf("%.4g", *p)
}

func fmtCSVFloat(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return ""
	}
	return strconv.FormatFloat(v, 'g', 10, 64)
}

func fmtCSVFloatPtr(p *float64) string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return ""
	}
	return strconv.FormatFloat(*p, 'g', 10, 64)
}
