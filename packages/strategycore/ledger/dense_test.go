package ledger

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
)

// TestSlotTableDynamicOutOfOrderSortKeysParity 验证乱序动态追加键时 SlotTable 排序严格对齐 sortKeys。
func TestSlotTableDynamicOutOfOrderSortKeysParity(t *testing.T) {
	inputs := []string{
		"ETH|swap", "BTC|swap", "AAVE|spot", "BTC|spot",
		"SOL|swap", "DOGE|spot", "A-B|spot", "A|swap", "A|spot",
		"ZZZ|swap", "ETH|spot", "CAT|spot", "SOL|spot",
	}
	tbl := NewSlotTable(4)
	slots := make([]uint32, 0, len(inputs))
	for _, k := range inputs {
		slots = append(slots, tbl.Intern(k))
	}
	// 先触发一次 rank 计算后再乱序插入新键（介于末位与最大之间、以及小于最小）
	tbl.SortSlots(slots)
	extra := []string{"000|spot", "MID|swap", "MID|spot", "BTC-PERP|swap", "ZZZ|spot"}
	for _, k := range extra {
		slots = append(slots, tbl.Intern(k))
	}
	tbl.SortSlots(slots)

	got := make([]string, len(slots))
	for i, s := range slots {
		got[i] = tbl.Key(s)
	}
	want := append(append([]string(nil), inputs...), extra...)
	sortKeys(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SlotTable.SortSlots 与 sortKeys 不一致：\ngot:  %v\nwant: %v", got, want)
	}
}

// TestStepDenseParityWithStepAndJSONRoundTrip 对拍 500 组随机多市场场景下 Step 与 StepDense（含 SetDenseMode、next_open、Mark/Rebalance）的逐位等价性。
func TestStepDenseParityWithStepAndJSONRoundTrip(t *testing.T) {
	keys := []string{"S1|spot", "S2|equity", "P1|swap", "P2|swap", "A|spot", "A|swap"}
	rng := rand.New(rand.NewPCG(20260501, 42))

	for seed := 0; seed < 500; seed++ {
		nextOpen := seed%2 == 1
		useSplit := !nextOpen && seed%4 == 0
		spotFee := float64(rng.IntN(30))
		swapFee := float64(rng.IntN(20))
		slip := float64(rng.IntN(20)) / 10000
		liqAfter := rng.IntN(4)

		mapBook := NewLedger(100, spotFee, swapFee, liqAfter)
		mapBook.SlippageRate = slip
		if seed%3 == 0 {
			mapBook.RebalanceThreshold = 0.05
		}

		tbl := NewSlotTable(len(keys))
		denseBook := NewLedgerWithSlots(100, spotFee, swapFee, liqAfter, tbl)
		denseBook.SlippageRate = slip
		denseBook.RebalanceThreshold = mapBook.RebalanceThreshold
		denseBook.SetDenseMode(true)
		// 一半场景显式注入 DefaultCostModel 验证与默认 nil 路径逐位一致
		if seed%5 == 0 {
			denseBook.CostModel = DefaultCostModel{
				SpotFeeRate:  denseBook.SpotFeeRate,
				SwapFeeRate:  denseBook.SwapFeeRate,
				SlippageRate: denseBook.SlippageRate,
			}
		}

		prices := map[string]float64{"S1|spot": 100, "S2|equity": 20, "P1|swap": 50, "P2|swap": 80, "A|spot": 15, "A|swap": 15}
		adjs := map[string]float64{"S2|equity": 1.0}

		for bar := 0; bar < 20; bar++ {
			st := Step{
				Prices:     map[string]float64{},
				AdjFactors: map[string]float64{},
				NoBuy:      map[string]bool{},
				NoSell:     map[string]bool{},
				Suspended:  map[string]bool{},
				Targets:    map[string]float64{},
				OK:         rng.Float64() > 0.12,
			}
			if nextOpen {
				st.ClosePrices = map[string]float64{}
			}
			if seed%3 != 2 {
				st.Funding = map[string]float64{}
			}

			ds := DenseStep{
				HasClose:      nextOpen,
				HasFunding:    st.Funding != nil,
				OK:            st.OK,
				TrackCapacity: true,
			}

			for _, key := range keys {
				s := tbl.Intern(key)
				if rng.Float64() < 0.08 {
					if rng.Float64() < 0.5 {
						st.Suspended[key] = true
						ds.Suspended = append(ds.Suspended, s)
					}
					continue
				}
				if key == "S2|equity" && rng.Float64() < 0.1 {
					prices[key] *= 0.5
					adjs[key] *= 2.0
				}
				if a, ok := adjs[key]; ok {
					st.AdjFactors[key] = a
					ds.AdjFactors = append(ds.AdjFactors, DenseEntry{Slot: s, Value: a})
				}
				openP := math.Max(0.5, prices[key]*(0.78+rng.Float64()*0.44))
				st.Prices[key] = openP
				ds.Prices = append(ds.Prices, DenseEntry{Slot: s, Value: openP})
				if nextOpen {
					closeP := math.Max(0.5, openP*(0.78+rng.Float64()*0.44))
					st.ClosePrices[key] = closeP
					ds.ClosePrices = append(ds.ClosePrices, DenseEntry{Slot: s, Value: closeP})
					prices[key] = closeP
				} else {
					prices[key] = openP
				}
				if !isSwapKey(key) {
					if rng.Float64() < 0.08 {
						st.NoBuy[key] = true
						ds.NoBuySlots = append(ds.NoBuySlots, s)
					}
					if rng.Float64() < 0.08 {
						st.NoSell[key] = true
						ds.NoSellSlots = append(ds.NoSellSlots, s)
					}
				} else if st.Funding != nil {
					rate := (rng.Float64() - 0.5) * 0.015
					st.Funding[key] = rate
					ds.Funding = append(ds.Funding, DenseEntry{Slot: s, Value: rate})
				}
			}

			for _, key := range keys {
				if rng.Float64() < 0.35 {
					continue
				}
				s := tbl.Intern(key)
				var w float64
				if isSwapKey(key) {
					w = (rng.Float64() - 0.5) * 2.2
				} else {
					w = rng.Float64() * 0.45
				}
				st.Targets[key] = w
				hold := rng.Float64() < 0.1
				if hold {
					st.Hold = append(st.Hold, key)
				}
				ds.Targets = append(ds.Targets, DenseTarget{Slot: s, Weight: w, Hold: hold})
			}

			wantOut := mapBook.Step(st)
			var gotOut Outcome
			if useSplit {
				marked, err := denseBook.MarkDense(ds)
				if err != nil {
					t.Fatalf("seed=%d bar=%d MarkDense: %v", seed, bar, err)
				}
				gotOut, err = denseBook.RebalanceDense(marked, ds)
				if err != nil {
					t.Fatalf("seed=%d bar=%d RebalanceDense: %v", seed, bar, err)
				}
			} else {
				gotOut = denseBook.StepDense(ds)
			}

			if !reflect.DeepEqual(wantOut, gotOut) {
				t.Fatalf("seed=%d bar=%d Outcome 不一致:\nwant=%+v\ngot =%+v", seed, bar, wantOut, gotOut)
			}
			if denseBook.Holdings() != mapBook.Holdings() || denseBook.FrozenCount() != mapBook.FrozenCount() {
				t.Fatalf("seed=%d bar=%d 持仓/冻结计数不一致: dense=(%d,%d) map=(%d,%d)",
					seed, bar, denseBook.Holdings(), denseBook.FrozenCount(), mapBook.Holdings(), mapBook.FrozenCount())
			}
			wantJSON, err := json.Marshal(mapBook)
			if err != nil {
				t.Fatal(err)
			}
			gotJSON, err := json.Marshal(denseBook)
			if err != nil {
				t.Fatal(err)
			}
			if string(wantJSON) != string(gotJSON) {
				t.Fatalf("seed=%d bar=%d JSON 不一致:\nwant=%s\ngot =%s", seed, bar, wantJSON, gotJSON)
			}
		}

		// 退出稠密模式并验证 SyncPositions 物化后与 mapBook 完全一致。
		denseBook.SetDenseMode(false)
		if !reflect.DeepEqual(mapBook.Positions, denseBook.Positions) {
			t.Fatalf("seed=%d SyncPositions 持仓不一致", seed)
		}
		if !reflect.DeepEqual(mapBook.FundingBasis, denseBook.FundingBasis) {
			t.Fatalf("seed=%d SyncPositions 资金费快照不一致", seed)
		}
	}
}

// ashareDemoCostModel 演示 M3b 扩展能力：100 股整手买入（卖出允许零股全清）+ 卖出单边印花税 0.1% + 双边佣金 0.03%。
type ashareDemoCostModel struct {
	commissionRate float64
	stampDutyRate  float64
	lotSize        float64
}

func (m ashareDemoCostModel) TradeCost(req TradeRequest) TradeCost {
	if req.Notional <= 0 {
		return TradeCost{}
	}
	rate := m.commissionRate
	if !req.IsSwap && req.Side == TradeSell {
		rate += m.stampDutyRate
	}
	return TradeCost{Fee: float64(req.Notional * rate)}
}

func (m ashareDemoCostModel) EstimateRebalanceCost(_, spotBuy, spotSell, _ float64) float64 {
	buyFee := float64(spotBuy * m.commissionRate)
	sellFee := float64(spotSell * (m.commissionRate + m.stampDutyRate))
	return buyFee + sellFee
}

func (m ashareDemoCostModel) SpotBuyCashMultiplier() float64 {
	return 1 + m.commissionRate
}

func (m ashareDemoCostModel) AdjustSpotOrder(_ string, currentQty, deltaValue, price, dust float64) float64 {
	if price <= 0 || m.lotSize <= 0 {
		return deltaValue
	}
	if deltaValue > 0 {
		lots := math.Floor((deltaValue / price) / m.lotSize)
		return lots * m.lotSize * price
	}
	// 全清允许零股卖出，部分减仓按整手向下取整
	if float64(currentQty*price)+deltaValue <= dust {
		return deltaValue
	}
	sellLots := math.Floor((-deltaValue / price) / m.lotSize)
	return -(sellLots * m.lotSize * price)
}

func TestCustomCostModelLotSizeAndAsymmetricStampDuty(t *testing.T) {
	book := NewLedger(10000, 0, 0, 0)
	book.CostModel = ashareDemoCostModel{
		commissionRate: 0.0003,
		stampDutyRate:  0.001,
		lotSize:        100,
	}
	// 股价 12.3，预算 10000 目标全仓：最多买 800 股（9840 元），不能买零股
	out1 := book.Step(Step{
		OK:      true,
		Prices:  map[string]float64{"600519|equity": 12.3},
		Targets: map[string]float64{"600519|equity": 1.0},
	})
	pos := book.Positions["600519|equity"]
	if pos == nil || math.Abs(pos.Quantity-800) > 1e-9 {
		t.Fatalf("买入应按 100 股整手取整至 800 股：%+v", pos)
	}
	near(t, "买入手续费不含印花税", out1.Fee, 800*12.3*0.0003)
	near(t, "买入资金守恒", book.Cash+pos.Value+out1.Fee, 10000)

	// 全部清仓：卖出收取佣金 + 印花税（0.13%）
	eqBefore := book.Equity()
	out2 := book.Step(Step{
		OK:      true,
		Prices:  map[string]float64{"600519|equity": 12.3},
		Targets: map[string]float64{},
	})
	if len(book.Positions) != 0 {
		t.Fatalf("清仓后不应有持仓：%+v", book.Positions)
	}
	near(t, "卖出费用含印花税", out2.Fee, 800*12.3*0.0013)
	near(t, "卖出资金守恒", book.Cash+out2.Fee, eqBefore)
}

// TestStepDenseZeroAllocsSteadyState 验证 300 标的、40 活跃持仓稳态调仓下 StepDense 零堆分配。
func TestStepDenseZeroAllocsSteadyState(t *testing.T) {
	const numSyms = 300
	tbl := NewSlotTable(numSyms)
	book := NewLedgerWithSlots(100000, 10, 5, 3, tbl)
	book.SlippageRate = 0.0002
	book.SetDenseMode(true)

	prices := make([]DenseEntry, numSyms)
	funding := make([]DenseEntry, numSyms)
	targets := make([]DenseTarget, 40)
	for i := 0; i < numSyms; i++ {
		s := tbl.Intern(fmt.Sprintf("SYM%03d|swap", i))
		prices[i] = DenseEntry{Slot: s, Value: 10 + float64(i%50)}
		funding[i] = DenseEntry{Slot: s, Value: 0.0001}
	}
	for i := 0; i < 20; i++ {
		targets[i] = DenseTarget{Slot: uint32(i), Weight: 0.025}
		targets[20+i] = DenseTarget{Slot: uint32(20 + i), Weight: -0.025}
	}
	ds := DenseStep{
		Prices:        prices,
		Funding:       funding,
		HasFunding:    true,
		Targets:       targets,
		OK:            true,
		TrackCapacity: false,
	}
	// 预热 2 根确保全部槽位与缓冲就绪
	book.StepDense(ds)
	book.StepDense(ds)

	allocs := testing.AllocsPerRun(50, func() {
		// 小幅价格扰动触发真实调仓，同时无 unfilled / liquidated
		prices[0].Value = 10.1 + float64(int(prices[0].Value*10)%3)*0.05
		_ = book.StepDense(ds)
	})
	if allocs != 0 {
		t.Fatalf("稳态 StepDense 期望 0 allocs/op，实测 %.2f", allocs)
	}
}

// TestExternalPositionsDeletePreservesRemaining 验证外部直接删除 l.Positions 某个键后，
// syncFromPublicMapsIfNeeded 完整保留其余持仓与权益，不因原地清零槽位而抹掉剩余持仓。
func TestExternalPositionsDeletePreservesRemaining(t *testing.T) {
	book := NewLedger(100, 0, 0, 3)
	book.Step(Step{
		OK: true,
		Prices: map[string]float64{
			"A|spot": 10,
			"B|spot": 10,
			"C|spot": 10,
		},
		Targets: map[string]float64{
			"A|spot": 0.3,
			"B|spot": 0.3,
			"C|spot": 0.3,
		},
	})
	// 现金=10，A/B/C 各持仓 3 股 × 10 = 30
	delete(book.Positions, "C|spot")

	// 跳过一期仅盯市：剩余现金 10 + A(30) + B(30) = 70
	out := book.Step(Step{
		OK: false,
		Prices: map[string]float64{
			"A|spot": 10,
			"B|spot": 10,
			"C|spot": 10,
		},
	})
	near(t, "删掉一个持仓后的权益", out.EquityAfter, 70)
	if len(book.Positions) != 2 {
		t.Fatalf("期望保留 2 个持仓，实际 %d: %+v", len(book.Positions), book.Positions)
	}
	near(t, "A 持仓数量", book.Positions["A|spot"].Quantity, 3)
	near(t, "B 持仓数量", book.Positions["B|spot"].Quantity, 3)
}

// TestExternallyExpandedSlotTableMapStepSuspendedAndHold 验证 SlotTable 在外部扩充后，
// Step 仅含 Suspended/Hold/NoBuy/NoSell 键时不发生切片越界崩溃。
func TestExternallyExpandedSlotTableMapStepSuspendedAndHold(t *testing.T) {
	book := NewLedger(1000, 0, 0, 3)
	tbl := book.SlotTable()
	for i := 0; i < 64; i++ {
		tbl.Intern(fmt.Sprintf("EXT%02d|spot", i))
	}
	// 不传任何 Prices / Targets，仅传外部刚扩充的键到 Suspended/Hold/NoBuy/NoSell
	out := book.Step(Step{
		OK:        true,
		Suspended: map[string]bool{"EXT63|spot": true},
		Hold:      []string{"EXT62|spot"},
		NoBuy:     map[string]bool{"EXT61|spot": true},
		NoSell:    map[string]bool{"EXT60|spot": true},
	})
	near(t, "空仓权益不变", out.EquityAfter, 1000)
}

// TestDenseStepHoldSlotsWithoutTargetMatchesStep 验证有价场景下 DenseStep.HoldSlots 表达“在 Hold 中但不在 Targets 中”
// 真实触发 flagHold 保护原仓位不被清仓，并与 Step.Hold 逐位一致。
func TestDenseStepHoldSlotsWithoutTargetMatchesStep(t *testing.T) {
	ref := NewLedger(1000, 0, 0, 3)
	ref.Step(Step{
		OK:      true,
		Prices:  map[string]float64{"A|spot": 100, "B|spot": 100},
		Targets: map[string]float64{"A|spot": 0.5, "B|spot": 0.5},
	})
	refOut := ref.Step(Step{
		OK:      true,
		Prices:  map[string]float64{"A|spot": 120, "B|spot": 100}, // A 有价且仅在 Hold 中（不在 Targets 中）：必须保持 5 股不卖出
		Targets: map[string]float64{"B|spot": 0.4},
		Hold:    []string{"A|spot"},
	})

	tbl := NewSlotTable(4)
	sA := tbl.Intern("A|spot")
	sB := tbl.Intern("B|spot")
	got := NewLedgerWithSlots(1000, 0, 0, 3, tbl)
	got.StepDense(DenseStep{
		OK:      true,
		Prices:  []DenseEntry{{Slot: sA, Value: 100}, {Slot: sB, Value: 100}},
		Targets: []DenseTarget{{Slot: sA, Weight: 0.5}, {Slot: sB, Weight: 0.5}},
	})
	gotOut := got.StepDense(DenseStep{
		OK:        true,
		Prices:    []DenseEntry{{Slot: sA, Value: 120}, {Slot: sB, Value: 100}},
		Targets:   []DenseTarget{{Slot: sB, Weight: 0.4}},
		HoldSlots: []uint32{sA},
	})

	near(t, "HoldSlots 保持 A 数量不变", got.Positions["A|spot"].Quantity, 5)
	near(t, "HoldSlots A Qty 对齐 Step", got.Positions["A|spot"].Quantity, ref.Positions["A|spot"].Quantity)
	near(t, "HoldSlots B Qty 对齐 Step", got.Positions["B|spot"].Quantity, ref.Positions["B|spot"].Quantity)
	near(t, "HoldSlots EquityAfter", gotOut.EquityAfter, refOut.EquityAfter)
	near(t, "HoldSlots Cash", got.Cash, ref.Cash)
}

// TestDenseLedgerFixedArithmeticGolden 用手算精确期望值固定校验现货/永续、手续费、滑点、复权与资金费核算，防止新旧自比掩盖共同缺陷。
func TestDenseLedgerFixedArithmeticGolden(t *testing.T) {
	tbl := NewSlotTable(4)
	sSpot := tbl.Intern("AAA|spot")
	sSwap := tbl.Intern("BBB|swap")

	// 初始现金 10000，现货费率 10bps (0.001)，永续费率 5bps (0.0005)，滑点 2bps (0.0002)
	book := NewLedgerWithSlots(10000, 10, 5, 3, tbl)
	book.SlippageRate = 0.0002

	// 第 1 期：现货多头 0.5（复权因子基线 1.0），永续空头 -0.4，均在价格 100 成交
	out1 := book.StepDense(DenseStep{
		OK: true,
		Prices: []DenseEntry{
			{Slot: sSpot, Value: 100},
			{Slot: sSwap, Value: 100},
		},
		AdjFactors: []DenseEntry{
			{Slot: sSpot, Value: 1.0},
		},
		HasFunding: true,
		Targets: []DenseTarget{
			{Slot: sSpot, Weight: 0.5},
			{Slot: sSwap, Weight: -0.4},
		},
	})
	// 扣费后均衡权益 E 满足 E = 10000 - (0.0012*0.5*E + 0.0007*0.4*E) = 10000 / 1.00088
	wantEq1 := 10000.0 / (1.0 + 0.5*0.0012 + 0.4*0.0007)
	wantSpotVal1 := 0.5 * wantEq1
	wantSwapVal1 := -0.4 * wantEq1
	wantFee1 := wantSpotVal1*0.001 + math.Abs(wantSwapVal1)*0.0005
	wantSlip1 := (wantSpotVal1 + math.Abs(wantSwapVal1)) * 0.0002
	near(t, "第 1 期 EquityAfter", out1.EquityAfter, wantEq1)
	near(t, "第 1 期 Fee", out1.Fee, wantFee1)
	near(t, "第 1 期 Slippage", out1.Slippage, wantSlip1)
	near(t, "第 1 期 SpotQty", book.Positions["AAA|spot"].Quantity, wantSpotVal1/100)
	near(t, "第 1 期 SwapQty", book.Positions["BBB|swap"].Quantity, wantSwapVal1/100)

	// 第 2 期（跳过调仓仅盯市）：现货 1 拆 2（adj=2.0）且除权后价格 55（相当于复权涨 10%）；永续跌至 90（空头盈利 +10%）。
	// 按账本语义，第 k 期资金费基于第 k-1 期“估值后、调仓前”快照结算：第 1 期估值前空仓故第 2 期 Funding=0，同时快照第 2 期永续名义值供第 3 期结算。
	out2 := book.StepDense(DenseStep{
		OK: false,
		Prices: []DenseEntry{
			{Slot: sSpot, Value: 55},
			{Slot: sSwap, Value: 90},
		},
		AdjFactors: []DenseEntry{{Slot: sSpot, Value: 2.0}},
		Funding:    []DenseEntry{{Slot: sSwap, Value: 0.001}},
		HasFunding: true,
	})
	wantSpotPnL2 := (wantSpotVal1 / 100 * 2.0) * (55 - 50)
	wantSwapPnL2 := (wantSwapVal1 / 100) * (90 - 100)
	near(t, "第 2 期 LongPricePnL", out2.LongPricePnL, wantSpotPnL2)
	near(t, "第 2 期 ShortPricePnL", out2.ShortPricePnL, wantSwapPnL2)
	near(t, "第 2 期 Funding（第 1 期估值前无永续仓）", out2.Funding, 0)
	wantEq2 := wantEq1 + wantSpotPnL2 + wantSwapPnL2
	near(t, "第 2 期 EquityAfter", out2.EquityAfter, wantEq2)

	// 第 3 期（价格不变，跳过调仓仅结算资金费）：永续空头按第 2 期快照名义值（wantSwapVal1 * 0.9 < 0）乘正费率 +0.001 收取资金费（paid < 0，Cash 增加）
	out3 := book.StepDense(DenseStep{
		OK: false,
		Prices: []DenseEntry{
			{Slot: sSpot, Value: 55},
			{Slot: sSwap, Value: 90},
		},
		AdjFactors: []DenseEntry{{Slot: sSpot, Value: 2.0}},
		Funding:    []DenseEntry{{Slot: sSwap, Value: 0.001}},
		HasFunding: true,
	})
	wantPaid3 := (wantSwapVal1 * 0.9) * 0.001 // 负值代表净收息
	near(t, "第 3 期 Funding", out3.Funding, wantPaid3)
	near(t, "第 3 期 ShortFunding", out3.ShortFunding, wantPaid3)
	near(t, "第 3 期 EquityAfter", out3.EquityAfter, wantEq2-wantPaid3)
}
