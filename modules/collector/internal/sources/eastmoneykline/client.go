// Package eastmoneykline 是东方财富 K 线接口（push2his 的 /api/qt/stock/kline/get）的共用代码：请求拼装、请求头、
// 返回解析、收盘标签换开盘键。各市场的东方财富数据源只给出自己的部分：标的 ID 怎么换成 secid、成交量倍数、
// 时间标签的时区、支持的周期；限速与单次根数由各自的数据源配置给出。
package eastmoneykline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/packages/stockquote"
)

const (
	// Host 是 K 线接口的域名：5m K 线只在 push2his 有数据（push2 返回空列表），1m 两边一致，K 线统一走 push2his。
	Host = "push2his.eastmoney.com"
	// DefaultMaxBarsPerRequest 是数据源配置没写单次根数时的取值。
	DefaultMaxBarsPerRequest = 1205

	defaultEndpoint = "/api/qt/stock/kline/get"
	// minuteLayout 是日内 K 线的时间标签格式（2026-11-04 09:35）。
	minuteLayout = "2006-01-02 15:04"
	// maxIdleConnsPerHost 不小于各市场 rate_limit.max_concurrent（现为 16）：Go 默认每个域名只留 2 条空闲连接，
	// 一波并发请求结束后多出的连接被关掉，后面的请求和重试又要新建。东方财富从南京出口新建连接时断开 40%～70%，
	// 复用连接只有 2%～4%（2026-11-12 港股实测）。
	maxIdleConnsPerHost = 32
	// rotateAfterFailures 是当前域名连续多少次网络错误（中间没有一次成功）才换下一个域名：部分请求被断开时成功与失败
	// 交替出现，计数清零、不换，已经建好的连接继续复用（换域名就要在新域名上重新建连接，而被断开的正是新建连接）；
	// 整个域名都不通时，两只标的各试 3 次都失败就换。
	rotateAfterFailures = 6
)

// defaultHosts 是没配地址时轮换使用的域名：push2his 与它的两个编号子域名。三者是同一个接口，经 trafficmanager 调度到
// 不同的后端（东方财富网页自己也随机挑编号子域名取行情）；2026-11-12 开发机出口被 push2his 限流时，33、72 两个仍可用。
// 当前域名连续网络错误（连接被断开、EOF、重置、拨号失败、超时）达到 rotateAfterFailures 次就换下一个，之后的请求留在新域名上。
var defaultHosts = []string{Host, "33." + Host, "72." + Host}

// NewHTTPClient 返回东方财富数据源默认用的 HTTP 客户端：独立的连接池，空闲连接数见 maxIdleConnsPerHost。
func NewHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = maxIdleConnsPerHost
	transport.MaxIdleConns = max(transport.MaxIdleConns, maxIdleConnsPerHost*len(defaultHosts))
	return &http.Client{Timeout: timeout, Transport: transport}
}

// klt 是 K 线接口的 klt 参数：日内是周期分钟数，日线是 101。
var klt = map[marketdata.Frequency]string{
	marketdata.FrequencyMinute: "1",
	marketdata.Frequency5Min:   "5",
	marketdata.FrequencyHour:   "60",
	marketdata.FrequencyDay:    "101",
}

// DefaultRateLimit 是数据源配置没写限速时的取值。
func DefaultRateLimit() marketdata.RateLimitPolicy {
	return marketdata.RateLimitPolicy{RequestsPerSecond: 5, Burst: 2, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: 5 * time.Second}
}

// Config 的前一半来自数据源配置（地址、source_id、单次根数、可选独立限流器），后一半是市场自己的部分。
type Config struct {
	// BaseURL、Endpoint 为空时用 push2his 的 K 线接口，并在网络错误时轮换编号子域名（见 defaultHosts）；
	// 配了 BaseURL 就只用它；BaseURL 为空且 BaseURLs 非空时在 BaseURLs 之间轮换与按主机隔离冷却。
	BaseURL  string
	BaseURLs []string
	Endpoint string
	// ProviderID、SourceID 写进归一化后的每一根。
	ProviderID string
	SourceID   string
	HTTPClient *http.Client
	Now        func() time.Time
	// MaxBarsPerRequest 是按区间取时请求的根数（上游带 beg 时忽略它，返回区间内全部根）。
	MaxBarsPerRequest int
	// Limiter 非空时（如 collector-stream 常驻 local 模式或显式注入），每次请求经过独立的令牌桶、并发控制与按目标主机隔离冷却；
	// 为空时（如 SCF 无状态模式）保持无状态，仅由外层单次调用的 FeedGuard 控制。
	Limiter *Limiter

	// Frequencies 是这个市场支持的周期，其余的不发请求直接拒绝。
	Frequencies []string
	// SecID 把请求里的标的换成接口的 secid（A 股 600000.XSHG → 1.600000，港股 00700.XHKG → 116.00700）。
	SecID func(req marketdata.KlineRequest) (string, error)
	// VolumeMultiplier 把上游的成交量换成股：A 股的单位是手，乘 100；港股已经是股，乘 1。
	VolumeMultiplier float64
	// Location 是时间标签的时区。日内标签是收盘时刻。
	Location *time.Location
	// DailyClose 是日线的上游时间戳：交易日当地零点之后多久收盘（A 股 15 小时）。不取日线的市场不用写。
	DailyClose time.Duration
}

// Client 按请求取一只标的的一段 K 线。
type Client struct {
	cfg Config
	// baseURLs 是轮换使用的地址；current 是当前用的那个的序号；failures 是当前地址连续网络错误的次数，成功一次清零，
	// 达到 rotateAfterFailures 时前进一位并清零（并发的失败只前进一次）。
	baseURLs []string
	current  atomic.Uint32
	failures atomic.Int32
}

func New(cfg Config) *Client {
	var baseURLs []string
	switch {
	case strings.TrimSpace(cfg.BaseURL) != "":
		baseURLs = []string{strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")}
	case len(cfg.BaseURLs) > 0:
		for _, item := range cfg.BaseURLs {
			if trimmed := strings.TrimRight(strings.TrimSpace(item), "/"); trimmed != "" {
				baseURLs = append(baseURLs, trimmed)
			}
		}
	}
	if len(baseURLs) == 0 {
		for _, host := range defaultHosts {
			baseURLs = append(baseURLs, "https://"+host)
		}
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = defaultEndpoint
	}
	cfg.SourceID = strings.ToLower(strings.TrimSpace(cfg.SourceID))
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxBarsPerRequest <= 0 {
		cfg.MaxBarsPerRequest = DefaultMaxBarsPerRequest
	}
	return &Client{cfg: cfg, baseURLs: baseURLs}
}

// Limiter 返回客户端绑定的独立限流器（无状态模式下为 nil）。
func (c *Client) Limiter() *Limiter { return c.cfg.Limiter }

// SourceID 返回规范化后的 source_id。
func (c *Client) SourceID() string { return c.cfg.SourceID }

// MaxBarsPerRequest 返回按区间取时请求的根数。
func (c *Client) MaxBarsPerRequest() int { return c.cfg.MaxBarsPerRequest }

type response struct {
	Data struct {
		Klines []string `json:"klines"`
	} `json:"data"`
}

// FetchKlines 取一段 K 线，只返回已经收盘的根。
//
// 请求带起止时刻时按 beg、end 两个日期取整天（上游忽略 lmt，返回区间内的全部根），不按时刻截取：定时采集只要目标那一根，
// 也是取当天整天，由流水线按开始时刻挑出来。所以新一根还没出现时（冷门股在边界后一分多钟里，刚收盘那根仍是最后一根）
// 照样取得到目标那根。不带起止时刻时取 end 之前最近 Limit 根。beg、end 是请求起止时刻的 UTC 日期（见 utcDateRange）。
//
// 任何一根解析或校验失败，整次请求失败，不会只丢掉那一根。
func (c *Client) FetchKlines(ctx context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	frequency, _ := req.FrequencyValue() // Validate 已校验
	kltValue, ok := klt[frequency]
	if !ok || !slices.Contains(c.cfg.Frequencies, string(frequency)) {
		return nil, fmt.Errorf("%w: %s 不支持 %s", marketdata.ErrUnsupportedFrequency, c.cfg.ProviderID, req.Frequency)
	}
	secid, err := c.cfg.SecID(req)
	if err != nil {
		return nil, err
	}
	begDate, endDate := utcDateRange(req)
	requestLimit := req.Limit
	rangeRequest := !req.StartTime.IsZero() || !req.EndTime.IsZero()
	if rangeRequest {
		requestLimit = c.cfg.MaxBarsPerRequest
	}
	// 带 beg 时上游忽略 lmt、返回 [beg, end] 内的全部 K 线；不带 beg 时只取 end 之前最近 lmt 根。
	query := "secid=" + url.QueryEscape(secid) + "&klt=" + kltValue + "&fqt=0"
	if begDate != "" {
		query += "&beg=" + url.QueryEscape(begDate)
	}
	query += "&end=" + url.QueryEscape(endDate) + "&lmt=" + strconv.Itoa(requestLimit) +
		"&fields1=f1,f2,f3,f4,f5,f6,f7,f8,f9,f10,f11,f12,f13" +
		"&fields2=f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61"
	body, err := c.get(ctx, c.cfg.Endpoint+"?"+query)
	if err != nil {
		return nil, err
	}
	var payload response
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrProtocol, err)
	}
	lines := payload.Data.Klines
	if !rangeRequest && len(lines) > req.Limit {
		lines = lines[len(lines)-req.Limit:]
	}
	rows := make([]marketdata.NormalizedKline, 0, len(lines))
	now := c.cfg.Now().UTC()
	for _, line := range lines {
		row, err := c.normalize(req, frequency, line, now)
		if err != nil {
			return nil, err
		}
		if !now.Before(row.BarEnd) {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil, marketdata.ErrNoClosedBar
	}
	return rows, nil
}

// get 向当前地址发一次请求并读回响应体。请求记进上下文里的 Trace（阶段耗时、新建还是复用连接、对端地址）；
// 网络错误计入当前地址的连续失败（见 networkFailure），收到响应（含状态码错误，说明连接是通的）清零。
// 绑定了独立 Limiter 时，按目标主机隔离冷却：当前主机冷却中则尝试其余未冷却候选地址，全部冷却中则不发网络请求、立即返回可回落分类错误。
func (c *Client) get(ctx context.Context, pathAndQuery string) ([]byte, error) {
	if c.cfg.Limiter == nil {
		index := c.current.Load()
		baseURL := c.baseURLs[int(index)%len(c.baseURLs)]
		return c.doFetch(ctx, index, baseURL, pathAndQuery)
	}

	startIdx := c.current.Load()
	var firstCoolingErr error
	for step := 0; step < len(c.baseURLs); step++ {
		index := startIdx + uint32(step)
		baseURL := c.baseURLs[int(index)%len(c.baseURLs)]
		release, err := c.cfg.Limiter.Acquire(ctx, hostOfBaseURL(baseURL))
		if err != nil {
			if errors.Is(err, ErrCoolingDown) {
				if firstCoolingErr == nil {
					firstCoolingErr = err
				}
				continue
			}
			if errors.Is(err, marketdata.ErrRateLimited) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %v", marketdata.ErrTimeout, err)
		}
		if step > 0 {
			if c.current.CompareAndSwap(startIdx, index) {
				c.failures.Store(0)
			}
		}
		outcome := Outcome{Kind: OutcomeNeutral}
		defer func() { release(outcome) }()
		// 单次网络请求超时仅从 Acquire 拿到并发槽与令牌之后开始计时，避免将本地限流排队耗时算入 3 秒单次超时。
		reqCtx := ctx
		var cancel context.CancelFunc
		reqTimeout, hasReqTimeout := marketdata.SelfManagedRequestTimeoutFromContext(ctx)
		if hasReqTimeout && reqTimeout > 0 {
			reqCtx, cancel = context.WithTimeout(ctx, reqTimeout)
			defer cancel()
		}
		callStart := time.Now()
		body, fetchErr := c.doFetch(reqCtx, index, baseURL, pathAndQuery)
		if hasReqTimeout && errors.Is(fetchErr, context.DeadlineExceeded) && ctx.Err() == nil {
			fetchErr = fmt.Errorf("%w: request timeout after %s", marketdata.ErrTimeout, reqTimeout)
		}
		outcome = classifyLimiterOutcome(reqCtx, time.Since(callStart), fetchErr)
		return body, fetchErr
	}
	return nil, firstCoolingErr
}

func (c *Client) doFetch(ctx context.Context, index uint32, baseURL, pathAndQuery string) ([]byte, error) {
	body, err := marketdata.FetchBody(ctx, c.cfg.HTTPClient, httpclient.Request{
		URL: baseURL + pathAndQuery, MaxBody: 4 << 20,
		Headers: map[string]string{"User-Agent": stockquote.BrowserUserAgent, "Accept": "*/*", "Referer": "https://quote.eastmoney.com/"},
	})
	if err != nil {
		if _, responded := marketdata.HTTPStatus(err); responded {
			// 收到了响应（含状态码错误）说明连接是通的。
			c.failures.Store(0)
		} else {
			c.networkFailure(ctx, index)
		}
		return nil, err
	}
	c.failures.Store(0)
	return body, nil
}

func classifyLimiterOutcome(ctx context.Context, elapsed time.Duration, err error) Outcome {
	if err == nil {
		return Outcome{Kind: OutcomeSuccess}
	}
	var statusErr *httpclient.StatusError
	if errors.As(err, &statusErr) {
		switch {
		case statusErr.StatusCode == http.StatusTooManyRequests || statusErr.StatusCode == http.StatusForbidden:
			return Outcome{Kind: OutcomeThrottled, Status: statusErr.StatusCode, RetryAfter: statusErr.RetryAfter}
		case statusErr.StatusCode >= 500:
			return Outcome{Kind: OutcomeNeutral, Status: statusErr.StatusCode}
		default:
			return Outcome{Kind: OutcomeSuccess, Status: statusErr.StatusCode}
		}
	}
	if errors.Is(err, httpclient.ErrBodyTooLarge) {
		return Outcome{Kind: OutcomeSuccess}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return Outcome{Kind: OutcomeNeutral}
	}
	// 调用方批次预算在极短时间内（< minProbeBudget）即告耗尽，不代表东财主机卡死，按中性处理以免误把探测主机推入翻倍冷却。
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && elapsed < minProbeBudget {
		return Outcome{Kind: OutcomeNeutral}
	}
	return Outcome{Kind: OutcomeTransportFailure}
}

// networkFailure 记一次网络错误（超时也算：后端卡住时留在原地址只会一直卡住）。调用方取消不算；出错时用的已经不是
// 当前地址（别的请求刚换过）也不算。当前地址连续失败达到 rotateAfterFailures 次就换下一个，并发的几次失败只换一次。
func (c *Client) networkFailure(ctx context.Context, failed uint32) {
	if len(c.baseURLs) < 2 || errors.Is(ctx.Err(), context.Canceled) || c.current.Load() != failed {
		return
	}
	if c.failures.Add(1) >= rotateAfterFailures && c.current.CompareAndSwap(failed, failed+1) {
		c.failures.Store(0)
	}
}

// utcDateRange 是日期区间规则：beg 取请求起点的 UTC 日期（没有起点就不带），end 取请求终点的 UTC 日期，
// 没有终点时取请求时刻的日期，都没有时取一个远期日期。
func utcDateRange(req marketdata.KlineRequest) (beg, end string) {
	end = "20500101"
	if !req.EndTime.IsZero() {
		end = req.EndTime.UTC().Format("20060102")
	} else if !req.Now.IsZero() {
		end = req.Now.UTC().Format("20060102")
	}
	if !req.StartTime.IsZero() {
		beg = req.StartTime.UTC().Format("20060102")
	}
	return beg, end
}

// normalize 把返回里的一行（时间标签,开,收,高,低,成交量,成交额,…）归一化成一根 K 线。
// 日内的标签是收盘时刻，键是它减去一个周期；日线的标签是交易日期，键是这一天的 UTC 零点（与 barclock 的 1d 键一致）。
func (c *Client) normalize(req marketdata.KlineRequest, frequency marketdata.Frequency, line string, fetchedAt time.Time) (marketdata.NormalizedKline, error) {
	fields := strings.Split(line, ",")
	if len(fields) < 7 {
		return marketdata.NormalizedKline{}, fmt.Errorf("%w: %s 的 K 线少于 7 列", marketdata.ErrProtocol, c.cfg.ProviderID)
	}
	var values [6]float64 // 开、收、高、低、成交量、成交额
	for index := range values {
		value, err := strconv.ParseFloat(strings.TrimSpace(fields[index+1]), 64)
		if err != nil {
			return marketdata.NormalizedKline{}, fmt.Errorf("%w: K 线第 %d 列 %q 不是数字", marketdata.ErrProtocol, index+2, fields[index+1])
		}
		values[index] = value
	}
	label := strings.TrimSpace(fields[0])
	var barStart, barEnd, providerTime time.Time
	if frequency == marketdata.FrequencyDay {
		day, err := time.Parse(time.DateOnly, label)
		if err != nil {
			return marketdata.NormalizedKline{}, fmt.Errorf("%w: 日线的时间标签 %q 不是日期", marketdata.ErrProtocol, fields[0])
		}
		barStart, barEnd = day, marketdata.FrequencyDay.BarEnd(day)
		providerTime = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, c.cfg.Location).Add(c.cfg.DailyClose).UTC()
	} else {
		closeAt, err := time.ParseInLocation(minuteLayout, label, c.cfg.Location)
		if err != nil {
			return marketdata.NormalizedKline{}, fmt.Errorf("%w: 日内 K 线的时间标签 %q 无效", marketdata.ErrProtocol, fields[0])
		}
		barEnd = closeAt.UTC()
		barStart = barEnd.Add(-frequency.Duration())
		providerTime = barEnd
	}
	row := marketdata.NormalizedKline{
		SubjectID:         req.SubjectID,
		ProviderID:        c.cfg.ProviderID,
		SourceID:          c.cfg.SourceID,
		ProviderSymbol:    req.ProviderSymbol,
		Frequency:         string(frequency),
		BarStart:          barStart,
		BarEnd:            barEnd,
		Open:              values[0],
		High:              values[2],
		Low:               values[3],
		Close:             values[1],
		Volume:            values[4] * c.cfg.VolumeMultiplier,
		Amount:            values[5],
		ProviderTimestamp: providerTime,
		FetchedAt:         fetchedAt,
		RequestID:         req.RequestID,
	}
	if err := marketdata.ValidateNormalizedKline(row); err != nil {
		return marketdata.NormalizedKline{}, err
	}
	return row, nil
}
