package ledger

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegAttributionExactIdentitySpotSwapReversalAndNextOpen(t *testing.T) {
	for _, nextOpen := range []bool{false, true} {
		name := "close"
		if nextOpen {
			name = "next_open"
		}
		t.Run(name, func(t *testing.T) {
			book := NewLedger(100, 10, 5, 2)
			book.SlippageRate = 0.0004

			steps := []Step{
				{
					OK:      true,
					Prices:  map[string]float64{"A|spot": 100, "B|swap": 50, "C|swap": 20},
					Targets: map[string]float64{"A|spot": 0.4, "B|swap": 0.5, "C|swap": -0.6},
					Funding: map[string]float64{"B|swap": 0.001, "C|swap": 0.001},
				},
				{
					// B 永续多转空反手，C 永续空转多反手，同时有资金费（B 多头付、C 空头收）。
					OK:      true,
					Prices:  map[string]float64{"A|spot": 110, "B|swap": 55, "C|swap": 18},
					Targets: map[string]float64{"A|spot": 0.2, "B|swap": -0.4, "C|swap": 0.5},
					Funding: map[string]float64{"B|swap": 0.002, "C|swap": 0.002},
				},
				{
					// 全部清仓。
					OK:      true,
					Prices:  map[string]float64{"A|spot": 105, "B|swap": 52, "C|swap": 21},
					Targets: map[string]float64{},
					Funding: map[string]float64{"B|swap": -0.001, "C|swap": -0.001},
				},
			}
			if nextOpen {
				steps[0].ClosePrices = map[string]float64{"A|spot": 104, "B|swap": 52, "C|swap": 19}
				steps[1].ClosePrices = map[string]float64{"A|spot": 108, "B|swap": 53, "C|swap": 19.5}
				steps[2].ClosePrices = map[string]float64{"A|spot": 106, "B|swap": 51, "C|swap": 22}
			}

			var (
				longPrice, shortPrice   float64
				longFee, shortFee       float64
				longSlip, shortSlip     float64
				longFund, shortFund     float64
				totalFee, totalSlip     float64
				totalFund               float64
				prevEquity              = 100.0
				sawShortPriceNonZero    bool
				sawShortFeeNonZero      bool
				sawShortFundingNonZero  bool
				sawLongFundingNonZero   bool
				sawTradedByKeyPopulated bool
			)
			for i, st := range steps {
				out := book.Step(st)
				// 确认 Outcome 内部归因字段未泄漏进逐期 JSON。
				raw, err := json.Marshal(out)
				require.NoError(t, err)
				var m map[string]any
				require.NoError(t, json.Unmarshal(raw, &m))
				require.NotContains(t, m, "LongPricePnL")
				require.NotContains(t, m, "TradedByKey")

				// 单期严格恒等式检查。
				require.InDelta(t, out.Fee, out.LongFee+out.ShortFee, 1e-12, "step %d fee split", i)
				require.InDelta(t, out.Slippage, out.LongSlippage+out.ShortSlippage, 1e-12, "step %d slip split", i)
				require.InDelta(t, out.Funding, out.LongFunding+out.ShortFunding, 1e-12, "step %d funding split", i)
				require.InDelta(t, out.SpotValue+out.SwapGrossValue, out.LongGrossValue+out.ShortGrossValue, 1e-12, "step %d gross exposure split", i)
				require.InDelta(t, out.SpotValue+out.SwapValue, out.LongGrossValue-out.ShortGrossValue, 1e-12, "step %d net exposure split", i)

				stepNet := (out.LongPricePnL - out.LongFee - out.LongSlippage - out.LongFunding) +
					(out.ShortPricePnL - out.ShortFee - out.ShortSlippage - out.ShortFunding)
				require.InDelta(t, out.EquityAfter-prevEquity, stepNet, 1e-9, "step %d equity delta identity", i)
				prevEquity = out.EquityAfter

				longPrice += out.LongPricePnL
				shortPrice += out.ShortPricePnL
				longFee += out.LongFee
				shortFee += out.ShortFee
				longSlip += out.LongSlippage
				shortSlip += out.ShortSlippage
				longFund += out.LongFunding
				shortFund += out.ShortFunding
				totalFee += out.Fee
				totalSlip += out.Slippage
				totalFund += out.Funding
				if math.Abs(out.ShortPricePnL) > 1e-6 {
					sawShortPriceNonZero = true
				}
				if out.ShortFee > 1e-6 {
					sawShortFeeNonZero = true
				}
				if math.Abs(out.ShortFunding) > 1e-6 {
					sawShortFundingNonZero = true
				}
				if math.Abs(out.LongFunding) > 1e-6 {
					sawLongFundingNonZero = true
				}
				if len(out.TradedByKey) > 0 {
					sawTradedByKeyPopulated = true
					sumByKey := 0.0
					for _, v := range out.TradedByKey {
						sumByKey += v
					}
					require.InDelta(t, out.Traded, sumByKey, 1e-12, "step %d TradedByKey sum", i)
				}
			}

			require.True(t, sawShortPriceNonZero)
			require.True(t, sawShortFeeNonZero)
			require.True(t, sawShortFundingNonZero)
			require.True(t, sawLongFundingNonZero)
			require.True(t, sawTradedByKeyPopulated)

			// 整段严格恒等式：多空净盈亏之和 = 期末权益 − 初始权益。
			longNet := longPrice - longFee - longSlip - longFund
			shortNet := shortPrice - shortFee - shortSlip - shortFund
			require.InDelta(t, book.Equity()-100.0, longNet+shortNet, 1e-9)
			require.InDelta(t, totalFee, longFee+shortFee, 1e-12)
			require.InDelta(t, totalSlip, longSlip+shortSlip, 1e-12)
			require.InDelta(t, totalFund, longFund+shortFund, 1e-12)
		})
	}
}

func TestLegAttributionRandomizedStressWithSplitsLimitsAndBankruptcy(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261231, 1001))
	keys := []string{"S1|spot", "S2|equity", "P1|swap", "P2|swap"}
	for seed := 0; seed < 400; seed++ {
		nextOpen := seed%2 == 1
		book := NewLedger(100, 10, 5, 2)
		book.SlippageRate = 0.0005
		if seed%3 == 0 {
			book.RebalanceThreshold = 0.05
		}
		prices := map[string]float64{"S1|spot": 100, "S2|equity": 20, "P1|swap": 50, "P2|swap": 80}
		adjs := map[string]float64{"S2|equity": 1.0}
		var longNet, shortNet float64

		for bar := 0; bar < 25; bar++ {
			stepPrices := map[string]float64{}
			var closePrices map[string]float64
			if nextOpen {
				closePrices = map[string]float64{}
			}
			stepAdj := map[string]float64{}
			noBuy := map[string]bool{}
			noSell := map[string]bool{}
			funding := map[string]float64{}

			for _, key := range keys {
				if rng.Float64() < 0.08 {
					continue // 缺价/停牌
				}
				// 偶尔给 S2|equity 除权送转。
				if key == "S2|equity" && rng.Float64() < 0.1 {
					prices[key] *= 0.5
					adjs[key] *= 2.0
				}
				stepAdj[key] = adjs[key]
				openP := math.Max(0.5, prices[key]*(0.75+rng.Float64()*0.5))
				stepPrices[key] = openP
				if nextOpen {
					closeP := math.Max(0.5, openP*(0.75+rng.Float64()*0.5))
					closePrices[key] = closeP
					prices[key] = closeP
				} else {
					prices[key] = openP
				}
				if key == "S2|equity" {
					if rng.Float64() < 0.1 {
						noBuy[key] = true
					}
					if rng.Float64() < 0.1 {
						noSell[key] = true
					}
				}
				if isSwapKey(key) {
					funding[key] = (rng.Float64() - 0.5) * 0.02
				}
			}

			targets := map[string]float64{
				"S1|spot":   rng.Float64() * 0.5,
				"S2|equity": rng.Float64() * 0.5,
				"P1|swap":   (rng.Float64() - 0.5) * 2.5,
				"P2|swap":   (rng.Float64() - 0.5) * 2.5,
			}
			prevEq := book.Equity()
			out := book.Step(Step{
				Prices:      stepPrices,
				ClosePrices: closePrices,
				AdjFactors:  stepAdj,
				NoBuy:       noBuy,
				NoSell:      noSell,
				Targets:     targets,
				OK:          rng.Float64() > 0.1,
				Funding:     funding,
			})
			require.InDelta(t, out.Fee, out.LongFee+out.ShortFee, 1e-11, "seed=%d bar=%d", seed, bar)
			require.InDelta(t, out.Slippage, out.LongSlippage+out.ShortSlippage, 1e-11, "seed=%d bar=%d", seed, bar)
			require.InDelta(t, out.Funding, out.LongFunding+out.ShortFunding, 1e-11, "seed=%d bar=%d", seed, bar)
			stepLong := out.LongPricePnL - out.LongFee - out.LongSlippage - out.LongFunding
			stepShort := out.ShortPricePnL - out.ShortFee - out.ShortSlippage - out.ShortFunding
			require.InDelta(t, out.EquityAfter-prevEq, stepLong+stepShort, 1e-7, "seed=%d bar=%d", seed, bar)
			longNet += stepLong
			shortNet += stepShort
		}
		require.InDelta(t, book.Equity()-100.0, longNet+shortNet, 1e-6, "seed=%d total identity", seed)
	}
}

func TestSplitSwapTradeNotionalAllQuadrants(t *testing.T) {
	// 同向多头加减仓。
	l, s := splitSwapTradeNotional(40, 20)
	require.InDelta(t, 20, l, 1e-12)
	require.Zero(t, s)
	l, s = splitSwapTradeNotional(40, -15)
	require.InDelta(t, 15, l, 1e-12)
	require.Zero(t, s)

	// 同向空头加减仓。
	l, s = splitSwapTradeNotional(-40, -25)
	require.Zero(t, l)
	require.InDelta(t, 25, s, 1e-12)
	l, s = splitSwapTradeNotional(-40, 10)
	require.Zero(t, l)
	require.InDelta(t, 10, s, 1e-12)

	// 多转空反手：平多 60、开空 35。
	l, s = splitSwapTradeNotional(60, -95)
	require.InDelta(t, 60, l, 1e-12)
	require.InDelta(t, 35, s, 1e-12)

	// 空转多反手：平空 50、开多 30。
	l, s = splitSwapTradeNotional(-50, 80)
	require.InDelta(t, 30, l, 1e-12)
	require.InDelta(t, 50, s, 1e-12)
}

func TestLegAttributionHandCalculatedReversalSlippageBankruptcyAndBuyScale(t *testing.T) {
	t.Run("reversal_separate_long_short_fee_and_slippage", func(t *testing.T) {
		// 费率 100 bps (1%)，滑点 50 bps (0.5%)，无价格变动，手算多空单腿费用与滑点，拦住互换或单边归集变异。
		book := NewLedger(100, 100, 100, 3)
		book.SlippageRate = 0.005

		// 第 1 期：开永续多头目标权重 0.6（无空头）。
		// 迭代后权益 adjusted = 100 / (1 + 0.6 * 0.015) = 100 / 1.009，成交多头名义 = 0.6 * adjusted。
		out1 := book.Step(Step{
			OK:      true,
			Prices:  map[string]float64{"P|swap": 100},
			Targets: map[string]float64{"P|swap": 0.6},
		})
		longOpen := 0.6 * (100.0 / 1.009)
		require.InDelta(t, longOpen*0.01, out1.LongFee, 1e-9)
		require.Zero(t, out1.ShortFee)
		require.InDelta(t, longOpen*0.005, out1.LongSlippage, 1e-9)
		require.Zero(t, out1.ShortSlippage)

		// 第 2 期：多转空反手到权重 -0.4（价格不变）：平旧多头 longOpen，开新空头 shortOpen。
		// 权益 E1 = 100 - longOpen*0.015 = adjusted。反手后权益 adjusted2 满足：
		// adjusted2 = E1 - (longOpen + 0.4*adjusted2)*0.015  => adjusted2*(1 + 0.4*0.015) = E1 - longOpen*0.015
		e1 := out1.EquityAfter
		adj2 := (e1 - longOpen*0.015) / (1 + 0.4*0.015)
		shortOpen := 0.4 * adj2
		out2 := book.Step(Step{
			OK:      true,
			Prices:  map[string]float64{"P|swap": 100},
			Targets: map[string]float64{"P|swap": -0.4},
		})
		require.InDelta(t, longOpen*0.01, out2.LongFee, 1e-7)
		require.InDelta(t, shortOpen*0.01, out2.ShortFee, 1e-7)
		require.InDelta(t, longOpen*0.005, out2.LongSlippage, 1e-7)
		require.InDelta(t, shortOpen*0.005, out2.ShortSlippage, 1e-7)
		require.InDelta(t, longOpen+shortOpen, out2.TradedByKey["P|swap"], 1e-7)
	})

	t.Run("bankruptcy_flatten_attributes_to_correct_leg", func(t *testing.T) {
		// 多头永续爆仓：爆仓平仓费用与滑点必须全部归入 LongFee / LongSlippage（Short 为 0）。
		longBook := NewLedger(100, 0, 100, 3) // 1% swap fee
		longBook.SlippageRate = 0.005         // 0.5% slippage
		longBook.Step(Step{OK: true, Prices: map[string]float64{"A|swap": 100}, Targets: map[string]float64{"A|swap": 2.0}})
		qty := longBook.Positions["A|swap"].Quantity
		// 跌到 40 触发爆仓，爆仓强平名义 = qty * 40。
		outL := longBook.Step(Step{OK: true, Prices: map[string]float64{"A|swap": 40}, Targets: map[string]float64{"A|swap": 1.0}})
		require.True(t, outL.Bankrupt)
		flatNotional := qty * 40
		require.InDelta(t, flatNotional*0.01, outL.LongFee, 1e-9)
		require.InDelta(t, flatNotional*0.005, outL.LongSlippage, 1e-9)
		require.Zero(t, outL.ShortFee)
		require.Zero(t, outL.ShortSlippage)
		require.Empty(t, outL.TradedByKey, "爆仓强平不应计入正常调仓容量 TradedByKey")

		// 空头永续爆仓：爆仓平仓费用与滑点必须全部归入 ShortFee / ShortSlippage（Long 为 0）。
		shortBook := NewLedger(100, 0, 100, 3)
		shortBook.SlippageRate = 0.005
		shortBook.Step(Step{OK: true, Prices: map[string]float64{"A|swap": 100}, Targets: map[string]float64{"A|swap": -2.0}})
		shortQty := math.Abs(shortBook.Positions["A|swap"].Quantity)
		// 涨到 160 触发空头爆仓，强平名义 = shortQty * 160。
		outS := shortBook.Step(Step{OK: true, Prices: map[string]float64{"A|swap": 160}, Targets: map[string]float64{"A|swap": -1.0}})
		require.True(t, outS.Bankrupt)
		shortFlat := shortQty * 160
		require.Zero(t, outS.LongFee)
		require.Zero(t, outS.LongSlippage)
		require.InDelta(t, shortFlat*0.01, outS.ShortFee, 1e-9)
		require.InDelta(t, shortFlat*0.005, outS.ShortSlippage, 1e-9)
		require.Empty(t, outS.TradedByKey)
	})

	t.Run("spot_buy_scale_records_actual_scaled_traded_by_key", func(t *testing.T) {
		// 现金 100，目标买入 150% 现货（受现金约束缩减）：TradedByKey 必须等于实际买入额而非目标额。
		book := NewLedger(100, 100, 0, 3) // 1% fee
		out := book.Step(Step{
			OK:      true,
			Prices:  map[string]float64{"A|spot": 10},
			Targets: map[string]float64{"A|spot": 1.5},
		})
		require.NotNil(t, out.BuyScale)
		require.Less(t, *out.BuyScale, 1.0)
		expectedBuy := 100.0 / 1.01
		require.InDelta(t, expectedBuy, out.TradedByKey["A|spot"], 1e-9)
		require.InDelta(t, out.Traded, out.TradedByKey["A|spot"], 1e-12)
	})

	t.Run("next_open_bankruptcy_and_missing_liquidation_and_spot_bankrupt_sell_excluded_from_capacity", func(t *testing.T) {
		// 1) next_open 日内爆仓（flattenBankrupt）：平仓成交不计入 TradedByKey，但费用与滑点计入对应腿。
		nextBook := NewLedger(100, 100, 100, 3)
		nextBook.SlippageRate = 0.005
		nextBook.Step(Step{
			OK:          true,
			Prices:      map[string]float64{"A|swap": 100},
			ClosePrices: map[string]float64{"A|swap": 100},
			Targets:     map[string]float64{"A|swap": 2.0},
		})
		// 次根开盘正常成交微调，收盘价跌至 40 触发日内收盘爆仓并按 ClosePrices 强平（flattenBankrupt）。
		outNext := nextBook.Step(Step{
			OK:          true,
			Prices:      map[string]float64{"A|swap": 100},
			ClosePrices: map[string]float64{"A|swap": 40},
			Targets:     map[string]float64{"A|swap": 2.0},
		})
		require.True(t, outNext.Bankrupt)
		require.Greater(t, outNext.LongFee, 0.0)
		require.Empty(t, outNext.TradedByKey, "next_open 日内爆仓 flattenBankrupt 不得计入容量 TradedByKey")

		// 2) 缺价超限强制清算（LiquidateAfter）：清算成交不计入 TradedByKey。
		liqBook := NewLedger(100, 100, 100, 2)
		liqBook.SlippageRate = 0.005
		liqBook.Step(Step{OK: true, Prices: map[string]float64{"A|spot": 100}, Targets: map[string]float64{"A|spot": 0.8}})
		liqBook.Step(Step{OK: true, Prices: map[string]float64{}, Targets: map[string]float64{"A|spot": 0.8}})
		outLiq := liqBook.Step(Step{OK: true, Prices: map[string]float64{}, Targets: map[string]float64{"A|spot": 0.8}})
		require.Equal(t, []string{"A|spot"}, outLiq.Liquidated)
		require.Greater(t, outLiq.LongFee, 0.0)
		require.Empty(t, outLiq.TradedByKey, "缺价强制清算不得计入容量 TradedByKey")

		// 3) close 模式下同时持有现货与高杠杆永续，永续巨亏触发爆仓并顺带卖出全部现货：现货强平卖出也不得计入 TradedByKey。
		mixBook := NewLedger(100, 100, 100, 3)
		mixBook.SlippageRate = 0.005
		mixBook.Step(Step{
			OK:      true,
			Prices:  map[string]float64{"S|spot": 100, "P|swap": 100},
			Targets: map[string]float64{"S|spot": 0.5, "P|swap": 3.0},
		})
		require.Contains(t, mixBook.Positions, "S|spot")
		require.Contains(t, mixBook.Positions, "P|swap")
		outMix := mixBook.Step(Step{
			OK:      true,
			Prices:  map[string]float64{"S|spot": 100, "P|swap": 60},
			Targets: map[string]float64{"S|spot": 0.5, "P|swap": 3.0},
		})
		require.True(t, outMix.Bankrupt)
		require.Empty(t, mixBook.Positions)
		require.Empty(t, outMix.TradedByKey, "爆仓时卖出全部现货与永续均不得计入容量 TradedByKey")
	})
}
