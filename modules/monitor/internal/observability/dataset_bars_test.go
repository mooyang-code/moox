package observability

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/config"
	"github.com/mooyang-code/moox/modules/monitor/internal/kline"
	"github.com/mooyang-code/moox/modules/monitor/internal/marketclock"
	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/marketcalendar"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// staticInventory 是测试用的采集任务清单。
type staticInventory []kline.TaskResultInventoryEntry

func (s staticInventory) GetAllowStale(context.Context, time.Time) (kline.TaskResultInventorySnapshot, bool, error) {
	return kline.TaskResultInventorySnapshot{Entries: s}, false, nil
}

var cryptoInventory = staticInventory{{SpaceID: "crypto", MarketID: "crypto", Timezone: "UTC"}}

// 允许迟到取健康策略与采集任务声明中较大的那个，与 K 线新鲜度检查同一口径；同一数据集多个任务取最大。
func TestInventoryDeclaredLatenessTakesLargest(t *testing.T) {
	builder := Builder{Inventory: staticInventory{
		{SpaceID: "stockcn", DatasetID: "dataset_a", Frequency: "5m", AllowedLatenessSeconds: 90},
		{SpaceID: "stockcn", DatasetID: "dataset_a", Frequency: "5m", AllowedLatenessSeconds: 30},
		{SpaceID: "crypto", DatasetID: "dataset_b", Frequency: "1m"},
	}}
	declared := builder.inventoryDeclaredLateness(context.Background(), time.Now().UTC())
	require.Equal(t, 90*time.Second, declared[datasetScopeKey("stockcn", "dataset_a", "5m")])
	require.Zero(t, declared[datasetScopeKey("crypto", "dataset_b", "1m")], "没有声明的不收")

	item := datasetStatus(cst("2026-12-07", "10:00:00").UTC(),
		datasetKey{producer: "storage", spaceID: "stockcn", datasetID: "dataset_a", freq: "5m"},
		datasetValues{interval: 300, declaredLateness: 90 * time.Second},
		config.RealtimeTimeSeriesPolicy{Defaults: config.RealtimeTimeSeriesDefaults{MinuteLateness: 10 * time.Second}},
		stockSpaceClock(t, fakeStockDays{from: "2026-12-01", through: "2026-12-31"}))
	require.Equal(t, int64(90), item.LatenessLimitSeconds, "页面「允许迟到」要用任务声明的 90 秒，不是分钟级默认的 10 秒")
}

var shanghaiZone = time.FixedZone("Asia/Shanghai", 8*60*60)

// fakeStockDays 覆盖 [from, through]：周一至周五交易，holidays 休市。
type fakeStockDays struct {
	from, through string
	holidays      map[string]bool
}

func (d fakeStockDays) Status(date marketcalendar.CivilDate) (marketcalendar.CoverageStatus, error) {
	value := date.String()
	if value < d.from || value > d.through {
		return marketcalendar.OutOfCoverage, errors.New("out of coverage")
	}
	weekday := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC).Weekday()
	if d.holidays[value] || weekday == time.Saturday || weekday == time.Sunday {
		return marketcalendar.NonTradingDay, nil
	}
	return marketcalendar.TradingDay, nil
}

func stockSpaceClock(t *testing.T, days fakeStockDays) spaceClock {
	t.Helper()
	clock, err := marketclock.NewExchangeClock(days, shanghaiZone, []string{"09:30-11:30", "13:00-15:00"})
	require.NoError(t, err)
	return spaceClock{clock: clock}
}

func cst(day, clock string) time.Time {
	value, err := time.ParseInLocation("2006-01-02 15:04:05", day+" "+clock, shanghaiZone)
	if err != nil {
		panic(err)
	}
	return value
}

// healthyRun 是生产者刚正常运行过、最新一根 data_time 为 output、写完时刻为 arrival 的数据集；arrival 为零表示没上报到达时间。
func healthyRun(now, output, arrival time.Time) datasetValues {
	value := datasetValues{
		interval: 60, inventory: float64(now.Unix()), lastRun: float64(now.Unix()), lastSuccess: float64(now.Unix()),
		output: float64(output.Unix()),
	}
	if !arrival.IsZero() {
		value.arrival = float64(arrival.Unix())
	}
	return value
}

// 2026-10-16 是周五，10-19 是周一；国庆 10-01～10-07 休市（10-03、10-04 是周末）。
var stockDays = fakeStockDays{from: "2026-09-01", through: "2026-12-31", holidays: map[string]bool{"2026-10-01": true, "2026-10-02": true, "2026-10-05": true, "2026-10-06": true, "2026-10-07": true}}

var stockKey = datasetKey{producer: "storage", spaceID: "stockcn", datasetID: "dataset_stockcn_kline_1m", freq: "1m"}

func TestStockMinuteDelayDuringLunchBreak(t *testing.T) {
	clock := stockSpaceClock(t, stockDays)
	lastMorningBar := cst("2026-10-16", "11:29:00")

	// 准时：11:29 那根（11:30 收线）11:30:05 到，延迟 5 秒；12:10 再看仍是 5 秒，不随当前时间增长。
	onTime := datasetStatus(cst("2026-10-16", "12:10:00"), stockKey, healthyRun(cst("2026-10-16", "12:10:00"), lastMorningBar, cst("2026-10-16", "11:30:05")), testRealtimePolicy(), clock)
	require.Equal(t, "healthy", onTime.Status, onTime.Reason)
	require.True(t, onTime.DelayKnown)
	require.EqualValues(t, 5, onTime.DelaySeconds)
	require.Zero(t, onTime.WaitingBars, "午休没有应收而未到的根")
	require.True(t, onTime.LatestBarClose.Equal(cst("2026-10-16", "11:30:00")))

	// 迟到但已到：12:10 才到，延迟 40 分钟；当前状态正常（不告警），这个延迟一直保留到下一根到达。
	late := datasetStatus(cst("2026-10-16", "12:10:30"), stockKey, healthyRun(cst("2026-10-16", "12:10:30"), lastMorningBar, cst("2026-10-16", "12:10:00")), testRealtimePolicy(), clock)
	require.Equal(t, "healthy", late.Status, late.Reason)
	require.EqualValues(t, 40*60, late.DelaySeconds)
	require.Greater(t, late.DelaySeconds, late.LatenessLimitSeconds, "延迟超过允许迟到，由页面标成迟到")
	afternoon := datasetStatus(cst("2026-10-16", "12:59:00"), stockKey, healthyRun(cst("2026-10-16", "12:59:00"), lastMorningBar, cst("2026-10-16", "12:10:00")), testRealtimePolicy(), clock)
	require.EqualValues(t, 40*60, afternoon.DelaySeconds, "下一根到达前延迟保持不变")
}

func TestStockMinuteWaitingAfterTheAfternoonOpen(t *testing.T) {
	clock := stockSpaceClock(t, stockDays)
	lastMorningBar := cst("2026-10-16", "11:29:00")
	arrival := cst("2026-10-16", "11:30:05")

	// 13:00:30：下午第一根还没收线，应收的仍是上午最后一根，已到，不需要“开盘预热”跳过。
	early := datasetStatus(cst("2026-10-16", "13:00:30"), stockKey, healthyRun(cst("2026-10-16", "13:00:30"), lastMorningBar, arrival), testRealtimePolicy(), clock)
	require.Equal(t, "healthy", early.Status, early.Reason)
	require.Zero(t, early.WaitingBars)

	// 13:01:20：13:00 那根 13:01 收线还没到——等待中 20 秒，没超过允许迟到，状态仍正常。
	waiting := datasetStatus(cst("2026-10-16", "13:01:20"), stockKey, healthyRun(cst("2026-10-16", "13:01:20"), lastMorningBar, arrival), testRealtimePolicy(), clock)
	require.Equal(t, "healthy", waiting.Status, waiting.Reason)
	require.Equal(t, 1, waiting.WaitingBars)
	require.EqualValues(t, 20, waiting.OverdueSeconds)
	require.True(t, waiting.WaitingSince.Equal(cst("2026-10-16", "13:01:00")))
	require.EqualValues(t, 5, waiting.DelaySeconds, "上一根的延迟照常保留")

	// 13:25：下午的根一直没到，最早那根 13:01 收线已等 24 分钟，超过允许迟到 10 分钟，判为过期。
	stale := datasetStatus(cst("2026-10-16", "13:25:00"), stockKey, healthyRun(cst("2026-10-16", "13:25:00"), lastMorningBar, arrival), testRealtimePolicy(), clock)
	require.Equal(t, "stale", stale.Status)
	require.Equal(t, 25, stale.WaitingBars)
	require.EqualValues(t, 24*60, stale.OverdueSeconds)
	require.True(t, strings.HasPrefix(stale.Reason, "等待中："), stale.Reason)
}

func TestStockMinuteBeforeMondayOpenAndAfterHoliday(t *testing.T) {
	clock := stockSpaceClock(t, stockDays)
	friday := cst("2026-10-16", "14:59:00")
	monday := datasetStatus(cst("2026-10-19", "09:00:00"), stockKey, healthyRun(cst("2026-10-19", "09:00:00"), friday, cst("2026-10-16", "15:00:03")), testRealtimePolicy(), clock)
	require.Equal(t, "healthy", monday.Status, monday.Reason)
	require.Zero(t, monday.WaitingBars, "周一开盘前应收的是上周五最后一根")
	require.EqualValues(t, 3, monday.DelaySeconds)

	beforeHoliday := cst("2026-09-30", "14:59:00")
	holiday := datasetStatus(cst("2026-10-05", "10:00:00"), stockKey, healthyRun(cst("2026-10-05", "10:00:00"), beforeHoliday, cst("2026-09-30", "15:00:02")), testRealtimePolicy(), clock)
	require.Equal(t, "healthy", holiday.Status, holiday.Reason)
	require.Zero(t, holiday.WaitingBars, "节假日不把休市当成缺失")
}

func TestStockCalendarCoverageIsReportedNotGuessed(t *testing.T) {
	clock := stockSpaceClock(t, fakeStockDays{from: "2026-09-01", through: "2026-10-16"})
	now := cst("2026-10-19", "10:00:00")
	got := datasetStatus(now, stockKey, healthyRun(now, cst("2026-10-16", "14:59:00"), cst("2026-10-16", "15:00:03")), testRealtimePolicy(), clock)
	require.Equal(t, "unknown", got.Status)
	require.True(t, strings.HasPrefix(got.ClockIssue, "日历未覆盖"), got.ClockIssue)
	require.Equal(t, got.ClockIssue, got.Reason)
}

func TestCryptoDelayStates(t *testing.T) {
	key := datasetKey{producer: "storage", spaceID: "crypto", datasetID: "dataset_crypto_kline_1m", freq: "1m"}
	now := time.Date(2026, 10, 16, 6, 10, 30, 0, time.UTC)
	bar := time.Date(2026, 10, 16, 6, 9, 0, 0, time.UTC)

	onTime := datasetStatus(now, key, healthyRun(now, bar, bar.Add(time.Minute+5*time.Second)), testRealtimePolicy(), cryptoClock)
	require.Equal(t, "healthy", onTime.Status, onTime.Reason)
	require.EqualValues(t, 5, onTime.DelaySeconds)
	require.Zero(t, onTime.WaitingBars)

	unknownArrival := datasetStatus(now, key, healthyRun(now, bar, time.Time{}), testRealtimePolicy(), cryptoClock)
	require.False(t, unknownArrival.DelayKnown, "生产者没上报到达时间时不推算延迟")

	stalled := datasetStatus(now, key, healthyRun(now, bar.Add(-20*time.Minute), time.Time{}), testRealtimePolicy(), cryptoClock)
	require.Equal(t, "stale", stalled.Status)
	require.Equal(t, 20, stalled.WaitingBars)
	require.EqualValues(t, (19*time.Minute + 30*time.Second).Seconds(), stalled.OverdueSeconds)
}

func TestSpaceClocksPreferTheExchangeCalendar(t *testing.T) {
	builder := Builder{Inventory: staticInventory{
		{SpaceID: "stockcn", MarketID: "stockcn", Timezone: "Asia/Shanghai"},
		{SpaceID: "stockcn", MarketID: "stockcn", CalendarID: "cn_stock", Timezone: "Asia/Shanghai", Sessions: []string{"09:30-11:30", "13:00-15:00"}},
		{SpaceID: "crypto", MarketID: "crypto", Timezone: "UTC"},
	}}
	clocks := builder.spaceClocks(t.Context(), time.Now())
	require.NoError(t, clocks["stockcn"].err)
	require.NoError(t, clocks["crypto"].err)
	_, missing := clocks["mooxsys"]
	require.False(t, missing, "没有采集任务的空间不按交易日历判断")
	// 没有交易日历的空间（mooxsys 系统数据）不判断到达延迟，也不给提示。
	now := time.Date(2026, 10, 16, 8, 0, 30, 0, time.UTC)
	system := datasetStatus(now, datasetKey{producer: "storage_view", spaceID: "mooxsys", datasetID: "view_mooxsys_host_resource", freq: "1m"},
		healthyRun(now, now.Add(-time.Minute), now), testRealtimePolicy(), spaceClock{err: marketclock.ErrNoTradingCalendar})
	require.Equal(t, "healthy", system.Status)
	require.Empty(t, system.ClockIssue)
	require.False(t, system.DelayKnown)
	require.Zero(t, system.WaitingBars)
	require.Empty(t, (Builder{}).spaceClocks(t.Context(), time.Now()))
}

// 生产者每 30 秒上报一次（整分与半分对齐）：预期 K 线收线后，要等生产者下一次上报才知道它到没到。
// 已晚多久按当前时间算；上报那一刻它已晚超过允许迟到仍没有，才判为过期。
func TestExpectedBarIsJudgedByTheProducerReport(t *testing.T) {
	key := datasetKey{producer: "storage", spaceID: "crypto", datasetID: "dataset_crypto_kline_1m", freq: "1m"}
	policy := testRealtimePolicy()
	policy.Defaults.MinuteLateness = 30 * time.Second
	at := func(clock string) time.Time {
		value, err := time.Parse("2006-01-02 15:04:05.000", "2026-10-16 "+clock)
		require.NoError(t, err)
		return value
	}
	latest := at("18:54:00.000") // 18:55 收线，18:55:01 写完
	run := func(now, reportedAt time.Time) DatasetFrequencyStatus {
		value := healthyRun(now, latest, at("18:55:01.000"))
		value.reportedAt, value.confirmedAt = reportedAt, reportedAt
		return datasetStatus(now, key, value, policy, cryptoClock)
	}

	// 18:55:40：应收的就是 18:54 那根，已到，预期 K 线与最新 K 线相同。
	arrived := run(at("18:55:40.000"), at("18:55:30.002"))
	require.Equal(t, "healthy", arrived.Status, arrived.Reason)
	require.True(t, arrived.ExpectedBarAt.Equal(latest))
	require.True(t, arrived.ExpectedBarClose.Equal(at("18:55:00.000")))
	require.Zero(t, arrived.WaitingBars)

	// 18:56:25：预期 K 线变成 18:55 那根（18:56 收线），18:56:00.002 的上报里还没有它，已晚 25 秒，在允许迟到之内。
	waiting := run(at("18:56:25.000"), at("18:56:00.002"))
	require.Equal(t, "healthy", waiting.Status, waiting.Reason)
	require.False(t, waiting.LateConfirmed)
	require.True(t, waiting.ExpectedBarAt.Equal(at("18:55:00.000")))
	require.Equal(t, 1, waiting.WaitingBars)
	require.True(t, waiting.WaitingSince.Equal(at("18:56:00.000")))
	require.EqualValues(t, 25, waiting.OverdueSeconds)
	require.EqualValues(t, 1, waiting.DelaySeconds, "上一根的延迟照常保留")

	// 18:56:30.500：已晚 30.5 秒超过允许迟到，但 18:56:30 那次上报还没处理到（最近一次仍是 18:56:00），不能判过期——
	// 它可能早已写完，只是还没上报。
	beforeReport := run(at("18:56:30.500"), at("18:56:00.002"))
	require.Equal(t, "healthy", beforeReport.Status, beforeReport.Reason)
	require.EqualValues(t, 30, beforeReport.OverdueSeconds)
	require.False(t, beforeReport.LateConfirmed)

	// 超过 1 分钟没有新上报（漏报或停止上报）：不能再按上报时刻判断，按当前时间算，已晚 45 秒判过期。
	missed := run(at("18:56:45.000"), at("18:55:30.002"))
	require.Equal(t, "stale", missed.Status)
	require.True(t, missed.LateConfirmed)

	// 18:56:30.002 的上报里仍没有：确认时已晚 30.002 秒，超过允许迟到 30 秒，判为过期并告警。
	stale := run(at("18:56:31.000"), at("18:56:30.002"))
	require.Equal(t, "stale", stale.Status)
	require.True(t, stale.LateConfirmed)
	require.True(t, strings.HasPrefix(stale.Reason, "等待中：10-17 02:56 收线的那根已晚 31 秒 仍未到（缺 1 根，允许迟到 30 秒）"), stale.Reason)

	// 继续没到：18:56 那根也已收线，预期 K 线跟着前进，缺 2 根，已晚从最早缺的那根算。
	later := run(at("18:57:05.000"), at("18:57:00.002"))
	require.Equal(t, "stale", later.Status)
	require.Equal(t, 2, later.WaitingBars)
	require.True(t, later.ExpectedBarAt.Equal(at("18:56:00.000")))
	require.EqualValues(t, 65, later.OverdueSeconds)

	// 生产者时钟比 Monitor 快：上报时刻晚于当前时间时按当前时间算。
	require.Equal(t, "stale", run(at("18:57:05.000"), at("18:57:30.000")).Status)
}

// 没有产出时也给出预期 K 线；无法按交易日历判断时不给。
func TestExpectedBarWithoutOutputAndWithoutCalendar(t *testing.T) {
	key := datasetKey{producer: "storage", spaceID: "crypto", datasetID: "dataset_crypto_kline_1h", freq: "1h"}
	now := time.Date(2026, 10, 16, 18, 56, 0, 0, time.UTC)
	empty := datasetStatus(now, key, healthyRun(now, time.Time{}, time.Time{}), testRealtimePolicy(), cryptoClock)
	require.True(t, empty.ExpectedBarAt.Equal(time.Date(2026, 10, 16, 17, 0, 0, 0, time.UTC)), "18:56 应收的 1h 是 17:00 那根")
	require.True(t, empty.ExpectedBarClose.Equal(time.Date(2026, 10, 16, 18, 0, 0, 0, time.UTC)))
	require.Zero(t, empty.WaitingBars)

	system := datasetStatus(now, key, healthyRun(now, now.Add(-2*time.Hour), now), testRealtimePolicy(), spaceClock{err: marketclock.ErrNoTradingCalendar})
	require.True(t, system.ExpectedBarAt.IsZero())
	require.True(t, system.ExpectedBarClose.IsZero())
}

func TestConfirmedUntilUsesTheEarliestReportingInstance(t *testing.T) {
	base := time.Date(2026, 10, 16, 18, 56, 0, 0, time.UTC)
	fresh := func(offset time.Duration) datasetValues {
		return datasetValues{reportedAt: base.Add(offset), confirmedAt: base.Add(offset)}
	}
	stopped := datasetValues{reportedAt: base.Add(-10 * time.Minute), confirmedAt: base.Add(-10 * time.Minute), reporterStale: true}

	// 两个实例都在上报：最新一根取最大值，要到较早上报的那个实例也上报过才能确认未到。
	require.True(t, confirmedUntil(fresh(20*time.Second), fresh(5*time.Second)).Equal(base.Add(5*time.Second)))
	require.True(t, confirmedUntil(fresh(5*time.Second), fresh(20*time.Second)).Equal(base.Add(5*time.Second)))
	// 已停止上报的实例不拖住确认，先并入哪个都一样。
	require.True(t, confirmedUntil(fresh(0), stopped).Equal(base))
	require.True(t, confirmedUntil(stopped, fresh(0)).Equal(base))
	// 没有上报时间的实例不参与。
	require.True(t, confirmedUntil(fresh(0), datasetValues{}).Equal(base))
	require.True(t, confirmedUntil(datasetValues{}, fresh(0)).Equal(base))
}

// 交易所市场休市时生产者不运行：午休、收盘后、非交易日不按连续时间判运行、成功停滞；开盘后有等待中的 K 线时照常判。
func TestStockSessionBreaksDoNotReportRunStale(t *testing.T) {
	clock := stockSpaceClock(t, stockDays)
	key := datasetKey{producer: "collector", spaceID: "stockcn", datasetID: "dataset_stock_5m", freq: "5m"}
	lastRun := cst("2026-10-16", "11:30:05")
	value := datasetValues{
		interval: 300, lastRun: float64(lastRun.Unix()), lastSuccess: float64(lastRun.Unix()),
		output: float64(cst("2026-10-16", "11:25:00").Unix()), arrival: float64(lastRun.Unix()),
	}
	at := func(now time.Time) DatasetFrequencyStatus {
		value.inventory = float64(now.Unix())
		return datasetStatus(now, key, value, testRealtimePolicy(), clock)
	}

	lunch := at(cst("2026-10-16", "12:50:00"))
	require.Equal(t, "healthy", lunch.Status, lunch.Reason)
	require.Zero(t, lunch.WaitingBars)

	// 13:05:30：下午第一根刚收线、还没到，生产者最近一次运行仍是 11:30，不能立刻判停滞。
	open := at(cst("2026-10-16", "13:05:30"))
	require.Equal(t, 1, open.WaitingBars)
	require.Equal(t, "healthy", open.Status, open.Reason)

	// 13:20：13:00、13:05… 已收线却没到，从 13:05 起算超过 10 分 30 秒，判为运行停滞。
	afternoon := at(cst("2026-10-16", "13:20:00"))
	require.Equal(t, "stale", afternoon.Status)
	require.Equal(t, "run stale", afternoon.Reason)

	// 周五收盘后到周一开盘前都不报停滞。
	value.lastRun, value.lastSuccess = float64(cst("2026-10-16", "15:00:05").Unix()), float64(cst("2026-10-16", "15:00:05").Unix())
	value.output, value.arrival = float64(cst("2026-10-16", "14:55:00").Unix()), float64(cst("2026-10-16", "15:00:05").Unix())
	for _, now := range []time.Time{cst("2026-10-16", "18:00:00"), cst("2026-10-18", "10:00:00"), cst("2026-10-19", "09:29:00")} {
		weekend := at(now)
		require.Equal(t, "healthy", weekend.Status, "%s %s", now, weekend.Reason)
	}

	// 周一 09:35:30：第一根刚收线，最近一次运行是上周五 15:00，同样不判停滞。
	mondayOpen := at(cst("2026-10-19", "09:35:30"))
	require.Equal(t, 1, mondayOpen.WaitingBars)
	require.Equal(t, "healthy", mondayOpen.Status, mondayOpen.Reason)
	mondayStopped := at(cst("2026-10-19", "09:50:00"))
	require.Equal(t, "stale", mondayStopped.Status)
	require.Equal(t, "run stale", mondayStopped.Reason)

	// 全天交易的市场不受影响：同样的空档照常判运行停滞。
	cryptoKey := datasetKey{producer: "collector", spaceID: "crypto", datasetID: "dataset_crypto_5m", freq: "5m"}
	now := cst("2026-10-18", "10:00:00")
	value.inventory = float64(now.Unix())
	crypto := datasetStatus(now, cryptoKey, value, testRealtimePolicy(), spaceClock{clock: marketclock.ContinuousClock()})
	require.Equal(t, "stale", crypto.Status)
}

// 收盘后启用的 A 股采集数据集：生产者登记时记了一次空运行、还没有任何输出。整夜和开盘前不报停滞，
// 开盘后一直没有写入时从第一根应到时间起算照常判出来。
func TestStockDatasetRegisteredAfterCloseWaitsForTheNextSession(t *testing.T) {
	clock := stockSpaceClock(t, stockDays)
	key := datasetKey{producer: "collector", spaceID: "stockcn", datasetID: "dataset_stock_5m", freq: "5m"}
	registered := cst("2026-10-16", "20:00:00")
	value := datasetValues{interval: 300, lastRun: float64(registered.Unix()), lastSuccess: float64(registered.Unix())}
	at := func(now time.Time) DatasetFrequencyStatus {
		value.inventory = float64(now.Unix())
		return datasetStatus(now, key, value, testRealtimePolicy(), clock)
	}
	for _, now := range []time.Time{cst("2026-10-16", "23:00:00"), cst("2026-10-18", "12:00:00"), cst("2026-10-19", "09:30:00"), cst("2026-10-19", "09:35:30")} {
		item := at(now)
		require.Equal(t, "healthy", item.Status, "%s %s", now, item.Reason)
	}
	stopped := at(cst("2026-10-19", "09:50:00"))
	require.Equal(t, "stale", stopped.Status)
	require.Equal(t, "run stale", stopped.Reason)
	require.Equal(t, 4, stopped.WaitingBars, "09:30～09:45 四根已收线")
}

// 生产者在跑但每期都失败（结果一根都没写进来）：最近运行逐期前移，最近成功停在登记时刻。等待根数从最近一次成功往后数，
// 开盘十来分钟内就报出来，不会因为“刚运行过”而整天显示正常。
func TestStockDatasetFailingEveryPeriodIsReported(t *testing.T) {
	clock := stockSpaceClock(t, stockDays)
	key := datasetKey{producer: "factor", spaceID: "stockcn", datasetID: "dataset_factor_stock_5m", freq: "5m"}
	registered := cst("2026-10-16", "20:00:00")
	now := cst("2026-10-19", "09:51:00")
	value := datasetValues{interval: 300, lastRun: float64(cst("2026-10-19", "09:50:05").Unix()), lastSuccess: float64(registered.Unix()), inventory: float64(now.Unix())}
	item := datasetStatus(now, key, value, testRealtimePolicy(), clock)
	require.NotEqual(t, "healthy", item.Status, item.Reason)
	require.Equal(t, 4, item.WaitingBars, "09:30～09:45 四根已收线、都没写进来")
}

// 因子任务预热中：每期都是 partial（按设计），产出水位不推进、最近成功停在登记时刻。午休、隔夜仍走休市豁免，不报停滞。
func TestStockDatasetWarmingAcrossBreaksStaysHealthy(t *testing.T) {
	clock := stockSpaceClock(t, stockDays)
	key := datasetKey{producer: "factor", spaceID: "stockcn", datasetID: "dataset_factor_stock_5m", freq: "5m"}
	registered := cst("2026-10-16", "20:00:00")
	morning, afternoon := cst("2026-10-19", "11:30:05"), cst("2026-10-19", "15:00:05")
	for _, c := range []struct{ now, lastPartial time.Time }{
		{cst("2026-10-19", "11:50:00"), morning}, {cst("2026-10-19", "12:30:00"), morning},
		{cst("2026-10-19", "18:00:00"), afternoon}, {cst("2026-10-20", "09:29:00"), afternoon},
	} {
		now, lastPartial := c.now, c.lastPartial
		value := datasetValues{interval: 300, lastRun: float64(lastPartial.Unix()), lastSuccess: float64(registered.Unix()), lastPartial: float64(lastPartial.Unix()), inventory: float64(now.Unix())}
		item := datasetStatus(now, key, value, testRealtimePolicy(), clock)
		require.NotEqual(t, "stale", item.Status, "%s %s", now, item.Reason)
		require.Zero(t, item.WaitingBars, "%s 休市时没有等待中的 K 线", now)
	}
}

// 采集任务声明的市场没有在 barclock 登记时，页面提示说明是哪个市场，不显示 barclock 的报错原文；原错误仍能用 errors.Is 判断。
func TestClockIssueTextForUnregisteredMarket(t *testing.T) {
	builder := Builder{Inventory: staticInventory{{SpaceID: "nomarket", MarketID: "nomarket"}}}
	clock := builder.spaceClocks(t.Context(), time.Now())["nomarket"]
	require.ErrorIs(t, clock.err, barclock.ErrUnknownMarket)
	require.Equal(t, "市场 nomarket 没有登记，无法判断交易时段", clockIssueText(clock.err))
}

// 概览行与采集任务清单按（空间, 数据集, 周期）对上：指标标签里的 freq 和清单里的 Frequency 是同一种写法
// （K 线新鲜度检查也按这三个字段把清单对到 View 水位上），对不上时页面会退回分钟级默认值。
func TestBuildDatasetsJoinsDeclaredLatenessByScope(t *testing.T) {
	now := time.Date(2026, 8, 20, 15, 0, 0, 0, time.UTC)
	labels := `{"dataset_id":"dataset_crypto_kline_5m","freq":"5m","space_id":"crypto"}`
	query := openOverviewMetrics(t, func(db *gorm.DB) {
		seedOverviewMetric(t, db, "collector-enabled", "moox_collector_dataset_enabled", labels, 1, now)
		seedOverviewMetric(t, db, "collector-interval", "moox_collector_dataset_expected_interval_seconds", labels, 300, now)
		seedOverviewMetric(t, db, "collector-run", "moox_collector_dataset_last_run_timestamp_seconds", labels, float64(now.Unix()), now)
		seedOverviewMetric(t, db, "collector-success", "moox_collector_dataset_last_success_timestamp_seconds", labels, float64(now.Unix()), now)
	})
	builder := Builder{
		Metrics: query, Now: func() time.Time { return now },
		Policy: config.RealtimeTimeSeriesPolicy{Defaults: config.RealtimeTimeSeriesDefaults{
			RunMissedIntervals: 2, SuccessMissedIntervals: 3, MinuteLateness: 10 * time.Second, HourLateness: time.Hour,
		}},
		Inventory: staticInventory{{
			SpaceID: "crypto", MarketID: "crypto", Timezone: "UTC",
			DatasetID: "dataset_crypto_kline_5m", Frequency: "5m", AllowedLatenessSeconds: 90,
		}},
	}
	got, err := builder.Build(t.Context(), "")
	require.NoError(t, err)
	require.NotEmpty(t, got.Datasets)
	for _, item := range got.Datasets {
		require.Equal(t, int64(90), item.LatenessLimitSeconds, "行 %+v 的允许迟到应取任务声明的 90 秒", item)
	}
}

// 偏移 View 水位指标不被 parseOverviewFrequency 静默丢掉：Freq 保留完整 "1h@15m"，
// 预期收线与逾期判断均按 xx:15 计算。
func TestOverviewRetainsOffsetViewMetricsAndJudgesAtOffsetClose(t *testing.T) {
	bar0715 := time.Date(2026, 10, 16, 7, 15, 0, 0, time.UTC)
	bar0815 := time.Date(2026, 10, 16, 8, 15, 0, 0, time.UTC)
	labels := `{"dataset_id":"dataset_swap_1h_15m","freq":"1h@15m","space_id":"crypto"}`

	buildAt := func(now, watermark, arrival time.Time) DatasetFrequencyStatus {
		query := openOverviewMetrics(t, func(db *gorm.DB) {
			require.NoError(t, db.Create(&monmetrics.MetricService{
				ServiceName: "storage-view", NodeID: "storage", InstanceID: "storage-view@storage",
				BootID: "boot1", LastSeenAt: now.UnixMilli(), CreatedAt: now.UnixMilli(),
			}).Error)
			seedOverviewMetricForInstance(t, db, "view-watermark", "storage-view", "storage-view@storage", viewWatermarkMetric, labels, float64(watermark.Unix()), now)
			seedOverviewMetricForInstance(t, db, "view-arrival", "storage-view", "storage-view@storage", viewArrivalMetric, labels, float64(arrival.Unix()), now)
		})
		builder := Builder{
			Metrics: query, Now: func() time.Time { return now },
			Policy: config.DefaultRealtimeTimeSeriesPolicy(),
			Inventory: staticInventory{{
				SpaceID: "crypto", MarketID: "crypto", Timezone: "UTC",
				DatasetID: "dataset_swap_1h_15m", Frequency: "1h@15m",
			}},
		}
		got, err := builder.Build(t.Context(), "crypto")
		require.NoError(t, err)
		require.Len(t, got.Datasets, 1, "偏移 View 指标不能被 overview 静默跳过")
		return got.Datasets[0]
	}

	// 09:14:59：应收的最新一根仍是 07:15~08:15，已到，状态健康。
	beforeClose := buildAt(
		time.Date(2026, 10, 16, 9, 14, 59, 0, time.UTC),
		bar0715,
		time.Date(2026, 10, 16, 8, 15, 4, 0, time.UTC),
	)
	require.Equal(t, "storage_view", beforeClose.Producer)
	require.Equal(t, "1h@15m", beforeClose.Freq)
	require.Equal(t, "healthy", beforeClose.Status, beforeClose.Reason)
	require.EqualValues(t, 20, beforeClose.LatenessLimitSeconds)
	require.True(t, beforeClose.ExpectedBarAt.Equal(bar0715))
	require.True(t, beforeClose.ExpectedBarClose.Equal(bar0815))
	require.Zero(t, beforeClose.WaitingBars)
	require.EqualValues(t, 4, beforeClose.DelaySeconds)

	// 09:15:30：08:15~09:15 在 09:15 收线已晚 30s（大于小时级默认 20s），且 09:15:30 的上报确认未到 -> stale。
	stale := buildAt(
		time.Date(2026, 10, 16, 9, 15, 30, 0, time.UTC),
		bar0715,
		time.Date(2026, 10, 16, 8, 15, 4, 0, time.UTC),
	)
	require.Equal(t, "1h@15m", stale.Freq)
	require.Equal(t, "stale", stale.Status)
	require.True(t, stale.LateConfirmed)
	require.Equal(t, 1, stale.WaitingBars)
	require.True(t, stale.WaitingSince.Equal(time.Date(2026, 10, 16, 9, 15, 0, 0, time.UTC)))
	require.EqualValues(t, 30, stale.OverdueSeconds)
}
