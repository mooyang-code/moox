// Package barclock 把「K 线桶」的切分方式集中在一处：合成按它分桶，Monitor 按它判断应收的 K 线。
//
// 两种分桶方式：
//   - epoch_utc：24 小时连续市场（加密货币），从 Unix 零点起按周期切分，1d 为 UTC 自然日；
//   - session：交易时段市场（A 股、港股、美股），每个交易日的每个交易时段从开盘起按周期切分，不跨午休，不截短，
//     休市日没有桶，提前收市日（半日市）收市之后没有桶；1d 为交易日，一天一根（桶的键是交易日期的 UTC 零点，区间是首个时段开盘到当天收市）。
//
// session 的日内周期必须整除每个交易时段的长度，除不尽的周期在构造时直接拒绝。
package barclock

import (
	"errors"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
)

const (
	// AlignmentEpochUTC 是 24 小时连续市场的分桶方式。
	AlignmentEpochUTC = "epoch_utc"
	// AlignmentSession 是交易时段市场的分桶方式。
	AlignmentSession = "session"
)

var (
	// ErrNoCalendar 表示市场没有可用的交易日历，无法按交易时段分桶。
	ErrNoCalendar = errors.New("市场没有交易日历")
	// ErrUnknownMarket 表示市场未登记分桶方式。
	ErrUnknownMarket = errors.New("未知的市场")
	// ErrOutOfCoverage 表示用到的日期超出了交易日历的覆盖范围：不推测是否交易日。
	ErrOutOfCoverage = errors.New("日期超出交易日历的覆盖范围")
	// ErrNoBucket 表示在查找范围内没有符合条件的桶。
	ErrNoBucket = errors.New("没有符合条件的桶")
	// ErrPeriodNotDivisible 表示周期不能整除交易时段（或源周期不能整除目标周期）。
	ErrPeriodNotDivisible = errors.New("周期不能整除")
	// ErrOffsetNotSupported 表示交易时段市场不支持 K 线偏移。
	ErrOffsetNotSupported = errors.New("交易时段市场不支持 K 线偏移")
)

// Bucket 是一个目标 K 线桶。
type Bucket struct {
	// Key 是桶在存储里的 data_time：日内桶是开盘时刻；session 的 1d 桶是交易日期的 UTC 零点。
	Key time.Time
	// Start、End 是桶覆盖的时间区间 [Start, End)，源 K 线按它选取。
	Start, End time.Time
}

// Clock 切分 K 线桶。所有时间都是 UTC 时刻，实现内部按市场时区换算。
type Clock interface {
	Alignment() string
	Period() time.Duration
	// BucketAt 返回包含 t 的桶；t 不在任何桶内（休市、午休、非交易日）时 ok 为假。
	BucketAt(t time.Time) (b Bucket, ok bool, err error)
	// LatestClosed 返回收盘时刻不晚于 now 的最新一个桶。
	LatestClosed(now time.Time) (Bucket, error)
	// ClosedBefore 返回收盘时刻不晚于 now 的最近 n 个桶，按时间升序。
	ClosedBefore(now time.Time, n int) ([]Bucket, error)
	// Next、Prev 返回紧随、紧邻其前的桶。
	Next(b Bucket) (Bucket, error)
	Prev(b Bucket) (Bucket, error)
	// Between 返回与 [start, end) 有交集的桶，按时间升序，最多 limit 个。
	Between(start, end time.Time, limit int) ([]Bucket, error)
	// ValidateSource 检查 source 能否整除桶的构成（目标周期与每个交易时段）。
	ValidateSource(source time.Duration) error
	// SourceTimes 返回桶内应有的源 K 线开盘时刻（升序），不含午休与休市。
	SourceTimes(b Bucket, source time.Duration) ([]time.Time, error)
	// Ordinal 返回桶的交易序号：相邻两个桶的序号相差 1，休市不占序号。按桶的 Key（data_time）定位，只需要 Key。
	// epoch_utc 是自 Unix 零点起的周期数；session 是“交易日序号 × 每日根数 + 日内序号”，再减去此前各提前收市日少掉的根数。
	Ordinal(b Bucket) (int64, error)
	// BucketAtOrdinal 是 Ordinal 的反向。超出交易日历覆盖范围时返回 ErrOutOfCoverage。
	BucketAtOrdinal(n int64) (Bucket, error)
}

func closedBefore(c Clock, now time.Time, n int) ([]Bucket, error) {
	if n <= 0 {
		return nil, nil
	}
	latest, err := c.LatestClosed(now)
	if err != nil {
		return nil, err
	}
	out := make([]Bucket, n)
	out[n-1] = latest
	for i := n - 2; i >= 0; i-- {
		prev, err := c.Prev(out[i+1])
		if err != nil {
			return out[i+1:], nil
		}
		out[i] = prev
	}
	return out, nil
}

// epochClock 从 Unix 零点加可选偏移起按固定周期切分。
type epochClock struct {
	period time.Duration
	offset time.Duration
}

// NewEpoch 返回按 epoch UTC 切分的时钟（无偏移）。
func NewEpoch(period time.Duration) (Clock, error) {
	return NewEpochOffset(period, 0)
}

// NewEpochOffset 返回按 epoch UTC 加固定偏移切分的时钟：
//   - period 必须在 1m～1d 且整除一天；
//   - offset 为 0 时与 NewEpoch 完全一致（含 1d）；
//   - offset 非 0 时仅支持日内周期（不含 1d），且须为整分钟并满足 0 < offset < period。
func NewEpochOffset(period, offset time.Duration) (Clock, error) {
	if period < time.Minute || period > 24*time.Hour || (24*time.Hour)%period != 0 {
		return nil, errors.New("epoch_utc 的周期必须在 1m～1d 且整除一天")
	}
	if offset != 0 {
		if period >= 24*time.Hour {
			return nil, errors.New("K 线偏移仅支持日内周期，不支持 1d")
		}
		if offset < 0 || offset >= period {
			return nil, fmt.Errorf("偏移 %s 必须大于 0 且小于周期 %s", offset, period)
		}
		if offset%time.Minute != 0 {
			return nil, fmt.Errorf("偏移 %s 必须是整分钟", offset)
		}
	}
	return epochClock{period: period, offset: offset}, nil
}

func (c epochClock) Alignment() string     { return AlignmentEpochUTC }
func (c epochClock) Period() time.Duration { return c.period }

func (c epochClock) label() string {
	if c.offset == 0 {
		return c.period.String()
	}
	minutes := int(c.offset / time.Minute)
	if minutes%60 == 0 {
		return fmt.Sprintf("%s@%dh", c.period, minutes/60)
	}
	return fmt.Sprintf("%s@%dm", c.period, minutes)
}

func (c epochClock) bucket(start time.Time) Bucket {
	start = start.UTC()
	return Bucket{Key: start, Start: start, End: start.Add(c.period)}
}

func (c epochClock) floor(t time.Time) time.Time {
	return frequency.FloorEpoch(t, c.period, c.offset)
}

func (c epochClock) BucketAt(t time.Time) (Bucket, bool, error) {
	return c.bucket(c.floor(t)), true, nil
}

func (c epochClock) LatestClosed(now time.Time) (Bucket, error) {
	return c.bucket(c.floor(now).Add(-c.period)), nil
}

func (c epochClock) ClosedBefore(now time.Time, n int) ([]Bucket, error) {
	return closedBefore(c, now, n)
}

func (c epochClock) Next(b Bucket) (Bucket, error) { return c.bucket(b.Start.Add(c.period)), nil }
func (c epochClock) Prev(b Bucket) (Bucket, error) { return c.bucket(b.Start.Add(-c.period)), nil }

func (c epochClock) Between(start, end time.Time, limit int) ([]Bucket, error) {
	if !start.Before(end) || limit <= 0 {
		return nil, nil
	}
	var out []Bucket
	for cursor := c.floor(start); cursor.Before(end) && len(out) < limit; cursor = cursor.Add(c.period) {
		out = append(out, c.bucket(cursor))
	}
	return out, nil
}

func (c epochClock) Ordinal(b Bucket) (int64, error) {
	step := int64(c.period / time.Second)
	offSec := int64(c.offset / time.Second)
	shifted := b.Key.UTC().Unix() - offSec
	if b.Key.Nanosecond() != 0 || shifted%step != 0 {
		return 0, fmt.Errorf("%w：%s 不是 %s 的桶起点", ErrNoBucket, b.Key.UTC().Format(time.RFC3339), c.label())
	}
	return shifted / step, nil
}

func (c epochClock) BucketAtOrdinal(n int64) (Bucket, error) {
	step := int64(c.period / time.Second)
	offSec := int64(c.offset / time.Second)
	return c.bucket(time.Unix(n*step+offSec, 0)), nil
}

func (c epochClock) ValidateSource(source time.Duration) error {
	if source <= 0 || source > c.period || c.period%source != 0 {
		return ErrPeriodNotDivisible
	}
	return nil
}

func (c epochClock) SourceTimes(b Bucket, source time.Duration) ([]time.Time, error) {
	if err := c.ValidateSource(source); err != nil {
		return nil, err
	}
	count := int(b.End.Sub(b.Start) / source)
	if count <= 0 {
		return nil, nil
	}
	out := make([]time.Time, count)
	for i := range out {
		out[i] = b.Start.Add(time.Duration(i) * source)
	}
	return out, nil
}

func validateResampleBar(bar frequency.Bar, role string) (time.Duration, error) {
	period := bar.Base.Duration()
	if period < time.Minute || period > 24*time.Hour || (24*time.Hour)%period != 0 {
		return 0, fmt.Errorf("%s周期 %q 无效（必须在 1m～1d 且整除一天）", role, bar.Base)
	}
	if bar.Offset != 0 {
		if period >= 24*time.Hour {
			return 0, fmt.Errorf("%s周期 %s 不支持 K 线偏移", role, bar.Base)
		}
		if bar.Offset < 0 || bar.Offset >= period {
			return 0, fmt.Errorf("%s偏移 %s 必须大于 0 且小于周期 %s", role, bar.Offset, bar.Base)
		}
		if bar.Offset%time.Minute != 0 {
			return 0, fmt.Errorf("%s偏移 %s 必须是整分钟", role, bar.Offset)
		}
	}
	return period, nil
}

// ValidateBarSource 检查源周期能否合成为目标周期：
//   - 目标基础周期必须严格大于源基础周期，且是源基础周期的整数倍；
//   - 目标的每个桶边界都必须是源的桶边界，即 (target.Offset - source.Offset) % source.Base == 0。
func ValidateBarSource(source, target frequency.Bar) error {
	sourcePeriod, err := validateResampleBar(source, "源")
	if err != nil {
		return err
	}
	targetPeriod, err := validateResampleBar(target, "目标")
	if err != nil {
		return err
	}
	if targetPeriod <= sourcePeriod {
		return fmt.Errorf("目标周期 %s 必须大于源周期 %s", target.Base, source.Base)
	}
	if targetPeriod%sourcePeriod != 0 {
		return fmt.Errorf("%w：目标周期 %s 不是源周期 %s 的整数倍", ErrPeriodNotDivisible, target.Base, source.Base)
	}
	if (target.Offset-source.Offset)%sourcePeriod != 0 {
		if source.Offset == 0 {
			return fmt.Errorf("%w：偏移 %d 分不是源周期 %s 的整数倍", ErrPeriodNotDivisible, int(target.Offset/time.Minute), source.Base)
		}
		return fmt.Errorf("%w：目标偏移 %d 分与源偏移 %d 分之差不是源周期 %s 的整数倍", ErrPeriodNotDivisible, int(target.Offset/time.Minute), int(source.Offset/time.Minute), source.Base)
	}
	return nil
}
