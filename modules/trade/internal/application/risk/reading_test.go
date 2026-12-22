package risk

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/stretchr/testify/require"
)

func location(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err)
	return loc
}

func clock(t *testing.T, loc *time.Location, value string) time.Time {
	t.Helper()
	parsed, err := time.ParseInLocation("2006-01-02 15:04", value, loc)
	require.NoError(t, err)
	return parsed
}

// series 从 start 起每分钟一个点。
func series(start time.Time, equities ...string) []Point {
	points := make([]Point, len(equities))
	for i, equity := range equities {
		points[i] = Point{BucketTime: start.Add(time.Duration(i) * time.Minute).UnixMilli(), Equity: shared.MustDecimal(equity)}
	}
	return points
}

func join(groups ...[]Point) []Point {
	var points []Point
	for _, group := range groups {
		points = append(points, group...)
	}
	return points
}

func flow(at time.Time, value string) performance.CashflowSample {
	return performance.CashflowSample{OccurredAt: at.UnixMilli(), Value: shared.MustDecimal(value)}
}

type scenario struct {
	now      time.Time
	loc      *time.Location
	points   []Point
	flows    []performance.CashflowSample
	released map[risksettings.Rule]int64
	manualAt int64
}

func (s scenario) evaluate() Evaluation {
	return Evaluate(Input{
		Now: s.now, Location: s.loc, Rules: risksettings.Rules(), Points: s.points, Cashflows: s.flows,
		ReleasedAt: s.released, ManualCashflowAt: s.manualAt,
	})
}

func current(t *testing.T, result Evaluation, rule risksettings.Rule) Reading {
	t.Helper()
	readings, ok := result.Readings(rule)
	require.True(t, ok)
	require.NotNil(t, readings.Current, "%s 应当算得出来", rule)
	return *readings.Current
}

func requireValue(t *testing.T, result Evaluation, rule risksettings.Rule, want string) {
	t.Helper()
	require.Equal(t, want, current(t, result, rule).Value.String(), string(rule))
}

func breached(t *testing.T, s scenario, rule risksettings.Rule, limit string) bool {
	t.Helper()
	readings, ok := s.evaluate().Readings(rule)
	require.True(t, ok)
	return readings.Breached(shared.MustDecimal(limit), s.now)
}

func TestDailyLossBasicReadings(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	nine := clock(t, loc, "2026-12-21 09:00")
	s := scenario{now: nine.Add(90 * time.Second), loc: loc, points: join(series(day, "100", "100"), series(nine, "94", "94"))}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossRatio, "0.06")
	requireValue(t, result, risksettings.RuleDailyLossAmount, "6")
	reading := current(t, result, risksettings.RuleDailyLossRatio)
	require.Equal(t, day.UnixMilli(), reading.BaseTime)
	require.Equal(t, "100", reading.BaseEquity.String())
	require.True(t, breached(t, s, risksettings.RuleDailyLossRatio, "0.06"), "达到上限就触发")
	require.False(t, breached(t, s, risksettings.RuleDailyLossRatio, "0.061"))
	require.True(t, breached(t, s, risksettings.RuleDailyLossAmount, "6"))
}

func TestBreachNeedsTwoRecentPoints(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	nine := clock(t, loc, "2026-12-21 09:00")
	one := scenario{now: nine.Add(90 * time.Second), loc: loc, points: join(series(day, "100", "100"), series(nine, "100", "90"))}
	require.False(t, breached(t, one, risksettings.RuleDailyLossRatio, "0.05"), "单点超限不触发")
	stale := scenario{now: nine.Add(10 * time.Minute), loc: loc, points: join(series(day, "100", "100"), series(nine, "90", "90"))}
	require.False(t, breached(t, stale, risksettings.RuleDailyLossRatio, "0.05"), "两点都要在最近 3 分钟内")
}

func TestDailyLossNetsCashflows(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	nine := clock(t, loc, "2026-12-21 09:00")

	deposit := scenario{now: nine.Add(2 * time.Minute), loc: loc,
		points: join(series(day, "100", "100"), series(nine, "150", "144")),
		flows:  []performance.CashflowSample{flow(nine.Add(30*time.Second), "50")}}
	result := deposit.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "6")
	requireValue(t, result, risksettings.RuleDailyLossRatio, "0.04")

	withdraw := scenario{now: nine.Add(2 * time.Minute), loc: loc,
		points: join(series(day, "100", "100"), series(nine, "50", "50")),
		flows:  []performance.CashflowSample{flow(nine, "-50")}}
	result = withdraw.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
	requireValue(t, result, risksettings.RuleDailyLossRatio, "0")
}

// 充值或提现与补录前后相差几分钟：补录并到账后当日亏损为 0；回撤从补录 10 分钟后重新起算，不误触发。
func TestBackfilledCashflowDoesNotLookLikeLoss(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	nine := clock(t, loc, "2026-12-21 09:00")
	withdrawnFrom := func(n int) []string {
		equities := make([]string, n)
		for i := range equities {
			equities[i] = "50"
		}
		return equities
	}
	recordedAt := nine.Add(8 * time.Minute)
	for _, occurred := range []time.Time{nine, nine.Add(-5 * time.Minute), nine.Add(5 * time.Minute)} {
		points := join(series(day, "100", "100"), series(nine.Add(-10*time.Minute), "100", "100", "100", "100", "100", "100", "100", "100", "100", "100"),
			series(nine, withdrawnFrom(25)...))
		early := scenario{now: nine.Add(11 * time.Minute), loc: loc, points: points[:len(points)-13],
			flows: []performance.CashflowSample{flow(occurred, "-50")}, manualAt: recordedAt.UnixMilli()}
		result := early.evaluate()
		requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
		drawdown, _ := result.Readings(risksettings.RuleDrawdown)
		require.Nil(t, drawdown.Current, "补录 10 分钟内回撤不判断")
		require.Equal(t, recordedAt.Add(10*time.Minute).UnixMilli(), drawdown.Since)

		later := scenario{now: nine.Add(24*time.Minute + 30*time.Second), loc: loc, points: points,
			flows: []performance.CashflowSample{flow(occurred, "-50")}, manualAt: recordedAt.UnixMilli()}
		result = later.evaluate()
		requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
		requireValue(t, result, risksettings.RuleDrawdown, "0")
		require.False(t, breached(t, later, risksettings.RuleDrawdown, "0.2"))
	}
}

// 单分钟报价偏高 25% 后恢复，出现在盘中或零点，都不影响起点和最高点。
func TestSingleSpikeDoesNotMovePeakOrBase(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	noon := clock(t, loc, "2026-12-21 12:00")
	intraday := scenario{now: noon.Add(3 * time.Minute), loc: loc,
		points: join(series(day, "100", "100"), series(noon, "100", "125", "100", "100"))}
	result := intraday.evaluate()
	requireValue(t, result, risksettings.RuleDrawdown, "0")
	requireValue(t, result, risksettings.RuleDailyLossAmount, "0")

	atMidnight := scenario{now: day.Add(2 * time.Minute), loc: loc,
		points: join(series(day.Add(-2*time.Minute), "100", "100"), series(day, "125", "100", "100"))}
	result = atMidnight.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
	requireValue(t, result, risksettings.RuleDrawdown, "0")

	beforeMidnight := scenario{now: day.Add(3 * time.Minute), loc: loc,
		points: join(series(day.Add(-time.Minute), "125"), series(day.Add(time.Minute), "100", "100", "100"))}
	result = beforeMidnight.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
	requireValue(t, result, risksettings.RuleDrawdown, "0")
}

// 解除之后只看解除时刻及以后的点：降采样后也不取回解除前的高点。
func TestReleasedRuleIgnoresEarlierPeak(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	released := clock(t, loc, "2026-12-01 10:00")
	points := join(
		series(released.Add(-2*time.Hour), "120", "120"),
		series(released.Add(-time.Minute), "96"),
		series(released, "96", "96"),
		// 7 天、30 天后降采样剩下的点。
		series(released.Add(8*24*time.Hour), "96"),
		series(released.Add(31*24*time.Hour), "96", "96"),
	)
	s := scenario{now: released.Add(31*24*time.Hour + 2*time.Minute), loc: loc, points: points,
		released: map[risksettings.Rule]int64{risksettings.RuleDrawdown: released.UnixMilli()}}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDrawdown, "0")
	require.False(t, breached(t, s, risksettings.RuleDrawdown, "0.1"))

	// 没解除过时回撤是 20%。
	s.released = nil
	requireValue(t, s.evaluate(), risksettings.RuleDrawdown, "0.2")
}

func TestPeakFromConsecutiveHighPoints(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	s := scenario{now: day.Add(6 * time.Minute), loc: loc, points: series(day, "100", "120", "120", "120", "96", "96")}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDrawdown, "0.2")
	reading := current(t, result, risksettings.RuleDrawdown)
	require.Equal(t, "120", reading.BaseEquity.String(), "计算依据是最高点")
	require.True(t, breached(t, s, risksettings.RuleDrawdown, "0.2"))
}

// 从 100 亏到 −5：亏损金额 105、比例 105%、回撤 100%。
func TestWipedOutAccountReadings(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	nine := clock(t, loc, "2026-12-21 09:00")
	s := scenario{now: nine.Add(2 * time.Minute), loc: loc, points: join(series(day, "100", "100"), series(nine, "-5", "-5"))}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "105")
	requireValue(t, result, risksettings.RuleDailyLossRatio, "1.05")
	requireValue(t, result, risksettings.RuleDrawdown, "1")
	require.True(t, breached(t, s, risksettings.RuleDrawdown, "0.5"))
}

// 移出全部成员（结构性现金流记了转出），权益为 0：不算亏损。
func TestEmptiedAccountIsNotALoss(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	nine := clock(t, loc, "2026-12-21 09:00")
	s := scenario{now: nine.Add(2 * time.Minute), loc: loc,
		points: join(series(day, "100", "100"), series(nine, "0", "0")),
		flows:  []performance.CashflowSample{flow(nine, "-100")}}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
	requireValue(t, result, risksettings.RuleDrawdown, "0")
}

// 当天新建的组合从第一个点起算。
func TestNewAccountStartsFromFirstPoint(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	two := clock(t, loc, "2026-12-21 14:00")
	s := scenario{now: two.Add(3 * time.Minute), loc: loc, points: series(two, "100", "100", "90", "90")}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossRatio, "0.1")
	require.Equal(t, two.UnixMilli(), current(t, result, risksettings.RuleDailyLossRatio).BaseTime)
	requireValue(t, result, risksettings.RuleDrawdown, "0.1")
}

func TestDayStartAcrossZonesAndWeekends(t *testing.T) {
	shanghai := location(t, "Asia/Shanghai")
	newYork := location(t, "America/New_York")
	require.Equal(t, clock(t, shanghai, "2026-12-21 00:00").UnixMilli(), DayStart(clock(t, shanghai, "2026-12-21 23:59"), shanghai))
	require.Equal(t, clock(t, shanghai, "2026-12-22 00:00").UnixMilli(), DayStart(clock(t, shanghai, "2026-12-22 00:00"), shanghai))
	// 美股夏令时切换日：零点仍在切换之前的偏移上。
	require.Equal(t, time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC).UnixMilli(), DayStart(clock(t, newYork, "2026-03-08 12:00"), newYork))
	require.Equal(t, time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC).UnixMilli(), DayStart(clock(t, newYork, "2026-11-01 12:00"), newYork))

	// 周末没有点时，周一的起点是周五收盘的最后一个点。
	friday := clock(t, newYork, "2026-12-18 16:00")
	monday := clock(t, newYork, "2026-12-21 09:30")
	s := scenario{now: monday.Add(2 * time.Minute), loc: newYork, points: join(series(friday, "100"), series(monday, "95", "95"))}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "5")
	require.Equal(t, friday.UnixMilli(), current(t, result, risksettings.RuleDailyLossAmount).BaseTime)
}

// 解除后从解除时刻起算；还没有新点时本轮不判断。
func TestDailyLossAfterRelease(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	released := clock(t, loc, "2026-12-21 10:00")
	releasedAt := map[risksettings.Rule]int64{risksettings.RuleDailyLossRatio: released.UnixMilli()}
	before := join(series(day, "100", "100"), series(released.Add(-2*time.Minute), "90", "90"))
	waiting := scenario{now: released, loc: loc, points: before, released: releasedAt}
	readings, _ := waiting.evaluate().Readings(risksettings.RuleDailyLossRatio)
	require.Nil(t, readings.Current)
	require.Equal(t, released.UnixMilli(), readings.Since)

	after := scenario{now: released.Add(3 * time.Minute), loc: loc,
		points: join(before, series(released, "90", "90", "81", "81")), released: releasedAt}
	result := after.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossRatio, "0.1")
	require.Equal(t, released.UnixMilli(), current(t, result, risksettings.RuleDailyLossRatio).BaseTime)
	// 只解除了比例规则：金额规则仍从零点算。
	requireValue(t, result, risksettings.RuleDailyLossAmount, "19")
}

// 当日零点的点和最新点的降级标记分开给出：长期降级与当天新出现要能区分。
func TestDegradedFlags(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	longDegraded := series(day, "100", "100", "90", "90")
	for i := range longDegraded {
		longDegraded[i].Degraded = true
	}
	result := scenario{now: day.Add(3 * time.Minute), loc: loc, points: longDegraded}.evaluate()
	require.True(t, result.DayStartDegraded)
	require.True(t, result.Latest.Degraded)

	today := series(day, "100", "100", "90", "90")
	today[3].Degraded = true
	result = scenario{now: day.Add(3 * time.Minute), loc: loc, points: today}.evaluate()
	require.False(t, result.DayStartDegraded)
	require.True(t, result.Latest.Degraded)
}

func TestEvaluateWithoutPoints(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	result := scenario{now: clock(t, loc, "2026-12-21 09:00"), loc: loc}.evaluate()
	require.Nil(t, result.Latest)
	for _, readings := range result.Rules {
		require.Nil(t, readings.Current)
		require.Nil(t, readings.Previous)
	}
}

// 起点与后一个点只有一个是降级估值时取没降级的那个：按 0 计的点不能把起点压低，零点处的临时降级也不算长期降级。
func TestDailyBaseSkipsOneOffDegradedPoint(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")

	after := join(series(day, "100", "60", "100", "80", "80"))
	after[1].Degraded = true
	s := scenario{now: day.Add(4 * time.Minute), loc: loc, points: after}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "20")
	require.False(t, result.DayStartDegraded)
	require.True(t, breached(t, s, risksettings.RuleDailyLossRatio, "0.2"))

	atBase := join(series(day, "60", "100", "80", "80"))
	atBase[0].Degraded = true
	result = scenario{now: day.Add(3 * time.Minute), loc: loc, points: atBase}.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "20")
	require.False(t, result.DayStartDegraded, "零点只有一个点降级，不算长期降级")
}

// 补录时刻早于实际到账时刻时，不能用减掉净流入后的后一个点当起点。
func TestDailyBaseIgnoresNextPointAcrossCashflow(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	s := scenario{now: day.Add(4 * time.Minute), loc: loc,
		points: series(day, "100", "100", "150", "100", "100"),
		flows:  []performance.CashflowSample{flow(day.Add(time.Minute), "50")}}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "50")
	require.Equal(t, "100", current(t, result, risksettings.RuleDailyLossAmount).BaseEquity.String())
}

// 提现在起点后一分钟内扣款、补录时刻填晚了几分钟：不能既拿扣款后的点当起点、又再减一次提现。
func TestDailyBaseIgnoresNextPointBeforeLateCashflow(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	s := scenario{now: day.Add(6 * time.Minute), loc: loc,
		points: series(day, "100", "50", "50", "50", "50", "50", "50"),
		flows:  []performance.CashflowSample{flow(day.Add(5*time.Minute), "-50")}}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
	require.Equal(t, "100", current(t, result, risksettings.RuleDailyLossAmount).BaseEquity.String())
}

// 两点都降级时起点记降级；解除后的起点降级、后一个点正常时取正常的那个。
func TestDailyBaseDegradedCombinations(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")

	both := series(day, "100", "80", "70", "70")
	both[0].Degraded, both[1].Degraded = true, true
	result := scenario{now: day.Add(3 * time.Minute), loc: loc, points: both}.evaluate()
	require.True(t, result.DayStartDegraded)
	require.Equal(t, "80", current(t, result, risksettings.RuleDailyLossAmount).BaseEquity.String())

	released := series(day, "100", "100", "60", "100", "90", "90")
	released[2].Degraded = true
	result = scenario{now: day.Add(5 * time.Minute), loc: loc, points: released,
		released: map[risksettings.Rule]int64{risksettings.RuleDailyLossAmount: day.Add(2 * time.Minute).UnixMilli()}}.evaluate()
	require.Equal(t, "100", current(t, result, risksettings.RuleDailyLossAmount).BaseEquity.String())
	requireValue(t, result, risksettings.RuleDailyLossAmount, "10")
}

// 充值先到账、后补录：补录后当日亏损为 0；回撤停判 10 分钟，之后从到账后的点起算。
func TestBackfilledDepositDoesNotLookLikeLoss(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	nine := clock(t, loc, "2026-12-21 09:00")
	recordedAt := nine.Add(8 * time.Minute)
	deposited := make([]string, 25)
	for i := range deposited {
		deposited[i] = "150"
	}
	points := join(series(day, "100", "100"), series(nine.Add(-2*time.Minute), "100", "100"), series(nine, deposited...))
	flows := []performance.CashflowSample{flow(nine, "50")}

	early := scenario{now: nine.Add(11 * time.Minute), loc: loc, points: points[:len(points)-13], flows: flows, manualAt: recordedAt.UnixMilli()}
	result := early.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
	drawdown, _ := result.Readings(risksettings.RuleDrawdown)
	require.Nil(t, drawdown.Current)

	later := scenario{now: nine.Add(24*time.Minute + 30*time.Second), loc: loc, points: points, flows: flows, manualAt: recordedAt.UnixMilli()}
	result = later.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "0")
	requireValue(t, result, risksettings.RuleDrawdown, "0")
}

// 跨过零点后以零点前最后一个点为起点；夏令时切换日按当天零点切分。
func TestDailyBaseAcrossMidnight(t *testing.T) {
	shanghai := location(t, "Asia/Shanghai")
	day := clock(t, shanghai, "2026-12-21 00:00")
	s := scenario{now: day.Add(4 * time.Minute), loc: shanghai,
		points: series(day.Add(-3*time.Minute), "110", "100", "100", "100", "100", "95", "95")}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "5")
	require.Equal(t, day.UnixMilli(), current(t, result, risksettings.RuleDailyLossAmount).BaseTime)

	newYork := location(t, "America/New_York")
	// 2026-03-09 是切换夏令时后的周一，零点是 UTC 04:00。
	monday := time.Date(2026, 3, 9, 4, 0, 0, 0, time.UTC)
	s = scenario{now: monday.Add(4 * time.Minute), loc: newYork,
		points: series(monday.Add(-time.Minute), "100", "100", "100", "96", "96")}
	result = s.evaluate()
	requireValue(t, result, risksettings.RuleDailyLossAmount, "4")
	require.Equal(t, monday.UnixMilli(), current(t, result, risksettings.RuleDailyLossAmount).BaseTime)
}

// 转出后剩下的零头上涨不能被当成新的最高点。
func TestDustGainAfterWithdrawalIsNotAPeak(t *testing.T) {
	loc := location(t, "Asia/Shanghai")
	day := clock(t, loc, "2026-12-21 00:00")
	s := scenario{now: day.Add(5 * time.Minute), loc: loc,
		points: series(day, "1.2", "1.2", "0.7", "0.7", "1000.7", "1000.7"),
		flows: []performance.CashflowSample{
			flow(day.Add(2*time.Minute), "-1"), flow(day.Add(4*time.Minute), "1000"),
		}}
	result := s.evaluate()
	requireValue(t, result, risksettings.RuleDrawdown, "0")
	require.False(t, breached(t, s, risksettings.RuleDrawdown, "0.2"))
}
