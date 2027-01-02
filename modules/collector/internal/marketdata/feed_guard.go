package marketdata

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Clock interface {
	Now() time.Time
}

type SleepFunc func(time.Duration)

type realClock struct{}

func (realClock) Now() time.Time {
	return time.Now()
}

type FeedGuard struct {
	policy              RateLimitPolicy
	clock               Clock
	sleep               SleepFunc
	selfManagedCooldown bool

	sem chan struct{}

	// adaptive 不为空时，每秒请求数取它的当前值而不是策略里的固定值（补采路径，见 AdaptiveRate）。
	adaptive *AdaptiveRate

	mu            sync.Mutex
	initialized   bool
	tokens        float64
	lastRefill    time.Time
	cooldownUntil time.Time
}

func NewFeedGuard(policy RateLimitPolicy, clock Clock, sleep SleepFunc) (*FeedGuard, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if clock == nil {
		clock = realClock{}
	}
	return &FeedGuard{
		policy: policy,
		clock:  clock,
		sleep:  sleep,
		sem:    make(chan struct{}, policy.MaxConcurrent),
	}, nil
}

func (g *FeedGuard) Do(ctx context.Context, fn func(context.Context) error) error {
	// 数据源自带独立限流与按主机冷却器（如 local 模式下的东财 K 线源）时，并发槽与令牌桶由内层在完成内存冷却快拒检查之后执行，
	// 外层不再重复排队睡眠，避免冷却期内大批请求在进入内层快拒前先在 FeedGuard.wait 中干等令牌。
	if !g.selfManagedCooldown {
		select {
		case g.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		defer func() {
			<-g.sem
		}()
		if err := g.wait(ctx); err != nil {
			return err
		}
	} else if err := ctx.Err(); err != nil {
		return err
	}

	baseCtx := ctx
	var (
		requestCtx = baseCtx
		cancel     context.CancelFunc
	)
	if g.selfManagedCooldown {
		// 自管限流与冷却的数据源会在内层 Acquire 排队完成后才按单次网络超时派生子 ctx，
		// 避免几十路并发在本地排队等待 4 个并发槽时，把排队耗时算进 3 秒单次请求超时导致成片误超时与误冷却。
		if g.adaptive != nil {
			baseCtx = WithAdaptiveRateCap(baseCtx, g.adaptive.Rate())
		}
		if g.policy.RequestTimeout > 0 {
			baseCtx = WithSelfManagedRequestTimeout(baseCtx, g.policy.RequestTimeout)
		}
		requestCtx = baseCtx
	} else {
		requestCtx, cancel = context.WithTimeout(baseCtx, g.policy.RequestTimeout)
		defer cancel()
	}
	err := fn(requestCtx)
	if !g.selfManagedCooldown && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = fmt.Errorf("%w: request timeout after %s", ErrTimeout, g.policy.RequestTimeout)
	}
	if errors.Is(err, ErrRateLimited) && !g.selfManagedCooldown {
		g.setCooldown()
	}
	// 未实际发出网络请求的内存冷却快拒（ErrCoolingDown）与本地排队预算不足快拒（ErrLocalWaitBudget）
	// 均不反馈给 AdaptiveRate，防止未发包的本地拒绝把进程级自适应速率误砸穿。
	if g.adaptive != nil && !errors.Is(err, ErrCoolingDown) && !errors.Is(err, ErrLocalWaitBudget) {
		g.adaptive.Observe(err)
	}
	return err
}

// rate 返回当前每秒请求数：自适应时取实时值，否则是策略里的固定值。
func (g *FeedGuard) rate() float64 {
	if g.adaptive != nil {
		return g.adaptive.Rate()
	}
	return g.policy.RequestsPerSecond
}

func (g *FeedGuard) wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := g.clock.Now()
		rate := g.rate()

		g.mu.Lock()
		wait := time.Duration(0)
		switch {
		case !g.cooldownUntil.IsZero() && now.Before(g.cooldownUntil):
			wait = g.cooldownUntil.Sub(now)
		default:
			if !g.initialized {
				g.initialized = true
				g.tokens = float64(g.policy.Burst)
				g.lastRefill = now
			} else {
				elapsed := now.Sub(g.lastRefill)
				if elapsed > 0 {
					g.tokens = math.Min(float64(g.policy.Burst), g.tokens+elapsed.Seconds()*rate)
					g.lastRefill = now
				}
			}
			if g.tokens >= 1 {
				if err := ctx.Err(); err != nil {
					g.mu.Unlock()
					return err
				}
				g.tokens--
				g.mu.Unlock()
				return nil
			}
			wait = tokenWaitDuration(g.tokens, rate)
		}
		g.mu.Unlock()

		if wait <= 0 {
			wait = time.Nanosecond
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := g.waitDuration(ctx, wait); err != nil {
			return err
		}
	}
}

func (g *FeedGuard) waitDuration(ctx context.Context, wait time.Duration) error {
	if g.sleep != nil {
		g.sleep(wait)
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *FeedGuard) setCooldown() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock.Now()
	next := now.Add(g.policy.Cooldown)
	if next.After(g.cooldownUntil) {
		g.cooldownUntil = next
	}
}

func tokenWaitDuration(tokens float64, rate float64) time.Duration {
	if tokens >= 1 {
		return 0
	}
	if rate <= 0 {
		return time.Second
	}
	need := 1 - tokens
	seconds := need / rate
	return time.Duration(math.Ceil(seconds * float64(time.Second)))
}

type InvocationBreaker struct {
	threshold int
}

func NewInvocationBreaker(threshold int) *InvocationBreaker {
	if threshold <= 0 {
		threshold = 1
	}
	return &InvocationBreaker{threshold: threshold}
}

func (b *InvocationBreaker) NewSession() *InvocationBreakerSession {
	return &InvocationBreakerSession{
		threshold:  b.threshold,
		streaks:    make(map[string]int),
		inFlight:   make(map[string]int),
		lastErrors: make(map[string]error),
		notify:     make(chan struct{}),
	}
}

type InvocationBreakerSession struct {
	mu         sync.Mutex
	threshold  int
	streaks    map[string]int
	inFlight   map[string]int
	lastErrors map[string]error
	notify     chan struct{}
}

func (s *InvocationBreakerSession) LastError(providerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErrors[providerID]
}

func (s *InvocationBreakerSession) Admit(ctx context.Context, providerID string) bool {
	for {
		s.mu.Lock()
		if s.streaks[providerID] >= s.threshold {
			s.mu.Unlock()
			return false
		}
		if s.streaks[providerID]+s.inFlight[providerID] < s.threshold {
			s.inFlight[providerID]++
			s.mu.Unlock()
			return true
		}
		notify := s.notify
		s.mu.Unlock()
		select {
		case <-notify:
		case <-ctx.Done():
			return false
		}
	}
}

// Observe 记一次取数结果，失败按 K 线的口径判定（见 isBreakerFailure）。
// ctx 要传调用方自己的上下文，不能传 FeedGuard 给单次请求派生的那个：被调用方撤销的那次不算这家的账（见 record）。
func (s *InvocationBreakerSession) Observe(ctx context.Context, providerID string, err error) {
	s.record(ctx, providerID, err, isBreakerFailure(err))
}

// ObserveFailure 记一次取数结果，任何错误都算这家失败：附加字段来源的接口地址是固定的（标的代码在参数里），
// 4xx 说明接口本身不可用或者出口被拒，和 5xx 一样该停下换备源，判定与 K 线不同（见 sources/stockcn 的 FieldHTTP）。
func (s *InvocationBreakerSession) ObserveFailure(ctx context.Context, providerID string, err error) {
	s.record(ctx, providerID, err, err != nil)
}

func (s *InvocationBreakerSession) record(ctx context.Context, providerID string, err error, failure bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		close(s.notify)
		s.notify = make(chan struct{})
	}()
	if s.inFlight[providerID] > 0 {
		s.inFlight[providerID]--
	}
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		// 调用方自己把上下文撤销了（取数项的 K 线没取到，就撤销了它那份附加字段的上下文），这次的结果说明不了
		// 这家好不好：既不记成它的失败，也不把已经攒下的连续失败清零，只把在途名额还回去。
		// 只认撤销，不认到期：到期是这家真的太慢（单次请求超时、整批的取数窗口用完），那本来就该算它失败。
		return
	}
	if err == nil {
		s.streaks[providerID] = 0
		delete(s.lastErrors, providerID)
		return
	}
	s.lastErrors[providerID] = err
	if failure {
		s.streaks[providerID]++
		return
	}
	s.streaks[providerID] = 0
}

func isBreakerFailure(err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, ErrTimeout):
		return true
	case errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.Is(err, ErrRateLimited):
		return true
	case errors.Is(err, ErrProtocol):
		return true
	case errors.Is(err, ErrHTTPStatus):
		// 5xx 是对方自己出问题，连续失败要换下一家；4xx 是这次请求本身的问题（代码不存在、参数不对），换一家也一样。
		status, ok := HTTPStatus(err)
		return ok && status >= 500 && status <= 599
	default:
		return false
	}
}

type Router struct {
	registry       *Registry
	clock          Clock
	sleep          SleepFunc
	breaker        *InvocationBreaker
	guardsMu       sync.Mutex
	feedGuardsByID map[string]*FeedGuard
}

func NewRouter(registry *Registry, breakerThreshold int, clock Clock, sleep SleepFunc) (*Router, error) {
	if registry == nil {
		return nil, fmt.Errorf("%w: registry is nil", ErrInvalidRequest)
	}
	if clock == nil {
		clock = realClock{}
	}
	return &Router{
		registry:       registry,
		clock:          clock,
		sleep:          sleep,
		breaker:        NewInvocationBreaker(breakerThreshold),
		feedGuardsByID: make(map[string]*FeedGuard),
	}, nil
}

// RouterSession scopes breaker observations to one function invocation while
// reusing the router's per-feed guards across requests in that invocation.
type RouterSession struct {
	router  *Router
	breaker *InvocationBreakerSession
}

// BreakerThreshold 返回路由器的熔断阈值（单次调用内同一数据源的连续失败上限）。
func (r *Router) BreakerThreshold() int { return r.breaker.threshold }

// Provider 返回路由器里登记的数据源。
func (r *Router) Provider(id string) (MarketProvider, error) { return r.registry.Provider(id) }

func (r *Router) NewSession() *RouterSession {
	return &RouterSession{router: r, breaker: r.breaker.NewSession()}
}

func (s *RouterSession) FetchKlines(ctx context.Context, req KlineRequest, candidateChain []string) ([]NormalizedKline, error) {
	if s == nil || s.router == nil || s.breaker == nil {
		return nil, fmt.Errorf("%w: router session is nil", ErrInvalidRequest)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if len(candidateChain) == 0 {
		return nil, fmt.Errorf("%w: candidate chain is empty", ErrInvalidRequest)
	}

	var lastErr error

	for _, providerID := range candidateChain {
		providerID = strings.TrimSpace(providerID)
		if providerID == "" {
			lastErr = fmt.Errorf("%w: empty provider id in candidate chain", ErrInvalidRequest)
			continue
		}
		if !s.breaker.Admit(ctx, providerID) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if last := s.breaker.LastError(providerID); last != nil {
				lastErr = last
			}
			continue
		}

		var (
			fetcher KlineFetcher
			err     error
		)
		if sourceID := strings.TrimSpace(req.SourceID); sourceID != "" {
			fetcher, err = s.router.registry.KlineFetcherBySource(SourceKey{ProviderID: providerID, SourceID: sourceID})
			if err != nil {
				// SourceID identifies the currently assigned primary feed. A
				// fallback provider has its own source identity, so resolve it by
				// provider and pass that identity to the provider implementation.
				fetcher, err = s.router.registry.KlineFetcher(providerID)
			}
		} else {
			fetcher, err = s.router.registry.KlineFetcher(providerID)
		}
		if err != nil {
			s.breaker.Observe(ctx, providerID, err)
			if sourceID := strings.TrimSpace(req.SourceID); sourceID != "" {
				return nil, fmt.Errorf("%w: provider=%s source=%s", err, providerID, sourceID)
			}
			return nil, fmt.Errorf("%w: provider=%s", err, providerID)
		}
		spec := fetcher.KlineSpec()
		providerReq := req
		providerReq.SourceID = fetcher.Descriptor().SourceID
		if !spec.SupportsRequest(providerReq) {
			// A provider may cover only part of a market, such as Tencent's
			// SH/SZ endpoint. This is a routing decision, not a provider fault,
			// and must not consume an invocation breaker or an HTTP attempt.
			s.breaker.Observe(ctx, providerID, nil)
			lastErr = fmt.Errorf("%w: provider %s does not support market=%s exchange=%s frequency=%s", ErrProviderNotFound, providerID, req.MarketID, req.ExchangeID, req.Frequency)
			continue
		}
		if err := spec.HistoryFor(req.Frequency).ValidateRange(req.Now, providerReq.StartTime, providerReq.EndTime); err != nil {
			s.breaker.Observe(ctx, providerID, err)
			lastErr = err
			continue
		}
		guard, err := s.router.feedGuardWithOptions(providerID, spec.RateLimit, req.Adaptive, spec.SelfManagedCooldown)
		if err != nil {
			s.breaker.Observe(ctx, providerID, err)
			return nil, err
		}

		var rows []NormalizedKline
		err = guard.Do(ctx, func(requestCtx context.Context) error {
			var fetchErr error
			rows, fetchErr = fetcher.FetchKlines(requestCtx, providerReq)
			return fetchErr
		})
		s.breaker.Observe(ctx, providerID, err)

		if err == nil {
			return rows, nil
		}
		if !CanFallback(ctx, err) {
			return nil, err
		}
		lastErr = err
	}

	if lastErr == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lastErr = ErrProviderNotFound
	}
	return nil, lastErr
}

// KlineSpec returns the immutable capability declaration for one provider in
// this session. Callers use it to validate response coverage after fetching.
func (s *RouterSession) KlineSpec(providerID string) (KlineSpec, error) {
	if s == nil || s.router == nil || s.router.registry == nil {
		return KlineSpec{}, fmt.Errorf("%w: router session is nil", ErrInvalidRequest)
	}
	fetcher, err := s.router.registry.KlineFetcher(strings.TrimSpace(providerID))
	if err != nil {
		return KlineSpec{}, err
	}
	return fetcher.KlineSpec(), nil
}

func (r *Router) feedGuard(providerID string, policy RateLimitPolicy, adaptive bool) (*FeedGuard, error) {
	return r.feedGuardWithOptions(providerID, policy, adaptive, false)
}

func (r *Router) feedGuardWithOptions(providerID string, policy RateLimitPolicy, adaptive, selfManagedCooldown bool) (*FeedGuard, error) {
	r.guardsMu.Lock()
	defer r.guardsMu.Unlock()

	guardKey := providerID + "\x00" + strconv.FormatBool(adaptive) + "\x00" + strconv.FormatBool(selfManagedCooldown)
	guard, ok := r.feedGuardsByID[guardKey]
	if ok {
		return guard, nil
	}
	created, err := NewFeedGuard(policy, r.clock, r.sleep)
	if err != nil {
		return nil, err
	}
	created.selfManagedCooldown = selfManagedCooldown
	if adaptive {
		created.adaptive = sharedAdaptiveRate(providerID, policy.RequestsPerSecond, r.clock)
	}
	r.feedGuardsByID[guardKey] = created
	return created, nil
}
