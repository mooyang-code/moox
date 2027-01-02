package marketdata

import (
	"fmt"
	"math"
	"strings"
	"time"
)

type NormalizedKline struct {
	SubjectID      string
	ProviderID     string
	SourceID       string
	ProviderSymbol string
	Frequency      string
	BarStart       time.Time
	BarEnd         time.Time
	Open           float64
	High           float64
	Low            float64
	Close          float64
	// Volume 是成交量（股票是股，crypto 是基础币数量）；Amount 是按标的交易币种计的成交额（crypto 是报价成交量）。
	Volume float64
	Amount float64
	// AmountEstimated 标记上游不给成交额、Amount 是数据源估算的值（A 股腾讯：收盘价 × 成交量；美股 CNBC：每根 1M 的
	// 成交量 × 开高低收均价之和）：照常写入 amount，并写 amount_quality=estimated。
	AmountEstimated bool
	TradeCount      int64
	// TradeCountMissing 标记来源不提供成交笔数（OKX）：现货、永续的行不写 trade_num（不写 0，免得被当成真实值）。
	// 为假时不进 JSON，各数据源记录的 K 线基线保持原样。
	TradeCountMissing   bool    `json:",omitempty"`
	TakerBuyVolume      float64 `json:",omitempty"`
	TakerBuyQuoteVolume float64 `json:",omitempty"`
	// HasTakerBuy 显式标记来源提供主动买入成交量/成交额（目前仅币安现货与永续）：
	// 默认零值为 false（安全默认缺失），确保 OKX、股票及未来新增数据源不会因忘设布尔值而把缺失静默写成 0。
	HasTakerBuy       bool `json:",omitempty"`
	ProviderTimestamp time.Time
	FetchedAt         time.Time
	RequestID         string
	// Extra 是这根 K 线上的附加字段（字段 ID → 值）：只有写入目标选中的字段才由采集管线填入；
	// 没取、或来源在这一根上没有值的字段不出现。
	Extra map[string]FieldValue
}

func ValidateNormalizedKline(kline NormalizedKline) error {
	if strings.TrimSpace(kline.SubjectID) == "" {
		return fmt.Errorf("subject_id is required")
	}
	if strings.TrimSpace(kline.ProviderID) == "" {
		return fmt.Errorf("provider_id is required")
	}
	if strings.TrimSpace(kline.ProviderSymbol) == "" {
		return fmt.Errorf("provider_symbol is required")
	}
	frequency, err := ParseFrequency(kline.Frequency)
	if err != nil {
		return err
	}
	duration := frequency.Duration()
	if frequency == FrequencyMonth {
		if !isUTCTime(kline.BarStart) || kline.BarStart.Day() != 1 || kline.BarStart.Hour() != 0 || kline.BarStart.Minute() != 0 || kline.BarStart.Second() != 0 || kline.BarStart.Nanosecond() != 0 {
			return fmt.Errorf("bar_start must be the first UTC day of a calendar month")
		}
	} else if duration <= 0 {
		return fmt.Errorf("%w: frequency %q has no duration", ErrUnsupportedFrequency, frequency)
	}
	if frequency != FrequencyMonth && !isValidBarStart(kline.BarStart, duration) {
		if duration > 30*time.Minute && duration < 24*time.Hour {
			return fmt.Errorf("bar_start must be aligned to %s bucket", frequency)
		}
		return fmt.Errorf("bar_start must be a UTC %s bucket", frequency)
	}
	if !kline.BarEnd.Equal(frequency.BarEnd(kline.BarStart)) {
		return fmt.Errorf("bar_end must equal bar_start + %s", frequency)
	}
	for _, field := range []struct {
		name  string
		value float64
		min   float64
	}{
		{name: "open", value: kline.Open, min: math.SmallestNonzeroFloat64},
		{name: "high", value: kline.High, min: math.SmallestNonzeroFloat64},
		{name: "low", value: kline.Low, min: math.SmallestNonzeroFloat64},
		{name: "close", value: kline.Close, min: math.SmallestNonzeroFloat64},
		{name: "volume", value: kline.Volume, min: 0},
		{name: "amount", value: kline.Amount, min: 0},
	} {
		if !isFinite(field.value) {
			return fmt.Errorf("%s must be finite", field.name)
		}
		if field.value < field.min || (field.min > 0 && field.value == 0) {
			return fmt.Errorf("%s must be positive", field.name)
		}
	}
	if kline.TradeCount < 0 {
		return fmt.Errorf("trade_count must be non-negative")
	}
	if kline.HasTakerBuy {
		for _, field := range []struct {
			name  string
			value float64
		}{
			{name: "taker_buy_volume", value: kline.TakerBuyVolume},
			{name: "taker_buy_quote_volume", value: kline.TakerBuyQuoteVolume},
		} {
			if !isFinite(field.value) {
				return fmt.Errorf("%s must be finite", field.name)
			}
			if field.value < 0 {
				return fmt.Errorf("%s must be non-negative", field.name)
			}
		}
	}
	if kline.High < maxFloat(kline.Open, kline.Close, kline.Low) {
		return fmt.Errorf("high must be >= open/close/low")
	}
	if kline.Low > minFloat(kline.Open, kline.Close, kline.High) {
		return fmt.Errorf("low must be <= open/close/high")
	}
	if !isUTCTime(kline.ProviderTimestamp) || !isUTCTime(kline.FetchedAt) {
		return fmt.Errorf("provider_timestamp and fetched_at must be UTC")
	}
	if strings.TrimSpace(kline.RequestID) == "" {
		return fmt.Errorf("request_id is required")
	}
	return nil
}

func isFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// isValidBarStart 检查 K 线开始时间是否落在合法的分桶边界上：
// 日线及以上（>= 24h）与短日内周期（<= 30m）要求精确的 UTC 桶边界；
// 大于 30 分钟的日内周期（如 1h）允许半点对齐，以覆盖有交易时段市场（如 A 股上午 09:30/10:30 即 01:30Z/02:30Z）按交易时钟切出的小时线。
func isValidBarStart(value time.Time, duration time.Duration) bool {
	if duration > 30*time.Minute && duration < 24*time.Hour {
		return isUTCBucket(value, 30*time.Minute)
	}
	return isUTCBucket(value, duration)
}

func isUTCBucket(value time.Time, duration time.Duration) bool {
	return isUTCTime(value) && value.Truncate(duration).Equal(value)
}

func isUTCTime(value time.Time) bool {
	return !value.IsZero() && value.Location() == time.UTC
}

func maxFloat(values ...float64) float64 {
	maxValue := values[0]
	for _, value := range values[1:] {
		if value > maxValue {
			maxValue = value
		}
	}
	return maxValue
}

func minFloat(values ...float64) float64 {
	minValue := values[0]
	for _, value := range values[1:] {
		if value < minValue {
			minValue = value
		}
	}
	return minValue
}
