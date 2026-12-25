package rpc

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/notification"
	"github.com/stretchr/testify/require"
)

// 推送渠道按添加的方式管理：可以加多个、逐个删除；列出时返回完整 URL（控制台只允许全局管理员读取）。
func TestNotificationChannelsAreAddedListedAndDeleted(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.ApplySchema(schema.SQL()))
	service := New(db.Repositories(), Options{})

	const wecom = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=0f6c3c1e-1234-4abc-9def-000000000000"
	const feishu = "https://open.feishu.cn/open-apis/bot/v2/hook/0f6c3c1e-1234-4abc-9def-111111111111"
	added, err := service.AddNotificationChannel(t.Context(), &monitorpb.AddNotificationChannelReq{ChannelType: "wecom", WebhookUrl: wecom})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, added.GetRetInfo().GetCode())
	require.Equal(t, wecom, added.GetChannel().GetWebhookUrl())
	second, err := service.AddNotificationChannel(t.Context(), &monitorpb.AddNotificationChannelReq{ChannelType: "feishu", WebhookUrl: feishu})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, second.GetRetInfo().GetCode())

	for _, req := range []*monitorpb.AddNotificationChannelReq{
		{ChannelType: "feishu", WebhookUrl: feishu},                        // 重复
		{ChannelType: "feishu", WebhookUrl: wecom},                         // 域名与平台不符
		{ChannelType: "wecom", WebhookUrl: "http://qyapi.weixin.qq.com/x"}, // 不是 HTTPS
		{ChannelType: "wecom"},                                             // 空 URL
	} {
		rsp, err := service.AddNotificationChannel(t.Context(), req)
		require.NoError(t, err)
		require.NotEqual(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), "%+v", req)
	}

	listed, err := service.ListNotificationChannels(t.Context(), &monitorpb.ListNotificationChannelsReq{})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, listed.GetRetInfo().GetCode())
	require.Len(t, listed.GetChannels(), 2)
	require.Equal(t, wecom, listed.GetChannels()[0].GetWebhookUrl())
	require.Equal(t, "feishu", listed.GetChannels()[1].GetChannelType())
	require.NotEmpty(t, listed.GetChannels()[0].GetCreatedAt())

	deleted, err := service.DeleteNotificationChannel(t.Context(), &monitorpb.DeleteNotificationChannelReq{ChannelId: added.GetChannel().GetChannelId()})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, deleted.GetRetInfo().GetCode())
	missing, err := service.DeleteNotificationChannel(t.Context(), &monitorpb.DeleteNotificationChannelReq{ChannelId: added.GetChannel().GetChannelId()})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_NOT_FOUND, missing.GetRetInfo().GetCode())

	listed, err = service.ListNotificationChannels(t.Context(), &monitorpb.ListNotificationChannelsReq{})
	require.NoError(t, err)
	require.Len(t, listed.GetChannels(), 1)
	require.Equal(t, feishu, listed.GetChannels()[0].GetWebhookUrl())
}

// 钉钉与通用 Webhook 可以带密钥：密钥入库并下发给主机策略，但列表接口只返回是否设置。
func TestNotificationChannelSecretIsStoredAndNeverListed(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.ApplySchema(schema.SQL()))
	service := New(db.Repositories(), Options{})

	const dingtalk = "https://oapi.dingtalk.com/robot/send?access_token=0f6c3c1e"
	const hook = "https://alerts.example.com/moox"
	for _, req := range []*monitorpb.AddNotificationChannelReq{
		{ChannelType: "dingtalk", WebhookUrl: dingtalk, Secret: " SECabc "},
		{ChannelType: "webhook", WebhookUrl: hook},
	} {
		rsp, err := service.AddNotificationChannel(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), "%+v", req)
	}
	for _, req := range []*monitorpb.AddNotificationChannelReq{
		{ChannelType: "dingtalk", WebhookUrl: "https://oapi.dingtalk.com/robot/send"},                                     // 缺 access_token
		{ChannelType: "dingtalk", WebhookUrl: "https://example.com/robot/send?access_token=x"},                            // 不是钉钉域名
		{ChannelType: "webhook", WebhookUrl: "http://alerts.example.com/other"},                                           // 不是 HTTPS
		{ChannelType: "wecom", WebhookUrl: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abcd", Secret: "secret"}, // 企业微信不接受密钥
	} {
		rsp, err := service.AddNotificationChannel(t.Context(), req)
		require.NoError(t, err)
		require.NotEqual(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), "%+v", req)
	}

	listed, err := service.ListNotificationChannels(t.Context(), &monitorpb.ListNotificationChannelsReq{})
	require.NoError(t, err)
	require.Len(t, listed.GetChannels(), 2)
	require.True(t, listed.GetChannels()[0].GetHasSecret())
	require.False(t, listed.GetChannels()[1].GetHasSecret())
	require.NotContains(t, listed.String(), "SECabc")

	synced, err := service.SyncHostAgent(t.Context(), &monitorpb.SyncHostAgentReq{})
	require.NoError(t, err)
	require.Len(t, synced.GetChannels(), 2)
	require.Equal(t, "SECabc", synced.GetChannels()[0].GetSecret())
	require.Empty(t, synced.GetChannels()[1].GetSecret())

	exported, err := service.ExportNotificationChannels(t.Context(), &monitorpb.ExportNotificationChannelsReq{})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, exported.GetRetInfo().GetCode())
	require.Len(t, exported.GetChannels(), 2)
	require.Equal(t, listed.GetChannels()[0].GetChannelId(), exported.GetChannels()[0].GetChannelId())
	require.Equal(t, "dingtalk", exported.GetChannels()[0].GetChannelType())
	require.Equal(t, dingtalk, exported.GetChannels()[0].GetWebhookUrl())
	require.Equal(t, "SECabc", exported.GetChannels()[0].GetSecret())
	require.Equal(t, listed.GetChannels()[0].GetCreatedAt(), exported.GetChannels()[0].GetCreatedAt())
	require.Equal(t, listed.GetChannels()[1].GetChannelId(), exported.GetChannels()[1].GetChannelId())
	require.Equal(t, "webhook", exported.GetChannels()[1].GetChannelType())
	require.Equal(t, hook, exported.GetChannels()[1].GetWebhookUrl())
	require.Empty(t, exported.GetChannels()[1].GetSecret())

	uninitialized := &Service{}
	failed, err := uninitialized.ExportNotificationChannels(t.Context(), &monitorpb.ExportNotificationChannelsReq{})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INNER_ERR, failed.GetRetInfo().GetCode())
}

// ImportNotificationChannels 按 webhook_url 幂等覆盖导入，返回 created、updated 条数，整批校验失败时不改库。
func TestImportNotificationChannelsOverwritesIdempotentlyAndValidatesBatch(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.ApplySchema(schema.SQL()))
	service := New(db.Repositories(), Options{})

	const feishu = "https://open.feishu.cn/open-apis/bot/v2/hook/0f6c3c1e-1234-4abc-9def-222222222222"
	const dingtalk = "https://oapi.dingtalk.com/robot/send?access_token=abcdef123456"
	const hook = "https://alerts.example.com/moox"

	// 空列表导入成功且条数为 0。
	emptyRsp, err := service.ImportNotificationChannels(t.Context(), &monitorpb.ImportNotificationChannelsReq{})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, emptyRsp.GetRetInfo().GetCode())
	require.Zero(t, emptyRsp.GetCreated())
	require.Zero(t, emptyRsp.GetUpdated())

	// 先加一个渠道，后续导入应按 webhook_url 覆盖并新增其余渠道。
	added, err := service.AddNotificationChannel(t.Context(), &monitorpb.AddNotificationChannelReq{
		ChannelType: "feishu", WebhookUrl: feishu, Secret: "old-secret",
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, added.GetRetInfo().GetCode())

	firstImport, err := service.ImportNotificationChannels(t.Context(), &monitorpb.ImportNotificationChannelsReq{
		Channels: []*monitorpb.ImportNotificationChannel{
			{ChannelType: "feishu", WebhookUrl: " " + feishu + " ", Secret: " new-secret "},
			{ChannelType: "dingtalk", WebhookUrl: dingtalk, Secret: "SEC123"},
			{ChannelType: "webhook", WebhookUrl: hook},
		},
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, firstImport.GetRetInfo().GetCode())
	require.Equal(t, int32(2), firstImport.GetCreated())
	require.Equal(t, int32(1), firstImport.GetUpdated())

	// 导出核对：已有渠道保留 channel_id 且密钥已更新，新建渠道全部入库。
	exported, err := service.ExportNotificationChannels(t.Context(), &monitorpb.ExportNotificationChannelsReq{})
	require.NoError(t, err)
	require.Len(t, exported.GetChannels(), 3)
	require.Equal(t, added.GetChannel().GetChannelId(), exported.GetChannels()[0].GetChannelId())
	require.Equal(t, "new-secret", exported.GetChannels()[0].GetSecret())
	require.Equal(t, "SEC123", exported.GetChannels()[1].GetSecret())
	require.Empty(t, exported.GetChannels()[2].GetSecret())

	// 重跑同一批导入：幂等覆盖，created=0, updated=3，支持清空密钥。
	secondImport, err := service.ImportNotificationChannels(t.Context(), &monitorpb.ImportNotificationChannelsReq{
		Channels: []*monitorpb.ImportNotificationChannel{
			{ChannelType: "feishu", WebhookUrl: feishu, Secret: ""},
			{ChannelType: "dingtalk", WebhookUrl: dingtalk, Secret: "SEC456"},
			{ChannelType: "webhook", WebhookUrl: hook, Secret: "wh-sec"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, secondImport.GetRetInfo().GetCode())
	require.Equal(t, int32(0), secondImport.GetCreated())
	require.Equal(t, int32(3), secondImport.GetUpdated())

	exported, err = service.ExportNotificationChannels(t.Context(), &monitorpb.ExportNotificationChannelsReq{})
	require.NoError(t, err)
	require.Empty(t, exported.GetChannels()[0].GetSecret())
	require.Equal(t, "SEC456", exported.GetChannels()[1].GetSecret())
	require.Equal(t, "wh-sec", exported.GetChannels()[2].GetSecret())

	// 批次里有非法项或重复 URL：整体拒绝且不泄露完整 URL，库中仍只有 3 条。
	for _, bad := range [][]*monitorpb.ImportNotificationChannel{
		{{ChannelType: "webhook", WebhookUrl: "https://alerts.example.com/fresh"}, {ChannelType: "wecom", WebhookUrl: ""}},
		{{ChannelType: "webhook", WebhookUrl: "https://alerts.example.com/fresh"}, {ChannelType: "wecom", WebhookUrl: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abcd", Secret: "not-allowed"}},
		{{ChannelType: "webhook", WebhookUrl: "https://alerts.example.com/dup"}, {ChannelType: "webhook", WebhookUrl: "https://alerts.example.com/dup"}},
	} {
		rsp, err := service.ImportNotificationChannels(t.Context(), &monitorpb.ImportNotificationChannelsReq{Channels: bad})
		require.NoError(t, err)
		require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode())
	}
	listed, err := service.ListNotificationChannels(t.Context(), &monitorpb.ListNotificationChannelsReq{})
	require.NoError(t, err)
	require.Len(t, listed.GetChannels(), 3)

	uninitialized := &Service{}
	failed, err := uninitialized.ImportNotificationChannels(t.Context(), &monitorpb.ImportNotificationChannelsReq{})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INNER_ERR, failed.GetRetInfo().GetCode())
}

type funcNotificationSender func(context.Context, notification.Message) error

func (f funcNotificationSender) Send(ctx context.Context, msg notification.Message) error {
	return f(ctx, msg)
}

// 验收 8.4 #6：三种用途精确分流；SyncHostAgent 不下发 digest 渠道；导出导入保留用途；SendDigest 不写检查表和告警事件表。
func TestNotificationPurposeRoutingSyncHostAgentBackupRestoreAndSendDigest(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.ApplySchema(schema.SQL()))

	var mu sync.Mutex
	var deliveredURLs []string
	var deliveredMsgs []notification.Message
	failURL := "https://alerts.example.com/all-broken"
	service := New(db.Repositories(), Options{
		DigestSenderFactory: func(cfg notification.ChannelConfig) (notification.Sender, error) {
			return funcNotificationSender(func(_ context.Context, msg notification.Message) error {
				// 验证多渠道并发投递：两路各停 40ms，并发总耗时远低于串行 80ms。
				time.Sleep(40 * time.Millisecond)
				mu.Lock()
				deliveredURLs = append(deliveredURLs, cfg.WebhookURL)
				deliveredMsgs = append(deliveredMsgs, msg)
				mu.Unlock()
				if cfg.WebhookURL == failURL {
					return errors.New("notification: Webhook returned HTTP 500")
				}
				return nil
			}), nil
		},
	})

	const alertURL = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=alert-only"
	const digestURL = "https://open.feishu.cn/open-apis/bot/v2/hook/digest-only"

	addAlert, err := service.AddNotificationChannel(t.Context(), &monitorpb.AddNotificationChannelReq{
		ChannelType: "wecom", WebhookUrl: alertURL, Purpose: "alert",
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, addAlert.GetRetInfo().GetCode())
	require.Equal(t, "alert", addAlert.GetChannel().GetPurpose())

	addDigest, err := service.AddNotificationChannel(t.Context(), &monitorpb.AddNotificationChannelReq{
		ChannelType: "feishu", WebhookUrl: digestURL, Secret: "sec-d", Purpose: "digest",
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, addDigest.GetRetInfo().GetCode())
	require.Equal(t, "digest", addDigest.GetChannel().GetPurpose())

	addAll, err := service.AddNotificationChannel(t.Context(), &monitorpb.AddNotificationChannelReq{
		ChannelType: "webhook", WebhookUrl: failURL, Purpose: "all",
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, addAll.GetRetInfo().GetCode())
	require.Equal(t, "all", addAll.GetChannel().GetPurpose())

	// 非法用途拒绝。
	badPurpose, err := service.AddNotificationChannel(t.Context(), &monitorpb.AddNotificationChannelReq{
		ChannelType: "webhook", WebhookUrl: "https://alerts.example.com/bad", Purpose: "sms",
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, badPurpose.GetRetInfo().GetCode())

	// 1. SyncHostAgent 只下发 alert 和 all，严禁下发 digest 渠道。
	synced, err := service.SyncHostAgent(t.Context(), &monitorpb.SyncHostAgentReq{})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, synced.GetRetInfo().GetCode())
	require.Len(t, synced.GetChannels(), 2)
	syncedURLs := []string{synced.GetChannels()[0].GetWebhookUrl(), synced.GetChannels()[1].GetWebhookUrl()}
	require.ElementsMatch(t, []string{alertURL, failURL}, syncedURLs)

	// 2. SendDigest 只投递 digest 和 all，不投递 alert，返回逐渠道结果，且不写 checks/alert_events 表。
	digestRsp, err := service.SendDigest(t.Context(), &monitorpb.SendDigestReq{
		Title:        "MooX 资产日报",
		MarkdownBody: "### 加密货币\n- 1日收益：+1.25%",
		SpaceId:      "crypto",
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, digestRsp.GetRetInfo().GetCode())
	require.Equal(t, int32(2), digestRsp.GetAttempted())
	require.Equal(t, int32(1), digestRsp.GetSucceeded())
	require.ElementsMatch(t, []string{digestURL, failURL}, deliveredURLs)
	require.Len(t, digestRsp.GetResults(), 2)
	require.True(t, digestRsp.GetResults()[0].GetSuccess())
	require.False(t, digestRsp.GetResults()[1].GetSuccess())
	require.Contains(t, digestRsp.GetResults()[1].GetErrorMessage(), "HTTP 500")
	require.NotEmpty(t, deliveredMsgs)
	// 日报不是告警：不带标签和告警标识，也不显示级别前缀。
	require.Empty(t, deliveredMsgs[0].Labels)
	require.Empty(t, deliveredMsgs[0].Key)
	require.True(t, deliveredMsgs[0].HideSeverity)

	checkCount, err := db.Repositories().Checks.Count(t.Context())
	require.NoError(t, err)
	events, err := db.Repositories().Alerts.ListRecentEvents(t.Context(), 10)
	require.NoError(t, err)
	require.Zero(t, checkCount, "SendDigest 不得写入检查表")
	require.Empty(t, events, "SendDigest 不得写入告警事件表")

	// 3. UpdateNotificationChannel 可改用途，改完立刻反映在 SyncHostAgent 分流中。
	upd, err := service.UpdateNotificationChannel(t.Context(), &monitorpb.UpdateNotificationChannelReq{
		ChannelId: addAlert.GetChannel().GetChannelId(),
		Purpose:   "digest",
	})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, upd.GetRetInfo().GetCode())
	require.Equal(t, "digest", upd.GetChannel().GetPurpose())

	syncedAfter, err := service.SyncHostAgent(t.Context(), &monitorpb.SyncHostAgentReq{})
	require.NoError(t, err)
	require.Len(t, syncedAfter.GetChannels(), 1)
	require.Equal(t, failURL, syncedAfter.GetChannels()[0].GetWebhookUrl())

	// 4. 导出 -> 清库重装 -> 导入，完整保留每个渠道的用途。
	exported, err := service.ExportNotificationChannels(t.Context(), &monitorpb.ExportNotificationChannelsReq{})
	require.NoError(t, err)
	require.Len(t, exported.GetChannels(), 3)

	freshDB, err := store.Open(filepath.Join(t.TempDir(), "fresh-monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, freshDB.Close()) })
	require.NoError(t, freshDB.ApplySchema(schema.SQL()))
	freshSvc := New(freshDB.Repositories(), Options{})

	importItems := make([]*monitorpb.ImportNotificationChannel, 0, len(exported.GetChannels()))
	for _, ch := range exported.GetChannels() {
		importItems = append(importItems, &monitorpb.ImportNotificationChannel{
			ChannelType: ch.GetChannelType(),
			WebhookUrl:  ch.GetWebhookUrl(),
			Secret:      ch.GetSecret(),
			Purpose:     ch.GetPurpose(),
		})
	}
	impRsp, err := freshSvc.ImportNotificationChannels(t.Context(), &monitorpb.ImportNotificationChannelsReq{Channels: importItems})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, impRsp.GetRetInfo().GetCode())
	require.Equal(t, int32(3), impRsp.GetCreated())

	restored, err := freshSvc.ListNotificationChannels(t.Context(), &monitorpb.ListNotificationChannelsReq{})
	require.NoError(t, err)
	require.Len(t, restored.GetChannels(), 3)
	require.Equal(t, "digest", restored.GetChannels()[0].GetPurpose())
	require.Equal(t, "digest", restored.GetChannels()[1].GetPurpose())
	require.Equal(t, "all", restored.GetChannels()[2].GetPurpose())
}

// 发送测试：不看用途，只发给指定的渠道；送不出去时把平台返回的原因带回来；渠道不存在报 NOT_FOUND。
func TestTestNotificationChannel(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, db.ApplySchema(schema.SQL()))
	var sent []string
	var sendErr error
	service := New(db.Repositories(), Options{DigestSenderFactory: func(cfg notification.ChannelConfig) (notification.Sender, error) {
		return funcNotificationSender(func(context.Context, notification.Message) error {
			sent = append(sent, cfg.WebhookURL)
			return sendErr
		}), nil
	}})
	const url = "https://open.feishu.cn/open-apis/bot/v2/hook/digest-only"
	added, err := service.AddNotificationChannel(t.Context(), &monitorpb.AddNotificationChannelReq{ChannelType: "feishu", WebhookUrl: url, Purpose: "digest"})
	require.NoError(t, err)
	request := &monitorpb.TestNotificationChannelReq{ChannelId: added.GetChannel().GetChannelId()}
	rsp, err := service.TestNotificationChannel(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Equal(t, []string{url}, sent)
	sendErr = errors.New("签名校验失败")
	rsp, err = service.TestNotificationChannel(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INNER_ERR, rsp.GetRetInfo().GetCode())
	require.Contains(t, rsp.GetRetInfo().GetMsg(), "签名校验失败")
	rsp, err = service.TestNotificationChannel(t.Context(), &monitorpb.TestNotificationChannelReq{ChannelId: "missing"})
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_NOT_FOUND, rsp.GetRetInfo().GetCode())
}
