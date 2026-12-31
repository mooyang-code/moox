package marketfetch

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

// fakeFundingClock 是手动推进的时钟：Advance 依次触发到期的定时器。
type fakeFundingClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeFundingTimer
}

type fakeFundingTimer struct {
	at      time.Time
	f       func()
	stopped bool
}

func (c *fakeFundingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeFundingClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &fakeFundingTimer{at: c.now.Add(d), f: f}
	c.timers = append(c.timers, timer)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		stopped := !timer.stopped
		timer.stopped = true
		return stopped
	}
}

func (c *fakeFundingClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, timer := range c.timers {
		if !timer.stopped {
			count++
		}
	}
	return count
}

func (c *fakeFundingClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		sort.SliceStable(c.timers, func(i, j int) bool { return c.timers[i].at.Before(c.timers[j].at) })
		var due *fakeFundingTimer
		for index, timer := range c.timers {
			if !timer.at.After(target) {
				due = timer
				c.timers = append(c.timers[:index], c.timers[index+1:]...)
				break
			}
		}
		if due == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		if due.at.After(c.now) {
			c.now = due.at
		}
		c.mu.Unlock()
		if !due.stopped {
			due.f()
		}
	}
}

// fakeFundingSource 按 [start, end) 返回内存记录，记下每次查询；fail 非空时前几次返回错误。
type fakeFundingSource struct {
	mu       sync.Mutex
	rates    []marketdata.FundingRate
	queries  []fundingQuery
	failures int
}

type fundingQuery struct {
	symbol     string
	start, end time.Time
	realtime   bool
}

func (s *fakeFundingSource) FundingRates(ctx context.Context, symbol string, start, end time.Time) ([]marketdata.FundingRate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, fundingQuery{symbol: symbol, start: start, end: end, realtime: marketdata.IsRealtimeFunding(ctx)})
	if s.failures > 0 {
		s.failures--
		return nil, errors.New("上游暂时不可用")
	}
	var out []marketdata.FundingRate
	for _, rate := range s.rates {
		if (symbol == "" || rate.ProviderSymbol == symbol) && !rate.FundingTime.Before(start) && rate.FundingTime.Before(end) {
			out = append(out, rate)
		}
	}
	return out, nil
}

func (s *fakeFundingSource) queried() []fundingQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fundingQuery(nil), s.queries...)
}

func (s *fakeFundingSource) set(rates ...marketdata.FundingRate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rates = rates
}

var cacheBase = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

func fundingAt(symbol string, at time.Time, rate float64) marketdata.FundingRate {
	return marketdata.FundingRate{ProviderSymbol: symbol, FundingTime: at, Rate: rate}
}

func waitReady(t *testing.T, cache *FundingCache, symbol string, start, end time.Time) float64 {
	t.Helper()
	var value float64
	require.Eventually(t, func() bool {
		var ok bool
		value, ok = cache.Sum(symbol, start, end)
		return ok
	}, time.Second, time.Millisecond)
	return value
}

// 整点后约 2 分钟取上一个整点开始的这一小时；收盘前 5 分钟再取一次覆盖。
func TestFundingCacheFetchesAfterHourAndRefreshesBeforeClose(t *testing.T) {
	clock := &fakeFundingClock{now: cacheBase.Add(30 * time.Minute)}
	source := &fakeFundingSource{}
	cache := NewFundingCache(source, clock)
	cache.Activate(time.Hour)
	// 启动时补取：上一根与本根已过去的小时（00:00 这一小时已过 2 分钟）。
	waitReady(t, cache, "BTCUSDT", cacheBase.Add(-time.Hour), cacheBase.Add(time.Hour))
	require.Len(t, source.queried(), 2)

	source.set(fundingAt("BTCUSDT", cacheBase.Add(time.Hour+time.Millisecond), 0.0001))
	clock.Advance(32 * time.Minute) // 01:02
	require.Equal(t, 0.0001, waitReady(t, cache, "BTCUSDT", cacheBase.Add(time.Hour), cacheBase.Add(2*time.Hour)), "晚 1 毫秒的结算算在这一小时")
	_, ready := cache.Sum("ETHUSDT", cacheBase.Add(time.Hour), cacheBase.Add(2*time.Hour))
	require.True(t, ready, "就绪的小时槽里没有结算的合约按 0")

	// 晚公布的记录在收盘前 5 分钟的覆盖里补上。
	source.set(fundingAt("BTCUSDT", cacheBase.Add(time.Hour+time.Millisecond), 0.0001), fundingAt("ETHUSDT", cacheBase.Add(time.Hour), 0.0003))
	clock.Advance(53 * time.Minute) // 01:55
	require.Eventually(t, func() bool {
		value, _ := cache.Sum("ETHUSDT", cacheBase.Add(time.Hour), cacheBase.Add(2*time.Hour))
		return value == 0.0003
	}, time.Second, time.Millisecond)
	for _, query := range source.queried() {
		require.Empty(t, query.symbol, "缓存只做全市场查询")
		require.True(t, query.realtime, "缓存走实时优先级")
		require.Equal(t, time.Hour, query.end.Sub(query.start))
	}
}

// 默认关闭：没有启用时不做整点取数，只按需补取。
func TestFundingCacheIdleUntilActivated(t *testing.T) {
	clock := &fakeFundingClock{now: cacheBase.Add(30 * time.Minute)}
	source := &fakeFundingSource{}
	_ = NewFundingCache(source, clock)
	clock.Advance(3 * time.Hour)
	require.Empty(t, source.queried())
}

// 取数失败按退避重试，直到就绪。
func TestFundingCacheRetriesFailedSlot(t *testing.T) {
	clock := &fakeFundingClock{now: cacheBase.Add(time.Hour + 10*time.Second)}
	source := &fakeFundingSource{failures: 2, rates: []marketdata.FundingRate{fundingAt("BTCUSDT", cacheBase, 0.0002)}}
	cache := NewFundingCache(source, clock)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cache.Await(ctx, cacheBase, cacheBase.Add(time.Hour)) }()
	require.Eventually(t, func() bool { return clock.pending() == 1 }, time.Second, time.Millisecond)
	require.Len(t, source.queried(), 1)
	clock.Advance(fundingRetryBase)
	require.Eventually(t, func() bool { return clock.pending() == 1 && len(source.queried()) == 2 }, time.Second, time.Millisecond)
	clock.Advance(2 * fundingRetryBase)
	require.NoError(t, <-done)
	value, ok := cache.Sum("BTCUSDT", cacheBase, cacheBase.Add(time.Hour))
	require.True(t, ok)
	require.Equal(t, 0.0002, value)
}

// 1d 取本根覆盖的 24 个小时槽，全部就绪才算就绪；按需补取只取缺的槽。
func TestFundingCacheDailySumsTwentyFourSlots(t *testing.T) {
	day := cacheBase
	clock := &fakeFundingClock{now: day.Add(24*time.Hour + 5*time.Second)}
	source := &fakeFundingSource{rates: []marketdata.FundingRate{
		fundingAt("BTCUSDT", day, 0.0001),
		fundingAt("BTCUSDT", day.Add(8*time.Hour+time.Millisecond), 0.0002),
		fundingAt("BTCUSDT", day.Add(16*time.Hour), -0.0001),
		fundingAt("BTCUSDT", day.Add(24*time.Hour), 0.0009), // 下一根
	}}
	cache := NewFundingCache(source, clock)
	_, ready := cache.Sum("BTCUSDT", day, day.Add(24*time.Hour))
	require.False(t, ready)
	notified := make(chan struct{})
	ready, _ = cache.Prepare(day, day.Add(24*time.Hour), func() { close(notified) })
	require.False(t, ready)
	<-notified
	value, ok := cache.Sum("BTCUSDT", day, day.Add(24*time.Hour))
	require.True(t, ok)
	require.InDelta(t, 0.0002, value, 1e-12)
	require.Len(t, source.queried(), 24)
	ready, _ = cache.Prepare(day, day.Add(24*time.Hour), func() { t.Fatal("已就绪时不回调") })
	require.True(t, ready)
	require.Len(t, source.queried(), 24, "就绪后不再取")
}

// 还没到可取数时刻的小时槽，等到整点后 2 分钟再取。
func TestFundingCacheDefersSlotUntilPublished(t *testing.T) {
	clock := &fakeFundingClock{now: cacheBase.Add(30 * time.Second)}
	source := &fakeFundingSource{rates: []marketdata.FundingRate{fundingAt("BTCUSDT", cacheBase, 0.0001)}}
	cache := NewFundingCache(source, clock)
	notified := make(chan struct{})
	ready, _ := cache.Prepare(cacheBase, cacheBase.Add(time.Hour), func() { close(notified) })
	require.False(t, ready)
	require.Empty(t, source.queried())
	clock.Advance(fundingPublishDelay)
	<-notified
	require.Len(t, source.queried(), 1)
}

// 启用时补取最长一根需要的小时槽；已因 1h 启用、后来又加了 1d（最长一根变长）时，按 1d 补取当天已过去的小时槽，已就绪的不重取。
func TestFundingCacheActivateBackfillsSlotsAndGrowsWithMaxStep(t *testing.T) {
	now := cacheBase.Add(5*time.Hour + 30*time.Minute) // 05:30
	clock := &fakeFundingClock{now: now}
	source := &fakeFundingSource{}
	cache := NewFundingCache(source, clock)
	cache.Activate(time.Hour)
	waitReady(t, cache, "BTCUSDT", cacheBase.Add(4*time.Hour), cacheBase.Add(6*time.Hour))
	require.Len(t, source.queried(), 2, "1h：上一根 04:00 与当前这一根 05:00")

	cache.Activate(time.Hour)
	require.Len(t, source.queried(), 2, "最长一根没变时不重复补取")

	cache.Activate(24 * time.Hour)
	// 前一天 24 个小时槽加上当天 00:00～05:00 共 30 个，其中 04:00、05:00 已就绪。
	waitReady(t, cache, "BTCUSDT", cacheBase.Add(-24*time.Hour), cacheBase.Add(6*time.Hour))
	require.Len(t, source.queried(), 30)
	starts := map[time.Time]int{}
	for _, query := range source.queried() {
		starts[query.start]++
	}
	for start, count := range starts {
		require.Equal(t, 1, count, "小时槽 %s 只取一次", start)
	}
}

// 等待撤销后，取数失败的小时槽不再无限重试（启用整点取数时只重试最近的小时槽）。
func TestFundingCacheCanceledWaitStopsRetry(t *testing.T) {
	clock := &fakeFundingClock{now: cacheBase.Add(time.Hour + 10*time.Second)}
	source := &fakeFundingSource{failures: 100}
	cache := NewFundingCache(source, clock)
	ready, cancel := cache.Prepare(cacheBase, cacheBase.Add(time.Hour), func() {})
	require.False(t, ready)
	require.Eventually(t, func() bool { return clock.pending() == 1 }, time.Second, time.Millisecond)
	cancel()
	clock.Advance(fundingRetryBase)
	require.Eventually(t, func() bool { return len(source.queried()) == 2 }, time.Second, time.Millisecond)
	time.Sleep(10 * time.Millisecond)
	require.Zero(t, clock.pending(), "没人等了就不再安排重试")
}

func waitIdle(t *testing.T, cache *FundingCache, hour time.Time) {
	t.Helper()
	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		slot := cache.slots[hour.Unix()]
		return slot != nil && !slot.fetching
	}, time.Second, time.Millisecond)
}

func (s *fakeFundingSource) countFor(start time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, query := range s.queries {
		if query.start.Equal(start) {
			count++
		}
	}
	return count
}

func (s *fakeFundingSource) setFailures(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = n
}

// 适用频率扩到 5m、15m、30m、1h、1d；1m、1w、1mo 仍不支持；同时包含 funding_rate 与 funding_count。
func TestFundingFieldSpecsFrequencies(t *testing.T) {
	specs := FundingFieldSpecs()
	require.Len(t, specs, 2)
	rateSpec := specs[0]
	require.Equal(t, domain.FieldFundingRate, rateSpec.ID)
	require.Equal(t, marketdata.FieldTypeDouble, rateSpec.Type)
	require.Equal(t, "zero", rateSpec.Fill)
	require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, rateSpec.Frequencies)
	countSpec := specs[1]
	require.Equal(t, domain.FieldFundingCount, countSpec.ID)
	require.Equal(t, marketdata.FieldTypeInt, countSpec.Type)
	require.Equal(t, "zero", countSpec.Fill)
	require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, countSpec.Frequencies)
	for _, spec := range specs {
		for _, freq := range []string{"5m", "15m", "30m", "1h", "1d"} {
			require.True(t, spec.SupportsFrequency(freq), "%s 应支持 %s", spec.ID, freq)
		}
		for _, freq := range []string{"1m", "1w", "1mo"} {
			require.False(t, spec.SupportsFrequency(freq), "%s 不应支持 %s", spec.ID, freq)
		}
	}
}

// fundingHours 只取起点落在 [start, end) 内的整点小时槽：短周期仅整点起的那一根命中，1h/1d 与改前逐值一致。
func TestFundingHoursBoundarySemantics(t *testing.T) {
	h8 := cacheBase.Add(8 * time.Hour)
	require.Equal(t, []time.Time{h8}, fundingHours(h8, h8.Add(5*time.Minute)))
	require.Empty(t, fundingHours(h8.Add(5*time.Minute), h8.Add(10*time.Minute)))
	require.Empty(t, fundingHours(h8.Add(55*time.Minute), h8.Add(time.Hour)))

	require.Equal(t, []time.Time{h8}, fundingHours(h8, h8.Add(15*time.Minute)))
	require.Empty(t, fundingHours(h8.Add(15*time.Minute), h8.Add(30*time.Minute)))
	require.Empty(t, fundingHours(h8.Add(30*time.Minute), h8.Add(45*time.Minute)))
	require.Empty(t, fundingHours(h8.Add(45*time.Minute), h8.Add(time.Hour)))

	require.Equal(t, []time.Time{h8}, fundingHours(h8, h8.Add(30*time.Minute)))
	require.Empty(t, fundingHours(h8.Add(30*time.Minute), h8.Add(time.Hour)))

	require.Equal(t, []time.Time{h8}, fundingHours(h8, h8.Add(time.Hour)))
	dayHours := fundingHours(cacheBase, cacheBase.Add(24*time.Hour))
	require.Len(t, dayHours, 24)
	require.Equal(t, cacheBase, dayHours[0])
	require.Equal(t, cacheBase.Add(23*time.Hour), dayHours[23])

	// 非整点起点跨整点、空区间、非 UTC 时区输入。
	require.Equal(t, []time.Time{h8.Add(time.Hour)}, fundingHours(h8.Add(15*time.Minute), h8.Add(75*time.Minute)))
	require.Empty(t, fundingHours(h8, h8))
	require.Empty(t, fundingHours(h8.Add(time.Hour), h8))
	cst := time.FixedZone("CST", 8*3600)
	require.Equal(t, []time.Time{h8}, fundingHours(h8.In(cst), h8.Add(15*time.Minute).In(cst)))
}

// 15m 的 08:00 有值（含结算晚几毫秒），08:15/08:30/08:45 为 0 且不触发取数；5m、30m、1h、1d 缓存与 SumFundingRates 口径逐值一致。
func TestFundingCacheShortPeriodsAndConsistencyWithSumFundingRates(t *testing.T) {
	day := cacheBase
	h8 := day.Add(8 * time.Hour)
	rates := []marketdata.FundingRate{
		fundingAt("BTCUSDT", day.Add(3*time.Millisecond), 0.0001),
		fundingAt("BTCUSDT", h8.Add(5*time.Millisecond), 0.00025),
		fundingAt("BTCUSDT", day.Add(16*time.Hour), -0.00015),
		fundingAt("BTCUSDT", day.Add(24*time.Hour+time.Millisecond), 0.0009), // 次日，不应计入当日
		fundingAt("ETHUSDT", h8, -0.0004),
	}

	// 15m 非整点槽：即使缓存为空、源不可用，Sum 与 Prepare 仍直接返回 (0, true) 且不发请求。
	emptyClock := &fakeFundingClock{now: h8.Add(50 * time.Minute)}
	failingSource := &fakeFundingSource{failures: 10}
	emptyCache := NewFundingCache(failingSource, emptyClock)
	for _, offset := range []time.Duration{15 * time.Minute, 30 * time.Minute, 45 * time.Minute} {
		barStart := h8.Add(offset)
		barEnd := barStart.Add(15 * time.Minute)
		val, ready := emptyCache.Sum("BTCUSDT", barStart, barEnd)
		require.True(t, ready, "非整点 15m 应直接就绪")
		require.Equal(t, 0.0, val)
		ready, _ = emptyCache.Prepare(barStart, barEnd, func() { t.Fatal("无需等待时不回调") })
		require.True(t, ready)
	}
	require.Empty(t, failingSource.queried(), "不含整点小时的短周期根不应发起任何查询")

	// 全天 5m、15m、30m、1h、1d：实时 FetchFields（走缓存）与补采 FetchFields（走 SumFundingRates）逐根逐值一致。
	clock := &fakeFundingClock{now: day.Add(24*time.Hour + 5*time.Minute)}
	source := &fakeFundingSource{rates: rates}
	cache := NewFundingCache(source, clock)
	for _, tc := range []struct {
		freq string
		step time.Duration
	}{
		{"5m", 5 * time.Minute},
		{"15m", 15 * time.Minute},
		{"30m", 30 * time.Minute},
		{"1h", time.Hour},
		{"1d", 24 * time.Hour},
	} {
		for _, symbol := range []string{"BTCUSDT", "ETHUSDT", "SOLUSDT"} {
			rt, err := cache.FetchFields(context.Background(), marketdata.FieldRequest{
				ProviderSymbol: symbol, Frequency: tc.freq, Start: day, End: day.Add(24 * time.Hour), Realtime: true,
			})
			require.NoError(t, err)
			bf, err := cache.FetchFields(context.Background(), marketdata.FieldRequest{
				ProviderSymbol: symbol, Frequency: tc.freq, Start: day, End: day.Add(24 * time.Hour), Realtime: false,
			})
			require.NoError(t, err)
			require.Len(t, rt, len(bf), "freq=%s symbol=%s 根数一致", tc.freq, symbol)
			for barStart := day; barStart.Before(day.Add(24 * time.Hour)); barStart = barStart.Add(tc.step) {
				barEnd := barStart.Add(tc.step)
				wantSum := marketdata.SumFundingRates(rates, barStart, barEnd)[symbol]
				require.InDelta(t, wantSum, rt[barStart][domain.FieldFundingRate].Double, 1e-15, "realtime freq=%s symbol=%s bar=%s", tc.freq, symbol, barStart)
				require.InDelta(t, wantSum, bf[barStart][domain.FieldFundingRate].Double, 1e-15, "backfill freq=%s symbol=%s bar=%s", tc.freq, symbol, barStart)
			}
		}
	}

	// 显式核对 15m 的 08:00 有值（含晚 5ms 结算）、08:15/08:30/08:45 为 0。
	v0, ok := cache.Sum("BTCUSDT", h8, h8.Add(15*time.Minute))
	require.True(t, ok)
	require.Equal(t, 0.00025, v0)
	for _, offset := range []time.Duration{15 * time.Minute, 30 * time.Minute, 45 * time.Minute} {
		v, ok := cache.Sum("BTCUSDT", h8.Add(offset), h8.Add(offset+15*time.Minute))
		require.True(t, ok)
		require.Equal(t, 0.0, v)
	}
	// 1h 与 1d 逐值核对。
	v1h, ok := cache.Sum("BTCUSDT", h8, h8.Add(time.Hour))
	require.True(t, ok)
	require.Equal(t, 0.00025, v1h)
	v1d, ok := cache.Sum("BTCUSDT", day, day.Add(24*time.Hour))
	require.True(t, ok)
	require.InDelta(t, 0.0002, v1d, 1e-12)
}

// H+55m 复核比对规则：旧值 0/无记录 -> 新值非 0 记更正；差 <= 1e-12 不记；旧值非 0 -> 改变/变 0/消失记更正；
// 且 H-23h 槽不存在时不发请求；更新槽内值为最新值避免重复误报。
func TestFundingCacheRecheckDiffRulesAtH55(t *testing.T) {
	h1 := cacheBase.Add(time.Hour)
	clock := &fakeFundingClock{now: h1.Add(time.Minute)} // 01:01
	source := &fakeFundingSource{rates: []marketdata.FundingRate{
		fundingAt("BTCUSDT", h1.Add(time.Millisecond), 0.0001),
		fundingAt("EPSUSDT", h1, 0.0),
		fundingAt("DOGEUSDT", h1, 0.0002),
		fundingAt("XRPUSDT", h1, -0.0003),
		fundingAt("ADAUSDT", h1, 0.0004),
		fundingAt("LTCUSDT", h1, 0.0005),
		fundingAt("ZEROUSDT", h1, 0.0),
	}}
	cache := NewFundingCache(source, clock)
	cache.SetMarket("binance-swap")
	var mu sync.Mutex
	var got []FundingFix
	cache.SetFixHandler(func(fix FundingFix) {
		mu.Lock()
		got = append(got, fix)
		mu.Unlock()
	})
	cache.Activate(15 * time.Minute)
	waitReady(t, cache, "BTCUSDT", cacheBase, h1)

	// 推进到 01:02：首次取 01:00 槽（原来未就绪，不产生任何更正）。
	clock.Advance(time.Minute) // 01:02
	require.Equal(t, 0.0001, waitReady(t, cache, "BTCUSDT", h1, h1.Add(time.Hour)))
	mu.Lock()
	require.Empty(t, got, "首次取数不应产出更正")
	mu.Unlock()

	// 修改源数据，在 01:55 触发 H+55m 复核：
	// - BTCUSDT: 差 5e-13 (<= 1e-12) 且次数不变 (1->1) -> 不记
	// - EPSUSDT: 0 -> 1e-12 (== 1e-12, 非严格大于) 且次数不变 (1->1) -> 不记
	// - NEWZERO: 无 -> 0 (0 费率晚公布，次数 0->1) -> 记更正
	// - ZEROUSDT: 0 -> 消失 (0 费率撤销，次数 1->0) -> 记更正
	// - ETHUSDT: 无 -> 0.0003 -> 记更正 (0 -> 0.0003, 0->1)
	// - DOGEUSDT: 0.0002 -> 0.0002 + 2e-12 (> 1e-12) -> 记更正 (1->1)
	// - XRPUSDT: -0.0003 -> 0 -> 记更正 (-0.0003 -> 0, 1->1)
	// - ADAUSDT: 0.0004 -> 消失 -> 记更正 (0.0004 -> 0, 1->0)
	// - LTCUSDT: 0.0005 -> -0.0001 -> 记更正 (0.0005 -> -0.0001, 1->1)
	source.set(
		fundingAt("BTCUSDT", h1.Add(time.Millisecond), 0.0001+5e-13),
		fundingAt("EPSUSDT", h1, fundingFixEpsilon),
		fundingAt("NEWZERO", h1, 0.0),
		fundingAt("ETHUSDT", h1, 0.0003),
		fundingAt("DOGEUSDT", h1, 0.0002+2e-12),
		fundingAt("XRPUSDT", h1, 0.0),
		fundingAt("LTCUSDT", h1, -0.0001),
	)
	clock.Advance(53 * time.Minute) // 01:55
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 7
	}, time.Second, time.Millisecond)

	mu.Lock()
	fixes := append([]FundingFix(nil), got...)
	mu.Unlock()
	expectedAt := h1.Add(55 * time.Minute)
	require.Equal(t, []FundingFix{
		{Market: "binance-swap", ProviderSymbol: "ADAUSDT", Hour: h1, UpdatedAt: expectedAt, OldValue: 0.0004, NewValue: 0, OldCount: 1, NewCount: 0},
		{Market: "binance-swap", ProviderSymbol: "DOGEUSDT", Hour: h1, UpdatedAt: expectedAt, OldValue: 0.0002, NewValue: 0.0002 + 2e-12, OldCount: 1, NewCount: 1},
		{Market: "binance-swap", ProviderSymbol: "ETHUSDT", Hour: h1, UpdatedAt: expectedAt, OldValue: 0, NewValue: 0.0003, OldCount: 0, NewCount: 1},
		{Market: "binance-swap", ProviderSymbol: "LTCUSDT", Hour: h1, UpdatedAt: expectedAt, OldValue: 0.0005, NewValue: -0.0001, OldCount: 1, NewCount: 1},
		{Market: "binance-swap", ProviderSymbol: "NEWZERO", Hour: h1, UpdatedAt: expectedAt, OldValue: 0, NewValue: 0, OldCount: 0, NewCount: 1},
		{Market: "binance-swap", ProviderSymbol: "XRPUSDT", Hour: h1, UpdatedAt: expectedAt, OldValue: -0.0003, NewValue: 0, OldCount: 1, NewCount: 1},
		{Market: "binance-swap", ProviderSymbol: "ZEROUSDT", Hour: h1, UpdatedAt: expectedAt, OldValue: 0, NewValue: 0, OldCount: 1, NewCount: 0},
	}, fixes)

	// 槽内值已更新为最新值。
	v, ok := cache.Sum("ETHUSDT", h1, h1.Add(time.Hour))
	require.True(t, ok)
	require.Equal(t, 0.0003, v)
	v, ok = cache.Sum("ADAUSDT", h1, h1.Add(time.Hour))
	require.True(t, ok)
	require.Equal(t, 0.0, v)

	// 核实 01:55 没有对不存在的 H-23h 槽发起请求，也没有新建该槽。
	hMinus23 := h1.Add(-23 * time.Hour)
	require.Zero(t, source.countFor(hMinus23), "不存在的 H-23h 槽不能发起请求")
	cache.mu.Lock()
	_, created := cache.slots[hMinus23.Unix()]
	cache.mu.Unlock()
	require.False(t, created, "不存在的 H-23h 槽不能被新建")
	require.Nil(t, cache.DrainFixes(), "回调模式下不重复写入内部缓冲")
}

// H+55m 与 H+23h55m 两次复核均触发：H+55m 更新后的值在 H+23h55m 不重复误报，新出现的晚公布记录在 H+23h55m 被检出。
func TestFundingCacheSecondRecheckAtH23h55m(t *testing.T) {
	h1 := cacheBase.Add(time.Hour)
	clock := &fakeFundingClock{now: h1.Add(time.Minute)} // Day0 01:01
	source := &fakeFundingSource{rates: []marketdata.FundingRate{
		fundingAt("BTCUSDT", h1, 0.0001),
	}}
	cache := NewFundingCache(source, clock)
	cache.SetMarket("binance-swap")
	cache.Activate(time.Hour)
	waitReady(t, cache, "BTCUSDT", cacheBase, h1)

	// Day0 01:02 首次取 01:00 槽。
	clock.Advance(time.Minute) // 01:02
	require.Equal(t, 0.0001, waitReady(t, cache, "BTCUSDT", h1, h1.Add(time.Hour)))
	require.Equal(t, 1, source.countFor(h1))

	// Day0 01:55 第一次复核：ETHUSDT 晚公布。
	source.set(fundingAt("BTCUSDT", h1, 0.0001), fundingAt("ETHUSDT", h1, 0.0003))
	clock.Advance(53 * time.Minute) // Day0 01:55
	require.Eventually(t, func() bool {
		v, ok := cache.Sum("ETHUSDT", h1, h1.Add(time.Hour))
		return ok && v == 0.0003
	}, time.Second, time.Millisecond)
	require.Equal(t, 2, source.countFor(h1))
	firstFixes := cache.DrainFixes()
	require.Len(t, firstFixes, 1)
	require.Equal(t, FundingFix{
		Market: "binance-swap", ProviderSymbol: "ETHUSDT", Hour: h1, UpdatedAt: h1.Add(55 * time.Minute), OldValue: 0, NewValue: 0.0003, OldCount: 0, NewCount: 1,
	}, firstFixes[0])

	// 逐小时推进到 Day1 00:55（即 h1+23h55m）：每小时先到 :02 取数、再到 :55 复核，保证每个小时槽都完整经历首次取数与 H+55m 复核。
	for step := 0; step < 23; step++ {
		clock.Advance(7 * time.Minute) // 下一小时 :02
		curHour := clock.Now().Truncate(time.Hour)
		waitReady(t, cache, "BTCUSDT", curHour, curHour.Add(time.Hour))
		waitIdle(t, cache, curHour)
		clock.Advance(53 * time.Minute) // 同小时 :55
		waitIdle(t, cache, curHour)
	}
	// 此刻为 Day1 00:55（h1 + 23h55m），触发了 h1 的第二次复核且源未变 -> 确认未重复误报 ETHUSDT。
	require.Eventually(t, func() bool { return source.countFor(h1) == 3 }, time.Second, time.Millisecond, "应在 H+23h55m 触发第二次复核")
	waitIdle(t, cache, h1)
	require.Empty(t, cache.DrainFixes(), "H+55m 已更新槽值，H+23h55m 值相同不应重复误报")

	// 再验证 H+23h55m 发现新变化（对 Day0 02:00 槽：在 Day1 01:55 第二次复核时出现新晚公布记录）。
	h2 := cacheBase.Add(2 * time.Hour)
	require.Equal(t, 2, source.countFor(h2))
	clock.Advance(7 * time.Minute) // Day1 01:02
	hNext := clock.Now().Truncate(time.Hour)
	waitReady(t, cache, "BTCUSDT", hNext, hNext.Add(time.Hour))
	waitIdle(t, cache, hNext)
	source.set(fundingAt("SOLUSDT", h2, -0.00025))
	clock.Advance(53 * time.Minute) // Day1 01:55 -> 复核 Day1 01:00 与 Day0 02:00 (h2+23h55m)
	require.Eventually(t, func() bool { return source.countFor(h2) == 3 }, time.Second, time.Millisecond)
	waitIdle(t, cache, h2)
	v, ok := cache.Sum("SOLUSDT", h2, h2.Add(time.Hour))
	require.True(t, ok)
	require.Equal(t, -0.00025, v)
	secondFixes := cache.DrainFixes()
	require.Len(t, secondFixes, 1)
	require.Equal(t, FundingFix{
		Market: "binance-swap", ProviderSymbol: "SOLUSDT", Hour: h2, UpdatedAt: h2.Add(23*time.Hour + 55*time.Minute), OldValue: 0, NewValue: -0.00025, OldCount: 0, NewCount: 1,
	}, secondFixes[0])
}

// 未就绪的槽不比对：
// 1. 当前小时 H 在 H+2m 失败（未就绪），H+55m 首次取到时不产出更正；
// 2. 历史小时 H-23h 存在但未就绪时，:55 调度既不比对也不发起请求。
func TestFundingCacheUnreadySlotsSkipDiffAndHistoryRecheck(t *testing.T) {
	// 场景 1：H+2m 失败，H+55m 首次成功 -> 不记更正。
	h1 := cacheBase.Add(time.Hour)
	clock := &fakeFundingClock{now: h1.Add(time.Minute)} // 01:01
	source := &fakeFundingSource{rates: []marketdata.FundingRate{fundingAt("BTCUSDT", h1, 0.0002)}}
	cache := NewFundingCache(source, clock)
	cache.SetMarket("binance-swap")
	cache.Activate(time.Hour)
	waitReady(t, cache, "BTCUSDT", cacheBase, h1)

	source.setFailures(100)
	clock.Advance(time.Minute) // 01:02：首次取 01:00 失败
	require.Eventually(t, func() bool { return source.countFor(h1) >= 1 }, time.Second, time.Millisecond)
	_, ready := cache.Sum("BTCUSDT", h1, h1.Add(time.Hour))
	require.False(t, ready)

	// 到 01:55 之前把源恢复（仅在 01:55 复核时刻恢复，先消耗掉期间重试）。
	clock.Advance(52 * time.Minute) // 01:54
	_, ready = cache.Sum("BTCUSDT", h1, h1.Add(time.Hour))
	require.False(t, ready)
	source.setFailures(0)
	clock.Advance(time.Minute) // 01:55
	require.Equal(t, 0.0002, waitReady(t, cache, "BTCUSDT", h1, h1.Add(time.Hour)))
	require.Empty(t, cache.DrainFixes(), "槽原来未就绪时首次取数不产出更正")

	// 场景 2：H-23h 槽存在但未就绪 -> :55 直接跳过，不发请求也不比对。
	hTarget := cacheBase.Add(24 * time.Hour)
	hOld := hTarget.Add(-23 * time.Hour) // Day0 01:00
	clock2 := &fakeFundingClock{now: hTarget.Add(30 * time.Minute)}
	source2 := &fakeFundingSource{rates: []marketdata.FundingRate{fundingAt("BTCUSDT", hOld, 0.0005)}}
	cache2 := NewFundingCache(source2, clock2)
	cache2.SetMarket("binance-swap")
	// 人工放置一个存在但未就绪的 H-23h 槽。
	cache2.mu.Lock()
	cache2.slots[hOld.Unix()] = &fundingHour{ready: false}
	cache2.mu.Unlock()
	cache2.Activate(time.Hour)
	waitReady(t, cache2, "BTCUSDT", hTarget, hTarget.Add(time.Hour))

	clock2.Advance(25 * time.Minute) // Day1 00:55
	require.Eventually(t, func() bool { return source2.countFor(hTarget) == 2 }, time.Second, time.Millisecond)
	time.Sleep(10 * time.Millisecond)
	require.Zero(t, source2.countFor(hOld), "未就绪的 H-23h 槽不能发起请求")
	require.Empty(t, cache2.DrainFixes())
}

// 清理期限取 max(最长一根 + 2 小时, 25 小时)：1d 的槽保留 26 小时不被提前清理。
func TestFundingCacheRetentionKeepsDailySlots26Hours(t *testing.T) {
	day0 := cacheBase
	clock := &fakeFundingClock{now: day0.Add(30 * time.Minute)} // Day0 00:30
	source := &fakeFundingSource{rates: []marketdata.FundingRate{fundingAt("BTCUSDT", day0, 0.0001)}}
	cache := NewFundingCache(source, clock)
	cache.Activate(24 * time.Hour)
	waitReady(t, cache, "BTCUSDT", day0, day0.Add(time.Hour))

	// 推进到 Day1 01:55（距 Day0 00:00 已经 25h55m，超过 25h 但未超过 26h）。
	for i := 0; i < 25; i++ {
		clock.Advance(time.Hour) // 逐小时到 Day1 01:30
	}
	clock.Advance(25 * time.Minute) // Day1 01:55
	// 等当次 tick 的异步请求落定。
	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		slot := cache.slots[day0.Unix()]
		return slot != nil && !slot.fetching
	}, time.Second, time.Millisecond)
	v, ok := cache.Sum("BTCUSDT", day0, day0.Add(time.Hour))
	require.True(t, ok, "1d 模式下 25h55m 处 Day0 00:00 槽仍应保留（保留 26 小时）")
	require.Equal(t, 0.0001, v)

	// 再推进到 Day1 02:02（距 Day0 00:00 已 26h02m > 26h）：应被清理。
	clock.Advance(7 * time.Minute) // Day1 02:02
	_, ok = cache.Sum("BTCUSDT", day0, day0.Add(time.Hour))
	require.False(t, ok, "超过 26 小时后 Day0 00:00 槽应被清理")
}

// 复核只在缓存启用时进行；Deactivate 后不再触发 :55 复核。
func TestFundingCacheRecheckStopsAfterDeactivate(t *testing.T) {
	h1 := cacheBase.Add(time.Hour)
	clock := &fakeFundingClock{now: h1.Add(time.Minute)}
	source := &fakeFundingSource{rates: []marketdata.FundingRate{fundingAt("BTCUSDT", h1, 0.0001)}}
	cache := NewFundingCache(source, clock)
	cache.Activate(time.Hour)
	clock.Advance(time.Minute) // 01:02
	require.Equal(t, 0.0001, waitReady(t, cache, "BTCUSDT", h1, h1.Add(time.Hour)))
	before := source.countFor(h1)

	cache.Deactivate()
	source.set(fundingAt("BTCUSDT", h1, 0.0009))
	clock.Advance(2 * time.Hour) // 跨过 01:55 与 02:02
	time.Sleep(10 * time.Millisecond)
	require.Equal(t, before, source.countFor(h1), "停用后不应再触发复核请求")
	require.Empty(t, cache.DrainFixes())
}

// 内部更正缓冲有上限（1000 条）：超出时丢弃最旧的记录；后续注册回调会冲刷缓冲且不重复。
func TestFundingCacheFixBufferBoundedAndFlushesOnSetFixHandler(t *testing.T) {
	h1 := cacheBase.Add(time.Hour)
	clock := &fakeFundingClock{now: h1.Add(time.Minute)}
	source := &fakeFundingSource{}
	cache := NewFundingCache(source, clock)
	cache.SetMarket("binance-swap")
	cache.Activate(time.Hour)
	clock.Advance(time.Minute) // 01:02，空集合就绪
	waitReady(t, cache, "SYM0000", h1, h1.Add(time.Hour))

	// 一次写入 1050 个新合约，超过上限 1000，应丢弃排序最前的 50 个（SYM0000..SYM0049），保留 SYM0050..SYM1049。
	rates := make([]marketdata.FundingRate, 1050)
	for i := range rates {
		rates[i] = fundingAt(fmt.Sprintf("SYM%04d", i), h1, 0.0001)
	}
	source.set(rates...)
	clock.Advance(53 * time.Minute) // 01:55
	require.Eventually(t, func() bool {
		v, ok := cache.Sum("SYM1049", h1, h1.Add(time.Hour))
		return ok && v == 0.0001
	}, time.Second, time.Millisecond)

	var flushed []FundingFix
	cache.SetFixHandler(func(fix FundingFix) { flushed = append(flushed, fix) })
	require.Len(t, flushed, maxBufferedFundingFixes)
	require.Equal(t, "SYM0050", flushed[0].ProviderSymbol, "最旧的 50 条应被丢弃")
	require.Equal(t, "SYM1049", flushed[len(flushed)-1].ProviderSymbol)
	require.Nil(t, cache.DrainFixes(), "冲刷后缓冲为空")
}

// H+55m 复核失败时保留原值且不记更正；H+23h55m 复核成功时仍能对照原值检出更正。
func TestFundingCacheFailedH55PreservesOldValueForSecondRecheck(t *testing.T) {
	h1 := cacheBase.Add(time.Hour)
	clock := &fakeFundingClock{now: h1.Add(time.Minute)}
	source := &fakeFundingSource{rates: []marketdata.FundingRate{fundingAt("BTCUSDT", h1, 0.0001)}}
	cache := NewFundingCache(source, clock)
	cache.SetMarket("binance-swap")
	cache.Activate(time.Hour)
	clock.Advance(time.Minute) // 01:02
	require.Equal(t, 0.0001, waitReady(t, cache, "BTCUSDT", h1, h1.Add(time.Hour)))

	// 01:55 复核失败：保留原值 0.0001，不产出更正。
	source.setFailures(1)
	clock.Advance(53 * time.Minute) // 01:55
	require.Eventually(t, func() bool { return source.countFor(h1) == 2 }, time.Second, time.Millisecond)
	waitIdle(t, cache, h1)
	v, ok := cache.Sum("BTCUSDT", h1, h1.Add(time.Hour))
	require.True(t, ok)
	require.Equal(t, 0.0001, v)
	require.Empty(t, cache.DrainFixes())

	// 推进到 Day1 00:55（H+23h55m）前把源改成 0.0004：第二次复核检出 0.0001 -> 0.0004。
	source.set(fundingAt("BTCUSDT", h1, 0.0004))
	for step := 0; step < 23; step++ {
		clock.Advance(time.Hour)
	}
	require.Eventually(t, func() bool { return source.countFor(h1) == 3 }, time.Second, time.Millisecond)
	waitIdle(t, cache, h1)
	v, ok = cache.Sum("BTCUSDT", h1, h1.Add(time.Hour))
	require.True(t, ok)
	require.Equal(t, 0.0004, v)
	fixes := cache.DrainFixes()
	require.Len(t, fixes, 1)
	require.Equal(t, FundingFix{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: h1, UpdatedAt: h1.Add(23*time.Hour + 55*time.Minute), OldValue: 0.0001, NewValue: 0.0004, OldCount: 1, NewCount: 1,
	}, fixes[0])
}

// funding_count 实时缓存与补采逐根一致（含 0 费率结算），且 FetchFields 按 req.Fields 精确输出。
func TestFundingCountRealtimeAndBackfillConsistency(t *testing.T) {
	day := cacheBase
	rates := []marketdata.FundingRate{
		fundingAt("BTCUSDT", day.Add(2*time.Millisecond), 0.0), // 0 费率结算仍计 1 次
		fundingAt("BTCUSDT", day.Add(8*time.Hour), 0.0001),
		fundingAt("BTCUSDT", day.Add(16*time.Hour+time.Millisecond), -0.0002),
		fundingAt("ETHUSDT", day.Add(8*time.Hour), 0.0003),
		fundingAt("ETHUSDT", day.Add(9*time.Hour), 0.0004), // 1h 结算
	}
	clock := &fakeFundingClock{now: day.Add(24*time.Hour + 5*time.Minute)}
	cache := NewFundingCache(&fakeFundingSource{rates: rates}, clock)

	// 1. 仅选 funding_count：不输出 funding_rate，实时与补采一致。
	rtOnlyCount, err := cache.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h", Start: day, End: day.Add(24 * time.Hour),
		Fields: []string{domain.FieldFundingCount}, Realtime: true,
	})
	require.NoError(t, err)
	bfOnlyCount, err := cache.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1h", Start: day, End: day.Add(24 * time.Hour),
		Fields: []string{domain.FieldFundingCount}, Realtime: false,
	})
	require.NoError(t, err)
	require.Equal(t, bfOnlyCount, rtOnlyCount)
	require.Equal(t, marketdata.IntField(1), rtOnlyCount[day][domain.FieldFundingCount], "0 费率结算 count 仍为 1")
	_, hasRate := rtOnlyCount[day][domain.FieldFundingRate]
	require.False(t, hasRate, "只选 funding_count 时不输出 funding_rate")
	require.Equal(t, marketdata.IntField(0), rtOnlyCount[day.Add(time.Hour)][domain.FieldFundingCount])

	// 2. 仅选 funding_rate：不输出 funding_count。
	rtOnlyRate, err := cache.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1d", Start: day, End: day.Add(24 * time.Hour),
		Fields: []string{domain.FieldFundingRate}, Realtime: true,
	})
	require.NoError(t, err)
	_, hasCount := rtOnlyRate[day][domain.FieldFundingCount]
	require.False(t, hasCount, "只选 funding_rate 时不输出 funding_count")

	// 3. 同时选中两者：1d 聚合 24 小时槽的 Count 与 Sum 一致。
	both, err := cache.FetchFields(context.Background(), marketdata.FieldRequest{
		ProviderSymbol: "BTCUSDT", Frequency: "1d", Start: day, End: day.Add(24 * time.Hour),
		Fields: []string{domain.FieldFundingRate, domain.FieldFundingCount}, Realtime: true,
	})
	require.NoError(t, err)
	require.Equal(t, marketdata.IntField(3), both[day][domain.FieldFundingCount])
	require.InDelta(t, -0.0001, both[day][domain.FieldFundingRate].Double, 1e-12)

	cnt, ok := cache.Count("ETHUSDT", day, day.Add(24*time.Hour))
	require.True(t, ok)
	require.Equal(t, int64(2), cnt)
}
