package storage

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// writeTestPart 用 partWriter 直接写一个 part 再打开，不经过 Storage。
func writeTestPart(t *testing.T, rows []Row) *part {
	t.Helper()
	dir := filepath.Join(t.TempDir(), partName(1))
	w, err := newPartWriter(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	sorted := slices.Clone(rows)
	sortForWrite(sorted)
	for i := range sorted {
		if err := w.add(&sorted[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := w.finish(0, nil); err != nil {
		t.Fatal(err)
	}
	pt, err := openPart(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pt.decRef)
	return pt
}

func sortForWrite(rows []Row) {
	slices.SortFunc(rows, func(a, b Row) int {
		if c := strings.Compare(a.Stream, b.Stream); c != 0 {
			return c
		}
		return compareRows(&a, &b)
	})
}

// normalizeRows 把行整理成读出来应有的样子：按流与块内顺序排好，其余字段去掉空值、按键排序。
func normalizeRows(rows []Row) []Row {
	out := make([]Row, len(rows))
	for i, r := range rows {
		r.Fields = slices.DeleteFunc(slices.Clone(r.Fields), func(f Field) bool { return f.Value == "" })
		slices.SortFunc(r.Fields, func(a, b Field) int { return cmp.Compare(a.Key, b.Key) })
		if len(r.Fields) == 0 {
			r.Fields = nil
		}
		out[i] = r
	}
	sortForWrite(out)
	return out
}

func readAllRows(t *testing.T, pt *part) []Row {
	t.Helper()
	var rows []Row
	for i := range pt.blocks {
		got, err := pt.readRows(&pt.blocks[i])
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, got...)
	}
	return rows
}

func assertSameRows(t *testing.T, got, want []Row) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("行数 %d，期望 %d", len(got), len(want))
	}
	for i := range got {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("第 %d 行不同：\n得到 %+v\n期望 %+v", i, got[i], want[i])
		}
	}
}

// randomRows 生成随机记录，用于往返测试。
func randomRows(rng *rand.Rand, n int, streams []string, base int64) []Row {
	levels := []string{"info", "warn", "error", "fatal"}
	words := []string{"storage", "view", "跟随应用行变更", "周期就绪", "error", "timeout", "交易关注项扫描失败", "dataset_a", "序号=1"}
	rows := make([]Row, n)
	for i := range rows {
		var msg strings.Builder
		for range 1 + rng.IntN(8) {
			msg.WriteString(words[rng.IntN(len(words))])
			msg.WriteByte(' ')
			msg.WriteString(fmt.Sprint(rng.IntN(1000)))
			msg.WriteByte(' ')
		}
		r := Row{
			Stream: streams[rng.IntN(len(streams))],
			Time:   base + rng.Int64N(3_600_000),
			Boot:   fmt.Sprintf("boot%d", rng.IntN(3)),
			Seq:    rng.Uint64N(1 << 40),
			Level:  levels[rng.IntN(len(levels))],
			Caller: fmt.Sprintf("pkg/file%d.go:%d", rng.IntN(5), rng.IntN(300)),
			Msg:    msg.String(),
		}
		if rng.IntN(10) == 0 {
			r.Event = "process_started"
		}
		if rng.IntN(5) < 3 {
			r.TraceID = fmt.Sprintf("%016x", rng.Uint64())
		}
		for k := range rng.IntN(4) {
			r.Fields = append(r.Fields, Field{Key: fmt.Sprintf("k%d", k), Value: fmt.Sprint(rng.IntN(20))})
		}
		rows[i] = r
	}
	return rows
}

func TestBlockRoundTripRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	rows := randomRows(rng, 20000, []string{"a@h1", "b@h2", "c@h3"}, 1_796_256_000_000)
	pt := writeTestPart(t, rows)
	assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	if pt.meta.Rows != len(rows) {
		t.Fatalf("meta 行数 %d", pt.meta.Rows)
	}
}

func TestBlockRoundTripEdges(t *testing.T) {
	const base = 1_796_256_000_000
	row := func(i int) Row {
		return Row{Stream: "s@h", Time: base + int64(i), Boot: "b", Seq: uint64(i), Level: "info", Msg: fmt.Sprint("m", i)}
	}
	t.Run("空字段", func(t *testing.T) {
		rows := []Row{
			{Stream: "s@h", Time: base},
			{Stream: "s@h", Time: base + 1, Fields: []Field{{Key: "k", Value: ""}, {Key: "z", Value: "1"}}},
			{Stream: "s@h", Time: base + 2, Msg: "", Level: "", Fields: []Field{{Key: "k", Value: "v"}}},
		}
		pt := writeTestPart(t, rows)
		assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	})
	t.Run("32 个字段与 4KB 消息", func(t *testing.T) {
		var rows []Row
		for i := range 50 {
			r := row(i)
			r.Msg = strings.Repeat("长消息 long ", 400)[:4096-i%4]
			for k := range 32 {
				r.Fields = append(r.Fields, Field{Key: fmt.Sprintf("f%02d", k), Value: strings.Repeat("v", 1024)[:1024-k-i%3]})
			}
			rows = append(rows, r)
		}
		pt := writeTestPart(t, rows)
		assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	})
	t.Run("块内取值全相同", func(t *testing.T) {
		var rows []Row
		for i := range 100 {
			r := row(i)
			r.Msg, r.Caller, r.TraceID = "same", "a.go:1", "trace"
			r.Fields = []Field{{Key: "k", Value: "same"}}
			rows = append(rows, r)
		}
		pt := writeTestPart(t, rows)
		bh := &pt.blocks[0]
		for _, name := range []string{ColMsg, ColCaller, ColTraceID, ColLevel, ColBoot, "k"} {
			if ch := bh.column(name); ch == nil || ch.kind != kindConst {
				t.Fatalf("列 %s 应为常量：%+v", name, ch)
			}
		}
		assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	})
	t.Run("取值超过 256 个", func(t *testing.T) {
		var rows []Row
		for i := range 300 {
			r := row(i)
			r.TraceID = fmt.Sprintf("%016x", i)
			r.Caller = fmt.Sprintf("c%d", i%256) // 恰好 256 个，用字典
			rows = append(rows, r)
		}
		pt := writeTestPart(t, rows)
		bh := &pt.blocks[0]
		if ch := bh.column(ColTraceID); ch.kind != kindStr || ch.bloomSize == 0 {
			t.Fatalf("300 个取值应为字符串列并带布隆过滤器：%+v", ch)
		}
		if ch := bh.column(ColCaller); ch.kind != kindDict || len(ch.dict) != 256 {
			t.Fatalf("256 个取值应为字典列：kind=%d dict=%d", ch.kind, len(ch.dict))
		}
		assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	})
	t.Run("按 8192 行切块", func(t *testing.T) {
		var rows []Row
		for i := range 2*blockMaxRows + 5 {
			rows = append(rows, row(i))
		}
		pt := writeTestPart(t, rows)
		if len(pt.blocks) != 3 || pt.blocks[0].rows != blockMaxRows || pt.blocks[2].rows != 5 {
			t.Fatalf("切块不对：%d 块", len(pt.blocks))
		}
		assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	})
	t.Run("按 4MB 切块", func(t *testing.T) {
		var rows []Row
		for i := range 2100 {
			r := row(i)
			r.Msg = strings.Repeat(fmt.Sprint(i%10), 4000)
			rows = append(rows, r)
		}
		pt := writeTestPart(t, rows)
		if len(pt.blocks) != 3 {
			t.Fatalf("2100 行 × 4KB 应切成 3 块，得到 %d 块", len(pt.blocks))
		}
		for _, bh := range pt.blocks {
			if bh.rows*4000 > blockMaxBytes {
				t.Fatalf("块超过 4MB：%d 行", bh.rows)
			}
		}
		assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	})
	t.Run("字段键各不相同时按格数切块", func(t *testing.T) {
		// 每行 32 个互不相同的键：不按格数切块时一块要 1000 × 32000 格
		var rows []Row
		for i := range 1000 {
			r := row(i)
			for j := range 32 {
				r.Fields = append(r.Fields, Field{Key: fmt.Sprintf("k%d_%d", i, j), Value: "v"})
			}
			slices.SortFunc(r.Fields, func(a, b Field) int { return strings.Compare(a.Key, b.Key) })
			rows = append(rows, r)
		}
		pt := writeTestPart(t, rows)
		if len(pt.blocks) < 2 {
			t.Fatalf("应切成多块，得到 %d 块", len(pt.blocks))
		}
		for _, bh := range pt.blocks {
			if fieldCols := len(bh.cols) - 2; bh.rows*fieldCols > blockMaxCells {
				t.Fatalf("块的格数超过上限：%d 行 × %d 个字段列", bh.rows, fieldCols)
			}
		}
		assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	})
	t.Run("不同的流分开成块", func(t *testing.T) {
		rows := []Row{row(1), row(2), row(3)}
		rows[1].Stream = "a@h"
		pt := writeTestPart(t, rows)
		if len(pt.blocks) != 2 || pt.blocks[0].stream != "a@h" || pt.blocks[1].stream != "s@h" {
			t.Fatalf("块的流不对：%+v", pt.blocks)
		}
		assertSameRows(t, readAllRows(t, pt), normalizeRows(rows))
	})
}
