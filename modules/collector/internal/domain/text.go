package domain

import "strings"

// TruncateText 去掉首尾空白并截到最多 limit 字节，不留下半个汉字：半个字是非法 UTF-8，经接口返回时会让整个响应编码失败。
func TruncateText(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		value = value[:limit]
	}
	return strings.ToValidUTF8(value, "")
}
