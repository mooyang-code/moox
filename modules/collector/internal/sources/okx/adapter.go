package okx

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"trpc.group/trpc-go/trpc-go/log"
)

var (
	_ marketdata.MarketProvider    = (*MarketDataAdapter)(nil)
	_ marketdata.KlineFetcher      = (*MarketDataAdapter)(nil)
	_ marketdata.InstrumentFetcher = (*MarketDataAdapter)(nil)
)

// defaultRequestTimeout 是一次 K 线调用（可能翻好几页、每页排进程级令牌）的默认超时。
const defaultRequestTimeout = 15 * time.Second

// AdapterConfig 是适配器的构造参数；HTTPClient 为空时用进程共用的客户端。
type AdapterConfig struct {
	HTTPClient     *httpclient.HTTPClient
	InstrumentType marketdata.InstrumentType
	// RateLimit 是随请求下发的限流与超时，零值字段用适配器默认值。
	RateLimit marketdata.RateLimitPolicy
	Now       func() time.Time
	// Config 为空时读 okx.yaml（测试可直接给）。
	Config *Config
}

// MarketDataAdapter 是 OKX 一个品种（现货或永续）的行情源：REST K 线、标的快照、WS 推送。
type MarketDataAdapter struct {
	instrument         marketdata.InstrumentType
	client             JSONGetter
	cfg                Config
	cfgErr             error
	rateLimit          marketdata.RateLimitPolicy
	now                func() time.Time
	realtimeRetryDelay time.Duration
}

func NewMarketDataAdapter(cfg AdapterConfig) *MarketDataAdapter {
	adapter := &MarketDataAdapter{instrument: cfg.InstrumentType, rateLimit: cfg.RateLimit, now: cfg.Now}
	if adapter.instrument == "" {
		adapter.instrument = marketdata.InstrumentSpot
	}
	if adapter.now == nil {
		adapter.now = time.Now
	}
	adapter.client = sharedHTTPClient()
	if cfg.HTTPClient != nil {
		adapter.client = cfg.HTTPClient
	}
	if cfg.Config != nil {
		adapter.cfg = *cfg.Config
	} else {
		adapter.cfg, adapter.cfgErr = LoadConfig()
		if adapter.cfgErr != nil {
			log.Warnf("[OKX] 读取 okx.yaml 失败: %v", adapter.cfgErr)
		}
	}
	return adapter
}

func (a *MarketDataAdapter) swap() bool { return a.instrument == marketdata.InstrumentSwap }

func (a *MarketDataAdapter) sourceID() string {
	if a.swap() {
		return "swap_http"
	}
	return "spot_http"
}

func (a *MarketDataAdapter) domain() string {
	if a.swap() {
		return a.cfg.SwapDomain
	}
	return a.cfg.SpotDomain
}

func (a *MarketDataAdapter) Descriptor() marketdata.ProviderDescriptor {
	hosts := []string{defaultDomain}
	if domain := a.domain(); domain != "" {
		hosts = []string{domain}
	}
	return marketdata.ProviderDescriptor{
		ID: providerID, SourceID: a.sourceID(), DisplayName: "OKX", Hosts: hosts,
		ProtocolVariant: "http", Transport: "https", Port: 443,
	}
}

func (a *MarketDataAdapter) KlineSpec() marketdata.KlineSpec {
	return marketdata.KlineSpec{
		Markets:     []string{"crypto"},
		Exchanges:   []string{providerID},
		Instruments: []marketdata.InstrumentType{a.instrument},
		Frequencies: []string{
			string(marketdata.FrequencyMinute), string(marketdata.Frequency5Min),
			string(marketdata.Frequency15Min), string(marketdata.Frequency30Min),
			string(marketdata.FrequencyHour), string(marketdata.FrequencyDay),
			string(marketdata.FrequencyWeek), string(marketdata.FrequencyMonth),
		},
		CompleteOHLCV:     true,
		HasAmount:         true,
		MaxBarsPerRequest: 1000,
		TimestampMode:     marketdata.TimestampModeOpen,
		History:           marketdata.KlineHistoryCapability{SupportsArbitraryRange: true},
		RateLimit:         a.klineRateLimit(),
	}
}

// klineRateLimit 是外层取数的节奏与整次调用的超时：随请求下发的值优先，零值用默认值。
// 超时取下发值与默认 15 秒中较大的：下发值是按“一次调用一个请求”定的（币安），OKX 一次调用要翻页、排进程级令牌。
// 每秒请求数只管外层节奏，真正发出的请求还要过进程级令牌桶（client.go）。
func (a *MarketDataAdapter) klineRateLimit() marketdata.RateLimitPolicy {
	policy := marketdata.RateLimitPolicy{RequestsPerSecond: 5, Burst: 5, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: defaultRequestTimeout}
	if a.rateLimit.RequestsPerSecond > 0 {
		policy.RequestsPerSecond = a.rateLimit.RequestsPerSecond
	}
	if a.rateLimit.Burst > 0 {
		policy.Burst = a.rateLimit.Burst
	}
	if a.rateLimit.MaxConcurrent > 0 {
		policy.MaxConcurrent = a.rateLimit.MaxConcurrent
	}
	policy.RequestTimeout = max(policy.RequestTimeout, a.rateLimit.RequestTimeout)
	return policy
}

func (a *MarketDataAdapter) InstrumentSpec() marketdata.InstrumentSpec {
	return marketdata.InstrumentSpec{
		Markets: []string{"crypto"}, Exchanges: []string{providerID}, FullSnapshot: true, PageSize: 1,
		RateLimit: marketdata.RateLimitPolicy{RequestsPerSecond: 1, Burst: 1, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: 10 * time.Second},
	}
}

func (a *MarketDataAdapter) FetchKlines(ctx context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if a.cfgErr != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrInvalidRequest, a.cfgErr)
	}
	if err := validateRoute(req.MarketID, req.ExchangeID); err != nil {
		return nil, err
	}
	if req.InstrumentType != "" && req.InstrumentType != a.instrument {
		return nil, fmt.Errorf("%w: product %s does not match source %s", marketdata.ErrInvalidRequest, req.InstrumentType, a.sourceID())
	}
	if req.SourceID != "" && req.SourceID != a.sourceID() {
		return nil, fmt.Errorf("%w: source %s does not match %s", marketdata.ErrInvalidRequest, req.SourceID, a.sourceID())
	}
	frequency, err := req.FrequencyValue()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
	}
	rows, err := fetchCandles(ctx, a.client, a.domain(), candleRange{
		instID: strings.ToUpper(strings.TrimSpace(req.ProviderSymbol)), frequency: frequency,
		start: req.StartTime, end: req.EndTime, limit: req.Limit,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, marketdata.ErrNoClosedBar
	}
	fetchedAt := a.now().UTC()
	out := make([]marketdata.NormalizedKline, 0, len(rows))
	for _, row := range rows {
		kline, err := normalizeCandle(row, frequency, a.swap())
		if err != nil {
			return nil, err
		}
		kline.SubjectID, kline.ProviderSymbol, kline.SourceID = req.SubjectID, req.ProviderSymbol, a.sourceID()
		kline.FetchedAt, kline.RequestID = fetchedAt, req.RequestID
		if err := marketdata.ValidateNormalizedKline(kline); err != nil {
			return nil, fmt.Errorf("%w: %v", marketdata.ErrProtocol, err)
		}
		out = append(out, kline)
	}
	return out, nil
}

// normalizeCandle 把一行 [ts, o, h, l, c, vol, volCcy, volCcyQuote, confirm] 换成规范 K 线（REST 与推送同一口径）：
// 成交量现货取 vol（基础币），永续取 volCcy（基础币，vol 是张数）；成交额取 volCcyQuote（USDT）；没有成交笔数；
// 提供方时间取收盘时刻（OKX 不给收盘时间）。
func normalizeCandle(row candle, frequency marketdata.Frequency, swap bool) (marketdata.NormalizedKline, error) {
	openMS, err := row.openTime()
	if err != nil {
		return marketdata.NormalizedKline{}, fmt.Errorf("%w: %v", marketdata.ErrProtocol, err)
	}
	volume := 5
	if swap {
		volume = 6
	}
	values := make([]float64, 0, 6)
	for _, index := range []int{1, 2, 3, 4, volume, 7} {
		value, parseErr := strconv.ParseFloat(strings.TrimSpace(row[index]), 64)
		if parseErr != nil {
			return marketdata.NormalizedKline{}, fmt.Errorf("%w: OKX K 线第 %d 列：%v", marketdata.ErrProtocol, index, parseErr)
		}
		values = append(values, value)
	}
	start := barStart(time.UnixMilli(openMS).UTC(), frequency)
	end := frequency.BarEnd(start)
	return marketdata.NormalizedKline{
		ProviderID: providerID, Frequency: string(frequency), BarStart: start, BarEnd: end,
		Open: values[0], High: values[1], Low: values[2], Close: values[3], Volume: values[4], Amount: values[5],
		TradeCountMissing: true, ProviderTimestamp: end,
	}, nil
}

// barStart 把开盘时间对齐到周期：周线按周一 00:00 UTC，月线按当月 1 日。
func barStart(open time.Time, frequency marketdata.Frequency) time.Time {
	switch frequency {
	case marketdata.FrequencyMonth:
		return time.Date(open.Year(), open.Month(), 1, 0, 0, 0, 0, time.UTC)
	case marketdata.FrequencyWeek:
		day := time.Date(open.Year(), open.Month(), open.Day(), 0, 0, 0, 0, time.UTC)
		return day.AddDate(0, 0, -((int(day.Weekday()) + 6) % 7))
	default:
		return open.Truncate(frequency.Duration())
	}
}

func validateRoute(marketID marketdata.MarketID, exchangeID marketdata.ExchangeID) error {
	if value := strings.TrimSpace(string(marketID)); value != "" && value != "crypto" {
		return fmt.Errorf("%w: market_id %q is unsupported", marketdata.ErrInvalidRequest, marketID)
	}
	if value := strings.TrimSpace(string(exchangeID)); value != "" && value != providerID {
		return fmt.Errorf("%w: exchange_id %q is unsupported", marketdata.ErrInvalidRequest, exchangeID)
	}
	return nil
}
