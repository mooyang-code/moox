package okx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
)

type accountRecorder struct {
	handler
	accounts []exchange.AccountSnapshot
}

func (h *accountRecorder) OnAccountSnapshot(_ context.Context, value exchange.AccountSnapshot) error {
	h.accounts = append(h.accounts, value)
	return nil
}

const balanceWithBTC = `[{"uTime":"1700000000000","totalEq":"91000","adjEq":"91000","details":[
	{"ccy":"USDT","eq":"1000","cashBal":"1000","availBal":"900","availEq":"900","frozenBal":"100","imr":"50","mmr":"5","upl":"1"},
	{"ccy":"BTC","eq":"1","cashBal":"1","availBal":"1","availEq":"1","frozenBal":"0","imr":"0","mmr":"0","upl":"0"}]}]`

func TestBalanceSnapshotOmitsPartialEquityOnBothPaths(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api/v5/account/config":
			ok(w, `[{"posMode":"net_mode"}]`)
		case "/api/v5/account/balance":
			ok(w, balanceWithBTC)
		}
	}))
	defer server.Close()
	snapshot, err := swapAdapter(server.URL).GetAccountSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Equity.IsZero() || snapshot.Present.Equity ||
		snapshot.ExchangeEquity.String() != "91000" || snapshot.AvailableFunds.String() != "900" {
		t.Fatalf("REST snapshot = %+v", snapshot)
	}
	recorder := &accountRecorder{}
	err = swapAdapter("http://unused").dispatchPrivate(context.Background(),
		[]byte(`{"arg":{"channel":"account"},"data":`+balanceWithBTC+`}`), recorder)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorder.accounts) != 1 || !recorder.accounts[0].Equity.IsZero() ||
		recorder.accounts[0].Present.Equity || !recorder.accounts[0].Present.AvailableFunds ||
		recorder.accounts[0].ExchangeEquity.String() != "91000" || recorder.accounts[0].RequiresSync {
		t.Fatalf("push = %+v", recorder.accounts)
	}
}

func TestIncrementalPushWithoutSettlementKeepsEquity(t *testing.T) {
	recorder := &accountRecorder{}
	err := swapAdapter("http://unused").dispatchPrivate(context.Background(), []byte(`{"arg":{"channel":"account"},"data":[
		{"uTime":"1700000000000","totalEq":"90000","details":[{"ccy":"BTC","eq":"1","availEq":"1","frozenBal":"0"}]}]}`), recorder)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorder.accounts) != 1 {
		t.Fatalf("accounts = %+v", recorder.accounts)
	}
	present := recorder.accounts[0].Present
	if present.Equity || present.AvailableFunds || !present.Balances || !recorder.accounts[0].RequiresSync {
		t.Fatalf("presence = %+v", recorder.accounts[0])
	}
}

func TestAccountAndPositionChannelsPushOnlyOnEvents(t *testing.T) {
	swap := New(exchange.AccountConfig{Markets: []exchange.MarketType{exchange.MarketTypeSwap}}, exchange.Credential{})
	for _, channel := range swap.privateChannels() {
		switch channel["channel"] {
		case "account", "positions":
			if channel["extraParams"] != `{"updateInterval": "0"}` {
				t.Fatalf("channel = %+v", channel)
			}
		}
	}
}

func TestOpenOrdersPaginates(t *testing.T) {
	pages := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v5/trade/orders-pending" {
			t.Fatalf("path = %s", request.URL.Path)
		}
		pages++
		start, count := 1000, 100
		if after := request.URL.Query().Get("after"); after != "" {
			if after != "901" {
				t.Fatalf("after = %s", after)
			}
			start, count = 900, 50
		}
		body := "["
		for index := 0; index < count; index++ {
			if index > 0 {
				body += ","
			}
			id := strconv.Itoa(start - index)
			body += `{"instId":"BTC-USDT-SWAP","ordId":"` + id + `","clOrdId":"c` + id + `","side":"buy","posSide":"net","ordType":"limit","px":"100","sz":"1","accFillSz":"0","state":"live","cTime":"1700000000000","uTime":"1700000000000"}`
		}
		ok(w, body+"]")
	}))
	defer server.Close()
	adapter := swapAdapter(server.URL)
	adapter.instruments[exchange.SymbolKey{Market: exchange.MarketTypeSwap, Symbol: "BTC-USDT-SWAP"}] = testInstrument()
	orders, err := adapter.ListOpenOrders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 150 || pages != 2 {
		t.Fatalf("orders=%d pages=%d", len(orders), pages)
	}
}

func TestCancelOrderSendsOneRequest(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		calls++
		ok(w, `[{"ordId":"42","clOrdId":"cid","sCode":"0","sMsg":""}]`)
	}))
	defer server.Close()
	order, err := swapAdapter(server.URL).CancelOrder(context.Background(), exchange.CancelOrderRequest{Symbol: exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTC-USDT-SWAP"), ClientOrderID: "cid"})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || order.ExchangeOrderID != "42" || order.ClientOrderID != "cid" {
		t.Fatalf("calls=%d order=%+v", calls, order)
	}
}

func TestCancelOrderPrefersExchangeOrderIDAndPreservesEmptyClientOrderID(t *testing.T) {
	var received []map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatalf("decode cancel body: %v", err)
		}
		received = append(received, body)
		switch body["ordId"] {
		case "1752588852617379840":
			// 网页/App 外部挂单没有 clOrdId，OKX 回执 clOrdId 为空串。
			ok(w, `[{"ordId":"1752588852617379840","clOrdId":"","sCode":"0","sMsg":""}]`)
		case "99":
			ok(w, `[{"ordId":"99","clOrdId":"real-cid","sCode":"0","sMsg":""}]`)
		default:
			ok(w, `[{"ordId":"77","clOrdId":"`+body["clOrdId"]+`","sCode":"0","sMsg":""}]`)
		}
	}))
	defer server.Close()

	adapter := wholeAccountAdapter(server.URL)
	spotKey := exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTC-USDT")

	// 1. 外部无 clOrdId 挂单：本地带合成占位 ClientOrderID，但有 ExchangeOrderID -> 只传 ordId，返回值不覆写伪 ClientOrderID。
	extCanceled, err := adapter.CancelOrder(context.Background(), exchange.CancelOrderRequest{
		Symbol:          spotKey,
		ClientOrderID:   "external-spot-BTC-USDT-1752588852617379840",
		ExchangeOrderID: "1752588852617379840",
	})
	if err != nil {
		t.Fatal(err)
	}
	if extCanceled.ExchangeOrderID != "1752588852617379840" || extCanceled.ClientOrderID != "" {
		t.Fatalf("external cancel = %+v", extCanceled)
	}
	if received[0]["ordId"] != "1752588852617379840" || received[0]["clOrdId"] != "" {
		t.Fatalf("external cancel body = %+v", received[0])
	}

	// 2. 普通挂单带双 ID：优先传 ordId，保留回执里的真实 clOrdId。
	normalCanceled, err := adapter.CancelOrder(context.Background(), exchange.CancelOrderRequest{
		Symbol:          spotKey,
		ClientOrderID:   "real-cid",
		ExchangeOrderID: "99",
	})
	if err != nil {
		t.Fatal(err)
	}
	if normalCanceled.ExchangeOrderID != "99" || normalCanceled.ClientOrderID != "real-cid" {
		t.Fatalf("normal cancel = %+v", normalCanceled)
	}
	if received[1]["ordId"] != "99" || received[1]["clOrdId"] != "" {
		t.Fatalf("normal cancel body = %+v", received[1])
	}

	// 3. 仅有 ClientOrderID 时回退传 clOrdId。
	fallbackCanceled, err := adapter.CancelOrder(context.Background(), exchange.CancelOrderRequest{
		Symbol:        spotKey,
		ClientOrderID: "only-cid",
	})
	if err != nil {
		t.Fatal(err)
	}
	if fallbackCanceled.ExchangeOrderID != "77" || fallbackCanceled.ClientOrderID != "only-cid" {
		t.Fatalf("fallback cancel = %+v", fallbackCanceled)
	}
	if received[2]["clOrdId"] != "only-cid" || received[2]["ordId"] != "" {
		t.Fatalf("fallback cancel body = %+v", received[2])
	}
}

func TestOfficialAccountPushUsesCashBalance(t *testing.T) {
	raw, err := os.ReadFile("testdata/account_push.json")
	if err != nil {
		t.Fatal(err)
	}
	recorder := &accountRecorder{}
	if err := swapAdapter("http://unused").dispatchPrivate(context.Background(), raw, recorder); err != nil {
		t.Fatal(err)
	}
	if len(recorder.accounts) != 1 {
		t.Fatalf("accounts = %+v", recorder.accounts)
	}
	snapshot := recorder.accounts[0]
	var usdtTotal string
	for _, b := range snapshot.Balances {
		if b.Asset == "USDT" {
			usdtTotal = b.Total.String()
		}
	}
	if usdtTotal != "4750.426970691436" || !snapshot.Equity.IsZero() || snapshot.Present.Equity ||
		snapshot.ExchangeEquity.String() != "55444.12216906034" || snapshot.AvailableFunds.String() != "4734.371190691435" ||
		!snapshot.Present.AvailableFunds || snapshot.ExchangeUpdatedAt.UnixMilli() != 1705564223311 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

func TestOKXErrorCodeClassification(t *testing.T) {
	for code, want := range map[string]exchange.ErrorKind{
		"50014": exchange.ErrorRejected, // 参数不能为空
		"50000": exchange.ErrorRejected, // 请求体为空
		"50111": exchange.ErrorAuthentication,
		"50113": exchange.ErrorAuthentication,
		"50105": exchange.ErrorAuthentication,
		"50004": exchange.ErrorTransportUnknown,
		"50013": exchange.ErrorTransportUnknown,
		"51149": exchange.ErrorTransportUnknown,
		"50011": exchange.ErrorOrderRateLimited,
		"51603": exchange.ErrorOrderNotFound,
		"51016": exchange.ErrorTransportUnknown, // 客户端订单号重复：原单可能已受理
	} {
		if err := classifyOKXCode(code, "x"); !exchange.IsKind(err, want) {
			t.Fatalf("%s: err = %v, want %s", code, err, want)
		}
	}
}

// 50102（时间戳过期）订单仍按结果未知处理，同时记一条“检查 NTP”的关注项。
func TestClassifyTimestampExpiredNotesClockSkew(t *testing.T) {
	if err := classifyOKXCode("50102", "Timestamp request expired"); !exchange.IsKind(err, exchange.ErrorTransportUnknown) {
		t.Fatalf("err = %v", err)
	}
	details := telemetry.Recent(telemetry.AttentionClockSkew, time.Now(), time.Minute)
	if len(details) == 0 || details[0] != "OKX：本机时钟与交易所相差过大，请检查 NTP" {
		t.Fatalf("关注项 = %v", details)
	}
}
