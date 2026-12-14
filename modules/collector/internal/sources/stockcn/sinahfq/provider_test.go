package sinahfq

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func day(value string) time.Time {
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func serve(t *testing.T, handler http.HandlerFunc) *Provider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return New(Config{BaseURL: server.URL})
}

// 录制的贵州茅台真实响应：2026-06-26 除权，前一条是 2025-12-19。
func TestFetchFieldsUsesLatestFactorNotAfterTradeDate(t *testing.T) {
	body, err := os.ReadFile("testdata/hfq_sh600519.js")
	require.NoError(t, err)
	provider := serve(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/realstock/company/sh600519/hfq.js", r.URL.Path)
		_, _ = w.Write(body)
	})
	values, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "600519.XSHG", Frequency: "1d", Start: day("2026-06-25"), End: day("2026-06-27")})
	require.NoError(t, err)
	require.Len(t, values, 2)
	assert.Equal(t, marketdata.DoubleField(8.6771454751862), values[day("2026-06-25")][FieldAdjFactor], "除权日前一根用上一条")
	assert.Equal(t, marketdata.DoubleField(8.8825126710204), values[day("2026-06-26")][FieldAdjFactor], "除权日当天用新的一条")

	// 上市前的日期落在 1900-01-01 那一条上，因子是 1。
	values, err = provider.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "600519.XSHG", Frequency: "1d", Start: day("2001-08-01"), End: day("2001-08-02")})
	require.NoError(t, err)
	assert.Equal(t, marketdata.DoubleField(1), values[day("2001-08-01")][FieldAdjFactor])
}

func TestFetchFieldsHasNoValueForUnknownOrUnsupportedStock(t *testing.T) {
	requests := 0
	provider := serve(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.NotFound(w, r)
	})
	req := marketdata.FieldRequest{SubjectID: "301999.XSHE", Frequency: "1d", Start: day("2026-06-25"), End: day("2026-06-26")}
	values, err := provider.FetchFields(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, values, "来源没有这只股票")

	req.SubjectID = "920992.XBSE"
	values, err = provider.FetchFields(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, values, "北交所不支持")
	assert.Equal(t, 1, requests, "不支持的标的不发请求")
}

func TestFetchFieldsFailsOnBadResponse(t *testing.T) {
	req := marketdata.FieldRequest{SubjectID: "600519.XSHG", Frequency: "1d", Start: day("2026-06-25"), End: day("2026-06-26")}
	for name, handler := range map[string]http.HandlerFunc{
		"服务端错误": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"响应被截断": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`var sh600519hfq={"total":33,"data":[{"d":"2026-06-26", "f":"8.88"},{"d":"2025-`))
		},
		"因子不是数字": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`var sh600519hfq={"total":1,"data":[{"d":"2026-06-26", "f":"abc"}]}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			values, err := serve(t, handler).FetchFields(context.Background(), req)
			require.Error(t, err)
			assert.Nil(t, values)
		})
	}
}

func TestFieldSpecs(t *testing.T) {
	specs := New(Config{}).FieldSpecs()
	require.Len(t, specs, 1)
	assert.Equal(t, marketdata.FieldSpec{ID: "adj_factor", Name: "后复权因子", Group: marketdata.GroupAdjust, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1d", "1h"}}, specs[0])
	require.NoError(t, New(Config{}).Descriptor().Validate())
}

// 录制样例 testdata/hfq_sz002653.js：2026-12-02 除权（10 派 5.26226 元，12-01 收盘 60.26、12-02 除权参考价 59.733774）。
// 验证 1h 按上海交易日映射后，除权日前后 close * adj_factor 连续，且日间因子比值与日线一致。
func TestFetchFields1hMapsByShanghaiTradeDateAndPreservesExDivContinuity(t *testing.T) {
	body, err := os.ReadFile("testdata/hfq_sz002653.js")
	require.NoError(t, err)
	provider := serve(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/realstock/company/sz002653/hfq.js", r.URL.Path)
		_, _ = w.Write(body)
	})

	start := time.Date(2026, 12, 1, 1, 30, 0, 0, time.UTC)
	end := time.Date(2026, 12, 2, 7, 0, 0, 0, time.UTC)
	hourly, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "002653.XSHE", Frequency: "1h", Start: start, End: end,
	})
	require.NoError(t, err)
	require.Len(t, hourly, 8, "两个交易日共 8 根小时线")

	daily, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "002653.XSHE", Frequency: "1d", Start: day("2026-12-01"), End: day("2026-12-03"),
	})
	require.NoError(t, err)
	require.Len(t, daily, 2)

	prevDayFactor := daily[day("2026-12-01")][FieldAdjFactor].Double
	exDivFactor := daily[day("2026-12-02")][FieldAdjFactor].Double

	day1Bars := []time.Time{
		time.Date(2026, 12, 1, 1, 30, 0, 0, time.UTC),
		time.Date(2026, 12, 1, 2, 30, 0, 0, time.UTC),
		time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC),
	}
	day2Bars := []time.Time{
		time.Date(2026, 12, 2, 1, 30, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 2, 30, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC),
	}
	for _, ts := range day1Bars {
		require.Contains(t, hourly, ts)
		assert.Equal(t, prevDayFactor, hourly[ts][FieldAdjFactor].Double)
	}
	for _, ts := range day2Bars {
		require.Contains(t, hourly, ts)
		assert.Equal(t, exDivFactor, hourly[ts][FieldAdjFactor].Double)
	}
	// 午休整点不应出现。
	assert.NotContains(t, hourly, time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC))
	assert.NotContains(t, hourly, time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC))

	// 相邻两天因子比值与日线完全一致，且 close * adj_factor 跨除权日连续。
	hourRatio := hourly[day2Bars[0]][FieldAdjFactor].Double / hourly[day1Bars[3]][FieldAdjFactor].Double
	dailyRatio := exDivFactor / prevDayFactor
	assert.InDelta(t, dailyRatio, hourRatio, 1e-12)
	prevAdjusted := 60.26 * hourly[day1Bars[3]][FieldAdjFactor].Double
	exDivAdjusted := (60.26 - 0.526226) * hourly[day2Bars[0]][FieldAdjFactor].Double
	assert.InDelta(t, prevAdjusted, exDivAdjusted, 1e-4)

	// 单根实时区间 [01:30Z, 02:30Z) 只返回该根对应的复权因子。
	single, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "002653.XSHE", Frequency: "1h",
		Start: time.Date(2026, 12, 2, 1, 30, 0, 0, time.UTC),
		End:   time.Date(2026, 12, 2, 2, 30, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Len(t, single, 1)
	assert.InDelta(t, exDivFactor, single[time.Date(2026, 12, 2, 1, 30, 0, 0, time.UTC)][FieldAdjFactor].Double, 1e-12)

	// 跨国庆长假区间（2026-09-30 到 2026-10-08）只在交易日 4 根出值，休市日不出值。
	holidayRows, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "002653.XSHE", Frequency: "1h",
		Start: time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC),
		End:   time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Len(t, holidayRows, 8, "09-30 与 10-08 两个交易日共 8 根，国庆假期不出值")

	// 北交所标的 1h 直接返回空且不发 HTTP 请求。
	noHTTP := serve(t, func(http.ResponseWriter, *http.Request) {
		t.Fatal("北交所标的 1h 不应发请求")
	})
	bjRows, err := noHTTP.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "430047.XBSE", Frequency: "1h", Start: start, End: end,
	})
	require.NoError(t, err)
	require.Empty(t, bjRows)

	// 不支持的周期（如 5m）应直接拒绝且不发请求。
	_, err = provider.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "002653.XSHE", Frequency: "5m", Start: start, End: end,
	})
	require.ErrorIs(t, err, marketdata.ErrUnsupportedFrequency)
}
