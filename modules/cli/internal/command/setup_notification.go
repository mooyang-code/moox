package command

import (
	"context"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
)

const monitorService = "trpc.moox.monitor.MonitorMgr"

// 告警通知渠道以管理台「资源与运维 › 监控告警」为准。setup init 检查 Monitor 里的渠道数量：
// 一条渠道都没有且秘密文件填了 [notification]（配置页「告警渠道」一步）时，把它作为初始渠道写入；
// 已有渠道（例如备份恢复过）就不写，改秘密文件里的值也不会同步。没有记录“写过没有”：用户在管理台删光渠道后
// 再单独跑 setup init，仍会写回；要彻底不用，把秘密文件里的 [notification] 清空。
// 仍然没有可接收故障告警的渠道时给出明确提醒。
const (
	notificationConfigured = "configured" // Monitor 已有至少一个告警渠道
	notificationEmpty      = "empty"      // Monitor 尚未配置任何告警渠道
)

// setupNotificationSummary 是 setup init 检查告警渠道数量的结果，不含任何 Webhook 地址或密钥。
type setupNotificationSummary struct {
	Status   string `json:"status"`
	Existing int    `json:"existing"`
	// Seeded 为 true 表示这次把秘密文件里的初始渠道写进了 Monitor。
	Seeded  bool   `json:"seeded,omitempty"`
	Warning string `json:"warning,omitempty"`
}

// checkSetupNotificationChannels 查询 Monitor 里的告警渠道数；Monitor 一条渠道都没有且 seed 填了地址时先写入这条初始渠道，
// 仍没有可接收故障告警的渠道时返回提醒文案。输出与错误里都不含地址和密钥。
func checkSetupNotificationChannels(ctx context.Context, gateway gatewayclient.Invoker, monitorURL string, seed topology.Notification) (*setupNotificationSummary, error) {
	listed := &monitorpb.ListNotificationChannelsRsp{}
	if err := invokeMonitor(ctx, gateway, "ListNotificationChannels", &monitorpb.ListNotificationChannelsReq{}, listed, listed.GetRetInfo); err != nil {
		return nil, err
	}
	seeded := false
	if len(listed.GetChannels()) == 0 && seed.Configured() {
		imported := &monitorpb.ImportNotificationChannelsRsp{}
		req := &monitorpb.ImportNotificationChannelsReq{Channels: []*monitorpb.ImportNotificationChannel{{
			ChannelType: seed.ChannelType, WebhookUrl: seed.WebhookURL, Secret: seed.Secret, Purpose: "all",
		}}}
		// 初始渠道是可选项：写入失败不拦安装，只在提醒里说明原因，请用户到管理台添加。
		if err := invokeMonitor(ctx, gateway, "ImportNotificationChannels", req, imported, imported.GetRetInfo); err != nil {
			return &setupNotificationSummary{
				Status:  notificationEmpty,
				Warning: fmt.Sprintf("秘密文件里的初始告警渠道没能写入（%v），系统异常时不会推送通知；请打开管理台「资源与运维 › 监控告警」添加：%s", err, monitorURL),
			}, nil
		}
		seeded = true
	}
	// 只统计可接收故障告警的渠道（alert 或 all），排除仅收资产日报的 digest 渠道。
	existing := 0
	for _, ch := range listed.GetChannels() {
		if !strings.EqualFold(strings.TrimSpace(ch.GetPurpose()), "digest") {
			existing++
		}
	}
	if seeded {
		return &setupNotificationSummary{Status: notificationConfigured, Existing: 1, Seeded: true}, nil
	}
	if existing > 0 {
		return &setupNotificationSummary{Status: notificationConfigured, Existing: existing}, nil
	}
	return &setupNotificationSummary{
		Status:  notificationEmpty,
		Warning: fmt.Sprintf("尚未配置告警通知渠道，系统异常时不会推送通知；请打开管理台「资源与运维 › 监控告警」添加：%s", monitorURL),
	}, nil
}

// defaultSetupCheckNotification 检查 Monitor 是否已配置告警渠道。
func defaultSetupCheckNotification(ctx context.Context, snapshot *setupSnapshot) (*setupNotificationSummary, error) {
	if snapshot == nil {
		return nil, fmt.Errorf("notification: setup configuration is missing")
	}
	gateway, err := openCommandGateway(ctx, "", snapshot.Manifest)
	if err != nil {
		return nil, fmt.Errorf("notification: open gateway: %w", err)
	}
	defer gateway.Close()
	monitorURL := ""
	if console := describeSetupConsoleLinks(snapshot); console != nil {
		monitorURL = console.MonitorURL
	}
	return checkSetupNotificationChannels(ctx, gateway, monitorURL, snapshot.Secrets.Notification)
}

// invokeMonitor 调用一个 Monitor 方法并检查业务返回码；错误信息不含请求内容（可能有 Webhook）。
func invokeMonitor(ctx context.Context, gateway gatewayclient.Invoker, method string, req, rsp any, ret func() *commonpb.RetInfo) error {
	if err := gateway.Invoke(ctx, monitorService, method, req, rsp); err != nil {
		return fmt.Errorf("monitor %s: %w", method, err)
	}
	if info := ret(); info.GetCode() != commonpb.ErrorCode_SUCCESS {
		return fmt.Errorf("monitor %s: %s %s", method, info.GetCode(), info.GetMsg())
	}
	return nil
}
