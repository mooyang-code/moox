package command

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func newArchiveWorkerCommand() *cobra.Command {
	workerCmd := &cobra.Command{
		Use:   "worker",
		Short: "归档执行器（moox-archive-worker）远端诊断：对象存储自检、读取探针与配置校验",
		Long: "经 SSH 在部署 archive-worker 的主机上执行部署根里的 moox-archive-worker 诊断子命令，自动补齐 --config 路径。\n" +
			"若归档机为只能出站的主机，SSH 诊断需在局域网内执行。",
	}
	workerCmd.AddCommand(
		newArchiveWorkerCheckObjectStoreCommand(),
		newArchiveWorkerProbeCommand(),
		newArchiveWorkerCheckConfigCommand(),
	)
	return workerCmd
}

func newArchiveWorkerCheckObjectStoreCommand() *cobra.Command {
	var file, hostFlag, configPath, key, wantSHA string
	var large bool
	cmd := &cobra.Command{
		Use:   "check-objectstore",
		Short: "在归档机上执行对象存储 S3 冒烟自检或核对指定对象的 SHA-256（无损，不输出凭据）",
		Long: "包装归档机上的 moox-archive-worker objectstore-check，默认使用 <deploy_root>/config/archive-worker/app.yaml。\n" +
			"不带 --key/--sha256 时在 _smoke/ 前缀执行完整上传/校验/篡改拒绝测试；带 --large 额外验证 70MB 大对象单次上传。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			key = strings.TrimSpace(key)
			wantSHA = strings.TrimSpace(wantSHA)
			if (key == "") != (wantSHA == "") {
				return errors.New("--key 与 --sha256 必须同时提供")
			}
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, archiveWorkerComponent, false)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, archiveWorkerComponent, "app.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-archive-worker"),
				"objectstore-check",
				"--config", cfgPath,
			}
			if large {
				argv = append(argv, "--large")
			}
			if key != "" {
				argv = append(argv, "--key", key, "--sha256", wantSHA)
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 10*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 archive-worker 所在主机 ID（默认从 moox.toml 解析）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖归档机上的 app.yaml 路径")
	cmd.Flags().BoolVar(&large, "large", false, "额外测试单次 PUT 一个 70MB 随机对象")
	cmd.Flags().StringVar(&key, "key", "", "只下载校验指定对象键（需配合 --sha256）")
	cmd.Flags().StringVar(&wantSHA, "sha256", "", "期望的对象 SHA-256（需配合 --key）")
	return cmd
}

func newArchiveWorkerProbeCommand() *cobra.Command {
	var file, hostFlag, configPath, space, dataset, span string
	var pageRows, pages int
	cmd := &cobra.Command{
		Use:          "probe",
		Short:        "以归档 worker 身份探针式试读几页 Storage 数据并打印每页耗时（只读）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			space = strings.TrimSpace(space)
			dataset = strings.TrimSpace(dataset)
			if space == "" || dataset == "" {
				return errors.New("--space 与 --dataset 必填")
			}
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, archiveWorkerComponent, false)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, archiveWorkerComponent, "app.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-archive-worker"),
				"probe",
				"--config", cfgPath,
				"--space", space,
				"--dataset", dataset,
			}
			if span = strings.TrimSpace(span); span != "" {
				argv = append(argv, "--span", span)
			}
			if pageRows > 0 {
				argv = append(argv, "--page-rows", strconv.Itoa(pageRows))
			}
			if pages > 0 {
				argv = append(argv, "--pages", strconv.Itoa(pages))
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 5*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 archive-worker 所在主机 ID（默认从 moox.toml 解析）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖归档机上的 app.yaml 路径")
	cmd.Flags().StringVar(&space, "space", "", "空间 ID（必填）")
	cmd.Flags().StringVar(&dataset, "dataset", "", "数据集 ID（必填）")
	cmd.Flags().StringVar(&span, "span", "", "读取区间长度，如 76m（默认沿用 worker 默认值）")
	cmd.Flags().IntVar(&pageRows, "page-rows", 0, "每页行数（默认沿用 worker 默认值）")
	cmd.Flags().IntVar(&pages, "pages", 0, "最多读几页（默认沿用 worker 默认值）")
	_ = cmd.MarkFlagRequired("space")
	_ = cmd.MarkFlagRequired("dataset")
	return cmd
}

func newArchiveWorkerCheckConfigCommand() *cobra.Command {
	var file, hostFlag, configPath string
	cmd := &cobra.Command{
		Use:          "check-config",
		Short:        "在归档机上离线校验 archive-worker 配置文件（只读）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, archiveWorkerComponent, false)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, archiveWorkerComponent, "app.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-archive-worker"),
				"check-config",
				"--config", cfgPath,
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 archive-worker 所在主机 ID（默认从 moox.toml 解析）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖归档机上的 app.yaml 路径")
	return cmd
}
