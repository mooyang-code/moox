package klinecheck

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/stretchr/testify/require"
)

// seedFixture 是历史补齐的夹具：计划生效点在 2 小时前（算新数据集），补齐深度 30 分钟，
// BTC 在生效点前 30 分钟里按 gapMinutes 缺 K 线，ETH 齐全。
func seedFixture(t *testing.T, age time.Duration, gapMinutes ...int) (*Backfiller, *healingInvoker, *fakeRows, time.Time) {
	t.Helper()
	backfiller, invoker, rows, base := newBackfillFixtureAged(t, "", age)
	rows.mu.Lock()
	rows.missing["BTC-USDT"] = map[int64]bool{}
	rows.missing["ETH-USDT"] = map[int64]bool{}
	for _, minute := range gapMinutes {
		rows.missing["BTC-USDT"][base.Add(-time.Duration(minute)*time.Minute).Unix()] = true
	}
	rows.mu.Unlock()
	backfiller.Seed = SeedOptions{
		Enabled: true,
		Depth: func(context.Context, string, string, string) (time.Duration, error) {
			return 30 * time.Minute, nil
		},
	}
	return backfiller, invoker, rows, base
}

func seedOf(t *testing.T, b *Backfiller) store.HistorySeed {
	t.Helper()
	seed, ok, err := b.Store.HistorySeedOf(context.Background(), "crypto", "ds", "1m")
	require.NoError(t, err)
	require.True(t, ok, "应当有补齐记录")
	return seed
}

// 新数据集：建记录、拼作业、补齐分块、全部成功后记 done。
func TestSeedStartsForNewDatasetAndCompletes(t *testing.T) {
	b, invoker, rows, _ := seedFixture(t, 2*time.Hour, 5, 6, 20)
	ctx := context.Background()

	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status)
	require.True(t, seed.Active(), "补齐中下游不生效")
	require.Len(t, seed.JobIDs, 1, "一批标的一个作业")
	seedJob, _, err := b.Store.GetJob(ctx, seed.JobIDs[0])
	require.NoError(t, err)
	require.NotNil(t, seedJob)
	require.Equal(t, store.BackfillSourceSeed, seedJob.Source, "历史补齐作业来源必须是 seed")

	views, err := b.SeedViews(ctx, "crypto", true)
	require.NoError(t, err)
	require.Len(t, views, 1)
	require.Equal(t, 2, views[0].TotalChunks, "5～6 分钟一块、20 分钟一块")
	require.Zero(t, views[0].DoneChunks)

	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	seed = seedOf(t, b)
	require.Equal(t, store.SeedDone, seed.Status)
	require.False(t, seed.Active())
	require.NotNil(t, seed.FinishedAt)
	require.Len(t, invoker.events, 2)
	require.Empty(t, rows.missing["BTC-USDT"], "缺口已补上")

	// 记录已经存在，再来一轮不会重复补齐。
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	require.Len(t, invoker.events, 2)
	active, err := b.Store.HistorySeeds(ctx, "crypto", true)
	require.NoError(t, err)
	require.Empty(t, active)
}

// “首次接入”只看补齐记录：已有记录（补完、放行过）的数据集不再补，与最早生效点多早无关；
// 重新登记清掉时间线与补齐记录，之后时间线里的数据集算第一次登记，重新补齐。
func TestSeedRunsOncePerRegistration(t *testing.T) {
	b, invoker, _, _ := seedFixture(t, 48*time.Hour, 5)
	ctx := context.Background()
	now := time.Now().UTC()
	finished := now
	_, err := b.Store.CreateHistorySeed(ctx, store.HistorySeed{SpaceID: "crypto", DatasetID: "ds", Frequency: "1m", Status: store.SeedDone, TargetFrom: now, EffectiveFrom: now, StartedAt: now, FinishedAt: &finished})
	require.NoError(t, err)
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	require.Equal(t, store.SeedDone, seedOf(t, b).Status)
	require.Empty(t, invoker.events)
	active, err := b.Store.HistorySeeds(ctx, "crypto", true)
	require.NoError(t, err)
	require.Empty(t, active, "已有记录不再进入不生效状态")

	// 重新登记：Reset 清掉补齐记录（时间线由重新登记另行重写，这里沿用夹具的时间线）。
	_, err = b.Store.(*store.BackfillRepository).Reset(ctx, "crypto")
	require.NoError(t, err)
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	require.True(t, seedOf(t, b).Active(), "重新登记后重新补齐")
}

// 第一行时间线写在生效点之前：记录先建好（下游先不生效），作业等到生效点之后再拼，补齐范围一直到生效点。
func TestSeedWaitsForTheEffectivePointBeforeBuildingJobs(t *testing.T) {
	b, invoker, _, _ := seedFixture(t, -10*time.Minute)
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.True(t, seed.EffectiveFrom.After(b.now()), "夹具的生效点在未来")
	require.Equal(t, store.SeedPreparing, seed.Status)
	require.True(t, seed.Active(), "记录一建好下游就不生效")
	require.Empty(t, seed.JobIDs)

	later := seed.EffectiveFrom.Add(time.Minute)
	b.Now = func() time.Time { return later }
	b.Checker.Now = b.Now
	// 生效点前一根缺：只有补到生效点才补得到它。
	b.Checker.Rows.(*fakeRows).mu.Lock()
	b.Checker.Rows.(*fakeRows).missing["BTC-USDT"][seed.EffectiveFrom.Add(-time.Minute).Unix()] = true
	b.Checker.Rows.(*fakeRows).mu.Unlock()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed = seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status)
	require.Len(t, seed.JobIDs, 1)
	_, chunks, err := b.Store.GetJob(ctx, seed.JobIDs[0])
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	require.Equal(t, seed.EffectiveFrom, chunks[0].To.UTC(), "补到生效点为止")
	require.Empty(t, invoker.events)
}

// 补齐与实时采集严格衔接：生效点前最后一根要过了截止时间（收盘 + lateness）才拼作业，否则检查把它当作未到期排除，
// 补齐止于它之前、实时采集又从生效点起，这一根没人补（线上港股 06:45 那根）。
func TestSeedWaitsForTheLastBarBeforeTheEffectivePointToBeDue(t *testing.T) {
	b, invoker, rows, _ := seedFixture(t, -10*time.Minute)
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	first, ok, err := b.firstSegment(ctx, "crypto", seed)
	require.NoError(t, err)
	require.True(t, ok)
	lateness := time.Duration(first.LatenessS) * time.Second
	require.Positive(t, lateness, "夹具的计划段带 lateness")
	rows.mu.Lock()
	rows.missing["BTC-USDT"][seed.EffectiveFrom.Add(-time.Minute).Unix()] = true
	rows.mu.Unlock()

	at := func(offset time.Duration) {
		moment := seed.EffectiveFrom.Add(offset)
		b.Now = func() time.Time { return moment }
		b.Checker.Now = b.Now
		require.NoError(t, b.SeedTick(ctx, "crypto"))
		b.Wait()
	}
	at(lateness / 3)
	seed = seedOf(t, b)
	require.Equal(t, store.SeedPreparing, seed.Status, "最后一根还没过截止时间，不拼作业")
	require.Empty(t, seed.JobIDs)

	at(lateness + 5*time.Second)
	seed = seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status)
	require.Len(t, seed.JobIDs, 1)
	_, chunks, err := b.Store.GetJob(ctx, seed.JobIDs[0])
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	require.Equal(t, seed.EffectiveFrom.Add(-time.Minute), chunks[0].From.UTC(), "生效点前最后一根在补齐范围里")
	require.Equal(t, seed.EffectiveFrom, chunks[0].To.UTC())
	require.Empty(t, invoker.events)
}

// 记录建好后、生效点之前数据集又停止采集（时间线里没有这一段）：记 done 放行，不一直停在 preparing 挡着下游。
func TestSeedOfStoppedDatasetIsReleased(t *testing.T) {
	b, invoker, _, _ := seedFixture(t, 2*time.Hour)
	ctx := context.Background()
	now := time.Now().UTC()
	_, err := b.Store.CreateHistorySeed(ctx, store.HistorySeed{SpaceID: "crypto", DatasetID: "gone", Frequency: "1m", Status: store.SeedPreparing, TargetFrom: now.Add(-time.Hour), EffectiveFrom: now.Add(-time.Minute), StartedAt: now})
	require.NoError(t, err)
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed, ok, err := b.Store.HistorySeedOf(ctx, "crypto", "gone", "1m")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, store.SeedDone, seed.Status)
	require.Contains(t, seed.Note, "停止采集")
	require.Empty(t, invoker.events)
}

// 补齐分块的复查与拼作业同一口径：函数成功返回却什么都没写时，这一块不能记成成功（先退回重跑，
// 两次缺的一样才记行情源缺失），不会因为“时间线起点之前从第一根起算”被整段裁掉。
func TestSeedChunkThatWritesNothingIsNotSucceeded(t *testing.T) {
	b, invoker, rows, base := seedFixture(t, 2*time.Hour)
	counting := &countingRows{fakeRows: rows, readSubs: map[string]int{}}
	b.Checker.Rows = counting
	// BTC 在时间线起点之前一根都没有（新数据集）。
	rows.mu.Lock()
	rows.listed = map[string]time.Time{"BTC-USDT": base}
	rows.mu.Unlock()
	invoker.noWrite = true
	b.Refill = false
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status, "时间线起点之前缺的整段都是要补的缺口")

	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.NotEmpty(t, invoker.events)
	status, err := b.Status(ctx, seed.JobIDs[0])
	require.NoError(t, err)
	require.Zero(t, status.Counts[store.BackfillSucceeded], "什么都没写的分块不记成功")
}

// 保留期或行情源不允许补更早的历史（深度为 0）：直接记 done，不建作业。
func TestSeedWithZeroDepthIsDoneImmediately(t *testing.T) {
	b, _, _, _ := seedFixture(t, 2*time.Hour, 5)
	b.Seed.Depth = func(context.Context, string, string, string) (time.Duration, error) { return 0, nil }
	require.NoError(t, b.SeedTick(context.Background(), "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.Equal(t, store.SeedDone, seed.Status)
	require.Empty(t, seed.JobIDs)
	require.NotEmpty(t, seed.Note)
}

// 范围内没有缺口：作业一个都不建，记 done 并说明。
func TestSeedWithoutGapsIsDone(t *testing.T) {
	b, invoker, _, _ := seedFixture(t, 2*time.Hour)
	require.NoError(t, b.SeedTick(context.Background(), "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.Equal(t, store.SeedDone, seed.Status)
	require.Empty(t, seed.JobIDs)
	require.Empty(t, invoker.events)
}

// 失败分块自动重试一次，还失败就带说明记 done，不卡住放行。
func TestSeedRetriesFailedChunksOnceThenFinishes(t *testing.T) {
	b, invoker, _, _ := seedFixture(t, 2*time.Hour, 5)
	invoker.fail = true
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()

	step(t, b, maxChunkAttempts+1) // 补齐分块失败后退回重试，第 maxChunkAttempts+1 次认领才记失败
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	seed := seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status, "失败分块重试期间仍在补齐")
	require.True(t, seed.Retried)

	step(t, b, maxChunkAttempts+1) // 补齐分块失败后退回重试，第 maxChunkAttempts+1 次认领才记失败
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	seed = seedOf(t, b)
	require.Equal(t, store.SeedDone, seed.Status)
	require.Contains(t, seed.Note, "失败")
	views, err := b.SeedViews(ctx, "crypto", false)
	require.NoError(t, err)
	require.Equal(t, 1, views[0].FailedChunks)
}

// 手动放行：取消剩余分块、记 skipped，下游放行。
func TestSkipSeedsCancelsJobsAndReleases(t *testing.T) {
	b, invoker, _, _ := seedFixture(t, 2*time.Hour, 5)
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.True(t, seed.Active())

	skipped, err := b.SkipSeeds(ctx, "crypto", "")
	require.NoError(t, err)
	require.Equal(t, 1, skipped)
	seed = seedOf(t, b)
	require.Equal(t, store.SeedSkipped, seed.Status)
	require.False(t, seed.Active())

	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.Empty(t, invoker.events, "作业已取消，没有分块再被认领")
	status, err := b.Status(ctx, seed.JobIDs[0])
	require.NoError(t, err)
	require.Equal(t, store.BackfillCancelled, status.Job.Status)

	again, err := b.SkipSeeds(ctx, "crypto", "")
	require.NoError(t, err)
	require.Zero(t, again)
}

// 认领时补齐按自己的上限（Seed.Slots）：补齐的认领上限用完时，补缺口的作业照常认领。
// 调用补采函数前两类分块还共用函数的并发名额，见 function_slots_test.go。
func TestSeedChunksClaimWithinTheirOwnLimit(t *testing.T) {
	b, invoker, rows, base := seedFixture(t, 2*time.Hour, 5, 12, 20)
	b.MaxInFlight = 5
	b.Seed.Slots = func(context.Context, string) int { return 1 }
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()

	// 同一空间再有一个补缺口的手动作业（ETH 生效点之后缺 2 根）。
	rows.mu.Lock()
	rows.missing["ETH-USDT"][base.Add(30*time.Minute).Unix()] = true
	rows.missing["ETH-USDT"][base.Add(40*time.Minute).Unix()] = true
	rows.mu.Unlock()
	_, chunks, err := b.Submit(ctx, JobRequest{SpaceID: "crypto", SubjectID: "ETH-USDT", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	require.Equal(t, 2, chunks)

	b.Refill = false
	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	// 补缺口的 2 块一次认领；补齐的 3 块只认领 1 块。
	require.Len(t, invoker.events, 3)
}

// 日内分块跨休市区间：交易时段内的缺口连成一段，每段至多 MaxGapBars 根；不合并时按交易时段拆。
func TestCheckMergesGapsAcrossClosedSessions(t *testing.T) {
	b, _, rows, base := seedFixture(t, 2*time.Hour)
	// 每小时只有前 30 分钟是交易时间。
	b.Checker.Calendar = func(_, _ string, at time.Time) (bool, error) { return at.Minute() < 30, nil }
	start := base.Add(-3 * time.Hour).Truncate(time.Hour)
	rows.mu.Lock()
	for minute := 0; minute < 180; minute++ {
		rows.missing["BTC-USDT"][start.Add(time.Duration(minute)*time.Minute).Unix()] = true
	}
	rows.mu.Unlock()
	request := Request{SpaceID: "crypto", DatasetID: "ds", Subjects: []string{"BTC-USDT"}, From: start, To: start.Add(3 * time.Hour), FullHistory: true}

	plain, err := b.Checker.Check(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, plain.Gaps, 3, "不合并：每个交易时段一段")
	for _, gap := range plain.Gaps {
		require.Equal(t, 30, gap.Missing)
	}

	request.MergeSessions, request.MaxGapBars = true, 40
	merged, err := b.Checker.Check(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, merged.Gaps, 3, "合并：90 根按每段 40 根拆成 40、40、10")
	require.Equal(t, []int{40, 40, 10}, []int{merged.Gaps[0].Missing, merged.Gaps[1].Missing, merged.Gaps[2].Missing})
	require.True(t, merged.Gaps[0].To.Sub(merged.Gaps[0].From) > 40*time.Minute, "第一段跨过了休市区间")

	// 分块的根数按日历数，不按墙上时间。
	chunk := store.BackfillChunk{Frequency: "1m", From: merged.Gaps[0].From, To: merged.Gaps[0].To}
	require.Equal(t, 40, b.chunkBars("crypto", chunk))
	require.Greater(t, barCount(mustFrequency(t, "1m"), chunk.From, chunk.To), 40)
}

// Subjects 只检查指定的标的。
func TestCheckRestrictsToSubjects(t *testing.T) {
	b, _, rows, base := seedFixture(t, 2*time.Hour)
	rows.mu.Lock()
	rows.missing["BTC-USDT"][base.Add(-10*time.Minute).Unix()] = true
	rows.missing["ETH-USDT"][base.Add(-10*time.Minute).Unix()] = true
	rows.mu.Unlock()
	request := Request{SpaceID: "crypto", DatasetID: "ds", From: base.Add(-30 * time.Minute), To: base, FullHistory: true}
	all, err := b.Checker.Check(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, all.Gaps, 2)
	request.Subjects = []string{"ETH-USDT"}
	one, err := b.Checker.Check(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, one.Gaps, 1)
	require.Equal(t, "ETH-USDT", one.Gaps[0].SubjectID)
}

func TestSeedBatchSizeKeepsChecksBounded(t *testing.T) {
	// A 股 5m 约 1 万根：受 MaxCheckPoints 限制，一批约 300 个标的。
	require.Equal(t, MaxCheckPoints/9840, seedBatchSize(500, 9840, 11))
	// crypto 1m 约 4.9 万根：一批约 61 个标的。
	require.Equal(t, MaxCheckPoints/48960, seedBatchSize(500, 48960, 50))
	// 标的少时不超过 perJob。
	require.Equal(t, 10, seedBatchSize(10, 100, 2))
	require.GreaterOrEqual(t, seedBatchSize(500, MaxCheckPoints*2, 5000), 1)
	// 不合并时每个交易时段一段缺口，缺口数限制批大小：A 股 205 个交易日 × 2 段 = 410 段，一批不超过 3750/410 个标的。
	require.Equal(t, MaxGaps*3/4/410, seedBatchSize(500, 9840, 410))
}

// 一个地域的补采函数建不出来时换下一个地域，不让分块无限退回。
func TestSeedChunksFailOverToTheNextRegion(t *testing.T) {
	b, _, _, _ := seedFixture(t, 2*time.Hour, 5)
	provider := &regionFunctions{regions: []string{"ap-singapore", "ap-tokyo"}, broken: map[string]bool{"ap-singapore": true, "ap-tokyo": true}}
	b.Functions = func(string) FunctionProvider { return provider }
	b.Refill = false
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()

	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.Len(t, provider.regionsUsed, 2, "两个地域都试过")
	require.Equal(t, store.BackfillQueued, onlyChunkStatus(t, b, seedOf(t, b).JobIDs[0]), "都建不出来：分块退回，不算失败")

	provider.mu.Lock()
	provider.broken["ap-singapore"] = false
	provider.mu.Unlock()
	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.Equal(t, store.BackfillSucceeded, onlyChunkStatus(t, b, seedOf(t, b).JobIDs[0]))
}

func onlyChunkStatus(t *testing.T, b *Backfiller, jobID string) string {
	t.Helper()
	status, err := b.Status(context.Background(), jobID)
	require.NoError(t, err)
	for name, count := range status.Counts {
		if count == 1 {
			return name
		}
	}
	t.Fatalf("作业 %s 没有恰好一个分块：%v", jobID, status.Counts)
	return ""
}

// 手动放行不会被拼作业的协程改回去，已建的作业也会取消。
func TestSkipDuringPreparationWins(t *testing.T) {
	b, invoker, _, _ := seedFixture(t, 2*time.Hour, 5)
	ctx := context.Background()
	now := time.Now().UTC()
	seed := store.HistorySeed{SpaceID: "crypto", DatasetID: "ds", Frequency: "1m", Status: store.SeedPreparing, TargetFrom: now.Add(-time.Hour), EffectiveFrom: now, StartedAt: now}
	created, err := b.Store.CreateHistorySeed(ctx, seed)
	require.NoError(t, err)
	require.True(t, created)

	skipped, err := b.SkipSeeds(ctx, "crypto", "")
	require.NoError(t, err)
	require.Equal(t, 1, skipped)

	// 拼作业的协程之后才来写：条件写不会生效。
	seed.Status, seed.JobIDs = store.SeedRunning, []string{"late-job"}
	updated, err := b.Store.UpdateHistorySeed(ctx, seed, store.SeedPreparing)
	require.NoError(t, err)
	require.False(t, updated)
	require.Equal(t, store.SeedSkipped, seedOf(t, b).Status)
	require.Empty(t, invoker.events)

	// 真正走一遍拼作业：记录已经是 skipped，拼出来的作业被取消。
	first, ok, err := b.firstSegment(ctx, "crypto", seed)
	require.NoError(t, err)
	require.True(t, ok)
	seed.JobIDs, seed.Status = nil, store.SeedPreparing
	seed.TargetFrom = first.fromTime().Add(-30 * time.Minute)
	seed.EffectiveFrom = first.fromTime()
	require.NoError(t, b.prepareSeed(ctx, "crypto", seed, first))
	jobs, err := b.Store.ActiveJobs(ctx, "crypto")
	require.NoError(t, err)
	require.Empty(t, jobs, "放行后拼出来的作业都已取消")
	require.Equal(t, store.SeedSkipped, seedOf(t, b).Status)
}

// 补齐的分块按地域轮流走补采函数；没有地域时走原来的执行端。
func TestSeedChunksRotateAcrossRegions(t *testing.T) {
	b, _, _, _ := seedFixture(t, 2*time.Hour, 5, 12, 20, 25)
	provider := &regionFunctions{regions: []string{"ap-singapore", "ap-tokyo"}}
	b.Functions = func(string) FunctionProvider { return provider }
	b.Refill = false
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.Len(t, provider.regionsUsed, 4)
	seen := map[string]int{}
	for _, region := range provider.regionsUsed {
		seen[region]++
	}
	require.Equal(t, map[string]int{"ap-singapore": 2, "ap-tokyo": 2}, seen, "两个地域各分到一半")
	require.Zero(t, provider.defaultCalls, "配了地域就不走默认地域")
}

type regionFunctions struct {
	mu           sync.Mutex
	broken       map[string]bool
	regions      []string
	regionsUsed  []string
	defaultCalls int
}

func (f *regionFunctions) BackfillRegions(string) []string { return f.regions }

func (f *regionFunctions) BackfillRegion(string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.defaultCalls++
	return "ap-nanjing", true
}

func (f *regionFunctions) EnsureBackfillFunctionIn(_ context.Context, _ marketfetch.PlanMarket, region string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.regionsUsed = append(f.regionsUsed, region)
	if f.broken[region] {
		return "", errors.New("函数建不出来")
	}
	return "moox-crypto-binance-spot-" + region + "-backfill", nil
}

// 速率上限：令牌够就立刻放行，取消上下文时返回错误。
func TestWaitSeedRate(t *testing.T) {
	b := &Backfiller{Seed: SeedOptions{RowsPerSecond: 100000, LocalRowsPerSecond: 1}}
	require.NoError(t, b.waitSeedRate(context.Background(), false, 500))

	// 本地执行端上限 1 行/秒、突发 MaxChunkBars：第一块取走突发，第二块要等，上下文取消就返回。
	require.NoError(t, b.waitSeedRate(context.Background(), true, MaxChunkBars))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.Error(t, b.waitSeedRate(ctx, true, MaxChunkBars))

	// 没配上限不限速。
	require.NoError(t, (&Backfiller{}).waitSeedRate(context.Background(), true, MaxChunkBars))
}

// 补齐记录的增删改：重复创建不覆盖，Reset 一并清掉。
func TestHistorySeedRepository(t *testing.T) {
	b, _, _, _ := seedFixture(t, 2*time.Hour)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	seed := store.HistorySeed{SpaceID: "crypto", DatasetID: "d1", Frequency: "5m", Status: store.SeedRunning, TargetFrom: now.Add(-time.Hour), EffectiveFrom: now, JobIDs: []string{"j1"}, StartedAt: now}
	created, err := b.Store.CreateHistorySeed(ctx, seed)
	require.NoError(t, err)
	require.True(t, created)
	seed.Status = store.SeedDone
	created, err = b.Store.CreateHistorySeed(ctx, seed)
	require.NoError(t, err)
	require.False(t, created, "同一数据集同一频率已有记录，不覆盖")

	got, ok, err := b.Store.HistorySeedOf(ctx, "crypto", "d1", "5m")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, store.SeedRunning, got.Status)
	require.Equal(t, []string{"j1"}, got.JobIDs)

	got.Status, got.Retried = store.SeedDone, true
	updated, err := b.Store.UpdateHistorySeed(ctx, got)
	require.NoError(t, err)
	require.True(t, updated)
	got, _, _ = b.Store.HistorySeedOf(ctx, "crypto", "d1", "5m")
	require.Equal(t, store.SeedDone, got.Status)
	require.True(t, got.Retried)

	repo := b.Store.(*store.BackfillRepository)
	_, err = repo.Reset(ctx, "crypto")
	require.NoError(t, err)
	_, ok, err = b.Store.HistorySeedOf(ctx, "crypto", "d1", "5m")
	require.NoError(t, err)
	require.False(t, ok, "重新登记时补齐记录一并清掉")
}

func mustFrequency(t *testing.T, name string) marketdata.Frequency {
	t.Helper()
	frequency, err := marketdata.ParseFrequency(name)
	require.NoError(t, err)
	return frequency
}

func (s Segment) fromTime() time.Time { return time.Unix(s.From, 0).UTC() }

// 分块执行：一个地域占满时用另一个地域，不把调用打到超过预留并发的函数上。
func TestSeedChunksSkipFullRegions(t *testing.T) {
	b, _, _, _ := seedFixture(t, 2*time.Hour, 5)
	b.FunctionConcurrency = func(string) int { return 1 }
	provider := &regionFunctions{regions: []string{"ap-singapore", "ap-tokyo"}}
	b.Functions = func(string) FunctionProvider { return provider }
	// 新加坡已经被别的分块占满。
	require.True(t, b.acquireFunction(functionKey("crypto", "binance-spot", "ap-singapore"), 1))
	b.Refill = false
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.Equal(t, []string{"ap-tokyo"}, provider.regionsUsed, "占满的新加坡被跳过")
}

// 行情源回看有上限时，补齐深度不超过“回看上限 − 1 天”：上限按执行时刻算，目标起点不能压在上限上。
func TestSeedDepthStaysInsideTheSourceLookback(t *testing.T) {
	b, _, _, _ := seedFixture(t, 2*time.Hour)
	b.Seed.Depth = func(context.Context, string, string, string) (time.Duration, error) { return 30 * 24 * time.Hour, nil }
	b.Seed.Lookback = func(market marketfetch.PlanMarket, frequency string) (time.Duration, bool, error) {
		require.Equal(t, "crypto", market.MarketID)
		require.Equal(t, "1m", frequency)
		return 3 * 24 * time.Hour, true, nil
	}
	require.NoError(t, b.SeedTick(context.Background(), "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.Equal(t, seed.EffectiveFrom.Add(-2*24*time.Hour), seed.TargetFrom, "回看 3 天，留 1 天余量")

	// 回看不到 1 天余量：不补。
	b2, _, _, _ := seedFixture(t, 2*time.Hour)
	b2.Seed.Lookback = func(marketfetch.PlanMarket, string) (time.Duration, bool, error) { return 12 * time.Hour, true, nil }
	require.NoError(t, b2.SeedTick(context.Background(), "crypto"))
	b2.Wait()
	require.Equal(t, store.SeedDone, seedOf(t, b2).Status)
}

// 补齐跑得久、回看窗口在执行时已经越过分块起点：越界的部分截掉不补，整块越界的按成功结束、不调用执行端，都不算失败分块。
func TestSeedChunksBeyondTheSourceLookbackAreTrimmed(t *testing.T) {
	b, invoker, rows, base := seedFixture(t, 2*time.Hour, 25, 16, 15, 14, 13, 12, 5)
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status)
	views, err := b.SeedViews(ctx, "crypto", true)
	require.NoError(t, err)
	require.Equal(t, 3, views[0].TotalChunks)

	// 拼完作业之后回看窗口的起点移到生效点前 14 分钟（含 seedWindowMargin）。
	window := base.Add(-14 * time.Minute)
	lookback := b.now().Sub(window) + seedWindowMargin
	b.Seed.Lookback = func(marketfetch.PlanMarket, string) (time.Duration, bool, error) { return lookback, true, nil }
	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.NoError(t, b.SeedTick(ctx, "crypto"))

	require.Len(t, invoker.events, 2, "整块越界的那块不调用执行端")
	starts := map[string]bool{}
	for _, event := range invoker.events {
		item := event["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
		starts[item["start_time"].(string)] = true
	}
	require.True(t, starts[window.Format(time.RFC3339)], "跨窗口的那块从窗口起点取")
	seed = seedOf(t, b)
	require.Equal(t, store.SeedDone, seed.Status)
	require.Empty(t, seed.Note, "没有失败分块")
	views, err = b.SeedViews(ctx, "crypto", false)
	require.NoError(t, err)
	require.Zero(t, views[0].FailedChunks)
	rows.mu.Lock()
	defer rows.mu.Unlock()
	for _, minute := range []int{25, 16, 15} {
		require.True(t, rows.missing["BTC-USDT"][base.Add(-time.Duration(minute)*time.Minute).Unix()], "回看够不着的 %d 分钟前那根不补", minute)
	}
	require.False(t, rows.missing["BTC-USDT"][base.Add(-14*time.Minute).Unix()])
	require.False(t, rows.missing["BTC-USDT"][base.Add(-5*time.Minute).Unix()])
}

// 多作业失败重试原子性：一个补齐有多个作业且全部分块都已失败，若其中任一作业的状态尚未被 Tick 改完（仍为 running），
// 绝不能先重试另一个已 failed 的作业；必须等全部失败作业落定后再在单事务内一起重试并标记 Retried，防止竞态与重复重试。
func TestSeedMultiJobRetryWaitsUntilAllFailedJobsFinishAtomically(t *testing.T) {
	b, invoker, rows, base := seedFixture(t, 2*time.Hour, 5)
	rows.mu.Lock()
	rows.missing["ETH-USDT"][base.Add(-6*time.Minute).Unix()] = true
	rows.mu.Unlock()
	b.Seed.SubjectsPerJob = 1 // 2 个标的拆成 2 个作业
	invoker.fail = true
	ctx := context.Background()

	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status)
	require.Len(t, seed.JobIDs, 2, "2 个标的应拆成 2 个补齐作业")

	// 让两个作业的分块全部跑完并失败；只给第 1 个作业写回 failed、第 2 个保持 running，模拟 Tick 尚未收尾第 2 个作业的竞态窗口。
	step(t, b, maxChunkAttempts+1) // 补齐分块失败后退回重试，第 maxChunkAttempts+1 次认领才记失败
	require.NoError(t, b.Store.SetJobStatus(ctx, seed.JobIDs[0], store.BackfillFailed, "1 chunks failed"))
	require.NoError(t, b.Store.SetJobStatus(ctx, seed.JobIDs[1], store.BackfillRunning, ""))
	status1, err := b.Status(ctx, seed.JobIDs[1])
	require.NoError(t, err)
	require.Equal(t, store.BackfillRunning, status1.Job.Status, "第 2 个作业仍为 running")
	require.Equal(t, 1, status1.Counts[store.BackfillFailed])

	// 竞态触发：SeedTick 看到两个作业分块都失败了，但第 2 个作业仍是 running -> 必须整体回滚，第 1 个作业不能被提前重试。
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	status0, err := b.Status(ctx, seed.JobIDs[0])
	require.NoError(t, err)
	require.Equal(t, store.BackfillFailed, status0.Job.Status, "部分作业未收尾时，已 failed 的作业绝不能被提前重置")
	require.Equal(t, 1, status0.Counts[store.BackfillFailed])
	require.False(t, seedOf(t, b).Retried, "未重试时 Retried 保持 false")

	// 第 2 个作业也被 Tick 标记为 failed 后，并发调用多次 SeedTick：两个作业原子一起重置为 pending 且 Retried=true。
	require.NoError(t, b.Tick(ctx, "crypto"))
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = b.SeedTick(ctx, "crypto")
		}()
	}
	wg.Wait()

	seed = seedOf(t, b)
	require.True(t, seed.Retried, "所有失败作业落定后原子置 Retried=true")
	for _, jobID := range seed.JobIDs {
		st, stErr := b.Status(ctx, jobID)
		require.NoError(t, stErr)
		require.Equal(t, store.BackfillQueued, st.Job.Status)
		require.Equal(t, 1, st.Counts[store.BackfillQueued])
	}

	// 重试这一次后再次失败：不再二次重试，直接收尾为 SeedDone。
	step(t, b, maxChunkAttempts+1) // 补齐分块失败后退回重试，第 maxChunkAttempts+1 次认领才记失败
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	seed = seedOf(t, b)
	require.Equal(t, store.SeedDone, seed.Status)
	require.Contains(t, seed.Note, "2 个分块失败（已重试）")
}

// 越界空分块（整块早于行情源回看上限、未调用执行端写入任何数据）不得误写 backfill_notices；
// 只有真正执行并补写的分块才写 backfill_notices。
func TestSeedOutOfLookbackChunkDoesNotWriteBackfillNotice(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	const slot = 5 * time.Minute
	now := time.Now().UTC().Add(slot).Truncate(slot).Add(3 * time.Minute)
	base := now.Add(-2*time.Hour - 3*time.Minute)
	options := fetchplan.PlanOptions{SpaceID: "crypto", Markets: map[string][]string{"spot": {"ap-nanjing"}}, DefaultLatenessS: 15, Fetch: marketfetch.PlanFetch{Concurrency: 5}}
	desired, err := fetchplan.BuildDesiredState(options, []fetchplan.TaskGroup{{
		Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds", Frequency: "1m",
		Subjects: []string{"BTC-USDT"},
	}}, nil)
	require.NoError(t, err)
	content, _, _, err := fetchplan.BuildPlanContent(nil, nil, desired, fetchplan.PlanTiming{Now: base})
	require.NoError(t, err)
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	record, err := db.FetchPlans().Create(ctx, "crypto", string(raw), "{}")
	require.NoError(t, err)
	require.NoError(t, db.FetchPlans().Update(ctx, record.ID, store.FetchPlanApplied, "{}", "", appliedTimeline("crypto", string(raw))...))

	rows := &fakeRows{missing: map[string]map[int64]bool{"BTC-USDT": {
		base.Add(-25 * time.Minute).Unix(): true, // 整块越界
		base.Add(-5 * time.Minute).Unix():  true, // 在回看窗口内，真实补写
	}}}
	checker := &Checker{Timeline: db.SeriesTimeline(), Rows: rows, Absences: db.Backfill(), Now: func() time.Time { return now }}
	invoker := &healingInvoker{rows: rows}
	b := &Backfiller{
		Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{}, Invoker: invoker, BaseCtx: ctx, Now: func() time.Time { return now },
		Functions: func(string) FunctionProvider { return fakeFunctions{} },
		Seed: SeedOptions{
			Enabled: true,
			Depth:   func(context.Context, string, string, string) (time.Duration, error) { return 30 * time.Minute, nil },
		},
	}

	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	// 拼完作业后回看窗口起点收窄到 base-10m，使 base-25m 那块整块越界。
	window := base.Add(-10 * time.Minute)
	lookback := b.now().Sub(window) + seedWindowMargin
	b.Seed.Lookback = func(marketfetch.PlanMarket, string) (time.Duration, bool, error) { return lookback, true, nil }

	require.NoError(t, b.Tick(ctx, "crypto"))
	b.Wait()
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.NoError(t, b.SeedTick(ctx, "crypto"))

	require.Len(t, invoker.events, 1, "只调用执行端补写未越界的 1 块")
	notices, err := db.Resample().UnsealedNotices(ctx, 100)
	require.NoError(t, err)
	require.Len(t, notices, 1, "越界空分块不得写 backfill_notices，只有真实补写的 1 块有通知")
	require.Equal(t, base.Add(-5*time.Minute).UTC(), notices[0].Start.UTC())
}

// 同一空间多个数据集并发历史补齐时，补齐名额按最少在途数均衡分配给各数据集，避免先建作业的数据集饿死另一个；
// 某数据集待认领分块耗尽时，多余名额自动转给仍有待认领分块的数据集。
func TestSeedDistributesSlotsFairlyAcrossDatasets(t *testing.T) {
	b, _, _, base := seedFixture(t, 2*time.Hour)
	ctx := context.Background()
	b.Refill = false
	b.Seed.Slots = func(context.Context, string) int { return 4 }

	// 阻塞式 Invoker：每次调用进入后发信号并等待放行，确保核对在途分布时不会提前结束。
	entered := make(chan string, 16)
	release := make(chan struct{})
	b.Invoker = &funcInvoker{fn: func(_ context.Context, _ string, _ string, event map[string]any) (marketfetch.InvocationResult, error) {
		data := event["data"].(map[string]any)
		entered <- data["dataset_id"].(string)
		<-release
		return marketfetch.InvocationResult{Result: map[string]any{"success": true}}, nil
	}}
	// 为 ds_a、ds_b 提供有效时间线，保证 chunkPlan 通过。
	b.Checker.Timeline = staticTimeline{
		makeTimelineEntry("crypto", "ds_a", base.Unix(), "BTC-USDT"),
		makeTimelineEntry("crypto", "ds_b", base.Unix(), "BTC-USDT"),
	}

	makeChunks := func(jobID, datasetID string, n int) []store.BackfillChunk {
		chunks := make([]store.BackfillChunk, 0, n)
		for i := range n {
			from := base.Add(-time.Duration(n-i) * time.Minute)
			chunks = append(chunks, store.BackfillChunk{
				DatasetID: datasetID, Frequency: "1m", SubjectID: "BTC-USDT",
				From: from, To: from.Add(time.Minute),
				ChunkID: chunkID(jobID, datasetID, "1m", "BTC-USDT", from),
			})
		}
		return chunks
	}
	// ds_a 建在前面且有 6 块，ds_b 建在后面且有 3 块；名额 4 个时第一轮应各分 2 块。
	require.NoError(t, b.Store.CreateJob(ctx, store.BackfillJob{
		JobID: "seed-a", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds_a", Frequency: "1m", From: base.Add(-10 * time.Minute), To: base,
	}, makeChunks("seed-a", "ds_a", 6)))
	require.NoError(t, b.Store.CreateJob(ctx, store.BackfillJob{
		JobID: "seed-b", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds_b", Frequency: "1m", From: base.Add(-10 * time.Minute), To: base,
	}, makeChunks("seed-b", "ds_b", 3)))

	waitEntered := func(n int) map[string]int {
		seen := map[string]int{}
		for range n {
			select {
			case ds := <-entered:
				seen[ds]++
			case <-time.After(5 * time.Second):
				t.Fatalf("等待 %d 个分块进入执行超时，已收到 %v", n, seen)
			}
		}
		return seen
	}

	require.NoError(t, b.Tick(ctx, "crypto"))
	require.Equal(t, map[string]int{"ds_a": 2, "ds_b": 2}, waitEntered(4), "第一轮 4 个名额应在两个数据集之间均分")

	inFlight, err := b.Store.InFlightChunksByJob(ctx, []string{"seed-a", "seed-b"})
	require.NoError(t, err)
	require.Equal(t, 2, inFlight["seed-a"])
	require.Equal(t, 2, inFlight["seed-b"])

	close(release)
	b.Wait()

	// 第二轮：ds_b 只剩 1 块，ds_a 还剩 4 块；4 个名额应分给 ds_b 1 块、ds_a 3 块（多余名额自动转给 ds_a）。
	release = make(chan struct{})
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.Equal(t, map[string]int{"ds_a": 3, "ds_b": 1}, waitEntered(4), "ds_b 余量不足时多余名额应自动转给 ds_a")

	close(release)
	b.Wait()
}

type funcInvoker struct {
	fn func(ctx context.Context, spaceID, functionName string, event map[string]any) (marketfetch.InvocationResult, error)
}

func (f *funcInvoker) Invoke(ctx context.Context, spaceID, functionName string, event map[string]any) (marketfetch.InvocationResult, error) {
	return f.fn(ctx, spaceID, functionName, event)
}

// 补齐分块遇到行情源偶发失败（断连、超时）时退回重试，不等全部结束后的整体重试，也不把分块记失败。
func TestSeedChunkRequeuedOnTransientFunctionFailure(t *testing.T) {
	b, invoker, _, _ := seedFixture(t, 2*time.Hour, 5)
	invoker.fail = true
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	step(t, b, 2)
	seed := seedOf(t, b)
	status, err := b.Status(ctx, seed.JobIDs[0])
	require.NoError(t, err)
	require.Zero(t, status.Counts[store.BackfillFailed], "偶发失败不记失败")

	invoker.mu.Lock()
	invoker.fail = false
	invoker.mu.Unlock()
	step(t, b, 2)
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	seed = seedOf(t, b)
	require.Equal(t, store.SeedDone, seed.Status)
	require.False(t, seed.Retried, "分块自己重试成功，不需要整体重试")
	require.Empty(t, seed.Note)
}

// 验证 SupportsArbitraryRange=false + MaxLookback=16d（新浪美股 5m 口径）下：
//   - 首次历史回填 SeedTick 自动把 365 天保留期深度收敛至 15 天（16d - 24h）；
//   - AutoScan 与 Catchup 在停机/暂停超过 16 天（如 25 天前）后自动把扫描与追赶起点收敛至可取窗口（留出 autoLookbackMargin 排队与复查余量）；
//   - 已建好的 auto / catchup 分块在排队或复查期间滑出回看窗口后，runChunk 动态裁剪头部或整块无通知成功结束，绝不死循环报 ErrHistoryOutOfRange；
//   - 同空间并存有界日内数据集、无界日线数据集与已停用历史数据集时，Catchup 按活跃 (dataset_id, frequency) 独立裁剪起点，互不干扰。
func TestBounded16DayLookbackConvergesSeedAutoScanAndCatchup(t *testing.T) {
	ctx := context.Background()
	const lookback16d = 16 * 24 * time.Hour

	// 1. SeedTick 深度收敛至 15 天（16d - seedLookbackMargin）。
	bSeed, _, _, effective := seedFixture(t, 30*time.Minute)
	bSeed.Seed.Depth = func(context.Context, string, string, string) (time.Duration, error) {
		return 365 * 24 * time.Hour, nil
	}
	bSeed.Seed.Lookback = func(marketfetch.PlanMarket, string) (time.Duration, bool, error) {
		return lookback16d, true, nil
	}
	require.NoError(t, bSeed.SeedTick(ctx, "crypto"))
	bSeed.Wait()
	seed := seedOf(t, bSeed)
	wantTarget := alignUp("crypto", mustFrequency(t, "1m"), effective.Add(-(lookback16d - seedLookbackMargin)))
	require.Equal(t, wantTarget, seed.TargetFrom, "首次补历史深度应自动收敛至 16d - 1d = 15d")

	// 2. AutoScan 与 Catchup 在落后 25 天时自动收敛起点至 16d 可取窗口（含 autoLookbackMargin），不产生早于 16d 的越界分块。
	bLag, invokerLag, rowsLag, baseLag := newBackfillFixtureAged(t, "", 25*24*time.Hour)
	now := baseLag.Add(25*24*time.Hour + 3*time.Minute) // 落在 5m 槽 +180s（>= autoScanOffset 150s）
	bLag.Now = func() time.Time { return now }
	bLag.Seed.Lookback = func(marketfetch.PlanMarket, string) (time.Duration, bool, error) {
		return lookback16d, true, nil
	}
	earliest, ok := bLag.datasetLookbackStart(ctx, "crypto", "ds", "1m", autoLookbackMargin)
	require.True(t, ok)

	// 在 24 天前（不可达历史）和可取窗口起点各制造一个缺口：AutoScan 应跳过 24 天前，直接从可取窗口起点建作业。
	rowsLag.mu.Lock()
	rowsLag.missing["BTC-USDT"] = map[int64]bool{
		now.Add(-24 * 24 * time.Hour).Truncate(time.Minute).Unix(): true,
		earliest.Add(10 * time.Minute).Unix():                      true,
	}
	rowsLag.mu.Unlock()

	require.NoError(t, bLag.Store.SetWatermark(ctx, "crypto", "ds", "1m", now.Add(-24*24*time.Hour).Truncate(time.Minute)))
	require.NoError(t, bLag.AutoScan(ctx, "crypto"))
	activeJobs, err := bLag.Store.ActiveJobs(ctx, "crypto")
	require.NoError(t, err)
	require.Len(t, activeJobs, 1)
	require.False(t, activeJobs[0].From.Before(earliest), "AutoScan 起点必须收敛至 16 天回看窗口（含排队余量）内：%s < %s", activeJobs[0].From, earliest)

	// 3. 验证 auto 与 catchup 分块在排队/复查延迟后滑出回看窗口时的动态裁剪（[P0-3] 回归）：
	// 推进时钟使刚才建好的 auto 分块 [earliest+10m, earliest+11m) 整块滑出实时 seedWindowStart，执行 Tick 应直接成功放行且不调执行端。
	require.NoError(t, bLag.Cancel(ctx, activeJobs[0].JobID))
	slideFrom := earliest.Add(10 * time.Minute)
	straddleFrom := earliest.Add(30 * time.Minute)
	rowsLag.mu.Lock()
	rowsLag.missing["BTC-USDT"][straddleFrom.Unix()] = true
	rowsLag.missing["BTC-USDT"][straddleFrom.Add(time.Minute).Unix()] = true
	rowsLag.missing["BTC-USDT"][straddleFrom.Add(2*time.Minute).Unix()] = true
	rowsLag.mu.Unlock()
	require.NoError(t, bLag.Store.CreateJob(ctx, store.BackfillJob{
		JobID: "auto-slide-job", SpaceID: "crypto", Source: store.BackfillSourceAuto, Kind: store.BackfillKindGap,
		DatasetID: "ds", Frequency: "1m", From: slideFrom, To: straddleFrom.Add(3 * time.Minute), AdvanceWatermark: true,
	}, []store.BackfillChunk{
		{DatasetID: "ds", Frequency: "1m", SubjectID: "BTC-USDT", From: slideFrom, To: slideFrom.Add(time.Minute), ChunkID: "auto-slide-out"},
		{DatasetID: "ds", Frequency: "1m", SubjectID: "BTC-USDT", From: straddleFrom, To: straddleFrom.Add(3 * time.Minute), ChunkID: "auto-straddle"},
	}))
	// 将实时窗口起点推到 straddleFrom + 1m（使第 1 块整块越界，第 2 块前半段 1m 越界、后半段 2m 在窗口内）。
	targetWindow := straddleFrom.Add(time.Minute)
	agedNow := targetWindow.Add(lookback16d - seedWindowMargin)
	bLag.Now = func() time.Time { return agedNow }
	invokerLag.mu.Lock()
	invokerLag.events = nil
	invokerLag.mu.Unlock()

	require.NoError(t, bLag.Tick(ctx, "crypto"))
	bLag.Wait()
	require.NoError(t, bLag.Tick(ctx, "crypto"))
	slideStatus, err := bLag.Status(ctx, "auto-slide-job")
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, slideStatus.Job.Status)
	require.Equal(t, 2, slideStatus.Counts[store.BackfillSucceeded])
	require.Len(t, invokerLag.events, 1, "整块滑出回看窗口的 auto 分块不调用执行端，跨边界分块裁剪后正常补写")
	calledItem := invokerLag.events[0]["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
	require.Equal(t, targetWindow.Format(time.RFC3339), calledItem["start_time"].(string))

	// 4. Catchup 在全空间有界且可取 16 天窗口内无缺口时，即使更早历史有不可达缺口也直接判定追平。
	bLag.Now = func() time.Time { return now }
	rowsLag.mu.Lock()
	rowsLag.missing["BTC-USDT"] = map[int64]bool{
		now.Add(-24 * 24 * time.Hour).Truncate(time.Minute).Unix(): true,
	}
	rowsLag.mu.Unlock()
	state, err := bLag.Catchup(ctx, "crypto", now.Add(-25*24*time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, state.CaughtUp(), "可取 16 天窗口内无缺口时，即使 24 天前有不可达缺口也应直接判定追平")
	require.Zero(t, state.Missing)
}

// 同一空间混合并存「活跃有界日内数据集（ds_5m）」「活跃无界日线/小时线数据集（ds_1h）」与「已停采非活跃数据集（ds_stopped）」时，
// Catchup 按活跃 (dataset_id, frequency) 各自的有界回看上限独立裁剪检查起点（[P1-1] 回归）：
//   - 有界 ds_5m 跳过回看窗口外的旧缺口、只追赶窗口内缺口；
//   - 无界 ds_1h 不受 ds_5m 影响、也不会反过来令 ds_5m 的有界裁剪失效，照常追赶更早缺口；
//   - 已停采的 ds_stopped 不参与追赶起点计算。
func TestCatchupMixedBoundedUnboundedAndStoppedDatasetsClipIndependently(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	now := time.Now().UTC().Add(time.Hour).Truncate(time.Hour).Add(30 * time.Minute)
	base := now.Add(-12 * time.Hour)
	options := fetchplan.PlanOptions{SpaceID: "crypto", Markets: map[string][]string{"spot": {"ap-nanjing"}}, DefaultLatenessS: 15, Fetch: marketfetch.PlanFetch{Concurrency: 5}}
	desired, err := fetchplan.BuildDesiredState(options, []fetchplan.TaskGroup{
		{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_5m", Frequency: "5m", Subjects: []string{"SUB-5M"}},
		{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_1h", Frequency: "1h", Subjects: []string{"SUB-1H"}},
		{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_stopped", Frequency: "5m", Subjects: []string{"SUB-STOP"}},
	}, nil)
	require.NoError(t, err)
	content, _, _, err := fetchplan.BuildPlanContent(nil, nil, desired, fetchplan.PlanTiming{Now: base})
	require.NoError(t, err)
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	record, err := db.FetchPlans().Create(ctx, "crypto", string(raw), "{}")
	require.NoError(t, err)
	timelineEntries := appliedTimeline("crypto", string(raw))
	// 为 ds_stopped 追加一条停采时间线记录（EffectiveFrom = now - 8h，空 Series 表示停采）。
	timelineEntries = append(timelineEntries, store.SeriesTimelineEntry{
		SpaceID: "crypto", DatasetID: "ds_stopped", Frequency: "5m", EffectiveFrom: now.Add(-8 * time.Hour).Unix(),
	})
	require.NoError(t, db.FetchPlans().Update(ctx, record.ID, store.FetchPlanApplied, "{}", "", timelineEntries...))

	// ds_5m 回看上限 4 小时（扣掉 autoLookbackMargin=1h 后从 now-3h 起可取）：
	//   - now - 10h 的缺口在 ds_5m 可取窗口外，必须被裁掉；
	//   - now - 2h 的缺口在 ds_5m 可取窗口内，必须被检出；
	// ds_1h 无回看上限：
	//   - now - 10h（对齐整点）的缺口必须照常被检出！
	oldHour := now.Add(-10 * time.Hour).Truncate(time.Hour)
	recent5m := now.Add(-2 * time.Hour).Truncate(5 * time.Minute)
	rows := &fakeRows{missing: map[string]map[int64]bool{
		"SUB-5M":   {oldHour.Unix(): true, recent5m.Unix(): true},
		"SUB-1H":   {oldHour.Unix(): true},
		"SUB-STOP": {oldHour.Unix(): true},
	}}
	checker := &Checker{Timeline: db.SeriesTimeline(), Rows: rows, Absences: db.Backfill(), Now: func() time.Time { return now }}
	b := &Backfiller{
		Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{gone: map[string]bool{"ds_stopped": true}},
		Invoker: &healingInvoker{rows: rows}, BaseCtx: ctx, Now: func() time.Time { return now },
		Functions: func(string) FunctionProvider { return fakeFunctions{} },
		Seed: SeedOptions{
			Lookback: func(_ marketfetch.PlanMarket, frequency string) (time.Duration, bool, error) {
				if frequency == "5m" {
					return 4 * time.Hour, true, nil
				}
				return 0, false, nil
			},
		},
	}

	state, err := b.Catchup(ctx, "crypto", now.Add(-11*time.Hour), now.Add(-time.Hour))
	require.NoError(t, err)
	require.Equal(t, 2, state.Missing, "应只包含 ds_5m 窗口内 1 根 + ds_1h 较早 1 根，共 2 根")
	require.NotEmpty(t, state.JobID)
	_, chunks, err := b.Store.GetJob(ctx, state.JobID)
	require.NoError(t, err)
	require.Len(t, chunks, 2)
	gotByDataset := map[string]time.Time{}
	for _, chunk := range chunks {
		gotByDataset[chunk.DatasetID] = chunk.From.UTC()
	}
	require.Equal(t, recent5m, gotByDataset["ds_5m"], "有界 ds_5m 必须跳过 10 小时前的越界缺口，仅补 2 小时前缺口")
	require.Equal(t, oldHour, gotByDataset["ds_1h"], "无界 ds_1h 必须照常补 10 小时前的缺口")

	// 若某个无界数据集查询路由瞬时报错，Catchup 必须返回错误，绝不能误判 allBounded=true 跳过无界数据集的历史缺口。
	errRoute := errors.New("transient route db error")
	b.Routes = errOnDatasetRoutes{inner: b.Routes, failDataset: "ds_1h", err: errRoute}
	_, err = b.Catchup(ctx, "crypto", now.Add(-11*time.Hour), now.Add(-time.Hour))
	require.ErrorIs(t, err, errRoute)

	// 停采但任务尚未删除（仍存在 BackfillRoute、只是时间线在 now-8h 截断与 [now-11h, now-1h) 有交集）的数据集：
	//   - 若为有界 5m，必须被 catchupDatasetStarts 裁剪到回看窗口内，绝不因 !timeline.Active 跳过裁剪而卡死追赶；
	//   - 若全空间只有有界活跃 ds_5m + 无界但已停采未删任务的数据集，不得把 since 盲目推进到 ds_5m 的回看起点而漏补该数据集历史缺口。
	require.NoError(t, b.Cancel(ctx, state.JobID))
	t.Run("stopped_not_deleted_dataset_respects_overlap_and_lookback", func(t *testing.T) {
		// 1) 空间中 ds_stopped（5m 有界）已停采但任务未删除，且仅在 10 小时前（回看窗口外）有缺口：
		//    必须裁剪掉越界缺口，直接判定追平（绝不无限提交越界作业）。
		rowsStoppedBounded := &fakeRows{missing: map[string]map[int64]bool{
			"SUB-STOP": {oldHour.Unix(): true},
		}}
		bBounded := &Backfiller{
			Checker: &Checker{Timeline: db.SeriesTimeline(), Rows: rowsStoppedBounded, Absences: db.Backfill(), Now: func() time.Time { return now }},
			Store:   db.Backfill(),
			Routes:  fakeRoutes{gone: map[string]bool{"ds_5m": true, "ds_1h": true}},
			Invoker: &healingInvoker{rows: rowsStoppedBounded}, BaseCtx: ctx, Now: func() time.Time { return now },
			Functions: func(string) FunctionProvider { return fakeFunctions{} },
			Seed: SeedOptions{
				Lookback: func(_ marketfetch.PlanMarket, frequency string) (time.Duration, bool, error) {
					if frequency == "5m" {
						return 4 * time.Hour, true, nil
					}
					return 0, false, nil
				},
			},
		}
		stBounded, err := bBounded.Catchup(ctx, "crypto", now.Add(-11*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, stBounded.CaughtUp(), "已停采但任务未删的有界数据集越界缺口必须被裁剪，不得陷入追赶死循环")
		require.Zero(t, stBounded.Missing)

		// 2) 若 ds_stopped 属于无界源，而活跃的 ds_5m 为有界源，Catchup 不得把全局 since 推进到 ds_5m 起点而漏掉 ds_stopped 历史段缺口。
		rowsStoppedUnbounded := &fakeRows{missing: map[string]map[int64]bool{
			"SUB-STOP": {oldHour.Unix(): true},
		}}
		bUnbounded := &Backfiller{
			Checker: &Checker{Timeline: db.SeriesTimeline(), Rows: rowsStoppedUnbounded, Absences: db.Backfill(), Now: func() time.Time { return now }},
			Store:   db.Backfill(),
			Routes: perDatasetMarketRoutes{
				markets: map[string]marketfetch.PlanMarket{
					"ds_5m":      {MarketID: "stockus", Provider: "sina", SourceID: "stockus_sina_http", MarketType: "equity"},
					"ds_stopped": {MarketID: "crypto", Provider: "binance", SourceID: "binance", MarketType: "spot"},
				},
			},
			Invoker:   &healingInvoker{rows: rowsStoppedUnbounded},
			BaseCtx:   ctx,
			Now:       func() time.Time { return now },
			Functions: func(string) FunctionProvider { return fakeFunctions{} },
			Seed: SeedOptions{
				Lookback: func(m marketfetch.PlanMarket, _ string) (time.Duration, bool, error) {
					if m.Provider == "sina" {
						return 4 * time.Hour, true, nil
					}
					return 0, false, nil
				},
			},
		}
		stUnbounded, err := bUnbounded.Catchup(ctx, "crypto", now.Add(-11*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)
		require.Equal(t, 1, stUnbounded.Missing, "已停采但任务未删的无界数据集历史段缺口不得被活跃有界数据集跳掉")
	})

	// 首段生效时间晚于追赶终点 to 的数据集：Checker.Check 会通过 extendEarliestSegments 前移最早段检查已有历史，
	// catchupDatasetStarts 必须同样纳入（按 len(segments) > 0 而不是原始区间重叠过滤），避免有界数据集漏裁或无界数据集被跳过。
	t.Run("first_segment_after_catchup_to_matches_extendEarliestSegments", func(t *testing.T) {
		dbAfter, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector-after.db")})
		require.NoError(t, err)
		require.NoError(t, dbAfter.ApplySchema(schema.AllSQL()))
		t.Cleanup(func() { _ = dbAfter.Close() })

		// 两个数据集的首段生效时间均为 now - 30m，晚于追赶终点 to = now - 1h。
		lateBase := now.Add(-35 * time.Minute)
		lateDesired, err := fetchplan.BuildDesiredState(options, []fetchplan.TaskGroup{
			{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_late_5m", Frequency: "5m", Subjects: []string{"SUB-LATE-5M"}},
			{Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot", DatasetID: "ds_late_1h", Frequency: "1h", Subjects: []string{"SUB-LATE-1H"}},
		}, nil)
		require.NoError(t, err)
		lateContent, _, _, err := fetchplan.BuildPlanContent(nil, nil, lateDesired, fetchplan.PlanTiming{Now: lateBase})
		require.NoError(t, err)
		lateRaw, err := json.Marshal(lateContent)
		require.NoError(t, err)
		recAfter, err := dbAfter.FetchPlans().Create(ctx, "crypto", string(lateRaw), "{}")
		require.NoError(t, err)
		lateEntries := appliedTimeline("crypto", string(lateRaw))
		for i := range lateEntries {
			require.Greater(t, lateEntries[i].EffectiveFrom, now.Add(-time.Hour).Unix(), "测试夹具首段生效点须晚于追赶终点 to")
		}
		require.NoError(t, dbAfter.FetchPlans().Update(ctx, recAfter.ID, store.FetchPlanApplied, "{}", "", lateEntries...))

		// 1) 有界 ds_late_5m 在窗口外（10h 前）有旧缺口且更早已有数据让 extendEarliestSegments 生效：必须被裁剪判追平。
		rowsLateBounded := &fakeRows{
			missing: map[string]map[int64]bool{"SUB-LATE-5M": {oldHour.Unix(): true}},
		}
		bLateBounded := &Backfiller{
			Checker: &Checker{Timeline: dbAfter.SeriesTimeline(), Rows: rowsLateBounded, Absences: dbAfter.Backfill(), Now: func() time.Time { return now }},
			Store:   dbAfter.Backfill(),
			Routes:  fakeRoutes{gone: map[string]bool{"ds_late_1h": true}},
			Invoker: &healingInvoker{rows: rowsLateBounded}, BaseCtx: ctx, Now: func() time.Time { return now },
			Functions: func(string) FunctionProvider { return fakeFunctions{} },
			Seed: SeedOptions{
				Lookback: func(_ marketfetch.PlanMarket, frequency string) (time.Duration, bool, error) {
					if frequency == "5m" {
						return 4 * time.Hour, true, nil
					}
					return 0, false, nil
				},
			},
		}
		stLateBounded, err := bLateBounded.Catchup(ctx, "crypto", now.Add(-11*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)
		require.True(t, stLateBounded.CaughtUp(), "首段晚于 to 的有界数据集同样必须被裁剪，不得反复提交越界作业")

		// 2) 同时存在有界 ds_late_5m 与无界 ds_late_1h：无界 ds_late_1h 的 10h 前缺口不得被漏掉。
		rowsLateMixed := &fakeRows{
			missing: map[string]map[int64]bool{
				"SUB-LATE-5M": {oldHour.Unix(): true},
				"SUB-LATE-1H": {oldHour.Unix(): true},
			},
		}
		bLateMixed := &Backfiller{
			Checker: &Checker{Timeline: dbAfter.SeriesTimeline(), Rows: rowsLateMixed, Absences: dbAfter.Backfill(), Now: func() time.Time { return now }},
			Store:   dbAfter.Backfill(),
			Routes:  fakeRoutes{},
			Invoker: &healingInvoker{rows: rowsLateMixed}, BaseCtx: ctx, Now: func() time.Time { return now },
			Functions: func(string) FunctionProvider { return fakeFunctions{} },
			Seed: SeedOptions{
				Lookback: func(_ marketfetch.PlanMarket, frequency string) (time.Duration, bool, error) {
					if frequency == "5m" {
						return 4 * time.Hour, true, nil
					}
					return 0, false, nil
				},
			},
		}
		stLateMixed, err := bLateMixed.Catchup(ctx, "crypto", now.Add(-11*time.Hour), now.Add(-time.Hour))
		require.NoError(t, err)
		require.Equal(t, 1, stLateMixed.Missing, "首段晚于 to 的无界数据集旧缺口不得被同空间有界数据集跳掉")
	})
}

type perDatasetMarketRoutes struct {
	markets map[string]marketfetch.PlanMarket
}

func (r perDatasetMarketRoutes) BackfillRoute(_ context.Context, _, datasetID, frequency string) (*marketfetch.Plan, bool, error) {
	m, ok := r.markets[datasetID]
	if !ok {
		return nil, false, nil
	}
	return &marketfetch.Plan{
		V:        1,
		Fetch:    marketfetch.PlanFetch{Concurrency: 1},
		Market:   m,
		Datasets: []marketfetch.PlanDataset{{DatasetID: datasetID, Frequency: frequency}},
	}, true, nil
}

type errOnDatasetRoutes struct {
	inner       RouteSource
	failDataset string
	err         error
}

func (r errOnDatasetRoutes) BackfillRoute(ctx context.Context, spaceID, datasetID, frequency string) (*marketfetch.Plan, bool, error) {
	if datasetID == r.failDataset {
		return nil, false, r.err
	}
	return r.inner.BackfillRoute(ctx, spaceID, datasetID, frequency)
}
