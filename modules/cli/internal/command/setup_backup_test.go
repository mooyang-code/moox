package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	adminpb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	setupbackup "github.com/mooyang-code/moox/modules/cli/internal/setup/backup"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deployscan"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeBackupGateway struct {
	exportPassphrase string
	importPassphrase string
	importBundle     string
	importOverwrite  bool
	importCalled     bool

	importChannelsCalled bool
	importedChannels     []*monitorpb.ImportNotificationChannel
	importChannelsRsp    *monitorpb.ImportNotificationChannelsRsp
	importChannelsErr    error

	listSecrets  []*adminpb.Secret
	listChannels []*monitorpb.NotificationChannel
	bundle       string
	secretCount  int32
	channels     []*monitorpb.ExportedNotificationChannel
	importRsp    *adminpb.ImportSecretsRsp
	exportErr    error
	channelErr   error
	importErr    error
	closed       bool
}

func (g *fakeBackupGateway) Invoke(_ context.Context, service, method string, req, rsp any) error {
	switch service + "/" + method {
	case secretMgrSvc + "/ListSecrets":
		request := req.(*adminpb.ListSecretsReq)
		response := rsp.(*adminpb.ListSecretsRsp)
		response.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		if request.GetPage().GetPage() <= 1 {
			response.Secrets = g.listSecrets
		}
		response.PageResult = &commonpb.PageResult{Page: request.GetPage().GetPage(), Size: request.GetPage().GetSize(), Total: uint32(len(g.listSecrets)), HasMore: false}
		return nil
	case secretMgrSvc + "/ExportSecrets":
		if g.exportErr != nil {
			return g.exportErr
		}
		request := req.(*adminpb.ExportSecretsReq)
		g.exportPassphrase = request.GetPassphrase()
		response := rsp.(*adminpb.ExportSecretsRsp)
		response.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		response.Bundle = g.bundle
		response.Count = g.secretCount
		return nil
	case monitorService + "/ListNotificationChannels":
		if g.channelErr != nil {
			return g.channelErr
		}
		response := rsp.(*monitorpb.ListNotificationChannelsRsp)
		response.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		response.Channels = g.listChannels
		return nil
	case monitorService + "/ExportNotificationChannels":
		if g.channelErr != nil {
			return g.channelErr
		}
		response := rsp.(*monitorpb.ExportNotificationChannelsRsp)
		response.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		response.Channels = g.channels
		return nil
	case monitorService + "/ImportNotificationChannels":
		if g.importChannelsErr != nil {
			return g.importChannelsErr
		}
		request := req.(*monitorpb.ImportNotificationChannelsReq)
		g.importChannelsCalled = true
		g.importedChannels = request.GetChannels()
		response := rsp.(*monitorpb.ImportNotificationChannelsRsp)
		if g.importChannelsRsp != nil {
			response.RetInfo = g.importChannelsRsp.GetRetInfo()
			response.Created = g.importChannelsRsp.GetCreated()
			response.Updated = g.importChannelsRsp.GetUpdated()
		} else {
			response.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		}
		return nil
	case secretMgrSvc + "/ImportSecrets":
		if g.importErr != nil {
			return g.importErr
		}
		request := req.(*adminpb.ImportSecretsReq)
		g.importCalled = true
		g.importPassphrase = request.GetPassphrase()
		g.importBundle = request.GetBundle()
		g.importOverwrite = request.GetOverwrite()
		response := rsp.(*adminpb.ImportSecretsRsp)
		if g.importRsp != nil {
			response.RetInfo = g.importRsp.GetRetInfo()
			response.Created = g.importRsp.GetCreated()
			response.Updated = g.importRsp.GetUpdated()
			response.Skipped = append([]string(nil), g.importRsp.GetSkipped()...)
			response.Failed = append([]string(nil), g.importRsp.GetFailed()...)
		} else {
			response.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		}
		return nil
	default:
		return errors.New("unexpected rpc " + service + "/" + method)
	}
}

func (g *fakeBackupGateway) Forward(context.Context, string, string, int, []byte) ([]byte, error) {
	return nil, errors.New("not used")
}

func (g *fakeBackupGateway) Close() error { g.closed = true; return nil }

func writeTestSetupManifest(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "moox.toml")
	raw := `[paths]
deploy_root = "/data/moox"

[hosts.control]
address = "198.51.100.10"
region = "ap-shanghai"
ssh = { username = "ubuntu", private_key_file = "~/.ssh/moox_ed25519" }

[deployments]
control = ["admin", "monitor", "eventbus"]
`
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
	return path
}

// controlScan 返回只读检测控制机的假实现：installComplete 表示控制机有完成标记（已装好）。
func controlScan(t *testing.T, installComplete bool) func(context.Context, *setupSnapshot, deployscan.Options) ([]deployscan.HostReport, error) {
	return func(_ context.Context, _ *setupSnapshot, opts deployscan.Options) ([]deployscan.HostReport, error) {
		assert.Equal(t, "control", opts.Host, "手动备份只检测控制机")
		return []deployscan.HostReport{{Host: "control", Installed: true, InstallComplete: installComplete}}, nil
	}
}

// runSetupBackupCommand 在控制机已装好的前提下运行 setup backup。
func runSetupBackupCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	stdout, _, err := runSetupBackupCommandWithDeps(t, setupDeps{scanDeployment: controlScan(t, true)}, args...)
	return stdout, err
}

func runSetupBackupCommandWithDeps(t *testing.T, deps setupDeps, args ...string) (string, string, error) {
	t.Helper()
	cmd := newSetupBackupCommand(deps)
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	cmd.SetContext(context.Background())
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestSetupBackupWritesEncryptedFileAndPrintsCountsOnly(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	manifest := writeTestSetupManifest(t)
	gateway := &fakeBackupGateway{
		bundle:      `{"format":"moox.secrets/v1","ciphertext":"SECRET-BUNDLE-CIPHER"}`,
		secretCount: 3,
		channels: []*monitorpb.ExportedNotificationChannel{
			{ChannelId: "c1", ChannelType: "feishu", WebhookUrl: "https://open.feishu.cn/open-apis/bot/v2/hook/top-secret-hook", Secret: "top-secret-sign", Purpose: "digest"},
		},
	}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })

	stdout, err := runSetupBackupCommand(t, "--file", manifest)
	require.NoError(t, err)
	assert.True(t, gateway.closed)
	assert.False(t, gateway.importCalled)
	assert.GreaterOrEqual(t, len(gateway.exportPassphrase), 64)

	// 标准输出只有路径、密钥条数、渠道条数，不含口令、迁移包、webhook 与签名密钥。
	assert.NotContains(t, stdout, gateway.exportPassphrase)
	assert.NotContains(t, stdout, "SECRET-BUNDLE-CIPHER")
	assert.NotContains(t, stdout, "top-secret-hook")
	assert.NotContains(t, stdout, "top-secret-sign")

	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	wantPath := filepath.Join(filepath.Dir(manifest), topology.BackupFileName)
	assert.Equal(t, map[string]any{
		"path":          wantPath,
		"secret_count":  float64(3),
		"channel_count": float64(1),
	}, out)

	if runtime.GOOS != "windows" {
		info, err := os.Stat(wantPath)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	raw, err := os.ReadFile(wantPath)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "top-secret-hook")
	assert.NotContains(t, string(raw), "top-secret-sign")

	// 确认写出的文件能用本机密钥解开，且内容与导出一致。
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), false)
	require.NoError(t, err)
	defer creds.Clear()
	opened, err := setupbackup.Open(raw, creds)
	require.NoError(t, err)
	assert.Equal(t, gateway.bundle, opened.File.Secrets.Bundle)
	require.Len(t, opened.Channels, 1)
	assert.Equal(t, "top-secret-sign", opened.Channels[0].Secret)
	assert.Equal(t, "digest", opened.Channels[0].Purpose)
}

func TestSetupBackupVerifyReadsBackAndCallsImportSecretsWithoutOverwrite(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	manifest := writeTestSetupManifest(t)
	gateway := &fakeBackupGateway{
		bundle:      `{"format":"moox.secrets/v1","ciphertext":"CIPHER-TEXT"}`,
		secretCount: 2,
		channels: []*monitorpb.ExportedNotificationChannel{
			{ChannelId: "c1", ChannelType: "dingtalk", WebhookUrl: "https://oapi.dingtalk.com/robot/send?access_token=ding-token", Secret: "ding-secret"},
			{ChannelId: "c2", ChannelType: "wecom", WebhookUrl: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=wecom-token"},
		},
		importRsp: &adminpb.ImportSecretsRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Created: 0,
			Updated: 0,
			Skipped: []string{"Binance 实盘密钥", "腾讯云密钥"},
			Failed:  nil,
		},
	}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })

	stdout, err := runSetupBackupCommand(t, "--file", manifest, "--verify")
	require.NoError(t, err)
	assert.True(t, gateway.importCalled)
	assert.False(t, gateway.importOverwrite, "验收导入必须 overwrite=false")
	assert.Equal(t, gateway.exportPassphrase, gateway.importPassphrase, "验收导入必须使用同一派生口令")
	assert.Equal(t, gateway.bundle, gateway.importBundle)

	// 输出只含条数，不含口令、渠道密钥，也不打印跳过列表里的具体密钥名称。
	assert.NotContains(t, stdout, gateway.exportPassphrase)
	assert.NotContains(t, stdout, "ding-secret")
	assert.NotContains(t, stdout, "ding-token")
	assert.NotContains(t, stdout, "Binance 实盘密钥")

	var out setupBackupOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	assert.Equal(t, 2, out.SecretCount)
	assert.Equal(t, 2, out.ChannelCount)
	require.NotNil(t, out.Verify)
	assert.Equal(t, &setupBackupVerifyOutput{ChannelCount: 2, Created: 0, Updated: 0, Skipped: 2, Failed: 0}, out.Verify)

	// 验收返回失败条数时命令应报错，且不打印失败密钥详情。
	gateway.importRsp = &adminpb.ImportSecretsRsp{
		RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
		Skipped: []string{"腾讯云密钥"},
		Failed:  []string{"秘密密钥名称：分类无效"},
	}
	stdout, err = runSetupBackupCommand(t, "--file", manifest, "--verify")
	require.ErrorContains(t, err, "1 条失败")
	assert.NotContains(t, stdout, "秘密密钥名称")
	assert.NotContains(t, err.Error(), "秘密密钥名称")
}

// 控制机不是装好的状态（没装完）或确认不了状态时，手动 setup backup 一律拒绝：不连网关，不动本机已有备份，也不新建备份。
func TestSetupBackupRefusesUnlessControlInstalled(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	called := false
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) {
		called = true
		return &fakeBackupGateway{}, nil
	}
	t.Cleanup(func() { openCommandGateway = previous })
	unreachable := func(context.Context, *setupSnapshot, deployscan.Options) ([]deployscan.HostReport, error) {
		return nil, errors.New("ssh unreachable")
	}

	// 1. 本机没有备份：没装完与连不上控制机都拒绝，也不新建备份文件。
	manifest := writeTestSetupManifest(t)
	backupPath := topology.BackupPathFor(manifest)
	_, _, err := runSetupBackupCommandWithDeps(t, setupDeps{scanDeployment: controlScan(t, false)}, "--file", manifest)
	require.ErrorContains(t, err, "backup_not_installed")
	require.ErrorContains(t, err, "不是装好的状态（incomplete）")
	_, _, err = runSetupBackupCommandWithDeps(t, setupDeps{scanDeployment: unreachable}, "--file", manifest)
	require.ErrorContains(t, err, "backup_not_installed")
	require.ErrorContains(t, err, "ssh unreachable")
	require.NoFileExists(t, backupPath)

	// 2. 本机已有完好备份：同样拒绝，原文件一个字节都不变。
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	require.NoError(t, err)
	defer creds.Clear()
	raw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"GOOD"}`, 3, []setupbackup.Channel{
		{ChannelType: "feishu", WebhookURL: "https://open.feishu.cn/hook/good", Secret: "s"},
	}, creds, time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NoError(t, setupbackup.WriteAtomic(backupPath, raw))
	_, _, err = runSetupBackupCommandWithDeps(t, setupDeps{scanDeployment: controlScan(t, false)}, "--file", manifest)
	require.ErrorContains(t, err, "backup_not_installed")
	_, _, err = runSetupBackupCommandWithDeps(t, setupDeps{scanDeployment: unreachable}, "--file", manifest)
	require.ErrorContains(t, err, "backup_not_installed")
	after, err := os.ReadFile(backupPath)
	require.NoError(t, err)
	assert.Equal(t, raw, after, "拒绝时原备份必须毫发无损")
	assert.False(t, called, "拒绝时不连网关")
}

// 控制机是装好的状态时，手动 setup backup 重新导出并覆盖本机已有备份。
func TestSetupBackupOverwritesExistingBackupWhenInstalled(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	manifest := writeTestSetupManifest(t)
	backupPath := topology.BackupPathFor(manifest)
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	require.NoError(t, err)
	defer creds.Clear()

	oldRaw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"OLD"}`, 1, nil, creds, time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NoError(t, setupbackup.WriteAtomic(backupPath, oldRaw))

	gateway := &fakeBackupGateway{
		bundle:      `{"format":"moox.secrets/v1","ciphertext":"FRESH-BUNDLE"}`,
		secretCount: 4,
		channels: []*monitorpb.ExportedNotificationChannel{
			{ChannelId: "c1", ChannelType: "feishu", WebhookUrl: "https://open.feishu.cn/hook/fresh", Secret: "fresh-sign"},
		},
	}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })

	stdout, err := runSetupBackupCommand(t, "--file", manifest)
	require.NoError(t, err)
	assert.True(t, gateway.closed)

	var out setupBackupOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	assert.Equal(t, 4, out.SecretCount)
	assert.Equal(t, 1, out.ChannelCount)

	meta, exists, err := setupbackup.ReadMetadata(backupPath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, 4, meta.Secrets.Count)
	assert.Equal(t, 1, meta.NotificationChannels.Count)
}

func TestCountBackupItemsCountsListedSecretsAndChannels(t *testing.T) {
	gateway := &fakeBackupGateway{
		listSecrets: []*adminpb.Secret{
			{SecretId: "tencent-default", Category: "cloud", Provider: "tencent"},
			{SecretId: "exchange-binance-production-main", Category: "exchange", Provider: "binance"},
		},
		listChannels: []*monitorpb.NotificationChannel{
			{ChannelId: "c1", ChannelType: "wecom", WebhookUrl: "https://example.com/1"},
		},
	}
	secrets, channels, err := countBackupItems(context.Background(), gateway)
	require.NoError(t, err)
	assert.Equal(t, 2, secrets)
	assert.Equal(t, 1, channels)
}

// 导入分两步：先密钥、后告警渠道；导入只读备份文件，失败可重跑，文件始终不变。
func TestImportBackupSecretsAndChannelsSplitAndLeaveFileUnchanged(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	manifest := writeTestSetupManifest(t)
	backupPath := topology.BackupPathFor(manifest)
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	require.NoError(t, err)
	defer creds.Clear()

	raw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"RESTORE-ME"}`, 2, []setupbackup.Channel{
		{ChannelID: "old-id", ChannelType: "feishu", WebhookURL: "https://open.feishu.cn/hook/abc", Secret: "sec-abc", Purpose: "digest"},
		{ChannelID: "old-id-2", ChannelType: "wecom", WebhookURL: "https://qyapi.weixin.qq.com/hook/def", Purpose: "alert"},
	}, creds, time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NoError(t, setupbackup.WriteAtomic(backupPath, raw))
	requireBackupUnchanged := func() {
		t.Helper()
		after, err := os.ReadFile(backupPath)
		require.NoError(t, err)
		require.Equal(t, raw, after, "导入不改备份文件")
	}

	// 1. 新装与 --wipe 重装：控制机 Admin 就绪后按 overwrite=true 覆盖导入密钥。
	secretsGateway := &fakeBackupGateway{
		importRsp: &adminpb.ImportSecretsRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Created: 2,
			Updated: 0,
		},
	}
	secretsSummary, err := importBackupSecrets(context.Background(), secretsGateway, backupPath, true)
	require.NoError(t, err)
	assert.True(t, secretsGateway.importCalled)
	assert.True(t, secretsGateway.importOverwrite, "新装与重装导入密钥要覆盖部署时生成的初始值")
	assert.Equal(t, creds.Passphrase(), secretsGateway.importPassphrase)
	assert.False(t, secretsGateway.importChannelsCalled, "密钥导入阶段不得请求 Monitor 导入告警渠道")
	assert.Equal(t, "secrets_imported", secretsSummary.Status)
	assert.EqualValues(t, 2, secretsSummary.SecretsCreated)
	requireBackupUnchanged()

	// 续装（中途失败后 --keep）按 overwrite=false 只补缺：管理台里已有的密钥保持不变。
	resumeGateway := &fakeBackupGateway{
		importRsp: &adminpb.ImportSecretsRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Created: 0,
			Skipped: []string{"binance", "okx"},
		},
	}
	resumeSummary, err := importBackupSecrets(context.Background(), resumeGateway, backupPath, false)
	require.NoError(t, err)
	assert.True(t, resumeGateway.importCalled)
	assert.False(t, resumeGateway.importOverwrite, "续装不得覆盖用户在管理台改过的密钥")
	assert.Equal(t, 2, resumeSummary.SecretsSkipped)
	assert.Contains(t, resumeSummary.Note, "新建 0、覆盖 0、保留已有 2")

	// 2. 告警渠道导入失败时报错，重跑继续恢复。
	failingGateway := &fakeBackupGateway{
		importChannelsErr: errors.New("monitor unreachable"),
	}
	_, err = importBackupChannels(context.Background(), failingGateway, backupPath, true)
	require.ErrorContains(t, err, "导入告警渠道备份失败")
	requireBackupUnchanged()

	// 3. 告警渠道导入成功：新装与重装整批交给 ImportNotificationChannels 按地址覆盖，不先查已有渠道。
	channelsGateway := &fakeBackupGateway{
		channelErr: errors.New("覆盖导入不该查询已有渠道"),
		importChannelsRsp: &monitorpb.ImportNotificationChannelsRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Created: 1,
			Updated: 1,
		},
	}
	channelsSummary, err := importBackupChannels(context.Background(), channelsGateway, backupPath, true)
	require.NoError(t, err)
	assert.False(t, channelsGateway.importCalled)
	assert.True(t, channelsGateway.importChannelsCalled)
	require.Len(t, channelsGateway.importedChannels, 2)
	assert.Equal(t, "feishu", channelsGateway.importedChannels[0].GetChannelType())
	assert.Equal(t, "https://open.feishu.cn/hook/abc", channelsGateway.importedChannels[0].GetWebhookUrl())
	assert.Equal(t, "sec-abc", channelsGateway.importedChannels[0].GetSecret())
	assert.Equal(t, "digest", channelsGateway.importedChannels[0].GetPurpose())
	assert.Equal(t, "alert", channelsGateway.importedChannels[1].GetPurpose())
	assert.Equal(t, "imported", channelsSummary.Status)
	assert.EqualValues(t, 1, channelsSummary.ChannelsCreated)
	assert.EqualValues(t, 1, channelsSummary.ChannelsUpdated)

	merged := mergeRestoreBackupSummary(secretsSummary, channelsSummary)
	assert.Equal(t, "imported", merged.Status)
	assert.EqualValues(t, 2, merged.SecretsCreated)
	assert.EqualValues(t, 1, merged.ChannelsCreated)
	assert.EqualValues(t, 1, merged.ChannelsUpdated)
	assert.Equal(t, "已自动从备份恢复密钥（新建 2、覆盖 0、保留已有 0）与告警渠道（新建 1、覆盖 1、保留已有 0）", merged.Note)
	requireBackupUnchanged()

	// 4. 续装只补缺：Monitor 里已有的地址（用户可能改过用途或密钥）跳过，只导入缺的。
	resumeChannels := &fakeBackupGateway{
		listChannels: []*monitorpb.NotificationChannel{{ChannelId: "new-id", ChannelType: "feishu", WebhookUrl: "https://open.feishu.cn/hook/abc", Purpose: "all"}},
		importChannelsRsp: &monitorpb.ImportNotificationChannelsRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Created: 1,
		},
	}
	resumeChannelsSummary, err := importBackupChannels(context.Background(), resumeChannels, backupPath, false)
	require.NoError(t, err)
	require.Len(t, resumeChannels.importedChannels, 1)
	assert.Equal(t, "https://qyapi.weixin.qq.com/hook/def", resumeChannels.importedChannels[0].GetWebhookUrl())
	assert.EqualValues(t, 1, resumeChannelsSummary.ChannelsCreated)
	assert.Equal(t, 1, resumeChannelsSummary.ChannelsSkipped)
	merged = mergeRestoreBackupSummary(resumeSummary, resumeChannelsSummary)
	assert.Equal(t, "已自动从备份恢复密钥（新建 0、覆盖 0、保留已有 2）与告警渠道（新建 1、覆盖 0、保留已有 1）", merged.Note)

	// 地址全都已有时不调用导入；查询已有渠道失败就报错，不盲目导入。
	allExisting := &fakeBackupGateway{listChannels: []*monitorpb.NotificationChannel{
		{WebhookUrl: "https://open.feishu.cn/hook/abc"},
		{WebhookUrl: "https://qyapi.weixin.qq.com/hook/def"},
	}}
	allSummary, err := importBackupChannels(context.Background(), allExisting, backupPath, false)
	require.NoError(t, err)
	assert.False(t, allExisting.importChannelsCalled)
	assert.Equal(t, 2, allSummary.ChannelsSkipped)
	_, err = importBackupChannels(context.Background(), &fakeBackupGateway{channelErr: errors.New("monitor unreachable")}, backupPath, false)
	require.ErrorContains(t, err, "查询已有告警渠道失败")
	requireBackupUnchanged()
}

// 完整安装的两步导入用的真实依赖：本机没有备份就跳过、不连网关；有备份（不论何时、怎样写出的）就导入。
func TestDefaultRestoreImportsAnyExistingBackup(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	manifest := writeTestSetupManifest(t)
	cfg, err := topology.Load(manifest)
	require.NoError(t, err)
	snapshot := &setupSnapshot{Manifest: cfg}
	gateway := &fakeBackupGateway{}
	opened := 0
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) {
		opened++
		return gateway, nil
	}
	t.Cleanup(func() { openCommandGateway = previous })

	summary, err := defaultSetupRestoreBackupSecrets(context.Background(), manifest, snapshot, true)
	require.NoError(t, err)
	assert.Equal(t, "no_backup", summary.Status)
	summary, err = defaultSetupRestoreBackupChannels(context.Background(), manifest, snapshot, true)
	require.NoError(t, err)
	assert.Equal(t, "no_backup", summary.Status)
	assert.Zero(t, opened, "没有备份时不连网关")

	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	require.NoError(t, err)
	defer creds.Clear()
	raw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"MANUAL"}`, 1, []setupbackup.Channel{
		{ChannelType: "wecom", WebhookURL: "https://qyapi.weixin.qq.com/hook/manual"},
	}, creds, time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NoError(t, setupbackup.WriteAtomic(topology.BackupPathFor(manifest), raw))

	summary, err = defaultSetupRestoreBackupSecrets(context.Background(), manifest, snapshot, true)
	require.NoError(t, err)
	assert.Equal(t, "secrets_imported", summary.Status)
	assert.True(t, gateway.importCalled)
	summary, err = defaultSetupRestoreBackupChannels(context.Background(), manifest, snapshot, true)
	require.NoError(t, err)
	assert.Equal(t, "imported", summary.Status)
	assert.True(t, gateway.importChannelsCalled)
	require.Len(t, gateway.importedChannels, 1)
	assert.Equal(t, 2, opened)
}

func TestSetupRestorePreviewModesAndKeyMismatch(t *testing.T) {
	store := &configcrypt.MemoryStore{}
	restoreKeys := configcrypt.SetDefaultForTest(store)
	t.Cleanup(restoreKeys)

	manifest := writeTestSetupManifest(t)
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	require.NoError(t, err)
	defer creds.Clear()
	raw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"SECRET-CIPHER-TEXT"}`, 2, []setupbackup.Channel{
		{ChannelType: "wecom", WebhookURL: "https://qyapi.weixin.qq.com/hook/SECRET-HOOK-TOKEN", Secret: "SIGN-SECRET-123", Purpose: "all"},
	}, creds, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NoError(t, setupbackup.WriteAtomic(topology.BackupPathFor(manifest), raw))

	gateway := &fakeBackupGateway{
		importRsp:         &adminpb.ImportSecretsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Created: 1, Skipped: []string{"s1"}},
		importChannelsRsp: &monitorpb.ImportNotificationChannelsRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}, Created: 1},
	}
	opened := 0
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) {
		opened++
		return gateway, nil
	}
	t.Cleanup(func() { openCommandGateway = previous })

	runRestore := func(args ...string) (string, error) {
		cmd := newSetupRestoreCommand(setupDeps{})
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		cmd.SetContext(context.Background())
		err := cmd.Execute()
		return out.String(), err
	}

	// 互斥标志拒绝
	_, err = runRestore("--file", manifest, "--secrets-only", "--channels-only")
	require.ErrorContains(t, err, "不能同时指定")

	// 不带 --yes 仅预览，不连网关
	out, err := runRestore("--file", manifest)
	require.NoError(t, err)
	assert.Zero(t, opened)
	preview := parsePreview(t, out)
	assert.Equal(t, "setup_restore", preview["action"])
	assert.Equal(t, float64(2), preview["secret_count"])
	assert.Equal(t, float64(1), preview["channel_count"])
	assert.Equal(t, false, preview["overwrite"])
	assert.NotContains(t, out, "SECRET-HOOK-TOKEN")
	assert.NotContains(t, out, "SIGN-SECRET-123")

	// --yes --secrets-only 仅导入密钥，默认 overwrite=false
	out, err = runRestore("--file", manifest, "--secrets-only", "--yes")
	require.NoError(t, err)
	assert.True(t, gateway.importCalled)
	assert.False(t, gateway.importOverwrite)
	assert.False(t, gateway.importChannelsCalled)
	assert.NotContains(t, out, "SECRET-CIPHER-TEXT")

	// --yes --overwrite 导入密钥与渠道
	gateway.importCalled = false
	gateway.importChannelsCalled = false
	out, err = runRestore("--file", manifest, "--overwrite", "--yes")
	require.NoError(t, err)
	assert.True(t, gateway.importCalled)
	assert.True(t, gateway.importOverwrite)
	assert.True(t, gateway.importChannelsCalled)
	assert.NotContains(t, out, "SECRET-HOOK-TOKEN")
	assert.NotContains(t, out, "SIGN-SECRET-123")

	// 换另一套钥匙串：指纹校验立即报错
	restoreOther := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreOther)
	_, err = runRestore("--file", manifest)
	require.ErrorContains(t, err, "backup_key_mismatch")
}
