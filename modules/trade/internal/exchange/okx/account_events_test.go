package okx

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/httpclient"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

var testWSUpgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true },
}

func newTestWSServer(t *testing.T, fn func(*websocket.Conn)) (*httptest.Server, *websocket.Conn) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testWSUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		fn(conn)
	}))
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(endpoint, http.Header{"Origin": []string{"http://localhost"}})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		server.Close()
	})
	return server, conn
}

func TestOrdersChannelFeeCompletenessAndRESTParity(t *testing.T) {
	for _, tc := range []struct {
		name, fee, currency, want string
		invalid                   bool
	}{
		{"charge", "-0.01", "USDT", "0.01", false},
		{"rebate", "0.01", "BTC", "-0.01", false},
		{"zero", "0", "USDT", "0", false},
		{"missing amount", "", "USDT", "", true},
		{"missing currency", "-0.01", "", "", true},
		{"invalid amount", "bad", "USDT", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := fmt.Sprintf(`{"instId":"BTC-USDT","ordId":"42","clOrdId":"cid",
			"side":"buy","ordType":"market","sz":"2","accFillSz":"1","avgPx":"100",
			"state":"partially_filled","tradeId":"7","fillSz":"1","fillPx":"100",
			"fillFee":%q,"fillFeeCcy":%q,"fee":"-9","feeCcy":"WRONG",
			"fillTime":"1700000000000","execType":"M"}`, tc.fee, tc.currency)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/api/v5/trade/fills-history", r.URL.Path)
				ok(w, fmt.Sprintf(`[{"billId":"8","instId":"BTC-USDT","ordId":"42","clOrdId":"cid",
				"side":"buy","tradeId":"7","fillSz":"1","fillPx":"100","fee":%q,"feeCcy":%q,
				"ts":"1700000000001","fillTime":"1700000000000","execType":"M"}]`, tc.fee, tc.currency))
			}))
			defer server.Close()
			adapter := newWithClient(exchange.AccountConfig{TradingAccountID: "account-1", Markets: []exchange.MarketType{exchange.MarketTypeSpot}, SettlementAsset: "USDT"}, exchange.Credential{}, httpclient.New(server.URL))
			h := &handler{}
			err := adapter.dispatchPrivate(context.Background(), []byte(`{"arg":{"channel":"orders","instType":"SPOT"},"data":[`+row+`]}`), h)
			fills, _, restErr := adapter.ListRecentFills(context.Background(), exchange.NewSymbolKey(exchange.MarketTypeSpot, "BTC-USDT"), "")
			if tc.invalid {
				require.Error(t, err)
				require.Empty(t, h.fills)
				require.Error(t, restErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, restErr)
			require.Len(t, h.fills, 1)
			require.Equal(t, tc.want, h.fills[0].Fee.String())
			require.Equal(t, h.fills, fills)
			for _, first := range []fillreduce.FillOrigin{fillreduce.OriginPrivateSocket, fillreduce.OriginRESTSnapshot} {
				t.Run(string(first), func(t *testing.T) {
					s := openOKXReplayStore(t)
					r := fillreduce.Reducer{Store: s}
					second := fillreduce.OriginRESTSnapshot
					if first == second {
						second = fillreduce.OriginPrivateSocket
					}
					for i, origin := range []fillreduce.FillOrigin{first, second, first, second} {
						fill := fills[0]
						if origin == fillreduce.OriginPrivateSocket {
							fill = h.fills[0]
						}
						applied, err := r.ApplyFill(context.Background(), fill, fillreduce.Source{SpaceID: "space-1", TradingAccountID: "account-1", Kind: origin})
						require.NoError(t, err)
						require.Equal(t, i == 0, applied)
					}
					// 只有手续费不同的重放按重复处理，不报冲突，也不重复入账。
					replay := fills[0]
					replay.Fee = replay.Fee.Add(shared.MustDecimal("1"))
					applied, err := r.ApplyFill(context.Background(), replay, fillreduce.Source{SpaceID: "space-1", TradingAccountID: "account-1", Kind: second})
					require.NoError(t, err)
					require.False(t, applied)
					record, err := s.GetOrder(context.Background(), "space-1", "order-1")
					require.NoError(t, err)
					require.Equal(t, "1", record.FilledQuantity)
				})
			}
		})
	}
}

func openOKXReplayStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.Transaction(context.Background(), func(tx *store.Tx) error {
		if err := tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "space-1", TradingAccountID: "account-1", Name: "replay", Exchange: "okx", Markets: []string{"spot"},
			ExecutionMode: "LIVE", Environment: "PRODUCTION", CredentialSecretID: "unused", SettlementAsset: "USDT", Status: "ENABLED",
		}); err != nil {
			return err
		}
		if err := tx.UpsertInstrument(store.InstrumentRecord{
			Exchange: "okx", MarketType: "spot", ExchangeSymbol: "BTC-USDT", InstrumentID: "BTC-USDT", BaseAsset: "BTC", QuoteAsset: "USDT", SettlementAsset: "USDT",
			ContractValue: "1", ContractValueAsset: "BTC", ExchangeQuantityStep: "0.001", MinExchangeQuantity: "0.001", PriceTick: "0.1", Status: "TRADING",
		}); err != nil {
			return err
		}
		return tx.CreateOrder(store.OrderRecord{
			SpaceID: "space-1", OrderID: "order-1", TradingAccountID: "account-1", ClientOrderID: "cid", ExchangeOrderID: "42",
			Exchange: "okx", MarketType: "spot", ExchangeSymbol: "BTC-USDT", OrderType: "MARKET", Side: "BUY", Quantity: "2",
			ReferencePrice: "100", ReferencePriceAt: 1700000000000, OwnerType: "EXTERNAL", OwnerID: "42", State: "OPEN", ReservedAsset: "USDT",
			ReservedQuantity: "200", RemainingReservedQuantity: "200", Version: 1,
		})
	}))
	return s
}

func TestFillRejectsMissingExecutionTimeInsteadOfUsingGeneratedTime(t *testing.T) {
	a := New(exchange.AccountConfig{Markets: []exchange.MarketType{exchange.MarketTypeSpot}}, exchange.Credential{})
	for _, raw := range []string{"", "invalid", "0", "-1"} {
		t.Run(raw, func(t *testing.T) {
			_, err := a.fill(exchange.MarketTypeSpot, fillPayload{InstID: "BTC-USDT", FillSz: "1", FillPx: "100", Fee: "0", FeeCcy: "USDT", Ts: "1700000000000", FillTime: raw})
			require.ErrorContains(t, err, "fill execution time is required")
		})
	}
}

func TestOrdersChannelUsesPerFillFee(t *testing.T) {
	adapter := swapAdapter("http://unused")
	adapter.instruments[exchange.SymbolKey{Market: exchange.MarketTypeSwap, Symbol: "BTC-USDT-SWAP"}] = testInstrument()
	h := &handler{}
	for i := 1; i <= 2; i++ {
		err := adapter.dispatchPrivate(context.Background(), []byte(fmt.Sprintf(`{
			"arg":{"channel":"orders","instType":"SWAP"},"data":[{
			"instId":"BTC-USDT-SWAP","ordId":"42","clOrdId":"cid",
			"side":"sell","posSide":"net","ordType":"market","sz":"5",
			"accFillSz":"%d","avgPx":"100","state":"partially_filled",
			"tradeId":"%d","fillSz":"2","fillPx":"100",
			"fee":"-0.0%d","feeCcy":"USDT","fillFee":"-0.01","fillFeeCcy":"USDT",
			"fillPnl":"0","execType":"M","fillTime":"170000000000%d"
		}]}`, i*2, i, i, i)), h)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(h.fills) != 2 {
		t.Fatalf("fills = %+v", h.fills)
	}
	for _, fill := range h.fills {
		if fill.Fee.String() != "0.01" || fill.FeeAsset != "USDT" {
			t.Fatalf("per-fill fee = %s %s, want 0.01 USDT", fill.Fee, fill.FeeAsset)
		}
	}
}

func TestOrdersChannelMultipleFillsPersistIndependentFees(t *testing.T) {
	adapter := New(exchange.AccountConfig{TradingAccountID: "account-1", Markets: []exchange.MarketType{exchange.MarketTypeSpot}, SettlementAsset: "USDT"}, exchange.Credential{})
	h := &handler{}
	for i := 1; i <= 2; i++ {
		require.NoError(t, adapter.dispatchPrivate(context.Background(), []byte(fmt.Sprintf(`{
		"arg":{"channel":"orders","instType":"SPOT"},"data":[{"instId":"BTC-USDT","ordId":"42","clOrdId":"cid",
		"side":"buy","ordType":"market","sz":"2","accFillSz":"%d","avgPx":"100","state":"partially_filled",
		"tradeId":"%d","fillSz":"1","fillPx":"100","fee":"-0.0%d","feeCcy":"USDT",
		"fillFee":"-0.01","fillFeeCcy":"USDT","fillTime":"170000000000%d"}]}`, i, i, i, i)), h))
	}
	s := openOKXReplayStore(t)
	r := fillreduce.Reducer{Store: s}
	for _, fill := range h.fills {
		applied, err := r.ApplyFill(context.Background(), fill, fillreduce.Source{SpaceID: "space-1", TradingAccountID: "account-1", Kind: fillreduce.OriginPrivateSocket})
		require.NoError(t, err)
		require.True(t, applied)
	}
	rows, _, err := s.ListFills(context.Background(), "space-1", store.FillQuery{TradingAccountID: "account-1", Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	total := shared.Zero()
	for _, row := range rows {
		total = total.Add(shared.MustDecimal(row.Fee))
	}
	require.Equal(t, "0.02", total.String())
	record, err := s.GetOrder(context.Background(), "space-1", "order-1")
	require.NoError(t, err)
	require.Equal(t, "2", record.FilledQuantity)
	require.Equal(t, "FILLED", record.State)
}

type handler struct {
	orders    []exchange.Order
	fills     []exchange.Fill
	positions []exchange.Position
}

func (*handler) OnSubscribed() {}

func (h *handler) OnOrder(_ context.Context, value exchange.Order) error {
	h.orders = append(h.orders, value)
	return nil
}
func (h *handler) OnFill(_ context.Context, value exchange.Fill) error {
	h.fills = append(h.fills, value)
	return nil
}
func (h *handler) OnPosition(_ context.Context, value exchange.Position) error {
	h.positions = append(h.positions, value)
	return nil
}
func (*handler) OnAccountSnapshot(context.Context, exchange.AccountSnapshot) error {
	return nil
}

func TestDispatchPrivateConvertsSwapFill(t *testing.T) {
	adapter := swapAdapter("http://unused")
	adapter.instruments[exchange.SymbolKey{Market: exchange.MarketTypeSwap, Symbol: "BTC-USDT-SWAP"}] = testInstrument()
	handler := &handler{}
	err := adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"orders","instType":"SWAP"},
		"data":[{
			"instId":"BTC-USDT-SWAP","ordId":"42","clOrdId":"cid",
			"side":"sell","posSide":"net","ordType":"market","sz":"5",
			"accFillSz":"2","avgPx":"100","state":"partially_filled",
			"reduceOnly":"true","tradeId":"7","fillSz":"2","fillPx":"100",
			"fillFee":"-0.01","fillFeeCcy":"USDT","fillPnl":"3","execType":"M",
			"fillTime":"1700000000000"
		}]
	}`), handler)
	if err != nil {
		t.Fatal(err)
	}
	if len(handler.orders) != 1 || handler.orders[0].Quantity.String() != "0.05" ||
		!handler.orders[0].ReduceOnly {
		t.Fatalf("orders = %+v", handler.orders)
	}
	if len(handler.fills) != 1 || handler.fills[0].Quantity.String() != "0.02" ||
		handler.fills[0].RealizedPnL.String() != "3" ||
		handler.fills[0].LiquidityRole != "MAKER" {
		t.Fatalf("fills = %+v", handler.fills)
	}
}

// 私有流推来标的表外永续（USDC 本位）的订单、成交和持仓：跳过，不报“未加载”，私有流不断开。
func TestDispatchPrivateSkipsInstrumentsOutsideLoadedTable(t *testing.T) {
	adapter := swapAdapter("http://unused")
	adapter.instruments[exchange.SymbolKey{Market: exchange.MarketTypeSwap, Symbol: "BTC-USDT-SWAP"}] = testInstrument()
	handler := &handler{}
	require.NoError(t, adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"orders","instType":"SWAP"},
		"data":[{
			"instId":"BTC-USDC-SWAP","ordId":"42","clOrdId":"manual",
			"side":"buy","posSide":"net","ordType":"ioc","sz":"5",
			"accFillSz":"2","avgPx":"100","state":"canceled",
			"tradeId":"7","fillSz":"2","fillPx":"100",
			"fillFee":"-0.01","fillFeeCcy":"USDC","execType":"T","fillTime":"1700000000000"
		}]
	}`), handler))
	require.NoError(t, adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"positions","instType":"SWAP"},
		"data":[{"instId":"BTC-USDC-SWAP","posSide":"net","pos":"2","avgPx":"100","mgnMode":"cross","uTime":"1700000000000"}]
	}`), handler))
	require.Empty(t, handler.orders)
	require.Empty(t, handler.fills)
	require.Empty(t, handler.positions)
}

func TestDispatchPrivateDualMarketRoutesOrdersByInstType(t *testing.T) {
	adapter := New(exchange.AccountConfig{
		TradingAccountID: "account-1",
		Exchange:         exchange.ExchangeOKX,
		Markets:          []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
		SettlementAsset:  "USDT",
		MarginMode:       exchange.MarginModeCross,
	}, exchange.Credential{})
	adapter.instruments[exchange.SymbolKey{Market: exchange.MarketTypeSwap, Symbol: "BTC-USDT-SWAP"}] = testInstrument()
	h := &handler{}

	// 现货订单：不换算合约张数，Market = spot。
	require.NoError(t, adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"orders","instType":"SPOT"},
		"data":[{
			"instType":"SPOT","instId":"BTC-USDT","ordId":"101","clOrdId":"spot-1",
			"side":"buy","ordType":"limit","px":"50000","sz":"0.5","accFillSz":"0.2",
			"avgPx":"50000","state":"partially_filled","tradeId":"t1","fillSz":"0.2",
			"fillPx":"50000","fillFee":"-0.0002","fillFeeCcy":"BTC","execType":"M","fillTime":"1700000000000"
		}]
	}`), h))
	// 永续订单：换算合约张数（ctVal=0.01），Market = swap。
	require.NoError(t, adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"orders","instType":"SWAP"},
		"data":[{
			"instType":"SWAP","instId":"BTC-USDT-SWAP","ordId":"102","clOrdId":"swap-1",
			"side":"sell","posSide":"net","ordType":"market","sz":"5","accFillSz":"2",
			"avgPx":"50000","state":"partially_filled","tradeId":"t2","fillSz":"2",
			"fillPx":"50000","fillFee":"-0.01","fillFeeCcy":"USDT","execType":"T","fillTime":"1700000000001"
		}]
	}`), h))
	// 其他不托管的 instType（如 MARGIN）安静忽略，不报错不断流。
	require.NoError(t, adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"orders","instType":"MARGIN"},
		"data":[{"instType":"MARGIN","instId":"BTC-USDT","ordId":"103","clOrdId":"m-1","side":"buy","ordType":"limit","sz":"1","state":"live"}]
	}`), h))

	require.Len(t, h.orders, 2)
	require.Equal(t, exchange.MarketTypeSpot, h.orders[0].Market)
	require.Equal(t, "0.5", h.orders[0].Quantity.String())
	require.Equal(t, exchange.MarketTypeSwap, h.orders[1].Market)
	require.Equal(t, "0.05", h.orders[1].Quantity.String())
	require.Len(t, h.fills, 2)
	require.Equal(t, exchange.MarketTypeSpot, h.fills[0].Market)
	require.Equal(t, "0.2", h.fills[0].Quantity.String())
	require.Equal(t, exchange.MarketTypeSwap, h.fills[1].Market)
	require.Equal(t, "0.02", h.fills[1].Quantity.String())

	// 多市场适配器上缺少 instType 必须报错，不能猜市场。
	err := adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"orders"},
		"data":[{"instId":"BTC-USDT","ordId":"104","clOrdId":"bad","side":"buy","ordType":"limit","sz":"1","state":"live"}]
	}`), h)
	require.ErrorContains(t, err, "missing instType")
}

func TestPrivateChannelsExcludeSpotPositionsAndSupportDualMarket(t *testing.T) {
	spot := New(exchange.AccountConfig{Markets: []exchange.MarketType{exchange.MarketTypeSpot}}, exchange.Credential{})
	channels := spot.privateChannels()
	require.Len(t, channels, 2)
	require.Equal(t, "orders", channels[0]["channel"])
	require.Equal(t, "SPOT", channels[0]["instType"])
	require.Equal(t, "account", channels[1]["channel"])

	swap := New(exchange.AccountConfig{Markets: []exchange.MarketType{exchange.MarketTypeSwap}}, exchange.Credential{})
	channels = swap.privateChannels()
	require.Len(t, channels, 3)
	require.Equal(t, "orders", channels[0]["channel"])
	require.Equal(t, "SWAP", channels[0]["instType"])
	require.Equal(t, "account", channels[1]["channel"])
	require.Equal(t, "positions", channels[2]["channel"])
	require.Equal(t, "SWAP", channels[2]["instType"])

	both := New(exchange.AccountConfig{Markets: []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap}}, exchange.Credential{})
	channels = both.privateChannels()
	require.Len(t, channels, 4)
	require.Equal(t, "orders", channels[0]["channel"])
	require.Equal(t, "SPOT", channels[0]["instType"])
	require.Equal(t, "orders", channels[1]["channel"])
	require.Equal(t, "SWAP", channels[1]["instType"])
	require.Equal(t, "account", channels[2]["channel"])
	require.Equal(t, "positions", channels[3]["channel"])
	require.Equal(t, "SWAP", channels[3]["instType"])
}

func TestExpectSubscribeAcknowledgementsWaitsForEveryChannel(t *testing.T) {
	channels := []map[string]string{
		{"channel": "orders", "instType": "SWAP"},
		{"channel": "account"},
		{"channel": "positions", "instType": "SWAP"},
	}
	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		for _, arg := range []map[string]string{
			{"channel": "account"},
			{"channel": "positions", "instType": "SWAP"},
			{"channel": "orders", "instType": "SWAP"},
		} {
			_ = conn.WriteJSON(map[string]any{"event": "subscribe", "arg": arg})
		}
		_, _, _ = conn.ReadMessage()
	})
	_, err := expectOKXSubscribeAcks(connection, channels)
	require.NoError(t, err)
}

// 阶段 T1 关键护栏：单条 WS 同时订 orders(SPOT) 与 orders(SWAP) 时按 (channel, instType) 匹配确认，
// 第二个 orders 确认不能被误判为重复；但真正的重复 (orders, SPOT) 仍必须拒绝。
func TestExpectSubscribeAcknowledgementsDistinguishesDualMarketOrdersByInstType(t *testing.T) {
	both := New(exchange.AccountConfig{
		Markets: []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
	}, exchange.Credential{})
	channels := both.privateChannels()

	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		for _, arg := range []map[string]string{
			{"channel": "orders", "instType": "SWAP"},
			{"channel": "account"},
			{"channel": "orders", "instType": "SPOT"},
			{"channel": "positions", "instType": "SWAP"},
		} {
			_ = conn.WriteJSON(map[string]any{"event": "subscribe", "arg": arg})
		}
		_, _, _ = conn.ReadMessage()
	})
	buffered, err := expectOKXSubscribeAcks(connection, channels)
	require.NoError(t, err)
	require.Empty(t, buffered)

	// 重复推送两个 orders(SPOT) 确认仍必须失败。
	_, dupConn := newTestWSServer(t, func(conn *websocket.Conn) {
		for range 2 {
			_ = conn.WriteJSON(map[string]any{
				"event": "subscribe",
				"arg":   map[string]string{"channel": "orders", "instType": "SPOT"},
			})
		}
		_, _, _ = conn.ReadMessage()
	})
	_, err = expectOKXSubscribeAcks(dupConn, channels)
	require.ErrorContains(t, err, "unexpected or duplicate")
}

func TestExpectSubscribeAcknowledgementsRejectsDuplicate(t *testing.T) {
	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		for range 2 {
			_ = conn.WriteJSON(map[string]any{
				"event": "subscribe",
				"arg":   map[string]string{"channel": "orders", "instType": "SPOT"},
			})
		}
		_, _, _ = conn.ReadMessage()
	})
	_, err := expectOKXSubscribeAcks(connection, []map[string]string{
		{"channel": "orders", "instType": "SPOT"},
		{"channel": "account"},
	})
	require.Error(t, err, "duplicate acknowledgement was accepted")
}

func TestExpectSubscribeAcknowledgementsBuffersInterleavedData(t *testing.T) {
	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		_ = conn.WriteJSON(map[string]any{
			"event": "subscribe",
			"arg":   map[string]string{"channel": "orders", "instType": "SPOT"},
		})
		_ = conn.WriteJSON(map[string]any{
			"arg":  map[string]string{"channel": "account"},
			"data": []map[string]any{{"uTime": "1", "details": []any{}}},
		})
		_ = conn.WriteJSON(map[string]any{
			"event": "subscribe",
			"arg":   map[string]string{"channel": "account"},
		})
		_, _, _ = conn.ReadMessage()
	})
	buffered, err := expectOKXSubscribeAcks(connection, []map[string]string{
		{"channel": "orders", "instType": "SPOT"},
		{"channel": "account"},
	})
	require.NoError(t, err)
	require.Len(t, buffered, 1)
	require.Contains(t, string(buffered[0]), `"channel":"account"`)
}

// subscribeAcksFrom 让测试服务端按顺序推送 frames，返回 expectOKXSubscribeAcks 对 orders(SPOT)、account 两个频道的结果。
func subscribeAcksFrom(t *testing.T, frames ...string) ([][]byte, error) {
	t.Helper()
	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		for _, frame := range frames {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
		}
		_, _, _ = conn.ReadMessage()
	})
	return expectOKXSubscribeAcks(connection, []map[string]string{
		{"channel": "orders", "instType": "SPOT"},
		{"channel": "account"},
	})
}

// OKX 订阅私有频道后会推 channel-conn-count 通知，夹在各频道确认之间时握手不能失败。
func TestExpectSubscribeAcknowledgementsSkipsChannelConnCount(t *testing.T) {
	buffered, err := subscribeAcksFrom(t,
		`{"event":"subscribe","arg":{"channel":"orders","instType":"SPOT"},"connId":"a4d3ae55"}`,
		`{"event":"channel-conn-count","channel":"orders","connCount":"2","connId":"a4d3ae55"}`,
		`{"event":"subscribe","arg":{"channel":"account"},"connId":"a4d3ae55"}`,
	)
	require.NoError(t, err)
	require.Empty(t, buffered, "通知不是数据帧，不能缓冲")
}

func TestExpectSubscribeAcknowledgementsFailsOnErrorEvents(t *testing.T) {
	_, err := subscribeAcksFrom(t,
		`{"event":"subscribe","arg":{"channel":"orders","instType":"SPOT"}}`,
		`{"event":"error","code":"60012","msg":"Invalid request: {\"op\": \"subscribe\"}","connId":"a4d3ae55"}`,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "code 60012")
	require.Contains(t, err.Error(), `"error"`)
	require.Contains(t, err.Error(), "Invalid request")

	_, err = subscribeAcksFrom(t,
		`{"event":"channel-conn-count-error","channel":"orders","connLimit":"30","connId":"a4d3ae55"}`,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "channel-conn-count-error")
	require.Contains(t, err.Error(), "频道 orders")
}

// 握手完成后 channel-conn-count 照样忽略；channel-conn-count-error 表示交易所终止了订阅，要返回错误让会话重连。
func TestDispatchPrivateEndsSessionOnChannelConnCountError(t *testing.T) {
	adapter := New(exchange.AccountConfig{}, exchange.Credential{})
	require.NoError(t, adapter.dispatchPrivate(context.Background(),
		[]byte(`{"event":"channel-conn-count","channel":"orders","connCount":"2","connId":"a4d3ae55"}`), &handler{}))
	err := adapter.dispatchPrivate(context.Background(),
		[]byte(`{"event":"channel-conn-count-error","channel":"orders","connLimit":"30","connId":"a4d3ae55"}`), &handler{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "channel-conn-count-error")
}

func TestReceivePrivateLoopRequiresPongAfterIdle(t *testing.T) {
	pingReceived := make(chan string, 1)
	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		_, payload, err := conn.ReadMessage()
		if err == nil {
			pingReceived <- string(payload)
		}
		time.Sleep(150 * time.Millisecond)
	})
	previousIdle, previousPong := privateIdleTimeout, privatePongTimeout
	privateIdleTimeout, privatePongTimeout = 20*time.Millisecond, 25*time.Millisecond
	defer func() { privateIdleTimeout, privatePongTimeout = previousIdle, previousPong }()
	err := New(exchange.AccountConfig{}, exchange.Credential{}).
		receivePrivateLoop(context.Background(), connection, &handler{})
	require.True(t, exchange.IsKind(err, exchange.ErrorTransportUnknown), "error = %v", err)
	select {
	case got := <-pingReceived:
		require.Equal(t, "ping", got)
	case <-time.After(time.Second):
		t.Fatal("expected idle ping")
	}
}

// 验证 gorilla/websocket 在连续多轮空闲 ping/pong 心跳后仍能正常继续接收业务帧（不因读超时污染连接）。
func TestReceivePrivateLoopSurvivesIdlePingPongAndDeliversOrders(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		// 连续处理两次空闲 ping 并回复 pong，随后推送一条现货订单帧。
		for range 2 {
			_, payload, err := conn.ReadMessage()
			if err != nil || string(payload) != "ping" {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte("pong"))
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{
			"arg":{"channel":"orders","instType":"SPOT"},
			"data":[{"instType":"SPOT","instId":"BTC-USDT","ordId":"9","clOrdId":"after-pong",
				"side":"buy","ordType":"limit","px":"100","sz":"1","accFillSz":"0","state":"live"}]
		}`))
		_, _, _ = conn.ReadMessage()
	})
	previousIdle, previousPong := privateIdleTimeout, privatePongTimeout
	privateIdleTimeout, privatePongTimeout = 20*time.Millisecond, 100*time.Millisecond
	defer func() { privateIdleTimeout, privatePongTimeout = previousIdle, previousPong }()

	adapter := New(exchange.AccountConfig{
		Markets:         []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
		SettlementAsset: "USDT",
	}, exchange.Credential{})
	rec := &handler{}
	cancelOnOrder := &cancelAfterOrderHandler{handler: rec, cancel: cancel}
	err := adapter.receivePrivateLoop(ctx, connection, cancelOnOrder)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, rec.orders, 1)
	require.Equal(t, "after-pong", rec.orders[0].ClientOrderID)
	require.Equal(t, exchange.MarketTypeSpot, rec.orders[0].Market)
}

type cancelAfterOrderHandler struct {
	*handler
	cancel context.CancelFunc
}

func (h *cancelAfterOrderHandler) OnOrder(ctx context.Context, value exchange.Order) error {
	_ = h.handler.OnOrder(ctx, value)
	h.cancel()
	return nil
}

func TestPrivateHandshakeDualMarketWholeAccountOverGorillaWS(t *testing.T) {
	var subscribedArgs []map[string]string
	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		var login map[string]any
		if err := conn.ReadJSON(&login); err != nil {
			return
		}
		if login["op"] != "login" {
			return
		}
		_ = conn.WriteJSON(map[string]any{"event": "login", "code": "0", "msg": ""})

		var sub struct {
			Op   string              `json:"op"`
			Args []map[string]string `json:"args"`
		}
		if err := conn.ReadJSON(&sub); err != nil {
			return
		}
		subscribedArgs = sub.Args
		for _, arg := range sub.Args {
			reply := map[string]string{"channel": arg["channel"]}
			if arg["instType"] != "" {
				reply["instType"] = arg["instType"]
			}
			_ = conn.WriteJSON(map[string]any{"event": "subscribe", "arg": reply})
		}
		_, _, _ = conn.ReadMessage()
	})

	adapter := New(exchange.AccountConfig{
		Exchange:        exchange.ExchangeOKX,
		Markets:         []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap},
		SettlementAsset: "USDT",
	}, exchange.Credential{APIKey: "k", APISecret: "s", Passphrase: "p"})
	buffered, err := adapter.privateHandshake(connection)
	require.NoError(t, err)
	require.Empty(t, buffered)
	require.Len(t, subscribedArgs, 4)
}

func TestDispatchPrivateIgnoresSubscriptionAcknowledgement(t *testing.T) {
	err := New(exchange.AccountConfig{}, exchange.Credential{}).dispatchPrivate(
		context.Background(),
		[]byte(`{"event":"subscribe","arg":{"channel":"account"}}`),
		&handler{},
	)
	if err != nil {
		t.Fatalf("subscription acknowledgement error = %v", err)
	}
}

func TestDispatchPrivateRejectsMalformedPositionDecimal(t *testing.T) {
	adapter := swapAdapter("http://unused")
	adapter.instruments[exchange.SymbolKey{Market: exchange.MarketTypeSwap, Symbol: "BTC-USDT-SWAP"}] = testInstrument()
	err := adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"positions","instType":"SWAP"},
		"data":[{"instId":"BTC-USDT-SWAP","posSide":"net","mgnMode":"cross","pos":"1",
			"avgPx":"not-a-number"}]
	}`), &handler{})
	if err == nil {
		t.Fatal("malformed position decimal was accepted")
	}
}

func TestDispatchPrivatePositionRequiresCrossAndUsesIMR(t *testing.T) {
	adapter := swapAdapter("http://unused")
	adapter.instruments[exchange.SymbolKey{Market: exchange.MarketTypeSwap, Symbol: "BTC-USDT-SWAP"}] = testInstrument()
	recording := &handler{}
	err := adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"positions","instType":"SWAP"},
		"data":[{"instId":"BTC-USDT-SWAP","posSide":"net","mgnMode":"cross",
			"pos":"2","avgPx":"100","markPx":"101","lever":"5",
			"imr":"4","margin":"","liqPx":"50","upl":"1","realizedPnl":"2",
			"uTime":"1700000000000"}]
	}`), recording)
	if err != nil {
		t.Fatal(err)
	}
	if len(recording.positions) != 1 ||
		recording.positions[0].UsedMargin.String() != "4" {
		t.Fatalf("positions = %+v", recording.positions)
	}

	// 逐仓持仓不报错：标记为逐仓（不换算张数，标的也可以不在本地标的表里），没有仓位的逐仓行忽略。
	isolated := &handler{}
	err = adapter.dispatchPrivate(context.Background(), []byte(`{
		"arg":{"channel":"positions","instType":"SWAP"},
		"data":[{"instId":"ETH-USDT-SWAP","posSide":"net","mgnMode":"isolated","pos":"2"},
			{"instId":"SOL-USDT-SWAP","posSide":"net","mgnMode":"isolated","pos":"0"}]
	}`), isolated)
	if err != nil {
		t.Fatal(err)
	}
	if len(isolated.positions) != 1 || isolated.positions[0].ExchangeSymbol != "ETH-USDT-SWAP" ||
		isolated.positions[0].MarginMode != exchange.MarginModeIsolated {
		t.Fatalf("positions = %+v", isolated.positions)
	}
}

func testInstrument() exchange.Instrument {
	return exchange.Instrument{
		Exchange: exchange.ExchangeOKX, MarketType: exchange.MarketTypeSwap,
		ExchangeSymbol: "BTC-USDT-SWAP", BaseAsset: "BTC", SettlementAsset: "USDT",
		Linear: true, ContractValue: must("0.01"), ContractValueAsset: "BTC",
		ExchangeQuantityStep: must("1"), MinExchangeQuantity: must("1"),
	}
}

func must(value string) shared.Decimal {
	return shared.MustDecimal(value)
}

func TestPrivateHandshakeTimesOutWhenServerNeverAcknowledges(t *testing.T) {
	previous := privateHandshakeTimeout
	privateHandshakeTimeout = 100 * time.Millisecond
	defer func() { privateHandshakeTimeout = previous }()
	release := make(chan struct{})
	defer close(release)
	_, connection := newTestWSServer(t, func(conn *websocket.Conn) {
		_, _, _ = conn.ReadMessage()
		<-release
	})

	adapter := New(exchange.AccountConfig{Markets: []exchange.MarketType{exchange.MarketTypeSpot}}, exchange.Credential{})
	started := time.Now()
	_, err := adapter.privateHandshake(connection)
	require.Error(t, err)
	require.True(t, exchange.IsKind(err, exchange.ErrorTransportUnknown), "error = %v", err)
	require.Less(t, time.Since(started), 2*time.Second)
}

func TestDialPrivateStreamHonorsContextWhenUpgradeNeverAnswered(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			defer connection.Close() // 只接受 TCP，不返回 Upgrade 响应
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = dialPrivateStream(ctx, "ws://"+listener.Addr().String())
	require.Error(t, err)
	require.Less(t, time.Since(started), 2*time.Second)
}
