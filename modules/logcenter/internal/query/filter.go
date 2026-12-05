package query

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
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

// compiled 是编译好的条件：时间范围、过滤树、管道，以及从顶层 AND 整理出的按块跳过条件与流条件（设计 6.4 第 2、3 步）。
type compiled struct {
	start, end int64
	tree       *logsql.And
	// pipes 是要执行的管道。开头紧接过滤部分的 filter 管道已并进 tree（结果相同，还能按块跳过）。
	pipes []logsql.Pipe
	// paging 报告查询是否按游标翻页：原来的管道只有 fields（并掉的 filter 管道也算管道）。
	paging bool
	// text 是规范化的 LogsQL 文本：结构化条件编译出的文本带时间范围，LogsQL 是用户写的查询规范化后的样子。
	text  string
	conds []storage.Cond
	// streamPreds 是只引用组件、主机、_stream 的顶层条件：按块的流名就能判断，不符的块整块跳过。
	streamPreds []logsql.Filter
}

// empty 报告时间范围是否为空（截到存储里可能有数据的范围之后）。
func (c *compiled) empty() bool { return c.start >= c.end }

// 不能作为“字段等于”条件的内置列：时间与流有专门的条件，序号不是文本列。
var reservedFieldKeys = []string{storage.ColTime, storage.ColStreamName, storage.ColSeq}

// isZeroFilter 报告结构化条件是否为空。
func isZeroFilter(f Filter) bool {
	return len(f.Components) == 0 && len(f.Hosts) == 0 && len(f.Levels) == 0 && !f.Important && f.Keyword == "" &&
		f.Caller == "" && f.Event == "" && f.TraceID == "" && len(f.Fields) == 0
}

// compile 编译一次查询的条件（[start, end) 是截过的请求时间范围，nowMs 用于 LogsQL 的相对时间）。
func compile(start, end, nowMs int64, cond condition) (*compiled, error) {
	if cond.logsql == "" {
		tree, err := compileFilter(start, end, cond.filter)
		if err != nil {
			return nil, err
		}
		c, err := newCompiled(start, end, tree)
		if err != nil {
			return nil, err
		}
		c.text, c.paging = tree.String(), true
		return c, nil
	}
	q, err := logsql.Parse(cond.logsql, nowMs)
	if err != nil {
		return nil, err
	}
	if !cond.pipes {
		q.Pipes = nil
	}
	for _, p := range q.Pipes {
		if fp, ok := p.(*logsql.FilterPipe); ok && hasTime(fp.Filter) {
			return nil, errTimePlacement
		}
	}
	tree, pipes := q.Filter, q.Pipes
	if len(pipes) > 0 {
		if _, ok := pipes[0].(*logsql.FilterPipe); ok {
			tree = &logsql.And{Filters: slices.Clone(tree.Filters)}
			for len(pipes) > 0 {
				fp, ok := pipes[0].(*logsql.FilterPipe)
				if !ok {
					break
				}
				tree.Filters = append(tree.Filters, fp.Filter)
				pipes = pipes[1:]
			}
		}
	}
	c, err := newCompiled(start, end, tree)
	if err != nil {
		return nil, err
	}
	c.pipes, c.paging, c.text = pipes, pagingPipes(q.Pipes), q.String()
	return c, nil
}

// compileFilter 把结构化条件编译成过滤树（设计 6.5 的对应表）。
func compileFilter(start, end int64, f Filter) (*logsql.And, error) {
	// 各列表的个数上限：去重与取列按个数的平方算，写满 4MB 包体的请求要算一两分钟
	if max(len(f.Components), len(f.Hosts), len(f.Levels), len(f.Fields)) > logsql.MaxListFields {
		return nil, fmt.Errorf("组件、主机、级别、字段条件各最多 %d 项", logsql.MaxListFields)
	}
	// 各项文本合计的长度上限，与 LogsQL 相同：分词与哈希按长度分配内存，其中分词在取名额之前
	total := len(f.Keyword) + len(f.Caller) + len(f.Event) + len(f.TraceID)
	for _, list := range [][]string{f.Components, f.Hosts, f.Levels} {
		for _, v := range list {
			total += len(v)
		}
	}
	for k, v := range f.Fields {
		total += len(k) + len(v)
	}
	if total > logsql.MaxQueryBytes {
		return nil, fmt.Errorf("结构化条件的文本合计太长（%d 字节），最多 %d 字节", total, logsql.MaxQueryBytes)
	}
	tree := &logsql.And{}
	add := func(n logsql.Filter) { tree.Filters = append(tree.Filters, n) }
	add(&logsql.Time{Start: start, End: end})
	// 多选项排好序，规范化的 LogsQL 文本才与选择的先后无关。
	components, hosts := cleanList(f.Components), cleanList(f.Hosts)
	slices.Sort(components)
	slices.Sort(hosts)
	if len(components) > 0 || len(hosts) > 0 {
		var group []logsql.TagFilter
		for _, item := range []struct {
			name   string
			values []string
		}{{logsql.FieldComponent, components}, {logsql.FieldHost, hosts}} {
			switch len(item.values) {
			case 0:
			case 1:
				group = append(group, mustTag(item.name, "=", item.values))
			default:
				group = append(group, mustTag(item.name, "in", item.values))
			}
		}
		add(&logsql.Stream{Or: [][]logsql.TagFilter{group}})
	}
	if lv := cleanList(f.Levels); len(lv) > 0 {
		for _, l := range lv {
			if !slices.Contains(levels, l) {
				return nil, fmt.Errorf("级别只能是 info、warn、error、fatal，收到 %q", l)
			}
		}
		slices.SortFunc(lv, func(a, b string) int { return slices.Index(levels, a) - slices.Index(levels, b) })
		if len(lv) == 1 {
			add(&logsql.Exact{Field: storage.ColLevel, Value: lv[0]})
		} else {
			add(&logsql.In{Field: storage.ColLevel, Values: lv})
		}
	}
	if f.Important {
		add(&logsql.Or{Filters: []logsql.Filter{
			&logsql.In{Field: storage.ColLevel, Values: []string{"error", "fatal"}},
			&logsql.Prefix{Field: storage.ColEvent},
		}})
	}
	if f.Keyword != "" {
		add(&logsql.Substring{Field: storage.ColMsg, Sub: f.Keyword})
	}
	if f.Caller != "" {
		add(&logsql.Substring{Field: storage.ColCaller, Sub: f.Caller})
	}
	if f.Event != "" {
		add(&logsql.Exact{Field: storage.ColEvent, Value: f.Event})
	}
	if f.TraceID != "" {
		add(&logsql.Exact{Field: storage.ColTraceID, Value: f.TraceID})
	}
	for _, key := range slices.Sorted(maps.Keys(f.Fields)) {
		switch {
		case key == "":
			return nil, fmt.Errorf("字段条件的字段名不能为空")
		case slices.Contains(reservedFieldKeys, key):
			return nil, fmt.Errorf("字段 %s 不能作为“字段等于”的条件，时间范围与组件、主机有专门的条件", key)
		}
		// component、host 是虚拟字段，按流名取值，与 LogsQL 的 component:=x 结果相同。
		add(&logsql.Exact{Field: key, Value: f.Fields[key]})
	}
	return tree, nil
}

func mustTag(name, op string, values []string) logsql.TagFilter {
	t, err := logsql.NewTagFilter(name, op, values)
	if err != nil {
		panic(err) // 只有正则会出错，这里不用正则
	}
	return t
}

// errTimePlacement 是 _time 写在顶层 AND 以外时的报错。
var errTimePlacement = errors.New("_time 条件只能写在查询的顶层（用空格或 AND 与其他条件连接），不能放在 OR、NOT 之下或 filter 管道里")

// newCompiled 整理过滤树（设计 6.4 第 2、3 步）：顶层 AND 下的 _time 与请求的时间范围 [start, end) 取交集；
// 只引用组件、主机、_stream 的顶层条件作为流条件按块跳过；不会漏查的条件整理成布隆过滤器的跳过条件。
// OR、NOT 之下的条件逐行判断，不用来跳块；_time 出现在 OR、NOT 之下时报错。
func newCompiled(start, end int64, tree *logsql.And) (*compiled, error) {
	c := &compiled{start: start, end: end, tree: tree}
	if err := c.collect(tree); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *compiled) collect(and *logsql.And) error {
	for _, n := range and.Filters {
		switch n := n.(type) {
		case *logsql.Time:
			c.start, c.end = max(c.start, n.Start), min(c.end, n.End)
			continue
		case *logsql.And:
			if err := c.collect(n); err != nil {
				return err
			}
			continue
		}
		if hasTime(n) {
			return errTimePlacement
		}
		if fields := n.AppendFields(nil); len(fields) > 0 && !slices.ContainsFunc(fields, func(f string) bool {
			return f != logsql.FieldComponent && f != logsql.FieldHost && f != logsql.FieldStreamText
		}) {
			c.streamPreds = append(c.streamPreds, n)
			continue
		}
		if cond, ok := blockCond(n); ok {
			c.conds = append(c.conds, cond)
		}
	}
	return nil
}

// hasTime 报告子树里有没有 _time 条件。
func hasTime(n logsql.Filter) bool {
	switch n := n.(type) {
	case *logsql.Time:
		return true
	case *logsql.And:
		return slices.ContainsFunc(n.Filters, hasTime)
	case *logsql.Or:
		return slices.ContainsFunc(n.Filters, hasTime)
	case *logsql.Not:
		return hasTime(n.Filter)
	}
	return false
}

// blockCond 返回顶层条件对应的按块跳过条件（设计 6.4 第 3 步）：词与短语用分词结果（都是完整词），含汉字时用相邻两字组合
// （含汉字的按子串匹配，子串两端不一定落在词边界上）；精确值用分词结果（值相等则分词结果相同）；子串、含汉字的前缀
// 只用两字组合。不区分大小写、不含汉字的前缀与子串、正则、in、数值比较都不用。虚拟字段不是列，不用。
func blockCond(n logsql.Filter) (storage.Cond, bool) {
	var field string
	var tokens []string
	switch n := n.(type) {
	case *logsql.Phrase:
		field = n.Field
		if storage.HasHan(n.Phrase) {
			tokens = storage.HanBigrams(n.Phrase)
		} else {
			tokens = storage.Tokens(n.Phrase)
		}
	case *logsql.Exact:
		field, tokens = n.Field, storage.Tokens(n.Value)
	case *logsql.Substring:
		field, tokens = n.Field, storage.HanBigrams(n.Sub)
	case *logsql.Prefix:
		field, tokens = n.Field, storage.HanBigrams(n.Prefix)
	}
	if len(tokens) == 0 || isVirtual(field) {
		return storage.Cond{}, false
	}
	return storage.Cond{Column: field, Tokens: tokens}, true
}

// streamMatch 返回按块的流名判断的函数；没有流条件时为空。
func (c *compiled) streamMatch() func(string) bool {
	if len(c.streamPreds) == 0 {
		return nil
	}
	return func(stream string) bool {
		r := streamRow{stream: splitStream(stream)}
		for _, p := range c.streamPreds {
			if !p.Match(&r) {
				return false
			}
		}
		return true
	}
}

// columns 把过滤树要读的列追加到 dst（虚拟字段不是列）。
func (c *compiled) columns(dst []string) []string {
	for _, f := range c.tree.AppendFields(nil) {
		if !isVirtual(f) && !slices.Contains(dst, f) {
			dst = append(dst, f)
		}
	}
	return dst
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
