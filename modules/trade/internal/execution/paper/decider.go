package paper

import (
	"context"
	"errors"
	"fmt"
	"time"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

type DeciderAdapters interface {
	Adapter(string) (execution.ExecutionAdapter, error)
}

// Decider is the shared production and simulation matching policy.
type Decider struct {
	Store    *store.Store
	Adapters DeciderAdapters
	// Exchanges 提供场所的交易时段，撮合报价的新鲜度按它判断；为空时全天按时段内处理。
	Exchanges execution.ExchangeCatalog
	Now       func() time.Time
}

func (d *Decider) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *Decider) Decide(ctx context.Context, candidate store.OrderRecord) (Decision, error) {
	adapter, adapterErr := d.Adapters.Adapter(candidate.TradingAccountID)
	if adapterErr != nil {
		return Decision{}, adapterErr
	}
	paperConfig, configErr := d.Store.GetPaperAccountConfig(ctx, candidate.SpaceID, candidate.TradingAccountID)
	if configErr != nil {
		return Decision{}, storageError(configErr)
	}
	account, accountErr := d.Store.GetTradingAccountByID(ctx, candidate.TradingAccountID)
	if accountErr != nil {
		return Decision{}, storageError(accountErr)
	}
	rule := exchange.RuleAt(account.Exchange, candidate.MarketType)
	if rule.QuoteGuards {
		// 报价带停牌和涨跌停的市场（股票）：停牌，或没有对手价（涨停没有卖一、跌停没有买一）时成交不了。吃单整笔撤掉，
		// 执行器按现有逻辑提高滑点后重试；GTC 限价单继续挂着。首次撮合用的是下单时记下的价格，这里也要看实时盘口。
		quote, quoteErr := adapter.GetQuote(ctx, exchange.NewSymbolKey(candidate.MarketType, candidate.ExchangeSymbol))
		if quoteErr != nil {
			return Decision{}, fmt.Errorf("paper reference quote unavailable: %w", quoteErr)
		}
		if reason := noCounterparty(exchange.Side(candidate.Side), quote); reason != "" {
			if candidate.TimeInForce == string(exchange.FillPolicyGTC) {
				return Decision{Rest: true}, nil
			}
			return Decision{Cancel: true, RejectCode: orderdomain.RejectCodePriceLimit, Reason: reason}, nil
		}
	}
	isMarket := candidate.OrderType == string(exchange.OrderTypeMarket)
	isLimit := candidate.OrderType == string(exchange.OrderTypeLimit)
	// 挂单后成交（maker）：GTC 限价单第一次撮合没能成交、已经挂在盘口，之后才被对手成交。
	resting := isLimit && candidate.TimeInForce == string(exchange.FillPolicyGTC) && !candidate.FirstMatchPending
	slippage := shared.Zero()
	// 滑点只用在吃单上：市价单（没有冻结成交价时）和下单当时就可成交的限价单。
	if (isMarket && candidate.PaperExecutionPrice == nil) || (isLimit && candidate.FirstMatchPending) {
		if paperConfig.SlippageBPS != "" {
			parsed, parseErr := shared.ParseDecimal(paperConfig.SlippageBPS)
			if parseErr != nil || parsed.IsNegative() || parsed.Cmp(shared.MustDecimal("10000")) >= 0 {
				return Decision{}, fmt.Errorf("paper: invalid slippage bps %q", paperConfig.SlippageBPS)
			}
			slippage = parsed
		}
	}
	// book 是撮合依据的价格：市价单是下单时冻结的成交价（已含滑点），或实时卖一/买一加滑点；
	// 限价单是对手方最优价（买单看卖一、卖单看买一，不含滑点），第一次撮合用下单时记下的，挂单后再撮合看实时行情。
	book := shared.Zero()
	if isMarket && candidate.PaperExecutionPrice != nil {
		parsed, parseErr := shared.ParseDecimal(*candidate.PaperExecutionPrice)
		if parseErr == nil && parsed.Cmp(shared.Zero()) > 0 {
			book = parsed
		}
	}
	if isLimit && candidate.FirstMatchPending {
		if parsed, parseErr := shared.ParseDecimal(candidate.ReferencePrice); parseErr == nil && parsed.Cmp(shared.Zero()) > 0 {
			book = parsed
		}
	}
	if book.Cmp(shared.Zero()) <= 0 {
		quote, quoteErr := adapter.GetQuote(ctx, exchange.NewSymbolKey(candidate.MarketType, candidate.ExchangeSymbol))
		if quoteErr == nil && !strictQuoteFresh(d.Exchanges, account.Exchange, quote.SourceTime, d.now(), matchQuoteMaxAge) {
			quoteErr = errors.New("paper public quote is stale")
		}

		if quoteErr == nil {
			// 市价单直接按实时行情加滑点成交；限价单这里只取对手方最优价，成交价在下面按限价规则定。
			bookSlippage := shared.Zero()
			if isMarket {
				bookSlippage = slippage
			}
			book, quoteErr = MarketExecutionPrice(exchange.Side(candidate.Side), quote, bookSlippage)
		}
		if quoteErr != nil {
			return Decision{}, fmt.Errorf("paper reference quote unavailable: %w", quoteErr)
		}
		if book.Cmp(shared.Zero()) <= 0 {
			return Decision{}, errors.New("paper reference quote is empty")
		}
	}
	price := book
	if isLimit && candidate.LimitPrice != nil {
		limit, parseErr := shared.ParseDecimal(*candidate.LimitPrice)
		if parseErr != nil {
			return Decision{Cancel: true, RejectCode: orderdomain.RejectCodePriceLimit, Reason: "paper limit price invalid"}, nil
		}
		if !LimitMarketable(exchange.Side(candidate.Side), limit, book) {
			if candidate.TimeInForce == string(exchange.FillPolicyGTC) {
				return Decision{Rest: true}, nil
			}
			return Decision{Cancel: true, RejectCode: orderdomain.RejectCodePriceLimit, Reason: "paper limit order is not marketable"}, nil
		}
		if resting {
			// 已挂在盘口的限价单被对手吃掉时按自己的限价成交：市场后来穿过限价，也不会得到更好的价格。
			price = limit
		} else {
			// 下单当时就可成交：按当时的卖一/买一加滑点吃单，但不会比限价更差。
			price = limitTakerPrice(exchange.Side(candidate.Side), book, slippage, limit)
		}
	}
	fee := shared.Zero()
	feeAsset := candidate.ReservedAsset
	role := "TAKER"
	if resting {
		role = "MAKER"
	}
	if paperConfig.TakerFeeRate == "" {
		paperConfig.TakerFeeRate = "0"
	}
	feeRateRaw := paperConfig.TakerFeeRate
	if role == "MAKER" && paperConfig.MakerFeeRate != "" {
		feeRateRaw = paperConfig.MakerFeeRate
	}
	feeRate, feeErr := shared.ParseDecimal(feeRateRaw)
	if feeErr != nil || feeRate.IsNegative() {
		return Decision{}, fmt.Errorf("paper: invalid fee rate %q", feeRateRaw)
	}
	notional := price.Mul(shared.MustDecimal(candidate.Quantity))
	fee = notional.Mul(feeRate)
	if rule.Fee != nil {
		// 场所有自己的费用函数（A 股：最低佣金、卖出印花税、过户费；港股：最低佣金、双边印花税、交易费、征费、股份交收费）：
		// 佣金比例取 taker 费率字段，和下单预留、下单容量用同一个函数。
		takerRate, rateErr := shared.ParseDecimal(paperConfig.TakerFeeRate)
		if rateErr != nil || takerRate.IsNegative() {
			return Decision{}, fmt.Errorf("paper: invalid fee rate %q", paperConfig.TakerFeeRate)
		}
		fee = rule.Fee(exchange.Side(candidate.Side), notional, takerRate)
	}
	realizedPnL := shared.Zero()
	if rule.PositionFromBalance {
		// 现货、股票手续费按成交额（报价币）计价：扣费币种必须是交易对的报价币，而不是账户结算币，
		// 否则 USDT 结算账户在 ETH/BTC 上会把 BTC 计价的手续费记成 USDT。
		instrument, instrumentErr := d.Store.GetInstrumentByIDForAccount(ctx, account.SpaceID, account.TradingAccountID, candidate.InstrumentID)
		if instrumentErr != nil {
			return Decision{}, storageError(instrumentErr)
		}
		if instrument.QuoteAsset != "" {
			feeAsset = instrument.QuoteAsset
		}
	} else if account.SettlementAsset != "" {
		feeAsset = account.SettlementAsset
	}
	sufficient, fundsErr := paperFundsSufficient(ctx, adapter, candidate, account, price, fee)
	if fundsErr != nil {
		return Decision{}, fundsErr
	}
	if !sufficient {
		return Decision{Cancel: true, RejectCode: orderdomain.RejectCodeInsufficientFunds, Reason: "paper reservation insufficient at match"}, nil
	}
	if !rule.PositionFromBalance {
		position, found, positionErr := d.Store.GetPosition(ctx, account.SpaceID, account.TradingAccountID, exchange.NewSymbolKey(candidate.MarketType, candidate.ExchangeSymbol), string(exchange.PositionSideNet))
		if positionErr != nil {
			return Decision{}, storageError(positionErr)
		}
		if found {
			positionQty := decimalOrZero(position.SignedQuantity)
			closeQty := decimalOrZero(candidate.Quantity)
			if positionQty.Abs().Cmp(closeQty) < 0 {
				closeQty = positionQty.Abs()
			}
			if !positionQty.IsZero() && !closeQty.IsZero() && ((positionQty.Cmp(shared.Zero()) > 0 && candidate.Side == string(exchange.SideSell)) || (positionQty.Cmp(shared.Zero()) < 0 && candidate.Side == string(exchange.SideBuy))) {
				direction := shared.MustDecimal("1")
				if positionQty.IsNegative() {
					direction = direction.Neg()
				}
				realizedPnL = price.Sub(decimalOrZero(position.EntryPrice)).Mul(closeQty).Mul(direction)
			}
		}
	}
	return Decision{Fill: exchange.Fill{
		ExchangeTradeID: candidate.TradingAccountID + ":" + candidate.ClientOrderID,
		ExchangeOrderID: candidate.ExchangeOrderID, ClientOrderID: candidate.ClientOrderID,
		Market:         exchange.MarketType(candidate.MarketType),
		ExchangeSymbol: candidate.ExchangeSymbol,
		Side:           exchange.Side(candidate.Side), PositionSide: exchange.PositionSide(candidate.PositionSide),
		Quantity: decimalOrZero(candidate.Quantity), Price: price, Fee: fee, RealizedPnL: realizedPnL,
		FeeAsset: feeAsset, SettlementAsset: feeAsset, LiquidityRole: role,
		TradedAt: d.now(),
	}}, nil
}

// matchQuoteMaxAge 是时段内撮合报价的最长时延。
const matchQuoteMaxAge = 10 * time.Second

// noCounterparty 返回有涨跌停的市场里这一方向成交不了的原因：停牌；买单没有卖一（涨停）；卖单没有买一（跌停）。能成交时返回空串。
func noCounterparty(side exchange.Side, quote execution.MarketQuote) string {
	switch {
	case quote.Halted:
		return "停牌"
	case side == exchange.SideBuy && quote.Ask.Cmp(shared.Zero()) <= 0:
		return "没有卖一，成交不了"
	case side == exchange.SideSell && quote.Bid.Cmp(shared.Zero()) <= 0:
		return "没有买一，成交不了"
	}
	return ""
}

// limitTakerPrice 是可立即成交的限价单的吃单价：对手方最优价加滑点，买单不高于限价、卖单不低于限价。
func limitTakerPrice(side exchange.Side, book, slippageBPS, limit shared.Decimal) shared.Decimal {
	factor := slippageBPS.Div(shared.MustDecimal("10000"))
	if side == exchange.SideBuy {
		price := book.Mul(shared.MustDecimal("1").Add(factor))
		if price.Cmp(limit) > 0 {
			return limit
		}
		return price
	}
	price := book.Mul(shared.MustDecimal("1").Sub(factor))
	if price.Cmp(limit) < 0 {
		return limit
	}
	return price
}

// paperFundsSufficient 判断按成交价撮合时资金还够不够：只看要花钱的单子——合约开仓看可用资金，现货、股票买单看冻结币种的可用余额，
// 都把本单剩余的冻结加回去。合约只减仓单和现货、股票卖单动用的是已有仓位或已冻结的资产本身，不看资金，也不读快照。
// 快照只含余额、冻结、T+1 锁定和合约保证金、浮盈亏，不给现货、股票持仓估值：账户里别的持仓取不到价不会让买单撮合失败。
func paperFundsSufficient(
	ctx context.Context,
	adapter execution.ExecutionAdapter,
	candidate store.OrderRecord,
	account store.TradingAccountRecord,
	price, fee shared.Decimal,
) (bool, error) {
	rule := exchange.RuleFor(candidate.MarketType)
	spends := rule.UsesMargin || (rule.PositionFromBalance && candidate.Side == string(exchange.SideBuy))
	if candidate.ReduceOnly || !spends {
		return true, nil
	}
	reserved, err := shared.ParseDecimal(candidate.RemainingReservedQuantity)
	if err != nil {
		return false, nil
	}
	quantity, err := shared.ParseDecimal(candidate.Quantity)
	if err != nil {
		return false, nil
	}
	required := price.Mul(quantity).Add(fee)
	if rule.UsesMargin {
		leverage := account.LeverageSettings[candidate.InstrumentID]
		if leverage == "" && account.ExecutionMode == string(exchange.ExecutionModePaper) {
			leverage = account.LeverageSettings["*"]
		}
		parsedLeverage, leverageErr := shared.ParseDecimal(leverage)
		if leverageErr != nil || parsedLeverage.Cmp(shared.Zero()) <= 0 {
			return false, nil
		}
		required = price.Mul(quantity).Div(parsedLeverage).Add(fee)
	}
	snapshot, err := adapter.GetAccountSnapshot(ctx)
	if err != nil {
		return false, err
	}
	if rule.UsesMargin {
		return snapshot.AvailableFunds.Add(reserved).Cmp(required) >= 0, nil
	}
	for _, balance := range snapshot.Balances {
		if balance.Asset == candidate.ReservedAsset {
			return balance.Available.Add(reserved).Cmp(required) >= 0, nil
		}
	}
	return false, nil
}
