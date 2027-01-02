// Package stockrule 定义 A 股（ashare）、港股（hkex）与美股（usstock）三地股票市场的统一交易规则、
// 整手买卖与零股全清规则、价位表、T+1 交割起算与精确十进制法定税费/佣金计算。
// 本包零依赖 modules/... 与 RPC，作为线上模拟撮合（modules/trade）与离线/策略池持仓簿（packages/strategycore/position）的唯一规则事实源。
package stockrule

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// 三地股票市场模型标识与结算币种。
const (
	MarketAShare  = "ashare"
	MarketHKEX    = "hkex"
	MarketUSStock = "usstock"

	CurrencyCNY = "CNY"
	CurrencyHKD = "HKD"
	CurrencyUSD = "USD"
)

// 三地法定税费、最低佣金、默认券商佣金率与最小价位常量（十进制字符串，供 quant.Decimal 与 trade shared.Decimal 共源解析）。
const (
	DefaultAShareCommissionRate = "0.00025" // 默认 2.5 bps
	AShareMinCommission         = "5"       // 最低 5 CNY
	AShareStampDutyRate         = "0.0005"  // 印花税 0.05%，仅卖方
	AShareTransferFeeRate       = "0.00001" // 过户费 0.001%，双边
	ASharePriceTick             = "0.01"

	DefaultHKCommissionRate = "0.0003"    // 默认 3.0 bps
	HKMinCommission         = "3"         // 最低 3 HKD
	HKStampDutyRate         = "0.001"     // 印花税 0.1%，双边，向上取整到 1 HKD，最低 1 HKD
	HKStampDutyMinimum      = "1"         // 印花税最低 1 HKD
	HKTradingFeeRate        = "0.0000565" // 港交所交易费 0.00565%，双边
	HKSFCLevyRate           = "0.000027"  // 证监会交易征费 0.0027%，双边
	HKAFRCLevyRate          = "0.0000015" // 会财局交易征费 0.00015%，双边
	HKSettlementFeeRate     = "0.000042"  // 中央结算股份交收费 0.0042%，双边
	HKMinPriceTick          = "0.001"
	HKTopPriceTick          = "5"

	DefaultUSCommissionRate = "0.0001"    // 默认 1.0 bps
	USMinCommission         = "1"         // 最低 1 USD
	USSECFeeRate            = "0.0000206" // SEC Section 31 规费 20.60 / 1,000,000，仅卖方，向上取整到 0.01 USD
	USPriceTick             = "0.01"
)

// Side 表示股票买卖方向。
type Side uint8

const (
	SideBuy Side = iota
	SideSell
)

// ErrMissingHKLotSize 表示港股标的缺少正整数每手股数（绝不猜测 100 股）。
var ErrMissingHKLotSize = errors.New("stockrule: 港股标的缺少有效的每手股数 lot_size")

// ErrUnsupportedMarket 表示未知的股票市场标识。
var ErrUnsupportedMarket = errors.New("stockrule: 不支持的股票市场模型")

var (
	decAShareDefaultComm = quant.Must(DefaultAShareCommissionRate)
	decAShareMinComm     = quant.Must(AShareMinCommission)
	decAShareStampDuty   = quant.Must(AShareStampDutyRate)
	decAShareTransferFee = quant.Must(AShareTransferFeeRate)

	decHKDefaultComm   = quant.Must(DefaultHKCommissionRate)
	decHKMinComm       = quant.Must(HKMinCommission)
	decHKStampDuty     = quant.Must(HKStampDutyRate)
	decHKStampDutyMin  = quant.Must(HKStampDutyMinimum)
	decHKTradingFee    = quant.Must(HKTradingFeeRate)
	decHKSFCLevy       = quant.Must(HKSFCLevyRate)
	decHKAFRCLevy      = quant.Must(HKAFRCLevyRate)
	decHKSettlementFee = quant.Must(HKSettlementFeeRate)
	decHKTopTick       = quant.Must(HKTopPriceTick)

	decUSDefaultComm = quant.Must(DefaultUSCommissionRate)
	decUSMinComm     = quant.Must(USMinCommission)
	decUSSECFee      = quant.Must(USSECFeeRate)

	beijingZone = time.FixedZone("CST", 8*60*60)
)

// HKTickBand 表示港交所分档最小价位表的一档（价格 <= UpTo 时取 Tick）。
type HKTickBand struct {
	UpTo string
	Tick string
}

// HKTickBandTable 是港交所价位表原始十进制定义（2026 年第二阶段下调最小价位后口径），供 trade 与离线包共源加载。
var HKTickBandTable = []HKTickBand{
	{UpTo: "0.25", Tick: "0.001"},
	{UpTo: "0.5", Tick: "0.005"},
	{UpTo: "10", Tick: "0.005"},
	{UpTo: "20", Tick: "0.01"},
	{UpTo: "50", Tick: "0.02"},
	{UpTo: "100", Tick: "0.05"},
	{UpTo: "200", Tick: "0.1"},
	{UpTo: "500", Tick: "0.2"},
	{UpTo: "1000", Tick: "0.5"},
	{UpTo: "2000", Tick: "1"},
	{UpTo: "5000", Tick: "2"},
}

type hkDecimalBand struct {
	upTo quant.Decimal
	tick quant.Decimal
}

var hkDecimalBands = func() []hkDecimalBand {
	out := make([]hkDecimalBand, len(HKTickBandTable))
	for i, b := range HKTickBandTable {
		out[i] = hkDecimalBand{
			upTo: quant.Must(b.UpTo),
			tick: quant.Must(b.Tick),
		}
	}
	return out
}()

// NormalizeMarket 规范化股票市场模型标识并校验是否受支持。
func NormalizeMarket(market string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(market)) {
	case MarketAShare:
		return MarketAShare, nil
	case MarketHKEX:
		return MarketHKEX, nil
	case MarketUSStock:
		return MarketUSStock, nil
	default:
		return "", fmt.Errorf("%w：%q（仅支持 ashare、hkex、usstock）", ErrUnsupportedMarket, market)
	}
}

// CurrencyFor 返回股票市场对应的结算币种。
func CurrencyFor(market string) (string, error) {
	m, err := NormalizeMarket(market)
	if err != nil {
		return "", err
	}
	switch m {
	case MarketAShare:
		return CurrencyCNY, nil
	case MarketHKEX:
		return CurrencyHKD, nil
	default:
		return CurrencyUSD, nil
	}
}

// IsT1 报告股票市场是否实行当日买入次日可卖（T+1）：仅 A 股为 true，港股与美股均为 T+0。
func IsT1(market string) bool {
	return strings.EqualFold(strings.TrimSpace(market), MarketAShare)
}

// T1Since 返回 A 股 T+1 的起算时刻：北京时间当天零点（转 UTC）。
func T1Since(now time.Time) time.Time {
	local := now.In(beijingZone)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, beijingZone).UTC()
}

// DefaultCommissionRate 返回指定市场的默认券商佣金率（定点数）。
func DefaultCommissionRate(market string) quant.Decimal {
	switch strings.ToLower(strings.TrimSpace(market)) {
	case MarketAShare:
		return decAShareDefaultComm
	case MarketHKEX:
		return decHKDefaultComm
	case MarketUSStock:
		return decUSDefaultComm
	default:
		return quant.Zero()
	}
}

// DefaultMinCommission 返回指定市场的默认单笔最低佣金（定点数：5 CNY / 3 HKD / 1 USD）。
func DefaultMinCommission(market string) quant.Decimal {
	switch strings.ToLower(strings.TrimSpace(market)) {
	case MarketAShare:
		return decAShareMinComm
	case MarketHKEX:
		return decHKMinComm
	case MarketUSStock:
		return decUSMinComm
	default:
		return quant.Zero()
	}
}

// HKPriceTick 返回港股价格所在档位的最小价位（仅供委托限价对齐；离线持仓簿按历史 K 线真实价格计价）。
func HKPriceTick(price quant.Decimal) quant.Decimal {
	for _, band := range hkDecimalBands {
		if price.Cmp(band.upTo) <= 0 {
			return band.tick
		}
	}
	return decHKTopTick
}

// LotForAShare 按 A 股标的 ID 返回整手规则（直接复用 packages/stockquote：科创板 688*/689* min=200 step=1，
// 北交所 min=100 step=1，沪深主板与创业板 min=100 step=100）。
func LotForAShare(instrumentID string) (stockquote.LotRule, error) {
	board, err := stockquote.BoardOf(instrumentID)
	if err != nil {
		return stockquote.LotRule{}, err
	}
	return stockquote.LotRuleFor(board), nil
}

// LotForHK 按给定的港股每手股数构造整手规则；lotSize <= 0 时直接报错拒绝（绝不猜测 100 股）。
func LotForHK(instrumentID string, lotSize int64) (stockquote.LotRule, error) {
	if _, err := stockquote.HKCode(instrumentID); err != nil {
		return stockquote.LotRule{}, err
	}
	if lotSize <= 0 {
		return stockquote.LotRule{}, fmt.Errorf("%w：%s（lot_size=%d）", ErrMissingHKLotSize, instrumentID, lotSize)
	}
	return stockquote.LotRule{Minimum: lotSize, Step: lotSize}, nil
}

// LotForUS 校验美股标的 ID 并返回 1 股整股规则（min=1, step=1，不支持碎股）。
func LotForUS(instrumentID string) (stockquote.LotRule, error) {
	if _, err := stockquote.USTencentSymbol(instrumentID); err != nil {
		return stockquote.LotRule{}, err
	}
	return stockquote.LotRule{Minimum: 1, Step: 1}, nil
}

// BuyShares 将拟买入股数按整手规则向下取整：低于 Minimum 或 Step 非正时返回 0。
func BuyShares(wantShares int64, lot stockquote.LotRule) int64 {
	if wantShares <= 0 || lot.Step <= 0 || wantShares < lot.Minimum {
		return 0
	}
	return (wantShares / lot.Step) * lot.Step
}

// SellShares 将拟卖出股数截断至可卖股数并按整手规则修正，与 modules/trade 的 SellQuantity 严格一致：
//   - 当 wantShares >= sellableShares 时（一次性清空全部可卖持仓，不论 50 股零股或 150 股带零头），返回 (sellableShares, true)；
//   - 否则（部分减仓 wantShares < sellableShares），按 Step 向下取整，取整后低于 Minimum 时返回 (0, false)。
func SellShares(wantShares, sellableShares int64, lot stockquote.LotRule) (shares int64, oddFull bool) {
	if sellableShares <= 0 || wantShares <= 0 || lot.Step <= 0 {
		return 0, false
	}
	if wantShares >= sellableShares {
		return sellableShares, true
	}
	floored := (wantShares / lot.Step) * lot.Step
	if floored < lot.Minimum {
		return 0, false
	}
	return floored, false
}

// NotionalDecimal 精确计算成交名义金额的十进制值：
// 当 shares > 0 且 price > 0 时按“整数股数 × 价格的最短十进制值”相乘，彻底消除 float64(100000 * 0.07) = 7000.000000000001
// 造成的印花税/SEC 费向上取整 1 港元/1 美分偏差；当金额超出 quant.Decimal 安全上界（>= 10^18）时返回 quant.ErrInvalidDecimal，
// 由调用方平滑回退至 FeeFloat64Fallback，绝不触发定点数溢出 panic。
func NotionalDecimal(shares int64, price, notional float64) (quant.Decimal, error) {
	if shares > 0 && price > 0 {
		approx := float64(float64(shares) * price)
		if math.IsNaN(approx) || math.IsInf(approx, 0) || approx >= 1e18 {
			return quant.Zero(), quant.ErrInvalidDecimal
		}
		pDec, err := quant.FromFloat64(price)
		if err != nil {
			return quant.Zero(), err
		}
		return quant.FromInt64(shares).Mul(pDec), nil
	}
	if notional <= 0 {
		return quant.Zero(), nil
	}
	return quant.FromFloat64(notional)
}

// FeeFloat64Fallback 在极端复利导致单笔名义金额 >= 10^18（超出 128 位定点数表示范围）时提供无 FMA、无溢出的浮点税费回退，
// 防止超大单静默退化为零费用或触发定点数 panic。
func FeeFloat64Fallback(market string, side Side, notional float64, commissionRate, minCommission quant.Decimal) float64 {
	if math.IsNaN(notional) || math.IsInf(notional, 0) || notional <= 0 {
		return 0
	}
	m, err := NormalizeMarket(market)
	if err != nil {
		return 0
	}
	comm := math.Max(float64(notional*commissionRate.Float64()), minCommission.Float64())
	switch m {
	case MarketAShare:
		fee := float64(comm + float64(notional*decAShareTransferFee.Float64()))
		if side == SideSell {
			fee = float64(fee + float64(notional*decAShareStampDuty.Float64()))
		}
		return fee
	case MarketHKEX:
		duty := math.Max(1, math.Ceil(float64(notional*decHKStampDuty.Float64())))
		levy := float64(notional * (decHKTradingFee.Float64() + decHKSFCLevy.Float64() + decHKAFRCLevy.Float64() + decHKSettlementFee.Float64()))
		return float64(float64(comm+duty) + levy)
	default:
		fee := comm
		if side == SideSell {
			sec := float64(math.Ceil(float64(notional*decUSSECFee.Float64())*100) / 100)
			fee = float64(fee + sec)
		}
		return fee
	}
}

// AShareFeeDecimal 计算单笔 A 股成交总费用（notional <= 0 时返回 0）：
// max(notional × commissionRate, minCommission) + 过户费 0.001%（双边）+ 印花税 0.05%（仅卖方）。
func AShareFeeDecimal(side Side, notional, commissionRate, minCommission quant.Decimal) quant.Decimal {
	if notional.Cmp(quant.Zero()) <= 0 {
		return quant.Zero()
	}
	comm := notional.Mul(commissionRate)
	if comm.Cmp(minCommission) < 0 {
		comm = minCommission
	}
	fee := comm.Add(notional.Mul(decAShareTransferFee))
	if side == SideSell {
		fee = fee.Add(notional.Mul(decAShareStampDuty))
	}
	return fee
}

// HKStampDutyDecimal 计算港股单笔印花税：max(ceil(notional × 0.001, 1 HKD), 1 HKD)；notional <= 0 时返回 0。
func HKStampDutyDecimal(notional quant.Decimal) quant.Decimal {
	if notional.Cmp(quant.Zero()) <= 0 {
		return quant.Zero()
	}
	duty := notional.Mul(decHKStampDuty).CeilTo(0)
	if duty.Cmp(decHKStampDutyMin) < 0 {
		return decHKStampDutyMin
	}
	return duty
}

// HKFeeDecimal 计算单笔港股成交总费用（买卖对称，notional <= 0 时返回 0）：
// max(notional × commissionRate, minCommission) + 印花税 + 交易费 0.00565% + 证监会征费 0.0027% + 会财局征费 0.00015% + 交收费 0.0042%。
func HKFeeDecimal(_ Side, notional, commissionRate, minCommission quant.Decimal) quant.Decimal {
	if notional.Cmp(quant.Zero()) <= 0 {
		return quant.Zero()
	}
	comm := notional.Mul(commissionRate)
	if comm.Cmp(minCommission) < 0 {
		comm = minCommission
	}
	return comm.
		Add(HKStampDutyDecimal(notional)).
		Add(notional.Mul(decHKTradingFee)).
		Add(notional.Mul(decHKSFCLevy)).
		Add(notional.Mul(decHKAFRCLevy)).
		Add(notional.Mul(decHKSettlementFee))
}

// USFeeDecimal 计算单笔美股成交总费用（notional <= 0 时返回 0）：
// max(notional × commissionRate, minCommission) + 卖方 SEC Section 31 规费 ceil(notional × 0.0000206, 0.01 USD)。
func USFeeDecimal(side Side, notional, commissionRate, minCommission quant.Decimal) quant.Decimal {
	if notional.Cmp(quant.Zero()) <= 0 {
		return quant.Zero()
	}
	fee := notional.Mul(commissionRate)
	if fee.Cmp(minCommission) < 0 {
		fee = minCommission
	}
	if side == SideSell {
		fee = fee.Add(notional.Mul(decUSSECFee).CeilTo(2))
	}
	return fee
}

// FeeDecimal 按市场模型分发计算单笔股票成交总费用。
func FeeDecimal(market string, side Side, notional, commissionRate, minCommission quant.Decimal) (quant.Decimal, error) {
	m, err := NormalizeMarket(market)
	if err != nil {
		return quant.Zero(), err
	}
	switch m {
	case MarketAShare:
		return AShareFeeDecimal(side, notional, commissionRate, minCommission), nil
	case MarketHKEX:
		return HKFeeDecimal(side, notional, commissionRate, minCommission), nil
	default:
		return USFeeDecimal(side, notional, commissionRate, minCommission), nil
	}
}
