// Package sinamoneyflow 从新浪财经历史资金流接口取 A 股个股四档及合计净流入额，作为日线附加字段。
//
// 接口按成交额划分四档（公开口径：r0 单笔 ≥100 万、r1 20～100 万、r2 4～20 万、r3 <4 万），
// 实时每只股票取最近若干日，补历史按起点回溯一次取齐（超单页上限时自动翻页），单位元，停牌日 fill=zero。
package sinamoneyflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
)

const (
	FieldNet   = "ff_net"
	FieldR0Net = "ff_r0_net"
	FieldR1Net = "ff_r1_net"
	FieldR2Net = "ff_r2_net"
	FieldR3Net = "ff_r3_net"

	defaultPageSize = 1500
	defaultMaxPages = 3
	realtimeMinNum  = 10
)

type Config struct {
	BaseURL    string
	HTTPClient *http.Client
	RateLimit  marketdata.RateLimitPolicy
	Now        func() time.Time
	PageSize   int
	MaxPages   int
}

type Provider struct {
	baseURL  string
	http     *commonsrc.FieldHTTP
	now      func() time.Time
	pageSize int
	maxPages int
}

func New(cfg Config) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://vip.stock.finance.sina.com.cn"
	}
	fallback := marketdata.RateLimitPolicy{RequestsPerSecond: 25, Burst: 10, MaxConcurrent: 8, Cooldown: time.Second, RequestTimeout: 10 * time.Second}
	client := commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 4<<20).WithHeaders(commonsrc.SinaHeaders())
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pageSize := cfg.PageSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	maxPages := cfg.MaxPages
	if maxPages <= 0 {
		maxPages = defaultMaxPages
	}
	return &Provider{
		baseURL:  strings.TrimRight(cfg.BaseURL, "/"),
		http:     client,
		now:      nowFn,
		pageSize: pageSize,
		maxPages: maxPages,
	}
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              "sina_money_flow",
		SourceID:        "money_flow_http",
		DisplayName:     "新浪个股资金流",
		Hosts:           []string{"vip.stock.finance.sina.com.cn"},
		ProtocolVariant: "http",
		Transport:       "https",
		Port:            443,
	}
}

// FieldSpecs：个股资金净流入额为当日流量，停牌日补出的行填 0（fill=zero），与成交额、换手率一致。
func (p *Provider) FieldSpecs() []marketdata.FieldSpec {
	spec := func(id, name string) marketdata.FieldSpec {
		return marketdata.FieldSpec{ID: id, Name: name, Group: marketdata.GroupStockFlow, Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: []string{"1d"}}
	}
	return []marketdata.FieldSpec{
		spec(FieldNet, "资金净流入额"),
		spec(FieldR0Net, "特大单净流入额"),
		spec(FieldR1Net, "大单净流入额"),
		spec(FieldR2Net, "中单净流入额"),
		spec(FieldR3Net, "小单净流入额"),
	}
}

// FetchFields 返回 [Start, End) 内各交易日的个股资金净流入额（元）。
// 北交所或未上市/无记录的标的返回空不报错；响应结构异常、数值非法或接口 404 返回错误。
func (p *Provider) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	symbol, ok := commonsrc.FieldSymbol(req.SubjectID)
	if !ok || !req.End.After(req.Start) {
		return nil, nil
	}
	start := req.Start.UTC().Truncate(24 * time.Hour)
	num := p.initialNum(start, req.End.UTC(), req.Realtime)
	values := make(map[time.Time]map[string]marketdata.FieldValue)
	var prevOldest time.Time
	var newest time.Time
	upgraded := false
	for page := 1; page <= p.maxPages; page++ {
		endpoint := fmt.Sprintf("%s/quotes_service/api/json_v2.php/MoneyFlow.ssl_qsfx_lscjfb?page=%d&num=%d&sort=opendate&asc=0&daima=%s",
			p.baseURL, page, num, symbol)
		body, found, err := p.http.Get(ctx, endpoint)
		if err != nil {
			return nil, fmt.Errorf("取 %s 个股资金流：%w", req.SubjectID, err)
		}
		if !found {
			return nil, fmt.Errorf("取 %s 个股资金流：%w", req.SubjectID, marketdata.HTTPStatusError(http.StatusNotFound))
		}
		rows, err := parseMoneyFlow(body)
		if err != nil {
			return nil, fmt.Errorf("%w: 解析 %s 个股资金流：%v", marketdata.ErrProtocol, req.SubjectID, err)
		}
		if len(rows) == 0 {
			break
		}
		var oldest time.Time
		for _, row := range rows {
			if oldest.IsZero() || row.day.Before(oldest) {
				oldest = row.day
			}
			if newest.IsZero() || row.day.After(newest) {
				newest = row.day
			}
			if !row.day.Before(start) && row.day.Before(req.End) {
				values[row.day] = map[string]marketdata.FieldValue{
					FieldNet:   marketdata.DoubleField(row.net),
					FieldR0Net: marketdata.DoubleField(row.r0Net),
					FieldR1Net: marketdata.DoubleField(row.r1Net),
					FieldR2Net: marketdata.DoubleField(row.r2Net),
					FieldR3Net: marketdata.DoubleField(row.r3Net),
				}
			}
		}
		// 首请求用小 num 未覆盖到区间起点时，先升至完整 pageSize 从第 1 页重取，避免跨页改变 num 造成偏移跳行。
		if page == 1 && !upgraded && num < p.pageSize && oldest.After(start) && len(rows) == num {
			upgraded = true
			num = p.pageSize
			prevOldest = time.Time{}
			page = 0
			continue
		}
		// 已覆盖到区间起点或已是末页时停止翻页。
		if !oldest.After(start) || len(rows) < num {
			break
		}
		if !prevOldest.IsZero() && !oldest.Before(prevOldest) {
			return nil, fmt.Errorf("%w: 取 %s 个股资金流第 %d 页未推进", marketdata.ErrProtocol, req.SubjectID, page)
		}
		if page == p.maxPages {
			return nil, fmt.Errorf("%w: 取 %s 个股资金流翻页超过上限 %d 页仍未覆盖到 %s", marketdata.ErrProtocol, req.SubjectID, p.maxPages, start.Format("2006-01-02"))
		}
		prevOldest = oldest
	}
	if len(values) == 0 {
		if req.Realtime && !newest.IsZero() && newest.Before(start) {
			return nil, fmt.Errorf("新浪个股资金流数据还停在 %s，没有更新到 %s", newest.Format("2006-01-02"), start.Format("2006-01-02"))
		}
		return nil, nil
	}
	return values, nil
}

// initialNum 按区间起点距今的跨度估算首请求需要的条数：
// 新浪接口总是从最新交易日倒序返回，不能只看 End-Start，否则补早年历史块会漏掉全部目标日期。
func (p *Provider) initialNum(start, end time.Time, realtime bool) int {
	ref := p.now().UTC().Truncate(24 * time.Hour)
	if endDay := end.UTC().Truncate(24 * time.Hour); endDay.After(ref) {
		ref = endDay
	}
	spanDays := int(ref.Sub(start)/(24*time.Hour)) + 1
	if spanDays < 1 {
		spanDays = 1
	}
	if realtime && spanDays <= 7 {
		return min(realtimeMinNum, p.pageSize)
	}
	// A 股年交易日约 243 天（占比 < 5/7），加 30 天余量确保单次请求覆盖区间起点。
	need := spanDays*5/7 + 30
	if need < realtimeMinNum {
		need = realtimeMinNum
	}
	if need > p.pageSize {
		need = p.pageSize
	}
	return need
}

type moneyFlowRow struct {
	day   time.Time
	net   float64
	r0Net float64
	r1Net float64
	r2Net float64
	r3Net float64
}

type rawMoneyFlowRow struct {
	OpenDate  string      `json:"opendate"`
	NetAmount flexFloat64 `json:"netamount"`
	R0Net     flexFloat64 `json:"r0_net"`
	R1Net     flexFloat64 `json:"r1_net"`
	R2Net     flexFloat64 `json:"r2_net"`
	R3Net     flexFloat64 `json:"r3_net"`
}

// flexFloat64 兼容新浪返回字符串或数字两种 JSON 数值格式，严格拒绝空串、NaN、Inf 与非法文本。
type flexFloat64 struct {
	val float64
	set bool
}

func (f *flexFloat64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("数值为空")
	}
	var raw string
	if trimmed[0] == '"' {
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return err
		}
	} else {
		raw = string(trimmed)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("数值为空串")
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return fmt.Errorf("无效数值 %q", raw)
	}
	f.val = parsed
	f.set = true
	return nil
}

func parseMoneyFlow(body []byte) ([]moneyFlowRow, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("响应体为空")
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var raw []rawMoneyFlowRow
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, err
	}
	rows := make([]moneyFlowRow, 0, len(raw))
	for i, item := range raw {
		day, err := time.Parse("2006-01-02", strings.TrimSpace(item.OpenDate))
		if err != nil {
			return nil, fmt.Errorf("第 %d 行交易日期 %q 无效", i, item.OpenDate)
		}
		if !item.NetAmount.set || !item.R0Net.set || !item.R1Net.set || !item.R2Net.set || !item.R3Net.set {
			return nil, fmt.Errorf("第 %d 行（%s）缺少资金流字段", i, item.OpenDate)
		}
		rows = append(rows, moneyFlowRow{
			day:   day.UTC(),
			net:   item.NetAmount.val,
			r0Net: item.R0Net.val,
			r1Net: item.R1Net.val,
			r2Net: item.R2Net.val,
			r3Net: item.R3Net.val,
		})
	}
	return rows, nil
}
