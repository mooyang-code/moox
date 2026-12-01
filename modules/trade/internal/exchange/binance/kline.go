package binance

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/httpclient"
)

const (
	binanceKlineMaxPerPage = 1000
	binanceKlineMaxPages   = 20
	binanceKlineDefaultLim = 200
)

// PublicKlineClient 提供无需密钥的币安现货/U 本位永续公开 K 线查询。
type PublicKlineClient struct {
	spot       *httpclient.Client
	swap       *httpclient.Client
	maxPerPage int // 测试可覆写单页上限以验证真实跨页翻页
}

// NewPublicKlineClient 创建币安公开 K 线客户端；spotBaseURL/swapBaseURL 为空时使用正式环境地址。
func NewPublicKlineClient(spotBaseURL, swapBaseURL string) *PublicKlineClient {
	if strings.TrimSpace(spotBaseURL) == "" {
		spotBaseURL = productionSpotURL
	}
	if strings.TrimSpace(swapBaseURL) == "" {
		swapBaseURL = productionSwapURL
	}
	spot := httpclient.New(spotBaseURL)
	swap := httpclient.New(swapBaseURL)
	spot.Classify, swap.Classify = classifyRateLimit, classifyRateLimit
	spot.SetWeightLimit(spotWeightLimit)
	swap.SetWeightLimit(swapWeightLimit)
	return &PublicKlineClient{spot: spot, swap: swap}
}

func (c *PublicKlineClient) perPageLimit() int {
	if c != nil && c.maxPerPage > 0 && c.maxPerPage <= binanceKlineMaxPerPage {
		return c.maxPerPage
	}
	return binanceKlineMaxPerPage
}

// FetchPublicKlines 允许通过现有币安适配器直接查询公开 K 线（无需签名）。
func (a *Adapter) FetchPublicKlines(ctx context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
	if a == nil {
		return nil, exchange.Rejected("binance adapter is nil", nil)
	}
	return (&PublicKlineClient{spot: a.spot, swap: a.swap}).FetchKlines(ctx, q)
}

// FetchKlines 调用币安公开 K 线接口（现货 /api/v3/klines、永续 /fapi/v1/klines），按开盘时间升序去重返回。
func (c *PublicKlineClient) FetchKlines(ctx context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
	if c == nil || c.spot == nil || c.swap == nil {
		return nil, exchange.Rejected("binance public kline client is not configured", nil)
	}
	interval := strings.TrimSpace(q.Interval)
	intervalDur, err := exchange.KlineIntervalDuration(interval)
	if err != nil {
		return nil, exchange.Rejected(err.Error(), err)
	}
	symbol := normalizeBinanceKlineSymbol(q.Symbol)
	if symbol == "" {
		return nil, exchange.Rejected("binance kline symbol is required", nil)
	}
	if q.StartTime < 0 || q.EndTime < 0 {
		return nil, exchange.Rejected("kline time range must not be negative", nil)
	}
	if q.StartTime > 0 && q.EndTime > 0 && q.StartTime > q.EndTime {
		return nil, exchange.Rejected("kline start_time must not be after end_time", nil)
	}

	market := q.MarketType
	if market == "" {
		market = exchange.MarketTypeSpot
	}
	client := c.spot
	path := "/api/v3/klines"
	if market == exchange.MarketTypeSwap {
		client = c.swap
		path = "/fapi/v1/klines"
	} else if market != exchange.MarketTypeSpot {
		return nil, exchange.Rejected(fmt.Sprintf("binance unsupported kline market %q", market), nil)
	}

	perPage := c.perPageLimit()
	maxTotal := perPage * binanceKlineMaxPages
	totalLimit := q.Limit
	if totalLimit <= 0 {
		if q.StartTime > 0 && q.EndTime > 0 {
			totalLimit = maxTotal
		} else {
			totalLimit = binanceKlineDefaultLim
		}
	}
	if totalLimit > maxTotal {
		totalLimit = maxTotal
	}

	intervalMS := intervalDur.Milliseconds()
	startCursor := q.StartTime
	endCursor := q.EndTime
	var all []exchange.Kline

	for page := 0; page < binanceKlineMaxPages && len(all) < totalLimit; page++ {
		remaining := totalLimit - len(all)
		pageLimit := perPage
		if remaining < pageLimit {
			pageLimit = remaining
		}
		params := url.Values{}
		params.Set("symbol", symbol)
		params.Set("interval", interval)
		params.Set("limit", strconv.Itoa(pageLimit))
		if startCursor > 0 {
			params.Set("startTime", strconv.FormatInt(startCursor, 10))
		}
		if endCursor > 0 {
			params.Set("endTime", strconv.FormatInt(endCursor, 10))
		}

		raw, reqErr := client.Do(ctx, &httpclient.Request{
			Method: http.MethodGet,
			Path:   path,
			Query:  params,
		})
		if reqErr != nil {
			return nil, classifyAPIError(reqErr, raw)
		}
		batch, parseErr := parseBinanceKlines(raw, intervalMS)
		if parseErr != nil {
			return nil, exchange.Rejected("parse binance klines", parseErr)
		}
		if len(batch) == 0 {
			break
		}
		all = append(all, batch...)

		// 本页不足整页，说明已到达时间边界。
		if len(batch) < pageLimit {
			break
		}
		if q.StartTime > 0 {
			maxOpen := batch[0].OpenTime
			for _, k := range batch[1:] {
				if k.OpenTime > maxOpen {
					maxOpen = k.OpenTime
				}
			}
			nextCursor := maxOpen + 1
			if nextCursor <= startCursor || (q.EndTime > 0 && nextCursor > q.EndTime) {
				break
			}
			startCursor = nextCursor
		} else {
			// StartTime == 0 且 Limit 跨多页时，按最小开盘时间向更早区间倒推翻页。
			minOpen := batch[0].OpenTime
			for _, k := range batch[1:] {
				if k.OpenTime < minOpen {
					minOpen = k.OpenTime
				}
			}
			nextEnd := minOpen - 1
			if nextEnd <= 0 || (endCursor > 0 && nextEnd >= endCursor) {
				break
			}
			endCursor = nextEnd
		}
	}

	slices.SortStableFunc(all, func(a, b exchange.Kline) int {
		return cmp.Compare(a.OpenTime, b.OpenTime)
	})
	deduped := all[:0]
	for _, k := range all {
		if q.StartTime > 0 && k.OpenTime < q.StartTime {
			continue
		}
		if q.EndTime > 0 && k.OpenTime > q.EndTime {
			continue
		}
		if n := len(deduped); n > 0 && deduped[n-1].OpenTime == k.OpenTime {
			deduped[n-1] = k
		} else {
			deduped = append(deduped, k)
		}
	}
	if len(deduped) > totalLimit {
		if q.StartTime == 0 {
			deduped = deduped[len(deduped)-totalLimit:]
		} else {
			deduped = deduped[:totalLimit]
		}
	}
	return deduped, nil
}

func normalizeBinanceKlineSymbol(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	if strings.HasSuffix(s, "-SPOT") {
		s = strings.TrimSuffix(s, "-SPOT")
	} else if strings.HasSuffix(s, "-SWAP") {
		s = strings.TrimSuffix(s, "-SWAP")
	}
	if s == "" {
		return ""
	}
	if strings.Contains(s, "-") {
		parts := strings.Split(s, "-")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return ""
		}
		return parts[0] + parts[1]
	}
	return s
}

func parseBinanceKlines(raw []byte, intervalMS int64) ([]exchange.Kline, error) {
	var rows [][]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	out := make([]exchange.Kline, 0, len(rows))
	for _, row := range rows {
		if len(row) < 6 {
			return nil, fmt.Errorf("kline row has fewer than 6 columns: %d", len(row))
		}
		openTime, err := decodeInt64Raw(row[0])
		if err != nil {
			return nil, fmt.Errorf("open time: %w", err)
		}
		openStr, err := decodeStringRaw(row[1])
		if err != nil {
			return nil, fmt.Errorf("open: %w", err)
		}
		highStr, err := decodeStringRaw(row[2])
		if err != nil {
			return nil, fmt.Errorf("high: %w", err)
		}
		lowStr, err := decodeStringRaw(row[3])
		if err != nil {
			return nil, fmt.Errorf("low: %w", err)
		}
		closeStr, err := decodeStringRaw(row[4])
		if err != nil {
			return nil, fmt.Errorf("close: %w", err)
		}
		volStr, err := decodeStringRaw(row[5])
		if err != nil {
			return nil, fmt.Errorf("volume: %w", err)
		}
		closeTime := openTime + intervalMS - 1
		if len(row) > 6 {
			parsedClose, closeErr := decodeInt64Raw(row[6])
			if closeErr != nil {
				return nil, fmt.Errorf("close time: %w", closeErr)
			}
			if parsedClose < openTime {
				return nil, fmt.Errorf("close time %d before open time %d", parsedClose, openTime)
			}
			closeTime = parsedClose
		}
		k := exchange.Kline{
			OpenTime:  openTime,
			CloseTime: closeTime,
			Open:      openStr,
			High:      highStr,
			Low:       lowStr,
			Close:     closeStr,
			Volume:    volStr,
		}
		if err := exchange.ValidateKline(k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

func decodeInt64Raw(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, fmt.Errorf("null or empty int64 value")
	}
	var num int64
	if err := json.Unmarshal(trimmed, &num); err == nil {
		return num, nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(s), 10, 64)
}

func decodeStringRaw(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", fmt.Errorf("null or empty string value")
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return "", fmt.Errorf("empty string value")
		}
		return s, nil
	}
	var num json.Number
	if err := json.Unmarshal(trimmed, &num); err != nil {
		return "", err
	}
	if num.String() == "" {
		return "", fmt.Errorf("empty numeric value")
	}
	return num.String(), nil
}
