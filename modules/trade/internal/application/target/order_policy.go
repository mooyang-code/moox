package target

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/ordersettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// laneEnv 是一轮收敛里各标的共用的下单环境：下单设置、报价、权益和本小时已用额度都在一轮里只取一次，
// Converge、HasDifference（过期告警）和待提交子单的重新判断用同一份，结论一致。
type laneEnv struct {
	executor         *Executor
	spaceID          string
	logicalAccountID string
	settings         ordersettings.Settings
	// limits 是组合生效的下单前上限，这里只用每小时额度。
	limits risksettings.Limits
	// quotes 是按需预取的标的报价（键：内部标的 ID）；阈值模式要用金额时才取，取不到的标的没有条目。
	quotes map[string]Quote
	// equity 是现算的组合受管权益（严格口径）；equityKnown 为假表示取不到，EQUITY_RATIO 阈值不生效。
	// equityUncertain 表示只读缓存的查询里取不到权益（缓存缺价、缓存里的价已超龄等），查询据此把结论标成“未知”。
	equity          shared.Decimal
	equityKnown     bool
	equityUncertain bool
	// hourly 是本自然小时已提交的目标子单金额（键：内部标的 ID），配置了每小时上限、第一次要用时才查订单表。
	hourly       map[string]shared.Decimal
	hourlyLoaded bool
	// quoteMissing 记下按金额比较的阈值因为取不到报价而没生效的标的（键：内部标的 ID）。
	// 执行器照常下单；只读缓存的查询（LaneStatuses）据此把结论标成“未知”。
	quoteMissing map[string]bool
	// pairs 是配对的腿，一律不挂单：挂单等成交会被当成没配平，退回单挂着不成交则一直裸露。
	pairs map[string]struct{}
	// retreating 是配对冷却中的腿，只会下退回的单。
	retreating map[string]struct{}
	// suppressOpenCloseResting 为真时禁止建仓与清仓挂单（当前目标或上一份非空正式目标是配对目标，防止退场配对单腿裸露）。
	suppressOpenCloseResting bool
}

func (env *laneEnv) isRetreating(instrumentID string) bool {
	_, ok := env.retreating[instrumentID]
	return ok
}

// errOrderSettingsUnreadable 表示下单设置读不出来：这个组合不下单，原因写进目标。
var errOrderSettingsUnreadable = errors.New("下单设置无法解析")

// loadOrderSettings 读取并严格解析组合的下单设置。保存时已经校验过，读不出来说明数据被改坏。
func loadOrderSettings(logical store.LogicalAccountRecord) (ordersettings.Settings, error) {
	settings, err := ordersettings.Parse(logical.OrderSettingsJSON)
	if err != nil {
		return ordersettings.Settings{}, fmt.Errorf("%w：组合 %s：%v", errOrderSettingsUnreadable, logical.LogicalAccountID, err)
	}
	return settings, nil
}

// newLaneEnv 建立这一轮的下单环境。
func (e *Executor) newLaneEnv(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	settings ordersettings.Settings,
	limits risksettings.Limits,
	members []memberState,
	desired map[string]desiredTarget,
) *laneEnv {
	env := &laneEnv{executor: e, spaceID: spaceID, logicalAccountID: logicalAccountID, settings: settings, limits: limits, quotes: make(map[string]Quote)}
	needsValue := settings.ThresholdMode == ordersettings.ThresholdPositionRatio ||
		settings.ThresholdMode == ordersettings.ThresholdEquityRatio
	if !needsValue {
		return env
	}
	if settings.ThresholdMode == ordersettings.ThresholdEquityRatio && e.Equity != nil {
		// 与换算目标同一个权益函数：成员未就绪、快照过期或权益为 0 时取不到权益，这种阈值就不生效。
		equity, _, err := e.Equity.ResolveLogicalAccountEquity(ctx, spaceID, logicalAccountID)
		switch {
		case err == nil:
			env.equity, env.equityKnown = equity, true
		default:
			// 只读缓存的查询里取不到权益（缓存缺价，或缓存里的价已超过严格口径的有效期）：阈值的结论说不准，
			// 不能让页面显示“还会下单”。执行器自己取实时价，取不到就是取不到，按阈值不生效处理。
			_, env.equityUncertain = exchange.CachedQuotesOnly(ctx)
		}
	}
	// 只有目标和持仓都不为 0 的标的才会用到阈值，其余标的不取报价。
	for _, instrumentID := range laneIDs(desired, members) {
		target, ok := desired[instrumentID]
		if !ok || target.Hold || target.Quantity.IsZero() {
			continue
		}
		for _, member := range members {
			if member.positions[instrumentID].IsZero() {
				continue
			}
			instrument, known := member.instruments[instrumentID]
			if !known {
				continue
			}
			quote, err := e.Prices.LatestPrice(ctx, member.account.TradingAccountID, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol))
			if err == nil && quote.Price.Cmp(shared.Zero()) > 0 {
				env.quotes[instrumentID] = quote
			}
			break
		}
	}
	return env
}

// withinRebalanceThreshold 判断整条标的的差额是否小到不用调。四种模式：
//   - TARGET_RATIO：|目标 − 合计持仓| 不超过 |目标| × r；
//   - POSITION_RATIO：调仓金额低于当前持仓金额 × r；
//   - EQUITY_RATIO：调仓金额低于组合权益 × r；
//   - ALWAYS：每期都调。
//
// 建仓（合计持仓为 0）和清仓（目标为 0）在任何模式下都不受阈值限制；只要有成员持仓和目标反向，也不跳过。
// 按整条标的比较，反向持仓和多成员对冲不会被跳过。需要金额而取不到报价（或权益）时不跳过，宁可多调。
func (env *laneEnv) withinRebalanceThreshold(
	desired shared.Decimal,
	confirmed shared.Decimal,
	members []memberState,
	instrumentID string,
) bool {
	settings := env.settings
	if settings.ThresholdMode == ordersettings.ThresholdAlways {
		return false
	}
	if desired.IsZero() || confirmed.IsZero() {
		return false
	}
	for _, member := range members {
		position := member.positions[instrumentID]
		if !position.IsZero() && !sameSign(position, desired) {
			return false
		}
	}
	diff := desired.Sub(confirmed).Abs()
	switch settings.ThresholdMode {
	case ordersettings.ThresholdTargetRatio:
		return diff.Cmp(desired.Abs().Mul(settings.ThresholdRatio)) <= 0
	case ordersettings.ThresholdPositionRatio:
		quote, ok := env.quotes[instrumentID]
		if !ok {
			env.noteQuoteMissing(instrumentID)
			return false
		}
		return diff.Mul(quote.Price).Cmp(confirmed.Abs().Mul(quote.Price).Mul(settings.ThresholdRatio)) < 0
	case ordersettings.ThresholdEquityRatio:
		if !env.equityKnown {
			if env.equityUncertain {
				env.noteQuoteMissing(instrumentID)
			}
			return false
		}
		quote, ok := env.quotes[instrumentID]
		if !ok {
			env.noteQuoteMissing(instrumentID)
			return false
		}
		return diff.Mul(quote.Price).Cmp(env.equity.Mul(settings.ThresholdRatio)) < 0
	}
	return false
}

// noteQuoteMissing 记下这个标的的阈值因为取不到报价没生效。
func (env *laneEnv) noteQuoteMissing(instrumentID string) {
	if env.quoteMissing == nil {
		env.quoteMissing = make(map[string]bool)
	}
	env.quoteMissing[instrumentID] = true
}

// configuredMinimum 返回这一笔适用的最小下单额（现货、合约各一个值）；不适用时 applies 为假。
// 合约的减仓和清仓不受它限制：低于门槛的剩余仓位也要能平掉。
func (env *laneEnv) configuredMinimum(candidate laneAction) (minimum shared.Decimal, applies bool) {
	if candidate.reducing && exchange.RuleFor(candidate.instrument.MarketType).ReduceOnly {
		return shared.Zero(), false
	}
	minimum = env.settings.MinNotional(candidate.instrument.MarketType)
	return minimum, minimum.Cmp(shared.Zero()) > 0
}

// belowConfiguredMinimum 判断子单金额是否低于设置的最小下单额。交易所自己的最小名义金额另行判断，
// OKX 没有最小名义金额，它的最小数量（minSz）在取整时已经保证金额不低于 minSz × 价格。
func (env *laneEnv) belowConfiguredMinimum(candidate laneAction, quantity, price shared.Decimal) bool {
	minimum, applies := env.configuredMinimum(candidate)
	return applies && quantity.Mul(price).Cmp(minimum) < 0
}

// hourWindow 返回当前时刻所在自然小时（UTC）的起止。
func hourWindow(now time.Time) (start, next time.Time) {
	start = now.UTC().Truncate(time.Hour)
	return start, start.Add(time.Hour)
}

// nextHourRetryDelay 是到下一个整点的等待时间；多等一秒，保证唤醒时已经进入新的一小时。
func nextHourRetryDelay(now time.Time) time.Duration {
	_, next := hourWindow(now)
	return next.Sub(now) + time.Second
}

// submittedNotional 是一笔已提交目标子单计入每小时上限的金额：结束的单按实际成交额，没结束的按全部数量 × 参考价。
// 金额解析失败返回错误：按 0 计会让上限静默放宽。
func submittedNotional(row store.SubmittedTargetOrder) (shared.Decimal, error) {
	price, err := shared.ParseDecimal(row.ReferencePrice)
	if err != nil {
		return shared.Zero(), fmt.Errorf("%s 的已提交子单参考价 %q 无法解析：%w", row.InstrumentID, row.ReferencePrice, err)
	}
	if orderdomain.State(row.State).Terminal() {
		filled, filledErr := shared.ParseDecimal(row.FilledQuantity)
		if filledErr != nil {
			return shared.Zero(), fmt.Errorf("%s 的已提交子单成交量 %q 无法解析：%w", row.InstrumentID, row.FilledQuantity, filledErr)
		}
		if average, averageErr := shared.ParseDecimal(row.AveragePrice); averageErr == nil && average.Cmp(shared.Zero()) > 0 {
			price = average
		}
		return filled.Mul(price), nil
	}
	quantity, err := shared.ParseDecimal(row.Quantity)
	if err != nil {
		return shared.Zero(), fmt.Errorf("%s 的已提交子单数量 %q 无法解析：%w", row.InstrumentID, row.Quantity, err)
	}
	return quantity.Mul(price), nil
}

// hourlyUsed 返回标的本自然小时已提交的金额，第一次调用时按订单表汇总一次。
func (env *laneEnv) hourlyUsed(ctx context.Context, instrumentID string) (shared.Decimal, error) {
	if !env.hourlyLoaded {
		start, next := hourWindow(env.executor.now())
		rows, err := env.executor.Store.ListSubmittedTargetOrders(ctx, env.spaceID, env.logicalAccountID, start.UnixMilli(), next.UnixMilli())
		if err != nil {
			return shared.Zero(), err
		}
		env.hourly = make(map[string]shared.Decimal)
		for _, row := range rows {
			notional, err := submittedNotional(row)
			if err != nil {
				return shared.Zero(), err
			}
			env.hourly[row.InstrumentID] = env.hourly[row.InstrumentID].Add(notional)
		}
		env.hourlyLoaded = true
	}
	return env.hourly[instrumentID], nil
}

// applyHourlyCap 按单币每小时上限收窄数量：本小时剩余额度不够整笔时只下剩下的部分。
// clipped 为真表示数量被额度收窄了；收窄后下不了单的，调用方把这个标的顺延到下一个整点。
func (env *laneEnv) applyHourlyCap(
	ctx context.Context,
	candidate laneAction,
	quantity shared.Decimal,
	price shared.Decimal,
) (shared.Decimal, bool, error) {
	// 上限只限制加仓和建仓：减仓（包括目标改成 0、受管但不在目标里按 0 卖出）一律不查上限，
	// 否则本小时先买满额度后，策略想清仓也要等到下一个整点。减仓的金额照常计入汇总。
	if candidate.reducing {
		return quantity, false, nil
	}
	limit, capped := env.limits.HourlyCap(candidate.instrument.MarketType, candidate.instrument.InstrumentID)
	if !capped {
		return quantity, false, nil
	}
	used, err := env.hourlyUsed(ctx, candidate.instrument.InstrumentID)
	if err != nil {
		return shared.Zero(), false, err
	}
	remaining := limit.Sub(used)
	if remaining.Cmp(shared.Zero()) <= 0 {
		return shared.Zero(), true, nil
	}
	allowed := shared.FloorToStep(remaining.Div(price), mustBaseStep(candidate.instrument))
	if allowed.Cmp(quantity) < 0 {
		return allowed, true, nil
	}
	return quantity, false, nil
}

// noteSubmitted 把刚建的子单金额记进本小时已用额度，同一轮后面的判断要用。
func (env *laneEnv) noteSubmitted(instrumentID string, notional shared.Decimal) {
	if env.hourlyLoaded {
		env.hourly[instrumentID] = env.hourly[instrumentID].Add(notional)
	}
}

// tooSmallToPlace 判断数量（已按步长取整）是否下不了单：不到交易所最小数量、不到交易所最小名义金额（合约全平例外）、
// 或不到配置的最小下单额（合约减仓、清仓例外）。每小时上限把数量收窄后用它区分“额度不够”和“本来就太小”。
func (env *laneEnv) tooSmallToPlace(candidate laneAction, quantity, price shared.Decimal) bool {
	if quantity.Cmp(shared.Zero()) <= 0 {
		return true
	}
	if _, minimum, err := candidate.instrument.BaseQuantityRules(); err != nil || quantity.Cmp(minimum) < 0 {
		return true
	}
	// 交易所最小名义金额：给了就用它，没给（OKX）用 minSz × 合约面值 × 价格折算。
	minNotional, err := candidate.instrument.MinNotionalAt(price)
	if err != nil {
		return true
	}
	belowExchange, err := belowMinimumNotional(quantity, price, minNotional)
	if err != nil || (belowExchange && !isFullClose(candidate, quantity)) {
		return true
	}
	return env.belowConfiguredMinimum(candidate, quantity, price)
}

// isFullClose 判断这一笔是不是合约全平：减仓且数量等于这个成员的全部持仓。全平只查最小数量，否则剩余仓位永远平不掉。
func isFullClose(candidate laneAction, quantity shared.Decimal) bool {
	return candidate.reducing && exchange.RuleFor(candidate.instrument.MarketType).ReduceOnly &&
		quantity.Cmp(candidate.member.positions[candidate.instrument.InstrumentID].Abs()) == 0
}

// splitFraction 由种子算出 [0.5, 1] 之间的比例（精确小数，千分位）。同一个种子永远得到同一个比例，结果可复现。
func splitFraction(seed string) shared.Decimal {
	sum := sha256.Sum256([]byte(seed))
	thousandths := binary.BigEndian.Uint64(sum[:8]) % 501 // 0..500
	return shared.MustDecimal("0.5").Add(shared.MustDecimal(fmt.Sprint(thousandths)).Div(shared.MustDecimal("1000")))
}

// sliceNotionalLimit 是这一笔子单的名义金额上限：单笔上限；开了随机化时取其中随机的一部分（50%～100%），
// 种子是组合、目标、标的和这个标的本目标已发出的子单数，所以逐笔变化、整体可复现。
func (env *laneEnv) sliceNotionalLimit(target store.LogicalAccountTargetRecord, instrumentID string, sent int) shared.Decimal {
	limit := env.settings.MaxChildNotional
	if !env.settings.RandomizeSplit {
		return limit
	}
	return limit.Mul(splitFraction(fmt.Sprintf("%s|%s|%s|%d", target.LogicalAccountID, target.TargetID, instrumentID, sent)))
}
