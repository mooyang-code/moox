package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mooyang-code/moox/modules/cli/internal/gatewayio"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/bundle"
	setupclient "github.com/mooyang-code/moox/modules/cli/internal/setup/client"
	setupdataformat "github.com/mooyang-code/moox/modules/cli/internal/setup/dataformat"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deploy"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deployscan"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	setupvalidate "github.com/mooyang-code/moox/modules/cli/internal/setup/validate"
	"github.com/mooyang-code/moox/packages/servicecatalog"
)

// setupSource 是部署要用的软件来源与这台电脑的操作员身份目录。
type setupSource struct {
	sourceDir, binaryDir, operatorDir string
	// root、bundle 由 resolve 填好：root 是源码或产物包目录；在产物包目录里运行时 bundle 是它的清单。
	root   string
	bundle *bundle.Manifest
}

// ensureCachedBundle 在独立 Skill / 正式版 CLI 脱离源码与产物包目录执行 setup 时按需拉取并缓存同版本 moox-bundle（测试里可替换）。
var ensureCachedBundle = bundle.EnsureCached

func (s *setupSource) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&s.sourceDir, "source-dir", "", "源码或产物包目录（未指定且当前目录不是源码/产物包时，正式版 CLI 自动按需拉取并缓存同版本 moox-bundle）")
	cmd.Flags().StringVar(&s.binaryDir, "binary-dir", "", "本机预先编译好的 Linux 二进制目录；使用产物包时不用写，目标机按清单下载组件包")
	cmd.Flags().StringVar(&s.operatorDir, "operator-dir", "", "这台电脑的操作员身份目录（默认 ~/.config/moox）")
}

// configDir 返回种子目录：命令行写了 --config-dir 就用它，否则取源目录下的 config/setup，
// 保证种子和其余安装内容来自同一个源目录。要在 resolve 之后调用。
func (s *setupSource) configDir(cmd *cobra.Command, explicit string) string {
	if cmd.Flags().Changed("config-dir") {
		return explicit
	}
	return filepath.Join(s.root, filepath.FromSlash(defaultSetupConfigDir))
}

func isSourceRepoDir(dir string) bool {
	for _, rel := range []string{
		"go.mod",
		filepath.Join("config", "setup", "metadata.yaml"),
		filepath.Join("modules", "admin", "config", "app.yaml"),
	} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			return false
		}
	}
	return true
}

// resolve 把目录补成绝对路径，并在源目录是解压后的产物包时读它的清单。
// 当未显式指定 --source-dir 且当前目录既不是产物包也不是源码仓库时，正式版 CLI 会自动从 CNB/GitHub 拉取同版本 moox-bundle 到系统缓存目录。
func (s *setupSource) resolve(ctx context.Context, log io.Writer) error {
	if err := s.resolveOperatorDir(); err != nil {
		return err
	}
	if s.binaryDir != "" {
		var err error
		if s.binaryDir, err = filepath.Abs(s.binaryDir); err != nil {
			return err
		}
	}
	explicit := strings.TrimSpace(s.sourceDir)
	source := explicit
	if source == "" {
		var err error
		if source, err = os.Getwd(); err != nil {
			return err
		}
	}
	var err error
	if s.root, err = filepath.Abs(source); err != nil {
		return err
	}
	manifest, ok, err := bundle.Load(s.root)
	if err != nil {
		return err
	}
	if ok {
		if err := manifest.CheckCLI(Version, bundle.CatalogSHA256()); err != nil {
			return err
		}
		s.bundle = &manifest
		return nil
	}
	if explicit != "" || s.binaryDir != "" || isSourceRepoDir(s.root) || !bundle.IsReleaseVersion(Version) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cachedRoot, cachedManifest, _, err := ensureCachedBundle(ctx, bundle.EnsureOptions{
		Release:       Version,
		CatalogSHA256: bundle.CatalogSHA256(),
		Log:           log,
	})
	if err != nil {
		return err
	}
	s.root = cachedRoot
	s.bundle = &cachedManifest
	return nil
}

// resolveOperatorDir 把操作员身份目录补成绝对路径（优先级：显式 --operator-dir > 全局 --operator-dir > $MOOX_OPERATOR_DIR > ~/.config/moox）。
func (s *setupSource) resolveOperatorDir() error {
	raw := strings.TrimSpace(s.operatorDir)
	if raw == "" {
		if f := rootCmd.PersistentFlags().Lookup("operator-dir"); f != nil && f.Changed {
			raw = strings.TrimSpace(f.Value.String())
		}
	}
	var err error
	s.operatorDir, err = gatewayio.ResolveOperatorDir(raw)
	return err
}

// deployOptions 组出一台主机的部署参数。
func (s setupSource) deployOptions(cmd *cobra.Command, snapshot *setupSnapshot, file, host string, components []string) deploy.Options {
	return deploy.Options{
		Config: snapshot.Manifest, Secrets: snapshot.Secrets, HostID: host, Components: components,
		RepositoryRoot: s.root, BinaryDirectory: s.binaryDir, Bundle: s.bundle, OperatorDirectory: s.operatorDir,
		Version: Version, Commit: GitCommit, Dial: dialSetupHost, Log: cmd.ErrOrStderr(),
		SyncTopology: func(ctx context.Context) error {
			gateway, err := openCommandGateway(gatewayio.WithOperatorDir(ctx, s.operatorDir), file, snapshot.Manifest)
			if err != nil {
				return err
			}
			defer gateway.Close()
			return setupclient.New(gateway).SyncTopology(ctx, snapshot.Manifest)
		},
		ObjectStoreSecret: func(ctx context.Context, secretID string) ([]byte, error) {
			gateway, err := openCommandGateway(gatewayio.WithOperatorDir(ctx, s.operatorDir), file, snapshot.Manifest)
			if err != nil {
				return nil, err
			}
			defer gateway.Close()
			credential, err := setupclient.New(gateway).ObjectStoreSecret(ctx, secretID)
			if err != nil {
				return nil, err
			}
			return credential.Env(), nil
		},
	}
}

// setupComponentOnHost 校验主机和组件：组件要在这台主机该有的组件里（含每台主机都有的主机级组件）。
func setupComponentOnHost(manifest *topology.Config, hostID, component string) (topology.Host, error) {
	components, err := manifest.HostComponents(hostID)
	if err != nil {
		return topology.Host{}, err
	}
	if !slices.Contains(components, component) {
		return topology.Host{}, fmt.Errorf("主机 %s 上没有组件 %s（这台主机有：%s）", hostID, component, strings.Join(components, "、"))
	}
	return manifest.HostByID(hostID), nil
}

func newSetupDeployCommand(deps setupDeps) *cobra.Command {
	var file, host string
	var components []string
	var rotateHostKey, acceptRegistry bool
	var source setupSource
	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "把一台主机部署成 moox.toml 描述的样子：放二进制、渲染配置、按顺序重启有变化的组件，等它们就绪",
		Long: `部署一台主机上的全部组件，或用 --component 只部署其中几个。每个组件是一个 systemd 用户服务 moox-<组件>。
始终按保留数据的方式部署：预检会比对目标机上各组件的数据格式，格式变化或未知时会拒绝并提示走全部覆盖（moox-cli setup install --wipe）。
重跑同一条命令就是再做一遍：没有变化的组件不重启；组件按 moox.toml 的声明启停：[deployments_disabled] 里的组件只更新文件、单元停掉，
其余组件确保在运行（setup stop 临时停掉的也会被重新拉起）。停用的主机（enabled = false）只留 host-gateway 在跑，连不上也照常写登记。
主机与部署的登记每次都按 moox.toml 整份覆盖 Admin（多出的主机与部署删除，签名公钥与 SSH 指纹保留）：控制机由 moox-admin-cli bootstrap 写
（建库、CA、主密钥、登记这台电脑的 moox-cli 公钥，这些只建不改；管理员随后由 user apply 按秘密文件覆盖用户名与密码，没有就建），其余主机部署前先经 Admin 的 SyncTopology 写，再向控制机要身份材料。
控制机装过时，动手前先比对 moox.toml 与线上登记：有差异或读不到线上登记就停下并列出差异，确认后加 --accept-registry-changes。只部署个别组件时，服务目录变了会把这台主机的主机网关一起升级。
每台主机有一把签名私钥（secrets/host.key），本机全部组件共用，Admin 只登记公钥。例行部署不换它：目标机上的私钥和登记的公钥一致就沿用，
只重新签发主机证书；私钥丢了或对不上时会签发新的。--rotate-host-key 显式换掉它：旧私钥立即作废，这台主机上的组件全部重启。
换密钥（显式要求，或发现私钥丢了、对不上）时按整台部署处理，--component 不起作用。
在源码目录里要用 --binary-dir 指定预先编译好的 Linux 二进制；在产物包目录里目标机按清单下载组件包。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			if err := source.resolve(cmd.Context(), cmd.ErrOrStderr()); err != nil {
				return err
			}
			cmd.SetContext(gatewayio.WithOperatorDir(cmd.Context(), source.operatorDir))
			if err := checkSetupRegistry(cmd.Context(), deps, cmd.ErrOrStderr(), source.operatorDir, file, snapshot, acceptRegistry, host); err != nil {
				return err
			}
			var preDeployWarnings []string
			if warning := checkSetupDeployStockUSRouteSwitch(cmd.Context(), deps, snapshot, host, components); warning != "" {
				preDeployWarnings = append(preDeployWarnings, warning)
				fmt.Fprintf(cmd.ErrOrStderr(), "警告：%s\n", warning)
			}
			options := source.deployOptions(cmd, snapshot, file, host, components)
			options.RotateHostKey = rotateHostKey
			result, err := deps.deployHost(cmd.Context(), options)
			result.Warnings = append(preDeployWarnings, result.Warnings...)
			if len(result.Components) != 0 || len(result.Warnings) != 0 {
				if writeErr := writeSetupJSON(cmd, result); writeErr != nil {
					return writeErr
				}
			}
			return err
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 的路径（同目录要有 moox.secrets.toml）")
	cmd.Flags().StringVar(&host, "host", "", "主机 ID")
	cmd.Flags().StringSliceVar(&components, "component", nil, "只部署这些组件（逗号分隔或重复写）；不写部署这台主机的全部组件")
	cmd.Flags().BoolVar(&rotateHostKey, "rotate-host-key", false, "换掉这台主机的签名密钥（旧私钥立即作废，本机组件全部重启）；控制机不支持")
	cmd.Flags().BoolVar(&acceptRegistry, acceptRegistryFlag, false, acceptRegistryUsage)
	source.flags(cmd)
	_ = cmd.MarkFlagRequired("host")
	return cmd
}

// setupStatusOutput 是 setup status 的输出。
type setupStatusOutput struct {
	Route string              `json:"route"`
	Hosts []deploy.HostStatus `json:"hosts"`
}

// setupHostStatuses 把只读检测的结果整理成每台主机上各组件是否部署过、是否在运行；setup status 与 setup validate、setup install 共用。
func setupHostStatuses(manifest *topology.Config, reports []deployscan.HostReport) ([]deploy.HostStatus, error) {
	hosts := []deploy.HostStatus{}
	for _, report := range reports {
		expected, err := manifest.HostComponents(report.Host)
		if err != nil {
			return nil, err
		}
		version, err := deploy.ParseVersion(report.Version)
		if err != nil {
			return nil, fmt.Errorf("version_invalid: 主机 %s 的 version.json 无法解析", report.Host)
		}
		hosts = append(hosts, deploy.Status(report.Host, expected, version, report.Units, report.Active))
	}
	return hosts, nil
}

func newSetupStatusCommand(deps setupDeps) *cobra.Command {
	var file, host string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "只读查看各主机的部署状态：version.json 里的版本，以及每个组件的用户服务是否在运行",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			reports, err := deps.scanDeployment(cmd.Context(), snapshot, deployscan.Options{Host: host})
			if err != nil {
				return err
			}
			hosts, err := setupHostStatuses(snapshot.Manifest, reports)
			if err != nil {
				return err
			}
			route := deployscan.RouteForControl(reports, snapshot.Manifest.ControlHost().Name)
			if host != "" {
				route = deployscan.Route(reports)
			}
			return writeSetupJSON(cmd, setupStatusOutput{Route: route, Hosts: hosts})
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 的路径")
	cmd.Flags().StringVar(&host, "host", "", "只看这一台主机")
	return cmd
}

func newSetupRestartCommand(deps setupDeps) *cobra.Command {
	return newSetupOperateCommand(deps, "restart", deploy.OperationRestart, "重启一个组件（systemctl --user restart；已被停用的组件会被拉起但不恢复开机自启，要恢复用 start-component）")
}

func newSetupStopCommand(deps setupDeps) *cobra.Command {
	return newSetupOperateCommand(deps, "stop", deploy.OperationStop, "临时停掉一个组件并不再开机自启（systemctl --user disable --now）；不改登记，下次部署按 moox.toml 的声明重新拉起，长期停用写进 [deployments_disabled]")
}

func newSetupStartComponentCommand(deps setupDeps) *cobra.Command {
	return newSetupOperateCommand(deps, "start-component", deploy.OperationStart, "恢复一个被停掉的组件并开机自启（systemctl --user enable --now）")
}

// newSetupOperateCommand 是 restart、stop、start-component 三个命令的共同实现：默认只预览，--yes 才执行。
func newSetupOperateCommand(deps setupDeps, use, operation, short string) *cobra.Command {
	var file, host, component string
	var yes bool
	cmd := &cobra.Command{Use: use, Short: short + "（默认只预览）", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		snapshot, err := deps.load(file)
		if err != nil {
			return err
		}
		defer clearSetupSecrets(snapshot)
		target, err := setupComponentOnHost(snapshot.Manifest, host, component)
		if err != nil {
			return err
		}
		if !yes {
			return writePreview(cmd, map[string]any{"action": use, "host": host, "component": component, "unit": deploy.UnitName(component)})
		}
		state, err := deps.operate(cmd.Context(), target, component, operation)
		if err != nil {
			return err
		}
		return writeSetupJSON(cmd, map[string]any{"status": "ok", "action": use, "host": host, "component": component, "state": state})
	}}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 的路径")
	cmd.Flags().StringVar(&host, "host", "", "主机 ID")
	cmd.Flags().StringVar(&component, "component", "", "组件 ID，比如 monitor、collector-stream")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认执行；不加只预览")
	_ = cmd.MarkFlagRequired("host")
	_ = cmd.MarkFlagRequired("component")
	return cmd
}

func defaultSetupOperate(ctx context.Context, host topology.Host, component, operation string) (string, error) {
	client, err := dialSetupHost(ctx, host)
	if err != nil {
		return "", err
	}
	defer client.Close()
	return deploy.Operate(ctx, client, component, operation)
}

func newSetupLogsCommand(deps setupDeps) *cobra.Command {
	var file, host, component, grep string
	var lines int
	var journal bool
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "只读查看组件在主机上的日志：先看文件日志（logs/<组件>/），没有再看 journald 里这个服务的输出",
		Long: `文件日志是 tRPC 的框架与业务日志（按大小轮转，单个 50MB、保留 10 份、最多 3 天）。标准输出与标准错误（崩溃信息、启动失败的原因）在 journald 里，
用 --journal 直接看。不写 --component 时看这台主机上的全部组件。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			components, err := snapshot.Manifest.HostComponents(host)
			if err != nil {
				return err
			}
			if component != "" {
				if _, err := setupComponentOnHost(snapshot.Manifest, host, component); err != nil {
					return err
				}
				components = []string{component}
			}
			sections, err := deps.readLogs(cmd.Context(), snapshot.Manifest.HostByID(host), snapshot.Manifest.Paths.DeployRoot, components, grep, lines, journal)
			if err != nil {
				return err
			}
			return writeSetupJSON(cmd, map[string]any{"host": host, "logs": sections})
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 的路径")
	cmd.Flags().StringVar(&host, "host", "", "主机 ID")
	cmd.Flags().StringVar(&component, "component", "", "组件 ID，比如 monitor、host-gateway；不写看全部")
	cmd.Flags().IntVar(&lines, "lines", 100, "每个组件看最后多少行（1 到 5000）")
	cmd.Flags().StringVar(&grep, "grep", "", "只看含这段文字的行（按原文匹配）")
	cmd.Flags().BoolVar(&journal, "journal", false, "只看 journald 里的标准输出与标准错误")
	_ = cmd.MarkFlagRequired("host")
	return cmd
}

func defaultSetupReadLogs(ctx context.Context, host topology.Host, root string, components []string, pattern string, lines int, journal bool) ([]deploy.LogSection, error) {
	client, err := dialSetupHost(ctx, host)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return deploy.Logs(ctx, client, deploy.Layout{Root: root}, components, pattern, lines, journal)
}

func defaultSetupWaitReady(ctx context.Context, host topology.Host, components []string, timeout time.Duration) (map[string]string, error) {
	catalog, err := servicecatalog.LoadEmbedded()
	if err != nil {
		return nil, err
	}
	client, err := dialSetupHost(ctx, host)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return deploy.WaitReady(ctx, client, catalog, components, timeout)
}

func defaultSetupScanDeployment(ctx context.Context, snapshot *setupSnapshot, options deployscan.Options) ([]deployscan.HostReport, error) {
	return deployscan.Scan(ctx, snapshot.Manifest, dialSetupHost, options)
}

func defaultSetupWipeHost(ctx context.Context, host topology.Host, root string) (deployscan.HostResult, error) {
	return deployscan.Wipe(ctx, dialSetupHost, host, root)
}

// newSetupPackageComponentsCommand 给发布脚本用：按服务目录把编译好的二进制打成每个组件一个包，输出清单要用的摘要。
func newSetupPackageComponentsCommand() *cobra.Command {
	var binaryDir, outputDir, version, goarch string
	cmd := &cobra.Command{
		Use:   "package-components",
		Short: "按服务目录把编译好的 Linux 二进制打成每个组件一个包（发布脚本用）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if binaryDir == "" || outputDir == "" || version == "" {
				return errors.New("package-components 要带 --binary-dir、--output-dir 与 --version")
			}
			catalog, err := servicecatalog.LoadEmbedded()
			if err != nil {
				return err
			}
			components, err := bundle.PackageComponents(catalog, binaryDir, outputDir, version, goarch)
			if err != nil {
				return err
			}
			return writeSetupJSON(cmd, map[string]any{"catalog_sha256": bundle.CatalogSHA256(), "components": components})
		},
	}
	cmd.Flags().StringVar(&binaryDir, "binary-dir", "", "编译好的 Linux 二进制目录")
	cmd.Flags().StringVar(&outputDir, "output-dir", "", "组件包的输出目录")
	cmd.Flags().StringVar(&version, "version", "", "发布版本号，例如 v0.0.2")
	cmd.Flags().StringVar(&goarch, "goarch", "amd64", "目标架构：amd64 或 arm64")
	return cmd
}

// setupValidateOutput 是 setup validate 的输出：配置与连接的检查结果，各主机的部署情况，以及接下来要做的事。
type setupValidateOutput struct {
	setupvalidate.Result
	Deployment *setupDeployment `json:"deployment,omitempty"`
}

// 部署方式：没装过只能新安装；装过（没装完或已装好）由用户在保留数据（keep）与全部覆盖（wipe）之间选一个，或单独卸载（uninstall）。
const (
	setupModeInstall   = "install"
	setupModeKeep      = "keep"
	setupModeWipe      = "wipe"
	setupModeUninstall = "uninstall"
)

// setupDeployment 是目标机器的部署情况。Route：fresh（没装过）、incomplete（没装完）或 installed（已装好）；Modes 是可选的部署方式。
type setupDeployment struct {
	Route      string                  `json:"route"`
	Modes      []string                `json:"modes"`
	DataFormat *setupdataformat.Report `json:"data_format,omitempty"`
	// Components 是每台主机上 moox.toml 要求的组件（以及多出来的组件）是否已部署、是否在运行。
	Components []deploy.HostStatus `json:"components"`
	// NextSteps 是接下来要运行的命令；ManualSteps 是要用户在目标机上自己做的事（需要 sudo），做完再继续。
	NextSteps   []string `json:"next_steps"`
	ManualSteps []string `json:"manual_steps,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	// Notes 是判断部署方式时要告诉用户的情况：部分主机没装过、主机上有没装完的残留。
	Notes []string                `json:"notes,omitempty"`
	Hosts []deployscan.HostReport `json:"hosts"`
}

// minDeployDiskKB 是部署前每台主机至少要有的可用空间：放得下全部二进制的新旧两份和下载的组件包。
const minDeployDiskKB = 2 << 20

// setupDeploymentStatus 只读检测各主机，给出三态路线、数据格式比对、要用户先做的事与提醒。
func setupDeploymentStatus(ctx context.Context, deps setupDeps, snapshot *setupSnapshot) (*setupDeployment, error) {
	reports, err := deps.scanDeployment(ctx, snapshot, deployscan.Options{})
	if err != nil {
		return nil, err
	}
	components, err := setupHostStatuses(snapshot.Manifest, reports)
	if err != nil {
		return nil, err
	}
	formatReport, err := setupdataformat.CheckTopologyReports(snapshot.Manifest, reports)
	if err != nil {
		return nil, err
	}
	route := deployscan.RouteForControl(reports, snapshot.Manifest.ControlHost().Name)
	status := &setupDeployment{
		Route:      route,
		DataFormat: &formatReport,
		Components: components,
		Hosts:      reports,
		NextSteps:  []string{},
	}
	var empty []string
	for i, report := range reports {
		switch {
		case report.Installed:
			var lacking []string
			for _, component := range components[i].Components {
				if !component.Extra && !component.Deployed() {
					lacking = append(lacking, component.ID)
				}
			}
			if len(lacking) != 0 {
				status.Notes = append(status.Notes, fmt.Sprintf("主机 %s 装过，但缺这些组件：%s。如果是上次 setup install 没做完，选择 --keep 接着装完；如果是 moox.toml 里新加的组件，已装好系统选 --keep 会装上", report.Host, strings.Join(lacking, "、")))
			}
		case len(report.Entries) != 0 || len(report.Units) != 0 || report.Processes != 0:
			status.Notes = append(status.Notes, fmt.Sprintf("主机 %s 没有 version.json，但部署根或用户服务里已有东西（失败的部署尝试或别的文件）：部署会直接装在上面、覆盖同名文件；不清楚这些是什么时先让用户确认（setup wipe 会清空 moox.toml 里的全部主机，不能只清这一台）", report.Host))
			empty = append(empty, report.Host)
		default:
			empty = append(empty, report.Host)
		}
		host := snapshot.Manifest.HostByID(report.Host)
		if !report.Linger {
			status.ManualSteps = append(status.ManualSteps, fmt.Sprintf("在主机 %s 上执行（没开 linger 时登出后服务会被停掉，部署会停下）：%s", report.Host, deploy.LingerCommand(host.Username)))
		}
		if !report.Journald {
			status.Warnings = append(status.Warnings, fmt.Sprintf("主机 %s 的 journald 没有持久化，重启后看不到之前的标准输出日志。建议执行：%s", report.Host, deploy.JournaldCommand))
		}
		if report.DiskFreeKB >= 0 && report.DiskFreeKB < minDeployDiskKB {
			status.Warnings = append(status.Warnings, fmt.Sprintf("主机 %s 的部署盘只剩 %.1f GB，部署至少要 %d GB", report.Host, float64(report.DiskFreeKB)/(1<<20), minDeployDiskKB>>20))
		}
		if warning := stockUSRouteSwitchWarning(snapshot.Manifest, report); warning != "" {
			status.Warnings = append(status.Warnings, warning)
		}
	}
	if status.Route == deployscan.RouteFresh {
		if !formatReport.CanKeep {
			status.Modes = []string{setupModeWipe, setupModeUninstall}
			status.Notes = append(status.Notes, setupdataformat.IncompatibleError(formatReport).Error())
			status.NextSteps = append(status.NextSteps, "查看预检并清空残留后重装（--wipe）：moox-cli setup install --space-id <空间>")
			return status, nil
		}
		status.Modes = []string{setupModeInstall}
		status.NextSteps = append(status.NextSteps, "新安装：moox-cli setup install --space-id <空间>（先不带 --yes 看预检）")
		return status, nil
	}
	if formatReport.CanKeep {
		status.Modes = []string{setupModeKeep, setupModeWipe, setupModeUninstall}
	} else {
		status.Modes = []string{setupModeWipe, setupModeUninstall}
		status.Notes = append(status.Notes, setupdataformat.IncompatibleError(formatReport).Error())
	}
	if len(empty) != 0 {
		status.Notes = append(status.Notes, fmt.Sprintf("主机 %s 还没装过：没装完时用 setup install --keep 接着装完；已装好且为新加主机时用 setup install --keep 会把它装上", strings.Join(empty, "、")))
	}
	if status.Route == deployscan.RouteIncomplete {
		status.NextSteps = append(status.NextSteps,
			"查看预检并选择保留续装（--keep）或全部覆盖（--wipe）：moox-cli setup install --space-id <空间>",
			"单独卸载（删除全部数据，不可恢复）：moox-cli setup wipe（先不带 --yes 看预览）")
	} else {
		status.NextSteps = append(status.NextSteps,
			"查看预检并选择保留更新（--keep）或全部覆盖（--wipe）：moox-cli setup install",
			"单独卸载（删除全部数据，不可恢复）：moox-cli setup wipe（先不带 --yes 看预览）")
	}
	return status, nil
}

// checkSetupDeployStockUSRouteSwitch 在 setup deploy 部署 collector 或 collector-stream 前只读探测一次目标主机，
// 若检测到美股路由源即将翻转（CNBC <-> 新浪美股），立即输出风险警告；若用户仅通过 --component 单独部署其中之一，
// 同时提醒须同步部署另一个组件以防 collector 与 collector-stream 美股路由不一致；若远端探测失败则输出“未能检测”提示。
func checkSetupDeployStockUSRouteSwitch(ctx context.Context, deps setupDeps, snapshot *setupSnapshot, host string, components []string) string {
	if snapshot == nil || snapshot.Manifest == nil || deps.scanDeployment == nil {
		return ""
	}
	collectorHost := snapshot.Manifest.ComponentHost("collector")
	streamHost := snapshot.Manifest.ComponentHost("collector-stream")
	touchesCollector := collectorHost != "" && host == collectorHost && (len(components) == 0 || slices.Contains(components, "collector"))
	touchesStream := streamHost != "" && host == streamHost && (len(components) == 0 || slices.Contains(components, "collector-stream"))
	if !touchesCollector && !touchesStream {
		return ""
	}
	reports, err := deps.scanDeployment(ctx, snapshot, deployscan.Options{Host: host})
	if err != nil {
		return fmt.Sprintf("未能检测主机 %s 上的美股（stockus）路由是否翻转（%v）；若此次调整了 express_mode，请先确认旧美股数据集的 source_id 锁定兼容性", host, err)
	}
	for _, report := range reports {
		if warning := stockUSRouteSwitchWarning(snapshot.Manifest, report); warning != "" {
			if len(components) != 0 && touchesCollector != touchesStream && collectorHost != "" && streamHost != "" {
				warning += "；注意：仅单独部署 collector 或 collector-stream 会导致两组件美股路由不一致，请同时部署两者"
			}
			return warning
		}
	}
	return ""
}

// stockUSRouteSwitchWarning 在已装过 collector 或 collector-stream 的主机上检测美股 K 线路由源是否因 express_mode 变更而发生翻转（CNBC <-> 新浪美股），
// 提前在预检与保留数据更新时向用户给出明确提示，避免静默切换后撞上 Storage 数据集锁 source_id 冲突。
func stockUSRouteSwitchWarning(manifest *topology.Config, report deployscan.HostReport) string {
	if manifest == nil || !report.Installed {
		return ""
	}
	collectorHost := manifest.ComponentHost("collector")
	streamHost := manifest.ComponentHost("collector-stream")
	if report.Host != collectorHost && report.Host != streamHost {
		return ""
	}
	wantExpress := manifest.IsExpress()
	if report.ExpressStockUSRoute == wantExpress {
		return ""
	}
	fromSrc, toSrc := "CNBC（stockus_cnbc_http）", "新浪美股（stockus_sina_http）"
	if report.ExpressStockUSRoute {
		fromSrc, toSrc = toSrc, fromSrc
	}
	return fmt.Sprintf("主机 %s 上的美股（stockus）K 线路由将从 %s 切换为 %s：美股结果数据集已持久化锁定首次写入的 source_id（防止成交量口径混写断层），保留数据更新（--keep）后已有美股数据的旧数据集会拒绝新数据源写入；若需切换美股数据源，请删除重建美股采集任务/结果数据集或改用 --wipe 重装",
		report.Host, fromSrc, toSrc)
}

// deploymentHasResidualData 判断目标机是否存在残留的部署根条目、用户服务、进程或有数据的组件目录。
func deploymentHasResidualData(status *setupDeployment) bool {
	if status == nil {
		return false
	}
	if status.DataFormat != nil && !status.DataFormat.CanKeep {
		return true
	}
	for _, report := range status.Hosts {
		if len(report.Entries) != 0 || len(report.Units) != 0 || report.Processes != 0 {
			return true
		}
		for _, df := range report.DataFormats {
			if df.HasData {
				return true
			}
		}
	}
	return false
}

func newSetupValidateCommand(deps setupDeps) *cobra.Command {
	var file string
	cmd := &cobra.Command{Use: "validate", Short: "校验两份配置和连接，检测每台主机上各组件是否已部署，给出可选的部署方式（modes）和接下来要运行的命令（next_steps）", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			result, err := deps.validate(cmd.Context(), snapshot)
			output := setupValidateOutput{Result: result}
			var deployment error
			if err == nil {
				output.Deployment, deployment = setupDeploymentStatus(cmd.Context(), deps, snapshot)
			}
			if encodeErr := writeSetupJSON(cmd, output); encodeErr != nil {
				return encodeErr
			}
			return errors.Join(err, deployment)
		}}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "moox.toml 的路径（同目录要有 moox.secrets.toml）")
	return cmd
}
