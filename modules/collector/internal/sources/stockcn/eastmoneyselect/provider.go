// Package eastmoneyselect 提供 A 股的股本、换手率、每股股利、是否 ST 和涨跌幅限制比例，作为日线的附加字段。
//
// 实时批次（FieldRequest.Realtime=true）向东方财富选股器取当日值（价格、市值、市盈率、股息率按盘中实时价计算，
// 这里只取和价格无关的股本、每股股利与 ST 标记）；其余批次（首次接入补历史、补采、强制重拉）改向新浪股本变动历史页
// 取总股本（TotalStock）与流通股本（LiuTongA），每股股利与是否 ST 补历史时留空。
// 涨跌幅限制比例（limit_pct）按板块对区间内每个交易日算出值，不依赖当日值接口有没有返回。
//
// 换手率（turnover_rate）不单独取数：用这一根日线的成交量（股）除以流通股本再乘 100（单位百分比）。实时批次的流通股本
// 来自选股器，与东方财富自己给的换手率口径相同；补历史用新浪的流通股本，个别股票与东方财富的流通股本口径不同（例如宁德时代
// 新浪多算约 3.5%），换手率随之偏小，与 float_shares 列本来的差别一致。
package eastmoneyselect

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
	"github.com/mooyang-code/moox/packages/stockquote"
)

const (
	FieldTotalShares      = "total_shares"
	FieldFloatShares      = "float_shares"
	FieldDividendPerShare = "dividend_per_share"
	FieldIsST             = "is_st"
	FieldLimitPct         = "limit_pct"
	// FieldTurnoverRate 是换手率，单位是百分比（0.90 表示 0.90%），分母是流通股本。
	FieldTurnoverRate = "turnover_rate"
)

type Config struct {
	BaseURL     string
	SinaBaseURL string
	HTTPClient  *http.Client
	RateLimit   marketdata.RateLimitPolicy
}

type Provider struct {
	baseURL     string
	sinaBaseURL string
	http        *commonsrc.FieldHTTP
	sinaHTTP    *commonsrc.FieldHTTP
}

func New(cfg Config) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://data.eastmoney.com"
	}
	if cfg.SinaBaseURL == "" {
		cfg.SinaBaseURL = defaultSinaBaseURL
	}
	// 2026-11-12 国内实测：单次 0.24 秒；八个函数共用一个出口、并发 64 时最慢 6.5 秒，所以单次超时取 10 秒。
	fallback := marketdata.RateLimitPolicy{RequestsPerSecond: 50, Burst: 20, MaxConcurrent: 16, Cooldown: time.Second, RequestTimeout: 10 * time.Second}
	client := commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 1<<20).WithHeaders(commonsrc.EastMoneyHeaders())
	sinaHeaders := map[string]string{
		"User-Agent": stockquote.BrowserUserAgent,
		"Referer":    "https://vip.stock.finance.sina.com.cn/",
		"Accept":     "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
	}
	sinaHTTP := commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 4<<20).WithHeaders(sinaHeaders)
	return &Provider{
		baseURL:     strings.TrimRight(cfg.BaseURL, "/"),
		sinaBaseURL: strings.TrimRight(cfg.SinaBaseURL, "/"),
		http:        client,
		sinaHTTP:    sinaHTTP,
	}
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              "eastmoney_select",
		SourceID:        "select_http",
		DisplayName:     "东方财富选股器",
		Hosts:           []string{"data.eastmoney.com", "vip.stock.finance.sina.com.cn"},
		ProtocolVariant: "http",
		Transport:       "https",
		Port:            443,
	}
}

func (p *Provider) FieldSpecs() []marketdata.FieldSpec {
	daily := []string{"1d"}
	return []marketdata.FieldSpec{
		{ID: FieldTotalShares, Name: "总股本", Group: marketdata.GroupTrading, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldFloatShares, Name: "流通股本", Group: marketdata.GroupTrading, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldDividendPerShare, Name: "每股股利", Group: marketdata.GroupTrading, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldIsST, Name: "是否 ST", Group: marketdata.GroupTrading, Type: marketdata.FieldTypeInt, Fill: "prev", Frequencies: daily},
		{ID: FieldLimitPct, Name: "涨跌幅限制比例", Group: marketdata.GroupTrading, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: daily},
		{ID: FieldTurnoverRate, Name: "换手率", Group: marketdata.GroupTrading, Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: daily},
	}
}

// DerivedFrom 实现 marketdata.FieldDeriver：换手率由流通股本算出。
func (p *Provider) DerivedFrom(field string) []string {
	if strings.EqualFold(strings.TrimSpace(field), FieldTurnoverRate) {
		return []string{FieldFloatShares}
	}
	return nil
}

// DeriveField 实现 marketdata.FieldDeriver：换手率 = 成交量（股）÷ 流通股本 × 100。
// 没有流通股本、流通股本不是正数或成交量无效时不出值。
func (p *Provider) DeriveField(field string, bar marketdata.NormalizedKline, values map[string]marketdata.FieldValue) (marketdata.FieldValue, bool) {
	if !strings.EqualFold(strings.TrimSpace(field), FieldTurnoverRate) {
		return marketdata.FieldValue{}, false
	}
	floatShares, ok := values[FieldFloatShares]
	if !ok || !(floatShares.Double > 0) || bar.Volume < 0 || math.IsNaN(bar.Volume) || math.IsInf(bar.Volume, 0) {
		return marketdata.FieldValue{}, false
	}
	return marketdata.DoubleField(bar.Volume / floatShares.Double * 100), true
}

type record struct {
	Code        string `json:"SECURITY_CODE"`
	Name        string `json:"SECURITY_NAME_ABBR"`
	Price       number `json:"NEW_PRICE"`
	TotalShares number `json:"TOTAL_SHARES"`
	FloatShares number `json:"FREE_SHARES"`
	Yield       number `json:"ZXGXL"`
	TradeDate   string `json:"MAX_TRADE_DATE"`
}

// number 是接口里的一个数值字段：数字或写成字符串的数字有值；null、"-"、非有限值等其他写法按没有值处理，不让整条响应解析失败。
type number struct {
	value float64
	ok    bool
}

func (n *number) UnmarshalJSON(raw []byte) error {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	*n = number{value: value, ok: err == nil && !math.IsNaN(value) && !math.IsInf(value, 0)}
	return nil
}

// limitPctFor 按板块返回 A 股常规涨跌幅限制比例：北交所 0.3，创业板与科创板 0.2，沪深主板 0.1。
// 是否 ST 不影响：沪深交易所修订的交易规则自 2026-07-06 起把主板风险警示股票的涨跌幅由 5% 调为 10%，
// 创业板、科创板的 ST 本来就与非 ST 相同。2026-07-06 之前主板 ST 的 0.05 不还原（补历史本来也拿不到当日是否 ST）。
func limitPctFor(board string) float64 {
	switch board {
	case stockquote.AShareBoardBSE:
		return 0.3
	case stockquote.AShareBoardChiNext, stockquote.AShareBoardSTAR:
		return 0.2
	default:
		return 0.1
	}
}

func wantsField(fields []string, id string) bool {
	if len(fields) == 0 {
		return true
	}
	for _, field := range fields {
		if strings.EqualFold(strings.TrimSpace(field), id) {
			return true
		}
	}
	return false
}

// FetchFields 按 FieldRequest.Realtime 分两条路：
//   - 实时批次（Realtime=true）：向东方财富选股器取当日值（股本、每股股利、是否 ST）；
//   - 其余批次（补历史、补采、强制重拉）：向新浪股本变动历史页取总股本（TotalStock）与流通股本（LiuTongA），
//     区间内每个交易日取变动日期不晚于它的最近一条；每股股利与是否 ST 留空。
//
// 无论哪条路，区间内每个交易日都按板块算出 limit_pct，不发请求、不依赖当日值接口有没有返回（含北交所 0.3）。
func (p *Provider) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	if !req.End.After(req.Start) {
		return nil, nil
	}
	board, err := stockquote.AShareBoardOf(req.SubjectID)
	if err != nil {
		return nil, nil
	}
	days := commonsrc.DayKeys(req.Start, req.End)
	if len(days) == 0 {
		return nil, nil
	}
	wantTotal := wantsField(req.Fields, FieldTotalShares)
	wantFloat := wantsField(req.Fields, FieldFloatShares)
	wantDiv := wantsField(req.Fields, FieldDividendPerShare)
	wantST := wantsField(req.Fields, FieldIsST)
	wantLimit := wantsField(req.Fields, FieldLimitPct)

	result := make(map[time.Time]map[string]marketdata.FieldValue, len(days))
	setValue := func(day time.Time, id string, value marketdata.FieldValue) {
		row := result[day]
		if row == nil {
			row = make(map[string]marketdata.FieldValue)
			result[day] = row
		}
		row[id] = value
	}
	fillDefaultLimit := func() {
		if !wantLimit {
			return
		}
		pct := marketdata.DoubleField(limitPctFor(board))
		for _, day := range days {
			setValue(day, FieldLimitPct, pct)
		}
	}

	// 北交所不支持东财选股器与新浪股本历史页，不发请求；但 limit_pct 仍按板块给出 0.3。
	symbol, ok := commonsrc.FieldSymbol(req.SubjectID)
	if !ok {
		fillDefaultLimit()
		if len(result) == 0 {
			return nil, nil
		}
		return result, nil
	}

	if !req.Realtime {
		return p.fetchHistorical(ctx, symbol[2:], board, days, wantTotal, wantFloat, wantLimit)
	}

	needEastMoney := wantTotal || wantFloat || wantDiv || wantST
	if !needEastMoney {
		fillDefaultLimit()
		if len(result) == 0 {
			return nil, nil
		}
		return result, nil
	}

	query := url.Values{
		"sty":    {"SECURITY_CODE,SECURITY_NAME_ABBR,NEW_PRICE,TOTAL_SHARES,FREE_SHARES,ZXGXL,MAX_TRADE_DATE"},
		"filter": {`(SECURITY_CODE="` + symbol[2:] + `")`},
		"p":      {"1"}, "ps": {"50"}, "source": {"SELECT_SECURITIES"}, "client": {"WEB"},
	}
	body, found, err := p.http.Get(ctx, p.baseURL+"/dataapi/xuangu/list?"+query.Encode())
	if err != nil {
		return nil, fmt.Errorf("取 %s 股本：%w", req.SubjectID, err)
	}
	if !found {
		// 接口地址是固定的，股票代码在参数里；查不到股票时返回的是 200。404 说明接口本身不可用。
		return nil, fmt.Errorf("取 %s 股本：%w", req.SubjectID, marketdata.HTTPStatusError(http.StatusNotFound))
	}
	item, err := parseRecord(body)
	if err != nil {
		return nil, fmt.Errorf("%w: 解析 %s 股本：%v", marketdata.ErrProtocol, req.SubjectID, err)
	}
	if item == nil {
		fillDefaultLimit()
		if len(result) == 0 {
			return nil, nil
		}
		return result, nil
	}
	if strings.TrimSpace(item.Code) != symbol[2:] {
		return nil, fmt.Errorf("%w: 查 %s 返回的是 %q 的记录", marketdata.ErrProtocol, req.SubjectID, item.Code)
	}
	day, err := time.Parse("2006-01-02", firstN(strings.TrimSpace(item.TradeDate), 10))
	if err != nil {
		return nil, fmt.Errorf("%w: %s 的交易日期 %q 无效", marketdata.ErrProtocol, req.SubjectID, item.TradeDate)
	}
	if day.Before(req.Start.UTC().Truncate(24 * time.Hour)) {
		// 普通错误，不用 ErrNoClosedBar：避免上游当作“行情源确认没有这根 K 线”记成已确认缺失。
		return nil, fmt.Errorf("选股器的数据还停在 %s，没有更新到 %s", day.Format("2006-01-02"), req.Start.UTC().Format("2006-01-02"))
	}
	fillDefaultLimit()
	if !day.Before(req.End) {
		if len(result) == 0 {
			return nil, nil
		}
		return result, nil
	}
	if wantTotal && item.TotalShares.ok && item.TotalShares.value > 0 {
		setValue(day, FieldTotalShares, marketdata.DoubleField(item.TotalShares.value))
	}
	if wantFloat && item.FloatShares.ok && item.FloatShares.value > 0 {
		setValue(day, FieldFloatShares, marketdata.DoubleField(item.FloatShares.value))
	}
	if wantDiv && item.Yield.ok && item.Yield.value >= 0 && item.Price.ok && item.Price.value > 0 {
		setValue(day, FieldDividendPerShare, marketdata.DoubleField(item.Yield.value/100*item.Price.value))
	}
	if name := strings.TrimSpace(item.Name); name != "" && wantST {
		st := int64(0)
		if strings.Contains(strings.ToUpper(name), "ST") {
			st = 1
		}
		setValue(day, FieldIsST, marketdata.IntField(st))
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

func (p *Provider) fetchHistorical(ctx context.Context, code, board string, days []time.Time, wantTotal, wantFloat, wantLimit bool) (map[time.Time]map[string]marketdata.FieldValue, error) {
	var (
		totalChanges []shareChange
		floatChanges []shareChange
		err          error
	)
	if wantTotal {
		totalChanges, err = p.fetchSinaShareHistory(ctx, code, sinaStockTypeTotal)
		if err != nil {
			return nil, err
		}
	}
	if wantFloat {
		floatChanges, err = p.fetchSinaShareHistory(ctx, code, sinaStockTypeFloat)
		if err != nil {
			return nil, err
		}
	}
	result := make(map[time.Time]map[string]marketdata.FieldValue, len(days))
	defaultLimit := marketdata.DoubleField(limitPctFor(board))
	for _, day := range days {
		date := commonsrc.DateInt(day)
		row := make(map[string]marketdata.FieldValue, 3)
		if wantTotal {
			if val, ok := shareOn(totalChanges, date); ok {
				row[FieldTotalShares] = marketdata.DoubleField(val)
			}
		}
		if wantFloat {
			if val, ok := shareOn(floatChanges, date); ok {
				row[FieldFloatShares] = marketdata.DoubleField(val)
			}
		}
		if wantLimit {
			row[FieldLimitPct] = defaultLimit
		}
		if len(row) > 0 {
			result[day] = row
		}
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

// parseRecord 解析选股器响应里的第一条记录；查不到这只股票（data 为空）返回 nil。success 不为 true 是结构性错误。
func parseRecord(body []byte) (*record, error) {
	var payload struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Result  *struct {
			Data []record `json:"data"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if !payload.Success {
		return nil, fmt.Errorf("接口返回失败：%s", payload.Message)
	}
	if payload.Result == nil || len(payload.Result.Data) == 0 {
		return nil, nil
	}
	return &payload.Result.Data[0], nil
}

func firstN(value string, n int) string {
	if len(value) > n {
		return value[:n]
	}
	return value
}
