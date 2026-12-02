package stockquote

import (
	"errors"
	"fmt"
	"net/http"
)

// 上游错误的类别。调用方按 errors.Is 判断，再映射成自己的错误类型。
var (
	// ErrProtocol 表示响应格式不对或不完整（翻页对不上总数等）。
	ErrProtocol = errors.New("stockquote: 上游响应格式不对")
	// ErrTimeout 表示请求没有得到响应（超时、连接失败）。
	ErrTimeout = errors.New("stockquote: 上游请求超时或连接失败")
	// ErrRateLimited 表示上游限流（HTTP 429）。
	ErrRateLimited = errors.New("stockquote: 上游限流")
	// ErrHTTPStatus 表示上游返回了错误的 HTTP 状态码。
	ErrHTTPStatus = errors.New("stockquote: 上游返回错误状态码")
	// ErrNoDailyClose 表示上游没有早于指定日期的历史不复权日线（例如新股首日或接口返回空）。
	ErrNoDailyClose = errors.New("stockquote: 没有早于当日的历史日线")
)

// HTTPStatusError 带着上游的 HTTP 状态码，errors.Is(err, ErrHTTPStatus) 为真。
type HTTPStatusError struct{ Status int }

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("%v: status=%d", ErrHTTPStatus, e.Status)
}
func (e *HTTPStatusError) Unwrap() error { return ErrHTTPStatus }

func statusError(status int) error {
	switch {
	case status == http.StatusTooManyRequests:
		return ErrRateLimited
	case status >= 400:
		return &HTTPStatusError{Status: status}
	}
	return nil
}
