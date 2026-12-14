package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

const (
	smokeSpaceID = "trade-testnet-smoke"
	confirmEnv   = "MOOX_TRADE_TESTNET_CONFIRM"
	marketBoth   = "both"
)

type smokeOptions struct {
	Phase              string
	Exchange           exchange.Exchange
	Environment        exchange.AccountEnvironment
	AccountMode        exchange.AccountMode
	SecretID           string
	Database           string
	State              string
	Config             string
	ExchangeSymbol     string
	SwapExchangeSymbol string
	MaxNotional        shared.Decimal
	SwapMaxNotional    shared.Decimal
	MarketType         exchange.MarketType
	MarketSelection    string
	ExerciseFill       bool
}

func (o smokeOptions) activeMarkets() []exchange.MarketType {
	if o.MarketSelection == marketBoth {
		return []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap}
	}
	return []exchange.MarketType{o.MarketType}
}

func (o smokeOptions) symbolFor(market exchange.MarketType) string {
	if o.MarketSelection == marketBoth && market == exchange.MarketTypeSwap {
		return o.SwapExchangeSymbol
	}
	return o.ExchangeSymbol
}

func (o smokeOptions) maxNotionalFor(market exchange.MarketType) shared.Decimal {
	if o.MarketSelection == marketBoth && market == exchange.MarketTypeSwap {
		return o.SwapMaxNotional
	}
	return o.MaxNotional
}

func (o smokeOptions) validatorMaxNotional() shared.Decimal {
	if o.MarketSelection == marketBoth && o.SwapMaxNotional.Cmp(o.MaxNotional) > 0 {
		return o.SwapMaxNotional
	}
	return o.MaxNotional
}

func parseOptions(args []string, getenv func(string) string) (smokeOptions, error) {
	var options smokeOptions
	flags := flag.NewFlagSet("testnet-smoke", flag.ContinueOnError)
	var exchangeName string
	var maxNotional, swapMaxNotional string
	var market, environment, accountMode string
	flags.StringVar(&options.Phase, "phase", "", "submit, recover or facts")
	flags.StringVar(&market, "market", "spot", "market to exercise: spot, swap or both (OKX 单账户双市场与币安统一账户只读核对使用 both)")
	flags.StringVar(&environment, "environment", "TESTNET", "facts phase: TESTNET or PRODUCTION")
	flags.StringVar(&accountMode, "account-mode", "", "facts phase optional account mode: BINANCE_STANDARD, BINANCE_PORTFOLIO_MARGIN, OKX_UNIFIED")
	flags.StringVar(&exchangeName, "exchange", "", "binance or okx")
	flags.StringVar(&options.SecretID, "secret-id", "", "Admin Exchange Secret ID")
	flags.StringVar(&options.Database, "database", "", "isolated Trade SQLite database")
	flags.StringVar(&options.State, "state", "", "restart state file")
	flags.StringVar(&options.Config, "config", "", "已部署 trade 单元的配置文件，默认读环境变量 MOOX_TRADE_TESTNET_CONFIG")
	flags.StringVar(&options.ExchangeSymbol, "exchange-symbol", "", "testnet native exchange symbol (spot symbol when --market both)")
	flags.StringVar(&options.SwapExchangeSymbol, "swap-exchange-symbol", "", "testnet native swap symbol when --market both")
	flags.StringVar(&maxNotional, "max-notional", "20", "maximum test order quote notional (spot cap when --market both)")
	flags.StringVar(&swapMaxNotional, "swap-max-notional", "250", "maximum swap test order quote notional when --market both")
	flags.BoolVar(&options.ExerciseFill, "exercise-fill", false, "submit phase: execute minimum-size swap market buy+close to verify fill stream, position sync and live margin ratio")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	options.Phase = strings.ToLower(strings.TrimSpace(options.Phase))
	if options.Config == "" && getenv != nil {
		options.Config = getenv("MOOX_TRADE_TESTNET_CONFIG")
	}
	readOnly := options.Phase == "facts"
	if !readOnly && (getenv == nil || getenv(confirmEnv) != "YES") {
		return options, fmt.Errorf("SKIP: refusing real orders without %s=YES", confirmEnv)
	}
	if !readOnly && options.Phase != "submit" && options.Phase != "recover" {
		return options, errors.New("phase must be submit, recover or facts")
	}
	options.Exchange = exchange.Exchange(strings.ToLower(strings.TrimSpace(exchangeName)))
	if options.Exchange != exchange.ExchangeBinance &&
		options.Exchange != exchange.ExchangeOKX {
		return options, errors.New("exchange must be binance or okx")
	}
	selection := strings.ToLower(strings.TrimSpace(market))
	switch selection {
	case string(exchange.MarketTypeSpot):
		options.MarketType = exchange.MarketTypeSpot
		options.MarketSelection = selection
	case string(exchange.MarketTypeSwap):
		options.MarketType = exchange.MarketTypeSwap
		options.MarketSelection = selection
	case marketBoth:
		options.MarketSelection = marketBoth
		if !readOnly && options.Exchange != exchange.ExchangeOKX {
			return options, errors.New("market=both for submit/recover is only supported on okx WholeAccount")
		}
	default:
		return options, errors.New("market must be spot, swap or both")
	}
	options.Environment = exchange.AccountEnvironmentTestnet
	if strings.TrimSpace(options.SecretID) == "" {
		return options, errors.New("SKIP: Exchange Testnet secret ID is required")
	}
	if mode := strings.ToUpper(strings.TrimSpace(accountMode)); mode != "" {
		parsedMode := exchange.AccountMode(mode)
		switch parsedMode {
		case exchange.AccountModeBinanceStandard, exchange.AccountModeBinancePortfolioMargin, exchange.AccountModeOKXUnified:
			options.AccountMode = parsedMode
		default:
			return options, fmt.Errorf("unsupported account-mode %q", accountMode)
		}
	}
	if options.ExchangeSymbol == "" {
		switch {
		case options.Exchange == exchange.ExchangeBinance:
			options.ExchangeSymbol = "BTCUSDT"
		case options.MarketSelection == string(exchange.MarketTypeSwap):
			options.ExchangeSymbol = "BTC-USDT-SWAP"
		default:
			options.ExchangeSymbol = "BTC-USDT"
		}
	}
	if options.MarketSelection == marketBoth && options.SwapExchangeSymbol == "" {
		if options.Exchange == exchange.ExchangeBinance {
			options.SwapExchangeSymbol = "BTCUSDT"
		} else {
			options.SwapExchangeSymbol = "BTC-USDT-SWAP"
		}
	}
	if readOnly {
		// 只读阶段不写库也不下单，可以用生产密钥核对真实接口；环境写错不能悄悄落到生产端点，必须是 TESTNET 或 PRODUCTION。
		options.Environment = exchange.AccountEnvironment(strings.ToUpper(strings.TrimSpace(environment)))
		if options.Environment != exchange.AccountEnvironmentTestnet && options.Environment != exchange.AccountEnvironmentProduction {
			return options, errors.New("environment must be TESTNET or PRODUCTION")
		}
		if options.AccountMode == exchange.AccountModeBinancePortfolioMargin && options.Environment != exchange.AccountEnvironmentProduction {
			return options, errors.New("BINANCE_PORTFOLIO_MARGIN facts requires --environment PRODUCTION")
		}
		return options, nil
	}
	if strings.TrimSpace(options.Database) == "" {
		return options, errors.New("isolated Trade database path is required")
	}
	if strings.TrimSpace(options.State) == "" {
		return options, errors.New("restart state path is required")
	}
	var err error
	options.MaxNotional, err = shared.ParseDecimal(maxNotional)
	if err != nil || options.MaxNotional.Cmp(shared.Zero()) <= 0 {
		return options, errors.New("max-notional must be a positive decimal")
	}
	if options.MarketSelection == marketBoth {
		options.SwapMaxNotional, err = shared.ParseDecimal(swapMaxNotional)
		if err != nil || options.SwapMaxNotional.Cmp(shared.Zero()) <= 0 {
			return options, errors.New("swap-max-notional must be a positive decimal")
		}
	}
	if options.ExerciseFill && !containsMarket(options.activeMarkets(), exchange.MarketTypeSwap) {
		return options, errors.New("exercise-fill requires swap or both market")
	}
	return options, nil
}

func containsMarket(markets []exchange.MarketType, target exchange.MarketType) bool {
	for _, market := range markets {
		if market == target {
			return true
		}
	}
	return false
}

// passiveOrder 是被动测试单：价格比参考价低 10%，不会成交。Quantity 是基础资产数量（下单命令用的单位）。
type passiveOrder struct {
	Price    shared.Decimal
	Quantity shared.Decimal
}

// planPassiveBuy 按交易所规则规划被动买单。quantityStep、minQuantity 是交易所数量单位（OKX 永续是张），
// contractValue 是每张折合的基础资产数量（现货和币安合约为 1，缺失按 1）；名义金额 = 价格 × 数量 × 合约面值，
// 不能漏掉合约面值，否则永续的安全上限差几个数量级。最小名义金额按挂单价算，安全上限按参考价比，
// 都与下单校验一致：上限按挂单价比会出现规划能过、校验拒单的情况。
func planPassiveBuy(
	reference shared.Decimal,
	priceTick shared.Decimal,
	quantityStep shared.Decimal,
	minQuantity shared.Decimal,
	minNotional shared.Decimal,
	contractValue shared.Decimal,
	maxNotional shared.Decimal,
) (passiveOrder, error) {
	if reference.Cmp(shared.Zero()) <= 0 ||
		priceTick.Cmp(shared.Zero()) <= 0 ||
		quantityStep.Cmp(shared.Zero()) <= 0 ||
		minQuantity.Cmp(shared.Zero()) <= 0 ||
		maxNotional.Cmp(shared.Zero()) <= 0 {
		return passiveOrder{}, errors.New("invalid test order constraints")
	}
	if contractValue.Cmp(shared.Zero()) <= 0 {
		contractValue = shared.MustDecimal("1")
	}
	price := shared.FloorToStep(reference.Mul(shared.MustDecimal("0.9")), priceTick)
	if price.Cmp(shared.Zero()) <= 0 {
		return passiveOrder{}, errors.New("passive test price rounded to zero")
	}
	quantity := ceilToStep(minQuantity, quantityStep)
	if minNotional.Cmp(shared.Zero()) > 0 {
		required := ceilToStep(minNotional.Div(price.Mul(contractValue)), quantityStep)
		if required.Cmp(quantity) > 0 {
			quantity = required
		}
	}
	base := quantity.Mul(contractValue)
	notional := reference.Mul(base)
	if notional.Cmp(maxNotional) > 0 {
		return passiveOrder{}, fmt.Errorf(
			"minimum test order notional %s exceeds safety cap %s",
			notional,
			maxNotional,
		)
	}
	return passiveOrder{Price: price, Quantity: base}, nil
}

// planMarketBuy 按交易所规则规划最小可成交市价买单（返回基础资产数量），用于演练成交回报、持仓同步与保证金率读数。
func planMarketBuy(
	reference shared.Decimal,
	quantityStep shared.Decimal,
	minQuantity shared.Decimal,
	minNotional shared.Decimal,
	contractValue shared.Decimal,
	maxNotional shared.Decimal,
) (shared.Decimal, error) {
	if reference.Cmp(shared.Zero()) <= 0 ||
		quantityStep.Cmp(shared.Zero()) <= 0 ||
		minQuantity.Cmp(shared.Zero()) <= 0 ||
		maxNotional.Cmp(shared.Zero()) <= 0 {
		return shared.Zero(), errors.New("invalid test market order constraints")
	}
	if contractValue.Cmp(shared.Zero()) <= 0 {
		contractValue = shared.MustDecimal("1")
	}
	quantity := ceilToStep(minQuantity, quantityStep)
	if minNotional.Cmp(shared.Zero()) > 0 {
		// 按略低于参考价的保守价反算最小名义金额所需张数，防止轻微波动触发交易所最小名义拒单。
		conservative := reference.Mul(shared.MustDecimal("0.98"))
		required := ceilToStep(minNotional.Div(conservative.Mul(contractValue)), quantityStep)
		if required.Cmp(quantity) > 0 {
			quantity = required
		}
	}
	base := quantity.Mul(contractValue)
	notional := reference.Mul(base)
	if notional.Cmp(maxNotional) > 0 {
		return shared.Zero(), fmt.Errorf(
			"minimum test market order notional %s exceeds safety cap %s",
			notional,
			maxNotional,
		)
	}
	return base, nil
}

func ceilToStep(value, step shared.Decimal) shared.Decimal {
	ratio := value.Div(step)
	rat := new(big.Rat)
	rat.SetString(ratio.String())
	quotient, remainder := new(big.Int).QuoRem(
		rat.Num(),
		rat.Denom(),
		new(big.Int),
	)
	if remainder.Sign() != 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	return step.Mul(shared.MustDecimal(quotient.String()))
}

type smokeOrderState struct {
	MarketType        exchange.MarketType `json:"market_type"`
	InstrumentID      string              `json:"instrument_id"`
	ExchangeSymbol    string              `json:"exchange_symbol"`
	BaseAsset         string              `json:"base_asset"`
	BaselineBaseTotal string              `json:"baseline_base_total"`
	ClientOrderID     string              `json:"client_order_id"`
	OrderID           string              `json:"order_id"`
	ExchangeOrderID   string              `json:"exchange_order_id"`
}

type smokeState struct {
	Version          int                         `json:"version"`
	Exchange         exchange.Exchange           `json:"exchange"`
	Environment      exchange.AccountEnvironment `json:"environment"`
	MarketSelection  string                      `json:"market_selection"`
	SpaceID          string                      `json:"space_id"`
	AccountID        string                      `json:"account_id"`
	LogicalAccountID string                      `json:"logical_account_id"`
	Orders           []smokeOrderState           `json:"orders"`
}

func writeState(path string, state smokeState) error {
	if err := validateState(state, state.Exchange, state.MarketSelection); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".testnet-smoke-state-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(raw); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func readState(path string, expected exchange.Exchange, marketSelection string) (smokeState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return smokeState{}, err
	}
	var state smokeState
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return smokeState{}, err
	}
	if err := validateState(state, expected, marketSelection); err != nil {
		return smokeState{}, err
	}
	return state, nil
}

func validateState(state smokeState, expected exchange.Exchange, marketSelection string) error {
	if state.Version != 2 {
		return errors.New("unsupported smoke state version")
	}
	if state.Environment != exchange.AccountEnvironmentTestnet {
		return errors.New("smoke state must be TESTNET")
	}
	if state.Exchange != expected {
		return errors.New("smoke state exchange mismatch")
	}
	if state.MarketSelection != marketSelection ||
		(marketSelection != string(exchange.MarketTypeSpot) &&
			marketSelection != string(exchange.MarketTypeSwap) &&
			marketSelection != marketBoth) {
		return errors.New("smoke state market mismatch")
	}
	if state.SpaceID != smokeSpaceID ||
		strings.TrimSpace(state.AccountID) == "" ||
		strings.TrimSpace(state.LogicalAccountID) == "" ||
		len(state.Orders) == 0 {
		return errors.New("smoke state is incomplete")
	}
	seenMarkets := make(map[exchange.MarketType]struct{}, len(state.Orders))
	for _, order := range state.Orders {
		if order.MarketType != exchange.MarketTypeSpot && order.MarketType != exchange.MarketTypeSwap {
			return errors.New("smoke state order market invalid")
		}
		if marketSelection != marketBoth && string(order.MarketType) != marketSelection {
			return errors.New("smoke state market mismatch")
		}
		if _, dup := seenMarkets[order.MarketType]; dup {
			return errors.New("smoke state contains duplicate market order")
		}
		seenMarkets[order.MarketType] = struct{}{}
		if strings.TrimSpace(order.InstrumentID) == "" ||
			strings.TrimSpace(order.ExchangeSymbol) == "" ||
			strings.TrimSpace(order.BaseAsset) == "" ||
			strings.TrimSpace(order.BaselineBaseTotal) == "" ||
			strings.TrimSpace(order.ClientOrderID) == "" ||
			strings.TrimSpace(order.OrderID) == "" {
			return errors.New("smoke state is incomplete")
		}
		if _, err := shared.ParseDecimal(order.BaselineBaseTotal); err != nil {
			return errors.New("smoke state baseline is not a decimal")
		}
	}
	return nil
}
