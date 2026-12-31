package marketfetch

import (
	"math"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
)

const (
	// DerivedInputMarkClose 是供 FieldDeriver 派生 mark_basis 的内部输入键（不写进 Storage）。
	DerivedInputMarkClose = "__mark_close"
	// DerivedInputIndexClose 是供 FieldDeriver 派生 premium_index 的内部输入键（OKX 等无独立溢价指数 K 线的交易所使用，不写进 Storage）。
	DerivedInputIndexClose = "__index_close"
)

var basisFieldFrequencies = []string{"5m", "15m", "30m", "1h", "1d"}

// BasisFieldSpecs 是永续溢价指数与标记基差附加字段的统一规格定义：
//   - premium_index：无量纲永续溢价指数（币安直采 /fapi/v1/premiumIndexKlines 收盘值；OKX 由 (close - index_close) / index_close 派生）；
//   - mark_basis：无量纲标记基差，由 (close - mark_close) / mark_close 派生，正值表示永续收盘高于标记价，负值表示贴水。
//
// 适用 5m、15m、30m、1h、1d（与资金费一致，避开 1m 高频额外 REST 权重与 1w/1mo 长周期）；
// fill=prev：两者是收盘截面的状态比率而非单根事件冲量，缺行时沿用上一根而非补 0。
func BasisFieldSpecs() []marketdata.FieldSpec {
	freqs := append([]string(nil), basisFieldFrequencies...)
	return []marketdata.FieldSpec{
		{ID: domain.FieldPremiumIndex, Name: "永续溢价指数", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: freqs},
		{ID: domain.FieldMarkBasis, Name: "标记基差", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: freqs},
	}
}

// SupportsBasisFrequency 报告频率是否属于溢价/基差字段的适用频率。
func SupportsBasisFrequency(raw string) bool {
	want, err := marketdata.ParseFrequency(raw)
	if err != nil {
		return false
	}
	for _, candidate := range basisFieldFrequencies {
		if parsed, parseErr := marketdata.ParseFrequency(candidate); parseErr == nil && parsed == want {
			return true
		}
	}
	return false
}

// DeriveBasisRatio 计算 (barClose - refClose) / refClose；任一输入非正或非有限值，或商溢出为非有限值时返回 false（该列留空）。
func DeriveBasisRatio(barClose, refClose float64) (marketdata.FieldValue, bool) {
	if !(barClose > 0) || !(refClose > 0) || math.IsInf(barClose, 0) || math.IsInf(refClose, 0) {
		return marketdata.FieldValue{}, false
	}
	ratio := (barClose - refClose) / refClose
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return marketdata.FieldValue{}, false
	}
	return marketdata.DoubleField(ratio), true
}
