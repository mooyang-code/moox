package logsql

import "testing"

type mapRow map[string]string

func (r mapRow) Value(field string) string { return r[field] }

// 各节点按行访问器取值的匹配规则（设计 6.5）。
func TestFilterMatch(t *testing.T) {
	row := mapRow{
		FieldMsg:        "Error: fetch timeout after 3s, 关注项扫描失败",
		"level":         "error",
		"caller":        "view/file1.go:12",
		"fetch_ms":      "250",
		"ratio":         "0.75",
		"empty":         "",
		FieldComponent:  "storage-view",
		FieldHost:       "storage",
		FieldStreamText: `{component="storage-view",host="storage"}`,
	}
	cases := []struct {
		query string
		want  bool
	}{
		{"timeout", true},
		{"time", false}, // 不是完整词
		{"time*", true},
		{"rror", false},
		{"*rror*", true},
		{"Error", true},
		{"error", false}, // 区分大小写
		{"i(error)", true},
		{"i(ERR*)", true},
		{`"fetch timeout"`, true},
		{`"timeout fetch"`, false},
		{"扫描", true}, // 含汉字按子串
		{"项扫", true},
		{"扫描成功", false},
		{"扫*", true},
		{"=Error*", true},
		{"level:=error", true},
		{"level:=err", false},
		{"level:in(warn, error)", true},
		{"level:in(warn, fatal)", false},
		{`caller:~"file[0-9]\\.go"`, true},
		{`caller:~"^file"`, false},
		{"fetch_ms:>200", true},
		{"fetch_ms:>250", false},
		{"fetch_ms:>=250", true},
		{"fetch_ms:<250", false},
		{"fetch_ms:<=250", true},
		{"fetch_ms:range[250, 300]", true},
		{"fetch_ms:range(250, 300]", false},
		{"ratio:<1", true},
		{"level:>1", false}, // 解析不了的值不算
		{`empty:""`, true},
		{`missing:""`, true},
		{"empty:*", false},
		{"level:*", true},
		{"component:=storage-view", true},
		{"component:=storage", false},
		{"host:storage", true},
		{`{component="storage-view"}`, true},
		{`{component=~"storage.*", host!="control"}`, true},
		{`{component="trade" or host="storage"}`, true},
		{`{component in ("trade", "admin")}`, false},
		{`{component not_in ("trade")}`, true},
		{`_stream:{host="storage"}`, true},
		{"-timeout", false},
		{"!level:=info", true},
		{"NOT (timeout OR level:=info)", false},
		{"timeout AND level:=info", false},
		{"timeout OR level:=info", true},
		{"(timeout level:=error) -component:=trade", true},
		{"*", true},
	}
	for _, c := range cases {
		f, err := ParseFilter(c.query, 0)
		if err != nil {
			t.Fatalf("%q：%v", c.query, err)
		}
		if got := f.Match(row); got != c.want {
			t.Fatalf("%q（%s）= %v，期望 %v", c.query, f.String(), got, c.want)
		}
	}
}
