package margin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/httpclient"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/okx"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// builtinThreshold 是规则的内置阈值。
func builtinThreshold(rule risksettings.Rule) shared.Decimal { return risksettings.Builtin(rule).Limit }

// standardAccount 是币安普通账户：交易所总权益（合约接口的 totalMarginBalance）写在 ExchangeEquity 里。
func standardAccount(exchangeEquity string) store.TradingAccountRecord {
	return store.TradingAccountRecord{
		TradingAccountID: "std", Name: "std", Exchange: "binance", Markets: []string{"spot", "swap"}, ExecutionMode: "LIVE",
		AccountMode: "BINANCE_STANDARD", Environment: "PRODUCTION", SettlementAsset: "USDT", Status: "ENABLED", Ready: true,
		Snapshot: store.TradingAccountSnapshot{ExchangeEquity: exchangeEquity, Balances: []store.AssetBalance{
			{Wallet: "FUTURES", Asset: "USDT", Total: "100", Available: "100"},
			{Wallet: "SPOT", Asset: "USDT", Total: "9999", Available: "9999"},
		}},
	}
}

func position(quantity, mark string) store.PositionRecord {
	return store.PositionRecord{MarketType: "swap", ExchangeSymbol: "BTCUSDT", SignedQuantity: quantity, MarkPrice: mark, EntryPrice: "1"}
}

// 普通账户：总权益 ÷ 持仓名义，等于阈值也触发（不高于）。
func TestReadStandardAccountTriggersAtOrBelowThreshold(t *testing.T) {
	threshold := builtinThreshold(risksettings.RuleMarginRatio)                       // 0.5
	positions := []store.PositionRecord{position("10", "100"), position("-5", "100")} // 名义 1500

	reading, ok := Read(standardAccount("750"), positions)
	require.True(t, ok)
	require.Equal(t, risksettings.RuleMarginRatio, reading.Rule)
	require.Equal(t, "0.5", reading.Value.String())
	require.True(t, reading.Breached(threshold), "等于阈值触发")
	require.False(t, reading.Breached(shared.MustDecimal("0.3")))

	reading, ok = Read(standardAccount("750.01"), positions)
	require.True(t, ok)
	require.False(t, reading.Breached(threshold), "略高于阈值不触发")

	// 没有标记价时用开仓均价算名义。
	noMark := store.PositionRecord{MarketType: "swap", SignedQuantity: "10", EntryPrice: "100"}
	reading, _ = Read(standardAccount("400"), []store.PositionRecord{noMark})
	require.Equal(t, "0.4", reading.Value.String())
}

// 多资产模式：保证金币（BNB、USDC 等）手工划到合约钱包后，总权益里已经包含它们，分子不能只看钱包里的结算币。
// 合约钱包 USDT 只有 100，但总权益 10100、持仓名义 300：比值远高于阈值，不能误触发。
func TestReadStandardAccountCountsMultiAssetCollateral(t *testing.T) {
	reading, ok := Read(standardAccount("10100"), []store.PositionRecord{position("3", "100")})
	require.True(t, ok)
	require.False(t, reading.Breached(builtinThreshold(risksettings.RuleMarginRatio)))
	require.Greater(t, reading.Value.Float64(), 30.0)
}

// 普通账户总权益填了但不大于 0（亏光、穿仓）是最危险的情况：有合约持仓就触发。
func TestReadStandardAccountTriggersOnNonPositiveEquity(t *testing.T) {
	for _, equity := range []string{"0", "-50"} {
		reading, ok := Read(standardAccount(equity), []store.PositionRecord{position("10", "100")})
		require.True(t, ok, equity)
		require.True(t, reading.Breached(builtinThreshold(risksettings.RuleMarginRatio)), equity)
	}
	_, ok := Read(standardAccount("0"), nil)
	require.False(t, ok, "没有持仓仍不触发")
}

// 数据缺失没有读数：没有持仓、没有总权益、没有维持保证金。
func TestReadWithMissingDataHasNoReading(t *testing.T) {
	_, ok := Read(standardAccount("1"), nil)
	require.False(t, ok, "没有持仓：分母为零")
	_, ok = Read(standardAccount("1"), []store.PositionRecord{position("0", "100")})
	require.False(t, ok)
	_, ok = Read(standardAccount(""), []store.PositionRecord{position("10", "100")})
	require.False(t, ok, "总权益没填：不能凭空判断，也不拿现货快照的权益兜底")

	unified := standardAccount("1000")
	unified.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	_, ok = Read(unified, nil)
	require.False(t, ok, "维持保证金为零（或还没有数据）没有读数")
}

// 统一账户：uniMMR 低于阈值才触发，等于阈值不触发。
func TestReadUnifiedAccountTriggersOnlyBelowThreshold(t *testing.T) {
	account := standardAccount("")
	account.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	account.Snapshot.MaintenanceMargin = "100"

	for equity, want := range map[string]bool{"149.99": true, "150": false, "151": false} {
		account.Snapshot.ExchangeEquity = equity
		reading, ok := Read(account, nil)
		require.True(t, ok)
		require.Equal(t, risksettings.RuleUnifiedMMR, reading.Rule)
		require.Equal(t, want, reading.Breached(builtinThreshold(risksettings.RuleUnifiedMMR)), equity)
	}
}

// 交易所给了 uniMMR 就直接用它比阈值（分子计入抵押率并扣掉挂单浮亏），不用自己算的值：
// 自己算 accountEquity ÷ accountMaintMargin = 2.0 看着安全，交易所的 uniMMR 是 1.4（有挂单浮亏）就要触发。
func TestReadUnifiedAccountPrefersTheExchangeUniMMR(t *testing.T) {
	threshold := builtinThreshold(risksettings.RuleUnifiedMMR) // 1.5
	account := standardAccount("200")
	account.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	account.Snapshot.MaintenanceMargin = "100"

	account.Snapshot.UniMMR = "1.4"
	reading, ok := Read(account, nil)
	require.True(t, ok)
	require.True(t, reading.FromUniMMR)
	require.Equal(t, "1.4", reading.Value.String())
	require.Equal(t, "2", reading.Computed.String(), "自己算的值也留着，写日志对照")
	require.True(t, reading.Breached(threshold))

	// 交易所没给 uniMMR 才退回自己算。
	account.Snapshot.UniMMR = ""
	reading, ok = Read(account, nil)
	require.True(t, ok)
	require.False(t, reading.FromUniMMR)
	require.Equal(t, "2", reading.Value.String())
	require.False(t, reading.Breached(threshold))

	// 只有 uniMMR（总权益、维持保证金都没填）也能判断。
	only := standardAccount("")
	only.AccountMode = "BINANCE_PORTFOLIO_MARGIN"
	only.Snapshot.UniMMR = "1.2"
	reading, ok = Read(only, nil)
	require.True(t, ok)
	require.True(t, reading.Breached(threshold))
	require.Contains(t, reading.Describe(threshold), "交易所的 uniMMR")
}

func TestMonitoredBinanceAndOKXProductionLiveAccountsWithAKnownType(t *testing.T) {
	account := standardAccount("1")
	require.True(t, account.MarginMonitored())
	require.Empty(t, UnsupportedNote(account))
	for name, mutate := range map[string]func(*store.TradingAccountRecord){
		"模拟盘":  func(a *store.TradingAccountRecord) { a.ExecutionMode = "PAPER" },
		"测试网":  func(a *store.TradingAccountRecord) { a.Environment = "TESTNET" },
		"已停用":  func(a *store.TradingAccountRecord) { a.Status = "DISABLED" },
		"没有永续": func(a *store.TradingAccountRecord) { a.Markets = []string{"spot"} },
	} {
		changed := account
		mutate(&changed)
		require.False(t, changed.MarginMonitored(), name)
		require.Empty(t, UnsupportedNote(changed), name+"：不在监控范围，也不用提示")
	}

	// OKX 统一账户已接入监控；模拟盘/测试网/仅现货仍不监控。
	okxAccount := account
	okxAccount.Exchange, okxAccount.AccountMode = "okx", "OKX_UNIFIED"
	require.True(t, okxAccount.MarginMonitored())
	require.Empty(t, UnsupportedNote(okxAccount))
	okxTestnet := okxAccount
	okxTestnet.Environment = "TESTNET"
	require.False(t, okxTestnet.MarginMonitored())
	okxSpotOnly := okxAccount
	okxSpotOnly.Markets = []string{"spot"}
	require.False(t, okxSpotOnly.MarginMonitored())

	// 币安和 OKX 账户类型还没有检测写入时：不监控，说明原因。
	unknown := account
	unknown.AccountMode = ""
	require.False(t, unknown.MarginMonitored())
	require.Contains(t, UnsupportedNote(unknown), "账户类型")
	unknownOKX := okxAccount
	unknownOKX.AccountMode = ""
	require.False(t, unknownOKX.MarginMonitored())
	require.Contains(t, UnsupportedNote(unknownOKX), "账户类型")
}

// 端到端串联 okx.Adapter + 三种账户模式（acctLv=2/3/4）的 testdata 样例 + Evaluate：
// 同时验证交易所给 mgnRatio 与 mgnRatio 为空退回折算后权益自算两条路径都能正确触发（不会被未打折的 totalEq 掩盖风险）。
func TestEvaluateOKXSnapshotsFromRecordedSamples(t *testing.T) {
	threshold := builtinThreshold(risksettings.RuleUnifiedMMR)
	cases := []struct {
		name             string
		acctLv           string
		sample           string
		wantValue        string
		wantFallback     string
		wantFallbackTrig bool
	}{
		{"acctLv=2 合约/单币种", "2", "account_balance_acct_lv2.json", "1.35", "1.40625", true},
		{"acctLv=3 跨币种", "3", "account_balance_acct_lv3.json", "1.36", "1.4", true},
		{"acctLv=4 组合保证金", "4", "account_balance_acct_lv4.json", "1.32", "1.3666666666666667", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "..", "exchange", "okx", "testdata", tc.sample))
			require.NoError(t, err)
			clearMgnRatio := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v5/account/config":
					_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"acctLv":"` + tc.acctLv + `","posMode":"net_mode"}]}`))
				case "/api/v5/account/balance":
					if !clearMgnRatio {
						_, _ = w.Write(raw)
						return
					}
					var env struct {
						Code string           `json:"code"`
						Msg  string           `json:"msg"`
						Data []map[string]any `json:"data"`
					}
					require.NoError(t, json.Unmarshal(raw, &env))
					env.Data[0]["mgnRatio"] = ""
					if details, ok := env.Data[0]["details"].([]any); ok {
						for _, item := range details {
							if row, ok := item.(map[string]any); ok {
								row["mgnRatio"] = ""
							}
						}
					}
					out, err := json.Marshal(env)
					require.NoError(t, err)
					_, _ = w.Write(out)
				default:
					t.Errorf("意外路径 %s", r.URL.Path)
				}
			}))
			defer server.Close()

			adapter := okx.NewWithClient(exchange.AccountConfig{
				TradingAccountID: "okx-1", Exchange: exchange.ExchangeOKX,
				Markets:       []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
				ExecutionMode: exchange.ExecutionModeLive, AccountMode: exchange.AccountModeOKXUnified,
				Environment: exchange.AccountEnvironmentProduction, SettlementAsset: "USDT", MarginMode: exchange.MarginModeCross,
			}, exchange.Credential{APIKey: "k", APISecret: "s", Passphrase: "p"}, httpclient.New(server.URL))

			// 路径 A：交易所直接返回 mgnRatio。
			snap, err := adapter.GetAccountSnapshot(context.Background())
			require.NoError(t, err)
			account := store.TradingAccountRecord{
				Name: "OKX", Exchange: "okx", AccountMode: "OKX_UNIFIED",
				Snapshot: store.SnapshotFromExchange(snap),
			}
			reading, ok := Read(account, nil)
			require.True(t, ok)
			require.Equal(t, risksettings.RuleUnifiedMMR, reading.Rule)
			require.True(t, reading.FromUniMMR)
			require.Equal(t, tc.wantValue, reading.Value.String())
			require.True(t, reading.Breached(threshold))

			// 路径 B：mgnRatio 缺失，退回折算后权益 ÷ 维持保证金（绝不是 totalEq ÷ mmr）。
			clearMgnRatio = true
			snap, err = adapter.GetAccountSnapshot(context.Background())
			require.NoError(t, err)
			account.Snapshot = store.SnapshotFromExchange(snap)
			reading, ok = Read(account, nil)
			require.True(t, ok)
			require.Equal(t, risksettings.RuleUnifiedMMR, reading.Rule)
			require.False(t, reading.FromUniMMR)
			require.Equal(t, tc.wantFallbackTrig, reading.Breached(threshold))
			require.InDelta(t, parseOrZero(tc.wantFallback).Float64(), reading.Value.Float64(), 1e-6)
		})
	}
}

// 边界：OKX acctLv=2/3/4 穿仓负 mgnRatio、负 adjEq / 负 (eq - isoEq) 退回自算均正确触发；
// 零持仓 / 零 mmr / 空串不误触发（ok=false）；acctLv=2 下 BTC 在前且小写 usdt 照样正确触发。
func TestEvaluateOKXEdgeCasesNegativeBankruptZeroMMRAndDetailOrder(t *testing.T) {
	threshold := builtinThreshold(risksettings.RuleUnifiedMMR)

	evalBalance := func(t *testing.T, acctLv, balanceBody string) (Reading, bool) {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v5/account/config":
				_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[{"acctLv":"` + acctLv + `","posMode":"net_mode"}]}`))
			case "/api/v5/account/balance":
				_, _ = w.Write([]byte(`{"code":"0","msg":"","data":[` + balanceBody + `]}`))
			default:
				t.Errorf("意外路径 %s", r.URL.Path)
			}
		}))
		defer server.Close()
		adapter := okx.NewWithClient(exchange.AccountConfig{
			TradingAccountID: "okx-edge", Exchange: exchange.ExchangeOKX,
			Markets:       []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
			ExecutionMode: exchange.ExecutionModeLive, AccountMode: exchange.AccountModeOKXUnified,
			Environment: exchange.AccountEnvironmentProduction, SettlementAsset: "USDT", MarginMode: exchange.MarginModeCross,
		}, exchange.Credential{APIKey: "k", APISecret: "s", Passphrase: "p"}, httpclient.New(server.URL))
		snap, err := adapter.GetAccountSnapshot(context.Background())
		require.NoError(t, err)
		account := store.TradingAccountRecord{
			Name: "OKX", Exchange: "okx", AccountMode: "OKX_UNIFIED",
			Snapshot: store.SnapshotFromExchange(snap),
		}
		return Read(account, nil)
	}

	t.Run("穿仓负 mgnRatio 直接触发（acctLv=2/3/4）", func(t *testing.T) {
		for _, tc := range []struct{ acctLv, body, want string }{
			{
				"2",
				`{"uTime":"1700000000000","totalEq":"50000","adjEq":"","imr":"","mmr":"","mgnRatio":"","details":[
					{"ccy":"BTC","eq":"0.5","cashBal":"0.5","availBal":"0.5","availEq":"0.5","frozenBal":"0"},
					{"ccy":"usdt","eq":"-120","isoEq":"30","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","imr":"500","mmr":"400","mgnRatio":"-0.375","upl":"-120"}
				]}`,
				"-0.375",
			},
			{
				"3",
				`{"uTime":"1700000000000","totalEq":"5000","adjEq":"-200","imr":"800","mmr":"400","mgnRatio":"-0.5","details":[
					{"ccy":"USDT","eq":"-200","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","upl":"-200"}
				]}`,
				"-0.5",
			},
			{
				"4",
				`{"uTime":"1700000000000","totalEq":"9000","adjEq":"-100","imr":"800","mmr":"400","mgnRatio":"-0.25","details":[
					{"ccy":"USDT","eq":"-100","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","upl":"-100"}
				]}`,
				"-0.25",
			},
		} {
			reading, ok := evalBalance(t, tc.acctLv, tc.body)
			require.True(t, ok, "acctLv=%s", tc.acctLv)
			require.True(t, reading.FromUniMMR, "acctLv=%s", tc.acctLv)
			require.Equal(t, tc.want, reading.Value.String(), "acctLv=%s", tc.acctLv)
			require.True(t, reading.Breached(threshold), "acctLv=%s", tc.acctLv)
		}
	})

	t.Run("mgnRatio 缺失且穿仓负有效权益退回自算正确触发（acctLv=2/3/4）", func(t *testing.T) {
		for _, tc := range []struct {
			acctLv, body string
			want         float64
		}{
			{
				"2",
				`{"uTime":"1700000000000","totalEq":"50000","adjEq":"","imr":"","mmr":"","mgnRatio":"","details":[
					{"ccy":"BTC","eq":"0.5","cashBal":"0.5","availBal":"0.5","availEq":"0.5","frozenBal":"0"},
					{"ccy":"usdt","eq":"-120","isoEq":"30","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","imr":"500","mmr":"400","mgnRatio":"","upl":"-120"}
				]}`,
				-0.375, // (-120 - 30) / 400
			},
			{
				"3",
				`{"uTime":"1700000000000","totalEq":"5000","adjEq":"-200","imr":"800","mmr":"400","mgnRatio":"","details":[
					{"ccy":"USDT","eq":"-200","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","upl":"-200"}
				]}`,
				-0.5, // -200 / 400
			},
			{
				"4",
				`{"uTime":"1700000000000","totalEq":"9000","adjEq":"-100","imr":"800","mmr":"400","mgnRatio":"","details":[
					{"ccy":"USDT","eq":"-100","cashBal":"0","availBal":"0","availEq":"0","frozenBal":"0","upl":"-100"}
				]}`,
				-0.25, // -100 / 400
			},
		} {
			reading, ok := evalBalance(t, tc.acctLv, tc.body)
			require.True(t, ok, "acctLv=%s", tc.acctLv)
			require.False(t, reading.FromUniMMR, "acctLv=%s", tc.acctLv)
			require.InDelta(t, tc.want, reading.Value.Float64(), 1e-6, "acctLv=%s", tc.acctLv)
			require.True(t, reading.Breached(threshold), "acctLv=%s", tc.acctLv)
		}
	})

	t.Run("零持仓、零 mmr 与空串不触发（acctLv=2/3/4）", func(t *testing.T) {
		for _, tc := range []struct{ acctLv, body string }{
			{
				"2",
				`{"uTime":"1700000000000","totalEq":"10000","adjEq":"","imr":"","mmr":"","mgnRatio":"","details":[
					{"ccy":"BTC","eq":"0.1","cashBal":"0.1","availBal":"0.1","availEq":"0.1","frozenBal":"0"},
					{"ccy":"usdt","eq":"1000","isoEq":"0","cashBal":"1000","availBal":"1000","availEq":"1000","frozenBal":"0","imr":"0","mmr":"0","mgnRatio":"","upl":"0"}
				]}`,
			},
			{
				"3",
				`{"uTime":"1700000000000","totalEq":"10000","adjEq":"9500","imr":"0","mmr":"0","mgnRatio":"","details":[
					{"ccy":"USDT","eq":"1000","cashBal":"1000","availBal":"1000","availEq":"1000","frozenBal":"0","upl":"0"}
				]}`,
			},
			{
				"4",
				`{"uTime":"1700000000000","totalEq":"10000","adjEq":"","imr":"","mmr":"","mgnRatio":"","details":[
					{"ccy":"USDT","eq":"1000","cashBal":"1000","availBal":"1000","availEq":"1000","frozenBal":"0","upl":"0"}
				]}`,
			},
		} {
			_, ok := evalBalance(t, tc.acctLv, tc.body)
			require.False(t, ok, "acctLv=%s 零 mmr/空串应返回 ok=false", tc.acctLv)

		}
	})
}
