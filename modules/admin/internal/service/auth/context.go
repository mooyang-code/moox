package auth

import (
	"context"
	"fmt"
	"html"

	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/mooyang-code/moox/packages/security"
	"trpc.group/trpc-go/trpc-go"
)

// GetUserInfoFromCtx 从 trpc 上下文元数据中获取已登录用户。系统只有一个超级用户，没有角色。
func GetUserInfoFromCtx(ctx context.Context) (userID string, username string, err error) {
	userID = string(trpc.GetMetaData(ctx, CtxUserID))
	if userID == "" {
		return "", "", fmt.Errorf("用户ID未在上下文中找到")
	}
	username = string(trpc.GetMetaData(ctx, CtxUsername))
	return userID, username, nil
}

// BuildSafeUserInfo 构造安全的用户信息，避免把用户输入直接写入响应。
func BuildSafeUserInfo(user *User) *pb.UserInfo {
	var lastLoginAt int64
	if user.LastLoginAt != nil {
		lastLoginAt = *user.LastLoginAt
	}

	return &pb.UserInfo{
		UserId:      user.UserID,
		Username:    html.EscapeString(user.Username),
		CreatedAt:   user.CreatedAt,
		LastLoginAt: lastLoginAt,
		LastLoginIp: html.EscapeString(user.LastLoginIP),
	}
}

// ValidateStringFormat 验证字符串格式：去掉首尾空白后非空、不超过 512 字节、是合法 UTF-8、不含控制字符与换行。
// 规则由公共包统一持有：录入配置、建管理员、登录三处必须同一口径，否则配置里写得进去的用户名登录时会被拒。
func ValidateStringFormat(value, fieldName string) error {
	return security.ValidateTextField(value, fieldName)
}
