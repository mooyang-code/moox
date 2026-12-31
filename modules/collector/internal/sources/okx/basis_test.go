package okx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// priceMarket 模拟 OKX 标记价格与指数价格 6 列 K 线接口（硬编码单页上限 100 根，防常量回归）。
type priceMarket struct {
	t       *testing.T
	step    time.Duration
	listing time.Time
	latest  time.Time
	recent  int
	basePx  float64
}

func (m priceMarket) handle(path string, query url.Values) okxReply {
	limit, err := strconv.Atoi(query.Get("limit"))
	if err != nil || limit < 1 || limit > 100 {
		m.t.Errorf("limit %q 不在 1～100", query.Get("limit"))
		return okxReply{Code: "51000", Msg: "Parameter limit error"}
	}
	stepMS := m.step.Milliseconds()
	oldest := m.listing.UnixMilli()
	var offset float64
	switch path {
	case pathMarkPriceCandles:
		if from := m.latest.UnixMilli() - int64(m.recent-1)*stepMS; from > oldest {
			oldest = from
		}
		offset = 0.0
	case pathHistoryMarkPriceCandles:
		offset = 0.0
	case pathIndexCandles:
		if from := m.latest.UnixMilli() - int64(m.recent-1)*stepMS; from > oldest {
			oldest = from
		}
		offset = -1.0
	case pathHistoryIndexCandles:
		offset = -1.0
	default:
		m.t.Errorf("意外的路径 %s", path)
		return okxReply{Code: "50000"}
	}
	first := m.latest.UnixMilli()
	if after := query.Get("after"); after != "" {
		cursor, parseErr := strconv.ParseInt(after, 10, 64)
		if parseErr != nil {
			m.t.Errorf("after %q 不是毫秒数", after)
		}
		first = min(first, (cursor-1)/stepMS*stepMS)
	}
	rows := [][]string{}
	for ts := first; ts >= oldest && len(rows) < limit; ts -= stepMS {
		px := strconv.FormatFloat(m.basePx+offset+float64((ts-m.listing.UnixMilli())/stepMS)*0.1, 'f', 4, 64)
		confirm := "1"
		if ts == m.latest.UnixMilli() {
			confirm = "0"
		}
		rows = append(rows, []string{strconv.FormatInt(ts, 10), px, px, px, px, confirm})
	}
	return okxReply{Data: rows}
}

func TestOKXBasisSpecsAndDeriver(t *testing.T) {
	swap := testAdapter(marketdata.InstrumentSwap, &fakeOKX{}, testLatest)
	specs := swap.FieldSpecs()
	require.Len(t, specs, 7)
	require.Equal(t, domain.FieldPremiumIndex, specs[0].ID)
	require.Equal(t, "prev", specs[0].Fill)
	require.Equal(t, domain.FieldMarkBasis, specs[1].ID)
	require.Equal(t, "prev", specs[1].Fill)
	require.Equal(t, domain.FieldOpenInterest, specs[2].ID)
	require.Equal(t, domain.FieldOIValue, specs[3].ID)
	require.Equal(t, domain.FieldLSAccountRatio, specs[4].ID)
	require.Equal(t, domain.FieldTopLSAccountRatio, specs[5].ID)
	require.Equal(t, domain.FieldTopLSPositionRatio, specs[6].ID)

	require.Equal(t, []string{marketfetch.DerivedInputMarkClose}, swap.DerivedFrom(domain.FieldMarkBasis))
	require.Equal(t, []string{marketfetch.DerivedInputIndexClose}, swap.DerivedFrom(domain.FieldPremiumIndex))
	require.Nil(t, swap.DerivedFrom("other"))

	bar := marketdata.NormalizedKline{Close: 101.0}
	mb, ok := swap.DeriveField(domain.FieldMarkBasis, bar, map[string]marketdata.FieldValue{
		marketfetch.DerivedInputMarkClose: marketdata.DoubleField(100.0),
	})
	require.True(t, ok)
	require.InDelta(t, 0.01, mb.Double, 1e-12)

	pi, ok := swap.DeriveField(domain.FieldPremiumIndex, bar, map[string]marketdata.FieldValue{
		marketfetch.DerivedInputIndexClose: marketdata.DoubleField(102.0),
	})
	require.True(t, ok)
	require.InDelta(t, (101.0-102.0)/102.0, pi.Double, 1e-12)

	// 现货不提供附加字段，拒绝 FetchFields
	spot := testAdapter(marketdata.InstrumentSpot, &fakeOKX{}, testLatest)
	require.Empty(t, spot.FieldSpecs())
	require.Nil(t, spot.DerivedFrom(domain.FieldMarkBasis))
	_, ok = spot.DeriveField(domain.FieldMarkBasis, bar, map[string]marketdata.FieldValue{
		marketfetch.DerivedInputMarkClose: marketdata.DoubleField(100.0),
	})
	require.False(t, ok)
	_, err := spot.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  testLatest.Add(-time.Hour), End: testLatest,
	})
	require.ErrorIs(t, err, marketdata.ErrInvalidRequest)
}

func TestOKXIndexInstID(t *testing.T) {
	got, err := okxIndexInstID("BTC-USDT-SWAP")
	require.NoError(t, err)
	require.Equal(t, "BTC-USDT", got)

	got, err = okxIndexInstID(" 1000pepe-usdt-swap ")
	require.NoError(t, err)
	require.Equal(t, "1000PEPE-USDT", got)

	for _, bad := range []string{"BTC-USDT", "-SWAP", "BTC-SWAP", "A-B-C-SWAP", ""} {
		_, err := okxIndexInstID(bad)
		require.ErrorIs(t, err, marketdata.ErrInvalidRequest, bad)
	}
}

// 100 根每页翻页 + recent 切 history + 并行取 mark/index 并核对各自 instId + 实时未定稿重试与报错。
func TestOKXFetchFieldsPaginationHistorySwitchAndRealtimeSettle(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	pm := priceMarket{
		t: t, step: time.Hour,
		listing: testLatest.Add(-500 * time.Hour),
		latest:  testLatest,
		recent:  120,
		basePx:  100.0,
	}
	fake := &fakeOKX{handle: pm.handle}
	adapter := testAdapter(marketdata.InstrumentSwap, fake, testLatest)

	// 1. 实时单根：limit=1，已定稿成功；单选 index 时只打 index-candles 且 instId=BTC-USDT；
	//    目标根为 confirm=0 时实时重试后返回 ErrNoClosedBar，历史回补遇 confirm=0 同样返回 ErrNoClosedBar 且不重试。
	target := testLatest.Add(-time.Hour)
	one, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  target, End: testLatest, Realtime: true,
	})
	require.NoError(t, err)
	require.Len(t, one, 1)
	require.Equal(t, []string{pathMarkPriceCandles + "?limit=1"}, paths(fake.log()))
	require.Equal(t, "BTC-USDT-SWAP", fake.log()[0].query.Get("instId"))

	fake.requests = nil
	oneIdx, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputIndexClose},
		Start:  target, End: testLatest, Realtime: true,
	})
	require.NoError(t, err)
	require.Len(t, oneIdx, 1)
	require.Equal(t, []string{pathIndexCandles + "?limit=1"}, paths(fake.log()))
	require.Equal(t, "BTC-USDT", fake.log()[0].query.Get("instId"))

	fake.requests = nil
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  testLatest, End: testLatest.Add(time.Hour), Realtime: true,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "刚收盘 confirm=0 必须返回 ErrNoClosedBar 而非空结果")
	require.Len(t, fake.log(), 1+maxPriceRealtimeRetries, "实时未定稿应在剩余预算内重试")

	fake.requests = nil
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  testLatest, End: testLatest.Add(time.Hour), Realtime: false,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "历史回补遇区间内 confirm=0 同样必须返回 ErrNoClosedBar")
	require.Len(t, fake.log(), 1, "历史回补遇 confirm=0 不应做实时重试")

	// 2. 实时第 1 次返回 confirm=0、第 2 次翻为 confirm=1：重试后成功拿到值。
	var settleCalls int32
	flakySettle := &fakeOKX{handle: func(path string, _ url.Values) okxReply {
		c := atomic.AddInt32(&settleCalls, 1)
		confirm := "0"
		if c >= 2 {
			confirm = "1"
		}
		return okxReply{Data: [][]string{{strconv.FormatInt(target.UnixMilli(), 10), "100", "101", "99", "100.5", confirm}}}
	}}
	flakyAdapter := testAdapter(marketdata.InstrumentSwap, flakySettle, testLatest)
	settled, err := flakyAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  target, End: testLatest, Realtime: true,
	})
	require.NoError(t, err)
	require.InDelta(t, 100.5, settled[target][marketfetch.DerivedInputMarkClose].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&settleCalls))

	// 3. 实时批次目标根暂未出现（空页或只返回前一根）：直接报 ErrNoClosedBar，且空页不浪费 history 端点请求。
	emptyFake := &fakeOKX{handle: func(string, url.Values) okxReply { return okxReply{Data: [][]string{}} }}
	emptyAdapter := testAdapter(marketdata.InstrumentSwap, emptyFake, testLatest)
	_, err = emptyAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputIndexClose},
		Start:  target, End: testLatest, Realtime: true,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	for _, r := range emptyFake.log() {
		require.Equal(t, pathIndexCandles, r.path, "实时空页不应打 history-index-candles")
	}

	// 实时返回非空但只有前一根（target-1h，confirm=1），缺目标根 target：同样必须报 ErrNoClosedBar 并触发实时重试，绝不静默写空列。
	prevBar := target.Add(-time.Hour)
	prevOnlyFake := &fakeOKX{handle: func(string, url.Values) okxReply {
		return okxReply{Data: [][]string{{strconv.FormatInt(prevBar.UnixMilli(), 10), "100", "101", "99", "100.5", "1"}}}
	}}
	prevOnlyAdapter := testAdapter(marketdata.InstrumentSwap, prevOnlyFake, testLatest)
	_, err = prevOnlyAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  target, End: testLatest, Realtime: true,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "实时仅返回前一根时目标根缺失必须报 ErrNoClosedBar")
	require.Len(t, prevOnlyFake.log(), 1+maxPriceRealtimeRetries, "实时缺目标根应按预算重试")

	// 4. 跨 recent(120) 与 history 边界的 250 根并行拉取（同时取 __mark_close 与 __index_close），校验单页上限严格 ≤100。
	fake.requests = nil
	start, end := testLatest.Add(-260*time.Hour), testLatest.Add(-10*time.Hour)
	both, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose, marketfetch.DerivedInputIndexClose},
		Start:  start, End: end,
	})
	require.NoError(t, err)
	require.Len(t, both, 250)
	for i := 0; i < 250; i++ {
		ts := start.Add(time.Duration(i) * time.Hour)
		barFields := both[ts]
		require.Contains(t, barFields, marketfetch.DerivedInputMarkClose)
		require.Contains(t, barFields, marketfetch.DerivedInputIndexClose)
		require.InDelta(t, 1.0, barFields[marketfetch.DerivedInputMarkClose].Double-barFields[marketfetch.DerivedInputIndexClose].Double, 1e-9)
	}
	var sawMarkRecent, sawMarkHist, sawIdxRecent, sawIdxHist bool
	var markPages, indexPages int
	for _, r := range fake.log() {
		lim, _ := strconv.Atoi(r.query.Get("limit"))
		require.LessOrEqual(t, lim, 100, "OKX 价格 K 线单页不得超过 100")
		switch r.path {
		case pathMarkPriceCandles:
			sawMarkRecent = true
			markPages++
			require.Equal(t, "BTC-USDT-SWAP", r.query.Get("instId"))
		case pathHistoryMarkPriceCandles:
			sawMarkHist = true
			markPages++
			require.Equal(t, "BTC-USDT-SWAP", r.query.Get("instId"))
		case pathIndexCandles:
			sawIdxRecent = true
			indexPages++
			require.Equal(t, "BTC-USDT", r.query.Get("instId"))
		case pathHistoryIndexCandles:
			sawIdxHist = true
			indexPages++
			require.Equal(t, "BTC-USDT", r.query.Get("instId"))
		}
	}
	require.True(t, sawMarkRecent && sawMarkHist && sawIdxRecent && sawIdxHist, "应完整触发 recent -> history 切换")
	require.GreaterOrEqual(t, markPages, 3, "250 根按 100/页至少翻 3 页")
	require.GreaterOrEqual(t, indexPages, 3, "250 根按 100/页至少翻 3 页")

	// 5. 历史回补早于上市时间：history 返回空页即正常停止，只返回上市以来的根（不报错）。
	fake.requests = nil
	beforeList := pm.listing.Add(-20 * time.Hour)
	partial, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "ETH-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputIndexClose},
		Start:  beforeList, End: pm.listing.Add(10 * time.Hour),
	})
	require.NoError(t, err)
	require.Len(t, partial, 10)
}

type blockingClient struct {
	handle func(ctx context.Context, path string, query url.Values) (okxReply, error)
}

func (b *blockingClient) Get(ctx context.Context, _, path string, query url.Values, result interface{}) error {
	reply, err := b.handle(ctx, path, query)
	if err != nil {
		return err
	}
	code := reply.Code
	if code == "" {
		code = "0"
	}
	data := reply.Data
	if data == nil {
		data = []any{}
	}
	raw, err := json.Marshal(map[string]any{"code": code, "msg": reply.Msg, "data": data})
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

// 并行拉取 mark 与 index 时，若 index 先因 50011 限速失败：
//   - 必须立即取消在途的 mark 请求（以 context.Canceled 结束而非等到 5 秒 pageTimeout）；
//   - 对外必须保留根因错误 ErrRateLimited，绝不能被 mark 返回的 context.Canceled 遮蔽。
func TestOKXParallelFetchPreservesRootCauseAndCancelsPeer(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	markStarted := make(chan struct{})
	markErrCh := make(chan error, 1)
	client := &blockingClient{
		handle: func(ctx context.Context, path string, _ url.Values) (okxReply, error) {
			if path == pathMarkPriceCandles {
				close(markStarted)
				<-ctx.Done()
				markErrCh <- ctx.Err()
				return okxReply{}, ctx.Err()
			}
			<-markStarted
			return okxReply{Code: "50011", Msg: "Too Many Requests"}, nil
		},
	}
	adapter := testAdapter(marketdata.InstrumentSwap, client, testLatest)
	started := time.Now()
	_, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose, marketfetch.DerivedInputIndexClose},
		Start:  testLatest.Add(-time.Hour), End: testLatest,
	})
	elapsed := time.Since(started)
	require.ErrorIs(t, err, marketdata.ErrRateLimited, "根因必须是 50011 限速而非 context.Canceled")
	require.Less(t, elapsed, time.Second, "index 失败后必须立即取消 mark，不得等待 5 秒单页超时")
	select {
	case markErr := <-markErrCh:
		require.ErrorIs(t, markErr, context.Canceled, "mark 应被 cancel() 主动取消而非 DeadlineExceeded")
	case <-time.After(time.Second):
		t.Fatal("index 失败后未能取消在途的 mark 请求")
	}
}

// 单页重试矩阵：HTTP 503 与 OKX 50004（服务忙）自动重试一次成功；50011 限速、HTTP 400、协议畸形行一律只发 1 次不重试。
func TestOKXBasisRetriesTransient5xxOnce(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	target := testLatest.Add(-time.Hour)
	validRow := [][]string{{strconv.FormatInt(target.UnixMilli(), 10), "100", "101", "99", "100.25", "1"}}
	req := marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  target, End: testLatest, Realtime: true,
	}

	// 1. 瞬时 HTTP 503 -> 重试一次成功。
	var calls503 int32
	client503 := &blockingClient{
		handle: func(_ context.Context, _ string, _ url.Values) (okxReply, error) {
			if atomic.AddInt32(&calls503, 1) == 1 {
				return okxReply{}, &httpclient.StatusError{StatusCode: http.StatusServiceUnavailable}
			}
			return okxReply{Data: validRow}, nil
		},
	}
	got, err := testAdapter(marketdata.InstrumentSwap, client503, testLatest).FetchFields(context.Background(), req)
	require.NoError(t, err)
	require.InDelta(t, 100.25, got[target][marketfetch.DerivedInputMarkClose].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&calls503))

	// 2. 瞬时 50004（ErrRemoteBusy）-> 重试一次成功。
	var callsBusy int32
	clientBusy := &blockingClient{
		handle: func(_ context.Context, _ string, _ url.Values) (okxReply, error) {
			if atomic.AddInt32(&callsBusy, 1) == 1 {
				return okxReply{Code: "50004", Msg: "Endpoint request timeout"}, nil
			}
			return okxReply{Data: validRow}, nil
		},
	}
	gotBusy, err := testAdapter(marketdata.InstrumentSwap, clientBusy, testLatest).FetchFields(context.Background(), req)
	require.NoError(t, err)
	require.InDelta(t, 100.25, gotBusy[target][marketfetch.DerivedInputMarkClose].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&callsBusy))

	// 3. 非瞬时错误（50011 限速、HTTP 400、畸形行 ErrProtocol）一律不重试（只发 1 次）。
	noRetryCases := []struct {
		name    string
		wantErr error
		handle  func(context.Context, string, url.Values) (okxReply, error)
	}{
		{
			name:    "50011_rate_limit",
			wantErr: marketdata.ErrRateLimited,
			handle: func(context.Context, string, url.Values) (okxReply, error) {
				return okxReply{Code: "50011", Msg: "Too Many Requests"}, nil
			},
		},
		{
			name:    "http_400",
			wantErr: marketdata.ErrHTTPStatus,
			handle: func(context.Context, string, url.Values) (okxReply, error) {
				return okxReply{}, &httpclient.StatusError{StatusCode: http.StatusBadRequest}
			},
		},
		{
			name:    "protocol_short_row",
			wantErr: marketdata.ErrProtocol,
			handle: func(context.Context, string, url.Values) (okxReply, error) {
				return okxReply{Data: [][]string{{strconv.FormatInt(target.UnixMilli(), 10), "100", "101", "99", "100"}}}, nil
			},
		},
	}
	for _, tc := range noRetryCases {
		var calls int32
		c := &blockingClient{handle: func(ctx context.Context, p string, q url.Values) (okxReply, error) {
			atomic.AddInt32(&calls, 1)
			return tc.handle(ctx, p, q)
		}}
		_, err := testAdapter(marketdata.InstrumentSwap, c, testLatest).FetchFields(context.Background(), req)
		require.ErrorIs(t, err, tc.wantErr, tc.name)
		require.Equal(t, int32(1), atomic.LoadInt32(&calls), "%s 不应触发单页重试", tc.name)
	}
}

// 异常行、不前进游标、独立限速桶实际生效与默认 50 标的容量预算验证。
func TestOKXBasisProtocolErrorsLimitersAndCapacity(t *testing.T) {
	// 先校验默认加载的 6 个令牌桶配置速率（未调用 useLimits 替换前）。
	require.Equal(t, rate.Limit(15), limiterFor(pathCandles).Limit())
	require.Equal(t, rate.Limit(2), limiterFor(pathHistoryCandles).Limit())
	require.Equal(t, rate.Limit(8), limiterFor(pathMarkPriceCandles).Limit())
	require.Equal(t, rate.Limit(2), limiterFor(pathHistoryMarkPriceCandles).Limit())
	require.Equal(t, rate.Limit(8), limiterFor(pathIndexCandles).Limit())
	require.Equal(t, rate.Limit(1), limiterFor(pathHistoryIndexCandles).Limit(), "history-index-candles 官方 10 次/2s，默认须限到 1/s")

	// 默认参数容量核算：okx-swap lateness_s=25、not_before_ms=5.5s、写预留 4.75s、附加字段预留 2s -> 有效预算 12.75s；
	// 50 个标的按 8 req/s（突发 1）只需 49/8 = 6.125s，远小于 12.75s。
	const (
		defaultSymbolsPerFn = 50
		effectiveBudget     = 25*time.Second - 5500*time.Millisecond - 4750*time.Millisecond - 2*time.Second
	)
	simLimiter := rate.NewLimiter(limiterFor(pathMarkPriceCandles).Limit(), 1)
	startAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var maxDelay time.Duration
	for i := 0; i < defaultSymbolsPerFn; i++ {
		r := simLimiter.ReserveN(startAt, 1)
		require.True(t, r.OK())
		delay := r.DelayFrom(startAt)
		if delay > maxDelay {
			maxDelay = delay
		}
	}
	require.Less(t, maxDelay, effectiveBudget, "默认 50 个标的在 8 req/s 下须在有效实时预算 %.2fs 内完成", effectiveBudget.Seconds())

	// 6 个路径使用各自独立的令牌桶，避免互相挤压。
	allPaths := []string{
		pathCandles, pathHistoryCandles,
		pathMarkPriceCandles, pathHistoryMarkPriceCandles,
		pathIndexCandles, pathHistoryIndexCandles,
	}
	seen := map[*rate.Limiter]string{}
	for _, p := range allPaths {
		lim := limiterFor(p)
		require.NotNil(t, lim, p)
		prev, dup := seen[lim]
		require.False(t, dup, "路径 %s 与 %s 不应共享同一令牌桶", p, prev)
		seen[lim] = p
	}

	// 验证价格 K 线请求真的经过 admit 令牌桶：限速 1/s、预算仅 40ms 时第 2 次必须快速报 ErrRateLimited。
	useLimits(t, 1, 1)
	target := testLatest.Add(-time.Hour)
	okReplyRow := okxReply{Data: [][]string{{strconv.FormatInt(target.UnixMilli(), 10), "10", "10", "10", "10", "1"}}}
	fake := &fakeOKX{handle: func(string, url.Values) okxReply { return okReplyRow }}
	adapter := testAdapter(marketdata.InstrumentSwap, fake, testLatest)
	req := marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  target, End: testLatest,
	}
	_, err := adapter.FetchFields(context.Background(), req)
	require.NoError(t, err, "突发 1 首次放行")
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = adapter.FetchFields(shortCtx, req)
	require.ErrorIs(t, err, marketdata.ErrRateLimited, "必须经过 admit 令牌桶，去掉 admit 会导致此用例失败")
	require.Len(t, fake.log(), 1, "被限速拒绝后不得发第 2 次 HTTP 请求")

	// 以下协议错误测试放开限速。
	useLimits(t, rate.Inf, rate.Inf)

	// 1. 不足 6 列 -> ErrProtocol
	fakeShort := &fakeOKX{handle: func(string, url.Values) okxReply {
		return okxReply{Data: [][]string{{strconv.FormatInt(target.UnixMilli(), 10), "1", "1", "1", "1"}}}
	}}
	adapter = testAdapter(marketdata.InstrumentSwap, fakeShort, testLatest)
	_, err = adapter.FetchFields(context.Background(), req)
	require.ErrorIs(t, err, marketdata.ErrProtocol)

	// 2. 非正收盘价 -> ErrProtocol
	fakeZero := &fakeOKX{handle: func(string, url.Values) okxReply {
		return okxReply{Data: [][]string{{strconv.FormatInt(target.UnixMilli(), 10), "1", "1", "1", "0", "1"}}}
	}}
	adapter = testAdapter(marketdata.InstrumentSwap, fakeZero, testLatest)
	_, err = adapter.FetchFields(context.Background(), req)
	require.ErrorIs(t, err, marketdata.ErrProtocol)

	// 3. 游标不往前 -> ErrProtocol
	fakeStuck := &fakeOKX{handle: func(string, url.Values) okxReply {
		return okxReply{Data: [][]string{{strconv.FormatInt(testLatest.UnixMilli(), 10), "10", "10", "10", "10", "1"}}}
	}}
	adapter = testAdapter(marketdata.InstrumentSwap, fakeStuck, testLatest)
	_, err = adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{marketfetch.DerivedInputMarkClose},
		Start:  testLatest.Add(-2 * time.Hour), End: testLatest,
	})
	require.ErrorIs(t, err, marketdata.ErrProtocol)
}
