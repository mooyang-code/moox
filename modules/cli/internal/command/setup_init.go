package command

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	setupclient "github.com/mooyang-code/moox/modules/cli/internal/setup/client"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/tlstrust"
	"github.com/spf13/cobra"
)

const defaultSetupConfigDir = "./config/setup"

// setupInitBundle 是元数据种子：业务空间也在里面，随元数据经 metadata apply 写进 Storage。
type setupInitBundle struct {
	SpaceIDs []string
	Calls    []metadataImportCall
}

type setupInitStorage interface {
	Apply(context.Context, []metadataImportCall) (metadataImportSummary, error)
	Verify(context.Context, []metadataImportCall) (metadataImportSummary, error)
	// Missing 只读列出种子里有、Storage 里没有的元数据。
	Missing(context.Context, []metadataImportCall) ([]string, error)
	Close() error
}

type setupInitMetadataCounts struct {
	Planned   int `json:"planned"`
	Applied   int `json:"applied,omitempty"`
	Unchanged int `json:"unchanged"`
}

// setupConsoleLinks 给出管理台入口与安装后需要在页面完成的引导地址（交易所密钥、告警渠道）。
type setupConsoleLinks struct {
	URL        string `json:"url"`
	SecretsURL string `json:"secrets_url"`
	MonitorURL string `json:"monitor_url"`
	Note       string `json:"note"`
}

func describeSetupConsoleLinks(snapshot *setupSnapshot) *setupConsoleLinks {
	if snapshot == nil || snapshot.Manifest == nil {
		return nil
	}
	address := strings.TrimSpace(snapshot.Manifest.ControlHost().Address)
	if address == "" {
		return nil
	}
	base := fmt.Sprintf("https://%s:9527", address)
	return &setupConsoleLinks{
		URL:        base,
		SecretsURL: base + "/#/settings/secrets",
		MonitorURL: base + "/#/ops/monitor",
		Note:       "交易所密钥：只看模拟盘可以先不填，要实盘交易时再到管理台「系统设置 › 密钥管理」录入（币安只读 Key 可选，只用于现货下架检测）；告警通知渠道请到「资源与运维 › 监控告警」录入",
	}
}

type setupInitSummary struct {
	Status           string                  `json:"status"`
	Firewall         setupFirewallSummary    `json:"firewall"`
	BusinessSpaces   int                     `json:"business_spaces"`
	BusinessSpaceIDs []string                `json:"business_space_ids"`
	Admin            setupclient.ApplyResult `json:"admin"`
	// Notification 是 Monitor 告警渠道的检查结果（含是否写入了初始渠道）；尚未配置渠道时附带提醒。
	Notification    *setupNotificationSummary `json:"notification,omitempty"`
	SCFPlan         *setupSCFPlanSummary      `json:"scf_plan,omitempty"`
	LoginAPI        string                    `json:"login_api"`
	Metadata        setupInitMetadataCounts   `json:"metadata"`
	Verification    setupInitMetadataCounts   `json:"verification"`
	CollectionTasks setupBuiltinTasks         `json:"collection_tasks"`
	Console         *setupConsoleLinks        `json:"console,omitempty"`
	BrowserTrust    *setupBrowserTrustSummary `json:"browser_trust,omitempty"`
}

// setupInitStorageSummary 是 setup init --stage storage 的结果。
type setupInitStorageSummary struct {
	Status           string                  `json:"status"`
	BusinessSpaceIDs []string                `json:"business_space_ids"`
	Metadata         setupInitMetadataCounts `json:"metadata"`
	Verification     setupInitMetadataCounts `json:"verification"`
}

func newSetupInitCommand(deps setupDeps) *cobra.Command {
	var file, configDir, storageHost, stage string
	var source setupSource
	cmd := &cobra.Command{
		Use:   "init",
		Short: "导入默认空间、元数据与内置采集任务，写入默认云账号密钥（只建不改）并检查告警渠道",
		Long: `--stage storage 在控制机只装了 Admin、存储机装好之后运行：写入默认云账号密钥、把业务空间与元数据导入 Storage，控制机上的 Collector 等要这些就绪才能启动。
不带 --stage 在全部组件装好后运行：完成全部初始化。初始秘密只含秘密文件 moox.secrets.toml 里的腾讯云默认密钥（tencent-default），规则为只建不改，管理台已有时以管理台为准。
业务空间已在 Storage 时以管理台为准，不比对；告警通知渠道与交易所密钥不在配置文件里填写，这里只检查 Monitor 是否已有告警渠道并在为空时提醒，安装完成后在管理台页面录入。
内置采集任务只补库里没有的（保持停用），补过就重启 Collector 让它建结果数据集；以前删掉的内置任务也会补回来。
因子任务由 setup start-space 导入；部署了数据归档时由 ArchiveMgr 自动为有限保留期的时序数据集补齐归档任务。已经做过的步骤不会重复写入。
云函数代码包从 --source-dir（默认当前目录）下的 modules/collector 构建，元数据种子默认读它下面的 config/setup：
要装哪个分支或工作副本的代码，就把 --source-dir 指到那里，并和 setup deploy、setup start-space 用同一个目录。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if stage != "" && stage != "storage" {
				return errors.New("setup init --stage 只支持 storage")
			}
			if err := source.resolve(cmd.Context(), cmd.ErrOrStderr()); err != nil {
				return err
			}
			bundle, err := deps.loadInitBundle(source.configDir(cmd, configDir))
			if err != nil {
				return err
			}
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			if storageHost == "" {
				storageHost = snapshot.Manifest.StorageHost().Name
			}
			if stage == "storage" {
				result, err := deps.initMetadata(cmd.Context(), snapshot, storageHost, bundle)
				if err != nil {
					return err
				}
				return writeSetupJSON(cmd, result)
			}
			result, err := deps.initStorage(cmd.Context(), snapshot, storageHost, source.root, bundle)
			if err != nil {
				return err
			}
			if result.Notification != nil && result.Notification.Warning != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), "提示：", result.Notification.Warning)
			}
			return writeSetupJSON(cmd, result)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 的路径（同目录要有 moox.secrets.toml）")
	cmd.Flags().StringVar(&configDir, "config-dir", defaultSetupConfigDir, "默认配置目录（不写时取 --source-dir 下的 config/setup）")
	cmd.Flags().StringVar(&source.sourceDir, "source-dir", "", "源码或产物包目录（默认当前目录）：云函数代码包和元数据种子从这里取")
	cmd.Flags().StringVar(&storageHost, "storage-host", "", "部署了 Storage 的主机 ID（默认取 moox.toml 里 storage-primary 所在的主机）")
	cmd.Flags().StringVar(&stage, "stage", "", "只做哪个阶段：storage 只写初始秘密、业务空间与元数据；不填做全部初始化")
	return cmd
}

// runSetupInitMetadata 只做不依赖管理台服务的初始化：初始秘密写进 Admin，业务空间与元数据写进 Storage。
// Admin 在 admin 就有，Storage 经 SSH 访问，所以这一步能排在管理台之前。
func runSetupInitMetadata(ctx context.Context, deps setupDeps, snapshot *setupSnapshot, storageHost string, bundle setupInitBundle) (setupInitStorageSummary, error) {
	if err := applySetupSecrets(ctx, deps, snapshot); err != nil {
		return setupInitStorageSummary{}, err
	}
	metadata, verification, err := applySetupMetadata(ctx, deps, snapshot, storageHost, bundle)
	if err != nil {
		return setupInitStorageSummary{}, err
	}
	return setupInitStorageSummary{
		Status: "ready", BusinessSpaceIDs: bundle.SpaceIDs,
		Metadata:     setupInitMetadataCounts{Planned: metadata.Planned, Applied: metadata.Applied, Unchanged: metadata.Unchanged},
		Verification: setupInitMetadataCounts{Planned: verification.Planned, Unchanged: verification.Unchanged},
	}, nil
}

// applySetupSecrets 经 SecretMgr.EnsureInitialSecret 写入默认云账号密钥（只建不改）。
func applySetupSecrets(ctx context.Context, deps setupDeps, snapshot *setupSnapshot) error {
	_, err := deps.applySecrets(ctx, snapshot)
	return err
}

// applySetupMetadata 导入元数据并核对，重复运行结果不变；数据集建好即可写入，不用另外激活。
func applySetupMetadata(ctx context.Context, deps setupDeps, snapshot *setupSnapshot, storageHost string, bundle setupInitBundle) (metadataImportSummary, metadataImportSummary, error) {
	var empty metadataImportSummary
	storage, err := deps.openInitStorage(ctx, snapshot, storageHost)
	if err != nil {
		return empty, empty, err
	}
	defer storage.Close()
	metadata, err := storage.Apply(ctx, bundle.Calls)
	if err != nil {
		return empty, empty, err
	}
	verification, err := storage.Verify(ctx, bundle.Calls)
	if err != nil {
		return empty, empty, err
	}
	if verification.Applied != 0 || verification.Unchanged != len(bundle.Calls) {
		return empty, empty, fmt.Errorf("metadata_verification_failed: 元数据写入后再核对时仍有缺失")
	}
	return metadata, verification, nil
}

func runSetupInit(
	ctx context.Context,
	deps setupDeps,
	snapshot *setupSnapshot,
	storageHost, sourceRoot string,
	bundle setupInitBundle,
) (setupInitSummary, error) {
	// Open the cloud ingress required by every configured public runtime endpoint
	// before the first Admin/Storage mutation.
	firewall, err := deps.ensureFirewall(ctx, snapshot)
	if err != nil {
		return setupInitSummary{}, fmt.Errorf("检查防火墙失败：%w", err)
	}
	if firewall.Status != "" && firewall.Status != "ready" {
		return setupInitSummary{}, fmt.Errorf("firewall_incomplete: 防火墙没有配置完整（状态 %s，跳过 %d 条）", firewall.Status, firewall.Skipped)
	}
	admin, err := deps.applySecrets(ctx, snapshot)
	if err != nil {
		return setupInitSummary{}, err
	}
	notification, err := deps.checkNotification(ctx, snapshot)
	if err != nil {
		return setupInitSummary{}, fmt.Errorf("检查告警渠道失败：%w", err)
	}
	// Timer 采集计划：保证代码包是这次的版本（不是或没有就构建上传）。Collector 的采集计划配置由部署渲染，
	// 代码包按名称取最新版本，所以这里不需要改任何配置；构建或上传失败直接报错（与保留更新的代码包一步相同）。
	scfPlan, err := deps.ensureSCFPlan(ctx, snapshot, sourceRoot)
	if err != nil {
		return setupInitSummary{}, err
	}
	if err := scfPackageFailure(scfPlan, snapshot.Manifest); err != nil {
		return setupInitSummary{}, err
	}
	login, err := deps.login(ctx, snapshot)
	if err != nil {
		return setupInitSummary{}, err
	}

	metadata, verification, err := applySetupMetadata(ctx, deps, snapshot, storageHost, bundle)
	if err != nil {
		return setupInitSummary{}, err
	}
	tasks, err := seedSetupTasks(ctx, deps, snapshot)
	if err != nil {
		return setupInitSummary{}, err
	}
	return setupInitSummary{
		Status: "ready", Firewall: firewall, BusinessSpaces: len(bundle.SpaceIDs), BusinessSpaceIDs: bundle.SpaceIDs,
		Admin: admin, Notification: notification, SCFPlan: scfPlan, LoginAPI: login.LoginAPI,
		Metadata: setupInitMetadataCounts{
			Planned: metadata.Planned, Applied: metadata.Applied, Unchanged: metadata.Unchanged,
		},
		Verification: setupInitMetadataCounts{
			Planned: verification.Planned, Unchanged: verification.Unchanged,
		},
		CollectionTasks: tasks,
		Console:         describeSetupConsoleLinks(snapshot),
		BrowserTrust:    describeSetupBrowserTrust(snapshot),
	}, nil
}

func loadSetupInitBundle(configDir string) (setupInitBundle, error) {
	configDir = strings.TrimSpace(configDir)
	if configDir == "" {
		return setupInitBundle{}, fmt.Errorf("setup_config_dir_invalid: 没有指定默认配置目录")
	}
	seed, err := loadMetadataSeed(filepath.Join(configDir, "metadata.yaml"))
	if err != nil {
		return setupInitBundle{}, err
	}
	spaceIDs, err := businessSpaceIDs(seed)
	if err != nil {
		return setupInitBundle{}, err
	}
	calls, err := buildMetadataImportCalls(seed)
	if err != nil {
		return setupInitBundle{}, err
	}
	return setupInitBundle{SpaceIDs: spaceIDs, Calls: calls}, nil
}

type remoteSetupInitStorage struct {
	gateway commandGateway
}

func defaultOpenSetupInitStorage(
	ctx context.Context,
	snapshot *setupSnapshot,
	host string,
) (setupInitStorage, error) {
	gateway, err := openRemoteStorage(ctx, snapshot, host)
	if err != nil {
		return nil, err
	}
	return &remoteSetupInitStorage{gateway: gateway}, nil
}

func (s *remoteSetupInitStorage) Apply(ctx context.Context, calls []metadataImportCall) (metadataImportSummary, error) {
	if s == nil || s.gateway == nil {
		return metadataImportSummary{}, fmt.Errorf("storage_not_reachable: 连不上 Storage")
	}
	return runMetadataApply(ctx, s.gateway, calls)
}

func (s *remoteSetupInitStorage) Verify(ctx context.Context, calls []metadataImportCall) (metadataImportSummary, error) {
	return s.Apply(ctx, calls)
}

func (s *remoteSetupInitStorage) Missing(ctx context.Context, calls []metadataImportCall) ([]string, error) {
	if s == nil || s.gateway == nil {
		return nil, fmt.Errorf("storage_not_reachable: 连不上 Storage")
	}
	return missingMetadata(ctx, s.gateway, calls)
}

func (s *remoteSetupInitStorage) Close() error {
	if s == nil || s.gateway == nil {
		return nil
	}
	return s.gateway.Close()
}

var _ setupInitStorage = (*remoteSetupInitStorage)(nil)

// setupBrowserTrustSummary 说明 MooX CA 的信任还要用户自己做：不做时管理台能打开，但浏览器有安全提示。
type setupBrowserTrustSummary struct {
	Status        string `json:"status"`
	CAPath        string `json:"ca_path"`
	Fingerprint   string `json:"fingerprint,omitempty"`
	Note          string `json:"note"`
	OtherMachines string `json:"other_machines"`
}

// describeSetupBrowserTrust 返回信任摘要，status 是 pending，等用户在自己的终端运行 setup trust-browser。
func describeSetupBrowserTrust(snapshot *setupSnapshot) *setupBrowserTrustSummary {
	if snapshot == nil {
		return nil
	}
	host := snapshot.Manifest.ControlHost()
	caPath := tlstrust.CAPath(host.Address)
	return &setupBrowserTrustSummary{
		Status:      "pending",
		CAPath:      caPath,
		Fingerprint: tlstrust.Fingerprint(caPath),
		Note:        "先运行 moox-cli setup trust-browser --check 看这台电脑打开管理台会不会提示不安全，是 trusted 就不用装；要装时运行 moox-cli setup trust-browser：Windows、macOS 上会弹出系统确认框（Windows 点“是”；macOS 可能连续弹两次密码框，都输这台电脑管理员账号的密码），Agent 可以代为运行，确认框由用户自己点；Linux 要在自己的终端里用 sudo。不做时管理台能打开，但浏览器有安全提示",
		OtherMachines: fmt.Sprintf("换电脑或迁移机器：打开 https://%s:9527 的登录页或“系统设置 › 密钥管理”页，点“下载并安装根证书”，下载安装包后核对指纹，"+
			"向运维或已信任的机器取得根证书指纹，按安装包里 AGENT-INSTALL.md 的“直接安装”用系统命令安装（可把该文件交给 Agent，由它先向你确认指纹）；"+
			"不要不加检查地运行包内脚本。有仓库、moox.toml 和控制机 SSH 权限的机器更稳妥：先用可信渠道拿到 SSH 主机指纹，运行 "+
			"moox-cli setup trust-host --file moox.toml --host control --fingerprint <指纹>，再运行 moox-cli setup trust-browser --file moox.toml", host.Address),
	}
}
