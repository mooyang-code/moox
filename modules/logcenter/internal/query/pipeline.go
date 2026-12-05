package query

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// 管道的执行（设计 6.4、6.5；执行计划 B.3、B.4）。
//
// 只有纯过滤（可以带 fields）的查询按游标翻页，见 Engine.query。带其他任何管道的查询不翻页，整个结果一次返回：
//  1. 开头连续的 fields、filter 管道在扫描时逐行处理（filter 在 fields 投影后的行上判断）；
//  2. 第一个有状态的管道决定怎么扫：stats、top、uniq 边扫边聚合，只读用到的列；sort 用大小为 offset+limit 的堆；
//     limit、offset 按请求的方向攒够需要的行就停；没有有状态的管道时最多攒 1001 行；
//  3. 其余管道在内存里依次处理行结果或统计结果表；
//  4. 行结果最多 1000 行、统计结果表最多 1 万行，编码后都不超过 3MB，超了报 ErrResultTooLarge。

const (
	// MaxTableRows 是统计结果表的行数上限。
	MaxTableRows = 10000
	// MaxSortLimit 是 sort 的 limit 上限：结果不翻页，要装进一次返回。
	MaxSortLimit = 1000
)

// ErrResultTooLarge 是不翻页的查询结果超过上限的报错。
var ErrResultTooLarge = errors.New("结果太大，请缩小时间范围、加条件或减少分组")

// pagingPipes 报告管道是否只有 fields（这样的查询按游标翻页）。
func pagingPipes(pipes []logsql.Pipe) bool {
	for _, p := range pipes {
		if _, ok := p.(*logsql.FieldsPipe); !ok {
			return false
		}
	}
	return true
}

// projection 是 fields 管道留下的字段；nil 表示全部字段。
type projection map[string]bool

func (p projection) narrow(fields []string) projection {
	next := projection{}
	for _, f := range fields {
		if p.has(f) {
			next[f] = true
		}
	}
	return next
}

func (p projection) has(field string) bool { return p == nil || p[field] }

// projectedRow 是投影后的行：不在投影里的字段取空值。
type projectedRow struct {
	r logsql.Row
	p projection
}

func (r *projectedRow) Value(field string) string {
	if !r.p.has(field) {
		return ""
	}
	return r.r.Value(field)
}

// view 返回行在投影 p 下的访问器（不投影时就是行本身）。
func view(r logsql.Row, p projection, buf *projectedRow) logsql.Row {
	if p == nil {
		return r
	}
	buf.r, buf.p = r, p
	return buf
}

// projectRow 把结果行里不在投影中的内容清掉。时间、组件、主机、启动号、序号是行的标识，总是保留。
func projectRow(r *Row, p projection) {
	if p == nil {
		return
	}
	for _, item := range []struct {
		name string
		v    *string
	}{{storage.ColMsg, &r.Msg}, {storage.ColLevel, &r.Level}, {storage.ColCaller, &r.Caller}, {storage.ColEvent, &r.Event}, {storage.ColTraceID, &r.TraceID}} {
		if !p[item.name] {
			*item.v = ""
		}
	}
	r.Fields = slices.DeleteFunc(r.Fields, func(f storage.Field) bool { return !p[f.Key] })
}

// projectionColumns 是投影下输出整行要读的列：投影里的列，加上行标识要用的启动号与序号。
func projectionColumns(p projection, dst []string) []string {
	for f := range p {
		if !isVirtual(f) && !slices.Contains(dst, f) {
			dst = append(dst, f)
		}
	}
	for _, f := range []string{storage.ColBoot, storage.ColSeq} {
		if !slices.Contains(dst, f) {
			dst = append(dst, f)
		}
	}
	return dst
}

// scanStep 是扫描时逐行判断的 filter 管道，带着它所在位置的投影。
type scanStep struct {
	proj   projection
	filter logsql.Filter
}

// rowScan 是一次逐行扫描的设置：过滤树之外的逐行判断与要读的列。
type rowScan struct {
	steps   []scanStep
	columns []string
	all     bool // 读全部列（输出整行）
}

func (rs *rowScan) match(c *compiled, r *blockRow, buf *projectedRow) bool {
	if !c.tree.Match(r) {
		return false
	}
	for _, s := range rs.steps {
		if !s.filter.Match(view(r, s.proj, buf)) {
			return false
		}
	}
	return true
}

func (c *compiled) scanFor(rs *rowScan, start, end int64) storage.ScanRequest {
	req := c.scanRequest(start, end)
	req.Columns, req.AllColumns = rs.columns, rs.all
	return req
}

// result 是内存里的中间结果：行结果（带投影）或统计结果表。
type result struct {
	rows  []Row
	keys  []key
	proj  projection
	table *table
}

// runPipes 执行带管道、不翻页的查询。
func (e *Engine) runPipes(ctx context.Context, c *compiled, asc bool, page *Page) error {
	pipes := c.pipes
	rs := &rowScan{}
	var proj projection
	i := 0
prefix:
	for ; i < len(pipes); i++ {
		switch p := pipes[i].(type) {
		case *logsql.FieldsPipe:
			proj = proj.narrow(p.Fields)
		case *logsql.FilterPipe:
			rs.steps = append(rs.steps, scanStep{proj: proj, filter: p.Filter})
		default:
			break prefix
		}
	}
	filterColumns := c.columns(nil)
	for _, s := range rs.steps {
		filterColumns = appendColumns(filterColumns, s.filter.AppendFields(nil))
	}
	rs.columns = slices.Clone(filterColumns)
	if proj == nil {
		rs.all = true
	} else {
		rs.columns = projectionColumns(proj, rs.columns)
	}
	mem := &budget{limit: e.opts.MemoryBytes}

	var res result
	var err error
	switch p := pipeAt(pipes, i).(type) {
	case *logsql.StatsPipe, *logsql.TopPipe, *logsql.UniqPipe:
		rs.all, rs.columns = false, appendColumns(filterColumns, pipeFields(p))
		res.table, err = e.aggregate(ctx, c, rs, proj, newAggregator(p, mem), page)
		i++
	case *logsql.SortPipe:
		var w sortWindow
		if w, i, err = sortWindowAt(pipes, i); err == nil {
			res, err = e.sortScan(ctx, c, rs, proj, p, w, asc, page)
		}
	default: // limit、offset 或没有有状态的管道
		var skip, take int
		skip, take, i = rowWindowAt(pipes, i)
		res, err = e.collectWindow(ctx, c, rs, proj, asc, skip, take, page)
	}
	if err != nil {
		return err
	}
	for i < len(pipes) {
		if i, err = applyPipe(ctx, &res, pipes, i, asc, mem); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
	}
	return output(&res, page)
}

func pipeAt(pipes []logsql.Pipe, i int) logsql.Pipe {
	if i < len(pipes) {
		return pipes[i]
	}
	return nil
}

func appendColumns(dst, fields []string) []string {
	for _, f := range fields {
		if !isVirtual(f) && !slices.Contains(dst, f) {
			dst = append(dst, f)
		}
	}
	return dst
}

// pipeFields 是统计管道用到的字段。
func pipeFields(p logsql.Pipe) []string {
	var out []string
	switch p := p.(type) {
	case *logsql.StatsPipe:
		for _, b := range p.By {
			out = append(out, b.Field)
		}
		for _, f := range p.Funcs {
			out = append(out, f.Fields...)
		}
	case *logsql.TopPipe:
		out = p.By
	case *logsql.UniqPipe:
		out = p.By
	}
	return out
}

// aggregate 边扫边聚合。
func (e *Engine) aggregate(ctx context.Context, c *compiled, rs *rowScan, proj projection, agg aggregator, page *Page) (*table, error) {
	if !c.empty() {
		var r blockRow
		var buf, pbuf projectedRow
		var failure error
		for _, span := range days(c.start, c.end, true) {
			st, err := e.store.Scan(ctx, c.scanFor(rs, span[0], span[1]), func(b *storage.BlockRows, i int) bool {
				if r.set(b, i); !rs.match(c, &r, &buf) {
					return true
				}
				if failure = agg.update(view(&r, proj, &pbuf)); failure != nil {
					return false
				}
				return true
			})
			addStats(&page.Stats, st)
			if err := firstErr(err, failure, ctx.Err()); err != nil {
				return nil, err
			}
		}
	}
	return agg.table()
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// rowWindowAt 把从 i 开始连续的 limit、offset 管道合成一个窗口：跳过 skip 行后取 take 行（-1 表示不限）。
// 返回下一个管道的位置。
func rowWindowAt(pipes []logsql.Pipe, i int) (skip, take, next int) {
	take = -1
	for ; i < len(pipes); i++ {
		switch p := pipes[i].(type) {
		case *logsql.LimitPipe:
			// 这里不截到 MaxLimit+1：后面还可能有 offset，先截会把窗口算小；上限由 collectWindow 负责
			if n := int(min(p.N, 1<<40)); take < 0 || n < take {
				take = n
			}
		case *logsql.OffsetPipe:
			n := int(min(p.N, 1<<40))
			skip += n
			if take >= 0 {
				take = max(take-n, 0)
			}
		default:
			return skip, take, i
		}
	}
	return skip, take, i
}

// collectWindow 按请求的方向取跳过 skip 行之后的 take 行（不限时最多 1000 行，多了报错）。
func (e *Engine) collectWindow(ctx context.Context, c *compiled, rs *rowScan, proj projection, asc bool, skip, take int, page *Page) (result, error) {
	want := MaxLimit + 1
	if take >= 0 {
		want = min(take, want)
	}
	h, err := e.collect(ctx, c, rs, asc, nil, skip+want, page)
	if err != nil {
		return result{}, err
	}
	rows, keys := h.ordered()
	if skip >= len(rows) {
		return result{proj: proj}, nil
	}
	rows, keys = rows[skip:], keys[skip:]
	if len(rows) > MaxLimit {
		return result{}, ErrResultTooLarge
	}
	return result{rows: rows, keys: keys, proj: proj}, nil
}

// collect 按请求的方向扫描，保留排在游标 after 之后的前 k 行。按 UTC 日从近到远（倒序）或从远到近（正序）扫描，
// 攒够 k 行就不再看更远的日子。
func (e *Engine) collect(ctx context.Context, c *compiled, rs *rowScan, asc bool, after *key, k int, page *Page) (*resultHeap, error) {
	h := &resultHeap{asc: asc}
	if c.empty() || k <= 0 {
		return h, nil
	}
	start, end := c.start, c.end
	if after != nil {
		// 游标所在的那一毫秒还要看：同一毫秒里排在游标之后的行
		if asc {
			start = max(start, after.time)
		} else {
			end = min(end, after.time+1)
		}
	}
	var memory int64
	var failure error
	var r blockRow
	var buf projectedRow
	for _, span := range days(start, end, asc) {
		if span[0] >= span[1] {
			continue
		}
		st, err := e.store.Scan(ctx, c.scanFor(rs, span[0], span[1]), func(b *storage.BlockRows, i int) bool {
			if r.set(b, i); !rs.match(c, &r, &buf) {
				return true
			}
			k0 := key{time: b.Times[i], stream: b.Stream, boot: b.Value(storage.ColBoot, i), seq: b.Seq(i)}
			if after != nil && !better(*after, k0, asc) { // 只要排在游标之后的
				return true
			}
			if h.Len() == k {
				if !better(k0, h.keys[0], asc) {
					return true
				}
				memory -= rowMemory(&h.rows[0])
				heap.Pop(h)
			}
			// 进堆的键也要复制启动号：块解码出的字符串共用整列的内存。
			k0.boot = strings.Clone(k0.boot)
			row := materialize(b, i, k0)
			memory += rowMemory(&row)
			if memory > e.opts.MemoryBytes {
				failure = ErrTooLarge
				return false
			}
			heap.Push(h, heapItem{row, k0})
			return true
		})
		addStats(&page.Stats, st)
		if err := firstErr(err, failure, ctx.Err()); err != nil {
			return nil, err
		}
		if h.Len() == k {
			break // 更远的日子里的行都排在这些行之后
		}
	}
	return h, nil
}

// ordered 按请求的方向排好堆里的行。
func (h *resultHeap) ordered() ([]Row, []key) {
	order := make([]int, h.Len())
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if better(h.keys[a], h.keys[b], h.asc) {
			return -1
		}
		return 1
	})
	rows, keys := make([]Row, len(order)), make([]key, len(order))
	for n, idx := range order {
		rows[n], keys[n] = h.rows[idx], h.keys[idx]
	}
	return rows, keys
}

// sortWindow 是 sort 的 offset 与 limit。
type sortWindow struct{ offset, limit int }

// sortWindowAt 取 pipes[i]（sort）的 offset 与 limit：sort 自己没写 limit 时可以紧跟一个 limit 管道。
// limit 必填且不超过 1000（结果不翻页）。返回下一个管道的位置。
func sortWindowAt(pipes []logsql.Pipe, i int) (sortWindow, int, error) {
	p := pipes[i].(*logsql.SortPipe)
	limit := p.Limit
	i++
	if l, ok := pipeAt(pipes, i).(*logsql.LimitPipe); ok && limit == 0 {
		limit = l.N
		i++
	}
	switch {
	case limit == 0:
		return sortWindow{}, i, fmt.Errorf("%w：sort 必须带 limit（最多 1000），如 sort by (_time desc) limit 100", ErrInvalid)
	case limit > MaxSortLimit:
		return sortWindow{}, i, fmt.Errorf("%w：sort 的 limit 最多 1000，收到 %d", ErrInvalid, limit)
	}
	return sortWindow{offset: int(min(p.Offset, 1<<40)), limit: int(limit)}, i, nil
}

// sortKeys 按 sort by 的字段取一行的排序值。
func sortKeys(dst []value, r logsql.Row, by []logsql.SortField) []value {
	for _, f := range by {
		dst = append(dst, valueOf(r, f.Field))
	}
	return dst
}

// compareSortKeys 按 sort 的字段与方向比较。
func compareSortKeys(a, b []value, p *logsql.SortPipe) int {
	for j, f := range p.By {
		c := compareValues(a[j], b[j])
		if f.Desc != p.Desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

// sortHeap 保留排序最靠前的 k 行：堆顶是其中最靠后的一行。排序值相同的按请求的方向比行的标识。
type sortHeap struct {
	p    *logsql.SortPipe
	asc  bool
	vals [][]value
	rows []Row
	keys []key
}

func (h *sortHeap) cmp(va, vb []value, ka, kb key) int {
	if c := compareSortKeys(va, vb, h.p); c != 0 {
		return c
	}
	if better(ka, kb, h.asc) {
		return -1
	}
	return 1
}

func (h *sortHeap) Len() int           { return len(h.rows) }
func (h *sortHeap) Less(i, j int) bool { return h.cmp(h.vals[i], h.vals[j], h.keys[i], h.keys[j]) > 0 }
func (h *sortHeap) Swap(i, j int) {
	h.vals[i], h.vals[j] = h.vals[j], h.vals[i]
	h.rows[i], h.rows[j] = h.rows[j], h.rows[i]
	h.keys[i], h.keys[j] = h.keys[j], h.keys[i]
}
func (h *sortHeap) Push(x any) {
	item := x.(sortItem)
	h.vals, h.rows, h.keys = append(h.vals, item.vals), append(h.rows, item.row), append(h.keys, item.key)
}
func (h *sortHeap) Pop() any {
	n := len(h.rows) - 1
	h.vals, h.rows, h.keys = h.vals[:n], h.rows[:n], h.keys[:n]
	return nil
}

type sortItem struct {
	vals []value
	row  Row
	key  key
}

// sortScan 边扫边排序，只保留前 offset+limit 行。
func (e *Engine) sortScan(ctx context.Context, c *compiled, rs *rowScan, proj projection, p *logsql.SortPipe, w sortWindow, asc bool, page *Page) (result, error) {
	k := w.offset + w.limit
	h := &sortHeap{p: p, asc: asc}
	if !c.empty() {
		var memory int64
		var failure error
		var r blockRow
		var buf, pbuf projectedRow
		var scratch []value
		for _, span := range days(c.start, c.end, true) {
			st, err := e.store.Scan(ctx, c.scanFor(rs, span[0], span[1]), func(b *storage.BlockRows, i int) bool {
				if r.set(b, i); !rs.match(c, &r, &buf) {
					return true
				}
				scratch = sortKeys(scratch[:0], view(&r, proj, &pbuf), p.By)
				k0 := key{time: b.Times[i], stream: b.Stream, boot: b.Value(storage.ColBoot, i), seq: b.Seq(i)}
				if h.Len() == k {
					if h.cmp(scratch, h.vals[0], k0, h.keys[0]) >= 0 {
						return true
					}
					// 与入堆时的记账对称：行本身加排序键
					memory -= rowMemory(&h.rows[0]) + sortKeysMemory(h.vals[0])
					heap.Pop(h)
				}
				vals := slices.Clone(scratch)
				for j := range vals {
					vals[j].s = strings.Clone(vals[j].s)
				}
				k0.boot = strings.Clone(k0.boot)
				row := materialize(b, i, k0)
				memory += rowMemory(&row) + sortKeysMemory(vals)
				if memory > e.opts.MemoryBytes {
					failure = ErrTooLarge
					return false
				}
				heap.Push(h, sortItem{vals, row, k0})
				return true
			})
			addStats(&page.Stats, st)
			if err := firstErr(err, failure, ctx.Err()); err != nil {
				return result{}, err
			}
		}
	}
	order := make([]int, h.Len())
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return h.cmp(h.vals[a], h.vals[b], h.keys[a], h.keys[b]) })
	res := result{proj: proj}
	for _, idx := range order[min(w.offset, len(order)):] {
		res.rows, res.keys = append(res.rows, h.rows[idx]), append(res.keys, h.keys[idx])
	}
	return res, nil
}

// applyPipe 在内存里执行 pipes[i]，返回下一个管道的位置。
func applyPipe(ctx context.Context, res *result, pipes []logsql.Pipe, i int, asc bool, mem *budget) (int, error) {
	switch p := pipes[i].(type) {
	case *logsql.FieldsPipe:
		if res.table != nil {
			if err := mem.add(len(res.table.rows) * len(p.Fields) * 16); err != nil {
				return i, err
			}
			res.table = res.table.selectColumns(p.Fields)
		} else {
			res.proj = res.proj.narrow(p.Fields)
		}
	case *logsql.FilterPipe:
		// 逐行看时限：慢正则在结果行上逐行匹配时也要能停下
		var err error
		res.keep(func(r logsql.Row) bool {
			if err == nil {
				err = ctx.Err()
			}
			return err != nil || p.Filter.Match(r)
		})
		if err != nil {
			return i, err
		}
	case *logsql.LimitPipe:
		res.window(0, int(min(p.N, 1<<40)))
	case *logsql.OffsetPipe:
		res.window(int(min(p.N, 1<<40)), -1)
	case *logsql.SortPipe:
		w, next, err := sortWindowAt(pipes, i)
		if err != nil {
			return next, err
		}
		n := len(res.rows)
		if res.table != nil {
			n = len(res.table.rows)
		}
		if err := mem.add(n * len(p.By) * 64); err != nil {
			return next, err
		}
		res.sort(p, asc)
		res.window(w.offset, w.limit)
		return next, nil
	case *logsql.StatsPipe, *logsql.TopPipe, *logsql.UniqPipe:
		agg := newAggregator(p, mem)
		var err error
		res.each(func(r logsql.Row) bool {
			if err = ctx.Err(); err == nil {
				err = agg.update(r)
			}
			return err == nil
		})
		if err != nil {
			return i, err
		}
		t, err := agg.table()
		if err != nil {
			return i, err
		}
		*res = result{table: t}
	}
	return i + 1, nil
}

// each 依次把结果里的行交给 fn（行结果按投影取值），fn 返回 false 时停止。
func (res *result) each(fn func(r logsql.Row) bool) {
	if res.table != nil {
		for _, row := range res.table.rows {
			if !fn(&tableRow{t: res.table, row: row}) {
				return
			}
		}
		return
	}
	var buf projectedRow
	for i := range res.rows {
		if !fn(view(&res.rows[i], res.proj, &buf)) {
			return
		}
	}
}

// keep 只留下 fn 为真的行。
func (res *result) keep(fn func(r logsql.Row) bool) {
	if res.table != nil {
		res.table.rows = slices.DeleteFunc(res.table.rows, func(row []string) bool { return !fn(&tableRow{t: res.table, row: row}) })
		return
	}
	var buf projectedRow
	n := 0
	for i := range res.rows {
		if fn(view(&res.rows[i], res.proj, &buf)) {
			res.rows[n], res.keys[n] = res.rows[i], res.keys[i]
			n++
		}
	}
	res.rows, res.keys = res.rows[:n], res.keys[:n]
}

// window 跳过 skip 行后取 take 行（-1 表示不限）。
func (res *result) window(skip, take int) {
	clip := func(n int) (int, int) {
		lo := min(skip, n)
		hi := n
		if take >= 0 {
			hi = min(n, lo+take)
		}
		return lo, hi
	}
	if res.table != nil {
		lo, hi := clip(len(res.table.rows))
		res.table.rows = res.table.rows[lo:hi]
		return
	}
	lo, hi := clip(len(res.rows))
	res.rows, res.keys = res.rows[lo:hi], res.keys[lo:hi]
}

// sort 在内存里排序：行结果排序值相同的按请求的方向比行的标识，结果表的行保持原有先后。
func (res *result) sort(p *logsql.SortPipe, asc bool) {
	if res.table != nil {
		t := res.table
		vals := make([][]value, len(t.rows))
		for i, row := range t.rows {
			vals[i] = sortKeys(nil, &tableRow{t: t, row: row}, p.By)
		}
		order := make([]int, len(t.rows))
		for i := range order {
			order[i] = i
		}
		slices.SortStableFunc(order, func(a, b int) int { return compareSortKeys(vals[a], vals[b], p) })
		rows := make([][]string, len(order))
		for n, idx := range order {
			rows[n] = t.rows[idx]
		}
		t.rows = rows
		return
	}
	var buf projectedRow
	vals := make([][]value, len(res.rows))
	for i := range res.rows {
		vals[i] = sortKeys(nil, view(&res.rows[i], res.proj, &buf), p.By)
	}
	h := &sortHeap{p: p, asc: asc}
	order := make([]int, len(res.rows))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return h.cmp(vals[a], vals[b], res.keys[a], res.keys[b]) })
	rows, keys := make([]Row, len(order)), make([]key, len(order))
	for n, idx := range order {
		rows[n], keys[n] = res.rows[idx], res.keys[idx]
	}
	res.rows, res.keys = rows, keys
}

// selectColumns 是结果表上的 fields：按给出的顺序留下这些列，表里没有的列取空值。
func (t *table) selectColumns(fields []string) *table {
	out := newTable(nil)
	for _, f := range fields {
		if _, dup := out.index[f]; !dup {
			out.addColumn(f)
		}
	}
	for _, row := range t.rows {
		r := tableRow{t: t, row: row}
		next := make([]string, len(out.columns))
		for j, c := range out.columns {
			next[j] = r.Value(c)
		}
		out.rows = append(out.rows, next)
	}
	return out
}

// output 把结果写进 Page，检查行数与编码后的大小。
func output(res *result, page *Page) error {
	if t := res.table; t != nil {
		if len(t.rows) > MaxTableRows {
			return ErrResultTooLarge
		}
		size := 0
		for _, c := range t.columns {
			size += len(c) + 4
		}
		for _, row := range t.rows {
			size += 4
			for _, v := range row {
				size += len(v) + 4
			}
		}
		if size > MaxPageBytes {
			return ErrResultTooLarge
		}
		page.Columns, page.Table = t.columns, t.rows
		if page.Table == nil {
			page.Table = [][]string{}
		}
		return nil
	}
	if len(res.rows) > MaxLimit {
		return ErrResultTooLarge
	}
	size := 0
	for i := range res.rows {
		projectRow(&res.rows[i], res.proj)
		size += rowWireSize(&res.rows[i])
	}
	if size > MaxPageBytes {
		return ErrResultTooLarge
	}
	page.Rows = res.rows
	return nil
}

// sortKeysMemory 估算一行的排序键占用的内存：每个键 64 字节，加上各自复制出来的字符串。
func sortKeysMemory(vals []value) int64 {
	n := int64(len(vals)) * 64
	for i := range vals {
		n += int64(len(vals[i].s))
	}
	return n
}
