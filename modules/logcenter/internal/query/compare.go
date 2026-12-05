package query

import (
	"cmp"
	"strconv"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
)

// 取值的比较（sort、min、max、quantile、top 与统计结果的行序共用），语义对照 VictoriaLogs 的 lessString：
// 两边都是整数时按整数比，都是 RFC3339 时间时按时间比，都是数值时按数值比，否则按“自然序”比字符串（连续数字按数值比）。
// 数值只认十进制（VictoriaLogs 另外把时长、字节数、IPv4 当数值，见模块文档的已知差别）。

// value 是预先解析好的取值，排序时不必反复解析。
type value struct {
	s    string
	kind valueKind
	i    int64   // kindInt
	f    float64 // kindInt、kindFloat
	t    int64   // kindTime，Unix 纳秒
}

type valueKind uint8

const (
	kindString valueKind = iota
	kindInt
	kindFloat
	kindTime
)

func parseValue(s string) value {
	v := value{s: s}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		v.kind, v.i, v.f = kindInt, i, float64(i)
		return v
	}
	if f, ok := logsql.ParseNumber(s); ok {
		v.kind, v.f = kindFloat, f
		return v
	}
	if len(s) >= len("2006-01-02T15:04:05Z") && s[4] == '-' {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			v.kind, v.t = kindTime, t.UnixNano()
		}
	}
	return v
}

// timeValue 是 _time 的取值（毫秒），不必格式化再解析。
func timeValue(ms int64) value {
	return value{s: formatRowTime(ms), kind: kindTime, t: ms * 1e6}
}

// compareValues 按上面的规则比较，返回 -1、0、1。
func compareValues(a, b value) int {
	switch {
	case a.s == b.s:
		return 0
	case a.kind == kindInt && b.kind == kindInt:
		return cmp.Compare(a.i, b.i)
	case a.kind == kindTime && b.kind == kindTime:
		return cmp.Compare(a.t, b.t)
	case (a.kind == kindInt || a.kind == kindFloat) && (b.kind == kindInt || b.kind == kindFloat):
		if c := cmp.Compare(a.f, b.f); c != 0 {
			return c
		}
	}
	return compareNatural(a.s, b.s)
}

// lessString 是 compareValues 的字符串版。
func lessString(a, b string) bool { return compareValues(parseValue(a), parseValue(b)) < 0 }

// compareNatural 是自然序（同 VictoriaMetrics 的 stringsutil.LessNatural）：连续的数字按数值比（前导零不计，
// 数值相同时位数少的在前），数字排在其他字符之前，其余按字节比。
func compareNatural(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		if isDigit(a[0]) && isDigit(b[0]) {
			na, nb := digitRun(a), digitRun(b)
			ta, tb := trimZeros(a[:na]), trimZeros(b[:nb])
			if c := cmp.Compare(len(ta), len(tb)); c != 0 {
				return c
			}
			if c := cmp.Compare(ta, tb); c != 0 {
				return c
			}
			if c := cmp.Compare(na, nb); c != 0 {
				return c
			}
			a, b = a[na:], b[nb:]
			continue
		}
		if isDigit(a[0]) != isDigit(b[0]) {
			if isDigit(a[0]) {
				return -1
			}
			return 1
		}
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Compare(len(a), len(b))
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func digitRun(s string) int {
	n := 0
	for n < len(s) && isDigit(s[n]) {
		n++
	}
	return n
}

func trimZeros(s string) string {
	for len(s) > 1 && s[0] == '0' {
		s = s[1:]
	}
	return s
}
