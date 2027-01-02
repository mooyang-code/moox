package position

// TradeSide 表示单腿成交的方向（现货/股票为买入或卖出；永续按开平仓方向折算）。
type TradeSide uint8

const (
	// TradeBuy 表示买入成交（现货买入、永续开多/加多/平空）。
	TradeBuy TradeSide = iota
	// TradeSell 表示卖出成交（现货卖出、永续平多/减多/开空/加空）。
	TradeSell
)

// TradeRequest 描述单腿成交的成本核算参数（纯值类型，零堆分配）。
type TradeRequest struct {
	IsSwap    bool
	Side      TradeSide
	Notional  float64 // 成交名义金额（非负）
	Price     float64 // 成交参考价
	BarAmount float64 // 可选：当根成交额（供二期冲击成本模型使用，无数据时为 0）
}

// TradeCost 描述单腿成交的手续费与滑点/冲击成本。
type TradeCost struct {
	Fee      float64
	Slippage float64
}

// CostModel 抽离持仓簿的交易成本与现货下单约束口径：
// M3a-2 提供现货/永续固定比例费率+滑点默认实现（DefaultCostModel）；
// M3b 可在此接口上扩展 A 股成本实现（T+1、100 股整手取整、单边卖出印花税、最低佣金与冲击成本）。
type CostModel interface {
	// TradeCost 计算单腿成交的手续费与滑点成本。
	TradeCost(req TradeRequest) TradeCost
	// EstimateRebalanceCost 估算调仓迭代中全部现货与永续成交的预计总成本（手续费 + 滑点），用于扣费后权益收敛。
	// spotTotal 为按 sortKeys 顺序累加的全部现货成交额，spotBuy / spotSell 为分方向累加和，swapTotal 为永续成交额累加和。
	EstimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal float64) float64
	// SpotBuyCashMultiplier 返回现货买入单位名义金额所需现金倍数（默认 1 + spotFeeRate + slippageRate），用于现金不足时按比例缩减买单。
	SpotBuyCashMultiplier() float64
	// AdjustSpotOrder 按交易规则修正现货单笔委托金额（deltaValue > 0 为买入，< 0 为卖出）；
	// key 为持仓键（供二期 A 股逐标的 T+1 可卖数量跟踪使用）；默认模型原样返回 deltaValue。
	AdjustSpotOrder(key string, currentQty, deltaValue, price, dust float64) float64
}

// DefaultCostModel 是现货/永续固定比例手续费与固定滑点默认实现（所有乘加显式截断为 float64 阻断 arm64 FMA）。
type DefaultCostModel struct {
	SpotFeeRate  float64
	SwapFeeRate  float64
	SlippageRate float64
}

// TradeCost 按现货/永续对应费率与滑点比例计算单腿成交成本。
func (m DefaultCostModel) TradeCost(req TradeRequest) TradeCost {
	if req.Notional <= 0 {
		return TradeCost{}
	}
	rate := m.SpotFeeRate
	if req.IsSwap {
		rate = m.SwapFeeRate
	}
	return TradeCost{
		Fee:      float64(req.Notional * rate),
		Slippage: float64(req.Notional * m.SlippageRate),
	}
}

// EstimateRebalanceCost 按 spotTotal 与 swapTotal 估算调仓迭代总成本，保持与历史累加顺序逐位一致。
func (m DefaultCostModel) EstimateRebalanceCost(spotTotal, _, _, swapTotal float64) float64 {
	feeCost := float64(m.SpotFeeRate*spotTotal) + float64(m.SwapFeeRate*swapTotal)
	slipCost := float64(m.SlippageRate * (spotTotal + swapTotal))
	return feeCost + slipCost
}

// SpotBuyCashMultiplier 返回 1 + SpotFeeRate + SlippageRate。
func (m DefaultCostModel) SpotBuyCashMultiplier() float64 {
	return 1 + m.SpotFeeRate + m.SlippageRate
}

// AdjustSpotOrder 默认模型不做整手或 T+1 限制，原样返回委托金额。
func (m DefaultCostModel) AdjustSpotOrder(_ string, _, deltaValue, _, _ float64) float64 {
	return deltaValue
}
