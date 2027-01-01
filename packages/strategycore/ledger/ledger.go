// Package ledger 是理论账本：按收盘价模拟现货与永续的成交、手续费与逐期结算，研究回放与策略池的成员净值共用。
package ledger

import (
	"errors"
	"math"
	"sort"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
)

const (
	convergenceTolerance = 1e-9
	maxIterations        = 10
	// dustRatio 是相对总权益的粉尘比例：不超过 dustRatio × max(权益, 1) 的金额视为浮点误差，
	// 不交易、不算目标未达成，也不保留为持仓。绝对阈值会在初始权益较大时把迭代残差误报为未成交。
	dustRatio = 1e-9
)

// Position 是一个标的在一个市场的理论持仓。
type Position struct {
	// Quantity 现货不为负；永续带符号，空头为负。
	Quantity  float64 `json:"quantity"`
	LastPrice float64 `json:"last_price"`
	// Value 是 Quantity × LastPrice：现货是市值，永续是名义价值（空头为负）。
	Value float64 `json:"value"`
	// LastAdjFactor 是上次估值或建仓时记录的后复权因子；未提供复权因子时为 0（省略）。
	LastAdjFactor float64 `json:"last_adj_factor,omitempty"`
	Frozen        bool    `json:"frozen,omitempty"`
	MissingBars   int     `json:"missing_bars,omitempty"`
}

// Ledger 是理论账本：现金与持仓数量，不读 Trade。持仓键是 engine.TargetKey（标的 + 市场），同一个币的现货与永续是两个持仓，
// 不互相抵消；没有市场后缀的键按现货类处理。
//
// 现货按现金成交，权益里计入市值。永续不占用现金，按收盘价逐期结算：每期有价时把 Quantity × (收盘价 − 上期价) 记入现金，
// 权益 = 现金 + 现货市值，成交只改数量并扣手续费。这样永续的盈利可以用来买现货，亏损会减少现金（现金可以为负，此时现货买入被缩减为 0，
// 目标权重按缩小后的权益折算，现货随后被卖出补回现金）。没有价格的永续持仓冻结，不结算。不模拟强平与保证金率。
//
// 资金费（只在 Step.Funding 非 nil 时计）：第 k 根的费率是这一根开盘时刻的结算，那一刻持有的是第 k−1 根收盘调仓之前的仓位，
// 所以每根估值后把永续持仓的带符号名义价值存成 FundingBasis，下一根按它乘本根费率结算进现金（费率为正时多头付、空头收）。
//
// 滑点（SlippageRate，默认 0）：成交价在收盘价上按方向加减这个比例，买入上浮、卖出下浮。成交数量仍按收盘价的名义金额算、持仓仍按
// 收盘价估值，滑点按成交的名义金额乘比例从现金里扣（与按成交价成交在现金上等价）；手续费按收盘价的名义金额计。
// 缺价清算与爆仓后的平仓同样计滑点。
//
// 每根依次调用 Mark（估值与结算）和 Rebalance（清算与调仓）；Step 是两者的合写。
type Ledger struct {
	Cash      float64              `json:"cash"`
	Positions map[string]*Position `json:"positions"`
	// SpotFeeRate 是现货类（现货、股票）的单边手续费率，SwapFeeRate 是永续的。
	SpotFeeRate    float64 `json:"spot_fee_rate"`
	SwapFeeRate    float64 `json:"swap_fee_rate"`
	LiquidateAfter int     `json:"liquidate_after"`
	// SlippageRate 是滑点比例（基点 / 10000），现货、永续相同；策略池的成员账本不计滑点。
	SlippageRate float64 `json:"slippage_rate,omitempty"`
	// RebalanceThreshold 是调仓阈值：|目标金额 − 当前金额| 不超过 |目标金额| × 它时不调，与 Trade 默认的 TARGET_RATIO 相同；
	// 0 表示每根都精确调仓。开仓、清仓与反向不受限制；策略池的成员账本不用。
	RebalanceThreshold float64 `json:"rebalance_threshold,omitempty"`
	// Bankrupt 在持仓期间权益降到不超过 0 时置位（模拟爆仓）：之后各期忽略目标，可成交的持仓全部平掉、不再开仓，空仓直到结束。
	// 没有这条规则时负权益会让“目标权重 × 权益”变成反向持仓，账户靠反向持仓“复活”。
	Bankrupt bool `json:"bankrupt,omitempty"`
	// FundingBasis 是上一根估值后、调仓前各永续持仓的带符号名义价值（按上一根收盘价），本根据此结算资金费；只在计资金费时记录。
	FundingBasis map[string]float64 `json:"funding_basis,omitempty"`
	// marked 为真表示本根已经估值、还没有调仓：同一根不能重复估值。
	marked bool
}

// NewLedger 用初始现金构造账本；spotFeeBps 与 swapFeeBps 是现货类与永续的单边手续费（基点）。
func NewLedger(initialCash, spotFeeBps, swapFeeBps float64, liquidateAfter int) *Ledger {
	return &Ledger{Cash: initialCash, Positions: map[string]*Position{}, SpotFeeRate: spotFeeBps / 10000, SwapFeeRate: swapFeeBps / 10000, LiquidateAfter: liquidateAfter}
}

// Step 的输入：当期各（标的, 市场）的价格（只含有价的）与目标权重，键是 engine.TargetKey。OK 为 false 表示本期 skipped。
// ClosePrices 非 nil 时表示“次根开盘成交（next_open）”两段步进：Prices 为本期开盘成交价（调仓前按它估值、除权、结算资金费，
// 再按它执行本期目标），调仓后按 ClosePrices 估值至本期收盘价并更新次期资金费快照；为 nil 时按单段收盘价（Prices）估值并调仓。
// AdjFactors 是本期各（标的, 市场）的后复权因子（可选）；NoBuy / NoSell 标记本期不可买入（涨停）或不可卖出（跌停）的键。
// Hold 是只保持数量的键（冻结的持仓，engine.HeldKeys）：不交易、不计费，也不算目标未达成。
// Suspended 标记本期处于停牌状态的键：无价时只冻结不递增 MissingBars，不因连续停牌触发 LiquidateAfter 强平；
// 退市等非停牌缺价仍按 MissingBars 与 LiquidateAfter 清算。
// Funding 是本根累计的资金费率（键是永续的 engine.TargetKey，只含有值的）；nil 表示不计资金费，空映射表示计资金费但本根没有费率。
type Step struct {
	Prices      map[string]float64
	ClosePrices map[string]float64
	AdjFactors  map[string]float64
	NoBuy       map[string]bool
	NoSell      map[string]bool
	Targets     map[string]float64
	Hold        []string
	Suspended   map[string]bool
	OK          bool
	Funding     map[string]float64
}

// Outcome 是一期账本变化。
type Outcome struct {
	EquityBefore float64 `json:"equity_before"`
	EquityAfter  float64 `json:"equity_after"`
	Traded       float64 `json:"traded"`
	Fee          float64 `json:"fee"`
	Turnover     float64 `json:"turnover"`
	// Slippage 是本根成交的滑点成本（成交的名义金额乘滑点比例，已从现金扣除）；不计滑点时为 0、不输出。
	Slippage float64 `json:"slippage,omitempty"`
	// Funding 是本根结算的资金费（正数为支出、负数为收入），已经计入 EquityBefore。
	Funding  float64  `json:"funding,omitempty"`
	Unfilled []string `json:"unfilled,omitempty"`
	// UnfilledReasons 记录因涨跌停等显式原因未达成的标的键 → 原因码（"limit_up" | "limit_down"）；没有时省略。
	UnfilledReasons map[string]string `json:"unfilled_reasons,omitempty"`
	// CloseFlattened 记录 next_open 收盘阶段爆仓强平的持仓键（仅内部供事件提取按收盘价记价，不落入 JSON）。
	CloseFlattened []string `json:"-"`
	Liquidated     []string `json:"liquidated,omitempty"`
	// BuyScale 只在现金不足、现货买入被按比例缩减时给出（现金为 0 时为 0）。
	BuyScale *float64 `json:"buy_scale,omitempty"`
	// Bankrupt 只在权益首次降到不超过 0 的那一期为真（模拟爆仓）；此后各期空仓。
	Bankrupt bool `json:"bankrupt,omitempty"`
	// SpotValue 是期末现货类持仓的市值之和；SwapValue 是永续持仓的净名义价值（多头为正，空头为负）；
	// SwapGrossValue 是永续持仓的总名义价值之和（绝对值相加，多空不抵消）。
	SpotValue      float64 `json:"spot_value"`
	SwapValue      float64 `json:"swap_value"`
	SwapGrossValue float64 `json:"swap_gross_value"`
	// 以下分腿归因与单标的成交额字段仅在回放内存中汇总进 Metrics，不写入逐期 summary_json。
	LongPricePnL    float64            `json:"-"`
	ShortPricePnL   float64            `json:"-"`
	LongFee         float64            `json:"-"`
	ShortFee        float64            `json:"-"`
	LongSlippage    float64            `json:"-"`
	ShortSlippage   float64            `json:"-"`
	LongFunding     float64            `json:"-"`
	ShortFunding    float64            `json:"-"`
	LongGrossValue  float64            `json:"-"`
	ShortGrossValue float64            `json:"-"`
	TradedByKey     map[string]float64 `json:"-"`
}

func isSwapKey(key string) bool {
	_, market := engine.SplitTargetKey(key)
	return market == dsl.MarketSwap
}

func (l *Ledger) feeRate(key string) float64 {
	if isSwapKey(key) {
		return l.SwapFeeRate
	}
	return l.SpotFeeRate
}

// Equity 返回当前估值下的总权益（含冻结持仓）：现金加现货市值，永续的盈亏已经结算进现金。
func (l *Ledger) Equity() float64 {
	total := l.Cash
	for _, key := range l.sortedIDs() {
		if !isSwapKey(key) {
			total += l.Positions[key].Value
		}
	}
	return total
}

// Holdings 返回非零持仓的数量。
func (l *Ledger) Holdings() int {
	return len(l.Positions)
}

// values 返回期末现货类持仓市值、永续净名义价值、永续总名义价值，以及多头/空头总敞口绝对值之和。
func (l *Ledger) values() (spot, swapNet, swapGross, longGross, shortGross float64) {
	for _, key := range l.sortedIDs() {
		value := l.Positions[key].Value
		if isSwapKey(key) {
			swapNet += value
			absVal := math.Abs(value)
			swapGross += absVal
			if value > 0 {
				longGross += value
			} else if value < 0 {
				shortGross += absVal
			}
		} else {
			spot += value
			if value > 0 {
				longGross += value
			}
		}
	}
	return spot, swapNet, swapGross, longGross, shortGross
}

// recordMarkPricePnL 将单标的估值价差盈亏按持仓方向累入多头腿或空头腿。
func recordMarkPricePnL(outcome *Outcome, id string, quantity, oldPrice, newPrice float64) {
	pnl := float64(quantity * (newPrice - oldPrice))
	if !isSwapKey(id) {
		outcome.LongPricePnL += pnl
		return
	}
	if quantity > 0 {
		outcome.LongPricePnL += pnl
	} else if quantity < 0 {
		outcome.ShortPricePnL += pnl
	}
}

// recordLegTrade 按多空拆分后的成交名义金额累加总成交额、手续费与滑点（trackCapacity 为真时同时记录到 TradedByKey）。
func recordLegTrade(outcome *Outcome, id string, longNotional, shortNotional, feeRate, slipRate float64, trackCapacity bool) (fee, slip float64) {
	longFee := float64(longNotional * feeRate)
	shortFee := float64(shortNotional * feeRate)
	longSlip := float64(longNotional * slipRate)
	shortSlip := float64(shortNotional * slipRate)
	notional := longNotional + shortNotional
	fee = longFee + shortFee
	slip = longSlip + shortSlip
	outcome.Traded += notional
	outcome.Fee += fee
	outcome.Slippage += slip
	outcome.LongFee += longFee
	outcome.ShortFee += shortFee
	outcome.LongSlippage += longSlip
	outcome.ShortSlippage += shortSlip
	if trackCapacity && notional > 0 {
		if outcome.TradedByKey == nil {
			outcome.TradedByKey = make(map[string]float64)
		}
		outcome.TradedByKey[id] += notional
	}
	return fee, slip
}

// splitSwapTradeNotional 把永续持仓从 oldVal 调仓 delta 到 oldVal+delta 的名义成交额拆分为多头腿与空头腿部分；
// 跨零反手时平旧仓部分归原方向腿、开新仓部分归新方向腿，保证两者之和恒等于 |delta|。
func splitSwapTradeNotional(oldVal, delta float64) (longNotional, shortNotional float64) {
	newVal := oldVal + delta
	switch {
	case oldVal >= 0 && newVal >= 0:
		return math.Abs(delta), 0
	case oldVal <= 0 && newVal <= 0:
		return 0, math.Abs(delta)
	case oldVal > 0 && newVal < 0:
		return oldVal, -newVal
	default:
		return newVal, -oldVal
	}
}

// Step 推进一期：ClosePrices 为 nil 时等于依次调用 Mark 与 Rebalance（不能与它们混用）；
// ClosePrices 非 nil 时按“次根开盘成交（next_open）”两段推进：开盘价估值/除权/资金费 → 开盘价调仓 → 收盘价估值并更新资金费快照。
func (l *Ledger) Step(step Step) Outcome {
	if step.ClosePrices != nil {
		return l.stepNextOpen(step)
	}
	return l.rebalance(l.markWithAdj(step.Prices, step.Funding, step.AdjFactors, step.Suspended), step)
}

// Mark 是一期的估值：永续按价差结算进现金，无价持仓冻结并累计缺价期数，按上一根的快照结算资金费，判定爆仓。
// 同一根重复调用报错；之后必须调用 Rebalance（skipped 期也要调用，只做收尾）。
func (l *Ledger) Mark(prices, funding map[string]float64) (Outcome, error) {
	return l.MarkWithSuspended(prices, funding, nil)
}

// MarkWithSuspended 与 Mark 相同，但对 suspended 中的停牌键仅冻结不递增 MissingBars。
func (l *Ledger) MarkWithSuspended(prices, funding map[string]float64, suspended map[string]bool) (Outcome, error) {
	if l.marked {
		return Outcome{}, errors.New("账本本根已经估值，同一根不能重复调用 Mark")
	}
	outcome := l.markWithAdj(prices, funding, nil, suspended)
	l.marked = true
	return outcome, nil
}

// Rebalance 是一期的调仓，outcome 是本根 Mark 的结果。ok 期依次：清算缺价达到阈值的冻结持仓 → 按总权益迭代扣费后的目标金额 →
// 先卖现货、再调永续、最后买现货（现货买入受现金约束，按比例缩减；永续不占用现金，不缩减）；skipped 期只做收尾。
func (l *Ledger) Rebalance(outcome Outcome, step Step) (Outcome, error) {
	if !l.marked {
		return Outcome{}, errors.New("账本本根还没有估值，调仓前必须先调用 Mark")
	}
	l.marked = false
	return l.rebalance(outcome, step), nil
}

// applyPositionAdjFactor 在除权除息日按后复权因子比值 r = adj_t / adj_{t-1} 同步调整持仓数量与参考价（红利再投资口径），
// 保持调整前后持仓市值 Q × P 不变，从而在后续按不复权价估值时得到连续的真实含权收益。
func applyPositionAdjFactor(position *Position, adj float64) {
	if adj <= 0 || math.IsNaN(adj) || math.IsInf(adj, 0) {
		return
	}
	if position.LastAdjFactor > 0 && adj != position.LastAdjFactor {
		ratio := adj / position.LastAdjFactor
		if ratio > 0 && !math.IsNaN(ratio) && !math.IsInf(ratio, 0) {
			position.Quantity *= ratio
			position.LastPrice /= ratio
			position.Value = position.Quantity * position.LastPrice
		}
	}
	position.LastAdjFactor = adj
}

func (l *Ledger) markWithAdj(prices, funding, adjFactors map[string]float64, suspended map[string]bool) Outcome {
	outcome := Outcome{}
	for _, id := range l.sortedIDs() {
		position := l.Positions[id]
		if price, ok := prices[id]; ok && price > 0 {
			applyPositionAdjFactor(position, adjFactors[id])
			recordMarkPricePnL(&outcome, id, position.Quantity, position.LastPrice, price)
			if isSwapKey(id) {
				l.Cash += float64(position.Quantity * (price - position.LastPrice))
			}
			position.LastPrice = price
			position.Frozen = false
			position.MissingBars = 0
		} else {
			position.Frozen = true
			if !suspended[id] {
				position.MissingBars++
			}
		}
		position.Value = position.Quantity * position.LastPrice
	}
	if funding != nil {
		outcome.Funding = l.settleFunding(funding, &outcome)
	}
	outcome.EquityBefore = l.Equity()
	// 有持仓（或现金已为负）时权益不超过 0 即爆仓；空账户的零权益不算。
	if !l.Bankrupt && outcome.EquityBefore <= 0 && (len(l.Positions) > 0 || l.Cash < 0) {
		l.Bankrupt, outcome.Bankrupt = true, true
	}
	return outcome
}

// stepNextOpen 按“次根开盘成交（next_open）”两段推进一期：
//  1. 开盘前对已有持仓应用本期除权因子、按开盘价（step.Prices）估值并结算本期开盘时刻资金费；
//  2. 在开盘价上执行上期信号目标（step.Targets / Hold / OK，受 NoBuy / NoSell 涨跌停约束）；
//  3. 按本期收盘价（step.ClosePrices）将调仓后持仓估值至期末、判定日内爆仓并更新次期资金费快照。
func (l *Ledger) stepNextOpen(step Step) Outcome {
	outcome := Outcome{}
	for _, id := range l.sortedIDs() {
		position := l.Positions[id]
		if openPrice, ok := step.Prices[id]; ok && openPrice > 0 {
			applyPositionAdjFactor(position, step.AdjFactors[id])
			recordMarkPricePnL(&outcome, id, position.Quantity, position.LastPrice, openPrice)
			if isSwapKey(id) {
				l.Cash += float64(position.Quantity * (openPrice - position.LastPrice))
			}
			position.LastPrice = openPrice
			position.Frozen = false
			position.MissingBars = 0
		} else {
			position.Frozen = true
			// 仅当非停牌且开盘与收盘均缺价（退市/无行情）时才累计一次缺价根数，避免停牌误清算或开收盘重复计数。
			if !step.Suspended[id] {
				if closePrice, hasClose := step.ClosePrices[id]; !hasClose || closePrice <= 0 {
					position.MissingBars++
				}
			}
		}
		position.Value = position.Quantity * position.LastPrice
	}
	if step.Funding != nil {
		outcome.Funding = l.payFunding(step.Funding, &outcome)
	}
	outcome.EquityBefore = l.Equity()
	if !l.Bankrupt && outcome.EquityBefore <= 0 && (len(l.Positions) > 0 || l.Cash < 0) {
		l.Bankrupt, outcome.Bankrupt = true, true
	}
	if l.Bankrupt && !step.OK && len(l.Positions) > 0 {
		l.flattenBankrupt(step.Prices, &outcome)
	}
	outcome = l.rebalance(outcome, step)

	for _, id := range l.sortedIDs() {
		position := l.Positions[id]
		if closePrice, ok := step.ClosePrices[id]; ok && closePrice > 0 {
			applyPositionAdjFactor(position, step.AdjFactors[id])
			recordMarkPricePnL(&outcome, id, position.Quantity, position.LastPrice, closePrice)
			if isSwapKey(id) {
				l.Cash += float64(position.Quantity * (closePrice - position.LastPrice))
			}
			position.LastPrice = closePrice
			position.Frozen = false
			position.MissingBars = 0
		} else {
			position.Frozen = true
		}
		position.Value = position.Quantity * position.LastPrice
	}
	// 日内从开盘到收盘期间权益跌穿 0（杠杆永续盘中爆仓），或开盘已爆仓但当时缺价的持仓在收盘恢复有价：
	// 立即按收盘价平掉可成交持仓，确保此后各期空仓、权益不再反向变动。
	if !l.Bankrupt && l.Equity() <= 0 && (len(l.Positions) > 0 || l.Cash < 0) {
		l.Bankrupt, outcome.Bankrupt = true, true
	}
	if l.Bankrupt && len(l.Positions) > 0 {
		outcome.CloseFlattened = l.flattenBankrupt(step.ClosePrices, &outcome)
	}
	if step.Funding != nil {
		l.snapshotFundingBasis()
	}
	outcome.EquityAfter = l.Equity()
	outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = l.values()
	return outcome
}

// flattenBankrupt 在爆仓后按给定价格平掉全部有价持仓，把成交额、费用、滑点与换手累入 outcome，并返回实际平掉的持仓键。
func (l *Ledger) flattenBankrupt(prices map[string]float64, outcome *Outcome) []string {
	var flattened []string
	for _, id := range l.sortedIDs() {
		position := l.Positions[id]
		price, ok := prices[id]
		if !ok || price <= 0 {
			continue
		}
		notional := math.Abs(position.Value)
		longNotional, shortNotional := notional, 0.0
		if isSwapKey(id) && position.Quantity < 0 {
			longNotional, shortNotional = 0, notional
		}
		fee, slip := recordLegTrade(outcome, id, longNotional, shortNotional, l.feeRate(id), l.SlippageRate, false)
		if isSwapKey(id) {
			l.Cash -= fee + slip
		} else {
			l.Cash += position.Value - slip - fee
		}
		delete(l.Positions, id)
		flattened = append(flattened, id)
	}
	if outcome.EquityBefore > 0 {
		outcome.Turnover = outcome.Traded / 2 / outcome.EquityBefore
	}
	return flattened
}

// payFunding 只按上一根快照结算本根资金费（不覆写 FundingBasis），返回支出（收入为负）。
func (l *Ledger) payFunding(funding map[string]float64, outcome *Outcome) float64 {
	paid := 0.0
	for _, key := range l.FundingKeys() {
		rate, ok := funding[key]
		if !ok || math.IsNaN(rate) || math.IsInf(rate, 0) {
			continue
		}
		basis := l.FundingBasis[key]
		item := float64(basis * rate)
		paid += item
		if basis > 0 {
			outcome.LongFunding += item
		} else if basis < 0 {
			outcome.ShortFunding += item
		}
	}
	l.Cash -= paid
	l.FundingBasis = nil
	return paid
}

// snapshotFundingBasis 记录当前永续持仓的带符号名义价值，供下一根结算资金费。
func (l *Ledger) snapshotFundingBasis() {
	l.FundingBasis = nil
	for _, id := range l.sortedIDs() {
		if position := l.Positions[id]; isSwapKey(id) && position.Value != 0 {
			if l.FundingBasis == nil {
				l.FundingBasis = make(map[string]float64)
			}
			l.FundingBasis[id] = position.Value
		}
	}
}

// settleFunding 按上一根的快照结算本根的资金费，并记下新快照（本根估值后、调仓前的永续名义价值），返回支出（收入为负）。
// 快照里的仓位在上一根收盘时平掉了也照付；上一根收盘新开的仓位不在快照里，不付。费率缺失或无效时按 0。
func (l *Ledger) settleFunding(funding map[string]float64, outcome *Outcome) float64 {
	paid := l.payFunding(funding, outcome)
	l.snapshotFundingBasis()
	return paid
}

// FundingKeys 返回下一根结算资金费要读费率的永续键（上一根估值后的快照，含之后平掉的仓位）。
func (l *Ledger) FundingKeys() []string {
	keys := make([]string, 0, len(l.FundingBasis))
	for key := range l.FundingBasis {
		keys = append(keys, key)
	}
	sortKeys(keys)
	return keys
}

func (l *Ledger) rebalance(outcome Outcome, step Step) Outcome {
	dust := float64(dustRatio * math.Max(outcome.EquityBefore, 1))
	if !step.OK {
		outcome.EquityAfter = outcome.EquityBefore
		outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = l.values()
		return outcome
	}
	for _, id := range l.sortedIDs() {
		position := l.Positions[id]
		if position.Frozen && !step.Suspended[id] && l.LiquidateAfter > 0 && position.MissingBars >= l.LiquidateAfter {
			// 现货按最后价卖出换回现金；永续的盈亏已按最后价结算，清算只扣手续费。
			notional := math.Abs(position.Value)
			longNotional, shortNotional := notional, 0.0
			if isSwapKey(id) && position.Quantity < 0 {
				longNotional, shortNotional = 0, notional
			}
			fee, slip := recordLegTrade(&outcome, id, longNotional, shortNotional, l.feeRate(id), l.SlippageRate, false)
			if isSwapKey(id) {
				l.Cash -= fee + slip
			} else {
				l.Cash += position.Value - slip - fee
			}
			outcome.Liquidated = append(outcome.Liquidated, id)
			delete(l.Positions, id)
		}
	}
	equity := l.Equity()
	if l.Bankrupt {
		step.Targets, step.Hold, step.NoBuy, step.NoSell = nil, nil, nil, nil
	}
	hold := make(map[string]struct{}, len(step.Hold))
	for _, id := range step.Hold {
		hold[id] = struct{}{}
	}
	// 可成交集合：当期有价的持仓与目标标的。
	tradable := make(map[string]float64)
	for id, price := range step.Prices {
		if price <= 0 {
			continue
		}
		if _, held := l.Positions[id]; held {
			tradable[id] = price
			continue
		}
		if weight := step.Targets[id]; weight != 0 {
			tradable[id] = price
		}
	}
	unfilled := make(map[string]struct{})
	for id, weight := range step.Targets {
		if _, ok := tradable[id]; ok {
			continue
		}
		if _, ok := hold[id]; ok {
			continue
		}
		position, held := l.Positions[id]
		if !held {
			if weight != 0 {
				unfilled[id] = struct{}{}
			}
			continue
		}
		if math.Abs(float64(weight*equity)-position.Value) > float64(convergenceTolerance*math.Max(equity, 1)) {
			unfilled[id] = struct{}{}
		}
	}
	for id, position := range l.Positions {
		if !position.Frozen {
			continue
		}
		if _, targeted := step.Targets[id]; !targeted && math.Abs(position.Value) > dust {
			unfilled[id] = struct{}{}
		}
	}
	value := func(id string) float64 {
		if position, ok := l.Positions[id]; ok {
			return position.Value
		}
		return 0
	}
	ids := make([]string, 0, len(tradable))
	for id := range tradable {
		ids = append(ids, id)
	}
	sortKeys(ids)
	// 差额落在调仓阈值内的按保持数量处理。按扣费前的权益判定一次，不放进下面的迭代：权益每次迭代都在变，
	// 阈值边上的标的会在“调”与“不调”之间来回跳，算不收敛。
	if l.RebalanceThreshold > 0 && equity > 0 {
		for _, id := range ids {
			target, current := float64(step.Targets[id]*equity), value(id)
			if target*current > 0 && math.Abs(target-current) <= float64(math.Abs(target)*l.RebalanceThreshold) {
				hold[id] = struct{}{}
			}
		}
	}
	// 目标金额：保持数量的键就是当前市值；现货数量不为负，负权重按空仓处理；
	// 触及涨停（NoBuy）禁止加仓/新买，触及跌停（NoSell）禁止减仓/卖出。
	want := func(id string, adjusted float64) float64 {
		if _, ok := hold[id]; ok {
			return value(id)
		}
		amount := float64(step.Targets[id] * adjusted)
		if amount < 0 && !isSwapKey(id) {
			amount = 0
		}
		current := value(id)
		if step.NoBuy[id] && amount > current+dust {
			return current
		}
		if step.NoSell[id] && amount < current-dust {
			return current
		}
		return amount
	}
	adjusted := equity
	for iteration := 0; iteration < maxIterations; iteration++ {
		spotCost, swapCost := 0.0, 0.0
		for _, id := range ids {
			if isSwapKey(id) {
				swapCost += math.Abs(want(id, adjusted) - value(id))
			} else {
				spotCost += math.Abs(want(id, adjusted) - value(id))
			}
		}
		feeCost := float64(l.SpotFeeRate*spotCost) + float64(l.SwapFeeRate*swapCost)
		slipCost := float64(l.SlippageRate * (spotCost + swapCost))
		next := equity - (feeCost + slipCost)
		converged := math.Abs(next-adjusted) <= float64(convergenceTolerance*math.Max(math.Abs(equity), 1))
		adjusted = next
		if converged {
			break
		}
	}
	// 扣掉费用与滑点后权益可能变负：这时按空仓处理，不能让负的权益乘上目标权重，反向开出一笔小仓
	// （下一根必然判为爆仓，中间这一期的方向却是错的）。
	adjusted = math.Max(adjusted, 0)
	var unfilledReasons map[string]string
	setUnfilledReason := func(id, reason string) {
		unfilled[id] = struct{}{}
		if unfilledReasons == nil {
			unfilledReasons = make(map[string]string)
		}
		unfilledReasons[id] = reason
	}
	desired := make(map[string]float64, len(ids))
	for _, id := range ids {
		desired[id] = want(id, adjusted)
		if _, ok := hold[id]; ok {
			continue
		}
		rawTarget := float64(step.Targets[id] * adjusted)
		if rawTarget < 0 && !isSwapKey(id) {
			rawTarget = 0
		}
		current := value(id)
		if step.NoBuy[id] && rawTarget > current+dust {
			setUnfilledReason(id, "limit_up")
		} else if step.NoSell[id] && rawTarget < current-dust {
			setUnfilledReason(id, "limit_down")
		}
	}
	for _, id := range ids {
		if isSwapKey(id) {
			continue
		}
		current := value(id)
		if desired[id] >= current-dust {
			continue
		}
		sell := current - desired[id]
		fee, slip := recordLegTrade(&outcome, id, sell, 0, l.SpotFeeRate, l.SlippageRate, !l.Bankrupt)
		l.Cash += sell - slip - fee
		l.adjust(id, -sell, tradable[id], step.AdjFactors[id], dust)
	}
	for _, id := range ids {
		if !isSwapKey(id) {
			continue
		}
		oldVal := value(id)
		if delta := desired[id] - oldVal; math.Abs(delta) > dust {
			longNotional, shortNotional := splitSwapTradeNotional(oldVal, delta)
			fee, slip := recordLegTrade(&outcome, id, longNotional, shortNotional, l.SwapFeeRate, l.SlippageRate, !l.Bankrupt)
			l.tradeSwap(id, delta, tradable[id], step.AdjFactors[id], dust, fee, slip)
		}
	}
	buys := make(map[string]float64)
	total := 0.0
	for _, id := range ids {
		if isSwapKey(id) {
			continue
		}
		if amount := desired[id] - value(id); amount > dust {
			buys[id] = amount
			total += amount
		}
	}
	if total > 0 {
		scale := 1.0
		need := float64(total * (1 + l.SpotFeeRate + l.SlippageRate))
		if need > l.Cash {
			scale = math.Max(l.Cash, 0) / need
			// 迭代误差造成的粉尘级缺口只做截断，不算目标未达成。
			if need-l.Cash > dust {
				reported := scale
				outcome.BuyScale = &reported
				for id := range buys {
					unfilled[id] = struct{}{}
				}
			}
		}
		for _, id := range ids {
			amount, ok := buys[id]
			if !ok {
				continue
			}
			buy := float64(amount * scale)
			if buy <= dust {
				continue
			}
			fee, slip := recordLegTrade(&outcome, id, buy, 0, l.SpotFeeRate, l.SlippageRate, !l.Bankrupt)
			l.Cash -= buy + slip + fee
			l.adjust(id, buy, tradable[id], step.AdjFactors[id], dust)
		}
		negCashTol := -float64(1e-9 * math.Max(equity, 1))
		if l.Cash < 0 && l.Cash > negCashTol {
			l.Cash = 0
		}
	}
	for id := range unfilled {
		outcome.Unfilled = append(outcome.Unfilled, id)
	}
	sortKeys(outcome.Unfilled)
	outcome.UnfilledReasons = unfilledReasons
	outcome.EquityAfter = l.Equity()
	outcome.SpotValue, outcome.SwapValue, outcome.SwapGrossValue, outcome.LongGrossValue, outcome.ShortGrossValue = l.values()
	if outcome.EquityBefore > 0 {
		// 单边换手：成交额（买卖之和）/ 2 / 成交前权益，与实时结果的 Σ|w_new − w_old| / 2 口径一致。
		outcome.Turnover = outcome.Traded / 2 / outcome.EquityBefore
	}
	return outcome
}

// adjust 按金额增减现货持仓（price 为成交价）；剩余价值不超过粉尘阈值时删除持仓。
func (l *Ledger) adjust(id string, amount, price, adjFactor, dust float64) {
	position, ok := l.Positions[id]
	if !ok {
		position = &Position{LastPrice: price}
		l.Positions[id] = position
	}
	position.LastPrice = price
	if adjFactor > 0 && !math.IsNaN(adjFactor) && !math.IsInf(adjFactor, 0) {
		position.LastAdjFactor = adjFactor
	}
	position.Quantity += amount / price
	position.Value = position.Quantity * price
	if position.Value <= dust {
		delete(l.Positions, id)
	}
}

// tradeSwap 按名义金额变化 delta（正为加多或减空，负为加空或减多）调整永续持仓并扣除已核算的手续费与滑点：数量按已结算的当期价算。
func (l *Ledger) tradeSwap(id string, delta, price, adjFactor, dust, fee, slip float64) {
	position, ok := l.Positions[id]
	if !ok {
		position = &Position{LastPrice: price}
		l.Positions[id] = position
	}
	l.Cash -= fee + slip
	position.LastPrice = price
	if adjFactor > 0 && !math.IsNaN(adjFactor) && !math.IsInf(adjFactor, 0) {
		position.LastAdjFactor = adjFactor
	}
	position.Quantity += delta / price
	position.Value = position.Quantity * price
	if math.Abs(position.Value) <= dust {
		delete(l.Positions, id)
	}
}

func (l *Ledger) sortedIDs() []string {
	ids := make([]string, 0, len(l.Positions))
	for id := range l.Positions {
		ids = append(ids, id)
	}
	sortKeys(ids)
	return ids
}

// sortKeys 先按标的、再按市场排序（现货类在前，永续其次）；没有市场后缀的键视为现货类。
func sortKeys(keys []string) {
	sort.Slice(keys, func(i, j int) bool {
		idA, _ := engine.SplitTargetKey(keys[i])
		idB, _ := engine.SplitTargetKey(keys[j])
		if idA != idB {
			return idA < idB
		}
		return !isSwapKey(keys[i]) && isSwapKey(keys[j])
	})
}
