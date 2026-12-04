package storage

import (
	"cmp"
	"strings"
)

// 内置列名，与 LogsQL 的特殊字段同名（设计 6.5）。Row.Fields 里的键不能与它们重名，由写入方（阶段 2 的校验）保证。
const (
	ColTime       = "_time"
	ColStreamName = "_stream"
	ColSeq        = "_seq"
	ColMsg        = "_msg"
	ColLevel      = "level"
	ColCaller     = "caller"
	ColEvent      = "event"
	ColBoot       = "boot"
	ColTraceID    = "trace_id"
)

// Field 是一个其余字段。值为空的字段等同于没有这个字段（与 VictoriaLogs 相同），存储时丢弃。
type Field struct {
	Key   string
	Value string
}

// Row 是一条日志记录（设计 5.2）。“流 + 启动号 + 序号”唯一确定一条记录。
type Row struct {
	Stream  string // 组件@主机
	Time    int64  // 上报端的日志时间，Unix 毫秒
	Boot    string // 启动号
	Seq     uint64 // 启动号内的序号
	Level   string
	Caller  string
	Event   string
	TraceID string
	Msg     string
	Fields  []Field // 其余字段，键不重复；读出时按键排序、不含空值
}

// compareRows 是块内的行序：时间、启动号、序号。
func compareRows(a, b *Row) int {
	if c := cmp.Compare(a.Time, b.Time); c != 0 {
		return c
	}
	if c := strings.Compare(a.Boot, b.Boot); c != 0 {
		return c
	}
	return cmp.Compare(a.Seq, b.Seq)
}

// rowBytes 估算一行编码前的字节数，用于按 4MB 切块。
func rowBytes(r *Row) int {
	n := 16 + len(r.Boot) + len(r.Level) + len(r.Caller) + len(r.Event) + len(r.TraceID) + len(r.Msg)
	for _, f := range r.Fields {
		n += len(f.Key) + len(f.Value)
	}
	return n
}

const dayMillis = 24 * 60 * 60 * 1000

// dayNumber 返回 Unix 毫秒所在的 UTC 日（自 1970-01-01 起的天数）。
func dayNumber(ms int64) int64 {
	d := ms / dayMillis
	if ms%dayMillis < 0 {
		d--
	}
	return d
}
