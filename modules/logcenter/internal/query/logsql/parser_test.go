package logsql

import (
	"math"
	"strings"
	"testing"
	"time"
)

// testNow 是解析用的“现在”：2026-12-04 10:00:00 UTC。
var testNow = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).UnixMilli()

// 设计 6.5 表里每一行的写法都能解析，规范化输出符合预期，且规范化输出再解析一次得到同样的文本（与输入等价）。
func TestParseDesignExamples(t *testing.T) {
	cases := []struct{ in, want string }{
		// 时间
		{`_time:5m`, `_time:5m`},
		{`_time:[2026-12-04T08:00:00+08:00, 2026-12-04T09:00:00+08:00)`, `_time:[2026-12-04T08:00:00+08:00, 2026-12-04T09:00:00+08:00)`},
		{`_time:2026-12-04`, `_time:2026-12-04`},
		// 流
		{`{component="storage-view", host="storage"}`, `{component="storage-view", host="storage"}`},
		{`{component in ("trade", "strategy")}`, `{component in ("trade", "strategy")}`},
		{`_stream:{component="trade"}`, `{component="trade"}`},
		{`{component="a" or host!="b"}`, `{component="a" or host!="b"}`},
		{`{component=~"st.*", host not_in ("x")}`, `{component=~"st.*", host not_in ("x")}`},
		// 消息全文
		{`error`, `error`},
		{`"发送失败"`, `发送失败`},
		{`"connection reset"`, `"connection reset"`},
		{`err*`, `err*`},
		{`*超时*`, `*超时*`},
		{`~"err|warn"`, `~"err|warn"`},
		{`i(error)`, `i(error)`},
		{`i(Err*)`, `i(err*)`},
		// 字段
		{`level:error`, `level:error`},
		{`caller:"view/follow_apply.go:308"`, `caller:"view/follow_apply.go:308"`},
		{`level:in(error, warn)`, `level:in(error, warn)`},
		{`event:="process_started"`, `event:=process_started`},
		{`event:=process*`, `event:=process*`},
		{`fetch_ms:>500`, `fetch_ms:>500`},
		{`fetch_ms:>=500`, `fetch_ms:>=500`},
		{`fetch_ms:<0.5`, `fetch_ms:<0.5`},
		{`fetch_ms:<=-3`, `fetch_ms:<=-3`},
		{`fetch_ms:range[100, 500]`, `fetch_ms:range[100, 500]`},
		{`fetch_ms:range(100, 500)`, `fetch_ms:range(100, 500)`},
		{`event:""`, `event:""`},
		{`event:*`, `event:*`},
		{`event:!=x`, `-event:=x`},
		{`caller:~"view/.*"`, `caller:~"view/.*"`},
		{`caller:!~"view"`, `-caller:~view`},
		{`exact("a b")`, `="a b"`},
		{`re("a|b")`, `~"a|b"`},
		// 逻辑
		{`error timeout`, `error timeout`},
		{`error AND timeout`, `error timeout`},
		{`error OR timeout`, `error OR timeout`},
		{`error or timeout and level:warn`, `error OR timeout level:warn`},
		{`NOT error`, `-error`},
		{`-error`, `-error`},
		{`!error`, `-error`},
		{`not not error`, `error`},
		{`-(error OR timeout)`, `-(error OR timeout)`},
		{`(error OR timeout) level:warn`, `(error OR timeout) level:warn`},
		{`-component:=trade`, `-component:=trade`},
		{`*`, `*`},
		{`* error`, `error`},
		{`error OR *`, `*`},
		// 管道
		{`* | fields _time, _msg, level`, `* | fields _time, _msg, level`},
		{`* | keep level`, `* | fields level`},
		{`* | sort by (_time desc) limit 10`, `* | sort by (_time desc) limit 10`},
		{`* | sort by (fetch_ms, _time) desc offset 5 limit 10`, `* | sort by (fetch_ms, _time) desc offset 5 limit 10`},
		{`* | order by (level) limit 3`, `* | sort by (level) limit 3`},
		{`* | limit 5`, `* | limit 5`},
		{`* | head 5`, `* | limit 5`},
		{`* | limit`, `* | limit 10`},
		{`* | offset 10`, `* | offset 10`},
		{`* | skip 10`, `* | offset 10`},
		{`* | filter level:error`, `* | filter level:error`},
		{`* | where level:error`, `* | filter level:error`},
		{`* | level:error`, `* | filter level:error`},
		{`* | top 5 by (caller)`, `* | top 5 by (caller)`},
		{`* | top caller, level`, `* | top by (caller, level)`},
		{`* | top 3 by (caller) hits as n`, `* | top 3 by (caller) hits as n`},
		{`* | uniq by (level)`, `* | uniq by (level)`},
		{`* | uniq by (level, host) with hits limit 5`, `* | uniq by (level, host) with hits limit 5`},
		{`* | uniq level hits`, `* | uniq by (level) with hits`},
		{`* | stats count()`, `* | stats count(*)`},
		{`* | count()`, `* | stats count(*)`},
		{`* | stats by (component) count() as n`, `* | stats by (component) count(*) as n`},
		{`* | by (component) count()`, `* | stats by (component) count(*)`},
		{`* | stats (component, host) count(level)`, `* | stats by (component, host) count(level)`},
		{`* | stats count_uniq(trace_id) limit 100, count_uniq(a, b)`, `* | stats count_uniq(trace_id) limit 100, count_uniq(a, b)`},
		{`* | stats sum(fetch_ms), avg(fetch_ms) avg_ms, min(fetch_ms), max(fetch_ms)`, `* | stats sum(fetch_ms), avg(fetch_ms) as avg_ms, min(fetch_ms), max(fetch_ms)`},
		{`* | stats median(fetch_ms), quantile(0.9, fetch_ms) as p90`, `* | stats median(fetch_ms), quantile(0.9, fetch_ms) as p90`},
		{`* | stats by (_time:5m) count()`, `* | stats by (_time:5m) count(*)`},
		{`* | stats by (_time:1d offset 8h, level) count()`, `* | stats by (_time:1d offset 8h, level) count(*)`},
		{`error | stats by (component) count() n | sort by (n desc) limit 3 | filter n:>2 | fields component, n`,
			`error | stats by (component) count(*) as n | sort by (n desc) limit 3 | filter n:>2 | fields component, n`},
		{`error;`, `error`},
		// 需要加引号的取值
		{`level:"in"`, `level:"in"`},
		{`k:="2026-12-04"`, `k:="2026-12-04"`},
		{`msg:"a,b"`, `msg:"a,b"`},
		{`"limit"`, `"limit"`},
	}
	for _, c := range cases {
		q, err := Parse(c.in, testNow)
		if err != nil {
			t.Fatalf("%s：解析失败：%v", c.in, err)
		}
		got := q.String()
		if got != c.want {
			t.Fatalf("%s：\n规范化得到 %s\n期望 %s", c.in, got, c.want)
		}
		q2, err := Parse(got, testNow)
		if err != nil {
			t.Fatalf("%s：规范化文本 %s 再解析失败：%v", c.in, got, err)
		}
		if again := q2.String(); again != got {
			t.Fatalf("%s：再规范化得到 %s，与 %s 不同", c.in, again, got)
		}
	}
}

func TestParseTime(t *testing.T) {
	ms := func(s string) int64 {
		tt, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return tt.UnixMilli()
	}
	local := func(layout, s string) int64 {
		tt, err := time.ParseInLocation(layout, s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return tt.UnixMilli()
	}
	cases := []struct {
		in         string
		start, end int64
	}{
		{`_time:5m`, testNow - 5*60_000, testNow},
		{`_time:1h30m`, testNow - 90*60_000, testNow},
		{`_time:[2026-12-04T08:00:00+08:00, 2026-12-04T09:00:00+08:00)`, ms("2026-12-04T00:00:00Z"), ms("2026-12-04T01:00:00Z")},
		{`_time:[2026-12-04T08:00:00Z, 2026-12-04T09:00:00Z]`, ms("2026-12-04T08:00:00Z"), ms("2026-12-04T09:00:01Z")},
		{`_time:(2026-12-04T08:00:00.5Z, 2026-12-04T09:00:00.250Z]`, ms("2026-12-04T08:00:00.501Z"), ms("2026-12-04T09:00:00.251Z")},
		{`_time:2026-12-04`, local("2006-01-02", "2026-12-04"), local("2006-01-02", "2026-12-05")},
		{`_time:2026-12-04Z`, ms("2026-12-04T00:00:00Z"), ms("2026-12-05T00:00:00Z")},
		{`_time:2026-12-04T08`, local("2006-01-02T15", "2026-12-04T08"), local("2006-01-02T15", "2026-12-04T09")},
		{`_time:>2026-12-04T08:00:00Z`, ms("2026-12-04T08:00:00.001Z"), math.MaxInt64/1_000_000 + 1},
		{`_time:<2026-12-04T08:00:00Z`, math.MinInt64 / 1_000_000, ms("2026-12-04T08:00:00Z")},
		{`_time:[now-1h, now)`, testNow - 3600_000, testNow},
		{`_time:5m offset 1h`, testNow - 65*60_000, testNow - 60*60_000},
		{`_time:[1796400000, 1796400060)`, 1796400000_000, 1796400060_000},
	}
	for _, c := range cases {
		f, err := ParseFilter(c.in, testNow)
		if err != nil {
			t.Fatalf("%s：%v", c.in, err)
		}
		tm, ok := f.Filters[0].(*Time)
		if !ok || len(f.Filters) != 1 {
			t.Fatalf("%s：不是单个时间条件：%s", c.in, f)
		}
		if tm.Start != c.start || tm.End != c.end {
			t.Fatalf("%s：得到 [%d, %d)，期望 [%d, %d)", c.in, tm.Start, tm.End, c.start, c.end)
		}
	}
}

// 设计 6.5 表中“不做”的每一项，以及其余不支持的写法，都报中文错误，不悄悄忽略。
func TestParseUnsupported(t *testing.T) {
	cases := map[string]string{
		`* | extract "<ip> "`:                 "暂不支持管道 extract",
		`* | unpack_json`:                     "暂不支持管道 unpack_json",
		`* | unpack_logfmt`:                   "暂不支持管道 unpack_logfmt",
		`* | math a+1 as b`:                   "暂不支持管道 math",
		`* | format "<a>" as b`:               "暂不支持管道 format",
		`* | join by (a) (*)`:                 "暂不支持管道 join",
		`* | union (*)`:                       "暂不支持管道 union",
		`* | stream_context before 5`:         "暂不支持管道 stream_context",
		`* | running_stats count()`:           "暂不支持管道 running_stats",
		`* | total_stats count()`:             "暂不支持管道 total_stats",
		`* | stats histogram(fetch_ms)`:       "暂不支持统计函数 histogram",
		`* | stats rate()`:                    "暂不支持统计函数 rate",
		`* | stats count() if (error)`:        "暂不支持统计函数的 if",
		`* | stats by (fetch_ms:100) count()`: "只有 _time 支持分桶",
		`* | stats sum(*)`:                    "sum 要写出字段名",
		`* | stats sum(fetch*)`:               "通配字段",
		`* | sort limit 10`:                   "sort 要写 by",
		`* | sort by (a) rank`:                "暂不支持 sort 的 rank",
		`* | sort by (a) partition by (b)`:    "暂不支持 sort 的 partition",
		`* | top 3 by (a) rank`:               "暂不支持 top 的 rank",
		`* | uniq by (a) filter x`:            "暂不支持 uniq 的 filter",
		`* | fields a*`:                       "通配的字段名",
		`seq("a", "b")`:                       "暂不支持过滤函数 seq",
		`len_range(1, 5)`:                     "暂不支持过滤函数 len_range",
		`a:ipv4_range("1.2.3.0/24")`:          "暂不支持过滤函数 ipv4_range",
		`a:contains_all(x, y)`:                "暂不支持过滤函数 contains_all",
		`_time:day_range[08:00, 18:00)`:       "暂不支持 _time:day_range",
		`_stream_id:abc`:                      "暂不支持 _stream_id",
		`*:error`:                             "通配的字段名",
		`foo*:error`:                          "通配的字段名",
		`a:in(* | fields a)`:                  "in(…)",
		`options(concurrency=2) error`:        "暂不支持查询选项",
		`fetch_ms:>abc`:                       "不是数值",
		`fetch_ms:range[a, 5]`:                "不是数值",
		`level:error | foo bar`:               "不认识的管道",
		`(error`:                              "缺少 ')'",
		`error)`:                              "多余的内容",
		``:                                    "缺少过滤条件",
		`{component~"x"}`:                     "不支持",
		`* | stats count() as n, sum(a) as n`: "重名",
	}
	for in, want := range cases {
		_, err := Parse(in, testNow)
		if err == nil {
			t.Fatalf("%s：应当报错", in)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s：报错 %q，期望含 %q", in, err, want)
		}
	}
}

// 关键字不跟括号时与 VictoriaLogs 一样当普通词。
func TestParseKeywordsAsWords(t *testing.T) {
	for in, want := range map[string]string{
		`seq`:      `"seq"`,
		`a:range`:  `a:"range"`,
		`in`:       `"in"`,
		`exact`:    `"exact"`,
		`_time`:    `_time`,
		`a:_time`:  `a:_time`,
		`_stream`:  `_stream`,
		`i`:        `"i"`,
		`re`:       `"re"`,
		`err:abc`:  `err:abc`,
		`a:b:c`:    `a:"b:c"`,
		`a-b.c/d`:  `"a-b.c/d"`,
		`'single'`: `single`,
	} {
		q, err := Parse(in, testNow)
		if err != nil {
			t.Fatalf("%s：%v", in, err)
		}
		if got := q.String(); got != want {
			t.Fatalf("%s：得到 %s，期望 %s", in, got, want)
		}
	}
}

// 深嵌套的括号与 NOT 报错而不是把栈撑爆（Go 的栈溢出会直接让进程退出）。
func TestParseNestingDepth(t *testing.T) {
	for _, text := range []string{
		strings.Repeat("(", 1_000_000) + "x",
		strings.Repeat("-", 1_000_000) + "x",
		strings.Repeat("not ", 200) + "x",
	} {
		if _, err := Parse(text, 0); err == nil || !strings.Contains(err.Error(), "嵌套超过 100 层") {
			t.Fatalf("%.20q…：%v", text, err)
		}
	}
	if _, err := Parse(strings.Repeat("(", 100)+"x"+strings.Repeat(")", 100), 0); err != nil {
		t.Fatalf("100 层应当可以：%v", err)
	}
	if _, err := Parse(strings.Repeat("(a OR -", 60)+"x"+strings.Repeat(")", 60), 0); err == nil {
		t.Fatal("括号与 NOT 交替 120 层应当报错")
	}
}
