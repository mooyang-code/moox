package engine

// 年龄剔除的明细原因：ReasonAgedOutMax 是已通过 max_age_bars、不再算新标的；ReasonAgeMarkets 是 age_markets: all 的规则里
// 标的没在全部绑定市场列出，或某个市场本期整体不可用。
const (
	ReasonAgedOutMax = "aged_out_max"
	ReasonAgeMarkets = "age_markets"
)
