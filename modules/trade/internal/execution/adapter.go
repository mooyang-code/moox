package execution

import (
	"context"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

// ExecutionAdapter 是每个交易场所（交易所或券商）必须实现的接口。核心流程只依赖它，不做类型断言。
// 按需实现的能力见 AccountEventSource、SymbolConfigurer。
type ExecutionAdapter interface {
	MarketDataSource
	ReferencePriceSource
	ExchangeOrderLookup
	GetAccountSnapshot(context.Context) (exchange.AccountSnapshot, error)
	ListPositionSnapshots(context.Context) ([]exchange.Position, error)
	ListOpenOrders(context.Context) ([]exchange.Order, error)
	ListRecentFills(context.Context, exchange.SymbolKey, string) ([]exchange.Fill, string, error)
	// GetOrder 按客户端订单标识查单：调用方可能传入 MooX 原始 client_order_id（如下单对账）
	// 或交易所回传的 128-bit cloid（如成交/订单同步）。使用 cloid 协议的适配器（如 Hyperliquid）
	// 须通过 exchange.ResolveCloid 幂等解析，不得对已是合法 cloid 的入参二次哈希。
	GetOrder(context.Context, exchange.SymbolKey, string) (exchange.Order, error)
	PlaceOrder(context.Context, exchange.OrderRequest) (exchange.Order, error)
	CancelOrder(context.Context, exchange.CancelOrderRequest) (exchange.Order, error)
}

// ExchangeOrderLookup 按交易所订单号查询订单。外部订单可能没有客户端订单号。
type ExchangeOrderLookup interface {
	GetOrderByExchangeID(context.Context, exchange.SymbolKey, string) (exchange.Order, error)
}

// ScopedOpenOrderSource 是挂单查询可以按标的收窄的场所才实现的能力：统一账户现货不传 symbol 的挂单查询
// 按“当前交易中的标的数量”计权重，周期对账改为只查给定标的（每个权重 5）；没有这个能力的适配器照常查全部挂单。
// 返回给定现货标的的挂单和全部合约挂单；其余现货标的上的外部挂单只在会话启动、手动全量同步时才会发现。
type ScopedOpenOrderSource interface {
	ListOpenOrdersForSymbols(context.Context, []exchange.SymbolKey) ([]exchange.Order, error)
}

// BillSource 是能查询资金流水（手续费、资金费、已实现盈亏、划转等）的场所才实现的能力，只读、即查即用。
// 同一个适配器服务多个市场但只有部分支持流水时，通过 CapabilityProbe 的 CapabilityBills 声明。
type BillSource interface {
	ListBills(context.Context, exchange.BillQuery) (exchange.BillPage, error)
}

// SymbolConfigurer 是需要按标的设置杠杆和保证金模式的场所才实现的能力。
type SymbolConfigurer interface {
	SetLeverage(context.Context, exchange.SymbolKey, shared.Decimal) error
	SetMarginMode(context.Context, exchange.SymbolKey, exchange.MarginMode) error
}

// FeeDiscountConfigurer 是支持“用 BNB 抵扣手续费”开关的场所才实现的能力（币安）。
// 普通账户现货、合约各有一个开关，统一账户的合约和现货分别走不同接口；实现要把它们一起设置。
type FeeDiscountConfigurer interface {
	SetBNBFeeDiscount(ctx context.Context, enabled bool) error
	GetBNBFeeDiscount(ctx context.Context) (bool, error)
}

// DustConverter 是支持把小额资产兑换成 BNB 的场所才实现的能力（币安，现货或统一账户的杠杆钱包）。
type DustConverter interface {
	ListDust(ctx context.Context) ([]exchange.DustAsset, error)
	ConvertDust(ctx context.Context, assets []string) (exchange.DustConversion, error)
}
