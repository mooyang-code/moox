package model

// setup init 管理的固定初始云账号密钥标识。
const TencentDefaultSecretID = "tencent-default"

// Secret 用户密钥表（物理硬删除，c_secret_value 与 c_extra_config 均 AES-GCM 加密存储）。
// 这里只放用户在管理台录入的密钥：主机 SSH 凭据在 t_hosts，EventBus 角色令牌在 t_eventbus_tokens。
type Secret struct {
	ID          int    `gorm:"primaryKey;column:c_id;autoIncrement" json:"id"`
	SecretID    string `gorm:"column:c_secret_id;not null" json:"secret_id"`
	Name        string `gorm:"column:c_name;not null" json:"name"`
	Description string `gorm:"column:c_description;not null;default:''" json:"description"`
	Category    string `gorm:"column:c_category;not null" json:"category"`
	Provider    string `gorm:"column:c_provider;not null;default:''" json:"provider"`
	SecretType  string `gorm:"column:c_secret_type;not null;default:'api_key'" json:"secret_type"`
	KeyID       string `gorm:"column:c_key_id;not null;default:''" json:"key_id"`
	SecretValue string `gorm:"column:c_secret_value;not null" json:"secret_value"`
	ExtraConfig string `gorm:"column:c_extra_config;not null;default:''" json:"extra_config"`
	Status      string `gorm:"column:c_status;not null;default:'active'" json:"status"`
	Creator     string `gorm:"column:c_creator;not null;default:''" json:"creator"`
	CreateTime  int64  `gorm:"column:c_ctime;autoCreateTime:milli" json:"create_time"`
	ModifyTime  int64  `gorm:"column:c_mtime;autoUpdateTime:milli" json:"modify_time"`
}

func (s *Secret) TableName() string {
	return "t_secrets"
}
