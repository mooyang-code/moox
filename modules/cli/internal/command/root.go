package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/mooyang-code/moox/modules/cli/internal/gatewayio"
	"github.com/mooyang-code/moox/packages/tracecontext"
)

// 版本信息变量的引用
var (
	Version   string
	BuildTime string
	GitCommit string
)

// 版本标志与全局操作员身份目录标志
var (
	versionFlag       bool
	globalOperatorDir string
)

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "moox-cli",
	Short: "moox-cli 是 MooX 量化系统的命令行工具",
	Long: `moox-cli 是 MooX 量化系统的命令行工具：管理台上的操作和各模块的主要操作都有对应的命令，Agent 通过 moox skill 使用它们。

所有命令默认按「--file > $MOOX_CONFIG > 当前目录 ./moox.toml > 全局 ~/.config/moox/moox.toml」自动查找配置文件，经里面登记的 SSH 配置连接各台主机，不需要手工建隧道或切换工作目录。
写操作里的破坏性命令（删除、重启、改防火墙、切换线上版本等）默认只预览，确认后加 --yes 才执行。
没有专用命令的接口用 gateway call；gateway methods 列出可调用的方法。`,
	PersistentPreRun: func(cmd *cobra.Command, _ []string) {
		if cmd.Flags().Changed("operator-dir") {
			if val, err := cmd.Flags().GetString("operator-dir"); err == nil && strings.TrimSpace(val) != "" {
				cmd.SetContext(gatewayio.WithOperatorDir(cmd.Context(), strings.TrimSpace(val)))
			}
		}
	},
	Run: func(cmd *cobra.Command, args []string) {
		// 如果设置了version标志，显示版本信息并退出
		if versionFlag {
			showVersionInfo()
			return
		}
		cmd.Help()
	},
}

// GetFullVersionInfo 返回完整的版本信息
func GetFullVersionInfo() string {
	if Version == "" {
		Version = "dev"
	}

	return fmt.Sprintf("moox CLI %s", Version)
}

// showVersionInfo 显示版本信息
func showVersionInfo() {
	fmt.Println(GetFullVersionInfo())
}

// Execute adds all child commands to the root command and sets flags appropriately.
func Execute() {
	// 自定义help命令，改为中文描述
	helpCmd := &cobra.Command{
		Use:   "help [command]",
		Short: "查看命令帮助信息",
		Long:  "查看任意命令的详细帮助信息",
		Run: func(c *cobra.Command, args []string) {
			cmd, _, e := c.Root().Find(args)
			if cmd == nil || e != nil {
				c.Root().Usage()
			} else {
				cmd.Help()
			}
		},
	}
	rootCmd.SetHelpCommand(helpCmd)

	// 先执行命令解析，这样可以检查是否使用了--version标志
	mountCommands(rootCmd)
	if code := execute(rootCmd, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

// execute 给这条命令生成一个链路号放进上下文（命令经 cmd.Context() 发出的调用都带着它），返回进程退出码；
// 出错时先打印错误，再打印“链路号：…”，用 moox-cli logs query --trace 按它查经过的各组件的日志。
func execute(root *cobra.Command, stderr io.Writer) int {
	if f := root.PersistentFlags().Lookup("operator-dir"); f != nil {
		_ = f.Value.Set("")
		f.Changed = false
	}
	ctx := tracecontext.Start(context.Background(), "")
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, err)
	fmt.Fprintf(stderr, "链路号：%s\n", tracecontext.FromContext(ctx))
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return coded.ExitCode()
	}
	return 1
}

func init() {
	// 添加版本标志与全局操作员身份目录标志
	rootCmd.Flags().BoolVarP(&versionFlag, "version", "v", false, "显示版本信息")
	rootCmd.PersistentFlags().StringVar(&globalOperatorDir, "operator-dir", "", "这台电脑的操作员身份目录（默认读 $MOOX_OPERATOR_DIR 或 ~/.config/moox）")

	// 禁用默认的completion命令
	rootCmd.CompletionOptions.DisableDefaultCmd = true

}

var mountCommandsOnce sync.Once

// mountCommands 先挂上规格命令，再把挂在规格命令组下的手写命令挂上去（这些组由 mountRPCCommands 建出）。
func mountCommands(root *cobra.Command) {
	mountRPCCommands(root)
	mountCommandsOnce.Do(func() {
		instance, _, err := root.Find([]string{"strategy", "instance"})
		if err != nil || instance == root {
			panic("命令组 strategy instance 不存在")
		}
		instance.AddCommand(newStrategyInstanceDeleteCommand())
		task, _, err := root.Find([]string{"factor", "task"})
		if err != nil || task == root {
			panic("命令组 factor task 不存在")
		}
		task.AddCommand(newFactorTaskStatusCommand(), newFactorTaskApplyCommand())
		factor, _, err := root.Find([]string{"factor"})
		if err != nil || factor == root {
			panic("命令组 factor 不存在")
		}
		factor.AddCommand(newFactorImportCommand(), newFactorLocalCommand())
		fetchPlan, _, err := root.Find([]string{"collector", "fetch-plan"})
		if err != nil || fetchPlan == root {
			panic("命令组 collector fetch-plan 不存在")
		}
		fetchPlan.AddCommand(collectorFetchPlanPauseCmd)
		secret, _, err := root.Find([]string{"secret"})
		if err != nil || secret == root {
			panic("命令组 secret 不存在")
		}
		secret.AddCommand(newSecretOpenCommand())
		archiveGroup, _, err := root.Find([]string{"archive"})
		if err != nil || archiveGroup == root {
			panic("命令组 archive 不存在")
		}
		archiveGroup.AddCommand(newArchiveRecentCommand(), newArchiveWorkerCommand())
		archivePartitions, _, err := root.Find([]string{"archive", "partitions"})
		if err != nil || archivePartitions == root {
			panic("命令组 archive partitions 不存在")
		}
		archivePartitions.AddCommand(newArchivePartitionsDownloadCommand())
		eventbusGroup, _, err := root.Find([]string{"eventbus"})
		if err != nil || eventbusGroup == root {
			panic("命令组 eventbus 不存在")
		}
		eventbusGroup.AddCommand(newEventBusRotateCommand(), newEventBusMigrateFormatCommand())
		strategyGroup, _, err := root.Find([]string{"strategy"})
		if err != nil || strategyGroup == root {
			panic("命令组 strategy 不存在")
		}
		strategyGroup.AddCommand(newStrategyMigrateDBCommand())
		factorEngine, _, err := root.Find([]string{"factor", "engine"})
		if err != nil || factorEngine == root {
			panic("命令组 factor engine 不存在")
		}
		factorEngine.AddCommand(
			newFactorEngineTuneCommand(),
			newFactorEngineReconcileCommand(),
			newFactorEngineResetGapLedgerCommand(),
			newFactorEngineResetLocalStateCommand(),
			newFactorEngineBackfillCommand(),
		)
	})
}
