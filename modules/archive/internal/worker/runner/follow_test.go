package runner

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/archive/internal/schedule"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/source"
	"github.com/mooyang-code/moox/modules/archive/internal/worker/staging"
	archivepb "github.com/mooyang-code/moox/modules/archive/proto/archivegen"
)

func changeCursor(t *testing.T, e *env) uint64 {
	t.Helper()
	storeID, sequence, ok, err := e.store.ChangeCursor(context.Background(), "crypto", "ds_1m")
	if err != nil || !ok || storeID != "store" {
		t.Fatalf("change cursor = %q/%d ok=%v err=%v", storeID, sequence, ok, err)
	}
	return sequence
}

func rescanState(t *testing.T, e *env) (time.Time, time.Time, bool) {
	t.Helper()
	from, until, ok, err := e.store.Rescan(context.Background(), "crypto", "ds_1m")
	if err != nil {
		t.Fatal(err)
	}
	return from, until, ok
}

func span(subject string, start, end time.Time) source.ChangeSpan {
	return source.ChangeSpan{SubjectID: subject, Start: start, End: end}
}

// firstFollow 做一次首次运行：回补起点 10-16 23:00，BTC 在 10-17 00:00 起有 60 行，读完后只有 10-17 一个分区。
func firstFollow(t *testing.T, e *env) {
	t.Helper()
	e.src.rows = rows("BTC", time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC), 60, 1)
	out := e.run(2000, func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = "2026-10-16T23:00:00Z" }, nil)
	if out.Status != "succeeded" {
		t.Fatalf("首次运行: %+v", out)
	}
	if _, _, ok := rescanState(t, e); ok {
		t.Fatal("首次运行应读完整段重读")
	}
	e.src.requests = nil
}

// minuteWindow 模拟秒窗口：每分钟只在 [第 25 秒, 第 55 秒) 允许读取。
func minuteWindow(t time.Time) time.Time {
	minute := t.Truncate(time.Minute)
	switch offset := t.Sub(minute); {
	case offset < schedule.AllowFromSecond*time.Second:
		return minute.Add(schedule.AllowFromSecond * time.Second)
	case offset >= schedule.AllowUntilSecond*time.Second:
		return minute.Add(time.Minute + schedule.AllowFromSecond*time.Second)
	}
	return t
}

func TestHourQuietWindowOnlyExportsAndManualOnlyRegistersTheRescan(t *testing.T) {
	e := newEnv(t)
	firstFollow(t, e)
	cursor, calls := changeCursor(t, e), e.src.changeCalls
	e.src.changeLog = append(e.src.changeLog, []source.ChangeSpan{span("BTC", time.Date(2026, 10, 17, 0, 5, 0, 0, time.UTC), time.Date(2026, 10, 17, 0, 5, 0, 0, time.UTC))})
	// 整点窗口：下一个允许读取的时刻要等 5 分钟以上。10-17 的分区已到导出时间，照样导出。
	e.pace.allowed = func(t time.Time) time.Time { return t.Add(5 * time.Minute) }
	e.now = time.Date(2026, 10, 18, 0, 59, 0, 0, time.UTC)
	out := e.run(2000, nil, nil)
	if out.Status != "succeeded" || !strings.Contains(out.Message, "整点窗口内只做导出与定稿") || out.Exported != 1 {
		t.Fatalf("out = %+v", out)
	}
	if e.src.changeCalls != calls || len(e.src.requests) != 0 || changeCursor(t, e) != cursor {
		t.Fatalf("整点窗口内不读日志也不读行: changeCalls %d→%d requests=%d", calls, e.src.changeCalls, len(e.src.requests))
	}
	// manual：只登记重读进度（取头部位点不等窗口），交给之后的 follow。
	waits, heads := e.pace.waits, e.src.headCalls
	out = e.run(2000, func(a *archivepb.RunAssignment) { a.Kind = "manual" }, nil)
	from, until, ok := rescanState(t, e)
	if out.Status != "succeeded" || !ok || !from.Equal(time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)) || !until.Equal(e.now) {
		t.Fatalf("manual 应登记 [最早分区, 现在): %v %v %v out=%+v", from, until, ok, out)
	}
	if e.pace.waits != waits || e.src.headCalls != heads+1 || len(e.src.requests) != 0 || !out.RescanFrom.Equal(from) || !out.RescanUntil.Equal(until) {
		t.Fatalf("manual 不等窗口、不读行并带回重读进度: waits %d→%d heads %d→%d requests=%d rescan=%v~%v msg=%q", waits, e.pace.waits, heads, e.src.headCalls, len(e.src.requests), out.RescanFrom, out.RescanUntil, out.Message)
	}
	if changeCursor(t, e) != uint64(len(e.src.changeLog)) {
		t.Fatal("manual 把位点重设到日志头部")
	}
}

func TestRescanStopsAtASegmentBoundaryWhenTheBudgetRunsOut(t *testing.T) {
	backfill := func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = "2026-10-16T00:00:00Z" }
	t.Run("超过 60 秒", func(t *testing.T) {
		e := newEnv(t)
		e.src.onRead = func(source.Range) { e.now = e.now.Add(25 * time.Second) }
		e.run(2000, backfill, nil)
		if len(e.src.requests) != 3 {
			t.Fatalf("每段 25 秒，第三段结束时超过 60 秒: %d 段", len(e.src.requests))
		}
		if from, _, ok := rescanState(t, e); !ok || !from.Equal(time.Date(2026, 10, 16, 3, 0, 0, 0, time.UTC)) {
			t.Fatalf("rescan_from = %v %v", from, ok)
		}
		// 下一轮从 rescan_from 接着读。
		e.src.requests = nil
		e.run(2000, nil, nil)
		if !e.src.requests[0].Start.Equal(time.Date(2026, 10, 16, 3, 0, 0, 0, time.UTC)) {
			t.Fatalf("接着重读的起点 = %s", e.src.requests[0].Start)
		}
	})
	t.Run("过了第 55 秒", func(t *testing.T) {
		e := newEnv(t)
		e.now = time.Date(2026, 10, 17, 1, 10, 50, 0, time.UTC)
		e.pace.allowed = minuteWindow
		e.src.onRead = func(source.Range) { e.now = e.now.Add(3 * time.Second) }
		e.run(2000, backfill, nil)
		if len(e.src.requests) != 2 {
			t.Fatalf("第 56 秒时不再开始下一段: %d 段", len(e.src.requests))
		}
		if from, _, ok := rescanState(t, e); !ok || !from.Equal(time.Date(2026, 10, 16, 2, 0, 0, 0, time.UTC)) {
			t.Fatalf("rescan_from = %v %v", from, ok)
		}
	})
}

// 重读进行中只导出、定稿结束不晚于 rescan_from 的分区：同一个日分区只导出一次，不会定稿成半天数据。
func TestRescanExportsOnlyPartitionsBeforeTheProgress(t *testing.T) {
	e := newEnv(t)
	d0 := time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)
	for d := 0; d < 4; d++ {
		e.src.rows = append(e.src.rows, rows("BTC", d0.AddDate(0, 0, d).Add(time.Hour), 30, float64(d))...)
	}
	e.now = time.Date(2026, 10, 14, 1, 0, 0, 0, time.UTC)
	e.src.onRead = func(source.Range) { e.now = e.now.Add(25 * time.Second) }
	mutate := func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = d0.Format(time.RFC3339) }
	rounds := 0
	for ; rounds < 100; rounds++ {
		out := e.run(2000, mutate, nil)
		if out.Status != "succeeded" {
			t.Fatalf("第 %d 轮: %+v", rounds, out)
		}
		from, _, ok := rescanState(t, e)
		parts, _ := e.store.Partitions(context.Background(), "crypto", "ds_1m")
		for _, p := range parts {
			if ok && p.End.After(from) && (p.FilePath != "" || p.Status != staging.StatusOpen) {
				t.Fatalf("第 %d 轮：重读还没读完的分区 %s 不应导出或定稿: %+v（rescan_from %s）", rounds, p.Key, p, from)
			}
		}
		if ok && (!out.RescanFrom.Equal(from) || out.RescanUntil.IsZero()) {
			t.Fatalf("重读进行中结果应带重读进度: out=%v~%v want from=%v", out.RescanFrom, out.RescanUntil, from)
		}
		if !ok && (!out.RescanFrom.IsZero() || !out.RescanUntil.IsZero()) {
			t.Fatalf("重读完成后进度字段应为空: out=%v~%v", out.RescanFrom, out.RescanUntil)
		}
		if !ok {
			break
		}
	}
	if rounds < 10 {
		t.Fatalf("预算应把重读分到多轮: %d 轮", rounds)
	}
	for key, status := range map[string]string{"2026-10-10": staging.StatusFinal, "2026-10-11": staging.StatusExported, "2026-10-12": staging.StatusExported} {
		p := partitionState(t, e, key)
		if p.ExportCount != 1 || p.Status != status {
			t.Fatalf("%s 应只导出一次: %+v", key, p)
		}
	}
	if p := partitionState(t, e, "2026-10-10"); p.RowCount != 30 {
		t.Fatalf("10-10 定稿时应是整天的行: %+v", p)
	}
}

func TestRescanResumesFromTheProgressAfterAFailure(t *testing.T) {
	e := newEnv(t)
	d0 := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
	e.src.rows = rows("BTC", d0, 60*25, 1) // 到 10-17 01:00
	e.src.failFrom = d0.Add(5 * time.Hour)
	r := e.runner(2000)
	r.ReadAttempts = 1
	out, err := r.Execute(context.Background(), e.assignment(func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = d0.Format(time.RFC3339) }), nil, nil)
	if err != nil || out.Status != "failed" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if from, _, ok := rescanState(t, e); !ok || !from.Equal(e.src.failFrom) {
		t.Fatalf("rescan_from = %v %v", from, ok)
	}
	e.src.failFrom, e.src.requests = time.Time{}, nil
	e.now = e.now.Add(time.Minute)
	out = e.run(2000, nil, nil)
	if out.Status != "succeeded" || !e.src.requests[0].Start.Equal(d0.Add(5*time.Hour)) || out.Progress.RowsRead != 60*20 {
		t.Fatalf("接着重读: start=%s out=%+v", e.src.requests[0].Start, out)
	}
	if _, _, ok := rescanState(t, e); ok {
		t.Fatal("读完后应清空")
	}
	if p, q := report(out, "2026-10-16"), report(out, "2026-10-17"); p.GetRowCount() != 1440 || q.GetRowCount() != 60 {
		t.Fatalf("不漏不重: %v %v", p, q)
	}
}

// 运行开始之后、取头部之前写入、数据时间晚于运行开始的行：重读最后一段不设上界，照样读到。
func TestRowsWrittenBeforeTheHeadWithLaterDataTimesAreArchived(t *testing.T) {
	e := newEnv(t)
	late := e.now.Add(30 * time.Second).Truncate(time.Minute).Add(time.Minute)
	e.src.onHead = func() { e.src.rows = append(e.src.rows, rows("BTC", late, 1, 7)...) }
	out := e.run(2000, func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = "2026-10-17T00:00:00Z" }, nil)
	if out.Status != "succeeded" || out.RowsAdded != 1 || report(out, "2026-10-17").GetMaxDataTime() != late.Format(time.RFC3339) {
		t.Fatalf("out = %+v", out)
	}
}

func TestChangeLogGapRebasesAndReportsWhatCannotBeRecovered(t *testing.T) {
	e := newEnv(t)
	at := time.Date(2026, 10, 17, 0, 1, 0, 0, time.UTC)
	e.src.changeLog = [][]source.ChangeSpan{{span("BTC", at, at)}, {span("BTC", at, at)}}
	firstFollow(t, e)
	e.src.changeLog = append(e.src.changeLog, []source.ChangeSpan{span("BTC", at, at)}, []source.ChangeSpan{span("BTC", at, at)})
	e.src.changeTrimmed = 3 // 位点 2 早于日志保留起点
	e.now = e.now.Add(time.Minute)
	lastSuccess := e.now.Add(-10 * 24 * time.Hour)
	out := e.run(2000, func(a *archivepb.RunAssignment) {
		a.Task.BackfillFrom = "2026-10-16T23:00:00Z"
		a.Task.LastSuccessAt = lastSuccess.UnixMilli()
	}, nil)
	if out.Status != "succeeded" || !strings.Contains(out.Message, "断档") {
		t.Fatalf("out = %+v", out)
	}
	if len(out.Unrecoverable) != 1 || out.Unrecoverable[0].GetStartTime() != lastSuccess.Format(time.RFC3339) ||
		out.Unrecoverable[0].GetEndTime() != e.now.Add(-168*time.Hour).Format(time.RFC3339) {
		t.Fatalf("无法补齐 = %v", out.Unrecoverable)
	}
	if changeCursor(t, e) != 4 || len(e.src.requests) == 0 || !e.src.requests[0].Start.Equal(time.Date(2026, 10, 16, 23, 0, 0, 0, time.UTC)) {
		t.Fatalf("重建基线后从 min(最早分区, 回补起点) 整段重读: cursor=%d requests=%v", changeCursor(t, e), e.src.requests)
	}
	if _, _, ok := rescanState(t, e); ok {
		t.Fatal("预算够时本轮读完")
	}
}

func TestChangesAreReadPerSubjectUnlessTooMany(t *testing.T) {
	e := newEnv(t)
	e.now = time.Date(2026, 11, 20, 1, 0, 0, 0, time.UTC)
	forever := func(a *archivepb.RunAssignment) {
		a.Task.BackfillFrom = "2026-10-19T00:00:00Z"
		a.Task.Retention = "forever"
	}
	e.run(2000, forever, nil)
	e.src.requests = nil
	many := func(at time.Time) []source.ChangeSpan {
		var out []source.ChangeSpan
		for i := 0; i < 150; i++ {
			out = append(out, span(fmt.Sprintf("S%03d", i), at, at))
		}
		return out
	}
	day := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	mixedDay := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	e.src.changeLog = append(e.src.changeLog,
		[]source.ChangeSpan{span("BTC", day, day.AddDate(0, 0, 30).Add(-time.Minute))},                  // 一个标的补 30 天
		many(time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)),                                            // 实时写入：150 个标的同一分钟
		append(many(mixedDay.Add(30*time.Minute)), span("BTC", mixedDay, mixedDay.Add(59*time.Minute))), // 同一分区里混在一起
	)
	e.now = e.now.Add(time.Minute)
	if out := e.run(2000, forever, nil); out.Status != "succeeded" {
		t.Fatalf("out = %+v", out)
	}
	if len(e.src.requests) != 32 {
		t.Fatalf("requests = %d, want 30 + 1 + 1", len(e.src.requests))
	}
	for i, req := range e.src.requests[:30] {
		if strings.Join(req.Subjects, ",") != "BTC" || req.Freq != "1m" || !req.Start.Equal(day.AddDate(0, 0, i)) {
			t.Fatalf("第 %d 个请求应只带 BTC: %+v", i, req)
		}
	}
	realtime, mixed := e.src.requests[30], e.src.requests[31]
	if realtime.Subjects != nil || !realtime.Start.Equal(time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)) || !realtime.End.Equal(realtime.Start.Add(time.Nanosecond)) {
		t.Fatalf("超过 100 个标的不带 selectors: %+v", realtime)
	}
	if mixed.Subjects != nil || !mixed.Start.Equal(mixedDay) || !mixed.End.Equal(mixedDay.Add(59*time.Minute+time.Nanosecond)) {
		t.Fatalf("混在一起时读全部标的的时间并集: %+v", mixed)
	}
}

func TestCursorAdvancesPageByPage(t *testing.T) {
	e := newEnv(t)
	firstFollow(t, e)
	base := changeCursor(t, e)
	for _, minute := range []int{10, 20, 30} {
		at := time.Date(2026, 10, 17, 0, minute, 0, 0, time.UTC)
		e.src.changeLog = append(e.src.changeLog, []source.ChangeSpan{span("BTC", at, at)})
	}
	e.src.failFrom = time.Date(2026, 10, 17, 0, 20, 0, 0, time.UTC) // 第 2 页的读取失败
	e.now = e.now.Add(time.Minute)
	if out := e.run(2000, nil, nil); out.Status != "failed" {
		t.Fatalf("out = %+v", out)
	}
	if got := changeCursor(t, e); got != base+1 {
		t.Fatalf("位点应停在第 1 页之后: %d", got)
	}
	e.src.failFrom, e.src.requests = time.Time{}, nil
	e.now = e.now.Add(time.Minute)
	if out := e.run(2000, nil, nil); out.Status != "succeeded" || !e.src.requests[0].Start.Equal(time.Date(2026, 10, 17, 0, 20, 0, 0, time.UTC)) {
		t.Fatalf("下一轮从第 2 页接着读: %+v %v", out, e.src.requests)
	}
	if got := changeCursor(t, e); got != base+3 {
		t.Fatalf("cursor = %d", got)
	}
}

func TestChangeLogBacklogIsSpreadOverRoundsWithAtLeastOneSegmentPerRound(t *testing.T) {
	e := newEnv(t)
	firstFollow(t, e)
	base := changeCursor(t, e)
	for i := 0; i < 10; i++ {
		at := time.Date(2026, 10, 17, 0, i, 0, 0, time.UTC)
		e.src.changeLog = append(e.src.changeLog, []source.ChangeSpan{span("BTC", at, at)})
	}
	e.src.onRead = func(source.Range) { e.now = e.now.Add(25 * time.Second) }
	e.run(2000, nil, nil)
	if got := changeCursor(t, e); got != base+3 {
		t.Fatalf("每页 25 秒，一轮读 3 页: %d", got)
	}
	// 领到时已过第 55 秒：仍照常读一段（这一页只有一段），之后不再继续。
	e.src.onRead = nil
	e.pace.allowed = minuteWindow
	e.now = time.Date(2026, 10, 17, 1, 20, 56, 0, time.UTC)
	e.run(2000, nil, nil)
	if got := changeCursor(t, e); got != base+4 {
		t.Fatalf("每轮至少读一段: %d", got)
	}
	// 一轮先读日志，剩余预算再整段重读。
	e.pace.allowed = nil
	e.src.changeLog = e.src.changeLog[:base+5]
	rescanFrom := time.Date(2026, 10, 17, 0, 0, 0, 0, time.UTC)
	if err := e.store.SetRebase(context.Background(), "crypto", "ds_1m", "store", base+4, rescanFrom, e.now); err != nil {
		t.Fatal(err)
	}
	e.src.requests = nil
	e.run(2000, nil, nil)
	if len(e.src.requests) < 2 || strings.Join(e.src.requests[0].Subjects, ",") != "BTC" || e.src.requests[1].Subjects != nil || !e.src.requests[1].Start.Equal(rescanFrom) {
		t.Fatalf("先日志后重读: %+v", e.src.requests)
	}
	if got := changeCursor(t, e); got != base+5 {
		t.Fatalf("cursor = %d", got)
	}
}

// longPage 准备一页很大的变更日志：150 个标的（超过 selector 上限，读全部标的）在 10-16 改写了 00:00～05:59，
// 切成 6 段（每段 1 小时）；只有 S000 有行（每段 60 行，一次读完）。每读一段时钟走 25 秒，一轮读 3 段就用完预算。
// 返回这一页之前的位点。
func longPage(t *testing.T, e *env) uint64 {
	t.Helper()
	d0 := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
	if out := e.run(2000, func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = d0.Format(time.RFC3339) }, nil); out.Status != "succeeded" {
		t.Fatalf("首次运行: %+v", out)
	}
	base := changeCursor(t, e)
	var spans []source.ChangeSpan
	for i := 0; i < 150; i++ {
		spans = append(spans, span(fmt.Sprintf("S%03d", i), d0, d0.Add(6*time.Hour-time.Minute)))
	}
	e.src.changeLog = append(e.src.changeLog, spans)
	e.src.rows = rows("S000", d0, 360, 1)
	e.src.requests = nil
	e.src.onRead = func(source.Range) { e.now = e.now.Add(25 * time.Second) }
	e.now = e.now.Add(time.Minute)
	return base
}

func requestStarts(reqs []source.Range) []string {
	var out []string
	for _, req := range reqs {
		out = append(out, req.Start.Format("15:04"))
	}
	return out
}

// 一页日志很大时不再整页读完才结束：每轮读到预算用完就停在段的边界、交还读 Storage 的名额，下一轮从下一段接着读，
// 不再取这一页、不重读已读的段；整页读完才推进位点。读了一半的分区在两轮之间不导出，读完才导出一次。
func TestLongChangePageIsSpreadOverRoundsAndResumedFromTheNextSegment(t *testing.T) {
	e := newEnv(t)
	base := longPage(t, e)
	calls := e.src.changeCalls
	out := e.run(2000, nil, nil)
	if out.Status != "succeeded" || strings.Join(requestStarts(e.src.requests), ",") != "00:00,01:00,02:00" || e.src.requests[0].Subjects != nil {
		t.Fatalf("第一轮读 3 段（预算 + 一段之内结束）: %v out=%+v", requestStarts(e.src.requests), out)
	}
	if changeCursor(t, e) != base || e.src.changeCalls != calls+1 || !strings.Contains(out.Message, "还剩 3 段") {
		t.Fatalf("整页读完之前位点不动: cursor=%d changeCalls %d→%d msg=%q", changeCursor(t, e), calls, e.src.changeCalls, out.Message)
	}
	if p := partitionState(t, e, "2026-10-16"); p.FilePath != "" || p.ExportCount != 0 {
		t.Fatalf("读了一半的分区不导出: %+v", p)
	}
	e.src.requests = nil
	e.now = e.now.Add(time.Minute)
	out = e.run(2000, nil, nil)
	if out.Status != "succeeded" || strings.Join(requestStarts(e.src.requests), ",") != "03:00,04:00,05:00" || e.src.changeCalls != calls+1 {
		t.Fatalf("第二轮从下一段接着读、不再取这一页: %v changeCalls=%d out=%+v", requestStarts(e.src.requests), e.src.changeCalls, out)
	}
	if changeCursor(t, e) != base+1 || strings.Contains(out.Message, "还剩") {
		t.Fatalf("整页读完推进位点: cursor=%d msg=%q", changeCursor(t, e), out.Message)
	}
	if p := report(out, "2026-10-16"); p.GetRowCount() != 360 || p.GetExportCount() != 1 {
		t.Fatalf("读完后导出一次，不漏不重: %v", p)
	}
}

// 读到一半失败：已读的段不重读，下一轮从失败的那段接着读；worker 重启（内存里的进度没了）就从位点重读整页，结果一样。
func TestHalfReadPageResumesAfterAFailureAndIsReadAgainAfterARestart(t *testing.T) {
	e := newEnv(t)
	base := longPage(t, e)
	e.src.failFrom = time.Date(2026, 10, 16, 1, 0, 0, 0, time.UTC)
	if out := e.run(2000, nil, nil); out.Status != "failed" || changeCursor(t, e) != base {
		t.Fatalf("第二段失败，位点不动: %+v", out)
	}
	e.src.failFrom, e.src.requests = time.Time{}, nil
	calls := e.src.changeCalls
	e.now = e.now.Add(time.Minute)
	if out := e.run(2000, nil, nil); out.Status != "succeeded" || strings.Join(requestStarts(e.src.requests), ",") != "01:00,02:00,03:00" || e.src.changeCalls != calls {
		t.Fatalf("从失败的那段接着读: %v changeCalls %d→%d", requestStarts(e.src.requests), calls, e.src.changeCalls)
	}
	e.r = nil // worker 重启
	e.src.requests = nil
	e.now = e.now.Add(time.Minute)
	if out := e.run(2000, nil, nil); out.Status != "succeeded" || requestStarts(e.src.requests)[0] != "00:00" || e.src.changeCalls != calls+1 {
		t.Fatalf("重启后从位点重读整页: %v", requestStarts(e.src.requests))
	}
	var out *Outcome
	for i := 0; i < 5 && changeCursor(t, e) == base; i++ {
		e.now = e.now.Add(time.Minute)
		out = e.run(2000, nil, nil)
	}
	if changeCursor(t, e) != base+1 || report(out, "2026-10-16").GetRowCount() != 360 {
		t.Fatalf("重读整页不重不漏: cursor=%d %v", changeCursor(t, e), report(out, "2026-10-16"))
	}
}

// 带 selector 的范围按“标的数 × K 线根数 ≤ selectorSegmentRows”切段：标的多时一个 1m 日分区切成多段、每段不超过上限，
// 段首尾相接覆盖整个范围、不跨分区；单标的补一整天仍是一段；读全部标的的仍按小时切。
func TestSelectorReadsAreCutByRowsAndStayInThePartition(t *testing.T) {
	s := &runState{unit: "day", loc: time.UTC, span: time.Minute}
	day := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
	subjects := func(n int) []string {
		var out []string
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("S%03d", i))
		}
		return out
	}
	whole := changeRead{Key: "2026-10-16", Start: day, End: day.AddDate(0, 0, 1)}
	for _, tc := range []struct {
		subjects, want int
	}{{1, 1}, {20, 1}, {21, 2}, {100, 5}} {
		read := whole
		read.Subjects = subjects(tc.subjects)
		segs := s.changeSegments([]changeRead{read})
		if len(segs) != tc.want {
			t.Fatalf("%d 个标的: %d 段，want %d", tc.subjects, len(segs), tc.want)
		}
		for i, seg := range segs {
			if rowsIn := int(seg.End.Sub(seg.Start)/time.Minute) * len(seg.Subjects); rowsIn > selectorSegmentRows || seg.Key != read.Key || len(seg.Subjects) != tc.subjects {
				t.Fatalf("%d 个标的第 %d 段 %v～%v 约 %d 行，超过上限或换了分区、标的", tc.subjects, i, seg.Start, seg.End, rowsIn)
			}
			if (i == 0 && !seg.Start.Equal(whole.Start)) || (i > 0 && !seg.Start.Equal(segs[i-1].End)) {
				t.Fatalf("%d 个标的第 %d 段没有接上: %v", tc.subjects, i, segs)
			}
		}
		if !segs[len(segs)-1].End.Equal(whole.End) {
			t.Fatalf("%d 个标的的段应覆盖到分区结束: %v", tc.subjects, segs)
		}
	}
	if segs := s.changeSegments([]changeRead{whole}); len(segs) != 24 {
		t.Fatalf("读全部标的按小时切: %d 段", len(segs))
	}
	month := &runState{unit: "month", loc: time.UTC, span: 30 * 24 * time.Hour}
	if segs := month.changeSegments([]changeRead{{Key: "2026-10", Start: day, End: day.AddDate(0, 1, 0), Subjects: []string{"BTC"}}}); len(segs) != 1 {
		t.Fatalf("长周期单标的一段: %v", segs)
	}
}

// 100 个标的各改写了一整天：按段读、段之间看预算，分到多轮读完，行不重不漏。
func TestManySubjectsRewrittenForADayAreReadInSegments(t *testing.T) {
	e := newEnv(t)
	d0 := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
	e.run(2000, func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = d0.Format(time.RFC3339) }, nil)
	var spans []source.ChangeSpan
	for i := 0; i < 100; i++ {
		spans = append(spans, span(fmt.Sprintf("S%03d", i), d0, d0.Add(24*time.Hour-time.Minute)))
	}
	e.src.changeLog = append(e.src.changeLog, spans)
	e.src.rows = append(rows("S000", d0, 1440, 1), rows("S099", d0, 1440, 2)...)
	e.src.requests = nil
	e.src.onRead = func(source.Range) { e.now = e.now.Add(25 * time.Second) }
	var last *archivepb.ArchivePartition
	for i := 0; i < 5 && len(e.src.requests) < 5; i++ {
		e.now = e.now.Add(time.Minute)
		if got := report(e.run(2000, nil, nil), "2026-10-16"); got != nil {
			last = got
		}
	}
	if len(e.src.requests) != 5 {
		t.Fatalf("100 个标的的一天应读 5 段: %v", requestStarts(e.src.requests))
	}
	for _, req := range e.src.requests {
		if len(req.Subjects) != 100 {
			t.Fatalf("每段带全部 100 个 selector: %+v", req)
		}
	}
	if last.GetRowCount() != 2880 || last.GetExportCount() != 1 {
		t.Fatalf("不重不漏，读完导出一次: %v", last)
	}
}

// manual 重建基线时，读了一半的页作废：位点回到日志头部，剩下的改动由整段重读覆盖。
func TestManualDropsTheHalfReadPage(t *testing.T) {
	e := newEnv(t)
	longPage(t, e)
	e.run(2000, nil, nil)
	if len(e.r.pending) != 1 {
		t.Fatalf("应记下读了一半的页: %v", e.r.pending)
	}
	e.now = e.now.Add(time.Minute)
	out := e.run(2000, func(a *archivepb.RunAssignment) { a.Kind = "manual" }, nil)
	if out.Status != "succeeded" || len(e.r.pending) != 0 || changeCursor(t, e) != uint64(len(e.src.changeLog)) || strings.Contains(out.Message, "还剩") {
		t.Fatalf("manual 后不再接着读那一页: pending=%v cursor=%d out=%+v", e.r.pending, changeCursor(t, e), out)
	}
	last := report(out, "2026-10-16")
	for i := 0; i < 20; i++ {
		if _, _, ok := rescanState(t, e); !ok {
			break
		}
		e.now = e.now.Add(time.Minute)
		out = e.run(2000, nil, nil)
		if got := report(out, "2026-10-16"); got != nil {
			last = got
		}
	}
	if _, _, ok := rescanState(t, e); ok || last.GetExportCount() == 0 || last.GetRowCount() != 360 {
		t.Fatalf("整段重读读完后导出整天的行，不漏不重: %v", last)
	}
}

// 先建任务（数据集还是空的）→ 实时行建出今天的分区 → 再写入更早的数据（补采、补算、导入 Storage）：
// 下界取 min(最早分区, 回补起点)，更早的数据跟随后照样进归档。
func TestHistoryWrittenAfterTheTaskIsCreatedIsArchived(t *testing.T) {
	e := newEnv(t)
	backfill := func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = "2026-10-11T02:00:00Z" }
	if out := e.run(2000, backfill, nil); out.Status != "succeeded" || out.RowsAdded != 0 {
		t.Fatalf("首次运行（空数据集）: %+v", out)
	}
	live := time.Date(2026, 10, 17, 1, 5, 0, 0, time.UTC)
	e.src.rows = rows("BTC", live, 1, 1)
	e.src.changeLog = append(e.src.changeLog, []source.ChangeSpan{span("BTC", live, live)})
	e.now = e.now.Add(time.Minute)
	if out := e.run(2000, backfill, nil); out.Status != "succeeded" || out.RowsAdded != 1 {
		t.Fatalf("实时行: %+v", out)
	}
	history := time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)
	e.src.rows = append(e.src.rows, rows("BTC", history, 60, 5)...)
	e.src.changeLog = append(e.src.changeLog, []source.ChangeSpan{span("BTC", history, history.Add(59*time.Minute))})
	e.src.requests = nil
	e.now = e.now.Add(time.Minute)
	out := e.run(2000, backfill, nil)
	if out.Status != "succeeded" || out.RowsAdded != 60 || len(e.src.requests) != 1 || !e.src.requests[0].Start.Equal(history) {
		t.Fatalf("更早的数据应读进来: %+v %+v", out, e.src.requests)
	}
	if got := report(out, "2026-10-13"); got == nil || got.GetRowCount() != 60 {
		t.Fatalf("10-13 分区应导出 60 行: %+v", got)
	}
}

func TestChangesBeforeTheBackfillOrTheRetentionAreNotRead(t *testing.T) {
	t.Run("早于回补起点与最早分区", func(t *testing.T) {
		e := newEnv(t)
		firstFollow(t, e) // 回补起点 10-16 23:00，只有 10-17 一个分区
		backfill := func(a *archivepb.RunAssignment) { a.Task.BackfillFrom = "2026-10-16T23:00:00Z" }
		e.src.rows = append(e.src.rows, rows("BTC", time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC), 1, 9)...)
		e.src.changeLog = append(e.src.changeLog,
			[]source.ChangeSpan{span("BTC", time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC), time.Date(2026, 10, 17, 0, 10, 0, 0, time.UTC))})
		e.now = e.now.Add(time.Minute)
		e.run(2000, backfill, nil)
		if len(e.src.requests) == 0 || !e.src.requests[0].Start.Equal(time.Date(2026, 10, 16, 23, 0, 0, 0, time.UTC)) {
			t.Fatalf("只读回补起点之后的部分: %+v", e.src.requests)
		}
		if _, ok, _ := e.store.Partition(context.Background(), "crypto", "ds_1m", "2026-10-16"); ok {
			t.Fatal("不能新建只含早于回补起点改动的分区")
		}
	})
	t.Run("早于保留期", func(t *testing.T) {
		e := newEnv(t)
		old := &archivepb.ArchivePartition{PartitionKey: "2026-10-05", RangeStart: "2026-10-05T00:00:00Z", RangeEnd: "2026-10-06T00:00:00Z", Status: "final",
			FilePath: "crypto/collect/kline-1m/2026/20261005.csv", FileSha256: "x", ExportedAt: rfcMillis("2026-10-06T00:20:00Z"), RowCount: 1, SubjectCount: 1}
		registered := func(a *archivepb.RunAssignment) { a.Task.RegisteredPartitions = []*archivepb.ArchivePartition{old} }
		e.run(2000, func(a *archivepb.RunAssignment) { registered(a); a.Task.BackfillFrom = "2026-10-05T00:00:00Z" }, nil)
		retention := e.now.Add(-168 * time.Hour)
		if !e.src.requests[0].Start.Equal(retention) {
			t.Fatalf("首次重读从保留期起点读: %s", e.src.requests[0].Start)
		}
		e.src.requests = nil
		e.src.changeLog = append(e.src.changeLog, []source.ChangeSpan{span("BTC", time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 8, 1, 0, 0, 0, time.UTC))})
		e.now = e.now.Add(time.Minute)
		e.run(2000, registered, nil)
		if len(e.src.requests) != 0 {
			t.Fatalf("保留期之前的改动不读: %+v", e.src.requests)
		}
	})
}

func TestManualRebuildsTheBaselineEvenWithAValidCursor(t *testing.T) {
	e := newEnv(t)
	firstFollow(t, e)
	heads := e.src.headCalls
	e.src.changeLog = append(e.src.changeLog, []source.ChangeSpan{span("BTC", e.now, e.now)})
	e.now = e.now.Add(time.Minute)
	out := e.run(2000, func(a *archivepb.RunAssignment) {
		a.Kind = "manual"
		a.Task.BackfillFrom = "2026-10-16T23:00:00Z"
		a.Task.LastSuccessAt = rfcMillis("2026-09-01T00:00:00Z")
	}, nil)
	if out.Status != "succeeded" || e.src.headCalls != heads+1 || out.RowsAdded != 0 || out.Progress.RowsRead != 60 || len(out.Unrecoverable) != 0 {
		t.Fatalf("out = %+v", out)
	}
	if !e.src.requests[0].Start.Equal(time.Date(2026, 10, 16, 23, 0, 0, 0, time.UTC)) || changeCursor(t, e) != uint64(len(e.src.changeLog)) {
		t.Fatalf("从 min(最早分区, 回补起点) 整段重读、位点取头部: %+v", e.src.requests[0])
	}
	if _, _, ok := rescanState(t, e); ok {
		t.Fatal("预算够时本轮读完")
	}
}
