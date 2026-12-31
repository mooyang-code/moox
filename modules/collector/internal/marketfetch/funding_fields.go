package marketfetch

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
)

// FundingFieldSpecs 是有资金费率能力的行情源作为附加字段来源提供的字段：
//   - funding_rate：结算时刻落在 [开始, 收盘) 内的费率之和；
//   - funding_count：结算时刻落在 [开始, 收盘) 内的有效资金费结算次数（不含分红调整，含 0 费率结算）。
//
// 支持 5m、15m、30m、1h、1d：1m 收盘时（整点后 1 分钟）结算记录多半还没进缓存；1w、1M 推送不支持，一次要取的数据也太多。
// fill=zero：没有结算的根写的是 0，因子引擎读列时没有这个属性就沿用上一根，会重复计费或误判结算频次。
func FundingFieldSpecs() []marketdata.FieldSpec {
	freqs := []string{"5m", "15m", "30m", "1h", "1d"}
	return []marketdata.FieldSpec{
		{ID: domain.FieldFundingRate, Name: "资金费率", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeDouble, Fill: "zero", Frequencies: freqs},
		{ID: domain.FieldFundingCount, Name: "资金费结算次数", Group: marketdata.GroupDerivatives, Type: marketdata.FieldTypeInt, Fill: "zero", Frequencies: freqs},
	}
}

// FetchFields 返回 [Start, End) 内每根 K 线的资金费附加字段（按 req.Fields 精确输出；未指定时输出全部资金费字段；本根没有结算为 0）。
// 实时批次读进程缓存，没就绪的小时槽按需补取，等不到就报错；补采、追赶、缺口修复按合约直接查区间。
// 区间里放不下完整一根（收盘晚于 End）时报错：不能把查不全的根当成“没有值”写成空列。
func (c *FundingCache) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	frequency, err := marketdata.ParseFrequency(req.Frequency)
	if err != nil {
		return nil, err
	}
	step := frequency.Duration()
	start, end := req.Start.UTC(), req.End.UTC()
	if step <= 0 || !end.After(start) {
		return nil, fmt.Errorf("资金费率查询区间为空")
	}
	wantRate := len(req.Fields) == 0 || domain.HasOutputField(req.Fields, domain.FieldFundingRate)
	wantCount := len(req.Fields) == 0 || domain.HasOutputField(req.Fields, domain.FieldFundingCount)
	if !wantRate && !wantCount {
		return map[time.Time]map[string]marketdata.FieldValue{}, nil
	}
	symbol := strings.ToUpper(strings.TrimSpace(req.ProviderSymbol))
	span := fmt.Sprintf("[%s, %s)", start.Format(time.RFC3339), end.Format(time.RFC3339))
	var sum func(barStart, barEnd time.Time) (float64, bool)
	var count func(barStart, barEnd time.Time) (int64, bool)
	if req.Realtime {
		if err := c.Await(ctx, start, end); err != nil {
			return nil, fmt.Errorf("等待资金费率小时槽 %s 就绪：%w", span, err)
		}
		sum = func(barStart, barEnd time.Time) (float64, bool) { return c.Sum(symbol, barStart, barEnd) }
		count = func(barStart, barEnd time.Time) (int64, bool) { return c.Count(symbol, barStart, barEnd) }
	} else {
		rates, err := c.Query(ctx, symbol, start, end)
		if err != nil {
			return nil, fmt.Errorf("查询 %s 资金费率 %s：%w", symbol, span, err)
		}
		sum = func(barStart, barEnd time.Time) (float64, bool) {
			return marketdata.SumFundingRates(rates, barStart, barEnd)[symbol], true
		}
		count = func(barStart, barEnd time.Time) (int64, bool) {
			return marketdata.CountFundingRates(rates, barStart, barEnd)[symbol], true
		}
	}
	values := make(map[time.Time]map[string]marketdata.FieldValue)
	first := start.Truncate(step)
	if first.Before(start) {
		first = first.Add(step)
	}
	for barStart := first; barStart.Before(end); barStart = barStart.Add(step) {
		barEnd := barStart.Add(step)
		if barEnd.After(end) {
			return nil, fmt.Errorf("K 线 [%s, %s) 超出资金费率查询区间 %s", barStart.Format(time.RFC3339), barEnd.Format(time.RFC3339), span)
		}
		fields := make(map[string]marketdata.FieldValue, 2)
		if wantRate {
			value, ok := sum(barStart, barEnd)
			if !ok {
				return nil, fmt.Errorf("K 线 [%s, %s) 超出资金费率查询区间 %s", barStart.Format(time.RFC3339), barEnd.Format(time.RFC3339), span)
			}
			fields[domain.FieldFundingRate] = marketdata.DoubleField(value)
		}
		if wantCount {
			cnt, ok := count(barStart, barEnd)
			if !ok {
				return nil, fmt.Errorf("K 线 [%s, %s) 超出资金费率查询区间 %s", barStart.Format(time.RFC3339), barEnd.Format(time.RFC3339), span)
			}
			fields[domain.FieldFundingCount] = marketdata.IntField(cnt)
		}
		values[barStart] = fields
	}
	return values, nil
}
