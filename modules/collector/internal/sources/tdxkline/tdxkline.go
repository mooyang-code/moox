// Package tdxkline 是通达信 K 线按偏移取数的公共部分（A 股、港股共用）。
//
// 通达信只能按“从服务端最新一根往前数的偏移 + 根数”取 K 线。这里按交易序号把请求区间换成取数窗口，分页取回，
// 窗口偏旧时修正重取，取回为空时改为从最新一根取起。市场相关的部分由调用方在 Source 里给出：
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
	// Ordinals 是这个频率算偏移用的时钟，barWindow、windowShift 只用它：交易序号要与服务端的根数一致。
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

// maxWindowShiftRetries 是日内窗口偏旧时修正重取的次数上限：一次修正通常就够，区间之后停牌分散在多处时可能要多一两次。
const maxWindowShiftRetries = 3

// Fetch 按请求取 K 线：算出取数窗口，分页取回、归一化；日内窗口偏旧时修正重取。
// 取数出错包成 ErrProtocol（上下文结束时原样返回上下文的错误）；修正次数用完仍偏旧时报 ErrHistoryCoverage；
// 行情源确实没有区间内的 K 线时报 ErrNoClosedBar。
func Fetch(ctx context.Context, req marketdata.KlineRequest, now time.Time, src Source) ([]marketdata.NormalizedKline, error) {
	offset, count, err := barWindow(req, now, src.Ordinals)
	if err != nil {
		return nil, err
	}
	var rows []marketdata.NormalizedKline
	// fromNewest 表示第一次窗口取回为空、已改为从最新一根取起（见 windowShift）。
	fromNewest := false
	for attempt := 0; ; attempt++ {
		bars, err := fetchRange(ctx, src, offset, count)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: fetch %s: %v", marketdata.ErrProtocol, src.Symbol, err)
		}
		if rows, err = src.Normalize(bars); err != nil {
			return nil, err
		}
		shift, err := windowShift(req, offset, rows, src.Ordinals)
		if err != nil {
			return nil, err
		}
		if shift == 0 {
			break
		}
		if attempt == maxWindowShiftRetries {
			// 报覆盖错误让这一块失败（管线会换备源），不能当成成功写入半段、再被补采记成“行情源没有”。
			return nil, fmt.Errorf("%w: %s 的取数窗口修正 %d 次后仍早于区间终点 %s", marketdata.ErrHistoryCoverage, src.Symbol, attempt, req.EndTime.UTC().Format(time.RFC3339))
		}
		// 区间之后停过牌：标的自己的根数比市场少，窗口整体偏旧 shift 根。往新的方向挪 shift 根，最旧一端不动。
		fromNewest = fromNewest || len(rows) == 0
		next := max(offset-shift, 0)
		offset, count = next, count+(offset-next)
	}
	// 从最新一根取起拿到的是这个标的的全部历史；其中没有一根落在区间内（区间整段在上市之前、或整段在停牌里），行情源确实没有。
	inRange := func(row marketdata.NormalizedKline) bool {
		return !row.BarStart.Before(req.StartTime) && row.BarStart.Before(req.EndTime)
	}
	if len(rows) == 0 || (fromNewest && !slices.ContainsFunc(rows, inRange)) {
		return nil, marketdata.ErrNoClosedBar
	}
	return rows, nil
}

// barWindow 把请求换成通达信的取数窗口：offset 是从服务端最新一根往前数的偏移，count 是根数。
//
// 服务端最新一根：交易时段内是正在形成的那根，休市时是最近收盘的那根（午休时即上午最后一根）。
// 有起始时间时按交易序号算出目标区间离最新一根有多远，多取一根较新的，以容忍服务端还没生成新一根；
// 没有起始时间时取最新 Limit 根，也多取一根（可能是未收盘那根）。
// 日线不按区间终点算偏移：固定从最新一根取起，一直取到区间起点，多出来的较新部分由管线按 [start, end) 截掉。
// 停牌的标的缺少中间的 K 线，市场的交易日数不少于标的自身的根数，这样取的窗口一定覆盖到起点；
// 若按终点算偏移，区间之后停过牌时窗口会整体偏旧、缺末尾几根且不报错。周线、月线只取最新 Limit 根。
// 日内仍按交易序号算偏移（一年的 5m 有一万多根，不能每次都从最新取起）；区间之后停过牌造成的偏旧由 windowShift 发现、修正后重取。
func barWindow(req marketdata.KlineRequest, now time.Time, clock barclock.Clock) (int, int, error) {
	frequency, _ := req.FrequencyValue()
	if req.StartTime.IsZero() || frequency.Duration() <= 0 || frequency.Duration() > 24*time.Hour {
		return 0, req.Limit + 1, nil
	}
	if clock == nil {
		return 0, 0, fmt.Errorf("%w: %s 没有算取数偏移的时钟", marketdata.ErrUnsupportedFrequency, req.Frequency)
	}
	ordinalAt := func(b barclock.Bucket, err error) (int64, error) {
		if err != nil {
			return 0, err
		}
		return clock.Ordinal(b)
	}
	newest, err := ordinalAt(clock.LatestClosed(now))
	if err != nil {
		return 0, 0, err
	}
	if _, forming, err := clock.BucketAt(now); err != nil {
		return 0, 0, err
	} else if forming {
		newest++
	}
	end := newest
	if !req.EndTime.IsZero() && req.EndTime.Before(now) {
		if end, err = ordinalAt(clock.LatestClosed(req.EndTime)); err != nil {
			return 0, 0, err
		}
	}
	before, err := clock.LatestClosed(req.StartTime)
	if err != nil {
		return 0, 0, err
	}
	start, err := ordinalAt(clock.Next(before))
	if err != nil {
		return 0, 0, err
	}
	if end < start {
		return 0, 0, fmt.Errorf("%w: [%s, %s) 内没有交易时段的 K 线", marketdata.ErrHistoryCoverage, req.StartTime.UTC().Format(time.RFC3339), req.EndTime.UTC().Format(time.RFC3339))
	}
	if frequency.Duration() == 24*time.Hour {
		return 0, int(newest-start) + 2, nil
	}
	offset := max(newest-end-1, 0)
	return int(offset), int(newest-offset-start) + 1, nil
}

// windowShift 返回日内取数窗口比应有位置偏旧了几根（按 clock 的交易序号），0 表示区间末尾已取到。
//
// barWindow 按交易序号算偏移：offset > 0 时，窗口最新一根应当是区间之后的第一根（多取的那一根）。
// 标的在区间之后停过牌时，它自己的根数比市场少，同样的偏移落到更旧的位置：窗口最新一根落在区间内，区间末尾缺根，
// 而覆盖校验只看最旧一根，照样通过。只要窗口最新一根不早于区间内最后一根，区间就取全了（服务端恰好还没生成
// 正在形成的那根时就是这样，不必重取）；更旧时偏旧的根数 = 区间内最后一根的序号 − 实际最新一根的序号。
// offset 为 0（已经从最新取起）时不判断：标的从区间末尾一直停牌到现在，区间之后本来就没有 K 线。
// 最新一根不在交易桶上（换算不出序号）时也不判断：只影响这一次要不要再往新取，不影响写出去的根。
//
// 取回为空时返回 offset（改为从最新一根取起）：偏移超过了标的自己的总根数（例如新股上市不久就长期停牌，停牌的根数多于
// 区间终点前它已有的根数），窗口整体落在它的历史之前。不能直接报“没有已收盘的 K 线”，补采会把它当成行情源确认没有、
// 记成永久缺失。真没有数据的标的（已退市等）多取的页数有限。
func windowShift(req marketdata.KlineRequest, offset int, rows []marketdata.NormalizedKline, clock barclock.Clock) (int, error) {
	if offset == 0 || req.EndTime.IsZero() {
		return 0, nil
	}
	if len(rows) == 0 {
		return offset, nil
	}
	newest := rows[len(rows)-1].BarStart
	if !newest.Before(req.EndTime) {
		return 0, nil
	}
	if clock == nil {
		return 0, fmt.Errorf("%w: %s 没有算取数偏移的时钟", marketdata.ErrUnsupportedFrequency, req.Frequency)
	}
	last, err := clock.LatestClosed(req.EndTime)
	if err != nil {
		return 0, err
	}
	want, err := clock.Ordinal(last)
	if err != nil {
		return 0, err
	}
	got, err := clock.Ordinal(barclock.Bucket{Key: newest})
	if err != nil {
		return 0, nil
	}
	if shift := want - got; shift > 0 {
		return int(shift), nil
	}
	return 0, nil
}

// fetchRange 从偏移 offset 起往前取 count 根，超过单页上限时分页，按时间升序返回。
func fetchRange(ctx context.Context, src Source, offset, count int) ([]tdxwire.Bar, error) {
	if count <= 0 {
		return nil, fmt.Errorf("%w: tdx bar count must be positive", marketdata.ErrInvalidRequest)
	}
	if src.PageSize <= 0 {
		return nil, fmt.Errorf("%w: tdx page size must be positive", marketdata.ErrInvalidRequest)
	}
	pages := (count + src.PageSize - 1) / src.PageSize
	var out []tdxwire.Bar
	// 从最旧的一页取起，拼起来就是升序；页与页之间服务端若生成了新的一根，偏移会错开一根，按时间去重。
	for page := pages - 1; page >= 0; page-- {
		size := min(src.PageSize, count-page*src.PageSize)
		bars, err := src.FetchPage(ctx, offset+page*src.PageSize, size)
		if err != nil {
			return nil, err
		}
		for _, bar := range bars {
			if len(out) == 0 || bar.Time.After(out[len(out)-1].Time) {
				out = append(out, bar)
			}
		}
	}
	return out, nil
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
