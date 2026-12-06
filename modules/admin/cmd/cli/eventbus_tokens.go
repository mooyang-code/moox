package main

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"time"

	mooxsecurity "github.com/mooyang-code/moox/packages/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// eventBusToken 是 t_eventbus_tokens 的一行：一个角色一枚令牌，RoleKey 是拓扑里角色的 SecretKey，Token 用 Admin 主密钥加密。
// 这张表只由 eventbus-credentials 读写，管理台的秘钥接口看不到它。
type eventBusToken struct {
	RoleKey    string `gorm:"column:c_role_key;primaryKey"`
	Token      string `gorm:"column:c_token"`
	ModifyTime int64  `gorm:"column:c_mtime;autoUpdateTime:milli"`
}

func (eventBusToken) TableName() string { return "t_eventbus_tokens" }

// loadEventBusTokens 读出全部角色令牌的明文，按 RoleKey 索引。
func loadEventBusTokens(db *gorm.DB, encryptionKey string) (map[string]string, error) {
	var rows []eventBusToken
	if err := db.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("读取 EventBus 令牌失败: %w", err)
	}
	tokens := make(map[string]string, len(rows))
	for _, row := range rows {
		token, err := mooxsecurity.Decrypt(row.Token, encryptionKey)
		if err != nil {
			return nil, fmt.Errorf("解密 EventBus 令牌 %s 失败: %w", row.RoleKey, err)
		}
		tokens[row.RoleKey] = token
	}
	return tokens, nil
}

// issueEventBusToken 给角色生成一枚新令牌并加密写入（已有则覆盖，旧令牌随即作废），返回明文。
func issueEventBusToken(db *gorm.DB, encryptionKey, roleKey string) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sealed, err := mooxsecurity.Encrypt(token, encryptionKey)
	if err != nil {
		return "", fmt.Errorf("加密 EventBus 令牌失败: %w", err)
	}
	row := eventBusToken{RoleKey: roleKey, Token: sealed, ModifyTime: time.Now().UnixMilli()}
	if err := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "c_role_key"}},
		DoUpdates: clause.AssignmentColumns([]string{"c_token", "c_mtime"}),
	}).Create(&row).Error; err != nil {
		return "", fmt.Errorf("写入 EventBus 令牌失败: %w", err)
	}
	return token, nil
}
