package target

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"gorm.io/gorm"
)

// pairHistoryWindow 是已平仓的配对还能看多久，与目标历史的保留时间一致。
const pairHistoryWindow = 7 * 24 * time.Hour

// PairState 是管理台显示的一对的状态。
type PairState int

const (
	// PairStateNormal：两条腿都持有着，比例没有明显偏离。
	PairStateNormal PairState = iota + 1
	// PairStateOpening：在目标里，两条腿都还没有持仓。
	PairStateOpening
	// PairStateUnbalanced：两条腿的比例明显偏离目标，或只有一条腿。
	PairStateUnbalanced
	// PairStateCooling：没配平已退回，冷却期内不加仓。
	PairStateCooling
	// PairStateSuspended：有一条腿停牌，持仓读不到。
	PairStateSuspended
	// PairStateClosing：已经不在目标里，还有持仓没平掉。
	PairStateClosing
	// PairStateClosed：已经不在目标里，也没有持仓。
	PairStateClosed
	// PairStateUnknown：取不到报价，判断不了。
	PairStateUnknown
)

// PairLegView 是一条腿的持仓。Price 取不到报价时为空；停牌的腿持仓读不到，PositionKnown 为假。
type PairLegView struct {
	InstrumentID  string
	Position      shared.Decimal
	PositionKnown bool
	Price         *shared.Decimal
	// Holders 是现在持有它的执行账户，停牌、数量读不到的也算。
	Holders []string
	weight  shared.Decimal
}

// Notional 返回带符号的名义价值；没有持仓时为 0，取不到报价时为空。
func (l PairLegView) Notional() *shared.Decimal {
	if !l.PositionKnown || (l.Price == nil && !l.Position.IsZero()) {
		return nil
	}
	value := shared.Zero()
	if l.Price != nil {
		value = l.Position.Mul(*l.Price)
	}
	return &value
}

// PairView 是一对的现状。TargetRatio 是目标里空腿名义 ÷ 多腿名义。
type PairView struct {
	ID           string
	Long, Short  PairLegView
	State        PairState
	CoolingUntil time.Time
	TargetRatio  shared.Decimal
}

// ActualRatio 是空腿名义 ÷ 多腿名义；算不出来时为空。
func (v PairView) ActualRatio() *shared.Decimal {
	long, short := v.Long.Notional(), v.Short.Notional()
	if long == nil || short == nil || long.IsZero() || short.IsZero() {
		return nil
	}
	ratio := short.Abs().Div(long.Abs())
	return &ratio
}

// PairViews 列出一个组合当前目标里的配对，以及最近 7 天出现过、已经退出目标的配对；不是配对组合时返回空。
// 只读：报价只用已有缓存，不向交易所发请求。
func (e *Executor) PairViews(ctx context.Context, spaceID, logicalAccountID string) ([]PairView, error) {
	reader := e.reader()
	target, err := reader.Store.GetLogicalAccountTarget(ctx, spaceID, logicalAccountID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pairs, err := targetPairs(target)
	if err != nil {
		return nil, err
	}
	// 配对策略不与选股规则混写：当前目标不为空又没有配对，就不是配对组合。
	if len(pairs) == 0 && len(target.Targets) > 0 {
		return nil, nil
	}
	weights, err := reader.Store.ListPairTargetWeights(ctx, spaceID, logicalAccountID, e.now().Add(-pairHistoryWindow).UnixMilli())
	if err != nil {
		return nil, err
	}
	views, err := pairViewsOf(weights)
	if err != nil || len(views) == 0 {
		return nil, err
	}
	flattens, err := reader.runningDelistFlattens(ctx, spaceID, logicalAccountID)
	if err != nil {
		return nil, err
	}
	members, err := reader.loadMembers(ctx, spaceID, logicalAccountID, flattens)
	if errors.Is(err, ErrInvalidTarget) {
		members, err = nil, nil // 没有启用的成员：停用、移出成员之前必须平仓，按没有持仓处理
	}
	if err != nil {
		return nil, err
	}
	logical, err := reader.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return nil, err
	}
	settings, err := loadOrderSettings(logical)
	if err != nil {
		return nil, err
	}
	minimum := settings.MinNotionalSwap
	if settings.MinNotionalSpot.Cmp(minimum) > 0 {
		minimum = settings.MinNotionalSpot
	}
	ctx = exchange.WithCachedQuotes(ctx, laneQuoteMaxAge)
	current := make(map[pairKey]bool, len(pairs))
	inUse := make(map[string]bool, 2*len(pairs))
	for _, pair := range pairs {
		current[pairKeyOf(spaceID, logicalAccountID, pair)] = true
		inUse[pair.legs[0].instrumentID], inUse[pair.legs[1].instrumentID] = true, true
	}
	// 与 pair_unbalanced 同一口径：名义价值不超过最小下单额的零头不算持有；取不到报价时按持有处理。
	holds := func(instrumentID string) bool {
		if !heldLeg(members, instrumentID) {
			return false
		}
		notional, err := reader.legNotional(ctx, members, instrumentID)
		return err != nil || notional.Cmp(minimum) > 0
	}
	keyOf := func(view PairView) pairKey {
		return pairKeyOf(spaceID, logicalAccountID, targetPair{id: view.ID, legs: [2]pairLeg{{instrumentID: view.Long.InstrumentID}, {instrumentID: view.Short.InstrumentID}}})
	}
	// 两条腿都换了搭档的，持仓已经算在新的配对里，旧的一行不再列。
	views = slices.DeleteFunc(views, func(view PairView) bool {
		return !current[keyOf(view)] && inUse[view.Long.InstrumentID] && inUse[view.Short.InstrumentID]
	})
	for index := range views {
		view := &views[index]
		pair := targetPair{id: view.ID, legs: [2]pairLeg{{instrumentID: view.Long.InstrumentID}, {instrumentID: view.Short.InstrumentID}}}
		key := keyOf(*view)
		for _, leg := range []*PairLegView{&view.Long, &view.Short} {
			leg.Position, leg.PositionKnown = confirmedQuantity(members, leg.InstrumentID), true
			for _, member := range members {
				halted := member.halted[leg.InstrumentID] // 持有着但停牌，数量没有读进来
				if halted {
					leg.PositionKnown = false
				}
				if halted || !member.positions[leg.InstrumentID].IsZero() {
					leg.Holders = append(leg.Holders, member.account.TradingAccountID)
				}
			}
			if price, err := reader.legPrice(ctx, members, leg.InstrumentID); err == nil {
				leg.Price = &price
			}
		}
		known := view.Long.PositionKnown && view.Short.PositionKnown
		if !current[key] {
			// 还在当前目标里的腿属于新的一对，不算这一对没平掉的。
			left := func(leg PairLegView) bool { return !inUse[leg.InstrumentID] && holds(leg.InstrumentID) }
			switch {
			case !known:
				view.State = PairStateSuspended
			case left(view.Long) || left(view.Short):
				view.State = PairStateClosing
			default:
				view.State = PairStateClosed
			}
			continue
		}
		held := holds(view.Long.InstrumentID) || holds(view.Short.InstrumentID)
		weights := map[string]shared.Decimal{view.Long.InstrumentID: view.Long.weight, view.Short.InstrumentID: view.Short.weight}
		view.CoolingUntil = e.pairGuard().coolingUntil(key, e.now())
		switch kind := reader.pairFinding(ctx, pair, weights, members, minimum); {
		case !view.CoolingUntil.IsZero():
			view.State = PairStateCooling
		case !known || kind == PairLegSuspended || legTradeOf(members, view.Long.InstrumentID) == legSuspended || legTradeOf(members, view.Short.InstrumentID) == legSuspended:
			view.State = PairStateSuspended
		case !held && (len(members) == 0 || target.Status == StatusExpired || e.now().UnixMilli() >= target.ValidUntil):
			view.State = PairStateClosed // 清掉仓位后停用了策略或移出了成员，目标行还留着，但不会再下单
		case !held:
			view.State = PairStateOpening
		case kind == PairUnbalanced:
			view.State = PairStateUnbalanced
		case kind == PairUnknown:
			view.State = PairStateUnknown
		default:
			view.State = PairStateNormal
		}
	}
	// 在目标里的排前面，各自按 id 排。
	sort.SliceStable(views, func(i, j int) bool {
		if a, b := views[i].exited(), views[j].exited(); a != b {
			return b
		}
		return views[i].ID < views[j].ID
	})
	return views, nil
}

func (v PairView) exited() bool { return v.State == PairStateClosing || v.State == PairStateClosed }

// pairViewsOf 从多份目标的权重里取出全部配对，两个标的相同就是同一对，以最后一份为准：
// 改了配对 id 的，两行会是同样的持仓和收益；对调多空的，旧方向会拿着新持仓判成两腿不平。
func pairViewsOf(history []string) ([]PairView, error) {
	var views []PairView
	seen := make(map[[2]string]int)
	for _, raw := range history {
		var items []orderedWeight
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			return nil, fmt.Errorf("目标权重无法解析：%w", err)
		}
		grouped := make(map[string]*PairView)
		for _, item := range items {
			if item.PairID == "" {
				continue
			}
			weight, err := shared.ParseDecimal(item.TargetWeight)
			if err != nil {
				return nil, err
			}
			view := grouped[item.PairID]
			if view == nil {
				view = &PairView{ID: item.PairID}
				grouped[item.PairID] = view
			}
			leg := PairLegView{InstrumentID: item.InstrumentID, weight: weight}
			if weight.IsNegative() {
				view.Short = leg
			} else {
				view.Long = leg
			}
		}
		for _, view := range grouped {
			if view.Long.weight.IsZero() || view.Short.weight.IsZero() {
				continue
			}
			view.TargetRatio = view.Short.weight.Abs().Div(view.Long.weight)
			key := [2]string{min(view.Long.InstrumentID, view.Short.InstrumentID), max(view.Long.InstrumentID, view.Short.InstrumentID)}
			if index, ok := seen[key]; ok {
				views[index] = *view
				continue
			}
			seen[key] = len(views)
			views = append(views, *view)
		}
	}
	return views, nil
}
