package okx

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
)

// privateHandshakeTimeout 是私有流拨号、登录与订阅确认阶段的统一期限。
var privateHandshakeTimeout = 15 * time.Second

// 私有流空闲多久发一次 ping，以及 ping 后等待 pong 的期限；测试里会改短。
var (
	privateIdleTimeout = 25 * time.Second
	privatePongTimeout = 5 * time.Second
)

func (a *Adapter) Subscribe(ctx context.Context, handler execution.AccountEventHandler) error {
	if handler == nil {
		return exchange.Rejected("private event handler is required", nil)
	}
	// 拨号（含 HTTP Upgrade）、登录与订阅确认共用一个继承调用方取消的期限
	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, privateHandshakeTimeout)
	defer cancelHandshake()
	connection, err := dialPrivateStream(handshakeCtx, privateStreamEndpoint(a.config.Environment))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: err}
	}
	defer connection.Close()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = connection.Close()
		case <-done:
		}
	}()

	pending, err := a.privateHandshake(connection)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	_ = connection.SetReadDeadline(time.Time{})
	_ = connection.SetWriteDeadline(time.Time{})
	handler.OnSubscribed()
	for _, payload := range pending {
		if err := a.dispatchPrivate(ctx, payload, handler); err != nil {
			return err
		}
	}
	return a.receivePrivateLoop(ctx, connection, handler)
}

// dialPrivateStream 建立私有流连接；ctx 同时约束 TCP/TLS 建连与 HTTP Upgrade 响应。
func dialPrivateStream(ctx context.Context, endpoint string) (*websocket.Conn, error) {
	connection, _, err := websocket.DefaultDialer.DialContext(
		ctx, endpoint, http.Header{"Origin": []string{"https://moox.local"}},
	)
	return connection, err
}

// privateHandshake 完成登录与订阅确认，整个过程受 privateHandshakeTimeout 约束，返回确认前缓冲的数据帧。
func (a *Adapter) privateHandshake(connection *websocket.Conn) ([][]byte, error) {
	// 登录与订阅确认阶段设置统一期限：服务端保持连接但不应答时返回错误，由上层重连
	handshakeDeadline := time.Now().Add(privateHandshakeTimeout)
	_ = connection.SetReadDeadline(handshakeDeadline)
	_ = connection.SetWriteDeadline(handshakeDeadline)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	login := map[string]any{"op": "login", "args": []map[string]string{{
		"apiKey": a.credential.APIKey, "passphrase": a.credential.Passphrase,
		"timestamp": timestamp,
		"sign":      signature(a.credential.APISecret, timestamp, "GET", "/users/self/verify", ""),
	}}}
	if err := connection.WriteJSON(login); err != nil {
		return nil, &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: err}
	}
	if err := expectOKXAck(connection, "login"); err != nil {
		return nil, err
	}
	channels := a.privateChannels()
	subscribe := map[string]any{"op": "subscribe", "args": channels}
	if err := connection.WriteJSON(subscribe); err != nil {
		return nil, &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: err}
	}
	return expectOKXSubscribeAcks(connection, channels)
}

// receivePrivateLoop 持续读取私有流并维护 OKX 文本 ping/pong 心跳。
// gorilla/websocket 在一次 ReadMessage 超时后会把连接标记为不可再读，因此不能靠读超时触发 ping；
// 这里由保活协程在空闲 privateIdleTimeout 后发送文本 "ping"，读循环的读期限设为
// privateIdleTimeout + privatePongTimeout，任何入站帧（含 "pong"）都会刷新读期限并重置空闲计时。
func (a *Adapter) receivePrivateLoop(
	ctx context.Context,
	connection *websocket.Conn,
	handler execution.AccountEventHandler,
) error {
	stopKeepalive := make(chan struct{})
	keepaliveDone := make(chan struct{})
	activity := make(chan struct{}, 1)
	go func() {
		defer close(keepaliveDone)
		idle := time.NewTimer(privateIdleTimeout)
		defer idle.Stop()
		for {
			select {
			case <-stopKeepalive:
				return
			case <-ctx.Done():
				return
			case <-activity:
				if !idle.Stop() {
					select {
					case <-idle.C:
					default:
					}
				}
				idle.Reset(privateIdleTimeout)
			case <-idle.C:
				_ = connection.SetWriteDeadline(time.Now().Add(privatePongTimeout))
				if err := connection.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
					_ = connection.Close()
					return
				}
				select {
				case <-stopKeepalive:
					return
				case <-ctx.Done():
					return
				case <-activity:
					idle.Reset(privateIdleTimeout)
				}
			}
		}
	}()
	defer func() {
		close(stopKeepalive)
		_ = connection.Close()
		<-keepaliveDone
	}()

	for {
		_ = connection.SetReadDeadline(time.Now().Add(privateIdleTimeout + privatePongTimeout))
		_, payload, err := connection.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: err}
		}
		select {
		case activity <- struct{}{}:
		default:
		}
		if string(payload) == "pong" {
			continue
		}
		if err := a.dispatchPrivate(ctx, payload, handler); err != nil {
			return err
		}
	}
}

// subscribeAckKey 用 (channel, instType) 唯一标识一条私有流订阅确认：
// 单连接同时订阅 orders(SPOT) 与 orders(SWAP) 时必须带上 instType，否则第二个确认会被误判成重复确认。
type subscribeAckKey struct {
	channel  string
	instType string
}

func expectOKXSubscribeAcks(
	connection *websocket.Conn,
	channels []map[string]string,
) ([][]byte, error) {
	pending := make(map[subscribeAckKey]struct{}, len(channels))
	buffered := make([][]byte, 0)
	for _, channel := range channels {
		pending[subscribeAckKey{
			channel:  channel["channel"],
			instType: channel["instType"],
		}] = struct{}{}
	}
	for len(pending) > 0 {
		_, raw, err := connection.ReadMessage()
		if err != nil {
			return nil, &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: err}
		}
		var payload privateMessage
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, exchange.Rejected("decode private subscription frame", err)
		}
		switch {
		case payload.Event == "" && payload.Arg.Channel != "":
			buffered = append(buffered, append([]byte(nil), raw...))
			continue
		case payload.Event == "" || privateEventFailed(payload.Event):
			return nil, privateEventError(payload)
		case payload.Event != "subscribe":
			// channel-conn-count 这类通知可能夹在各频道确认之间，不影响订阅结果，跳过继续等。
			continue
		}
		if payload.Code != "" && payload.Code != "0" {
			return nil, privateEventError(payload)
		}
		key := subscribeAckKey{
			channel:  payload.Arg.Channel,
			instType: payload.Arg.InstType,
		}
		if _, found := pending[key]; !found {
			return nil, exchange.Rejected(
				"unexpected or duplicate private channel acknowledgement",
				nil,
			)
		}
		delete(pending, key)
	}
	return buffered, nil
}

// eventOnlyPush 让 account、positions 频道只在有变化时推送。不设时 OKX 还会定时推送（positions 约每 5 秒），
// 每次推送都会关闭准入并触发同步。OKX 要求它是 JSON 字符串。
const eventOnlyPush = `{"updateInterval": "0"}`

func (a *Adapter) privateChannels() []map[string]string {
	channels := make([]map[string]string, 0, len(a.config.Markets)+2)
	for _, market := range a.config.Markets {
		if instType := instTypeFor(market); instType != "" {
			channels = append(channels, map[string]string{
				"channel": "orders", "instType": instType,
			})
		}
	}
	channels = append(channels, map[string]string{
		"channel": "account", "extraParams": eventOnlyPush,
	})
	if a.hasMarket(exchange.MarketTypeSwap) {
		channels = append(channels, map[string]string{
			"channel": "positions", "instType": "SWAP", "extraParams": eventOnlyPush,
		})
	}
	return channels
}

func expectOKXAck(connection *websocket.Conn, expected string) error {
	var payload struct {
		Event string `json:"event"`
		Code  string `json:"code"`
		Msg   string `json:"msg"`
	}
	if err := connection.ReadJSON(&payload); err != nil {
		return &exchange.Error{Kind: exchange.ErrorTransportUnknown, Err: err}
	}
	if payload.Event != expected || (payload.Code != "" && payload.Code != "0") {
		return classifyOKXCode(payload.Code, payload.Msg)
	}
	return nil
}

type privateMessage struct {
	Arg struct {
		Channel  string `json:"channel"`
		InstType string `json:"instType"`
	} `json:"arg"`
	Event string `json:"event"`
	// Channel 是 channel-conn-count、channel-conn-count-error 事件顶层的频道名（不在 arg 里）。
	Channel string          `json:"channel"`
	Code    string          `json:"code"`
	Msg     string          `json:"msg"`
	Data    json.RawMessage `json:"data"`
}

// privateEventFailed 报告私有流事件是否表示失败：error 是请求出错，channel-conn-count-error
// 是频道连接数超限、交易所终止了订阅。其余事件（subscribe、login、channel-conn-count 等通知）不算失败。
func privateEventFailed(event string) bool {
	return event == "error" || event == "channel-conn-count-error"
}

// privateEventError 把私有流的失败事件转成错误，带上事件名、频道和交易所给的 code/msg，方便排查。
func privateEventError(message privateMessage) error {
	detail := fmt.Sprintf("OKX 私有流事件 %q", message.Event)
	channel := message.Channel
	if channel == "" {
		channel = message.Arg.Channel
	}
	if channel != "" {
		detail += "，频道 " + channel
	}
	if message.Msg != "" {
		detail += "：" + message.Msg
	}
	return classifyOKXCode(message.Code, detail)
}

// privateOrderMarket 根据订单推送的 row.instType / arg.instType 解析所属市场。
// skip 为真表示非本账户开通的市场（例如 MARGIN/FUTURES 或未开通的 SPOT/SWAP），应跳过。
func (a *Adapter) privateOrderMarket(argInstType, rowInstType string) (market exchange.MarketType, skip bool, err error) {
	raw := strings.TrimSpace(rowInstType)
	if raw == "" {
		raw = strings.TrimSpace(argInstType)
	}
	if raw != "" {
		parsed, known := marketFromInstType(raw)
		if !known || !a.hasMarket(parsed) {
			return exchange.MarketTypeUnspecified, true, nil
		}
		return parsed, false, nil
	}
	if single := a.config.Market(); single != exchange.MarketTypeUnspecified {
		return single, false, nil
	}
	return exchange.MarketTypeUnspecified, false, exchange.Rejected("missing instType in private order event", nil)
}

func (a *Adapter) dispatchPrivate(
	ctx context.Context,
	payload []byte,
	handler execution.AccountEventHandler,
) error {
	var message privateMessage
	if err := json.Unmarshal(payload, &message); err != nil {
		return exchange.Rejected("decode private event", err)
	}
	// 失败事件结束会话、由上层重连；登录、订阅确认和 channel-conn-count 等通知不带频道数据，忽略。
	if privateEventFailed(message.Event) {
		return privateEventError(message)
	}
	if message.Event != "" {
		return nil
	}
	switch message.Arg.Channel {
	case "orders":
		var rows []struct {
			orderPayload
			TradeID    string `json:"tradeId"`
			FillSz     string `json:"fillSz"`
			FillPx     string `json:"fillPx"`
			FillFee    string `json:"fillFee"`
			FillFeeCcy string `json:"fillFeeCcy"`
			FillPnl    string `json:"fillPnl"`
			ExecType   string `json:"execType"`
			FillTime   string `json:"fillTime"`
		}
		if err := json.Unmarshal(message.Data, &rows); err != nil {
			return exchange.Rejected("decode private orders", err)
		}
		for _, row := range rows {
			market, skip, err := a.privateOrderMarket(message.Arg.InstType, row.InstType)
			if err != nil {
				return err
			}
			if skip {
				continue
			}
			// 标的表外的合约：订单和随附的成交一起跳过。
			if a.unlisted(market, row.InstID) {
				continue
			}
			order, err := a.order(market, row.orderPayload)
			if err != nil {
				return err
			}
			if err := handler.OnOrder(ctx, order); err != nil {
				return err
			}
			if row.TradeID == "" || row.FillSz == "" || row.FillSz == "0" {
				continue
			}
			fill, err := a.fill(market, fillPayload{
				InstID: row.InstID, TradeID: row.TradeID,
				OrdID: row.OrdID, ClOrdID: row.ClOrdID,
				Side: row.Side, PosSide: row.PosSide,
				FillSz: row.FillSz, FillPx: row.FillPx,
				Fee: row.FillFee, FeeCcy: row.FillFeeCcy,
				FillPnl: row.FillPnl, ExecType: row.ExecType, FillTime: row.FillTime,
			})
			if err != nil {
				return err
			}
			if err := handler.OnFill(ctx, fill); err != nil {
				return err
			}
		}
	case "positions":
		if !a.hasMarket(exchange.MarketTypeSwap) {
			return nil
		}
		if message.Arg.InstType != "" && !strings.EqualFold(message.Arg.InstType, "SWAP") {
			return nil
		}
		var rows []positionPayload
		if err := json.Unmarshal(message.Data, &rows); err != nil {
			return exchange.Rejected("decode private positions", err)
		}
		for _, row := range rows {
			if row.InstType != "" && !strings.EqualFold(row.InstType, "SWAP") {
				continue
			}
			if row.PosSide != "" && row.PosSide != "net" {
				return exchange.Rejected("hedge position mode is unsupported", nil)
			}
			contracts, err := exchange.DecimalOrZero(row.Pos)
			if err != nil {
				return err
			}
			if row.MgnMode != "cross" {
				// 逐仓持仓只标记、不解析其余字段（也不换算张数）：没有仓位的逐仓行不算。
				if contracts.IsZero() {
					continue
				}
				isolated := exchange.Position{
					Market: exchange.MarketTypeSwap, TradingAccountID: a.config.TradingAccountID,
					ExchangeSymbol: row.InstID, PositionSide: exchange.PositionSideNet,
					SignedQuantity: contracts, MarginMode: exchange.MarginModeIsolated,
					ExchangeUpdatedAt: millisString(row.UTime),
				}
				if err := handler.OnPosition(ctx, isolated); err != nil {
					return err
				}
				continue
			}
			if a.unlisted(exchange.MarketTypeSwap, row.InstID) {
				continue
			}
			quantity, err := a.toBaseQuantity(exchange.NewSymbolKey(exchange.MarketTypeSwap, row.InstID), contracts)
			if err != nil {
				return err
			}
			position := exchange.Position{
				Market:           exchange.MarketTypeSwap,
				TradingAccountID: a.config.TradingAccountID,
				ExchangeSymbol:   row.InstID, PositionSide: exchange.PositionSideNet,
				SignedQuantity: quantity, MarginMode: exchange.MarginModeCross,
				ExchangeUpdatedAt: millisString(row.UTime),
			}
			position.EntryPrice, err = exchange.DecimalOrZero(row.AvgPx)
			if err == nil {
				position.MarkPrice, err = exchange.DecimalOrZero(row.MarkPx)
			}
			if err == nil {
				position.Leverage, err = exchange.DecimalOrZero(row.Lever)
			}
			if err == nil {
				usedMargin := row.IMR
				if usedMargin == "" {
					usedMargin = row.Margin
				}
				position.UsedMargin, err = exchange.DecimalOrZero(usedMargin)
			}
			if err == nil {
				position.LiquidationPrice, err = exchange.DecimalOrZero(row.LiqPx)
			}
			if err == nil {
				position.UnrealizedPnL, err = exchange.DecimalOrZero(row.Upl)
			}
			if err == nil {
				position.RealizedPnL, err = exchange.DecimalOrZero(row.Realized)
			}
			if err != nil {
				return err
			}
			if err := handler.OnPosition(ctx, position); err != nil {
				return err
			}
		}
	case "account":
		var rows []balanceEnvelope
		if err := json.Unmarshal(message.Data, &rows); err != nil || len(rows) == 0 {
			return exchange.Rejected("decode private account", err)
		}
		snapshot, err := a.balanceSnapshot(rows[0])
		if err != nil {
			return err
		}
		snapshot.RequiresSync = !snapshot.Present.AvailableFunds
		if err := handler.OnAccountSnapshot(ctx, snapshot); err != nil {
			return err
		}
	}
	return nil
}
