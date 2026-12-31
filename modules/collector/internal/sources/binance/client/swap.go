package binance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-go/log"
)

// SwapAPI 永续合约 API
type SwapAPI struct {
	client *Client
}

// NewSwapAPI 创建永续合约 API
func NewSwapAPI(client *Client) *SwapAPI {
	return &SwapAPI{client: client}
}

// GetKline 获取永续合约K线数据
// API: GET https://fapi.binance.com/fapi/v1/klines
func (api *SwapAPI) GetKline(ctx context.Context, req *KlineRequest) ([]*Kline, error) {
	return api.GetKlineWithDomain(ctx, req, api.client.SwapDomain())
}

// GetKlineWithDomain 按显式指定的官方永续端点获取 K 线。
func (api *SwapAPI) GetKlineWithDomain(ctx context.Context, req *KlineRequest, domain string) ([]*Kline, error) {
	if api == nil || api.client == nil || req == nil {
		return nil, fmt.Errorf("永续合约 K 线请求无效")
	}
	params := url.Values{}
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = api.client.SwapDomain()
	}

	symbol := FormatSymbol(req.Symbol)
	params.Set("symbol", symbol)
	params.Set("interval", req.Interval)

	if req.Limit > 0 {
		params.Set("limit", strconv.Itoa(req.Limit))
	}
	if !req.StartTime.IsZero() {
		params.Set("startTime", strconv.FormatInt(req.StartTime.UnixMilli(), 10))
	}
	if !req.EndTime.IsZero() {
		params.Set("endTime", strconv.FormatInt(req.EndTime.UnixMilli(), 10))
	}

	var rawKlines []CandleStick
	err := retryBinance(ctx,
		func() error {
			return api.client.GetDirect(ctx, domain, SwapKlineEndpoint, params, &rawKlines)
		},
	)
	if err != nil {
		return nil, fmt.Errorf("获取永续合约K线失败: %w", err)
	}

	klines := make([]*Kline, 0, len(rawKlines))
	for _, raw := range rawKlines {
		kline, err := raw.ToKline()
		if err != nil {
			return nil, fmt.Errorf("转换K线数据失败: %w", err)
		}
		klines = append(klines, kline)
	}

	return klines, nil
}

// GetExchangeInfo 获取永续合约交易所信息（交易规则和交易对）
// API: GET https://fapi.binance.com/fapi/v1/exchangeInfo
func (api *SwapAPI) GetExchangeInfo(ctx context.Context) ([]*SymbolInfo, error) {
	return api.getExchangeInfoWithDomain(ctx, api.client.SwapDomain(), nil)
}

// GetExchangeInfoWithDomain 按显式指定的官方永续端点获取交易对元数据。
func (api *SwapAPI) GetExchangeInfoWithDomain(ctx context.Context, domain string) ([]*SymbolInfo, error) {
	return api.getExchangeInfoWithDomain(ctx, domain, nil)
}

func (api *SwapAPI) getExchangeInfoWithDomain(ctx context.Context, domain string, query url.Values) ([]*SymbolInfo, error) {
	var symbols []*SymbolInfo
	var total int
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = api.client.SwapDomain()
	}

	err := retryBinance(ctx,
		func() error {
			return api.client.GetDirectStream(ctx, domain, SwapExchangeInfoEndpoint, query, func(reader io.Reader) error {
				var decodeErr error
				// 只要永续合约（含股票类永续与交割中的 *_DELIVERING），状态不限：交易状态由 Collector 的交易状态检测判定。
				total, symbols, decodeErr = decodeExchangeInfo(reader, func(raw *exchangeInfoSymbolRaw) bool {
					return IsPerpetual(raw.ContractType)
				})
				return decodeErr
			})
		},
	)
	if err != nil {
		return nil, fmt.Errorf("获取永续合约交易所信息失败: %w", err)
	}

	log.InfoContextf(ctx, "[SwapAPI] 获取ExchangeInfo成功，总计%d个交易对，永续合约%d个，正常交易%d个",
		total, len(symbols), countTrading(symbols))
	return symbols, nil
}

const (
	// FundingRatePageLimit 是资金费接口单次最多返回的条数。
	FundingRatePageLimit = 1000
	// IndexKlinePageLimit 是溢价指数与标记价格 K 线单页请求上限（与 K 线权重档位一致，1000 以内权重 ≤ 5）。
	IndexKlinePageLimit = 1000
	// FuturesDataPageLimit 是 /futures/data/* 统计接口单页最大返回条数（官方上限 500）。
	FuturesDataPageLimit = 500
	// fundingRateChunk 是不带 symbol 查询时每次请求覆盖的最长时间：一个 8 小时结算点约 600 多个合约，4 小时内通常装得下。
	fundingRateChunk = 4 * time.Hour
)

// GetPremiumIndexKlinesWithDomain 按显式指定的永续端点获取溢价指数 K 线（单次物理请求，不做隐藏重试）。
// API: GET https://fapi.binance.com/fapi/v1/premiumIndexKlines
func (api *SwapAPI) GetPremiumIndexKlinesWithDomain(ctx context.Context, req *KlineRequest, domain string) ([]*IndexKline, error) {
	return api.getIndexKlinesWithDomain(ctx, SwapPremiumIndexKlineEndpoint, "溢价指数", false, req, domain)
}

// GetMarkPriceKlinesWithDomain 按显式指定的永续端点获取标记价格 K 线（单次物理请求，不做隐藏重试）。
// API: GET https://fapi.binance.com/fapi/v1/markPriceKlines
func (api *SwapAPI) GetMarkPriceKlinesWithDomain(ctx context.Context, req *KlineRequest, domain string) ([]*IndexKline, error) {
	return api.getIndexKlinesWithDomain(ctx, SwapMarkPriceKlineEndpoint, "标记价格", true, req, domain)
}

func (api *SwapAPI) getIndexKlinesWithDomain(ctx context.Context, endpoint, label string, requirePositiveClose bool, req *KlineRequest, domain string) ([]*IndexKline, error) {
	if api == nil || api.client == nil || req == nil {
		return nil, fmt.Errorf("永续合约%s K 线请求无效", label)
	}
	symbol := FormatSymbol(req.Symbol)
	if symbol == "" || strings.TrimSpace(req.Interval) == "" {
		return nil, fmt.Errorf("永续合约%s K 线缺少 symbol 或 interval", label)
	}
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = api.client.SwapDomain()
	}
	params := url.Values{}
	params.Set("symbol", symbol)
	params.Set("interval", strings.TrimSpace(req.Interval))
	if req.Limit > 0 {
		params.Set("limit", strconv.Itoa(req.Limit))
	}
	if !req.StartTime.IsZero() {
		params.Set("startTime", strconv.FormatInt(req.StartTime.UnixMilli(), 10))
	}
	if !req.EndTime.IsZero() {
		params.Set("endTime", strconv.FormatInt(req.EndTime.UnixMilli(), 10))
	}
	var rawRows []IndexCandleStick
	if err := api.client.GetDirect(ctx, domain, endpoint, params, &rawRows); err != nil {
		return nil, fmt.Errorf("获取永续合约%s K 线失败: %w", label, err)
	}
	rows := make([]*IndexKline, 0, len(rawRows))
	for _, raw := range rawRows {
		row, err := raw.ToIndexKline(requirePositiveClose)
		if err != nil {
			return nil, fmt.Errorf("转换永续合约%s K 线失败: %w", label, err)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// FundingRateRecord 是一条资金费结算记录（接口原文）。
type FundingRateRecord struct {
	Symbol      string `json:"symbol"`
	FundingRate string `json:"fundingRate"`
	FundingTime int64  `json:"fundingTime"`
	// RateType 是 Regular（常规结算）或 Special（股票类永续除息日的分红调整）。
	RateType string `json:"rateType"`
}

// IsSpecial 报告这条是不是分红调整：费率约等于负的股息率，抵消除息跌价，不是持续的资金费率。
func (r FundingRateRecord) IsSpecial() bool {
	return strings.EqualFold(strings.TrimSpace(r.RateType), "Special")
}

// FundingPacer 在每次资金费请求前等待配额，并在请求结束后拿到结果（用于 429/418 退避）。
type FundingPacer interface {
	Wait(ctx context.Context) error
	Done(err error)
}

// ErrFundingPageOverflow 表示同一毫秒内的结算记录就超过了单页上限，无法拆分。
var ErrFundingPageOverflow = errors.New("同一毫秒的资金费结算记录超过单页上限")

// FundingRates 返回结算时刻落在 [start, end) 内的资金费记录（接口原文，不保证顺序）。
//   - 不带 symbol：按 4 小时分段查询全部合约；某段满页说明可能被截断，对半拆开重查，不依赖返回顺序；
//   - 带 symbol：按时间往后翻页，直到返回不足一页（满页时总要再翻一页确认）。
//
// 每次请求前经 pacer 等待配额；请求只发一次，不在这里重试，失败交给调用方。
func (api *SwapAPI) FundingRates(ctx context.Context, pacer FundingPacer, symbol string, start, end time.Time) ([]FundingRateRecord, error) {
	if api == nil || api.client == nil {
		return nil, fmt.Errorf("永续合约资金费请求无效")
	}
	if !end.After(start) {
		return nil, nil
	}
	symbol = FormatSymbol(strings.TrimSpace(symbol))
	from, to := start.UnixMilli(), end.UnixMilli()
	var records []FundingRateRecord
	var err error
	if symbol != "" {
		records, err = api.fundingRatesOfSymbol(ctx, pacer, symbol, from, to)
	} else {
		chunk := fundingRateChunk.Milliseconds()
		for chunkStart := from; chunkStart < to && err == nil; chunkStart += chunk {
			var rows []FundingRateRecord
			rows, err = api.fundingRateRange(ctx, pacer, chunkStart, min(chunkStart+chunk, to))
			records = append(records, rows...)
		}
	}
	if err != nil {
		return nil, err
	}
	// 接口的 endTime 含端点，这里再按左闭右开过滤一次。
	kept := records[:0]
	for _, record := range records {
		if record.FundingTime >= from && record.FundingTime < to {
			kept = append(kept, record)
		}
	}
	return kept, nil
}

// fundingRateRange 查 [from, to) 毫秒内的全部合约；满页时拆成 [from, mid) 与 [mid, to) 重查。
func (api *SwapAPI) fundingRateRange(ctx context.Context, pacer FundingPacer, from, to int64) ([]FundingRateRecord, error) {
	rows, err := api.fundingRatePage(ctx, pacer, "", from, to)
	if err != nil {
		return nil, err
	}
	if len(rows) < FundingRatePageLimit {
		return rows, nil
	}
	if to-from <= 1 {
		return nil, fmt.Errorf("%w：%d", ErrFundingPageOverflow, from)
	}
	middle := from + (to-from)/2
	left, err := api.fundingRateRange(ctx, pacer, from, middle)
	if err != nil {
		return nil, err
	}
	right, err := api.fundingRateRange(ctx, pacer, middle, to)
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

// fundingRatesOfSymbol 按时间往后翻页查一个合约在 [from, to) 毫秒内的记录。
func (api *SwapAPI) fundingRatesOfSymbol(ctx context.Context, pacer FundingPacer, symbol string, from, to int64) ([]FundingRateRecord, error) {
	var records []FundingRateRecord
	for cursor := from; cursor < to; {
		rows, err := api.fundingRatePage(ctx, pacer, symbol, cursor, to)
		if err != nil {
			return nil, err
		}
		records = append(records, rows...)
		if len(rows) < FundingRatePageLimit {
			return records, nil
		}
		latest := cursor
		for _, row := range rows {
			latest = max(latest, row.FundingTime)
		}
		cursor = latest + 1
	}
	return records, nil
}

// fundingRatePage 请求一页：[from, to) 换成接口含端点的 [startTime, endTime]。
func (api *SwapAPI) fundingRatePage(ctx context.Context, pacer FundingPacer, symbol string, from, to int64) ([]FundingRateRecord, error) {
	if pacer != nil {
		if err := pacer.Wait(ctx); err != nil {
			return nil, err
		}
	}
	params := url.Values{}
	if symbol != "" {
		params.Set("symbol", symbol)
	}
	params.Set("startTime", strconv.FormatInt(from, 10))
	params.Set("endTime", strconv.FormatInt(to-1, 10))
	params.Set("limit", strconv.Itoa(FundingRatePageLimit))
	var rows []FundingRateRecord
	err := api.client.GetDirect(ctx, api.client.SwapDomain(), SwapFundingRateEndpoint, params, &rows)
	if pacer != nil {
		pacer.Done(err)
	}
	if err != nil {
		return nil, fmt.Errorf("获取永续合约资金费率失败（symbol=%s 区间=[%d,%d)）: %w", symbol, from, to, err)
	}
	return rows, nil
}

// GetOpenInterestHistWithDomain 按显式指定的永续端点获取历史未平仓合约量统计（单次物理请求，不做隐藏重试）。
// API: GET https://fapi.binance.com/futures/data/openInterestHist
func (api *SwapAPI) GetOpenInterestHistWithDomain(ctx context.Context, req *FuturesDataRequest, domain string) ([]OpenInterestPoint, error) {
	params, resolvedDomain, err := api.prepareFuturesDataRequest("持仓量", req, domain)
	if err != nil {
		return nil, err
	}
	var rawRows []OpenInterestHistRecord
	if err := api.client.GetDirect(ctx, resolvedDomain, SwapOpenInterestHistEndpoint, params, &rawRows); err != nil {
		return nil, fmt.Errorf("获取永续合约持仓量失败: %w", err)
	}
	points := make([]OpenInterestPoint, 0, len(rawRows))
	for _, raw := range rawRows {
		pt, parseErr := raw.ToPoint()
		if parseErr != nil {
			return nil, fmt.Errorf("转换永续合约持仓量失败: %w", parseErr)
		}
		points = append(points, pt)
	}
	return points, nil
}

// GetLongShortRatioWithDomain 按显式指定的永续端点与路径获取多空比统计（单次物理请求，不做隐藏重试）。
// 支持 /futures/data/globalLongShortAccountRatio、topLongShortAccountRatio、topLongShortPositionRatio。
func (api *SwapAPI) GetLongShortRatioWithDomain(ctx context.Context, endpoint, label string, req *FuturesDataRequest, domain string) ([]LongShortRatioPoint, error) {
	params, resolvedDomain, err := api.prepareFuturesDataRequest(label, req, domain)
	if err != nil {
		return nil, err
	}
	var rawRows []LongShortRatioRecord
	if err := api.client.GetDirect(ctx, resolvedDomain, endpoint, params, &rawRows); err != nil {
		return nil, fmt.Errorf("获取永续合约%s失败: %w", label, err)
	}
	points := make([]LongShortRatioPoint, 0, len(rawRows))
	for _, raw := range rawRows {
		pt, parseErr := raw.ToPoint()
		if parseErr != nil {
			return nil, fmt.Errorf("转换永续合约%s失败: %w", label, parseErr)
		}
		points = append(points, pt)
	}
	return points, nil
}

func (api *SwapAPI) prepareFuturesDataRequest(label string, req *FuturesDataRequest, domain string) (url.Values, string, error) {
	if api == nil || api.client == nil || req == nil {
		return nil, "", fmt.Errorf("永续合约%s请求无效", label)
	}
	symbol := FormatSymbol(req.Symbol)
	period := strings.TrimSpace(req.Period)
	if symbol == "" || period == "" {
		return nil, "", fmt.Errorf("永续合约%s缺少 symbol 或 period", label)
	}
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = api.client.SwapDomain()
	}
	params := url.Values{}
	params.Set("symbol", symbol)
	params.Set("period", period)
	if req.Limit > 0 {
		params.Set("limit", strconv.Itoa(req.Limit))
	}
	if !req.StartTime.IsZero() {
		params.Set("startTime", strconv.FormatInt(req.StartTime.UnixMilli(), 10))
	}
	if !req.EndTime.IsZero() {
		params.Set("endTime", strconv.FormatInt(req.EndTime.UnixMilli(), 10))
	}
	return params, domain, nil
}
