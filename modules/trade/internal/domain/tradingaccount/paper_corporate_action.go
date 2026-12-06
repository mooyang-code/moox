package tradingaccount

import (
	"errors"
	"fmt"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

// ErrPaperCorporateActionReserved 表示反向拆股/缩股会导致持仓余额低于活跃卖单冻结量，暂不调整。
var ErrPaperCorporateActionReserved = errors.New("模拟盘除权除息缩股受活跃卖单冻结限制")

// paperEquityShareStep 是股票持仓的最小单位：除权除息后的股数按整股向下取整。
var paperEquityShareStep = shared.MustDecimal("1")

// PaperOpeningQuantity 还原股票在某个交易日开盘前的过夜持仓：开盘前持仓 = 当前持仓 - 当日买入 + 当日卖出。
// 盘中已部分卖出甚至清仓的股票也能还原出开盘前应享除权红利的股数，当日除权后新买的股数则自动排除。
func PaperOpeningQuantity(currentTotal, todayBought, todaySold shared.Decimal) shared.Decimal {
	return currentTotal.Sub(todayBought).Add(todaySold)
}

// PaperCorporateActionAdjustedBefore 判断这次除权除息调整该不该做：已落表的最大已调交易日为 lastTradeDate 时，
// 同日已调（TradeDate <= lastTradeDate）或前收日线早于上次除权日（PrevCloseDate < lastTradeDate，
// 停牌间隙或日线接口滞后返回了上次除权前的旧日线）都算做过，不再重复调整。
func PaperCorporateActionAdjustedBefore(tradeDate, prevCloseDate, lastTradeDate string) bool {
	if lastTradeDate == "" {
		return false
	}
	return tradeDate <= lastTradeDate || prevCloseDate < lastTradeDate
}

// PaperCorporateActionInput 是一只股票除权除息持仓调整的算账输入。InstrumentID 只用于报错时指明标的。
type PaperCorporateActionInput struct {
	InstrumentID string
	// CurrentTotal 是当前持仓总量，Reserved 是其中被活跃卖单冻结的量。
	CurrentTotal shared.Decimal
	Reserved     shared.Decimal
	TodayBought  shared.Decimal
	TodaySold    shared.Decimal
	// PrevClose 是除权前一个交易日的不复权收盘价 P0，ExRefPrice 是除权参考价 P1，两者都必须为正。
	PrevClose  shared.Decimal
	ExRefPrice shared.Decimal
}

// PaperCorporateActionPlan 是除权除息调整的算账结果；Adjust 为假表示数量没有变化，不落表也不改余额。
type PaperCorporateActionPlan struct {
	Adjust bool
	// AfterTotal 是调整后的持仓总量，Delta 是实际生效的变动量。
	AfterTotal shared.Decimal
	Delta      shared.Decimal
}

// PlanPaperCorporateAction 按开盘前过夜持仓算一只股票的除权除息调整量：
// 调整后股数 = floor(开盘前持仓 × P0 ÷ P1)，变动量 delta 为零时不调整；
// 缩股（delta 为负）时严守 afterTotal >= 活跃卖单冻结量，避免产生负余额或卖不出的冻结量。
func PlanPaperCorporateAction(in PaperCorporateActionInput) (PaperCorporateActionPlan, error) {
	opening := PaperOpeningQuantity(in.CurrentTotal, in.TodayBought, in.TodaySold)
	if opening.Cmp(shared.Zero()) <= 0 {
		return PaperCorporateActionPlan{}, nil
	}
	adjustedOpening := shared.FloorToStep(opening.Mul(in.PrevClose).Div(in.ExRefPrice), paperEquityShareStep)
	delta := adjustedOpening.Sub(opening)
	if delta.IsZero() {
		return PaperCorporateActionPlan{}, nil
	}
	afterTotal := in.CurrentTotal.Add(delta)
	if delta.IsNegative() && afterTotal.Cmp(in.Reserved) < 0 {
		return PaperCorporateActionPlan{}, fmt.Errorf("%w: symbol=%s after=%s reserved=%s",
			ErrPaperCorporateActionReserved, in.InstrumentID, afterTotal.String(), in.Reserved.String())
	}
	if afterTotal.IsNegative() {
		return PaperCorporateActionPlan{}, fmt.Errorf("%w: symbol=%s after=%s",
			ErrPaperCorporateActionReserved, in.InstrumentID, afterTotal.String())
	}
	return PaperCorporateActionPlan{
		Adjust:     true,
		AfterTotal: afterTotal,
		Delta:      afterTotal.Sub(in.CurrentTotal),
	}, nil
}
