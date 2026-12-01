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

func runSetupBackupCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	stdout, _, err := runSetupBackupCommandWithDeps(t, setupDeps{}, args...)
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

func TestSetupBackupRefusesOverwriteWhenPendingImport(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	manifest := writeTestSetupManifest(t)
	backupPath := topology.BackupPathFor(manifest)
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	require.NoError(t, err)
	defer creds.Clear()

	raw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"GOOD"}`, 3, []setupbackup.Channel{
		{ChannelType: "feishu", WebhookURL: "https://open.feishu.cn/hook/good", Secret: "s"},
	}, creds, time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NoError(t, setupbackup.WriteAtomic(backupPath, raw))
	_, _, err = setupbackup.MarkPendingImport(backupPath)
	require.NoError(t, err)
	pendingRaw, err := os.ReadFile(backupPath)
	require.NoError(t, err)

	called := false
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) {
		called = true
		return &fakeBackupGateway{}, nil
	}
	t.Cleanup(func() { openCommandGateway = previous })

	// 1. 系统未完成安装（incomplete）时，待导入备份仍然有效，必须拒绝覆盖且不连网关。
	incompleteDeps := setupDeps{
		scanDeployment: func(_ context.Context, _ *setupSnapshot, opts deployscan.Options) ([]deployscan.HostReport, error) {
			assert.Equal(t, "control", opts.Host)
			return []deployscan.HostReport{{Host: "control", Installed: true, InstallComplete: false}}, nil
		},
	}
	_, _, err = runSetupBackupCommandWithDeps(t, incompleteDeps, "--file", manifest)
	require.ErrorIs(t, err, setupbackup.ErrPendingImport)
	assert.False(t, called, "有效待导入备份时手动 backup 应直接拒绝、不连接网关")

	// 2. 无法连接控制机确认状态时同样保守拒绝，不覆盖已有待导入备份。
	unreachableDeps := setupDeps{
		scanDeployment: func(context.Context, *setupSnapshot, deployscan.Options) ([]deployscan.HostReport, error) {
			return nil, errors.New("ssh unreachable")
		},
	}
	_, _, err = runSetupBackupCommandWithDeps(t, unreachableDeps, "--file", manifest)
	require.ErrorIs(t, err, setupbackup.ErrPendingImport)
	require.ErrorContains(t, err, "无法确认控制机安装完成状态")
	assert.False(t, called)

	after, err := os.ReadFile(backupPath)
	require.NoError(t, err)
	assert.Equal(t, pendingRaw, after, "原待导入备份必须毫发无损")
}

// 控制机完成标记仍在（已装好）时，本机残留的“待导入”标记按定义已过期，手动 setup backup 直接重新导出并覆盖。
func TestSetupBackupOverwritesStalePendingImportWhenInstalled(t *testing.T) {
	restoreKeys := configcrypt.SetDefaultForTest(&configcrypt.MemoryStore{})
	t.Cleanup(restoreKeys)

	manifest := writeTestSetupManifest(t)
	backupPath := topology.BackupPathFor(manifest)
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	require.NoError(t, err)
	defer creds.Clear()

	staleRaw, err := setupbackup.Seal(`{"format":"moox.secrets/v1","ciphertext":"STALE"}`, 1, nil, creds, time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.NoError(t, setupbackup.WriteAtomic(backupPath, staleRaw))
	_, _, err = setupbackup.MarkPendingImport(backupPath)
	require.NoError(t, err)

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

	installedDeps := setupDeps{
		scanDeployment: func(_ context.Context, _ *setupSnapshot, opts deployscan.Options) ([]deployscan.HostReport, error) {
			assert.Equal(t, "control", opts.Host)
			return []deployscan.HostReport{{Host: "control", Installed: true, InstallComplete: true}}, nil
		},
	}
	stdout, stderr, err := runSetupBackupCommandWithDeps(t, installedDeps, "--file", manifest)
	require.NoError(t, err)
	assert.Contains(t, stderr, "已过期")
	assert.True(t, gateway.closed)

	var out setupBackupOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &out))
	assert.Equal(t, 4, out.SecretCount)
	assert.Equal(t, 1, out.ChannelCount)

	meta, exists, err := setupbackup.ReadMetadata(backupPath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.False(t, meta.PendingImport, "覆盖后的新备份不再带待导入标记")
	assert.Equal(t, 4, meta.Secrets.Count)
	assert.Equal(t, 1, meta.NotificationChannels.Count)
}

func TestCountBackupItemsExcludesEnvironmentBoundSecrets(t *testing.T) {
	gateway := &fakeBackupGateway{
		listSecrets: []*adminpb.Secret{
			{SecretId: "tencent-default", Category: "cloud", Provider: "tencent"},
			{SecretId: "exchange-binance-production-main", Category: "exchange", Provider: "binance"},
			{SecretId: "moox:ssh-host:control", Category: "ssh", Provider: "host"},
			{SecretId: "eb-token-1", Category: "eventbus", Provider: "moox_eventbus"},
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

func TestImportBackupSecretsAndChannelsSplitAndClearPendingFlagAtEnd(t *testing.T) {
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
	_, _, err = setupbackup.MarkPendingImport(backupPath)
	require.NoError(t, err)

	// 1. 控制机 Admin 就绪后先按 overwrite=true 覆盖导入密钥；不清除 pending_import 标记，且重跑幂等。
	secretsGateway := &fakeBackupGateway{
		importRsp: &adminpb.ImportSecretsRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Created: 2,
			Updated: 0,
		},
	}
	secretsSummary, err := importBackupSecrets(context.Background(), secretsGateway, backupPath)
	require.NoError(t, err)
	assert.True(t, secretsGateway.importCalled)
	assert.True(t, secretsGateway.importOverwrite, "重装自动导入密钥必须覆盖已有初始密钥")
	assert.Equal(t, creds.Passphrase(), secretsGateway.importPassphrase)
	assert.False(t, secretsGateway.importChannelsCalled, "密钥导入阶段不得请求 Monitor 导入告警渠道")
	assert.Equal(t, "secrets_imported", secretsSummary.Status)
	assert.EqualValues(t, 2, secretsSummary.SecretsCreated)

	meta, exists, err := setupbackup.ReadMetadata(backupPath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.True(t, meta.PendingImport, "仅导入密钥后必须保留 pending_import 标记，直到告警渠道也导入完成")

	// 重跑密钥导入（如中途失败后 --keep 续装）照常覆盖成功且仍保留 pending_import。
	rerunGateway := &fakeBackupGateway{
		importRsp: &adminpb.ImportSecretsRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Created: 0,
			Updated: 2,
		},
	}
	rerunSummary, err := importBackupSecrets(context.Background(), rerunGateway, backupPath)
	require.NoError(t, err)
	assert.True(t, rerunGateway.importOverwrite)
	assert.EqualValues(t, 2, rerunSummary.SecretsUpdated)
	meta, exists, err = setupbackup.ReadMetadata(backupPath)
	require.NoError(t, err)
	require.True(t, exists && meta.PendingImport)

	// 2. 告警渠道导入失败时不能清掉 pending_import，以便重跑继续恢复。
	failingGateway := &fakeBackupGateway{
		importChannelsErr: errors.New("monitor unreachable"),
	}
	_, err = importBackupChannels(context.Background(), failingGateway, backupPath)
	require.ErrorContains(t, err, "导入告警渠道备份失败")
	meta, exists, err = setupbackup.ReadMetadata(backupPath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.True(t, meta.PendingImport, "告警渠道导入未成功时必须保留 pending_import 标记")

	// 3. 告警渠道导入成功：按 ImportNotificationChannels 导入，并清除 pending_import 标记、记录 imported_at。
	channelsGateway := &fakeBackupGateway{
		importChannelsRsp: &monitorpb.ImportNotificationChannelsRsp{
			RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			Created: 1,
			Updated: 1,
		},
	}
	channelsSummary, err := importBackupChannels(context.Background(), channelsGateway, backupPath)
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
	assert.NotEmpty(t, channelsSummary.ImportedAt)

	merged := mergeRestoreBackupSummary(rerunSummary, channelsSummary)
	assert.Equal(t, "imported", merged.Status)
	assert.EqualValues(t, 2, merged.SecretsUpdated)
	assert.EqualValues(t, 1, merged.ChannelsCreated)
	assert.EqualValues(t, 1, merged.ChannelsUpdated)

	meta, exists, err = setupbackup.ReadMetadata(backupPath)
	require.NoError(t, err)
	require.True(t, exists)
	assert.False(t, meta.PendingImport, "两部分都导入成功后应清除 pending_import 标记")
	assert.NotEmpty(t, meta.ImportedAt)
}
