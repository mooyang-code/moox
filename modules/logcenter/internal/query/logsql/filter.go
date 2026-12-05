package logsql

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// 特殊字段（设计 6.5）。_time、_stream、component、host 是虚拟字段：按块的流名与行的时间取值，不是存储里的列。
const (
	FieldTime       = "_time"
	FieldStreamText = "_stream"
	FieldMsg        = "_msg"
	FieldComponent  = "component"
	FieldHost       = "host"
)

// Row 取一行的字段值：内置列、虚拟字段与其余字段；没有的字段返回空字符串（与 VictoriaLogs 相同，空值等于没有这个字段）。
// 块里的行与 stats 等管道产出的结果行都实现它，过滤节点因此在两种行上都能求值。
type Row interface {
	Value(field string) string
}

// Filter 是过滤树的一个节点。结构化条件与 LogsQL 都编译成过滤树（设计 6.4 第 1 步）。
type Filter interface {
	// Match 判断一行是否满足条件。
	Match(r Row) bool
	// AppendFields 把判断要读的字段追加到 dst（含虚拟字段，调用方按需去掉）。
	AppendFields(dst []string) []string
	// String 返回规范化的 LogsQL 文本。
	String() string
}

// And 是 AND：全部子节点都满足。
type And struct{ Filters []Filter }

func (f *And) Match(r Row) bool {
	for _, c := range f.Filters {
		if !c.Match(r) {
			return false
		}
	}
	return true
}

func (f *And) AppendFields(dst []string) []string {
	for _, c := range f.Filters {
		dst = c.AppendFields(dst)
	}
	return dst
}

func (f *And) String() string {
	switch len(f.Filters) {
	case 0:
		return "*"
	case 1:
		return f.Filters[0].String()
	}
	parts := make([]string, len(f.Filters))
	for i, c := range f.Filters {
		parts[i] = c.String()
		if _, ok := c.(*Or); ok {
			parts[i] = "(" + parts[i] + ")"
		}
	}
	return strings.Join(parts, " ")
}

// Or 是 OR：任一子节点满足。
type Or struct{ Filters []Filter }

func (f *Or) Match(r Row) bool {
	for _, c := range f.Filters {
		if c.Match(r) {
			return true
		}
	}
	return false
}

func (f *Or) AppendFields(dst []string) []string {
	for _, c := range f.Filters {
		dst = c.AppendFields(dst)
	}
	return dst
}

func (f *Or) String() string {
	parts := make([]string, len(f.Filters))
	for i, c := range f.Filters {
		parts[i] = c.String()
	}
	return strings.Join(parts, " OR ")
}

// Not 是 NOT：子节点不满足。
type Not struct{ Filter Filter }

func (f *Not) Match(r Row) bool                   { return !f.Filter.Match(r) }
func (f *Not) AppendFields(dst []string) []string { return f.Filter.AppendFields(dst) }
func (f *Not) String() string {
	switch f.Filter.(type) {
	case *And, *Or:
		return "-(" + f.Filter.String() + ")"
	}
	return "-" + f.Filter.String()
}

// Noop 匹配全部行（`*`）。
type Noop struct{}

func (*Noop) Match(Row) bool                     { return true }
func (*Noop) AppendFields(dst []string) []string { return dst }
func (*Noop) String() string                     { return "*" }

// Time 是时间范围 [Start, End)（Unix 毫秒）。它只能出现在顶层 AND 下，由查询的扫描范围保证（与请求的时间范围取交集），
// Match 恒为真。Repr 是写法（如 5m、[2026-12-04, 2026-12-05)），为空时按本地时区写出 [Start, End)。
type Time struct {
	Start, End int64
	Repr       string
}

func (*Time) Match(Row) bool                     { return true }
func (*Time) AppendFields(dst []string) []string { return dst }
func (f *Time) String() string {
	if f.Repr != "" {
		return FieldTime + ":" + f.Repr
	}
	return FieldTime + ":[" + FormatTime(f.Start) + ", " + FormatTime(f.End) + ")"
}

// FormatTime 按 logcenter 所在主机的本地时区写成 RFC3339（设计 6.5：不带时区的日期按本地时区解释，这里总是带上时区）。
func FormatTime(ms int64) string {
	return time.UnixMilli(ms).In(time.Local).Format(time.RFC3339Nano)
}

// TagFilter 是流过滤里的一项：Name 是 component 或 host（其余名字取值为空）；Op 是 =、!=、=~、!~、in、not_in。
type TagFilter struct {
	Name   string
	Op     string
	Values []string // = 与 != 只有一个；in 与 not_in 是取值列表；=~ 与 !~ 是一个正则（整串匹配）
	re     *regexp.Regexp
}

func (t *TagFilter) match(r Row) bool {
	var v string
	if t.Name == FieldComponent || t.Name == FieldHost {
		v = r.Value(t.Name)
	}
	switch t.Op {
	case "=":
		return v == t.Values[0]
	case "!=":
		return v != t.Values[0]
	case "in":
		return slices.Contains(t.Values, v)
	case "not_in":
		return !slices.Contains(t.Values, v)
	case "=~":
		return t.re.MatchString(v)
	default: // !~
		return !t.re.MatchString(v)
	}
}

func (t *TagFilter) String() string {
	name := quoteTokenIfNeeded(t.Name)
	switch t.Op {
	case "in", "not_in":
		quoted := make([]string, len(t.Values))
		for i, v := range t.Values {
			quoted[i] = strconv.Quote(v)
		}
		return name + " " + t.Op + " (" + strings.Join(quoted, ", ") + ")"
	}
	return name + t.Op + strconv.Quote(t.Values[0])
}

// NewTagFilter 建一项流过滤；=~、!~ 的正则按整串匹配（与 VictoriaLogs 的流过滤相同）。
func NewTagFilter(name, op string, values []string) (TagFilter, error) {
	t := TagFilter{Name: name, Op: op, Values: values}
	if op == "=~" || op == "!~" {
		if len(values[0]) > MaxRegexpBytes {
			return TagFilter{}, fmt.Errorf("正则太长（%d 字节），最多 %d 字节", len(values[0]), MaxRegexpBytes)
		}
		re, err := regexp.Compile("^(?:" + values[0] + ")$")
		if err != nil {
			return TagFilter{}, err
		}
		t.re = re
	}
	return t, nil
}

// Stream 是流过滤 {…}：Or 里任一组满足即可，组内各项都要满足。流只由组件与主机组成（组件@主机）。
type Stream struct{ Or [][]TagFilter }

func (f *Stream) Match(r Row) bool {
	for _, group := range f.Or {
		ok := true
		for i := range group {
			if !group[i].match(r) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func (f *Stream) AppendFields(dst []string) []string { return append(dst, FieldStreamText) }

func (f *Stream) String() string {
	groups := make([]string, len(f.Or))
	for i, group := range f.Or {
		tags := make([]string, len(group))
		for j := range group {
			tags[j] = group[j].String()
		}
		groups[i] = strings.Join(tags, ", ")
	}
	return "{" + strings.Join(groups, " or ") + "}"
}

// fieldPrefix 是字段条件前面的“字段名:”；_msg 省略（不写字段名的过滤作用于 _msg，与 VictoriaLogs 一致）。
func fieldPrefix(field string) string {
	if field == FieldMsg || field == "" {
		return ""
	}
	return quoteTokenIfNeeded(field) + ":"
}

// Phrase 是词或短语：词边界规则同 VictoriaLogs，含汉字时按子串；空短语匹配空值（field:""）。
type Phrase struct{ Field, Phrase string }

func (f *Phrase) Match(r Row) bool                   { return matchPhrase(r.Value(f.Field), f.Phrase) }
func (f *Phrase) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *Phrase) String() string                     { return fieldPrefix(f.Field) + quoteTokenIfNeeded(f.Phrase) }

// Prefix 是前缀 err*；空前缀是 field:*（值不为空）。含汉字时按子串。
type Prefix struct{ Field, Prefix string }

func (f *Prefix) Match(r Row) bool                   { return matchPrefix(r.Value(f.Field), f.Prefix) }
func (f *Prefix) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *Prefix) String() string {
	if f.Prefix == "" {
		return fieldPrefix(f.Field) + "*"
	}
	return fieldPrefix(f.Field) + quoteTokenIfNeeded(f.Prefix) + "*"
}

// Substring 是子串 *sub*，区分大小写。
type Substring struct{ Field, Sub string }

func (f *Substring) Match(r Row) bool                   { return matchSubstring(r.Value(f.Field), f.Sub) }
func (f *Substring) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *Substring) String() string {
	return fieldPrefix(f.Field) + "*" + quoteTokenIfNeeded(f.Sub) + "*"
}

// Exact 是精确值 field:=value。
type Exact struct{ Field, Value string }

func (f *Exact) Match(r Row) bool                   { return r.Value(f.Field) == f.Value }
func (f *Exact) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *Exact) String() string                     { return fieldPrefix(f.Field) + "=" + quoteTokenIfNeeded(f.Value) }

// ExactPrefix 是精确前缀 field:=value*：整个值以 value 开头。
type ExactPrefix struct{ Field, Prefix string }

func (f *ExactPrefix) Match(r Row) bool                   { return matchExactPrefix(r.Value(f.Field), f.Prefix) }
func (f *ExactPrefix) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *ExactPrefix) String() string {
	return fieldPrefix(f.Field) + "=" + quoteTokenIfNeeded(f.Prefix) + "*"
}

// In 是 field:in(v1, v2)：取值是其中之一。
type In struct {
	Field  string
	Values []string
}

func (f *In) Match(r Row) bool                   { return slices.Contains(f.Values, r.Value(f.Field)) }
func (f *In) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *In) String() string {
	quoted := make([]string, len(f.Values))
	for i, v := range f.Values {
		quoted[i] = quoteTokenIfNeeded(v)
	}
	return fieldPrefix(f.Field) + "in(" + strings.Join(quoted, ", ") + ")"
}

// AnyCasePhrase 是不分大小写的词或短语 i(error)；Phrase 已转成小写。
type AnyCasePhrase struct{ Field, Phrase string }

func (f *AnyCasePhrase) Match(r Row) bool                   { return matchAnyCasePhrase(r.Value(f.Field), f.Phrase) }
func (f *AnyCasePhrase) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *AnyCasePhrase) String() string {
	return fieldPrefix(f.Field) + "i(" + quoteTokenIfNeeded(f.Phrase) + ")"
}

// AnyCasePrefix 是不分大小写的前缀 i(err*)；Prefix 已转成小写。
type AnyCasePrefix struct{ Field, Prefix string }

func (f *AnyCasePrefix) Match(r Row) bool                   { return matchAnyCasePrefix(r.Value(f.Field), f.Prefix) }
func (f *AnyCasePrefix) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *AnyCasePrefix) String() string {
	if f.Prefix == "" {
		return fieldPrefix(f.Field) + "i(*)"
	}
	return fieldPrefix(f.Field) + "i(" + quoteTokenIfNeeded(f.Prefix) + "*)"
}

// Regexp 是正则 ~"err|warn"（Go regexp 语法，不锚定，与 VictoriaLogs 相同）。
type Regexp struct {
	Field string
	Re    *regexp.Regexp
}

func (f *Regexp) Match(r Row) bool                   { return f.Re.MatchString(r.Value(f.Field)) }
func (f *Regexp) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *Regexp) String() string {
	return fieldPrefix(f.Field) + "~" + quoteTokenIfNeeded(f.Re.String())
}

// Range 是数值比较与区间：fetch_ms:>500、fetch_ms:range[100, 500]。值按十进制数解析，解析不了的不匹配。
// Min、Max 是闭区间的端点（开区间的端点已换成相邻的浮点数），Repr 是写法（如 >500、range[100, 500]）。
type Range struct {
	Field    string
	Min, Max float64
	Repr     string
}

func (f *Range) Match(r Row) bool {
	v, ok := ParseNumber(r.Value(f.Field))
	return ok && v >= f.Min && v <= f.Max
}
func (f *Range) AppendFields(dst []string) []string { return append(dst, f.Field) }
func (f *Range) String() string                     { return fieldPrefix(f.Field) + f.Repr }

// ParseNumber 把字段值按十进制数解析（整数、小数、科学计数法）；空值、inf、nan、十六进制等都算解析不了。
func ParseNumber(s string) (float64, bool) {
	if !isNumberPrefix(s) || strings.ContainsAny(s, "xXpP_") {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return 0, false
	}
	return f, true
}
