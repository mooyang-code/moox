package exchange_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/mooyang-code/moox/packages/stockrule"
	"github.com/mooyang-code/moox/packages/strategycore/position"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// TestStockRule300kParityWithTradeExchange 执行 >= 290,000 组随机金额 + 整手股数×价格边界组合（含 100000×0.07 等二进制浮点陷阱），
// 严格核验 packages/stockrule 及 position.StockMarketCostModel 与 modules/trade/internal/exchange 在 A 股、港股、美股三地
// 定点税费结果 100% 零分差（Decimal.String 逐字符相等且 Float64 逐比特一致）。
func TestStockRule300kParityWithTradeExchange(t *testing.T) {
	rng := rand.New(rand.NewPCG(20260701, 20260702))

	type marketPair struct {
		name      string
		defRateS  shared.Decimal
		defRateQ  quant.Decimal
		minCommQ  quant.Decimal
		tradeFn   func(exchange.Side, shared.Decimal, shared.Decimal) shared.Decimal
		stockFn   func(stockrule.Side, quant.Decimal, quant.Decimal, quant.Decimal) quant.Decimal
		costModel *position.StockMarketCostModel
	}

	cmAShare, err := position.NewStockMarketCostModel(position.StockMarketConfig{Market: stockrule.MarketAShare})
	if err != nil {
		t.Fatal(err)
	}
	cmHK, err := position.NewStockMarketCostModel(position.StockMarketConfig{
		Market:   stockrule.MarketHKEX,
		LotSizes: map[string]int64{"00700.XHKG": 100},
	})
	if err != nil {
		t.Fatal(err)
	}
	cmUS, err := position.NewStockMarketCostModel(position.StockMarketConfig{Market: stockrule.MarketUSStock})
	if err != nil {
		t.Fatal(err)
	}

	markets := []marketPair{
		{
			name:      stockrule.MarketAShare,
			defRateS:  shared.MustDecimal(stockrule.DefaultAShareCommissionRate),
			defRateQ:  stockrule.DefaultCommissionRate(stockrule.MarketAShare),
			minCommQ:  stockrule.DefaultMinCommission(stockrule.MarketAShare),
			tradeFn:   exchange.AShareFee,
			stockFn:   stockrule.AShareFeeDecimal,
			costModel: cmAShare,
		},
		{
			name:      stockrule.MarketHKEX,
			defRateS:  shared.MustDecimal(stockrule.DefaultHKCommissionRate),
			defRateQ:  stockrule.DefaultCommissionRate(stockrule.MarketHKEX),
			minCommQ:  stockrule.DefaultMinCommission(stockrule.MarketHKEX),
			tradeFn:   exchange.HKFee,
			stockFn:   stockrule.HKFeeDecimal,
			costModel: cmHK,
		},
		{
			name:      stockrule.MarketUSStock,
			defRateS:  shared.MustDecimal(stockrule.DefaultUSCommissionRate),
			defRateQ:  stockrule.DefaultCommissionRate(stockrule.MarketUSStock),
			minCommQ:  stockrule.DefaultMinCommission(stockrule.MarketUSStock),
			tradeFn:   exchange.USFee,
			stockFn:   stockrule.USFeeDecimal,
			costModel: cmUS,
		},
	}

	checkDecimalFee := func(m marketPair, isSell bool, notionalStr string, rateStr string) {
		t.Helper()
		tSide := exchange.SideBuy
		sSide := stockrule.SideBuy
		if isSell {
			tSide = exchange.SideSell
			sSide = stockrule.SideSell
		}
		nS := shared.MustDecimal(notionalStr)
		nQ := quant.Must(notionalStr)
		rS := m.defRateS
		rQ := m.defRateQ
		if rateStr != "" {
			rS = shared.MustDecimal(rateStr)
			rQ = quant.Must(rateStr)
		}
		gotTrade := m.tradeFn(tSide, nS, rS).String()
		gotStock := m.stockFn(sSide, nQ, rQ, m.minCommQ).String()
		if gotTrade != gotStock {
			t.Fatalf("market=%s sell=%v notional=%s rate=%s: trade=%s != stockrule=%s",
				m.name, isSell, notionalStr, rateStr, gotTrade, gotStock)
		}
	}

	// 1. 显式边界与常见整手股数 × 价格组合（含 100000×0.07、印花税整元边界、SEC 整美分边界、0 金额）
	boundaryPrices := []string{
		"0.001", "0.007", "0.01", "0.07", "0.14", "0.25", "0.28", "0.5", "0.7",
		"1", "1.03", "7.01", "9.995", "10", "12.34", "18.81", "29.08", "48.543", "48.544",
		"68.85", "100", "376.2", "485.43", "485.44", "1000", "1688.88",
	}
	boundaryShares := []int64{0, 1, 10, 50, 100, 200, 205, 400, 500, 1000, 2000, 10000, 50000, 100000, 250000}

	totalChecks := 0
	for _, m := range markets {
		for _, isSell := range []bool{false, true} {
			checkDecimalFee(m, isSell, "0", "")
			totalChecks++
			for _, pStr := range boundaryPrices {
				pFloat, err := strconv.ParseFloat(pStr, 64)
				if err != nil {
					t.Fatal(err)
				}
				pS := shared.MustDecimal(pStr)
				for _, sh := range boundaryShares {
					notionalS := shared.MustDecimal(strconv.FormatInt(sh, 10)).Mul(pS)
					tSide := exchange.SideBuy
					pSide := position.TradeBuy
					if isSell {
						tSide = exchange.SideSell
						pSide = position.TradeSell
					}
					wantDecStr := m.tradeFn(tSide, notionalS, m.defRateS).String()
					wantFloat, _ := strconv.ParseFloat(wantDecStr, 64)

					gotCost := m.costModel.TradeCost(position.TradeRequest{
						Side:     pSide,
						Shares:   sh,
						Price:    pFloat,
						Notional: float64(float64(sh) * pFloat),
					})
					if math.Float64bits(gotCost.Fee) != math.Float64bits(wantFloat) {
						t.Fatalf("market=%s sell=%v shares=%d price=%s: TradeCost.Fee=%.17g != trade=%s (%.17g)",
							m.name, isSell, sh, pStr, gotCost.Fee, wantDecStr, wantFloat)
					}
					totalChecks++
				}
			}
		}
	}

	// 2. 300,000 组（每市场 100,000 组）随机金额、随机股数×价格与随机佣金率对拍
	ratePool := []string{"", "0", "0.00008", "0.0001", "0.00015", "0.00025", "0.0003", "0.0005", "0.0008"}
	for _, m := range markets {
		for i := 0; i < 100_000; i++ {
			isSell := (i & 1) == 1
			if i%2 == 0 {
				// 随机十进制金额（覆盖极小零股至亿级大单，0~4 位小数）
				whole := rng.Int64N(20_000_000)
				frac := rng.Int64N(10000)
				notionalStr := fmt.Sprintf("%d.%04d", whole, frac)
				rateStr := ratePool[rng.IntN(len(ratePool))]
				checkDecimalFee(m, isSell, notionalStr, rateStr)
			} else {
				// 随机整股数 × 真实分档价格（走 Shares × Price 路径直接与 trade 定点乘积对拍）
				shares := int64(1 + rng.IntN(500_000))
				cents := int64(1 + rng.IntN(2_000_000))
				scale := int64(100)
				pStr := fmt.Sprintf("%d.%02d", cents/scale, cents%scale)
				if i%6 == 1 {
					scale = 1000
					pStr = fmt.Sprintf("%d.%03d", cents/scale, cents%scale)
				}
				pFloat, _ := strconv.ParseFloat(pStr, 64)
				notionalS := shared.MustDecimal(strconv.FormatInt(shares, 10)).Mul(shared.MustDecimal(pStr))
				tSide := exchange.SideBuy
				pSide := position.TradeBuy
				if isSell {
					tSide = exchange.SideSell
					pSide = position.TradeSell
				}
				wantDecStr := m.tradeFn(tSide, notionalS, m.defRateS).String()
				wantFloat, _ := strconv.ParseFloat(wantDecStr, 64)
				gotCost := m.costModel.TradeCost(position.TradeRequest{
					Side:     pSide,
					Shares:   shares,
					Price:    pFloat,
					Notional: float64(float64(shares) * pFloat),
				})
				if math.Float64bits(gotCost.Fee) != math.Float64bits(wantFloat) {
					t.Fatalf("random#%d market=%s sell=%v shares=%d price=%s: got=%.17g != trade=%s",
						i, m.name, isSell, shares, pStr, gotCost.Fee, wantDecStr)
				}
			}
			totalChecks++
		}
	}
	if totalChecks < 290_000 {
		t.Fatalf("expected >= 290,000 fee parity checks, ran %d", totalChecks)
	}
}

// TestSellSharesParityWithTargetSellQuantity 核验 stockrule.SellShares 与 trade target.SellQuantity 在全部整手规则下完全一致。
func TestSellSharesParityWithTargetSellQuantity(t *testing.T) {
	lots := []stockquote.LotRule{
		{Minimum: 100, Step: 100}, // 沪深主板 / 创业板 / 港股 100 股手
		{Minimum: 200, Step: 1},   // 科创板 688*/689*
		{Minimum: 100, Step: 1},   // 北交所
		{Minimum: 400, Step: 400}, // 港股汇丰 400 股手
		{Minimum: 1, Step: 1},     // 美股 1 股
	}
	rng := rand.New(rand.NewPCG(77, 88))
	for _, lot := range lots {
		inst := store.InstrumentRecord{
			MarketType:           string(exchange.MarketTypeEquity),
			ExchangeQuantityStep: strconv.FormatInt(lot.Step, 10),
			MinExchangeQuantity:  strconv.FormatInt(lot.Minimum, 10),
		}
		for i := 0; i < 5000; i++ {
			sellable := int64(rng.IntN(1500))
			want := int64(rng.IntN(1600))
			gotShares, gotOdd := stockrule.SellShares(want, sellable, lot)
			wantDec, wantOdd := target.SellQuantity(
				inst,
				shared.MustDecimal(strconv.FormatInt(want, 10)),
				shared.MustDecimal(strconv.FormatInt(sellable, 10)),
			)
			if strconv.FormatInt(gotShares, 10) != wantDec.String() || gotOdd != wantOdd {
				t.Fatalf("lot=%+v want=%d sellable=%d: stockrule=(%d,%v) != trade=(%s,%v)",
					lot, want, sellable, gotShares, gotOdd, wantDec.String(), wantOdd)
			}
		}
	}
}
