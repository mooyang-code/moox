package binance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	binanceapi "github.com/mooyang-code/moox/modules/collector/internal/sources/binance/client"
	"github.com/stretchr/testify/require"
)

// fundingServer 按请求参数从内存记录里返回资金费：endTime 含端点，按 fundingTime 升序，最多 limit 条。
type fundingServer struct {
	mu       sync.Mutex
	records  []binanceapi.FundingRateRecord
	requests []fundingRequest
	status   int
}

type fundingRequest struct {
	symbol     string
	start, end int64
}

func (s *fundingServer) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Path != binanceapi.SwapFundingRateEndpoint {
		http.NotFound(w, r)
		return
	}
	query := r.URL.Query()
	start, _ := strconv.ParseInt(query.Get("startTime"), 10, 64)
	end, _ := strconv.ParseInt(query.Get("endTime"), 10, 64)
	limit, _ := strconv.Atoi(query.Get("limit"))
	s.requests = append(s.requests, fundingRequest{symbol: query.Get("symbol"), start: start, end: end})
	if s.status != 0 {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(s.status)
		return
	}
	var rows []binanceapi.FundingRateRecord
	for _, record := range s.records {
		if record.FundingTime < start || record.FundingTime > end {
			continue
		}
		if symbol := query.Get("symbol"); symbol != "" && record.Symbol != symbol {
			continue
		}
		rows = append(rows, record)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].FundingTime < rows[j].FundingTime })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rows)
}

func newFundingTestAdapter(t *testing.T, server *fundingServer) *MarketDataAdapter {
	t.Helper()
	tls := httptest.NewTLSServer(http.HandlerFunc(server.handler))
	t.Cleanup(tls.Close)
	client := binanceapi.NewClient(httpclient.NewHTTPClient(tls.Client()))
	require.NoError(t, client.SetSwapBaseURL(tls.URL))
	return NewMarketDataAdapter(AdapterConfig{InstrumentType: marketdata.InstrumentSwap, KlineCollector: NewKlineCollector(client), SymbolCollector: NewSymbolCollector(client)})
}

func fastLimiter() *fundingLimiter {
	return newFundingLimiter(time.Millisecond, 50*time.Millisecond, time.Second)
}

func record(symbol string, at time.Time, rate string) binanceapi.FundingRateRecord {
	return binanceapi.FundingRateRecord{Symbol: symbol, FundingTime: at.UnixMilli(), FundingRate: rate}
}

var fundingBase = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

func TestFundingRatesOnlySwapSupportsIt(t *testing.T) {
	spot := NewMarketDataAdapter(AdapterConfig{InstrumentType: marketdata.InstrumentSpot})
	require.False(t, spot.SupportsFundingRates(), "现货没有资金费")
	require.Len(t, spot.FieldSpecs(), 2, "现货实例仅提供内联的 taker_buy_volume / taker_buy_quote_volume")
	require.Equal(t, "taker_buy_volume", spot.FieldSpecs()[0].ID)
	require.Equal(t, "zero", spot.FieldSpecs()[0].Fill)
	require.Equal(t, "taker_buy_quote_volume", spot.FieldSpecs()[1].ID)
	require.Equal(t, "zero", spot.FieldSpecs()[1].Fill)
	spotInline, err := spot.FetchFields(context.Background(), marketdata.FieldRequest{Fields: []string{"taker_buy_volume", "taker_buy_quote_volume"}})
	require.NoError(t, err)
	require.Empty(t, spotInline)
	_, err = spot.FetchFields(context.Background(), marketdata.FieldRequest{Fields: []string{"funding_rate"}})
	require.ErrorIs(t, err, marketdata.ErrInvalidRequest)
	require.Nil(t, spot.FundingCache())

	swap := NewMarketDataAdapter(AdapterConfig{InstrumentType: marketdata.InstrumentSwap})
	require.True(t, swap.SupportsFundingRates())
	require.Len(t, swap.FieldSpecs(), 11)
	require.Equal(t, "funding_rate", swap.FieldSpecs()[0].ID)
	require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, swap.FieldSpecs()[0].Frequencies)
	require.Equal(t, "funding_count", swap.FieldSpecs()[1].ID)
	require.Equal(t, marketdata.FieldTypeInt, swap.FieldSpecs()[1].Type)
	require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, swap.FieldSpecs()[1].Frequencies)
	require.Equal(t, "premium_index", swap.FieldSpecs()[2].ID)
	require.Equal(t, marketdata.FieldTypeDouble, swap.FieldSpecs()[2].Type)
	require.Equal(t, "prev", swap.FieldSpecs()[2].Fill)
	require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, swap.FieldSpecs()[2].Frequencies)
	require.Equal(t, "mark_basis", swap.FieldSpecs()[3].ID)
	require.Equal(t, marketdata.FieldTypeDouble, swap.FieldSpecs()[3].Type)
	require.Equal(t, "prev", swap.FieldSpecs()[3].Fill)
	require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, swap.FieldSpecs()[3].Frequencies)
	for i, id := range []string{"open_interest", "oi_value", "ls_account_ratio", "top_ls_account_ratio", "top_ls_position_ratio"} {
		spec := swap.FieldSpecs()[4+i]
		require.Equal(t, id, spec.ID)
		require.Equal(t, marketdata.FieldTypeDouble, spec.Type)
		require.Equal(t, "prev", spec.Fill)
		require.Equal(t, []string{"5m", "15m", "30m", "1h", "1d"}, spec.Frequencies)
	}
	for i, id := range []string{"taker_buy_volume", "taker_buy_quote_volume"} {
		spec := swap.FieldSpecs()[9+i]
		require.Equal(t, id, spec.ID)
		require.Equal(t, marketdata.FieldTypeDouble, spec.Type)
		require.Equal(t, "zero", spec.Fill)
		require.Equal(t, swap.KlineSpec().Frequencies, spec.Frequencies)
	}
	swapInline, err := swap.FetchFields(context.Background(), marketdata.FieldRequest{Fields: []string{"taker_buy_volume"}})
	require.NoError(t, err)
	require.Empty(t, swapInline)
	require.NotNil(t, swap.FundingCache())
	require.Equal(t, "binance-swap", swap.FundingCache().Market())
}

// 带 symbol：区间左闭右开，晚 1 毫秒的结算算在这一小时；endTime 发给接口时减 1 毫秒。
func TestFundingRatesWithSymbolIsHalfOpenAndKeepsLateMillisecond(t *testing.T) {
	server := &fundingServer{records: []binanceapi.FundingRateRecord{
		record("BTCUSDT", fundingBase.Add(time.Millisecond), "0.0001"),
		record("BTCUSDT", fundingBase.Add(8*time.Hour), "0.0002"),
		record("ETHUSDT", fundingBase.Add(8*time.Hour), "0.0003"),
	}}
	adapter := newFundingTestAdapter(t, server)
	rates, err := adapter.fundingRates(context.Background(), fastLimiter(), "BTCUSDT", fundingBase, fundingBase.Add(8*time.Hour))
	require.NoError(t, err)
	require.Len(t, rates, 1)
	require.Equal(t, fundingBase.Add(time.Millisecond), rates[0].FundingTime)
	require.Equal(t, 0.0001, rates[0].Rate)
	require.Equal(t, fundingBase.Add(8*time.Hour).UnixMilli()-1, server.requests[0].end)
	require.Equal(t, "BTCUSDT", server.requests[0].symbol)
}

// 股票类永续除息日的分红调整（rateType=Special）不计入资金费率，常规结算照收。
func TestFundingRatesSkipDividendAdjustment(t *testing.T) {
	special := record("EWYUSDT", fundingBase.Add(time.Second), "-0.11567")
	special.RateType = "Special"
	regular := record("EWYUSDT", fundingBase, "0.0001")
	regular.RateType = "Regular"
	adapter := newFundingTestAdapter(t, &fundingServer{records: []binanceapi.FundingRateRecord{regular, special}})
	rates, err := adapter.fundingRates(context.Background(), fastLimiter(), "EWYUSDT", fundingBase, fundingBase.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, rates, 1)
	require.Equal(t, 0.0001, rates[0].Rate)
}

// 1 小时结算的合约，1000 小时正好 1000 条：满页后还要再翻一页确认。
func TestFundingRatesWithSymbolPagesPastExactlyFullPage(t *testing.T) {
	server := &fundingServer{}
	for hour := 0; hour < binanceapi.FundingRatePageLimit; hour++ {
		server.records = append(server.records, record("PEPEUSDT", fundingBase.Add(time.Duration(hour)*time.Hour), "0.00001"))
	}
	adapter := newFundingTestAdapter(t, server)
	rates, err := adapter.fundingRates(context.Background(), fastLimiter(), "PEPEUSDT", fundingBase, fundingBase.Add(2000*time.Hour))
	require.NoError(t, err)
	require.Len(t, rates, binanceapi.FundingRatePageLimit)
	require.Len(t, server.requests, 2, "满页之后再翻一页，返回不足一页才结束")
	require.Equal(t, fundingBase.Add(999*time.Hour).UnixMilli()+1, server.requests[1].start)
}

// 不带 symbol：按 4 小时分段；某段满页时对半拆开重查，结果不重不漏。
func TestFundingRatesAllMarketSplitsFullPage(t *testing.T) {
	server := &fundingServer{}
	for index := 0; index < 1500; index++ {
		at := fundingBase.Add(time.Duration(index%3) * time.Hour)
		server.records = append(server.records, record("S"+strconv.Itoa(index)+"USDT", at, "0.0001"))
	}
	server.records = append(server.records, record("BTCUSDT", fundingBase.Add(4*time.Hour), "0.0002"))
	adapter := newFundingTestAdapter(t, server)
	rates, err := adapter.fundingRates(context.Background(), fastLimiter(), "", fundingBase, fundingBase.Add(8*time.Hour))
	require.NoError(t, err)
	require.Len(t, rates, 1501)
	seen := map[string]bool{}
	for _, rate := range rates {
		require.False(t, seen[rate.ProviderSymbol], "拆分不能重复返回 %s", rate.ProviderSymbol)
		seen[rate.ProviderSymbol] = true
	}
	require.Greater(t, len(server.requests), 2, "第一段满页要拆开")
	for _, request := range server.requests {
		require.Empty(t, request.symbol)
	}
}

func TestFundingRatesAllMarketSkipsMalformedRecords(t *testing.T) {
	server := &fundingServer{records: []binanceapi.FundingRateRecord{
		record("BTCUSDT", fundingBase, "0.0001"),
		record("BADUSDT", fundingBase, "not-a-number"),
	}}
	adapter := newFundingTestAdapter(t, server)
	rates, err := adapter.fundingRates(context.Background(), fastLimiter(), "", fundingBase, fundingBase.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, rates, 1)
	_, err = adapter.fundingRates(context.Background(), fastLimiter(), "BADUSDT", fundingBase, fundingBase.Add(time.Hour))
	require.ErrorIs(t, err, marketdata.ErrProtocol, "指定合约的记录格式不对要报错")
}

// limiterClock 是手动推进的时间，注入限速器的 now；advance 之后广播，让等待者按新时间重新判断。
type limiterClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *limiterClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *limiterClock) advance(limiter *fundingLimiter, d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	limiter.mu.Lock()
	limiter.broadcast()
	limiter.mu.Unlock()
}

func fakeTimeLimiter(interval, backoffBase, backoffMax time.Duration) (*fundingLimiter, *limiterClock) {
	clock := &limiterClock{now: fundingBase}
	limiter := newFundingLimiter(interval, backoffBase, backoffMax)
	limiter.now = clock.Now
	return limiter, clock
}

// 收到 429 后暂停全部请求：暂停到退避结束；连续触发时退避翻倍，成功一次复位。
func TestFundingLimiterBacksOffAfterRateLimit(t *testing.T) {
	server := &fundingServer{status: http.StatusTooManyRequests}
	adapter := newFundingTestAdapter(t, server)
	limiter, clock := fakeTimeLimiter(time.Millisecond, 5*time.Second, time.Minute)
	_, err := adapter.fundingRates(context.Background(), limiter, "BTCUSDT", fundingBase, fundingBase.Add(time.Hour))
	require.ErrorIs(t, err, marketdata.ErrRateLimited)
	require.Len(t, server.requests, 1, "429 不在请求内重试")
	require.Equal(t, 5*time.Second, limiter.backoff)
	require.Equal(t, fundingBase.Add(5*time.Second), limiter.pausedUntil, "退避期间暂停全部请求")

	// 暂停期间等待超过剩余预算时立即报 ErrRateLimited，不干等到超时。
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	require.ErrorIs(t, limiter.Wait(ctx, true), marketdata.ErrRateLimited)
	require.Less(t, time.Since(started), 50*time.Millisecond, "退避远超预算时应快速失败")
	clock.advance(limiter, 5*time.Second)
	require.NoError(t, limiter.Wait(context.Background(), true), "退避结束后放行")

	limiter.Done(&httpclient.StatusError{StatusCode: http.StatusTeapot})
	require.Equal(t, 10*time.Second, limiter.backoff, "连续触发时翻倍")
	require.Equal(t, clock.Now().Add(10*time.Second), limiter.pausedUntil)
	limiter.Done(&httpclient.StatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Minute})
	require.Equal(t, clock.Now().Add(time.Minute), limiter.pausedUntil, "Retry-After 更长时按它暂停")
	limiter.Done(nil)
	require.Zero(t, limiter.backoff, "成功一次复位")
}

// 有实时请求在等时，补采请求让它先走。
func TestFundingLimiterPrefersRealtime(t *testing.T) {
	limiter, clock := fakeTimeLimiter(time.Second, time.Minute, time.Minute)
	require.NoError(t, limiter.Wait(context.Background(), false)) // 占掉当前配额，下一次要到 1 秒后
	backfill := make(chan struct{})
	realtime := make(chan struct{})
	go func() {
		_ = limiter.Wait(context.Background(), false)
		close(backfill)
	}()
	go func() {
		_ = limiter.Wait(context.Background(), true)
		close(realtime)
	}()
	require.Eventually(t, func() bool {
		limiter.mu.Lock()
		defer limiter.mu.Unlock()
		return limiter.realtimeWaiting == 1
	}, time.Second, time.Millisecond)

	clock.advance(limiter, time.Second) // 配额空出一次：实时先拿
	<-realtime
	select {
	case <-backfill:
		t.Fatal("实时请求在等时补采不能先走")
	default:
	}
	clock.advance(limiter, time.Second)
	<-backfill
}

func TestFundingLimiterWaitHonoursContext(t *testing.T) {
	limiter := newFundingLimiter(time.Hour, time.Second, time.Second)
	require.NoError(t, limiter.Wait(context.Background(), true))

	// 1. 预算不足以覆盖限速等待时，立即报 ErrRateLimited 且不留排队计数，且失败原因归为 rate_limited。
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer shortCancel()
	started := time.Now()
	waitErr := limiter.Wait(shortCtx, true)
	require.ErrorIs(t, waitErr, marketdata.ErrRateLimited)
	require.Equal(t, marketdata.FundingFailureRateLimited, fundingFailureReason(waitErr))
	require.Less(t, time.Since(started), 50*time.Millisecond)
	require.Zero(t, limiter.realtimeWaiting, "快速失败后不能留下实时排队计数")

	// 2. 无截止但被调用方主动取消时，返回 context.Canceled 且不留排队计数。
	cancelCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	require.ErrorIs(t, limiter.Wait(cancelCtx, true), context.Canceled)
	require.Zero(t, limiter.realtimeWaiting, "取消等待后不能留下实时排队计数")
}
