package stockquote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultSinaDailyBaseURL 是新浪日线接口地址（支持沪深北三市不复权日线）。
const DefaultSinaDailyBaseURL = "https://money.finance.sina.com.cn"

const (
	sinaDailyPath    = "/quotes_service/api/json_v2.php/CN_MarketData.getKLineData"
	sinaDailyDataLen = 5
	sinaDailyTimeout = 5 * time.Second
)

// DailyClose 是一只 A 股某交易日的不复权收盘价（十进制文本原样保留，不经浮点数转写）。
type DailyClose struct {
	TradeDate string
	Close     string
}

// SinaDailyClient 请求新浪不复权日线接口，用于模拟盘除权除息检查获取上一交易日收盘价。
type SinaDailyClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

type sinaDailyBar struct {
	Day   string `json:"day"`
	Close string `json:"close"`
}

// PrevTradingDayClose 返回 instrumentID 在上海日期严格早于 todayShanghai（YYYY-MM-DD）的最后一根不复权日线收盘价。
// 停牌复牌股会返回停牌前最后一根；盘中调用会跳过当天正在形成的日线，绝不误取当日收盘价。
func (c SinaDailyClient) PrevTradingDayClose(ctx context.Context, instrumentID string, todayShanghai string) (DailyClose, error) {
	todayShanghai = strings.TrimSpace(todayShanghai)
	if _, err := time.Parse("2006-01-02", todayShanghai); err != nil {
		return DailyClose{}, fmt.Errorf("%w：日期格式不对 %q", ErrProtocol, todayShanghai)
	}
	symbol, err := TencentSymbol(instrumentID)
	if err != nil {
		return DailyClose{}, err
	}
	body, err := c.fetch(ctx, symbol)
	if err != nil {
		return DailyClose{}, err
	}
	return ParseSinaDailyCloseBefore(body, todayShanghai)
}

// ParseSinaDailyCloseBefore 解析新浪 CN_MarketData.getKLineData 返回的 JSON 数组，
// 返回交易日期严格早于 todayShanghai（YYYY-MM-DD）的最新一根不复权收盘价。
func ParseSinaDailyCloseBefore(body []byte, todayShanghai string) (DailyClose, error) {
	todayShanghai = strings.TrimSpace(todayShanghai)
	if _, err := time.Parse("2006-01-02", todayShanghai); err != nil {
		return DailyClose{}, fmt.Errorf("%w：日期格式不对 %q", ErrProtocol, todayShanghai)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return DailyClose{}, ErrNoDailyClose
	}
	var bars []sinaDailyBar
	if err := json.Unmarshal(trimmed, &bars); err != nil {
		return DailyClose{}, fmt.Errorf("%w：解析新浪日线 JSON 失败：%v", ErrProtocol, err)
	}
	var latest DailyClose
	for _, bar := range bars {
		day := strings.TrimSpace(bar.Day)
		if _, err := time.Parse("2006-01-02", day); err != nil {
			return DailyClose{}, fmt.Errorf("%w：新浪日线日期格式不对 %q", ErrProtocol, bar.Day)
		}
		if day >= todayShanghai {
			continue
		}
		closeText, err := strictPositiveDecimal(bar.Close)
		if err != nil {
			return DailyClose{}, fmt.Errorf("%w：新浪日线 %s 收盘价不对：%v", ErrProtocol, day, err)
		}
		if latest.TradeDate == "" || day > latest.TradeDate {
			latest = DailyClose{TradeDate: day, Close: closeText}
		}
	}
	if latest.TradeDate == "" {
		return DailyClose{}, ErrNoDailyClose
	}
	return latest, nil
}

// strictPositiveDecimal 严格校验正十进制价格文本（拒绝 NaN、Inf、科学计数法、负数与零）。
func strictPositiveDecimal(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("空价格")
	}
	dots := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '.' {
			dots++
			if dots > 1 {
				return "", fmt.Errorf("%q 不是合法十进制数", raw)
			}
			continue
		}
		if c < '0' || c > '9' {
			return "", fmt.Errorf("%q 不是合法十进制数", raw)
		}
	}
	if raw == "." || strings.HasPrefix(raw, ".") || strings.HasSuffix(raw, ".") {
		return "", fmt.Errorf("%q 不是合法十进制数", raw)
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return "", fmt.Errorf("%q 不是正数", raw)
	}
	return raw, nil
}

func (c SinaDailyClient) fetch(ctx context.Context, symbol string) ([]byte, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultSinaDailyBaseURL
	}
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: sinaDailyTimeout}
	}
	query := url.Values{}
	query.Set("symbol", symbol)
	query.Set("scale", "240")
	query.Set("ma", "no")
	query.Set("datalen", strconv.Itoa(sinaDailyDataLen))
	endpoint := base + sinaDailyPath + "?" + query.Encode()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "Mozilla/5.0")
	request.Header.Set("Referer", "https://finance.sina.com.cn/")
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w：%v", ErrTimeout, err)
	}
	defer response.Body.Close()
	if err := statusError(response.StatusCode); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w：读取响应：%v", ErrProtocol, err)
	}
	return body, nil
}
