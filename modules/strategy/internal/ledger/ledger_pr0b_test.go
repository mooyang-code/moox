package ledger

import (
	"encoding/json"
	"math"
	"testing"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

// TestAdjFactorSplitAndDividendContinuity 验证后复权因子在 10 送 10、现金分红、跨除权日停牌、缺失/首现复权因子及 JSON 往返上的权益连续性。
func TestAdjFactorSplitAndDividendContinuity(t *testing.T) {
	t.Run("split_10_for_10_close_and_next_open", func(t *testing.T) {
		for _, mode := range []string{"close", "next_open"} {
			t.Run(mode, func(t *testing.T) {
				book := NewLedger(100, 0, 0, 3)
				if mode == "close" {
					// 第 1 日买入 A（价 20，adj=1.0），持 5 股市值 100
					out1 := book.Step(Step{
						Prices:     map[string]float64{"A|equity": 20},
						AdjFactors: map[string]float64{"A|equity": 1.0},
						Targets:    map[string]float64{"A|equity": 1.0},
						OK:         true,
					})
					if !almostEqual(out1.EquityAfter, 100, 1e-12) {
						t.Fatalf("day1 equity=%v", out1.EquityAfter)
					}
					// 第 2 日 10 送 10 除权：价腰斩至 10，adj=2.0；权益必须保持 100，不能出现 -50% 假亏损
					out2 := book.Step(Step{
						Prices:     map[string]float64{"A|equity": 10},
						AdjFactors: map[string]float64{"A|equity": 2.0},
						Targets:    map[string]float64{"A|equity": 1.0},
						OK:         true,
					})
					if !almostEqual(out2.EquityAfter, 100, 1e-12) || !almostEqual(out2.Traded, 0, 1e-12) {
						t.Fatalf("split day equity=%v traded=%v", out2.EquityAfter, out2.Traded)
					}
					if pos := book.Positions["A|equity"]; pos == nil || !almostEqual(pos.Quantity, 10, 1e-12) || pos.LastAdjFactor != 2.0 {
						t.Fatalf("split position=%+v", pos)
					}
					// 第 3 日上涨 5% 至 10.5：权益应为 105
					out3 := book.Step(Step{
						Prices:     map[string]float64{"A|equity": 10.5},
						AdjFactors: map[string]float64{"A|equity": 2.0},
						Targets:    map[string]float64{"A|equity": 1.0},
						OK:         true,
					})
					if !almostEqual(out3.EquityAfter, 105, 1e-12) {
						t.Fatalf("day3 equity=%v want 105", out3.EquityAfter)
					}
				} else {
					// next_open：第 1 日开盘买入（open=20, close=20, adj=1.0）
					out1 := book.Step(Step{
						Prices:      map[string]float64{"A|equity": 20},
						ClosePrices: map[string]float64{"A|equity": 20},
						AdjFactors:  map[string]float64{"A|equity": 1.0},
						Targets:     map[string]float64{"A|equity": 1.0},
						OK:          true,
					})
					if !almostEqual(out1.EquityAfter, 100, 1e-12) {
						t.Fatalf("day1 equity=%v", out1.EquityAfter)
					}
					// 第 2 日 10 送 10 除权：open=10, close=10.5, adj=2.0；开盘不产生假亏，日内涨 5% → 权益 105
					out2 := book.Step(Step{
						Prices:      map[string]float64{"A|equity": 10},
						ClosePrices: map[string]float64{"A|equity": 10.5},
						AdjFactors:  map[string]float64{"A|equity": 2.0},
						Targets:     map[string]float64{"A|equity": 1.0},
						OK:          true,
					})
					if !almostEqual(out2.EquityBefore, 100, 1e-12) || !almostEqual(out2.EquityAfter, 105, 1e-12) || !almostEqual(out2.Traded, 0, 1e-12) {
						t.Fatalf("next_open split out=%+v", out2)
					}
					if pos := book.Positions["A|equity"]; pos == nil || !almostEqual(pos.Quantity, 10, 1e-12) || pos.LastAdjFactor != 2.0 {
						t.Fatalf("next_open split position=%+v", pos)
					}
				}
			})
		}
	})

	t.Run("cash_dividend_reinvestment_continuity", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		book.Step(Step{
			Prices:     map[string]float64{"A|equity": 20},
			AdjFactors: map[string]float64{"A|equity": 1.0},
			Targets:    map[string]float64{"A|equity": 1.0},
			OK:         true,
		})
		// 每股派息 2 元，除息参考价 18，后复权因子由 1.0 变为 20/18
		adj := 20.0 / 18.0
		out := book.Step(Step{
			Prices:     map[string]float64{"A|equity": 18},
			AdjFactors: map[string]float64{"A|equity": adj},
			Targets:    map[string]float64{"A|equity": 1.0},
			OK:         true,
		})
		if !almostEqual(out.EquityAfter, 100, 1e-12) || !almostEqual(out.Traded, 0, 1e-12) {
			t.Fatalf("cash dividend equity=%v traded=%v", out.EquityAfter, out.Traded)
		}
		// 除息后填权回 19.8（+10%）：权益应为 110
		out2 := book.Step(Step{
			Prices:     map[string]float64{"A|equity": 19.8},
			AdjFactors: map[string]float64{"A|equity": adj},
			Targets:    map[string]float64{"A|equity": 1.0},
			OK:         true,
		})
		if !almostEqual(out2.EquityAfter, 110, 1e-12) {
			t.Fatalf("post-dividend equity=%v want 110", out2.EquityAfter)
		}
	})

	t.Run("suspended_across_split_and_json_roundtrip", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 0)
		book.Step(Step{
			Prices:     map[string]float64{"A|equity": 20},
			AdjFactors: map[string]float64{"A|equity": 1.0},
			Targets:    map[string]float64{"A|equity": 1.0},
			OK:         true,
		})
		// 第 2 日停牌（无价格），JSON 往返应保留 LastAdjFactor
		book.Step(Step{Prices: map[string]float64{}, AdjFactors: map[string]float64{}, Targets: map[string]float64{"A|equity": 1.0}, OK: true})
		raw, err := json.Marshal(book)
		if err != nil {
			t.Fatal(err)
		}
		var restored Ledger
		if err := json.Unmarshal(raw, &restored); err != nil {
			t.Fatal(err)
		}
		if restored.Positions["A|equity"].LastAdjFactor != 1.0 {
			t.Fatalf("JSON 往返丢失 LastAdjFactor：%+v", restored.Positions["A|equity"])
		}
		// 第 3 日复牌，期间已 10 送 10（adj=2.0）且涨 5%（价 10.5）：一次补齐复权并得 105
		out := restored.Step(Step{
			Prices:     map[string]float64{"A|equity": 10.5},
			AdjFactors: map[string]float64{"A|equity": 2.0},
			Targets:    map[string]float64{"A|equity": 1.0},
			OK:         true,
		})
		if !almostEqual(out.EquityAfter, 105, 1e-12) {
			t.Fatalf("resume after split equity=%v want 105", out.EquityAfter)
		}
	})

	t.Run("missing_and_late_appearing_adj_factor_no_bogus_scale", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		// 建仓时没有 adj_factor
		book.Step(Step{Prices: map[string]float64{"A|equity": 20}, Targets: map[string]float64{"A|equity": 1.0}, OK: true})
		// 下一期突然首次出现 adj_factor=2.0，且价格仍为 20：不应误乘 2
		out := book.Step(Step{
			Prices:     map[string]float64{"A|equity": 20},
			AdjFactors: map[string]float64{"A|equity": 2.0},
			Targets:    map[string]float64{"A|equity": 1.0},
			OK:         true,
		})
		if !almostEqual(out.EquityAfter, 100, 1e-12) || !almostEqual(book.Positions["A|equity"].Quantity, 5, 1e-12) {
			t.Fatalf("首次出现 adj_factor 不应误缩扩：equity=%v pos=%+v", out.EquityAfter, book.Positions["A|equity"])
		}
		// 再下一期 adj_factor 短暂缺失（0/NaN）：保留上次 2.0，权益不变
		out2 := book.Step(Step{
			Prices:     map[string]float64{"A|equity": 20},
			AdjFactors: map[string]float64{"A|equity": math.NaN()},
			Targets:    map[string]float64{"A|equity": 1.0},
			OK:         true,
		})
		if !almostEqual(out2.EquityAfter, 100, 1e-12) || book.Positions["A|equity"].LastAdjFactor != 2.0 {
			t.Fatalf("缺失 adj_factor 应保持原因子：equity=%v pos=%+v", out2.EquityAfter, book.Positions["A|equity"])
		}
	})
}

// TestPriceLimitsNoBuyAndNoSell 验证涨停不可买（可卖）、跌停不可卖（可买）、跌停锁仓触发 BuyScale 以及调仓阈值优先于涨跌停告警。
func TestPriceLimitsNoBuyAndNoSell(t *testing.T) {
	t.Run("limit_up_blocks_buy_and_add_but_allows_sell", func(t *testing.T) {
		book := NewLedger(100, 10, 0, 3)
		// 新买 A 被涨停阻断，B 正常买入 50%
		out1 := book.Step(Step{
			Prices:  map[string]float64{"A|equity": 11, "B|equity": 10},
			NoBuy:   map[string]bool{"A|equity": true},
			Targets: map[string]float64{"A|equity": 0.5, "B|equity": 0.5},
			OK:      true,
		})
		if book.Positions["A|equity"] != nil {
			t.Fatalf("涨停股不应成交买入：%+v", book.Positions["A|equity"])
		}
		if out1.UnfilledReasons["A|equity"] != "limit_up" || len(out1.Unfilled) != 1 || out1.Unfilled[0] != "A|equity" {
			t.Fatalf("应记录 limit_up 未达成：unfilled=%v reasons=%v", out1.Unfilled, out1.UnfilledReasons)
		}
		if book.Positions["B|equity"] == nil || !almostEqual(book.Positions["B|equity"].Value, 50, 0.2) {
			t.Fatalf("B 应正常买入 50%%：%+v", book.Positions["B|equity"])
		}
		// B 已持约 50%，次期涨停且目标加仓到 80%：禁止加仓，保留原持仓
		prevQty := book.Positions["B|equity"].Quantity
		out2 := book.Step(Step{
			Prices:  map[string]float64{"B|equity": 11},
			NoBuy:   map[string]bool{"B|equity": true},
			Targets: map[string]float64{"B|equity": 0.8},
			OK:      true,
		})
		if !almostEqual(book.Positions["B|equity"].Quantity, prevQty, 1e-12) || out2.UnfilledReasons["B|equity"] != "limit_up" {
			t.Fatalf("涨停不应加仓：qty=%v prev=%v reasons=%v", book.Positions["B|equity"].Quantity, prevQty, out2.UnfilledReasons)
		}
		// 次期 B 仍涨停但目标清仓（0）：涨停允许卖出！
		out3 := book.Step(Step{
			Prices:  map[string]float64{"B|equity": 12.1},
			NoBuy:   map[string]bool{"B|equity": true},
			Targets: map[string]float64{},
			OK:      true,
		})
		if book.Positions["B|equity"] != nil || len(out3.Unfilled) != 0 {
			t.Fatalf("涨停应允许卖出：pos=%+v unfilled=%v", book.Positions["B|equity"], out3.Unfilled)
		}
	})

	t.Run("limit_down_blocks_sell_and_triggers_buy_scale_but_allows_buy", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		// 先满仓 A
		book.Step(Step{
			Prices:  map[string]float64{"A|equity": 10, "B|equity": 10},
			Targets: map[string]float64{"A|equity": 1.0},
			OK:      true,
		})
		// 次期 A 跌停，目标换仓到 B（100%）：A 卖不出去，无现金买 B（BuyScale == 0），无虚假资金
		out := book.Step(Step{
			Prices:  map[string]float64{"A|equity": 9, "B|equity": 10},
			NoSell:  map[string]bool{"A|equity": true},
			Targets: map[string]float64{"B|equity": 1.0},
			OK:      true,
		})
		if book.Positions["A|equity"] == nil || !almostEqual(book.Positions["A|equity"].Value, 90, 1e-12) {
			t.Fatalf("跌停股应保留原持仓：%+v", book.Positions["A|equity"])
		}
		if book.Positions["B|equity"] != nil {
			t.Fatalf("A 跌停未释放现金，不应凭空买入 B：%+v", book.Positions["B|equity"])
		}
		if out.UnfilledReasons["A|equity"] != "limit_down" || out.BuyScale == nil || *out.BuyScale != 0 {
			t.Fatalf("应记录 limit_down 与 BuyScale=0：unfilled=%v reasons=%v buyScale=%v", out.Unfilled, out.UnfilledReasons, out.BuyScale)
		}
		// 单独现金账户在跌停时允许买入
		cashBook := NewLedger(100, 0, 0, 3)
		outBuy := cashBook.Step(Step{
			Prices:  map[string]float64{"A|equity": 9},
			NoSell:  map[string]bool{"A|equity": true},
			Targets: map[string]float64{"A|equity": 1.0},
			OK:      true,
		})
		if cashBook.Positions["A|equity"] == nil || !almostEqual(cashBook.Positions["A|equity"].Value, 100, 1e-12) || len(outBuy.Unfilled) != 0 {
			t.Fatalf("跌停应允许买入：pos=%+v out=%+v", cashBook.Positions["A|equity"], outBuy)
		}
	})

	t.Run("rebalance_threshold_suppresses_spurious_limit_up_reason", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		book.RebalanceThreshold = 0.05
		book.Step(Step{
			Prices:  map[string]float64{"A|equity": 10},
			Targets: map[string]float64{"A|equity": 0.49},
			OK:      true,
		})
		// 当前 0.49，目标 0.50，差额 2% <= 5% 调仓阈值，本来就不调仓：即使涨停也不报 limit_up
		out := book.Step(Step{
			Prices:  map[string]float64{"A|equity": 10},
			NoBuy:   map[string]bool{"A|equity": true},
			Targets: map[string]float64{"A|equity": 0.50},
			OK:      true,
		})
		if len(out.Unfilled) != 0 || len(out.UnfilledReasons) != 0 {
			t.Fatalf("落入调仓阈值内不应误报 limit_up：unfilled=%v reasons=%v", out.Unfilled, out.UnfilledReasons)
		}
	})
}

// TestNextOpenMultiBarExactAccountingAndMargin 验证 next_open 两段步进的精确价差恒等式、资金费快照、缺价计数与开收盘爆仓处理。
func TestNextOpenMultiBarExactAccountingAndMargin(t *testing.T) {
	t.Run("exact_spread_identity_with_spot_swap_slippage_funding", func(t *testing.T) {
		book := NewLedger(1.0, 5, 4, 3)
		book.SlippageRate = 0.0002 // 2 bps

		steps := []Step{
			// Bar 0: 首根无上期信号（OK=false），不调仓
			{
				Prices:      map[string]float64{"BTC|spot": 100, "ETH|swap": 50},
				ClosePrices: map[string]float64{"BTC|spot": 102, "ETH|swap": 51},
				Funding:     map[string]float64{"ETH|swap": 0.001},
				OK:          false,
			},
			// Bar 1: 执行 Bar 0 信号（现货多 0.5、永续空 -0.4），开盘 BTC=103 ETH=52，收盘 BTC=108 ETH=49
			{
				Prices:      map[string]float64{"BTC|spot": 103, "ETH|swap": 52},
				ClosePrices: map[string]float64{"BTC|spot": 108, "ETH|swap": 49},
				Funding:     map[string]float64{"ETH|swap": 0.001},
				Targets:     map[string]float64{"BTC|spot": 0.5, "ETH|swap": -0.4},
				OK:          true,
			},
			// Bar 2: 开盘结算资金费（按 Bar 1 收盘 ETH 空头快照，正费率空头收钱），再反手永续多 +0.5，现货清仓
			{
				Prices:      map[string]float64{"BTC|spot": 110, "ETH|swap": 48},
				ClosePrices: map[string]float64{"BTC|spot": 109, "ETH|swap": 52},
				Funding:     map[string]float64{"ETH|swap": 0.002},
				Targets:     map[string]float64{"ETH|swap": 0.5},
				OK:          true,
			},
			// Bar 3: 开盘结算资金费（多头付钱），然后全平
			{
				Prices:      map[string]float64{"BTC|spot": 108, "ETH|swap": 54},
				ClosePrices: map[string]float64{"BTC|spot": 107, "ETH|swap": 55},
				Funding:     map[string]float64{"ETH|swap": 0.0015},
				Targets:     map[string]float64{},
				OK:          true,
			},
		}

		// 独立核算每根的“隔夜价差 + 日内价差”总毛盈亏，必须与 NetPnL + Fee + Slippage + Funding 完全相等。
		grossSpread := 0.0
		totalFee, totalSlip, totalFunding := 0.0, 0.0, 0.0
		for i, st := range steps {
			// 隔夜价差：上根持仓 × (open - prevClose)
			for key, pos := range book.Positions {
				if openP, ok := st.Prices[key]; ok && openP > 0 {
					grossSpread += pos.Quantity * (openP - pos.LastPrice)
				}
			}
			out := book.Step(st)
			if i == 0 && (out.Traded != 0 || out.EquityAfter != 1.0) {
				t.Fatalf("bar 0 不应成交：%+v", out)
			}
			if i == 2 && out.Funding >= 0 {
				t.Fatalf("bar 2 空头遇正费率应收取资金费（Funding < 0）：%+v", out)
			}
			if i == 3 && out.Funding <= 0 {
				t.Fatalf("bar 3 多头遇正费率应支付资金费（Funding > 0）：%+v", out)
			}
			// 日内价差：本根调仓后持仓 × (close - open)
			for key, pos := range book.Positions {
				openP, hasOpen := st.Prices[key]
				closeP, hasClose := st.ClosePrices[key]
				if hasOpen && openP > 0 && hasClose && closeP > 0 {
					grossSpread += pos.Quantity * (closeP - openP)
				}
			}
			totalFee += out.Fee
			totalSlip += out.Slippage
			totalFunding += out.Funding
		}
		netPnL := book.Equity() - 1.0
		impliedGross := netPnL + totalFee + totalSlip + totalFunding
		if !almostEqual(grossSpread, impliedGross, 1e-12) {
			t.Fatalf("next_open 毛盈亏恒等式偏差：spread=%.15f implied=%.15f diff=%g", grossSpread, impliedGross, grossSpread-impliedGross)
		}
	})

	t.Run("missing_bars_not_double_counted_and_open_missing_adjusts_once_at_close", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 2)
		book.Step(Step{
			Prices:      map[string]float64{"A|equity": 20},
			ClosePrices: map[string]float64{"A|equity": 20},
			AdjFactors:  map[string]float64{"A|equity": 1.0},
			Targets:     map[string]float64{"A|equity": 1.0},
			OK:          true,
		})
		// 开收盘都缺价：MissingBars 仅加 1，不到 LiquidateAfter=2 不清算
		out1 := book.Step(Step{
			Prices:      map[string]float64{},
			ClosePrices: map[string]float64{},
			Targets:     map[string]float64{"A|equity": 1.0},
			OK:          true,
		})
		if len(out1.Liquidated) != 0 || book.Positions["A|equity"].MissingBars != 1 {
			t.Fatalf("整根缺价应累计 1 次：liq=%v pos=%+v", out1.Liquidated, book.Positions["A|equity"])
		}
		// 开盘缺价但收盘有价（且当日 10 送 10 除权 adj=2.0, close=10.5）：不增加 MissingBars，在收盘复权一次得 105
		out2 := book.Step(Step{
			Prices:      map[string]float64{},
			ClosePrices: map[string]float64{"A|equity": 10.5},
			AdjFactors:  map[string]float64{"A|equity": 2.0},
			Targets:     map[string]float64{"A|equity": 1.0},
			OK:          true,
		})
		if len(out2.Liquidated) != 0 || !almostEqual(out2.EquityAfter, 105, 1e-12) || book.Positions["A|equity"].MissingBars != 0 {
			t.Fatalf("仅开盘缺价应在收盘恢复并复权一次：out=%+v pos=%+v", out2, book.Positions["A|equity"])
		}
	})

	t.Run("bankrupt_at_open_when_skipped_never_resurrects_at_close", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		// 5x 永续多头
		book.Step(Step{
			Prices:      map[string]float64{"BTC|swap": 100},
			ClosePrices: map[string]float64{"BTC|swap": 100},
			Targets:     map[string]float64{"BTC|swap": 5.0},
			OK:          true,
		})
		// 本根 OK=false，但开盘暴跌至 75（亏 125 → 权益 -25 爆仓），收盘反弹至 120：必须在开盘立即强平，不能反弹复活！
		out := book.Step(Step{
			Prices:      map[string]float64{"BTC|swap": 75},
			ClosePrices: map[string]float64{"BTC|swap": 120},
			OK:          false,
		})
		if !out.Bankrupt || !book.Bankrupt || len(book.Positions) != 0 || !almostEqual(out.EquityAfter, -25, 1e-12) {
			t.Fatalf("开盘爆仓不应在收盘复活：out=%+v pos=%+v", out, book.Positions)
		}
	})

	t.Run("bankrupt_intraday_at_close_flattens_with_costs", func(t *testing.T) {
		book := NewLedger(100, 0, 10, 3) // 10 bps swap fee
		book.SlippageRate = 0.0005       // 5 bps slippage
		book.Step(Step{
			Prices:      map[string]float64{"BTC|swap": 100},
			ClosePrices: map[string]float64{"BTC|swap": 100},
			Targets:     map[string]float64{"BTC|swap": 5.0},
			OK:          true,
		})
		// 开盘 100 正常，收盘暴跌至 70 → 盘中爆仓按收盘价平仓并计费、滑点与换手
		out := book.Step(Step{
			Prices:      map[string]float64{"BTC|swap": 100},
			ClosePrices: map[string]float64{"BTC|swap": 70},
			OK:          false,
		})
		if !out.Bankrupt || !book.Bankrupt || len(book.Positions) != 0 {
			t.Fatalf("日内收盘爆仓应立即平仓：out=%+v pos=%+v", out, book.Positions)
		}
		if out.Traded <= 0 || out.Fee <= 0 || out.Slippage <= 0 || out.Turnover <= 0 {
			t.Fatalf("盘中爆仓平仓应完整记录成交额/费用/滑点/换手：%+v", out)
		}
		// 后续期保持空仓、权益不再变动
		eq := out.EquityAfter
		next := book.Step(Step{
			Prices:      map[string]float64{"BTC|swap": 200},
			ClosePrices: map[string]float64{"BTC|swap": 200},
			Targets:     map[string]float64{"BTC|swap": 1.0},
			OK:          true,
		})
		if next.Bankrupt || len(book.Positions) != 0 || !almostEqual(next.EquityAfter, eq, 1e-12) {
			t.Fatalf("爆仓后后续期应空仓冻结：%+v", next)
		}
	})
}

// TestBankruptClearsPriceLimitsConsistently 验证爆仓强平在 close 与 next_open 下均不受 NoSell 拦截，不遗留持仓也不误报 limit_down。
func TestBankruptClearsPriceLimitsConsistently(t *testing.T) {
	t.Run("close_mode_bankrupt_ignores_no_sell", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		book.Step(Step{
			Prices:  map[string]float64{"A|spot": 10, "BTC|swap": 100},
			Targets: map[string]float64{"A|spot": 0.5, "BTC|swap": 5.0},
			OK:      true,
		})
		// BTC 暴跌触发爆仓，同时 A 触及跌停（NoSell）：爆仓必须清光全部有价持仓且不残留 limit_down
		out := book.Step(Step{
			Prices:  map[string]float64{"A|spot": 9, "BTC|swap": 70},
			NoSell:  map[string]bool{"A|spot": true},
			Targets: map[string]float64{"A|spot": 0.5},
			OK:      true,
		})
		if !out.Bankrupt || !book.Bankrupt || len(book.Positions) != 0 || len(out.UnfilledReasons) != 0 {
			t.Fatalf("close 模式爆仓不应被 NoSell 阻断：out=%+v pos=%+v", out, book.Positions)
		}
	})

	t.Run("next_open_open_bankrupt_ok_true_flattens_at_open_ignoring_no_sell", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		book.Step(Step{
			Prices:      map[string]float64{"A|spot": 10, "BTC|swap": 100},
			ClosePrices: map[string]float64{"A|spot": 10, "BTC|swap": 100},
			Targets:     map[string]float64{"A|spot": 0.5, "BTC|swap": 5.0},
			OK:          true,
		})
		// 开盘爆仓且 OK=true、A 带 NoSell：应在开盘按 9 平掉（不拖到收盘 5），无 limit_down，CloseFlattened 为空
		out := book.Step(Step{
			Prices:      map[string]float64{"A|spot": 9, "BTC|swap": 70},
			ClosePrices: map[string]float64{"A|spot": 5, "BTC|swap": 120},
			NoSell:      map[string]bool{"A|spot": true},
			Targets:     map[string]float64{"A|spot": 0.5},
			OK:          true,
		})
		if !out.Bankrupt || len(book.Positions) != 0 || len(out.UnfilledReasons) != 0 || len(out.CloseFlattened) != 0 {
			t.Fatalf("next_open 开盘爆仓不应被 NoSell 阻断或拖到收盘：out=%+v pos=%+v", out, book.Positions)
		}
		// 开盘权益：现金 50 + A(5*9=45) + BTC 盈亏(5*(70-100)=-150) = -55，开盘平完后收盘权益保持 -55
		if !almostEqual(out.EquityAfter, -55, 1e-12) {
			t.Fatalf("开盘平仓后权益应锁在 -55（未按收盘 5 计）：got=%v", out.EquityAfter)
		}
	})
}

// TestNextOpenCloseFlattenedTracking 验证 CloseFlattened 精确标记在收盘阶段爆仓强平的持仓，不含同根开盘正常平掉的持仓。
func TestNextOpenCloseFlattenedTracking(t *testing.T) {
	t.Run("same_bar_normal_open_close_and_intraday_close_bankrupt", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		book.Step(Step{
			Prices:      map[string]float64{"A|spot": 10, "BTC|swap": 100},
			ClosePrices: map[string]float64{"A|spot": 10, "BTC|swap": 100},
			Targets:     map[string]float64{"A|spot": 0.5, "BTC|swap": 5.0},
			OK:          true,
		})
		// 开盘正常清仓 A（目标只留 BTC 5x），日内 BTC 暴跌至 60 触发盘中收盘爆仓
		out := book.Step(Step{
			Prices:      map[string]float64{"A|spot": 10, "BTC|swap": 100},
			ClosePrices: map[string]float64{"A|spot": 3, "BTC|swap": 60},
			Targets:     map[string]float64{"BTC|swap": 5.0},
			OK:          true,
		})
		if !out.Bankrupt || len(out.CloseFlattened) != 1 || out.CloseFlattened[0] != "BTC|swap" {
			t.Fatalf("CloseFlattened 应只含收盘强平的 BTC|swap（不含开盘正常平掉的 A|spot）：%+v", out.CloseFlattened)
		}
	})

	t.Run("open_bankrupt_missing_open_flattened_at_close_and_prior_bankrupt_resume", func(t *testing.T) {
		book := NewLedger(100, 0, 0, 3)
		book.Step(Step{
			Prices:      map[string]float64{"A|spot": 10, "B|spot": 10, "BTC|swap": 100},
			ClosePrices: map[string]float64{"A|spot": 10, "B|spot": 10, "BTC|swap": 100},
			Targets:     map[string]float64{"A|spot": 0.2, "B|spot": 0.2, "BTC|swap": 5.0},
			OK:          true,
		})
		// 开盘 BTC 暴跌至 60 爆仓；A 开盘缺价、收盘有价(8)在收盘强平；B 开收盘都缺价留待下一根
		out1 := book.Step(Step{
			Prices:      map[string]float64{"BTC|swap": 60},
			ClosePrices: map[string]float64{"A|spot": 8, "BTC|swap": 60},
			OK:          true,
		})
		if !out1.Bankrupt || len(out1.CloseFlattened) != 1 || out1.CloseFlattened[0] != "A|spot" {
			t.Fatalf("开盘爆仓时缺开盘价的 A 应在收盘强平并记入 CloseFlattened：%+v", out1.CloseFlattened)
		}
		// 下一根已处于爆仓态（outcome.Bankrupt=false），B 开盘缺价、收盘恢复有价(7)在收盘强平
		out2 := book.Step(Step{
			Prices:      map[string]float64{},
			ClosePrices: map[string]float64{"B|spot": 7},
			OK:          false,
		})
		if out2.Bankrupt || len(out2.CloseFlattened) != 1 || out2.CloseFlattened[0] != "B|spot" || len(book.Positions) != 0 {
			t.Fatalf("前期已爆仓时收盘恢复的 B 应记入 CloseFlattened：out=%+v pos=%+v", out2, book.Positions)
		}
	})
}
