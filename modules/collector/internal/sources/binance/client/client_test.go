package binance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatSymbol_HyphenatedSymbol_ShouldRemoveSeparator(t *testing.T) {
	assert.Equal(t, "BTCUSDT", FormatSymbol("BTC-USDT"))
}

func TestClient_SetSpotBaseURL_ValidURL_ShouldUpdateDomain(t *testing.T) {
	c := NewClient()
	require.NoError(t, c.SetSpotBaseURL("https://testnet.binance.vision"))
	assert.Equal(t, "testnet.binance.vision", c.SpotDomain())
}

func TestClient_SetSpotBaseURLs_PreservesConfiguredFallbackOrder(t *testing.T) {
	c := NewClient()
	require.NoError(t, c.SetSpotBaseURLs([]string{
		"https://data-api.binance.vision",
		"https://api-gcp.binance.com",
	}))

	assert.Equal(t, "data-api.binance.vision", c.SpotDomain())
	assert.Equal(t, []string{"data-api.binance.vision", "api-gcp.binance.com"}, c.SpotDomains())
}

func TestClient_SetSwapBaseURL_InvalidURL_ShouldReturnError(t *testing.T) {
	c := NewClient()
	err := c.SetSwapBaseURL("://bad")
	assert.Error(t, err)
}

func TestDomainFromBaseURL_EmptyString_ShouldReturnEmpty(t *testing.T) {
	host, err := domainFromBaseURL("")
	require.NoError(t, err)
	assert.Equal(t, "", host)
}

func TestDomainFromBaseURL_HostOnly_ShouldParseHost(t *testing.T) {
	host, err := domainFromBaseURL("api.example.com")
	require.NoError(t, err)
	assert.Equal(t, "api.example.com", host)
}

func TestCandleStick_UnmarshalJSON_ArrayPayload_ShouldParseFields(t *testing.T) {
	raw := []byte(`[1499040000000,"0.01634790","0.80000000","0.01575800","0.01577100","148976.11427815",1499644799999,"2434.19055334",308,"1756.87402397","28.46694368","0"]`)
	var candle CandleStick
	require.NoError(t, json.Unmarshal(raw, &candle))
	assert.Equal(t, int64(1499040000000), candle.OpenTime)
	assert.Equal(t, "0.01634790", candle.Open)
	assert.Equal(t, int64(308), candle.TradeCount)
	assert.Equal(t, "1756.87402397", candle.TakerBuyVolume)
	assert.Equal(t, "28.46694368", candle.TakerBuyQuoteVolume)

	kline, err := candle.ToKline()
	require.NoError(t, err)
	assert.InDelta(t, 1756.87402397, kline.TakerBuyVolume, 1e-12)
	assert.InDelta(t, 28.46694368, kline.TakerBuyQuoteVolume, 1e-12)
}

func TestCandleStick_UnmarshalJSON_InvalidPayload_ShouldReturnError(t *testing.T) {
	var candle CandleStick
	err := json.Unmarshal([]byte(`{"open":"1"}`), &candle)
	assert.Error(t, err)
}

func TestSymbolInfoRaw_ToSymbolInfo_ShouldMapTradingPair(t *testing.T) {
	raw := SymbolInfoRaw{
		Symbol:     "BTCUSDT",
		Status:     "TRADING",
		BaseAsset:  "BTC",
		QuoteAsset: "USDT",
		Filters: []FilterInfo{
			{FilterType: "LOT_SIZE", MinQty: "0.001", MaxQty: "1000", StepSize: "0.001"},
			{FilterType: "PRICE_FILTER", TickSize: "0.01"},
		},
	}
	info := raw.ToSymbolInfo()
	assert.Equal(t, "BTC-USDT", info.Symbol)
	assert.Equal(t, "active", info.Status)
	assert.Equal(t, "0.001", info.MinQty)
	assert.Equal(t, "0.01", info.TickSize)
}

func TestDecodeExchangeInfoStreamsOnlySelectedSymbolFields(t *testing.T) {
	payload := `{"timezone":"UTC","serverTime":1,"symbols":[` +
		`{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","orderTypes":["LIMIT","MARKET"],"permissions":["SPOT"],"permissionSets":[["SPOT","MARGIN","TRD_GRP_004"]],"filters":[{"filterType":"LOT_SIZE","minQty":"0.001","maxQty":"1000","stepSize":"0.001"}]},` +
		`{"symbol":"OLDUSDT","status":"BREAK","baseAsset":"OLD","quoteAsset":"USDT","orderTypes":["LIMIT"],"permissions":["SPOT"],"permissionSets":[["SPOT"]],"filters":[]}]}`

	total, symbols, err := decodeExchangeInfo(strings.NewReader(payload), func(raw *exchangeInfoSymbolRaw) bool {
		return raw.Status == "TRADING"
	})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, symbols, 1)
	assert.Equal(t, "BTC-USDT", symbols[0].Symbol)
	assert.Equal(t, "TRADING", symbols[0].TradingStatus)
	assert.Equal(t, "active", symbols[0].Status)
	assert.Equal(t, "0.001", symbols[0].MinQty)
}

// 永续 exchangeInfo 自 2026-12-18 起 permissionSets 为一维数组，解析不能失败；一维里带 PRE_MARKET 仍按盘前处理。
func TestDecodeExchangeInfoAcceptsFlatPermissionSets(t *testing.T) {
	payload := `{"symbols":[` +
		`{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","contractType":"PERPETUAL","pair":"BTCUSDT","permissionSets":["GRID","COPY","DCA","PSB"],"filters":[]},` +
		`{"symbol":"NEWUSDT","status":"TRADING","baseAsset":"NEW","quoteAsset":"USDT","contractType":"PERPETUAL","pair":"NEWUSDT","permissionSets":["PRE_MARKET"],"filters":[]},` +
		`{"symbol":"EMPTYUSDT","status":"TRADING","baseAsset":"EMPTY","quoteAsset":"USDT","contractType":"PERPETUAL","pair":"EMPTYUSDT","permissionSets":[],"filters":[]}]}`

	total, symbols, err := decodeExchangeInfo(strings.NewReader(payload), nil)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	require.Len(t, symbols, 3)
	assert.Equal(t, "TRADING", symbols[0].TradingStatus)
	assert.Equal(t, "PRE_MARKET", symbols[1].TradingStatus)
	assert.Equal(t, "TRADING", symbols[2].TradingStatus)
}

func TestSymbolInfoRaw_ToSymbolInfo_PreMarketPermissionSets(t *testing.T) {
	cases := []struct {
		name              string
		raw               SymbolInfoRaw
		wantStatus        string
		wantTradingStatus string
		wantPair          string
	}{
		{
			name: "普通正常交易现货不受影响",
			raw: SymbolInfoRaw{
				Symbol:         "BTCUSDT",
				Status:         "TRADING",
				BaseAsset:      "BTC",
				QuoteAsset:     "USDT",
				PermissionSets: [][]string{{"SPOT", "MARGIN", "TRD_GRP_004"}},
			},
			wantStatus:        "active",
			wantTradingStatus: "TRADING",
		},
		{
			name: "现货盘前交易标记为 PRE_MARKET 且 inactive",
			raw: SymbolInfoRaw{
				Symbol:         "NEWUSDT",
				Status:         "TRADING",
				BaseAsset:      "NEW",
				QuoteAsset:     "USDT",
				PermissionSets: [][]string{{"SPOT", "PRE_MARKET"}},
			},
			wantStatus:        "inactive",
			wantTradingStatus: "PRE_MARKET",
		},
		{
			name: "permissionSets 任一组包含 PRE_MARKET 均生效",
			raw: SymbolInfoRaw{
				Symbol:         "MULTIUSDT",
				Status:         "TRADING",
				BaseAsset:      "MULTI",
				QuoteAsset:     "USDT",
				PermissionSets: [][]string{{"SPOT", "TRD_GRP_004"}, {"TRD_GRP_005", "PRE_MARKET"}},
			},
			wantStatus:        "inactive",
			wantTradingStatus: "PRE_MARKET",
		},
		{
			name: "非 TRADING 状态保留原状态不被 PRE_MARKET 覆盖",
			raw: SymbolInfoRaw{
				Symbol:         "OLDUSDT",
				Status:         "BREAK",
				BaseAsset:      "OLD",
				QuoteAsset:     "USDT",
				PermissionSets: [][]string{{"SPOT", "PRE_MARKET"}},
			},
			wantStatus:        "inactive",
			wantTradingStatus: "BREAK",
		},
		{
			name: "永续合约无 permissionSets 不受影响",
			raw: SymbolInfoRaw{
				Symbol:       "BTCUSDT",
				Status:       "TRADING",
				BaseAsset:    "BTC",
				QuoteAsset:   "USDT",
				ContractType: "PERPETUAL",
				Pair:         "BTCUSDT",
			},
			wantStatus:        "active",
			wantTradingStatus: "TRADING",
			wantPair:          "BTCUSDT",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := tc.raw.ToSymbolInfo()
			require.NotNil(t, info)
			assert.Equal(t, tc.wantStatus, info.Status)
			assert.Equal(t, tc.wantTradingStatus, info.TradingStatus)
			assert.Equal(t, tc.wantPair, info.Pair)
		})
	}
}

func TestGetExchangeInfo_SpotPreMarketAndSwapUnaffected(t *testing.T) {
	spotPayload := `{"timezone":"UTC","serverTime":1,"symbols":[` +
		`{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","permissions":[],"permissionSets":[["SPOT","MARGIN","TRD_GRP_004"]],"filters":[]},` +
		`{"symbol":"PREUSDT","status":"TRADING","baseAsset":"PRE","quoteAsset":"USDT","permissions":[],"permissionSets":[["SPOT"],["PRE_MARKET","TRD_GRP_004"]],"filters":[]},` +
		`{"symbol":"HALTUSDT","status":"BREAK","baseAsset":"HALT","quoteAsset":"USDT","permissions":[],"permissionSets":[["SPOT","PRE_MARKET"]],"filters":[]}` +
		`]}`
	swapPayload := `{"timezone":"UTC","serverTime":1,"symbols":[` +
		`{"symbol":"BTCUSDT","pair":"BTCUSDT","contractType":"PERPETUAL","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","filters":[]},` +
		`{"symbol":"ETHUSDT_260925","pair":"ETHUSDT","contractType":"CURRENT_QUARTER","status":"TRADING","baseAsset":"ETH","quoteAsset":"USDT","filters":[]}` +
		`]}`

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case SpotExchangeInfoEndpoint:
			_, _ = w.Write([]byte(spotPayload))
		case SwapExchangeInfoEndpoint:
			_, _ = w.Write([]byte(swapPayload))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(httpclient.NewHTTPClient(server.Client()))
	domain := server.Listener.Addr().String()

	spotSymbols, err := NewSpotAPI(client).GetExchangeInfoWithDomain(context.Background(), domain)
	require.NoError(t, err)
	require.Len(t, spotSymbols, 3)
	assert.Equal(t, 1, countTrading(spotSymbols))
	assert.Equal(t, "TRADING", spotSymbols[0].TradingStatus)
	assert.Equal(t, "active", spotSymbols[0].Status)
	assert.Equal(t, "PRE_MARKET", spotSymbols[1].TradingStatus)
	assert.Equal(t, "inactive", spotSymbols[1].Status)
	assert.Equal(t, "BREAK", spotSymbols[2].TradingStatus)
	assert.Equal(t, "inactive", spotSymbols[2].Status)

	swapSymbols, err := NewSwapAPI(client).GetExchangeInfoWithDomain(context.Background(), domain)
	require.NoError(t, err)
	require.Len(t, swapSymbols, 1)
	assert.Equal(t, "BTC-USDT", swapSymbols[0].Symbol)
	assert.Equal(t, "TRADING", swapSymbols[0].TradingStatus)
	assert.Equal(t, "active", swapSymbols[0].Status)
	assert.Equal(t, "BTCUSDT", swapSymbols[0].Pair)
}

type streamingExchangeInfoReader struct {
	total     int
	index     int
	done      bool
	buf       []byte
	permGroup string
}

func newStreamingExchangeInfoReader(total, permsPerSymbol int) *streamingExchangeInfoReader {
	perms := make([]string, 0, permsPerSymbol)
	perms = append(perms, `"SPOT"`, `"MARGIN"`)
	for i := 0; i < permsPerSymbol-2; i++ {
		perms = append(perms, fmt.Sprintf(`"TRD_GRP_%03d"`, i+4))
	}
	return &streamingExchangeInfoReader{
		total:     total,
		buf:       []byte(`{"timezone":"UTC","serverTime":1,"symbols":[`),
		permGroup: strings.Join(perms, ","),
	}
}

func (r *streamingExchangeInfoReader) Read(p []byte) (int, error) {
	if len(r.buf) == 0 {
		if r.done {
			return 0, io.EOF
		}
		if r.index < r.total {
			var b strings.Builder
			if r.index > 0 {
				b.WriteByte(',')
			}
			extra := ""
			if r.index%500 == 0 {
				extra = `,"PRE_MARKET"`
			}
			fmt.Fprintf(&b, `{"symbol":"SYM%04dUSDT","status":"TRADING","baseAsset":"SYM%04d","quoteAsset":"USDT","filters":[{"filterType":"LOT_SIZE","minQty":"0.001","maxQty":"1000","stepSize":"0.001"}],"permissionSets":[[%s%s]]}`,
				r.index, r.index, r.permGroup, extra)
			r.buf = []byte(b.String())
			r.index++
		} else {
			r.buf = []byte(`]}`)
			r.done = true
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// 线上现货 exchangeInfo 每个交易对的 permissionSets 含两百余个 TRD_GRP_* 字符串；
// 流式解码后不得把这些字符串保留在 SymbolInfo 里，避免 64MB SCF 内存退化。
func TestDecodeExchangeInfoDoesNotRetainPermissionSetsInMemory(t *testing.T) {
	const symbolCount = 2000
	const permsPerSymbol = 220

	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	reader := newStreamingExchangeInfoReader(symbolCount, permsPerSymbol)
	total, symbols, err := decodeExchangeInfo(reader, func(*exchangeInfoSymbolRaw) bool { return true })
	require.NoError(t, err)
	require.Equal(t, symbolCount, total)
	require.Len(t, symbols, symbolCount)

	preMarketCount := 0
	for _, s := range symbols {
		if s.TradingStatus == tradingStatusPreMarket {
			assert.Equal(t, "inactive", s.Status)
			preMarketCount++
		}
	}
	assert.Equal(t, 4, preMarketCount)
	assert.Equal(t, symbolCount-4, countTrading(symbols))

	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(symbols)

	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	assert.Less(t, retained, int64(4<<20), "retained heap=%d bytes; PermissionSets must not be retained on SymbolInfo", retained)
}

func TestClient_DefaultDomains_ShouldUseBinanceHosts(t *testing.T) {
	c := NewClient()
	assert.Equal(t, SpotDomain, c.SpotDomain())
	assert.Equal(t, SwapDomain, c.SwapDomain())
}
