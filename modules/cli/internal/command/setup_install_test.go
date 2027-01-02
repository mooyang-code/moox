package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	doctorcli "github.com/mooyang-code/moox/modules/cli/internal/doctor"
	setupbackup "github.com/mooyang-code/moox/modules/cli/internal/setup/backup"
	setupclient "github.com/mooyang-code/moox/modules/cli/internal/setup/client"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	setupdataformat "github.com/mooyang-code/moox/modules/cli/internal/setup/dataformat"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deploy"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deployscan"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/identitybundle"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	pkgdataformat "github.com/mooyang-code/moox/packages/dataformat"
)

// fourHostSnapshot 是示例拓扑：控制机、存储机（带 EventBus）、交易机、只能出站的因子机。
func fourHostSnapshot(t *testing.T) *setupSnapshot {
	t.Helper()
	cfg, err := topology.Parse([]byte(`[hosts.control]
address = "203.0.113.10"
ssh = { port = 22, username = "ubuntu" }

[hosts.storage]
address = "203.0.113.11"
ssh = { port = 22, username = "ubuntu" }

[hosts.trading]
address = "203.0.113.12"
ssh = { port = 22, username = "ubuntu" }

[hosts.factor]
address = "192.0.2.30"
reachability = "outbound"
ssh = { port = 22, username = "builder" }

[deployments]
control = ["admin", "monitor", "collector", "factor-mgr", "archive-mgr", "strategy"]
storage = ["storage-primary", "storage-view", "eventbus"]
trading = ["trade", "egress-proxy", "collector-stream"]
factor = ["factor-engine", "archive-worker"]
`))
	require.NoError(t, err)
	secrets, err := topology.ParseSecrets([]byte(`[admin]
username = "admin"
password = "admin-test-password"

[tencent_cloud]
secret_id = "AKID-test-secret"
secret_key = "cloud-test-secret"
`))
	require.NoError(t, err)
	return &setupSnapshot{Manifest: &cfg, Secrets: &secrets}
}

// installHarness 把部署、初始化、启动、验收、备份与完成标记都换成记录调用；reports 是只读检测的结果，清空后变成空机。
type installHarness struct {
	t        *testing.T
	snapshot *setupSnapshot
	deps     setupDeps
	mu       sync.Mutex
	calls    []string
	fail     string
	reports  []deployscan.HostReport
	operator string
	source   string
	// file 是临时目录里的 moox.toml 路径，保证测试写 moox.backup 不污染仓库工作区。
	file string
	// previewSecrets/previewChannels/previewBackupErr 控制清空前备份预览行为。
	previewSecrets   int
	previewChannels  int
	previewBackupErr error
	// backupBeforeWipeErr 控制清空前自动备份失败。
	backupBeforeWipeErr error
	// restoreSecretsErr/restoreChannelsErr 控制安装自动导入密钥/告警渠道失败。
	restoreSecretsErr  error
	restoreChannelsErr error
	// restoreOverwrite 依次记下每次导入（密钥、告警渠道）收到的 overwrite：新装与 --wipe 为 true，续装为 false。
	restoreOverwrite []bool
	// scfPackageWarning 不为空时代码包这一步失败，内容是摘要里的警告。
	scfPackageWarning string
	// missingMetadata、missingTasks 是保留更新后比对出来的缺项；seedTasksErr 让比对失败。
	missingMetadata []string
	missingTasks    []setupBuiltinTask
	seedTasksErr    error
	// seedDirs 是读种子用过的目录，initSources 是完整初始化收到的源目录。
	seedDirs, initSources []string
	// stderr 是最近一次 run 的标准错误（进度行在这里）。
	stderr string
	// registry 是线上登记；nil 表示没有可比的登记。
	registry *setupclient.Registry
}

func newInstallHarness(t *testing.T) *installHarness {
	t.Helper()
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	workDir := t.TempDir()
	physWorkDir, err := filepath.EvalSymlinks(workDir)
	require.NoError(t, err)
	operatorDir := filepath.Join(physWorkDir, "operator")
	require.NoError(t, os.MkdirAll(operatorDir, 0o700))
	h := &installHarness{
		t:               t,
		snapshot:        fourHostSnapshot(t),
		operator:        operatorDir,
		file:            filepath.Join(workDir, "moox.toml"),
		previewSecrets:  3,
		previewChannels: 2,
	}
	// setup start-space 要读源码目录里的内置采集任务与因子种子。
	h.source = startRepository(t)
	seedDir := filepath.Join(h.source, "config", "setup")
	writeLibrary(t, filepath.Join(seedDir, "factors"), "lib.yaml")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "factor-tasks.yaml"), []byte(testSeed), 0o600))
	for _, host := range h.snapshot.Manifest.Hosts() {
		h.reports = append(h.reports, deployscan.HostReport{Host: host.Name, Root: "/data/moox", Linger: true, Journald: true, DiskFreeKB: 50 << 20, ArchiveKB: -1})
	}
	record := func(name string) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.calls = append(h.calls, name)
		if name == h.fail {
			return errors.New("boom " + name)
		}
		return nil
	}
	h.deps = setupDeps{
		load:            func(string) (*setupSnapshot, error) { return h.snapshot, nil },
		preflightRender: func(*setupSnapshot, string) error { return nil },
		loadInitBundle: func(dir string) (setupInitBundle, error) {
			h.seedDirs = append(h.seedDirs, dir)
			// 种子里有哪些空间：--space-id 的存在性校验按它判。
			return setupInitBundle{SpaceIDs: []string{"crypto", "stockcn"}}, nil
		},
		scanDeployment: func(_ context.Context, _ *setupSnapshot, options deployscan.Options) ([]deployscan.HostReport, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			// 与 deployscan.Scan 一致：点名只看那一台；不点名时停用的主机只在清空时检测。
			return slices.DeleteFunc(slices.Clone(h.reports), func(report deployscan.HostReport) bool {
				if options.Host != "" {
					return report.Host != options.Host
				}
				return !h.snapshot.Manifest.HostByID(report.Host).Enabled && !options.Wipe
			}), nil
		},
		wipeHost: func(_ context.Context, host topology.Host, root string) (deployscan.HostResult, error) {
			if err := record("wipe:" + host.Name); err != nil {
				return deployscan.HostResult{}, err
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			for i := range h.reports {
				if h.reports[i].Host == host.Name {
					h.reports[i].Entries, h.reports[i].Units, h.reports[i].Active = nil, nil, nil
					h.reports[i].Installed, h.reports[i].InstallComplete, h.reports[i].Version = false, false, nil
					h.reports[i].DataFormats = nil
				}
			}
			return deployscan.HostResult{Host: host.Name}, nil
		},
		ensureFirewall: func(context.Context, *setupSnapshot) (setupFirewallSummary, error) {
			return setupFirewallSummary{Status: "ready"}, record("firewall")
		},
		readRegistry: func(context.Context, string, string, *setupSnapshot) (*setupclient.Registry, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.registry, nil
		},
		deployHost: func(_ context.Context, options deploy.Options) (deploy.Result, error) {
			name := "deploy:" + options.HostID
			if len(options.Components) != 0 {
				name += ":" + strings.Join(options.Components, ",")
			}
			return deploy.Result{Host: options.HostID}, record(name)
		},
		waitReady: func(_ context.Context, host topology.Host, _ []string, _ time.Duration) (map[string]string, error) {
			return nil, record("ready:" + host.Name)
		},
		initMetadata: func(context.Context, *setupSnapshot, string, setupInitBundle) (setupInitStorageSummary, error) {
			return setupInitStorageSummary{}, record("init-metadata")
		},
		initStorage: func(_ context.Context, snapshot *setupSnapshot, _, sourceRoot string, _ setupInitBundle) (setupInitSummary, error) {
			h.initSources = append(h.initSources, sourceRoot)
			console := describeSetupConsoleLinks(snapshot)
			return setupInitSummary{
				Notification: &setupNotificationSummary{
					Status:  notificationEmpty,
					Warning: fmt.Sprintf("尚未配置告警通知渠道，系统异常时不会推送通知；请打开管理台「资源与运维 › 监控告警」添加：%s", console.MonitorURL),
				},
				Console: console,
			}, record("init")
		},
		openInitStorage: func(context.Context, *setupSnapshot, string) (setupInitStorage, error) {
			return &fakeSetupInitStorage{missing: h.missingMetadata}, nil
		},
		seedTasks: func(_ context.Context, _ *setupSnapshot, check bool) (setupBuiltinTasks, error) {
			require.True(t, check, "保留更新只比对，不写入")
			return setupBuiltinTasks{Tasks: h.missingTasks}, h.seedTasksErr
		},
		openInitFactor: func(context.Context, *setupSnapshot) (setupInitFactor, error) { return &fakeSetupInitFactor{}, nil },
		runDoctor:      func(context.Context, string, *setupSnapshot) error { return record("doctor") },
		verifySpace:    func(context.Context, string, *setupSnapshot, string) error { return record("verify") },
		ensureSCFPlan: func(context.Context, *setupSnapshot, string) (*setupSCFPlanSummary, error) {
			if err := record("scf-package"); err != nil {
				return nil, err
			}
			if h.scfPackageWarning != "" {
				return &setupSCFPlanSummary{Enabled: true, Status: "failed", Spaces: []setupSCFPlanSpaceResult{{SpaceID: "crypto", Action: "failed", Warning: h.scfPackageWarning}}}, nil
			}
			return &setupSCFPlanSummary{Enabled: true, Status: "ready", Spaces: []setupSCFPlanSpaceResult{{SpaceID: "crypto", Action: "uploaded", Version: "v0.0.7-1d303518"}}}, nil
		},
		markInstallComplete: func(_ context.Context, _ *setupSnapshot, _ []string) error {
			if err := record("mark-complete"); err != nil {
				return err
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			for i := range h.reports {
				if h.reports[i].Host == "control" {
					h.reports[i].InstallComplete = true
				}
			}
			return nil
		},
		previewBackup: func(context.Context, string, *setupSnapshot) (int, int, error) {
			if h.previewBackupErr != nil {
				return 0, 0, h.previewBackupErr
			}
			return h.previewSecrets, h.previewChannels, nil
		},
		backupBeforeWipe: func(_ context.Context, _ string, _ *setupSnapshot, backupPath string) (setupBackupOutput, error) {
			if err := record("backup-before-wipe"); err != nil {
				return setupBackupOutput{}, err
			}
			if h.backupBeforeWipeErr != nil {
				return setupBackupOutput{}, h.backupBeforeWipeErr
			}
			creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
			if err != nil {
				return setupBackupOutput{}, err
			}
			defer creds.Clear()
			channels := make([]setupbackup.Channel, h.previewChannels)
			for i := range channels {
				channels[i] = setupbackup.Channel{ChannelType: "wecom", WebhookURL: fmt.Sprintf("https://example.com/hook/%d", i)}
			}
			sealed, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"auto"}`, h.previewSecrets, channels, creds, time.Now())
			if err != nil {
				return setupBackupOutput{}, err
			}
			if err := setupbackup.WriteAtomic(backupPath, sealed); err != nil {
				return setupBackupOutput{}, err
			}
			return setupBackupOutput{Path: backupPath, SecretCount: h.previewSecrets, ChannelCount: h.previewChannels}, nil
		},
		// 两步导入与真实依赖一致：本机有备份就导入，没有就跳过；导入不改备份文件。
		restoreBackupSecrets: func(_ context.Context, file string, snapshot *setupSnapshot, overwrite bool) (*setupRestoreBackupSummary, error) {
			if err := record("restore-secrets"); err != nil {
				return nil, err
			}
			h.restoreOverwrite = append(h.restoreOverwrite, overwrite)
			if h.restoreSecretsErr != nil {
				return nil, h.restoreSecretsErr
			}
			backupPath := setupBackupPath(file, snapshot.Manifest)
			meta, exists, err := setupbackup.ReadMetadata(backupPath)
			if err != nil {
				return nil, err
			}
			if !exists {
				return &setupRestoreBackupSummary{Status: "no_backup", Path: backupPath, Note: "本机没有备份，请到管理台录入"}, nil
			}
			return &setupRestoreBackupSummary{
				Status:         "secrets_imported",
				Path:           backupPath,
				SecretsCreated: int32(meta.Secrets.Count),
				Note:           fmt.Sprintf("已导入 %d 把密钥", meta.Secrets.Count),
			}, nil
		},
		restoreBackupChannels: func(_ context.Context, file string, snapshot *setupSnapshot, overwrite bool) (*setupRestoreBackupSummary, error) {
			if err := record("restore-channels"); err != nil {
				return nil, err
			}
			h.restoreOverwrite = append(h.restoreOverwrite, overwrite)
			if h.restoreChannelsErr != nil {
				return nil, h.restoreChannelsErr
			}
			backupPath := setupBackupPath(file, snapshot.Manifest)
			meta, exists, err := setupbackup.ReadMetadata(backupPath)
			if err != nil {
				return nil, err
			}
			if !exists {
				return &setupRestoreBackupSummary{Status: "no_backup", Path: backupPath, Note: "本机没有备份，请到管理台录入"}, nil
			}
			return &setupRestoreBackupSummary{
				Status:          "imported",
				Path:            backupPath,
				ChannelsCreated: int32(meta.NotificationChannels.Count),
				Note:            fmt.Sprintf("已导入 %d 个告警渠道", meta.NotificationChannels.Count),
			}, nil
		},
		openStart: func(context.Context, string, *setupSnapshot) (setupStartClient, func(), error) {
			if err := record("start"); err != nil {
				return nil, nil, err
			}
			client := startClient()
			client.tasks = []*collectorpb.CollectionTask{{TaskId: "a"}}
			return client, func() {}, nil
		},
	}
	return h
}

func (h *installHarness) backupPath() string {
	return topology.BackupPathFor(h.file)
}

// writeBackup 用当前钥匙串在本机写一份备份（secrets 把密钥、channels 个告警渠道），返回文件字节。
func (h *installHarness) writeBackup(secrets, channels int) []byte {
	h.t.Helper()
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	require.NoError(h.t, err)
	defer creds.Clear()
	list := make([]setupbackup.Channel, channels)
	for i := range list {
		list[i] = setupbackup.Channel{ChannelType: "feishu", WebhookURL: fmt.Sprintf("https://open.feishu.cn/hook/manual-%d", i)}
	}
	raw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"manual"}`, secrets, list, creds, time.Now())
	require.NoError(h.t, err)
	require.NoError(h.t, setupbackup.WriteAtomic(h.backupPath(), raw))
	return raw
}

// backupBytes 读回本机备份文件的字节。
func (h *installHarness) backupBytes() []byte {
	h.t.Helper()
	raw, err := os.ReadFile(h.backupPath())
	require.NoError(h.t, err)
	return raw
}

// run 执行一条 setup 子命令；install、deploy、wipe 另带上临时的操作员身份目录。
func (h *installHarness) run(args ...string) (string, error) {
	h.t.Helper()
	cmd := newSetupCommand(h.deps)
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	args = append(args, "--file", h.file)
	if slices.Contains([]string{"install", "deploy", "wipe"}, args[0]) {
		args = append(args, "--operator-dir", h.operator)
	}
	if slices.Contains([]string{"install", "deploy"}, args[0]) {
		args = append(args, "--source-dir", h.source)
	}
	cmd.SetArgs(args)
	err := cmd.Execute()
	h.stderr = stderr.String()
	return out.String(), err
}

func (h *installHarness) report(host string) *deployscan.HostReport {
	for i := range h.reports {
		if h.reports[i].Host == host {
			return &h.reports[i]
		}
	}
	h.t.Fatalf("没有主机 %s", host)
	return nil
}

// markIncomplete 把各主机标记为有 version.json 但控制机无完成标记（没装完状态）。
func (h *installHarness) markIncomplete() {
	for i := range h.reports {
		h.reports[i].Installed = true
		h.reports[i].InstallComplete = false
		h.reports[i].Version = json.RawMessage(`{"version":"v0.0.1"}`)
		h.reports[i].Entries, h.reports[i].Units = []string{"bin", "version.json"}, []string{"moox-host-gateway.service"}
	}
}

// markInstalled 把各主机标记为已装好（控制机带有 install-complete.json 完成标记）。
func (h *installHarness) markInstalled() {
	h.markIncomplete()
	h.report("control").InstallComplete = true
	h.report("control").Entries = append(h.report("control").Entries, deploy.InstallCompleteFile)
}

// 真实入口用的依赖不能有空函数：测试里注入假依赖时看不出这个问题，到真机上才空指针崩溃。
func TestDefaultSetupDepsHaveNoNilFunction(t *testing.T) {
	deps := reflect.ValueOf(completeSetupDeps(setupDeps{}))
	for i := range deps.NumField() {
		assert.False(t, deps.Field(i).IsNil(), "setupDeps.%s 没有默认值", deps.Type().Field(i).Name)
	}
}

// 三种状态（fresh、incomplete、installed）各自的预检内容。
func TestSetupInstallPreviewCoversThreeStatesAndFormatComparison(t *testing.T) {
	h := newInstallHarness(t)

	// 1. fresh（没装过）：直接展示新安装步骤，无 wipe 选项，不动任何主机。
	out, err := h.run("install", "--space-id", "crypto")
	require.NoError(t, err)
	preview := parsePreview(t, out)
	require.Equal(t, "install", preview["action"])
	require.Equal(t, deployscan.RouteFresh, preview["route"])
	require.NotContains(t, preview, "wipe", "没装过时没有清空范围")
	require.NotContains(t, preview, "options")
	require.Empty(t, h.calls, "预检不改任何东西")

	// 2. incomplete（没装完）：并排列出 keep（resume）与 wipe，带数据格式比对与备份条数。
	h.markIncomplete()
	h.report("factor").ArchiveKB = 2048
	out, err = h.run("install", "--space-id", "crypto")
	require.NoError(t, err)
	preview = parsePreview(t, out)
	require.Equal(t, deployscan.RouteIncomplete, preview["route"])
	opts := preview["options"].(map[string]any)
	keepOpt := opts["keep"].(map[string]any)
	wipeOpt := opts["wipe"].(map[string]any)
	require.Equal(t, true, keepOpt["available"])
	require.Equal(t, "resume", keepOpt["mode"])
	require.Equal(t, true, wipeOpt["available"])
	wipeBackup := wipeOpt["backup"].(map[string]any)
	require.Equal(t, "will_backup", wipeBackup["status"])
	require.EqualValues(t, 3, wipeBackup["secret_count"])
	require.EqualValues(t, 2, wipeBackup["channel_count"])
	require.Contains(t, preview["note"], "归档文件")
	require.Contains(t, preview["note"], "唯一可能补不回来")
	require.Empty(t, h.calls)

	// 3. installed（已装好）：不带 --space-id 也能预检，keep 走 update 视图（含 hosts/moves/update 步骤），wipe 带备份与清空摘要。
	h.markInstalled()
	*h.report("factor") = deployscan.HostReport{Host: "factor", Root: "/data/moox", Linger: true, Journald: true, DiskFreeKB: 50 << 20, ArchiveKB: -1}
	control := h.report("control")
	control.Version = json.RawMessage(`{"version":"v0.0.1","components":{"admin":{},"host-gateway":{}}}`)
	control.Units = []string{"moox-admin.service", "moox-host-gateway.service", "moox-old.service"}
	h.report("storage").Units = append(h.report("storage").Units, "moox-collector.service")

	out, err = h.run("install")
	require.NoError(t, err)
	preview = parsePreview(t, out)
	require.Equal(t, deployscan.RouteInstalled, preview["route"])
	opts = preview["options"].(map[string]any)
	keepOpt = opts["keep"].(map[string]any)
	require.Equal(t, true, keepOpt["available"])
	require.Equal(t, "update", keepOpt["mode"])
	hosts := map[string]map[string]any{}
	for _, host := range keepOpt["hosts"].([]any) {
		hosts[host.(map[string]any)["host"].(string)] = host.(map[string]any)
	}
	require.Equal(t, "v0.0.1", hosts["control"]["version"])
	require.Contains(t, hosts["control"]["update"], "admin")
	require.Contains(t, hosts["control"]["install"], "monitor")
	require.Equal(t, []any{"old"}, hosts["control"]["remove"])
	require.Equal(t, []any{map[string]any{"component": "collector", "from": "storage", "to": "control"}}, keepOpt["moves"])
	for _, step := range keepOpt["steps"].([]any) {
		require.Contains(t, updateStepKinds, step.(map[string]any)["kind"], "已装好保留更新不初始化、不导入备份、不启动空间、不验收")
	}
	require.Empty(t, h.calls)
}

// 装过的目标机带 --yes 但未选 --keep 或 --wipe 时直接拒绝，且不动任何主机；同时传两者也拒绝。
func TestSetupInstallRejectsAmbiguousChoiceWhenInstalledOrIncomplete(t *testing.T) {
	for _, state := range []string{"incomplete", "installed"} {
		t.Run(state, func(t *testing.T) {
			h := newInstallHarness(t)
			if state == "incomplete" {
				h.markIncomplete()
			} else {
				h.markInstalled()
			}
			_, err := h.run("install", "--space-id", "crypto", "--yes")
			require.ErrorContains(t, err, "install_choice_required")
			require.Empty(t, h.calls, "未作选择时不得触碰任何主机")

			_, err = h.run("install", "--space-id", "crypto", "--yes", "--keep", "--wipe", "sha256:abc")
			require.ErrorContains(t, err, "install_choice_conflict")
			require.Empty(t, h.calls)
		})
	}
}

// 数据格式有变化或未知时：预检标出不兼容组件且 keep.available=false，--keep --yes 被拒绝且不动任何主机。
func TestSetupInstallKeepRejectedOnDataFormatMismatch(t *testing.T) {
	staleRec, err := pkgdataformat.Build("admin", map[string]string{pkgdataformat.PartSQLiteSchema: "sha256:old"})
	require.NoError(t, err)
	staleRaw, err := json.Marshal(staleRec)
	require.NoError(t, err)

	for name, formats := range map[string]map[string]deployscan.ComponentDataFormat{
		"changed": {"admin": {HasData: true, FormatText: string(staleRaw)}},
		"unknown": {"monitor": {HasData: true, FormatText: ""}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newInstallHarness(t)
			h.markInstalled()
			h.report("control").DataFormats = formats

			out, err := h.run("install")
			require.NoError(t, err)
			preview := parsePreview(t, out)
			df := preview["data_format"].(map[string]any)
			require.Equal(t, false, df["can_keep"])
			require.NotEmpty(t, df["incompatible"])
			keepOpt := preview["options"].(map[string]any)["keep"].(map[string]any)
			require.Equal(t, false, keepOpt["available"])
			require.Contains(t, keepOpt["reject_reason"], "data_format_incompatible")

			_, err = h.run("install", "--keep", "--yes")
			require.ErrorContains(t, err, "data_format_incompatible")
			if name == "changed" {
				require.ErrorContains(t, err, "control/admin")
			} else {
				require.ErrorContains(t, err, "control/monitor")
			}
			require.Empty(t, h.calls, "格式不兼容拒绝保留时不得触碰任何主机")
		})
	}
}

// 顺序：控制机先装 Admin 与主机级组件，Admin 就绪后立即导入本机备份里的密钥（确保后续部署 archive-worker 等组件时能读到对象存储密钥），
// 再装带 EventBus、Storage 的主机，导入元数据，控制机其余组件，其余主机（因子机最后），
// 统一等一次全部就绪，导入本机备份里的告警渠道（在完整初始化之前！），然后是完整初始化、启动、自检、验收，最后在控制机写完成标记。
func TestSetupInstallFreshRunsStepsInDependencyOrderAndMarksComplete(t *testing.T) {
	h := newInstallHarness(t)
	out, err := h.run("install", "--space-id", "crypto", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, `"status":"installed"`)
	require.Contains(t, out, `"mode":"fresh"`)
	require.Contains(t, out, `"url":"https://203.0.113.10:9527"`)
	require.Contains(t, out, `"secrets_url":"https://203.0.113.10:9527/#/settings/secrets"`)
	require.Contains(t, out, `"monitor_url":"https://203.0.113.10:9527/#/ops/monitor"`)
	require.Contains(t, h.stderr, "https://203.0.113.10:9527/#/settings/secrets")
	require.Contains(t, h.stderr, "https://203.0.113.10:9527/#/ops/monitor")
	require.Contains(t, h.stderr, "尚未配置告警通知渠道")
	ready := slices.DeleteFunc(slices.Clone(h.calls), func(call string) bool { return !strings.HasPrefix(call, "ready:") })
	require.Len(t, ready, 4, "最后对四台主机各等一次就绪")
	sequence := slices.DeleteFunc(slices.Clone(h.calls), func(call string) bool { return strings.HasPrefix(call, "ready:") })
	require.Equal(t, []string{
		"firewall",
		"deploy:control:admin,host-gateway,host-agent",
		"restore-secrets",
		"deploy:storage",
		"init-metadata",
		"deploy:control",
		"deploy:trading",
		"deploy:factor",
		"restore-channels",
		"init",
		"start",
		"doctor",
		"verify",
		"mark-complete",
	}, sequence)
	// 密钥导入在控制机 Admin 起来之后、其余主机部署之前；告警渠道导入在全部就绪之后、完整初始化之前。
	last := func(prefix string) int {
		at := -1
		for i, call := range h.calls {
			if strings.HasPrefix(call, prefix) {
				at = i
			}
		}
		return at
	}
	require.Less(t, slices.Index(h.calls, "deploy:control:admin,host-gateway,host-agent"), slices.Index(h.calls, "restore-secrets"))
	require.Less(t, slices.Index(h.calls, "restore-secrets"), slices.Index(h.calls, "deploy:factor"))
	require.Less(t, last("deploy:"), slices.IndexFunc(h.calls, func(call string) bool { return strings.HasPrefix(call, "ready:") }))
	require.Less(t, last("ready:"), slices.Index(h.calls, "restore-channels"))
	require.Less(t, slices.Index(h.calls, "restore-channels"), slices.Index(h.calls, "init"))
	require.True(t, h.report("control").InstallComplete, "验收通过后应在控制机写出完成标记")
}

// 单机拓扑：控制机第一次就要带上 EventBus 与 Storage，否则导入元数据时 Storage 还不在；密钥备份导入紧接其后、在导入元数据与部署其余组件之前。
func TestSetupInstallStepsKeepDependenciesOnControlInFirstPass(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	steps := setupInstallSteps(snapshot.Manifest, "stockcn")
	require.Equal(t, installOperator, steps[0].Kind, "第一步准备这台电脑的 moox-cli 签名私钥，控制机 bootstrap 时登记它的公钥")
	require.Equal(t, installDeploy, steps[2].Kind)
	require.Equal(t, []string{"admin", "host-gateway", "host-agent", "eventbus", "storage-primary"}, steps[2].Components)
	require.Equal(t, installRestoreSecrets, steps[3].Kind)
	require.Equal(t, installInitMetadata, steps[4].Kind)
}

// 没装完（incomplete）时选 --keep：接着跑完安装流程并写出完成标记，数据保留不清空，复用操作员密钥。
func TestSetupInstallIncompleteKeepResumesAndMarksComplete(t *testing.T) {
	h := newInstallHarness(t)
	h.fail = "deploy:trading"
	_, err := h.run("install", "--space-id", "crypto", "--yes")
	require.ErrorContains(t, err, "install_step_failed")
	require.ErrorContains(t, err, "moox-cli setup deploy --host trading", "给出单独重跑这一步的命令")
	require.NotContains(t, h.calls, "init", "失败之后的步骤不执行")
	require.NotContains(t, h.calls, "mark-complete", "失败时不能写完成标记")

	keyFile := filepath.Join(h.operator, identitybundle.OperatorKeyFile)
	firstKey, err := os.ReadFile(keyFile)
	require.NoError(t, err)

	// 模拟首次部署在 control 完成后中断，Admin 已有匹配格式的数据。
	expected, err := setupdataformat.Expected()
	require.NoError(t, err)
	adminFmt, err := json.Marshal(expected["admin"])
	require.NoError(t, err)
	h.fail, h.calls = "", nil
	h.markIncomplete()
	h.report("control").DataFormats = map[string]deployscan.ComponentDataFormat{
		"admin": {HasData: true, FormatText: string(adminFmt)},
	}

	out, err := h.run("install", "--space-id", "crypto", "--keep", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, `"status":"installed"`)
	require.Contains(t, out, `"mode":"resume"`)
	again, err := os.ReadFile(keyFile)
	require.NoError(t, err)
	require.Equal(t, firstKey, again, "续装不换 moox-cli 的密钥")
	require.Contains(t, h.calls, "deploy:control:admin,host-gateway,host-agent")
	require.Contains(t, h.calls, "restore-secrets")
	require.Contains(t, h.calls, "restore-channels")
	require.Contains(t, h.calls, "verify")
	require.Contains(t, h.calls, "mark-complete")
	for _, call := range h.calls {
		require.False(t, strings.HasPrefix(call, "wipe:"), "选 --keep 不清空")
	}
}

// 保留更新前发现 moox.toml 与线上登记不一致：动手前停下，确认后加 --accept-registry-changes 才继续。
func TestSetupInstallKeepStopsOnRegistryChanges(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	h.registry = &setupclient.Registry{}

	_, err := h.run("install", "--keep", "--yes")
	require.ErrorContains(t, err, "registry_changed")
	require.Empty(t, h.calls, "停下时不能动任何主机")

	_, err = h.run("install", "--keep", "--yes", "--accept-registry-changes")
	require.NoError(t, err)
	require.NotEmpty(t, h.calls)
}

// 已装好（installed）时选 --keep：不需要 --space-id，只换二进制与配置（不初始化、不导入备份、不启动空间、不验收、不重写完成标记）。
func TestSetupInstallInstalledKeepUpdatesWithoutSpaceIDOrInit(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()

	out, err := h.run("install", "--keep", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, `"status":"updated"`)
	require.Contains(t, out, `"mode":"keep"`)
	progress := slices.DeleteFunc(strings.Split(strings.TrimSpace(h.stderr), "\n"), func(line string) bool { return !strings.HasPrefix(line, "[") })
	require.Len(t, progress, 8)
	for i, line := range progress {
		require.True(t, strings.HasPrefix(line, fmt.Sprintf("[%d/8] ", i+1)), line)
	}
	ready := slices.DeleteFunc(slices.Clone(h.calls), func(call string) bool { return !strings.HasPrefix(call, "ready:") })
	require.Len(t, ready, 4, "最后对四台主机各等一次就绪")
	sequence := slices.DeleteFunc(slices.Clone(h.calls), func(call string) bool { return strings.HasPrefix(call, "ready:") })
	require.Equal(t, []string{
		"firewall",
		"deploy:control:admin,host-gateway,host-agent",
		"deploy:storage",
		"deploy:control",
		"deploy:trading",
		"deploy:factor",
	}, sequence)
	require.NotContains(t, h.calls, "init-metadata")
	require.NotContains(t, h.calls, "restore-secrets")
	require.NotContains(t, h.calls, "restore-channels")
	require.NotContains(t, h.calls, "init")
	require.NotContains(t, h.calls, "start")
	require.NotContains(t, h.calls, "doctor")
	require.NotContains(t, h.calls, "verify")
	require.NotContains(t, h.calls, "mark-complete")

	// 一步失败时停下，报错带错误码和单独重跑这一步的命令。
	h.calls, h.fail = nil, "deploy:trading"
	_, err = h.run("install", "--keep", "--yes")
	require.ErrorContains(t, err, "install_step_failed")
	require.ErrorContains(t, err, "moox-cli setup deploy --host trading")
	require.NotContains(t, h.calls, "deploy:factor")

	// 没开 linger 时什么都不做。
	h.calls, h.fail = nil, ""
	h.report("storage").Linger = false
	_, err = h.run("install", "--keep", "--yes")
	require.ErrorContains(t, err, "manual_steps_required")
	require.Empty(t, h.calls)
}

// 已装好时的 --keep 不导入本机备份（不会盖掉管理台上后来改过的密钥），也不改备份文件。
func TestSetupInstallInstalledKeepNeverImportsBackup(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	raw := h.writeBackup(4, 1)

	out, err := h.run("install", "--keep", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, `"status":"updated"`)
	require.NotContains(t, out, "backup_restore")
	require.NotContains(t, h.calls, "restore-secrets")
	require.NotContains(t, h.calls, "restore-channels")
	require.Equal(t, raw, h.backupBytes())
}

// 新安装时本机有备份就导入，不管它是何时、怎样写出的（手动备份也一样）；预检会先说明。
func TestSetupInstallFreshImportsExistingBackup(t *testing.T) {
	h := newInstallHarness(t)
	raw := h.writeBackup(2, 1)

	out, err := h.run("install", "--space-id", "crypto")
	require.NoError(t, err)
	restore := parsePreview(t, out)["backup_restore"].(map[string]any)
	require.Equal(t, "will_import", restore["status"])
	require.EqualValues(t, 2, restore["secret_count"])
	require.EqualValues(t, 1, restore["channel_count"])

	out, err = h.run("install", "--space-id", "crypto", "--yes")
	require.NoError(t, err)
	require.Contains(t, h.calls, "restore-secrets")
	require.Contains(t, h.calls, "restore-channels")
	require.Equal(t, []bool{true, true}, h.restoreOverwrite, "新装覆盖导入（盖掉部署时生成的初始值）")
	require.Contains(t, out, `"secrets_created":2`)
	require.Contains(t, out, `"channels_created":1`)
	require.Equal(t, raw, h.backupBytes(), "导入不改备份文件")
}

// 保留更新结束后列出这一版新带、线上还没有的内置数据；都齐时不提，比对失败只提醒，不算更新失败。
func TestSetupInstallKeepReportsBuiltinGap(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	out, err := h.run("install", "--keep", "--yes")
	require.NoError(t, err)
	require.NotContains(t, out, "builtin_gap")

	h.missingMetadata = []string{"spaces/stockjp"}
	h.missingTasks = []setupBuiltinTask{{SpaceID: "stockjp", TaskID: "t9", TaskName: "日股 K 线 5m"}}
	out, err = h.run("install", "--keep", "--yes")
	require.NoError(t, err)
	var output map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &output))
	gap := output["builtin_gap"].(map[string]any)
	require.Equal(t, []any{"spaces/stockjp"}, gap["metadata"])
	require.Len(t, gap["collection_tasks"], 1)
	require.Contains(t, gap["note"], "setup init")

	h.seedTasksErr = errors.New("boom")
	out, err = h.run("install", "--keep", "--yes")
	require.NoError(t, err)
	require.NotContains(t, out, "builtin_gap")
	require.Contains(t, h.stderr, "更新已完成")
}

// 开了云函数采集时，保留更新在全部组件就绪之后最后检查云函数代码包（最新包不是这个版本就上传）；
// 检查失败时报错，并给出单独上传这个版本的命令。
func TestSetupInstallInstalledKeepChecksSCFPackageLast(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	h.snapshot.Manifest.SCFPlan.Enabled = true

	out, err := h.run("install")
	require.NoError(t, err)
	keep := parsePreview(t, out)["options"].(map[string]any)["keep"].(map[string]any)
	steps := keep["steps"].([]any)
	last := steps[len(steps)-1].(map[string]any)
	require.Equal(t, installSCFPackage, last["kind"])
	require.Equal(t, scfPackageUploadCommand(h.snapshot.Manifest), last["command"])
	require.True(t, strings.HasPrefix(last["command"].(string), "moox-cli collector function upload --package-name moox-collector-plan --version "))

	h.calls = nil
	out, err = h.run("install", "--keep", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, `"scf_plan"`)
	progress := slices.DeleteFunc(strings.Split(strings.TrimSpace(h.stderr), "\n"), func(line string) bool { return !strings.HasPrefix(line, "[") })
	require.Len(t, progress, 9)
	require.Equal(t, "scf-package", h.calls[len(h.calls)-1], "代码包检查排在最后")
	require.Less(t, slices.Index(h.calls, "ready:control"), slices.Index(h.calls, "scf-package"), "新 Collector 就绪之后才换代码包")

	h.calls, h.scfPackageWarning = nil, "构建或上传代码包失败：boom"
	_, err = h.run("install", "--keep", "--yes")
	require.ErrorContains(t, err, "install_step_failed")
	require.ErrorContains(t, err, "scf_package_failed: 构建或上传代码包失败：boom")
	require.ErrorContains(t, err, "moox-cli collector function upload --package-name moox-collector-plan")
}

// 全部覆盖（--wipe）：校验摘要、先自动备份、清空全部主机与操作员身份、全新安装、Admin 就绪后导入密钥、全部就绪后且完整初始化前导入告警渠道。
func TestSetupInstallWipesBacksUpAndAutoRestores(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	// 全部覆盖本来就要重建登记：不读也不比对线上登记，换了配置或 Admin 起不来都不能挡住它。
	h.deps.readRegistry = func(context.Context, string, string, *setupSnapshot) (*setupclient.Registry, error) {
		t.Error("全部覆盖重装不该读线上登记")
		return nil, errors.New("admin down")
	}
	oldKey, _, err := identitybundle.EnsureSigningKeyFile(filepath.Join(h.operator, identitybundle.OperatorKeyFile))
	require.NoError(t, err)
	for _, name := range []string{identitybundle.OperatorPinFile, identitybundle.OperatorCAFile} {
		require.NoError(t, os.WriteFile(filepath.Join(h.operator, name), []byte("old\n"), 0o600))
	}
	_, err = h.run("install", "--space-id", "crypto", "--yes", "--wipe", "sha256:other")
	require.ErrorContains(t, err, "wipe_scope_changed")
	require.Empty(t, h.calls)

	out, err := h.run("install", "--space-id", "crypto")
	require.NoError(t, err)
	digest := parsePreview(t, out)["wipe"].(map[string]any)["digest"].(string)

	// 备份失败时停下不清任何主机。
	h.backupBeforeWipeErr = errors.New("admin down")
	_, err = h.run("install", "--space-id", "crypto", "--yes", "--wipe", digest)
	require.ErrorContains(t, err, "backup_failed")
	require.Equal(t, []string{"backup-before-wipe"}, h.calls, "备份失败后不得清空任何主机")
	h.backupBeforeWipeErr, h.calls = nil, nil

	// 正常 --wipe：自动备份 → 清空 → 全新安装 → 自动导入 → 写完成标记。
	out, err = h.run("install", "--space-id", "crypto", "--yes", "--wipe", digest)
	require.NoError(t, err)
	require.Contains(t, out, `"status":"installed"`)
	require.Contains(t, out, `"mode":"wipe"`)
	require.Contains(t, out, `"status":"imported"`)
	wiped := slices.DeleteFunc(slices.Clone(h.calls), func(call string) bool { return !strings.HasPrefix(call, "wipe:") })
	require.Len(t, wiped, 4)
	require.Less(t, slices.Index(h.calls, "backup-before-wipe"), slices.IndexFunc(h.calls, func(call string) bool { return strings.HasPrefix(call, "wipe:") }))
	require.Less(t, slices.IndexFunc(h.calls, func(call string) bool { return strings.HasPrefix(call, "wipe:") }), slices.Index(h.calls, "firewall"))
	require.Less(t, slices.Index(h.calls, "restore-secrets"), slices.Index(h.calls, "deploy:factor"))
	require.Less(t, slices.Index(h.calls, "restore-channels"), slices.Index(h.calls, "init"))
	require.Equal(t, []bool{true, true}, h.restoreOverwrite, "--wipe 重装覆盖导入")
	require.Contains(t, h.calls, "mark-complete")
	require.Contains(t, out, `"secrets_created":3`)
	require.Contains(t, out, `"channels_created":2`)

	// 清空前写出的备份就是导入的那份。
	meta, exists, err := setupbackup.ReadMetadata(h.backupPath())
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, 3, meta.Secrets.Count)
	require.Equal(t, 2, meta.NotificationChannels.Count)

	// 清空之后删掉旧操作员身份并生成新的 moox-cli 私钥。
	require.NoFileExists(t, filepath.Join(h.operator, identitybundle.OperatorPinFile))
	require.NoFileExists(t, filepath.Join(h.operator, identitybundle.OperatorCAFile))
	newKey, err := identitybundle.ReadOperatorKey(h.operator)
	require.NoError(t, err)
	require.NotEqual(t, identitybundle.PublicKey(oldKey), identitybundle.PublicKey(newKey))

	// 没装过时带 --wipe 与 --keep 都拒绝。
	h.calls = nil
	for i := range h.reports {
		h.reports[i].Installed, h.reports[i].InstallComplete, h.reports[i].Version = false, false, nil
		h.reports[i].Entries, h.reports[i].Units = nil, nil
	}
	_, err = h.run("install", "--space-id", "crypto", "--yes", "--wipe", digest)
	require.ErrorContains(t, err, "wipe_not_needed")
	_, err = h.run("install", "--space-id", "crypto", "--yes", "--keep")
	require.ErrorContains(t, err, "keep_not_needed")
}

// 本机备份只在控制机是装好的状态时才被覆盖：卸载 → 安装中途失败 → 再卸载时沿用第一次写好的备份、一个字节都不变；
// 带 --no-backup 时沿用本机已有备份；沿用前核对钥匙串指纹。
func TestSetupWipeOverwritesBackupOnlyWhenInstalled(t *testing.T) {
	t.Run("mid_install_failure_then_rewipe_preserves_good_backup", func(t *testing.T) {
		h := newInstallHarness(t)
		h.markInstalled()
		h.previewSecrets, h.previewChannels = 5, 2

		out, err := h.run("install", "--space-id", "crypto")
		require.NoError(t, err)
		digest := parsePreview(t, out)["wipe"].(map[string]any)["digest"].(string)

		// 第一次全部覆盖：控制机已装好，备份写下 5 把密钥、2 个渠道；清空后重装，导入密钥之后紧接着的一步失败。
		h.fail = "deploy:storage"
		_, err = h.run("install", "--space-id", "crypto", "--yes", "--wipe", digest)
		require.ErrorContains(t, err, "install_step_failed")
		require.Contains(t, h.calls, "restore-secrets")
		meta, exists, err := setupbackup.ReadMetadata(h.backupPath())
		require.NoError(t, err)
		require.True(t, exists)
		require.Equal(t, 5, meta.Secrets.Count)
		good := h.backupBytes()

		// 控制机装了一半（Admin 里只剩 1 把密钥），这时再全部覆盖：预检说明沿用原备份。
		h.fail, h.calls = "", nil
		h.markIncomplete()
		h.previewSecrets, h.previewChannels = 1, 0

		out, err = h.run("install", "--space-id", "crypto")
		require.NoError(t, err)
		preview := parsePreview(t, out)
		backupPreview := preview["backup"].(map[string]any)
		require.Equal(t, "reuse_existing", backupPreview["status"])
		require.EqualValues(t, 5, backupPreview["secret_count"], "预检显示沿用原来 5 把密钥的备份")
		digest2 := preview["wipe"].(map[string]any)["digest"].(string)

		out, err = h.run("install", "--space-id", "crypto", "--yes", "--wipe", digest2)
		require.NoError(t, err)
		require.NotContains(t, h.calls, "backup-before-wipe", "控制机没装好时绝不能重新导出覆盖")
		require.Contains(t, out, `"status":"reused_existing"`)
		require.Contains(t, out, `"secrets_created":5`)
		require.Contains(t, out, `"channels_created":2`)
		require.Equal(t, good, h.backupBytes(), "原备份一个字节都不变")
	})

	t.Run("no_backup_wipe_reuses_existing_manual_backup", func(t *testing.T) {
		h := newInstallHarness(t)
		h.markInstalled()
		manual := h.writeBackup(4, 1)

		// Admin 起不来时预览依然成功（给出 digest 和 unavailable 说明），再带 --no-backup 卸载。
		h.previewBackupErr = errors.New("admin unreachable")
		out, err := h.run("wipe")
		require.NoError(t, err)
		preview := parsePreview(t, out)
		require.Equal(t, "unavailable", preview["backup"].(map[string]any)["status"])
		digest := preview["plan"].(map[string]any)["digest"].(string)

		out, err = h.run("wipe", "--yes", "--expect", digest, "--no-backup")
		require.NoError(t, err)
		require.Contains(t, out, `"status":"wiped"`)
		require.Contains(t, out, `"status":"reused_existing"`)
		require.NotContains(t, h.calls, "backup-before-wipe")
		require.Equal(t, manual, h.backupBytes())

		// 随后全新安装导入这份已有备份。
		h.calls = nil
		out, err = h.run("install", "--space-id", "crypto", "--yes")
		require.NoError(t, err)
		require.Contains(t, out, `"secrets_created":4`)
		require.Contains(t, out, `"channels_created":1`)
	})

	t.Run("installed_wipe_reexports_and_overwrites", func(t *testing.T) {
		h := newInstallHarness(t)
		h.markInstalled()
		h.writeBackup(1, 0)
		h.previewSecrets, h.previewChannels = 7, 3

		// 控制机装好时，预览说明会重新导出并覆盖本机已有备份。
		out, err := h.run("wipe")
		require.NoError(t, err)
		preview := parsePreview(t, out)
		backupPreview := preview["backup"].(map[string]any)
		require.Equal(t, "will_backup", backupPreview["status"])
		require.EqualValues(t, 7, backupPreview["secret_count"])
		require.Contains(t, backupPreview["note"], "会覆盖本机已有的备份")
		digest := preview["plan"].(map[string]any)["digest"].(string)

		// 清空控制机失败：控制机仍是装好的状态，备份已换成新导出的那份。
		h.fail = "wipe:control"
		_, err = h.run("wipe", "--yes", "--expect", digest)
		require.ErrorContains(t, err, "boom wipe:control")
		meta, exists, err := setupbackup.ReadMetadata(h.backupPath())
		require.NoError(t, err)
		require.True(t, exists)
		require.Equal(t, 7, meta.Secrets.Count)
		require.Equal(t, 3, meta.NotificationChannels.Count)

		// 再卸载时控制机仍装好，照常重新导出。
		h.fail, h.calls = "", nil
		h.markInstalled()
		out, err = h.run("wipe")
		require.NoError(t, err)
		digest = parsePreview(t, out)["plan"].(map[string]any)["digest"].(string)
		out, err = h.run("wipe", "--yes", "--expect", digest)
		require.NoError(t, err)
		require.Contains(t, out, `"status":"backed_up"`)
		require.Equal(t, "backup-before-wipe", h.calls[0])
	})

	t.Run("reuse_existing_backup_checks_key_fingerprint_before_wipe", func(t *testing.T) {
		// 用另一把钥匙串主密钥生成一份备份文件。
		otherStore := &configcrypt.MemoryStore{}
		otherCreds, err := setupbackup.DeriveCredentials(otherStore, true)
		require.NoError(t, err)
		defer otherCreds.Clear()
		foreignRaw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"foreign"}`, 3, []setupbackup.Channel{
			{ChannelType: "feishu", WebhookURL: "https://open.feishu.cn/hook/foreign", Secret: "s"},
		}, otherCreds, time.Now())
		require.NoError(t, err)

		// 路径 1：控制机没装好时沿用本机备份，钥匙串指纹不符时预览提示且清空前报错不动主机。
		h1 := newInstallHarness(t)
		h1.markIncomplete()
		require.NoError(t, setupbackup.WriteAtomic(h1.backupPath(), foreignRaw))

		out, err := h1.run("wipe")
		require.NoError(t, err)
		preview := parsePreview(t, out)
		require.Equal(t, "key_mismatch", preview["backup"].(map[string]any)["status"])
		digest1 := preview["plan"].(map[string]any)["digest"].(string)

		_, err = h1.run("wipe", "--yes", "--expect", digest1)
		require.ErrorContains(t, err, "backup_key_mismatch")
		require.Empty(t, h1.calls, "指纹不符时不得清空任何主机")

		// 路径 2：已装好时带 --no-backup 沿用本机已有备份，钥匙串指纹不符时预览提示且清空前报错不动主机。
		h2 := newInstallHarness(t)
		h2.markInstalled()
		require.NoError(t, setupbackup.WriteAtomic(h2.backupPath(), foreignRaw))

		out, err = h2.run("wipe", "--no-backup")
		require.NoError(t, err)
		preview = parsePreview(t, out)
		require.Equal(t, "key_mismatch", preview["backup"].(map[string]any)["status"])
		digest2 := preview["plan"].(map[string]any)["digest"].(string)

		_, err = h2.run("wipe", "--yes", "--expect", digest2, "--no-backup")
		require.ErrorContains(t, err, "backup_key_mismatch")
		require.Empty(t, h2.calls, "带 --no-backup 沿用不匹配备份时不得清空任何主机")
	})

	t.Run("fresh_route_with_residual_data_allows_wipe", func(t *testing.T) {
		h := newInstallHarness(t)
		// 主机没有 version.json（route=fresh），但部署根留有没有格式文件的数据目录。
		h.report("control").Entries = []string{"data"}
		h.report("control").DataFormats = map[string]deployscan.ComponentDataFormat{
			"admin": {HasData: true, FormatText: ""},
		}

		// 预检应输出 data_format 与 wipe 摘要。
		out, err := h.run("install", "--space-id", "crypto")
		require.NoError(t, err)
		preview := parsePreview(t, out)
		require.Equal(t, deployscan.RouteFresh, preview["route"])
		require.Contains(t, preview, "data_format")
		require.Contains(t, preview, "wipe")
		digest := preview["wipe"].(map[string]any)["digest"].(string)
		require.NotEmpty(t, digest)

		// 直接新装会因格式未知被拒并提示 --wipe。
		_, err = h.run("install", "--space-id", "crypto", "--yes")
		require.ErrorContains(t, err, "data_format_incompatible")
		require.Empty(t, h.calls)

		// 带 --wipe <digest> --no-backup --yes 不再报 wipe_not_needed，可正常清残留并全新安装。
		out, err = h.run("install", "--space-id", "crypto", "--wipe", digest, "--no-backup", "--yes")
		require.NoError(t, err)
		require.Contains(t, out, `"status":"installed"`)
		require.Contains(t, out, `"mode":"wipe"`)
		require.Contains(t, h.calls, "wipe:control")
		require.Contains(t, h.calls, "mark-complete")
	})
}

func TestSetupInstallStopsBeforeAnythingWhenLingerIsOff(t *testing.T) {
	h := newInstallHarness(t)
	h.report("trading").Linger = false
	out, err := h.run("install", "--space-id", "crypto")
	require.NoError(t, err)
	manual := parsePreview(t, out)["manual_steps"].([]any)
	require.Len(t, manual, 1)
	require.Contains(t, manual[0], "sudo loginctl enable-linger ubuntu")
	_, err = h.run("install", "--space-id", "crypto", "--yes")
	require.ErrorContains(t, err, "manual_steps_required")
	require.Empty(t, h.calls)
}

func TestSetupInstallFailsWhenComponentsNeverBecomeReady(t *testing.T) {
	h := newInstallHarness(t)
	h.deps.waitReady = func(_ context.Context, host topology.Host, _ []string, _ time.Duration) (map[string]string, error) {
		if host.Name == "trading" {
			return map[string]string{"trade": "readyz 503"}, nil
		}
		return nil, nil
	}
	_, err := h.run("install", "--space-id", "crypto", "--yes")
	require.ErrorContains(t, err, "trading/trade（readyz 503）")
	require.Contains(t, h.calls, "restore-secrets", "密钥导入在控制机 Admin 起来后即执行，早于部署其余主机与等就绪")
	require.NotContains(t, h.calls, "restore-channels", "组件未就绪时不得导入告警渠道")
	require.NotContains(t, h.calls, "init")
}

func TestSetupWipePreviewsBackupAndClearsEveryHostAndOperatorIdentity(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	h.report("factor").ArchiveKB = 2048
	operatorFiles := []string{identitybundle.OperatorKeyFile, identitybundle.OperatorPinFile, identitybundle.OperatorCAFile}
	for _, name := range append(operatorFiles, "unrelated.txt") {
		require.NoError(t, os.WriteFile(filepath.Join(h.operator, name), []byte("keep\n"), 0o600))
	}

	out, err := h.run("wipe")
	require.NoError(t, err)
	preview := parsePreview(t, out)
	plan := preview["plan"].(map[string]any)
	require.Equal(t, deployscan.Notice, plan["notice"])
	backupPreview := preview["backup"].(map[string]any)
	require.Equal(t, "will_backup", backupPreview["status"])
	require.EqualValues(t, 3, backupPreview["secret_count"])
	require.EqualValues(t, 2, backupPreview["channel_count"])
	hosts := plan["hosts"].([]any)
	require.Len(t, hosts, 4)
	at := slices.IndexFunc(hosts, func(host any) bool { return host.(map[string]any)["host"] == "factor" })
	require.GreaterOrEqual(t, at, 0)
	factor := hosts[at].(map[string]any)
	require.EqualValues(t, 2048, factor["archive_kb"], "预览里单独列出归档目录的大小")
	require.Empty(t, h.calls, "预览不清空")
	require.Contains(t, preview["note"], "主机 trading 上有 Trade：清空会删除 Trade 库")
	require.Contains(t, preview["left_behind"], "云上的采集计划函数（命名空间 moox-<空间>-plan 里的函数；要删加 --clean-functions）", "预览列出卸载不会动的东西")
	require.Contains(t, preview["left_behind"], "COS 桶里的云函数代码包（带 --clean-functions 也不删）")
	require.FileExists(t, filepath.Join(h.operator, identitybundle.OperatorKeyFile))

	_, err = h.run("wipe", "--yes")
	require.ErrorContains(t, err, "--expect")
	_, err = h.run("wipe", "--yes", "--expect", "sha256:other")
	require.ErrorContains(t, err, "wipe_scope_changed")
	require.Empty(t, h.calls)

	// 备份失败时停下不清任何主机。
	h.backupBeforeWipeErr = errors.New("gateway refused")
	_, err = h.run("wipe", "--yes", "--expect", plan["digest"].(string))
	require.ErrorContains(t, err, "backup_failed")
	require.Equal(t, []string{"backup-before-wipe"}, h.calls)
	h.backupBeforeWipeErr, h.calls = nil, nil

	out, err = h.run("wipe", "--yes", "--expect", plan["digest"].(string))
	require.NoError(t, err)
	require.Contains(t, out, `"status":"wiped"`)
	require.Contains(t, out, `"status":"backed_up"`)
	require.Equal(t, "backup-before-wipe", h.calls[0], "清空前必须先备份")
	require.ElementsMatch(t, []string{"backup-before-wipe", "wipe:control", "wipe:storage", "wipe:trading", "wipe:factor"}, h.calls)
	for _, name := range operatorFiles {
		require.NoFileExists(t, filepath.Join(h.operator, name))
	}
	require.FileExists(t, filepath.Join(h.operator, "unrelated.txt"), "只删操作员身份")
	meta, exists, err := setupbackup.ReadMetadata(h.backupPath())
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, 3, meta.Secrets.Count, "卸载前写出了备份")
}

// 一台清空失败时报错并保留操作员身份；控制机已清空，重跑接着清时沿用已写好的备份、不重新导出。
func TestSetupWipeReportsFailedHostAndKeepsOperatorIdentity(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	require.NoError(t, os.WriteFile(filepath.Join(h.operator, identitybundle.OperatorKeyFile), []byte("keep\n"), 0o600))
	out, err := h.run("wipe")
	require.NoError(t, err)
	digest := parsePreview(t, out)["plan"].(map[string]any)["digest"].(string)
	h.fail = "wipe:storage"
	_, err = h.run("wipe", "--yes", "--expect", digest)
	require.ErrorContains(t, err, "boom wipe:storage")
	require.FileExists(t, filepath.Join(h.operator, identitybundle.OperatorKeyFile))
	written := h.backupBytes()

	h.fail, h.calls = "", nil
	out, err = h.run("wipe")
	require.NoError(t, err)
	digest = parsePreview(t, out)["plan"].(map[string]any)["digest"].(string)
	out, err = h.run("wipe", "--yes", "--expect", digest)
	require.NoError(t, err)
	require.Contains(t, out, `"status":"reused_existing"`)
	require.Equal(t, []string{"wipe:storage"}, h.calls, "只接着清剩下的主机，不重新导出")
	require.Equal(t, written, h.backupBytes())
}

func TestSetupDeployPassesHostComponentsAndSources(t *testing.T) {
	h := newInstallHarness(t)
	var got deploy.Options
	h.deps.deployHost = func(_ context.Context, options deploy.Options) (deploy.Result, error) {
		got = options
		return deploy.Result{Host: options.HostID, Components: []deploy.ComponentResult{{ID: "monitor", Action: "restarted", Ready: true}}}, nil
	}
	binaries := t.TempDir()
	out, err := h.run("deploy", "--host", "control", "--component", "monitor,collector", "--binary-dir", binaries)
	require.NoError(t, err)
	require.Contains(t, out, `"action":"restarted"`)
	require.Equal(t, "control", got.HostID)
	require.Equal(t, []string{"monitor", "collector"}, got.Components)
	require.Equal(t, binaries, got.BinaryDirectory)
	require.Equal(t, h.operator, got.OperatorDirectory)
	require.NotNil(t, got.SyncTopology)
	require.NotNil(t, got.Dial)
	require.Nil(t, got.Bundle, "源码目录里没有产物包清单")

	// 部署失败时已有的结果照样输出，退出码非 0。
	h.deps.deployHost = func(_ context.Context, options deploy.Options) (deploy.Result, error) {
		return deploy.Result{Host: options.HostID, Components: []deploy.ComponentResult{{ID: "monitor", Action: "started", Detail: "readyz 503"}}}, errors.New("not_ready: monitor")
	}
	out, err = h.run("deploy", "--host", "control")
	require.ErrorContains(t, err, "not_ready")
	require.Contains(t, out, "readyz 503")
}

func TestSetupOperateCommandsPreviewAndValidateComponent(t *testing.T) {
	h := newInstallHarness(t)
	var operations []string
	h.deps.operate = func(_ context.Context, host topology.Host, component, operation string) (string, error) {
		operations = append(operations, host.Name+"/"+component+"/"+operation)
		return "active", nil
	}
	for _, command := range []string{"restart", "stop", "start-component"} {
		before := len(operations)
		out, err := h.run(command, "--host", "factor", "--component", "archive-worker")
		require.NoError(t, err)
		require.Equal(t, "moox-archive-worker.service", parsePreview(t, out)["unit"])
		require.Len(t, operations, before, "没有 --yes 只预览")
		_, err = h.run(command, "--host", "factor", "--component", "archive-worker", "--yes")
		require.NoError(t, err)
	}
	require.Equal(t, []string{"factor/archive-worker/restart", "factor/archive-worker/stop", "factor/archive-worker/start"}, operations)
	_, err := h.run("restart", "--host", "storage", "--component", "monitor", "--yes")
	require.ErrorContains(t, err, "主机 storage 上没有组件 monitor")
	_, err = h.run("restart", "--host", "nowhere", "--component", "monitor", "--yes")
	require.ErrorContains(t, err, "没有主机 nowhere")
}

func TestSetupLogsReadsOneComponentOrWholeHost(t *testing.T) {
	h := newInstallHarness(t)
	var got []string
	var gotJournal bool
	h.deps.readLogs = func(_ context.Context, host topology.Host, root string, components []string, pattern string, lines int, journal bool) ([]deploy.LogSection, error) {
		require.Equal(t, "/data/moox", root)
		got, gotJournal = components, journal
		return []deploy.LogSection{{Component: components[0], Source: "/data/moox/logs/" + components[0] + "/trpc.log", Text: "line\n"}}, nil
	}
	out, err := h.run("logs", "--host", "storage", "--component", "eventbus", "--journal")
	require.NoError(t, err)
	require.Equal(t, []string{"eventbus"}, got)
	require.True(t, gotJournal)
	require.Contains(t, out, "trpc.log")
	_, err = h.run("logs", "--host", "storage")
	require.NoError(t, err)
	require.Contains(t, got, "host-gateway")
	require.Contains(t, got, "storage-view")
	_, err = h.run("logs", "--host", "storage", "--component", "trade")
	require.ErrorContains(t, err, "主机 storage 上没有组件 trade")
}

// 一次安装里的种子、云函数代码包都取自 --source-dir，不看运行命令时的当前目录；预检给出的启动命令不带 setup start-space 没有的 --yes。
func TestSetupInstallUsesOneSourceDirectory(t *testing.T) {
	h := newInstallHarness(t)
	_, err := h.run("install", "--space-id", "crypto", "--yes")
	require.NoError(t, err)
	root, err := filepath.Abs(h.source)
	require.NoError(t, err)
	require.Equal(t, []string{root}, h.initSources)
	// 每次读种子都取自 --source-dir；读几次不重要（--space-id 的存在性校验也要读一次）。
	require.NotEmpty(t, h.seedDirs)
	for _, dir := range h.seedDirs {
		require.Equal(t, filepath.Join(root, "config", "setup"), dir)
	}

	for _, step := range setupInstallSteps(h.snapshot.Manifest, "crypto") {
		if step.Kind == installStart {
			require.Equal(t, "moox-cli setup start-space --space-id crypto", step.Command)
		}
	}
}

// setup init 的 --source-dir 传到完整初始化；写了 --config-dir 时种子按它读。
func TestSetupInitPassesSourceDirectory(t *testing.T) {
	h := newInstallHarness(t)
	source := t.TempDir()
	_, err := h.run("init", "--source-dir", source)
	require.NoError(t, err)
	require.Equal(t, []string{source}, h.initSources)
	require.Equal(t, []string{filepath.Join(source, "config", "setup")}, h.seedDirs)

	_, err = h.run("init", "--source-dir", source, "--config-dir", "seeds")
	require.NoError(t, err)
	require.Equal(t, "seeds", h.seedDirs[len(h.seedDirs)-1])
}

// 统一等就绪按 moox.toml 的声明排除组件：[deployments_disabled] 里的不等，停用的主机整台不等；其余的（含崩溃后正在自动重启的）都要等。
func TestSetupInstallWaitsForEveryComponentThatIsNotDisabled(t *testing.T) {
	h := newInstallHarness(t)
	h.snapshot.Manifest.DeploymentsDisabled = map[string][]string{"trading": {"collector-stream"}}
	factor := h.snapshot.Manifest.HostCatalog["factor"]
	disabled := false
	factor.Enabled = &disabled
	h.snapshot.Manifest.HostCatalog["factor"] = factor
	waited := map[string][]string{}
	h.deps.waitReady = func(_ context.Context, host topology.Host, components []string, _ time.Duration) (map[string]string, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		waited[host.Name] = components
		return nil, nil
	}
	require.NoError(t, waitSetupAllReady(context.Background(), h.deps, h.snapshot))
	require.Contains(t, waited["trading"], "trade")
	require.Contains(t, waited["trading"], "egress-proxy")
	require.NotContains(t, waited["trading"], "collector-stream", "声明停用的组件不等")
	require.NotContains(t, waited, "factor", "停用的主机整台不等")
}

// 停用的主机上仍留着 host-gateway 等部署：清空照样清它；保留更新的预检与执行跳过它（即使停用主机连不上）。
func TestSetupWipeIncludesDisabledHostButKeepUpdateSkipsIt(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	disabled := false
	factor := h.snapshot.Manifest.HostCatalog["factor"]
	factor.Enabled = &disabled
	h.snapshot.Manifest.HostCatalog["factor"] = factor
	require.False(t, h.snapshot.Manifest.HostByID("factor").Enabled)

	// 停用主机连不上时：setup install 预览仍成功，keep 可用、wipe 标为不可用；--keep --yes 照常执行。
	origScan := h.deps.scanDeployment
	h.deps.scanDeployment = func(ctx context.Context, snapshot *setupSnapshot, options deployscan.Options) ([]deployscan.HostReport, error) {
		if options.Wipe {
			return nil, errors.New("ssh unreachable factor")
		}
		return origScan(ctx, snapshot, options)
	}
	out, err := h.run("install")
	require.NoError(t, err)
	opts := parsePreview(t, out)["options"].(map[string]any)
	keepOpt := opts["keep"].(map[string]any)
	wipeOpt := opts["wipe"].(map[string]any)
	require.Equal(t, true, keepOpt["available"])
	require.Equal(t, false, wipeOpt["available"])
	for _, host := range keepOpt["hosts"].([]any) {
		require.NotEqual(t, "factor", host.(map[string]any)["host"], "保留更新的预检不检测停用的主机")
	}
	out, err = h.run("install", "--keep", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, `"status":"updated"`)

	// 停用主机恢复可达时，setup wipe 照常包含并清空它。
	h.deps.scanDeployment = origScan
	h.calls = nil
	out, err = h.run("wipe")
	require.NoError(t, err)
	plan := parsePreview(t, out)["plan"].(map[string]any)
	require.True(t, slices.ContainsFunc(plan["hosts"].([]any), func(host any) bool { return host.(map[string]any)["host"] == "factor" }), "清空范围包含停用的主机")
	_, err = h.run("wipe", "--yes", "--expect", plan["digest"].(string))
	require.NoError(t, err)
	require.Contains(t, h.calls, "wipe:factor")
}

// 2E-6：安装末尾先自检再验收；自检失败时不得进入 setup verify，也不得写完成标记；
// 仅 Monitor 侧上报延迟时自检在时限内轮询等待，本机探测失败则立即返回。
func TestSetupInstallDoctorStepOrderAndPolling(t *testing.T) {
	h := newInstallHarness(t)
	h.fail = "doctor"
	_, err := h.run("install", "--space-id", "crypto", "--yes")
	require.ErrorContains(t, err, "install_step_failed")
	require.ErrorContains(t, err, "moox-cli doctor bootstrap --node control")
	require.ErrorContains(t, err, "moox-cli doctor bootstrap --node factor")
	require.Contains(t, h.calls, "doctor")
	require.NotContains(t, h.calls, "verify", "自检失败后不得继续跑按空间验收")
	require.NotContains(t, h.calls, "mark-complete", "自检失败后不得写完成标记")

	// 仅 monitor.* 未通过时，等待 Monitor 首轮上报就位后通过。
	attempts := 0
	err = runSetupDoctorHost(t.Context(), "control", 200*time.Millisecond, 10*time.Millisecond, func(context.Context) (doctorcli.Report, error) {
		attempts++
		if attempts < 2 {
			return doctorcli.Report{
				Conclusion: doctorcli.ConclusionUnhealthy,
				Checks: []doctorcli.CheckResult{
					{ID: "service.health:monitor@control", Status: doctorcli.StatusPass},
					{ID: "monitor.component:monitor@control", Status: doctorcli.StatusFail, Summary: "尚未收到监控上报"},
				},
			}, nil
		}
		return doctorcli.Report{
			Conclusion: doctorcli.ConclusionHealthy,
			Checks: []doctorcli.CheckResult{
				{ID: "service.health:monitor@control", Status: doctorcli.StatusPass},
				{ID: "monitor.component:monitor@control", Status: doctorcli.StatusPass},
			},
		}, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)

	// 本机事实探测失败立即返回，不空等轮询。
	localAttempts := 0
	err = runSetupDoctorHost(t.Context(), "control", time.Second, 10*time.Millisecond, func(context.Context) (doctorcli.Report, error) {
		localAttempts++
		return doctorcli.Report{
			Conclusion: doctorcli.ConclusionUnhealthy,
			Checks: []doctorcli.CheckResult{
				{ID: "service.health:monitor@control", Status: doctorcli.StatusFail, Summary: "本机 /readyz 未就绪"},
			},
		}, nil
	})
	require.ErrorContains(t, err, "service.health:monitor@control")
	require.Equal(t, 1, localAttempts)
}

// 预检阶段对全部主机与组件试渲染一次（含 overrides 应用）：配置旧键在清空主机或触碰任何主机之前直接报错。
func TestSetupInstallPreflightRenderRejectsObsoleteOverridesBeforeWipe(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	h.source = filepath.Join("..", "..", "..", "..")
	h.deps.preflightRender = defaultSetupPreflightRender
	h.snapshot.Manifest.Overrides = map[string]map[string]map[string]any{
		"monitor": {
			"app.yaml": {
				"metrics.dataset_health_policy_path": "/tmp/policy.yaml",
			},
		},
	}

	// 1. 预览阶段即拒绝。
	_, err := h.run("install", "--space-id", "crypto")
	require.ErrorContains(t, err, "config_invalid")
	require.ErrorContains(t, err, "metrics.dataset_health_policy_path")
	require.Empty(t, h.calls)

	// 2. 直接执行 --wipe --yes 也在备份与清空之前拒绝，不触碰任何主机。
	_, err = h.run("install", "--space-id", "crypto", "--yes", "--wipe", "sha256:dummy")
	require.ErrorContains(t, err, "config_invalid")
	require.Empty(t, h.calls)
}

// 密钥导入成功后、部署因子机失败：没装完时 --keep 续装走完整安装流程，幂等重导密钥，全部就绪后再导入告警渠道；备份文件始终不变。
func TestSetupInstallSplitRestoreResumesIdempotentlyAfterFactorFailure(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()
	h.previewSecrets, h.previewChannels = 4, 2

	out, err := h.run("install", "--space-id", "crypto")
	require.NoError(t, err)
	digest := parsePreview(t, out)["wipe"].(map[string]any)["digest"].(string)

	h.fail = "deploy:factor"
	_, err = h.run("install", "--space-id", "crypto", "--yes", "--wipe", digest)
	require.ErrorContains(t, err, "install_step_failed")
	require.Contains(t, h.calls, "restore-secrets", "部署因子机之前已导入密钥")
	require.NotContains(t, h.calls, "restore-channels")
	require.Equal(t, []bool{true}, h.restoreOverwrite, "--wipe 重装覆盖导入")
	written := h.backupBytes()

	h.fail, h.calls, h.restoreOverwrite = "", nil, nil
	h.markIncomplete()
	out, err = h.run("install", "--space-id", "crypto", "--keep", "--yes")
	require.NoError(t, err)
	require.Contains(t, h.calls, "restore-secrets")
	require.Contains(t, h.calls, "restore-channels")
	require.Equal(t, []bool{false, false}, h.restoreOverwrite, "续装只补缺，不覆盖用户在管理台改过的密钥与渠道")
	require.Less(t, slices.Index(h.calls, "restore-secrets"), slices.Index(h.calls, "deploy:factor"))
	require.Contains(t, out, `"secrets_created":4`)
	require.Contains(t, out, `"channels_created":2`)
	require.Equal(t, written, h.backupBytes())
}

// --space-id 在动任何主机之前核对：拼错的空间名连 --wipe 的备份与清空都不会发生。
func TestSetupInstallRejectsAnUnknownSpaceBeforeTouchingHosts(t *testing.T) {
	h := newInstallHarness(t)
	h.markInstalled()

	out, err := h.run("install", "--space-id", "crypto")
	require.NoError(t, err)
	digest := parsePreview(t, out)["wipe"].(map[string]any)["digest"].(string)
	h.calls = nil

	for _, args := range [][]string{
		{"install", "--space-id", "stock_hk"},
		{"install", "--space-id", "stock_hk", "--yes", "--wipe", digest},
	} {
		_, err := h.run(args...)
		require.ErrorContains(t, err, "unknown_space", args)
		require.ErrorContains(t, err, "crypto、stockcn", "报错里列出可选的空间")
		require.Empty(t, h.calls, "拒绝时不得动任何主机：%v", args)
	}

	// 种子里有的空间照常放行，并把推断出的采集去处写进预检。
	out, err = h.run("install", "--space-id", "stockcn")
	require.NoError(t, err)
	require.Contains(t, out, `"space_route"`)

	// 已装好时的 --keep 不启动空间，不核对 --space-id。
	_, err = h.run("install", "--space-id", "stock_hk", "--yes", "--keep")
	require.NoError(t, err)

	// 没装完时的 --keep 要续装到启动空间那一步，所以照样核对。
	resume := newInstallHarness(t)
	resume.markIncomplete()
	_, err = resume.run("install", "--space-id", "stock_hk", "--yes", "--keep")
	require.ErrorContains(t, err, "unknown_space")
	require.Empty(t, resume.calls, "拒绝时不得动任何主机")

	// 全新安装同样在动主机之前拒。
	fresh := newInstallHarness(t)
	_, err = fresh.run("install", "--space-id", "stock_hk", "--yes")
	require.ErrorContains(t, err, "unknown_space")
	require.Empty(t, fresh.calls, "拒绝时不得动任何主机")
}

// 启动空间那一步的提示要进 setup install 的最终输出：它在第 10 步，后面还有自检与验收两步，
// 只打标准错误的话会被淹掉，Agent 读 JSON 也看不到。
func TestSetupInstallSurfacesStartNotes(t *testing.T) {
	h := newInstallHarness(t)
	h.deps.openStart = func(context.Context, string, *setupSnapshot) (setupStartClient, func(), error) {
		client := startClient()
		client.tasks = []*collectorpb.CollectionTask{{TaskId: "a"}}
		return &seedingStartClient{fakeStartClient: client, running: 2}, func() {}, nil
	}

	out, err := h.run("install", "--space-id", "crypto", "--yes")
	require.NoError(t, err)
	require.Contains(t, out, `"start_notes"`)
	require.Contains(t, out, "历史正在自动补")
}

// --space-id 可以用逗号写多个空间：逐个启动、逐个验收，完成标记与输出记下全部空间；拼错任何一个都在动主机前拒掉。
func TestSetupInstallStartsAndVerifiesSeveralSpaces(t *testing.T) {
	h := newInstallHarness(t)
	started := &spaceRecordingStartClient{fakeStartClient: startClient()}
	started.tasks = []*collectorpb.CollectionTask{{TaskId: "a"}}
	h.deps.openStart = func(context.Context, string, *setupSnapshot) (setupStartClient, func(), error) {
		return started, func() {}, nil
	}
	var verified []string
	h.deps.verifySpace = func(_ context.Context, _ string, _ *setupSnapshot, spaceID string) error {
		verified = append(verified, spaceID)
		return nil
	}
	out, err := h.run("install", "--space-id", " crypto, stockcn ,crypto", "--yes")
	require.NoError(t, err)
	require.Equal(t, []string{"crypto", "stockcn"}, verified)
	require.Equal(t, []string{"crypto", "stockcn"}, started.spaces)
	require.Contains(t, out, `"space_ids":["crypto","stockcn"]`)
	require.Contains(t, h.stderr, "moox-cli setup start-space --space-id crypto && moox-cli setup start-space --space-id stockcn")
	require.Contains(t, h.stderr, "moox-cli setup verify --space-id crypto && moox-cli setup verify --space-id stockcn")

	fresh := newInstallHarness(t)
	_, err = fresh.run("install", "--space-id", "crypto,stock_hk", "--yes")
	require.ErrorContains(t, err, `"stock_hk"`)
	require.Empty(t, fresh.calls, "拒绝时不得动任何主机")
}

// spaceRecordingStartClient 记下启动空间时按顺序读任务的空间；假客户端只模拟一个空间，换空间时清掉上一个空间触发过的计数。
type spaceRecordingStartClient struct {
	*fakeStartClient
	spaces []string
}

func (c *spaceRecordingStartClient) Tasks(ctx context.Context, spaceID string) ([]*collectorpb.CollectionTask, error) {
	if !slices.Contains(c.spaces, spaceID) {
		c.spaces = append(c.spaces, spaceID)
		c.triggers = 0
	}
	return c.fakeStartClient.Tasks(ctx, spaceID)
}

// 已装过 collector 的主机在切换 express_mode 导致美股路由源翻转（新浪美股 <-> CNBC）时，
// 预检与 --keep 保留更新必须给出明确的 source_id 锁冲突风险提示。
func TestStockUSRouteSwitchWarning(t *testing.T) {
	standard := fourHostSnapshot(t).Manifest
	require.False(t, standard.IsExpress())

	// 1. 路由未变（标准拓扑 + 目标机无极速体验覆盖文件）：无警告。
	require.Empty(t, stockUSRouteSwitchWarning(standard, deployscan.HostReport{
		Host: "control", Installed: true, ExpressStockUSRoute: false,
	}))

	// 2. 目标机原先装的是极速体验（新浪美股），现改成标准拓扑（CNBC）执行保留更新：提示从新浪美股切换为 CNBC。
	warnToCNBC := stockUSRouteSwitchWarning(standard, deployscan.HostReport{
		Host: "control", Installed: true, ExpressStockUSRoute: true,
	})
	require.Contains(t, warnToCNBC, "从 新浪美股（stockus_sina_http） 切换为 CNBC（stockus_cnbc_http）")
	require.Contains(t, warnToCNBC, "source_id")

	// 3. 非 collector 所在主机或未装过的新主机不报。
	require.Empty(t, stockUSRouteSwitchWarning(standard, deployscan.HostReport{
		Host: "storage", Installed: true, ExpressStockUSRoute: true,
	}))
	require.Empty(t, stockUSRouteSwitchWarning(standard, deployscan.HostReport{
		Host: "control", Installed: false, ExpressStockUSRoute: true,
	}))

	// 4. 目标机原先是标准 CNBC，现打开 express_mode = true：提示从 CNBC 切换为新浪美股。
	expressCfg := *standard
	expressCfg.ExpressMode = true
	expressCfg.SCFPlan.Enabled = false
	warnToSina := stockUSRouteSwitchWarning(&expressCfg, deployscan.HostReport{
		Host: "control", Installed: true, ExpressStockUSRoute: false,
	})
	require.Contains(t, warnToSina, "从 CNBC（stockus_cnbc_http） 切换为 新浪美股（stockus_sina_http）")

	// 5. setup deploy 仅部署 collector 时也必须触发路由翻转警告并提醒同步部署 collector-stream。
	expressSnap := &setupSnapshot{Manifest: &expressCfg}
	deps := setupDeps{
		scanDeployment: func(context.Context, *setupSnapshot, deployscan.Options) ([]deployscan.HostReport, error) {
			return []deployscan.HostReport{{Host: "control", Installed: true, ExpressStockUSRoute: false}}, nil
		},
	}
	partialWarn := checkSetupDeployStockUSRouteSwitch(context.Background(), deps, expressSnap, "control", []string{"collector"})
	require.Contains(t, partialWarn, "从 CNBC（stockus_cnbc_http） 切换为 新浪美股（stockus_sina_http）")
	require.Contains(t, partialWarn, "collector-stream")
	// 仅部署无关组件（如 monitor）时不误报。
	require.Empty(t, checkSetupDeployStockUSRouteSwitch(context.Background(), deps, expressSnap, "control", []string{"monitor"}))

	// 6. 跨主机部署 collector-stream（如 trading 主机）时也能检测美股路由翻转，且探测失败时明确输出“未能检测”。
	streamHost := expressCfg.ComponentHost("collector-stream")
	if streamHost != "" && streamHost != "control" {
		streamDeps := setupDeps{
			scanDeployment: func(context.Context, *setupSnapshot, deployscan.Options) ([]deployscan.HostReport, error) {
				return []deployscan.HostReport{{Host: streamHost, Installed: true, ExpressStockUSRoute: false}}, nil
			},
		}
		streamWarn := checkSetupDeployStockUSRouteSwitch(context.Background(), streamDeps, expressSnap, streamHost, []string{"collector-stream"})
		require.Contains(t, streamWarn, "从 CNBC（stockus_cnbc_http） 切换为 新浪美股（stockus_sina_http）")
	}
	errDeps := setupDeps{
		scanDeployment: func(context.Context, *setupSnapshot, deployscan.Options) ([]deployscan.HostReport, error) {
			return nil, fmt.Errorf("ssh timeout")
		},
	}
	failWarn := checkSetupDeployStockUSRouteSwitch(context.Background(), errDeps, expressSnap, "control", []string{"collector"})
	require.Contains(t, failWarn, "未能检测")
	require.Contains(t, failWarn, "ssh timeout")
}
