package command

import (
	"github.com/mooyang-code/moox/modules/cli/internal/configinit"
	"github.com/spf13/cobra"
)

// 加密入口，测试里替换。
var encryptConfigFile = func(path string) (bool, error) { return configinit.EncryptFile(path, nil) }

func newConfigEncryptCommand() *cobra.Command {
	var file string
	var secrets bool
	cmd := &cobra.Command{
		Use:   "encrypt",
		Short: "把明文保存的 moox.secrets.toml 加密保存",
		Long: `用本机密钥加密目标 moox.toml 同目录的 moox.secrets.toml（内容不变；moox.toml 是明文，不加密）：密钥存放在系统钥匙串（macOS 钥匙串、Windows 凭据管理器、
Linux Secret Service），没有钥匙串的机器存放在 ~/.config/moox/config.key（0600）。
默认按「--file > $MOOX_CONFIG > ./moox.toml > ~/.config/moox/moox.toml」自动定位。已经加密的文件只核对能否解开，不做改动。命令不输出任何配置内容。`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := resolveConfigAccessPath(file, secrets)
			if err != nil {
				return err
			}
			already, err := encryptConfigFile(path)
			if err != nil {
				return err
			}
			status := "encrypted"
			if already {
				status = "already_encrypted"
			}
			return writeSetupJSON(cmd, map[string]any{"status": status, "path": path})
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 或 moox.secrets.toml 路径（默认依次读 $MOOX_CONFIG、./moox.toml、~/.config/moox/moox.toml）")
	cmd.Flags().BoolVar(&secrets, "secrets", false, "显式指向与当前 moox.toml 同目录的 moox.secrets.toml")
	return cmd
}
