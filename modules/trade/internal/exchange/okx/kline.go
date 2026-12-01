package okx

import (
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
	// OKX /market/candles 官方单页上限 300 根，/market/history-candles 上限 100 根。
	okxRecentMaxPerPage    = 300
	okxHistoryMaxPerPage   = 100
	okxCandlesMaxPages     = 25
	okxCandlesDefaultLimit = 100
	okxRecentCandlesPath   = "/api/v5/market/candles"
	okxHistoryCandlesPath  = "/api/v5/market/history-candles"
)

// 常见计价稳定币按后缀长度从长到短排列，避免 BTCFDUSD 错拆成 BTCFD-USD。
var okxCommonQuoteSuffixes = []string{"FDUSD", "USDT", "USDC", "TUSD", "BUSD", "USDE", "USD"}

// PublicKlineClient 提供无需密钥的 OKX 公开 K 线查询（现货与永续）。
type PublicKlineClient struct {
	client            *httpclient.Client
	maxRecentPerPage  int // 测试可覆写 /market/candles 单页上限
	maxHistoryPerPage int // 测试可覆写 /market/history-candles 单页上限
}

// NewPublicKlineClient 创建 OKX 公开 K 线客户端；baseURL 为空时使用默认正式环境地址。
func NewPublicKlineClient(baseURL string) *PublicKlineClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultBaseURL
	}
	client := httpclient.New(baseURL)
	client.Classify = classifyRateLimit
	return &PublicKlineClient{client: client}
}

// FetchPublicKlines 允许通过现有 OKX 适配器直接查询公开 K 线（无需签名）。
func (a *Adapter) FetchPublicKlines(ctx context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
	if a == nil {
		return nil, exchange.Rejected("okx adapter is nil", nil)
	}
	return (&PublicKlineClient{client: a.client}).FetchKlines(ctx, q)
}

// FetchKlines 调用 OKX 公开 K 线接口（先查 /market/candles 单页最多 300 根，超出近端深度时无缝续查 /market/history-candles），
// 统一转为按开盘时间升序排列且去重的 K 线切片。
func (c *PublicKlineClient) FetchKlines(ctx context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
	if c == nil || c.client == nil {
		return nil, exchange.Rejected("okx public kline client is not configured", nil)
	}
	intervalDur, err := exchange.KlineIntervalDuration(q.Interval)
	if err != nil {
		return nil, exchange.Rejected(err.Error(), err)
	}
	bar, err := okxBar(q.Interval)
	if err != nil {
		return nil, exchange.Rejected(err.Error(), err)
	}
	market := q.MarketType
	if market == "" {
		market = exchange.MarketTypeSpot
	}
	if market != exchange.MarketTypeSpot && market != exchange.MarketTypeSwap {
		return nil, exchange.Rejected(fmt.Sprintf("okx unsupported kline market %q", market), nil)
	}
	instID := normalizeOKXInstID(q.Symbol, market)
	if instID == "" {
		return nil, exchange.Rejected("okx kline symbol is required", nil)
	}
	if q.StartTime < 0 || q.EndTime < 0 {
		return nil, exchange.Rejected("kline time range must not be negative", nil)
	}
	if q.StartTime > 0 && q.EndTime > 0 && q.StartTime > q.EndTime {
		return nil, exchange.Rejected("kline start_time must not be after end_time", nil)
	}

	recentMax := okxRecentMaxPerPage
	if c.maxRecentPerPage > 0 && c.maxRecentPerPage < recentMax {
		recentMax = c.maxRecentPerPage
	}
	historyMax := okxHistoryMaxPerPage
	if c.maxHistoryPerPage > 0 && c.maxHistoryPerPage < historyMax {
		historyMax = c.maxHistoryPerPage
	}
	maxTotal := recentMax * okxCandlesMaxPages
	totalLimit := q.Limit
	if totalLimit <= 0 {
		if q.StartTime > 0 && q.EndTime > 0 {
			totalLimit = maxTotal
		} else {
			totalLimit = okxCandlesDefaultLimit
		}
	}
	if totalLimit > maxTotal {
		totalLimit = maxTotal
	}

	intervalMS := intervalDur.Milliseconds()
	// OKX after 参数返回 ts < after 的更早 K 线；从 EndTime+1 倒推至 StartTime。
	var afterCursor int64
	if q.EndTime > 0 {
		afterCursor = q.EndTime + 1
	}
	useHistory := false
	var all []exchange.Kline

	for page := 0; page < okxCandlesMaxPages && len(all) < totalLimit; {
		remaining := totalLimit - len(all)
		path := okxRecentCandlesPath
		pageLimit := recentMax
		if useHistory {
			path = okxHistoryCandlesPath
			pageLimit = historyMax
		}
		if remaining < pageLimit {
			pageLimit = remaining
		}
		batch, fetchErr := c.fetchPage(ctx, path, instID, bar, afterCursor, pageLimit, intervalMS)
		if fetchErr != nil {
			return nil, fetchErr
		}
		if len(batch) == 0 {
			if !useHistory && (q.StartTime > 0 || q.EndTime > 0 || afterCursor > 0) {
				// /market/candles 超出近端深度时切到 /market/history-candles，不消耗有效翻页配额。
				useHistory = true
				continue
			}
			break
		}
		page++
		all = append(all, batch...)

		oldest := batch[0].OpenTime
		for _, k := range batch[1:] {
			if k.OpenTime < oldest {
				oldest = k.OpenTime
			}
		}
		if q.StartTime > 0 && oldest <= q.StartTime {
			break
		}
		if afterCursor > 0 && oldest >= afterCursor {
			break
		}
		afterCursor = oldest
		if len(batch) < pageLimit {
			if !useHistory {
				useHistory = true
				continue
			}
			// /history-candles 返回不足一页，说明已到达该标的最早上市时间，避免再发一次空请求。
			break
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
		deduped = deduped[len(deduped)-totalLimit:]
	}
	return deduped, nil
}

func (c *PublicKlineClient) fetchPage(
	ctx context.Context,
	path string,
	instID string,
	bar string,
	after int64,
	limit int,
	intervalMS int64,
) ([]exchange.Kline, error) {
	params := url.Values{}
	params.Set("instId", instID)
	params.Set("bar", bar)
	params.Set("limit", strconv.Itoa(limit))
	if after > 0 {
		params.Set("after", strconv.FormatInt(after, 10))
	}
	raw, err := c.client.Do(ctx, &httpclient.Request{
		Method: http.MethodGet,
		Path:   path,
		Query:  params,
	})
	if err != nil {
		return nil, classify(err, raw)
	}
	var env response
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, exchange.Rejected("parse okx klines envelope", err)
	}
	if env.Code != "0" {
		return nil, classifyOKXCode(env.Code, env.Msg)
	}
	var rows [][]string
	if err := json.Unmarshal(env.Data, &rows); err != nil {
		return nil, exchange.Rejected("parse okx klines data", err)
	}
	out := make([]exchange.Kline, 0, len(rows))
	for _, row := range rows {
		if len(row) < 6 {
			return nil, exchange.Rejected(fmt.Sprintf("okx kline row has fewer than 6 columns: %d", len(row)), nil)
		}
		openTime, parseErr := strconv.ParseInt(strings.TrimSpace(row[0]), 10, 64)
		if parseErr != nil {
			return nil, exchange.Rejected("parse okx kline open time", parseErr)
		}
		k := exchange.Kline{
			OpenTime:  openTime,
			CloseTime: openTime + intervalMS - 1,
			Open:      strings.TrimSpace(row[1]),
			High:      strings.TrimSpace(row[2]),
			Low:       strings.TrimSpace(row[3]),
			Close:     strings.TrimSpace(row[4]),
			Volume:    strings.TrimSpace(row[5]),
		}
		if valErr := exchange.ValidateKline(k); valErr != nil {
			return nil, exchange.Rejected("validate okx kline", valErr)
		}
		out = append(out, k)
	}
	return out, nil
}

func okxBar(interval string) (string, error) {
	switch strings.TrimSpace(interval) {
	case "1m":
		return "1m", nil
	case "15m":
		return "15m", nil
	case "1h":
		return "1H", nil
	case "4h":
		return "4H", nil
	case "1d":
		return "1Dutc", nil
	default:
		return "", fmt.Errorf("不支持的 OKX K 线周期 %q", interval)
	}
}

func normalizeOKXInstID(raw string, market exchange.MarketType) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return ""
	}
	if strings.Contains(s, "-") {
		if strings.HasSuffix(s, "-SPOT") {
			s = strings.TrimSuffix(s, "-SPOT")
		} else if strings.HasSuffix(s, "-SWAP") {
			s = strings.TrimSuffix(s, "-SWAP")
		}
		parts := strings.Split(s, "-")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return ""
		}
		if market == exchange.MarketTypeSwap {
			return parts[0] + "-" + parts[1] + "-SWAP"
		}
		return parts[0] + "-" + parts[1]
	}
	for _, quote := range okxCommonQuoteSuffixes {
		// 裸稳定币本身（如 FDUSD/TUSD/BUSD/USDT）不是合法交易对，禁止被后续 USD 后缀错拆成 FD-USD。
		if s == quote {
			return ""
		}
		if strings.HasSuffix(s, quote) && len(s) > len(quote) {
			base := s[:len(s)-len(quote)]
			if market == exchange.MarketTypeSwap {
				return base + "-" + quote + "-SWAP"
			}
			return base + "-" + quote
		}
	}
	return s
}
