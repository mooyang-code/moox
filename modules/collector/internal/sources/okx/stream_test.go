package okx

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/stream"
	"github.com/stretchr/testify/require"
)

// testdata/stream 里是 2026-12-05 在本机经代理连 wss://ws.okx.com/ws/v5/business 录下的原始报文。
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "stream", name))
	require.NoError(t, err)
	return raw
}

func testStreamSource(t *testing.T, market string) stream.Source {
	t.Helper()
	source, err := NewStreamSource(market, StreamConfig{})
	require.NoError(t, err)
	return source
}

func TestStreamNamesLimitsAndRequests(t *testing.T) {
	spot, swap := testStreamSource(t, "spot"), testStreamSource(t, "swap")
	for frequency, want := range map[marketdata.Frequency]string{
		marketdata.FrequencyMinute: "candle1m:BTC-USDT", marketdata.Frequency5Min: "candle5m:BTC-USDT",
		marketdata.FrequencyHour: "candle1H:BTC-USDT", marketdata.FrequencyDay: "candle1Dutc:BTC-USDT",
	} {
		name, ok := spot.Stream(" btc-usdt ", frequency)
		require.True(t, ok, frequency)
		require.Equal(t, want, name)
	}
	for _, frequency := range []marketdata.Frequency{marketdata.FrequencyWeek, marketdata.FrequencyMonth} {
		_, ok := swap.Stream("BTC-USDT-SWAP", frequency)
		require.False(t, ok, "推送只到 1d：%s", frequency)
	}
	_, ok := swap.Stream(" ", marketdata.FrequencyMinute)
	require.False(t, ok)

	require.Equal(t, marketdata.SourceKey{ProviderID: "okx", SourceID: "swap_http"}, swap.Key(), "与 REST 同一个 source_id，序列身份一致")
	require.Equal(t, "spot", spot.MarketType())
	require.Equal(t, []string{"wss://ws.okx.com/ws/v5/business"}, swap.Endpoints(), "K 线频道只在 business 地址")
	require.Empty(t, swap.StatusStreams())
	limits := spot.Limits()
	require.Equal(t, stream.Limits{StreamsPerConn: 100, StreamsPerMessage: 1, MessagesPerSecond: 50, MaxConnAge: 24 * time.Hour, ConnectsPerWindow: 1, ConnectWindow: time.Second}, limits)
	require.Equal(t, stream.Keepalive{ClientPing: []byte("ping"), Interval: 20 * time.Second, ReadTimeout: time.Minute}, spot.Keepalive())

	raw, err := spot.Subscribe([]string{"candle1m:BTC-USDT"}, 7)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"7","op":"subscribe","args":[{"channel":"candle1m","instId":"BTC-USDT"}]}`, string(raw))
	raw, err = swap.Unsubscribe([]string{"candle5m:ETH-USDT-SWAP", "candle1m:ETH-USDT-SWAP"}, 8)
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"8","op":"unsubscribe","args":[{"channel":"candle5m","instId":"ETH-USDT-SWAP"},{"channel":"candle1m","instId":"ETH-USDT-SWAP"}]}`, string(raw))
	_, err = spot.Subscribe([]string{"BTC-USDT"}, 9)
	require.Error(t, err)

	_, err = NewStreamSource("futures", StreamConfig{})
	require.Error(t, err)
}

// 回执：订阅、退订成功是控制消息；60018（标的不存在）记为被拒；带请求号的其余错误按请求失败；不带请求号的错误（60012 非法请求）只记日志。
func TestStreamDecodeAcksAndErrors(t *testing.T) {
	source := testStreamSource(t, "spot")
	now := time.Now()
	events, err := source.Decode(fixture(t, "subscribe_ack.json"), now)
	require.NoError(t, err)
	require.Equal(t, []stream.Event{{Kind: stream.EventControl, ID: 1}}, events)
	events, err = source.Decode(fixture(t, "unsubscribe_ack.json"), now)
	require.NoError(t, err)
	require.Equal(t, []stream.Event{{Kind: stream.EventControl, ID: 6}}, events)

	events, err = source.Decode(fixture(t, "subscribe_rejected.json"), now)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, stream.EventControl, events[0].Kind)
	require.Equal(t, 3, events[0].ID)
	require.Contains(t, events[0].Err, "60018")

	events, err = source.Decode([]byte(`{"id":"5","event":"error","code":"60014","msg":"Requests too frequent.","connId":"a"}`), now)
	require.NoError(t, err)
	require.Equal(t, []stream.Event{{Kind: stream.EventError, ID: 5, Err: "60014 Requests too frequent."}}, events)

	events, err = source.Decode(fixture(t, "illegal_request.json"), now)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, stream.EventError, events[0].Kind)
	require.Zero(t, events[0].ID, "不带请求号")
	require.Contains(t, events[0].Err, "60012")

	events, err = source.Decode([]byte(`{"event":"channel-conn-count-error","channel":"candle1m","connLimit":"30","connId":"a"}`), now)
	require.NoError(t, err)
	require.Equal(t, []stream.Event{{Kind: stream.EventError, Err: `{"event":"channel-conn-count-error","channel":"candle1m","connLimit":"30","connId":"a"}`}}, events, "原样记下整条报文")
	for _, ignored := range []string{"pong", `{"event":"notice","code":"64008","msg":"The connection will soon be closed for a service upgrade.","connId":"a"}`,
		`{"event":"channel-conn-count","channel":"candle1m","connCount":"2","connId":"a"}`} {
		events, err = source.Decode([]byte(ignored), now)
		require.NoError(t, err, ignored)
		require.Empty(t, events, ignored)
	}
	_, err = source.Decode([]byte(`{"id":"x","event":"subscribe"}`), now)
	require.Error(t, err, "回执的请求号不是数字")
	_, err = source.Decode([]byte(`{"arg":`), now)
	require.Error(t, err)
}

// 推送：confirm=0 是更新、1 是定稿；成交量现货取 vol、永续取 volCcy；与 REST 同一行的标准化结果一致。
func TestStreamDecodeMatchesRESTNormalization(t *testing.T) {
	barStart := time.UnixMilli(1796495340000).UTC()
	received := barStart.Add(61 * time.Second)
	for _, test := range []struct {
		market, file string
		kind         stream.EventKind
		symbol       string
		volume       float64
		amount       float64
		close        float64
	}{
		{"spot", "spot_candle_update.json", stream.EventKlineUpdate, "BTC-USDT", 6.81109764, 300552.061995848, 44106.5},
		{"spot", "spot_candle_final.json", stream.EventKlineFinal, "BTC-USDT", 8.78131411, 387395.592977849, 44031.8},
		{"swap", "swap_candle_update.json", stream.EventKlineUpdate, "BTC-USDT-SWAP", 64.4642, 2842970.23992, 44080.4},
		{"swap", "swap_candle_final.json", stream.EventKlineFinal, "BTC-USDT-SWAP", 91.7398, 4043989.65762, 44011.5},
	} {
		source := testStreamSource(t, test.market)
		events, err := source.Decode(fixture(t, test.file), received)
		require.NoError(t, err, test.file)
		require.Len(t, events, 1, test.file)
		event := events[0]
		require.Equal(t, test.kind, event.Kind, test.file)
		require.Equal(t, test.symbol, event.Symbol, test.file)
		require.Equal(t, received, event.EventAt, test.file)
		kline := event.Kline
		require.Equal(t, barStart, kline.BarStart, test.file)
		require.Equal(t, barStart.Add(time.Minute), kline.ProviderTimestamp, test.file)
		require.Equal(t, test.volume, kline.Volume, test.file)
		require.InDelta(t, test.amount, kline.Amount, 1e-6, test.file)
		require.Equal(t, test.close, kline.Close, test.file)
		require.True(t, kline.TradeCountMissing, test.file)
		require.False(t, kline.HasTakerBuy, test.file)
		require.Equal(t, source.Key().SourceID, kline.SourceID, test.file)
		require.Equal(t, received, kline.FetchedAt, test.file)

		row := recordedRow(t, fixture(t, test.file))
		rest, err := normalizeCandle(row, marketdata.FrequencyMinute, test.market == "swap")
		require.NoError(t, err)
		rest.SourceID, rest.FetchedAt = kline.SourceID, kline.FetchedAt
		require.Equal(t, rest, kline, "推送与 REST 同一口径：%s", test.file)
	}
}

// recordedRow 取录制报文 data 里的第一行。
func recordedRow(t *testing.T, raw []byte) candle {
	t.Helper()
	var message struct {
		Data []candle `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &message))
	require.NotEmpty(t, message.Data)
	return message.Data[0]
}
