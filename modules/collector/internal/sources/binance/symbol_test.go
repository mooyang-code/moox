package binance

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	_ "github.com/mooyang-code/moox/modules/collector/internal/markets/crypto"
	"github.com/mooyang-code/moox/modules/collector/internal/sources"
	binanceapi "github.com/mooyang-code/moox/modules/collector/internal/sources/binance/client"
	"github.com/mooyang-code/moox/modules/collector/internal/subjectsync"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

func TestFetchSymbolsFallsBackToNextSpotEndpoint(t *testing.T) {
	var hosts []string
	client := binanceapi.NewClient()
	require.NoError(t, client.SetSpotBaseURLs([]string{"https://first.invalid", "https://second.invalid"}))
	client.HTTPClient = httpclient.NewHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hosts = append(hosts, req.URL.Host)
			if req.URL.Host == "first.invalid" {
				return nil, errors.New("first endpoint unavailable")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"timezone":"UTC","serverTime":1,"symbols":[{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","filters":[]}]}`)),
			}, nil
		}),
	})
	collector := &SymbolCollector{client: client, spotAPI: binanceapi.NewSpotAPI(client)}

	symbols, err := collector.fetchSymbols(context.Background(), &sources.CollectParams{InstType: InstTypeSPOT})
	require.NoError(t, err)
	require.Len(t, symbols, 1)
	require.Equal(t, "BTC-USDT", symbols[0].Symbol)
	require.Equal(t, []string{"first.invalid", "second.invalid"}, hosts)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type testInstrumentLister struct {
	adapter *MarketDataAdapter
}

func (l testInstrumentLister) List(ctx context.Context) ([]marketdata.Instrument, error) {
	snapshot, err := l.adapter.FetchInstrumentSnapshot(ctx, marketdata.InstrumentRequest{
		MarketID:   "crypto",
		ExchangeID: "binance",
		SnapshotAt: time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC),
	})
	if err != nil {
		return nil, err
	}
	return snapshot.Instruments, nil
}

type testTagStore struct {
	tags    []*storagepb.Tag
	applied map[string][]string
}

func (*testTagStore) UpdateSubjectAttributes(context.Context, string, []*storagepb.SubjectAttributes) (int, int, error) {
	return 0, 0, nil
}

func (s *testTagStore) ListTags(context.Context) ([]*storagepb.Tag, error) { return s.tags, nil }

func (s *testTagStore) ApplyTagSnapshot(_ context.Context, _, tagID string, items []*storagepb.TagSnapshotItem) error {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.GetSubjectId())
	}
	s.applied[tagID] = ids
	return nil
}

func (*testTagStore) ListTagMembers(context.Context, string, string, string) ([]*storagepb.TagMember, error) {
	return nil, nil
}

type testRunStore struct{}

func (testRunStore) List(context.Context, string) ([]domain.TagSyncRun, error) { return nil, nil }
func (testRunStore) Record(context.Context, domain.TagSyncRun) error           { return nil }

func TestSpotPreMarketSymbolExcludedFromTradableTagAndSwapUnaffected(t *testing.T) {
	spotPayload := `{"timezone":"UTC","serverTime":1,"symbols":[` +
		`{"symbol":"BTCUSDT","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","permissions":[],"permissionSets":[["SPOT","MARGIN","TRD_GRP_004"]],"filters":[]},` +
		`{"symbol":"NEWUSDT","status":"TRADING","baseAsset":"NEW","quoteAsset":"USDT","permissions":[],"permissionSets":[["SPOT","PRE_MARKET"]],"filters":[]},` +
		`{"symbol":"MULTIUSDT","status":"TRADING","baseAsset":"MULTI","quoteAsset":"USDT","permissions":[],"permissionSets":[["SPOT"],["TRD_GRP_005","PRE_MARKET"]],"filters":[]},` +
		`{"symbol":"OLDUSDT","status":"BREAK","baseAsset":"OLD","quoteAsset":"USDT","permissions":[],"permissionSets":[["SPOT","PRE_MARKET"]],"filters":[]}` +
		`]}`
	swapPayload := `{"timezone":"UTC","serverTime":1,"symbols":[` +
		`{"symbol":"BTCUSDT","pair":"BTCUSDT","contractType":"PERPETUAL","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","filters":[]},` +
		`{"symbol":"ANUUUSDT","pair":"ANUUUSDT","contractType":"TRADIFI_PERPETUAL","status":"TRADING","baseAsset":"ANUU","quoteAsset":"USDT","filters":[]},` +
		`{"symbol":"BTCUSDT_270326","pair":"BTCUSDT","contractType":"CURRENT_QUARTER","status":"TRADING","baseAsset":"BTC","quoteAsset":"USDT","filters":[]}` +
		`]}`

	client := binanceapi.NewClient(httpclient.NewHTTPClient(&http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := spotPayload
			if req.URL.Path == binanceapi.SwapExchangeInfoEndpoint {
				body = swapPayload
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}),
	}))
	require.NoError(t, client.SetSpotBaseURL("https://spot.invalid"))
	require.NoError(t, client.SetSwapBaseURL("https://swap.invalid"))

	spotAdapter := NewMarketDataAdapter(AdapterConfig{
		InstrumentType:  marketdata.InstrumentSpot,
		SymbolCollector: NewSymbolCollector(client),
	})
	swapAdapter := NewMarketDataAdapter(AdapterConfig{
		InstrumentType:  marketdata.InstrumentSwap,
		SymbolCollector: NewSymbolCollector(client),
	})

	snapshotAt := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	spotSnapshot, err := spotAdapter.FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{
		MarketID:   "crypto",
		ExchangeID: "binance",
		SnapshotAt: snapshotAt,
	})
	require.NoError(t, err)
	byID := make(map[string]marketdata.Instrument, len(spotSnapshot.Instruments))
	for _, item := range spotSnapshot.Instruments {
		byID[item.SubjectID] = item
	}
	require.Equal(t, "TRADING", byID["BTC-USDT"].TradingStatus)
	require.Equal(t, "active", byID["BTC-USDT"].Status)
	require.Equal(t, "PRE_MARKET", byID["NEW-USDT"].TradingStatus)
	require.Equal(t, "inactive", byID["NEW-USDT"].Status)
	require.Equal(t, "PRE_MARKET", byID["MULTI-USDT"].TradingStatus)
	require.Equal(t, "inactive", byID["MULTI-USDT"].Status)
	require.Equal(t, "BREAK", byID["OLD-USDT"].TradingStatus)
	require.Equal(t, "inactive", byID["OLD-USDT"].Status)

	swapSnapshot, err := swapAdapter.FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{
		MarketID:   "crypto",
		ExchangeID: "binance",
		SnapshotAt: snapshotAt,
	})
	require.NoError(t, err)
	require.Len(t, swapSnapshot.Instruments, 2, "普通永续与股票类永续都在快照里，季度合约不在")
	require.False(t, swapSnapshot.Instruments[0].TradFi)
	require.True(t, swapSnapshot.Instruments[1].TradFi)
	require.Equal(t, "ANUUUSDT_TRADIFI", swapSnapshot.Instruments[1].Pair, "推送按它订阅股票类永续自己的流")
	require.Equal(t, "TRADING", swapSnapshot.Instruments[0].TradingStatus)
	require.Equal(t, "active", swapSnapshot.Instruments[0].Status)
	require.Equal(t, "BTCUSDT", swapSnapshot.Instruments[0].Pair)

	// 验证经 subjectsync.TagRunner.keepTradable 后，PRE_MARKET 现货标的不会进入可交易标签，永续不受影响。
	for _, keepHalted := range []bool{false, true} {
		store := &testTagStore{
			tags: []*storagepb.Tag{
				{
					SpaceId: "crypto",
					TagId:   "binance_spot",
					Mode:    "auto",
					Attributes: map[string]string{
						"sync.source": "binance",
						"market_type": "spot",
					},
				},
				{
					SpaceId: "crypto",
					TagId:   "binance_swap",
					Mode:    "auto",
					Attributes: map[string]string{
						"sync.source": "binance",
						"market_type": "swap",
					},
				},
			},
			applied: map[string][]string{},
		}
		runner := &subjectsync.TagRunner{
			Store: store,
			Runs:  testRunStore{},
			Listers: subjectsync.Listers{
				{MarketID: "crypto", Source: "binance", InstrumentType: "spot"}: testInstrumentLister{adapter: spotAdapter},
				{MarketID: "crypto", Source: "binance", InstrumentType: "swap"}: testInstrumentLister{adapter: swapAdapter},
			},
			FetchTimeout:      time.Second,
			KeepHaltedMembers: keepHalted,
			RetryDelays:       []time.Duration{},
		}
		results, syncErr := runner.SyncTags(context.Background(), subjectsync.Filter{SpaceID: "crypto"})
		require.NoError(t, syncErr)
		require.Len(t, results, 2)
		for _, res := range results {
			require.Equal(t, subjectsync.StatusSuccess, res.Status, "tag %s failed: %s", res.TagID, res.Message)
		}
		require.Equal(t, []string{"BTC-USDT"}, store.applied["binance_spot"], "PRE_MARKET 现货交易对不得进入正常交易标签 (keepHalted=%v)", keepHalted)
		require.Equal(t, []string{"BTC-USDT"}, store.applied["binance_swap"], "永续合约不受影响 (keepHalted=%v)", keepHalted)
	}
}
