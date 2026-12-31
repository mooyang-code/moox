package binance

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	binanceapi "github.com/mooyang-code/moox/modules/collector/internal/sources/binance/client"
	"github.com/stretchr/testify/require"
)

type indexKlineReq struct {
	path       string
	symbol     string
	interval   string
	start, end int64
	limit      int
}

type indexKlineServer struct {
	mu       sync.Mutex
	premium  map[int64]string
	mark     map[int64]string
	step     time.Duration
	requests []indexKlineReq
	status   int
	rawBody  string
	override func(path string, start, end int64, limit int) [][]any
}

func (s *indexKlineServer) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query()
	start, _ := strconv.ParseInt(q.Get("startTime"), 10, 64)
	end, _ := strconv.ParseInt(q.Get("endTime"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	s.requests = append(s.requests, indexKlineReq{
		path: r.URL.Path, symbol: q.Get("symbol"), interval: q.Get("interval"),
		start: start, end: end, limit: limit,
	})
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	if s.rawBody != "" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(s.rawBody))
		return
	}
	if s.override != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.override(r.URL.Path, start, end, limit))
		return
	}
	var src map[int64]string
	switch r.URL.Path {
	case binanceapi.SwapPremiumIndexKlineEndpoint:
		src = s.premium
	case binanceapi.SwapMarkPriceKlineEndpoint:
		src = s.mark
	default:
		http.NotFound(w, r)
		return
	}
	stepMS := s.step.Milliseconds()
	rows := make([][]any, 0)
	for ts := start; ts <= end && len(rows) < limit; ts += stepMS {
		val, ok := src[ts]
		if !ok {
			continue
		}
		rows = append(rows, []any{ts, val, val, val, val, "0", ts + stepMS - 1, "0", 0, "0", "0", "0"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rows)
}

func newBasisTestAdapter(t *testing.T, srv *indexKlineServer, now time.Time) *MarketDataAdapter {
	t.Helper()
	tls := httptest.NewTLSServer(http.HandlerFunc(srv.handler))
	t.Cleanup(tls.Close)
	client := binanceapi.NewClient(httpclient.NewHTTPClient(tls.Client()))
	require.NoError(t, client.SetSwapBaseURL(tls.URL))
	adapter := NewMarketDataAdapter(AdapterConfig{
		InstrumentType:  marketdata.InstrumentSwap,
		KlineCollector:  NewKlineCollector(client),
		SymbolCollector: NewSymbolCollector(client),
		Now:             func() time.Time { return now },
	})
	adapter.weight = newWeightGovernor(func() time.Time { return now })
	adapter.realtimeRetryDelay = time.Millisecond
	return adapter
}

func TestBinanceBasisSpecsAndDeriver(t *testing.T) {
	swap := NewMarketDataAdapter(AdapterConfig{InstrumentType: marketdata.InstrumentSwap})
	require.Equal(t, []string{marketfetch.DerivedInputMarkClose}, swap.DerivedFrom(domain.FieldMarkBasis))
	require.Nil(t, swap.DerivedFrom(domain.FieldPremiumIndex))
	require.Nil(t, swap.DerivedFrom(domain.FieldFundingRate))

	bar := marketdata.NormalizedKline{Close: 100.5}
	val, ok := swap.DeriveField(domain.FieldMarkBasis, bar, map[string]marketdata.FieldValue{
		marketfetch.DerivedInputMarkClose: marketdata.DoubleField(100.0),
	})
	require.True(t, ok)
	require.InDelta(t, 0.005, val.Double, 1e-12)

	// 负基差（贴水）与零基差
	val, ok = swap.DeriveField(domain.FieldMarkBasis, marketdata.NormalizedKline{Close: 99.2}, map[string]marketdata.FieldValue{
		marketfetch.DerivedInputMarkClose: marketdata.DoubleField(100.0),
	})
	require.True(t, ok)
	require.InDelta(t, -0.008, val.Double, 1e-12)

	val, ok = swap.DeriveField(domain.FieldMarkBasis, marketdata.NormalizedKline{Close: 100.0}, map[string]marketdata.FieldValue{
		marketfetch.DerivedInputMarkClose: marketdata.DoubleField(100.0),
	})
	require.True(t, ok)
	require.Equal(t, 0.0, val.Double)

	// 非正、NaN、Inf 与缺输入时不出值
	for _, bad := range []struct {
		closeVal float64
		markVal  float64
	}{
		{0, 100}, {-1, 100}, {100, 0}, {100, -10}, {math.NaN(), 100}, {100, math.Inf(1)},
	} {
		_, ok := swap.DeriveField(domain.FieldMarkBasis, marketdata.NormalizedKline{Close: bad.closeVal}, map[string]marketdata.FieldValue{
			marketfetch.DerivedInputMarkClose: marketdata.DoubleField(bad.markVal),
		})
		require.False(t, ok)
	}
	_, ok = swap.DeriveField(domain.FieldMarkBasis, bar, nil)
	require.False(t, ok)
	_, ok = swap.DeriveField(domain.FieldPremiumIndex, bar, map[string]marketdata.FieldValue{
		marketfetch.DerivedInputMarkClose: marketdata.DoubleField(100.0),
	})
	require.False(t, ok)

	// 现货不提供派生能力且拒绝 FetchFields
	spot := NewMarketDataAdapter(AdapterConfig{InstrumentType: marketdata.InstrumentSpot})
	require.Nil(t, spot.DerivedFrom(domain.FieldMarkBasis))
	_, ok = spot.DeriveField(domain.FieldMarkBasis, bar, map[string]marketdata.FieldValue{
		marketfetch.DerivedInputMarkClose: marketdata.DoubleField(100.0),
	})
	require.False(t, ok)
	_, err := spot.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h", Fields: []string{domain.FieldPremiumIndex},
		Start: fundingBase, End: fundingBase.Add(time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrInvalidRequest)
}

// 币安溢价指数支持负/零/正值，单根实时请求 limit=1；只请求 premium_index 不触发 markPriceKlines 或 fundingRate；
// 区间内未收盘或实时缺失返回 ErrNoClosedBar 而非静默写空列；历史中间缺口一页终止。
func TestBinanceFetchPremiumIndexAndMarkPrice(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	srv := &indexKlineServer{
		step: time.Hour,
		premium: map[int64]string{
			base.UnixMilli():                    "-0.00045",
			base.Add(time.Hour).UnixMilli():     "0.00000",
			base.Add(2 * time.Hour).UnixMilli(): "0.00125",
			base.Add(3 * time.Hour).UnixMilli(): "0.00999", // 未收盘
		},
		mark: map[int64]string{
			base.UnixMilli():                    "60000.5",
			base.Add(time.Hour).UnixMilli():     "60100.0",
			base.Add(2 * time.Hour).UnixMilli(): "60250.25",
		},
	}
	// now = base + 3h + 30m：前 3 根已收盘，第 4 根（[+3h, +4h)）未收盘。
	adapter := newBasisTestAdapter(t, srv, base.Add(3*time.Hour+30*time.Minute))

	// 1. 单根实时查询：limit=1，只发一次 /fapi/v1/premiumIndexKlines。
	single, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour), Realtime: true,
	})
	require.NoError(t, err)
	require.Len(t, single, 1)
	require.InDelta(t, -0.00045, single[base][domain.FieldPremiumIndex].Double, 1e-12)
	require.Len(t, srv.requests, 1)
	require.Equal(t, binanceapi.SwapPremiumIndexKlineEndpoint, srv.requests[0].path)
	require.Equal(t, 1, srv.requests[0].limit)
	require.Equal(t, base.Add(time.Hour).UnixMilli()-1, srv.requests[0].end)

	// 2. 同时请求 premium_index 与 __mark_close（已收盘 3 根）：准确合并。
	srv.requests = nil
	both, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex, marketfetch.DerivedInputMarkClose},
		Start:  base, End: base.Add(3 * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, both, 3)
	require.InDelta(t, -0.00045, both[base][domain.FieldPremiumIndex].Double, 1e-12)
	require.InDelta(t, 60000.5, both[base][marketfetch.DerivedInputMarkClose].Double, 1e-12)
	require.Equal(t, 0.0, both[base.Add(time.Hour)][domain.FieldPremiumIndex].Double)
	require.InDelta(t, 0.00125, both[base.Add(2*time.Hour)][domain.FieldPremiumIndex].Double, 1e-12)
	require.InDelta(t, 60250.25, both[base.Add(2*time.Hour)][marketfetch.DerivedInputMarkClose].Double, 1e-12)
	require.Len(t, srv.requests, 2)
	require.Equal(t, binanceapi.SwapPremiumIndexKlineEndpoint, srv.requests[0].path)
	require.Equal(t, binanceapi.SwapMarkPriceKlineEndpoint, srv.requests[1].path)

	// 3. 区间内包含尚未收盘的根：实时重试后仍未收盘返回 ErrNoClosedBar；历史回补遇到同样报 ErrNoClosedBar 且不做实时重试。
	srv.requests = nil
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base.Add(3 * time.Hour), End: base.Add(4 * time.Hour), Realtime: true,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.Len(t, srv.requests, 1+maxBasisRealtimeRetries)

	srv.requests = nil
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base.Add(3 * time.Hour), End: base.Add(4 * time.Hour), Realtime: false,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.Len(t, srv.requests, 1, "历史回补遇未收盘根不应做实时重试")

	// 4. 实时批次首次空页、第 2 次返回已收盘根：重试后成功；一直空页返回 ErrNoClosedBar。
	var rtCalls int32
	rtSrv := &indexKlineServer{
		step: time.Hour,
		override: func(_ string, _, _ int64, _ int) [][]any {
			if atomic.AddInt32(&rtCalls, 1) == 1 {
				return [][]any{}
			}
			ts := base.UnixMilli()
			return [][]any{{ts, "0.0002", "0.0002", "0.0002", "0.0002", "0", ts + time.Hour.Milliseconds() - 1}}
		},
	}
	rtAdapter := newBasisTestAdapter(t, rtSrv, base.Add(2*time.Hour))
	gotRT, err := rtAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour), Realtime: true,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0002, gotRT[base][domain.FieldPremiumIndex].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&rtCalls))

	emptySrv := &indexKlineServer{step: time.Hour, premium: map[int64]string{}}
	emptyAdapter := newBasisTestAdapter(t, emptySrv, base.Add(2*time.Hour))
	_, err = emptyAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour), Realtime: true,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.Len(t, emptySrv.requests, 1+maxBasisRealtimeRetries)

	// 5. 历史区间尾部缺失（[base, base+3h) 仅返回 base 与 base+1h，缺尾部 base+2h，此时 nextCursor=base+2h <= lastBarStartMS）：
	//    因 0 < len(rows) < pageLimit，必须一页即止，避免多余空页请求。
	gapSrv := &indexKlineServer{
		step: time.Hour,
		premium: map[int64]string{
			base.UnixMilli():                "0.0001",
			base.Add(time.Hour).UnixMilli(): "0.0002",
		},
	}
	gapAdapter := newBasisTestAdapter(t, gapSrv, base.Add(10*time.Hour))
	gotGap, err := gapAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(3 * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, gotGap, 2)
	require.Len(t, gapSrv.requests, 1, "尾部缺失导致返回少于 pageLimit 时应一页终止")
}

// 超过 1000 根的分页回补：第 1 页 limit=1000，第 2 页 limit=205，不重不漏。
func TestBinanceFetchIndexKlinesPaginatesOver1000Bars(t *testing.T) {
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	const total = 1205
	srv := &indexKlineServer{step: time.Hour, premium: make(map[int64]string, total)}
	for i := 0; i < total; i++ {
		ts := base.Add(time.Duration(i) * time.Hour).UnixMilli()
		srv.premium[ts] = strconv.FormatFloat(float64(i)*1e-6, 'f', 6, 64)
	}
	adapter := newBasisTestAdapter(t, srv, base.Add(time.Duration(total+10)*time.Hour))

	got, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "ETHUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Duration(total) * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, got, total)
	require.Len(t, srv.requests, 2)
	require.Equal(t, 1000, srv.requests[0].limit)
	require.Equal(t, 205, srv.requests[1].limit)
	require.Equal(t, base.Add(1000*time.Hour).UnixMilli(), srv.requests[1].start)
	require.InDelta(t, float64(total-1)*1e-6, got[base.Add((total-1)*time.Hour)][domain.FieldPremiumIndex].Double, 1e-12)
}

type stubFundingSource struct {
	calls int32
	rates []marketdata.FundingRate
}

func (s *stubFundingSource) FundingRates(_ context.Context, symbol string, start, end time.Time) ([]marketdata.FundingRate, error) {
	atomic.AddInt32(&s.calls, 1)
	var out []marketdata.FundingRate
	for _, r := range s.rates {
		if (symbol == "" || r.ProviderSymbol == symbol) && !r.FundingTime.Before(start) && r.FundingTime.Before(end) {
			out = append(out, r)
		}
	}
	return out, nil
}

// 币安同时选 funding_rate + premium_index + __mark_close 时精确合并互不覆盖；
// Fields 为空时保持兼容默认拉资金费；只选 premium_index 时绝不触碰 FundingCache。
func TestBinanceCombinedFundingAndBasisDispatch(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	srv := &indexKlineServer{
		step: time.Hour,
		premium: map[int64]string{
			base.UnixMilli():                "0.0005",
			base.Add(time.Hour).UnixMilli(): "-0.0002",
		},
		mark: map[int64]string{
			base.UnixMilli():                "50000.0",
			base.Add(time.Hour).UnixMilli(): "50100.0",
		},
	}
	fSrc := &stubFundingSource{
		rates: []marketdata.FundingRate{
			{ProviderSymbol: "BTCUSDT", FundingTime: base, Rate: 0.0001},
		},
	}
	adapter := newBasisTestAdapter(t, srv, base.Add(10*time.Hour))
	adapter.fundingCache = marketfetch.NewFundingCache(fSrc, nil)

	// 1. 只选 premium_index：绝不触碰 FundingCache。
	_, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(2 * time.Hour),
	})
	require.NoError(t, err)
	require.Zero(t, atomic.LoadInt32(&fSrc.calls), "只选 premium_index 不得调用资金费来源")

	// 2. 组合选 funding_rate + premium_index + __mark_close：三列精确合并到同一根。
	merged, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldFundingRate, domain.FieldPremiumIndex, marketfetch.DerivedInputMarkClose},
		Start:  base, End: base.Add(2 * time.Hour),
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), atomic.LoadInt32(&fSrc.calls))
	require.Len(t, merged, 2)
	require.InDelta(t, 0.0001, merged[base][domain.FieldFundingRate].Double, 1e-12)
	require.InDelta(t, 0.0005, merged[base][domain.FieldPremiumIndex].Double, 1e-12)
	require.InDelta(t, 50000.0, merged[base][marketfetch.DerivedInputMarkClose].Double, 1e-12)
	require.Equal(t, 0.0, merged[base.Add(time.Hour)][domain.FieldFundingRate].Double)
	require.InDelta(t, -0.0002, merged[base.Add(time.Hour)][domain.FieldPremiumIndex].Double, 1e-12)

	// 3. Fields 为空时保持默认取资金费，不打溢价/标记端点。
	srv.requests = nil
	defaultFunding, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Start: base, End: base.Add(time.Hour),
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0001, defaultFunding[base][domain.FieldFundingRate].Double, 1e-12)
	require.Equal(t, int64(1), defaultFunding[base][domain.FieldFundingCount].Int)
	require.Empty(t, srv.requests, "Fields 为空不应请求溢价/标记端点")
}

// 权重控制器拦截、多域名 failover 与瞬时 503 单次重试验证。
func TestBinanceBasisWeightGovernorFailoverAndRetry(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	now := base.Add(5 * time.Hour)

	// 1. 权重控制器处于 418 封禁期：在发任何 HTTP 请求之前即返回 ErrRateLimited。
	srv := &indexKlineServer{step: time.Hour, premium: map[int64]string{base.UnixMilli(): "0.0001"}}
	adapter := newBasisTestAdapter(t, srv, now)
	swapDomain := adapter.klineCollector.client.SwapDomain()
	adapter.weight.Observe(swapDomain, http.StatusTeapot, http.Header{"Retry-After": []string{"60"}})
	_, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrRateLimited, "必须经过 weightGovernor.Admit，去掉 Admit 将导致此用例失败")
	require.Empty(t, srv.requests, "被权重控制器拦截时不得发 HTTP 请求")

	// 2. 多域名 failover：主域名 503，备域名正常返回。
	badSrv := &indexKlineServer{step: time.Hour, status: http.StatusServiceUnavailable}
	goodSrv := &indexKlineServer{step: time.Hour, premium: map[int64]string{base.UnixMilli(): "0.0007"}}
	badTLS := httptest.NewTLSServer(http.HandlerFunc(badSrv.handler))
	goodTLS := httptest.NewTLSServer(http.HandlerFunc(goodSrv.handler))
	t.Cleanup(badTLS.Close)
	t.Cleanup(goodTLS.Close)
	// 共用跳过本地测试证书校验的 Transport，让一个客户端访问两台本地测试服务器。
	httpClient := httpclient.NewHTTPClient(&http.Client{Transport: badTLS.Client().Transport})
	apiClient := binanceapi.NewClient(httpClient)
	require.NoError(t, apiClient.SetSwapBaseURLs([]string{badTLS.URL, goodTLS.URL}))
	failoverAdapter := NewMarketDataAdapter(AdapterConfig{
		InstrumentType: marketdata.InstrumentSwap,
		KlineCollector: NewKlineCollector(apiClient),
		Now:            func() time.Time { return now },
	})
	failoverAdapter.weight = newWeightGovernor(func() time.Time { return now })
	failoverAdapter.realtimeRetryDelay = time.Millisecond

	got, err := failoverAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour),
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0007, got[base][domain.FieldPremiumIndex].Double, 1e-12)
	require.Len(t, badSrv.requests, 1)
	require.Len(t, goodSrv.requests, 1)

	// 3. 单域名遇瞬时 503 重试一次成功。
	var attempts int32
	flakyTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ts := base.UnixMilli()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([][]any{{ts, "0.0003", "0.0003", "0.0003", "0.0003", "0", ts + time.Hour.Milliseconds() - 1}})
	}))
	t.Cleanup(flakyTLS.Close)
	flakyClient := binanceapi.NewClient(httpclient.NewHTTPClient(flakyTLS.Client()))
	require.NoError(t, flakyClient.SetSwapBaseURL(flakyTLS.URL))
	flakyAdapter := NewMarketDataAdapter(AdapterConfig{
		InstrumentType: marketdata.InstrumentSwap,
		KlineCollector: NewKlineCollector(flakyClient),
		Now:            func() time.Time { return now },
	})
	flakyAdapter.weight = newWeightGovernor(func() time.Time { return now })
	flakyAdapter.realtimeRetryDelay = time.Millisecond

	gotRetry, err := flakyAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour),
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0003, gotRetry[base][domain.FieldPremiumIndex].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&attempts))

	// 4. 服务端直接断开 TCP 连接（*url.Error{Err: io.EOF}）：必须按瞬时网络错误（ErrTimeout）重试一次，
	//    不可因 io.EOF 误判为 ErrProtocol；持续断连时最终归为 ErrTimeout。
	var dropAttempts int32
	dropOnceTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&dropAttempts, 1) == 1 {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, hErr := hj.Hijack(); hErr == nil {
					_ = conn.Close()
					return
				}
			}
		}
		ts := base.UnixMilli()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([][]any{{ts, "0.0004", "0.0004", "0.0004", "0.0004", "0", ts + time.Hour.Milliseconds() - 1}})
	}))
	t.Cleanup(dropOnceTLS.Close)
	dropOnceClient := binanceapi.NewClient(httpclient.NewHTTPClient(dropOnceTLS.Client()))
	require.NoError(t, dropOnceClient.SetSwapBaseURL(dropOnceTLS.URL))
	dropOnceAdapter := NewMarketDataAdapter(AdapterConfig{
		InstrumentType: marketdata.InstrumentSwap,
		KlineCollector: NewKlineCollector(dropOnceClient),
		Now:            func() time.Time { return now },
	})
	dropOnceAdapter.weight = newWeightGovernor(func() time.Time { return now })
	dropOnceAdapter.realtimeRetryDelay = time.Millisecond

	gotDropRetry, err := dropOnceAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour),
	})
	require.NoError(t, err)
	require.InDelta(t, 0.0004, gotDropRetry[base][domain.FieldPremiumIndex].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&dropAttempts), "服务端断连 EOF 应重试一次并成功")

	var alwaysDropAttempts int32
	alwaysDropTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&alwaysDropAttempts, 1)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, hErr := hj.Hijack(); hErr == nil {
				_ = conn.Close()
				return
			}
		}
	}))
	t.Cleanup(alwaysDropTLS.Close)
	alwaysDropClient := binanceapi.NewClient(httpclient.NewHTTPClient(alwaysDropTLS.Client()))
	require.NoError(t, alwaysDropClient.SetSwapBaseURL(alwaysDropTLS.URL))
	alwaysDropAdapter := NewMarketDataAdapter(AdapterConfig{
		InstrumentType: marketdata.InstrumentSwap,
		KlineCollector: NewKlineCollector(alwaysDropClient),
		Now:            func() time.Time { return now },
	})
	alwaysDropAdapter.weight = newWeightGovernor(func() time.Time { return now })
	alwaysDropAdapter.realtimeRetryDelay = time.Millisecond

	_, err = alwaysDropAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrTimeout, "持续断连应归为 ErrTimeout 而非 ErrProtocol")
	require.Equal(t, int32(2), atomic.LoadInt32(&alwaysDropAttempts))
}

// 错误分类与防护：畸形行/顶层非数组 JSON/HTML 错页/非正标记价/不前进游标均归为 ErrProtocol；429 归为 ErrRateLimited；不支持频率归为 ErrUnsupportedFrequency。
func TestBinanceBasisErrorClassification(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	now := base.Add(10 * time.Hour)

	// 1. 标记价 <= 0 报 ErrProtocol
	srv := &indexKlineServer{step: time.Hour, mark: map[int64]string{base.UnixMilli(): "0"}}
	adapter := newBasisTestAdapter(t, srv, now)
	_, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  base, End: base.Add(time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrProtocol)

	// 2. HTTP 200 空响应体 / 字段不足 7 列 / 顶层 JSON 对象 / HTML 错页 -> 全部归为 ErrProtocol 且不重试
	for name, body := range map[string]string{
		"empty_body":  ``,
		"short_row":   `[[1790812800000,"0.001","0.002","0.000","0.001"]]`,
		"json_object": `{"code":-1121,"msg":"Invalid symbol."}`,
		"html_page":   `<html><body>Access Denied</body></html>`,
	} {
		srvBad := &indexKlineServer{step: time.Hour, rawBody: body}
		if body == "" {
			srvBad.override = nil
			// 显式返回 200 空体，触发 json.Decoder 返回裸 io.EOF。
			emptyTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				srvBad.mu.Lock()
				srvBad.requests = append(srvBad.requests, indexKlineReq{path: binanceapi.SwapPremiumIndexKlineEndpoint})
				srvBad.mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(emptyTLS.Close)
			c := binanceapi.NewClient(httpclient.NewHTTPClient(emptyTLS.Client()))
			require.NoError(t, c.SetSwapBaseURL(emptyTLS.URL))
			emptyAdapter := NewMarketDataAdapter(AdapterConfig{
				InstrumentType: marketdata.InstrumentSwap,
				KlineCollector: NewKlineCollector(c),
				Now:            func() time.Time { return now },
			})
			emptyAdapter.weight = newWeightGovernor(func() time.Time { return now })
			_, err = emptyAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
				ProviderSymbol: "BTCUSDT", Frequency: "1h",
				Fields: []string{domain.FieldPremiumIndex},
				Start:  base, End: base.Add(time.Hour),
			})
			require.ErrorIs(t, err, marketdata.ErrProtocol, name)
			require.Len(t, srvBad.requests, 1, "200 空响应体属于协议错误不得重试")
			continue
		}
		badAdapter := newBasisTestAdapter(t, srvBad, now)
		_, err = badAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
			ProviderSymbol: "BTCUSDT", Frequency: "1h",
			Fields: []string{domain.FieldPremiumIndex},
			Start:  base, End: base.Add(time.Hour),
		})
		require.ErrorIs(t, err, marketdata.ErrProtocol, name)
		require.Len(t, srvBad.requests, 1, "协议错误不得重试：%s", name)
	}

	// 3. 游标不前进（返回早于 cursor 的行）报 ErrProtocol
	srvStuck := &indexKlineServer{
		step: time.Hour,
		override: func(_ string, _, _ int64, _ int) [][]any {
			old := base.Add(-2 * time.Hour).UnixMilli()
			return [][]any{{old, "0.001", "0.001", "0.001", "0.001", "0", old + time.Hour.Milliseconds() - 1}}
		},
	}
	adapter = newBasisTestAdapter(t, srvStuck, now)
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(2 * time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrProtocol)

	// 4. HTTP 429 -> ErrRateLimited（且不重试）；HTTP 503 -> ErrHTTPStatus
	srv429 := &indexKlineServer{step: time.Hour, status: http.StatusTooManyRequests}
	adapter = newBasisTestAdapter(t, srv429, now)
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.Len(t, srv429.requests, 1, "429 不得重试")

	srv503 := &indexKlineServer{step: time.Hour, status: http.StatusServiceUnavailable}
	adapter = newBasisTestAdapter(t, srv503, now)
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrHTTPStatus)

	// 5. 不支持的频率（1m、1w）与空区间
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1m",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base.Add(time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrUnsupportedFrequency)

	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldPremiumIndex},
		Start:  base, End: base,
	})
	require.ErrorIs(t, err, marketdata.ErrInvalidRequest)
}
