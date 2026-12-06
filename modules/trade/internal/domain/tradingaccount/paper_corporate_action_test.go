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
	require.ErrorContains(t, err, "symbol=600000")

	// 冻结量不挡时缩股正常执行。
	shrink.Reserved = shared.MustDecimal("400")
	plan, err = PlanPaperCorporateAction(shrink)
	require.NoError(t, err)
	require.Equal(t, "500", plan.AfterTotal.String())
	require.Equal(t, "-500", plan.Delta.String())
}
