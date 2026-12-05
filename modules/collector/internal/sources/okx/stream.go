package okx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/stream"
)

var _ stream.Provider = (*MarketDataAdapter)(nil)

// channelBars 是推送频道名里的周期写法（大小写敏感）：6H 以上用 UTC 对齐的 *utc。推送只到 1d，1w、1M 只能 REST 取。
var channelBars = map[marketdata.Frequency]string{
	marketdata.FrequencyMinute: "1m", marketdata.Frequency5Min: "5m", marketdata.Frequency15Min: "15m", marketdata.Frequency30Min: "30m",
	marketdata.FrequencyHour: "1H", marketdata.FrequencyDay: "1Dutc",
}

// channelFrequency 是频道名 → 规范频率，Decode 用。
var channelFrequency = map[string]marketdata.Frequency{}

func init() {
	for frequency, bar := range channelBars {
		channelFrequency["candle"+bar] = frequency
	}
}

// StreamSource 返回某个品种的 WS K 线来源。
func (a *MarketDataAdapter) StreamSource(marketType string) (stream.Source, error) {
	if a.cfgErr != nil {
		return nil, a.cfgErr
	}
	return NewStreamSource(marketType, a.cfg.Stream)
}

// NewStreamSource 按配置构造来源（测试可直接给地址）。
func NewStreamSource(marketType string, cfg StreamConfig) (stream.Source, error) {
	cfg = cfg.withDefaults()
	switch strings.ToLower(strings.TrimSpace(marketType)) {
	case "spot":
		return &streamSource{endpoints: cfg.SpotEndpoints, cfg: cfg}, nil
	case "swap":
		return &streamSource{swap: true, endpoints: cfg.SwapEndpoints, cfg: cfg}, nil
	default:
		return nil, fmt.Errorf("okx stream does not support market %q", marketType)
	}
}

type streamSource struct {
	swap      bool
	endpoints []string
	cfg       StreamConfig
}

func (s *streamSource) Key() marketdata.SourceKey {
	if s.swap {
		return marketdata.SourceKey{ProviderID: providerID, SourceID: "swap_http"}
	}
	return marketdata.SourceKey{ProviderID: providerID, SourceID: "spot_http"}
}

func (s *streamSource) MarketType() string {
	if s.swap {
		return "swap"
	}
	return "spot"
}

func (s *streamSource) Endpoints() []string { return append([]string(nil), s.endpoints...) }

// Limits：每条订阅报文 1 个流（失败回执不带 arg，一条报文只有一个流时才知道是哪个流被拒，连接层也按一个请求号一条回执配对）；
// 建连每个来源每秒最多 1 次（现货 + 永续合计每秒 2 次，低于官方每 IP 每秒 3 次；滑动窗口计数，不能写成每 5 秒 5 次）；
// 订阅报文每秒 50 条，由一个来源的全部连接共用。OKX 不强制断开连接，MaxConnAge 只用来定期换新连接。
func (s *streamSource) Limits() stream.Limits {
	return stream.Limits{
		StreamsPerConn: s.cfg.StreamsPerConn, StreamsPerMessage: 1, MessagesPerSecond: s.cfg.MessagesPerSecond,
		MaxConnAge: time.Duration(s.cfg.MaxConnAgeHours) * time.Hour, ConnectsPerWindow: 1, ConnectWindow: time.Second,
	}
}

// Stream 返回内部写法 candle<周期>:<instId>（Subscribe 再拆开）；不支持的周期返回 false。
func (s *streamSource) Stream(symbol string, frequency marketdata.Frequency) (string, bool) {
	bar, ok := channelBars[frequency]
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if !ok || symbol == "" {
		return "", false
	}
	return "candle" + bar + ":" + symbol, true
}

// StatusStreams 为空：产品状态频道在 public 地址，不订；下架靠每小时的 REST 检测与下架公告检测。
func (s *streamSource) StatusStreams() []string { return nil }

type streamArg struct {
	Channel string `json:"channel"`
	InstID  string `json:"instId"`
}

type streamRequest struct {
	ID   string      `json:"id"`
	Op   string      `json:"op"`
	Args []streamArg `json:"args"`
}

func (s *streamSource) Subscribe(streams []string, id int) ([]byte, error) {
	return request("subscribe", streams, id)
}

func (s *streamSource) Unsubscribe(streams []string, id int) ([]byte, error) {
	return request("unsubscribe", streams, id)
}

// request 构造订阅报文；id 用十进制字符串（OKX 要 1～32 位字母数字），回执里的 id 由 Decode 解析回整数。
func request(op string, streams []string, id int) ([]byte, error) {
	args := make([]streamArg, 0, len(streams))
	for _, name := range streams {
		channel, instID, ok := strings.Cut(name, ":")
		if !ok || channel == "" || instID == "" {
			return nil, fmt.Errorf("okx stream %q is not channel:instId", name)
		}
		args = append(args, streamArg{Channel: channel, InstID: instID})
	}
	return json.Marshal(streamRequest{ID: strconv.Itoa(id), Op: op, Args: args})
}

// Keepalive：OKX 30 秒没有消息就断开，客户端每 20 秒发文本 ping（回文本 pong）。
func (s *streamSource) Keepalive() stream.Keepalive {
	return stream.Keepalive{ClientPing: []byte("ping"), Interval: 20 * time.Second, ReadTimeout: time.Minute}
}

// rejectedCode 是唯一按“永久被拒”处理的错误码：标的不存在。其余错误回执（请求过于频繁、内部错误……）多半是暂时的，
// 按请求失败处理，连接层关掉连接按退避重连、整条重订。
const rejectedCode = "60018"

// streamMessage 是推送、回执与通知的统一外层。
type streamMessage struct {
	ID    string          `json:"id"`
	Event string          `json:"event"`
	Code  string          `json:"code"`
	Msg   string          `json:"msg"`
	Arg   streamArg       `json:"arg"`
	Data  json.RawMessage `json:"data"`
}

func (s *streamSource) Decode(raw []byte, receivedAt time.Time) ([]stream.Event, error) {
	if string(bytes.TrimSpace(raw)) == "pong" {
		return nil, nil
	}
	var message streamMessage
	if err := json.Unmarshal(raw, &message); err != nil {
		return nil, fmt.Errorf("decode okx stream message: %w", err)
	}
	switch message.Event {
	case "":
	case "subscribe", "unsubscribe":
		id, err := requestID(message.ID)
		if err != nil {
			return nil, err
		}
		return []stream.Event{{Kind: stream.EventControl, ID: id}}, nil
	case "error":
		text := message.Code + " " + message.Msg
		if strings.TrimSpace(message.ID) == "" {
			return []stream.Event{{Kind: stream.EventError, Err: text}}, nil
		}
		id, err := requestID(message.ID)
		if err != nil {
			return nil, err
		}
		if message.Code == rejectedCode {
			return []stream.Event{{Kind: stream.EventControl, ID: id, Err: text}}, nil
		}
		return []stream.Event{{Kind: stream.EventError, ID: id, Err: text}}, nil
	case "channel-conn-count-error":
		// 这条通知顶层是 channel、connLimit 等，不带 code、msg：原样记下整条报文。
		return []stream.Event{{Kind: stream.EventError, Err: string(bytes.TrimSpace(raw))}}, nil
	default:
		// notice（升级通知等）与 channel-conn-count 等通知不处理。
		return nil, nil
	}
	if len(message.Data) == 0 {
		return nil, nil
	}
	frequency, ok := channelFrequency[message.Arg.Channel]
	if !ok {
		return nil, nil
	}
	var rows []candle
	if err := json.Unmarshal(message.Data, &rows); err != nil {
		return nil, fmt.Errorf("decode okx %s data: %w", message.Arg.Channel, err)
	}
	symbol := strings.ToUpper(strings.TrimSpace(message.Arg.InstID))
	events := make([]stream.Event, 0, len(rows))
	for _, row := range rows {
		kline, err := normalizeCandle(row, frequency, s.swap)
		if err != nil {
			return nil, fmt.Errorf("okx %s %s: %w", message.Arg.Channel, symbol, err)
		}
		kline.SourceID, kline.FetchedAt = s.Key().SourceID, receivedAt.UTC()
		kind := stream.EventKlineUpdate
		if strings.TrimSpace(row[8]) == "1" {
			kind = stream.EventKlineFinal
		}
		events = append(events, stream.Event{Kind: kind, Symbol: symbol, Kline: kline, EventAt: receivedAt.UTC()})
	}
	return events, nil
}

func requestID(raw string) (int, error) {
	id, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("okx stream ack id %q is not a number", raw)
	}
	return id, nil
}
