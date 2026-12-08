package command

import "github.com/spf13/cobra"

func init() {
	rootCmd.AddCommand(newConfigCommand())
}

func newConfigCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "管理本机的 moox.toml 与 moox.secrets.toml",
		Long: `部署配置拆成两份文件，放在同一目录（默认全局目录 ~/.config/moox/，也可通过 $MOOX_CONFIG 或 --file 指定）：明文的 moox.toml（拓扑与部署参数，直接编辑即可）和加密的 moox.secrets.toml（秘密的初始值）。
config init 在本机打开一次性表单，填写部署信息，默认生成 ~/.config/moox/moox.toml 与 moox.secrets.toml；
config path 查看当前生效的配置文件路径、秘密文件路径与操作员身份目录；
config get / config set 读取、修改其中一份里的单个值（默认读 moox.toml，加 --secrets 操作同目录的 moox.secrets.toml，或 --file 指定路径；秘密默认打码；秘密值可以不写在命令行上，见 config set --help）；
config unset 删掉其中一份里的若干个单值键（一次删完只校验一次）；
config encrypt 把明文保存的 moox.secrets.toml 加密保存。
换电脑时把两份文件一起拷过去，再带上解密秘密文件的密钥（系统钥匙串里的，或 ~/.config/moox/config.key）。`,
		SilenceUsage: true,
	}
	cmd.AddCommand(newConfigInitCommand(), newConfigPathCommand(), newConfigEncryptCommand(), newConfigGetCommand(), newConfigSetCommand(), newConfigUnsetCommand())
	return cmd
}
