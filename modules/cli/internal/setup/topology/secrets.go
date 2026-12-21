package topology

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/mooyang-code/moox/modules/cli/internal/setup/configcrypt"
	"github.com/mooyang-code/moox/packages/notification"
	"github.com/mooyang-code/moox/packages/security"
)

// Secrets 是 moox.secrets.toml 的内容：部署阶段所需的初始秘密（管理员、云账号与可选的告警渠道）。
// setup init 只把腾讯云密钥写入管理台（固定 ID tencent-default，只建不改，之后以管理台为准）；
// 告警渠道同样只是初始值：Monitor 里一条渠道都没有时写入，已有渠道就不写，之后增删改都在管理台完成。
// 交易所密钥不在这里配置，在安装完成后到管理台页面录入。
type Secrets struct {
	Admin        Admin        `toml:"admin"`
	TencentCloud TencentCloud `toml:"tencent_cloud"`
	Notification Notification `toml:"notification"`
}

// Notification 是 [notification]：可选的初始告警渠道（企业微信、飞书、钉钉群机器人或通用 Webhook）。
// 机器人地址本身带令牌，所以放在加密的秘密文件里。三项都为空表示不配，装完再到管理台添加。
type Notification struct {
	ChannelType string `toml:"channel_type"`
	WebhookURL  string `toml:"webhook_url"`
	Secret      string `toml:"secret"`
}

// Configured 报告是否填了初始告警渠道。
func (n Notification) Configured() bool { return n.WebhookURL != "" }

// Validate 规整并检查初始告警渠道，规则与 Monitor 添加渠道时相同（平台、HTTPS 地址、密钥是否适用）。
// 错误信息只有键名，不含地址和密钥。
func (n *Notification) Validate() error {
	n.ChannelType = strings.TrimSpace(n.ChannelType)
	n.WebhookURL = strings.TrimSpace(n.WebhookURL)
	n.Secret = strings.TrimSpace(n.Secret)
	if n.WebhookURL == "" {
		if n.ChannelType != "" || n.Secret != "" {
			return errors.New("config_invalid: notification.webhook_url is required when notification.channel_type or notification.secret is set")
		}
		return nil
	}
	if _, err := notification.NewSender(notification.ChannelConfig{Type: notification.ChannelType(n.ChannelType), WebhookURL: n.WebhookURL, Secret: n.Secret}); err != nil {
		// NewSender 的错误文本是固定说明，不含地址和密钥。
		return fmt.Errorf("config_invalid: notification 配置不可用（检查 channel_type、webhook_url、secret）：%w", err)
	}
	return nil
}

// Admin 是 [admin]：管理台的管理员账号。
type Admin struct {
	Username string `toml:"username"`
	Password string `toml:"password"`
}

// Validate 规整并检查管理员账号。用户名按公共包的口径校验：这里写得进去的用户名，建管理员与登录都必须能用。
func (a *Admin) Validate() error {
	a.Username = strings.TrimSpace(a.Username)
	if err := security.ValidateTextField(a.Username, "admin.username"); err != nil {
		return fmt.Errorf("config_invalid: %w", err)
	}
	if a.Password == "" {
		return errors.New("config_invalid: admin.password is required")
	}
	if len([]byte(a.Password)) > 72 {
		return errors.New("config_invalid: admin.password must not exceed 72 bytes")
	}
	return nil
}

// TencentCloud 是 [tencent_cloud]：腾讯云账号的管理密钥。默认地域取控制机的 region（Config.CloudRegion）。
type TencentCloud struct {
	SecretID  string `toml:"secret_id"`
	SecretKey string `toml:"secret_key"`
}

// LoadSecrets 读取 moox.toml 同目录的 moox.secrets.toml：要求 0600、属于当前用户；加密保存的用本机密钥解开。
func LoadSecrets(configPath string) (*Secrets, error) {
	path := SecretsPathFor(configPath)
	raw, err := readRegularFile(path, true)
	if err != nil {
		return nil, err
	}
	plain := raw
	if configcrypt.IsEncrypted(raw) {
		if plain, err = configcrypt.Decrypt(raw, configcrypt.Default()); err != nil {
			return nil, fmt.Errorf("config_invalid: 解不开 %s：%w", SecretsFileName, err)
		}
	}
	secrets, err := ParseSecrets(plain)
	clear(plain)
	if err != nil {
		return nil, err
	}
	return &secrets, nil
}

// HasTencentCloud 表示秘密文件里填了腾讯云密钥。
func (s *Secrets) HasTencentCloud() bool { return s != nil && s.TencentCloud.SecretID != "" }

// ParseSecrets 严格解码并校验秘密文件的明文。错误信息只有键名和行号，不含任何值。
func ParseSecrets(plain []byte) (Secrets, error) {
	if len(plain) > maxFileSize {
		return Secrets{}, errors.New("config_invalid: moox.secrets.toml 超过 1 MiB")
	}
	var secrets Secrets
	md, err := toml.NewDecoder(bytes.NewReader(plain)).Decode(&secrets)
	if err != nil {
		return Secrets{}, decodeError(SecretsFileName, err)
	}
	if keys := md.Undecoded(); len(keys) != 0 {
		return Secrets{}, undecodedSecretsError(keys)
	}
	if err := secrets.validate(); err != nil {
		return Secrets{}, err
	}
	return secrets, nil
}

func (s *Secrets) validate() error {
	if err := s.Admin.Validate(); err != nil {
		return err
	}
	s.TencentCloud.SecretID = strings.TrimSpace(s.TencentCloud.SecretID)
	// 密钥可以整对留空（部署不用腾讯云时），是否必填由 Config.NeedsTencentCloud 在读配置时判断。
	if s.TencentCloud.SecretID == "" && s.TencentCloud.SecretKey != "" {
		return errors.New("config_invalid: tencent_cloud.secret_id is required")
	}
	if s.TencentCloud.SecretID != "" && s.TencentCloud.SecretKey == "" {
		return errors.New("config_invalid: tencent_cloud.secret_key is required")
	}
	return s.Notification.Validate()
}

// undecodedSecretsError 报第一个不认识的键。[logging]（原来放腾讯云日志服务的写入密钥）单独指明：
// 日志都改报日志中心后，秘密文件里已经没有这一段。
func undecodedSecretsError(keys []toml.Key) error {
	for _, key := range keys {
		if key[0] == "logging" {
			return fmt.Errorf("config_invalid: %s 里的 [logging] 已经不用了（日志都上报日志中心，不再需要腾讯云日志服务的写入密钥）：删掉 [logging] 整段（含 [logging.cls]）", SecretsFileName)
		}
	}
	return fmt.Errorf("config_invalid: %s 里有不认识的键 %s（拓扑与部署参数写在 moox.toml 里）", SecretsFileName, keys[0].String())
}

// Clear 清掉内存里的秘密值，用完就调。
func (s *Secrets) Clear() {
	if s == nil {
		return
	}
	s.Admin.Password = ""
	s.TencentCloud = TencentCloud{}
	s.Notification = Notification{}
}
