package period

import (
	"errors"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/marketcalendar"
)

// 加密时钟把未对齐的时刻规整到所在那一根；floor、ceil 取这一根的起点与终点。
func TestCryptoClockRoundsUnalignedTime(t *testing.T) {
	clock, err := clockFor(DefaultCalendar, "1h")
	if err != nil {
		t.Fatal(err)
	}
	at, want := time.Date(2026, 12, 5, 10, 3, 0, 0, time.UTC), time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	bar, err := clock.fromStorageStart(at)
	if err != nil || !bar.StorageStart.Equal(want) || !bar.BarEnd.Equal(want.Add(time.Hour)) {
		t.Fatalf("应规整到所在那一根：%+v %v", bar, err)
	}
	if got, err := clock.floor(at); err != nil || !got.Equal(want) {
		t.Fatalf("floor 应取所在那一根的起点：%s %v", got, err)
	}
	if got, err := clock.ceil(at); err != nil || !got.Equal(want.Add(time.Hour)) {
		t.Fatalf("ceil 应取下一个边界：%s %v", got, err)
	}
}

// 在内嵌日历第一个交易日收盘之前没有已闭合的日线，报超出日历覆盖范围。
func TestStockDailyClockBeforeFirstClose(t *testing.T) {
	market, _, err := sessionMarketFor("cn_stock")
	if err != nil {
		t.Fatal(err)
	}
	clock, err := clockFor("cn_stock", "1d")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clock.closed(market.closeAt(market.calendar.FirstDate()).Add(-time.Hour).UTC()); !errors.Is(err, marketcalendar.ErrOutOfCoverage) {
		t.Fatalf("应报超出日历覆盖范围：%v", err)
	}
}

// 日线不能从落在休市日的收线时刻推进。
func TestStockDailyClockRejectsNonTradingDay(t *testing.T) {
	market, _, err := sessionMarketFor("cn_stock")
	if err != nil {
		t.Fatal(err)
	}
	clock, err := clockFor("cn_stock", "1d")
	if err != nil {
		t.Fatal(err)
	}
	saturday, err := marketcalendar.NewCivilDate(2026, 12, 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clock.advance(market.closeAt(saturday).UTC(), 1); err == nil {
		t.Fatal("应拒绝落在休市日的收线时刻")
	}
}

// 美股日线的收盘跟随夏令时：行键是交易日期的 UTC 零点，收线是纽约 16:00；半日市 13:00。
func TestStockDailyClockAcrossDSTAndEarlyClose(t *testing.T) {
	for day, want := range map[string]string{
		"2026-03-06": "2026-03-06T21:00:00Z", // 冬令时
		"2026-03-09": "2026-03-09T20:00:00Z", // 夏令时第一个交易日
		"2026-11-02": "2026-11-02T21:00:00Z", // 换回冬令时
		"2026-11-27": "2026-11-27T18:00:00Z", // 感恩节次日 13:00 收市
	} {
		start, err := time.Parse("2006-01-02", day)
		if err != nil {
			t.Fatal(err)
		}
		bar, err := FromStorageStart("us_stock", "1d", start)
		if err != nil {
			t.Fatal(err)
		}
		if got := bar.BarEnd.Format(time.RFC3339); got != want || !bar.StorageStart.Equal(start) {
			t.Fatalf("%s 的收线是 %s，期望 %s（行键 %s）", day, got, want, bar.StorageStart)
		}
	}
}

// 股票日内 K 线的行键是开盘时刻；回看跨到上一个交易日的最后一根。
func TestSessionIntradayKeys(t *testing.T) {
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
	if !start.Equal(time.Date(2026, 12, 3, 6, 55, 0, 0, time.UTC)) {
		t.Fatalf("回看一根应跨到上一个交易日的最后一根：%s", start.Format(time.RFC3339))
	}
}
