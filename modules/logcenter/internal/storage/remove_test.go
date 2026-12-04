package storage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// crashMidRemove 返回一个测试钩子：第一次走到“已改名进 tmp/、还没删”时，把 tmp/ 里每个待删目录
// 删掉一部分文件（模拟 RemoveAll 删到一半进程退出），然后报中断。
func crashMidRemove(t *testing.T, dir string, crash error) func(string) error {
	var done atomic.Bool
	return func(step string) error {
		if step != "remove-after-rename" || !done.CompareAndSwap(false, true) {
			return nil
		}
		victims := []string{"meta.json", "columns.bin", "index.bin"}
		n := 0
		filepath.WalkDir(filepath.Join(dir, tmpDir), func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && slices.Contains(victims, d.Name()) && strings.Contains(path, "del-") {
				if d.Name() == victims[n%len(victims)] {
					os.Remove(path)
				}
				n++
			}
			return nil
		})
		if n == 0 {
			t.Errorf("tmp/ 里没有待删的 part 文件")
		}
		return crash
	}
}

// 合并后删来源删到一半中断：重开能起来，只剩合并出的 part，行不重复不缺。
func TestMergeInterruptedMidRemove(t *testing.T) {
	now := testDay
	dir := t.TempDir()
	opts := Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }}
	s := openTest(t, dir, opts)
	crash := errors.New("模拟中断")
	s.testHook = crashMidRemove(t, dir, crash)
	var rows []Row
	for sec := range int64(mergeFanIn) {
		now = testDay + sec*1000
		r := Row{Stream: "a@h", Time: now, Boot: "b", Seq: uint64(sec), Msg: fmt.Sprint("行", sec)}
		rows = append(rows, r)
		if err := s.Write([]Row{r}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WaitMerges(); !errors.Is(err, crash) {
		t.Fatalf("合并应在删来源时中断，得到 %v", err)
	}
	s.Close()

	s = openTest(t, dir, opts)
	if countParts(s) != 1 {
		t.Fatalf("重开后应只剩合并出的 1 个 part，有 %d 个", countParts(s))
	}
	assertSameRows(t, scanAll(t, s, testDay, testDay+dayMillis), normalizeRows(rows))
	if entries, _ := os.ReadDir(filepath.Join(dir, tmpDir)); len(entries) != 0 {
		t.Fatalf("tmp/ 没有清空：%v", entries)
	}
}

// 每小时检查删分区删到一半中断：重开能起来，被删的分区不再出现，其余分区完好。
func TestMaintainInterruptedMidRemove(t *testing.T) {
	now := testDay + 10*3600_000
	dir := t.TempDir()
	opts := Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }}
	s := openTest(t, dir, opts)
	today := dayNumber(now)
	writeDays(t, s, today, []int64{-9, -8, 0}, 3)
	crash := errors.New("模拟中断")
	s.testHook = crashMidRemove(t, dir, crash)
	if err := s.Maintain(); !errors.Is(err, crash) {
		t.Fatalf("每小时检查应在删分区时中断，得到 %v", err)
	}
	s.Close()

	s = openTest(t, dir, opts)
	if got, want := partitionDays(s), []string{"20261203"}; !slices.Equal(got, want) {
		t.Fatalf("重开后剩 %v，期望 %v", got, want)
	}
	if got := scanAll(t, s, today*dayMillis, (today+1)*dayMillis); len(got) != 3 {
		t.Fatalf("今天应有 3 行，读到 %d 行", len(got))
	}
}
