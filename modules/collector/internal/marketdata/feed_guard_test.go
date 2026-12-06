package marketdata

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeSleeper struct {
	clock  *fakeClock
	mu     sync.Mutex
	sleeps []time.Duration
}

func (s *fakeSleeper) Sleep(d time.Duration) {
	s.mu.Lock()
	s.sleeps = append(s.sleeps, d)
	s.mu.Unlock()
	s.clock.Advance(d)
}

func (s *fakeSleeper) Durations() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.sleeps...)
}

func TestFeedGuardTokenBucketUsesBurstThenSleepsDeterministically(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 8, 29, 10, 0, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}
	guard, err := NewFeedGuard(RateLimitPolicy{
		RequestsPerSecond: 1,
		Burst:             2,
		MaxConcurrent:     1,
		Cooldown:          time.Second,
		RequestTimeout:    time.Second,
	}, clock, sleeper.Sleep)
	require.NoError(t, err)

	for i := 0; i < 2; i++ {
		require.NoError(t, guard.Do(context.Background(), func(context.Context) error { return nil }))
	}
	require.NoError(t, guard.Do(context.Background(), func(context.Context) error { return nil }))

	require.Equal(t, []time.Duration{time.Second}, sleeper.Durations())
}

func TestFeedGuardCooldownAfter429(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 8, 29, 11, 0, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}
	guard, err := NewFeedGuard(RateLimitPolicy{
		RequestsPerSecond: 100,
		Burst:             1,
		MaxConcurrent:     1,
		Cooldown:          2 * time.Second,
		RequestTimeout:    time.Second,
	}, clock, sleeper.Sleep)
	require.NoError(t, err)

	firstStarted := clock.Now()
	require.ErrorIs(t, guard.Do(context.Background(), func(context.Context) error {
		assert.Equal(t, firstStarted, clock.Now())
		return ErrRateLimited
	}), ErrRateLimited)

	var secondStarted time.Time
	require.NoError(t, guard.Do(context.Background(), func(context.Context) error {
		secondStarted = clock.Now()
		return nil
	}))

	require.Equal(t, []time.Duration{2 * time.Second}, sleeper.Durations())
	assert.Equal(t, firstStarted.Add(2*time.Second), secondStarted)
}

func TestFeedGuardMaxConcurrentBlocksSecondCall(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}
	guard, err := NewFeedGuard(RateLimitPolicy{
		RequestsPerSecond: 100,
		Burst:             2,
		MaxConcurrent:     1,
		Cooldown:          time.Second,
		RequestTimeout:    time.Second,
	}, clock, sleeper.Sleep)
	require.NoError(t, err)

	releaseFirst := make(chan struct{})
	firstEntered := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- guard.Do(context.Background(), func(context.Context) error {
			close(firstEntered)
			<-releaseFirst
			return nil
		})
	}()

	<-firstEntered

	secondEntered := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- guard.Do(context.Background(), func(context.Context) error {
			close(secondEntered)
			return nil
		})
	}()

	runtime.Gosched()
	select {
	case <-secondEntered:
		t.Fatal("second call entered while the first call still held the semaphore")
	default:
	}

	close(releaseFirst)
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	select {
	case <-secondEntered:
	default:
		t.Fatal("second call never entered after the semaphore was released")
	}
}

func TestFeedGuardAcquiresSemaphoreBeforeWaitingForRateLimit(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 8, 29, 12, 15, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}
	guard, err := NewFeedGuard(RateLimitPolicy{
		RequestsPerSecond: 1,
		Burst:             1,
		MaxConcurrent:     1,
		Cooldown:          time.Second,
		RequestTimeout:    time.Second,
	}, clock, sleeper.Sleep)
	require.NoError(t, err)

	releaseFirst := make(chan struct{})
	firstEntered := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- guard.Do(context.Background(), func(context.Context) error {
			close(firstEntered)
			<-releaseFirst
			return nil
		})
	}()
	<-firstEntered

	secondCtx, secondCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer secondCancel()
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- guard.Do(secondCtx, func(context.Context) error {
			return fmt.Errorf("second call entered while the semaphore was held")
		})
	}()
	require.ErrorIs(t, <-secondDone, context.DeadlineExceeded)
	require.Empty(t, sleeper.Durations())
	close(releaseFirst)
	require.NoError(t, <-firstDone)
}

func TestFeedGuardCanceledWaitDoesNotConsumeToken(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 8, 29, 12, 20, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}
	guard, err := NewFeedGuard(RateLimitPolicy{RequestsPerSecond: 1, Burst: 1, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: time.Second}, clock, sleeper.Sleep)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, guard.wait(ctx), context.Canceled)
	require.NoError(t, guard.Do(context.Background(), func(context.Context) error { return nil }))
	require.Empty(t, sleeper.Durations())
}

func TestFeedGuardRateLimitWaitIsCancelable(t *testing.T) {
	guard, err := NewFeedGuard(RateLimitPolicy{
		RequestsPerSecond: 1,
		Burst:             1,
		MaxConcurrent:     1,
		Cooldown:          time.Second,
		RequestTimeout:    time.Second,
	}, nil, nil)
	require.NoError(t, err)
	require.NoError(t, guard.Do(context.Background(), func(context.Context) error { return nil }))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- guard.Do(ctx, func(context.Context) error {
			return fmt.Errorf("canceled limiter wait entered provider call")
		})
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(200 * time.Millisecond):
		t.Fatal("rate limiter wait ignored cancellation")
	}
}

func TestInvocationBreakerAdmissionIsAtomic(t *testing.T) {
	session := NewInvocationBreaker(2).NewSession()
	start := make(chan struct{})
	results := make(chan bool, 16)
	var wg sync.WaitGroup
	for index := 0; index < cap(results); index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			admitted := session.Admit(context.Background(), "alpha")
			results <- admitted
			if admitted {
				session.Observe(context.Background(), "alpha", ErrTimeout)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	admitted := 0
	for result := range results {
		if result {
			admitted++
		}
	}
	require.Equal(t, 2, admitted)
}

func TestInvocationBreakerCountsTimeoutFailures(t *testing.T) {
	session := NewInvocationBreaker(2).NewSession()
	require.True(t, session.Admit(context.Background(), "alpha"))
	session.Observe(context.Background(), "alpha", ErrTimeout)
	require.True(t, session.Admit(context.Background(), "alpha"))
	session.Observe(context.Background(), "alpha", context.DeadlineExceeded)
	require.False(t, session.Admit(context.Background(), "alpha"))
}

func TestInvocationBreakerSuccessWakesWaitingAdmission(t *testing.T) {
	session := NewInvocationBreaker(1).NewSession()
	require.True(t, session.Admit(context.Background(), "alpha"))
	admitted := make(chan bool, 1)
	go func() { admitted <- session.Admit(context.Background(), "alpha") }()
	session.Observe(context.Background(), "alpha", nil)
	require.True(t, <-admitted)
	session.Observe(context.Background(), "alpha", nil)
}

func TestInvocationBreakerAdmissionWaitIsCancelable(t *testing.T) {
	session := NewInvocationBreaker(1).NewSession()
	require.True(t, session.Admit(context.Background(), "alpha"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.False(t, session.Admit(ctx, "alpha"))
	session.Observe(context.Background(), "alpha", nil)
}

func TestRouterSessionSharesInvocationBreakerAcrossSubjects(t *testing.T) {
	registry := NewRegistry()
	clock := newFakeClock(time.Date(2026, 8, 29, 12, 30, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}
	spec := KlineSpec{Markets: []string{"stockcn"}, Exchanges: []string{"XSHG"}, Frequencies: []string{"1m"}, CompleteOHLCV: true, HasAmount: true, MaxBarsPerRequest: 1, TimestampMode: TimestampModeOpen, RateLimit: RateLimitPolicy{RequestsPerSecond: 100, Burst: 10, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: time.Second}}
	failing := &stubKlineProvider{testProvider: testProvider{descriptor: ProviderDescriptor{ID: "alpha", DisplayName: "Alpha", Hosts: []string{"alpha.test"}}}, spec: spec, err: ErrProtocol}
	succeeding := &stubKlineProvider{testProvider: testProvider{descriptor: ProviderDescriptor{ID: "beta", DisplayName: "Beta", Hosts: []string{"beta.test"}}}, spec: spec, rows: []NormalizedKline{{SubjectID: "600000.XSHG"}}}
	require.NoError(t, registry.Register(failing))
	require.NoError(t, registry.Register(succeeding))
	router, err := NewRouter(registry, 2, clock, sleeper.Sleep)
	require.NoError(t, err)
	session := router.NewSession()
	for index := 0; index < 3; index++ {
		_, err := session.FetchKlines(context.Background(), KlineRequest{SubjectID: "600000.XSHG", ProviderSymbol: "sh600000", Frequency: "1m", Limit: 1, RequestID: fmt.Sprintf("req-%d", index)}, []string{"alpha", "beta"})
		require.NoError(t, err)
	}
	assert.Equal(t, 2, failing.Calls())
	assert.Equal(t, 3, succeeding.Calls())
}

func TestRouterSessionKeepsLastTimeoutWhenBreakerTrips(t *testing.T) {
	registry := NewRegistry()
	spec := KlineSpec{
		Markets: []string{"crypto"}, Instruments: []InstrumentType{InstrumentSwap}, Frequencies: []string{"1m"},
		CompleteOHLCV: true, HasAmount: true, MaxBarsPerRequest: 1, TimestampMode: TimestampModeOpen,
		RateLimit: RateLimitPolicy{RequestsPerSecond: 100, Burst: 10, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: time.Second},
	}
	require.NoError(t, registry.Register(&stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "binance", SourceID: "swap_http", DisplayName: "Binance", Hosts: []string{"fapi.binance.com"}}},
		spec:         spec, err: fmt.Errorf("%w: hung fapi", ErrTimeout),
	}))
	router, err := NewRouter(registry, 2, nil, nil)
	require.NoError(t, err)
	session := router.NewSession()
	req := KlineRequest{MarketID: "crypto", InstrumentType: InstrumentSwap, SubjectID: "BTC-USDT", ProviderSymbol: "BTCUSDT", SourceID: "swap_http", Frequency: "1m", Limit: 1, RequestID: "swap-1"}
	_, firstErr := session.FetchKlines(context.Background(), req, []string{"binance"})
	require.ErrorIs(t, firstErr, ErrTimeout)
	_, secondErr := session.FetchKlines(context.Background(), req, []string{"binance"})
	require.ErrorIs(t, secondErr, ErrTimeout)
	_, thirdErr := session.FetchKlines(context.Background(), req, []string{"binance"})
	require.ErrorIs(t, thirdErr, ErrTimeout)
	require.NotErrorIs(t, thirdErr, ErrProviderNotFound)
}

func TestRouterSkipsProviderThatDoesNotAdvertiseExchange(t *testing.T) {
	registry := NewRegistry()
	clock := newFakeClock(time.Date(2026, 8, 29, 12, 30, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}
	spec := KlineSpec{Markets: []string{"stockcn"}, Frequencies: []string{"1m"}, CompleteOHLCV: true, HasAmount: true, MaxBarsPerRequest: 1, TimestampMode: TimestampModeOpen, RateLimit: RateLimitPolicy{RequestsPerSecond: 100, Burst: 1, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: time.Second}}
	shanghai := &stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "shanghai", DisplayName: "Shanghai", Hosts: []string{"shanghai.test"}}},
		spec:         spec,
		err:          ErrProtocol,
	}
	shanghai.spec.Exchanges = []string{"XSHG"}
	beijing := &stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "beijing", DisplayName: "Beijing", Hosts: []string{"beijing.test"}}},
		spec:         spec,
		rows:         []NormalizedKline{{SubjectID: "920000.XBSE", Frequency: "1m", BarStart: clock.Now().Add(-time.Minute), BarEnd: clock.Now()}},
	}
	beijing.spec.Exchanges = []string{"XBSE"}
	require.NoError(t, registry.Register(shanghai))
	require.NoError(t, registry.Register(beijing))
	router, err := NewRouter(registry, 2, clock, sleeper.Sleep)
	require.NoError(t, err)

	rows, err := router.FetchKlines(context.Background(), KlineRequest{
		MarketID: "stockcn", ExchangeID: "XBSE", SubjectID: "920000.XBSE", ProviderSymbol: "bj920000", Frequency: "1m", Limit: 1, RequestID: "req-xbse",
	}, []string{"shanghai", "beijing"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, 0, shanghai.Calls(), "unsupported exchange must not consume a provider request")
	assert.Equal(t, 1, beijing.Calls())
}

func TestRouterResolvesFallbackProviderByItsOwnSource(t *testing.T) {
	registry := NewRegistry()
	spec := KlineSpec{
		Markets: []string{"stockcn"}, Exchanges: []string{"XSHG"}, Frequencies: []string{"1m"},
		CompleteOHLCV: true, HasAmount: true, MaxBarsPerRequest: 1, TimestampMode: TimestampModeOpen,
		RateLimit: RateLimitPolicy{RequestsPerSecond: 100, Burst: 2, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: time.Second},
	}
	require.NoError(t, registry.Register(&stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "sina", SourceID: "stockcn_minute_http", DisplayName: "Sina", Hosts: []string{"sina.test"}}},
		spec:         spec, err: ErrProtocol,
	}))
	require.NoError(t, registry.Register(&stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "tdx", SourceID: "normal_7709", DisplayName: "TDX", Hosts: []string{"tdx.test"}}},
		spec:         spec, rows: []NormalizedKline{{SubjectID: "600000.XSHG"}},
	}))
	router, err := NewRouter(registry, 3, nil, nil)
	require.NoError(t, err)
	rows, err := router.FetchKlines(context.Background(), KlineRequest{
		MarketID: "stockcn", ExchangeID: "XSHG", SubjectID: "600000.XSHG", ProviderSymbol: "sh600000",
		SourceID: "stockcn_minute_http", Frequency: "1m", Limit: 1, RequestID: "source-fallback",
	}, []string{"sina", "tdx"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
}

type stubKlineProvider struct {
	testProvider
	spec      KlineSpec
	rows      []NormalizedKline
	err       error
	fetch     func(context.Context, KlineRequest) ([]NormalizedKline, error)
	mu        sync.Mutex
	callCount int
}

func (p *stubKlineProvider) KlineSpec() KlineSpec { return p.spec }

func (p *stubKlineProvider) FetchKlines(ctx context.Context, req KlineRequest) ([]NormalizedKline, error) {
	p.mu.Lock()
	p.callCount++
	p.mu.Unlock()
	if p.fetch != nil {
		return p.fetch(ctx, req)
	}
	return append([]NormalizedKline(nil), p.rows...), p.err
}

func (p *stubKlineProvider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.callCount
}

func TestRouterEnforcesKlineRequestTimeoutPolicy(t *testing.T) {
	registry := NewRegistry()
	provider := &stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "alpha", DisplayName: "Alpha", Hosts: []string{"alpha.test"}}},
		spec: KlineSpec{
			Markets: []string{"stockcn"}, Exchanges: []string{"XSHG"}, Frequencies: []string{"1m"},
			CompleteOHLCV: true, HasAmount: true, MaxBarsPerRequest: 1, TimestampMode: TimestampModeOpen,
			RateLimit: RateLimitPolicy{RequestsPerSecond: 100, Burst: 1, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: 20 * time.Millisecond},
		},
		fetch: func(ctx context.Context, _ KlineRequest) ([]NormalizedKline, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	require.NoError(t, registry.Register(provider))
	router, err := NewRouter(registry, 2, nil, nil)
	require.NoError(t, err)

	_, err = router.FetchKlines(context.Background(), KlineRequest{
		MarketID: "stockcn", ExchangeID: "XSHG", SubjectID: "600000.XSHG", ProviderSymbol: "sh600000",
		Frequency: "1m", Limit: 1, RequestID: "request-timeout",
	}, []string{"alpha"})
	require.ErrorIs(t, err, ErrTimeout)
}

func TestRouterStopsAfterTwoProvidersAndReturnsTheSuccessfulRowsOnly(t *testing.T) {
	registry := NewRegistry()
	clock := newFakeClock(time.Date(2026, 8, 29, 13, 0, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}

	first := &stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "alpha", DisplayName: "Alpha", Hosts: []string{"alpha.test"}}},
		spec: KlineSpec{
			Markets:           []string{"stockcn"},
			Exchanges:         []string{"XSHG"},
			Frequencies:       []string{"1m"},
			CompleteOHLCV:     true,
			HasAmount:         true,
			MaxBarsPerRequest: 1,
			TimestampMode:     TimestampModeOpen,
			RateLimit: RateLimitPolicy{
				RequestsPerSecond: 100,
				Burst:             1,
				MaxConcurrent:     1,
				Cooldown:          time.Second,
				RequestTimeout:    time.Second,
			},
		},
		err: ErrTimeout,
	}
	secondRows := []NormalizedKline{{SubjectID: "600000.XSHG"}, {SubjectID: "600001.XSHG"}}
	second := &stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "beta", DisplayName: "Beta", Hosts: []string{"beta.test"}}},
		spec:         first.spec,
		rows:         secondRows,
	}
	third := &stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "gamma", DisplayName: "Gamma", Hosts: []string{"gamma.test"}}},
		spec:         first.spec,
		rows:         []NormalizedKline{{SubjectID: "600002.XSHG"}},
	}

	require.NoError(t, registry.Register(first))
	require.NoError(t, registry.Register(second))
	require.NoError(t, registry.Register(third))

	router, err := NewRouter(registry, 2, clock, sleeper.Sleep)
	require.NoError(t, err)

	rows, err := router.FetchKlines(context.Background(), KlineRequest{
		SubjectID:      "600000.XSHG",
		ProviderSymbol: "sh600000",
		Frequency:      "1m",
		Limit:          1,
		RequestID:      "req-1",
	}, []string{"alpha", "beta", "gamma"})
	require.NoError(t, err)
	require.Equal(t, secondRows, rows)
	assert.Equal(t, 1, first.Calls())
	assert.Equal(t, 1, second.Calls())
	assert.Equal(t, 0, third.Calls())
}

func TestRouterStopsImmediatelyWhenFallbackIsNotAllowed(t *testing.T) {
	registry := NewRegistry()
	clock := newFakeClock(time.Date(2026, 8, 29, 14, 0, 0, 0, time.UTC))
	sleeper := &fakeSleeper{clock: clock}

	first := &stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "alpha", DisplayName: "Alpha", Hosts: []string{"alpha.test"}}},
		spec: KlineSpec{
			Markets:           []string{"stockcn"},
			Exchanges:         []string{"XSHG"},
			Frequencies:       []string{"1m"},
			CompleteOHLCV:     true,
			HasAmount:         true,
			MaxBarsPerRequest: 1,
			TimestampMode:     TimestampModeOpen,
			RateLimit: RateLimitPolicy{
				RequestsPerSecond: 100,
				Burst:             1,
				MaxConcurrent:     1,
				Cooldown:          time.Second,
				RequestTimeout:    time.Second,
			},
		},
		err: ErrInvalidRequest,
	}
	second := &stubKlineProvider{
		testProvider: testProvider{descriptor: ProviderDescriptor{ID: "beta", DisplayName: "Beta", Hosts: []string{"beta.test"}}},
		spec:         first.spec,
		rows:         []NormalizedKline{{SubjectID: "600001.XSHG"}},
	}

	require.NoError(t, registry.Register(first))
	require.NoError(t, registry.Register(second))

	router, err := NewRouter(registry, 2, clock, sleeper.Sleep)
	require.NoError(t, err)

	rows, err := router.FetchKlines(context.Background(), KlineRequest{
		SubjectID:      "600000.XSHG",
		ProviderSymbol: "sh600000",
		Frequency:      "1m",
		Limit:          1,
		RequestID:      "req-2",
	}, []string{"alpha", "beta"})
	require.ErrorIs(t, err, ErrInvalidRequest)
	require.Nil(t, rows)
	assert.Equal(t, 1, first.Calls())
	assert.Equal(t, 0, second.Calls())
}

func (r *Router) FetchKlines(ctx context.Context, req KlineRequest, candidateChain []string) ([]NormalizedKline, error) {
	return r.NewSession().FetchKlines(ctx, req, candidateChain)
}

// admitBreakerWithin 取一个在途名额：名额用满时 Admit 会一直等，所以等不到就按“取消的那次没把名额还回来”报错。
func admitBreakerWithin(t *testing.T, session *InvocationBreakerSession, providerID string) bool {
	t.Helper()
	got := make(chan bool, 1)
	go func() { got <- session.Admit(context.Background(), providerID) }()
	select {
	case admitted := <-got:
		return admitted
	case <-time.After(5 * time.Second):
		t.Fatalf("等 %s 的在途名额超时：取消的那次没把名额还回来", providerID)
		return false
	}
}

// TestInvocationBreakerCallerCancelIsNotAFailure 锁住方向一：调用方自己取消的那次不记成这家的失败。
// 共用的熔断在一个批次里被几百只标的共用，某只标的的 K 线没取到就撤销自己的上下文时，
// 在途的附加字段请求会跟着返回超时错误；把这些算成来源故障会把熔断推向断开，后面的标的全都白白留空。
func TestInvocationBreakerCallerCancelIsNotAFailure(t *testing.T) {
	session := NewInvocationBreaker(2).NewSession()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	// 取数侧看到的是 FetchBody 归过类的错误（调用方取消也归 ErrTimeout），不是裸的 context.Canceled。
	canceledFetch := fmt.Errorf("%w: 调用方取消", ErrTimeout)

	for attempt := 0; attempt < 2; attempt++ {
		require.True(t, admitBreakerWithin(t, session, "alpha"))
		session.Observe(canceled, "alpha", canceledFetch)
	}
	require.NoError(t, session.LastError("alpha"), "调用方取消不该记成这家的错误")
	require.True(t, session.Admit(context.Background(), "alpha"), "两次都是调用方取消，这家不该被判成连续失败")
}

// TestInvocationBreakerCallerCancelKeepsStreak 锁住方向二：取消的那次也不能把已经攒下的连续失败清零，
// 否则真失败与取消交替出现时熔断永远到不了阈值，每只标的都要先等满一次超时。
func TestInvocationBreakerCallerCancelKeepsStreak(t *testing.T) {
	session := NewInvocationBreaker(2).NewSession()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	require.True(t, admitBreakerWithin(t, session, "alpha"))
	session.Observe(context.Background(), "alpha", ErrTimeout) // 真失败第 1 次

	// 在等名额时被调用方取消：这次既没发出请求，也说明不了这家好不好。
	require.True(t, admitBreakerWithin(t, session, "alpha"))
	session.Observe(canceled, "alpha", context.Canceled)
	require.ErrorIs(t, session.LastError("alpha"), ErrTimeout, "取消那次不该顶掉上一次真失败的错误")

	require.True(t, admitBreakerWithin(t, session, "alpha"))
	session.Observe(context.Background(), "alpha", ErrTimeout) // 真失败第 2 次，到阈值
	require.False(t, session.Admit(context.Background(), "alpha"), "两次真失败之后这家这一批不该再请求")
}

// TestInvocationBreakerObserveFailureCountsAnyError 锁住附加字段来源的判定：地址固定的接口回 403、404
// 也算这家不可用（K 线的 Observe 不这么判，4xx 是这次请求本身的问题，不换下一家）。
func TestInvocationBreakerObserveFailureCountsAnyError(t *testing.T) {
	notFound := HTTPStatusError(404)

	kline := NewInvocationBreaker(2).NewSession()
	require.True(t, kline.Admit(context.Background(), "alpha"))
	kline.Observe(context.Background(), "alpha", notFound)
	require.True(t, kline.Admit(context.Background(), "alpha"))
	kline.Observe(context.Background(), "alpha", notFound)
	require.True(t, kline.Admit(context.Background(), "alpha"), "K 线口径下 4xx 不计连续失败")

	fields := NewInvocationBreaker(2).NewSession()
	require.True(t, fields.Admit(context.Background(), "alpha"))
	fields.ObserveFailure(context.Background(), "alpha", notFound)
	require.True(t, fields.Admit(context.Background(), "alpha"))
	fields.ObserveFailure(context.Background(), "alpha", notFound)
	require.False(t, fields.Admit(context.Background(), "alpha"), "附加字段口径下 4xx 两次就该停下")

	// 调用方取消在这条口径上同样不算账。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	another := NewInvocationBreaker(2).NewSession()
	require.True(t, admitBreakerWithin(t, another, "alpha"))
	another.ObserveFailure(canceled, "alpha", context.Canceled)
	require.NoError(t, another.LastError("alpha"))
	require.True(t, admitBreakerWithin(t, another, "alpha"))
}

// TestInvocationBreakerCountsDeadlineAsFailure 锁住“只认撤销、不认到期”：单次请求超时与取数窗口用完
// 是这家真的太慢，仍然要计连续失败。K 线的每次尝试本来就带自己的超时上下文（见 fetchKlinesFromChain），
// 把到期也当成“调用方停了”会让慢到不可用的来源永远不跳闸，整批标的都要各等一次超时。
func TestInvocationBreakerCountsDeadlineAsFailure(t *testing.T) {
	session := NewInvocationBreaker(2).NewSession()
	expired, cancel := context.WithTimeout(context.Background(), -time.Second)
	defer cancel()
	require.ErrorIs(t, expired.Err(), context.DeadlineExceeded)

	for range 2 {
		require.True(t, admitBreakerWithin(t, session, "alpha"))
		session.Observe(expired, "alpha", fmt.Errorf("%w: 等上游响应超时", ErrTimeout))
	}
	require.False(t, session.Admit(context.Background(), "alpha"), "两次超时之后这家这一批不该再请求")
	require.ErrorIs(t, session.LastError("alpha"), ErrTimeout)
}
