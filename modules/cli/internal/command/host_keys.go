package command

import (
	"errors"
	"path"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func newHostKeysCommand() *cobra.Command {
	keysCmd := &cobra.Command{
		Use:   "keys",
		Short: "查看或删除控制机登记的网关签名公钥（包装控制机 moox-admin-cli keys）",
	}
	keysCmd.AddCommand(newHostKeysListCommand(), newHostKeysDeleteCommand())
	return keysCmd
}

func newHostKeysListCommand() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:          "list",
		Short:        "列出控制机已登记的全部主机与外部身份签名公钥",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			remote, err := openHostRemoteForCommand(defaultFlag(file, defaultSetupFile))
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
				"keys", "list",
				"--db-path", path.Join(root, "data", "admin", "admin.db"),
			}
			return execRemoteTool(cmd.Context(), cmd, remote, controlHost, argv, nil, 2*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	return cmd
}

func newHostKeysDeleteCommand() *cobra.Command {
	var file, identity string
	var yes bool
	cmd := &cobra.Command{
		Use:          "delete",
		Short:        "删除控制机登记的指定外部身份签名公钥（默认只预览，--yes 才执行）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			identity = strings.TrimSpace(identity)
			if identity == "" {
				return errors.New("--identity 不能为空")
			}
			manifestPath := defaultFlag(file, defaultSetupFile)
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
				"keys", "delete",
				"--db-path", path.Join(root, "data", "admin", "admin.db"),
				"--identity", identity,
			}
			if !yes {
				return remoteToolPreview(cmd, "host_keys_delete", controlHost, argv,
					"删除该外部身份的签名公钥后，对应客户端将立即失去网关访问权限；确认后加 --yes 执行")
			}
			return execRemoteTool(cmd.Context(), cmd, remote, controlHost, argv, nil, 2*time.Minute)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件")
	cmd.Flags().StringVar(&identity, "identity", "", "要删除的外部身份名称，如 moox-cli、scf-collector（必填）")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认删除该身份的签名公钥")
	_ = cmd.MarkFlagRequired("identity")
	return cmd
}
