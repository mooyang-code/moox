package logsql

import (
	"strconv"
	"strings"
)

// Query 是解析好的 LogsQL：过滤部分（顶层总是 AND）与管道列表。
type Query struct {
	Filter *And
	Pipes  []Pipe
}

// String 返回规范化的 LogsQL 文本。
func (q *Query) String() string {
	parts := []string{q.Filter.String()}
	for _, p := range q.Pipes {
		parts = append(parts, p.String())
	}
	return strings.Join(parts, " | ")
}

// Pipe 是一个管道（设计 6.5）。语义与写法对照 VictoriaLogs 文档。
type Pipe interface {
	String() string
}

// FieldsPipe 是 fields a, b：只保留这些字段。
type FieldsPipe struct{ Fields []string }

func (p *FieldsPipe) String() string { return "fields " + fieldNamesString(p.Fields) }

// SortField 是排序的一个字段。
type SortField struct {
	Field string
	Desc  bool
}

// SortPipe 是 sort by (a, b desc) [desc] [offset N] [limit N]。本模块要求带 limit（设计 6.4）。
type SortPipe struct {
	By            []SortField
	Desc          bool
	Offset, Limit uint64
}

func (p *SortPipe) String() string {
	fields := make([]string, len(p.By))
	for i, f := range p.By {
		fields[i] = quoteTokenIfNeeded(f.Field)
		if f.Desc {
			fields[i] += " desc"
		}
	}
	s := "sort by (" + strings.Join(fields, ", ") + ")"
	if p.Desc {
		s += " desc"
	}
	if p.Offset > 0 {
		s += " offset " + strconv.FormatUint(p.Offset, 10)
	}
	if p.Limit > 0 {
		s += " limit " + strconv.FormatUint(p.Limit, 10)
	}
	return s
}

// LimitPipe 是 limit N（head N）。
type LimitPipe struct{ N uint64 }

func (p *LimitPipe) String() string { return "limit " + strconv.FormatUint(p.N, 10) }

// OffsetPipe 是 offset N（skip N）。
type OffsetPipe struct{ N uint64 }

func (p *OffsetPipe) String() string { return "offset " + strconv.FormatUint(p.N, 10) }

// FilterPipe 是 filter <条件>（where）：在前面管道的结果行上再过滤。
type FilterPipe struct{ Filter Filter }

func (p *FilterPipe) String() string { return "filter " + p.Filter.String() }

// TopPipeDefaultLimit 是 top 不写 N 时取的个数（与 VictoriaLogs 相同）。
const TopPipeDefaultLimit = 10

// TopPipe 是 top N by (a, b)：出现次数最多的 N 组取值，次数放在 HitsField 列（默认 hits）。
type TopPipe struct {
	N         uint64
	By        []string
	HitsField string
}

func (p *TopPipe) String() string {
	s := "top"
	if p.N != TopPipeDefaultLimit {
		s += " " + strconv.FormatUint(p.N, 10)
	}
	s += " by (" + fieldNamesString(p.By) + ")"
	if p.HitsField != "hits" {
		s += " hits as " + quoteTokenIfNeeded(p.HitsField)
	}
	return s
}

// UniqPipe 是 uniq by (a, b) [with hits] [limit N]：不同的取值组合。
type UniqPipe struct {
	By    []string
	Hits  bool
	Limit uint64
}

func (p *UniqPipe) String() string {
	s := "uniq by (" + fieldNamesString(p.By) + ")"
	if p.Hits {
		s += " with hits"
	}
	if p.Limit > 0 {
		s += " limit " + strconv.FormatUint(p.Limit, 10)
	}
	return s
}

// StatsBy 是 stats by (…) 的一项；Bucket 不为空时按时间分桶（只有 _time 可以分桶，如 _time:5m offset 8h）。
type StatsBy struct {
	Field            string
	Bucket, Offset   string // 写法
	BucketMs, OffsMs int64  // 桶宽与偏移（毫秒）
}

func (b *StatsBy) String() string {
	s := quoteTokenIfNeeded(b.Field)
	if b.Bucket != "" {
		s += ":" + b.Bucket
		if b.Offset != "" {
			s += " offset " + b.Offset
		}
	}
	return s
}

// StatsFunc 是一个统计函数：Name 是 count、count_uniq、sum、avg、min、max、median、quantile；Fields 为空表示全部（只有 count 允许）；
// Phi 是 quantile 的分位（PhiStr 是写法）；Limit 是 count_uniq 的上限；Result 是结果列名（不写 as 时与函数写法相同）。
type StatsFunc struct {
	Name   string
	Fields []string
	Phi    float64
	PhiStr string
	Limit  uint64
	Result string
}

// funcString 是函数本身的写法，也是不写 as 时的结果列名（与 VictoriaLogs 相同，如 count(*)、quantile(0.9, fetch_ms)）。
func (f *StatsFunc) funcString() string {
	fields := "*"
	if len(f.Fields) > 0 {
		fields = fieldNamesString(f.Fields)
	}
	switch f.Name {
	case "quantile":
		s := "quantile(" + f.PhiStr
		if len(f.Fields) > 0 {
			s += ", " + fields
		}
		return s + ")"
	case "count_uniq":
		s := "count_uniq(" + fields + ")"
		if f.Limit > 0 {
			s += " limit " + strconv.FormatUint(f.Limit, 10)
		}
		return s
	}
	return f.Name + "(" + fields + ")"
}

func (f *StatsFunc) String() string {
	s := f.funcString()
	if f.Result != s {
		s += " as " + quoteTokenIfNeeded(f.Result)
	}
	return s
}

// StatsPipe 是 stats [by (…)] 函数 [as 名字], …。
type StatsPipe struct {
	By    []StatsBy
	Funcs []StatsFunc
}

func (p *StatsPipe) String() string {
	s := "stats"
	if len(p.By) > 0 {
		by := make([]string, len(p.By))
		for i := range p.By {
			by[i] = p.By[i].String()
		}
		s += " by (" + strings.Join(by, ", ") + ")"
	}
	funcs := make([]string, len(p.Funcs))
	for i := range p.Funcs {
		funcs[i] = p.Funcs[i].String()
	}
	return s + " " + strings.Join(funcs, ", ")
}

func fieldNamesString(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = quoteTokenIfNeeded(n)
	}
	return strings.Join(quoted, ", ")
}
