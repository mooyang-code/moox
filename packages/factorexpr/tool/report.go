package tool

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/perfmetrics"
)

const (
	minCrossSectionForIC = 3
	defaultQuantiles     = 5
)

// ReportOptions 是离线单因子与批量多因子信号评估报告（factor local report）的参数。
type ReportOptions struct {
	Library      string
	FactorIDs    []string // 为空时评估因子库内全部因子
	Input        string
	DatasetID    string
	Bar          string
	Freq         string
	From         string
	To           string
	Horizons     []int // 默认 [1, 5, 20]
	DecayLags    []int // 默认 [1, 2, 3, 5, 10]
	Quantiles    int   // 默认 5（2～20）
	PriceCol     string
	AdjCol       string
	GroupCol     string
	SeriesTag    string
	Params       []string
	Workers      int
	ObservedGrid bool
	NoFillGaps   bool
	Format       string
	Output       string
}

// ICStats 是一组截面 IC / RankIC 时间序列的统计摘要。
// 当 horizon > 1 时，ICTStat 与 RankICTStat 使用 Newey-West HAC 标准误（滞后 lag = h - 1）修正重叠前瞻收益的自相关，
// 避免多期重叠导致 t-stat 虚高；ICIR / RankICIR 为全期重叠样本上的 mean / std。
type ICStats struct {
	Periods       int      `json:"periods"`
	NWLag         int      `json:"nw_lag,omitempty"`
	ICMean        *float64 `json:"ic_mean,omitempty"`
	ICStd         *float64 `json:"ic_std,omitempty"`
	ICIR          *float64 `json:"icir,omitempty"`
	ICWinRate     *float64 `json:"ic_win_rate,omitempty"`
	ICTStat       *float64 `json:"ic_t_stat,omitempty"`
	RankICMean    *float64 `json:"rank_ic_mean,omitempty"`
	RankICStd     *float64 `json:"rank_ic_std,omitempty"`
	RankICIR      *float64 `json:"rank_icir,omitempty"`
	RankICWinRate *float64 `json:"rank_ic_win_rate,omitempty"`
	RankICTStat   *float64 `json:"rank_ic_t_stat,omitempty"`
}

// QuantileBucketStats 是单个分位组的非重叠持仓绩效摘要（1=最低分位组，Q=最高分位组）。
type QuantileBucketStats struct {
	Group            int      `json:"group"`
	Periods          int      `json:"periods"`
	AvgCount         float64  `json:"avg_count"`
	MeanReturn       *float64 `json:"mean_return,omitempty"`
	TotalReturn      float64  `json:"total_return"`
	AnnualizedReturn *float64 `json:"annualized_return,omitempty"`
	Sharpe           *float64 `json:"sharpe,omitempty"`
	Bankrupt         bool     `json:"bankrupt,omitempty"`
}

// LongShortStats 是最高分位做多（+0.5）与最低分位做空（-0.5）构成的 1x 总敞口等权多空组合摘要。
// 权益一旦 <= 0（模拟爆仓）即冻结后续收益与换手统计并省略年化与夏普，与 packages/perfmetrics 口径一致。
type LongShortStats struct {
	Periods          int      `json:"periods"`
	ElapsedPeriods   int      `json:"elapsed_periods"`
	SkippedPeriods   int      `json:"skipped_periods,omitempty"`
	DroppedObsRatio  float64  `json:"dropped_obs_ratio,omitempty"`
	MeanReturn       *float64 `json:"mean_return,omitempty"`
	TotalReturn      float64  `json:"total_return"`
	AnnualizedReturn *float64 `json:"annualized_return,omitempty"`
	Sharpe           *float64 `json:"sharpe,omitempty"`
	MaxDrawdown      float64  `json:"max_drawdown"`
	AvgTurnover      *float64 `json:"avg_turnover,omitempty"`
	GrossMarginBps   *float64 `json:"gross_margin_bps,omitempty"`
	Bankrupt         bool     `json:"bankrupt,omitempty"`
}

// GroupICBreakdown 是单个行业/分组内的 IC 摘要（默认输出首个前瞻期）。
type GroupICBreakdown struct {
	Group       string   `json:"group"`
	Periods     int      `json:"periods"`
	AvgSubjects float64  `json:"avg_subjects"`
	ICMean      *float64 `json:"ic_mean,omitempty"`
	RankICMean  *float64 `json:"rank_ic_mean,omitempty"`
	RankICIR    *float64 `json:"rank_icir,omitempty"`
}

// HorizonReport 是单个前瞻期（horizon）的 IC、分层单调性、多空绩效与可选分组中性化评估结果。
type HorizonReport struct {
	Horizon        int                   `json:"horizon"`
	IC             ICStats               `json:"ic"`
	GroupNeutralIC *ICStats              `json:"group_neutral_ic,omitempty"`
	Quantiles      []QuantileBucketStats `json:"quantiles,omitempty"`
	Monotonicity   *float64              `json:"monotonicity,omitempty"`
	LongShort      *LongShortStats       `json:"long_short,omitempty"`
	GroupBreakdown []GroupICBreakdown    `json:"group_breakdown,omitempty"`
}

// DecayPoint 描述滞后 k 期的信号自相关与单期增量前瞻 RankIC（r_{t+k-1 -> t+k}）衰减情况。
type DecayPoint struct {
	Lag             int      `json:"lag"`
	SignalAutocorr  *float64 `json:"signal_autocorr,omitempty"`
	AutocorrPeriods int      `json:"autocorr_periods"`
	StepRankIC      *float64 `json:"step_rank_ic,omitempty"`
	StepICPeriods   int      `json:"step_ic_periods"`
}

// FactorReport 是单个因子输出列的完整离线信号报告。
type FactorReport struct {
	FactorID      string          `json:"factor_id"`
	OutputName    string          `json:"output_name"`
	ValidSignals  int             `json:"valid_signals"`
	TotalRealRows int             `json:"total_real_rows"`
	CoverageRatio float64         `json:"coverage_ratio"`
	Horizons      []HorizonReport `json:"horizons"`
	Decay         []DecayPoint    `json:"decay,omitempty"`
}

// ReportResult 是 factor local report 的顶层结构。
type ReportResult struct {
	Input             string         `json:"input"`
	Library           string         `json:"library"`
	Freq              string         `json:"freq"`
	ObservedGrid      bool           `json:"observed_grid"`
	FillGaps          bool           `json:"fill_gaps"`
	PriceCol          string         `json:"price_col"`
	AdjCol            string         `json:"adj_col,omitempty"`
	GroupCol          string         `json:"group_col,omitempty"`
	SeriesTags        []string       `json:"series_tags,omitempty"`
	QuantileSeriesTag string         `json:"quantile_series_tag,omitempty"`
	FilesRead         int            `json:"files_read"`
	Periods           int            `json:"periods"`
	Series            int            `json:"series"`
	StartTime         string         `json:"start_time,omitempty"`
	EndTime           string         `json:"end_time,omitempty"`
	PeriodsPerYear    float64        `json:"periods_per_year"`
	Quantiles         int            `json:"quantiles"`
	Warnings          []string       `json:"warnings,omitempty"`
	Factors           []FactorReport `json:"factors"`
}

// ParsePositiveIntList 解析逗号分隔的正整数列表（去重保序），供 factorexpr CLI 与 moox-cli 共用。
func ParsePositiveIntList(raw, flagName string) ([]int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	seen := make(map[int]bool)
	var out []int
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		v, err := strconv.Atoi(part)
		if err != nil || v < 1 {
			return nil, fmt.Errorf("%s 必须为逗号分隔的正整数，得到 %q", flagName, raw)
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out, nil
}

// RunReportArgs 解析命令行参数并执行离线因子信号报告。
func RunReportArgs(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	library := fs.String("library", "", "YAML 因子库文件（必填）")
	input := fs.String("input", "", "K 线 CSV / .csv.gz / .parquet 文件、归档分区目录或研究快照目录（必填）")
	datasetID := fs.String("dataset-id", "", "研究快照数据集 ID（--input 为多数据集快照目录时必填）")
	bar := fs.String("bar", "", "研究快照频率（--input 为多频率快照目录时必填，可替代 --freq）")
	freq := fs.String("freq", "", "源数据频率（1m～1d 规范周期，支持日内偏移；非快照输入必填）")
	from := fs.String("from", "", "起始输入数据时间（含，RFC3339 或 UTC 日期；按原始行过滤，需自行预留回看期）")
	to := fs.String("to", "", "结束输入数据时间（不含，RFC3339 或 UTC 日期）")
	horizonsText := fs.String("horizons", "1,5,20", "前瞻期数列表（逗号分隔正整数，默认 1,5,20）")
	decayText := fs.String("decay-lags", "1,2,3,5,10", "自相关与衰减滞后期列表（默认 1,2,3,5,10）")
	quantiles := fs.Int("quantiles", defaultQuantiles, "分层组数（2～20，默认 5）")
	priceCol := fs.String("price-col", "close", "用于计算前瞻收益的价格列名（默认 close）")
	adjCol := fs.String("adj-col", "", "股票后复权因子列名（如 adj_factor；留空按未复权价格算前瞻收益）")
	groupCol := fs.String("group-col", "", "行业/板块分组列名（如 sw_l1；传入后额外输出分组中性化与分行业 IC）")
	seriesTag := fs.String("series-tag", "", "仅评估指定 series_tag（可选）")
	workers := fs.Int("workers", 4, "本地并行度")
	observedGrid := fs.Bool("observed-grid", false, "按输入数据实际交易时刻建网格（适用于含休市跳空的股票序列）")
	fillGaps := fs.Bool("fill-gaps", true, "按生产 seriesstore 规则填充单标的内部缺期并支持 is_filled（默认开启）")
	noFillGaps := fs.Bool("no-fill-gaps", false, "关闭缺期填充，保留旧的回看窗口空洞屏蔽模式")
	format := fs.String("format", "markdown", "输出格式：markdown | json | csv")
	output := fs.String("output", "", "输出文件路径（留空打印到标准输出）")
	var ids, params listFlag
	fs.Var(&ids, "factor-id", "要评估的因子 ID（可重复或逗号分隔；省略时评估因子库内全部因子）")
	fs.Var(&params, "param", "参数取值 因子ID.参数名=值（可重复或逗号分隔）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	fillGapsSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "fill-gaps" {
			fillGapsSet = true
		}
	})
	if fillGapsSet && *fillGaps && *noFillGaps {
		return errors.New("--fill-gaps 与 --no-fill-gaps 不能同时冲突指定")
	}
	if *quantiles < 2 || *quantiles > 20 {
		return fmt.Errorf("--quantiles 必须在 2～20 之间，得到 %d", *quantiles)
	}
	horizons, err := ParsePositiveIntList(*horizonsText, "--horizons")
	if err != nil {
		return err
	}
	decayLags, err := ParsePositiveIntList(*decayText, "--decay-lags")
	if err != nil {
		return err
	}
	return RunReport(ReportOptions{
		Library:      *library,
		FactorIDs:    ids,
		Input:        *input,
		DatasetID:    *datasetID,
		Bar:          *bar,
		Freq:         *freq,
		From:         *from,
		To:           *to,
		Horizons:     horizons,
		DecayLags:    decayLags,
		Quantiles:    *quantiles,
		PriceCol:     *priceCol,
		AdjCol:       *adjCol,
		GroupCol:     *groupCol,
		SeriesTag:    *seriesTag,
		Params:       params,
		Workers:      *workers,
		ObservedGrid: *observedGrid,
		NoFillGaps:   *noFillGaps || !*fillGaps,
		Format:       *format,
		Output:       *output,
	}, out)
}

// RunReport 执行单因子或批量多因子离线信号评估，共用 factorexpr.Program 公共子表达式消除与多核并行执行。
func RunReport(opts ReportOptions, out io.Writer) error {
	// 先校验输出格式，避免大批量计算结束后才因 --format 拼写错误失败。
	format, err := normalizeReportFormat(opts.Format)
	if err != nil {
		return err
	}
	res, err := ComputeReport(opts)
	if err != nil {
		return err
	}
	return writeReportOutput(res, format, opts.Output, out)
}

// ComputeReport 计算完整的离线因子信号评估报告（供 CLI、单测与后续 PR 2b 压测复用）。
func ComputeReport(opts ReportOptions) (ReportResult, error) {
	if isSnapshotDir(opts.Input) {
		return computeReportOnSnapshotDir(opts)
	}
	if strings.TrimSpace(opts.DatasetID) != "" || strings.TrimSpace(opts.Bar) != "" {
		return ReportResult{}, errors.New("--dataset-id 与 --bar 仅在 --input 为研究快照目录时有效")
	}
	if strings.TrimSpace(opts.Library) == "" || strings.TrimSpace(opts.Input) == "" || strings.TrimSpace(opts.Freq) == "" {
		return ReportResult{}, errors.New("--library、--input、--freq 必填")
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
		priceCol = "close"
	}
	adjCol := strings.TrimSpace(opts.AdjCol)
	groupCol := strings.TrimSpace(opts.GroupCol)
	seriesTagFilter := strings.TrimSpace(opts.SeriesTag)

	bar, err := parseEvalFrequency(opts.Freq)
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

	var inputs []factorexpr.ProgramInput
	lookbacks := make(map[string]int, len(entries))
	factors := make(map[string]*factorexpr.Factor, len(entries))
	for _, entry := range entries {
		factor, err := factorexpr.Compile(entry.Spec)
		if err != nil {
			return ReportResult{}, fmt.Errorf("编译 %s：%w", entry.FactorID, err)
		}
		inputs = append(inputs, programInputForFactor(entry.FactorID, factor))
		lookbacks[entry.FactorID] = factor.Lookback
		factors[entry.FactorID] = factor
	}
	paramValues, err := parseParamFlags(opts.Params, factors)
	if err != nil {
		return ReportResult{}, err
	}
	program, err := factorexpr.NewProgram(inputs)
	if err != nil {
		return ReportResult{}, err
	}

	// 汇总读取列：因子输入列 + 价格列 + 可选复权列 + FillPrevClose 所需的 close。
	numCols := append([]string(nil), program.Columns...)
	numCols = append(numCols, priceCol)
	if adjCol != "" {
		numCols = append(numCols, adjCol)
	}
	if !opts.NoFillGaps {
		numCols = append(numCols, "close")
	}
	var strCols []string
	if groupCol != "" {
		strCols = append(strCols, groupCol)
	}

	loaded, err := readBarsInput(opts.Input, readBarsOptions{
		numericColumns: numCols,
		stringColumns:  strCols,
		filter:         filter,
	})
	if err != nil {
		return ReportResult{}, err
	}
	if seriesTagFilter != "" {
		filtered := loaded.rows[:0]
		for _, row := range loaded.rows {
			if row.key.Tag == seriesTagFilter {
				filtered = append(filtered, row)
			}
		}
		loaded.rows = filtered
	}
	if len(loaded.rows) == 0 {
		return ReportResult{}, errors.New("输入没有数据行")
	}
	for _, need := range program.Columns {
		if need == FilledColumn {
			continue
		}
		if !loaded.columns[need] {
			return ReportResult{}, fmt.Errorf("输入数据缺少因子需要的列 %s", need)
		}
	}
	if !loaded.columns[priceCol] {
		return ReportResult{}, fmt.Errorf("输入数据缺少价格列 %s", priceCol)
	}
	if adjCol != "" && !loaded.columns[adjCol] {
		return ReportResult{}, fmt.Errorf("输入数据缺少复权因子列 %s", adjCol)
	}
	if groupCol != "" && !loaded.columns[groupCol] {
		return ReportResult{}, fmt.Errorf("输入数据缺少分组列 %s", groupCol)
	}

	var times []time.Time
	if opts.ObservedGrid {
		times = observedBarTimes(loaded.rows)
	} else {
		times, err = barGrid(loaded.rows, bar)
		if err != nil {
			return ReportResult{}, err
		}
	}

	fillGaps := !opts.NoFillGaps
	pad := program.Lookback - 1
	built, err := buildPanelFromBars(&loaded, times, program.Columns, pad, fillGaps)
	if err != nil {
		return ReportResult{}, err
	}
	panel := built.panel
	realPresent := built.realPresent
	numSeries := len(panel.Series())
	numTimes := len(times)
	if err := checkEvenGridHolidayGuard(opts.ObservedGrid, fillGaps, numSeries, numTimes, built.emptyGridPeriods); err != nil {
		return ReportResult{}, err
	}

	var warnings []string
	if !opts.ObservedGrid && built.emptyGridPeriods > 0 {
		warnings = append(warnings, fmt.Sprintf("等距网格上有 %d/%d 个时刻全市场无真实行（若为含休市/午休的股票数据，请加 --observed-grid）", built.emptyGridPeriods, numTimes))
	}

	// 构建真实观测点上的复权后价格矩阵（numSeries × numTimes）和分组矩阵。
	position := make(map[int64]int, numTimes)
	for i, at := range times {
		position[at.UnixNano()] = i
	}
	effPrice := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		effPrice[s] = make([]float64, numTimes)
		for t := 0; t < numTimes; t++ {
			effPrice[s][t] = math.NaN()
		}
	}
	var groupGrid [][]string
	if groupCol != "" {
		groupGrid = make([][]string, numSeries)
		for s := 0; s < numSeries; s++ {
			groupGrid[s] = make([]string, numTimes)
		}
	}
	totalRealRows := 0
	for _, row := range loaded.rows {
		s, ok := panel.SeriesIndex(row.key)
		if !ok {
			continue
		}
		ti, ok := position[row.time.UnixNano()]
		if !ok {
			continue
		}
		totalRealRows++
		px := loaded.numVal(row, priceCol)
		if !math.IsNaN(px) && !math.IsInf(px, 0) && px > 0 {
			if adjCol != "" {
				adj := loaded.numVal(row, adjCol)
				if !math.IsNaN(adj) && !math.IsInf(adj, 0) && adj > 0 {
					effPrice[s][ti] = px * adj
				}
			} else {
				effPrice[s][ti] = px
			}
		}
		if groupCol != "" {
			groupGrid[s][ti] = loaded.strVal(row, groupCol)
		}
	}

	params := make(map[string][]float64)
	for factorID, given := range paramValues {
		for name, value := range given {
			vector := make([]float64, numSeries)
			for i := range vector {
				vector[i] = value
			}
			params[factorexpr.ParamSlot(factorID, name)] = vector
		}
	}
	execRes, err := exec.Run(context.Background(), program, panel, exec.Options{
		Start:       pad,
		End:         pad + numTimes - 1,
		Workers:     opts.Workers,
		Params:      params,
		PresentOnly: presentOnlyUniverses(inputs),
	})
	if err != nil {
		return ReportResult{}, err
	}
	var masked map[string]map[exec.SeriesKey]map[int]bool
	if !fillGaps {
		masked = gapMask(panel, lookbacks, pad, numTimes)
	}

	// 按 series_tag 将序列索引分组，截面计算严格在相同 series_tag 内进行；多 tag 时同日按 tag 等权归并，避免虚增期数与 t-stat。
	tagNames, tagBuckets := groupSeriesByTag(execRes.Series)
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

	periodsPerYear := estimatePeriodsPerYear(bar, opts.ObservedGrid)

	// 预计算所需前瞻收益矩阵（含 horizons 与 1 期单步收益用于衰减分析）。
	fwdReturns := make(map[int][][]float64, len(opts.Horizons)+1)
	needHorizons := append([]int{1}, opts.Horizons...)
	for _, h := range needHorizons {
		if _, exists := fwdReturns[h]; exists {
			continue
		}
		fwdReturns[h] = buildForwardReturns(effPrice, realPresent, h)
	}

	reports := make([]FactorReport, len(execRes.Columns))
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(1, opts.Workers))
	for colIdx := range execRes.Columns {
		wg.Add(1)
		sem <- struct{}{}
		go func(c int) {
			defer wg.Done()
			defer func() { <-sem }()
			colMeta := execRes.Columns[c]
			sig := extractSignalGrid(execRes, c, pad, numTimes, realPresent, masked)
			reports[c] = evaluateSignal(signalEvalInput{
				factorID:        colMeta.FactorID,
				outputName:      colMeta.Name,
				signal:          sig,
				totalRealRows:   totalRealRows,
				tagBuckets:      tagBuckets,
				primaryTagIndex: primaryTagIdx,
				series:          execRes.Series,
				horizons:        opts.Horizons,
				decayLags:       opts.DecayLags,
				quantiles:       opts.Quantiles,
				fwdReturns:      fwdReturns,
				groupGrid:       groupGrid,
				periodsPerYear:  periodsPerYear,
			})
		}(colIdx)
	}
	wg.Wait()

	for _, f := range reports {
		for _, hr := range f.Horizons {
			if hr.LongShort != nil && hr.LongShort.DroppedObsRatio > 0.05 {
				warnings = append(warnings, fmt.Sprintf(
					"因子 %s（H=%d）分层后有 %.1f%% 观测因缺少 t+%d 前瞻收益被剔除（桶内按剩余有效标的重新等权，请留意残余偏差）",
					f.OutputName, hr.Horizon, hr.LongShort.DroppedObsRatio*100, hr.Horizon,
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
		Freq:              bar.String(),
		ObservedGrid:      opts.ObservedGrid,
		FillGaps:          fillGaps,
		PriceCol:          priceCol,
		AdjCol:            adjCol,
		GroupCol:          groupCol,
		SeriesTags:        reportTags,
		QuantileSeriesTag: quantileTag,
		FilesRead:         loaded.filesRead,
		Periods:           numTimes,
		Series:            numSeries,
		StartTime:         times[0].UTC().Format(time.RFC3339),
		EndTime:           times[len(times)-1].UTC().Format(time.RFC3339),
		PeriodsPerYear:    periodsPerYear,
		Quantiles:         opts.Quantiles,
		Warnings:          warnings,
		Factors:           reports,
	}, nil
}

func estimatePeriodsPerYear(bar frequency.Bar, observedGrid bool) float64 {
	dur := bar.Base.NominalDuration()
	if dur <= 0 {
		return 365
	}
	if observedGrid {
		if dur >= 24*time.Hour {
			return 244.0
		}
		// 股票日内默认按 A 股每日 4 交易小时折算（244 交易日/年）。
		barsPerDay := float64(4*time.Hour) / float64(dur)
		if barsPerDay < 1 {
			barsPerDay = 1
		}
		return 244.0 * barsPerDay
	}
	return 365.0 * (float64(24*time.Hour) / float64(dur))
}

func groupSeriesByTag(series []exec.SeriesKey) ([]string, [][]int) {
	byTag := make(map[string][]int)
	var tags []string
	for idx, key := range series {
		if _, ok := byTag[key.Tag]; !ok {
			tags = append(tags, key.Tag)
		}
		byTag[key.Tag] = append(byTag[key.Tag], idx)
	}
	sort.Strings(tags)
	out := make([][]int, 0, len(tags))
	for _, tag := range tags {
		out = append(out, byTag[tag])
	}
	return tags, out
}

func pickPrimaryTagBucket(tagBuckets [][]int) int {
	if len(tagBuckets) == 0 {
		return -1
	}
	best := 0
	for i := 1; i < len(tagBuckets); i++ {
		if len(tagBuckets[i]) > len(tagBuckets[best]) {
			best = i
		}
	}
	return best
}

func buildForwardReturns(effPrice [][]float64, realPresent [][]bool, h int) [][]float64 {
	numSeries := len(effPrice)
	if numSeries == 0 {
		return nil
	}
	numTimes := len(effPrice[0])
	out := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		row := make([]float64, numTimes)
		for t := 0; t < numTimes; t++ {
			row[t] = math.NaN()
			if t+h >= numTimes || !realPresent[s][t] || !realPresent[s][t+h] {
				continue
			}
			p0, p1 := effPrice[s][t], effPrice[s][t+h]
			if !math.IsNaN(p0) && !math.IsNaN(p1) && p0 > 0 && p1 > 0 {
				r := p1/p0 - 1
				if !math.IsNaN(r) && !math.IsInf(r, 0) {
					row[t] = r
				}
			}
		}
		out[s] = row
	}
	return out
}

func extractSignalGrid(
	res *exec.Result,
	colIdx, pad, numTimes int,
	realPresent [][]bool,
	masked map[string]map[exec.SeriesKey]map[int]bool,
) [][]float64 {
	numSeries := len(res.Series)
	factorID := res.Columns[colIdx].FactorID
	out := make([][]float64, numSeries)
	for s, key := range res.Series {
		row := make([]float64, numTimes)
		var maskMap map[int]bool
		if masked != nil {
			maskMap = masked[factorID][key]
		}
		for t := 0; t < numTimes; t++ {
			if !realPresent[s][t] || (maskMap != nil && maskMap[t]) {
				row[t] = math.NaN()
				continue
			}
			v := res.Value(colIdx, s, t+pad)
			if math.IsNaN(v) || math.IsInf(v, 0) {
				row[t] = math.NaN()
				continue
			}
			row[t] = v
		}
		out[s] = row
	}
	return out
}

type signalEvalInput struct {
	factorID        string
	outputName      string
	signal          [][]float64
	totalRealRows   int
	tagBuckets      [][]int
	primaryTagIndex int
	series          []exec.SeriesKey
	horizons        []int
	decayLags       []int
	quantiles       int
	fwdReturns      map[int][][]float64
	groupGrid       [][]string
	periodsPerYear  float64
}

func evaluateSignal(in signalEvalInput) FactorReport {
	numSeries := len(in.signal)
	numTimes := 0
	if numSeries > 0 {
		numTimes = len(in.signal[0])
	}
	validSignals := 0
	for s := 0; s < numSeries; s++ {
		for t := 0; t < numTimes; t++ {
			if !math.IsNaN(in.signal[s][t]) {
				validSignals++
			}
		}
	}

	var primaryBucket []int
	if in.primaryTagIndex >= 0 && in.primaryTagIndex < len(in.tagBuckets) {
		primaryBucket = in.tagBuckets[in.primaryTagIndex]
	} else if len(in.tagBuckets) > 0 {
		primaryBucket = in.tagBuckets[pickPrimaryTagBucket(in.tagBuckets)]
	}

	horizonReports := make([]HorizonReport, 0, len(in.horizons))
	for hi, h := range in.horizons {
		retGrid := in.fwdReturns[h]
		nwLag := max(0, h-1)
		ic := computeCrossSectionIC(in.signal, retGrid, in.tagBuckets, numTimes, nwLag)
		var groupNeutral *ICStats
		var breakdown []GroupICBreakdown
		if in.groupGrid != nil {
			gn := computeGroupNeutralIC(in.signal, retGrid, in.groupGrid, in.tagBuckets, numTimes, nwLag)
			groupNeutral = &gn
			if hi == 0 {
				breakdown = computeGroupBreakdown(in.signal, retGrid, in.groupGrid, in.tagBuckets, numTimes, nwLag)
			}
		}
		horizonAnnual := in.periodsPerYear / float64(h)
		buckets, mono, ls := computeQuantilesAndLongShort(in.signal, retGrid, primaryBucket, in.series, numTimes, h, in.quantiles, horizonAnnual)
		horizonReports = append(horizonReports, HorizonReport{
			Horizon:        h,
			IC:             ic,
			GroupNeutralIC: groupNeutral,
			Quantiles:      buckets,
			Monotonicity:   mono,
			LongShort:      ls,
			GroupBreakdown: breakdown,
		})
	}

	decay := computeSignalDecay(in.signal, in.fwdReturns[1], in.tagBuckets, numTimes, in.decayLags)
	return FactorReport{
		FactorID:      in.factorID,
		OutputName:    in.outputName,
		ValidSignals:  validSignals,
		TotalRealRows: in.totalRealRows,
		CoverageRatio: safeRatio(validSignals, in.totalRealRows),
		Horizons:      horizonReports,
		Decay:         decay,
	}
}

// averageRanks 计算带并列平均秩的排名（1-based，与 scipy.stats.rankdata(x, method='average') 完全一致）。
func averageRanks(vals []float64) []float64 {
	n := len(vals)
	if n == 0 {
		return nil
	}
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(i, j int) bool {
		return vals[idx[i]] < vals[idx[j]]
	})
	ranks := make([]float64, n)
	for i := 0; i < n; {
		j := i + 1
		for j < n && vals[idx[j]] == vals[idx[i]] {
			j++
		}
		avgRank := float64(i+j+1) / 2.0
		for k := i; k < j; k++ {
			ranks[idx[k]] = avgRank
		}
		i = j
	}
	return ranks
}

func spearmanCorrelation(x, y []float64) *float64 {
	if len(x) < minCrossSectionForIC || len(x) != len(y) {
		return nil
	}
	return perfmetrics.PearsonCorrelation(averageRanks(x), averageRanks(y))
}

type timedObs struct {
	t   int
	val float64
}

// summarizeICSeries 计算截面 IC/RankIC 的均值、样本标准差、ICIR、胜率以及 Newey-West HAC t-stat（滞后 nwLag = h - 1）。
// 当 nwLag == 0（H=1）时，Newey-West t-stat 与经典 mean / (std / sqrt(n)) 逐位一致；
// 当 nwLag > 0（H>1）时，按真实时间索引间距 t_i - t_j = k（1 <= k <= nwLag）以 Bartlett 核权重修正重叠前瞻收益的自相关。
func summarizeICSeries(ics, rankICs []timedObs, nwLag int) ICStats {
	out := ICStats{
		Periods: max(len(ics), len(rankICs)),
		NWLag:   nwLag,
	}
	fill := func(series []timedObs, meanDst, stdDst, irDst, winDst, tDst **float64) {
		n := len(series)
		if n == 0 {
			return
		}
		sum := 0.0
		wins := 0
		for _, obs := range series {
			sum += obs.val
			if obs.val > 0 {
				wins++
			}
		}
		mean := sum / float64(n)
		*meanDst = perfmetrics.FinitePtr(mean)
		*winDst = perfmetrics.FinitePtr(float64(wins) / float64(n))
		if n < 2 {
			return
		}
		diffs := make([]float64, n)
		varSum := 0.0
		for i, obs := range series {
			d := obs.val - mean
			diffs[i] = d
			varSum += float64(d * d)
		}
		g0 := varSum / float64(n-1)
		std := math.Sqrt(g0)
		*stdDst = perfmetrics.FinitePtr(std)
		if std <= perfmetrics.ZeroStdEps {
			return
		}
		*irDst = perfmetrics.FinitePtr(mean / std)

		longRunVar := g0
		if nwLag > 0 {
			maxLag := min(nwLag, n-1)
			for i := 1; i < n; i++ {
				ti := series[i].t
				di := diffs[i]
				for j := i - 1; j >= 0; j-- {
					lag := ti - series[j].t
					if lag <= 0 {
						continue
					}
					if lag > maxLag {
						break
					}
					w := 1.0 - float64(lag)/float64(maxLag+1)
					longRunVar += 2.0 * w * (di * diffs[j]) / float64(n-1)
				}
			}
		}
		if longRunVar > perfmetrics.ZeroStdEps*perfmetrics.ZeroStdEps {
			se := math.Sqrt(longRunVar / float64(n))
			if se > perfmetrics.ZeroStdEps {
				*tDst = perfmetrics.FinitePtr(mean / se)
			}
		}
	}
	fill(ics, &out.ICMean, &out.ICStd, &out.ICIR, &out.ICWinRate, &out.ICTStat)
	fill(rankICs, &out.RankICMean, &out.RankICStd, &out.RankICIR, &out.RankICWinRate, &out.RankICTStat)
	return out
}

func computeCrossSectionIC(signal, retGrid [][]float64, tagBuckets [][]int, numTimes, nwLag int) ICStats {
	var ics, rankICs []timedObs
	var xs, ys []float64
	for t := 0; t < numTimes; t++ {
		icSum, icCnt := 0.0, 0
		ricSum, ricCnt := 0.0, 0
		for _, bucket := range tagBuckets {
			xs = xs[:0]
			ys = ys[:0]
			for _, s := range bucket {
				fv, rv := signal[s][t], retGrid[s][t]
				if math.IsNaN(fv) || math.IsNaN(rv) {
					continue
				}
				xs = append(xs, fv)
				ys = append(ys, rv)
			}
			if len(xs) < minCrossSectionForIC {
				continue
			}
			if ic := perfmetrics.PearsonCorrelation(xs, ys); ic != nil {
				icSum += *ic
				icCnt++
			}
			if ric := spearmanCorrelation(xs, ys); ric != nil {
				ricSum += *ric
				ricCnt++
			}
		}
		if icCnt > 0 {
			ics = append(ics, timedObs{t: t, val: icSum / float64(icCnt)})
		}
		if ricCnt > 0 {
			rankICs = append(rankICs, timedObs{t: t, val: ricSum / float64(ricCnt)})
		}
	}
	return summarizeICSeries(ics, rankICs, nwLag)
}

// computeGroupNeutralIC 严格按 t 时刻已知信号计算组内均值并去均值（真正等价于 gs_demean(signal, group)，无未来停牌前视偏差），
// 再在有效前瞻收益标的（要求组内 t 时刻至少 2 个有效信号标的）上计算截面 IC 与 RankIC。
func computeGroupNeutralIC(signal, retGrid [][]float64, groupGrid [][]string, tagBuckets [][]int, numTimes, nwLag int) ICStats {
	var ics, rankICs []timedObs
	type item struct {
		f, r float64
		g    string
	}
	var items []item
	var xs, ys []float64
	for t := 0; t < numTimes; t++ {
		icSum, icCnt := 0.0, 0
		ricSum, ricCnt := 0.0, 0
		for _, bucket := range tagBuckets {
			items = items[:0]
			groupSum := make(map[string]float64)
			groupCnt := make(map[string]int)
			// 先仅依据 t 时刻已知的信号与分组算组均值，不偷看 t+h 的收益是否缺失。
			for _, s := range bucket {
				fv := signal[s][t]
				g := groupGrid[s][t]
				if math.IsNaN(fv) || g == "" {
					continue
				}
				groupSum[g] += fv
				groupCnt[g]++
				if rv := retGrid[s][t]; !math.IsNaN(rv) {
					items = append(items, item{f: fv, r: rv, g: g})
				}
			}
			xs = xs[:0]
			ys = ys[:0]
			for _, it := range items {
				if groupCnt[it.g] < 2 {
					continue
				}
				xs = append(xs, it.f-groupSum[it.g]/float64(groupCnt[it.g]))
				ys = append(ys, it.r)
			}
			if len(xs) < minCrossSectionForIC {
				continue
			}
			if ic := perfmetrics.PearsonCorrelation(xs, ys); ic != nil {
				icSum += *ic
				icCnt++
			}
			if ric := spearmanCorrelation(xs, ys); ric != nil {
				ricSum += *ric
				ricCnt++
			}
		}
		if icCnt > 0 {
			ics = append(ics, timedObs{t: t, val: icSum / float64(icCnt)})
		}
		if ricCnt > 0 {
			rankICs = append(rankICs, timedObs{t: t, val: ricSum / float64(ricCnt)})
		}
	}
	return summarizeICSeries(ics, rankICs, nwLag)
}

func computeGroupBreakdown(signal, retGrid [][]float64, groupGrid [][]string, tagBuckets [][]int, numTimes, nwLag int) []GroupICBreakdown {
	type groupAcc struct {
		ics       []timedObs
		rankICs   []timedObs
		subjTotal float64
		periods   int
	}
	byGroup := make(map[string]*groupAcc)
	for t := 0; t < numTimes; t++ {
		type dayGroup struct {
			icSum, ricSum, subjSum float64
			icCnt, ricCnt, tagCnt  int
		}
		dayMap := make(map[string]*dayGroup)
		for _, bucket := range tagBuckets {
			perG := make(map[string][][2]float64)
			for _, s := range bucket {
				fv, rv := signal[s][t], retGrid[s][t]
				g := groupGrid[s][t]
				if math.IsNaN(fv) || math.IsNaN(rv) || g == "" {
					continue
				}
				perG[g] = append(perG[g], [2]float64{fv, rv})
			}
			for g, pairs := range perG {
				if len(pairs) < minCrossSectionForIC {
					continue
				}
				xs := make([]float64, len(pairs))
				ys := make([]float64, len(pairs))
				for i, p := range pairs {
					xs[i], ys[i] = p[0], p[1]
				}
				ic := perfmetrics.PearsonCorrelation(xs, ys)
				ric := spearmanCorrelation(xs, ys)
				if ic == nil && ric == nil {
					continue
				}
				dg := dayMap[g]
				if dg == nil {
					dg = &dayGroup{}
					dayMap[g] = dg
				}
				dg.tagCnt++
				dg.subjSum += float64(len(pairs))
				if ic != nil {
					dg.icSum += *ic
					dg.icCnt++
				}
				if ric != nil {
					dg.ricSum += *ric
					dg.ricCnt++
				}
			}
		}
		for g, dg := range dayMap {
			acc := byGroup[g]
			if acc == nil {
				acc = &groupAcc{}
				byGroup[g] = acc
			}
			acc.periods++
			acc.subjTotal += dg.subjSum / float64(dg.tagCnt)
			if dg.icCnt > 0 {
				acc.ics = append(acc.ics, timedObs{t: t, val: dg.icSum / float64(dg.icCnt)})
			}
			if dg.ricCnt > 0 {
				acc.rankICs = append(acc.rankICs, timedObs{t: t, val: dg.ricSum / float64(dg.ricCnt)})
			}
		}
	}
	groups := make([]string, 0, len(byGroup))
	for g := range byGroup {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	out := make([]GroupICBreakdown, 0, len(groups))
	for _, g := range groups {
		acc := byGroup[g]
		st := summarizeICSeries(acc.ics, acc.rankICs, nwLag)
		out = append(out, GroupICBreakdown{
			Group:       g,
			Periods:     acc.periods,
			AvgSubjects: acc.subjTotal / float64(acc.periods),
			ICMean:      st.ICMean,
			RankICMean:  st.RankICMean,
			RankICIR:    st.RankICIR,
		})
	}
	return out
}

// computeQuantilesAndLongShort 按非重叠前瞻期步长（t = startT, startT+h, ...）构建 Q 分位等权组与 1x 总敞口多空组合（+0.5 最高组、-0.5 最低组）：
// 1. 严格按 t 时刻已知有效信号分桶（不偷看 t+h 收益是否缺失，无前视选股偏差），再对桶内具备 t+h 收益的标的求等权均值；
// 2. 起止换仓区间内被跳过的换仓步按空仓 0 收益计入时间跨度，避免跳过空期虚增年化收益与夏普；
// 3. 多空或分位桶权益一旦 <= 0（爆仓）即冻结后续收益与换手统计并省略年化与夏普；
// 4. 换手按固定序列下标有序累加，消除 map 遍历带来的浮点末位抖动。
func computeQuantilesAndLongShort(
	signal, retGrid [][]float64,
	primaryBucket []int,
	series []exec.SeriesKey,
	numTimes, h, q int,
	periodsPerYear float64,
) ([]QuantileBucketStats, *float64, *LongShortStats) {
	buckets, mono, ls, _ := computeQuantilesAndLongShortWithReturns(signal, retGrid, primaryBucket, series, numTimes, h, q, periodsPerYear)
	return buckets, mono, ls
}

func computeQuantilesAndLongShortWithReturns(
	signal, retGrid [][]float64,
	primaryBucket []int,
	series []exec.SeriesKey,
	numTimes, h, q int,
	periodsPerYear float64,
) ([]QuantileBucketStats, *float64, *LongShortStats, []float64) {
	if numTimes == 0 || q < 2 || len(primaryBucket) < q {
		return nil, nil, nil, nil
	}

	type obs struct {
		seriesIdx int
		subject   string
		sig       float64
		ret       float64
	}
	type stepOutcome struct {
		stepT          int
		valid          bool
		groupMean      []float64
		groupCount     []int
		longShortW     []float64 // 按 primaryBucket 下标存放目标权重，确定性累加
		totalAssigned  int
		missingReturns int
	}

	// 找到第一个满足 t 时刻至少有 q 个有效且非常值信号且所有桶至少有 1 个有效前瞻收益的换仓起点。
	evalStep := func(t int) stepOutcome {
		items := make([]obs, 0, len(primaryBucket))
		minV, maxV := math.Inf(1), math.Inf(-1)
		for _, s := range primaryBucket {
			fv := signal[s][t]
			if math.IsNaN(fv) {
				continue
			}
			items = append(items, obs{seriesIdx: s, subject: series[s].Subject, sig: fv, ret: retGrid[s][t]})
			if fv < minV {
				minV = fv
			}
			if fv > maxV {
				maxV = fv
			}
		}
		if len(items) < q || maxV <= minV {
			return stepOutcome{stepT: t}
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].sig != items[j].sig {
				return items[i].sig < items[j].sig
			}
			return items[i].subject < items[j].subject
		})
		n := len(items)
		groupMean := make([]float64, q)
		groupCount := make([]int, q)
		weights := make([]float64, len(series))
		missingRet := 0
		for g := 0; g < q; g++ {
			lo := g * n / q
			hi := (g + 1) * n / q
			retSum, retCnt := 0.0, 0
			for i := lo; i < hi; i++ {
				if !math.IsNaN(items[i].ret) {
					retSum += items[i].ret
					retCnt++
				} else {
					missingRet++
				}
			}
			if retCnt == 0 {
				return stepOutcome{stepT: t}
			}
			groupMean[g] = retSum / float64(retCnt)
			groupCount[g] = retCnt
			if g == q-1 {
				w := 0.5 / float64(retCnt)
				for i := lo; i < hi; i++ {
					if !math.IsNaN(items[i].ret) {
						weights[items[i].seriesIdx] = w
					}
				}
			} else if g == 0 {
				w := -0.5 / float64(retCnt)
				for i := lo; i < hi; i++ {
					if !math.IsNaN(items[i].ret) {
						weights[items[i].seriesIdx] = w
					}
				}
			}
		}
		return stepOutcome{
			stepT:          t,
			valid:          true,
			groupMean:      groupMean,
			groupCount:     groupCount,
			longShortW:     weights,
			totalAssigned:  n,
			missingReturns: missingRet,
		}
	}

	startT := -1
	var firstOutcome stepOutcome
	for t := 0; t < numTimes; t++ {
		o := evalStep(t)
		if o.valid {
			startT = t
			firstOutcome = o
			break
		}
	}
	if startT < 0 {
		return nil, nil, nil, nil
	}

	steps := []stepOutcome{firstOutcome}
	for t := startT + h; t < numTimes; t += h {
		steps = append(steps, evalStep(t))
	}
	// 裁去末尾连续无效步（如最后不足一个前瞻期 h），仅保留 [firstValid .. lastValid] 跨度。
	lastValidIdx := len(steps) - 1
	for lastValidIdx >= 0 && !steps[lastValidIdx].valid {
		lastValidIdx--
	}
	if lastValidIdx < 0 {
		return nil, nil, nil, nil
	}
	steps = steps[:lastValidIdx+1]

	bucketActiveRets := make([][]float64, q)
	bucketTimelineRets := make([][]float64, q)
	bucketCounts := make([]int, q)
	bucketEq := make([]float64, q)
	bucketBankrupt := make([]bool, q)
	for g := 0; g < q; g++ {
		bucketEq[g] = 1.0
	}

	var lsActiveRets []float64
	var lsTimelineRets []float64
	lsEquity := 1.0
	lsBankrupt := false
	lsDD := perfmetrics.NewDrawdownTracker(1.0)
	prevWeights := make([]float64, len(series))
	hasPrev := false
	var steadyTurnovers []float64
	totalTraded := 0.0
	totalLSRetSum := 0.0
	skippedSteps := 0
	totalAssignedObs := 0
	totalMissingRetObs := 0

	for _, st := range steps {
		if !st.valid {
			for g := 0; g < q; g++ {
				if !bucketBankrupt[g] {
					bucketTimelineRets[g] = append(bucketTimelineRets[g], 0)
				}
			}
			if !lsBankrupt {
				skippedSteps++
				lsTimelineRets = append(lsTimelineRets, 0)
				// 跳过步按空仓计 0 收益，同步平掉上一期持仓并清零 prevWeights，确保成交额与换手口径自洽。
				closeTraded := 0.0
				for _, s := range primaryBucket {
					if prevWeights[s] != 0 {
						closeTraded += math.Abs(prevWeights[s])
						prevWeights[s] = 0
					}
				}
				totalTraded += closeTraded
				if hasPrev {
					steadyTurnovers = append(steadyTurnovers, closeTraded/2.0)
				}
			}
			continue
		}

		totalAssignedObs += st.totalAssigned
		totalMissingRetObs += st.missingReturns

		for g := 0; g < q; g++ {
			if bucketBankrupt[g] {
				continue
			}
			r := st.groupMean[g]
			bucketActiveRets[g] = append(bucketActiveRets[g], r)
			bucketTimelineRets[g] = append(bucketTimelineRets[g], r)
			bucketCounts[g] += st.groupCount[g]
			bucketEq[g] *= 1 + r
			if !isFiniteFloat(bucketEq[g]) || bucketEq[g] <= 0 {
				bucketEq[g] = 0
				bucketBankrupt[g] = true
			}
		}

		if lsBankrupt {
			continue
		}

		// 按固定序列下标顺序计算换仓成交额，彻底消除 map 遍历顺序引发的浮点末位抖动。
		traded := 0.0
		for _, s := range primaryBucket {
			traded += math.Abs(st.longShortW[s] - prevWeights[s])
			prevWeights[s] = st.longShortW[s]
		}
		totalTraded += traded
		if hasPrev {
			steadyTurnovers = append(steadyTurnovers, traded/2.0)
		}
		hasPrev = true

		lsRet := float64(0.5 * (st.groupMean[q-1] - st.groupMean[0]))
		lsActiveRets = append(lsActiveRets, lsRet)
		lsTimelineRets = append(lsTimelineRets, lsRet)
		totalLSRetSum += lsRet
		lsFactor := 1 + lsRet
		lsEquity = float64(lsEquity * lsFactor)
		if !isFiniteFloat(lsEquity) || lsEquity <= 0 {
			lsEquity = 0
			lsBankrupt = true
		}
		lsDD.Add(time.Time{}, lsEquity)
	}

	if len(lsActiveRets) == 0 {
		return nil, nil, nil, nil
	}

	buckets := make([]QuantileBucketStats, q)
	groupIndices := make([]float64, q)
	groupMeans := make([]float64, q)
	for g := 0; g < q; g++ {
		activeRets := bucketActiveRets[g]
		timelineRets := bucketTimelineRets[g]
		activeRS := perfmetrics.ComputeReturnStats(activeRets, periodsPerYear)
		timelineRS := perfmetrics.ComputeReturnStats(timelineRets, periodsPerYear)
		var ann, sharpe *float64
		if !bucketBankrupt[g] && bucketEq[g] > 0 {
			ann = perfmetrics.AnnualizedReturn(bucketEq[g]-1, len(timelineRets), periodsPerYear)
			sharpe = timelineRS.SharpeRatio
		}
		buckets[g] = QuantileBucketStats{
			Group:            g + 1,
			Periods:          len(activeRets),
			AvgCount:         float64(bucketCounts[g]) / float64(len(activeRets)),
			MeanReturn:       perfmetrics.FinitePtr(activeRS.MeanReturn),
			TotalReturn:      bucketEq[g] - 1,
			AnnualizedReturn: ann,
			Sharpe:           sharpe,
			Bankrupt:         bucketBankrupt[g],
		}
		groupIndices[g] = float64(g + 1)
		groupMeans[g] = activeRS.MeanReturn
	}

	var monotonicity *float64
	if q >= 3 {
		monotonicity = spearmanCorrelation(groupIndices, groupMeans)
	} else if q == 2 {
		if groupMeans[1] > groupMeans[0] {
			monotonicity = perfmetrics.FinitePtr(1)
		} else if groupMeans[1] < groupMeans[0] {
			monotonicity = perfmetrics.FinitePtr(-1)
		}
	}

	lsActiveRS := perfmetrics.ComputeReturnStats(lsActiveRets, periodsPerYear)
	lsTimelineRS := perfmetrics.ComputeReturnStats(lsTimelineRets, periodsPerYear)
	var lsAnn, lsSharpe *float64
	if !lsBankrupt && lsEquity > 0 {
		lsAnn = perfmetrics.AnnualizedReturn(lsEquity-1, len(lsTimelineRets), periodsPerYear)
		lsSharpe = lsTimelineRS.SharpeRatio
	}
	var avgTurn *float64
	if len(steadyTurnovers) > 0 {
		sumT := 0.0
		for _, tv := range steadyTurnovers {
			sumT += tv
		}
		avgTurn = perfmetrics.FinitePtr(sumT / float64(len(steadyTurnovers)))
	}
	var grossMargin *float64
	if totalTraded > perfmetrics.ZeroStdEps {
		grossMargin = perfmetrics.FinitePtr(totalLSRetSum / totalTraded * 10000.0)
	}
	ls := &LongShortStats{
		Periods:          len(lsActiveRets),
		ElapsedPeriods:   len(lsTimelineRets),
		SkippedPeriods:   skippedSteps,
		DroppedObsRatio:  safeRatio(totalMissingRetObs, totalAssignedObs),
		MeanReturn:       perfmetrics.FinitePtr(lsActiveRS.MeanReturn),
		TotalReturn:      lsEquity - 1,
		AnnualizedReturn: lsAnn,
		Sharpe:           lsSharpe,
		MaxDrawdown:      lsDD.Stats().MaxDrawdown,
		AvgTurnover:      avgTurn,
		GrossMarginBps:   grossMargin,
		Bankrupt:         lsBankrupt,
	}
	return buckets, monotonicity, ls, lsTimelineRets
}

func isFiniteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// computeSignalDecay 计算滞后 k 期的信号截面秩自相关与单期增量前瞻 RankIC（signal(t) vs r_{t+k-1 -> t+k}）；
// 多 series_tag 时先按同日跨 tag 求均值，保证每期仅贡献 1 个样本。
func computeSignalDecay(signal, ret1Grid [][]float64, tagBuckets [][]int, numTimes int, lags []int) []DecayPoint {
	out := make([]DecayPoint, 0, len(lags))
	var xs, ys []float64
	for _, lag := range lags {
		if lag < 1 {
			continue
		}
		var autoCorrs, stepICs []float64
		for t := 0; t+lag < numTimes; t++ {
			acSum, acCnt := 0.0, 0
			icSum, icCnt := 0.0, 0
			rt := t + lag - 1
			for _, bucket := range tagBuckets {
				// 1. 信号自相关：signal(t) vs signal(t+lag)
				xs = xs[:0]
				ys = ys[:0]
				for _, s := range bucket {
					a, b := signal[s][t], signal[s][t+lag]
					if math.IsNaN(a) || math.IsNaN(b) {
						continue
					}
					xs = append(xs, a)
					ys = append(ys, b)
				}
				if c := spearmanCorrelation(xs, ys); c != nil {
					acSum += *c
					acCnt++
				}

				// 2. 增量前瞻 RankIC：signal(t) vs r_{t+lag-1 -> t+lag}
				xs = xs[:0]
				ys = ys[:0]
				for _, s := range bucket {
					a, b := signal[s][t], ret1Grid[s][rt]
					if math.IsNaN(a) || math.IsNaN(b) {
						continue
					}
					xs = append(xs, a)
					ys = append(ys, b)
				}
				if c := spearmanCorrelation(xs, ys); c != nil {
					icSum += *c
					icCnt++
				}
			}
			if acCnt > 0 {
				autoCorrs = append(autoCorrs, acSum/float64(acCnt))
			}
			if icCnt > 0 {
				stepICs = append(stepICs, icSum/float64(icCnt))
			}
		}
		pt := DecayPoint{
			Lag:             lag,
			AutocorrPeriods: len(autoCorrs),
			StepICPeriods:   len(stepICs),
		}
		if len(autoCorrs) > 0 {
			sum := 0.0
			for _, v := range autoCorrs {
				sum += v
			}
			pt.SignalAutocorr = perfmetrics.FinitePtr(sum / float64(len(autoCorrs)))
		}
		if len(stepICs) > 0 {
			sum := 0.0
			for _, v := range stepICs {
				sum += v
			}
			pt.StepRankIC = perfmetrics.FinitePtr(sum / float64(len(stepICs)))
		}
		out = append(out, pt)
	}
	return out
}

func writeReportOutput(res ReportResult, format, outputPath string, out io.Writer) (retErr error) {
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
		return writeReportCSV(res, writer)
	default:
		return writeReportMarkdown(res, writer)
	}
}

func writeReportCSV(res ReportResult, out io.Writer) error {
	w := csv.NewWriter(out)
	header := []string{
		"factor_id", "output_name", "horizon", "coverage_ratio",
		"periods", "nw_lag", "ic_mean", "ic_std", "icir", "ic_win_rate", "ic_t_stat",
		"rank_ic_mean", "rank_ic_std", "rank_icir", "rank_ic_win_rate", "rank_ic_t_stat",
		"group_neutral_rank_ic_mean", "group_neutral_rank_icir",
		"monotonicity", "ls_periods", "ls_elapsed_periods", "ls_skipped_periods", "ls_dropped_obs_ratio",
		"ls_total_return", "ls_annualized_return", "ls_sharpe", "ls_max_drawdown", "ls_avg_turnover", "ls_gross_margin_bps", "ls_bankrupt",
	}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, f := range res.Factors {
		for _, hr := range f.Horizons {
			var gnMean, gnIR *float64
			if hr.GroupNeutralIC != nil {
				gnMean = hr.GroupNeutralIC.RankICMean
				gnIR = hr.GroupNeutralIC.RankICIR
			}
			var lsTot, lsAnn, lsSharpe, lsDD, lsTurn, lsMargin, lsDrop *float64
			lsPeriods, lsElapsed, lsSkipped, lsBankrupt := "", "", "", ""
			if hr.LongShort != nil {
				lsPeriods = strconv.Itoa(hr.LongShort.Periods)
				lsElapsed = strconv.Itoa(hr.LongShort.ElapsedPeriods)
				lsSkipped = strconv.Itoa(hr.LongShort.SkippedPeriods)
				lsDrop = perfmetrics.FinitePtr(hr.LongShort.DroppedObsRatio)
				lsTot = perfmetrics.FinitePtr(hr.LongShort.TotalReturn)
				lsAnn = hr.LongShort.AnnualizedReturn
				lsSharpe = hr.LongShort.Sharpe
				lsDD = perfmetrics.FinitePtr(hr.LongShort.MaxDrawdown)
				lsTurn = hr.LongShort.AvgTurnover
				lsMargin = hr.LongShort.GrossMarginBps
				lsBankrupt = strconv.FormatBool(hr.LongShort.Bankrupt)
			}
			rec := []string{
				f.FactorID, f.OutputName, strconv.Itoa(hr.Horizon), fmtCSVFloat(f.CoverageRatio),
				strconv.Itoa(hr.IC.Periods), strconv.Itoa(hr.IC.NWLag),
				fmtCSVFloatPtr(hr.IC.ICMean), fmtCSVFloatPtr(hr.IC.ICStd), fmtCSVFloatPtr(hr.IC.ICIR), fmtCSVFloatPtr(hr.IC.ICWinRate), fmtCSVFloatPtr(hr.IC.ICTStat),
				fmtCSVFloatPtr(hr.IC.RankICMean), fmtCSVFloatPtr(hr.IC.RankICStd), fmtCSVFloatPtr(hr.IC.RankICIR), fmtCSVFloatPtr(hr.IC.RankICWinRate), fmtCSVFloatPtr(hr.IC.RankICTStat),
				fmtCSVFloatPtr(gnMean), fmtCSVFloatPtr(gnIR),
				fmtCSVFloatPtr(hr.Monotonicity),
				lsPeriods, lsElapsed, lsSkipped, fmtCSVFloatPtr(lsDrop),
				fmtCSVFloatPtr(lsTot), fmtCSVFloatPtr(lsAnn), fmtCSVFloatPtr(lsSharpe), fmtCSVFloatPtr(lsDD), fmtCSVFloatPtr(lsTurn), fmtCSVFloatPtr(lsMargin), lsBankrupt,
			}
			if err := w.Write(rec); err != nil {
				return err
			}
		}
	}
	w.Flush()
	return w.Error()
}

func writeReportMarkdown(res ReportResult, out io.Writer) error {
	if _, err := fmt.Fprintln(out, "# 离线因子信号评估报告"); err != nil {
		return err
	}
	fillText := "开启（对齐生产 seriesstore 填充规则）"
	if !res.FillGaps {
		fillText = "关闭（旧空洞屏蔽模式）"
	}
	gridText := "等距网格"
	if res.ObservedGrid {
		gridText = "观测交易时刻网格"
	}
	if _, err := fmt.Fprintf(out, "\n- **输入**：`%s`（%d 文件，%d 期 × %d 序列，%s → %s）\n", res.Input, res.FilesRead, res.Periods, res.Series, res.StartTime, res.EndTime); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "- **口径**：频率 `%s` · %s · 缺期填充：%s · 价格列 `%s`", res.Freq, gridText, fillText, res.PriceCol); err != nil {
		return err
	}
	if res.AdjCol != "" {
		if _, err := fmt.Fprintf(out, "（按 `%s` 后复权）", res.AdjCol); err != nil {
			return err
		}
	}
	if res.GroupCol != "" {
		if _, err := fmt.Fprintf(out, " · 分组列 `%s`", res.GroupCol); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(out, " · 分层 %d 组（多空按 +0.5 最高组 / -0.5 最低组，1x 总敞口；H>1 的 t-stat 经 Newey-West HAC 滞后 H−1 修正，H 较大时 |t|≈2 仍略偏松，ICIR 基于全期重叠样本）\n", res.Quantiles); err != nil {
		return err
	}
	if len(res.Warnings) > 0 {
		if _, err := fmt.Fprintln(out, "\n## 注意事项"); err != nil {
			return err
		}
		for _, w := range res.Warnings {
			if _, err := fmt.Fprintf(out, "- %s\n", w); err != nil {
				return err
			}
		}
	}

	for _, f := range res.Factors {
		if _, err := fmt.Fprintf(out, "\n## 因子 `%s`（输出列 `%s` · 有效覆盖 %.1f%%）\n\n", f.FactorID, f.OutputName, f.CoverageRatio*100); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "### 前瞻期 IC 与多空摘要"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| 前瞻期 | 期数 | IC 均值 | ICIR | t-stat(NW) | RankIC 均值 | RankICIR | RankIC 胜率 | 分组中性 RankIC | 单调性 | 多空年化 | 多空夏普 | 最大回撤 | 单边换手 | 理论毛 Margin (bps) |"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |"); err != nil {
			return err
		}
		for _, hr := range f.Horizons {
			gnText := "—"
			if hr.GroupNeutralIC != nil {
				gnText = fmtFixedPtr(hr.GroupNeutralIC.RankICMean, 4)
			}
			lsAnn, lsSharpe, lsDD, lsTurn, lsMargin := "—", "—", "—", "—", "—"
			if hr.LongShort != nil {
				lsAnn = fmtPctFixedPtr(hr.LongShort.AnnualizedReturn, 2)
				lsSharpe = fmtFixedPtr(hr.LongShort.Sharpe, 2)
				lsDD = fmt.Sprintf("%.2f%%", hr.LongShort.MaxDrawdown*100)
				lsTurn = fmtPctFixedPtr(hr.LongShort.AvgTurnover, 2)
				lsMargin = fmtFixedPtr(hr.LongShort.GrossMarginBps, 2)
				if hr.LongShort.Bankrupt {
					lsDD += "（爆仓）"
				}
			}
			if _, err := fmt.Fprintf(out, "| H=%d | %d | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
				hr.Horizon, hr.IC.Periods,
				fmtFixedPtr(hr.IC.ICMean, 4), fmtFixedPtr(hr.IC.ICIR, 3), fmtFixedPtr(hr.IC.ICTStat, 2),
				fmtFixedPtr(hr.IC.RankICMean, 4), fmtFixedPtr(hr.IC.RankICIR, 3), fmtPctFixedPtr(hr.IC.RankICWinRate, 1),
				gnText, fmtFixedPtr(hr.Monotonicity, 3),
				lsAnn, lsSharpe, lsDD, lsTurn, lsMargin); err != nil {
				return err
			}
		}
		for _, hr := range f.Horizons {
			if hr.LongShort != nil && (hr.LongShort.SkippedPeriods > 0 || hr.LongShort.DroppedObsRatio > 0) {
				if _, err := fmt.Fprintf(out, "\n> H=%d 多空样本明细：有效换仓 %d / 总跨度 %d 期（空仓跳过 %d 期），分桶后前瞻收益缺失剔除率 %.2f%%。\n",
					hr.Horizon, hr.LongShort.Periods, hr.LongShort.ElapsedPeriods, hr.LongShort.SkippedPeriods, hr.LongShort.DroppedObsRatio*100); err != nil {
					return err
				}
			}
		}

		// 首前瞻期分位单调性明细
		if len(f.Horizons) > 0 && len(f.Horizons[0].Quantiles) > 0 {
			h0 := f.Horizons[0]
			if _, err := fmt.Fprintf(out, "\n### 分层单调性（H=%d，%d 组）\n\n", h0.Horizon, len(h0.Quantiles)); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, "| 分组 | 平均标的数 | 期均收益 | 累计收益 | 年化收益 | 夏普 |"); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- |"); err != nil {
				return err
			}
			for _, b := range h0.Quantiles {
				if _, err := fmt.Fprintf(out, "| Q%d | %.1f | %s | %.2f%% | %s | %s |\n",
					b.Group, b.AvgCount, fmtPctFixedPtr(b.MeanReturn, 4), b.TotalReturn*100,
					fmtPctFixedPtr(b.AnnualizedReturn, 2), fmtFixedPtr(b.Sharpe, 2)); err != nil {
					return err
				}
			}
		}

		// 衰减与自相关表
		if len(f.Decay) > 0 {
			if _, err := fmt.Fprintln(out, "\n### 信号自相关与前瞻衰减"); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, "| 滞后期 | 信号秩自相关 | 增量前瞻 RankIC (t+k-1→t+k) |"); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, "| --- | --- | --- |"); err != nil {
				return err
			}
			for _, d := range f.Decay {
				if _, err := fmt.Fprintf(out, "| Lag %d | %s | %s |\n", d.Lag, fmtFixedPtr(d.SignalAutocorr, 4), fmtFixedPtr(d.StepRankIC, 4)); err != nil {
					return err
				}
			}
		}

		// 分行业/分组 IC 明细
		if len(f.Horizons) > 0 && len(f.Horizons[0].GroupBreakdown) > 0 {
			h0 := f.Horizons[0]
			if _, err := fmt.Fprintf(out, "\n### 分组 IC 明细（`%s`，H=%d）\n\n", res.GroupCol, h0.Horizon); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, "| 分组 | 有效期数 | 平均标的数 | IC 均值 | RankIC 均值 | RankICIR |"); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- |"); err != nil {
				return err
			}
			for _, g := range h0.GroupBreakdown {
				if _, err := fmt.Fprintf(out, "| %s | %d | %.1f | %s | %s | %s |\n",
					g.Group, g.Periods, g.AvgSubjects,
					fmtFixedPtr(g.ICMean, 4), fmtFixedPtr(g.RankICMean, 4), fmtFixedPtr(g.RankICIR, 3)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func fmtFixedPtr(p *float64, digits int) string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return "—"
	}
	return fmt.Sprintf("%.*f", digits, *p)
}

func fmtPctFixedPtr(p *float64, digits int) string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return "—"
	}
	return fmt.Sprintf("%.*f%%", digits, *p*100)
}
