package stockrule

import (
	"errors"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

func TestMarketMetadataAndLots(t *testing.T) {
	for raw, want := range map[string]string{
		"ashare":  MarketAShare,
		" HKEX ":  MarketHKEX,
		"USSTOCK": MarketUSStock,
	} {
		got, err := NormalizeMarket(raw)
		if err != nil || got != want {
			t.Fatalf("NormalizeMarket(%q) = (%q, %v), want %q", raw, got, err, want)
		}
	}
	if _, err := NormalizeMarket("crypto"); !errors.Is(err, ErrUnsupportedMarket) {
		t.Fatalf("expected ErrUnsupportedMarket, got %v", err)
	}

	if c, err := CurrencyFor(MarketAShare); err != nil || c != CurrencyCNY {
		t.Fatalf("ashare currency = %q, %v", c, err)
	}
	if c, err := CurrencyFor(MarketHKEX); err != nil || c != CurrencyHKD {
		t.Fatalf("hkex currency = %q, %v", c, err)
	}
	if c, err := CurrencyFor(MarketUSStock); err != nil || c != CurrencyUSD {
		t.Fatalf("usstock currency = %q, %v", c, err)
	}
	if !IsT1(MarketAShare) || IsT1(MarketHKEX) || IsT1(MarketUSStock) {
		t.Fatal("IsT1 mismatch")
	}

	// 北京时间 2026-05-12 01:30 -> UTC 2026-05-11 17:30，T1Since 应为北京时间 2026-05-12 00:00 = UTC 2026-05-11 16:00
	ts := time.Date(2026, 5, 11, 17, 30, 0, 0, time.UTC)
	wantSince := time.Date(2026, 5, 11, 16, 0, 0, 0, time.UTC)
	if got := T1Since(ts); !got.Equal(wantSince) {
		t.Fatalf("T1Since(%v) = %v, want %v", ts, got, wantSince)
	}

	// A 股各板块整手规则（含科创板 688*/689* 200+1、北交所 100+1、主板/创业板 100+100）
	lotCases := []struct {
		id   string
		want stockquote.LotRule
	}{
		{"600519.XSHG", stockquote.LotRule{Minimum: 100, Step: 100}},
		{"000001.XSHE", stockquote.LotRule{Minimum: 100, Step: 100}},
		{"300750.XSHE", stockquote.LotRule{Minimum: 100, Step: 100}},
		{"688001.XSHG", stockquote.LotRule{Minimum: 200, Step: 1}},
		{"689009.XSHG", stockquote.LotRule{Minimum: 200, Step: 1}},
		{"830799.XBSE", stockquote.LotRule{Minimum: 100, Step: 1}},
	}
	for _, tc := range lotCases {
		got, err := LotForAShare(tc.id)
		if err != nil || got != tc.want {
			t.Fatalf("LotForAShare(%s) = (%+v, %v), want %+v", tc.id, got, err, tc.want)
		}
	}

	// 港股整手：缺 lot_size 必须直接报错拒绝，绝不猜测 100
	if _, err := LotForHK("00700.XHKG", 0); !errors.Is(err, ErrMissingHKLotSize) {
		t.Fatalf("expected ErrMissingHKLotSize, got %v", err)
	}
	if hkLot, err := LotForHK("00005.XHKG", 400); err != nil || hkLot != (stockquote.LotRule{Minimum: 400, Step: 400}) {
		t.Fatalf("LotForHK(00005.XHKG, 400) = (%+v, %v)", hkLot, err)
	}

	// 美股 1 股整股
	if usLot, err := LotForUS("BRK.B.XNYS"); err != nil || usLot != (stockquote.LotRule{Minimum: 1, Step: 1}) {
		t.Fatalf("LotForUS(BRK.B.XNYS) = (%+v, %v)", usLot, err)
	}
}

func TestBuySharesAndSellSharesRules(t *testing.T) {
	mainLot := stockquote.LotRule{Minimum: 100, Step: 100}
	starLot := stockquote.LotRule{Minimum: 200, Step: 1}

	if got := BuyShares(99, mainLot); got != 0 {
		t.Fatalf("BuyShares(99, main) = %d, want 0", got)
	}
	if got := BuyShares(259, mainLot); got != 200 {
		t.Fatalf("BuyShares(259, main) = %d, want 200", got)
	}
	if got := BuyShares(199, starLot); got != 0 {
		t.Fatalf("BuyShares(199, star) = %d, want 0", got)
	}
	if got := BuyShares(205, starLot); got != 205 {
		t.Fatalf("BuyShares(205, star) = %d, want 205", got)
	}

	// 零股全清与带零头全清
	if sh, odd := SellShares(50, 50, mainLot); sh != 50 || !odd {
		t.Fatalf("SellShares(50, 50, main) = (%d, %v), want (50, true)", sh, odd)
	}
	if sh, odd := SellShares(200, 150, mainLot); sh != 150 || !odd {
		t.Fatalf("SellShares(200, 150, main) = (%d, %v), want (150, true)", sh, odd)
	}
	// 部分减仓按 step 向下取整，低于 minimum 返回 0
	if sh, odd := SellShares(50, 150, mainLot); sh != 0 || odd {
		t.Fatalf("SellShares(50, 150, main) = (%d, %v), want (0, false)", sh, odd)
	}
	if sh, odd := SellShares(140, 250, mainLot); sh != 100 || odd {
		t.Fatalf("SellShares(140, 250, main) = (%d, %v), want (100, false)", sh, odd)
	}
	// 科创板持 300 股部分减仓：想卖 100 股 < 200 返回 0；想卖 205 股返回 205；全清 150 股零股返回 150
	if sh, odd := SellShares(100, 300, starLot); sh != 0 || odd {
		t.Fatalf("SellShares(100, 300, star) = (%d, %v), want (0, false)", sh, odd)
	}
	if sh, odd := SellShares(205, 300, starLot); sh != 205 || odd {
		t.Fatalf("SellShares(205, 300, star) = (%d, %v), want (205, false)", sh, odd)
	}
	if sh, odd := SellShares(150, 150, starLot); sh != 150 || !odd {
		t.Fatalf("SellShares(150, 150, star) = (%d, %v), want (150, true)", sh, odd)
	}
}

func TestNotionalDecimalEliminatesFloatBoundaryStampError(t *testing.T) {
	// float64(100000 * 0.07) == 7000.000000000001；若直接用 float64 乘积做 ceil(notional*0.001) 会多算 1 港元（8 而非 7）！
	rawFloat := float64(100000) * 0.07
	if rawFloat <= 7000 {
		t.Fatalf("expected IEEE-754 100000*0.07 > 7000, got %.17f", rawFloat)
	}
	notional, err := NotionalDecimal(100000, 0.07, rawFloat)
	if err != nil {
		t.Fatal(err)
	}
	if notional.String() != "7000" {
		t.Fatalf("NotionalDecimal(100000, 0.07) = %s, want 7000", notional.String())
	}
	if duty := HKStampDutyDecimal(notional).String(); duty != "7" {
		t.Fatalf("HKStampDutyDecimal(7000) = %s, want 7", duty)
	}

	// 美股 50,000 股 × 1.00 = 50,000 USD -> SEC 费 50000 * 0.0000206 = 1.03（精确整美分不进位）
	usNotional, err := NotionalDecimal(50000, 1.0, 50000)
	if err != nil {
		t.Fatal(err)
	}
	usFee := USFeeDecimal(SideSell, usNotional, DefaultCommissionRate(MarketUSStock), DefaultMinCommission(MarketUSStock))
	if usFee.String() != "6.03" {
		t.Fatalf("USFeeDecimal(sell, 50000) = %s, want 6.03", usFee.String())
	}

	// 港交所价位表全档位检查
	for price, want := range map[string]string{
		"0.137": "0.001", "0.25": "0.001", "0.251": "0.005", "0.5": "0.005", "10": "0.005",
		"10.01": "0.01", "20": "0.01", "50": "0.02", "100": "0.05", "200": "0.1",
		"500": "0.2", "1000": "0.5", "2000": "1", "5000": "2", "6000": "5",
	} {
		if got := HKPriceTick(quant.Must(price)).String(); got != want {
			t.Fatalf("HKPriceTick(%s) = %s, want %s", price, got, want)
		}
	}
}
