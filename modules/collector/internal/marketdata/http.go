package marketdata

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
)

// FetchBody 用 client 向行情源发一次 HTTP 请求并读回响应体，错误归到行情源的错误类别：
// 429 → ErrRateLimited；其余非 2xx → ErrHTTPStatus（带结构化状态码，用 HTTPStatus 取）；网络错误与超时 → ErrTimeout；
// 读取失败、响应体超限 → ErrProtocol。调用方取消与截止时间原样返回，不归类。
//
// 全部 HTTP 行情源的取数都走这里：请求头、响应体上限、状态码判断与请求阶段跟踪只有 httpclient.Fetch 一份实现。
func FetchBody(ctx context.Context, client *http.Client, req httpclient.Request) ([]byte, error) {
	body, err := httpclient.Fetch(ctx, client, req)
	if err == nil {
		return body, nil
	}
	if ctx.Err() != nil {
		// 调用方取消或整批截止：原样返回，上层据此停下，不算这家行情源的故障。
		return nil, err
	}
	var statusErr *httpclient.StatusError
	switch {
	case errors.As(err, &statusErr):
		if statusErr.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("%w: %w", ErrRateLimited, statusErr)
		}
		return nil, fmt.Errorf("%w: %w", ErrHTTPStatus, statusErr)
	case errors.Is(err, httpclient.ErrBodyTooLarge):
		return nil, fmt.Errorf("%w: %w", ErrProtocol, err)
	case errors.Is(err, httpclient.ErrReadBody):
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, fmt.Errorf("%w: %v", ErrTimeout, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrProtocol, err)
	default:
		// 网络错误、单次请求超时、建连被拒、被对端断开：对取数来说都是"这家这次拿不到"。
		return nil, fmt.Errorf("%w: %v", ErrTimeout, err)
	}
}

// HTTPStatusError 构造带结构化状态码的 ErrHTTPStatus 错误，给不是经 FetchBody 取数的来源用（例如经 stockquote 取数的东方财富）。
func HTTPStatusError(status int) error {
	return fmt.Errorf("%w: %w", ErrHTTPStatus, &httpclient.StatusError{StatusCode: status})
}

// HTTPStatus 返回错误里的 HTTP 状态码；错误里没有状态码时返回 false。
func HTTPStatus(err error) (int, bool) {
	var statusErr *httpclient.StatusError
	if errors.As(err, &statusErr) {
		return statusErr.StatusCode, true
	}
	return 0, false
}
