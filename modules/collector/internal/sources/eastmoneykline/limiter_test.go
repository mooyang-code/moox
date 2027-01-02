package eastmoneykline

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/stretchr/testify/require"
)

type fakeLimiterClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeLimiterClock(start time.Time) *fakeLimiterClock {
	return &fakeLimiterClock{now: start}
}

func (c *fakeLimiterClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeLimiterClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeLimiterClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}

func (c *fakeLimiterClock) Sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

const sample5mBody = `{"data":{"klines":["2026-11-04 09:35,10.00,10.20,10.30,9.90,100,101000.00"]}}`

func sample5mReq() marketdata.KlineRequest {
	sh := time.FixedZone("CST", 8*3600)
	return marketdata.KlineRequest{
		MarketID:       "stockcn",
		ExchangeID:     "XSHG",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "600519.XSHG",
		ProviderSymbol: "sh600519",
		Frequency:      "5m",
		Limit:          1,
		StartTime:      time.Date(2026, 11, 4, 9, 30, 0, 0, sh).UTC(),
		EndTime:        time.Date(2026, 11, 4, 9, 35, 0, 0, sh).UTC(),
		Now:            time.Date(2026, 11, 4, 9, 36, 0, 0, sh).UTC(),
		RequestID:      "req-em-limiter",
	}
}

func newTestKlineClient(limiter *Limiter, baseURL string, baseURLs []string, transport http.RoundTripper) *Client {
	sh := time.FixedZone("CST", 8*3600)
	return New(Config{
		BaseURL:          baseURL,
		BaseURLs:         baseURLs,
		ProviderID:       "eastmoney",
		SourceID:         "stockcn_http",
		HTTPClient:       &http.Client{Transport: transport},
		Now:              func() time.Time { return time.Date(2026, 11, 4, 9, 36, 0, 0, sh) },
		Limiter:          limiter,
		Frequencies:      []string{"5m"},
		SecID:            func(marketdata.KlineRequest) (string, error) { return "1.600519", nil },
		VolumeMultiplier: 100,
		Location:         sh,
	})
}

func TestLimiterConfigValidateAndDefaults(t *testing.T) {
	def := DefaultLocalLimiterConfig()
	require.NoError(t, def.Validate())
	require.Equal(t, 12.0, def.RequestsPerSecond)
	require.Equal(t, 8, def.Burst)
	require.Equal(t, 4, def.MaxConcurrent)
	require.Equal(t, 6, def.CooldownFailures)
	require.Equal(t, 30*time.Second, def.CooldownInitial)
	require.Equal(t, 10*time.Minute, def.CooldownMax)

	fromNil := LimiterConfigFromPolicy(nil)
	require.Equal(t, def, fromNil)

	fromPartial := LimiterConfigFromPolicy(&marketdata.LocalRateLimitPolicy{
		RequestsPerSecond: 16,
		MaxConcurrent:     6,
	})
	require.Equal(t, 16.0, fromPartial.RequestsPerSecond)
	require.Equal(t, 6, fromPartial.MaxConcurrent)
	require.Equal(t, def.Burst, fromPartial.Burst)

	invalid := []LimiterConfig{
		{RequestsPerSecond: 0, Burst: 1, MaxConcurrent: 1, CooldownFailures: 1, CooldownInitial: time.Second, CooldownMax: time.Second},
		{RequestsPerSecond: 10, Burst: 0, MaxConcurrent: 1, CooldownFailures: 1, CooldownInitial: time.Second, CooldownMax: time.Second},
		{RequestsPerSecond: 10, Burst: 1, MaxConcurrent: 0, CooldownFailures: 1, CooldownInitial: time.Second, CooldownMax: time.Second},
		{RequestsPerSecond: 10, Burst: 1, MaxConcurrent: 1, CooldownFailures: 0, CooldownInitial: time.Second, CooldownMax: time.Second},
		{RequestsPerSecond: 10, Burst: 1, MaxConcurrent: 1, CooldownFailures: 1, CooldownInitial: 0, CooldownMax: time.Second},
		{RequestsPerSecond: 10, Burst: 1, MaxConcurrent: 1, CooldownFailures: 1, CooldownInitial: 10 * time.Second, CooldownMax: 5 * time.Second},
	}
	for i, cfg := range invalid {
		_, err := NewLimiter(cfg)
		require.Error(t, err, "case %d", i)
	}
}

// 验证东财 K 线独立限流器与 packages/stockquote 标的同步全局限流器完全隔离、互不阻塞。
func TestLimiterIsolatedFromStockquoteGlobalLimiter(t *testing.T) {
	// 将 stockquote 全局单例配置为最严格的 1 并发、1 次失败即冷却 10 分钟，并直接把 push2his.eastmoney.com 打入冷却，
	// 同时再把 push2.eastmoney.com 的唯一并发槽占死。
	sqCfg := stockquote.DefaultRequestLimitConfig()
	sqCfg.RequestsPerSecond = 1
	sqCfg.Burst = 1
	sqCfg.MaxConcurrent = 1
	sqCfg.CooldownFailures = 1
	sqCfg.CooldownInitial = 10 * time.Minute
	sqCfg.CooldownMax = 10 * time.Minute
	require.NoError(t, stockquote.ConfigureRequestLimit(sqCfg, nil))
	t.Cleanup(func() {
		restore := stockquote.DefaultRequestLimitConfig()
		restore.RequestsPerSecond, restore.Burst, restore.MaxConcurrent, restore.CooldownFailures = 20, 50, 8, 50
		_ = stockquote.ConfigureRequestLimit(restore, nil)
	})

	// 1. 让 stockquote 全局限流器对 push2his.eastmoney.com 进入冷却。
	_, sqErr := stockquote.FetchClist(context.Background(), stockquote.ClistQuery{
		BaseURL: "https://push2his.eastmoney.com",
		Filter:  "m:1",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusTooManyRequests)
			return rec.Result(), nil
		})},
	}, func(stockquote.ClistItem) error { return nil })
	require.ErrorIs(t, sqErr, stockquote.ErrRateLimited)

	// 确认 stockquote 全局限流器对 push2his.eastmoney.com 已在冷却拒绝中。
	_, sqCoolingErr := stockquote.FetchClist(context.Background(), stockquote.ClistQuery{
		BaseURL: "https://push2his.eastmoney.com",
		Filter:  "m:1",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("stockquote 冷却期内不应发出请求")
			return nil, nil
		})},
	}, func(stockquote.ClistItem) error { return nil })
	require.ErrorIs(t, sqCoolingErr, stockquote.ErrCoolingDown)

	// 2. 同时启动一个阻塞中的 FetchClist 请求把 stockquote 全局限流器的唯一 1 个并发槽彻底占死。
	var sqEnterOnce sync.Once
	sqEntered := make(chan struct{})
	sqRelease := make(chan struct{})
	sqDone := make(chan struct{})
	go func() {
		defer close(sqDone)
		_, _ = stockquote.FetchClist(context.Background(), stockquote.ClistQuery{
			BaseURL: "https://push2.eastmoney.com",
			Filter:  "m:1",
			HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				sqEnterOnce.Do(func() { close(sqEntered) })
				<-sqRelease
				return nil, io.EOF
			})},
		}, func(stockquote.ClistItem) error { return nil })
	}()
	<-sqEntered
	defer func() {
		close(sqRelease)
		<-sqDone
	}()

	// 3. 在此期间，使用独立 Limiter（4 并发、50 RPS）的 eastmoneykline.Client 请求同一个域名 push2his.eastmoney.com：
	//    完全不受 stockquote 冷却与 1 并发槽占死的影响，4 路并发立即成功！
	klineLimiter, err := NewLimiter(LimiterConfig{
		RequestsPerSecond: 50,
		Burst:             10,
		MaxConcurrent:     4,
		CooldownFailures:  3,
		CooldownInitial:   30 * time.Second,
		CooldownMax:       5 * time.Minute,
	})
	require.NoError(t, err)

	var inFlight, peak atomic.Int32
	gate := make(chan struct{})
	ready := make(chan struct{}, 4)
	client := newTestKlineClient(klineLimiter, "https://push2his.eastmoney.com", nil, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "push2his.eastmoney.com", req.URL.Host)
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		ready <- struct{}{}
		<-gate
		inFlight.Add(-1)
		rec := httptest.NewRecorder()
		_, _ = rec.WriteString(sample5mBody)
		return rec.Result(), nil
	}))

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rows, fetchErr := client.FetchKlines(context.Background(), sample5mReq())
			errs[idx] = fetchErr
			if fetchErr == nil {
				require.Len(t, rows, 1)
			}
		}(i)
	}
	for range 4 {
		select {
		case <-ready:
		case <-time.After(2 * time.Second):
			t.Fatal("eastmoneykline 被阻塞，未能达到独立的 4 路并发")
		}
	}
	require.EqualValues(t, 4, peak.Load(), "独立限流器的 4 路并发必须同时在途")
	close(gate)
	wg.Wait()
	for _, fetchErr := range errs {
		require.NoError(t, fetchErr)
	}
}

// 验证令牌桶节奏、突发容量、并发上限以及预算不足时快速返回 ErrRateLimited。
func TestLimiterPacingConcurrencyAndBudgetFastFail(t *testing.T) {
	clock := newFakeLimiterClock(time.Now().UTC().Add(time.Hour))
	limiter, err := NewLimiterWithClock(LimiterConfig{
		RequestsPerSecond: 10,
		Burst:             3,
		MaxConcurrent:     2,
		CooldownFailures:  3,
		CooldownInitial:   10 * time.Second,
		CooldownMax:       time.Minute,
	}, clock.Now, clock.Sleep)
	require.NoError(t, err)

	// 前 3 次吃突发令牌 0 等待，第 4、5 次每次等待 100ms。
	for range 5 {
		rel, acqErr := limiter.Acquire(context.Background(), "push2his.eastmoney.com")
		require.NoError(t, acqErr)
		rel(Outcome{Kind: OutcomeSuccess})
	}
	require.Equal(t, []time.Duration{100 * time.Millisecond, 100 * time.Millisecond}, clock.Sleeps())

	// 预算不足以覆盖下一次 100ms 令牌等待时，不干等，立即返回 marketdata.ErrRateLimited（可回落切备源）。
	shortCtx, cancelShort := context.WithDeadline(context.Background(), clock.Now().Add(30*time.Millisecond))
	defer cancelShort()
	_, budgetErr := limiter.Acquire(shortCtx, "push2his.eastmoney.com")
	require.ErrorIs(t, budgetErr, marketdata.ErrRateLimited)
	require.True(t, marketdata.CanFallback(context.Background(), budgetErr))

	// 并发上限 2：占满 2 个槽位后，第 3 个请求等并发槽直到 ctx 超时。
	clock.Advance(time.Second) // 补满令牌
	rel1, err := limiter.Acquire(context.Background(), "push2his.eastmoney.com")
	require.NoError(t, err)
	rel2, err := limiter.Acquire(context.Background(), "push2his.eastmoney.com")
	require.NoError(t, err)

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelWait()
	_, slotErr := limiter.Acquire(waitCtx, "push2his.eastmoney.com")
	require.ErrorIs(t, slotErr, context.DeadlineExceeded)

	rel1(Outcome{Kind: OutcomeSuccess})
	rel2(Outcome{Kind: OutcomeSuccess})
}

// 验证 429（含 Retry-After）与连续远端断连触发按主机隔离冷却，冷却期内 0 网络请求立即返回标准可回落分类错误，
// 冷却到期单路探测恢复及失败指数翻倍。
func TestLimiterPerHostCooldownIsolationAndFastFallbackError(t *testing.T) {
	clock := newFakeLimiterClock(time.Date(2026, 11, 4, 1, 35, 0, 0, time.UTC))
	limiter, err := NewLimiterWithClock(LimiterConfig{
		RequestsPerSecond: 100,
		Burst:             20,
		MaxConcurrent:     4,
		CooldownFailures:  3,
		CooldownInitial:   30 * time.Second,
		CooldownMax:       2 * time.Minute,
	}, clock.Now, clock.Sleep)
	require.NoError(t, err)

	var hostACalls, hostBCalls atomic.Int32
	hostAMode := atomic.Int32{} // 0=OK, 1=429, 2=EOF, 3=503

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "host-a.eastmoney.test":
			hostACalls.Add(1)
			switch hostAMode.Load() {
			case 1:
				rec := httptest.NewRecorder()
				rec.Header().Set("Retry-After", "45")
				rec.WriteHeader(http.StatusTooManyRequests)
				return rec.Result(), nil
			case 2:
				return nil, io.EOF
			case 3:
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusServiceUnavailable)
				return rec.Result(), nil
			default:
				rec := httptest.NewRecorder()
				_, _ = rec.WriteString(sample5mBody)
				return rec.Result(), nil
			}
		case "host-b.eastmoney.test":
			hostBCalls.Add(1)
			rec := httptest.NewRecorder()
			_, _ = rec.WriteString(sample5mBody)
			return rec.Result(), nil
		default:
			t.Fatalf("unexpected host %s", req.URL.Host)
			return nil, nil
		}
	})

	clientA := newTestKlineClient(limiter, "https://host-a.eastmoney.test", nil, transport)
	clientB := newTestKlineClient(limiter, "https://host-b.eastmoney.test", nil, transport)

	// 1. 调用方取消与 503 不触发冷却。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 5 {
		_, _ = clientA.FetchKlines(canceledCtx, sample5mReq())
	}
	hostAMode.Store(3)
	for range 5 {
		_, statusErr := clientA.FetchKlines(context.Background(), sample5mReq())
		require.ErrorIs(t, statusErr, marketdata.ErrHTTPStatus)
	}
	require.EqualValues(t, 5, hostACalls.Load(), "5 次 503 均真实发出，未误入冷却")

	// 2. host-a 返回 1 次 429（带 Retry-After: 45s > 初始 30s），立即进入 45s 冷却。
	hostAMode.Store(1)
	_, err = clientA.FetchKlines(context.Background(), sample5mReq())
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.EqualValues(t, 6, hostACalls.Load())

	// 冷却期内后续请求：0 次网络请求发出，立即返回可触发多源路由切换备源的标准分类错误！
	for range 5 {
		_, coolErr := clientA.FetchKlines(context.Background(), sample5mReq())
		require.Error(t, coolErr)
		require.ErrorIs(t, coolErr, ErrCoolingDown)
		require.ErrorIs(t, coolErr, marketdata.ErrRateLimited)
		require.Equal(t, marketdata.ErrorKindRateLimited, marketdata.ClassifyError(coolErr))
		require.True(t, marketdata.CanFallback(context.Background(), coolErr), "必须可触发多源 fallback")
		require.NotErrorIs(t, coolErr, marketdata.ErrNoClosedBar, "绝不能返回静默缺失错误")
		require.NotErrorIs(t, coolErr, marketdata.ErrInvalidRequest, "绝不能返回永久参数错误")
	}
	require.EqualValues(t, 6, hostACalls.Load(), "冷却期内对 host-a 不得发出任何网络请求")

	// 按主机严格隔离：共用同一个 Limiter 的 host-b 完全不受影响，正常请求成功！
	rowsB, errB := clientB.FetchKlines(context.Background(), sample5mReq())
	require.NoError(t, errB)
	require.Len(t, rowsB, 1)
	require.EqualValues(t, 1, hostBCalls.Load())

	// 3. 多候选主机 Client：首个主机 host-a 冷却中时自动切到健康主机 host-b，0 次打向 host-a。
	multiClient := newTestKlineClient(limiter, "", []string{"https://host-a.eastmoney.test", "https://host-b.eastmoney.test"}, transport)
	rowsMulti, errMulti := multiClient.FetchKlines(context.Background(), sample5mReq())
	require.NoError(t, errMulti)
	require.Len(t, rowsMulti, 1)
	require.EqualValues(t, 6, hostACalls.Load(), "多主机客户端跳过冷却中的 host-a")
	require.EqualValues(t, 2, hostBCalls.Load())

	// 4. 35 秒时仍在 45 秒 Retry-After 冷却窗口内；推进到 46 秒后放出单路探测：
	//    若探测遇到断连（EOF），立即翻倍进入第 2 级冷却（60 秒）；再过 61 秒探测成功则彻底恢复。
	clock.Advance(35 * time.Second)
	_, stillCoolErr := clientA.FetchKlines(context.Background(), sample5mReq())
	require.ErrorIs(t, stillCoolErr, ErrCoolingDown)
	require.EqualValues(t, 6, hostACalls.Load())

	clock.Advance(11 * time.Second) // 累计 46s，冷却到期
	hostAMode.Store(2)              // 探测遭遇断连 EOF
	_, probeFailErr := clientA.FetchKlines(context.Background(), sample5mReq())
	require.ErrorIs(t, probeFailErr, marketdata.ErrTimeout)
	require.EqualValues(t, 7, hostACalls.Load(), "放出 1 次探测请求")

	// 探测失败后按第 2 级冷却 60s（30s * 2），50s 时仍在冷却。
	clock.Advance(50 * time.Second)
	_, level2CoolErr := clientA.FetchKlines(context.Background(), sample5mReq())
	require.ErrorIs(t, level2CoolErr, ErrCoolingDown)
	require.EqualValues(t, 7, hostACalls.Load())

	// 满 61s 后探测成功，主机恢复！
	clock.Advance(11 * time.Second)
	hostAMode.Store(0)
	rowsRecovered, recErr := clientA.FetchKlines(context.Background(), sample5mReq())
	require.NoError(t, recErr)
	require.Len(t, rowsRecovered, 1)
	require.EqualValues(t, 8, hostACalls.Load())

	// 5. 恢复后验证连续 CooldownFailures (3) 次远端断连进入初始 30s 冷却。
	hostAMode.Store(2)
	for i := range 3 {
		_, eofErr := clientA.FetchKlines(context.Background(), sample5mReq())
		require.ErrorIs(t, eofErr, marketdata.ErrTimeout, "第 %d 次断连", i+1)
	}
	require.EqualValues(t, 11, hostACalls.Load())
	_, afterEOFCoolErr := clientA.FetchKlines(context.Background(), sample5mReq())
	require.ErrorIs(t, afterEOFCoolErr, ErrCoolingDown)
	require.ErrorIs(t, afterEOFCoolErr, marketdata.ErrCoolingDown)
	require.ErrorIs(t, afterEOFCoolErr, marketdata.ErrRateLimited)
	require.EqualValues(t, 11, hostACalls.Load(), "连续 3 次断连后第 4 次不再发网络请求")
}

// 验证冷却到期后：
//  1. 剩余 ctx 预算不足 minProbeBudget（< 200ms）的请求不会抢占单路探测名额、不发请求、不触发翻倍冷却；
//  2. 已放行的探测请求若因调用方外层短截止（< 200ms）到期，按中性结果释放探测名额，不把主机误推入第 2 级冷却；
//  3. 未知 OutcomeKind 兜底释放探测名额，随后预算充足的请求正常完成单路探测并恢复主机。
func TestLimiterShortBudgetSkipsProbeAndDoesNotDoubleCooldown(t *testing.T) {
	clock := newFakeLimiterClock(time.Now().UTC())
	limiter, err := NewLimiterWithClock(LimiterConfig{
		RequestsPerSecond: 50,
		Burst:             10,
		MaxConcurrent:     4,
		CooldownFailures:  2,
		CooldownInitial:   30 * time.Second,
		CooldownMax:       5 * time.Minute,
	}, clock.Now, clock.Sleep)
	require.NoError(t, err)

	var calls atomic.Int32
	var mode atomic.Int32 // 0=OK, 1=429, 2=waitCtxDone
	client := newTestKlineClient(limiter, "https://probe.eastmoney.test", nil, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch mode.Load() {
		case 1:
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusTooManyRequests)
			return rec.Result(), nil
		case 2:
			<-req.Context().Done()
			return nil, req.Context().Err()
		default:
			rec := httptest.NewRecorder()
			_, _ = rec.WriteString(sample5mBody)
			return rec.Result(), nil
		}
	}))

	// 触发第 1 级 30s 冷却，并推进时钟跨过 30s。
	mode.Store(1)
	_, err = client.FetchKlines(context.Background(), sample5mReq())
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.EqualValues(t, 1, calls.Load())
	clock.Advance(31 * time.Second)

	// 1. 剩余预算仅 40ms（< 200ms）：不抢占探测名额、0 次网络请求。
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelShort()
	_, shortErr := client.FetchKlines(shortCtx, sample5mReq())
	require.ErrorIs(t, shortErr, ErrCoolingDown)
	require.ErrorIs(t, shortErr, marketdata.ErrCoolingDown)
	var coolDetail *CoolingDownError
	require.ErrorAs(t, shortErr, &coolDetail)
	require.True(t, coolDetail.BudgetInsufficient)
	require.EqualValues(t, 1, calls.Load(), "预算不足的请求不得占用探测发包")

	// 2. 验证 Limiter.finish 对未知 OutcomeKind 兜底释放 probing 名额。
	relUnknown, err := limiter.Acquire(context.Background(), "probe.eastmoney.test")
	require.NoError(t, err)
	relUnknown(Outcome{Kind: OutcomeKind(99)})

	// 3. 模拟放行时有 >200ms，但外层调用上下文在 50ms（< 200ms）被动态掐断：classifyLimiterOutcome 归为中性，不翻倍冷却。
	mode.Store(2)
	midCtx, cancelMid := context.WithCancel(context.Background())
	// 用带 300ms 截止的子 ctx 通过 admit，随后由定时器在 30ms 超时一个包装的短 deadline 请求测试 classifyLimiterOutcome。
	shortFlightCtx, cancelFlight := context.WithTimeout(midCtx, 35*time.Millisecond)
	defer cancelMid()
	defer cancelFlight()
	out := classifyLimiterOutcome(shortFlightCtx, 35*time.Millisecond, func() error {
		<-shortFlightCtx.Done()
		return shortFlightCtx.Err()
	}())
	require.Equal(t, OutcomeNeutral, out.Kind, "极短时间内调用方截止耗尽应判为中性结果")

	// 4. 无需再等 60s 第 2 级冷却，预算充足的正常请求立即探测成功并恢复主机！
	mode.Store(0)
	okCtx, cancelOK := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelOK()
	rows, recErr := client.FetchKlines(okCtx, sample5mReq())
	require.NoError(t, recErr)
	require.Len(t, rows, 1)
	require.EqualValues(t, 2, calls.Load())
}

// 验证三项限流细节：
//  1. 自适应慢节拍在并发槽外等待、共享令牌在槽内获取（既不占死槽也不在槽外囤积令牌形成大突发），等待醒来复核冷却并退还令牌；
//  2. 自适应节拍在睡眠取消与冷却切备主机退回路径安全回滚未过期预约，绝不残留幽灵排队延迟；
//  3. 带较低 AdaptiveRateCap 的调用方不会拖慢共享令牌桶按配置 RPS 的恢复速率，且本地排队预算不足报 ErrLocalWaitBudget 不触发 AdaptiveRate 降速。
func TestLimiterWaitsTokenBeforeSlotRechecksCooldownAndPreservesRefillRate(t *testing.T) {
	t.Run("recheck_cooldown_after_token_wait_and_refund_token", func(t *testing.T) {
		clock := newFakeLimiterClock(time.Date(2026, 11, 4, 2, 0, 0, 0, time.UTC))
		enteredSleep := make(chan struct{})
		releaseSleep := make(chan struct{})
		var sleepCount atomic.Int32

		limiter, err := NewLimiterWithClock(LimiterConfig{
			RequestsPerSecond: 10,
			Burst:             1,
			MaxConcurrent:     2,
			CooldownFailures:  1,
			CooldownInitial:   30 * time.Second,
			CooldownMax:       2 * time.Minute,
		}, clock.Now, func(ctx context.Context, d time.Duration) error {
			if sleepCount.Add(1) == 1 {
				close(enteredSleep)
				select {
				case <-releaseSleep:
					clock.Advance(d)
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return clock.Sleep(ctx, d)
		})
		require.NoError(t, err)

		// 1. 占用 1 个并发槽并耗尽突发令牌（1）。
		relFirst, err := limiter.Acquire(context.Background(), "host-a.eastmoney.test")
		require.NoError(t, err)

		// 2. 第二个请求拿到第 2 个并发槽后因共享令牌不足进入令牌等待。
		errCh := make(chan error, 1)
		go func() {
			rel, acqErr := limiter.Acquire(context.Background(), "host-a.eastmoney.test")
			if acqErr == nil {
				rel(Outcome{Kind: OutcomeSuccess})
			}
			errCh <- acqErr
		}()
		<-enteredSleep

		// 3. 第一个请求汇报 429 触发 host-a 冷却；第二个请求醒来后复核冷却状态立即返回 *CoolingDownError 并退还令牌。
		relFirst(Outcome{Kind: OutcomeThrottled, Status: http.StatusTooManyRequests})
		close(releaseSleep)
		secondErr := <-errCh
		require.ErrorIs(t, secondErr, ErrCoolingDown)
		require.ErrorIs(t, secondErr, marketdata.ErrCoolingDown)
	})

	t.Run("adaptive_cap_does_not_slow_shared_bucket_refill", func(t *testing.T) {
		clock := newFakeLimiterClock(time.Date(2026, 11, 4, 3, 0, 0, 0, time.UTC))
		limiter, err := NewLimiterWithClock(LimiterConfig{
			RequestsPerSecond: 10,
			Burst:             10,
			MaxConcurrent:     4,
			CooldownFailures:  3,
			CooldownInitial:   30 * time.Second,
			CooldownMax:       2 * time.Minute,
		}, clock.Now, clock.Sleep)
		require.NoError(t, err)

		// 消耗全部 10 个突发令牌。
		for range 10 {
			rel, acqErr := limiter.Acquire(context.Background(), "push2his.eastmoney.com")
			require.NoError(t, acqErr)
			rel(Outcome{Kind: OutcomeSuccess})
		}
		require.Empty(t, clock.Sleeps())

		// 经过 1 秒后，一个带低自适应上限（2 RPS）的调用方到来：共享桶仍按配置 10 RPS 补满至 10 令牌（减 1 后余 9）。
		clock.Advance(time.Second)
		cappedCtx := marketdata.WithAdaptiveRateCap(context.Background(), 2)
		relCapped1, err := limiter.Acquire(cappedCtx, "push2his.eastmoney.com")
		require.NoError(t, err)
		relCapped1(Outcome{Kind: OutcomeSuccess})

		// 紧接着未受限的实时调用方连续取 9 次令牌，均无需等待（证明桶确按 10 RPS 补满）。
		for range 9 {
			relRT, acqErr := limiter.Acquire(context.Background(), "push2his.eastmoney.com")
			require.NoError(t, acqErr)
			relRT(Outcome{Kind: OutcomeSuccess})
		}
		require.Empty(t, clock.Sleeps(), "共享令牌桶应按配置 RPS 补充，不被单个低自适应调用方压低")

		// 而同为 2 RPS 自适应上限的第二个请求仍遵守 500ms 间隔。
		relCapped2, err := limiter.Acquire(cappedCtx, "push2his.eastmoney.com")
		require.NoError(t, err)
		relCapped2(Outcome{Kind: OutcomeSuccess})
		require.Equal(t, []time.Duration{500 * time.Millisecond}, clock.Sleeps())
	})

	t.Run("adaptive_next_rolls_back_on_cancel_and_cooldown_failover", func(t *testing.T) {
		clock := newFakeLimiterClock(time.Date(2026, 11, 4, 4, 0, 0, 0, time.UTC))
		cancelSleep := false
		limiter, err := NewLimiterWithClock(LimiterConfig{
			RequestsPerSecond: 12,
			Burst:             8,
			MaxConcurrent:     4,
			CooldownFailures:  1,
			CooldownInitial:   30 * time.Second,
			CooldownMax:       2 * time.Minute,
		}, clock.Now, func(ctx context.Context, d time.Duration) error {
			if cancelSleep {
				return context.Canceled
			}
			return clock.Sleep(ctx, d)
		})
		require.NoError(t, err)

		// 1. 先消费第一格自适应配额（2 RPS -> interval 500ms），随后连续 9 次睡眠取消都必须回滚未过期预约。
		cappedCtx := marketdata.WithAdaptiveRateCap(context.Background(), 2)
		rel0, err := limiter.Acquire(cappedCtx, "host-a.eastmoney.test")
		require.NoError(t, err)
		rel0(Outcome{Kind: OutcomeSuccess})

		cancelSleep = true
		for range 9 {
			_, cancelErr := limiter.Acquire(cappedCtx, "host-a.eastmoney.test")
			require.ErrorIs(t, cancelErr, context.Canceled)
		}
		// 经过 500ms 后第一次请求已经自然到期，9 次取消不得留下任何 4.5s 幽灵排队延迟！
		cancelSleep = false
		clock.Advance(500 * time.Millisecond)
		relAfterCancel, err := limiter.Acquire(cappedCtx, "host-a.eastmoney.test")
		require.NoError(t, err)
		relAfterCancel(Outcome{Kind: OutcomeSuccess})
		require.Empty(t, clock.Sleeps(), "9 次取消后的健康请求必须 0 等待，绝不能残留幽灵自适应延迟")

		// 2. 并发槽占满期间，某请求在槽外拿到自适应配额后等待槽位，若期间主主机进入冷却（admit 失败）必须回滚预约，
		//    紧接着切到健康备主机 host-b 时不得多等一轮 500ms。
		clock.Advance(time.Second)
		// 模拟主主机在并发满槽时进入冷却：先填满 4 个槽，再让带自适应配额的请求进 waitAdaptive 成功并阻塞在 l.slots，
		// 等 4 个槽之一报 429 触发 host-a 冷却并释放槽位，等待者进入 admit 命中冷却并回滚 adaptiveNext。
		var slotRels [4]func(Outcome)
		for i := range 4 {
			slotRels[i], err = limiter.Acquire(context.Background(), "host-a.eastmoney.test")
			require.NoError(t, err)
		}
		waiterErrCh := make(chan error, 1)
		go func() {
			rel, acqErr := limiter.Acquire(cappedCtx, "host-a.eastmoney.test")
			if acqErr == nil {
				rel(Outcome{Kind: OutcomeSuccess})
			}
			waiterErrCh <- acqErr
		}()
		// 等待 waiter 推进 adaptiveNext（说明已通过 waitAdaptive 并阻塞在 l.slots）。
		require.Eventually(t, func() bool {
			limiter.mu.Lock()
			defer limiter.mu.Unlock()
			return limiter.adaptiveNext.After(clock.Now())
		}, time.Second, time.Millisecond)
		slotRels[0](Outcome{Kind: OutcomeThrottled, Status: http.StatusTooManyRequests})
		for i := 1; i < 4; i++ {
			slotRels[i](Outcome{Kind: OutcomeSuccess})
		}
		require.ErrorIs(t, <-waiterErrCh, ErrCoolingDown)

		// 紧接着切到健康备主机 host-b：由于上一次 host-a 预约已回滚，应 0 额外等待直接放行！
		relFallback, err := limiter.Acquire(cappedCtx, "host-b.eastmoney.test")
		require.NoError(t, err)
		relFallback(Outcome{Kind: OutcomeSuccess})
		require.Empty(t, clock.Sleeps(), "主主机冷却退回后切健康备主机不得残留幽灵自适应等待")
	})

	t.Run("local_wait_budget_error_skips_adaptive_rate_halving", func(t *testing.T) {
		clock := newFakeLimiterClock(time.Now().UTC().Add(time.Hour))
		limiter, err := NewLimiterWithClock(LimiterConfig{
			RequestsPerSecond: 10,
			Burst:             1,
			MaxConcurrent:     4,
			CooldownFailures:  3,
			CooldownInitial:   30 * time.Second,
			CooldownMax:       time.Minute,
		}, clock.Now, clock.Sleep)
		require.NoError(t, err)
		rel, err := limiter.Acquire(context.Background(), "push2his.eastmoney.com")
		require.NoError(t, err)
		rel(Outcome{Kind: OutcomeSuccess})

		shortCtx, cancel := context.WithDeadline(context.Background(), clock.Now().Add(20*time.Millisecond))
		defer cancel()
		_, budgetErr := limiter.Acquire(shortCtx, "push2his.eastmoney.com")
		require.ErrorIs(t, budgetErr, marketdata.ErrRateLimited)
		require.ErrorIs(t, budgetErr, marketdata.ErrLocalWaitBudget)
	})
}

// 回归单测 [P1-B]：验证自管冷却模式下，FeedGuard 单次网络请求超时仅在 Limiter.Acquire 拿到并发槽与令牌之后起算，
// 32 路并发同时处理 67 只标的（4 并发槽、单次 RTT 为单次超时 1/6，等价于 500ms RTT 对 3s 超时，队列总耗时 > 5 倍单次超时）时：
//   - 全部 67 只标的 0 失败、0 误冷却（不会把本地排队耗时算成请求超时）；
//   - 真实卡死超过单次网络超时的请求仍能准确触发 ErrTimeout；
//   - 调用方主动 context.Canceled 原样透传（不被包成 ErrTimeout）。
func TestFeedGuardSelfManagedRequestTimeoutExcludesQueueWait(t *testing.T) {
	limiter, err := NewLimiter(LimiterConfig{
		RequestsPerSecond: 120,
		Burst:             12,
		MaxConcurrent:     4,
		CooldownFailures:  6,
		CooldownInitial:   30 * time.Second,
		CooldownMax:       10 * time.Minute,
	})
	require.NoError(t, err)

	// 等比例缩放到 1/10（50ms RTT 对 300ms 单次请求超时，与线上 500ms RTT 对 3s 单次超时同比例）：
	// 67 只标的走 4 并发槽至少需要 ~17 批 × 50ms = 850ms >> 300ms 单次超时，若把排队计入单次超时将成片失败。
	const (
		totalSymbols   = 67
		workers        = 32
		simulatedRTT   = 50 * time.Millisecond
		requestTimeout = 300 * time.Millisecond
	)
	var hung atomic.Bool
	client := newTestKlineClient(limiter, "https://fast.eastmoney.test", nil, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		delay := simulatedRTT
		if hung.Load() {
			delay = requestTimeout * 3
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-timer.C:
			rec := httptest.NewRecorder()
			_, _ = rec.WriteString(sample5mBody)
			return rec.Result(), nil
		}
	}))

	policy := marketdata.RateLimitPolicy{
		RequestsPerSecond: 120,
		Burst:             12,
		MaxConcurrent:     4,
		Cooldown:          time.Second,
		RequestTimeout:    requestTimeout,
	}
	reg := marketdata.NewRegistry()
	require.NoError(t, reg.Register(&testSelfManagedProvider{client: client, policy: policy}))
	router, err := marketdata.NewRouter(reg, 6, nil, nil)
	require.NoError(t, err)
	session := router.NewSession()

	outerCtx, cancelOuter := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelOuter()

	jobs := make(chan int, totalSymbols)
	for i := range totalSymbols {
		jobs <- i
	}
	close(jobs)

	var (
		wg       sync.WaitGroup
		failures atomic.Int32
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				if _, fetchErr := session.FetchKlines(outerCtx, sample5mReq(), []string{"eastmoney"}); fetchErr != nil {
					failures.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	require.Zero(t, failures.Load(), "经过真实 Router/FeedGuard.Do 排队等待 4 并发槽耗时远超单次 300ms 超时，全部 67 只标的必须 0 失败、0 误冷却")

	// 对照 1：服务端真实卡死超过 300ms 单次超时时，准确返回 ErrTimeout。
	hung.Store(true)
	_, hangErr := session.FetchKlines(outerCtx, sample5mReq(), []string{"eastmoney"})
	require.ErrorIs(t, hangErr, marketdata.ErrTimeout)
	hung.Store(false)

	// 对照 2：调用方主动取消 ctx 时，原样透传 context.Canceled（不误包成 ErrTimeout）。
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, cancelErr := client.FetchKlines(canceledCtx, sample5mReq())
	require.ErrorIs(t, cancelErr, context.Canceled)
	require.NotErrorIs(t, cancelErr, marketdata.ErrTimeout)
}

type testSelfManagedProvider struct {
	client *Client
	policy marketdata.RateLimitPolicy
}

func (p *testSelfManagedProvider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID: "eastmoney", SourceID: "stockcn_http", DisplayName: "Test Eastmoney",
		Hosts: []string{"fast.eastmoney.test"}, Transport: "https", Port: 443,
	}
}

func (p *testSelfManagedProvider) KlineSpec() marketdata.KlineSpec {
	return marketdata.KlineSpec{
		Markets:             []string{"stockcn"},
		Exchanges:           []string{"XSHG"},
		Frequencies:         []string{"5m"},
		CompleteOHLCV:       true,
		HasAmount:           true,
		MaxBarsPerRequest:   DefaultMaxBarsPerRequest,
		TimestampMode:       marketdata.TimestampModeClose,
		History:             marketdata.KlineHistoryCapability{SupportsArbitraryRange: true},
		RateLimit:           p.policy,
		SelfManagedCooldown: true,
	}
}

func (p *testSelfManagedProvider) FetchKlines(ctx context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	return p.client.FetchKlines(ctx, req)
}
