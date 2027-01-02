package position

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/mooyang-code/moox/packages/stockrule"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// DefaultMaxImpactBps 是启用平方根市场冲击模型且未显式指定封顶值时的默认冲击率上限（100 bps = 1%）。
const DefaultMaxImpactBps = 100.0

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
	BarAmount float64 // 可选：当根成交额（供冲击成本模型使用，无数据时为 0）
	// Shares 可选：股票整股成交股数（> 0 且 Price > 0 时按整数股×价格最短十进制值精确核算印花税/SEC 规费）。
	Shares int64
	// ImpactNotional 可选：永续跨零反手时平旧仓与开新仓两腿合并计算平方根冲击率的总成交额（<= 0 时取 Notional）。
	ImpactNotional float64
	// IsExiting 为真表示减仓、平仓、缺价清算或爆仓平仓。
	IsExiting bool
}

// TradeCost 描述单腿成交的手续费与滑点/冲击成本。
type TradeCost struct {
	Fee      float64
	Slippage float64
}

// ImpactConfig 配置内置平方根市场冲击成本与单根最大成交额参与率约束。
// 当 ImpactCoeff == 0 且 MaxParticipationRate == 0 时退化为固定比例线性滑点模型。
type ImpactConfig struct {
	// ImpactCoeff 是跨标的共用无量纲平方根冲击系数 k >= 0：impactRate = min(s_max, k * sqrt(Q / BarAmount))。
	ImpactCoeff float64
	// MaxImpactBps 是单笔平方根冲击率的封顶基点（默认 100 bps；须满足 SlippageRate + s_max < 1）。
	MaxImpactBps float64
	// MaxParticipationRate 是单根最大成交额参与率 p_max in (0, 1]；0 表示不限制单根参与率。
	MaxParticipationRate float64
}

// EffectiveMaxImpactBps 返回实际生效的封顶冲击率（基点）：显式大于 0 时取配置值，否则在 ImpactCoeff > 0 时取默认 100 bps。
func (c ImpactConfig) EffectiveMaxImpactBps() float64 {
	if c.MaxImpactBps > 0 {
		return c.MaxImpactBps
	}
	if c.ImpactCoeff > 0 {
		return DefaultMaxImpactBps
	}
	return 0
}

// EffectiveMaxImpactRate 返回实际生效的封顶冲击比例（基点 / 10000）。
func (c ImpactConfig) EffectiveMaxImpactRate() float64 {
	return float64(c.EffectiveMaxImpactBps() / 10000)
}

// Enabled 报告是否启用了平方根市场冲击或单根参与率限制。
func (c ImpactConfig) Enabled() bool {
	return c.ImpactCoeff > 0 || c.MaxParticipationRate > 0
}

// ValidateImpactConfig 校验基础滑点率与冲击/参与率参数的合法性（含 s_0 + s_max < 1 硬约束）。
func ValidateImpactConfig(slippageRate float64, cfg ImpactConfig) error {
	if math.IsNaN(slippageRate) || math.IsInf(slippageRate, 0) || slippageRate < 0 || slippageRate >= 1 {
		return fmt.Errorf("基础滑点率非法：%v（须在 [0, 1) 范围内）", slippageRate)
	}
	if math.IsNaN(cfg.ImpactCoeff) || math.IsInf(cfg.ImpactCoeff, 0) || cfg.ImpactCoeff < 0 {
		return fmt.Errorf("平方根冲击系数 impact_coeff 非法：%v（须 >= 0）", cfg.ImpactCoeff)
	}
	if math.IsNaN(cfg.MaxImpactBps) || math.IsInf(cfg.MaxImpactBps, 0) || cfg.MaxImpactBps < 0 {
		return fmt.Errorf("封顶冲击基点 max_impact_bps 非法：%v（须 >= 0）", cfg.MaxImpactBps)
	}
	if math.IsNaN(cfg.MaxParticipationRate) || math.IsInf(cfg.MaxParticipationRate, 0) ||
		cfg.MaxParticipationRate < 0 || cfg.MaxParticipationRate > 1 {
		return fmt.Errorf("最大成交参与率 max_participation_rate 非法：%v（须在 [0, 1] 范围内）", cfg.MaxParticipationRate)
	}
	sMax := cfg.EffectiveMaxImpactRate()
	if float64(slippageRate+sMax) >= 1 {
		return fmt.Errorf("基础滑点率（%.6f）与封顶冲击率（%.6f）之和必须严格小于 1", slippageRate, sMax)
	}
	return nil
}

// ComputeImpactSlippage 计算单腿滑点与平方根市场冲击成本（全程显式 float64 截断阻断 arm64 FMA）：
//   - ImpactCoeff <= 0 时严格退化为 float64(notional * slippageRate)；
//   - ImpactCoeff > 0 且 BarAmount > 0 时按 s_eff = s_0 + min(s_max, k * sqrt(Q / BarAmount)) 计算；
//   - ImpactCoeff > 0 且 BarAmount <= 0（仅减仓/平仓/清算可到达此处）时按封顶冲击率 s_max 计算。
func ComputeImpactSlippage(notional, impactNotional, barAmount, slippageRate float64, cfg ImpactConfig) float64 {
	if notional <= 0 {
		return 0
	}
	if cfg.ImpactCoeff <= 0 {
		return float64(notional * slippageRate)
	}
	sMax := cfg.EffectiveMaxImpactRate()
	var impactRate float64
	if barAmount <= 0 {
		impactRate = sMax
	} else {
		q := notional
		if impactNotional > 0 {
			q = impactNotional
		}
		ratio := float64(q / barAmount)
		impactRate = float64(cfg.ImpactCoeff * math.Sqrt(ratio))
		if impactRate > sMax {
			impactRate = sMax
		}
	}
	totalRate := float64(slippageRate + impactRate)
	return float64(notional * totalRate)
}

// CostModel 抽离持仓簿的交易成本与现货下单约束口径：
// 默认提供现货/永续固定比例费率+滑点（及可选冲击）实现 DefaultCostModel，
// 以及三地股票整股记账与精确十进制税费实现 StockMarketCostModel。
type CostModel interface {
	// TradeCost 计算单腿成交的手续费与滑点成本。
	TradeCost(req TradeRequest) TradeCost
	// EstimateRebalanceCost 估算调仓迭代中全部现货与永续成交的预计总成本（手续费 + 滑点），用于扣费后权益收敛。
	// spotTotal 为按 sortKeys 顺序累加的全部现货成交额，spotBuy / spotSell 为分方向累加和，swapTotal 为永续成交额累加和。
	EstimateRebalanceCost(spotTotal, spotBuy, spotSell, swapTotal float64) float64
	// SpotBuyCashMultiplier 返回现货买入单位名义金额所需现金倍数（默认 1 + spotFeeRate + slippageRate），用于现金不足时按比例缩减买单。
	SpotBuyCashMultiplier() float64
	// AdjustSpotOrder 按交易规则修正现货单笔委托金额（deltaValue > 0 为买入，< 0 为卖出）；
	// key 为持仓键；默认模型原样返回 deltaValue。
	AdjustSpotOrder(key string, currentQty, deltaValue, price, dust float64) float64
}

// ImpactCostModel 是可选扩展接口：向持仓簿暴露平方根市场冲击与单根最大成交参与率参数。
type ImpactCostModel interface {
	CostModel
	ImpactParams() ImpactConfig
}

// StockCostModel 是三地股票整股记账可选扩展接口：在持仓簿中启用 int64 精确整股记账、除权碎股折现、
// T+1 次交易日解锁、整手买单/零股全清卖单修正与逐槽位精确税费收敛。
type StockCostModel interface {
	ImpactCostModel
	StockMarket() string
	IsT1() bool
	ValidateKey(key string, isSwap bool, targetWeight float64) error
	LotRuleForKey(key string) (stockquote.LotRule, error)
}

// DefaultCostModel 是现货/永续手续费与滑点（含可选平方根市场冲击与最大参与率）实现。
// 当 Impact 与 FeeMultiplier 取零值时，与一期线性模型逐位恒等。
type DefaultCostModel struct {
	SpotFeeRate   float64
	SwapFeeRate   float64
	SlippageRate  float64
	Impact        ImpactConfig
	FeeMultiplier float64
}

// ImpactParams 返回当前冲击与参与率配置。
func (m DefaultCostModel) ImpactParams() ImpactConfig {
	return m.Impact
}

// TradeCost 按现货/永续对应费率、滑点与可选平方根冲击计算单腿成交成本。
func (m DefaultCostModel) TradeCost(req TradeRequest) TradeCost {
	if req.Notional <= 0 {
		return TradeCost{}
	}
	rate := m.SpotFeeRate
	if req.IsSwap {
		rate = m.SwapFeeRate
	}
	fee := float64(req.Notional * rate)
	if m.FeeMultiplier > 0 && m.FeeMultiplier != 1 {
		fee = float64(fee * m.FeeMultiplier)
	}
	if m.Impact.ImpactCoeff <= 0 {
		return TradeCost{
			Fee:      fee,
			Slippage: float64(req.Notional * m.SlippageRate),
		}
	}
	return TradeCost{
		Fee:      fee,
		Slippage: ComputeImpactSlippage(req.Notional, req.ImpactNotional, req.BarAmount, m.SlippageRate, m.Impact),
	}
}

// EstimateRebalanceCost 按 spotTotal 与 swapTotal 估算调仓迭代总成本，保持与一期累加顺序逐位一致。
func (m DefaultCostModel) EstimateRebalanceCost(spotTotal, _, _, swapTotal float64) float64 {
	spotRate, swapRate := m.SpotFeeRate, m.SwapFeeRate
	if m.FeeMultiplier > 0 && m.FeeMultiplier != 1 {
		spotRate = float64(spotRate * m.FeeMultiplier)
		swapRate = float64(swapRate * m.FeeMultiplier)
	}
	feeCost := float64(spotRate*spotTotal) + float64(swapRate*swapTotal)
	slipCost := float64(m.SlippageRate * (spotTotal + swapTotal))
	return feeCost + slipCost
}

// SpotBuyCashMultiplier 返回 1 + SpotFeeRate + SlippageRate。
func (m DefaultCostModel) SpotBuyCashMultiplier() float64 {
	spotRate := m.SpotFeeRate
	if m.FeeMultiplier > 0 && m.FeeMultiplier != 1 {
		spotRate = float64(spotRate * m.FeeMultiplier)
	}
	return 1 + spotRate + m.SlippageRate
}

// AdjustSpotOrder 默认模型不做整手或 T+1 限制，原样返回委托金额。
func (m DefaultCostModel) AdjustSpotOrder(_ string, _, deltaValue, _, _ float64) float64 {
	return deltaValue
}

// WithFrictionMultiplier 返回将总手续费、基础滑点率与平方根冲击系数（含封顶冲击基点）整体放大 factor 倍后的副本，
// 保持 MaxParticipationRate 不变（供 1.5x 联合总摩擦压测使用）。
func (m DefaultCostModel) WithFrictionMultiplier(factor float64) (DefaultCostModel, error) {
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor <= 0 {
		return DefaultCostModel{}, fmt.Errorf("摩擦放大倍数非法：%v", factor)
	}
	baseMult := m.FeeMultiplier
	if baseMult <= 0 {
		baseMult = 1
	}
	nextImpact := m.Impact
	if nextImpact.ImpactCoeff > 0 || nextImpact.MaxImpactBps > 0 {
		nextImpact.MaxImpactBps = float64(nextImpact.EffectiveMaxImpactBps() * factor)
		nextImpact.ImpactCoeff = float64(nextImpact.ImpactCoeff * factor)
	}
	nextSlip := float64(m.SlippageRate * factor)
	if err := ValidateImpactConfig(nextSlip, nextImpact); err != nil {
		return DefaultCostModel{}, err
	}
	out := m
	out.SlippageRate = nextSlip
	out.Impact = nextImpact
	out.FeeMultiplier = float64(baseMult * factor)
	return out, nil
}

// StockMarketConfig 配置三地股票市场整股与精确十进制税费成本模型。
type StockMarketConfig struct {
	Market         string           // "ashare" | "hkex" | "usstock"
	CommissionRate *quant.Decimal   // nil 时取该市场默认券商佣金率（2.5 / 3.0 / 1.0 bps）
	MinCommission  *quant.Decimal   // nil 时取该市场默认最低佣金（5 CNY / 3 HKD / 1 USD）
	SlippageBps    float64          // 基础滑点（基点）
	Impact         ImpactConfig     // 可选平方根市场冲击与最大参与率
	LotSizes       map[string]int64 // 港股标的每手股数映射（subject_id -> 正整数 lot_size）
	FeeMultiplier  float64          // 可选总税费放大倍数（<= 0 时按 1.0 处理，供 1.5x 联合摩擦压测使用）
}

// StockMarketCostModel 实现 A 股（ashare）、港股（hkex）与美股（usstock）整股记账与精确十进制税费计算。
// 实例构造后完全只读不可变，支持多核回测 worker 并发无锁共享。
type StockMarketCostModel struct {
	market         string
	t1             bool
	commissionRate quant.Decimal
	minCommission  quant.Decimal
	slippageBps    float64
	slippageRate   float64
	impact         ImpactConfig
	lotSizes       map[string]int64
	feeMultiplier  float64
}

// NewStockMarketCostModel 校验并构造不可变的三地股票成本模型。
func NewStockMarketCostModel(cfg StockMarketConfig) (*StockMarketCostModel, error) {
	market, err := stockrule.NormalizeMarket(cfg.Market)
	if err != nil {
		return nil, err
	}
	commRate := stockrule.DefaultCommissionRate(market)
	if cfg.CommissionRate != nil {
		if cfg.CommissionRate.IsNegative() {
			return nil, errors.New("股票佣金率不能为负")
		}
		commRate = *cfg.CommissionRate
	}
	minComm := stockrule.DefaultMinCommission(market)
	if cfg.MinCommission != nil {
		if cfg.MinCommission.IsNegative() {
			return nil, errors.New("股票单笔最低佣金不能为负")
		}
		minComm = *cfg.MinCommission
	}
	if math.IsNaN(cfg.SlippageBps) || math.IsInf(cfg.SlippageBps, 0) || cfg.SlippageBps < 0 {
		return nil, fmt.Errorf("股票基础滑点 slippage_bps 非法：%v", cfg.SlippageBps)
	}
	slipRate := float64(cfg.SlippageBps / 10000)
	if err := ValidateImpactConfig(slipRate, cfg.Impact); err != nil {
		return nil, err
	}
	feeMult := 1.0
	if cfg.FeeMultiplier != 0 {
		if math.IsNaN(cfg.FeeMultiplier) || math.IsInf(cfg.FeeMultiplier, 0) || cfg.FeeMultiplier < 0 {
			return nil, fmt.Errorf("股票费用放大倍数非法：%v", cfg.FeeMultiplier)
		}
		feeMult = cfg.FeeMultiplier
	}
	var lotSizes map[string]int64
	if len(cfg.LotSizes) > 0 {
		lotSizes = make(map[string]int64, len(cfg.LotSizes))
		for rawID, lot := range cfg.LotSizes {
			id := strings.ToUpper(strings.TrimSpace(rawID))
			if id == "" || lot <= 0 {
				return nil, fmt.Errorf("港股手数映射包含非法条目 %q=%d", rawID, lot)
			}
			lotSizes[id] = lot
		}
	}
	return &StockMarketCostModel{
		market:         market,
		t1:             stockrule.IsT1(market),
		commissionRate: commRate,
		minCommission:  minComm,
		slippageBps:    cfg.SlippageBps,
		slippageRate:   slipRate,
		impact:         cfg.Impact,
		lotSizes:       lotSizes,
		feeMultiplier:  feeMult,
	}, nil
}

// StockMarket 返回规范化股票市场标识（"ashare" | "hkex" | "usstock"）。
func (m *StockMarketCostModel) StockMarket() string {
	return m.market
}

// IsT1 报告该股票市场是否实行当日买入次交易日可卖（仅 ashare 为真）。
func (m *StockMarketCostModel) IsT1() bool {
	return m.t1
}

// ImpactParams 返回平方根冲击与单根最大参与率参数。
func (m *StockMarketCostModel) ImpactParams() ImpactConfig {
	return m.impact
}

// CommissionRate 返回生效的券商佣金率定点数。
func (m *StockMarketCostModel) CommissionRate() quant.Decimal {
	return m.commissionRate
}

// MinCommission 返回生效的单笔最低佣金定点数。
func (m *StockMarketCostModel) MinCommission() quant.Decimal {
	return m.minCommission
}

// SlippageBps 返回基础滑点（基点）。
func (m *StockMarketCostModel) SlippageBps() float64 {
	return m.slippageBps
}

// ValidateKey 校验持仓或目标键的市场属性、多空方向与整手规则完整性（港股缺 lot_size 直接报错拒绝）。
func (m *StockMarketCostModel) ValidateKey(key string, isSwap bool, targetWeight float64) error {
	if isSwap {
		return fmt.Errorf("股票成本模型（%s）仅支持多头现货，不支持永续持仓或目标 %q", m.market, key)
	}
	_, mkt := engine.SplitTargetKey(key)
	if mkt != "" && mkt != dsl.MarketEquity {
		return fmt.Errorf("股票成本模型（%s）仅支持 equity 市场键，实际收到 %q", m.market, key)
	}
	if targetWeight < 0 {
		return fmt.Errorf("股票成本模型（%s）不支持卖空负目标权重（%s weight=%v）", m.market, key, targetWeight)
	}
	_, err := m.LotRuleForKey(key)
	return err
}

// LotRuleForKey 返回持仓键对应的整手买卖规则（港股缺失正整数 lot_size 时返回 stockrule.ErrMissingHKLotSize）。
func (m *StockMarketCostModel) LotRuleForKey(key string) (stockquote.LotRule, error) {
	instID, _ := engine.SplitTargetKey(key)
	instID = strings.ToUpper(strings.TrimSpace(instID))
	switch m.market {
	case stockrule.MarketAShare:
		return stockrule.LotForAShare(instID)
	case stockrule.MarketHKEX:
		var lot int64
		if m.lotSizes != nil {
			lot = m.lotSizes[instID]
		}
		return stockrule.LotForHK(instID, lot)
	case stockrule.MarketUSStock:
		return stockrule.LotForUS(instID)
	default:
		return stockquote.LotRule{}, stockrule.ErrUnsupportedMarket
	}
}

// MaxSafeStockShares 是股票整股记账的单笔/单仓股数安全上界（10^15 < 2^53）：
// 既保证 float64 持仓数量在 IEEE-754 53 位尾数内逐股 100% 精确无丢股，又杜绝超界 float64 -> int64 在 arm64 与 amd64 间的硬件指令分叉。
const MaxSafeStockShares int64 = 1_000_000_000_000_000

// FloorToStockShares 将非负浮点拟成交股数安全向下取整为 int64 整股（带随量级自适应的 64-ULP 容差，消除 700/0.07 与亿股除权边界误差）。
func FloorToStockShares(raw float64) int64 {
	if math.IsNaN(raw) || raw <= 0 {
		return 0
	}
	if math.IsInf(raw, 1) || raw >= float64(MaxSafeStockShares) {
		return MaxSafeStockShares
	}
	eps := math.Min(0.25, math.Max(1e-9, float64(float64(64*2.220446049250313e-16)*raw)))
	floored := math.Floor(float64(raw + eps))
	if floored <= 0 {
		return 0
	}
	if floored >= float64(MaxSafeStockShares) {
		return MaxSafeStockShares
	}
	return int64(floored)
}

// TradeCost 按 packages/stockrule 精确十进制税费规则与内置平方根市场冲击计算单腿成交成本。
func (m *StockMarketCostModel) TradeCost(req TradeRequest) TradeCost {
	if req.Notional <= 0 && (req.Shares <= 0 || req.Price <= 0) {
		return TradeCost{}
	}
	notional := req.Notional
	if req.Shares > 0 && req.Price > 0 {
		notional = float64(float64(req.Shares) * req.Price)
	}
	if math.IsNaN(notional) || notional <= 0 {
		return TradeCost{}
	}
	side := stockrule.SideBuy
	if req.Side == TradeSell {
		side = stockrule.SideSell
	}
	var fee float64
	if notionalDec, err := stockrule.NotionalDecimal(req.Shares, req.Price, req.Notional); err == nil {
		if notionalDec.Cmp(quant.Zero()) <= 0 {
			return TradeCost{}
		}
		feeDec, ferr := stockrule.FeeDecimal(m.market, side, notionalDec, m.commissionRate, m.minCommission)
		if ferr != nil {
			return TradeCost{}
		}
		fee = feeDec.Float64()
	} else {
		fee = stockrule.FeeFloat64Fallback(m.market, side, notional, m.commissionRate, m.minCommission)
	}
	if m.feeMultiplier != 1 {
		fee = float64(fee * m.feeMultiplier)
	}
	slip := ComputeImpactSlippage(notional, req.ImpactNotional, req.BarAmount, m.slippageRate, m.impact)
	return TradeCost{
		Fee:      fee,
		Slippage: slip,
	}
}

// EstimateRebalanceCost 提供粗粒度调仓成本兜底估算（Book 对 StockCostModel 走逐槽位精确整手 TradeCost 求和，不走此聚合近似）。
func (m *StockMarketCostModel) EstimateRebalanceCost(_, spotBuy, spotSell, _ float64) float64 {
	var total float64
	if spotBuy > 0 {
		c := m.TradeCost(TradeRequest{Side: TradeBuy, Notional: spotBuy})
		total = float64(total + float64(c.Fee+c.Slippage))
	}
	if spotSell > 0 {
		c := m.TradeCost(TradeRequest{Side: TradeSell, Notional: spotSell})
		total = float64(total + float64(c.Fee+c.Slippage))
	}
	return total
}

// SpotBuyCashMultiplier 返回不含固定最低佣金阶梯的线性买入现金倍数下界（Book 对 StockCostModel 走逐笔精确含税费现金核验）。
func (m *StockMarketCostModel) SpotBuyCashMultiplier() float64 {
	rate := m.commissionRate.Float64()
	if m.feeMultiplier != 1 {
		rate = float64(rate * m.feeMultiplier)
	}
	return float64(1 + float64(rate+m.slippageRate))
}

// AdjustSpotOrder 按整手规则修正单笔金额（供非 StockCostModel 通用路径调用；Book 主路径直接走整数股数核算）。
func (m *StockMarketCostModel) AdjustSpotOrder(key string, currentQty, deltaValue, price, dust float64) float64 {
	if price <= 0 {
		return 0
	}
	lot, err := m.LotRuleForKey(key)
	if err != nil {
		return 0
	}
	if deltaValue > dust {
		want := FloorToStockShares(float64(deltaValue / price))
		shares := stockrule.BuyShares(want, lot)
		return float64(float64(shares) * price)
	}
	if deltaValue < -dust {
		curShares := FloorToStockShares(currentQty)
		var want int64
		if float64(currentQty*price)+deltaValue <= dust {
			want = curShares
		} else {
			want = min(curShares, FloorToStockShares(float64((-deltaValue)/price)))
		}
		shares, _ := stockrule.SellShares(want, curShares, lot)
		return -float64(float64(shares) * price)
	}
	return 0
}

// WithFrictionMultiplier 返回将单笔总手续费（含法定税费与最低佣金）、基础滑点率与平方根冲击系数（含封顶冲击基点）
// 整体放大 factor 倍后的不可变股票成本模型，保持整手步长、MaxParticipationRate 与 T+1 约束不变。
func (m *StockMarketCostModel) WithFrictionMultiplier(factor float64) (*StockMarketCostModel, error) {
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor <= 0 {
		return nil, fmt.Errorf("摩擦放大倍数非法：%v", factor)
	}
	nextImpact := m.impact
	if nextImpact.ImpactCoeff > 0 || nextImpact.MaxImpactBps > 0 {
		nextImpact.MaxImpactBps = float64(nextImpact.EffectiveMaxImpactBps() * factor)
		nextImpact.ImpactCoeff = float64(nextImpact.ImpactCoeff * factor)
	}
	nextSlipBps := float64(m.slippageBps * factor)
	nextSlipRate := float64(nextSlipBps / 10000)
	if err := ValidateImpactConfig(nextSlipRate, nextImpact); err != nil {
		return nil, err
	}
	cloned := *m
	cloned.slippageBps = nextSlipBps
	cloned.slippageRate = nextSlipRate
	cloned.impact = nextImpact
	cloned.feeMultiplier = float64(m.feeMultiplier * factor)
	return &cloned, nil
}

// ScaleCostModelFriction 将内置 CostModel（DefaultCostModel 或 *StockMarketCostModel）的总手续费、基础滑点与平方根冲击系数
// 整体放大 factor 倍（供 1.5x 联合摩擦压测使用）；对未知自定义实现显式返回错误，杜绝静默剥离整手/T+1/参与率扩展接口。
func ScaleCostModelFriction(cm CostModel, factor float64) (CostModel, error) {
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor <= 0 {
		return nil, fmt.Errorf("摩擦放大倍数非法：%v", factor)
	}
	if cm == nil {
		return nil, errors.New("CostModel 不能为空")
	}
	switch v := cm.(type) {
	case *StockMarketCostModel:
		return v.WithFrictionMultiplier(factor)
	case DefaultCostModel:
		return v.WithFrictionMultiplier(factor)
	case *DefaultCostModel:
		out, err := v.WithFrictionMultiplier(factor)
		if err != nil {
			return nil, err
		}
		return &out, nil
	default:
		return nil, fmt.Errorf("不支持对自定义成本模型类型 %T 执行摩擦倍数缩放", cm)
	}
}
