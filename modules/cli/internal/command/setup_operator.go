package command

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mooyang-code/moox/modules/cli/internal/gatewayio"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deploy"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/identitybundle"
	"github.com/spf13/cobra"
)

// setupOperatorOutput 是 setup operator 的输出。
type setupOperatorOutput struct {
	Status    string `json:"status"`
	KeyFile   string `json:"key_file"`
	PublicKey string `json:"public_key"`
	// Created 为真表示这次新生成了私钥；Registered 为真表示已经在控制机上登记（替换）了公钥。
	Created    bool   `json:"created"`
	Registered bool   `json:"registered"`
	CASHA256   string `json:"ca_sha256,omitempty"`
	Note       string `json:"note,omitempty"`
}

// defaultSetupEnsureOperatorKey 确保这台电脑上有 moox-cli 的签名私钥：已有就原样复用，没有才生成。返回公钥。
func defaultSetupEnsureOperatorKey(directory string) (publicKey string, created bool, err error) {
	key, created, err := identitybundle.EnsureSigningKeyFile(filepath.Join(directory, identitybundle.OperatorKeyFile))
	if err != nil {
		return "", false, err
	}
	return identitybundle.PublicKey(key), created, nil
}

// defaultSetupRegisterIdentity 经 SSH 在控制机上登记（替换）一个不属于主机的身份的公钥。
func defaultSetupRegisterIdentity(ctx context.Context, snapshot *setupSnapshot, identity, publicKey string) error {
	control, err := dialSetupHost(ctx, snapshot.Manifest.ControlHost())
	if err != nil {
		return fmt.Errorf("连接控制机: %w", err)
	}
	defer control.Close()
	return deploy.RegisterIdentity(ctx, control, snapshot.Manifest, identity, publicKey)
}

// defaultSetupSyncOperatorTrust 经控制机 SSH 读取 {部署根}/secrets/moox-ca.crt 并写入本机操作员身份目录，
// 使新电脑仅凭独立 moox-skill 与 moox-cli（无需下载 moox-bundle 重部署控制机）即可访问经控制机中转的只出站主机。
func defaultSetupSyncOperatorTrust(ctx context.Context, snapshot *setupSnapshot, operatorDir string) (string, error) {
	host := snapshot.Manifest.ControlHost()
	control, err := dialSetupHost(ctx, host)
	if err != nil {
		return "", fmt.Errorf("连接控制机读取根证书: %w", err)
	}
	defer control.Close()
	result, err := control.Run(ctx, []string{"sh", "-c", `cat -- "$1/secrets/moox-ca.crt"`, "moox-read-operator-ca", snapshot.Manifest.Paths.DeployRoot}, nil)
	if err != nil {
		return "", fmt.Errorf("读取控制机根证书失败: %w", err)
	}
	sha, err := identitybundle.InstallOperatorTrustFromCA(operatorDir, host.Name, []byte(result.Stdout))
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "another control CA"):
			return "", fmt.Errorf("operator_trust_failed: 这台电脑已登记另一套集群的控制机根证书（%w）；确认线上确实是重装后的新集群后，先删掉 %s 下的 %s 与 %s 再重跑",
				err, operatorDir, identitybundle.OperatorPinFile, identitybundle.OperatorCAFile)
		case strings.Contains(msg, "physical") || strings.Contains(msg, "permissions") || strings.Contains(msg, "ownership"):
			return "", fmt.Errorf("operator_trust_failed: 操作员身份目录 %s 包含符号链接或权限不满足 0700（%w）；请修正目录权限，或设置环境变量 MOOX_OPERATOR_DIR=<真实物理目录>（或传 --operator-dir）",
				operatorDir, err)
		default:
			return "", fmt.Errorf("operator_trust_failed: 保存控制机根证书失败：%w", err)
		}
	}
	return sha, nil
}

func newSetupOperatorCommand(deps setupDeps) *cobra.Command {
	var file string
	var register bool
	var source setupSource
	cmd := &cobra.Command{
		Use:   "operator",
		Short: "准备这台电脑的操作身份：生成 moox-cli 的签名私钥；--register 把公钥登记到已经装好的控制机",
		Long: `moox-cli 用这台电脑上的一把 ed25519 私钥（~/.config/moox/moox-cli.key）给发往各主机网关的请求签名，控制机只登记公钥。
不带参数：本机已有私钥就原样复用，没有才生成；不连任何主机。全新安装时 setup install 的第一步就是它，公钥在部署控制机时登记。
--register：经 SSH 在控制机上把这台电脑的公钥登记为 moox-cli 的公钥，用于已经装好的系统换操作电脑。它会替换原来登记的公钥，
原来那台电脑随即不能再用（两台电脑不能同时用）。这台电脑要能 SSH 上控制机，并且能解开 moox.secrets.toml（解密密钥在系统钥匙串，没有钥匙串的机器在 ~/.config/moox/config.key）。各主机网关在几秒内认新公钥。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := source.resolveOperatorDir(); err != nil {
				return err
			}
			cmd.SetContext(gatewayio.WithOperatorDir(cmd.Context(), source.operatorDir))
			public, created, err := deps.ensureOperatorKey(source.operatorDir)
			if err != nil {
				return err
			}
			output := setupOperatorOutput{Status: "ready", KeyFile: filepath.Join(source.operatorDir, identitybundle.OperatorKeyFile), PublicKey: public, Created: created}
			if register {
				snapshot, err := deps.load(file)
				if err != nil {
					return err
				}
				defer clearSetupSecrets(snapshot)
				_, pinStatErr := os.Lstat(filepath.Join(source.operatorDir, identitybundle.OperatorPinFile))
				hadPin := pinStatErr == nil
				// 先取回并校验控制机根证书与本机身份目录（物理目录/权限/无跨集群 CA 冲突），全部通过后再替换远端控制机登记的公钥，
				// 避免控制机半部署或本机目录校验失败时误把原操作电脑踢下线；若远端登记失败且信任锚为本次新建，自动回滚以免锁死后续重试。
				caSHA, err := deps.syncOperatorTrust(cmd.Context(), snapshot, source.operatorDir)
				if err != nil {
					return err
				}
				if err := deps.registerIdentity(cmd.Context(), snapshot, "moox-cli", public); err != nil {
					if !hadPin {
						_ = identitybundle.RemoveOperatorTrust(source.operatorDir)
					}
					return err
				}
				output.Registered = true
				output.CASHA256 = caSHA
				output.Note = "已替换控制机上登记的 moox-cli 公钥并同步保存控制机根证书（直达主机与经控制机中转的只出站主机均可直接访问），各主机网关约 10 秒内生效；原来登记的那台电脑不能再用"
			}
			return writeSetupJSON(cmd, output)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 的路径（只有 --register 要读）")
	cmd.Flags().BoolVar(&register, "register", false, "经 SSH 在控制机上登记这台电脑的公钥（替换原来登记的）")
	cmd.Flags().StringVar(&source.operatorDir, "operator-dir", "", "这台电脑的操作员身份目录（默认 ~/.config/moox）")
	return cmd
}
