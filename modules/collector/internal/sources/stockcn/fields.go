package stockcn

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/packages/stockquote"
)

// FieldSymbol 返回附加字段来源用的沪深股票代码（sh600519、sz000001）；北交所和无法识别的标的返回 false，按“没有值”处理。
func FieldSymbol(subjectID string) (string, bool) {
	symbol, err := ProviderSymbol(subjectID)
	if err != nil || symbol[:2] == "bj" {
		return "", false
	}
	return symbol, true
}

// AnyFieldSymbol 报告这一批里有没有本来源能取的沪深股票。全市场一份的来源据此决定要不要取数：
// 整批都是北交所或认不出的标的时一次请求都不发（补采一块只有一只标的，否则每块都白取一次全市场数据）。
func AnyFieldSymbol(subjectIDs []string) bool {
	for _, id := range subjectIDs {
		if _, ok := FieldSymbol(id); ok {
			return true
		}
	}
	return false
}

// DayKeys 返回 [start, end) 覆盖的各个 UTC 零点（A 股日线的行键是交易日期的 UTC 零点）。
// 非交易日也在其中：那些键上没有 K 线，值不会被用到。
func DayKeys(start, end time.Time) []time.Time {
	var keys []time.Time
	for day := start.UTC().Truncate(24 * time.Hour); day.Before(end); day = day.Add(24 * time.Hour) {
		keys = append(keys, day)
	}
	return keys
}

// DateInt 把日期写成 yyyymmdd 整数，用来比较先后。
func DateInt(day time.Time) int {
	day = day.UTC()
	return day.Year()*10000 + int(day.Month())*100 + day.Day()
}

// breakerAttemptsPerLeg 是一条取数腿（一个来源，或它一个备源主机）在一个批次里连续失败多少次之后不再请求：
// 口径与单一来源的 K 线一致（每源尝试次数 × 并发），一次抖动正好打在全部在途请求上也不会误判。
const breakerAttemptsPerLeg = 3

// conservativeFieldPolicy 是限速参数不合法时的兜底（来源自己写死的默认值不完整属于编码错误）：
// 退到最保守的一档，别让整条管线装不起来。
var conservativeFieldPolicy = marketdata.RateLimitPolicy{
	RequestsPerSecond: 1, Burst: 1, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: 10 * time.Second,
}

// FieldHTTP 是附加字段来源共用的取数客户端，与 K 线走同一套限流、熔断：
//   - 每次请求过 marketdata.FeedGuard：按数据源配置文件里的参数排队（每秒请求数、突发、并发、单次超时），
//     被行情源限流（429）后整条腿进入冷却；
//   - 每次请求计入 marketdata.InvocationBreaker：连续失败到阈值后，本批次这条腿不再发请求，直接返回上一次的错误，
//     不让后面几百只标的各等一次超时；中间成功一次就重新开始数。
//
// 一个 FieldHTTP 就是一条腿：来源每次调用（一个采集批次或一个补采分块）新建一份，主源与备源各用一份，各算各的。
type FieldHTTP struct {
	client  *http.Client
	guard   *marketdata.FeedGuard
	breaker *marketdata.InvocationBreakerSession
	maxBody int64
	headers map[string]string
	// subjectNotFound 为真时 404 按“来源没有这只标的”处理（见 WithSubjectNotFound）。
	subjectNotFound bool
}

// ErrSubjectNotFound 表示来源没有这只标的（只有声明了 WithSubjectNotFound 的来源会返回它）：按“没有值”处理，不是故障。
var ErrSubjectNotFound = errors.New("来源没有这只标的")

// NewFieldHTTP 构造取数客户端；policy 里没配的项取 fallback，maxBody 是响应体的大小上限。
func NewFieldHTTP(client *http.Client, policy, fallback marketdata.RateLimitPolicy, maxBody int64) *FieldHTTP {
	policy = policy.WithDefaults(fallback)
	if policy.Validate() != nil {
		policy = conservativeFieldPolicy
	}
	if client == nil {
		client = &http.Client{}
	}
	// policy 上面已经校验过，NewFeedGuard 只会因为参数不合法失败。
	guard, _ := marketdata.NewFeedGuard(policy, nil, nil)
	return &FieldHTTP{
		client: client, guard: guard, maxBody: maxBody,
		breaker: marketdata.NewInvocationBreaker(breakerAttemptsPerLeg * policy.MaxConcurrent).NewSession(),
	}
}

// WithHeaders 设置每次请求都带的请求头（覆盖默认的 User-Agent）：有的来源只对浏览器的请求头返回数据。
func (h *FieldHTTP) WithHeaders(headers map[string]string) *FieldHTTP {
	h.headers = headers
	return h
}

// WithSubjectNotFound 声明这个来源的接口地址里带标的代码（新浪的复权因子、公告页、股本变动历史页）：
// 404 是“来源没有这只股票”（新上市、退市常见），返回 ErrSubjectNotFound 且不算这家故障，
// 由来源自己决定这只标的是留空（复权因子）还是报错（公告、历史股本不能当成没有值写出去）。
// 地址固定、代码在参数里的来源不要用它：那种 404 说明接口本身不可用，要计入熔断。
func (h *FieldHTTP) WithSubjectNotFound() *FieldHTTP {
	h.subjectNotFound = true
	return h
}

// Get 发一次 GET。非 2xx、超时、响应体不完整都返回错误（404 见 WithSubjectNotFound）。
func (h *FieldHTTP) Get(ctx context.Context, rawURL string) ([]byte, error) {
	return h.do(ctx, httpclient.Request{URL: rawURL, Headers: h.headers, MaxBody: h.maxBody})
}

// PostForm 发一次 application/x-www-form-urlencoded POST；状态码、超时与大小上限处理与 Get 一致。
func (h *FieldHTTP) PostForm(ctx context.Context, rawURL string, form url.Values) ([]byte, error) {
	return h.do(ctx, httpclient.Request{URL: rawURL, Form: form, Headers: h.headers, MaxBody: h.maxBody})
}

// breakerLeg 是熔断里这条腿的名字；一个 FieldHTTP 只有一条腿，取个固定名字即可。
const breakerLeg = "field"

func (h *FieldHTTP) do(ctx context.Context, req httpclient.Request) ([]byte, error) {
	if !h.breaker.Admit(ctx, breakerLeg) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		last := h.breaker.LastError(breakerLeg)
		if last == nil {
			last = marketdata.ErrTimeout
		}
		return nil, fmt.Errorf("本批次这个来源已连续失败，不再请求：%w", last)
	}
	var body []byte
	err := h.guard.Do(ctx, func(requestCtx context.Context) error {
		var fetchErr error
		body, fetchErr = marketdata.FetchBody(requestCtx, h.client, req)
		return fetchErr
	})
	if status, ok := marketdata.HTTPStatus(err); ok && status == http.StatusNotFound && h.subjectNotFound {
		// 对方明确答了“没有这只标的”，这家是活的：清零连续失败，按没有值处理。
		h.breaker.Observe(ctx, breakerLeg, nil)
		return nil, ErrSubjectNotFound
	}
	h.breaker.ObserveFailure(ctx, breakerLeg, err)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// EastMoneyHeaders 是东方财富接口要的请求头：它只对浏览器的 User-Agent 和来自行情页的 Referer 稳定返回数据。
func EastMoneyHeaders() map[string]string {
	return map[string]string{"User-Agent": stockquote.BrowserUserAgent, "Referer": "https://quote.eastmoney.com/", "Accept": "*/*"}
}

// SinaHeaders 是新浪财经接口用的浏览器请求头。
func SinaHeaders() map[string]string {
	return map[string]string{"User-Agent": stockquote.BrowserUserAgent, "Referer": "https://vip.stock.finance.sina.com.cn/", "Accept": "*/*"}
}
