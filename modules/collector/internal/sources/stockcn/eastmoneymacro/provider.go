// Package eastmoneymacro 从东方财富宏观数据中心取中国央行月度货币供应量（M0/M1/M2 余额及同比），作为 A 股日线的宏观附加字段。
//
// 接口不含真实发布日（REPORT_DATE 固定为统计月 1 日）。为防止前视偏差，统一约定每期自统计月次月 16 日起生效
// （例如 2026-10 自 2026-11-16 起生效，2025-12 自 2026-01-16 起生效），按生效日二分查找最新已生效统计期写入每个交易日。
// 每个函数实例内按 sync.Mutex + loaded 仅发 1 次 HTTP 请求，供本批次全部沪深股票复用。
package eastmoneymacro

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
)

const (
	FieldMoneyReportMonth = "cn_money_report_month"
	FieldM2Supply         = "cn_m2_supply"
	FieldM2YoY            = "cn_m2_yoy"
	FieldM1Supply         = "cn_m1_supply"
	FieldM1YoY            = "cn_m1_yoy"
	FieldM0Supply         = "cn_m0_supply"
	FieldM0YoY            = "cn_m0_yoy"
)

type Config struct {
	BaseURL    string
	HTTPClient *http.Client
	RateLimit  marketdata.RateLimitPolicy
}

// periodRecord 是一期月度货币供应量记录，按生效日（统计月次月 16 日，yyyymmdd）升序存储。
type periodRecord struct {
	effectiveDate int
	fields        map[string]marketdata.FieldValue
}

type Provider struct {
	baseURL string
	http    *commonsrc.FieldHTTP

	// 一个实例（一次函数调用）内接口只请求一次，供本批次全部沪深股票复用；下载失败也记下来。
	mu      sync.Mutex
	loaded  bool
	periods []periodRecord
	loadErr error
}

func New(cfg Config) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://datacenter-web.eastmoney.com"
	}
	fallback := marketdata.RateLimitPolicy{RequestsPerSecond: 1, Burst: 1, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: 10 * time.Second}
	client := commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 2<<20).WithHeaders(commonsrc.EastMoneyHeaders())
	return &Provider{baseURL: strings.TrimRight(cfg.BaseURL, "/"), http: client}
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              "eastmoney_macro_money",
		SourceID:        "macro_money_http",
		DisplayName:     "东方财富货币供应量",
		Hosts:           []string{"datacenter-web.eastmoney.com"},
		ProtocolVariant: "http",
		Transport:       "https",
		Port:            443,
	}
}

func (p *Provider) FieldSpecs() []marketdata.FieldSpec {
	daily := []string{"1d"}
	return []marketdata.FieldSpec{
		{ID: FieldMoneyReportMonth, Name: "货币统计月份", Group: marketdata.GroupMacro, Type: marketdata.FieldTypeInt, Fill: "prev", Frequencies: daily},
		{ID: FieldM2Supply, Name: "M2 货币供应量", Group: marketdata.GroupMacro, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldM2YoY, Name: "M2 同比增长", Group: marketdata.GroupMacro, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldM1Supply, Name: "M1 货币供应量", Group: marketdata.GroupMacro, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldM1YoY, Name: "M1 同比增长", Group: marketdata.GroupMacro, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldM0Supply, Name: "M0 货币供应量", Group: marketdata.GroupMacro, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldM0YoY, Name: "M0 同比增长", Group: marketdata.GroupMacro, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
	}
}

// FetchFields 对 [Start, End) 内每个日期按 effectiveDate <= DateInt(day) 二分查找最新一期货币供应量写入；
// 北交所标的或早于首期生效日（2008-02-16）的日期留空不报错。
func (p *Provider) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	if _, ok := commonsrc.FieldSymbol(req.SubjectID); !ok || !req.End.After(req.Start) {
		return nil, nil
	}
	periods, err := p.load(ctx)
	if err != nil {
		return nil, err
	}
	values := make(map[time.Time]map[string]marketdata.FieldValue)
	for _, day := range commonsrc.DayKeys(req.Start, req.End) {
		date := commonsrc.DateInt(day)
		idx := sort.Search(len(periods), func(i int) bool { return periods[i].effectiveDate > date })
		if idx == 0 {
			continue
		}
		values[day] = maps.Clone(periods[idx-1].fields)
	}
	if len(values) == 0 {
		return nil, nil
	}
	return values, nil
}

func (p *Provider) load(ctx context.Context) ([]periodRecord, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return p.periods, p.loadErr
	}
	periods, err := p.download(ctx)
	if err != nil && ctx.Err() != nil {
		// 当前标的上下文已撤销（例如其 K 线失败），不把这次取消缓存给后续标的。
		return nil, err
	}
	p.loaded, p.periods, p.loadErr = true, periods, err
	return periods, err
}

func (p *Provider) download(ctx context.Context) ([]periodRecord, error) {
	query := url.Values{
		"reportName":  {"RPT_ECONOMY_CURRENCY_SUPPLY"},
		"columns":     {"REPORT_DATE,BASIC_CURRENCY,BASIC_CURRENCY_SAME,CURRENCY,CURRENCY_SAME,FREE_CASH,FREE_CASH_SAME"},
		"pageNumber":  {"1"},
		"pageSize":    {"500"},
		"sortColumns": {"REPORT_DATE"},
		"sortTypes":   {"-1"},
		"source":      {"WEB"},
		"client":      {"WEB"},
	}
	body, found, err := p.http.Get(ctx, p.baseURL+"/api/data/v1/get?"+query.Encode())
	if err != nil {
		return nil, fmt.Errorf("取东方财富货币供应量：%w", err)
	}
	if !found {
		return nil, fmt.Errorf("取东方财富货币供应量：%w", marketdata.HTTPStatusError(http.StatusNotFound))
	}
	periods, err := parseMacroMoney(body)
	if err != nil {
		return nil, fmt.Errorf("%w: 解析东方财富货币供应量：%v", marketdata.ErrProtocol, err)
	}
	return periods, nil
}

// flexibleNumber 容错解析接口里的数值字段：数字或字符串数字有效，null / "-" / NaN / Inf 视为缺值。
type flexibleNumber struct {
	value float64
	ok    bool
}

func (n *flexibleNumber) UnmarshalJSON(raw []byte) error {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	*n = flexibleNumber{value: value, ok: err == nil && !math.IsNaN(value) && !math.IsInf(value, 0)}
	return nil
}

type rawMacroRow struct {
	ReportDate        string         `json:"REPORT_DATE"`
	BasicCurrency     flexibleNumber `json:"BASIC_CURRENCY"`
	BasicCurrencySame flexibleNumber `json:"BASIC_CURRENCY_SAME"`
	Currency          flexibleNumber `json:"CURRENCY"`
	CurrencySame      flexibleNumber `json:"CURRENCY_SAME"`
	FreeCash          flexibleNumber `json:"FREE_CASH"`
	FreeCashSame      flexibleNumber `json:"FREE_CASH_SAME"`
}

// parseMacroMoney 解析货币供应量响应并按生效日（统计月次月 16 日）升序排列。
func parseMacroMoney(body []byte) ([]periodRecord, error) {
	var payload struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Result  *struct {
			Pages int           `json:"pages"`
			Data  []rawMacroRow `json:"data"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if !payload.Success {
		return nil, fmt.Errorf("接口返回失败：%s", payload.Message)
	}
	if payload.Result == nil || len(payload.Result.Data) == 0 {
		return nil, fmt.Errorf("响应缺少货币供应量数据")
	}
	if payload.Result.Pages > 1 {
		return nil, fmt.Errorf("货币供应量响应共有 %d 页，超出单页拉取上限", payload.Result.Pages)
	}
	byMonth := make(map[int64]periodRecord, len(payload.Result.Data))
	for i, row := range payload.Result.Data {
		rawDate := strings.TrimSpace(row.ReportDate)
		if len(rawDate) < 10 || (len(rawDate) > 10 && rawDate[10] != ' ' && rawDate[10] != 'T') {
			return nil, fmt.Errorf("第 %d 行 REPORT_DATE %q 无效", i+1, row.ReportDate)
		}
		parsed, err := time.Parse("2006-01-02", rawDate[:10])
		if err != nil {
			return nil, fmt.Errorf("第 %d 行 REPORT_DATE %q 无效", i+1, row.ReportDate)
		}
		reportMonth := int64(parsed.Year()*100 + int(parsed.Month()))
		effYear, effMonth := parsed.Year(), int(parsed.Month())+1
		if effMonth > 12 {
			effYear++
			effMonth = 1
		}
		effectiveDate := effYear*10000 + effMonth*100 + 16

		fields := map[string]marketdata.FieldValue{
			FieldMoneyReportMonth: marketdata.IntField(reportMonth),
		}
		numericCount := 0
		addDouble := func(id string, num flexibleNumber) {
			if num.ok {
				fields[id] = marketdata.DoubleField(num.value)
				numericCount++
			}
		}
		addDouble(FieldM2Supply, row.BasicCurrency)
		addDouble(FieldM2YoY, row.BasicCurrencySame)
		addDouble(FieldM1Supply, row.Currency)
		addDouble(FieldM1YoY, row.CurrencySame)
		addDouble(FieldM0Supply, row.FreeCash)
		addDouble(FieldM0YoY, row.FreeCashSame)
		if numericCount == 0 {
			continue
		}
		byMonth[reportMonth] = periodRecord{
			effectiveDate: effectiveDate,
			fields:        fields,
		}
	}
	if len(byMonth) == 0 {
		return nil, fmt.Errorf("响应中没有有效货币供应量数值")
	}
	out := make([]periodRecord, 0, len(byMonth))
	for _, item := range byMonth {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].effectiveDate < out[j].effectiveDate })
	return out, nil
}
