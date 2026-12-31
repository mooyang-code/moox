package okx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
)

const (
	// maxRubikPageBars 是 OKX Rubik 统计接口的单页条数上限（官方固定 100）。
	maxRubikPageBars = 100
	// okxRubikRecentMissingGrace 是历史/自动补采对“刚收盘但上游暂未发布”的保护窗口：
	// 距收盘不足 10 分钟的目标根若返回缺失，必须报 ErrNoClosedBar 触发重试，绝不提前把半成品空列写库锁死。
	okxRubikRecentMissingGrace = 10 * time.Minute
)

// rubikPeriods 是 OKX Rubik 合约统计接口的周期写法：日线必须传 1Dutc（UTC 00:00 对齐，不传 1D 避免 UTC+8 偏移）。
var rubikPeriods = map[marketdata.Frequency]string{
	marketdata.Frequency5Min:  "5m",
	marketdata.Frequency15Min: "15m",
	marketdata.Frequency30Min: "30m",
	marketdata.FrequencyHour:  "1H",
	marketdata.FrequencyDay:   "1Dutc",
}

type rubikOIPoint struct {
	openInterest float64 // oiCcy（基础币，与币安 sumOpenInterest 口径一致）
	oiValue      float64 // oiUsd（USD 名义价值，与币安 sumOpenInterestValue 口径一致）
}

type rubikRow []string

func (r rubikRow) timestampMS(minCols int) (int64, error) {
	if len(r) < minCols {
		return 0, fmt.Errorf("%w: OKX Rubik 统计行只有 %d 列（期望至少 %d 列）", marketdata.ErrProtocol, len(r), minCols)
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(r[0]), 10, 64)
	if err != nil || ms <= 0 {
		return 0, fmt.Errorf("%w: OKX Rubik 统计时间戳无效：%q", marketdata.ErrProtocol, r[0])
	}
	return ms, nil
}

func (r rubikRow) nonNegativeFloat(col int, label string) (float64, error) {
	if len(r) <= col {
		return 0, fmt.Errorf("%w: OKX Rubik 统计行缺少第 %d 列（%s）", marketdata.ErrProtocol, col, label)
	}
	val, err := strconv.ParseFloat(strings.TrimSpace(r[col]), 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, fmt.Errorf("%w: OKX Rubik 统计 %s 非法：%q", marketdata.ErrProtocol, label, r[col])
	}
	return val, nil
}

// fetchRubikOISeries 拉取 OKX 永续合约历史持仓量（[ts, oi, oiCcy, oiUsd]），一次请求同时提取 open_interest 与 oi_value。
func fetchRubikOISeries(ctx context.Context, client JSONGetter, domain, instID string, freq marketdata.Frequency, start, end time.Time, nowFn func() time.Time, realtime bool, retryDelay time.Duration) (map[time.Time]rubikOIPoint, error) {
	return fetchRubikWithRetry(ctx, pathRubikOpenInterest, instID, realtime, retryDelay, func() (map[time.Time]rubikOIPoint, error) {
		return fetchRubikSeriesOnce(ctx, client, domain, pathRubikOpenInterest, instID, freq, start, end, nowFn().UTC(), realtime, retryDelay, func(row rubikRow) (int64, rubikOIPoint, error) {
			tsMS, err := row.timestampMS(4)
			if err != nil {
				return 0, rubikOIPoint{}, err
			}
			oiCcy, err := row.nonNegativeFloat(2, "oiCcy")
			if err != nil {
				return 0, rubikOIPoint{}, err
			}
			oiUsd, err := row.nonNegativeFloat(3, "oiUsd")
			if err != nil {
				return 0, rubikOIPoint{}, err
			}
			return tsMS, rubikOIPoint{openInterest: oiCcy, oiValue: oiUsd}, nil
		})
	})
}

// fetchRubikRatioSeries 拉取 OKX 永续合约多空比统计（[ts, ratio]）。
func fetchRubikRatioSeries(ctx context.Context, client JSONGetter, domain, path, instID string, freq marketdata.Frequency, start, end time.Time, nowFn func() time.Time, realtime bool, retryDelay time.Duration) (map[time.Time]float64, error) {
	return fetchRubikWithRetry(ctx, path, instID, realtime, retryDelay, func() (map[time.Time]float64, error) {
		return fetchRubikSeriesOnce(ctx, client, domain, path, instID, freq, start, end, nowFn().UTC(), realtime, retryDelay, func(row rubikRow) (int64, float64, error) {
			tsMS, err := row.timestampMS(2)
			if err != nil {
				return 0, 0, err
			}
			ratio, err := row.nonNegativeFloat(1, "ratio")
			if err != nil {
				return 0, 0, err
			}
			return tsMS, ratio, nil
		})
	})
}

func fetchRubikWithRetry[V any](ctx context.Context, path, instID string, realtime bool, retryDelay time.Duration, fetchOnce func() (map[time.Time]V, error)) (map[time.Time]V, error) {
	maxAttempts := 1
	if realtime {
		maxAttempts = 1 + maxPriceRealtimeRetries
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		out, err := fetchOnce()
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
	return nil, fmt.Errorf("%w: OKX %s %s 目标根尚未就绪", marketdata.ErrNoClosedBar, path, instID)
}

// fetchRubikSeriesOnce 按 OKX Rubik 契约从区间终点往前分页拉取 [start, end) 内已过定稿稳定期的统计快照：
//   - ts 为 K 线开盘时刻 bar_start；
//   - begin 与 end 均为严格开区间（begin < ts < end），传 begin = firstMS - 1、end = cursor 即可精准覆盖 [first, lastCompleteEnd)；
//   - Rubik 无 confirm 字段，实测收盘后约 40～180 秒内仍存在更新与副本新旧版本混读，
//     故显式拒绝 now.Before(barEnd + marketfetch.OKXRubikSettleDelay)（240 秒），统一报 ErrNoClosedBar 防止写入未定稿值；
//   - 超出 OKX 约 1440 根保留深度或上市时间时返回空页：实时批次缺目标根或历史/自动补采距收盘不足 10 分钟缺目标根均报 ErrNoClosedBar，
//     仅对已过 10 分钟保护窗口的更早历史缺失正常停止并留空。
func fetchRubikSeriesOnce[V any](
	ctx context.Context,
	client JSONGetter,
	domain, path, instID string,
	freq marketdata.Frequency,
	start, end, now time.Time,
	realtime bool,
	retryDelay time.Duration,
	parseRow func(rubikRow) (int64, V, error),
) (map[time.Time]V, error) {
	period, ok := rubikPeriods[freq]
	if !ok {
		return nil, fmt.Errorf("%w: OKX 持仓量/多空比不支持频率 %s", marketdata.ErrUnsupportedFrequency, freq)
	}
	step := freq.Duration()
	if step <= 0 {
		return nil, fmt.Errorf("%w: OKX 持仓量/多空比不支持不定长周期 %s", marketdata.ErrUnsupportedFrequency, freq)
	}
	first := start.Truncate(step)
	if first.Before(start) {
		first = first.Add(step)
	}
	lastCompleteEnd := end.Truncate(step)
	if !lastCompleteEnd.After(first) {
		return map[time.Time]V{}, nil
	}

	stepMS := step.Milliseconds()
	firstMS := first.UnixMilli()
	beginMS := firstMS - 1
	cursor := lastCompleteEnd.UnixMilli()
	totalBars := int(lastCompleteEnd.Sub(first) / step)
	maxPages := totalBars/maxRubikPageBars + 3
	pageRetryWait := min(retryDelay, transientRetryDelay)

	out := make(map[time.Time]V, min(totalBars, maxRubikPageBars))
	var unclosedAt time.Time
	done := false
	for pages := 0; pages < maxPages; pages++ {
		want := min(max(int((cursor-firstMS+stepMS-1)/stepMS), 1), maxRubikPageBars)
		rows, err := fetchRubikPage(ctx, client, domain, path, instID, period, beginMS, cursor, want, pageRetryWait)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			done = true
			break
		}
		oldest := int64(0)
		for _, row := range rows {
			tsMS, val, parseErr := parseRow(row)
			if parseErr != nil {
				return nil, parseErr
			}
			if oldest == 0 || tsMS < oldest {
				oldest = tsMS
			}
			bs := barStart(time.UnixMilli(tsMS).UTC(), freq)
			be := freq.BarEnd(bs)
			if bs.Before(start) || be.After(end) {
				continue
			}
			if now.Before(be.Add(marketfetch.OKXRubikSettleDelay)) {
				unclosedAt = bs
				continue
			}
			out[bs] = val
		}
		if oldest >= cursor {
			return nil, fmt.Errorf("%w: OKX %s 翻页没有往前（游标 %d，最早 %d）", marketdata.ErrProtocol, path, cursor, oldest)
		}
		if oldest <= firstMS || len(rows) < want {
			done = true
			break
		}
		cursor = oldest
	}
	if !done {
		return nil, fmt.Errorf("%w: OKX %s %s 翻了 %d 页还没取完", marketdata.ErrProtocol, path, instID, maxPages)
	}
	if !unclosedAt.IsZero() {
		return nil, fmt.Errorf("%w: OKX %s %s %s 尚未收盘或未过定稿稳定期（需收盘后 %s）", marketdata.ErrNoClosedBar, path, instID, unclosedAt.Format(time.RFC3339), marketfetch.OKXRubikSettleDelay)
	}
	if realtime {
		for ts := first; ts.Before(lastCompleteEnd); ts = ts.Add(step) {
			if _, present := out[ts]; !present {
				return nil, fmt.Errorf("%w: OKX %s %s 实时目标根 %s 尚未发布", marketdata.ErrNoClosedBar, path, instID, ts.Format(time.RFC3339))
			}
		}
	} else {
		// 历史/自动补采保护：未收盘或距收盘不足 10 分钟的目标根若尚未发布，报 ErrNoClosedBar 触发重试，绝不提前写空锁死。
		for ts := first; ts.Before(lastCompleteEnd); ts = ts.Add(step) {
			if _, present := out[ts]; present {
				continue
			}
			barEnd := freq.BarEnd(ts)
			if now.Before(barEnd.Add(okxRubikRecentMissingGrace)) {
				return nil, fmt.Errorf("%w: OKX %s %s 刚收盘或未收盘根 %s 尚未发布（距收盘不足 %s）", marketdata.ErrNoClosedBar, path, instID, ts.Format(time.RFC3339), okxRubikRecentMissingGrace)
			}
		}
	}
	return out, nil
}

// fetchRubikPage 拉取单页 Rubik 统计数据；遇断连/5xx/服务忙且预算允许时重试一次，不重试限速/4xx/协议错误与单页超时。
func fetchRubikPage(ctx context.Context, client JSONGetter, domain, path, instID, period string, beginMS, endMS int64, limit int, retryWait time.Duration) ([]rubikRow, error) {
	query := url.Values{
		"instId": {instID},
		"period": {period},
		"begin":  {strconv.FormatInt(beginMS, 10)},
		"end":    {strconv.FormatInt(endMS, 10)},
		"limit":  {strconv.Itoa(limit)},
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := admit(ctx, path); err != nil {
			return nil, err
		}
		pageCtx, cancel := context.WithTimeout(ctx, pageTimeout)
		var rows []rubikRow
		err := get(pageCtx, client, domain, path, query, &rows)
		cancel()
		if err == nil {
			return rows, nil
		}
		if attempt == 0 && ctx.Err() == nil && isTransientOKXError(err) && sleepWithinBudget(ctx, retryWait) {
			continue
		}
		return nil, err
	}
	return nil, fmt.Errorf("%w: OKX %s 重试循环异常退出", marketdata.ErrProtocol, path)
}
