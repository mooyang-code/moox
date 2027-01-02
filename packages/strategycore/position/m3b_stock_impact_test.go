package position

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/stockrule"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// assertStockBookInvariants 检查整股记账、非负现金（Cash >= 0）与日拆账恒等式零残差。
func assertStockBookInvariants(t *testing.T, label string, book *Book, prevEquity float64, out Outcome) {
	t.Helper()
	if out.Err != nil {
		t.Fatalf("%s: unexpected Outcome.Err: %v", label, out.Err)
	}
	if math.IsNaN(book.Cash) || math.IsInf(book.Cash, 0) || book.Cash < 0 {
		t.Fatalf("%s: Cash >= 0 invariant violated: Cash=%.17g", label, book.Cash)
	}
	book.SyncPositions()
	for k, pos := range book.Positions {
		if pos == nil {
			continue
		}
		if pos.Quantity <= 0 || pos.Quantity != math.Trunc(pos.Quantity) {
			t.Fatalf("%s: fractional or non-positive stock shares on %s: Quantity=%.17g", label, k, pos.Quantity)
		}
		if pos.LockedQty < 0 || pos.LockedQty > pos.Quantity || pos.LockedQty != math.Trunc(pos.LockedQty) {
			t.Fatalf("%s: invalid LockedQty on %s: LockedQty=%.17g Quantity=%.17g", label, k, pos.LockedQty, pos.Quantity)
		}
	}
	// 拆账恒等式：EquityAfter - prevEquity == LongPricePnL + ShortPricePnL - Fee - Slippage - Funding
	lhs := out.EquityAfter - prevEquity
	rhs := out.LongPricePnL + out.ShortPricePnL - out.Fee - out.Slippage - out.Funding
	tol := 1e-8 * math.Max(math.Max(math.Abs(prevEquity), math.Abs(out.EquityAfter)), 1)
	if math.Abs(lhs-rhs) > tol {
		t.Fatalf("%s: PnL breakdown residual=%.17g > tol=%.17g (EquityAfter=%.17g prev=%.17g PricePnL=%.17g Fee=%.17g Slip=%.17g Funding=%.17g)",
			label, lhs-rhs, tol, out.EquityAfter, prevEquity, out.LongPricePnL+out.ShortPricePnL, out.Fee, out.Slippage, out.Funding)
	}
}

// TestStock200kRandomRebalancesAndExDivInvariants 执行 200,000 次跨三地股票市场随机整股调仓、除权送转/缩股、
// 缺价强平与极小零股费用封顶模拟，断言：零小数股残留、零浮点丢股、全路径 Cash >= 0、日拆账残差为 0，且 Step 与 StepSlots 逐位一致。
func TestStock200kRandomRebalancesAndExDivInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(20260801, 20260802))

	type marketFixture struct {
		market   string
		keys     []string
		lotSizes map[string]int64
		initCash float64
	}
	fixtures := []marketFixture{
		{
			market: stockrule.MarketAShare,
			keys: []string{
				"600519.XSHG|equity", // 主板 100+100
				"300750.XSHE|equity", // 创业板 100+100
				"688001.XSHG|equity", // 科创板 200+1
				"689009.XSHG|equity", // 科创板 CDR 200+1
				"830799.XBSE|equity", // 北交所 100+1
			},
			initCash: 1_000_000,
		},
		{
			market: stockrule.MarketHKEX,
			keys: []string{
				"00700.XHKG|equity",
				"00005.XHKG|equity",
				"01810.XHKG|equity",
				"02800.XHKG|equity",
			},
			lotSizes: map[string]int64{
				"00700.XHKG": 100,
				"00005.XHKG": 400,
				"01810.XHKG": 200,
				"02800.XHKG": 500,
			},
			initCash: 1_000_000,
		},
		{
			market: stockrule.MarketUSStock,
			keys: []string{
				"AAPL.XNAS|equity",
				"MSFT.XNAS|equity",
				"BRK.B.XNYS|equity",
				"NVDA.XNAS|equity",
			},
			initCash: 100_000,
		},
	}

	const totalSteps = 200_000
	const stepsPerAccount = 40
	const numAccounts = totalSteps / stepsPerAccount

	executedSteps := 0
	for acc := 0; acc < numAccounts; acc++ {
		fx := fixtures[acc%len(fixtures)]
		var impact ImpactConfig
		if acc%3 == 1 {
			impact = ImpactConfig{
				ImpactCoeff:          0.15,
				MaxImpactBps:         120,
				MaxParticipationRate: 0.10,
			}
		} else if acc%3 == 2 {
			impact = ImpactConfig{
				ImpactCoeff:  0.08,
				MaxImpactBps: 80,
			}
		}
		initCash := fx.initCash
		if acc%25 == 0 {
			// 覆盖紧资金与微小零股强平/卖出费用超名义金额的极端夹紧场景
			initCash = 10_000
		}
		cm, err := NewStockMarketCostModel(StockMarketConfig{
			Market:      fx.market,
			SlippageBps: float64(acc % 15),
			Impact:      impact,
			LotSizes:    fx.lotSizes,
		})
		if err != nil {
			t.Fatal(err)
		}

		mapBook := NewBook(initCash, 0, 0, 2)
		mapBook.CostModel = cm

		tbl := NewSlotTable(len(fx.keys))
		slotBook := NewBookWithSlots(initCash, 0, 0, 2, tbl)
		slotBook.CostModel = cm
		slotBook.SetLazyMaps(true)

		adjs := make([]float64, len(fx.keys))
		basePrices := make([]float64, len(fx.keys))
		for i, k := range fx.keys {
			tbl.Intern(k)
			adjs[i] = 1.0
			basePrices[i] = 0.07 + float64(rng.IntN(20000))/100.0
		}

		dayIdx := 1
		for stepIdx := 0; stepIdx < stepsPerAccount; stepIdx++ {
			// 半数步跨交易日，半数步同交易日多根日内 bar（覆盖 T+1 日内锁仓与次日解锁）
			if stepIdx == 0 || rng.IntN(2) == 0 {
				dayIdx++
			}
			tradingDay := fmt.Sprintf("2026-%02d-%02d", 1+(dayIdx/28)%12, 1+(dayIdx%28))
			useNextOpen := (acc+stepIdx)%5 == 0

			pricesMap := make(map[string]float64, len(fx.keys))
			var closeMap map[string]float64
			if useNextOpen {
				closeMap = make(map[string]float64, len(fx.keys))
			}
			adjMap := make(map[string]float64, len(fx.keys))
			amtMap := make(map[string]float64, len(fx.keys))
			targetsMap := make(map[string]float64, len(fx.keys))
			noBuyMap := map[string]bool{}
			noSellMap := map[string]bool{}

			var slotPrices, slotCloses, slotAdjs, slotAmts []SlotEntry
			var slotTargets []SlotTarget
			var slotNoBuy, slotNoSell []uint32

			wRemain := 1.0
			for i, k := range fx.keys {
				slot, _ := tbl.Lookup(k)
				// 随机触发缺价（用于覆盖 MissingBars -> LiquidateAfter 强平路径）
				if stepIdx > 2 && rng.IntN(18) == 0 {
					continue
				}
				// 随机触发除权除息（送转股 ratio > 1 或缩股 ratio < 1）
				if stepIdx > 0 && rng.IntN(10) == 0 {
					ratios := []float64{1.1, 1.25, 1.333, 4.0 / 3.0, 1.45, 2.0, 0.5, 0.1}
					r := ratios[rng.IntN(len(ratios))]
					adjs[i] = float64(adjs[i] * r)
					basePrices[i] = math.Max(0.02, float64(basePrices[i]/r))
				} else {
					move := 0.92 + rng.Float64()*0.16
					basePrices[i] = math.Max(0.02, math.Round(basePrices[i]*move*1000)/1000)
				}
				p := basePrices[i]
				pricesMap[k] = p
				slotPrices = append(slotPrices, SlotEntry{Slot: slot, Value: p})
				if useNextOpen {
					cp := math.Max(0.02, math.Round(p*(0.97+rng.Float64()*0.06)*1000)/1000)
					closeMap[k] = cp
					slotCloses = append(slotCloses, SlotEntry{Slot: slot, Value: cp})
				}
				adjMap[k] = adjs[i]
				slotAdjs = append(slotAdjs, SlotEntry{Slot: slot, Value: adjs[i]})

				var amt float64
				if rng.IntN(14) == 0 {
					amt = 0 // 触发 V_bar == 0 流动性守卫
				} else {
					amt = float64(5_000 + rng.IntN(5_000_000))
				}
				amtMap[k] = amt
				slotAmts = append(slotAmts, SlotEntry{Slot: slot, Value: amt})

				if rng.IntN(20) == 0 {
					noBuyMap[k] = true
					slotNoBuy = append(slotNoBuy, slot)
				} else if rng.IntN(20) == 0 {
					noSellMap[k] = true
					slotNoSell = append(slotNoSell, slot)
				}

				if rng.IntN(3) != 0 && wRemain > 0.02 {
					w := math.Min(wRemain, math.Round((0.05+rng.Float64()*0.55)*100)/100)
					if i == len(fx.keys)-1 && rng.IntN(2) == 0 {
						w = wRemain // 满仓测试扣费收敛与现金非负夹紧
					}
					targetsMap[k] = w
					slotTargets = append(slotTargets, SlotTarget{Slot: slot, Weight: w})
					wRemain = math.Max(0, wRemain-w)
				}
			}

			prevEq := mapBook.Equity()
			outMap := mapBook.Step(Step{
				Prices:      pricesMap,
				ClosePrices: closeMap,
				AdjFactors:  adjMap,
				Amounts:     amtMap,
				NoBuy:       noBuyMap,
				NoSell:      noSellMap,
				Targets:     targetsMap,
				OK:          stepIdx%17 != 16,
				TradingDay:  tradingDay,
			})
			outSlot := slotBook.StepSlots(SlotStep{
				Prices:        slotPrices,
				ClosePrices:   slotCloses,
				HasClose:      useNextOpen,
				AdjFactors:    slotAdjs,
				Amounts:       slotAmts,
				NoBuySlots:    slotNoBuy,
				NoSellSlots:   slotNoSell,
				Targets:       slotTargets,
				OK:            stepIdx%17 != 16,
				TrackCapacity: true,
				TradingDay:    tradingDay,
			})

			assertStockBookInvariants(t, fmt.Sprintf("acc=%d step=%d", acc, stepIdx), mapBook, prevEq, outMap)
			if math.Float64bits(outMap.EquityAfter) != math.Float64bits(outSlot.EquityAfter) ||
				math.Float64bits(mapBook.Cash) != math.Float64bits(slotBook.Cash) ||
				math.Float64bits(outMap.Fee) != math.Float64bits(outSlot.Fee) ||
				math.Float64bits(outMap.Slippage) != math.Float64bits(outSlot.Slippage) {
				t.Fatalf("acc=%d step=%d Step vs StepSlots mismatch: map=(eq=%.17g cash=%.17g fee=%.17g slip=%.17g) slot=(eq=%.17g cash=%.17g fee=%.17g slip=%.17g)",
					acc, stepIdx, outMap.EquityAfter, mapBook.Cash, outMap.Fee, outMap.Slippage,
					outSlot.EquityAfter, slotBook.Cash, outSlot.Fee, outSlot.Slippage)
			}
			executedSteps++
		}
		slotBook.SetLazyMaps(false)
		if !reflect.DeepEqual(mapBook.Positions, slotBook.Positions) {
			t.Fatalf("acc=%d final Positions mismatch between Step and StepSlots", acc)
		}
	}
	if executedSteps != totalSteps {
		t.Fatalf("expected %d steps, ran %d", totalSteps, executedSteps)
	}
}

func TestStockExDivCashInLieuAndThreePathTinyOddLotSellClamping(t *testing.T) {
	cm, err := NewStockMarketCostModel(StockMarketConfig{
		Market:      stockrule.MarketAShare,
		SlippageBps: 10,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 除权送转零头折现：持 100 股 @ 10.00，10 送 3.33（adj 1.0 -> 1.333），新价 7.80 -> 整股 133 股 + 0.3*exPrice 折现进 Cash
	book := NewBook(2000, 0, 0, 2)
	book.CostModel = cm
	out1 := book.Step(Step{
		OK:         true,
		TradingDay: "2026-03-02",
		Prices:     map[string]float64{"600519.XSHG|equity": 10.0},
		AdjFactors: map[string]float64{"600519.XSHG|equity": 1.0},
		Targets:    map[string]float64{"600519.XSHG|equity": 0.55}, // 买 100 股 = 1000 元
	})
	assertStockBookInvariants(t, "buy-100", book, 2000, out1)
	if got := book.Positions["600519.XSHG|equity"].Quantity; got != 100 {
		t.Fatalf("expected 100 shares, got %v", got)
	}

	prevEq := book.Equity()
	cashBeforeEx := book.Cash
	out2 := book.Step(Step{
		OK:         true,
		TradingDay: "2026-03-03",
		Prices:     map[string]float64{"600519.XSHG|equity": 7.80},
		AdjFactors: map[string]float64{"600519.XSHG|equity": 1.333},
		Targets:    map[string]float64{"600519.XSHG|equity": 0.55},
		Hold:       []string{"600519.XSHG|equity"},
	})
	assertStockBookInvariants(t, "exdiv-133", book, prevEq, out2)
	if got := book.Positions["600519.XSHG|equity"].Quantity; got != 133 {
		t.Fatalf("expected exact integer 133 shares after ex-div, got %.17g", got)
	}
	wantCashInLieu := float64(0.3 * float64(10.0/1.333))
	if math.Abs((book.Cash-cashBeforeEx)-wantCashInLieu) > 1e-9 {
		t.Fatalf("cash-in-lieu mismatch: got %.12f, want %.12f", book.Cash-cashBeforeEx, wantCashInLieu)
	}

	// 2. 边界浮点除权 300 * (4/3) = 399.99999999999994 -> floor(exactQty+1e-9)=400 股，0 负余量
	bExact := NewBook(5000, 0, 0, 2)
	bExact.CostModel = cm
	bExact.Step(Step{
		OK:         true,
		TradingDay: "2026-03-02",
		Prices:     map[string]float64{"600519.XSHG|equity": 12.0},
		AdjFactors: map[string]float64{"600519.XSHG|equity": 3.0},
		Targets:    map[string]float64{"600519.XSHG|equity": 0.75}, // 3750 / 12 = 312 -> 300 股
	})
	prevEqExact := bExact.Equity()
	outExact := bExact.Step(Step{
		OK:         true,
		TradingDay: "2026-03-03",
		Prices:     map[string]float64{"600519.XSHG|equity": 9.0},
		AdjFactors: map[string]float64{"600519.XSHG|equity": 4.0},
		Hold:       []string{"600519.XSHG|equity"},
	})
	assertStockBookInvariants(t, "exdiv-400-exact", bExact, prevEqExact, outExact)
	if got := bExact.Positions["600519.XSHG|equity"].Quantity; got != 400 {
		t.Fatalf("expected 400 shares on 300*(4/3), got %.17g", got)
	}

	// 3. 三类平仓/卖出路径（常规清仓、缺价强平、爆仓平仓）下微小零股（市值 2 元 < 5 元最低佣金）的费用与现金同步封顶
	// 路径 A：常规卖出 1 股 @ 2.00 CNY（总市值 2.00，未封顶佣金 > 5.00）
	bSell := NewBook(0, 0, 0, 1)
	bSell.CostModel = cm
	bSell.Positions["688001.XSHG|equity"] = &Holding{Quantity: 1, LastPrice: 2.0, Value: 2.0}
	outSell := bSell.Step(Step{
		OK:         true,
		TradingDay: "2026-03-05",
		Prices:     map[string]float64{"688001.XSHG|equity": 2.0},
		Targets:    map[string]float64{},
	})
	assertStockBookInvariants(t, "tiny-regular-sell", bSell, 2.0, outSell)
	if bSell.Cash != 0 || math.Abs((outSell.Fee+outSell.Slippage)-2.0) > 1e-12 {
		t.Fatalf("tiny regular sell should clamp fee+slip to 2.0 and keep Cash=0: Cash=%v Fee=%v Slip=%v", bSell.Cash, outSell.Fee, outSell.Slippage)
	}

	// 路径 B：缺价达到 LiquidateAfter 强平 1 股 @ 2.00 CNY
	bLiq := NewBook(0, 0, 0, 1)
	bLiq.CostModel = cm
	bLiq.Positions["688001.XSHG|equity"] = &Holding{Quantity: 1, LastPrice: 2.0, Value: 2.0}
	outLiq := bLiq.Step(Step{
		OK:         true,
		TradingDay: "2026-03-05",
		Prices:     map[string]float64{"600519.XSHG|equity": 10.0},
		Targets:    map[string]float64{},
	})
	assertStockBookInvariants(t, "tiny-forced-liquidate", bLiq, 2.0, outLiq)
	if len(outLiq.Liquidated) != 1 || bLiq.Cash != 0 || math.Abs((outLiq.Fee+outLiq.Slippage)-2.0) > 1e-12 {
		t.Fatalf("tiny forced liquidate clamping failed: Cash=%v Fee=%v Slip=%v Liq=%v", bLiq.Cash, outLiq.Fee, outLiq.Slippage, outLiq.Liquidated)
	}

	// 路径 C：flattenBankruptSlots（next_open 收盘阶段爆仓强平微小现货持仓）
	bBank := NewBook(-10, 0, 0, 1)
	bBank.CostModel = DefaultCostModel{SpotFeeRate: 0.5, SlippageRate: 0.8} // fee+slip = 130% > 100%
	bBank.Positions["TINY|spot"] = &Holding{Quantity: 1, LastPrice: 12.0, Value: 12.0}
	outBank := bBank.Step(Step{
		OK:          false,
		Prices:      map[string]float64{"TINY|spot": 12.0},
		ClosePrices: map[string]float64{"TINY|spot": 2.0}, // 收盘跌至 2.0 -> 权益 -10+2=-8 <= 0 触发 CloseFlattened
	})
	if !outBank.Bankrupt || len(outBank.CloseFlattened) != 1 {
		t.Fatalf("expected CloseFlattened bankrupt, got %+v", outBank)
	}
	if math.Abs((outBank.Fee+outBank.Slippage)-2.0) > 1e-12 || math.Abs(bBank.Cash-(-10.0)) > 1e-12 {
		t.Fatalf("flattenBankruptSlots should clamp spot sell cost to 2.0: Cash=%v Fee=%v Slip=%v", bBank.Cash, outBank.Fee, outBank.Slippage)
	}
}

func TestAShareTPlus1IntradayLockAndHKFailClosed(t *testing.T) {
	cmAShare, err := NewStockMarketCostModel(StockMarketConfig{Market: stockrule.MarketAShare})
	if err != nil {
		t.Fatal(err)
	}
	book := NewBook(100_000, 0, 0, 3)
	book.CostModel = cmAShare

	// D1 09:35 买入 200 股
	out1 := book.Step(Step{
		OK:         true,
		TradingDay: "2026-04-07",
		Prices:     map[string]float64{"600519.XSHG|equity": 100},
		Targets:    map[string]float64{"600519.XSHG|equity": 0.205},
	})
	if out1.Err != nil || book.Positions["600519.XSHG|equity"].Quantity != 200 || book.Positions["600519.XSHG|equity"].LockedQty != 200 {
		t.Fatalf("expected 200 locked shares on D1 09:35, got %+v (err=%v)", book.Positions["600519.XSHG|equity"], out1.Err)
	}

	// D1 10:30 同交易日尝试清仓 -> 必须一股不卖并标记 t_plus_1
	out2 := book.Step(Step{
		OK:         true,
		TradingDay: "2026-04-07",
		Prices:     map[string]float64{"600519.XSHG|equity": 102},
		Targets:    map[string]float64{},
	})
	if out2.Traded != 0 || book.Positions["600519.XSHG|equity"].Quantity != 200 || out2.UnfilledReasons["600519.XSHG|equity"] != "t_plus_1" {
		t.Fatalf("same-day T+1 sell must be blocked with t_plus_1: Traded=%v Pos=%+v Reasons=%v",
			out2.Traded, book.Positions["600519.XSHG|equity"], out2.UnfilledReasons)
	}

	// D2 09:35 次交易日先加买 100 股（共 300 股，其中 100 股为 D2 新锁，200 股已解锁）
	out3 := book.Step(Step{
		OK:         true,
		TradingDay: "2026-04-08",
		Prices:     map[string]float64{"600519.XSHG|equity": 100},
		Targets:    map[string]float64{"600519.XSHG|equity": 0.305},
	})
	if out3.Err != nil || book.Positions["600519.XSHG|equity"].Quantity != 300 || book.Positions["600519.XSHG|equity"].LockedQty != 100 {
		t.Fatalf("D2 add 100 should unlock old 200 and lock only new 100: %+v", book.Positions["600519.XSHG|equity"])
	}

	// D2 14:00 清仓 -> 卖出已解锁的 200 股，保留 D2 锁定的 100 股并记 t_plus_1
	out4 := book.Step(Step{
		OK:         true,
		TradingDay: "2026-04-08",
		Prices:     map[string]float64{"600519.XSHG|equity": 100},
		Targets:    map[string]float64{},
	})
	if book.Positions["600519.XSHG|equity"].Quantity != 100 || out4.UnfilledReasons["600519.XSHG|equity"] != "t_plus_1" {
		t.Fatalf("D2 partial T+1 sell expected 100 remaining locked shares: Pos=%+v Reasons=%v",
			book.Positions["600519.XSHG|equity"], out4.UnfilledReasons)
	}

	// JSON 往返保留 LockedQty / LockedDay；D3 解锁后 JSON 自动省略两个字段（与一期零差异）
	rawLocked, err := json.Marshal(book)
	if err != nil {
		t.Fatal(err)
	}
	var restored Book
	restored.CostModel = cmAShare
	if err := json.Unmarshal(rawLocked, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Positions["600519.XSHG|equity"].LockedQty != 100 || restored.Positions["600519.XSHG|equity"].LockedDay != "2026-04-08" {
		t.Fatalf("JSON roundtrip lost T+1 lock: %+v", restored.Positions["600519.XSHG|equity"])
	}
	out5 := restored.Step(Step{
		OK:         true,
		TradingDay: "2026-04-09",
		Prices:     map[string]float64{"600519.XSHG|equity": 100},
		Targets:    map[string]float64{},
	})
	if out5.Err != nil || len(restored.Positions) != 0 {
		t.Fatalf("D3 full unlock sell failed: Pos=%+v Err=%v", restored.Positions, out5.Err)
	}

	// 港股缺 lot_size 必须 fail-closed 返回 ErrMissingHKLotSize
	cmHK, err := NewStockMarketCostModel(StockMarketConfig{
		Market:   stockrule.MarketHKEX,
		LotSizes: map[string]int64{"00700.XHKG": 100},
	})
	if err != nil {
		t.Fatal(err)
	}
	hkBook := NewBook(100_000, 0, 0, 3)
	hkBook.CostModel = cmHK
	_, hkErr := hkBook.StepChecked(Step{
		OK:      true,
		Prices:  map[string]float64{"00005.XHKG|equity": 68.5},
		Targets: map[string]float64{"00005.XHKG|equity": 0.5},
	})
	if !errors.Is(hkErr, stockrule.ErrMissingHKLotSize) {
		t.Fatalf("expected ErrMissingHKLotSize for 00005.XHKG, got %v", hkErr)
	}
}

func TestSquareRootImpactSwapCrossZeroPairSyncAndFrictionMultiplier(t *testing.T) {
	// 1. 永续跨零反手：+10,000 -> -10,000（合计 Q=20,000，V_bar=80,000 -> sqrt(20000/80000)=0.5）
	// k=0.01（即 0.5*0.01 = 50 bps < s_max 100 bps），若错误按单腿 10,000 分别算 sqrt(10000/80000) 只会算 35.355 bps！
	cm := DefaultCostModel{
		SwapFeeRate:  0.0004,
		SlippageRate: 0.0002, // 2 bps
		Impact: ImpactConfig{
			ImpactCoeff:  0.01,
			MaxImpactBps: 100,
		},
	}
	swapBook := NewBook(20_000, 0, 0, 3)
	swapBook.CostModel = cm
	swapBook.Positions["BTC-USDT|swap"] = &Holding{Quantity: 100, LastPrice: 100, Value: 10_000}

	outRev := swapBook.Step(Step{
		OK:      true,
		Prices:  map[string]float64{"BTC-USDT|swap": 100},
		Amounts: map[string]float64{"BTC-USDT|swap": 80_000},
		Targets: map[string]float64{"BTC-USDT|swap": -0.5}, // 目标 ~ -10,000
	})
	combinedQ := outRev.Traded
	wantRate := 0.0002 + 0.01*math.Sqrt(combinedQ/80_000.0)
	wantSlip := float64(combinedQ * wantRate)
	if math.Abs(outRev.Slippage-wantSlip) > 1e-9 {
		t.Fatalf("swap cross-zero combined impact mismatch: got %.12f, want %.12f (combinedQ=%.4f)", outRev.Slippage, wantSlip, combinedQ)
	}

	// 2. V_bar == 0 流动性守卫：开仓/加仓拒单记 no_liquidity；已有空头跨零反手到多头时只允许平空到 0，拒绝新开多头
	outZeroLiq := swapBook.Step(Step{
		OK:      true,
		Prices:  map[string]float64{"BTC-USDT|swap": 100, "ETH-USDT|swap": 50},
		Amounts: map[string]float64{"BTC-USDT|swap": 0, "ETH-USDT|swap": 0},
		Targets: map[string]float64{"BTC-USDT|swap": 0.5, "ETH-USDT|swap": 0.5},
	})
	if outZeroLiq.UnfilledReasons["BTC-USDT|swap"] != "no_liquidity" || outZeroLiq.UnfilledReasons["ETH-USDT|swap"] != "no_liquidity" {
		t.Fatalf("expected no_liquidity on both symbols, got %v", outZeroLiq.UnfilledReasons)
	}
	if swapBook.Positions["BTC-USDT|swap"] != nil || swapBook.Positions["ETH-USDT|swap"] != nil {
		t.Fatalf("BTC cross-zero should close short to 0 and reject new long; ETH open should be rejected: %+v", swapBook.Positions)
	}

	// 3. PairGroups 两腿同步限流：A 腿被 p_max=0.10 截断至 40%（Q_cap=400 / 目标 1000），B 腿即使流动性充裕也必须同步按 40% 建仓 400
	pairCM := DefaultCostModel{
		Impact: ImpactConfig{MaxParticipationRate: 0.10},
	}
	pairBook := NewBook(2000, 0, 0, 3)
	pairBook.CostModel = pairCM
	outPair := pairBook.Step(Step{
		OK:         true,
		Prices:     map[string]float64{"A|swap": 10, "B|swap": 20},
		Amounts:    map[string]float64{"A|swap": 4000, "B|swap": 500_000}, // Q_cap(A)=400, Q_cap(B)=50,000
		Targets:    map[string]float64{"A|swap": 0.5, "B|swap": -0.5},     // 原始各 1000
		PairGroups: [][2]string{{"A|swap", "B|swap"}},
	})
	valA := pairBook.Positions["A|swap"].Value
	valB := pairBook.Positions["B|swap"].Value
	if math.Abs(valA-400) > 1e-9 || math.Abs(valB-(-400)) > 1e-9 {
		t.Fatalf("pair synchronous clamping failed: valA=%v valB=%v (must stay hedged +400/-400)", valA, valB)
	}
	if outPair.RawTradedByKey["A|swap"] < 999 || outPair.RawTradedByKey["B|swap"] < 999 {
		t.Fatalf("RawTradedByKey must record pre-cap desired notional (~1000): %v", outPair.RawTradedByKey)
	}

	// 4. ScaleCostModelFriction(1.5) 对港股（含法定印花税与四项征费）及冲击成本严格整体放大 1.5x
	hkBase, err := NewStockMarketCostModel(StockMarketConfig{
		Market:         stockrule.MarketHKEX,
		CommissionRate: ptrDecimal(quant.Must("0.0003")),
		SlippageBps:    4,
		Impact:         ImpactConfig{ImpactCoeff: 0.1, MaxImpactBps: 100, MaxParticipationRate: 0.05},
		LotSizes:       map[string]int64{"00700.XHKG": 100},
	})
	if err != nil {
		t.Fatal(err)
	}
	hkStressed, err := ScaleCostModelFriction(hkBase, 1.5)
	if err != nil {
		t.Fatal(err)
	}
	req := TradeRequest{Side: TradeBuy, Shares: 100, Price: 376.0, Notional: 37600, BarAmount: 10_000_000}
	cBase := hkBase.TradeCost(req)
	cStress := hkStressed.TradeCost(req)
	if math.Abs(cStress.Fee-1.5*cBase.Fee) > 1e-9 || math.Abs(cStress.Slippage-1.5*cBase.Slippage) > 1e-9 {
		t.Fatalf("1.5x total friction mismatch: base=%+v stressed=%+v", cBase, cStress)
	}
}

func ptrDecimal(d quant.Decimal) *quant.Decimal { return &d }

// TestSpotSwapPairRotationUnderParticipationCapZeroNakedExposure 回归验证 Claude P1-1：
// 期现配对（spot_swap）在开启单根最大参与率时，旧配对现货卖单被截断导致释放现金有限，
// 新配对的永续空腿必须同步按现货多腿的实际可用现金比例缩减（含双边手续费与随机配对比例），严禁产生裸露永续空头敞口。
func TestSpotSwapPairRotationUnderParticipationCapZeroNakedExposure(t *testing.T) {
	// 1. 精确复现案例：权益 1000，MaxParticipationRate=0.1；第 1 根持 AAA 现货+1000/永续-1000；
	// 第 2 根换仓至 BBB，AAA|spot 成交额仅 1000（只卖出 100），BBB 必须同步只开 +100 / -100，第 3 根 BBB 暴涨 50% 权益恒为 1000。
	book := NewBook(1000, 0, 0, 3)
	book.CostModel = DefaultCostModel{
		Impact: ImpactConfig{MaxParticipationRate: 0.10},
	}
	book.Step(Step{
		OK:         true,
		Prices:     map[string]float64{"AAA|spot": 10, "AAA|swap": 10},
		Amounts:    map[string]float64{"AAA|spot": 1_000_000, "AAA|swap": 1_000_000},
		Targets:    map[string]float64{"AAA|spot": 1.0, "AAA|swap": -1.0},
		PairGroups: [][2]string{{"AAA|spot", "AAA|swap"}},
	})
	outRot := book.Step(Step{
		OK:         true,
		Prices:     map[string]float64{"AAA|spot": 10, "AAA|swap": 10, "BBB|spot": 20, "BBB|swap": 20},
		Amounts:    map[string]float64{"AAA|spot": 1000, "AAA|swap": 1_000_000, "BBB|spot": 1_000_000, "BBB|swap": 1_000_000},
		Targets:    map[string]float64{"BBB|spot": 1.0, "BBB|swap": -1.0},
		PairGroups: [][2]string{{"AAA|spot", "AAA|swap"}, {"BBB|spot", "BBB|swap"}},
	})
	if math.Abs(book.Positions["AAA|spot"].Value-900) > 1e-9 || math.Abs(book.Positions["AAA|swap"].Value-(-900)) > 1e-9 {
		t.Fatalf("AAA pair unhedged: spot=%v swap=%v", book.Positions["AAA|spot"].Value, book.Positions["AAA|swap"].Value)
	}
	if math.Abs(book.Positions["BBB|spot"].Value-100) > 1e-9 || math.Abs(book.Positions["BBB|swap"].Value-(-100)) > 1e-9 {
		t.Fatalf("BBB pair unhedged: spot=%v swap=%v", book.Positions["BBB|spot"].Value, book.Positions["BBB|swap"].Value)
	}
	if outRot.UnfilledReasons["BBB|spot"] != "lot_or_cash" || outRot.UnfilledReasons["BBB|swap"] != "pair_liquidity_sync" {
		t.Fatalf("expected BBB unfilled reasons lot_or_cash + pair_liquidity_sync, got %v", outRot.UnfilledReasons)
	}
	outJump := book.Step(Step{
		OK:         false,
		Prices:     map[string]float64{"AAA|spot": 10, "AAA|swap": 10, "BBB|spot": 30, "BBB|swap": 30},
		Amounts:    map[string]float64{"AAA|spot": 1000, "AAA|swap": 1_000_000, "BBB|spot": 1_000_000, "BBB|swap": 1_000_000},
		PairGroups: [][2]string{{"AAA|spot", "AAA|swap"}, {"BBB|spot", "BBB|swap"}},
	})
	if math.Abs(outJump.EquityAfter-1000) > 1e-9 {
		t.Fatalf("BBB +50%% jump should preserve neutral equity=1000, got %.12f", outJump.EquityAfter)
	}

	// 2. 随机期现配对换仓不变量测试（500 步含双边手续费、冲击成本、不同 ratio 与随机零成交额）：每对两腿名义比偏差恒 <= 1e-6。
	rng := rand.New(rand.NewPCG(9101, 9102))
	syms := []string{"P0", "P1", "P2", "P3", "P4", "P5"}
	ratios := []float64{1.0, 0.8, 1.25, 1.5, 0.5, 1.0}
	rBook := NewBook(1_000_000, 0, 0, 3)
	rBook.CostModel = DefaultCostModel{
		SpotFeeRate:  0.0005,
		SwapFeeRate:  0.0004,
		SlippageRate: 0.0002,
		Impact: ImpactConfig{
			ImpactCoeff:          0.05,
			MaxImpactBps:         80,
			MaxParticipationRate: 0.05,
		},
	}
	prices := map[string]float64{}
	for _, sym := range syms {
		prices[sym] = 10 + float64(rng.IntN(90))
	}
	for step := 0; step < 500; step++ {
		pMap := make(map[string]float64, len(syms)*2)
		aMap := make(map[string]float64, len(syms)*2)
		tMap := make(map[string]float64, 4)
		groups := make([][2]string, 0, len(syms))
		for i, sym := range syms {
			move := 0.94 + rng.Float64()*0.12
			prices[sym] = math.Max(1.0, prices[sym]*move)
			spKey, swKey := sym+"|spot", sym+"|swap"
			pMap[spKey], pMap[swKey] = prices[sym], prices[sym]
			if rng.IntN(10) == 0 {
				aMap[spKey] = 0
			} else {
				aMap[spKey] = float64(20_000 + rng.IntN(2_000_000))
			}
			aMap[swKey] = float64(50_000 + rng.IntN(4_000_000))
			groups = append(groups, [2]string{spKey, swKey})
			_ = i
		}
		// 随机挑选 1~2 对目标（总现货权重 <= 0.95）
		idx1 := rng.IntN(len(syms))
		idx2 := (idx1 + 1 + rng.IntN(len(syms)-1)) % len(syms)
		tMap[syms[idx1]+"|spot"] = 0.45
		tMap[syms[idx1]+"|swap"] = -0.45 * ratios[idx1]
		if rng.IntN(2) == 0 {
			tMap[syms[idx2]+"|spot"] = 0.40
			tMap[syms[idx2]+"|swap"] = -0.40 * ratios[idx2]
		}
		prevEq := rBook.Equity()
		out := rBook.Step(Step{
			OK:         true,
			Prices:     pMap,
			Amounts:    aMap,
			Targets:    tMap,
			PairGroups: groups,
		})
		lhs := out.EquityAfter - prevEq
		rhs := out.LongPricePnL + out.ShortPricePnL - out.Fee - out.Slippage
		if math.Abs(lhs-rhs) > 1e-6*math.Max(prevEq, 1) {
			t.Fatalf("step=%d PnL identity drift: lhs=%v rhs=%v", step, lhs, rhs)
		}
		for i, sym := range syms {
			var spVal, swVal float64
			if p := rBook.Positions[sym+"|spot"]; p != nil {
				spVal = p.Value
			}
			if p := rBook.Positions[sym+"|swap"]; p != nil {
				swVal = p.Value
			}
			wantSwap := -spVal * ratios[i]
			tol := 1e-5 * math.Max(math.Abs(spVal), 1)
			if math.Abs(swVal-wantSwap) > tol {
				t.Fatalf("step=%d pair %s ratio=%v unhedged: spotVal=%.8f swapVal=%.8f wantSwap=%.8f",
					step, sym, ratios[i], spVal, swVal, wantSwap)
			}
		}
	}
}

// TestBoardLotGreedyTopUpContinuousConvergenceAndExtremeShareBounds 覆盖 P1-1(上界防溢出)、P2-1(整手回补)、P2-3(连续收敛)、P3-1/P3-3/P3-4。
func TestBoardLotGreedyTopUpContinuousConvergenceAndExtremeShareBounds(t *testing.T) {
	// 1. P2-1：10 万元 A 股，1 只跌停锁住 11,000 元（NoSell 造成 595.90 元现金缺口），其余 9 只各拟买 100 股 @ 99.50 元（含费 9,955.10 元/只），
	// 应按 sortKeys 顺序贪心回补买满前 8 只（600001..600008），而非比例缩放至 99 股后 9 只全部整手归零。
	cmAShare, err := NewStockMarketCostModel(StockMarketConfig{Market: stockrule.MarketAShare})
	if err != nil {
		t.Fatal(err)
	}
	bTop := NewBook(89_000, 0, 0, 3)
	bTop.CostModel = cmAShare
	bTop.Positions["600000.XSHG|equity"] = &Holding{Quantity: 100, LastPrice: 110.00, Value: 11_000}
	prices := map[string]float64{"600000.XSHG|equity": 110.00}
	targets := map[string]float64{}
	for i := 1; i <= 9; i++ {
		k := fmt.Sprintf("60000%d.XSHG|equity", i)
		prices[k] = 99.50
		targets[k] = 0.10
	}
	outTop := bTop.Step(Step{
		OK:         true,
		TradingDay: "2026-05-06",
		Prices:     prices,
		NoSell:     map[string]bool{"600000.XSHG|equity": true},
		Targets:    targets,
	})
	assertStockBookInvariants(t, "board-lot-topup", bTop, 100_000, outTop)
	boughtCount := 0
	for i := 1; i <= 9; i++ {
		k := fmt.Sprintf("60000%d.XSHG|equity", i)
		if pos := bTop.Positions[k]; pos != nil && pos.Quantity == 100 {
			boughtCount++
		}
	}
	if boughtCount != 8 {
		t.Fatalf("expected greedy sortKeys top-up to buy 8 of 9 single-lot stocks, bought %d (cash=%.2f)", boughtCount, bTop.Cash)
	}
	if outTop.UnfilledReasons["600009.XSHG|equity"] != "lot_or_cash" {
		t.Fatalf("expected 9th stock 600009.XSHG|equity to record lot_or_cash, got %v", outTop.UnfilledReasons)
	}

	// 2. P2-3：连续成本模型（3 倍永续目标 + 1% 滑点 + 不触发的 p_max=1）与默认路径收敛精度一致
	bDef := NewBook(10_000, 0, 0, 3)
	bDef.CostModel = DefaultCostModel{SlippageRate: 0.01}
	bExt := NewBook(10_000, 0, 0, 3)
	bExt.CostModel = DefaultCostModel{SlippageRate: 0.01, Impact: ImpactConfig{MaxParticipationRate: 1.0}}
	step3x := Step{
		OK:      true,
		Prices:  map[string]float64{"BTC-USDT|swap": 100},
		Amounts: map[string]float64{"BTC-USDT|swap": 1e12},
		Targets: map[string]float64{"BTC-USDT|swap": 3.0},
	}
	oDef := bDef.Step(step3x)
	oExt := bExt.Step(step3x)
	if math.Abs(oDef.SwapGrossValue-oExt.SwapGrossValue) > 1e-6 {
		t.Fatalf("extended continuous convergence diverged from default: def=%.8f ext=%.8f", oDef.SwapGrossValue, oExt.SwapGrossValue)
	}

	// 3. P3-3：2 亿股除权因子 1.1 -> 1.21（精确 2.2 亿股）不因 ULP 误差少 1 股
	bBigEx := NewBook(0, 0, 0, 3)
	bBigEx.CostModel = cmAShare
	bBigEx.Positions["601398.XSHG|equity"] = &Holding{
		Quantity:      200_000_000,
		LastPrice:     5.5,
		Value:         1_100_000_000,
		LastAdjFactor: 1.1,
	}
	outBigEx := bBigEx.Step(Step{
		OK:         true,
		TradingDay: "2026-05-07",
		Prices:     map[string]float64{"601398.XSHG|equity": 5.0},
		AdjFactors: map[string]float64{"601398.XSHG|equity": 1.21},
		Hold:       []string{"601398.XSHG|equity"},
	})
	assertStockBookInvariants(t, "200M-shares-exdiv", bBigEx, 1_100_000_000, outBigEx)
	if got := bBigEx.Positions["601398.XSHG|equity"].Quantity; got != 220_000_000 {
		t.Fatalf("expected exact 220,000,000 shares after 1.1->1.21 ex-div, got %.17g", got)
	}

	// 4. Native Auditor P1-1：超界权益（3e17 / 0.02 与 1e21 / 100）不触发 quant 溢出 panic、不静默零费用、跨架构确定性钳制在 MaxSafeStockShares
	largeCost := cmAShare.TradeCost(TradeRequest{Side: TradeBuy, Notional: 1e18, BarAmount: 1e20})
	if largeCost.Fee <= 0 {
		t.Fatalf("TradeCost at Notional=1e18 must fall back to non-zero float64 fee, got %+v", largeCost)
	}
	for _, initEq := range []float64{3e17, 1e21} {
		bHuge := NewBook(initEq, 0, 0, 3)
		bHuge.CostModel = cmAShare
		outHuge := bHuge.Step(Step{
			OK:         true,
			TradingDay: "2026-05-08",
			Prices:     map[string]float64{"601398.XSHG|equity": 0.02},
			Targets:    map[string]float64{"601398.XSHG|equity": 0.9},
		})
		assertStockBookInvariants(t, fmt.Sprintf("huge-eq-%g", initEq), bHuge, initEq, outHuge)
		if bHuge.Positions["601398.XSHG|equity"].Quantity > float64(MaxSafeStockShares) {
			t.Fatalf("shares exceeded MaxSafeStockShares: %v", bHuge.Positions["601398.XSHG|equity"].Quantity)
		}
	}

	// 5. P3-1：未知自定义 CostModel 调用 ScaleCostModelFriction 显式报错拒绝；直接传单腿缺价 PairGroups 同步拦截对向腿
	if _, err := ScaleCostModelFriction(ashareDemoCostModel{commissionRate: 0.0003}, 1.5); err == nil {
		t.Fatal("expected ScaleCostModelFriction to reject unknown custom CostModel")
	}
	bHalfPair := NewBook(1000, 0, 0, 3)
	bHalfPair.CostModel = DefaultCostModel{Impact: ImpactConfig{MaxParticipationRate: 0.5}}
	bHalfPair.Step(Step{
		OK:         true,
		Prices:     map[string]float64{"A|swap": 10}, // B|swap 缺价
		Amounts:    map[string]float64{"A|swap": 100_000},
		Targets:    map[string]float64{"A|swap": 0.5, "B|swap": -0.5},
		PairGroups: [][2]string{{"A|swap", "B|swap"}},
	})
	if len(bHalfPair.Positions) != 0 {
		t.Fatalf("missing-price partner leg in PairGroups must block tradable leg from opening naked: %+v", bHalfPair.Positions)
	}

	// 6. P1-R2-1 回归：lot.Step==1（美股/科创板）+ 平方根冲击 + 锁仓现金缺口下 O(M log(MaxSafeStockShares)) 二分回补（零挂死、跨板块等比回补）及 5.5e14 股精确取整
	if got := FloorToStockShares(5.5e14); got != 550_000_000_000_000 {
		t.Fatalf("FloorToStockShares(5.5e14) must stay exact 550_000_000_000_000, got %d", got)
	}
	cmUSImpact, err := NewStockMarketCostModel(StockMarketConfig{
		Market: stockrule.MarketUSStock,
		Impact: ImpactConfig{ImpactCoeff: 0.20, MaxImpactBps: 200},
	})
	if err != nil {
		t.Fatal(err)
	}
	bUS := NewBook(5e10, 0, 0, 3)
	bUS.CostModel = cmUSImpact
	bUS.Positions["MSFT.XNAS|equity"] = &Holding{Quantity: 5e10, LastPrice: 1.0, Value: 5e10}
	t0 := time.Now()
	outUS := bUS.Step(Step{
		OK:         true,
		TradingDay: "2026-05-08",
		Prices:     map[string]float64{"MSFT.XNAS|equity": 1.0, "AAPL.XNAS|equity": 1.0},
		Amounts:    map[string]float64{"MSFT.XNAS|equity": 1e12, "AAPL.XNAS|equity": 1e12},
		NoSell:     map[string]bool{"MSFT.XNAS|equity": true},
		Targets:    map[string]float64{"AAPL.XNAS|equity": 0.95},
	})
	if elapsed := time.Since(t0); elapsed > 50*time.Millisecond {
		t.Fatalf("lot.Step==1 binary-search top-up took %v (expected < 50ms even under -race)", elapsed)
	}
	assertStockBookInvariants(t, "usstock-step1-binary-topup", bUS, 1e11, outUS)
	if bUS.Cash > 10.0 {
		t.Fatalf("expected binary-search top-up to deploy nearly all $5e10 cash, leftover cash=%.4f", bUS.Cash)
	}

	// 跨板块混合买篮（主板 Step=100 + 科创板 Step=1）在平方根冲击现金缩减下保持等目标权重比例
	cmAShareImpact, err := NewStockMarketCostModel(StockMarketConfig{
		Market: stockrule.MarketAShare,
		Impact: ImpactConfig{ImpactCoeff: 0.25, MaxImpactBps: 300},
	})
	if err != nil {
		t.Fatal(err)
	}
	bMix := NewBook(50_000_000, 0, 0, 3)
	bMix.CostModel = cmAShareImpact
	bMix.Positions["600000.XSHG|equity"] = &Holding{Quantity: 5_000_000, LastPrice: 10.0, Value: 50_000_000}
	outMix := bMix.Step(Step{
		OK:         true,
		TradingDay: "2026-05-08",
		Prices: map[string]float64{
			"600000.XSHG|equity": 10.0,
			"600519.XSHG|equity": 100.0, // 主板 Step=100（1 手 10,000 元）
			"688001.XSHG|equity": 2.0,   // 科创板 Step=1（1 股 2 元）
		},
		Amounts: map[string]float64{
			"600000.XSHG|equity": 1e9,
			"600519.XSHG|equity": 2e8,
			"688001.XSHG|equity": 2e8,
		},
		NoSell:  map[string]bool{"600000.XSHG|equity": true},
		Targets: map[string]float64{"600519.XSHG|equity": 0.45, "688001.XSHG|equity": 0.45},
	})
	assertStockBookInvariants(t, "mixed-board-step-ratio", bMix, 100_000_000, outMix)
	valMain := bMix.Positions["600519.XSHG|equity"].Value
	valStar := bMix.Positions["688001.XSHG|equity"].Value
	if math.Abs(valMain-valStar) > 15_000 {
		t.Fatalf("mixed board top-up skewed target ratio: main=%.2f star=%.2f", valMain, valStar)
	}
}
