package okx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"golang.org/x/time/rate"
)

const (
	pathCandles                 = "/api/v5/market/candles"
	pathHistoryCandles          = "/api/v5/market/history-candles"
	pathMarkPriceCandles        = "/api/v5/market/mark-price-candles"
	pathHistoryMarkPriceCandles = "/api/v5/market/history-mark-price-candles"
	pathIndexCandles            = "/api/v5/market/index-candles"
	pathHistoryIndexCandles     = "/api/v5/market/history-index-candles"
	pathRubikOpenInterest       = "/api/v5/rubik/stat/contracts/open-interest-history"
	pathRubikLSAccount          = "/api/v5/rubik/stat/contracts/long-short-account-ratio-contract"
	pathRubikTopLSAccount       = "/api/v5/rubik/stat/contracts/long-short-account-ratio-contract-top-trader"
	pathRubikTopLSPosition      = "/api/v5/rubik/stat/contracts/long-short-position-ratio-contract-top-trader"
	pathInstruments             = "/api/v5/public/instruments"
)

// JSONGetter 是不带额外请求头的 JSON GET（httpclient.HTTPClient 实现它）。
type JSONGetter interface {
	Get(ctx context.Context, domain, path string, query url.Values, result interface{}) error
}

// envelope 是 OKX REST 的外层：{"code":"0","msg":"","data":[...]}，code 不是 "0" 表示失败。
type envelope struct {
	Code string          `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// get 发一次 GET，code 非 "0" 与 HTTP 错误都按 marketdata 的错误分类返回。
func get(ctx context.Context, client JSONGetter, domain, path string, query url.Values, out any) error {
	var body envelope
	if err := client.Get(ctx, domain, path, query, &body); err != nil {
		return classifyHTTPError(err)
	}
	if body.Code != "0" {
		return codeError(body.Code, body.Msg)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body.Data, out); err != nil {
		return fmt.Errorf("%w: 解析 OKX %s 的 data：%v", marketdata.ErrProtocol, path, err)
	}
	return nil
}

func classifyHTTPError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var status *httpclient.StatusError
	if errors.As(err, &status) {
		if status.StatusCode == http.StatusTooManyRequests {
			return fmt.Errorf("%w: %w", marketdata.ErrRateLimited, err)
		}
		return fmt.Errorf("%w: %w", marketdata.ErrHTTPStatus, err)
	}
	var network net.Error
	if errors.As(err, &network) {
		return fmt.Errorf("%w: %v", marketdata.ErrTimeout, err)
	}
	return err
}

// codeError 把 OKX 的业务错误码归到 marketdata 的错误类别：50011 限速；5000x 服务忙；51001 标的不存在；其余按协议错误。
func codeError(code, msg string) error {
	cause := fmt.Errorf("okx code=%s msg=%s", code, msg)
	switch code {
	case "50011":
		return fmt.Errorf("%w: %v", marketdata.ErrRateLimited, cause)
	case "50001", "50004", "50013", "50026":
		return fmt.Errorf("%w: %v", marketdata.ErrRemoteBusy, cause)
	case "51001":
		return fmt.Errorf("%w: %v", marketdata.ErrUnsupportedSymbol, cause)
	default:
		return fmt.Errorf("%w: %v", marketdata.ErrProtocol, cause)
	}
}

// 进程级限速：OKX 公共行情接口按出口 IP 分端点限速：
//   - candles：每 2 秒 40 次；
//   - history-candles / mark-price-candles / history-mark-price-candles / index-candles：各自每 2 秒 20 次；
//   - history-index-candles：每 2 秒 10 次。
//
// 现货、永续两个适配器实例与本地执行端的并发槽都从对应令牌桶取令牌，随请求下发的每秒请求数只管外层的取数节奏，放宽不了这里。
// 突发为 1：任意 2 秒内最多比速率多 1 次，不会碰到官方上限。
var limits struct {
	once                     sync.Once
	candles, history         *rate.Limiter
	markCandles, historyMark *rate.Limiter
	indexCandles             *rate.Limiter
	historyIndex             *rate.Limiter
	rubikOI, rubikLSAcc      *rate.Limiter
	rubikTopAcc, rubikTopPos *rate.Limiter
}

// limiterFor 返回接口的令牌桶；速率取 okx.yaml，读不到配置时用内置默认
// （candles 15/s、history-candles 2/s、mark-price-candles 8/s、history-mark-price-candles 2/s、
// index-candles 8/s、history-index-candles 1/s、rubik-open-interest 2/s、三个 rubik 多空比端点各 1.8/s）。
func limiterFor(path string) *rate.Limiter {
	limits.once.Do(func() {
		candles, history := 15.0, 2.0
		mark, historyMark := 8.0, 2.0
		index, historyIndex := 8.0, 1.0
		rubikOI, rubikLSAcc := 2.0, 1.8
		rubikTopAcc, rubikTopPos := 1.8, 1.8
		if cfg, err := LoadConfig(); err == nil {
			candles, history = cfg.CandlesRPS, cfg.HistoryCandlesRPS
			mark, historyMark = cfg.MarkCandlesRPS, cfg.HistoryMarkCandlesRPS
			index, historyIndex = cfg.IndexCandlesRPS, cfg.HistoryIndexCandlesRPS
			rubikOI, rubikLSAcc = cfg.RubikOpenInterestRPS, cfg.RubikLSAccountRPS
			rubikTopAcc, rubikTopPos = cfg.RubikTopLSAccountRPS, cfg.RubikTopLSPositionRPS
		}
		limits.candles = rate.NewLimiter(rate.Limit(candles), 1)
		limits.history = rate.NewLimiter(rate.Limit(history), 1)
		limits.markCandles = rate.NewLimiter(rate.Limit(mark), 1)
		limits.historyMark = rate.NewLimiter(rate.Limit(historyMark), 1)
		limits.indexCandles = rate.NewLimiter(rate.Limit(index), 1)
		limits.historyIndex = rate.NewLimiter(rate.Limit(historyIndex), 1)
		limits.rubikOI = rate.NewLimiter(rate.Limit(rubikOI), 1)
		limits.rubikLSAcc = rate.NewLimiter(rate.Limit(rubikLSAcc), 1)
		limits.rubikTopAcc = rate.NewLimiter(rate.Limit(rubikTopAcc), 1)
		limits.rubikTopPos = rate.NewLimiter(rate.Limit(rubikTopPos), 1)
	})
	switch path {
	case pathHistoryCandles:
		return limits.history
	case pathMarkPriceCandles:
		return limits.markCandles
	case pathHistoryMarkPriceCandles:
		return limits.historyMark
	case pathIndexCandles:
		return limits.indexCandles
	case pathHistoryIndexCandles:
		return limits.historyIndex
	case pathRubikOpenInterest:
		return limits.rubikOI
	case pathRubikLSAccount:
		return limits.rubikLSAcc
	case pathRubikTopLSAccount:
		return limits.rubikTopAcc
	case pathRubikTopLSPosition:
		return limits.rubikTopPos
	default:
		return limits.candles
	}
}

// admit 在发 K 线请求前等令牌；等的时间超过本次调用剩下的时间就按限速报错（外层据此放慢）。
func admit(ctx context.Context, path string) error {
	if err := limiterFor(path).Wait(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: OKX %s 的进程级限速等待超过本次请求的剩余时间", marketdata.ErrRateLimited, path)
	}
	return nil
}

var (
	defaultClientOnce sync.Once
	defaultClient     *httpclient.HTTPClient
)

// sharedHTTPClient 是没有传入客户端时进程共用的 HTTP 客户端（复用连接）。
func sharedHTTPClient() *httpclient.HTTPClient {
	defaultClientOnce.Do(func() { defaultClient = httpclient.NewHTTPClient() })
	return defaultClient
}
