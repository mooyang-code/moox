package exchange

import (
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/stretchr/testify/require"
)

// 美股费用：佣金按比例、最低 1 美元；SEC 费只收卖出、向上取整到分；没有成交不收费。
func TestUSFee(t *testing.T) {
	rate := shared.MustDecimal("0.0001")
	cases := []struct {
		side     Side
		notional string
		want     string
	}{
		{SideBuy, "0", "0"},
		{SideBuy, "2450", "1"},      // 佣金 0.245，按最低 1 美元
		{SideBuy, "24500", "2.45"},  // 佣金 2.45，买入不收 SEC 费
		{SideSell, "24500", "2.96"}, // 2.45 + SEC 费 0.5047 向上取整到 0.51
		{SideSell, "100", "1.01"},   // 最低佣金 1 + SEC 费 0.00206 向上取整到 0.01
		{SideSell, "50000", "6.03"}, // 5 + 1.03（正好整分，不进位）
	}
	for _, c := range cases {
		got := USFee(c.side, shared.MustDecimal(c.notional), rate)
		require.Equal(t, c.want, got.String(), "%s %s", c.side, c.notional)
	}
	rule := RuleAt(ExchangeUSStock, MarketTypeEquity)
	require.False(t, rule.T1, "美股 T+0")
	require.True(t, rule.BoardLot)
	require.True(t, rule.QuoteGuards)
	require.Nil(t, rule.PriceTick, "固定价位，用标的自己的步长")
	require.Equal(t, "24502.45", rule.BuyCost(shared.MustDecimal("24500"), rate).String())
	price := shared.MustDecimal("123.456")
	require.Equal(t, price, rule.SnapPrice(price, SideBuy), "没有价位表时原样返回")
}
