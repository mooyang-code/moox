package query

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// 参照实现里的字段取值：虚拟字段按流名取，其余同 fieldValue。
func refValue(r *storage.Row, field string) string {
	component, host, _ := strings.Cut(r.Stream, "@")
	switch field {
	case logsql.FieldComponent:
		return component
	case logsql.FieldHost:
		return host
	}
	return fieldValue(r, field)
}

// refWords 按“字母、数字、下划线以外的字符”切词（与 VictoriaLogs 的词边界相同）。
func refWords(s string) []string {
	return strings.FieldsFunc(s, func(c rune) bool { return !storage.IsTokenRune(c) })
}

func refHasWord(s, w string) bool { return slices.Contains(refWords(s), w) }

func refHasWordPrefix(s, p string) bool {
	return slices.ContainsFunc(refWords(s), func(w string) bool { return strings.HasPrefix(w, p) })
}

func refNumber(r *storage.Row, field string) (float64, bool) {
	v := refValue(r, field)
	if v == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(v, 64)
	return f, err == nil
}

// refAtom 是一个原子条件的 LogsQL 写法与独立写出的判断。
type refAtom struct {
	text  string
	match func(r *storage.Row) bool
}

var refAtoms = func() []refAtom {
	field := func(name string) func(r *storage.Row) string {
		return func(r *storage.Row) string { return refValue(r, name) }
	}
	msg, level, caller, event, trace := field(storage.ColMsg), field(storage.ColLevel), field(storage.ColCaller), field(storage.ColEvent), field(storage.ColTraceID)
	component, host := field(logsql.FieldComponent), field(logsql.FieldHost)
	callerRe := regexp.MustCompile("file[12]")
	msgRe := regexp.MustCompile("err.r")
	num := func(name string, ok func(float64) bool) func(r *storage.Row) bool {
		return func(r *storage.Row) bool { v, has := refNumber(r, name); return has && ok(v) }
	}
	return []refAtom{
		{"error", func(r *storage.Row) bool { return refHasWord(msg(r), "error") }},
		{"timeout", func(r *storage.Row) bool { return refHasWord(msg(r), "timeout") }},
		{"timeo*", func(r *storage.Row) bool { return refHasWordPrefix(msg(r), "timeo") }},
		{"dataset_a", func(r *storage.Row) bool { return refHasWord(msg(r), "dataset_a") }},
		{"rror", func(r *storage.Row) bool { return refHasWord(msg(r), "rror") }}, // 不是完整词：一行也不中
		{"扫描", func(r *storage.Row) bool { return strings.Contains(msg(r), "扫描") }},
		{`"应用行"`, func(r *storage.Row) bool { return strings.Contains(msg(r), "应用行") }},
		{"i(ERROR)", func(r *storage.Row) bool { return refHasWord(strings.ToLower(msg(r)), "error") }},
		{`_msg:~"err.r"`, func(r *storage.Row) bool { return msgRe.MatchString(msg(r)) }},
		{"level:=error", func(r *storage.Row) bool { return level(r) == "error" }},
		{"level:warn", func(r *storage.Row) bool { return refHasWord(level(r), "warn") }},
		{"level:in(warn, fatal)", func(r *storage.Row) bool { return level(r) == "warn" || level(r) == "fatal" }},
		{"component:=trade", func(r *storage.Row) bool { return component(r) == "trade" }},
		{"component:=admin", func(r *storage.Row) bool { return component(r) == "admin" }},
		{"component:in(trade, collector)", func(r *storage.Row) bool { return component(r) == "trade" || component(r) == "collector" }},
		{"host:=control", func(r *storage.Row) bool { return host(r) == "control" }},
		{`host:~"stor"`, func(r *storage.Row) bool { return strings.Contains(host(r), "stor") }},
		{`{component="trade"}`, func(r *storage.Row) bool { return component(r) == "trade" }},
		{`{host in ("control", "storage")}`, func(r *storage.Row) bool { return host(r) == "control" || host(r) == "storage" }},
		{`{component=~"st.*", host!="overseas"}`, func(r *storage.Row) bool { return strings.HasPrefix(component(r), "st") && host(r) != "overseas" }},
		{`_stream:{component="admin"}`, func(r *storage.Row) bool { return component(r) == "admin" }},
		{`caller:~"file[12]"`, func(r *storage.Row) bool { return callerRe.MatchString(caller(r)) }},
		{"caller:view*", func(r *storage.Row) bool { return refHasWordPrefix(caller(r), "view") }},
		{"event:*", func(r *storage.Row) bool { return event(r) != "" }},
		{`event:""`, func(r *storage.Row) bool { return event(r) == "" }},
		{"trace_id:=c0ffee", func(r *storage.Row) bool { return trace(r) == "c0ffee" }},
		{"trace_id:task", func(r *storage.Row) bool { return refHasWord(trace(r), "task") }},
		{"boot:=boot1", func(r *storage.Row) bool { return refValue(r, storage.ColBoot) == "boot1" }},
		{"k0:*", func(r *storage.Row) bool { return refValue(r, "k0") != "" }},
		{"k0:>1", num("k0", func(v float64) bool { return v > 1 })},
		{"k1:<=1", num("k1", func(v float64) bool { return v <= 1 })},
		{"k0:range[1, 2]", num("k0", func(v float64) bool { return v >= 1 && v <= 2 })},
		{"k1:range(0, 2)", num("k1", func(v float64) bool { return v > 0 && v < 2 })},
	}
}()

// randomExpr 随机组合原子条件：AND、OR、NOT 嵌套最多 depth 层。
func randomExpr(rng *rand.Rand, depth int) (string, func(r *storage.Row) bool) {
	if depth == 0 || rng.IntN(100) < 45 {
		a := refAtoms[rng.IntN(len(refAtoms))]
		return a.text, a.match
	}
	switch rng.IntN(3) {
	case 0, 1:
		n := 2 + rng.IntN(2)
		texts := make([]string, n)
		matches := make([]func(r *storage.Row) bool, n)
		for i := range n {
			texts[i], matches[i] = randomExpr(rng, depth-1)
		}
		or := rng.IntN(2) == 0
		sep := " "
		if or {
			sep = " OR "
		} else if rng.IntN(2) == 0 {
			sep = " AND "
		}
		return "(" + strings.Join(texts, sep) + ")", func(r *storage.Row) bool {
			for _, m := range matches {
				if m(r) == or {
					return or
				}
			}
			return !or
		}
	default:
		text, m := randomExpr(rng, depth-1)
		prefix := []string{"-", "!", "NOT "}[rng.IntN(3)]
		return prefix + "(" + text + ")", func(r *storage.Row) bool { return !m(r) }
	}
}

// refQuery 是暴力参照：逐行判断，按方向排好。
func refQuery(rows []storage.Row, start, end int64, match func(r *storage.Row) bool, asc bool) []storage.Row {
	var out []storage.Row
	for i := range rows {
		if r := &rows[i]; r.Time >= start && r.Time < end && match(r) {
			out = append(out, *r)
		}
	}
	slices.SortFunc(out, func(a, b storage.Row) int {
		c := compareKey(rowKey(&a), rowKey(&b))
		if asc {
			return c
		}
		return -c
	})
	return out
}

func projectStorageRow(r storage.Row, fields []string) storage.Row {
	keep := func(name string, v string) string {
		if slices.Contains(fields, name) {
			return v
		}
		return ""
	}
	r.Msg, r.Level, r.Caller, r.Event, r.TraceID = keep(storage.ColMsg, r.Msg), keep(storage.ColLevel, r.Level),
		keep(storage.ColCaller, r.Caller), keep(storage.ColEvent, r.Event), keep(storage.ColTraceID, r.TraceID)
	r.Fields = slices.DeleteFunc(slices.Clone(r.Fields), func(f storage.Field) bool { return !slices.Contains(fields, f.Key) })
	return r
}

func compareRows(t *testing.T, label string, got []Row, want []storage.Row) {
	t.Helper()
	gotRows := make([]storage.Row, len(got))
	for i := range got {
		gotRows[i] = toStorageRow(got[i])
	}
	gotRows, want = normalizeFields(gotRows), normalizeFields(want)
	if len(gotRows) != len(want) {
		t.Fatalf("%s：得到 %d 行，期望 %d 行", label, len(gotRows), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(gotRows[i], want[i]) {
			t.Fatalf("%s 第 %d 行：\n得到 %+v\n期望 %+v", label, i, gotRows[i], want[i])
		}
	}
}

// 随机 LogsQL 条件（各种节点、虚拟字段、AND/OR/NOT 嵌套、顶层 _time、fields 投影）与独立写出的暴力参照对照，
// 正序、倒序都逐页翻完、不重不漏；不带管道时 Hits 与 Facets 的合计等于总行数。
func TestLogsQLMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	s := openStore(t)
	rows := genRows(rng, 5000)
	writeRows(t, s, rows, 30)
	e := New(s, Options{})
	nonEmpty, partial := 0, 0
	for round := range 150 {
		text, match := randomExpr(rng, 3)
		start, end := testDay-dayMillis, testDay+2*dayMillis
		if rng.IntN(3) == 0 {
			start = testDay - dayMillis + rng.Int64N(2*dayMillis)
			end = start + 1 + rng.Int64N(dayMillis)
		}
		lo, hi := start, end
		if rng.IntN(3) == 0 { // 顶层 _time 与请求的范围取交集
			lo = testDay - dayMillis + rng.Int64N(3*dayMillis)
			hi = lo + rng.Int64N(dayMillis)
			text = fmt.Sprintf("_time:[%s, %s) %s", formatRowTime(lo), formatRowTime(hi), text)
			lo, hi = max(lo, start), min(hi, end)
		}
		var fields []string
		if rng.IntN(5) == 0 {
			fields = []string{storage.ColLevel, "k0", logsql.FieldComponent}
			text += " | fields level, k0, component"
		}
		for _, asc := range []bool{false, true} {
			label := fmt.Sprintf("第 %d 轮 %q asc=%v", round, text, asc)
			want := refQuery(rows, lo, hi, match, asc)
			if fields != nil {
				for i := range want {
					want[i] = projectStorageRow(want[i], fields)
				}
			}
			got, _ := fetchAll(t, e, Request{Start: start, End: end, LogsQL: text, Limit: 1 + rng.IntN(300), Asc: asc})
			compareRows(t, label, got, want)
		}
		filterText := strings.TrimSuffix(text, " | fields level, k0, component")
		hits, err := e.Hits(context.Background(), start, end, Filter{}, text)
		if err != nil {
			t.Fatal(err)
		}
		total := len(refQuery(rows, lo, hi, match, true))
		if total > 0 {
			nonEmpty++
		}
		if total > 0 && total < len(refQuery(rows, lo, hi, func(*storage.Row) bool { return true }, true)) {
			partial++
		}
		if hits.Total != total || hits.LogsQL != mustNormalize(t, filterText) {
			t.Fatalf("第 %d 轮 %q：Hits 合计 %d（%q），期望 %d", round, text, hits.Total, hits.LogsQL, total)
		}
		facets, err := e.Facets(context.Background(), start, end, Filter{}, text)
		if err != nil {
			t.Fatal(err)
		}
		var sum uint64
		for _, v := range facets.Facets[2].Values { // level 只有 4 个取值，前 10 个就是全部
			sum += v.Hits
		}
		if sum != uint64(total) {
			t.Fatalf("第 %d 轮 %q：Facets 的 level 合计 %d，期望 %d", round, text, sum, total)
		}
	}
	// 随机条件要有足够多“查出一部分行”的轮次，对照才有意义
	if nonEmpty < 80 || partial < 60 {
		t.Fatalf("有结果的轮次 %d、只查出一部分的轮次 %d，太少", nonEmpty, partial)
	}
	t.Logf("150 轮里有结果 %d 轮，只查出一部分 %d 轮", nonEmpty, partial)
}

func mustNormalize(t *testing.T, text string) string {
	t.Helper()
	q, err := logsql.Parse(text, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return q.String()
}

// component:=x 与 {component="x"}、结构化条件的“字段等于”结果相同；-component:=x 是其余的行。
func TestVirtualFieldsAsStreamFilter(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	s := openStore(t)
	rows := genRows(rng, 2000)
	writeRows(t, s, rows, 10)
	e := New(s, Options{})
	start, end := testDay-dayMillis, testDay+2*dayMillis
	query := func(req Request) []Row {
		req.Start, req.End, req.Limit = start, end, MaxLimit
		got, _ := fetchAll(t, e, req)
		return got
	}
	byTag := query(Request{LogsQL: `{component="trade"}`})
	byField := query(Request{LogsQL: "component:=trade"})
	byStructured := query(Request{Filter: Filter{Fields: map[string]string{"component": "trade"}}})
	want := refQuery(rows, start, end, func(r *storage.Row) bool { return strings.HasPrefix(r.Stream, "trade@") }, false)
	if len(want) == 0 {
		t.Fatal("测试数据里没有 trade")
	}
	compareRows(t, "{component=\"trade\"}", byTag, want)
	compareRows(t, "component:=trade", byField, want)
	compareRows(t, "结构化 component=trade", byStructured, want)
	compareRows(t, "-component:=trade", query(Request{LogsQL: "-component:=trade"}),
		refQuery(rows, start, end, func(r *storage.Row) bool { return !strings.HasPrefix(r.Stream, "trade@") }, false))
	compareRows(t, "host:=control OR level:=fatal", query(Request{LogsQL: "host:=control OR level:=fatal"}),
		refQuery(rows, start, end, func(r *storage.Row) bool { return strings.HasSuffix(r.Stream, "@control") || r.Level == "fatal" }, false))

	// 顶层的组件条件按块的流名跳过，不读块
	page, err := e.Query(context.Background(), Request{Start: start, End: end, LogsQL: "component:=nosuch"})
	if err != nil || len(page.Rows) != 0 || page.Stats.BlocksRead != 0 || page.Stats.SkippedByRange == 0 {
		t.Fatalf("component:=nosuch：%d 行，读了 %d 块，按流跳过 %d 块，错误 %v", len(page.Rows), page.Stats.BlocksRead, page.Stats.SkippedByRange, err)
	}
}

// 只有顶层的、不会漏查的条件才用布隆过滤器跳块；不是完整词的子串、OR 与 NOT 之下的条件都逐行判断。
func TestBlockCondsOnlyWhenSafe(t *testing.T) {
	cases := []struct {
		text  string
		conds int
	}{
		{"error", 1},
		{"error timeout", 2},
		{"level:=error", 1},
		{"扫描失败", 1},
		{"*rror*", 0},
		{"*扫描*", 1},
		{"err*", 0},
		{"i(error)", 0},
		{"-error", 0},
		{"error OR timeout", 0},
		{"(error timeout) OR level:=fatal", 0},
		{`_msg:~"error"`, 0},
		{"component:=trade", 0},
		{"k0:>1", 0},
	}
	for _, c := range cases {
		got, err := compile(testDay, testDay+dayMillis, testNow, condition{logsql: c.text, pipes: true})
		if err != nil {
			t.Fatalf("%q：%v", c.text, err)
		}
		if len(got.conds) != c.conds {
			t.Fatalf("%q：跳块条件 %+v，期望 %d 个", c.text, got.conds, c.conds)
		}
	}

	// 不是完整词的子串与 NOT 之下的条件不能让块被跳过
	rng := rand.New(rand.NewPCG(7, 8))
	s := openStore(t)
	rows := genRows(rng, 1000)
	writeRows(t, s, rows, 5)
	e := New(s, Options{})
	start, end := testDay-dayMillis, testDay+2*dayMillis
	for _, c := range []struct {
		text  string
		match func(r *storage.Row) bool
	}{
		{"*rror*", func(r *storage.Row) bool { return strings.Contains(r.Msg, "rror") }},
		{"-timeout", func(r *storage.Row) bool { return !refHasWord(r.Msg, "timeout") }},
		{"-(error OR 扫描)", func(r *storage.Row) bool { return !refHasWord(r.Msg, "error") && !strings.Contains(r.Msg, "扫描") }},
	} {
		got, _ := fetchAll(t, e, Request{Start: start, End: end, LogsQL: c.text, Limit: MaxLimit})
		compareRows(t, c.text, got, refQuery(rows, start, end, c.match, false))
	}
}

// _time 只能写在顶层 AND 下。
func TestTimeOnlyAtTopLevel(t *testing.T) {
	s := openStore(t)
	e := New(s, Options{})
	for _, text := range []string{"error OR _time:5m", "-_time:5m", "* | filter _time:5m", "* | stats count() | filter _time:5m"} {
		_, err := e.Query(context.Background(), Request{Start: testDay, End: testDay + dayMillis, LogsQL: text})
		if err == nil || !strings.Contains(err.Error(), "_time 条件只能写在查询的顶层") {
			t.Fatalf("%q：%v", text, err)
		}
	}
	for _, text := range []string{"_time:5m error", "(_time:5m error) level:=info"} {
		if _, err := e.Query(context.Background(), Request{Start: testDay, End: testDay + dayMillis, LogsQL: text}); err != nil {
			t.Fatalf("%q：%v", text, err)
		}
	}
}

// 结构化条件规范化成的 LogsQL 文本再按 LogsQL 查，结果相同。
func TestStructuredFilterRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(9, 10))
	s := openStore(t)
	rows := genRows(rng, 3000)
	writeRows(t, s, rows, 20)
	e := New(s, Options{})
	for round := range 60 {
		f := randomFilter(rng)
		start := testDay - dayMillis + rng.Int64N(2*dayMillis)
		end := start + 1 + rng.Int64N(2*dayMillis)
		structured, _ := fetchAll(t, e, Request{Start: start, End: end, Filter: f, Limit: MaxLimit})
		page, err := e.Query(context.Background(), Request{Start: start, End: end, Filter: f, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		viaText, _ := fetchAll(t, e, Request{Start: testDay - dayMillis, End: testDay + 2*dayMillis, LogsQL: page.LogsQL, Limit: MaxLimit})
		want := make([]storage.Row, len(structured))
		for i := range structured {
			want[i] = toStorageRow(structured[i])
		}
		compareRows(t, fmt.Sprintf("第 %d 轮 %+v → %q", round, f, page.LogsQL), viaText, want)
	}
	if _, err := e.Query(context.Background(), Request{Start: testDay, End: testDay + 1, LogsQL: "error", Filter: Filter{Keyword: "x"}}); err == nil {
		t.Fatal("结构化条件与 LogsQL 同时给出应报错")
	}
}
