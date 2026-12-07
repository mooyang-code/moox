package binance

import (
	"context"
	"net/http"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/stretchr/testify/require"
)

// 按 ExchangeOrderID 撤单时，普通户（现货/合约）与统一户（margin/um）均优先传 orderId，
// 且不用请求里可能合成的伪 ClientOrderID 覆写交易所回执；无 ExchangeOrderID 时回退传 origClientOrderId。
func TestCancelOrderPrefersExchangeOrderIDAndDoesNotOverwriteClientOrderID(t *testing.T) {
	ctx := context.Background()

	t.Run("standard-spot", func(t *testing.T) {
		state, server := newPMServer(t, map[string]string{
			"DELETE /api/v3/order": `{"symbol":"LTCBTC","orderId":28,"origClientOrderId":"","clientOrderId":"cancelMyOrder1","transactTime":1507725176595,"price":"1.00000000","origQty":"10.00000000","executedQty":"0","cummulativeQuoteQty":"0","status":"CANCELED","timeInForce":"GTC","type":"LIMIT","side":"SELL"}`,
		})
		spot := testAdapter(exchange.MarketTypeSpot, server.URL)
		key := exchange.NewSymbolKey(exchange.MarketTypeSpot, "LTCBTC")

		canceled, err := spot.CancelOrder(ctx, exchange.CancelOrderRequest{
			Symbol:          key,
			ClientOrderID:   "external-spot-LTCBTC-28",
			ExchangeOrderID: "28",
		})
		require.NoError(t, err)
		require.Equal(t, "28", canceled.ExchangeOrderID)
		require.Empty(t, canceled.ClientOrderID, "现货按 orderId 撤单回执 origClientOrderId 为空时不能覆写伪 ClientOrderID 或撤单请求 ID")

		reqs := state.find(http.MethodDelete, "/api/v3/order")
		require.Len(t, reqs, 1)
		require.Equal(t, "28", reqs[0].Query.Get("orderId"))
		require.Empty(t, reqs[0].Query.Get("origClientOrderId"))
	})

	t.Run("standard-spot-preserves-real-orig-client-id", func(t *testing.T) {
		state, server := newPMServer(t, map[string]string{
			"DELETE /api/v3/order": samplePath(t, "gct_spot_cancel_order.json"),
		})
		spot := testAdapter(exchange.MarketTypeSpot, server.URL)
		key := exchange.NewSymbolKey(exchange.MarketTypeSpot, "LTCBTC")

		canceled, err := spot.CancelOrder(ctx, exchange.CancelOrderRequest{
			Symbol:          key,
			ClientOrderID:   "external-spot-LTCBTC-28",
			ExchangeOrderID: "28",
		})
		require.NoError(t, err)
		require.Equal(t, "myOrder1", canceled.ClientOrderID, "优先取回执里的 origClientOrderId，不用伪 ClientOrderID 覆写")
		reqs := state.find(http.MethodDelete, "/api/v3/order")
		require.Len(t, reqs, 1)
		require.Equal(t, "28", reqs[0].Query.Get("orderId"))
		require.Empty(t, reqs[0].Query.Get("origClientOrderId"))
	})

	t.Run("standard-swap", func(t *testing.T) {
		swapNoClient := withFields(t, "fapi_order_cancel.json", map[string]any{
			"positionSide":  "BOTH",
			"clientOrderId": "",
		})
		state, server := newPMServer(t, map[string]string{
			"DELETE /fapi/v1/order": swapNoClient,
		})
		swap := testAdapter(exchange.MarketTypeSwap, server.URL)
		key := exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT")

		canceled, err := swap.CancelOrder(ctx, exchange.CancelOrderRequest{
			Symbol:          key,
			ClientOrderID:   "external-swap-BTCUSDT-283194212",
			ExchangeOrderID: "283194212",
		})
		require.NoError(t, err)
		require.Equal(t, "283194212", canceled.ExchangeOrderID)
		require.Empty(t, canceled.ClientOrderID, "合约按 orderId 撤单不能把伪 ClientOrderID 覆写到回执里")

		// 无 ExchangeOrderID 时回退传 origClientOrderId。
		fallback, err := swap.CancelOrder(ctx, exchange.CancelOrderRequest{
			Symbol:        key,
			ClientOrderID: "real-swap-cid",
		})
		require.NoError(t, err)
		require.Equal(t, "real-swap-cid", fallback.ClientOrderID)

		reqs := state.find(http.MethodDelete, "/fapi/v1/order")
		require.Len(t, reqs, 2)
		require.Equal(t, "283194212", reqs[0].Query.Get("orderId"))
		require.Empty(t, reqs[0].Query.Get("origClientOrderId"))
		require.Empty(t, reqs[1].Query.Get("orderId"))
		require.Equal(t, "real-swap-cid", reqs[1].Query.Get("origClientOrderId"))
	})

	t.Run("portfolio-margin", func(t *testing.T) {
		pmMarginNoClient := withFields(t, "papi_margin_order_cancel.json", map[string]any{
			"origClientOrderId": "",
			"clientOrderId":     "cancelReq1",
		})
		pmUMNoClient := withFields(t, "papi_um_order_cancel.json", map[string]any{
			"positionSide":  "BOTH",
			"clientOrderId": "",
		})
		state, server := newPMServer(t, map[string]string{
			"DELETE /papi/v1/margin/order": pmMarginNoClient,
			"DELETE /papi/v1/um/order":     pmUMNoClient,
		})
		pm := testPM(server, exchange.MarketTypeSpot, exchange.MarketTypeSwap)
		spotKey := exchange.NewSymbolKey(exchange.MarketTypeSpot, "LTCBTC")
		swapKey := exchange.NewSymbolKey(exchange.MarketTypeSwap, "BTCUSDT")

		spotCanceled, err := pm.CancelOrder(ctx, exchange.CancelOrderRequest{
			Symbol:          spotKey,
			ClientOrderID:   "external-spot-LTCBTC-28",
			ExchangeOrderID: "28",
		})
		require.NoError(t, err)
		require.Equal(t, "28", spotCanceled.ExchangeOrderID)
		require.Empty(t, spotCanceled.ClientOrderID)

		swapCanceled, err := pm.CancelOrder(ctx, exchange.CancelOrderRequest{
			Symbol:          swapKey,
			ClientOrderID:   "external-swap-BTCUSDT-4611875134427365000",
			ExchangeOrderID: "4611875134427365000",
		})
		require.NoError(t, err)
		require.Equal(t, "4611875134427365000", swapCanceled.ExchangeOrderID)
		require.Empty(t, swapCanceled.ClientOrderID)

		marginReqs := state.find(http.MethodDelete, "/papi/v1/margin/order")
		require.Len(t, marginReqs, 1)
		require.Equal(t, "28", marginReqs[0].Query.Get("orderId"))
		require.Empty(t, marginReqs[0].Query.Get("origClientOrderId"))

		umReqs := state.find(http.MethodDelete, "/papi/v1/um/order")
		require.Len(t, umReqs, 1)
		require.Equal(t, "4611875134427365000", umReqs[0].Query.Get("orderId"))
		require.Empty(t, umReqs[0].Query.Get("origClientOrderId"))
	})
}
