package stockcn

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

// fieldPolicy 是测试用的限速参数：都写满，不走补齐。
func fieldPolicy(rps float64, burst, concurrent int, cooldown, timeout time.Duration) marketdata.RateLimitPolicy {
	return marketdata.RateLimitPolicy{RequestsPerSecond: rps, Burst: burst, MaxConcurrent: concurrent, Cooldown: cooldown, RequestTimeout: timeout}
}

// 附加字段取数按数据源配置文件里的每秒请求数排队，与 K 线同一套限流。
func TestFieldHTTPQueuesRequestsAtConfiguredRate(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	// 每秒 50 次、突发 1：3 次请求至少排队 2 个间隔（40ms）。
	client := NewFieldHTTP(server.Client(), fieldPolicy(50, 1, 4, time.Second, 5*time.Second), marketdata.RateLimitPolicy{}, 1<<20)
	started := time.Now()
	for range 3 {
		body, err := client.Get(context.Background(), server.URL)
		require.NoError(t, err)
		require.Equal(t, "ok", string(body))
	}
	require.GreaterOrEqual(t, time.Since(started), 40*time.Millisecond)
	require.Equal(t, int32(3), hits.Load())
}

// 被行情源限流（429）后整条腿进入冷却，下一次请求要等满冷却时间。
func TestFieldHTTPCoolsDownAfterRateLimited(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := NewFieldHTTP(server.Client(), fieldPolicy(1000, 10, 4, 150*time.Millisecond, 5*time.Second), marketdata.RateLimitPolicy{}, 1<<20)
	_, err := client.Get(context.Background(), server.URL)
	require.ErrorIs(t, err, marketdata.ErrRateLimited)

	started := time.Now()
	_, err = client.Get(context.Background(), server.URL)
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(started), 120*time.Millisecond, "429 之后要等满冷却")
}

// 连续失败到阈值后，本批次这条腿不再发请求：后面几百只标的不用各等一次超时。
func TestFieldHTTPStopsRequestingAfterConsecutiveFailures(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	// 并发名额 1：阈值是 breakerAttemptsPerLeg（3）次。
	client := NewFieldHTTP(server.Client(), fieldPolicy(1000, 10, 1, time.Millisecond, 5*time.Second), marketdata.RateLimitPolicy{}, 1<<20)
	for range breakerAttemptsPerLeg {
		_, err := client.Get(context.Background(), server.URL)
		require.ErrorIs(t, err, marketdata.ErrHTTPStatus)
	}
	require.Equal(t, int32(breakerAttemptsPerLeg), hits.Load(), "到阈值之前每次都真的发了请求")

	for range 5 {
		_, err := client.Get(context.Background(), server.URL)
		require.Error(t, err)
		require.Contains(t, err.Error(), "本批次这个来源已连续失败")
		require.ErrorIs(t, err, marketdata.ErrHTTPStatus, "报的是上一次真实失败的原因")
	}
	require.Equal(t, int32(breakerAttemptsPerLeg), hits.Load(), "熔断后不再发请求")
}

// 中间成功一次就重新开始数：抖动不会把整条腿判死。
func TestFieldHTTPFailureStreakResetsOnSuccess(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1)%3 == 0 {
			_, _ = w.Write([]byte("ok"))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client := NewFieldHTTP(server.Client(), fieldPolicy(1000, 10, 1, time.Millisecond, 5*time.Second), marketdata.RateLimitPolicy{}, 1<<20)
	for range 9 {
		_, _ = client.Get(context.Background(), server.URL)
	}
	require.Equal(t, int32(9), hits.Load(), "每 3 次成功一次，始终没有跳闸")
}

// 单次请求超时按配置生效，不会一直挂着等上游。
func TestFieldHTTPAppliesRequestTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			_, _ = w.Write([]byte("ok"))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	client := NewFieldHTTP(server.Client(), fieldPolicy(1000, 10, 4, time.Millisecond, 60*time.Millisecond), marketdata.RateLimitPolicy{}, 1<<20)
	started := time.Now()
	_, err := client.Get(context.Background(), server.URL)
	require.ErrorIs(t, err, marketdata.ErrTimeout)
	require.Less(t, time.Since(started), time.Second)
}

// 声明了 WithSubjectNotFound 的来源（接口地址里带标的代码）404 是“来源没有这只标的”：
// 返回 ErrSubjectNotFound、不算这家故障；表单 POST、请求头与响应体上限一并校验。
func TestFieldHTTPSubjectNotFoundHeadersFormAndMaxBody(t *testing.T) {
	var gotAgent, gotForm, gotMethod string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAgent, gotMethod = r.Header.Get("User-Agent"), r.Method
		switch r.URL.Path {
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/form":
			require.NoError(t, r.ParseForm())
			gotForm = r.PostForm.Get("code")
			_, _ = w.Write([]byte("ok"))
		default:
			_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
		}
	}))
	defer server.Close()

	client := NewFieldHTTP(server.Client(), fieldPolicy(1000, 10, 4, time.Millisecond, 5*time.Second), marketdata.RateLimitPolicy{}, 1024).
		WithHeaders(EastMoneyHeaders()).
		WithSubjectNotFound()

	body, err := client.Get(context.Background(), server.URL+"/missing")
	require.ErrorIs(t, err, ErrSubjectNotFound)
	require.Nil(t, body)
	require.Contains(t, gotAgent, "Mozilla", "东方财富要浏览器 User-Agent")

	_, err = client.PostForm(context.Background(), server.URL+"/form", url.Values{"code": {"600519"}})
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, gotMethod)
	require.Equal(t, "600519", gotForm)

	_, err = client.Get(context.Background(), server.URL+"/big")
	require.ErrorIs(t, err, marketdata.ErrProtocol, "响应体超过上限按协议错误处理")
}

// 地址固定、标的代码在参数里的来源（没声明 WithSubjectNotFound）：403、404 说明接口本身不可用或者出口被拒，
// 和 5xx 一样该停下换备源，要计入熔断。
func TestFieldHTTPFixedEndpointCountsClientErrorsAsFailures(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(status)
		}))

		// 并发名额 1：阈值是 breakerAttemptsPerLeg（3）次。
		client := NewFieldHTTP(server.Client(), fieldPolicy(1000, 10, 1, time.Millisecond, 5*time.Second), marketdata.RateLimitPolicy{}, 1<<20)
		for range breakerAttemptsPerLeg {
			_, err := client.Get(context.Background(), server.URL)
			require.ErrorIs(t, err, marketdata.ErrHTTPStatus, status)
		}
		for range 3 {
			_, err := client.Get(context.Background(), server.URL)
			require.ErrorContains(t, err, "本批次这个来源已连续失败", status)
		}
		require.Equal(t, int32(breakerAttemptsPerLeg), hits.Load(), "4xx 也要跳闸，不该每只标的都再打一次")
		server.Close()
	}
}

// 声明了 WithSubjectNotFound 的来源遇到 404 要清零连续失败：新上市、退市的股票接连查不到，不能把这家判死。
func TestFieldHTTPSubjectNotFoundDoesNotTripBreaker(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client := NewFieldHTTP(server.Client(), fieldPolicy(1000, 10, 1, time.Millisecond, 5*time.Second), marketdata.RateLimitPolicy{}, 1<<20).
		WithSubjectNotFound()
	for range breakerAttemptsPerLeg + 2 {
		_, err := client.Get(context.Background(), server.URL)
		require.ErrorIs(t, err, ErrSubjectNotFound)
	}
	require.Equal(t, int32(breakerAttemptsPerLeg+2), hits.Load(), "查无此股不算这家故障，每次都照常请求")
}

// 数据源配置文件里没写的项取来源自己写死的默认值；默认值也不完整时退到最保守的一档，不让管线装不起来。
func TestNewFieldHTTPFillsPolicyFromDefaults(t *testing.T) {
	fallback := fieldPolicy(8, 4, 2, 2*time.Second, 3*time.Second)
	require.Equal(t, fallback, marketdata.RateLimitPolicy{}.WithDefaults(fallback))

	partial := marketdata.RateLimitPolicy{RequestsPerSecond: 20, RequestTimeout: time.Second}
	merged := partial.WithDefaults(fallback)
	require.Equal(t, marketdata.RateLimitPolicy{RequestsPerSecond: 20, Burst: 4, MaxConcurrent: 2, Cooldown: 2 * time.Second, RequestTimeout: time.Second}, merged)
	require.NoError(t, merged.Validate())

	// 补默认值只能把参数改得更紧：配置文件把每秒请求数调到 1、突发与并发留空时，不能补成来源默认的 4 和 2。
	tightened := marketdata.RateLimitPolicy{RequestsPerSecond: 1}.WithDefaults(fallback)
	require.Equal(t, marketdata.RateLimitPolicy{RequestsPerSecond: 1, Burst: 1, MaxConcurrent: 1, Cooldown: 2 * time.Second, RequestTimeout: 3 * time.Second}, tightened)
	require.NoError(t, tightened.Validate())
	// 每秒 2.5 次向上取整到 3，默认值比它小就按默认值。
	require.Equal(t, 3, marketdata.RateLimitPolicy{RequestsPerSecond: 2.5}.WithDefaults(fieldPolicy(8, 6, 6, time.Second, time.Second)).Burst)
	require.Equal(t, 2, marketdata.RateLimitPolicy{RequestsPerSecond: 2.5}.WithDefaults(fallback).MaxConcurrent)
	// 配置文件自己写了的值不动，那是运维自己的决定。
	require.Equal(t, 9, marketdata.RateLimitPolicy{RequestsPerSecond: 1, Burst: 9, MaxConcurrent: 9}.WithDefaults(fallback).Burst)

	// 两边都不完整：退到保守的一档，仍能构造出客户端。
	require.NotNil(t, NewFieldHTTP(nil, marketdata.RateLimitPolicy{}, marketdata.RateLimitPolicy{}, 1<<20))
	require.NoError(t, conservativeFieldPolicy.Validate())
}

// 某只标的的 K 线没取到、撤销了它那份附加字段的上下文：这些请求不算共用熔断里这家来源的失败。
// 一个批次里几百只标的共用这一条腿，别人的取消不能把它推向断开。
func TestFieldHTTPItemCancelDoesNotTripSharedBreaker(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
			_, _ = w.Write([]byte("ok"))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()

	client := NewFieldHTTP(server.Client(), fieldPolicy(1000, 10, 1, time.Millisecond, 5*time.Second), marketdata.RateLimitPolicy{}, 1<<20)
	for attempt := range breakerAttemptsPerLeg {
		itemCtx, cancelItem := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := client.Get(itemCtx, server.URL)
			done <- err
		}()
		require.Eventually(t, func() bool { return hits.Load() == int32(attempt+1) }, 5*time.Second, time.Millisecond, "请求要先发出去才算在途")
		cancelItem()
		require.Error(t, <-done)
	}

	// 另一只标的照常请求：到了阈值次取消，这条腿仍然是通的。
	close(release)
	body, err := client.Get(context.Background(), server.URL)
	require.NoError(t, err)
	require.Equal(t, "ok", string(body))
	require.Equal(t, int32(breakerAttemptsPerLeg+1), hits.Load())
}
