// Package sim 提供策略与策略池的纯内存仿真循环、持仓簿结算、涨跌停追踪、绩效累计与样本切分。
// 本包不依赖 Storage/Factor/tRPC/SQLite 或任何业务模块，由 MooX 线上回放编排层与 MooLab 离线研究平台共用。
package sim

import (
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

// 成交价模式。
const (
	FillClose    = "close"
	FillNextOpen = "next_open"
)

// 单标的仓位状态变化事件动作。
const (
	EventOpenLong           = "open_long"
	EventOpenShort          = "open_short"
	EventCloseLong          = "close_long"
	EventCloseShort         = "close_short"
	EventReverseLongToShort = "reverse_long_to_short"
	EventReverseShortToLong = "reverse_short_to_long"
	EventLiquidated         = "liquidated"
)

// 默认仿真参数。
const (
	DefaultChunkBars     = 50
	DefaultLiquidateBars = 3
)

// 按 key 替换的局限说明键：同一件事只保留最新的一条。
const (
	NoteBankrupt    = "bankrupt"
	NoteTruncated   = "truncated"
	NoteIndexSwitch = "index_switch"
)

// InstrumentEvent 记录单标的在单根 bar 上的仓位状态变化（开仓、平仓、反手、缺价清算）。
type InstrumentEvent struct {
	Market       string    `json:"market"`
	InstrumentID string    `json:"instrument_id"`
	BarEndTime   time.Time `json:"bar_end_time"`
	Action       string    `json:"action"`
	PrevQuantity float64   `json:"prev_quantity"`
	Quantity     float64   `json:"quantity"`
	Price        float64   `json:"price"`
	Value        float64   `json:"value"`
}

// BarRecord 是仿真结算完一根 bar 后的纯内存记录（当 Options.RecordBars 或 Options.OnBar 启用时构造）。
type BarRecord struct {
	Bar       period.PeriodBoundaries
	Decision  engine.Decision
	Outcome   position.Outcome
	Cash      float64
	BarReturn float64
	Holdings  int
	Frozen    int
	Params    engine.ParamSet
	Positions map[string]position.Holding
	Events    []InstrumentEvent
}

// EarlyStopInfo 是传给 EarlyStop 回调的当期状态摘要（仅用于参数搜索阶段的早停，不得在最终验收或终审验证中启用）。
type EarlyStopInfo struct {
	BarIndex    int
	TotalBars   int
	BarEnd      time.Time
	Equity      float64
	MaxDrawdown float64
	Bankrupt    bool
}

// EarlyStopFunc 在每根 bar 结算后调用，返回 true 表示提前终止本次仿真。
type EarlyStopFunc func(EarlyStopInfo) bool

// Options 控制一次仿真的持仓簿参数、成交模式与观测开关。
type Options struct {
	InitialEquity      float64
	SpotFeeBps         float64
	SwapFeeBps         float64
	SlippageBps        float64
	RebalanceThreshold float64
	FillMode           string
	FundingColumn      string
	// MissingPriceLiquidateBars 缺失价格连续达到该根数后在 ok 期按最后价清算；
	// 负值或未显式设置（且 LiquidateSet=false）取 DefaultLiquidateBars；
	// 0 且 LiquidateSet=true 表示永不清算（如股票策略池成员持仓簿）。
	MissingPriceLiquidateBars int
	LiquidateSet              bool
	HasAdjFactor              bool
	HasLimitPct               bool
	HasAmount                 bool
	// CostModel 可选自定义交易成本与下单规则模型（如三地股票 StockMarketCostModel 或带冲击 DefaultCostModel）；
	// 为 nil 时沿用 SpotFeeBps / SwapFeeBps / SlippageBps 默认固定比例模型。
	CostModel position.CostModel
	// NeedsBarAmount 显式指示结算层向持仓簿加载传递当根成交额 Amounts（供平方根冲击与最大参与率模型使用）；
	// HasAmount 为 true 或 CostModel 启用冲击/参与率时自动生效。
	NeedsBarAmount bool
	// TrackCapacity 显式指示持仓簿按期记录单标的成交额并汇总低分位资金容量 CapacityP10；
	// 解耦大规模参数搜索中的冲击成本计算（NeedsBarAmount=true, TrackCapacity=false 零每期容量 map 分配）与最终评估的容量统计。
	TrackCapacity bool
	CompactBars   bool
	IsCompute     bool
	ChunkBars     int
	// RecordBars 为 true 时在 Result.Bars 中保留逐期 BarRecord、持仓快照与仓位变化事件；
	// 为 false 时跳过结果切片分配，降低批量参数优化开销。
	RecordBars bool
	// RecordEvents 为 true 时即使 RecordBars 为 false 也提取仓位变动事件（供流式 OnBar 消费）。
	RecordEvents bool
	// Explain 为 true 时产出逐标的展示用解释明细（Decision.Items）；为 false 时跳过 Items 构造与排序，
	// 同时完整保留全部状态字段、Summary、Notes 与 Limits。
	Explain bool
	// EarlyStop 非空时在每期结算后判断是否提前终止仿真（不得与 RunRequest.OnSegmentFlush 同时启用）。
	EarlyStop EarlyStopFunc
	// OnBar 非空时每期结算后回调一次（返回非空错误时立即终止仿真）；
	// 未设置 OnSegmentFlush 时，绩效累计器总是在 OnBar 之前完成本根累计，保证 Result.Metrics 与 EarlyStop 回撤准确。
	OnBar func(BarRecord, PendingMetric) error
}

func (o Options) initialEquity() float64 {
	if o.InitialEquity > 0 {
		return o.InitialEquity
	}
	return 1
}

func (o Options) fillMode() string {
	if o.FillMode == "" {
		return FillClose
	}
	return o.FillMode
}

func (o Options) impactParams() position.ImpactConfig {
	if o.CostModel == nil {
		return position.ImpactConfig{}
	}
	if ic, ok := o.CostModel.(position.ImpactCostModel); ok {
		return ic.ImpactParams()
	}
	return position.ImpactConfig{}
}

func (o Options) stockMarket() string {
	if o.CostModel == nil {
		return ""
	}
	if sm, ok := o.CostModel.(position.StockCostModel); ok {
		return sm.StockMarket()
	}
	return ""
}

func (o Options) effectiveSlippageBps() float64 {
	switch cm := o.CostModel.(type) {
	case *position.StockMarketCostModel:
		return cm.SlippageBps()
	case position.DefaultCostModel:
		return float64(cm.SlippageRate * 10000)
	case *position.DefaultCostModel:
		return float64(cm.SlippageRate * 10000)
	default:
		return o.SlippageBps
	}
}

func (o Options) needsBarAmount() bool {
	if o.NeedsBarAmount || o.HasAmount {
		return true
	}
	return o.impactParams().Enabled()
}

func (o Options) needsAmountsMap() bool {
	return o.needsBarAmount() || o.TrackCapacity
}

func (o Options) trackCapacity(recordEvents, recordPositions bool) bool {
	return o.TrackCapacity || o.HasAmount || recordEvents || recordPositions
}

func (o Options) chunkBars() int {
	if o.ChunkBars > 0 {
		return o.ChunkBars
	}
	return DefaultChunkBars
}

func (o Options) liquidateAfter() int {
	if o.LiquidateSet {
		if o.MissingPriceLiquidateBars < 0 {
			return 0
		}
		return o.MissingPriceLiquidateBars
	}
	if o.MissingPriceLiquidateBars > 0 {
		return o.MissingPriceLiquidateBars
	}
	return DefaultLiquidateBars
}

// LiquidateAfterFor 返回单策略仿真的清算根数：base <= 0 表示永不清算，直接返回 0；
// 否则配对规则缺数时两条腿一起保持，持仓簿不能更早把缺价的那条腿清掉，否则恢复后按新价重开，中间的对冲盈亏会丢失。
func LiquidateAfterFor(base int, strategy dsl.Strategy) int {
	if base <= 0 {
		return 0
	}
	bars := base
	if strategy.HasPairs() {
		for _, rule := range strategy.Rules {
			bars = max(bars, rule.OnMissing.KeepBars+1)
		}
	}
	return bars
}

// Result 是一次纯内存仿真的输出。
type Result struct {
	Metrics      Metrics
	Bars         []BarRecord
	FinalState   engine.State
	FinalBook    *position.Book
	StoppedEarly bool
}
