package tdx

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	tdxwire "github.com/mooyang-code/moox/modules/collector/internal/tdx"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

var hongKong = time.FixedZone("HKT", 8*60*60)

func hkt(day, clock string) time.Time {
	parsed, err := time.ParseInLocation("2006-01-02 15:04", day+" "+clock, hongKong)
	if err != nil {
		panic(err)
	}
	return parsed
}

func sessionClock(t *testing.T) barclock.Clock {
	t.Helper()
	clock, err := markets.Clock("stockhk", "5m")
	require.NoError(t, err)
	return clock
}

func hkLocation(t *testing.T) *time.Location {
	t.Helper()
	location, err := markets.Location("stockhk")
	require.NoError(t, err)
	return location
}

// 2026-02-16 是半日市：港股日历只有上午 30 根，通达信下午也补满、共 66 根。算偏移的时钟要按 66 根数，
// 否则区间早于这天时窗口整体偏新、起点一端缺根。普通交易日两个时钟一样。
func TestFullDayClockCountsHalfDayAsFullDay(t *testing.T) {
	full, err := fullDayClock()
	require.NoError(t, err)
	real := sessionClock(t)

	day, nextDay := hkt("2026-02-16", "00:00").UTC(), hkt("2026-02-17", "00:00").UTC()
	fullBuckets, err := full.Between(day, nextDay, 1000)
	require.NoError(t, err)
	require.Len(t, fullBuckets, 66)
	require.Equal(t, hkt("2026-02-16", "13:00").UTC(), fullBuckets[30].Start)
	require.Equal(t, hkt("2026-02-16", "15:55").UTC(), fullBuckets[65].Start)
	realBuckets, err := real.Between(day, nextDay, 1000)
	require.NoError(t, err)
	require.Len(t, realBuckets, 30)

	// 跨过这天的序号差：这天第一根到下一个交易日第一根。
	span := func(clock barclock.Clock, first, last barclock.Bucket) (int64, time.Time) {
		next, err := clock.Next(last)
		require.NoError(t, err)
		from, err := clock.Ordinal(first)
		require.NoError(t, err)
		to, err := clock.Ordinal(next)
		require.NoError(t, err)
		return to - from, next.Start
	}
	fullSpan, fullNext := span(full, fullBuckets[0], fullBuckets[65])
	realSpan, realNext := span(real, realBuckets[0], realBuckets[29])
	require.EqualValues(t, 66, fullSpan)
	require.EqualValues(t, 30, realSpan)
	require.Equal(t, realNext, fullNext, "下一个交易日相同")

	// 3 月以后到 12-04 之间没有半日市，两个时钟的序号差一样。
	from, to := hkt("2026-03-02", "09:30").UTC(), hkt("2026-12-04", "15:55").UTC()
	diff := func(clock barclock.Clock) int64 {
		a, err := clock.Ordinal(barclock.Bucket{Key: from})
		require.NoError(t, err)
		b, err := clock.Ordinal(barclock.Bucket{Key: to})
		require.NoError(t, err)
		return b - a
	}
	require.Equal(t, diff(real), diff(full))
}

func TestNormalizeBarsDropsHalfDayPaddingAndUnclosedBars(t *testing.T) {
	bars := []tdxwire.Bar{
		{Time: hkt("2026-02-16", "12:00"), Open: 119.19999694824219, High: 119.5, Low: 119.0999984741211, Close: 119.30000305175781, Volume: 12.34000015258789, Amount: 147216.703125},
		// 半日市下午的补根：13:05 装的是收市竞价，13:10 起量为 0。
		{Time: hkt("2026-02-16", "13:05"), Open: 119.3, High: 119.3, Low: 119.3, Close: 119.3, Volume: 50, Amount: 596500},
		{Time: hkt("2026-02-16", "13:10"), Open: 119.3, High: 119.3, Low: 119.3, Close: 119.3},
		{Time: hkt("2026-02-16", "16:00"), Open: 119.3, High: 119.3, Low: 119.3, Close: 119.3},
		{Time: hkt("2026-02-20", "09:35"), Open: 120, High: 121, Low: 119, Close: 120.5, Volume: 3, Amount: 36150},
		// 取数时刻 09:37 还没收盘的那根。
		{Time: hkt("2026-02-20", "09:40"), Open: 120.5, High: 120.6, Low: 120.4, Close: 120.5, Volume: 1, Amount: 12050},
	}
	fetchedAt := hkt("2026-02-20", "09:37").UTC()
	rows, err := normalizeBars(sessionClock(t), hkLocation(t), "00016.XHKG", "00016", bars, fetchedAt, "normalize")
	require.NoError(t, err)
	require.Len(t, rows, 2)

	first := rows[0]
	require.Equal(t, hkt("2026-02-16", "11:55").UTC(), first.BarStart, "收盘标签 12:00 是上午最后一根")
	require.Equal(t, hkt("2026-02-16", "12:00").UTC(), first.BarEnd)
	require.Equal(t, hkt("2026-02-16", "12:00").UTC(), first.ProviderTimestamp)
	require.Equal(t, "tdx", first.ProviderID)
	require.Equal(t, "mac_7727", first.SourceID)
	require.Equal(t, "00016", first.ProviderSymbol)
	require.Equal(t, "5m", first.Frequency)
	require.Equal(t, "normalize", first.RequestID)
	require.Equal(t, fetchedAt, first.FetchedAt)
	require.Equal(t, 119.2, first.Open, "float32 价格还原到 3 位小数")
	require.Equal(t, 119.5, first.High)
	require.Equal(t, 119.1, first.Low)
	require.Equal(t, 119.3, first.Close)
	require.Equal(t, float64(1234), first.Volume, "成交量单位是 100 股，换成股后取整")
	require.Equal(t, 147216.703125, first.Amount, "成交额原样")

	require.Equal(t, hkt("2026-02-20", "09:30").UTC(), rows[1].BarStart)
}

// 港股日历从 2026-01-02 起：更早的根丢掉，不报错（检查与补采的区间都落不到那里）。
func TestNormalizeBarsSkipsBarsBeforeCalendarCoverage(t *testing.T) {
	bars := []tdxwire.Bar{
		{Time: hkt("2025-12-31", "16:00"), Open: 1, High: 1, Low: 1, Close: 1, Volume: 1, Amount: 100},
		{Time: hkt("2026-01-02", "09:35"), Open: 1, High: 1, Low: 1, Close: 1, Volume: 1, Amount: 100},
	}
	rows, err := normalizeBars(sessionClock(t), hkLocation(t), "00016.XHKG", "00016", bars, hkt("2026-01-05", "00:00").UTC(), "coverage")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, hkt("2026-01-02", "09:30").UTC(), rows[0].BarStart)
}

func TestNormalizeBarsRejectsOutOfOrderBars(t *testing.T) {
	bar := tdxwire.Bar{Time: hkt("2026-11-12", "09:35"), Open: 1, High: 1, Low: 1, Close: 1, Volume: 1, Amount: 100}
	_, err := normalizeBars(sessionClock(t), hkLocation(t), "00016.XHKG", "00016", []tdxwire.Bar{bar, bar}, hkt("2026-11-13", "00:00").UTC(), "order")
	require.ErrorIs(t, err, marketdata.ErrProtocol)
	// 脏数据（最高价低于收盘价）也按协议错误处理，流水线才会换补采链的下一家。
	dirty := tdxwire.Bar{Time: hkt("2026-11-12", "09:35"), Open: 1, High: 0.5, Low: 0.4, Close: 1, Volume: 1, Amount: 100}
	_, err = normalizeBars(sessionClock(t), hkLocation(t), "00016.XHKG", "00016", []tdxwire.Bar{dirty}, hkt("2026-11-13", "00:00").UTC(), "dirty")
	require.ErrorIs(t, err, marketdata.ErrProtocol)
}

// 通达信偶有成交额为负的根：2026-12-06 实测 00001 在 2026-12-01 15:35 那根量 0、额 -3038784，价格与东方财富一致
// （东方财富这根 4.9 万股、328.5 万港元）。行保留、成交额记 0，不按脏数据报错。
func TestNormalizeBarsWritesNegativeAmountAsZero(t *testing.T) {
	bar := tdxwire.Bar{Time: hkt("2026-12-01", "15:35"), Open: 67, High: 67.0999984741211, Low: 67, Close: 67.05000305175781, Amount: -3038784}
	rows, err := normalizeBars(sessionClock(t), hkLocation(t), "00001.XHKG", "00001", []tdxwire.Bar{bar}, hkt("2026-12-02", "00:00").UTC(), "negative")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, hkt("2026-12-01", "15:30").UTC(), rows[0].BarStart)
	require.Equal(t, 67.05, rows[0].Close)
	require.Zero(t, rows[0].Volume)
	require.Zero(t, rows[0].Amount)
}

// testdata/mac_5m_00016_20261204.hex 是 2026-12-06（周日）从 116.205.135.205:7727 取回的 00016 最新 700 根 5m
// （偏移 0）的响应 body：2026-11-20 收盘标签 11:45 到 2026-12-04 16:00，每天 66 根，时间与东方财富逐根对齐。
func TestRecordedMACBarsFollowTheHKSession(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "mac_5m_00016_20261204.hex"))
	require.NoError(t, err)
	body, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	bars, err := tdxwire.ParseMACBars(body, tdxwire.Category5Min)
	require.NoError(t, err)
	require.Len(t, bars, 700)
	_, err = tdxwire.ParseMACBars(body[:33+699*36], tdxwire.Category5Min)
	require.ErrorContains(t, err, "truncated", "响应体不够 count 根时报错，不返回半页")

	rows, err := normalizeBars(sessionClock(t), hkLocation(t), "00016.XHKG", "00016", bars, hkt("2026-12-05", "10:00").UTC(), "recorded")
	require.NoError(t, err)
	require.Len(t, rows, 700, "这段没有半日市，一根都不丢")
	require.Equal(t, hkt("2026-11-20", "11:40").UTC(), rows[0].BarStart)
	require.Equal(t, hkt("2026-12-04", "15:55").UTC(), rows[699].BarStart)

	perDay := map[string][]marketdata.NormalizedKline{}
	for _, row := range rows {
		day := row.BarStart.In(hongKong).Format(time.DateOnly)
		perDay[day] = append(perDay[day], row)
		for _, price := range []float64{row.Open, row.High, row.Low, row.Close} {
			require.InDelta(t, math.Round(price*1000), price*1000, 1e-6, "价格是 0.001 的整数倍：%v", row)
		}
		require.Equal(t, math.Round(row.Volume), row.Volume)
		if row.Volume == 0 {
			// 5 分钟内没有成交的根：通达信给量为 0 的平盘根（样例里只有 12-01 11:40 这一根）。
			require.Equal(t, hkt("2026-12-01", "11:40").UTC(), row.BarStart)
			require.Zero(t, row.Amount)
			require.Equal(t, row.Open, row.Close)
			require.Equal(t, row.High, row.Low)
			continue
		}
		require.Positive(t, row.Amount)
	}
	require.Len(t, perDay, 11)
	require.Len(t, perDay["2026-11-20"], 40)
	for day, dayRows := range perDay {
		if day == "2026-11-20" {
			continue
		}
		require.Len(t, dayRows, 66, day)
		require.Equal(t, "09:30", dayRows[0].BarStart.In(hongKong).Format("15:04"), day)
		require.Equal(t, "11:55", dayRows[29].BarStart.In(hongKong).Format("15:04"), day)
		require.Equal(t, "13:00", dayRows[30].BarStart.In(hongKong).Format("15:04"), day)
		require.Equal(t, "15:55", dayRows[65].BarStart.In(hongKong).Format("15:04"), day)
	}
}

// fakeServer 模拟通达信 MAC 服务端：每个交易日 66 根，半日市下午也补满（量为 0 的平盘根）；时间标签是收盘时刻，
// 按“从最新一根往前数的偏移 + 根数”取。标的只在 market 下有数据（默认主板 31），别的市场编号取回为空。
// connect 记下每次建连选的主机，Close 记下断开次数，markets 记下每页请求的市场编号。
type fakeServer struct {
	market   uint8
	bars     []tdxwire.Bar
	requests [][2]int
	markets  []uint8
	hosts    []string
	closed   int
}

func newFakeServer(t *testing.T, from, to time.Time) *fakeServer {
	t.Helper()
	full, err := fullDayClock()
	require.NoError(t, err)
	real := sessionClock(t)
	buckets, err := full.Between(from.UTC(), to.UTC(), 100000)
	require.NoError(t, err)
	server := &fakeServer{market: hkMarket}
	for i, bucket := range buckets {
		price := 100 + float64(i%50)
		bar := tdxwire.Bar{Time: bucket.End.In(hongKong), Open: price, High: price + 1, Low: price - 1, Close: price + 0.5, Volume: 10, Amount: 100000}
		if _, ok, err := real.BucketAt(bucket.Start); err == nil && !ok {
			bar.Open, bar.High, bar.Low, bar.Volume, bar.Amount = bar.Close, bar.Close, bar.Close, 0, 0
		}
		server.bars = append(server.bars, bar)
	}
	return server
}

func (s *fakeServer) connect(_ context.Context, host string) (session, error) {
	s.hosts = append(s.hosts, host)
	return &fakeSession{server: s}, nil
}

type fakeSession struct{ server *fakeServer }

func (f *fakeSession) Bars(_ context.Context, market uint8, code string, offset, count int) ([]tdxwire.Bar, error) {
	if code != "00016" || count <= 0 || count > tdxwire.MACMaxBarsPerRequest {
		return nil, fmt.Errorf("unexpected page code=%s count=%d", code, count)
	}
	s := f.server
	s.requests = append(s.requests, [2]int{offset, count})
	s.markets = append(s.markets, market)
	end := len(s.bars) - offset
	if market != s.market || end <= 0 {
		return nil, nil
	}
	return append([]tdxwire.Bar(nil), s.bars[max(end-count, 0):end]...), nil
}

func (f *fakeSession) Close() error {
	f.server.closed++
	return nil
}

func newTestProvider(server *fakeServer, now time.Time, pageSize int) *Provider {
	provider := New(Config{Now: func() time.Time { return now }, MaxBarsPerRequest: pageSize})
	provider.connect = server.connect
	return provider
}

func klineRequest(start, end time.Time, limit int) marketdata.KlineRequest {
	return marketdata.KlineRequest{
		SubjectID: "00016.XHKG", ProviderSymbol: "00016", ExchangeID: "XHKG", Frequency: "5m", RequestID: "fetch",
		Limit: limit, StartTime: start.UTC(), EndTime: end.UTC(),
	}
}

func inRange(rows []marketdata.NormalizedKline, start, end time.Time) []marketdata.NormalizedKline {
	var out []marketdata.NormalizedKline
	for _, row := range rows {
		if !row.BarStart.Before(start.UTC()) && row.BarStart.Before(end.UTC()) {
			out = append(out, row)
		}
	}
	return out
}

// 区间整段早于半日市 2026-02-16：按通达信的数法（半日市也是 66 根）算偏移，一次取齐，不修正重取。
// 用港股日历的真实时钟算会偏新 36 根，起点一端缺根。分页时这次取数只建一个连接。
func TestFetchKlinesBeforeHalfDayReadsTheWindowInOneGo(t *testing.T) {
	now := hkt("2026-12-04", "16:30")
	start, end := hkt("2026-02-09", "00:00"), hkt("2026-02-14", "00:00")
	for _, tc := range []struct {
		pageSize int
		pages    int
	}{{700, 1}, {100, 4}} {
		server := newFakeServer(t, hkt("2026-01-02", "00:00"), now)
		rows, err := newTestProvider(server, now, tc.pageSize).FetchKlines(context.Background(), klineRequest(start, end, 330))
		require.NoError(t, err)
		got := inRange(rows, start, end)
		require.Len(t, got, 5*66, "02-09～02-13 五个整天")
		require.Equal(t, hkt("2026-02-09", "09:30").UTC(), rows[0].BarStart, "最旧一根就是区间起点")
		require.Len(t, rows, 5*66+1, "多取一根较新的：02-16 第一根")
		require.Len(t, server.requests, tc.pages, "一个窗口、不修正：%v", server.requests)
		require.Len(t, server.hosts, 1, "这次取数只建一个连接")
		require.Equal(t, 1, server.closed, "返回前断开")
	}
}

// 区间跨过半日市：服务端那天给 66 根，输出只留日历上的上午 30 根。
func TestFetchKlinesAcrossHalfDayDropsAfternoonPadding(t *testing.T) {
	now := hkt("2026-12-04", "16:30")
	start, end := hkt("2026-02-13", "00:00"), hkt("2026-02-21", "00:00")
	want, err := sessionClock(t).Between(start.UTC(), end.UTC(), 1000)
	require.NoError(t, err)
	server := newFakeServer(t, hkt("2026-01-02", "00:00"), now)
	padded := 0
	for _, bar := range server.bars {
		if bar.Time.Format(time.DateOnly) == "2026-02-16" {
			padded++
		}
	}
	require.Equal(t, 66, padded, "服务端在半日市补满 66 根")

	rows, err := newTestProvider(server, now, 700).FetchKlines(context.Background(), klineRequest(start, end, len(want)))
	require.NoError(t, err)
	got := inRange(rows, start, end)
	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, want[i].Start, got[i].BarStart)
	}
	var halfDay []marketdata.NormalizedKline
	for _, row := range got {
		if row.BarStart.In(hongKong).Format(time.DateOnly) == "2026-02-16" {
			halfDay = append(halfDay, row)
		}
	}
	require.Len(t, halfDay, 30)
	require.Equal(t, hkt("2026-02-16", "11:55").UTC(), halfDay[29].BarStart)
	require.Len(t, server.requests, 1, "%v", server.requests)
}

// 每次取数按进程内计数轮流选主机，各用一个连接。
func TestFetchKlinesRotatesHosts(t *testing.T) {
	now := hkt("2026-12-04", "16:30")
	server := newFakeServer(t, hkt("2026-11-02", "00:00"), now)
	provider := New(Config{Hosts: []string{"host-a", " host-b ", ""}, Now: func() time.Time { return now }})
	provider.connect = server.connect
	for range 2 {
		_, err := provider.FetchKlines(context.Background(), klineRequest(hkt("2026-12-04", "09:30"), hkt("2026-12-05", "00:00"), 66))
		require.NoError(t, err)
	}
	require.ElementsMatch(t, []string{"host-a", "host-b"}, server.hosts)
	require.Equal(t, 2, server.closed)
}

// 新股上市一周后一直停牌：按序号算出的偏移超过它的总根数，第一次取回为空，改为从最新一根取起把上市首周取全，
// 重取沿用同一个连接。没有任何数据的标的报“没有已收盘的 K 线”。
func TestFetchKlinesRefetchesFromNewestWhenWindowIsEmpty(t *testing.T) {
	now := hkt("2026-12-04", "16:30")
	start, end := hkt("2026-11-02", "09:30"), hkt("2026-11-07", "00:00")
	server := newFakeServer(t, hkt("2026-11-02", "00:00"), hkt("2026-11-07", "00:00"))
	rows, err := newTestProvider(server, now, 700).FetchKlines(context.Background(), klineRequest(start, end, 330))
	require.NoError(t, err)
	require.Len(t, inRange(rows, start, end), 330)
	require.Equal(t, start.UTC(), rows[0].BarStart)
	require.Zero(t, server.requests[len(server.requests)-1][0], "最后一次从最新一根取起：%v", server.requests)
	require.Len(t, server.hosts, 1, "修正重取沿用同一个连接")
	require.Equal(t, 1, server.closed)

	delisted := &fakeServer{market: hkMarket}
	_, err = newTestProvider(delisted, now, 700).FetchKlines(context.Background(), klineRequest(start, end, 330))
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.Less(t, len(delisted.requests), 20, "两个市场编号各取一遍，页数仍有限：%v", delisted.requests)
	require.Contains(t, delisted.markets, uint8(hkFundMarket))
}

// 房地产信托基金（00823 领展）在基金市场 49：主板 31 下一根都没有时改按 49 取，沿用同一个连接。
// 主板标的在 31 取到了就不碰 49；31 下有数据、只是区间内没有（区间整段在上市之前）时也不改市场。
func TestFetchKlinesFallsBackToFundMarket(t *testing.T) {
	now := hkt("2026-12-04", "16:30")
	start, end := hkt("2026-11-23", "00:00"), hkt("2026-11-28", "00:00")
	reit := newFakeServer(t, hkt("2026-11-02", "00:00"), now)
	reit.market = hkFundMarket
	rows, err := newTestProvider(reit, now, 700).FetchKlines(context.Background(), klineRequest(start, end, 330))
	require.NoError(t, err)
	require.Len(t, inRange(rows, start, end), 330)
	require.Equal(t, uint8(hkMarket), reit.markets[0], "先按主板 31 取")
	require.Equal(t, uint8(hkFundMarket), reit.markets[len(reit.markets)-1], "31 下一根都没有，改按 49")
	require.Len(t, reit.hosts, 1, "沿用同一个连接")
	require.Equal(t, 1, reit.closed)

	stock := newFakeServer(t, hkt("2026-11-02", "00:00"), now)
	_, err = newTestProvider(stock, now, 700).FetchKlines(context.Background(), klineRequest(start, end, 330))
	require.NoError(t, err)
	require.NotContains(t, stock.markets, uint8(hkFundMarket))

	listedLater := newFakeServer(t, hkt("2026-12-01", "00:00"), now)
	_, err = newTestProvider(listedLater, now, 700).FetchKlines(context.Background(), klineRequest(start, end, 330))
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "上市前的区间：行情源确实没有")
	require.NotContains(t, listedLater.markets, uint8(hkFundMarket), "31 下有数据，不改市场")
}

func TestFetchKlinesWrapsConnectFailureAsProtocolError(t *testing.T) {
	now := hkt("2026-12-04", "16:30")
	provider := New(Config{Now: func() time.Time { return now }})
	provider.connect = func(context.Context, string) (session, error) {
		return nil, fmt.Errorf("%w: login refused", marketdata.ErrTCP)
	}
	_, err := provider.FetchKlines(context.Background(), klineRequest(hkt("2026-12-04", "09:30"), hkt("2026-12-05", "00:00"), 66))
	require.ErrorIs(t, err, marketdata.ErrProtocol)
}

func TestFetchKlinesRejectsUnsupportedRequests(t *testing.T) {
	provider := New(Config{})
	provider.connect = func(context.Context, string) (session, error) { return nil, fmt.Errorf("must not connect") }
	base := klineRequest(hkt("2026-12-04", "09:30"), hkt("2026-12-05", "00:00"), 66)

	minute := base
	minute.Frequency = "1m"
	_, err := provider.FetchKlines(context.Background(), minute)
	require.ErrorIs(t, err, marketdata.ErrUnsupportedFrequency)

	otherSource := base
	otherSource.SourceID = "normal_7709"
	_, err = provider.FetchKlines(context.Background(), otherSource)
	require.ErrorIs(t, err, marketdata.ErrUnsupportedSymbol)

	badSubject := base
	badSubject.SubjectID = "700.XHKG"
	_, err = provider.FetchKlines(context.Background(), badSubject)
	require.ErrorIs(t, err, marketdata.ErrUnsupportedSymbol)
}

// 行情源目录用空的 Deps 构造时也要能用：主机、端口、限速、单页根数都有默认值；单页根数不超过协议上限 700。
func TestNewFillsDefaults(t *testing.T) {
	provider := New(Config{MaxBarsPerRequest: 800})
	descriptor := provider.Descriptor()
	require.Equal(t, "tdx", descriptor.ID)
	require.Equal(t, "mac_7727", descriptor.SourceID)
	require.Equal(t, []string{"116.205.135.205", "121.37.232.167"}, descriptor.Hosts)
	require.Equal(t, 7727, descriptor.Port)
	require.Equal(t, "tcp", descriptor.Transport)

	spec := provider.KlineSpec()
	require.Equal(t, []string{"stockhk"}, spec.Markets)
	require.Equal(t, []string{"5m"}, spec.Frequencies)
	require.Equal(t, 700, spec.MaxBarsPerRequest)
	require.Equal(t, marketdata.TimestampModeClose, spec.TimestampMode)
	require.Equal(t, 1095*24*time.Hour, spec.History.MaxLookback)
	require.Equal(t, time.Hour, spec.History.Delay, "声明 60 分钟数据延迟")
	require.Equal(t, 5.0, spec.RateLimit.RequestsPerSecond)
	require.Equal(t, 2, spec.RateLimit.MaxConcurrent)
	require.Equal(t, 10*time.Second, spec.RateLimit.RequestTimeout)
}

// 回归单测 [P1-1]：港股半日市（2026-12-24 圣诞前夕 12:00 收市，通达信下午补 36 根空根）盘后 17:30 补采 3 月小窗口
// （baseCount <= 35，如 1 小时 12 根），且标的 4～11 月间存在长停牌导致首轮偏移超出服务端总根数返回空：
// 回探 offset=0 时必须拉满整页 PageSize，绝不能因只取 min(baseCount, PageSize) 撞上 36 根下午补根全被 Normalize 丢弃
// 而误报 ErrNoClosedBar（避免补采误写永久 SourceAbsence）。
func TestFetchKlinesHalfDayAfternoonSmallBackfillDoesNotReturnNoClosedBar(t *testing.T) {
	now := hkt("2026-12-24", "17:30")
	// 构造 2026-01-02 ~ 2026-12-24 16:00 的完整港股服务端，但剔除 2026-04-01 ~ 2026-11-20（长停牌），
	// 使补采 2026-03-10 时首轮 plan.offset 远大于服务端实际总根数且 offset+baseCount > 9 页预算（触发 offset=0 探针）。
	full := newFakeServer(t, hkt("2026-01-02", "00:00"), hkt("2026-12-24", "16:05"))
	filtered := make([]tdxwire.Bar, 0, len(full.bars))
	for _, bar := range full.bars {
		day := bar.Time.In(hongKong).Format(time.DateOnly)
		if day >= "2026-04-01" && day <= "2026-11-20" {
			continue
		}
		filtered = append(filtered, bar)
	}
	full.bars = filtered

	// 确认服务端末尾 36 根确为 2026-12-24 半日市下午补根（全部会被 normalizeBars 丢弃）。
	tailNorm, err := normalizeBars(sessionClock(t), hkLocation(t), "00016.XHKG", "00016", full.bars[len(full.bars)-36:], now.UTC(), "check-tail")
	require.NoError(t, err)
	require.Empty(t, tailNorm, "末尾 36 根应全为半日市下午补根")

	// 1. 仅请求 1 小时 12 根（<= 35 根）：过去回探 offset=0 只取 13 根会全落进下午补根、误判 ErrNoClosedBar。
	start, end := hkt("2026-03-10", "09:30"), hkt("2026-03-10", "10:30")
	rows, err := newTestProvider(full, now, 700).FetchKlines(context.Background(), klineRequest(start, end, 12))
	require.NoError(t, err, "请求序列：%v", full.requests)
	got := inRange(rows, start, end)
	require.Len(t, got, 12)
	require.Equal(t, start.UTC(), got[0].BarStart)
	require.Equal(t, hkt("2026-03-10", "10:25").UTC(), got[len(got)-1].BarStart)
	require.LessOrEqual(t, len(full.requests), 9, "总页请求严格 <= 9：%v", full.requests)
	require.Len(t, full.hosts, 1)

	// 2. 即使单页大小极小（pageSize=20 < 36 根补根），offset=0 返回非空原始补根但归一化为空时，
	//    也不得误判 ErrNoClosedBar（只有真无原始根或触底才返回 ErrNoClosedBar）。
	full.requests, full.hosts, full.closed = nil, nil, 0
	_, smallErr := newTestProvider(full, now, 20).FetchKlines(context.Background(), klineRequest(start, end, 12))
	require.NotErrorIs(t, smallErr, marketdata.ErrNoClosedBar, "原始根非空且未触底时绝不能误报 ErrNoClosedBar")

	// 3. 回归 [P2-3]：当请求终点落在半日市下午补根时段（如 2026-02-16 16:00 或 2026-02-17 00:00）且后续存在停牌日（2026-06-01），
	//    港股 Provider 先把终点收紧至真实半日市 12:00，避免 lastWant 落进丢弃补根导致误报 ErrHistoryCoverage。
	nowHalf := hkt("2026-12-04", "16:30")
	srvHalf := newFakeServer(t, hkt("2026-01-02", "00:00"), nowHalf)
	kept := make([]tdxwire.Bar, 0, len(srvHalf.bars))
	for _, bar := range srvHalf.bars {
		if bar.Time.In(hongKong).Format(time.DateOnly) == "2026-06-01" {
			continue
		}
		kept = append(kept, bar)
	}
	srvHalf.bars = kept
	halfStart := hkt("2026-02-11", "09:30")
	for _, halfEnd := range []time.Time{hkt("2026-02-16", "16:00"), hkt("2026-02-17", "00:00")} {
		srvHalf.requests, srvHalf.hosts, srvHalf.closed = nil, nil, 0
		wantBuckets, wErr := sessionClock(t).Between(halfStart.UTC(), halfEnd.UTC(), 1000)
		require.NoError(t, wErr)
		gotRows, hErr := newTestProvider(srvHalf, nowHalf, 700).FetchKlines(context.Background(), klineRequest(halfStart, halfEnd, len(wantBuckets)))
		require.NoError(t, hErr, "半日市终点 %s 不应因停牌回归为 ErrHistoryCoverage：%v", halfEnd, srvHalf.requests)
		require.Len(t, inRange(gotRows, halfStart, halfEnd), len(wantBuckets))
	}
}
