package marketwiring

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/model"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/binance"
	binanceapi "github.com/mooyang-code/moox/modules/collector/internal/sources/binance/client"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

type capturedStorage struct {
	rows      []*storagepb.Row
	committed []*storagepb.TimeSeriesBatchRow
}

func (s *capturedStorage) UpsertFields(_ context.Context, rows []*storagepb.Row) error {
	s.rows = append(s.rows, rows...)
	return nil
}

func (s *capturedStorage) CommitTimeSeriesBatch(_ context.Context, _ *storagepb.DatasetPeriodExpectation, rows []*storagepb.TimeSeriesBatchRow) error {
	s.committed = append(s.committed, rows...)
	for _, row := range rows {
		s.rows = append(s.rows, row.GetRow())
	}
	return nil
}

func TestComposedHandlerUsesProductEndpointAndPersistsSource(t *testing.T) {
	for _, product := range []string{"spot", "swap"} {
		for _, frequency := range []string{"1m", "1h"} {
			{
				t.Run(product+"/"+frequency, func(t *testing.T) {
					now := time.Now().UTC().Truncate(time.Hour)
					start := now.Add(-time.Hour)
					barDuration := time.Minute
					if frequency == "1h" {
						barDuration = time.Hour
					}
					expectedPath := "/api/v3/klines"
					if product == "swap" {
						expectedPath = "/fapi/v1/klines"
					}
					requests := make(chan string, 4)
					server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						requests <- r.URL.Path + "?" + r.URL.Query().Get("interval") + "&" + r.URL.Query().Get("symbol")
						_, _ = fmt.Fprintf(w, `[[%d,"100","110","90","105","12",%d,"1234",10,"0","0","0"]]`, start.UnixMilli(), start.Add(barDuration-time.Millisecond).UnixMilli())
					}))
					t.Cleanup(server.Close)
					client := binanceapi.NewClient()
					client.HTTPClient = httpclient.NewHTTPClient(server.Client())
					require.NoError(t, client.SetSpotBaseURL(server.URL))
					require.NoError(t, client.SetSwapBaseURL(server.URL))
					adapter := binance.NewMarketDataAdapter(binance.AdapterConfig{InstrumentType: marketdata.InstrumentType(product), KlineCollector: binance.NewKlineCollector(client), Now: func() time.Time { return now }})
					registry := marketdata.NewRegistry()
					require.NoError(t, registry.Register(adapter))
					router, err := marketdata.NewRouter(registry, 2, nil, nil)
					require.NoError(t, err)
					storage := &capturedStorage{}
					h := NewHandler()
					h.Now = func() time.Time { return now }
					h.NewStorage = func() (marketfetch.Storage, error) { return storage, nil }
					// Replace only the network-bound registry. Production factory
					// selection, pipeline configuration, handler and writes remain real.
					h.NewKlinePipeline = func(s marketfetch.Storage, market string, instrument marketdata.InstrumentType, frequency, provider string, limits *marketfetch.FeedLimits, backfill bool) (*marketfetch.KlinePipeline, error) {
						pipeline, err := NewKlinePipeline(s, market, instrument, frequency, provider, limits, backfill)
						if err == nil {
							pipeline.Router = router
						}
						return pipeline, err
					}
					t.Setenv("MOOX_SPACE_ID", "crypto")
					subject := "BTC-USDT"
					var response *model.Response
					{
						targetTime := start.Format(time.RFC3339)
						req := marketfetch.Request{
							BatchID: "batch", BatchKind: domain.BatchKindRealtime, RequirePeriodCommit: true, SpaceID: "crypto", MarketID: "crypto", InstrumentType: product, DatasetID: "bars", Frequency: frequency, Provider: "binance", SourceID: product + "_http", MarketType: product, RequestID: "request",
							Items:   []domain.CollectionItem{{InstanceID: "i1", SubjectID: subject, Provider: "binance", SourceID: product + "_http", MarketType: product, DataType: "kline", DatasetID: "bars", Frequency: frequency, TargetDataTime: targetTime, BarLimit: 1}},
							Targets: []domain.WriteTarget{{ID: "t1", SpaceID: "crypto", InstanceID: "i1", TaskID: "task-1", DatasetID: "bars", Frequency: frequency, TargetDataTime: targetTime, SeriesIndex: 0, SeriesHash: "h", ExpectedCount: 1}},
						}
						encoded, marshalErr := json.Marshal(req)
						require.NoError(t, marshalErr)
						var data map[string]interface{}
						require.NoError(t, json.Unmarshal(encoded, &data))
						response, err = h.HandleWithFunctionName(context.Background(), model.CloudFunctionEvent{Action: model.EventActionMarketFetch, Data: data}, "function")
					}
					require.NoError(t, err)
					require.True(t, response.Success, "%+v", response)
					require.Len(t, storage.rows, 1, "%+v", response)
					require.Equal(t, expectedPath+"?"+strings.ToLower(frequency)+"&BTCUSDT", <-requests)
					fields := map[string]*storagepb.TypedValue{}
					for _, field := range storage.rows[0].GetFields() {
						fields[field.GetFieldId()] = field.GetValue()
					}
					require.Equal(t, product+"_http", fields["source_id"].GetStringValue())
				})
			}
		}
	}
}

func TestCompositionRejectsUnknownSources(t *testing.T) {
	_, err := NewKlinePipeline(timerHandlerStorage{}, "crypto", marketdata.InstrumentSwap, "1m", "unknown", nil, false)
	require.Error(t, err)
	_, err = ResolveSymbol("unknown", "crypto", "swap", "BTC-USDT-SWAP")
	require.Error(t, err)
}
