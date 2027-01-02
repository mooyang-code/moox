// Package tdxkline 是通达信 K 线按偏移取数的公共部分（A 股、港股共用）。
//
// 通达信只能按“从服务端最新一根往前数的偏移 + 根数”取 K 线。这里按交易序号把请求区间换成取数窗口，分页取回，
// 窗口偏旧或过冲偏新时做有界线性修正（最多 3 次），多段分散停牌导致 3 次线性修正仍未覆盖目标区间时接入有界二分寻页兜底
// （探针 <= 5 次，单次日内有界取数总请求/建连 <= 9 次）。市场相关的部分由调用方在 Source 里给出：
// 算偏移的时钟、按页取数、归一化。
package tdxkline

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	tdxwire "github.com/mooyang-code/moox/modules/collector/internal/tdx"
	"github.com/mooyang-code/moox/packages/barclock"
)

// Source 是一次取数里与市场相关的部分。
type Source struct {
	// Symbol 是行情源代码，只用于报错。
	Symbol string
	// Ordinals 是这个频率算偏移用的时钟，barWindow、窗口修正只用它：交易序号要与服务端的根数一致。
	// 一般就是市场日历的时钟；服务端的根数与日历不同时（港股半日市通达信下午也补满）要给按服务端数法的时钟。
	// 周线、月线不按区间取，可以为空。
	Ordinals barclock.Clock
	// PageSize 是单页最多取多少根。
	PageSize int
	// FetchPage 从偏移 offset 起往前取 count 根（offset 从服务端最新一根往前数），按时间升序返回。
	FetchPage func(ctx context.Context, offset, count int) ([]tdxwire.Bar, error)
	// Normalize 把取回的根换成规范行，按时间升序：用市场日历的真实时钟换算时间标签，丢掉还没收盘、不在交易桶上的根。
	Normalize func(bars []tdxwire.Bar) ([]marketdata.NormalizedKline, error)
}

const (
	// maxWindowShiftRetries 是日内窗口线性平移修正重取的次数上限。
	maxWindowShiftRetries = 3
	// maxBinarySearchProbes 是线性修正耗尽后有界二分寻页的探针次数硬上限。
	maxBinarySearchProbes = 5
	// maxTotalPageRequests 是单次日内寻页 Fetch（初始探测 + 线性平移 + 二分探针 + 最终拉取）的总请求/建连硬上限。
	maxTotalPageRequests = 9
)

type windowPlan struct {
	offset    int
	count     int
	intraday  bool
	hasRange  bool
	firstWant time.Time
	lastWant  time.Time
	startOrd  int64
	endOrd    int64
}

type ordinalAnchor struct {
	valid  bool
	offset int
	ord    int64
}

// Fetch 按请求取 K 线：算出取数窗口，分页取回、归一化；日内窗口偏离时先做最多 3 次线性平移，
// 多段分散停牌仍未覆盖目标区间时接入有界二分寻页兜底（探针 <= 5 次、总请求 <= 9 次）。
// 取数出错包成 ErrProtocol（上下文结束时原样返回上下文的错误）；区间跨越服务端最早历史起点或修正耗尽仍无法覆盖时报 ErrHistoryCoverage；
// 目标尚无已收盘 K 线、请求未来时段、区间整段早于服务端最早可用历史（如新股上市前）或整段停牌时报 ErrNoClosedBar。
func Fetch(ctx context.Context, req marketdata.KlineRequest, now time.Time, src Source) ([]marketdata.NormalizedKline, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	plan, err := buildWindowPlan(req, now, src.Ordinals)
	if err != nil {
		return nil, err
	}
	pageRequests := 0
	if !plan.intraday {
		bars, reachedOldest, fetchErr := fetchRangeCounted(ctx, src, plan.offset, plan.count, &pageRequests)
		if fetchErr != nil {
			return nil, wrapFetchError(ctx, src.Symbol, fetchErr)
		}
		rows, normErr := src.Normalize(bars)
		if normErr != nil {
			return nil, normErr
		}
		if len(rows) == 0 {
			return nil, marketdata.ErrNoClosedBar
		}
		if plan.hasRange && reachedOldest && rows[0].BarStart.After(plan.firstWant) {
			return nil, fmt.Errorf("%w: %s 服务端最早历史 %s 晚于请求起点 %s", marketdata.ErrHistoryCoverage, src.Symbol, rows[0].BarStart.UTC().Format(time.RFC3339), plan.firstWant.UTC().Format(time.RFC3339))
		}
		if plan.hasRange && !slices.ContainsFunc(rows, func(row marketdata.NormalizedKline) bool { return rowInRange(req, row) }) {
			return nil, marketdata.ErrNoClosedBar
		}
		return rows, nil
	}

	return fetchIntradayWithFallback(ctx, req, src, plan, &pageRequests)
}

func fetchIntradayWithFallback(ctx context.Context, req marketdata.KlineRequest, src Source, plan windowPlan, pageRequests *int) ([]marketdata.NormalizedKline, error) {
	if src.PageSize <= 0 {
		return nil, fmt.Errorf("%w: tdx page size must be positive", marketdata.ErrInvalidRequest)
	}
	baseCount := plan.count
	initialPages := (baseCount + src.PageSize - 1) / src.PageSize
	if initialPages > maxTotalPageRequests {
		// 超大跨度请求单轮即超过单次日内 Fetch 的 9 页硬上限：仅在 offset=0 发 1 次单页探针区分标的无数据（ErrNoClosedBar）
		// 或新股全量历史不足 1 页，其余情况立即返回 ErrHistoryCoverage，确保单次 Fetch 绝不突破 9 页请求预算。
		bars, reachedOldest, err := fetchRangeCounted(ctx, src, 0, src.PageSize, pageRequests)
		if err != nil {
			return nil, wrapFetchError(ctx, src.Symbol, err)
		}
		rows, err := src.Normalize(bars)
		if err != nil {
			return nil, err
		}
		if len(bars) == 0 || (len(rows) == 0 && reachedOldest) || (len(rows) > 0 && rows[len(rows)-1].BarStart.Before(req.StartTime)) {
			return nil, marketdata.ErrNoClosedBar
		}
		if reachedOldest {
			doneRows, done, doneErr := evaluateIntradayWindow(req, src.Symbol, plan, 0, len(bars), rows, true, true)
			if done {
				return doneRows, doneErr
			}
		}
		return nil, fmt.Errorf("%w: %s 单次日内请求跨越 %d 页，超过有界寻页上限 %d 页", marketdata.ErrHistoryCoverage, src.Symbol, initialPages, maxTotalPageRequests)
	}
	singlePageTarget := baseCount <= src.PageSize
	// spanCount 是目标区间 [firstWant, lastWant] 在算偏移时钟下最多包含的服务端根数；
	// 额外加 1 根用于覆盖 firstWant 自身停牌时紧邻其前的证明根（与 buildWindowPlan 的 baseCount 口径一致）。
	spanCount := max(int(plan.endOrd-plan.startOrd)+1, 1)
	sweepWindowBars := spanCount + 1
	minTargetPages := (sweepWindowBars + src.PageSize - 1) / src.PageSize
	offset, count := plan.offset, baseCount
	fromNewest := false

	// 搜索目标右端临界偏移 k*（满足 bar[k*].BarStart >= plan.lastWant 的最大偏移）的可行上下界 [low, high]（high < 0 表示尚未封顶）。
	low, high := 0, -1
	var lowAnchor, highAnchor ordinalAnchor
	lastBackShift := 0
	probedFullOffsets := make(map[int]struct{}, maxTotalPageRequests)

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if count >= src.PageSize {
			probedFullOffsets[offset] = struct{}{}
		}
		bars, reachedOldest, err := fetchRangeCounted(ctx, src, offset, count, pageRequests)
		if err != nil {
			return nil, wrapFetchError(ctx, src.Symbol, err)
		}
		rows, err := src.Normalize(bars)
		if err != nil {
			return nil, err
		}

		if !singlePageTarget && attempt > 0 && !fromNewest && count == src.PageSize {
			doneRows, done, doneErr := completeMultiPageFromProbe(ctx, req, src, plan, baseCount, offset, bars, rows, reachedOldest, pageRequests)
			if done {
				return doneRows, doneErr
			}
		} else {
			doneRows, done, doneErr := evaluateIntradayWindow(req, src.Symbol, plan, offset, len(bars), rows, reachedOldest, fromNewest)
			if done {
				return doneRows, doneErr
			}
		}

		coveredEnd := offset == 0 || (len(rows) > 0 && !rows[len(rows)-1].BarStart.Before(plan.lastWant))
		updateSearchBounds(src.Ordinals, plan, offset, len(bars), rows, coveredEnd, &low, &high, &lowAnchor, &highAnchor)

		if high >= 0 && low > high {
			return nil, fmt.Errorf("%w: %s 的取数窗口线性修正 %d 次后无可行区间覆盖 [%s, %s)", marketdata.ErrHistoryCoverage, src.Symbol, attempt, plan.firstWant.UTC().Format(time.RFC3339), formatEndTime(req.EndTime))
		}

		if attempt == maxWindowShiftRetries {
			break
		}

		// 首次取空（服务端总根数 <= offset）且从最新一根一次取起的页数在总请求预算内时，沿用从最新一根整段取起的快捷路径
		// （覆盖新股上市前分块与上市后长期停牌场景，保持 fromNewest 语义准确区分 ErrNoClosedBar 与 ErrHistoryCoverage）；
		// 超出预算时在 offset=0 拉完整一页（src.PageSize），避免港股半日市下午 36 根补根被小窗口截满导致误判无已收盘数据。
		if attempt == 0 && len(bars) == 0 && offset > 0 {
			fullCount := baseCount + offset
			fullPages := (fullCount + src.PageSize - 1) / src.PageSize
			if *pageRequests+fullPages <= maxTotalPageRequests {
				fromNewest = true
				offset, count = 0, fullCount
				continue
			}
			if *pageRequests >= maxTotalPageRequests {
				break
			}
			offset, count = 0, src.PageSize
			continue
		}

		// 若上下界已收窄到可用最小目标页数一次连续扫齐，直接转入收尾阶段一次拉齐，不再多走线性跳转。
		if high >= 0 {
			sweepNeed := (high - low) + sweepWindowBars
			sweepPages := (sweepNeed + src.PageSize - 1) / src.PageSize
			if sweepPages <= minTargetPages && *pageRequests+sweepPages <= maxTotalPageRequests {
				break
			}
		}

		// 服务端返回了原始根但归一化全被丢弃（例如港股半日市下午补根或未收盘根占满当前小页）：
		// 绝不能误判无数据，扩大到完整单页继续向更旧偏移跨过补根。
		if len(bars) > 0 && len(rows) == 0 {
			if *pageRequests >= maxTotalPageRequests {
				break
			}
			nextOffset := offset
			if count >= src.PageSize {
				nextOffset = offset + len(bars)
			}
			if high >= 0 && nextOffset > high {
				break
			}
			offset, count = nextOffset, src.PageSize
			continue
		}

		// 首轮未命中后的重试一律拉满单页（src.PageSize），同一次请求成本下获得最大覆盖与容错余量。
		count = src.PageSize
		if *pageRequests+1 >= maxTotalPageRequests {
			break
		}

		var nextOffset int
		if !coveredEnd {
			if len(rows) == 0 {
				nextOffset = low
			} else {
				gotOrd, ordErr := src.Ordinals.Ordinal(barclock.Bucket{Key: rows[len(rows)-1].BarStart})
				if ordErr != nil {
					break
				}
				shift := max(int(plan.endOrd-gotOrd), 1)
				nextOffset = max(offset-shift, low)
			}
		} else if rows[0].BarStart.Before(plan.lastWant) {
			idx := firstRowAtOrAfter(rows, plan.lastWant)
			step := max(len(rows)-1-idx, 0)
			lastBackShift = max(step, 1)
			nextOffset = max(offset+step, low)
		} else {
			gotOldestOrd, ordErr := src.Ordinals.Ordinal(barclock.Bucket{Key: rows[0].BarStart})
			if ordErr != nil {
				break
			}
			backShift := max(int(gotOldestOrd-plan.startOrd), 1)
			lastBackShift = backShift
			nextOffset = offset + backShift
		}

		// 一旦线性步长跳出已收敛的 [low, high]（说明目标已被双侧夹逼，继续线性跳只会过冲或重复请求），
		// 或即将重复已拉满单页的偏移，立即转入有界二分 / 连续扫页阶段。
		if high >= 0 && (nextOffset < low || nextOffset > high) {
			break
		}
		if nextOffset < low {
			nextOffset = low
		}
		if _, seen := probedFullOffsets[nextOffset]; seen {
			break
		}
		offset = nextOffset
	}

	// 线性修正已耗尽或已夹逼：先核对目标区间是否仍具有可行解（[low, high] 非空）。
	if high >= 0 && low > high {
		return nil, fmt.Errorf("%w: %s 的取数窗口线性修正 %d 次后无可行区间覆盖 [%s, %s)", marketdata.ErrHistoryCoverage, src.Symbol, maxWindowShiftRetries, plan.firstWant.UTC().Format(time.RFC3339), formatEndTime(req.EndTime))
	}
	if high < 0 {
		high = offset + max(lastBackShift*2, src.PageSize*4)
	}

	finalPages := (baseCount + src.PageSize - 1) / src.PageSize
	tailReserve := max(finalPages-1, 0)
	probeLimit := min(maxBinarySearchProbes, maxTotalPageRequests-*pageRequests)
	if probeLimit <= 0 {
		return nil, fmt.Errorf("%w: %s 的取数窗口修正 %d 次后请求预算已满", marketdata.ErrHistoryCoverage, src.Symbol, maxWindowShiftRetries)
	}

	probeCount := src.PageSize
	slack := max(finalPages*probeCount-baseCount, 0)
	probesUsed := 0
	lastSide := 0
	sameSide := 0

	for low <= high && *pageRequests < maxTotalPageRequests {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remPages := maxTotalPageRequests - *pageRequests
		sweepNeed := (high - low) + sweepWindowBars
		sweepPages := (sweepNeed + src.PageSize - 1) / src.PageSize
		// 当剩余 [low, high] 加上目标窗口跨度可一次性连续扫齐，且不高于最小目标页数，或预算/探针即将见底时，
		// 直接连续拉齐 [low, low+sweepNeed)，一步覆盖所有可能的 k* 位置。
		if sweepPages <= remPages && (sweepPages <= minTargetPages || remPages <= sweepPages+1 || probesUsed >= probeLimit) {
			sweepCount := sweepPages * src.PageSize
			bars, reachedOldest, err := fetchRangeCounted(ctx, src, low, sweepCount, pageRequests)
			if err != nil {
				return nil, wrapFetchError(ctx, src.Symbol, err)
			}
			rows, err := src.Normalize(bars)
			if err != nil {
				return nil, err
			}
			doneRows, done, doneErr := evaluateIntradayWindow(req, src.Symbol, plan, low, len(bars), rows, reachedOldest, false)
			if done {
				return doneRows, doneErr
			}
			// 正常情况下连续扫页必定终结；若因异常全补根页未终结，更新边界防止死循环。
			coveredEnd := low == 0 || (len(rows) > 0 && !rows[len(rows)-1].BarStart.Before(plan.lastWant))
			prevLow, prevHigh := low, high
			updateSearchBounds(src.Ordinals, plan, low, len(bars), rows, coveredEnd, &low, &high, &lowAnchor, &highAnchor)
			if low == prevLow && high == prevHigh {
				break
			}
			continue
		}

		if probesUsed >= probeLimit || *pageRequests+1+tailReserve > maxTotalPageRequests {
			break
		}

		probeOffset := chooseBinaryProbeOffset(low, high, plan.endOrd, slack/2, lowAnchor, highAnchor, sameSide)
		if _, seen := probedFullOffsets[probeOffset]; seen {
			probeOffset = pickUnprobedOffset(low, high, probeOffset, probedFullOffsets)
			if probeOffset < 0 {
				break
			}
		}
		probedFullOffsets[probeOffset] = struct{}{}
		probesUsed++
		bars, reachedOldest, err := fetchRangeCounted(ctx, src, probeOffset, probeCount, pageRequests)
		if err != nil {
			return nil, wrapFetchError(ctx, src.Symbol, err)
		}
		rows, err := src.Normalize(bars)
		if err != nil {
			return nil, err
		}

		if singlePageTarget {
			doneRows, done, doneErr := evaluateIntradayWindow(req, src.Symbol, plan, probeOffset, len(bars), rows, reachedOldest, false)
			if done {
				return doneRows, doneErr
			}
		} else {
			doneRows, done, doneErr := completeMultiPageFromProbe(ctx, req, src, plan, baseCount, probeOffset, bars, rows, reachedOldest, pageRequests)
			if done {
				return doneRows, doneErr
			}
		}

		coveredEnd := probeOffset == 0 || (len(rows) > 0 && !rows[len(rows)-1].BarStart.Before(plan.lastWant))
		if !coveredEnd {
			if lastSide == -1 {
				sameSide++
			} else {
				lastSide, sameSide = -1, 1
			}
		} else {
			if lastSide == 1 {
				sameSide++
			} else {
				lastSide, sameSide = 1, 1
			}
		}
		prevLow, prevHigh := low, high
		updateSearchBounds(src.Ordinals, plan, probeOffset, len(bars), rows, coveredEnd, &low, &high, &lowAnchor, &highAnchor)
		if low == prevLow && high == prevHigh {
			// 若本次探针因边界全归一化为空等极端情形未收缩区间，保底前移 1 格避免原地重复。
			if coveredEnd {
				low = probeOffset + 1
			} else {
				high = probeOffset - 1
			}
		}
	}

	return nil, fmt.Errorf("%w: %s 的取数窗口经 %d 次线性修正与 %d 次二分探针后仍未覆盖目标区间 [%s, %s)", marketdata.ErrHistoryCoverage, src.Symbol, maxWindowShiftRetries, probesUsed, plan.firstWant.UTC().Format(time.RFC3339), formatEndTime(req.EndTime))
}

func completeMultiPageFromProbe(
	ctx context.Context,
	req marketdata.KlineRequest,
	src Source,
	plan windowPlan,
	baseCount int,
	probeOffset int,
	probeBars []tdxwire.Bar,
	probeRows []marketdata.NormalizedKline,
	probeReachedOldest bool,
	pageRequests *int,
) ([]marketdata.NormalizedKline, bool, error) {
	doneRows, done, doneErr := evaluateIntradayWindow(req, src.Symbol, plan, probeOffset, len(probeBars), probeRows, probeReachedOldest, false)
	if done {
		return doneRows, true, doneErr
	}
	coveredEnd := probeOffset == 0 || (len(probeRows) > 0 && !probeRows[len(probeRows)-1].BarStart.Before(plan.lastWant))
	if !coveredEnd || len(probeRows) == 0 {
		return nil, false, nil
	}
	if probeRows[0].BarStart.After(plan.lastWant) {
		return nil, false, nil
	}
	needOlder := baseCount
	if src.Ordinals != nil {
		if oldestOrd, ordErr := src.Ordinals.Ordinal(barclock.Bucket{Key: probeRows[0].BarStart}); ordErr == nil && oldestOrd >= plan.startOrd {
			needOlder = int(oldestOrd-plan.startOrd) + 1
		}
	}
	olderPages := (needOlder + src.PageSize - 1) / src.PageSize
	if olderPages <= 0 || *pageRequests+olderPages > maxTotalPageRequests {
		return nil, false, nil
	}
	olderOffset := probeOffset + len(probeBars)
	olderBars, olderReachedOldest, err := fetchRangeCounted(ctx, src, olderOffset, needOlder, pageRequests)
	if err != nil {
		return nil, true, wrapFetchError(ctx, src.Symbol, err)
	}
	mergedBars := make([]tdxwire.Bar, 0, len(olderBars)+len(probeBars))
	for _, bar := range olderBars {
		if len(mergedBars) == 0 || bar.Time.After(mergedBars[len(mergedBars)-1].Time) {
			mergedBars = append(mergedBars, bar)
		}
	}
	for _, bar := range probeBars {
		if len(mergedBars) == 0 || bar.Time.After(mergedBars[len(mergedBars)-1].Time) {
			mergedBars = append(mergedBars, bar)
		}
	}
	mergedRows, normErr := src.Normalize(mergedBars)
	if normErr != nil {
		return nil, true, normErr
	}
	return evaluateIntradayWindow(req, src.Symbol, plan, probeOffset, len(mergedBars), mergedRows, olderReachedOldest, false)
}

func evaluateIntradayWindow(req marketdata.KlineRequest, symbol string, plan windowPlan, offset, rawCount int, rows []marketdata.NormalizedKline, reachedOldest, fromNewest bool) ([]marketdata.NormalizedKline, bool, error) {
	coveredEnd := offset == 0 || (len(rows) > 0 && !rows[len(rows)-1].BarStart.Before(plan.lastWant))
	coveredStart := len(rows) > 0 && !rows[0].BarStart.After(plan.firstWant)

	if coveredEnd && coveredStart {
		if !slices.ContainsFunc(rows, func(row marketdata.NormalizedKline) bool { return rowInRange(req, row) }) {
			return nil, true, marketdata.ErrNoClosedBar
		}
		return rows, true, nil
	}
	// 严格区分“服务端真无原始 K 线（rawCount==0 或全量都被归一化过滤且已到最早历史）”与
	// “港股半日市下午补根/未收盘根占满当前页但服务端还有更早数据（rawCount>0 && len(rows)==0 && !reachedOldest）”。
	if offset == 0 {
		if rawCount == 0 || (len(rows) == 0 && reachedOldest) || (len(rows) > 0 && rows[len(rows)-1].BarStart.Before(req.StartTime)) {
			return nil, true, marketdata.ErrNoClosedBar
		}
	}
	if coveredEnd && reachedOldest {
		if !slices.ContainsFunc(rows, func(row marketdata.NormalizedKline) bool { return rowInRange(req, row) }) {
			return nil, true, marketdata.ErrNoClosedBar
		}
		oldestText := "空"
		if len(rows) > 0 {
			oldestText = rows[0].BarStart.UTC().Format(time.RFC3339)
		}
		return nil, true, fmt.Errorf("%w: %s 服务端最早历史 %s 晚于请求起点 %s", marketdata.ErrHistoryCoverage, symbol, oldestText, plan.firstWant.UTC().Format(time.RFC3339))
	}
	return nil, false, nil
}

func updateSearchBounds(clock barclock.Clock, plan windowPlan, offset, rawCount int, rows []marketdata.NormalizedKline, coveredEnd bool, low, high *int, lowAnchor, highAnchor *ordinalAnchor) {
	if !coveredEnd {
		// 原始页非空但全被归一化丢弃（例如港股半日市下午补根）时，无法仅凭 len(rows)==0 断定该偏移早于目标右端。
		if rawCount > 0 && len(rows) == 0 {
			return
		}
		if *high < 0 || offset-1 < *high {
			*high = offset - 1
		}
		if len(rows) > 0 && clock != nil {
			if ord, err := clock.Ordinal(barclock.Bucket{Key: rows[len(rows)-1].BarStart}); err == nil {
				// 停牌只会减少服务端根数，不会超过算偏移时钟的交易序号差：
				// 若最新有效根比目标右端旧 s 个交易序号，则临界偏移 k* 必满足 k* >= offset - s。
				if ord < plan.endOrd {
					s := int(plan.endOrd - ord)
					if lower := max(offset-s, 0); lower > *low {
						*low = lower
					}
				}
				if !highAnchor.valid || offset < highAnchor.offset {
					*highAnchor = ordinalAnchor{valid: true, offset: offset, ord: ord}
				}
			}
		}
		return
	}
	if len(rows) == 0 {
		// offset == 0 且原始根非空但全被归一化丢弃（例如港股半日市下午补根）：目标必在已跳过补根的更旧位置。
		if rawCount > 0 {
			*low = max(*low, offset+rawCount)
		}
		return
	}
	if !rows[0].BarStart.Before(plan.lastWant) {
		anchorOff := offset + len(rows) - 1
		*low = max(*low, anchorOff)
		if clock != nil {
			if ord, err := clock.Ordinal(barclock.Bucket{Key: rows[0].BarStart}); err == nil {
				// 停牌只会减少服务端根数：若本页最旧有效根不早于目标右端（差 d >= 0 个交易序号），
				// 则临界偏移 k* 必满足 k* <= (offset + rawCount - 1) + d。
				if ord >= plan.endOrd && rawCount > 0 {
					upper := offset + rawCount - 1 + int(ord-plan.endOrd)
					if *high < 0 || upper < *high {
						*high = upper
					}
				}
				if !lowAnchor.valid || anchorOff > lowAnchor.offset {
					*lowAnchor = ordinalAnchor{valid: true, offset: anchorOff, ord: ord}
				}
			}
		}
		return
	}
	// 本页跨过 plan.lastWant：直接把 k* 夹逼到精确窄区间（无丢弃补根时 low == high == k*）。
	idx := firstRowAtOrAfter(rows, plan.lastWant)
	exactLow := offset + (len(rows) - 1 - idx)
	*low = max(*low, exactLow)
	if rawCount >= len(rows) {
		exactHigh := offset + rawCount - 1 - idx
		if *high < 0 || exactHigh < *high {
			*high = exactHigh
		}
	}
}

func pickUnprobedOffset(low, high, preferred int, seen map[int]struct{}) int {
	mid := low + (high-low)/2
	if _, ok := seen[mid]; !ok {
		return mid
	}
	for delta := 1; delta <= high-low; delta++ {
		if cand := preferred + delta; cand <= high {
			if _, ok := seen[cand]; !ok {
				return cand
			}
		}
		if cand := preferred - delta; cand >= low {
			if _, ok := seen[cand]; !ok {
				return cand
			}
		}
	}
	return -1
}

func chooseBinaryProbeOffset(low, high int, targetEndOrd int64, centerSlack int, lowAnchor, highAnchor ordinalAnchor, sameSide int) int {
	if high <= low {
		return low
	}
	span := high - low
	mid := low + span/2
	if sameSide >= 2 {
		return mid
	}
	if !lowAnchor.valid || !highAnchor.valid || highAnchor.offset <= lowAnchor.offset || lowAnchor.ord <= highAnchor.ord {
		return mid
	}
	if targetEndOrd > lowAnchor.ord || targetEndOrd < highAnchor.ord {
		return mid
	}
	ordSpan := lowAnchor.ord - highAnchor.ord
	offSpan := int64(highAnchor.offset - lowAnchor.offset)
	est := lowAnchor.offset + int((lowAnchor.ord-targetEndOrd)*offSpan/ordSpan) - centerSlack
	if span < 4 {
		return mid
	}
	margin := max(span/32, 1)
	return min(max(est, low+margin), high-margin)
}

func firstRowAtOrAfter(rows []marketdata.NormalizedKline, target time.Time) int {
	for i, row := range rows {
		if !row.BarStart.Before(target) {
			return i
		}
	}
	return len(rows) - 1
}

func rowInRange(req marketdata.KlineRequest, row marketdata.NormalizedKline) bool {
	if !req.StartTime.IsZero() && row.BarStart.Before(req.StartTime) {
		return false
	}
	if !req.EndTime.IsZero() && !row.BarStart.Before(req.EndTime) {
		return false
	}
	return true
}

func wrapFetchError(ctx context.Context, symbol string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: fetch %s: %v", marketdata.ErrProtocol, symbol, err)
}

func formatEndTime(end time.Time) string {
	if end.IsZero() {
		return "now"
	}
	return end.UTC().Format(time.RFC3339)
}

// buildWindowPlan 把请求换成通达信的初始取数窗口与交易桶边界：offset 是从服务端最新一根往前数的偏移，count 是根数。
//
// 服务端最新一根：交易时段内是正在形成的那根，休市时是最近收盘的那根（午休时即上午最后一根）。
// 目标区间包含交易桶、但连区间内第一根交易桶到 now 都尚未收盘（含请求未来时段）时直接报 ErrNoClosedBar；
// 请求区间整段落在过去的非交易时段内（没有任何交易桶）时报 ErrHistoryCoverage。
func buildWindowPlan(req marketdata.KlineRequest, now time.Time, clock barclock.Clock) (windowPlan, error) {
	if !req.StartTime.IsZero() && !now.IsZero() && req.StartTime.After(now) {
		return windowPlan{}, marketdata.ErrNoClosedBar
	}
	frequency, _ := req.FrequencyValue()
	if req.StartTime.IsZero() || frequency.Duration() <= 0 || frequency.Duration() > 24*time.Hour {
		return windowPlan{offset: 0, count: req.Limit + 1}, nil
	}
	if clock == nil {
		return windowPlan{}, fmt.Errorf("%w: %s 没有算取数偏移的时钟", marketdata.ErrUnsupportedFrequency, req.Frequency)
	}
	if !req.EndTime.IsZero() && !req.EndTime.After(req.StartTime) {
		return windowPlan{}, fmt.Errorf("%w: [%s, %s) 内没有交易时段的 K 线", marketdata.ErrHistoryCoverage, req.StartTime.UTC().Format(time.RFC3339), req.EndTime.UTC().Format(time.RFC3339))
	}

	before, err := clock.LatestClosed(req.StartTime)
	if err != nil {
		return windowPlan{}, err
	}
	firstBucket, err := clock.Next(before)
	if err != nil {
		return windowPlan{}, err
	}
	if !req.EndTime.IsZero() && !firstBucket.Start.Before(req.EndTime) {
		return windowPlan{}, fmt.Errorf("%w: [%s, %s) 内没有交易时段的 K 线", marketdata.ErrHistoryCoverage, req.StartTime.UTC().Format(time.RFC3339), req.EndTime.UTC().Format(time.RFC3339))
	}
	// 区间内存在交易桶，但连第一个交易桶在 now 时刻都尚未收盘（请求正在形成的根或未来时段）。
	if firstBucket.End.After(now) {
		return windowPlan{}, marketdata.ErrNoClosedBar
	}

	latestClosedNow, err := clock.LatestClosed(now)
	if err != nil {
		return windowPlan{}, err
	}
	newest, err := clock.Ordinal(latestClosedNow)
	if err != nil {
		return windowPlan{}, err
	}
	if _, forming, err := clock.BucketAt(now); err != nil {
		return windowPlan{}, err
	} else if forming {
		newest++
	}

	startOrd, err := clock.Ordinal(firstBucket)
	if err != nil {
		return windowPlan{}, err
	}
	lastBucket := latestClosedNow
	endOrd, err := clock.Ordinal(latestClosedNow)
	if err != nil {
		return windowPlan{}, err
	}
	endRef := newest
	if !req.EndTime.IsZero() && req.EndTime.Before(now) {
		lastBucket, err = clock.LatestClosed(req.EndTime)
		if err != nil {
			return windowPlan{}, err
		}
		endOrd, err = clock.Ordinal(lastBucket)
		if err != nil {
			return windowPlan{}, err
		}
		endRef = endOrd
	}
	if endOrd < startOrd {
		return windowPlan{}, fmt.Errorf("%w: [%s, %s) 内没有交易时段的 K 线", marketdata.ErrHistoryCoverage, req.StartTime.UTC().Format(time.RFC3339), formatEndTime(req.EndTime))
	}

	if frequency.Duration() == 24*time.Hour {
		return windowPlan{
			offset: 0, count: int(newest-startOrd) + 2,
			hasRange: true, firstWant: firstBucket.Key, lastWant: lastBucket.Key,
			startOrd: startOrd, endOrd: endOrd,
		}, nil
	}
	offset := max(newest-endRef-1, 0)
	return windowPlan{
		offset: int(offset), count: int(newest-offset-startOrd) + 1,
		intraday: true, hasRange: true, firstWant: firstBucket.Key, lastWant: lastBucket.Key,
		startOrd: startOrd, endOrd: endOrd,
	}, nil
}

// fetchRangeCounted 从偏移 offset 起往前取 count 根，超过单页上限时分页，按时间升序返回；
// 同时返回最旧一页是否已触达服务端最早可用历史边界（返回条数少于请求条数）。
func fetchRangeCounted(ctx context.Context, src Source, offset, count int, pageRequests *int) ([]tdxwire.Bar, bool, error) {
	if count <= 0 {
		return nil, false, fmt.Errorf("%w: tdx bar count must be positive", marketdata.ErrInvalidRequest)
	}
	if src.PageSize <= 0 {
		return nil, false, fmt.Errorf("%w: tdx page size must be positive", marketdata.ErrInvalidRequest)
	}
	pages := (count + src.PageSize - 1) / src.PageSize
	var out []tdxwire.Bar
	reachedOldest := false
	// 从最旧的一页取起，拼起来就是升序；页与页之间服务端若生成了新的一根，偏移会错开一根，按时间去重。
	for page := pages - 1; page >= 0; page-- {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		size := min(src.PageSize, count-page*src.PageSize)
		*pageRequests++
		bars, err := src.FetchPage(ctx, offset+page*src.PageSize, size)
		if err != nil {
			return nil, false, err
		}
		if page == pages-1 && len(bars) < size {
			reachedOldest = true
		}
		for _, bar := range bars {
			if len(out) == 0 || bar.Time.After(out[len(out)-1].Time) {
				out = append(out, bar)
			}
		}
	}
	return out, reachedOldest, nil
}

// IntradayBarStart 把通达信日内 K 线的时间标签（收盘时刻）换成开盘时刻；clock 是市场日历的真实时钟。
//
// 标签恰好是某个交易时段的开盘时刻时，它表示同一交易日里前一根，而不是落在休市里的桶：
// A 股午休期间上午最后一根被标成下午开盘的 13:00（2026-11-04 实测，其 OHLCV 与东方财富 11:30 那根一致）。
// 换不出交易桶的标签原样减一个周期返回，要不要丢掉由调用方自己定：港股 provider 丢掉这样的根（半日市下午的补根），
// A 股 provider 不丢。公共写入边界（marketfetch 的 KlinePipeline）只按请求区间裁剪，不认交易日历，
// 所以落在请求区间里的非交易桶会照常写成一行；上游极少返回这样的根。
func IntradayBarStart(clock barclock.Clock, location *time.Location, label time.Time) (time.Time, error) {
	start := label.Add(-clock.Period()).UTC()
	if bucket, ok, err := clock.BucketAt(start); err != nil {
		return time.Time{}, err
	} else if ok && bucket.Start.Equal(start) {
		return start, nil
	}
	bucket, ok, err := clock.BucketAt(label)
	if err != nil || !ok || !bucket.Start.Equal(label.UTC()) {
		// 不是交易桶：原样换算，要不要丢掉由调用方自己定（公共写入边界只按请求区间裁剪，不过滤非交易桶）。
		return start, err
	}
	previous, err := clock.Prev(bucket)
	if err != nil {
		return time.Time{}, err
	}
	if previous.Start.In(location).Format(time.DateOnly) != label.In(location).Format(time.DateOnly) {
		return start, nil
	}
	return previous.Start, nil
}
