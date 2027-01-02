package marketfetch

import (
	"encoding/json"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
)

// TakerBuyFieldSpecs 是币安现货与 U 本位永续专属的主动买入量/额附加字段规格定义：
//   - taker_buy_volume：主动买入成交量（基础币数量，随 REST/WS K 线内联返回）；
//   - taker_buy_quote_volume：主动买入成交额（计价币金额，随 REST/WS K 线内联返回）。
//
// fill=zero：属于量类字段（与 packages/factorexpr/panel/fill.go 的 FillZero 严格一致），缺期填充为 0 而非沿用前值；
// 仅按币安专属附加字段登记，不加进全市场通用的 KlineOutputFields，避免股票与 OKX 数据集多出空列。
func TakerBuyFieldSpecs(frequencies []string) []marketdata.FieldSpec {
	freqs := append([]string(nil), frequencies...)
	return []marketdata.FieldSpec{
		{ID: domain.FieldTakerBuyVolume, Name: "主动买入成交量", Group: marketdata.GroupTrading, Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: freqs},
		{ID: domain.FieldTakerBuyQuoteVolume, Name: "主动买入成交额", Group: marketdata.GroupTrading, Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: freqs},
	}
}

// IsTakerBuyField 判断字段 ID 是否为随 K 线内联返回的币安主动买入量/额附加字段。
func IsTakerBuyField(fieldID string) bool {
	switch strings.ToLower(strings.TrimSpace(fieldID)) {
	case domain.FieldTakerBuyVolume, domain.FieldTakerBuyQuoteVolume:
		return true
	default:
		return false
	}
}

func requestWantsTakerBuy(req Request) bool {
	hasAny := func(fields []string) bool {
		return domain.HasOutputField(fields, domain.FieldTakerBuyVolume) ||
			domain.HasOutputField(fields, domain.FieldTakerBuyQuoteVolume)
	}
	for _, target := range req.Targets {
		if target.OutputFields == "" {
			continue
		}
		var selected []string
		if json.Unmarshal([]byte(target.OutputFields), &selected) == nil && hasAny(selected) {
			return true
		}
	}
	for _, item := range req.Items {
		if hasAny(item.OutputFields) {
			return true
		}
	}
	return false
}
