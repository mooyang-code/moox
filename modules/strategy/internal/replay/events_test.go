package replay

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/sim"

	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/position"
)

func allReplayEvents(t *testing.T, repo *store.Store, replayID string) []store.ReplayInstrumentEvent {
	t.Helper()
	var rows []struct {
		ReplayID     string  `gorm:"column:c_replay_id"`
		Market       string  `gorm:"column:c_market"`
		InstrumentID string  `gorm:"column:c_instrument_id"`
		BarEndTime   int64   `gorm:"column:c_bar_end_time"`
		Action       string  `gorm:"column:c_action"`
		PrevQuantity float64 `gorm:"column:c_prev_qty"`
		Quantity     float64 `gorm:"column:c_qty"`
		Price        float64 `gorm:"column:c_price"`
		Value        float64 `gorm:"column:c_value"`
	}
	if err := repo.DBForTest().Raw(
		`SELECT c_replay_id, c_market, c_instrument_id, c_bar_end_time, c_action, c_prev_qty, c_qty, c_price, c_value FROM t_strategy_replay_events WHERE c_replay_id = ? ORDER BY c_bar_end_time ASC, c_market ASC, c_instrument_id ASC`,
		replayID,
	).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := make([]store.ReplayInstrumentEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.ReplayInstrumentEvent{
			ReplayID:     r.ReplayID,
			Market:       r.Market,
			InstrumentID: r.InstrumentID,
			BarEndTime:   time.UnixMilli(r.BarEndTime).UTC(),
			Action:       r.Action,
			PrevQuantity: r.PrevQuantity,
			Quantity:     r.Quantity,
			Price:        r.Price,
			Value:        r.Value,
		})
	}
	return out
}

// 验收 ②：平仓（close_long / close_short）优先取当期真实收盘价 prices[key] 而非上一根收盘价；
// 开仓与反手取当期 LastPrice；缺价清算（liquidated）回退上一根估值价 prevPrice。
func TestReplayCloseEventUsesCurrentClosePriceAndAllStateTransitions(t *testing.T) {
	ctx := context.Background()

	// 1. 现货平多：bar 1 开多 A @ 110；bar 2 A 涨到 150 但 B 涨得更多被切换，A 平多必须记 150 而非 110。
	t.Run("spot_close_long_uses_current_close", func(t *testing.T) {
		repo := openStore(t)
		prices := map[string]map[int]float64{
			"A": {1: 100, 2: 110, 3: 150},
			"B": {1: 100, 2: 101, 3: 200},
			"C": {1: 100, 2: 99, 3: 99},
		}
		client := &fakeClient{
			marketType: "spot",
			priceFn: func(id string, hour int) float64 {
				if v, ok := prices[id][hour]; ok {
					return v
				}
				return 100
			},
		}
		job := startReplay(t, repo, "spot_close", replayDSL, 2)
		(&Runner{Store: repo, Client: client, ChunkBars: 10, InitialEquity: 100}).Execute(ctx, job)

		done, err := repo.GetReplay(ctx, "spot_close")
		if err != nil || done.Status != store.ReplaySucceeded {
			t.Fatalf("回放应成功：%+v err=%v", done, err)
		}
		aEvents, err := repo.ListReplayInstrumentEvents(ctx, "spot_close", "A", "spot")
		if err != nil {
			t.Fatal(err)
		}
		if len(aEvents) != 2 {
			t.Fatalf("A 应只有开多和平多两条事件：%+v", aEvents)
		}
		if aEvents[0].Action != store.EventOpenLong || aEvents[0].Price != 110 || aEvents[0].PrevQuantity != 0 || aEvents[0].Quantity <= 0 || aEvents[0].Value <= 0 {
			t.Fatalf("A 开多事件不符：%+v", aEvents[0])
		}
		if aEvents[1].Action != store.EventCloseLong || aEvents[1].Price != 150 || aEvents[1].PrevQuantity != aEvents[0].Quantity || aEvents[1].Quantity != 0 || aEvents[1].Value != 0 {
			t.Fatalf("A 平多事件必须取当期收盘价 150 而非前价 110：%+v", aEvents[1])
		}
		bEvents, err := repo.ListReplayInstrumentEvents(ctx, "spot_close", "B", "spot")
		if err != nil || len(bEvents) != 1 || bEvents[0].Action != store.EventOpenLong || bEvents[0].Price != 200 {
			t.Fatalf("B 开多事件不符：%+v err=%v", bEvents, err)
		}
	})

	// 2. 永续完整状态机：open_short -> reverse_short_to_long -> reverse_long_to_short -> close_short(当期收盘价) -> open_long -> liquidated(前价)。
	t.Run("swap_reverse_close_and_liquidated_prices", func(t *testing.T) {
		const swapDSL = `name: swap_lifecycle
market: {select: swap}
rules:
  - id: long_r
    type: rank
    filter: "mom > 0"
    score: "mom"
    select: {top: 1}
    allow_empty: true
    weight: {total: 0.5}
  - id: short_r
    type: rank
    filter: "mom < 0"
    score: "-mom"
    select: {top: 1}
    allow_empty: true
    side: short
    weight: {total: 0.5}
portfolio:
  max_missing: 1
`
		repo := openStore(t)
		prices := map[string]map[int]float64{
			"A": {1: 100, 2: 90, 3: 120, 4: 80, 5: 70, 6: 130},
			"B": {1: 100, 2: 105, 3: 100, 4: 110, 5: 120, 6: 120, 7: 125, 8: 130},
			"C": {1: 100, 2: 100, 3: 100, 4: 100, 5: 50, 6: 50, 7: 45, 8: 40},
		}
		client := &fakeClient{
			marketType: "swap",
			missing:    map[string]map[int]bool{"A": {7: true, 8: true}},
			priceFn: func(id string, hour int) float64 {
				if v, ok := prices[id][hour]; ok {
					return v
				}
				return 100
			},
		}
		job := startMarketReplay(t, repo, client, "swap_life", swapDSL, 7, map[string]store.ReplayTask{"swap": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, 0, 5)
		(&Runner{Store: repo, Client: client, ChunkBars: 3, MissingPriceLiquidateBars: 2, InitialEquity: 100}).Execute(ctx, job)

		done, err := repo.GetReplay(ctx, "swap_life")
		if err != nil || done.Status != store.ReplaySucceeded {
			t.Fatalf("永续回放应成功：%+v err=%v", done, err)
		}
		events, err := repo.ListReplayInstrumentEvents(ctx, "swap_life", "A", "swap")
		if err != nil {
			t.Fatal(err)
		}
		want := []struct {
			barEndHour int
			action     string
			price      float64
		}{
			{3, store.EventOpenShort, 90},
			{4, store.EventReverseShortToLong, 120},
			{5, store.EventReverseLongToShort, 80},
			{6, store.EventCloseShort, 70}, // 当期收盘价 70，而非上一根 80
			{7, store.EventOpenLong, 130},
			{9, store.EventLiquidated, 130}, // 缺价清算回退前价 130
		}
		if len(events) != len(want) {
			t.Fatalf("A 的永续事件数不符：got=%d want=%d (%+v)", len(events), len(want), events)
		}
		for i, w := range want {
			got := events[i]
			wantEnd := origin.Add(time.Duration(w.barEndHour) * time.Hour)
			if !got.BarEndTime.Equal(wantEnd) || got.Action != w.action || got.Price != w.price {
				t.Fatalf("第 %d 条事件不符：got=%+v want=(end=%v action=%s price=%v)", i, got, wantEnd, w.action, w.price)
			}
			switch w.action {
			case store.EventCloseShort, store.EventLiquidated:
				if got.Quantity != 0 || got.Value != 0 {
					t.Fatalf("平仓/清算后数量与市值应为 0：%+v", got)
				}
			case store.EventOpenShort, store.EventReverseLongToShort:
				if got.Quantity >= 0 || got.Value >= 0 {
					t.Fatalf("空头事件数量与名义价值应为负：%+v", got)
				}
			case store.EventOpenLong, store.EventReverseShortToLong:
				if got.Quantity <= 0 || got.Value <= 0 {
					t.Fatalf("多头事件数量与名义价值应为正：%+v", got)
				}
			}
		}
	})
}

// 验收 ④：持仓期间每期按目标权重再平衡（实际成交且持仓数量变化）不产生任何事件行，仅开仓与平仓产生事件行。
func TestReplayRebalanceDuringHoldingEmitsNoEvents(t *testing.T) {
	ctx := context.Background()

	t.Run("spot_long_rebalance_no_events", func(t *testing.T) {
		const holdTwoDSL = `name: hold_two_spot
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 2}
    weight: {total: 1}
portfolio:
  max_missing: 1
`
		repo := openStore(t)
		// hours 2..6：A 涨幅远大于 B，C 走平，每期都持有 A/B 且权重漂移触发再平衡；hour 7：C 大涨顶替 B 出场。
		prices := map[string]map[int]float64{
			"A": {1: 100, 2: 110, 3: 130, 4: 160, 5: 200, 6: 250, 7: 310},
			"B": {1: 100, 2: 101, 3: 102, 4: 103, 5: 104, 6: 105, 7: 106},
			"C": {1: 100, 2: 100, 3: 100, 4: 100, 5: 100, 6: 100, 7: 300},
		}
		client := &fakeClient{
			marketType: "spot",
			priceFn: func(id string, hour int) float64 {
				if v, ok := prices[id][hour]; ok {
					return v
				}
				return 100
			},
		}
		job := startReplay(t, repo, "rebal_spot", holdTwoDSL, 6)
		(&Runner{Store: repo, Client: client, ChunkBars: 3, InitialEquity: 100}).Execute(ctx, job)

		done, err := repo.GetReplay(ctx, "rebal_spot")
		if err != nil || done.Status != store.ReplaySucceeded {
			t.Fatalf("回放应成功：%+v err=%v", done, err)
		}
		bars := barsOf(t, repo, "rebal_spot")
		if len(bars) != 6 {
			t.Fatalf("应有 6 根周期记录，实际 %d", len(bars))
		}
		// 确认第 2～5 根确实发生了再平衡调仓（turnover > 0）
		for i := 1; i <= 4; i++ {
			if bars[i].Turnover <= 0 {
				t.Fatalf("第 %d 根应有价格漂移引发的再平衡换手，实际 turnover=%v", i+1, bars[i].Turnover)
			}
		}
		aEvents, err := repo.ListReplayInstrumentEvents(ctx, "rebal_spot", "A", "spot")
		if err != nil {
			t.Fatal(err)
		}
		if len(aEvents) != 1 || aEvents[0].Action != store.EventOpenLong || !aEvents[0].BarEndTime.Equal(origin.Add(3*time.Hour)) {
			t.Fatalf("持续持仓并每期再平衡的 A 应仅在首期记一条 open_long，实际：%+v", aEvents)
		}
		bEvents, err := repo.ListReplayInstrumentEvents(ctx, "rebal_spot", "B", "spot")
		if err != nil {
			t.Fatal(err)
		}
		if len(bEvents) != 2 || bEvents[0].Action != store.EventOpenLong || bEvents[1].Action != store.EventCloseLong || bEvents[1].Price != 106 {
			t.Fatalf("B 应只有首期 open_long 与末期 close_long(@106)，期间调仓不记事件，实际：%+v", bEvents)
		}
	})

	t.Run("swap_short_rebalance_no_events", func(t *testing.T) {
		const holdTwoShortDSL = `name: hold_two_swap_short
market: {select: swap}
rules:
  - id: r
    type: rank
    score: "-mom"
    select: {top: 2}
    side: short
    weight: {total: 1}
portfolio:
  max_missing: 1
`
		repo := openStore(t)
		prices := map[string]map[int]float64{
			"A": {1: 200, 2: 180, 3: 150, 4: 110, 5: 80},
			"B": {1: 200, 2: 198, 3: 196, 4: 194, 5: 192},
			"C": {1: 200, 2: 205, 3: 210, 4: 215, 5: 220},
		}
		client := &fakeClient{
			marketType: "swap",
			priceFn: func(id string, hour int) float64 {
				if v, ok := prices[id][hour]; ok {
					return v
				}
				return 200
			},
		}
		job := startMarketReplay(t, repo, client, "rebal_swap", holdTwoShortDSL, 4, map[string]store.ReplayTask{"swap": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, 0, 5)
		(&Runner{Store: repo, Client: client, ChunkBars: 2, InitialEquity: 100}).Execute(ctx, job)

		bars := barsOf(t, repo, "rebal_swap")
		if len(bars) != 4 {
			t.Fatalf("应有 4 根周期记录，实际 %d", len(bars))
		}
		for i := 1; i < len(bars); i++ {
			if bars[i].Turnover <= 0 {
				t.Fatalf("第 %d 根永续空头应发生再平衡调仓，实际 turnover=%v", i+1, bars[i].Turnover)
			}
		}
		aEvents, err := repo.ListReplayInstrumentEvents(ctx, "rebal_swap", "A", "swap")
		if err != nil || len(aEvents) != 1 || aEvents[0].Action != store.EventOpenShort {
			t.Fatalf("持续做空再平衡的 A 应仅有一条 open_short 事件，实际：%+v err=%v", aEvents, err)
		}
		bEvents, err := repo.ListReplayInstrumentEvents(ctx, "rebal_swap", "B", "swap")
		if err != nil || len(bEvents) != 1 || bEvents[0].Action != store.EventOpenShort {
			t.Fatalf("持续做空再平衡的 B 应仅有一条 open_short 事件，实际：%+v err=%v", bEvents, err)
		}
	})
}

// 验收 ③：策略池回放、中途取消、段中途报错三种情形下 t_strategy_replay_bars / t_strategy_replay_events 与指标完全一致。
func TestReplayBarsEventsAndMetricsConsistency(t *testing.T) {
	ctx := context.Background()

	// ③-1：策略池回放（多市场 spot + swap、分段执行）
	t.Run("pool_replay_consistency", func(t *testing.T) {
		repo := openStore(t)
		client := newDualClient()
		members := poolMembers(t)
		list := []input.PoolMemberDef{members["a"], members["s"]}
		raw := poolYaml("  allocation:\n    method: fixed\n    ratios: {a: 0.6, s: 0.4}\n", "", list...)
		job := startPoolReplay(t, repo, client, "pool_ev", raw, list, 12)
		(&Runner{Store: repo, Client: client, ChunkBars: 4, InitialEquity: 100}).Execute(ctx, job)

		done, err := repo.GetReplay(ctx, "pool_ev")
		if err != nil || done.Status != store.ReplaySucceeded {
			t.Fatalf("策略池回放应完成：%+v err=%v", done, err)
		}
		bars := barsOf(t, repo, "pool_ev")
		var metrics sim.Metrics
		if err := json.Unmarshal(done.MetricsJSON, &metrics); err != nil {
			t.Fatal(err)
		}
		if len(bars) != 12 || metrics.Bars != 12 || done.ProgressTime == nil || !done.ProgressTime.Equal(bars[len(bars)-1].BarEndTime) {
			t.Fatalf("策略池回放 bars/progress/metrics 不一致：bars=%d metrics.Bars=%d progress=%v", len(bars), metrics.Bars, done.ProgressTime)
		}
		barEnds := make(map[int64]struct{}, len(bars))
		for _, b := range bars {
			barEnds[b.BarEndTime.UnixMilli()] = struct{}{}
		}
		events := allReplayEvents(t, repo, "pool_ev")
		if len(events) == 0 {
			t.Fatal("策略池回放应产出单标的仓位状态变化事件")
		}
		seenMarkets := map[string]bool{}
		for _, ev := range events {
			if _, ok := barEnds[ev.BarEndTime.UnixMilli()]; !ok {
				t.Fatalf("事件时间 %v 不在已写入的周期集合内", ev.BarEndTime)
			}
			if ev.Action != store.EventOpenLong && ev.Action != store.EventCloseLong && ev.Action != store.EventOpenShort &&
				ev.Action != store.EventCloseShort && ev.Action != store.EventReverseLongToShort && ev.Action != store.EventReverseShortToLong && ev.Action != store.EventLiquidated {
				t.Fatalf("事件表不得出现非状态变化动作：%+v", ev)
			}
			seenMarkets[ev.Market] = true
		}
		if !seenMarkets["spot"] || !seenMarkets["swap"] {
			t.Fatalf("双市场策略池回放应同时记录 spot 与 swap 事件：%+v", seenMarkets)
		}
	})

	// ③-2：中途取消（策略池与单策略回放：取消前已落盘段完整保留，未落盘段无 bars/events 残留，指标与已落盘根一致）
	t.Run("mid_replay_cancel_consistency", func(t *testing.T) {
		repo := openStore(t)
		client := &fakeClient{marketType: "spot"}
		calls := 0
		client.onQuery = func(upstream.Query) {
			calls++
			if calls == 2 {
				if err := repo.CancelReplay(ctx, "cancel_ev", origin); err != nil {
					t.Error(err)
				}
			}
		}
		job := startReplay(t, repo, "cancel_ev", replayDSL, 9)
		(&Runner{Store: repo, Client: client, ChunkBars: 3, InitialEquity: 100}).Execute(ctx, job)

		cancelled, err := repo.GetReplay(ctx, "cancel_ev")
		if err != nil || cancelled.Status != store.ReplayCancelled {
			t.Fatalf("取消后状态应为 cancelled：%+v err=%v", cancelled, err)
		}
		bars := barsOf(t, repo, "cancel_ev")
		var metrics sim.Metrics
		if err := json.Unmarshal(cancelled.MetricsJSON, &metrics); err != nil {
			t.Fatal(err)
		}
		if len(bars) != 3 || metrics.Bars != 3 {
			t.Fatalf("取消后 bars 与指标应均为 3：bars=%d metrics.Bars=%d", len(bars), metrics.Bars)
		}
		if cancelled.ProgressTime == nil || !cancelled.ProgressTime.Equal(bars[len(bars)-1].BarEndTime) {
			t.Fatalf("取消后进度应停在已落盘最后一根：progress=%v want=%v", cancelled.ProgressTime, bars[len(bars)-1].BarEndTime)
		}
		events := allReplayEvents(t, repo, "cancel_ev")
		if len(events) == 0 {
			t.Fatal("已落盘的 3 根周期应记录开仓事件")
		}
		cutoff := bars[len(bars)-1].BarEndTime
		for _, ev := range events {
			if ev.BarEndTime.After(cutoff) {
				t.Fatalf("取消后不得残留后续段的事件：%+v > %v", ev, cutoff)
			}
		}
	})

	// ③-3：段中途报错（ChunkBars=5，段内第 3 根 evaluateBar 失败；退出前必须先落盘前 2 根与对应事件，且指标仅累计已落盘的 2 根）
	t.Run("mid_segment_evaluate_error_flushes_computed_bars", func(t *testing.T) {
		repo := openStore(t)
		// hour 2（第 1 根）：A mom=+10（最高 -> 开多 A @ 110）
		// hour 3（第 2 根）：B mom=+50（最高 -> 平多 A @ 130、开多 B @ 150）
		// hour 4（第 3 根，段中途！）：evaluateBar 返回错误，前 2 根与对应事件必须在退出前落盘
		prices := map[string]map[int]float64{
			"A": {1: 100, 2: 110, 3: 130, 4: 135, 5: 140, 6: 145},
			"B": {1: 100, 2: 101, 3: 150, 4: 155, 5: 160, 6: 165},
			"C": {1: 100, 2: 90, 3: 80, 4: 85, 5: 90, 6: 95},
		}
		client := &fakeClient{
			marketType: "spot",
			priceFn: func(id string, hour int) float64 {
				if v, ok := prices[id][hour]; ok {
					return v
				}
				return 100
			},
		}
		prevEval := evaluateBarFn
		calls := 0
		evaluateBarFn = func(ctx context.Context, program *dsl.Program, resolved frame.Resolved, markets []sim.Market, members frame.Membership, segments map[string]sim.MarketSegment, bar period.PeriodBoundaries, state engine.State) (engine.Decision, engine.Frame, error) {
			calls++
			if calls == 3 {
				return engine.Decision{}, engine.Frame{}, errors.New("模拟段中途求值失败")
			}
			if prevEval != nil {
				return prevEval(ctx, program, resolved, markets, members, segments, bar, state)
			}
			return sim.EvaluateBar(ctx, program, resolved, markets, members, segments, bar, state)
		}
		t.Cleanup(func() { evaluateBarFn = prevEval })

		job := startReplay(t, repo, "mid_err", replayDSL, 5)
		(&Runner{Store: repo, Client: client, ChunkBars: 5, InitialEquity: 100}).Execute(ctx, job)

		failed, err := repo.GetReplay(ctx, "mid_err")
		if err != nil || failed.Status != store.ReplayFailed {
			t.Fatalf("段中途 evaluateBar 失败后状态应为 failed：%+v err=%v", failed, err)
		}
		bars := barsOf(t, repo, "mid_err")
		var metrics sim.Metrics
		if err := json.Unmarshal(failed.MetricsJSON, &metrics); err != nil {
			t.Fatal(err)
		}
		if len(bars) != 2 || metrics.Bars != 2 {
			t.Fatalf("段中途报错前已算出的 2 根必须落盘且与指标一致：bars=%d metrics.Bars=%d err=%q", len(bars), metrics.Bars, failed.Error)
		}
		if failed.ProgressTime == nil || !failed.ProgressTime.Equal(bars[1].BarEndTime) {
			t.Fatalf("段中途报错落盘后进度应停在第 2 根：progress=%v want=%v", failed.ProgressTime, bars[1].BarEndTime)
		}
		aEvents, err := repo.ListReplayInstrumentEvents(ctx, "mid_err", "A", "spot")
		if err != nil {
			t.Fatal(err)
		}
		if len(aEvents) != 2 || aEvents[0].Action != store.EventOpenLong || aEvents[0].Price != 110 || aEvents[1].Action != store.EventCloseLong || aEvents[1].Price != 130 {
			t.Fatalf("段中途报错前落盘的 A 事件不符：%+v", aEvents)
		}
		bEvents, err := repo.ListReplayInstrumentEvents(ctx, "mid_err", "B", "spot")
		if err != nil {
			t.Fatal(err)
		}
		if len(bEvents) != 1 || bEvents[0].Action != store.EventOpenLong || bEvents[0].Price != 150 {
			t.Fatalf("段中途报错前落盘的 B 事件不符：%+v", bEvents)
		}
	})

	// ③-4：策略池回放段中途报错（pass.step 在段内第 3 根失败，前 2 根周期、事件与指标一致落盘）
	t.Run("pool_mid_segment_error_flushes_computed_bars", func(t *testing.T) {
		repo := openStore(t)
		prices := map[string]map[int]float64{
			"A": {1: 100, 2: 110, 3: 130, 4: 135, 5: 140, 6: 145},
			"B": {1: 100, 2: 101, 3: 150, 4: 155, 5: 160, 6: 165},
			"C": {1: 100, 2: 90, 3: 80, 4: 85, 5: 90, 6: 95},
		}
		client := &fakeClient{
			marketType: "spot",
			priceFn: func(id string, hour int) float64 {
				if v, ok := prices[id][hour]; ok {
					return v
				}
				return 100
			},
		}
		prevEval := evaluateBarFn
		calls := 0
		evaluateBarFn = func(ctx context.Context, program *dsl.Program, resolved frame.Resolved, markets []sim.Market, members frame.Membership, segments map[string]sim.MarketSegment, bar period.PeriodBoundaries, state engine.State) (engine.Decision, engine.Frame, error) {
			calls++
			if calls == 3 {
				return engine.Decision{}, engine.Frame{}, errors.New("模拟策略池段中途求值失败")
			}
			if prevEval != nil {
				return prevEval(ctx, program, resolved, markets, members, segments, bar, state)
			}
			return sim.EvaluateBar(ctx, program, resolved, markets, members, segments, bar, state)
		}
		t.Cleanup(func() { evaluateBarFn = prevEval })

		members := poolMembers(t)
		memberA := members["a"]
		raw := poolYaml("  allocation:\n    method: fixed\n    ratios: {a: 1}\n", "", memberA)
		job := startPoolReplay(t, repo, client, "pool_mid_err", raw, []input.PoolMemberDef{memberA}, 5)
		(&Runner{Store: repo, Client: client, ChunkBars: 5, InitialEquity: 100}).Execute(ctx, job)

		failed, err := repo.GetReplay(ctx, "pool_mid_err")
		if err != nil || failed.Status != store.ReplayFailed {
			t.Fatalf("策略池段中途失败后状态应为 failed：%+v err=%v", failed, err)
		}
		bars := barsOf(t, repo, "pool_mid_err")
		var metrics sim.Metrics
		if err := json.Unmarshal(failed.MetricsJSON, &metrics); err != nil {
			t.Fatal(err)
		}
		if len(bars) != 2 || metrics.Bars != 2 {
			t.Fatalf("策略池段中途报错前已算出的 2 根必须落盘且与指标一致：bars=%d metrics.Bars=%d err=%q", len(bars), metrics.Bars, failed.Error)
		}
		if failed.ProgressTime == nil || !failed.ProgressTime.Equal(bars[1].BarEndTime) {
			t.Fatalf("策略池段中途报错落盘后进度应停在第 2 根：progress=%v want=%v", failed.ProgressTime, bars[1].BarEndTime)
		}
		events := allReplayEvents(t, repo, "pool_mid_err")
		if len(events) != 3 {
			t.Fatalf("策略池前 2 根应落盘 3 条事件（A 开多、A 平多、B 开多），实际：%+v", events)
		}
	})
}

// 默认 InitialEquity=1 下高价标的占极小权重（数量在 5e-9 边界上下波动）时：
// 不因先 8 位取整把真实微仓抹成 0 而漏事件或每根误报假平/开仓，且落库数量保持非零。
func TestReplayHighPriceTinyWeightCrossingRoundingBoundary(t *testing.T) {
	const tinyWeightDSL = `name: tiny_weight_high_price
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 1}
    weight: {total: 0.0005}
portfolio:
  max_missing: 1
`
	ctx := context.Background()
	repo := openStore(t)
	// InitialEquity=1、weight=0.0005：
	// hour 2: A=98000 (qty ≈ 5.102e-9 > 5e-9，8 位取整为 1e-8) -> 开多 A
	// hour 3: A=102000 (qty ≈ 4.902e-9 < 5e-9，若先取整会被抹成 0) -> 仍持续持有 A，不得产生假平仓
	// hour 4: A=98000 (mom=-4000 仍高于 B=-10000/C=-15000，qty ≈ 5.102e-9) -> 仍持续持有 A，不得产生假开仓
	// hour 5: A=102000 (qty ≈ 4.902e-9 < 5e-9) -> 仍持续持有 A
	// hour 6: B 大涨（mom=+140000）切换出场 -> A 在当期价 105000 平多，PrevQuantity 非零（且 < 5e-9）
	prices := map[string]map[int]float64{
		"A": {1: 90000, 2: 98000, 3: 102000, 4: 98000, 5: 102000, 6: 105000},
		"B": {1: 100000, 2: 90000, 3: 80000, 4: 70000, 5: 60000, 6: 200000},
		"C": {1: 100000, 2: 85000, 3: 70000, 4: 55000, 5: 40000, 6: 25000},
	}
	client := &fakeClient{
		marketType: "spot",
		priceFn: func(id string, hour int) float64 {
			if v, ok := prices[id][hour]; ok {
				return v
			}
			return 100
		},
	}
	job := startReplay(t, repo, "tiny_high_price", tinyWeightDSL, 5)
	// 不设 InitialEquity，显式覆盖生产默认 InitialEquity = 1 的路径
	(&Runner{Store: repo, Client: client, ChunkBars: 5}).Execute(ctx, job)

	done, err := repo.GetReplay(ctx, "tiny_high_price")
	if err != nil || done.Status != store.ReplaySucceeded {
		t.Fatalf("回放应成功：%+v err=%v", done, err)
	}
	aEvents, err := repo.ListReplayInstrumentEvents(ctx, "tiny_high_price", "A", "spot")
	if err != nil {
		t.Fatal(err)
	}
	if len(aEvents) != 2 {
		t.Fatalf("高价小权重持仓跨越 5e-9 边界只应记开仓与平仓两条事件，实际 %d 条：%+v", len(aEvents), aEvents)
	}
	if aEvents[0].Action != store.EventOpenLong || !aEvents[0].BarEndTime.Equal(origin.Add(3*time.Hour)) || aEvents[0].Price != 98000 || aEvents[0].Quantity <= 0 {
		t.Fatalf("A 开仓事件不符：%+v", aEvents[0])
	}
	if aEvents[1].Action != store.EventCloseLong || !aEvents[1].BarEndTime.Equal(origin.Add(7*time.Hour)) || aEvents[1].Price != 105000 || aEvents[1].PrevQuantity <= 0 || aEvents[1].PrevQuantity >= 5e-9 || aEvents[1].Quantity != 0 {
		t.Fatalf("A 平仓事件不符（PrevQuantity 应保留小于 5e-9 的真实微仓而非 0，价格应取当期 105000）：%+v", aEvents[1])
	}
}

// 直接测试 sim.ExtractInstrumentEvents 的边界分支：
// 1) 微小实仓 (< 5e-9) 保留原始非零数量；
// 2) isLiquidated 且 prev==0、curr>0 时按 action=open_long 取 currPos.LastPrice 而非 prevPrice；
// 3) 平仓无当期价时回退 prevPrice，有当期价时优先 prices[key]；
// 4) 缺少市场后缀的键报错。
func TestExtractReplayEventsEdgeBranches(t *testing.T) {
	barEnd := origin.Add(time.Hour)

	// 1. 微小实仓 (< 5e-9) 开仓与平仓不把数量抹成 0
	tinyQty := 4.9e-9
	openEvents, err := sim.ExtractInstrumentEvents(barEnd, nil, map[string]*position.Holding{
		"BTC-USDT|spot": {Quantity: tinyQty, LastPrice: 102000, Value: 0.0005},
	}, map[string]float64{"BTC-USDT|spot": 102000}, map[string]float64{"BTC-USDT|spot": 102000}, nil)
	if err != nil || len(openEvents) != 1 || openEvents[0].Action != store.EventOpenLong || openEvents[0].Quantity != tinyQty || openEvents[0].Price != 102000 {
		t.Fatalf("微小实仓开仓事件不符：%+v err=%v", openEvents, err)
	}
	closeEvents, err := sim.ExtractInstrumentEvents(barEnd, map[string]sim.PrevPosition{
		"BTC-USDT|spot": {Quantity: tinyQty, LastPrice: 102000},
	}, nil, map[string]float64{"BTC-USDT|spot": 105000}, map[string]float64{"BTC-USDT|spot": 105000}, nil)
	if err != nil || len(closeEvents) != 1 || closeEvents[0].Action != store.EventCloseLong || closeEvents[0].PrevQuantity != tinyQty || closeEvents[0].Quantity != 0 || closeEvents[0].Price != 105000 || closeEvents[0].Value != 0 {
		t.Fatalf("微小实仓平仓事件不符：%+v err=%v", closeEvents, err)
	}

	// 2. liquidatedKeys 含某键但 prev==0、curr>0 时，DeriveInstrumentAction 判为 open_long，价格与市值必须取当期持仓
	mixedEvents, err := sim.ExtractInstrumentEvents(barEnd, nil, map[string]*position.Holding{
		"ETH-USDT|swap": {Quantity: 2, LastPrice: 3000, Value: 6000},
	}, map[string]float64{"ETH-USDT|swap": 3000}, map[string]float64{"ETH-USDT|swap": 3000}, []string{"ETH-USDT|swap"})
	if err != nil || len(mixedEvents) != 1 || mixedEvents[0].Action != store.EventOpenLong || mixedEvents[0].Price != 3000 || mixedEvents[0].Value != 6000 {
		t.Fatalf("prev==0 且 curr>0 时应按 open_long 取当期价与市值：%+v err=%v", mixedEvents, err)
	}

	// 3. 平仓当期缺价时回退 prevPrice；liquidated 强制取 prevPrice 且 value=0
	fallbackClose, err := sim.ExtractInstrumentEvents(barEnd, map[string]sim.PrevPosition{
		"SOL-USDT|spot": {Quantity: 3, LastPrice: 180},
	}, nil, map[string]float64{}, map[string]float64{}, nil)
	if err != nil || len(fallbackClose) != 1 || fallbackClose[0].Action != store.EventCloseLong || fallbackClose[0].Price != 180 || fallbackClose[0].Value != 0 {
		t.Fatalf("平仓缺价应回退 prevPrice：%+v err=%v", fallbackClose, err)
	}
	liqEvents, err := sim.ExtractInstrumentEvents(barEnd, map[string]sim.PrevPosition{
		"SOL-USDT|swap": {Quantity: -4, LastPrice: 175},
	}, nil, map[string]float64{"SOL-USDT|swap": 999}, map[string]float64{"SOL-USDT|swap": 999}, []string{"SOL-USDT|swap"})
	if err != nil || len(liqEvents) != 1 || liqEvents[0].Action != store.EventLiquidated || liqEvents[0].Price != 175 || liqEvents[0].Value != 0 {
		t.Fatalf("清算事件应取 prevPrice 且 value=0：%+v err=%v", liqEvents, err)
	}

	// 4. 缺少市场后缀的键必须报错（不回退裸键）
	if _, err := sim.ExtractInstrumentEvents(barEnd, nil, map[string]*position.Holding{
		"BTC-USDT": {Quantity: 1, LastPrice: 100, Value: 100},
	}, map[string]float64{"BTC-USDT": 100}, map[string]float64{"BTC-USDT": 100}, nil); err == nil {
		t.Fatal("缺少市场后缀的持仓键应报错")
	}
}
