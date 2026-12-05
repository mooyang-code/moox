package logsql_test

// 与 VictoriaLogs v1.55.0 的对照测试（第二期执行计划 B.5）。平时跳过，要手工准备：
//
//	LOGCENTER_COMPAT_DATA=<logcenter 数据目录（含 partitions/）> \
//	LOGCENTER_COMPAT_VLOGS=http://127.0.0.1:9428 \
//	go test ./internal/query/logsql -run TestCompatWithVictoriaLogs -v
//
// 测试用 logcenter 自己的存储代码读出数据目录里的日志，每隔几行取一行作为子集，同一批行写进一个新的 logcenter 存储，
// 并以 JSON Lines 导入 VictoriaLogs（_stream_fields=component,host），然后用设计 6.5 每一类的示例各查一遍，比对结果：
// 行结果比字段取值的多重集合（sort 比排序字段的取值序列，取值相同的行先后不定），统计结果比整张表（行不分先后）。
// VictoriaLogs 要是一个空的实例，测试开始时会核对两边总行数一致。已知差别（第 11 节）的查询单独列出，只记录不判失败。
// 线上日志没有数值字段，子集里另加两个合成字段：fetch_ms（十进制数，夹杂少量 abc 与缺失）、dur（时长写法，如 150ms）。
// VictoriaLogs 的 HTTP 输出不写空值、全为空的结果行整行不写，比对时缺失的字段按空值、全为空的行不计。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// compatSubsetRows 是子集的大约行数：每个统计分组都少于 1 万个值，VictoriaLogs 的分位数不抽样，结果是精确的。
const compatSubsetRows = 8000

type compatCase struct {
	filter string // 过滤部分（前面会加上同一个 _time 范围）
	pipes  string // 管道部分，以 " | " 开头；空表示纯过滤
	// cols 是行结果要比的字段；sorted 为真时按顺序比（sort 管道），否则比多重集合。统计结果不用填。
	cols   []string
	sorted bool
	known  string // 已知差别：不为空时只记录，不判失败
}

func TestCompatWithVictoriaLogs(t *testing.T) {
	dataDir, vlURL := os.Getenv("LOGCENTER_COMPAT_DATA"), os.Getenv("LOGCENTER_COMPAT_VLOGS")
	if dataDir == "" || vlURL == "" {
		t.Skip("没有设置 LOGCENTER_COMPAT_DATA、LOGCENTER_COMPAT_VLOGS，跳过与 VictoriaLogs 的对照")
	}
	rows, lo, hi := loadSubset(t, dataDir)
	now := time.UnixMilli(hi).Add(time.Hour)
	store, err := storage.Open(t.TempDir(), storage.Options{NoSync: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Write(slices.Clone(rows)); err != nil {
		t.Fatal(err)
	}
	if err := store.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	importToVictoriaLogs(t, vlURL, rows)
	engine := query.New(store, query.Options{})
	start, end := lo, hi+1
	timeFilter := fmt.Sprintf("_time:[%s, %s)", time.UnixMilli(start).UTC().Format(time.RFC3339Nano), time.UnixMilli(end).UTC().Format(time.RFC3339Nano))

	run := func(c compatCase) (ours, theirs [][]string, err error) {
		text := timeFilter + " (" + c.filter + ")" + c.pipes
		page, oursErr := runOurs(engine, start, end, text)
		if oursErr != nil {
			return nil, nil, fmt.Errorf("logcenter：%w", oursErr)
		}
		vl, vlErr := runVictoriaLogs(vlURL, text)
		if vlErr != nil {
			return nil, nil, fmt.Errorf("VictoriaLogs：%w", vlErr)
		}
		if page.Columns != nil { // 统计结果：按我们的列名从 VictoriaLogs 的结果里取值
			ours = append([][]string{page.Columns}, page.Table...)
			theirs = [][]string{page.Columns}
			for _, obj := range vl {
				for k := range obj {
					if !slices.Contains(page.Columns, k) {
						return nil, nil, fmt.Errorf("VictoriaLogs 多出列 %s（我们的列 %v）", k, page.Columns)
					}
				}
				theirs = append(theirs, project(func(f string) string { return obj[f] }, page.Columns))
			}
			allEmpty := func(row []string) bool { return !slices.ContainsFunc(row, func(v string) bool { return v != "" }) }
			ours = slices.DeleteFunc(ours, allEmpty)
			theirs = slices.DeleteFunc(theirs, allEmpty)
			sortRows(ours[1:])
			sortRows(theirs[1:])
			return ours, theirs, nil
		}
		for i := range page.Rows {
			ours = append(ours, project(page.Rows[i].Value, c.cols))
		}
		for _, obj := range vl {
			theirs = append(theirs, project(func(f string) string { return obj[f] }, c.cols))
		}
		if !c.sorted {
			sortRows(ours)
			sortRows(theirs)
		}
		return ours, theirs, nil
	}

	// 两边总行数一致，说明导入完整（VictoriaLogs 是空实例、没有丢行）
	total, theirs, err := run(compatCase{filter: "*", pipes: " | stats count() as n"})
	if err != nil || !slices.EqualFunc(total, theirs, slices.Equal) {
		t.Fatalf("总行数：我们 %v，VictoriaLogs %v，错误 %v（VictoriaLogs 要是空实例）", total, theirs, err)
	}
	t.Logf("子集 %d 行，时间 %s ~ %s", len(rows), time.UnixMilli(lo).UTC().Format(time.RFC3339), time.UnixMilli(hi).UTC().Format(time.RFC3339))

	sample := pickSamples(rows)
	t.Logf("取值样例：%+v", sample)
	key := []string{"_time", "component", "host", "boot", "_msg"}
	localDay := time.UnixMilli(lo).Format("2006-01-02")
	cases := []compatCase{
		// 时间
		{filter: "_time:" + localDay, cols: key}, // 不带时区的日期按本地时区
		{filter: "_time:[" + time.UnixMilli(lo+(hi-lo)/3).Format("2006-01-02T15:04:05") + ", " + time.UnixMilli(lo+(hi-lo)/2).Format("2006-01-02T15:04:05") + ")", cols: key},
		{filter: "_time:[" + time.UnixMilli(lo+(hi-lo)/4).In(time.FixedZone("CST", 8*3600)).Format(time.RFC3339) + ", " + time.UnixMilli(lo+(hi-lo)/2).UTC().Format(time.RFC3339) + "]", cols: key},
		// 流
		{filter: fmt.Sprintf(`{component=%q, host=%q}`, sample.component, sample.host), cols: key},
		{filter: fmt.Sprintf(`{component in (%q, %q)}`, sample.component, sample.component2), cols: key},
		{filter: fmt.Sprintf(`_stream:{host=%q}`, sample.host), cols: key},
		{filter: fmt.Sprintf(`{component=~"%s.*"}`, sample.component[:2]), cols: key},
		{filter: fmt.Sprintf(`{component!=%q}`, sample.component), cols: key},
		{filter: fmt.Sprintf("component:=%s", sample.component), cols: key},
		{filter: fmt.Sprintf("-component:=%s", sample.component), cols: key},
		{filter: fmt.Sprintf("component:=%s OR host:=%s", sample.component, sample.host2), cols: key},
		// 消息全文
		{filter: sample.word, cols: key},
		{filter: sample.word2, cols: key},
		{filter: fmt.Sprintf("%q", sample.phrase), cols: key},
		{filter: sample.word[:len(sample.word)-1] + "*", cols: key},
		{filter: "*" + sample.word[1:len(sample.word)-1] + "*", cols: key},
		{filter: fmt.Sprintf(`~"%s|%s"`, sample.word, sample.word2), cols: key},
		{filter: "i(" + strings.ToUpper(sample.word) + ")", cols: key},
		{filter: "i(" + strings.ToUpper(sample.word[:len(sample.word)-1]) + "*)", cols: key},
		{filter: fmt.Sprintf("=%q", sample.msg), cols: key},
		{filter: fmt.Sprintf("=%q*", sample.msg[:min(len(sample.msg), 8)]), cols: key},
		{filter: sample.han, cols: key, known: "含汉字的词按子串匹配（设计 6.5、第 11 节第 1 条）"},
		{filter: fmt.Sprintf("%q", sample.hanPhrase), cols: key, known: "含汉字的短语按子串匹配（第 11 节第 1 条）"},
		// 字段
		{filter: "level:error", cols: key},
		{filter: fmt.Sprintf("caller:%q", sample.caller), cols: key},
		{filter: "level:in(error, warn)", cols: key},
		{filter: fmt.Sprintf("event:=%q", sample.event), cols: key},
		{filter: `event:""`, cols: key},
		{filter: "event:*", cols: key},
		{filter: "trace_id:*", cols: key},
		{filter: fmt.Sprintf("boot:=%q", sample.boot), cols: key},
		{filter: fmt.Sprintf("%s:>%s", sample.numField, sample.numMid), cols: key},
		{filter: fmt.Sprintf("%s:<=%s", sample.numField, sample.numMid), cols: key},
		{filter: fmt.Sprintf("%s:range[%s, %s]", sample.numField, sample.numLo, sample.numMid), cols: key},
		{filter: fmt.Sprintf("%s:range(%s, %s)", sample.numField, sample.numLo, sample.numMid), cols: key},
		{filter: fmt.Sprintf(`caller:~"%s"`, sample.callerRe), cols: key},
		// 逻辑
		{filter: fmt.Sprintf("level:error %s", sample.word), cols: key},
		{filter: fmt.Sprintf("level:error AND NOT %s", sample.word), cols: key},
		{filter: fmt.Sprintf("(level:warn OR level:error) -component:=%s", sample.component), cols: key},
		{filter: fmt.Sprintf("!(%s OR %s) level:info", sample.word, sample.word2), cols: key},
		// 管道
		{filter: "level:error", pipes: " | fields _time, component, caller", cols: []string{"_time", "component", "caller"}},
		{filter: "*", pipes: " | sort by (_time desc) limit 20", cols: []string{"_time"}, sorted: true},
		{filter: "*", pipes: " | sort by (caller, _time) limit 50", cols: []string{"caller", "_time"}, sorted: true},
		{filter: "*", pipes: fmt.Sprintf(" | sort by (%s desc) offset 3 limit 10", sample.numField), cols: []string{sample.numField}, sorted: true},
		{filter: "*", pipes: " | sort by (_time) | limit 5", cols: []string{"_time"}, sorted: true},
		{filter: "level:info", pipes: " | sort by (_time) limit 30 | offset 10 | limit 5", cols: []string{"_time"}, sorted: true},
		{filter: "*", pipes: " | sort by (_time) limit 100 | filter level:warn", cols: key},
		{filter: "*", pipes: " | top 5 by (component)"},
		{filter: "*", pipes: " | top 3 by (component, level) hits as n"},
		{filter: "*", pipes: " | uniq by (host)"},
		{filter: "*", pipes: " | uniq by (component, host) with hits"},
		{filter: "*", pipes: " | stats by (component) count() as n, count_uniq(caller) as callers"},
		{filter: "*", pipes: " | stats by (component, level) count() as n | filter n:>10 | sort by (n desc, component, level) limit 20"},
		{filter: "*", pipes: " | stats by (_time:5m) count() as n"},
		{filter: "*", pipes: " | stats by (_time:1h offset 30m, level) count() as n"},
		{filter: "*", pipes: " | stats by (_stream) count() as n"},
		{filter: "*", pipes: fmt.Sprintf(" | stats by (component) sum(%[1]s) as s, avg(%[1]s) as a, min(%[1]s) as lo, max(%[1]s) as hi", sample.numField)},
		{filter: "*", pipes: fmt.Sprintf(" | stats median(%[1]s) as m, quantile(0.9, %[1]s) as p90, quantile(0.99, %[1]s) as p99", sample.numField)},
		{filter: sample.numField + ":*", pipes: fmt.Sprintf(" | stats by (component) median(%[1]s) as m, quantile(0.9, %[1]s) as p90", sample.numField)},
		{filter: "*", pipes: " | stats min(_time) as first, max(_time) as last, count(trace_id) as traced, count_uniq(boot) as boots"},
		{filter: "*", pipes: " | stats by (level) count() as n | stats count() as groups, sum(n) as total"},
		{filter: "nosuchwordanywhere", pipes: " | stats count() as n, sum(x) as s"},
		{filter: "*", pipes: " | stats count(fetch_ms) as c, count_uniq(fetch_ms) as u, sum(fetch_ms) as s, avg(fetch_ms) as a"},
		{filter: "fetch_ms:>=2999 OR fetch_ms:abc", pipes: " | sort by (fetch_ms desc, _time) limit 30", cols: []string{"fetch_ms", "_time"}, sorted: true},
		{filter: "*", pipes: " | sort by (fetch_ms, _time) limit 30", cols: []string{"fetch_ms", "_time"}, sorted: true},
		// 时长、字节数按数值比较是 VictoriaLogs 的扩展，我们只认十进制（第 11 节）
		{filter: "dur:>1s", cols: key, known: "时长写法不当数值（第 11 节）"},
		{filter: "*", pipes: " | sort by (dur desc) limit 5", cols: []string{"dur"}, sorted: true, known: "时长写法不当数值（第 11 节）"},
		{filter: "*", pipes: " | stats max(dur) as m", known: "时长写法不当数值（第 11 节）"},
	}
	failed := 0
	for _, c := range cases {
		label := c.filter + c.pipes
		ours, theirs, err := run(c)
		if err != nil && c.known != "" {
			t.Logf("已知差别 %s：%s，%v", c.known, label, err)
			continue
		}
		if err != nil {
			t.Errorf("%s：%v", label, err)
			failed++
			continue
		}
		same := slices.EqualFunc(ours, theirs, func(a, b []string) bool { return slices.EqualFunc(a, b, sameCell) })
		switch {
		case same && c.known == "":
			t.Logf("一致  %s（%d 行）", label, len(ours))
		case same:
			t.Logf("一致（列为已知差别，这批数据里没体现）  %s（%d 行）", label, len(ours))
		case c.known != "":
			t.Logf("已知差别 %s：%s，我们 %d 行，VictoriaLogs %d 行", c.known, label, len(ours), len(theirs))
		default:
			failed++
			t.Errorf("不一致 %s：我们 %d 行，VictoriaLogs %d 行\n%s", label, len(ours), len(theirs), firstDiff(ours, theirs))
		}
	}
	t.Logf("共 %d 条查询，不一致 %d 条", len(cases), failed)
}

// loadSubset 用 logcenter 的存储读出数据目录里的全部行，每隔几行取一行，去掉消息为空的行
// （VictoriaLogs 会把空消息换成默认文字）。返回子集与时间范围。
func loadSubset(t *testing.T, dir string) ([]storage.Row, int64, int64) {
	t.Helper()
	src, err := storage.Open(dir, storage.Options{NoSync: true, RetentionDays: 3650, Now: func() time.Time { return time.Now().Add(24 * time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var all []storage.Row
	_, err = src.Scan(context.Background(), storage.ScanRequest{Start: 1, End: time.Now().Add(48 * time.Hour).UnixMilli(), AllColumns: true}, func(b *storage.BlockRows, i int) bool {
		r := storage.Row{Stream: b.Stream, Time: b.Times[i], Seq: b.Seq(i)}
		for _, name := range b.Columns() {
			v := strings.Clone(b.Value(name, i))
			switch name {
			case storage.ColMsg:
				r.Msg = v
			case storage.ColLevel:
				r.Level = v
			case storage.ColCaller:
				r.Caller = v
			case storage.ColEvent:
				r.Event = v
			case storage.ColBoot:
				r.Boot = v
			case storage.ColTraceID:
				r.TraceID = v
			default:
				if v != "" {
					r.Fields = append(r.Fields, storage.Field{Key: name, Value: v})
				}
			}
		}
		all = append(all, r)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) == 0 {
		t.Fatal("数据目录里没有日志")
	}
	step := max(1, len(all)/compatSubsetRows)
	var rows []storage.Row
	lo, hi := int64(1<<62), int64(0)
	for i := 0; i < len(all); i += step {
		if all[i].Msg == "" {
			continue
		}
		rows = append(rows, all[i])
		lo, hi = min(lo, all[i].Time), max(hi, all[i].Time)
	}
	for i := range rows {
		addSyntheticFields(&rows[i], i)
	}
	t.Logf("数据目录共 %d 行，每 %d 行取一行", len(all), step)
	return rows, lo, hi
}

func vlCount(t *testing.T, base string) string {
	t.Helper()
	out, err := runVictoriaLogs(base, "* | stats count() as n")
	if err != nil || len(out) != 1 {
		t.Fatalf("查 VictoriaLogs 的总行数：%v %v", out, err)
	}
	return out[0]["n"]
}

// addSyntheticFields 给子集的第 i 行加上合成的 fetch_ms 与 dur（线上日志没有数值字段）。
func addSyntheticFields(r *storage.Row, i int) {
	switch {
	case i%5 == 0: // 缺失
	case i%37 == 1:
		r.Fields = append(r.Fields, storage.Field{Key: "fetch_ms", Value: "abc"})
	case i%11 == 2:
		r.Fields = append(r.Fields, storage.Field{Key: "fetch_ms", Value: fmt.Sprintf("%d.%d", (i*7919)%3000, i%10)})
	default:
		r.Fields = append(r.Fields, storage.Field{Key: "fetch_ms", Value: fmt.Sprint((i * 7919) % 3000)})
	}
	if i%3 == 0 {
		r.Fields = append(r.Fields, storage.Field{Key: "dur", Value: fmt.Sprintf("%dms", (i*131)%2500)})
	}
	slices.SortFunc(r.Fields, func(a, b storage.Field) int { return strings.Compare(a.Key, b.Key) })
}

func importToVictoriaLogs(t *testing.T, base string, rows []storage.Row) {
	t.Helper()
	switch n := vlCount(t, base); n {
	case "0":
	case fmt.Sprint(len(rows)): // 上一次运行已导入同一个子集
		t.Logf("VictoriaLogs 里已有同样多的 %s 行，不再导入", n)
		return
	default:
		t.Fatalf("VictoriaLogs 里已有 %s 行，要用空实例", n)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, r := range rows {
		component, host, _ := strings.Cut(r.Stream, "@")
		obj := map[string]string{"_time": time.UnixMilli(r.Time).UTC().Format(time.RFC3339Nano), "_msg": r.Msg, "component": component, "host": host}
		for k, v := range map[string]string{"level": r.Level, "caller": r.Caller, "event": r.Event, "boot": r.Boot, "trace_id": r.TraceID} {
			if v != "" {
				obj[k] = v
			}
		}
		for _, f := range r.Fields {
			obj[f.Key] = f.Value
		}
		if err := enc.Encode(obj); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := http.Post(base+"/insert/jsonline?_stream_fields=component,host&_msg_field=_msg&_time_field=_time", "application/stream+json", &buf)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("导入 VictoriaLogs：%s %s", resp.Status, body)
	}
	// 导入的行要等落盘后才查得到：强制落盘后等总行数对上
	want := fmt.Sprint(len(rows))
	for deadline := time.Now().Add(time.Minute); ; {
		resp, err = http.Get(base + "/internal/force_flush")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if vlCount(t, base) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("VictoriaLogs 一分钟内只查到 %s 行，期望 %s 行", vlCount(t, base), want)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// runOurs 执行查询：纯过滤的查询逐页翻完。
func runOurs(e *query.Engine, start, end int64, text string) (query.Page, error) {
	req := query.Request{Start: start, End: end, LogsQL: text, Limit: query.MaxLimit}
	var all query.Page
	for {
		page, err := e.Query(context.Background(), req)
		if err != nil {
			return query.Page{}, err
		}
		all.Rows = append(all.Rows, page.Rows...)
		all.Columns, all.Table = page.Columns, page.Table
		if !page.HasMore {
			return all, nil
		}
		req.Cursor = page.Next
	}
}

func runVictoriaLogs(base, text string) ([]map[string]string, error) {
	resp, err := http.PostForm(base+"/select/logsql/query", url.Values{"query": {text}})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("%s：%s", resp.Status, body)
	}
	var out []map[string]string
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var obj map[string]string
		if err := json.Unmarshal(sc.Bytes(), &obj); err != nil {
			return nil, err
		}
		out = append(out, obj)
	}
	return out, sc.Err()
}

// sameCell 比较两个取值：sum、avg 的浮点加法顺序不同，最后几位可能不同，按相对误差 1e-12 以内算相同。
func sameCell(a, b string) bool {
	if a == b {
		return true
	}
	x, err1 := strconv.ParseFloat(a, 64)
	y, err2 := strconv.ParseFloat(b, 64)
	return err1 == nil && err2 == nil && math.Abs(x-y) <= 1e-12*math.Max(math.Abs(x), math.Abs(y))
}

func project(value func(string) string, cols []string) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = value(c)
	}
	return out
}

func sortRows(rows [][]string) {
	sort.Slice(rows, func(i, j int) bool { return slices.Compare(rows[i], rows[j]) < 0 })
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func firstDiff(a, b [][]string) string {
	for i := range max(len(a), len(b)) {
		var x, y []string
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if !slices.Equal(x, y) {
			return fmt.Sprintf("第 %d 行：我们 %q，VictoriaLogs %q", i, x, y)
		}
	}
	return ""
}

// compatSample 是从子集里挑出来的查询取值，保证每条查询都有结果可比。
type compatSample struct {
	component, component2, host, host2 string
	word, word2, phrase, msg           string
	han, hanPhrase                     string
	caller, callerRe, event, boot      string
	numField, numLo, numMid            string
}

func pickSamples(rows []storage.Row) compatSample {
	count := func(get func(r *storage.Row) []string) []string {
		n := map[string]int{}
		for i := range rows {
			for _, v := range get(&rows[i]) {
				if v != "" {
					n[v]++
				}
			}
		}
		var out []string
		for v := range n {
			out = append(out, v)
		}
		sort.Slice(out, func(i, j int) bool {
			if n[out[i]] != n[out[j]] {
				return n[out[i]] > n[out[j]]
			}
			return out[i] < out[j]
		})
		return out
	}
	one := func(v string) []string { return []string{v} }
	var s compatSample
	components := count(func(r *storage.Row) []string { c, _, _ := strings.Cut(r.Stream, "@"); return one(c) })
	hosts := count(func(r *storage.Row) []string { _, h, _ := strings.Cut(r.Stream, "@"); return one(h) })
	s.component, s.component2 = components[0], components[min(1, len(components)-1)]
	s.host, s.host2 = hosts[0], hosts[min(1, len(hosts)-1)]
	words := count(func(r *storage.Row) []string {
		var out []string
		for _, w := range strings.FieldsFunc(r.Msg, func(c rune) bool { return !storage.IsTokenRune(c) }) {
			if len(w) >= 4 && !storage.HasHan(w) && strings.ToLower(w) == w && (w[0] < '0' || w[0] > '9') {
				out = append(out, w)
			}
		}
		return out
	})
	s.word, s.word2 = words[min(3, len(words)-1)], words[min(10, len(words)-1)]
	s.phrase = s.word + " " // 由下面找一个真实出现的两词短语替换
	msgs := count(func(r *storage.Row) []string { return one(r.Msg) })
	s.msg = msgs[min(5, len(msgs)-1)]
	for _, m := range msgs {
		ws := strings.Fields(m)
		if len(ws) >= 3 && !storage.HasHan(ws[0]+ws[1]) {
			s.phrase = ws[0] + " " + ws[1]
			break
		}
	}
	hanWords := count(func(r *storage.Row) []string {
		var out []string
		for _, w := range strings.FieldsFunc(r.Msg, func(c rune) bool { return !storage.IsTokenRune(c) }) {
			if storage.HasHan(w) && len([]rune(w)) >= 4 {
				out = append(out, w)
			}
		}
		return out
	})
	if len(hanWords) > 0 {
		hw := []rune(hanWords[0])
		s.han, s.hanPhrase = string(hw[:2]), string(hw[1:len(hw)-1])
	} else {
		s.han, s.hanPhrase = "失败", "发送失败"
	}
	callers := count(func(r *storage.Row) []string { return one(r.Caller) })
	s.caller = callers[0]
	if base, _, ok := strings.Cut(s.caller, ":"); ok {
		s.callerRe = strings.ReplaceAll(base, ".", `\\.`) + ":[0-9]+"
	} else {
		s.callerRe = s.caller
	}
	events := count(func(r *storage.Row) []string { return one(r.Event) })
	if len(events) > 0 {
		s.event = events[0]
	}
	s.boot = count(func(r *storage.Row) []string { return one(r.Boot) })[0]
	s.numField, s.numLo, s.numMid = "fetch_ms", "300", "1500"
	return s
}
