package security

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxTextFieldBytes 是凭据类单行文本（管理员用户名等）的字节上限，与首次录入页写进 moox.toml 的上限一致。
const MaxTextFieldBytes = 512

// ValidateTextField 校验凭据类的单行文本：去掉首尾空白后非空、不超过 512 字节、是合法 UTF-8、不含控制字符与换行。
// 录入配置（topology）、建管理员（moox-admin-cli user ensure）与登录（admin 的 auth）共用这一份口径：
// 三处规则不一致时，配置里写得进去的用户名会建出一个登录接口拒绝、改配置也不会再更新的管理员。
func ValidateTextField(value, fieldName string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s不能为空", fieldName)
	}
	if len(value) > MaxTextFieldBytes {
		return fmt.Errorf("%s超过 %d 字节", fieldName, MaxTextFieldBytes)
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
