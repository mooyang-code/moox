package command

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/configinit"
	setupclient "github.com/mooyang-code/moox/modules/cli/internal/setup/client"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deploy"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deployscan"
	setupssh "github.com/mooyang-code/moox/modules/cli/internal/setup/ssh"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/tlstrust"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	setupvalidate "github.com/mooyang-code/moox/modules/cli/internal/setup/validate"
	cloudtencent "github.com/mooyang-code/moox/modules/cli/internal/tencentcloud"
	"github.com/spf13/cobra"
)

// defaultSetupFile 为空表示未显式传 --file，运行时按「$MOOX_CONFIG > ./moox.toml > ~/.config/moox/moox.toml」自动解析。
const defaultSetupFile = ""

// resolveSetupFile 解析 moox.toml 路径：显式参数 > $MOOX_CONFIG > ./moox.toml > ~/.config/moox/moox.toml。
func resolveSetupFile(explicit string) (string, error) {
	return topology.ResolveConfigPath(explicit)
}

// setupSnapshot 是 setup 命令读到的两份配置：Manifest 是明文的 moox.toml，Secrets 是解开的 moox.secrets.toml。
type setupSnapshot struct {
	Manifest *topology.Config
	Secrets  *topology.Secrets
}

type setupDeps struct {
	load           func(string) (*setupSnapshot, error)
	loadInitBundle func(string) (setupInitBundle, error)
	validate       func(context.Context, *setupSnapshot) (setupvalidate.Result, error)
	trustHost      func(context.Context, *setupSnapshot, string, string) error
	// applySecrets 把秘密文件里的默认腾讯云密钥写进管理台（只建不改）。
	applySecrets func(context.Context, *setupSnapshot) (setupclient.ApplyResult, error)
	// ensureSCFPlan 的最后一个参数是源码或产物包目录：云函数代码包从它下面的 modules/collector 构建。
	ensureSCFPlan   func(context.Context, *setupSnapshot, string) (*setupSCFPlanSummary, error)
	login           func(context.Context, *setupSnapshot) (setupclient.LoginResult, error)
	openInitStorage func(context.Context, *setupSnapshot, string) (setupInitStorage, error)
	openInitFactor  func(context.Context, *setupSnapshot) (setupInitFactor, error)
	// seedTasks 核对内置采集任务并补写缺的；最后一个参数为 true 时只查不写。
	seedTasks func(context.Context, *setupSnapshot, bool) (setupBuiltinTasks, error)
	// checkNotification 检查 Monitor 的告警渠道：一条都没有且秘密文件填了初始渠道时先写入；仍为空时提醒用户到管理台添加；测试里替换。
	checkNotification func(context.Context, *setupSnapshot) (*setupNotificationSummary, error)
	// initStorage 的参数依次是存储机、源码或产物包目录、种子。
	initStorage  func(context.Context, *setupSnapshot, string, string, setupInitBundle) (setupInitSummary, error)
	initMetadata func(context.Context, *setupSnapshot, string, setupInitBundle) (setupInitStorageSummary, error)
	// ensureOperatorKey 确保这台电脑的身份目录里有 moox-cli 的签名私钥（已有就复用），返回公钥与是否新生成。
	ensureOperatorKey func(string) (string, bool, error)
	// registerIdentity 经 SSH 在控制机上登记（替换）一个不属于主机的身份的公钥。
	registerIdentity func(context.Context, *setupSnapshot, string, string) error
	// syncOperatorTrust 经 SSH 从控制机读取 {部署根}/secrets/moox-ca.crt 并写入操作员身份目录。
	syncOperatorTrust   func(context.Context, *setupSnapshot, string) (string, error)
	ensureFirewall      func(context.Context, *setupSnapshot) (setupFirewallSummary, error)
	ensureRelayFirewall func(context.Context, *setupSnapshot) (setupFirewallSummary, error)
	// scanDeployment 只读检测目标机器的部署情况；wipeHost 清空一台主机。
	scanDeployment func(context.Context, *setupSnapshot, deployscan.Options) ([]deployscan.HostReport, error)
	wipeHost       func(context.Context, topology.Host, string) (deployscan.HostResult, error)
	// readRegistry 只读取回线上的主机与部署登记（参数为身份目录、moox.toml 路径与快照）；控制机没装过时返回 nil。
	readRegistry func(context.Context, string, string, *setupSnapshot) (*setupclient.Registry, error)
	// deployHost 部署一台主机；waitReady 等一台主机上的一组组件就绪，返回到时限还没就绪的组件与原因。
	deployHost func(context.Context, deploy.Options) (deploy.Result, error)
	// preflightRender 在不动任何主机前对全部主机与组件做一次纯试渲染（含 [overrides] 应用）。
	preflightRender func(*setupSnapshot, string) error
	waitReady       func(context.Context, topology.Host, []string, time.Duration) (map[string]string, error)
	// operate 对一个组件的用户服务执行 restart、stop、start；readLogs 读组件日志。
	operate   func(context.Context, topology.Host, string, string) (string, error)
	readLogs  func(context.Context, topology.Host, string, []string, string, int, bool) ([]deploy.LogSection, error)
	openStart func(context.Context, string, *setupSnapshot) (setupStartClient, func(), error)
	// runDoctor 是 setup install 的倒数第二步（按空间验收之前），对全部启用主机跑安装后自检，测试里替换。
	runDoctor func(context.Context, string, *setupSnapshot) error
	// verifySpace 是 setup install 的最后一步，测试里替换。
	verifySpace func(context.Context, string, *setupSnapshot, string) error
	// markInstallComplete 在安装验收全部通过后，在控制机部署根下单独写完成标记文件。
	markInstallComplete func(context.Context, *setupSnapshot, []string) error
	// previewBackup 只读统计清空前将备份的密钥与告警渠道条数（不落盘、不解密）。
	previewBackup func(context.Context, string, *setupSnapshot) (int, int, error)
	// backupBeforeWipe 在清空已装好的系统前自动导出密钥与告警渠道，原子覆盖写入 moox.backup。
	backupBeforeWipe func(context.Context, string, *setupSnapshot, string) (setupBackupOutput, error)
	// restoreBackupSecrets 在控制机 Admin 就绪后、部署其余主机前，本机有 moox.backup 就导入其中的密钥；
	// 最后一个参数 overwrite 为 false（续装）时同一密钥 ID 已存在就跳过，不覆盖。
	restoreBackupSecrets func(context.Context, string, *setupSnapshot, bool) (*setupRestoreBackupSummary, error)
	// restoreBackupChannels 在全部组件（含 Monitor）就绪之后、完整初始化之前，本机有 moox.backup 就按地址导入其中的告警渠道；
	// 最后一个参数 overwrite 为 false（续装）时地址已存在的渠道跳过，不覆盖。
	restoreBackupChannels func(context.Context, string, *setupSnapshot, bool) (*setupRestoreBackupSummary, error)
	regionCloud           func(*setupSnapshot, string) (setupFunctionCloud, error)
}

func init() {
	rootCmd.AddCommand(newSetupCommand(defaultSetupDeps()))
}

func newSetupCommand(deps setupDeps) *cobra.Command {
	deps = completeSetupDeps(deps)
	cmd := &cobra.Command{
		Use:          "setup",
		Short:        "部署与初始化：主机、组件部署、防火墙、发布与初始数据",
		SilenceUsage: true,
	}
	cmd.AddCommand(
		newSetupInstallCommand(deps),
		newSetupBackupCommand(deps),
		newSetupRestoreCommand(deps),
		newSetupSetPasswordCommand(),
		newSetupOperatorCommand(deps),
		newSetupDeployCommand(deps),
		newSetupInitCommand(deps),
		newSetupStartSpaceCommand(deps),
		newSetupVerifyCommand(deps),
		newSetupValidateCommand(deps),
		newSetupStatusCommand(deps),
		newSetupLogsCommand(deps),
		newSetupRestartCommand(deps),
		newSetupStopCommand(deps),
		newSetupStartComponentCommand(deps),
		newSetupWipeCommand(deps),
		newSetupHostsCommand(deps),
		newSetupTrustHostCommand(deps),
		newSetupTrustBrowserCommand(deps),
		newSetupPackageComponentsCommand(),
		newSetupFirewallCommand(deps),
	)
	return cmd
}

type setupHostChoice struct {
	Name     string `json:"name"`
	Address  string `json:"address"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Provider string `json:"provider,omitempty"`
	Role     string `json:"role"`
}

func newSetupHostsCommand(deps setupDeps) *cobra.Command {
	var file string
	cmd := &cobra.Command{Use: "hosts", Short: "列出可选的部署主机（不输出密码）", RunE: func(cmd *cobra.Command, _ []string) error {
		snapshot, err := deps.load(file)
		if err != nil {
			return err
		}
		defer clearSetupSecrets(snapshot)
		hosts := make([]setupHostChoice, 0, len(snapshot.Manifest.Hosts())+1)
		for _, host := range snapshot.Manifest.Hosts() {
			role := "other"
			switch {
			case host.Name == snapshot.Manifest.ControlHost().Name:
				role = "control"
			case snapshot.Manifest.StorageHost().Name != "" && strings.EqualFold(host.Name, snapshot.Manifest.StorageHost().Name):
				role = "storage"
			case snapshot.Manifest.ComponentHost("storage-view") != "" && strings.EqualFold(host.Name, snapshot.Manifest.HostByID(snapshot.Manifest.ComponentHost("storage-view")).Name):
				role = "view"
			}
			hosts = append(hosts, setupHostChoice{Name: host.Name, Address: host.Address, Port: host.Port, Username: host.Username, Provider: host.Provider, Role: role})
		}
		return writeSetupJSON(cmd, map[string]any{"hosts": hosts})
	}}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "初始化配置文件")
	return cmd
}

func newSetupTrustHostCommand(deps setupDeps) *cobra.Command {
	var file, host, fingerprint string
	cmd := &cobra.Command{Use: "trust-host", Short: "确认并记录 SSH 主机指纹", RunE: func(cmd *cobra.Command, _ []string) error {
		snapshot, err := deps.load(file)
		if err != nil {
			return err
		}
		defer clearSetupSecrets(snapshot)
		if err := deps.trustHost(cmd.Context(), snapshot, host, fingerprint); err != nil {
			return err
		}
		return writeSetupJSON(cmd, map[string]string{"host": host, "status": "trusted"})
	}}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "初始化配置文件")
	cmd.Flags().StringVar(&host, "host", "control", "主机名称")
	cmd.Flags().StringVar(&fingerprint, "fingerprint", "", "已核验的 SHA256 指纹")
	_ = cmd.MarkFlagRequired("fingerprint")
	return cmd
}

func newSetupTrustBrowserCommand(deps setupDeps) *cobra.Command {
	var file, sourceDir string
	var checkOnly bool
	cmd := &cobra.Command{
		Use:   "trust-browser",
		Short: "检查并安装管理台浏览器证书信任",
		RunE: func(cmd *cobra.Command, _ []string) error {
			snapshot, err := deps.load(file)
			if err != nil {
				return err
			}
			defer clearSetupSecrets(snapshot)
			host := snapshot.Manifest.ControlHost()
			if checkOnly {
				url := fmt.Sprintf("https://%s:9527", host.Address)
				status, reason := classifyConsoleTrust(checkConsoleTrust(cmd.Context(), net.JoinHostPort(host.Address, "9527"), host.Address))
				return writeSetupJSON(cmd, map[string]any{"host": host.Name, "url": url, "status": status, "reason": reason})
			}
			if err := ensureSetupBrowserCATrustWithSource(cmd.Context(), snapshot, sourceDir); err != nil {
				return err
			}
			trust := describeSetupBrowserTrust(snapshot)
			result := map[string]any{
				"host":           host.Name,
				"status":         "trusted",
				"ca_path":        trust.CAPath,
				"fingerprint":    trust.Fingerprint,
				"other_machines": trust.OtherMachines,
			}
			return writeSetupJSON(cmd, result)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "初始化配置文件")
	cmd.Flags().StringVar(&sourceDir, "source-dir", "", "产物包或源码根目录（默认当前目录）")
	cmd.Flags().BoolVar(&checkOnly, "check", false, "只检查这台电脑打开管理台会不会提示不安全，不改信任库、不连 SSH")
	return cmd
}

// checkConsoleTrust 用本机系统信任库与管理台做一次 HTTPS 握手（校验证书链、有效期与地址），不改任何东西。
// 系统信任库就是 Chrome、Edge、Safari 用的那份，握手通过时这些浏览器打开管理台不会提示不安全。测试里替换。
var checkConsoleTrust = func(ctx context.Context, hostport, serverName string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}}
	conn, err := dialer.DialContext(ctx, "tcp", hostport)
	if err != nil {
		return err
	}
	return conn.Close()
}

// classifyConsoleTrust 把握手结果分成三种：trusted；untrusted（证书校验没过，要走 setup trust-browser）；
// unreachable（连不上，先查管理台和网络，不是证书问题）。
func classifyConsoleTrust(err error) (string, string) {
	if err == nil {
		return "trusted", ""
	}
	var verify *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostname x509.HostnameError
	if errors.As(err, &verify) || errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &hostname) {
		return "untrusted", "浏览器会提示不安全：" + err.Error()
	}
	return "unreachable", "连不上管理台，不是证书问题：" + err.Error()
}

// completeSetupDeps 是默认依赖的唯一补全入口：测试只替换自己关心的那几项，其余用默认实现。
// 子命令里不要再判空补默认值：那样只改到子命令自己的副本，聚合命令 setup install 拿到的还是空的。
func completeSetupDeps(deps setupDeps) setupDeps {
	defaults := defaultSetupDeps()
	fillSetupDep(&deps.load, defaults.load)
	fillSetupDep(&deps.loadInitBundle, defaults.loadInitBundle)
	fillSetupDep(&deps.validate, defaults.validate)
	fillSetupDep(&deps.trustHost, defaults.trustHost)
	fillSetupDep(&deps.applySecrets, defaults.applySecrets)
	fillSetupDep(&deps.ensureSCFPlan, defaults.ensureSCFPlan)
	fillSetupDep(&deps.login, defaults.login)
	fillSetupDep(&deps.openInitStorage, defaults.openInitStorage)
	fillSetupDep(&deps.openInitFactor, defaults.openInitFactor)
	fillSetupDep(&deps.seedTasks, defaults.seedTasks)
	fillSetupDep(&deps.checkNotification, defaults.checkNotification)
	fillSetupDep(&deps.ensureOperatorKey, defaults.ensureOperatorKey)
	fillSetupDep(&deps.registerIdentity, defaults.registerIdentity)
	fillSetupDep(&deps.syncOperatorTrust, defaults.syncOperatorTrust)
	fillSetupDep(&deps.ensureFirewall, defaults.ensureFirewall)
	fillSetupDep(&deps.ensureRelayFirewall, defaults.ensureRelayFirewall)
	fillSetupDep(&deps.scanDeployment, defaults.scanDeployment)
	fillSetupDep(&deps.wipeHost, defaults.wipeHost)
	fillSetupDep(&deps.deployHost, defaults.deployHost)
	fillSetupDep(&deps.readRegistry, defaults.readRegistry)
	fillSetupDep(&deps.preflightRender, defaults.preflightRender)
	fillSetupDep(&deps.waitReady, defaults.waitReady)
	fillSetupDep(&deps.operate, defaults.operate)
	fillSetupDep(&deps.readLogs, defaults.readLogs)
	fillSetupDep(&deps.openStart, defaults.openStart)
	fillSetupDep(&deps.runDoctor, defaults.runDoctor)
	fillSetupDep(&deps.verifySpace, defaults.verifySpace)
	fillSetupDep(&deps.markInstallComplete, defaults.markInstallComplete)
	fillSetupDep(&deps.previewBackup, defaults.previewBackup)
	fillSetupDep(&deps.backupBeforeWipe, defaults.backupBeforeWipe)
	fillSetupDep(&deps.restoreBackupSecrets, defaults.restoreBackupSecrets)
	fillSetupDep(&deps.restoreBackupChannels, defaults.restoreBackupChannels)
	fillSetupDep(&deps.regionCloud, defaults.regionCloud)
	if deps.initStorage == nil {
		deps.initStorage = func(ctx context.Context, snapshot *setupSnapshot, storageHost, sourceRoot string, bundle setupInitBundle) (setupInitSummary, error) {
			return runSetupInit(ctx, deps, snapshot, storageHost, sourceRoot, bundle)
		}
	}
	if deps.initMetadata == nil {
		deps.initMetadata = func(ctx context.Context, snapshot *setupSnapshot, storageHost string, bundle setupInitBundle) (setupInitStorageSummary, error) {
			return runSetupInitMetadata(ctx, deps, snapshot, storageHost, bundle)
		}
	}
	return deps
}

// fillSetupDep 在一项依赖为空时填上默认实现。
func fillSetupDep[T any](field *T, fallback T) {
	if reflect.ValueOf(*field).IsNil() {
		*field = fallback
	}
}

// loadSetupSnapshot 读 moox.toml 与同目录的 moox.secrets.toml。
func loadSetupSnapshot(path string) (*setupSnapshot, error) {
	resolved, err := resolveSetupFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := topology.Load(resolved)
	if err != nil {
		return nil, err
	}
	secrets, err := topology.LoadSecrets(cfg.Path())
	if err != nil {
		return nil, err
	}
	if cfg.NeedsTencentCloud() && !secrets.HasTencentCloud() {
		secrets.Clear()
		return nil, errors.New("config_invalid: 部署里有腾讯云服务器或开了云函数采集，moox.secrets.toml 要填 tencent_cloud.secret_id 和 secret_key")
	}
	return &setupSnapshot{Manifest: cfg, Secrets: secrets}, nil
}

func defaultSetupDeps() setupDeps {
	return setupDeps{
		load:      loadSetupSnapshot,
		runDoctor: defaultSetupDoctor,
		verifySpace: func(ctx context.Context, file string, snapshot *setupSnapshot, spaceID string) error {
			_, err := runSetupVerifySpace(ctx, file, snapshot, spaceID, setupVerifyTimeout)
			return err
		},
		markInstallComplete:   defaultSetupMarkInstallComplete,
		previewBackup:         defaultSetupPreviewBackup,
		backupBeforeWipe:      defaultSetupBackupBeforeWipe,
		restoreBackupSecrets:  defaultSetupRestoreBackupSecrets,
		restoreBackupChannels: defaultSetupRestoreBackupChannels,
		regionCloud:           defaultSetupRegionCloud,
		loadInitBundle:        loadSetupInitBundle,
		scanDeployment:        defaultSetupScanDeployment,
		wipeHost:              defaultSetupWipeHost,
		deployHost:            deploy.Deploy,
		readRegistry:          defaultSetupReadRegistry,
		preflightRender:       defaultSetupPreflightRender,
		waitReady:             defaultSetupWaitReady,
		operate:               defaultSetupOperate,
		readLogs:              defaultSetupReadLogs,
		openStart:             defaultSetupOpenStart,
		validate:              defaultSetupValidate,
		trustHost:             defaultSetupTrustHost,
		applySecrets:          defaultSetupApplySecrets,
		ensureSCFPlan:         defaultSetupEnsureSCFPlan,
		openInitStorage:       defaultOpenSetupInitStorage,
		openInitFactor: func(ctx context.Context, snapshot *setupSnapshot) (setupInitFactor, error) {
			return defaultOpenSetupFactor(ctx, snapshot.Manifest)
		},
		seedTasks:           defaultSetupSeedTasks,
		checkNotification:   defaultSetupCheckNotification,
		ensureOperatorKey:   defaultSetupEnsureOperatorKey,
		registerIdentity:    defaultSetupRegisterIdentity,
		syncOperatorTrust:   defaultSetupSyncOperatorTrust,
		ensureFirewall:      defaultSetupEnsureFirewall,
		ensureRelayFirewall: setupEnsureRelayFirewall,
		login: func(ctx context.Context, snapshot *setupSnapshot) (setupclient.LoginResult, error) {
			baseURL := fmt.Sprintf("https://%s:9527", snapshot.Manifest.ControlHost().Address)
			// 这里只校验登录，用取回的根证书连接，不碰本机信任库。
			if err := refreshSetupConsoleCA(ctx, snapshot.Manifest); err != nil {
				return setupclient.LoginResult{}, fmt.Errorf("browser_ca_trust_failed: 无法从管理台服务器取回 MooX CA 根证书: %w", err)
			}
			return setupclient.VerifyPublicLoginWithCAFile(ctx, baseURL, snapshot.Secrets.Admin.Username, snapshot.Secrets.Admin.Password, tlstrust.CAPath(snapshot.Manifest.ControlHost().Address))
		},
	}
}

func defaultSetupPreflightRender(snapshot *setupSnapshot, sourceRoot string) error {
	if snapshot == nil || snapshot.Manifest == nil {
		return fmt.Errorf("缺少拓扑配置")
	}
	return deploy.PreflightRender(snapshot.Manifest, sourceRoot)
}

func defaultSetupValidate(ctx context.Context, snapshot *setupSnapshot) (setupvalidate.Result, error) {
	if !snapshot.Manifest.NeedsTencentCloud() {
		return setupvalidate.Run(ctx, snapshot.Manifest, setupvalidate.Dependencies{SSH: commandSSHChecker{}})
	}
	identity, err := cloudtencent.NewIdentityValidator(cloudtencent.IdentityOptions{Credentials: cloudtencent.Credentials{
		SecretID: snapshot.Secrets.TencentCloud.SecretID, SecretKey: snapshot.Secrets.TencentCloud.SecretKey,
	}})
	if err != nil {
		return setupvalidate.Result{}, fmt.Errorf("tencent_auth_failed: 腾讯云密钥校验没有通过")
	}
	return setupvalidate.Run(ctx, snapshot.Manifest, setupvalidate.Dependencies{Identity: identity, SSH: commandSSHChecker{}})
}

type commandSSHChecker struct{}

func (commandSSHChecker) Check(ctx context.Context, host topology.Host) error {
	client, err := dialSetupHost(ctx, host)
	if err != nil {
		return err
	}
	defer client.Close()
	return client.Check(ctx)
}

func defaultSetupTrustHost(ctx context.Context, snapshot *setupSnapshot, name, fingerprint string) error {
	host, err := findSetupTrustHost(snapshot.Manifest, name)
	if err != nil {
		return err
	}
	return setupssh.TrustHost(ctx, sshTarget(host), fingerprint, setupssh.Options{Timeout: 15 * time.Second})
}

func isPublicFirewallIP(address string) bool {
	ip := net.ParseIP(strings.TrimSpace(address))
	return ip != nil && ip.To4() != nil && ip.IsGlobalUnicast() &&
		!ip.IsPrivate() && !ip.IsLoopback() && !ip.IsUnspecified() &&
		!ip.IsLinkLocalUnicast() && !ip.IsMulticast()
}

// setupControlFirewallRules 是控制机上浏览器入口的放行规则；没有进程监听 11001，不放行它。
func setupControlFirewallRules() []cloudtencent.CreateFirewallRulesOptions {
	return []cloudtencent.CreateFirewallRulesOptions{
		{
			Protocol: "TCP", Ports: "9527", CidrBlock: "0.0.0.0/0",
			Action: "ACCEPT", Description: "MooX browser HTTPS",
		},
	}
}

// setupEventBusFirewallRule 是 EventBus 端口的放行规则：只放在 EventBus 所在主机上（不一定是控制机），
// 其他主机的客户端和因子机、交易机的出口 IP 都不固定，只能按 0.0.0.0/0 放行，认证由 TLS 与角色凭据完成。
func setupEventBusFirewallRule(eventBusPort int) cloudtencent.CreateFirewallRulesOptions {
	return cloudtencent.CreateFirewallRulesOptions{
		Protocol: "TCP", Ports: fmt.Sprint(eventBusPort), CidrBlock: "0.0.0.0/0",
		Action: "ACCEPT", Description: "MooX EventBus TLS",
	}
}

// setupRuntimeFirewallRules 是控制机上运行时需要的端口（不含 EventBus，见 setupEventBusFirewallRule）。
// 健康端口只听本机，不放行。
func setupRuntimeFirewallRules() []cloudtencent.CreateFirewallRulesOptions {
	return []cloudtencent.CreateFirewallRulesOptions{
		{
			Protocol: "TCP", Ports: "11003", CidrBlock: "0.0.0.0/0",
			Action: "ACCEPT", Description: "MooX service gateway native",
		},
	}
}

func eventBusFirewallIP(
	ctx context.Context,
	address string,
	lookup func(context.Context, string, string) ([]net.IP, error),
) (string, error) {
	if ip := net.ParseIP(address); ip != nil {
		if ipv4 := ip.To4(); ipv4 != nil {
			return ipv4.String(), nil
		}
		return "", fmt.Errorf("事件总线的防火墙规则只支持 IPv4")
	}
	ips, err := lookup(ctx, "ip4", address)
	if err != nil {
		return "", err
	}
	unique := make(map[string]struct{}, len(ips))
	for _, ip := range ips {
		if ipv4 := ip.To4(); ipv4 != nil {
			unique[ipv4.String()] = struct{}{}
		}
	}
	if len(unique) != 1 {
		return "", fmt.Errorf("事件总线的域名要正好解析到一个 IPv4 地址")
	}
	for ip := range unique {
		return ip, nil
	}
	return "", fmt.Errorf("事件总线的域名没有解析到 IPv4 地址")
}

func ensureSetupBrowserCATrust(ctx context.Context, snapshot *setupSnapshot) error {
	return ensureSetupBrowserCATrustWithSource(ctx, snapshot, "")
}

func ensureSetupBrowserCATrustWithSource(ctx context.Context, snapshot *setupSnapshot, sourceDir string) error {
	if snapshot == nil {
		return fmt.Errorf("browser_ca_trust_failed: 缺少安装配置")
	}
	root := strings.TrimSpace(sourceDir)
	if root == "" {
		var err error
		root, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("browser_ca_trust_failed: 找不到仓库根目录：%w", err)
		}
	}
	host := snapshot.Manifest.ControlHost()
	// 管理台的 HTTPS 证书由 MooX CA 签发；先经 SSH 从控制机取回 MooX CA 根证书到本机缓存再安装信任，
	// 不依赖本机残留的旧证书副本。
	if err := refreshSetupConsoleCA(ctx, snapshot.Manifest); err != nil {
		return fmt.Errorf("browser_ca_trust_failed: 无法从管理台服务器取回 MooX CA 根证书: %w", err)
	}
	caPath := tlstrust.CAPath(host.Address)
	manualSteps := manualBrowserTrustSteps(runtime.GOOS, manualBrowserTrustCommandWithRoot(strings.TrimSpace(sourceDir), caPath))
	if !setupHasTerminal() {
		// 没有终端（例如 Agent 代为运行）：Windows、macOS 弹系统确认框由用户批准，其他平台只能在用户终端里用 sudo。
		dialogCtx, cancel := context.WithTimeout(ctx, browserTrustDialogTimeout)
		defer cancel()
		err := installBrowserCAWithDialog(dialogCtx, root, caPath)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, tlstrust.ErrNeedsTerminal):
			return fmt.Errorf("browser_trust_manual: 这一步要管理员授权，当前没有终端。%s", manualSteps)
		default:
			return fmt.Errorf("browser_trust_manual: 系统确认框没有完成（%v）。%s", err, manualSteps)
		}
	}
	if err := tlstrust.EnsureLocalCATrust(ctx, root, caPath); err != nil {
		return fmt.Errorf("browser_trust_manual: 自动安装失败（%v）。%s", err, manualSteps)
	}
	return nil
}

// browserTrustDialogTimeout 是等用户在系统确认框里批准的时间；超时就退回到手工命令，不一直挂着。
const browserTrustDialogTimeout = 3 * time.Minute

// installBrowserCAWithDialog 在测试里替换：真实执行会弹系统确认框并改本机信任库。
var installBrowserCAWithDialog = tlstrust.EnsureLocalCATrustWithDialog

// setupHasTerminal 在测试里替换。复用 golang.org/x/term.IsTerminal（Unix 走 termios，Windows 走 GetConsoleMode），
// 避免 Windows 标准库 os.SameFile(os.Stdin.Stat(), os.Stat("NUL")) 恒为 true 导致 Windows 交互终端被误判为无终端。
var setupHasTerminal = func() bool {
	return isTerminalInput(os.Stdin)
}

// manualBrowserTrustSteps 把手工信任命令写成用户照着做的分步说明；命令里的证书路径与地址来自用户自己的配置。
// 最后一步统一用只读的 --check 确认，Agent 原样转述给用户即可。
func manualBrowserTrustSteps(goos, command string) string {
	check := "完成后运行 moox-cli setup trust-browser --check，status 为 trusted 即可。"
	switch goos {
	case "windows":
		return "请在自己的 PowerShell 里手动导入（只装到当前用户的信任库，不需要管理员，不影响这台电脑的其他用户）：\n" +
			"第 1 步：按 Win + R，输入 powershell，回车，打开一个普通 PowerShell 窗口。\n" +
			"第 2 步：粘贴这条命令并回车：\n" + command + "\n" +
			"第 3 步：弹出「安全警告」时点「是」。\n" + check
	case "darwin":
		return "请在自己的终端里手动安装：\n" +
			"第 1 步：打开「终端」（启动台 › 其他 › 终端）。\n" +
			"第 2 步：粘贴这条命令并回车：\n" + command + "\n" +
			"第 3 步：按提示输入这台电脑管理员账号的密码（输入时不显示）；如果再弹出系统密码框，输同一个密码。\n" + check
	}
	return "请在自己的终端里手动安装：\n" +
		"第 1 步：打开一个终端窗口。\n" +
		"第 2 步：粘贴这条命令并回车：\n" + command + "\n" +
		"第 3 步：按提示输入 sudo 密码（输入时不显示）。WSL 里装的是 Linux 的信任库，Windows 浏览器要在 Windows 侧另装。\n" + check
}

func manualBrowserTrustCommandWithRoot(sourceDir, caPath string) string {
	switch runtime.GOOS {
	case "darwin":
		return "sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain " + caPath
	case "windows":
		escaped := strings.ReplaceAll(caPath, "'", "''")
		return fmt.Sprintf("Import-Certificate -FilePath '%s' -CertStoreLocation Cert:\\CurrentUser\\Root", escaped)
	}
	if strings.TrimSpace(sourceDir) != "" {
		script := filepath.Join(strings.TrimSpace(sourceDir), "scripts", "deploy", "install-moox-ca.sh")
		if info, err := os.Stat(script); err == nil && info.Mode().IsRegular() {
			return "sudo bash " + script + " --ca-file " + caPath
		}
	} else if info, err := os.Stat(filepath.Join("scripts", "deploy", "install-moox-ca.sh")); err == nil && info.Mode().IsRegular() {
		return "sudo bash scripts/deploy/install-moox-ca.sh --ca-file " + caPath
	}
	// 无外部脚本时给出平台原生系统信任命令，避免在 setup trust-browser 自身失败时循环提示用户重跑同一条命令。
	return "sudo cp " + caPath + " /usr/local/share/ca-certificates/moox-ca.crt && sudo update-ca-certificates（RHEL/Fedora 用 sudo cp " + caPath + " /etc/pki/ca-trust/source/anchors/moox-ca.crt && sudo update-ca-trust）"
}

// refreshSetupConsoleCA 在测试里替换。
var refreshSetupConsoleCA = configinit.RefreshConsoleCA

func defaultSetupApplySecrets(ctx context.Context, snapshot *setupSnapshot) (setupclient.ApplyResult, error) {
	// 没填腾讯云密钥（部署不用腾讯云）时没有要写入的默认密钥。
	if !snapshot.Secrets.HasTencentCloud() {
		return setupclient.ApplyResult{Action: "skipped"}, nil
	}
	gateway, err := openCommandGateway(ctx, "", snapshot.Manifest)
	if err != nil {
		return setupclient.ApplyResult{}, err
	}
	defer gateway.Close()
	return setupclient.New(gateway).Apply(ctx, snapshot.Secrets)
}

func dialSetupHost(ctx context.Context, host topology.Host) (setupssh.Client, error) {
	return dialHost(ctx, host)
}

func sshTarget(host topology.Host) setupssh.Target {
	return setupssh.Target{Name: host.Name, Address: host.Address, Port: host.Port, Username: host.Username}
}

func findSetupHost(manifest *topology.Config, name string) (topology.Host, error) {
	for _, host := range manifest.Hosts() {
		if strings.EqualFold(host.Name, strings.TrimSpace(name)) {
			return host, nil
		}
	}
	return topology.Host{}, fmt.Errorf("setup_host_not_found: moox.toml 里没有主机 %s", name)
}

func resolveStorageDeploymentHost(manifest *topology.Config, name string) (topology.Host, error) {
	name = strings.TrimSpace(name)
	if name == "" && manifest.StorageHost().Name != "" {
		name = manifest.StorageHost().Name
	}
	host, err := findSetupHost(manifest, name)
	if err != nil {
		return topology.Host{}, err
	}
	if manifest.StorageHost().Name != "" && !strings.EqualFold(host.Name, manifest.StorageHost().Name) {
		return topology.Host{}, fmt.Errorf("storage_host_required: 要填部署了 Storage 的主机")
	}
	if manifest.ComponentHost("storage-view") != "" && !sameHostEndpoint(host, manifest.HostByID(manifest.ComponentHost("storage-view"))) {
		return topology.Host{}, fmt.Errorf("storage_view_hosts_must_share_endpoint: storage-primary 和 storage-view 要部署在同一台主机")
	}
	return host, nil
}

func sameHostEndpoint(left, right topology.Host) bool {
	leftAddress := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(left.Address)), ".")
	rightAddress := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(right.Address)), ".")
	if parsed := net.ParseIP(leftAddress); parsed != nil {
		leftAddress = parsed.String()
	}
	if parsed := net.ParseIP(rightAddress); parsed != nil {
		rightAddress = parsed.String()
	}
	return leftAddress == rightAddress && left.Port == right.Port
}

func findSetupTrustHost(manifest *topology.Config, name string) (topology.Host, error) {
	return findSetupHost(manifest, name)
}

func clearSetupSecrets(snapshot *setupSnapshot) {
	if snapshot != nil {
		snapshot.Secrets.Clear()
	}
}

func writeSetupJSON(cmd *cobra.Command, value any) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}
