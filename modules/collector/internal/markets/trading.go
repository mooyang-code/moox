// Package markets 按市场回答“某根 K 线是不是交易时段内的桶”：分桶统一取 packages/barclock，
// 交易日历统一取 packages/marketcalendar 的内嵌日历。连续交易的市场（加密货币）每根都是交易桶，
// 交易时段市场（A 股）只有交易日的交易时段内才有桶。调用方不区分市场，只调用这里。
package markets

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/marketcalendar"
)

var (
	// ErrCalendarExpiringSoon 表示交易日历的覆盖期即将用完。
	ErrCalendarExpiringSoon = errors.New("交易日历覆盖期即将用完")
	// ErrCalendarExpired 表示交易日历的覆盖期已经用完。
	ErrCalendarExpired = errors.New("交易日历覆盖期已用完")
)

// clocks 缓存（市场，频率）的时钟：构造时要加载时区、解析交易时段，完整性检查会逐根调用。
var clocks sync.Map

// Clock 返回市场某个频率的分桶时钟；未登记的市场报错。
func Clock(marketID, frequency string) (barclock.Clock, error) {
	parsed, err := marketdata.ParseFrequency(frequency)
	if err != nil {
		return nil, err
	}
	key := strings.ToLower(strings.TrimSpace(marketID)) + "\x00" + string(parsed)
	if cached, ok := clocks.Load(key); ok {
		return cached.(barclock.Clock), nil
	}
	clock, err := newClock(marketID, parsed)
	if err != nil {
		return nil, err
	}
	clocks.Store(key, clock)
	return clock, nil
}

func newClock(marketID string, parsed marketdata.Frequency) (barclock.Clock, error) {
	market, err := barclock.MarketFor(marketID)
	if err != nil {
		return nil, err
	}
	return market.Clock(parsed.Duration())
}

// Location 返回市场的时区；连续交易的市场是 UTC，未登记的市场报错。
func Location(marketID string) (*time.Location, error) {
	market, err := barclock.MarketFor(marketID)
	if err != nil {
		return nil, err
	}
	if market.Timezone == "" {
		return time.UTC, nil
	}
	if cached, ok := locations.Load(market.Timezone); ok {
		return cached.(*time.Location), nil
	}
	location, err := time.LoadLocation(market.Timezone)
	if err != nil {
		return nil, fmt.Errorf("市场 %s 的时区 %q 无效：%w", marketID, market.Timezone, err)
	}
	locations.Store(market.Timezone, location)
	return location, nil
}

var locations sync.Map

// TradingBar 判断 barStart 是否是该市场 frequency 周期某个交易桶的键（日内是开盘时刻）。
// 连续交易的市场总是返回真；未登记的市场、超出交易日历覆盖期返回错误，不能当作非交易时间。
func TradingBar(marketID, frequency string, barStart time.Time) (bool, error) {
	market, err := barclock.MarketFor(marketID)
	if err != nil {
		return false, err
	}
	if market.Alignment == barclock.AlignmentEpochUTC {
		return true, nil
	}
	clock, err := Clock(marketID, frequency)
	if err != nil {
		return false, err
	}
	buckets, err := clock.Between(barStart, barStart.Add(clock.Period()), 1)
	if err != nil {
		return false, err
	}
	return len(buckets) == 1 && buckets[0].Key.Equal(barStart.UTC()), nil
}

// IsSessionMarket 判断 marketID 是否是已登记的交易时段市场（如 stockcn、stockhk、stockus）。
func IsSessionMarket(marketID string) bool {
	market, err := barclock.MarketFor(marketID)
	return err == nil && market.Alignment == barclock.AlignmentSession
}

// SessionIntradayClock 返回交易时段市场在日内频率（< 24h）下的分桶时钟。
// 连续交易市场（crypto）、日线及以上周期（>= 24h，含月线）或未登记市场返回 (nil, false, nil)。
// 已登记的交易时段市场若该日内周期无法构成有效时钟（如不能整除交易时段）返回错误。
func SessionIntradayClock(marketID string, frequency marketdata.Frequency) (barclock.Clock, bool, error) {
	step := frequency.Duration()
	if step <= 0 || step >= 24*time.Hour {
		return nil, false, nil
	}
	market, err := barclock.MarketFor(marketID)
	if err != nil || market.Alignment != barclock.AlignmentSession {
		return nil, false, nil
	}
	clock, err := Clock(marketID, string(frequency))
	if err != nil {
		return nil, false, err
	}
	return clock, true, nil
}

// AlignUp 返回不早于 t 的第一个 K 线开始时间。
// 交易时段市场的日内频率按交易时钟取首个 Start >= t 的交易桶起点（超出日历覆盖期时退回 UTC 向上对齐）；
// 日线及以上周期与连续交易市场保持 UTC 对齐不变。
func AlignUp(marketID string, frequency marketdata.Frequency, t time.Time) time.Time {
	t = t.UTC()
	if clock, ok, err := SessionIntradayClock(marketID, frequency); err == nil && ok {
		if b, in, err := clock.BucketAt(t); err == nil && in {
			if !b.Start.Before(t) {
				return b.Start.UTC()
			}
			if next, err := clock.Next(b); err == nil {
				return next.Start.UTC()
			}
		} else if err == nil {
			// 正向查首个不早于 t 的交易桶：避免在日历 valid_from 首日开盘前回溯触发 ErrOutOfCoverage。
			if buckets, err := clock.Between(t, t.Add(40*24*time.Hour), 1); err == nil && len(buckets) > 0 {
				return buckets[0].Start.UTC()
			}
		}
	}
	return utcAlignUp(frequency, t)
}

// AlignDown 返回不晚于 t 的最近一个 K 线边界。
// 交易时段市场的日内频率：t 落在交易桶内时返回该桶开盘时刻；落在休市/午休区间时返回 max(最近已收盘桶收盘时刻, UTC 向下截断)，
// 既保证刚收盘的一根立即进入扫描窗口，又让水位在休市与长假期间平滑推进。日线及以上与连续交易市场保持 UTC 对齐不变。
func AlignDown(marketID string, frequency marketdata.Frequency, t time.Time) time.Time {
	t = t.UTC()
	utcDown := utcAlignDown(frequency, t)
	if clock, ok, err := SessionIntradayClock(marketID, frequency); err == nil && ok {
		if b, in, err := clock.BucketAt(t); err == nil && in {
			return b.Start.UTC()
		} else if err == nil {
			if latest, err := clock.LatestClosed(t); err == nil {
				end := latest.End.UTC()
				if end.After(utcDown) {
					return end
				}
				return utcDown
			}
		}
	}
	return utcDown
}

// LastBarCloseBefore 返回严格早于 boundary 开始（即 Start < boundary）的最后一根交易桶的收盘时刻；
// 仅用于交易时段市场的日内频率，超出日历覆盖期或非交易时段日内频率时 ok 为假。
func LastBarCloseBefore(marketID string, frequency marketdata.Frequency, boundary time.Time) (time.Time, bool) {
	boundary = boundary.UTC()
	clock, ok, err := SessionIntradayClock(marketID, frequency)
	if err != nil || !ok {
		return time.Time{}, false
	}
	if b, in, err := clock.BucketAt(boundary); err == nil && in && b.Start.Before(boundary) {
		return b.End.UTC(), true
	} else if err != nil {
		return time.Time{}, false
	}
	latest, err := clock.LatestClosed(boundary)
	if err != nil {
		return time.Time{}, false
	}
	return latest.End.UTC(), true
}

// SessionIntradayBars 枚举 [from, to) 内（按桶开盘时刻 Start 判定：from <= Start < to）该交易时段时钟的全部交易桶起点。
func SessionIntradayBars(clock barclock.Clock, from, to time.Time) ([]time.Time, error) {
	from, to = from.UTC(), to.UTC()
	if !from.Before(to) {
		return nil, nil
	}
	const windowSpan = 365 * 24 * time.Hour
	const batchLimit = 200_000
	var out []time.Time
	for cursor := from; cursor.Before(to); {
		end := cursor.Add(windowSpan)
		if end.After(to) {
			end = to
		}
		buckets, err := clock.Between(cursor, end, batchLimit)
		if err != nil {
			return nil, err
		}
		for _, b := range buckets {
			if !b.Start.Before(from) && b.Start.Before(to) {
				if len(out) == 0 || b.Start.After(out[len(out)-1]) {
					out = append(out, b.Start.UTC())
				}
			}
		}
		if len(buckets) == batchLimit {
			next := buckets[len(buckets)-1].End
			if !next.After(cursor) {
				break
			}
			cursor = next
			continue
		}
		cursor = end
	}
	return out, nil
}

func utcAlignUp(frequency marketdata.Frequency, t time.Time) time.Time {
	t = t.UTC()
	if step := frequency.Duration(); step > 0 {
		// 与 frequencyDue、klinecheck.alignUp 一致用 Truncate（以零时刻为基准）对齐，周线落在周一。
		start := t.Truncate(step)
		if start.Before(t) {
			start = start.Add(step)
		}
		return start
	}
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	if first.Before(t) {
		first = first.AddDate(0, 1, 0)
	}
	return first
}

func utcAlignDown(frequency marketdata.Frequency, t time.Time) time.Time {
	t = t.UTC()
	if step := frequency.Duration(); step > 0 {
		return t.Truncate(step)
	}
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// CheckCalendarHorizon 检查市场交易日历的覆盖期：已用完返回 ErrCalendarExpired，剩余不足 minDays 天返回
// ErrCalendarExpiringSoon；没有交易日历的市场（连续交易）总是通过，未登记的市场报错。
func CheckCalendarHorizon(marketID string, now time.Time, minDays int) error {
	market, err := barclock.MarketFor(marketID)
	if err != nil {
		return err
	}
	if market.Alignment != barclock.AlignmentSession {
		return nil
	}
	calendar, err := marketcalendar.Load(market.CalendarID)
	if err != nil {
		return fmt.Errorf("加载交易日历 %s：%w", market.CalendarID, err)
	}
	location, err := Location(marketID)
	if err != nil {
		return err
	}
	local := now.In(location)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	last := calendar.LastDate()
	end := time.Date(last.Year(), last.Month(), last.Day(), 0, 0, 0, 0, time.UTC)
	if today.After(end) {
		return fmt.Errorf("%w：%s 日历覆盖到 %s", ErrCalendarExpired, market.CalendarID, last)
	}
	if end.Before(today.AddDate(0, 0, minDays)) {
		return fmt.Errorf("%w：%s 日历覆盖到 %s", ErrCalendarExpiringSoon, market.CalendarID, last)
	}
	return nil
}
