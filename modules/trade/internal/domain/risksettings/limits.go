package risksettings

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

// 下单前上限的硬上限：没设置时取它，只防异常数据。
const (
	HardMaxSymbolWeight = "10"
	HardMaxGrossWeight  = "20"
	HardMaxLeverage     = "20"
)

// LimitsDocument 是下单前上限的 JSON 形态，数值用字符串小数；没写的字段表示没设置。
type LimitsDocument struct {
	MaxSymbolWeight string            `json:"max_symbol_weight,omitempty"`
	MaxGrossWeight  string            `json:"max_gross_weight,omitempty"`
	MaxLeverage     string            `json:"max_leverage,omitempty"`
	HourlyCapSpot   map[string]string `json:"hourly_cap_spot,omitempty"`
	HourlyCapSwap   map[string]string `json:"hourly_cap_swap,omitempty"`
}

// Limits 是解析后的下单前上限：权重与杠杆为 0、每小时额度为 nil 表示没设置。
type Limits struct {
	MaxSymbolWeight shared.Decimal
	MaxGrossWeight  shared.Decimal
	MaxLeverage     shared.Decimal
	// HourlyCapSpot、HourlyCapSwap：键是内部标的 ID 或 "*"（默认值），值是每个自然小时累计下单金额的上限。
	HourlyCapSpot map[string]shared.Decimal
	HourlyCapSwap map[string]shared.Decimal
}

// ParseLimits 严格解析库里的上限设置；空串当作空对象。
func ParseLimits(raw string) (Limits, error) {
	var document LimitsDocument
	if err := shared.DecodeStrictObject(raw, &document); err != nil {
		return Limits{}, fmt.Errorf("下单前上限：%w", err)
	}
	return document.limits()
}

// CanonicalLimits 校验文档并返回写库用的规范 JSON。
func CanonicalLimits(document LimitsDocument) (Limits, string, error) {
	limits, err := document.limits()
	if err != nil {
		return Limits{}, "", err
	}
	encoded, err := json.Marshal(limits.Document())
	if err != nil {
		return Limits{}, "", err
	}
	return limits, string(encoded), nil
}

// Document 返回上限的 JSON 形态。
func (l Limits) Document() LimitsDocument {
	text := func(value shared.Decimal) string {
		if value.Cmp(shared.Zero()) <= 0 {
			return ""
		}
		return value.String()
	}
	return LimitsDocument{
		MaxSymbolWeight: text(l.MaxSymbolWeight), MaxGrossWeight: text(l.MaxGrossWeight), MaxLeverage: text(l.MaxLeverage),
		HourlyCapSpot: capsDocument(l.HourlyCapSpot), HourlyCapSwap: capsDocument(l.HourlyCapSwap),
	}
}

// Empty 报告是不是什么都没设置。
func (l Limits) Empty() bool {
	return l.MaxSymbolWeight.IsZero() && l.MaxGrossWeight.IsZero() && l.MaxLeverage.IsZero() && !l.HasHourlyCaps()
}

// MergeLimits 按字段覆盖合并：组合覆盖里设置了的字段取覆盖，否则取空间默认。
func MergeLimits(defaults, overrides Limits) Limits {
	merged := defaults
	if !overrides.MaxSymbolWeight.IsZero() {
		merged.MaxSymbolWeight = overrides.MaxSymbolWeight
	}
	if !overrides.MaxGrossWeight.IsZero() {
		merged.MaxGrossWeight = overrides.MaxGrossWeight
	}
	if !overrides.MaxLeverage.IsZero() {
		merged.MaxLeverage = overrides.MaxLeverage
	}
	if len(overrides.HourlyCapSpot) > 0 {
		merged.HourlyCapSpot = overrides.HourlyCapSpot
	}
	if len(overrides.HourlyCapSwap) > 0 {
		merged.HourlyCapSwap = overrides.HourlyCapSwap
	}
	return merged
}

// SymbolWeight 返回单标的权重上限。
func (l Limits) SymbolWeight() shared.Decimal { return orHard(l.MaxSymbolWeight, HardMaxSymbolWeight) }

// GrossWeight 返回总敞口上限（权益的倍数）。
func (l Limits) GrossWeight() shared.Decimal { return orHard(l.MaxGrossWeight, HardMaxGrossWeight) }

// Leverage 返回杠杆上限。
func (l Limits) Leverage() shared.Decimal { return orHard(l.MaxLeverage, HardMaxLeverage) }

func orHard(value shared.Decimal, hard string) shared.Decimal {
	if value.IsZero() {
		return shared.MustDecimal(hard)
	}
	return value
}

// HasHourlyCaps 报告是否配置了任何每小时上限；没配置时调用方不必查订单表。
func (l Limits) HasHourlyCaps() bool { return len(l.HourlyCapSpot) > 0 || len(l.HourlyCapSwap) > 0 }

// HourlyCap 返回标的的每小时累计下单金额上限：先找标的自己的设置，再找 "*"；没有设置返回 false（不限）。
// 现货和股票用现货项，合约用合约项。
func (l Limits) HourlyCap(market, instrumentID string) (shared.Decimal, bool) {
	caps := l.HourlyCapSwap
	if exchange.RuleFor(market).PositionFromBalance {
		caps = l.HourlyCapSpot
	}
	if limit, ok := caps[strings.ToUpper(instrumentID)]; ok {
		return limit, true
	}
	limit, ok := caps["*"]
	return limit, ok
}

func (d LimitsDocument) limits() (Limits, error) {
	var limits Limits
	for _, field := range []struct {
		raw, label, hard string
		target           *shared.Decimal
	}{
		{d.MaxSymbolWeight, "单标的权重上限", HardMaxSymbolWeight, &limits.MaxSymbolWeight},
		{d.MaxGrossWeight, "总敞口上限", HardMaxGrossWeight, &limits.MaxGrossWeight},
		{d.MaxLeverage, "杠杆上限", HardMaxLeverage, &limits.MaxLeverage},
	} {
		raw := strings.TrimSpace(field.raw)
		if raw == "" {
			continue
		}
		value, err := shared.ParseDecimal(raw)
		if err != nil || value.Cmp(shared.Zero()) <= 0 || value.Cmp(shared.MustDecimal(field.hard)) > 0 {
			return Limits{}, fmt.Errorf("%s必须大于 0 且不超过 %s", field.label, field.hard)
		}
		*field.target = value
	}
	var err error
	if limits.HourlyCapSpot, err = hourlyCaps(d.HourlyCapSpot, exchange.SuffixSpot, "现货", true); err != nil {
		return Limits{}, err
	}
	if limits.HourlyCapSwap, err = hourlyCaps(d.HourlyCapSwap, exchange.SuffixSwap, "合约", false); err != nil {
		return Limits{}, err
	}
	return limits, nil
}

// stockCode 是股票内部标的 ID 的格式：代码加四个字母的交易所 MIC，如 600519.XSHG、00700.XHKG、AAPL.XNAS；美股代码可以带点（BRK.B.XNYS）。
var stockCode = regexp.MustCompile(`^[0-9A-Z][0-9A-Z.]*\.[A-Z]{4}$`)

// hourlyCaps 校验每小时上限：键必须是 "*" 或以 -suffix（标的 ID 后缀 SPOT、SWAP）结尾的内部标的 ID（大小写不限，统一转大写后不能重复），值大于 0。
func hourlyCaps(raw map[string]string, suffix, label string, allowStock bool) (map[string]shared.Decimal, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	caps := make(map[string]shared.Decimal, len(raw))
	for key, value := range raw {
		normalized := strings.ToUpper(strings.TrimSpace(key))
		validKey := normalized == "*" || strings.HasSuffix(normalized, "-"+suffix) || allowStock && stockCode.MatchString(normalized)
		if !validKey {
			hint := "BTC-USDT-" + suffix
			if allowStock {
				hint += " 或 600519.XSHG"
			}
			return nil, fmt.Errorf("%s每小时上限的键 %q 必须是 * 或形如 %s 的内部标的 ID", label, key, hint)
		}
		if _, duplicated := caps[normalized]; duplicated {
			return nil, fmt.Errorf("%s每小时上限的键 %q 重复（标的 ID 不区分大小写）", label, key)
		}
		limit, err := shared.ParseDecimal(value)
		if err != nil || limit.Cmp(shared.Zero()) <= 0 {
			return nil, fmt.Errorf("%s每小时上限 %s 必须是大于 0 的数字", label, key)
		}
		caps[normalized] = limit
	}
	return caps, nil
}

func capsDocument(caps map[string]shared.Decimal) map[string]string {
	if len(caps) == 0 {
		return nil
	}
	document := make(map[string]string, len(caps))
	for key, limit := range caps {
		document[key] = limit.String()
	}
	return document
}
