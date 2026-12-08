// Package eastmoneyfundflow 从东方财富接口取沪深两市大盘五档资金流向，作为 A 股日线的市场级附加字段。
//
// 接口返回最近约 120 个交易日的沪深合并资金流向（主力、超大单、大单、中单、小单净流入额与净占比）。
// 接口是全市场一份、与标的无关：管线在每个批次开始时调一次 PrepareBatch，随后广播到这一批覆盖的全部沪深股票日线行。
// 补历史时一个批次只有一只股票，所以取成功的结果还会在函数实例内保留一段时间供后续批次复用（见 Cache）。
package eastmoneyfundflow

import (
	"context"
	"encoding/json"
	"errors"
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

const (
	// cacheTTL 要短：盘中取到的当日数值还不是终值，不能长期复用。
	cacheTTL = 10 * time.Minute
	// maxAttempts 与取数客户端的熔断次数一致，再多也会被熔断拒绝。
	maxAttempts       = 3
	defaultRetryDelay = 2 * time.Second
)

// Cache 在同一进程的多个批次之间复用取成功的大盘资金流；失败不缓存。
type Cache struct {
	mu        sync.Mutex
	data      *snapshot
	fetchedAt time.Time
}

// sharedCache 给访问默认地址的实例共用（函数实例热启动期间一直有效）。
var sharedCache = &Cache{}

func (c *Cache) load() *snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil || time.Since(c.fetchedAt) > cacheTTL {
		return nil
	}
	return c.data
}

func (c *Cache) store(data *snapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data, c.fetchedAt = data, time.Now()
}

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
	// Cache 不给时：默认地址共用进程级缓存，自定义地址各用各的。
	Cache *Cache
	// RetryDelay 是断连后重试的间隔，不给时用默认值。
	RetryDelay time.Duration
}

type snapshot struct {
	byDay     map[time.Time]map[string]marketdata.FieldValue
	latestDay time.Time
}

type Provider struct {
	baseURL    string
	http       *commonsrc.FieldHTTP
	cache      *Cache
	retryDelay time.Duration

	// data 是这一批的大盘资金流，由 PrepareBatch 在批次开始时写一次，之后只读（并发的 FetchFields 都在它之后）。
	// err 是那次取数的错误：留到 FetchFields 判过这只标的本来有没有值之后再报。
	data *snapshot
	err  error
}

func New(cfg Config) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://push2his.eastmoney.com"
		if cfg.Cache == nil {
			cfg.Cache = sharedCache
		}
	}
	if cfg.Cache == nil {
		cfg.Cache = &Cache{}
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = defaultRetryDelay
	}
	fallback := marketdata.RateLimitPolicy{RequestsPerSecond: 1, Burst: 1, MaxConcurrent: 1, Cooldown: time.Second, RequestTimeout: 10 * time.Second}
	client := commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 2<<20).WithHeaders(commonsrc.EastMoneyHeaders())
	return &Provider{baseURL: strings.TrimRight(cfg.BaseURL, "/"), http: client, cache: cfg.Cache, retryDelay: cfg.RetryDelay}
}

// 装配时按这个能力认出全市场一份的来源（见 marketwiring.FieldSources）：接口没实现上，管线就不会在批次开始时取。
var _ marketdata.BatchFieldSource = (*Provider)(nil)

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
	snap := p.data
	if snap == nil {
		if p.err != nil {
			return nil, p.err
		}
		return nil, fmt.Errorf("取东方财富大盘资金流：批次开始时没有取到全市场数据")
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

// PrepareBatch 准备这一批的大盘资金流（见 marketdata.BatchFieldSource）：全市场一份，缓存里有就不请求。
func (p *Provider) PrepareBatch(ctx context.Context, subjects []string) {
	if !commonsrc.AnyFieldSymbol(subjects) {
		return
	}
	if cached := p.cache.load(); cached != nil {
		p.data, p.err = cached, nil
		return
	}
	p.data, p.err = p.download(ctx)
	if p.err == nil {
		p.cache.store(p.data)
	}
}

// get 请求接口；连接被断开、超时这类没拿到响应的失败隔一会儿重试，对方明确回了状态码的不重试。
func (p *Provider) get(ctx context.Context, rawURL string) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		body, err := p.http.Get(ctx, rawURL)
		if err == nil {
			return body, nil
		}
		if _, answered := marketdata.HTTPStatus(err); answered || errors.Is(err, marketdata.ErrRateLimited) || attempt >= maxAttempts {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(p.retryDelay):
		}
	}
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
	body, err := p.get(ctx, p.baseURL+"/api/qt/stock/fflow/daykline/get?"+query.Encode())
	if err != nil {
		return nil, fmt.Errorf("取东方财富大盘资金流：%w", err)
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
