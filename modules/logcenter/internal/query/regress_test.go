package query

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// limit N（N 大于单页上限）之后再 offset：窗口不能被提前截小
func TestLimitThenOffsetWindow(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	s := openStore(t)
	writeRows(t, s, genRows(rng, 5000), 10)
	e := New(s, Options{})
	start, end := testDay-dayMillis, testDay+2*dayMillis
	for _, c := range []struct {
		text string
		want int
	}{
		{"* | limit 1100 | offset 1000", 100},
		{"* | limit 1500 | offset 1000", 500},
		{"* | limit 2000 | offset 1500 | limit 10", 10},
		{"* | head 3000 | skip 2990", 10},
	} {
		page, err := e.Query(context.Background(), Request{Start: start, End: end, LogsQL: c.text})
		if err != nil || len(page.Rows) != c.want {
			t.Errorf("%s：得到 %d 行（err=%v），应为 %d 行", c.text, len(page.Rows), err, c.want)
		}
	}
}

// 曾经会 panic 的写法要报错而不是 panic，并且之后的查询不能因名额泄漏而卡住
func TestFormerPanicsReturnErrors(t *testing.T) {
	e := pipeEngine(t, Options{MaxConcurrent: 1, Timeout: 2 * time.Second})
	req := func(q string) Request {
		return Request{Start: testDay - dayMillis, End: testDay + dayMillis, LogsQL: q}
	}
	for _, q := range []string{
		`{component IN "trade"}`,
		`{component NOT_IN "trade"}`,
		`* | stats quantile(nan, fetch_ms)`,
		`* | stats quantile(NaN, fetch_ms) as q`,
	} {
		if _, err := e.Query(context.Background(), req(q)); err == nil {
			t.Errorf("%s 应报错", q)
		}
	}
	// 大写关键字按小写处理
	if _, err := e.Query(context.Background(), req(`{component IN ("trade")}`)); err != nil {
		t.Errorf("大写 IN 应能用：%v", err)
	}
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := e.Query(ctx, req("*"))
		cancel()
		if err != nil {
			t.Fatalf("之后的查询失败：%v", err)
		}
	}
}

// 过长的 LogsQL 直接拒绝；接近上限的也要很快解析完
func TestLongLogsQL(t *testing.T) {
	if _, err := logsql.Parse(strings.Repeat("a-", logsql.MaxQueryBytes), 0); err == nil {
		t.Fatal("超过上限的 LogsQL 应报错")
	}
	began := time.Now()
	logsql.Parse(strings.Repeat("a-", logsql.MaxQueryBytes/2-1)+"a", 0)
	logsql.Parse(strings.Repeat("abcdefg OR ", logsql.MaxQueryBytes/11-1)+"x", 0)
	if d := time.Since(began); d > 2*time.Second {
		t.Fatalf("接近上限的 LogsQL 解析用了 %s", d)
	}
}

// 内存里的 sort 与表上的 fields 按“行数 × 字段数”分配，要计入单个查询的内存上限
func TestInMemoryPipesCountMemory(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	s := openStore(t)
	writeRows(t, s, genRows(rng, 5000), 10)
	e := New(s, Options{MemoryBytes: 4 << 20})
	var names []string
	for i := range logsql.MaxListFields {
		names = append(names, fmt.Sprintf("f%d", i))
	}
	list := strings.Join(names, ", ")
	for _, q := range []string{
		"* | uniq by (_time) | sort by (" + list + ") limit 10",
		"* | uniq by (_time) | fields " + list + " | limit 10",
	} {
		_, err := e.Query(context.Background(), Request{Start: testDay - dayMillis, End: testDay + 2*dayMillis, LogsQL: q})
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%.40s…：应报结果太大，得到 %v", q, err)
		}
	}
}

// 正则按整条查询合计限长；字段列表限个数
func TestQueryShapeLimits(t *testing.T) {
	half := strings.Repeat("a", logsql.MaxRegexpBytes/2+1)
	for _, q := range []string{
		`~"` + strings.Repeat("a", logsql.MaxRegexpBytes+1) + `"`,
		`{component=~"` + strings.Repeat("a", logsql.MaxRegexpBytes+1) + `"}`,
		`~"` + half + `" OR level:~"` + half + `"`,
		`{component=~"` + half + `"} ~"` + half + `"`,
	} {
		if _, err := logsql.Parse(q, 0); err == nil || !strings.Contains(err.Error(), "正则合计太长") {
			t.Errorf("%.30s…：应报正则合计太长，得到 %v", q, err)
		}
	}
	if _, err := logsql.Parse(`~"err|warn" OR level:~"error"`, 0); err != nil {
		t.Errorf("正常的正则不应报错：%v", err)
	}
	many := strings.TrimSuffix(strings.Repeat("a,", logsql.MaxListFields+1), ",")
	for _, q := range []string{
		"* | fields " + many,
		"* | sort by (" + many + ") limit 10",
		"* | stats by (" + many + ") count()",
		"* | stats count_uniq(" + many + ")",
		"* | uniq by (" + many + ")",
		"* | top by (" + many + ")",
	} {
		if _, err := logsql.Parse(q, 0); err == nil || !strings.Contains(err.Error(), "最多 100 个") {
			t.Errorf("%.30s…：应报字段个数超限，得到 %v", q, err)
		}
	}
}

// 扫描阶段的 sort 给每个排序键复制一份取值，复制出的字符串也要计入内存上限
func TestScanSortCountsKeyStrings(t *testing.T) {
	s := openStore(t)
	var rows []storage.Row
	for i := range 1200 {
		msg := fmt.Sprintf("%04d", i) + strings.Repeat("x", 1000)
		rows = append(rows, storage.Row{Stream: "storage-view@storage", Time: testDay + int64(i), Boot: "b", Seq: uint64(i + 1), Level: "info", Msg: msg})
	}
	writeRows(t, s, rows, 2)
	e := New(s, Options{})
	keys := strings.TrimSuffix(strings.Repeat("_msg,", logsql.MaxListFields), ",")
	_, err := e.Query(context.Background(), Request{Start: testDay - dayMillis, End: testDay + dayMillis, LogsQL: "* | sort by (" + keys + ") limit 1000"})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("同一长字段排序 100 次应报结果太大，得到 %v", err)
	}
	if _, err := e.Query(context.Background(), Request{Start: testDay - dayMillis, End: testDay + dayMillis, LogsQL: "* | sort by (_msg) limit 1000"}); err != nil {
		t.Fatalf("正常的 sort 不应报错：%v", err)
	}
}

// 每个 count_uniq 状态按参数个数留缓冲，要计入内存上限
func TestCountUniqStateCountsMemory(t *testing.T) {
	s := openStore(t)
	var rows []storage.Row
	for i := range 200 {
		rows = append(rows, storage.Row{Stream: "storage-view@storage", Time: testDay + int64(i), Boot: "b", Seq: uint64(i + 1), Level: "info", Msg: "m"})
	}
	writeRows(t, s, rows, 1)
	// 200 组 × 20 个 count_uniq：只按每个函数 64 字节记约 0.3MB，按实际缓冲记约 7MB
	e := New(s, Options{MemoryBytes: 2 << 20})
	args := strings.TrimSuffix(strings.Repeat("nofield,", logsql.MaxListFields), ",")
	var funcs []string
	for i := range 20 {
		funcs = append(funcs, fmt.Sprintf("count_uniq(%s) c%d", args, i))
	}
	_, err := e.Query(context.Background(), Request{Start: testDay - dayMillis, End: testDay + 2*dayMillis, LogsQL: "* | stats by (_time) " + strings.Join(funcs, ", ")})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("应报结果太大，得到 %v", err)
	}
}

// 时限在块内逐行检查：一个很慢的正则不能让一块跑到时限的几十倍
func TestScanChecksTimeoutPerRow(t *testing.T) {
	s := openStore(t)
	var rows []storage.Row
	for i := range 300 {
		rows = append(rows, storage.Row{Stream: "storage-view@storage", Time: testDay + int64(i), Boot: "b", Seq: uint64(i + 1), Level: "info", Msg: strings.Repeat("abcdefgh", 60)})
	}
	writeRows(t, s, rows, 1)
	e := New(s, Options{Timeout: 300 * time.Millisecond})
	slow := `~"` + strings.Repeat(".{0,1000}", 100) + `Z"`
	began := time.Now()
	_, err := e.Query(context.Background(), Request{Start: testDay - dayMillis, End: testDay + dayMillis, LogsQL: slow})
	if err == nil {
		t.Fatal("应超时")
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Fatalf("时限 300ms，实际跑了 %s", d)
	}
}

// 内存里执行的管道（limit、stats、uniq 之后的 filter）也要逐行看时限
func TestInMemoryPipesCheckTimeout(t *testing.T) {
	s := openStore(t)
	var rows []storage.Row
	for i := range 200 {
		rows = append(rows, storage.Row{Stream: "storage-view@storage", Time: testDay + int64(i), Boot: "b", Seq: uint64(i + 1), Level: "info", Msg: fmt.Sprintf("%03d", i) + strings.Repeat("abcdefgh", 60)})
	}
	writeRows(t, s, rows, 1)
	e := New(s, Options{Timeout: 300 * time.Millisecond})
	slow := `~"` + strings.Repeat(".{0,1000}", 100) + `Z"`
	for _, q := range []string{
		"* | limit 200 | filter " + slow,
		"* | uniq by (_msg) | filter _msg:" + slow,
	} {
		began := time.Now()
		_, err := e.Query(context.Background(), Request{Start: testDay - dayMillis, End: testDay + dayMillis, LogsQL: q})
		if err == nil {
			t.Errorf("%.30s…：应超时", q)
		}
		if d := time.Since(began); d > 5*time.Second {
			t.Errorf("%.30s…：时限 300ms，实际跑了 %s", q, d)
		}
	}
}

// 结构化条件的各列表限个数：去重与取列按个数的平方算
func TestStructuredListLimits(t *testing.T) {
	e := pipeEngine(t, Options{})
	many := make([]string, logsql.MaxListFields+1)
	for i := range many {
		many[i] = fmt.Sprintf("c%d", i)
	}
	_, err := e.Hits(context.Background(), testDay-dayMillis, testDay+dayMillis, Filter{Components: many}, "")
	if err == nil || !strings.Contains(err.Error(), "最多 100 项") {
		t.Fatalf("应报个数超限，得到 %v", err)
	}
	// 文本合计按 LogsQL 的长度上限
	_, err = e.Hits(context.Background(), testDay-dayMillis, testDay+dayMillis, Filter{Keyword: strings.Repeat("汉", logsql.MaxQueryBytes/3+1)}, "")
	if err == nil || !strings.Contains(err.Error(), "文本合计太长") {
		t.Fatalf("应报文本合计太长，得到 %v", err)
	}
	if _, err := e.Hits(context.Background(), testDay-dayMillis, testDay+dayMillis, Filter{Keyword: "error", Fields: map[string]string{"dataset_id": "x"}}, ""); err != nil {
		t.Fatalf("正常条件不应报错：%v", err)
	}
}
