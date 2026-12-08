package command

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/configinit"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/spf13/cobra"
)

const maxAdminPasswordBytes = 72

// syncLocalAdminPassword 在远端改密成功后同步更新本机加密 moox.secrets.toml（测试里可替换）。
var syncLocalAdminPassword = func(secretsPath, password string) (configinit.SetConfigReport, error) {
	return configinit.SetConfig(secretsPath, "admin.password", password, true, nil, nil)
}

func newSetupSetPasswordCommand() *cobra.Command {
	var file, username string
	cmd := &cobra.Command{
		Use:   "set-password",
		Short: "交互式修改 Web 管理台管理员密码，并同步加密更新本机 moox.secrets.toml",
		Long: "强制在用户自己的交互式终端（TTY）执行：无回显读取并二次确认新密码（1～72 字节），\n" +
			"经 SSH stdin 传给控制机 moox-admin-cli user set-password 更新远端密码，随后原子加密写回本机 moox.secrets.toml 的 admin.password（保留 .bak 备份）。\n" +
			"拒绝命令行参数与管道输入，全程不输出任何密码明文。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSetupSetPassword(cmd, file, username)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件（同时定位同目录的 moox.secrets.toml）")
	cmd.Flags().StringVar(&username, "username", "", "管理员用户名（留空时从本机 moox.secrets.toml 的 admin.username 读取）")
	return cmd
}

func runSetupSetPassword(cmd *cobra.Command, file, username string) error {
	if !stdinIsTerminal(cmd.InOrStdin()) {
		return errors.New("修改管理员密码必须在用户的交互式终端（TTY）中运行，拒绝非终端或管道输入，以免新密码进入 Agent 上下文或命令历史")
	}
	manifestPath, err := resolveSetupFile(file)
	if err != nil {
		return err
	}
	cfg, err := topology.Load(manifestPath)
	if err != nil {
		return err
	}
	secretsPath := topology.SecretsPathFor(cfg.Path())
	username = strings.TrimSpace(username)
	if username == "" {
		secrets, err := topology.LoadSecrets(cfg.Path())
		if err != nil {
			return fmt.Errorf("未指定 --username 且读取本机 %s 失败：%w", secretsPath, err)
		}
		username = strings.TrimSpace(secrets.Admin.Username)
		secrets.Clear()
	}
	if username == "" {
		return errors.New("管理员用户名不能为空；请检查 moox.secrets.toml 中的 admin.username 或显式指定 --username")
	}

	fmt.Fprintf(cmd.ErrOrStderr(), "请输入管理员 %s 的新密码（1～72 字节，不回显）：", username)
	first, err := readHiddenInput(cmd.InOrStdin())
	fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return fmt.Errorf("读取新密码失败：%w", err)
	}
	if first == "" {
		return errors.New("新密码不能为空")
	}
	if len([]byte(first)) > maxAdminPasswordBytes {
		return fmt.Errorf("新密码长度不能超过 %d 字节", maxAdminPasswordBytes)
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "请再次输入管理员 %s 的新密码以确认（不回显）：", username)
	second, err := readHiddenInput(cmd.InOrStdin())
	fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return fmt.Errorf("读取确认密码失败：%w", err)
	}
	if first != second {
		return errors.New("两次输入的密码不一致，未执行修改")
	}

	remote, err := openHostRemoteForCommand(manifestPath)
	if err != nil {
		return err
	}
	defer remote.Close()
	controlHost, err := resolveRemoteHost(remote.manifest, "", "admin", false)
	if err != nil {
		return err
	}
	root := resolveDeployRoot(remote.manifest)
	argv := []string{
		remoteBinaryPath(remote.manifest, "moox-admin-cli"),
		"user", "set-password",
		"--db-path", path.Join(root, "data", "admin", "admin.db"),
		"--username", username,
		"--password-stdin",
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
	defer cancel()
	result, err := remote.Exec(ctx, controlHost, argv, strings.NewReader(first+"\n"))
	if err != nil {
		detail := strings.TrimSpace(result.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(result.Stdout)
		}
		if detail != "" {
			return fmt.Errorf("更新控制机 %s 管理员密码失败：%s（%w）", controlHost, detail, err)
		}
		return fmt.Errorf("更新控制机 %s 管理员密码失败：%w", controlHost, err)
	}

	report, syncErr := syncLocalAdminPassword(secretsPath, first)
	if syncErr != nil {
		return fmt.Errorf("控制机 %s 管理员密码已更新，但同步本机 %s 失败：%v；请手动运行 `moox-cli config set --file %s admin.password --yes` 补齐本地密码",
			controlHost, secretsPath, syncErr, secretsPath)
	}
	out := map[string]any{
		"status":         "updated",
		"host":           controlHost,
		"username":       username,
		"secrets_synced": true,
	}
	if report.Backup != "" {
		out["backup"] = report.Backup
	}
	return writeSetupJSON(cmd, out)
}
