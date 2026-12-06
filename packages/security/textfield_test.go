package security

import (
	"strings"
	"testing"
)

// 凭据类单行文本：普通用户名通过；空、纯空白、超 512 字节、非法 UTF-8、控制字符与换行都拒绝。
// 纯空白必须拒绝：不然配置里写一个空白用户名，建出来的管理员谁也登录不进去。
func TestValidateTextField(t *testing.T) {
	for _, value := range []string{"admin", "user_name", "管理员 A", strings.Repeat("a", MaxTextFieldBytes)} {
		if err := ValidateTextField(value, "用户名"); err != nil {
			t.Fatalf("ValidateTextField(%q) = %v, want nil", value, err)
		}
	}
	for _, value := range []string{"", " ", "\t\n", strings.Repeat("a", MaxTextFieldBytes+1), "admin\nroot", "admin\x7f", "admin\xff"} {
		if err := ValidateTextField(value, "用户名"); err == nil {
			t.Fatalf("ValidateTextField(%q) = nil, want error", value)
		}
	}
}
