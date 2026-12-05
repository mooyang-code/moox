package query

import "testing"

// lessString 是 compareValues 的字符串版。
func lessString(a, b string) bool { return compareValues(parseValue(a), parseValue(b)) < 0 }

// 取值比较的规则同 VictoriaLogs 的 lessString：整数、时间、数值各自按值比，其余按自然序。
func TestLessString(t *testing.T) {
	less := [][2]string{
		{"2", "10"},
		{"-5", "3"},
		{"1.5", "2"},
		{"2", "2.5"},
		{"a2", "a10"},
		{"file9.go", "file10.go"},
		{"x1a", "x01"}, // 数值相同时位数少的在前
		{"a1", "a-"},   // 数字排在其他字符之前
		{"v9", "v_"},
		{"", "0"},
		{"", "abc"},
		{"1000", "abc"},
		{"2026-12-03T00:00:00Z", "2026-12-03T00:00:01.5Z"},
		{"2026-12-03T08:00:00+08:00", "2026-12-03T00:00:01Z"},
		{"info", "warn"},
	}
	for _, c := range less {
		if !lessString(c[0], c[1]) || lessString(c[1], c[0]) {
			t.Fatalf("应有 %q < %q", c[0], c[1])
		}
	}
	if lessString("7", "7") || lessString("07", "7") || lessString("7", "07") {
		t.Fatal("相同的值不应小于自己；07 与 7 都是整数 7，谁也不小于谁")
	}
}
