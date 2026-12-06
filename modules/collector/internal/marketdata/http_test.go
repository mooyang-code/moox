package marketdata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/stretchr/testify/require"
)

// TestFetchBodyClassifiesStatus 校验统一取数函数把状态码归到行情源的错误类别，并带上结构化状态码：
// 熔断判断按状态码区分 5xx 与 4xx，不再从错误文案里抠。
func TestFetchBodyClassifiesStatus(t *testing.T) {
	cases := []struct {
		status  int
		target  error
		breaker bool
	}{
		{status: http.StatusServiceUnavailable, target: ErrHTTPStatus, breaker: true},
		{status: http.StatusInternalServerError, target: ErrHTTPStatus, breaker: true},
		{status: http.StatusNotFound, target: ErrHTTPStatus, breaker: false},
		{status: http.StatusBadRequest, target: ErrHTTPStatus, breaker: false},
		{status: http.StatusTooManyRequests, target: ErrRateLimited, breaker: true},
	}
	for _, item := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(item.status)
		}))
		body, err := FetchBody(context.Background(), server.Client(), httpclient.Request{URL: server.URL, MaxBody: 1 << 10})
		server.Close()
		require.Nil(t, body)
		require.ErrorIs(t, err, item.target, "状态码 %d", item.status)
		status, ok := HTTPStatus(err)
		require.True(t, ok, "状态码 %d 要能从错误里取出来", item.status)
		require.Equal(t, item.status, status)
		require.Equal(t, item.breaker, isBreakerFailure(err), "状态码 %d 的熔断判断", item.status)
	}
}

// TestHTTPStatusErrorCarriesCode 校验不经 FetchBody 取数的来源（东方财富走 stockquote）也能带上结构化状态码。
func TestHTTPStatusErrorCarriesCode(t *testing.T) {
	err := HTTPStatusError(http.StatusBadGateway)
	require.ErrorIs(t, err, ErrHTTPStatus)
	status, ok := HTTPStatus(err)
	require.True(t, ok)
	require.Equal(t, http.StatusBadGateway, status)
	require.True(t, isBreakerFailure(err))

	notFound := HTTPStatusError(http.StatusNotFound)
	require.False(t, isBreakerFailure(notFound), "404 是这次请求本身的问题，换一家也一样，不计熔断")
}

// TestFetchBodySendsHeadersAndForm 校验请求头可覆盖默认 User-Agent，Form 非空时按表单 POST。
func TestFetchBodySendsHeadersAndForm(t *testing.T) {
	var got *http.Request
	var form url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		got, form = r, r.PostForm
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	body, err := FetchBody(context.Background(), server.Client(), httpclient.Request{
		URL: server.URL, Form: url.Values{"stock": {"600519"}}, MaxBody: 1 << 10,
		Headers: map[string]string{"User-Agent": "browser/1.0", "Referer": "https://example.test/"},
	})
	require.NoError(t, err)
	require.Equal(t, "ok", string(body))
	require.Equal(t, http.MethodPost, got.Method)
	require.Equal(t, "browser/1.0", got.Header.Get("User-Agent"))
	require.Equal(t, "https://example.test/", got.Header.Get("Referer"))
	require.Equal(t, "application/x-www-form-urlencoded; charset=UTF-8", got.Header.Get("Content-Type"))
	require.Equal(t, "600519", form.Get("stock"))

	// 不带 Form 时是 GET，User-Agent 用默认值。
	_, err = FetchBody(context.Background(), server.Client(), httpclient.Request{URL: server.URL, MaxBody: 1 << 10})
	require.NoError(t, err)
	require.Equal(t, http.MethodGet, got.Method)
	require.Equal(t, httpclient.DefaultUserAgent, got.Header.Get("User-Agent"))
}

// TestFetchBodyRejectsOversizedBody 校验响应体超过上限按协议错误处理，不当成连不上。
func TestFetchBodyRejectsOversizedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, 128))
	}))
	defer server.Close()
	_, err := FetchBody(context.Background(), server.Client(), httpclient.Request{URL: server.URL, MaxBody: 16})
	require.ErrorIs(t, err, ErrProtocol)
	require.True(t, errors.Is(err, httpclient.ErrBodyTooLarge))
	require.True(t, isBreakerFailure(err), "协议错误计熔断")
}
