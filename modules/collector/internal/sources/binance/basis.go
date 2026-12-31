package binance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	binanceapi "github.com/mooyang-code/moox/modules/collector/internal/sources/binance/client"
)

var _ marketdata.FieldDeriver = (*MarketDataAdapter)(nil)

const (
	// defaultBasisRealtimeRetryDelay 是实时批次遇刚收盘目标根未返回或尚未收盘时的基础退避间隔。
	defaultBasisRealtimeRetryDelay = 300 * time.Millisecond
	// maxBasisRealtimeRetries 是实时批次针对未收盘/未返回目标根的最多重查次数（总尝试 = 1 + 2 = 3 次）。
	maxBasisRealtimeRetries = 2
	// basisTransientRetryDelay 是单页遇瞬时网络/5xx 时的单次重试间隔。
	basisTransientRetryDelay = 150 * time.Millisecond
)

// DerivedFrom 实现 marketdata.FieldDeriver：mark_basis 由本来源拉取的标记价格收盘价（__mark_close）与 K 线收盘价算出。
func (a *MarketDataAdapter) DerivedFrom(field string) []string {
	if !a.SupportsFundingRates() {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(field), domain.FieldMarkBasis) {
		return []string{marketfetch.DerivedInputMarkClose}
	}
	return nil
}

// DeriveField 实现 marketdata.FieldDeriver：mark_basis = (bar.Close - mark_close) / mark_close。
func (a *MarketDataAdapter) DeriveField(field string, bar marketdata.NormalizedKline, values map[string]marketdata.FieldValue) (marketdata.FieldValue, bool) {
	if !a.SupportsFundingRates() || !strings.EqualFold(strings.TrimSpace(field), domain.FieldMarkBasis) {
		return marketdata.FieldValue{}, false
	}
	mark, ok := values[marketfetch.DerivedInputMarkClose]
	if !ok || mark.Type != marketdata.FieldTypeDouble {
		return marketdata.FieldValue{}, false
	}
	return marketfetch.DeriveBasisRatio(bar.Close, mark.Double)
}

func (a *MarketDataAdapter) weightGovernor() *weightGovernor {
	if a != nil && a.weight != nil {
		return a.weight
	}
	return defaultWeightGovernor
}

func (a *MarketDataAdapter) activeFundingCache() *marketfetch.FundingCache {
	if a != nil && a.fundingCache != nil {
		return a.fundingCache
	}
	return a.FundingCache()
}

func (a *MarketDataAdapter) basisRetryDelay() time.Duration {
	if a != nil && a.realtimeRetryDelay > 0 {
		return a.realtimeRetryDelay
	}
	return defaultBasisRealtimeRetryDelay
}

func (a *MarketDataAdapter) fetchSwapFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	wantFunding := len(req.Fields) == 0 || domain.HasFundingField(req.Fields)
	wantPremium := domain.HasOutputField(req.Fields, domain.FieldPremiumIndex)
	wantMark := domain.HasOutputField(req.Fields, marketfetch.DerivedInputMarkClose)
	wantOI := domain.HasOutputField(req.Fields, domain.FieldOpenInterest)
	wantOIVal := domain.HasOutputField(req.Fields, domain.FieldOIValue)
	wantLSAcc := domain.HasOutputField(req.Fields, domain.FieldLSAccountRatio)
	wantTopLSAcc := domain.HasOutputField(req.Fields, domain.FieldTopLSAccountRatio)
	wantTopLSPos := domain.HasOutputField(req.Fields, domain.FieldTopLSPositionRatio)
	wantAnyOI := wantOI || wantOIVal || wantLSAcc || wantTopLSAcc || wantTopLSPos
	if !wantFunding && !wantPremium && !wantMark && !wantAnyOI {
		return map[time.Time]map[string]marketdata.FieldValue{}, nil
	}

	merged := map[time.Time]map[string]marketdata.FieldValue{}
	mergeField := func(barStart time.Time, fieldID string, value marketdata.FieldValue) {
		if merged[barStart] == nil {
			merged[barStart] = map[string]marketdata.FieldValue{}
		}
		merged[barStart][fieldID] = value
	}

	if wantFunding {
		cache := a.activeFundingCache()
		fundingValues, err := cache.FetchFields(ctx, req)
		if err != nil {
			return nil, err
		}
		for barStart, fields := range fundingValues {
			if merged[barStart] == nil {
				merged[barStart] = make(map[string]marketdata.FieldValue, len(fields))
			}
			maps.Copy(merged[barStart], fields)
		}
	}

	if wantPremium || wantMark || wantAnyOI {
		if err := validateBinanceRoute(req.MarketID, ""); err != nil {
			return nil, err
		}
		symbol := strings.ToUpper(strings.TrimSpace(req.ProviderSymbol))
		if symbol == "" {
			return nil, fmt.Errorf("%w: 币安永续附加字段缺少标的代码", marketdata.ErrInvalidRequest)
		}
		freq, err := marketdata.ParseFrequency(req.Frequency)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
		}
		if (wantPremium || wantMark) && !marketfetch.SupportsBasisFrequency(string(freq)) {
			return nil, fmt.Errorf("%w: 币安永续溢价/基差不支持频率 %s", marketdata.ErrUnsupportedFrequency, req.Frequency)
		}
		if wantAnyOI && !marketfetch.SupportsOIFrequency(string(freq)) {
			return nil, fmt.Errorf("%w: 币安永续持仓量/多空比不支持频率 %s", marketdata.ErrUnsupportedFrequency, req.Frequency)
		}
		start, end := req.Start.UTC(), req.End.UTC()
		if !end.After(start) {
			return nil, fmt.Errorf("%w: 币安永续附加字段查询区间为空", marketdata.ErrInvalidRequest)
		}
		if wantPremium {
			series, err := a.fetchIndexKlineSeries(ctx, symbol, freq, start, end, binanceapi.SwapPremiumIndexKlineEndpoint, req.Realtime)
			if err != nil {
				return nil, err
			}
			for barStart, val := range series {
				mergeField(barStart, domain.FieldPremiumIndex, marketdata.DoubleField(val))
			}
		}
		if wantMark {
			series, err := a.fetchIndexKlineSeries(ctx, symbol, freq, start, end, binanceapi.SwapMarkPriceKlineEndpoint, req.Realtime)
			if err != nil {
				return nil, err
			}
			for barStart, val := range series {
				mergeField(barStart, marketfetch.DerivedInputMarkClose, marketdata.DoubleField(val))
			}
		}
		if wantOI || wantOIVal {
			series, err := a.fetchOpenInterestSeries(ctx, symbol, freq, start, end, req.Realtime)
			if err != nil {
				return nil, err
			}
			for barStart, pt := range series {
				if wantOI {
					mergeField(barStart, domain.FieldOpenInterest, marketdata.DoubleField(pt.OpenInterest))
				}
				if wantOIVal {
					mergeField(barStart, domain.FieldOIValue, marketdata.DoubleField(pt.OIValue))
				}
			}
		}
		ratioTargets := []struct {
			want     bool
			fieldID  string
			endpoint string
			label    string
		}{
			{wantLSAcc, domain.FieldLSAccountRatio, binanceapi.SwapGlobalLongShortAccountRatioEndpoint, "全市场多空人数比"},
			{wantTopLSAcc, domain.FieldTopLSAccountRatio, binanceapi.SwapTopLongShortAccountRatioEndpoint, "大户多空人数比"},
			{wantTopLSPos, domain.FieldTopLSPositionRatio, binanceapi.SwapTopLongShortPositionRatioEndpoint, "大户多空持仓比"},
		}
		for _, target := range ratioTargets {
			if !target.want {
				continue
			}
			series, err := a.fetchLongShortRatioSeries(ctx, symbol, freq, start, end, target.endpoint, target.label, req.Realtime)
			if err != nil {
				return nil, err
			}
			for barStart, val := range series {
				mergeField(barStart, target.fieldID, marketdata.DoubleField(val))
			}
		}
	}

	return merged, nil
}

// fetchIndexKlineSeries 拉取 [start, end) 内已收盘的溢价指数或标记价格 K 线收盘值：
// 实时批次（realtime=true）遇目标根尚未收盘或暂未返回时在剩余预算内短暂重试，仍缺失则返回 ErrNoClosedBar，
// 绝不把刚收盘未就绪的根永久写成空列；历史回补允许上市前或确认缺失的根留空，但区间内显式返回未收盘根仍报错。
func (a *MarketDataAdapter) fetchIndexKlineSeries(ctx context.Context, symbol string, freq marketdata.Frequency, start, end time.Time, endpoint string, realtime bool) (map[time.Time]float64, error) {
	maxAttempts := 1
	if realtime {
		maxAttempts = 1 + maxBasisRealtimeRetries
	}
	retryDelay := a.basisRetryDelay()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		out, err := a.fetchIndexKlineSeriesOnce(ctx, symbol, freq, start, end, endpoint, realtime)
		if err == nil {
			return out, nil
		}
		if !realtime || !errors.Is(err, marketdata.ErrNoClosedBar) || attempt+1 >= maxAttempts {
			return nil, err
		}
		wait := retryDelay * time.Duration(attempt+1)
		if !sleepWithinBudget(ctx, wait) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%w: 币安 %s %s 目标根尚未收盘", marketdata.ErrNoClosedBar, endpoint, symbol)
}

// fetchIndexKlineSeriesOnce 向币安 U 本位永续分页拉取 [start, end) 内已收盘的溢价指数或标记价格 K 线收盘值。
// 按实际剩余根数定单页 limit（最多 1000），实时单根只花 1 权重；endTime 按闭区间传 end-1ms，返回结果严格过滤 [start, end) 与已收盘。
func (a *MarketDataAdapter) fetchIndexKlineSeriesOnce(ctx context.Context, symbol string, freq marketdata.Frequency, start, end time.Time, endpoint string, realtime bool) (map[time.Time]float64, error) {
	interval, err := binanceInterval(string(freq))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
	}
	step := freq.Duration()
	if step <= 0 {
		return nil, fmt.Errorf("%w: 币安永续溢价/基差不支持不定长周期 %s", marketdata.ErrUnsupportedFrequency, freq)
	}
	first := start.Truncate(step)
	if first.Before(start) {
		first = first.Add(step)
	}
	lastCompleteEnd := end.Truncate(step)
	if !lastCompleteEnd.After(first) {
		return map[time.Time]float64{}, nil
	}

	stepMS := step.Milliseconds()
	lastBarStartMS := lastCompleteEnd.Add(-step).UnixMilli()
	endTime := time.UnixMilli(end.UnixMilli() - 1).UTC()
	totalBars := int(lastCompleteEnd.Sub(first) / step)
	maxPages := totalBars/binanceapi.IndexKlinePageLimit + 3
	now := a.now().UTC()

	out := make(map[time.Time]float64, min(totalBars, binanceapi.IndexKlinePageLimit))
	var unclosedAt time.Time
	cursor := first.UnixMilli()
	for pages := 0; cursor <= lastBarStartMS; pages++ {
		if pages >= maxPages {
			return nil, fmt.Errorf("%w: 币安 %s %s %s 翻了 %d 页还没取完", marketdata.ErrProtocol, endpoint, symbol, freq, maxPages)
		}
		remaining := int((lastBarStartMS-cursor)/stepMS) + 1
		pageLimit := min(max(remaining, 1), binanceapi.IndexKlinePageLimit)
		rows, err := a.fetchIndexKlinePage(ctx, endpoint, &binanceapi.KlineRequest{
			Symbol:    symbol,
			Interval:  interval,
			Limit:     pageLimit,
			StartTime: time.UnixMilli(cursor).UTC(),
			EndTime:   endTime,
		})
		if err != nil {
			return nil, classifyIndexKlineError(err)
		}
		if len(rows) == 0 {
			break
		}
		maxOpenMS := int64(0)
		hasMax := false
		for _, row := range rows {
			if row == nil {
				return nil, fmt.Errorf("%w: 币安 %s 返回空 K 线行", marketdata.ErrProtocol, endpoint)
			}
			openMS := row.OpenTime.UnixMilli()
			if !hasMax || openMS > maxOpenMS {
				maxOpenMS = openMS
				hasMax = true
			}
			barStart := normalizeBarStart(row.OpenTime, freq)
			barEnd := freq.BarEnd(barStart)
			if barStart.Before(start) || barEnd.After(end) {
				continue
			}
			if !now.After(row.CloseTime) {
				unclosedAt = barStart
				continue
			}
			out[barStart] = row.Close
		}
		if !hasMax || maxOpenMS < cursor {
			return nil, fmt.Errorf("%w: 币安 %s 翻页没有往前（游标 %d，最晚 %d）", marketdata.ErrProtocol, endpoint, cursor, maxOpenMS)
		}
		if len(rows) < pageLimit {
			break
		}
		nextCursor := normalizeBarStart(time.UnixMilli(maxOpenMS).UTC(), freq).Add(step).UnixMilli()
		if nextCursor <= cursor {
			return nil, fmt.Errorf("%w: 币安 %s 翻页游标停滞（游标 %d，下页 %d）", marketdata.ErrProtocol, endpoint, cursor, nextCursor)
		}
		cursor = nextCursor
	}
	if !unclosedAt.IsZero() {
		return nil, fmt.Errorf("%w: 币安 %s %s %s 尚未收盘", marketdata.ErrNoClosedBar, endpoint, symbol, unclosedAt.Format(time.RFC3339))
	}
	if realtime {
		for ts := first; ts.Before(lastCompleteEnd); ts = ts.Add(step) {
			if _, present := out[ts]; !present {
				return nil, fmt.Errorf("%w: 币安 %s %s 实时目标根 %s 尚未返回", marketdata.ErrNoClosedBar, endpoint, symbol, ts.Format(time.RFC3339))
			}
		}
	}
	return out, nil
}

// fetchIndexKlinePage 按多域名顺序请求一页指数 K 线，受权重控制器约束；单域名遇瞬时网络/5xx 且预算允许时重试一次。
func (a *MarketDataAdapter) fetchIndexKlinePage(ctx context.Context, endpoint string, req *binanceapi.KlineRequest) ([]*binanceapi.IndexKline, error) {
	domains := a.klineCollector.client.SwapDomains()
	governor := a.weightGovernor()
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		for index, domain := range domains {
			if err := governor.Admit(ctx, domain); err != nil {
				return nil, err
			}
			attemptCtx, cancel := endpointAttemptContext(ctx, len(domains)-index)
			var rows []*binanceapi.IndexKline
			var err error
			switch endpoint {
			case binanceapi.SwapPremiumIndexKlineEndpoint:
				rows, err = a.klineCollector.swapAPI.GetPremiumIndexKlinesWithDomain(attemptCtx, req, domain)
			case binanceapi.SwapMarkPriceKlineEndpoint:
				rows, err = a.klineCollector.swapAPI.GetMarkPriceKlinesWithDomain(attemptCtx, req, domain)
			default:
				cancel()
				return nil, fmt.Errorf("%w: 不支持的币安指数 K 线端点 %s", marketdata.ErrInvalidRequest, endpoint)
			}
			cancel()
			if err == nil {
				return rows, nil
			}
			lastErr = err
			if ctx.Err() != nil {
				return nil, lastErr
			}
		}
		if attempt == 0 && isTransientBinanceError(lastErr) && sleepWithinBudget(ctx, min(a.basisRetryDelay(), basisTransientRetryDelay)) {
			continue
		}
		break
	}
	return nil, lastErr
}

func isTransientBinanceError(err error) bool {
	classified := classifyIndexKlineError(err)
	if errors.Is(classified, marketdata.ErrTimeout) {
		return true
	}
	var status *httpclient.StatusError
	return errors.As(err, &status) && status.StatusCode >= http.StatusInternalServerError
}

func classifyIndexKlineError(err error) error {
	if errors.Is(err, binanceapi.ErrMalformedResponse) {
		return fmt.Errorf("%w: %v", marketdata.ErrProtocol, err)
	}
	// 先按传输层/上下文/HTTP 状态归类：Go 的 http.Client.Do 在服务端断连时返回包装了 io.EOF 的 *url.Error
	// （同时实现 net.Error），若先判 io.EOF 会把瞬时断连误判成 ErrProtocol 并跳过单次重试。
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var statusErr *httpclient.StatusError
	if errors.As(err, &statusErr) {
		return classifyProviderError(err)
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) {
		return fmt.Errorf("%w: %v", marketdata.ErrTimeout, err)
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %v", marketdata.ErrProtocol, err)
	}
	return classifyProviderError(err)
}

func sleepWithinBudget(ctx context.Context, wait time.Duration) bool {
	if wait <= 0 {
		return ctx.Err() == nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
