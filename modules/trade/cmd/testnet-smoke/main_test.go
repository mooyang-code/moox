package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/okx"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/wiring"
)

func TestParseOptionsRequiresExplicitConfirmation(t *testing.T) {
	_, err := parseOptions(
		[]string{"--phase", "submit", "--exchange", "binance", "--secret-id", "secret-1"},
		func(string) string { return "" },
	)
	if err == nil || !strings.Contains(err.Error(), "MOOX_TRADE_TESTNET_CONFIRM=YES") {
		t.Fatalf("parseOptions() error = %v", err)
	}
}

func TestParseOptionsPinsTestnetAndRejectsUnsupportedExchange(t *testing.T) {
	env := func(key string) string {
		if key == "MOOX_TRADE_TESTNET_CONFIRM" {
			return "YES"
		}
		return ""
	}
	_, err := parseOptions(
		[]string{"--phase", "submit", "--exchange", "COINBASE", "--secret-id", "secret-1"},
		env,
	)
	if err == nil || !strings.Contains(err.Error(), "binance or okx") {
		t.Fatalf("parseOptions() error = %v", err)
	}

	options, err := parseOptions(
		[]string{
			"--phase", "submit",
			"--exchange", "okx",
			"--market", "both",
			"--exercise-fill",
			"--secret-id", "secret-1",
			"--database", filepath.Join(t.TempDir(), "trade.db"),
			"--state", filepath.Join(t.TempDir(), "state.json"),
		},
		env,
	)
	if err != nil {
		t.Fatal(err)
	}
	if options.Exchange != exchange.ExchangeOKX ||
		options.Environment != exchange.AccountEnvironmentTestnet ||
		options.MarketSelection != marketBoth ||
		options.ExchangeSymbol != "BTC-USDT" ||
		options.SwapExchangeSymbol != "BTC-USDT-SWAP" ||
		!options.ExerciseFill ||
		options.validatorMaxNotional().String() != "250" {
		t.Fatalf("options = %+v", options)
	}

	// 币安测试网现货与合约是两套独立域名与密钥，submit/recover 不允许 --market both。
	_, err = parseOptions(
		[]string{
			"--phase", "submit", "--exchange", "binance", "--market", "both",
			"--secret-id", "secret-1",
			"--database", filepath.Join(t.TempDir(), "trade.db"),
			"--state", filepath.Join(t.TempDir(), "state.json"),
		},
		env,
	)
	if err == nil || !strings.Contains(err.Error(), "only supported on okx") {
		t.Fatalf("binance both submit error = %v", err)
	}

	// 币安统一账户只读 facts 允许 PRODUCTION + --market both。
	pm, err := parseOptions(
		[]string{
			"--phase", "facts", "--exchange", "binance",
			"--environment", "PRODUCTION",
			"--account-mode", "BINANCE_PORTFOLIO_MARGIN",
			"--market", "both",
			"--secret-id", "pm-secret",
		},
		nil,
	)
	if err != nil || pm.AccountMode != exchange.AccountModeBinancePortfolioMargin ||
		pm.MarketSelection != marketBoth || pm.SwapExchangeSymbol != "BTCUSDT" {
		t.Fatalf("pm facts options = %+v, err = %v", pm, err)
	}
}

func TestPlanPassiveBuyRoundsToRulesAndCapsExposure(t *testing.T) {
	plan, err := planPassiveBuy(
		shared.MustDecimal("100"),
		shared.MustDecimal("0.1"),
		shared.MustDecimal("0.001"),
		shared.MustDecimal("0.001"),
		shared.MustDecimal("5"),
		shared.MustDecimal("1"),
		shared.MustDecimal("20"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Price.String() != "90" || plan.Quantity.String() != "0.056" {
		t.Fatalf("plan = price %s quantity %s", plan.Price, plan.Quantity)
	}
	if shared.MustDecimal("100").Mul(plan.Quantity).Cmp(shared.MustDecimal("20")) > 0 {
		t.Fatalf("plan notional exceeds cap: %+v", plan)
	}
}

func TestPlanMarketBuyRespectsContractValueAndSafetyCap(t *testing.T) {
	qty, err := planMarketBuy(
		shared.MustDecimal("90000"),
		shared.MustDecimal("0.01"),
		shared.MustDecimal("0.01"),
		shared.Zero(),
		shared.MustDecimal("0.01"),
		shared.MustDecimal("250"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if qty.String() != "0.0001" {
		t.Fatalf("qty = %s, want 0.0001", qty)
	}
	_, err = planMarketBuy(
		shared.MustDecimal("90000"),
		shared.MustDecimal("1"),
		shared.MustDecimal("1"),
		shared.Zero(),
		shared.MustDecimal("0.01"),
		shared.MustDecimal("250"),
	)
	if err == nil || !strings.Contains(err.Error(), "safety cap") {
		t.Fatalf("expected safety cap error, got %v", err)
	}
}

// 下单校验按参考价比单笔名义上限：上限落在“挂单价名义”和“参考价名义”之间时，规划必须拒绝，不能放行后被拒单。
func TestPlanPassiveBuyCapsReferenceNotionalLikeValidator(t *testing.T) {
	// 参考价 100、挂单价 90、最小 1 个：挂单价名义 90 在上限 95 以内，参考价名义 100 超了。
	_, err := planPassiveBuy(
		shared.MustDecimal("100"), shared.MustDecimal("0.1"), shared.MustDecimal("1"), shared.MustDecimal("1"),
		shared.Zero(), shared.MustDecimal("1"), shared.MustDecimal("95"),
	)
	if err == nil || !strings.Contains(err.Error(), "safety cap") {
		t.Fatalf("planPassiveBuy() error = %v", err)
	}
}

func TestPlanPassiveBuyRejectsExchangeMinimumAboveSafetyCap(t *testing.T) {
	_, err := planPassiveBuy(
		shared.MustDecimal("100"),
		shared.MustDecimal("0.1"),
		shared.MustDecimal("1"),
		shared.MustDecimal("1"),
		shared.MustDecimal("50"),
		shared.MustDecimal("1"),
		shared.MustDecimal("20"),
	)
	if err == nil || !strings.Contains(err.Error(), "safety cap") {
		t.Fatalf("planPassiveBuy() error = %v", err)
	}
}

func TestSmokeStateRoundTripContainsNoCredentialMaterial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state := smokeState{
		Version:          2,
		Exchange:         exchange.ExchangeOKX,
		Environment:      exchange.AccountEnvironmentTestnet,
		MarketSelection:  marketBoth,
		SpaceID:          smokeSpaceID,
		AccountID:        "testnet-smoke-okx",
		LogicalAccountID: "testnet-smoke-logical-okx",
		Orders: []smokeOrderState{
			{
				MarketType: exchange.MarketTypeSpot, InstrumentID: "BTC-USDT", ExchangeSymbol: "BTC-USDT",
				BaseAsset: "BTC", BaselineBaseTotal: "0", ClientOrderID: "cid-spot", OrderID: "oid-spot", ExchangeOrderID: "eid-spot",
			},
			{
				MarketType: exchange.MarketTypeSwap, InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTC-USDT-SWAP",
				BaseAsset: "BTC", BaselineBaseTotal: "0", ClientOrderID: "cid-swap", OrderID: "oid-swap", ExchangeOrderID: "eid-swap",
			},
		},
	}
	if err := writeState(path, state); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"api_key", "api_secret", "passphrase", "secret_value"} {
		if bytes.Contains(bytes.ToLower(raw), []byte(forbidden)) {
			t.Fatalf("state contains credential field %q: %s", forbidden, raw)
		}
	}
	got, err := readState(path, exchange.ExchangeOKX, marketBoth)
	if err != nil {
		t.Fatal(err)
	}
	if got.Exchange != state.Exchange || got.MarketSelection != state.MarketSelection || !slices.Equal(got.Orders, state.Orders) {
		t.Fatalf("state = %+v, want %+v", got, state)
	}
}

func TestReadStateRejectsProductionOrWrongExchange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{
		"version":2,
		"exchange":"binance",
		"environment":"PRODUCTION",
		"market_selection":"spot",
		"space_id":"trade-testnet-smoke",
		"account_id":"account",
		"logical_account_id":"logical",
		"orders":[{
			"market_type":"spot","instrument_id":"BTC-USDT","exchange_symbol":"BTCUSDT",
			"base_asset":"BTC","baseline_base_total":"0","client_order_id":"cid","order_id":"oid","exchange_order_id":"eid"
		}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readState(path, exchange.ExchangeBinance, "spot"); err == nil ||
		!strings.Contains(err.Error(), "TESTNET") {
		t.Fatalf("readState() error = %v", err)
	}

	valid := smokeState{
		Version: 2, Exchange: exchange.ExchangeBinance,
		Environment: exchange.AccountEnvironmentTestnet, MarketSelection: "spot",
		SpaceID: smokeSpaceID, AccountID: "account", LogicalAccountID: "logical",
		Orders: []smokeOrderState{{
			MarketType: exchange.MarketTypeSpot, InstrumentID: "BTC-USDT", ExchangeSymbol: "BTCUSDT",
			BaseAsset: "BTC", BaselineBaseTotal: "0", ClientOrderID: "cid", OrderID: "oid", ExchangeOrderID: "eid",
		}},
	}
	if err := writeState(path, valid); err != nil {
		t.Fatal(err)
	}
	if _, err := readState(path, exchange.ExchangeOKX, "spot"); err == nil ||
		!strings.Contains(err.Error(), "exchange mismatch") {
		t.Fatalf("readState() error = %v", err)
	}
	valid.Orders[0].BaselineBaseTotal = "not-a-decimal"
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readState(path, exchange.ExchangeBinance, "spot"); err == nil ||
		!strings.Contains(err.Error(), "baseline") {
		t.Fatalf("readState() error = %v", err)
	}
}

func TestSeedSmokeStoreCreatesOnlyTestnetLiveSpotAccount(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	options := smokeOptions{
		Exchange: exchange.ExchangeBinance, Environment: exchange.AccountEnvironmentTestnet,
		SecretID: "binance-testnet", ExchangeSymbol: "BTCUSDT", MarketType: exchange.MarketTypeSpot, MarketSelection: "spot",
	}
	identity, err := seedSmokeStore(ctx, database, options)
	if err != nil {
		t.Fatal(err)
	}
	account, err := database.GetTradingAccountByID(ctx, identity.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	if account.Environment != "TESTNET" || account.ExecutionMode != "LIVE" ||
		!slices.Equal(account.Markets, []string{"spot"}) || account.CredentialSecretID != options.SecretID {
		t.Fatalf("account = %+v", account)
	}
	logical, err := database.GetLogicalAccount(ctx, smokeSpaceID, identity.LogicalAccountID)
	if err != nil {
		t.Fatal(err)
	}
	if !logical.IsPaused() {
		t.Fatalf("logical account = %+v", logical)
	}
	members, err := database.ListLogicalAccountMembers(
		ctx,
		smokeSpaceID,
		identity.LogicalAccountID,
		false,
	)
	if err != nil || len(members) != 1 || members[0].TradingAccountID != identity.AccountID {
		t.Fatalf("members = %+v, err = %v", members, err)
	}
}

func TestSeedSmokeStoreRejectsExistingNonTestnetAccount(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	options := smokeOptions{
		Exchange: exchange.ExchangeBinance, Environment: exchange.AccountEnvironmentTestnet,
		SecretID: "binance-testnet", ExchangeSymbol: "BTCUSDT", MarketType: exchange.MarketTypeSpot, MarketSelection: "spot",
	}
	identity := smokeIdentityFor(options.Exchange, options.MarketSelection)
	if err := database.Transaction(ctx, func(tx *store.Tx) error {
		return tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: smokeSpaceID, TradingAccountID: identity.AccountID,
			Name: "bad", Exchange: "binance", Markets: []string{"spot"},
			ExecutionMode: "LIVE", Environment: "PRODUCTION",
			CredentialSecretID: options.SecretID, SettlementAsset: "USDT",
			Status: "ENABLED"})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := seedSmokeStore(ctx, database, options); err == nil ||
		!strings.Contains(err.Error(), "TESTNET") {
		t.Fatalf("seedSmokeStore() error = %v", err)
	}
}

func TestSmokeWiringValidatesCredentialAndBindsOKXWholeAccount(t *testing.T) {
	_, err := wiring.CredentialFromSecret(accountapp.ExchangeSecret{
		SecretID: "s", Category: "exchange", Exchange: exchange.ExchangeOKX,
		Status: "active", KeyID: "key", SecretValue: "secret",
	}, exchange.ExchangeBinance, "s")
	if err == nil || !strings.Contains(err.Error(), "元数据不匹配") {
		t.Fatalf("CredentialFromSecret() error = %v", err)
	}

	registry := newSmokeRegistry()
	okxConfig := exchange.AccountConfig{
		TradingAccountID: "testnet-smoke-okx",
		Exchange:         exchange.ExchangeOKX,
		Markets:          smokeMarkets(exchange.ExchangeOKX, marketBoth),
		ExecutionMode:    exchange.ExecutionModeLive,
		AccountMode:      exchange.AccountMode(smokeAccountMode(exchange.ExchangeOKX)),
		Environment:      exchange.AccountEnvironmentTestnet,
		SettlementAsset:  "USDT",
		MarginMode:       exchange.MarginModeCross,
	}
	noPass, err := wiring.CredentialFromSecret(accountapp.ExchangeSecret{
		SecretID: "s", Category: "exchange", Exchange: exchange.ExchangeOKX,
		Status: "active", KeyID: "key", SecretValue: "secret",
	}, exchange.ExchangeOKX, "s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Bind(okxConfig, noPass); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("registry.Bind(OKX without passphrase) error = %v", err)
	}

	credential, err := wiring.CredentialFromSecret(accountapp.ExchangeSecret{
		SecretID: "s", Category: "exchange", Exchange: exchange.ExchangeOKX,
		Status: "active", KeyID: "key", SecretValue: "secret",
		ExtraConfig: `{"passphrase":"pass"}`,
	}, exchange.ExchangeOKX, "s")
	if err != nil {
		t.Fatal(err)
	}
	if credential.APIKey != "key" || credential.APISecret != "secret" ||
		credential.Passphrase != "pass" {
		t.Fatalf("credential = %+v", credential)
	}
	adapter, err := registry.Bind(okxConfig, credential)
	if err != nil {
		t.Fatalf("registry.Bind(OKX) error = %v", err)
	}
	if _, ok := adapter.(*okx.Adapter); !ok {
		t.Fatalf("OKX 冒烟适配器应直接绑定单 WholeAccount *okx.Adapter，实际 %T", adapter)
	}
	if _, isMulti := adapter.(*execution.MultiMarket); isMulti {
		t.Fatalf("OKX 冒烟适配器不能再经 MultiMarket 包装")
	}
}

func TestValidateQueriedOrderRequiresStableClientAndExchangeIdentity(t *testing.T) {
	state := smokeOrderState{
		MarketType: exchange.MarketTypeSpot, InstrumentID: "BTC-USDT", ExchangeSymbol: "BTCUSDT",
		BaseAsset: "BTC", BaselineBaseTotal: "0", ClientOrderID: "cid", OrderID: "oid", ExchangeOrderID: "eid",
	}
	order := exchange.Order{Market: exchange.MarketTypeSwap,
		ClientOrderID: "cid", ExchangeOrderID: "eid", ExchangeSymbol: "BTCUSDT",
		Status: exchange.OrderStatusOpen,
	}
	if err := validateQueriedOrder(state, order); err != nil {
		t.Fatal(err)
	}
	order.ClientOrderID = "different"
	if err := validateQueriedOrder(state, order); err == nil ||
		!strings.Contains(err.Error(), "client order ID") {
		t.Fatalf("validateQueriedOrder() error = %v", err)
	}
	order.ClientOrderID = "cid"
	order.ExchangeOrderID = "different"
	if err := validateQueriedOrder(state, order); err == nil ||
		!strings.Contains(err.Error(), "Exchange order ID") {
		t.Fatalf("validateQueriedOrder() error = %v", err)
	}
	state.ExchangeOrderID = ""
	if err := validateQueriedOrder(state, order); err != nil {
		t.Fatalf("unknown-submit state should accept first authoritative ID: %v", err)
	}
}

func TestShellHarnessSkipsNonzeroWithoutConfirmationOrBothSecrets(t *testing.T) {
	script := filepath.Clean(filepath.Join("..", "..", "scripts", "testnet-smoke.sh"))
	dummyConfig := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(dummyConfig, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		env  []string
	}{
		{name: "missing confirmation"},
		{name: "missing secrets", env: []string{"MOOX_TRADE_TESTNET_CONFIRM=YES"}},
		{name: "missing Binance futures testnet secret", env: []string{
			"MOOX_TRADE_TESTNET_CONFIRM=YES", "MOOX_BINANCE_TESTNET_SECRET_ID=s", "MOOX_OKX_TESTNET_SECRET_ID=o",
		}},
		// 仓库里的 config/app.yaml 没有主机 ID 与主机密钥，必须指向已部署 trade 组件的配置。
		{name: "missing deployed trade config", env: []string{
			"MOOX_TRADE_TESTNET_CONFIRM=YES", "MOOX_BINANCE_TESTNET_SECRET_ID=s",
			"MOOX_BINANCE_TESTNET_SWAP_SECRET_ID=w", "MOOX_OKX_TESTNET_SECRET_ID=o",
		}},
		{name: "deployed trade config does not exist", env: []string{
			"MOOX_TRADE_TESTNET_CONFIRM=YES", "MOOX_BINANCE_TESTNET_SECRET_ID=s",
			"MOOX_BINANCE_TESTNET_SWAP_SECRET_ID=w", "MOOX_OKX_TESTNET_SECRET_ID=o",
			"MOOX_TRADE_TESTNET_CONFIG=/nonexistent/moox-trade/config/app.yaml",
		}},
		{name: "precompiled binary not executable", env: []string{
			"MOOX_TRADE_TESTNET_CONFIRM=YES", "MOOX_BINANCE_TESTNET_SECRET_ID=s",
			"MOOX_BINANCE_TESTNET_SWAP_SECRET_ID=w", "MOOX_OKX_TESTNET_SECRET_ID=o",
			"MOOX_TRADE_TESTNET_CONFIG=" + dummyConfig,
			"MOOX_TRADE_TESTNET_BINARY=/nonexistent/testnet-smoke",
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := exec.Command("bash", script)
			command.Env = append([]string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + t.TempDir(),
			}, test.env...)
			output, err := command.CombinedOutput()
			if err == nil {
				t.Fatalf("script succeeded unexpectedly: %s", output)
			}
			if !bytes.Contains(output, []byte("SKIP")) {
				t.Fatalf("script did not report SKIP: %s", output)
			}
		})
	}
}

func TestShellHarnessUsesSecretIDsWholeAccountOKXAndOptionalBinary(t *testing.T) {
	path := filepath.Clean(filepath.Join("..", "..", "scripts", "testnet-smoke.sh"))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, required := range []string{
		"MOOX_BINANCE_TESTNET_SECRET_ID",
		"MOOX_BINANCE_TESTNET_SWAP_SECRET_ID",
		"MOOX_BINANCE_PM_SECRET_ID",
		"MOOX_OKX_TESTNET_SECRET_ID",
		"MOOX_OKX_TESTNET_EXERCISE_FILL",
		"MOOX_TRADE_TESTNET_CONFIG",
		"MOOX_TRADE_TESTNET_BINARY",
		"MOOX_TRADE_TESTNET_SWAP_MAX_NOTIONAL",
		"run_exchange binance spot",
		"run_exchange binance swap",
		"BINANCE_PORTFOLIO_MARGIN",
		"run_okx_whole_account",
		"--market both",
		"--swap-exchange-symbol",
		"--exercise-fill",
		"okx.db",
		"--phase submit",
		"--phase recover",
		"BINANCE PASS submit/query/stream/sync/restart/cleanup",
		"BINANCE SWAP PASS submit/query/stream/sync/restart/cleanup",
		"OKX PASS whole-account/spot+swap/stream/fill/position/margin/restart/cleanup",
	} {
		if !strings.Contains(text, required) {
			t.Errorf("script missing %q", required)
		}
	}
	for _, forbidden := range []string{
		"MOOX_TRADE_TESTNET_API_KEY",
		"MOOX_TRADE_TESTNET_API_SECRET",
		"MOOX_TRADE_TESTNET_ENDPOINT",
		"MOOX_TRADE_TESTNET_OKX_SIMULATED",
		"run_exchange okx spot",
		"run_exchange okx swap",
	} {
		if strings.Contains(text, forbidden) {
			t.Errorf("script retains unsafe or obsolete pattern %q", forbidden)
		}
	}
	if strings.Contains(text, "modules/trade/config/app.yaml\"") {
		t.Error("仓库里的 config/app.yaml 没有主机 ID 与主机密钥，脚本不能再用它")
	}
}

func TestPlanPassiveBuyCountsContractValueInNotional(t *testing.T) {
	// OKX 永续：1 张 = 0.01 BTC，最小 1 张；挂单价 100 × 0.9 = 90，按参考价算名义 = 100 × 1 × 0.01 = 1，在安全上限内。
	plan, err := planPassiveBuy(
		shared.MustDecimal("100"), shared.MustDecimal("0.1"), shared.MustDecimal("1"), shared.MustDecimal("1"),
		shared.Zero(), shared.MustDecimal("0.01"), shared.MustDecimal("20"),
	)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Quantity.String() != "0.01" {
		t.Fatalf("下单数量要折成基础资产数量：%s", plan.Quantity)
	}
	// 漏掉合约面值时（把张数当基础资产）名义会被高估 100 倍：面值 100 的合约最小 1 张名义 10000，必须被安全上限拦住。
	if _, err := planPassiveBuy(
		shared.MustDecimal("100"), shared.MustDecimal("0.1"), shared.MustDecimal("1"), shared.MustDecimal("1"),
		shared.Zero(), shared.MustDecimal("100"), shared.MustDecimal("20"),
	); err == nil || !strings.Contains(err.Error(), "safety cap") {
		t.Fatalf("planPassiveBuy() error = %v", err)
	}
}

func TestParseOptionsDefaultsSymbolPerMarketAndRejectsStock(t *testing.T) {
	env := func(key string) string {
		if key == "MOOX_TRADE_TESTNET_CONFIRM" {
			return "YES"
		}
		return ""
	}
	base := []string{"--phase", "submit", "--secret-id", "secret-1", "--database", filepath.Join(t.TempDir(), "trade.db"), "--state", filepath.Join(t.TempDir(), "state.json")}
	for _, test := range []struct {
		exchange, market, symbol string
	}{
		{"binance", "spot", "BTCUSDT"}, {"binance", "swap", "BTCUSDT"}, {"okx", "spot", "BTC-USDT"}, {"okx", "swap", "BTC-USDT-SWAP"}, {"okx", "both", "BTC-USDT"},
	} {
		options, err := parseOptions(append([]string{"--exchange", test.exchange, "--market", test.market}, base...), env)
		if err != nil {
			t.Fatal(err)
		}
		if options.ExchangeSymbol != test.symbol || options.MarketSelection != test.market || options.Environment != exchange.AccountEnvironmentTestnet {
			t.Fatalf("%s %s：options = %+v", test.exchange, test.market, options)
		}
	}
	if _, err := parseOptions(append([]string{"--exchange", "binance", "--market", "equity"}, base...), env); err == nil {
		t.Fatal("STOCK 不是加密货币测试网的市场")
	}
}

// 现货、合约各用各的测试网账户：账户标识、市场、保证金模式和杠杆互不相同，能放进同一个库里。
func TestSeedSmokeStoreCreatesSeparateAccountPerMarket(t *testing.T) {
	ctx := context.Background()
	database, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	seed := func(name exchange.Exchange, selection string, secret string) store.TradingAccountRecord {
		identity, err := seedSmokeStore(ctx, database, smokeOptions{
			Exchange: name, Environment: exchange.AccountEnvironmentTestnet, SecretID: secret, MarketSelection: selection,
		})
		if err != nil {
			t.Fatal(err)
		}
		account, err := database.GetTradingAccountByID(ctx, identity.AccountID)
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	spot := seed(exchange.ExchangeBinance, "spot", "binance-spot-testnet")
	swap := seed(exchange.ExchangeBinance, "swap", "binance-swap-testnet")
	okxBoth := seed(exchange.ExchangeOKX, marketBoth, "okx-demo")
	if spot.TradingAccountID == swap.TradingAccountID || swap.TradingAccountID == okxBoth.TradingAccountID {
		t.Fatal("币安每个市场要有独立的账户")
	}
	// OKX 模拟盘一个账户同时开通两个市场。
	okxSpot := seed(exchange.ExchangeOKX, "spot", "okx-demo")
	if okxSpot.TradingAccountID != okxBoth.TradingAccountID || !slices.Equal(okxBoth.Markets, []string{"spot", "swap"}) ||
		okxBoth.MarginMode != "CROSS" || okxBoth.LeverageSettings[store.DefaultLeverageKey] != "1" {
		t.Fatalf("OKX 应是一个同时开通现货和永续的账户：%+v / %+v", okxSpot, okxBoth)
	}
	if !slices.Equal(spot.Markets, []string{"spot"}) || spot.MarginMode != "" || spot.CredentialSecretID != "binance-spot-testnet" ||
		spot.AccountMode != "BINANCE_STANDARD" {
		t.Fatalf("现货账户 = %+v", spot)
	}
	if !slices.Equal(swap.Markets, []string{"swap"}) || swap.MarginMode != "CROSS" || swap.CredentialSecretID != "binance-swap-testnet" ||
		swap.LeverageSettings[store.DefaultLeverageKey] != "1" || swap.AccountMode != "BINANCE_STANDARD" {
		t.Fatalf("合约账户 = %+v", swap)
	}
	if okxBoth.AccountMode != "OKX_UNIFIED" {
		t.Fatalf("OKX 模拟盘账户类型 = %q", okxBoth.AccountMode)
	}
	// 同一把密钥再次进来不会改动已有账户的市场。
	if _, err := seedSmokeStore(ctx, database, smokeOptions{
		Exchange: exchange.ExchangeBinance, Environment: exchange.AccountEnvironmentTestnet, SecretID: "other", MarketSelection: "swap",
	}); err == nil {
		t.Fatal("已有冒烟账户换了密钥应被拒绝，不能悄悄改")
	}
}

func TestParseOptionsFactsRejectsUnknownEnvironment(t *testing.T) {
	base := []string{"--phase", "facts", "--exchange", "binance", "--secret-id", "s"}
	if _, err := parseOptions(append([]string{"--environment", "TESTNEt"}, base...), nil); err != nil {
		t.Fatalf("大小写不敏感：%v", err)
	}
	for _, environment := range []string{"PROD", "STAGING", ""} {
		if _, err := parseOptions(append([]string{"--environment", environment}, base...), nil); err == nil {
			t.Fatalf("环境 %q 应被拒绝，不能悄悄走生产端点", environment)
		}
	}
	options, err := parseOptions(append([]string{"--environment", "production"}, base...), nil)
	if err != nil || options.Environment != exchange.AccountEnvironmentProduction {
		t.Fatalf("只读核对可以用生产环境：%+v %v", options, err)
	}
}

// 清理只回收测试单自己成交的部分，不动别人的仓位。
func TestPlanCleanupNeverTouchesOthersExposure(t *testing.T) {
	d := shared.MustDecimal
	// 现货：多出来的部分按成交量清理，不超过成交量。
	if q, err := planCleanup(false, d("1"), d("1.5"), d("0.5")); err != nil || q.String() != "0.5" {
		t.Fatalf("现货清理 = %s %v", q, err)
	}
	if q, err := planCleanup(false, d("1"), d("3"), d("0.5")); err != nil || q.String() != "0.5" {
		t.Fatalf("多出来的比成交量多，只清成交量：%s %v", q, err)
	}
	// 没有变化：不清理。
	if q, err := planCleanup(true, d("2"), d("2"), d("0")); err != nil || !q.IsZero() {
		t.Fatalf("没有变化不清理：%s %v", q, err)
	}
	// 合约持仓低于基线：拒绝（像现货一样），不反向买回。
	if _, err := planCleanup(true, d("2"), d("1"), d("0.5")); err == nil {
		t.Fatal("合约持仓低于基线必须拒绝")
	}
	if _, err := planCleanup(false, d("2"), d("1"), d("0.5")); err == nil {
		t.Fatal("现货余额低于基线必须拒绝")
	}
	// 合约清理只减多头：基线是空头、成交后仍是空头，不能再卖出（会加空）。
	if _, err := planCleanup(true, d("-5"), d("-4"), d("1")); err == nil {
		t.Fatal("合约持仓不是多头时不清理")
	}
	// 数量不超过当前持仓。
	if q, err := planCleanup(true, d("-1"), d("0.3"), d("1.3")); err != nil || q.String() != "0.3" {
		t.Fatalf("合约清理数量不超过当前多头持仓：%s %v", q, err)
	}
	// 持仓变了却没有测试单成交：拒绝。
	if _, err := planCleanup(false, d("1"), d("2"), d("0")); err == nil {
		t.Fatal("没有成交记录却有变化必须拒绝")
	}
}

func TestSmokeStateIsBoundToMarket(t *testing.T) {
	state := smokeState{
		Version: 2, Exchange: exchange.ExchangeBinance, Environment: exchange.AccountEnvironmentTestnet, MarketSelection: "swap",
		SpaceID: smokeSpaceID, AccountID: "a", LogicalAccountID: "l",
		Orders: []smokeOrderState{{
			MarketType: exchange.MarketTypeSwap, InstrumentID: "BTC-USDT-SWAP", ExchangeSymbol: "BTCUSDT",
			BaseAsset: "BTC", BaselineBaseTotal: "0", ClientOrderID: "c", OrderID: "o",
		}},
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := writeState(path, state); err != nil {
		t.Fatal(err)
	}
	if _, err := readState(path, exchange.ExchangeBinance, "swap"); err != nil {
		t.Fatal(err)
	}
	if _, err := readState(path, exchange.ExchangeBinance, "spot"); err == nil ||
		!strings.Contains(err.Error(), "market mismatch") {
		t.Fatalf("现货恢复阶段不能读合约的状态文件：%v", err)
	}
}
