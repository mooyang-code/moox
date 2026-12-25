package binance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/httpclient"
)

func TestNewUsesFixedEnvironmentEndpoints(t *testing.T) {
	tests := []struct {
		name        string
		environment exchange.AccountEnvironment
		spot        string
		swap        string
		spotStream  string
		swapStream  string
	}{
		{
			name: "production", environment: exchange.AccountEnvironmentProduction,
			spot: productionSpotURL, swap: productionSwapURL,
			spotStream: "wss://ws-api.binance.com:443/ws-api/v3",
			// 合约用户数据流在 /private 下，旧地址 /ws/ 已下线。
			swapStream: "wss://fstream.binance.com/private/ws/",
		},
		{
			name: "testnet", environment: exchange.AccountEnvironmentTestnet,
			spot: testnetSpotURL, swap: testnetSwapURL,
			spotStream: "wss://ws-api.testnet.binance.vision/ws-api/v3",
			swapStream: "wss://demo-fstream.binance.com/private/ws/",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := exchange.AccountConfig{
				Environment: test.environment, Markets: []exchange.MarketType{exchange.MarketTypeSpot},
			}
			adapter := New(config, exchange.Credential{})
			if adapter.spot.BaseURL != test.spot || adapter.swap.BaseURL != test.swap {
				t.Fatalf(
					"REST endpoints = %q, %q; want %q, %q",
					adapter.spot.BaseURL, adapter.swap.BaseURL, test.spot, test.swap,
				)
			}
			if got := privateStreamEndpoint(config); got != test.spotStream {
				t.Fatalf("SPOT stream = %q, want %q", got, test.spotStream)
			}
			config.Markets = []exchange.MarketType{exchange.MarketTypeSwap}
			if got := privateStreamEndpoint(config); got != test.swapStream {
				t.Fatalf("SWAP stream = %q, want %q", got, test.swapStream)
			}
		})
	}
}

func TestAdapterRequestValidationContract(t *testing.T) {
	adapter := testAdapter(exchange.MarketTypeSpot, "http://unused")
	base := orderRequest(exchange.OrderTypeMarket)
	price := shared.MustDecimal("100")
	tests := []struct {
		name   string
		mutate func(*exchange.OrderRequest)
	}{
		{"MARKET rejects price", func(request *exchange.OrderRequest) {
			request.LimitPrice = &price
		}},
		{"MARKET rejects time in force", func(request *exchange.OrderRequest) {
			request.FillPolicy = exchange.FillPolicyGTC
		}},
		{"LIMIT requires price", func(request *exchange.OrderRequest) {
			request.OrderType = exchange.OrderTypeLimit
			request.FillPolicy = exchange.FillPolicyGTC
		}},
		{"SPOT rejects reduce only", func(request *exchange.OrderRequest) {
			request.ReduceOnly = true
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := base
			test.mutate(&request)
			_, err := adapter.PlaceOrder(context.Background(), request)
			if !exchange.IsKind(err, exchange.ErrorRejected) {
				t.Fatalf("PlaceOrder() error = %v, want REJECTED", err)
			}
		})
	}
}

func TestAdapterOrderMappings(t *testing.T) {
	tests := []struct {
		name   string
		market exchange.MarketType
		order  exchange.OrderRequest
		check  func(*testing.T, url.Values)
	}{
		{
			name: "spot market", market: exchange.MarketTypeSpot,
			order: orderRequest(exchange.OrderTypeMarket),
			check: func(t *testing.T, values url.Values) {
				if values.Get("type") != "MARKET" || values.Has("price") || values.Has("timeInForce") {
					t.Fatalf("unexpected MARKET query: %v", values)
				}
			},
		},
		{
			name: "spot limit", market: exchange.MarketTypeSpot,
			order: limitOrderRequest(),
			check: func(t *testing.T, values url.Values) {
				if values.Get("type") != "LIMIT" || values.Get("price") != "100.5" ||
					values.Get("timeInForce") != "IOC" {
					t.Fatalf("unexpected LIMIT query: %v", values)
				}
			},
		},
		{
			name: "swap market net reduce only", market: exchange.MarketTypeSwap,
			order: func() exchange.OrderRequest {
				request := orderRequest(exchange.OrderTypeMarket)
				request.PositionSide = exchange.PositionSideNet
				request.ReduceOnly = true
				return request
			}(),
			check: func(t *testing.T, values url.Values) {
				if values.Get("positionSide") != "BOTH" || values.Get("reduceOnly") != "true" {
					t.Fatalf("unexpected SWAP query: %v", values)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodPost {
					t.Errorf("method = %s", request.Method)
				}
				test.check(t, request.URL.Query())
				_, _ = io.WriteString(w, `{"orderId":42,"clientOrderId":"cid","symbol":"BTCUSDT","status":"NEW"}`)
			}))
			defer server.Close()
			adapter := testAdapter(test.market, server.URL)
			order, err := adapter.PlaceOrder(context.Background(), test.order)
			if err != nil {
				t.Fatal(err)
			}
			if order.ClientOrderID != "cid" || order.ReduceOnly != test.order.ReduceOnly {
				t.Fatalf("roundtrip order = %+v", order)
			}
		})
	}
}

func TestLoadSwapInstruments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"symbols":[{"symbol":"BTCUSDT","contractType":"PERPETUAL","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","marginAsset":"USDT","filters":[{"filterType":"PRICE_FILTER","tickSize":"0.1"},{"filterType":"LOT_SIZE","stepSize":"0.001","minQty":"0.001"},{"filterType":"MIN_NOTIONAL","notional":"5"}]}]}`)
	}))
	defer server.Close()
	adapter := testAdapter(exchange.MarketTypeSwap, server.URL)
	instruments, err := adapter.LoadInstruments(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(instruments) != 1 || instruments[0].ExchangeSymbol != "BTCUSDT" || !instruments[0].Linear ||
		instruments[0].InstrumentID != "BTC-USDT-SWAP" ||
		instruments[0].ContractValue.String() != "1" ||
		instruments[0].SettlementAsset != "USDT" {
		t.Fatalf("instrument = %+v", instruments)
	}
}

func TestGetReferencePriceUsesMarketTicker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v3/ticker/price" {
			t.Fatalf("request = %s?%s", request.URL.Path, request.URL.RawQuery)
		}
		// 优先用全市场接口，没有这个标的时才退回单标的接口。
		if request.URL.Query().Get("symbol") == "" {
			_, _ = io.WriteString(w, `[{"symbol":"ETHUSDT","price":"9"}]`)
			return
		}
		_, _ = io.WriteString(w, `{"symbol":"BTCUSDT","price":"100.25"}`)
	}))
	defer server.Close()

	before := time.Now()
	quote, err := testAdapter(exchange.MarketTypeSpot, server.URL).
		GetReferencePrice(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTCUSDT"))
	if err != nil {
		t.Fatal(err)
	}
	if quote.Price.String() != "100.25" || quote.UpdatedAt.Before(before) {
		t.Fatalf("quote = %+v", quote)
	}
}

func TestGetTerminalOrderAndTypedErrors(t *testing.T) {
	t.Run("terminal lookup", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.URL.Query().Get("origClientOrderId") != "cid" {
				t.Fatalf("query = %v", request.URL.Query())
			}
			_, _ = io.WriteString(w, `{"orderId":42,"clientOrderId":"cid","symbol":"BTCUSDT","type":"MARKET","side":"BUY","origQty":"1","executedQty":"1","cummulativeQuoteQty":"100","status":"FILLED"}`)
		}))
		defer server.Close()
		order, err := testAdapter(exchange.MarketTypeSpot, server.URL).
			GetOrder(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTCUSDT"), "cid")
		if err != nil || order.Status != exchange.OrderStatusFilled ||
			order.AveragePrice.String() != "100" {
			t.Fatalf("order=%+v err=%v", order, err)
		}
	})
	t.Run("rate limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"code":-1003,"msg":"slow down"}`)
		}))
		defer server.Close()
		_, err := testAdapter(exchange.MarketTypeSpot, server.URL).
			GetOrder(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTCUSDT"), "cid")
		if !exchange.IsKind(err, exchange.ErrorRateLimited) {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("unavailable historical cumulative quote", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"orderId":42,"clientOrderId":"cid","symbol":"BTCUSDT","type":"MARKET","side":"BUY","origQty":"1","executedQty":"1","cummulativeQuoteQty":"-1","status":"FILLED"}`)
		}))
		defer server.Close()
		order, err := testAdapter(exchange.MarketTypeSpot, server.URL).
			GetOrder(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTCUSDT"), "cid")
		if err != nil || !order.AveragePrice.IsZero() {
			t.Fatalf("order=%+v err=%v", order, err)
		}
	})
	t.Run("server ambiguity", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer server.Close()
		_, err := testAdapter(exchange.MarketTypeSpot, server.URL).
			PlaceOrder(context.Background(), orderRequest(exchange.OrderTypeMarket))
		if !exchange.IsKind(err, exchange.ErrorTransportUnknown) {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestListRecentFillsNormalizesSwap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("symbol") != "BTCUSDT" ||
			request.URL.Query().Get("fromId") != "7" {
			if request.URL.Query().Get("orderId") != "42" {
				t.Fatalf("query = %v", request.URL.Query())
			}
			_, _ = io.WriteString(w, `{"orderId":42,"clientOrderId":"cid","symbol":"BTCUSDT"}`)
			return
		}
		_, _ = io.WriteString(w, `[{"id":7,"orderId":42,"symbol":"BTCUSDT","price":"100","qty":"0.01","commission":"-0.001","commissionAsset":"USDT","realizedPnl":"2.5","time":1700000000000,"buyer":true,"maker":false,"side":"BUY","positionSide":"BOTH"}]`)
	}))
	defer server.Close()
	fills, cursor, err := testAdapter(exchange.MarketTypeSwap, server.URL).
		ListRecentFills(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT"), "6")
	if err != nil {
		t.Fatal(err)
	}
	if len(fills) != 1 || fills[0].Quantity.String() != "0.01" ||
		fills[0].Fee.String() != "0.001" ||
		fills[0].PositionSide != exchange.PositionSideNet ||
		fills[0].SettlementAsset != "USDT" ||
		fills[0].ClientOrderID != "cid" || cursor != "7" {
		t.Fatalf("fills=%+v cursor=%s", fills, cursor)
	}
}

func TestListRecentFillsConsumesEveryCatchUpPage(t *testing.T) {
	pageCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter,
		request *http.Request,
	) {
		if request.URL.Path == "/api/v3/order" {
			_, _ = io.WriteString(
				writer,
				`{"orderId":42,"clientOrderId":"cid","symbol":"BTCUSDT"}`,
			)
			return
		}
		pageCalls++
		fromID := request.URL.Query().Get("fromId")
		if request.URL.Query().Get("limit") != "1000" {
			t.Fatalf("query = %v", request.URL.Query())
		}
		count := 1000
		start := 0
		if fromID == "1000" {
			count = 1
			start = 1000
		} else if fromID != "0" {
			t.Fatalf("fromId = %s", fromID)
		}
		rows := make([]tradePayload, 0, count)
		for id := start; id < start+count; id++ {
			rows = append(rows, tradePayload{
				ID: json.Number(fmt.Sprint(id)), OrderID: json.Number("42"),
				Symbol: "BTCUSDT", Price: "100", Qty: "0.01",
				Commission: "0", CommissionAsset: "USDT", Time: 1,
				IsBuyer: true,
			})
		}
		_ = json.NewEncoder(writer).Encode(rows)
	}))
	defer server.Close()

	fills, cursor, err := testAdapter(exchange.MarketTypeSpot, server.URL).
		ListRecentFills(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTCUSDT"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(fills) != 1001 || cursor != "1000" || pageCalls != 2 {
		t.Fatalf("fills=%d cursor=%s pageCalls=%d", len(fills), cursor, pageCalls)
	}
}

func TestMutationWithMalformedSuccessResponseIsTransportUnknown(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"orderId":`)
	}))
	defer server.Close()
	_, err := testAdapter(exchange.MarketTypeSpot, server.URL).
		PlaceOrder(context.Background(), orderRequest(exchange.OrderTypeMarket))
	if !exchange.IsKind(err, exchange.ErrorTransportUnknown) {
		t.Fatalf("error = %v", err)
	}
}

func TestRejectsHedgeModeAccount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/fapi/v1/positionSide/dual" {
			t.Fatalf("unexpected path %s", request.URL.Path)
		}
		_, _ = io.WriteString(w, `{"dualSidePosition":true}`)
	}))
	defer server.Close()
	_, err := testAdapter(exchange.MarketTypeSwap, server.URL).
		GetAccountSnapshot(context.Background())
	if !exchange.IsKind(err, exchange.ErrorRejected) {
		t.Fatalf("error = %v", err)
	}
}

func TestSwapAccountSnapshotUsesAssetUpdateTime(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter,
		request *http.Request,
	) {
		switch request.URL.Path {
		case "/fapi/v1/positionSide/dual":
			_, _ = io.WriteString(writer, `{"dualSidePosition":false}`)
		case "/fapi/v3/positionRisk":
			// 未实现盈亏只取持仓接口，不取账户接口的 totalUnrealizedProfit。
			_, _ = io.WriteString(writer, `[{"symbol":"BTCUSDT","positionSide":"BOTH","positionAmt":"1","entryPrice":"100","markPrice":"90","unRealizedProfit":"-10","initialMargin":"20","notional":"90"}]`)
		case "/fapi/v3/account":
			_, _ = io.WriteString(writer, `{
				"totalWalletBalance":"100","totalMarginBalance":"90","availableBalance":"80",
				"totalInitialMargin":"20","totalMaintMargin":"2",
				"totalUnrealizedProfit":"999",
				"assets":[
					{"asset":"USDT","walletBalance":"100","availableBalance":"80",
					 "initialMargin":"20","unrealizedProfit":"1","updateTime":1700000000000}
				]
			}`)
		default:
			t.Fatalf("unexpected path %s", request.URL.Path)
		}
	}))
	defer server.Close()
	snapshot, err := testAdapter(exchange.MarketTypeSwap, server.URL).
		GetAccountSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ExchangeUpdatedAt.UnixMilli() != 1_700_000_000_000 ||
		snapshot.AvailableFunds.String() != "80" ||
		snapshot.Equity.String() != "90" ||
		snapshot.UnrealizedPnL.String() != "-10" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

// 普通账户允许多资产模式（保证金币需要）：不再因 multiAssetsMargin=true 拒绝，也不再请求这个接口。
func TestSwapAccountSnapshotAcceptsMultiAssetsMode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/fapi/v1/positionSide/dual":
			_, _ = io.WriteString(writer, `{"dualSidePosition":false}`)
		case "/fapi/v3/positionRisk":
			_, _ = io.WriteString(writer, `[]`)
		case "/fapi/v3/account":
			_, _ = writer.Write(sample(t, "fapi_account_v3.json"))
		default:
			t.Fatalf("unexpected path %s", request.URL.Path)
		}
	}))
	defer server.Close()
	if _, err := testAdapter(exchange.MarketTypeSwap, server.URL).GetAccountSnapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func testAdapter(market exchange.MarketType, baseURL string) *Adapter {
	config := exchange.AccountConfig{
		TradingAccountID: "account-1", Exchange: exchange.ExchangeBinance,
		Markets: []exchange.MarketType{market}, ExecutionMode: exchange.ExecutionModeLive,
		SettlementAsset: "USDT",
	}
	if market == exchange.MarketTypeSwap {
		config.MarginMode = exchange.MarginModeCross
	}
	client := httpclient.New(baseURL)
	return newWithClients(config, exchange.Credential{APIKey: "key", APISecret: "secret"}, client, client)
}

func newWithClients(
	config exchange.AccountConfig,
	credential exchange.Credential,
	spot *httpclient.Client,
	swap *httpclient.Client,
) *Adapter {
	adapter := New(config, credential)
	if spot != nil {
		adapter.spot = spot
	}
	if swap != nil {
		adapter.swap = swap
	}
	return adapter
}

func orderRequest(orderType exchange.OrderType) exchange.OrderRequest {
	return exchange.OrderRequest{
		ClientOrderID: "cid", ExchangeSymbol: "BTCUSDT", OrderType: orderType,
		Side: exchange.SideBuy, Quantity: shared.MustDecimal("1"),
	}
}

func limitOrderRequest() exchange.OrderRequest {
	request := orderRequest(exchange.OrderTypeLimit)
	price := shared.MustDecimal("100.5")
	request.LimitPrice = &price
	request.FillPolicy = exchange.FillPolicyIOC
	return request
}

// 合约账户里有本地标的表外的合约（USDC 本位永续、交割合约）：持仓、挂单和私有流都跳过它们；
// 账户快照的未实现盈亏仍按整个账户算；标的表还没加载时不过滤。
func TestSwapSkipsInstrumentsOutsideLoadedTable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/fapi/v1/positionSide/dual":
			_, _ = io.WriteString(w, `{"dualSidePosition":false}`)
		case "/fapi/v3/positionRisk":
			_, _ = io.WriteString(w, `[{"symbol":"BTCUSDC","positionSide":"BOTH","positionAmt":"2","entryPrice":"100","markPrice":"95","unRealizedProfit":"-5","isolatedWallet":"0","updateTime":1700000000000},`+
				`{"symbol":"BTCUSDT","positionSide":"BOTH","positionAmt":"1","entryPrice":"100","markPrice":"90","unRealizedProfit":"-10","isolatedWallet":"0","updateTime":1700000000000}]`)
		case "/fapi/v1/openOrders":
			_, _ = io.WriteString(w, `[{"orderId":2,"clientOrderId":"manual","symbol":"BTCUSDT_250328","type":"LIMIT","timeInForce":"GTC","side":"BUY","positionSide":"BOTH","origQty":"1","executedQty":"0","price":"90","status":"NEW","time":1,"updateTime":2},`+
				`{"orderId":1,"clientOrderId":"cid","symbol":"BTCUSDT","type":"LIMIT","timeInForce":"GTC","side":"BUY","positionSide":"BOTH","origQty":"1","executedQty":"0","price":"90","status":"NEW","time":1,"updateTime":2}]`)
		case "/fapi/v3/account":
			_, _ = io.WriteString(w, `{"totalMarginBalance":"90","availableBalance":"80","totalInitialMargin":"20","totalMaintMargin":"2",
				"assets":[{"asset":"USDT","walletBalance":"100","availableBalance":"80","updateTime":1700000000000}]}`)
		default:
			t.Fatalf("unexpected path %s", request.URL.Path)
		}
	}))
	defer server.Close()

	unloaded := testAdapter(exchange.MarketTypeSwap, server.URL)
	if positions, err := unloaded.ListPositionSnapshots(context.Background()); err != nil || len(positions) != 2 {
		t.Fatalf("标的表没加载时不过滤：positions = %+v, err = %v", positions, err)
	}

	adapter := testAdapter(exchange.MarketTypeSwap, server.URL)
	adapter.instruments[exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT")] = exchange.Instrument{ExchangeSymbol: "BTCUSDT"}
	positions, err := adapter.ListPositionSnapshots(context.Background())
	if err != nil || len(positions) != 1 || positions[0].ExchangeSymbol != "BTCUSDT" {
		t.Fatalf("positions = %+v, err = %v", positions, err)
	}
	orders, err := adapter.ListOpenOrders(context.Background())
	if err != nil || len(orders) != 1 || orders[0].ExchangeSymbol != "BTCUSDT" {
		t.Fatalf("orders = %+v, err = %v", orders, err)
	}
	snapshot, err := adapter.GetAccountSnapshot(context.Background())
	if err != nil || snapshot.UnrealizedPnL.String() != "-15" {
		t.Fatalf("snapshot = %+v, err = %v", snapshot, err)
	}

	handler := &recordingHandler{}
	if err := adapter.dispatchPrivate(context.Background(), []byte(`{
		"e":"ORDER_TRADE_UPDATE","o":{
			"x":"TRADE","s":"BTCUSDC","S":"BUY","o":"MARKET","f":"GTC",
			"c":"manual","i":42,"X":"FILLED","ps":"BOTH","R":false,
			"q":"1","z":"1","ap":"100","t":7,"l":"1","L":"100",
			"n":"0.01","N":"USDC","rp":"0","m":false,"T":1700000000000
		}
	}`), handler); err != nil {
		t.Fatal(err)
	}
	if err := adapter.dispatchPrivate(context.Background(), []byte(`{
		"e":"ACCOUNT_UPDATE","E":1700000000000,
		"a":{"B":[],"P":[{"s":"BTCUSDC","pa":"1","ep":"100","up":"0","mt":"cross","ps":"BOTH"}]}
	}`), handler); err != nil {
		t.Fatal(err)
	}
	if len(handler.orders) != 0 || len(handler.fills) != 0 || len(handler.positions) != 0 {
		t.Fatalf("orders=%+v fills=%+v positions=%+v", handler.orders, handler.fills, handler.positions)
	}
}

func TestListPositionSnapshotsParsesV3Response(t *testing.T) {
	serve := func(body string) *Adapter {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(server.Close)
		return testAdapter(exchange.MarketTypeSwap, server.URL)
	}
	// 字段与官方 Position Information V3 一致：没有 marginType 和 leverage。
	const row = `"symbol":"BTCUSDT","positionSide":"BOTH","positionAmt":"0.01","entryPrice":"50000","breakEvenPrice":"50010","markPrice":"51000","unRealizedProfit":"10","liquidationPrice":"0","notional":"510","marginAsset":"USDT","initialMargin":"102","maintMargin":"3","positionInitialMargin":"102","openOrderInitialMargin":"0","adl":2,"bidNotional":"0","askNotional":"0","updateTime":1700000000000`
	positions, err := serve(`[{` + row + `,"isolatedMargin":"0","isolatedWallet":"0"}]`).ListPositionSnapshots(context.Background())
	if err != nil {
		t.Fatalf("全仓持仓应解析成功：%v", err)
	}
	if len(positions) != 1 || positions[0].Leverage.String() != "5" || positions[0].UsedMargin.String() != "102" {
		t.Fatalf("positions = %+v", positions)
	}
	// 逐仓持仓不报错：标记为逐仓，其余持仓照常解析。
	positions, err = serve(`[{` + row + `,"isolatedMargin":"100","isolatedWallet":"100"},{` +
		strings.Replace(row, `"BTCUSDT"`, `"ETHUSDT"`, 1) + `,"isolatedWallet":"0"}]`).ListPositionSnapshots(context.Background())
	if err != nil || len(positions) != 2 {
		t.Fatalf("账户里有逐仓持仓时不应整体报错：%+v err=%v", positions, err)
	}
	cross, isolated := exchange.SplitIsolated(positions)
	if len(isolated) != 1 || isolated[0].ExchangeSymbol != "BTCUSDT" ||
		len(cross) != 1 || cross[0].ExchangeSymbol != "ETHUSDT" || cross[0].Leverage.String() != "5" {
		t.Fatalf("cross=%+v isolated=%+v", cross, isolated)
	}
	noMargin := strings.ReplaceAll(row, `"positionInitialMargin":"102"`, `"positionInitialMargin":"0"`)
	noMargin = strings.ReplaceAll(noMargin, `"initialMargin":"102"`, `"initialMargin":"0"`)
	positions, err = serve(`[{` + noMargin + `,"isolatedWallet":"0"}]`).ListPositionSnapshots(context.Background())
	if err != nil || positions[0].Leverage.String() != "1" {
		t.Fatalf("取不到保证金时按 1 倍：%+v err=%v", positions, err)
	}
}

// 下架流程中的 USDT 永续（PERPETUAL_DELIVERING）要留在标的表里，否则它的持仓会被当成表外合约跳过、清不掉。
func TestLoadInstrumentsKeepsDeliveringPerpetual(t *testing.T) {
	const filters = `"filters":[{"filterType":"PRICE_FILTER","tickSize":"0.1"},{"filterType":"LOT_SIZE","stepSize":"0.001","minQty":"0.001"},{"filterType":"MIN_NOTIONAL","notional":"5"}]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/fapi/v1/exchangeInfo":
			_, _ = io.WriteString(w, `{"symbols":[`+
				`{"symbol":"BTCUSDT","contractType":"PERPETUAL","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","marginAsset":"USDT",`+filters+`},`+
				`{"symbol":"OLDUSDT","contractType":"PERPETUAL_DELIVERING","status":"TRADING","baseAsset":"OLD","quoteAsset":"USDT","marginAsset":"USDT",`+filters+`},`+
				`{"symbol":"ANUUUSDT","contractType":"TRADIFI_PERPETUAL","status":"TRADING","baseAsset":"ANUU","quoteAsset":"USDT","marginAsset":"USDT",`+filters+`},`+
				`{"symbol":"BTCUSDT_270326","contractType":"CURRENT_QUARTER","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","marginAsset":"USDT",`+filters+`}]}`)
		case "/fapi/v1/positionSide/dual":
			_, _ = io.WriteString(w, `{"dualSidePosition":false}`)
		case "/fapi/v3/positionRisk":
			_, _ = io.WriteString(w, `[{"symbol":"OLDUSDT","positionSide":"BOTH","positionAmt":"2","entryPrice":"100","markPrice":"95","unRealizedProfit":"-5","isolatedWallet":"0","updateTime":1700000000000}]`)
		default:
			t.Fatalf("unexpected path %s", request.URL.Path)
		}
	}))
	defer server.Close()

	adapter := testAdapter(exchange.MarketTypeSwap, server.URL)
	instruments, err := adapter.LoadInstruments(context.Background())
	if err != nil || len(instruments) != 3 || instruments[2].ExchangeSymbol != "ANUUUSDT" {
		t.Fatalf("普通永续、下架中的永续、股票类永续都要收，季度合约不收：%+v, err = %v", instruments, err)
	}
	positions, err := adapter.ListPositionSnapshots(context.Background())
	if err != nil || len(positions) != 1 || positions[0].ExchangeSymbol != "OLDUSDT" {
		t.Fatalf("positions = %+v, err = %v", positions, err)
	}
}

// 一条标的内容不全（最小价位为 0）：其余照常加载，这一条只留代码并标记；它上面的持仓不能被当成表外合约跳过。全部不全时报错。
func TestLoadInstrumentsSkipsMalformedRecord(t *testing.T) {
	symbol := func(name, base, tick string) string {
		return `{"symbol":"` + name + `","contractType":"PERPETUAL","status":"TRADING","baseAsset":"` + base + `","quoteAsset":"USDT","marginAsset":"USDT",` +
			`"filters":[{"filterType":"PRICE_FILTER","tickSize":"` + tick + `"},{"filterType":"LOT_SIZE","stepSize":"0.001","minQty":"0.001"}]}`
	}
	body := `{"symbols":[` + symbol("BTCUSDT", "BTC", "0.1") + `,` + symbol("NEWUSDT", "NEW", "0") + `]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/fapi/v1/exchangeInfo":
			_, _ = io.WriteString(w, body)
		case "/fapi/v1/positionSide/dual":
			_, _ = io.WriteString(w, `{"dualSidePosition":false}`)
		case "/fapi/v3/positionRisk":
			_, _ = io.WriteString(w, `[{"symbol":"NEWUSDT","positionSide":"BOTH","positionAmt":"2","entryPrice":"100","markPrice":"95","unRealizedProfit":"-5","isolatedWallet":"0","updateTime":1700000000000}]`)
		default:
			t.Errorf("unexpected path %s", request.URL.Path)
		}
	}))
	defer server.Close()
	adapter := testAdapter(exchange.MarketTypeSwap, server.URL)
	instruments, err := adapter.LoadInstruments(context.Background())
	if err != nil || len(instruments) != 2 || instruments[0].Malformed || !instruments[1].Malformed || instruments[1].ExchangeSymbol != "NEWUSDT" {
		t.Fatalf("instruments = %+v, err = %v", instruments, err)
	}
	positions, err := adapter.ListPositionSnapshots(context.Background())
	if err != nil || len(positions) != 1 {
		t.Fatalf("positions = %+v, err = %v", positions, err)
	}
	body = `{"symbols":[` + symbol("NEWUSDT", "NEW", "0") + `]}`
	if _, err := adapter.LoadInstruments(context.Background()); err == nil {
		t.Fatal("一条都解析不出时应报错")
	}
}
