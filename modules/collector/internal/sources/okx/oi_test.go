package okx

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// rubikMarket 模拟 OKX Rubik 合约统计接口（严格遵循 begin < ts < end 双开区间、降序、单页上限 100、保留最近 retention 根、含进行中的 latest 根）。
type rubikMarket struct {
	t         *testing.T
	step      time.Duration
	latest    time.Time
	retention int
}

func (m rubikMarket) handle(path string, query url.Values) okxReply {
	limit, err := strconv.Atoi(query.Get("limit"))
	if err != nil || limit < 1 || limit > 100 {
		m.t.Errorf("limit %q 不在 1～100", query.Get("limit"))
		return okxReply{Code: "51000", Msg: "Parameter limit error"}
	}
	stepMS := m.step.Milliseconds()
	oldest := m.latest.UnixMilli() - int64(m.retention-1)*stepMS
	first := m.latest.UnixMilli()
	if endStr := query.Get("end"); endStr != "" {
		endMS, parseErr := strconv.ParseInt(endStr, 10, 64)
		if parseErr != nil {
			m.t.Errorf("end %q 不是毫秒数", endStr)
		}
		// 严格小于 end（不含 end 本身）
		first = min(first, (endMS-1)/stepMS*stepMS)
	}
	minTS := oldest
	if beginStr := query.Get("begin"); beginStr != "" {
		beginMS, parseErr := strconv.ParseInt(beginStr, 10, 64)
		if parseErr != nil {
			m.t.Errorf("begin %q 不是毫秒数", beginStr)
		}
		// 严格大于 begin（不含 begin 本身）
		lower := (beginMS/stepMS + 1) * stepMS
		if lower > minTS {
			minTS = lower
		}
	}
	rows := [][]string{}
	for ts := first; ts >= minTS && len(rows) < limit; ts -= stepMS {
		idx := float64((ts - oldest) / stepMS)
		switch path {
		case pathRubikOpenInterest:
			// [ts, oi(张), oiCcy(币), oiUsd(美元)]：刻意让 oi != oiCcy，确保代码读 row[2] 而非 row[1]。
			oiContracts := strconv.FormatFloat((1000+idx)*100, 'f', 2, 64)
			oiCcy := strconv.FormatFloat(1000+idx, 'f', 4, 64)
			oiUsd := strconv.FormatFloat((1000+idx)*50000, 'f', 2, 64)
			rows = append(rows, []string{strconv.FormatInt(ts, 10), oiContracts, oiCcy, oiUsd})
		case pathRubikLSAccount:
			rows = append(rows, []string{strconv.FormatInt(ts, 10), strconv.FormatFloat(1.1+idx*0.001, 'f', 6, 64)})
		case pathRubikTopLSAccount:
			rows = append(rows, []string{strconv.FormatInt(ts, 10), strconv.FormatFloat(1.2+idx*0.001, 'f', 6, 64)})
		case pathRubikTopLSPosition:
			rows = append(rows, []string{strconv.FormatInt(ts, 10), strconv.FormatFloat(0.9+idx*0.001, 'f', 6, 64)})
		default:
			m.t.Errorf("意外路径 %s", path)
			return okxReply{Code: "50000"}
		}
	}
	return okxReply{Data: rows}
}

// OKX Rubik 持仓量与多空比核心契约：
//   - begin = first-1ms、end = lastCompleteEnd（双开区间精准覆盖 [first, lastCompleteEnd)）；
//   - 日线传 period=1Dutc（绝不传 1D）；
//   - open_interest 读 row[2]（oiCcy 币数，不是 row[1] 张数）、oi_value 读 row[3]（oiUsd），同时选两者只发 1 次请求；
//   - 5 列全选并行请求 4 个端点，250 根按 100/页翻页；超出保留深度时历史回补正常返回空表不报错。
func TestOKXFetchRubikOIAndLongShortRatios(t *testing.T) {
	useLimits(t, rate.Inf, rate.Inf)
	now := time.Date(2026, 12, 31, 15, 20, 0, 0, time.UTC)
	latestBarStart := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC) // 进行中未收盘
	rm := rubikMarket{t: t, step: time.Hour, latest: latestBarStart, retention: 300}
	fake := &fakeOKX{handle: rm.handle}
	adapter := testAdapter(marketdata.InstrumentSwap, fake, now)

	// 1. 单根实时同时选 open_interest + oi_value：只发 1 次请求，校验 begin/end 双开边界与 oiCcy/oiUsd 列位。
	target := latestBarStart.Add(-time.Hour) // 14:00 ([14:00, 15:00) 已收盘)
	one, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		MarketID: "crypto", InstrumentType: marketdata.InstrumentSwap,
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest, domain.FieldOIValue},
		Start:  target, End: latestBarStart, Realtime: true,
	})
	require.NoError(t, err)
	require.Len(t, one, 1)
	require.Len(t, fake.log(), 1, "open_interest 与 oi_value 必须复用同一次 open-interest-history 请求")
	req0 := fake.log()[0]
	require.Equal(t, pathRubikOpenInterest, req0.path)
	require.Equal(t, "BTC-USDT-SWAP", req0.query.Get("instId"))
	require.Equal(t, "1H", req0.query.Get("period"))
	require.Equal(t, "1", req0.query.Get("limit"))
	require.Equal(t, strconv.FormatInt(target.UnixMilli()-1, 10), req0.query.Get("begin"), "begin 为严格开区间须减 1ms")
	require.Equal(t, strconv.FormatInt(latestBarStart.UnixMilli(), 10), req0.query.Get("end"))
	// 确认取的是 row[2] oiCcy (~1298) 而非 row[1] oiContracts (~129800)。
	require.InDelta(t, 1298.0, one[target][domain.FieldOpenInterest].Double, 1e-6)
	require.InDelta(t, 1298.0*50000, one[target][domain.FieldOIValue].Double, 1e-2)

	// 1b. 仅请求 open_interest 时，只写出 open_interest，不写入 oi_value。
	fake.requests = nil
	onlyOI, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  target, End: latestBarStart, Realtime: true,
	})
	require.NoError(t, err)
	require.Contains(t, onlyOI[target], domain.FieldOpenInterest)
	require.NotContains(t, onlyOI[target], domain.FieldOIValue, "单选 open_interest 时不得写出 oi_value")

	// 2. 日线传 1Dutc（绝不传 UTC+8 的 1D）。
	dayNow := time.Date(2026, 12, 31, 0, 5, 0, 0, time.UTC)
	dayLatest := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	dayTarget := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	dayFake := &fakeOKX{handle: rubikMarket{t: t, step: 24 * time.Hour, latest: dayLatest, retention: 100}.handle}
	gotDay, err := testAdapter(marketdata.InstrumentSwap, dayFake, dayNow).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1d",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  dayTarget, End: dayLatest, Realtime: true,
	})
	require.NoError(t, err)
	require.Len(t, gotDay, 1)
	require.Equal(t, "1Dutc", dayFake.log()[0].query.Get("period"), "日线必须传 1Dutc 对齐 UTC 00:00")

	// 3. 5 列全选 + 250 根分页（100/页至少 3 页）：4 个端点各自翻页并精确合并。
	fake.requests = nil
	start := latestBarStart.Add(-250 * time.Hour)
	all5, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{
			domain.FieldOpenInterest, domain.FieldOIValue,
			domain.FieldLSAccountRatio, domain.FieldTopLSAccountRatio, domain.FieldTopLSPositionRatio,
		},
		Start: start, End: latestBarStart,
	})
	require.NoError(t, err)
	require.Len(t, all5, 250)
	pathCounts := map[string]int{}
	for _, r := range fake.log() {
		pathCounts[r.path]++
		lim, _ := strconv.Atoi(r.query.Get("limit"))
		require.LessOrEqual(t, lim, 100)
	}
	require.Equal(t, 3, pathCounts[pathRubikOpenInterest])
	require.Equal(t, 3, pathCounts[pathRubikLSAccount])
	require.Equal(t, 3, pathCounts[pathRubikTopLSAccount])
	require.Equal(t, 3, pathCounts[pathRubikTopLSPosition])
	for _, fieldID := range []string{
		domain.FieldOpenInterest, domain.FieldOIValue,
		domain.FieldLSAccountRatio, domain.FieldTopLSAccountRatio, domain.FieldTopLSPositionRatio,
	} {
		require.Contains(t, all5[start], fieldID)
		require.Contains(t, all5[target], fieldID)
	}

	// 4. 历史回补早于 OKX 保留深度：返回空页即正常结束（不报错）。
	fake.requests = nil
	tooOldStart := latestBarStart.Add(-600 * time.Hour)
	tooOldEnd := latestBarStart.Add(-500 * time.Hour)
	gotEmpty, err := adapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest},
		Start:  tooOldStart, End: tooOldEnd, Realtime: false,
	})
	require.NoError(t, err)
	require.Empty(t, gotEmpty)
	require.Len(t, fake.log(), 1)
}

// 实时未收盘/缺失拦截与重试、历史未收盘拦截、并行根因保留+快速取消、10 个独立令牌桶与重试矩阵。
func TestOKXRubikUnclosedParallelCancelLimitersAndRetryMatrix(t *testing.T) {
	// 1. 校验 4 个新 Rubik 令牌桶默认速率与全 10 个令牌桶互不共享（未调用 useLimits 前）。
	require.Equal(t, rate.Limit(2), limiterFor(pathRubikOpenInterest).Limit(), pathRubikOpenInterest)
	for _, path := range []string{pathRubikLSAccount, pathRubikTopLSAccount, pathRubikTopLSPosition} {
		require.Equal(t, rate.Limit(1.8), limiterFor(path).Limit(), path)
	}
	all10 := []string{
		pathCandles, pathHistoryCandles,
		pathMarkPriceCandles, pathHistoryMarkPriceCandles,
		pathIndexCandles, pathHistoryIndexCandles,
		pathRubikOpenInterest, pathRubikLSAccount, pathRubikTopLSAccount, pathRubikTopLSPosition,
	}
	seen := map[*rate.Limiter]string{}
	for _, p := range all10 {
		lim := limiterFor(p)
		require.NotNil(t, lim, p)
		prev, dup := seen[lim]
		require.False(t, dup, "路径 %s 与 %s 不应共享同一令牌桶", p, prev)
		seen[lim] = p
	}

	now := time.Date(2026, 12, 31, 15, 20, 0, 0, time.UTC)
	openBar := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC) // barEnd=16:00 > now（未收盘）
	closedBar := openBar.Add(-time.Hour)

	// 2. 限速桶真正生效：1/s、预算 40ms 时第 2 次快速报 ErrRateLimited。
	useLimits(t, 1, 1)
	okFake := &fakeOKX{handle: func(string, url.Values) okxReply {
		return okxReply{Data: [][]string{{strconv.FormatInt(closedBar.UnixMilli(), 10), "1.3"}}}
	}}
	limAdapter := testAdapter(marketdata.InstrumentSwap, okFake, now)
	reqClosed := marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  closedBar, End: openBar,
	}
	_, err := limAdapter.FetchFields(context.Background(), reqClosed)
	require.NoError(t, err)
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = limAdapter.FetchFields(shortCtx, reqClosed)
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.Len(t, okFake.log(), 1)

	useLimits(t, rate.Inf, rate.Inf)

	// 3. OKX Rubik 无 confirm 列且收盘后存在约 40～180 秒更新/副本抖动，依靠 now.Before(barEnd + 4m) 拦截：
	//    - 进行中的当前根（now < barEnd）：实时重试 1+maxPriceRealtimeRetries 次后报 ErrNoClosedBar；历史仅 1 次即报 ErrNoClosedBar；
	//    - 刚收盘未过 4 分钟定稿稳定期（barEnd + 2m）：实时与历史均报 ErrNoClosedBar，绝不写入未定稿值；
	//    - 满 4 分钟（barEnd + 4m）：正常放行；
	//    - 补采刚收盘保护（M2）：barEnd + 5m 返回空页仍报 ErrNoClosedBar（不提前写空锁死），barEnd + 15m 返回空页允许留空。
	liveFake := &fakeOKX{handle: func(string, url.Values) okxReply {
		return okxReply{Data: [][]string{{strconv.FormatInt(openBar.UnixMilli(), 10), "1.5"}}}
	}}
	liveAdapter := testAdapter(marketdata.InstrumentSwap, liveFake, now)
	_, err = liveAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  openBar, End: openBar.Add(time.Hour), Realtime: true,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "进行中的当前根必须拦截，绝不能当定稿写库")
	require.Len(t, liveFake.log(), 1+maxPriceRealtimeRetries)

	liveFake.requests = nil
	_, err = liveAdapter.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  openBar, End: openBar.Add(time.Hour), Realtime: false,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.Len(t, liveFake.log(), 1, "历史回补遇未收盘根不做实时重试")

	// 刚收盘但仅过了 2 分钟（< 4m 定稿稳定期）：实时与历史均必须拒绝。
	settlingFake := &fakeOKX{handle: func(string, url.Values) okxReply {
		return okxReply{Data: [][]string{{strconv.FormatInt(closedBar.UnixMilli(), 10), "1.5"}}}
	}}
	for _, rt := range []bool{true, false} {
		_, err = testAdapter(marketdata.InstrumentSwap, settlingFake, openBar.Add(2*time.Minute)).FetchFields(context.Background(), marketdata.FieldRequest{
			ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
			Fields: []string{domain.FieldLSAccountRatio},
			Start:  closedBar, End: openBar, Realtime: rt,
		})
		require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "收盘后 2 分钟尚未定稿必须拒绝（realtime=%v）", rt)
	}
	// 满 4 分钟（barEnd + 4m）：立即放行。
	settledAt4m, err := testAdapter(marketdata.InstrumentSwap, settlingFake, openBar.Add(4*time.Minute)).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  closedBar, End: openBar, Realtime: true,
	})
	require.NoError(t, err)
	require.InDelta(t, 1.5, settledAt4m[closedBar][domain.FieldLSAccountRatio].Double, 1e-12)

	// 补采刚收盘/未收盘保护（M2）：未收盘（now < barEnd）或收盘后 5 分钟返回空页必须报 ErrNoClosedBar，收盘后 15 分钟返回空页允许留空。
	emptyRubikFake := &fakeOKX{handle: func(string, url.Values) okxReply { return okxReply{Data: [][]string{}} }}
	_, err = testAdapter(marketdata.InstrumentSwap, emptyRubikFake, closedBar.Add(30*time.Minute)).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  closedBar, End: openBar, Realtime: false,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "补采未收盘区间返空不得静默写空")
	_, err = testAdapter(marketdata.InstrumentSwap, emptyRubikFake, openBar.Add(5*time.Minute)).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  closedBar, End: openBar, Realtime: false,
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar, "补采距收盘不足 10 分钟缺失不得静默写空")
	oldEmpty, err := testAdapter(marketdata.InstrumentSwap, emptyRubikFake, openBar.Add(15*time.Minute)).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  closedBar, End: openBar, Realtime: false,
	})
	require.NoError(t, err, "补采距收盘超过 10 分钟的历史缺失允许留空")
	require.Empty(t, oldEmpty)

	// 4. 实时批次首次空页、第 2 次返回目标根：重试后成功；只返回前一根仍报 ErrNoClosedBar。
	var rtCalls int32
	rtFake := &fakeOKX{handle: func(string, url.Values) okxReply {
		if atomic.AddInt32(&rtCalls, 1) == 1 {
			return okxReply{Data: [][]string{}}
		}
		return okxReply{Data: [][]string{{strconv.FormatInt(closedBar.UnixMilli(), 10), "1.45"}}}
	}}
	gotRT, err := testAdapter(marketdata.InstrumentSwap, rtFake, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  closedBar, End: openBar, Realtime: true,
	})
	require.NoError(t, err)
	require.InDelta(t, 1.45, gotRT[closedBar][domain.FieldLSAccountRatio].Double, 1e-12)
	require.Equal(t, int32(2), atomic.LoadInt32(&rtCalls))

	// 5. 并行拉取 open_interest 与 ls_account_ratio，ls_account_ratio 50011 失败立即取消 open_interest 并保留根因。
	oiStarted := make(chan struct{})
	oiErrCh := make(chan error, 1)
	parClient := &blockingClient{
		handle: func(ctx context.Context, path string, _ url.Values) (okxReply, error) {
			if path == pathRubikOpenInterest {
				close(oiStarted)
				<-ctx.Done()
				oiErrCh <- ctx.Err()
				return okxReply{}, ctx.Err()
			}
			<-oiStarted
			return okxReply{Code: "50011", Msg: "Too Many Requests"}, nil
		},
	}
	started := time.Now()
	_, err = testAdapter(marketdata.InstrumentSwap, parClient, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldOpenInterest, domain.FieldLSAccountRatio},
		Start:  closedBar, End: openBar,
	})
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.Less(t, time.Since(started), time.Second)
	require.ErrorIs(t, <-oiErrCh, context.Canceled)

	// 6. 单页重试矩阵：503 / 50004 重试一次成功；50011 / HTTP 400 / 51000 / 畸形行 / 负数 / 游标不前进均只发 1 次不重试。
	validOI := [][]string{{strconv.FormatInt(closedBar.UnixMilli(), 10), "10000", "100.5", "5025000"}}
	for _, tc := range []struct {
		name   string
		first  func() (okxReply, error)
		expect float64
	}{
		{"http_503", func() (okxReply, error) {
			return okxReply{}, &httpclient.StatusError{StatusCode: http.StatusServiceUnavailable}
		}, 100.5},
		{"code_50004", func() (okxReply, error) { return okxReply{Code: "50004", Msg: "Endpoint request timeout"}, nil }, 100.5},
	} {
		var calls int32
		c := &blockingClient{handle: func(_ context.Context, _ string, _ url.Values) (okxReply, error) {
			if atomic.AddInt32(&calls, 1) == 1 {
				return tc.first()
			}
			return okxReply{Data: validOI}, nil
		}}
		got, callErr := testAdapter(marketdata.InstrumentSwap, c, now).FetchFields(context.Background(), marketdata.FieldRequest{
			ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
			Fields: []string{domain.FieldOpenInterest},
			Start:  closedBar, End: openBar,
		})
		require.NoError(t, callErr, tc.name)
		require.InDelta(t, tc.expect, got[closedBar][domain.FieldOpenInterest].Double, 1e-12, tc.name)
		require.Equal(t, int32(2), atomic.LoadInt32(&calls), tc.name)
	}

	for _, tc := range []struct {
		name    string
		wantErr error
		handle  func(context.Context, string, url.Values) (okxReply, error)
	}{
		{"50011_rate_limit", marketdata.ErrRateLimited, func(context.Context, string, url.Values) (okxReply, error) {
			return okxReply{Code: "50011", Msg: "Too Many Requests"}, nil
		}},
		{"http_400", marketdata.ErrHTTPStatus, func(context.Context, string, url.Values) (okxReply, error) {
			return okxReply{}, &httpclient.StatusError{StatusCode: http.StatusBadRequest}
		}},
		{"code_51000_protocol", marketdata.ErrProtocol, func(context.Context, string, url.Values) (okxReply, error) {
			return okxReply{Code: "51000", Msg: "Parameter error"}, nil
		}},
		{"short_oi_row", marketdata.ErrProtocol, func(context.Context, string, url.Values) (okxReply, error) {
			return okxReply{Data: [][]string{{strconv.FormatInt(closedBar.UnixMilli(), 10), "100", "10"}}}, nil
		}},
		{"negative_oi", marketdata.ErrProtocol, func(context.Context, string, url.Values) (okxReply, error) {
			return okxReply{Data: [][]string{{strconv.FormatInt(closedBar.UnixMilli(), 10), "100", "-1", "1000"}}}, nil
		}},
		{"stuck_cursor", marketdata.ErrProtocol, func(context.Context, string, url.Values) (okxReply, error) {
			return okxReply{Data: [][]string{{strconv.FormatInt(openBar.UnixMilli(), 10), "100", "10", "1000"}}}, nil
		}},
	} {
		var calls int32
		c := &blockingClient{handle: func(ctx context.Context, p string, q url.Values) (okxReply, error) {
			atomic.AddInt32(&calls, 1)
			return tc.handle(ctx, p, q)
		}}
		_, callErr := testAdapter(marketdata.InstrumentSwap, c, now).FetchFields(context.Background(), marketdata.FieldRequest{
			ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
			Fields: []string{domain.FieldOpenInterest},
			Start:  closedBar, End: openBar,
		})
		require.ErrorIs(t, callErr, tc.wantErr, tc.name)
		require.Equal(t, int32(1), atomic.LoadInt32(&calls), "%s 不应重试", tc.name)
	}

	// 7. 超过 maxPages 未收敛必须报 ErrProtocol（防删掉 done 守卫退化成静默截断）。
	var stepCursor int64 = openBar.UnixMilli()
	infiniteFake := &fakeOKX{handle: func(string, url.Values) okxReply {
		// 每次只退 1ms（仍大于 firstMS 且满页），迫使翻页耗尽 maxPages。
		stepCursor--
		return okxReply{Data: [][]string{{strconv.FormatInt(stepCursor, 10), "1.1"}}}
	}}
	_, err = testAdapter(marketdata.InstrumentSwap, infiniteFake, now).FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTC-USDT-SWAP", Frequency: "1h",
		Fields: []string{domain.FieldLSAccountRatio},
		Start:  closedBar, End: openBar,
	})
	require.ErrorIs(t, err, marketdata.ErrProtocol, "翻页超上限未收敛必须报 ErrProtocol")
}
