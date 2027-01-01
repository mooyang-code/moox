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

func (m ashareDemoCostModel) AdjustSpotOrder(currentQty, deltaValue, price, dust float64) float64 {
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
