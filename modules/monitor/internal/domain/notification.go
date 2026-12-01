package domain

import (
	"fmt"
	"strings"
)

// 通知渠道用途枚举：alert 只收故障告警、digest 只收资产日报、all 两者都收。
const (
	NotificationPurposeAlert  = "alert"
	NotificationPurposeDigest = "digest"
	NotificationPurposeAll    = "all"
)

// NotificationChannel 是一个通知推送渠道（企业微信、飞书、钉钉群机器人或通用 Webhook），按 Purpose 分流告警与日报。
// Secret 选填：飞书的签名校验密钥、钉钉的加签密钥或通用 Webhook 的签名密钥，只下发给发送方，不通过列表接口返回。
type NotificationChannel struct {
	ID          int64  `gorm:"column:c_id;primaryKey"`
	ChannelID   string `gorm:"column:c_channel_id"`
	ChannelType string `gorm:"column:c_channel_type"`
	WebhookURL  string `gorm:"column:c_webhook_url"`
	Secret      string `gorm:"column:c_secret"`
	Purpose     string `gorm:"column:c_purpose"`
	CreatedAt   int64  `gorm:"column:c_ctime;autoCreateTime:milli"`
	UpdatedAt   int64  `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

func (NotificationChannel) TableName() string { return "t_monitor_notification_channels" }

// EffectivePurpose 返回归一化后的渠道用途（空值视为 all）。
func (c NotificationChannel) EffectivePurpose() string {
	p := strings.ToLower(strings.TrimSpace(c.Purpose))
	if p == "" {
		return NotificationPurposeAll
	}
	return p
}

// ReceivesAlert 报告该渠道是否接收故障告警（仅 alert 与 all）。
func (c NotificationChannel) ReceivesAlert() bool {
	p := c.EffectivePurpose()
	return p == NotificationPurposeAlert || p == NotificationPurposeAll
}

// ReceivesDigest 报告该渠道是否接收资产日报（仅 digest 与 all）。
func (c NotificationChannel) ReceivesDigest() bool {
	p := c.EffectivePurpose()
	return p == NotificationPurposeDigest || p == NotificationPurposeAll
}

// NormalizeNotificationPurpose 规范化并校验渠道用途；allowEmpty 为 true 时空串默认为 all。
func NormalizeNotificationPurpose(raw string, allowEmpty bool) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		if allowEmpty {
			return NotificationPurposeAll, nil
		}
		return "", fmt.Errorf("通知渠道用途不能为空（支持 alert、digest、all）")
	}
	switch p {
	case NotificationPurposeAlert, NotificationPurposeDigest, NotificationPurposeAll:
		return p, nil
	default:
		return "", fmt.Errorf("不支持的通知渠道用途 %q（支持 alert、digest、all）", raw)
	}
}
