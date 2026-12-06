package klinecheck

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/mooyang-code/moox/packages/seriesset"
	"github.com/stretchr/testify/require"
)

// A 股日线的完整性检查与补采分块：应有的时间点只有交易日的日期键（交易日期的 UTC 零点），周末与节假日不算；
// 交易日 D 的日线要过了 D+1 日 00:00 UTC 加允许迟到时间才应有；连续缺失的交易日合并成一段（不按周末拆开），
// 一年的日线一个标的只有一个分块。
func TestStockDailyCheckExpectsTradingDaysAndMergesAcrossWeekends(t *testing.T) {
	day := func(month time.Month, d int) time.Time { return time.Date(2026, month, d, 0, 0, 0, 0, time.UTC) }
	content := &fetchplan.FetchPlanContent{Datasets: map[string]*fetchplan.PlanDataset{}, Functions: map[string]*fetchplan.PlanFunctionChange{}}
	change := &fetchplan.PlanDataset{Action: fetchplan.PlanActionAppend, Register: true, Timeline: true, P: day(1, 5).Unix()}
	change.DatasetID, change.Frequency, change.LatenessS, change.Hash = "ds", "1d", 90, "hash:600519.XSHG"
	change.Series = append(change.Series, seriesOf("600519.XSHG"))
	content.Datasets["ds|1d"] = change
	records := []*store.FetchPlanRecord{{ID: 1, SpaceID: "stockcn", Status: store.FetchPlanApplied, Plan: mustJSON(content), Progress: "{}"}}

	now := day(11, 11).Add(5 * time.Minute) // 北京时间 11-11 08:05：11-10 的日线已到期
	rows := &fakeRows{missing: map[string]map[int64]bool{"600519.XSHG": {}}}
	checker := &Checker{Timeline: fakePlans{records}, Rows: rows, Now: func() time.Time { return now }, Calendar: markets.TradingBar}

	// 09-28～10-12 跨国庆：交易日只有 09-28、09-29、09-30、10-08、10-09、10-12（10-01～10-07 休市，10-10、10-11 是周末）。
	holiday, err := checker.Check(context.Background(), Request{SpaceID: "stockcn", From: day(9, 28), To: day(10, 13), AssumeMissing: true})
	require.NoError(t, err)
	require.Equal(t, 6, holiday.Expected)
	require.Len(t, holiday.Gaps, 1, "跨节假日不拆段")
	require.Equal(t, day(9, 28), holiday.Gaps[0].From)
	require.Equal(t, day(10, 13), holiday.Gaps[0].To)
	require.Equal(t, 6, holiday.Gaps[0].Missing)

	// 读行的检查：只缺 11-06（周五）与 11-09（周一），合并成一段；起点落在周六时从周一算起。
	rows.missing["600519.XSHG"][day(11, 6).Unix()] = true
	rows.missing["600519.XSHG"][day(11, 9).Unix()] = true
	read, err := checker.Check(context.Background(), Request{SpaceID: "stockcn", From: day(10, 31), To: day(11, 12)})
	require.NoError(t, err)
	require.Equal(t, 7, read.Expected, "11-02～11-06、11-09、11-10；11-11 的日线要到 11-12 00:00 UTC 才到期")
	require.Len(t, read.Gaps, 1)
	require.Equal(t, day(11, 6), read.Gaps[0].From)
	require.Equal(t, day(11, 10), read.Gaps[0].To)
	require.Equal(t, 2, read.Gaps[0].Missing)

	// 到期之前不算应有：11-10 23:00 UTC 时 11-10 的日线还没到期。
	now = day(11, 10).Add(23 * time.Hour)
	early, err := checker.Check(context.Background(), Request{SpaceID: "stockcn", From: day(11, 9), To: day(11, 12), AssumeMissing: true})
	require.NoError(t, err)
	require.Equal(t, 1, early.Expected, "只有 11-09")

	// 补最近一年：一个标的一段缺口、一个分块。
	now = day(11, 11).Add(5 * time.Minute)
	year, err := checker.Check(context.Background(), Request{SpaceID: "stockcn", From: time.Date(2025, 11, 11, 0, 0, 0, 0, time.UTC), To: day(11, 11), AssumeMissing: true})
	require.NoError(t, err)
	require.Len(t, year.Gaps, 1)
	require.Greater(t, year.Expected, 235)
	require.Less(t, year.Expected, 250)
}

// 手动补采跨一千多个交易日的日线：检查按每段至多 MaxChunkBars 根应有的 K 线截好缺口，一个缺口一个分块，
// 每块起点都是交易日的日期键（不按墙上天数切到周末），应有根数不超过单块上限。
func TestSubmitSplitsLongStockDailyGapOnTradingDays(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	from := time.Date(2021, 1, 4, 0, 0, 0, 0, time.UTC)
	timeline := staticTimeline{{
		SpaceID: "stockcn", DatasetID: "ds_1d", Frequency: "1d", EffectiveFrom: from.Unix(), LatenessS: 90,
		Series: []seriesset.Series{{SubjectID: "600519.XSHG", SeriesTag: "t"}},
	}}
	now := time.Date(2026, 11, 11, 0, 5, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	checker := &Checker{Timeline: timeline, Rows: &fakeRows{}, Absences: db.Backfill(), Calendar: markets.TradingBar, Now: clock}
	b := &Backfiller{Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{}, Now: clock}

	jobID, count, err := b.Submit(ctx, JobRequest{SpaceID: "stockcn", DatasetID: "ds_1d", From: from, To: time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC), Force: true}, store.BackfillSourceManual)
	require.NoError(t, err)
	require.Equal(t, 2, count, "将近 1400 个交易日拆成两块")
	_, chunks, err := db.Backfill().GetJob(ctx, jobID)
	require.NoError(t, err)
	require.Len(t, chunks, 2)
	for _, chunk := range chunks {
		require.NotEqual(t, time.Saturday, chunk.From.Weekday())
		require.NotEqual(t, time.Sunday, chunk.From.Weekday())
		require.LessOrEqual(t, b.chunkBars("stockcn", chunk), MaxChunkBars)
	}
	require.False(t, chunks[1].From.Before(chunks[0].To), "两块不重叠")
	require.Equal(t, MaxChunkBars, b.chunkBars("stockcn", chunks[0]))
}

// 日线实时采集失败的那一天：到期（北京时间次日 08:00）加允许迟到之后的第一轮自动扫描就发现缺口、建自动补采作业，
// 不再多等一个周期（到再下一天 08:00 之后）。
func TestAutoScanCoversADailyBarAtTheFirstScanAfterItIsDue(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	monday := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	tuesday := monday.Add(24 * time.Hour)
	timeline := staticTimeline{{
		SpaceID: "stockcn", DatasetID: "ds_1d", Frequency: "1d", EffectiveFrom: monday.Unix(), LatenessS: 90,
		Series: []seriesset.Series{{SubjectID: "600519.XSHG", SeriesTag: "t"}},
	}}
	// 11-10（周二）的日线实时没写进去；之前的已巡检过。
	rows := &fakeRows{missing: map[string]map[int64]bool{"600519.XSHG": {tuesday.Unix(): true}}}
	require.NoError(t, db.Backfill().SetWatermark(ctx, "stockcn", "ds_1d", "1d", tuesday))
	now := tuesday.Add(24*time.Hour + 2*time.Minute + 30*time.Second) // 11-11 00:02:30Z，北京时间 08:02:30
	clock := func() time.Time { return now }
	checker := &Checker{Timeline: timeline, Rows: rows, Absences: db.Backfill(), Calendar: markets.TradingBar, Now: clock}
	b := &Backfiller{Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{}, Now: clock}

	require.NoError(t, b.AutoScan(ctx, "stockcn"))
	jobs, err := db.Backfill().ActiveJobs(ctx, "stockcn")
	require.NoError(t, err)
	require.Len(t, jobs, 1, "到期后的第一轮扫描就发现 11-10 的缺口")
	_, chunks, err := db.Backfill().GetJob(ctx, jobs[0].JobID)
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	require.Equal(t, tuesday, chunks[0].From)
}

// 日线分块的应有根数按交易日数，与检查的 tradingBars 一致：跨国庆的 09-28～10-13 墙上 15 天、只有 6 个交易日。
// 按墙上时间数会让完成行数与补齐限速多算一半，合并分块按 1000 个交易日切时还会超过单块 1000 根的上限而失败。
func TestStockDailyChunkBarsCountTradingDays(t *testing.T) {
	from, to := time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)
	checker := &Checker{Calendar: markets.TradingBar}
	bars, _, err := checker.tradingBars("stockcn", marketdata.FrequencyDay, "1d", from, to)
	require.NoError(t, err)
	require.Equal(t, 6, bars)
	chunk := store.BackfillChunk{Frequency: "1d", From: from, To: to}
	require.Equal(t, bars, (&Backfiller{Checker: checker}).chunkBars("stockcn", chunk))
	require.Equal(t, 15, barCount(marketdata.FrequencyDay, from, to), "墙上时间 15 天")
	require.Equal(t, 15, (&Backfiller{Checker: checker}).chunkBars("crypto", chunk), "连续交易的市场每天都是交易日")
}
