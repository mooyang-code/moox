package storage

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// scanCase 是一种查询条件：块级跳过条件加逐行判断。
type scanCase struct {
	name   string
	col    string
	conds  []Cond
	accept func(v string) bool
}

func exactCase(col, value string) scanCase {
	return scanCase{name: col + ":=" + value, col: col, conds: []Cond{{Column: col, Tokens: Tokens(value)}},
		accept: func(v string) bool { return v == value }}
}

func substringCase(sub string) scanCase {
	c := scanCase{name: "*" + sub + "*", col: ColMsg, accept: func(v string) bool { return strings.Contains(v, sub) }}
	if bg := HanBigrams(sub); len(bg) > 0 {
		c.conds = []Cond{{Column: ColMsg, Tokens: bg}}
	}
	return c
}

func rowValue(r *Row, col string) string {
	switch col {
	case ColMsg:
		return r.Msg
	case ColEvent:
		return r.Event
	case ColTraceID:
		return r.TraceID
	}
	return ""
}

func rowKey(stream string, t int64, seq uint64) string {
	return fmt.Sprintf("%s|%d|%d", stream, t, seq)
}

// 随机条件下，扫描结果与逐行全扫一致；能统计读了多少块、跳过多少块。
func TestScanMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 12))
	s := openTest(t, t.TempDir(), Options{NoSync: true})
	streams := []string{"a@h1", "b@h2", "c@h3"}
	var all []Row
	for range 40 {
		rows := randomRows(rng, 500, streams, testDay+rng.Int64N(20)*3600_000)
		all = append(all, rows...)
		if err := s.Write(slices.Clone(rows)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	traced := slices.IndexFunc(all[100:], func(r Row) bool { return r.TraceID != "" }) + 100
	cases := []scanCase{
		exactCase(ColTraceID, all[traced].TraceID),
		exactCase(ColTraceID, "0000000000000000"),
		exactCase(ColEvent, "process_started"),
		substringCase("关注项扫描"),
		substringCase("应用行"),
		substringCase("rror tim"),
		substringCase("序号=1 9"),
		{name: "全部", col: ColMsg, accept: func(string) bool { return true }},
	}
	for round := range 60 {
		c := cases[round%len(cases)]
		start := testDay + rng.Int64N(22*3600_000)
		end := start + rng.Int64N(6*3600_000)
		var want []string
		var only []string
		var match func(string) bool
		if rng.IntN(2) == 0 {
			only = []string{streams[rng.IntN(len(streams))]}
			match = func(s string) bool { return s == only[0] }
		}
		for i := range all {
			r := &all[i]
			if r.Time < start || r.Time >= end || (only != nil && r.Stream != only[0]) || !c.accept(rowValue(r, c.col)) {
				continue
			}
			want = append(want, rowKey(r.Stream, r.Time, r.Seq))
		}
		var got []string
		st, err := s.Scan(context.Background(), ScanRequest{Start: start, End: end, StreamMatch: match, Conds: c.conds, Columns: []string{ColSeq, c.col}},
			func(b *BlockRows, i int) bool {
				if c.accept(b.Value(c.col, i)) {
					got = append(got, rowKey(b.Stream, b.Times[i], b.Seq(i)))
				}
				return true
			})
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s [%d, %d) 流 %v：得到 %d 行，期望 %d 行", c.name, start, end, only, len(got), len(want))
		}
		if st.Blocks != st.SkippedByRange+st.SkippedByCond+st.BlocksRead {
			t.Fatalf("块数对不上：%+v", st)
		}
		// 只解码时间列、序号列与条件列
		if st.ColumnsRead > 3*st.BlocksRead {
			t.Fatalf("解码了不需要的列：%+v", st)
		}
	}

	// 精确值与两字以上的汉字子串能靠块头与布隆过滤器跳过块
	for _, c := range []scanCase{exactCase(ColTraceID, all[traced].TraceID), exactCase(ColTraceID, "ffffffffffffffff"), substringCase("不存在的词")} {
		st, err := s.Scan(context.Background(), ScanRequest{Start: testDay, End: testDay + dayMillis, Conds: c.conds, Columns: []string{c.col}},
			func(*BlockRows, int) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s：%+v", c.name, st)
		if st.SkippedByCond == 0 || st.BlocksRead > st.Blocks/2 {
			t.Fatalf("%s 应跳过大部分块：%+v", c.name, st)
		}
	}
}

func TestScanStopsAndCancels(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{NoSync: true})
	rng := rand.New(rand.NewPCG(13, 14))
	if err := s.Write(randomRows(rng, 1000, []string{"a@h"}, testDay)); err != nil {
		t.Fatal(err)
	}
	n := 0
	st, err := s.Scan(context.Background(), ScanRequest{Start: testDay, End: testDay + dayMillis}, func(*BlockRows, int) bool {
		n++
		return n < 10
	})
	if err != nil || n != 10 || st.Rows != 10 {
		t.Fatalf("回调返回 false 应停止：n=%d %+v %v", n, st, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Scan(ctx, ScanRequest{Start: testDay, End: testDay + dayMillis}, func(*BlockRows, int) bool { return true }); err == nil {
		t.Fatal("取消后应返回错误")
	}
}

// AllColumns 读出整行（含其余字段），StreamMatch 只留下指定的流，并按流跳过块。
func TestScanAllColumnsAndStreamMatch(t *testing.T) {
	rng := rand.New(rand.NewPCG(21, 22))
	s := openTest(t, t.TempDir(), Options{NoSync: true})
	streams := []string{"a@h1", "b@h2", "c@h3"}
	rows := randomRows(rng, 3000, streams, testDay)
	if err := s.Write(slices.Clone(rows)); err != nil {
		t.Fatal(err)
	}
	var got []Row
	st, err := s.Scan(context.Background(), ScanRequest{
		Start: testDay, End: testDay + 3_600_000, AllColumns: true,
		StreamMatch: func(stream string) bool { return stream != "b@h2" },
	}, func(b *BlockRows, i int) bool {
		r := Row{Stream: b.Stream, Time: b.Times[i], Seq: b.Seq(i)}
		for _, name := range b.Columns() {
			v := b.Value(name, i)
			switch name {
			case ColMsg:
				r.Msg = v
			case ColLevel:
				r.Level = v
			case ColCaller:
				r.Caller = v
			case ColEvent:
				r.Event = v
			case ColBoot:
				r.Boot = v
			case ColTraceID:
				r.TraceID = v
			default:
				if v != "" {
					r.Fields = append(r.Fields, Field{Key: name, Value: v})
				}
			}
		}
		got = append(got, r)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	want := slices.DeleteFunc(slices.Clone(rows), func(r Row) bool { return r.Stream == "b@h2" })
	assertSameRows(t, normalizeRows(got), normalizeRows(want))
	if st.SkippedByRange == 0 {
		t.Fatalf("没有按流跳过块：%+v", st)
	}
}
