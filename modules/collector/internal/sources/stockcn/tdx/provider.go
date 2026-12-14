package tdx

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/tdxkline"
	tdxwire "github.com/mooyang-code/moox/modules/collector/internal/tdx"
	"github.com/mooyang-code/moox/packages/barclock"
)

type Config struct {
	Host              string
	Port              int
	Timeout           time.Duration
	Dial              tdxwire.DialFunc
	Now               func() time.Time
	RateLimit         marketdata.RateLimitPolicy
	MaxBarsPerRequest int
}

type Provider struct {
	host              string
	port              int
	timeout           time.Duration
	dial              tdxwire.DialFunc
	now               func() time.Time
	rateLimit         marketdata.RateLimitPolicy
	maxBarsPerRequest int
	// fetchPage 取一页 K 线（start 是从服务端最新一根往前数的偏移）；测试里替换成伪造的服务端。
	fetchPage func(ctx context.Context, market tdxwire.Market, code string, category tdxwire.KlineCategory, start, count int) ([]tdxwire.Bar, error)
}

const (
	// tdxMaxBarsPerPage 是协议允许的单页上限。
	tdxMaxBarsPerPage = 800
	stockCNMarket     = "stockcn"
	// dailyMaxLookback 是日线声明的回看深度，见 KlineSpec 的说明。
	dailyMaxLookback = 3650 * 24 * time.Hour
)

func New(cfg Config) *Provider {
	if strings.TrimSpace(cfg.Host) == "" {
		// 2026-11-04 实测 jstdx.gtjas.com 返回的分钟线解码失败（minute datetime is truncated），shtdx.gtjas.com 正常。
		cfg.Host = "shtdx.gtjas.com"
	}
	if cfg.Port <= 0 {
		cfg.Port = 7709
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RateLimit.RequestsPerSecond <= 0 {
		cfg.RateLimit = marketdata.RateLimitPolicy{
			RequestsPerSecond: 5,
			Burst:             2,
			MaxConcurrent:     1,
			Cooldown:          time.Second,
			RequestTimeout:    cfg.Timeout,
		}
	}
	if cfg.MaxBarsPerRequest <= 0 || cfg.MaxBarsPerRequest > tdxMaxBarsPerPage {
		cfg.MaxBarsPerRequest = tdxMaxBarsPerPage
	}
	provider := &Provider{
		host:              strings.TrimSpace(cfg.Host),
		port:              cfg.Port,
		timeout:           cfg.Timeout,
		dial:              cfg.Dial,
		now:               cfg.Now,
		rateLimit:         cfg.RateLimit,
		maxBarsPerRequest: cfg.MaxBarsPerRequest,
	}
	provider.fetchPage = provider.fetchPageOverNetwork
	return provider
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              "tdx",
		SourceID:        "normal_7709",
		DisplayName:     "TDX normal 7709",
		Hosts:           []string{p.host},
		ProtocolVariant: string(tdxwire.ProtocolNormal),
		Transport:       "tcp",
		Port:            p.port,
	}
}

func (p *Provider) KlineSpec() marketdata.KlineSpec {
	return marketdata.KlineSpec{
		Markets:           []string{"stockcn"},
		Exchanges:         []string{"XSHG", "XSHE", "XBSE"},
		Frequencies:       []string{"1m", "5m", "15m", "30m", "1h", "1d", "1w"},
		CompleteOHLCV:     true,
		HasAmount:         true,
		MaxBarsPerRequest: p.maxBarsPerRequest,
		// 日内 K 线的时间标签是收盘时刻（见 tdxkline.IntradayBarStart）；日线及以上按交易日期取开盘日。
		TimestampMode: marketdata.TimestampModeClose,
		// 按偏移分页往回取。2026-11-04 实测 600519：5m 偏移 16000 根仍有数据（2025-05），1m 偏移 16000 根到 2026-07、
		// 40000 根已无数据。声明 5m 及更长周期 365 天、1m 90 天。
		// 日线从最新一根往回取：2026-11-11 实测 600519 偏移 5000 根（2005-12）仍有数据，声明 10 年。
		History: marketdata.KlineHistoryCapability{MaxLookback: 365 * 24 * time.Hour},
		HistoryByFrequency: map[string]marketdata.KlineHistoryCapability{
			"1m": {MaxLookback: 90 * 24 * time.Hour},
			"1d": {MaxLookback: dailyMaxLookback},
		},
		RateLimit: p.rateLimit,
	}
}

func (p *Provider) FetchKlines(ctx context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.SourceID != "" && !strings.EqualFold(strings.TrimSpace(req.SourceID), "normal_7709") {
		return nil, fmt.Errorf("%w: tdx source_id %q is not normal_7709", marketdata.ErrUnsupportedSymbol, req.SourceID)
	}
	category, err := categoryForFrequency(req.Frequency)
	if err != nil {
		return nil, err
	}
	market, err := marketForExchange(req.ExchangeID)
	if err != nil {
		return nil, err
	}
	providerSymbol, err := commonsrc.ProviderSymbol(req.SubjectID)
	if err != nil {
		return nil, err
	}
	code := providerSymbol[2:]
	now := p.now().UTC()
	// 周线、月线不按区间取，不需要算偏移的时钟（barclock 也只支持到 1d）。
	var ordinals barclock.Clock
	if frequency, _ := req.FrequencyValue(); frequency.Duration() > 0 && frequency.Duration() <= 24*time.Hour {
		if ordinals, err = markets.Clock(stockCNMarket, req.Frequency); err != nil {
			return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
		}
	}
	return tdxkline.Fetch(ctx, req, now, tdxkline.Source{
		Symbol: providerSymbol, Ordinals: ordinals, PageSize: p.maxBarsPerRequest,
		FetchPage: func(ctx context.Context, offset, count int) ([]tdxwire.Bar, error) {
			return p.fetchPage(ctx, market, code, category, offset, count)
		},
		Normalize: func(bars []tdxwire.Bar) ([]marketdata.NormalizedKline, error) {
			return normalizeBars(req.SubjectID, providerSymbol, req.Frequency, bars, now, req.RequestID)
		},
	})
}

// fetchPageOverNetwork 每页单独建连：实测 shtdx.gtjas.com 一个连接只回应一次 K 线请求，同一连接上的第二次请求读超时。
func (p *Provider) fetchPageOverNetwork(ctx context.Context, market tdxwire.Market, code string, category tdxwire.KlineCategory, start, count int) ([]tdxwire.Bar, error) {
	client, err := tdxwire.NewClient(tdxwire.ClientOptions{
		Host: p.host, Port: p.port, Variant: tdxwire.ProtocolNormal,
		Timeout: p.timeout, Dial: p.dial,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: create tdx client: %v", marketdata.ErrTCP, err)
	}
	if err := client.Connect(ctx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("%w: %v", marketdata.ErrTCP, err)
	}
	defer client.Close()
	return (&tdxwire.NormalClient{Client: client}).SecurityBars(ctx, market, code, category, start, count, false)
}

func categoryForFrequency(raw string) (tdxwire.KlineCategory, error) {
	parsed, err := marketdata.ParseFrequency(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: tdx frequency %q", marketdata.ErrUnsupportedFrequency, raw)
	}
	switch parsed {
	case marketdata.FrequencyMinute:
		return tdxwire.Category1Min, nil
	case marketdata.Frequency5Min:
		return tdxwire.Category5Min, nil
	case marketdata.Frequency15Min:
		return tdxwire.Category15Min, nil
	case marketdata.Frequency30Min:
		return tdxwire.Category30Min, nil
	case marketdata.FrequencyHour:
		return tdxwire.Category60Min, nil
	case marketdata.FrequencyDay:
		return tdxwire.CategoryDay, nil
	case marketdata.FrequencyWeek:
		return tdxwire.CategoryWeek, nil
	case marketdata.FrequencyMonth:
		return tdxwire.CategoryMonth, nil
	default:
		return 0, fmt.Errorf("%w: tdx frequency %q", marketdata.ErrUnsupportedFrequency, raw)
	}
}

func marketForExchange(exchange marketdata.ExchangeID) (tdxwire.Market, error) {
	switch strings.ToUpper(strings.TrimSpace(string(exchange))) {
	case "XSHG":
		return tdxwire.MarketSH, nil
	case "XSHE":
		return tdxwire.MarketSZ, nil
	case "XBSE":
		return tdxwire.MarketBJ, nil
	default:
		return 0, fmt.Errorf("%w: tdx exchange %q", marketdata.ErrUnsupportedSymbol, exchange)
	}
}

// normalizeBars 把通达信的根换成规范行。日内 K 线的时间标签是收盘时刻（见 tdxkline.IntradayBarStart）：
// 2026-11-04 实测 600519 的 5m，首根 09:35、上午末根 11:30、下午首根 13:05、末根 15:00，
// 与东方财富同一根逐根一致（成交量单位都是股，首根都含 09:25 开盘集合竞价）；
// 午休期间上午最后一根被标成下午开盘的 13:00（11:25 之后紧跟 13:00，其 OHLCV 与东方财富 11:30 那根一致）。
func normalizeBars(subjectID, providerSymbol, frequency string, bars []tdxwire.Bar, fetchedAt time.Time, requestID string) ([]marketdata.NormalizedKline, error) {
	parsedFrequency, err := marketdata.ParseFrequency(frequency)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
	}
	if parsedFrequency.Duration() <= 0 && parsedFrequency != marketdata.FrequencyMonth {
		return nil, fmt.Errorf("%w: tdx frequency %q has no duration", marketdata.ErrUnsupportedFrequency, frequency)
	}
	daily := parsedFrequency == marketdata.FrequencyDay || parsedFrequency == marketdata.FrequencyWeek || parsedFrequency == marketdata.FrequencyMonth
	location, err := markets.Location(stockCNMarket)
	if err != nil {
		return nil, err
	}
	var clock barclock.Clock
	if !daily {
		if clock, err = markets.Clock(stockCNMarket, frequency); err != nil {
			return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
		}
	}
	rows := make([]marketdata.NormalizedKline, 0, len(bars))
	var previous time.Time
	for index, bar := range bars {
		var barStart time.Time
		if daily {
			barStart = dateKey(parsedFrequency, bar.Time.In(location))
		} else if barStart, err = tdxkline.IntradayBarStart(clock, location, bar.Time); err != nil {
			return nil, fmt.Errorf("tdx bar %d: %w", index, err)
		}
		barStart = barStart.UTC()
		if !previous.IsZero() && !barStart.After(previous) {
			return nil, fmt.Errorf("%w: tdx bars are not strictly increasing at index %d", marketdata.ErrProtocol, index)
		}
		row := marketdata.NormalizedKline{
			SubjectID:         subjectID,
			ProviderID:        "tdx",
			SourceID:          "normal_7709",
			ProviderSymbol:    providerSymbol,
			Frequency:         string(parsedFrequency),
			BarStart:          barStart,
			BarEnd:            parsedFrequency.BarEnd(barStart),
			Open:              bar.Open,
			High:              bar.High,
			Low:               bar.Low,
			Close:             bar.Close,
			Volume:            bar.Volume,
			Amount:            bar.Amount,
			ProviderTimestamp: bar.Time.UTC(),
			FetchedAt:         fetchedAt,
			RequestID:         requestID,
		}
		previous = barStart
		// 还没收盘的根不返回，也不校验：交易时段内最新一根是正在形成的那根；开盘前服务端可能在最新位置给一根价格为 0 的当天占位根，
		// 先校验会让整次取数报错。
		if row.BarEnd.After(fetchedAt) {
			continue
		}
		if err := marketdata.ValidateNormalizedKline(row); err != nil {
			return nil, fmt.Errorf("tdx bar %d: %w", index, err)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// dateKey 返回日线及以上 K 线的键：日线是交易日期的 UTC 零点，周线是所在周周一的 UTC 零点，月线是当月 1 日的 UTC 零点
// （与 barclock 的 1d 键、采集的统一校验一致）。local 是通达信的时间标签换到上海时区后的时刻，标签的日期就是交易日期
// （周线、月线是期内最后一个交易日）。
func dateKey(frequency marketdata.Frequency, local time.Time) time.Time {
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	switch frequency {
	case marketdata.FrequencyWeek:
		// Truncate 以零时刻（周一）为基准，落在周一。
		return day.Truncate(7 * 24 * time.Hour)
	case marketdata.FrequencyMonth:
		return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	return day
}
