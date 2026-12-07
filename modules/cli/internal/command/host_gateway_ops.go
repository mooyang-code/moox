package command

import (
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const hostGatewayComponent = "host-gateway"

func newHostGatewayCommand() *cobra.Command {
	gwCmd := &cobra.Command{
		Use:   "gateway",
		Short: "主机网关（moox-host-gateway-cli）本地诊断：磁盘路由快照、配置校验与就绪检查",
		Long: "经 SSH 在 --host 指定的主机上执行部署根里的 moox-host-gateway-cli，用于对比磁盘路由快照（区别于 Admin 视角的 host routes）、校验配置与本机就绪状态。\n" +
			"若目标为只能出站的主机，SSH 诊断需在局域网内执行。",
	}
	gwCmd.AddCommand(
		newHostGatewayRoutesCommand(),
		newHostGatewayCheckConfigCommand(),
		newHostGatewayHealthCommand(),
	)
	return gwCmd
}

func newHostGatewayRoutesCommand() *cobra.Command {
	var file, hostFlag, configPath string
	cmd := &cobra.Command{
		Use:          "routes",
		Short:        "查看指定主机本地磁盘保存的网关路由快照（与 Admin 视角的 host routes 交叉核对）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, "", true)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, hostGatewayComponent, "app.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-host-gateway-cli"),
				"routes",
				"--config", cfgPath,
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "目标主机 ID（必填）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖目标机上的 host-gateway/app.yaml 路径")
	_ = cmd.MarkFlagRequired("host")
	return cmd
}

func newHostGatewayCheckConfigCommand() *cobra.Command {
	var file, hostFlag, configPath string
	cmd := &cobra.Command{
		Use:          "check-config",
		Short:        "校验指定主机上的 host-gateway 配置文件与身份证书密钥",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, "", true)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, hostGatewayComponent, "app.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-host-gateway-cli"),
				"check-config",
				"--config", cfgPath,
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "目标主机 ID（必填）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖目标机上的 host-gateway/app.yaml 路径")
	_ = cmd.MarkFlagRequired("host")
	return cmd
}

func newHostGatewayHealthCommand() *cobra.Command {
	var file, hostFlag, configPath, urlFlag string
	cmd := &cobra.Command{
		Use:          "health",
		Short:        "在指定主机本机检查 host-gateway 的 /readyz 就绪状态",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, "", true)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, hostGatewayComponent, "app.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-host-gateway-cli"),
				"health",
				"--config", cfgPath,
			}
			if urlFlag = strings.TrimSpace(urlFlag); urlFlag != "" {
				argv = append(argv, "--url", urlFlag)
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "目标主机 ID（必填）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖目标机上的 host-gateway/app.yaml 路径")
	cmd.Flags().StringVar(&urlFlag, "url", "", "覆盖目标机健康检查 URL（留空从配置读取）")
	_ = cmd.MarkFlagRequired("host")
	return cmd
}
