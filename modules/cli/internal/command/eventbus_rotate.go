package command

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/spf13/cobra"
)

// eventBusRotateFanoutHosts 按轮换后必须下发的安全顺序排列全部主机：
// 1. EventBus 所在主机（先更新 Broker 用户表）→ 2. 控制机（Admin/Monitor 等）→ 3. 其余全部主机（含存储机、交易机、因子机）。
func eventBusRotateFanoutHosts(cfg *topology.Config) []string {
	if cfg == nil {
		return nil
	}
	var order []string
	seen := map[string]bool{}
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		order = append(order, name)
	}
	add(cfg.ComponentHost("eventbus"))
	add(cfg.ControlHost().Name)
	for _, h := range cfg.Hosts() {
		add(h.Name)
	}
	return order
}

func eventBusFanoutCommands(file string, hosts []string) []string {
	cmds := make([]string, 0, len(hosts))
	trimmed := strings.TrimSpace(file)
	for _, h := range hosts {
		if trimmed == "" || trimmed == "./"+topology.FileName {
			cmds = append(cmds, fmt.Sprintf("moox-cli setup deploy --host %s", h))
		} else {
			cmds = append(cmds, fmt.Sprintf("moox-cli setup deploy --file %s --host %s", trimmed, h))
		}
	}
	return cmds
}

func newEventBusRotateCommand() *cobra.Command {
	var file, credential string
	var yes bool
	cmd := &cobra.Command{
		Use:   "rotate",
		Short: "在控制机轮换指定 NATS 角色的 EventBus 凭据，并给出全集群下发清单（默认只预览，--yes 才执行）",
		Long: "经 SSH 在控制机执行 moox-admin-cli eventbus-credentials rotate 替换指定角色的 NATS 令牌（旧令牌立即失效）。\n" +
			"不带 --yes 仅预览控制机与轮换后必须依次执行 setup deploy 的全部主机清单；带 --yes 才真正执行轮换，且全程不打印任何令牌明文。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runEventBusRotate(cmd, file, credential, yes)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&credential, "credential", "", "要轮换的 EventBus NATS 角色名（必填）")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认执行轮换（旧令牌会立即失效，轮换后必须对全部主机 fan-out 部署）")
	_ = cmd.MarkFlagRequired("credential")
	return cmd
}

func runEventBusRotate(cmd *cobra.Command, file, credential string, yes bool) error {
	credential = strings.TrimSpace(credential)
	if credential == "" {
		return errors.New("--credential 不能为空")
	}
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
	controlHost, err := resolveRemoteHost(cfg, "", "admin", false)
	if err != nil {
		return err
	}
	fanoutHosts := eventBusRotateFanoutHosts(cfg)
	nextCommands := eventBusFanoutCommands(file, fanoutHosts)
	root := resolveDeployRoot(cfg)
	argv := []string{
		remoteBinaryPath(cfg, "moox-admin-cli"),
		"eventbus-credentials", "rotate",
		"--db-path", path.Join(root, "data", "admin", "admin.db"),
		"--encryption-key-file", path.Join(root, "secrets", "admin-master.key"),
		"--credential", credential,
		"--confirm",
	}
	if !yes {
		return writePreview(cmd, map[string]any{
			"action":         "eventbus_rotate",
			"control_host":   controlHost,
			"credential":     credential,
			"remote_command": argv,
			"fanout_hosts":   fanoutHosts,
			"next_commands":  nextCommands,
			"note":           "轮换将立即使控制机库中的旧令牌失效；执行后必须按 next_commands 顺序对全部主机执行 setup deploy 下发新凭据并重启受影响组件（含只能出站的因子机，需在局域网内执行）",
		})
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
	defer cancel()
	result, err := remote.Exec(ctx, controlHost, argv, nil)
	if err != nil {
		detail := strings.TrimSpace(result.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(result.Stdout)
		}
		if result.ExitCode != 0 {
			if detail != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), detail)
			}
			return &hostExitError{code: result.ExitCode}
		}
		return err
	}
	return printJSON(cmd.OutOrStdout(), map[string]any{
		"status":        "rotated",
		"control_host":  controlHost,
		"credential":    credential,
		"fanout_hosts":  fanoutHosts,
		"next_commands": nextCommands,
		"note":          "控制机已生成新令牌（已省略令牌内容）；请按 next_commands 顺序立即部署全部主机使新凭据生效",
	})
}
