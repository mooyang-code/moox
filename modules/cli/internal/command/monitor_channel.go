package command

import (
	"context"
	"io"
	"net/url"
	"strings"

	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/spf13/cobra"
)

type maskedNotificationChannel struct {
	ChannelID        string `json:"channel_id"`
	ChannelType      string `json:"channel_type"`
	WebhookURLMasked string `json:"webhook_url_masked"`
	Purpose          string `json:"purpose"`
	HasSecret        bool   `json:"has_secret"`
	CreatedAt        int64  `json:"created_at"`
}

// maskWebhookURL 对通知渠道 Webhook URL 脱敏：剥离 userinfo、完整路径与查询串中的令牌，
// 仅保留协议与主机名（以及长路径/令牌末尾 4 位便于区分），异常 URL 一律返回 "***"。
func maskWebhookURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "***"
	}
	tail := parsed.Path
	if parsed.RawQuery != "" {
		tail += "?" + parsed.RawQuery
	}
	if parsed.Fragment != "" {
		tail += "#" + parsed.Fragment
	}
	base := parsed.Scheme + "://" + parsed.Host
	if len(tail) >= 16 {
		return base + "/****" + tail[len(tail)-4:]
	}
	return base + "/***"
}

func runMonitorChannelList(ctx context.Context, out io.Writer, file string) error {
	gateway, err := openCommandGateway(ctx, file, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()
	rsp := &monitorpb.ListNotificationChannelsRsp{}
	if err := invokeMonitor(ctx, gateway, "ListNotificationChannels", &monitorpb.ListNotificationChannelsReq{}, rsp, rsp.GetRetInfo); err != nil {
		return err
	}
	channels := make([]maskedNotificationChannel, 0, len(rsp.GetChannels()))
	for _, ch := range rsp.GetChannels() {
		channels = append(channels, maskedNotificationChannel{
			ChannelID:        ch.GetChannelId(),
			ChannelType:      ch.GetChannelType(),
			WebhookURLMasked: maskWebhookURL(ch.GetWebhookUrl()),
			Purpose:          ch.GetPurpose(),
			HasSecret:        ch.GetHasSecret(),
			CreatedAt:        ch.GetCreatedAt(),
		})
	}
	return printJSON(out, map[string]any{"channels": channels})
}

func newMonitorChannelCommand() *cobra.Command {
	channelCmd := &cobra.Command{
		Use:   "channel",
		Short: "告警通知渠道：只读查看脱敏列表，或打开管理台配置渠道",
	}
	listCmd := &cobra.Command{
		Use:          "list",
		Short:        "列出已配置的告警通知渠道（Webhook 地址已脱敏，不含签名密钥）",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMonitorChannelList(cmd.Context(), cmd.OutOrStdout(), monitorFlags.File)
		},
	}
	var printOnly bool
	openCmd := &cobra.Command{
		Use:          "open",
		Short:        "在系统默认浏览器中打开管理台「资源与运维 › 监控告警」配置通知渠道",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runConsoleOpen(cmd, monitorFlags.File, "monitor", printOnly)
		},
	}
	openCmd.Flags().BoolVar(&printOnly, "print-only", false, "仅输出目标页面 URL，不调用系统浏览器")
	channelCmd.AddCommand(listCmd, openCmd)
	return channelCmd
}

func init() {
	monitorCmd.AddCommand(newMonitorChannelCommand())
}
