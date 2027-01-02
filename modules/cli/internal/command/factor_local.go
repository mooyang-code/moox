package command

import (
	"errors"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/packages/factorexpr/tool"
	"github.com/spf13/cobra"
)

func splitCSVFlags(values []string) []string {
	var out []string
	for _, v := range values {
		for _, item := range strings.Split(v, ",") {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
	}
	return out
}

func newFactorLocalCommand() *cobra.Command {
	localCmd := &cobra.Command{
		Use:   "local",
		Short: "因子表达式离线工具（纯本机执行，不读 moox.toml、不连网、零 Go 依赖）",
		Long: "内置与因子引擎同源的编译器与执行器，用于在本地离线列出可用函数、校验 YAML 因子定义、\n" +
			"对 CSV / Parquet / 归档 .csv.gz 目录或研究快照目录做 6 Tips 数据体检、试算输出、单/多因子信号研究报告与六维鲁棒性压力测试，\n" +
			"无需安装 Go 工具链，也不依赖服务端连接。",
	}
	localCmd.AddCommand(
		newFactorLocalFunctionsCommand(),
		newFactorLocalCheckCommand(),
		newFactorLocalEvalCommand(),
		newFactorLocalInspectCommand(),
		newFactorLocalReportCommand(),
		newFactorLocalStressCommand(),
	)
	return localCmd
}

func newFactorLocalFunctionsCommand() *cobra.Command {
	var asJSON, asMarkdown bool
	cmd := &cobra.Command{
		Use:          "functions",
		Short:        "离线列出因子表达式支持的全部函数（与引擎同源）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return tool.RunFunctions(tool.FunctionsOptions{JSON: asJSON, Markdown: asMarkdown}, cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "以 JSON 输出函数清单")
	cmd.Flags().BoolVar(&asMarkdown, "markdown", false, "以 Markdown 表格输出函数清单")
	return cmd
}

func newFactorLocalCheckCommand() *cobra.Command {
	var library string
	var factorIDs []string
	cmd := &cobra.Command{
		Use:          "check",
		Short:        "离线编译检查 YAML 因子库文件，输出类型、输入列、回看期与规范文本",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return tool.RunCheck(tool.CheckOptions{
				Library:   library,
				FactorIDs: splitCSVFlags(factorIDs),
			}, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&library, "library", "", "YAML 因子库文件（[{factor_id, name, spec}]，必填）")
	cmd.Flags().StringArrayVar(&factorIDs, "factor-id", nil, "只检查这些因子（可重复或逗号分隔）")
	_ = cmd.MarkFlagRequired("library")
	return cmd
}

func newFactorLocalEvalCommand() *cobra.Command {
	var library, input, datasetID, bar, output, freq, from, to string
	var workers int
	var observedGrid, fillGaps, noFillGaps bool
	var factorIDs, params []string
	cmd := &cobra.Command{
		Use:          "eval",
		Short:        "离线在本地 K 线 CSV/Parquet、归档目录或研究快照目录上试算因子表达式并输出 CSV",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("fill-gaps") && fillGaps && noFillGaps {
				return errors.New("--fill-gaps 与 --no-fill-gaps 不能同时冲突指定")
			}
			return tool.RunEval(tool.EvalOptions{
				Library:      library,
				Input:        input,
				DatasetID:    datasetID,
				Bar:          bar,
				Output:       output,
				Freq:         freq,
				From:         from,
				To:           to,
				Workers:      workers,
				FactorIDs:    splitCSVFlags(factorIDs),
				Params:       splitCSVFlags(params),
				ObservedGrid: observedGrid,
				NoFillGaps:   noFillGaps || !fillGaps,
			}, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&library, "library", "", "YAML 因子库文件（必填）")
	cmd.Flags().StringArrayVar(&factorIDs, "factor-id", nil, "要试算的因子 ID（可重复或逗号分隔，必填）")
	cmd.Flags().StringVar(&input, "input", "", "K 线 CSV / .csv.gz / .parquet 文件、归档分区目录或研究快照目录（必填）")
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "研究快照数据集 ID（--input 为多数据集快照目录时必填）")
	cmd.Flags().StringVar(&bar, "bar", "", "研究快照频率（--input 为多频率快照目录时必填，可替代 --freq）")
	cmd.Flags().StringVar(&freq, "freq", "", "源数据频率（1m～1d 规范周期，支持日内偏移，如 1m、5m、15m、30m、45m、1h、1h@15m、4h、1d；非快照输入必填）")
	cmd.Flags().StringVar(&from, "from", "", "起始输入数据时间（含，RFC3339 或 UTC 日期；按原始行过滤，需自行预留回看期）")
	cmd.Flags().StringVar(&to, "to", "", "结束数据时间（不含，RFC3339 或 UTC 日期）")
	cmd.Flags().StringArrayVar(&params, "param", nil, "参数取值 因子ID.参数名=值（可重复或逗号分隔）")
	cmd.Flags().IntVar(&workers, "workers", 4, "本地计算并行度")
	cmd.Flags().BoolVar(&observedGrid, "observed-grid", false, "按输入数据实际出现的交易时刻建网格（适用于含周末/休市跳空的股票序列）")
	cmd.Flags().BoolVar(&fillGaps, "fill-gaps", true, "按生产 seriesstore 规则（prev_close/zero/prev）填充单标的内部缺期并支持 is_filled")
	cmd.Flags().BoolVar(&noFillGaps, "no-fill-gaps", false, "关闭缺期填充，保留旧的回看窗口空洞屏蔽模式")
	cmd.Flags().StringVar(&output, "output", "", "输出 CSV 文件路径（留空打印到标准输出）")
	_ = cmd.MarkFlagRequired("library")
	_ = cmd.MarkFlagRequired("factor-id")
	_ = cmd.MarkFlagRequired("input")
	return cmd
}

func newFactorLocalInspectCommand() *cobra.Command {
	var input, datasetID, bar, from, to, freq, format, output string
	var columns []string
	cmd := &cobra.Command{
		Use:          "inspect",
		Short:        "离线执行数据 6 Tips 体检（覆盖率、起止范围、真实更新频率、零值与分位数分布）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return tool.RunInspect(tool.InspectOptions{
				Input:     input,
				DatasetID: datasetID,
				Bar:       bar,
				Columns:   splitCSVFlags(columns),
				From:      from,
				To:        to,
				Freq:      freq,
				Format:    format,
				Output:    output,
			}, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&input, "input", "", "K 线 CSV / .csv.gz / .parquet 文件、归档分区目录或研究快照目录（必填）")
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "研究快照数据集 ID（--input 为多数据集快照目录时必填）")
	cmd.Flags().StringVar(&bar, "bar", "", "研究快照频率（--input 为多频率快照目录时必填）")
	cmd.Flags().StringArrayVar(&columns, "columns", nil, "待体检的列名（可重复或逗号分隔；留空体检全部非系统列）")
	cmd.Flags().StringVar(&from, "from", "", "起始数据时间（含，RFC3339 或 UTC 日期）")
	cmd.Flags().StringVar(&to, "to", "", "结束数据时间（不含，RFC3339 或 UTC 日期）")
	cmd.Flags().StringVar(&freq, "freq", "", "数据频率标签（可选，不传时尝试从 dataset.json 或快照清单读取）")
	cmd.Flags().StringVar(&format, "format", "markdown", "输出格式：markdown | json | csv")
	cmd.Flags().StringVar(&output, "output", "", "输出文件路径（留空打印到标准输出）")
	_ = cmd.MarkFlagRequired("input")
	return cmd
}

func newFactorLocalReportCommand() *cobra.Command {
	var library, input, datasetID, bar, freq, from, to, horizonsText, decayText, priceCol, adjCol, groupCol, seriesTag, format, output string
	var workers, quantiles int
	var observedGrid, fillGaps, noFillGaps bool
	var factorIDs, params []string
	cmd := &cobra.Command{
		Use:          "report",
		Short:        "离线生成单因子或批量多因子信号评估报告（IC/RankIC、分层单调性、多空、衰减与分组中性化）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("fill-gaps") && fillGaps && noFillGaps {
				return errors.New("--fill-gaps 与 --no-fill-gaps 不能同时冲突指定")
			}
			if quantiles < 2 || quantiles > 20 {
				return fmt.Errorf("--quantiles 必须在 2～20 之间，得到 %d", quantiles)
			}
			horizons, err := tool.ParsePositiveIntList(horizonsText, "--horizons")
			if err != nil {
				return err
			}
			decayLags, err := tool.ParsePositiveIntList(decayText, "--decay-lags")
			if err != nil {
				return err
			}
			return tool.RunReport(tool.ReportOptions{
				Library:      library,
				FactorIDs:    splitCSVFlags(factorIDs),
				Input:        input,
				DatasetID:    datasetID,
				Bar:          bar,
				Freq:         freq,
				From:         from,
				To:           to,
				Horizons:     horizons,
				DecayLags:    decayLags,
				Quantiles:    quantiles,
				PriceCol:     priceCol,
				AdjCol:       adjCol,
				GroupCol:     groupCol,
				SeriesTag:    seriesTag,
				Params:       splitCSVFlags(params),
				Workers:      workers,
				ObservedGrid: observedGrid,
				NoFillGaps:   noFillGaps || !fillGaps,
				Format:       format,
				Output:       output,
			}, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&library, "library", "", "YAML 因子库文件（必填）")
	cmd.Flags().StringArrayVar(&factorIDs, "factor-id", nil, "要评估的因子 ID（可重复或逗号分隔；留空评估库内全部因子）")
	cmd.Flags().StringVar(&input, "input", "", "K 线 CSV / .csv.gz / .parquet 文件、归档分区目录或研究快照目录（必填）")
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "研究快照数据集 ID（--input 为多数据集快照目录时必填）")
	cmd.Flags().StringVar(&bar, "bar", "", "研究快照频率（--input 为多频率快照目录时必填，可替代 --freq）")
	cmd.Flags().StringVar(&freq, "freq", "", "源数据频率（1m～1d 规范周期，支持日内偏移；非快照输入必填）")
	cmd.Flags().StringVar(&from, "from", "", "起始输入数据时间（含，RFC3339 或 UTC 日期；按原始行过滤，需自行预留回看期）")
	cmd.Flags().StringVar(&to, "to", "", "结束数据时间（不含，RFC3339 或 UTC 日期）")
	cmd.Flags().StringVar(&horizonsText, "horizons", "1,5,20", "前瞻期数列表（逗号分隔正整数，默认 1,5,20）")
	cmd.Flags().StringVar(&decayText, "decay-lags", "1,2,3,5,10", "信号自相关与增量前瞻衰减滞后期（默认 1,2,3,5,10）")
	cmd.Flags().IntVar(&quantiles, "quantiles", 5, "分层组数（2～20，默认 5）")
	cmd.Flags().StringVar(&priceCol, "price-col", "close", "用于计算前瞻收益的价格列名（默认 close）")
	cmd.Flags().StringVar(&adjCol, "adj-col", "", "股票后复权因子列名（如 adj_factor；留空按未复权价格算前瞻收益）")
	cmd.Flags().StringVar(&groupCol, "group-col", "", "行业/板块分组列名（如 sw_l1；传入后额外输出分组中性化与分行业 IC）")
	cmd.Flags().StringVar(&seriesTag, "series-tag", "", "仅评估指定 series_tag（可选）")
	cmd.Flags().StringArrayVar(&params, "param", nil, "参数取值 因子ID.参数名=值（可重复或逗号分隔）")
	cmd.Flags().IntVar(&workers, "workers", 4, "本地计算并行度")
	cmd.Flags().BoolVar(&observedGrid, "observed-grid", false, "按输入数据实际交易时刻建网格（适用于含休市跳空的股票序列）")
	cmd.Flags().BoolVar(&fillGaps, "fill-gaps", true, "按生产 seriesstore 规则填充单标的内部缺期并支持 is_filled")
	cmd.Flags().BoolVar(&noFillGaps, "no-fill-gaps", false, "关闭缺期填充，保留旧的回看窗口空洞屏蔽模式")
	cmd.Flags().StringVar(&format, "format", "markdown", "输出格式：markdown | json | csv")
	cmd.Flags().StringVar(&output, "output", "", "输出文件路径（留空打印到标准输出）")
	_ = cmd.MarkFlagRequired("library")
	_ = cmd.MarkFlagRequired("input")
	return cmd
}

func newFactorLocalStressCommand() *cobra.Command {
	var library, input, datasetID, bar, freq, from, to, priceCol, openCol, adjCol, groupCol, liquidityCol, capCol, seriesTag, ideaID, trialLog, format, output string
	var horizon, quantiles, liquidityWindow, workers, trials int
	var observedGrid, fillGaps, noFillGaps, noTrialLog bool
	var factorIDs, params []string
	cmd := &cobra.Command{
		Use:          "stress",
		Short:        "离线执行因子六维鲁棒性压力测试（去量级、Delay+1、参数邻域、流动性收缩、分组中性化与 Deflated Sharpe）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("fill-gaps") && fillGaps && noFillGaps {
				return errors.New("--fill-gaps 与 --no-fill-gaps 不能同时冲突指定")
			}
			if horizon < 1 {
				return fmt.Errorf("--horizon 必须为正整数，得到 %d", horizon)
			}
			if quantiles < 2 || quantiles > 20 {
				return fmt.Errorf("--quantiles 必须在 2～20 之间，得到 %d", quantiles)
			}
			if liquidityWindow < 1 {
				return fmt.Errorf("--liquidity-window 必须为正整数，得到 %d", liquidityWindow)
			}
			if trials < 0 {
				return fmt.Errorf("--trials 不能为负数，得到 %d", trials)
			}
			return tool.RunStress(tool.StressOptions{
				Library:         library,
				FactorIDs:       splitCSVFlags(factorIDs),
				Input:           input,
				DatasetID:       datasetID,
				Bar:             bar,
				Freq:            freq,
				From:            from,
				To:              to,
				Horizon:         horizon,
				Quantiles:       quantiles,
				PriceCol:        priceCol,
				OpenCol:         openCol,
				AdjCol:          adjCol,
				GroupCol:        groupCol,
				LiquidityCol:    liquidityCol,
				CapCol:          capCol,
				LiquidityWindow: liquidityWindow,
				SeriesTag:       seriesTag,
				Params:          splitCSVFlags(params),
				Workers:         workers,
				ObservedGrid:    observedGrid,
				NoFillGaps:      noFillGaps || !fillGaps,
				IdeaID:          ideaID,
				TrialLogPath:    trialLog,
				NoTrialLog:      noTrialLog,
				Trials:          trials,
				Format:          format,
				Output:          output,
			}, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&library, "library", "", "YAML 因子库文件（必填）")
	cmd.Flags().StringArrayVar(&factorIDs, "factor-id", nil, "要压测的因子 ID（可重复或逗号分隔；留空压测库内全部因子）")
	cmd.Flags().StringVar(&input, "input", "", "K 线 CSV / .csv.gz / .parquet 文件、归档分区目录或研究快照目录（必填）")
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "研究快照数据集 ID（--input 为多数据集快照目录时必填）")
	cmd.Flags().StringVar(&bar, "bar", "", "研究快照频率（--input 为多频率快照目录时必填，可替代 --freq）")
	cmd.Flags().StringVar(&freq, "freq", "", "源数据频率（1m～1d 规范周期，支持日内偏移；非快照输入必填）")
	cmd.Flags().StringVar(&from, "from", "", "起始输入数据时间（含，RFC3339 或 UTC 日期；按原始行过滤，需自行预留回看期）")
	cmd.Flags().StringVar(&to, "to", "", "结束数据时间（不含，RFC3339 或 UTC 日期）")
	cmd.Flags().IntVar(&horizon, "horizon", 1, "主评估前瞻期（正整数，默认 1）")
	cmd.Flags().IntVar(&quantiles, "quantiles", 5, "分层组数（2～20，默认 5）")
	cmd.Flags().StringVar(&priceCol, "price-col", "close", "用于计算前瞻收益的价格列名（默认 close）")
	cmd.Flags().StringVar(&openCol, "open-col", "", "开盘价列名（用于 next_open→next_open 压测；留空时若数据含有效正值 open 列自动启用）")
	cmd.Flags().StringVar(&adjCol, "adj-col", "", "股票后复权因子列名（如 adj_factor）")
	cmd.Flags().StringVar(&groupCol, "group-col", "", "行业/板块分组列名（如 sw_l1）")
	cmd.Flags().StringVar(&liquidityCol, "liquidity-col", "", "流动性列名（留空时自动按首个含正值的 amount/quote_volume/circ_mv/total_mv/market_cap/volume*<price-col> 探测）")
	cmd.Flags().StringVar(&capCol, "cap-col", "", "市值列名（留空时自动按首个含正值的 circ_mv/total_mv/market_cap 探测，无则用流动性代理）")
	cmd.Flags().IntVar(&liquidityWindow, "liquidity-window", 20, "流动性滚动均值窗口期（默认 20）")
	cmd.Flags().StringVar(&seriesTag, "series-tag", "", "仅压测指定 series_tag（可选）")
	cmd.Flags().StringArrayVar(&params, "param", nil, "参数取值 因子ID.参数名=值（可重复或逗号分隔）")
	cmd.Flags().IntVar(&workers, "workers", 4, "本地计算并行度")
	cmd.Flags().BoolVar(&observedGrid, "observed-grid", false, "按输入数据实际交易时刻建网格（适用于含休市跳空的股票序列）")
	cmd.Flags().BoolVar(&fillGaps, "fill-gaps", true, "按生产 seriesstore 规则填充单标的内部缺期并支持 is_filled")
	cmd.Flags().BoolVar(&noFillGaps, "no-fill-gaps", false, "关闭缺期填充，保留旧的回看窗口空洞屏蔽模式")
	cmd.Flags().StringVar(&ideaID, "idea-id", "", "研究思路 ID（用于按思路聚合本地 JSONL 累计试验次数与 DSR 折减）")
	cmd.Flags().StringVar(&trialLog, "trial-log", tool.DefaultTrialLogPath, "本地试验日志 JSONL 路径（默认 ./.moox-research-trials.jsonl）")
	cmd.Flags().BoolVar(&noTrialLog, "no-trial-log", false, "不读写本地试验日志（只读临时试跑）")
	cmd.Flags().IntVar(&trials, "trials", 0, "显式指定 DSR 计算用试验次数 M（> 0 时生效，用于离线验算；不关闭试验日志超 50 次红线）")
	cmd.Flags().StringVar(&format, "format", "markdown", "输出格式：markdown | json")
	cmd.Flags().StringVar(&output, "output", "", "输出文件路径（留空打印到标准输出）")
	_ = cmd.MarkFlagRequired("library")
	_ = cmd.MarkFlagRequired("input")
	return cmd
}
