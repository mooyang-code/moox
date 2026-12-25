package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/commonpb"

	setupclient "github.com/mooyang-code/moox/modules/cli/internal/setup/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSetupInitStorage struct {
	missing []string
	stages  []string
	record  func(string)
}

type fakeSetupInitFactor struct {
	plan setupFactorPlan
}

func (f *fakeSetupInitFactor) Apply(_ context.Context, plan setupFactorPlan) (setupFactorSummary, error) {
	f.plan = plan
	return setupFactorSummary{Definitions: len(plan.Definitions), Tasks: len(plan.Tasks), Members: plan.memberCount(), DefinitionsCreated: len(plan.Definitions), MembersCreated: plan.memberCount()}, nil
}

func (f *fakeSetupInitFactor) Close() error { return nil }

func (f *fakeSetupInitStorage) recordStage(stage string) {
	f.stages = append(f.stages, stage)
	if f.record != nil {
		f.record(stage)
	}
}

func (f *fakeSetupInitStorage) Apply(_ context.Context, calls []metadataImportCall) (metadataImportSummary, error) {
	f.recordStage("storage-apply")
	return metadataImportSummary{Status: "ok", Planned: len(calls), Applied: len(calls)}, nil
}

func (f *fakeSetupInitStorage) Verify(_ context.Context, calls []metadataImportCall) (metadataImportSummary, error) {
	f.recordStage("verify")
	return metadataImportSummary{Status: "ok", Planned: len(calls), Unchanged: len(calls)}, nil
}

func (f *fakeSetupInitStorage) Missing(context.Context, []metadataImportCall) ([]string, error) {
	return f.missing, nil
}

func (f *fakeSetupInitStorage) Close() error { return nil }

// noBuiltinTasksToSeed 表示内置采集任务已经齐了：不补写，也就不重启 Collector。
func noBuiltinTasksToSeed(context.Context, *setupSnapshot, bool) (setupBuiltinTasks, error) {
	return setupBuiltinTasks{TasksUnchanged: 6}, nil
}

func TestSetupInitRequiresStorageHost(t *testing.T) {
	cmd := newSetupCommand(setupDeps{})
	cmd.SetArgs([]string{"init"})
	require.Error(t, cmd.Execute())
}

func TestLoadSetupInitBundleUsesDefaultMetadata(t *testing.T) {
	bundle, err := loadSetupInitBundle(defaultSetupBundlePath())
	require.NoError(t, err)
	assert.Equal(t, []string{"crypto", "stockcn", "stockhk", "stockus"}, bundle.SpaceIDs)
	require.NotEmpty(t, bundle.Calls)
	// 种子不建数据集：行情数据集由采集任务派生，因子结果由因子任务派生，主机快照改存 Monitor。
	resources := map[string]int{}
	for _, call := range bundle.Calls {
		resources[call.Resource]++
	}
	require.Zero(t, resources["datasets"])
	require.Zero(t, resources["dataset_columns"])
}

func TestSetupInitRunsStagesInOrder(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	stages := []string{}
	storage := &fakeSetupInitStorage{record: func(stage string) {
		stages = append(stages, stage)
	}}
	deps := setupDeps{
		loadInitBundle: func(string) (setupInitBundle, error) {
			stages = append(stages, "load-bundle")
			return setupInitBundle{
				SpaceIDs: []string{"crypto"},
				Calls:    make([]metadataImportCall, 3),
			}, nil
		},
		load: func(string) (*setupSnapshot, error) {
			stages = append(stages, "load-config")
			return snapshot, nil
		},
		ensureFirewall: func(context.Context, *setupSnapshot) (setupFirewallSummary, error) {
			stages = append(stages, "firewall")
			return setupFirewallSummary{Status: "ready", Targets: 3}, nil
		},
		applySecrets: func(context.Context, *setupSnapshot) (setupclient.ApplyResult, error) {
			stages = append(stages, "admin-apply")
			return setupclient.ApplyResult{Action: "created", SecretID: "tencent-default"}, nil
		},
		checkNotification: func(context.Context, *setupSnapshot) (*setupNotificationSummary, error) {
			stages = append(stages, "notification")
			return &setupNotificationSummary{Status: notificationConfigured, Existing: 1}, nil
		},
		seedTasks: func(_ context.Context, _ *setupSnapshot, check bool) (setupBuiltinTasks, error) {
			require.False(t, check)
			stages = append(stages, "seed-tasks")
			return setupBuiltinTasks{TasksCreated: 1, TasksUnchanged: 5, Tasks: []setupBuiltinTask{{SpaceID: "crypto", TaskID: "t1", TaskName: "新任务"}}}, nil
		},
		operate: func(_ context.Context, _ topology.Host, component, operation string) (string, error) {
			stages = append(stages, operation+"-"+component)
			return "active", nil
		},
		waitReady: func(_ context.Context, _ topology.Host, components []string, _ time.Duration) (map[string]string, error) {
			stages = append(stages, "ready-"+strings.Join(components, ","))
			return nil, nil
		},
		login: func(context.Context, *setupSnapshot) (setupclient.LoginResult, error) {
			stages = append(stages, "login")
			return setupclient.LoginResult{LoginAPI: "valid"}, nil
		},
		openInitStorage: func(context.Context, *setupSnapshot, string) (setupInitStorage, error) {
			return storage, nil
		},
	}
	var output bytes.Buffer
	cmd := newSetupCommand(deps)
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"init", "--file", "moox.toml", "--config-dir", "bundle", "--storage-host", "compute"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, []string{
		"load-bundle",
		"load-config",
		"firewall",
		"admin-apply",
		"notification",
		"login",
		"storage-apply",
		"verify",
		"seed-tasks",
		"restart-collector",
		"ready-collector",
	}, stages)
	var summary map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &summary))
	require.Equal(t, "pending", summary["browser_trust"].(map[string]any)["status"], "信任不在 setup init 里做")
	delete(summary, "browser_trust")
	console := summary["console"].(map[string]any)
	require.Equal(t, "https://203.0.113.8:9527", console["url"])
	require.Equal(t, "https://203.0.113.8:9527/#/settings/secrets", console["secrets_url"])
	require.Equal(t, "https://203.0.113.8:9527/#/ops/monitor", console["monitor_url"])
	delete(summary, "console")
	summaryJSON, err := json.Marshal(summary)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"status":"ready",
		"firewall":{"status":"ready","targets":3,"rules":0,"skipped":0,"already_open":0,"created":0},
		"business_spaces":1,
		"business_space_ids":["crypto"],
		"admin":{"action":"created","secret_id":"tencent-default"},
		"notification":{"status":"configured","existing":1},
		"login_api":"valid",
		"metadata":{"planned":3,"applied":3,"unchanged":0},
		"verification":{"planned":3,"unchanged":3},
		"collection_tasks":{"tasks_created":1,"tasks_unchanged":5,"tasks":[{"space_id":"crypto","task_id":"t1","task_name":"新任务"}]}
	}`, string(summaryJSON))
}

func TestSetupInitStopsAfterAdminFailure(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	stages := []string{}
	cmd := newSetupCommand(setupDeps{
		loadInitBundle: func(string) (setupInitBundle, error) {
			stages = append(stages, "load-bundle")
			return setupInitBundle{}, nil
		},
		load: func(string) (*setupSnapshot, error) {
			stages = append(stages, "load-config")
			return snapshot, nil
		},
		ensureFirewall: func(context.Context, *setupSnapshot) (setupFirewallSummary, error) {
			stages = append(stages, "firewall")
			return setupFirewallSummary{Status: "ready"}, nil
		},
		applySecrets: func(context.Context, *setupSnapshot) (setupclient.ApplyResult, error) {
			stages = append(stages, "admin-apply")
			return setupclient.ApplyResult{}, errors.New("setup_invalid")
		},
	})
	cmd.SetArgs([]string{"init", "--storage-host", "compute"})
	require.ErrorContains(t, cmd.Execute(), "setup_invalid")
	assert.Equal(t, []string{"load-bundle", "load-config", "firewall", "admin-apply"}, stages)
}

func TestSetupInitStopsOnPartialFirewall(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	adminApplied := false
	cmd := newSetupCommand(setupDeps{
		loadInitBundle: func(string) (setupInitBundle, error) { return setupInitBundle{}, nil },
		load:           func(string) (*setupSnapshot, error) { return snapshot, nil },
		ensureFirewall: func(context.Context, *setupSnapshot) (setupFirewallSummary, error) {
			return setupFirewallSummary{Status: "partial", Targets: 3, Skipped: 1}, nil
		},
		applySecrets: func(context.Context, *setupSnapshot) (setupclient.ApplyResult, error) {
			adminApplied = true
			return setupclient.ApplyResult{}, nil
		},
	})
	cmd.SetArgs([]string{"init", "--storage-host", "compute"})
	require.ErrorContains(t, cmd.Execute(), "firewall_incomplete")
	assert.False(t, adminApplied)
}

// 代码包构建或上传失败时 setup init 直接报错并给出单独重传的命令，不再往下登录、写元数据
// （全新安装的第 10 步也走这里：不拦的话后面要白等采集启动，crypto 空间甚至会假装装完）。
func TestSetupInitStopsWhenSCFPackageFails(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	loggedIn := false
	cmd := newSetupCommand(setupDeps{
		loadInitBundle: func(string) (setupInitBundle, error) { return setupInitBundle{}, nil },
		load:           func(string) (*setupSnapshot, error) { return snapshot, nil },
		ensureFirewall: func(context.Context, *setupSnapshot) (setupFirewallSummary, error) {
			return setupFirewallSummary{Status: "ready"}, nil
		},
		applySecrets: func(context.Context, *setupSnapshot) (setupclient.ApplyResult, error) {
			return setupclient.ApplyResult{}, nil
		},
		checkNotification: func(context.Context, *setupSnapshot) (*setupNotificationSummary, error) {
			return &setupNotificationSummary{Status: notificationConfigured}, nil
		},
		ensureSCFPlan: func(context.Context, *setupSnapshot, string) (*setupSCFPlanSummary, error) {
			return &setupSCFPlanSummary{Enabled: true, Status: "failed", Spaces: []setupSCFPlanSpaceResult{{SpaceID: "stockcn", Action: "failed", Warning: "构建或上传代码包失败：boom"}}}, nil
		},
		login: func(context.Context, *setupSnapshot) (setupclient.LoginResult, error) {
			loggedIn = true
			return setupclient.LoginResult{}, nil
		},
	})
	cmd.SetArgs([]string{"init", "--storage-host", "compute"})
	err := cmd.Execute()
	require.ErrorContains(t, err, "scf_package_failed: 构建或上传代码包失败：boom")
	require.ErrorContains(t, err, "moox-cli collector function upload --package-name ")
	assert.False(t, loggedIn)
}

func TestSetupInitJSONDoesNotExposeSecretsAndWarnsWhenNoChannels(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	storage := &fakeSetupInitStorage{}
	monitor := useFakeMonitorChannels(t, 0)
	cmd := newSetupCommand(setupDeps{
		loadInitBundle: func(string) (setupInitBundle, error) { return setupInitBundle{}, nil },
		load:           func(string) (*setupSnapshot, error) { return snapshot, nil },
		ensureFirewall: func(context.Context, *setupSnapshot) (setupFirewallSummary, error) {
			return setupFirewallSummary{Status: "ready"}, nil
		},
		applySecrets: func(context.Context, *setupSnapshot) (setupclient.ApplyResult, error) {
			return setupclient.ApplyResult{Action: "unchanged", SecretID: "tencent-default"}, nil
		},
		login: func(context.Context, *setupSnapshot) (setupclient.LoginResult, error) {
			return setupclient.LoginResult{LoginAPI: "valid"}, nil
		},
		seedTasks: noBuiltinTasksToSeed,
		openInitStorage: func(context.Context, *setupSnapshot, string) (setupInitStorage, error) {
			return storage, nil
		},
	})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"init", "--storage-host", "compute"})
	require.NoError(t, cmd.Execute())
	combined := stdout.String() + stderr.String()
	for _, secret := range []string{
		"admin-test-password", "control-ssh-password", "other-ssh-password",
		"AKID-test-secret", "cloud-test-secret",
	} {
		assert.NotContains(t, combined, secret)
	}
	assert.Equal(t, 1, monitor.listed, "没填初始渠道时 setup init 只查询 Monitor 告警渠道数量，不写入")
	var summary struct {
		Notification setupNotificationSummary `json:"notification"`
		Console      setupConsoleLinks        `json:"console"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &summary))
	assert.Equal(t, notificationEmpty, summary.Notification.Status)
	assert.Zero(t, summary.Notification.Existing)
	assert.Contains(t, summary.Notification.Warning, "https://203.0.113.8:9527/#/ops/monitor")
	assert.Contains(t, stderr.String(), "尚未配置告警通知渠道")
	assert.Equal(t, "https://203.0.113.8:9527/#/settings/secrets", summary.Console.SecretsURL)
}

// 管理台已有渠道与云密钥时 setup init 不改写也不误报空渠道提醒。
func TestSetupInitKeepsExistingChannelsAndCloudSecret(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	monitor := useFakeMonitorChannels(t, 2)
	applied := 0
	cmd := newSetupCommand(setupDeps{
		loadInitBundle: func(string) (setupInitBundle, error) { return setupInitBundle{}, nil },
		load:           func(string) (*setupSnapshot, error) { return snapshot, nil },
		ensureFirewall: func(context.Context, *setupSnapshot) (setupFirewallSummary, error) {
			return setupFirewallSummary{Status: "ready"}, nil
		},
		applySecrets: func(context.Context, *setupSnapshot) (setupclient.ApplyResult, error) {
			applied++
			return setupclient.ApplyResult{Action: "kept", SecretID: "tencent-default", Kept: []string{"tencent_cloud"}}, nil
		},
		login: func(context.Context, *setupSnapshot) (setupclient.LoginResult, error) {
			return setupclient.LoginResult{LoginAPI: "valid"}, nil
		},
		seedTasks: noBuiltinTasksToSeed,
		openInitStorage: func(context.Context, *setupSnapshot, string) (setupInitStorage, error) {
			return &fakeSetupInitStorage{}, nil
		},
	})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"init", "--storage-host", "compute"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, applied, "初始云密钥只经 EnsureInitialSecret 写一次")
	assert.Equal(t, 1, monitor.listed)
	assert.NotContains(t, stderr.String(), "尚未配置告警通知渠道")
	var summary struct {
		Admin        setupclient.ApplyResult  `json:"admin"`
		Notification setupNotificationSummary `json:"notification"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &summary))
	assert.Equal(t, []string{"tencent_cloud"}, summary.Admin.Kept)
	assert.Equal(t, setupNotificationSummary{Status: notificationConfigured, Existing: 2}, summary.Notification)
}

// 秘密文件里填了初始告警渠道、Monitor 里还没有渠道时，setup init 经默认的渠道检查把它写进去，输出里不含地址和密钥。
func TestSetupInitSeedsTheInitialChannelFromTheSecretsFile(t *testing.T) {
	snapshot := testSetupSnapshot(t)
	// 命令结束后 snapshot 里的秘密会被清掉，断言用本地常量。
	const hook = "https://open.feishu.cn/open-apis/bot/v2/hook/init-seed-token"
	snapshot.Secrets.Notification = topology.Notification{ChannelType: "feishu", WebhookURL: hook, Secret: "init-seed-sign"}
	monitor := useFakeMonitorChannels(t, 0)
	cmd := newSetupCommand(setupDeps{
		loadInitBundle: func(string) (setupInitBundle, error) { return setupInitBundle{}, nil },
		load:           func(string) (*setupSnapshot, error) { return snapshot, nil },
		ensureFirewall: func(context.Context, *setupSnapshot) (setupFirewallSummary, error) {
			return setupFirewallSummary{Status: "ready"}, nil
		},
		applySecrets: func(context.Context, *setupSnapshot) (setupclient.ApplyResult, error) {
			return setupclient.ApplyResult{Action: "kept", SecretID: "tencent-default"}, nil
		},
		login: func(context.Context, *setupSnapshot) (setupclient.LoginResult, error) {
			return setupclient.LoginResult{LoginAPI: "valid"}, nil
		},
		seedTasks: noBuiltinTasksToSeed,
		openInitStorage: func(context.Context, *setupSnapshot, string) (setupInitStorage, error) {
			return &fakeSetupInitStorage{}, nil
		},
	})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"init", "--storage-host", "compute"})
	require.NoError(t, cmd.Execute())

	require.Len(t, monitor.imported, 1)
	assert.Equal(t, "feishu", monitor.imported[0].GetChannelType())
	assert.Equal(t, hook, monitor.imported[0].GetWebhookUrl())
	assert.Equal(t, "init-seed-sign", monitor.imported[0].GetSecret())
	combined := stdout.String() + stderr.String()
	assert.NotContains(t, combined, "init-seed-token")
	assert.NotContains(t, combined, "init-seed-sign")
	assert.NotContains(t, stderr.String(), "尚未配置告警通知渠道")
	var summary struct {
		Notification setupNotificationSummary `json:"notification"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &summary))
	assert.Equal(t, setupNotificationSummary{Status: notificationConfigured, Existing: 1, Seeded: true}, summary.Notification)
}

// fakeMonitorChannels 是 Monitor 告警渠道接口的替身：existing 是已有渠道数，listed 记下查询次数。
type fakeMonitorChannels struct {
	existing int
	listed   int
	imported []*monitorpb.ImportNotificationChannel
}

func useFakeMonitorChannels(t *testing.T, existing int) *fakeMonitorChannels {
	t.Helper()
	fake := &fakeMonitorChannels{existing: existing}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return fake, nil }
	t.Cleanup(func() { openCommandGateway = previous })
	return fake
}

func (f *fakeMonitorChannels) Invoke(_ context.Context, service, method string, req any, rsp any) error {
	if service != monitorService {
		return errors.New("unexpected service " + service)
	}
	if method == "ImportNotificationChannels" {
		f.imported = append(f.imported, req.(*monitorpb.ImportNotificationChannelsReq).GetChannels()...)
		f.existing += len(f.imported)
		rsp.(*monitorpb.ImportNotificationChannelsRsp).RetInfo = &commonpb.RetInfo{}
		return nil
	}
	if method != "ListNotificationChannels" {
		return errors.New("unexpected method " + method)
	}
	f.listed++
	response := rsp.(*monitorpb.ListNotificationChannelsRsp)
	response.RetInfo = &commonpb.RetInfo{}
	for i := 0; i < f.existing; i++ {
		response.Channels = append(response.Channels, &monitorpb.NotificationChannel{ChannelId: fmt.Sprint(i), ChannelType: "feishu"})
	}
	return nil
}

func (f *fakeMonitorChannels) Forward(context.Context, string, string, int, []byte) ([]byte, error) {
	return nil, errors.New("not used")
}

func (f *fakeMonitorChannels) Close() error { return nil }

type fakeMonitorChannelsWithPurposes struct {
	purposes []string
}

func (f fakeMonitorChannelsWithPurposes) Invoke(_ context.Context, service, method string, _ any, rsp any) error {
	if service != monitorService || method != "ListNotificationChannels" {
		return errors.New("unexpected rpc")
	}
	response := rsp.(*monitorpb.ListNotificationChannelsRsp)
	response.RetInfo = &commonpb.RetInfo{}
	for i, p := range f.purposes {
		response.Channels = append(response.Channels, &monitorpb.NotificationChannel{
			ChannelId: fmt.Sprint(i), ChannelType: "feishu", Purpose: p,
		})
	}
	return nil
}

func (fakeMonitorChannelsWithPurposes) Forward(context.Context, string, string, int, []byte) ([]byte, error) {
	return nil, errors.New("not used")
}

func (fakeMonitorChannelsWithPurposes) Close() error { return nil }

func TestCheckSetupNotificationChannelsIgnoresDigestOnly(t *testing.T) {
	digestOnly, err := checkSetupNotificationChannels(t.Context(), fakeMonitorChannelsWithPurposes{purposes: []string{"digest"}}, "https://console/monitor", topology.Notification{})
	require.NoError(t, err)
	require.Equal(t, notificationEmpty, digestOnly.Status)
	require.Contains(t, digestOnly.Warning, "尚未配置告警通知渠道")

	mixed, err := checkSetupNotificationChannels(t.Context(), fakeMonitorChannelsWithPurposes{purposes: []string{"digest", "alert", "all"}}, "https://console/monitor", topology.Notification{})
	require.NoError(t, err)
	require.Equal(t, notificationConfigured, mixed.Status)
	require.Equal(t, 2, mixed.Existing)
}

func TestCheckSetupNotificationChannelsSeedsInitialChannelOnlyWhenMonitorHasNone(t *testing.T) {
	seed := topology.Notification{ChannelType: "feishu", WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/seed-token", Secret: "seed-sign"}

	// Monitor 里一条渠道都没有：写入一次，不再给“尚未配置”的提醒。
	empty := &fakeMonitorChannels{}
	got, err := checkSetupNotificationChannels(t.Context(), empty, "https://console/monitor", seed)
	require.NoError(t, err)
	require.Equal(t, setupNotificationSummary{Status: notificationConfigured, Existing: 1, Seeded: true}, *got)
	require.Len(t, empty.imported, 1)
	require.Equal(t, "feishu", empty.imported[0].GetChannelType())
	require.Equal(t, seed.WebhookURL, empty.imported[0].GetWebhookUrl())
	require.Equal(t, seed.Secret, empty.imported[0].GetSecret())
	require.Equal(t, "all", empty.imported[0].GetPurpose())
	encoded, err := json.Marshal(got)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "seed-token")
	require.NotContains(t, string(encoded), "seed-sign")

	// 已有渠道（例如备份已恢复）：不写，也不改动。
	existing := &fakeMonitorChannels{existing: 1}
	got, err = checkSetupNotificationChannels(t.Context(), existing, "https://console/monitor", seed)
	require.NoError(t, err)
	require.Equal(t, setupNotificationSummary{Status: notificationConfigured, Existing: 1}, *got)
	require.Empty(t, existing.imported)

	// 只有一条日报渠道也算已有渠道：不写，但仍提醒没有可接收故障告警的渠道。
	digestOnly := fakeMonitorChannelsWithPurposes{purposes: []string{"digest"}}
	got, err = checkSetupNotificationChannels(t.Context(), digestOnly, "https://console/monitor", seed)
	require.NoError(t, err)
	require.Equal(t, notificationEmpty, got.Status)
	require.False(t, got.Seeded)

	// 没填初始渠道：不写，照旧提醒。
	none := &fakeMonitorChannels{}
	got, err = checkSetupNotificationChannels(t.Context(), none, "https://console/monitor", topology.Notification{})
	require.NoError(t, err)
	require.Equal(t, notificationEmpty, got.Status)
	require.Contains(t, got.Warning, "尚未配置告警通知渠道")
	require.Empty(t, none.imported)

	// 写入失败不拦安装：只在提醒里说明，不带地址和密钥。
	failing := &failingImportMonitor{fakeMonitorChannels: &fakeMonitorChannels{}}
	got, err = checkSetupNotificationChannels(t.Context(), failing, "https://console/monitor", seed)
	require.NoError(t, err)
	require.Equal(t, notificationEmpty, got.Status)
	require.Contains(t, got.Warning, "没能写入")
	require.NotContains(t, got.Warning, "seed-token")
}

// failingImportMonitor 的写入渠道一步报错，其余同 fakeMonitorChannels。
type failingImportMonitor struct{ *fakeMonitorChannels }

func (f *failingImportMonitor) Invoke(ctx context.Context, service, method string, req any, rsp any) error {
	if method == "ImportNotificationChannels" {
		return errors.New("连接中断")
	}
	return f.fakeMonitorChannels.Invoke(ctx, service, method, req, rsp)
}
