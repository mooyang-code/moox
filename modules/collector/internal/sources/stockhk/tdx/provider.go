// Package tdx 是港股的通达信 K 线数据源：通达信扩展行情的 MAC 协议（端口 7727），只取 5m，给补缺口、补历史用
// （见 config/markets/stockhk/route.yaml 的 backfill_providers）。按偏移取数的公共部分在 tdxkline，这里只有港股自己的部分。
//
// 2026-12-06 实测：
//   - 只有 MAC 服务器 116.205.135.205、121.37.232.167 能取 K 线，普通扩展行情站一取 K 线就断开；帧首字节要 0x01。
//   - 港股主板股票在市场 31；房地产信托基金在市场 49（恒指成分 95 只里只有 00823 领展在 49，其余都在 31）。
//   - 每页最多 700 根；00016 按偏移连翻 85 页到 2023-03 仍有数据；SCF 南京、上海、北京、成都都能连上。
//   - 两台都扛得住密集重连（三路并行约每秒 50 次建连全部成功），所以每次取数单独建连，不缓存连接。
//   - 时间标签是收盘时刻，每天 66 根：首根 09:35、上午末根 12:00、下午首根 13:05、末根 16:00，与东方财富逐根对齐。
//   - 半日市下午也补满：13:05 那根装的是收市竞价，13:10 起是成交量 0 的空根；港股日历在半日市只有上午 30 根。
//   - 价格、成交额、成交量都是 float32；成交量单位是 100 股（含碎股），成交额单位是港元。
package tdx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/markets/stockhk"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/tdxkline"
	tdxwire "github.com/mooyang-code/moox/modules/collector/internal/tdx"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/marketcalendar"
)

const (
	providerID = "tdx"
	// SourceID 是行情源目录里登记的 source_id，也是路由文件里写的那一个。
	SourceID = "mac_7727"
	// defaultPort 是通达信扩展行情的端口。
	defaultPort = 7727
	// hkMarket、hkFundMarket 是港股在通达信扩展行情里的市场编号：主板股票在 31，房地产信托基金在 49。
	hkMarket     = 31
	hkFundMarket = 49
	// volumeLot 是通达信成交量的单位：100 股。
	volumeLot = 100
	// maxLookback 是回看能力：实测超过 3.7 年，保守声明 3 年。实际最早能补到哪天还受港股日历（2026-01-02 起）和保留期约束。
	maxLookback = 1095 * 24 * time.Hour
	// dataDelay 是声明的数据延迟：终点在最近 60 分钟内的区间不交给通达信，由补采链后面的东方财富、腾讯取（见
	// marketdata.KlineHistoryCapability.Delay）。还没在盘中实测，先取得宽一些：声明值小于真实延迟会写进缺尾的数据。
	dataDelay = 60 * time.Minute
)

// defaultHosts 是能取 K 线的两台 MAC 服务器（数据源配置文件没写 hosts 时用）。
var defaultHosts = []string{"116.205.135.205", "121.37.232.167"}

// klineFrequency 是唯一支持的周期。
const klineFrequency = "5m"

// Config 里的主机、限速、单页根数来自数据源配置文件；没写时用默认值（行情源目录用空的 Deps 构造时也要能用）。
type Config struct {
	Hosts             []string
	Port              int
	Timeout           time.Duration
	Dial              tdxwire.DialFunc
	Now               func() time.Time
	RateLimit         marketdata.RateLimitPolicy
	MaxBarsPerRequest int
}

// nextHost 是进程内轮流选主机的计数。流水线按请求现建 Provider，计数放在包级才能跨请求轮流。
var nextHost atomic.Uint64

type Provider struct {
	hosts             []string
	port              int
	timeout           time.Duration
	dial              tdxwire.DialFunc
	now               func() time.Time
	rateLimit         marketdata.RateLimitPolicy
	maxBarsPerRequest int
	// connect 建一个已登录的连接；测试里替换成伪造的服务端。
	connect func(ctx context.Context, host string) (session, error)
}

// session 是一次取数用的已登录连接。
type session interface {
	// Bars 从偏移 offset（从服务端最新一根往前数）起取 count 根 5m，按时间升序。
	Bars(ctx context.Context, market uint8, code string, offset, count int) ([]tdxwire.Bar, error)
	Close() error
}

func New(cfg Config) *Provider {
	hosts := make([]string, 0, len(cfg.Hosts))
	for _, host := range cfg.Hosts {
		if host = strings.TrimSpace(host); host != "" {
			hosts = append(hosts, host)
		}
	}
	if len(hosts) == 0 {
		hosts = append(hosts, defaultHosts...)
	}
	if cfg.Port <= 0 {
		cfg.Port = defaultPort
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RateLimit.RequestsPerSecond <= 0 {
		cfg.RateLimit = marketdata.RateLimitPolicy{
			RequestsPerSecond: 5,
			Burst:             2,
			MaxConcurrent:     2,
			Cooldown:          time.Second,
			RequestTimeout:    cfg.Timeout,
		}
	}
	if cfg.MaxBarsPerRequest <= 0 || cfg.MaxBarsPerRequest > tdxwire.MACMaxBarsPerRequest {
		cfg.MaxBarsPerRequest = tdxwire.MACMaxBarsPerRequest
	}
	provider := &Provider{
		hosts:             hosts,
		port:              cfg.Port,
		timeout:           cfg.Timeout,
		dial:              cfg.Dial,
		now:               cfg.Now,
		rateLimit:         cfg.RateLimit,
		maxBarsPerRequest: cfg.MaxBarsPerRequest,
	}
	provider.connect = provider.connectOverNetwork
	return provider
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              providerID,
		SourceID:        SourceID,
		DisplayName:     "TDX MAC 7727",
		Hosts:           append([]string(nil), p.hosts...),
		ProtocolVariant: string(tdxwire.ProtocolExMAC),
		Transport:       "tcp",
		Port:            p.port,
	}
}

func (p *Provider) KlineSpec() marketdata.KlineSpec {
	return marketdata.KlineSpec{
		Markets:           []string{stockhk.MarketID},
		Exchanges:         []string{stockhk.Exchange},
		Frequencies:       []string{klineFrequency},
		CompleteOHLCV:     true,
		HasAmount:         true,
		MaxBarsPerRequest: p.maxBarsPerRequest,
		TimestampMode:     marketdata.TimestampModeClose,
		History:           marketdata.KlineHistoryCapability{MaxLookback: maxLookback, Delay: dataDelay},
		RateLimit:         p.rateLimit,
	}
}

// FetchKlines 取 5m：一次取数用一个连接，按进程内计数轮流选主机，第一次取页时建连并登录，这次的分页和窗口修正重取都用它。
// 一台主机失败时，流水线的每源重试会在下一次取数换到另一台。
// 先按主板市场 31 取；31 下一根都没有（连从最新取起也是空的）时，按基金市场 49 再取一次（房地产信托基金在 49）。
func (p *Provider) FetchKlines(ctx context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.SourceID != "" && !strings.EqualFold(strings.TrimSpace(req.SourceID), SourceID) {
		return nil, fmt.Errorf("%w: tdx source_id %q is not %s", marketdata.ErrUnsupportedSymbol, req.SourceID, SourceID)
	}
	if frequency, err := marketdata.ParseFrequency(req.Frequency); err != nil || string(frequency) != klineFrequency {
		return nil, fmt.Errorf("%w: hk tdx frequency %q", marketdata.ErrUnsupportedFrequency, req.Frequency)
	}
	subject, err := stockhk.Rules{}.ParseSubject(marketdata.InstrumentEquity, req.SubjectID)
	if err != nil {
		return nil, err
	}
	ordinals, err := fullDayClock()
	if err != nil {
		return nil, err
	}
	clock, err := markets.Clock(stockhk.MarketID, klineFrequency)
	if err != nil {
		return nil, err
	}
	location, err := markets.Location(stockhk.MarketID)
	if err != nil {
		return nil, err
	}
	host := p.hosts[int(nextHost.Add(1)%uint64(len(p.hosts)))]
	var conn session
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()
	market, sawBars := uint8(hkMarket), false
	now := p.now().UTC()
	fetchReq := req
	// 若调用方传入的终点落在半日市下午的空补根时段（如 16:00 或次日 00:00），先把终点收紧到港股真实交易日历
	// 在该时刻之前最后一个已收盘交易桶（半日市 12:00），确保算偏移时钟的 lastWant 落在有效根而非会被丢弃的补根上。
	if !fetchReq.EndTime.IsZero() && !fetchReq.EndTime.After(now) {
		if lastReal, err := clock.LatestClosed(fetchReq.EndTime); err == nil && lastReal.End.Before(fetchReq.EndTime) {
			if fetchReq.StartTime.IsZero() || lastReal.End.After(fetchReq.StartTime) {
				fetchReq.EndTime = lastReal.End
			}
		}
	}
	source := tdxkline.Source{
		Symbol: subject.Code, Ordinals: ordinals, PageSize: p.maxBarsPerRequest,
		FetchPage: func(ctx context.Context, offset, count int) ([]tdxwire.Bar, error) {
			if conn == nil {
				opened, err := p.connect(ctx, host)
				if err != nil {
					return nil, err
				}
				conn = opened
			}
			bars, err := conn.Bars(ctx, market, subject.Code, offset, count)
			sawBars = sawBars || len(bars) > 0
			return bars, err
		},
		Normalize: func(bars []tdxwire.Bar) ([]marketdata.NormalizedKline, error) {
			return normalizeBars(clock, location, req.SubjectID, subject.Code, bars, now, req.RequestID)
		},
	}
	rows, err := tdxkline.Fetch(ctx, fetchReq, now, source)
	if errors.Is(err, marketdata.ErrNoClosedBar) && !sawBars {
		market = hkFundMarket
		rows, err = tdxkline.Fetch(ctx, fetchReq, now, source)
	}
	return rows, err
}

// macSession 是 MAC 协议的已登录连接。
type macSession struct{ client *tdxwire.ExtendedClient }

func (s macSession) Bars(ctx context.Context, market uint8, code string, offset, count int) ([]tdxwire.Bar, error) {
	return s.client.Bars(ctx, market, code, tdxwire.Category5Min, offset, count)
}

func (s macSession) Close() error { return s.client.Close() }

func (p *Provider) connectOverNetwork(ctx context.Context, host string) (session, error) {
	client, err := tdxwire.NewClient(tdxwire.ClientOptions{Host: host, Port: p.port, Variant: tdxwire.ProtocolExMAC, Timeout: p.timeout, Dial: p.dial})
	if err != nil {
		return nil, fmt.Errorf("%w: create tdx client: %v", marketdata.ErrTCP, err)
	}
	extended := &tdxwire.ExtendedClient{Client: client}
	if err := extended.ConnectAndLogin(ctx); err != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrTCP, err)
	}
	return macSession{client: extended}, nil
}

// normalizeBars 把通达信的根换成规范行。clock 是港股日历的真实时钟：时间标签按它换成开盘时刻，不在交易桶上的根
// （半日市下午的补根）和早于日历覆盖范围的根丢掉；还没收盘的根也不返回。
// 价格取整到 3 位小数（港股档位都是 0.001 的整数倍，在 float32 精度内），成交量换成股并取整，成交额原样（float32，末位有误差），
// 为负时记 0：通达信偶有这样的根（量多为 0，价格与东方财富一致），整块报错的话，早于东方财富回看的历史没有下一家能取。
func normalizeBars(clock barclock.Clock, location *time.Location, subjectID, code string, bars []tdxwire.Bar, fetchedAt time.Time, requestID string) ([]marketdata.NormalizedKline, error) {
	rows := make([]marketdata.NormalizedKline, 0, len(bars))
	var previous time.Time
	for index, bar := range bars {
		barStart, err := tdxkline.IntradayBarStart(clock, location, bar.Time)
		if errors.Is(err, barclock.ErrOutOfCoverage) {
			// 早于港股日历的根：检查与补采的区间都落不到那里。
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("tdx bar %d: %w", index, err)
		}
		if bucket, ok, err := clock.BucketAt(barStart); err != nil {
			return nil, fmt.Errorf("tdx bar %d: %w", index, err)
		} else if !ok || !bucket.Start.Equal(barStart) {
			continue
		}
		if !previous.IsZero() && !barStart.After(previous) {
			return nil, fmt.Errorf("%w: tdx bars are not strictly increasing at index %d", marketdata.ErrProtocol, index)
		}
		previous = barStart
		row := marketdata.NormalizedKline{
			SubjectID:         subjectID,
			ProviderID:        providerID,
			SourceID:          SourceID,
			ProviderSymbol:    code,
			Frequency:         klineFrequency,
			BarStart:          barStart,
			BarEnd:            marketdata.Frequency5Min.BarEnd(barStart),
			Open:              roundPrice(bar.Open),
			High:              roundPrice(bar.High),
			Low:               roundPrice(bar.Low),
			Close:             roundPrice(bar.Close),
			Volume:            math.Round(bar.Volume * volumeLot),
			Amount:            math.Max(bar.Amount, 0),
			ProviderTimestamp: bar.Time.UTC(),
			FetchedAt:         fetchedAt,
			RequestID:         requestID,
		}
		// 还没收盘的根不返回，也不校验：交易时段内最新一根是正在形成的那根。
		if row.BarEnd.After(fetchedAt) {
			continue
		}
		// 脏数据按协议错误处理：流水线重试后换补采链的下一家，不当成请求本身不合法直接失败。
		if err := marketdata.ValidateNormalizedKline(row); err != nil {
			return nil, fmt.Errorf("%w: tdx bar %d: %v", marketdata.ErrProtocol, index, err)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// roundPrice 把 float32 价格还原到 3 位小数，例如 119.19999694824219 → 119.2。
func roundPrice(value float64) float64 {
	return math.Round(value*1000) / 1000
}

var (
	fullDayOnce  sync.Once
	fullDay      barclock.Clock
	fullDayError error
)

// fullDayClock 返回算取数偏移用的 5m 时钟：半日市也按整天 66 根算，与通达信的根数一致（通达信在半日市下午补满空根）。
// 用港股日历的真实时钟算，半日市夹在区间和最新一根之间时窗口会整体偏新，起点一端缺根。
// FetchKlines 会先把落在半日市下午补根时段的请求终点收紧至真实日历最后一根（12:00），避免目标右端落在会被丢弃的补根上。
func fullDayClock() (barclock.Clock, error) {
	fullDayOnce.Do(func() {
		market, err := barclock.MarketFor(stockhk.MarketID)
		if err != nil {
			fullDayError = err
			return
		}
		calendar, err := marketcalendar.Load(market.CalendarID)
		if err != nil {
			fullDayError = err
			return
		}
		location, err := time.LoadLocation(market.Timezone)
		if err != nil {
			fullDayError = err
			return
		}
		fullDay, fullDayError = barclock.NewSession(fullDays{calendar}, location, market.Sessions, 5*time.Minute)
	})
	return fullDay, fullDayError
}

// fullDays 只露出交易日与交易日序号，藏起提前收市：barclock 靠类型断言取 barclock.EarlyCloses，取不到就每天按完整时段切桶。
// 字段必须是接口类型；嵌入具体的日历类型会把 EarlyClose 一起提升上来，断言照样成功。
type fullDays struct{ barclock.IndexedTradingDays }
