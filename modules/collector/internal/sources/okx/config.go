// Package okx 是 OKX 的行情数据源：USDT 现货与 USDT 线性永续的 REST K 线、产品列表与分类、WS K 线推送。
package okx

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/markets"
)

const (
	providerID = "okx"
	// defaultDomain 是 REST 的默认域名（交易模块与出口代理白名单已在用）。
	defaultDomain = "openapi.okx.com"
	// defaultEndpoint 是 K 线推送的默认地址：K 线频道只在 business 地址，不在 public。
	defaultEndpoint = "wss://ws.okx.com/ws/v5/business"

	endpointCandles                 = "candles"
	endpointHistoryCandles          = "history-candles"
	endpointMarkPriceCandles        = "mark-price-candles"
	endpointHistoryMarkPriceCandles = "history-mark-price-candles"
	endpointIndexCandles            = "index-candles"
	endpointHistoryIndexCandles     = "history-index-candles"
	endpointRubikOpenInterest       = "rubik-open-interest"
	endpointRubikLSAccount          = "rubik-ls-account"
	endpointRubikTopLSAccount       = "rubik-top-ls-account"
	endpointRubikTopLSPosition      = "rubik-top-ls-position"
)

// Config 是 crypto/sources/okx.yaml 解析后的配置。
type Config struct {
	// SpotDomain、SwapDomain 是 REST 域名（不带协议），取各自 base_urls 的第一个。
	SpotDomain string
	SwapDomain string
	// 各公共 K 线 / 标记价 / 指数价 / Rubik 统计接口的进程级每秒请求数。
	CandlesRPS             float64
	HistoryCandlesRPS      float64
	MarkCandlesRPS         float64
	HistoryMarkCandlesRPS  float64
	IndexCandlesRPS        float64
	HistoryIndexCandlesRPS float64
	RubikOpenInterestRPS   float64
	RubikLSAccountRPS      float64
	RubikTopLSAccountRPS   float64
	RubikTopLSPositionRPS  float64
	Stream                 StreamConfig
}

// StreamConfig 是 WS 推送的地址与限额（okx.yaml 的 stream 段）；每条订阅报文固定 1 个流，不可配置（见 streamSource.Limits）。
type StreamConfig struct {
	SpotEndpoints     []string
	SwapEndpoints     []string
	StreamsPerConn    int
	MessagesPerSecond int
	MaxConnAgeHours   int
}

func (c StreamConfig) withDefaults() StreamConfig {
	if len(c.SpotEndpoints) == 0 {
		c.SpotEndpoints = []string{defaultEndpoint}
	}
	if len(c.SwapEndpoints) == 0 {
		c.SwapEndpoints = []string{defaultEndpoint}
	}
	if c.StreamsPerConn <= 0 {
		// 实测每连接 500 多个流时推送积压，100 个无积压。
		c.StreamsPerConn = 100
	}
	if c.MessagesPerSecond <= 0 {
		c.MessagesPerSecond = 50
	}
	if c.MaxConnAgeHours <= 0 {
		c.MaxConnAgeHours = 24
	}
	return c
}

// LoadConfig 读取 crypto/sources/okx.yaml（支持 MOOX_MARKET_CONFIG_DIR 覆盖），没写的字段用内置默认。
func LoadConfig() (Config, error) {
	file, found, err := markets.LoadSourceFile("crypto", providerID)
	if err != nil {
		return Config{}, err
	}
	if !found {
		return Config{}, fmt.Errorf("未找到 crypto/sources/okx.yaml")
	}
	cfg := Config{
		SpotDomain:             defaultDomain,
		SwapDomain:             defaultDomain,
		CandlesRPS:             15,
		HistoryCandlesRPS:      2,
		MarkCandlesRPS:         8,
		HistoryMarkCandlesRPS:  2,
		IndexCandlesRPS:        8,
		HistoryIndexCandlesRPS: 1,
		RubikOpenInterestRPS:   2,
		RubikLSAccountRPS:      1.8,
		RubikTopLSAccountRPS:   1.8,
		RubikTopLSPositionRPS:  1.8,
	}
	if api := file.API; api != nil {
		if cfg.SpotDomain, err = firstDomain(api.SpotBaseURLs, cfg.SpotDomain); err != nil {
			return Config{}, err
		}
		if cfg.SwapDomain, err = firstDomain(api.SwapBaseURLs, cfg.SwapDomain); err != nil {
			return Config{}, err
		}
		for name, rps := range api.EndpointRPS {
			if rps <= 0 {
				return Config{}, fmt.Errorf("okx.yaml：endpoint_rps.%s 必须大于 0", name)
			}
			switch name {
			case endpointCandles:
				cfg.CandlesRPS = rps
			case endpointHistoryCandles:
				cfg.HistoryCandlesRPS = rps
			case endpointMarkPriceCandles:
				cfg.MarkCandlesRPS = rps
			case endpointHistoryMarkPriceCandles:
				cfg.HistoryMarkCandlesRPS = rps
			case endpointIndexCandles:
				cfg.IndexCandlesRPS = rps
			case endpointHistoryIndexCandles:
				cfg.HistoryIndexCandlesRPS = rps
			case endpointRubikOpenInterest:
				cfg.RubikOpenInterestRPS = rps
			case endpointRubikLSAccount:
				cfg.RubikLSAccountRPS = rps
			case endpointRubikTopLSAccount:
				cfg.RubikTopLSAccountRPS = rps
			case endpointRubikTopLSPosition:
				cfg.RubikTopLSPositionRPS = rps
			default:
				return Config{}, fmt.Errorf("okx.yaml：endpoint_rps 不认识接口 %q（仅支持 candles、history-candles、mark-price-candles、history-mark-price-candles、index-candles、history-index-candles、rubik-open-interest、rubik-ls-account、rubik-top-ls-account、rubik-top-ls-position）", name)
			}
		}
	}
	if stream := file.Stream; stream != nil {
		if stream.StreamsPerMessage != 0 {
			return Config{}, fmt.Errorf("okx.yaml：stream 段不支持 streams_per_message（每条订阅报文固定 1 个流）")
		}
		cfg.Stream = StreamConfig{
			SpotEndpoints: stream.SpotEndpoints, SwapEndpoints: stream.SwapEndpoints, StreamsPerConn: stream.StreamsPerConn,
			MessagesPerSecond: stream.MessagesPerSecond, MaxConnAgeHours: stream.MaxConnAgeHours,
		}
	}
	cfg.Stream = cfg.Stream.withDefaults()
	return cfg, nil
}

// firstDomain 取地址列表第一个的域名（含端口），列表为空时用默认值。
func firstDomain(urls []string, fallback string) (string, error) {
	if len(urls) == 0 {
		return fallback, nil
	}
	parsed, err := url.Parse(strings.TrimSpace(urls[0]))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", fmt.Errorf("okx.yaml：REST 地址 %q 不是 https://域名 的形式", urls[0])
	}
	return parsed.Host, nil
}
