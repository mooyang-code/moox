package command

import (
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
		Long: "内置与因子引擎同源的编译器与执行器，用于在本地离线列出可用函数、校验 YAML 因子定义或在本地 K 线 CSV 上试算输出，\n" +
			"无需安装 Go 工具链，也不依赖服务端连接。",
	}
	localCmd.AddCommand(
		newFactorLocalFunctionsCommand(),
		newFactorLocalCheckCommand(),
		newFactorLocalEvalCommand(),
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
	var library, input, output, freq string
	var workers int
	var observedGrid bool
	var factorIDs, params []string
	cmd := &cobra.Command{
		Use:          "eval",
		Short:        "离线在本地 K 线 CSV 上试算因子表达式并输出 CSV",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return tool.RunEval(tool.EvalOptions{
				Library:      library,
				Input:        input,
				Output:       output,
				Freq:         freq,
				Workers:      workers,
				FactorIDs:    splitCSVFlags(factorIDs),
				Params:       splitCSVFlags(params),
				ObservedGrid: observedGrid,
			}, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&library, "library", "", "YAML 因子库文件（必填）")
	cmd.Flags().StringArrayVar(&factorIDs, "factor-id", nil, "要试算的因子 ID（可重复或逗号分隔，必填）")
	cmd.Flags().StringVar(&input, "input", "", "K 线 CSV（data_time、可选 subject_id 与 series_tag、各输入列，必填）")
	cmd.Flags().StringVar(&freq, "freq", "", "源数据频率（1m～1d 规范周期，支持日内偏移，如 1m、5m、15m、30m、45m、1h、1h@15m、4h、1d，必填）")
	cmd.Flags().StringArrayVar(&params, "param", nil, "参数取值 因子ID.参数名=值（可重复或逗号分隔）")
	cmd.Flags().IntVar(&workers, "workers", 4, "本地计算并行度")
	cmd.Flags().BoolVar(&observedGrid, "observed-grid", false, "按输入 CSV 实际出现的交易时刻建网格（适用于含周末/休市跳空的股票序列）")
	cmd.Flags().StringVar(&output, "output", "", "输出 CSV 文件路径（留空打印到标准输出）")
	_ = cmd.MarkFlagRequired("library")
	_ = cmd.MarkFlagRequired("factor-id")
	_ = cmd.MarkFlagRequired("input")
	_ = cmd.MarkFlagRequired("freq")
	return cmd
}
