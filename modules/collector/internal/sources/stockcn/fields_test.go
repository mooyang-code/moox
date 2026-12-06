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
		body, found, err := client.Get(context.Background(), server.URL)
		require.NoError(t, err)
		require.True(t, found)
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
	_, _, err := client.Get(context.Background(), server.URL)
	require.ErrorIs(t, err, marketdata.ErrRateLimited)

	started := time.Now()
	_, found, err := client.Get(context.Background(), server.URL)
	require.NoError(t, err)
	require.True(t, found)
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
	for attempt := range breakerAttemptsPerLeg {
		_, _, err := client.Get(context.Background(), server.URL)
		require.ErrorIs(t, err, marketdata.ErrHTTPStatus)
		require.Equal(t, attempt == breakerAttemptsPerLeg-1, client.Broken(), "差一次到阈值时还要继续请求")
	}
	require.Equal(t, int32(breakerAttemptsPerLeg), hits.Load())

	require.True(t, client.Broken(), "连续失败到阈值，这条腿不再请求")
	for range 5 {
		_, _, err := client.Get(context.Background(), server.URL)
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
		_, _, _ = client.Get(context.Background(), server.URL)
	}
	require.False(t, client.Broken())
	require.Equal(t, int32(9), hits.Load())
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
	_, _, err := client.Get(context.Background(), server.URL)
	require.ErrorIs(t, err, marketdata.ErrTimeout)
	require.Less(t, time.Since(started), time.Second)
}

// 404 是“来源没有这个标的”：不报错、不计入熔断；表单 POST、请求头与响应体上限一并校验。
func TestFieldHTTPNotFoundHeadersFormAndMaxBody(t *testing.T) {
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
		WithHeaders(EastMoneyHeaders())

	body, found, err := client.Get(context.Background(), server.URL+"/missing")
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, body)
	require.False(t, client.Broken())
	require.Contains(t, gotAgent, "Mozilla", "东方财富要浏览器 User-Agent")

	_, found, err = client.PostForm(context.Background(), server.URL+"/form", url.Values{"code": {"600519"}})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, http.MethodPost, gotMethod)
	require.Equal(t, "600519", gotForm)

	_, _, err = client.Get(context.Background(), server.URL+"/big")
	require.ErrorIs(t, err, marketdata.ErrProtocol, "响应体超过上限按协议错误处理")
}

// 数据源配置文件里没写的项取来源自己写死的默认值；默认值也不完整时退到最保守的一档，不让管线装不起来。
func TestNewFieldHTTPFillsPolicyFromDefaults(t *testing.T) {
	fallback := fieldPolicy(8, 4, 2, 2*time.Second, 3*time.Second)
	require.Equal(t, fallback, marketdata.RateLimitPolicy{}.WithDefaults(fallback))

	partial := marketdata.RateLimitPolicy{RequestsPerSecond: 20, RequestTimeout: time.Second}
	merged := partial.WithDefaults(fallback)
	require.Equal(t, marketdata.RateLimitPolicy{RequestsPerSecond: 20, Burst: 4, MaxConcurrent: 2, Cooldown: 2 * time.Second, RequestTimeout: time.Second}, merged)
	require.NoError(t, merged.Validate())

	// 两边都不完整：退到保守的一档，仍能构造出客户端。
	require.NotNil(t, NewFieldHTTP(nil, marketdata.RateLimitPolicy{}, marketdata.RateLimitPolicy{}, 1<<20))
	require.NoError(t, conservativeFieldPolicy.Validate())
}
