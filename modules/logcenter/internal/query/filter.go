package query

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// Filter 是结构化条件（设计 6.5 的对应表）：各项之间是 AND，同一项里的多个取值是 OR；零值表示不过滤。
type Filter struct {
	Components []string
	Hosts      []string
	Levels     []string
	Important  bool // 只看错误与关键事件：(level:in(error, fatal) OR event:*)
	Keyword    string
	Caller     string
	Event      string
	TraceID    string
	Fields     map[string]string
}

// levels 是可以查询的级别，与写入时的校验一致。
var levels = []string{"info", "warn", "error", "fatal"}

// node 是过滤树的一个节点。结构化条件与第二期的 LogsQL 都编译成过滤树（设计 6.4 第 1 步）。
type node interface {
	// match 判断块里第 i 行是否满足条件。
	match(b *storage.BlockRows, i int) bool
	// columns 把判断要读的列追加到 dst。
	columns(dst []string) []string
	// logsql 返回规范化的 LogsQL 文本。
	logsql() string
}

// andNode 是 AND：全部子节点都满足。
type andNode struct{ children []node }

func (n andNode) match(b *storage.BlockRows, i int) bool {
	for _, c := range n.children {
		if !c.match(b, i) {
			return false
		}
	}
	return true
}

func (n andNode) columns(dst []string) []string {
	for _, c := range n.children {
		dst = c.columns(dst)
	}
	return dst
}

func (n andNode) logsql() string {
	parts := make([]string, len(n.children))
	for i, c := range n.children {
		parts[i] = c.logsql()
		if _, ok := c.(orNode); ok {
			parts[i] = "(" + parts[i] + ")"
		}
	}
	return strings.Join(parts, " ")
}

// orNode 是 OR：任一子节点满足。它下面的条件不能用来按块跳过（设计 6.4 第 3 步）。
type orNode struct{ children []node }

func (n orNode) match(b *storage.BlockRows, i int) bool {
	for _, c := range n.children {
		if c.match(b, i) {
			return true
		}
	}
	return false
}

func (n orNode) columns(dst []string) []string {
	for _, c := range n.children {
		dst = c.columns(dst)
	}
	return dst
}

func (n orNode) logsql() string {
	parts := make([]string, len(n.children))
	for i, c := range n.children {
		parts[i] = c.logsql()
	}
	return strings.Join(parts, " OR ")
}

// timeNode 是时间范围 [start, end)，由扫描范围保证，match 恒为真，只用于生成 LogsQL 文本。
type timeNode struct{ start, end int64 }

func (timeNode) match(*storage.BlockRows, int) bool { return true }
func (timeNode) columns(dst []string) []string      { return dst }
func (n timeNode) logsql() string {
	return "_time:[" + formatTime(n.start) + ", " + formatTime(n.end) + ")"
}

// formatTime 按 logcenter 所在主机的本地时区写成 RFC3339（设计 6.5：不带时区的日期按本地时区解释，这里总是带上时区）。
func formatTime(ms int64) string {
	return time.UnixMilli(ms).In(time.Local).Format(time.RFC3339Nano)
}

// streamNode 是流过滤：组件与主机，各自多选。
type streamNode struct{ components, hosts []string }

func (n streamNode) accept(stream string) bool {
	component, host, _ := strings.Cut(stream, "@")
	return (len(n.components) == 0 || slices.Contains(n.components, component)) &&
		(len(n.hosts) == 0 || slices.Contains(n.hosts, host))
}

func (n streamNode) match(b *storage.BlockRows, _ int) bool { return n.accept(b.Stream) }
func (streamNode) columns(dst []string) []string            { return dst }
func (n streamNode) logsql() string {
	var parts []string
	for _, item := range []struct {
		name   string
		values []string
	}{{"component", n.components}, {"host", n.hosts}} {
		switch len(item.values) {
		case 0:
		case 1:
			parts = append(parts, item.name+"="+strconv.Quote(item.values[0]))
		default:
			quoted := make([]string, len(item.values))
			for i, v := range item.values {
				quoted[i] = strconv.Quote(v)
			}
			parts = append(parts, item.name+" in ("+strings.Join(quoted, ", ")+")")
		}
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// inNode 是 field:in(v1, v2)：取值是其中之一。
type inNode struct {
	field  string
	values []string
}

func (n inNode) match(b *storage.BlockRows, i int) bool {
	return slices.Contains(n.values, b.Value(n.field, i))
}
func (n inNode) columns(dst []string) []string { return append(dst, n.field) }
func (n inNode) logsql() string {
	quoted := make([]string, len(n.values))
	for i, v := range n.values {
		quoted[i] = quote(v)
	}
	return quoteField(n.field) + ":in(" + strings.Join(quoted, ", ") + ")"
}

// exactNode 是精确值 field:=value。
type exactNode struct{ field, value string }

func (n exactNode) match(b *storage.BlockRows, i int) bool { return b.Value(n.field, i) == n.value }
func (n exactNode) columns(dst []string) []string          { return append(dst, n.field) }
func (n exactNode) logsql() string                         { return quoteField(n.field) + ":=" + quote(n.value) }

// substringNode 是子串 field:*sub*（不写字段名时作用于 _msg），区分大小写。
type substringNode struct{ field, sub string }

func (n substringNode) match(b *storage.BlockRows, i int) bool {
	return strings.Contains(b.Value(n.field, i), n.sub)
}
func (n substringNode) columns(dst []string) []string { return append(dst, n.field) }
func (n substringNode) logsql() string {
	text := "*" + quote(n.sub) + "*"
	if n.field == storage.ColMsg {
		return text
	}
	return quoteField(n.field) + ":" + text
}

// nonEmptyNode 是 field:*：值不为空。
type nonEmptyNode struct{ field string }

func (n nonEmptyNode) match(b *storage.BlockRows, i int) bool { return b.Value(n.field, i) != "" }
func (n nonEmptyNode) columns(dst []string) []string          { return append(dst, n.field) }
func (n nonEmptyNode) logsql() string                         { return quoteField(n.field) + ":*" }

// quote 在取值含有字母（含汉字）、数字、下划线以外的字符时加双引号（LogsQL 的引号写法与 Go 的 strconv.Quote 相同）。
func quote(v string) string {
	if v != "" && strings.IndexFunc(v, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }) < 0 {
		return v
	}
	return strconv.Quote(v)
}

// quoteField 同 quote，字段名以下划线开头的内置字段（_msg）原样写出。
func quoteField(name string) string {
	if strings.HasPrefix(name, "_") && quote(name[1:]) == name[1:] {
		return name
	}
	return quote(name)
}

// compiled 是编译好的条件：时间范围、过滤树、按块跳过的条件、流过滤。
type compiled struct {
	start, end int64
	tree       andNode
	conds      []storage.Cond
	streams    *streamNode
}

// empty 报告时间范围是否为空（截到存储里可能有数据的范围之后）。
func (c *compiled) empty() bool { return c.start >= c.end }

// 不能作为字段条件的内置列：时间与流有专门的条件，序号不是文本列。
var reservedFieldKeys = []string{storage.ColTime, storage.ColStreamName, storage.ColSeq}

// compile 把结构化条件编译成过滤树（设计 6.5 的对应表），同时整理出不会漏查的按块跳过条件（设计 6.4 第 3 步）：
// 精确值用它的分词结果（值相等则分词结果相同）；子串只用两个以上相邻汉字的两字组合（子串两端不一定落在词的边界上，
// 分词结果不能用，汉字也不能用 Tokens 取整串）；OR 之下的条件不用。
func compile(start, end int64, f Filter) (compiled, error) {
	c := compiled{start: start, end: end}
	c.tree.children = append(c.tree.children, timeNode{start: start, end: end})
	// 多选项排好序，规范化的 LogsQL 文本才与选择的先后无关。
	components, hosts := cleanList(f.Components), cleanList(f.Hosts)
	slices.Sort(components)
	slices.Sort(hosts)
	if len(components) > 0 || len(hosts) > 0 {
		c.streams = &streamNode{components: components, hosts: hosts}
		c.tree.children = append(c.tree.children, *c.streams)
	}
	if lv := cleanList(f.Levels); len(lv) > 0 {
		for _, l := range lv {
			if !slices.Contains(levels, l) {
				return compiled{}, fmt.Errorf("级别只能是 info、warn、error、fatal，收到 %q", l)
			}
		}
		slices.SortFunc(lv, func(a, b string) int { return slices.Index(levels, a) - slices.Index(levels, b) })
		if len(lv) == 1 {
			c.addExact(storage.ColLevel, lv[0])
		} else {
			c.tree.children = append(c.tree.children, inNode{field: storage.ColLevel, values: lv})
		}
	}
	if f.Important {
		c.tree.children = append(c.tree.children, orNode{children: []node{
			inNode{field: storage.ColLevel, values: []string{"error", "fatal"}},
			nonEmptyNode{field: storage.ColEvent},
		}})
	}
	if f.Keyword != "" {
		c.addSubstring(storage.ColMsg, f.Keyword)
	}
	if f.Caller != "" {
		c.addSubstring(storage.ColCaller, f.Caller)
	}
	if f.Event != "" {
		c.addExact(storage.ColEvent, f.Event)
	}
	if f.TraceID != "" {
		c.addExact(storage.ColTraceID, f.TraceID)
	}
	for _, key := range slices.Sorted(maps.Keys(f.Fields)) {
		switch {
		case key == "":
			return compiled{}, fmt.Errorf("字段条件的字段名不能为空")
		case slices.Contains(reservedFieldKeys, key):
			return compiled{}, fmt.Errorf("字段 %s 不能作为“字段等于”的条件，时间范围与组件、主机有专门的条件", key)
		}
		c.addExact(key, f.Fields[key])
	}
	return c, nil
}

func (c *compiled) addExact(field, value string) {
	c.tree.children = append(c.tree.children, exactNode{field: field, value: value})
	if tokens := storage.Tokens(value); len(tokens) > 0 {
		c.conds = append(c.conds, storage.Cond{Column: field, Tokens: tokens})
	}
}

func (c *compiled) addSubstring(field, sub string) {
	c.tree.children = append(c.tree.children, substringNode{field: field, sub: sub})
	if bigrams := storage.HanBigrams(sub); len(bigrams) > 0 {
		c.conds = append(c.conds, storage.Cond{Column: field, Tokens: bigrams})
	}
}

// cleanList 去掉空值与重复值，保持原顺序。
func cleanList(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}
