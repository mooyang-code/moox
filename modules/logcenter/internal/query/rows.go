package query

import (
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// 行访问器（logsql.Row）的三种实现：块里的一行、只有流名的“行”（按块跳过时判断流条件）、物化后的结果行。
// 虚拟字段 _time、_stream、component、host 都从流名与时间算出来，不读任何列（设计 6.5）。

// streamParts 是流名“组件@主机”拆开的结果与 _stream 字段的文本。
type streamParts struct {
	name, component, host, text string
}

func splitStream(name string) streamParts {
	component, host, _ := strings.Cut(name, "@")
	return streamParts{name: name, component: component, host: host, text: streamText(component, host)}
}

// streamText 是 _stream 字段的值，与 VictoriaLogs 以 component、host 为流字段时的写法相同：{component="x",host="y"}。
func streamText(component, host string) string {
	return "{component=" + strconv.Quote(component) + ",host=" + strconv.Quote(host) + "}"
}

// formatRowTime 是 _time 字段的值：UTC 的 RFC3339Nano，与 VictoriaLogs 相同。
func formatRowTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

// virtualValue 取虚拟字段的值；ok 为假表示不是虚拟字段。
func (s *streamParts) virtualValue(field string) (string, bool) {
	switch field {
	case logsql.FieldComponent:
		return s.component, true
	case logsql.FieldHost:
		return s.host, true
	case logsql.FieldStreamText:
		return s.text, true
	}
	return "", false
}

// isVirtual 报告字段是否是虚拟字段（不是存储里的列）。
func isVirtual(field string) bool {
	switch field {
	case logsql.FieldTime, logsql.FieldStreamText, logsql.FieldComponent, logsql.FieldHost:
		return true
	}
	return false
}

// blockRow 是块里的一行。同一块的行共用拆好的流名。
type blockRow struct {
	b      *storage.BlockRows
	i      int
	stream streamParts
}

func (r *blockRow) set(b *storage.BlockRows, i int) {
	if r.b == nil || r.b.Stream != b.Stream {
		r.stream = splitStream(b.Stream)
	}
	r.b, r.i = b, i
}

func (r *blockRow) Value(field string) string {
	if v, ok := r.stream.virtualValue(field); ok {
		return v
	}
	if field == logsql.FieldTime {
		return formatRowTime(r.b.Times[r.i])
	}
	return r.b.Value(field, r.i)
}

// streamRow 只有流名：判断只引用组件、主机、_stream 的条件，用于按块跳过。
type streamRow struct{ stream streamParts }

func (r *streamRow) Value(field string) string {
	v, _ := r.stream.virtualValue(field)
	return v
}

// Value 取物化后的结果行的字段值（管道在内存里处理结果行时用）。
func (r *Row) Value(field string) string {
	switch field {
	case logsql.FieldTime:
		return formatRowTime(r.Time)
	case logsql.FieldStreamText:
		return streamText(r.Component, r.Host)
	case logsql.FieldComponent:
		return r.Component
	case logsql.FieldHost:
		return r.Host
	case storage.ColMsg:
		return r.Msg
	case storage.ColLevel:
		return r.Level
	case storage.ColCaller:
		return r.Caller
	case storage.ColEvent:
		return r.Event
	case storage.ColBoot:
		return r.Boot
	case storage.ColTraceID:
		return r.TraceID
	}
	for _, f := range r.Fields {
		if f.Key == field {
			return f.Value
		}
	}
	return ""
}
