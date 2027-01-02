package exchange

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

// CanonicalInstrumentID identifies the same economic instrument across
// Exchange-native symbol formats.
func CanonicalInstrumentID(
	baseAsset string,
	quoteAsset string,
	market MarketType,
) (string, error) {
	base := strings.ToUpper(strings.TrimSpace(baseAsset))
	quote := strings.ToUpper(strings.TrimSpace(quoteAsset))
	if base == "" || quote == "" || !market.Valid() {
		return "", fmt.Errorf("trade Exchange: invalid canonical instrument identity")
	}
	if RuleFor(market).RawInstrumentID {
		return base, nil
	}
	return base + "-" + quote + "-" + InstrumentSuffix(market), nil
}

// 标的 ID 的市场后缀（BTC-USDT-SPOT、BTC-USDT-SWAP）。它是标的 ID 的一部分（Storage 主键），
// 与市场类型的取值无关，市场类型怎么写都不影响它。
const (
	SuffixSpot = "SPOT"
	SuffixSwap = "SWAP"
)

// InstrumentSuffix 返回市场类型对应的标的 ID 后缀；股票这类原样使用代码的市场没有后缀，返回空串。
// 数据库记录里的市场是字符串，所以和 RuleFor 一样接受两种类型。
func InstrumentSuffix[T ~string](market T) string {
	switch MarketType(market) {
	case MarketTypeSpot:
		return SuffixSpot
	case MarketTypeSwap:
		return SuffixSwap
	default:
		return ""
	}
}

// ErrInvalidInstrumentID 表示上游传入的标的 ID 无法识别，或与账户市场不一致。
var ErrInvalidInstrumentID = errors.New("标的 ID 不合法")

// NormalizeInstrumentID 把上游传入的标的 ID 标准化成 Trade 内部 ID。
// 采集和策略用不带市场后缀的 BTC-USDT，Trade 内部用 BTC-USDT-SPOT、BTC-USDT-SWAP。
func NormalizeInstrumentID(raw string, market MarketType) (string, error) {
	value := strings.ToUpper(strings.TrimSpace(raw))
	parts := strings.Split(value, "-")
	switch {
	case !market.Valid():
		return "", fmt.Errorf("%w: unsupported market %q", ErrInvalidInstrumentID, market)
	case RuleFor(market).RawInstrumentID:
		if value == "" || strings.ContainsAny(value, " \t") {
			return "", fmt.Errorf("%w: %q for market %s", ErrInvalidInstrumentID, raw, market)
		}
		return value, nil
	case len(parts) == 2 && parts[0] != "" && parts[1] != "":
		return CanonicalInstrumentID(parts[0], parts[1], market)
	case len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] == InstrumentSuffix(market):
		return value, nil
	default:
		return "", fmt.Errorf("%w: %q for market %s", ErrInvalidInstrumentID, raw, market)
	}
}

// MarketOfInstrumentID 由 Trade 内部标的 ID 推导所属市场：加密货币带 -SPOT、-SWAP 后缀，
// 其余（股票）是原始代码。
func MarketOfInstrumentID(instrumentID string) MarketType {
	switch {
	case strings.HasSuffix(instrumentID, "-"+SuffixSwap):
		return MarketTypeSwap
	case strings.HasSuffix(instrumentID, "-"+SuffixSpot):
		return MarketTypeSpot
	default:
		return MarketTypeEquity
	}
}

// Exchange 指交易场所，可以是交易所，也可以是券商。
type Exchange string

const (
	ExchangeUnspecified Exchange = ""
	ExchangeBinance     Exchange = "binance"
	ExchangeOKX         Exchange = "okx"
	// ExchangeHyperliquid 是 Hyperliquid 永续合约交易所，结算资产为 USDC。
	ExchangeHyperliquid Exchange = "hyperliquid"
	// ExchangeAShare 是 A 股（沪深北三所），按市场命名，不按券商命名：模拟盘走 Trade 内的撮合，实盘走 QMT 执行端。
	ExchangeAShare Exchange = "ashare"
	// ExchangeHKEX 是港股（香港交易所主板与创业板），同样按市场命名：只有模拟盘，走 Trade 内的撮合，没有实盘通道。
	ExchangeHKEX Exchange = "hkex"
	// ExchangeUSStock 是美股（纽交所、纳斯达克等），按市场命名、不按某一家交易所：只有模拟盘，走 Trade 内的撮合，没有实盘通道。
	ExchangeUSStock Exchange = "usstock"
)

// SwapSettlementAsset 返回交易所永续合约（SWAP）唯一支持的结算资产：
// binance / okx 为 USDT，hyperliquid 为 USDC；其他场所返回 ("", false)。
// 放在 exchange 包内作为无循环依赖的纯函数，供 domain/tradingaccount、execution 与 infra/store 共用。
func SwapSettlementAsset(exchangeName string) (string, bool) {
	switch Exchange(strings.ToLower(strings.TrimSpace(exchangeName))) {
	case ExchangeBinance, ExchangeOKX:
		return "USDT", true
	case ExchangeHyperliquid:
		return "USDC", true
	default:
		return "", false
	}
}

// Valid 只检查非空。是否支持由 execution.Registry 判断，新增场所不用改这里。
func (e Exchange) Valid() bool {
	return e != ExchangeUnspecified
}

// MarketType 是市场类型：spot 现货、swap 永续、equity 股票。
type MarketType string

const (
	MarketTypeUnspecified MarketType = ""
	MarketTypeSpot        MarketType = "spot"
	MarketTypeSwap        MarketType = "swap"
	MarketTypeEquity      MarketType = "equity"
)

func (m MarketType) Valid() bool {
	_, ok := marketRules[m]
	return ok
}

// AccountMode 是加密货币实盘账户的类型，只由交易所检测写入；模拟盘和股票账户没有。
type AccountMode string

const (
	AccountModeUnspecified            AccountMode = ""
	AccountModeBinancePortfolioMargin AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	AccountModeBinanceStandard        AccountMode = "BINANCE_STANDARD"
	AccountModeOKXUnified             AccountMode = "OKX_UNIFIED"
)

// Valid 允许空值：账户类型在检测之前、以及模拟盘和股票账户上都是空串。
func (m AccountMode) Valid() bool {
	switch m {
	case AccountModeUnspecified, AccountModeBinancePortfolioMargin, AccountModeBinanceStandard, AccountModeOKXUnified:
		return true
	default:
		return false
	}
}

// Wallet 是余额所在的钱包。币安普通账户有现货、合约两个钱包，统一账户有杠杆、统一两个钱包，
// OKX 和模拟盘只有一个统一钱包。
type Wallet string

const (
	WalletUnspecified Wallet = ""
	WalletSpot        Wallet = "SPOT"
	WalletFutures     Wallet = "FUTURES"
	WalletMargin      Wallet = "MARGIN"
	WalletUnified     Wallet = "UNIFIED"
)

func (w Wallet) Valid() bool {
	return w == WalletSpot || w == WalletFutures || w == WalletMargin || w == WalletUnified
}

// WalletFor 返回某个市场的资金所在的钱包：
// 币安普通账户 SPOT→SPOT、SWAP→FUTURES；币安统一账户 SPOT→MARGIN、SWAP→UNIFIED；OKX 统一账户和模拟盘都是 UNIFIED。
// 账户类型还没检测出来（空串）时，OKX 按统一账户，其余按币安普通账户的口径，与适配器当前输出的钱包一致。
func WalletFor(name Exchange, mode AccountMode, market MarketType) Wallet {
	if mode == AccountModeUnspecified && name == ExchangeOKX {
		mode = AccountModeOKXUnified
	}
	switch mode {
	case AccountModeOKXUnified:
		return WalletUnified
	case AccountModeBinancePortfolioMargin:
		if market == MarketTypeSwap {
			return WalletUnified
		}
		return WalletMargin
	default:
		if market == MarketTypeSwap {
			return WalletFutures
		}
		return WalletSpot
	}
}

type ExecutionMode string

const (
	ExecutionModeUnspecified ExecutionMode = ""
	ExecutionModePaper       ExecutionMode = "PAPER"
	ExecutionModeLive        ExecutionMode = "LIVE"
)

func (m ExecutionMode) Valid() bool {
	return m == ExecutionModePaper || m == ExecutionModeLive
}

type AccountEnvironment string

const (
	AccountEnvironmentUnspecified AccountEnvironment = ""
	AccountEnvironmentPaper       AccountEnvironment = "PAPER"
	AccountEnvironmentTestnet     AccountEnvironment = "TESTNET"
	AccountEnvironmentProduction  AccountEnvironment = "PRODUCTION"
)

func (e AccountEnvironment) Valid() bool {
	return e == AccountEnvironmentPaper ||
		e == AccountEnvironmentTestnet ||
		e == AccountEnvironmentProduction
}

func (e AccountEnvironment) ValidLive() bool {
	return e == AccountEnvironmentTestnet || e == AccountEnvironmentProduction
}

type MarginMode string

const (
	MarginModeUnspecified MarginMode = ""
	MarginModeCross       MarginMode = "CROSS"
	// MarginModeIsolated 只用来标记交易所账户里的逐仓持仓：moox 只支持全仓，逐仓持仓不入投影，
	// 只用来提示并暂停账户所在组合的自动执行（见 SplitIsolated）。
	MarginModeIsolated MarginMode = "ISOLATED"
)

// SplitIsolated 把逐仓持仓从持仓列表里拆出来：返回全仓持仓和逐仓持仓。
func SplitIsolated(positions []Position) (cross, isolated []Position) {
	for _, position := range positions {
		if position.MarginMode == MarginModeIsolated {
			isolated = append(isolated, position)
		} else {
			cross = append(cross, position)
		}
	}
	return cross, isolated
}

type OrderType string

const (
	OrderTypeUnspecified OrderType = ""
	OrderTypeMarket      OrderType = "MARKET"
	OrderTypeLimit       OrderType = "LIMIT"
)

type TimeInForce string

const (
	TimeInForceUnspecified TimeInForce = ""
	TimeInForceGTC         TimeInForce = "GTC"
	TimeInForceIOC         TimeInForce = "IOC"
	TimeInForceFOK         TimeInForce = "FOK"
)

func (t TimeInForce) ValidForLimit() bool {
	return t == TimeInForceGTC || t == TimeInForceIOC || t == TimeInForceFOK
}

// FillPolicy is the domain-level lifetime policy for a LIMIT order. Adapters
// translate it to their Exchange-native time-in-force or order-type field.
type FillPolicy string

const (
	FillPolicyUnspecified FillPolicy = ""
	FillPolicyGTC         FillPolicy = "GTC"
	FillPolicyIOC         FillPolicy = "IOC"
	FillPolicyFOK         FillPolicy = "FOK"
)

func (p FillPolicy) ValidForLimit() bool {
	return p == FillPolicyGTC || p == FillPolicyIOC || p == FillPolicyFOK
}

type Side string

const (
	SideUnspecified Side = ""
	SideBuy         Side = "BUY"
	SideSell        Side = "SELL"
)

func (s Side) Valid() bool {
	return s == SideBuy || s == SideSell
}

type PositionSide string

const (
	PositionSideUnspecified PositionSide = ""
	PositionSideNet         PositionSide = "NET"
)

type AccountStatus string

const (
	AccountStatusEnabled  AccountStatus = "ENABLED"
	AccountStatusDisabled AccountStatus = "DISABLED"
	AccountStatusError    AccountStatus = "ERROR"
)

type OrderStatus string

const (
	OrderStatusSubmitUnknown     OrderStatus = "SUBMIT_UNKNOWN"
	OrderStatusOpen              OrderStatus = "OPEN"
	OrderStatusPartiallyFilled   OrderStatus = "PARTIALLY_FILLED"
	OrderStatusFilled            OrderStatus = "FILLED"
	OrderStatusCanceled          OrderStatus = "CANCELED"
	OrderStatusPartiallyCanceled OrderStatus = "PARTIALLY_CANCELED"
	OrderStatusRejected          OrderStatus = "REJECTED"
	OrderStatusExpired           OrderStatus = "EXPIRED"
)

type Credential struct {
	APIKey     string
	APISecret  string
	Passphrase string
	// Extra 放场所特有的配置，比如券商账号和网关地址。
	Extra map[string]string
}

type AccountConfig struct {
	TradingAccountID string
	Exchange         Exchange
	// Markets 是账户已开通的市场。同时开通多个市场时，注册表为每个市场各绑一个单市场适配器，
	// 交给 execution.MultiMarket 按标的所属市场路由；单市场适配器拿到的配置里只有一个市场。
	Markets       []MarketType
	ExecutionMode ExecutionMode
	// AccountMode 是检测出来的账户类型（币安统一账户或普通账户、OKX 统一账户）；模拟盘为空。
	AccountMode     AccountMode
	Environment     AccountEnvironment
	SettlementAsset string
	MarginMode      MarginMode
	// CreatedAt 之前的成交不入账，适配器不用为它们多查一次订单。
	CreatedAt time.Time
}

// Market 返回单市场适配器所服务的市场；开通了多个市场（或没有）时返回空串。
func (c AccountConfig) Market() MarketType {
	if len(c.Markets) != 1 {
		return MarketTypeUnspecified
	}
	return c.Markets[0]
}

type Instrument struct {
	Exchange             Exchange
	MarketType           MarketType
	ExchangeSymbol       string
	InstrumentID         string
	BaseAsset            string
	QuoteAsset           string
	SettlementAsset      string
	Linear               bool
	ContractValue        shared.Decimal
	ContractValueAsset   string
	ExchangeQuantityStep shared.Decimal
	MinExchangeQuantity  shared.Decimal
	PriceTick            shared.Decimal
	MinNotional          shared.Decimal
	// MaxBuyPriceRatio、MinSellPriceRatio 是交易所的价格偏离限制（币安 PERCENT_PRICE / PERCENT_PRICE_BY_SIDE）：
	// 买单限价不得高于参考价 × MaxBuyPriceRatio，卖单不得低于参考价 × MinSellPriceRatio；为 0 表示交易所没有给出。
	MaxBuyPriceRatio  shared.Decimal
	MinSellPriceRatio shared.Decimal
	Status            string
	ExchangeUpdatedAt time.Time
	// Malformed 为真表示交易所返回的这一条内容不全（价位、步长、名称缺失或无效），只有代码可用：标的表沿用库里的旧记录，
	// 不更新、也不当成已下架。
	Malformed bool
}

// MinNotionalAt 返回在某个价格下的最小下单名义金额：交易所给了最小名义金额（币安）就用它；
// 没有（OKX）就用最小下单量折算：minSz × 合约面值 × 价格（现货合约面值为 1；永续要乘 ctVal，漏掉会差几个数量级）。
// 最小下单量和合约面值缺失时返回 0，表示没有可用的下限。
func (i Instrument) MinNotionalAt(price shared.Decimal) shared.Decimal {
	// 整手交易的市场（股票）没有最小名义金额：零股卖单的金额本来就低于“最小数量 × 价格”。
	if RuleFor(i.MarketType).BoardLot {
		return shared.Zero()
	}
	if i.MinNotional.Cmp(shared.Zero()) > 0 {
		return i.MinNotional
	}
	if price.Cmp(shared.Zero()) <= 0 || i.MinExchangeQuantity.Cmp(shared.Zero()) <= 0 {
		return shared.Zero()
	}
	contractValue := i.ContractValue
	if contractValue.Cmp(shared.Zero()) <= 0 {
		contractValue = shared.MustDecimal("1")
	}
	return i.MinExchangeQuantity.Mul(contractValue).Mul(price)
}

type AssetBalance struct {
	Wallet    Wallet
	Asset     string
	Available shared.Decimal
	Locked    shared.Decimal
	Total     shared.Decimal
	// Borrowed 是借款（统一账户的杠杆钱包），没有借款的钱包为零。
	Borrowed shared.Decimal
	// Transferable 是这个钱包里这个资产最多能划转出去的数量（币安普通账户合约钱包的 maxWithdrawAmount，
	// 官方说明为 “Maximum transferable/withdrawable amount”）。它和可用余额不是一回事：持仓浮盈、多资产模式下
	// 可用余额可以大于允许转出的数量。没有这个概念的钱包为零；只用于划转，不进入快照存储。
	Transferable shared.Decimal
}

type AccountSnapshot struct {
	Balances          []AssetBalance
	Equity            shared.Decimal
	AvailableFunds    shared.Decimal
	UsedMargin        shared.Decimal
	MaintenanceMargin shared.Decimal
	UnrealizedPnL     shared.Decimal
	// ExchangeEquity 是交易所给的总权益，只用于展示核对，不参与换算。
	ExchangeEquity shared.Decimal
	// UniMMR 是交易所给的统一账户维持保证金率（币安 papi account 的 uniMMR，零表示没有）。保证金率风控直接用它比阈值：
	// 它的分子是计入抵押率、再扣掉挂单浮亏（openLoss）后的调整后权益，自己用 accountEquity ÷ accountMaintMargin 算可能偏高。
	UniMMR            shared.Decimal
	ExchangeUpdatedAt time.Time
	// WalletUpdatedAt 是各钱包余额的读取时间；同时读多个市场的适配器按钱包记录，没有记录的钱包按 ExchangeUpdatedAt 算。
	WalletUpdatedAt map[Wallet]time.Time
	Present         AccountSnapshotPresence
	RequiresSync    bool
}

type AccountSnapshotPresence struct {
	Balances          bool
	Equity            bool
	AvailableFunds    bool
	UsedMargin        bool
	MaintenanceMargin bool
	UnrealizedPnL     bool
}

type Position struct {
	TradingAccountID  string
	Market            MarketType
	InstrumentID      string
	ExchangeSymbol    string
	PositionSide      PositionSide
	SignedQuantity    shared.Decimal
	EntryPrice        shared.Decimal
	MarkPrice         shared.Decimal
	Leverage          shared.Decimal
	MarginMode        MarginMode
	UsedMargin        shared.Decimal
	LiquidationPrice  shared.Decimal
	UnrealizedPnL     shared.Decimal
	RealizedPnL       shared.Decimal
	ExchangeUpdatedAt time.Time
}

type OrderRequest struct {
	ClientOrderID string
	// Market 是标的所属的市场：同一个账户的现货、合约代码相同（BTCUSDT），下单必须说明是哪个市场。
	Market         MarketType
	ExchangeSymbol string
	OrderType      OrderType
	FillPolicy     FillPolicy
	Side           Side
	PositionSide   PositionSide
	Quantity       shared.Decimal
	LimitPrice     *shared.Decimal
	ReferencePrice shared.Decimal
	ReduceOnly     bool
}

func (r OrderRequest) EffectiveFillPolicy() FillPolicy {
	return r.FillPolicy
}

func (r OrderRequest) NativeTimeInForce() TimeInForce {
	return TimeInForce(r.EffectiveFillPolicy())
}

// CancelOrderRequest 描述一次撤单请求。交易所订单号非空时优先按交易所订单号撤单
// （网页或 App 手工挂单可能没有客户端订单号），为空时回退按客户端订单号撤单。
type CancelOrderRequest struct {
	Symbol          SymbolKey
	ClientOrderID   string
	ExchangeOrderID string
}

type Order struct {
	ExchangeOrderID string
	ClientOrderID   string
	Market          MarketType
	ExchangeSymbol  string
	OrderType       OrderType
	TimeInForce     TimeInForce
	Side            Side
	PositionSide    PositionSide
	Quantity        shared.Decimal
	LimitPrice      *shared.Decimal
	FilledQuantity  shared.Decimal
	AveragePrice    shared.Decimal
	ReduceOnly      bool
	Status          OrderStatus
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type Fill struct {
	ExchangeTradeID string
	ExchangeOrderID string
	ClientOrderID   string
	Market          MarketType
	ExchangeSymbol  string
	Side            Side
	PositionSide    PositionSide
	Quantity        shared.Decimal
	Price           shared.Decimal
	// Fee is a signed cost: positive charges funds, negative credits a rebate.
	Fee             shared.Decimal
	FeeAsset        string
	RealizedPnL     shared.Decimal
	SettlementAsset string
	LiquidityRole   string
	TradedAt        time.Time
}
