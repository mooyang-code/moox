// Package golden 提供 packages/strategycore 的确定性对照样例与逐字节回归验证，
// 覆盖核心规则/账本/策略池能力以及全部 7 类边界场景，用于后续引擎与账本重构的等价性核对。
package golden

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/ledger"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/sim"
)

// TargetSnapshot 是单期单条目标权重的确定性快照。
type TargetSnapshot struct {
	InstrumentID string `json:"instrument_id"`
	Market       string `json:"market"`
	Weight       string `json:"weight"`
	Hold         bool   `json:"hold,omitempty"`
	PairID       string `json:"pair_id,omitempty"`
}

// PositionSnapshot 是终态模拟账本单标的持仓的精确快照。
type PositionSnapshot struct {
	Key           string  `json:"key"`
	Quantity      float64 `json:"quantity"`
	LastPrice     float64 `json:"last_price"`
	Value         float64 `json:"value"`
	Frozen        bool    `json:"frozen,omitempty"`
	MissingBars   int     `json:"missing_bars,omitempty"`
	LastAdjFactor float64 `json:"last_adj_factor,omitempty"`
}

// OutcomeSnapshot 是单期账本结算的精确未取整快照（用于逐位比对）。
type OutcomeSnapshot struct {
	EquityBefore    float64            `json:"equity_before"`
	EquityAfter     float64            `json:"equity_after"`
	Traded          float64            `json:"traded"`
	Fee             float64            `json:"fee"`
	Slippage        float64            `json:"slippage,omitempty"`
	Funding         float64            `json:"funding,omitempty"`
	Turnover        float64            `json:"turnover"`
	BuyScale        *float64           `json:"buy_scale,omitempty"`
	SpotValue       float64            `json:"spot_value"`
	SwapValue       float64            `json:"swap_value"`
	SwapGrossValue  float64            `json:"swap_gross_value"`
	LongGrossValue  float64            `json:"long_gross_value,omitempty"`
	ShortGrossValue float64            `json:"short_gross_value,omitempty"`
	LongPricePnL    float64            `json:"long_price_pnl,omitempty"`
	ShortPricePnL   float64            `json:"short_price_pnl,omitempty"`
	LongFee         float64            `json:"long_fee,omitempty"`
	ShortFee        float64            `json:"short_fee,omitempty"`
	LongSlippage    float64            `json:"long_slippage,omitempty"`
	ShortSlippage   float64            `json:"short_slippage,omitempty"`
	LongFunding     float64            `json:"long_funding,omitempty"`
	ShortFunding    float64            `json:"short_funding,omitempty"`
	Bankrupt        bool               `json:"bankrupt,omitempty"`
	Unfilled        []string           `json:"unfilled,omitempty"`
	UnfilledReasons map[string]string  `json:"unfilled_reasons,omitempty"`
	Liquidated      []string           `json:"liquidated,omitempty"`
	CloseFlattened  []string           `json:"close_flattened,omitempty"`
	TradedByKey     map[string]float64 `json:"traded_by_key,omitempty"`
}

// BarSnapshot 是单根 bar 的完整确定性输出快照。
type BarSnapshot struct {
	BarEnd      string                `json:"bar_end"`
	Status      string                `json:"status"`
	SkipReason  string                `json:"skip_reason,omitempty"`
	Targets     []TargetSnapshot      `json:"targets"`
	StateSHA256 string                `json:"state_sha256"`
	ItemsSHA256 string                `json:"items_sha256"`
	Summary     engine.Summary        `json:"summary"`
	Params      engine.ParamSet       `json:"params,omitempty"`
	BarReturn   float64               `json:"bar_return"`
	Cash        float64               `json:"cash"`
	Holdings    int                   `json:"holdings"`
	Frozen      int                   `json:"frozen,omitempty"`
	Positions   []PositionSnapshot    `json:"positions,omitempty"`
	Outcome     OutcomeSnapshot       `json:"outcome"`
	Events      []sim.InstrumentEvent `json:"events,omitempty"`
}

// ScenarioSnapshot 是一整个对照样例的完整输出与校验对象。
type ScenarioSnapshot struct {
	Name           string             `json:"name"`
	FinalStateJSON json.RawMessage    `json:"final_state_json"`
	FinalCash      float64            `json:"final_cash"`
	FinalPositions []PositionSnapshot `json:"final_positions,omitempty"`
	Metrics        sim.Metrics        `json:"metrics"`
	Bars           []BarSnapshot      `json:"bars"`
}

// Scenario 定义一个可独立执行的确定性对照样例及其结构性断言。
type Scenario struct {
	Name   string
	Run    func(ctx context.Context) (ScenarioSnapshot, error)
	Verify func(snap ScenarioSnapshot) error
}

// captureModeKey 供测试切换对照样例执行模式（Explain=false 或 Legacy 参照引擎），不影响外部签名。
type captureModeKey struct{}

type captureMode struct {
	disableExplain bool
	useLegacy      bool
}

func legacyEvaluateBar(ctx context.Context, program *dsl.Program, resolved frame.Resolved, markets []sim.Market, members frame.Membership, segments map[string]sim.MarketSegment, bar period.PeriodBoundaries, state engine.State) (engine.Decision, engine.Frame, error) {
	// 通过 sim.EvaluateBar 构造出完全一致的 engine.Frame，再交由 engine.EvaluateLegacy 独立求值对照。
	dec, assembled, err := sim.EvaluateBar(ctx, program, resolved, markets, members, segments, bar, state)
	if err != nil || dec.Status == engine.StatusSkipped && len(assembled.Markets) == 0 {
		return dec, assembled, err
	}
	leg, err := engine.EvaluateLegacy(program, assembled, state)
	return leg, assembled, err
}

// captureRun 执行单策略 sim.Run 并抓取每期精确状态、目标权重、账本逐期权益/现金/费用/滑点/资金费/爆仓标记与最终 Metrics。
func captureRun(ctx context.Context, name string, req sim.RunRequest) (ScenarioSnapshot, error) {
	mode, _ := ctx.Value(captureModeKey{}).(captureMode)
	req.Options.RecordBars = true
	req.Options.RecordEvents = true
	req.Options.Explain = !mode.disableExplain
	if mode.useLegacy {
		req.EvaluateBarFn = legacyEvaluateBar
	}
	res, err := sim.Run(ctx, req)
	if err != nil {
		return ScenarioSnapshot{}, fmt.Errorf("场景 %s 执行失败：%w", name, err)
	}
	return buildScenarioSnapshot(name, res)
}

// capturePoolRun 执行策略池 sim.RunPool 并抓取完整逐期快照与逐字节 pool.State JSON。
func capturePoolRun(ctx context.Context, name string, req sim.PoolRunRequest) (ScenarioSnapshot, error) {
	mode, _ := ctx.Value(captureModeKey{}).(captureMode)
	req.Options.RecordBars = true
	req.Options.RecordEvents = true
	req.Options.Explain = !mode.disableExplain
	if mode.useLegacy {
		req.EvaluateBarFn = legacyEvaluateBar
	}
	res, err := sim.RunPool(ctx, req)
	if err != nil {
		return ScenarioSnapshot{}, fmt.Errorf("策略池场景 %s 执行失败：%w", name, err)
	}
	return buildScenarioSnapshot(name, res)
}

func buildScenarioSnapshot(name string, res sim.Result) (ScenarioSnapshot, error) {
	captured, err := buildBarSnapshots(res.Bars)
	if err != nil {
		return ScenarioSnapshot{}, fmt.Errorf("场景 %s 构造逐期快照失败：%w", name, err)
	}
	finalStateRaw, err := json.Marshal(res.FinalState)
	if err != nil {
		return ScenarioSnapshot{}, err
	}
	var finalCash float64
	var finalPositions []PositionSnapshot
	if res.FinalLedger != nil {
		finalCash = normalizeZero(res.FinalLedger.Cash)
		finalPositions = snapshotPositions(res.FinalLedger)
	}
	return ScenarioSnapshot{
		Name:           name,
		FinalStateJSON: finalStateRaw,
		FinalCash:      finalCash,
		FinalPositions: finalPositions,
		Metrics:        res.Metrics,
		Bars:           captured,
	}, nil
}

func buildBarSnapshots(bars []sim.BarRecord) ([]BarSnapshot, error) {
	out := make([]BarSnapshot, 0, len(bars))
	for _, b := range bars {
		stateRaw, err := json.Marshal(b.Decision.State)
		if err != nil {
			return nil, err
		}
		itemsRaw, err := json.Marshal(b.Decision.Items)
		if err != nil {
			return nil, err
		}
		targets := make([]TargetSnapshot, 0, len(b.Decision.Targets))
		for _, tgt := range b.Decision.Targets {
			targets = append(targets, TargetSnapshot{
				InstrumentID: tgt.InstrumentID,
				Market:       tgt.Market,
				Weight:       tgt.Weight.String(),
				Hold:         tgt.Hold,
				PairID:       tgt.PairID,
			})
		}
		out = append(out, BarSnapshot{
			BarEnd:      b.Bar.BarEnd.UTC().Format("2006-01-02T15:04:05Z"),
			Status:      b.Decision.Status,
			SkipReason:  b.Decision.SkipReason,
			Targets:     targets,
			StateSHA256: SHA256Hex(stateRaw),
			ItemsSHA256: SHA256Hex(itemsRaw),
			Summary:     b.Decision.Summary,
			Params:      b.Params,
			BarReturn:   normalizeZero(b.BarReturn),
			Cash:        normalizeZero(b.Cash),
			Holdings:    b.Holdings,
			Frozen:      b.Frozen,
			Positions:   snapshotPositionMap(b.Positions),
			Outcome:     snapshotOutcome(b.Outcome),
			Events:      normalizeEvents(b.Events),
		})
	}
	return out, nil
}

func snapshotOutcome(o ledger.Outcome) OutcomeSnapshot {
	var tradedByKey map[string]float64
	if len(o.TradedByKey) > 0 {
		tradedByKey = make(map[string]float64, len(o.TradedByKey))
		for k, v := range o.TradedByKey {
			tradedByKey[k] = normalizeZero(v)
		}
	}
	return OutcomeSnapshot{
		EquityBefore:    normalizeZero(o.EquityBefore),
		EquityAfter:     normalizeZero(o.EquityAfter),
		Traded:          normalizeZero(o.Traded),
		Fee:             normalizeZero(o.Fee),
		Slippage:        normalizeZero(o.Slippage),
		Funding:         normalizeZero(o.Funding),
		Turnover:        normalizeZero(o.Turnover),
		BuyScale:        normalizeZeroPtr(o.BuyScale),
		SpotValue:       normalizeZero(o.SpotValue),
		SwapValue:       normalizeZero(o.SwapValue),
		SwapGrossValue:  normalizeZero(o.SwapGrossValue),
		LongGrossValue:  normalizeZero(o.LongGrossValue),
		ShortGrossValue: normalizeZero(o.ShortGrossValue),
		LongPricePnL:    normalizeZero(o.LongPricePnL),
		ShortPricePnL:   normalizeZero(o.ShortPricePnL),
		LongFee:         normalizeZero(o.LongFee),
		ShortFee:        normalizeZero(o.ShortFee),
		LongSlippage:    normalizeZero(o.LongSlippage),
		ShortSlippage:   normalizeZero(o.ShortSlippage),
		LongFunding:     normalizeZero(o.LongFunding),
		ShortFunding:    normalizeZero(o.ShortFunding),
		Bankrupt:        o.Bankrupt,
		Unfilled:        o.Unfilled,
		UnfilledReasons: o.UnfilledReasons,
		Liquidated:      o.Liquidated,
		CloseFlattened:  o.CloseFlattened,
		TradedByKey:     tradedByKey,
	}
}

func snapshotPositionMap(positions map[string]ledger.Position) []PositionSnapshot {
	if len(positions) == 0 {
		return nil
	}
	keys := make([]string, 0, len(positions))
	for k := range positions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]PositionSnapshot, 0, len(keys))
	for _, k := range keys {
		p := positions[k]
		out = append(out, PositionSnapshot{
			Key:           k,
			Quantity:      normalizeZero(p.Quantity),
			LastPrice:     normalizeZero(p.LastPrice),
			Value:         normalizeZero(p.Value),
			Frozen:        p.Frozen,
			MissingBars:   p.MissingBars,
			LastAdjFactor: normalizeZero(p.LastAdjFactor),
		})
	}
	return out
}

func normalizeZeroPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := normalizeZero(*p)
	return &v
}

func normalizeEvents(events []sim.InstrumentEvent) []sim.InstrumentEvent {
	if len(events) == 0 {
		return nil
	}
	out := make([]sim.InstrumentEvent, len(events))
	for i, ev := range events {
		ev.PrevQuantity = normalizeZero(ev.PrevQuantity)
		ev.Quantity = normalizeZero(ev.Quantity)
		ev.Price = normalizeZero(ev.Price)
		ev.Value = normalizeZero(ev.Value)
		out[i] = ev
	}
	return out
}

func snapshotPositions(l *ledger.Ledger) []PositionSnapshot {
	if l == nil || len(l.Positions) == 0 {
		return nil
	}
	keys := make([]string, 0, len(l.Positions))
	for k := range l.Positions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]PositionSnapshot, 0, len(keys))
	for _, k := range keys {
		p := l.Positions[k]
		out = append(out, PositionSnapshot{
			Key:           k,
			Quantity:      normalizeZero(p.Quantity),
			LastPrice:     normalizeZero(p.LastPrice),
			Value:         normalizeZero(p.Value),
			Frozen:        p.Frozen,
			MissingBars:   p.MissingBars,
			LastAdjFactor: normalizeZero(p.LastAdjFactor),
		})
	}
	return out
}

func normalizeZero(v float64) float64 {
	if v == 0 && math.Signbit(v) {
		return 0
	}
	return v
}

// MarshalCanonical 将场景快照序列化为确定性、可读的 JSON 字节流。
func MarshalCanonical(snap ScenarioSnapshot) ([]byte, error) {
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// SHA256Hex 返回字节切片的小写十六进制 SHA-256 摘要。
func SHA256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
