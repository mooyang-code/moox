package okx

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"golang.org/x/time/rate"
)

// okxReply 是假 OKX 对一次请求的应答：Code 为空表示成功（"0"）。
type okxReply struct {
	Code string
	Msg  string
	Data any
}

// fakeOKX 是按路径与查询参数应答的假 OKX REST（实现 JSONGetter），记下每次请求。
type fakeOKX struct {
	mu       sync.Mutex
	requests []fakeRequest
	handle   func(path string, query url.Values) okxReply
}

type fakeRequest struct {
	path  string
	query url.Values
}

func (f *fakeOKX) Get(_ context.Context, _, path string, query url.Values, result interface{}) error {
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{path: path, query: query})
	f.mu.Unlock()
	reply := f.handle(path, query)
	code := reply.Code
	if code == "" {
		code = "0"
	}
	data := reply.Data
	if data == nil {
		data = []any{}
	}
	raw, err := json.Marshal(map[string]any{"code": code, "msg": reply.Msg, "data": data})
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

func (f *fakeOKX) log() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRequest(nil), f.requests...)
}

// candleMarket 模拟一个标的的 K 线：从 listing 到 latest 每 step 一根，latest 那根还没定稿；
// candles 只给最近 recent 根，history-candles 给上市以来的全部；两者都返回开盘时间早于 after 的、从新到旧最多 limit 根。
type candleMarket struct {
	t       *testing.T
	step    time.Duration
	listing time.Time
	latest  time.Time
	recent  int
}

func (m candleMarket) handle(path string, query url.Values) okxReply {
	limit, err := strconv.Atoi(query.Get("limit"))
	if err != nil || limit < 1 || limit > maxPageBars {
		m.t.Errorf("limit %q 不在 1～%d", query.Get("limit"), maxPageBars)
		return okxReply{Code: "51000", Msg: "Parameter limit error"}
	}
	stepMS := m.step.Milliseconds()
	oldest := m.listing.UnixMilli()
	switch path {
	case pathCandles:
		if from := m.latest.UnixMilli() - int64(m.recent-1)*stepMS; from > oldest {
			oldest = from
		}
	case pathHistoryCandles:
	default:
		m.t.Errorf("意外的路径 %s", path)
		return okxReply{Code: "50000"}
	}
	first := m.latest.UnixMilli()
	if after := query.Get("after"); after != "" {
		cursor, err := strconv.ParseInt(after, 10, 64)
		if err != nil {
			m.t.Errorf("after %q 不是毫秒数", after)
		}
		first = min(first, (cursor-1)/stepMS*stepMS)
	}
	rows := [][]string{}
	for ts := first; ts >= oldest && len(rows) < limit; ts -= stepMS {
		rows = append(rows, m.row(ts))
	}
	return okxReply{Data: rows}
}

// row 是开盘时间 ts 的一行：价格随序号变化，成交量 vol=1、volCcy=2、volCcyQuote=3。
func (m candleMarket) row(ts int64) []string {
	price := strconv.FormatInt(100+ts/m.step.Milliseconds()%1000, 10)
	confirm := "1"
	if ts == m.latest.UnixMilli() {
		confirm = "0"
	}
	return []string{strconv.FormatInt(ts, 10), price, price, price, price, "1", "2", "3", confirm}
}

// useLimits 把进程级令牌桶换成给定速率（突发 1），测试结束换回。
func useLimits(t *testing.T, candles, history rate.Limit) {
	t.Helper()
	limiterFor(pathCandles) // 先让 once 跑过，之后直接换掉全部令牌桶
	oldCandles, oldHistory := limits.candles, limits.history
	oldMark, oldHistoryMark := limits.markCandles, limits.historyMark
	oldIndex, oldHistoryIndex := limits.indexCandles, limits.historyIndex
	oldRubikOI, oldRubikLSAcc := limits.rubikOI, limits.rubikLSAcc
	oldRubikTopAcc, oldRubikTopPos := limits.rubikTopAcc, limits.rubikTopPos
	limits.candles, limits.history = rate.NewLimiter(candles, 1), rate.NewLimiter(history, 1)
	limits.markCandles, limits.historyMark = rate.NewLimiter(candles, 1), rate.NewLimiter(history, 1)
	limits.indexCandles, limits.historyIndex = rate.NewLimiter(candles, 1), rate.NewLimiter(history, 1)
	limits.rubikOI, limits.rubikLSAcc = rate.NewLimiter(candles, 1), rate.NewLimiter(candles, 1)
	limits.rubikTopAcc, limits.rubikTopPos = rate.NewLimiter(candles, 1), rate.NewLimiter(candles, 1)
	t.Cleanup(func() {
		limits.candles, limits.history = oldCandles, oldHistory
		limits.markCandles, limits.historyMark = oldMark, oldHistoryMark
		limits.indexCandles, limits.historyIndex = oldIndex, oldHistoryIndex
		limits.rubikOI, limits.rubikLSAcc = oldRubikOI, oldRubikLSAcc
		limits.rubikTopAcc, limits.rubikTopPos = oldRubikTopAcc, oldRubikTopPos
	})
}

// testConfig 是不读 okx.yaml 的配置。
func testConfig() *Config {
	cfg := Config{
		SpotDomain: defaultDomain, SwapDomain: defaultDomain,
		CandlesRPS: 15, HistoryCandlesRPS: 2,
		MarkCandlesRPS: 8, HistoryMarkCandlesRPS: 2,
		IndexCandlesRPS: 8, HistoryIndexCandlesRPS: 1,
		RubikOpenInterestRPS: 2, RubikLSAccountRPS: 1.8,
		RubikTopLSAccountRPS: 1.8, RubikTopLSPositionRPS: 1.8,
	}
	cfg.Stream = cfg.Stream.withDefaults()
	return &cfg
}

// testAdapter 返回接在假 OKX 上的适配器。
func testAdapter(instrument marketdata.InstrumentType, client JSONGetter, now time.Time) *MarketDataAdapter {
	adapter := NewMarketDataAdapter(AdapterConfig{InstrumentType: instrument, Config: testConfig(), Now: func() time.Time { return now }})
	adapter.client = client
	adapter.realtimeRetryDelay = time.Millisecond
	return adapter
}
