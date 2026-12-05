package storage

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func partitionDays(s *Storage) []string {
	var days []string
	for _, p := range s.Stats().Partitions {
		days = append(days, p.Day)
	}
	return days
}

// writeDays 给 today 前后的若干天各写 n 次（每次一个 part）。
func writeDays(t *testing.T, s *Storage, today int64, offsets []int64, n int) {
	t.Helper()
	for _, off := range offsets {
		for i := range n {
			ts := (today+off)*dayMillis + 3600_000 + int64(i)
			msg := fmt.Sprintf("第 %d 天第 %d 次 %0200d", off, i, i)
			if err := s.Write([]Row{{Stream: "a@h", Time: ts, Msg: msg}}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestMaintainRetention(t *testing.T) {
	now := testDay + 10*3600_000 // 2026-12-03 10:00 UTC
	s := openTest(t, t.TempDir(), Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }})
	today := dayNumber(now)
	writeDays(t, s, today, []int64{-9, -8, -7, -1, 0, 2}, 1)
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	// 早于“今天 − 7 天”的删掉；今天 − 7 天、今天与日期在今天之后的都留着
	want := []string{"20261126", "20261202", "20261203", "20261205"}
	if got := partitionDays(s); !slices.Equal(got, want) {
		t.Fatalf("保留期删除后剩 %v，期望 %v", got, want)
	}
}

func TestMaintainDiskLimit(t *testing.T) {
	now := testDay + 10*3600_000
	opts := Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }}
	dir := t.TempDir()
	s := openTest(t, dir, opts)
	today := dayNumber(now)
	writeDays(t, s, today, []int64{-3, -2, -1, 0, 1}, 1)
	sizes := map[string]int64{}
	for _, p := range s.Stats().Partitions {
		sizes[p.Day] = p.Size
	}
	s.Close()

	// 上限只放得下最新两天的过去分区：从最旧的一天删起
	opts.MaxDiskBytes = sizes["20261201"] + sizes["20261202"] + sizes["20261203"] + sizes["20261204"]
	s = openTest(t, dir, opts)
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if got, want := partitionDays(s), []string{"20261201", "20261202", "20261203", "20261204"}; !slices.Equal(got, want) {
		t.Fatalf("超上限删除后剩 %v，期望 %v", got, want)
	}
	if s.Stats().Rejecting {
		t.Fatal("没超上限不应拒收")
	}
	s.Close()

	// 上限比今天加以后的还小：过去的全删，今天与以后的不删，开始拒收
	opts.MaxDiskBytes = max(sizes["20261203"], sizes["20261204"])
	s = openTest(t, dir, opts)
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if got, want := partitionDays(s), []string{"20261203", "20261204"}; !slices.Equal(got, want) {
		t.Fatalf("只剩今天时剩 %v，期望 %v", got, want)
	}
	if !s.Stats().Rejecting {
		t.Fatal("只剩今天仍超上限时应拒收")
	}
	if err := s.Write([]Row{{Stream: "a@h", Time: now, Msg: "x"}}); !errors.Is(err, ErrRejected) {
		t.Fatalf("拒收时写入应返回 ErrRejected，得到 %v", err)
	}

	// 跨天后的下一次检查：前一天变成过去，删掉后恢复接收
	now += dayMillis
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if got, want := partitionDays(s), []string{"20261204"}; !slices.Equal(got, want) || s.Stats().Rejecting {
		t.Fatalf("跨天检查后剩 %v、拒收 %v", got, s.Stats().Rejecting)
	}
	if err := s.Write([]Row{{Stream: "a@h", Time: now, Msg: "x"}}); err != nil {
		t.Fatal(err)
	}
}

func TestMaintainMergesPastDays(t *testing.T) {
	now := testDay + 10*3600_000
	s := openTest(t, t.TempDir(), Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }})
	today := dayNumber(now)
	writeDays(t, s, today, []int64{-2, -1, 0, 1}, 3)
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	// 过了当天的整体合成一个；今天与以后的不动
	got := map[string]int{}
	for _, p := range s.Stats().Partitions {
		got[p.Day] = p.Parts
	}
	if fmt.Sprint(got) != "map[20261201:1 20261202:1 20261203:3 20261204:3]" {
		t.Fatalf("每小时检查后的 part 数：%v", got)
	}
}
