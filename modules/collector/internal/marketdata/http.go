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
// 读取失败、响应体超限 → ErrProtocol。调用方取消也归到 ErrTimeout（与各来源原先的写法一致）；
// 要区分“是不是调用方自己停了”的地方自己看 ctx.Err()。
//
// 股票与附加字段这类直读响应体的 HTTP 行情源统一走这里：请求头、响应体上限、状态码判断与请求阶段跟踪
// 只有 httpclient.Fetch 一份实现。币安、OKX 不走这里，它们用 httpclient.HTTPClient 把响应 JSON 直接解到结构体；
// 东方财富的标的列表走 packages/stockquote，它有自己的一套错误类别，由来源翻译成这里的类别。
func FetchBody(ctx context.Context, client *http.Client, req httpclient.Request) ([]byte, error) {
	body, err := httpclient.Fetch(ctx, client, req)
	if err == nil {
		return body, nil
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
