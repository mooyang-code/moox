package command

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaskWebhookURLHidesTokensAndCredentials(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=12345678-abcd-efgh-9999-abcdef011a2b", "https://qyapi.weixin.qq.com/****1a2b"},
		{"https://open.feishu.cn/open-apis/bot/v2/hook/secret-token-9876", "https://open.feishu.cn/****9876"},
		{"https://user:superpass@hooks.example.com/short", "https://hooks.example.com/***"},
		{"not-a-url", "***"},
		{"javascript:alert(1)", "***"},
		{"", ""},
	}
	for _, tc := range cases {
		got := maskWebhookURL(tc.raw)
		assert.Equal(t, tc.want, got, tc.raw)
		assert.NotContains(t, got, "superpass")
		assert.NotContains(t, got, "12345678")
		assert.NotContains(t, got, "secret-token")
	}
}

func TestMonitorChannelListMasksAllWebhookTokens(t *testing.T) {
	gateway := &fakeBackupGateway{
		listChannels: []*monitorpb.NotificationChannel{
			{
				ChannelId:   "ch-wecom",
				ChannelType: "wecom",
				WebhookUrl:  "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=SUPER-SECRET-TOKEN-9f8e",
				Purpose:     "alert",
				HasSecret:   true,
				CreatedAt:   1765000000000,
			},
			{
				ChannelId:   "ch-bad",
				ChannelType: "webhook",
				WebhookUrl:  "bad://broken-token-xyz",
				Purpose:     "digest",
				HasSecret:   false,
				CreatedAt:   1765000001000,
			},
		},
	}
	previous := openCommandGateway
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gateway, nil }
	t.Cleanup(func() { openCommandGateway = previous })

	cmd := newMonitorChannelCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"list"})
	cmd.SetContext(context.Background())
	require.NoError(t, cmd.Execute())

	// 强安全断言：原始 Webhook token 片段绝不可出现在 stdout 或 stderr 中
	combined := stdout.String() + stderr.String()
	assert.NotContains(t, combined, "SUPER-SECRET-TOKEN")
	assert.NotContains(t, combined, "broken-token-xyz")

	var decoded struct {
		Channels []maskedNotificationChannel `json:"channels"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &decoded), stdout.String())
	require.Len(t, decoded.Channels, 2)
	assert.Equal(t, "ch-wecom", decoded.Channels[0].ChannelID)
	assert.Equal(t, "https://qyapi.weixin.qq.com/****9f8e", decoded.Channels[0].WebhookURLMasked)
	assert.Equal(t, "alert", decoded.Channels[0].Purpose)
	assert.True(t, decoded.Channels[0].HasSecret)
	assert.Equal(t, int64(1765000000000), decoded.Channels[0].CreatedAt)
	assert.Equal(t, "***", decoded.Channels[1].WebhookURLMasked)
}
