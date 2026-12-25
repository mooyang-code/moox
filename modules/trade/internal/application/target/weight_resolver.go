package target

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/exposure"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fundmaint"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

type EquitySource interface {
	ResolveLogicalAccountEquity(context.Context, string, string) (shared.Decimal, int64, error)
}

type WeightConversion struct {
	RequestHash            string
	SignalTime             int64
	Equity                 shared.Decimal
	EquitySourceTime       int64
	ReferencePrices        map[string]string
	ReferencePriceEvidence []ReferencePriceEvidence
	WeightsJSON            string
	QuantityTargets        []store.InstrumentQuantity
}

// ReferencePriceEvidence records the exact account and quote selected for a
// weight-to-quantity conversion. It is persisted with the immutable target
// receipt so a later audit can reconstruct the conversion inputs.
type ReferencePriceEvidence struct {
	InstrumentID     string `json:"instrument_id"`
	TradingAccountID string `json:"trading_account_id"`
	ExchangeSymbol   string `json:"exchange_symbol"`
	Price            string `json:"price"`
	UpdatedAt        int64  `json:"updated_at"`
}

type WeightResolver struct {
	Store  *store.Store
	Prices PriceSource
	Equity EquitySource
	// Exchanges 提供场所的交易时段，参考价新鲜度按它判断；为空时全天按时段内处理。
	Exchanges   execution.ExchangeCatalog
	Now         func() time.Time
	MaxPriceAge time.Duration

	// warned 记录排除资产告警的日期（组合|资产 -> 日期），同一个组合、同一个资产每天只告警一次。
	warnMu sync.Mutex
	warned map[string]string
}

// ErrPermanent marks a target request that cannot become valid by retrying
// market or account state (for example malformed weights or a negative Spot
// allocation). The EventBus consumer TERM's these messages rather than
// redelivering them forever.
var ErrPermanent = errors.New("permanent target weight request")

// 目标权重的硬上限。策略可以只用一部分总权重，但格式错误或被篡改的生产方不能用一条消息换出无限大的持仓。
var (
	hardMaxSymbolWeight = shared.MustDecimal(risksettings.HardMaxSymbolWeight)
	hardMaxGrossWeight  = shared.MustDecimal(risksettings.HardMaxGrossWeight)
)

// ErrRiskLimit 表示目标超过组合设置的下单前上限（风控设置），整份拒绝；它同时是 ErrPermanent。
var ErrRiskLimit = errors.New("超过风控下单前上限")

type riskLimitError struct{ reason string }

func (e riskLimitError) Error() string { return ErrRiskLimit.Error() + "：" + e.reason }

func (e riskLimitError) Is(target error) bool {
	return target == ErrRiskLimit || target == ErrPermanent
}

// heldConversion 是全部标的都保持时的换算结果：不换算任何数量，不带权益和报价。
func heldConversion(requestHash string, signalTime int64, weightsJSON string, orderedWeights []orderedWeight) WeightConversion {
	held := make([]store.InstrumentQuantity, 0, len(orderedWeights))
	for _, weight := range orderedWeights {
		held = append(held, store.InstrumentQuantity{InstrumentID: weight.InstrumentID, Hold: true, PairID: weight.PairID})
	}
	return WeightConversion{RequestHash: requestHash, SignalTime: signalTime, Equity: shared.Zero(), WeightsJSON: weightsJSON, ReferencePrices: map[string]string{}, ReferencePriceEvidence: []ReferencePriceEvidence{}, QuantityTargets: held}
}

func (r *WeightResolver) Resolve(ctx context.Context, request *eventpb.LogicalAccountTargetWeightRequested, spaceID string) (WeightConversion, error) {
	if r == nil || r.Store == nil || r.Prices == nil || r.Equity == nil {
		return WeightConversion{}, fmt.Errorf("%w: target weight resolver is not configured", ErrPermanent)
	}
	if request == nil || request.GetTargetId() == "" || request.GetLogicalAccountId() == "" || request.GetInstanceId() == "" || request.GetSessionId() == "" || request.GetStrategyId() == "" || request.GetBarEndTime() <= 0 {
		return WeightConversion{}, fmt.Errorf("%w: target weight request is incomplete", ErrPermanent)
	}
	if request.GetValidUntil() <= request.GetBarEndTime() {
		return WeightConversion{}, fmt.Errorf("%w: valid_until 必须晚于 bar_end_time", ErrPermanent)
	}
	requestHash, weightsJSON, orderedWeights, err := canonicalWeights(request)
	if err != nil {
		return WeightConversion{}, fmt.Errorf("%w: %v", ErrPermanent, err)
	}
	if err := validateWeightRisk(orderedWeights); err != nil {
		return WeightConversion{}, fmt.Errorf("%w: %v", ErrPermanent, err)
	}
	// The period carried by the event is the sole business timestamp. Do not
	// fall back to exchange or local processing time when it is malformed.
	signalTime := request.GetBarEndTime()
	// An empty FULL target is an explicit flatten command. It must not depend
	// on an equity snapshot or a quote for an instrument that no longer exists.
	if len(orderedWeights) == 0 {
		return WeightConversion{RequestHash: requestHash, SignalTime: signalTime, Equity: shared.Zero(), WeightsJSON: weightsJSON, ReferencePrices: map[string]string{}, ReferencePriceEvidence: []ReferencePriceEvidence{}, QuantityTargets: []store.InstrumentQuantity{}}, nil
	}
	// 全部是保持标的的目标不换算任何数量，不依赖权益快照与报价：权益读取暂时失败时保持标记也必须被接受，
	// 否则旧的调仓目标会继续执行，保持保护失效。
	if allHold(orderedWeights) {
		return heldConversion(requestHash, signalTime, weightsJSON, orderedWeights), nil
	}
	// 资金设置在空目标（清仓）和全保持的提前返回之后才读：设置解析失败不能挡住清仓。
	logical, err := r.Store.GetLogicalAccount(ctx, spaceID, request.GetLogicalAccountId())
	if err != nil {
		return WeightConversion{}, err
	}
	// 与执行器、受管资产同一个读取入口：数值字段坏了取默认值，排除字段读不出来才报错；
	// 不用严格解析，不然后来加的校验会让早先保存的设置整个读不出来。
	settings, err := r.Store.ResolveFundSettings(logical)
	if err != nil {
		return WeightConversion{}, err
	}
	members, err := r.Store.ListLogicalAccountMembers(ctx, spaceID, request.GetLogicalAccountId(), false)
	if err != nil {
		return WeightConversion{}, err
	}
	if len(members) == 0 {
		return WeightConversion{}, fmt.Errorf("target weight resolver: logical account has no members")
	}
	// 排除资产（BNB 保留、稳定币保证金、保证金币、底仓）只跳过这一项并告警，其余照常执行。
	// 跳过的标的按“保持”处理：既不加仓也不减仓，整份目标全被跳过时也不会变成清仓指令，也不需要权益和报价。
	if settings.HasExclusions() {
		if err := r.skipExcludedTargets(ctx, spaceID, request.GetLogicalAccountId(), settings, members, orderedWeights); err != nil {
			return WeightConversion{}, err
		}
	}
	if allHold(orderedWeights) {
		return heldConversion(requestHash, signalTime, weightsJSON, orderedWeights), nil
	}
	equity, equityTime, err := r.Equity.ResolveLogicalAccountEquity(ctx, spaceID, request.GetLogicalAccountId())
	if err != nil {
		return WeightConversion{}, err
	}
	prices := make(map[string]string, len(orderedWeights))
	evidence := make([]ReferencePriceEvidence, 0, len(orderedWeights))
	quantities := make([]store.InstrumentQuantity, 0, len(orderedWeights))
	quotes := make(map[string]resolvedQuote, len(orderedWeights))
	candidates := make(map[string][]resolvedQuote, len(orderedWeights))
	// 一次性读取组合内成员账户快照与全部就绪状态，避免多标的循环内重复读库及并发就绪变化导致的判定不一致。
	readyMembers, scopes, allEnabledReady, err := r.loadReadyMembers(ctx, members)
	if err != nil {
		return WeightConversion{}, err
	}
	// 先按优先级列出每个标的全部就绪候选成员，对首选成员按账户批量预取（A 股腾讯快照一次 60 只），
	// 之后逐个取价；若首选成员报标的不存在（如 OKX 51001、币安 -1121），立即将该成员陈旧标的表置为 DELISTED 并回退下一个成员。
	for _, weight := range orderedWeights {
		if weight.Hold {
			continue
		}
		list, err := r.instrumentsForReadyMembers(ctx, spaceID, readyMembers, scopes, weight.InstrumentID)
		if err != nil {
			return WeightConversion{}, err
		}
		candidates[weight.InstrumentID] = list
	}
	if prefetcher, ok := r.Prices.(QuotePrefetchSource); ok {
		byAccount := make(map[string][]exchange.SymbolKey)
		for _, list := range candidates {
			primary := list[0]
			byAccount[primary.tradingAccountID] = append(byAccount[primary.tradingAccountID],
				exchange.NewSymbolKey(primary.instrument.MarketType, primary.instrument.ExchangeSymbol))
		}
		for tradingAccountID, keys := range byAccount {
			prefetcher.PrefetchQuotes(ctx, tradingAccountID, keys)
		}
	}
	var blockedSet store.BlockedSet
	blockedLoaded := false
	for i := range orderedWeights {
		if orderedWeights[i].Hold {
			continue
		}
		instrumentID := orderedWeights[i].InstrumentID
		list := candidates[instrumentID]
		var (
			quoted          bool
			lastNotFoundErr error
		)
		for _, cand := range list {
			quote, err := r.Prices.LatestPrice(ctx, cand.tradingAccountID, exchange.NewSymbolKey(cand.instrument.MarketType, cand.instrument.ExchangeSymbol))
			if err != nil {
				if exchange.IsInstrumentNotFound(err) {
					retireGoneInstrument(ctx, r.Store, cand.instrument, r.now(), "目标换算")
					lastNotFoundErr = err
					continue
				}
				return WeightConversion{}, err
			}
			if quote.Price.Cmp(shared.Zero()) <= 0 || quote.UpdatedAt.IsZero() || !r.priceFresh(cand.instrument.Exchange, quote.UpdatedAt) {
				return WeightConversion{}, fmt.Errorf("target weight resolver: invalid reference price for %s", instrumentID)
			}
			cand.quote = quote
			quotes[instrumentID] = cand
			quoted = true
			break
		}
		if quoted {
			continue
		}
		// 全部候选成员均确认标的不存在：所有启用成员均已就绪且该标的命中下架名单时，按保持跳过（与入口 checkTargetInstruments 口径一致），
		// 否则返回原错误交给消费者重投（未就绪成员待就绪，或下一轮由 checkTargetInstruments 按不受支持终止）。
		if allEnabledReady {
			if !blockedLoaded {
				loaded, err := r.Store.LoadBlockedSet(ctx)
				if err != nil {
					return WeightConversion{}, err
				}
				blockedSet, blockedLoaded = loaded, true
			}
			if candidatesInBlockedSet(blockedSet, list) {
				orderedWeights[i].Hold = true
				log.WarnContextf(ctx, "目标换算跳过已下架标的：logical=%s instrument=%s（所有就绪成员均返回标的不存在且在下架名单中），按保持处理",
					request.GetLogicalAccountId(), instrumentID)
				continue
			}
		}
		return WeightConversion{}, lastNotFoundErr
	}
	if allHold(orderedWeights) {
		return heldConversion(requestHash, signalTime, weightsJSON, orderedWeights), nil
	}
	unmanaged, err := r.unmanagedTargetValue(ctx, spaceID, members, quotes)
	if err != nil {
		return WeightConversion{}, err
	}
	equity = equity.Add(unmanaged)
	// 换算用的权益再扣资金预留比例，以及 BNB 保留金额还差的部分：BNB 本身不计入权益，所以买到位后不再扣。
	equity = equity.Sub(equity.Mul(settings.ReserveRatio))
	if settings.BNBReserveEnabled() {
		shortfall, bnbErr := r.bnbShortfall(ctx, members, settings.BNBReserveAmount)
		if bnbErr != nil {
			return WeightConversion{}, bnbErr
		}
		equity = equity.Sub(shortfall)
	}
	if equity.Cmp(shared.Zero()) <= 0 {
		return WeightConversion{}, fmt.Errorf("target weight resolver: 扣除资金预留和 BNB 保留金额后可用权益不为正")
	}
	for _, weight := range orderedWeights {
		if weight.Hold {
			// 保持标的不取报价、不换算数量；执行器对它既不加仓也不减仓。
			quantities = append(quantities, store.InstrumentQuantity{InstrumentID: weight.InstrumentID, Hold: true, PairID: weight.PairID})
			continue
		}
		resolved := quotes[weight.InstrumentID]
		instrument, tradingAccountID, quote := resolved.instrument, resolved.tradingAccountID, resolved.quote
		targetWeight, _ := shared.ParseDecimal(weight.TargetWeight)
		quantity := equity.Mul(targetWeight).Div(quote.Price)
		if !exchange.RuleFor(instrument.MarketType).CanShort && quantity.IsNegative() {
			return WeightConversion{}, fmt.Errorf("%w: target weight resolver: Spot target cannot be negative for %s", ErrPermanent, weight.InstrumentID)
		}
		// Division of exact rationals often produces a repeating quotient (for
		// example 100000*0.1/79999.5). Persist a finite, exchange-independent
		// snapshot. Exchange-specific quantity steps are applied only when the
		// executor creates child orders; quantizing here would let the first
		// member's step silently erase a quantity that another member can fill.
		negative := quantity.IsNegative()
		quantity = shared.FloorToStep(quantity.Abs(), store.LogicalTargetQuantityStep)
		if negative {
			quantity = quantity.Neg()
		}
		prices[weight.InstrumentID] = quote.Price.String()
		evidence = append(evidence, ReferencePriceEvidence{
			InstrumentID: weight.InstrumentID, TradingAccountID: tradingAccountID,
			ExchangeSymbol: instrument.ExchangeSymbol, Price: quote.Price.String(),
			UpdatedAt: quote.UpdatedAt.UTC().UnixMilli(),
		})
		quantities = append(quantities, store.InstrumentQuantity{
			InstrumentID: weight.InstrumentID, Quantity: quantity.String(), PairID: weight.PairID,
		})
	}
	if err := r.checkRiskLimits(ctx, spaceID, request.GetLogicalAccountId(), settings, members, orderedWeights, quantities); err != nil {
		return WeightConversion{}, err
	}
	return WeightConversion{RequestHash: requestHash, SignalTime: signalTime, Equity: equity, EquitySourceTime: equityTime, ReferencePrices: prices, ReferencePriceEvidence: evidence, WeightsJSON: weightsJSON, QuantityTargets: quantities}, nil
}

type resolvedQuote struct {
	account          store.TradingAccountRecord
	instrument       store.InstrumentRecord
	tradingAccountID string
	quote            Quote
}

// skipExcludedTargets 把目标里的排除资产标记为保持并告警（同一个组合、同一个资产每天一次）。
// BNB 保留、稳定币保证金、保证金币只排除现货标的；套利底仓的现货和对应永续都排除。
// 基础资产取标的表里的 BaseAsset（1000PEPE 与 PEPE 是两个资产），查不到的标的不排除，后面按“没有可交易成员”报错。
func (r *WeightResolver) skipExcludedTargets(
	ctx context.Context,
	spaceID, logicalAccountID string,
	settings fundsettings.Settings,
	members []store.LogicalAccountMemberRecord,
	weights []orderedWeight,
) error {
	for i := range weights {
		if weights[i].Hold {
			continue
		}
		var instrument store.InstrumentRecord
		found := false
		for _, member := range members {
			record, err := r.Store.GetInstrumentByIDForAccount(ctx, spaceID, member.TradingAccountID, weights[i].InstrumentID)
			if err == nil {
				instrument, found = record, true
				break
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		if !found {
			continue
		}
		excluded := false
		switch exchange.MarketType(instrument.MarketType) {
		case exchange.MarketTypeSpot:
			excluded = settings.ExcludedFromManaged(instrument.BaseAsset)
		case exchange.MarketTypeSwap:
			excluded = settings.IsArbitrageBase(instrument.BaseAsset)
		}
		if !excluded {
			continue
		}
		weights[i].Hold = true
		r.warnExcluded(ctx, logicalAccountID, strings.ToUpper(instrument.BaseAsset), weights[i].InstrumentID)
		// 配对的一条腿被排除，另一条腿也保持：只开一条腿就是裸露的单边仓位。
		for j := range weights {
			if weights[i].PairID != "" && weights[j].PairID == weights[i].PairID {
				weights[j].Hold = true
			}
		}
	}
	return nil
}

func (r *WeightResolver) warnExcluded(ctx context.Context, logicalAccountID, asset, instrumentID string) bool {
	today := r.now().Format("2006-01-02")
	key := logicalAccountID + "|" + asset
	r.warnMu.Lock()
	if r.warned == nil {
		r.warned = make(map[string]string)
	}
	repeated := r.warned[key] == today
	r.warned[key] = today
	r.warnMu.Unlock()
	if repeated {
		return false
	}
	log.WarnContextf(ctx, "交易关注项：组合 %s 的目标里出现排除资产 %s（%s），已跳过这一项，其余照常执行", logicalAccountID, asset, instrumentID)
	return true
}

// bnbShortfall 返回 BNB 保留金额还差的部分：每个会补买的执行账户各算一个缺口再求和，
// 和资金维护任务的补买口径一致（M 个账户实际要买 M 份，不是只扣一份）：普通账户只数现货钱包的 BNB、目标是 N/2，
// 统一账户一个钱包、目标是 N（数量与目标直接用 fundmaint.BNBQuantity、BNBBounds，和补买、归集同一份算法）。
// 缺口不扣触发容差：多留一点只是保守。
// 只算资金维护生效的账户（币安生产环境实盘）且开通了现货、有 BNB 现货标的的：其他账户没有补买，也就不用为它留钱。
// 没有 BNB 余额时不取报价；取到的报价要新鲜。
func (r *WeightResolver) bnbShortfall(ctx context.Context, members []store.LogicalAccountMemberRecord, reserve shared.Decimal) (shared.Decimal, error) {
	total := shared.Zero()
	for _, member := range members {
		account, err := r.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
		if err != nil {
			return shared.Zero(), err
		}
		// 口径和资金维护任务一致：它不处理停用、未就绪的账户，也不会在非交易状态的标的上补买，这些账户不用为补买留钱。
		if !account.FundMaintenanceApplies() || !account.HasBalanceMarket() ||
			account.Status != string(exchange.AccountStatusEnabled) || !account.Ready {
			continue
		}
		instruments, err := r.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
		if err != nil {
			return shared.Zero(), err
		}
		// BNB 读哪个标的与资金维护任务、估值同一份口径。
		bnb, found := exposure.Index(instruments, account.SettlementAsset).TradableSpot(fundsettings.BNBAsset)
		if !found {
			continue
		}
		quantity := fundmaint.BNBQuantity(account)
		value := shared.Zero()
		if quantity.Cmp(shared.Zero()) > 0 {
			quote, err := r.Prices.LatestPrice(ctx, account.TradingAccountID, exchange.NewSymbolKey(bnb.MarketType, bnb.ExchangeSymbol))
			if err != nil {
				return shared.Zero(), err
			}
			if quote.Price.Cmp(shared.Zero()) <= 0 || quote.UpdatedAt.IsZero() || !r.priceFresh(bnb.Exchange, quote.UpdatedAt) {
				return shared.Zero(), fmt.Errorf("target weight resolver: invalid reference price for BNB")
			}
			value = quantity.Mul(quote.Price)
		}
		target, _ := fundmaint.BNBBounds(account, reserve)
		if shortfall := target.Sub(value); shortfall.Cmp(shared.Zero()) > 0 {
			total = total.Add(shortfall)
		}
	}
	return total, nil
}

// unmanagedTargetValue 计算目标里尚未受管的现货资产市值。权益点只算受管资产，而目标一落库
// 这些资产就受管了，收敛按全部余额算持仓。不计入的话数量按偏小的权益换算，会多卖一大截。
// 只看现货标的：合约标的的 BTC 不是现货资产；同一基础资产只算一次。
func (r *WeightResolver) unmanagedTargetValue(
	ctx context.Context,
	spaceID string,
	members []store.LogicalAccountMemberRecord,
	quotes map[string]resolvedQuote,
) (shared.Decimal, error) {
	total := shared.Zero()
	for _, member := range members {
		account, err := r.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
		if err != nil {
			return shared.Zero(), err
		}
		if !account.HasBalanceMarket() {
			continue
		}
		managed, err := r.Store.ManagedAssets(ctx, spaceID, account.TradingAccountID)
		if err != nil {
			return shared.Zero(), err
		}
		counted := make(map[string]struct{}, len(quotes))
		for _, resolved := range quotes {
			if !exchange.RuleFor(resolved.instrument.MarketType).PositionFromBalance {
				continue
			}
			if _, ok := managed[resolved.instrument.BaseAsset]; ok {
				continue
			}
			if _, done := counted[resolved.instrument.BaseAsset]; done {
				continue
			}
			counted[resolved.instrument.BaseAsset] = struct{}{}
			for _, balance := range account.SpotBalances() {
				if balance.Asset != resolved.instrument.BaseAsset {
					continue
				}
				quantity, err := shared.ParseDecimal(balance.Total)
				if err != nil {
					return shared.Zero(), err
				}
				total = total.Add(quantity.Mul(resolved.quote.Price))
			}
		}
	}
	return total, nil
}

func allHold(weights []orderedWeight) bool {
	for _, weight := range weights {
		if !weight.Hold {
			return false
		}
	}
	return len(weights) > 0
}

func validateWeightRisk(weights []orderedWeight) error {
	gross := shared.Zero()
	for _, weight := range weights {
		value, err := shared.ParseDecimal(weight.TargetWeight)
		if err != nil {
			return fmt.Errorf("target weight resolver: invalid weight for %s", weight.InstrumentID)
		}
		if value.Abs().Cmp(hardMaxSymbolWeight) > 0 {
			return fmt.Errorf("target weight resolver: single target weight exceeds %s for %s", hardMaxSymbolWeight.String(), weight.InstrumentID)
		}
		gross = gross.Add(value.Abs())
	}
	if gross.Cmp(hardMaxGrossWeight) > 0 {
		return fmt.Errorf("target weight resolver: gross target weight exceeds %s", hardMaxGrossWeight.String())
	}
	return nil
}

// checkRiskLimits 按组合的下单前上限检查换算结果：单标的权重只看要换算的标的，总权重连保持标的预留的权重一起算。
// 超过上限时只放行只减仓的目标，否则整份拒绝；上限读不出来时返回普通错误（重投），不能当成没设置。
func (r *WeightResolver) checkRiskLimits(
	ctx context.Context,
	spaceID, logicalAccountID string,
	settings fundsettings.Settings,
	members []store.LogicalAccountMemberRecord,
	weights []orderedWeight,
	quantities []store.InstrumentQuantity,
) error {
	limits, err := r.Store.ResolveRiskLimits(ctx, spaceID, logicalAccountID)
	if err != nil {
		return err
	}
	reason, detail := limitViolation(weights, limits)
	if reason == "" {
		return nil
	}
	current, err := r.managedQuantities(ctx, spaceID, members, settings)
	if err != nil {
		return err
	}
	if onlyReduces(quantities, current) {
		return nil
	}
	log.WarnContextf(ctx, "交易目标超过风控下单前上限：logical=%s %s", logicalAccountID, detail)
	return riskLimitError{reason: reason}
}

// limitViolation 返回超过上限的原因（不带标的和权重，关注项按它去重）和写日志的详情；没超过返回空串。
func limitViolation(weights []orderedWeight, limits risksettings.Limits) (string, string) {
	gross := shared.Zero()
	for _, weight := range weights {
		value, _ := shared.ParseDecimal(weight.TargetWeight)
		gross = gross.Add(value.Abs())
		if !weight.Hold && value.Abs().Cmp(limits.SymbolWeight()) > 0 {
			reason := "单标的权重超过上限 " + limits.SymbolWeight().String()
			return reason, fmt.Sprintf("%s（%s=%s）", reason, weight.InstrumentID, weight.TargetWeight)
		}
	}
	if gross.Cmp(limits.GrossWeight()) > 0 {
		reason := "总权重超过上限 " + limits.GrossWeight().String()
		return reason, fmt.Sprintf("%s（本次 %s）", reason, gross.String())
	}
	return "", ""
}

// onlyReduces 报告换算后的目标是不是只减仓：每个要换算的标的数量都不超过现有持仓、方向不变（清到 0 也算）。
// 目标是全量的，没列出的标的本来就按清掉处理。
func onlyReduces(quantities []store.InstrumentQuantity, current map[string]shared.Decimal) bool {
	for _, item := range quantities {
		if item.Hold {
			continue
		}
		target, err := shared.ParseDecimal(item.Quantity)
		if err != nil {
			return false
		}
		if target.IsZero() {
			continue
		}
		held := current[item.InstrumentID]
		if target.Abs().Cmp(held.Abs()) > 0 || target.IsNegative() != held.IsNegative() {
			return false
		}
	}
	return true
}

// managedQuantities 按内部标的 ID 汇总组合成员当前归策略管的持仓，口径同执行器（见 exposure 包）。
func (r *WeightResolver) managedQuantities(
	ctx context.Context,
	spaceID string,
	members []store.LogicalAccountMemberRecord,
	settings fundsettings.Settings,
) (map[string]shared.Decimal, error) {
	total := make(map[string]shared.Decimal)
	for _, member := range members {
		account, err := r.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
		if err != nil {
			return nil, err
		}
		instruments, err := r.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
		if err != nil {
			return nil, err
		}
		index := exposure.Index(instruments, account.SettlementAsset)
		if account.HasBalanceMarket() {
			managed, err := r.Store.ManagedAssets(ctx, spaceID, account.TradingAccountID)
			if err != nil {
				return nil, err
			}
			holdings, err := exposure.ManagedSpotHoldings(account, managed)
			if err != nil {
				return nil, err
			}
			for _, holding := range holdings {
				if instrument, ok := index.TradableSpot(holding.Asset); ok {
					total[instrument.InstrumentID] = total[instrument.InstrumentID].Add(holding.Total)
				}
			}
		}
		if account.HasPositionMarket() {
			records, err := r.Store.ListPositions(ctx, spaceID, account.TradingAccountID, exchange.SymbolKey{})
			if err != nil {
				return nil, err
			}
			positions, err := exposure.ManagedSwapPositions(records, index, settings)
			if err != nil {
				return nil, err
			}
			for _, position := range positions {
				if position.Found {
					id := position.Instrument.InstrumentID
					total[id] = total[id].Add(position.Quantity)
				}
			}
		}
	}
	return total, nil
}

func (r *WeightResolver) loadReadyMembers(
	ctx context.Context,
	members []store.LogicalAccountMemberRecord,
) ([]store.TradingAccountRecord, []string, bool, error) {
	// scopes 是就绪成员所在场所的标的范围说明（港股模拟盘只收录恒生指数成分里取得到每手股数的标的），都没找到时写进原因。
	var scopes []string
	ready := make([]store.TradingAccountRecord, 0, len(members))
	enabledCount := 0
	for _, member := range members {
		account, accountErr := r.Store.GetTradingAccountByID(ctx, member.TradingAccountID)
		if accountErr != nil {
			return nil, nil, false, accountErr
		}
		if account.Status != string(exchange.AccountStatusEnabled) {
			continue
		}
		enabledCount++
		if !account.Ready {
			continue
		}
		if scope := execution.InstrumentScope(r.Exchanges, account.Exchange); scope != "" && !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
		ready = append(ready, account)
	}
	return ready, scopes, enabledCount > 0 && len(ready) == enabledCount, nil
}

func (r *WeightResolver) instrumentsForMembers(
	ctx context.Context,
	spaceID string,
	members []store.LogicalAccountMemberRecord,
	instrumentID string,
) ([]resolvedQuote, bool, error) {
	ready, scopes, allEnabledReady, err := r.loadReadyMembers(ctx, members)
	if err != nil {
		return nil, false, err
	}
	candidates, err := r.instrumentsForReadyMembers(ctx, spaceID, ready, scopes, instrumentID)
	return candidates, allEnabledReady, err
}

func (r *WeightResolver) instrumentsForReadyMembers(
	ctx context.Context,
	spaceID string,
	ready []store.TradingAccountRecord,
	scopes []string,
	instrumentID string,
) ([]resolvedQuote, error) {
	// 读库出错的成员和不支持该标的的成员一样跳过（行为不变），只是都没找到时消息要区分，不能把读库错误说成“不支持”。
	var readErr error
	var candidates []resolvedQuote
	for _, account := range ready {
		instrument, err := r.Store.GetInstrumentByIDForAccount(ctx, spaceID, account.TradingAccountID, instrumentID)
		if err == nil {
			if !exchange.StatusTradable(instrument.Status) {
				continue
			}
			if instrument.SettlementAsset != "" && instrument.SettlementAsset != account.SettlementAsset {
				continue
			}
			candidates = append(candidates, resolvedQuote{
				account:          account,
				instrument:       instrument,
				tradingAccountID: account.TradingAccountID,
			})
			continue
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			readErr = err
		}
	}
	if len(candidates) > 0 {
		return candidates, nil
	}
	if readErr != nil {
		return nil, fmt.Errorf("读取标的失败：%s：%w", instrumentID, readErr)
	}
	if len(scopes) > 0 {
		return nil, fmt.Errorf("没有就绪的组合成员支持标的 %s（%s）", instrumentID, strings.Join(scopes, "；"))
	}
	return nil, fmt.Errorf("没有就绪的组合成员支持标的 %s", instrumentID)
}

// retireGoneInstrument 在取价收到交易所明确“标的不存在”（币安 -1121、OKX 51001）时，立即收敛标的表为 DELISTED。
func retireGoneInstrument(ctx context.Context, tradeStore *store.Store, instrument store.InstrumentRecord, now time.Time, caller string) {
	marked, err := tradeStore.MarkInstrumentDelisted(
		ctx, instrument.Exchange, instrument.Environment, instrument.MarketType, instrument.ExchangeSymbol, now.UnixMilli(),
	)
	if err != nil {
		log.WarnContextf(ctx, "%s标记已下架标的失败：exchange=%s environment=%s market=%s symbol=%s err=%v",
			caller, instrument.Exchange, instrument.Environment, instrument.MarketType, instrument.ExchangeSymbol, err)
		return
	}
	if marked {
		log.WarnContextf(ctx, "%s取价确认标的已下架，标的表已更新为 DELISTED：exchange=%s environment=%s market=%s symbol=%s",
			caller, instrument.Exchange, instrument.Environment, instrument.MarketType, instrument.ExchangeSymbol)
	}
}

func candidatesInBlockedSet(blocked store.BlockedSet, candidates []resolvedQuote) bool {
	for _, cand := range candidates {
		if blocked.ContainsInstrument(cand.account, cand.instrument) {
			return true
		}
	}
	return false
}

func (r *WeightResolver) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// priceFresh 判断换算用的参考价是否新鲜：时段内 30 秒；A 股时段外（夜里、午休、周末）用收盘价，见 execution.QuoteFresh。
func (r *WeightResolver) priceFresh(exchangeName string, updatedAt time.Time) bool {
	maxAge := r.MaxPriceAge
	if maxAge <= 0 {
		maxAge = 30 * time.Second
	}
	return execution.QuoteFresh(r.Exchanges, exchangeName, updatedAt.UTC(), r.now(), maxAge)
}

type orderedWeight struct {
	InstrumentID string `json:"instrument_id"`
	TargetWeight string `json:"target_weight"`
	// Hold 为 true 的标的保持当前持仓数量不动，权重只是预留的预算占用，不换算数量。
	Hold bool `json:"hold,omitempty"`
	// PairID 是配对目标两条腿共同的 id，其他目标为空。
	PairID string `json:"pair_id,omitempty"`
}

func canonicalWeights(request *eventpb.LogicalAccountTargetWeightRequested) (string, string, []orderedWeight, error) {
	weights := make([]orderedWeight, 0, len(request.GetTargets()))
	seen := make(map[string]struct{}, len(request.GetTargets()))
	for _, target := range request.GetTargets() {
		if target == nil || target.GetInstrumentId() == "" {
			return "", "", nil, fmt.Errorf("target weight resolver: invalid target")
		}
		if _, ok := seen[target.GetInstrumentId()]; ok {
			return "", "", nil, fmt.Errorf("target weight resolver: duplicate instrument %s", target.GetInstrumentId())
		}
		seen[target.GetInstrumentId()] = struct{}{}
		weight, err := shared.ParseDecimal(target.GetTargetWeight())
		if err != nil {
			return "", "", nil, fmt.Errorf("target weight resolver: invalid weight for %s", target.GetInstrumentId())
		}
		weights = append(weights, orderedWeight{InstrumentID: target.GetInstrumentId(), TargetWeight: weight.String(), Hold: target.GetHold(), PairID: target.GetPairId()})
	}
	sort.Slice(weights, func(i, j int) bool { return weights[i].InstrumentID < weights[j].InstrumentID })
	payload := struct {
		TargetID         string          `json:"target_id"`
		InstanceID       string          `json:"instance_id"`
		LogicalAccountID string          `json:"logical_account_id"`
		SessionID        string          `json:"session_id"`
		StrategyID       string          `json:"strategy_id"`
		BarEndTime       string          `json:"bar_end_time"`
		ValidUntil       string          `json:"valid_until"`
		Targets          []orderedWeight `json:"targets"`
	}{TargetID: request.GetTargetId(), InstanceID: request.GetInstanceId(), LogicalAccountID: request.GetLogicalAccountId(), SessionID: request.GetSessionId(), StrategyID: request.GetStrategyId(), BarEndTime: time.UnixMilli(request.GetBarEndTime()).UTC().Format(time.RFC3339Nano), ValidUntil: time.UnixMilli(request.GetValidUntil()).UTC().Format(time.RFC3339Nano), Targets: weights}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", "", nil, err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), string(mustJSON(weights)), weights, nil
}

// RequestHash returns the canonical logical request hash used by TargetReceipt.
func RequestHash(request *eventpb.LogicalAccountTargetWeightRequested) (string, error) {
	hash, _, _, err := canonicalWeights(request)
	return hash, err
}

func mustJSON(value any) []byte {
	raw, _ := json.Marshal(value)
	return raw
}
