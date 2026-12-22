package operator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/exposure"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"trpc.group/trpc-go/trpc-go/log"
)

// 清仓下单：永续与现货各自的平仓、子单号、子单历史统计与交易规则校验。

// errWaitingBalance：账户在等余额确认，本轮暂停下单，属可重试。
var errWaitingBalance = errors.New("账户等待余额确认，本轮暂停下单")

// flattenNewOrderReserve 是剩余预算不足时不再发新单的余量，留给结果落库和收尾同步。
const flattenNewOrderReserve = time.Second

// flattenMaxUnfilled 是清仓、减仓、下架清仓在一个标的上连续零成交的子单上限，到了就按终结处理、要人工看，不无限下单。
const flattenMaxUnfilled = 20

// flattenChildHistory 是清仓动作在一个标的上已结束的子单历史。
type flattenChildHistory struct {
	// finished 是本动作在这个标的上已结束的子单总数（不分起点）：并进子单号的哈希，保证每笔的号不同。
	finished int
	// zeroFilled 是其中一股都没成交的笔数（不分起点）；earlierFilled 是本轮起点之前就已结束且有成交的笔数。加密市场
	// 清仓、减仓的尝试序号是两者之和：本轮里结束的有成交子单不换号——持仓还没同步时按旧数量再下，会命中原号而不下单，
	// 避免重复减仓；同一个动作号重试的新一轮开头已经重新同步过，之前成交过的单要换号，否则相同数量永远下不出去。
	zeroFilled    int
	earlierFilled int
	// lastRejected、rejectReason 说明这一轮（起点之后）最近一笔是否被交易所拒绝；unfilled 是这一轮最近连续一股都没成交的笔数。
	lastRejected bool
	rejectReason string
	unfilled     int
	// lastFinishedAt 是最近一笔结束的时间（任何一轮），用来控制两笔 IOC 之间的最小间隔。
	lastFinishedAt time.Time
}

// loadFlattenChildHistory 读本动作在这个标的上已结束的子单。被拒和连续未成交只统计这一轮起点之后创建的子单：
// 同一个动作号在 FAILED、PARTIAL 之后重试会重新记起点，让重试真的重新来过；起点之前的子单只影响号和间隔。
func (s *Service) loadFlattenChildHistory(ctx context.Context, plan *flattenPlan, tradingAccountID string, key exchange.SymbolKey) (flattenChildHistory, error) {
	records, err := s.Store.ListOrdersForLane(
		ctx, plan.spaceID, tradingAccountID, key,
		string(orderdomain.OwnerOperator), plan.actionID,
	)
	if err != nil {
		return flattenChildHistory{}, err
	}
	var finished []store.OrderRecord
	for _, current := range records {
		if orderdomain.State(current.State).Terminal() {
			finished = append(finished, current)
		}
	}
	sort.SliceStable(finished, func(i, j int) bool {
		if !finished[i].CreatedAt.Equal(finished[j].CreatedAt) {
			return finished[i].CreatedAt.Before(finished[j].CreatedAt)
		}
		return finished[i].OrderID < finished[j].OrderID
	})
	history := flattenChildHistory{finished: len(finished)}
	var thisRound []store.OrderRecord
	for _, current := range finished {
		if filled, parseErr := decimalOrZero(current.FilledQuantity); parseErr == nil && filled.Cmp(shared.Zero()) <= 0 {
			history.zeroFilled++
		} else if current.CreatedAt.UnixMilli() < plan.attemptStart && current.FinishedAt > 0 && current.FinishedAt < plan.attemptStart {
			// 本轮起点之前下单并结束的成交单，两个时间都要早于起点：结束时间是交易所的成交时间，本机时钟偏快时本轮刚成交的单
			// 也会早于起点；只看创建时间又会把上一轮遗留、本轮才成交的单算进来。两种情况下持仓还没同步就会重复下单。
			history.earlierFilled++
		}
		at := current.CreatedAt
		if current.FinishedAt > 0 {
			at = time.UnixMilli(current.FinishedAt)
		}
		if at.After(history.lastFinishedAt) {
			history.lastFinishedAt = at
		}
		if current.CreatedAt.UnixMilli() >= plan.attemptStart {
			thisRound = append(thisRound, current)
		}
	}
	if n := len(thisRound); n > 0 && thisRound[n-1].State == string(orderdomain.Rejected) && !localCapacityReject(thisRound[n-1]) {
		history.lastRejected, history.rejectReason = true, thisRound[n-1].RejectReason
	}
	for index := len(thisRound) - 1; index >= 0; index-- {
		filled, parseErr := decimalOrZero(thisRound[index].FilledQuantity)
		if parseErr != nil || filled.Cmp(shared.Zero()) > 0 {
			break
		}
		// 休市前一刻发出、休市时被模拟撮合撤掉的单不是一次真正的尝试，下个时段继续。
		if thisRound[index].RejectCode == string(orderdomain.RejectCodeOutOfSession) {
			continue
		}
		history.unfilled++
	}
	return history, nil
}

// localCapacityReject 报告拒单是否是提交前在本地判定的资金不足、只减仓无效（还没发给交易所，SubmittedAt 为 0；按结构化 RejectCode 判断）。
// 它们与 Place 的口径一致：持仓、余额可能只是还没同步，按零成交换号重试、到上限才终结，不当成交易所的确定性拒绝。
func localCapacityReject(record store.OrderRecord) bool {
	return record.SubmittedAt == 0 &&
		(record.RejectCode == string(orderdomain.RejectCodeInsufficientFunds) ||
			record.RejectCode == string(orderdomain.RejectCodeReduceOnly))
}

// checkFlattenAttempt 判断加密市场清仓、减仓这一笔能不能下：最近一笔被交易所拒绝（同样的单再发还是拒绝），
// 或这一轮连续 flattenMaxUnfilled 笔零成交（已过期、已撤销、本地校验没过）是终结错误；其余零成交的换号重试。
func checkFlattenAttempt(history flattenChildHistory) error {
	switch {
	case history.lastRejected:
		return flattenFinal{fmt.Errorf("清仓的订单被拒绝：%s", history.rejectReason)}
	case history.unfilled >= flattenMaxUnfilled:
		return flattenFinal{fmt.Errorf("清仓连续 %d 笔订单一股都没成交，需要人工处理", history.unfilled)}
	}
	return nil
}

// checkStockFlattenAttempt 判断 A 股清仓、减仓这一笔能不能下：
//   - 停牌、卖出时跌停（现价在跌停价且没有买一）：一股都卖不出，按可重试处理，下一轮再看，由清仓动作的 30 分钟期限兜底；
//     和“当日买入，次日可卖”不同，后者在当天怎么重试都卖不了，按终结处理；
//   - 最近一笔被拒绝，或这一轮连续 flattenMaxUnfilled 笔零成交（休市时被撤掉的不算）：终结。
func checkStockFlattenAttempt(history flattenChildHistory, side exchange.Side, quote Quote) error {
	switch {
	case quote.Halted:
		return manualFailureError{message: "停牌，复牌后再卖", cause: ErrInvalidCommand}
	case side == exchange.SideSell && quote.LimitDown.Cmp(shared.Zero()) > 0 && quote.Price.Cmp(quote.LimitDown) <= 0 &&
		quote.Bid.Cmp(shared.Zero()) <= 0:
		return manualFailureError{message: "跌停，没有买一，打开后再卖", cause: ErrInvalidCommand}
	case side == exchange.SideBuy && quote.LimitUp.Cmp(shared.Zero()) > 0 && quote.Price.Cmp(quote.LimitUp) >= 0 &&
		quote.Ask.Cmp(shared.Zero()) <= 0:
		return manualFailureError{message: "涨停，没有卖一，打开后再买", cause: ErrInvalidCommand}
	case history.lastRejected:
		return flattenFinal{fmt.Errorf("清仓的订单被拒绝：%s", history.rejectReason)}
	case history.unfilled >= flattenMaxUnfilled:
		return flattenFinal{fmt.Errorf("清仓连续 %d 笔限价单一股都没成交，需要人工处理", history.unfilled)}
	}
	return nil
}

// waitFlattenReady 在每笔清仓子单前等账户就绪：实盘每笔成交都会关闭准入，等轻量同步确认余额后才能下下一笔。
// 等待中的未就绪不算错误；预算不够就返回 false，结束本轮，由下一轮继续。
func (s *Service) waitFlattenReady(ctx context.Context, spaceID, tradingAccountID string) bool {
	for {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < flattenNewOrderReserve {
			return false
		}
		account, err := s.Store.GetTradingAccount(ctx, spaceID, tradingAccountID)
		if err != nil {
			return false
		}
		if account.Ready {
			return true
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func (s *Service) flattenSwap(
	ctx context.Context,
	plan *flattenPlan,
	scope flattenScope,
	account store.TradingAccountRecord,
	result *FlattenAccountResult,
	reasons map[string]flattenReason,
) {
	positions, err := s.Store.ListPositions(
		ctx, plan.spaceID, account.TradingAccountID, exchange.SymbolKey{},
	)
	if err != nil {
		result.addError(err)
		return
	}
	instruments, err := s.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
	if err != nil {
		result.addError(err)
		return
	}
	index := exposure.Index(instruments, account.SettlementAsset)
	settings := scope.settings
	// 这里不走 exposure.ManagedSwapPositions：那份口径直接丢掉数量为零、套利对冲腿和找不到标的的持仓，
	// 而清仓要为后两种各记一条原因（只平对冲腿时还要告警），单笔数量解析失败也只跳过这一笔，所以逐笔自己过滤。
	for _, position := range positions {
		quantity, parseErr := shared.ParseDecimal(position.SignedQuantity)
		if parseErr != nil {
			result.addError(parseErr)
			continue
		}
		if quantity.IsZero() {
			continue
		}
		symbolKey := exchange.NewSymbolKey(position.MarketType, position.ExchangeSymbol)
		key := symbolKey.String()
		instrument, found := index.Symbol(symbolKey)
		if !found {
			// 标的表里都没有它：收窄范围时无从判断是不是范围内的，跳过；整组清仓记终结原因。
			if !scope.narrow() {
				reasons[key] = flattenReason{text: "持仓没有对应的可交易标的", final: true}
			}
			continue
		}
		if !scope.includes(instrument.InstrumentID) {
			continue
		}
		// 套利底仓的永续对冲腿不参与清仓，与执行器一致：平掉它会留下没对冲的底仓现货。
		// 但只平这一个标的而它正是对冲腿（下架的恰好是对冲腿）时不能静默当作平完：记一条终结原因，
		// 动作以部分完成结束（剩余统计里报出终结原因）并告警，由人决定怎么处理。
		if settings.IsArbitrageBase(instrument.BaseAsset) {
			if scope.instrumentID != "" {
				log.Warnf("交易关注项：下架清仓的标的 %s 是套利底仓的永续对冲腿，不自动平仓，需要人工处理（账户 %s）",
					instrument.InstrumentID, account.TradingAccountID)
			}
			continue
		}
		// 减仓只处理登记过的持仓，并只减到目标数量；整组清仓的目标是零。
		target, inScope := scope.target(account.TradingAccountID, instrument.InstrumentID)
		if !inScope {
			continue
		}
		quantity = excess(quantity, target)
		if quantity.IsZero() {
			continue
		}
		// 范围内但已经不可交易（例如下架）：记终结原因，不空转。
		if !exposure.Tradable(instrument, account.SettlementAsset) {
			reasons[key] = flattenReason{text: "持仓没有对应的可交易标的", final: true}
			continue
		}
		// 永续平仓单 reduceOnly，不查最小名义金额，只有数量不符合交易所规则才平不掉。
		if reason := quantityRuleReason(quantity.Abs(), instrument); reason != "" {
			reasons[key] = flattenReason{text: reason, final: true}
			continue
		}
		side := exchange.SideSell
		if quantity.IsNegative() {
			side = exchange.SideBuy
		}
		if !s.waitFlattenReady(ctx, plan.spaceID, account.TradingAccountID) {
			result.addError(&orderapp.AccountExecutionError{TradingAccountID: account.TradingAccountID, Operation: "flatten_wait_ready", Err: errWaitingBalance})
			return
		}
		if err := s.placeOrContinueFlattenChild(
			ctx, plan, account, instrument, side, quantity.Abs(), result,
		); err != nil {
			reasons[key] = flattenReason{text: err.Error(), final: isFlattenFinal(err)}
			if !result.notePacing(err) { // 间隔未到只是等一等，不是错误
				result.addError(err)
			}
		}
	}
}

func (s *Service) flattenSpot(
	ctx context.Context,
	plan *flattenPlan,
	scope flattenScope,
	account store.TradingAccountRecord,
	result *FlattenAccountResult,
	reasons map[string]flattenReason,
) {
	instruments, err := s.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
	if err != nil {
		result.addError(err)
		return
	}
	managed, err := s.Store.ManagedAssets(ctx, plan.spaceID, account.TradingAccountID)
	if err != nil {
		result.addError(err)
		return
	}
	index := exposure.Index(instruments, account.SettlementAsset)
	// 某个资产的余额读不出来只记一笔错误：其余受管现货照常清仓，
	// 不然一笔脏余额会让整个账户在清仓里整批跳过、看起来像已经平完了。
	holdings, holdingsErr := exposure.ManagedSpotHoldings(account, managed)
	if holdingsErr != nil {
		result.addError(holdingsErr)
	}
	for _, holding := range holdings {
		key := "asset:" + holding.Asset
		total := holding.Total
		balanceTotal := total
		instrument, found := index.Spot(holding.Asset)
		if !found {
			if !scope.narrow() {
				reasons[key] = flattenReason{text: "资产没有对应结算资产的标的", final: true}
			}
			continue
		}
		if !scope.includes(instrument.InstrumentID) {
			continue
		}
		// 减仓只卖出超出目标数量的部分，整组清仓的目标是零。
		target, inScope := scope.target(account.TradingAccountID, instrument.InstrumentID)
		if !inScope {
			continue
		}
		total = excess(total, target)
		if total.Cmp(shared.Zero()) <= 0 {
			continue
		}
		if !exposure.Tradable(instrument, account.SettlementAsset) {
			reasons[key] = flattenReason{text: "资产没有对应结算资产的标的", final: true}
			continue
		}
		quote, quoteErr := s.Prices.LatestPrice(
			ctx, account.TradingAccountID, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol),
		)
		price := shared.Zero()
		if quoteErr == nil {
			price = quote.Price
			if result.quotes == nil {
				result.quotes = make(map[string]shared.Decimal)
			}
			result.quotes[holding.Asset] = price
		}
		// 零头按总量判断，不算剩余，由剩余统计列进 Dust。
		if exposure.SpotDust(total, price, instrument) {
			continue
		}
		if quoteErr != nil {
			reasons[key] = flattenReason{text: quoteErr.Error()}
			result.addError(&orderapp.AccountExecutionError{TradingAccountID: account.TradingAccountID, Operation: "flatten_quote", Err: quoteErr})
			continue
		}
		available := holding.Available
		step, _, ruleErr := instrument.BaseQuantityRules()
		if ruleErr != nil {
			reasons[key] = flattenReason{text: ruleErr.Error(), final: true}
			result.addError(flattenFinal{ruleErr})
			continue
		}
		var quantity shared.Decimal
		if exchange.RuleFor(instrument.MarketType).BoardLot {
			// 整手市场（股票）：和目标执行器同一个卖出规则，卖出全部可卖数量时零股一次卖完；T+1 的场所（A 股）只因 T+1 卖不出的部分
			// （当日买入 = 总数 − 冻结 − 可卖）这一轮不再重试，原因写明。
			quantity, _ = targetapp.SellQuantity(instrument, total, available)
			if quantity.IsZero() {
				bought := balanceTotal.Sub(holding.Locked).Sub(available)
				if later, _ := targetapp.SellQuantity(instrument, total, available.Add(bought)); exchange.RuleAt(instrument.Exchange, instrument.MarketType).T1 &&
					bought.Cmp(shared.Zero()) > 0 && !later.IsZero() {
					reasons[key] = flattenReason{text: "当日买入，次日可卖", final: true}
					continue
				}
				reasons[key] = flattenReason{text: "可用余额不足，部分余额仍被挂单占用"}
				continue
			}
		} else {
			// 总量不是零头而可用余额卖不出去，说明还有余额被挂单占着，下一轮再试。
			// 减仓只卖超出目标数量的部分（此时 total 已经是超出部分）。
			if available.Cmp(total) > 0 {
				available = total
			}
			quantity = shared.FloorToStep(available, step)
			if quantityRuleReason(quantity, instrument) != "" || exposure.SpotDust(quantity, price, instrument) {
				reasons[key] = flattenReason{text: "可用余额不足，部分余额仍被挂单占用"}
				continue
			}
		}
		if !s.waitFlattenReady(ctx, plan.spaceID, account.TradingAccountID) {
			result.addError(&orderapp.AccountExecutionError{TradingAccountID: account.TradingAccountID, Operation: "flatten_wait_ready", Err: errWaitingBalance})
			return
		}
		if err := s.placeOrContinueFlattenChildWithQuote(
			ctx, plan, account, instrument,
			exchange.SideSell, quantity, quote, result,
		); err != nil {
			reasons[key] = flattenReason{text: err.Error(), final: isFlattenFinal(err)}
			if !result.notePacing(err) {
				result.addError(err)
			}
		}
	}
}

func (s *Service) placeOrContinueFlattenChild(
	ctx context.Context,
	plan *flattenPlan,
	account store.TradingAccountRecord,
	instrument store.InstrumentRecord,
	side exchange.Side,
	quantity shared.Decimal,
	result *FlattenAccountResult,
) error {
	quote, err := s.Prices.LatestPrice(
		ctx, account.TradingAccountID, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol),
	)
	if err != nil {
		return &orderapp.AccountExecutionError{TradingAccountID: account.TradingAccountID, Operation: "flatten_quote", Err: err}
	}
	return s.placeOrContinueFlattenChildWithQuote(
		ctx, plan, account, instrument, side, quantity, quote, result,
	)
}

func (s *Service) placeOrContinueFlattenChildWithQuote(
	ctx context.Context,
	plan *flattenPlan,
	account store.TradingAccountRecord,
	instrument store.InstrumentRecord,
	side exchange.Side,
	quantity shared.Decimal,
	quote Quote,
	result *FlattenAccountResult,
) error {
	rule := exchange.RuleFor(instrument.MarketType)
	history, err := s.loadFlattenChildHistory(ctx, plan, account.TradingAccountID, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol))
	if err != nil {
		return err
	}
	attempt := history.zeroFilled + history.earlierFilled
	if plan.orderPolicy.countAllFinished || rule.QuoteGuards {
		attempt = history.finished
	}
	clientOrderID := flattenClientOrderIDForSpec(
		plan.actionID,
		account.TradingAccountID,
		exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol),
		side,
		quantity,
		attempt,
	)
	existing, found, err := s.flattenChild(
		ctx, plan.spaceID, account.TradingAccountID,
		plan.actionID, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol), clientOrderID,
	)
	if err != nil {
		return err
	}
	if found {
		result.ChildOrderIDs = appendUnique(
			result.ChildOrderIDs, existing.OrderID,
		)
		switch orderdomain.State(existing.State) {
		case orderdomain.Pending:
			if plan.isPastDeadline() {
				if _, err = s.Orders.DiscardPending(ctx, plan.spaceID, existing.OrderID); err != nil {
					return err
				}
				return flattenFinal{errDelistDeadlinePassed}
			}
			_, err = s.Orders.Submit(ctx, plan.spaceID, existing.OrderID)
			return err
		case orderdomain.Submitting, orderdomain.SubmitUnknown:
			_, err = s.Orders.ResolveUnknown(ctx, plan.spaceID, existing.OrderID)
			return err
		case orderdomain.Canceling, orderdomain.CancelUnknown:
			_, err = s.Orders.RecoverCancel(ctx, plan.spaceID, existing.OrderID)
			return err
		default:
			return nil
		}
	}
	// 每笔新单之前都看截止时间：一轮里前面的单耗掉时间，过了截止时间后面的就不再下。
	if plan.isPastDeadline() {
		return flattenFinal{errDelistDeadlinePassed}
	}
	if plan.orderPolicy.checkAttempt != nil {
		if err := plan.orderPolicy.checkAttempt(history, instrument, side, quote); err != nil {
			return err
		}
	}
	spec := orderdomain.OrderSpec{
		ClientOrderSpec: orderdomain.ClientOrderSpec{
			TradingAccountID: account.TradingAccountID,
			ClientOrderID:    clientOrderID,
			InstrumentID:     instrument.InstrumentID, Type: exchange.OrderTypeMarket,
			Side: side, Quantity: quantity,
		},
		ReferencePrice: quote.Price, ReferencePriceAt: quote.UpdatedAt,
		ReducePositionOnly: rule.ReduceOnly,
		Owner: orderdomain.OrderOwner{
			Type: orderdomain.OwnerOperator, OwnerID: plan.actionID,
			LogicalAccountID: plan.logicalAccountID,
		},
	}
	spec.PositionSide = rule.PositionSide
	if plan.orderPolicy.forceLimitIOC || rule.QuoteGuards {
		// 3% 滑点可能超出交易所的价格偏离限制（币安 PERCENT_PRICE、A 股价格笼子），和目标执行器的伪市价单用同一个夹价函数，免得被拒。
		// 股票没有市价单：清仓同样发限价 IOC，再截到涨跌停价之间（A 股），并对齐到价位表（港股）。
		limit := targetapp.ClampToPriceBand(delistLimitPrice(quote.Price, side, instrument.PriceTick), targetapp.CageBasis(quote, side), side, instrument)
		limit = targetapp.ClampToPriceLimits(limit, quote)
		limit = exchange.RuleAt(instrument.Exchange, instrument.MarketType).SnapPrice(limit, side)
		spec.Type, spec.FillPolicy, spec.LimitPrice = exchange.OrderTypeLimit, exchange.FillPolicyIOC, &limit
	}
	placed, err := s.Orders.Place(ctx, plan.spaceID, spec)
	if err != nil {
		// 资金不足（预留不足时也返回它）和只减仓被拒可能只是持仓、余额还没同步，按可重试处理。
		if orderapp.IsPermanentValidationError(err) &&
			!errors.Is(err, orderapp.ErrInsufficientFunds) && !errors.Is(err, orderapp.ErrReduceOnly) {
			return flattenFinal{err}
		}
		return err
	}
	result.ChildOrderIDs = appendUnique(
		result.ChildOrderIDs, string(placed.ID),
	)
	_, err = s.Orders.Submit(ctx, plan.spaceID, string(placed.ID))
	if err == nil && plan.orderPolicy.onSubmitted != nil {
		plan.orderPolicy.onSubmitted(result)
	}
	return err
}

func (s *Service) flattenChild(
	ctx context.Context,
	spaceID string,
	tradingAccountID string,
	actionID string,
	key exchange.SymbolKey,
	clientOrderID string,
) (store.OrderRecord, bool, error) {
	records, err := s.Store.ListOrdersForLane(
		ctx, spaceID, tradingAccountID, key,
		string(orderdomain.OwnerOperator), actionID,
	)
	if err != nil {
		return store.OrderRecord{}, false, err
	}
	var active []store.OrderRecord
	var matching *store.OrderRecord
	for _, current := range records {
		if current.OwnerType == string(orderdomain.OwnerOperator) &&
			current.OwnerID == actionID {
			if !orderdomain.State(current.State).Terminal() {
				active = append(active, current)
			}
			if current.ClientOrderID == clientOrderID {
				value := current
				matching = &value
			}
		}
	}
	if len(active) > 1 {
		return store.OrderRecord{}, false,
			fmt.Errorf("multiple active flatten children exist for %s", key)
	}
	if len(active) == 1 {
		return active[0], true, nil
	}
	if matching != nil {
		return *matching, true, nil
	}
	return store.OrderRecord{}, false, nil
}

// flattenClientOrderIDForSpec 生成清仓子单的客户端订单号：固定 32 位（"mf" + 30 位十六进制），所有交易所都不超过
// （OKX 的 clOrdId 上限 32 位）。下架清仓的第几次尝试并进哈希输入，不能再往后面拼后缀把号拼长。
func flattenClientOrderIDForSpec(
	actionID string,
	accountID string,
	key exchange.SymbolKey,
	side exchange.Side,
	quantity shared.Decimal,
	attempt int,
) string {
	sum := sha256.Sum256([]byte(
		actionID + "\x00" + accountID + "\x00" + key.String() + "\x00" +
			string(side) + "\x00" + quantity.String() + "\x00" + strconv.Itoa(attempt),
	))
	return "mf" + hex.EncodeToString(sum[:15])
}

func quantityRuleReason(
	quantity shared.Decimal,
	instrument store.InstrumentRecord,
) string {
	step, minimum, err := instrument.BaseQuantityRules()
	if err != nil {
		return err.Error()
	}
	if quantity.Cmp(shared.Zero()) <= 0 ||
		quantity.Cmp(minimum) < 0 ||
		!quantity.Div(step).IsInteger() {
		return "数量低于最小值或不符合步长"
	}
	return ""
}
