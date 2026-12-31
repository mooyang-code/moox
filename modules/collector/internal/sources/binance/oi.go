package binance

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	binanceapi "github.com/mooyang-code/moox/modules/collector/internal/sources/binance/client"
)

const (
	// futuresDataRequestInterval：币安 /futures/data/*（持仓量与多空比）按 IP 共享“每 5 分钟 1000 次”配额，
	// 进程级间隔 350ms（约 2.85 req/s，5 分钟上限约 857 次 < 1000 次），实时请求优先于补采请求。
	futuresDataRequestInterval = 350 * time.Millisecond
	// binanceFuturesDataRetention 是币安 /futures/data/* 统计接口的官方历史保留窗口（30 天）；
	// 预留 5 分钟时钟漂移安全垫，避免历史回补跨越 30 天边界时因服务端时钟偏快触发 HTTP 400。
	binanceFuturesDataRetention = 30*24*time.Hour - 5*time.Minute
	// futuresDataRecentMissingGrace 是历史/自动补采对“刚收盘但上游尚未发布”的保护窗口：
	// 距收盘不足 10 分钟的目标根若返回缺失，必须报 ErrNoClosedBar 触发重试，绝不提前把半成品空列写库锁死。
	futuresDataRecentMissingGrace = 10 * time.Minute
)

// defaultFuturesDataLimiter 是进程内唯一的 /futures/data/* 限速器（实时优先 + 429/418 指数退避）。
var defaultFuturesDataLimiter = newFundingLimiter(futuresDataRequestInterval, fundingBackoffBase, fundingBackoffMax)

func (a *MarketDataAdapter) activeFuturesDataLimiter() *fundingLimiter {
	if a != nil && a.futuresDataLimiter != nil {
		return a.futuresDataLimiter
	}
	return defaultFuturesDataLimiter
}

// fetchOpenInterestSeries 拉取 [start, end) 内每根已收盘 K 线的收盘持仓量（open_interest + oi_value）。
// 单次请求同时取出两列；实时批次目标根尚未就绪时在剩余预算内重试，仍缺失返回 ErrNoClosedBar；
// 历史回补早于 30 天保留窗口的区间自动截断（早于窗口的部分留空，不报错阻断 K 线补采）。
func (a *MarketDataAdapter) fetchOpenInterestSeries(ctx context.Context, symbol string, freq marketdata.Frequency, start, end time.Time, realtime bool) (map[time.Time]binanceapi.OpenInterestPoint, error) {
	return fetchFuturesDataWithRetry(ctx, a, binanceapi.SwapOpenInterestHistEndpoint, symbol, realtime, func() (map[time.Time]binanceapi.OpenInterestPoint, error) {
		return fetchFuturesDataSeriesOnce(ctx, a, symbol, freq, start, end, binanceapi.SwapOpenInterestHistEndpoint, realtime,
			func(reqCtx context.Context, req *binanceapi.FuturesDataRequest, domain string) ([]binanceapi.OpenInterestPoint, error) {
				return a.klineCollector.swapAPI.GetOpenInterestHistWithDomain(reqCtx, req, domain)
			},
			func(pt binanceapi.OpenInterestPoint) time.Time { return pt.Timestamp },
			func(pt binanceapi.OpenInterestPoint) binanceapi.OpenInterestPoint { return pt },
		)
	})
}

// fetchLongShortRatioSeries 拉取 [start, end) 内每根已收盘 K 线的收盘多空比快照。
func (a *MarketDataAdapter) fetchLongShortRatioSeries(ctx context.Context, symbol string, freq marketdata.Frequency, start, end time.Time, endpoint, label string, realtime bool) (map[time.Time]float64, error) {
	return fetchFuturesDataWithRetry(ctx, a, endpoint, symbol, realtime, func() (map[time.Time]float64, error) {
		return fetchFuturesDataSeriesOnce(ctx, a, symbol, freq, start, end, endpoint, realtime,
			func(reqCtx context.Context, req *binanceapi.FuturesDataRequest, domain string) ([]binanceapi.LongShortRatioPoint, error) {
				return a.klineCollector.swapAPI.GetLongShortRatioWithDomain(reqCtx, endpoint, label, req, domain)
			},
			func(pt binanceapi.LongShortRatioPoint) time.Time { return pt.Timestamp },
			func(pt binanceapi.LongShortRatioPoint) float64 { return pt.Ratio },
		)
	})
}

func fetchFuturesDataWithRetry[V any](ctx context.Context, a *MarketDataAdapter, endpoint, symbol string, realtime bool, fetchOnce func() (map[time.Time]V, error)) (map[time.Time]V, error) {
	maxAttempts := 1
	if realtime {
		maxAttempts = 1 + maxBasisRealtimeRetries
	}
	retryDelay := a.basisRetryDelay()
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
	return nil, fmt.Errorf("%w: 币安 %s %s 目标根尚未发布", marketdata.ErrNoClosedBar, endpoint, symbol)
}

// fetchFuturesDataSeriesOnce 向币安 /futures/data/* 分页拉取 [start, end) 内每根 K 线的收盘快照：
//   - 币安统计快照 timestamp 为精确时钟采样时刻（bar_end = bar_start + step），故 bar_start = bar_end - step；
//   - 按单页上限（500 根）切分精确子窗 [cursor, pageEndMS]（两端放宽 ±jitter），保证单页最多含 pageLimit 根，
//     无论币安服务端在超限时偏向 startTime 还是 endTime 均不会静默截断，且单页缺根或空页时仍继续推进至后续子窗；
//   - 历史回补早于 30 天保留窗口自动截断起点，整体早于窗口时 0 请求直接返回空表；
//   - 区间内若返回 bar_end > now（尚未收盘）报 ErrNoClosedBar；实时批次缺任意目标根或补采距收盘不足 10 分钟缺根均报 ErrNoClosedBar。
func fetchFuturesDataSeriesOnce[P any, V any](
	ctx context.Context,
	a *MarketDataAdapter,
	symbol string,
	freq marketdata.Frequency,
	start, end time.Time,
	endpoint string,
	realtime bool,
	callPage func(context.Context, *binanceapi.FuturesDataRequest, string) ([]P, error),
	pointTime func(P) time.Time,
	pointValue func(P) V,
) (map[time.Time]V, error) {
	period, err := binanceInterval(string(freq))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
	}
	step := freq.Duration()
	if step <= 0 {
		return nil, fmt.Errorf("%w: 币安永续持仓量/多空比不支持不定长周期 %s", marketdata.ErrUnsupportedFrequency, freq)
	}
	first := start.Truncate(step)
	if first.Before(start) {
		first = first.Add(step)
	}
	lastCompleteEnd := end.Truncate(step)
	if !lastCompleteEnd.After(first) {
		return map[time.Time]V{}, nil
	}

	now := a.now().UTC()
	firstBarEnd := first.Add(step)
	lastBarEnd := lastCompleteEnd
	var retentionCutoffMS int64
	if !realtime {
		cutoff := now.Add(-binanceFuturesDataRetention)
		retentionCutoffMS = cutoff.UnixMilli()
		if lastBarEnd.Before(cutoff) {
			return map[time.Time]V{}, nil
		}
		if firstBarEnd.Before(cutoff) {
			alignedCutoff := cutoff.Truncate(step)
			if alignedCutoff.Before(cutoff) {
				alignedCutoff = alignedCutoff.Add(step)
			}
			if alignedCutoff.After(firstBarEnd) {
				firstBarEnd = alignedCutoff
			}
			if firstBarEnd.After(lastBarEnd) {
				return map[time.Time]V{}, nil
			}
		}
	}

	stepMS := step.Milliseconds()
	jitterMS := futuresDataMaxJitterMS(step)
	lastBarEndMS := lastBarEnd.UnixMilli()
	totalBars := int(lastBarEnd.Sub(firstBarEnd)/step) + 1
	maxPages := totalBars/binanceapi.FuturesDataPageLimit + 3

	out := make(map[time.Time]V, min(totalBars, binanceapi.FuturesDataPageLimit))
	var unclosedAt time.Time
	cursor := firstBarEnd.UnixMilli()
	for pages := 0; cursor <= lastBarEndMS; pages++ {
		if pages >= maxPages {
			return nil, fmt.Errorf("%w: 币安 %s %s %s 翻了 %d 页还没取完", marketdata.ErrProtocol, endpoint, symbol, freq, maxPages)
		}
		remaining := int((lastBarEndMS-cursor)/stepMS) + 1
		pageLimit := min(max(remaining, 1), binanceapi.FuturesDataPageLimit)
		// 每页时间窗精确封顶在 [cursor, cursor + (pageLimit-1)*step]，最多包含 pageLimit 个周期点，
		// 避免大跨度补采（如 1000 根分块）因服务端按 endTime 截断而静默丢失前半段；
		// 同时两端放宽同等时钟抖动余量（±jitter）防闭区间滤掉 ±ms 抖动，非实时左侧不越过 30 天保留窗口。
		pageEndMS := min(lastBarEndMS, cursor+int64(pageLimit-1)*stepMS)
		reqStartMS := cursor - jitterMS
		if !realtime && reqStartMS < retentionCutoffMS {
			reqStartMS = retentionCutoffMS
		}
		reqEndMS := pageEndMS + jitterMS
		if reqEndMS < reqStartMS {
			reqEndMS = reqStartMS
		}
		rows, err := fetchFuturesDataPage(ctx, a, realtime, &binanceapi.FuturesDataRequest{
			Symbol:    symbol,
			Period:    period,
			Limit:     pageLimit,
			StartTime: time.UnixMilli(reqStartMS).UTC(),
			EndTime:   time.UnixMilli(reqEndMS).UTC(),
		}, callPage)
		if err != nil {
			return nil, classifyIndexKlineError(err)
		}
		if len(rows) > 0 {
			maxBarEndMS := int64(0)
			hasMax := false
			for _, row := range rows {
				rawTS := pointTime(row)
				barEnd, ok := alignFuturesDataBarEnd(rawTS, step)
				if !ok {
					return nil, fmt.Errorf("%w: 币安 %s 返回偏离周期网格的时间戳 %s（周期 %s）", marketdata.ErrProtocol, endpoint, rawTS.UTC().Format(time.RFC3339Nano), freq)
				}
				barEndMS := barEnd.UnixMilli()
				if !hasMax || barEndMS > maxBarEndMS {
					maxBarEndMS = barEndMS
					hasMax = true
				}
				barStart := barEnd.Add(-step)
				if barStart.Before(start) || barEnd.After(end) {
					continue
				}
				if now.Before(barEnd) {
					unclosedAt = barStart
					continue
				}
				out[barStart] = pointValue(row)
			}
			if !hasMax || maxBarEndMS < cursor {
				return nil, fmt.Errorf("%w: 币安 %s 翻页没有往前（游标 %d，最晚 %d）", marketdata.ErrProtocol, endpoint, cursor, maxBarEndMS)
			}
		}
		// 按本页确定性子窗终点推进游标：即使某页中间存在个别缺根或前段尚未上市返空页，也不提前中断丢失后续子窗。
		nextCursor := pageEndMS + stepMS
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
				return nil, fmt.Errorf("%w: 币安 %s %s 实时目标根 %s 尚未发布", marketdata.ErrNoClosedBar, endpoint, symbol, ts.Format(time.RFC3339))
			}
		}
	} else {
		// 历史/自动补采保护：未收盘或距收盘不足 10 分钟的根若暂未发布，必须报 ErrNoClosedBar 延迟重试，
		// 绝不能当成“历史缺失”永久写成空列锁死。
		for ts := firstBarEnd.Add(-step); ts.Before(lastCompleteEnd); ts = ts.Add(step) {
			if _, present := out[ts]; present {
				continue
			}
			barEnd := ts.Add(step)
			if now.Before(barEnd.Add(futuresDataRecentMissingGrace)) {
				return nil, fmt.Errorf("%w: 币安 %s %s 刚收盘或未收盘根 %s 尚未发布（距收盘不足 %s）", marketdata.ErrNoClosedBar, endpoint, symbol, ts.Format(time.RFC3339), futuresDataRecentMissingGrace)
			}
		}
	}
	return out, nil
}

// fetchFuturesDataPage 受 fapi 封禁检查与 /futures/data/* 独立限速器双重保护，支持多域名 failover 与瞬时断连/5xx 单次重试。
func fetchFuturesDataPage[P any](
	ctx context.Context,
	a *MarketDataAdapter,
	realtime bool,
	req *binanceapi.FuturesDataRequest,
	callPage func(context.Context, *binanceapi.FuturesDataRequest, string) ([]P, error),
) ([]P, error) {
	domains := a.klineCollector.client.SwapDomains()
	governor := a.weightGovernor()
	limiter := a.activeFuturesDataLimiter()
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		for index, domain := range domains {
			if err := governor.Admit(ctx, domain); err != nil {
				return nil, err
			}
			if err := limiter.Wait(ctx, realtime); err != nil {
				return nil, err
			}
			// 排队等待期间可能由其他 K 线请求触发 418 封禁或权重软上限，发包前复核一次避免向已封禁域名发请求。
			if err := governor.Admit(ctx, domain); err != nil {
				return nil, err
			}
			attemptCtx, cancel := endpointAttemptContext(ctx, len(domains)-index)
			rows, err := callPage(attemptCtx, req, domain)
			cancel()
			limiter.Done(err)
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

func futuresDataMaxJitterMS(step time.Duration) int64 {
	stepMS := step.Milliseconds()
	if stepMS <= 0 {
		return 0
	}
	return min(stepMS/10, int64(10*time.Second/time.Millisecond))
}

// alignFuturesDataBarEnd 将币安 /futures/data/* 的采样时间戳对齐到最近的周期收盘边界 barEnd：
// 币安统计快照在整点时刻采样（实测 sumOpenInterestValue/sumOpenInterest 与该时刻价格误差 < 1 bps），
// 因此 timestamp 对应 [barEnd - step, barEnd) 的收盘快照；允许极小系统时钟抖动（min(step/10, 10s)），
// 超出抖动范围返回 false 以便上层按协议异常拦截，防止中途采样错挂到相邻根。
func alignFuturesDataBarEnd(ts time.Time, step time.Duration) (time.Time, bool) {
	stepMS := step.Milliseconds()
	if stepMS <= 0 {
		return time.Time{}, false
	}
	ms := ts.UTC().UnixMilli()
	if ms <= 0 {
		return time.Time{}, false
	}
	nearest := ((ms + stepMS/2) / stepMS) * stepMS
	diff := ms - nearest
	if diff < 0 {
		diff = -diff
	}
	if diff > futuresDataMaxJitterMS(step) {
		return time.Time{}, false
	}
	return time.UnixMilli(nearest).UTC(), true
}
