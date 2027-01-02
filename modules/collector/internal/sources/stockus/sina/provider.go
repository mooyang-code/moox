// Package sina 实现新浪美股 5m K 线数据源（source_id = "stockus_sina_http"），供单机「极速体验」本地拉取使用。
//
// 协议与实测口径：
//   - 仅请求分钟线原始接口 US_MinKService.getMinK?symbol=<CODE>&type=5（必须携带 Referer: https://finance.sina.com.cn），
//     严禁调用 CODE_qfq.js 前复权接口；
//   - 接口固定返回最新至多 1023 根 5m K 线，无翻页参数：跨越 3 月美东春令入夏令时（少 1 小时）时，17 天（408 绝对小时）最多可横跨
//     14 个交易日约 1025～1027 根越过 1023 截断；收紧为 16 天（384 小时）后跨春令 DST 最多约 949 根，预留 70+ 根余量给盘中未收盘桶、
//     半日市脏尾与排队延迟，因此声明 SupportsArbitraryRange = false、MaxBarsPerRequest = 1023、MaxLookback = 16 天；
//   - 返回字段 d 为美东（America/New_York）收盘时刻标签（常规日 09:35:00..16:00:00 共 78 根，半日市 09:35:00..13:00:00 共 42 根），
//     先按 America/New_York 解析处理夏令时/冬令时切换，再转 UTC 减去 5m 得到开盘时刻 BarStart；
//   - 返回原始不复权 o/h/l/c/v 与原生真实美元成交额 a（AmountEstimated = false），合法盘中零成交根（v=0, a=0）原样保留；
//   - 半日市收市后上游偶有脏尾（如 2026-12-24 13:05:00），统一经 barclock.BucketAt 与已收盘条件（barEnd <= now）过滤。
package sina

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
)

const (
	providerID = "sina"
	// DefaultSourceID 是行情源目录与单机覆盖路由中登记的美股新浪数据源标识。
	DefaultSourceID = "stockus_sina_http"

	marketID       = "stockus"
	exchangeNasdaq = "XNAS"
	exchangeNYSE   = "XNYS"
	exchangeOther  = "XASE"

	// Host 是新浪美股分钟线接口域名。
	Host            = "stock.finance.sina.com.cn"
	defaultBase     = "https://" + Host
	defaultCallback = "var moox_mink="
	defaultEndpoint = "/usstock/api/jsonp_v2.php/var%20moox_mink=/US_MinKService.getMinK"
	refererHeader   = "https://finance.sina.com.cn"
	userAgent       = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"

	// MaxLookback 是新浪美股 5m 单页 1023 根在跨越美东春令入夏令时（少 1 小时）下仍可完整覆盖的自然日回看上限（16 天最多约 949 根 ≤ 1023）。
	MaxLookback = 16 * 24 * time.Hour
	// MaxBarsPerRequest 是接口单次固定返回的最多 K 线根数。
	MaxBarsPerRequest = 1023

	defaultRequestTimeout = 10 * time.Second
	httpTimeout           = 30 * time.Second
	maxBody               = 4 << 20
)

var klineFrequency = marketdata.Frequency5Min

var defaultRateLimit = marketdata.RateLimitPolicy{
	RequestsPerSecond: 50,
	Burst:             20,
	MaxConcurrent:     16,
	Cooldown:          time.Second,
	RequestTimeout:    defaultRequestTimeout,
}

// newYork 是新浪美股时间标签 d 所在的美国东部时区（自动处理 EST/EDT 切换）。
var newYork = func() *time.Location {
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err)
	}
	return location
}()

// Config 配置新浪美股 K 线数据源。
type Config struct {
	BaseURL           string
	KlineEndpoint     string
	SourceID          string
	HTTPClient        *http.Client
	Now               func() time.Time
	RateLimit         marketdata.RateLimitPolicy
	MaxBarsPerRequest int
}

// Provider 是新浪美股 5m K 线数据源。
type Provider struct {
	baseURL       string
	klineEndpoint string
	jsonpPrefix   string
	sourceID      string
	client        *http.Client
	now           func() time.Time
	rateLimit     marketdata.RateLimitPolicy
	maxBars       int
}

// New 构造新浪美股 5m K 线数据源。
func New(cfg Config) *Provider {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = defaultBase
	}
	endpoint := strings.TrimSpace(cfg.KlineEndpoint)
	if endpoint == "" {
		endpoint = defaultEndpoint
	} else if !strings.HasPrefix(endpoint, "/") {
		endpoint = "/" + endpoint
	}
	if strings.TrimSpace(cfg.SourceID) == "" {
		cfg.SourceID = DefaultSourceID
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	rateLimit := cfg.RateLimit.WithDefaults(defaultRateLimit)
	maxBars := cfg.MaxBarsPerRequest
	if maxBars <= 0 {
		maxBars = MaxBarsPerRequest
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = sharedDefaultHTTPClient(rateLimit.MaxConcurrent)
	}
	return &Provider{
		baseURL:       strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		klineEndpoint: endpoint,
		jsonpPrefix:   expectedJSONPPrefix(endpoint),
		sourceID:      strings.ToLower(strings.TrimSpace(cfg.SourceID)),
		client:        cfg.HTTPClient,
		now:           cfg.Now,
		rateLimit:     rateLimit,
		maxBars:       maxBars,
	}
}

const sharedDefaultHTTPClientConns = 32

var (
	sharedHTTPClientOnce sync.Once
	sharedHTTPClient     *http.Client
)

// sharedDefaultHTTPClient 返回包级共享的新浪美股 HTTP/1.1 多连接客户端，
// 让每期拆成多批的 503 只标的与补采分块复用 TCP+TLS 长连接，避免每次装配流水线都新建 Transport 重新握手。
func sharedDefaultHTTPClient(maxConcurrent int) *http.Client {
	if maxConcurrent <= sharedDefaultHTTPClientConns {
		sharedHTTPClientOnce.Do(func() {
			sharedHTTPClient = newDefaultHTTPClient(sharedDefaultHTTPClientConns)
		})
		return sharedHTTPClient
	}
	return newDefaultHTTPClient(maxConcurrent)
}

// configureHTTP1Transport 基于给定的基础 Transport 克隆并彻底禁用 HTTP/2（含清除 ALPN h2 声明），
// 按并发度配置 HTTP/1.1 多连接池上限，使并发请求分散在多条 TCP 连接上并行拉取。
func configureHTTP1Transport(base *http.Transport, maxConcurrent int) *http.Transport {
	conns := max(maxConcurrent, 16)
	transport := base.Clone()
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	} else {
		transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	transport.MaxIdleConns = max(conns*2, 64)
	transport.MaxIdleConnsPerHost = conns
	transport.MaxConnsPerHost = conns
	return transport
}

// newDefaultHTTPClient 构造新浪美股专用 HTTP/1.1 多连接客户端：
// 新浪单页返回约 118KB JSONP，默认客户端协商 HTTP/2 会把并发请求挤在同一条 TCP 连接上显著拖慢；
// 显式关闭 HTTP/2（含 TLS ALPN 仅声明 http/1.1）并按并发度配置连接池上限，使 16+ 路并发并行拉取。
func newDefaultHTTPClient(maxConcurrent int) *http.Client {
	return &http.Client{
		Timeout:   httpTimeout,
		Transport: configureHTTP1Transport(http.DefaultTransport.(*http.Transport), maxConcurrent),
	}
}

// expectedJSONPPrefix 从 JSONP 路径 /jsonp_v2.php/<回调赋值头>/... 中提取期望的回调前缀（默认 "var moox_mink="）。
func expectedJSONPPrefix(endpoint string) string {
	const marker = "/jsonp_v2.php/"
	if idx := strings.Index(endpoint, marker); idx >= 0 {
		rest := endpoint[idx+len(marker):]
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			if decoded, err := url.PathUnescape(rest[:slash]); err == nil && strings.TrimSpace(decoded) != "" {
				return strings.TrimSpace(decoded)
			}
		}
	}
	return defaultCallback
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              providerID,
		SourceID:        p.sourceID,
		DisplayName:     "Sina US",
		Hosts:           []string{Host},
		ProtocolVariant: "http",
		Transport:       "https",
		Port:            443,
	}
}

func (p *Provider) KlineSpec() marketdata.KlineSpec {
	return marketdata.KlineSpec{
		Markets:           []string{marketID},
		Exchanges:         []string{exchangeNasdaq, exchangeNYSE, exchangeOther},
		Frequencies:       []string{string(klineFrequency)},
		CompleteOHLCV:     true,
		HasAmount:         true,
		MaxBarsPerRequest: p.maxBars,
		TimestampMode:     marketdata.TimestampModeClose,
		History: marketdata.KlineHistoryCapability{
			SupportsArbitraryRange: false,
			MaxLookback:            MaxLookback,
		},
		RateLimit: p.rateLimit,
	}
}

type rawMinKBar struct {
	closeAt                time.Time
	open, high, low, close float64
	volume, amount         float64
}

// FetchKlines 拉取新浪美股最新一页 5m K 线，过滤非交易时段、半日市盘后脏尾与尚未收盘的当前桶。
//
// 接口无区间游标：
//   - 新浪对未收录、退市或改名代码恒返回 (null) 或 []（0 根），与 CNBC 的 Security Master not found 一致返回 ErrNoClosedBar，
//     由补采侧两次确认收敛为 SourceAbsence（自动/手工缺口补采两次确认间隔 ≥ 3 分钟；恢复追赶与首次补历史按既有规则豁免该等待），
//     防止单个未收录成分把整个数据集水位或恢复追赶卡死长达 16 天；
//   - 当返回有效解析条数严格小于单页上限（0 < len(parsed) < maxBars，证明该次新股/分拆股历史已到底至上市首根而非被 1023 截断）时，
//     在首根标记 HistoryExhausted=true：上市前区间无根返回 ErrNoClosedBar，跨上市首根区间由 ValidateCoverage 放行写入真实后半段；
//   - 常规已覆盖区间内无根（如停牌日或目标实时根尚未产出）返回 ErrNoClosedBar。
func (p *Provider) FetchKlines(ctx context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	frequency, _ := req.FrequencyValue()
	if frequency != klineFrequency {
		return nil, fmt.Errorf("%w: 新浪美股只支持 5m，不支持 %s", marketdata.ErrUnsupportedFrequency, req.Frequency)
	}
	exchange := strings.ToUpper(strings.TrimSpace(string(req.ExchangeID)))
	if exchange != "" && !slices.Contains([]string{exchangeNasdaq, exchangeNYSE, exchangeOther}, exchange) {
		return nil, fmt.Errorf("%w: 美股标的 %q 的交易所 %q 必须是 %s、%s、%s 之一",
			marketdata.ErrUnsupportedSymbol, req.SubjectID, req.ExchangeID, exchangeNasdaq, exchangeNYSE, exchangeOther)
	}
	symbol := strings.ToUpper(strings.TrimSpace(req.ProviderSymbol))
	if !validSymbol(symbol) {
		return nil, fmt.Errorf("%w: 美股代码 %q 不合法", marketdata.ErrUnsupportedSymbol, req.ProviderSymbol)
	}

	now := p.now().UTC()
	if err := p.KlineSpec().History.ValidateRange(now, req.StartTime, req.EndTime); err != nil {
		return nil, err
	}
	clock, err := markets.Clock(marketID, string(frequency))
	if err != nil {
		return nil, err
	}

	query := url.Values{
		"symbol": {symbol},
		"type":   {"5"},
	}
	body, err := marketdata.FetchBody(ctx, p.client, httpclient.Request{
		URL: p.baseURL + p.klineEndpoint + "?" + query.Encode(),
		Headers: map[string]string{
			"User-Agent": userAgent,
			"Referer":    refererHeader,
			"Accept":     "*/*",
		},
		MaxBody: maxBody,
	})
	if err != nil {
		return nil, err
	}

	parsed, err := parseMinK(body, symbol, p.jsonpPrefix)
	if err != nil {
		return nil, err
	}
	historyExhausted := len(parsed) > 0 && len(parsed) < p.maxBars

	step := frequency.Duration()
	rows := make([]marketdata.NormalizedKline, 0, len(parsed))
	for _, item := range parsed {
		barEnd := item.closeAt.UTC()
		barStart := barEnd.Add(-step)
		bucket, ok, err := clock.BucketAt(barStart)
		if err != nil {
			return nil, err
		}
		if !ok || !bucket.Start.UTC().Equal(barStart) || !bucket.End.UTC().Equal(barEnd) {
			continue
		}
		if now.Before(barEnd) {
			continue
		}
		row := marketdata.NormalizedKline{
			SubjectID:         req.SubjectID,
			ProviderID:        providerID,
			SourceID:          p.sourceID,
			ProviderSymbol:    symbol,
			Frequency:         string(frequency),
			BarStart:          barStart,
			BarEnd:            barEnd,
			Open:              item.open,
			High:              item.high,
			Low:               item.low,
			Close:             item.close,
			Volume:            item.volume,
			Amount:            item.amount,
			AmountEstimated:   false,
			ProviderTimestamp: barEnd,
			FetchedAt:         now,
			RequestID:         req.RequestID,
		}
		if err := marketdata.ValidateNormalizedKline(row); err != nil {
			return nil, fmt.Errorf("%w: 新浪美股 %s %s 的 5m K 线不合法：%v",
				marketdata.ErrProtocol, symbol, barStart.Format(time.RFC3339), err)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, marketdata.ErrNoClosedBar
	}
	if historyExhausted {
		rows[0].HistoryExhausted = true
	}

	rangeRequest := !req.StartTime.IsZero() || !req.EndTime.IsZero()
	if rangeRequest {
		startUTC, endUTC := req.StartTime.UTC(), req.EndTime.UTC()
		if (startUTC.IsZero() || !rows[0].BarStart.After(startUTC) || rows[0].HistoryExhausted) && !hasBarInRange(rows, startUTC, endUTC) {
			return nil, marketdata.ErrNoClosedBar
		}
		return rows, nil
	}
	if req.Limit > 0 && len(rows) > req.Limit {
		rows = rows[len(rows)-req.Limit:]
	}
	return rows, nil
}

// validSymbol 校验新浪美股 getMinK 的代码参数：保留点号（如 BRK.B、BF.B），禁止首尾点或连续点。
func validSymbol(symbol string) bool {
	if symbol == "" || len(symbol) > 12 || strings.HasPrefix(symbol, ".") || strings.HasSuffix(symbol, ".") || strings.Contains(symbol, "..") {
		return false
	}
	for _, r := range symbol {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.') {
			return false
		}
	}
	return true
}

func hasBarInRange(rows []marketdata.NormalizedKline, start, end time.Time) bool {
	for _, row := range rows {
		if !start.IsZero() && row.BarStart.Before(start) {
			continue
		}
		if !end.IsZero() && !row.BarStart.Before(end) {
			continue
		}
		return true
	}
	return false
}

// parseMinK 严格解析 US_MinKService.getMinK 的 JSONP 响应：
// /*<script>location.href='//sina.com';</script>*/
// var moox_mink=([{"d":"2026-12-23 09:35:00","o":"342.4700","h":"342.9600","l":"340.3800","c":"342.4800","v":"957873","a":"327604000"},...]);
// 严格核对请求约定的 JSONP 回调头与闭合括号、禁止尾随垃圾 token，防止软限流 HTML/JS 页面被误判为合法空数据。
func parseMinK(body []byte, symbol, jsonpPrefix string) ([]rawMinKBar, error) {
	raw, err := unwrapJSONP(body, symbol, jsonpPrefix)
	if err != nil {
		return nil, err
	}
	if raw == "null" || raw == "[]" {
		return nil, nil
	}
	var payload []struct {
		Date   string          `json:"d"`
		Open   json.RawMessage `json:"o"`
		High   json.RawMessage `json:"h"`
		Low    json.RawMessage `json:"l"`
		Close  json.RawMessage `json:"c"`
		Volume json.RawMessage `json:"v"`
		Amount json.RawMessage `json:"a"`
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return nil, fmt.Errorf("%w: 新浪美股 %s 的返回不是合法 JSON：%v", marketdata.ErrProtocol, symbol, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("%w: 新浪美股 %s 的 JSON 存在尾随多余内容", marketdata.ErrProtocol, symbol)
	}

	out := make([]rawMinKBar, 0, len(payload))
	for _, item := range payload {
		closeAt, err := parseNewYorkTime(item.Date)
		if err != nil {
			return nil, fmt.Errorf("%w: 新浪美股 %s 的时间标签 %q 不合法：%v", marketdata.ErrProtocol, symbol, item.Date, err)
		}
		openVal, err := parsePositiveFloat(item.Open)
		if err != nil {
			return nil, fmt.Errorf("%w: 新浪美股 %s %s 的开盘价 %s 不合法", marketdata.ErrProtocol, symbol, item.Date, string(item.Open))
		}
		highVal, err := parsePositiveFloat(item.High)
		if err != nil {
			return nil, fmt.Errorf("%w: 新浪美股 %s %s 的最高价 %s 不合法", marketdata.ErrProtocol, symbol, item.Date, string(item.High))
		}
		lowVal, err := parsePositiveFloat(item.Low)
		if err != nil {
			return nil, fmt.Errorf("%w: 新浪美股 %s %s 的最低价 %s 不合法", marketdata.ErrProtocol, symbol, item.Date, string(item.Low))
		}
		closeVal, err := parsePositiveFloat(item.Close)
		if err != nil {
			return nil, fmt.Errorf("%w: 新浪美股 %s %s 的收盘价 %s 不合法", marketdata.ErrProtocol, symbol, item.Date, string(item.Close))
		}
		volumeVal, err := parseNonNegativeFloat(item.Volume)
		if err != nil {
			return nil, fmt.Errorf("%w: 新浪美股 %s %s 的成交量 %s 不合法", marketdata.ErrProtocol, symbol, item.Date, string(item.Volume))
		}
		amountVal, err := parseNonNegativeFloat(item.Amount)
		if err != nil {
			return nil, fmt.Errorf("%w: 新浪美股 %s %s 的成交额 %s 不合法", marketdata.ErrProtocol, symbol, item.Date, string(item.Amount))
		}
		if n := len(out); n > 0 && !closeAt.UTC().After(out[n-1].closeAt.UTC()) {
			return nil, fmt.Errorf("%w: 新浪美股 %s 的 5m 时刻不递增：%s 在 %s 之后",
				marketdata.ErrProtocol, symbol, item.Date, out[n-1].closeAt.In(newYork).Format("2006-01-02 15:04:05"))
		}
		out = append(out, rawMinKBar{
			closeAt: closeAt,
			open:    openVal,
			high:    highVal,
			low:     lowVal,
			close:   closeVal,
			volume:  volumeVal,
			amount:  amountVal,
		})
	}
	return out, nil
}

// unwrapJSONP 剥离新浪 JSONP 前置块注释，并严格校验期望的回调赋值头（如 "var moox_mink="）、外层圆括号与末尾分号。
func unwrapJSONP(body []byte, symbol, jsonpPrefix string) (string, error) {
	if strings.TrimSpace(jsonpPrefix) == "" {
		jsonpPrefix = defaultCallback
	}
	raw := strings.TrimSpace(string(bytes.TrimSpace(body)))
	for strings.HasPrefix(raw, "/*") {
		end := strings.Index(raw, "*/")
		if end < 0 {
			return "", fmt.Errorf("%w: 新浪美股 %s 的 JSONP 注释未闭合", marketdata.ErrProtocol, symbol)
		}
		raw = strings.TrimSpace(raw[end+2:])
	}
	if raw == "" {
		return "", fmt.Errorf("%w: 新浪美股 %s 返回空响应", marketdata.ErrProtocol, symbol)
	}
	if !strings.HasPrefix(raw, jsonpPrefix) {
		return "", fmt.Errorf("%w: 新浪美股 %s 的 JSONP 回调头不匹配（期望 %q）", marketdata.ErrProtocol, symbol, jsonpPrefix)
	}
	raw = strings.TrimSpace(raw[len(jsonpPrefix):])
	if !strings.HasSuffix(raw, ";") {
		return "", fmt.Errorf("%w: 新浪美股 %s 的 JSONP 缺少结尾分号", marketdata.ErrProtocol, symbol)
	}
	raw = strings.TrimSpace(raw[:len(raw)-1])
	if len(raw) < 2 || !strings.HasPrefix(raw, "(") || !strings.HasSuffix(raw, ")") {
		return "", fmt.Errorf("%w: 新浪美股 %s 的 JSONP 缺少外层圆括号包装", marketdata.ErrProtocol, symbol)
	}
	raw = strings.TrimSpace(raw[1 : len(raw)-1])
	if raw == "" {
		return "", fmt.Errorf("%w: 新浪美股 %s 的 JSONP 内容为空", marketdata.ErrProtocol, symbol)
	}
	return raw, nil
}

func parseNewYorkTime(raw string) (time.Time, error) {
	text := strings.TrimSpace(raw)
	if parsed, err := time.ParseInLocation("2006-01-02 15:04:05", text, newYork); err == nil {
		return parsed, nil
	}
	return time.ParseInLocation("2006-01-02 15:04", text, newYork)
}

func parseFloatField(raw json.RawMessage) (float64, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, fmt.Errorf("empty number")
	}
	if strings.HasPrefix(trimmed, "\"") {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, err
		}
		trimmed = strings.TrimSpace(text)
	}
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("invalid float %q", trimmed)
	}
	return value, nil
}

func parsePositiveFloat(raw json.RawMessage) (float64, error) {
	value, err := parseFloatField(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("must be positive")
	}
	return value, nil
}

func parseNonNegativeFloat(raw json.RawMessage) (float64, error) {
	value, err := parseFloatField(raw)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("must be non-negative")
	}
	return value, nil
}
