package sinafinance

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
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

// recorded 用 2026-11-11 录制的真实响应回答请求（每期只保留用到的科目和几个用不到的）：
// 贵州茅台取了 12 期，平安银行、中国平安、中信证券各取 6 期；其他股票返回“没有这只股票”的响应。
type recorded struct {
	t *testing.T
	// fail 是要返回 500 的报表（lrb、fzb、llb）。
	fail string

	mu       sync.Mutex
	requests []*http.Request
}

func (r *recorded) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	query := req.URL.Query()
	if query.Get("source") == r.fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	body, err := os.ReadFile("testdata/" + query.Get("paperCode") + "_" + query.Get("source") + ".json")
	if err != nil {
		body, err = os.ReadFile("testdata/unknown.json")
	}
	require.NoError(r.t, err)
	_, _ = w.Write(body)
}

func newProvider(t *testing.T, handler *recorded) *Provider {
	t.Helper()
	handler.t = t
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return New(Config{BaseURL: server.URL, Now: func() time.Time { return day("2026-11-11") }})
}

func fetch(t *testing.T, provider *Provider, subject, start, end string) map[time.Time]map[string]marketdata.FieldValue {
	t.Helper()
	values, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: subject, Frequency: "1d", Start: day(start), End: day(end)})
	require.NoError(t, err)
	return values
}

// assertRolling 比较滚动值：三项相加减有浮点误差，允许 0.01 以内。
func assertRolling(t *testing.T, row map[string]marketdata.FieldValue, id string, want float64) {
	t.Helper()
	require.Contains(t, row, id)
	assert.Equal(t, marketdata.FieldTypeDouble, row[id].Type)
	assert.InDelta(t, want, row[id].Double, 0.01, id)
}

func period(row map[string]marketdata.FieldValue) int64 { return row[FieldReportPeriod].Int }

// 贵州茅台：2026 年三季报 10-31 披露、2025 年年报 2026-04-17 披露（都在最近四期内，按真实披露日生效）。
func TestRecentReportsTakeEffectAfterRealDisclosureDate(t *testing.T) {
	provider := newProvider(t, &recorded{})
	values := fetch(t, provider, "600519.XSHG", "2026-04-16", "2026-11-03")

	// 披露日当天那一根还用上一期，下一个交易日起用新的一期。
	assert.EqualValues(t, 20250930, period(values[day("2026-04-17")]), "年报披露日当天还是上一期")
	assert.EqualValues(t, 20251231, period(values[day("2026-04-20")]), "年报披露后的下一个交易日")
	assert.EqualValues(t, 20260630, period(values[day("2026-10-30")]))
	assert.EqualValues(t, 20260930, period(values[day("2026-11-02")]), "三季报 10-31 披露")

	row := values[day("2026-11-02")]
	assert.Equal(t, marketdata.DoubleField(133283652508.95), row["fin_total_revenue"])
	assert.Equal(t, marketdata.DoubleField(130970743649.04), row["fin_revenue"])
	assert.Equal(t, marketdata.DoubleField(88979846257.79), row["fin_operating_profit"])
	assert.Equal(t, marketdata.DoubleField(66717143218.04), row["fin_net_profit"])
	assert.Equal(t, marketdata.DoubleField(64467425981.95), row["fin_net_profit_parent"])
	assert.Equal(t, marketdata.DoubleField(51.53), row["fin_eps_basic"])
	assert.Equal(t, marketdata.DoubleField(318304891882.72), row["fin_total_assets"])
	assert.Equal(t, marketdata.DoubleField(37883274859.87), row["fin_total_liabilities"])
	assert.Equal(t, marketdata.DoubleField(271204740541.63), row["fin_equity_parent"])
	assert.Equal(t, marketdata.DoubleField(84058979832.29), row["fin_operating_cash_flow"])
	// 滚动十二个月 = 2026 年前三季度 + 2025 年年报 − 2025 年前三季度。
	assertRolling(t, row, "fin_total_revenue_ttm", 133283652508.95+172054171890.91-130903889634.88)
	assertRolling(t, row, "fin_net_profit_parent_ttm", 64467425981.95+82320067101.68-64626746712.18)
	assertRolling(t, row, "fin_eps_basic_ttm", 51.53+65.66-51.53)
	assertRolling(t, row, "fin_operating_cash_flow_ttm", 84058979832.29+61522204989.35-38196802155.27)
	// 报告期、原样例里的 11 个科目（原 10 个加资产负债表里已保留的少数股东权益）、7 个累计科目的 5 种派生口径（_ttm、_q、_q_yoy、_q_yoy_prev、_ttm_yoy）。
	assert.Len(t, row, 1+11+7*5, "报告期、11 个科目、7 个累计科目 × 5 种派生口径")
	for _, id := range []string{"fin_total_assets_ttm", "fin_total_liabilities_ttm", "fin_equity_parent_ttm", "fin_total_assets_q"} {
		assert.NotContains(t, row, id, "时点科目没有派生口径")
	}

	// 本期是年报时滚动值就是年报值。
	annual := values[day("2026-04-20")]
	assert.Equal(t, marketdata.DoubleField(172054171890.91), annual["fin_total_revenue"])
	assert.Equal(t, annual["fin_total_revenue"], annual["fin_total_revenue_ttm"])
	assert.Equal(t, marketdata.DoubleField(65.66), annual["fin_eps_basic_ttm"])
}

// 2024 年年报在三张表里的 publish_date 都是 2026-04-17（被 2025 年年报重新列示），按法定截止日 2025-04-30 生效；
// 2025 年一季报在资产负债表里还保留着首次披露日 2025-04-30。两期同一天生效，取报告期大的一季报。
func TestOlderReportsTakeEffectAfterStatutoryDeadline(t *testing.T) {
	provider := newProvider(t, &recorded{})
	values := fetch(t, provider, "600519.XSHG", "2025-04-29", "2025-05-07")

	assert.EqualValues(t, 20240930, period(values[day("2025-04-30")]), "截止日当天年报还没生效")
	row := values[day("2025-05-06")]
	assert.EqualValues(t, 20250331, period(row), "年报与一季报同日生效时取一季报")
	// 一季报的滚动值用到 2024 年年报：它已按截止日生效，而不是等到 2026-04-17。
	assertRolling(t, row, "fin_total_revenue_ttm", 51443450583.77+174144069958.24997-46484738134.23)
	assertRolling(t, row, "fin_eps_basic_ttm", 21.38+68.64-19.16)
}

// 宁德时代：2024 年年报三张表都被重新列示成 2026-03-10，只剩截止日 2025-04-30；2025 年一季报资产负债表保留首次披露日 2025-04-15。
// 年报不晚于一季报披露，所以年报从一季报的披露日起算，补历史时 4-16～4-30 也能用上年年报。
func TestAnnualReportTakesEffectNoLaterThanNextQ1(t *testing.T) {
	reports := map[int]*report{}
	for _, table := range tables {
		body, err := os.ReadFile("testdata/sz300750_" + table + ".json")
		require.NoError(t, err)
		require.NoError(t, mergeTable(reports, table, body))
	}
	require.Equal(t, 20250430, reports[20241231].disclosed, "只合并三张表时年报按截止日")
	require.Equal(t, 20250415, reports[20250331].disclosed)
	capAnnualByNextQ1(reports)
	assert.Equal(t, 20250415, reports[20241231].disclosed, "年报收紧到次年一季报的披露日")
	assert.Equal(t, 20260310, reports[20251231].disclosed, "年报本身更早时不动")
	assert.Equal(t, 20240727, reports[20240630].disclosed, "非年报不动")

	// 端到端：一季报披露后的下一个交易日，当期是一季报，滚动值用上 2024 年年报。
	mk := func(p, disclosed int, rev float64) *report {
		return &report{period: p, disclosed: disclosed, values: map[string]float64{"fin_revenue": rev}}
	}
	synthetic := map[int]*report{
		20240331: mk(20240331, 20240420, 100),
		20240930: mk(20240930, 20241020, 350),
		20241231: mk(20241231, statutoryDeadline(20241231), 500),
		20250331: mk(20250331, 20250415, 150),
	}
	assert.NotContains(t, fieldsOn(synthetic, 20250416), "fin_revenue_ttm", "不收紧时 4-16 的年报还没生效")
	capAnnualByNextQ1(synthetic)
	row := fieldsOn(synthetic, 20250416)
	assert.EqualValues(t, 20250331, period(row))
	assert.InDelta(t, 150+500-100, row["fin_revenue_ttm"].Double, 1e-9)
	assert.InDelta(t, 150, row["fin_revenue_q"].Double, 1e-9)
	assert.EqualValues(t, 20240930, period(fieldsOn(synthetic, 20250415)), "一季报披露日当天两期都还没生效")
}

// 走 FetchFields 的端到端版本：宁德时代的录制响应里补一期 2024 年一季报（照抄 2025 年一季报的数值，披露日 2024-04-20），
// 一季报的滚动值 = 2025 一季报 + 2024 年报 − 2024 一季报 = 2024 年报值。4-16 与 5-06 应当一样有值。
func TestFetchFieldsUsesAnnualReportBeforeStatutoryDeadline(t *testing.T) {
	bodies := map[string][]byte{}
	for _, table := range tables {
		raw, err := os.ReadFile("testdata/sz300750_" + table + ".json")
		require.NoError(t, err)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(raw, &payload))
		list := payload["result"].(map[string]any)["data"].(map[string]any)["report_list"].(map[string]any)
		q1 := maps.Clone(list["20250331"].(map[string]any))
		q1["publish_date"] = "20240420"
		list["20240331"] = q1
		bodies[table], err = json.Marshal(payload)
		require.NoError(t, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write(bodies[req.URL.Query().Get("source")])
	}))
	t.Cleanup(server.Close)
	provider := New(Config{BaseURL: server.URL, Now: func() time.Time { return day("2026-11-11") }})

	values := fetch(t, provider, "300750.XSHE", "2025-04-15", "2025-05-07")
	assert.EqualValues(t, 20240930, period(values[day("2025-04-15")]), "一季报披露日当天还是上一期")
	early, late := values[day("2025-04-16")], values[day("2025-05-06")]
	assert.EqualValues(t, 20250331, period(early))
	require.Contains(t, early, "fin_revenue_ttm", "一季报披露后、4-30 之前上年年报也已生效")
	assert.Equal(t, late["fin_revenue_ttm"], early["fin_revenue_ttm"])
	assert.Equal(t, late["fin_net_profit_parent_ttm"], early["fin_net_profit_parent_ttm"])
}

func TestDisclosureDateIsEarliestAcrossTablesCappedByDeadline(t *testing.T) {
	reports := map[int]*report{}
	for _, table := range tables {
		body, err := os.ReadFile("testdata/sh600519_" + table + ".json")
		require.NoError(t, err)
		require.NoError(t, mergeTable(reports, table, body))
	}
	require.Len(t, reports, 12)
	for period, disclosed := range map[int]int{
		20260930: 20261031, 20260630: 20260815, 20260331: 20260425,
		20251231: 20260417, // 利润表是首次披露日，资产负债表已被三季报重新列示成 2026-10-31
		20250930: 20251030, // 利润表已被重新列示成 2026-10-31，资产负债表还是首次披露日
		20241231: 20250430, // 三张表都被重新列示，按截止日
		20231231: 20240430,
	} {
		assert.Equal(t, disclosed, reports[period].disclosed, "报告期 %d", period)
	}
}

// 只取到 6 期时，2025 年三季报用不到 2024 年年报和 2024 年三季报：原值照常给出，滚动值留空。
func TestRollingValuesAreEmptyWithoutPriorYear(t *testing.T) {
	provider := newProvider(t, &recorded{})
	row := fetch(t, provider, "000001.XSHE", "2025-11-03", "2025-11-04")[day("2025-11-03")]
	assert.EqualValues(t, 20250930, period(row))
	assert.Equal(t, marketdata.DoubleField(100668000000), row["fin_revenue"])
	assert.Equal(t, marketdata.DoubleField(71783000000), row["fin_operating_cash_flow"])
	for id := range row {
		assert.NotContains(t, id, ttmSuffix)
	}
	// 6 期里最早一期（2025 年半年报）披露之前没有已生效的报告期，不出值。
	assert.Empty(t, fetch(t, provider, "000001.XSHE", "2025-08-01", "2025-08-02"))
}

func TestFinancialCompaniesParse(t *testing.T) {
	provider := newProvider(t, &recorded{})
	for _, tc := range []struct {
		name, subject                           string
		revenue, operatingProfit, parentProfit  float64
		assets, liabilities, parentEquity, cash float64
		parentProfitTTM                         float64
	}{
		{"银行（平安银行）", "000001.XSHE", 103100000000, 46847000000, 39186000000, 5952354000000, 5395653000000, 556701000000, 283221000000, 0},
		{"保险（中国平安）", "601318.XSHG", 728134000000, 131562000000, 96645000000, 14455313000000, 12980243000000, 1044366000000, 566872000000, 0},
		{"券商（中信证券）", "600030.XSHG", 66590306144.15, 40473027795.77, 31021994688.23, 2350065962154.23, 1976471000484.0498, 367408757907.79004, 126779361212.87, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := fetch(t, provider, tc.subject, "2026-11-02", "2026-11-03")[day("2026-11-02")]
			assert.EqualValues(t, 20260930, period(row))
			assert.NotContains(t, row, "fin_total_revenue", "金融类公司没有营业总收入")
			assert.NotContains(t, row, "fin_total_revenue_ttm")
			assert.Equal(t, marketdata.DoubleField(tc.revenue), row["fin_revenue"])
			assert.Equal(t, marketdata.DoubleField(tc.operatingProfit), row["fin_operating_profit"])
			assert.Equal(t, marketdata.DoubleField(tc.parentProfit), row["fin_net_profit_parent"])
			assert.Equal(t, marketdata.DoubleField(tc.assets), row["fin_total_assets"])
			assert.Equal(t, marketdata.DoubleField(tc.liabilities), row["fin_total_liabilities"])
			assert.Equal(t, marketdata.DoubleField(tc.parentEquity), row["fin_equity_parent"])
			assert.Equal(t, marketdata.DoubleField(tc.cash), row["fin_operating_cash_flow"])
			assert.Contains(t, row, "fin_net_profit_parent_ttm")
			assert.Contains(t, row, "fin_eps_basic_ttm")
			assert.Contains(t, row, "fin_net_profit_parent_q")
			assert.Contains(t, row, "fin_net_profit_parent_q_yoy")
			// 6 期样例缺少 2024 年同期，故 _ttm_yoy 为空、_q_yoy_prev（2026Q2 vs 2025Q2 需要 2025Q1，已缺失）也为空。
			assert.NotContains(t, row, "fin_net_profit_parent_ttm_yoy")
			assert.NotContains(t, row, "fin_net_profit_parent_q_yoy_prev")
		})
	}
}

func TestAnyTableFailureFailsTheWholeFetch(t *testing.T) {
	for _, table := range tables {
		t.Run(table, func(t *testing.T) {
			provider := newProvider(t, &recorded{fail: table})
			values, err := provider.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "600519.XSHG", Frequency: "1d", Start: day("2026-11-02"), End: day("2026-11-03")})
			require.ErrorIs(t, err, marketdata.ErrHTTPStatus)
			assert.Nil(t, values)
		})
	}
}

func TestMalformedResponseFails(t *testing.T) {
	for name, body := range map[string]string{
		"响应被截断":   `{"result":{"status":{"code":0},"data":{"report_list":{"20260930":{"publish_date":"20261031","data":[{"item_field":"BIZINCO"`,
		"接口报错":    `{"result":{"status":{"code":11},"data":null}}`,
		"科目值不是数字": `{"result":{"status":{"code":0},"data":{"report_list":{"20260930":{"publish_date":"20261031","data":[{"item_field":"BIZINCO","item_value":"--"}]}}}}}`,
		"披露日格式不对": `{"result":{"status":{"code":0},"data":{"report_list":{"20260930":{"publish_date":"2026-10-31","data":[]}}}}}`,
		"报告期格式不对": `{"result":{"status":{"code":0},"data":{"report_list":{"2026Q3":{"publish_date":"20261031","data":[]}}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, mergeTable(map[int]*report{}, "lrb", []byte(body)))
		})
	}
	// 没有报告期时 report_list 是空数组，不算错。
	reports := map[int]*report{}
	require.NoError(t, mergeTable(reports, "lrb", []byte(`{"result":{"status":{"code":0},"data":{"report_list":[]}}}`)))
	assert.Empty(t, reports)
}

func TestUnknownOrUnsupportedStockHasNoValue(t *testing.T) {
	handler := &recorded{}
	provider := newProvider(t, handler)
	assert.Empty(t, fetch(t, provider, "301999.XSHE", "2026-11-02", "2026-11-03"), "来源没有这只股票")
	assert.Len(t, handler.requests, 3)
	assert.Empty(t, fetch(t, provider, "920992.XBSE", "2026-11-02", "2026-11-03"), "北交所不支持")
	assert.Len(t, handler.requests, 3, "不支持的标的不发请求")
}

// 实时取 12 期；补采取“区间起点到现在跨的季度数 + 12”期，一次请求不翻页；请求带 Accept-Encoding: gzip。
func TestRequestAsksForEnoughPeriodsInOnePage(t *testing.T) {
	handler := &recorded{}
	provider := newProvider(t, handler)
	fetch(t, provider, "600519.XSHG", "2026-11-10", "2026-11-11")
	fetch(t, provider, "600519.XSHG", "2025-11-11", "2026-11-11")
	require.Len(t, handler.requests, 6)
	for index, req := range handler.requests {
		query := req.URL.Query()
		assert.Equal(t, "/cn/api/openapi.php/CompanyFinanceService.getFinanceReport2022", req.URL.Path)
		assert.Equal(t, "sh600519", query.Get("paperCode"))
		assert.Equal(t, tables[index%3], query.Get("source"))
		assert.Equal(t, "0", query.Get("type"))
		assert.Equal(t, "1", query.Get("page"))
		assert.Equal(t, "gzip", req.Header.Get("Accept-Encoding"))
		if index < 3 {
			assert.Equal(t, "12", query.Get("num"), "实时")
		} else {
			assert.Equal(t, "16", query.Get("num"), "补一年")
		}
	}
	assert.Equal(t, 12, periodCount(time.Time{}, day("2026-11-11")))
	assert.Equal(t, 12, periodCount(day("2026-12-01"), day("2026-11-11")))
	assert.Equal(t, 13, periodCount(day("2026-10-31"), day("2026-11-11")))
	assert.Equal(t, 32, periodCount(day("2021-11-11"), day("2026-11-11")))
}

func TestFieldSpecs(t *testing.T) {
	specs := New(Config{}).FieldSpecs()
	// 1 报告期 + 25 原科目 + 11 累计科目 × 5 种派生口径 = 81。
	require.Len(t, specs, 81)
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		assert.False(t, seen[spec.ID], "重复字段 %s", spec.ID)
		seen[spec.ID] = true
		assert.Equal(t, "prev", spec.Fill, spec.ID)
		assert.Equal(t, []string{"1d"}, spec.Frequencies, spec.ID)
		if spec.ID == FieldReportPeriod {
			assert.Equal(t, marketdata.FieldTypeInt, spec.Type)
		} else {
			assert.Equal(t, marketdata.FieldTypeDouble, spec.Type, spec.ID)
		}
	}
	for _, id := range []string{
		"fin_capex", "fin_capex_ttm", "fin_capex_q", "fin_capex_q_yoy", "fin_capex_q_yoy_prev", "fin_capex_ttm_yoy",
		"fin_financing_cash_flow_q", "fin_cash_from_sales_q_yoy", "fin_cash_paid_goods_ttm_yoy",
		"fin_cash", "fin_short_borrowings", "fin_long_borrowings", "fin_bonds_payable",
		"fin_lease_liabilities", "fin_noncurrent_due_1y", "fin_minority_equity",
		"fin_current_assets", "fin_current_liabilities", "fin_fixed_assets", "fin_preferred_stock",
	} {
		assert.True(t, seen[id], "缺少字段 %s", id)
	}
	// 时点科目（含优先股）不应有派生口径。
	for _, id := range []string{"fin_cash_q", "fin_cash_ttm", "fin_preferred_stock_ttm", "fin_preferred_stock_q"} {
		assert.False(t, seen[id], "时点科目不应有 %s", id)
	}
	require.NoError(t, New(Config{}).Descriptor().Validate())
}

// 0.3 录制样例覆盖四类行业模板的 15 个新增科目（一般工商业、银行含优先股、保险、券商）。
func TestNew15FieldsAcrossIndustryTemplates(t *testing.T) {
	provider := newProvider(t, &recorded{})

	t.Run("一般工商业（宁德时代）", func(t *testing.T) {
		row := fetch(t, provider, "300750.XSHE", "2026-11-02", "2026-11-03")[day("2026-11-02")]
		assert.EqualValues(t, 20260930, period(row))
		assert.Equal(t, marketdata.DoubleField(42167472000), row["fin_capex"])
		assert.Equal(t, marketdata.DoubleField(35239952000), row["fin_financing_cash_flow"])
		assert.Equal(t, marketdata.DoubleField(407231456000), row["fin_cash_from_sales"])
		assert.Equal(t, marketdata.DoubleField(296207196000), row["fin_cash_paid_goods"])
		assert.Equal(t, marketdata.DoubleField(369813786000), row["fin_cash"])
		assert.Equal(t, marketdata.DoubleField(39897579000), row["fin_short_borrowings"])
		assert.Equal(t, marketdata.DoubleField(76354823000), row["fin_long_borrowings"])
		assert.Equal(t, marketdata.DoubleField(52737747000), row["fin_bonds_payable"])
		assert.Equal(t, marketdata.DoubleField(4064886000), row["fin_lease_liabilities"])
		assert.Equal(t, marketdata.DoubleField(16871100000), row["fin_noncurrent_due_1y"])
		assert.Equal(t, marketdata.DoubleField(36335776000), row["fin_minority_equity"])
		assert.Equal(t, marketdata.DoubleField(767131309000), row["fin_current_assets"])
		assert.Equal(t, marketdata.DoubleField(489179703000), row["fin_current_liabilities"])
		assert.Equal(t, marketdata.DoubleField(184125947000), row["fin_fixed_assets"])
		assert.NotContains(t, row, "fin_preferred_stock")
		// 10 期样例具备 8 期以上历史，派生口径齐全。
		assert.Contains(t, row, "fin_capex_ttm")
		assert.Contains(t, row, "fin_capex_q")
		assert.Contains(t, row, "fin_capex_q_yoy")
		assert.Contains(t, row, "fin_capex_q_yoy_prev")
		assert.Contains(t, row, "fin_capex_ttm_yoy")
	})

	t.Run("银行含优先股（工商银行）", func(t *testing.T) {
		row := fetch(t, provider, "601398.XSHG", "2026-11-02", "2026-11-03")[day("2026-11-02")]
		assert.EqualValues(t, 20260930, period(row))
		assert.Equal(t, marketdata.DoubleField(3491400000000), row["fin_cash"], "银行取 CASHANDDEPOCENB")
		assert.Equal(t, marketdata.DoubleField(3007994000000), row["fin_bonds_payable"])
		assert.Equal(t, marketdata.DoubleField(29433000000), row["fin_minority_equity"])
		assert.Equal(t, marketdata.DoubleField(288593000000), row["fin_fixed_assets"], "银行取 FIXEDASSETOT")
		assert.Equal(t, marketdata.DoubleField(114927000000), row["fin_preferred_stock"], "优先股 PREST")
		assert.Equal(t, marketdata.DoubleField(30409000000), row["fin_capex"])
		assert.Equal(t, marketdata.DoubleField(636990000000), row["fin_financing_cash_flow"])
		for _, missing := range []string{"fin_cash_from_sales", "fin_cash_paid_goods", "fin_short_borrowings", "fin_long_borrowings", "fin_noncurrent_due_1y", "fin_current_assets", "fin_current_liabilities"} {
			assert.NotContains(t, row, missing, "银行无此科目 %s", missing)
		}
	})

	t.Run("保险（中国人寿）", func(t *testing.T) {
		row := fetch(t, provider, "601628.XSHG", "2026-11-02", "2026-11-03")[day("2026-11-02")]
		assert.Equal(t, marketdata.DoubleField(121512000000), row["fin_cash"])
		assert.Equal(t, marketdata.DoubleField(7000000), row["fin_short_borrowings"])
		assert.Equal(t, marketdata.DoubleField(92000000), row["fin_long_borrowings"])
		assert.Equal(t, marketdata.DoubleField(35007000000), row["fin_bonds_payable"])
		assert.Equal(t, marketdata.DoubleField(1383000000), row["fin_lease_liabilities"])
		assert.Equal(t, marketdata.DoubleField(14076000000), row["fin_minority_equity"])
		assert.Equal(t, marketdata.DoubleField(51028000000), row["fin_fixed_assets"])
		assert.Equal(t, marketdata.DoubleField(4329000000), row["fin_capex"])
		assert.Equal(t, marketdata.DoubleField(-149147000000), row["fin_financing_cash_flow"])
		assert.NotContains(t, row, "fin_current_assets")
		assert.NotContains(t, row, "fin_current_liabilities")
	})

	t.Run("券商（国泰海通）", func(t *testing.T) {
		row := fetch(t, provider, "601211.XSHG", "2026-11-02", "2026-11-03")[day("2026-11-02")]
		assert.Equal(t, marketdata.DoubleField(556875041472), row["fin_cash"])
		assert.Equal(t, marketdata.DoubleField(55265448550), row["fin_short_borrowings"])
		assert.Equal(t, marketdata.DoubleField(36611698825), row["fin_long_borrowings"])
		assert.Equal(t, marketdata.DoubleField(323237930165), row["fin_bonds_payable"])
		assert.Equal(t, marketdata.DoubleField(1757908984), row["fin_lease_liabilities"])
		assert.Equal(t, marketdata.DoubleField(14829109087), row["fin_minority_equity"])
		assert.Equal(t, marketdata.DoubleField(18822875675), row["fin_fixed_assets"])
		assert.Equal(t, marketdata.DoubleField(1291956646), row["fin_capex"])
		assert.Equal(t, marketdata.DoubleField(52687131413), row["fin_financing_cash_flow"])
		assert.NotContains(t, row, "fin_cash_from_sales")
		assert.NotContains(t, row, "fin_noncurrent_due_1y")
	})
}

// 覆盖 D5 派生口径的全部边界：一季报、年报、年报与一季报同日生效时上一期取年报、上年同期缺失、分母 <= 0、某期未生效、非季度末。
func TestDerivedMetricsEdgeCases(t *testing.T) {
	mk := func(p, disclosed int, rev, prof float64) *report {
		return &report{period: p, disclosed: disclosed, values: map[string]float64{
			"fin_revenue":           rev,
			"fin_net_profit_parent": prof,
		}}
	}
	// 构造 2023Q1～2025Q1 共 9 期报表，其中 2024 年报与 2025 一季报同在 2025-04-30 生效（同日披露 2025-04-29）。
	reports := map[int]*report{
		20230331: mk(20230331, 20230428, 100, 10),
		20230630: mk(20230630, 20230828, 220, 25),
		20230930: mk(20230930, 20231028, 350, 40),
		20231231: mk(20231231, 20240420, 500, 30), // 2023Q4 单季利润 = 30 - 40 = -10（负分母场景）
		20240331: mk(20240331, 20240428, 120, 0),  // 2024Q1 单季利润 = 0（零分母场景）
		20240630: mk(20240630, 20240828, 260, 20),
		20240930: mk(20240930, 20241028, 420, 50),
		20241231: mk(20241231, 20250429, 600, 80), // 2024Q4 单季收入 = 600-420=180, 单季利润 = 80-50=30
		20250331: mk(20250331, 20250429, 150, 15), // 与 2024 年报同日披露
	}

	// 1. 年报与一季报同日生效（2025-04-30 起）：current 为 20250331，上一报告期应是 20241231（年报 Q4）而非 20240930。
	row := fieldsOn(reports, 20250430)
	require.NotNil(t, row)
	assert.EqualValues(t, 20250331, period(row))
	// 2025Q1 单季收入就是累计值 150；同比 = 150/120 - 1 = 0.25。
	assert.InDelta(t, 150, row["fin_revenue_q"].Double, 1e-9)
	assert.InDelta(t, 150.0/120.0-1, row["fin_revenue_q_yoy"].Double, 1e-9)
	// 上一期 2024Q4 单季收入 = 180，2023Q4 单季收入 = 500 - 350 = 150 -> _q_yoy_prev = 180/150 - 1 = 0.20。
	assert.InDelta(t, 180.0/150.0-1, row["fin_revenue_q_yoy_prev"].Double, 1e-9)
	// TTM(2025Q1) = 150 + 600 - 120 = 630; TTM(2024Q1) = 120 + 500 - 100 = 520 -> _ttm_yoy = 630/520 - 1。
	assert.InDelta(t, 630, row["fin_revenue_ttm"].Double, 1e-9)
	assert.InDelta(t, 630.0/520.0-1, row["fin_revenue_ttm_yoy"].Double, 1e-9)

	// 分母 <= 0：2024Q1 利润为 0 -> 2025Q1 _q_yoy 留空；2023Q4 利润为 -10 -> 2024Q4 _q_yoy（即 2025Q1 的 _q_yoy_prev）留空。
	assert.InDelta(t, 15, row["fin_net_profit_parent_q"].Double, 1e-9)
	assert.NotContains(t, row, "fin_net_profit_parent_q_yoy", "上年同期单季为 0 时同比留空")
	assert.NotContains(t, row, "fin_net_profit_parent_q_yoy_prev", "上一期上年同期单季 < 0 时同比留空")
	// TTM(2025Q1) 利润 = 15 + 80 - 0 = 95; TTM(2024Q1) 利润 = 0 + 30 - 10 = 20 > 0 -> _ttm_yoy = 95/20 - 1 = 3.75。
	assert.InDelta(t, 95.0/20.0-1, row["fin_net_profit_parent_ttm_yoy"].Double, 1e-9)

	// 2. 年报单独生效时（2024-04-21，2024Q1 尚未披露，2023 年报已披露）：
	// 2023 年报单季收入 = 500 - 350 = 150；缺 2022 年同期，故 _q_yoy、_q_yoy_prev、_ttm_yoy 留空。
	annualRow := fieldsOn(reports, 20240421)
	assert.EqualValues(t, 20231231, period(annualRow))
	assert.InDelta(t, 150, annualRow["fin_revenue_q"].Double, 1e-9)
	assert.InDelta(t, 500, annualRow["fin_revenue_ttm"].Double, 1e-9)
	assert.NotContains(t, annualRow, "fin_revenue_q_yoy")
	assert.NotContains(t, annualRow, "fin_revenue_q_yoy_prev")
	assert.NotContains(t, annualRow, "fin_revenue_ttm_yoy")

	// 3. 某期未生效：若 20241231 推迟到 2025-05-05 披露，在 2025-04-30 当天 20250331 已生效但 20241231 未生效，
	// 依赖 20241231 的 _ttm、_ttm_yoy、_q_yoy_prev 必须留空，不依赖它的 _q 与 _q_yoy 仍正常出值。
	delayed := map[int]*report{}
	for k, v := range reports {
		cp := *v
		delayed[k] = &cp
	}
	delayed[20241231].disclosed = 20250505
	delayedRow := fieldsOn(delayed, 20250430)
	assert.EqualValues(t, 20250331, period(delayedRow))
	assert.InDelta(t, 150, delayedRow["fin_revenue_q"].Double, 1e-9)
	assert.InDelta(t, 150.0/120.0-1, delayedRow["fin_revenue_q_yoy"].Double, 1e-9)
	assert.NotContains(t, delayedRow, "fin_revenue_ttm")
	assert.NotContains(t, delayedRow, "fin_revenue_ttm_yoy")
	assert.NotContains(t, delayedRow, "fin_revenue_q_yoy_prev")

	// 4. 分子为负、分母为正时应正常算出负同比。
	negCur := map[int]*report{
		20240331: mk(20240331, 20240420, 100, 20),
		20250331: mk(20250331, 20250420, 100, -10),
	}
	negRow := fieldsOn(negCur, 20250421)
	assert.InDelta(t, -10.0/20.0-1, negRow["fin_net_profit_parent_q_yoy"].Double, 1e-9)

	// 5. 非季度末报告期不输出派生口径。
	odd := map[int]*report{20250531: mk(20250531, 20250601, 100, 10)}
	oddRow := fieldsOn(odd, 20250602)
	assert.Equal(t, marketdata.DoubleField(100), oddRow["fin_revenue"])
	assert.NotContains(t, oddRow, "fin_revenue_q")
	assert.NotContains(t, oddRow, "fin_revenue_ttm")

	// 6. _ttm_yoy 分母 <= 0 时留空（上年同期 TTM 亏损或为 0）。
	negBaseTTM := map[int]*report{
		20231231: mk(20231231, 20240420, 500, -30),
		20241231: mk(20241231, 20250420, 600, 50),
	}
	negTTMRow := fieldsOn(negBaseTTM, 20250421)
	assert.InDelta(t, 50, negTTMRow["fin_net_profit_parent_ttm"].Double, 1e-9)
	assert.NotContains(t, negTTMRow, "fin_net_profit_parent_ttm_yoy", "上年同期 TTM <= 0 时 _ttm_yoy 留空")

	// 7. 年报与一季报同日披露当天（4 月 28 日，两期均未生效），实时请求 12 期（2026Q1～2023Q2）仍能为 2025Q3 算出 _ttm_yoy（需用到第 11 期 2023Q3）。
	sameDayReports := map[int]*report{
		20230630: mk(20230630, 20230828, 200, 20),
		20230930: mk(20230930, 20231028, 320, 32),
		20231231: mk(20231231, 20240420, 460, 46),
		20240331: mk(20240331, 20240428, 110, 11),
		20240630: mk(20240630, 20240828, 230, 23),
		20240930: mk(20240930, 20241028, 360, 36),
		20241231: mk(20241231, 20250420, 510, 51),
		20250331: mk(20250331, 20250428, 125, 12),
		20250630: mk(20250630, 20250828, 260, 26),
		20250930: mk(20250930, 20251028, 410, 41),
		20251231: mk(20251231, 20260428, 580, 58), // 与 2026Q1 同日披露，当天未生效
		20260331: mk(20260331, 20260428, 140, 14), // 当天未生效
	}
	assert.Len(t, sameDayReports, periodCount(day("2026-04-28"), day("2026-04-29")))
	disclosureDayRow := fieldsOn(sameDayReports, 20260428)
	assert.EqualValues(t, 20250930, period(disclosureDayRow))
	// TTM(2025Q3)=410+510-360=560; TTM(2024Q3)=360+460-320=500 -> 560/500 - 1 = 0.12
	assert.InDelta(t, 560.0/500.0-1, disclosureDayRow["fin_revenue_ttm_yoy"].Double, 1e-9)
}
