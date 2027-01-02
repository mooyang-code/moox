package tool

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/factorexpr/exec"
	"github.com/mooyang-code/moox/packages/perfmetrics"
)

const (
	// DefaultTrialLogPath 是本地研究试验日志的默认路径（已加入仓库 .gitignore）。
	DefaultTrialLogPath = ".moox-research-trials.jsonl"
	// TrialOverfitWarningThreshold 是同一研究思路累计试参的过拟合红线（超过 50 次标红告警）。
	TrialOverfitWarningThreshold = 50
	defaultLiquidityWindow       = 20
	sizeNeutralBucketCount       = 5
	minBaselineAbsIC             = 0.01
	minBaselineAbsSharpe         = 0.5
	minBaselineTStat             = 1.5
	minPeriodsForTStatGuard      = 10
)

// StressOptions 是离线因子六维鲁棒性压力测试（factor local stress）的参数。
type StressOptions struct {
	Library         string
	FactorIDs       []string // 为空时压测因子库内全部因子
	Input           string
	DatasetID       string
	Bar             string
	Freq            string
	From            string
	To              string
	Horizon         int    // 主前瞻期（默认 1）
	Quantiles       int    // 分层组数（2～20，默认 5）
	PriceCol        string // 默认 close
	OpenCol         string // 开盘价列名（用于 next_open→next_open 前瞻收益；留空时若数据含有效正值 open 列自动启用）
	AdjCol          string // 后复权因子列名（如 adj_factor）
	GroupCol        string // 行业/板块分组列名（如 sw_l1）
	LiquidityCol    string // 流动性列名（留空时按首个含正值的 amount/quote_volume/circ_mv/total_mv/market_cap/volume*<price-col> 自动探测）
	CapCol          string // 市值列名（留空时按首个含正值的 circ_mv/total_mv/market_cap 自动探测，再缺失则用流动性代理）
	LiquidityWindow int    // 流动性滚动均额回看窗口（默认 20，仅用 <= t 数据，无前视偏差）
	SeriesTag       string
	Params          []string
	Workers         int
	ObservedGrid    bool
	NoFillGaps      bool
	IdeaID          string // 研究思路 ID（用于跨改名/改参聚合同一思路的累计试验次数）
	TrialLogPath    string // JSONL 试验日志路径（默认 ./.moox-research-trials.jsonl）
	NoTrialLog      bool   // 为真时不读写本地试验日志（适用于 CI、只读复核或临时试跑）
	Trials          int    // 显式覆盖 DSR 计算用试验次数 M（> 0 时生效；但不会关闭本地试验日志已超 50 次的过拟合红线）
	Format          string // markdown | json
	Output          string
}

// StressAlert 表示压测触发的单项告警（red 为红线告警，warn 为关注提示）。
type StressAlert struct {
	Level     string `json:"level"` // "red" | "warn"
	Dimension string `json:"dimension"`
	Message   string `json:"message"`
}

// SignalPortfolioStats 描述按 BRAIN 1x 总敞口连续配权（scale(cs_demean(s))）构建的多空组合绩效。
type SignalPortfolioStats struct {
	Periods            int      `json:"periods"`
	ElapsedPeriods     int      `json:"elapsed_periods"`
	SkippedPeriods     int      `json:"skipped_periods,omitempty"`
	DroppedObsRatio    float64  `json:"dropped_obs_ratio,omitempty"`
	MeanReturn         *float64 `json:"mean_return,omitempty"`
	TotalReturn        float64  `json:"total_return"`
	AnnualizedReturn   *float64 `json:"annualized_return,omitempty"`
	Sharpe             *float64 `json:"sharpe,omitempty"`
	MaxDrawdown        float64  `json:"max_drawdown"`
	AvgTurnover        *float64 `json:"avg_turnover,omitempty"`
	GrossMarginBps     *float64 `json:"gross_margin_bps,omitempty"`
	MaxAbsWeightMean   *float64 `json:"max_abs_weight_mean,omitempty"`
	MinSideRatioMean   *float64 `json:"min_side_ratio_mean,omitempty"`
	Bankrupt           bool     `json:"bankrupt,omitempty"`
	SharpeDropVsRawPct *float64 `json:"sharpe_drop_vs_raw_pct,omitempty"`
}

// DeMagnitudeVariant 描述去量级压测中的单个变体（raw / rank / sign_demean / sign_median）。
type DeMagnitudeVariant struct {
	Name      string                `json:"name"`
	Label     string                `json:"label"`
	IC        ICStats               `json:"ic"`
	Portfolio *SignalPortfolioStats `json:"portfolio,omitempty"`
}

// DeMagnitudeStress 是维度 1：去量级压测（rank / sign 变体）。
type DeMagnitudeStress struct {
	Variants  []DeMagnitudeVariant `json:"variants"`
	Triggered bool                 `json:"triggered"`
	Message   string               `json:"message,omitempty"`
}

// DelayProbePoint 是维度 2 中的单个延迟/执行价口径评估结果。
type DelayProbePoint struct {
	Name            string          `json:"name"`
	Label           string          `json:"label"`
	IC              ICStats         `json:"ic"`
	LongShort       *LongShortStats `json:"long_short,omitempty"`
	ICDropPct       *float64        `json:"ic_drop_pct,omitempty"`
	RankICDropPct   *float64        `json:"rank_ic_drop_pct,omitempty"`
	SharpeDropPct   *float64        `json:"sharpe_drop_pct,omitempty"`
	UnavailableNote string          `json:"unavailable_note,omitempty"`
}

// DelayStress 是维度 2：未来函数延迟探测（Delay +1 与 close→close vs next_open→next_open）。
type DelayStress struct {
	Delay0Close       DelayProbePoint `json:"delay0_close"`
	Delay1Close       DelayProbePoint `json:"delay1_close"`
	Delay0NextOpen    DelayProbePoint `json:"delay0_next_open"`
	OpenCol           string          `json:"open_col,omitempty"`
	Delay1Triggered   bool            `json:"delay1_triggered"`
	NextOpenTriggered bool            `json:"next_open_triggered"`
	Delay1Message     string          `json:"delay1_message,omitempty"`
	NextOpenMessage   string          `json:"next_open_message,omitempty"`
	Message           string          `json:"message,omitempty"`
}

// ParamScanPoint 是维度 3 中单个参数取值的邻域扰动结果。
type ParamScanPoint struct {
	Value            float64  `json:"value"`
	IsBase           bool     `json:"is_base,omitempty"`
	ICMean           *float64 `json:"ic_mean,omitempty"`
	RankICMean       *float64 `json:"rank_ic_mean,omitempty"`
	RankICIR         *float64 `json:"rank_icir,omitempty"`
	LongShortSharpe  *float64 `json:"long_short_sharpe,omitempty"`
	AnnualizedReturn *float64 `json:"annualized_return,omitempty"`
	Bankrupt         bool     `json:"bankrupt,omitempty"`
}

// ParamNeighborhoodResult 描述单个参数的 ±20% 邻域扰动摘要。
type ParamNeighborhoodResult struct {
	ParamName           string           `json:"param_name"`
	BaseValue           float64          `json:"base_value"`
	Points              []ParamScanPoint `json:"points,omitempty"`
	FilteredCount       int              `json:"filtered_count,omitempty"`
	SharpeMin           *float64         `json:"sharpe_min,omitempty"`
	SharpeMean          *float64         `json:"sharpe_mean,omitempty"`
	SharpeMax           *float64         `json:"sharpe_max,omitempty"`
	SharpeSpread        *float64         `json:"sharpe_spread,omitempty"`
	MaxSharpeDropPct    *float64         `json:"max_sharpe_drop_pct,omitempty"`
	RankICMin           *float64         `json:"rank_ic_min,omitempty"`
	RankICMean          *float64         `json:"rank_ic_mean,omitempty"`
	RankICMax           *float64         `json:"rank_ic_max,omitempty"`
	SignFlipCount       int              `json:"sign_flip_count"`
	RankICSignFlipCount int              `json:"rank_ic_sign_flip_count,omitempty"`
	BankruptCount       int              `json:"bankrupt_count,omitempty"`
	Triggered           bool             `json:"triggered"`
	Message             string           `json:"message,omitempty"`
}

// ParamStress 是维度 3：参数邻域扰动扫描结果。
type ParamStress struct {
	Params        []ParamNeighborhoodResult `json:"params,omitempty"`
	SkippedReason string                    `json:"skipped_reason,omitempty"`
	Triggered     bool                      `json:"triggered"`
}

// SubUniverseTier 描述流动性收缩压测的单个层级（全池 / Top 50% / Top 30%）。
type SubUniverseTier struct {
	Name                string          `json:"name"`
	Label               string          `json:"label"`
	TopRatio            float64         `json:"top_ratio"`
	AvgUniverseSize     float64         `json:"avg_universe_size"`
	IC                  ICStats         `json:"ic"`
	LongShort           *LongShortStats `json:"long_short,omitempty"`
	SharpeDropPct       *float64        `json:"sharpe_drop_pct,omitempty"`
	SharpeDropThreshold float64         `json:"sharpe_drop_threshold,omitempty"`
	RankICDropPct       *float64        `json:"rank_ic_drop_pct,omitempty"`
	UnavailableNote     string          `json:"unavailable_note,omitempty"`
}

// SubUniverseStress 是维度 4：Sub-universe 流动性收缩压测。
type SubUniverseStress struct {
	LiquidityMetric string            `json:"liquidity_metric,omitempty"`
	LiquidityWindow int               `json:"liquidity_window,omitempty"`
	Tiers           []SubUniverseTier `json:"tiers,omitempty"`
	SkippedReason   string            `json:"skipped_reason,omitempty"`
	Triggered       bool              `json:"triggered"`
	Message         string            `json:"message,omitempty"`
}

// NeutralizationModeResult 描述单种中性化模式下的评估结果。
type NeutralizationModeResult struct {
	Mode          string          `json:"mode"` // "none" | "industry" | "size_bucket"
	Label         string          `json:"label"`
	Basis         string          `json:"basis,omitempty"`
	IC            ICStats         `json:"ic"`
	LongShort     *LongShortStats `json:"long_short,omitempty"`
	RankICDropPct *float64        `json:"rank_ic_drop_pct,omitempty"`
	SharpeDropPct *float64        `json:"sharpe_drop_pct,omitempty"`
	SkippedReason string          `json:"skipped_reason,omitempty"`
}

// NeutralizationStress 是维度 5：分组中性化切换测试（无中性化 vs 行业中性 vs 市值分桶中性）。
type NeutralizationStress struct {
	Modes     []NeutralizationModeResult `json:"modes"`
	Triggered bool                       `json:"triggered"`
	Message   string                     `json:"message,omitempty"`
}

// TrialDSRStress 是维度 6：试验日志与 Deflated Sharpe Ratio（DSR）。
type TrialDSRStress struct {
	IdeaID           string                          `json:"idea_id"`
	PriorTrials      int                             `json:"prior_trials"`
	LoggedTrials     int                             `json:"logged_trials,omitempty"`
	TotalTrials      int                             `json:"total_trials"`
	TrialLogPath     string                          `json:"trial_log_path,omitempty"`
	TrialLogWritten  bool                            `json:"trial_log_written"`
	DuplicateSkipped bool                            `json:"duplicate_skipped,omitempty"`
	OverfitThreshold int                             `json:"overfit_threshold"`
	OverfitTriggered bool                            `json:"overfit_triggered"`
	Stats            perfmetrics.DeflatedSharpeStats `json:"stats"`
	Message          string                          `json:"message,omitempty"`
}

// TrialRecord 是写入本地 JSONL 试验日志（./.moox-research-trials.jsonl）的单条记录。
type TrialRecord struct {
	Timestamp        string             `json:"timestamp"`
	IdeaID           string             `json:"idea_id"`
	FactorID         string             `json:"factor_id"`
	OutputName       string             `json:"output_name"`
	DefinitionHash   string             `json:"definition_hash,omitempty"`
	ConfigHash       string             `json:"config_hash,omitempty"`
	Params           map[string]float64 `json:"params,omitempty"`
	Input            string             `json:"input"`
	Freq             string             `json:"freq"`
	Horizon          int                `json:"horizon"`
	SampleSize       int                `json:"sample_size"`
	PeriodSharpe     *float64           `json:"period_sharpe,omitempty"`
	AnnualizedSharpe *float64           `json:"annualized_sharpe,omitempty"`
}

// FactorStressReport 是单个因子输出列的完整六维压测报告。
type FactorStressReport struct {
	FactorID       string               `json:"factor_id"`
	OutputName     string               `json:"output_name"`
	ValidSignals   int                  `json:"valid_signals"`
	TotalRealRows  int                  `json:"total_real_rows"`
	CoverageRatio  float64              `json:"coverage_ratio"`
	BaselineIC     ICStats              `json:"baseline_ic"`
	BaselineLS     *LongShortStats      `json:"baseline_long_short,omitempty"`
	DeMagnitude    DeMagnitudeStress    `json:"de_magnitude"`
	Delay          DelayStress          `json:"delay"`
	ParamScan      ParamStress          `json:"param_scan"`
	SubUniverse    SubUniverseStress    `json:"sub_universe"`
	Neutralization NeutralizationStress `json:"neutralization"`
	TrialDSR       TrialDSRStress       `json:"trial_dsr"`
	Alerts         []StressAlert        `json:"alerts,omitempty"`
}

// StressResult 是 factor local stress 的顶层输出结构。
type StressResult struct {
	Input             string               `json:"input"`
	Library           string               `json:"library"`
	Freq              string               `json:"freq"`
	Horizon           int                  `json:"horizon"`
	Quantiles         int                  `json:"quantiles"`
	ObservedGrid      bool                 `json:"observed_grid"`
	FillGaps          bool                 `json:"fill_gaps"`
	PriceCol          string               `json:"price_col"`
	OpenCol           string               `json:"open_col,omitempty"`
	AdjCol            string               `json:"adj_col,omitempty"`
	GroupCol          string               `json:"group_col,omitempty"`
	LiquidityMetric   string               `json:"liquidity_metric,omitempty"`
	CapMetric         string               `json:"cap_metric,omitempty"`
	SeriesTags        []string             `json:"series_tags,omitempty"`
	QuantileSeriesTag string               `json:"quantile_series_tag,omitempty"`
	FilesRead         int                  `json:"files_read"`
	Periods           int                  `json:"periods"`
	Series            int                  `json:"series"`
	StartTime         string               `json:"start_time,omitempty"`
	EndTime           string               `json:"end_time,omitempty"`
	PeriodsPerYear    float64              `json:"periods_per_year"`
	Warnings          []string             `json:"warnings,omitempty"`
	Factors           []FactorStressReport `json:"factors"`
}

func normalizeStressFormat(raw string) (string, error) {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "" {
		f = "markdown"
	}
	switch f {
	case "markdown", "json":
		return f, nil
	default:
		return "", fmt.Errorf("--format 仅支持 markdown、json，得到 %q", raw)
	}
}

// RunStressArgs 解析命令行参数并执行离线因子六维鲁棒性压力测试。
func RunStressArgs(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("stress", flag.ContinueOnError)
	library := fs.String("library", "", "YAML 因子库文件（必填）")
	input := fs.String("input", "", "K 线 CSV / .csv.gz / .parquet 文件、归档分区目录或研究快照目录（必填）")
	datasetID := fs.String("dataset-id", "", "研究快照数据集 ID（--input 为多数据集快照目录时必填）")
	bar := fs.String("bar", "", "研究快照频率（--input 为多频率快照目录时必填，可替代 --freq）")
	freq := fs.String("freq", "", "源数据频率（1m～1d 规范周期，支持日内偏移；非快照输入必填）")
	from := fs.String("from", "", "起始输入数据时间（含，RFC3339 或 UTC 日期；按原始行过滤，需自行预留回看期）")
	to := fs.String("to", "", "结束输入数据时间（不含，RFC3339 或 UTC 日期）")
	horizon := fs.Int("horizon", 1, "主评估前瞻期（正整数，默认 1）")
	quantiles := fs.Int("quantiles", defaultQuantiles, "分层组数（2～20，默认 5）")
	priceCol := fs.String("price-col", "close", "用于计算前瞻收益的价格列名（默认 close）")
	openCol := fs.String("open-col", "", "开盘价列名（用于 next_open→next_open 压测；留空时若数据含有效正值 open 列自动启用）")
	adjCol := fs.String("adj-col", "", "股票后复权因子列名（如 adj_factor）")
	groupCol := fs.String("group-col", "", "行业/板块分组列名（如 sw_l1）")
	liquidityCol := fs.String("liquidity-col", "", "流动性列名（留空时自动按首个含正值的 amount/quote_volume/circ_mv/total_mv/market_cap/volume*<price-col> 探测）")
	capCol := fs.String("cap-col", "", "市值列名（留空时自动按首个含正值的 circ_mv/total_mv/market_cap 探测，无则用流动性代理）")
	liquidityWindow := fs.Int("liquidity-window", defaultLiquidityWindow, "流动性滚动均值窗口期（默认 20）")
	seriesTag := fs.String("series-tag", "", "仅压测指定 series_tag（可选）")
	workers := fs.Int("workers", 4, "本地并行度")
	observedGrid := fs.Bool("observed-grid", false, "按输入数据实际交易时刻建网格（适用于含休市跳空的股票序列）")
	fillGaps := fs.Bool("fill-gaps", true, "按生产 seriesstore 规则填充单标的内部缺期并支持 is_filled（默认开启）")
	noFillGaps := fs.Bool("no-fill-gaps", false, "关闭缺期填充，保留旧的回看窗口空洞屏蔽模式")
	ideaID := fs.String("idea-id", "", "研究思路 ID（用于按思路聚合本地 JSONL 累计试验次数与 DSR 折减）")
	trialLog := fs.String("trial-log", DefaultTrialLogPath, "本地试验日志 JSONL 路径（默认 ./.moox-research-trials.jsonl）")
	noTrialLog := fs.Bool("no-trial-log", false, "不读写本地试验日志（只读临时试跑）")
	trials := fs.Int("trials", 0, "显式指定 DSR 计算用试验次数 M（> 0 时生效，用于离线验算；不关闭试验日志超 50 次红线）")
	format := fs.String("format", "markdown", "输出格式：markdown | json")
	output := fs.String("output", "", "输出文件路径（留空打印到标准输出）")
	var ids, params listFlag
	fs.Var(&ids, "factor-id", "要压测的因子 ID（可重复或逗号分隔；省略时压测因子库内全部因子）")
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
	if *horizon < 1 {
		return fmt.Errorf("--horizon 必须为正整数，得到 %d", *horizon)
	}
	if *quantiles < 2 || *quantiles > 20 {
		return fmt.Errorf("--quantiles 必须在 2～20 之间，得到 %d", *quantiles)
	}
	if *liquidityWindow < 1 {
		return fmt.Errorf("--liquidity-window 必须为正整数，得到 %d", *liquidityWindow)
	}
	if *trials < 0 {
		return fmt.Errorf("--trials 不能为负数，得到 %d", *trials)
	}
	return RunStress(StressOptions{
		Library:         *library,
		FactorIDs:       ids,
		Input:           *input,
		DatasetID:       *datasetID,
		Bar:             *bar,
		Freq:            *freq,
		From:            *from,
		To:              *to,
		Horizon:         *horizon,
		Quantiles:       *quantiles,
		PriceCol:        *priceCol,
		OpenCol:         *openCol,
		AdjCol:          *adjCol,
		GroupCol:        *groupCol,
		LiquidityCol:    *liquidityCol,
		CapCol:          *capCol,
		LiquidityWindow: *liquidityWindow,
		SeriesTag:       *seriesTag,
		Params:          params,
		Workers:         *workers,
		ObservedGrid:    *observedGrid,
		NoFillGaps:      *noFillGaps || !*fillGaps,
		IdeaID:          *ideaID,
		TrialLogPath:    *trialLog,
		NoTrialLog:      *noTrialLog,
		Trials:          *trials,
		Format:          *format,
		Output:          *output,
	}, out)
}

// RunStress 执行因子六维鲁棒性压测并渲染输出。
func RunStress(opts StressOptions, out io.Writer) error {
	format, err := normalizeStressFormat(opts.Format)
	if err != nil {
		return err
	}
	res, err := ComputeStress(opts)
	if err != nil {
		return err
	}
	return writeStressOutput(res, format, opts.Output, out)
}

func hasPositiveNumericValue(loaded *loadedBarData, col string) bool {
	if !loaded.columns[col] {
		return false
	}
	for _, row := range loaded.rows {
		v := loaded.numVal(row, col)
		if isFiniteFloat(v) && v > 0 {
			return true
		}
	}
	return false
}

func hasPositiveNumericProduct(loaded *loadedBarData, colA, colB string) bool {
	if !loaded.columns[colA] || !loaded.columns[colB] {
		return false
	}
	for _, row := range loaded.rows {
		a := loaded.numVal(row, colA)
		b := loaded.numVal(row, colB)
		if isFiniteFloat(a) && isFiniteFloat(b) && a > 0 && b > 0 {
			return true
		}
	}
	return false
}

// ComputeStress 计算完整的离线因子六维鲁棒性压测报告并按配置更新本地试验日志。
func ComputeStress(opts StressOptions) (StressResult, error) {
	if isSnapshotDir(opts.Input) {
		return computeStressOnSnapshotDir(opts)
	}
	if strings.TrimSpace(opts.DatasetID) != "" || strings.TrimSpace(opts.Bar) != "" {
		return StressResult{}, errors.New("--dataset-id 与 --bar 仅在 --input 为研究快照目录时有效")
	}
	if strings.TrimSpace(opts.Library) == "" || strings.TrimSpace(opts.Input) == "" || strings.TrimSpace(opts.Freq) == "" {
		return StressResult{}, errors.New("--library、--input、--freq 必填")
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
		priceCol = "close"
	}
	explicitOpenCol := strings.TrimSpace(opts.OpenCol)
	adjCol := strings.TrimSpace(opts.AdjCol)
	groupCol := strings.TrimSpace(opts.GroupCol)
	explicitLiqCol := strings.TrimSpace(opts.LiquidityCol)
	explicitCapCol := strings.TrimSpace(opts.CapCol)
	seriesTagFilter := strings.TrimSpace(opts.SeriesTag)
	explicitIdeaID := strings.TrimSpace(opts.IdeaID)
	trialLogPath := strings.TrimSpace(opts.TrialLogPath)
	if trialLogPath == "" && !opts.NoTrialLog {
		trialLogPath = DefaultTrialLogPath
	}

	bar, err := parseEvalFrequency(opts.Freq)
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

	var inputs []factorexpr.ProgramInput
	lookbacks := make(map[string]int, len(entries))
	factors := make(map[string]*factorexpr.Factor, len(entries))
	for _, entry := range entries {
		factor, err := factorexpr.Compile(entry.Spec)
		if err != nil {
			return StressResult{}, fmt.Errorf("编译 %s：%w", entry.FactorID, err)
		}
		inputs = append(inputs, programInputForFactor(entry.FactorID, factor))
		lookbacks[entry.FactorID] = factor.Lookback
		factors[entry.FactorID] = factor
	}
	paramValues, err := parseParamFlags(opts.Params, factors)
	if err != nil {
		return StressResult{}, err
	}
	// 为每个因子补齐完整基线参数值（默认值叠加用户 --param），便于参数邻域扫描与试验日志记录。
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

	// 先读取已有试验日志（放在数据加载与计算之前，若试验日志文件损坏立即报错，不浪费算力）。
	var logState trialLogState
	if !opts.NoTrialLog && trialLogPath != "" {
		logState, err = readTrialLogState(trialLogPath)
		if err != nil {
			return StressResult{}, err
		}
	} else {
		logState = trialLogState{counts: map[string]int{}, fingerprints: map[string]bool{}}
	}

	program, err := factorexpr.NewProgram(inputs)
	if err != nil {
		return StressResult{}, err
	}

	// 读取列集合：因子输入列 + 价格列 + 可选开盘价/复权/流动性/市值候选列。
	numCols := append([]string(nil), program.Columns...)
	numCols = append(numCols, priceCol)
	if explicitOpenCol != "" {
		numCols = append(numCols, explicitOpenCol)
	} else {
		numCols = append(numCols, "open")
	}
	if adjCol != "" {
		numCols = append(numCols, adjCol)
	}
	if !opts.NoFillGaps {
		numCols = append(numCols, "close")
	}
	if explicitLiqCol != "" {
		numCols = append(numCols, explicitLiqCol)
	} else {
		numCols = append(numCols, "amount", "quote_volume", "circ_mv", "total_mv", "market_cap", "volume")
	}
	if explicitCapCol != "" {
		numCols = append(numCols, explicitCapCol)
	} else {
		numCols = append(numCols, "circ_mv", "total_mv", "market_cap")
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
		return StressResult{}, err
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
		return StressResult{}, errors.New("输入没有数据行")
	}

	for _, need := range program.Columns {
		if need == FilledColumn {
			continue
		}
		if !loaded.columns[need] {
			return StressResult{}, fmt.Errorf("输入数据缺少因子需要的列 %s", need)
		}
	}
	if !loaded.columns[priceCol] {
		return StressResult{}, fmt.Errorf("输入数据缺少价格列 %s", priceCol)
	}
	if adjCol != "" && !loaded.columns[adjCol] {
		return StressResult{}, fmt.Errorf("输入数据缺少复权因子列 %s", adjCol)
	}
	if groupCol != "" && !loaded.columns[groupCol] {
		return StressResult{}, fmt.Errorf("输入数据缺少分组列 %s", groupCol)
	}

	// 自动探测开盘价/流动性/市值列时，按“存在有效正值”选首列，避免整列为空的占位表头盖过后续有效列。
	openCol := explicitOpenCol
	if openCol != "" {
		if !loaded.columns[openCol] {
			return StressResult{}, fmt.Errorf("输入数据缺少开盘价列 %s", openCol)
		}
	} else if hasPositiveNumericValue(&loaded, "open") {
		openCol = "open"
	}

	liqCol := explicitLiqCol
	liqUseVolumeTimesPrice := false
	liqMetricLabel := ""
	if liqCol != "" {
		if !loaded.columns[liqCol] {
			return StressResult{}, fmt.Errorf("输入数据缺少流动性列 %s", liqCol)
		}
		liqMetricLabel = liqCol
	} else {
		for _, cand := range []string{"amount", "quote_volume", "circ_mv", "total_mv", "market_cap"} {
			if hasPositiveNumericValue(&loaded, cand) {
				liqCol = cand
				liqMetricLabel = cand
				break
			}
		}
		if liqCol == "" && hasPositiveNumericProduct(&loaded, "volume", priceCol) {
			liqCol = "volume"
			liqUseVolumeTimesPrice = true
			liqMetricLabel = "volume*" + priceCol
		}
	}

	capCol := explicitCapCol
	capMetricLabel := ""
	capUsesLiquidityProxy := false
	if capCol != "" {
		if !loaded.columns[capCol] {
			return StressResult{}, fmt.Errorf("输入数据缺少市值列 %s", capCol)
		}
		capMetricLabel = capCol
	} else {
		for _, cand := range []string{"circ_mv", "total_mv", "market_cap"} {
			if hasPositiveNumericValue(&loaded, cand) {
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

	var times []time.Time
	if opts.ObservedGrid {
		times = observedBarTimes(loaded.rows)
	} else {
		times, err = barGrid(loaded.rows, bar)
		if err != nil {
			return StressResult{}, err
		}
	}

	fillGaps := !opts.NoFillGaps
	pad := program.Lookback - 1
	built, err := buildPanelFromBars(&loaded, times, program.Columns, pad, fillGaps)
	if err != nil {
		return StressResult{}, err
	}
	panel := built.panel
	realPresent := built.realPresent
	numSeries := len(panel.Series())
	numTimes := len(times)
	if err := checkEvenGridHolidayGuard(opts.ObservedGrid, fillGaps, numSeries, numTimes, built.emptyGridPeriods); err != nil {
		return StressResult{}, err
	}

	var warnings []string
	if !opts.ObservedGrid && built.emptyGridPeriods > 0 {
		warnings = append(warnings, fmt.Sprintf("等距网格上有 %d/%d 个时刻无真实行（若为含休市/午休的股票数据，请加 --observed-grid）", built.emptyGridPeriods, numTimes))
	}
	if numSeries < minCrossSectionForIC {
		warnings = append(warnings, fmt.Sprintf("输入仅有 %d 条序列（低于截面 IC 最小要求 %d），截面指标与分层多空压测无法评估", numSeries, minCrossSectionForIC))
	}

	position := make(map[int64]int, numTimes)
	for i, at := range times {
		position[at.UnixNano()] = i
	}
	makeNaNGrid := func() [][]float64 {
		g := make([][]float64, numSeries)
		for s := 0; s < numSeries; s++ {
			g[s] = make([]float64, numTimes)
			for t := 0; t < numTimes; t++ {
				g[s][t] = math.NaN()
			}
		}
		return g
	}
	effClose := makeNaNGrid()
	var effOpen [][]float64
	if openCol != "" {
		effOpen = makeNaNGrid()
	}
	var rawLiqGrid [][]float64
	if liqCol != "" {
		rawLiqGrid = makeNaNGrid()
	}
	var rawCapGrid [][]float64
	if capCol != "" {
		rawCapGrid = makeNaNGrid()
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
		adj := 1.0
		adjOK := true
		if adjCol != "" {
			a := loaded.numVal(row, adjCol)
			if math.IsNaN(a) || math.IsInf(a, 0) || a <= 0 {
				adjOK = false
			} else {
				adj = a
			}
		}
		px := loaded.numVal(row, priceCol)
		if adjOK && !math.IsNaN(px) && !math.IsInf(px, 0) && px > 0 {
			effClose[s][ti] = px * adj
		}
		if effOpen != nil {
			op := loaded.numVal(row, openCol)
			if adjOK && !math.IsNaN(op) && !math.IsInf(op, 0) && op > 0 {
				effOpen[s][ti] = op * adj
			}
		}
		if rawLiqGrid != nil {
			lv := loaded.numVal(row, liqCol)
			// 真实行的 0 成交必须纳入滚动均额分母（仅跳过 NaN/缺失），防止冷门停成交标的均值被抬高。
			if isFiniteFloat(lv) && lv >= 0 {
				if liqUseVolumeTimesPrice {
					if isFiniteFloat(px) && px > 0 {
						rawLiqGrid[s][ti] = lv * px
					}
				} else {
					rawLiqGrid[s][ti] = lv
				}
			}
		}
		if rawCapGrid != nil {
			cv := loaded.numVal(row, capCol)
			if isFiniteFloat(cv) && cv > 0 {
				rawCapGrid[s][ti] = cv
			}
		}
		if groupGrid != nil {
			groupGrid[s][ti] = loaded.strVal(row, groupCol)
		}
	}

	var trailingLiq [][]float64
	if rawLiqGrid != nil {
		trailingLiq = buildTrailingMeanLiquidity(rawLiqGrid, opts.LiquidityWindow)
	}
	var sizeGrid [][]float64
	if rawCapGrid != nil {
		sizeGrid = rawCapGrid
	} else if capUsesLiquidityProxy && trailingLiq != nil {
		sizeGrid = trailingLiq
	}

	// 运行基线程序求值。
	execParams := buildExecParamMap(paramValues, numSeries)
	execRes, err := exec.Run(context.Background(), program, panel, exec.Options{
		Start:       pad,
		End:         pad + numTimes - 1,
		Workers:     opts.Workers,
		Params:      execParams,
		PresentOnly: presentOnlyUniverses(inputs),
	})
	if err != nil {
		return StressResult{}, err
	}
	var masked map[string]map[exec.SeriesKey]map[int]bool
	if !fillGaps {
		masked = gapMask(panel, lookbacks, pad, numTimes)
	}

	tagNames, tagBuckets := groupSeriesByTag(execRes.Series)
	primaryTagIdx := pickPrimaryTagBucket(tagBuckets)
	quantileTag := ""
	var primaryBucket []int
	if primaryTagIdx >= 0 {
		quantileTag = tagNames[primaryTagIdx]
		primaryBucket = tagBuckets[primaryTagIdx]
	}
	if len(tagNames) > 1 {
		warnings = append(warnings, fmt.Sprintf(
			"输入包含 %d 个 series_tag（%s）：截面 IC 按同日跨 tag 均值合并，多空与压测组合采用序列最多的 %q（建议传 --series-tag 单独压测）",
			len(tagNames), strings.Join(tagNames, "、"), quantileTag,
		))
	}

	h := opts.Horizon
	nwLag := h - 1
	periodsPerYear := estimatePeriodsPerYear(bar, opts.ObservedGrid)
	horizonAnnual := periodsPerYear / float64(h)

	retClose := buildForwardReturns(effClose, realPresent, h)
	var retNextOpen [][]float64
	if effOpen != nil {
		retNextOpen = buildNextOpenForwardReturns(effOpen, realPresent, h)
	}

	// 计算本次运行影响基线夏普的配置哈希与每个输出列的规范哈希/指纹：
	// 完全相同配置重跑去重不重复累加，改动任一配置（from/to/quantiles/series_tag/price_col/adj_col/observed_grid/fill_gaps 等）均计为新试验。
	cfgHash := stressConfigHash(opts.From, opts.To, opts.Quantiles, seriesTagFilter, priceCol, adjCol, opts.ObservedGrid, fillGaps)
	colHashes := make([]string, len(execRes.Columns))
	ideaIDForCol := make([]string, len(execRes.Columns))
	colIsDup := make([]bool, len(execRes.Columns))
	batchNewCounts := make(map[string]int)
	batchAllCounts := make(map[string]int)
	seenInBatch := make(map[string]bool, len(execRes.Columns))

	for c, colMeta := range execRes.Columns {
		if f := factors[colMeta.FactorID]; f != nil {
			colHashes[c] = factorDefinitionHashShort(f)
		}
		id := explicitIdeaID
		if id == "" {
			id = colMeta.FactorID
		}
		ideaIDForCol[c] = id
		batchAllCounts[id]++
		fp := trialFingerprint(id, colMeta.FactorID, colMeta.Name, colHashes[c], cfgHash, baseParams[colMeta.FactorID], opts.Input, bar.String(), h)
		if !opts.NoTrialLog && (logState.fingerprints[fp] || seenInBatch[fp]) {
			colIsDup[c] = true
		} else {
			seenInBatch[fp] = true
			batchNewCounts[id]++
		}
	}

	// 按单因子独立编译 Program 执行参数邻域扫描（共享同一只读 panel，彻底消除多因子库 O(F^2) 重复计算），
	// 并按外/内层切分并行度避免 Workers × Workers 协程过订阅。
	paramFactorCount := 0
	for _, entry := range entries {
		if len(factors[entry.FactorID].Params) > 0 {
			paramFactorCount++
		}
	}
	outerPar := max(1, min(opts.Workers, max(1, paramFactorCount)))
	innerWorkers := max(1, opts.Workers/outerPar)

	paramScanCache := make(map[string]map[string]ParamStress)
	var scanMu sync.Mutex
	var scanErr error
	var scanWG sync.WaitGroup
	scanSem := make(chan struct{}, outerPar)
	for _, entry := range entries {
		fID := entry.FactorID
		f := factors[fID]
		scanWG.Add(1)
		scanSem <- struct{}{}
		go func(factorID string, factor *factorexpr.Factor) {
			defer scanWG.Done()
			defer func() { <-scanSem }()
			resByCol, err := runFactorParamScan(paramScanInput{
				factorID:      factorID,
				factor:        factor,
				panel:         panel,
				pad:           pad,
				numTimes:      numTimes,
				numSeries:     numSeries,
				realPresent:   realPresent,
				masked:        masked,
				baseParams:    baseParams,
				baseExecRes:   execRes,
				tagBuckets:    tagBuckets,
				primaryBucket: primaryBucket,
				series:        execRes.Series,
				retClose:      retClose,
				horizon:       h,
				quantiles:     opts.Quantiles,
				horizonAnnual: horizonAnnual,
				nwLag:         nwLag,
				workers:       innerWorkers,
			})
			scanMu.Lock()
			if err != nil && scanErr == nil {
				scanErr = err
			} else if err == nil {
				paramScanCache[factorID] = resByCol
			}
			scanMu.Unlock()
		}(fID, f)
	}
	scanWG.Wait()
	if scanErr != nil {
		return StressResult{}, scanErr
	}

	// 对每个因子输出列执行全部 6 维压测。
	factorReports := make([]FactorStressReport, len(execRes.Columns))
	var newTrialRecords []TrialRecord
	nowText := time.Now().UTC().Format(time.RFC3339)

	for c, colMeta := range execRes.Columns {
		sig := extractSignalGrid(execRes, c, pad, numTimes, realPresent, masked)
		validSignals := countValidSignals(sig)
		baseIC := computeCrossSectionIC(sig, retClose, tagBuckets, numTimes, nwLag)
		_, _, baseLS, baseLSRets := computeQuantilesAndLongShortWithReturns(sig, retClose, primaryBucket, execRes.Series, numTimes, h, opts.Quantiles, horizonAnnual)

		// 维度 1：去量级压测（raw / cs_rank / sign(cs_demean) / sign(median)）
		deMag := evaluateDeMagnitudeStress(sig, retClose, tagBuckets, primaryBucket, numTimes, h, nwLag, horizonAnnual)

		// 维度 2：未来函数延迟探测（Delay +1 与 next_open→next_open）
		delayStress := evaluateDelayStress(sig, realPresent, retClose, retNextOpen, openCol, baseIC, baseLS, tagBuckets, primaryBucket, execRes.Series, numTimes, h, opts.Quantiles, nwLag, horizonAnnual)

		// 维度 3：参数邻域扰动扫描
		paramStress := paramScanCache[colMeta.FactorID][colMeta.Name]

		// 维度 4：Sub-universe 流动性收缩压测（Full / Top 50% / Top 30%）
		subUni := evaluateSubUniverseStress(sig, realPresent, trailingLiq, liqMetricLabel, opts.LiquidityWindow, retClose, baseIC, baseLS, tagBuckets, primaryBucket, execRes.Series, numTimes, h, opts.Quantiles, nwLag, horizonAnnual)

		// 维度 5：分组中性化切换测试（none / industry / size_bucket）
		neut := evaluateNeutralizationStress(sig, groupGrid, groupCol, sizeGrid, capMetricLabel, retClose, baseIC, baseLS, tagBuckets, primaryBucket, execRes.Series, numTimes, h, opts.Quantiles, nwLag, horizonAnnual)

		// 维度 6：试验日志 & Deflated Sharpe Ratio（DSR）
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
		if baseLS == nil {
			dsrStats = perfmetrics.DeflatedSharpeStats{Trials: totalTrials}
			dsrNotes = append(dsrNotes, "有效多空换仓样本不足，无法计算 Deflated Sharpe")
		} else if baseLS.Bankrupt {
			dsrStats = perfmetrics.DeflatedSharpeStats{Trials: totalTrials, SampleSize: len(baseLSRets)}
			dsrNotes = append(dsrNotes, "多空组合已爆仓，省略 Deflated Sharpe")
		} else {
			dsrStats = perfmetrics.ComputeDeflatedSharpe(baseLSRets, horizonAnnual, totalTrials, 0)
			periodSR = dsrStats.PeriodSharpe
			annSR = dsrStats.ObservedSharpe
		}
		if opts.NoTrialLog && opts.Trials == 0 {
			dsrNotes = append(dsrNotes, "--no-trial-log 模式下未计入本地历史试验次数，DSR 仅按本次试验数折减")
		} else if colIsDup[c] {
			dsrNotes = append(dsrNotes, "本次与试验日志已有完全相同定义/参数/输入的试验记录，未重复累加试验次数")
		}

		// 过拟合红线取 DSR 用 M 与试验日志累计次数中的较大值，确保 --trials 1 无法掩盖试验日志超 50 次红线。
		overfitCount := max(totalTrials, loggedTotal)
		overfitTriggered := overfitCount > TrialOverfitWarningThreshold
		if overfitTriggered {
			overfitMsg := fmt.Sprintf("研究思路 %q 累计试验 %d 次，已超 %d 次调参过拟合警戒线（Deflated Sharpe 已按 M=%d 折减）",
				ideaID, overfitCount, TrialOverfitWarningThreshold, totalTrials)
			dsrNotes = append([]string{overfitMsg}, dsrNotes...)
		}
		dsrMsg := strings.Join(dsrNotes, "；")

		trialDSR := TrialDSRStress{
			IdeaID:           ideaID,
			PriorTrials:      prior,
			LoggedTrials:     loggedTotal,
			TotalTrials:      totalTrials,
			DuplicateSkipped: colIsDup[c],
			OverfitThreshold: TrialOverfitWarningThreshold,
			OverfitTriggered: overfitTriggered,
			Stats:            dsrStats,
			Message:          dsrMsg,
		}
		if !opts.NoTrialLog {
			trialDSR.TrialLogPath = trialLogPath
			trialDSR.TrialLogWritten = !colIsDup[c]
		}

		// 汇总告警（各维度独立发出，不互斥覆盖）。
		var alerts []StressAlert
		if overfitTriggered {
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

		factorReports[c] = FactorStressReport{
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
		}

		if !opts.NoTrialLog && !colIsDup[c] {
			newTrialRecords = append(newTrialRecords, TrialRecord{
				Timestamp:        nowText,
				IdeaID:           ideaID,
				FactorID:         colMeta.FactorID,
				OutputName:       colMeta.Name,
				DefinitionHash:   colHashes[c],
				ConfigHash:       cfgHash,
				Params:           baseParams[colMeta.FactorID],
				Input:            opts.Input,
				Freq:             bar.String(),
				Horizon:          h,
				SampleSize:       dsrStats.SampleSize,
				PeriodSharpe:     periodSR,
				AnnualizedSharpe: annSR,
			})
		}
	}

	// 将超过 50 次警戒线的思路置顶写入全局 Warnings（统一加【红线告警】前缀，不重复拼接）。
	seenOverfitIdea := make(map[string]bool)
	var topWarnings []string
	for _, fr := range factorReports {
		if fr.TrialDSR.OverfitTriggered && !seenOverfitIdea[fr.TrialDSR.IdeaID] {
			seenOverfitIdea[fr.TrialDSR.IdeaID] = true
			topWarnings = append(topWarnings, "【红线告警】"+fr.Alerts[0].Message)
		}
	}
	warnings = append(topWarnings, warnings...)

	if !opts.NoTrialLog && trialLogPath != "" && len(newTrialRecords) > 0 {
		if err := appendTrialLogRecords(trialLogPath, newTrialRecords); err != nil {
			return StressResult{}, err
		}
	}

	var reportTags []string
	if len(tagNames) > 1 || (len(tagNames) == 1 && tagNames[0] != "") {
		reportTags = tagNames
	}

	return StressResult{
		Input:             opts.Input,
		Library:           opts.Library,
		Freq:              bar.String(),
		Horizon:           h,
		Quantiles:         opts.Quantiles,
		ObservedGrid:      opts.ObservedGrid,
		FillGaps:          fillGaps,
		PriceCol:          priceCol,
		OpenCol:           openCol,
		AdjCol:            adjCol,
		GroupCol:          groupCol,
		LiquidityMetric:   liqMetricLabel,
		CapMetric:         capMetricLabel,
		SeriesTags:        reportTags,
		QuantileSeriesTag: quantileTag,
		FilesRead:         loaded.filesRead,
		Periods:           numTimes,
		Series:            numSeries,
		StartTime:         times[0].UTC().Format(time.RFC3339),
		EndTime:           times[len(times)-1].UTC().Format(time.RFC3339),
		PeriodsPerYear:    periodsPerYear,
		Warnings:          warnings,
		Factors:           factorReports,
	}, nil
}

func buildExecParamMap(paramValues map[string]map[string]float64, numSeries int) map[string][]float64 {
	params := make(map[string][]float64)
	for factorID, given := range paramValues {
		for name, value := range given {
			vec := make([]float64, numSeries)
			for i := range vec {
				vec[i] = value
			}
			params[factorexpr.ParamSlot(factorID, name)] = vec
		}
	}
	return params
}

func countValidSignals(sig [][]float64) int {
	cnt := 0
	for s := range sig {
		for _, v := range sig[s] {
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				cnt++
			}
		}
	}
	return cnt
}

// isICBaselineSignificant 判断基线 IC / RankIC 是否具有基本统计显著性，避免纯噪声信号随机波动引发衰减红线误报。
// 注意：若每期 IC 恒定非零（std == 0 导致 t-stat 为 nil），等价于 t = ∞，视为高度显著。
func isICBaselineSignificant(ic ICStats) bool {
	check := func(mean, std, tStat *float64) bool {
		if mean == nil || !isFiniteFloat(*mean) || math.Abs(*mean) < minBaselineAbsIC {
			return false
		}
		if ic.Periods >= minPeriodsForTStatGuard {
			if tStat != nil {
				if !isFiniteFloat(*tStat) || math.Abs(*tStat) < minBaselineTStat {
					return false
				}
			} else if std != nil && *std > perfmetrics.ZeroStdEps {
				return false
			}
		}
		return true
	}
	return check(ic.RankICMean, ic.RankICStd, ic.RankICTStat) || check(ic.ICMean, ic.ICStd, ic.ICTStat)
}

// isRankICBaselineSignificant 判断基线 RankIC 是否具备统计显著性（用于主要看 RankIC 衰减的维度）。
func isRankICBaselineSignificant(ic ICStats) bool {
	if ic.RankICMean == nil || !isFiniteFloat(*ic.RankICMean) || math.Abs(*ic.RankICMean) < minBaselineAbsIC {
		return false
	}
	if ic.Periods >= minPeriodsForTStatGuard {
		if ic.RankICTStat != nil {
			if !isFiniteFloat(*ic.RankICTStat) || math.Abs(*ic.RankICTStat) < minBaselineTStat {
				return false
			}
		} else if ic.RankICStd != nil && *ic.RankICStd > perfmetrics.ZeroStdEps {
			return false
		}
	}
	return true
}

// isSharpeBaselineSignificant 判断基线组合夏普是否具备基本显著性（|Sharpe| >= 0.5 且长样本下近似 |t| >= 1.5）。
func isSharpeBaselineSignificant(sharpe *float64, elapsedPeriods int, horizonAnnual float64) bool {
	if sharpe == nil || !isFiniteFloat(*sharpe) || math.Abs(*sharpe) < minBaselineAbsSharpe {
		return false
	}
	if elapsedPeriods >= minPeriodsForTStatGuard && horizonAnnual > 0 {
		approxT := (math.Abs(*sharpe) / math.Sqrt(horizonAnnual)) * math.Sqrt(float64(elapsedPeriods-1))
		if approxT < minBaselineTStat {
			return false
		}
	}
	return true
}

// buildNextOpenForwardReturns 计算决定于 t 收盘信号、在 t+1 开盘建仓并在 t+1+h 开盘平仓的前瞻收益：
// r_next_open(t, h) = effOpen(t+1+h) / effOpen(t+1) - 1，严格要求 t+1 与 t+1+h 均为真实行且开盘价有效。
func buildNextOpenForwardReturns(effOpen [][]float64, realPresent [][]bool, h int) [][]float64 {
	numSeries := len(effOpen)
	if numSeries == 0 {
		return nil
	}
	numTimes := len(effOpen[0])
	ret := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		ret[s] = make([]float64, numTimes)
		for t := 0; t < numTimes; t++ {
			ret[s][t] = math.NaN()
			entryT := t + 1
			exitT := t + 1 + h
			if exitT >= numTimes {
				continue
			}
			if !realPresent[s][entryT] || !realPresent[s][exitT] {
				continue
			}
			p0, p1 := effOpen[s][entryT], effOpen[s][exitT]
			if p0 > 0 && p1 > 0 && isFiniteFloat(p0) && isFiniteFloat(p1) {
				r := p1/p0 - 1
				if isFiniteFloat(r) {
					ret[s][t] = r
				}
			}
		}
	}
	return ret
}

// buildTrailingMeanLiquidity 对每个序列沿时间轴计算长度 <= window 的历史非负均额（严格仅使用 <= t 的数据，无前视偏差）。
// 真实行的 0 成交计入分母（仅跳过 NaN 缺失值）；window > 64 时采用双栈纯加法滑窗队列（均摊 O(1)），彻底消除减法浮点抵消。
func buildTrailingMeanLiquidity(grid [][]float64, window int) [][]float64 {
	numSeries := len(grid)
	if numSeries == 0 {
		return nil
	}
	numTimes := len(grid[0])
	out := make([][]float64, numSeries)

	type aggItem struct {
		val    float64
		cnt    int
		accVal float64
		accCnt int
	}

	for s := 0; s < numSeries; s++ {
		out[s] = make([]float64, numTimes)
		if window <= 64 {
			for t := 0; t < numTimes; t++ {
				lo := max(0, t-window+1)
				sum, cnt := 0.0, 0
				for k := lo; k <= t; k++ {
					v := grid[s][k]
					if isFiniteFloat(v) && v >= 0 {
						sum += v
						cnt++
					}
				}
				if cnt > 0 {
					out[s][t] = sum / float64(cnt)
				} else {
					out[s][t] = math.NaN()
				}
			}
			continue
		}

		// 双栈纯加法队列：每次入队与出队只做加法，无任何浮点减法，完全免疫 1e18 + 100 - 1e18 抵消。
		inStack := make([]aggItem, 0, window)
		outStack := make([]aggItem, 0, window)
		push := func(val float64, cnt int) {
			accVal, accCnt := val, cnt
			if n := len(inStack); n > 0 {
				accVal += inStack[n-1].accVal
				accCnt += inStack[n-1].accCnt
			}
			inStack = append(inStack, aggItem{val: val, cnt: cnt, accVal: accVal, accCnt: accCnt})
		}
		pop := func() {
			if len(outStack) == 0 {
				for i := len(inStack) - 1; i >= 0; i-- {
					item := inStack[i]
					accVal, accCnt := item.val, item.cnt
					if n := len(outStack); n > 0 {
						accVal += outStack[n-1].accVal
						accCnt += outStack[n-1].accCnt
					}
					outStack = append(outStack, aggItem{val: item.val, cnt: item.cnt, accVal: accVal, accCnt: accCnt})
				}
				inStack = inStack[:0]
			}
			outStack = outStack[:len(outStack)-1]
		}

		for t := 0; t < numTimes; t++ {
			v := grid[s][t]
			if isFiniteFloat(v) && v >= 0 {
				push(v, 1)
			} else {
				push(0, 0)
			}
			if t >= window {
				pop()
			}
			sum, cnt := 0.0, 0
			if n := len(inStack); n > 0 {
				sum += inStack[n-1].accVal
				cnt += inStack[n-1].accCnt
			}
			if n := len(outStack); n > 0 {
				sum += outStack[n-1].accVal
				cnt += outStack[n-1].accCnt
			}
			if cnt > 0 {
				out[s][t] = sum / float64(cnt)
			} else {
				out[s][t] = math.NaN()
			}
		}
	}
	return out
}

// relativeMetricDrop 计算变体相对基线的衰减比例：同号时返回 (|base|-|var|)/|base|，变号时返回 (|base|+|var|)/|base|（> 1.0）。
// 若基线绝对值小于 minBaseAbs 则返回 nil，避免接近零的噪声触发无意义比例。
func relativeMetricDrop(base, variant *float64, minBaseAbs float64) *float64 {
	if base == nil || variant == nil || !isFiniteFloat(*base) || !isFiniteFloat(*variant) {
		return nil
	}
	absBase := math.Abs(*base)
	if absBase < minBaseAbs {
		return nil
	}
	if (*base > 0 && *variant >= 0) || (*base < 0 && *variant <= 0) {
		return perfmetrics.FinitePtr((absBase - math.Abs(*variant)) / absBase)
	}
	return perfmetrics.FinitePtr((absBase + math.Abs(*variant)) / absBase)
}

// ---------------------------------------------------------------- 维度 1：去量级压测

func transformCrossSection(signal [][]float64, tagBuckets [][]int, numTimes int, fn func(vals []float64, out []float64)) [][]float64 {
	numSeries := len(signal)
	res := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		res[s] = make([]float64, numTimes)
		for t := 0; t < numTimes; t++ {
			res[s][t] = math.NaN()
		}
	}
	var buf, outBuf []float64
	for t := 0; t < numTimes; t++ {
		for _, bucket := range tagBuckets {
			if cap(buf) < len(bucket) {
				buf = make([]float64, len(bucket))
				outBuf = make([]float64, len(bucket))
			}
			buf = buf[:len(bucket)]
			outBuf = outBuf[:len(bucket)]
			for i, s := range bucket {
				buf[i] = signal[s][t]
			}
			fn(buf, outBuf)
			for i, s := range bucket {
				res[s][t] = outBuf[i]
			}
		}
	}
	return res
}

// crossSectionRankWithTies 与 packages/factorexpr/ops/cross.go::crossRank 同口径：并列取平均名次，除以有效样本数，输出落在 (0, 1]。
func crossSectionRankWithTies(vals, out []float64) {
	for i := range out {
		out[i] = math.NaN()
	}
	idx := make([]int, 0, len(vals))
	for i, v := range vals {
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return
	}
	sort.SliceStable(idx, func(a, b int) bool { return vals[idx[a]] < vals[idx[b]] })
	n := float64(len(idx))
	for start := 0; start < len(idx); {
		end := start
		for end+1 < len(idx) && vals[idx[end+1]] == vals[idx[start]] {
			end++
		}
		avgRank := (float64(start+1) + float64(end+1)) / 2.0
		for k := start; k <= end; k++ {
			out[idx[k]] = avgRank / n
		}
		start = end + 1
	}
}

// crossSectionSignDemean 计算 sign(cs_demean(x))：大于截面均值取 +1，小于取 -1，等于取 0；全常值截面走快路径输出 0。
func crossSectionSignDemean(vals, out []float64) {
	for i := range out {
		out[i] = math.NaN()
	}
	sum, cnt := 0.0, 0
	var first float64
	constant := true
	for _, v := range vals {
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			if cnt == 0 {
				first = v
			} else if v != first {
				constant = false
			}
			sum += v
			cnt++
		}
	}
	if cnt == 0 {
		return
	}
	if constant {
		for i, v := range vals {
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				out[i] = 0
			}
		}
		return
	}
	mean := sum / float64(cnt)
	for i, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		d := v - mean
		switch {
		case d > 0:
			out[i] = 1
		case d < 0:
			out[i] = -1
		default:
			out[i] = 0
		}
	}
}

// crossSectionSignMedian 计算 sign(cs_rank(x) - mid)（以中位数居中，避免单个极值拉偏均值掩盖集中度问题）。
func crossSectionSignMedian(vals, out []float64) {
	ranks := make([]float64, len(vals))
	crossSectionRankWithTies(vals, ranks)
	validCnt := 0
	for _, r := range ranks {
		if !math.IsNaN(r) {
			validCnt++
		}
	}
	if validCnt == 0 {
		for i := range out {
			out[i] = math.NaN()
		}
		return
	}
	mid := float64(validCnt+1) / (2.0 * float64(validCnt))
	for i, r := range ranks {
		if math.IsNaN(r) {
			out[i] = math.NaN()
			continue
		}
		switch {
		case r > mid:
			out[i] = 1
		case r < mid:
			out[i] = -1
		default:
			out[i] = 0
		}
	}
}

// computeSignalWeightedLongShort 按尺度不变的 BRAIN 1x 总敞口连续信号配权（w = scale(cs_demean(s))，多头总权 +0.5、空头总权 -0.5）
// 评估非重叠步长 h 的组合绩效，严格无前视（先按 t 时刻全有效信号居中定权并除以跨度 span 消除量级影响，再在有效 t+h 收益标的上按同侧重归一），
// 同步记录单标的最大绝对权重均值与多空两侧占比失衡度以识别极端标的集中。
func computeSignalWeightedLongShort(
	signal, retGrid [][]float64,
	primaryBucket []int,
	numTimes, h int,
	periodsPerYear float64,
) *SignalPortfolioStats {
	if numTimes == 0 || len(primaryBucket) < 2 {
		return nil
	}
	numSeries := len(signal)
	type stepOutcome struct {
		valid          bool
		ret            float64
		weights        []float64
		maxAbsW        float64
		minSideRatio   float64
		totalAssigned  int
		missingReturns int
	}

	evalStep := func(t int) stepOutcome {
		sum, cnt := 0.0, 0
		minV, maxV := math.Inf(1), math.Inf(-1)
		for _, s := range primaryBucket {
			fv := signal[s][t]
			if math.IsNaN(fv) || math.IsInf(fv, 0) {
				continue
			}
			sum += fv
			cnt++
			if fv < minV {
				minV = fv
			}
			if fv > maxV {
				maxV = fv
			}
		}
		span := maxV - minV
		scale := math.Max(math.Abs(maxV), math.Abs(minV))
		// 相对常量校验：兼容 1e-14 等极小量级因子（如 1/circ_mv），同时过滤 100.0 + 1e-15 这类浮点常值残差。
		if cnt < 2 || !isFiniteFloat(span) || span <= 0 || (scale > 0 && span <= perfmetrics.ZeroStdEps*scale) {
			return stepOutcome{}
		}
		mean := sum / float64(cnt)
		posCnt, negCnt := 0, 0
		posSurvSum, negSurvSum := 0.0, 0.0
		posSurvCnt, negSurvCnt := 0, 0
		missingRet := 0
		normD := make([]float64, len(primaryBucket))
		for i, s := range primaryBucket {
			fv := signal[s][t]
			if math.IsNaN(fv) || math.IsInf(fv, 0) {
				normD[i] = math.NaN()
				continue
			}
			d := (fv - mean) / span
			normD[i] = d
			if d > 0 {
				posCnt++
				if !math.IsNaN(retGrid[s][t]) {
					posSurvSum += d
					posSurvCnt++
				} else {
					missingRet++
				}
			} else if d < 0 {
				negCnt++
				if !math.IsNaN(retGrid[s][t]) {
					negSurvSum += -d
					negSurvCnt++
				} else {
					missingRet++
				}
			} else if math.IsNaN(retGrid[s][t]) {
				missingRet++
			}
		}
		if posSurvCnt == 0 || negSurvCnt == 0 || posSurvSum <= perfmetrics.ZeroStdEps || negSurvSum <= perfmetrics.ZeroStdEps {
			return stepOutcome{}
		}
		weights := make([]float64, numSeries)
		portRet := 0.0
		maxAbsW := 0.0
		for i, s := range primaryBucket {
			d := normD[i]
			if math.IsNaN(d) || math.IsNaN(retGrid[s][t]) {
				continue
			}
			var w float64
			if d > 0 {
				w = 0.5 * (d / posSurvSum)
			} else if d < 0 {
				w = -0.5 * ((-d) / negSurvSum)
			}
			weights[s] = w
			portRet += float64(w * retGrid[s][t])
			if aw := math.Abs(w); aw > maxAbsW {
				maxAbsW = aw
			}
		}
		minSide := float64(min(posCnt, negCnt)) / float64(cnt)
		return stepOutcome{
			valid:          true,
			ret:            portRet,
			weights:        weights,
			maxAbsW:        maxAbsW,
			minSideRatio:   minSide,
			totalAssigned:  cnt,
			missingReturns: missingRet,
		}
	}

	startT := -1
	var firstOutcome stepOutcome
	for t := 0; t < numTimes; t++ {
		if o := evalStep(t); o.valid {
			startT = t
			firstOutcome = o
			break
		}
	}
	if startT < 0 {
		return nil
	}

	steps := []stepOutcome{firstOutcome}
	for t := startT + h; t < numTimes; t += h {
		steps = append(steps, evalStep(t))
	}
	lastValidIdx := len(steps) - 1
	for lastValidIdx >= 0 && !steps[lastValidIdx].valid {
		lastValidIdx--
	}
	if lastValidIdx < 0 {
		return nil
	}
	steps = steps[:lastValidIdx+1]

	var activeRets, timelineRets, steadyTurnovers []float64
	equity := 1.0
	bankrupt := false
	dd := perfmetrics.NewDrawdownTracker(1.0)
	prevWeights := make([]float64, numSeries)
	hasPrev := false
	totalTraded := 0.0
	totalRetSum := 0.0
	skippedSteps := 0
	totalAssigned := 0
	totalMissing := 0
	maxAbsWSum := 0.0
	minSideSum := 0.0

	for _, st := range steps {
		if !st.valid {
			if !bankrupt {
				skippedSteps++
				timelineRets = append(timelineRets, 0)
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
		if bankrupt {
			continue
		}
		totalAssigned += st.totalAssigned
		totalMissing += st.missingReturns
		maxAbsWSum += st.maxAbsW
		minSideSum += st.minSideRatio

		traded := 0.0
		for _, s := range primaryBucket {
			traded += math.Abs(st.weights[s] - prevWeights[s])
			prevWeights[s] = st.weights[s]
		}
		totalTraded += traded
		if hasPrev {
			steadyTurnovers = append(steadyTurnovers, traded/2.0)
		}
		hasPrev = true

		activeRets = append(activeRets, st.ret)
		timelineRets = append(timelineRets, st.ret)
		totalRetSum += st.ret
		equity *= 1 + st.ret
		if !isFiniteFloat(equity) || equity <= 0 {
			equity = 0
			bankrupt = true
		}
		dd.Add(time.Time{}, equity)
	}

	if len(activeRets) == 0 {
		return nil
	}
	activeRS := perfmetrics.ComputeReturnStats(activeRets, periodsPerYear)
	timelineRS := perfmetrics.ComputeReturnStats(timelineRets, periodsPerYear)
	var ann, sharpe *float64
	if !bankrupt && equity > 0 {
		ann = perfmetrics.AnnualizedReturn(equity-1, len(timelineRets), periodsPerYear)
		sharpe = timelineRS.SharpeRatio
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
		grossMargin = perfmetrics.FinitePtr(totalRetSum / totalTraded * 10000.0)
	}
	return &SignalPortfolioStats{
		Periods:          len(activeRets),
		ElapsedPeriods:   len(timelineRets),
		SkippedPeriods:   skippedSteps,
		DroppedObsRatio:  safeRatio(totalMissing, totalAssigned),
		MeanReturn:       perfmetrics.FinitePtr(activeRS.MeanReturn),
		TotalReturn:      equity - 1,
		AnnualizedReturn: ann,
		Sharpe:           sharpe,
		MaxDrawdown:      dd.Stats().MaxDrawdown,
		AvgTurnover:      avgTurn,
		GrossMarginBps:   grossMargin,
		MaxAbsWeightMean: perfmetrics.FinitePtr(maxAbsWSum / float64(len(activeRets))),
		MinSideRatioMean: perfmetrics.FinitePtr(minSideSum / float64(len(activeRets))),
		Bankrupt:         bankrupt,
	}
}

func evaluateDeMagnitudeStress(
	sig, retClose [][]float64,
	tagBuckets [][]int,
	primaryBucket []int,
	numTimes, h, nwLag int,
	horizonAnnual float64,
) DeMagnitudeStress {
	rankSig := transformCrossSection(sig, tagBuckets, numTimes, crossSectionRankWithTies)
	signDemeanSig := transformCrossSection(sig, tagBuckets, numTimes, crossSectionSignDemean)
	signMedianSig := transformCrossSection(sig, tagBuckets, numTimes, crossSectionSignMedian)

	rawPort := computeSignalWeightedLongShort(sig, retClose, primaryBucket, numTimes, h, horizonAnnual)
	rankPort := computeSignalWeightedLongShort(rankSig, retClose, primaryBucket, numTimes, h, horizonAnnual)
	signDemeanPort := computeSignalWeightedLongShort(signDemeanSig, retClose, primaryBucket, numTimes, h, horizonAnnual)
	signMedianPort := computeSignalWeightedLongShort(signMedianSig, retClose, primaryBucket, numTimes, h, horizonAnnual)

	var rawSharpe *float64
	rawSigOK := false
	if rawPort != nil && !rawPort.Bankrupt {
		rawSharpe = rawPort.Sharpe
		rawSigOK = isSharpeBaselineSignificant(rawPort.Sharpe, rawPort.ElapsedPeriods, horizonAnnual)
	}
	if rankPort != nil && rawSharpe != nil {
		rankPort.SharpeDropVsRawPct = relativeMetricDrop(rawSharpe, rankPort.Sharpe, minBaselineAbsSharpe)
	}
	if signDemeanPort != nil && rawSharpe != nil {
		signDemeanPort.SharpeDropVsRawPct = relativeMetricDrop(rawSharpe, signDemeanPort.Sharpe, minBaselineAbsSharpe)
	}
	if signMedianPort != nil && rawSharpe != nil {
		signMedianPort.SharpeDropVsRawPct = relativeMetricDrop(rawSharpe, signMedianPort.Sharpe, minBaselineAbsSharpe)
	}

	variants := []DeMagnitudeVariant{
		{
			Name:      "raw",
			Label:     "原始信号 scale(cs_demean(x))",
			IC:        computeCrossSectionIC(sig, retClose, tagBuckets, numTimes, nwLag),
			Portfolio: rawPort,
		},
		{
			Name:      "rank",
			Label:     "秩变换 cs_rank(x)",
			IC:        computeCrossSectionIC(rankSig, retClose, tagBuckets, numTimes, nwLag),
			Portfolio: rankPort,
		},
		{
			Name:      "sign_demean",
			Label:     "去均值符号 sign(cs_demean(x))",
			IC:        computeCrossSectionIC(signDemeanSig, retClose, tagBuckets, numTimes, nwLag),
			Portfolio: signDemeanPort,
		},
		{
			Name:      "sign_median",
			Label:     "中位数符号 sign(cs_rank(x)-0.5)",
			IC:        computeCrossSectionIC(signMedianSig, retClose, tagBuckets, numTimes, nwLag),
			Portfolio: signMedianPort,
		},
	}

	var reasons []string
	triggered := false
	// 只要原始基线未爆仓，任一去量级变体爆仓一律无条件触发红线（不受基线 |t| 门槛屏蔽，与维度 3/4 统一）。
	if rawPort != nil && !rawPort.Bankrupt {
		for _, v := range variants[1:] {
			if v.Portfolio != nil && v.Portfolio.Bankrupt {
				triggered = true
				reasons = append(reasons, fmt.Sprintf("%s 组合爆仓（权益归零）", v.Name))
			} else if rawSigOK {
				switch {
				case v.Portfolio == nil:
					triggered = true
					reasons = append(reasons, fmt.Sprintf("%s 无法构建有效多空组合", v.Name))
				case v.Portfolio.SharpeDropVsRawPct != nil && *v.Portfolio.SharpeDropVsRawPct > 0.40:
					triggered = true
					reasons = append(reasons, fmt.Sprintf("%s 夏普较原始信号回落 %.1f%%", v.Name, *v.Portfolio.SharpeDropVsRawPct*100))
				}
			}
		}
	}

	msg := ""
	if triggered {
		msg = fmt.Sprintf("疑似依赖少数极端标的（%s，超过 40%% 红线或变体崩塌）", strings.Join(reasons, "；"))
	} else if rawPort != nil && !rawPort.Bankrupt && !rawSigOK {
		msg = "基线连续信号组合统计显著性不足（|t| < 1.5 或 |Sharpe| < 0.5），跳过去量级红线判定"
	} else if rawPort != nil && rawPort.MaxAbsWeightMean != nil && *rawPort.MaxAbsWeightMean > 0.25 {
		msg = fmt.Sprintf("原始连续配权单标的平均最大权重达 %.1f%%，请留意集中度风险", *rawPort.MaxAbsWeightMean*100)
	}
	return DeMagnitudeStress{
		Variants:  variants,
		Triggered: triggered,
		Message:   msg,
	}
}

// ---------------------------------------------------------------- 维度 2：未来函数延迟探测

func shiftSignalByOne(sig [][]float64, realPresent [][]bool) [][]float64 {
	numSeries := len(sig)
	out := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		numTimes := len(sig[s])
		out[s] = make([]float64, numTimes)
		for t := 0; t < numTimes; t++ {
			out[s][t] = math.NaN()
			if t > 0 && realPresent[s][t] {
				out[s][t] = sig[s][t-1]
			}
		}
	}
	return out
}

func evaluateDelayStress(
	sig [][]float64,
	realPresent [][]bool,
	retClose, retNextOpen [][]float64,
	openCol string,
	baseIC ICStats,
	baseLS *LongShortStats,
	tagBuckets [][]int,
	primaryBucket []int,
	series []exec.SeriesKey,
	numTimes, h, quantiles, nwLag int,
	horizonAnnual float64,
) DelayStress {
	d0Close := DelayProbePoint{
		Name:      "delay0_close",
		Label:     "Delay 0（close→close）",
		IC:        baseIC,
		LongShort: baseLS,
	}

	var baseSharpe *float64
	if baseLS != nil {
		baseSharpe = baseLS.Sharpe
	}

	sigD1 := shiftSignalByOne(sig, realPresent)
	icD1 := computeCrossSectionIC(sigD1, retClose, tagBuckets, numTimes, nwLag)
	_, _, lsD1 := computeQuantilesAndLongShort(sigD1, retClose, primaryBucket, series, numTimes, h, quantiles, horizonAnnual)
	var lsD1Sharpe *float64
	if lsD1 != nil {
		lsD1Sharpe = lsD1.Sharpe
	}
	d1Close := DelayProbePoint{
		Name:          "delay1_close",
		Label:         "Delay +1（close→close）",
		IC:            icD1,
		LongShort:     lsD1,
		ICDropPct:     relativeMetricDrop(baseIC.ICMean, icD1.ICMean, minBaselineAbsIC),
		RankICDropPct: relativeMetricDrop(baseIC.RankICMean, icD1.RankICMean, minBaselineAbsIC),
		SharpeDropPct: relativeMetricDrop(baseSharpe, lsD1Sharpe, minBaselineAbsSharpe),
	}

	d0Open := DelayProbePoint{
		Name:  "delay0_next_open",
		Label: "Delay 0（next_open→next_open）",
	}
	if retNextOpen != nil {
		icOpen := computeCrossSectionIC(sig, retNextOpen, tagBuckets, numTimes, nwLag)
		_, _, lsOpen := computeQuantilesAndLongShort(sig, retNextOpen, primaryBucket, series, numTimes, h, quantiles, horizonAnnual)
		var lsOpenSharpe *float64
		if lsOpen != nil {
			lsOpenSharpe = lsOpen.Sharpe
		}
		d0Open.IC = icOpen
		d0Open.LongShort = lsOpen
		d0Open.ICDropPct = relativeMetricDrop(baseIC.ICMean, icOpen.ICMean, minBaselineAbsIC)
		d0Open.RankICDropPct = relativeMetricDrop(baseIC.RankICMean, icOpen.RankICMean, minBaselineAbsIC)
		d0Open.SharpeDropPct = relativeMetricDrop(baseSharpe, lsOpenSharpe, minBaselineAbsSharpe)
	} else {
		d0Open.UnavailableNote = "数据缺少有效 open 列，跳过 next_open→next_open 对比（可用 --open-col 指定）"
	}

	delay1Triggered := false
	nextOpenTriggered := false
	delay1Msg := ""
	nextOpenMsg := ""
	var msgs []string

	if isICBaselineSignificant(baseIC) {
		d1Drop := maxDropPtr(d1Close.RankICDropPct, d1Close.ICDropPct)
		if d1Drop != nil && *d1Drop >= 0.70 {
			delay1Triggered = true
			delay1Msg = fmt.Sprintf("Delay +1 压测 IC 悬崖式下跌 %.1f%%（疑似前视偏差/未来函数或单期微结构噪声）", *d1Drop*100)
			msgs = append(msgs, delay1Msg)
		} else if d1Drop != nil && *d1Drop >= 0.40 {
			delay1Msg = fmt.Sprintf("Delay +1 压测 IC 下跌 %.1f%%，对执行延迟较敏感", *d1Drop*100)
			msgs = append(msgs, delay1Msg)
		}

		openDrop := maxDropPtr(d0Open.RankICDropPct, d0Open.ICDropPct)
		if openDrop != nil && *openDrop >= 0.50 {
			nextOpenTriggered = true
			nextOpenMsg = fmt.Sprintf("next_open→next_open 下 IC 较 close→close 下跌 %.1f%%（疑似收盘价买卖价差反转幻觉或执行价敏感）", *openDrop*100)
			msgs = append(msgs, nextOpenMsg)
		}
	} else if baseIC.Periods > 0 {
		msgs = append(msgs, "基线 IC 统计显著性不足（|t| < 1.5 或 |IC| < 0.01），跳过延迟衰减红线判定")
	}

	return DelayStress{
		Delay0Close:       d0Close,
		Delay1Close:       d1Close,
		Delay0NextOpen:    d0Open,
		OpenCol:           openCol,
		Delay1Triggered:   delay1Triggered,
		NextOpenTriggered: nextOpenTriggered,
		Delay1Message:     delay1Msg,
		NextOpenMessage:   nextOpenMsg,
		Message:           strings.Join(msgs, "；"),
	}
}

func maxDropPtr(a, b *float64) *float64 {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if *a >= *b {
		return a
	}
	return b
}

// ---------------------------------------------------------------- 维度 3：参数邻域扰动扫描（±20%）

type paramScanInput struct {
	factorID      string
	factor        *factorexpr.Factor
	panel         *exec.Panel
	pad           int
	numTimes      int
	numSeries     int
	realPresent   [][]bool
	masked        map[string]map[exec.SeriesKey]map[int]bool
	baseParams    map[string]map[string]float64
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
}

func buildParamNeighborhoodValues(p factorexpr.Param, base float64) []float64 {
	mults := []float64{0.8, 0.9, 1.0, 1.1, 1.2}
	var cands []float64
	for _, m := range mults {
		var v float64
		switch {
		case m == 1.0:
			// 避免 base == 0 且区间极大导致 (m-1)*(Max-Min) 出现 0 * Inf = NaN。
			v = base
		case p.IsInt():
			v = math.Round(base * m)
		case base == 0:
			span := p.Max - p.Min
			if isFiniteFloat(span) {
				v = (m - 1.0) * span
			} else {
				v = base
			}
		default:
			v = base * m
		}
		if v < p.Min {
			v = p.Min
		}
		if v > p.Max {
			v = p.Max
		}
		if p.IsInt() {
			v = math.Round(v)
		}
		cands = append(cands, v)
	}
	dedup := dedupSortedFloats(cands)
	// 小整数窗口（如 3、4）按 ±20% 取整可能少于 3 个点，补齐 ±1 邻点以便仍能观察稳定性。
	if p.IsInt() && len(dedup) < 3 && p.Max > p.Min {
		for _, delta := range []float64{-1, 1} {
			v := base + delta
			if v >= p.Min && v <= p.Max {
				cands = append(cands, v)
			}
		}
		dedup = dedupSortedFloats(cands)
	}
	return dedup
}

func dedupSortedFloats(vals []float64) []float64 {
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	out := make([]float64, 0, len(cp))
	for _, v := range cp {
		if len(out) == 0 || math.Abs(v-out[len(out)-1]) > 1e-12 {
			out = append(out, v)
		}
	}
	return out
}

func runFactorParamScan(in paramScanInput) (map[string]ParamStress, error) {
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

	// 为该因子单独构建单因子 Program，直接复用只读 in.panel（exec.Run 按列名索引），消除多因子库 O(F^2) 重算。
	subInputs := []factorexpr.ProgramInput{programInputForFactor(in.factorID, in.factor)}
	subProgram, err := factorexpr.NewProgram(subInputs)
	if err != nil {
		return nil, err
	}

	baseICByCol := make(map[string]ICStats, len(baseColIdxs))
	baseLSByCol := make(map[string]*LongShortStats, len(baseColIdxs))
	for _, c := range baseColIdxs {
		colName := in.baseExecRes.Columns[c].Name
		sig := extractSignalGrid(in.baseExecRes, c, in.pad, in.numTimes, in.realPresent, in.masked)
		baseICByCol[colName] = computeCrossSectionIC(sig, in.retClose, in.tagBuckets, in.numTimes, in.nwLag)
		_, _, ls := computeQuantilesAndLongShort(sig, in.retClose, in.primaryBucket, in.series, in.numTimes, in.horizon, in.quantiles, in.horizonAnnual)
		baseLSByCol[colName] = ls
		resByCol[colName] = ParamStress{
			Params: make([]ParamNeighborhoodResult, 0, len(in.factor.Params)),
		}
	}

	factorBase := in.baseParams[in.factorID]
	for _, p := range in.factor.Params {
		baseVal := factorBase[p.Name]
		grid := buildParamNeighborhoodValues(p, baseVal)

		perColPoints := make(map[string][]ParamScanPoint, len(baseColIdxs))
		filteredCnt := 0
		for _, val := range grid {
			isBase := math.Abs(val-baseVal) <= 1e-12
			candMap := make(map[string]float64, len(factorBase))
			for k, v := range factorBase {
				candMap[k] = v
			}
			candMap[p.Name] = val
			if err := in.factor.CheckParams(candMap); err != nil {
				filteredCnt++
				continue
			}

			if isBase {
				for _, c := range baseColIdxs {
					colName := in.baseExecRes.Columns[c].Name
					ic := baseICByCol[colName]
					ls := baseLSByCol[colName]
					pt := ParamScanPoint{
						Value:      val,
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
					perColPoints[colName] = append(perColPoints[colName], pt)
				}
				continue
			}

			subRes, err := exec.Run(context.Background(), subProgram, in.panel, exec.Options{
				Start:       in.pad,
				End:         in.pad + in.numTimes - 1,
				Workers:     in.workers,
				Params:      buildExecParamMap(map[string]map[string]float64{in.factorID: candMap}, in.numSeries),
				PresentOnly: presentOnlyUniverses(subInputs),
			})
			if err != nil {
				return nil, err
			}
			for sc, meta := range subRes.Columns {
				colName := meta.Name
				sig := extractSignalGrid(subRes, sc, in.pad, in.numTimes, in.realPresent, in.masked)
				ic := computeCrossSectionIC(sig, in.retClose, in.tagBuckets, in.numTimes, in.nwLag)
				_, _, ls := computeQuantilesAndLongShort(sig, in.retClose, in.primaryBucket, in.series, in.numTimes, in.horizon, in.quantiles, in.horizonAnnual)
				pt := ParamScanPoint{
					Value:      val,
					ICMean:     ic.ICMean,
					RankICMean: ic.RankICMean,
					RankICIR:   ic.RankICIR,
				}
				if ls != nil {
					pt.LongShortSharpe = ls.Sharpe
					pt.AnnualizedReturn = ls.AnnualizedReturn
					pt.Bankrupt = ls.Bankrupt
				}
				perColPoints[colName] = append(perColPoints[colName], pt)
			}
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

func summarizeParamNeighborhood(
	paramName string,
	baseVal float64,
	pts []ParamScanPoint,
	filteredCnt int,
	baseIC ICStats,
	baseLS *LongShortStats,
	horizonAnnual float64,
) ParamNeighborhoodResult {
	out := ParamNeighborhoodResult{
		ParamName:     paramName,
		BaseValue:     baseVal,
		Points:        pts,
		FilteredCount: filteredCnt,
	}
	var baseSharpe, baseRankIC *float64
	var sharpes, rankICs []float64
	for _, pt := range pts {
		if pt.IsBase {
			baseSharpe = pt.LongShortSharpe
			baseRankIC = pt.RankICMean
		}
		if pt.LongShortSharpe != nil && isFiniteFloat(*pt.LongShortSharpe) {
			sharpes = append(sharpes, *pt.LongShortSharpe)
		}
		if pt.RankICMean != nil && isFiniteFloat(*pt.RankICMean) {
			rankICs = append(rankICs, *pt.RankICMean)
		}
	}
	if len(sharpes) > 0 {
		minV, maxV, sum := sharpes[0], sharpes[0], 0.0
		for _, v := range sharpes {
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
			sum += v
		}
		out.SharpeMin = perfmetrics.FinitePtr(minV)
		out.SharpeMax = perfmetrics.FinitePtr(maxV)
		out.SharpeMean = perfmetrics.FinitePtr(sum / float64(len(sharpes)))
		out.SharpeSpread = perfmetrics.FinitePtr(maxV - minV)
	}
	if len(rankICs) > 0 {
		minV, maxV, sum := rankICs[0], rankICs[0], 0.0
		for _, v := range rankICs {
			if v < minV {
				minV = v
			}
			if v > maxV {
				maxV = v
			}
			sum += v
		}
		out.RankICMin = perfmetrics.FinitePtr(minV)
		out.RankICMax = perfmetrics.FinitePtr(maxV)
		out.RankICMean = perfmetrics.FinitePtr(sum / float64(len(rankICs)))
	}

	if baseSharpe != nil && isFiniteFloat(*baseSharpe) && math.Abs(*baseSharpe) >= minBaselineAbsSharpe {
		maxDrop := 0.0
		hasNeighborDrop := false
		for _, pt := range pts {
			if pt.IsBase {
				continue
			}
			if pt.Bankrupt && baseLS != nil && !baseLS.Bankrupt {
				hasNeighborDrop = true
				if 1.0 > maxDrop {
					maxDrop = 1.0
				}
				continue
			}
			if drop := relativeMetricDrop(baseSharpe, pt.LongShortSharpe, minBaselineAbsSharpe); drop != nil {
				hasNeighborDrop = true
				if *drop > maxDrop {
					maxDrop = *drop
				}
			}
		}
		if hasNeighborDrop {
			out.MaxSharpeDropPct = perfmetrics.FinitePtr(maxDrop)
		}
	}

	var reasons []string
	baseSharpeSig := baseLS != nil && !baseLS.Bankrupt && isSharpeBaselineSignificant(baseSharpe, baseLS.ElapsedPeriods, horizonAnnual)
	baseRankICSig := isRankICBaselineSignificant(baseIC)

	// 只要基线未爆仓，邻域参数出现爆仓一律计数并告警（不受基线 |t| 门槛屏蔽）。
	if baseLS != nil && !baseLS.Bankrupt {
		for _, pt := range pts {
			if !pt.IsBase && pt.Bankrupt {
				out.BankruptCount++
			}
		}
		if out.BankruptCount > 0 {
			out.Triggered = true
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域内有 %d 个取值多空爆仓", paramName, out.BankruptCount))
		}
	}

	if baseSharpeSig {
		for _, pt := range pts {
			if pt.IsBase || pt.Bankrupt || pt.LongShortSharpe == nil {
				continue
			}
			if (*baseSharpe > 0 && *pt.LongShortSharpe <= 0) || (*baseSharpe < 0 && *pt.LongShortSharpe >= 0) {
				out.SignFlipCount++
			}
		}
		if out.SignFlipCount > 0 {
			out.Triggered = true
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域内有 %d 个取值夏普变号", paramName, out.SignFlipCount))
		} else if out.SharpeMin != nil && *baseSharpe > 0 && (*baseSharpe-*out.SharpeMin) / *baseSharpe > 0.50 {
			out.Triggered = true
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域最低夏普 %.2f 较基线 %.2f 回落超 50%%", paramName, *out.SharpeMin, *baseSharpe))
		} else if out.SharpeMax != nil && *baseSharpe < 0 && (math.Abs(*baseSharpe)-math.Abs(*out.SharpeMax))/math.Abs(*baseSharpe) > 0.50 {
			out.Triggered = true
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域夏普幅度较基线回落超 50%%", paramName))
		}
	}

	if baseRankICSig && baseRankIC != nil {
		collapsedCnt := 0
		for _, pt := range pts {
			if pt.IsBase {
				continue
			}
			if pt.RankICMean == nil {
				collapsedCnt++
				continue
			}
			if (*baseRankIC > 0 && *pt.RankICMean <= 0) || (*baseRankIC < 0 && *pt.RankICMean >= 0) {
				out.RankICSignFlipCount++
			}
		}
		if out.RankICSignFlipCount > 0 {
			out.Triggered = true
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域内有 %d 个取值 RankIC 变号", paramName, out.RankICSignFlipCount))
		}
		if collapsedCnt > 0 {
			out.Triggered = true
			reasons = append(reasons, fmt.Sprintf("参数 %s 邻域内有 %d 个取值退化为常值/无有效 RankIC", paramName, collapsedCnt))
		}
	}

	if filteredCnt > 0 {
		reasons = append(reasons, fmt.Sprintf("因参数联合约束已跳过 %d 个非法邻点", filteredCnt))
	}
	out.Message = strings.Join(reasons, "；")
	return out
}

// ---------------------------------------------------------------- 维度 4：Sub-universe 流动性收缩压测

func maskSignalByTopLiquidity(
	sig [][]float64,
	realPresent [][]bool,
	trailingLiq [][]float64,
	tagBuckets [][]int,
	series []exec.SeriesKey,
	numTimes int,
	topRatio float64,
) [][]float64 {
	numSeries := len(sig)
	masked := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		masked[s] = make([]float64, numTimes)
		for t := 0; t < numTimes; t++ {
			masked[s][t] = math.NaN()
		}
	}
	type liqEntry struct {
		s   int
		sub string
		liq float64
	}
	var items []liqEntry
	for t := 0; t < numTimes; t++ {
		for _, bucket := range tagBuckets {
			items = items[:0]
			for _, s := range bucket {
				if !realPresent[s][t] {
					continue
				}
				lv := trailingLiq[s][t]
				if !isFiniteFloat(lv) || lv < 0 {
					continue
				}
				items = append(items, liqEntry{s: s, sub: series[s].Subject, liq: lv})
			}
			if len(items) == 0 {
				continue
			}
			sort.Slice(items, func(i, j int) bool {
				if items[i].liq != items[j].liq {
					return items[i].liq > items[j].liq
				}
				return items[i].sub < items[j].sub
			})
			// 全为 0 成交的时刻无流动性区分度，避免按字母序误选。
			if items[0].liq <= 0 {
				continue
			}
			keep := int(math.Ceil(float64(len(items)) * topRatio))
			if keep < 1 {
				keep = 1
			}
			if keep > len(items) {
				keep = len(items)
			}
			for i := 0; i < keep; i++ {
				s := items[i].s
				masked[s][t] = sig[s][t]
			}
		}
	}
	return masked
}

func averageValidSignalUniverse(sig [][]float64, bucket []int, numTimes int) float64 {
	total, periods := 0, 0
	for t := 0; t < numTimes; t++ {
		cnt := 0
		for _, s := range bucket {
			if !math.IsNaN(sig[s][t]) {
				cnt++
			}
		}
		if cnt > 0 {
			total += cnt
			periods++
		}
	}
	if periods == 0 {
		return 0
	}
	return float64(total) / float64(periods)
}

// subUniverseSharpeDropThreshold 按广度平方根折算（1 - 0.75·√ratio，对齐 BRAIN sub-universe 口径）：
// 标的数缩减至 ratio 倍时理论夏普自然按 √ratio 缩放（Top 50% 阈值约 47.0%，Top 30% 阈值约 58.9%），避免健康因子误报红线。
func subUniverseSharpeDropThreshold(ratio float64) float64 {
	return 1.0 - float64(0.75*math.Sqrt(ratio))
}

func evaluateSubUniverseStress(
	sig [][]float64,
	realPresent [][]bool,
	trailingLiq [][]float64,
	liqMetric string,
	liqWindow int,
	retClose [][]float64,
	baseIC ICStats,
	baseLS *LongShortStats,
	tagBuckets [][]int,
	primaryBucket []int,
	series []exec.SeriesKey,
	numTimes, h, quantiles, nwLag int,
	horizonAnnual float64,
) SubUniverseStress {
	if trailingLiq == nil {
		return SubUniverseStress{
			SkippedReason: "输入数据缺少有效流动性/市值列（可用 --liquidity-col 指定）",
		}
	}
	var baseSharpe *float64
	baseSharpeSig := false
	if baseLS != nil && !baseLS.Bankrupt {
		baseSharpe = baseLS.Sharpe
		baseSharpeSig = isSharpeBaselineSignificant(baseLS.Sharpe, baseLS.ElapsedPeriods, horizonAnnual)
	}
	baseICSig := isRankICBaselineSignificant(baseIC)

	fullTier := SubUniverseTier{
		Name:            "full",
		Label:           "全池（100%）",
		TopRatio:        1.0,
		AvgUniverseSize: averageValidSignalUniverse(sig, primaryBucket, numTimes),
		IC:              baseIC,
		LongShort:       baseLS,
	}
	tiers := []SubUniverseTier{fullTier}

	var reasons []string
	triggered := false
	for _, spec := range []struct {
		name  string
		label string
		ratio float64
	}{
		{"top_50pct", "高流动性 Top 50%", 0.50},
		{"top_30pct", "高流动性 Top 30%", 0.30},
	} {
		subSig := maskSignalByTopLiquidity(sig, realPresent, trailingLiq, tagBuckets, series, numTimes, spec.ratio)
		avgSize := averageValidSignalUniverse(subSig, primaryBucket, numTimes)
		subIC := computeCrossSectionIC(subSig, retClose, tagBuckets, numTimes, nwLag)
		_, _, subLS := computeQuantilesAndLongShort(subSig, retClose, primaryBucket, series, numTimes, h, quantiles, horizonAnnual)
		var subSharpe *float64
		if subLS != nil {
			subSharpe = subLS.Sharpe
		}
		threshold := subUniverseSharpeDropThreshold(spec.ratio)
		sharpeDrop := relativeMetricDrop(baseSharpe, subSharpe, minBaselineAbsSharpe)
		ricDrop := relativeMetricDrop(baseIC.RankICMean, subIC.RankICMean, minBaselineAbsIC)

		note := ""
		if subLS == nil {
			if avgSize < float64(quantiles) {
				note = fmt.Sprintf("有效标的均值 %.1f 不足分层组数 %d，按 RankIC 评估", avgSize, quantiles)
			} else {
				note = "有效多空换仓样本不足，按 RankIC 评估"
			}
		}

		tiers = append(tiers, SubUniverseTier{
			Name:                spec.name,
			Label:               spec.label,
			TopRatio:            spec.ratio,
			AvgUniverseSize:     avgSize,
			IC:                  subIC,
			LongShort:           subLS,
			SharpeDropPct:       sharpeDrop,
			SharpeDropThreshold: threshold,
			RankICDropPct:       ricDrop,
			UnavailableNote:     note,
		})

		// 1) 只要基线未爆仓，子池爆仓一律无条件触发红线（与维度 1/3 统一，不受 |t| 门槛屏蔽）；
		// 2) 基线夏普显著且子池可分层时，按广度折算红线判定；
		// 3) 其余情形下若基线 RankIC 显著（含子池不足分层或基线夏普 |t|<1.5），回退按 RankIC 衰减或退化常值判定，消除逻辑死区。
		if baseLS != nil && !baseLS.Bankrupt && subLS != nil && subLS.Bankrupt {
			triggered = true
			reasons = append(reasons, fmt.Sprintf("%s 多空组合爆仓（权益归零）", spec.label))
		} else if baseSharpeSig && subLS != nil {
			if sharpeDrop != nil && *sharpeDrop > threshold {
				triggered = true
				reasons = append(reasons, fmt.Sprintf("%s 夏普回落 %.1f%%（超广度折算红线 %.1f%%）", spec.label, *sharpeDrop*100, threshold*100))
			}
		} else if baseICSig {
			prefix := spec.label
			if subLS == nil {
				prefix += " 标的不足分层且"
			}
			if ricDrop != nil && *ricDrop > 0.50 {
				triggered = true
				reasons = append(reasons, fmt.Sprintf("%s RankIC 回落 %.1f%%", prefix, *ricDrop*100))
			} else if subIC.Periods == 0 && countAlignedFinitePairs(subSig, retClose, tagBuckets, numTimes) > 0 {
				triggered = true
				reasons = append(reasons, fmt.Sprintf("%s 子池信号退化为常值", spec.label))
			}
		}
	}

	msg := ""
	if triggered {
		msg = fmt.Sprintf("流动性收缩后绩效大幅衰减（%s），疑似收益过度依赖微盘/低流动性标的", strings.Join(reasons, "；"))
	} else if !baseSharpeSig && !baseICSig && baseIC.Periods > 0 {
		msg = "基线统计显著性不足（|t| < 1.5），跳过流动性收缩红线判定"
	}
	return SubUniverseStress{
		LiquidityMetric: liqMetric,
		LiquidityWindow: liqWindow,
		Tiers:           tiers,
		Triggered:       triggered,
		Message:         msg,
	}
}

// ---------------------------------------------------------------- 维度 5：分组中性化切换测试

// countAlignedFinitePairs 统计在 tagBuckets 内至少满足 minCrossSectionForIC 对有限 (sig, ret) 观测的期数，
// 用于区分“组/桶样本不足”与“中性化后全截面信号方差归零（100% 被分组吸收）”。
func countAlignedFinitePairs(sig, ret [][]float64, tagBuckets [][]int, numTimes int) int {
	periods := 0
	for t := 0; t < numTimes; t++ {
		hasDay := false
		for _, bucket := range tagBuckets {
			cnt := 0
			for _, s := range bucket {
				if isFiniteFloat(sig[s][t]) && isFiniteFloat(ret[s][t]) {
					cnt++
				}
			}
			if cnt >= minCrossSectionForIC {
				hasDay = true
				break
			}
		}
		if hasDay {
			periods++
		}
	}
	return periods
}

// neutralizeByStringGroup 严格按 t 时刻已知信号与分组在各组内去均值（组内有效信号 < 2 时置 NaN，无前视偏差）。
func neutralizeByStringGroup(sig [][]float64, groupGrid [][]string, tagBuckets [][]int, numTimes int) [][]float64 {
	numSeries := len(sig)
	out := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		out[s] = make([]float64, numTimes)
		for t := 0; t < numTimes; t++ {
			out[s][t] = math.NaN()
		}
	}
	for t := 0; t < numTimes; t++ {
		for _, bucket := range tagBuckets {
			sumByG := make(map[string]float64)
			cntByG := make(map[string]int)
			for _, s := range bucket {
				fv := sig[s][t]
				g := groupGrid[s][t]
				if math.IsNaN(fv) || g == "" {
					continue
				}
				sumByG[g] += fv
				cntByG[g]++
			}
			for _, s := range bucket {
				fv := sig[s][t]
				g := groupGrid[s][t]
				if math.IsNaN(fv) || g == "" || cntByG[g] < 2 {
					continue
				}
				mean := sumByG[g] / float64(cntByG[g])
				resid := fv - mean
				// 消除十进制小数除不尽带来的浮点末位残差，避免 Spearman 对 1e-18 噪声排序算出虚假 RankIC。
				if math.Abs(resid) <= perfmetrics.ZeroStdEps*math.Max(math.Abs(fv), math.Abs(mean)) {
					resid = 0
				}
				out[s][t] = resid
			}
		}
	}
	return out
}

// neutralizeBySizeBuckets 严格按 t 时刻已知市值/规模将标的分为至多 numBuckets 桶并在桶内去均值（无前视偏差），
// 返回中性化信号矩阵与实际使用的最大分桶数。
func neutralizeBySizeBuckets(sig, sizeGrid [][]float64, tagBuckets [][]int, series []exec.SeriesKey, numTimes, numBuckets int) ([][]float64, int) {
	numSeries := len(sig)
	out := make([][]float64, numSeries)
	for s := 0; s < numSeries; s++ {
		out[s] = make([]float64, numTimes)
		for t := 0; t < numTimes; t++ {
			out[s][t] = math.NaN()
		}
	}
	type entry struct {
		s    int
		sub  string
		size float64
		val  float64
	}
	var items []entry
	maxActualBuckets := 0
	for t := 0; t < numTimes; t++ {
		for _, bucket := range tagBuckets {
			items = items[:0]
			for _, s := range bucket {
				fv := sig[s][t]
				sz := sizeGrid[s][t]
				if math.IsNaN(fv) || !isFiniteFloat(sz) || sz <= 0 {
					continue
				}
				items = append(items, entry{s: s, sub: series[s].Subject, size: sz, val: fv})
			}
			n := len(items)
			if n < 4 {
				continue
			}
			bCnt := numBuckets
			if n/2 < bCnt {
				bCnt = n / 2
			}
			if bCnt < 2 {
				continue
			}
			if bCnt > maxActualBuckets {
				maxActualBuckets = bCnt
			}
			sort.Slice(items, func(i, j int) bool {
				if items[i].size != items[j].size {
					return items[i].size < items[j].size
				}
				return items[i].sub < items[j].sub
			})
			for b := 0; b < bCnt; b++ {
				lo := b * n / bCnt
				hi := (b + 1) * n / bCnt
				if hi-lo < 2 {
					continue
				}
				sum := 0.0
				for i := lo; i < hi; i++ {
					sum += items[i].val
				}
				mean := sum / float64(hi-lo)
				for i := lo; i < hi; i++ {
					val := items[i].val
					resid := val - mean
					if math.Abs(resid) <= perfmetrics.ZeroStdEps*math.Max(math.Abs(val), math.Abs(mean)) {
						resid = 0
					}
					out[items[i].s][t] = resid
				}
			}
		}
	}
	return out, maxActualBuckets
}

func evaluateNeutralizationStress(
	sig [][]float64,
	groupGrid [][]string,
	groupCol string,
	sizeGrid [][]float64,
	capMetric string,
	retClose [][]float64,
	baseIC ICStats,
	baseLS *LongShortStats,
	tagBuckets [][]int,
	primaryBucket []int,
	series []exec.SeriesKey,
	numTimes, h, quantiles, nwLag int,
	horizonAnnual float64,
) NeutralizationStress {
	var baseSharpe *float64
	if baseLS != nil {
		baseSharpe = baseLS.Sharpe
	}
	baseICSig := isRankICBaselineSignificant(baseIC)
	modes := []NeutralizationModeResult{
		{
			Mode:      "none",
			Label:     "无中性化（原始截面）",
			IC:        baseIC,
			LongShort: baseLS,
		},
	}

	var reasons []string
	triggered := false

	// 行业/分组中性化
	if groupGrid != nil {
		indSig := neutralizeByStringGroup(sig, groupGrid, tagBuckets, numTimes)
		alignedPeriods := countAlignedFinitePairs(indSig, retClose, tagBuckets, numTimes)
		indIC := computeCrossSectionIC(indSig, retClose, tagBuckets, numTimes, nwLag)
		_, _, indLS := computeQuantilesAndLongShort(indSig, retClose, primaryBucket, series, numTimes, h, quantiles, horizonAnnual)
		var indSharpe *float64
		if indLS != nil {
			indSharpe = indLS.Sharpe
		}
		ricDrop := relativeMetricDrop(baseIC.RankICMean, indIC.RankICMean, minBaselineAbsIC)
		sDrop := relativeMetricDrop(baseSharpe, indSharpe, minBaselineAbsSharpe)
		note := ""
		if alignedPeriods == 0 {
			note = fmt.Sprintf("分组列 %s 缺少有效多标的分组，无法评估行业中性化", groupCol)
		} else if indIC.Periods == 0 {
			note = "组内去均值后截面信号方差归零（100% 信号被行业分组吸收）"
			if baseICSig {
				ricDrop = perfmetrics.FinitePtr(1.0)
				triggered = true
				reasons = append(reasons, fmt.Sprintf("行业中性化（%s）后截面信号方差归零（100%% 信号被分组吸收）", groupCol))
			}
		} else if baseICSig && ricDrop != nil && *ricDrop > 0.50 {
			triggered = true
			reasons = append(reasons, fmt.Sprintf("行业中性化（%s）后 RankIC 衰减 %.1f%%", groupCol, *ricDrop*100))
		}
		modes = append(modes, NeutralizationModeResult{
			Mode:          "industry",
			Label:         "行业/分组中性化",
			Basis:         groupCol,
			IC:            indIC,
			LongShort:     indLS,
			RankICDropPct: ricDrop,
			SharpeDropPct: sDrop,
			SkippedReason: note,
		})
	} else {
		modes = append(modes, NeutralizationModeResult{
			Mode:          "industry",
			Label:         "行业/分组中性化",
			SkippedReason: "未指定 --group-col",
		})
	}

	// 市值/规模分桶中性化
	if sizeGrid != nil {
		szSig, actualBuckets := neutralizeBySizeBuckets(sig, sizeGrid, tagBuckets, series, numTimes, sizeNeutralBucketCount)
		bucketLabel := "规模分桶中性化"
		if actualBuckets > 0 {
			bucketLabel = fmt.Sprintf("规模分桶中性化（%d 桶）", actualBuckets)
		}
		alignedPeriods := countAlignedFinitePairs(szSig, retClose, tagBuckets, numTimes)
		szIC := computeCrossSectionIC(szSig, retClose, tagBuckets, numTimes, nwLag)
		_, _, szLS := computeQuantilesAndLongShort(szSig, retClose, primaryBucket, series, numTimes, h, quantiles, horizonAnnual)
		var szSharpe *float64
		if szLS != nil {
			szSharpe = szLS.Sharpe
		}
		ricDrop := relativeMetricDrop(baseIC.RankICMean, szIC.RankICMean, minBaselineAbsIC)
		sDrop := relativeMetricDrop(baseSharpe, szSharpe, minBaselineAbsSharpe)
		note := ""
		if alignedPeriods == 0 {
			note = "有效规模标的不足（至少需 4 只），无法评估规模分桶中性化"
		} else if szIC.Periods == 0 {
			note = "规模分桶去均值后截面信号方差归零（100% 信号被规模分桶吸收）"
			if baseICSig {
				ricDrop = perfmetrics.FinitePtr(1.0)
				triggered = true
				reasons = append(reasons, fmt.Sprintf("规模分桶中性化（%s）后截面信号方差归零（100%% 信号被规模分桶吸收）", capMetric))
			}
		} else if baseICSig && ricDrop != nil && *ricDrop > 0.50 {
			triggered = true
			reasons = append(reasons, fmt.Sprintf("规模分桶中性化（%s）后 RankIC 衰减 %.1f%%", capMetric, *ricDrop*100))
		}
		modes = append(modes, NeutralizationModeResult{
			Mode:          "size_bucket",
			Label:         bucketLabel,
			Basis:         capMetric,
			IC:            szIC,
			LongShort:     szLS,
			RankICDropPct: ricDrop,
			SharpeDropPct: sDrop,
			SkippedReason: note,
		})
	} else {
		modes = append(modes, NeutralizationModeResult{
			Mode:          "size_bucket",
			Label:         "规模分桶中性化",
			SkippedReason: "输入数据缺少有效市值与流动性列（可用 --cap-col 指定）",
		})
	}

	msg := ""
	if triggered {
		msg = fmt.Sprintf("分组中性化后信号显著衰减（%s），疑似暴露了行业或市值风格 Beta", strings.Join(reasons, "；"))
	} else if !baseICSig && baseIC.Periods > 0 {
		msg = "基线 RankIC 统计显著性不足（|t| < 1.5），跳过中性化衰减告警"
	}
	return NeutralizationStress{
		Modes:     modes,
		Triggered: triggered,
		Message:   msg,
	}
}

// ---------------------------------------------------------------- 维度 6：本地 JSONL 试验日志读写

type trialLogState struct {
	counts       map[string]int
	fingerprints map[string]bool
}

func factorDefinitionHashShort(f *factorexpr.Factor) string {
	sum := sha256.Sum256([]byte(factorexpr.ExprVersion + "\n" + f.CanonicalText()))
	return fmt.Sprintf("%x", sum[:8])
}

func stressConfigHash(from, to string, quantiles int, seriesTag, priceCol, adjCol string, observedGrid, fillGaps bool) string {
	payload := strings.Join([]string{
		strings.TrimSpace(from),
		strings.TrimSpace(to),
		strconv.Itoa(quantiles),
		strings.TrimSpace(seriesTag),
		strings.TrimSpace(priceCol),
		strings.TrimSpace(adjCol),
		strconv.FormatBool(observedGrid),
		strconv.FormatBool(fillGaps),
	}, "\x00")
	sum := sha256.Sum256([]byte(payload))
	return fmt.Sprintf("%x", sum[:8])
}

func trialFingerprint(ideaID, factorID, outputName, defHash, configHash string, params map[string]float64, input, freq string, horizon int) string {
	var pParts []string
	if len(params) > 0 {
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			pParts = append(pParts, k+"="+strconv.FormatFloat(params[k], 'g', -1, 64))
		}
	}
	return strings.Join([]string{
		ideaID,
		factorID,
		outputName,
		defHash,
		configHash,
		strings.Join(pParts, ","),
		input,
		freq,
		strconv.Itoa(horizon),
	}, "\x00")
}

func readTrialLogState(path string) (trialLogState, error) {
	state := trialLogState{
		counts:       make(map[string]int),
		fingerprints: make(map[string]bool),
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return trialLogState{}, fmt.Errorf("打开试验日志 %s 失败：%w", path, err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if line == "null" || !strings.HasPrefix(line, "{") {
			return trialLogState{}, fmt.Errorf("解析试验日志 %s 第 %d 行失败：必须为 JSON 对象", path, lineNo)
		}
		var rec TrialRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return trialLogState{}, fmt.Errorf("解析试验日志 %s 第 %d 行失败：%w", path, lineNo, err)
		}
		if strings.TrimSpace(rec.IdeaID) == "" {
			return trialLogState{}, fmt.Errorf("解析试验日志 %s 第 %d 行失败：缺少有效的 idea_id 字段", path, lineNo)
		}
		state.counts[rec.IdeaID]++
		fp := trialFingerprint(rec.IdeaID, rec.FactorID, rec.OutputName, rec.DefinitionHash, rec.ConfigHash, rec.Params, rec.Input, rec.Freq, rec.Horizon)
		state.fingerprints[fp] = true
	}
	if err := scanner.Err(); err != nil {
		return trialLogState{}, fmt.Errorf("读取试验日志 %s 失败：%w", path, err)
	}
	return state, nil
}

func appendTrialLogRecords(path string, records []TrialRecord) (retErr error) {
	if len(records) == 0 {
		return nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建试验日志目录失败：%w", err)
		}
	}

	// 检查已有非空文件末尾是否缺换行符，避免追加的新 JSONL 记录拼接到上一行尾部导致试验日志损坏。
	needLeadingNewline := false
	if st, err := os.Stat(path); err == nil && st.Size() > 0 {
		rf, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("检查试验日志 %s 末尾换行失败：%w", path, err)
		}
		var last [1]byte
		_, seekErr := rf.ReadAt(last[:], st.Size()-1)
		_ = rf.Close()
		if seekErr != nil {
			return fmt.Errorf("检查试验日志 %s 末尾字节失败：%w", path, seekErr)
		}
		if last[0] != '\n' {
			needLeadingNewline = true
		}
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("写入试验日志 %s 失败：%w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); retErr == nil && closeErr != nil {
			retErr = fmt.Errorf("关闭试验日志 %s 失败：%w", path, closeErr)
		}
	}()
	if needLeadingNewline {
		if _, err := file.Write([]byte{'\n'}); err != nil {
			return fmt.Errorf("补齐试验日志 %s 末尾换行失败：%w", path, err)
		}
	}
	for _, rec := range records {
		raw, err := json.Marshal(rec)
		if err != nil {
			return fmt.Errorf("序列化试验记录失败：%w", err)
		}
		raw = append(raw, '\n')
		if _, err := file.Write(raw); err != nil {
			return fmt.Errorf("追加试验日志 %s 失败：%w", path, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------- 输出渲染（Markdown / JSON）

func writeStressOutput(res StressResult, format, outputPath string, out io.Writer) (retErr error) {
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
	if format == "json" {
		enc := json.NewEncoder(writer)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	return writeStressMarkdown(res, writer)
}

func writeStressMarkdown(res StressResult, out io.Writer) error {
	if _, err := fmt.Fprintln(out, "# 离线因子鲁棒性压力测试报告（六维质检 + Deflated Sharpe）"); err != nil {
		return err
	}
	if len(res.Warnings) > 0 {
		if _, err := fmt.Fprintln(out, "\n## 红线与注意事项"); err != nil {
			return err
		}
		for _, w := range res.Warnings {
			if _, err := fmt.Fprintf(out, "- %s\n", w); err != nil {
				return err
			}
		}
	}

	gridText := "等距网格"
	if res.ObservedGrid {
		gridText = "观测交易时刻网格"
	}
	fillText := "开启（对齐生产 seriesstore）"
	if !res.FillGaps {
		fillText = "关闭（旧空洞屏蔽）"
	}
	if _, err := fmt.Fprintf(out, "\n- **输入**：`%s`（%d 文件，%d 期 × %d 序列，%s → %s）\n", res.Input, res.FilesRead, res.Periods, res.Series, res.StartTime, res.EndTime); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "- **口径**：频率 `%s` · 前瞻期 `H=%d` · %s · 缺期填充：%s · 价格列 `%s`", res.Freq, res.Horizon, gridText, fillText, res.PriceCol); err != nil {
		return err
	}
	if res.OpenCol != "" {
		if _, err := fmt.Fprintf(out, " · 开盘列 `%s`", res.OpenCol); err != nil {
			return err
		}
	}
	if res.AdjCol != "" {
		if _, err := fmt.Fprintf(out, " · 复权列 `%s`", res.AdjCol); err != nil {
			return err
		}
	}
	if res.GroupCol != "" {
		if _, err := fmt.Fprintf(out, " · 分组列 `%s`", res.GroupCol); err != nil {
			return err
		}
	}
	if res.LiquidityMetric != "" {
		if _, err := fmt.Fprintf(out, " · 流动性 `%s`", res.LiquidityMetric); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(out, " · 分层 %d 组\n", res.Quantiles); err != nil {
		return err
	}

	for _, f := range res.Factors {
		if _, err := fmt.Fprintf(out, "\n## 因子 `%s`（输出列 `%s` · 有效覆盖 %.1f%%）\n", f.FactorID, f.OutputName, f.CoverageRatio*100); err != nil {
			return err
		}
		if len(f.Alerts) > 0 {
			if _, err := fmt.Fprintln(out, "\n### 触发告警"); err != nil {
				return err
			}
			for _, a := range f.Alerts {
				tag := "【关注】"
				if a.Level == "red" {
					tag = "【红线告警】"
				}
				if _, err := fmt.Fprintf(out, "- %s（`%s`）%s\n", tag, a.Dimension, a.Message); err != nil {
					return err
				}
			}
		}

		// 1. 去量级压测
		if _, err := fmt.Fprint(out, "\n### 1. 去量级压测（`rank` / `sign` 变体，1x 连续信号配权）\n\n"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| 变体 | IC 均值 | RankIC 均值 | 组合年化 | 组合夏普 | 相对原始夏普变化 | 平均单标的最大权重 |"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- | --- |"); err != nil {
			return err
		}
		for _, v := range f.DeMagnitude.Variants {
			ann, sharpe, drop, maxW := "—", "—", "—", "—"
			if v.Portfolio != nil {
				ann = fmtPctFixedPtr(v.Portfolio.AnnualizedReturn, 2)
				sharpe = fmtFixedPtr(v.Portfolio.Sharpe, 2)
				if v.Portfolio.Bankrupt {
					sharpe = "爆仓"
				}
				if v.Portfolio.SharpeDropVsRawPct != nil {
					drop = fmt.Sprintf("%+.1f%%", -*v.Portfolio.SharpeDropVsRawPct*100)
				}
				maxW = fmtPctFixedPtr(v.Portfolio.MaxAbsWeightMean, 1)
			}
			if _, err := fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n",
				v.Label, fmtFixedPtr(v.IC.ICMean, 4), fmtFixedPtr(v.IC.RankICMean, 4), ann, sharpe, drop, maxW); err != nil {
				return err
			}
		}
		if f.DeMagnitude.Message != "" {
			if _, err := fmt.Fprintf(out, "\n> %s\n", f.DeMagnitude.Message); err != nil {
				return err
			}
		}

		// 2. 未来函数延迟探测
		if _, err := fmt.Fprint(out, "\n### 2. 未来函数延迟探测（Delay +1 与 `next_open→next_open`）\n\n"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| 口径 | IC 均值 | RankIC 均值 | RankIC 衰减 | 多空夏普 | 说明 |"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- |"); err != nil {
			return err
		}
		for _, pt := range []DelayProbePoint{f.Delay.Delay0Close, f.Delay.Delay1Close, f.Delay.Delay0NextOpen} {
			lsSharpe := "—"
			if pt.LongShort != nil {
				lsSharpe = fmtFixedPtr(pt.LongShort.Sharpe, 2)
				if pt.LongShort.Bankrupt {
					lsSharpe = "爆仓"
				}
			}
			drop := "—"
			if pt.RankICDropPct != nil {
				drop = fmt.Sprintf("%.1f%%", *pt.RankICDropPct*100)
			}
			note := pt.UnavailableNote
			if note == "" {
				note = "—"
			}
			if _, err := fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s |\n",
				pt.Label, fmtFixedPtr(pt.IC.ICMean, 4), fmtFixedPtr(pt.IC.RankICMean, 4), drop, lsSharpe, note); err != nil {
				return err
			}
		}
		if f.Delay.Message != "" {
			if _, err := fmt.Fprintf(out, "\n> %s\n", f.Delay.Message); err != nil {
				return err
			}
		}

		// 3. 参数邻域扰动扫描
		if _, err := fmt.Fprint(out, "\n### 3. 参数邻域扰动扫描（±20%）\n\n"); err != nil {
			return err
		}
		if f.ParamScan.SkippedReason != "" {
			if _, err := fmt.Fprintf(out, "- %s\n", f.ParamScan.SkippedReason); err != nil {
				return err
			}
		} else {
			for _, pr := range f.ParamScan.Params {
				if len(pr.Points) == 0 {
					if _, err := fmt.Fprintf(out, "- **参数 `%s`**（基线 `%g`）：尖峰告警 `%v` · 最大夏普回落 `%s` · 夏普变号 `%d` 次 · 爆仓 `%d` 次（邻域各点明文已隐去）\n",
						pr.ParamName, pr.BaseValue, pr.Triggered, fmtPctFixedPtr(pr.MaxSharpeDropPct, 1), pr.SignFlipCount, pr.BankruptCount); err != nil {
						return err
					}
					if pr.Message != "" {
						if _, err := fmt.Fprintf(out, "\n> %s\n", pr.Message); err != nil {
							return err
						}
					}
					if _, err := fmt.Fprintln(out); err != nil {
						return err
					}
					continue
				}
				if _, err := fmt.Fprintf(out, "- **参数 `%s`**（基线 `%g`）：邻域夏普 最小 `%s` · 均值 `%s` · 最大 `%s` · 极差 `%s` · 夏普变号 `%d` 次 · 爆仓 `%d` 次\n\n",
					pr.ParamName, pr.BaseValue,
					fmtFixedPtr(pr.SharpeMin, 2), fmtFixedPtr(pr.SharpeMean, 2), fmtFixedPtr(pr.SharpeMax, 2), fmtFixedPtr(pr.SharpeSpread, 2),
					pr.SignFlipCount, pr.BankruptCount); err != nil {
					return err
				}
				if _, err := fmt.Fprintln(out, "| 参数值 | 基线 | IC 均值 | RankIC 均值 | RankICIR | 多空夏普 | 多空年化 |"); err != nil {
					return err
				}
				if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- | --- |"); err != nil {
					return err
				}
				for _, pt := range pr.Points {
					baseMark := ""
					if pt.IsBase {
						baseMark = "是"
					}
					sh := fmtFixedPtr(pt.LongShortSharpe, 2)
					if pt.Bankrupt {
						sh = "爆仓"
					}
					if _, err := fmt.Fprintf(out, "| %g | %s | %s | %s | %s | %s | %s |\n",
						pt.Value, baseMark, fmtFixedPtr(pt.ICMean, 4), fmtFixedPtr(pt.RankICMean, 4), fmtFixedPtr(pt.RankICIR, 3),
						sh, fmtPctFixedPtr(pt.AnnualizedReturn, 2)); err != nil {
						return err
					}
				}
				if pr.Message != "" {
					if _, err := fmt.Fprintf(out, "\n> %s\n", pr.Message); err != nil {
						return err
					}
				}
				if _, err := fmt.Fprintln(out); err != nil {
					return err
				}
			}
		}

		// 4. Sub-universe 流动性收缩压测
		if _, err := fmt.Fprint(out, "### 4. Sub-universe 流动性收缩压测\n\n"); err != nil {
			return err
		}
		if f.SubUniverse.SkippedReason != "" {
			if _, err := fmt.Fprintf(out, "- %s\n", f.SubUniverse.SkippedReason); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(out, "- 流动性指标：`%s`（滚动 %d 期均值，含真实 0 成交，严格仅用历史数据）\n\n", f.SubUniverse.LiquidityMetric, f.SubUniverse.LiquidityWindow); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, "| 标的池层级 | 平均标的数 | IC 均值 | RankIC 均值 | 多空夏普 | 相对全池夏普回落 | 广度折算红线 | 说明 |"); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- | --- | --- |"); err != nil {
				return err
			}
			for _, tier := range f.SubUniverse.Tiers {
				lsSharpe := "—"
				if tier.LongShort != nil {
					lsSharpe = fmtFixedPtr(tier.LongShort.Sharpe, 2)
					if tier.LongShort.Bankrupt {
						lsSharpe = "爆仓"
					}
				}
				drop := "—"
				if tier.SharpeDropPct != nil {
					drop = fmt.Sprintf("%.1f%%", *tier.SharpeDropPct*100)
				}
				th := "—"
				if tier.SharpeDropThreshold > 0 {
					th = fmt.Sprintf("%.1f%%", tier.SharpeDropThreshold*100)
				}
				note := tier.UnavailableNote
				if note == "" {
					note = "—"
				}
				if _, err := fmt.Fprintf(out, "| %s | %.1f | %s | %s | %s | %s | %s | %s |\n",
					tier.Label, tier.AvgUniverseSize, fmtFixedPtr(tier.IC.ICMean, 4), fmtFixedPtr(tier.IC.RankICMean, 4), lsSharpe, drop, th, note); err != nil {
					return err
				}
			}
			if f.SubUniverse.Message != "" {
				if _, err := fmt.Fprintf(out, "\n> %s\n", f.SubUniverse.Message); err != nil {
					return err
				}
			}
		}

		// 5. 分组中性化切换测试
		if _, err := fmt.Fprint(out, "\n### 5. 分组中性化切换测试\n\n"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| 中性化模式 | 依据列 | IC 均值 | RankIC 均值 | RankIC 衰减 | 多空夏普 | 说明 |"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- | --- |"); err != nil {
			return err
		}
		for _, m := range f.Neutralization.Modes {
			basis := m.Basis
			if basis == "" {
				basis = "—"
			}
			lsSharpe := "—"
			if m.LongShort != nil {
				lsSharpe = fmtFixedPtr(m.LongShort.Sharpe, 2)
				if m.LongShort.Bankrupt {
					lsSharpe = "爆仓"
				}
			}
			drop := "—"
			if m.RankICDropPct != nil {
				drop = fmt.Sprintf("%.1f%%", *m.RankICDropPct*100)
			}
			note := m.SkippedReason
			if note == "" {
				note = "—"
			}
			if _, err := fmt.Fprintf(out, "| %s | %s | %s | %s | %s | %s | %s |\n",
				m.Label, basis, fmtFixedPtr(m.IC.ICMean, 4), fmtFixedPtr(m.IC.RankICMean, 4), drop, lsSharpe, note); err != nil {
				return err
			}
		}
		if f.Neutralization.Message != "" {
			if _, err := fmt.Fprintf(out, "\n> %s\n", f.Neutralization.Message); err != nil {
				return err
			}
		}

		// 6. 试验日志 & Deflated Sharpe Ratio（DSR）
		dsr := f.TrialDSR
		if _, err := fmt.Fprint(out, "\n### 6. 试验日志与 Deflated Sharpe Ratio（Bailey & López de Prado 2014）\n\n"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| 研究思路 ID | 累计试验 M | 样本期数 T | 观测年化夏普 | 零假设期望最大年化夏普 SR0 | 偏度 γ3 | 原始峰度 γ4 | PSR (M=1) | DSR (M 次折减) |"); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(out, "| --- | --- | --- | --- | --- | --- | --- | --- | --- |"); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "| `%s` | %d | %d | %s | %s | %s | %s | %s | %s |\n",
			dsr.IdeaID, dsr.TotalTrials, dsr.Stats.SampleSize,
			fmtFixedPtr(dsr.Stats.ObservedSharpe, 2), fmtFixedPtr(dsr.Stats.ExpectedMaxSharpe, 2),
			fmtFixedPtr(dsr.Stats.Skewness, 3), fmtFixedPtr(dsr.Stats.Kurtosis, 3),
			fmtPctFixedPtr(dsr.Stats.PSR, 2), fmtPctFixedPtr(dsr.Stats.DSR, 2)); err != nil {
			return err
		}
		if dsr.Message != "" {
			if _, err := fmt.Fprintf(out, "\n> %s\n", dsr.Message); err != nil {
				return err
			}
		}
	}
	return nil
}
