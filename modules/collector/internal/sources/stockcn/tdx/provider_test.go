package tdx

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn/eastmoney"
	tdxwire "github.com/mooyang-code/moox/modules/collector/internal/tdx"
	"github.com/stretchr/testify/require"
)

func TestCategoryForFrequencyCoversSupportedA股Bars(t *testing.T) {
	tests := map[string]tdxwire.KlineCategory{
		"1m":  tdxwire.Category1Min,
		"5m":  tdxwire.Category5Min,
		"15m": tdxwire.Category15Min,
		"30m": tdxwire.Category30Min,
		"60m": tdxwire.Category60Min,
		"1d":  tdxwire.CategoryDay,
		"1w":  tdxwire.CategoryWeek,
		"1mo": tdxwire.CategoryMonth,
	}
	for frequency, want := range tests {
		t.Run(frequency, func(t *testing.T) {
			got, err := categoryForFrequency(frequency)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
	_, err := categoryForFrequency("2m")
	require.ErrorIs(t, err, marketdata.ErrUnsupportedFrequency)
}

func TestProviderDescriptorUsesNormalTDXSourceIdentity(t *testing.T) {
	provider := New(Config{Host: "quotes.example", Port: 7709})
	descriptor := provider.Descriptor()
	require.Equal(t, "tdx", descriptor.ID)
	require.Equal(t, "normal_7709", descriptor.SourceID)
	require.Equal(t, []string{"quotes.example"}, descriptor.Hosts)
}

var shanghai = time.FixedZone("Asia/Shanghai", 8*60*60)

func cst(day, clock string) time.Time {
	parsed, err := time.ParseInLocation("2006-01-02 15:04", day+" "+clock, shanghai)
	if err != nil {
		panic(err)
	}
	return parsed
}

func TestNormalizeBarsUsesCloseLabelsAndSourceIdentity(t *testing.T) {
	fetchedAt := time.Date(2026, 9, 1, 8, 0, 0, 0, time.UTC)
	bars := []tdxwire.Bar{{Time: cst("2026-09-01", "09:31"), Open: 10, High: 10.2, Low: 9.8, Close: 10.1, Volume: 1200, Amount: 12000}}
	rows, err := normalizeBars("600000.XSHG", "sh600000", "1m", bars, fetchedAt, "request-1")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "tdx", rows[0].ProviderID)
	require.Equal(t, "normal_7709", rows[0].SourceID)
	require.Equal(t, cst("2026-09-01", "09:30").UTC(), rows[0].BarStart, "标签 09:31 是 09:30 开盘那根")
	require.Equal(t, rows[0].BarStart.Add(time.Minute), rows[0].BarEnd)
	require.Equal(t, float64(1200), rows[0].Volume)
	require.Equal(t, float64(12000), rows[0].Amount)
}

func TestNormalizeBarsMapsLunchLabelToMorningLastBar(t *testing.T) {
	for frequency, want := range map[string]string{"5m": "11:25", "1m": "11:29"} {
		bars := []tdxwire.Bar{{Time: cst("2026-11-04", "13:00"), Open: 1, High: 1, Low: 1, Close: 1, Volume: 1, Amount: 1}}
		rows, err := normalizeBars("600519.XSHG", "sh600519", frequency, bars, time.Now().UTC(), "lunch")
		require.NoError(t, err)
		require.Equal(t, cst("2026-11-04", want).UTC(), rows[0].BarStart, frequency)
	}
	// 开盘标签 09:30 不往前一天找：原样换算成 09:25，交给写入边界按区间过滤。
	rows, err := normalizeBars("600519.XSHG", "sh600519", "5m", []tdxwire.Bar{{Time: cst("2026-11-04", "09:30"), Open: 1, High: 1, Low: 1, Close: 1, Volume: 1, Amount: 1}}, time.Now().UTC(), "open")
	require.NoError(t, err)
	require.Equal(t, cst("2026-11-04", "09:25").UTC(), rows[0].BarStart)
}

// testdata/security_bars_5m_600519_20261104.hex 是 2026-11-04 12:51（午休）从 shtdx.gtjas.com:7709 实际取回的
// 600519 最近 60 根 5m（category 0）解压后的 body；同一时刻东方财富 5m 的原始返回在 eastmoney/testdata。
// 两家归一化后逐根一致：开盘时刻、价格与成交量（股）逐位相同，成交额只差通达信 float32 的精度。
func TestRecordedTDX5mMatchesEastMoney(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "security_bars_5m_600519_20261104.hex"))
	require.NoError(t, err)
	body, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	bars, err := tdxwire.ParseSecurityBars(body, tdxwire.Category5Min, false)
	require.NoError(t, err)
	require.Len(t, bars, 60)
	require.Equal(t, cst("2026-11-04", "13:00"), bars[59].Time.In(shanghai), "午休时上午最后一根被标成 13:00")
	tdxRows, err := normalizeBars("600519.XSHG", "sh600519", "5m", bars, time.Now().UTC(), "tdx")
	require.NoError(t, err)

	eastBody, err := os.ReadFile(filepath.Join("..", "eastmoney", "testdata", "kline_5m_600519_20261104.json"))
	require.NoError(t, err)
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(eastBody)), Header: http.Header{}}, nil
	})}
	now := cst("2026-11-04", "12:51")
	eastRows, err := eastmoney.New(eastmoney.Config{HTTPClient: client, Now: func() time.Time { return now }}).FetchKlines(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", Frequency: "5m", Limit: 60, Now: now.UTC(), RequestID: "east",
	})
	require.NoError(t, err)
	require.Len(t, eastRows, len(tdxRows))
	// 时间对齐与单位：每一根的开盘、收盘时刻相同；整段成交量（股）合计相同。
	// 两家对贴近 5 分钟边界的个别成交归属不同（实测 60 根里 23 根差几百到几千股、开收盘价差几分），
	// 所以逐根只要求大多数完全相同，合计必须一致。
	identical := 0
	var tdxVolume, eastVolume float64
	for i := range tdxRows {
		left, right := tdxRows[i], eastRows[i]
		require.Equal(t, right.BarStart, left.BarStart, "第 %d 根", i)
		require.Equal(t, right.BarEnd, left.BarEnd, "第 %d 根", i)
		tdxVolume += left.Volume
		eastVolume += right.Volume
		if left.Open == right.Open && left.High == right.High && left.Low == right.Low && left.Close == right.Close && left.Volume == right.Volume {
			identical++
			require.InEpsilon(t, right.Amount, left.Amount, 1e-6, "第 %d 根成交额只差 float32 精度", i)
		}
	}
	require.InEpsilon(t, eastVolume, tdxVolume, 1e-3)
	require.GreaterOrEqual(t, identical, 35)
	// 当天开盘第一根（含 09:25 集合竞价）两家完全一致：673500 股。
	first := tdxRows[36]
	require.Equal(t, cst("2026-11-04", "09:30").UTC(), first.BarStart)
	require.Equal(t, eastRows[36], marketdata.NormalizedKline{
		SubjectID: first.SubjectID, ProviderID: "eastmoney", SourceID: "stockcn_http", ProviderSymbol: first.ProviderSymbol, Frequency: "5m",
		BarStart: first.BarStart, BarEnd: first.BarEnd, Open: first.Open, High: first.High, Low: first.Low, Close: first.Close,
		Volume: first.Volume, Amount: eastRows[36].Amount, ProviderTimestamp: first.BarEnd,
		FetchedAt: eastRows[36].FetchedAt, RequestID: "east",
	})
	require.Equal(t, 673500.0, first.Volume)
	require.Equal(t, cst("2026-11-04", "11:25").UTC(), tdxRows[59].BarStart)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// fakeServer 模拟通达信服务端：按交易时段生成 K 线（5m 或 1d），时间标签是收盘时刻；交易时段内最新一根是未收盘的那根。
type fakeServer struct {
	category tdxwire.KlineCategory
	bars     []tdxwire.Bar
	requests [][2]int
}

func newFakeServer(t *testing.T, from, now time.Time) *fakeServer {
	return newFakeServerFor(t, "5m", tdxwire.Category5Min, from, now)
}

func newFakeServerFor(t *testing.T, frequency string, category tdxwire.KlineCategory, from, now time.Time) *fakeServer {
	t.Helper()
	clock, err := markets.Clock("stockcn", frequency)
	require.NoError(t, err)
	buckets, err := clock.Between(from, now, 10000)
	require.NoError(t, err)
	server := &fakeServer{category: category}
	for i, bucket := range buckets {
		price := 100 + float64(i)
		server.bars = append(server.bars, tdxwire.Bar{Time: bucket.End.In(shanghai), Open: price, High: price + 1, Low: price - 1, Close: price + 0.5, Volume: 1000, Amount: 100000})
	}
	return server
}

func (s *fakeServer) page(_ context.Context, _ tdxwire.Market, _ string, category tdxwire.KlineCategory, start, count int) ([]tdxwire.Bar, error) {
	if category != s.category || count > tdxMaxBarsPerPage {
		return nil, fmt.Errorf("unexpected page category=%d count=%d", category, count)
	}
	s.requests = append(s.requests, [2]int{start, count})
	end := len(s.bars) - start
	if end <= 0 {
		return nil, nil
	}
	return append([]tdxwire.Bar(nil), s.bars[max(end-count, 0):end]...), nil
}

func TestFetchKlinesReadsTheRequestedWindowDuringTheSession(t *testing.T) {
	now := cst("2026-11-04", "10:07").Add(30 * time.Second) // 10:05 那根还没收盘
	for _, pageSize := range []int{800, 10} {
		server := newFakeServer(t, cst("2026-11-03", "09:30").UTC(), now.UTC())
		provider := New(Config{Now: func() time.Time { return now }, MaxBarsPerRequest: pageSize})
		provider.fetchPage = server.page
		fetch := func(req marketdata.KlineRequest) []marketdata.NormalizedKline {
			req.SubjectID, req.ProviderSymbol, req.ExchangeID, req.Frequency, req.RequestID = "600519.XSHG", "sh600519", "XSHG", "5m", "window"
			rows, err := provider.FetchKlines(context.Background(), req)
			require.NoError(t, err)
			return rows
		}

		// 周期提交：目标 10:00 那根，只要 1 根；服务端最新一根是未收盘的 10:05，不能当成目标。
		server.requests = nil
		rows := fetch(marketdata.KlineRequest{Limit: 1, StartTime: cst("2026-11-04", "10:00").UTC(), EndTime: cst("2026-11-04", "10:05").UTC()})
		require.Equal(t, [][2]int{{0, 2}}, server.requests)
		require.Len(t, rows, 1)
		require.Equal(t, cst("2026-11-04", "10:00").UTC(), rows[0].BarStart)

		// 补采前一天下午：按交易序号定位到那一段，而不是“现在往前 N 根”。
		server.requests = nil
		rows = fetch(marketdata.KlineRequest{Limit: 24, StartTime: cst("2026-11-03", "13:00").UTC(), EndTime: cst("2026-11-03", "15:00").UTC()})
		require.Equal(t, cst("2026-11-03", "13:00").UTC(), rows[0].BarStart)
		var inRange int
		for _, row := range rows {
			if !row.BarStart.Before(cst("2026-11-03", "13:00").UTC()) && row.BarStart.Before(cst("2026-11-03", "15:00").UTC()) {
				inRange++
			}
		}
		require.Equal(t, 24, inRange)
		require.Len(t, rows, 25, "多取一根较新的，容忍服务端还没生成新一根")
		if pageSize == 10 {
			require.Equal(t, [][2]int{{27, 5}, {17, 10}, {7, 10}}, server.requests, "超过单页上限时从最旧的一页起分页")
		} else {
			require.Equal(t, [][2]int{{7, 25}}, server.requests)
		}

		// 没有起始时间：取最新 Limit 根，未收盘那根不返回。
		server.requests = nil
		rows = fetch(marketdata.KlineRequest{Limit: 3})
		require.Len(t, rows, 3)
		require.Equal(t, cst("2026-11-04", "10:00").UTC(), rows[2].BarStart)
	}
}

func TestFetchKlinesDuringLunchUsesTheMorningLastBar(t *testing.T) {
	now := cst("2026-11-04", "11:30").Add(5 * time.Second)
	server := newFakeServer(t, cst("2026-11-04", "09:30").UTC(), now.UTC())
	// 午休时服务端把上午最后一根标成 13:00。
	server.bars[len(server.bars)-1].Time = cst("2026-11-04", "13:00")
	provider := New(Config{Now: func() time.Time { return now }})
	provider.fetchPage = server.page
	rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG", Frequency: "5m", RequestID: "lunch", Limit: 1,
		StartTime: cst("2026-11-04", "11:25").UTC(), EndTime: cst("2026-11-04", "11:30").UTC(),
	})
	require.NoError(t, err)
	require.Equal(t, [][2]int{{0, 1}}, server.requests)
	require.Len(t, rows, 1)
	require.Equal(t, cst("2026-11-04", "11:25").UTC(), rows[0].BarStart)
}

// 日线、周线、月线的键是日期键：日线是交易日期的 UTC 零点，周线是所在周周一，月线是当月 1 日（都按 UTC 零点），
// 能通过采集的统一校验。
func TestNormalizeBarsDailyUsesDateKeys(t *testing.T) {
	bar := tdxwire.Bar{Time: cst("2026-11-10", "15:00"), Open: 1438.23, High: 1444.5, Low: 1431.26, Close: 1439, Volume: 2303784, Amount: 3316078848}
	fetchedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) // 三个周期都已收盘，未收盘的根不返回
	for frequency, want := range map[string]time.Time{
		"1d":  time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
		"1w":  time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC), // 2026-11-10 是周二，所在周的周一是 11-09
		"1mo": time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
	} {
		rows, err := normalizeBars("600519.XSHG", "sh600519", frequency, []tdxwire.Bar{bar}, fetchedAt, "daily")
		require.NoError(t, err, frequency)
		require.Equal(t, want, rows[0].BarStart, frequency)
		require.NoError(t, marketdata.ValidateNormalizedKline(rows[0]), frequency)
	}
	rows, err := normalizeBars("600519.XSHG", "sh600519", "1d", []tdxwire.Bar{bar}, fetchedAt, "daily")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC), rows[0].BarEnd, "日线的 bar_end 是键加 24 小时")
	require.Equal(t, cst("2026-11-10", "15:00").UTC(), rows[0].ProviderTimestamp)
	require.Equal(t, 2303784.0, rows[0].Volume)
}

// 1h 归一化：A 股一天 4 根（10:30/11:30/14:00/15:00 标签换为 01:30Z/02:30Z/05:00Z/06:00Z），均通过统一校验；
// 午休期间 11:30 被标成 13:00 的特例同样归到上午末根 02:30Z。
func TestNormalizeBars1hFollowsSessionClock(t *testing.T) {
	bars := []tdxwire.Bar{
		{Time: cst("2026-12-02", "10:30"), Open: 1470.58, High: 1476.80, Low: 1462.00, Close: 1470.05, Volume: 1274400, Amount: 1870761013},
		{Time: cst("2026-12-02", "11:30"), Open: 1470.05, High: 1494.74, Low: 1469.32, Close: 1486.07, Volume: 1098400, Amount: 1631894766},
		{Time: cst("2026-12-02", "14:00"), Open: 1485.20, High: 1494.57, Low: 1481.45, Close: 1489.06, Volume: 842700, Amount: 1254019814},
		{Time: cst("2026-12-02", "15:00"), Open: 1488.74, High: 1490.96, Low: 1481.78, Close: 1481.78, Volume: 769000, Amount: 1143251609},
	}
	fetchedAt := cst("2026-12-02", "16:00").UTC()
	rows, err := normalizeBars("600519.XSHG", "sh600519", "1h", bars, fetchedAt, "cn-1h")
	require.NoError(t, err)
	require.Len(t, rows, 4)
	wantStarts := []time.Time{
		time.Date(2026, 12, 2, 1, 30, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 2, 30, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC),
	}
	for i, row := range rows {
		require.Equal(t, wantStarts[i], row.BarStart)
		require.Equal(t, wantStarts[i].Add(time.Hour), row.BarEnd)
		require.NoError(t, marketdata.ValidateNormalizedKline(row))
	}

	// 午休期间服务端把 11:30 标为 13:00 时，也归到 10:30-11:30（02:30Z）这一根。
	lunchRows, err := normalizeBars("600519.XSHG", "sh600519", "1h", []tdxwire.Bar{
		{Time: cst("2026-12-02", "13:00"), Open: 1470.05, High: 1494.74, Low: 1469.32, Close: 1486.07, Volume: 1098400, Amount: 1631894766},
	}, cst("2026-12-02", "12:00").UTC(), "cn-1h-lunch")
	require.NoError(t, err)
	require.Len(t, lunchRows, 1)
	require.Equal(t, time.Date(2026, 12, 2, 2, 30, 0, 0, time.UTC), lunchRows[0].BarStart)
}

// 2026-11-11 从 shtdx.gtjas.com:7709 实际取回的 600519 日线（category 4，2025-11-03～2025-11-14 共 10 个交易日），
// 与同一时刻东方财富 klt=101 的原始返回（eastmoney/testdata/kline_1d_600519_20251103_20251115.json）逐根比对：
// 键与开高低收完全相同；东方财富的成交量以手为单位，换成股后与通达信差在 100 股以内；成交额只差通达信 float32 的精度。
func TestTDXDailyMatchesRecordedEastMoney(t *testing.T) {
	type daily struct {
		day                    string
		open, high, low, close float64
		volume, amount         float64
	}
	recorded := []daily{
		{"2025-11-03", 1431, 1448, 1420.1, 1435, 3454766, 4.94531072e+09},
		{"2025-11-04", 1435.1, 1435.78, 1423.78, 1429, 2656572, 3.793892864e+09},
		{"2025-11-05", 1425.89, 1430.99, 1420.01, 1420.08, 3447527, 4.908475392e+09},
		{"2025-11-06", 1430, 1441.45, 1429.99, 1435.13, 3834782, 5.505960448e+09},
		{"2025-11-07", 1435.11, 1439.78, 1431.11, 1433.33, 1886139, 2.70499584e+09},
		{"2025-11-10", 1435, 1463.69, 1434.98, 1462.3, 4945154, 7.181246464e+09},
		{"2025-11-11", 1462, 1462.18, 1447, 1458.99, 2669156, 3.882776832e+09},
		{"2025-11-12", 1459.98, 1478.36, 1459.21, 1465.15, 3299210, 4.849073152e+09},
		{"2025-11-13", 1462.12, 1473.58, 1458, 1470.38, 3117923, 4.569178112e+09},
		{"2025-11-14", 1470, 1478.95, 1456.3, 1456.6, 2747306, 4.031007232e+09},
	}
	bars := make([]tdxwire.Bar, 0, len(recorded))
	for _, item := range recorded {
		bars = append(bars, tdxwire.Bar{Time: cst(item.day, "15:00"), Open: item.open, High: item.high, Low: item.low, Close: item.close, Volume: item.volume, Amount: item.amount})
	}
	tdxRows, err := normalizeBars("600519.XSHG", "sh600519", "1d", bars, time.Now().UTC(), "tdx")
	require.NoError(t, err)

	eastBody, err := os.ReadFile(filepath.Join("..", "eastmoney", "testdata", "kline_1d_600519_20251103_20251115.json"))
	require.NoError(t, err)
	client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(eastBody)), Header: http.Header{}}, nil
	})}
	now := cst("2026-11-11", "18:00")
	eastRows, err := eastmoney.New(eastmoney.Config{HTTPClient: client, Now: func() time.Time { return now }}).FetchKlines(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", Frequency: "1d", Limit: 12, Now: now.UTC(), RequestID: "east",
		StartTime: time.Date(2025, 11, 3, 0, 0, 0, 0, time.UTC), EndTime: time.Date(2025, 11, 15, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Len(t, eastRows, len(tdxRows))
	for i := range tdxRows {
		left, right := tdxRows[i], eastRows[i]
		require.Equal(t, right.BarStart, left.BarStart, "第 %d 根", i)
		require.Equal(t, right.BarEnd, left.BarEnd, "第 %d 根", i)
		require.Equal(t, []float64{right.Open, right.High, right.Low, right.Close}, []float64{left.Open, left.High, left.Low, left.Close}, "第 %d 根", i)
		require.InDelta(t, right.Volume, left.Volume, 100, "第 %d 根成交量差在一手以内", i)
		require.InEpsilon(t, right.Amount, left.Amount, 1e-6, "第 %d 根成交额只差 float32 精度", i)
	}
	require.Equal(t, time.Date(2025, 11, 3, 0, 0, 0, 0, time.UTC), tdxRows[0].BarStart)
}

// 日线从最新一根取到区间起点：能取到指定的老区间，区间之后停过牌也不缺根。
func TestFetchKlinesDailyReadsTheRequestedDays(t *testing.T) {
	day := func(value string) time.Time {
		parsed, err := time.Parse(time.DateOnly, value)
		require.NoError(t, err)
		return parsed
	}
	fetchAt := func(now time.Time, pageSize int) (*fakeServer, func(marketdata.KlineRequest) []marketdata.NormalizedKline) {
		server := newFakeServerFor(t, "1d", tdxwire.CategoryDay, day("2024-01-02"), now.UTC())
		provider := New(Config{Now: func() time.Time { return now }, MaxBarsPerRequest: pageSize})
		provider.fetchPage = server.page
		return server, func(req marketdata.KlineRequest) []marketdata.NormalizedKline {
			req.SubjectID, req.ProviderSymbol, req.ExchangeID, req.Frequency, req.RequestID = "600519.XSHG", "sh600519", "XSHG", "1d", "daily"
			rows, err := provider.FetchKlines(context.Background(), req)
			require.NoError(t, err)
			return rows
		}
	}

	// 周期提交：交易日 2026-11-10 的日线在 11-11 00:00 UTC（北京时间 08:00）到期，此时服务端最新一根就是它。
	server, fetch := fetchAt(cst("2026-11-11", "08:00").Add(5*time.Second), 800)
	rows := fetch(marketdata.KlineRequest{Limit: 1, StartTime: day("2026-11-10"), EndTime: day("2026-11-11")})
	require.Equal(t, [][2]int{{0, 2}}, server.requests, "多取一根较旧的")
	require.Len(t, rows, 2)
	require.Equal(t, day("2026-11-10"), rows[1].BarStart)

	for _, pageSize := range []int{800, 100} {
		// 补采一年前的两周：从最新一根取起，一直取到区间起点，区间之后的部分留给管线截掉。
		server, fetch = fetchAt(cst("2026-11-11", "08:00").Add(5*time.Second), pageSize)
		rows = fetch(marketdata.KlineRequest{Limit: 12, StartTime: day("2025-11-03"), EndTime: day("2025-11-15")})
		require.Equal(t, day("2025-11-03"), rows[1].BarStart, "起点之前多取一根")
		require.Equal(t, day("2026-11-10"), rows[len(rows)-1].BarStart)
		require.Equal(t, 0, server.requests[len(server.requests)-1][0], "最新的一页从偏移 0 取起：%v", server.requests)

		// 起点落在非交易日（2025-11-01 是周六）：从其后第一个交易日取起。
		rows = fetch(marketdata.KlineRequest{Limit: 3, StartTime: day("2025-11-01"), EndTime: day("2025-11-04")})
		require.Equal(t, day("2025-11-03"), rows[1].BarStart)

		// 补最近一年：超过单页上限时分页，首尾都在。
		server.requests = nil
		rows = fetch(marketdata.KlineRequest{Limit: 366, StartTime: day("2025-11-11"), EndTime: day("2026-11-11")})
		require.Equal(t, day("2025-11-11"), rows[1].BarStart)
		require.Equal(t, day("2026-11-10"), rows[len(rows)-1].BarStart)
		if pageSize == 100 {
			require.Greater(t, len(server.requests), 1)
		} else {
			require.Len(t, server.requests, 1)
		}
	}

	// 标的在补采区间之后停牌 5 个交易日：服务端少 5 根，区间内的 10 根仍然取全。
	server, fetch = fetchAt(cst("2026-11-11", "08:00").Add(5*time.Second), 800)
	kept := server.bars[:0]
	for _, bar := range server.bars {
		if date := bar.Time.Format(time.DateOnly); date < "2026-10-12" || date > "2026-10-16" {
			kept = append(kept, bar)
		}
	}
	require.Len(t, kept, len(server.bars)-5)
	server.bars = kept
	rows = fetch(marketdata.KlineRequest{Limit: 12, StartTime: day("2025-11-03"), EndTime: day("2025-11-15")})
	require.False(t, rows[0].BarStart.After(day("2025-11-03")))
	inRange := 0
	for _, row := range rows {
		if !row.BarStart.Before(day("2025-11-03")) && row.BarStart.Before(day("2025-11-15")) {
			inRange++
		}
	}
	require.Equal(t, 10, inRange)

	// 交易时段内服务端最新一根是当天未收盘的那根：目标是上一交易日，未收盘那根不返回。
	server, fetch = fetchAt(cst("2026-11-11", "10:07"), 800)
	rows = fetch(marketdata.KlineRequest{Limit: 1, StartTime: day("2026-11-10"), EndTime: day("2026-11-11")})
	require.Equal(t, [][2]int{{0, 3}}, server.requests)
	require.Len(t, rows, 2)
	require.Equal(t, day("2026-11-10"), rows[1].BarStart)
}

// 08:00 取日线时服务端在最新位置给一根价格为 0 的当天占位根：它还没收盘，跳过，不让整次取数报错。
func TestFetchKlinesSkipsUnclosedPlaceholderBar(t *testing.T) {
	now := cst("2026-11-11", "08:00").Add(5 * time.Second)
	from, err := time.Parse(time.DateOnly, "2026-11-02")
	require.NoError(t, err)
	server := newFakeServerFor(t, "1d", tdxwire.CategoryDay, from, now.UTC())
	closedBars := len(server.bars)
	server.bars = append(server.bars, tdxwire.Bar{Time: cst("2026-11-11", "15:00")})
	provider := New(Config{Now: func() time.Time { return now }})
	provider.fetchPage = server.page
	rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG", Frequency: "1d", RequestID: "placeholder",
		Limit: 1, StartTime: from.AddDate(0, 0, 8), EndTime: from.AddDate(0, 0, 9),
	})
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	require.LessOrEqual(t, len(rows), closedBars)
	require.Equal(t, from.AddDate(0, 0, 8), rows[len(rows)-1].BarStart, "最后一根是 11-10，占位根不返回")

	// 已收盘的根价格为 0 仍然报错。
	server.bars[closedBars-1].Close = 0
	_, err = provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG", Frequency: "1d", RequestID: "bad",
		Limit: 1, StartTime: from.AddDate(0, 0, 8), EndTime: from.AddDate(0, 0, 9),
	})
	require.Error(t, err)
}

func TestKlineSpecDeclaresDailyLookbackBeyondOneYear(t *testing.T) {
	spec := New(Config{}).KlineSpec()
	require.GreaterOrEqual(t, spec.HistoryFor("1d").MaxLookback, 800*24*time.Hour)
	require.Equal(t, 365*24*time.Hour, spec.HistoryFor("5m").MaxLookback)
	require.Equal(t, 90*24*time.Hour, spec.HistoryFor("1m").MaxLookback)
}

// 标的在补采区间之后停牌 5 个交易日：服务端少了这几天的日内 K 线，按市场交易序号算出的窗口会整体偏旧。
// 取数要发现并修正，区间内的根要取全；不能写入前半段报成功（之后会被补采记成“行情源没有”）。
func TestFetchKlinesIntradayCorrectsWindowAfterLaterSuspension(t *testing.T) {
	now := cst("2026-12-03", "16:00")
	for _, tc := range []struct {
		frequency string
		category  tdxwire.KlineCategory
		perDay    int
	}{
		{"5m", tdxwire.Category5Min, 48},
		{"1h", tdxwire.Category60Min, 4},
	} {
		server := newFakeServerFor(t, tc.frequency, tc.category, cst("2026-08-03", "09:30").UTC(), now.UTC())
		kept := server.bars[:0]
		for _, bar := range server.bars {
			if date := bar.Time.Format(time.DateOnly); date < "2026-10-12" || date > "2026-10-16" {
				kept = append(kept, bar)
			}
		}
		server.bars = kept
		provider := New(Config{Now: func() time.Time { return now }, MaxBarsPerRequest: 800})
		provider.fetchPage = server.page
		start, end := cst("2026-08-03", "00:00").UTC(), cst("2026-08-15", "00:00").UTC()
		rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
			SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG", Frequency: tc.frequency, RequestID: "suspended",
			Limit: 10 * tc.perDay, StartTime: start, EndTime: end,
		})
		require.NoError(t, err, tc.frequency)
		inRange := 0
		for _, row := range rows {
			if !row.BarStart.Before(start) && row.BarStart.Before(end) {
				inRange++
			}
		}
		require.Equal(t, 10*tc.perDay, inRange, "%s：区间内 10 个交易日都要取全", tc.frequency)
		require.Len(t, server.requests, 2, "%s：修正一次就够：%v", tc.frequency, server.requests)
	}
}

// 新股上市一周后长期停牌：按市场交易序号算出的偏移超过它自己的总根数，第一次取回为空。
// 要改为从最新一根取起把上市首周取全，不能报“没有已收盘的 K 线”（补采会记成行情源确认没有）；
// 真没有数据的标的（已退市）、区间整段在上市之前的分块，多取几页后仍报“没有已收盘的 K 线”。
func TestFetchKlinesIntradayRefetchesFromNewestWhenWindowIsEmpty(t *testing.T) {
	now := cst("2026-12-03", "16:00")
	// 起点取上市首根的开始时刻：管线的覆盖校验要求最旧一根不晚于起点。
	start, end := cst("2026-08-03", "09:30").UTC(), cst("2026-08-08", "00:00").UTC()
	for _, tc := range []struct {
		frequency string
		category  tdxwire.KlineCategory
		perDay    int
	}{
		{"5m", tdxwire.Category5Min, 48},
		{"1h", tdxwire.Category60Min, 4},
	} {
		request := marketdata.KlineRequest{
			SubjectID: "688999.XSHG", ProviderSymbol: "sh688999", ExchangeID: "XSHG", Frequency: tc.frequency, RequestID: "listed-then-suspended",
			Limit: 5 * tc.perDay, StartTime: start, EndTime: end,
		}
		server := newFakeServerFor(t, tc.frequency, tc.category, cst("2026-08-03", "09:30").UTC(), now.UTC())
		kept := server.bars[:0]
		for _, bar := range server.bars {
			if date := bar.Time.Format(time.DateOnly); date < "2026-08-10" || date > "2026-09-30" {
				kept = append(kept, bar)
			}
		}
		server.bars = kept
		provider := New(Config{Now: func() time.Time { return now }, MaxBarsPerRequest: 800})
		provider.fetchPage = server.page
		rows, err := provider.FetchKlines(context.Background(), request)
		require.NoError(t, err, tc.frequency)
		inRange := 0
		for _, row := range rows {
			if !row.BarStart.Before(start) && row.BarStart.Before(end) {
				inRange++
			}
		}
		require.Equal(t, 5*tc.perDay, inRange, "%s：上市首周 5 个交易日都要取全", tc.frequency)
		require.Equal(t, start, rows[0].BarStart, "%s：最旧一根就是上市首根，覆盖校验能过", tc.frequency)
		require.Zero(t, server.requests[len(server.requests)-1][0], "%s：最后一次从最新一根取起：%v", tc.frequency, server.requests)

		// 10-08 才上市：08-03～08-08 整段在上市之前，从最新取起后最旧一根也晚于区间终点，仍是行情源确实没有。
		listedLater := newFakeServerFor(t, tc.frequency, tc.category, cst("2026-10-08", "09:30").UTC(), now.UTC())
		provider.fetchPage = listedLater.page
		_, err = provider.FetchKlines(context.Background(), request)
		require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "%s：上市前的分块记行情源没有：%v", tc.frequency, listedLater.requests)

		// 上市一周后停牌、一直停到现在：区间落在停牌期内，全部历史里没有一根在区间内，同样是行情源确实没有。
		stillSuspended := newFakeServerFor(t, tc.frequency, tc.category, cst("2026-08-03", "09:30").UTC(), cst("2026-08-08", "00:00").UTC())
		provider.fetchPage = stillSuspended.page
		inSuspension := request
		inSuspension.StartTime, inSuspension.EndTime = cst("2026-08-17", "09:30").UTC(), cst("2026-08-22", "00:00").UTC()
		_, err = provider.FetchKlines(context.Background(), inSuspension)
		require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "%s：整段停牌的分块记行情源没有：%v", tc.frequency, stillSuspended.requests)

		delisted := &fakeServer{category: tc.category}
		provider.fetchPage = delisted.page
		_, err = provider.FetchKlines(context.Background(), request)
		require.ErrorIs(t, err, marketdata.ErrNoClosedBar, tc.frequency)
		require.Less(t, len(delisted.requests), 10, "%s：没有数据时多取的页数有限：%v", tc.frequency, delisted.requests)
	}
}

// 盘中服务端还没生成正在形成的那根：窗口最新一根正好是区间内最后一根，区间已经取全，不能为此多取一次。
func TestFetchKlinesIntradayNoRefetchWhenFormingBarMissing(t *testing.T) {
	now := cst("2026-11-04", "10:05").Add(500 * time.Millisecond)
	server := newFakeServer(t, cst("2026-11-03", "09:30").UTC(), cst("2026-11-04", "10:05").UTC())
	provider := New(Config{Now: func() time.Time { return now }})
	provider.fetchPage = server.page
	rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG", Frequency: "5m", RequestID: "forming",
		Limit: 1, StartTime: cst("2026-11-04", "09:55").UTC(), EndTime: cst("2026-11-04", "10:00").UTC(),
	})
	require.NoError(t, err)
	require.Len(t, server.requests, 1, "%v", server.requests)
	require.Equal(t, cst("2026-11-04", "09:55").UTC(), rows[len(rows)-1].BarStart)
}

// 多段分散长停牌端到端测试：A 股 Provider 每页对应 1 次 TCP 建连，验证 3 次线性平移未命中后走有界二分兜底（探针 <= 5、总建连 <= 9）完整命中目标窗口。
func TestFetchKlinesIntradayMultiSegmentSuspensionsBinaryFallback(t *testing.T) {
	now := cst("2026-12-03", "16:00")
	clock, err := markets.Clock("stockcn", "5m")
	require.NoError(t, err)
	buckets, err := clock.Between(cst("2026-01-05", "09:30").UTC(), now.UTC(), 50000)
	require.NoError(t, err)

	server := &fakeServer{category: tdxwire.Category5Min}
	for i, b := range buckets {
		day := b.Start.In(shanghai).Format(time.DateOnly)
		if (day >= "2026-02-09" && day <= "2026-03-04") ||
			(day >= "2026-04-20" && day <= "2026-05-22") ||
			(day >= "2026-07-06" && day <= "2026-08-21") ||
			(day >= "2026-09-21" && day <= "2026-11-13") {
			continue
		}
		price := 50 + float64(i%50)*0.1
		server.bars = append(server.bars, tdxwire.Bar{
			Time: b.End.In(shanghai), Open: price, High: price + 1, Low: price - 1, Close: price + 0.2, Volume: 1000, Amount: 100000,
		})
	}

	provider := New(Config{Now: func() time.Time { return now }, MaxBarsPerRequest: 800})
	provider.fetchPage = server.page
	start, end := cst("2026-06-15", "09:30").UTC(), cst("2026-06-16", "00:00").UTC()
	rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG", Frequency: "5m", RequestID: "multi-suspension",
		Limit: 48, StartTime: start, EndTime: end,
	})
	require.NoError(t, err)
	require.Greater(t, len(server.requests), 4, "3 次线性 windowShift 必须未命中并进入二分兜底：%v", server.requests)
	require.LessOrEqual(t, len(server.requests)-4, 5, "二分探针次数必须严格 <= 5：%v", server.requests)
	require.LessOrEqual(t, len(server.requests), 9, "总建连/请求数必须严格 <= 9：%v", server.requests)

	inRange := 0
	for _, row := range rows {
		if !row.BarStart.Before(start) && row.BarStart.Before(end) {
			inRange++
		}
	}
	require.Equal(t, 48, inRange, "2026-06-15 全天 48 根 5m 必须完整返回")
}
