package storage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 2026-12-03 00:00:00 UTC
const testDay = int64(1_796_256_000_000)

func openTest(t *testing.T, dir string, opts Options) *Storage {
	t.Helper()
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.UnixMilli(testDay + 12*3600*1000) }
	}
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// scanAll 读出时间范围内的全部行（全部列），按流与块内顺序排好，便于与期望比较。
func scanAll(t *testing.T, s *Storage, start, end int64) []Row {
	t.Helper()
	var rows []Row
	cols := []string{ColSeq, ColMsg, ColLevel, ColCaller, ColEvent, ColBoot, ColTraceID, "k0", "k1", "k2"}
	_, err := s.Scan(context.Background(), ScanRequest{Start: start, End: end, Columns: cols}, func(b *BlockRows, i int) bool {
		r := Row{
			Stream: b.Stream, Time: b.Times[i], Seq: b.Seq(i),
			Msg: b.Value(ColMsg, i), Level: b.Value(ColLevel, i), Caller: b.Value(ColCaller, i),
			Event: b.Value(ColEvent, i), Boot: b.Value(ColBoot, i), TraceID: b.Value(ColTraceID, i),
		}
		for _, k := range []string{"k0", "k1", "k2"} {
			if v := b.Value(k, i); v != "" {
				r.Fields = append(r.Fields, Field{Key: k, Value: v})
			}
		}
		rows = append(rows, r)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	return normalizeRows(rows)
}

func countParts(s *Storage) int {
	n := 0
	for _, p := range s.Stats().Partitions {
		n += p.Parts
	}
	return n
}

func TestWriteReopen(t *testing.T) {
	dir := t.TempDir()
	rng := rand.New(rand.NewPCG(7, 8))
	rows := randomRows(rng, 3000, []string{"a@h", "b@h"}, testDay)
	want := normalizeRows(rows)

	// tmp/ 里写到一半的残留在启动时清掉
	if err := os.MkdirAll(filepath.Join(dir, tmpDir, "0000000000000009"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := openTest(t, dir, Options{})
	if entries, _ := os.ReadDir(filepath.Join(dir, tmpDir)); len(entries) != 0 {
		t.Fatalf("tmp/ 没有清空：%v", entries)
	}
	if err := s.Write(nil); err != nil {
		t.Fatal(err)
	}
	if countParts(s) != 0 {
		t.Fatal("空写入不应落盘")
	}
	if err := s.Write(rows); err != nil {
		t.Fatal(err)
	}
	assertSameRows(t, scanAll(t, s, testDay, testDay+dayMillis), want)
	s.Close()

	s = openTest(t, dir, Options{})
	assertSameRows(t, scanAll(t, s, testDay, testDay+dayMillis), want)
	// part 编号接着已有的最大值
	if s.nextID != 1 {
		t.Fatalf("重开后的下一个编号应为 1，得到 %d", s.nextID)
	}
	if err := s.Write(randomRows(rng, 10, []string{"a@h"}, testDay)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, partitionsDir, "20261203", partsDir, partName(1))); err != nil {
		t.Fatalf("第二个 part 应为编号 1：%v", err)
	}
}

func TestWriteAcrossMidnight(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{})
	rows := []Row{
		{Stream: "a@h", Time: testDay - 1, Msg: "前一天最后一毫秒"},
		{Stream: "a@h", Time: testDay, Msg: "零点"},
		{Stream: "b@h", Time: testDay + dayMillis - 1, Msg: "当天最后一毫秒"},
	}
	var flushed []string
	s.opts.OnFlush = func(f FlushInfo) { flushed = append(flushed, fmt.Sprintf("%s:%d", f.Day, f.Rows)) }
	if err := s.Write(rows); err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	if len(st.Partitions) != 2 || st.Partitions[0].Day != "20261202" || st.Partitions[1].Day != "20261203" ||
		st.Partitions[0].Rows != 1 || st.Partitions[1].Rows != 2 {
		t.Fatalf("分区不对：%+v", st.Partitions)
	}
	if fmt.Sprint(flushed) != "[20261202:1 20261203:2]" {
		t.Fatalf("落盘统计不对：%v", flushed)
	}
	if got := scanAll(t, s, math.MinInt64/2, math.MaxInt64/2); len(got) != 3 {
		t.Fatalf("应读出 3 行，得到 %d", len(got))
	}
}

// 在落盘的各步之间模拟中断（进程在这一步之后崩溃），重开后已返回的数据都在，没有半个 part，也没有重复。
func TestWriteInterrupted(t *testing.T) {
	for _, step := range []string{"flush-before-rename", "after-rename"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			rng := rand.New(rand.NewPCG(9, 10))
			s := openTest(t, dir, Options{})
			first := randomRows(rng, 500, []string{"a@h"}, testDay)
			want := normalizeRows(first)
			if err := s.Write(first); err != nil {
				t.Fatal(err)
			}
			second := randomRows(rng, 300, []string{"a@h", "b@h"}, testDay)
			crash := errors.New("模拟中断")
			s.testHook = func(name string) error {
				if name == step {
					return crash
				}
				return nil
			}
			err := s.Write(second)
			if !errors.Is(err, crash) {
				t.Fatalf("应在 %s 中断，得到 %v", step, err)
			}
			s.Close()

			s = openTest(t, dir, Options{})
			got := scanAll(t, s, testDay, testDay+dayMillis)
			switch len(got) {
			case len(first):
				assertSameRows(t, got, want)
			case len(first) + len(second):
				// 改名之后中断：这一批已经在盘上（没有确认，上报端会重发，属于已知差别第 4 条的情形）
				assertSameRows(t, got, normalizeRows(append(first, second...)))
			default:
				t.Fatalf("重开后有 %d 行，既不是 %d 也不是 %d", len(got), len(first), len(first)+len(second))
			}
			if entries, _ := os.ReadDir(filepath.Join(dir, tmpDir)); len(entries) != 0 {
				t.Fatalf("tmp/ 没有清空：%v", entries)
			}
		})
	}
}
