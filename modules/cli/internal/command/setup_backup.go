package command

import (
	"context"
	"fmt"
	"strings"
	"time"

	adminpb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	setupbackup "github.com/mooyang-code/moox/modules/cli/internal/setup/backup"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/deployscan"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/spf13/cobra"
)

type setupBackupOutput struct {
	Path         string                   `json:"path"`
	SecretCount  int                      `json:"secret_count"`
	ChannelCount int                      `json:"channel_count"`
	Verify       *setupBackupVerifyOutput `json:"verify,omitempty"`
}

type setupBackupVerifyOutput struct {
	ChannelCount int   `json:"channel_count"`
	Created      int32 `json:"created"`
	Updated      int32 `json:"updated"`
	Skipped      int   `json:"skipped"`
	Failed       int   `json:"failed"`
}

// setupBackupPreview 是卸载与全部覆盖预览里的备份计划，显示将备份或沿用的密钥与告警渠道条数。
type setupBackupPreview struct {
	Status       string `json:"status"`
	Path         string `json:"path"`
	SecretCount  int    `json:"secret_count,omitempty"`
	ChannelCount int    `json:"channel_count,omitempty"`
	ExportedAt   string `json:"exported_at,omitempty"`
	Error        string `json:"error,omitempty"`
	Note         string `json:"note"`
}

// setupWipeBackupSummary 是卸载或全部覆盖前实际执行的备份结果。
type setupWipeBackupSummary struct {
	Status       string `json:"status"`
	Path         string `json:"path"`
	SecretCount  int    `json:"secret_count,omitempty"`
	ChannelCount int    `json:"channel_count,omitempty"`
	Note         string `json:"note,omitempty"`
}

// setupRestoreBackupSummary 是安装过程中自动导入密钥（Admin 就绪后）与告警渠道（Monitor 就绪后）的结果汇总。
type setupRestoreBackupSummary struct {
	Status          string `json:"status"`
	Path            string `json:"path"`
	SecretsCreated  int32  `json:"secrets_created,omitempty"`
	SecretsUpdated  int32  `json:"secrets_updated,omitempty"`
	SecretsSkipped  int    `json:"secrets_skipped,omitempty"`
	ChannelsCreated int32  `json:"channels_created,omitempty"`
	ChannelsUpdated int32  `json:"channels_updated,omitempty"`
	ChannelsSkipped int    `json:"channels_skipped,omitempty"`
	Note            string `json:"note"`
}

// restoreCountsText 把一类条目的导入结果写成“新建 N、覆盖 N、保留已有 N”，续装只补缺时覆盖数为 0、保留数是跳过的已有条目。
func restoreCountsText(created, updated int32, skipped int) string {
	return fmt.Sprintf("新建 %d、覆盖 %d、保留已有 %d", created, updated, skipped)
}

// setupBackupPath 返回 moox.toml 同目录的备份文件路径；测试里未经过 topology.Load 时回退到命令行 --file 解析结果。
func setupBackupPath(file string, cfg *topology.Config) string {
	if cfg != nil && strings.TrimSpace(cfg.Path()) != "" {
		return topology.BackupPathFor(cfg.Path())
	}
	if resolved, err := resolveSetupFile(file); err == nil {
		return topology.BackupPathFor(resolved)
	}
	return topology.BackupPathFor(defaultFlag(file, "./"+topology.FileName))
}

func newSetupBackupCommand(deps setupDeps) *cobra.Command {
	var file string
	var verify bool
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "把全部密钥与告警渠道加密备份到 moox.toml 同目录的 moox.backup",
		Long: "调用 SecretMgr.ExportSecrets 与 MonitorMgr.ExportNotificationChannels，用本机钥匙串密钥在进程内派生口令与加密密钥，" +
			"把加密迁移包与加密后的告警渠道合并原子写入 moox.toml 同目录的 moox.backup（权限 0600），覆盖已有备份。" +
			"只在控制机是装好的状态（有完成标记）时执行：没装完或已清空时导出的内容不全，会盖掉之前的好备份，所以直接拒绝；连不上控制机确认状态时同样拒绝。" +
			"之后完整安装（新装、续装、--wipe 重装）时本机有 moox.backup 就会自动导入。" +
			"不接受口令参数，不输出任何密钥内容或口令；--verify 在写入后读回备份并校验渠道解密与不覆盖导入。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSetupBackup(cmd, deps, file, verify)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件；用于定位备份目录并解析操作员 SSH 网关")
	cmd.Flags().BoolVar(&verify, "verify", false, "写入后读回备份，核对渠道解密条数并以 overwrite=false 调用 ImportSecrets 验收")
	return cmd
}

func newSetupRestoreCommand(deps setupDeps) *cobra.Command {
	var file string
	var overwrite, secretsOnly, channelsOnly, yes bool
	cmd := &cobra.Command{
		Use:   "restore",
		Short: "从本机 moox.backup 独立恢复密钥与告警渠道（默认只预览，--yes 才执行）",
		Long: "读取 moox.toml 同目录的加密备份 moox.backup，用本机钥匙串密钥解开后调用 SecretMgr.ImportSecrets 与 MonitorMgr.ImportNotificationChannels 恢复。\n" +
			"默认只补缺（overwrite=false，已存在的同 ID 密钥或同地址渠道保留不动）；传 --overwrite 才覆盖已有条目。\n" +
			"可配合 --secrets-only 或 --channels-only 仅恢复其中一类。不带 --yes 仅校验本机备份与钥匙串指纹并预览条数，不连远端执行写入；全程不输出任何明文。",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSetupRestore(cmd, file, overwrite, secretsOnly, channelsOnly, yes)
		},
	}
	cmd.Flags().StringVar(&file, "file", defaultSetupFile, "部署配置文件；用于定位备份文件并解析操作员 SSH 网关")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "覆盖线上已存在的同名密钥或同地址渠道（默认 false 只补缺）")
	cmd.Flags().BoolVar(&secretsOnly, "secrets-only", false, "只恢复密钥，不恢复告警通知渠道")
	cmd.Flags().BoolVar(&channelsOnly, "channels-only", false, "只恢复告警通知渠道，不恢复密钥")
	cmd.Flags().BoolVar(&yes, "yes", false, "确认执行恢复（不传时仅预览）")
	return cmd
}

func runSetupRestore(cmd *cobra.Command, file string, overwrite, secretsOnly, channelsOnly, yes bool) error {
	if secretsOnly && channelsOnly {
		return fmt.Errorf("--secrets-only 与 --channels-only 不能同时指定")
	}
	resolved, err := resolveSetupFile(file)
	if err != nil {
		return err
	}
	cfg, err := topology.Load(resolved)
	if err != nil {
		return err
	}
	backupPath := topology.BackupPathFor(cfg.Path())
	meta, exists, err := setupbackup.ReadMetadata(backupPath)
	if err != nil {
		return fmt.Errorf("读取本机备份文件 %s 失败：%w", backupPath, err)
	}
	if !exists {
		return fmt.Errorf("本机备份文件 %s 不存在（可在正常环境先执行 moox-cli setup backup 生成）", backupPath)
	}
	if fpErr := setupbackup.VerifyKeyFingerprint(meta, configcrypt.Default()); fpErr != nil {
		return fmt.Errorf("backup_key_mismatch: 本机备份 %s 与当前钥匙串指纹不符（%w）；请切回生成该备份的钥匙串后再恢复", backupPath, fpErr)
	}
	restoreSecrets := !channelsOnly
	restoreChannels := !secretsOnly
	if !yes {
		mode := "只补缺（overwrite=false）"
		if overwrite {
			mode = "覆盖已有条目（overwrite=true）"
		}
		return writePreview(cmd, map[string]any{
			"action":           "setup_restore",
			"path":             backupPath,
			"exported_at":      meta.ExportedAt,
			"overwrite":        overwrite,
			"restore_secrets":  restoreSecrets,
			"restore_channels": restoreChannels,
			"secret_count":     meta.Secrets.Count,
			"channel_count":    meta.NotificationChannels.Count,
			"note":             fmt.Sprintf("将从 %s 按「%s」恢复（备份含 %d 把密钥、%d 个通知渠道）；确认后加 --yes 执行", backupPath, mode, meta.Secrets.Count, meta.NotificationChannels.Count),
		})
	}
	gateway, err := openCommandGateway(cmd.Context(), file, cfg)
	if err != nil {
		return err
	}
	defer gateway.Close()

	result := map[string]any{
		"status":    "restored",
		"path":      backupPath,
		"overwrite": overwrite,
	}
	if restoreSecrets {
		secSummary, err := importBackupSecrets(cmd.Context(), gateway, backupPath, overwrite)
		if err != nil {
			return err
		}
		result["secrets"] = map[string]any{
			"created": secSummary.SecretsCreated,
			"updated": secSummary.SecretsUpdated,
			"skipped": secSummary.SecretsSkipped,
		}
	}
	if restoreChannels {
		chSummary, err := importBackupChannels(cmd.Context(), gateway, backupPath, overwrite)
		if err != nil {
			return err
		}
		result["channels"] = map[string]any{
			"created": chSummary.ChannelsCreated,
			"updated": chSummary.ChannelsUpdated,
			"skipped": chSummary.ChannelsSkipped,
		}
	}
	return writeSetupJSON(cmd, result)
}

func runSetupBackup(cmd *cobra.Command, deps setupDeps, file string, verify bool) error {
	deps = completeSetupDeps(deps)
	resolved, err := resolveSetupFile(file)
	if err != nil {
		return err
	}
	cfg, err := topology.Load(resolved)
	if err != nil {
		return err
	}
	backupPath := topology.BackupPathFor(cfg.Path())
	if err := checkControlInstalledForBackup(cmd.Context(), deps, cfg, backupPath); err != nil {
		return err
	}

	gateway, err := openCommandGateway(cmd.Context(), file, cfg)
	if err != nil {
		return err
	}
	defer gateway.Close()

	output, err := exportBackupToFile(cmd.Context(), gateway, backupPath)
	if err != nil {
		return err
	}
	if !verify {
		return writeSetupJSON(cmd, output)
	}

	verifyResult, err := verifyBackupFile(cmd.Context(), gateway, backupPath, output.ChannelCount)
	if err != nil {
		return err
	}
	output.Verify = verifyResult
	if err := writeSetupJSON(cmd, output); err != nil {
		return err
	}
	if verifyResult.Failed > 0 {
		return fmt.Errorf("备份验收失败：ImportSecrets 有 %d 条失败", verifyResult.Failed)
	}
	return nil
}

// checkControlInstalledForBackup 在手动备份连网关导出之前核对控制机是装好的状态（有完成标记）。
// 没装完或已清空时线上的密钥与告警渠道不全，导出来会盖掉本机之前的好备份；确认不了控制机状态时同样拒绝。
func checkControlInstalledForBackup(ctx context.Context, deps setupDeps, cfg *topology.Config, backupPath string) error {
	controlHost := cfg.ControlHost().Name
	reports, err := deps.scanDeployment(ctx, &setupSnapshot{Manifest: cfg}, deployscan.Options{Host: controlHost})
	if err != nil {
		return fmt.Errorf("backup_not_installed: 无法确认控制机 %s 已装完（%v），没有写备份 %s；排查控制机连接后重试", controlHost, err, backupPath)
	}
	if route := deployscan.RouteForControl(reports, controlHost); route != deployscan.RouteInstalled {
		return fmt.Errorf("backup_not_installed: 控制机 %s 不是装好的状态（%s），线上的密钥与告警渠道不全，没有写备份 %s；装完后再备份", controlHost, route, backupPath)
	}
	return nil
}

// exportBackupToFile 经已打开的操作员网关导出全部密钥与告警渠道，原子覆盖写入备份文件。
// 只在控制机是装好的状态时调用（手动备份先核对，清空前的自动备份只在已装好时导出）。
func exportBackupToFile(ctx context.Context, gateway gatewayclient.Invoker, backupPath string) (setupBackupOutput, error) {
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), true)
	if err != nil {
		return setupBackupOutput{}, fmt.Errorf("派生备份密钥失败：%w", err)
	}
	defer creds.Clear()

	secretRsp := &adminpb.ExportSecretsRsp{}
	if err := invokeSecretMgr(ctx, gateway, "ExportSecrets", &adminpb.ExportSecretsReq{Passphrase: creds.Passphrase()}, secretRsp, secretRsp.GetRetInfo); err != nil {
		return setupBackupOutput{}, err
	}
	channelRsp := &monitorpb.ExportNotificationChannelsRsp{}
	if err := invokeMonitor(ctx, gateway, "ExportNotificationChannels", &monitorpb.ExportNotificationChannelsReq{}, channelRsp, channelRsp.GetRetInfo); err != nil {
		return setupBackupOutput{}, err
	}

	channels := make([]setupbackup.Channel, 0, len(channelRsp.GetChannels()))
	for _, item := range channelRsp.GetChannels() {
		channels = append(channels, setupbackup.Channel{
			ChannelID:   item.GetChannelId(),
			ChannelType: item.GetChannelType(),
			WebhookURL:  item.GetWebhookUrl(),
			Secret:      item.GetSecret(),
			Purpose:     item.GetPurpose(),
			CreatedAt:   item.GetCreatedAt(),
		})
	}
	sealed, err := setupbackup.Seal(secretRsp.GetBundle(), int(secretRsp.GetCount()), channels, creds, time.Now())
	if err != nil {
		return setupBackupOutput{}, err
	}
	if err := setupbackup.WriteAtomic(backupPath, sealed); err != nil {
		return setupBackupOutput{}, err
	}
	return setupBackupOutput{
		Path:         backupPath,
		SecretCount:  int(secretRsp.GetCount()),
		ChannelCount: len(channels),
	}, nil
}

// defaultSetupPreviewBackup 只读查询当前线上的密钥与告警渠道条数，供卸载与全部覆盖预览展示。
// 密钥接口只列用户密钥（主机 SSH 凭据与 EventBus 令牌不在其中），条数与导出的迁移包一致。
// 不派生口令、不传输明文或密文迁移包。
func defaultSetupPreviewBackup(ctx context.Context, file string, snapshot *setupSnapshot) (int, int, error) {
	if snapshot == nil || snapshot.Manifest == nil {
		return 0, 0, fmt.Errorf("缺少拓扑配置")
	}
	gateway, err := openCommandGateway(ctx, file, snapshot.Manifest)
	if err != nil {
		return 0, 0, err
	}
	defer gateway.Close()
	return countBackupItems(ctx, gateway)
}

func countBackupItems(ctx context.Context, gateway gatewayclient.Invoker) (int, int, error) {
	seen := make(map[string]struct{})
	const pageSize = 200
	for page := uint32(1); ; page++ {
		rsp := &adminpb.ListSecretsRsp{}
		req := &adminpb.ListSecretsReq{Page: &commonpb.Page{Page: page, Size: pageSize}}
		if err := invokeSecretMgr(ctx, gateway, "ListSecrets", req, rsp, rsp.GetRetInfo); err != nil {
			return 0, 0, err
		}
		for _, item := range rsp.GetSecrets() {
			seen[item.GetSecretId()] = struct{}{}
		}
		if !rsp.GetPageResult().GetHasMore() || len(rsp.GetSecrets()) == 0 {
			break
		}
	}
	channelRsp := &monitorpb.ListNotificationChannelsRsp{}
	if err := invokeMonitor(ctx, gateway, "ListNotificationChannels", &monitorpb.ListNotificationChannelsReq{}, channelRsp, channelRsp.GetRetInfo); err != nil {
		return 0, 0, err
	}
	return len(seen), len(channelRsp.GetChannels()), nil
}

func defaultSetupBackupBeforeWipe(ctx context.Context, file string, snapshot *setupSnapshot, backupPath string) (setupBackupOutput, error) {
	if snapshot == nil || snapshot.Manifest == nil {
		return setupBackupOutput{}, fmt.Errorf("缺少拓扑配置")
	}
	gateway, err := openCommandGateway(ctx, file, snapshot.Manifest)
	if err != nil {
		return setupBackupOutput{}, err
	}
	defer gateway.Close()
	return exportBackupToFile(ctx, gateway, backupPath)
}

// findBackupToImport 找本机要导入的备份：完整安装时本机有 moox.backup 就导入；没有时返回跳过的摘要。
func findBackupToImport(file string, snapshot *setupSnapshot) (backupPath string, skipped *setupRestoreBackupSummary, err error) {
	if snapshot == nil || snapshot.Manifest == nil {
		return "", nil, fmt.Errorf("缺少拓扑配置")
	}
	backupPath = setupBackupPath(file, snapshot.Manifest)
	_, exists, err := setupbackup.ReadMetadata(backupPath)
	if err != nil {
		return "", nil, fmt.Errorf("读取本机备份文件 %s 失败：%w；不想导入这份备份就把它移走再重跑", backupPath, err)
	}
	if !exists {
		return backupPath, &setupRestoreBackupSummary{
			Status: "no_backup",
			Path:   backupPath,
			Note:   fmt.Sprintf("本机没有密钥与告警渠道备份文件（%s），安装完成后请到管理台录入交易所密钥和告警渠道", backupPath),
		}, nil
	}
	return backupPath, nil, nil
}

// defaultSetupRestoreBackupSecrets 在控制机 Admin 就绪后、部署其余主机之前，本机有备份就导入其中的密钥；
// overwrite 见 importBackupSecrets。导入不改备份文件，中途失败重跑幂等。
func defaultSetupRestoreBackupSecrets(ctx context.Context, file string, snapshot *setupSnapshot, overwrite bool) (*setupRestoreBackupSummary, error) {
	backupPath, skipped, err := findBackupToImport(file, snapshot)
	if err != nil || skipped != nil {
		return skipped, err
	}
	gateway, err := openCommandGateway(ctx, file, snapshot.Manifest)
	if err != nil {
		return nil, err
	}
	defer gateway.Close()
	return importBackupSecrets(ctx, gateway, backupPath, overwrite)
}

// defaultSetupRestoreBackupChannels 在全部组件就绪后、完整初始化之前，本机有备份就按地址导入其中的告警渠道；overwrite 见 importBackupChannels。
func defaultSetupRestoreBackupChannels(ctx context.Context, file string, snapshot *setupSnapshot, overwrite bool) (*setupRestoreBackupSummary, error) {
	backupPath, skipped, err := findBackupToImport(file, snapshot)
	if err != nil || skipped != nil {
		return skipped, err
	}
	gateway, err := openCommandGateway(ctx, file, snapshot.Manifest)
	if err != nil {
		return nil, err
	}
	defer gateway.Close()
	return importBackupChannels(ctx, gateway, backupPath, overwrite)
}

// openBackupForImport 读取、校验并用本机钥匙串密钥解开要导入的备份文件；调用方负责在用完后调用 creds.Clear()。
func openBackupForImport(backupPath string) (*setupbackup.Opened, *setupbackup.Credentials, error) {
	raw, err := setupbackup.ReadFile(backupPath)
	if err != nil {
		return nil, nil, err
	}
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), false)
	if err != nil {
		return nil, nil, fmt.Errorf("读取本机备份密钥失败：%w；不想导入这份备份就把 %s 移走再重跑", err, backupPath)
	}
	opened, err := setupbackup.Open(raw, creds)
	if err != nil {
		creds.Clear()
		return nil, nil, fmt.Errorf("解不开本机备份 %s：%w；不想导入这份备份就把它移走再重跑", backupPath, err)
	}
	return opened, creds, nil
}

// importBackupSecrets 解开本机备份，导入其中全部密钥（保留原密钥 ID）。
// overwrite 为 true（新装、--wipe 重装）时覆盖同 ID 的已有密钥，比如部署时生成的初始值；
// 为 false（--keep 续装）时同 ID 已存在就跳过：上一轮可能已导入过，用户随后又在管理台改过。
// 已知差别：续装时，上一轮导入后又在管理台删掉的密钥会被补回来。
func importBackupSecrets(ctx context.Context, gateway gatewayclient.Invoker, backupPath string, overwrite bool) (*setupRestoreBackupSummary, error) {
	opened, creds, err := openBackupForImport(backupPath)
	if err != nil {
		return nil, err
	}
	defer creds.Clear()

	secretRsp := &adminpb.ImportSecretsRsp{}
	secretReq := &adminpb.ImportSecretsReq{
		Bundle:     opened.File.Secrets.Bundle,
		Passphrase: creds.Passphrase(),
		Overwrite:  overwrite,
	}
	if err := invokeSecretMgr(ctx, gateway, "ImportSecrets", secretReq, secretRsp, secretRsp.GetRetInfo); err != nil {
		return nil, fmt.Errorf("导入密钥备份失败：%w", err)
	}
	if len(secretRsp.GetFailed()) > 0 {
		return nil, fmt.Errorf("导入密钥备份有 %d 条失败（为避免泄露明文不输出具体名称，请查看 Admin 日志）", len(secretRsp.GetFailed()))
	}
	return &setupRestoreBackupSummary{
		Status:         "secrets_imported",
		Path:           backupPath,
		SecretsCreated: secretRsp.GetCreated(),
		SecretsUpdated: secretRsp.GetUpdated(),
		SecretsSkipped: len(secretRsp.GetSkipped()),
		Note: fmt.Sprintf("已自动从备份恢复密钥（%s）；告警渠道将在全部组件就绪后导入",
			restoreCountsText(secretRsp.GetCreated(), secretRsp.GetUpdated(), len(secretRsp.GetSkipped()))),
	}, nil
}

// importBackupChannels 解开本机备份，按地址导入其中的告警渠道。
// overwrite 为 true（新装、--wipe 重装）时整批交给 Monitor 按地址幂等覆盖；
// 为 false（--keep 续装）时先列出 Monitor 里已有的渠道，地址已存在的跳过，只补缺。
// 已知差别：续装时，上一轮导入后又在管理台删掉的渠道会被补回来。
func importBackupChannels(ctx context.Context, gateway gatewayclient.Invoker, backupPath string, overwrite bool) (*setupRestoreBackupSummary, error) {
	opened, creds, err := openBackupForImport(backupPath)
	if err != nil {
		return nil, err
	}
	defer creds.Clear()

	existing := map[string]bool{}
	if !overwrite && len(opened.Channels) > 0 {
		listRsp := &monitorpb.ListNotificationChannelsRsp{}
		if err := invokeMonitor(ctx, gateway, "ListNotificationChannels", &monitorpb.ListNotificationChannelsReq{}, listRsp, listRsp.GetRetInfo); err != nil {
			return nil, fmt.Errorf("查询已有告警渠道失败：%w", err)
		}
		for _, ch := range listRsp.GetChannels() {
			existing[strings.TrimSpace(ch.GetWebhookUrl())] = true
		}
	}
	items := make([]*monitorpb.ImportNotificationChannel, 0, len(opened.Channels))
	channelsSkipped := 0
	for _, ch := range opened.Channels {
		if existing[strings.TrimSpace(ch.WebhookURL)] {
			channelsSkipped++
			continue
		}
		items = append(items, &monitorpb.ImportNotificationChannel{
			ChannelType: ch.ChannelType,
			WebhookUrl:  ch.WebhookURL,
			Secret:      ch.Secret,
			Purpose:     ch.Purpose,
		})
	}
	var channelsCreated, channelsUpdated int32
	if len(items) > 0 {
		channelRsp := &monitorpb.ImportNotificationChannelsRsp{}
		if err := invokeMonitor(ctx, gateway, "ImportNotificationChannels", &monitorpb.ImportNotificationChannelsReq{Channels: items}, channelRsp, channelRsp.GetRetInfo); err != nil {
			return nil, fmt.Errorf("导入告警渠道备份失败：%w", err)
		}
		channelsCreated = channelRsp.GetCreated()
		channelsUpdated = channelRsp.GetUpdated()
	}

	return &setupRestoreBackupSummary{
		Status:          "imported",
		Path:            backupPath,
		ChannelsCreated: channelsCreated,
		ChannelsUpdated: channelsUpdated,
		ChannelsSkipped: channelsSkipped,
		Note:            fmt.Sprintf("已自动从备份恢复告警渠道（%s）", restoreCountsText(channelsCreated, channelsUpdated, channelsSkipped)),
	}, nil
}

// previewWipeBackup 构造清空前备份的只读预览：线上不可达时不让预览失败，以便用户仍能拿到 digest 决定是否加 --no-backup。
// 控制机是装好的状态时，清空前重新导出并覆盖本机备份；没装好（没装完或已清空）或带 --no-backup 时，本机有备份就沿用、不覆盖。
// 沿用本机已有备份时核对当前钥匙串主密钥指纹，不符时在预览中明确标出。
func previewWipeBackup(ctx context.Context, deps setupDeps, file string, snapshot *setupSnapshot, route string, noBackup bool) setupBackupPreview {
	backupPath := setupBackupPath(file, snapshot.Manifest)
	meta, exists, err := setupbackup.ReadMetadata(backupPath)
	if err != nil {
		return setupBackupPreview{
			Status: "invalid_existing",
			Path:   backupPath,
			Error:  err.Error(),
			Note:   fmt.Sprintf("本机已有备份文件 %s 无法读取或格式损坏（%v），执行前请先处理该文件", backupPath, err),
		}
	}
	if exists && (noBackup || route != deployscan.RouteInstalled) {
		reason := "控制机没装好（没装完或已清空），清空前不重新导出"
		if noBackup {
			reason = "已指定 --no-backup，跳过在线备份"
		}
		if fpErr := setupbackup.VerifyKeyFingerprint(meta, configcrypt.Default()); fpErr != nil {
			return setupBackupPreview{
				Status:       "key_mismatch",
				Path:         backupPath,
				SecretCount:  meta.Secrets.Count,
				ChannelCount: meta.NotificationChannels.Count,
				ExportedAt:   meta.ExportedAt,
				Error:        fpErr.Error(),
				Note: fmt.Sprintf("%s，要沿用本机已有备份（%d 把密钥、%d 个告警渠道），但钥匙串指纹校验未通过（%v），执行清空前会拒绝继续；请切回生成该备份的钥匙串，或移走该备份文件后再试",
					reason, meta.Secrets.Count, meta.NotificationChannels.Count, fpErr),
			}
		}
		return setupBackupPreview{
			Status:       "reuse_existing",
			Path:         backupPath,
			SecretCount:  meta.Secrets.Count,
			ChannelCount: meta.NotificationChannels.Count,
			ExportedAt:   meta.ExportedAt,
			Note: fmt.Sprintf("%s，沿用本机已有备份（%d 把密钥、%d 个告警渠道），不会覆盖它，重装后自动导入",
				reason, meta.Secrets.Count, meta.NotificationChannels.Count),
		}
	}
	if noBackup {
		return setupBackupPreview{
			Status: "no_backup",
			Path:   backupPath,
			Note:   "已指定 --no-backup 且本机没有已有备份：清空前不备份，重装后需到管理台手动录入交易所密钥与告警渠道",
		}
	}
	// 控制机装好时照常导出并覆盖；没装好但本机没有备份时，导出线上已有的那些。
	secrets, channels, err := deps.previewBackup(ctx, file, snapshot)
	if err != nil {
		preview := setupBackupPreview{
			Status: "unavailable",
			Path:   backupPath,
			Error:  err.Error(),
			Note:   fmt.Sprintf("清空前自动备份暂时不可用（%v）；执行时会因备份失败而中止不清，确认跳过在线备份请加 --no-backup", err),
		}
		if exists {
			preview.SecretCount = meta.Secrets.Count
			preview.ChannelCount = meta.NotificationChannels.Count
			preview.ExportedAt = meta.ExportedAt
			if fpErr := setupbackup.VerifyKeyFingerprint(meta, configcrypt.Default()); fpErr != nil {
				preview.Note += fmt.Sprintf("（本机已有上一次备份含 %d 把密钥、%d 个告警渠道，但与当前钥匙串指纹不符：%v；带 --no-backup 也会在清空前被拒绝）",
					meta.Secrets.Count, meta.NotificationChannels.Count, fpErr)
			} else {
				preview.Note += fmt.Sprintf("（本机已有上一次备份含 %d 把密钥、%d 个告警渠道，带 --no-backup 卸载会沿用它，重装后自动导入）",
					meta.Secrets.Count, meta.NotificationChannels.Count)
			}
		}
		return preview
	}
	note := fmt.Sprintf("清空前将自动备份 %d 把密钥、%d 个告警渠道到 %s（交易账户与组合账户不纳入，重装后自动导入）", secrets, channels, backupPath)
	if exists {
		note += "；会覆盖本机已有的备份"
	}
	return setupBackupPreview{
		Status:       "will_backup",
		Path:         backupPath,
		SecretCount:  secrets,
		ChannelCount: channels,
		Note:         note,
	}
}

// previewRestoreBackup 在新安装预览里检查本机有没有要导入的备份：有 moox.backup 就会在安装中自动导入。
func previewRestoreBackup(file string, snapshot *setupSnapshot) setupBackupPreview {
	backupPath := setupBackupPath(file, snapshot.Manifest)
	meta, exists, err := setupbackup.ReadMetadata(backupPath)
	if err != nil {
		return setupBackupPreview{
			Status: "invalid_existing",
			Path:   backupPath,
			Error:  err.Error(),
			Note:   fmt.Sprintf("本机已有备份文件 %s 无法读取（%v），安装导入阶段将失败；不想导入就先把它移走", backupPath, err),
		}
	}
	if !exists {
		return setupBackupPreview{
			Status: "no_backup",
			Path:   backupPath,
			Note:   "本机没有备份，安装完成后请到管理台录入交易所密钥和告警渠道",
		}
	}
	if fpErr := setupbackup.VerifyKeyFingerprint(meta, configcrypt.Default()); fpErr != nil {
		return setupBackupPreview{
			Status:       "key_mismatch",
			Path:         backupPath,
			SecretCount:  meta.Secrets.Count,
			ChannelCount: meta.NotificationChannels.Count,
			ExportedAt:   meta.ExportedAt,
			Error:        fpErr.Error(),
			Note: fmt.Sprintf("本机备份（%d 把密钥、%d 个告警渠道）与当前钥匙串指纹不符（%v），安装导入阶段将失败；不想导入就先把它移走",
				meta.Secrets.Count, meta.NotificationChannels.Count, fpErr),
		}
	}
	return setupBackupPreview{
		Status:       "will_import",
		Path:         backupPath,
		SecretCount:  meta.Secrets.Count,
		ChannelCount: meta.NotificationChannels.Count,
		ExportedAt:   meta.ExportedAt,
		Note: fmt.Sprintf("本机有备份：控制机 Admin 就绪后先覆盖导入密钥（%d 把），全部组件就绪后再导入告警渠道（%d 个）；不想导入就先把它移走",
			meta.Secrets.Count, meta.NotificationChannels.Count),
	}
}

// prepareBackupBeforeWipe 在清空任何主机之前处理本机备份：
// 控制机是装好的状态时重新导出并覆盖 moox.backup；没装好（没装完或已清空）时本机有备份就沿用、不覆盖，没有才导出线上已有的；
// 带 --no-backup 时不导出，本机有备份就沿用。沿用前先核对当前钥匙串主密钥指纹，不符则立即报错、不清空任何主机。
func prepareBackupBeforeWipe(ctx context.Context, deps setupDeps, file string, snapshot *setupSnapshot, route string, plan deployscan.Plan, noBackup bool) (*setupWipeBackupSummary, error) {
	if len(plan.Hosts) == 0 {
		return nil, nil
	}
	backupPath := setupBackupPath(file, snapshot.Manifest)
	meta, exists, err := setupbackup.ReadMetadata(backupPath)
	if err != nil {
		return nil, fmt.Errorf("backup_invalid: 读取本机备份文件 %s 失败：%w；没有清空任何主机", backupPath, err)
	}
	if exists && (noBackup || route != deployscan.RouteInstalled) {
		if fpErr := setupbackup.VerifyKeyFingerprint(meta, configcrypt.Default()); fpErr != nil {
			return nil, fmt.Errorf("backup_key_mismatch: 本机已有备份 %s 无法用当前钥匙串解密（%w）；没有清空任何主机。请切回生成该备份的钥匙串，或移走该备份文件后重试", backupPath, fpErr)
		}
		note := "控制机没装好，沿用本机已有备份、不覆盖它，重装后自动导入"
		if noBackup {
			note = "已跳过在线备份，沿用本机已有备份，重装后自动导入"
		}
		return &setupWipeBackupSummary{
			Status:       "reused_existing",
			Path:         backupPath,
			SecretCount:  meta.Secrets.Count,
			ChannelCount: meta.NotificationChannels.Count,
			Note:         note,
		}, nil
	}
	if noBackup {
		return &setupWipeBackupSummary{
			Status: "skipped",
			Path:   backupPath,
			Note:   "已指定 --no-backup 且本机没有已有备份，清空前未备份",
		}, nil
	}
	out, err := deps.backupBeforeWipe(ctx, file, snapshot, backupPath)
	if err != nil {
		return nil, fmt.Errorf("backup_failed: 清空前自动备份失败：%w。没有清空任何主机；修好后重试，或加 --no-backup 跳过在线备份（本机已有备份会被沿用，重装后自动导入）", err)
	}
	return &setupWipeBackupSummary{
		Status:       "backed_up",
		Path:         out.Path,
		SecretCount:  out.SecretCount,
		ChannelCount: out.ChannelCount,
		Note:         fmt.Sprintf("已备份 %d 把密钥、%d 个告警渠道，重装后自动导入", out.SecretCount, out.ChannelCount),
	}, nil
}

func verifyBackupFile(ctx context.Context, gateway gatewayclient.Invoker, backupPath string, expectedChannels int) (*setupBackupVerifyOutput, error) {
	raw, err := setupbackup.ReadFile(backupPath)
	if err != nil {
		return nil, err
	}
	creds, err := setupbackup.DeriveCredentials(configcrypt.Default(), false)
	if err != nil {
		return nil, fmt.Errorf("校验备份时读取本机密钥失败：%w", err)
	}
	defer creds.Clear()

	opened, err := setupbackup.Open(raw, creds)
	if err != nil {
		return nil, err
	}
	if len(opened.Channels) != expectedChannels {
		return nil, fmt.Errorf("备份校验失败：读回渠道条数为 %d，与刚导出的 %d 不一致", len(opened.Channels), expectedChannels)
	}
	importRsp := &adminpb.ImportSecretsRsp{}
	req := &adminpb.ImportSecretsReq{
		Bundle:     opened.File.Secrets.Bundle,
		Passphrase: creds.Passphrase(),
		Overwrite:  false,
	}
	if err := invokeSecretMgr(ctx, gateway, "ImportSecrets", req, importRsp, importRsp.GetRetInfo); err != nil {
		return nil, err
	}
	return &setupBackupVerifyOutput{
		ChannelCount: len(opened.Channels),
		Created:      importRsp.GetCreated(),
		Updated:      importRsp.GetUpdated(),
		Skipped:      len(importRsp.GetSkipped()),
		Failed:       len(importRsp.GetFailed()),
	}, nil
}

// invokeSecretMgr 调用一个 SecretMgr 方法并检查业务返回码；错误信息不含口令与迁移包内容。
func invokeSecretMgr(ctx context.Context, gateway gatewayclient.Invoker, method string, req, rsp any, ret func() *commonpb.RetInfo) error {
	if err := gateway.Invoke(ctx, secretMgrSvc, method, req, rsp); err != nil {
		return fmt.Errorf("secret %s: %w", method, err)
	}
	if info := ret(); info.GetCode() != commonpb.ErrorCode_SUCCESS {
		return fmt.Errorf("secret %s: %s %s", method, info.GetCode(), info.GetMsg())
	}
	return nil
}
