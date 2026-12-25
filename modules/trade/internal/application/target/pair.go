package target

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

// 本文件是配对目标（同一个 pair_id 的一多一空两条腿）的双腿保护：两条腿照常同时下单，执行器只盯偏差，配不平就把多出来的那条腿
// 退回去，这一对一段时间内不再加仓。不识别是哪种原因下不了单，也不做两条腿的交替推进。
const (
	// pairGapTolerance 是两条腿进度相差多少算没配平。
	pairGapTolerance = "0.1"
	// pairGapGrace 是没配平持续多久就退回。
	pairGapGrace = 2 * time.Minute
	// pairGapStale 是两次检查相隔多久就重新计时：组合暂停、不在执行期间没有检查，不能一恢复就当成已经持续了很久。
	pairGapStale = time.Minute
	// pairCooldown 是退回之后不再加仓的时长：策略每根 K 线都会重发目标，不冷却就会反复开仓再退回。
	pairCooldown = 24 * time.Hour
	// pairRecheck 是没配平时多久再看一次：已收敛、已阻塞的目标不会被定时扫描。
	pairRecheck = 15 * time.Second

	// pairProgressStep 是落后的腿至少往前走多少才算有进展：目标数量随价格每根微动，零星变化不能一直重新计时。
	pairProgressStep = "0.01"

	reasonPairCooldown = "配对的两条腿没有配平，已退回，24 小时内不加仓"
)

var (
	pairGapLimit  = shared.MustDecimal(pairGapTolerance)
	pairStepLimit = shared.MustDecimal(pairProgressStep)
)

// pairLeg 是配对的一条腿：目标原文里的数量与保持标记。下架、停牌会改动 desired，进度只能按原文算。
type pairLeg struct {
	instrumentID string
	quantity     shared.Decimal
	hold         bool
}

type targetPair struct {
	id   string
	legs [2]pairLeg
}

// targetPairs 返回目标里的配对（按 id 排序）；没有配对字段的目标返回空，后面的处理全部跳过。
func targetPairs(target store.LogicalAccountTargetRecord) ([]targetPair, error) {
	grouped := make(map[string][]pairLeg)
	for _, item := range target.Targets {
		if item.PairID == "" {
			continue
		}
		leg := pairLeg{instrumentID: item.InstrumentID, hold: item.Hold}
		if !item.Hold {
			quantity, err := shared.ParseDecimal(item.Quantity)
			if err != nil {
				return nil, err
			}
			leg.quantity = quantity
		}
		grouped[item.PairID] = append(grouped[item.PairID], leg)
	}
	pairs := make([]targetPair, 0, len(grouped))
	for id, legs := range grouped {
		if len(legs) != 2 {
			return nil, fmt.Errorf("%w: 配对 %s 不是两条腿", ErrInvalidTarget, id)
		}
		pairs = append(pairs, targetPair{id: id, legs: [2]pairLeg{legs[0], legs[1]}})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].id < pairs[j].id })
	return pairs, nil
}

// legTrade 是一条腿现在能不能交易。
type legTrade int

const (
	legTradable legTrade = iota
	// legReduceOnly：在下架名单里但还能交易。
	legReduceOnly
	// legSuspended：交易所临时停牌，不在下架名单里，恢复后照常交易。
	legSuspended
	// legGone：正在做下架清仓、已经下架，或没有成员支持。
	legGone
)

func legTradeOf(members []memberState, instrumentID string) legTrade {
	state := legGone
	for _, member := range members {
		if member.suspended[instrumentID] {
			state = legSuspended
			continue
		}
		if _, ok := member.instruments[instrumentID]; !ok || member.skip[instrumentID] {
			continue
		}
		if !member.reduceOnly[instrumentID] {
			return legTradable
		}
		return legReduceOnly
	}
	return state
}

func confirmedQuantity(members []memberState, instrumentID string) shared.Decimal {
	total := shared.Zero()
	for _, member := range members {
		total = total.Add(member.positions[instrumentID])
	}
	return total
}

// legProgress 是一条腿的进度：当前持仓 ÷ 目标数量，限制在 0 到 1；方向相反按 0。
func legProgress(target, position shared.Decimal) shared.Decimal {
	one := shared.MustDecimal("1")
	switch {
	case target.IsZero():
		return one
	case position.IsZero() || !sameSign(target, position):
		return shared.Zero()
	case position.Abs().Cmp(target.Abs()) >= 0:
		return one
	}
	return position.Div(target)
}

// alignLeg 返回一条腿只减不加、对齐到进度 progress 时的目标数量（progress 不大于这条腿自己的进度）。
func alignLeg(target, position, progress shared.Decimal) shared.Decimal {
	if progress.IsZero() {
		return shared.Zero()
	}
	if legProgress(target, position).Cmp(progress) == 0 && position.Abs().Cmp(target.Abs()) < 0 {
		return position // 就是较小的那条腿：保持现有数量，不受除法取整影响
	}
	quantity := shared.FloorToStep(target.Abs().Mul(progress), store.LogicalTargetQuantityStep)
	if target.IsNegative() {
		return quantity.Neg()
	}
	return quantity
}

// pairKey 是一个组合里的一对；带上两条腿的标的，沿用原 id 换了合约就是新的一对。
type pairKey struct{ spaceID, logicalAccountID, pairID, legs string }

func pairKeyOf(spaceID, logicalAccountID string, pair targetPair) pairKey {
	legs := []string{pair.legs[0].instrumentID, pair.legs[1].instrumentID}
	sort.Strings(legs)
	return pairKey{spaceID, logicalAccountID, pair.id, legs[0] + "|" + legs[1]}
}

// pairGap 是一对没配平的计时。
type pairGap struct {
	since, seen time.Time
	// lagging 是开始计时时的较小进度：落后的腿又往前走了一步就重新计时。
	lagging shared.Decimal
}

// pairGuard 记没配平的计时与冷却，只在内存里：Trade 重启后忘记，最坏多一次开仓再退回。
type pairGuard struct {
	mu       sync.Mutex
	gaps     map[pairKey]pairGap
	cooldown map[pairKey]time.Time
}

func (g *pairGuard) cooling(key pairKey, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, ok := g.cooldown[key]
	if ok && !now.Before(until) {
		delete(g.cooldown, key)
		return false
	}
	return ok
}

// forgetGaps 清掉这个组合里已经不在目标中的配对的计时；冷却保留到期。
func (g *pairGuard) forgetGaps(spaceID, logicalAccountID string, pairs []targetPair) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for key := range g.gaps {
		if key.spaceID != spaceID || key.logicalAccountID != logicalAccountID {
			continue
		}
		if !slices.ContainsFunc(pairs, func(pair targetPair) bool { return pairKeyOf(spaceID, logicalAccountID, pair) == key }) {
			delete(g.gaps, key)
		}
	}
}

func (g *pairGuard) clearGap(key pairKey) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.gaps, key)
}

// noteGap 记一次没配平；持续满 grace 时转入冷却并返回真。
func (g *pairGuard) noteGap(key pairKey, lagging shared.Decimal, now time.Time, grace time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	gap, ok := g.gaps[key]
	if !ok || now.Sub(gap.seen) > pairGapStale || lagging.Sub(gap.lagging).Cmp(pairStepLimit) >= 0 {
		gap.since, gap.lagging = now, lagging
	}
	gap.seen = now
	if now.Sub(gap.since) < grace {
		if g.gaps == nil {
			g.gaps = make(map[pairKey]pairGap)
		}
		g.gaps[key] = gap
		return false
	}
	delete(g.gaps, key)
	if g.cooldown == nil {
		g.cooldown = make(map[pairKey]time.Time)
	}
	g.cooldown[key] = now.Add(pairCooldown)
	return true
}

func (e *Executor) pairGuard() *pairGuard {
	if e.sharedPairs != nil {
		return e.sharedPairs
	}
	return &e.pairs
}

// coolingUntil 返回一对的冷却到期时刻；没在冷却时返回零值。
func (g *pairGuard) coolingUntil(key pairKey, now time.Time) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until := g.cooldown[key]; now.Before(until) {
		return until
	}
	return time.Time{}
}

// CoolingPairs 返回一个组合里正在冷却的配对 id（排序）。
func (e *Executor) CoolingPairs(spaceID, logicalAccountID string) []string {
	guard, now := e.pairGuard(), e.now()
	guard.mu.Lock()
	defer guard.mu.Unlock()
	var ids []string
	for key, until := range guard.cooldown {
		if key.spaceID == spaceID && key.logicalAccountID == logicalAccountID && now.Before(until) {
			ids = append(ids, key.pairID)
		}
	}
	sort.Strings(ids)
	return slices.Compact(ids)
}

// pairPlan 是一轮里各对的处理结果。
type pairPlan struct {
	pairs []targetPair
	// watched 是照常执行、要盯偏差的配对；aligned 是只减不加、对齐到较小进度的配对（冷却中，或一条腿在下架名单里）。
	watched []targetPair
	aligned []targetPair
	// unwinding 是因为另一条腿不能交易而要平掉的腿。
	unwinding map[string]struct{}
	// cooled 是正在冷却的腿，写进目标的 blocked_targets 让界面看得到原因。
	cooled map[string]struct{}
}

// applyPairs 在下架截断之后按配对改写 desired，Converge、到位查询和过期差额检查共用。每一对从上往下，第一个命中为准：
//  1. 任一条腿正在下架清仓、已不能交易：另一条腿平到 0，保持标记也不例外；
//  2. 两条腿都保持：不动；
//  3. 任一条腿临时停牌，或只有一条腿是保持：两条腿都不动；
//  4. 冷却中，或任一条腿在下架名单里但还能交易：两条腿只减不加，对齐到较小的进度；
//  5. 其余照常执行，偏差由 watchPairs 盯。
func (e *Executor) applyPairs(spaceID, logicalAccountID string, pairs []targetPair, desired map[string]desiredTarget, members []memberState) pairPlan {
	plan := pairPlan{pairs: pairs, cooled: make(map[string]struct{}), unwinding: make(map[string]struct{})}
	now := e.now()
	for _, pair := range pairs {
		first, second := pair.legs[0], pair.legs[1]
		states := [2]legTrade{legTradeOf(members, first.instrumentID), legTradeOf(members, second.instrumentID)}
		has := func(state legTrade) bool { return states[0] == state || states[1] == state }
		switch {
		case has(legGone):
			for index, leg := range pair.legs {
				if states[index] == legGone {
					desired[leg.instrumentID] = desiredTarget{Hold: true} // 本来就动不了，不再为它单独记一条阻塞
					continue
				}
				desired[leg.instrumentID] = desiredTarget{Quantity: shared.Zero()}
				plan.unwinding[leg.instrumentID] = struct{}{}
			}
		case first.hold && second.hold:
		case has(legSuspended), first.hold != second.hold:
			for _, leg := range pair.legs {
				desired[leg.instrumentID] = desiredTarget{Hold: true}
			}
		case e.pairGuard().cooling(pairKeyOf(spaceID, logicalAccountID, pair), now):
			plan.cool(pair, desired, members)
		case has(legReduceOnly):
			plan.align(pair, desired, members)
		default:
			plan.watched = append(plan.watched, pair)
		}
	}
	return plan
}

// onlyUnwind 在账户里有不能交易的持仓时用：那部分持仓没有计入，按目标加仓会重复买，所以除了要平掉的腿，其余目标都不动。
func (p *pairPlan) onlyUnwind(desired map[string]desiredTarget) {
	for instrumentID := range desired {
		if _, ok := p.unwinding[instrumentID]; !ok {
			desired[instrumentID] = desiredTarget{Hold: true}
		}
	}
	p.watched, p.aligned = nil, nil
}

// instruments 返回全部配对的腿。
func (p pairPlan) instruments() map[string]struct{} {
	ids := make(map[string]struct{}, 2*len(p.pairs))
	for _, pair := range p.pairs {
		ids[pair.legs[0].instrumentID], ids[pair.legs[1].instrumentID] = struct{}{}, struct{}{}
	}
	return ids
}

func (p *pairPlan) cool(pair targetPair, desired map[string]desiredTarget, members []memberState) {
	for _, leg := range pair.legs {
		p.cooled[leg.instrumentID] = struct{}{}
	}
	p.align(pair, desired, members)
}

func (p *pairPlan) align(pair targetPair, desired map[string]desiredTarget, members []memberState) {
	progress, _, _ := pairProgress(pair, members)
	for _, leg := range pair.legs {
		desired[leg.instrumentID] = desiredTarget{Quantity: alignLeg(leg.quantity, confirmedQuantity(members, leg.instrumentID), progress)}
	}
	p.aligned = append(p.aligned, pair)
}

// pairProgress 返回两条腿中较小的进度、两者之差，以及落后的那条腿。
func pairProgress(pair targetPair, members []memberState) (lagging, gap shared.Decimal, leg pairLeg) {
	first := legProgress(pair.legs[0].quantity, confirmedQuantity(members, pair.legs[0].instrumentID))
	second := legProgress(pair.legs[1].quantity, confirmedQuantity(members, pair.legs[1].instrumentID))
	if first.Cmp(second) <= 0 {
		return first, second.Sub(first), pair.legs[0]
	}
	return second, first.Sub(second), pair.legs[1]
}

// watchPairs 检查照常执行的各对有没有配平，没有在途子单时调用（在途的先等结果）。没配平持续满时限的转入冷却，并把 desired 改成
// 退回对齐，这一轮就下退回的单。返回多久之后再看一次，0 表示都配平了。
func (e *Executor) watchPairs(ctx context.Context, spaceID, logicalAccountID string, plan *pairPlan, inputs laneInputs) (time.Duration, error) {
	guard, now := e.pairGuard(), e.now()
	guard.forgetGaps(spaceID, logicalAccountID, plan.pairs)
	// 两批之间本来就要等，批间隔设得长时时限跟着放宽。
	recheck, grace := time.Duration(0), pairGapGrace+e.batchInterval(inputs.members, inputs.env.settings)
	for _, pair := range plan.aligned {
		if _, gap, _ := pairProgress(pair, inputs.members); gap.Cmp(pairGapLimit) > 0 {
			recheck = pairRecheck // 退回的单还没成交，继续看着
		}
	}
	for _, pair := range plan.watched {
		key := pairKeyOf(spaceID, logicalAccountID, pair)
		lagging, gap, leg := pairProgress(pair, inputs.members)
		if gap.Cmp(pairGapLimit) <= 0 {
			guard.clearGap(key)
			continue
		}
		satisfied, err := e.laggingSatisfied(ctx, inputs, pair, leg)
		if err != nil {
			return 0, err
		}
		if satisfied {
			guard.clearGap(key)
			continue
		}
		recheck = pairRecheck
		if !guard.noteGap(key, lagging, now, grace) {
			continue
		}
		log.WarnContextf(ctx, "交易关注项：组合 %s 的配对 %s 有一条腿没有跟上（%s 只到 %s），把另一条腿退回，24 小时内不再加仓",
			logicalAccountID, pair.id, leg.instrumentID, lagging.RoundDown(4).String())
		plan.cool(pair, inputs.desired, inputs.members)
	}
	return recheck, nil
}

// laggingSatisfied 报告落后的腿是不是本来就不用再下单：两条腿都有同方向的持仓，差的那点在调仓阈值内或低于最小下单额。
// 从空仓开始的不算，那是没开起来。
func (e *Executor) laggingSatisfied(ctx context.Context, inputs laneInputs, pair targetPair, lagging pairLeg) (bool, error) {
	for _, leg := range pair.legs {
		position := confirmedQuantity(inputs.members, leg.instrumentID)
		if position.IsZero() || !sameSign(position, leg.quantity) {
			return false, nil
		}
	}
	status, err := e.laneStatus(ctx, inputs, lagging.instrumentID)
	if err != nil {
		return false, err
	}
	return status.State == LaneInPlace || status.State == LaneBelowMinNotional || status.State == LaneBelowLot, nil
}

// cooledItems 返回冷却中的腿在 blocked_targets 里的说明（顺延，不算阻塞）。
func (p pairPlan) cooledItems() []store.BlockedTarget {
	var items []store.BlockedTarget
	for _, pair := range p.pairs {
		for _, leg := range pair.legs {
			if _, ok := p.cooled[leg.instrumentID]; ok {
				items = append(items, store.BlockedTarget{InstrumentID: leg.instrumentID, Quantity: leg.quantity.String(),
					Reason: reasonPairCooldown, ReasonCode: store.BlockedReasonPairCooldown, Deferred: true})
			}
		}
	}
	return items
}

// PairFindingKind 是需要人看的情形。
type PairFindingKind int

const (
	// PairUnbalanced：实际名义比例偏离目标比例，或持仓方向与目标相反。
	PairUnbalanced PairFindingKind = iota + 1
	// PairLegSuspended：配对持有着，但有一条腿停牌，判断不了、也调不了仓。
	PairLegSuspended
	// PairLeftover：目标里已经没有、却还没平掉的持仓。
	PairLeftover
	// PairUnknown：这一轮取不到报价，判断不了；调用方沿用之前的结论。
	PairUnknown
)

// PairFinding 是一次扫描里需要人看的一项，Subject 是配对 id 或标的。调用方按持续时间决定要不要报。
type PairFinding struct {
	Kind    PairFindingKind
	Subject string
}

// PairFindings 按最新的目标和实际持仓检查配对组合，组合暂停、目标过期、策略停用之后同样检查；不是配对组合时返回空。
// 用实际名义比例而不是进度：减仓时一条腿减不下来，进度仍是 1，看不出来。
func (e *Executor) PairFindings(ctx context.Context, target store.LogicalAccountTargetRecord) ([]PairFinding, error) {
	pairs, err := targetPairs(target)
	if err != nil {
		return nil, err
	}
	reader := e.reader()
	if len(pairs) == 0 {
		// 整对平仓后目标里就没有配对了：空目标时看这个组合最近一份不为空的目标。
		if len(target.Targets) > 0 {
			return nil, nil
		}
		used, err := reader.Store.LastTargetHadPairs(ctx, target.SpaceID, target.LogicalAccountID)
		if err != nil || !used {
			return nil, err
		}
	}
	flattens, err := reader.runningDelistFlattens(ctx, target.SpaceID, target.LogicalAccountID)
	if err != nil {
		return nil, err
	}
	members, err := reader.loadMembers(ctx, target.SpaceID, target.LogicalAccountID, flattens)
	if err != nil {
		return nil, err
	}
	logical, err := reader.Store.GetLogicalAccount(ctx, target.SpaceID, target.LogicalAccountID)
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
	weights, err := reader.targetWeights(ctx, target, len(pairs) > 0)
	if err != nil {
		return nil, err
	}
	var findings []PairFinding
	listed := make(map[string]struct{}, len(target.Targets))
	for _, pair := range pairs {
		if kind := reader.pairFinding(ctx, pair, weights, members, minimum); kind != 0 {
			findings = append(findings, PairFinding{Kind: kind, Subject: pair.id})
		}
	}
	for _, item := range target.Targets {
		listed[item.InstrumentID] = struct{}{}
	}
	for _, instrumentID := range laneIDs(nil, members) {
		if _, ok := listed[instrumentID]; ok {
			continue
		}
		if !heldLeg(members, instrumentID) {
			continue
		}
		// 取不到报价时按没平掉处理：宁可多报，不能因为一个标的没价就不报。
		if notional, err := reader.legNotional(ctx, members, instrumentID); err != nil || notional.Cmp(minimum) > 0 {
			findings = append(findings, PairFinding{Kind: PairLeftover, Subject: instrumentID})
		}
	}
	// 停牌、已下架的持仓不在 positions 里，单独列。
	for _, member := range members {
		for instrumentID := range member.halted {
			if _, ok := listed[instrumentID]; !ok {
				findings = append(findings, PairFinding{Kind: PairLeftover, Subject: instrumentID})
			}
		}
		for _, item := range member.blocked {
			findings = append(findings, PairFinding{Kind: PairLeftover, Subject: item.InstrumentID})
		}
	}
	return findings, nil
}

// targetWeights 从目标历史取这份目标各标的的权重：保持不动的腿在目标里没有数量，比例只能从权重算。
func (e *Executor) targetWeights(ctx context.Context, target store.LogicalAccountTargetRecord, needed bool) (map[string]shared.Decimal, error) {
	if !needed {
		return nil, nil
	}
	history, err := e.Store.GetAcceptedTargetHistory(ctx, target.SpaceID, target.TargetID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []orderedWeight
	if err := json.Unmarshal([]byte(history.WeightsJSON), &items); err != nil {
		return nil, fmt.Errorf("目标 %s 的权重无法解析：%w", target.TargetID, err)
	}
	weights := make(map[string]shared.Decimal, len(items))
	for _, item := range items {
		weight, err := shared.ParseDecimal(item.TargetWeight)
		if err != nil {
			return nil, err
		}
		weights[item.InstrumentID] = weight
	}
	return weights, nil
}

// pairFinding 判断一对有没有配平：名义比例偏离目标超过 10% 且差额超过最小下单额，或持仓方向与目标相反。没有问题返回 0。
func (e *Executor) pairFinding(ctx context.Context, pair targetPair, weights map[string]shared.Decimal, members []memberState, minimum shared.Decimal) PairFindingKind {
	held, suspended, halted := 0, false, false
	for _, leg := range pair.legs {
		if heldLeg(members, leg.instrumentID) {
			held++
		}
		suspended = suspended || legTradeOf(members, leg.instrumentID) == legSuspended
		for _, member := range members {
			halted = halted || member.halted[leg.instrumentID]
		}
	}
	switch {
	case held == 0 && !halted:
		return 0
	case suspended:
		return PairLegSuspended // 停牌的持仓没有读进来，算不出比例
	}
	var notionals, shares [2]shared.Decimal
	for index, leg := range pair.legs {
		weight, position := weights[leg.instrumentID], confirmedQuantity(members, leg.instrumentID)
		if weight.IsZero() {
			return 0
		}
		notional, err := e.legNotional(ctx, members, leg.instrumentID)
		switch {
		case err != nil && held == 1:
			return PairUnbalanced // 只剩一条腿，没有报价也知道没配平
		case err != nil:
			return PairUnknown
		case !position.IsZero() && !sameSign(position, weight) && notional.Cmp(minimum) > 0:
			return PairUnbalanced
		}
		notionals[index], shares[index] = notional, weight.Abs()
	}
	// 换算到同一口径：第一条腿的名义 × 目标比例，应当等于第二条腿的名义。
	expected := notionals[0].Mul(shares[1]).Div(shares[0])
	diff, larger := expected.Sub(notionals[1]).Abs(), expected
	if notionals[1].Cmp(larger) > 0 {
		larger = notionals[1]
	}
	if diff.Cmp(minimum) > 0 && diff.Cmp(larger.Mul(pairGapLimit)) > 0 {
		return PairUnbalanced
	}
	return 0
}

// heldLeg 报告是否持有一条腿：逐个成员按各自的规则看，不够一笔最小数量的零头不算。
func heldLeg(members []memberState, instrumentID string) bool {
	if confirmedQuantity(members, instrumentID).IsZero() {
		return false
	}
	for _, member := range members {
		position := member.positions[instrumentID]
		if position.IsZero() {
			continue
		}
		if instrument, ok := member.instruments[instrumentID]; !ok || !belowMinimumQuantity(position, instrument) {
			return true
		}
	}
	return false
}

// legNotional 是一条腿当前持仓的名义价值；没有持仓时不取报价。
func (e *Executor) legNotional(ctx context.Context, members []memberState, instrumentID string) (shared.Decimal, error) {
	position := confirmedQuantity(members, instrumentID)
	if position.IsZero() {
		return shared.Zero(), nil
	}
	price, err := e.legPrice(ctx, members, instrumentID)
	if err != nil {
		return shared.Zero(), err
	}
	return position.Abs().Mul(price), nil
}

func (e *Executor) legPrice(ctx context.Context, members []memberState, instrumentID string) (shared.Decimal, error) {
	for _, member := range members {
		instrument, ok := member.instruments[instrumentID]
		if !ok {
			continue
		}
		quote, err := e.Prices.LatestPrice(ctx, member.account.TradingAccountID, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol))
		if err != nil {
			return shared.Zero(), err
		}
		return quote.Price, nil
	}
	return shared.Zero(), fmt.Errorf("%w: 标的 %s 没有可用的报价来源", ErrInvalidTarget, strings.TrimSpace(instrumentID))
}
