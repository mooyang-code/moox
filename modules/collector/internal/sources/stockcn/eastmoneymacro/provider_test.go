package eastmoneymacro

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

//go:embed testdata/sample.json
var sampleJSON []byte

func utcDay(y, m, d int) time.Time {
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
}

// shSubjects 是一批普通的沪深标的：PrepareBatch 据此判断这一批用不用得上本来源。
var shSubjects = []string{"600519.XSHG"}

func TestFetchFieldsEffectiveDateBoundariesAndSingleFetchCache(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		require.Equal(t, "/api/data/v1/get", r.URL.Path)
		require.Equal(t, "RPT_ECONOMY_CURRENCY_SUPPLY", r.URL.Query().Get("reportName"))
		require.Equal(t, "500", r.URL.Query().Get("pageSize"))
		require.Contains(t, r.Header.Get("Referer"), "eastmoney.com")
		_, _ = w.Write(sampleJSON)
	}))
	defer server.Close()

	provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	require.NoError(t, provider.Descriptor().Validate())
	specs := provider.FieldSpecs()
	require.Len(t, specs, 7)
	for _, spec := range specs {
		require.Equal(t, marketdata.GroupMacro, spec.Group)
		require.Equal(t, "prev", spec.Fill)
		require.Equal(t, []string{"1d"}, spec.Frequencies)
	}
	require.Equal(t, marketdata.FieldTypeInt, specs[0].Type)
	require.Equal(t, FieldMoneyReportMonth, specs[0].ID)

	// 全市场数据由管线在批次开始时取一次；之后并发多只标的只读这一份，不再发请求
	subjects := []string{"600519.XSHG", "000001.XSHE", "300750.XSHE"}
	provider.PrepareBatch(context.Background(), subjects)
	results := make([]map[time.Time]map[string]marketdata.FieldValue, len(subjects))
	var wg sync.WaitGroup
	for i, subject := range subjects {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			got, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
				SubjectID: id,
				Frequency: "1d",
				Start:     utcDay(2026, 11, 14),
				End:       utcDay(2026, 11, 18),
			})
			require.NoError(t, err)
			results[idx] = got
		}(i, subject)
	}
	wg.Wait()
	require.Equal(t, int32(1), hits.Load(), "同一实例多标的并发只能请求 1 次接口")

	// 1. 次月 15 日仍沿用上期（2026-09），16 日切换本期（2026-10）
	day15 := results[0][utcDay(2026, 11, 15)]
	require.Equal(t, int64(202609), day15[FieldMoneyReportMonth].Int)
	require.Equal(t, 3562100.25, day15[FieldM2Supply].Double)
	require.Equal(t, 6.8, day15[FieldM2YoY].Double)
	require.Equal(t, 1152000.10, day15[FieldM1Supply].Double)
	require.Equal(t, 3.9, day15[FieldM1YoY].Double)
	// 2026-09 样本中 FREE_CASH 为 null、FREE_CASH_SAME 为 "-"，应跳过这两个字段
	_, hasM0 := day15[FieldM0Supply]
	_, hasM0YoY := day15[FieldM0YoY]
	require.False(t, hasM0)
	require.False(t, hasM0YoY)

	day16 := results[0][utcDay(2026, 11, 16)]
	require.Len(t, day16, 7)
	require.Equal(t, int64(202610), day16[FieldMoneyReportMonth].Int)
	require.Equal(t, 3590550.61, day16[FieldM2Supply].Double)
	require.Equal(t, 7.1, day16[FieldM2YoY].Double)
	require.Equal(t, 1168959.97, day16[FieldM1Supply].Double)
	require.Equal(t, 4.4, day16[FieldM1YoY].Double)
	require.Equal(t, 149971.13, day16[FieldM0Supply].Double)
	require.Equal(t, 10.7, day16[FieldM0YoY].Double)

	// 修改返回的 map 不得污染缓存
	day16[FieldM2YoY] = marketdata.DoubleField(0)
	require.Equal(t, 7.1, results[1][utcDay(2026, 11, 16)][FieldM2YoY].Double)

	// 2. 跨年边界：2025-12 自 2026-01-16 起生效，2026-01-15 仍为 2025-11
	yearRoll, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     utcDay(2026, 1, 15),
		End:       utcDay(2026, 1, 17),
	})
	require.NoError(t, err)
	require.Equal(t, int64(202511), yearRoll[utcDay(2026, 1, 15)][FieldMoneyReportMonth].Int)
	require.Equal(t, int64(202512), yearRoll[utcDay(2026, 1, 16)][FieldMoneyReportMonth].Int)

	// 3. 早于首期生效日（2008-02-16）留空不报错，2008-02-16 当日起生效
	early, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     utcDay(2008, 2, 14),
		End:       utcDay(2008, 2, 17),
	})
	require.NoError(t, err)
	require.NotContains(t, early, utcDay(2008, 2, 14))
	require.NotContains(t, early, utcDay(2008, 2, 15))
	require.Equal(t, int64(200801), early[utcDay(2008, 2, 16)][FieldMoneyReportMonth].Int)

	// 全部早于首期生效日时返回 nil, nil
	beforeAll, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     utcDay(2008, 1, 1),
		End:       utcDay(2008, 2, 16),
	})
	require.NoError(t, err)
	require.Nil(t, beforeAll)
	require.Equal(t, int32(1), hits.Load())
}

// 北交所标的不请求、不出值；批次开始取数被取消时，这一批这些字段整批取不到。
func TestFetchFieldsBJAndCanceledBatch(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(sampleJSON)
	}))
	defer server.Close()

	bjRequest := marketdata.FieldRequest{
		SubjectID: "830799.XBSE",
		Frequency: "1d",
		Start:     utcDay(2026, 11, 16),
		End:       utcDay(2026, 11, 17),
	}
	shRequest := marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     utcDay(2026, 11, 16),
		End:       utcDay(2026, 11, 17),
	}

	// 整批都是北交所：一次 HTTP 请求都不发（补采一块只有一只标的，否则每块都白取一次全市场数据）。
	bjBatch := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	bjBatch.PrepareBatch(context.Background(), []string{"830799.XBSE"})
	require.Equal(t, int32(0), hits.Load(), "整批没有沪深标的就不该请求")
	bj, err := bjBatch.FetchFields(context.Background(), bjRequest)
	require.NoError(t, err)
	require.Nil(t, bj)
	require.Equal(t, int32(0), hits.Load())

	// 批次开始取数失败：沪深标的报错，本来就该留空的北交所标的仍然不报错。
	canceledBatch := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	canceledBatch.PrepareBatch(canceled, shSubjects)
	_, err = canceledBatch.FetchFields(context.Background(), shRequest)
	require.Error(t, err)
	bj, err = canceledBatch.FetchFields(context.Background(), bjRequest)
	require.NoError(t, err, "北交所标的本来就没有值，不能因为预取失败被判成取数失败")
	require.Nil(t, bj)

	provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	provider.PrepareBatch(context.Background(), shSubjects)
	hitsAfterPrepare := hits.Load()

	// 北交所标的直接留空且不请求 HTTP
	bj, err = provider.FetchFields(context.Background(), bjRequest)
	require.NoError(t, err)
	require.Nil(t, bj)

	got, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "000001.XSHE",
		Frequency: "1d",
		Start:     utcDay(2026, 11, 16),
		End:       utcDay(2026, 11, 17),
	})
	require.NoError(t, err)
	require.Equal(t, int64(202610), got[utcDay(2026, 11, 16)][FieldMoneyReportMonth].Int)
	require.Equal(t, hitsAfterPrepare, hits.Load(), "取各标的的字段不再发请求")
}

func TestFetchFieldsStructuralErrors(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{name: "404", status: http.StatusNotFound, body: "", wantErr: marketdata.ErrHTTPStatus},
		{name: "500", status: http.StatusInternalServerError, body: "err", wantErr: marketdata.ErrHTTPStatus},
		{name: "bad json", status: http.StatusOK, body: "{bad", wantErr: marketdata.ErrProtocol},
		{name: "success false", status: http.StatusOK, body: `{"success":false,"message":"denied"}`, wantErr: marketdata.ErrProtocol},
		{name: "nil result", status: http.StatusOK, body: `{"success":true,"result":null}`, wantErr: marketdata.ErrProtocol},
		{name: "empty data", status: http.StatusOK, body: `{"success":true,"result":{"pages":1,"data":[]}}`, wantErr: marketdata.ErrProtocol},
		{name: "multi pages truncated", status: http.StatusOK, body: `{"success":true,"result":{"pages":2,"data":[{"REPORT_DATE":"2026-10-01 00:00:00","BASIC_CURRENCY":3590550.61}]}}`, wantErr: marketdata.ErrProtocol},
		{name: "bad date", status: http.StatusOK, body: `{"success":true,"result":{"pages":1,"data":[{"REPORT_DATE":"202610","BASIC_CURRENCY":1}]}}`, wantErr: marketdata.ErrProtocol},
		{name: "bad date suffix", status: http.StatusOK, body: `{"success":true,"result":{"pages":1,"data":[{"REPORT_DATE":"2026-10-01xyz","BASIC_CURRENCY":1}]}}`, wantErr: marketdata.ErrProtocol},
		{name: "all null values", status: http.StatusOK, body: `{"success":true,"result":{"pages":1,"data":[{"REPORT_DATE":"2026-10-01 00:00:00","BASIC_CURRENCY":null,"CURRENCY":"-"}]}}`, wantErr: marketdata.ErrProtocol},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
			provider.PrepareBatch(context.Background(), shSubjects)
			// 批次开始时就取不到，这一批后面每只标的都直接报错，不再重复请求。
			for range 2 {
				_, fetchErr := provider.FetchFields(context.Background(), marketdata.FieldRequest{
					SubjectID: "600519.XSHG",
					Frequency: "1d",
					Start:     utcDay(2026, 11, 16),
					End:       utcDay(2026, 11, 17),
				})
				require.True(t, errors.Is(fetchErr, tc.wantErr), "got=%v want=%v", fetchErr, tc.wantErr)
			}
			require.Equal(t, int32(1), hits.Load(), "一个批次只请求一次")
		})
	}
}

func TestFetchFieldsSkipsUnpublishedPlaceholderMonth(t *testing.T) {
	// 新月份（2026-11）全 null/"-" 占位行与已公布上月（2026-10）共存：应跳过占位行，2026-12-16 仍沿用 2026-10 数值。
	body := `{"success":true,"result":{"pages":1,"data":[{"REPORT_DATE":"2026-11-01 00:00:00","BASIC_CURRENCY":null,"BASIC_CURRENCY_SAME":"-","CURRENCY":null,"CURRENCY_SAME":"-","FREE_CASH":null,"FREE_CASH_SAME":"-"},{"REPORT_DATE":"2026-10-01 00:00:00","BASIC_CURRENCY":3590550.61,"BASIC_CURRENCY_SAME":7.1,"CURRENCY":1168959.97,"CURRENCY_SAME":4.4,"FREE_CASH":149971.13,"FREE_CASH_SAME":10.7}]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	provider.PrepareBatch(context.Background(), shSubjects)
	got, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     utcDay(2026, 12, 16),
		End:       utcDay(2026, 12, 17),
	})
	require.NoError(t, err)
	row := got[utcDay(2026, 12, 16)]
	require.Equal(t, int64(202610), row[FieldMoneyReportMonth].Int)
	require.Equal(t, 7.1, row[FieldM2YoY].Double)
}
