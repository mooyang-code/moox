package query

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// pipeRows 是管道测试的数据：testDay 起每分钟一行，共 9 行。
//
//	i  流                  级别   fetch_ms  消息
//	0  trade@overseas      info   100       order filled
//	1  trade@overseas      error  250       order rejected
//	2  trade@overseas      info   （没有）  heartbeat
//	3  admin@control       warn   30        slow request
//	4  admin@control       info   abc       request done
//	5  admin@control       error  1000      request failed
//	6  collector@control   info   75        fetch ok
//	7  collector@control   info   250       fetch ok
//	8  collector@control   warn   5         fetch slow
func pipeRows() []storage.Row {
	specs := []struct{ stream, level, fetch, msg string }{
		{"trade@overseas", "info", "100", "order filled"},
		{"trade@overseas", "error", "250", "order rejected"},
		{"trade@overseas", "info", "", "heartbeat"},
		{"admin@control", "warn", "30", "slow request"},
		{"admin@control", "info", "abc", "request done"},
		{"admin@control", "error", "1000", "request failed"},
		{"collector@control", "info", "75", "fetch ok"},
		{"collector@control", "info", "250", "fetch ok"},
		{"collector@control", "warn", "5", "fetch slow"},
	}
	rows := make([]storage.Row, len(specs))
	for i, s := range specs {
		rows[i] = storage.Row{Stream: s.stream, Boot: "b", Seq: uint64(i + 1), Time: testDay + int64(i)*60_000, Level: s.level, Msg: s.msg}
		if s.fetch != "" {
			rows[i].Fields = []storage.Field{{Key: "fetch_ms", Value: s.fetch}}
		}
	}
	return rows
}

func pipeEngine(t *testing.T, opts Options) *Engine {
	t.Helper()
	s := openStore(t)
	writeRows(t, s, pipeRows(), 3)
	return New(s, opts)
}

func runQuery(t *testing.T, e *Engine, text string) Page {
	t.Helper()
	page, err := e.Query(context.Background(), Request{Start: testDay - dayMillis, End: testDay + dayMillis, LogsQL: text})
	if err != nil {
		t.Fatalf("%q：%v", text, err)
	}
	if page.HasMore || page.Next != "" {
		t.Fatalf("%q：带管道的查询不应翻页（has_more=%v，next=%q）", text, page.HasMore, page.Next)
	}
	return page
}

// 统计管道与各统计函数（结果表的列名、行与取值）。
func TestStatsPipes(t *testing.T) {
	e := pipeEngine(t, Options{})
	cases := []struct {
		query   string
		columns []string
		rows    [][]string
	}{
		{"* | stats count()", []string{"count(*)"}, [][]string{{"9"}}},
		{"* | stats count() as n, count(fetch_ms) as c", []string{"n", "c"}, [][]string{{"9", "8"}}},
		{
			"* | stats by (component) count() as n, count_uniq(level), sum(fetch_ms), avg(fetch_ms), min(fetch_ms), max(fetch_ms), median(fetch_ms), quantile(0.9, fetch_ms)",
			[]string{"component", "n", "count_uniq(level)", "sum(fetch_ms)", "avg(fetch_ms)", "min(fetch_ms)", "max(fetch_ms)", "median(fetch_ms)", "quantile(0.9, fetch_ms)"},
			[][]string{
				{"admin", "3", "3", "1030", "515", "30", "abc", "1000", "abc"},
				{"collector", "3", "2", "330", "110", "5", "250", "75", "250"},
				{"trade", "3", "2", "350", "175", "", "250", "100", "250"}, // 没有字段的行取空值，参与 min、分位
			},
		},
		{"* | stats count_uniq(level) limit 2 as u", []string{"u"}, [][]string{{"2"}}},
		{"* | stats sum(level) as s, avg(level) as a", []string{"s", "a"}, [][]string{{"NaN", "NaN"}}},
		{"* | stats min(_time) as lo, max(_time) as hi", []string{"lo", "hi"}, [][]string{{"2026-12-03T00:00:00Z", "2026-12-03T00:08:00Z"}}},
		{"* | stats by (_time:5m) count() as n", []string{"_time", "n"}, [][]string{{"2026-12-03T00:00:00Z", "5"}, {"2026-12-03T00:05:00Z", "4"}}},
		{"* | stats by (_time:1h offset 30m) count() as n", []string{"_time", "n"}, [][]string{{"2026-12-02T23:30:00Z", "9"}}},
		{"* | stats by (_stream, level) count() as n | filter level:=error", []string{"_stream", "level", "n"}, [][]string{
			{`{component="admin",host="control"}`, "error", "1"},
			{`{component="trade",host="overseas"}`, "error", "1"},
		}},
		{"host:=control | stats by (host) count() as n", []string{"host", "n"}, [][]string{{"control", "6"}}},
		{"nosuchword | stats count() as n, sum(fetch_ms) as s", []string{"n", "s"}, [][]string{{"0", "NaN"}}},
		{"nosuchword | stats by (level) count()", []string{"level", "count(*)"}, [][]string{}},
		{"* | top 2 by (level)", []string{"level", "hits"}, [][]string{{"info", "5"}, {"error", "2"}}},
		{"* | top by (component) hits as n", []string{"component", "n"}, [][]string{{"admin", "3"}, {"collector", "3"}, {"trade", "3"}}},
		{"* | uniq by (level)", []string{"level"}, [][]string{{"error"}, {"info"}, {"warn"}}},
		{"* | uniq by (level) with hits limit 2", []string{"level", "hits"}, [][]string{{"error", "2"}, {"info", "5"}}},
		{"* | stats by (level) count() as n | filter n:>=2 | sort by (n desc, level) limit 10", []string{"level", "n"}, [][]string{{"info", "5"}, {"error", "2"}, {"warn", "2"}}},
		{"* | stats by (level) count() as n | fields n, nosuch", []string{"n", "nosuch"}, [][]string{{"2", ""}, {"5", ""}, {"2", ""}}}, // 表里没有的列取空值
		{"* | stats by (level) count() as n | stats count() as groups, sum(n) as total", []string{"groups", "total"}, [][]string{{"3", "9"}}},
		{"* | stats by (level) count() as n | sort by (n) limit 1 | fields level", []string{"level"}, [][]string{{"error"}}},
		{"* | stats by (level) count() as n | offset 1 | limit 1", []string{"level", "n"}, [][]string{{"info", "5"}}},
		{"* | fields level | stats count(fetch_ms) as c", []string{"c"}, [][]string{{"0"}}}, // fields 之后没有 fetch_ms
		{"* | limit 3 | stats count() as n", []string{"n"}, [][]string{{"3"}}},
	}
	for _, c := range cases {
		page := runQuery(t, e, c.query)
		if !reflect.DeepEqual(page.Columns, c.columns) || !reflect.DeepEqual(page.Table, c.rows) || page.Rows != nil {
			t.Fatalf("%q：\n列 %q\n行 %q\n期望列 %q\n期望行 %q（另有 %d 行结果）", c.query, page.Columns, page.Table, c.columns, c.rows, len(page.Rows))
		}
	}
}

func rowSeqs(rows []Row) []uint64 {
	out := make([]uint64, len(rows))
	for i := range rows {
		out[i] = rows[i].Seq
	}
	return out
}

// 行结果的管道：sort、limit、offset、filter、fields（序号 = 表里的 i + 1）。
func TestRowPipes(t *testing.T) {
	e := pipeEngine(t, Options{})
	cases := []struct {
		query string
		seqs  []uint64
	}{
		{"* | limit 2", []uint64{9, 8}}, // 按请求的方向（默认新的在前）
		{"* | head 2", []uint64{9, 8}},
		{"* | limit 0", []uint64{}},
		{"* | head 0", []uint64{}},
		{"* | offset 3 | limit 0", []uint64{}},
		{"* | offset 7", []uint64{2, 1}},
		{"* | offset 1 | limit 2", []uint64{8, 7}},
		{"* | limit 3 | offset 1", []uint64{8, 7}},
		{"* | filter level:=error", []uint64{6, 2}},
		{"* | where level:=error component:=trade", []uint64{2}},
		{"* | fields level | filter fetch_ms:>0", []uint64{}},       // 投影之后没有 fetch_ms
		{"* | sort by (fetch_ms desc) limit 3", []uint64{5, 6, 8}},  // abc > 1000 > 250；250 相同时新的在前
		{"* | sort by (fetch_ms) offset 1 limit 2", []uint64{9, 4}}, // 空值最小
		{"* | sort by (fetch_ms) desc limit 2", []uint64{5, 6}},
		{"* | sort by (_time) | limit 2", []uint64{1, 2}},
		{"* | sort by (component, _time desc) limit 4", []uint64{6, 5, 4, 9}},
		{"* | filter fetch_ms:>50 | sort by (fetch_ms) limit 10 | limit 2", []uint64{7, 1}},
		{"* | limit 5 | sort by (level, _time) limit 10", []uint64{6, 5, 7, 8, 9}},
		{"level:=info | sort by (_msg) limit 10 | filter fetch", []uint64{8, 7}},
	}
	for _, c := range cases {
		page := runQuery(t, e, c.query)
		if got := rowSeqs(page.Rows); !reflect.DeepEqual(got, c.seqs) || page.Columns != nil {
			t.Fatalf("%q：序号 %v，期望 %v", c.query, got, c.seqs)
		}
	}

	// fields 只留下列出的内容，行标识照旧
	page := runQuery(t, e, "* | sort by (fetch_ms desc) limit 1 | fields fetch_ms, component")
	r := page.Rows[0]
	if r.Msg != "" || r.Level != "" || len(r.Fields) != 1 || r.Fields[0].Value != "abc" || r.Component != "admin" || r.Seq != 5 || r.Cursor != "" {
		t.Fatalf("投影后的行 %+v", r)
	}
	// 纯 fields 照常翻页，只读投影里的列
	paged, err := e.Query(context.Background(), Request{Start: testDay - dayMillis, End: testDay + dayMillis, LogsQL: "* | fields level", Limit: 4})
	if err != nil || len(paged.Rows) != 4 || !paged.HasMore || paged.Rows[0].Msg != "" || paged.Rows[0].Level != "warn" || paged.Next == "" {
		t.Fatalf("纯 fields 的一页 %+v，错误 %v", paged, err)
	}
}

// 各项上限与报错文字。
func TestPipeLimits(t *testing.T) {
	e := pipeEngine(t, Options{})
	ctx := context.Background()
	query := func(e *Engine, text string) error {
		_, err := e.Query(ctx, Request{Start: testDay - dayMillis, End: testDay + 2*dayMillis, LogsQL: text})
		return err
	}
	for text, want := range map[string]string{
		"* | sort by (_time)":                    "sort 必须带 limit（最多 1000）",
		"* | sort by (_time) limit 1001":         "sort 的 limit 最多 1000，收到 1001",
		"* | stats count() | sort by (n)":        "sort 必须带 limit（最多 1000）",
		"* | limit 1 | sort by (_time) offset 2": "sort 必须带 limit（最多 1000）",
	} {
		if err := query(e, text); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q：%v，期望含 %q", text, err, want)
		}
	}
	if _, err := e.Query(ctx, Request{Start: testDay, End: testDay + dayMillis, LogsQL: "* | limit 1", Cursor: encodeCursor(key{time: testDay})}); err == nil ||
		!strings.Contains(err.Error(), "带管道的查询不翻页，不能带游标") {
		t.Fatalf("带管道还带游标：%v", err)
	}

	// 1 万零 1 个不同取值
	s := openStore(t)
	var rows []storage.Row
	for i := range MaxGroups + 1 {
		rows = append(rows, storage.Row{Stream: "a@h", Boot: "b", Seq: uint64(i + 1), Time: testDay + int64(i), Level: "info", Msg: "m",
			Fields: []storage.Field{{Key: "k", Value: fmt.Sprint(i)}}})
	}
	writeRows(t, s, rows, 2)
	big := New(s, Options{})
	for text, want := range map[string]error{
		"* | stats by (k) count()":  ErrTooManyGroups,
		"* | uniq by (k)":           ErrResultTooLarge, // 表超过 1 万行
		"* | limit 1001":            ErrResultTooLarge,
		"* | filter m":              ErrResultTooLarge, // 不翻页的行结果超过 1000 行
		"* | offset 5 | limit 1001": ErrResultTooLarge,
	} {
		if err := query(big, text); !errors.Is(err, want) {
			t.Fatalf("%q：%v，期望 %v", text, err, want)
		}
	}
	if ErrTooManyGroups.Error() != "stats 分组超过 1 万组，请缩小时间范围、加条件或减少分组" ||
		ErrResultTooLarge.Error() != "结果太大，请缩小时间范围、加条件或减少分组" {
		t.Fatal("报错文字变了")
	}
	if err := query(big, "* | limit 1000"); err != nil {
		t.Fatalf("正好 1000 行不应报错：%v", err)
	}
	if err := query(big, "* | stats by (k) count() | limit 10"); !errors.Is(err, ErrTooManyGroups) {
		t.Fatalf("分组超限要在聚合时报错：%v", err)
	}

	// 内存上限与超时
	small := New(s, Options{MemoryBytes: 64 << 10})
	for _, text := range []string{"* | stats by (k) count()", "* | sort by (k) limit 1000", "* | stats quantile(0.5, k)"} {
		if err := query(small, text); !errors.Is(err, ErrTooLarge) || err.Error() != "结果太大，请缩小时间范围或加条件" {
			t.Fatalf("%q 超内存：%v", text, err)
		}
	}
	// 正序扫描时按时间倒序取前几行，几乎每行都替换堆顶；出堆要把入堆时记的账全部减回，
	// 否则 1 万行就会把 64KiB 的上限记满
	if err := query(small, "* | sort by (_time desc) limit 1"); err != nil {
		t.Fatalf("倒序取 1 行不应超内存：%v", err)
	}
	slow := New(s, Options{Timeout: time.Nanosecond})
	if err := query(slow, "* | stats by (k) count()"); !errors.Is(err, ErrTimeout) || !strings.HasPrefix(err.Error(), "查询超时，请缩小时间范围或加条件") {
		t.Fatalf("超时：%v", err)
	}
}

// 时间范围截完为空时也照常执行管道：不带分组的 stats 仍有一行。
func TestPipesOnEmptyRange(t *testing.T) {
	e := pipeEngine(t, Options{})
	page, err := e.Query(context.Background(), Request{Start: 1, End: 2, LogsQL: "* | stats count() as n"})
	if err != nil || !reflect.DeepEqual(page.Table, [][]string{{"0"}}) {
		t.Fatalf("%+v，错误 %v", page, err)
	}
}

// Facets：各字段前 10 个取值，条数多的在前、条数相同按取值升序，空值不算；条件与 Hits 相同。
func TestFacets(t *testing.T) {
	e := pipeEngine(t, Options{})
	f, err := e.Facets(context.Background(), testDay-dayMillis, testDay+dayMillis, Filter{}, "* | stats count()")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]FacetValue{}
	for _, facet := range f.Facets {
		got[facet.Field] = facet.Values
	}
	want := map[string][]FacetValue{
		"component": {{"admin", 3}, {"collector", 3}, {"trade", 3}},
		"host":      {{"control", 6}, {"overseas", 3}},
		"level":     {{"info", 5}, {"error", 2}, {"warn", 2}},
		"caller":    {},
		"event":     {},
	}
	if !reflect.DeepEqual(got, want) || f.LogsQL != "*" || len(f.Facets) != 5 || f.Facets[0].Field != "component" {
		t.Fatalf("Facets %+v（%q）", got, f.LogsQL)
	}
	f, err = e.Facets(context.Background(), testDay-dayMillis, testDay+dayMillis, Filter{Levels: []string{"error"}}, "")
	if err != nil || !reflect.DeepEqual(f.Facets[0].Values, []FacetValue{{"admin", 1}, {"trade", 1}}) {
		t.Fatalf("按级别过滤的 Facets %+v，错误 %v", f.Facets, err)
	}
	if _, err := e.Facets(context.Background(), testDay, testDay+1, Filter{Levels: []string{"error"}}, "error"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("结构化条件与 LogsQL 同时给出：%v", err)
	}
}

// quantile 每组最多留 1 万个样本（蓄水池抽样，与 VictoriaLogs 相同）：超过时结果是近似值，0 与 1 分位仍是精确的最小、最大值。
func TestQuantileSampling(t *testing.T) {
	tbl := newTable([]string{"v"})
	row := &tableRow{t: tbl}
	state := func(phi float64) funcState {
		return newFuncState(&logsql.StatsFunc{Name: "quantile", Fields: []string{"v"}, Phi: phi})
	}
	median, lo, hi := state(0.5), state(0), state(1)
	const n = 50000
	mem := 0
	for i := range n {
		row.row = []string{strconv.Itoa((i * 7919) % n)}
		mem = median.update(row)
		lo.update(row)
		hi.update(row)
	}
	if got := len(median.(*quantileState).samples); got != maxQuantileSamples {
		t.Fatalf("样本数 %d", got)
	}
	m, _ := strconv.Atoi(median.result())
	if m < n/2-n/20 || m > n/2+n/20 || lo.result() != "0" || hi.result() != strconv.Itoa(n-1) {
		t.Fatalf("中位数 %d、最小 %s、最大 %s（最后一次更新新增内存 %d）", m, lo.result(), hi.result(), mem)
	}
}
