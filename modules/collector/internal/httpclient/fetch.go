package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DefaultUserAgent 是行情源请求默认带的 User-Agent；要浏览器请求头的来源（东方财富、新浪、巨潮）用 Headers 覆盖。
const DefaultUserAgent = "moox-collector/1.0"

var (
	// ErrBodyTooLarge 表示响应体超过 Request.MaxBody。
	ErrBodyTooLarge = errors.New("响应体超过上限")
	// ErrReadBody 表示响应头已经收到、读响应体时出错（连接中断、内容被截断）：是协议层的问题，不是连不上。
	ErrReadBody = errors.New("读取响应体失败")
)

// Request 是向行情源发一次 HTTP 请求的参数。
type Request struct {
	// URL 是完整地址（含 query）。
	URL string
	// Form 非空时按 application/x-www-form-urlencoded 发 POST，否则发 GET。
	Form url.Values
	// Headers 是这次请求额外带的请求头，可覆盖默认的 User-Agent。
	Headers map[string]string
	// MaxBody 是响应体的字节上限，必填。
	MaxBody int64
}

// Fetch 用 client 发一次请求并读回响应体：请求头、响应体上限、状态码判断、请求阶段跟踪只有这一份实现。
// 股票与附加字段这类直读响应体的 HTTP 行情源都走这里（经 marketdata.FetchBody 归错）。
// 超时、重试、出口代理仍由调用方给的 client 与 ctx 决定。
//
// 状态码不是 2xx 时返回 *StatusError（结构化状态码，调用方据此区分 404、429 与 5xx），不读响应体；
// 响应体超过 MaxBody 时返回 ErrBodyTooLarge。Go 的 HTTP 客户端默认带 Accept-Encoding: gzip 并自动解压，这里不手工设置。
func Fetch(ctx context.Context, client *http.Client, req Request) (body []byte, err error) {
	if client == nil {
		return nil, fmt.Errorf("HTTP 客户端没有初始化")
	}
	if req.MaxBody <= 0 {
		return nil, fmt.Errorf("请求 %s 没有给响应体上限", req.URL)
	}
	parsed, err := url.Parse(req.URL)
	if err != nil {
		return nil, err
	}
	method, payload, contentType := http.MethodGet, "", ""
	if req.Form != nil {
		method, payload, contentType = http.MethodPost, req.Form.Encode(), "application/x-www-form-urlencoded; charset=UTF-8"
	}
	var bodyReader io.Reader
	if payload != "" {
		bodyReader = strings.NewReader(payload)
	}
	// 请求的 DNS、建连、TLS 与首字节耗时记进上下文里的 Trace（调用方用 WithTrace 挂上才记）。
	ctx, finish := TraceRequest(ctx, parsed.Host)
	httpReq, err := http.NewRequestWithContext(ctx, method, req.URL, bodyReader)
	if err != nil {
		finish(nil, err)
		return nil, err
	}
	httpReq.Header.Set("User-Agent", DefaultUserAgent)
	for name, value := range req.Headers {
		httpReq.Header.Set(name, value)
	}
	if contentType != "" {
		httpReq.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		finish(nil, err)
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		statusErr := &StatusError{StatusCode: resp.StatusCode, RetryAfter: retryAfterOf(resp.Header)}
		finish(resp, statusErr)
		return nil, statusErr
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, req.MaxBody+1))
	finish(resp, err)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReadBody, err)
	}
	if int64(len(body)) > req.MaxBody {
		return nil, fmt.Errorf("%w %d 字节", ErrBodyTooLarge, req.MaxBody)
	}
	return body, nil
}
