package exchange

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// CloidLength 是 Hyperliquid 128-bit cloid 的规范字符长度："0x" 加 32 位小写十六进制。
const CloidLength = 34

// DeriveCloid 由 MooX 内部 client_order_id 确定性派生 Hyperliquid 128-bit cloid：
// "0x" + sha256(strings.TrimSpace(client_order_id)) 前 16 字节小写十六进制（严格 34 字符）。空白串返回空串。
func DeriveCloid(clientOrderID string) string {
	trimmed := strings.TrimSpace(clientOrderID)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "0x" + hex.EncodeToString(sum[:16])
}

// ResolveCloid 把调用方传入的订单标识解析为规范的小写 128-bit Hyperliquid cloid：
// 若 id 本身已是合法 128-bit cloid（忽略首尾空白与大小写），规范化后原样返回，避免二次哈希；
// 否则按 DeriveCloid(id) 确定性派生。空白串返回空串。
func ResolveCloid(id string) string {
	if normalized, ok := NormalizeCloid(id); ok {
		return normalized
	}
	return DeriveCloid(id)
}

// NormalizeCloid 去除首尾空白、转小写并校验是否为合法的 128-bit cloid（严格 34 字符：0x + 32 位十六进制）。
func NormalizeCloid(raw string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	if !ValidCloid(normalized) {
		return "", false
	}
	return normalized, true
}

// ValidCloid 报告 s 是否为规范的小写 128-bit cloid（严格 34 字符：0x + 32 位 [0-9a-f]）。
func ValidCloid(s string) bool {
	if len(s) != CloidLength || s[0] != '0' || s[1] != 'x' {
		return false
	}
	for i := 2; i < CloidLength; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
