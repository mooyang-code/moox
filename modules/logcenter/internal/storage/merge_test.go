package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// 按代合并的调度规则：假时钟按每秒一个小 part 写满一天，合并工作者每一秒都跟得上（大合并期间第 0 代暂时堆积是
// 设计第 11 节第 18 条的已知差别，这里测的是调度规则本身）。只模拟 part 的元数据，合并后的大小取来源之和（偏大）。
// 真实文件的同样场景见 TestMergeFullDayRealFiles（耗时长，默认跳过）。
func TestMergeScheduleFullDay(t *testing.T) {
	now := testDay
	s := &Storage{
		opts:       Options{Now: func() time.Time { return time.UnixMilli(now) }, RetentionDays: 7, MaxDiskBytes: 2 << 30},
		partitions: map[int64]*partition{},
		fullMerge:  map[int64]bool{},
		mergeCh:    make(chan struct{}, 1),
	}
	day := dayNumber(testDay)
	p := &partition{day: day, name: dayName(day), dir: t.TempDir()}
	s.partitions[day] = p
	var nextID uint64
	newPart := func(gen int, size int64) *part {
		pt := &part{id: nextID, name: partName(nextID), meta: partMeta{Gen: gen}, size: size}
		pt.refs.Store(1)
		nextID++
		return pt
	}
	const partSize = 3000 // 每秒十来行写成的小 part 的量级
	var flushed, merged int64
	maxGen := 0
	runMerges := func() {
		for {
			task := s.pickMergeLocked()
			if task == nil {
				return
			}
			if task.full {
				delete(s.fullMerge, task.p.day)
			}
			size := int64(0)
			for _, pt := range task.parts {
				size += pt.size
			}
			if !s.replacePartsLocked(task.p, task.parts, newPart(task.gen, size)) {
				t.Fatal("换进合并结果失败")
			}
			merged += size
			maxGen = max(maxGen, task.gen)
		}
	}
	peak := 0
	for sec := range int64(86400) {
		now = testDay + sec*1000
		if sec > 0 && sec%3600 == 0 {
			if err := s.Maintain(); err != nil {
				t.Fatal(err)
			}
		}
		p.parts = append(p.parts, newPart(0, partSize))
		flushed += partSize
		peak = max(peak, len(p.parts))
		runMerges()
	}
	before := len(p.parts)
	now = testDay + dayMillis + 30_000
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	runMerges()
	amp := float64(merged) / float64(flushed)
	t.Logf("当天活跃 part 峰值 %d，零点前 %d 个，最大代数 %d，写放大 %.2f", peak, before, maxGen, amp)
	if peak > 64 {
		t.Fatalf("活跃 part 峰值 %d 超过 64", peak)
	}
	if amp > 10 {
		t.Fatalf("写放大 %.2f 超过 10", amp)
	}
	if len(p.parts) != 1 {
		t.Fatalf("零点整体合成后应只剩 1 个 part，还有 %d 个", len(p.parts))
	}
	if maxGen < 4 {
		t.Fatalf("一天应到第 4 代，最大只到 %d", maxGen)
	}
}

// writeSeconds 按每秒一次落盘写 [from, to) 秒的数据，每次 1～2 行，每次落盘后等合并工作者空闲。返回写入的行与活跃 part 峰值。
func writeSeconds(t *testing.T, s *Storage, now *int64, from, to int64) ([]Row, int) {
	t.Helper()
	var all []Row
	peak := 0
	for sec := from; sec < to; sec++ {
		*now = testDay + sec*1000
		rows := []Row{{Stream: "a@h", Time: *now, Boot: "b1", Seq: uint64(sec), Level: "info", Msg: fmt.Sprintf("第 %d 秒 a", sec)}}
		if sec%3 == 0 {
			rows = append(rows, Row{Stream: "b@h", Time: *now + 5, Boot: "b2", Seq: uint64(sec), Level: "warn",
				Msg: fmt.Sprintf("第 %d 秒 b", sec), TraceID: fmt.Sprintf("%016x", sec/7)})
		}
		all = append(all, rows...)
		if err := s.Write(rows); err != nil {
			t.Fatal(err)
		}
		peak = max(peak, countParts(s))
		if err := s.WaitMerges(); err != nil {
			t.Fatal(err)
		}
	}
	return all, peak
}

func TestMergeRealParts(t *testing.T) {
	now := testDay
	s := openTest(t, t.TempDir(), Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }})
	rows, peak := writeSeconds(t, s, &now, 0, 600)
	want := normalizeRows(rows)
	assertSameRows(t, scanAll(t, s, testDay, testDay+dayMillis), want)
	st := s.Stats()
	if peak > 64 || st.Partitions[0].MaxGen != 2 {
		t.Fatalf("600 个 part 应合并到第 2 代且峰值不超过 64：峰值 %d，%+v", peak, st.Partitions)
	}

	// 过了零点，每小时检查把这一天整体合成一个；迟到的数据也并进去
	now = testDay + dayMillis + 60_000
	late := Row{Stream: "a@h", Time: testDay + 1000*700, Boot: "b1", Seq: 700, Msg: "迟到"}
	if err := s.Write([]Row{late}); err != nil {
		t.Fatal(err)
	}
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	st = s.Stats()
	if len(st.Partitions) != 1 || st.Partitions[0].Parts != 1 {
		t.Fatalf("零点合成后应只剩 1 个 part：%+v", st.Partitions)
	}
	assertSameRows(t, scanAll(t, s, testDay, testDay+dayMillis), normalizeRows(append(rows, late)))
	amp := float64(st.MergeBytes) / float64(st.FlushBytes)
	t.Logf("合并 %d 次，写放大 %.2f", st.Merges, amp)
	if amp > 10 {
		t.Fatalf("写放大 %.2f 超过 10", amp)
	}
	if entries, _ := os.ReadDir(filepath.Join(s.root, partitionsDir, "20261203", partsDir)); len(entries) != 1 {
		t.Fatalf("旧 part 目录没有删掉：%d 个", len(entries))
	}
}

// 合并进行中启动的查询：取快照之后来源被合并并删掉目录，查询照样读完。
func TestScanDuringMerge(t *testing.T) {
	now := testDay
	s := openTest(t, t.TempDir(), Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }})
	rows, _ := writeSeconds(t, s, &now, 0, mergeFanIn-1)
	if countParts(s) != mergeFanIn-1 {
		t.Fatalf("应有 %d 个 part", mergeFanIn-1)
	}
	var got []Row
	merged := false
	_, err := s.Scan(context.Background(), ScanRequest{Start: testDay, End: testDay + dayMillis, Columns: []string{ColMsg}},
		func(b *BlockRows, i int) bool {
			if !merged {
				merged = true
				// 再写一个凑满 16 个，等合并完成（来源目录已删）
				writeSeconds(t, s, &now, mergeFanIn-1, mergeFanIn)
				if countParts(s) != 1 {
					t.Errorf("合并后应只剩 1 个 part，还有 %d 个", countParts(s))
				}
			}
			got = append(got, Row{Stream: b.Stream, Time: b.Times[i], Msg: b.Value(ColMsg, i)})
			return true
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(rows) {
		t.Fatalf("查询应读完快照里的 %d 行，得到 %d 行", len(rows), len(got))
	}
}

// “新 part 已改名、旧目录未删”时中断，重开后删掉来源，没有重复行。
func TestMergeInterruptedBeforeDelete(t *testing.T) {
	now := testDay
	dir := t.TempDir()
	s := openTest(t, dir, Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }})
	crash := errors.New("模拟中断")
	var crashed atomic.Bool
	s.testHook = func(step string) error {
		switch {
		case step == "merge-before-replace" && crashed.CompareAndSwap(false, true):
			return crash // 新 part 已改名、来源还没删
		case step == "after-rename" && crashed.Load():
			return crash // 进程已“崩溃”：之后合并工作者的重试都在改名后失败，失败时会删掉自己的新 part
		}
		return nil
	}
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
		t.Fatalf("合并应在换进之前中断，得到 %v", err)
	}
	s.Close()
	entries, _ := os.ReadDir(filepath.Join(dir, partitionsDir, "20261203", partsDir))
	if len(entries) != mergeFanIn+1 {
		t.Fatalf("中断时盘上应有 16 个来源和 1 个新 part，得到 %d 个", len(entries))
	}

	s = openTest(t, dir, Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }})
	if countParts(s) != 1 {
		t.Fatalf("重开后应只剩合并出的 1 个 part，有 %d 个", countParts(s))
	}
	assertSameRows(t, scanAll(t, s, testDay, testDay+dayMillis), normalizeRows(rows))
	entries, _ = os.ReadDir(filepath.Join(dir, partitionsDir, "20261203", partsDir))
	if len(entries) != 1 {
		t.Fatalf("来源目录没有删掉：%d 个", len(entries))
	}
}

// 真实文件按每秒一个小 part 写满一天，量耗时用。设 LOGCENTER_FULLDAY_REAL=1 才运行。
func TestMergeFullDayRealFiles(t *testing.T) {
	if os.Getenv("LOGCENTER_FULLDAY_REAL") == "" {
		t.Skip("设 LOGCENTER_FULLDAY_REAL=1 才运行")
	}
	start := time.Now()
	now := testDay
	s := openTest(t, t.TempDir(), Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }})
	_, peak := writeSeconds(t, s, &now, 0, 86400)
	now = testDay + dayMillis + 60_000
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	amp := float64(st.MergeBytes) / float64(st.FlushBytes)
	t.Logf("耗时 %s，峰值 %d，合并 %d 次，写放大 %.2f，剩 %d 个 part", time.Since(start), peak, st.Merges, amp, st.Partitions[0].Parts)
	if peak > 64 || amp > 10 || st.Partitions[0].Parts != 1 {
		t.Fatal("不达标")
	}
}

// 合并连续失败时记下次数与开始时间，成功一次即清零：关注项据此上报与消除。
func TestMergeFailingCountsConsecutiveFailures(t *testing.T) {
	now := testDay
	s := openTest(t, t.TempDir(), Options{NoSync: true, Now: func() time.Time { return time.UnixMilli(now) }})
	broken := errors.New("读不出来源块")
	var failing atomic.Bool
	failing.Store(true)
	s.testHook = func(step string) error {
		if step == "merge-before-replace" && failing.Load() {
			return broken
		}
		return nil
	}
	for sec := range int64(mergeFanIn) {
		now = testDay + sec*1000
		if err := s.Write([]Row{{Stream: "a@h", Time: now, Boot: "b", Seq: uint64(sec), Msg: "行"}}); err != nil {
			t.Fatal(err)
		}
	}
	for s.Stats().MergeFailing < 3 {
		if err := s.WaitMerges(); !errors.Is(err, broken) {
			t.Fatalf("合并应失败，得到 %v", err)
		}
	}
	if s.Stats().MergeFailingSince.IsZero() {
		t.Fatal("应记下开始失败的时间")
	}
	failing.Store(false)
	_ = s.WaitMerges() // 可能先报出最后一次还没报过的失败
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	if got := s.Stats().MergeFailing; got != 0 {
		t.Fatalf("成功之后应清零，得到 %d", got)
	}
}
