package okx

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/stretchr/testify/require"
)

func TestPublicKlineClient_ReverseOrderHistoryFallbackAndSymbolNorm(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hourMS := int64(time.Hour / time.Millisecond)

	var recentCalls, historyCalls atomic.Int32
	var lastRecentLimit, lastHistoryLimit atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("bar") != "1H" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case okxRecentCandlesPath:
			recentCalls.Add(1)
			lastRecentLimit.Store(r.URL.Query().Get("limit"))
			if r.URL.Query().Get("instId") == "OLD-USDT" {
				// 模拟历史较久时 /market/candles 返回空，触发切到 /history-candles。
				_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[]}`))
				return
			}
			if r.URL.Query().Get("instId") != "BTC-USDT" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"code":"0","msg":"","data":[
				["%d","52000","53000","51500","52500","10"],
				["%d","51000","52000","50500","52000","12"]
			]}`, base+2*hourMS, base+hourMS)
		case okxHistoryCandlesPath:
			historyCalls.Add(1)
			lastHistoryLimit.Store(r.URL.Query().Get("limit"))
			fmt.Fprintf(w, `{"code":"0","msg":"","data":[
				["%d","50000","51000","49500","51000","15"]
			]}`, base)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewPublicKlineClient(srv.URL)
	// 1. 常规区间：先查 /candles(limit=300) 返回不足一页 -> 续查 /history-candles(limit=100) 并按升序返回，且不额外多发一次空请求。
	klines, err := client.FetchKlines(context.Background(), exchange.KlineQuery{
		MarketType: exchange.MarketTypeSpot,
		Symbol:     "BTCUSDT",
		Interval:   "1h",
		StartTime:  base - 5*hourMS, // 早于最早返回根，检验 /history-candles 不足一页直接 break 不多发空请求
		EndTime:    base + 2*hourMS,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, recentCalls.Load())
	require.Equal(t, "300", lastRecentLimit.Load(), "/market/candles 应使用 300 根每页上限")
	require.EqualValues(t, 1, historyCalls.Load(), "history-candles 不足一页后应直接停止，不多发空请求")
	require.Equal(t, "100", lastHistoryLimit.Load(), "/history-candles 应使用 100 根每页上限")
	require.Len(t, klines, 3)
	require.Equal(t, base, klines[0].OpenTime)
	require.Equal(t, "51000", klines[0].Close)
	require.Equal(t, base+hourMS, klines[1].OpenTime)
	require.Equal(t, "52000", klines[1].Close)
	require.Equal(t, base+2*hourMS, klines[2].OpenTime)
	require.Equal(t, "52500", klines[2].Close)

	// 2. StartTime == 0 && EndTime > 0 且 /candles 返回空时，同样无缝回退 /history-candles。
	historyCalls.Store(0)
	oldKlines, err := client.FetchKlines(context.Background(), exchange.KlineQuery{
		MarketType: exchange.MarketTypeSpot,
		Symbol:     "OLDUSDT",
		Interval:   "1h",
		EndTime:    base + hourMS,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, historyCalls.Load())
	require.Len(t, oldKlines, 1)

	// 3. StartTime == 0 && EndTime > 0 且 /candles 仅返回部分近端数据时，无缝续查 /history-candles 补足。
	recentCalls.Store(0)
	historyCalls.Store(0)
	partialBridge, err := client.FetchKlines(context.Background(), exchange.KlineQuery{
		MarketType: exchange.MarketTypeSpot,
		Symbol:     "BTCUSDT",
		Interval:   "1h",
		EndTime:    base + 2*hourMS,
		Limit:      3,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, recentCalls.Load())
	require.EqualValues(t, 1, historyCalls.Load(), "StartTime==0 且 /candles 不足 Limit 时应续查 /history-candles")
	require.Len(t, partialBridge, 3)
	require.Equal(t, base, partialBridge[0].OpenTime)
	require.Equal(t, base+2*hourMS, partialBridge[2].OpenTime)

	// 4. 符号归一（含 FDUSD/TUSD/BUSD、非常规计价对 ETH-BTC，以及拒绝非法符号与裸稳定币）。
	require.Equal(t, "ETH-USDT-SWAP", normalizeOKXInstID("ETHUSDT", exchange.MarketTypeSwap))
	require.Equal(t, "ETH-USDT-SWAP", normalizeOKXInstID("ETH-USDT-SPOT", exchange.MarketTypeSwap))
	require.Equal(t, "ETH-USDT", normalizeOKXInstID("ETH-USDT-SWAP", exchange.MarketTypeSpot))
	require.Equal(t, "BTC-FDUSD", normalizeOKXInstID("BTCFDUSD", exchange.MarketTypeSpot))
	require.Equal(t, "BTC-TUSD", normalizeOKXInstID("BTCTUSD", exchange.MarketTypeSpot))
	require.Equal(t, "BTC-BUSD", normalizeOKXInstID("BTCBUSD", exchange.MarketTypeSpot))
	require.Equal(t, "ETH-BTC", normalizeOKXInstID("ETH-BTC", exchange.MarketTypeSpot))
	require.Equal(t, "ETH-BTC-SWAP", normalizeOKXInstID("ETH-BTC-SPOT", exchange.MarketTypeSwap))
	for _, bad := range []string{"", "-", "-SPOT", "-SWAP", "-USDT", "BTC-", "BTC--USDT", "FDUSD", "TUSD", "BUSD", "USDT"} {
		require.Emptyf(t, normalizeOKXInstID(bad, exchange.MarketTypeSpot), "spot symbol %q 应返回空", bad)
		require.Emptyf(t, normalizeOKXInstID(bad, exchange.MarketTypeSwap), "swap symbol %q 应返回空", bad)
	}

	// 5. 负时间与反转区间被拒。
	_, err = client.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "1h", StartTime: -1})
	require.Error(t, err)
	_, err = client.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "1h", StartTime: base + hourMS, EndTime: base})
	require.Error(t, err)
}

func TestPublicKlineClient_RejectsMalformedRowsAndMultiPageWithoutStartTime(t *testing.T) {
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hourMS := int64(time.Hour / time.Millisecond)

	// 1. 脏行（openTime<=0 / 空价格 / 非正收盘价 / 列数不足）必须被拒绝。
	badBodies := []string{
		`{"code":"0","msg":"","data":[["0","50000","51000","49000","50500","10"]]}`,
		fmt.Sprintf(`{"code":"0","msg":"","data":[["%d","","51000","49000","50500","10"]]}`, base),
		fmt.Sprintf(`{"code":"0","msg":"","data":[["%d","50000","51000","49000","-1","10"]]}`, base),
		fmt.Sprintf(`{"code":"0","msg":"","data":[["%d","50000","49000","51000","50500","10"]]}`, base), // High < Low
		fmt.Sprintf(`{"code":"0","msg":"","data":[["%d","50000","51000"]]}`, base),
	}
	for i, body := range badBodies {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		c := NewPublicKlineClient(srv.URL)
		_, err := c.FetchKlines(context.Background(), exchange.KlineQuery{Symbol: "BTCUSDT", Interval: "1h"})
		srv.Close()
		require.Errorf(t, err, "bad okx body #%d 应返回错误", i)
	}

	// 2. StartTime == 0 && EndTime == 0 且 /candles 恰好满页触底（第 2 页返空）时无缝切到 /history-candles。
	var recentPageCalls, histCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case okxRecentCandlesPath:
			if recentPageCalls.Add(1) == 1 {
				fmt.Fprintf(w, `{"code":"0","msg":"","data":[
					["%d","52000","53000","51500","52500","10"],
					["%d","51000","52000","50500","52000","12"]
				]}`, base+2*hourMS, base+hourMS)
				return
			}
			_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[]}`))
		case okxHistoryCandlesPath:
			histCalls.Add(1)
			fmt.Fprintf(w, `{"code":"0","msg":"","data":[
				["%d","50000","51000","49500","51000","15"]
			]}`, base)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewPublicKlineClient(srv.URL)
	c.maxRecentPerPage = 2
	got, err := c.FetchKlines(context.Background(), exchange.KlineQuery{
		Symbol: "BTCUSDT", Interval: "1h", Limit: 3,
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, recentPageCalls.Load())
	require.EqualValues(t, 1, histCalls.Load(), "满页触底后空页必须切换到 /history-candles")
	require.Len(t, got, 3)
	require.Equal(t, base, got[0].OpenTime)
	require.Equal(t, base+2*hourMS, got[2].OpenTime)
}
