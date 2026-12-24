package rpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/modules/monitor/internal/notifier"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/notification"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	maxDigestTitleRunes = 256
	maxDigestBodyRunes  = 4096
)

var errNotificationUnavailable = errors.New("notification channels are unavailable")

// ListNotificationChannels 返回全部推送渠道，含完整 Webhook URL 与用途；控制台只允许全局管理员调用。密钥不返回，只给出是否设置。
func (s *Service) ListNotificationChannels(ctx context.Context, _ *monitorpb.ListNotificationChannelsReq) (*monitorpb.ListNotificationChannelsRsp, error) {
	if s.notifications == nil {
		return &monitorpb.ListNotificationChannelsRsp{RetInfo: inner(errNotificationUnavailable)}, nil
	}
	channels, err := s.notifications.List(ctx)
	if err != nil {
		return &monitorpb.ListNotificationChannelsRsp{RetInfo: inner(err)}, nil
	}
	out := make([]*monitorpb.NotificationChannel, 0, len(channels))
	for _, channel := range channels {
		out = append(out, notificationChannelPB(channel))
	}
	return &monitorpb.ListNotificationChannelsRsp{RetInfo: success(), Channels: out}, nil
}

// ExportNotificationChannels 导出全部推送渠道（含完整 Webhook URL、签名密钥与用途），只给 moox-cli 卸载前备份使用。
func (s *Service) ExportNotificationChannels(ctx context.Context, _ *monitorpb.ExportNotificationChannelsReq) (*monitorpb.ExportNotificationChannelsRsp, error) {
	if s.notifications == nil {
		return &monitorpb.ExportNotificationChannelsRsp{RetInfo: inner(errNotificationUnavailable)}, nil
	}
	channels, err := s.notifications.List(ctx)
	if err != nil {
		return &monitorpb.ExportNotificationChannelsRsp{RetInfo: inner(err)}, nil
	}
	out := make([]*monitorpb.ExportedNotificationChannel, 0, len(channels))
	for _, channel := range channels {
		out = append(out, &monitorpb.ExportedNotificationChannel{
			ChannelId:   channel.ChannelID,
			ChannelType: channel.ChannelType,
			WebhookUrl:  channel.WebhookURL,
			Secret:      channel.Secret,
			CreatedAt:   channel.CreatedAt,
			Purpose:     channel.EffectivePurpose(),
		})
	}
	return &monitorpb.ExportNotificationChannelsRsp{RetInfo: success(), Channels: out}, nil
}

// ImportNotificationChannels 按 webhook_url 幂等覆盖导入通知渠道（含用途），只给 moox-cli 重装恢复使用。
// 任意一条校验失败（URL、平台、密钥、用途不合法或同批内重复）时整批拒绝，不修改现有渠道。
func (s *Service) ImportNotificationChannels(ctx context.Context, req *monitorpb.ImportNotificationChannelsReq) (*monitorpb.ImportNotificationChannelsRsp, error) {
	if s.notifications == nil {
		return &monitorpb.ImportNotificationChannelsRsp{RetInfo: inner(errNotificationUnavailable)}, nil
	}
	raw := req.GetChannels()
	items := make([]store.NotificationChannelInput, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for i, ch := range raw {
		typ, url, secret := strings.TrimSpace(ch.GetChannelType()), strings.TrimSpace(ch.GetWebhookUrl()), strings.TrimSpace(ch.GetSecret())
		if url == "" {
			return &monitorpb.ImportNotificationChannelsRsp{RetInfo: invalid(fmt.Errorf("第 %d 条渠道的 Webhook URL 不能为空", i+1))}, nil
		}
		purpose, purposeErr := domain.NormalizeNotificationPurpose(ch.GetPurpose(), true)
		if purposeErr != nil {
			return &monitorpb.ImportNotificationChannelsRsp{RetInfo: invalid(fmt.Errorf("第 %d 条渠道无效：%w", i+1, purposeErr))}, nil
		}
		if _, err := notification.NewSender(notification.ChannelConfig{Type: notification.ChannelType(typ), WebhookURL: url, Secret: secret}); err != nil {
			return &monitorpb.ImportNotificationChannelsRsp{RetInfo: invalid(fmt.Errorf("第 %d 条渠道无效：%w", i+1, err))}, nil
		}
		if _, dup := seen[url]; dup {
			return &monitorpb.ImportNotificationChannelsRsp{RetInfo: invalid(fmt.Errorf("第 %d 条渠道的 Webhook URL 与前面重复", i+1))}, nil
		}
		seen[url] = struct{}{}
		items = append(items, store.NotificationChannelInput{
			ChannelType: typ,
			WebhookURL:  url,
			Secret:      secret,
			Purpose:     purpose,
		})
	}
	created, updated, err := s.notifications.Import(ctx, items)
	if err != nil {
		return &monitorpb.ImportNotificationChannelsRsp{RetInfo: inner(err)}, nil
	}
	return &monitorpb.ImportNotificationChannelsRsp{RetInfo: success(), Created: int32(created), Updated: int32(updated)}, nil
}

// AddNotificationChannel 新增一个推送渠道；URL 必须是所选平台的 HTTPS 机器人地址（通用 Webhook 不限域名），同一个 URL 不能重复添加。
// 密钥选填：飞书（签名校验）、钉钉（加签）、通用 Webhook（签名头）使用，企业微信不接受；用途支持 alert / digest / all（默认 all）。
func (s *Service) AddNotificationChannel(ctx context.Context, req *monitorpb.AddNotificationChannelReq) (*monitorpb.AddNotificationChannelRsp, error) {
	if s.notifications == nil {
		return &monitorpb.AddNotificationChannelRsp{RetInfo: inner(errNotificationUnavailable)}, nil
	}
	typ, url, secret := strings.TrimSpace(req.GetChannelType()), strings.TrimSpace(req.GetWebhookUrl()), strings.TrimSpace(req.GetSecret())
	if url == "" {
		return &monitorpb.AddNotificationChannelRsp{RetInfo: invalid(errors.New("Webhook URL 不能为空"))}, nil
	}
	purpose, purposeErr := domain.NormalizeNotificationPurpose(req.GetPurpose(), true)
	if purposeErr != nil {
		return &monitorpb.AddNotificationChannelRsp{RetInfo: invalid(purposeErr)}, nil
	}
	if _, err := notification.NewSender(notification.ChannelConfig{Type: notification.ChannelType(typ), WebhookURL: url, Secret: secret}); err != nil {
		return &monitorpb.AddNotificationChannelRsp{RetInfo: invalid(err)}, nil
	}
	channel, err := s.notifications.Add(ctx, typ, url, secret, purpose)
	if err != nil {
		return &monitorpb.AddNotificationChannelRsp{RetInfo: invalid(err)}, nil
	}
	return &monitorpb.AddNotificationChannelRsp{RetInfo: success(), Channel: notificationChannelPB(*channel)}, nil
}

// UpdateNotificationChannel 修改指定渠道的用途（alert / digest / all）。
func (s *Service) UpdateNotificationChannel(ctx context.Context, req *monitorpb.UpdateNotificationChannelReq) (*monitorpb.UpdateNotificationChannelRsp, error) {
	if s.notifications == nil {
		return &monitorpb.UpdateNotificationChannelRsp{RetInfo: inner(errNotificationUnavailable)}, nil
	}
	id := strings.TrimSpace(req.GetChannelId())
	if id == "" {
		return &monitorpb.UpdateNotificationChannelRsp{RetInfo: invalid(errors.New("channel_id 不能为空"))}, nil
	}
	purpose, purposeErr := domain.NormalizeNotificationPurpose(req.GetPurpose(), false)
	if purposeErr != nil {
		return &monitorpb.UpdateNotificationChannelRsp{RetInfo: invalid(purposeErr)}, nil
	}
	channel, err := s.notifications.UpdatePurpose(ctx, id, purpose)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &monitorpb.UpdateNotificationChannelRsp{RetInfo: retInfo(commonpb.ErrorCode_NOT_FOUND, "通知渠道不存在")}, nil
		}
		return &monitorpb.UpdateNotificationChannelRsp{RetInfo: inner(err)}, nil
	}
	return &monitorpb.UpdateNotificationChannelRsp{RetInfo: success(), Channel: notificationChannelPB(*channel)}, nil
}

// DeleteNotificationChannel 删除一个推送渠道；删光后告警只记录、不推送。
func (s *Service) DeleteNotificationChannel(ctx context.Context, req *monitorpb.DeleteNotificationChannelReq) (*monitorpb.DeleteNotificationChannelRsp, error) {
	if s.notifications == nil {
		return &monitorpb.DeleteNotificationChannelRsp{RetInfo: inner(errNotificationUnavailable)}, nil
	}
	id := strings.TrimSpace(req.GetChannelId())
	if id == "" {
		return &monitorpb.DeleteNotificationChannelRsp{RetInfo: invalid(errors.New("channel_id 不能为空"))}, nil
	}
	if err := s.notifications.Delete(ctx, id); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &monitorpb.DeleteNotificationChannelRsp{RetInfo: retInfo(commonpb.ErrorCode_NOT_FOUND, "通知渠道不存在")}, nil
		}
		return &monitorpb.DeleteNotificationChannelRsp{RetInfo: inner(err)}, nil
	}
	return &monitorpb.DeleteNotificationChannelRsp{RetInfo: success()}, nil
}

// TestNotificationChannel 向指定渠道发一条测试消息（不看用途），发不出去时把平台返回的原因带回来。
func (s *Service) TestNotificationChannel(ctx context.Context, req *monitorpb.TestNotificationChannelReq) (*monitorpb.TestNotificationChannelRsp, error) {
	if s.notifications == nil {
		return &monitorpb.TestNotificationChannelRsp{RetInfo: inner(errNotificationUnavailable)}, nil
	}
	id := strings.TrimSpace(req.GetChannelId())
	if id == "" {
		return &monitorpb.TestNotificationChannelRsp{RetInfo: invalid(errors.New("channel_id 不能为空"))}, nil
	}
	channels, err := s.notifications.List(ctx)
	if err != nil {
		return &monitorpb.TestNotificationChannelRsp{RetInfo: inner(err)}, nil
	}
	index := slices.IndexFunc(channels, func(channel domain.NotificationChannel) bool { return channel.ChannelID == id })
	if index < 0 {
		return &monitorpb.TestNotificationChannelRsp{RetInfo: retInfo(commonpb.ErrorCode_NOT_FOUND, "通知渠道不存在")}, nil
	}
	channel := channels[index]
	factory := s.digestSenderFactory
	if factory == nil {
		factory = notification.NewSender
	}
	sender, err := factory(notification.ChannelConfig{Type: notification.ChannelType(channel.ChannelType), WebhookURL: channel.WebhookURL, Secret: channel.Secret})
	if err == nil {
		err = sender.Send(ctx, notification.Message{
			Key: "monitor-channel-test", Severity: notification.SeverityInfo, HideSeverity: true,
			Title: "MooX 通知测试", Body: "收到这条消息说明渠道可用，告警和日报会按渠道用途发到这里。",
		})
	}
	if err != nil {
		log.WarnContextf(ctx, "通知渠道测试失败（channel=%s）：%v", notifier.Label(channel), err)
		return &monitorpb.TestNotificationChannelRsp{RetInfo: inner(fmt.Errorf("测试消息没有送达：%w", err))}, nil
	}
	return &monitorpb.TestNotificationChannelRsp{RetInfo: success()}, nil
}

// SendDigest 向用途为 digest 或 all 的渠道推送资产日报，返回逐渠道结果；不写入检查表和告警事件表，只打日志。
func (s *Service) SendDigest(ctx context.Context, req *monitorpb.SendDigestReq) (*monitorpb.SendDigestRsp, error) {
	if s.notifications == nil {
		return &monitorpb.SendDigestRsp{RetInfo: inner(errNotificationUnavailable)}, nil
	}
	title := strings.TrimSpace(req.GetTitle())
	body := strings.TrimSpace(req.GetMarkdownBody())
	spaceID := strings.TrimSpace(req.GetSpaceId())
	if title == "" {
		return &monitorpb.SendDigestRsp{RetInfo: invalid(errors.New("日报标题不能为空"))}, nil
	}
	if utf8.RuneCountInString(title) > maxDigestTitleRunes {
		return &monitorpb.SendDigestRsp{RetInfo: invalid(fmt.Errorf("日报标题不能超过 %d 个字符", maxDigestTitleRunes))}, nil
	}
	if body == "" {
		return &monitorpb.SendDigestRsp{RetInfo: invalid(errors.New("日报正文不能为空"))}, nil
	}
	if utf8.RuneCountInString(body) > maxDigestBodyRunes {
		return &monitorpb.SendDigestRsp{RetInfo: invalid(fmt.Errorf("日报正文不能超过 %d 个字符", maxDigestBodyRunes))}, nil
	}

	channels, err := s.notifications.ListForDigest(ctx)
	if err != nil {
		return &monitorpb.SendDigestRsp{RetInfo: inner(err)}, nil
	}
	if len(channels) == 0 {
		// 没有收日报的渠道是配置状态，调用方（Trade）会记一次原因；这里不打日志，否则它每分钟重试就每分钟一条。
		return &monitorpb.SendDigestRsp{RetInfo: success()}, nil
	}

	factory := s.digestSenderFactory
	if factory == nil {
		factory = notification.NewSender
	}
	// 日报不是告警：不带标签和告警标识，也不显示级别前缀。
	msg := notification.Message{
		Severity:     notification.SeverityInfo,
		Title:        title,
		Body:         body,
		HideSeverity: true,
	}

	// 并发向各日报渠道推送并按原下标回写，避免单渠道慢超时拖垮总 RPC 超时导致已送达渠道被重复重试。
	results := make([]*monitorpb.DigestChannelResult, len(channels))
	var wg sync.WaitGroup
	for idx, ch := range channels {
		wg.Add(1)
		go func(i int, channel domain.NotificationChannel) {
			defer wg.Done()
			res := &monitorpb.DigestChannelResult{
				ChannelId:   channel.ChannelID,
				ChannelType: channel.ChannelType,
			}
			sender, buildErr := factory(notification.ChannelConfig{
				Type:       notification.ChannelType(channel.ChannelType),
				WebhookURL: channel.WebhookURL,
				Secret:     channel.Secret,
			})
			if buildErr != nil {
				res.ErrorMessage = buildErr.Error()
				log.WarnContextf(ctx, "资产日报发送器构造失败（channel=%s space=%s）：%v", notifier.Label(channel), spaceID, buildErr)
				results[i] = res
				return
			}
			if sendErr := sender.Send(ctx, msg); sendErr != nil {
				res.ErrorMessage = sendErr.Error()
				log.WarnContextf(ctx, "资产日报推送失败（channel=%s space=%s）：%v", notifier.Label(channel), spaceID, sendErr)
				results[i] = res
				return
			}
			res.Success = true
			results[i] = res
		}(idx, ch)
	}
	wg.Wait()

	var succeeded int32
	for _, r := range results {
		if r != nil && r.GetSuccess() {
			succeeded++
		}
	}
	log.InfoContextf(ctx, "资产日报推送完成（space=%s title=%q）：成功 %d/%d", spaceID, title, succeeded, len(channels))
	return &monitorpb.SendDigestRsp{
		RetInfo:   success(),
		Attempted: int32(len(channels)),
		Succeeded: succeeded,
		Results:   results,
	}, nil
}

func notificationChannelPB(channel domain.NotificationChannel) *monitorpb.NotificationChannel {
	return &monitorpb.NotificationChannel{
		ChannelId:   channel.ChannelID,
		ChannelType: channel.ChannelType,
		WebhookUrl:  channel.WebhookURL,
		CreatedAt:   channel.CreatedAt,
		HasSecret:   channel.Secret != "",
		Purpose:     channel.EffectivePurpose(),
	}
}
