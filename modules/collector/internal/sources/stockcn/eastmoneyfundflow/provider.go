// Package eastmoneyfundflow 从东方财富接口取沪深两市大盘五档资金流向，作为 A 股日线的市场级附加字段。
//
// 接口返回最近约 120 个交易日的沪深合并资金流向（主力、超大单、大单、中单、小单净流入额与净占比）。
// 每个函数实例内按 sync.Mutex + loaded 仅发 1 次 HTTP 请求，随后广播到该次调用覆盖的全部沪深股票日线行。
package eastmoneyfundflow

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
	"github.com/mooyang-code/moox/packages/marketcalendar"
)

const (
	FieldMainNetInflow            = "mkt_main_net_inflow"
	FieldMainNetInflowRatio       = "mkt_main_net_inflow_ratio"
	FieldSuperLargeNetInflow      = "mkt_super_large_net_inflow"
	FieldSuperLargeNetInflowRatio = "mkt_super_large_net_inflow_ratio"
	FieldLargeNetInflow           = "mkt_large_net_inflow"
	FieldLargeNetInflowRatio      = "mkt_large_net_inflow_ratio"
	FieldMidNetInflow             = "mkt_mid_net_inflow"
	FieldMidNetInflowRatio        = "mkt_mid_net_inflow_ratio"
	FieldRetailNetInflow          = "mkt_retail_net_inflow"
	FieldRetailNetInflowRatio     = "mkt_retail_net_inflow_ratio"
)

const minColumns = 11

type columnSpec struct {
	index int
	id    string
}

var flowColumns = []columnSpec{
	{index: 1, id: FieldMainNetInflow},
	{index: 6, id: FieldMainNetInflowRatio},
	{index: 5, id: FieldSuperLargeNetInflow},
	{index: 10, id: FieldSuperLargeNetInflowRatio},
	{index: 4, id: FieldLargeNetInflow},
	{index: 9, id: FieldLargeNetInflowRatio},
	{index: 3, id: FieldMidNetInflow},
	{index: 8, id: FieldMidNetInflowRatio},
	{index: 2, id: FieldRetailNetInflow},
	{index: 7, id: FieldRetailNetInflowRatio},
}

type Config struct {
	BaseURL    string
	HTTPClient *http.Client
	RateLimit  marketdata.RateLimitPolicy
}

type snapshot struct {
	byDay     map[time.Time]map[string]marketdata.FieldValue
	latestDay time.Time
}

type Provider struct {
	baseURL string
	http    *commonsrc.FieldHTTP

	// 一个实例（一次函数调用）内接口只请求一次，供本批次全部沪深股票复用；下载失败也记下来，不再重复轰炸东财。
	mu      sync.Mutex
	loaded  bool
	data    *snapshot
	loadErr error
}

func New(cfg Config) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://push2his.eastmoney.com"
	}
	fallback := marketdata.RateLimitPolicy{RequestsPerSecond: 1, Burst: 1, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: 10 * time.Second}
	client := commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 2<<20).WithHeaders(commonsrc.EastMoneyHeaders())
	return &Provider{baseURL: strings.TrimRight(cfg.BaseURL, "/"), http: client}
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              "eastmoney_fund_flow",
		SourceID:        "fund_flow_http",
		DisplayName:     "东方财富大盘资金流",
		Hosts:           []string{"push2his.eastmoney.com"},
		ProtocolVariant: "http",
		Transport:       "https",
		Port:            443,
	}
}

// FieldSpecs：市场级资金流在个股停牌日沿用前值（fill=prev），避免停牌日被误填为 0 干扰 scale。
func (p *Provider) FieldSpecs() []marketdata.FieldSpec {
	spec := func(id, name string) marketdata.FieldSpec {
		return marketdata.FieldSpec{ID: id, Name: name, Group: marketdata.GroupMarketFlow, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1d"}}
	}
	return []marketdata.FieldSpec{
		spec(FieldMainNetInflow, "大盘主力净流入额"),
		spec(FieldMainNetInflowRatio, "大盘主力净流入占比"),
		spec(FieldSuperLargeNetInflow, "大盘超大单净流入额"),
		spec(FieldSuperLargeNetInflowRatio, "大盘超大单净流入占比"),
		spec(FieldLargeNetInflow, "大盘大单净流入额"),
		spec(FieldLargeNetInflowRatio, "大盘大单净流入占比"),
		spec(FieldMidNetInflow, "大盘中单净流入额"),
		spec(FieldMidNetInflowRatio, "大盘中单净流入占比"),
		spec(FieldRetailNetInflow, "大盘小单净流入额"),
		spec(FieldRetailNetInflowRatio, "大盘小单净流入占比"),
	}
}

// FetchFields 返回 [Start, End) 内各交易日的大盘资金流。
// 请求区间内无 A 股交易日、或标的为北交所时留空不报错；若请求区间内最后一个交易日晚于接口已公布的最新交易日，
// 返回普通错误（严禁包 ErrNoClosedBar），避免写出空列或被补采误判为永久缺失。
func (p *Provider) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	if _, ok := commonsrc.FieldSymbol(req.SubjectID); !ok || !req.End.After(req.Start) {
		return nil, nil
	}
	days := commonsrc.DayKeys(req.Start, req.End)
	expectedLastDay, hasTradingDay, err := lastCNTradingDay(days)
	if err != nil {
		return nil, err
	}
	if !hasTradingDay {
		return nil, nil
	}
	snap, err := p.load(ctx)
	if err != nil {
		return nil, err
	}
	if snap.latestDay.Before(expectedLastDay) {
		// 普通错误，严禁包 ErrNoClosedBar：补采会把 ErrNoClosedBar 记成已确认缺失、不再补。
		return nil, fmt.Errorf("东方财富大盘资金流数据还停在 %s，尚未更新到 %s", snap.latestDay.Format("2006-01-02"), expectedLastDay.Format("2006-01-02"))
	}
	values := make(map[time.Time]map[string]marketdata.FieldValue)
	for _, day := range days {
		if row, ok := snap.byDay[day]; ok && len(row) > 0 {
			values[day] = maps.Clone(row)
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	return values, nil
}

func (p *Provider) load(ctx context.Context) (*snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return p.data, p.loadErr
	}
	snap, err := p.download(ctx)
	if err != nil && ctx.Err() != nil {
		// 当前标的上下文已撤销（例如其 K 线失败），不把这次取消缓存给后续标的。
		return nil, err
	}
	p.loaded, p.data, p.loadErr = true, snap, err
	return snap, err
}

func (p *Provider) download(ctx context.Context) (*snapshot, error) {
	query := url.Values{
		"lmt":     {"0"},
		"klt":     {"101"},
		"secid":   {"1.000001"},
		"secid2":  {"0.399001"},
		"fields1": {"f1,f2,f3,f7"},
		"fields2": {"f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61,f62,f63,f64,f65"},
	}
	body, found, err := p.http.Get(ctx, p.baseURL+"/api/qt/stock/fflow/daykline/get?"+query.Encode())
	if err != nil {
		return nil, fmt.Errorf("取东方财富大盘资金流：%w", err)
	}
	if !found {
		return nil, fmt.Errorf("取东方财富大盘资金流：%w", marketdata.HTTPStatusError(http.StatusNotFound))
	}
	snap, err := parseFundFlow(body)
	if err != nil {
		return nil, fmt.Errorf("%w: 解析东方财富大盘资金流：%v", marketdata.ErrProtocol, err)
	}
	return snap, nil
}

// parseFundFlow 解析大盘资金流响应，返回各交易日（UTC 零点）的字段映射及最新交易日。
// data 为空、代码不是 000001、klines 为空、列数不足 11 或日期格式无效均按结构性错误返回；单个非有限或无法解析的数值跳过。
func parseFundFlow(body []byte) (*snapshot, error) {
	var payload struct {
		Data *struct {
			Code   string   `json:"code"`
			Klines []string `json:"klines"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.Data == nil {
		return nil, fmt.Errorf("响应缺少 data")
	}
	if strings.TrimSpace(payload.Data.Code) != "000001" {
		return nil, fmt.Errorf("返回标的码为 %q，预期 000001", payload.Data.Code)
	}
	if len(payload.Data.Klines) == 0 {
		return nil, fmt.Errorf("klines 为空")
	}
	byDay := make(map[time.Time]map[string]marketdata.FieldValue, len(payload.Data.Klines))
	var latestDay time.Time
	for i, line := range payload.Data.Klines {
		cols := strings.Split(line, ",")
		if len(cols) < minColumns {
			return nil, fmt.Errorf("第 %d 行只有 %d 列，至少需要 %d 列", i+1, len(cols), minColumns)
		}
		day, err := time.Parse("2006-01-02", strings.TrimSpace(cols[0]))
		if err != nil {
			return nil, fmt.Errorf("第 %d 行交易日期 %q 无效", i+1, cols[0])
		}
		day = day.UTC()
		fields := make(map[string]marketdata.FieldValue, len(flowColumns))
		for _, col := range flowColumns {
			value, parseErr := strconv.ParseFloat(strings.TrimSpace(cols[col.index]), 64)
			if parseErr != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				continue
			}
			fields[col.id] = marketdata.DoubleField(value)
		}
		if len(fields) > 0 {
			byDay[day] = fields
			if day.After(latestDay) {
				latestDay = day
			}
		}
	}
	if len(byDay) == 0 || latestDay.IsZero() {
		return nil, fmt.Errorf("响应中没有有效资金流数值")
	}
	return &snapshot{byDay: byDay, latestDay: latestDay}, nil
}

// lastCNTradingDay 返回 days（升序 UTC 零点）中最后一个 A 股交易日；纯休市日区间返回 found=false。
func lastCNTradingDay(days []time.Time) (time.Time, bool, error) {
	if len(days) == 0 {
		return time.Time{}, false, nil
	}
	cal, err := marketcalendar.Load("cn_stock")
	if err != nil {
		return time.Time{}, false, fmt.Errorf("加载 A 股交易日历失败：%w", err)
	}
	for i := len(days) - 1; i >= 0; i-- {
		day := days[i].UTC()
		cd, err := marketcalendar.NewCivilDate(day.Year(), day.Month(), day.Day())
		if err != nil {
			return time.Time{}, false, err
		}
		status, statusErr := cal.Status(cd)
		if statusErr == nil {
			if status == marketcalendar.TradingDay {
				return day, true, nil
			}
			continue
		}
		// 若请求日期晚于内嵌日历覆盖终点，按周一至周五保守回退；早于日历起点则忽略。
		if cd.After(cal.LastDate()) && day.Weekday() != time.Saturday && day.Weekday() != time.Sunday {
			return day, true, nil
		}
	}
	return time.Time{}, false, nil
}
