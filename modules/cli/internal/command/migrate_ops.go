package command

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func newStrategyMigrateDBCommand() *cobra.Command {
	var file, host string
	var yes bool
	cmd := &cobra.Command{
		Use:   "migrate-db",
		Short: "对已有策略 SQLite 库执行增量 schema 迁移并刷新 data-format（默认只预览，--yes 才执行）",
		Long: "经 SSH 在策略主机执行 moox-strategy migrate-db，仅当既有 data-format 有效且仅存在允许增量迁移的 schema 差异时执行单事务无损表重建并刷新 data-format。\n" +
			"执行 --yes 前须先停掉 strategy 服务并备份 <部署根>/data/strategy/strategy.db（含 -wal/-shm）与 data-format；首次从旧版本升级时须先用 host put 上传新版 moox-strategy 到临时路径再执行。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRemoteMigrateCommand(cmd, remoteMigrateSpec{
				action:    "strategy_migrate_db",
				component: "strategy",
				binary:    "moox-strategy",
				subcmd:    "migrate-db",
				confRel:   path.Join("config", "strategy", "app.yaml"),
				note:      "执行前必须先停掉 strategy 服务（moox-cli setup stop --host <主机> --component strategy --yes）并在部署根外备份 data/strategy/strategy.db（含 -wal/-shm）与 data-format",
			}, file, host, yes)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&host, "host", "", "策略所在主机（默认按 moox.toml 自动定位）")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认执行策略库迁移与 data-format 更新")
	return cmd
}

func newEventBusMigrateFormatCommand() *cobra.Command {
	var file, host string
	var yes bool
	cmd := &cobra.Command{
		Use:   "migrate-format",
		Short: "在流拓扑未变且事件协议向后兼容时刷新 EventBus data-format（默认只预览，--yes 才执行）",
		Long: "经 SSH 在 EventBus 主机执行 moox-eventbus migrate-format，校验 JetStream 流拓扑摘要完全一致后刷新 data-format。\n" +
			"执行 --yes 前须先停掉 eventbus 服务并备份 <部署根>/data/eventbus/data-format；首次从旧版本升级时须先用 host put 上传新版 moox-eventbus 到临时路径再执行。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runRemoteMigrateCommand(cmd, remoteMigrateSpec{
				action:    "eventbus_migrate_format",
				component: "eventbus",
				binary:    "moox-eventbus",
				subcmd:    "migrate-format",
				confRel:   path.Join("config", "eventbus", "app.yaml"),
				note:      "执行前必须先停掉 eventbus 服务（moox-cli setup stop --host <主机> --component eventbus --yes）并在部署根外备份 data/eventbus/data-format",
			}, file, host, yes)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&host, "host", "", "EventBus 所在主机（默认按 moox.toml 自动定位）")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认刷新 EventBus data-format")
	return cmd
}

type remoteMigrateSpec struct {
	action    string
	component string
	binary    string
	subcmd    string
	confRel   string
	note      string
}

func runRemoteMigrateCommand(cmd *cobra.Command, spec remoteMigrateSpec, file, host string, yes bool) error {
	manifestPath, err := resolveSetupFile(file)
	if err != nil {
		return err
	}
	remote, err := openHostRemoteForCommand(manifestPath)
	if err != nil {
		return err
	}
	defer remote.Close()
	cfg := remote.manifest
	targetHost, err := resolveRemoteHost(cfg, host, spec.component, false)
	if err != nil {
		return err
	}
	root := resolveDeployRoot(cfg)
	argv := []string{
		remoteBinaryPath(cfg, spec.binary),
		spec.subcmd,
		"--config", path.Join(root, spec.confRel),
		"--yes",
	}
	if !yes {
		return writePreview(cmd, map[string]any{
			"action":         spec.action,
			"host":           targetHost,
			"component":      spec.component,
			"remote_command": argv,
			"note":           spec.note,
		})
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
	defer cancel()
	result, err := remote.Exec(ctx, targetHost, argv, nil)
	if err != nil {
		detail := strings.TrimSpace(result.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(result.Stdout)
		}
		if detail == "" {
			return fmt.Errorf("在主机 %s 执行 %s %s 失败：%w", targetHost, spec.binary, spec.subcmd, err)
		}
		return fmt.Errorf("在主机 %s 执行 %s %s 失败：%s", targetHost, spec.binary, spec.subcmd, detail)
	}
	_, err = fmt.Fprint(cmd.OutOrStdout(), result.Stdout)
	return err
}
