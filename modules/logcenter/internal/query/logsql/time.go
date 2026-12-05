// 移植自 VictoriaLogs v1.55.0 `lib/logstorage/parser.go`（adjustEndTimestamp、stripTimezoneSuffix、startsWithYear 等）与
// `lib/logstorage/values_encoder.go`（tryParseDuration），Copyright 2019-2026 VictoriaMetrics, Inc.，Apache-2.0
// （许可证见 modules/logcenter/third_party/victorialogs/LICENSE），有修改：VictoriaLogs 用到的 VictoriaMetrics
// `lib/timeutil.ParseTimeAt` 改写为本文件的 parseTimeAt（不引入 VictoriaMetrics 的 lib/*），只认 now、now-时长、
// RFC3339 及其各级简写（年、年月、日、时、分、秒）与纯数字的 Unix 时间戳；不带时区的按 logcenter 所在主机的本地时区解释。

package logsql

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	nsecsPerMicrosecond = 1e3
	nsecsPerMillisecond = 1e6
	nsecsPerSecond      = 1e9
	nsecsPerMinute      = 60 * nsecsPerSecond
	nsecsPerHour        = 60 * nsecsPerMinute
	nsecsPerDay         = 24 * nsecsPerHour
	nsecsPerWeek        = 7 * nsecsPerDay
	nsecsPerYear        = 365 * nsecsPerDay
)

// tryParseDuration 解析时长（如 5m、1h30m、1.5d、500ms），返回纳秒。
func tryParseDuration(s string) (int64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	isMinus := s[0] == '-'
	if isMinus {
		s = s[1:]
	}

	nsecs := int64(0)
	for len(s) > 0 {
		f, ok, tail := tryParseFloat64Prefix(s)
		if !ok {
			return 0, false
		}
		s = tail
		if len(s) == 0 {
			return 0, false
		}
		if strings.HasPrefix(s, "µs") {
			nsecs = addInt64NoOverflow(nsecs, f*nsecsPerMicrosecond)
			s = s[len("µs"):]
			continue
		}
		switch {
		case strings.HasPrefix(s, "ms"):
			nsecs = addInt64NoOverflow(nsecs, f*nsecsPerMillisecond)
			s = s[2:]
			continue
		case strings.HasPrefix(s, "ns"):
			nsecs = addInt64NoOverflow(nsecs, f)
			s = s[2:]
			continue
		}
		switch s[0] {
		case 'y':
			nsecs = addInt64NoOverflow(nsecs, f*nsecsPerYear)
		case 'w':
			nsecs = addInt64NoOverflow(nsecs, f*nsecsPerWeek)
		case 'd':
			nsecs = addInt64NoOverflow(nsecs, f*nsecsPerDay)
		case 'h':
			nsecs = addInt64NoOverflow(nsecs, f*nsecsPerHour)
		case 'm':
			nsecs = addInt64NoOverflow(nsecs, f*nsecsPerMinute)
		case 's':
			nsecs = addInt64NoOverflow(nsecs, f*nsecsPerSecond)
		default:
			return 0, false
		}
		s = s[1:]
	}
	if isMinus {
		nsecs = -nsecs
	}
	return nsecs, true
}

// tryParseFloat64Prefix 解析 s 开头的非负十进制数（数字与小数点），返回它与剩下的部分。
func tryParseFloat64Prefix(s string) (float64, bool, string) {
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, false, s
	}
	f, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, false, s
	}
	return f, true, s[i:]
}

func addInt64NoOverflow(n int64, f float64) int64 {
	x := float64(n) + f
	if x >= math.MaxInt64 {
		return math.MaxInt64
	}
	if x <= math.MinInt64 {
		return math.MinInt64
	}
	return int64(x)
}

func subInt64NoOverflow(a, b int64) int64 {
	if b >= 0 {
		if a < math.MinInt64+b {
			return math.MinInt64
		}
		return a - b
	}
	if a > math.MaxInt64+b {
		return math.MaxInt64
	}
	return a - b
}

// startsWithYear 报告 s 是否以四位年份开头（后面是结尾、-、+、Z）。
func startsWithYear(s string) bool {
	if len(s) < 4 {
		return false
	}
	for i := range 4 {
		if c := s[i]; c < '0' || c > '9' {
			return false
		}
	}
	s = s[4:]
	if len(s) == 0 {
		return true
	}
	c := s[0]
	return c == '-' || c == '+' || c == 'Z' || c == 'z'
}

// noZoneLocation 是不带时区的时间按哪个时区解释：logcenter 所在主机的本地时区（设计 6.5）。
var noZoneLocation = time.Local

// parseTimeAt 把时间文本解析成纳秒：now、now-1h、RFC3339 及其简写（2026、2026-12、2026-12-04、2026-12-04T08、
// 2026-12-04T08:00、2026-12-04T08:00:00、带小数秒），可带 Z 或 ±hh:mm 时区；纯数字是 Unix 时间戳（按位数判断秒、毫秒、微秒、纳秒，
// 秒可带小数）。
func parseTimeAt(s string, now int64) (int64, error) {
	if s == "now" {
		return now, nil
	}
	if rest, ok := strings.CutPrefix(s, "now"); ok {
		d, ok := tryParseDuration(rest)
		if !ok || (rest[0] != '-' && rest[0] != '+') {
			return 0, fmt.Errorf("无法解析时间 %q", s)
		}
		return addInt64NoOverflow(now, float64(d)), nil
	}
	if isUnixTimestamp(s) {
		return parseUnixTimestamp(s)
	}
	body := stripTimezoneSuffix(s)
	loc := noZoneLocation
	if body != s {
		tz := s[len(body):]
		if tz == "Z" || tz == "z" {
			loc = time.UTC
		} else {
			t, err := time.Parse("-07:00", tz)
			if err != nil {
				return 0, fmt.Errorf("无法解析时间 %q 的时区", s)
			}
			loc = t.Location()
		}
	}
	layouts := map[int]string{
		len("2006"):                "2006",
		len("2006-01"):             "2006-01",
		len("2006-01-02"):          "2006-01-02",
		len("2006-01-02T15"):       "2006-01-02T15",
		len("2006-01-02T15:04"):    "2006-01-02T15:04",
		len("2006-01-02T15:04:05"): "2006-01-02T15:04:05",
	}
	layout, ok := layouts[len(body)]
	if !ok {
		layout = "2006-01-02T15:04:05.999999999"
	}
	t, err := time.ParseInLocation(layout, strings.Replace(body, " ", "T", 1), loc)
	if err != nil {
		return 0, fmt.Errorf("无法解析时间 %q，要写成 RFC3339，如 2026-12-04T08:00:00+08:00 或 2026-12-04", s)
	}
	return t.UnixNano(), nil
}

func isUnixTimestamp(s string) bool {
	before, after, ok := strings.Cut(s, ".")
	return isAllDigits(before) && (!ok || isAllDigits(after))
}

func parseUnixTimestamp(s string) (int64, error) {
	before, _, ok := strings.Cut(s, ".")
	if ok { // 带小数的是秒
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, fmt.Errorf("无法解析时间戳 %q", s)
		}
		return int64(f * nsecsPerSecond), nil
	}
	n, err := strconv.ParseInt(before, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("无法解析时间戳 %q", s)
	}
	switch {
	case len(before) <= 10:
		return n * nsecsPerSecond, nil
	case len(before) <= 13:
		return n * nsecsPerMillisecond, nil
	case len(before) <= 16:
		return n * nsecsPerMicrosecond, nil
	}
	return n, nil
}

// adjustEndTimestamp 按 tStr 的精度把 t 推到这个精度单位的最后一纳秒：tStr 是 2025 时推到 2025 年的最后一纳秒，
// 是 2025-05-20 时推到当天的最后一纳秒。
func adjustEndTimestamp(t int64, tStr string) int64 {
	tStart := time.Unix(0, t).UTC()
	tEnd := tStart

	tStr = stripTimezoneSuffix(tStr)

	if len(tStr) == len("YYYY") {
		y, m, d := tStart.Date()
		nsec := t % (24 * 3600 * 1e9)
		tEnd = time.Date(y+1, m, d, 0, 0, int(nsec/1e9), int(nsec%1e9), time.UTC)
		return tEnd.UnixNano() - 1
	}

	if isAllDigits(tStr) {
		switch {
		case len(tStr) <= 10:
			tEnd = tStart.Add(time.Second)
		case len(tStr) <= 13:
			tEnd = tStart.Add(time.Millisecond)
		case len(tStr) <= 16:
			tEnd = tStart.Add(time.Microsecond)
		default:
			tEnd = tStart.Add(time.Nanosecond)
		}
		return tEnd.UnixNano() - 1
	}

	if len(tStr) <= len("YYYY") || tStr[len("YYYY")] != '-' {
		before, after, ok := strings.Cut(tStr, ".")
		if !ok || !isAllDigits(before) || !isAllDigits(after) {
			return tEnd.UnixNano()
		}
		switch len(after) {
		case 3:
			tEnd = tStart.Add(time.Millisecond)
		case 6:
			tEnd = tStart.Add(time.Microsecond)
		default:
			tEnd = tStart.Add(time.Nanosecond)
		}
		return tEnd.UnixNano() - 1
	}

	switch len(tStr) {
	case len("YYYY-MM"):
		y, m, d := tStart.Date()
		nsec := t % (24 * 3600 * 1e9)
		if d != 1 {
			d = 0
			m++
		}
		tEnd = time.Date(y, m+1, d, 0, 0, int(nsec/1e9), int(nsec%1e9), time.UTC)
	case len("YYYY-MM-DD"):
		tEnd = tStart.Add(24 * time.Hour)
	case len("YYYY-MM-DDThh"):
		tEnd = tStart.Add(time.Hour)
	case len("YYYY-MM-DDThh:mm"):
		tEnd = tStart.Add(time.Minute)
	case len("YYYY-MM-DDThh:mm:ss"):
		tEnd = tStart.Add(time.Second)
	case len("YYYY-MM-DDThh:mm:ss.SSS"):
		tEnd = tStart.Add(time.Millisecond)
	case len("YYYY-MM-DDThh:mm:ss.SSSSSS"):
		tEnd = tStart.Add(time.Microsecond)
	default:
		tEnd = tStart.Add(time.Nanosecond)
	}
	return tEnd.UnixNano() - 1
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func stripTimezoneSuffix(s string) string {
	if strings.HasSuffix(s, "Z") || strings.HasSuffix(s, "z") {
		return s[:len(s)-1]
	}
	if len(s) < 6 {
		return s
	}
	tz := s[len(s)-6:]
	if tz[0] != '-' && tz[0] != '+' {
		return s
	}
	if tz[3] != ':' {
		return s
	}
	return s[:len(s)-len(tz)]
}

// nsRangeToMillis 把纳秒闭区间 [minNs, maxNs] 换成毫秒半开区间 [start, end)：时间戳都是整毫秒，
// t 毫秒满足 minNs <= t*1e6 <= maxNs 当且仅当 start <= t < end。
func nsRangeToMillis(minNs, maxNs int64) (int64, int64) {
	start := ceilDiv(minNs, nsecsPerMillisecond)
	end := floorDiv(maxNs, nsecsPerMillisecond)
	if end < math.MaxInt64 {
		end++
	}
	return start, end
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func ceilDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) == (b < 0) {
		q++
	}
	return q
}
