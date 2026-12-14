package command

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const factorEngineComponent = "factor-engine"

func newFactorEngineTuneCommand() *cobra.Command {
	var file, hostFlag, configPath string
	var memoryGiB int64
	var tasks, cpus, series, fields int
	cmd := &cobra.Command{
		Use:   "tune",
		Short: "在因子机上按本机内存与任务规模估算引擎内存配置与 moox.toml 覆盖建议（只读）",
		Long: "经 SSH 在因子机执行 moox-factor-engine tune（自动补 --config <deploy_root>/config/factor-engine/engine.yaml），只打印建议值，不修改任何文件。\n" +
			"若因子机只能出站，本命令需在局域网内执行。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, factorEngineComponent, false)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, factorEngineComponent, "engine.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-factor-engine"),
				"tune",
				"--config", cfgPath,
			}
			if memoryGiB > 0 {
				argv = append(argv, "--memory-gib", strconv.FormatInt(memoryGiB, 10))
			}
			if cmd.Flags().Changed("tasks") {
				argv = append(argv, "--tasks", strconv.Itoa(tasks))
			}
			if cmd.Flags().Changed("cpus") {
				argv = append(argv, "--cpus", strconv.Itoa(cpus))
			}
			if series > 0 {
				argv = append(argv, "--series", strconv.Itoa(series))
			}
			if cmd.Flags().Changed("fields") {
				argv = append(argv, "--fields", strconv.Itoa(fields))
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 factor-engine 所在主机 ID（默认从 moox.toml 解析）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖因子机上的 engine.yaml 路径")
	cmd.Flags().Int64Var(&memoryGiB, "memory-gib", 0, "总内存（GiB；不传时探测因子机本机内存）")
	cmd.Flags().IntVar(&tasks, "tasks", 4, "计划启用的因子任务数")
	cmd.Flags().IntVar(&cpus, "cpus", 0, "CPU 核数（不传时探测因子机本机核数）")
	cmd.Flags().IntVar(&series, "series", 0, "计划启用的序列总数（标的数 × series_tag 数）")
	cmd.Flags().IntVar(&fields, "fields", 7, "数据集数值字段数")
	return cmd
}

func newFactorEngineReconcileCommand() *cobra.Command {
	var file, hostFlag, configPath, healthAddr, taskID string
	var subjects []string
	var yes bool
	cmd := &cobra.Command{
		Use:   "reconcile",
		Short: "离线对账因子任务源数据并重建变更日志位点（须先停引擎；默认只预览，--yes 才执行）",
		Long: "经 SSH 在因子机执行 moox-factor-engine reconcile，将本地时序存储与 Storage 保留期内的数据比对并整段替换，重建变更日志位点。\n" +
			"本地存储同一时刻只能由单进程打开，执行前必须先停止 factor-engine（moox-cli setup stop --host <因子机> --component factor-engine --yes）。\n" +
			"若因子机只能出站，本命令需在局域网内执行。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			taskID = strings.TrimSpace(taskID)
			if taskID == "" {
				return errors.New("--task 不能为空")
			}
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, factorEngineComponent, false)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, factorEngineComponent, "engine.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-factor-engine"),
				"reconcile",
				"--config", cfgPath,
				"--task", taskID,
			}
			for _, sub := range splitCSVFlags(subjects) {
				argv = append(argv, "--subject", sub)
			}
			if healthAddr = strings.TrimSpace(healthAddr); healthAddr != "" {
				argv = append(argv, "--health-addr", healthAddr)
			}
			if !yes {
				return remoteToolPreview(cmd, "factor_engine_reconcile", hostID, argv,
					fmt.Sprintf("执行前必须先停止因子引擎：moox-cli setup stop --host %s --component factor-engine --yes；完成后再 moox-cli setup start-component --host %s --component factor-engine --yes 恢复；确认后加 --yes 执行", hostID, hostID))
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Hour)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 factor-engine 所在主机 ID（默认从 moox.toml 解析）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖因子机上的 engine.yaml 路径")
	cmd.Flags().StringVar(&healthAddr, "health-addr", "", "覆盖引擎健康端口地址（默认 127.0.0.1:11417）")
	cmd.Flags().StringVar(&taskID, "task", "", "要对账的因子任务 ID（必填）")
	cmd.Flags().StringArrayVar(&subjects, "subject", nil, "只对账这些标的（可重复或逗号分隔；留空对账全部本地标的）")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认执行离线对账")
	_ = cmd.MarkFlagRequired("task")
	return cmd
}

func newFactorEngineResetGapLedgerCommand() *cobra.Command {
	var file, hostFlag, configPath, healthAddr string
	var yes bool
	cmd := &cobra.Command{
		Use:   "reset-gap-ledger",
		Short: "离线清空因子机空洞账本（仅清待恢复缺口；Storage 全清重来请用 reset-local-state；须先停引擎；默认只预览，--yes 才执行）",
		Long: "经 SSH 在因子机执行 moox-factor-engine reset-gap-ledger --yes，仅删除待恢复空洞记录与审计历史（保留本地 seriesstore 与水位）。\n" +
			"若 Storage 行数据被整体清空重建（store_id 变化），请改用 factor engine reset-local-state 一并清空本地时序库与水位。\n" +
			"执行前必须先停止 factor-engine；若因子机只能出站，本命令需在局域网内执行。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, factorEngineComponent, false)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, factorEngineComponent, "engine.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-factor-engine"),
				"reset-gap-ledger",
				"--config", cfgPath,
				"--yes",
			}
			if healthAddr = strings.TrimSpace(healthAddr); healthAddr != "" {
				argv = append(argv, "--health-addr", healthAddr)
			}
			if !yes {
				return remoteToolPreview(cmd, "factor_engine_reset_gap_ledger", hostID, argv,
					fmt.Sprintf("将删除因子机 %s 上的全部空洞账本（含待恢复记录与审计历史）；执行前必须先停止因子引擎：moox-cli setup stop --host %s --component factor-engine --yes；确认后加 --yes 执行", hostID, hostID))
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 5*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 factor-engine 所在主机 ID（默认从 moox.toml 解析）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖因子机上的 engine.yaml 路径")
	cmd.Flags().StringVar(&healthAddr, "health-addr", "", "覆盖引擎健康端口地址（默认 127.0.0.1:11417）")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认清空全部空洞账本")
	return cmd
}

func newFactorEngineResetLocalStateCommand() *cobra.Command {
	var file, hostFlag, configPath, healthAddr string
	var yes bool
	cmd := &cobra.Command{
		Use:   "reset-local-state",
		Short: "离线清空因子机全部本地时序库、变更游标、连续水位、参数缓存与空洞账本（全库清数据重来时用，须先停引擎；默认只预览，--yes 才执行）",
		Long: "经 SSH 在因子机执行 moox-factor-engine reset-local-state --yes，一次性删除本地 seriesstore（含旧 Storage store_id 变更游标）、\n" +
			"连续水位 watermarks.json、可变参数缓存 param_cache.json 与全部空洞账本（保留 catalog.json、udf/ 与 lifecycle.json）。\n" +
			"用于测试环境清空 Storage 行数据重新积累的场景；执行前必须先停止 factor-engine；若因子机只能出站，本命令需在局域网内执行。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, factorEngineComponent, false)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, factorEngineComponent, "engine.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-factor-engine"),
				"reset-local-state",
				"--config", cfgPath,
				"--yes",
			}
			if healthAddr = strings.TrimSpace(healthAddr); healthAddr != "" {
				argv = append(argv, "--health-addr", healthAddr)
			}
			if !yes {
				return remoteToolPreview(cmd, "factor_engine_reset_local_state", hostID, argv,
					fmt.Sprintf("将删除因子机 %s 上的本地 seriesstore（含变更游标）、watermarks.json、param_cache.json 与空洞账本；执行前必须先停止因子引擎：moox-cli setup stop --host %s --component factor-engine --yes；完成后再 moox-cli setup start-component --host %s --component factor-engine --yes 恢复；确认后加 --yes 执行", hostID, hostID, hostID))
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 5*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 factor-engine 所在主机 ID（默认从 moox.toml 解析）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖因子机上的 engine.yaml 路径")
	cmd.Flags().StringVar(&healthAddr, "health-addr", "", "覆盖引擎健康端口地址（默认 127.0.0.1:11417）")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认清空因子机全部本地数据状态")
	return cmd
}

func newFactorEngineBackfillCommand() *cobra.Command {
	var file, hostFlag, configPath, healthAddr, taskID string
	var bars int
	var subjects []string
	var yes bool
	cmd := &cobra.Command{
		Use:   "backfill",
		Short: "离线把因子机本地源数据从 Storage 回补到指定根数（须先停引擎；默认只预览，--yes 才执行）",
		Long: "经 SSH 在因子机执行 moox-factor-engine backfill，将任务源数据的本地连续历史补齐到 --bars 指定根数（Storage 保留期内有多少补多少）。\n" +
			"执行前必须先停止 factor-engine；若因子机只能出站，本命令需在局域网内执行。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			taskID = strings.TrimSpace(taskID)
			if taskID == "" || bars <= 0 {
				return errors.New("--task 必填且 --bars 必须大于 0")
			}
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
			if err != nil {
				return err
			}
			defer remote.Close()
			hostID, err := resolveRemoteHost(remote.manifest, hostFlag, factorEngineComponent, false)
			if err != nil {
				return err
			}
			cfgPath := defaultFlag(configPath, remoteConfigPath(remote.manifest, factorEngineComponent, "engine.yaml"))
			argv := []string{
				remoteBinaryPath(remote.manifest, "moox-factor-engine"),
				"backfill",
				"--config", cfgPath,
				"--task", taskID,
				"--bars", strconv.Itoa(bars),
			}
			for _, sub := range splitCSVFlags(subjects) {
				argv = append(argv, "--subject", sub)
			}
			if healthAddr = strings.TrimSpace(healthAddr); healthAddr != "" {
				argv = append(argv, "--health-addr", healthAddr)
			}
			if !yes {
				return remoteToolPreview(cmd, "factor_engine_backfill", hostID, argv,
					fmt.Sprintf("执行前必须先停止因子引擎：moox-cli setup stop --host %s --component factor-engine --yes；完成后再 moox-cli setup start-component --host %s --component factor-engine --yes 恢复；确认后加 --yes 执行", hostID, hostID))
			}
			return execRemoteTool(cmd.Context(), cmd, remote, hostID, argv, nil, 2*time.Hour)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&hostFlag, "host", "", "覆盖 factor-engine 所在主机 ID（默认从 moox.toml 解析）")
	cmd.Flags().StringVar(&configPath, "config", "", "覆盖因子机上的 engine.yaml 路径")
	cmd.Flags().StringVar(&healthAddr, "health-addr", "", "覆盖引擎健康端口地址（默认 127.0.0.1:11417）")
	cmd.Flags().StringVar(&taskID, "task", "", "要回补的因子任务 ID（必填）")
	cmd.Flags().IntVar(&bars, "bars", 0, "每个标的本地连续历史的目标根数（必填）")
	cmd.Flags().StringArrayVar(&subjects, "subject", nil, "只回补这些标的（可重复或逗号分隔；留空回补全部本地标的）")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认执行离线回补")
	_ = cmd.MarkFlagRequired("task")
	_ = cmd.MarkFlagRequired("bars")
	return cmd
}
