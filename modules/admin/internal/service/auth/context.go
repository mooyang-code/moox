package auth

import (
	"context"
	"fmt"
	"html"
	"unicode/utf8"

	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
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

// maxCredentialFieldBytes 与录入页写进 moox.toml 的上限一致（configinit 的 checkText）。
const maxCredentialFieldBytes = 512

// ValidateStringFormat 验证字符串格式：非空、不超过 512 字节、是合法 UTF-8、不含控制字符与换行。
// 规则与首次录入页写进 moox.toml 的 checkText 一致：录入页允许的用户名，登录时也必须能用。
func ValidateStringFormat(value, fieldName string) error {
	if value == "" {
		return fmt.Errorf("%s不能为空", fieldName)
	}
	if len(value) > maxCredentialFieldBytes {
		return fmt.Errorf("%s超过 %d 字节", fieldName, maxCredentialFieldBytes)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s不是合法的 UTF-8 文本", fieldName)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s含有控制字符或换行", fieldName)
		}
	}
	return nil
}
