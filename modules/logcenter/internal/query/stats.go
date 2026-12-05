package query

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
)

// 统计管道 stats、top、uniq 的聚合（设计 6.5），语义对照 VictoriaLogs：
//   - count() 数行，count(a, b) 数至少一个字段非空的行；count_uniq 不数全为空的组合；
//   - sum、avg 只取能按十进制解析的值，一个都没有时是 NaN；
//   - min、max、median、quantile 按 compareValues 比较原始文本，空值也参与（与 VictoriaLogs 相同：没有这个字段的行取空值）；
//   - quantile 取样本排序后的第 int(phi*n) 个；与 VictoriaLogs 相同，一个分组超过 1 万个值时按蓄水池抽样只留 1 万个
//     （结果是近似值，内存有上限），phi 为 0、1 时取全部值里的最小、最大值。

// MaxGroups 是 stats 分组的上限（设计 6.4）。
const MaxGroups = 10000

// ErrTooManyGroups 是 stats 分组超过上限的报错。
var ErrTooManyGroups = errors.New("stats 分组超过 1 万组，请缩小时间范围、加条件或减少分组")

// budget 是一次查询暂存结果的内存上限（设计 6.4：64MiB）。
type budget struct{ used, limit int64 }

func (b *budget) add(n int) error {
	b.used += int64(n)
	if b.used > b.limit {
		return ErrTooLarge
	}
	return nil
}

// timeOf 取行的时间（毫秒）：块里的行与物化的行直接取，表里的行按 RFC3339 解析 _time 列。
func timeOf(r logsql.Row) (int64, bool) {
	switch r := r.(type) {
	case *blockRow:
		return r.b.Times[r.i], true
	case *Row:
		return r.Time, true
	}
	v := parseValue(r.Value(logsql.FieldTime))
	return v.t / 1e6, v.kind == kindTime
}

// valueOf 取用于比较的值：_time 直接用时间，不格式化再解析。
func valueOf(r logsql.Row, field string) value {
	if field == logsql.FieldTime {
		if ms, ok := timeOf(r); ok {
			if _, isTable := r.(*tableRow); !isTable {
				return timeValue(ms)
			}
		}
	}
	return parseValue(r.Value(field))
}

// groupKey 把分组字段的取值拼成键（各值前写长度，不会与别的组合撞上）。
func groupKey(dst []byte, values []string) []byte {
	for _, v := range values {
		dst = strconv.AppendInt(dst, int64(len(v)), 10)
		dst = append(dst, ':')
		dst = append(dst, v...)
	}
	return dst
}

// byValues 取 stats by (…) 的分组取值；_time 分桶时取桶的起点。
func byValues(dst []string, r logsql.Row, by []logsql.StatsBy) []string {
	for i := range by {
		b := &by[i]
		if b.Field == logsql.FieldTime && b.BucketMs > 0 {
			ms, ok := timeOf(r)
			if !ok {
				dst = append(dst, "")
				continue
			}
			bucket := floorDiv(ms-b.OffsMs, b.BucketMs)*b.BucketMs + b.OffsMs
			dst = append(dst, formatRowTime(bucket))
			continue
		}
		dst = append(dst, r.Value(b.Field))
	}
	return dst
}

// funcState 是一个统计函数在一个分组里的状态。
type funcState interface {
	// update 用一行更新状态，返回新占用的内存字节数。
	update(r logsql.Row) int
	result() string
}

func newFuncState(f *logsql.StatsFunc) funcState {
	switch f.Name {
	case "count":
		return &countState{fields: f.Fields}
	case "count_uniq":
		return &countUniqState{fields: f.Fields, limit: f.Limit, seen: map[string]struct{}{}}
	case "sum":
		return &sumState{fields: f.Fields, sum: math.NaN()}
	case "avg":
		return &avgState{fields: f.Fields}
	case "min":
		return &minMaxState{fields: f.Fields, max: false}
	case "max":
		return &minMaxState{fields: f.Fields, max: true}
	default: // median、quantile
		return &quantileState{fields: f.Fields, phi: f.Phi}
	}
}

type countState struct {
	fields []string
	n      uint64
}

func (s *countState) update(r logsql.Row) int {
	if len(s.fields) == 0 || slices.ContainsFunc(s.fields, func(f string) bool { return r.Value(f) != "" }) {
		s.n++
	}
	return 0
}
func (s *countState) result() string { return strconv.FormatUint(s.n, 10) }

type countUniqState struct {
	fields []string
	limit  uint64
	seen   map[string]struct{}
	buf    []byte
	vals   []string
}

func (s *countUniqState) update(r logsql.Row) int {
	if s.limit > 0 && uint64(len(s.seen)) >= s.limit {
		return 0
	}
	s.vals = s.vals[:0]
	empty := true
	for _, f := range s.fields {
		v := r.Value(f)
		empty = empty && v == ""
		s.vals = append(s.vals, v)
	}
	if empty {
		return 0
	}
	s.buf = groupKey(s.buf[:0], s.vals)
	if _, ok := s.seen[string(s.buf)]; ok {
		return 0
	}
	s.seen[string(s.buf)] = struct{}{}
	return len(s.buf) + 48
}
func (s *countUniqState) result() string { return strconv.Itoa(len(s.seen)) }

type sumState struct {
	fields []string
	sum    float64
}

func (s *sumState) update(r logsql.Row) int {
	for _, f := range s.fields {
		if v, ok := logsql.ParseNumber(r.Value(f)); ok {
			if math.IsNaN(s.sum) {
				s.sum = v
			} else {
				s.sum += v
			}
		}
	}
	return 0
}
func (s *sumState) result() string { return formatFloat(s.sum) }

type avgState struct {
	fields []string
	sum    float64
	n      uint64
}

func (s *avgState) update(r logsql.Row) int {
	for _, f := range s.fields {
		if v, ok := logsql.ParseNumber(r.Value(f)); ok {
			s.sum += v
			s.n++
		}
	}
	return 0
}
func (s *avgState) result() string { return formatFloat(s.sum / float64(s.n)) }

// formatFloat 与 VictoriaLogs 的统计结果写法相同：最短的十进制表示，不用科学计数法；NaN 写成 NaN。
func formatFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

type minMaxState struct {
	fields []string
	max    bool
	has    bool
	cur    value
}

func (s *minMaxState) update(r logsql.Row) int {
	n := 0
	for _, f := range s.fields {
		v := valueOf(r, f)
		c := compareValues(v, s.cur)
		if !s.has || (s.max && c > 0) || (!s.max && c < 0) {
			n += len(v.s) - len(s.cur.s)
			v.s = strings.Clone(v.s)
			s.cur, s.has = v, true
		}
	}
	return n
}
func (s *minMaxState) result() string { return s.cur.s }

// maxQuantileSamples 是 quantile 每个分组最多留的样本数（与 VictoriaLogs 的 maxHistogramSamples 相同）。
const maxQuantileSamples = 10000

type quantileState struct {
	fields   []string
	phi      float64
	samples  []value
	count    uint64
	min, max value
	rng      *rand.Rand
}

func (s *quantileState) update(r logsql.Row) int {
	n := 0
	for _, f := range s.fields {
		v := valueOf(r, f)
		if s.count == 0 || compareValues(v, s.min) < 0 {
			v.s = strings.Clone(v.s)
			s.min = v
		}
		if s.count == 0 || compareValues(v, s.max) > 0 {
			v.s = strings.Clone(v.s)
			s.max = v
		}
		s.count++
		if len(s.samples) < maxQuantileSamples {
			v.s = strings.Clone(v.s)
			s.samples = append(s.samples, v)
			n += len(v.s) + 64
			continue
		}
		// 蓄水池抽样：第 count 个值以 maxQuantileSamples/count 的概率替换一个样本。固定种子，同样的输入结果相同。
		if s.rng == nil {
			s.rng = rand.New(rand.NewPCG(1, 2))
		}
		if j := s.rng.Uint64N(s.count); j < maxQuantileSamples {
			n += len(v.s) - len(s.samples[j].s)
			v.s = strings.Clone(v.s)
			s.samples[j] = v
		}
	}
	return n
}

func (s *quantileState) result() string {
	switch {
	case len(s.samples) == 0:
		return ""
	case s.phi <= 0:
		return s.min.s
	case s.phi >= 1:
		return s.max.s
	}
	slices.SortFunc(s.samples, compareValues)
	idx := int(s.phi * float64(len(s.samples)))
	return s.samples[min(idx, len(s.samples)-1)].s
}

// aggregator 是一个 stats、top 或 uniq 管道的聚合：按分组字段的取值分组，逐行更新，最后产出结果表。
type aggregator interface {
	update(r logsql.Row) error
	table() (*table, error)
}

type statsGroup struct {
	keys  []string
	funcs []funcState
}

type statsAggregator struct {
	p      *logsql.StatsPipe
	groups map[string]*statsGroup
	mem    *budget
	buf    []byte
	vals   []string
}

func newStatsAggregator(p *logsql.StatsPipe, mem *budget) *statsAggregator {
	return &statsAggregator{p: p, groups: map[string]*statsGroup{}, mem: mem}
}

func (a *statsAggregator) update(r logsql.Row) error {
	a.vals = byValues(a.vals[:0], r, a.p.By)
	a.buf = groupKey(a.buf[:0], a.vals)
	g := a.groups[string(a.buf)]
	if g == nil {
		if len(a.groups) >= MaxGroups {
			return ErrTooManyGroups
		}
		g = &statsGroup{keys: make([]string, len(a.vals))}
		n := 64
		for i, v := range a.vals {
			g.keys[i] = strings.Clone(v)
			n += len(v) + 16
		}
		for i := range a.p.Funcs {
			g.funcs = append(g.funcs, newFuncState(&a.p.Funcs[i]))
			n += 256 + 16*len(a.p.Funcs[i].Fields) // 函数状态本身约 200～350 字节，count_uniq 另按参数个数留缓冲
		}
		a.groups[string(a.buf)] = g
		if err := a.mem.add(n + len(a.buf)); err != nil {
			return err
		}
	}
	n := 0
	for _, f := range g.funcs {
		n += f.update(r)
	}
	return a.mem.add(n)
}

// table 产出结果表：分组字段在前，结果列在后；行按分组字段的取值升序（VictoriaLogs 的行序不确定）。
// 没有分组字段且没有输入行时也产出一行（count 为 0、sum 为 NaN 等）。
func (a *statsAggregator) table() (*table, error) {
	if len(a.p.By) == 0 && len(a.groups) == 0 {
		g := &statsGroup{}
		for i := range a.p.Funcs {
			g.funcs = append(g.funcs, newFuncState(&a.p.Funcs[i]))
		}
		a.groups[""] = g
	}
	t := newTable(nil)
	for _, b := range a.p.By {
		t.addColumn(b.Field)
	}
	for _, f := range a.p.Funcs {
		t.addColumn(f.Result)
	}
	groups := make([]*statsGroup, 0, len(a.groups))
	for _, g := range a.groups {
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(x, y *statsGroup) int { return compareKeys(x.keys, y.keys) })
	for _, g := range groups {
		row := slices.Clone(g.keys)
		for _, f := range g.funcs {
			row = append(row, f.result())
		}
		t.rows = append(t.rows, row)
	}
	return t, nil
}

func compareKeys(a, b []string) int {
	for i := range a {
		if c := compareValues(parseValue(a[i]), parseValue(b[i])); c != 0 {
			return c
		}
	}
	return 0
}

// hitsAggregator 是 top 与 uniq：按分组字段的取值计数。
type hitsAggregator struct {
	by     []string
	counts map[string]*hitsGroup
	mem    *budget
	buf    []byte
	vals   []string
}

type hitsGroup struct {
	keys []string
	hits uint64
}

func newHitsAggregator(by []string, mem *budget) *hitsAggregator {
	return &hitsAggregator{by: by, counts: map[string]*hitsGroup{}, mem: mem}
}

func (a *hitsAggregator) update(r logsql.Row) error {
	a.vals = a.vals[:0]
	for _, f := range a.by {
		a.vals = append(a.vals, r.Value(f))
	}
	a.buf = groupKey(a.buf[:0], a.vals)
	g := a.counts[string(a.buf)]
	if g == nil {
		g = &hitsGroup{keys: make([]string, len(a.vals))}
		n := 64 + len(a.buf)
		for i, v := range a.vals {
			g.keys[i] = strings.Clone(v)
			n += len(v) + 16
		}
		a.counts[string(a.buf)] = g
		if err := a.mem.add(n); err != nil {
			return err
		}
	}
	g.hits++
	return nil
}

func (a *hitsAggregator) sorted(byHits bool) []*hitsGroup {
	groups := make([]*hitsGroup, 0, len(a.counts))
	for _, g := range a.counts {
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(x, y *hitsGroup) int {
		if byHits && x.hits != y.hits {
			if x.hits > y.hits {
				return -1
			}
			return 1
		}
		return compareKeys(x.keys, y.keys)
	})
	return groups
}

type topAggregator struct {
	*hitsAggregator
	p *logsql.TopPipe
}

// table：次数多的在前，次数相同按取值升序，取前 N 组。
func (a *topAggregator) table() (*table, error) {
	t := newTable(append(slices.Clone(a.p.By), a.p.HitsField))
	for _, g := range a.sorted(true) {
		if uint64(len(t.rows)) >= a.p.N {
			break
		}
		t.rows = append(t.rows, append(slices.Clone(g.keys), strconv.FormatUint(g.hits, 10)))
	}
	return t, nil
}

type uniqAggregator struct {
	*hitsAggregator
	p *logsql.UniqPipe
}

// table：按取值升序，有 limit 时取前 N 组；with hits 时带次数列。
func (a *uniqAggregator) table() (*table, error) {
	columns := slices.Clone(a.p.By)
	if a.p.Hits {
		columns = append(columns, "hits")
	}
	t := newTable(columns)
	for _, g := range a.sorted(false) {
		if a.p.Limit > 0 && uint64(len(t.rows)) >= a.p.Limit {
			break
		}
		row := slices.Clone(g.keys)
		if a.p.Hits {
			row = append(row, strconv.FormatUint(g.hits, 10))
		}
		t.rows = append(t.rows, row)
	}
	return t, nil
}

func newAggregator(p logsql.Pipe, mem *budget) aggregator {
	switch p := p.(type) {
	case *logsql.StatsPipe:
		return newStatsAggregator(p, mem)
	case *logsql.TopPipe:
		return &topAggregator{hitsAggregator: newHitsAggregator(p.By, mem), p: p}
	case *logsql.UniqPipe:
		return &uniqAggregator{hitsAggregator: newHitsAggregator(p.By, mem), p: p}
	}
	panic(fmt.Sprintf("不是统计管道：%T", p))
}

// table 是统计结果表：列名与行，值都是文本。
type table struct {
	columns []string
	index   map[string]int
	rows    [][]string
}

func newTable(columns []string) *table {
	t := &table{index: map[string]int{}}
	for _, c := range columns {
		t.addColumn(c)
	}
	return t
}

func (t *table) addColumn(name string) {
	t.index[name] = len(t.columns)
	t.columns = append(t.columns, name)
}

// tableRow 是结果表里的一行。
type tableRow struct {
	t   *table
	row []string
}

func (r *tableRow) Value(field string) string {
	if i, ok := r.t.index[field]; ok {
		return r.row[i]
	}
	return ""
}
