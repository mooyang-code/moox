package tradingaccount

import (
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/stretchr/testify/require"
)

// 开盘前过夜持仓 = 当前持仓 - 当日买入 + 当日卖出：盘中清过仓也还原得出，当日新买的不算。
func TestPaperOpeningQuantityRestoresOvernightHolding(t *testing.T) {
	require.Equal(t, "1000", PaperOpeningQuantity(
		shared.MustDecimal("1000"), shared.Zero(), shared.Zero()).String())
	require.Equal(t, "1000", PaperOpeningQuantity(
		shared.MustDecimal("0"), shared.Zero(), shared.MustDecimal("1000")).String())
	require.Equal(t, "1000", PaperOpeningQuantity(
		shared.MustDecimal("1500"), shared.MustDecimal("500"), shared.Zero()).String())
}

func TestPaperCorporateActionAdjustedBefore(t *testing.T) {
	// 还没调过。
	require.False(t, PaperCorporateActionAdjustedBefore("2026-12-04", "2026-12-03", ""))
	// 同一交易日已调过。
	require.True(t, PaperCorporateActionAdjustedBefore("2026-12-04", "2026-12-03", "2026-12-04"))
	// 前收日线早于上次除权日：停牌间隙或日线接口滞后给了旧日线。
	require.True(t, PaperCorporateActionAdjustedBefore("2026-12-10", "2026-12-03", "2026-12-04"))
	// 前收日线就是上次除权日，可以接着调。
	require.False(t, PaperCorporateActionAdjustedBefore("2026-12-10", "2026-12-04", "2026-12-04"))
}

func TestPlanPaperCorporateAction(t *testing.T) {
	base := func() PaperCorporateActionInput {
		return PaperCorporateActionInput{
			InstrumentID: "600000",
			CurrentTotal: shared.MustDecimal("1000"),
			PrevClose:    shared.MustDecimal("10"),
			ExRefPrice:   shared.MustDecimal("5"),
		}
	}

	// 10 转 10：P0/P1 = 2，1000 股变 2000 股，变动量 +1000。
	plan, err := PlanPaperCorporateAction(base())
	require.NoError(t, err)
	require.True(t, plan.Adjust)
	require.Equal(t, "2000", plan.AfterTotal.String())
	require.Equal(t, "1000", plan.Delta.String())

	// 盘中已卖掉 400 股：按开盘前 1000 股算红股，调整后持仓 = 当前 600 + 1000。
	sold := base()
	sold.CurrentTotal, sold.TodaySold = shared.MustDecimal("600"), shared.MustDecimal("400")
	plan, err = PlanPaperCorporateAction(sold)
	require.NoError(t, err)
	require.Equal(t, "1600", plan.AfterTotal.String())

	// 当日除权后新买的 200 股不享红股。
	bought := base()
	bought.CurrentTotal, bought.TodayBought = shared.MustDecimal("1200"), shared.MustDecimal("200")
	plan, err = PlanPaperCorporateAction(bought)
	require.NoError(t, err)
	require.Equal(t, "2200", plan.AfterTotal.String())

	// 零股向下取整：1001 × 10 ÷ 3 = 3336.67 股，取 3336 股。
	odd := base()
	odd.CurrentTotal, odd.ExRefPrice = shared.MustDecimal("1001"), shared.MustDecimal("3")
	plan, err = PlanPaperCorporateAction(odd)
	require.NoError(t, err)
	require.Equal(t, "3336", plan.AfterTotal.String())

	// 只派现（P0 == P1）数量不变，不落表。
	flat := base()
	flat.ExRefPrice = flat.PrevClose
	plan, err = PlanPaperCorporateAction(flat)
	require.NoError(t, err)
	require.False(t, plan.Adjust)

	// 没有过夜持仓的不调整。
	empty := base()
	empty.CurrentTotal, empty.TodayBought = shared.MustDecimal("500"), shared.MustDecimal("500")
	plan, err = PlanPaperCorporateAction(empty)
	require.NoError(t, err)
	require.False(t, plan.Adjust)

	// 2 合 1 缩股且活跃卖单冻结 600 股：调整后只剩 500 股，拒绝调整。
	shrink := base()
	shrink.ExRefPrice, shrink.Reserved = shared.MustDecimal("20"), shared.MustDecimal("600")
	_, err = PlanPaperCorporateAction(shrink)
	require.ErrorIs(t, err, ErrPaperCorporateActionReserved)
	require.ErrorContains(t, err, "标的 600000 调整后持仓 500 低于活跃卖单冻结量 600")

	// 冻结量不挡时缩股正常执行。
	shrink.Reserved = shared.MustDecimal("400")
	plan, err = PlanPaperCorporateAction(shrink)
	require.NoError(t, err)
	require.Equal(t, "500", plan.AfterTotal.String())
	require.Equal(t, "-500", plan.Delta.String())
}

// 价格不是正数时报错，不能让 P0÷P1 除零崩掉。
func TestPlanPaperCorporateActionRejectsNonPositivePrice(t *testing.T) {
	for _, test := range []struct{ prevClose, exRefPrice string }{
		{"10", "0"}, {"0", "10"}, {"10", "-1"},
	} {
		_, err := PlanPaperCorporateAction(PaperCorporateActionInput{
			InstrumentID: "600000",
			CurrentTotal: shared.MustDecimal("1000"),
			PrevClose:    shared.MustDecimal(test.prevClose),
			ExRefPrice:   shared.MustDecimal(test.exRefPrice),
		})
		require.ErrorIs(t, err, ErrPaperCorporateActionPrice, "P0=%s P1=%s", test.prevClose, test.exRefPrice)
		require.ErrorContains(t, err, "标的 600000")
	}
}

// 目标该不该按除权比例放大，只看换算参考价离 P0 还是离 P1 更近。
func TestPaperCorporateActionTargetStale(t *testing.T) {
	p0, p1 := shared.MustDecimal("60.26"), shared.MustDecimal("30.13")
	// 按除权前收盘价换算的目标：要放大。
	require.True(t, PaperCorporateActionTargetStale(p0, p0, p1))
	require.True(t, PaperCorporateActionTargetStale(shared.MustDecimal("59"), p0, p1))
	// 已按除权后价格换算的目标：同一组合第二个子账户再调时不能再放大。
	require.False(t, PaperCorporateActionTargetStale(p1, p0, p1))
	require.False(t, PaperCorporateActionTargetStale(shared.MustDecimal("31"), p0, p1))
	// 正好一样近的不放大（宁可少卖，不凭猜放大目标）。
	require.False(t, PaperCorporateActionTargetStale(shared.MustDecimal("45.195"), p0, p1))
	// 参考价、除权价不可用时都不放大。
	require.False(t, PaperCorporateActionTargetStale(shared.Zero(), p0, p1))
	require.False(t, PaperCorporateActionTargetStale(p0, p0, shared.Zero()))
}

// 放大后的目标数量 = floor(原数量 × P0 ÷ P1 / step) × step。
func TestPaperCorporateActionScaledQuantity(t *testing.T) {
	step := shared.MustDecimal("0.01")
	require.Equal(t, "2000", PaperCorporateActionScaledQuantity(
		shared.MustDecimal("1000"), shared.MustDecimal("10"), shared.MustDecimal("5"), step).String())
	// 3333.333... 按步长向下取整。
	require.Equal(t, "3333.33", PaperCorporateActionScaledQuantity(
		shared.MustDecimal("1000"), shared.MustDecimal("10"), shared.MustDecimal("3"), step).String())
	// 价格不可用时返回零，由调用方当作不放大。
	require.True(t, PaperCorporateActionScaledQuantity(
		shared.MustDecimal("1000"), shared.MustDecimal("10"), shared.Zero(), step).IsZero())
}
