// Package position 实现持仓簿（Position Book）：按收盘价模拟现货与永续的成交、手续费与逐期结算，研究回放与策略池的成员净值共用。
package position

import (
	"encoding/json"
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

// Holding 是一个标的在一个市场的理论持仓明细。
type Holding struct {
	// Quantity 现货不为负；永续带符号，空头为负。
	Quantity  float64 `json:"quantity"`
	LastPrice float64 `json:"last_price"`
	// Value 是 Quantity × LastPrice：现货是市值，永续是名义价值（空头为负）。
	Value float64 `json:"value"`
	// LastAdjFactor 是上次估值或建仓时记录的后复权因子；未提供复权因子时为 0（省略）。
	LastAdjFactor float64 `json:"last_adj_factor,omitempty"`
	// LockedQty 是 T+1 股票市场当日买入、次交易日方可卖出的锁定整股数量；非 T+1 或已跨日解锁时为 0（省略）。
	LockedQty float64 `json:"locked_qty,omitempty"`
	// LockedDay 是 LockedQty 所属的市场当地交易日键（YYYY-MM-DD）；解锁后为空（省略）。
	LockedDay   string `json:"locked_day,omitempty"`
	Frozen      bool   `json:"frozen,omitempty"`
	MissingBars int    `json:"missing_bars,omitempty"`
}

// Book 是持仓簿：现金与持仓数量，不读 Trade。持仓键是 engine.TargetKey（标的 + 市场），同一个币的现货与永续是两个持仓，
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
// 内部使用槽位定长数组 + 严格对齐 sortKeys 的活跃槽位表执行零分配核算；常规模式下自动与 Positions / FundingBasis 保持指针同步，
// 启用 SetLazyMaps(true) 时可跳过每期 map 同步并在 SyncPositions / MarshalJSON 时按需物化。
//
// 每根依次调用 Mark（估值与结算）和 Rebalance（清算与调仓）；Step / StepSlots 是两者的合写。
type Book struct {
	Cash      float64             `json:"cash"`
	Positions map[string]*Holding `json:"positions"`
	// SpotFeeRate 是现货类（现货、股票）的单边手续费率，SwapFeeRate 是永续的。
	SpotFeeRate    float64 `json:"spot_fee_rate"`
	SwapFeeRate    float64 `json:"swap_fee_rate"`
	LiquidateAfter int     `json:"liquidate_after"`
	// SlippageRate 是滑点比例（基点 / 10000），现货、永续相同；策略池的成员持仓簿不计滑点。
	SlippageRate float64 `json:"slippage_rate,omitempty"`
	// RebalanceThreshold 是调仓阈值：|目标金额 − 当前金额| 不超过 |目标金额| × 它时不调，与 Trade 默认的 TARGET_RATIO 相同；
	// 0 表示每根都精确调仓。开仓、清仓与反向不受限制；策略池的成员持仓簿不用。
	RebalanceThreshold float64 `json:"rebalance_threshold,omitempty"`
	// Bankrupt 在持仓期间权益降到不超过 0 时置位（模拟爆仓）：之后各期忽略目标，可成交的持仓全部平掉、不再开仓，空仓直到结束。
	// 没有这条规则时负权益会让“目标权重 × 权益”变成反向持仓，账户靠反向持仓“复活”。
	Bankrupt bool `json:"bankrupt,omitempty"`
	// FundingBasis 是上一根估值后、调仓前各永续持仓的带符号名义价值（按上一根收盘价），本根据此结算资金费；只在计资金费时记录。
	FundingBasis map[string]float64 `json:"funding_basis,omitempty"`
	// CostModel 可选自定义交易成本与下单规则模型；为 nil 时按 SpotFeeRate / SwapFeeRate / SlippageRate 走默认现货/永续模型。
	CostModel CostModel `json:"-"`
	// marked 为真表示本根已经估值、还没有调仓：同一根不能重复估值。
	marked bool
	slots  *slotBook
}

// bookJSON 保持与历史序列化结构逐字节一致的字段顺序、名称与 omitempty 标记。
type bookJSON struct {
	Cash               float64             `json:"cash"`
	Positions          map[string]*Holding `json:"positions"`
	SpotFeeRate        float64             `json:"spot_fee_rate"`
	SwapFeeRate        float64             `json:"swap_fee_rate"`
	LiquidateAfter     int                 `json:"liquidate_after"`
	SlippageRate       float64             `json:"slippage_rate,omitempty"`
	RebalanceThreshold float64             `json:"rebalance_threshold,omitempty"`
	Bankrupt           bool                `json:"bankrupt,omitempty"`
	FundingBasis       map[string]float64  `json:"funding_basis,omitempty"`
}

// MarshalJSON 输出与历史格式逐字节兼容的 JSON；即使处于高速跳过 map 同步模式，也能无副作用地从槽位数组完整物化全部持仓与资金费快照。
func (b Book) MarshalJSON() ([]byte, error) {
	positions := b.Positions
	fundingBasis := b.FundingBasis
	if d := b.slots; d != nil {
		if d.positionsStale {
			d.ensureActiveSorted()
			positions = make(map[string]*Holding, d.activeCount)
			for _, s := range d.activeSlots {
				pos := d.slots[s]
				positions[d.table.keys[s]] = &pos
			}
		}
		if d.fundingStale {
			if len(d.fundingSlots) == 0 {
				fundingBasis = nil
			} else {
				fundingBasis = make(map[string]float64, len(d.fundingSlots))
				for _, s := range d.fundingSlots {
					fundingBasis[d.table.keys[s]] = d.fundingValues[s]
				}
			}
		}
	}
	return json.Marshal(bookJSON{
		Cash:               b.Cash,
		Positions:          positions,
		SpotFeeRate:        b.SpotFeeRate,
		SwapFeeRate:        b.SwapFeeRate,
		LiquidateAfter:     b.LiquidateAfter,
		SlippageRate:       b.SlippageRate,
		RebalanceThreshold: b.RebalanceThreshold,
		Bankrupt:           b.Bankrupt,
		FundingBasis:       fundingBasis,
	})
}

// UnmarshalJSON 反序列化持仓簿并重建内部槽位状态（处理状态里存在、当前帧尚未出现的历史标的）。
func (b *Book) UnmarshalJSON(data []byte) error {
	var raw bookJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	costModel := b.CostModel
	var table *SlotTable
	if b.slots != nil {
		table = b.slots.table
	}
	*b = Book{
		Cash:               raw.Cash,
		Positions:          raw.Positions,
		SpotFeeRate:        raw.SpotFeeRate,
		SwapFeeRate:        raw.SwapFeeRate,
		LiquidateAfter:     raw.LiquidateAfter,
		SlippageRate:       raw.SlippageRate,
		RebalanceThreshold: raw.RebalanceThreshold,
		Bankrupt:           raw.Bankrupt,
		FundingBasis:       raw.FundingBasis,
		CostModel:          costModel,
		slots:              newSlotBook(table),
	}
	b.syncFromPublicMapsIfNeeded()
	return nil
}

// NewBook 用初始现金构造持仓簿；spotFeeBps 与 swapFeeBps 是现货类与永续的单边手续费（基点）。
func NewBook(initialCash, spotFeeBps, swapFeeBps float64, liquidateAfter int) *Book {
	return NewBookWithSlots(initialCash, spotFeeBps, swapFeeBps, liquidateAfter, nil)
}

// NewBookWithSlots 使用指定槽位表构造持仓簿（table 为 nil 时创建独立槽位表）。
func NewBookWithSlots(initialCash, spotFeeBps, swapFeeBps float64, liquidateAfter int, table *SlotTable) *Book {
	return &Book{
		Cash:           initialCash,
		Positions:      map[string]*Holding{},
		SpotFeeRate:    spotFeeBps / 10000,
		SwapFeeRate:    swapFeeBps / 10000,
		LiquidateAfter: liquidateAfter,
		slots:          newSlotBook(table),
	}
}

// SlotTable 返回持仓簿内部使用的槽位表（供调用方登记/复用槽位下标）。
func (b *Book) SlotTable() *SlotTable {
	return b.ensureSlots().table
}

// BarAmountOfKey 查询当期（最近一次 StepSlots 所在 epoch）指定持仓键登记的计价币成交额。
// 返回 (_, false) 表示该标的当期缺失有效成交额（与显式 0 成交额严格区分）。
func (b *Book) BarAmountOfKey(key string) (float64, bool) {
	d := b.slots
	if d == nil {
		return 0, false
	}
	s, ok := d.table.Lookup(key)
	if !ok || int(s) >= len(d.barAmountEpoch) || d.barAmountEpoch[s] != d.epoch {
		return 0, false
	}
	return d.slotBarAmount[s], true
}

// ExecPricesOfKey 查询当期（最近一次 StepSlots 所在 epoch）指定持仓键的开仓与平仓记录成交价，
// 供 ExtractInstrumentEvents 在零全市场价格 map 分配下还原仓位变动事件价格。
func (b *Book) ExecPricesOfKey(key string, closeAtBarClose bool) (fillPrice, closeFillPrice float64) {
	d := b.slots
	if d == nil {
		return 0, 0
	}
	s, ok := d.table.Lookup(key)
	if !ok {
		return 0, 0
	}
	if p, hasP := d.priceOf(s); hasP {
		fillPrice = p
		closeFillPrice = p
	}
	if closeAtBarClose {
		if cp, hasCP := d.closePriceOf(s); hasCP {
			closeFillPrice = cp
		}
	}
	return fillPrice, closeFillPrice
}

// SetLazyMaps 开关高速免 map 同步模式：
//   - enabled=true 时先将现有 Positions / FundingBasis 同步入槽位，随后热路径跳过 map 维护，实现零 map 分配；
//   - enabled=false 时立即调用 SyncPositions 物化 Positions / FundingBasis 供外部直接读写。
func (b *Book) SetLazyMaps(enabled bool) {
	d := b.ensureSlots()
	if enabled {
		if !d.skipMapSync {
			b.syncFromPublicMapsIfNeeded()
			d.skipMapSync = true
		}
		return
	}
	d.skipMapSync = false
	b.SyncPositions()
}

// SyncPositions 将连续槽位中的当前持仓与资金费快照物化回 Positions 与 FundingBasis map。
func (b *Book) SyncPositions() {
	d := b.ensureSlots()
	if !d.positionsStale && !d.fundingStale {
		return
	}
	d.ensureActiveSorted()
	if d.positionsStale {
		pos := make(map[string]*Holding, d.activeCount)
		for _, s := range d.activeSlots {
			pos[d.table.keys[s]] = &d.slots[s]
		}
		b.Positions = pos
		d.positionsStale = false
	}
	if d.fundingStale {
		if len(d.fundingSlots) == 0 {
			b.FundingBasis = nil
		} else {
			fb := make(map[string]float64, len(d.fundingSlots))
			for _, s := range d.fundingSlots {
				fb[d.table.keys[s]] = d.fundingValues[s]
			}
			b.FundingBasis = fb
		}
		d.fundingStale = false
	}
}

// FrozenCount 返回当前处于冻结状态的持仓数量（直接扫描连续活跃槽位，零分配）。
func (b *Book) FrozenCount() int {
	b.syncFromPublicMapsIfNeeded()
	d := b.slots
	d.ensureActiveSorted()
	count := 0
	for _, s := range d.activeSlots {
		if d.slots[s].Frozen {
			count++
		}
	}
	return count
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
	Amounts     map[string]float64
	NoBuy       map[string]bool
	NoSell      map[string]bool
	Targets     map[string]float64
	Hold        []string
	Suspended   map[string]bool
	OK          bool
	Funding     map[string]float64
	// TradingDay 是本执行根所属的市场当地交易日键（YYYY-MM-DD，供 A 股 T+1 跨日解锁与当日买入锁仓使用）。
	TradingDay string
	// PairGroups 是当期建仓、调仓及目标消失正在平仓的配对双腿持仓键组（供参与率/流动性限流两腿同步缩放）。
	PairGroups [][2]string
}

// Outcome 是一期持仓簿变化。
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
	// UnfilledReasons 记录因涨跌停、T+1、流动性缺失、参与率封顶或整手现金不足未达成的标的键 → 原因码
	// （"limit_up" | "limit_down" | "t_plus_1" | "no_liquidity" | "participation_cap" | "pair_liquidity_sync" | "lot_or_cash"）；没有时省略。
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
	// RawTradedByKey 记录开启参与率上限或流动性守卫前按市场规则折算的原始目标调仓金额，供 CapacityP10 防截断虚高核算。
	RawTradedByKey map[string]float64 `json:"-"`
	// Err 记录股票规则校验（如港股缺 lot_size、卖空或非法市场键）在步进中的 fail-closed 错误。
	Err error `json:"-"`
}

func isSwapKey(key string) bool {
	_, market := engine.SplitTargetKey(key)
	return market == dsl.MarketSwap
}

// Equity 返回当前估值下的总权益（含冻结持仓）：现金加现货市值，永续的盈亏已经结算进现金。
func (b *Book) Equity() float64 {
	b.syncFromPublicMapsIfNeeded()
	return b.equitySlots()
}

// Holdings 返回非零持仓的数量。
func (b *Book) Holdings() int {
	b.syncFromPublicMapsIfNeeded()
	return b.slots.activeCount
}

// HasHoldingSlot 报告指定槽位当前是否持有非零活跃仓位（支持 SetLazyMaps 高速模式，零分配）。
func (b *Book) HasHoldingSlot(slot uint32) bool {
	b.syncFromPublicMapsIfNeeded()
	return b.slots.isActive(slot)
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
func (b *Book) Step(step Step) Outcome {
	b.syncFromPublicMapsIfNeeded()
	b.loadFullMapInputs(step)
	if step.ClosePrices != nil {
		return b.stepNextOpenSlots(step.OK, step.Funding != nil, true)
	}
	outcome := b.markSlots(step.Funding != nil)
	return b.rebalanceSlots(outcome, step.OK, true)
}

// StepChecked 与 Step 等价，但显式返回股票规则校验等 fail-closed 错误。
func (b *Book) StepChecked(step Step) (Outcome, error) {
	out := b.Step(step)
	return out, out.Err
}

// StepSlots 使用预登记的槽位下标直接推进一期（零 map 分配，与 Step 逐位等价）。
func (b *Book) StepSlots(step SlotStep) Outcome {
	b.syncFromPublicMapsIfNeeded()
	b.loadSlotInputs(step, true)
	if step.HasClose {
		return b.stepNextOpenSlots(step.OK, step.HasFunding, step.TrackCapacity)
	}
	outcome := b.markSlots(step.HasFunding)
	return b.rebalanceSlots(outcome, step.OK, step.TrackCapacity)
}

// StepSlotsChecked 与 StepSlots 等价，但显式返回股票规则校验等 fail-closed 错误。
func (b *Book) StepSlotsChecked(step SlotStep) (Outcome, error) {
	out := b.StepSlots(step)
	return out, out.Err
}

// Mark 是一期的估值：永续按价差结算进现金，无价持仓冻结并累计缺价期数，按上一根的快照结算资金费，判定爆仓。
// 同一根重复调用报错；之后必须调用 Rebalance（skipped 期也要调用，只做收尾）。
func (b *Book) Mark(prices, funding map[string]float64) (Outcome, error) {
	return b.MarkWithSuspended(prices, funding, nil)
}

// MarkWithSuspended 与 Mark 相同，但对 suspended 中的停牌键仅冻结不递增 MissingBars。
func (b *Book) MarkWithSuspended(prices, funding map[string]float64, suspended map[string]bool) (Outcome, error) {
	if b.marked {
		return Outcome{}, errors.New("持仓簿本根已经估值，同一根不能重复调用 Mark")
	}
	b.syncFromPublicMapsIfNeeded()
	b.loadMarkMapInputs(prices, funding, nil, suspended)
	outcome := b.markSlots(funding != nil)
	if outcome.Err != nil {
		return outcome, outcome.Err
	}
	b.marked = true
	return outcome, nil
}

// MarkSlots 是两阶段 Mark 的槽位级版本，与 MarkWithSuspended 逐位等价。
func (b *Book) MarkSlots(step SlotStep) (Outcome, error) {
	if b.marked {
		return Outcome{}, errors.New("持仓簿本根已经估值，同一根不能重复调用 Mark")
	}
	b.syncFromPublicMapsIfNeeded()
	b.loadSlotInputs(step, false)
	outcome := b.markSlots(step.HasFunding)
	if outcome.Err != nil {
		return outcome, outcome.Err
	}
	b.marked = true
	return outcome, nil
}

// Rebalance 是一期的调仓，outcome 是本根 Mark 的结果。ok 期依次：清算缺价达到阈值的冻结持仓 → 按总权益迭代扣费后的目标金额 →
// 先卖现货、再调永续、最后买现货（现货买入受现金约束，按比例缩减；永续不占用现金，不缩减）；skipped 期只做收尾。
func (b *Book) Rebalance(outcome Outcome, step Step) (Outcome, error) {
	if !b.marked {
		return Outcome{}, errors.New("持仓簿本根还没有估值，调仓前必须先调用 Mark")
	}
	b.marked = false
	b.syncFromPublicMapsIfNeeded()
	b.loadRebalanceMapInputs(step)
	out := b.rebalanceSlots(outcome, step.OK, true)
	return out, out.Err
}

// RebalanceSlots 是两阶段 Rebalance 的槽位级版本，与 Rebalance 逐位等价。
func (b *Book) RebalanceSlots(outcome Outcome, step SlotStep) (Outcome, error) {
	if !b.marked {
		return Outcome{}, errors.New("持仓簿本根还没有估值，调仓前必须先调用 Mark")
	}
	b.marked = false
	b.syncFromPublicMapsIfNeeded()
	b.loadSlotInputs(step, true)
	out := b.rebalanceSlots(outcome, step.OK, step.TrackCapacity)
	return out, out.Err
}

// applyPositionAdjFactor 在除权除息日按后复权因子比值 r = adj_t / adj_{t-1} 同步调整持仓数量与参考价（红利再投资口径），
// 保持调整前后持仓市值 Q × P 不变，从而在后续按不复权价估值时得到连续的真实含权收益。
func applyPositionAdjFactor(holding *Holding, adj float64) {
	if adj <= 0 || math.IsNaN(adj) || math.IsInf(adj, 0) {
		return
	}
	if holding.LastAdjFactor > 0 && adj != holding.LastAdjFactor {
		ratio := adj / holding.LastAdjFactor
		if ratio > 0 && !math.IsNaN(ratio) && !math.IsInf(ratio, 0) {
			holding.Quantity *= ratio
			holding.LastPrice /= ratio
			holding.Value = holding.Quantity * holding.LastPrice
		}
	}
	holding.LastAdjFactor = adj
}

// FundingKeys 返回下一根结算资金费要读费率的永续键（上一根估值后的快照，含之后平掉的仓位）。
func (b *Book) FundingKeys() []string {
	b.syncFromPublicMapsIfNeeded()
	d := b.slots
	if len(d.fundingSlots) == 0 {
		return []string{}
	}
	if d.table.rankDirty && len(d.fundingSlots) > 1 {
		d.table.SortSlots(d.fundingSlots)
	}
	keys := make([]string, len(d.fundingSlots))
	for i, s := range d.fundingSlots {
		keys[i] = d.table.keys[s]
	}
	return keys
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
