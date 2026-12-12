package frequency

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// mondayOffset 是周线对齐到 UTC 周一零点相对 Unix 零点（1970-01-01 周四）的偏移。
const mondayOffset = 4 * 24 * time.Hour

// Bar 表示一个规范的 K 线周期，可选携带整分钟起点偏移（例如 1h@15m、4h@2h）。
// Offset 为 0 表示普通无偏移频率；允许携带非零偏移的仅限整除一天的日内整分钟周期，
// 且满足 0 < Offset < Base.Duration()。
type Bar struct {
	Base   Frequency
	Offset time.Duration
}

// String 返回 Bar 的唯一规范写法：无偏移输出基础周期（如 "1h"、"1d"）；
// 有偏移输出 "<周期>@<偏移>"，整小时用 h（如 "4h@2h"），否则用 m（如 "1h@15m"、"4h@90m"）。
func (b Bar) String() string {
	if b.Offset == 0 {
		return string(b.Base)
	}
	if b.Offset > 0 && b.Offset%time.Minute == 0 {
		return string(b.Base) + "@" + formatOffsetMinutes(int(b.Offset/time.Minute))
	}
	return string(b.Base) + "@" + b.Offset.String()
}

func formatOffsetMinutes(minutes int) string {
	if minutes%60 == 0 {
		return strconv.Itoa(minutes/60) + "h"
	}
	return strconv.Itoa(minutes) + "m"
}

// ParseBar 解析普通频率或带分钟偏移的频率（"<周期>@<偏移>"），按规范归一并校验：
//   - 无 "@" 时接受全部合法普通频率（含 30s、1d、1w、1mo）及别名，返回 Offset=0；
//   - 带 "@" 时仅允许日内整分钟周期（1m～12h），偏移须为整分钟（<N>m / <H>h / <H>H，无前导零），
//     且 0 <= 偏移 < 周期；偏移为 0 时归一为无偏移写法（如 "1h@0m" → "1h"）。
func ParseBar(raw string) (Bar, error) {
	value := strings.TrimSpace(raw)
	if !strings.Contains(value, "@") {
		base, err := Parse(value)
		if err != nil {
			return Bar{}, err
		}
		return Bar{Base: base}, nil
	}
	baseRaw, offsetRaw, _ := strings.Cut(value, "@")
	if baseRaw == "" || offsetRaw == "" || baseRaw != strings.TrimSpace(baseRaw) || offsetRaw != strings.TrimSpace(offsetRaw) {
		return Bar{}, fmt.Errorf("invalid bar frequency %q; expected <period>@<offset> (for example 1h@15m, 4h@2h)", raw)
	}
	base, err := Parse(baseRaw)
	if err != nil {
		return Bar{}, fmt.Errorf("invalid bar frequency %q: %w", raw, err)
	}
	period := base.Duration()
	if period < time.Minute || period >= 24*time.Hour {
		return Bar{}, fmt.Errorf("bar frequency %q does not support offset; only intraday minute/hour frequencies support @<offset>", raw)
	}
	offset, ok := parseOffset(offsetRaw)
	if !ok {
		return Bar{}, fmt.Errorf("invalid offset %q in bar frequency %q; use whole minutes <N>m or <H>h without leading zeros", offsetRaw, raw)
	}
	if offset >= period {
		return Bar{}, fmt.Errorf("offset %s must be less than base frequency %s in %q", offsetRaw, base, raw)
	}
	return Bar{Base: base, Offset: offset}, nil
}

// parseOffset 解析 "<N>m" / "<H>h" / "<H>H"（含 0m / 0h / 0H），拒绝前导零、负号、秒与大写 M。
func parseOffset(value string) (time.Duration, bool) {
	if len(value) < 2 {
		return 0, false
	}
	unit := value[len(value)-1]
	digits := value[:len(value)-1]
	if len(digits) > 5 {
		return 0, false
	}
	if len(digits) > 1 && digits[0] == '0' {
		return 0, false
	}
	for _, char := range digits {
		if char < '0' || char > '9' {
			return 0, false
		}
	}
	number, err := strconv.Atoi(digits)
	if err != nil {
		return 0, false
	}
	switch unit {
	case 'm':
		return time.Duration(number) * time.Minute, true
	case 'h', 'H':
		return time.Duration(number) * time.Hour, true
	default:
		return 0, false
	}
}

// IsCanonicalBar 报告 raw 是否是合法的频率或带偏移频率，且已是唯一规范写法。
func IsCanonicalBar(raw string) bool {
	bar, err := ParseBar(raw)
	return err == nil && bar.String() == raw
}

// FloorEpoch 按公式 offset + floor((t - offset) / period) * period 返回 UTC 桶起点。
// 使用数学向下取整，对 Unix 零点之前的时间戳与纳秒级输入同样成立。
// 本函数由 frequency.Bar 与 packages/barclock 共用。
func FloorEpoch(t time.Time, period, offset time.Duration) time.Time {
	if period <= 0 {
		return time.Time{}
	}
	u := t.UTC()
	if period%time.Second == 0 && offset%time.Second == 0 {
		step := int64(period / time.Second)
		offSec := int64(offset / time.Second)
		shifted := u.Unix() - offSec
		rem := shifted % step
		if rem < 0 {
			rem += step
		}
		return time.Unix(shifted-rem+offSec, 0).UTC()
	}
	shifted := u.Add(-offset).UnixNano()
	step := int64(period)
	rem := shifted % step
	if rem < 0 {
		rem += step
	}
	return time.Unix(0, shifted-rem).UTC().Add(offset)
}

func (b Bar) floor(t time.Time) (time.Time, bool) {
	switch b.Base {
	case Month1:
		if b.Offset != 0 {
			return time.Time{}, false
		}
		u := t.UTC()
		return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC), true
	case Week1:
		if b.Offset != 0 {
			return time.Time{}, false
		}
		return FloorEpoch(t, 7*24*time.Hour, mondayOffset), true
	}
	period := b.Base.Duration()
	if period <= 0 {
		return time.Time{}, false
	}
	if b.Offset != 0 {
		if period < time.Minute || period >= 24*time.Hour || b.Offset < 0 || b.Offset >= period || b.Offset%time.Minute != 0 {
			return time.Time{}, false
		}
	}
	return FloorEpoch(t, period, b.Offset), true
}

// Floor 返回包含 t 的桶起点（UTC），按 offset + floor((t - offset) / P) * P 计算；
// Bar 本身不合法时返回零值时间。
func (b Bar) Floor(t time.Time) time.Time {
	floored, ok := b.floor(t)
	if !ok {
		return time.Time{}
	}
	return floored
}

// Aligned 报告 t 是否恰好落在 Bar 的桶起点边界上（精确到纳秒）。
func (b Bar) Aligned(t time.Time) bool {
	floored, ok := b.floor(t)
	return ok && floored.Equal(t)
}

// End 返回起点为 start 的这根 K 线的收盘时刻（左闭右开的右端点）。
func (b Bar) End(start time.Time) time.Time {
	return b.Base.BarEnd(start)
}
