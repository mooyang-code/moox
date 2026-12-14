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
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/seriesset"
	"github.com/stretchr/testify/require"
)

// A 股 1h 完整性检查：检出 01:30Z、02:30Z 两根上午缺口，不把 02:00Z/03:00Z/午休当应有 K 线；
// 应有时间点与 5m 合成 1h 使用的 barclock 桶完全一致。
func TestStockCN1hCheckDetectsMorningHalfHourGapsAndMatchesBarclock(t *testing.T) {
	day := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC) // 周一
	b1 := time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC)
	b2 := time.Date(2026, 10, 12, 2, 30, 0, 0, time.UTC)
	b3 := time.Date(2026, 10, 12, 5, 0, 0, 0, time.UTC)
	b4 := time.Date(2026, 10, 12, 6, 0, 0, 0, time.UTC)

	// 对照 barclock（现有 5m 合成 1h 数据集同一时钟）。
	clock, err := barclock.ClockFor("stockcn", time.Hour)
	require.NoError(t, err)
	buckets, err := clock.Between(day, day.Add(24*time.Hour), 10)
	require.NoError(t, err)
	require.Len(t, buckets, 4)
	require.Equal(t, []time.Time{b1, b2, b3, b4}, []time.Time{buckets[0].Start, buckets[1].Start, buckets[2].Start, buckets[3].Start})

	content := &fetchplan.FetchPlanContent{Datasets: map[string]*fetchplan.PlanDataset{}, Functions: map[string]*fetchplan.PlanFunctionChange{}}
	change := &fetchplan.PlanDataset{Action: fetchplan.PlanActionAppend, Register: true, Timeline: true, P: day.Unix()}
	change.DatasetID, change.Frequency, change.LatenessS, change.Hash = "ds_cn_1h", "1h", 90, "hash:600519.XSHG"
	change.Series = append(change.Series, seriesOf("600519.XSHG"))
	content.Datasets["ds_cn_1h|1h"] = change
	records := []*store.FetchPlanRecord{{ID: 1, SpaceID: "stockcn", Status: store.FetchPlanApplied, Plan: mustJSON(content), Progress: "{}"}}
	// 只缺上午两根 01:30Z、02:30Z；下午两根 05:00Z、06:00Z 都在。
	rows := &fakeRows{missing: map[string]map[int64]bool{
		"600519.XSHG": {b1.Unix(): true, b2.Unix(): true},
	}}
	checker := &Checker{
		Timeline: fakePlans{records}, Rows: rows,
		Now:      func() time.Time { return time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC) },
		Calendar: markets.TradingBar,
	}

	// 1. 缺上午两根时精确报 [01:30Z, 03:30Z) 缺 2 根，且不把 02:00Z/03:00Z 计入应有根数。
	res, err := checker.Check(context.Background(), Request{SpaceID: "stockcn", From: day, To: day.Add(24 * time.Hour)})
	require.NoError(t, err)
	require.Equal(t, 4, res.Expected)
	require.Equal(t, 2, res.Missing)
	require.Len(t, res.Gaps, 1)
	require.Equal(t, b1, res.Gaps[0].From)
	require.Equal(t, time.Date(2026, 10, 12, 3, 30, 0, 0, time.UTC), res.Gaps[0].To)
	require.Equal(t, 2, res.Gaps[0].Missing)

	// 2. 四根全齐时缺失为 0（绝不误报 02:00Z、03:00Z）。
	rows.missing["600519.XSHG"] = map[int64]bool{}
	res, err = checker.Check(context.Background(), Request{SpaceID: "stockcn", From: day, To: day.Add(24 * time.Hour)})
	require.NoError(t, err)
	require.Equal(t, 4, res.Expected)
	require.Equal(t, 0, res.Missing)
	require.Empty(t, res.Gaps)

	// 3. 跨午休不合并时拆成上下午两段，且 tradingBars 与 chunkBars 精确数出 4 根/日。
	allMissing, err := checker.Check(context.Background(), Request{SpaceID: "stockcn", From: day, To: day.Add(24 * time.Hour), AssumeMissing: true})
	require.NoError(t, err)
	require.Equal(t, 4, allMissing.Expected)
	require.Equal(t, 4, allMissing.Missing)
	require.Len(t, allMissing.Gaps, 2, "上下午跨午休拆成两段")
	require.Equal(t, b1, allMissing.Gaps[0].From)
	require.Equal(t, time.Date(2026, 10, 12, 3, 30, 0, 0, time.UTC), allMissing.Gaps[0].To)
	require.Equal(t, b3, allMissing.Gaps[1].From)
	require.Equal(t, time.Date(2026, 10, 12, 7, 0, 0, 0, time.UTC), allMissing.Gaps[1].To)

	bars, sessions, err := checker.tradingBars("stockcn", marketdata.FrequencyHour, "1h", day, day.Add(5*24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 20, bars, "周一至周五 5 个交易日 × 4 根 = 20 根")
	require.Equal(t, 10, sessions, "5 天 × 上下午 2 段 = 10 段")

	backfiller := &Backfiller{Checker: checker}
	fiveDayChunk := store.BackfillChunk{Frequency: "1h", From: day, To: day.Add(5 * 24 * time.Hour)}
	require.Equal(t, 20, backfiller.chunkBars("stockcn", fiveDayChunk), "合并多日分块按交易时钟数出 20 根，而不是 UTC 整点的 10 根")
	require.Equal(t, 20, (&Backfiller{Checker: &Checker{}}).chunkBars("stockcn", fiveDayChunk), "Calendar 为空时交易时段日内分块仍按内嵌交易时钟精确计数，与 expectedBars/tradingBars 一致")
	require.Equal(t, 20, (&Backfiller{}).chunkBars("stockcn", fiveDayChunk), "Checker 为空时交易时段日内分块仍按内嵌交易时钟精确计数")
}

// A 股 1h 的 AutoScan 与 Health 在午休和周末都不误报巡检落后，且收盘后立即覆盖最后一根 06:00Z。
func TestStockCN1hAutoScanAndHealthNoFalseLagAcrossLunchAndWeekend(t *testing.T) {
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	// 2026-10-16 是周五。
	friOpen := time.Date(2026, 10, 16, 1, 30, 0, 0, time.UTC)
	timeline := staticTimeline{{
		SpaceID: "stockcn", DatasetID: "ds_1h", Frequency: "1h", EffectiveFrom: friOpen.Unix(), LatenessS: 90,
		Series: []seriesset.Series{{SubjectID: "600519.XSHG", SeriesTag: "t"}},
	}}
	// 所有交易桶都有数据。
	now := time.Date(2026, 10, 16, 4, 32, 30, 0, time.UTC) // 午休：11:30 收盘后 1 小时 + 2m30s 槽
	clock := func() time.Time { return now }
	checker := &Checker{Timeline: timeline, Rows: &fakeRows{}, Absences: db.Backfill(), Calendar: markets.TradingBar, Now: clock}
	b := &Backfiller{Checker: checker, Store: db.Backfill(), Routes: fakeRoutes{}, Now: clock}

	// 1. 午休扫描：扫描终点是午休里的 UTC 整点 04:00Z，落后超过一个窗口，按 1h 追赶：首轮从 01:30Z 推进到 02:30Z，
	// 次轮从 02:25Z（向前重叠 5 分钟）推进到 03:25Z，覆盖 01:30Z 与 02:30Z 两根上午线，之后健康度滞后为 0。
	require.NoError(t, b.AutoScan(context.Background(), "stockcn"))
	mark, err := db.Backfill().Watermark(context.Background(), "stockcn", "ds_1h", "1h")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 16, 2, 30, 0, 0, time.UTC), mark)
	now = time.Date(2026, 10, 16, 4, 37, 30, 0, time.UTC)
	require.NoError(t, b.AutoScan(context.Background(), "stockcn"))
	mark, err = db.Backfill().Watermark(context.Background(), "stockcn", "ds_1h", "1h")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 16, 3, 25, 0, 0, time.UTC), mark)
	health, err := Health(context.Background(), timeline, db.Backfill(), "stockcn", now)
	require.NoError(t, err)
	require.Len(t, health, 1)
	require.Equal(t, time.Duration(0), health[0].InspectLag)
	require.Equal(t, HealthOK, health[0].Level)

	// 2. 周五 15:00 收盘后的第一轮扫描（15:02:30 CST，07:02:30Z）就覆盖最后一根 06:00Z，水位推进到 07:00Z；周六检查滞后仍为 0。
	require.NoError(t, db.Backfill().SetWatermark(context.Background(), "stockcn", "ds_1h", "1h", time.Date(2026, 10, 16, 6, 0, 0, 0, time.UTC)))
	now = time.Date(2026, 10, 16, 7, 2, 30, 0, time.UTC)
	require.NoError(t, b.AutoScan(context.Background(), "stockcn"))
	mark, err = db.Backfill().Watermark(context.Background(), "stockcn", "ds_1h", "1h")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 10, 16, 7, 0, 0, 0, time.UTC), mark)

	satNoon := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	health, err = Health(context.Background(), timeline, db.Backfill(), "stockcn", satNoon)
	require.NoError(t, err)
	require.Equal(t, time.Duration(0), health[0].InspectLag, "周末不应误报自动巡检滞后")
	require.Equal(t, HealthOK, health[0].Level)
}

// 不变性：crypto 1h、A 股 5m、A 股 1d、港股 5m、美股 5m 的 expectedBars 与 alignUp/alignDown 与改动前一致。
func TestKlineCheckInvarianceAcrossOtherMarkets(t *testing.T) {
	// 1. crypto 1h：按 UTC 整点 24 根/天。
	day := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	checker := &Checker{Now: func() time.Time { return day.Add(48 * time.Hour) }, Calendar: markets.TradingBar}
	bars, err := checker.expectedBars("crypto", marketdata.FrequencyHour, "1h", day, day.Add(24*time.Hour), 15*time.Second)
	require.NoError(t, err)
	require.Len(t, bars, 24)
	require.Equal(t, day, bars[0])
	require.Equal(t, day.Add(23*time.Hour), bars[23])

	// 2. A 股 5m：48 根/交易日，首根 01:30Z、末根 06:55Z。
	bars, err = checker.expectedBars("stockcn", marketdata.Frequency5Min, "5m", day, day.Add(24*time.Hour), 90*time.Second)
	require.NoError(t, err)
	require.Len(t, bars, 48)
	require.Equal(t, time.Date(2026, 10, 12, 1, 30, 0, 0, time.UTC), bars[0])
	require.Equal(t, time.Date(2026, 10, 12, 6, 55, 0, 0, time.UTC), bars[47])

	// 3. A 股 1d：行键仍为 UTC 零点，交易日 1 根。
	bars, err = checker.expectedBars("stockcn", marketdata.FrequencyDay, "1d", day, day.Add(24*time.Hour), 90*time.Second)
	require.NoError(t, err)
	require.Equal(t, []time.Time{day}, bars)

	// 4. 港股 5m（2026-11-12 周四，09:30-12:00 30 根 + 13:00-16:00 36 根 = 66 根）。
	hkDay := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	checker.Now = func() time.Time { return hkDay.Add(48 * time.Hour) }
	bars, err = checker.expectedBars("stockhk", marketdata.Frequency5Min, "5m", hkDay, hkDay.Add(24*time.Hour), 90*time.Second)
	require.NoError(t, err)
	require.Len(t, bars, 66)
	require.Equal(t, time.Date(2026, 11, 12, 1, 30, 0, 0, time.UTC), bars[0])
	require.Equal(t, time.Date(2026, 11, 12, 7, 55, 0, 0, time.UTC), bars[65])

	// 5. 美股 5m（2026-11-12 冬令时，14:30Z-21:00Z 共 78 根）。
	bars, err = checker.expectedBars("stockus", marketdata.Frequency5Min, "5m", hkDay, hkDay.Add(24*time.Hour), 90*time.Second)
	require.NoError(t, err)
	require.Len(t, bars, 78)
	require.Equal(t, time.Date(2026, 11, 12, 14, 30, 0, 0, time.UTC), bars[0])
	require.Equal(t, time.Date(2026, 11, 12, 20, 55, 0, 0, time.UTC), bars[77])
}
