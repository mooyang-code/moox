package okx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/httpclient"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
)

// OKX 现货+永续双市场通过单 WholeAccount 适配器直接设全仓和杠杆：
// 适配器必须实现 execution.SymbolConfigurer，对 SWAP 标的生效，对 SPOT 标的拒绝。
func TestWholeAccountSetsOKXSwapLeverageAndRejectsSpot(t *testing.T) {
	var leverageBody map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/v5/account/set-leverage" {
			t.Fatalf("意外请求 %s", request.URL.Path)
		}
		if err := json.NewDecoder(request.Body).Decode(&leverageBody); err != nil {
			t.Fatal(err)
		}
		ok(w, `[{"instId":"BTC-USDT-SWAP","lever":"3","mgnMode":"cross","posSide":"net"}]`)
	}))
	defer server.Close()
	adapter := newWithClient(exchange.AccountConfig{
		TradingAccountID: "account-1", Exchange: exchange.ExchangeOKX,
		Markets:       []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
		ExecutionMode: exchange.ExecutionModeLive, AccountMode: exchange.AccountModeOKXUnified,
		SettlementAsset: "USDT", MarginMode: exchange.MarginModeCross,
	}, exchange.Credential{APIKey: "key", APISecret: "secret", Passphrase: "pass"}, httpclient.New(server.URL))

	var _ execution.SymbolConfigurer = adapter
	key := exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTC-USDT-SWAP")
	if err := adapter.SetMarginMode(context.Background(), key, exchange.MarginModeCross); err != nil {
		t.Fatalf("SetMarginMode = %v", err)
	}
	if err := adapter.SetLeverage(context.Background(), key, shared.MustDecimal("3")); err != nil {
		t.Fatalf("SetLeverage = %v", err)
	}
	if leverageBody["instId"] != "BTC-USDT-SWAP" || leverageBody["lever"] != "3" || leverageBody["mgnMode"] != "cross" {
		t.Fatalf("设杠杆请求 = %+v", leverageBody)
	}
	// 现货标的不允许设全仓和杠杆。
	spotKey := exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTC-USDT")
	if err := adapter.SetMarginMode(context.Background(), spotKey, exchange.MarginModeCross); !exchange.IsKind(err, exchange.ErrorRejected) {
		t.Fatalf("现货 SetMarginMode = %v", err)
	}
	if err := adapter.SetLeverage(context.Background(), spotKey, shared.MustDecimal("3")); !exchange.IsKind(err, exchange.ErrorRejected) {
		t.Fatalf("现货 SetLeverage = %v", err)
	}
}
