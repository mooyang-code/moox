package eastmoneykline

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"trpc.group/trpc-go/trpc-go/log"
)

// ErrCoolingDown 表示东方财富 K 线目标主机正处于冷却期：请求未发出，应立即沿多源路由切换备源。
var ErrCoolingDown = errors.New("eastmoneykline: 东方财富 K 线主机冷却中")

// CoolingDownError 携带处于冷却中的目标主机与剩余冷却时长；Probing 为真表示冷却刚到期、已有单路探测请求在途；
// BudgetInsufficient 为真表示主机待探测但当前调用剩余 ctx 预算不足一次正常探测 RTT。
// Unwrap 同时暴露 ErrCoolingDown、marketdata.ErrCoolingDown 与 marketdata.ErrRateLimited，使 marketfetch / RouterSession
// 识别为可快速切备源、不空转重试、不污染 AdaptiveRate 且计入批次熔断切换的冷却快拒错误。
type CoolingDownError struct {
	Host               string
	Remaining          time.Duration
	Probing            bool
	BudgetInsufficient bool
}

func (e *CoolingDownError) Error() string {
	switch {
	case e.Probing:
		return fmt.Sprintf("%v：%s 探测请求正在进行，快速切换备源", ErrCoolingDown, e.Host)
	case e.BudgetInsufficient:
		return fmt.Sprintf("%v：%s 待探测但请求剩余预算不足 %s，快速切换备源", ErrCoolingDown, e.Host, minProbeBudget)
	default:
		return fmt.Sprintf("%v：%s 剩余冷却 %s，快速切换备源", ErrCoolingDown, e.Host, e.Remaining.Round(time.Millisecond))
	}
}

func (e *CoolingDownError) Unwrap() []error {
	return []error{ErrCoolingDown, marketdata.ErrCoolingDown, marketdata.ErrRateLimited}
}

// localWaitBudgetError 表示本地限流等待将超过调用方剩余截止时间（未发出任何网络请求）：
// 同时暴露 marketdata.ErrLocalWaitBudget（不触发 AdaptiveRate 误降速）与 marketdata.ErrRateLimited（触发多源路由快速回落备源）。
type localWaitBudgetError struct {
	wait time.Duration
}

func (e *localWaitBudgetError) Error() string {
	return fmt.Sprintf("%v: 东方财富 K 线限流等待 %s 超过请求剩余预算", marketdata.ErrRateLimited, e.wait.Round(time.Millisecond))
}

func (e *localWaitBudgetError) Unwrap() []error {
	return []error{marketdata.ErrLocalWaitBudget, marketdata.ErrRateLimited}
}

type adaptiveReservation struct {
	used     bool
	slotAt   time.Time
	interval time.Duration
}

// LimiterConfig 是东方财富 K 线源独立限流与按主机隔离冷却的参数。
type LimiterConfig struct {
	RequestsPerSecond float64
	Burst             int
	MaxConcurrent     int
	// CooldownFailures 是同一目标主机连续多少次传输层失败（断连、EOF、重置、拨号失败、单次请求超时）后进入冷却；
	// 收到一次 HTTP 429 或 403 则立即进入冷却。
	CooldownFailures int
	// CooldownInitial 是首次冷却时长，连续触发指数翻倍，上限 CooldownMax；探测成功后清零。
	CooldownInitial time.Duration
	CooldownMax     time.Duration
}

const (
	maxLimiterRPS              = marketdata.MaxLocalRateLimitRPS
	maxLimiterBurst            = marketdata.MaxLocalRateLimitBurst
	maxLimiterConcurrent       = marketdata.MaxLocalRateLimitConcurrent
	maxLimiterCooldownFailures = marketdata.MaxLocalRateLimitCooldownFailures
	maxLimiterCooldownCeiling  = marketdata.MaxLocalRateLimitCooldownCeiling
	// minProbeBudget 是抢占冷却后单路探测名额（及判定服务端真实超时）所需的最短剩余上下文预算：
	// 批次尾声剩余不足 200ms 时不抢占探测名额，也不因调用方截止到期把刚恢复的主机误推入翻倍冷却。
	minProbeBudget = 200 * time.Millisecond
)

// DefaultLocalLimiterConfig 返回单机常驻 local 模式（collector-stream）的默认独立限流与冷却参数：
// 12 RPS、突发 8、并发 4（复用 4 条长连接避免东财对高并发新建连接成片断开，与 stockquote 标的同步 2 RPS / 1 并发完全隔离）；
// 单主机连续 6 次传输层失败或一次 429/403 进入冷却，首次 30 秒，翻倍上限 10 分钟。
func DefaultLocalLimiterConfig() LimiterConfig {
	return LimiterConfig{
		RequestsPerSecond: 12,
		Burst:             8,
		MaxConcurrent:     4,
		CooldownFailures:  6,
		CooldownInitial:   30 * time.Second,
		CooldownMax:       10 * time.Minute,
	}
}

// LimiterConfigFromPolicy 将数据源配置的 LocalRateLimitPolicy 转为 LimiterConfig，未指定（零值）字段用 DefaultLocalLimiterConfig 补齐；
// 显式传入的负值、NaN/Inf 或超界值原样保留，交由 Validate 报错拒绝，绝不静默掩盖非法配置。
func LimiterConfigFromPolicy(policy *marketdata.LocalRateLimitPolicy) LimiterConfig {
	defaults := DefaultLocalLimiterConfig()
	if policy == nil {
		return defaults
	}
	cfg := LimiterConfig{
		RequestsPerSecond: policy.RequestsPerSecond,
		Burst:             policy.Burst,
		MaxConcurrent:     policy.MaxConcurrent,
		CooldownFailures:  policy.CooldownFailures,
		CooldownInitial:   policy.CooldownInitial,
		CooldownMax:       policy.CooldownMax,
	}
	if cfg.RequestsPerSecond == 0 && !math.IsNaN(cfg.RequestsPerSecond) {
		cfg.RequestsPerSecond = defaults.RequestsPerSecond
	}
	if cfg.Burst == 0 {
		cfg.Burst = defaults.Burst
	}
	if cfg.MaxConcurrent == 0 {
		cfg.MaxConcurrent = defaults.MaxConcurrent
	}
	if cfg.CooldownFailures == 0 {
		cfg.CooldownFailures = defaults.CooldownFailures
	}
	if cfg.CooldownInitial == 0 {
		cfg.CooldownInitial = defaults.CooldownInitial
	}
	if cfg.CooldownMax == 0 {
		if cfg.CooldownInitial > 0 {
			cfg.CooldownMax = max(defaults.CooldownMax, cfg.CooldownInitial)
		} else {
			cfg.CooldownMax = defaults.CooldownMax
		}
	}
	return cfg
}

// Validate 校验限流与冷却参数范围。
func (c LimiterConfig) Validate() error {
	switch {
	case !(c.RequestsPerSecond > 0) || math.IsNaN(c.RequestsPerSecond) || math.IsInf(c.RequestsPerSecond, 0) || c.RequestsPerSecond > maxLimiterRPS:
		return fmt.Errorf("requests_per_second 必须在 (0, %d] 之间", maxLimiterRPS)
	case c.Burst < 1 || c.Burst > maxLimiterBurst:
		return fmt.Errorf("burst 必须在 1～%d 之间", maxLimiterBurst)
	case c.MaxConcurrent < 1 || c.MaxConcurrent > maxLimiterConcurrent:
		return fmt.Errorf("max_concurrent 必须在 1～%d 之间", maxLimiterConcurrent)
	case c.CooldownFailures < 1 || c.CooldownFailures > maxLimiterCooldownFailures:
		return fmt.Errorf("cooldown_failures 必须在 1～%d 之间", maxLimiterCooldownFailures)
	case c.CooldownInitial <= 0 || c.CooldownInitial > maxLimiterCooldownCeiling:
		return fmt.Errorf("cooldown_initial 必须在 (0, %s] 之间", maxLimiterCooldownCeiling)
	case c.CooldownMax < c.CooldownInitial || c.CooldownMax > maxLimiterCooldownCeiling:
		return fmt.Errorf("cooldown_max 必须在 [%s, %s] 之间", c.CooldownInitial, maxLimiterCooldownCeiling)
	default:
		return nil
	}
}

// OutcomeKind 表示单次东财 K 线请求的结果类别。
type OutcomeKind int

const (
	// OutcomeSuccess 表示收到正常 HTTP 响应（非 429、403、5xx）：清零连续传输失败计数，探测请求成功则恢复该主机。
	OutcomeSuccess OutcomeKind = iota
	// OutcomeTransportFailure 表示传输层失败（断连、EOF、连接重置、拨号失败、单次请求超时、读响应体中断）。
	OutcomeTransportFailure
	// OutcomeThrottled 表示 HTTP 429 或 403：该主机立即进入冷却。
	OutcomeThrottled
	// OutcomeNeutral 表示无结论（调用方主动取消 ctx 或上游 5xx）：不累计传输失败也不清零，探测请求释放探测名额。
	OutcomeNeutral
)

// Outcome 是单次东财 K 线请求的反馈结果。
type Outcome struct {
	Kind       OutcomeKind
	Status     int
	RetryAfter time.Duration
}

type hostCooldownState struct {
	failures int
	level    int
	until    time.Time
	cooling  bool
	probing  bool
}

// Limiter 是东方财富 K 线源的独立可配限流器：实例级令牌桶 + 并发上限 + 按目标主机隔离的冷却与单路探测。
// 与 packages/stockquote 供标的同步使用的全局限流器完全独立，互不共享任何状态。
type Limiter struct {
	cfg   LimiterConfig
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	slots chan struct{}

	mu           sync.Mutex
	tokens       float64
	last         time.Time
	adaptiveNext time.Time
	hosts        map[string]*hostCooldownState
}

type localResourcesKey struct {
	cfg LimiterConfig
}

type localResources struct {
	limiter *Limiter
	client  *http.Client
}

// LocalResources 在单机常驻 local 模式（local != nil）下按生效配置从 local 容器获取或创建跨批次共享的独立限流器与连接池；
// local 为 nil（SCF 无状态模式）时返回 nil。
func LocalResources(local *marketdata.LocalState, policy *marketdata.LocalRateLimitPolicy, clientTimeout time.Duration) (*Limiter, *http.Client, error) {
	if local == nil {
		return nil, nil, nil
	}
	cfg := LimiterConfigFromPolicy(policy)
	raw, err := local.GetOrCreate(localResourcesKey{cfg: cfg}, func() (any, error) {
		limiter, err := NewLimiter(cfg)
		if err != nil {
			return nil, err
		}
		if clientTimeout <= 0 {
			clientTimeout = 30 * time.Second
		}
		return &localResources{
			limiter: limiter,
			client:  NewHTTPClient(clientTimeout),
		}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	res := raw.(*localResources)
	return res.limiter, res.client, nil
}

// NewLimiter 按配置创建独立的东财 K 线限流器实例。
func NewLimiter(cfg LimiterConfig) (*Limiter, error) {
	return NewLimiterWithClock(cfg, time.Now, sleepWithContext)
}

// NewLimiterWithClock 允许注入时钟与等待函数，供确定性测试使用。
func NewLimiterWithClock(cfg LimiterConfig, now func() time.Time, sleep func(context.Context, time.Duration) error) (*Limiter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepWithContext
	}
	return &Limiter{
		cfg:    cfg,
		now:    now,
		sleep:  sleep,
		slots:  make(chan struct{}, cfg.MaxConcurrent),
		tokens: float64(cfg.Burst),
		last:   now(),
		hosts:  make(map[string]*hostCooldownState),
	}, nil
}

// Config 返回限流器实例当前生效的配置。
func (l *Limiter) Config() LimiterConfig {
	return l.cfg
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func normalizeLimiterHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "default"
	}
	if h, p, err := net.SplitHostPort(raw); err == nil {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if p == "80" || p == "443" || p == "" {
			return h
		}
		return net.JoinHostPort(h, p)
	}
	return strings.ToLower(strings.TrimSuffix(raw, "."))
}

func hostOfBaseURL(baseURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Host == "" {
		return normalizeLimiterHost(baseURL)
	}
	return normalizeLimiterHost(parsed.Host)
}

// Acquire 在向目标主机发起东财 K 线请求前获取节拍与并发许可：
//   - 目标主机在冷却期内（或已有单路探测在途）时，不占节拍、并发槽与令牌，立即返回 *CoolingDownError（包装 marketdata.ErrRateLimited）；
//   - 若调用方带有更低的自适应调速上限（补采降速），先在并发槽外等待自适应节拍（避免慢节拍占死并发槽，且任何取消/冷却退还均安全回滚未过期预约）；
//   - 随后取得并发槽并原子确认冷却/探测资格，再在槽内取共享令牌（按配置的 RequestsPerSecond 恒定补充，避免上游卡顿后槽外囤积令牌形成大突发）；
//   - 令牌等待醒来后复核冷却状态（命中冷却则退还令牌、释槽并回滚自适应预约），若等待将超出 ctx 截止时间则立即返回包装 ErrLocalWaitBudget 的 ErrRateLimited。
func (l *Limiter) Acquire(ctx context.Context, host string) (func(Outcome), error) {
	host = normalizeLimiterHost(host)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := l.peekCooling(ctx, host); err != nil {
		return nil, err
	}
	res, err := l.waitAdaptive(ctx)
	if err != nil {
		return nil, err
	}
	if err := l.peekCooling(ctx, host); err != nil {
		l.reclaimAdaptive(res)
		return nil, err
	}
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		l.reclaimAdaptive(res)
		return nil, ctx.Err()
	}
	probe, err := l.admit(ctx, host)
	if err != nil {
		<-l.slots
		l.reclaimAdaptive(res)
		return nil, err
	}
	waited, err := l.waitSharedToken(ctx)
	if err != nil {
		l.abandon(host, probe)
		<-l.slots
		l.reclaimAdaptive(res)
		return nil, err
	}
	if waited > 0 && !probe {
		if err := l.peekCooling(ctx, host); err != nil {
			l.refundToken()
			<-l.slots
			l.reclaimAdaptive(res)
			return nil, err
		}
	}
	var once sync.Once
	return func(outcome Outcome) {
		once.Do(func() {
			l.finish(host, probe, outcome)
			<-l.slots
		})
	}, nil
}

func (l *Limiter) peekCooling(ctx context.Context, host string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	state := l.hosts[host]
	if state == nil || !state.cooling {
		return nil
	}
	now := l.now()
	switch {
	case now.Before(state.until):
		return &CoolingDownError{Host: host, Remaining: state.until.Sub(now)}
	case state.probing:
		return &CoolingDownError{Host: host, Probing: true}
	case !hasProbeBudget(ctx):
		return &CoolingDownError{Host: host, BudgetInsufficient: true}
	default:
		return nil
	}
}

func (l *Limiter) admit(ctx context.Context, host string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	state := l.hosts[host]
	if state == nil || !state.cooling {
		return false, nil
	}
	now := l.now()
	switch {
	case now.Before(state.until):
		return false, &CoolingDownError{Host: host, Remaining: state.until.Sub(now)}
	case state.probing:
		return false, &CoolingDownError{Host: host, Probing: true}
	case !hasProbeBudget(ctx):
		return false, &CoolingDownError{Host: host, BudgetInsufficient: true}
	default:
		state.probing = true
		return true, nil
	}
}

// hasProbeBudget 按 Go runtime 墙钟（time.Until）核对 ctx.Deadline 剩余预算，
// 确保即使在单测注入推进后的假时钟（NewLimiterWithClock）时也与 context.WithTimeout 的真实墙钟截止对齐。
func hasProbeBudget(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(deadline) >= minProbeBudget
}

func (l *Limiter) abandon(host string, probe bool) {
	if !probe {
		return
	}
	l.mu.Lock()
	if state := l.hosts[host]; state != nil {
		state.probing = false
	}
	l.mu.Unlock()
}

func (l *Limiter) refundToken() {
	l.mu.Lock()
	l.tokens = math.Min(float64(l.cfg.Burst), l.tokens+1)
	l.mu.Unlock()
}

func (l *Limiter) reclaimAdaptive(res adaptiveReservation) {
	if !res.used {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	slotEnd := res.slotAt.Add(res.interval)
	if !slotEnd.After(now) || !l.adaptiveNext.After(now) {
		return
	}
	reclaim := min(res.interval, slotEnd.Sub(now))
	next := l.adaptiveNext.Add(-reclaim)
	if next.Before(now) {
		next = now
	}
	l.adaptiveNext = next
}

func (l *Limiter) waitAdaptive(ctx context.Context) (adaptiveReservation, error) {
	capRPS, ok := marketdata.AdaptiveRateCapFromContext(ctx)
	if !ok || capRPS <= 0 || capRPS >= l.cfg.RequestsPerSecond {
		return adaptiveReservation{}, nil
	}
	l.mu.Lock()
	now := l.now()
	interval := time.Duration(math.Ceil(float64(time.Second) / capRPS))
	slotAt := now
	if l.adaptiveNext.After(slotAt) {
		slotAt = l.adaptiveNext
	}
	wait := slotAt.Sub(now)
	if wait > 0 {
		if deadline, hasDeadline := ctx.Deadline(); hasDeadline && now.Add(wait).After(deadline) {
			l.mu.Unlock()
			return adaptiveReservation{}, &localWaitBudgetError{wait: wait}
		}
	}
	l.adaptiveNext = slotAt.Add(interval)
	res := adaptiveReservation{used: true, slotAt: slotAt, interval: interval}
	l.mu.Unlock()

	if wait <= 0 {
		return res, nil
	}
	if err := l.sleep(ctx, wait); err != nil {
		l.reclaimAdaptive(res)
		return adaptiveReservation{}, err
	}
	return res, nil
}

func (l *Limiter) waitSharedToken(ctx context.Context) (time.Duration, error) {
	l.mu.Lock()
	now := l.now()
	cfgRPS := l.cfg.RequestsPerSecond
	// 共享令牌桶始终按配置的 RequestsPerSecond 补充，避免单个带更低自适应上限的调用方拉低其他正常调用方的令牌恢复速度。
	if elapsed := now.Sub(l.last); elapsed > 0 {
		l.tokens = math.Min(float64(l.cfg.Burst), l.tokens+elapsed.Seconds()*cfgRPS)
		l.last = now
	}
	l.tokens--
	var wait time.Duration
	if l.tokens < 0 {
		wait = time.Duration(math.Ceil(-l.tokens / cfgRPS * float64(time.Second)))
	}
	if wait > 0 {
		if deadline, ok := ctx.Deadline(); ok && now.Add(wait).After(deadline) {
			l.tokens = math.Min(float64(l.cfg.Burst), l.tokens+1)
			l.mu.Unlock()
			return 0, &localWaitBudgetError{wait: wait}
		}
	}
	l.mu.Unlock()
	if wait <= 0 {
		return 0, nil
	}
	if err := l.sleep(ctx, wait); err != nil {
		l.refundToken()
		return 0, err
	}
	return wait, nil
}

func (l *Limiter) finish(host string, probe bool, outcome Outcome) {
	l.mu.Lock()
	state := l.hosts[host]
	if state == nil {
		state = &hostCooldownState{}
		l.hosts[host] = state
	}
	var startedCooldown time.Duration
	var level int
	var reason string
	var recovered bool
	switch outcome.Kind {
	case OutcomeSuccess:
		if probe {
			*state = hostCooldownState{}
			recovered = true
		} else if !state.cooling {
			state.failures = 0
		}
	case OutcomeTransportFailure:
		switch {
		case probe:
			startedCooldown, level = l.startCooldownLocked(state, 0)
			reason = "探测传输层失败"
		case !state.cooling:
			state.failures++
			if state.failures >= l.cfg.CooldownFailures {
				startedCooldown, level = l.startCooldownLocked(state, 0)
				reason = fmt.Sprintf("连续传输层失败 %d 次", l.cfg.CooldownFailures)
			}
		}
	case OutcomeThrottled:
		if probe || !state.cooling {
			startedCooldown, level = l.startCooldownLocked(state, outcome.RetryAfter)
			if outcome.Status == http.StatusForbidden {
				reason = "HTTP 403"
			} else {
				reason = "HTTP 429"
			}
		}
	case OutcomeNeutral:
		if probe {
			state.probing = false
		}
	default:
		if probe {
			state.probing = false
		}
	}
	l.mu.Unlock()

	if startedCooldown > 0 {
		log.Warnf("eastmoney_kline_host_cooldown host=%s cooldown=%s level=%d reason=%s", host, startedCooldown, level, reason)
	} else if recovered {
		log.Infof("eastmoney_kline_host_recovered host=%s", host)
	}
}

func (l *Limiter) startCooldownLocked(state *hostCooldownState, retryAfter time.Duration) (time.Duration, int) {
	state.level++
	duration := l.cfg.CooldownInitial
	for i := 1; i < state.level && duration < l.cfg.CooldownMax; i++ {
		duration *= 2
	}
	if retryAfter > duration {
		duration = retryAfter
	}
	if duration > l.cfg.CooldownMax {
		duration = l.cfg.CooldownMax
	}
	state.cooling = true
	state.probing = false
	state.failures = 0
	state.until = l.now().Add(duration)
	return duration, state.level
}
