// Package sinahfq 从新浪取 A 股的后复权因子，作为日线与小时线的附加字段 adj_factor。
package sinahfq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
)

// FieldAdjFactor 是后复权因子的字段 ID。
const FieldAdjFactor = "adj_factor"

type Config struct {
	BaseURL    string
	HTTPClient *http.Client
	RateLimit  marketdata.RateLimitPolicy
}

type Provider struct {
	baseURL string
	http    *commonsrc.FieldHTTP
}

func New(cfg Config) *Provider {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://finance.sina.com.cn"
	}
	fallback := marketdata.RateLimitPolicy{RequestsPerSecond: 50, Burst: 20, MaxConcurrent: 16, Cooldown: time.Second, RequestTimeout: 5 * time.Second}
	return &Provider{baseURL: strings.TrimRight(cfg.BaseURL, "/"), http: commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 1<<20).WithSubjectNotFound()}
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{ID: "sina_hfq", SourceID: "hfq_http", DisplayName: "新浪复权因子", Hosts: []string{"finance.sina.com.cn"}, ProtocolVariant: "http", Transport: "https", Port: 443}
}

// FieldSpecs：后复权因子一旦写下就不再变（前复权每次除权都会改写全部历史），前复权价由因子表达式算。
func (p *Provider) FieldSpecs() []marketdata.FieldSpec {
	return []marketdata.FieldSpec{{ID: FieldAdjFactor, Name: "后复权因子", Group: marketdata.GroupAdjust, Type: marketdata.FieldTypeDouble, Fill: "prev", Frequencies: []string{"1d", "1h"}}}
}

type factor struct {
	date  int
	value float64
}

// FetchFields 给每根 K 线写“除权日期不晚于所属上海交易日的最后一条”的后复权因子。
// 日线键为交易日 UTC 零点；1h 键为交易时钟各小时桶开盘时刻，按所属上海交易日映射取值。来源没有这只股票时不出值。
func (p *Provider) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	freq := marketdata.FrequencyDay
	if raw := strings.TrimSpace(req.Frequency); raw != "" {
		parsed, err := marketdata.ParseFrequency(raw)
		if err != nil || (parsed != marketdata.FrequencyDay && parsed != marketdata.FrequencyHour) {
			return nil, fmt.Errorf("%w: sina_hfq 不支持 %s", marketdata.ErrUnsupportedFrequency, req.Frequency)
		}
		freq = parsed
	}
	symbol, ok := commonsrc.FieldSymbol(req.SubjectID)
	if !ok {
		return nil, nil
	}
	body, err := p.http.Get(ctx, p.baseURL+"/realstock/company/"+symbol+"/hfq.js")
	if errors.Is(err, commonsrc.ErrSubjectNotFound) {
		// 地址里带股票代码：404 就是新浪没有这只股票（新上市、退市），按没有值处理。
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("取 %s 复权因子：%w", symbol, err)
	}
	factors, err := parseFactors(body)
	if err != nil {
		return nil, fmt.Errorf("%w: 解析 %s 复权因子：%v", marketdata.ErrProtocol, symbol, err)
	}
	lookup := func(date int) (float64, bool) {
		// 第一条除权日期晚于这一天的位置，前一条就是要用的。
		index := sort.Search(len(factors), func(i int) bool { return factors[i].date > date })
		if index == 0 {
			return 0, false
		}
		return factors[index-1].value, true
	}
	values := make(map[time.Time]map[string]marketdata.FieldValue)
	if freq == marketdata.FrequencyHour {
		clock, err := markets.Clock("stockcn", string(freq))
		if err != nil {
			return nil, fmt.Errorf("构造 stockcn 1h 时钟：%w", err)
		}
		location, err := markets.Location("stockcn")
		if err != nil {
			return nil, fmt.Errorf("加载 stockcn 时区：%w", err)
		}
		bars, err := markets.SessionIntradayBars(clock, req.Start, req.End)
		if err != nil {
			return nil, fmt.Errorf("枚举 stockcn 1h 桶：%w", err)
		}
		for _, barStart := range bars {
			local := barStart.In(location)
			date := local.Year()*10000 + int(local.Month())*100 + local.Day()
			if value, ok := lookup(date); ok {
				values[barStart] = map[string]marketdata.FieldValue{FieldAdjFactor: marketdata.DoubleField(value)}
			}
		}
		return values, nil
	}
	for _, day := range commonsrc.DayKeys(req.Start, req.End) {
		if value, ok := lookup(commonsrc.DateInt(day)); ok {
			values[day] = map[string]marketdata.FieldValue{FieldAdjFactor: marketdata.DoubleField(value)}
		}
	}
	return values, nil
}

// parseFactors 解析 `var sh600519hfq={"total":33,"data":[{"d":"2026-06-26","f":"8.88"},...]} /* ... */`，按除权日期升序返回。
func parseFactors(body []byte) ([]factor, error) {
	start := bytes.IndexByte(body, '{')
	if start < 0 {
		return nil, fmt.Errorf("响应里没有 JSON")
	}
	var payload struct {
		Data []struct {
			Date   string `json:"d"`
			Factor string `json:"f"`
		} `json:"data"`
	}
	// 只解码第一个 JSON 值，后面还跟着一段注释。
	if err := json.NewDecoder(bytes.NewReader(body[start:])).Decode(&payload); err != nil {
		return nil, err
	}
	factors := make([]factor, 0, len(payload.Data))
	for _, item := range payload.Data {
		day, err := time.Parse("2006-01-02", strings.TrimSpace(item.Date))
		if err != nil {
			return nil, fmt.Errorf("除权日期 %q 无效", item.Date)
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(item.Factor), 64)
		if err != nil || value <= 0 {
			return nil, fmt.Errorf("%s 的因子 %q 无效", item.Date, item.Factor)
		}
		factors = append(factors, factor{date: commonsrc.DateInt(day), value: value})
	}
	sort.SliceStable(factors, func(i, j int) bool { return factors[i].date < factors[j].date })
	return factors, nil
}
