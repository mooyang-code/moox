package sina

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets/stockus"
	"github.com/stretchr/testify/require"
)

type minKItem struct {
	D string `json:"d"`
	O string `json:"o"`
	H string `json:"h"`
	L string `json:"l"`
	C string `json:"c"`
	V string `json:"v"`
	A string `json:"a"`
}

type fakeSinaServer struct {
	mu       sync.Mutex
	bodyFn   func(symbol, typ string) (int, string)
	paths    []string
	symbols  []string
	types    []string
	referers []string
	agents   []string
}

func (f *fakeSinaServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.EscapedPath())
	f.symbols = append(f.symbols, r.URL.Query().Get("symbol"))
	f.types = append(f.types, r.URL.Query().Get("type"))
	f.referers = append(f.referers, r.Header.Get("Referer"))
	f.agents = append(f.agents, r.Header.Get("User-Agent"))
	bodyFn := f.bodyFn
	f.mu.Unlock()

	if r.Header.Get("Referer") != refererHeader || !strings.HasPrefix(r.Header.Get("User-Agent"), "Mozilla/5.0") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if strings.Contains(r.URL.Path, "_qfq") {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("forbidden qfq endpoint"))
		return
	}
	status, payload := http.StatusOK, "/*<script>location.href='//sina.com';</script>*/\nvar moox_mink=(null);"
	if bodyFn != nil {
		status, payload = bodyFn(r.URL.Query().Get("symbol"), r.URL.Query().Get("type"))
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(payload))
}

func wrapJSONP(t *testing.T, items []minKItem) string {
	t.Helper()
	raw, err := json.Marshal(items)
	require.NoError(t, err)
	return "/*<script>location.href='//sina.com';</script>*/\nvar moox_mink=(" + string(raw) + ");\n"
}

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return string(raw)
}

func newTestProvider(t *testing.T, server *fakeSinaServer, now time.Time) *Provider {
	t.Helper()
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	return New(Config{
		BaseURL:    httpServer.URL,
		HTTPClient: httpServer.Client(),
		Now:        func() time.Time { return now },
	})
}

func utcTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return parsed.UTC()
}

func nyTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.ParseInLocation("2006-01-02 15:04", value, newYork)
	require.NoError(t, err)
	return parsed.UTC()
}

// buildSessionItems 按美东日期生成 5m 收盘标签（09:35..closeClock），可附带盘前与盘后脏尾。
func buildSessionItems(date, closeClock string, withDirtyEdges bool) []minKItem {
	var items []minKItem
	if withDirtyEdges {
		items = append(items, minKItem{D: date + " 09:30:00", O: "99.00", H: "99.50", L: "98.80", C: "99.10", V: "500", A: "49550"})
	}
	start, err := time.ParseInLocation("2006-01-02 15:04", date+" 09:35", newYork)
	if err != nil {
		panic(err)
	}
	end, err := time.ParseInLocation("2006-01-02 15:04", date+" "+closeClock, newYork)
	if err != nil {
		panic(err)
	}
	for idx, at := 0, start; !at.After(end); idx, at = idx+1, at.Add(5*time.Minute) {
		price := 180.0 + float64(idx)*0.25
		vol := int64(10000 + idx*100)
		amt := int64(float64(vol) * (price + 0.1))
		items = append(items, minKItem{
			D: at.Format("2006-01-02 15:04:05"),
			O: fmt.Sprintf("%.4f", price),
			H: fmt.Sprintf("%.4f", price+0.50),
			L: fmt.Sprintf("%.4f", price-0.40),
			C: fmt.Sprintf("%.4f", price+0.10),
			V: fmt.Sprintf("%d", vol),
			A: fmt.Sprintf("%d", amt),
		})
	}
	if withDirtyEdges {
		after := end.Add(5 * time.Minute)
		items = append(items, minKItem{D: after.Format("2006-01-02 15:04:05"), O: "200.00", H: "200.00", L: "200.00", C: "200.00", V: "8888", A: "1777600"})
	}
	return items
}

func TestDescriptorAndSpecCapabilities(t *testing.T) {
	provider := New(Config{})
	desc := provider.Descriptor()
	require.Equal(t, "sina/stockus_sina_http", desc.SourceKey().String())
	require.Equal(t, []string{"stock.finance.sina.com.cn"}, desc.Hosts)
	require.NoError(t, desc.Validate())

	spec := provider.KlineSpec()
	require.NoError(t, spec.Validate())
	require.Equal(t, []string{"stockus"}, spec.Markets)
	require.Equal(t, []string{"XNAS", "XNYS", "XASE"}, spec.Exchanges)
	require.Equal(t, []string{"5m"}, spec.Frequencies)
	require.True(t, spec.CompleteOHLCV)
	require.True(t, spec.HasAmount)
	require.Equal(t, 1023, spec.MaxBarsPerRequest)
	require.Equal(t, marketdata.TimestampModeClose, spec.TimestampMode)
	require.False(t, spec.History.SupportsArbitraryRange)
	require.Equal(t, 16*24*time.Hour, spec.History.MaxLookback)
}

// 录制自新浪 US_MinKService.getMinK 的 AAPL 真实样本（2026-12-22 与 2026-12-23 各 78 根）：
// 验证 Referer 头、原始不复权拆股价、原生真实美元成交额 a（AmountEstimated=false）以及收盘时间标签向开盘时刻的换算。
func TestFetchKlinesRecordedRegularDaysAndRealTurnover(t *testing.T) {
	fixture := loadFixture(t, "aapl_5m_20261222_20261223.jsonp")
	server := &fakeSinaServer{
		bodyFn: func(symbol, typ string) (int, string) {
			return http.StatusOK, fixture
		},
	}
	now := utcTime(t, "2026-12-24T02:00:00Z")
	provider := newTestProvider(t, server, now)

	rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "AAPL.XNAS",
		ProviderSymbol: "AAPL",
		Frequency:      "5m",
		Limit:          200,
		RequestID:      "req-aapl",
	})
	require.NoError(t, err)
	require.Len(t, rows, 156, "两个常规交易日共 2×78 = 156 根")
	require.Equal(t, []string{defaultEndpoint}, server.paths)
	require.Equal(t, []string{"AAPL"}, server.symbols)
	require.Equal(t, []string{"5"}, server.types)
	require.Equal(t, []string{"https://finance.sina.com.cn"}, server.referers)

	// 核对 2026-12-23 首根（d="2026-12-23 09:35:00" -> BarStart 09:30 EST = 14:30 UTC）与末根（d="2026-12-23 16:00:00" -> BarStart 15:55 EST = 20:55 UTC）。
	day23 := rows[78:]
	require.Len(t, day23, 78)
	first, last := day23[0], day23[77]
	require.Equal(t, utcTime(t, "2026-12-23T14:30:00Z"), first.BarStart)
	require.Equal(t, utcTime(t, "2026-12-23T14:35:00Z"), first.BarEnd)
	require.Equal(t, utcTime(t, "2026-12-23T14:35:00Z"), first.ProviderTimestamp)
	require.Equal(t, 342.47, first.Open)
	require.Equal(t, 342.96, first.High)
	require.Equal(t, 340.38, first.Low)
	require.Equal(t, 342.48, first.Close)
	require.Equal(t, float64(957873), first.Volume)
	require.Equal(t, float64(327604000), first.Amount, "直接采用上游原生真实成交额 a，不做估算")
	require.False(t, first.AmountEstimated)

	require.Equal(t, utcTime(t, "2026-12-23T20:55:00Z"), last.BarStart)
	require.Equal(t, utcTime(t, "2026-12-23T21:00:00Z"), last.BarEnd)
	require.Equal(t, 342.06, last.Open)
	require.Equal(t, 342.64, last.High)
	require.Equal(t, 342.055, last.Low)
	require.Equal(t, 342.34, last.Close)
	require.Equal(t, float64(2125692), last.Volume)
	require.Equal(t, float64(727835000), last.Amount)

	for _, row := range rows {
		require.False(t, row.AmountEstimated)
		require.Equal(t, "sina", row.ProviderID)
		require.Equal(t, "stockus_sina_http", row.SourceID)
		require.Equal(t, "AAPL", row.ProviderSymbol)
	}
}

// 合法盘中零成交根（v=0, a=0）必须原样保留，不得像 CNBC 1M 合成那样跳过。
func TestFetchKlinesPreservesZeroVolumeRegularSessionBars(t *testing.T) {
	items := buildSessionItems("2026-12-23", "16:00", false)
	items[10].V = "0"
	items[10].A = "0"
	items[10].H = items[10].O
	items[10].L = items[10].O
	items[10].C = items[10].O

	server := &fakeSinaServer{
		bodyFn: func(string, string) (int, string) {
			return http.StatusOK, wrapJSONP(t, items)
		},
	}
	provider := newTestProvider(t, server, utcTime(t, "2026-12-23T22:00:00Z"))
	rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "NVDA.XNAS",
		ProviderSymbol: "NVDA",
		Frequency:      "5m",
		Limit:          100,
		RequestID:      "req-zero",
	})
	require.NoError(t, err)
	require.Len(t, rows, 78, "含零成交根在内仍完整保留 78 根")
	require.Equal(t, float64(0), rows[10].Volume)
	require.Equal(t, float64(0), rows[10].Amount)
	require.False(t, rows[10].AmountEstimated)
}

// 带点号股票代码（如 BRK.B.XNYS、BF.B.XNYS）：经美股标的规则提取出的代码保留点号 BRK.B / BF.B，
// 请求 US_MinKService.getMinK 时直接传点号（区别于 hq.sinajs.cn 快照的 gb_brk$b）。
func TestFetchKlinesDottedSymbols(t *testing.T) {
	items := buildSessionItems("2026-12-23", "16:00", false)
	for _, tc := range []struct {
		subjectID string
		exchange  marketdata.ExchangeID
		wantCode  string
	}{
		{"BRK.B.XNYS", "XNYS", "BRK.B"},
		{"BF.B.XNYS", "XNYS", "BF.B"},
		{"AAPL.XNAS", "XNAS", "AAPL"},
		{"SPY.XASE", "XASE", "SPY"},
	} {
		t.Run(tc.subjectID, func(t *testing.T) {
			parsed, err := stockus.Rules{}.ParseSubject(marketdata.InstrumentEquity, tc.subjectID)
			require.NoError(t, err)
			require.Equal(t, tc.wantCode, parsed.Code)
			require.Equal(t, string(tc.exchange), parsed.Exchange)

			server := &fakeSinaServer{
				bodyFn: func(symbol, typ string) (int, string) {
					return http.StatusOK, wrapJSONP(t, items)
				},
			}
			provider := newTestProvider(t, server, utcTime(t, "2026-12-23T22:00:00Z"))
			rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
				MarketID:       "stockus",
				ExchangeID:     tc.exchange,
				InstrumentType: marketdata.InstrumentEquity,
				SubjectID:      tc.subjectID,
				ProviderSymbol: parsed.Code,
				Frequency:      "5m",
				Limit:          5,
				RequestID:      "req-dot",
			})
			require.NoError(t, err)
			require.Len(t, rows, 5)
			require.Equal(t, []string{tc.wantCode}, server.symbols)
			require.Equal(t, tc.subjectID, rows[0].SubjectID)
			require.Equal(t, tc.wantCode, rows[0].ProviderSymbol)
		})
	}
}

// 夏令时与冬令时切换前后各一天：
//   - 2026-03-08 入夏令时：03-06（周五 EST，UTC-5）首根 09:30 -> 14:30Z；03-09（周一 EDT，UTC-4）首根 09:30 -> 13:30Z；
//   - 2026-11-01 回冬令时：10-30（周五 EDT，UTC-4）首根 09:30 -> 13:30Z；11-02（周一 EST，UTC-5）首根 09:30 -> 14:30Z。
func TestFetchKlinesDSTTransitions(t *testing.T) {
	for _, tc := range []struct {
		name           string
		day1, day2     string
		first1, last1  string
		first2, last2  string
		nowAfterSecond string
	}{
		{
			name:           "春令入夏令时_2026-03-06_至_2026-03-09",
			day1:           "2026-03-06",
			day2:           "2026-03-09",
			first1:         "2026-03-06T14:30:00Z",
			last1:          "2026-03-06T20:55:00Z",
			first2:         "2026-03-09T13:30:00Z",
			last2:          "2026-03-09T19:55:00Z",
			nowAfterSecond: "2026-03-10T00:00:00Z",
		},
		{
			name:           "秋令回冬令时_2026-10-30_至_2026-11-02",
			day1:           "2026-10-30",
			day2:           "2026-11-02",
			first1:         "2026-10-30T13:30:00Z",
			last1:          "2026-10-30T19:55:00Z",
			first2:         "2026-11-02T14:30:00Z",
			last2:          "2026-11-02T20:55:00Z",
			nowAfterSecond: "2026-11-03T00:00:00Z",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := append(buildSessionItems(tc.day1, "16:00", true), buildSessionItems(tc.day2, "16:00", true)...)
			server := &fakeSinaServer{
				bodyFn: func(string, string) (int, string) {
					return http.StatusOK, wrapJSONP(t, items)
				},
			}
			provider := newTestProvider(t, server, utcTime(t, tc.nowAfterSecond))
			rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
				MarketID:       "stockus",
				ExchangeID:     "XNAS",
				InstrumentType: marketdata.InstrumentEquity,
				SubjectID:      "AAPL.XNAS",
				ProviderSymbol: "AAPL",
				Frequency:      "5m",
				Limit:          200,
				RequestID:      "req-dst",
			})
			require.NoError(t, err)
			require.Len(t, rows, 156, "盘前与盘后脏尾被过滤，每天严格 78 根")
			require.Equal(t, utcTime(t, tc.first1), rows[0].BarStart)
			require.Equal(t, utcTime(t, tc.last1), rows[77].BarStart)
			require.Equal(t, utcTime(t, tc.first2), rows[78].BarStart)
			require.Equal(t, utcTime(t, tc.last2), rows[155].BarStart)
		})
	}
}

// 半日市（2026-11-27 感恩节次日、2026-12-24 平安夜实测录制样本含 13:05:00 盘后脏尾）及盘中未收盘当前桶过滤。
func TestFetchKlinesHalfDaysAndUnclosedBarFilter(t *testing.T) {
	t.Run("平安夜录制样本_2026-12-24_自动过滤13点05脏尾保留42根", func(t *testing.T) {
		fixture := loadFixture(t, "nwsa_5m_20261223_20261224.jsonp")
		server := &fakeSinaServer{
			bodyFn: func(string, string) (int, string) {
				return http.StatusOK, fixture
			},
		}
		provider := newTestProvider(t, server, utcTime(t, "2026-12-24T20:00:00Z"))
		rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
			MarketID:       "stockus",
			ExchangeID:     "XNAS",
			InstrumentType: marketdata.InstrumentEquity,
			SubjectID:      "NWSA.XNAS",
			ProviderSymbol: "NWSA",
			Frequency:      "5m",
			Limit:          200,
			RequestID:      "req-nwsa",
		})
		require.NoError(t, err)
		// 2026-12-23 常规日 78 根 + 2026-12-24 半日市 42 根 = 120 根（录制样本里第 43 根 13:05:00 脏尾被过滤）。
		require.Len(t, rows, 78+42)
		halfDay := rows[78:]
		require.Equal(t, utcTime(t, "2026-12-24T14:30:00Z"), halfDay[0].BarStart)
		require.Equal(t, utcTime(t, "2026-12-24T17:55:00Z"), halfDay[41].BarStart, "半日市最后一根开盘时刻为美东 12:55")
		require.Equal(t, utcTime(t, "2026-12-24T18:00:00Z"), halfDay[41].BarEnd, "半日市最后一根收盘时刻为美东 13:00")
	})

	t.Run("感恩节次日_2026-11-27_半日市与未收盘当前桶过滤", func(t *testing.T) {
		items := buildSessionItems("2026-11-27", "16:00", true) // 故意喂满到 16:00 模拟上游脏尾
		server := &fakeSinaServer{
			bodyFn: func(string, string) (int, string) {
				return http.StatusOK, wrapJSONP(t, items)
			},
		}
		// 收市后：13:00 ET 之后的根全部被半日市交易时钟过滤，严格只剩 42 根。
		afterClose := newTestProvider(t, server, nyTime(t, "2026-11-27 14:00"))
		rows, err := afterClose.FetchKlines(context.Background(), marketdata.KlineRequest{
			MarketID:       "stockus",
			ExchangeID:     "XNAS",
			InstrumentType: marketdata.InstrumentEquity,
			SubjectID:      "AAPL.XNAS",
			ProviderSymbol: "AAPL",
			Frequency:      "5m",
			Limit:          100,
			RequestID:      "req-thanksgiving",
		})
		require.NoError(t, err)
		require.Len(t, rows, 42)
		require.Equal(t, utcTime(t, "2026-11-27T14:30:00Z"), rows[0].BarStart)
		require.Equal(t, utcTime(t, "2026-11-27T17:55:00Z"), rows[41].BarStart)

		// 盘中 09:42 ET：09:35、09:40 两根已收盘保留，09:45（barEnd > now）未收盘桶必须被过滤。
		midSession := newTestProvider(t, server, nyTime(t, "2026-11-27 09:42"))
		midRows, err := midSession.FetchKlines(context.Background(), marketdata.KlineRequest{
			MarketID:       "stockus",
			ExchangeID:     "XNAS",
			InstrumentType: marketdata.InstrumentEquity,
			SubjectID:      "AAPL.XNAS",
			ProviderSymbol: "AAPL",
			Frequency:      "5m",
			Limit:          100,
			RequestID:      "req-mid",
		})
		require.NoError(t, err)
		require.Len(t, midRows, 2)
		require.Equal(t, nyTime(t, "2026-11-27 09:30"), midRows[0].BarStart)
		require.Equal(t, nyTime(t, "2026-11-27 09:35"), midRows[1].BarStart)
	})
}

// 16 天回看上限、未收录/退市空返回统一按 ErrNoClosedBar 处理与停牌日区间无根时返回 ErrNoClosedBar。
func TestFetchKlinesLookbackAndEmptyHandling(t *testing.T) {
	items := append(buildSessionItems("2026-12-21", "16:00", false), buildSessionItems("2026-12-23", "16:00", false)...)
	server := &fakeSinaServer{
		bodyFn: func(symbol, _ string) (int, string) {
			switch symbol {
			case "DELIST":
				return http.StatusOK, "/*<script>location.href='//sina.com';</script>*/\nvar moox_mink=(null);"
			case "EMPTYARR":
				return http.StatusOK, "/*<script>location.href='//sina.com';</script>*/\nvar moox_mink=([]);"
			default:
				return http.StatusOK, wrapJSONP(t, items)
			}
		},
	}
	now := utcTime(t, "2026-12-24T15:00:00Z")
	provider := newTestProvider(t, server, now)

	// 超出 16 天回看上限直接报 ErrHistoryOutOfRange，不请求上游。
	_, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "AAPL.XNAS",
		ProviderSymbol: "AAPL",
		Frequency:      "5m",
		Limit:          78,
		StartTime:      now.Add(-16*24*time.Hour - time.Minute),
		EndTime:        now.Add(-15 * 24 * time.Hour),
		RequestID:      "req-old",
	})
	require.ErrorIs(t, err, marketdata.ErrHistoryOutOfRange)
	require.Empty(t, server.paths, "超出回看上限时不应打上游接口")

	// 实时请求（无历史 StartTime）或最近交易日当天收到 (null) 时返回 ErrNoClosedBar。
	_, err = provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "DELIST.XNAS",
		ProviderSymbol: "DELIST",
		Frequency:      "5m",
		Limit:          10,
		RequestID:      "req-delist-rt",
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)

	_, err = provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "DELIST.XNAS",
		ProviderSymbol: "DELIST",
		Frequency:      "5m",
		Limit:          10,
		StartTime:      nyTime(t, "2026-12-24 09:30"),
		EndTime:        nyTime(t, "2026-12-24 09:35"),
		RequestID:      "req-delist-today",
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)

	// 新浪对未收录、退市或改名代码恒返回 (null) 或 []（无论当日还是早于最近交易日的历史补采区间）：
	// 与 CNBC 的 Security Master not found 一致统一返回 ErrNoClosedBar（绝不返回 ErrHistoryCoverage），
	// 由补采侧两次确认收敛为 SourceAbsence（自动/手工缺口补采间隔 ≥ 3 分钟，恢复追赶与首次补历史不等待），
	// 防止单个未收录成分卡死整个数据集水位与恢复追赶长达 16 天。
	for _, emptySym := range []string{"DELIST", "EMPTYARR"} {
		_, err = provider.FetchKlines(context.Background(), marketdata.KlineRequest{
			MarketID:       "stockus",
			ExchangeID:     "XNAS",
			InstrumentType: marketdata.InstrumentEquity,
			SubjectID:      emptySym + ".XNAS",
			ProviderSymbol: emptySym,
			Frequency:      "5m",
			Limit:          78,
			StartTime:      nyTime(t, "2026-12-22 09:30"),
			EndTime:        nyTime(t, "2026-12-22 16:00"),
			RequestID:      "req-hist-empty-" + emptySym,
		})
		require.ErrorIs(t, err, marketdata.ErrNoClosedBar, emptySym)
		require.NotErrorIs(t, err, marketdata.ErrHistoryCoverage, emptySym)
	}

	// 返回页已覆盖到 StartTime 之前（有 12-21），但请求的 12-22 停牌日一根都没有：返回 ErrNoClosedBar。
	_, err = provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "AAPL.XNAS",
		ProviderSymbol: "AAPL",
		Frequency:      "5m",
		Limit:          78,
		StartTime:      nyTime(t, "2026-12-22 09:30"),
		EndTime:        nyTime(t, "2026-12-22 16:00"),
		RequestID:      "req-suspended",
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
}

func TestNewDefaultHTTPClientUsesHTTP1MultiConnection(t *testing.T) {
	provider1 := New(Config{})
	provider2 := New(Config{})
	require.Same(t, provider1.client, provider2.client, "默认并发范围内应复用包级共享 HTTP 客户端，避免跨批次重复 TLS 握手")

	transport, ok := provider1.client.Transport.(*http.Transport)
	require.True(t, ok, "默认 HTTP 客户端必须使用独立的 *http.Transport")
	require.False(t, transport.ForceAttemptHTTP2, "必须关闭 HTTP/2，避免 16 路大页请求挤在单条 TCP 连接上")
	require.NotNil(t, transport.TLSNextProto, "必须置空非 nil 的 TLSNextProto")
	require.Empty(t, transport.TLSNextProto)
	require.NotNil(t, transport.TLSClientConfig, "必须显式配置 TLSClientConfig.NextProtos 阻止 ALPN 协商 h2")
	require.Equal(t, []string{"http/1.1"}, transport.TLSClientConfig.NextProtos)
	require.GreaterOrEqual(t, transport.MaxIdleConnsPerHost, 16)
	require.GreaterOrEqual(t, transport.MaxConnsPerHost, 16)

	// 端到端 TLS + HTTP/2 服务器实测：验证 configureHTTP1Transport 对支持 h2 的真实 HTTPS 端点绝不会在 ALPN 阶段协商出 h2
	// 导致 malformed HTTP response，并能并发建立多条 HTTP/1.1 连接全部成功返回。
	const (
		totalReqs   = 32
		barrierSize = 4
	)
	var (
		mu        sync.Mutex
		protos    []string
		remotes   = make(map[string]struct{})
		inBarrier int
		gate      = make(chan struct{})
		gateOnce  sync.Once
	)
	h2Server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("probe_h2") == "1" {
			_, _ = w.Write([]byte(r.Proto))
			return
		}
		mu.Lock()
		protos = append(protos, r.Proto)
		remotes[r.RemoteAddr] = struct{}{}
		inBarrier++
		if inBarrier >= barrierSize {
			gateOnce.Do(func() { close(gate) })
		}
		mu.Unlock()
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("var moox_mink=([]);"))
	}))
	h2Server.EnableHTTP2 = true
	h2Server.StartTLS()
	defer h2Server.Close()

	// 先确认测试服务器本身确实支持 HTTP/2（避免测试环境降级导致回归失效）。
	probeResp, err := h2Server.Client().Get(h2Server.URL + "?probe_h2=1")
	require.NoError(t, err)
	require.Equal(t, "HTTP/2.0", probeResp.Proto, "测试服务器必须支持 HTTP/2 才能有效回归 ALPN h2 故障")
	_ = probeResp.Body.Close()

	// 用生产同一函数 configureHTTP1Transport 构造客户端并发打 32 个 HTTPS 请求：全部成功、协议均为 HTTP/1.1 且并发连接数 >= 4。
	baseTransport, ok := h2Server.Client().Transport.(*http.Transport)
	require.True(t, ok)
	http1Client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: configureHTTP1Transport(baseTransport, 16),
	}
	defer http1Client.CloseIdleConnections()

	var wg sync.WaitGroup
	errs := make([]error, totalReqs)
	for i := range totalReqs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, reqErr := http1Client.Get(h2Server.URL)
			if reqErr != nil {
				errs[idx] = reqErr
				return
			}
			_ = resp.Body.Close()
		}(i)
	}
	wg.Wait()
	for i, reqErr := range errs {
		require.NoError(t, reqErr, "第 %d 个 HTTPS 请求失败（ALPN 若误声明 h2 会报 malformed HTTP response）", i)
	}
	require.Len(t, protos, totalReqs)
	for _, proto := range protos {
		require.Equal(t, "HTTP/1.1", proto)
	}
	require.GreaterOrEqual(t, len(remotes), barrierSize, "并发 HTTP/1.1 客户端必须建立多条独立 TCP 连接")
}

// 春令入夏令时（2026-03-08 少 1 小时）边界回归：
// 在 2026-03-12 10:35 EDT（14:35 UTC）时，最近 14 个交易日（2026-02-23 起）共 1028 根被 1023 单页截断至 2026-02-23 09:55 EST；
// 收紧为 16 天（384 小时）回看后，最大合法起点 2026-02-24 09:35 EST（14:35 UTC）稳定落在 1023 根覆盖范围内并留有 70+ 根余量。
func TestFetchKlinesSpringDST16DayLookbackFitsWithin1023Bars(t *testing.T) {
	tradingDays := []string{
		"2026-02-23", "2026-02-24", "2026-02-25", "2026-02-26", "2026-02-27",
		"2026-03-02", "2026-03-03", "2026-03-04", "2026-03-05", "2026-03-06",
		"2026-03-09", "2026-03-10", "2026-03-11",
	}
	var allItems []minKItem
	for _, day := range tradingDays {
		allItems = append(allItems, buildSessionItems(day, "16:00", false)...)
	}
	// 当日 2026-03-12 盘中至 10:40（含 1 根未收盘桶 10:40），共 13×78 + 14 = 1028 根，模拟新浪单页只返回最新 1023 根。
	allItems = append(allItems, buildSessionItems("2026-03-12", "10:40", false)...)
	require.Len(t, allItems, 1028)
	page1023 := allItems[len(allItems)-MaxBarsPerRequest:]
	require.Len(t, page1023, MaxBarsPerRequest)

	now := nyTime(t, "2026-03-12 10:35")
	require.Equal(t, utcTime(t, "2026-03-12T14:35:00Z"), now)
	server := &fakeSinaServer{
		bodyFn: func(string, string) (int, string) {
			return http.StatusOK, wrapJSONP(t, page1023)
		},
	}
	provider := newTestProvider(t, server, now)

	start16d := now.Add(-16 * 24 * time.Hour)
	rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "AAPL.XNAS",
		ProviderSymbol: "AAPL",
		Frequency:      "5m",
		Limit:          MaxBarsPerRequest,
		StartTime:      start16d,
		EndTime:        now,
		RequestID:      "req-spring-dst-16d",
	})
	require.NoError(t, err)
	require.False(t, rows[0].HistoryExhausted, "满 1023 根分页返回绝不能标成历史已到底")
	require.False(t, rows[0].BarStart.After(start16d), "16 天起点 %s 必须被 1023 根首页完整覆盖（首根 %s）", start16d, rows[0].BarStart)
	require.NoError(t, provider.KlineSpec().History.ValidateCoverage(rows, start16d))
}

// 次新股/分拆股未满页（0 < len(parsed) < MaxBarsPerRequest，证明历史已到底至上市首根而非被 1023 分页截断）：
//   - 上市前区间无根返回 ErrNoClosedBar；
//   - 跨上市首根区间标记 rows[0].HistoryExhausted=true，ValidateCoverage 放行后半段真实 K 线；
//   - 满页（len(parsed) == maxBars）被分页截断时绝不标记 HistoryExhausted，oldest > start 仍报 ErrHistoryCoverage。
func TestFetchKlinesNewlyListedShortPagePreIPOAndCrossIPO(t *testing.T) {
	// 构造 2026-12-22 10:30 EST 首笔上市交易（收盘标签 10:35..16:00 共 66 根）+ 2026-12-23 78 根 = 144 根（< 1023）。
	day22Full := buildSessionItems("2026-12-22", "16:00", false)
	ipoItems := append([]minKItem(nil), day22Full[12:]...) // 跳过 09:35..10:30 共 12 根，从 10:35 收盘标签（BarStart 10:30）开始
	ipoItems = append(ipoItems, buildSessionItems("2026-12-23", "16:00", false)...)
	require.Len(t, ipoItems, 66+78)

	now := utcTime(t, "2026-12-24T02:00:00Z")
	server := &fakeSinaServer{
		bodyFn: func(string, string) (int, string) {
			return http.StatusOK, wrapJSONP(t, ipoItems)
		},
	}
	provider := newTestProvider(t, server, now)

	// 1. 完全早于上市首根的补采区间 [2026-12-21 09:30, 2026-12-21 16:00)：返回 ErrNoClosedBar。
	_, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "NEWIPO.XNAS",
		ProviderSymbol: "NEWIPO",
		Frequency:      "5m",
		Limit:          78,
		StartTime:      nyTime(t, "2026-12-21 09:30"),
		EndTime:        nyTime(t, "2026-12-21 16:00"),
		RequestID:      "req-pre-ipo",
	})
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)

	// 2. 跨上市首根的补采区间 [2026-12-22 09:30, 2026-12-22 16:00)：首根标记 HistoryExhausted=true，通过 ValidateCoverage。
	crossStart := nyTime(t, "2026-12-22 09:30")
	rows, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "NEWIPO.XNAS",
		ProviderSymbol: "NEWIPO",
		Frequency:      "5m",
		Limit:          78,
		StartTime:      crossStart,
		EndTime:        nyTime(t, "2026-12-22 16:00"),
		RequestID:      "req-cross-ipo",
	})
	require.NoError(t, err)
	require.Equal(t, nyTime(t, "2026-12-22 10:30"), rows[0].BarStart)
	require.True(t, rows[0].HistoryExhausted, "未满页返回的首根应标记历史已到底")
	require.NoError(t, provider.KlineSpec().History.ValidateCoverage(rows, crossStart))

	// 3. 对照：若单页上限恰好等于返回条数（模拟满页截断），HistoryExhausted 必须为 false，ValidateCoverage 报 ErrHistoryCoverage。
	httpSrv := httptest.NewServer(server)
	t.Cleanup(httpSrv.Close)
	fullPageProvider := New(Config{
		BaseURL:           httpSrv.URL,
		HTTPClient:        httpSrv.Client(),
		Now:               func() time.Time { return now },
		MaxBarsPerRequest: len(ipoItems),
	})
	fullRows, err := fullPageProvider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID:       "stockus",
		ExchangeID:     "XNAS",
		InstrumentType: marketdata.InstrumentEquity,
		SubjectID:      "NEWIPO.XNAS",
		ProviderSymbol: "NEWIPO",
		Frequency:      "5m",
		Limit:          78,
		StartTime:      crossStart,
		EndTime:        nyTime(t, "2026-12-22 16:00"),
		RequestID:      "req-full-page",
	})
	require.NoError(t, err)
	require.False(t, fullRows[0].HistoryExhausted, "达到单页条数上限时属于分页截断，不得标成历史到底")
	require.ErrorIs(t, fullPageProvider.KlineSpec().History.ValidateCoverage(fullRows, crossStart), marketdata.ErrHistoryCoverage)
}

func TestFetchKlinesValidationAndProtocolErrors(t *testing.T) {
	server := &fakeSinaServer{
		bodyFn: func(symbol, _ string) (int, string) {
			switch symbol {
			case "BADJSON":
				return http.StatusOK, "var moox_mink=({broken});"
			case "NOAMT":
				return http.StatusOK, `var moox_mink=([{"d":"2026-12-23 09:35:00","o":"100","h":"101","l":"99","c":"100.5","v":"100"}]);`
			case "UNORDERED":
				return http.StatusOK, `var moox_mink=([{"d":"2026-12-23 09:40:00","o":"100","h":"101","l":"99","c":"100.5","v":"100","a":"10000"},{"d":"2026-12-23 09:35:00","o":"100","h":"101","l":"99","c":"100.5","v":"100","a":"10000"}]);`
			case "HTMLBLOCK":
				// 模拟上游软限流/反爬跳页（含 "=null" 字样），绝不能被切出 "null" 误判成 ErrNoClosedBar！
				return http.StatusOK, `<script>window.onload=null;location.href='https://finance.sina.com.cn/block';</script>`
			case "HTMLATTR":
				return http.StatusOK, `<html><body data-x="1">rate limited</body></html>`
			case "WRONGCB":
				return http.StatusOK, `var other_cb=(null);`
			case "NOSEMI":
				return http.StatusOK, `var moox_mink=(null)`
			case "NOPAREN":
				return http.StatusOK, `var moox_mink=null;`
			case "UNCLOSEDCMT":
				return http.StatusOK, `/* unclosed comment var moox_mink=(null);`
			case "TRAILING":
				return http.StatusOK, `var moox_mink=([{"d":"2026-12-23 09:35:00","o":"100","h":"101","l":"99","c":"100.5","v":"100","a":"10000"}][extra]);`
			default:
				return http.StatusOK, "var moox_mink=([]);"
			}
		},
	}
	provider := newTestProvider(t, server, utcTime(t, "2026-12-23T22:00:00Z"))

	_, err := provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID: "stockus", ExchangeID: "XNAS", SubjectID: "AAPL.XNAS", ProviderSymbol: "AAPL", Frequency: "1d", Limit: 10, RequestID: "r",
	})
	require.ErrorIs(t, err, marketdata.ErrUnsupportedFrequency)

	_, err = provider.FetchKlines(context.Background(), marketdata.KlineRequest{
		MarketID: "stockus", ExchangeID: "XHKG", SubjectID: "AAPL.XHKG", ProviderSymbol: "AAPL", Frequency: "5m", Limit: 10, RequestID: "r",
	})
	require.ErrorIs(t, err, marketdata.ErrUnsupportedSymbol)

	for _, badSymbol := range []string{"BRK$B", ".AAPL", "AAPL.", "BRK..B"} {
		_, err = provider.FetchKlines(context.Background(), marketdata.KlineRequest{
			MarketID: "stockus", ExchangeID: "XNYS", SubjectID: "BAD.XNYS", ProviderSymbol: badSymbol, Frequency: "5m", Limit: 10, RequestID: "r",
		})
		require.ErrorIs(t, err, marketdata.ErrUnsupportedSymbol, badSymbol)
	}

	for _, badUpstream := range []string{
		"BADJSON", "NOAMT", "UNORDERED",
		"HTMLBLOCK", "HTMLATTR", "WRONGCB", "NOSEMI", "NOPAREN", "UNCLOSEDCMT", "TRAILING",
	} {
		_, err = provider.FetchKlines(context.Background(), marketdata.KlineRequest{
			MarketID: "stockus", ExchangeID: "XNAS", SubjectID: badUpstream + ".XNAS", ProviderSymbol: badUpstream, Frequency: "5m", Limit: 10, RequestID: "r",
		})
		require.ErrorIs(t, err, marketdata.ErrProtocol, badUpstream)
		require.NotErrorIs(t, err, marketdata.ErrNoClosedBar, badUpstream)
	}
}
