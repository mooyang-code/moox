package binance

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/stretchr/testify/require"
)

func TestPublicKlineClient_SpotSwapRealPaginationAndValidation(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hourMS := int64(time.Hour / time.Millisecond)

	var spotCalls atomic.Int32
	var secondPageStart atomic.Int64
	spotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/klines", r.URL.Path)
		require.Equal(t, "BTCUSDT", r.URL.Query().Get("symbol"))
		require.Equal(t, "1h", r.URL.Query().Get("interval"))
		call := spotCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if call == 1 {
			require.Equal(t, strconv.FormatInt(base, 10), r.URL.Query().Get("startTime"))
			require.Equal(t, "2", r.URL.Query().Get("limit"))
			fmt.Fprintf(w, `[
				[%d,"50000","51000","49500","50500","100",%d],
				[%d,"50500","52000","50000","51500","120",%d]
			]`, base, base+hourMS-1, base+hourMS, base+2*hourMS-1)
			return
		}
		gotStart, parseErr := strconv.ParseInt(r.URL.Query().Get("startTime"), 10, 64)
		require.NoError(t, parseErr)
		secondPageStart.Store(gotStart)
		// 故意带 1 条重复点验证跨页去重 + 1 条新点。
		fmt.Fprintf(w, `[
			[%d,"50500","52000","50000","51500","120",%d],
			[%d,"51500","53000","51000","52500","80",%d]
		]`, base+hourMS, base+2*hourMS-1, base+2*hourMS, base+3*hourMS-1)
	}))
	defer spotSrv.Close()

	swapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/fapi/v1/klines", r.URL.Path)
		require.Equal(t, "ETHUSDT", r.URL.Query().Get("symbol"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[[%d,"3000","3100","2950","3050","500",%d]]`, base, base+hourMS-1)
	}))
	defer swapSrv.Close()

	client := NewPublicKlineClient(spotSrv.URL, swapSrv.URL)
	client.maxPerPage = 2 // 触发真实 2 页翻页

	// 现货跨页查询：第 1 页满 2 条 -> 推进 startTime=base+hourMS+1 拉第 2 页 -> 去重得 3 条。
	spotKlines, err := client.FetchKlines(context.Background(), exchange.KlineQuery{
		MarketType: exchange.MarketTypeSpot,
		Symbol:     "BTC-USDT-SPOT",
		Interval:   "1h",
		StartTime:  base,
		EndTime:    base + 2*hourMS,
		Limit:      5,
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, spotCalls.Load(), "必须真正发起第 2 页翻页请求")
	require.Equal(t, base+hourMS+1, secondPageStart.Load(), "第 2 页游标必须推进到上页最大开盘时间+1")
	require.Len(t, spotKlines, 3)
	require.Equal(t, "50500", spotKlines[0].Close)
	require.Equal(t, "51500", spotKlines[1].Close)
	require.Equal(t, "52500", spotKlines[2].Close)

	// 单边 StartTime > 0（EndTime == 0）同样支持跨页拉取。
	spotCalls.Store(0)
	singleSide, err := client.FetchKlines(context.Background(), exchange.KlineQuery{
		MarketType: exchange.MarketTypeSpot,
		Symbol:     "BTCUSDT",
		Interval:   "1h",
		StartTime:  base,
		Limit:      3,
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, spotCalls.Load())
	require.Len(t, singleSide, 3)

	// 永续查询。
	swapKlines, err := client.FetchKlines(context.Background(), exchange.KlineQuery{
		MarketType: exchange.MarketTypeSwap,
		Symbol:     "ETH-USDT-SWAP",
		Interval:   "1h",
	})
	require.NoError(t, err)
	require.Len(t, swapKlines, 1)
	require.Equal(t, "3050", swapKlines[0].Close)

	// 非法周期、负时间与反转时间范围被拒绝。
	_, err = client.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "7m"})
	require.Error(t, err)
	_, err = client.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "1h", StartTime: -1})
	require.Error(t, err)
	_, err = client.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "1h", StartTime: base + hourMS, EndTime: base})
	require.Error(t, err)
}

func TestPublicKlineClient_RejectsMalformedRowsAndSupportsBackwardLimitPaging(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hourMS := int64(time.Hour / time.Millisecond)

	// 1. 畸形 K 线（null 字段 / 空字符串 / 非正收盘价 / closeTime < openTime / 列数不足）必须报错，不得污染缓存。
	badPayloads := []string{
		`[[null,"50000","51000","49000","50500","100"]]`,
		fmt.Sprintf(`[[%d,null,"51000","49000","50500","100"]]`, base),
		fmt.Sprintf(`[[%d,"50000","51000","49000","0","100"]]`, base),
		fmt.Sprintf(`[[%d,"50000","51000","49000","50500","-1"]]`, base),
		fmt.Sprintf(`[[%d,"50000","51000","49000","50500","100",%d]]`, base, base-1),
		fmt.Sprintf(`[[%d,"50000","49000","51000","50500","100"]]`, base), // High < Low
		fmt.Sprintf(`[[%d,"50000","51000"]]`, base),
	}
	for i, body := range badPayloads {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		c := NewPublicKlineClient(srv.URL, srv.URL)
		_, err := c.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "1h"})
		srv.Close()
		require.Errorf(t, err, "payload #%d (%s) 应被拒绝", i, body)
	}
	// 非法含 "-" 分段符号必须在本地被拒绝。
	for _, badSym := range []string{"", "-", "-SPOT", "-SWAP", "-USDT", "BTC-", "BTC--USDT", "BTC-USDT-SWAP-SPOT"} {
		require.Emptyf(t, normalizeBinanceKlineSymbol(badSym), "binance symbol %q 应返回空", badSym)
	}

	// 2. StartTime == 0 且 Limit 超过单页上限时，按 endTime 倒推翻页。
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			fmt.Fprintf(w, `[
				[%d,"51000","52000","50500","51500","10",%d],
				[%d,"51500","52500","51000","52000","11",%d]
			]`, base+2*hourMS, base+3*hourMS-1, base+3*hourMS, base+4*hourMS-1)
			return
		}
		require.Equal(t, strconv.FormatInt(base+2*hourMS-1, 10), r.URL.Query().Get("endTime"))
		fmt.Fprintf(w, `[[%d,"50000","51000","49500","50500","12",%d]]`, base+hourMS, base+2*hourMS-1)
	}))
	defer srv.Close()

	c := NewPublicKlineClient(srv.URL, srv.URL)
	c.maxPerPage = 2
	got, err := c.FetchKlines(context.Background(), exchange.KlineQuery{
		Symbol: "BTCUSDT", Interval: "1h", EndTime: base + 3*hourMS, Limit: 3,
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, calls.Load())
	require.Len(t, got, 3)
	require.Equal(t, base+hourMS, got[0].OpenTime)
	require.Equal(t, base+3*hourMS, got[2].OpenTime)
}
