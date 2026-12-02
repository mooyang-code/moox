package klinecheck

import (
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
)

// alignUp 返回不早于 t 的第一个 K 线开始时间；交易时段市场的日内频率按交易时钟对齐，日线及以上与连续交易市场保持 UTC 对齐。
func alignUp(spaceID string, frequency marketdata.Frequency, t time.Time) time.Time {
	return markets.AlignUp(spaceID, frequency, t)
}

// alignDown 返回不晚于 t 的最近一个 K 线边界；交易时段市场的日内频率按交易时钟对齐，日线及以上与连续交易市场保持 UTC 对齐。
func alignDown(spaceID string, frequency marketdata.Frequency, t time.Time) time.Time {
	return markets.AlignDown(spaceID, frequency, t)
}

// barCount 返回 [from, to) 内的 K 线根数；月线按日历逐月计数。
func barCount(frequency marketdata.Frequency, from, to time.Time) int {
	if !from.Before(to) {
		return 0
	}
	if frequency.Duration() > 0 {
		return int(to.Sub(from) / frequency.Duration())
	}
	count := 0
	for t := from; t.Before(to); t = frequency.BarEnd(t) {
		count++
	}
	return count
}

// advanceBars 从 from 起前进 count 根 K 线后的时间。
func advanceBars(frequency marketdata.Frequency, from time.Time, count int) time.Time {
	t := from
	for i := 0; i < count; i++ {
		t = frequency.BarEnd(t)
	}
	return t
}
