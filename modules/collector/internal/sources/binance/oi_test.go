package binance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	binanceapi "github.com/mooyang-code/moox/modules/collector/internal/sources/binance/client"
	"github.com/mooyang-code/moox/packages/binancevision"
	"github.com/stretchr/testify/require"
)

type futuresDataReq struct {
	path       string
	symbol     string
	period     string
	start, end int64
	limit      int
}

type futuresDataServer struct {
	mu       sync.Mutex
	step     time.Duration
	oi       map[int64][2]string // timestamp(barEnd) -> [sumOpenInterest, sumOpenInterestValue]
	lsAcc    map[int64]string
	topAcc   map[int64]string
	topPos   map[int64]string
	requests []futuresDataReq
	status   int
	rawBody  string
	override func(path string, start, end int64, limit int) any
	// enforceRetention 为真时模拟币安官方 30 天保留窗口：startTime 早于 now-30d 返回 HTTP 400。
	enforceRetention bool
	now              time.Time
	// newestFirst 为真时模拟“区间超出 limit 时返回靠近 endTime 的最新 limit 条”，验证单页子窗切分不依赖服务端截断方向。
	newestFirst bool
}

func (s *futuresDataServer) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query()
	start, _ := strconv.ParseInt(q.Get("startTime"), 10, 64)
	end, _ := strconv.ParseInt(q.Get("endTime"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	s.requests = append(s.requests, futuresDataReq{
		path: r.URL.Path, symbol: q.Get("symbol"), period: q.Get("period"),
		start: start, end: end, limit: limit,
	})
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	if s.enforceRetention && start > 0 && start < s.now.Add(-30*24*time.Hour).UnixMilli() {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":-1130,"msg":"Invalid startTime: exceeds 30 days"}`))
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
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case binanceapi.SwapOpenInterestHistEndpoint:
		keys := make([]int64, 0, len(s.oi))
		for ts := range s.oi {
			if ts >= start && ts <= end {
				keys = append(keys, ts)
			}
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		if len(keys) > limit {
			if s.newestFirst {
				keys = keys[len(keys)-limit:]
			} else {
				keys = keys[:limit]
			}
		}
		rows := make([]binanceapi.OpenInterestHistRecord, 0, len(keys))
		for _, ts := range keys {
			val := s.oi[ts]
			rows = append(rows, binanceapi.OpenInterestHistRecord{
				Symbol: q.Get("symbol"), SumOpenInterest: val[0], SumOpenInterestValue: val[1], Timestamp: ts,
			})
		}
		_ = json.NewEncoder(w).Encode(rows)
	case binanceapi.SwapGlobalLongShortAccountRatioEndpoint,
		binanceapi.SwapTopLongShortAccountRatioEndpoint,
		binanceapi.SwapTopLongShortPositionRatioEndpoint:
		var src map[int64]string
		switch r.URL.Path {
		case binanceapi.SwapGlobalLongShortAccountRatioEndpoint:
			src = s.lsAcc
		case binanceapi.SwapTopLongShortAccountRatioEndpoint:
			src = s.topAcc
		case binanceapi.SwapTopLongShortPositionRatioEndpoint:
			src = s.topPos
		}
		keys := make([]int64, 0, len(src))
		for ts := range src {
			if ts >= start && ts <= end {
				keys = append(keys, ts)
			}
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		if len(keys) > limit {
			if s.newestFirst {
				keys = keys[len(keys)-limit:]
			} else {
				keys = keys[:limit]
			}
		}
		rows := make([]binanceapi.LongShortRatioRecord, 0, len(keys))
		for _, ts := range keys {
			rows = append(rows, binanceapi.LongShortRatioRecord{
				Symbol: q.Get("symbol"), LongShortRatio: src[ts], Timestamp: ts,
			})
		}
		_ = json.NewEncoder(w).Encode(rows)
	default:
		http.NotFound(w, r)
	}
}

func newOITestAdapter(t *testing.T, srv *futuresDataServer, now time.Time) *MarketDataAdapter {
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
	adapter.futuresDataLimiter = newFundingLimiter(time.Nanosecond, 50*time.Millisecond, time.Second)
	adapter.realtimeRetryDelay = time.Millisecond
	return adapter
}

// 币安持仓量与多空比核心契约：
//   - timestamp 为 bar_end 收盘快照时刻：bar [14:00, 15:00) 查 startTime=15:00、endTime=15:00，返回精确挂到 BarStart=14:00；
//   - 允许极小系统时钟抖动（±5ms），偏离网格的时间戳（如 14:30）归为 ErrProtocol；
//   - 同时选 open_interest 与 oi_value 只发 1 次 openInterestHist，5 列全选精确命中 4 个端点并合并；
//   - 5m 与 1h 在同一整点收盘时刻（15:00）的快照分别挂到 5m 的 14:55 与 1h 的 14:00，与 ReduceLast 重采样一致。
func TestBinanceFetchOIAndLongShortAlignmentAndDedup(t *testing.T) {
	base := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	end1 := base.Add(time.Hour)     // 15:00 -> bar [14:00, 15:00)
	end2 := base.Add(2 * time.Hour) // 16:00 -> bar [15:00, 16:00)
	now := base.Add(3 * time.Hour)
	srv := &futuresDataServer{
		step: time.Hour,
		oi: map[int64][2]string{
			end1.UnixMilli(): {"95006.5", "4750325000.0"},
			end2.UnixMilli(): {"96100.0", "4805000000.0"},
		},
		lsAcc:  map[int64]string{end1.UnixMilli(): "1.68", end2.UnixMilli(): "1.72"},
		topAcc: map[int64]string{end1.UnixMilli(): "1.85", end2.UnixMilli(): "1.90"},
		topPos: map[int64]string{end1.UnixMilli(): "1.42", end2.UnixMilli(): "1.39"},
	}
	adapter := newOITestAdapter(t, srv, now)

	// 1. 同时请求 open_interest 与 oi_value（单根实时）：只发 1 次 openInterestHist，窗口按 barEnd±10s 放宽，limit=1。
	gotOI, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest, domain.FieldOIValue},
		Start:  base, End: end1, Realtime: true,
	})
	require.NoError(t, err)
	require.Len(t, gotOI, 1)
	require.InDelta(t, 95006.5, gotOI[base][domain.FieldOpenInterest].Double, 1e-9)
	require.InDelta(t, 4750325000.0, gotOI[base][domain.FieldOIValue].Double, 1e-6)
	require.Len(t, srv.requests, 1, "open_interest 与 oi_value 必须复用同一次 openInterestHist 请求")
	require.Equal(t, binanceapi.SwapOpenInterestHistEndpoint, srv.requests[0].path)
	jitterMS := futuresDataMaxJitterMS(time.Hour)
	require.Equal(t, end1.UnixMilli()-jitterMS, srv.requests[0].start, "bar [14:00,15:00) 应查 barEnd-jitter")
	require.Equal(t, end1.UnixMilli()+jitterMS, srv.requests[0].end, "bar [14:00,15:00) 应查 barEnd+jitter")
	require.Equal(t, 1, srv.requests[0].limit)
	require.Equal(t, "1h", srv.requests[0].period)

	// 2. 仅请求 open_interest：只产出 open_interest，不写入 oi_value。
	srv.requests = nil
	onlyOI, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: end1,
	})
	require.NoError(t, err)
	require.Contains(t, onlyOI[base], domain.FieldOpenInterest)
	require.NotContains(t, onlyOI[base], domain.FieldOIValue)

	// 3. 5 列全选（2 根）：精准命中 4 个 /futures/data/* 端点各 1 次并精确合并。
	srv.requests = nil
	all5, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{
			domain.FieldOpenInterest, domain.FieldOIValue,
			domain.FieldLSAccountRatio, domain.FieldTopLSAccountRatio, domain.FieldTopLSPositionRatio,
		},
		Start: base, End: end2,
	})
	require.NoError(t, err)
	require.Len(t, all5, 2)
	require.Len(t, srv.requests, 4)
	require.Equal(t, []string{
		binanceapi.SwapOpenInterestHistEndpoint,
		binanceapi.SwapGlobalLongShortAccountRatioEndpoint,
		binanceapi.SwapTopLongShortAccountRatioEndpoint,
		binanceapi.SwapTopLongShortPositionRatioEndpoint,
	}, []string{srv.requests[0].path, srv.requests[1].path, srv.requests[2].path, srv.requests[3].path})
	require.InDelta(t, 1.68, all5[base][domain.FieldLSAccountRatio].Double, 1e-12)
	require.InDelta(t, 1.85, all5[base][domain.FieldTopLSAccountRatio].Double, 1e-12)
	require.InDelta(t, 1.42, all5[base][domain.FieldTopLSPositionRatio].Double, 1e-12)
	require.InDelta(t, 96100.0, all5[end1][domain.FieldOpenInterest].Double, 1e-9)
	require.InDelta(t, 1.39, all5[end1][domain.FieldTopLSPositionRatio].Double, 1e-12)

	// 4. 5m 与 1h 对齐一致性：timestamp=15:00 的快照在 5m 上挂到 14:55，在 1h 上挂到 14:00。
	srv5m := &futuresDataServer{
		step: 5 * time.Minute,
		oi:   map[int64][2]string{end1.UnixMilli(): {"95006.5", "4750325000.0"}},
	}
	got5m, err := newOITestAdapter(t, srv5m, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "5m",
		Fields: []string{domain.FieldOpenInterest},
		Start:  end1.Add(-5 * time.Minute), End: end1, Realtime: true,
	})
	require.NoError(t, err)
	require.InDelta(t, 95006.5, got5m[end1.Add(-5*time.Minute)][domain.FieldOpenInterest].Double, 1e-9)

	// 5. 严格按 start<=ts<=end 过滤下的 ±5ms 抖动：单根实时 +5ms/-5ms 与多根边界均能取回并精确对齐；
	//    超过 10s 抖动上限（+15s）以及偏离网格（14:30:00）均归为 ErrProtocol。
	jitterPlusSrv := &futuresDataServer{
		step: time.Hour,
		oi:   map[int64][2]string{end1.UnixMilli() + 5: {"101", "5050"}},
	}
	gotJitterPlus, err := newOITestAdapter(t, jitterPlusSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: end1, Realtime: true,
	})
	require.NoError(t, err)
	require.InDelta(t, 101.0, gotJitterPlus[base][domain.FieldOpenInterest].Double, 1e-12)

	jitterMinusSrv := &futuresDataServer{
		step: time.Hour,
		oi: map[int64][2]string{
			end1.UnixMilli() - 5: {"100", "5000"},
			end2.UnixMilli() + 5: {"200", "10000"},
		},
	}
	gotJitterMinus, err := newOITestAdapter(t, jitterMinusSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: end2, Realtime: true,
	})
	require.NoError(t, err)
	require.InDelta(t, 100.0, gotJitterMinus[base][domain.FieldOpenInterest].Double, 1e-12)
	require.InDelta(t, 200.0, gotJitterMinus[end1][domain.FieldOpenInterest].Double, 1e-12)

	// 超出 10s 上限（+15s）：即使对 1h（step/10=6m）也必须拒绝，防止抖动上限被误改大。
	over10sSrv := &futuresDataServer{
		step: time.Hour,
		override: func(_ string, _, _ int64, _ int) any {
			return []binanceapi.OpenInterestHistRecord{
				{Symbol: "BTCUSDT", SumOpenInterest: "100", SumOpenInterestValue: "5000", Timestamp: end1.UnixMilli() + 15_000},
			}
		},
	}
	_, err = newOITestAdapter(t, over10sSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: end1,
	})
	require.ErrorIs(t, err, marketdata.ErrProtocol, "超过 10 秒抖动上限必须报 ErrProtocol")

	offGridSrv := &futuresDataServer{
		step: time.Hour,
		override: func(_ string, _, _ int64, _ int) any {
			return []binanceapi.OpenInterestHistRecord{
				{Symbol: "BTCUSDT", SumOpenInterest: "100", SumOpenInterestValue: "5000", Timestamp: base.Add(30 * time.Minute).UnixMilli()},
			}
		},
	}
	_, err = newOITestAdapter(t, offGridSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: end1,
	})
	require.ErrorIs(t, err, marketdata.ErrProtocol, "偏离周期网格的时间戳必须报 ErrProtocol")

	// 6. 现货拒绝 FetchFields。
	spot := NewMarketDataAdapter(AdapterConfig{InstrumentType: marketdata.InstrumentSpot})
	_, err = spot.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: end1,
	})
	require.ErrorIs(t, err, marketdata.ErrInvalidRequest)
}

// 30 天保留窗口处理：
//   - 整体早于 30 天的历史回补：0 次 HTTP 请求，直接返回空结果且不报错；
//   - 跨越 30 天边界的历史回补：自动把起点裁到近 30d-5m 内，不触发币安 400，保留窗口内数据完整返回、窗口外留空；
//   - 保留窗口内的真实 HTTP 400 仍正常报错，绝不吞掉真实错误。
func TestBinanceFuturesDataRetentionCutoff(t *testing.T) {
	now := time.Date(2026, 12, 31, 15, 25, 0, 0, time.UTC)
	srv := &futuresDataServer{
		step:             time.Hour,
		oi:               map[int64][2]string{},
		enforceRetention: true,
		now:              now,
	}
	// 填入最近 30 天内的全部小时点（含边界附近）。
	startBoundary := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	for ts := startBoundary; !ts.After(now.Truncate(time.Hour)); ts = ts.Add(time.Hour) {
		srv.oi[ts.UnixMilli()] = [2]string{"1000", "50000000"}
	}
	adapter := newOITestAdapter(t, srv, now)

	// 1. 完全早于 30 天（60 天前到 55 天前）：0 次 HTTP 请求，返回空表无错。
	oldStart := now.Add(-60 * 24 * time.Hour).Truncate(time.Hour)
	oldEnd := oldStart.Add(5 * 24 * time.Hour)
	gotOld, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  oldStart, End: oldEnd, Realtime: false,
	})
	require.NoError(t, err)
	require.Empty(t, gotOld)
	require.Empty(t, srv.requests, "完全早于 30 天保留窗口不应发任何 HTTP 请求")

	// 2. 跨越 30 天边界（32 天前到 29 天前）：自动截断 startTime 且放宽抖动后不越过 30 天保留边界，不触发 400，返回窗口内 25 根。
	straddleStart := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	straddleEnd := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	gotStraddle, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  straddleStart, End: straddleEnd, Realtime: false,
	})
	require.NoError(t, err)
	require.Len(t, srv.requests, 1)
	require.GreaterOrEqual(t, srv.requests[0].start, now.Add(-binanceFuturesDataRetention).UnixMilli(), "放宽抖动后 startTime 仍不得越过 30d-5m 保留边界")
	require.Equal(t, startBoundary.UnixMilli()-futuresDataMaxJitterMS(time.Hour), srv.requests[0].start)
	require.Len(t, gotStraddle, 25, "2026-12-01 15:00 至 2026-12-02 15:00 共 25 根应有值，更早的留空")
	require.Contains(t, gotStraddle, startBoundary.Add(-time.Hour))
	require.NotContains(t, gotStraddle, startBoundary.Add(-2*time.Hour))

	// 2b. 5 分钟安全垫守护：仅落在 [now-30d, now-30d+5m) 内的 5m 根必须被截断（0 次请求），避免远端时钟稍快触发 400。
	marginNow := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	marginBarEnd := marginNow.Add(-30*24*time.Hour + 2*time.Minute) // 距 30d 仅 2 分钟，落在 5 分钟安全垫外
	marginBarStart := marginBarEnd.Add(-5 * time.Minute)
	marginSrv := &futuresDataServer{step: 5 * time.Minute, enforceRetention: true, now: marginNow}
	gotMargin, err := newOITestAdapter(t, marginSrv, marginNow).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "5m",
		Fields: []string{domain.FieldOpenInterest},
		Start:  marginBarStart, End: marginBarEnd, Realtime: false,
	})
	require.NoError(t, err)
	require.Empty(t, gotMargin)
	require.Empty(t, marginSrv.requests, "落入 30d-5m 安全垫之前的历史根必须直接截断不发请求")

	// 2c. 实时批次不做 30 天历史截断（即使时钟偏差导致目标根早于 now-30d 仍正常发请求，不静默返空）。
	rtOldSrv := &futuresDataServer{step: time.Hour, oi: map[int64][2]string{oldStart.Add(time.Hour).UnixMilli(): {"50", "2500"}}}
	gotRTOld, err := newOITestAdapter(t, rtOldSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  oldStart, End: oldStart.Add(time.Hour), Realtime: true,
	})
	require.NoError(t, err)
	require.Len(t, rtOldSrv.requests, 1, "realtime=true 不应做 30 天截断")
	require.InDelta(t, 50.0, gotRTOld[oldStart][domain.FieldOpenInterest].Double, 1e-12)

	// 3. 窗口内的真实 HTTP 400 仍照常报错。
	srv400 := &futuresDataServer{step: time.Hour, status: http.StatusBadRequest}
	_, err = newOITestAdapter(t, srv400, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  now.Add(-5 * time.Hour).Truncate(time.Hour), End: now.Add(-4 * time.Hour).Truncate(time.Hour),
	})
	require.ErrorIs(t, err, marketdata.ErrHTTPStatus)
}

// 超过 500 根的分页与尾部缺失一页即止。
func TestBinanceFuturesDataPaginationAndTailGapEarlyStop(t *testing.T) {
	now := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	base := now.Add(-650 * time.Hour)
	const total = 620
	srv := &futuresDataServer{step: time.Hour, lsAcc: make(map[int64]string, total)}
	for i := 0; i < total; i++ {
		barEnd := base.Add(time.Duration(i+1) * time.Hour)
		srv.lsAcc[barEnd.UnixMilli()] = strconv.FormatFloat(1.0+float64(i)*0.001, 'f', 4, 64)
	}
	// 跨页边界第 2 页首根 -5ms 抖动测试：验证翻页窗口放宽 ±jitter 后不会漏掉第 2 页首根。
	srv.lsAcc[base.Add(501*time.Hour).UnixMilli()-5] = srv.lsAcc[base.Add(501*time.Hour).UnixMilli()]
	delete(srv.lsAcc, base.Add(501*time.Hour).UnixMilli())
	adapter := newOITestAdapter(t, srv, now)
	got, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "ETHUSDT", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  base, End: base.Add(time.Duration(total) * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, got, total)
	require.Len(t, srv.requests, 2)
	require.Equal(t, 500, srv.requests[0].limit)
	require.Equal(t, base.Add(500*time.Hour).UnixMilli()+futuresDataMaxJitterMS(time.Hour), srv.requests[0].end, "第 1 页 endTime 必须精确封顶在第 500 根，不跨到末尾")
	require.Equal(t, 120, srv.requests[1].limit)
	require.Equal(t, base.Add(501*time.Hour).UnixMilli()-futuresDataMaxJitterMS(time.Hour), srv.requests[1].start)
	require.InDelta(t, 1.0+float64(total-1)*0.001, got[base.Add((total-1)*time.Hour)][domain.FieldLSAccountRatio].Double, 1e-12)

	// R2-1 回归 1：服务端按靠近 endTime 的最新 limit 条截断（newestFirst=true）时，1000 根 5m 补采仍精确取回全部 1000 根，不丢前半段。
	base5m := now.Add(-1200 * 5 * time.Minute)
	const bars5m = 1000
	nfSrv := &futuresDataServer{step: 5 * time.Minute, oi: make(map[int64][2]string, bars5m), newestFirst: true}
	for i := 0; i < bars5m; i++ {
		be := base5m.Add(time.Duration(i+1) * 5 * time.Minute)
		nfSrv.oi[be.UnixMilli()] = [2]string{strconv.Itoa(1000 + i), strconv.Itoa((1000 + i) * 50)}
	}
	gotNF, err := newOITestAdapter(t, nfSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "5m",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base5m, End: base5m.Add(bars5m * 5 * time.Minute),
	})
	require.NoError(t, err)
	require.Len(t, gotNF, bars5m, "newestFirst 服务端下 1000 根分块必须完整取回全部 1000 根")
	require.Len(t, nfSrv.requests, 2)
	require.InDelta(t, 1000.0, gotNF[base5m][domain.FieldOpenInterest].Double, 1e-12)
	require.InDelta(t, 1999.0, gotNF[base5m.Add((bars5m-1)*5*time.Minute)][domain.FieldOpenInterest].Double, 1e-12)

	// R2-1 回归 2：第 1 页中间缺一根（返回 499 条 < 500）时仍继续拉第 2 页，不静默丢掉后半段。
	midGapSrv := &futuresDataServer{step: time.Hour, lsAcc: make(map[int64]string, total)}
	for i := 0; i < total; i++ {
		if i == 200 {
			continue // 第 1 页中间缺一根
		}
		be := base.Add(time.Duration(i+1) * time.Hour)
		midGapSrv.lsAcc[be.UnixMilli()] = strconv.FormatFloat(1.0+float64(i)*0.001, 'f', 4, 64)
	}
	gotMidGap, err := newOITestAdapter(t, midGapSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "ETHUSDT", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  base, End: base.Add(time.Duration(total) * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, midGapSrv.requests, 2, "第 1 页少一根时不得提前中止，必须继续拉取第 2 页")
	require.Len(t, gotMidGap, total-1)
	require.NotContains(t, gotMidGap, base.Add(200*time.Hour))
	require.Contains(t, gotMidGap, base.Add((total-1)*time.Hour))

	// 尾部缺失（请求 3 根，仅返回前 2 根、缺尾根）：单页子窗已覆盖全区间，一页即止。
	gapBase := now.Add(-5 * time.Hour)
	gapSrv := &futuresDataServer{
		step: time.Hour,
		lsAcc: map[int64]string{
			gapBase.Add(time.Hour).UnixMilli():     "1.1",
			gapBase.Add(2 * time.Hour).UnixMilli(): "1.2",
		},
	}
	gotGap, err := newOITestAdapter(t, gapSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "ETHUSDT", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  gapBase, End: gapBase.Add(3 * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, gotGap, 2)
	require.Len(t, gapSrv.requests, 1, "尾部缺失时返回不足 pageLimit 必须一页即止")
}

// 实时未就绪重试、历史未收盘拦截、限速器 429 退避、418 封禁拦截、瞬时 503/断连重试与协议错误分类。
func TestBinanceFuturesDataRealtimeRetryRateLimitAndErrors(t *testing.T) {
	base := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	barEnd := base.Add(time.Hour)
	now := barEnd.Add(10 * time.Second)

	// 1. 实时第 1 次空页、第 2 次发布：重试后成功。
	var rtCalls int32
	rtSrv := &futuresDataServer{
		step: time.Hour,
		override: func(_ string, _, _ int64, _ int) any {
			if atomic.AddInt32(&rtCalls, 1) == 1 {
				return []binanceapi.LongShortRatioRecord{}
			}
			return []binanceapi.LongShortRatioRecord{{Symbol: "BTCUSDT", LongShortRatio: "1.55", Timestamp: barEnd.UnixMilli()}}
		},
	}
	gotRT, err := newOITestAdapter(t, rtSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldTopLSAccountRatio},
		Start:  base, End: barEnd, Realtime: true,
	})
	require.NoError(t, err)
	require.InDelta(t, 1.55, gotRT[base][domain.FieldTopLSAccountRatio].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&rtCalls))

	// 2. 实时一直未发布 -> ErrNoClosedBar 且共重试 1+maxBasisRealtimeRetries 次。
	emptySrv := &futuresDataServer{step: time.Hour, topAcc: map[int64]string{}}
	_, err = newOITestAdapter(t, emptySrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldTopLSAccountRatio},
		Start:  base, End: barEnd, Realtime: true,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.Len(t, emptySrv.requests, 1+maxBasisRealtimeRetries)

	// 3. 尚未收盘（now < barEnd）：实时重试报 ErrNoClosedBar；历史回补直接报 ErrNoClosedBar 且只发 1 次。
	openNow := base.Add(30 * time.Minute)
	openSrv := &futuresDataServer{step: time.Hour, topAcc: map[int64]string{barEnd.UnixMilli(): "1.2"}}
	_, err = newOITestAdapter(t, openSrv, openNow).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldTopLSAccountRatio},
		Start:  base, End: barEnd, Realtime: false,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.Len(t, openSrv.requests, 1, "历史回补遇未收盘根不应做实时重试")

	// 4. weightGovernor 418 封禁拦截：0 次 HTTP 请求即返回 ErrRateLimited。
	banSrv := &futuresDataServer{step: time.Hour, topAcc: map[int64]string{barEnd.UnixMilli(): "1.2"}}
	banAdapter := newOITestAdapter(t, banSrv, now)
	banAdapter.weight.Observe(banAdapter.klineCollector.client.SwapDomain(), http.StatusTeapot, http.Header{"Retry-After": []string{"60"}})
	_, err = banAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldTopLSAccountRatio},
		Start:  base, End: barEnd,
	})
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.Empty(t, banSrv.requests)

	// 5. 429 触发 futuresDataLimiter 退避且不重试。
	srv429 := &futuresDataServer{step: time.Hour, status: http.StatusTooManyRequests}
	adapter429 := newOITestAdapter(t, srv429, now)
	lim, _ := fakeTimeLimiter(time.Nanosecond, 5*time.Second, time.Minute)
	adapter429.futuresDataLimiter = lim
	_, err = adapter429.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: barEnd,
	})
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.Len(t, srv429.requests, 1, "429 不得重试")
	require.Equal(t, 5*time.Second, lim.backoff, "429 必须记入 futuresDataLimiter 退避")

	// 6. 瞬时 503 与 TCP 断连 EOF 重试一次成功；持续断连归 ErrTimeout。
	var dropCalls int32
	dropTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&dropCalls, 1) == 1 {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, hErr := hj.Hijack(); hErr == nil {
					_ = conn.Close()
					return
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]binanceapi.LongShortRatioRecord{{Symbol: "BTCUSDT", LongShortRatio: "1.88", Timestamp: barEnd.UnixMilli()}})
	}))
	t.Cleanup(dropTLS.Close)
	dropClient := binanceapi.NewClient(httpclient.NewHTTPClient(dropTLS.Client()))
	require.NoError(t, dropClient.SetSwapBaseURL(dropTLS.URL))
	dropAdapter := NewMarketDataAdapter(AdapterConfig{
		InstrumentType: marketdata.InstrumentSwap, KlineCollector: NewKlineCollector(dropClient), Now: func() time.Time { return now },
	})
	dropAdapter.weight = newWeightGovernor(func() time.Time { return now })
	dropAdapter.futuresDataLimiter = newFundingLimiter(time.Nanosecond, 50*time.Millisecond, time.Second)
	dropAdapter.realtimeRetryDelay = time.Millisecond
	gotDrop, err := dropAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldTopLSPositionRatio},
		Start:  base, End: barEnd,
	})
	require.NoError(t, err)
	require.InDelta(t, 1.88, gotDrop[base][domain.FieldTopLSPositionRatio].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&dropCalls))

	// 7. 负数/非法值/非数组 JSON/HTML 错页 -> ErrProtocol 且不重试；不支持频率 1m -> ErrUnsupportedFrequency。
	for name, body := range map[string]string{
		"negative_oi": `[{"symbol":"BTCUSDT","sumOpenInterest":"-1.5","sumOpenInterestValue":"100","timestamp":1798732800000}]`,
		"zero_ts":     `[{"symbol":"BTCUSDT","sumOpenInterest":"10","sumOpenInterestValue":"100","timestamp":0}]`,
		"json_object": `{"code":-1121,"msg":"Invalid symbol."}`,
		"html_page":   `<html><body>Error</body></html>`,
	} {
		badSrv := &futuresDataServer{step: time.Hour, rawBody: body}
		_, err = newOITestAdapter(t, badSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
			ProviderSymbol: "BTCUSDT", Frequency: "1h",
			Fields: []string{domain.FieldOpenInterest},
			Start:  base, End: barEnd,
		})
		require.ErrorIs(t, err, marketdata.ErrProtocol, name)
		require.Len(t, badSrv.requests, 1, "%s 不得重试", name)
	}

	_, err = newOITestAdapter(t, emptySrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1m",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: barEnd,
	})
	require.ErrorIs(t, err, marketdata.ErrUnsupportedFrequency)

	// 8. 游标倒退/不前进（返回时间戳早于 cursor）：报 ErrProtocol 且不重试。
	stuckSrv := &futuresDataServer{
		step: time.Hour,
		override: func(_ string, _, _ int64, _ int) any {
			return []binanceapi.OpenInterestHistRecord{
				{Symbol: "BTCUSDT", SumOpenInterest: "100", SumOpenInterestValue: "5000", Timestamp: base.UnixMilli()},
			}
		},
	}
	_, err = newOITestAdapter(t, stuckSrv, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: barEnd,
	})
	require.ErrorIs(t, err, marketdata.ErrProtocol)
	require.Len(t, stuckSrv.requests, 1, "游标未前进必须报 ErrProtocol 且不重试")

	// 9. 补采刚收盘/未收盘保护窗口（M2）：未收盘（now < barEnd）或收盘不足 10 分钟的目标根若返回空，必须报 ErrNoClosedBar；超过 10 分钟允许留空。
	freshSrv := &futuresDataServer{step: time.Hour, oi: map[int64][2]string{}}
	_, err = newOITestAdapter(t, freshSrv, base.Add(30*time.Minute)).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: barEnd, Realtime: false,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "补采未收盘区间返空不得静默写空")

	_, err = newOITestAdapter(t, freshSrv, barEnd.Add(2*time.Minute)).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: barEnd, Realtime: false,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "补采距收盘不足 10 分钟缺失不得静默写空")

	settledGap, err := newOITestAdapter(t, freshSrv, barEnd.Add(15*time.Minute)).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: barEnd, Realtime: false,
	})
	require.NoError(t, err, "距收盘已超过 10 分钟的历史缺失允许留空")
	require.Empty(t, settledGap)
}

// 限速器守护测试（杀死默认限速器、350ms 间隔、realtime 优先级、预算快速失败与排队后 418 复核等变异）。
func TestBinanceFuturesDataLimiterGuardsAndPostWaitBan(t *testing.T) {
	// 1. 默认 /futures/data/* 限速器独立于资金费限速器，且间隔严格为 350ms。
	defaultAdapter := NewMarketDataAdapter(AdapterConfig{InstrumentType: marketdata.InstrumentSwap})
	require.Same(t, defaultFuturesDataLimiter, defaultAdapter.activeFuturesDataLimiter())
	require.NotSame(t, defaultFundingLimiter, defaultAdapter.activeFuturesDataLimiter(), "/futures/data/* 必须与资金费使用独立限速器")
	require.Equal(t, 350*time.Millisecond, defaultFuturesDataLimiter.interval, "币安 /futures/data/* 进程间隔须为 350ms（5 分钟 < 1000 次）")

	base := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	barEnd := base.Add(time.Hour)
	now := barEnd.Add(20 * time.Minute)

	// 2. 限速器 Wait 真正生效且预算不足时快速报 ErrRateLimited（0 次 HTTP 请求）。
	fastFailSrv := &futuresDataServer{step: time.Hour, oi: map[int64][2]string{barEnd.UnixMilli(): {"100", "5000"}}}
	fastFailAdapter := newOITestAdapter(t, fastFailSrv, now)
	slowLim, _ := fakeTimeLimiter(10*time.Second, 5*time.Second, time.Minute)
	require.NoError(t, slowLim.Wait(context.Background(), true)) // 消耗当前配额，下次需等 10s
	fastFailAdapter.futuresDataLimiter = slowLim
	shortCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := fastFailAdapter.FetchFields(shortCtx, marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  base, End: barEnd, Realtime: true,
	})
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.Less(t, time.Since(started), 80*time.Millisecond, "限速等待超出预算时应立即失败")
	require.Empty(t, fastFailSrv.requests, "被限速快速拦截时不得发出 HTTP 请求")

	// 3. 实时优先于补采：同时排队时，Realtime=true 必须先于 Realtime=false 发出请求（杀死 realtime 恒为 false 变异）。
	var orderMu sync.Mutex
	var order []string
	prioSrv := &futuresDataServer{
		step: time.Hour,
		override: func(path string, _, _ int64, _ int) any {
			orderMu.Lock()
			order = append(order, path)
			orderMu.Unlock()
			return []binanceapi.LongShortRatioRecord{{Symbol: "BTCUSDT", LongShortRatio: "1.2", Timestamp: barEnd.UnixMilli()}}
		},
	}
	prioAdapter := newOITestAdapter(t, prioSrv, now)
	prioLim, prioClock := fakeTimeLimiter(time.Second, time.Minute, time.Minute)
	require.NoError(t, prioLim.Wait(context.Background(), false)) // 占掉当前配额
	prioAdapter.futuresDataLimiter = prioLim

	bfDone := make(chan error, 1)
	rtDone := make(chan error, 1)
	go func() {
		_, callErr := prioAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
			ProviderSymbol: "BTCUSDT", Frequency: "1h",
			Fields: []string{domain.FieldLSAccountRatio},
			Start:  base, End: barEnd, Realtime: false,
		})
		bfDone <- callErr
	}()
	go func() {
		_, callErr := prioAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
			ProviderSymbol: "BTCUSDT", Frequency: "1h",
			Fields: []string{domain.FieldTopLSAccountRatio},
			Start:  base, End: barEnd, Realtime: true,
		})
		rtDone <- callErr
	}()
	require.Eventually(t, func() bool {
		prioLim.mu.Lock()
		defer prioLim.mu.Unlock()
		return prioLim.realtimeWaiting == 1
	}, time.Second, time.Millisecond, "实时请求进入限速排队后 realtimeWaiting 必须变为 1")

	prioClock.advance(prioLim, time.Second)
	require.NoError(t, <-rtDone)
	prioClock.advance(prioLim, time.Second)
	require.NoError(t, <-bfDone)
	orderMu.Lock()
	require.Equal(t, []string{
		binanceapi.SwapTopLongShortAccountRatioEndpoint,
		binanceapi.SwapGlobalLongShortAccountRatioEndpoint,
	}, order, "实时请求必须先于补采请求获批发出")
	orderMu.Unlock()

	// 4. 排队等待期间触发 418 封禁：limiter.Wait 返回后复核 governor.Admit，0 次 HTTP 请求即报 ErrRateLimited。
	banSrv := &futuresDataServer{step: time.Hour, oi: map[int64][2]string{barEnd.UnixMilli(): {"100", "5000"}}}
	banAdapter := newOITestAdapter(t, banSrv, now)
	banLim, banClock := fakeTimeLimiter(time.Second, time.Minute, time.Minute)
	require.NoError(t, banLim.Wait(context.Background(), true)) // 占掉当前配额，使下一次进入 Wait 阻塞
	banAdapter.futuresDataLimiter = banLim
	banDone := make(chan error, 1)
	go func() {
		_, callErr := banAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
			ProviderSymbol: "BTCUSDT", Frequency: "1h",
			Fields: []string{domain.FieldOpenInterest},
			Start:  base, End: barEnd, Realtime: true,
		})
		banDone <- callErr
	}()
	require.Eventually(t, func() bool {
		banLim.mu.Lock()
		defer banLim.mu.Unlock()
		return banLim.realtimeWaiting == 1
	}, time.Second, time.Millisecond)
	// 在排队期间模拟 K 线侧收到 418 封禁。
	banAdapter.weight.Observe(banAdapter.klineCollector.client.SwapDomain(), http.StatusTeapot, http.Header{"Retry-After": []string{"60"}})
	banClock.advance(banLim, time.Second)
	require.ErrorIs(t, <-banDone, marketdata.ErrRateLimited, "排队期间触发 418 封禁后必须在发请求前拦截")
	require.Empty(t, banSrv.requests, "418 封禁复核拦截时不得发出 HTTP 请求")
}

// TestFuturesDataAlignParityWithBinanceVision 守护线上采集 alignFuturesDataBarEnd 与离线 Vision metrics 对齐规则 100% 等价。
func TestFuturesDataAlignParityWithBinanceVision(t *testing.T) {
	steps := []time.Duration{0, -time.Minute, time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 4 * time.Hour, 24 * time.Hour}
	base := time.Date(2026, 12, 31, 0, 5, 0, 0, time.UTC)
	offsets := []time.Duration{
		-150 * time.Second, -10001 * time.Millisecond, -10 * time.Second, -5 * time.Millisecond,
		0, 5 * time.Millisecond, 10 * time.Second, 10001 * time.Millisecond, 150 * time.Second,
	}
	for _, step := range steps {
		require.Equal(t, binancevision.FuturesDataMaxJitterMS(step), futuresDataMaxJitterMS(step), "step=%s", step)
		for _, off := range offsets {
			ts := base.Add(off)
			gotEnd, gotOK := alignFuturesDataBarEnd(ts, step)
			wantEnd, wantOK := binancevision.AlignFuturesDataBarEnd(ts, step)
			require.Equal(t, wantOK, gotOK, "step=%s off=%s", step, off)
			require.Equal(t, wantEnd, gotEnd, "step=%s off=%s", step, off)
		}
		gotZero, gotZeroOK := alignFuturesDataBarEnd(time.UnixMilli(0), step)
		wantZero, wantZeroOK := binancevision.AlignFuturesDataBarEnd(time.UnixMilli(0), step)
		require.Equal(t, wantZeroOK, gotZeroOK)
		require.Equal(t, wantZero, gotZero)
	}
}
