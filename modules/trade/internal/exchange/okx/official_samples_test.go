package okx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/httpclient"
	"github.com/stretchr/testify/require"
)

// OKX 官方文档的响应样例（testdata，来源见 testdata/README.md）。

func readOfficialSample(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return raw
}

// officialData 取官方响应信封里的 data 数组，按需改第一行的字段。
func officialData(t *testing.T, name string, mutate func(map[string]any)) string {
	t.Helper()
	var envelope struct {
		Code string           `json:"code"`
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(readOfficialSample(t, name), &envelope))
	require.Equal(t, "0", envelope.Code)
	if mutate != nil {
		mutate(envelope.Data[0])
	}
	raw, err := json.Marshal(envelope.Data)
	require.NoError(t, err)
	return string(raw)
}

func spotAdapter(baseURL string) *Adapter {
	return newWithClient(exchange.AccountConfig{
		TradingAccountID: "account-1", Exchange: exchange.ExchangeOKX,
		Markets: []exchange.MarketType{exchange.MarketTypeSpot}, ExecutionMode: exchange.ExecutionModeLive,
		SettlementAsset: "USDT",
	}, exchange.Credential{APIKey: "key", APISecret: "secret", Passphrase: "pass"}, httpclient.New(baseURL))
}

func wholeAccountAdapter(baseURL string) *Adapter {
	return newWithClient(exchange.AccountConfig{
		TradingAccountID: "account-1", Exchange: exchange.ExchangeOKX,
		Markets:       []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
		ExecutionMode: exchange.ExecutionModeLive, AccountMode: exchange.AccountModeOKXUnified,
		SettlementAsset: "USDT", MarginMode: exchange.MarginModeCross,
	}, exchange.Credential{APIKey: "key", APISecret: "secret", Passphrase: "pass"}, httpclient.New(baseURL))
}

// 现货下单一律 tdMode=cash（不借币）：市价买、市价卖、限价各档生效期都断言请求体。
func TestOfficialSpotOrdersAlwaysUseCashTradeMode(t *testing.T) {
	var bodies []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var body map[string]string
		require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
		bodies = append(bodies, body)
		// 官方下单响应样例。
		ok(w, officialData(t, "order_place.json", nil))
	}))
	defer server.Close()
	adapter := spotAdapter(server.URL)
	price := shared.MustDecimal("50000")
	requests := []exchange.OrderRequest{
		{ClientOrderID: "c1", ExchangeSymbol: "BTC-USDT", OrderType: exchange.OrderTypeMarket, Side: exchange.SideBuy, Quantity: shared.MustDecimal("0.01")},
		{ClientOrderID: "c2", ExchangeSymbol: "BTC-USDT", OrderType: exchange.OrderTypeMarket, Side: exchange.SideSell, Quantity: shared.MustDecimal("0.01")},
	}
	for _, policy := range []exchange.FillPolicy{exchange.FillPolicyGTC, exchange.FillPolicyIOC, exchange.FillPolicyFOK} {
		requests = append(requests, exchange.OrderRequest{
			ClientOrderID: "c3", ExchangeSymbol: "BTC-USDT", OrderType: exchange.OrderTypeLimit, FillPolicy: policy,
			Side: exchange.SideBuy, Quantity: shared.MustDecimal("0.01"), LimitPrice: &price,
		})
	}
	for _, request := range requests {
		order, err := adapter.PlaceOrder(context.Background(), request)
		require.NoError(t, err)
		require.Equal(t, "312269865356374016", order.ExchangeOrderID, "官方下单响应样例的 ordId")
		require.Equal(t, exchange.MarketTypeSpot, order.Market)
	}
	require.Len(t, bodies, len(requests))
	for _, body := range bodies {
		require.Equal(t, "cash", body["tdMode"], "现货下单必须 tdMode=cash：%v", body)
		require.NotContains(t, body, "posSide")
		require.NotContains(t, body, "reduceOnly")
	}
}

func TestOfficialOrderDetailsListAndFillsParse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v5/trade/order":
			if request.Method == http.MethodDelete {
				return
			}
			ok(w, officialData(t, "order_details.json", nil))
		case "/api/v5/trade/orders-pending":
			ok(w, officialData(t, "order_list.json", nil))
		case "/api/v5/trade/fills-history":
			ok(w, officialData(t, "fills.json", nil))
		default:
			t.Errorf("意外的路径 %s", request.URL.Path)
		}
	}))
	defer server.Close()
	adapter := spotAdapter(server.URL)
	ctx := context.Background()
	key := exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTC-USDT")

	order, err := adapter.GetOrderByExchangeID(ctx, key, "680800019749904384")
	require.NoError(t, err)
	require.Equal(t, exchange.OrderStatusFilled, order.Status)
	require.Equal(t, "0.00192834", order.FilledQuantity.String())
	require.Equal(t, "51858", order.AveragePrice.String())
	require.Equal(t, exchange.SideBuy, order.Side)

	open, err := adapter.ListOpenOrders(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, open)
	require.Equal(t, exchange.MarketTypeSpot, open[0].Market)

	fills, cursor, err := adapter.ListRecentFills(ctx, key, "")
	require.NoError(t, err)
	require.Len(t, fills, 1)
	require.Equal(t, "744876980", fills[0].ExchangeTradeID)
	require.Equal(t, "0.00192834", fills[0].Quantity.String())
	require.Equal(t, "0.00000192834", fills[0].Fee.String(), "费用取绝对值，官方样例里是负数（扣费）")
	require.Equal(t, "BTC", fills[0].FeeAsset)
	require.Equal(t, exchange.MarketTypeSpot, fills[0].Market)
	require.NotEmpty(t, cursor)
}

// 余额：结算资产的数量取 cashBal（官方定义“Cash balance”，不含未实现盈亏），未实现盈亏取该币种的 upl；
// 有效保证金权益（ExchangeEquity）取折算后的 adjEq（55415.624719833286），绝不取未打折的 totalEq（55837.43556134779）。
func TestOfficialBalanceSampleUsesCashBalanceAndAdjustedEquity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		require.Equal(t, "/api/v5/account/balance", request.URL.Path)
		ok(w, officialData(t, "account_balance.json", nil))
	}))
	defer server.Close()
	snapshot, err := spotAdapter(server.URL).GetAccountSnapshot(context.Background())
	require.NoError(t, err)

	var usdt exchange.AssetBalance
	for _, balance := range snapshot.Balances {
		require.Equal(t, exchange.WalletUnified, balance.Wallet, "OKX 统一账户只有一个钱包")
		if balance.Asset == "USDT" {
			usdt = balance
		}
	}
	require.Equal(t, "4850.435693622894", usdt.Total.String(), "数量取 cashBal，不取含未实现盈亏的 eq（4992.89）")
	require.Equal(t, "-7.545600000000006", snapshot.UnrealizedPnL.String(), "未实现盈亏取 USDT 明细的 upl，不取账户级 upl")
	require.Equal(t, "55415.624719833286", snapshot.ExchangeEquity.String(), "必须用折算后的 adjEq，绝不能用未打折的 totalEq")
	require.True(t, snapshot.Present.UnrealizedPnL)
	require.True(t, snapshot.Present.MaintenanceMargin)
	require.True(t, snapshot.MaintenanceMargin.IsZero())
	require.True(t, snapshot.UniMMR.IsZero())
}

// 同一个 OKX WholeAccount 单适配器同时做现货和永续：
// - 只调一次 /api/v5/account/balance，共用钱包不重复计入；
// - LoadInstruments / ListOpenOrders / PlaceOrder / CancelOrder / ListPositionSnapshots 按市场正确路由。
func TestOneOKXWholeAccountAdapterHandlesBothMarkets(t *testing.T) {
	balanceCalls := 0
	var placeBodies []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v5/account/balance":
			balanceCalls++
			ok(w, officialData(t, "account_balance.json", nil))
		case "/api/v5/account/config":
			ok(w, officialData(t, "account_config.json", func(row map[string]any) {
				row["posMode"] = "net_mode"
				row["acctLv"] = "3"
			}))
		case "/api/v5/public/instruments":
			if request.URL.Query().Get("instType") == "SPOT" {
				ok(w, `[{"instId":"BTC-USDT","instType":"SPOT","baseCcy":"BTC","quoteCcy":"USDT","tickSz":"0.1","lotSz":"0.001","minSz":"0.001","state":"live"}]`)
			} else {
				ok(w, `[{"instId":"BTC-USDT-SWAP","instType":"SWAP","settleCcy":"USDT","tickSz":"0.1","lotSz":"1","minSz":"1","ctVal":"0.01","ctValCcy":"BTC","ctType":"linear","state":"live"}]`)
			}
		case "/api/v5/trade/orders-pending":
			if request.URL.Query().Get("instType") == "SPOT" {
				ok(w, `[{"instId":"BTC-USDT","ordId":"1","clOrdId":"spot-open","side":"buy","ordType":"limit","px":"50000","sz":"0.1","accFillSz":"0","state":"live","cTime":"1700000000000","uTime":"1700000000000"}]`)
			} else {
				ok(w, `[{"instId":"BTC-USDT-SWAP","ordId":"2","clOrdId":"swap-open","side":"sell","posSide":"net","ordType":"limit","px":"50000","sz":"2","accFillSz":"0","state":"live","cTime":"1700000000000","uTime":"1700000000000"}]`)
			}
		case "/api/v5/trade/order":
			var body map[string]string
			require.NoError(t, json.NewDecoder(request.Body).Decode(&body))
			placeBodies = append(placeBodies, body)
			ok(w, `[{"ordId":"99","clOrdId":"`+body["clOrdId"]+`","sCode":"0","sMsg":""}]`)
		default:
			t.Errorf("意外的路径 %s", request.URL.Path)
		}
	}))
	defer server.Close()

	adapter := wholeAccountAdapter(server.URL)
	ctx := context.Background()

	snapshot, err := adapter.GetAccountSnapshot(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, balanceCalls, "WholeAccount 单适配器只查一次余额接口")
	require.Equal(t, "-7.545600000000006", snapshot.UnrealizedPnL.String(), "共用钱包只计一次，不翻倍")
	usdtCount := 0
	for _, balance := range snapshot.Balances {
		if balance.Asset == "USDT" {
			usdtCount++
		}
	}
	require.Equal(t, 1, usdtCount)

	instruments, err := adapter.LoadInstruments(ctx)
	require.NoError(t, err)
	require.Len(t, instruments, 2)
	require.Equal(t, exchange.MarketTypeSpot, instruments[0].MarketType)
	require.Equal(t, exchange.MarketTypeSwap, instruments[1].MarketType)

	open, err := adapter.ListOpenOrders(ctx)
	require.NoError(t, err)
	require.Len(t, open, 2)
	require.Equal(t, exchange.MarketTypeSpot, open[0].Market)
	require.Equal(t, "0.1", open[0].Quantity.String())
	require.Equal(t, exchange.MarketTypeSwap, open[1].Market)
	require.Equal(t, "0.02", open[1].Quantity.String(), "永续 2 张 × 0.01 = 0.02 BTC")

	price := shared.MustDecimal("50000")
	spotOrder, err := adapter.PlaceOrder(ctx, exchange.OrderRequest{
		Market: exchange.MarketTypeSpot, ClientOrderID: "cspot1", ExchangeSymbol: "BTC-USDT",
		OrderType: exchange.OrderTypeLimit, FillPolicy: exchange.FillPolicyGTC,
		Side: exchange.SideBuy, Quantity: shared.MustDecimal("0.01"), LimitPrice: &price,
	})
	require.NoError(t, err)
	require.Equal(t, exchange.MarketTypeSpot, spotOrder.Market)

	swapOrder, err := adapter.PlaceOrder(ctx, exchange.OrderRequest{
		Market: exchange.MarketTypeSwap, ClientOrderID: "cswap1", ExchangeSymbol: "BTC-USDT-SWAP",
		OrderType: exchange.OrderTypeLimit, FillPolicy: exchange.FillPolicyGTC,
		Side: exchange.SideBuy, PositionSide: exchange.PositionSideNet,
		Quantity: shared.MustDecimal("0.02"), LimitPrice: &price,
	})
	require.NoError(t, err)
	require.Equal(t, exchange.MarketTypeSwap, swapOrder.Market)

	require.Len(t, placeBodies, 2)
	require.Equal(t, "cash", placeBodies[0]["tdMode"])
	require.Equal(t, "0.01", placeBodies[0]["sz"])
	require.Equal(t, "cross", placeBodies[1]["tdMode"])
	require.Equal(t, "net", placeBodies[1]["posSide"])
	require.Equal(t, "2", placeBodies[1]["sz"], "永续 0.02 BTC / 0.01 = 2 张")
}

// 验证 OKX 三种支持永续的账户模式（acctLv=2 合约/单币种、acctLv=3 跨币种、acctLv=4 组合保证金）
// 的保证金字段解析：绝不用未打折的 totalEq。
func TestBalanceMarginFieldsAcrossAccountLevels(t *testing.T) {
	tests := []struct {
		name              string
		acctLv            string
		sampleFile        string
		wantExchangeEq    string
		wantUsedMargin    string
		wantMaintMargin   string
		wantUniMMR        string
		undiscountedTotal string
	}{
		{
			name:              "acctLv=2 合约/单币种保证金取 details[USDT] (eq-isoEq)",
			acctLv:            "2",
			sampleFile:        "account_balance_acct_lv2.json",
			wantExchangeEq:    "4500", // eq 4800 - isoEq 300 = 4500，不含 50000 USD 的现货 BTC
			wantUsedMargin:    "2600",
			wantMaintMargin:   "3200",
			wantUniMMR:        "1.35",
			undiscountedTotal: "54800",
		},
		{
			name:              "acctLv=3 跨币种保证金取顶层 adjEq/imr/mmr/mgnRatio",
			acctLv:            "3",
			sampleFile:        "account_balance_acct_lv3.json",
			wantExchangeEq:    "4200", // 顶层 adjEq，绝不是 totalEq 9800
			wantUsedMargin:    "2000",
			wantMaintMargin:   "3000",
			wantUniMMR:        "1.36",
			undiscountedTotal: "9800",
		},
		{
			name:              "acctLv=4 组合保证金取顶层 adjEq/imr/mmr/mgnRatio",
			acctLv:            "4",
			sampleFile:        "account_balance_acct_lv4.json",
			wantExchangeEq:    "82000", // 顶层 adjEq，绝不是 totalEq 99000
			wantUsedMargin:    "25000",
			wantMaintMargin:   "60000",
			wantUniMMR:        "1.32",
			undiscountedTotal: "99000",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/api/v5/account/config":
					ok(w, `[{"acctLv":"`+tc.acctLv+`","posMode":"net_mode"}]`)
				case "/api/v5/account/balance":
					ok(w, officialData(t, tc.sampleFile, nil))
				default:
					t.Errorf("意外路径 %s", request.URL.Path)
				}
			}))
			defer server.Close()

			adapter := wholeAccountAdapter(server.URL)
			snapshot, err := adapter.GetAccountSnapshot(context.Background())
			require.NoError(t, err)
			require.Equal(t, tc.wantExchangeEq, snapshot.ExchangeEquity.String())
			require.NotEqual(t, tc.undiscountedTotal, snapshot.ExchangeEquity.String(), "分子绝不能用未打折的 totalEq")
			require.Equal(t, tc.wantUsedMargin, snapshot.UsedMargin.String())
			require.Equal(t, tc.wantMaintMargin, snapshot.MaintenanceMargin.String())
			require.Equal(t, tc.wantUniMMR, snapshot.UniMMR.String())
			require.True(t, snapshot.Present.UsedMargin)
			require.True(t, snapshot.Present.MaintenanceMargin)

			// 验证 WS account 推送在不先查 /api/v5/account/config 时也能按结构自动识别账户级 vs 币种级。
			wsAdapter := wholeAccountAdapter("http://unused")
			recorder := &accountRecorder{}
			push := `{"arg":{"channel":"account"},"data":` + officialData(t, tc.sampleFile, nil) + `}`
			require.NoError(t, wsAdapter.dispatchPrivate(context.Background(), []byte(push), recorder))
			require.Len(t, recorder.accounts, 1)
			pushed := recorder.accounts[0]
			require.Equal(t, tc.wantExchangeEq, pushed.ExchangeEquity.String())
			require.Equal(t, tc.wantMaintMargin, pushed.MaintenanceMargin.String())
			require.Equal(t, tc.wantUniMMR, pushed.UniMMR.String())
		})
	}
}

// acctLv=2 增量推送只包含 BTC（不含结算币 USDT）时，不能清掉或覆盖已同步的保证金字段。
func TestIncrementalPushWithoutSettlementOnAcctLv2PreservesMarginFields(t *testing.T) {
	adapter := wholeAccountAdapter("http://unused")
	adapter.acctLv = "2"
	recorder := &accountRecorder{}
	require.NoError(t, adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"account"},
		"data":[{"uTime":"1700000000000","totalEq":"50000","adjEq":"","imr":"","mmr":"","mgnRatio":"",
			"details":[{"ccy":"BTC","eq":"1","cashBal":"1","availBal":"1","availEq":"1","frozenBal":"0"}]}]
	}`), recorder))
	require.Len(t, recorder.accounts, 1)
	present := recorder.accounts[0].Present
	require.False(t, present.MaintenanceMargin)
	require.False(t, present.UsedMargin)
	require.True(t, recorder.accounts[0].UniMMR.IsZero())
	require.True(t, recorder.accounts[0].RequiresSync)
}

// 边界：acctLv=2 下 details 多币种顺序（BTC 排在 USDT 前面）与大小写不敏感（小写 usdt），
// 以及穿仓负 mgnRatio / 负 adjEq / 负 eq-isoEq 与零持仓零 mmr/空串场景。
func TestBalanceMarginEdgeCasesOrderCaseNegativeAndZero(t *testing.T) {
	t.Run("acctLv=2 BTC 在前且小写 usdt 仍准确解析", func(t *testing.T) {
		adapter := wholeAccountAdapter("http://unused")
		adapter.acctLv = "2"
		snap, err := adapter.balanceSnapshot(balanceEnvelope{
			UTime: "1700000000000", TotalEq: "54800",
			Details: []balanceDetail{
				{Ccy: "BTC", Eq: "0.5", CashBal: "0.5", AvailBal: "0.5", AvailEq: "0.5", FrozenBal: "0"},
				{Ccy: "ETH", Eq: "2", CashBal: "2", AvailBal: "2", AvailEq: "2", FrozenBal: "0"},
				{Ccy: "usdt", Eq: "4800", IsoEq: "300", CashBal: "4900", AvailBal: "1900", AvailEq: "1900", FrozenBal: "2600", Imr: "2600", Mmr: "3200", MgnRatio: "1.35", Upl: "-100"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, "4500", snap.ExchangeEquity.String())
		require.Equal(t, "2600", snap.UsedMargin.String())
		require.Equal(t, "3200", snap.MaintenanceMargin.String())
		require.Equal(t, "1.35", snap.UniMMR.String())
		require.True(t, snap.Present.MaintenanceMargin)
		require.False(t, snap.Present.Equity)
		require.True(t, snap.Equity.IsZero())
	})

	t.Run("acctLv=2 穿仓负 mgnRatio 与负 eq-isoEq 保留负号", func(t *testing.T) {
		adapter := wholeAccountAdapter("http://unused")
		adapter.acctLv = "2"
		snap, err := adapter.balanceSnapshot(balanceEnvelope{
			UTime: "1700000000000", TotalEq: "50000",
			Details: []balanceDetail{
				{Ccy: "BTC", Eq: "0.5", CashBal: "0.5", AvailBal: "0.5", AvailEq: "0.5", FrozenBal: "0"},
				{Ccy: "USDT", Eq: "-120", IsoEq: "30", CashBal: "0", AvailBal: "0", AvailEq: "0", FrozenBal: "0", Imr: "500", Mmr: "400", MgnRatio: "-0.375", Upl: "-120"},
			},
		})
		require.NoError(t, err)
		require.Equal(t, "-150", snap.ExchangeEquity.String())
		require.Equal(t, "400", snap.MaintenanceMargin.String())
		require.Equal(t, "-0.375", snap.UniMMR.String())
	})

	t.Run("acctLv=3/4 穿仓负 adjEq 与负 mgnRatio 保留负号", func(t *testing.T) {
		for _, acctLv := range []string{"3", "4"} {
			adapter := wholeAccountAdapter("http://unused")
			adapter.acctLv = acctLv
			snap, err := adapter.balanceSnapshot(balanceEnvelope{
				UTime: "1700000000000", TotalEq: "1000", AdjEq: "-250.5", Imr: "800", Mmr: "500", MgnRatio: "-0.501",
				Details: []balanceDetail{
					{Ccy: "USDT", Eq: "-250.5", CashBal: "0", AvailBal: "0", AvailEq: "0", FrozenBal: "0", Upl: "-250.5"},
				},
			})
			require.NoError(t, err, acctLv)
			require.Equal(t, "-250.5", snap.ExchangeEquity.String(), acctLv)
			require.Equal(t, "500", snap.MaintenanceMargin.String(), acctLv)
			require.Equal(t, "-0.501", snap.UniMMR.String(), acctLv)
		}
	})

	t.Run("零持仓零 mmr 与空串 mgnRatio 不产生虚假保证金率", func(t *testing.T) {
		for _, acctLv := range []string{"2", "3", "4"} {
			adapter := wholeAccountAdapter("http://unused")
			adapter.acctLv = acctLv
			env := balanceEnvelope{
				UTime: "1700000000000", TotalEq: "10000",
				Details: []balanceDetail{
					{Ccy: "USDT", Eq: "10000", IsoEq: "0", CashBal: "10000", AvailBal: "10000", AvailEq: "10000", FrozenBal: "0", Imr: "", Mmr: "", MgnRatio: "", Upl: "0"},
				},
			}
			if acctLv != "2" {
				env.AdjEq, env.Imr, env.Mmr, env.MgnRatio = "9500", "0", "0", ""
			}
			snap, err := adapter.balanceSnapshot(env)
			require.NoError(t, err, acctLv)
			require.True(t, snap.MaintenanceMargin.IsZero(), acctLv)
			require.True(t, snap.UniMMR.IsZero(), acctLv)
		}
	})
}

// 官方持仓样例是保证金（MARGIN）逐仓的，改成永续全仓后核对字段：pos、avgPx、markPx、lever、upl 的名字和含义。
func TestOfficialPositionSampleFields(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v5/public/instruments":
			ok(w, `[{"instId":"BTC-USDT-SWAP","instType":"SWAP","baseCcy":"","quoteCcy":"","settleCcy":"USDT","tickSz":"0.1","lotSz":"0.01","minSz":"0.01","ctVal":"1","ctValCcy":"BTC","ctType":"linear","state":"live"}]`)
		case "/api/v5/account/positions":
			require.Equal(t, "SWAP", request.URL.Query().Get("instType"))
			ok(w, officialData(t, "account_positions.json", func(row map[string]any) {
				row["instType"], row["instId"], row["mgnMode"] = "SWAP", "BTC-USDT-SWAP", "cross"
			}))
		default:
			t.Errorf("意外的路径 %s", request.URL.Path)
		}
	}))
	defer server.Close()
	adapter := swapAdapter(server.URL)
	_, err := adapter.LoadInstruments(context.Background())
	require.NoError(t, err)
	positions, err := adapter.ListPositionSnapshots(context.Background())
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.Equal(t, "0.00190433573", positions[0].SignedQuantity.String())
	require.Equal(t, "62961.4", positions[0].EntryPrice.String())
	require.Equal(t, "62891.9", positions[0].MarkPrice.String())
	require.Equal(t, "5", positions[0].Leverage.String())
	require.Equal(t, "-0.0000033452492717", positions[0].UnrealizedPnL.String())
	require.Equal(t, exchange.MarketTypeSwap, positions[0].Market)
}
