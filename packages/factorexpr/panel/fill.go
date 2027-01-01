// Package panel 提供因子计算面板的统一构建与缺期填充规则。
//
// 生产因子引擎（modules/factor）、离线因子工具（packages/factorexpr/tool）与外部离线研究平台
// 共用本包的填充规则与两层存在掩码语义：
//  1. 内部填充行在 exec.Panel 中标记为 Present=true、Filled=true、RealPresent=false（且虚拟列 is_filled=1）：
//     时序滚动窗口可连续使用填充值；截面算子绝不将填充行计入样本（逐行变换类输出 NaN，聚合广播类仅基于真实行计算并广播给填充行）；
//  2. 独立维护 RealPresent 掩码，仅真实源行为 true，用于因子结果行输出与策略帧装配。
package panel

import "strings"

const (
	// FilledColumn 是因子表达式可引用的虚拟列：内部填充行为 1，真实源行为 0。
	FilledColumn = "is_filled"
	// CloseField 是 FillPrevClose 填充规则引用的收盘价列名。
	CloseField = "close"
	// UniverseObserved 与 UniverseCurrent 是线上引擎、离线因子工具与快照研究共用的截面标的范围标识。
	UniverseObserved = "observed"
	UniverseCurrent  = "current"
)

// FillRule 描述单条序列在 [firstReal, lastReal] 之间缺失网格周期的填充规则。
type FillRule string

const (
	FillPrev      FillRule = "prev"
	FillPrevClose FillRule = "prev_close"
	FillZero      FillRule = "zero"
)

// ParseFillRule 解析列属性里的 fill 配置；未识别时返回 ok=false。
func ParseFillRule(raw string) (FillRule, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(FillPrev):
		return FillPrev, true
	case string(FillPrevClose):
		return FillPrevClose, true
	case string(FillZero):
		return FillZero, true
	default:
		return "", false
	}
}

// DefaultFillRule 返回字段未配置 fill 属性时的默认缺期填充规则，
// 与生产 seriesstore.fillRow 保持单一口径：
//   - open/high/low/close 取上一期收盘价（prev_close）；
//   - 成交量/成交额/笔数等量类字段填 0（zero）；
//   - 其余字段取上一期本列值（prev）。
func DefaultFillRule(name string) FillRule {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "open", "high", "low", "close":
		return FillPrevClose
	case "volume", "quote_volume", "amount", "turnover", "turnover_rate", "trades", "trade_num", "trade_count", "num_trades", "count",
		"taker_buy_volume", "taker_buy_quote_volume", "taker_buy_base_volume":
		return FillZero
	default:
		return FillPrev
	}
}

// ResolveFillRule 结合列级 fill 属性覆盖与默认规则，返回最终生效的填充规则。
func ResolveFillRule(name, override string) FillRule {
	if rule, ok := ParseFillRule(override); ok {
		return rule
	}
	return DefaultFillRule(name)
}
