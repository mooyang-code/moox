package okx

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

var testLatest = time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)

func minuteMarket(t *testing.T) candleMarket {
	return candleMarket{t: t, step: time.Minute, listing: testLatest.Add(-5000 * time.Minute), latest: testLatest, recent: 500}
}

func openTimes(t *testing.T, rows []candle) []int64 {
	t.Helper()
	out := make([]int64, 0, len(rows))
	for _, row := range rows {
		openMS, err := row.openTime()
		require.NoError(t, err)
		out = append(out, openMS)
	}
	return out
}

// requireContiguous 断言开盘时间从 from 起每 step 一根、共 count 根、升序不缺。
func requireContiguous(t *testing.T, times []int64, from time.Time, step time.Duration, count int) {
	t.Helper()
	require.Len(t, times, count)
	for i, openMS := range times {
		require.Equal(t, from.Add(time.Duration(i)*step).UnixMilli(), openMS, "第 %d 根", i)
	}
}

func paths(requests []fakeRequest) []string {
	out := make([]string, 0, len(requests))
	for _, request := range requests {
		out = append(out, request.path+"?limit="+request.query.Get("limit"))
	}
	return out
}

// 实时取一期：start=目标期、end=下一期、limit=1，一页 limit=1；目标期还没定稿时不返回。
func TestFetchCandlesTakesOneClosedBar(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	market := minuteMarket(t)
	fake := &fakeOKX{handle: market.handle}
	target := testLatest.Add(-time.Minute)
	rows, err := fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "BTC-USDT", frequency: marketdata.FrequencyMinute, start: target, end: target.Add(time.Minute), limit: 1})
	require.NoError(t, err)
	requireContiguous(t, openTimes(t, rows), target, time.Minute, 1)
	require.Equal(t, []string{pathCandles + "?limit=1"}, paths(fake.log()))
	require.Equal(t, strconv.FormatInt(testLatest.UnixMilli(), 10), fake.log()[0].query.Get("after"))
	require.Equal(t, url.Values{"instId": {"BTC-USDT"}, "bar": {"1m"}, "limit": {"1"}, "after": {strconv.FormatInt(testLatest.UnixMilli(), 10)}}, fake.log()[0].query)

	rows, err = fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "BTC-USDT", frequency: marketdata.FrequencyMinute, start: testLatest, end: testLatest.Add(time.Minute), limit: 1})
	require.NoError(t, err)
	require.Empty(t, rows, "最新一根 confirm=0，不收")
}

// 补一段跨 candles（只有最近 500 根）与 history-candles 的区间：candles 不足一页时从同一游标切到 history-candles，不漏根。
func TestFetchCandlesSwitchesToHistoryWithoutGaps(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	market := minuteMarket(t)
	fake := &fakeOKX{handle: market.handle}
	start, end := testLatest.Add(-1000*time.Minute), testLatest.Add(-100*time.Minute)
	rows, err := fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "BTC-USDT-SWAP", frequency: marketdata.FrequencyMinute, start: start, end: end, limit: 900})
	require.NoError(t, err)
	requireContiguous(t, openTimes(t, rows), start, time.Minute, 900)
	require.Equal(t, []string{
		pathCandles + "?limit=300", pathCandles + "?limit=300",
		pathHistoryCandles + "?limit=300", pathHistoryCandles + "?limit=201",
	}, paths(fake.log()))
	log := fake.log()
	require.Equal(t, log[1].query.Get("after"), strconv.FormatInt(end.Add(-300*time.Minute).UnixMilli(), 10))
	require.Equal(t, strconv.FormatInt(testLatest.Add(-499*time.Minute).UnixMilli(), 10), log[2].query.Get("after"), "从 candles 最早的那根接着翻")
}

// 起点早于上市时间：history-candles 翻到空页才停，返回上市以来的部分。
func TestFetchCandlesStopsAtListing(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	market := minuteMarket(t)
	fake := &fakeOKX{handle: market.handle}
	start := market.listing.Add(-100 * time.Minute)
	rows, err := fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "NEW-USDT", frequency: marketdata.FrequencyMinute, start: start, end: market.listing.Add(50 * time.Minute), limit: 150})
	require.NoError(t, err)
	requireContiguous(t, openTimes(t, rows), market.listing, time.Minute, 50)
	require.Equal(t, []string{pathCandles + "?limit=150", pathHistoryCandles + "?limit=150", pathHistoryCandles + "?limit=100"}, paths(fake.log()),
		"candles 没有这段，切到 history-candles；不足一页还要再翻一页，空页才停")
}

// 单页上限变小（这里每页只给 150 根）：不足一页不当成到了上市时间，接着翻；翻页次数用完还没取完时报协议错误，不悄悄少数据。
func TestFetchCandlesKeepsPagingPastShortPages(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	market := minuteMarket(t)
	fake := &fakeOKX{handle: func(path string, query url.Values) okxReply {
		reply := market.handle(path, query)
		if rows, ok := reply.Data.([][]string); ok && len(rows) > 150 {
			reply.Data = rows[:150]
		}
		return reply
	}}
	start := testLatest.Add(-3000 * time.Minute)
	rows, err := fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "BTC-USDT", frequency: marketdata.FrequencyMinute, start: start, end: start.Add(300 * time.Minute), limit: 300})
	require.NoError(t, err)
	requireContiguous(t, openTimes(t, rows), start, time.Minute, 300)

	fake.requests = nil
	_, err = fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "BTC-USDT", frequency: marketdata.FrequencyMinute, start: start, end: start.Add(1000 * time.Minute), limit: 1000})
	require.ErrorIs(t, err, marketdata.ErrProtocol)
	require.Len(t, fake.log(), 1000/maxPageBars+3)
}

// 有起点时只取从起点起的 limit 根（终点收到第 limit 根之后）；没有起点时取最近的 limit 根定稿 K 线。
func TestFetchCandlesLimitSemantics(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	market := minuteMarket(t)
	fake := &fakeOKX{handle: market.handle}
	start := testLatest.Add(-200 * time.Minute)
	rows, err := fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "BTC-USDT", frequency: marketdata.FrequencyMinute, start: start, limit: 10})
	require.NoError(t, err)
	requireContiguous(t, openTimes(t, rows), start, time.Minute, 10)
	require.Equal(t, []string{pathCandles + "?limit=10"}, paths(fake.log()))

	fake = &fakeOKX{handle: market.handle}
	rows, err = fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "BTC-USDT", frequency: marketdata.FrequencyMinute, limit: 5})
	require.NoError(t, err)
	requireContiguous(t, openTimes(t, rows), testLatest.Add(-5*time.Minute), time.Minute, 5)
	require.Equal(t, []string{pathCandles + "?limit=6"}, paths(fake.log()), "多要一根：最新一根可能还没定稿")
	require.Empty(t, fake.log()[0].query.Get("after"))
}

// 翻页没有往前（返回的最早一根不早于游标）按协议错误报出，不死循环。
func TestFetchCandlesRejectsAPageThatDoesNotMoveBack(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	stuck := candleMarket{t: t, step: time.Minute, listing: testLatest.Add(-5000 * time.Minute), latest: testLatest, recent: 5000}
	fake := &fakeOKX{handle: func(path string, query url.Values) okxReply {
		return okxReply{Data: [][]string{stuck.row(testLatest.Add(-time.Minute).UnixMilli())}}
	}}
	_, err := fetchCandles(context.Background(), fake, defaultDomain, candleRange{instID: "BTC-USDT", frequency: marketdata.FrequencyMinute, start: testLatest.Add(-100 * time.Minute), end: testLatest.Add(-time.Minute), limit: 99})
	require.ErrorIs(t, err, marketdata.ErrProtocol)
}

// 适配器：现货成交量取 vol，永续取 volCcy（vol 是张数）；成交额取 volCcyQuote；没有成交笔数；提供方时间取收盘时刻。
func TestFetchKlinesNormalizesSpotAndSwap(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	market := minuteMarket(t)
	fetchedAt := testLatest.Add(3 * time.Second)
	target := testLatest.Add(-time.Minute)
	for _, test := range []struct {
		instrument marketdata.InstrumentType
		sourceID   string
		symbol     string
		volume     float64
	}{
		{marketdata.InstrumentSpot, "spot_http", "BTC-USDT", 1},
		{marketdata.InstrumentSwap, "swap_http", "BTC-USDT-SWAP", 2},
	} {
		fake := &fakeOKX{handle: market.handle}
		adapter := testAdapter(test.instrument, fake, fetchedAt)
		klines, err := adapter.FetchKlines(context.Background(), marketdata.KlineRequest{
			MarketID: "crypto", ExchangeID: "okx", InstrumentType: test.instrument, SubjectID: "BTC-USDT", ProviderSymbol: test.symbol,
			SourceID: test.sourceID, Frequency: "1m", Limit: 1, StartTime: target, EndTime: testLatest, RequestID: "r1",
		})
		require.NoError(t, err)
		require.Len(t, klines, 1)
		kline := klines[0]
		require.Equal(t, test.symbol, fake.log()[0].query.Get("instId"))
		require.Equal(t, target, kline.BarStart)
		require.Equal(t, testLatest, kline.BarEnd)
		require.Equal(t, testLatest, kline.ProviderTimestamp)
		require.Equal(t, test.volume, kline.Volume, string(test.instrument))
		require.Equal(t, 3.0, kline.Amount)
		require.True(t, kline.TradeCountMissing)
		require.False(t, kline.HasTakerBuy)
		require.Equal(t, "okx", kline.ProviderID)
		require.Equal(t, test.sourceID, kline.SourceID)
		require.Equal(t, "BTC-USDT", kline.SubjectID)
		require.Equal(t, fetchedAt, kline.FetchedAt)
		require.Equal(t, "r1", kline.RequestID)
	}
}

// 没有定稿的 K 线返回 ErrNoClosedBar；路由、品种、来源对不上的请求直接拒绝。
func TestFetchKlinesRejectsMismatchedRequests(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	market := minuteMarket(t)
	adapter := testAdapter(marketdata.InstrumentSwap, &fakeOKX{handle: market.handle}, testLatest)
	request := marketdata.KlineRequest{SubjectID: "BTC-USDT", ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1m", Limit: 1, RequestID: "r",
		StartTime: testLatest, EndTime: testLatest.Add(time.Minute)}
	_, err := adapter.FetchKlines(context.Background(), request)
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)

	for name, mutate := range map[string]func(*marketdata.KlineRequest){
		"exchange":   func(r *marketdata.KlineRequest) { r.ExchangeID = "binance" },
		"market":     func(r *marketdata.KlineRequest) { r.MarketID = "stockcn" },
		"instrument": func(r *marketdata.KlineRequest) { r.InstrumentType = marketdata.InstrumentSpot },
		"source":     func(r *marketdata.KlineRequest) { r.SourceID = "spot_http" },
	} {
		bad := request
		mutate(&bad)
		_, err := adapter.FetchKlines(context.Background(), bad)
		require.ErrorIs(t, err, marketdata.ErrInvalidRequest, name)
	}
	request.Frequency = "4h"
	_, err = adapter.FetchKlines(context.Background(), request)
	require.Error(t, err)
}

// 周线、月线按 UTC 对齐（1Wutc、1Mutc）：周一 00:00、当月 1 日；收盘是下周一、下月 1 日。
func TestNormalizeCandleAlignsWeeksAndMonths(t *testing.T) {
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	week, err := normalizeCandle(candle{strconv.FormatInt(monday.UnixMilli(), 10), "1", "2", "0.5", "1.5", "10", "20", "30", "1"}, marketdata.FrequencyWeek, false)
	require.NoError(t, err)
	require.Equal(t, monday, week.BarStart)
	require.Equal(t, monday.AddDate(0, 0, 7), week.BarEnd)
	first := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	month, err := normalizeCandle(candle{strconv.FormatInt(first.UnixMilli(), 10), "1", "2", "0.5", "1.5", "10", "20", "30", "1"}, marketdata.FrequencyMonth, true)
	require.NoError(t, err)
	require.Equal(t, first, month.BarStart)
	require.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), month.BarEnd)
	require.Equal(t, 20.0, month.Volume, "永续取 volCcy")
	_, err = normalizeCandle(candle{"1", "2"}, marketdata.FrequencyMinute, false)
	require.ErrorIs(t, err, marketdata.ErrProtocol)
	_, err = normalizeCandle(candle{"1796495340000", "x", "2", "0.5", "1.5", "10", "20", "30", "1"}, marketdata.FrequencyMinute, false)
	require.ErrorIs(t, err, marketdata.ErrProtocol)
}

// 业务错误码与 HTTP 错误归到 marketdata 的错误类别：50011 与 HTTP 429 是限速，外层据此放慢。
func TestErrorsAreClassified(t *testing.T) {
	for code, want := range map[string]error{
		"50011": marketdata.ErrRateLimited, "50001": marketdata.ErrRemoteBusy, "50026": marketdata.ErrRemoteBusy,
		"51001": marketdata.ErrUnsupportedSymbol, "51000": marketdata.ErrProtocol,
	} {
		fake := &fakeOKX{handle: func(string, url.Values) okxReply { return okxReply{Code: code, Msg: "x"} }}
		require.ErrorIs(t, get(context.Background(), fake, defaultDomain, pathCandles, url.Values{}, nil), want, code)
	}
	require.ErrorIs(t, classifyHTTPError(&httpclient.StatusError{StatusCode: 429}), marketdata.ErrRateLimited)
	require.ErrorIs(t, classifyHTTPError(&httpclient.StatusError{StatusCode: 503}), marketdata.ErrHTTPStatus)
	require.ErrorIs(t, classifyHTTPError(context.DeadlineExceeded), context.DeadlineExceeded)
	other := errors.New("boom")
	require.Equal(t, other, classifyHTTPError(other))
}

// 进程级令牌桶：等令牌会超过本次调用剩下的时间时按限速报错，不干等到超时。
func TestAdmitReportsRateLimitedWhenTheWaitExceedsTheDeadline(t *testing.T) {
	useLimits(t, 1, 1)
	require.NoError(t, admit(context.Background(), pathCandles), "突发 1：第一次不用等")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	require.ErrorIs(t, admit(ctx, pathCandles), marketdata.ErrRateLimited)
	require.Less(t, time.Since(started), 50*time.Millisecond, "不干等")
	require.NoError(t, admit(context.Background(), pathHistoryCandles), "两个接口各有各的令牌桶")
}

// 现货、永续两个适配器与多个并发调用共用进程级令牌桶：总请求速率不超过设定。
func TestAdaptersShareTheProcessRateLimit(t *testing.T) {
	const perSecond, calls = 50, 12
	useLimits(t, perSecond, perSecond)
	market := minuteMarket(t)
	fake := &fakeOKX{handle: market.handle}
	adapters := []*MarketDataAdapter{testAdapter(marketdata.InstrumentSpot, fake, testLatest), testAdapter(marketdata.InstrumentSwap, fake, testLatest)}
	target := testLatest.Add(-time.Minute)
	started := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, calls)
	for i := range calls {
		wg.Add(1)
		go func(adapter *MarketDataAdapter) {
			defer wg.Done()
			_, err := adapter.FetchKlines(context.Background(), marketdata.KlineRequest{SubjectID: "BTC-USDT", ProviderSymbol: "BTC-USDT", Frequency: "1m",
				Limit: 1, RequestID: "r", StartTime: target, EndTime: testLatest})
			errs <- err
		}(adapters[i%2])
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Len(t, fake.log(), calls)
	minimum := time.Duration(calls-1) * time.Second / perSecond
	require.GreaterOrEqual(t, time.Since(started), minimum-10*time.Millisecond, "%d 次请求在每秒 %d 次下至少要 %s", calls, perSecond, minimum)
}
