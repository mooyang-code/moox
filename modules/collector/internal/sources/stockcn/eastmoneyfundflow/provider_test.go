package eastmoneyfundflow

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestFetchFieldsParsesSampleOncePerBatchAndIsolatesMaps(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		require.Equal(t, "/api/qt/stock/fflow/daykline/get", r.URL.Path)
		require.Equal(t, "1.000001", r.URL.Query().Get("secid"))
		require.Equal(t, "0.399001", r.URL.Query().Get("secid2"))
		require.Equal(t, "101", r.URL.Query().Get("klt"))
		require.Equal(t, "0", r.URL.Query().Get("lmt"))
		require.Contains(t, r.Header.Get("Referer"), "eastmoney.com")
		require.NotEmpty(t, r.Header.Get("User-Agent"))
		_, _ = w.Write(sampleJSON)
	}))
	defer server.Close()

	provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	require.NoError(t, provider.Descriptor().Validate())
	require.Len(t, provider.FieldSpecs(), 10)
	for _, spec := range provider.FieldSpecs() {
		require.Equal(t, marketdata.GroupMarketFlow, spec.Group)
		require.Equal(t, marketdata.FieldTypeDouble, spec.Type)
		require.Equal(t, "prev", spec.Fill)
		require.Equal(t, []string{"1d"}, spec.Frequencies)
	}

	// 全市场数据由管线在批次开始时取一次；之后并发多只沪深股票只读这一份，一个批次仅 1 次 HTTP
	subjects := []string{"600519.XSHG", "000001.XSHE", "300750.XSHE", "688981.XSHG"}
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
				Start:     utcDay(2026, 6, 5),
				End:       utcDay(2026, 12, 1),
			})
			require.NoError(t, err)
			results[idx] = got
		}(i, subject)
	}
	wg.Wait()
	require.Equal(t, int32(1), hits.Load(), "一个批次只能请求 1 次东财接口")

	day1 := utcDay(2026, 6, 5)
	row1 := results[0][day1]
	require.Len(t, row1, 10)
	require.Equal(t, -94891401216.0, row1[FieldMainNetInflow].Double)
	require.Equal(t, 68914348032.0, row1[FieldRetailNetInflow].Double)
	require.Equal(t, 25977057280.0, row1[FieldMidNetInflow].Double)
	require.Equal(t, -36203405312.0, row1[FieldLargeNetInflow].Double)
	require.Equal(t, -58687995904.0, row1[FieldSuperLargeNetInflow].Double)
	require.InDelta(t, row1[FieldLargeNetInflow].Double+row1[FieldSuperLargeNetInflow].Double, row1[FieldMainNetInflow].Double, 1e-6)
	require.Equal(t, -3.09, row1[FieldMainNetInflowRatio].Double)
	require.Equal(t, 2.25, row1[FieldRetailNetInflowRatio].Double)
	require.Equal(t, 0.85, row1[FieldMidNetInflowRatio].Double)
	require.Equal(t, -1.18, row1[FieldLargeNetInflowRatio].Double)
	require.Equal(t, -1.91, row1[FieldSuperLargeNetInflowRatio].Double)
	require.InDelta(t, row1[FieldLargeNetInflowRatio].Double+row1[FieldSuperLargeNetInflowRatio].Double, row1[FieldMainNetInflowRatio].Double, 1e-9)

	// 第 3 行中单金额为 "-"、中单占比为 "NaN"，仅跳过这两个字段，其余 8 个字段正常输出
	row3 := results[0][utcDay(2026, 11, 30)]
	require.Len(t, row3, 8)
	_, hasMid := row3[FieldMidNetInflow]
	_, hasMidRatio := row3[FieldMidNetInflowRatio]
	require.False(t, hasMid)
	require.False(t, hasMidRatio)
	require.Equal(t, 8500000000.0, row3[FieldMainNetInflow].Double)

	// 修改返回的 map 不得污染缓存及其他标的
	row1[FieldMainNetInflow] = marketdata.DoubleField(0)
	require.Equal(t, -94891401216.0, results[1][day1][FieldMainNetInflow].Double)
}

func TestFetchFieldsBoundaryAndNotUpdatedSemantics(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(sampleJSON)
	}))
	defer server.Close()

	provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})

	// 1. 北交所标的直接留空且不发 HTTP
	got, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "830799.XBSE",
		Frequency: "1d",
		Start:     utcDay(2026, 11, 27),
		End:       utcDay(2026, 12, 1),
	})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, int32(0), hits.Load())

	// 2. 纯非交易日区间（周末 2026-11-28 ~ 2026-11-29 / 国庆假期 2026-10-01 ~ 2026-10-07）留空不报错且不发 HTTP
	for _, rng := range [][2]time.Time{
		{utcDay(2026, 11, 28), utcDay(2026, 11, 30)},
		{utcDay(2026, 10, 1), utcDay(2026, 10, 8)},
	} {
		got, err = provider.FetchFields(context.Background(), marketdata.FieldRequest{
			SubjectID: "600519.XSHG",
			Frequency: "1d",
			Start:     rng[0],
			End:       rng[1],
		})
		require.NoError(t, err)
		require.Nil(t, got)
	}
	require.Equal(t, int32(0), hits.Load())

	provider.PrepareBatch(context.Background(), shSubjects)
	require.Equal(t, int32(1), hits.Load())

	// 3. 早于约 120 个交易日历史窗口的区间留空不报错
	got, err = provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     utcDay(2024, 1, 2),
		End:       utcDay(2024, 1, 10),
	})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, int32(1), hits.Load(), "取各标的的字段不再发请求")

	// 4. 请求区间内最后交易日（2026-12-01 周二）晚于接口 latestDay（2026-11-30）：
	// 单日与多日补采均返回普通错误，且严禁包 ErrNoClosedBar。
	for _, start := range []time.Time{utcDay(2026, 12, 1), utcDay(2026, 11, 26)} {
		_, err = provider.FetchFields(context.Background(), marketdata.FieldRequest{
			SubjectID: "600519.XSHG",
			Frequency: "1d",
			Start:     start,
			End:       utcDay(2026, 12, 2),
		})
		require.Error(t, err)
		require.False(t, errors.Is(err, marketdata.ErrNoClosedBar), "数据未更新严禁包装 ErrNoClosedBar")
		require.NotContains(t, strings.ToLower(err.Error()), marketdata.ErrNoClosedBar.Error(), "报错文案不得命中 backfill 的 no closed bar 子串判定")
		require.Contains(t, err.Error(), "2026-11-30")
		require.Contains(t, err.Error(), "2026-12-01")
	}
}

func TestFetchFieldsPlaceholderLatestRowStillTreatedAsNotUpdated(t *testing.T) {
	// 前一日有效，最新交易日（2026-12-01）只给了全 "-" 占位行：latestDay 不得推进到占位行日期，请求最新日应报“尚未更新”普通错误。
	body := `{"data":{"code":"000001","klines":["2026-11-30,8500000000.0,-6000000000.0,-2500000000.0,3200000000.0,5300000000.0,0.42,-0.30,-0.12,0.16,0.26,4010.0,0.5,15200.0,0.6","2026-12-01,-,-,-,-,-,-,-,-,-,-,4010.0,0.0,15200.0,0.0"]}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	provider.PrepareBatch(context.Background(), shSubjects)
	_, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     utcDay(2026, 12, 1),
		End:       utcDay(2026, 12, 2),
	})
	require.Error(t, err)
	require.False(t, errors.Is(err, marketdata.ErrNoClosedBar))
	require.NotContains(t, strings.ToLower(err.Error()), marketdata.ErrNoClosedBar.Error())
	require.Contains(t, err.Error(), "2026-11-30")
	require.Contains(t, err.Error(), "2026-12-01")
}

func TestLastCNTradingDayOutsideEmbeddedCalendarBounds(t *testing.T) {
	// 早于内嵌日历覆盖起点（1989 年）忽略不报错
	_, found, err := lastCNTradingDay([]time.Time{utcDay(1989, 5, 2), utcDay(1989, 5, 3)})
	require.NoError(t, err)
	require.False(t, found)

	// 晚于内嵌日历覆盖终点（2028 年）纯周末返回 false，工作日保守回退返回最后一个工作日
	_, found, err = lastCNTradingDay([]time.Time{utcDay(2028, 7, 1), utcDay(2028, 7, 2)}) // 周六、周日
	require.NoError(t, err)
	require.False(t, found)

	last, found, err := lastCNTradingDay([]time.Time{utcDay(2028, 7, 3), utcDay(2028, 7, 4), utcDay(2028, 7, 8)}) // 周一、周二、周六
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, utcDay(2028, 7, 4), last)
}

// 批次开始取数被取消：这一批的沪深标的都取不到值（下一批会重新取），本来就该留空的北交所标的不受影响。
func TestPrepareBatchCanceled(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(sampleJSON)
	}))
	defer server.Close()

	provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	provider.PrepareBatch(canceled, shSubjects)

	_, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     utcDay(2026, 11, 27),
		End:       utcDay(2026, 12, 1),
	})
	require.Error(t, err)

	bj, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "830799.XBSE",
		Frequency: "1d",
		Start:     utcDay(2026, 11, 27),
		End:       utcDay(2026, 12, 1),
	})
	require.NoError(t, err, "北交所标的本来就没有值，不能因为预取失败被判成取数失败")
	require.Nil(t, bj)

	// 整批都是北交所：一次 HTTP 请求都不发。
	bjBatch := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	bjBatch.PrepareBatch(context.Background(), []string{"830799.XBSE", "832000.XBSE"})
	require.Equal(t, int32(0), hits.Load(), "整批没有沪深标的就不该请求")

	// 下一批新建一份实例，重新取就能成功
	next := New(Config{BaseURL: server.URL, HTTPClient: server.Client()})
	next.PrepareBatch(context.Background(), shSubjects)
	got, err := next.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "000001.XSHE",
		Frequency: "1d",
		Start:     utcDay(2026, 11, 27),
		End:       utcDay(2026, 12, 1),
	})
	require.NoError(t, err)
	require.Contains(t, got, utcDay(2026, 11, 27))
	require.Equal(t, int32(1), hits.Load())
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
		{name: "nil data", status: http.StatusOK, body: `{"data":null}`, wantErr: marketdata.ErrProtocol},
		{name: "wrong code", status: http.StatusOK, body: `{"data":{"code":"399001","klines":["2026-11-30,1,2,3,4,5,6,7,8,9,10"]}}`, wantErr: marketdata.ErrProtocol},
		{name: "empty klines", status: http.StatusOK, body: `{"data":{"code":"000001","klines":[]}}`, wantErr: marketdata.ErrProtocol},
		{name: "short columns", status: http.StatusOK, body: `{"data":{"code":"000001","klines":["2026-11-30,1,2,3"]}}`, wantErr: marketdata.ErrProtocol},
		{name: "bad date", status: http.StatusOK, body: `{"data":{"code":"000001","klines":["2026/11/30,1,2,3,4,5,6,7,8,9,10"]}}`, wantErr: marketdata.ErrProtocol},
		{name: "all nan", status: http.StatusOK, body: `{"data":{"code":"000001","klines":["2026-11-30,-,-,-,-,-,-,-,-,-,-"]}}`, wantErr: marketdata.ErrProtocol},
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
					Start:     utcDay(2026, 11, 27),
					End:       utcDay(2026, 12, 1),
				})
				require.True(t, errors.Is(fetchErr, tc.wantErr), "got=%v want=%v", fetchErr, tc.wantErr)
			}
			require.Equal(t, int32(1), hits.Load(), "一个批次只请求一次")
		})
	}
}

// 补历史时每个批次只有一只股票：取成功后同一实例的后续批次不再请求。
func TestPrepareBatchReusesCacheAcrossBatches(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(sampleJSON)
	}))
	defer server.Close()

	cache := &Cache{}
	for range 3 {
		provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client(), Cache: cache})
		provider.PrepareBatch(context.Background(), shSubjects)
		got, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
			SubjectID: "600519.XSHG", Frequency: "1d", Start: utcDay(2026, 11, 27), End: utcDay(2026, 12, 1),
		})
		require.NoError(t, err)
		require.Contains(t, got, utcDay(2026, 11, 27))
	}
	require.Equal(t, int32(1), hits.Load())

	// 过期后重新取
	cache.fetchedAt = time.Now().Add(-cacheTTL - time.Second)
	New(Config{BaseURL: server.URL, HTTPClient: server.Client(), Cache: cache}).PrepareBatch(context.Background(), shSubjects)
	require.Equal(t, int32(2), hits.Load())
}

// 连接被对方直接断开时重试；一直断开就停在上限，失败不进缓存。
func TestPrepareBatchRetriesDroppedConnection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		drops    int32
		wantHits int32
		wantOK   bool
	}{
		{name: "断开两次后成功", drops: 2, wantHits: 3, wantOK: true},
		{name: "一直断开", drops: 100, wantHits: maxAttempts, wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if hits.Add(1) <= tc.drops {
					panic(http.ErrAbortHandler)
				}
				_, _ = w.Write(sampleJSON)
			}))
			defer server.Close()

			cache := &Cache{}
			provider := New(Config{BaseURL: server.URL, HTTPClient: server.Client(), Cache: cache, RetryDelay: time.Millisecond})
			provider.PrepareBatch(context.Background(), shSubjects)
			require.Equal(t, tc.wantHits, hits.Load())
			require.Equal(t, tc.wantOK, cache.load() != nil)
		})
	}
}
