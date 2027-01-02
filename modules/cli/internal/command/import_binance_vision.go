package command

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/binancevision"
	"github.com/spf13/cobra"
)

const (
	// visionHTTPMaxZipBytes 是在线下载单个 Binance Vision ZIP 的传输上限（512 MiB）。
	visionHTTPMaxZipBytes int64 = binancevision.MaxDecompressedBytes
	// visionHTTPMaxChecksumBytes 是 .CHECKSUM 文件下载上限（64 KiB）。
	visionHTTPMaxChecksumBytes int64 = 64 << 10
)

type binanceVisionOptions struct {
	Market               string
	SpaceID              string
	DatasetID            string
	Freq                 string
	Symbols              []string
	From                 string
	To                   string
	SourceDir            string
	BaseURL              string
	CacheDir             string
	RefreshCache         bool
	OutputDir            string
	SeriesTag            string
	WithTakerBuy         bool
	WithMetrics          bool
	AllowEmptyMetrics    bool
	WithFunding          bool
	Columns              []string
	EmptyColumns         []string
	KeepTrailingZeroBars bool
	VerifyChecksum       bool
}

// binanceVisionSubjectReport 汇总单标的归档覆盖度、缺口、退市尾部截断与指标空值统计，供导入前审计核验。
type binanceVisionSubjectReport struct {
	SubjectID                  string         `json:"subject_id"`
	WireSymbol                 string         `json:"wire_symbol"`
	Rows                       int            `json:"rows"`
	FirstUTC                   string         `json:"first_utc"`
	LastUTC                    string         `json:"last_utc"`
	TrimmedTrailingZeroBars    int            `json:"trimmed_trailing_zero_bars,omitempty"`
	KlineGapBars               int            `json:"kline_gap_bars"`
	RemovedSpecialFundingCount int            `json:"removed_special_funding_count,omitempty"`
	MissingKlinePeriods        []string       `json:"missing_kline_periods,omitempty"`
	MissingFundingPeriods      []string       `json:"missing_funding_periods,omitempty"`
	MissingMetricsDates        []string       `json:"missing_metrics_dates,omitempty"`
	MetricsNullCounts          map[string]int `json:"metrics_null_counts,omitempty"`
	BoundaryNotes              []string       `json:"boundary_notes,omitempty"`
}

// binanceVisionBuildSummary 是 moox-cli import binance-vision 输出的构建摘要。
type binanceVisionBuildSummary struct {
	OutputDir string                       `json:"output_dir"`
	SpaceID   string                       `json:"space_id"`
	DatasetID string                       `json:"dataset_id"`
	Market    string                       `json:"market"`
	Frequency string                       `json:"frequency"`
	SeriesTag string                       `json:"series_tag"`
	Columns   []string                     `json:"columns"`
	TotalRows int                          `json:"total_rows"`
	Files     []importPackFile             `json:"files"`
	Subjects  []binanceVisionSubjectReport `json:"subjects"`
}

// binanceVisionHTTPClient 分离连接/TLS/响应头超时与大包流式传输，避免慢链路下载百 MB 月包时在固定 2 分钟被硬掐断。
var binanceVisionHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
	},
}

var (
	visionHTTPMaxAttempts = 4
	visionRetryBaseDelay  = 500 * time.Millisecond
)

func init() {
	importCmd.AddCommand(newImportBinanceVisionCommand())
}

func newImportBinanceVisionCommand() *cobra.Command {
	var opts binanceVisionOptions
	cmd := &cobra.Command{
		Use:   "binance-vision",
		Short: "从 Binance Vision 本地目录或官方历史站生成标准 import-pack（支持合并 5m metrics 与月度 fundingRate）",
		Long: `从本地已下载的 Binance Vision 归档目录或直接从 https://data.binance.vision 下载 ZIP + .CHECKSUM，
按 MooX import-pack 单标的单一文件契约（manifest.json + <frequency>/<SUBJECT>.csv.gz）逐标的流式校验、归一化并对齐合并：
  - klines：兼容现货 13 位毫秒与 2025-01-01 起 16 位微秒无表头 CSV，以及 U 本位永续（um）带表头/无表头 CSV；
  - 退市尾部清理：默认自动截断每个标的末尾连续 volume==0 && trade_count==0 的僵尸 K 线（保留中间零成交根，--keep-trailing-zero-bars 可显式保留）；
  - metrics（--with-metrics，仅 um）：按收盘采样时刻 create_time 对齐（±10s 抖动容差）并减 5m 换算为 bar_start，跨日自动拉取次日 00:00:00 首行；
  - fundingRate（--with-funding，仅 um）：按 [bar_start, bar_end) 汇总资金费率与有效结算次数，自动剔除股票类永续 +1s Special 分红调整，缺归档直接拒绝；
  - 安全校验：拦截 markPriceKlines/indexPriceKlines/premiumIndexKlines 同名目录混入与同键重复包冲突，核验 .CHECKSUM SHA-256 并施加 512 MiB 解压上限。`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			summary, err := runBinanceVisionPack(cmd.Context(), opts, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(summary)
		},
	}

	f := cmd.Flags()
	f.StringVar(&opts.Market, "market", "", "Binance Vision 市场类型：spot（现货）或 um（U 本位永续）（必填）")
	f.StringVar(&opts.SpaceID, "space-id", "crypto", "写入 manifest.json 的空间 ID")
	f.StringVar(&opts.DatasetID, "dataset-id", "", "写入 manifest.json 的目标数据集 ID（必填）")
	f.StringVar(&opts.Freq, "frequency", "", "K 线周期：1m 5m 15m 30m 1h 4h 1d（必填）")
	f.StringSliceVar(&opts.Symbols, "symbols", nil, "标的列表（支持 BTC-USDT 或 BTCUSDT，逗号分隔或重复指定；--source-dir 模式下留空则自动扫描目录）")
	f.StringVar(&opts.From, "from", "", "起始日期或时间（UTC，YYYY-MM-DD 或 RFC3339；在线下载必填）")
	f.StringVar(&opts.To, "to", "", "结束日期或时间（UTC，YYYY-MM-DD 含当日，或 RFC3339 半开上界；在线下载必填）")
	f.StringVar(&opts.SourceDir, "source-dir", "", "本地已下载的 Binance Vision 目录（不指定则从 --base-url 在线下载）")
	f.StringVar(&opts.BaseURL, "base-url", binancevision.DefaultBaseURL, "Binance Vision 下载根地址")
	f.StringVar(&opts.CacheDir, "cache-dir", "", "在线下载时的本地 ZIP/.CHECKSUM 缓存目录（可选）")
	f.BoolVar(&opts.RefreshCache, "refresh-cache", false, "在线下载时忽略已有本地缓存并重新拉取")
	f.StringVar(&opts.OutputDir, "output-dir", "", "输出 import-pack 目录（必填）")
	f.StringVar(&opts.SeriesTag, "series-tag", "", "写入 manifest.json 的 series_tag（留空按市场取默认值）")
	f.BoolVar(&opts.WithTakerBuy, "with-taker-buy", true, "默认输出主动买入量/额列（taker_buy_volume/taker_buy_quote_volume）；传 --with-taker-buy=false 输出标准 7 列")
	f.BoolVar(&opts.WithMetrics, "with-metrics", false, "合并 U 本位永续日度 5m metrics（open_interest/oi_value/多空比）")
	f.BoolVar(&opts.AllowEmptyMetrics, "allow-empty-metrics", false, "允许启用 --with-metrics 时目标区间内无任何有效 metrics 数据（供 2021-12 之前早期历史使用）")
	f.BoolVar(&opts.WithFunding, "with-funding", false, "合并 U 本位永续月度/日度 fundingRate（funding_rate/funding_count）")
	f.StringSliceVar(&opts.Columns, "columns", nil, "显式指定输出数据列（不含 data_time；留空按默认 K 线列及附加开关输出）")
	f.StringSliceVar(&opts.EmptyColumns, "empty-columns", nil, "按需追加输出为空值（NULL）的占位列（如 premium_index,mark_basis，用于匹配已启用基差列的数据集）")
	f.BoolVar(&opts.KeepTrailingZeroBars, "keep-trailing-zero-bars", false, "保留序列末尾连续 volume==0 且 trade_count==0 的退市僵尸 K 线（默认自动截断）")
	f.BoolVar(&opts.VerifyChecksum, "verify-checksum", true, "强制核验每个 ZIP 归档的 .CHECKSUM SHA-256")
	return cmd
}

var (
	visionStandard7KlineCols = []string{
		"open", "high", "low", "close", "volume", "quote_volume", "trade_num",
	}
	visionTakerBuyCols = []string{
		"taker_buy_volume", "taker_buy_quote_volume",
	}
	visionFundingCols = []string{
		"funding_rate", "funding_count",
	}
	visionMetricsCols = []string{
		"open_interest", "oi_value", "ls_account_ratio", "top_ls_account_ratio", "top_ls_position_ratio",
	}
	visionMetaCols = []string{
		"provider_id", "source_id", "provider_symbol", "close_time",
	}
	visionKnownEmptyUMCols = []string{
		"premium_index", "mark_basis",
	}
	validColumnIdentRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

func runBinanceVisionPack(ctx context.Context, opts binanceVisionOptions, errOut io.Writer) (binanceVisionBuildSummary, error) {
	if errOut == nil {
		errOut = io.Discard
	}
	market, err := binancevision.ParseMarket(opts.Market)
	if err != nil {
		return binanceVisionBuildSummary{}, err
	}
	spaceID := strings.TrimSpace(opts.SpaceID)
	if spaceID == "" {
		spaceID = "crypto"
	}
	datasetID := strings.TrimSpace(opts.DatasetID)
	if datasetID == "" {
		return binanceVisionBuildSummary{}, errors.New("--dataset-id 必填")
	}
	outputDir := strings.TrimSpace(opts.OutputDir)
	if outputDir == "" {
		return binanceVisionBuildSummary{}, errors.New("--output-dir 必填")
	}
	freq := strings.TrimSpace(opts.Freq)
	if strings.Contains(freq, "@") {
		return binanceVisionBuildSummary{}, fmt.Errorf("Binance Vision 仅提供无偏移整点周期，不支持 %q", freq)
	}
	step, err := importStep(freq)
	if err != nil {
		return binanceVisionBuildSummary{}, err
	}

	colPlan, err := resolveVisionColumns(market, step, opts.WithTakerBuy, opts.WithFunding, opts.WithMetrics, opts.Columns, opts.EmptyColumns)
	if err != nil {
		return binanceVisionBuildSummary{}, err
	}

	isOnline := strings.TrimSpace(opts.SourceDir) == ""
	fromTime, toTime, err := parseVisionDateWindow(opts.From, opts.To, isOnline)
	if err != nil {
		return binanceVisionBuildSummary{}, err
	}

	pairs, err := parseRequestedSymbols(opts.Symbols)
	if err != nil {
		return binanceVisionBuildSummary{}, err
	}

	seriesTag := strings.TrimSpace(opts.SeriesTag)
	if seriesTag == "" {
		seriesTag = market.DefaultSeriesTag()
	}

	var localIndex map[string][]localArchiveEntry
	if !isOnline {
		localIndex, pairs, err = indexLocalVisionDir(ctx, opts.SourceDir, market, freq, pairs, fromTime, toTime, colPlan.needFunding, colPlan.needMetrics, errOut)
		if err != nil {
			return binanceVisionBuildSummary{}, err
		}
	} else if len(pairs) == 0 {
		return binanceVisionBuildSummary{}, errors.New("在线下载模式必须通过 --symbols 指定至少一个标的")
	}

	if len(pairs) == 0 {
		return binanceVisionBuildSummary{}, errors.New("未找到任何匹配的标的归档文件")
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].SubjectID < pairs[j].SubjectID })

	workDir := strings.TrimSpace(opts.CacheDir)
	isTempWorkDir := false
	if isOnline {
		if workDir == "" {
			tmp, mkErr := os.MkdirTemp("", "moox-binance-vision-*")
			if mkErr != nil {
				return binanceVisionBuildSummary{}, fmt.Errorf("创建下载临时目录失败：%w", mkErr)
			}
			defer os.RemoveAll(tmp)
			workDir = tmp
			isTempWorkDir = true
		} else if mkErr := os.MkdirAll(workDir, 0o755); mkErr != nil {
			return binanceVisionBuildSummary{}, fmt.Errorf("创建缓存目录 %s 失败：%w", workDir, mkErr)
		}
	}

	freqDir := filepath.Join(outputDir, freq)
	if err := os.MkdirAll(freqDir, 0o755); err != nil {
		return binanceVisionBuildSummary{}, fmt.Errorf("创建输出目录 %s 失败：%w", freqDir, err)
	}

	// 逐标的流式执行“读取/下载 -> 校验合并 -> 落盘 <SUBJECT>.csv.gz -> 释放内存”，避免全市场长历史同时驻留导致 OOM。
	manifestFiles := make([]importPackFile, 0, len(pairs))
	subjectReports := make([]binanceVisionSubjectReport, 0, len(pairs))
	totalRows := 0

	for _, pair := range pairs {
		if ctx.Err() != nil {
			return binanceVisionBuildSummary{}, ctx.Err()
		}
		var symData *visionSymbolData
		if !isOnline {
			entries := localIndex[pair.WireSymbol]
			if len(entries) == 0 {
				return binanceVisionBuildSummary{}, fmt.Errorf("标的 %s（%s）在本地目录中未找到任何匹配归档", pair.SubjectID, pair.WireSymbol)
			}
			symData, err = loadOneSymbolFromLocalEntries(ctx, entries, opts.VerifyChecksum)
			if err != nil {
				return binanceVisionBuildSummary{}, err
			}
			// 释放已消费完的索引切片引用。
			delete(localIndex, pair.WireSymbol)
		} else {
			symWorkDir := workDir
			if isTempWorkDir {
				symWorkDir = filepath.Join(workDir, pair.WireSymbol)
			}
			symData, err = downloadOneSymbolVision(ctx, opts, symWorkDir, market, freq, pair, fromTime, toTime, colPlan.needFunding, colPlan.needMetrics)
			if isTempWorkDir {
				_ = os.RemoveAll(symWorkDir)
			}
			if err != nil {
				return binanceVisionBuildSummary{}, err
			}
		}

		entry, report, writeErr := writeMergedSubjectCSVGz(freqDir, freq, step, market, pair, symData, colPlan, fromTime, toTime, opts)
		if writeErr != nil {
			return binanceVisionBuildSummary{}, writeErr
		}
		manifestFiles = append(manifestFiles, entry)
		subjectReports = append(subjectReports, report)
		totalRows += entry.Rows
	}

	pack := importPack{
		SpaceID:   spaceID,
		DatasetID: datasetID,
		Freq:      freq,
		SeriesTag: seriesTag,
		Files:     manifestFiles,
	}
	manifestRaw, err := json.MarshalIndent(pack, "", "  ")
	if err != nil {
		return binanceVisionBuildSummary{}, fmt.Errorf("序列化 manifest.json 失败：%w", err)
	}
	manifestRaw = append(manifestRaw, '\n')
	manifestPath := filepath.Join(outputDir, "manifest.json")
	if err := writeBytesAtomically(manifestPath, manifestRaw); err != nil {
		return binanceVisionBuildSummary{}, fmt.Errorf("写入 %s 失败：%w", manifestPath, err)
	}

	return binanceVisionBuildSummary{
		OutputDir: outputDir,
		SpaceID:   spaceID,
		DatasetID: datasetID,
		Market:    string(market),
		Frequency: freq,
		SeriesTag: seriesTag,
		Columns:   colPlan.cols,
		TotalRows: totalRows,
		Files:     manifestFiles,
		Subjects:  subjectReports,
	}, nil
}

type visionColumnPlan struct {
	cols        []string
	forceEmpty  map[string]bool
	needFunding bool
	needMetrics bool
}

func resolveVisionColumns(
	market binancevision.Market,
	step time.Duration,
	withTakerBuy, withFunding, withMetrics bool,
	explicit, emptyRaw []string,
) (visionColumnPlan, error) {
	if market == binancevision.MarketSpot {
		if withFunding {
			return visionColumnPlan{}, errors.New("现货市场（spot）不支持合并资金费率（--with-funding）")
		}
		if withMetrics {
			return visionColumnPlan{}, errors.New("现货市场（spot）不支持合并永续持仓量与多空比（--with-metrics）")
		}
	}

	reserved := map[string]bool{"data_time": true, "subject_id": true, "freq": true, "frequency": true, "series_tag": true}
	toSet := func(list []string) map[string]bool {
		m := make(map[string]bool, len(list))
		for _, item := range list {
			m[item] = true
		}
		return m
	}
	isBase7 := toSet(visionStandard7KlineCols)
	isTaker := toSet(visionTakerBuyCols)
	isFunding := toSet(visionFundingCols)
	isMetrics := toSet(visionMetricsCols)
	isMeta := toSet(visionMetaCols)
	isKnownEmptyUM := toSet(visionKnownEmptyUMCols)

	splitTokens := func(rawList []string) []string {
		var out []string
		for _, raw := range rawList {
			for _, token := range strings.Split(raw, ",") {
				name := strings.ToLower(strings.TrimSpace(token))
				if name != "" {
					out = append(out, name)
				}
			}
		}
		return out
	}

	emptyList := splitTokens(emptyRaw)
	forceEmpty := make(map[string]bool, len(emptyList))
	for _, name := range emptyList {
		if reserved[name] {
			return visionColumnPlan{}, fmt.Errorf("--empty-columns 不能包含保留列名 %q", name)
		}
		if !validColumnIdentRe.MatchString(name) {
			return visionColumnPlan{}, fmt.Errorf("--empty-columns 中列名 %q 格式非法（仅允许小写字母、数字与下划线）", name)
		}
		if forceEmpty[name] {
			return visionColumnPlan{}, fmt.Errorf("--empty-columns 中列名 %q 重复", name)
		}
		if withFunding && isFunding[name] {
			return visionColumnPlan{}, fmt.Errorf("--empty-columns 中的 %q 与 --with-funding 冲突", name)
		}
		if withMetrics && isMetrics[name] {
			return visionColumnPlan{}, fmt.Errorf("--empty-columns 中的 %q 与 --with-metrics 冲突", name)
		}
		forceEmpty[name] = true
	}

	cleanedExplicit := splitTokens(explicit)
	var cols []string
	var needFunding, needMetrics bool
	seen := map[string]bool{}
	addCol := func(name string) {
		if !seen[name] {
			seen[name] = true
			cols = append(cols, name)
		}
	}

	if len(cleanedExplicit) == 0 {
		for _, c := range visionStandard7KlineCols {
			if forceEmpty[c] {
				return visionColumnPlan{}, fmt.Errorf("--empty-columns 不能将基础 K 线列 %q 置空", c)
			}
			addCol(c)
		}
		if withTakerBuy {
			for _, c := range visionTakerBuyCols {
				if !forceEmpty[c] {
					addCol(c)
				}
			}
		}
		if withFunding {
			needFunding = true
			for _, c := range visionFundingCols {
				addCol(c)
			}
		}
		if withMetrics {
			needMetrics = true
			for _, c := range visionMetricsCols {
				addCol(c)
			}
		}
		for _, c := range emptyList {
			addCol(c)
		}
	} else {
		for _, name := range cleanedExplicit {
			if seen[name] {
				return visionColumnPlan{}, fmt.Errorf("--columns 中列名 %q 重复", name)
			}
			switch {
			case forceEmpty[name]:
			case isBase7[name], isTaker[name], isMeta[name]:
			case isFunding[name]:
				if market == binancevision.MarketSpot {
					return visionColumnPlan{}, fmt.Errorf("现货市场（spot）不支持永续资金费率列 %q", name)
				}
				needFunding = true
			case isMetrics[name]:
				if market == binancevision.MarketSpot {
					return visionColumnPlan{}, fmt.Errorf("现货市场（spot）不支持永续指标列 %q", name)
				}
				needMetrics = true
			case isKnownEmptyUM[name]:
				if market == binancevision.MarketSpot {
					return visionColumnPlan{}, fmt.Errorf("现货市场（spot）不支持永续附加列 %q", name)
				}
				forceEmpty[name] = true
			default:
				return visionColumnPlan{}, fmt.Errorf("不支持的 Binance Vision 输出列 %q（如需填充空占位列请通过 --empty-columns 指定）", name)
			}
			addCol(name)
		}
		if withFunding {
			needFunding = true
			for _, fc := range visionFundingCols {
				addCol(fc)
			}
		}
		if withMetrics {
			needMetrics = true
			for _, mc := range visionMetricsCols {
				addCol(mc)
			}
		}
		for _, ec := range emptyList {
			addCol(ec)
		}
	}

	if needMetrics && (step < binancevision.MetricsStep || step%binancevision.MetricsStep != 0) {
		return visionColumnPlan{}, fmt.Errorf("metrics 为 5m 粒度，仅支持合并到 5m 及其整数倍周期（当前周期步长 %s），防止前视偏差", step)
	}
	return visionColumnPlan{
		cols:        cols,
		forceEmpty:  forceEmpty,
		needFunding: needFunding,
		needMetrics: needMetrics,
	}, nil
}

// parseVisionDateWindow 解析 --from 与 --to：
//   - YYYY-MM-DD 格式：--from 取当日 00:00:00Z，--to 取次日 00:00:00Z（左闭右开覆盖整天）；
//   - RFC3339 格式：按精确半开区间 [from, to) 处理。
func parseVisionDateWindow(fromRaw, toRaw string, required bool) (fromTime, toTime time.Time, err error) {
	fromRaw = strings.TrimSpace(fromRaw)
	toRaw = strings.TrimSpace(toRaw)
	if required && (fromRaw == "" || toRaw == "") {
		return time.Time{}, time.Time{}, errors.New("在线下载模式必须同时指定 --from 与 --to")
	}
	if fromRaw != "" {
		fromTime, _, err = parseDateOrRFC3339(fromRaw)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("--from %q 格式无效：%w", fromRaw, err)
		}
	}
	if toRaw != "" {
		var isDateOnly bool
		toTime, isDateOnly, err = parseDateOrRFC3339(toRaw)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("--to %q 格式无效：%w", toRaw, err)
		}
		if isDateOnly {
			toTime = toTime.AddDate(0, 0, 1)
		}
	}
	if !fromTime.IsZero() && !toTime.IsZero() && !toTime.After(fromTime) {
		return time.Time{}, time.Time{}, fmt.Errorf("--to (%s) 必须晚于 --from (%s)", toTime.Format(time.RFC3339), fromTime.Format(time.RFC3339))
	}
	return fromTime, toTime, nil
}

func parseDateOrRFC3339(raw string) (t time.Time, dateOnly bool, err error) {
	if d, derr := time.ParseInLocation("2006-01-02", raw, time.UTC); derr == nil && d.Format("2006-01-02") == raw {
		return d.UTC(), true, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if ts, terr := time.Parse(layout, raw); terr == nil {
			return ts.UTC(), false, nil
		}
	}
	return time.Time{}, false, errors.New("仅支持 YYYY-MM-DD 或 RFC3339 UTC 时间")
}

func parseRequestedSymbols(rawList []string) ([]binancevision.SubjectPair, error) {
	seen := map[string]bool{}
	var out []binancevision.SubjectPair
	for _, raw := range rawList {
		for _, token := range strings.Split(raw, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			pair, err := binancevision.ParseSymbol(token)
			if err != nil {
				return nil, err
			}
			if seen[pair.SubjectID] {
				continue
			}
			seen[pair.SubjectID] = true
			out = append(out, pair)
		}
	}
	return out, nil
}

// dateCoverage 区分月度归档（整月覆盖 YYYY-MM）与日度归档（精确单日覆盖 YYYY-MM-DD），
// 防止 1 个日度 ZIP 掩盖同月其余 29 天缺失。
type dateCoverage struct {
	months map[string]bool
	days   map[string]bool
}

func newDateCoverage() dateCoverage {
	return dateCoverage{
		months: map[string]bool{},
		days:   map[string]bool{},
	}
}

func (c *dateCoverage) record(desc binancevision.ArchiveDescriptor) {
	if desc.Monthly {
		c.months[desc.Period] = true
		return
	}
	c.days[desc.Period] = true
}

func (c *dateCoverage) coversDay(day time.Time) bool {
	u := day.UTC()
	if c.months[u.Format("2006-01")] {
		return true
	}
	return c.days[u.Format("2006-01-02")]
}

type visionSymbolData struct {
	klines                []binancevision.KlineRow
	klineCov              dateCoverage
	missingKlinePeriods   []string
	funding               []binancevision.FundingRateRow
	fundingCov            dateCoverage
	missingFundingPeriods []string
	metrics               []binancevision.MetricsRow
	metricsCov            dateCoverage
	boundaryNotes         []string
}

func newVisionSymbolData() *visionSymbolData {
	return &visionSymbolData{
		klineCov:   newDateCoverage(),
		fundingCov: newDateCoverage(),
		metricsCov: newDateCoverage(),
	}
}

type localArchiveEntry struct {
	path string
	desc binancevision.ArchiveDescriptor
}

type archiveConflictKey struct {
	wireSymbol string
	kind       binancevision.DataKind
	period     string
}

// indexLocalVisionDir 仅扫描本地目录建立轻量级文件描述符索引（不读取/解压 ZIP 内容），
// 同时执行非成交价目录过滤（markPriceKlines/indexPriceKlines/premiumIndexKlines）、目录类别一致性校验与同键重复归档冲突拦截。
func indexLocalVisionDir(
	ctx context.Context,
	sourceDir string,
	market binancevision.Market,
	freq string,
	requested []binancevision.SubjectPair,
	fromTime, toTime time.Time,
	needFunding, needMetrics bool,
	errOut io.Writer,
) (map[string][]localArchiveEntry, []binancevision.SubjectPair, error) {
	absDir, err := filepath.Abs(sourceDir)
	if err != nil {
		return nil, nil, fmt.Errorf("解析本地目录 %s 绝对路径失败：%w", sourceDir, err)
	}
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, nil, fmt.Errorf("解析本地目录 %s 真实路径失败：%w", sourceDir, err)
	}
	info, err := os.Stat(realDir)
	if err != nil {
		return nil, nil, fmt.Errorf("检查本地目录 %s 失败：%w", sourceDir, err)
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("--source-dir %s 不是目录", sourceDir)
	}
	if err := binancevision.InspectSourceDirRoot(realDir, market); err != nil {
		return nil, nil, err
	}

	wantedWire := map[string]binancevision.SubjectPair{}
	for _, p := range requested {
		wantedWire[p.WireSymbol] = p
	}

	bySymbol := map[string][]localArchiveEntry{}
	hasKlineForSymbol := map[string]bool{}
	discoveredPairs := map[string]binancevision.SubjectPair{}
	warnedUnparsed := map[string]bool{}
	seenKeys := map[archiveConflictKey]string{}

	walkErr := filepath.WalkDir(realDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".zip") {
			return nil
		}
		desc, ok := binancevision.ParseArchiveFilename(d.Name())
		if !ok {
			return nil
		}
		rel, relErr := filepath.Rel(realDir, path)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(rel)
		keep, inspectErr := binancevision.InspectArchiveRelPath(relSlash, market, desc)
		if inspectErr != nil {
			return inspectErr
		}
		if !keep {
			return nil
		}

		switch desc.Kind {
		case binancevision.KindKlines:
			if desc.Interval != freq {
				return nil
			}
		case binancevision.KindFundingRate:
			if !needFunding {
				return nil
			}
		case binancevision.KindMetrics:
			if !needMetrics {
				return nil
			}
		default:
			return nil
		}

		if !archiveOverlapsWindow(desc, fromTime, toTime) {
			return nil
		}

		if len(wantedWire) > 0 {
			if _, ok := wantedWire[desc.WireSymbol]; !ok {
				return nil
			}
		} else {
			pair, parseErr := binancevision.ParseSymbol(desc.WireSymbol)
			if parseErr != nil {
				if !warnedUnparsed[desc.WireSymbol] {
					warnedUnparsed[desc.WireSymbol] = true
					_, _ = fmt.Fprintf(errOut, "警告：跳过无法自动拆分计价币的本地归档 %s（标的 %s）；如需导入请通过 --symbols BASE-QUOTE 显式指定\n", relSlash, desc.WireSymbol)
				}
				return nil
			}
			discoveredPairs[pair.WireSymbol] = pair
		}

		ck := archiveConflictKey{wireSymbol: desc.WireSymbol, kind: desc.Kind, period: desc.Period}
		if prevPath, exists := seenKeys[ck]; exists && prevPath != path {
			return fmt.Errorf("发现重复的归档文件冲突（标的 %s，类型 %s，周期 %s）：%s 与 %s",
				desc.WireSymbol, desc.Kind, desc.Period, prevPath, path)
		}
		seenKeys[ck] = path

		bySymbol[desc.WireSymbol] = append(bySymbol[desc.WireSymbol], localArchiveEntry{path: path, desc: desc})
		if desc.Kind == binancevision.KindKlines {
			hasKlineForSymbol[desc.WireSymbol] = true
		}
		return nil
	})
	if walkErr != nil {
		return nil, nil, fmt.Errorf("扫描本地 Binance Vision 目录失败：%w", walkErr)
	}

	for wire := range bySymbol {
		entries := bySymbol[wire]
		// 先月包后日包并按周期升序，保证月包 + 日包补尾去重顺序确定。
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].desc.Kind != entries[j].desc.Kind {
				return entries[i].desc.Kind < entries[j].desc.Kind
			}
			if entries[i].desc.Monthly != entries[j].desc.Monthly {
				return entries[i].desc.Monthly
			}
			return entries[i].desc.Period < entries[j].desc.Period
		})
		bySymbol[wire] = entries
	}

	finalPairs := requested
	if len(finalPairs) == 0 {
		for wire, pair := range discoveredPairs {
			if hasKlineForSymbol[wire] {
				finalPairs = append(finalPairs, pair)
			}
		}
	}
	return bySymbol, finalPairs, nil
}

func loadOneSymbolFromLocalEntries(ctx context.Context, entries []localArchiveEntry, verifyChecksum bool) (*visionSymbolData, error) {
	sym := newVisionSymbolData()
	for _, item := range entries {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		checksumPath := ""
		if verifyChecksum {
			resolved, findErr := resolveLocalChecksumFile(item.path)
			if findErr != nil {
				return nil, findErr
			}
			checksumPath = resolved
		}
		switch item.desc.Kind {
		case binancevision.KindKlines:
			rows, readErr := binancevision.ReadKlinesZip(item.path, checksumPath)
			if readErr != nil {
				return nil, fmt.Errorf("解析 %s 失败：%w", item.path, readErr)
			}
			sym.klines = append(sym.klines, rows...)
			sym.klineCov.record(item.desc)
		case binancevision.KindFundingRate:
			rows, readErr := binancevision.ReadFundingRatesZip(item.path, checksumPath)
			if readErr != nil {
				return nil, fmt.Errorf("解析 %s 失败：%w", item.path, readErr)
			}
			sym.funding = append(sym.funding, rows...)
			sym.fundingCov.record(item.desc)
		case binancevision.KindMetrics:
			rows, readErr := binancevision.ReadMetricsZip(item.path, checksumPath, item.desc.WireSymbol)
			if readErr != nil {
				return nil, fmt.Errorf("解析 %s 失败：%w", item.path, readErr)
			}
			sym.metrics = append(sym.metrics, rows...)
			sym.metricsCov.record(item.desc)
		}
	}
	return sym, nil
}

func resolveLocalChecksumFile(zipPath string) (string, error) {
	candidates := []string{
		zipPath + ".CHECKSUM",
		strings.TrimSuffix(zipPath, filepath.Ext(zipPath)) + ".CHECKSUM",
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("缺少 %s 对应的 .CHECKSUM 校验文件（需要跳过时显式传 --verify-checksum=false）", zipPath)
}

func archiveOverlapsWindow(desc binancevision.ArchiveDescriptor, fromTime, toTime time.Time) bool {
	// metrics 日包（例如 2024-01-02）的第一行 00:00:00 对应前一日末根收盘快照（BarStart=2024-01-01T23:55:00Z），两侧扩窗 5m 防漏读。
	pad := time.Duration(0)
	if desc.Kind == binancevision.KindMetrics {
		pad = binancevision.MetricsStep
	}
	if !fromTime.IsZero() && !desc.EndUTC.Add(pad).After(fromTime) {
		return false
	}
	if !toTime.IsZero() && !desc.StartUTC.Add(-pad).Before(toTime) {
		return false
	}
	return true
}

func downloadOneSymbolVision(
	ctx context.Context,
	opts binanceVisionOptions,
	workDir string,
	market binancevision.Market,
	freq string,
	pair binancevision.SubjectPair,
	fromTime, toTime time.Time,
	needFunding, needMetrics bool,
) (*visionSymbolData, error) {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建工作目录 %s 失败：%w", workDir, err)
	}
	nowMonthStart := time.Date(importNow().Year(), importNow().Month(), 1, 0, 0, 0, 0, time.UTC)
	symData := newVisionSymbolData()

	// 1. 下载 K 线：完整历史自然月优先尝试月包，404 自动回退按天下载；首尾不完整月按天下载。
	for _, mSpan := range splitIntoMonthSpans(fromTime, toTime) {
		usedMonthly := false
		if mSpan.fullMonth && mSpan.end.Before(nowMonthStart) {
			mDesc := binancevision.ArchiveDescriptor{
				Kind: binancevision.KindKlines, WireSymbol: pair.WireSymbol,
				Interval: freq, Monthly: true, Period: mSpan.month,
				StartUTC: mSpan.monthStart, EndUTC: mSpan.monthEnd,
			}
			zipPath, chkPath, found, dlErr := fetchOneVisionArchive(ctx, opts.BaseURL, workDir, market, mDesc, opts.VerifyChecksum, opts.RefreshCache)
			if dlErr != nil {
				return nil, dlErr
			}
			if found {
				rows, readErr := binancevision.ReadKlinesZip(zipPath, chkPath)
				if readErr != nil {
					return nil, fmt.Errorf("解析下载归档 %s 失败：%w", filepath.Base(zipPath), readErr)
				}
				symData.klines = append(symData.klines, rows...)
				symData.klineCov.record(mDesc)
				usedMonthly = true
			}
		}
		if !usedMonthly {
			for day := truncateUTCDay(mSpan.start); day.Before(mSpan.end); day = day.AddDate(0, 0, 1) {
				dDesc := binancevision.ArchiveDescriptor{
					Kind: binancevision.KindKlines, WireSymbol: pair.WireSymbol,
					Interval: freq, Monthly: false, Period: day.Format("2006-01-02"),
					StartUTC: day, EndUTC: day.AddDate(0, 0, 1),
				}
				zipPath, chkPath, found, dlErr := fetchOneVisionArchive(ctx, opts.BaseURL, workDir, market, dDesc, opts.VerifyChecksum, opts.RefreshCache)
				if dlErr != nil {
					return nil, dlErr
				}
				if !found {
					symData.missingKlinePeriods = append(symData.missingKlinePeriods, dDesc.Period)
					continue
				}
				rows, readErr := binancevision.ReadKlinesZip(zipPath, chkPath)
				if readErr != nil {
					return nil, fmt.Errorf("解析下载归档 %s 失败：%w", filepath.Base(zipPath), readErr)
				}
				symData.klines = append(symData.klines, rows...)
				symData.klineCov.record(dDesc)
			}
		}
	}

	// 2. 下载 fundingRate：优先月包，月包 404（如当月尚未出月包）回退按天尝试。
	if needFunding {
		for _, mSpan := range splitIntoMonthSpans(fromTime, toTime) {
			fDesc := binancevision.ArchiveDescriptor{
				Kind: binancevision.KindFundingRate, WireSymbol: pair.WireSymbol,
				Monthly: true, Period: mSpan.month,
				StartUTC: mSpan.monthStart, EndUTC: mSpan.monthEnd,
			}
			zipPath, chkPath, found, dlErr := fetchOneVisionArchive(ctx, opts.BaseURL, workDir, market, fDesc, opts.VerifyChecksum, opts.RefreshCache)
			if dlErr != nil {
				return nil, dlErr
			}
			if found {
				rows, readErr := binancevision.ReadFundingRatesZip(zipPath, chkPath)
				if readErr != nil {
					return nil, fmt.Errorf("解析下载归档 %s 失败：%w", filepath.Base(zipPath), readErr)
				}
				symData.funding = append(symData.funding, rows...)
				symData.fundingCov.record(fDesc)
				continue
			}
			// 月包不存在时尝试按日包补齐该区间覆盖的日期。
			anyDaily := false
			for day := truncateUTCDay(mSpan.start); day.Before(mSpan.end); day = day.AddDate(0, 0, 1) {
				dDesc := binancevision.ArchiveDescriptor{
					Kind: binancevision.KindFundingRate, WireSymbol: pair.WireSymbol,
					Monthly: false, Period: day.Format("2006-01-02"),
					StartUTC: day, EndUTC: day.AddDate(0, 0, 1),
				}
				dZip, dChk, dFound, dErr := fetchOneVisionArchive(ctx, opts.BaseURL, workDir, market, dDesc, opts.VerifyChecksum, opts.RefreshCache)
				if dErr != nil {
					return nil, dErr
				}
				if !dFound {
					continue
				}
				rows, readErr := binancevision.ReadFundingRatesZip(dZip, dChk)
				if readErr != nil {
					return nil, fmt.Errorf("解析下载归档 %s 失败：%w", filepath.Base(dZip), readErr)
				}
				symData.funding = append(symData.funding, rows...)
				symData.fundingCov.record(dDesc)
				anyDaily = true
			}
			if !anyDaily {
				symData.missingFundingPeriods = append(symData.missingFundingPeriods, mSpan.month)
			}
		}
	}

	// 3. 下载日度 5m metrics：首尾按 MetricsStep（5m）扩窗，确保当日末根 K 线（如 1h 23:00 或 1d）
	//    位于次日 metrics 日包首行（create_time = 次日 00:00:00）的期末快照完整取回！
	if needMetrics {
		startDay := truncateUTCDay(fromTime.Add(-binancevision.MetricsStep))
		endBound := toTime.Add(binancevision.MetricsStep)
		for day := startDay; day.Before(endBound); day = day.AddDate(0, 0, 1) {
			mDesc := binancevision.ArchiveDescriptor{
				Kind: binancevision.KindMetrics, WireSymbol: pair.WireSymbol,
				Monthly: false, Period: day.Format("2006-01-02"),
				StartUTC: day, EndUTC: day.AddDate(0, 0, 1),
			}
			zipPath, chkPath, found, dlErr := fetchOneVisionArchive(ctx, opts.BaseURL, workDir, market, mDesc, opts.VerifyChecksum, opts.RefreshCache)
			if dlErr != nil {
				return nil, dlErr
			}
			if !found {
				// 次日跨日边界包（day >= toTime）尚未发布返回 404 时安全跳过并记入边界提示。
				if !day.Before(toTime) {
					symData.boundaryNotes = append(symData.boundaryNotes,
						fmt.Sprintf("次日跨日 metrics 日包 %s 尚未发布（HTTP 404），末根跨日指标可能留空", mDesc.Period))
				}
				continue
			}
			rows, readErr := binancevision.ReadMetricsZip(zipPath, chkPath, pair.WireSymbol)
			if readErr != nil {
				return nil, fmt.Errorf("解析下载归档 %s 失败：%w", filepath.Base(zipPath), readErr)
			}
			symData.metrics = append(symData.metrics, rows...)
			symData.metricsCov.record(mDesc)
		}
	}

	return symData, nil
}

type monthSpan struct {
	month      string
	monthStart time.Time
	monthEnd   time.Time
	start      time.Time
	end        time.Time
	fullMonth  bool
}

func truncateUTCDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

func splitIntoMonthSpans(from, to time.Time) []monthSpan {
	from, to = from.UTC(), to.UTC()
	var spans []monthSpan
	cur := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC)
	for cur.Before(to) {
		next := cur.AddDate(0, 1, 0)
		segStart := cur
		if from.After(segStart) {
			segStart = from
		}
		segEnd := next
		if to.Before(segEnd) {
			segEnd = to
		}
		spans = append(spans, monthSpan{
			month:      cur.Format("2006-01"),
			monthStart: cur,
			monthEnd:   next,
			start:      segStart,
			end:        segEnd,
			fullMonth:  segStart.Equal(cur) && segEnd.Equal(next),
		})
		cur = next
	}
	return spans
}

func fetchOneVisionArchive(
	ctx context.Context,
	baseURL, cacheRoot string,
	market binancevision.Market,
	desc binancevision.ArchiveDescriptor,
	verifyChecksum, refreshCache bool,
) (zipPath, checksumPath string, found bool, err error) {
	rel, err := binancevision.ArchiveRelativePath(market, desc)
	if err != nil {
		return "", "", false, err
	}
	zipPath = filepath.Join(cacheRoot, filepath.FromSlash(rel))
	if verifyChecksum {
		checksumPath = zipPath + ".CHECKSUM"
	}

	// 若未要求强制刷新且本地缓存通过 SHA-256 校验，直接复用。
	if !refreshCache {
		if _, statErr := os.Stat(zipPath); statErr == nil {
			if !verifyChecksum {
				return zipPath, "", true, nil
			}
			if _, chkErr := os.Stat(checksumPath); chkErr == nil {
				if binancevision.VerifyFileChecksum(zipPath, checksumPath) == nil {
					return zipPath, checksumPath, true, nil
				}
			}
		}
	}

	zipURL, chkURL, err := binancevision.ArchiveURL(baseURL, market, desc)
	if err != nil {
		return "", "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(zipPath), 0o755); err != nil {
		return "", "", false, fmt.Errorf("创建缓存子目录失败：%w", err)
	}

	status, err := downloadURLToFile(ctx, zipURL, zipPath, visionHTTPMaxZipBytes)
	if err != nil {
		return "", "", false, err
	}
	if status == http.StatusNotFound {
		return "", "", false, nil
	}

	if verifyChecksum {
		chkStatus, chkErr := downloadURLToFile(ctx, chkURL, checksumPath, visionHTTPMaxChecksumBytes)
		if chkErr != nil {
			_ = os.Remove(zipPath)
			return "", "", false, chkErr
		}
		if chkStatus == http.StatusNotFound {
			_ = os.Remove(zipPath)
			return "", "", false, fmt.Errorf("远端归档 %s 缺少对应的 .CHECKSUM 文件", zipURL)
		}
		if err := binancevision.VerifyFileChecksum(zipPath, checksumPath); err != nil {
			_ = os.Remove(zipPath)
			_ = os.Remove(checksumPath)
			return "", "", false, err
		}
	}
	return zipPath, checksumPath, true, nil
}

// downloadURLToFile 支持瞬时网络断连、HTTP 429/418（尊重 Retry-After）与 5xx 指数退避重试，
// 并使用随机后缀临时文件 + 原子 Rename 保证多进程共享 --cache-dir 并发安全。
func downloadURLToFile(ctx context.Context, targetURL, destPath string, maxBytes int64) (int, error) {
	maxAttempts := max(visionHTTPMaxAttempts, 1)
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		status, retryable, retryAfter, err := downloadURLOnce(ctx, targetURL, destPath, maxBytes)
		if err == nil {
			return status, nil
		}
		lastErr = err
		if !retryable || attempt+1 >= maxAttempts || ctx.Err() != nil {
			return status, lastErr
		}
		wait := retryAfter
		if wait <= 0 {
			wait = min(visionRetryBaseDelay*time.Duration(1<<attempt), 30*time.Second)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
	return 0, lastErr
}

func downloadURLOnce(ctx context.Context, targetURL, destPath string, maxBytes int64) (status int, retryable bool, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, false, 0, fmt.Errorf("构造请求 %s 失败：%w", targetURL, err)
	}
	resp, err := binanceVisionHTTPClient.Do(req)
	if err != nil {
		return 0, ctx.Err() == nil, 0, fmt.Errorf("下载 %s 失败：%w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return http.StatusNotFound, false, 0, nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		isRateLimit := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusTeapot
		isServerErr := resp.StatusCode >= 500
		var wait time.Duration
		if isRateLimit {
			wait = parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now())
		}
		return resp.StatusCode, isRateLimit || isServerErr, wait,
			fmt.Errorf("下载 %s 返回异常状态码 HTTP %d", targetURL, resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), filepath.Base(destPath)+".*.part")
	if err != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return 0, false, 0, fmt.Errorf("创建临时下载文件失败：%w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	n, copyErr := io.Copy(tmpFile, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := tmpFile.Close()
	if copyErr != nil || closeErr != nil {
		return 0, copyErr != nil && ctx.Err() == nil, 0,
			fmt.Errorf("写入下载文件 %s 失败：%w", destPath, errors.Join(copyErr, closeErr))
	}
	if n > maxBytes {
		return 0, false, 0, fmt.Errorf("下载 %s 超过大小上限 %d 字节", targetURL, maxBytes)
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, destPath); err != nil {
		return 0, false, 0, fmt.Errorf("落盘文件 %s 失败：%w", destPath, err)
	}
	cleanupTmp = false
	return http.StatusOK, false, 0, nil
}

func parseRetryAfterHeader(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs >= 0 {
		return min(time.Duration(secs)*time.Second, 60*time.Second)
	}
	if when, err := http.ParseTime(raw); err == nil {
		if d := when.Sub(now); d > 0 {
			return min(d, 60*time.Second)
		}
	}
	return 0
}

func writeBytesAtomically(destPath string, content []byte) error {
	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), filepath.Base(destPath)+".*.part")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(content); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, destPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func writeMergedSubjectCSVGz(
	freqDir, freq string,
	step time.Duration,
	market binancevision.Market,
	pair binancevision.SubjectPair,
	symData *visionSymbolData,
	colPlan visionColumnPlan,
	fromTime, toTime time.Time,
	opts binanceVisionOptions,
) (importPackFile, binanceVisionSubjectReport, error) {
	sortedKlines := binancevision.SortAndDedupKlines(symData.klines)
	var klines []binancevision.KlineRow
	for _, k := range sortedKlines {
		start := k.BarStart.UTC()
		if !fromTime.IsZero() && start.Before(fromTime) {
			continue
		}
		if !toTime.IsZero() && !start.Before(toTime) {
			continue
		}
		if !start.Truncate(step).Equal(start) {
			return importPackFile{}, binanceVisionSubjectReport{},
				fmt.Errorf("标的 %s K 线时间 %s 未对齐周期 %s 网格", pair.SubjectID, start.Format(time.RFC3339Nano), freq)
		}
		klines = append(klines, k)
	}
	if len(klines) == 0 {
		return importPackFile{}, binanceVisionSubjectReport{},
			fmt.Errorf("标的 %s 在指定区间内没有有效 K 线数据", pair.SubjectID)
	}

	// [P1-1] 自动截断退市合约尾部连续 volume==0 && trade_count==0 的僵尸 K 线，严格保留序列中间零成交根。
	trimmedTrailingZero := 0
	if !opts.KeepTrailingZeroBars {
		for len(klines) > 0 && klines[len(klines)-1].Volume == 0 && klines[len(klines)-1].TradeCount == 0 {
			klines = klines[:len(klines)-1]
			trimmedTrailingZero++
		}
		if len(klines) == 0 {
			return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf(
				"标的 %s 在指定区间内全部为零成交僵尸 K 线（共截断 %d 根），无有效成交数据；如需原样保留请显式传 --keep-trailing-zero-bars",
				pair.SubjectID, trimmedTrailingZero)
		}
	}

	firstBarStart := klines[0].BarStart.UTC()
	lastBarStart := klines[len(klines)-1].BarStart.UTC()
	seriesEnd := lastBarStart.Add(step)
	expectedBars := int(lastBarStart.Sub(firstBarStart)/step) + 1
	klineGapBars := max(expectedBars-len(klines), 0)

	// 汇总缺失的 K 线归档日期：指定了 --from / --to 时同步覆盖请求首尾边界（防止本地模式首尾缺归档静默退出无提示）；
	// 退市尾部被截断的日期已由 symData.klineCov 记为有归档覆盖，不会被误报缺失。
	covStart := firstBarStart
	if !fromTime.IsZero() && fromTime.Before(covStart) {
		covStart = fromTime
	}
	covEnd := seriesEnd
	if !toTime.IsZero() && toTime.After(covEnd) {
		covEnd = toTime
	}
	missingKlinePeriods := collectUncoveredDays(symData.klineCov, covStart, covEnd)
	for _, p := range symData.missingKlinePeriods {
		if !containsString(missingKlinePeriods, p) {
			missingKlinePeriods = append(missingKlinePeriods, p)
		}
	}
	sort.Strings(missingKlinePeriods)

	// [P1-4 & P1-6b] 截断退市尾部之后的资金费记录，过滤股票类永续 +1s Special 分红调整，并按精确日/月覆盖核验完整性。
	var fundingRows []binancevision.FundingRateRow
	removedSpecialFunding := 0
	var missingFundingPeriods []string
	if colPlan.needFunding {
		rawFunding := make([]binancevision.FundingRateRow, 0, len(symData.funding))
		for _, f := range symData.funding {
			if f.FundingTime.UTC().Before(seriesEnd) {
				rawFunding = append(rawFunding, f)
			}
		}
		var filterErr error
		fundingRows, removedSpecialFunding, filterErr = binancevision.FilterFundingSpecialRates(rawFunding)
		if filterErr != nil {
			return importPackFile{}, binanceVisionSubjectReport{},
				fmt.Errorf("标的 %s 资金费率校验失败：%w", pair.SubjectID, filterErr)
		}

		var uncoveredFundingDays []string
		seenDay := map[string]bool{}
		for _, k := range klines {
			kStart := k.BarStart.UTC()
			kEnd := kStart.Add(step)
			for day := truncateUTCDay(kStart); day.Before(kEnd); day = day.AddDate(0, 0, 1) {
				dayKey := day.Format("2006-01-02")
				if seenDay[dayKey] {
					continue
				}
				seenDay[dayKey] = true
				if !symData.fundingCov.coversDay(day) {
					uncoveredFundingDays = append(uncoveredFundingDays, dayKey)
				}
			}
		}
		if len(uncoveredFundingDays) > 0 {
			sort.Strings(uncoveredFundingDays)
			return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf(
				"标的 %s 存在 K 线但缺少对应的 fundingRate 归档（缺失日期：%s），拒绝静默写成 0",
				pair.SubjectID, strings.Join(uncoveredFundingDays, ", "))
		}
		missingFundingPeriods = append(missingFundingPeriods, symData.missingFundingPeriods...)
	}

	// [P1-1 & P1-5] 截断退市尾部之后的 metrics 记录，按 BarStart（= create_time 对齐 5m 收盘边界 - 5m）建立索引。
	metricsByStartMS := make(map[int64]binancevision.MetricsRow)
	var missingMetricsDates []string
	var activeMetricsCols []string
	var metricsNullCounts map[string]int
	if colPlan.needMetrics {
		for _, c := range colPlan.cols {
			if !colPlan.forceEmpty[c] && isMetricsColumnName(c) {
				activeMetricsCols = append(activeMetricsCols, c)
			}
		}
		metricsNullCounts = make(map[string]int, len(activeMetricsCols))
		for _, c := range activeMetricsCols {
			metricsNullCounts[c] = 0
		}
		for _, m := range binancevision.SortAndDedupMetrics(symData.metrics) {
			if m.BarStart.UTC().Before(seriesEnd) {
				metricsByStartMS[m.BarStart.UTC().UnixMilli()] = m
			}
		}
		// 统计每根导出 K 线期末收盘快照（targetMetricEnd = barStart + step）所在 UTC 日是否缺少 metrics 日包。
		seenMetricFileDay := map[string]bool{}
		for _, k := range klines {
			// metrics 日包按 create_time（即 barEnd）的 UTC 自然日分包：2024-05-02 00:00:00 位于 2024-05-02 日包。
			targetBarEnd := k.BarStart.UTC().Add(step)
			fileDay := truncateUTCDay(targetBarEnd)
			dayStr := fileDay.Format("2006-01-02")
			if seenMetricFileDay[dayStr] {
				continue
			}
			seenMetricFileDay[dayStr] = true
			if !symData.metricsCov.coversDay(fileDay) {
				missingMetricsDates = append(missingMetricsDates, dayStr)
			}
		}
		sort.Strings(missingMetricsDates)
	}

	fileName := pair.SubjectID + ".csv.gz"
	outPath := filepath.Join(freqDir, fileName)
	outFile, err := os.CreateTemp(freqDir, fileName+".*.part")
	if err != nil {
		return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf("创建临时输出文件失败：%w", err)
	}
	tmpPath := outFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	gzw := gzip.NewWriter(io.MultiWriter(outFile, hasher))
	cw := csv.NewWriter(gzw)

	header := append([]string{"data_time"}, colPlan.cols...)
	if err := cw.Write(header); err != nil {
		_ = outFile.Close()
		return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf("写入 %s 表头失败：%w", fileName, err)
	}

	sourceID := "spot_http"
	if market == binancevision.MarketUM {
		sourceID = "swap_http"
	}

	rowBuf := make([]string, 1+len(colPlan.cols))
	fundingCursor := 0
	metricsOffset := step - binancevision.MetricsStep
	matchedMetricsRows := 0

	for _, k := range klines {
		barStart := k.BarStart.UTC()
		barEnd := barStart.Add(step)

		var fSum float64
		var fCount int64
		if colPlan.needFunding {
			for fundingCursor < len(fundingRows) && fundingRows[fundingCursor].FundingTime.Before(barStart) {
				fundingCursor++
			}
			for idx := fundingCursor; idx < len(fundingRows) && fundingRows[idx].FundingTime.Before(barEnd); idx++ {
				fSum += fundingRows[idx].Rate
				fCount++
			}
		}

		var mRow binancevision.MetricsRow
		var hasMetrics bool
		if colPlan.needMetrics {
			mRow, hasMetrics = metricsByStartMS[barStart.Add(metricsOffset).UnixMilli()]
		}

		rowHasAnyMetricValue := false
		rowBuf[0] = barStart.Format(time.RFC3339)
		for ci, col := range colPlan.cols {
			var cell string
			if !colPlan.forceEmpty[col] {
				cell = formatVisionCell(col, k, pair.WireSymbol, sourceID, fSum, fCount, mRow, hasMetrics)
			}
			rowBuf[1+ci] = cell
			if colPlan.needMetrics && !colPlan.forceEmpty[col] && isMetricsColumnName(col) {
				if cell == "" {
					metricsNullCounts[col]++
				} else {
					rowHasAnyMetricValue = true
				}
			}
		}
		if rowHasAnyMetricValue {
			matchedMetricsRows++
		}
		if err := cw.Write(rowBuf); err != nil {
			_ = outFile.Close()
			return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf("写入 %s 数据行失败：%w", fileName, err)
		}
	}

	if colPlan.needMetrics && matchedMetricsRows == 0 && !opts.AllowEmptyMetrics {
		_ = outFile.Close()
		return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf(
			"标的 %s 已启用 metrics 指标列，但在区间 [%s, %s] 内未命中任何有效 metrics 数据（若导入 2021-12 之前尚无官方 metrics 的早期历史，请显式指定 --allow-empty-metrics）",
			pair.SubjectID, firstBarStart.Format(time.RFC3339), lastBarStart.Format(time.RFC3339))
	}

	cw.Flush()
	if err := cw.Error(); err != nil {
		_ = outFile.Close()
		return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf("刷新 %s CSV 缓冲失败：%w", fileName, err)
	}
	if err := gzw.Close(); err != nil {
		_ = outFile.Close()
		return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf("关闭 %s gzip 流失败：%w", fileName, err)
	}
	if err := outFile.Close(); err != nil {
		return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf("关闭 %s 文件失败：%w", fileName, err)
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, outPath); err != nil {
		return importPackFile{}, binanceVisionSubjectReport{}, fmt.Errorf("重命名输出文件 %s 失败：%w", outPath, err)
	}
	cleanupTmp = false

	entry := importPackFile{
		SubjectID:               pair.SubjectID,
		File:                    freq + "/" + fileName,
		Rows:                    len(klines),
		FirstUTC:                firstBarStart.Format(time.RFC3339),
		LastUTC:                 lastBarStart.Format(time.RFC3339),
		SHA256:                  hex.EncodeToString(hasher.Sum(nil)),
		TrimmedTrailingZeroBars: trimmedTrailingZero,
	}
	report := binanceVisionSubjectReport{
		SubjectID:                  pair.SubjectID,
		WireSymbol:                 pair.WireSymbol,
		Rows:                       len(klines),
		FirstUTC:                   entry.FirstUTC,
		LastUTC:                    entry.LastUTC,
		TrimmedTrailingZeroBars:    trimmedTrailingZero,
		KlineGapBars:               klineGapBars,
		RemovedSpecialFundingCount: removedSpecialFunding,
		MissingKlinePeriods:        missingKlinePeriods,
		MissingFundingPeriods:      missingFundingPeriods,
		MissingMetricsDates:        missingMetricsDates,
		MetricsNullCounts:          metricsNullCounts,
		BoundaryNotes:              symData.boundaryNotes,
	}
	return entry, report, nil
}

func collectUncoveredDays(cov dateCoverage, start, endExclusive time.Time) []string {
	var missing []string
	for day := truncateUTCDay(start); day.Before(endExclusive); day = day.AddDate(0, 0, 1) {
		if !cov.coversDay(day) {
			missing = append(missing, day.Format("2006-01-02"))
		}
	}
	return missing
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

func isMetricsColumnName(col string) bool {
	switch col {
	case "open_interest", "oi_value", "ls_account_ratio", "top_ls_account_ratio", "top_ls_position_ratio":
		return true
	default:
		return false
	}
}

func formatVisionCell(
	col string,
	k binancevision.KlineRow,
	wireSymbol, sourceID string,
	fundingSum float64,
	fundingCount int64,
	m binancevision.MetricsRow,
	hasMetrics bool,
) string {
	fmtFloat := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	fmtOpt := func(p *float64) string {
		if !hasMetrics || p == nil {
			return ""
		}
		return fmtFloat(*p)
	}
	switch col {
	case "open":
		return fmtFloat(k.Open)
	case "high":
		return fmtFloat(k.High)
	case "low":
		return fmtFloat(k.Low)
	case "close":
		return fmtFloat(k.Close)
	case "volume":
		return fmtFloat(k.Volume)
	case "quote_volume":
		return fmtFloat(k.QuoteVolume)
	case "trade_num":
		return strconv.FormatInt(k.TradeCount, 10)
	case "taker_buy_volume":
		return fmtFloat(k.TakerBuyVolume)
	case "taker_buy_quote_volume":
		return fmtFloat(k.TakerBuyQuoteVolume)
	case "provider_id":
		return "binance"
	case "source_id":
		return sourceID
	case "provider_symbol":
		return wireSymbol
	case "close_time":
		return k.CloseTime.UTC().Format(time.RFC3339Nano)
	case "funding_rate":
		return fmtFloat(fundingSum)
	case "funding_count":
		return strconv.FormatInt(fundingCount, 10)
	case "open_interest":
		return fmtOpt(m.OpenInterest)
	case "oi_value":
		return fmtOpt(m.OIValue)
	case "ls_account_ratio":
		return fmtOpt(m.LSAccountRatio)
	case "top_ls_account_ratio":
		return fmtOpt(m.TopLSAccountRatio)
	case "top_ls_position_ratio":
		return fmtOpt(m.TopLSPositionRatio)
	default:
		return ""
	}
}
