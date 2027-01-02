package eastmoney

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/eastmoneykline"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
	"github.com/mooyang-code/moox/packages/stockquote"
)

type Config struct {
	// BaseURL 是标的列表（clist）的地址；KlineBaseURL 是 K 线的地址。两者不同：5m K 线只在 push2his 有数据。
	BaseURL                  string
	KlineBaseURL             string
	KlineBaseURLs            []string
	KlineEndpoint            string
	SourceID                 string
	HTTPClient               *http.Client
	Now                      func() time.Time
	InstrumentRequestTimeout time.Duration
	RateLimit                marketdata.RateLimitPolicy
	LocalRateLimit           *marketdata.LocalRateLimitPolicy
	Local                    *marketdata.LocalState
	MaxBarsPerRequest        int
	// KlineLimiter 是可选的独立 K 线限流与按主机冷却器（collector-stream 常驻 local 模式注入，与 stockquote 标的同步限流器隔离）。
	KlineLimiter *eastmoneykline.Limiter
}

type Provider struct {
	baseURL string
	client  *http.Client
	now     func() time.Time
	// klines 是东方财富 K 线的共用代码，这里只给出 A 股自己的部分：secid 的写法、成交量单位、时区、支持的周期。
	klines              *eastmoneykline.Client
	rateLimit           marketdata.RateLimitPolicy
	instrumentRateLimit marketdata.RateLimitPolicy
}

func New(cfg Config) *Provider {
	provider, err := NewProvider(cfg)
	if err != nil {
		panic(err)
	}
	return provider
}

func NewProvider(cfg Config) (*Provider, error) {
	if cfg.BaseURL == "" {
		cfg.BaseURL = stockquote.EastMoneyPushBase
	}
	if strings.TrimSpace(cfg.SourceID) == "" {
		cfg.SourceID = "stockcn_http"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.InstrumentRequestTimeout <= 0 {
		cfg.InstrumentRequestTimeout = 15 * time.Second
	}
	if cfg.KlineLimiter == nil && cfg.Local != nil {
		limiter, sharedClient, err := eastmoneykline.LocalResources(cfg.Local, cfg.LocalRateLimit, cfg.InstrumentRequestTimeout)
		if err != nil {
			return nil, fmt.Errorf("初始化东方财富 local 限流器失败：%w", err)
		}
		cfg.KlineLimiter = limiter
		if cfg.HTTPClient == nil {
			cfg.HTTPClient = sharedClient
		}
	}
	if cfg.RateLimit.RequestsPerSecond <= 0 {
		cfg.RateLimit = eastmoneykline.DefaultRateLimit()
	}
	if cfg.KlineLimiter != nil {
		limCfg := cfg.KlineLimiter.Config()
		cfg.RateLimit.RequestsPerSecond = limCfg.RequestsPerSecond
		cfg.RateLimit.Burst = limCfg.Burst
		cfg.RateLimit.MaxConcurrent = limCfg.MaxConcurrent
		if cfg.RateLimit.Cooldown <= 0 {
			cfg.RateLimit.Cooldown = limCfg.CooldownInitial
		}
		if cfg.RateLimit.RequestTimeout <= 0 {
			cfg.RateLimit.RequestTimeout = 5 * time.Second
		}
	}
	if cfg.HTTPClient == nil {
		// Keep the HTTP transport at least as patient as the instrument page
		// guard; otherwise a configured 15-second guard is silently truncated.
		cfg.HTTPClient = eastmoneykline.NewHTTPClient(cfg.InstrumentRequestTimeout)
	}
	instrumentRateLimit := cfg.RateLimit
	instrumentRateLimit.RequestTimeout = cfg.InstrumentRequestTimeout
	klines := eastmoneykline.New(eastmoneykline.Config{
		BaseURL: cfg.KlineBaseURL, BaseURLs: cfg.KlineBaseURLs, Endpoint: cfg.KlineEndpoint, ProviderID: providerID, SourceID: cfg.SourceID,
		HTTPClient: cfg.HTTPClient, Now: cfg.Now, MaxBarsPerRequest: cfg.MaxBarsPerRequest, Limiter: cfg.KlineLimiter,
		Frequencies: klineFrequencies, SecID: func(req marketdata.KlineRequest) (string, error) { return commonsrc.EastMoneySecID(req.SubjectID) }, VolumeMultiplier: volumeMultiplier,
		Location: klineLocation, DailyClose: 15 * time.Hour,
	})
	return &Provider{baseURL: strings.TrimRight(cfg.BaseURL, "/"), client: cfg.HTTPClient, now: cfg.Now, klines: klines, rateLimit: cfg.RateLimit, instrumentRateLimit: instrumentRateLimit}, nil
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{ID: providerID, SourceID: p.klines.SourceID(), DisplayName: "EastMoney", Hosts: []string{eastMoneyPushHost, eastmoneykline.Host}, ProtocolVariant: "http", Transport: "https", Port: 443}
}

func (p *Provider) KlineSpec() marketdata.KlineSpec {
	return marketdata.KlineSpec{
		Markets:           []string{"stockcn"},
		Exchanges:         []string{"XSHG", "XSHE", "XBSE"},
		Frequencies:       slices.Clone(klineFrequencies),
		CompleteOHLCV:     true,
		HasAmount:         true,
		MaxBarsPerRequest: p.klines.MaxBarsPerRequest(),
		// 时间标签是 K 线的收盘时刻（2026-11-04 实测：1m 首根 09:31、5m 首根 09:35，末根 11:30、15:00，
		// 午后首根 13:01 / 13:05），首根含 09:25 开盘集合竞价的成交。
		TimestampMode: marketdata.TimestampModeClose,
		// 1m 只能取到当天：保持 24 小时。5m 实测能取到约 1500 根（约 31 个交易日），1h（klt=60）实测上限 128 根（约 32 个交易日），
		// 均保守声明 30 个自然日。
		// 日线（klt=101）带 beg、end 时返回区间内的全部交易日、不受 lmt 限制，能取到上市首日（2026-11-11 实测
		// 600519 取 2018-01-01～2026-10-31 一次返回 2140 根；300750 从 2018-06-11 上市首日起）：声明任意区间。
		History: marketdata.KlineHistoryCapability{MaxLookback: 24 * time.Hour},
		HistoryByFrequency: map[string]marketdata.KlineHistoryCapability{
			"5m": {MaxLookback: 30 * 24 * time.Hour},
			"1h": {MaxLookback: 30 * 24 * time.Hour},
			"1d": {SupportsArbitraryRange: true},
		},
		RateLimit:           p.rateLimit,
		SelfManagedCooldown: p.klines.Limiter() != nil,
	}
}

// KlineLimiter 返回绑定的独立 K 线限流器（无状态模式下为 nil）。
func (p *Provider) KlineLimiter() *eastmoneykline.Limiter { return p.klines.Limiter() }

func (p *Provider) InstrumentSpec() marketdata.InstrumentSpec {
	return marketdata.InstrumentSpec{
		Markets:      []string{"stockcn"},
		Exchanges:    []string{"XSHG", "XSHE", "XBSE"},
		FullSnapshot: true,
		PageSize:     500,
		RateLimit:    p.instrumentRateLimit,
	}
}

// FetchKlines 取 K 线：请求、解析、收盘标签换开盘键都在共用代码里（见 eastmoneykline）。
func (p *Provider) FetchKlines(ctx context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	return p.klines.FetchKlines(ctx, req)
}

func (p *Provider) FetchInstrumentSnapshot(ctx context.Context, req marketdata.InstrumentRequest) (marketdata.InstrumentSnapshot, error) {
	marketID := strings.TrimSpace(string(req.MarketID))
	if marketID == "" {
		marketID = "stockcn"
	}
	if marketID != "stockcn" {
		return marketdata.InstrumentSnapshot{}, fmt.Errorf("%w: market_id %q is unsupported", marketdata.ErrInvalidRequest, req.MarketID)
	}
	fetchedAt := req.SnapshotAt.UTC()
	if req.SnapshotAt.IsZero() {
		fetchedAt = p.now().UTC()
	}
	snapshot, _, err := p.fetchClistSnapshot(ctx, stockquote.EastMoneyAllAShareFilter, p.InstrumentSpec().PageSize, fetchedAt)
	return snapshot, err
}

// IndexCodes 返回登记了成分板块的指数代码。
func (p *Provider) IndexCodes() []string {
	codes := make([]string, 0, len(eastMoneyIndexBoards))
	for code := range eastMoneyIndexBoards {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}

// FetchIndexConstituents 取指数的全部成分股：与全部 A 股同一个 clist 列表请求，筛选条件换成该指数的成分板块。
// 条数必须等于接口自报的 total，翻页不完整就报错。
func (p *Provider) FetchIndexConstituents(ctx context.Context, indexCode string) (marketdata.InstrumentSnapshot, error) {
	board, ok := eastMoneyIndexBoards[strings.TrimSpace(indexCode)]
	if !ok {
		return marketdata.InstrumentSnapshot{}, fmt.Errorf("%w: 东方财富没有登记指数 %q 的成分板块", marketdata.ErrInvalidRequest, indexCode)
	}
	snapshot, total, err := p.fetchClistSnapshot(ctx, "b:"+board, stockquote.EastMoneyClistMaxPageSize, p.now().UTC())
	if err != nil {
		return marketdata.InstrumentSnapshot{}, fmt.Errorf("指数 %s 成分股：%w", indexCode, err)
	}
	if total <= 0 || len(snapshot.Instruments) != total {
		return marketdata.InstrumentSnapshot{}, fmt.Errorf("%w: 指数 %s 成分股取到 %d 只，接口报的总数是 %d", marketdata.ErrProtocol, indexCode, len(snapshot.Instruments), total)
	}
	return snapshot, nil
}

// fetchClistSnapshot 按筛选条件 fs 翻页取完整的标的列表，返回快照与接口自报的总数（没报时为 0）。
// 翻页、主备地址切换和完整性校验在 packages/stockquote，这里只把每一条换成采集的标的并映射错误类型。
func (p *Provider) fetchClistSnapshot(ctx context.Context, fs string, pageSize int, fetchedAt time.Time) (marketdata.InstrumentSnapshot, int, error) {
	builder := commonsrc.NewInstrumentSnapshotBuilder(p.Descriptor().ID, "stockcn", fetchedAt)
	result, err := stockquote.FetchClist(ctx, stockquote.ClistQuery{
		BaseURL: p.baseURL, Filter: fs, PageSize: pageSize, HTTPClient: p.client,
	}, func(item stockquote.ClistItem) error {
		instrument, err := commonsrc.InstrumentFromFields(item.Code, item.Symbol, clistExchange(item), item.Name, item.Status)
		if err != nil {
			return err
		}
		return builder.Add(instrument)
	})
	if err != nil {
		return marketdata.InstrumentSnapshot{}, 0, collectorError(err)
	}
	for range result.Pages {
		builder.NextPage()
	}
	snapshot, err := builder.Snapshot()
	return snapshot, result.Total, err
}

// clistExchange 返回 clist 条目的交易所：东方财富把北交所和深交所一样记成市场 0（secid 也是 0.代码），
// 北交所代码（4、8、9 开头）按代码认成 XBSE，否则会被判成“不属于深交所”、整份快照失败。
func clistExchange(item stockquote.ClistItem) string {
	if strings.TrimSpace(item.Market) == "0" {
		if id, err := commonsrc.SubjectID(item.Code); err == nil && strings.HasSuffix(id, ".XBSE") {
			return "XBSE"
		}
	}
	return item.Market
}

// collectorError 把 stockquote 的错误类别映射回采集的错误类型；采集自己产生的错误（标的转换失败等）原样返回。
func collectorError(err error) error {
	var statusErr *stockquote.HTTPStatusError
	switch {
	case errors.As(err, &statusErr):
		return marketdata.HTTPStatusError(statusErr.Status)
	case errors.Is(err, stockquote.ErrRateLimited):
		return marketdata.ErrRateLimited
	case errors.Is(err, stockquote.ErrTimeout):
		return fmt.Errorf("%w: %v", marketdata.ErrTimeout, err)
	case errors.Is(err, stockquote.ErrProtocol):
		return fmt.Errorf("%w: %v", marketdata.ErrProtocol, err)
	}
	return err
}

const (
	providerID        = "eastmoney"
	eastMoneyPushHost = "push2.eastmoney.com"
	// 成交量单位是手：同一根 5m 东方财富 6735、通达信 673500 股（2026-11-04 实测 600519），乘 100 换成股。
	volumeMultiplier = 100
)

// klineFrequencies 是 A 股支持的 K 线周期。
var klineFrequencies = []string{"1m", "5m", "1h", "1d"}

// klineLocation 是 K 线时间标签的时区。
var klineLocation = mustLoadLocation("Asia/Shanghai")

func mustLoadLocation(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return location
}

// eastMoneyIndexBoards 是指数代码到东方财富成分板块的对照：沪深 300 是 BK0500（板块名 HS300_，
// 2026-11-04 实测 clist fs=b:BK0500 返回 total=300、三页各 100 条）。
var eastMoneyIndexBoards = map[string]string{"000300": "BK0500"}
