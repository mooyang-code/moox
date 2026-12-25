package klinecheck

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/stretchr/testify/require"
)

type fakeFunctions struct{}

func (fakeFunctions) BackfillRegion(string) (string, bool) { return "ap-nanjing", true }

func (fakeFunctions) BackfillRegions(string) []string { return nil }

func (fakeFunctions) EnsureBackfillFunctionIn(context.Context, marketfetch.PlanMarket, string) (string, error) {
	return "moox-crypto-binance-spot-nanjing-backfill", nil
}

// healingInvoker 记录调用，并在成功时把请求覆盖的缺失 K 线补上。
type healingInvoker struct {
	mu     sync.Mutex
	rows   *fakeRows
	events []map[string]any
	err    error
	fail   bool
	// noWrite 让函数“成功”却不写入任何行，模拟行情源本身没有这根 K 线。
	noWrite bool
	// sourceEmpty 让函数按真实路径失败：行情源返回空结果（no closed bar），不写入任何行。
	sourceEmpty bool
	// healOne 让函数每次只补上请求范围里最早缺的一根，模拟每次缺的都不一样的暂时缺失。
	healOne bool
	// disconnect 让函数按真实结构报失败：唯一条目的结果是 network_error（行情源断连）。
	disconnect bool
}

func (h *healingInvoker) Invoke(_ context.Context, _, _ string, event map[string]any) (marketfetch.InvocationResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, event)
	if h.err != nil {
		return marketfetch.InvocationResult{}, h.err
	}
	if h.disconnect {
		return marketfetch.InvocationResult{Result: map[string]any{"success": false, "data": map[string]any{"items": []any{map[string]any{"outcome": "network_error", "error_type": "network_error"}}}}}, nil
	}
	if h.fail {
		return marketfetch.InvocationResult{Result: map[string]any{"success": false, "message": "provider error"}}, nil
	}
	if h.sourceEmpty {
		return marketfetch.InvocationResult{Result: map[string]any{"success": false, "data": map[string]any{"items": []any{map[string]any{"outcome": "provider_error", "error_type": "no_closed_bar"}}}}}, nil
	}
	if h.noWrite {
		return marketfetch.InvocationResult{Result: map[string]any{"success": true}}, nil
	}
	data := event["data"].(map[string]any)
	item := data["items"].([]any)[0].(map[string]any)
	from, _ := time.Parse(time.RFC3339, item["start_time"].(string))
	to, _ := time.Parse(time.RFC3339, item["end_time"].(string))
	subject := item["subject_id"].(string)
	h.rows.mu.Lock()
	for t := from; t.Before(to); t = t.Add(time.Minute) {
		if h.healOne && !h.rows.missing[subject][t.Unix()] {
			continue
		}
		delete(h.rows.missing[subject], t.Unix())
		if h.healOne {
			break
		}
	}
	h.rows.mu.Unlock()
	return marketfetch.InvocationResult{Result: map[string]any{"success": true}}, nil
}

func newBackfillFixture(t *testing.T) (*Backfiller, *healingInvoker, *fakeRows, time.Time) {
	t.Helper()
	return newBackfillFixtureWithIngest(t, "")
}

func newBackfillFixtureWithIngest(t *testing.T, ingest string) (*Backfiller, *healingInvoker, *fakeRows, time.Time) {
	t.Helper()
	return newBackfillFixtureAged(t, ingest, 48*time.Hour)
}

// newBackfillFixtureAged 的 age 是计划生效点早于“现在”的时长（历史补齐只认最近 24 小时内出现的数据集）。
func newBackfillFixtureAged(t *testing.T, ingest string, age time.Duration) (*Backfiller, *healingInvoker, *fakeRows, time.Time) {
	t.Helper()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	// 分块名额的有效期由存储层按真实时钟判断，夹具的“当前时间”不能早于真实时间，否则运行中的名额立即过期。
	// 取下一个 5 分钟槽内、已过 2 分 30 秒偏移的时刻，计划生效点在它之前 48 小时。
	const slot = 5 * time.Minute
	now := time.Now().UTC().Add(slot).Truncate(slot).Add(3 * time.Minute)
	base := now.Add(-age - 3*time.Minute)
	options := fetchplan.PlanOptions{SpaceID: "crypto", Markets: map[string][]string{"spot": {"ap-nanjing"}}, DefaultLatenessS: 15, Fetch: marketfetch.PlanFetch{Concurrency: 5}}
	desired, err := fetchplan.BuildDesiredState(options, []fetchplan.TaskGroup{{
		Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds", Frequency: "1m",
		Subjects: []string{"BTC-USDT", "ETH-USDT"}, Ingest: ingest,
	}}, nil)
	require.NoError(t, err)
	content, _, _, err := fetchplan.BuildPlanContent(nil, nil, desired, fetchplan.PlanTiming{Now: base})
	require.NoError(t, err)
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	record, err := db.FetchPlans().Create(context.Background(), "crypto", string(raw), "{}")
	require.NoError(t, err)
	require.NoError(t, db.FetchPlans().Update(context.Background(), record.ID, store.FetchPlanApplied, "{}", "", appliedTimeline("crypto", string(raw))...))

	rows := &fakeRows{missing: map[string]map[int64]bool{"BTC-USDT": {}, "ETH-USDT": {}}}
	for _, minute := range []int{3, 4, 5} {
		rows.missing["BTC-USDT"][base.Add(time.Duration(minute)*time.Minute).Unix()] = true
	}
	rows.missing["ETH-USDT"][base.Add(10*time.Minute).Unix()] = true
	checker := &Checker{Timeline: db.SeriesTimeline(), Rows: rows, Absences: db.Backfill()}
	invoker := &healingInvoker{rows: rows}
	backfiller := &Backfiller{
		Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{}, Invoker: invoker, BaseCtx: context.Background(), Now: func() time.Time { return now },
		Functions: func(string) FunctionProvider { return fakeFunctions{} },
	}
	// 检查与存储层都读补采的时钟（方法值，每次调用现取 Backfiller.Now）：存储层按分块的改动时间判断复查间隔，
	// 两套时钟会让“退回后要等一个间隔”测不准；passRecheckDelay 换掉 Backfiller.Now 之后这两处立刻跟上。
	checker.Now = backfiller.now
	// 存储层的时钟另加一个每次 +1 毫秒的步进，让连续两次写入的改动时间不同：相同的话分块的改动时间触发器
	// （`WHEN NEW.c_mtime = OLD.c_mtime`）会把它改写成真实时钟，复查间隔就测不准。补采与检查自己的时钟保持不动，
	// 否则 alignUp 这类对齐会因为几毫秒的差整段跳一个周期。
	var storeTicks atomic.Int64
	db.Backfill().Now = func() time.Time {
		return backfiller.now().Add(time.Duration(storeTicks.Add(1)) * time.Millisecond)
	}
	return backfiller, invoker, rows, base
}

func TestBackfillRunsChunksAndVerifiesGaps(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	jobID, chunks, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.Equal(t, 2, chunks)

	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	require.Equal(t, 2, status.Counts[store.BackfillSucceeded])

	require.Len(t, invoker.events, 2)
	for _, event := range invoker.events {
		data := event["data"].(map[string]any)
		require.Equal(t, "backfill", data["batch_kind"])
		require.NotContains(t, data, "require_period_commit")
		item := data["items"].([]any)[0].(map[string]any)
		require.Contains(t, []any{"BTC-USDT", "ETH-USDT"}, item["subject_id"])
		require.NotContains(t, item, "symbol")
	}
	// 已补齐：再提交不会产生作业。
	again, count, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.Empty(t, again)
	require.Zero(t, count)
}

func TestBackfillForceSplitsLongRangesAndRespectsInFlightLimit(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	backfiller.MaxInFlight = 2
	ctx := context.Background()
	jobID, chunks, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "BTC-USDT", From: base, To: base.Add(2500 * time.Minute), Force: true}, "manual")
	require.NoError(t, err)
	require.Equal(t, 3, chunks, "1000 + 1000 + 500 bars")

	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.Len(t, invoker.events, 2, "at most two chunks are claimed per tick")
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	status, _ := backfiller.Status(ctx, jobID)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
}

// 推送采集上报缺失的一期：只补这个数据集这一期，作业记为自动补采；这一期没有缺口时不建作业。
func TestSubmitPeriodGapCoversOnlyThatPeriod(t *testing.T) {
	// 计划生效点在“现在”之前 5 分钟：缺口所在的期都在最近 10 分钟内。
	backfiller, _, _, base := newBackfillFixtureAged(t, "", 5*time.Minute)
	ctx := context.Background()
	period := base.Add(4 * time.Minute)
	jobID, chunks, err := backfiller.SubmitPeriodGap(ctx, "crypto", "ds", "1m", period)
	require.NoError(t, err)
	require.NotEmpty(t, jobID)
	require.Equal(t, 1, chunks)
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSourceAuto, status.Job.Source)
	require.Equal(t, "ds", status.Job.DatasetID)
	require.True(t, status.Job.From.Equal(period))
	require.True(t, status.Job.To.Equal(period.Add(time.Minute)))

	// 这个数据集已有未结束的自动作业：不再建（与自动扫描同一互斥）。
	again, count, err := backfiller.SubmitPeriodGap(ctx, "crypto", "ds", "1m", base.Add(3*time.Minute))
	require.NoError(t, err)
	require.Empty(t, again)
	require.Zero(t, count)
}

// 没有缺口、或期结束已超过 10 分钟（积压的补报）时不建作业，后者留给自动扫描。
func TestSubmitPeriodGapSkipsNoGapAndStalePeriods(t *testing.T) {
	backfiller, _, _, base := newBackfillFixtureAged(t, "", 5*time.Minute)
	ctx := context.Background()
	none, count, err := backfiller.SubmitPeriodGap(ctx, "crypto", "ds", "1m", base.Add(6*time.Minute))
	require.NoError(t, err)
	require.Empty(t, none, "这一期两个标的都在")
	require.Zero(t, count)

	old, _, _, oldBase := newBackfillFixture(t)
	stale, count, err := old.SubmitPeriodGap(ctx, "crypto", "ds", "1m", oldBase.Add(4*time.Minute))
	require.NoError(t, err)
	require.Empty(t, stale, "期结束已远超 10 分钟")
	require.Zero(t, count)
}

// 普通补采可以补早于时间线起点（最早的计划生效点）的缺口（数据来自旧的采集方式或历史导入），分块完成后读回确认。
func TestBackfillFillsAGapBeforeTheTimeline(t *testing.T) {
	backfiller, invoker, rows, base := newBackfillFixture(t)
	ctx := context.Background()
	gapAt := base.Add(-30 * time.Minute)
	rows.mu.Lock()
	rows.missing["BTC-USDT"][gapAt.Unix()] = true
	rows.mu.Unlock()

	jobID, chunks, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "BTC-USDT", From: gapAt.Add(-time.Minute), To: gapAt.Add(time.Minute)}, "manual")
	require.NoError(t, err)
	require.NotEmpty(t, jobID)
	require.Equal(t, 1, chunks)

	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	require.Len(t, invoker.events, 1)
	rows.mu.Lock()
	defer rows.mu.Unlock()
	require.False(t, rows.missing["BTC-USDT"][gapAt.Unix()], "函数写入后复查已读到这根 K 线")
}

// 早于时间线起点的强制重拉分块完成后同样读回确认：函数“成功”却没有写入时不会被当成已补齐，
// 先退回重跑，两次缺的一样才确认为行情源没有，写入根数为 0。
func TestBackfillBeforeTheFirstPlanIsVerifiedByReadingBack(t *testing.T) {
	backfiller, invoker, rows, base := newBackfillFixture(t)
	ctx := context.Background()
	gapAt := base.Add(-30 * time.Minute)
	rows.mu.Lock()
	for minute := 0; minute < 3; minute++ {
		rows.missing["BTC-USDT"][gapAt.Add(time.Duration(minute)*time.Minute).Unix()] = true
	}
	rows.mu.Unlock()
	invoker.noWrite = true

	jobID, chunks, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "BTC-USDT", From: gapAt, To: gapAt.Add(3 * time.Minute), Force: true}, "manual")
	require.NoError(t, err)
	require.Equal(t, 1, chunks)
	step(t, backfiller, 1)
	_, stored, err := backfiller.Store.GetJob(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillQueued, stored[0].Status)
	require.Contains(t, stored[0].LastError, "3 bars are still missing")

	step(t, backfiller, 2)
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	_, stored, _ = backfiller.Store.GetJob(ctx, jobID)
	require.Zero(t, stored[0].Rows)
	require.Equal(t, "3 bars are absent at the source", stored[0].LastError)
}

func TestBackfillUnknownOutcomeKeepsSlotAndFailureIsReported(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	invoker.err = context.DeadlineExceeded
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	status, _ := backfiller.Status(ctx, jobID)
	require.Equal(t, 2, status.Counts[store.BackfillRunning], "an unknown outcome is not a failure")
	require.Empty(t, status.Failed)

	invoker.err, invoker.fail = nil, true
	// 名额未到最迟结束时间不会被重新认领。
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.Len(t, invoker.events, 2)
}

func TestBackfillFailureMarksJobFailed(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	invoker.fail = true
	ctx := context.Background()
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	status, _ := backfiller.Status(ctx, jobID)
	require.Equal(t, store.BackfillFailed, status.Job.Status)
	require.Len(t, status.Failed, 2)
	require.Contains(t, status.Failed[0].LastError, "provider error")
}

func TestBackfillCancelStopsPendingChunks(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.NoError(t, backfiller.Cancel(ctx, jobID))
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.Empty(t, invoker.events)
	status, _ := backfiller.Status(ctx, jobID)
	require.Equal(t, store.BackfillCancelled, status.Job.Status)
}

func TestAutoScanAdvancesWatermarkOnlyAfterTheJobSucceeds(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	require.NoError(t, backfiller.AutoScan(ctx, "crypto"))
	jobs, err := backfiller.Store.ActiveJobs(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "auto", jobs[0].Source)
	mark, err := backfiller.Store.Watermark(ctx, "crypto", "ds", "1m")
	require.NoError(t, err)
	require.True(t, mark.IsZero(), "the watermark must not move while the job is unfinished")

	// 失败的作业不推进水位：下一次扫描仍会覆盖同一窗口。
	invoker.fail = true
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	mark, _ = backfiller.Store.Watermark(ctx, "crypto", "ds", "1m")
	require.True(t, mark.IsZero(), "a failed job leaves the gap to be scanned again")

	// 成功后才推进。
	backfiller.lastScan = nil
	invoker.fail = false
	require.NoError(t, backfiller.AutoScan(ctx, "crypto"))
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	mark, _ = backfiller.Store.Watermark(ctx, "crypto", "ds", "1m")
	require.True(t, mark.After(base))

	// 扫描间隔内不重复扫描，也不叠加在未结束的自动作业上。
	before, _ := backfiller.Store.ActiveJobs(ctx, "crypto")
	require.NoError(t, backfiller.AutoScan(ctx, "crypto"))
	after, _ := backfiller.Store.ActiveJobs(ctx, "crypto")
	require.Equal(t, len(before), len(after))
}

// 自动扫描建出作业之后立刻唤醒补采循环：不唤醒的话要等补采循环下一次 1 分钟的对账才认领，
// 每个缺口白等最多 1 分钟。窗口里没有缺口、没建作业时不唤醒。
func TestAutoScanWakesTheBackfillLoopOnlyWhenItCreatesAJob(t *testing.T) {
	backfiller, _, rows, _ := newBackfillFixture(t)
	ctx := context.Background()
	woke := 0
	backfiller.Wake = func() { woke++ }

	require.NoError(t, backfiller.AutoScan(ctx, "crypto"))
	jobs, err := backfiller.Store.ActiveJobs(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, 1, woke, "建出作业就唤醒一次补采循环")

	// 窗口里没有缺口：推进水位、不建作业、也不唤醒。
	rows.mu.Lock()
	rows.missing = map[string]map[int64]bool{"BTC-USDT": {}, "ETH-USDT": {}}
	rows.mu.Unlock()
	require.NoError(t, backfiller.Cancel(ctx, jobs[0].JobID))
	require.NoError(t, backfiller.Tick(ctx, "crypto")) // 结算掉取消的作业，否则同一数据集的扫描被它挡住
	backfiller.lastScan = nil
	require.NoError(t, backfiller.AutoScan(ctx, "crypto"))
	active, err := backfiller.Store.ActiveJobs(ctx, "crypto")
	require.NoError(t, err)
	require.Empty(t, active)
	// 空窗口会推进水位：这一条同时证明扫描真跑过，不是被互斥或扫描间隔跳过了。
	mark, err := backfiller.Store.Watermark(ctx, "crypto", "ds", "1m")
	require.NoError(t, err)
	require.False(t, mark.IsZero(), "没缺口的窗口扫完推进水位")
	require.Equal(t, 1, woke, "没缺口不建作业，也不唤醒")
}

func TestAutoScanCatchUpAdvancesOneWindowAtATime(t *testing.T) {
	backfiller, _, _, base := newBackfillFixture(t)
	ctx := context.Background()
	// 夹具里计划从 base 起、当前时间是 base+48h：落后远超一个窗口时，一次扫描只覆盖 autoScanWindow，
	// 不会一次读出几十小时的行占满链路。
	require.NoError(t, backfiller.AutoScan(ctx, "crypto"))
	jobs, err := backfiller.Store.ActiveJobs(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.True(t, jobs[0].From.Equal(base))
	require.Equal(t, autoScanWindow, jobs[0].To.Sub(jobs[0].From))
	require.True(t, jobs[0].AdvanceWatermark)
	require.Equal(t, "ds", jobs[0].DatasetID)
	require.Equal(t, "1m", jobs[0].Frequency)
}

// 改小过允许迟到时，扫描终点按与 [from, 现在) 相交的各段里最大的允许迟到扣：旧段里还没过它自己允许迟到的根不进窗口；
// 水位越过旧段之后就只按新段扣。
func TestScanLatenessTakesTheLargestSegmentStillAhead(t *testing.T) {
	segments := []Segment{{From: 0, To: 1000, LatenessS: 300}, {From: 1000, LatenessS: 30}}
	require.Equal(t, 300*time.Second, scanLateness(segments, time.Unix(900, 0)))
	require.Equal(t, 30*time.Second, scanLateness(segments, time.Unix(1000, 0)))
}

func TestCheckRejectsOversizedRanges(t *testing.T) {
	backfiller, _, _, base := newBackfillFixture(t)
	_, err := backfiller.Check(context.Background(), Request{SpaceID: "crypto", From: base, To: base.AddDate(20, 0, 0)})
	require.ErrorContains(t, err, "narrow")
}

// step 推进一次调度（认领并执行一轮分块、结算上一轮已结束的作业）并等待分块执行完。
func step(t *testing.T, backfiller *Backfiller, times int) {
	t.Helper()
	for range times {
		require.NoError(t, backfiller.Tick(context.Background(), "crypto"))
		backfiller.Wait()
	}
}

// passRecheckDelay 把补采的当前时间推过一个复查间隔：自动与手工补缺口的分块复查仍缺、退回之后，
// 隔 missingRecheckDelay 以上才再认领。夹具里检查与存储层跟着同一个时钟走（见 newBackfillFixtureAged），
// 所以推进之后退回时间也按这个时钟比较。
func passRecheckDelay(backfiller *Backfiller) {
	later := backfiller.now().Add(missingRecheckDelay + time.Minute)
	backfiller.Now = func() time.Time { return later }
}

func TestBackfillTreatsASingleBarMissingAtTheSourceAsDoneAndDoesNotResubmitIt(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	invoker.noWrite = true
	// 单根缺口（ETH 第 10 分钟）：函数成功而仍然缺失，可能是上游晚出数；第一次只记下缺的区间退回重跑，不写缺失记录。
	request := JobRequest{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}
	jobID, _, err := backfiller.Submit(ctx, request, "manual")
	require.NoError(t, err)
	step(t, backfiller, 1)
	first, err := backfiller.Check(ctx, Request{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)})
	require.NoError(t, err)
	require.Equal(t, 1, first.Missing, "第一次复查仍缺时只退回重跑")
	require.Zero(t, first.Absent)
	// 隔了复查间隔、连续两次缺的一样，才说明行情源没有这根 K 线。
	passRecheckDelay(backfiller)
	step(t, backfiller, 2)
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)

	// 已确认的缺失写进库里：检查扣除它们，手动与自动补采都不再提交。
	result, err := backfiller.Check(ctx, Request{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)})
	require.NoError(t, err)
	require.Zero(t, result.Missing)
	require.Equal(t, 1, result.Absent)
	for _, source := range []string{"manual", "auto"} {
		again, _, err := backfiller.Submit(ctx, request, source)
		require.NoError(t, err)
		require.Empty(t, again, source)
	}
	// 整段重拉不扣除。
	forced, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base.Add(10 * time.Minute), To: base.Add(11 * time.Minute), Force: true}, "manual")
	require.NoError(t, err)
	require.NotEmpty(t, forced)

	// 清除后重新报告。
	cleared, err := backfiller.ClearAbsences(ctx, "crypto", "ds", "1m")
	require.NoError(t, err)
	require.EqualValues(t, 1, cleared)
	result, err = backfiller.Check(ctx, Request{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)})
	require.NoError(t, err)
	require.Equal(t, 1, result.Missing)
}

// 多根分块补完仍缺一部分：第一次退回，隔了复查间隔再跑，第二次缺的完全一样才确认是行情源没有。
// 间隔之内的调度不重跑它：两次只隔几秒时分不清来源确实没有还是暂时没有。
func TestBackfillConfirmsMultiBarSourceGapsAfterTwoIdenticalAttempts(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	invoker.noWrite = true
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "BTC-USDT", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)

	step(t, backfiller, 1)
	_, chunks, err := backfiller.Store.GetJob(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillQueued, chunks[0].Status, "第一次缺失还不能确认，退回重跑")
	require.NotEmpty(t, chunks[0].Missing)

	step(t, backfiller, 3)
	require.Len(t, invoker.events, 1, "没过复查间隔不重跑")
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillRunning, status.Job.Status, "等复查的分块让作业保持未结束")

	passRecheckDelay(backfiller)
	step(t, backfiller, 2)
	require.Len(t, invoker.events, 2)
	status, err = backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	_, chunks, _ = backfiller.Store.GetJob(ctx, jobID)
	require.Equal(t, "3 bars are absent at the source", chunks[0].LastError)
	result, err := backfiller.Check(ctx, Request{SpaceID: "crypto", SubjectID: "BTC-USDT", From: base, To: base.Add(time.Hour)})
	require.NoError(t, err)
	require.Zero(t, result.Missing)
	require.Equal(t, 3, result.Absent)
}

// 每次缺的不一样说明是暂时缺失：持续重跑直到补齐，不会确认为行情源没有。
func TestBackfillKeepsRetryingWhileTheMissingBarsChange(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	invoker.healOne = true
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "BTC-USDT", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	// 缺的三根每次补上一根：前两次复查仍缺（缺的各不相同），各隔一个复查间隔再跑，第三次补齐，再结算作业。
	for range 3 {
		step(t, backfiller, 1)
		passRecheckDelay(backfiller)
	}
	step(t, backfiller, 1)
	require.Len(t, invoker.events, 3)
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	result, err := backfiller.Check(ctx, Request{SpaceID: "crypto", SubjectID: "BTC-USDT", From: base, To: base.Add(time.Hour)})
	require.NoError(t, err)
	require.Zero(t, result.Missing)
	require.Zero(t, result.Absent, "补齐的 K 线不会被记为行情源缺失")
}

// 复查仍缺、退回的分块：自动与手工补缺口隔了复查间隔才再认领；历史补齐、强制重拉、恢复追赶立即重跑
// （恢复追赶等下去会把全部空间的实时采集多关一个间隔，补的又都是早已定稿的根）。
func TestRecheckDelayAppliesOnlyToGapJobs(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		source, kind string
		wait         bool
	}{
		{store.BackfillSourceAuto, store.BackfillKindGap, true},
		{store.BackfillSourceManual, store.BackfillKindGap, true},
		{store.BackfillSourceCatchup, store.BackfillKindGap, false},
		{store.BackfillSourceSeed, store.BackfillKindGap, false},
		{store.BackfillSourceManual, store.BackfillKindForce, false},
		{store.BackfillSourceCloseRefetch, store.BackfillKindForce, false},
		{store.BackfillSourceFundingFix, store.BackfillKindForce, false},
	} {
		t.Run(tc.source+"_"+tc.kind, func(t *testing.T) {
			backfiller, _, _, base := newBackfillFixture(t)
			job := store.BackfillJob{JobID: "job", SpaceID: "crypto", Source: tc.source, Kind: tc.kind, DatasetID: "ds", Frequency: "1m", From: base, To: base.Add(time.Hour)}
			chunk := store.BackfillChunk{DatasetID: "ds", Frequency: "1m", SubjectID: "BTC-USDT", From: base, To: base.Add(time.Hour), ChunkID: "c1"}
			require.NoError(t, backfiller.Store.CreateJob(ctx, job, []store.BackfillChunk{chunk}))
			first, err := backfiller.claimChunksFromJob(ctx, job, 1)
			require.NoError(t, err)
			require.Len(t, first, 1)
			require.NoError(t, backfiller.Store.RequeueChunk(ctx, first[0].ID, first[0].Attempts, "60-120", "1 bars are still missing after the backfill"))

			again, err := backfiller.claimChunksFromJob(ctx, job, 1)
			require.NoError(t, err)
			if !tc.wait {
				require.Len(t, again, 1, "不等复查间隔")
				return
			}
			require.Empty(t, again, "没过复查间隔不再认领")
			passRecheckDelay(backfiller)
			again, err = backfiller.claimChunksFromJob(ctx, job, 1)
			require.NoError(t, err)
			require.Len(t, again, 1)
		})
	}
}

// 生产路径是补位（Refill）：分块执行完立刻认领下一块，复查仍缺、刚退回的分块不能被这次补位马上重领，
// 否则两次取数只隔几秒，缺的一样就写进永久的行情源缺失。
func TestRefillDoesNotReclaimAChunkWaitingForTheRecheckDelay(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	backfiller.Refill = true
	invoker.noWrite = true
	ctx := context.Background()
	request := Request{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}
	jobID, chunks, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}, "auto")
	require.NoError(t, err)
	require.Equal(t, 1, chunks)

	step(t, backfiller, 1)
	require.Len(t, invoker.events, 1, "补位不会马上重领等复查的分块")
	_, stored, err := backfiller.Store.GetJob(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillQueued, stored[0].Status)
	require.Equal(t, 1, stored[0].Attempts)
	waiting, err := backfiller.Check(ctx, request)
	require.NoError(t, err)
	require.Zero(t, waiting.Absent, "还没确认行情源缺失")

	passRecheckDelay(backfiller)
	step(t, backfiller, 2)
	require.Len(t, invoker.events, 2)
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	confirmed, err := backfiller.Check(ctx, request)
	require.NoError(t, err)
	require.Equal(t, 1, confirmed.Absent, "隔开之后两次缺的一样，确认行情源没有")
}

func TestBackfillRetryRerunsFailedChunks(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	invoker.fail = true
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	step(t, backfiller, 2)
	status, _ := backfiller.Status(ctx, jobID)
	require.Equal(t, store.BackfillFailed, status.Job.Status)
	require.Len(t, status.Failed, 2)

	invoker.fail = false
	retried, err := backfiller.Retry(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, 2, retried)
	step(t, backfiller, 2)
	status, _ = backfiller.Status(ctx, jobID)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	_, err = backfiller.Retry(ctx, jobID)
	require.ErrorIs(t, err, store.ErrJobNotRetryable)
}

func TestBackfillTreatsSourceEmptyFailureOfASingleBarAsAbsent(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	invoker.sourceEmpty = true
	request := JobRequest{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}
	jobID, _, err := backfiller.Submit(ctx, request, "manual")
	require.NoError(t, err)
	// 隔了复查间隔、两次执行缺的一样才记缺失，第三次调度结算作业。
	step(t, backfiller, 1)
	passRecheckDelay(backfiller)
	step(t, backfiller, 1)
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	auto, _, err := backfiller.Submit(ctx, request, "auto")
	require.NoError(t, err)
	require.Empty(t, auto)
}

// 补采的来源取当前任务：任务删掉后，指定这个数据集的补采明确拒绝；不指定数据集时跳过它，其余数据集照常。
func TestBackfillRefusesADatasetWithoutATask(t *testing.T) {
	backfiller, _, _, base := newBackfillFixture(t)
	ctx := context.Background()
	backfiller.Routes = fakeRoutes{gone: map[string]bool{"ds": true}}
	_, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", DatasetID: "ds", From: base, To: base.Add(time.Hour)}, "manual")
	require.ErrorContains(t, err, "没有对应的采集任务")
	jobID, chunks, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.Empty(t, jobID)
	require.Zero(t, chunks)
}

// 开启补位后，分块执行完立刻认领下一块：一次调度就能处理完多块，且任何时刻都不超过并发上限。
func TestBackfillRefillDrainsAJobWithoutWaitingForTheNextTick(t *testing.T) {
	backfiller, invoker, _, base := newBackfillFixture(t)
	backfiller.MaxInFlight = 1
	backfiller.Refill = true
	ctx := context.Background()
	jobID, chunks, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "BTC-USDT", From: base, To: base.Add(2500 * time.Minute), Force: true}, "manual")
	require.NoError(t, err)
	require.Equal(t, 3, chunks)

	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.Len(t, invoker.events, 3, "补位让三块在一次调度内全部执行")
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
}

type failingInvoker struct{}

func (failingInvoker) Invoke(context.Context, string, string, map[string]any) (marketfetch.InvocationResult, error) {
	return marketfetch.InvocationResult{}, errors.New("SCF must not be invoked")
}

type noFunctions struct{}

func (noFunctions) BackfillRegion(string) (string, bool) { return "ap-nanjing", true }

func (noFunctions) BackfillRegions(string) []string { return nil }

func (noFunctions) EnsureBackfillFunctionIn(context.Context, marketfetch.PlanMarket, string) (string, error) {
	return "", errors.New("the backfill function must not be created")
}

// 数据集的采集方式是 stream：从推送项解析市场，调本地执行端，不建补采函数。
func TestBackfillUsesTheLocalExecutorForStreamDatasets(t *testing.T) {
	backfiller, local, _, base := newBackfillFixtureWithIngest(t, marketfetch.PlanExecutorStreaming)
	backfiller.Invoker, backfiller.Local = failingInvoker{}, local
	backfiller.Functions = func(string) FunctionProvider { return noFunctions{} }
	backfiller.Executor = func(context.Context, string, string) (string, error) { return marketfetch.PlanExecutorLocal, nil }
	ctx := context.Background()
	jobID, chunks, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.Equal(t, 2, chunks)
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	status, err := backfiller.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status, status.Failed)
	require.Len(t, local.events, 2)
	item := local.events[0]["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
	require.Contains(t, []any{"BTC-USDT", "ETH-USDT"}, item["subject_id"])
	require.NotContains(t, item, "symbol")
}

// executor=scf 时仍调补采函数。
func TestBackfillUsesTheSCFFunctionWhenTheExecutorIsSCF(t *testing.T) {
	backfiller, scf, _, base := newBackfillFixture(t)
	backfiller.Local = failingInvoker{}
	backfiller.Executor = func(context.Context, string, string) (string, error) { return marketfetch.PlanExecutorSCF, nil }
	ctx := context.Background()
	_, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.Len(t, scf.events, 2)
}

// 补采作业结束后立刻封存补写通知（发事件），不等合成的定时器。
func TestBackfillFlushesNoticesWhenAJobEnds(t *testing.T) {
	backfiller, _, _, base := newBackfillFixture(t)
	flushed := 0
	backfiller.FlushNotices = func(context.Context) error { flushed++; return nil }
	ctx := context.Background()
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", DatasetID: "ds", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	backfiller.Wait()
	require.NoError(t, backfiller.Tick(ctx, "crypto"))
	status, _ := backfiller.Status(ctx, jobID)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	require.Positive(t, flushed)
}

// 取消作业时也封存一次：取消前已成功的分块的补写通知不用等下一个作业结束。
func TestBackfillFlushesNoticesWhenAJobIsCancelled(t *testing.T) {
	backfiller, _, _, base := newBackfillFixture(t)
	flushed := 0
	backfiller.FlushNotices = func(context.Context) error { flushed++; return nil }
	ctx := context.Background()
	jobID, _, err := backfiller.Submit(ctx, JobRequest{SpaceID: "crypto", DatasetID: "ds", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.NoError(t, backfiller.Cancel(ctx, jobID))
	require.Equal(t, 1, flushed)
}

// 恢复追赶：对暂停区间提交补采作业，补齐前没追平；补齐后追平；已确认缺失的不再补采并单独统计。
func TestCatchupSubmitsOneJobAndReportsWhenGapsAreFilled(t *testing.T) {
	backfiller, _, rows, base := newBackfillFixture(t)
	ctx := context.Background()

	state, err := backfiller.Catchup(ctx, "crypto", base, time.Time{})
	require.NoError(t, err)
	require.Positive(t, state.Missing)
	require.NotEmpty(t, state.JobID, "有缺口就提交追赶作业")
	require.False(t, state.CaughtUp())

	again, err := backfiller.Catchup(ctx, "crypto", base, time.Time{})
	require.NoError(t, err)
	require.Empty(t, again.JobID, "已有未结束的作业，不重复提交")
	require.Equal(t, 1, again.ActiveJobs)

	step(t, backfiller, 3)
	final, err := backfiller.Catchup(ctx, "crypto", base, time.Time{})
	require.NoError(t, err)
	require.Zero(t, final.Missing)
	require.True(t, final.CaughtUp(), "补齐且没有未结束的作业")
	_ = rows

	job, _, err := backfiller.Store.GetJob(ctx, state.JobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSourceCatchup, job.Source, "恢复追赶作业来源必须是 catchup")
	require.Equal(t, store.BackfillSucceeded, job.Status)
}

// 慢速历史补齐（seed）或人工/自动/收市重取作业运行中时，不阻塞 system resume 追赶：
// Catchup 只跟踪 catchup 来源的未结束作业，追赶窗口补完即立刻放行。
func TestCatchupIgnoresActiveSeedAndNonCatchupJobs(t *testing.T) {
	backfiller, _, rows, base := newBackfillFixture(t)
	ctx := context.Background()
	// 先放一个长时间未结束的历史补齐作业（seed）和一个手动作业（manual）。
	rows.mu.Lock()
	rows.missing["BTC-USDT"][base.Add(-20*time.Minute).Unix()] = true
	rows.mu.Unlock()
	seedJob := store.BackfillJob{
		JobID: "seed-long-job", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds", Frequency: "1m", From: base.Add(-30 * time.Minute), To: base,
	}
	require.NoError(t, backfiller.Store.CreateJob(ctx, seedJob, []store.BackfillChunk{{
		DatasetID: "ds", Frequency: "1m", SubjectID: "BTC-USDT",
		From: base.Add(-20 * time.Minute), To: base.Add(-19 * time.Minute), ChunkID: "seed-chunk-1",
	}}))
	manualJob := store.BackfillJob{
		JobID: "manual-other-job", SpaceID: "crypto", Source: store.BackfillSourceManual, Kind: store.BackfillKindGap,
		DatasetID: "ds", Frequency: "1m", From: base.Add(-40 * time.Minute), To: base.Add(-30 * time.Minute),
	}
	require.NoError(t, backfiller.Store.CreateJob(ctx, manualJob, []store.BackfillChunk{{
		DatasetID: "ds", Frequency: "1m", SubjectID: "BTC-USDT",
		From: base.Add(-40 * time.Minute), To: base.Add(-39 * time.Minute), ChunkID: "manual-chunk-1",
	}}))

	// Catchup 不被 seed/manual 阻塞，立即提交自己的 catchup 作业。
	state, err := backfiller.Catchup(ctx, "crypto", base, base.Add(time.Hour))
	require.NoError(t, err)
	require.Positive(t, state.Missing)
	require.NotEmpty(t, state.JobID)
	require.Equal(t, 1, state.ActiveJobs)
	require.False(t, state.CaughtUp())

	catchupJob, _, err := backfiller.Store.GetJob(ctx, state.JobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSourceCatchup, catchupJob.Source)

	// 仅把 catchup 作业标成成功并补齐暂停区间缺口（seed-long-job 和 manual-other-job 仍未结束）：
	// Catchup 立即判定追平，不陪着慢速 seed 阻塞。
	require.NoError(t, backfiller.Store.SetJobStatus(ctx, state.JobID, store.BackfillSucceeded, ""))
	rows.mu.Lock()
	for _, minute := range []int{3, 4, 5} {
		delete(rows.missing["BTC-USDT"], base.Add(time.Duration(minute)*time.Minute).Unix())
	}
	delete(rows.missing["ETH-USDT"], base.Add(10*time.Minute).Unix())
	rows.mu.Unlock()

	final, err := backfiller.Catchup(ctx, "crypto", base, base.Add(time.Hour))
	require.NoError(t, err)
	require.Zero(t, final.ActiveJobs, "非 catchup 作业不计入追赶活跃作业")
	require.True(t, final.CaughtUp(), "seed 与 manual 仍在跑时，追赶窗口补完即放行")
}

// AutoScan 按 (dataset_id, frequency) 粒度互斥：数据集 A 有未结束的 auto 作业时，
// 只跳过数据集 A，不阻塞同空间数据集 B 的自动扫描与建单。
func TestAutoScanMutexIsScopedPerDatasetFrequency(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	const slot = 5 * time.Minute
	now := time.Now().UTC().Add(slot).Truncate(slot).Add(3 * time.Minute)
	base := now.Add(-48*time.Hour - 3*time.Minute)
	options := fetchplan.PlanOptions{SpaceID: "crypto", Markets: map[string][]string{"spot": {"ap-nanjing"}}, DefaultLatenessS: 15, Fetch: marketfetch.PlanFetch{Concurrency: 5}}
	desired, err := fetchplan.BuildDesiredState(options, []fetchplan.TaskGroup{
		{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_a", Frequency: "1m", Subjects: []string{"BTC-USDT"}},
		{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_b", Frequency: "1m", Subjects: []string{"BTC-USDT"}},
	}, nil)
	require.NoError(t, err)
	content, _, _, err := fetchplan.BuildPlanContent(nil, nil, desired, fetchplan.PlanTiming{Now: base})
	require.NoError(t, err)
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	record, err := db.FetchPlans().Create(ctx, "crypto", string(raw), "{}")
	require.NoError(t, err)
	require.NoError(t, db.FetchPlans().Update(ctx, record.ID, store.FetchPlanApplied, "{}", "", appliedTimeline("crypto", string(raw))...))

	rows := &fakeRows{missing: map[string]map[int64]bool{
		"BTC-USDT": {base.Add(3 * time.Minute).Unix(): true},
	}}
	checker := &Checker{Timeline: db.SeriesTimeline(), Rows: rows, Absences: db.Backfill(), Now: func() time.Time { return now }}
	backfiller := &Backfiller{
		Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{}, Invoker: &healingInvoker{rows: rows}, BaseCtx: ctx,
		Now: func() time.Time { return now }, Functions: func(string) FunctionProvider { return fakeFunctions{} },
	}

	// 先为 ds_a|1m 建一个未结束的 auto 作业。
	require.NoError(t, db.Backfill().CreateJob(ctx, store.BackfillJob{
		JobID: "auto-ds-a", SpaceID: "crypto", Source: store.BackfillSourceAuto, Kind: store.BackfillKindGap,
		DatasetID: "ds_a", Frequency: "1m", From: base, To: base.Add(time.Hour), AdvanceWatermark: true,
	}, []store.BackfillChunk{{
		DatasetID: "ds_a", Frequency: "1m", SubjectID: "BTC-USDT",
		From: base.Add(3 * time.Minute), To: base.Add(4 * time.Minute), ChunkID: "chunk-a",
	}}))

	require.NoError(t, backfiller.AutoScan(ctx, "crypto"))
	active, err := db.Backfill().ActiveJobs(ctx, "crypto")
	require.NoError(t, err)
	byDataset := map[string]int{}
	for _, job := range active {
		byDataset[job.DatasetID]++
	}
	require.Equal(t, map[string]int{"ds_a": 1, "ds_b": 1}, byDataset, "ds_a 不叠加，ds_b 不受 ds_a 阻塞照常建自动作业")
}

func TestCatchupWithoutGapsIsImmediatelyCaughtUp(t *testing.T) {
	backfiller, _, rows, base := newBackfillFixture(t)
	rows.missing = map[string]map[int64]bool{"BTC-USDT": {}, "ETH-USDT": {}}
	state, err := backfiller.Catchup(context.Background(), "crypto", base, time.Time{})
	require.NoError(t, err)
	require.True(t, state.CaughtUp())
	require.Empty(t, state.JobID)
	require.Positive(t, state.Expected)
}

// 暂停区间里采集任务已删除的数据集留下的缺口补不了：追赶不检查这些数据集，不为它建作业，不阻塞恢复。
func TestCatchupSkipsDatasetsWithoutATask(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	const slot = 5 * time.Minute
	now := time.Now().UTC().Add(slot).Truncate(slot).Add(3 * time.Minute)
	base := now.Add(-48*time.Hour - 3*time.Minute)
	to := base.Add(time.Hour)
	options := fetchplan.PlanOptions{SpaceID: "crypto", Markets: map[string][]string{"spot": {"ap-nanjing"}}, DefaultLatenessS: 15, Fetch: marketfetch.PlanFetch{Concurrency: 5}}
	desired, err := fetchplan.BuildDesiredState(options, []fetchplan.TaskGroup{
		{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_gone", Frequency: "1m", Subjects: []string{"BTC-USDT"}},
		{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_live", Frequency: "1m", Subjects: []string{"ETH-USDT"}},
	}, nil)
	require.NoError(t, err)
	content, _, _, err := fetchplan.BuildPlanContent(nil, nil, desired, fetchplan.PlanTiming{Now: base})
	require.NoError(t, err)
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	record, err := db.FetchPlans().Create(ctx, "crypto", string(raw), "{}")
	require.NoError(t, err)
	require.NoError(t, db.FetchPlans().Update(ctx, record.ID, store.FetchPlanApplied, "{}", "", appliedTimeline("crypto", string(raw))...))

	// ds_gone（BTC-USDT）缺 3 根，ds_live（ETH-USDT）缺 1 根。
	rows := &fakeRows{missing: map[string]map[int64]bool{
		"BTC-USDT": {base.Add(3 * time.Minute).Unix(): true, base.Add(4 * time.Minute).Unix(): true, base.Add(5 * time.Minute).Unix(): true},
		"ETH-USDT": {base.Add(10 * time.Minute).Unix(): true},
	}}
	checker := &Checker{Timeline: db.SeriesTimeline(), Rows: rows, Absences: db.Backfill(), Now: func() time.Time { return now }}
	backfiller := &Backfiller{
		Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{gone: map[string]bool{"ds_gone": true}}, Invoker: &healingInvoker{rows: rows}, BaseCtx: ctx,
		Now: func() time.Time { return now }, Functions: func(string) FunctionProvider { return fakeFunctions{} },
	}

	state, err := backfiller.Catchup(ctx, "crypto", base, to)
	require.NoError(t, err)
	require.Equal(t, 1, state.Missing, "只有仍有任务的数据集的缺口算待补")
	require.Zero(t, state.Unfillable, "任务已删除的数据集不参与检查，也不算进不可补")
	require.NotEmpty(t, state.JobID)
	_, chunks, err := backfiller.Store.GetJob(ctx, state.JobID)
	require.NoError(t, err)
	require.NotEmpty(t, chunks)
	for _, chunk := range chunks {
		require.Equal(t, "ds_live", chunk.DatasetID, "不为任务已删除的数据集建分块")
	}

	step(t, backfiller, 3)
	final, err := backfiller.Catchup(ctx, "crypto", base, to)
	require.NoError(t, err)
	require.Zero(t, final.Missing)
	require.True(t, final.CaughtUp(), "可补的补齐后追平，不被补不了的缺口卡住")

	// 区间内只剩任务已删除的数据集的缺口：不建作业，直接追平。
	rows.mu.Lock()
	rows.missing["BTC-USDT"][base.Add(20*time.Minute).Unix()] = true
	rows.mu.Unlock()
	only, err := backfiller.Catchup(ctx, "crypto", base, to)
	require.NoError(t, err)
	require.Empty(t, only.JobID)
	require.Zero(t, only.Missing)
	require.True(t, only.CaughtUp())
}

func TestBackfillerQuiesceWaitsForRunningChunks(t *testing.T) {
	backfiller, _, _, _ := newBackfillFixture(t)
	require.NoError(t, backfiller.Quiesce(context.Background()), "没有分块在执行")
	backfiller.workers.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, backfiller.Quiesce(ctx), context.DeadlineExceeded)
	backfiller.workers.Done()
	require.NoError(t, backfiller.Quiesce(context.Background()))
}

// 追赶目标是固定的：目标之后新出现的缺口（实时采集还没恢复）不算进这一轮，否则补采永远追不平。
func TestCatchupTargetIsFixed(t *testing.T) {
	backfiller, _, rows, base := newBackfillFixture(t)
	ctx := context.Background()
	// 固定目标早于夹具里的所有缺口（缺口在 base+3 分钟之后）：区间内没有缺口，立即追平。
	state, err := backfiller.Catchup(ctx, "crypto", base, base.Add(2*time.Minute))
	require.NoError(t, err)
	require.True(t, state.CaughtUp())
	require.Empty(t, state.JobID)
	// 目标覆盖缺口时才提交作业。
	state, err = backfiller.Catchup(ctx, "crypto", base, base.Add(time.Hour))
	require.NoError(t, err)
	require.Positive(t, state.Missing)
	require.NotEmpty(t, state.JobID)
	_ = rows
}

// 暂停那一刻正在走的 K 线（开始时间早于暂停时间）是在暂停期间收盘的，恢复追赶要把它算进去。
func TestCatchupIncludesTheBarOpenAtPauseTime(t *testing.T) {
	backfiller, _, rows, base := newBackfillFixture(t)
	rows.missing = map[string]map[int64]bool{"BTC-USDT": {base.Add(time.Minute).Unix(): true}, "ETH-USDT": {}}
	since := base.Add(time.Minute + 30*time.Second) // 暂停时 base+1m 那根还没收盘
	ctx := context.Background()

	plain, err := backfiller.Checker.Check(ctx, Request{SpaceID: "crypto", From: since, To: base.Add(10 * time.Minute)})
	require.NoError(t, err)
	require.Zero(t, plain.Missing, "默认向上对齐：开始时间早于 From 的那根被漏掉")

	state, err := backfiller.Catchup(ctx, "crypto", since, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.Equal(t, 1, state.Missing, "恢复追赶包含暂停时正在走的那根")
	require.NotEmpty(t, state.JobID)
}

// 追赶区间超过 MaxCheckPoints 时，Catchup 用游标切成不超限的子窗口依次检查：
// 前半段有缺口先补前半段，补完后跳过已无缺口的前半段继续检查并补齐后半段，最终整个区间追平。
func TestCatchupOverLimitChecksBothHalvesAndCatchesUp(t *testing.T) {
	t.Run("gaps_in_both_halves", func(t *testing.T) {
		backfiller, _, rows, base := newBackfillFixture(t)
		ctx := context.Background()
		to := base.Add(time.Hour)
		// 2 个标的 × 60 分钟 = 120 点，超过 60 点上限，触发子窗口切分。
		backfiller.Checker.maxCheckPoints = 60
		rows.mu.Lock()
		rows.missing = map[string]map[int64]bool{
			"BTC-USDT": {
				base.Add(5 * time.Minute).Unix(): true,
				base.Add(6 * time.Minute).Unix(): true,
			},
			"ETH-USDT": {
				base.Add(45 * time.Minute).Unix(): true,
				base.Add(46 * time.Minute).Unix(): true,
			},
		}
		rows.mu.Unlock()

		_, directErr := backfiller.Checker.Check(ctx, Request{SpaceID: "crypto", From: base, To: to})
		require.ErrorIs(t, directErr, errTooManyChunks, "整段检查应触发点数上限")

		first, err := backfiller.Catchup(ctx, "crypto", base, to)
		require.NoError(t, err)
		require.Equal(t, 2, first.Missing, "首轮先发现前半段 2 个缺口")
		require.NotEmpty(t, first.JobID)
		require.False(t, first.CaughtUp())
		job1, _, err := backfiller.Store.GetJob(ctx, first.JobID)
		require.NoError(t, err)
		require.True(t, job1.To.Before(to), "首轮提交的是切分后的前半段子窗口")

		step(t, backfiller, 3)

		second, err := backfiller.Catchup(ctx, "crypto", base, to)
		require.NoError(t, err)
		require.Equal(t, 2, second.Missing, "前半段补完后应跳过前半段，继续发现后半段 2 个缺口")
		require.NotEmpty(t, second.JobID)
		require.NotEqual(t, first.JobID, second.JobID)
		require.False(t, second.CaughtUp())
		job2, _, err := backfiller.Store.GetJob(ctx, second.JobID)
		require.NoError(t, err)
		require.False(t, job2.From.Before(job1.To), "第二轮提交后半段子窗口")

		step(t, backfiller, 3)

		final, err := backfiller.Catchup(ctx, "crypto", base, to)
		require.NoError(t, err)
		require.True(t, final.CaughtUp(), "前后两段都补齐后整段追平")
		require.Zero(t, final.Missing)
		require.Empty(t, final.JobID)
		require.Equal(t, 120, final.Expected, "整段 2 标的 × 60 分钟全部被检查")
	})

	t.Run("clean_front_half_advances_to_back_half_in_one_call", func(t *testing.T) {
		backfiller, _, rows, base := newBackfillFixture(t)
		ctx := context.Background()
		to := base.Add(time.Hour)
		backfiller.Checker.maxCheckPoints = 60
		rows.mu.Lock()
		rows.missing = map[string]map[int64]bool{
			"BTC-USDT": {},
			"ETH-USDT": {
				base.Add(50 * time.Minute).Unix(): true,
			},
		}
		rows.mu.Unlock()

		state, err := backfiller.Catchup(ctx, "crypto", base, to)
		require.NoError(t, err)
		require.Equal(t, 1, state.Missing, "前半段无缺口时单次调用直接推进到后半段")
		require.NotEmpty(t, state.JobID)
		require.False(t, state.CaughtUp())

		step(t, backfiller, 3)

		final, err := backfiller.Catchup(ctx, "crypto", base, to)
		require.NoError(t, err)
		require.True(t, final.CaughtUp())
		require.Equal(t, 120, final.Expected)
	})
}

// workerGroup 支持并发 Add/Done 与 Wait/WaitContext 不竞争、不死锁。
func TestWorkerGroupConcurrentAddAndWait(t *testing.T) {
	var wg workerGroup
	var runners sync.WaitGroup
	for i := 0; i < 16; i++ {
		runners.Add(1)
		go func() {
			defer runners.Done()
			for j := 0; j < 20; j++ {
				wg.Add(1)
				go func() {
					time.Sleep(time.Millisecond)
					wg.Done()
				}()
			}
		}()
	}
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		for i := 0; i < 10; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			_ = wg.WaitContext(ctx)
			cancel()
		}
	}()
	runners.Wait()
	<-waitDone
	wg.Wait()
}

// 并发上限：默认 5（与 SCF 补采函数的预留并发一致）；MaxInFlightFor 按空间覆盖（全部本地执行端的空间可以放大）。
func TestMaxInFlightPerSpace(t *testing.T) {
	b := &Backfiller{}
	ctx := context.Background()
	require.Equal(t, DefaultMaxInFlight, b.maxInFlight(ctx, "crypto"))
	b.MaxInFlight = 7
	require.Equal(t, 7, b.maxInFlight(ctx, "crypto"))
	b.MaxInFlightFor = func(_ context.Context, space string) int {
		if space == "crypto" {
			return LocalMaxInFlight
		}
		return 0
	}
	require.Equal(t, LocalMaxInFlight, b.maxInFlight(ctx, "crypto"))
	require.Equal(t, 7, b.maxInFlight(ctx, "stockcn"), "返回 0 表示用默认")
}

// 按路由分配的市场（例如美股 CNBC 补齐一块需 15 秒）补采时必须清零 FetchLimits.RequestTimeoutMS，
// 让函数沿用数据源配置文件的 request_timeout；单一来源市场保留计划的 RequestTimeoutMS。
func TestChunkRequestClearsRequestTimeoutForRoutedMarkets(t *testing.T) {
	base := time.Date(2026, 11, 20, 14, 30, 0, 0, time.UTC)
	fetch := marketfetch.PlanFetch{
		Concurrency:      4,
		RPS:              5,
		Burst:            10,
		FeedConcurrency:  2,
		RequestTimeoutMS: 3000,
		StorageTimeoutMS: 8000,
	}

	t.Run("routed market clears request timeout", func(t *testing.T) {
		plan := &marketfetch.Plan{
			Market: marketfetch.PlanMarket{
				MarketID:       "stockus",
				InstrumentType: "equity",
				MarketType:     "equity",
				Provider:       "eastmoney",
				SourceID:       "eastmoney",
			},
			Fetch: fetch,
		}
		chunk := store.BackfillChunk{
			ChunkID:   "chunk-us-1",
			DatasetID: "ds_us_5m",
			Frequency: "5m",
			SubjectID: "AAPL.XNAS",
			From:      base,
			To:        base.Add(50 * time.Minute),
		}
		req, err := chunkRequest("stockus", "moox-backfill-us", plan, chunk, false, 10)
		require.NoError(t, err)
		require.Empty(t, req.Provider)
		require.Empty(t, req.SourceID)
		require.NotNil(t, req.FetchLimits)
		require.Zero(t, req.FetchLimits.RequestTimeoutMS, "路由市场补采必须清空 RequestTimeoutMS，避免覆盖数据源 15 秒超时")
		require.Equal(t, 5, req.FetchLimits.RPS)
		require.Equal(t, 10, req.FetchLimits.Burst)
		require.Equal(t, 2, req.FetchLimits.FeedConcurrency)
		require.Equal(t, 8000, req.FetchLimits.StorageTimeoutMS)
	})

	t.Run("single-source market keeps request timeout", func(t *testing.T) {
		plan := &marketfetch.Plan{
			Market: marketfetch.PlanMarket{
				MarketID:       "crypto",
				InstrumentType: "spot",
				MarketType:     "spot",
				Provider:       "binance",
				SourceID:       "spot_http",
			},
			Fetch: fetch,
		}
		chunk := store.BackfillChunk{
			ChunkID:   "chunk-crypto-1",
			DatasetID: "ds_spot_1m",
			Frequency: "1m",
			SubjectID: "BTC-USDT",
			From:      base,
			To:        base.Add(10 * time.Minute),
		}
		req, err := chunkRequest("crypto", "moox-backfill-crypto", plan, chunk, false, 10)
		require.NoError(t, err)
		require.Equal(t, "binance", req.Provider)
		require.Equal(t, "spot_http", req.SourceID)
		require.NotNil(t, req.FetchLimits)
		require.Equal(t, 3000, req.FetchLimits.RequestTimeoutMS)
	})
}
