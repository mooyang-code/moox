package command

import (
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/cli/internal/browseropen"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/spf13/cobra"
)

// openSystemBrowser 用系统默认浏览器打开管理台页面（测试里替换）。
var openSystemBrowser = browseropen.Open

type consolePageSpec struct {
	Name string
	Path string
	Note string
}

var consolePages = []consolePageSpec{
	{Name: "home", Path: "", Note: "管理台首页"},
	{Name: "secrets", Path: "/#/settings/secrets", Note: "管理台「系统设置 › 密钥管理」：新建、修改、启停或删除密钥"},
	{Name: "monitor", Path: "/#/ops/monitor", Note: "管理台「资源与运维 › 监控告警」：新增、修改或删除消息通知渠道"},
	{Name: "logs", Path: "/#/ops/logs", Note: "管理台「资源与运维 › 日志中心」"},
	{Name: "trade", Path: "/#/trading/live", Note: "管理台「交易管理 › 实盘账户」"},
	{Name: "paper", Path: "/#/trading/paper", Note: "管理台「交易管理 › 模拟账户」"},
	{Name: "testnet", Path: "/#/trading/testnet", Note: "管理台「交易管理 › 测试账户」"},
	{Name: "blocked", Path: "/#/trading/blocked", Note: "管理台「交易管理 › 下架名单」"},
}

func consolePageNames() string {
	names := make([]string, 0, len(consolePages))
	for _, p := range consolePages {
		names = append(names, p.Name)
	}
	return strings.Join(names, "、")
}

func resolveConsolePage(file, page string) (consolePageSpec, string, error) {
	key := strings.ToLower(strings.TrimSpace(page))
	if key == "" {
		key = "home"
	}
	var spec consolePageSpec
	found := false
	for _, item := range consolePages {
		if item.Name == key {
			spec = item
			found = true
			break
		}
	}
	if !found {
		return consolePageSpec{}, "", fmt.Errorf("未知管理台页面 %q（可选：%s）", page, consolePageNames())
	}
	resolved, err := resolveSetupFile(file)
	if err != nil {
		return consolePageSpec{}, "", err
	}
	cfg, err := topology.Load(resolved)
	if err != nil {
		return consolePageSpec{}, "", err
	}
	links := describeSetupConsoleLinks(&setupSnapshot{Manifest: cfg})
	if links == nil || strings.TrimSpace(links.URL) == "" {
		return consolePageSpec{}, "", fmt.Errorf("moox.toml 中未解析到控制机地址，无法拼出管理台 URL")
	}
	return spec, links.URL + spec.Path, nil
}

func runConsoleOpen(cmd *cobra.Command, file, page string, printOnly bool) error {
	spec, targetURL, err := resolveConsolePage(file, page)
	if err != nil {
		return err
	}
	output := map[string]any{
		"page":   spec.Name,
		"url":    targetURL,
		"opened": false,
		"note":   spec.Note,
	}
	if printOnly {
		return printJSON(cmd.OutOrStdout(), output)
	}
	if err := openSystemBrowser(targetURL); err != nil {
		output["error"] = err.Error()
		output["note"] = fmt.Sprintf("当前环境无法自动打开系统浏览器，请手动访问：%s（%s）", targetURL, spec.Note)
		return printJSON(cmd.OutOrStdout(), output)
	}
	output["opened"] = true
	return printJSON(cmd.OutOrStdout(), output)
}

func newConsoleCommand() *cobra.Command {
	consoleCmd := &cobra.Command{
		Use:   "console",
		Short: "Web 管理台：用系统默认浏览器打开指定管理页面",
	}
	var file string
	var printOnly bool
	openCmd := &cobra.Command{
		Use:   "open [home|secrets|monitor|logs|trade|paper|testnet|blocked]",
		Short: "在系统默认浏览器中打开管理台指定页面（默认 home；密钥和通知渠道的增删改请在页面完成）",
		Long: "按 moox.toml 解析控制机地址，在用户本机的系统默认浏览器中打开 Web 管理台页面。\n" +
			"可选页面：" + consolePageNames() + "（留空默认 home）。\n" +
			"若运行环境无图形桌面导致弹页失败，会降级返回 opened=false 与完整 URL 供手动打开；传 --print-only 仅输出 URL 不弹页。",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			page := "home"
			if len(args) == 1 {
				page = args[0]
			}
			return runConsoleOpen(cmd, file, page, printOnly)
		},
	}
	openCmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件（读取控制机地址）")
	openCmd.Flags().BoolVar(&printOnly, "print-only", false, "仅输出目标页面 URL，不调用系统浏览器")
	consoleCmd.AddCommand(openCmd)
	return consoleCmd
}

func newSecretOpenCommand() *cobra.Command {
	var file string
	var printOnly bool
	cmd := &cobra.Command{
		Use:          "open",
		Short:        "在系统默认浏览器中打开管理台「系统设置 › 密钥管理」页面（新建、修改、启停、删除密钥）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runConsoleOpen(cmd, file, "secrets", printOnly)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件（读取控制机地址）")
	cmd.Flags().BoolVar(&printOnly, "print-only", false, "仅输出目标页面 URL，不调用系统浏览器")
	return cmd
}

func init() {
	rootCmd.AddCommand(newConsoleCommand())
}
