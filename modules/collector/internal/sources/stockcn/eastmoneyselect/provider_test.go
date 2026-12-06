package eastmoneyselect

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
	"github.com/mooyang-code/moox/packages/stockquote"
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
	return New(Config{BaseURL: server.URL, SinaBaseURL: server.URL})
}

func serveFile(t *testing.T, name string, check func(r *http.Request)) *Provider {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		_, _ = w.Write(body)
	})
}

func realtimeRequest(subject, start, end string, fields ...string) marketdata.FieldRequest {
	return marketdata.FieldRequest{SubjectID: subject, Frequency: "1d", Start: day(start), End: day(end), Fields: fields, Realtime: true}
}

func historicalRequest(subject, start, end string, fields ...string) marketdata.FieldRequest {
	return marketdata.FieldRequest{SubjectID: subject, Frequency: "1d", Start: day(start), End: day(end), Fields: fields, Realtime: false}
}

// 录制的宁德时代真实响应：标注的交易日是 2026-11-11，最新价 243.32、股息率 3.3504454536%。
func TestRealtimeFetchFieldsWritesLabeledTradeDateAndLimitPct(t *testing.T) {
	provider := serveFile(t, "select_chinext_300750.json", func(r *http.Request) {
		assert.Equal(t, "/dataapi/xuangu/list", r.URL.Path)
		assert.Equal(t, `(SECURITY_CODE="300750")`, r.URL.Query().Get("filter"))
		assert.Equal(t, "SELECT_SECURITIES", r.URL.Query().Get("source"))
		assert.Equal(t, stockquote.BrowserUserAgent, r.Header.Get("User-Agent"))
	})
	// 实时采集：区间正好是标注的那一天。
	values, err := provider.FetchFields(context.Background(), realtimeRequest("300750.XSHE", "2026-11-11", "2026-11-12"))
	require.NoError(t, err)
	require.Len(t, values, 1)
	got := values[day("2026-11-11")]
	assert.Equal(t, marketdata.DoubleField(4627249686), got[FieldTotalShares])
	assert.Equal(t, marketdata.DoubleField(4260617083), got[FieldFloatShares])
	assert.Equal(t, marketdata.IntField(0), got[FieldIsST])
	assert.Equal(t, marketdata.DoubleField(0.2), got[FieldLimitPct], "创业板涨跌幅限制 0.2")
	assert.InDelta(t, 3.3504454536/100*243.32, got[FieldDividendPerShare].Double, 1e-12, "每股股利 = 股息率 × 最新价 ÷ 100")

	// 实时区间多于一天时，只有标注日有股本与 ST，区间内每一天都有 limit_pct。
	values, err = provider.FetchFields(context.Background(), realtimeRequest("300750.XSHE", "2026-11-10", "2026-11-12"))
	require.NoError(t, err)
	require.Len(t, values, 2)
	assert.Equal(t, map[string]marketdata.FieldValue{FieldLimitPct: marketdata.DoubleField(0.2)}, values[day("2026-11-10")])
	assert.Contains(t, values[day("2026-11-11")], FieldTotalShares)
	assert.Equal(t, marketdata.DoubleField(0.2), values[day("2026-11-11")][FieldLimitPct])
}

// 实时路径下接口标注的交易日晚于请求区间：股本与 ST 留空，但 limit_pct 仍对每天算出值。
func TestRealtimePastRangeStillComputesLimitPct(t *testing.T) {
	provider := serveFile(t, "select_chinext_300750.json", nil)
	values, err := provider.FetchFields(context.Background(), realtimeRequest("300750.XSHE", "2026-11-10", "2026-11-11"))
	require.NoError(t, err)
	assert.Equal(t, map[time.Time]map[string]marketdata.FieldValue{
		day("2026-11-10"): {FieldLimitPct: marketdata.DoubleField(0.2)},
	}, values)
}

// 实时路径下接口标注的交易日早于请求区间的起点：接口还没更新到这一天，返回错误等下次重试，不写出一行空值。
func TestRealtimeFailsWhenSourceNotUpdatedYet(t *testing.T) {
	provider := serveFile(t, "select_chinext_300750.json", nil)
	_, err := provider.FetchFields(context.Background(), realtimeRequest("300750.XSHE", "2026-11-12", "2026-11-13"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "选股器的数据还停在 2026-11-11")
	// 不能是 ErrNoClosedBar：补采会把它当成“行情源确认没有这根 K 线”，把这一天整行记成已确认缺失。
	assert.False(t, errors.Is(err, marketdata.ErrNoClosedBar))
	assert.NotContains(t, err.Error(), marketdata.ErrNoClosedBar.Error())
}

// 录制的 *ST西发（深市主板 ST）：名称带 ST，is_st=1；主板 ST 自 2026-07-06 起涨跌幅限制 0.1。
func TestRealtimeMarksSTStocksAndLimitPct(t *testing.T) {
	provider := serveFile(t, "select_st_000752.json", nil)
	values, err := provider.FetchFields(context.Background(), realtimeRequest("000752.XSHE", "2026-11-11", "2026-11-12"))
	require.NoError(t, err)
	got := values[day("2026-11-11")]
	assert.Equal(t, marketdata.IntField(1), got[FieldIsST])
	assert.Equal(t, marketdata.DoubleField(0.1), got[FieldLimitPct], "主板 ST 涨跌幅限制 0.1")
	assert.Equal(t, marketdata.DoubleField(0), got[FieldDividendPerShare])
	assert.Equal(t, marketdata.DoubleField(263758491), got[FieldTotalShares])

	// 创业板与科创板即使名称含 ST，涨跌幅限制仍为 0.2。
	stChiNext := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"data":[{"SECURITY_CODE":"300123","SECURITY_NAME_ABBR":"*ST样例","TOTAL_SHARES":100,"MAX_TRADE_DATE":"2026-11-11"}]},"success":true}`))
	})
	values, err = stChiNext.FetchFields(context.Background(), realtimeRequest("300123.XSHE", "2026-11-11", "2026-11-12"))
	require.NoError(t, err)
	assert.Equal(t, marketdata.IntField(1), values[day("2026-11-11")][FieldIsST])
	assert.Equal(t, marketdata.DoubleField(0.2), values[day("2026-11-11")][FieldLimitPct])
}

// 科创板：总股本与流通股本不同，limit_pct=0.2。
func TestRealtimeOnStarMarket(t *testing.T) {
	provider := serveFile(t, "select_star_688981.json", nil)
	values, err := provider.FetchFields(context.Background(), realtimeRequest("688981.XSHG", "2026-11-11", "2026-11-12"))
	require.NoError(t, err)
	got := values[day("2026-11-11")]
	assert.Equal(t, marketdata.DoubleField(8562425860), got[FieldTotalShares])
	assert.Equal(t, marketdata.DoubleField(2000593909), got[FieldFloatShares])
	assert.Equal(t, marketdata.DoubleField(0.2), got[FieldLimitPct])
}

// 查不到股票时股本留空但仍给出 limit_pct；北交所不发 HTTP 请求且仍给出 limit_pct=0.3；非法标的返回空。
func TestUnknownAndBSEStocksStillGetLimitPct(t *testing.T) {
	requests := 0
	body, err := os.ReadFile("testdata/select_missing_999999.json")
	require.NoError(t, err)
	provider := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write(body)
	})
	values, err := provider.FetchFields(context.Background(), realtimeRequest("301999.XSHE", "2026-11-11", "2026-11-12"))
	require.NoError(t, err)
	assert.Equal(t, map[time.Time]map[string]marketdata.FieldValue{
		day("2026-11-11"): {FieldLimitPct: marketdata.DoubleField(0.2)},
	}, values, "查不到这只股票时股本留空，但仍算出 limit_pct")

	// 仅选股本而不选 limit_pct 时，未知标的返回空。
	values, err = provider.FetchFields(context.Background(), realtimeRequest("301999.XSHE", "2026-11-11", "2026-11-12", FieldTotalShares))
	require.NoError(t, err)
	assert.Empty(t, values)

	// 北交所不发请求，按板块给 limit_pct=0.3。
	before := requests
	values, err = provider.FetchFields(context.Background(), realtimeRequest("920819.XBSE", "2026-11-11", "2026-11-13"))
	require.NoError(t, err)
	assert.Equal(t, before, requests, "北交所不发 HTTP 请求")
	assert.Equal(t, map[time.Time]map[string]marketdata.FieldValue{
		day("2026-11-11"): {FieldLimitPct: marketdata.DoubleField(0.3)},
		day("2026-11-12"): {FieldLimitPct: marketdata.DoubleField(0.3)},
	}, values)

	// 北交所仅选股本时返回空且不发请求。
	values, err = provider.FetchFields(context.Background(), realtimeRequest("920819.XBSE", "2026-11-11", "2026-11-12", FieldTotalShares))
	require.NoError(t, err)
	assert.Empty(t, values)
	assert.Equal(t, before, requests)

	// 非法标的不发请求返回空。
	values, err = provider.FetchFields(context.Background(), realtimeRequest("BTCUSDT", "2026-11-11", "2026-11-12"))
	require.NoError(t, err)
	assert.Empty(t, values)
	assert.Equal(t, before, requests)
}

// 单个字段没有值时其余字段照写：null、"-"、非有限值都按没有值处理，写成字符串的数字照常取值，整条响应不因此失败。
func TestRealtimeKeepsOtherFieldsWhenOneIsNull(t *testing.T) {
	provider := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"data":[{"SECURITY_CODE":"600519","SECURITY_NAME_ABBR":"贵州茅台","NEW_PRICE":"-","TOTAL_SHARES":"1250081601","FREE_SHARES":"Inf","ZXGXL":3.5,"MAX_TRADE_DATE":"2026-11-11 00:00:00"}]},"success":true}`))
	})
	values, err := provider.FetchFields(context.Background(), realtimeRequest("600519.XSHG", "2026-11-11", "2026-11-12"))
	require.NoError(t, err)
	assert.Equal(t, map[string]marketdata.FieldValue{
		FieldTotalShares: marketdata.DoubleField(1250081601),
		FieldIsST:        marketdata.IntField(0),
		FieldLimitPct:    marketdata.DoubleField(0.1),
	}, values[day("2026-11-11")], "交易日期带时间部分时只取日期")
}

func TestRealtimeFailsOnBadResponse(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"服务端错误": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"接口不存在": func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
		"响应被截断": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"result":{"data":[{"SECURITY_CODE":"6005`))
		},
		"接口返回失败": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"result":null,"success":false,"message":"系统繁忙"}`))
		},
		"交易日期无效": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"result":{"data":[{"SECURITY_CODE":"600519","SECURITY_NAME_ABBR":"贵州茅台","TOTAL_SHARES":1,"MAX_TRADE_DATE":""}]},"success":true}`))
		},
		"返回的是别的股票": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"result":{"data":[{"SECURITY_CODE":"000001","SECURITY_NAME_ABBR":"平安银行","TOTAL_SHARES":1,"MAX_TRADE_DATE":"2026-11-11"}]},"success":true}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := serve(t, handler).FetchFields(context.Background(), realtimeRequest("600519.XSHG", "2026-11-11", "2026-11-12"))
			require.Error(t, err)
		})
	}
}

// 0.4 录制样例：补历史分支（Realtime=false）走新浪股本变动历史页，不请求东方财富；
// 即使区间包含最新交易日，区间内每天都有“变动日期不晚于该日”的最近一条总股本与流通股本；
// dividend_per_share、is_st 留空；limit_pct 按非 ST 对每天算出值。
func TestHistoricalFetchUsesSinaShareHistoryAndLimitPct(t *testing.T) {
	var paths []string
	provider := serve(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		assert.NotContains(t, r.URL.Path, "xuangu", "非实时批次不应请求东方财富当日值接口")
		// /corp/go.php/vCI_StockStructureHistory/stockid/<code>/stocktype/<type>.phtml
		parts := strings.Split(strings.TrimSuffix(r.URL.Path, ".phtml"), "/")
		require.GreaterOrEqual(t, len(parts), 8)
		code, stockType := parts[len(parts)-3], parts[len(parts)-1]
		body, err := os.ReadFile("testdata/sina_shares_" + code + "_" + stockType + ".html")
		require.NoError(t, err)
		_, _ = w.Write(body)
	})

	// 1. 贵州茅台（沪市主板）：跨 2025-09-01 与 2026-05-28 两次变动，包含最新交易日 2026-12-02。
	values, err := provider.FetchFields(context.Background(), historicalRequest("600519.XSHG", "2025-08-29", "2026-12-03"))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"/corp/go.php/vCI_StockStructureHistory/stockid/600519/stocktype/TotalStock.phtml",
		"/corp/go.php/vCI_StockStructureHistory/stockid/600519/stocktype/LiuTongA.phtml",
	}, paths)
	// 2025-08-29（2025-09-01 变动前）：沿用 2015-07-20 的 125619.78 万股。
	before := values[day("2025-08-29")]
	assert.InDelta(t, 1256197800, before[FieldTotalShares].Double, 1)
	assert.InDelta(t, 1256197800, before[FieldFloatShares].Double, 1)
	assert.Equal(t, marketdata.DoubleField(0.1), before[FieldLimitPct])
	assert.NotContains(t, before, FieldDividendPerShare)
	assert.NotContains(t, before, FieldIsST)
	// 2025-09-01 变动当日生效：125227.0215 万股。
	mid := values[day("2025-09-01")]
	assert.InDelta(t, 1252270215, mid[FieldTotalShares].Double, 1)
	assert.InDelta(t, 1252270215, mid[FieldFloatShares].Double, 1)
	// 2026-12-02（最新交易日）：取 2026-05-28 的 125008.1601 万股（与东财当日值完全一致）。
	latest := values[day("2026-12-02")]
	assert.InDelta(t, 1250081601, latest[FieldTotalShares].Double, 1)
	assert.InDelta(t, 1250081601, latest[FieldFloatShares].Double, 1)
	assert.Equal(t, marketdata.DoubleField(0.1), latest[FieldLimitPct])

	// 同日多条变动记录（600519 LiuTongA 在 2006-05-25 有 26992.68 万股与 30231.8016 万股两条）：取靠后一条；
	// 早于首条变动记录（2001-07-31 前）的日期股本留空但仍出 limit_pct。
	sameDayVals, err := provider.FetchFields(context.Background(), historicalRequest("600519.XSHG", "2001-07-30", "2001-08-01"))
	require.NoError(t, err)
	assert.Equal(t, map[string]marketdata.FieldValue{FieldLimitPct: marketdata.DoubleField(0.1)}, sameDayVals[day("2001-07-30")], "早于首条变动记录股本留空但保留 limit_pct")
	assert.InDelta(t, 185000000, sameDayVals[day("2001-07-31")][FieldTotalShares].Double, 1)

	dupDayVals, err := provider.FetchFields(context.Background(), historicalRequest("600519.XSHG", "2006-05-25", "2006-05-26"))
	require.NoError(t, err)
	assert.InDelta(t, 302318016, dupDayVals[day("2006-05-25")][FieldFloatShares].Double, 1, "同日多条记录取后一条")

	// 2. 宁德时代（创业板）：总股本与流通股本不同，上市前 LiuTongA 为 0 万股（留空），上市后出值，limit_pct=0.2。
	values, err = provider.FetchFields(context.Background(), historicalRequest("300750.XSHE", "2017-12-01", "2018-06-12"))
	require.NoError(t, err)
	preIPO := values[day("2017-12-01")]
	assert.InDelta(t, 1955193267, preIPO[FieldTotalShares].Double, 1)
	assert.NotContains(t, preIPO, FieldFloatShares, "上市前 LiuTongA 为 0 万股，不写 0 流通股本")
	assert.Equal(t, marketdata.DoubleField(0.2), preIPO[FieldLimitPct])
	postIPO := values[day("2018-06-11")]
	assert.InDelta(t, 2172437000, postIPO[FieldTotalShares].Double, 1)
	assert.InDelta(t, 217243733, postIPO[FieldFloatShares].Double, 1)
	assert.Equal(t, marketdata.DoubleField(0.2), postIPO[FieldLimitPct])

	// 3. 中芯国际（科创板）：limit_pct=0.2，最新变动 2026-11-30。
	values, err = provider.FetchFields(context.Background(), historicalRequest("688981.XSHG", "2026-11-30", "2026-12-03"))
	require.NoError(t, err)
	assert.InDelta(t, 8562476876, values[day("2026-12-02")][FieldTotalShares].Double, 1)
	assert.InDelta(t, 2000593909, values[day("2026-12-02")][FieldFloatShares].Double, 1)
	assert.Equal(t, marketdata.DoubleField(0.2), values[day("2026-12-02")][FieldLimitPct])
}

// 补历史仅选部分字段时按需请求新浪页面（不白发请求）；只选 limit_pct 时零请求；历史 ST 股按非 ST 计。
func TestHistoricalFetchOnlyRequestsNeededPages(t *testing.T) {
	var paths []string
	provider := serve(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		body, err := os.ReadFile("testdata/sina_shares_600519_TotalStock.html")
		require.NoError(t, err)
		_, _ = w.Write(body)
	})

	// 只选 limit_pct（主板历史 ST 股 000752）：不发请求，按非 ST 给 0.1。
	values, err := provider.FetchFields(context.Background(), historicalRequest("000752.XSHE", "2026-11-10", "2026-11-12", FieldLimitPct))
	require.NoError(t, err)
	assert.Empty(t, paths)
	assert.Equal(t, marketdata.DoubleField(0.1), values[day("2026-11-10")][FieldLimitPct])
	assert.Equal(t, marketdata.DoubleField(0.1), values[day("2026-11-11")][FieldLimitPct])

	// 只选 total_shares：只请求 TotalStock，不请求 LiuTongA。
	values, err = provider.FetchFields(context.Background(), historicalRequest("600519.XSHG", "2026-11-10", "2026-11-11", FieldTotalShares))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	assert.Contains(t, paths[0], "TotalStock.phtml")
	assert.InDelta(t, 1250081601, values[day("2026-11-10")][FieldTotalShares].Double, 1)

	// 北交所补历史（Realtime=false）：不发请求，按板块给 limit_pct=0.3。
	bseVals, err := provider.FetchFields(context.Background(), historicalRequest("920819.XBSE", "2026-11-10", "2026-11-12"))
	require.NoError(t, err)
	require.Len(t, paths, 1, "北交所补历史不发请求")
	assert.Equal(t, map[time.Time]map[string]marketdata.FieldValue{
		day("2026-11-10"): {FieldLimitPct: marketdata.DoubleField(0.3)},
		day("2026-11-11"): {FieldLimitPct: marketdata.DoubleField(0.3)},
	}, bseVals)
}

// 实时路径仅选 limit_pct：各板块都按板块直接给出，不发请求、不带出未选字段；主板 ST 自 2026-07-06 起与主板一样是 0.1。
func TestRealtimeLimitPctOnlyBranches(t *testing.T) {
	calls := 0
	provider := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"result":{"data":[]},"success":true}`))
	})
	for subject, want := range map[string]float64{"300750.XSHE": 0.2, "688981.XSHG": 0.2, "000752.XSHE": 0.1, "600519.XSHG": 0.1} {
		values, err := provider.FetchFields(context.Background(), realtimeRequest(subject, "2026-11-11", "2026-11-12", FieldLimitPct))
		require.NoError(t, err)
		assert.Equal(t, map[time.Time]map[string]marketdata.FieldValue{
			day("2026-11-11"): {FieldLimitPct: marketdata.DoubleField(want)},
		}, values, subject)
	}
	assert.Zero(t, calls, "仅选 limit_pct 时不发 HTTP 请求")
}

// 新浪页面严格解析：未知股票空表不报错（仅出 limit_pct）；缺表、主表/子表未闭合、子表间截断、列数错、日期/股数非法或 HTTP 404/500 一律整只报错。
func TestHistoricalSinaStrictParsing(t *testing.T) {
	// 未知股票（301999 录制样例：historyTable 存在但 0 行）不报错，股本留空，limit_pct 照出。
	unknownBody, err := os.ReadFile("testdata/sina_shares_301999_TotalStock.html")
	require.NoError(t, err)
	provider := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(unknownBody) })
	values, err := provider.FetchFields(context.Background(), historicalRequest("301999.XSHE", "2026-11-10", "2026-11-11"))
	require.NoError(t, err)
	assert.Equal(t, map[time.Time]map[string]marketdata.FieldValue{
		day("2026-11-10"): {FieldLimitPct: marketdata.DoubleField(0.2)},
	}, values)

	badPages := map[string]string{
		"缺少主表":     `<html><body><table id="historyTable07"><tr><td>2025-01-01</td><td>100万股</td></tr></table></body></html>`,
		"主表未闭合":    `<table id="StockStructureHistoryTable"><tr><td><table id="historyTable07"><tr><td>2025-01-01</td><td>100万股</td></tr></table></td></tr>`,
		"子表间截断":    `<table id="StockStructureHistoryTable"><tr><td><table id="historyTable07"><tr><td>2001-07-31</td><td>18500万股</td></tr></table><table id="historyTable06`,
		"缺少历史表":    `<table id="StockStructureHistoryTable"></table>`,
		"子表在主表外":   `<table id="StockStructureHistoryTable"></table><table id="historyTable07"><tr><td>2025-01-01</td><td>100万股</td></tr></table>`,
		"子表未闭合":    `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>100万股</td></tr></table>`,
		"嵌套表格":     `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td><table><tr><td>x</td></tr></table></td></tr></table></table>`,
		"单元格未闭合":   `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>100万股</tr></table></table>`,
		"列数不对":     `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td></tr></table></table>`,
		"日期无效":     `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025/01/01</td><td>100万股</td></tr></table></table>`,
		"缺少万股单位":   `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>100股</td></tr></table></table>`,
		"股数不是数字":   `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>--万股</td></tr></table></table>`,
		"股数为负数":    `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>-10万股</td></tr></table></table>`,
		"股数为NaN":   `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>NaN万股</td></tr></table></table>`,
		"股数为Inf":   `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>Inf万股</td></tr></table></table>`,
		"股数换算溢出":   `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>1e308万股</td></tr></table></table>`,
		"半截有效半截坏行": `<table id="StockStructureHistoryTable"><table id="historyTable07"><tr><td>2025-01-01</td><td>100万股</td></tr><tr><td>bad</td><td>10万股</td></tr></table></table>`,
	}
	for name, htmlBody := range badPages {
		t.Run(name, func(t *testing.T) {
			p := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(htmlBody)) })
			got, err := p.FetchFields(context.Background(), historicalRequest("600519.XSHG", "2026-11-10", "2026-11-11"))
			require.ErrorIs(t, err, marketdata.ErrProtocol)
			assert.Nil(t, got)
		})
	}

	// TotalStock 成功而 LiuTongA 失败时整只报错返回 nil，不写出半截数据。
	validTotal, err := os.ReadFile("testdata/sina_shares_600519_TotalStock.html")
	require.NoError(t, err)
	partialFail := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "TotalStock") {
			_, _ = w.Write(validTotal)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	got, err := partialFail.FetchFields(context.Background(), historicalRequest("600519.XSHG", "2026-11-10", "2026-11-11"))
	require.ErrorIs(t, err, marketdata.ErrHTTPStatus)
	assert.Nil(t, got)

	// HTTP 404 / 500 整只报错。页面地址里带股票代码，404 归“新浪没有这只股票”（不计这条腿的连续失败），
	// 但历史股本不能当成没有值写出去，这只股票照旧报错。
	for code, wantErr := range map[int]error{http.StatusNotFound: commonsrc.ErrSubjectNotFound, http.StatusInternalServerError: marketdata.ErrHTTPStatus} {
		p := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
		got, err := p.FetchFields(context.Background(), historicalRequest("600519.XSHG", "2026-11-10", "2026-11-11"))
		require.ErrorIs(t, err, wantErr, code)
		assert.Nil(t, got)
	}
}

func TestFieldSpecs(t *testing.T) {
	specs := New(Config{}).FieldSpecs()
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		ids = append(ids, spec.ID)
		assert.Equal(t, []string{"1d"}, spec.Frequencies, spec.ID)
		if spec.ID == FieldTurnoverRate {
			assert.Equal(t, "zero", spec.Fill, "停牌日按没有换手填 0")
		} else {
			assert.Equal(t, "prev", spec.Fill, spec.ID)
		}
	}
	assert.Equal(t, []string{"total_shares", "float_shares", "dividend_per_share", "is_st", "limit_pct", "turnover_rate"}, ids)
	assert.Equal(t, marketdata.FieldTypeInt, specs[3].Type)
	assert.Equal(t, marketdata.FieldTypeDouble, specs[4].Type)
	assert.Equal(t, marketdata.FieldTypeDouble, specs[5].Type)
	require.NoError(t, New(Config{}).Descriptor().Validate())
}

// 换手率不单独取数：取流通股本，用这一根的成交量（股）算。录制的选股器流通股本配上同一天东方财富日线的成交量，
// 算出的值四舍五入到两位与东方财富给的换手率一致（宁德时代 2026-11-11：384274 手、0.90%；中芯国际：284965 手、1.42%）。
func TestTurnoverRateDerivedFromVolumeAndFloatShares(t *testing.T) {
	var _ marketdata.FieldDeriver = (*Provider)(nil)
	provider := New(Config{})
	assert.Equal(t, []string{FieldFloatShares}, provider.DerivedFrom(FieldTurnoverRate))
	assert.Empty(t, provider.DerivedFrom(FieldFloatShares))

	for _, tc := range []struct {
		file, subject string
		volumeLots    float64
		eastmoney     float64
	}{
		{"select_chinext_300750.json", "300750.XSHE", 384274, 0.90},
		{"select_star_688981.json", "688981.XSHG", 284965, 1.42},
	} {
		values, err := serveFile(t, tc.file, nil).FetchFields(context.Background(), realtimeRequest(tc.subject, "2026-11-11", "2026-11-12", FieldFloatShares))
		require.NoError(t, err)
		bar := marketdata.NormalizedKline{Volume: tc.volumeLots * 100}
		got, ok := provider.DeriveField(FieldTurnoverRate, bar, values[day("2026-11-11")])
		require.True(t, ok, tc.subject)
		assert.Equal(t, marketdata.FieldTypeDouble, got.Type)
		assert.InDelta(t, tc.eastmoney, got.Double, 0.005, tc.subject)
	}

	// 没有流通股本、流通股本为 0、成交量无效或不是换手率时不出值（这一列留空）。
	floatOnly := map[string]marketdata.FieldValue{FieldFloatShares: marketdata.DoubleField(1e9)}
	_, ok := provider.DeriveField(FieldTurnoverRate, marketdata.NormalizedKline{Volume: 1e7}, nil)
	assert.False(t, ok)
	_, ok = provider.DeriveField(FieldTurnoverRate, marketdata.NormalizedKline{Volume: 1e7}, map[string]marketdata.FieldValue{FieldFloatShares: marketdata.DoubleField(0)})
	assert.False(t, ok)
	_, ok = provider.DeriveField(FieldTurnoverRate, marketdata.NormalizedKline{Volume: -1}, floatOnly)
	assert.False(t, ok)
	_, ok = provider.DeriveField(FieldTotalShares, marketdata.NormalizedKline{Volume: 1e7}, floatOnly)
	assert.False(t, ok)
	got, ok := provider.DeriveField(FieldTurnoverRate, marketdata.NormalizedKline{Volume: 0}, floatOnly)
	require.True(t, ok, "没有成交是 0 换手")
	assert.Equal(t, 0.0, got.Double)
}
