package command

import (
	"path/filepath"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/configinit"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	"github.com/spf13/cobra"
)

// runConfigInit 是录入页的入口，测试里替换。
var runConfigInit = configinit.Run

func newConfigInitCommand() *cobra.Command {
	var output string
	var timeout time.Duration
	var replace bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "在本机打开一次性表单，填写部署信息，默认写入 ~/.config/moox/moox.toml 与 moox.secrets.toml",
		Long: `在本机起一个只监听 127.0.0.1 的一次性页面，并用系统浏览器打开。
页面分步填写：腾讯云密钥（先验证）、服务器（数据存储、管理台、可选的交易服务器与因子机）、管理员账号。
腾讯云服务器只填公网 IP 和 SSH 登录方式，地域与规格按 IP 从当前账号识别，不在账号下的 IP 不能使用；
因子机是局域网或家里的一台 Linux 机器，只出站连接，提交前要通过环境检测。各服务按服务器用途自动部署，
确认后默认写入用户级配置目录 ~/.config/moox/（权限 0700）下的两份文件（权限都是 0600）：
明文的 moox.toml（拓扑与部署参数，不含秘密）和同目录加密保存的 moox.secrets.toml（管理员与腾讯云密钥，解密密钥存放在系统钥匙串）。
这样在电脑任意目录下通过 moox skill 调用 moox-cli 都能直接连接服务端，升级版本时也无需搬移配置文件。

填写的内容只在本机处理，不会经过 Agent：命令只输出「已生成」、文件路径和主机 ID。
如果在 Agent 里运行，请在弹出的浏览器页面里填写，不要把密码贴到对话里。

两份目标文件任何一份已存在时默认不覆盖；用户确认要重新填写时加 --replace：提交后先把旧的两份改名为
<文件名>.bak-<时间> 再写新的（输出里的 backups 列出备份路径），关掉页面或超时不提交则旧文件原样不动。
页面超过 --timeout（默认 1 小时，页面上有倒计时）没有提交会自动关闭，不写任何文件。
示例里的其余配置（保留期、日志等）保持默认值，之后直接编辑 moox.toml，或用 moox-cli config get / config set 查看和修改。`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			target, err := topology.ResolveInitOutputPath(output)
			if err != nil {
				return err
			}
			ensureDir := false
			if defaultDir, dirErr := topology.DefaultUserConfigDir(); dirErr == nil {
				if absDefault, absErr := filepath.Abs(defaultDir); absErr == nil && filepath.Dir(target) == absDefault {
					ensureDir = true
				}
			}
			result, err := runConfigInit(cmd.Context(), configinit.Options{
				Output:    target,
				EnsureDir: ensureDir,
				Timeout:   timeout,
				Notice:    cmd.ErrOrStderr(),
				Replace:   replace,
			})
			if err != nil {
				return err
			}
			out := map[string]any{
				"status": "written", "path": result.Path, "secrets_path": result.SecretsPath, "hosts": result.Hosts,
				"next": "运行 moox-cli setup validate",
			}
			if len(result.Backups) > 0 {
				out["backups"] = result.Backups
			}
			return writeSetupJSON(cmd, out)
		},
	}
	cmd.Flags().StringVar(&output, "output", "", "生成的 moox.toml 路径（默认 $MOOX_CONFIG 或 ~/.config/moox/moox.toml），秘密文件写在同一目录；任何一份已存在时拒绝覆盖，除非加 --replace")
	cmd.Flags().BoolVar(&replace, "replace", false, "已有配置时允许重新填写：提交后先把旧的两份改名为 <文件名>.bak-<时间> 再写新的，不提交则不动")
	cmd.Flags().DurationVar(&timeout, "timeout", configinit.DefaultTimeout, "页面有效期，超时自动关闭")
	return cmd
}
