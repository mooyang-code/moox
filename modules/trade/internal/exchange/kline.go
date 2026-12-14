package exchange

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

// PublicKlinePageTimeout 是公开 K 线单页请求的超时；一次查询翻多页时每页单独计，整次查询的总上限由调用方的 ctx 决定。
const PublicKlinePageTimeout = 4 * time.Second

// Kline 表示单根公开 K 线（OHLCV，OpenTime/CloseTime 均为 Unix 毫秒）。
type Kline struct {
	OpenTime  int64
	CloseTime int64
	Open      string
	High      string
	Low       string
	Close     string
	Volume    string
}

// KlineQuery 描述一次无需密钥的公开 K 线查询。
type KlineQuery struct {
	Exchange   Exchange
	MarketType MarketType
	Symbol     string
	Interval   string
	StartTime  int64
	EndTime    int64
	Limit      int
}

// PublicKlineClient 提供无需账户密钥的公开 K 线查询能力。
type PublicKlineClient interface {
	FetchKlines(ctx context.Context, q KlineQuery) ([]Kline, error)
}

// KlineIntervalDuration 校验并解析支持的公开 K 线周期（1m、15m、1h、4h、1d）。
func KlineIntervalDuration(interval string) (time.Duration, error) {
	switch strings.TrimSpace(interval) {
	case "1m":
		return time.Minute, nil
	case "15m":
		return 15 * time.Minute, nil
	case "1h":
		return time.Hour, nil
	case "4h":
		return 4 * time.Hour, nil
	case "1d":
		return 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("不支持的 K 线周期 %q（仅支持 1m、15m、1h、4h、1d）", interval)
	}
}

// ValidateKline 校验单根公开 K 线的时间戳与 OHLCV 数值合法性，防止上游脏数据绕过回退并污染缓存。
func ValidateKline(k Kline) error {
	if k.OpenTime <= 0 {
		return fmt.Errorf("kline open_time must be positive: %d", k.OpenTime)
	}
	if k.CloseTime < k.OpenTime {
		return fmt.Errorf("kline close_time %d must not be before open_time %d", k.CloseTime, k.OpenTime)
	}
	zero := shared.Zero()
	parsePositive := func(name, val string) (shared.Decimal, error) {
		dec, err := shared.ParseDecimal(val)
		if err != nil {
			return zero, fmt.Errorf("invalid kline %s %q: %w", name, val, err)
		}
		if dec.Cmp(zero) <= 0 {
			return zero, fmt.Errorf("kline %s must be positive: %s", name, val)
		}
		return dec, nil
	}
	openDec, err := parsePositive("open", k.Open)
	if err != nil {
		return err
	}
	highDec, err := parsePositive("high", k.High)
	if err != nil {
		return err
	}
	lowDec, err := parsePositive("low", k.Low)
	if err != nil {
		return err
	}
	closeDec, err := parsePositive("close", k.Close)
	if err != nil {
		return err
	}
	if highDec.Cmp(lowDec) < 0 ||
		highDec.Cmp(openDec) < 0 ||
		highDec.Cmp(closeDec) < 0 ||
		lowDec.Cmp(openDec) > 0 ||
		lowDec.Cmp(closeDec) > 0 {
		return fmt.Errorf("kline OHLC order invalid: open=%s high=%s low=%s close=%s", k.Open, k.High, k.Low, k.Close)
	}
	vol, err := shared.ParseDecimal(k.Volume)
	if err != nil {
		return fmt.Errorf("invalid kline volume %q: %w", k.Volume, err)
	}
	if vol.Cmp(zero) < 0 {
		return fmt.Errorf("kline volume must not be negative: %s", k.Volume)
	}
	return nil
}
