package query

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// 2026-12-03 00:00:00 UTC
const testDay = int64(1_796_256_000_000)

// testNow 是存储的假时钟：测试数据（testDay 前一天到后两天）与随机的查询范围（最晚到 testDay 后三天）
// 都落在“保留期起点”到“现在 + 1 天”之间，不会被截掉。
const testNow = testDay + 2*dayMillis + 12*3600_000

func openStore(t *testing.T) *storage.Storage {
	t.Helper()
	s, err := storage.Open(t.TempDir(), storage.Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(testNow) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var (
	testStreams = []string{"storage-view@storage", "trade@overseas", "admin@control", "collector@control"}
	testWords   = []string{"跟随应用行变更", "enabled member", "error", "timeout", "关注项扫描失败", "dataset_a", "周期就绪", "序号=1"}
	testTraces  = []string{"aaaa000011112222", "bf|task|ds|5m|BTC|1700000000", "c0ffee"}
)

// genRows 生成跨三天的随机日志，“流 + 启动号 + 序号”不重复。
func genRows(rng *rand.Rand, n int) []storage.Row {
	seqs := map[string]uint64{}
	rows := make([]storage.Row, n)
	for i := range rows {
		stream := testStreams[rng.IntN(len(testStreams))]
		boot := fmt.Sprintf("boot%d", rng.IntN(2))
		seqs[stream+boot]++
		var msg strings.Builder
		for range 1 + rng.IntN(4) {
			msg.WriteString(testWords[rng.IntN(len(testWords))])
			fmt.Fprintf(&msg, " %d ", rng.IntN(100))
		}
		r := storage.Row{
			Stream: stream, Boot: boot, Seq: seqs[stream+boot],
			// 时间取得粗一些，让同一毫秒里有多行，检验同一毫秒内按流、启动号、序号排序与翻页
			Time:   testDay - dayMillis + rng.Int64N(3*24*3600)*1000,
			Level:  levels[rng.IntN(len(levels))],
			Caller: fmt.Sprintf("view/file%d.go:%d", rng.IntN(4), rng.IntN(50)),
			Msg:    msg.String(),
		}
		if rng.IntN(10) == 0 {
			r.Event = "process_started"
		}
		if rng.IntN(2) == 0 {
			r.TraceID = testTraces[rng.IntN(len(testTraces))]
		}
		for k := range rng.IntN(3) {
			r.Fields = append(r.Fields, storage.Field{Key: fmt.Sprintf("k%d", k), Value: fmt.Sprint(rng.IntN(3))})
		}
		rows[i] = r
	}
	return rows
}

// writeRows 分多批写入（每批成为若干 part），并等合并结束。
func writeRows(t *testing.T, s *storage.Storage, rows []storage.Row, batches int) {
	t.Helper()
	per := (len(rows) + batches - 1) / batches
	for i := 0; i < len(rows); i += per {
		if err := s.Write(slices.Clone(rows[i:min(i+per, len(rows))])); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
}

func fieldValue(r *storage.Row, key string) string {
	switch key {
	case storage.ColMsg:
		return r.Msg
	case storage.ColLevel:
		return r.Level
	case storage.ColCaller:
		return r.Caller
	case storage.ColEvent:
		return r.Event
	case storage.ColBoot:
		return r.Boot
	case storage.ColTraceID:
		return r.TraceID
	}
	for _, f := range r.Fields {
		if f.Key == key {
			return f.Value
		}
	}
	return ""
}

// reference 是暴力参照实现：逐行判断条件，按方向排好。
func reference(rows []storage.Row, start, end int64, f Filter, asc bool) []storage.Row {
	var out []storage.Row
	for i := range rows {
		r := &rows[i]
		component, host, _ := strings.Cut(r.Stream, "@")
		ok := r.Time >= start && r.Time < end &&
			(len(f.Components) == 0 || slices.Contains(f.Components, component)) &&
			(len(f.Hosts) == 0 || slices.Contains(f.Hosts, host)) &&
			(len(f.Levels) == 0 || slices.Contains(f.Levels, r.Level)) &&
			(!f.Important || r.Level == "error" || r.Level == "fatal" || r.Event != "") &&
			strings.Contains(r.Msg, f.Keyword) && strings.Contains(r.Caller, f.Caller) &&
			(f.Event == "" || r.Event == f.Event) && (f.TraceID == "" || r.TraceID == f.TraceID)
		for k, v := range f.Fields {
			ok = ok && fieldValue(r, k) == v
		}
		if ok {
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

func rowKey(r *storage.Row) key { return key{time: r.Time, stream: r.Stream, boot: r.Boot, seq: r.Seq} }

// randomFilter 随机挑几项条件，取值来自数据里出现过的值（也有不存在的值）。
func randomFilter(rng *rand.Rand) Filter {
	var f Filter
	pick := func(p int) bool { return rng.IntN(100) < p }
	if pick(30) {
		f.Components = []string{"storage-view", "trade", "admin", "collector"}[:1+rng.IntN(2)]
	}
	if pick(20) {
		f.Hosts = []string{[]string{"control", "storage", "overseas"}[rng.IntN(3)]}
	}
	if pick(30) {
		f.Levels = slices.Clone(levels[rng.IntN(2) : 2+rng.IntN(3)])
	}
	if pick(25) {
		f.Important = true
	}
	if pick(40) {
		f.Keyword = []string{"应用行", "bled memb", "扫描", "error ", "rror", "不存在的词", "1 跟随"}[rng.IntN(7)]
	}
	if pick(15) {
		f.Caller = []string{"file1", "view/file2.go:1", ".go"}[rng.IntN(3)]
	}
	if pick(15) {
		f.Event = "process_started"
	}
	if pick(25) {
		f.TraceID = testTraces[rng.IntN(len(testTraces))]
	}
	if pick(20) {
		f.Fields = map[string]string{fmt.Sprintf("k%d", rng.IntN(3)): fmt.Sprint(rng.IntN(3))}
	}
	return f
}

// fetchAll 逐页翻完，返回拼起来的全部行。
func fetchAll(t *testing.T, e *Engine, req Request) ([]Row, int) {
	t.Helper()
	var all []Row
	pages := 0
	for {
		page, err := e.Query(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		all = append(all, page.Rows...)
		if !page.HasMore {
			return all, pages
		}
		if len(page.Rows) == 0 || pages > 10000 {
			t.Fatalf("翻页停不下来：%d 页", pages)
		}
		req.Cursor = page.Next
	}
}

func toStorageRow(r Row) storage.Row {
	out := storage.Row{
		Stream: r.Component + "@" + r.Host, Time: r.Time, Boot: r.Boot, Seq: r.Seq, Level: r.Level,
		Caller: r.Caller, Event: r.Event, TraceID: r.TraceID, Msg: r.Msg, Fields: r.Fields,
	}
	return out
}

func normalizeFields(rows []storage.Row) []storage.Row {
	out := slices.Clone(rows)
	for i := range out {
		out[i].Fields = slices.DeleteFunc(slices.Clone(out[i].Fields), func(f storage.Field) bool { return f.Value == "" })
		slices.SortFunc(out[i].Fields, func(a, b storage.Field) int { return cmp.Compare(a.Key, b.Key) })
		if len(out[i].Fields) == 0 {
			out[i].Fields = nil
		}
	}
	return out
}

// 随机数据、随机条件，正序与倒序各一遍，逐页翻完拼起来与暴力参照完全相同（不重不漏）；Hits 各桶之和等于总数。
func TestQueryMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	s := openStore(t)
	rows := genRows(rng, 6000)
	writeRows(t, s, rows, 40)
	e := New(s, Options{})
	for round := range 80 {
		f := randomFilter(rng)
		start := testDay - dayMillis + rng.Int64N(2*dayMillis)
		end := start + 1 + rng.Int64N(2*dayMillis)
		if round%10 == 0 { // 整个范围
			start, end = testDay-dayMillis, testDay+2*dayMillis
		}
		for _, asc := range []bool{false, true} {
			want := normalizeFields(reference(rows, start, end, f, asc))
			got, pages := fetchAll(t, e, Request{Start: start, End: end, Filter: f, Limit: 1 + rng.IntN(80), Asc: asc})
			gotRows := make([]storage.Row, len(got))
			for i := range got {
				gotRows[i] = toStorageRow(got[i])
			}
			gotRows = normalizeFields(gotRows)
			if len(gotRows) != len(want) {
				t.Fatalf("第 %d 轮 %+v asc=%v：得到 %d 行（%d 页），期望 %d 行", round, f, asc, len(gotRows), pages, len(want))
			}
			for i := range want {
				if !reflect.DeepEqual(gotRows[i], want[i]) {
					t.Fatalf("第 %d 轮 %+v asc=%v 第 %d 行：\n得到 %+v\n期望 %+v", round, f, asc, i, gotRows[i], want[i])
				}
			}
		}
		hits, err := e.Hits(context.Background(), start, end, f, "")
		if err != nil {
			t.Fatal(err)
		}
		sum := 0
		for _, b := range hits.Buckets {
			if b.Info+b.Warn+b.Error+b.Fatal != b.Total {
				t.Fatalf("桶内各级别之和不等于总数：%+v", b)
			}
			sum += b.Total
		}
		want := reference(rows, start, end, f, true)
		if sum != len(want) || hits.Total != len(want) {
			t.Fatalf("第 %d 轮 Hits：各桶之和 %d、总数 %d，期望 %d", round, sum, hits.Total, len(want))
		}
		if len(hits.Buckets) > hitBuckets || len(hits.Buckets) == 0 || hits.Buckets[0].Start > start ||
			hits.Buckets[len(hits.Buckets)-1].Start+hits.Step < end {
			t.Fatalf("桶没有覆盖时间范围：%d 个，步长 %d", len(hits.Buckets), hits.Step)
		}
	}
}

// 实时模式：拿最新一行的游标按正序取，只取到更新的行。
func TestQueryCursorOfFirstRowForTail(t *testing.T) {
	s := openStore(t)
	rows := genRows(rand.New(rand.NewPCG(3, 4)), 2000)
	writeRows(t, s, rows, 5)
	e := New(s, Options{})
	start, end := testDay-dayMillis, testDay+2*dayMillis
	first, err := e.Query(context.Background(), Request{Start: start, End: end, Limit: 10})
	if err != nil || len(first.Rows) != 10 {
		t.Fatal(err, len(first.Rows))
	}
	tail, err := e.Query(context.Background(), Request{Start: start, End: end, Cursor: first.Rows[3].Cursor, Asc: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(tail.Rows) != 3 || tail.HasMore || tail.Rows[0].Cursor != first.Rows[2].Cursor || tail.Rows[2].Cursor != first.Rows[0].Cursor {
		t.Fatalf("实时模式取到 %d 行", len(tail.Rows))
	}
	// 没有更新的行时原样返回游标。
	empty, err := e.Query(context.Background(), Request{Start: start, End: end, Cursor: first.Rows[0].Cursor, Asc: true})
	if err != nil || len(empty.Rows) != 0 || empty.Next != first.Rows[0].Cursor || empty.HasMore {
		t.Fatalf("%+v %v", empty, err)
	}
}

// 每页最多 1000 行；每页编码后不超过 3MB，两个上限都能触发，翻完不重不漏。
func TestQueryPageLimits(t *testing.T) {
	s := openStore(t)
	var rows []storage.Row
	for i := range 2500 {
		msg := fmt.Sprintf("短消息 %d", i)
		if i >= 1000 {
			msg = fmt.Sprintf("%04d", i) + strings.Repeat("长", 1360) // 约 4KB
		}
		rows = append(rows, storage.Row{Stream: "storage-view@storage", Time: testDay + int64(i), Boot: "b", Seq: uint64(i + 1), Level: "info", Msg: msg})
	}
	writeRows(t, s, rows, 3)
	e := New(s, Options{})
	page, err := e.Query(context.Background(), Request{Start: testDay, End: testDay + 1000, Limit: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != MaxLimit || page.HasMore {
		t.Fatalf("条数上限：%d 行，has_more=%v", len(page.Rows), page.HasMore)
	}
	page, err = e.Query(context.Background(), Request{Start: testDay + 1000, End: testDay + 2500, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	size := 0
	for i := range page.Rows {
		size += rowWireSize(&page.Rows[i])
	}
	if len(page.Rows) >= 1000 || len(page.Rows) < 500 || !page.HasMore || size > MaxPageBytes {
		t.Fatalf("字节上限：%d 行、%d 字节，has_more=%v", len(page.Rows), size, page.HasMore)
	}
	all, pages := fetchAll(t, e, Request{Start: testDay, End: testDay + 2500, Limit: 1000, Asc: true})
	if len(all) != 2500 || pages < 4 {
		t.Fatalf("翻完 %d 行、%d 页", len(all), pages)
	}
	for i := range all {
		if all[i].Seq != uint64(i+1) {
			t.Fatalf("第 %d 行序号 %d", i, all[i].Seq)
		}
	}
}

// 子串不是完整词时不能靠布隆过滤器跳块：ASCII 子串不跳块；汉字子串只用两字组合跳块，不用整串分词。
func TestSubstringDoesNotSkipWrongly(t *testing.T) {
	s := openStore(t)
	var rows []storage.Row
	for i := range 300 {
		for j, stream := range []string{"a@h", "b@h", "c@h"} {
			msg := []string{"enabled member joined", "nothing to see", "跟随应用行变更 完成"}[j]
			rows = append(rows, storage.Row{Stream: stream, Time: testDay + int64(i), Boot: "b", Seq: uint64(i + 1), Level: "info", Msg: msg})
		}
	}
	writeRows(t, s, rows, 6)
	e := New(s, Options{})
	page, err := e.Query(context.Background(), Request{Start: testDay, End: testDay + 1000, Limit: 1000, Filter: Filter{Keyword: "bled memb"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 300 || page.Stats.SkippedByCond != 0 {
		t.Fatalf("ASCII 子串：%d 行，按条件跳过 %d 块", len(page.Rows), page.Stats.SkippedByCond)
	}
	// “应用行”不是完整词（整串是“跟随应用行变更”），按分词结果查会漏掉全部；两字组合能跳过 a、b 两条流的块。
	if !slices.Contains(storage.Tokens("应用行"), "应用行") {
		t.Fatal("反例失效：Tokens 不再带整串汉字")
	}
	page, err = e.Query(context.Background(), Request{Start: testDay, End: testDay + 1000, Limit: 1000, Filter: Filter{Keyword: "应用行"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 300 || page.Stats.SkippedByCond == 0 {
		t.Fatalf("汉字子串：%d 行，按条件跳过 %d 块", len(page.Rows), page.Stats.SkippedByCond)
	}
	// 精确值按分词结果跳块。
	page, err = e.Query(context.Background(), Request{Start: testDay, End: testDay + 1000, Filter: Filter{Fields: map[string]string{"_msg": "nothing to see"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Rows) != 100 || !page.HasMore || page.Stats.SkippedByCond == 0 {
		t.Fatalf("精确值：%d 行，按条件跳过 %d 块", len(page.Rows), page.Stats.SkippedByCond)
	}
}

// 超时与超内存的报错文字。
func TestQueryLimitsErrors(t *testing.T) {
	s := openStore(t)
	writeRows(t, s, genRows(rand.New(rand.NewPCG(5, 6)), 3000), 3)
	start, end := testDay-dayMillis, testDay+2*dayMillis
	_, err := New(s, Options{Timeout: time.Nanosecond}).Query(context.Background(), Request{Start: start, End: end})
	if !errors.Is(err, ErrTimeout) || !strings.Contains(err.Error(), "查询超时，请缩小时间范围或加条件") {
		t.Fatalf("超时：%v", err)
	}
	_, err = New(s, Options{Timeout: time.Nanosecond}).Hits(context.Background(), start, end, Filter{}, "")
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("Hits 超时：%v", err)
	}
	_, err = New(s, Options{MemoryBytes: 20_000}).Query(context.Background(), Request{Start: start, End: end, Limit: 1000})
	if !errors.Is(err, ErrTooLarge) || err.Error() != "结果太大，请缩小时间范围或加条件" {
		t.Fatalf("超内存：%v", err)
	}
}

// 最多 4 个查询同时执行，其余排队；排队超过时限按超时报错。
func TestQueryConcurrencyLimit(t *testing.T) {
	s := openStore(t)
	e := New(s, Options{MaxConcurrent: 1, Timeout: 50 * time.Millisecond})
	e.slots <- struct{}{} // 占住唯一的名额
	_, err := e.Query(context.Background(), Request{Start: testDay, End: testDay + 1})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("排队超时：%v", err)
	}
	<-e.slots
	if _, err := e.Query(context.Background(), Request{Start: testDay, End: testDay + 1}); err != nil {
		t.Fatal(err)
	}
}

// 请求不合法：时间范围、级别、字段名、游标。
func TestQueryInvalid(t *testing.T) {
	e := New(openStore(t), Options{})
	for _, req := range []Request{
		{Start: 0, End: testDay},
		{Start: testDay, End: testDay},
		{Start: testDay, End: testDay + 1, Filter: Filter{Levels: []string{"debug"}}},
		{Start: testDay, End: testDay + 1, Filter: Filter{Fields: map[string]string{"_time": "1"}}},
		{Start: testDay, End: testDay + 1, Cursor: "不是游标"},
		{Start: testDay, End: testDay + 1, Cursor: encodeCursorRaw("x\x00y")},
	} {
		if _, err := e.Query(context.Background(), req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v：%v", req, err)
		}
	}
}

func encodeCursorRaw(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

// 时间范围截到“保留期起点”到“现在 + 1 天”之间：误传的微秒时间戳、MaxInt64 都快速返回，Hits 的桶数有上界；
// 整段早于保留期时返回空页、空结果，不报错；LogsQL 文本用截后的范围。
func TestQueryClampsRange(t *testing.T) {
	s := openStore(t)
	rows := genRows(rand.New(rand.NewPCG(7, 7)), 2000)
	writeRows(t, s, rows, 3)
	e := New(s, Options{})
	ctx := context.Background()
	lo, hi := s.RetainedFrom(time.UnixMilli(testNow)), testNow+FutureHorizon.Milliseconds()
	if lo != testDay-5*dayMillis {
		t.Fatalf("保留期起点：%d", lo)
	}
	for name, r := range map[string][2]int64{
		"结束时间误传成微秒":     {testDay - dayMillis, testNow * 1000},
		"结束时间 MaxInt64": {1, math.MaxInt64},
		"开始时间也是微秒":      {testDay * 1000, math.MaxInt64},
	} {
		began := time.Now()
		h, err := e.Hits(ctx, r[0], r[1], Filter{}, "")
		if err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		if len(h.Buckets) > hitBuckets {
			t.Fatalf("%s：桶数 %d", name, len(h.Buckets))
		}
		start, end := min(max(r[0], lo), hi), min(max(r[1], lo), hi)
		want := 0
		for _, row := range rows {
			if row.Time >= start && row.Time < end {
				want++
			}
		}
		if h.Total != want {
			t.Fatalf("%s：Hits 合计 %d，期望 %d", name, h.Total, want)
		}
		if !strings.HasPrefix(h.LogsQL, "_time:["+logsql.FormatTime(start)+", "+logsql.FormatTime(end)+")") {
			t.Fatalf("%s：LogsQL 没有用截后的范围：%s", name, h.LogsQL)
		}
		all, _ := fetchAll(t, e, Request{Start: r[0], End: r[1], Limit: 1000})
		if len(all) != want {
			t.Fatalf("%s：Query 翻完 %d 行，期望 %d", name, len(all), want)
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Fatalf("%s：耗时 %s", name, took)
		}
	}

	// 整段早于保留期：空页、空结果，不报错。
	start, end := lo-2*dayMillis, lo-dayMillis
	cursor := encodeCursor(key{time: start + 1, stream: "a@b", boot: "b", seq: 1})
	page, err := e.Query(ctx, Request{Start: start, End: end, Cursor: cursor})
	if err != nil || len(page.Rows) != 0 || page.HasMore || page.Next != cursor {
		t.Fatalf("早于保留期的 Query：%+v，%v", page, err)
	}
	if want := "_time:[" + logsql.FormatTime(lo) + ", " + logsql.FormatTime(lo) + ")"; page.LogsQL != want {
		t.Fatalf("LogsQL：%s", page.LogsQL)
	}
	h, err := e.Hits(ctx, start, end, Filter{Levels: []string{"error"}}, "")
	if err != nil || len(h.Buckets) != 0 || h.Total != 0 || h.LogsQL == "" {
		t.Fatalf("早于保留期的 Hits：%+v，%v", h, err)
	}
	// 范围为空也照样校验条件。
	if _, err := e.Query(ctx, Request{Start: start, End: end, Filter: Filter{Levels: []string{"debug"}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("范围为空时的不合法条件：%v", err)
	}
}

// 规范化的 LogsQL 文本（设计 6.5 的对应表）。
func TestLogsQL(t *testing.T) {
	start, end := testDay, testDay+3600_000
	tree, err := compileFilter(start, end, Filter{
		Components: []string{"trade", "storage-view", "trade"}, Hosts: []string{"control"},
		Levels: []string{"warn", "error"}, Important: true, Keyword: "bled memb", Caller: "view/follow",
		Event: "process_started", TraceID: "abc123", Fields: map[string]string{"symbol": "BTC-USDT", "k": "超时"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "_time:[" + logsql.FormatTime(start) + ", " + logsql.FormatTime(end) + `) {component in ("storage-view", "trade"), host="control"} ` +
		`level:in(warn, error) (level:in(error, fatal) OR event:*) *"bled memb"* caller:*"view/follow"* ` +
		`event:=process_started trace_id:=abc123 k:=超时 symbol:="BTC-USDT"`
	if got := tree.String(); got != want {
		t.Fatalf("LogsQL：\n得到 %s\n期望 %s", got, want)
	}
	tree, _ = compileFilter(start, end, Filter{Keyword: "关注项扫描失败"})
	if got := tree.String(); !strings.HasSuffix(got, ") *关注项扫描失败*") {
		t.Fatalf("LogsQL：%s", got)
	}
}
