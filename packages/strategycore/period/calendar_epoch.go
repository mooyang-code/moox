package period

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/barclock"
	frequencypkg "github.com/mooyang-code/moox/packages/frequency"
)

var epochClockCache sync.Map // map[string]epochPeriodClock

// epochPeriodClock 是 crypto 24x7 的定长周期（可选携带整分钟起点偏移，如 1h@15m）：
// 桶全部由 barclock 的 epoch_utc 时钟（NewEpochOffset）切分，这里不再自己算对齐与推进。
//
// BarIndex 仍按 bar_end 计（barclock 的交易序号加 1）：池状态的 last_bar_index、持仓的建仓序号、止损冷却都按这个
// 口径存过，换成交易序号每个序号都会差 1。加 1 只在 boundaries 一处，推进与回看都直接用交易序号。
type epochPeriodClock struct {
	clock  barclock.Clock
	period time.Duration
}

// epochClockFor 返回 crypto 某个周期（可选携带偏移）的时钟：写法无效或 barclock 不支持（如 30s、1w、1mo、
// 不整除一天、1d 带偏移等）时返回 ErrUnsupportedCalendar。
func epochClockFor(raw string) (periodClock, error) {
	if cached, ok := epochClockCache.Load(raw); ok {
		return cached.(epochPeriodClock), nil
	}
	bar, err := frequencypkg.ParseBar(raw)
	if err != nil {
		return nil, fmt.Errorf("%w：日历 %q 不支持频率 %q：%w", ErrUnsupportedCalendar, DefaultCalendar, strings.TrimSpace(raw), err)
	}
	duration := bar.Base.Duration()
	clock, err := barclock.NewEpochOffset(duration, bar.Offset)
	if err != nil {
		return nil, fmt.Errorf("%w：日历 %q 不支持频率 %q：%v", ErrUnsupportedCalendar, DefaultCalendar, bar.String(), err)
	}
	res := epochPeriodClock{clock: clock, period: duration}
	epochClockCache.Store(raw, res)
	return res, nil
}

// bucketAt 返回包含 t 的桶：定长周期任何时刻都落在一根之内，t 先规整到桶起点。
func (c epochPeriodClock) bucketAt(t time.Time) (barclock.Bucket, error) {
	bucket, ok, err := c.clock.BucketAt(t)
	if err != nil {
		return barclock.Bucket{}, err
	}
	if !ok {
		return barclock.Bucket{}, fmt.Errorf("%s 不在任何 %s bar 之内", t.UTC().Format(time.RFC3339), c.period)
	}
	return bucket, nil
}

// shift 把交易序号移动 n 根后取桶；n 根 bar 的总时长超出 time.Duration 可表示的范围时报错（例如回溯 20 万根日线），
// 而不是算出一个荒唐的时刻。abs < 0 是 n 为 math.MinInt 时取绝对值本身溢出（−MinInt 还是 MinInt），一样算超界。
func (c epochPeriodClock) shift(index int64, n int) (barclock.Bucket, error) {
	if abs := int64(absInt(n)); abs < 0 || abs > math.MaxInt64/int64(c.period) {
		return barclock.Bucket{}, fmt.Errorf("%d 根 %s 的 bar 超出可表示的时间范围", n, c.period)
	}
	return c.clock.BucketAtOrdinal(index + int64(n))
}

// boundaries 把桶换成周期边界：定长周期每一根都有上一根与下一根，不存在日历首尾。
func (c epochPeriodClock) boundaries(bucket barclock.Bucket) (PeriodBoundaries, error) {
	index, err := c.clock.Ordinal(bucket)
	if err != nil {
		return PeriodBoundaries{}, err
	}
	previous, err := c.shift(index, -1)
	if err != nil {
		return PeriodBoundaries{}, err
	}
	next, err := c.shift(index, 1)
	if err != nil {
		return PeriodBoundaries{}, err
	}
	return PeriodBoundaries{
		StorageStart:  bucket.Key.UTC(),
		PreviousStart: previous.Key.UTC(),
		BarEnd:        bucket.End.UTC(),
		NextEnd:       next.End.UTC(),
		BarIndex:      index + 1,
	}, nil
}

func (c epochPeriodClock) closed(trigger time.Time) (PeriodBoundaries, error) {
	bucket, err := c.clock.LatestClosed(trigger)
	if err != nil {
		return PeriodBoundaries{}, err
	}
	return c.boundaries(bucket)
}

func (c epochPeriodClock) fromStorageStart(start time.Time) (PeriodBoundaries, error) {
	bucket, err := c.bucketAt(start)
	if err != nil {
		return PeriodBoundaries{}, err
	}
	return c.boundaries(bucket)
}

// fromBarEnd 按 bar_end 定位：bar_end 是排他终点，它本身属于下一根，往前挪一个周期再找桶。
func (c epochPeriodClock) fromBarEnd(end time.Time) (PeriodBoundaries, error) {
	bucket, err := c.bucketAt(end.Add(-c.period))
	if err != nil {
		return PeriodBoundaries{}, err
	}
	return c.boundaries(bucket)
}

func (c epochPeriodClock) advance(end time.Time, n int) (time.Time, error) {
	bucket, err := c.bucketAt(end.Add(-c.period))
	if err != nil {
		return time.Time{}, err
	}
	index, err := c.clock.Ordinal(bucket)
	if err != nil {
		return time.Time{}, err
	}
	moved, err := c.shift(index, n)
	if err != nil {
		return time.Time{}, err
	}
	return moved.End.UTC(), nil
}

func (c epochPeriodClock) historyStart(last PeriodBoundaries, count int) (time.Time, error) {
	bucket, err := c.bucketAt(last.StorageStart)
	if err != nil {
		return time.Time{}, err
	}
	index, err := c.clock.Ordinal(bucket)
	if err != nil {
		return time.Time{}, err
	}
	first, err := c.shift(index, -(count - 1))
	if err != nil {
		return time.Time{}, err
	}
	return first.Key.UTC(), nil
}

// floor 取不晚于 at 的周期起点：定长周期任何时刻都落在一根之内，取那一根的起点。
func (c epochPeriodClock) floor(at time.Time) (time.Time, error) {
	bucket, err := c.bucketAt(at)
	if err != nil {
		return time.Time{}, err
	}
	return bucket.Key.UTC(), nil
}

// ceil 取不早于 at 的周期起点：at 正好是某根的起点时就是它，否则取下一根。
func (c epochPeriodClock) ceil(at time.Time) (time.Time, error) {
	bucket, err := c.bucketAt(at)
	if err != nil {
		return time.Time{}, err
	}
	if bucket.Key.Equal(at) {
		return bucket.Key.UTC(), nil
	}
	index, err := c.clock.Ordinal(bucket)
	if err != nil {
		return time.Time{}, err
	}
	next, err := c.shift(index, 1)
	if err != nil {
		return time.Time{}, err
	}
	return next.Key.UTC(), nil
}

func (c epochPeriodClock) tradingDayBars() int { return 0 }
