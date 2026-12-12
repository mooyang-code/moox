package period

// SG3 的对照测试：这里冻结着改造前自写的两套时钟（crypto 定长 legacyFixedClock、股票市场日线 legacyStockDailyClock），
// 逐项比对改用 barclock 之后的实现——closed、fromStorageStart、fromBarEnd、advance、historyStart、floor、ceil 的
// 五个边界字段与 bar 序号，以及越界时的哨兵错误（ErrNoPreviousTradingDay / ErrNoNextTradingDay / ErrOutOfCoverage）。
// 故意不一致的两处（加密的未对齐入参、日线落在非交易日的 bar_end）各有一个写明期望差异的用例。

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	frequencypkg "github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/marketcalendar"
)

// ===== 改造前的实现（逐字拷贝，只改了类型名）=====

// legacyFixedClock 是改造前 crypto 24x7 的定长周期：bar 按 Unix 纪元对齐。
type legacyFixedClock struct{ duration time.Duration }

func legacyBarsDuration(n int, duration time.Duration) (time.Duration, error) {
	if n < 0 || duration <= 0 || int64(n) > math.MaxInt64/int64(duration) {
		return 0, fmt.Errorf("%d 根 %s 的 bar 超出可表示的时间范围", n, duration)
	}
	return time.Duration(n) * duration, nil
}

func (c legacyFixedClock) boundaries(end time.Time) PeriodBoundaries {
	start := end.Add(-c.duration)
	return PeriodBoundaries{StorageStart: start, PreviousStart: start.Add(-c.duration), BarEnd: end, NextEnd: end.Add(c.duration), BarIndex: end.UnixNano() / c.duration.Nanoseconds()}
}

func (c legacyFixedClock) closed(trigger time.Time) (PeriodBoundaries, error) {
	end := time.Unix(0, (trigger.UTC().UnixNano()/c.duration.Nanoseconds())*c.duration.Nanoseconds()).UTC()
	return c.boundaries(end), nil
}

func (c legacyFixedClock) fromStorageStart(start time.Time) (PeriodBoundaries, error) {
	return c.boundaries(start.UTC().Add(c.duration)), nil
}

func (c legacyFixedClock) fromBarEnd(end time.Time) (PeriodBoundaries, error) {
	return c.boundaries(end.UTC()), nil
}

func (c legacyFixedClock) advance(end time.Time, n int) (time.Time, error) {
	shift, err := legacyBarsDuration(absInt(n), c.duration)
	if err != nil {
		return time.Time{}, err
	}
	if n < 0 {
		shift = -shift
	}
	return end.UTC().Add(shift), nil
}

func (c legacyFixedClock) historyStart(last PeriodBoundaries, count int) (time.Time, error) {
	shift, err := legacyBarsDuration(count-1, c.duration)
	if err != nil {
		return time.Time{}, err
	}
	return last.StorageStart.Add(-shift), nil
}

func (c legacyFixedClock) floor(at time.Time) (time.Time, error) { return at.UTC(), nil }
func (c legacyFixedClock) ceil(at time.Time) (time.Time, error)  { return at.UTC(), nil }

// legacyStockDailyClock 是改造前股票市场的日线时钟。
type legacyStockDailyClock struct {
	market   *sessionMarket
	calendar marketcalendar.TradingCalendar
	location *time.Location
}

func legacyBoundariesForStockDay(market *sessionMarket, day marketcalendar.CivilDate) (PeriodBoundaries, error) {
	calendar := market.calendar
	index, err := calendar.TradingDayIndex(day)
	if err != nil {
		return PeriodBoundaries{}, stockDayError(market, day, err)
	}
	boundaries := PeriodBoundaries{StorageStart: stockDayKey(day), BarEnd: market.closeAt(day).UTC(), BarIndex: int64(index)}
	previous, err := calendar.PrevTradingDay(day)
	switch {
	case err == nil:
		boundaries.PreviousStart = stockDayKey(previous)
	case !errors.Is(err, marketcalendar.ErrNoPreviousTradingDay):
		return PeriodBoundaries{}, stockDayError(market, day, err)
	}
	next, err := calendar.NextTradingDay(day)
	switch {
	case err == nil:
		boundaries.NextEnd = market.closeAt(next).UTC()
	case !errors.Is(err, marketcalendar.ErrNoNextTradingDay):
		return PeriodBoundaries{}, stockDayError(market, day, err)
	}
	return boundaries, nil
}

func (c legacyStockDailyClock) closed(trigger time.Time) (PeriodBoundaries, error) {
	local := trigger.In(c.location)
	day, err := marketcalendar.NewCivilDate(local.Year(), local.Month(), local.Day())
	if err != nil {
		return PeriodBoundaries{}, translateCalendarError(c.market, err)
	}
	closeAt := c.market.closeAt(day)
	closed := day
	if local.Before(closeAt) {
		closed, err = c.calendar.PrevTradingDay(day)
	} else if status, statusErr := c.calendar.Status(day); statusErr != nil {
		return PeriodBoundaries{}, stockDayError(c.market, day, statusErr)
	} else if status != marketcalendar.TradingDay {
		closed, err = c.calendar.PrevTradingDay(day)
	}
	if err != nil {
		return PeriodBoundaries{}, stockDayError(c.market, day, err)
	}
	return legacyBoundariesForStockDay(c.market, closed)
}

func (c legacyStockDailyClock) fromStorageStart(storageStart time.Time) (PeriodBoundaries, error) {
	if err := CheckStockRowKey(storageStart); err != nil {
		return PeriodBoundaries{}, err
	}
	day, err := stockKeyDay(storageStart)
	if err != nil {
		return PeriodBoundaries{}, err
	}
	status, err := c.calendar.Status(day)
	if err != nil {
		return PeriodBoundaries{}, stockDayError(c.market, day, err)
	}
	if status != marketcalendar.TradingDay {
		return PeriodBoundaries{}, fmt.Errorf("Storage 周期 %s 不是%s交易日", day, c.market.spacedName())
	}
	return legacyBoundariesForStockDay(c.market, day)
}

func (c legacyStockDailyClock) fromBarEnd(end time.Time) (PeriodBoundaries, error) {
	day, err := localDay(end, c.location)
	if err != nil {
		return PeriodBoundaries{}, err
	}
	if status, err := c.calendar.Status(day); err != nil {
		return PeriodBoundaries{}, stockDayError(c.market, day, err)
	} else if status != marketcalendar.TradingDay {
		return PeriodBoundaries{}, fmt.Errorf("bar_end %s 不在%s交易日上", c.market.label(end), c.market.spacedName())
	}
	return legacyBoundariesForStockDay(c.market, day)
}

func (c legacyStockDailyClock) advance(end time.Time, n int) (time.Time, error) {
	day, err := localDay(end, c.location)
	if err != nil {
		return time.Time{}, err
	}
	for i := 0; i < absInt(n); i++ {
		var moved marketcalendar.CivilDate
		if n > 0 {
			moved, err = c.calendar.NextTradingDay(day)
		} else {
			moved, err = c.calendar.PrevTradingDay(day)
		}
		if err != nil {
			return time.Time{}, stockDayError(c.market, day, err)
		}
		day = moved
	}
	return c.market.closeAt(day).UTC(), nil
}

func (c legacyStockDailyClock) historyStart(last PeriodBoundaries, count int) (time.Time, error) {
	day, err := stockKeyDay(last.StorageStart)
	if err != nil {
		return time.Time{}, err
	}
	for i := 1; i < count; i++ {
		previous, err := c.calendar.PrevTradingDay(day)
		if err != nil {
			return time.Time{}, stockDayError(c.market, day, err)
		}
		day = previous
	}
	return stockDayKey(day), nil
}

func (c legacyStockDailyClock) floor(at time.Time) (time.Time, error) {
	day, err := stockKeyDay(at)
	if err != nil {
		return time.Time{}, err
	}
	if day.After(c.calendar.LastDate()) {
		day = c.calendar.LastDate()
	}
	if day.Before(c.calendar.FirstDate()) {
		return time.Time{}, stockDayError(c.market, day, marketcalendar.ErrOutOfCoverage)
	}
	if status, err := c.calendar.Status(day); err != nil {
		return time.Time{}, stockDayError(c.market, day, err)
	} else if status != marketcalendar.TradingDay {
		previous, err := c.calendar.PrevTradingDay(day)
		if err != nil {
			return time.Time{}, stockDayError(c.market, day, err)
		}
		day = previous
	}
	return stockDayKey(day), nil
}

func (c legacyStockDailyClock) ceil(at time.Time) (time.Time, error) {
	day, err := stockKeyDay(at)
	if err != nil {
		return time.Time{}, err
	}
	if day.Before(c.calendar.FirstDate()) {
		day = c.calendar.FirstDate()
	}
	if status, err := c.calendar.Status(day); err != nil {
		return time.Time{}, stockDayError(c.market, day, err)
	} else if status != marketcalendar.TradingDay {
		next, err := c.calendar.NextTradingDay(day)
		if err != nil {
			return time.Time{}, stockDayError(c.market, day, err)
		}
		day = next
	}
	return stockDayKey(day), nil
}

// ===== 对照 =====

// legacyClock 是对照用的旧时钟接口（periodClock 去掉 tradingDayBars）。
type legacyClock interface {
	closed(trigger time.Time) (PeriodBoundaries, error)
	fromStorageStart(start time.Time) (PeriodBoundaries, error)
	fromBarEnd(end time.Time) (PeriodBoundaries, error)
	advance(end time.Time, n int) (time.Time, error)
	historyStart(last PeriodBoundaries, count int) (time.Time, error)
	floor(at time.Time) (time.Time, error)
	ceil(at time.Time) (time.Time, error)
}

// sentinels 是调用方会用 errors.Is 判断的哨兵错误。
var sentinels = []error{marketcalendar.ErrNoPreviousTradingDay, marketcalendar.ErrNoNextTradingDay, marketcalendar.ErrOutOfCoverage}

// sameError 比对两个结果的出错情况与哨兵错误是否一致。
func sameError(t *testing.T, what string, oldErr, newErr error) bool {
	t.Helper()
	if (oldErr == nil) != (newErr == nil) {
		t.Errorf("%s：出错情况不一致，旧 %v，新 %v", what, oldErr, newErr)
		return false
	}
	if oldErr != nil {
		for _, sentinel := range sentinels {
			if errors.Is(oldErr, sentinel) != errors.Is(newErr, sentinel) {
				t.Errorf("%s：哨兵 %v 不一致，旧 %v，新 %v", what, sentinel, oldErr, newErr)
			}
		}
		return false
	}
	return true
}

func sameBoundaries(t *testing.T, what string, old, got PeriodBoundaries) {
	t.Helper()
	if !old.StorageStart.Equal(got.StorageStart) || !old.PreviousStart.Equal(got.PreviousStart) ||
		!old.BarEnd.Equal(got.BarEnd) || !old.NextEnd.Equal(got.NextEnd) || old.BarIndex != got.BarIndex {
		t.Errorf("%s：边界不一致\n旧 %+v\n新 %+v", what, old, got)
	}
}

func sameInstant(t *testing.T, what string, old, got time.Time) {
	t.Helper()
	if !old.Equal(got) {
		t.Errorf("%s：时刻不一致，旧 %s，新 %s", what, old.UTC().Format(time.RFC3339), got.UTC().Format(time.RFC3339))
	}
}

// compareAt 在时刻 at 上逐项比对两套时钟。skipClosed 为真表示这个时刻的 closed 是已写明的差异（日历首个交易日的
// 收盘之前），不比对；advance 只在 at 确实是一根的 bar_end 时比对（旧实现的 advance 不检查这一点，见
// TestLegacyCompareStockDailyAdvanceFromNonTradingDayDiffersOnPurpose）。
func compareAt(t *testing.T, label string, old legacyClock, fresh periodClock, at time.Time, skipClosed bool) {
	t.Helper()
	where := func(method string) string {
		return fmt.Sprintf("%s %s(%s)", label, method, at.UTC().Format(time.RFC3339))
	}

	if !skipClosed {
		oldClosed, oldErr := old.closed(at)
		newClosed, newErr := fresh.closed(at)
		if sameError(t, where("closed"), oldErr, newErr) {
			sameBoundaries(t, where("closed"), oldClosed, newClosed)
		}
	}

	oldStart, oldErr := old.fromStorageStart(at)
	newStart, newErr := fresh.fromStorageStart(at)
	if sameError(t, where("fromStorageStart"), oldErr, newErr) {
		sameBoundaries(t, where("fromStorageStart"), oldStart, newStart)
		for _, count := range []int{2, 3, 50, 500} {
			oldTime, oldErr := old.historyStart(oldStart, count)
			newTime, newErr := fresh.historyStart(newStart, count)
			if sameError(t, fmt.Sprintf("%s historyStart(%d)", where("fromStorageStart"), count), oldErr, newErr) {
				sameInstant(t, fmt.Sprintf("%s historyStart(%d)", where("fromStorageStart"), count), oldTime, newTime)
			}
		}
	}

	oldEnd, oldErr := old.fromBarEnd(at)
	newEnd, newErr := fresh.fromBarEnd(at)
	if sameError(t, where("fromBarEnd"), oldErr, newErr) {
		sameBoundaries(t, where("fromBarEnd"), oldEnd, newEnd)
		for _, n := range []int{1, 2, 3, -1, -2, -3, 10, -10} {
			oldTime, oldErr := old.advance(at, n)
			newTime, newErr := fresh.advance(at, n)
			if sameError(t, fmt.Sprintf("%s advance(%d)", where("fromBarEnd"), n), oldErr, newErr) {
				sameInstant(t, fmt.Sprintf("%s advance(%d)", where("fromBarEnd"), n), oldTime, newTime)
			}
		}
	}

	oldTime, oldErr := old.floor(at)
	newTime, newErr := fresh.floor(at)
	if sameError(t, where("floor"), oldErr, newErr) {
		sameInstant(t, where("floor"), oldTime, newTime)
	}
	oldTime, oldErr = old.ceil(at)
	newTime, newErr = fresh.ceil(at)
	if sameError(t, where("ceil"), oldErr, newErr) {
		sameInstant(t, where("ceil"), oldTime, newTime)
	}
}

// compareClosedAt 只比对 trigger 时刻的 closed：未对齐的时刻在 fromStorageStart、floor、ceil 上是已写明的差异
// （见 TestLegacyCompareCryptoUnalignedDiffersOnPurpose），但 closed 的入参本来就是任意时刻，必须一致。
func compareClosedAt(t *testing.T, label string, old legacyClock, fresh periodClock, at time.Time) {
	t.Helper()
	where := fmt.Sprintf("%s closed(%s)", label, at.UTC().Format(time.RFC3339Nano))
	oldClosed, oldErr := old.closed(at)
	newClosed, newErr := fresh.closed(at)
	if sameError(t, where, oldErr, newErr) {
		sameBoundaries(t, where, oldClosed, newClosed)
	}
}

// 加密定长周期：各个周期在对齐的 bar 起点与纪元、跨月跨年的时刻上，新旧实现完全一致；
// 期内未对齐的时刻按 closed 的口径单独比对（未对齐的行键是故意的差异，见下一个用例）。
func TestLegacyCompareCryptoClock(t *testing.T) {
	for _, bar := range []string{"1m", "5m", "15m", "30m", "1h", "4h", "12h", "1d"} {
		parsed, err := frequencypkg.ParseBar(bar)
		if err != nil {
			t.Fatal(err)
		}
		duration := parsed.Base.Duration()
		fresh, err := clockFor(DefaultCalendar, bar)
		if err != nil {
			t.Fatalf("%s 的时钟构造失败：%v", bar, err)
		}
		old := legacyFixedClock{duration: duration}
		base := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
		for i := 0; i < 48; i++ {
			// 对齐的 bar 起点，以及跨月、跨年、纪元附近的时刻。
			compareAt(t, bar, old, fresh, base.Add(time.Duration(i)*duration), false)
		}
		for _, at := range []time.Time{
			time.Unix(0, 0).UTC(),
			time.Date(1970, 1, 2, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC),
			time.Date(2027, 12, 31, 0, 0, 0, 0, time.UTC),
			time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC),
		} {
			compareAt(t, bar, old, fresh, at, false)
		}
		// 期内未对齐的 trigger：刚开盘、期中、收线前最后一纳秒，以及跨月、跨年边界附近。
		for i := 0; i < 8; i++ {
			aligned := base.Add(time.Duration(i) * duration)
			for _, offset := range []time.Duration{time.Nanosecond, time.Second, duration / 3, duration / 2, duration - time.Nanosecond} {
				if offset <= 0 {
					continue
				}
				compareClosedAt(t, bar, old, fresh, aligned.Add(offset))
			}
		}
		for _, at := range []time.Time{
			time.Unix(0, 1).UTC(),
			time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC),
			time.Date(2026, 12, 31, 23, 59, 59, 999999999, time.UTC),
			time.Date(2027, 3, 1, 7, 23, 45, 123456789, time.UTC),
		} {
			compareClosedAt(t, bar, old, fresh, at)
		}
	}
}

// 加密未对齐的入参是故意不一致的一处：旧实现把任意时刻原样当作 bar 起点，新实现先规整到所在那一根。
func TestLegacyCompareCryptoUnalignedDiffersOnPurpose(t *testing.T) {
	fresh, err := clockFor(DefaultCalendar, "1h")
	if err != nil {
		t.Fatal(err)
	}
	old := legacyFixedClock{duration: time.Hour}
	at := time.Date(2026, 12, 5, 10, 3, 0, 0, time.UTC)

	oldBar, err := old.fromStorageStart(at)
	if err != nil {
		t.Fatal(err)
	}
	if !oldBar.StorageStart.Equal(at) {
		t.Fatalf("旧实现应原样当作 bar 起点：%s", oldBar.StorageStart)
	}
	newBar, err := fresh.fromStorageStart(at)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	if !newBar.StorageStart.Equal(want) || !newBar.BarEnd.Equal(want.Add(time.Hour)) {
		t.Fatalf("新实现应规整到所在那一根：%+v", newBar)
	}
	// floor、ceil 同理：旧实现原样返回，新实现规整到桶边界。
	if got, err := old.floor(at); err != nil || !got.Equal(at) {
		t.Fatalf("旧 floor 应原样返回：%s %v", got, err)
	}
	if got, err := fresh.floor(at); err != nil || !got.Equal(want) {
		t.Fatalf("新 floor 应取所在那一根的起点：%s %v", got, err)
	}
	if got, err := fresh.ceil(at); err != nil || !got.Equal(want.Add(time.Hour)) {
		t.Fatalf("新 ceil 应取下一根的起点：%s %v", got, err)
	}
	// bar 序号的口径不变：对齐的那一根，新旧序号相同。
	oldAligned, err := old.fromStorageStart(want)
	if err != nil {
		t.Fatal(err)
	}
	if oldAligned.BarIndex != newBar.BarIndex {
		t.Fatalf("bar 序号口径变了：旧 %d，新 %d", oldAligned.BarIndex, newBar.BarIndex)
	}
}

// 股票市场日线：A 股、港股、美股在内嵌日历的每一个交易日（行键、收盘时刻）、休市日、半日市、日历首尾与越界日期上，
// 新旧实现完全一致。
func TestLegacyCompareStockDailyClock(t *testing.T) {
	for _, calendarID := range []string{"cn_stock", "hk_stock", "us_stock"} {
		market, ok, err := sessionMarketFor(calendarID)
		if err != nil || !ok {
			t.Fatalf("%s 的市场不可用：%v", calendarID, err)
		}
		fresh, err := clockFor(calendarID, "1d")
		if err != nil {
			t.Fatal(err)
		}
		old := legacyStockDailyClock{market: market, calendar: market.calendar, location: market.location}

		first, last := market.calendar.FirstDate(), market.calendar.LastDate()
		dates := []marketcalendar.CivilDate{first, last}
		// 半日市（港股 12:00、美股 13:00 收市）全部纳入。
		dates = append(dates, market.calendar.EarlyCloseDates()...)
		// 日历范围内按自然日逐天扫（含周末与节假日），A 股日历从 1990 年起、量太大，只扫最近两年。
		scanFrom := first
		if cut, err := marketcalendar.NewCivilDate(2026, 1, 1); err == nil && scanFrom.Before(cut) {
			scanFrom = cut
		}
		for day := scanFrom; !day.After(last); {
			dates = append(dates, day)
			next := time.Date(day.Year(), day.Month(), day.Day()+1, 0, 0, 0, 0, time.UTC)
			if day, err = marketcalendar.NewCivilDate(next.Year(), next.Month(), next.Day()); err != nil {
				t.Fatal(err)
			}
		}
		// 日历之外的日期：起点之前、末日之后若干天。
		for _, offset := range []int{-1, -2, -30, -400} {
			at := time.Date(first.Year(), first.Month(), first.Day()+offset, 0, 0, 0, 0, time.UTC)
			day, err := marketcalendar.NewCivilDate(at.Year(), at.Month(), at.Day())
			if err != nil {
				t.Fatal(err)
			}
			dates = append(dates, day)
		}
		for _, offset := range []int{1, 2, 5, 30, 400} {
			at := time.Date(last.Year(), last.Month(), last.Day()+offset, 0, 0, 0, 0, time.UTC)
			day, err := marketcalendar.NewCivilDate(at.Year(), at.Month(), at.Day())
			if err != nil {
				t.Fatal(err)
			}
			dates = append(dates, day)
		}

		for _, day := range dates {
			label := calendarID + " 1d " + day.String()
			// 日历首个交易日的收盘之前没有已闭合的一根，两套实现报的哨兵不同（见
			// TestLegacyCompareStockDailyFirstDayClosedDiffersOnPurpose）。
			skipClosed := day == first
			// 行键（交易日期的 UTC 零点）。
			compareAt(t, label+" 行键", old, fresh, stockDayKey(day), skipClosed)
			// 当地收盘时刻（半日市是当天实际的收市时刻）、开盘前、收盘后，以及当地零点。
			closeAt := market.closeAt(day)
			compareAt(t, label+" 收盘", old, fresh, closeAt.UTC(), false)
			compareAt(t, label+" 盘前", old, fresh, closeAt.Add(-5*time.Hour).UTC(), skipClosed)
			compareAt(t, label+" 盘后", old, fresh, closeAt.Add(time.Hour).UTC(), false)
			compareAt(t, label+" 当地零点", old, fresh, time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, market.location).UTC(), skipClosed)
		}
	}
}

// 美股的夏令时切换日：日线的行键、收盘时刻与 bar 序号都要与旧实现一致（纽约 3 月与 11 月各切一次）。
func TestLegacyCompareStockDailyAcrossDST(t *testing.T) {
	market, _, err := sessionMarketFor("us_stock")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := clockFor("us_stock", "1d")
	if err != nil {
		t.Fatal(err)
	}
	old := legacyStockDailyClock{market: market, calendar: market.calendar, location: market.location}
	for _, raw := range []string{"2026-03-06", "2026-03-09", "2026-03-10", "2026-10-30", "2026-11-02", "2026-11-03", "2027-03-12", "2027-03-15", "2027-11-05", "2027-11-08"} {
		at, err := time.Parse("2006-01-02", raw)
		if err != nil {
			t.Fatal(err)
		}
		day, err := marketcalendar.NewCivilDate(at.Year(), at.Month(), at.Day())
		if err != nil {
			t.Fatal(err)
		}
		compareAt(t, "us_stock 1d "+raw+" 行键", old, fresh, stockDayKey(day), false)
		compareAt(t, "us_stock 1d "+raw+" 收盘", old, fresh, market.closeAt(day).UTC(), false)
	}
}

// 日线在内嵌日历第一个交易日的收盘之前求值，是故意不一致的一处：没有已闭合的一根，旧实现报“之前没有交易日”，
// 新实现（和日内周期一样走 barclock 往前找）报“超出日历覆盖范围”。两者都是错误，只是说法不同；日历起点在 1990 年
// （A 股）或 2026 年初（港股、美股），线上不会落在这个时刻。
func TestLegacyCompareStockDailyFirstDayClosedDiffersOnPurpose(t *testing.T) {
	market, _, err := sessionMarketFor("cn_stock")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := clockFor("cn_stock", "1d")
	if err != nil {
		t.Fatal(err)
	}
	old := legacyStockDailyClock{market: market, calendar: market.calendar, location: market.location}
	first := market.calendar.FirstDate()
	at := market.closeAt(first).Add(-time.Hour).UTC()

	_, oldErr := old.closed(at)
	if !errors.Is(oldErr, marketcalendar.ErrNoPreviousTradingDay) {
		t.Fatalf("旧实现应报之前没有交易日：%v", oldErr)
	}
	_, newErr := fresh.closed(at)
	if !errors.Is(newErr, marketcalendar.ErrOutOfCoverage) {
		t.Fatalf("新实现应报超出日历覆盖范围：%v", newErr)
	}
}

// 日线落在非交易日的 bar_end 是故意不一致的另一处：旧实现的 advance 不检查起点是不是交易日，新实现先定位本根再按
// 交易序号推进，于是报错。实时与回放传入的 bar_end 都来自自己算出的周期边界，不会落在非交易日上。
func TestLegacyCompareStockDailyAdvanceFromNonTradingDayDiffersOnPurpose(t *testing.T) {
	market, _, err := sessionMarketFor("cn_stock")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := clockFor("cn_stock", "1d")
	if err != nil {
		t.Fatal(err)
	}
	old := legacyStockDailyClock{market: market, calendar: market.calendar, location: market.location}
	saturday, err := marketcalendar.NewCivilDate(2026, 12, 5)
	if err != nil {
		t.Fatal(err)
	}
	if status, err := market.calendar.Status(saturday); err != nil || status == marketcalendar.TradingDay {
		t.Fatalf("2026-12-05 应是休市日：%v %v", status, err)
	}
	end := market.closeAt(saturday).UTC()
	if _, err := old.advance(end, 1); err != nil {
		t.Fatalf("旧实现从休市日也能推进：%v", err)
	}
	if _, err := fresh.advance(end, 1); err == nil {
		t.Fatal("新实现应拒绝落在休市日的 bar_end")
	}
}

// 股票市场日内周期的桶构成没有改动，但 boundaries 与 historyStart 改用了桶的键：对齐的 bar 上行键与序号不变。
func TestSessionIntradayKeysUnchanged(t *testing.T) {
	location := shanghai(t)
	bar, err := FromStorageStart("cn_stock", "5m", time.Date(2026, 12, 4, 9, 30, 0, 0, location))
	if err != nil {
		t.Fatal(err)
	}
	if !bar.StorageStart.Equal(time.Date(2026, 12, 4, 1, 30, 0, 0, time.UTC)) || !bar.BarEnd.Equal(time.Date(2026, 12, 4, 1, 35, 0, 0, time.UTC)) {
		t.Fatalf("日内 bar 的边界不符：%+v", bar)
	}
	start, err := HistoryStart("cn_stock", "5m", bar.StorageStart, 2)
	if err != nil {
		t.Fatal(err)
	}
	// 前一根是上一个交易日最后一根（12-03 15:00 收盘的那根，bar_start 14:55 上海）。
	if !start.Equal(time.Date(2026, 12, 3, 6, 55, 0, 0, time.UTC)) {
		t.Fatalf("回看一根应跨到上一个交易日的最后一根：%s", start.Format(time.RFC3339))
	}
}
