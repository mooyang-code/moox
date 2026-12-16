package execution

import (
	"context"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

type MarketQuote struct {
	Bid        shared.Decimal
	Ask        shared.Decimal
	Last       shared.Decimal
	SourceTime time.Time
	// LimitUp、LimitDown 是涨停价、跌停价（绝对价），只有有涨跌停的市场（A 股）才有；零值表示没有。
	LimitUp   shared.Decimal
	LimitDown shared.Decimal
	// Halted 为真表示标的停牌（或已退市），不能下单。
	Halted bool
}

// QuotePrefetcher 是能一次取一批报价的行情来源才实现的能力（A 股腾讯快照一次最多 60 只）：
// 换算目标、模拟盘估值前先把要用的标的一次取回，之后逐个取价命中缓存，不再逐个请求。
type QuotePrefetcher interface {
	PrefetchQuotes(ctx context.Context, keys []exchange.SymbolKey) error
}

// PrefetchQuotes 在来源支持时批量预取报价；不支持或预取失败都不报错，之后逐个取价时照常处理失败。
func PrefetchQuotes(ctx context.Context, source any, keys []exchange.SymbolKey) {
	if prefetcher, ok := source.(QuotePrefetcher); ok && len(keys) > 0 {
		_ = prefetcher.PrefetchQuotes(ctx, keys)
	}
}

// PartialInstrumentMarketSource 由“标的列表按账户模式过滤、仅返回该市场子集”的适配器实现
// （例如币安统一账户的现货跳过不允许杠杆交易的标的）。会话在持久化标的列表时不对这些市场把未出现的行标成已下架，
// 避免在共享的 t_trade_instruments 表里误伤同交易所其他普通账户或模拟账户。
type PartialInstrumentMarketSource interface {
	IsPartialInstrumentMarket(market exchange.MarketType) bool
}

// IsPartialInstrumentMarket 报告来源在指定市场上是否只返回子集标的列表。
func IsPartialInstrumentMarket(source any, market exchange.MarketType) bool {
	partial, ok := source.(PartialInstrumentMarketSource)
	return ok && partial.IsPartialInstrumentMarket(market)
}

type MarketDataSource interface {
	LoadInstruments(context.Context) ([]exchange.Instrument, error)
	GetQuote(context.Context, exchange.SymbolKey) (MarketQuote, error)
}

type ReferencePriceSource interface {
	GetReferencePrice(context.Context, exchange.SymbolKey) (exchange.ReferencePrice, error)
}

// PublicMarketData 是场所公共行情源（不需要密钥）：提供标的列表、盘口报价与参考价；
// 批量预取（QuotePrefetcher）、资金费率（FundingRateSource）按需实现。
type PublicMarketData interface {
	MarketDataSource
	ReferencePriceSource
}

// FundingRateSource 是能查永续合约历史资金费率的场所才实现的公共行情能力（不需要密钥），模拟盘用它结算资金费。
type FundingRateSource interface {
	// ListFundingRates 返回 [start, end]（含两端）内 symbols 里这些合约的结算记录，不保证顺序；分页由实现负责，返回的是完整结果。
	// symbols 里合约的记录格式不对要报错；其他合约的记录不解析，格式不对只记日志跳过，不能让无关合约的坏数据挡住结算。
	ListFundingRates(ctx context.Context, start, end time.Time, symbols []string) ([]exchange.FundingRate, error)
}

// FundingRatesOf 返回适配器真实具备的资金费率来源：没有实现或 CapabilityProbe 报告不支持（如币安现货）时返回 nil。
func FundingRatesOf(adapter any) FundingRateSource {
	if !Supports(adapter, CapabilityFundingRates) {
		return nil
	}
	return adapter.(FundingRateSource)
}

// CorporateActionSnapshot 是行情快照里用于模拟盘除权除息检查的昨收价（除权参考价）、原始快照时间与停牌/退市状态。
type CorporateActionSnapshot struct {
	PrevClose shared.Decimal
	QuoteTime time.Time
	Halted    bool
}

// PrevDailyClose 是上海日期严格早于当日的最后一根不复权日线收盘价及其交易日期（YYYY-MM-DD）。
type PrevDailyClose struct {
	TradeDate string
	Price     shared.Decimal
}

// CorporateActionSource 是支持模拟盘除权除息检查的公共行情能力（仅 A 股实现）。
type CorporateActionSource interface {
	GetCorporateActionSnapshot(ctx context.Context, key exchange.SymbolKey) (CorporateActionSnapshot, error)
	GetPrevTradingDayClose(ctx context.Context, instrumentID string, todayDate string) (PrevDailyClose, error)
}

// CorporateActionsOf 返回适配器真实具备的除权除息行情来源：未实现或 CapabilityProbe 报告不支持时返回 nil。
func CorporateActionsOf(adapter any) CorporateActionSource {
	if !Supports(adapter, CapabilityCorporateAction) {
		return nil
	}
	return adapter.(CorporateActionSource)
}
