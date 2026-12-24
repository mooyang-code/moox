package domain

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateTextKeepsValidUTF8(t *testing.T) {
	long := strings.Repeat("错", 200) // 每个汉字 3 字节，500 落在字中间
	got := TruncateText(" "+long, 500)
	if !utf8.ValidString(got) || got != strings.Repeat("错", 166) {
		t.Fatalf("截断结果不是完整的汉字：%d 字节，合法=%t", len(got), utf8.ValidString(got))
	}
	if got := TruncateText(" short ", 500); got != "short" {
		t.Fatalf("短文本应只去空白：%q", got)
	}
}
