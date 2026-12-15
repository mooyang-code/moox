package exchange

const (
	// StatusTrading、StatusLive 是各交易所表示可交易的状态值（币安/模拟盘为 TRADING，OKX 为 live）。
	StatusTrading = "TRADING"
	StatusLive    = "live"
	// StatusDelisted 是本地标的表在确认标的已从交易所下架（全量列表不再返回，或接口返回标的不存在）时写入的非可交易状态；
	// 保留标的行本身不删除，供历史订单、持仓估值与下架名单匹配继续引用。
	StatusDelisted = "DELISTED"
)

// TradableStatuses 返回表示标的可交易的状态集合，供 SQL 过滤与内存判定共用同一口径。
func TradableStatuses() []string {
	return []string{StatusTrading, StatusLive}
}

// StatusTradable 报告标的状态是否可交易：币安、模拟盘是 TRADING，OKX 是 live。
// 各处判断标的能不能下单、能不能补买都用它，不再各写一份。
func StatusTradable(status string) bool {
	return status == StatusTrading || status == StatusLive
}
