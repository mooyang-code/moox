package okx

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
)

const (
	// maxPageBars 是 candles、history-candles 单页的根数上限（12-05 实测 history-candles 也是 300）。
	maxPageBars = 300
	// pageTimeout 是单页请求的超时；整次调用的超时由外层的 RequestTimeout 管。
	pageTimeout = 5 * time.Second
)

// restBars 是 REST K 线的频率写法：6H 以上用 UTC 对齐的 *utc（默认按 UTC+8 对齐）。
var restBars = map[marketdata.Frequency]string{
	marketdata.FrequencyMinute: "1m", marketdata.Frequency5Min: "5m", marketdata.Frequency15Min: "15m", marketdata.Frequency30Min: "30m",
	marketdata.FrequencyHour: "1H", marketdata.FrequencyDay: "1Dutc", marketdata.FrequencyWeek: "1Wutc", marketdata.FrequencyMonth: "1Mutc",
}

// candle 是一行 K 线：[ts, o, h, l, c, vol, volCcy, volCcyQuote, confirm]，ts 是开盘时间（毫秒）。
type candle []string

func (c candle) openTime() (int64, error) {
	if len(c) < 9 {
		return 0, fmt.Errorf("%w: OKX K 线行只有 %d 列", marketdata.ErrProtocol, len(c))
	}
	return strconv.ParseInt(strings.TrimSpace(c[0]), 10, 64)
}

// candleRange 是一次取数的范围：开盘时间在 [start, end) 内（零值表示不限），最多 limit 根；有起点时取从起点起的最早 limit 根，
// 没有起点时取最近的 limit 根（与币安的 startTime/limit 语义一致）。
type candleRange struct {
	instID    string
	frequency marketdata.Frequency
	start     time.Time
	end       time.Time
	limit     int
}

// fetchCandles 从区间终点按 after 往前翻页（每页最多 300 根）：先用 candles（只有最近 1440 根），某页返回空或不足一页、
// 而还没翻到起点时，从同一游标切到 history-candles 接着翻；history-candles 返回空页说明到了上市时间，停止。
// 不按“不足一页”判断上市：单页上限一旦比 300 小，不足一页的页在中间也会出现，那样会悄悄少数据；翻页次数用完还没
// 取完时报协议错误。“不足一页”按过滤 confirm 之前的原始行数判断。结果按开盘时间升序、去重，只收 confirm=1 的。
func fetchCandles(ctx context.Context, client JSONGetter, domain string, req candleRange) ([]candle, error) {
	bar, ok := restBars[req.frequency]
	if !ok {
		return nil, fmt.Errorf("%w: OKX 不支持频率 %s", marketdata.ErrUnsupportedFrequency, req.frequency)
	}
	end := req.end
	if !req.start.IsZero() {
		// 有起点时只要从起点起的 limit 根：把终点收到第 limit 根之后，翻页就只覆盖要的这些。
		if last := advance(req.frequency, req.start, req.limit); end.IsZero() || last.Before(end) {
			end = last
		}
	}
	var cursor int64
	if !end.IsZero() {
		cursor = end.UnixMilli()
	}
	path := pathCandles
	byTime := map[int64]candle{}
	confirmed := 0
	// 翻页次数有上限：要的根数按整页算，加上切换接口、边界与上市时间的空页各一页。
	maxPages := req.limit/maxPageBars + 3
	for pages := 0; pages < maxPages; pages++ {
		want := wantedBars(req, cursor, confirmed)
		rows, err := fetchPage(ctx, client, domain, path, req.instID, bar, cursor, want)
		if err != nil {
			return nil, err
		}
		oldest := int64(0)
		for _, row := range rows {
			openMS, parseErr := row.openTime()
			if parseErr != nil {
				return nil, fmt.Errorf("%w: OKX K 线开盘时间：%v", marketdata.ErrProtocol, parseErr)
			}
			if oldest == 0 || openMS < oldest {
				oldest = openMS
			}
			if strings.TrimSpace(row[8]) != "1" {
				continue
			}
			if _, seen := byTime[openMS]; !seen {
				confirmed++
			}
			byTime[openMS] = row
		}
		reachedStart := !req.start.IsZero() && oldest != 0 && oldest <= req.start.UnixMilli()
		enough := req.start.IsZero() && confirmed >= req.limit
		if reachedStart || enough || (len(rows) == 0 && path == pathHistoryCandles) {
			return selectCandles(byTime, req), nil
		}
		if cursor != 0 && oldest >= cursor {
			return nil, fmt.Errorf("%w: OKX %s 翻页没有往前（游标 %d，最早 %d）", marketdata.ErrProtocol, path, cursor, oldest)
		}
		if len(rows) < want {
			path = pathHistoryCandles
		}
		if oldest != 0 {
			cursor = oldest
		}
	}
	return nil, fmt.Errorf("%w: OKX %s %s 翻了 %d 页还没取完", marketdata.ErrProtocol, req.instID, req.frequency, maxPages)
}

// wantedBars 是这一页要的根数：有起点时是游标到起点之间的根数，没有起点时是还差的根数加 1（最新一根可能还没定稿）。
func wantedBars(req candleRange, cursor int64, confirmed int) int {
	want := req.limit - confirmed + 1
	if !req.start.IsZero() && cursor != 0 {
		if step := req.frequency.Duration().Milliseconds(); step > 0 {
			want = int((cursor - req.start.UnixMilli() + step - 1) / step)
		}
	}
	return min(max(want, 1), maxPageBars)
}

// selectCandles 按开盘时间升序排好，只留 [start, end) 内的，再按 limit 截取（有起点取最早的，没有起点取最近的）。
func selectCandles(byTime map[int64]candle, req candleRange) []candle {
	times := make([]int64, 0, len(byTime))
	for openMS := range byTime {
		if !req.start.IsZero() && openMS < req.start.UnixMilli() {
			continue
		}
		if !req.end.IsZero() && openMS >= req.end.UnixMilli() {
			continue
		}
		times = append(times, openMS)
	}
	slices.Sort(times)
	if len(times) > req.limit {
		if req.start.IsZero() {
			times = times[len(times)-req.limit:]
		} else {
			times = times[:req.limit]
		}
	}
	out := make([]candle, 0, len(times))
	for _, openMS := range times {
		out = append(out, byTime[openMS])
	}
	return out
}

// fetchPage 取一页：after 为 0 时取最新的，否则取开盘时间早于 after 的；每页先取进程级令牌、单独设超时。
func fetchPage(ctx context.Context, client JSONGetter, domain, path, instID, bar string, after int64, limit int) ([]candle, error) {
	if err := admit(ctx, path); err != nil {
		return nil, err
	}
	query := url.Values{"instId": {instID}, "bar": {bar}, "limit": {strconv.Itoa(limit)}}
	if after > 0 {
		query.Set("after", strconv.FormatInt(after, 10))
	}
	pageCtx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	var rows []candle
	if err := get(pageCtx, client, domain, path, query, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// advance 返回 from 之后第 n 根的开盘时间（月线按日历月）。
func advance(frequency marketdata.Frequency, from time.Time, n int) time.Time {
	if frequency == marketdata.FrequencyMonth {
		return from.AddDate(0, n, 0)
	}
	return from.Add(time.Duration(n) * frequency.Duration())
}
